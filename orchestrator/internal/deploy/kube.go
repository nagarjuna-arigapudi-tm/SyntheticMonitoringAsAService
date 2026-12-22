// Package deploy sends monitoring-center deployment packages to Kubernetes
// clusters on public clouds (Amazon EKS, Google GKE, Azure AKS) or any
// conformant cluster, and handles cloud onboarding of new centers.
package deploy

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Object is a Kubernetes manifest.
type Object = map[string]any

// TokenFunc returns a bearer token for the API server.
type TokenFunc func(ctx context.Context) (string, error)

// resource describes how to reach a kind through the REST API.
type resource struct {
	group, version, plural string
	namespaced             bool
}

var resources = map[string]resource{
	"Namespace":               {"", "v1", "namespaces", false},
	"ServiceAccount":          {"", "v1", "serviceaccounts", true},
	"Secret":                  {"", "v1", "secrets", true},
	"ConfigMap":               {"", "v1", "configmaps", true},
	"Service":                 {"", "v1", "services", true},
	"ResourceQuota":           {"", "v1", "resourcequotas", true},
	"LimitRange":              {"", "v1", "limitranges", true},
	"Deployment":              {"apps", "v1", "deployments", true},
	"PodDisruptionBudget":     {"policy", "v1", "poddisruptionbudgets", true},
	"NetworkPolicy":           {"networking.k8s.io", "v1", "networkpolicies", true},
	"HorizontalPodAutoscaler": {"autoscaling", "v2", "horizontalpodautoscalers", true},
	"Role":                    {"rbac.authorization.k8s.io", "v1", "roles", true},
	"RoleBinding":             {"rbac.authorization.k8s.io", "v1", "rolebindings", true},
}

// Kube is a minimal Kubernetes REST client: server-side apply, get, delete.
type Kube struct {
	Endpoint string
	hc       *http.Client
	token    TokenFunc
	mu       sync.Mutex
	tok      string
	tokExp   time.Time
}

// NewKube builds a client for an API server. caPEM may be empty to use the
// system roots (rare for managed clusters, which use a private CA).
func NewKube(endpoint string, caPEM []byte, token TokenFunc) (*Kube, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return nil, fmt.Errorf("API server endpoint must be an https URL, got %q", endpoint)
	}
	tc := &tls.Config{MinVersion: tls.VersionTLS12}
	if len(caPEM) > 0 {
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(caPEM) {
			return nil, errors.New("cluster CA is not valid PEM")
		}
		tc.RootCAs = pool
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSClientConfig = tc
	return &Kube{Endpoint: strings.TrimRight(endpoint, "/"), hc: &http.Client{Transport: tr, Timeout: 60 * time.Second}, token: token}, nil
}

func (k *Kube) bearer(ctx context.Context) (string, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.tok != "" && time.Now().Before(k.tokExp) {
		return k.tok, nil
	}
	t, err := k.token(ctx)
	if err != nil {
		return "", err
	}
	k.tok, k.tokExp = t, time.Now().Add(5*time.Minute)
	return t, nil
}

// APIError is a non-2xx answer from the API server.
type APIError struct {
	Status  int
	Reason  string
	Message string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("kubernetes %d %s: %s", e.Status, e.Reason, e.Message)
}

func (k *Kube) do(ctx context.Context, method, path, contentType string, body []byte) ([]byte, error) {
	tok, err := k.bearer(ctx)
	if err != nil {
		return nil, fmt.Errorf("cluster credentials: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, method, k.Endpoint+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Accept", "application/json")
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := k.hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		var st struct{ Reason, Message string }
		_ = json.Unmarshal(b, &st)
		if st.Message == "" {
			st.Message = strings.TrimSpace(string(b))
		}
		return nil, &APIError{Status: resp.StatusCode, Reason: st.Reason, Message: st.Message}
	}
	return b, nil
}

// Version returns the server's gitVersion (a cheap authenticated probe).
func (k *Kube) Version(ctx context.Context) (string, error) {
	b, err := k.do(ctx, "GET", "/version", "", nil)
	if err != nil {
		return "", err
	}
	var v struct {
		GitVersion string `json:"gitVersion"`
	}
	_ = json.Unmarshal(b, &v)
	return v.GitVersion, nil
}

func meta(o Object) (kind, ns, name string) {
	kind, _ = o["kind"].(string)
	m, _ := o["metadata"].(map[string]any)
	ns, _ = m["namespace"].(string)
	name, _ = m["name"].(string)
	return
}

