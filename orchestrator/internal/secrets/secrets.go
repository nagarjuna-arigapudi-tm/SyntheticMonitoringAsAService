// Package secrets is the secrets handler. It resolves secret references used
// in job definitions and sink credentials:
//
//	name                         -> internal secret (AES-GCM encrypted in the store)
//	vault:<path>#<field>         -> HashiCorp Vault KV v2, e.g. vault:secret/data/payments#apiKey
//	vault:<path>                 -> whole KV v2 data object as JSON
//	aws-sm:<id or ARN>[#field]   -> AWS Secrets Manager
//	gcp-sm:projects/<p>/secrets/<s>[/versions/<v>][#field] -> Google Secret Manager
//	azure-kv:https://<vault>.vault.azure.net/secrets/<name>[#field] -> Azure Key Vault
//
// Cloud secret managers are read with the orchestrator's workload identity
// (IRSA / EKS Pod Identity, GKE Workload Identity, Azure Workload Identity),
// so no cloud credential is stored anywhere.
//
// Values never leave the orchestrator except to the worker that holds the
// lease for a run that references them, over mTLS.
package secrets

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
	"os"
	"strings"
	"sync"
	"time"

	"github.com/synmon-aas/orchestrator/internal/auth"
	"github.com/synmon-aas/orchestrator/internal/cloud"
	"github.com/synmon-aas/orchestrator/internal/model"
	"github.com/synmon-aas/orchestrator/internal/obs"
	"github.com/synmon-aas/orchestrator/internal/store"
	"github.com/synmon-aas/orchestrator/internal/tenancy"
)

// Scope says whose secrets a reference is resolved against: a job's ORG and
// BU. The zero Scope is the platform's own (deploy targets): pre-tenancy
// names, any external reference.
type Scope struct {
	Org string `json:"org,omitempty"`
	BU  string `json:"bu,omitempty"`
}

// Resolver turns secret references into values.
type Resolver interface {
	// Resolve uses the platform scope (App owner configuration only).
	Resolve(ctx context.Context, names []string) (map[string]string, error)
	// ResolveFor resolves the references of a job in its ORG and BU.
	ResolveFor(ctx context.Context, sc Scope, names []string) (map[string]string, error)
}

// Service manages internal secrets and resolves internal and Vault references.
//
// Tenant secrets are stored as t/<org>/<bu>/<name> and sealed with a data
// key derived from the master key for their ORG, with the store key as
// additional data: a ciphertext copied to another ORG or BU does not open.
type Service struct {
	Store   store.Store
	Sealer  *auth.Sealer
	Vault   *Vault         // nil if Vault is not configured
	Cloud   *cloud.Ambient // nil disables aws-sm: / gcp-sm: / azure-kv: references
	Tenancy *tenancy.Registry

	cmu    sync.Mutex
	ccache map[string]cached
}

// cloudSecret reads a cloud secret manager entry, cached for 5 minutes.
func (s *Service) cloudSecret(ctx context.Context, ref string) (string, error) {
	s.cmu.Lock()
	if c, ok := s.ccache[ref]; ok && time.Now().Before(c.exp) {
		s.cmu.Unlock()
		v, _ := c.v["v"].(string)
		return v, nil
	}
	s.cmu.Unlock()
	v, err := s.Cloud.FetchSecret(ctx, ref)
	if err != nil {
		return "", err
	}
	s.cmu.Lock()
	if s.ccache == nil {
		s.ccache = map[string]cached{}
	}
	s.ccache[ref] = cached{v: map[string]any{"v": v}, exp: time.Now().Add(5 * time.Minute)}
	s.cmu.Unlock()
	return v, nil
}

func aad(name string) string { return "secret:" + name }

func (s *Service) sealerFor(org string) *auth.Sealer {
	if org == "" {
		return s.Sealer
	}
	return s.Sealer.Derive("org:" + org)
}

func (s *Service) registry() *tenancy.Registry {
	if s.Tenancy == nil {
		s.Tenancy = &tenancy.Registry{Store: s.Store}
	}
	return s.Tenancy
}

