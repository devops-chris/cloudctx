package cmd

import (
	"context"
	"fmt"
	"os/exec"
	"sort"
	"strings"
	"sync"

	"github.com/charmbracelet/huh/spinner"
	"github.com/devops-chris/clihq/ui"
	"github.com/devops-chris/cloudctx/internal/aks"
	"github.com/devops-chris/cloudctx/internal/azure"
	"github.com/devops-chris/cloudctx/internal/kube"
	"github.com/devops-chris/cloudctx/internal/kubeconfig"
	"github.com/spf13/cobra"
)

var aksSubscriptions []string

var azureAKSCmd = &cobra.Command{
	Use:   "aks",
	Short: "Sync AKS clusters into your kubeconfig",
	Long: `Discover AKS clusters across your Azure subscriptions and write kubeconfig contexts for them.

Run 'cloudctx azure aks sync' to scan; see its help for details.`,
}

var azureAKSSyncCmd = &cobra.Command{
	Use:   "sync [--subscription NAME|ID]...",
	Short: "Discover AKS clusters and write kubeconfig contexts for the ones you can use",
	Long: `Discover AKS clusters in every enabled subscription and test whether you can use them.

Using your Azure CLI login, cloudctx lists AKS clusters per subscription and fetches each
cluster's user kubeconfig (as 'az aks get-credentials' does). It then asks each cluster
what you can do (SelfSubjectAccessReview):

  admin           can do anything
  read            can list pods in all namespaces
  limited         authenticated, but less than read
  denied          signed in, but no Kubernetes RBAC / Azure RBAC grant
  no-credentials  Azure refused listClusterUserCredential (no Cluster User role)
  unreachable     API server didn't answer (private cluster and no VPN, or timeout)

One context per usable cluster is written to your kubeconfig, named
<subscription>/<cluster> (e.g. wmt-prod/eus-prod). Use --prefix=false, or
azure.aks_context_prefix: false in config, for bare cluster names.
Entra ID clusters authenticate with 'kubelogin get-token --login azurecli' (install
kubelogin: brew install Azure/kubelogin/kubelogin). Local-account clusters get the
credentials Azure returns embedded, as 'az aks get-credentials' does.

An existing context with that name, or the bare cluster name (e.g. one made by
'az aks get-credentials'), is adopted if it points at the same API server: it's renamed
if needed, keeping its namespace and current-context. Otherwise that cluster is skipped. After
that, only cloudctx-managed entries are replaced or removed; contexts for unreachable
clusters are kept, and the previous kubeconfig is saved to <kubeconfig>.cloudctx.<timestamp>.bak (newest 5 kept).

Examples:
  cloudctx azure aks sync
  cloudctx azure aks sync --subscription my-sub --dry-run`,
	RunE: runAzureAKSSync,
}

func init() {
	azureCmd.AddCommand(azureAKSCmd)
	azureAKSCmd.AddCommand(azureAKSSyncCmd)
	azureAKSSyncCmd.Flags().StringSliceVar(&aksSubscriptions, "subscription", nil,
		"Only scan these subscriptions (name or ID; repeatable or comma-separated)")
	addKubeSyncFlags(azureAKSSyncCmd, true, "subscription")
}

type aksScanResult struct {
	Cluster aks.Cluster
	Row     kubeClusterResult
}

type aksScanReport struct {
	Results         []aksScanResult
	ScannedAccounts map[string]bool
	Failed          []string // subscriptions where listing clusters failed
}

func runAzureAKSSync(cmd *cobra.Command, args []string) error {
	cmd.SilenceUsage = true
	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}

	p := azure.NewProvider(cfg.Azure.DefaultLocation)
	subs, err := p.Subscriptions()
	if err != nil {
		return err
	}
	subs = filterSubscriptions(subs, aksSubscriptions)
	if len(subs) == 0 {
		fmt.Println(ui.Warning("No matching enabled subscriptions"))
		return nil
	}

	var report *aksScanReport
	var scanErr error
	_ = spinner.New().
		Title(fmt.Sprintf("Scanning AKS clusters in %d subscription(s)...", len(subs))).
		Action(func() { report, scanErr = aksScan(ctx, subs) }).
		Run()
	if scanErr != nil {
		return scanErr
	}

	fmt.Println()
	fmt.Println(ui.SectionHeader("AKS clusters"))
	fmt.Println()
	rows := make([]kubeClusterResult, len(report.Results))
	for i, r := range report.Results {
		rows[i] = r.Row
	}
	if len(rows) == 0 {
		fmt.Println(ui.Warning("No AKS clusters found"))
	} else {
		printKubeReport(rows, "Subscription")
	}
	if len(report.Failed) > 0 {
		fmt.Println(ui.Warningf("Couldn't list clusters in %d subscription(s): %s",
			len(report.Failed), strings.Join(report.Failed, "; ")))
		fmt.Println(ui.Subtle("If the error mentions sign-in or tokens, run 'cloudctx azure login'."))
	}

	in := kubeconfig.MergeInput{
		Cloud:           "azure",
		Keep:            map[string]bool{},
		ScannedAccounts: report.ScannedAccounts,
	}
	names := kubeContextNames(rows, kubePrefix(cmd, cfg.Azure.AKSContextPrefix, true))
	needKubelogin := false
	for i, r := range report.Results {
		b := r.Row.best()
		if !b.Access.Usable() {
			if b.Access.Inconclusive() {
				in.Keep[names[i]] = true
			}
			continue
		}
		c := r.Cluster
		needKubelogin = needKubelogin || c.Entra
		in.Entries = append(in.Entries, kubeconfig.Entry{
			ContextName: names[i],
			ClusterKey:  "cloudctx:" + strings.ToLower(c.ID),
			Server:      c.Server,
			CAData:      c.CAData,
			AuthInfo:    aks.AuthInfo(c),
			Marker:      kubeconfig.Marker{AccountID: c.SubscriptionID, Region: c.Location, Role: r.Row.Auth},
			AdoptNames:  []string{c.Name},
		})
	}

	if err := applyKubeconfig(in); err != nil {
		return err
	}
	if needKubelogin {
		warnKubelogin()
	}
	fmt.Println()
	return nil
}

