package cmd

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/charmbracelet/huh/spinner"
	"github.com/devops-chris/clihq/ui"
	"github.com/devops-chris/cloudctx/internal/aws"
	"github.com/devops-chris/cloudctx/internal/eks"
	"github.com/devops-chris/cloudctx/internal/kube"
	"github.com/devops-chris/cloudctx/internal/kubeconfig"
	"github.com/spf13/cobra"
)

var eksRegions []string

var awsEKSCmd = &cobra.Command{
	Use:   "eks",
	Short: "Sync EKS clusters into your kubeconfig",
	Long: `Discover EKS clusters across your SSO accounts and write kubeconfig contexts for them.

Run 'cloudctx aws eks sync' to scan; see its help for details.`,
}

var awsEKSSyncCmd = &cobra.Command{
	Use:   "sync [--org NAME|all] [--region R]...",
	Short: "Discover EKS clusters and write kubeconfig contexts for roles that work",
	Long: `Discover EKS clusters in every SSO account and test which of your roles can use them.

For each account, cloudctx gets short-lived credentials for your SSO roles (from the
cached 'cloudctx aws login' token), lists clusters in the configured regions, then asks
each cluster what every role in that account can do (SelfSubjectAccessReview):

  admin        can do anything
  read         can list pods in all namespaces
  limited      authenticated, but less than read
  denied       no access entry / aws-auth mapping for this role
  unreachable  API server didn't answer (private endpoint and no VPN, or timeout)

One context per cluster is written to your kubeconfig using the strongest role that
works. Contexts are named <cluster> (or <account>/<cluster> with --prefix, or
eks_context_prefix: true on the org in config). An existing context with that name, or
the bare cluster name, is adopted if it points at the same API server (it's renamed if
needed; namespace and current-context are kept); otherwise the cluster is skipped.
Authentication runs 'aws eks get-token' with AWS_PROFILE set to the profile
'cloudctx aws sync' created for that role, so run that first.

Managed entries carry a 'cloudctx' extension; after adoption, sync only replaces or
removes those. Contexts for clusters that are unreachable this run are kept. The previous
kubeconfig is saved to <kubeconfig>.cloudctx.<timestamp>.bak (newest 5 kept).

Regions come from --region, else aws.organizations.<org>.eks_regions in config, else
the org's default_region.

Examples:
  cloudctx aws eks sync
  cloudctx aws eks sync --region us-east-1 --region us-west-2
  cloudctx aws eks sync --dry-run`,
	RunE: runAWSEKSSync,
}

func init() {
	awsCmd.AddCommand(awsEKSCmd)
	awsEKSCmd.AddCommand(awsEKSSyncCmd)
	awsEKSSyncCmd.Flags().StringSliceVar(&eksRegions, "region", nil, "Region(s) to scan (repeatable or comma-separated)")
	addKubeSyncFlags(awsEKSSyncCmd, false, "account")
}

func runAWSEKSSync(cmd *cobra.Command, args []string) error {
	cmd.SilenceUsage = true
	toSync, err := resolveAWSOrgs()
	if err != nil || len(toSync) == 0 {
		return err
	}

	var failed []string
	for _, orgKey := range toSync {
		prefix := kubePrefix(cmd, cfg.AWSOrgs()[orgKey].EKSContextPrefix, false)
		if err := eksSyncOrg(cmd.Context(), orgKey, prefix); err != nil {
			fmt.Println(ui.Errorf("EKS sync failed for %s: %v", orgKey, err))
			failed = append(failed, orgKey)
		}
	}
	if len(failed) > 0 {
		return fmt.Errorf("eks sync failed for: %s", strings.Join(failed, ", "))
	}
	return nil
}

// eksScanResult pairs a cluster with its probe results.
type eksScanResult struct {
	Cluster eks.Cluster
	Row     kubeClusterResult
}

type eksScanReport struct {
	Results         []eksScanResult
	ScannedAccounts map[string]bool
	NoListAccess    []string // accounts where no role could list clusters
}

