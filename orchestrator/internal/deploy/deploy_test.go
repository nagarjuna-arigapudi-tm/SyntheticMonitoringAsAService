package deploy

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/synmon-aas/orchestrator/internal/auth"
	"github.com/synmon-aas/orchestrator/internal/model"
	"github.com/synmon-aas/orchestrator/internal/secrets"
	"github.com/synmon-aas/orchestrator/internal/store/memstore"
)

// fakeAPIServer is a tiny Kubernetes API server: server-side apply, get,
// delete, /version.
type fakeAPIServer struct {
	mu      sync.Mutex
	objects map[string]Object
	tokens  []string
	deletes []string
	ctypes  []string
	queries []string
}

func (f *fakeAPIServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tokens = append(f.tokens, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	if r.URL.Path == "/version" {
		io.WriteString(w, `{"gitVersion":"v1.31.2-eks-1"}`)
		return
	}
	switch r.Method {
	case "PATCH":
		f.ctypes = append(f.ctypes, r.Header.Get("Content-Type"))
		f.queries = append(f.queries, r.URL.RawQuery)
		var o Object
		json.NewDecoder(r.Body).Decode(&o)
		if r.URL.Query().Get("dryRun") == "" {
			if o["kind"] == "Deployment" {
				n := o["spec"].(map[string]any)["replicas"]
				o["status"] = map[string]any{"replicas": n, "updatedReplicas": n, "readyReplicas": n, "availableReplicas": n, "observedGeneration": 1.0}
				o["metadata"].(map[string]any)["generation"] = 1.0
			}
			f.objects[r.URL.Path] = o
		}
		json.NewEncoder(w).Encode(o)
	case "GET":
		o, ok := f.objects[r.URL.Path]
		if !ok {
			w.WriteHeader(404)
			io.WriteString(w, `{"kind":"Status","reason":"NotFound","message":"not found"}`)
			return
		}
		json.NewEncoder(w).Encode(o)
	case "DELETE":
		f.deletes = append(f.deletes, r.URL.Path)
		if _, ok := f.objects[r.URL.Path]; !ok {
			w.WriteHeader(404)
			return
		}
		delete(f.objects, r.URL.Path)
		io.WriteString(w, `{}`)
	}
}

type env struct {
	t      *testing.T
	st     *memstore.Store
	svc    *Service
	mux    *http.ServeMux
	api    *fakeAPIServer
	srv    *httptest.Server
	caData string
}

func setup(t *testing.T) *env {
	st, _ := memstore.New("")
	sealer, _, _ := auth.NewSealer("")
	sec := &secrets.Service{Store: st, Sealer: sealer}
	if err := sec.Put(context.Background(), "k8s-token", "sa-token-123", ""); err != nil {
		t.Fatal(err)
	}
	caCert, caKey, _ := auth.NewSelfSignedCA("synmon-centers", 24*time.Hour)
	ca, err := auth.ParseCA(caCert, caKey)
	if err != nil {
		t.Fatal(err)
	}
	fake := &fakeAPIServer{objects: map[string]Object{}}
	srv := httptest.NewTLSServer(fake)
	t.Cleanup(srv.Close)
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	svc := &Service{Store: st, Sealer: sealer, Secrets: sec, CA: ca, CertTTL: 30 * 24 * time.Hour,
		Controllers: []string{"https://liaison-a.example.com", "https://liaison-b.example.com"}, DefaultImage: "synmon-monitoring-center:0.3.0"}
	mux := http.NewServeMux()
	svc.Routes(mux)
	return &env{t: t, st: st, svc: svc, mux: mux, api: fake, srv: srv, caData: base64.StdEncoding.EncodeToString(certPEM)}
}

func (e *env) call(method, path string, body any) (int, []byte) {
	var b []byte
	if body != nil {
		b, _ = json.Marshal(body)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	e.mux.ServeHTTP(w, req)
	return w.Code, w.Body.Bytes()
}

func TestRenderIsHardenedForPublicCloud(t *testing.T) {
	pkg, err := Render(AWS, "eu-west-1a", "eu-west-1", Credentials{SharedKey: "a2V5", TLSCert: "CERT", TLSKey: "KEY"},
		PackageOptions{Controllers: []string{"https://l.example.com"}, WorkloadIdentity: "arn:aws:iam::1:role/w", Autoscale: &Autoscale{Min: 2, Max: 6}})
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]Object{}
	for _, o := range pkg.Objects {
		kinds[o["kind"].(string)] = o
	}
	for _, k := range []string{"Namespace", "ServiceAccount", "ConfigMap", "Secret", "Deployment", "PodDisruptionBudget", "HorizontalPodAutoscaler", "NetworkPolicy"} {
		if kinds[k] == nil {
			t.Fatalf("missing %s", k)
		}
	}
	nsLabels := kinds["Namespace"]["metadata"].(map[string]any)["labels"].(map[string]any)
	if nsLabels["pod-security.kubernetes.io/enforce"] != "restricted" {
		t.Fatal("namespace must enforce the restricted Pod Security Standard")
	}
	if kinds["ServiceAccount"]["metadata"].(map[string]any)["annotations"].(map[string]any)["eks.amazonaws.com/role-arn"] != "arn:aws:iam::1:role/w" {
		t.Fatal("IRSA annotation missing")
	}
	spec := kinds["Deployment"]["spec"].(map[string]any)
	if _, ok := spec["replicas"]; ok {
		t.Fatal("replicas must be left to the HPA")
	}
	pod := spec["template"].(map[string]any)["spec"].(map[string]any)
	ctr := pod["containers"].([]any)[0].(map[string]any)
	sc := ctr["securityContext"].(map[string]any)
	if sc["readOnlyRootFilesystem"] != true || sc["allowPrivilegeEscalation"] != false || pod["securityContext"].(map[string]any)["runAsUser"] != 10001 {
		t.Fatalf("container not hardened: %v", sc)
	}
	np := ToYAML([]Object{kinds["NetworkPolicy"]})
	if !strings.Contains(np, "169.254.0.0/16") {
		t.Fatalf("metadata range not blocked:\n%s", np)
	}
	if kinds["ConfigMap"]["data"].(map[string]any)["SYNMON_RESOURCE_KIND"] != "eks" {
		t.Fatal("cost kind")
	}
	red := pkg.Redacted()
	if strings.Contains(ToYAML(red.Objects), "a2V5") || !strings.Contains(ToYAML(pkg.Objects), base64.StdEncoding.EncodeToString([]byte("a2V5"))) {
		t.Fatal("redaction")
	}
	script := pkg.Script(ClusterRef{Provider: AWS, Cluster: "prod", Region: "eu-west-1"})
	for _, want := range []string{"aws eks update-kubeconfig --name 'prod' --region 'eu-west-1'", "<<'SYNMON_MANIFESTS'", "CONTAINS CREDENTIALS", "rollout status deployment/synmon-worker"} {
		if !strings.Contains(script, want) {
			t.Fatalf("script lacks %q", want)
		}
	}
	if _, err := Render(GCP, "c", "", Credentials{SharedKey: "k"}, PackageOptions{Controllers: []string{"http://plain"}}); err == nil {
		t.Fatal("plain http controller must be rejected")
	}
}

func TestOnboardDeployRotateUndeploy(t *testing.T) {
	e := setup(t)
	code, body := e.call("PUT", "/v1/deploy/targets/dev-cluster", map[string]any{
		"provider": "kubernetes", "endpoint": e.srv.URL, "caData": e.caData, "credentials": map[string]any{"tokenSecret": "k8s-token"},
		"defaults": map[string]any{"replicas": 3}})
	if code != 201 {
		t.Fatalf("put target %d %s", code, body)
	}
	if code, body = e.call("POST", "/v1/deploy/targets/dev-cluster/test", nil); !strings.Contains(string(body), `"ok":true`) {
		t.Fatalf("test target %d %s", code, body)
	}
	// Dry run registers nothing.
	if code, body = e.call("POST", "/v1/onboard", map[string]any{"center": "frankfurt", "target": "dev-cluster", "dryRun": true}); code != 200 || !strings.Contains(string(body), `"validated"`) {
		t.Fatalf("dry run %d %s", code, body)
	}
	if _, err := e.st.GetCenter(context.Background(), "frankfurt"); err == nil {
		t.Fatal("dry run must not register the center")
	}
	code, body = e.call("POST", "/v1/onboard", map[string]any{"center": "frankfurt", "target": "dev-cluster", "region": "eu-central"})
	if code != 201 {
		t.Fatalf("onboard %d %s", code, body)
	}
	c, err := e.st.GetCenter(context.Background(), "frankfurt")
	if err != nil || c.Platform != "k8s" || c.Region != "eu-central" {
		t.Fatalf("center %+v %v", c, err)
	}
	fp1 := c.KeyHash
	for _, tok := range e.api.tokens {
		if tok != "sa-token-123" {
			t.Fatalf("API server got token %q", tok)
		}
	}
	for i, ct := range e.api.ctypes {
		if ct != "application/apply-patch+yaml" || !strings.Contains(e.api.queries[i], "fieldManager=synmon-deployer") {
			t.Fatalf("not server-side apply: %s %s", ct, e.api.queries[i])
		}
	}
	sec := e.api.objects["/api/v1/namespaces/synmon-center-frankfurt/secrets/synmon-center"]
	if sec == nil {
		t.Fatal("secret not applied")
	}
	crt, _ := base64.StdEncoding.DecodeString(sec["data"].(map[string]any)["tls.crt"].(string))
	if !strings.Contains(string(crt), "BEGIN CERTIFICATE") {
		t.Fatal("client certificate not issued")
	}
	key, _ := base64.StdEncoding.DecodeString(sec["data"].(map[string]any)["SYNMON_SHARED_KEY"].(string))
	raw, _ := auth.DecodeKey(string(key))
	if auth.Fingerprint(raw) != fp1 {
		t.Fatal("deployed key does not match the registered center key")
	}
	dep := e.api.objects["/apis/apps/v1/namespaces/synmon-center-frankfurt/deployments/synmon-worker"]
	if dep["spec"].(map[string]any)["replicas"].(float64) != 3 {
		t.Fatal("target default replicas not used")
	}
	var resp struct{ Deployment Deployment }
	json.Unmarshal(body, &resp)
	if code, body = e.call("GET", "/v1/deploy/deployments/"+resp.Deployment.ID, nil); !strings.Contains(string(body), `"complete":true`) {
		t.Fatalf("live rollout %d %s", code, body)
	}
	if code, _ = e.call("POST", "/v1/onboard", map[string]any{"center": "frankfurt", "target": "dev-cluster"}); code != 409 {
		t.Fatalf("second onboard must conflict, got %d", code)
	}
	if code, body = e.call("POST", "/v1/deploy/rotate", map[string]any{"center": "frankfurt"}); code != 200 {
		t.Fatalf("rotate %d %s", code, body)
	}
	c, _ = e.st.GetCenter(context.Background(), "frankfurt")
	if c.KeyHash == fp1 {
		t.Fatal("rotate did not change the key")
	}
	// Package export without credentials has no Secret.
	code, body = e.call("POST", "/v1/deploy/package", map[string]any{"center": "frankfurt", "target": "dev-cluster", "format": "yaml"})
	if code != 200 || strings.Contains(string(body), "kind: Secret") || !strings.Contains(string(body), "externalSecret") {
		t.Fatalf("package %d\n%s", code, body)
	}
	if code, body = e.call("POST", "/v1/deploy/undeploy", map[string]any{"center": "frankfurt", "target": "dev-cluster", "deleteNamespace": true}); code != 200 {
		t.Fatalf("undeploy %d %s", code, body)
	}
	if _, ok := e.api.objects["/apis/apps/v1/namespaces/synmon-center-frankfurt/deployments/synmon-worker"]; ok {
		t.Fatal("deployment not removed")
	}
	_, body = e.call("GET", "/v1/deploy/deployments?center=frankfurt", nil)
	var h []Deployment
	json.Unmarshal(body, &h)
	actions := []string{}
	for _, d := range h {
		actions = append(actions, d.Action+":"+d.Status)
	}
	if strings.Join(actions, ",") != "undeploy:removed,rotate:applied,onboard:applied,dry-run:validated" {
		t.Fatalf("history %v", actions)
	}
}

func TestEKSDiscoveryAndAllowList(t *testing.T) {
	e := setup(t)
	eks := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/clusters/prod" || !strings.Contains(r.Header.Get("Authorization"), "/eu-west-1/eks/aws4_request") {
			t.Errorf("bad DescribeCluster %s %s", r.URL.Path, r.Header.Get("Authorization"))
		}
		json.NewEncoder(w).Encode(map[string]any{"cluster": map[string]any{"endpoint": e.srv.URL, "status": "ACTIVE",
			"certificateAuthority": map[string]any{"data": e.caData}}})
	}))
	defer eks.Close()
	e.svc.AWSEndpoints = map[string]string{"eks": eks.URL}
	ctx := context.Background()
	_ = (&secrets.Service{Store: e.st, Sealer: e.svc.Sealer}).Put(ctx, "aws-id", "AKIDEXAMPLE", "")
	_ = (&secrets.Service{Store: e.st, Sealer: e.svc.Sealer}).Put(ctx, "aws-secret", "s3cr3t", "")
	tgt := &Target{Name: "prod", Provider: AWS, Cluster: "prod", Region: "eu-west-1",
		Credentials: TargetCredentials{Source: "secrets", AccessKeyIDSecret: "aws-id", SecretAccessKeySecret: "aws-secret"}}
	if err := tgt.Validate(); err != nil {
		t.Fatal(err)
	}
	c, err := e.svc.connect(ctx, tgt)
	if err != nil {
		t.Fatal(err)
	}
	if v, err := c.Kube.Version(ctx); err != nil || v != "v1.31.2-eks-1" {
		t.Fatalf("%v %s", err, v)
	}
	if last := e.api.tokens[len(e.api.tokens)-1]; !strings.HasPrefix(last, "k8s-aws-v1.") {
		t.Fatalf("EKS token expected, got %q", last)
	}
	e.svc.AllowedHosts = []string{".eks.amazonaws.com"}
	if _, err := e.svc.connect(ctx, tgt); err == nil || !strings.Contains(err.Error(), "SYNMON_DEPLOY_ALLOWED_TARGETS") {
		t.Fatalf("allow-list not enforced: %v", err)
	}
}

func TestTargetValidation(t *testing.T) {
	for _, tc := range []struct {
		t  Target
		ok bool
	}{
		{Target{Name: "a", Provider: AWS, Cluster: "c", Region: "us-east-1"}, true},
		{Target{Name: "a", Provider: AWS, Cluster: "c"}, false},
		{Target{Name: "g", Provider: GCP, Cluster: "c", Region: "europe-west4", Project: "p"}, true},
		{Target{Name: "z", Provider: Azure, Cluster: "c", ResourceGroup: "rg", Subscription: "s"}, true},
		{Target{Name: "z", Provider: Azure, Cluster: "c", ResourceGroup: "rg", Subscription: "s", Credentials: TargetCredentials{Source: "secrets"}}, false},
		{Target{Name: "k", Provider: Kubernetes, Endpoint: "http://insecure", Credentials: TargetCredentials{TokenSecret: "t"}}, false},
		{Target{Name: "x", Provider: "oracle"}, false},
	} {
		if err := tc.t.Validate(); (err == nil) != tc.ok {
			t.Errorf("%+v: %v", tc.t, err)
		}
	}
	_ = model.ValidName
}
