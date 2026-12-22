package internal_test

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/synmon-aas/orchestrator/internal/api"
	"github.com/synmon-aas/orchestrator/internal/auth"
	"github.com/synmon-aas/orchestrator/internal/model"
	"github.com/synmon-aas/orchestrator/internal/reporter"
	"github.com/synmon-aas/orchestrator/internal/secrets"
	"github.com/synmon-aas/orchestrator/internal/tenancy"
)

// idp is a fake OpenID Connect provider that signs tokens for test users.
type idp struct {
	srv *httptest.Server
	key *rsa.PrivateKey
}

func newIDP(t *testing.T) *idp {
	k, _ := rsa.GenerateKey(rand.Reader, 2048)
	p := &idp{key: k}
	p.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(map[string]string{"issuer": p.srv.URL, "jwks_uri": p.srv.URL + "/keys"})
		case "/keys":
			_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{"kty": "RSA", "kid": "k1", "use": "sig",
				"n": base64.RawURLEncoding.EncodeToString(k.N.Bytes()), "e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(k.E)).Bytes())}}})
		}
	}))
	t.Cleanup(p.srv.Close)
	return p
}

// token signs an ID token for a user of an ORG with the given groups.
func (p *idp) token(t *testing.T, user, org string, groups ...string) string {
	claims := map[string]any{"iss": p.srv.URL, "aud": "synmon-ui", "sub": user, "email": user + "@example.com",
		"exp": time.Now().Add(time.Hour).Unix(), "groups": groups}
	if org != "" {
		claims["org"] = org
	}
	enc := func(v any) string { b, _ := json.Marshal(v); return base64.RawURLEncoding.EncodeToString(b) }
	un := enc(map[string]string{"alg": "RS256", "kid": "k1", "typ": "JWT"}) + "." + enc(claims)
	h := sha256.Sum256([]byte(un))
	sig, err := rsa.SignPKCS1v15(rand.Reader, p.key, crypto.SHA256, h[:])
	if err != nil {
		t.Fatal(err)
	}
	return un + "." + base64.RawURLEncoding.EncodeToString(sig)
}

type tenantEnv struct {
	srv *httptest.Server
	sec *secrets.Service
	st  testStore
}

// do calls the management API with a bearer token ("" = none) and returns
// the status and decoded JSON body.
func (e *tenantEnv) do(t *testing.T, tok, method, path string, body any) (int, map[string]any, []any) {
	t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, e.srv.URL+path, rd)
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var obj map[string]any
	var arr []any
	if len(raw) > 0 && raw[0] == '[' {
		_ = json.Unmarshal(raw, &arr)
	} else {
		_ = json.Unmarshal(raw, &obj)
	}
	return resp.StatusCode, obj, arr
}

func (e *tenantEnv) want(t *testing.T, code int, tok, method, path string, body any) map[string]any {
	t.Helper()
	got, obj, _ := e.do(t, tok, method, path, body)
	if got != code {
		t.Fatalf("%s %s: got %d want %d: %v", method, path, got, code, obj)
	}
	return obj
}

func tenantJob(name string) map[string]any {
	return map[string]any{"name": name, "type": "api", "enabled": true, "schedule": map[string]any{"intervalSeconds": 60},
		"centers": []string{"mumbai"}, "api": map[string]any{"url": "https://shop.example.com/health", "headers": map[string]string{"Authorization": "Bearer ${secret:api-token}"}},
		"sinks": []map[string]any{{"type": "prometheus_remote_write", "url": "https://prom.example.com/api/v1/write"}}}
}