// Put stores (or replaces) a platform secret (pre-tenancy name).
func (s *Service) Put(ctx context.Context, name, value, desc string) error {
	if !model.ValidName(strings.ReplaceAll(name, "/", "_")) || strings.HasPrefix(name, "vault:") || cloud.IsSecretRef(name) || strings.HasPrefix(name, "t/") {
		return fmt.Errorf("invalid secret name %q", name)
	}
	return s.Store.PutSecret(ctx, &model.Secret{Name: name, Description: desc, Ciphertext: s.Sealer.Seal([]byte(value), aad(name))})
}

// PutScoped stores (or replaces) a secret of an ORG's BU.
func (s *Service) PutScoped(ctx context.Context, sc Scope, name, value, desc string) error {
	if !model.ValidName(name) || !model.ValidScopeName(sc.Org) || !model.ValidScopeName(sc.BU) {
		return fmt.Errorf("invalid secret name %q", name)
	}
	key := model.SecretKey(sc.Org, sc.BU, name)
	return s.Store.PutSecret(ctx, &model.Secret{Name: key, Description: desc, Ciphertext: s.sealerFor(sc.Org).Seal([]byte(value), aad(key))})
}

// getScoped reads one internal secret of a scope. The default ORG falls back
// to the pre-tenancy name. It returns the value and the store key.
func (s *Service) getScoped(ctx context.Context, sc Scope, name string) (string, string, error) {
	if sc.Org == "" {
		sec, err := s.Store.GetSecret(ctx, name)
		if err != nil {
			return "", name, err
		}
		v, err := s.Sealer.Open(sec.Ciphertext, aad(name))
		if err != nil {
			return "", name, fmt.Errorf("decrypt %q: %w (wrong SYNMON_MASTER_KEY?)", name, err)
		}
		return string(v), name, nil
	}
	bu := sc.BU
	if bu == "" {
		bu = model.DefaultBU
	}
	key := model.SecretKey(sc.Org, bu, name)
	sec, err := s.Store.GetSecret(ctx, key)
	if errors.Is(err, store.ErrNotFound) && sc.Org == model.DefaultOrg && bu == model.DefaultBU {
		return s.getScoped(ctx, Scope{}, name)
	}
	if err != nil {
		return "", key, err
	}
	v, err := s.sealerFor(sc.Org).Open(sec.Ciphertext, aad(key))
	if err != nil {
		return "", key, fmt.Errorf("decrypt %q: %w", name, err)
	}
	return string(v), key, nil
}

// Resolve implements Resolver (platform scope).
func (s *Service) Resolve(ctx context.Context, names []string) (map[string]string, error) {
	return s.ResolveFor(ctx, Scope{}, names)
}

// ResolveFor implements Resolver.
func (s *Service) ResolveFor(ctx context.Context, sc Scope, names []string) (map[string]string, error) {
	out := make(map[string]string, len(names))
	var missing []string
	var org *tenancy.Org
	if sc.Org != "" {
		o, err := s.registry().Org(ctx, sc.Org)
		if err != nil {
			return nil, fmt.Errorf("ORG %s: %w", sc.Org, err)
		}
		org = o
	}
	for _, n := range names {
		if tenancy.IsExternalRef(n) && org != nil && !org.AllowsSecretRef(n) {
			return nil, fmt.Errorf("secret reference %q is not allowed for ORG %s", n, sc.Org)
		}
		if strings.HasPrefix(n, "vault:") {
			if s.Vault == nil {
				return nil, fmt.Errorf("secret %q references Vault but Vault is not configured", n)
			}
			v, err := s.Vault.Get(ctx, strings.TrimPrefix(n, "vault:"))
			if err != nil {
				return nil, fmt.Errorf("vault %q: %w", n, err)
			}
			out[n] = v
			continue
		}
		if cloud.IsSecretRef(n) {
			if s.Cloud == nil {
				return nil, fmt.Errorf("secret %q references a cloud secret manager but SYNMON_CLOUD_SECRETS is off", n)
			}
			v, err := s.cloudSecret(ctx, n)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", n, err)
			}
			out[n] = v
			continue
		}
		v, _, err := s.getScoped(ctx, sc, n)
		if errors.Is(err, store.ErrNotFound) {
			missing = append(missing, n)
			continue
		}
		if err != nil {
			return nil, err
		}
		out[n] = v
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("unknown secrets: %s", strings.Join(missing, ", "))
	}
	return out, nil
}

