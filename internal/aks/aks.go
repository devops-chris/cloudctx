// Package aks discovers AKS clusters and builds credentials for probing and kubeconfig.
package aks

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/containerservice/armcontainerservice/v7"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

// ServerAppID is the well-known Entra ID application of the AKS API server
// (the audience kubelogin requests tokens for).
const ServerAppID = "6dae42f8-4368-4678-94ff-3960e28e3630"

// Subscription is the subset of 'az account list' needed here.
type Subscription struct {
	ID       string
	Name     string
	TenantID string
}

// Cluster is an AKS cluster and the user kubeconfig ARM returned for it.
type Cluster struct {
	Name             string
	ID               string
	ResourceGroup    string
	Location         string
	SubscriptionID   string
	SubscriptionName string
	TenantID         string
	// Entra is true for Entra ID (AAD) integrated clusters; false means local accounts.
	Entra   bool
	Private bool

	Server string
	CAData []byte
	// User is the kubeconfig user ARM returned (client cert/token for local-account clusters).
	User *clientcmdapi.AuthInfo
	// CredErr is set when listClusterUserCredential was refused; Server/CAData/User are then empty.
	CredErr error
}

// Credentials hands out Azure CLI credentials per tenant, caching tokens so
// 'az account get-access-token' isn't run for every request.
type Credentials struct {
	mu    sync.Mutex
	creds map[string]azcore.TokenCredential
}

// NewCredentials returns a per-tenant Azure CLI credential source.
func NewCredentials() *Credentials {
	return &Credentials{creds: map[string]azcore.TokenCredential{}}
}

// For returns the credential for tenantID.
func (c *Credentials) For(tenantID string) (azcore.TokenCredential, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if cred, ok := c.creds[tenantID]; ok {
		return cred, nil
	}
	inner, err := azidentity.NewAzureCLICredential(&azidentity.AzureCLICredentialOptions{TenantID: tenantID})
	if err != nil {
		return nil, err
	}
	cred := &cachingCredential{inner: inner, tokens: map[string]azcore.AccessToken{}}
	c.creds[tenantID] = cred
	return cred, nil
}

type cachingCredential struct {
	inner  azcore.TokenCredential
	mu     sync.Mutex
	tokens map[string]azcore.AccessToken
}

func (c *cachingCredential) GetToken(ctx context.Context, opts policy.TokenRequestOptions) (azcore.AccessToken, error) {
	key := fmt.Sprint(opts.Scopes, opts.TenantID)
	c.mu.Lock()
	defer c.mu.Unlock() // serialises az calls per tenant, which also avoids racing token refreshes
	if t, ok := c.tokens[key]; ok && time.Until(t.ExpiresOn) > 5*time.Minute {
		return t, nil
	}
	t, err := c.inner.GetToken(ctx, opts)
	if err != nil {
		return t, err
	}
	c.tokens[key] = t
	return t, nil
}

// Discover lists the AKS clusters in sub and fetches each one's user kubeconfig.
func Discover(ctx context.Context, cred azcore.TokenCredential, sub Subscription) ([]Cluster, error) {
	client, err := armcontainerservice.NewManagedClustersClient(sub.ID, cred, nil)
	if err != nil {
		return nil, err
	}
	var clusters []Cluster
	pager := client.NewListPager(nil)
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("list AKS clusters in %s: %w", sub.Name, err)
		}
		for _, mc := range page.Value {
			if mc == nil || mc.ID == nil || mc.Name == nil {
				continue
			}
			rid, err := arm.ParseResourceID(*mc.ID)
			if err != nil {
				continue
			}
			c := Cluster{
				Name:             *mc.Name,
				ID:               *mc.ID,
				ResourceGroup:    rid.ResourceGroupName,
				Location:         deref(mc.Location),
				SubscriptionID:   sub.ID,
				SubscriptionName: sub.Name,
				TenantID:         sub.TenantID,
			}
			if p := mc.Properties; p != nil {
				c.Entra = p.AADProfile != nil
				if p.APIServerAccessProfile != nil && p.APIServerAccessProfile.EnablePrivateCluster != nil {
					c.Private = *p.APIServerAccessProfile.EnablePrivateCluster
				}
			}
			c.CredErr = fillCredentials(ctx, client, &c)
			clusters = append(clusters, c)
		}
	}
	return clusters, nil
}

func fillCredentials(ctx context.Context, client *armcontainerservice.ManagedClustersClient, c *Cluster) error {
	resp, err := client.ListClusterUserCredentials(ctx, c.ResourceGroup, c.Name,
		&armcontainerservice.ManagedClustersClientListClusterUserCredentialsOptions{Format: to.Ptr(armcontainerservice.FormatExec)})
	if err != nil {
		return err
	}
	if len(resp.Kubeconfigs) == 0 || resp.Kubeconfigs[0] == nil {
		return fmt.Errorf("no kubeconfig returned")
	}
	kc, err := clientcmd.Load(resp.Kubeconfigs[0].Value)
	if err != nil {
		return fmt.Errorf("parse kubeconfig: %w", err)
	}
	kctx, ok := kc.Contexts[kc.CurrentContext]
	if !ok {
		return fmt.Errorf("kubeconfig has no current context")
	}
	cl, ok := kc.Clusters[kctx.Cluster]
	if !ok {
		return fmt.Errorf("kubeconfig has no cluster %q", kctx.Cluster)
	}
	c.Server = cl.Server
	c.CAData = cl.CertificateAuthorityData
	c.User = kc.AuthInfos[kctx.AuthInfo]
	return nil
}

// RESTConfig returns a client config for c authenticated as the signed-in user.
func RESTConfig(ctx context.Context, cred azcore.TokenCredential, c Cluster) (*rest.Config, error) {
	if c.CredErr != nil {
		return nil, c.CredErr
	}
	cfg := &rest.Config{Host: c.Server, TLSClientConfig: rest.TLSClientConfig{CAData: c.CAData}}
	if c.Entra {
		tok, err := cred.GetToken(ctx, policy.TokenRequestOptions{Scopes: []string{ServerAppID + "/.default"}, TenantID: c.TenantID})
		if err != nil {
			return nil, fmt.Errorf("get Entra token for AKS: %w", err)
		}
		cfg.BearerToken = tok.Token
		return cfg, nil
	}
	if c.User == nil {
		return nil, fmt.Errorf("no user credentials in kubeconfig")
	}
	cfg.CertData = c.User.ClientCertificateData
	cfg.KeyData = c.User.ClientKeyData
	cfg.BearerToken = c.User.Token
	return cfg, nil
}

// AuthInfo is the kubeconfig user for c: kubelogin via the Azure CLI for Entra
// clusters (what 'kubelogin convert-kubeconfig -l azurecli' produces), or the
// local-account credentials ARM returned (as 'az aks get-credentials' writes).
func AuthInfo(c Cluster) *clientcmdapi.AuthInfo {
	if !c.Entra {
		return c.User.DeepCopy()
	}
	return &clientcmdapi.AuthInfo{
		Exec: &clientcmdapi.ExecConfig{
			APIVersion: "client.authentication.k8s.io/v1beta1",
			Command:    "kubelogin",
			Args: []string{"get-token", "--login", "azurecli",
				"--server-id", ServerAppID, "--tenant-id", c.TenantID},
			InteractiveMode: clientcmdapi.IfAvailableExecInteractiveMode,
		},
	}
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