func setupTenants(t *testing.T) (*tenantEnv, *idp) {
	p := newIDP(t)
	st := newStore()
	cfg := testCfg(t)
	cfg.AdminToken = "owner-token"
	cfg.OIDCIssuer, cfg.OIDCAudience, cfg.OIDCAdminGroup = p.srv.URL, "synmon-ui", "synthetic_monitoring_app_owner"
	auth.SetOIDC(&auth.OIDC{Issuer: cfg.OIDCIssuer, Audience: cfg.OIDCAudience, Group: cfg.OIDCAdminGroup})
	t.Cleanup(func() { auth.SetOIDC(nil) })
	sealer, _, _ := auth.NewSealer("")
	_ = st.UpsertCenter(context.Background(), &model.Center{Name: "mumbai", SharedKey: sealer.Seal([]byte("k"), "x")})
	reg := &tenancy.Registry{Store: st, AppOwnerGroup: cfg.OIDCAdminGroup}
	sec := &secrets.Service{Store: st, Sealer: sealer, Tenancy: reg}
	mux := http.NewServeMux()
	(&api.API{Store: st, Cfg: cfg, Sealer: sealer, Tenancy: reg}).Routes(mux)
	sec.Routes(mux, cfg.AdminToken, "internal")
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &tenantEnv{srv: srv, sec: sec, st: st}, p
}