// Path returns the REST path of an object.
func Path(o Object) (string, error) {
	kind, ns, name := meta(o)
	r, ok := resources[kind]
	if !ok {
		return "", fmt.Errorf("kind %q is not supported by the deployer", kind)
	}
	if name == "" {
		return "", fmt.Errorf("%s without metadata.name", kind)
	}
	p := "/api/" + r.version
	if r.group != "" {
		p = "/apis/" + r.group + "/" + r.version
	}
	if r.namespaced {
		if ns == "" {
			return "", fmt.Errorf("%s/%s needs metadata.namespace", kind, name)
		}
		p += "/namespaces/" + url.PathEscape(ns)
	}
	return p + "/" + r.plural + "/" + url.PathEscape(name), nil
}

// FieldManager is the server-side apply field manager.
const FieldManager = "synmon-deployer"

// Apply creates or updates an object with server-side apply. dryRun asks the
// API server to validate (admission included) without persisting.
func (k *Kube) Apply(ctx context.Context, o Object, dryRun bool) (Object, error) {
	p, err := Path(o)
	if err != nil {
		return nil, err
	}
	q := url.Values{"fieldManager": {FieldManager}, "force": {"true"}}
	if dryRun {
		q.Set("dryRun", "All")
	}
	body, err := json.Marshal(o)
	if err != nil {
		return nil, err
	}
	b, err := k.do(ctx, "PATCH", p+"?"+q.Encode(), "application/apply-patch+yaml", body)
	if err != nil {
		return nil, err
	}
	var out Object
	_ = json.Unmarshal(b, &out)
	return out, nil
}

// Get reads an object; nil, nil when it does not exist.
func (k *Kube) Get(ctx context.Context, o Object) (Object, error) {
	p, err := Path(o)
	if err != nil {
		return nil, err
	}
	b, err := k.do(ctx, "GET", p, "", nil)
	var ae *APIError
	if errors.As(err, &ae) && ae.Status == 404 {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out Object
	return out, json.Unmarshal(b, &out)
}

// Delete removes an object (missing objects are fine).
func (k *Kube) Delete(ctx context.Context, o Object) error {
	p, err := Path(o)
	if err != nil {
		return err
	}
	_, err = k.do(ctx, "DELETE", p+"?propagationPolicy=Background", "application/json", nil)
	var ae *APIError
	if errors.As(err, &ae) && ae.Status == 404 {
		return nil
	}
	return err
}

// RolloutStatus summarises a Deployment's rollout.
type RolloutStatus struct {
	Replicas  int    `json:"replicas"`
	Updated   int    `json:"updated"`
	Ready     int    `json:"ready"`
	Available int    `json:"available"`
	Complete  bool   `json:"complete"`
	Message   string `json:"message,omitempty"`
}

func num(v any) int {
	f, _ := v.(float64)
	return int(f)
}

// DeploymentStatus reads a Deployment's rollout state.
func (k *Kube) DeploymentStatus(ctx context.Context, ns, name string) (*RolloutStatus, error) {
	o, err := k.Get(ctx, Object{"apiVersion": "apps/v1", "kind": "Deployment", "metadata": map[string]any{"namespace": ns, "name": name}})
	if err != nil {
		return nil, err
	}
	if o == nil {
		return nil, errors.New("deployment not found")
	}
	spec, _ := o["spec"].(map[string]any)
	st, _ := o["status"].(map[string]any)
	md, _ := o["metadata"].(map[string]any)
	rs := &RolloutStatus{Replicas: num(spec["replicas"]), Updated: num(st["updatedReplicas"]), Ready: num(st["readyReplicas"]), Available: num(st["availableReplicas"])}
	observed := num(st["observedGeneration"]) >= num(md["generation"])
	rs.Complete = observed && rs.Updated == rs.Replicas && rs.Available == rs.Replicas && num(st["replicas"]) == rs.Replicas
	if conds, ok := st["conditions"].([]any); ok {
		for _, c := range conds {
			cm, _ := c.(map[string]any)
			if cm["type"] == "Progressing" && cm["reason"] == "ProgressDeadlineExceeded" {
				rs.Message = fmt.Sprint(cm["message"])
			}
			if cm["type"] == "ReplicaFailure" && cm["status"] == "True" {
				rs.Message = fmt.Sprint(cm["message"])
			}
		}
	}
	return rs, nil
}