// secretView is a secret as listed: never the value.
type secretView struct {
	Name        string    `json:"name"`
	Org         string    `json:"org"`
	BU          string    `json:"bu"`
	Description string    `json:"description,omitempty"`
	Legacy      bool      `json:"legacy,omitempty"` // stored under its pre-tenancy name
	CreatedAt   time.Time `json:"createdAt"`
	UpdatedAt   time.Time `json:"updatedAt"`
	CanEdit     bool      `json:"canEdit"`
	CanRead     bool      `json:"canRead"`
}

// Routes registers the admin and internal HTTP API.
//
//	GET    /v1/secrets?org=&bu=                  list (names only), filtered by role
//	PUT    /v1/secrets/{org}/{bu}/{name}         set or replace: BU edit, client admin, App owner
//	DELETE /v1/secrets/{org}/{bu}/{name}         same roles
//	GET    /v1/secrets/{org}/{bu}/{name}/value   read the value: BU view, client admin; never the App owner
//	PUT    /v1/secrets/{name}, DELETE ...        platform secrets (pre-tenancy names): App owner
func (s *Service) Routes(mux *http.ServeMux, adminToken, internalToken string) {
	reg := s.registry()
	t := func(f func(http.ResponseWriter, *http.Request, *tenancy.Principal)) http.Handler {
		return reg.Handler(adminToken, f)
	}
	mux.Handle("GET /v1/secrets", t(func(w http.ResponseWriter, r *http.Request, p *tenancy.Principal) {
		l, err := s.Store.ListSecrets(r.Context())
		if err != nil {
			obs.Error(w, 500, err.Error())
			return
		}
		q := r.URL.Query()
		out := []secretView{}
		for _, sec := range l {
			org, bu, name, ok := model.SplitSecretKey(sec.Name)
			if !ok {
				org, bu = model.DefaultOrg, model.DefaultBU
			}
			if !p.CanSee(org, bu) || (q.Get("org") != "" && q.Get("org") != org) || (q.Get("bu") != "" && q.Get("bu") != bu) {
				continue
			}
			out = append(out, secretView{Name: name, Org: org, BU: bu, Description: sec.Description, Legacy: !ok,
				CreatedAt: sec.CreatedAt, UpdatedAt: sec.UpdatedAt, CanEdit: p.CanEdit(org, bu), CanRead: p.CanReadSecretValues(org, bu)})
		}
		obs.WriteJSON(w, 200, out)
	}))
	scope := func(w http.ResponseWriter, r *http.Request) (Scope, string, bool) {
		sc, name := Scope{Org: r.PathValue("org"), BU: r.PathValue("bu")}, r.PathValue("name")
		o, err := reg.Org(r.Context(), sc.Org)
		if err != nil || !o.HasBU(sc.BU) {
			obs.Error(w, 404, "unknown ORG or BU")
			return sc, name, false
		}
		return sc, name, true
	}
	mux.Handle("PUT /v1/secrets/{org}/{bu}/{name}", t(func(w http.ResponseWriter, r *http.Request, p *tenancy.Principal) {
		sc, name, ok := scope(w, r)
		if !ok {
			return
		}
		if !p.CanEdit(sc.Org, sc.BU) {
			tenancy.Forbidden(w, "changing secrets of BU "+sc.BU+" in ORG "+sc.Org)
			return
		}
		var body struct {
			Value       string `json:"value"`
			Description string `json:"description"`
		}
		if err := obs.ReadJSON(r, &body); err != nil || body.Value == "" {
			obs.Error(w, 400, "body must be {\"value\": \"...\", \"description\": \"...\"}")
			return
		}
		if err := s.PutScoped(r.Context(), sc, name, body.Value, body.Description); err != nil {
			obs.Error(w, 400, err.Error())
			return
		}
		tenancy.Audit(r.Context(), "secret set", "org", sc.Org, "bu", sc.BU, "secret", name)
		w.WriteHeader(204)
	}))
	mux.Handle("DELETE /v1/secrets/{org}/{bu}/{name}", t(func(w http.ResponseWriter, r *http.Request, p *tenancy.Principal) {
		sc, name, ok := scope(w, r)
		if !ok {
			return
		}
		if !p.CanEdit(sc.Org, sc.BU) {
			tenancy.Forbidden(w, "deleting secrets of BU "+sc.BU+" in ORG "+sc.Org)
			return
		}
		err := s.Store.DeleteSecret(r.Context(), model.SecretKey(sc.Org, sc.BU, name))
		if errors.Is(err, store.ErrNotFound) && sc.Org == model.DefaultOrg && sc.BU == model.DefaultBU {
			err = s.Store.DeleteSecret(r.Context(), name)
		}
		if err != nil {
			obs.Error(w, 404, "not found")
			return
		}
		tenancy.Audit(r.Context(), "secret deleted", "org", sc.Org, "bu", sc.BU, "secret", name)
		w.WriteHeader(204)
	}))
	mux.Handle("GET /v1/secrets/{org}/{bu}/{name}/value", t(func(w http.ResponseWriter, r *http.Request, p *tenancy.Principal) {
		sc, name, ok := scope(w, r)
		if !ok {
			return
		}
		if !p.CanReadSecretValues(sc.Org, sc.BU) {
			if p.AppOwner {
				obs.Error(w, 403, "forbidden: the App owner never reads tenant secret values")
				return
			}
			tenancy.Forbidden(w, "reading secret values of BU "+sc.BU+" in ORG "+sc.Org)
			return
		}
		v, _, err := s.getScoped(r.Context(), sc, name)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				obs.Error(w, 404, "not found")
			} else {
				obs.Error(w, 500, err.Error())
			}
			return
		}
		tenancy.Audit(r.Context(), "secret value read", "org", sc.Org, "bu", sc.BU, "secret", name)
		w.Header().Set("Cache-Control", "no-store")
		obs.WriteJSON(w, 200, map[string]string{"name": name, "org": sc.Org, "bu": sc.BU, "value": v})
	}))
	// Platform secrets (pre-tenancy names, e.g. deploy target credentials).
	mux.Handle("PUT /v1/secrets/{name...}", auth.AppOwner(adminToken, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Value       string `json:"value"`
			Description string `json:"description"`
		}
		if err := obs.ReadJSON(r, &body); err != nil || body.Value == "" {
			obs.Error(w, 400, "body must be {\"value\": \"...\", \"description\": \"...\"}")
			return
		}
		if err := s.Put(r.Context(), r.PathValue("name"), body.Value, body.Description); err != nil {
			obs.Error(w, 400, err.Error())
			return
		}
		tenancy.Audit(r.Context(), "platform secret set", "secret", r.PathValue("name"))
		w.WriteHeader(204)
	})))
	mux.Handle("DELETE /v1/secrets/{name...}", auth.AppOwner(adminToken, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.PathValue("name"), "t/") {
			obs.Error(w, 400, "use DELETE /v1/secrets/{org}/{bu}/{name}")
			return
		}
		if err := s.Store.DeleteSecret(r.Context(), r.PathValue("name")); err != nil {
			obs.Error(w, 404, err.Error())
			return
		}
		tenancy.Audit(r.Context(), "platform secret deleted", "secret", r.PathValue("name"))
		w.WriteHeader(204)
	})))
	mux.Handle("POST /internal/v1/resolve", auth.Internal(internalToken, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Names []string `json:"names"`
			Scope
		}
		if err := obs.ReadJSON(r, &body); err != nil {
			obs.Error(w, 400, err.Error())
			return
		}
		vals, err := s.ResolveFor(r.Context(), body.Scope, body.Names)
		if err != nil {
			obs.Error(w, 422, err.Error())
			return
		}
		obs.WriteJSON(w, 200, map[string]any{"values": vals})
	})))
}

