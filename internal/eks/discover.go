// Package eks discovers EKS clusters, probes which SSO roles can use them, and
// writes kubeconfig contexts for them.
package eks

import (
	"context"
	"encoding/base64"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/eks"
)

// Cluster is an EKS cluster with what's needed to talk to it.
type Cluster struct {
	Name        string
	ARN         string
	Region      string
	Endpoint    string
	CAData      []byte
	AccountID   string
	AccountName string
	// PublicEndpoint is false when the API server is private-only (needs VPN/Twingate).
	PublicEndpoint bool
}

// Discover lists and describes every cluster visible to cfg in each region.
// cfg.Region is overridden per region.
func Discover(ctx context.Context, cfg aws.Config, regions []string, accountID, accountName string) ([]Cluster, error) {
	var clusters []Cluster
	for _, region := range regions {
		rcfg := cfg.Copy()
		rcfg.Region = region
		client := eks.NewFromConfig(rcfg)

		var names []string
		p := eks.NewListClustersPaginator(client, &eks.ListClustersInput{})
		for p.HasMorePages() {
			out, err := p.NextPage(ctx)
			if err != nil {
				return nil, fmt.Errorf("list clusters in %s: %w", region, err)
			}
			names = append(names, out.Clusters...)
		}

		for _, name := range names {
			out, err := client.DescribeCluster(ctx, &eks.DescribeClusterInput{Name: aws.String(name)})
			if err != nil {
				return nil, fmt.Errorf("describe cluster %s in %s: %w", name, region, err)
			}
			c := out.Cluster
			if c == nil || c.Endpoint == nil || c.CertificateAuthority == nil {
				continue // still creating
			}
			ca, err := base64.StdEncoding.DecodeString(aws.ToString(c.CertificateAuthority.Data))
			if err != nil {
				return nil, fmt.Errorf("decode CA for %s: %w", name, err)
			}
			public := true
			if c.ResourcesVpcConfig != nil {
				public = c.ResourcesVpcConfig.EndpointPublicAccess
			}
			clusters = append(clusters, Cluster{
				Name:           name,
				ARN:            aws.ToString(c.Arn),
				Region:         region,
				Endpoint:       aws.ToString(c.Endpoint),
				CAData:         ca,
				AccountID:      accountID,
				AccountName:    accountName,
				PublicEndpoint: public,
			})
		}
	}
	return clusters, nil
}