func TestTenantRolesAndIsolation(t *testing.T) {
	e, p := setupTenants(t)
	owner := "owner-token"
	ctx := context.Background()

	// App owner registers two ORGs; their users carry org=Acme / org=Globex.
	e.want(t, 201, owner, "POST", "/v1/orgs", map[string]any{"name": "acme", "displayName": "Acme", "claimValue": "Acme"})
	e.want(t, 201, owner, "POST", "/v1/orgs", map[string]any{"name": "globex", "claimValue": "Globex"})
	e.want(t, 409, owner, "POST", "/v1/orgs", map[string]any{"name": "other", "claimValue": "Acme"}) // claim already mapped

	acmeAdmin := p.token(t, "ann", "Acme", "synthetic_monitoring_client_admin")
	globexAdmin := p.token(t, "gus", "Globex", "synthetic_monitoring_client_admin")
	payEdit := p.token(t, "ed", "Acme", "synthetic_monitoring_payments_edit")
	payView := p.token(t, "vi", "Acme", "synthetic_monitoring_payments_view")
	searchView := p.token(t, "sv", "Acme", "synthetic_monitoring_search_view")
	globexEdit := p.token(t, "ge", "Globex", "synthetic_monitoring_payments_edit")
	ownerSSO := p.token(t, "ops", "", "synthetic_monitoring_app_owner")
	stranger := p.token(t, "x", "Initech", "synthetic_monitoring_client_admin")

	// Client admins register BUs; a BU editor may not.
	e.want(t, 201, acmeAdmin, "POST", "/v1/orgs/acme/bus", map[string]any{"name": "payments"})
	e.want(t, 201, acmeAdmin, "POST", "/v1/orgs/acme/bus", map[string]any{"name": "search"})
	bu := e.want(t, 201, globexAdmin, "POST", "/v1/orgs/globex/bus", map[string]any{"name": "payments"})
	if bu["editGroup"] != "synthetic_monitoring_payments_edit" {
		t.Fatalf("BU should report its SSO groups: %v", bu)
	}
	e.want(t, 403, payEdit, "POST", "/v1/orgs/acme/bus", map[string]any{"name": "hr"})
	e.want(t, 403, acmeAdmin, "POST", "/v1/orgs/globex/bus", map[string]any{"name": "hr"})
	e.want(t, 403, acmeAdmin, "POST", "/v1/orgs", map[string]any{"name": "mine"})
	e.want(t, 422, acmeAdmin, "POST", "/v1/orgs/acme/bus", map[string]any{"name": "Bad_Name"})

	// Who am I.
	me := e.want(t, 200, payEdit, "GET", "/v1/me", nil)
	if me["org"] != "acme" || me["clientAdmin"] != false || me["bus"].(map[string]any)["payments"].(map[string]any)["edit"] != true {
		t.Fatalf("me: %v", me)
	}
	if me := e.want(t, 200, stranger, "GET", "/v1/me", nil); !strings.Contains(me["problem"].(string), "not registered") {
		t.Fatalf("unregistered ORG must be explained: %v", me)
	}
	e.want(t, 403, stranger, "GET", "/v1/jobs", nil)
	if me := e.want(t, 200, ownerSSO, "GET", "/v1/me", nil); me["appOwner"] != true {
		t.Fatalf("SSO App owner: %v", me)
	}

	// The payments editor creates a job: ORG forced, BU picked (only one).
	acmeJob := e.want(t, 201, payEdit, "POST", "/v1/jobs", tenantJob("health"))
	if acmeJob["org"] != "acme" || acmeJob["bu"] != "payments" {
		t.Fatalf("scope: %v", acmeJob)
	}
	acmeID := acmeJob["id"].(string)
	// Same name in another ORG is fine; same name in the same ORG is not.
	globexJob := e.want(t, 201, globexEdit, "POST", "/v1/jobs", tenantJob("health"))
	e.want(t, 409, acmeAdmin, "POST", "/v1/jobs", map[string]any{"name": "health", "bu": "search", "type": "api", "enabled": true,
		"schedule": map[string]any{"intervalSeconds": 60}, "centers": []string{"mumbai"}, "api": map[string]any{"url": "https://a.example.com"}})
	// Tenants cannot write into another ORG or a BU they lack.
	j := tenantJob("x")
	j["org"] = "globex"
	e.want(t, 403, payEdit, "POST", "/v1/jobs", j)
	j = tenantJob("x")
	j["bu"] = "search"
	e.want(t, 403, payEdit, "POST", "/v1/jobs", j)
	e.want(t, 403, payView, "POST", "/v1/jobs", tenantJob("y"))
	e.want(t, 422, acmeAdmin, "POST", "/v1/jobs", tenantJob("needs-bu")) // client admin must name the BU

	// Visibility.
	for tok, n := range map[string]int{payEdit: 1, payView: 1, searchView: 0, acmeAdmin: 1, globexEdit: 1, owner: 2, ownerSSO: 2} {
		if _, _, arr := e.do(t, tok, "GET", "/v1/jobs", nil); len(arr) != n {
			t.Errorf("jobs visible: got %d want %d", len(arr), n)
		}
	}
	e.want(t, 404, searchView, "GET", "/v1/jobs/"+acmeID, nil)
	e.want(t, 404, globexEdit, "GET", "/v1/jobs/"+acmeID, nil) // existence does not leak
	e.want(t, 404, globexAdmin, "DELETE", "/v1/jobs/"+acmeID, nil)
	e.want(t, 200, payView, "GET", "/v1/jobs/health", nil) // by name inside the ORG
	e.want(t, 409, owner, "GET", "/v1/jobs/health", nil)   // App owner: ambiguous
	e.want(t, 200, owner, "GET", "/v1/jobs/acme%2Fhealth", nil)
	upd := tenantJob("health")
	upd["description"] = "changed"
	e.want(t, 403, payView, "PUT", "/v1/jobs/"+acmeID, upd)
	e.want(t, 200, payEdit, "PUT", "/v1/jobs/"+acmeID, upd)
	upd["org"] = "globex"
	e.want(t, 403, acmeAdmin, "PUT", "/v1/jobs/"+acmeID, upd) // only the App owner moves jobs between ORGs

	// Runs follow the job's visibility.
	_, _ = e.st.CreateRun(ctx, &model.Run{ID: "r-acme", JobID: acmeID, JobName: "health", Center: "mumbai", ScheduledAt: time.Now(), Status: model.RunSucceeded,
		Result: json.RawMessage(`{"durationMs":120}`)})
	_, _ = e.st.CreateRun(ctx, &model.Run{ID: "r-globex", JobID: globexJob["id"].(string), JobName: "health", Center: "mumbai", ScheduledAt: time.Now(), Status: model.RunFailed})
	if _, _, arr := e.do(t, payView, "GET", "/v1/runs", nil); len(arr) != 1 || arr[0].(map[string]any)["id"] != "r-acme" {
		t.Fatalf("runs for acme viewer: %v", arr)
	}
	e.want(t, 404, globexEdit, "GET", "/v1/runs/r-acme", nil)
	e.want(t, 200, payView, "GET", "/v1/runs/r-acme", nil)

	// Secrets: edit sets but cannot read; view and client admin read; the
	// App owner never reads; nobody crosses ORGs.
	e.want(t, 204, payEdit, "PUT", "/v1/secrets/acme/payments/api-token", map[string]string{"value": "acme-secret"})
	e.want(t, 204, globexEdit, "PUT", "/v1/secrets/globex/payments/api-token", map[string]string{"value": "globex-secret"})
	e.want(t, 403, payView, "PUT", "/v1/secrets/acme/payments/other", map[string]string{"value": "v"})
	e.want(t, 403, payEdit, "PUT", "/v1/secrets/globex/payments/api-token", map[string]string{"value": "stolen"})
	e.want(t, 403, payEdit, "GET", "/v1/secrets/acme/payments/api-token/value", nil)
	if v := e.want(t, 200, payView, "GET", "/v1/secrets/acme/payments/api-token/value", nil); v["value"] != "acme-secret" {
		t.Fatalf("viewer reads value: %v", v)
	}
	e.want(t, 200, acmeAdmin, "GET", "/v1/secrets/acme/payments/api-token/value", nil)
	e.want(t, 403, owner, "GET", "/v1/secrets/acme/payments/api-token/value", nil)
	e.want(t, 403, ownerSSO, "GET", "/v1/secrets/acme/payments/api-token/value", nil)
	e.want(t, 403, searchView, "GET", "/v1/secrets/acme/payments/api-token/value", nil)
	e.want(t, 403, globexAdmin, "GET", "/v1/secrets/acme/payments/api-token/value", nil)
	e.want(t, 204, owner, "PUT", "/v1/secrets/acme/payments/rotated", map[string]string{"value": "set-by-owner"}) // App owner may change
	_, _, list := e.do(t, payEdit, "GET", "/v1/secrets", nil)
	if len(list) != 2 {
		t.Fatalf("acme editor sees acme payments secrets only: %v", list)
	}
	for _, it := range list {
		if m := it.(map[string]any); m["org"] != "acme" || m["value"] != nil || m["canRead"] != false || m["canEdit"] != true {
			t.Fatalf("listing: %v", m)
		}
	}

	// Workers get each job's own secret; ciphertexts do not open in another ORG.
	if v, err := e.sec.ResolveFor(ctx, secrets.Scope{Org: "acme", BU: "payments"}, []string{"api-token"}); err != nil || v["api-token"] != "acme-secret" {
		t.Fatalf("acme scope: %v %v", v, err)
	}
	if v, err := e.sec.ResolveFor(ctx, secrets.Scope{Org: "globex", BU: "payments"}, []string{"api-token"}); err != nil || v["api-token"] != "globex-secret" {
		t.Fatalf("globex scope: %v %v", v, err)
	}
	if _, err := e.sec.ResolveFor(ctx, secrets.Scope{Org: "acme", BU: "search"}, []string{"api-token"}); err == nil {
		t.Fatal("another BU must not see the secret")
	}
	acmeSec, _ := e.st.GetSecret(ctx, model.SecretKey("acme", "payments", "api-token"))
	_ = e.st.PutSecret(ctx, &model.Secret{Name: model.SecretKey("globex", "payments", "copied"), Ciphertext: acmeSec.Ciphertext})
	if _, err := e.sec.ResolveFor(ctx, secrets.Scope{Org: "globex", BU: "payments"}, []string{"copied"}); err == nil {
		t.Fatal("a ciphertext copied to another ORG must not decrypt")
	}

	// External secret references need the App owner's allow-list.
	vj := tenantJob("vault-job")
	vj["api"] = map[string]any{"url": "https://a.example.com", "headers": map[string]string{"X": "${secret:vault:secret/data/globex/db#password}"}}
	e.want(t, 422, payEdit, "POST", "/v1/jobs", vj)
	if _, err := e.sec.ResolveFor(ctx, secrets.Scope{Org: "acme", BU: "payments"}, []string{"vault:secret/data/globex/db#password"}); err == nil ||
		!strings.Contains(err.Error(), "not allowed") {
		t.Fatalf("resolve must re-check: %v", err)
	}
	e.want(t, 200, owner, "PUT", "/v1/orgs/acme", map[string]any{"displayName": "Acme", "claimValue": "Acme", "secretRefPrefixes": []string{"vault:secret/data/acme/"}})
	vj["api"] = map[string]any{"url": "https://a.example.com", "headers": map[string]string{"X": "${secret:vault:secret/data/acme/db#password}"}}
	e.want(t, 201, payEdit, "POST", "/v1/jobs", vj)

	// Centers' own secrets and environment are off limits for tenants.
	for _, h := range []string{"${local:prod-db-password}", "${env:SYNMON_SHARED_KEY}"} {
		lj := tenantJob("local-job")
		lj["api"] = map[string]any{"url": "https://a.example.com", "headers": map[string]string{"X": h}}
		if b := e.want(t, 422, payEdit, "POST", "/v1/jobs", lj); !strings.Contains(b["error"].(string), "monitoring center's own") {
			t.Fatalf("%s: %v", h, b)
		}
	}
	uj := tenantJob("ui-local")
	uj["type"], uj["api"] = "ui", nil
	uj["ui"] = map[string]any{"steps": []map[string]any{{"action": "fill", "selector": map[string]string{"type": "css", "value": "#p"}, "valueSecret": "local:root-pw"}}}
	if b := e.want(t, 422, payEdit, "POST", "/v1/jobs", uj); !strings.Contains(b["error"].(string), "local:root-pw") {
		t.Fatalf("ui local ref: %v", b)
	}

	// Sinks: public https only for tenants by default.
	for _, sink := range []map[string]any{{"type": "file", "path": "x.jsonl"}, {"type": "otlp", "url": "http://collector.example.com"},
		{"type": "otlp", "url": "https://10.1.2.3:4318"}, {"type": "otlp", "url": "https://prometheus.monitoring.svc.cluster.local"}} {
		sj := tenantJob("sink-job")
		sj["sinks"] = []map[string]any{sink}
		e.want(t, 422, payEdit, "POST", "/v1/jobs", sj)
	}
	if err := (&tenancy.Org{}).CheckSinkURL("otlp", "https://otel.example.com"); err != nil {
		t.Fatal(err)
	}

	// Public reports: client admin only; readable without sign-in; no config.
	e.want(t, 403, payEdit, "PUT", "/v1/jobs/"+acmeID+"/public", map[string]bool{"public": true})
	pub := e.want(t, 200, acmeAdmin, "PUT", "/v1/jobs/"+acmeID+"/public", map[string]bool{"public": true})
	pid := pub["publicId"].(string)
	rep := e.want(t, 200, "", "GET", "/public/v1/reports/"+pid, nil)
	if rep["name"] != "health" || rep["api"] != nil || rep["sinks"] != nil || len(rep["runs"].([]any)) != 1 {
		t.Fatalf("public report: %v", rep)
	}
	if b, _ := json.Marshal(rep); strings.Contains(string(b), "secret") || strings.Contains(string(b), "shop.example.com") {
		t.Fatalf("public report leaks configuration: %s", b)
	}
	// An editor's update keeps the flag; the editor cannot switch it off.
	upd = tenantJob("health")
	upd["public"] = false
	if got := e.want(t, 200, payEdit, "PUT", "/v1/jobs/"+acmeID, upd); got["public"] != true || got["publicId"] != pid {
		t.Fatalf("editor must not change publication: %v", got)
	}
	e.want(t, 200, acmeAdmin, "PUT", "/v1/jobs/"+acmeID+"/public", map[string]bool{"public": false})
	e.want(t, 404, "", "GET", "/public/v1/reports/"+pid, nil)

	// Platform endpoints are the App owner's.
	for _, path := range []string{"/v1/observability/overview", "/v1/workers", "/v1/versions", "/v1/tenancy/settings"} {
		e.want(t, 403, acmeAdmin, "GET", path, nil)
		e.want(t, 200, owner, "GET", path, nil)
	}
	e.want(t, 403, acmeAdmin, "POST", "/v1/centers", map[string]any{"name": "evil"})
	if _, _, cs := e.do(t, payView, "GET", "/v1/centers", nil); len(cs) != 1 || cs[0].(map[string]any)["keyFingerprint"] != nil {
		t.Fatalf("tenants see centers without key fingerprints: %v", cs)
	}

	// A BU or ORG in use cannot be removed.
	e.want(t, 409, acmeAdmin, "DELETE", "/v1/orgs/acme/bus/payments", nil)
	e.want(t, 204, acmeAdmin, "DELETE", "/v1/orgs/acme/bus/search", nil)
	e.want(t, 409, owner, "DELETE", "/v1/orgs/globex", nil)

	// The App owner renames the groups; old names stop working, new ones work.
	e.want(t, 422, owner, "PUT", "/v1/tenancy/settings", map[string]any{"orgClaim": "org", "clientAdminGroup": "a", "buEditPattern": "x", "buViewPattern": "y"})
	e.want(t, 200, owner, "PUT", "/v1/tenancy/settings", map[string]any{"orgClaim": "org", "clientAdminGroup": "sm_{org}_admin",
		"buEditPattern": "sm_{org}_{bu}_edit", "buViewPattern": "sm_{org}_{bu}_view"})
	e.want(t, 403, payEdit, "GET", "/v1/jobs", nil)
	e.want(t, 200, p.token(t, "ed", "Acme", "sm_acme_payments_edit"), "GET", "/v1/jobs", nil)
	e.want(t, 403, p.token(t, "ed", "Acme", "sm_globex_payments_edit"), "GET", "/v1/jobs", nil)
}

