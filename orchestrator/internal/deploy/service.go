package deploy

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/synmon-aas/orchestrator/internal/api"
	"github.com/synmon-aas/orchestrator/internal/auth"
	"github.com/synmon-aas/orchestrator/internal/model"
	"github.com/synmon-aas/orchestrator/internal/obs"
	"github.com/synmon-aas/orchestrator/internal/secrets"
	"github.com/synmon-aas/orchestrator/internal/store"
)

// Service is the deploy / onboarding API (part of the api service).
type Service struct {
	Store        store.Store
	Sealer       *auth.Sealer
	Secrets      secrets.Resolver // resolves target credential secrets
	CA           *auth.CA         // issues center client certificates (nil = none)
	CertTTL      time.Duration
	Controllers  []string // default liaison URLs for packages (SYNMON_CENTER_CONTROLLERS)
	ServerCA     string   // PEM CA of the liaison server certificate, shipped to workers ("" = public CA)
	DefaultImage string   // default worker image (SYNMON_CENTER_IMAGE)
	AllowedHosts []string // API server host suffixes the deployer may contact
	AdminToken   string
	HTTP         *http.Client      // for cloud APIs (nil = default)
	AWSEndpoints map[string]string // tests / LocalStack

	mu sync.Mutex
}

const (
	cfgTargets = "deploy.targets"
	cfgHistory = "deploy.history"
	maxHistory = 300
)

// Deployment is one deploy / undeploy / onboarding action.
type Deployment struct {
	ID             string         `json:"id"`
	Action         string         `json:"action"` // apply | dry-run | undeploy | onboard | rotate
	Status         string         `json:"status"` // applied | validated | removed | failed
	Center         string         `json:"center"`
	Target         string         `json:"target"`
	Provider       string         `json:"provider"`
	Namespace      string         `json:"namespace"`
	Endpoint       string         `json:"endpoint,omitempty"`
	Objects        []string       `json:"objects,omitempty"`
	Options        PackageOptions `json:"options"`
	Notes          []string       `json:"notes,omitempty"`
	Error          string         `json:"error,omitempty"`
	Principal      string         `json:"principal,omitempty"`
	KeyFingerprint string         `json:"keyFingerprint,omitempty"`
	CertNotAfter   *time.Time     `json:"certNotAfter,omitempty"`
	CreatedAt      time.Time      `json:"createdAt"`
	Rollout        *RolloutStatus `json:"rollout,omitempty"` // live, on GET
}

func newID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// ---- persistence (config key/value; small and rarely written) ----

func (s *Service) targets(ctx context.Context) (map[string]*Target, error) {
	m := map[string]*Target{}
	v, err := s.Store.GetConfig(ctx, cfgTargets)
	if errors.Is(err, store.ErrNotFound) {
		return m, nil
	}
	if err != nil {
		return nil, err
	}
	return m, json.Unmarshal([]byte(v), &m)
}

func (s *Service) saveTargets(ctx context.Context, m map[string]*Target) error {
	b, _ := json.Marshal(m)
	return s.Store.SetConfig(ctx, cfgTargets, string(b))
}

func (s *Service) target(ctx context.Context, name string) (*Target, error) {
	m, err := s.targets(ctx)
	if err != nil {
		return nil, err
	}
	t, ok := m[name]
	if !ok {
		return nil, store.ErrNotFound
	}
	return t, nil
}

func (s *Service) history(ctx context.Context) ([]*Deployment, error) {
	var h []*Deployment
	v, err := s.Store.GetConfig(ctx, cfgHistory)
	if errors.Is(err, store.ErrNotFound) {
		return h, nil
	}
	if err != nil {
		return nil, err
	}
	return h, json.Unmarshal([]byte(v), &h)
}

func (s *Service) record(ctx context.Context, d *Deployment) {
	s.mu.Lock()
	defer s.mu.Unlock()
	h, err := s.history(ctx)
	if err != nil {
		slog.Error("deploy history", "err", err)
	}
	h = append([]*Deployment{d}, h...)
	if len(h) > maxHistory {
		h = h[:maxHistory]
	}
	b, _ := json.Marshal(h)
	if err := s.Store.SetConfig(ctx, cfgHistory, string(b)); err != nil {
		slog.Error("deploy history", "err", err)
	}
	slog.Info("audit: deploy", "action", d.Action, "status", d.Status, "center", d.Center, "target", d.Target,
		"provider", d.Provider, "namespace", d.Namespace, "principal", d.Principal, "error", d.Error, "id", d.ID)
}

