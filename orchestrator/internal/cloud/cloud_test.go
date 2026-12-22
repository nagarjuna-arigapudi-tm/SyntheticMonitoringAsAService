package cloud

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// AWS SigV4 test suite, "get-vanilla".
func TestSignV4Vanilla(t *testing.T) {
	req, _ := http.NewRequest("GET", "https://example.amazonaws.com/", nil)
	c := AWSCredentials{AccessKeyID: "AKIDEXAMPLE", SecretAccessKey: "wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY"}
	SignV4(req, nil, c, "us-east-1", "service", time.Date(2015, 8, 30, 12, 36, 0, 0, time.UTC))
	want := "AWS4-HMAC-SHA256 Credential=AKIDEXAMPLE/20150830/us-east-1/service/aws4_request, SignedHeaders=host;x-amz-date, Signature=5fa00fa31553b73ebf1942676e86291e8372ff2a2260956d9b8aae1d763fbf31"
	if got := req.Header.Get("Authorization"); got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}

func TestEKSTokenShape(t *testing.T) {
	a := NewAWS(AWSConfig{Region: "eu-west-1", AccessKeyID: "AKID", SecretAccessKey: "secret", SessionToken: "tok"}, nil)
	tok, exp, err := a.EKSToken(context.Background(), "prod-cluster")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(tok, "k8s-aws-v1.") || time.Until(exp) < 10*time.Minute {
		t.Fatalf("bad token %q exp %v", tok, exp)
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(tok, "k8s-aws-v1."))
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(string(raw))
	q := u.Query()
	if u.Host != "sts.eu-west-1.amazonaws.com" || q.Get("Action") != "GetCallerIdentity" || q.Get("X-Amz-Expires") != "60" ||
		q.Get("X-Amz-SignedHeaders") != "host;x-k8s-aws-id" || q.Get("X-Amz-Security-Token") != "tok" || len(q.Get("X-Amz-Signature")) != 64 {
		t.Fatalf("unexpected presigned URL %s", raw)
	}
}

func TestRDSAuthToken(t *testing.T) {
	a := NewAWS(AWSConfig{Region: "us-east-2", AccessKeyID: "AKID", SecretAccessKey: "secret"}, nil)
	tok, _, err := a.RDSAuthToken(context.Background(), "db.cluster-x.us-east-2.rds.amazonaws.com", 5432, "synmon")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(tok, "db.cluster-x.us-east-2.rds.amazonaws.com:5432/?Action=connect&DBUser=synmon&") ||
		!strings.Contains(tok, "%2Fus-east-2%2Frds-db%2Faws4_request") {
		t.Fatalf("bad token %s", tok)
	}
}

func TestAssumeRoleAndKMS(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		switch {
		case strings.Contains(string(body), "Action=AssumeRole&"):
			if !strings.Contains(r.Header.Get("Authorization"), "/us-east-1/sts/aws4_request") {
				t.Errorf("assume role not signed: %s", r.Header.Get("Authorization"))
			}
			io.WriteString(w, `<AssumeRoleResponse><AssumeRoleResult><Credentials><AccessKeyId>ASIA1</AccessKeyId><SecretAccessKey>s2</SecretAccessKey><SessionToken>t2</SessionToken><Expiration>2099-01-01T00:00:00Z</Expiration></Credentials></AssumeRoleResult></AssumeRoleResponse>`)
		case r.Header.Get("X-Amz-Target") == "TrentService.Decrypt":
			if !strings.Contains(r.Header.Get("Authorization"), "Credential=ASIA1/") || r.Header.Get("X-Amz-Security-Token") != "t2" {
				t.Errorf("KMS call did not use assumed credentials")
			}
			var in struct{ CiphertextBlob []byte }
			json.Unmarshal(body, &in)
			json.NewEncoder(w).Encode(map[string]any{"Plaintext": append([]byte("plain:"), in.CiphertextBlob...)})
		default:
			w.WriteHeader(400)
			io.WriteString(w, `{"__type":"com.amazon#ValidationException","message":"bad"}`)
		}
	}))
	defer srv.Close()
	a := NewAWS(AWSConfig{Region: "us-east-1", AccessKeyID: "AKID", SecretAccessKey: "s", RoleARN: "arn:aws:iam::1:role/r",
		Endpoints: map[string]string{"sts": srv.URL, "kms": srv.URL}}, nil)
	var out struct{ Plaintext []byte }
	if err := a.CallJSON(context.Background(), "kms", "TrentService.Decrypt", "1.1", map[string]any{"CiphertextBlob": []byte("x")}, &out); err != nil {
		t.Fatal(err)
	}
	if string(out.Plaintext) != "plain:x" {
		t.Fatalf("got %q", out.Plaintext)
	}
	err := a.CallJSON(context.Background(), "kms", "TrentService.Other", "1.1", map[string]any{}, nil)
	if e, ok := err.(*Error); !ok || e.Code != "ValidationException" || e.Status != 400 {
		t.Fatalf("error not parsed: %#v", err)
	}
}