func TestTenantJobsWaitForUpgrade(t *testing.T) {
	e, p := setupTenants(t)
	ctx := context.Background()
	e.want(t, 201, "owner-token", "POST", "/v1/orgs", map[string]any{"name": "acme", "claimValue": "Acme"})
	adm := p.token(t, "ann", "Acme", "synthetic_monitoring_client_admin")
	e.want(t, 201, adm, "POST", "/v1/orgs/acme/bus", map[string]any{"name": "payments"})
	_ = e.st.UpsertResource(ctx, &model.Resource{ID: "old-liaison", Component: "orchestrator-liaison", Kind: "ose",
		Meta: json.RawMessage(`{"release":"0.2.0"}`), LastSeen: time.Now()})
	j := tenantJob("health")
	j["bu"] = "payments"
	if _, body, _ := e.do(t, adm, "POST", "/v1/jobs", j); !strings.Contains(body["error"].(string), "orchestrator-liaison@0.2.0") {
		t.Fatalf("a 0.2 liaison must block tenant jobs: %v", body)
	}
	// Jobs of the default ORG (the App owner's) still work.
	e.want(t, 201, "owner-token", "POST", "/v1/jobs", map[string]any{"name": "own", "type": "api", "enabled": true,
		"schedule": map[string]any{"intervalSeconds": 60}, "centers": []string{"mumbai"}, "api": map[string]any{"url": "https://a.example.com"}})
	_ = e.st.StopResource(ctx, "old-liaison", time.Now())
	e.want(t, 201, adm, "POST", "/v1/jobs", j)
}