// ---- HTTP ----

// Routes registers the deploy and onboarding API.
func (s *Service) Routes(mux *http.ServeMux) {
	h := func(f http.HandlerFunc) http.Handler { return auth.AppOwner(s.AdminToken, f) }
	mux.Handle("GET /v1/deploy/providers", h(s.providers))
	mux.Handle("GET /v1/deploy/targets", h(s.listTargets))
	mux.Handle("GET /v1/deploy/targets/{name}", h(s.getTarget))
	mux.Handle("PUT /v1/deploy/targets/{name}", h(s.putTarget))
	mux.Handle("DELETE /v1/deploy/targets/{name}", h(s.deleteTarget))
	mux.Handle("POST /v1/deploy/targets/{name}/test", h(s.testTarget))
	mux.Handle("POST /v1/deploy/package", h(s.packageHandler))
	mux.Handle("POST /v1/deploy/apply", h(s.applyHandler))
	mux.Handle("POST /v1/deploy/undeploy", h(s.undeployHandler))
	mux.Handle("POST /v1/deploy/rotate", h(s.rotateHandler))
	mux.Handle("GET /v1/deploy/deployments", h(s.listDeployments))
	mux.Handle("GET /v1/deploy/deployments/{id}", h(s.getDeployment))
	mux.Handle("POST /v1/onboard", h(s.onboardHandler))
}

func storeErr(w http.ResponseWriter, err error) {
	if errors.Is(err, store.ErrNotFound) {
		obs.Error(w, 404, "not found")
		return
	}
	obs.Error(w, 500, err.Error())
}

func (s *Service) providers(w http.ResponseWriter, _ *http.Request) {
	obs.WriteJSON(w, 200, map[string]any{
		"providers": []map[string]any{
			{"id": AWS, "name": "Amazon EKS", "fields": []string{"cluster", "region"}, "credentials": []string{"workload (IRSA / EKS Pod Identity)", "roleArn (+externalId) for cross-account", "secrets: accessKeyIdSecret, secretAccessKeySecret"}},
			{"id": GCP, "name": "Google Kubernetes Engine", "fields": []string{"cluster", "region (location)", "project"}, "credentials": []string{"workload (GKE Workload Identity)", "secrets: serviceAccountKeySecret"}},
			{"id": Azure, "name": "Azure Kubernetes Service", "fields": []string{"cluster", "resourceGroup", "subscription"}, "credentials": []string{"workload (Azure Workload Identity / managed identity)", "secrets: tenantId, clientId, clientSecretSecret"}},
			{"id": Kubernetes, "name": "Any Kubernetes", "fields": []string{"endpoint", "caData"}, "credentials": []string{"secrets: tokenSecret"}},
		},
		"defaults":         map[string]any{"controllers": s.Controllers, "image": s.image(nil, PackageOptions{}), "centerCA": s.CA != nil, "certTTLHours": s.CertTTL.Hours()},
		"formats":          []string{"yaml", "json", "script"},
		"allowedHosts":     s.AllowedHosts,
		"credentialSource": "prefer workload identity; secrets are synmon secret names (internal, vault:, aws-sm:, gcp-sm:, azure-kv:)",
	})
}

func (s *Service) listTargets(w http.ResponseWriter, r *http.Request) {
	m, err := s.targets(r.Context())
	if err != nil {
		storeErr(w, err)
		return
	}
	out := make([]*Target, 0, len(m))
	for _, t := range m {
		out = append(out, t)
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Name < out[b].Name })
	obs.WriteJSON(w, 200, out)
}

func (s *Service) getTarget(w http.ResponseWriter, r *http.Request) {
	t, err := s.target(r.Context(), r.PathValue("name"))
	if err != nil {
		storeErr(w, err)
		return
	}
	obs.WriteJSON(w, 200, t)
}

