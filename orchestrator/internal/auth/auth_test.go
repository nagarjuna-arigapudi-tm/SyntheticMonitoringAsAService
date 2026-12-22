package auth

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
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func signJWT(t *testing.T, k *rsa.PrivateKey, kid string, claims map[string]any) string {
	enc := func(v any) string { b, _ := json.Marshal(v); return base64.RawURLEncoding.EncodeToString(b) }
	un := enc(map[string]string{"alg": "RS256", "kid": kid, "typ": "JWT"}) + "." + enc(claims)
	h := sha256.Sum256([]byte(un))
	sig, err := rsa.SignPKCS1v15(rand.Reader, k, crypto.SHA256, h[:])
	if err != nil {
		t.Fatal(err)
	}
	return un + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func TestOIDC(t *testing.T) {
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			json.NewEncoder(w).Encode(map[string]string{"issuer": srv.URL, "jwks_uri": srv.URL + "/keys"})
		case "/keys":
			json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{"kty": "RSA", "kid": "k1", "use": "sig",
				"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()), "e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes())}}})
		}
	}))
	defer srv.Close()
	o := &OIDC{Issuer: srv.URL, Audience: "synmon", Group: "synmon-admins", GroupClaim: "groups"}
	now := time.Now().Unix()
	good := map[string]any{"iss": srv.URL, "aud": []any{"synmon"}, "exp": now + 600, "email": "ops@example.com", "groups": []any{"x", "synmon-admins"}}
	who, err := o.Verify(context.Background(), signJWT(t, key, "k1", good))
	if err != nil || who != "ops@example.com" {
		t.Fatalf("%v %s", err, who)
	}
	for name, mut := range map[string]func(map[string]any){
		"wrong group":    func(c map[string]any) { c["groups"] = []any{"viewers"} },
		"wrong audience": func(c map[string]any) { c["aud"] = "other" },
		"expired":        func(c map[string]any) { c["exp"] = now - 3600 },
		"wrong issuer":   func(c map[string]any) { c["iss"] = "https://evil" },
	} {
		c := map[string]any{}
		for k, v := range good {
			c[k] = v
		}
		mut(c)
		if _, err := o.Verify(context.Background(), signJWT(t, key, "k1", c)); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	other, _ := rsa.GenerateKey(rand.Reader, 2048)
	if _, err := o.Verify(context.Background(), signJWT(t, other, "k1", good)); err == nil {
		t.Error("forged signature accepted")
	}

	// Bearer accepts the JWT and records the principal; Internal does not.
	SetOIDC(o)
	defer SetOIDC(nil)
	var principal string
	h := Bearer("static-admin", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { principal = Principal(r.Context()) }))
	req := httptest.NewRequest("GET", "/v1/jobs", nil)
	req.Header.Set("Authorization", "Bearer "+signJWT(t, key, "k1", good))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 || principal != "ops@example.com" {
		t.Fatalf("bearer JWT: %d %q", rec.Code, principal)
	}
	in := Internal("internal-tok", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	rec = httptest.NewRecorder()
	in.ServeHTTP(rec, req)
	if rec.Code != 401 {
		t.Fatalf("internal endpoint must refuse end-user JWTs, got %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	Internal("", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})).ServeHTTP(rec, req)
	if rec.Code != 403 {
		t.Fatalf("internal endpoint without token under OIDC must be closed, got %d", rec.Code)
	}
}

func TestCenterCA(t *testing.T) {
	cp, kp, err := NewSelfSignedCA("test-ca", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	ca, err := ParseCA(cp, kp)
	if err != nil {
		t.Fatal(err)
	}
	certPEM, keyPEM, notAfter, err := ca.IssueClient("frankfurt", 90*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if notAfter.After(time.Now().Add(2 * time.Hour)) {
		t.Fatal("client cert must not outlive the CA")
	}
	blk, _ := pem.Decode(certPEM)
	cert, _ := x509.ParseCertificate(blk.Bytes)
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(ca.CertPEM())
	if _, err := cert.Verify(x509.VerifyOptions{Roots: pool, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
		t.Fatal(err)
	}
	if cert.Subject.CommonName != "frankfurt" || cert.DNSNames[0] != "frankfurt" {
		t.Fatal("CN/SAN must be the center name (checked by the liaison)")
	}
	if kb, _ := pem.Decode(keyPEM); kb == nil || kb.Type != "PRIVATE KEY" {
		t.Fatal("key PEM")
	}
}