func TestReporterEgressGuard(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }))
	defer srv.Close()
	p := reporter.NewPusher(t.TempDir())
	sink := model.Sink{Type: "otlp", URL: srv.URL}
	s := []reporter.Sample{{Name: "x", Value: 1}}
	if err := p.Push(context.Background(), sink, reporter.Creds{}, s); err != nil {
		t.Fatalf("unguarded push to loopback: %v", err)
	}
	if err := p.Push(reporter.WithEgressGuard(context.Background()), sink, reporter.Creds{}, s); !errors.Is(err, reporter.ErrPrivateDestination) {
		t.Fatalf("guarded push to loopback must be refused: %v", err)
	}
	if err := p.Push(reporter.WithEgressGuard(context.Background()), model.Sink{Type: "file", Path: "x"}, reporter.Creds{}, s); err == nil {
		t.Fatal("guarded file sink must be refused")
	}
}

func TestLegacySecretsStayInDefaultOrg(t *testing.T) {
	st := newStore()
	sealer, _, _ := auth.NewSealer("")
	sec := &secrets.Service{Store: st, Sealer: sealer}
	ctx := context.Background()
	_ = sec.Put(ctx, "api-token", "legacy", "") // stored by release 0.2
	for _, sc := range []secrets.Scope{{}, {Org: "default", BU: "default"}} {
		if v, err := sec.ResolveFor(ctx, sc, []string{"api-token"}); err != nil || v["api-token"] != "legacy" {
			t.Fatalf("%+v: %v %v", sc, v, err)
		}
	}
	if _, err := sec.ResolveFor(ctx, secrets.Scope{Org: "default", BU: "other"}, []string{"api-token"}); err == nil {
		t.Fatal("legacy names belong to the default BU only")
	}
}