func (s *Service) putTarget(w http.ResponseWriter, r *http.Request) {
	var t Target
	if err := obs.ReadJSON(r, &t); err != nil {
		obs.Error(w, 400, "invalid JSON: "+err.Error())
		return
	}
	t.Name = r.PathValue("name")
	if err := t.Validate(); err != nil {
		obs.Error(w, 422, err.Error())
		return
	}
	if t.Endpoint != "" {
		if err := s.allowed(t.Endpoint); err != nil {
			obs.Error(w, 422, err.Error())
			return
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.targets(r.Context())
	if err != nil {
		storeErr(w, err)
		return
	}
	now := time.Now().UTC()
	code := 201
	if old, ok := m[t.Name]; ok {
		t.CreatedAt, code = old.CreatedAt, 200
	} else {
		t.CreatedAt = now
	}
	t.UpdatedAt = now
	m[t.Name] = &t
	if err := s.saveTargets(r.Context(), m); err != nil {
		storeErr(w, err)
		return
	}
	slog.Info("audit: deploy target saved", "target", t.Name, "provider", t.Provider, "principal", auth.Principal(r.Context()))
	obs.WriteJSON(w, code, t)
}

func (s *Service) deleteTarget(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.targets(r.Context())
	if err != nil {
		storeErr(w, err)
		return
	}
	if _, ok := m[r.PathValue("name")]; !ok {
		obs.Error(w, 404, "not found")
		return
	}
	delete(m, r.PathValue("name"))
	if err := s.saveTargets(r.Context(), m); err != nil {
		storeErr(w, err)
		return
	}
	w.WriteHeader(204)
}

func (s *Service) testTarget(w http.ResponseWriter, r *http.Request) {
	t, err := s.target(r.Context(), r.PathValue("name"))
	if err != nil {
		storeErr(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	c, err := s.connect(ctx, t)
	if err != nil {
		obs.WriteJSON(w, 200, map[string]any{"ok": false, "stage": "credentials / discovery", "error": err.Error()})
		return
	}
	v, err := c.Kube.Version(ctx)
	if err != nil {
		obs.WriteJSON(w, 200, map[string]any{"ok": false, "stage": "api server", "endpoint": c.Endpoint, "error": err.Error()})
		return
	}
	// Can we create what a package needs? A server-side dry run of the namespace checks RBAC.
	_, perr := c.Kube.Apply(ctx, Object{"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{"name": "synmon-center-permission-check"}}, true)
	resp := map[string]any{"ok": perr == nil, "endpoint": c.Endpoint, "serverVersion": v, "identity": c.Identity}
	if perr != nil {
		resp["stage"], resp["error"] = "permissions", perr.Error()
	}
	obs.WriteJSON(w, 200, resp)
}

// request is the body of package / apply / onboard.
type request struct {
	Center             string         `json:"center"`
	Target             string         `json:"target"`
	Options            PackageOptions `json:"options"`
	DryRun             bool           `json:"dryRun"`
	Format             string         `json:"format"`             // package: yaml | json | script
	IncludeCredentials bool           `json:"includeCredentials"` // package: ship key + client cert
	// onboarding
	Region      string `json:"region"`
	Description string `json:"description"`
	Rotate      bool   `json:"rotate"` // onboard an existing center: new key + certificate, redeploy
	Mode        string `json:"mode"`   // onboard: apply (default) | package
	// undeploy
	DeleteNamespace bool `json:"deleteNamespace"`
}

func (s *Service) image(t *Target, o PackageOptions) string {
	if o.Image != "" {
		return o.Image
	}
	if t != nil && t.Defaults.Image != "" {
		return t.Defaults.Image
	}
	img := DefaultImage
	if s.DefaultImage != "" {
		img = s.DefaultImage
	}
	if t != nil && t.Registry != "" && !strings.Contains(strings.SplitN(img, "/", 2)[0], ".") {
		img = strings.TrimRight(t.Registry, "/") + "/" + img[strings.LastIndex(img, "/")+1:]
	}
	return img
}

// options merges request options over target defaults and service defaults.
func (s *Service) options(t *Target, o PackageOptions) PackageOptions {
	d := t.Defaults
	merged := o
	if merged.Namespace == "" {
		merged.Namespace = d.Namespace
	}
	if merged.Replicas == 0 {
		merged.Replicas = d.Replicas
	}
	if merged.Capacity == 0 {
		merged.Capacity = d.Capacity
	}
	if len(merged.Kinds) == 0 {
		merged.Kinds = d.Kinds
	}
	if merged.CPU == "" {
		merged.CPU = d.CPU
	}
	if merged.Memory == "" {
		merged.Memory = d.Memory
	}
	if merged.MemoryLimit == "" {
		merged.MemoryLimit = d.MemoryLimit
	}
	if len(merged.Controllers) == 0 {
		merged.Controllers = d.Controllers
	}
	if len(merged.Controllers) == 0 {
		merged.Controllers = s.Controllers
	}
	if merged.NodeSelector == nil {
		merged.NodeSelector = d.NodeSelector
	}
	if merged.Autoscale == nil {
		merged.Autoscale = d.Autoscale
	}
	if merged.WorkloadIdentity == "" {
		merged.WorkloadIdentity = d.WorkloadIdentity
	}
	if len(merged.EgressDenyCIDRs) == 0 {
		merged.EgressDenyCIDRs = d.EgressDenyCIDRs
	}
	merged.SpotNodes = merged.SpotNodes || d.SpotNodes
	merged.ExternalSecret = merged.ExternalSecret || d.ExternalSecret
	merged.Image = s.image(t, merged)
	return merged
}

// credentials opens the center's current key and issues a fresh client
// certificate when the built-in CA is configured.
func (s *Service) credentials(ctx context.Context, c *model.Center) (Credentials, *time.Time, []string, error) {
	raw, err := s.Sealer.Open(c.SharedKey, api.CenterKeyAAD(c.Name))
	if err != nil {
		return Credentials{}, nil, nil, fmt.Errorf("open center key (wrong master key?): %w", err)
	}
	cr := Credentials{SharedKey: base64.StdEncoding.EncodeToString(raw), ServerCA: s.ServerCA}
	var notes []string
	var notAfter *time.Time
	if s.CA != nil {
		cert, key, na, err := s.CA.IssueClient(c.Name, s.CertTTL)
		if err != nil {
			return Credentials{}, nil, nil, err
		}
		cr.TLSCert, cr.TLSKey, notAfter = string(cert), string(key), &na
	} else {
		notes = append(notes, "no center CA configured (SYNMON_CENTER_CA_CERT/KEY): the package has no client certificate; use externalSecret or a liaison that does not require mTLS")
	}
	return cr, notAfter, notes, nil
}

func (s *Service) loadCenterTarget(ctx context.Context, req *request) (*model.Center, *Target, error) {
	c, err := s.Store.GetCenter(ctx, req.Center)
	if err != nil {
		return nil, nil, fmt.Errorf("center %q: %w", req.Center, err)
	}
	t, err := s.target(ctx, req.Target)
	if err != nil {
		return nil, nil, fmt.Errorf("target %q: %w", req.Target, err)
	}
	return c, t, nil
}

func objNames(objs []Object) []string {
	var out []string
	for _, o := range objs {
		k, _, n := meta(o)
		out = append(out, k+"/"+n)
	}
	return out
}

// apply sends a package to the target. The Namespace goes first and, after
// a real (non dry-run) apply, everything else follows.
func (s *Service) apply(ctx context.Context, t *Target, pkg *Package, dryRun bool) (string, error) {
	c, err := s.connect(ctx, t)
	if err != nil {
		return "", err
	}
	for i, o := range pkg.Objects {
		if dryRun && i > 0 {
			// In a dry run the namespace is not created, so namespaced objects
			// would fail with NotFound; validate them only if it already exists.
			if ns, _ := c.Kube.Get(ctx, pkg.Objects[0]); ns == nil {
				break
			}
		}
		if _, err := c.Kube.Apply(ctx, o, dryRun); err != nil {
			k, _, n := meta(o)
			return c.Endpoint, fmt.Errorf("apply %s/%s: %w", k, n, err)
		}
	}
	return c.Endpoint, nil
}

func (s *Service) render(ctx context.Context, c *model.Center, t *Target, o PackageOptions, withCreds bool) (*Package, *time.Time, error) {
	opts := s.options(t, o)
	var creds Credentials
	var notAfter *time.Time
	var notes []string
	if withCreds && !opts.ExternalSecret {
		var err error
		if creds, notAfter, notes, err = s.credentials(ctx, c); err != nil {
			return nil, nil, err
		}
	}
	if !withCreds {
		opts.ExternalSecret = true // preview without key material
	}
	pkg, err := Render(t.Provider, c.Name, t.Region, creds, opts)
	if err != nil {
		return nil, nil, err
	}
	pkg.Notes = append(notes, pkg.Notes...)
	return pkg, notAfter, nil
}

func writePackage(w http.ResponseWriter, pkg *Package, ref ClusterRef, format string) {
	name := "synmon-center-" + pkg.Center
	w.Header().Set("Cache-Control", "no-store")
	switch format {
	case "json":
		b, err := pkg.JSON()
		if err != nil {
			obs.Error(w, 500, err.Error())
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Disposition", `attachment; filename="`+name+`.json"`)
		w.Write(b)
	case "script":
		w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="deploy-`+pkg.Center+`.sh"`)
		w.Write([]byte(pkg.Script(ref)))
	default:
		w.Header().Set("Content-Type", "application/yaml; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="`+name+`.yaml"`)
		w.Write([]byte(pkg.YAML(ref)))
	}
}

func (s *Service) packageHandler(w http.ResponseWriter, r *http.Request) {
	var req request
	if err := obs.ReadJSON(r, &req); err != nil {
		obs.Error(w, 400, err.Error())
		return
	}
	c, t, err := s.loadCenterTarget(r.Context(), &req)
	if err != nil {
		obs.Error(w, 404, err.Error())
		return
	}
	pkg, _, err := s.render(r.Context(), c, t, req.Options, req.IncludeCredentials)
	if err != nil {
		obs.Error(w, 422, err.Error())
		return
	}
	if req.IncludeCredentials {
		slog.Info("audit: deploy package with credentials exported", "center", c.Name, "target", t.Name, "principal", auth.Principal(r.Context()))
	}
	writePackage(w, pkg, t.Ref(), req.Format)
}

func (s *Service) applyHandler(w http.ResponseWriter, r *http.Request) {
	var req request
	if err := obs.ReadJSON(r, &req); err != nil {
		obs.Error(w, 400, err.Error())
		return
	}
	c, t, err := s.loadCenterTarget(r.Context(), &req)
	if err != nil {
		obs.Error(w, 404, err.Error())
		return
	}
	d := s.deploy(r.Context(), c, t, req.Options, req.DryRun, "apply")
	code := 200
	if d.Status == "failed" {
		code = 502
	}
	obs.WriteJSON(w, code, d)
}

// deploy renders and applies, and records the outcome.
func (s *Service) deploy(ctx context.Context, c *model.Center, t *Target, o PackageOptions, dryRun bool, action string) *Deployment {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if dryRun {
		action = "dry-run"
	}
	d := &Deployment{ID: newID(), Action: action, Center: c.Name, Target: t.Name, Provider: t.Provider, Principal: auth.Principal(ctx),
		KeyFingerprint: c.KeyHash, CreatedAt: time.Now().UTC()}
	pkg, notAfter, err := s.render(ctx, c, t, o, true)
	if err != nil {
		d.Status, d.Error = "failed", err.Error()
		s.record(ctx, d)
		return d
	}
	d.Namespace, d.Objects, d.Notes, d.Options, d.CertNotAfter = pkg.Namespace, objNames(pkg.Objects), pkg.Notes, s.options(t, o), notAfter
	d.Endpoint, err = s.apply(ctx, t, pkg, dryRun)
	switch {
	case err != nil:
		d.Status, d.Error = "failed", err.Error()
	case dryRun:
		d.Status = "validated"
	default:
		d.Status = "applied"
		if c.Platform != ResourceKind(t.Provider) {
			c.Platform = ResourceKind(t.Provider)
			c.SharedKey = nil // keep the stored key
			_ = s.Store.UpsertCenter(ctx, c)
		}
	}
	s.record(ctx, d)
	return d
}

func (s *Service) undeployHandler(w http.ResponseWriter, r *http.Request) {
	var req request
	if err := obs.ReadJSON(r, &req); err != nil {
		obs.Error(w, 400, err.Error())
		return
	}
	t, err := s.target(r.Context(), req.Target)
	if err != nil {
		obs.Error(w, 404, "target: "+err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	opts := s.options(t, req.Options).withDefaults(req.Center)
	d := &Deployment{ID: newID(), Action: "undeploy", Center: req.Center, Target: t.Name, Provider: t.Provider, Namespace: opts.Namespace,
		Principal: auth.Principal(ctx), CreatedAt: time.Now().UTC()}
	conn, err := s.connect(ctx, t)
	if err == nil {
		d.Endpoint = conn.Endpoint
		md := func(kind, apiVersion string) Object {
			return Object{"apiVersion": apiVersion, "kind": kind, "metadata": map[string]any{"name": workerName, "namespace": opts.Namespace}}
		}
		objs := []Object{md("HorizontalPodAutoscaler", "autoscaling/v2"), md("Deployment", "apps/v1"), md("PodDisruptionBudget", "policy/v1"),
			md("NetworkPolicy", "networking.k8s.io/v1"), md("ServiceAccount", "v1")}
		for _, kind := range []string{"ConfigMap", "Secret"} {
			objs = append(objs, Object{"apiVersion": "v1", "kind": kind, "metadata": map[string]any{"name": secretName, "namespace": opts.Namespace}})
		}
		if req.DeleteNamespace {
			objs = append(objs, Object{"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{"name": opts.Namespace}})
		}
		for _, o := range objs {
			if err = conn.Kube.Delete(ctx, o); err != nil {
				break
			}
		}
		d.Objects = objNames(objs)
	}
	if err != nil {
		d.Status, d.Error = "failed", err.Error()
	} else {
		d.Status = "removed"
	}
	s.record(ctx, d)
	code := 200
	if err != nil {
		code = 502
	}
	obs.WriteJSON(w, code, d)
}

func (s *Service) listDeployments(w http.ResponseWriter, r *http.Request) {
	h, err := s.history(r.Context())
	if err != nil {
		storeErr(w, err)
		return
	}
	center, target := r.URL.Query().Get("center"), r.URL.Query().Get("target")
	out := []*Deployment{}
	for _, d := range h {
		if (center == "" || d.Center == center) && (target == "" || d.Target == target) {
			out = append(out, d)
		}
	}
	obs.WriteJSON(w, 200, out)
}

func (s *Service) getDeployment(w http.ResponseWriter, r *http.Request) {
	h, err := s.history(r.Context())
	if err != nil {
		storeErr(w, err)
		return
	}
	for _, d := range h {
		if d.ID != r.PathValue("id") {
			continue
		}
		if d.Status == "applied" && r.URL.Query().Get("live") != "false" {
			if t, err := s.target(r.Context(), d.Target); err == nil {
				ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
				defer cancel()
				if c, err := s.connect(ctx, t); err == nil {
					if rs, err := c.Kube.DeploymentStatus(ctx, d.Namespace, workerName); err == nil {
						d.Rollout = rs
					} else {
						d.Rollout = &RolloutStatus{Message: err.Error()}
					}
				}
			}
		}
		obs.WriteJSON(w, 200, d)
		return
	}
	obs.Error(w, 404, "not found")
}

// lastApplied finds the most recent successful deployment of a center.
func (s *Service) lastApplied(ctx context.Context, center string) (*Deployment, error) {
	h, err := s.history(ctx)
	if err != nil {
		return nil, err
	}
	for _, d := range h {
		if d.Center == center && d.Status == "applied" {
			return d, nil
		}
	}
	return nil, store.ErrNotFound
}

// issueKey creates or rotates a center's shared key.
func (s *Service) issueKey(ctx context.Context, c *model.Center) error {
	raw, err := auth.DecodeKey(auth.NewSharedKey())
	if err != nil {
		return err
	}
	c.SharedKey = s.Sealer.Seal(raw, api.CenterKeyAAD(c.Name))
	c.KeyHash = auth.Fingerprint(raw)
	return s.Store.UpsertCenter(ctx, c)
}

// rotateHandler issues a new key and certificate for a center and redeploys
// it where it was last deployed, with the same options. Workers roll over
// one at a time; the old key stops working when the new one is stored, so
// in-flight polls of old pods fail until they are replaced (seconds).
func (s *Service) rotateHandler(w http.ResponseWriter, r *http.Request) {
	var req request
	if err := obs.ReadJSON(r, &req); err != nil {
		obs.Error(w, 400, err.Error())
		return
	}
	last, err := s.lastApplied(r.Context(), req.Center)
	if err != nil {
		obs.Error(w, 404, "no successful deployment of center "+req.Center+" to rotate")
		return
	}
	c, t, err := s.loadCenterTarget(r.Context(), &request{Center: req.Center, Target: last.Target})
	if err != nil {
		obs.Error(w, 404, err.Error())
		return
	}
	if err := s.issueKey(r.Context(), c); err != nil {
		storeErr(w, err)
		return
	}
	d := s.deploy(r.Context(), c, t, last.Options, false, "rotate")
	code := 200
	if d.Status == "failed" {
		code = 502
	}
	obs.WriteJSON(w, code, d)
}

// onboardHandler registers a monitoring center and deploys it to a public
// cloud cluster in one step: shared key, client certificate from the
// built-in CA, package, server-side apply, rollout. With mode=package the
// package (with credentials) is returned instead of applied, for clusters
// the orchestrator cannot reach.
func (s *Service) onboardHandler(w http.ResponseWriter, r *http.Request) {
	var req request
	if err := obs.ReadJSON(r, &req); err != nil {
		obs.Error(w, 400, err.Error())
		return
	}
	if !model.ValidName(req.Center) {
		obs.Error(w, 422, "invalid center name")
		return
	}
	ctx := r.Context()
	t, err := s.target(ctx, req.Target)
	if err != nil {
		obs.Error(w, 404, "target "+req.Target+": not found")
		return
	}
	opts := s.options(t, req.Options)
	if err := opts.withDefaults(req.Center).Validate(); err != nil {
		obs.Error(w, 422, err.Error())
		return
	}
	existing, err := s.Store.GetCenter(ctx, req.Center)
	isNew := errors.Is(err, store.ErrNotFound)
	if err != nil && !isNew {
		storeErr(w, err)
		return
	}
	if !isNew && !req.Rotate {
		obs.Error(w, 409, "center exists; pass rotate=true to issue new credentials and redeploy it")
		return
	}
	region := req.Region
	if region == "" {
		region = t.Region
	}
	c := &model.Center{Name: req.Center, Region: region, Platform: ResourceKind(t.Provider), Description: req.Description}
	if !isNew {
		c = existing
	}
	if req.DryRun {
		// Validate against the cluster without registering anything.
		tmp := *c
		raw, _ := auth.DecodeKey(auth.NewSharedKey())
		tmp.SharedKey = s.Sealer.Seal(raw, api.CenterKeyAAD(c.Name))
		d := s.deploy(ctx, &tmp, t, req.Options, true, "onboard")
		obs.WriteJSON(w, 200, map[string]any{"center": c, "deployment": d})
		return
	}
	if err := s.issueKey(ctx, c); err != nil {
		storeErr(w, err)
		return
	}
	if req.Mode == "package" {
		pkg, notAfter, err := s.render(ctx, c, t, req.Options, true)
		if err != nil {
			if isNew {
				_ = s.Store.DeleteCenter(ctx, c.Name)
			}
			obs.Error(w, 422, err.Error())
			return
		}
		s.record(ctx, &Deployment{ID: newID(), Action: "onboard", Status: "packaged", Center: c.Name, Target: t.Name, Provider: t.Provider,
			Namespace: pkg.Namespace, Objects: objNames(pkg.Objects), Options: opts, Notes: pkg.Notes, Principal: auth.Principal(ctx),
			KeyFingerprint: c.KeyHash, CertNotAfter: notAfter, CreatedAt: time.Now().UTC()})
		writePackage(w, pkg, t.Ref(), req.Format)
		return
	}
	d := s.deploy(ctx, c, t, req.Options, false, "onboard")
	if d.Status == "failed" && isNew {
		_ = s.Store.DeleteCenter(ctx, c.Name) // nothing half-registered; retry from scratch
	}
	code := 201
	if d.Status == "failed" {
		code = 502
	}
	obs.WriteJSON(w, code, map[string]any{"center": c, "keyFingerprint": c.KeyHash, "deployment": d})
}
