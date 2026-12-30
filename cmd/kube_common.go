package cmd

import (
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/devops-chris/clihq/ui"
	"github.com/devops-chris/cloudctx/internal/kube"
	"github.com/devops-chris/cloudctx/internal/kubeconfig"
	"github.com/spf13/cobra"
	"k8s.io/client-go/tools/clientcmd"
)

// Flags shared by 'aws eks sync' and 'azure aks sync'.
var (
	kubeDryRun     bool
	kubeTimeout    time.Duration
	kubeKubeconfig string
	kubePrefixFlag bool
)

func addKubeSyncFlags(c *cobra.Command, prefixDefault bool, prefixWhat string) {
	c.Flags().BoolVar(&kubePrefixFlag, "prefix", prefixDefault,
		"Name contexts <"+prefixWhat+">/<cluster> instead of <cluster> (--prefix=false to turn off)")
	c.Flags().BoolVar(&kubeDryRun, "dry-run", false, "Scan and show results without writing the kubeconfig")
	c.Flags().DurationVar(&kubeTimeout, "timeout", 5*time.Second, "Per-request timeout when probing a cluster API")
	c.Flags().StringVar(&kubeKubeconfig, "kubeconfig", clientcmd.RecommendedHomeFile, "Kubeconfig file to update")
}

type kubeRoleResult struct {
	Role   string
	Access kube.Access
	Err    error
}

// kubeClusterResult is one row of the access table.
type kubeClusterResult struct {
	Name    string
	Account string
	Region  string
	Private bool
	// Auth is shown instead of the role list for single-identity clouds (AKS: "entra"/"local").
	Auth  string
	Roles []kubeRoleResult // sorted by role name
}

// best returns the strongest result; ties go to the first role alphabetically.
func (c kubeClusterResult) best() kubeRoleResult {
	var b kubeRoleResult
	for i, r := range c.Roles {
		if i == 0 || r.Access > b.Access {
			b = r
		}
	}
	return b
}

func printKubeReport(rows []kubeClusterResult, accountLabel string) {
	singleIdentity := len(rows) > 0 && rows[0].Auth != ""
	headers := []string{"Cluster", accountLabel, "Region", "Context role", "Role access"}
	if singleIdentity {
		headers = []string{"Cluster", accountLabel, "Location", "Auth", "Access"}
	}

	var table [][]string
	var errs []string
	for _, c := range rows {
		b := c.best()
		col4 := ui.Subtle("—")
		if singleIdentity {
			col4 = c.Auth
		} else if b.Access.Usable() {
			col4 = ui.Green(b.Role)
		}

		var access string
		switch {
		case b.Access == kube.AccessUnreachable:
			access = ui.Yellow("unreachable")
			if c.Private {
				access += ui.Subtle(" (private endpoint; connect VPN)")
			}
		case singleIdentity:
			access = colorAccess(b.Access)
		default:
			parts := make([]string, 0, len(c.Roles))
			for _, r := range c.Roles {
				parts = append(parts, r.Role+" "+colorAccess(r.Access))
			}
			access = strings.Join(parts, ui.Subtle(" · "))
		}
		for _, r := range c.Roles {
			if r.Err != nil {
				label := c.Name
				if !singleIdentity {
					label += " / " + r.Role
				}
				errs = append(errs, fmt.Sprintf("%s: %v", label, r.Err))
			}
		}
		table = append(table, []string{c.Name, c.Account, c.Region, col4, access})
	}
	fmt.Println(ui.Table(headers, table))
	for _, e := range errs {
		fmt.Println(ui.Subtle("  " + e))
	}
}

func colorAccess(a kube.Access) string {
	switch a {
	case kube.AccessAdmin:
		return ui.Green(a.String())
	case kube.AccessRead, kube.AccessLimited:
		return ui.Cyan(a.String())
	case kube.AccessDenied, kube.AccessNoCredentials:
		return ui.Subtle(a.String())
	case kube.AccessUnreachable:
		return ui.Yellow(a.String())
	default:
		return ui.Red(a.String())
	}
}

// kubeContextNames names each cluster's context <account>/<cluster> when prefix
// is set, else <cluster> (still prefixing names shared by more than one cluster).
func kubeContextNames(rows []kubeClusterResult, prefix bool) []string {
	count := map[string]int{}
	for _, r := range rows {
		count[r.Name]++
	}
	names := make([]string, len(rows))
	for i, r := range rows {
		names[i] = r.Name
		if prefix || count[r.Name] > 1 {
			names[i] = kubeSlug(r.Account) + "/" + r.Name
		}
	}
	return names
}

// kubeSlug lowercases and dashes an account/subscription name: "WMT Prod" -> "wmt-prod".
func kubeSlug(s string) string {
	return strings.Join(strings.Fields(strings.ToLower(s)), "-")
}

// kubePrefix resolves --prefix, then the config setting, then the cloud's default.
func kubePrefix(c *cobra.Command, configured *bool, def bool) bool {
	if c.Flags().Changed("prefix") {
		return kubePrefixFlag
	}
	if configured != nil {
		return *configured
	}
	return def
}

// applyKubeconfig writes (or, with --dry-run, plans) the merge and prints what changed.
func applyKubeconfig(in kubeconfig.MergeInput) error {
	var res kubeconfig.MergeResult
	var err error
	if kubeDryRun {
		_, res, err = kubeconfig.Plan(kubeKubeconfig, in)
	} else {
		res, err = kubeconfig.Merge(kubeKubeconfig, in)
	}
	if err != nil {
		return err
	}

	fmt.Println()
	for _, n := range res.Added {
		fmt.Println(ui.Successf("+ %s", n))
	}
	for _, n := range res.Adopted {
		fmt.Println(ui.Infof("~ %s adopted (existing context for the same cluster)", n))
	}
	for _, n := range res.Removed {
		fmt.Println(ui.Warningf("- %s", n))
	}
	for _, n := range res.Skipped {
		fmt.Println(ui.Warningf("! %s skipped: a context with this name already points at another cluster", n))
	}
	outcome := "written to " + kubeKubeconfig
	switch {
	case kubeDryRun:
		outcome = "would be written to " + kubeKubeconfig
	case !res.Written:
		outcome = kubeKubeconfig + " already up to date"
	}
	fmt.Println(ui.Subtlef("%d added, %d adopted, %d updated, %d removed — %s",
		len(res.Added), len(res.Adopted), len(res.Updated), len(res.Removed), outcome))
	if res.Backup != "" {
		fmt.Println(ui.Subtlef("Previous kubeconfig saved to %s (newest %d kept)", res.Backup, kubeconfig.BackupsKept))
	}
	return nil
}

func warnMissingBinary(name, install string) {
	if _, err := exec.LookPath(name); err != nil {
		fmt.Println(ui.Warningf("'%s' is not on your PATH; the new contexts need it to authenticate.", name))
		fmt.Println(ui.Subtle("Install it: " + install))
	}
}
