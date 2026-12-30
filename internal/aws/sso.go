package aws

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/sso"
	ssotypes "github.com/aws/aws-sdk-go-v2/service/sso/types"
	"gopkg.in/ini.v1"
)

// AccountRoles is one SSO account and the roles the user can use in it.
type AccountRoles struct {
	AccountID   string
	AccountName string
	Roles       []string
}

// SSOAccess lists accounts/roles and issues role credentials straight from the
// cached SSO access token, without needing a profile per role or the AWS CLI.
type SSOAccess struct {
	client *sso.Client
	token  string

	mu    sync.Mutex
	creds map[string]aws.Credentials // accountID/role -> credentials
}

// NewSSOAccess builds an SSOAccess from this org's cached SSO token.
func (p *Provider) NewSSOAccess(ctx context.Context) (*SSOAccess, error) {
	if p.ssoStartURL == "" {
		return nil, fmt.Errorf("SSO start URL not configured. Run 'cloudctx aws init' first")
	}
	token, err := p.getAccessToken(p.ssoStartURL)
	if err != nil {
		return nil, err
	}
	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion(p.ssoRegion))
	if err != nil {
		return nil, fmt.Errorf("failed to load AWS config: %w", err)
	}
	return &SSOAccess{client: sso.NewFromConfig(cfg), token: token, creds: map[string]aws.Credentials{}}, nil
}

// ListAccountRoles returns every account and role the SSO user can access, sorted by account name.
func (s *SSOAccess) ListAccountRoles(ctx context.Context) ([]AccountRoles, error) {
	var accounts []ssotypes.AccountInfo
	var next *string
	for {
		out, err := s.client.ListAccounts(ctx, &sso.ListAccountsInput{AccessToken: aws.String(s.token), NextToken: next})
		if err != nil {
			return nil, fmt.Errorf("failed to list SSO accounts (try 'cloudctx aws login'): %w", err)
		}
		accounts = append(accounts, out.AccountList...)
		if out.NextToken == nil {
			break
		}
		next = out.NextToken
	}

	result := make([]AccountRoles, len(accounts))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 8)
	for i, a := range accounts {
		wg.Add(1)
		go func(i int, a ssotypes.AccountInfo) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			ar := AccountRoles{AccountID: aws.ToString(a.AccountId), AccountName: aws.ToString(a.AccountName)}
			var next *string
			for {
				out, err := s.client.ListAccountRoles(ctx, &sso.ListAccountRolesInput{
					AccessToken: aws.String(s.token), AccountId: a.AccountId, NextToken: next,
				})
				if err != nil {
					break
				}
				for _, r := range out.RoleList {
					ar.Roles = append(ar.Roles, aws.ToString(r.RoleName))
				}
				if out.NextToken == nil {
					break
				}
				next = out.NextToken
			}
			sort.Strings(ar.Roles)
			result[i] = ar
		}(i, a)
	}
	wg.Wait()

	sort.Slice(result, func(i, j int) bool { return result[i].AccountName < result[j].AccountName })
	return result, nil
}

// RoleConfig returns an AWS config for accountID/role in region, using short-lived SSO role credentials.
func (s *SSOAccess) RoleConfig(ctx context.Context, accountID, role, region string) (aws.Config, error) {
	key := accountID + "/" + role
	s.mu.Lock()
	c, ok := s.creds[key]
	s.mu.Unlock()
	if !ok {
		out, err := s.client.GetRoleCredentials(ctx, &sso.GetRoleCredentialsInput{
			AccessToken: aws.String(s.token), AccountId: aws.String(accountID), RoleName: aws.String(role),
		})
		if err != nil {
			return aws.Config{}, fmt.Errorf("get credentials for %s: %w", key, err)
		}
		rc := out.RoleCredentials
		c = aws.Credentials{
			AccessKeyID:     aws.ToString(rc.AccessKeyId),
			SecretAccessKey: aws.ToString(rc.SecretAccessKey),
			SessionToken:    aws.ToString(rc.SessionToken),
		}
		s.mu.Lock()
		s.creds[key] = c
		s.mu.Unlock()
	}
	return aws.Config{
		Region:      region,
		Credentials: credentials.NewStaticCredentialsProvider(c.AccessKeyID, c.SecretAccessKey, c.SessionToken),
	}, nil
}

// OrgKey returns the org this provider operates on ("" for legacy single-org).
func (p *Provider) OrgKey() string { return p.orgKey }

// DefaultRegion returns the org's default region.
func (p *Provider) DefaultRegion() string { return p.defaultRegion }

// ProfileName returns the ~/.aws/config profile name 'cloudctx aws sync' writes for account/role.
func (p *Provider) ProfileName(accountName, roleName string) string {
	return p.buildProfileName(accountName, roleName)
}

// ProfileNames returns the set of profile names currently in ~/.aws/config.
func (p *Provider) ProfileNames() map[string]bool {
	names := map[string]bool{}
	if _, err := os.Stat(p.awsConfigPath()); err != nil {
		return names
	}
	cfg, err := ini.Load(p.awsConfigPath())
	if err != nil {
		return names
	}
	for _, s := range cfg.Sections() {
		if n, ok := strings.CutPrefix(s.Name(), "profile "); ok {
			names[n] = true
		}
	}
	return names
}
