// Package kubeconfig merges cloudctx-managed contexts into a kubeconfig file
// without disturbing anything cloudctx didn't create (or explicitly adopt).
package kubeconfig

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

// ExtensionName marks kubeconfig clusters/users/contexts that cloudctx owns.
// Sync only ever replaces or removes entries carrying it.
const ExtensionName = "cloudctx"

// Marker is stored under ExtensionName on every managed entry.
type Marker struct {
	Managed   bool   `json:"managed"`
	Cloud     string `json:"cloud,omitempty"` // aws | azure; empty means aws (first release)
	Org       string `json:"org,omitempty"`
	AccountID string `json:"accountId"` // AWS account ID or Azure subscription ID
	Region    string `json:"region"`
	Role      string `json:"role,omitempty"`
	Profile   string `json:"profile,omitempty"`
}

func (m Marker) cloud() string {
	if m.Cloud == "" {
		return "aws"
	}
	return m.Cloud
}

// Entry is one context to write.
type Entry struct {
	ContextName string
	// ClusterKey names the cluster and user entries (e.g. "cloudctx:<arn or resource id>").
	ClusterKey string
	Server     string
	CAData     []byte
	AuthInfo   *clientcmdapi.AuthInfo
	Marker     Marker
	// AdoptNames are other names an existing context for this cluster may have
	// (e.g. the bare cluster name when ContextName is prefixed). A non-cloudctx
	// context under one of them that points at the same server is renamed to ContextName.
	AdoptNames []string
}

// MergeInput describes one sync of one cloud/org.
type MergeInput struct {
	Cloud   string
	Org     string
	Entries []Entry
	// Keep lists context names to leave as-is even though they aren't in Entries
	// (e.g. clusters that were unreachable this run).
	Keep map[string]bool
	// Managed entries for this cloud/org are only removed if their account was scanned
	// and (when ScannedRegions is non-nil) their region was scanned.
	ScannedAccounts map[string]bool
	ScannedRegions  map[string]bool
}

// MergeResult reports what changed.
type MergeResult struct {
	Added, Updated, Removed []string
	// Adopted are existing non-cloudctx contexts for the same API server, now managed
	// ("old -> new" when the context was renamed).
	Adopted []string
	// Skipped are contexts not written because a context with that name belongs to
	// something else: a different server, or another cloud/org's sync.
	Skipped []string
	Backup  string
	// Written is false when the merged kubeconfig was identical to the file on disk.
	Written bool
}

// Plan computes the merge without writing anything.
func Plan(path string, in MergeInput) (*clientcmdapi.Config, MergeResult, error) {
	cfg, err := load(path)
	if err != nil {
		return nil, MergeResult{}, err
	}
	var res MergeResult
	owns := func(m Marker) bool { return m.cloud() == in.Cloud && m.Org == in.Org }

	want := map[string]bool{}
	for _, e := range in.Entries {
		want[e.ContextName] = true
	}

	// Remove stale managed contexts for this cloud/org.
	for name, ctx := range cfg.Contexts {
		m, ok := marker(ctx.Extensions)
		if !ok || !owns(m) || want[name] || in.Keep[name] {
			continue
		}
		if !in.ScannedAccounts[m.AccountID] || (in.ScannedRegions != nil && !in.ScannedRegions[m.Region]) {
			continue
		}
		delete(cfg.Contexts, name)
		res.Removed = append(res.Removed, name)
	}

	for _, e := range in.Entries {
		e.Marker.Managed = true
		e.Marker.Cloud = in.Cloud
		e.Marker.Org = in.Org
		ext := func() map[string]runtime.Object {
			return map[string]runtime.Object{ExtensionName: markerObject(e.Marker)}
		}

		var adoptedFrom *clientcmdapi.Context
		if existing, ok := cfg.Contexts[e.ContextName]; ok {
			m, managed := marker(existing.Extensions)
			switch {
			case managed && owns(m):
				res.Updated = append(res.Updated, e.ContextName)
			case !managed && sameServer(cfg, existing, e.Server):
				res.Adopted = append(res.Adopted, e.ContextName)
				adoptedFrom = existing
			default:
				res.Skipped = append(res.Skipped, e.ContextName)
				continue
			}
		} else if old, oldName := findAdoptable(cfg, e); old != nil {
			res.Adopted = append(res.Adopted, oldName+" -> "+e.ContextName)
			adoptedFrom = old
			delete(cfg.Contexts, oldName)
			if cfg.CurrentContext == oldName {
				cfg.CurrentContext = e.ContextName
			}
		} else {
			res.Added = append(res.Added, e.ContextName)
		}

		cfg.Clusters[e.ClusterKey] = &clientcmdapi.Cluster{
			Server:                   e.Server,
			CertificateAuthorityData: e.CAData,
			Extensions:               ext(),
		}
		user := e.AuthInfo.DeepCopy()
		user.Extensions = ext()
		cfg.AuthInfos[e.ClusterKey] = user

		newCtx := &clientcmdapi.Context{Cluster: e.ClusterKey, AuthInfo: e.ClusterKey, Extensions: ext()}
		if adoptedFrom != nil {
			newCtx.Namespace = adoptedFrom.Namespace // keep the user's default namespace
		} else if old, ok := cfg.Contexts[e.ContextName]; ok {
			newCtx.Namespace = old.Namespace
		}
		cfg.Contexts[e.ContextName] = newCtx
		if adoptedFrom != nil {
			dropIfUnreferenced(cfg, adoptedFrom.Cluster, adoptedFrom.AuthInfo)
		}
	}

	pruneOrphans(cfg)

	sort.Strings(res.Added)
	sort.Strings(res.Updated)
	sort.Strings(res.Removed)
	sort.Strings(res.Skipped)
	sort.Strings(res.Adopted)
	return cfg, res, nil
}