func eksSyncOrg(ctx context.Context, orgKey string, prefix bool) error {
	if ctx == nil {
		ctx = context.Background()
	}
	p, ok := getAWSProviderForOrg(orgKey)
	if !ok {
		return fmt.Errorf("unknown org %q", orgKey)
	}
	regions := eksRegions
	if len(regions) == 0 {
		regions = cfg.AWSOrgs()[orgKey].EKSRegions
	}
	if len(regions) == 0 {
		regions = []string{p.DefaultRegion()}
	}

	var report *eksScanReport
	var scanErr error
	_ = spinner.New().
		Title(fmt.Sprintf("Scanning EKS clusters for %s in %s...", orgKey, strings.Join(regions, ", "))).
		Action(func() { report, scanErr = eksScan(ctx, p, regions) }).
		Run()
	if scanErr != nil {
		return fmt.Errorf("%w (try 'cloudctx aws login --org %s')", scanErr, orgKey)
	}

	fmt.Println()
	fmt.Println(ui.SectionHeader(fmt.Sprintf("EKS clusters (org: %s)", orgKey)))
	fmt.Println()
	rows := make([]kubeClusterResult, len(report.Results))
	for i, r := range report.Results {
		rows[i] = r.Row
	}
	if len(rows) == 0 {
		fmt.Println(ui.Warning("No EKS clusters found"))
	} else {
		printKubeReport(rows, "Account")
	}
	if len(report.NoListAccess) > 0 {
		fmt.Println(ui.Subtlef("No role could list clusters in %d account(s): %s",
			len(report.NoListAccess), strings.Join(report.NoListAccess, ", ")))
	}

	profiles := p.ProfileNames()
	in := kubeconfig.MergeInput{
		Cloud:           "aws",
		Org:             p.OrgKey(),
		Keep:            map[string]bool{},
		ScannedAccounts: report.ScannedAccounts,
		ScannedRegions:  map[string]bool{},
	}
	for _, r := range regions {
		in.ScannedRegions[r] = true
	}
	var missingProfiles []string
	names := kubeContextNames(rows, prefix)
	for i, r := range report.Results {
		b := r.Row.best()
		if !b.Access.Usable() {
			if b.Access.Inconclusive() {
				in.Keep[names[i]] = true
			}
			continue
		}
		c := r.Cluster
		profile := p.ProfileName(c.AccountName, b.Role)
		if !profiles[profile] {
			missingProfiles = append(missingProfiles, profile)
		}
		in.Entries = append(in.Entries, kubeconfig.Entry{
			ContextName: names[i],
			ClusterKey:  "cloudctx:" + c.ARN,
			Server:      c.Endpoint,
			CAData:      c.CAData,
			AuthInfo:    eks.AuthInfo(c, profile),
			Marker:      kubeconfig.Marker{AccountID: c.AccountID, Region: c.Region, Role: b.Role, Profile: profile},
			AdoptNames:  []string{c.Name},
		})
	}

	if err := applyKubeconfig(in); err != nil {
		return err
	}
	if len(in.Entries) > 0 {
		warnMissingBinary("aws", "https://docs.aws.amazon.com/cli/latest/userguide/getting-started-install.html")
	}
	if len(missingProfiles) > 0 {
		fmt.Println(ui.Warningf("%d context(s) use AWS profiles that don't exist yet: %s",
			len(missingProfiles), strings.Join(missingProfiles, ", ")))
		fmt.Println(ui.Subtlef("Run 'cloudctx aws sync --org %s' so 'aws eks get-token' can find them.", orgKey))
	}
	fmt.Println()
	return nil
}

func eksScan(ctx context.Context, p *aws.Provider, regions []string) (*eksScanReport, error) {
	access, err := p.NewSSOAccess(ctx)
	if err != nil {
		return nil, err
	}
	accounts, err := access.ListAccountRoles(ctx)
	if err != nil {
		return nil, err
	}

	report := &eksScanReport{ScannedAccounts: map[string]bool{}}
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, 8)

	// Discover: per account, use the first role that can list clusters.
	var clusters []eks.Cluster
	rolesByAccount := map[string][]string{}
	for _, a := range accounts {
		if len(a.Roles) == 0 {
			continue
		}
		rolesByAccount[a.AccountID] = a.Roles
		wg.Add(1)
		go func(a aws.AccountRoles) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			for _, role := range a.Roles {
				rcfg, err := access.RoleConfig(ctx, a.AccountID, role, regions[0])
				if err != nil {
					continue
				}
				found, err := eks.Discover(ctx, rcfg, regions, a.AccountID, a.AccountName)
				if err != nil {
					continue
				}
				mu.Lock()
				report.ScannedAccounts[a.AccountID] = true
				clusters = append(clusters, found...)
				mu.Unlock()
				return
			}
			mu.Lock()
			report.NoListAccess = append(report.NoListAccess, a.AccountName)
			mu.Unlock()
		}(a)
	}
	wg.Wait()

	// Probe: every role in the cluster's account against the cluster.
	results := make([]eksScanResult, len(clusters))
	sem = make(chan struct{}, 16)
	for i, c := range clusters {
		roles := rolesByAccount[c.AccountID]
		results[i] = eksScanResult{Cluster: c, Row: kubeClusterResult{
			Name: c.Name, Account: c.AccountName, Region: c.Region, Private: !c.PublicEndpoint,
			Roles: make([]kubeRoleResult, len(roles)),
		}}
		for j, role := range roles {
			wg.Add(1)
			go func(i, j int, c eks.Cluster, role string) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				r := kubeRoleResult{Role: role}
				rcfg, err := access.RoleConfig(ctx, c.AccountID, role, c.Region)
				if err == nil {
					restCfg, err2 := eks.RESTConfig(ctx, rcfg, c)
					if err2 == nil {
						r.Access, r.Err = kube.Probe(ctx, restCfg, kubeTimeout)
					} else {
						r.Err = err2
					}
				} else {
					r.Err = err
				}
				results[i].Row.Roles[j] = r
			}(i, j, c, role)
		}
	}
	wg.Wait()

	sort.Slice(results, func(i, j int) bool {
		a, b := results[i].Cluster, results[j].Cluster
		if a.AccountName != b.AccountName {
			return a.AccountName < b.AccountName
		}
		if a.Name != b.Name {
			return a.Name < b.Name
		}
		return a.Region < b.Region
	})
	sort.Strings(report.NoListAccess)
	report.Results = results
	return report, nil
}