func TestWebIdentity(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		if r.Form.Get("Action") != "AssumeRoleWithWebIdentity" || r.Form.Get("WebIdentityToken") != "jwt-token" || r.Header.Get("Authorization") != "" {
			t.Errorf("bad web identity call %v", r.Form)
		}
		io.WriteString(w, `<R><AssumeRoleWithWebIdentityResult><Credentials><AccessKeyId>ASIAW</AccessKeyId><SecretAccessKey>s</SecretAccessKey><SessionToken>t</SessionToken><Expiration>2099-01-01T00:00:00Z</Expiration></Credentials></AssumeRoleWithWebIdentityResult></R>`)
	}))
	defer srv.Close()
	f := filepath.Join(t.TempDir(), "token")
	os.WriteFile(f, []byte("jwt-token\n"), 0o600)
	t.Setenv("AWS_ACCESS_KEY_ID", "")
	t.Setenv("AWS_WEB_IDENTITY_TOKEN_FILE", f)
	t.Setenv("AWS_ROLE_ARN", "arn:aws:iam::1:role/irsa")
	a := NewAWS(AWSConfig{Region: "us-east-1", Endpoints: map[string]string{"sts": srv.URL}}, nil)
	c, err := a.Credentials(context.Background())
	if err != nil || c.AccessKeyID != "ASIAW" {
		t.Fatalf("%v %+v", err, c)
	}
}

func TestGCPServiceAccountJWT(t *testing.T) {
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	der, _ := x509.MarshalPKCS8PrivateKey(key)
	pemKey := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	calls := 0
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			calls++
			r.ParseForm()
			parts := strings.Split(r.Form.Get("assertion"), ".")
			if len(parts) != 3 {
				t.Fatalf("bad jwt")
			}
			sig, _ := base64.RawURLEncoding.DecodeString(parts[2])
			h := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
			if err := rsa.VerifyPKCS1v15(&key.PublicKey, crypto.SHA256, h[:], sig); err != nil {
				t.Errorf("signature: %v", err)
			}
			claims, _ := base64.RawURLEncoding.DecodeString(parts[1])
			var c map[string]any
			json.Unmarshal(claims, &c)
			if c["iss"] != "sa@p.iam.gserviceaccount.com" || c["aud"] != srv.URL+"/token" {
				t.Errorf("claims %v", c)
			}
			io.WriteString(w, `{"access_token":"ya29.x","expires_in":3600}`)
		case "/v1/projects/p/locations/europe-west1/clusters/c1":
			if r.Header.Get("Authorization") != "Bearer ya29.x" {
				t.Errorf("no bearer")
			}
			io.WriteString(w, `{"endpoint":"34.1.2.3","currentMasterVersion":"1.31","status":"RUNNING","masterAuth":{"clusterCaCertificate":"Q0E="},"privateClusterConfig":{"privateEndpoint":"10.0.0.2"}}`)
		}
	}))
	defer srv.Close()
	kj, _ := json.Marshal(map[string]string{"type": "service_account", "client_email": "sa@p.iam.gserviceaccount.com", "private_key": pemKey, "private_key_id": "k1", "token_uri": srv.URL + "/token", "project_id": "p"})
	g, err := NewGCP(kj, nil)
	if err != nil {
		t.Fatal(err)
	}
	old := GKEAPI
	GKEAPI = srv.URL
	defer func() { GKEAPI = old }()
	c, err := g.DescribeGKECluster(context.Background(), "p", "europe-west1", "c1", false)
	if err != nil || c.Endpoint != "https://34.1.2.3" || c.CAData != "Q0E=" {
		t.Fatalf("%v %+v", err, c)
	}
	c, _ = g.DescribeGKECluster(context.Background(), "p", "europe-west1", "c1", true)
	if c.Endpoint != "https://10.0.0.2" || calls != 1 {
		t.Fatalf("private endpoint %s, token calls %d (want cached)", c.Endpoint, calls)
	}
}