// BackupsKept is how many timestamped backups Merge keeps next to the kubeconfig.
const BackupsKept = 5

// Merge applies the plan to path. If the file changes, the previous version is first
// saved as <path>.cloudctx.<timestamp>.bak, keeping the newest BackupsKept backups.
func Merge(path string, in MergeInput) (MergeResult, error) {
	cfg, res, err := Plan(path, in)
	if err != nil {
		return res, err
	}
	out, err := clientcmd.Write(*cfg)
	if err != nil {
		return res, fmt.Errorf("encode kubeconfig: %w", err)
	}
	old, readErr := os.ReadFile(path)
	if readErr == nil && bytes.Equal(old, out) {
		return res, nil // nothing changed: no write, no backup
	}
	if readErr == nil {
		if res.Backup, err = backup(path, old); err != nil {
			return res, err
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return res, err
	}
	if err := os.WriteFile(path, out, 0o600); err != nil {
		return res, fmt.Errorf("write kubeconfig: %w", err)
	}
	res.Written = true
	return res, nil
}

// backup writes data to a new timestamped backup and prunes old ones.
func backup(path string, data []byte) (string, error) {
	name := path + ".cloudctx." + time.Now().Format("20060102-150405.000") + ".bak"
	if err := os.WriteFile(name, data, 0o600); err != nil {
		return "", fmt.Errorf("backup kubeconfig: %w", err)
	}
	existing, _ := filepath.Glob(path + ".cloudctx.*.bak")
	sort.Strings(existing) // timestamps sort chronologically
	for len(existing) > BackupsKept {
		_ = os.Remove(existing[0])
		existing = existing[1:]
	}
	return name, nil
}

// ManagedContexts returns the managed context names (and markers) in path.
func ManagedContexts(path string) (map[string]Marker, error) {
	cfg, err := load(path)
	if err != nil {
		return nil, err
	}
	out := map[string]Marker{}
	for name, ctx := range cfg.Contexts {
		if m, ok := marker(ctx.Extensions); ok {
			out[name] = m
		}
	}
	return out, nil
}

func load(path string) (*clientcmdapi.Config, error) {
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return clientcmdapi.NewConfig(), nil
	}
	cfg, err := clientcmd.LoadFromFile(path)
	if err != nil {
		return nil, fmt.Errorf("load kubeconfig %s: %w", path, err)
	}
	return cfg, nil
}

// pruneOrphans removes managed clusters/users no longer referenced by any context.
func pruneOrphans(cfg *clientcmdapi.Config) {
	usedClusters, usedUsers := map[string]bool{}, map[string]bool{}
	for _, ctx := range cfg.Contexts {
		usedClusters[ctx.Cluster] = true
		usedUsers[ctx.AuthInfo] = true
	}
	for name, c := range cfg.Clusters {
		if _, ok := marker(c.Extensions); ok && !usedClusters[name] {
			delete(cfg.Clusters, name)
		}
	}
	for name, u := range cfg.AuthInfos {
		if _, ok := marker(u.Extensions); ok && !usedUsers[name] {
			delete(cfg.AuthInfos, name)
		}
	}
}

// findAdoptable returns a non-cloudctx context under one of e.AdoptNames that
// points at e's server, and its name.
func findAdoptable(cfg *clientcmdapi.Config, e Entry) (*clientcmdapi.Context, string) {
	for _, name := range e.AdoptNames {
		if name == e.ContextName {
			continue
		}
		ctx, ok := cfg.Contexts[name]
		if !ok {
			continue
		}
		if _, managed := marker(ctx.Extensions); !managed && sameServer(cfg, ctx, e.Server) {
			return ctx, name
		}
	}
	return nil, ""
}

// sameServer reports whether ctx's cluster has the given API server URL
// (ignoring case, a trailing slash, and an explicit :443).
func sameServer(cfg *clientcmdapi.Config, ctx *clientcmdapi.Context, endpoint string) bool {
	c, ok := cfg.Clusters[ctx.Cluster]
	if !ok {
		return false
	}
	return normServer(c.Server) == normServer(endpoint)
}

func normServer(s string) string {
	s = strings.TrimRight(strings.ToLower(s), "/")
	return strings.TrimSuffix(s, ":443")
}

// dropIfUnreferenced removes the cluster/user an adopted context used to point at,
// once no remaining context references them.
func dropIfUnreferenced(cfg *clientcmdapi.Config, cluster, user string) {
	for _, c := range cfg.Contexts {
		if c.Cluster == cluster {
			cluster = ""
		}
		if c.AuthInfo == user {
			user = ""
		}
	}
	if cluster != "" {
		delete(cfg.Clusters, cluster)
	}
	if user != "" {
		delete(cfg.AuthInfos, user)
	}
}

func markerObject(m Marker) runtime.Object {
	raw, _ := json.Marshal(m)
	return &runtime.Unknown{Raw: raw, ContentType: runtime.ContentTypeJSON}
}

func marker(ext map[string]runtime.Object) (Marker, bool) {
	obj, ok := ext[ExtensionName]
	if !ok {
		return Marker{}, false
	}
	var raw []byte
	switch o := obj.(type) {
	case *runtime.Unknown:
		raw = o.Raw
	default:
		var err error
		if raw, err = json.Marshal(o); err != nil {
			return Marker{}, false
		}
	}
	var m Marker
	if json.Unmarshal(raw, &m) != nil || !m.Managed {
		return Marker{}, false
	}
	return m, true
}