func filterSubscriptions(subs []azure.Subscription, want []string) []azure.Subscription {
	if len(want) == 0 {
		return subs
	}
	var out []azure.Subscription
	for _, s := range subs {
		for _, w := range want {
			if strings.EqualFold(s.ID, w) || strings.EqualFold(s.Name, w) {
				out = append(out, s)
				break
			}
		}
	}
	return out
}

func aksScan(ctx context.Context, subs []azure.Subscription) (*aksScanReport, error) {
	creds := aks.NewCredentials()
	report := &aksScanReport{ScannedAccounts: map[string]bool{}}
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, 8)

	var clusters []aks.Cluster
	for _, s := range subs {
		wg.Add(1)
		go func(s azure.Subscription) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			cred, err := creds.For(s.TenantID)
			if err == nil {
				var found []aks.Cluster
				found, err = aks.Discover(ctx, cred, aks.Subscription{ID: s.ID, Name: s.Name, TenantID: s.TenantID})
				if err == nil {
					mu.Lock()
					report.ScannedAccounts[s.ID] = true
					clusters = append(clusters, found...)
					mu.Unlock()
					return
				}
			}
			mu.Lock()
			report.Failed = append(report.Failed, fmt.Sprintf("%s (%s)", s.Name, firstLine(err.Error())))
			mu.Unlock()
		}(s)
	}
	wg.Wait()

	results := make([]aksScanResult, len(clusters))
	for i, c := range clusters {
		auth := "local"
		if c.Entra {
			auth = "entra"
		}
		results[i] = aksScanResult{Cluster: c, Row: kubeClusterResult{
			Name: c.Name, Account: c.SubscriptionName, Region: c.Location, Private: c.Private, Auth: auth,
		}}
		wg.Add(1)
		go func(i int, c aks.Cluster) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			r := kubeRoleResult{Role: results[i].Row.Auth}
			switch {
			case c.CredErr != nil:
				r.Access = kube.AccessNoCredentials
			default:
				cred, err := creds.For(c.TenantID)
				if err == nil {
					restCfg, err2 := aks.RESTConfig(ctx, cred, c)
					if err2 == nil {
						r.Access, r.Err = kube.Probe(ctx, restCfg, kubeTimeout)
					} else {
						err = err2
					}
				}
				if err != nil {
					r.Err = err
				}
			}
			results[i].Row.Roles = []kubeRoleResult{r}
		}(i, c)
	}
	wg.Wait()

	sort.Slice(results, func(i, j int) bool {
		a, b := results[i].Cluster, results[j].Cluster
		if a.SubscriptionName != b.SubscriptionName {
			return a.SubscriptionName < b.SubscriptionName
		}
		return a.Name < b.Name
	})
	sort.Strings(report.Failed)
	report.Results = results
	return report, nil
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > 160 {
		s = s[:157] + "..."
	}
	return s
}

// warnKubelogin checks that Azure's kubelogin is on PATH. Homebrew core's
// "kubelogin" is a different tool (int128/kubelogin) that can't do AKS.
func warnKubelogin() {
	const install = "brew install Azure/kubelogin/kubelogin  (not 'brew install kubelogin', a different tool)"
	if _, err := exec.LookPath("kubelogin"); err != nil {
		warnMissingBinary("kubelogin", install)
		return
	}
	out, _ := exec.Command("kubelogin", "get-token", "--help").CombinedOutput()
	if !strings.Contains(string(out), "server-id") {
		fmt.Println(ui.Warning("The 'kubelogin' on your PATH isn't Azure's kubelogin (likely int128/kubelogin); AKS contexts won't authenticate."))
		fmt.Println(ui.Subtle("Install Azure's: " + install))
	}
}
