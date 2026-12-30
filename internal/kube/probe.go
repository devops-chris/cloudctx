// Package kube asks a Kubernetes API server what the caller can do.
package kube

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"k8s.io/client-go/rest"
)

// Access is what an identity can do on a cluster, as reported by the cluster itself.
type Access int

const (
	// AccessUnknown means the probe errored for a reason other than network or auth.
	AccessUnknown Access = iota
	// AccessNoCredentials means the cloud API wouldn't hand out connection details.
	AccessNoCredentials
	// AccessUnreachable means the API server could not be reached (private endpoint, no VPN, timeout).
	AccessUnreachable
	// AccessDenied means the cluster rejected the identity (no access entry / role binding).
	AccessDenied
	// AccessLimited means the identity is authenticated but can't list pods cluster-wide.
	AccessLimited
	// AccessRead means the identity can list pods in all namespaces.
	AccessRead
	// AccessAdmin means the identity can do anything.
	AccessAdmin
)

func (a Access) String() string {
	switch a {
	case AccessNoCredentials:
		return "no-credentials"
	case AccessUnreachable:
		return "unreachable"
	case AccessDenied:
		return "denied"
	case AccessLimited:
		return "limited"
	case AccessRead:
		return "read"
	case AccessAdmin:
		return "admin"
	default:
		return "error"
	}
}

// Usable reports whether a kubeconfig context with this access is worth writing.
func (a Access) Usable() bool { return a >= AccessLimited }

// Inconclusive reports whether the probe couldn't tell either way, so an existing
// context for the cluster should be kept rather than removed.
func (a Access) Inconclusive() bool { return a == AccessUnreachable || a == AccessUnknown }

var errUnauthorized = errors.New("unauthorized")

// Probe asks the cluster what the identity in cfg can do. Auth and network
// failures come back as AccessDenied / AccessUnreachable, not as errors.
func Probe(ctx context.Context, cfg *rest.Config, timeout time.Duration) (Access, error) {
	c := rest.CopyConfig(cfg)
	c.Timeout = timeout
	client, err := rest.HTTPClientFor(c)
	if err != nil {
		return AccessUnknown, fmt.Errorf("build client: %w", err)
	}

	admin, err := canI(ctx, client, c.Host, "*", "*", "*")
	if err != nil {
		if errors.Is(err, errUnauthorized) {
			return AccessDenied, nil
		}
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			// client.Do failed before a response: DNS, dial, TLS, timeout.
			return AccessUnreachable, nil
		}
		return AccessUnknown, err
	}
	if admin {
		return AccessAdmin, nil
	}
	read, err := canI(ctx, client, c.Host, "list", "", "pods")
	if err != nil {
		return AccessUnknown, err
	}
	if read {
		return AccessRead, nil
	}
	return AccessLimited, nil
}

// canI creates a SelfSubjectAccessReview, which any authenticated user may do.
func canI(ctx context.Context, client *http.Client, host, verb, group, resource string) (bool, error) {
	body, _ := json.Marshal(map[string]any{
		"apiVersion": "authorization.k8s.io/v1",
		"kind":       "SelfSubjectAccessReview",
		"spec": map[string]any{
			"resourceAttributes": map[string]string{"verb": verb, "group": group, "resource": resource},
		},
	})
	u := strings.TrimRight(host, "/") + "/apis/authorization.k8s.io/v1/selfsubjectaccessreviews"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(body))
	if err != nil {
		return false, err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))

	switch resp.StatusCode {
	case http.StatusUnauthorized:
		return false, errUnauthorized
	case http.StatusForbidden:
		return false, nil // authenticated, but can't even self-review
	case http.StatusOK, http.StatusCreated:
	default:
		return false, fmt.Errorf("SelfSubjectAccessReview: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(data)))
	}

	var out struct {
		Status struct {
			Allowed bool `json:"allowed"`
		} `json:"status"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return false, fmt.Errorf("decode SelfSubjectAccessReview: %w", err)
	}
	return out.Status.Allowed, nil
}
