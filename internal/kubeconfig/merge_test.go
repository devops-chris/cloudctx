package kubeconfig

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

func entry(ctx, name, account, region string) Entry {
	return Entry{
		ContextName: ctx,
		ClusterKey:  "cloudctx:arn:aws:eks:" + region + ":" + account + ":cluster/" + name,
		Server:      "https://" + name + ".example",
		CAData:      []byte("ca"),
		AuthInfo: &clientcmdapi.AuthInfo{Exec: &clientcmdapi.ExecConfig{
			APIVersion: "client.authentication.k8s.io/v1beta1", Command: "aws",
			Env: []clientcmdapi.ExecEnvVar{{Name: "AWS_PROFILE", Value: "pt/acct:admin"}},
		}},
		Marker: Marker{AccountID: account, Region: region, Role: "Admin", Profile: "pt/acct:admin"},
	}
}

func TestMergeLifecycle(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config")

	hand := clientcmdapi.NewConfig()
	// Hand-made context whose name collides but points elsewhere: must be skipped.
	hand.Clusters["mine"] = &clientcmdapi.Cluster{Server: "https://mine"}
	hand.AuthInfos["mine"] = &clientcmdapi.AuthInfo{Token: "t"}
	hand.Contexts["handmade"] = &clientcmdapi.Context{Cluster: "mine", AuthInfo: "mine"}
	hand.CurrentContext = "handmade"
	// Pre-existing context for the same server as cluster "a" (with :443): adopted.
	hand.Clusters["arn-a"] = &clientcmdapi.Cluster{Server: "https://A.example:443/"}
	hand.AuthInfos["arn-a"] = &clientcmdapi.AuthInfo{Token: "old"}
	hand.Contexts["a"] = &clientcmdapi.Context{Cluster: "arn-a", AuthInfo: "arn-a", Namespace: "kube-system"}
	if err := clientcmd.WriteToFile(*hand, path); err != nil {
		t.Fatal(err)
	}

	scanned := map[string]bool{"111": true}
	regions := map[string]bool{"us-east-1": true}
	res, err := Merge(path, MergeInput{
		Cloud: "aws", Org: "pt",
		Entries: []Entry{
			entry("a", "a", "111", "us-east-1"),
			entry("b", "b", "111", "us-east-1"),
			entry("handmade", "handmade", "111", "us-east-1"),
		},
		ScannedAccounts: scanned, ScannedRegions: regions,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Added) != 1 || len(res.Adopted) != 1 || len(res.Skipped) != 1 || res.Backup == "" {
		t.Fatalf("first merge: %+v", res)
	}

	got, _ := ManagedContexts(path)
	if m, ok := got["a"]; !ok || m.Profile != "pt/acct:admin" || m.Region != "us-east-1" || m.Cloud != "aws" {
		t.Fatalf("marker did not round-trip: %+v", got)
	}
	adopted, _ := clientcmd.LoadFromFile(path)
	if adopted.Contexts["a"].Namespace != "kube-system" {
		t.Error("adopted context lost its namespace")
	}
	if _, ok := adopted.Clusters["arn-a"]; ok {
		t.Error("adopted context's old cluster entry not cleaned up")
	}
	data, _ := os.ReadFile(path)
	if !strings.Contains(string(data), "AWS_PROFILE") || !strings.Contains(string(data), "current-context: handmade") {
		t.Fatalf("unexpected kubeconfig:\n%s", data)
	}

	// Another cloud's sync with a clashing name must not take over or remove aws contexts.
	res, err = Merge(path, MergeInput{
		Cloud:           "azure",
		Entries:         []Entry{entry("b", "b-aks", "sub-1", "eastus")},
		ScannedAccounts: map[string]bool{"sub-1": true, "111": true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(res.Skipped, ",") != "b" || len(res.Removed) != 0 {
		t.Fatalf("cross-cloud merge: %+v", res)
	}

	// a is unreachable (kept), b is gone (removed), c in an unscanned region untouched.
	if _, err := Merge(path, MergeInput{
		Cloud: "aws", Org: "pt",
		Entries:         []Entry{entry("c", "c", "111", "us-west-2")},
		ScannedAccounts: scanned, ScannedRegions: map[string]bool{"us-west-2": true},
	}); err != nil {
		t.Fatal(err)
	}
	res, err = Merge(path, MergeInput{
		Cloud: "aws", Org: "pt",
		Keep:            map[string]bool{"a": true},
		ScannedAccounts: scanned, ScannedRegions: regions,
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(res.Removed, ",") != "b" {
		t.Fatalf("removed %v", res.Removed)
	}
	cfg, _ := clientcmd.LoadFromFile(path)
	for _, want := range []string{"a", "c", "handmade"} {
		if _, ok := cfg.Contexts[want]; !ok {
			t.Errorf("context %s missing", want)
		}
	}
	if _, ok := cfg.Clusters["cloudctx:arn:aws:eks:us-east-1:111:cluster/b"]; ok {
		t.Error("orphaned cluster b not pruned")
	}
	if _, ok := cfg.Clusters["mine"]; !ok {
		t.Error("hand-made cluster removed")
	}
}

func TestLegacyMarkerIsAWS(t *testing.T) {
	if (Marker{}).cloud() != "aws" {
		t.Fatal("markers from the first release (no cloud field) must count as aws")
	}
}

func TestAdoptRenamesBareContext(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config")
	hand := clientcmdapi.NewConfig()
	hand.Clusters["eus-prod"] = &clientcmdapi.Cluster{Server: "https://eus-prod.hcp.eastus.azmk8s.io:443"}
	hand.AuthInfos["clusterUser_rg_eus-prod"] = &clientcmdapi.AuthInfo{Token: "x"}
	hand.Contexts["eus-prod"] = &clientcmdapi.Context{Cluster: "eus-prod", AuthInfo: "clusterUser_rg_eus-prod", Namespace: "apps"}
	hand.CurrentContext = "eus-prod"
	if err := clientcmd.WriteToFile(*hand, path); err != nil {
		t.Fatal(err)
	}

	e := Entry{
		ContextName: "wmt-prod/eus-prod",
		ClusterKey:  "cloudctx:/subscriptions/s/resourcegroups/rg/providers/microsoft.containerservice/managedclusters/eus-prod",
		Server:      "https://eus-prod.hcp.eastus.azmk8s.io:443",
		CAData:      []byte("ca"),
		AuthInfo:    &clientcmdapi.AuthInfo{Exec: &clientcmdapi.ExecConfig{Command: "kubelogin", APIVersion: "client.authentication.k8s.io/v1beta1"}},
		Marker:      Marker{AccountID: "s", Region: "eastus"},
		AdoptNames:  []string{"eus-prod"},
	}
	res, err := Merge(path, MergeInput{Cloud: "azure", Entries: []Entry{e}, ScannedAccounts: map[string]bool{"s": true}})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(res.Adopted, ",") != "eus-prod -> wmt-prod/eus-prod" || len(res.Added) != 0 {
		t.Fatalf("result: %+v", res)
	}
	cfg, _ := clientcmd.LoadFromFile(path)
	if _, ok := cfg.Contexts["eus-prod"]; ok {
		t.Error("old bare context still present")
	}
	if cfg.CurrentContext != "wmt-prod/eus-prod" || cfg.Contexts["wmt-prod/eus-prod"].Namespace != "apps" {
		t.Errorf("current-context/namespace not carried over: %q %+v", cfg.CurrentContext, cfg.Contexts["wmt-prod/eus-prod"])
	}
	if len(cfg.Clusters) != 1 || len(cfg.AuthInfos) != 1 {
		t.Errorf("old az entries not cleaned up: %d clusters, %d users", len(cfg.Clusters), len(cfg.AuthInfos))
	}
}

func TestBackupsRotateAndSkipNoOps(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config")
	if err := clientcmd.WriteToFile(*clientcmdapi.NewConfig(), path); err != nil {
		t.Fatal(err)
	}
	in := func(i int) MergeInput {
		return MergeInput{Cloud: "aws", Org: "pt", ScannedAccounts: map[string]bool{"111": true},
			Entries: []Entry{entry("c", fmt.Sprintf("c%d", i), "111", "us-east-1")}}
	}
	for i := 0; i < BackupsKept+3; i++ {
		if _, err := Merge(path, in(i)); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Millisecond)
	}
	baks, _ := filepath.Glob(path + ".cloudctx.*.bak")
	if len(baks) != BackupsKept {
		t.Fatalf("want %d backups, got %d", BackupsKept, len(baks))
	}
	// Re-running the last sync changes nothing: no new backup.
	res, err := Merge(path, in(BackupsKept+2))
	if err != nil {
		t.Fatal(err)
	}
	after, _ := filepath.Glob(path + ".cloudctx.*.bak")
	if res.Backup != "" || strings.Join(after, ",") != strings.Join(baks, ",") {
		t.Fatalf("no-op merge made a backup: %q", res.Backup)
	}
}