func TestAzureWorkloadIdentityAndAKS(t *testing.T) {
	kc := "apiVersion: v1\nclusters:\n- cluster:\n    certificate-authority-data: Q0FEQVRB\n    server: https://aks-abc.hcp.westeurope.azmk8s.io:443\n  name: c\n"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/tenant-1/oauth2/v2.0/token":
			r.ParseForm()
			if r.Form.Get("client_assertion") != "fed-jwt" || r.Form.Get("client_id") != "app-1" {
				t.Errorf("bad form %v", r.Form)
			}
			io.WriteString(w, `{"access_token":"aad-`+strings.ReplaceAll(r.Form.Get("scope"), "/", "_")+`","expires_in":3599}`)
		case strings.HasSuffix(r.URL.Path, "/listClusterUserCredential"):
			if r.Header.Get("Authorization") != "Bearer aad-https:__management.azure.com_.default" {
				t.Errorf("wrong scope: %s", r.Header.Get("Authorization"))
			}
			json.NewEncoder(w).Encode(map[string]any{"kubeconfigs": []map[string]string{{"value": base64.StdEncoding.EncodeToString([]byte(kc))}}})
		}
	}))
	defer srv.Close()
	f := filepath.Join(t.TempDir(), "fed")
	os.WriteFile(f, []byte("fed-jwt"), 0o600)
	a := NewAzure(AzureConfig{TenantID: "tenant-1", ClientID: "app-1", FederatedTokenFile: f, AuthorityHost: srv.URL}, nil)
	old := ARMAPI
	ARMAPI = srv.URL
	defer func() { ARMAPI = old }()
	c, err := a.DescribeAKSCluster(context.Background(), "sub", "rg", "aks1", false)
	if err != nil || c.Endpoint != "https://aks-abc.hcp.westeurope.azmk8s.io:443" || c.CAData != "Q0FEQVRB" {
		t.Fatalf("%v %+v", err, c)
	}
	tok, _ := a.Token(context.Background(), AzureScopeAKS)
	if !strings.HasPrefix(tok, "aad-6dae42f8") {
		t.Fatalf("aks token %s", tok)
	}
}

func TestFetchSecretField(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Amz-Target") != "secretsmanager.GetSecretValue" {
			t.Errorf("target %s", r.Header.Get("X-Amz-Target"))
		}
		io.WriteString(w, `{"SecretString":"{\"user\":\"u\",\"password\":\"p@ss\"}"}`)
	}))
	defer srv.Close()
	t.Setenv("AWS_ENDPOINT_URL_SECRETS_MANAGER", srv.URL)
	t.Setenv("AWS_ACCESS_KEY_ID", "AKID")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "s")
	t.Setenv("AWS_REGION", "us-east-1")
	a := &Ambient{}
	v, err := a.FetchSecret(context.Background(), "aws-sm:prod/db#password")
	if err != nil || v != "p@ss" {
		t.Fatalf("%v %q", err, v)
	}
}
