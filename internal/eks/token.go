package eks

import (
	"context"
	"encoding/base64"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"k8s.io/client-go/rest"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

// Token returns an EKS bearer token (same format as 'aws eks get-token') for clusterName.
func Token(ctx context.Context, cfg aws.Config, clusterName string) (string, error) {
	presigner := sts.NewPresignClient(sts.NewFromConfig(cfg))
	req, err := presigner.PresignGetCallerIdentity(ctx, &sts.GetCallerIdentityInput{}, func(po *sts.PresignOptions) {
		po.ClientOptions = append(po.ClientOptions, sts.WithAPIOptions(
			smithyhttp.AddHeaderValue("x-k8s-aws-id", clusterName),
			smithyhttp.AddHeaderValue("X-Amz-Expires", "60"),
		))
	})
	if err != nil {
		return "", fmt.Errorf("presign token: %w", err)
	}
	return "k8s-aws-v1." + base64.RawURLEncoding.EncodeToString([]byte(req.URL)), nil
}

// RESTConfig returns a client config for c authenticated as the role behind cfg.
func RESTConfig(ctx context.Context, cfg aws.Config, c Cluster) (*rest.Config, error) {
	rcfg := cfg.Copy()
	rcfg.Region = c.Region
	token, err := Token(ctx, rcfg, c.Name)
	if err != nil {
		return nil, err
	}
	return &rest.Config{
		Host:            c.Endpoint,
		BearerToken:     token,
		TLSClientConfig: rest.TLSClientConfig{CAData: c.CAData},
	}, nil
}

// AuthInfo is the kubeconfig user for c: 'aws eks get-token' with the given profile.
func AuthInfo(c Cluster, profile string) *clientcmdapi.AuthInfo {
	return &clientcmdapi.AuthInfo{
		Exec: &clientcmdapi.ExecConfig{
			APIVersion: "client.authentication.k8s.io/v1beta1",
			Command:    "aws",
			Args: []string{"--region", c.Region, "eks", "get-token",
				"--cluster-name", c.Name, "--output", "json"},
			Env:             []clientcmdapi.ExecEnvVar{{Name: "AWS_PROFILE", Value: profile}},
			InteractiveMode: clientcmdapi.IfAvailableExecInteractiveMode,
		},
	}
}