// Client resolves secrets through the remote secrets service.
type Client struct {
	BaseURL string
	Token   string
	HTTP    *http.Client
}

// Resolve implements Resolver.
func (c *Client) Resolve(ctx context.Context, names []string) (map[string]string, error) {
	return c.ResolveFor(ctx, Scope{}, names)
}

// ResolveFor implements Resolver.
func (c *Client) ResolveFor(ctx context.Context, sc Scope, names []string) (map[string]string, error) {
	if len(names) == 0 {
		return map[string]string{}, nil
	}
	b, _ := json.Marshal(map[string]any{"names": names, "org": sc.Org, "bu": sc.BU})
	req, _ := http.NewRequestWithContext(ctx, "POST", strings.TrimRight(c.BaseURL, "/")+"/internal/v1/resolve", bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 10 * time.Second}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out struct {
		Values map[string]string `json:"values"`
		Error  string            `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("secrets service: %s", resp.Status)
	}
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("secrets service: %s", out.Error)
	}
	return out.Values, nil
}

// Vault reads KV v2 secrets. Authenticates with a static token or the
// Kubernetes/OpenShift service-account JWT.
type Vault struct {
	Addr, Token, Role, K8sMount, Namespace string
	HTTP                                   *http.Client

	mu       sync.Mutex
	tokenExp time.Time
	cache    map[string]cached
}

type cached struct {
	v   map[string]any
	exp time.Time
}

// NewVault builds a Vault client; caCert may be empty.
func NewVault(addr, token, role, mount, ns, caCert string) (*Vault, error) {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	if caCert != "" {
		pem, err := os.ReadFile(caCert)
		if err != nil {
			return nil, err
		}
		pool := x509.NewCertPool()
		pool.AppendCertsFromPEM(pem)
		tr.TLSClientConfig.RootCAs = pool
	}
	return &Vault{Addr: strings.TrimRight(addr, "/"), Token: token, Role: role, K8sMount: mount, Namespace: ns,
		HTTP: &http.Client{Timeout: 10 * time.Second, Transport: tr}, cache: map[string]cached{}}, nil
}

func (v *Vault) do(ctx context.Context, method, path string, body any, token string) (map[string]any, error) {
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequestWithContext(ctx, method, v.Addr+"/v1/"+strings.TrimLeft(path, "/"), rd)
	if token != "" {
		req.Header.Set("X-Vault-Token", token)
	}
	if v.Namespace != "" {
		req.Header.Set("X-Vault-Namespace", v.Namespace)
	}
	resp, err := v.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("vault %s %s: %s %v", method, path, resp.Status, out["errors"])
	}
	return out, nil
}

func (v *Vault) token(ctx context.Context) (string, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.Role == "" || (v.Token != "" && time.Now().Before(v.tokenExp)) {
		return v.Token, nil
	}
	jwt, err := os.ReadFile("/var/run/secrets/kubernetes.io/serviceaccount/token")
	if err != nil {
		return "", fmt.Errorf("vault kubernetes auth: %w", err)
	}
	out, err := v.do(ctx, "POST", "auth/"+v.K8sMount+"/login", map[string]string{"role": v.Role, "jwt": string(jwt)}, "")
	if err != nil {
		return "", err
	}
	a, _ := out["auth"].(map[string]any)
	tok, _ := a["client_token"].(string)
	ttl, _ := a["lease_duration"].(float64)
	if tok == "" {
		return "", errors.New("vault login returned no token")
	}
	v.Token, v.tokenExp = tok, time.Now().Add(time.Duration(ttl*0.8)*time.Second)
	return tok, nil
}

// Get returns a field ("path#field") or the whole data object as JSON.
func (v *Vault) Get(ctx context.Context, ref string) (string, error) {
	path, field, _ := strings.Cut(ref, "#")
	v.mu.Lock()
	c, ok := v.cache[path]
	v.mu.Unlock()
	if !ok || time.Now().After(c.exp) {
		tok, err := v.token(ctx)
		if err != nil {
			return "", err
		}
		out, err := v.do(ctx, "GET", path, nil, tok)
		if err != nil {
			return "", err
		}
		d, _ := out["data"].(map[string]any)
		if inner, ok := d["data"].(map[string]any); ok { // KV v2 nests data
			d = inner
		}
		c = cached{v: d, exp: time.Now().Add(60 * time.Second)}
		v.mu.Lock()
		v.cache[path] = c
		v.mu.Unlock()
	}
	if field == "" {
		b, _ := json.Marshal(c.v)
		return string(b), nil
	}
	val, ok := c.v[field]
	if !ok {
		return "", fmt.Errorf("field %q not found", field)
	}
	if s, ok := val.(string); ok {
		return s, nil
	}
	b, _ := json.Marshal(val)
	return string(b), nil
}
