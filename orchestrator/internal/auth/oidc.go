package auth

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// OIDC verifies ID / access tokens (RS256 JWTs) from an OpenID Connect
// provider: Amazon Cognito, Google, Microsoft Entra ID, Okta, Keycloak...
// With it the management API accepts "Authorization: Bearer <JWT>" from
// people signed in to the corporate IdP, so no shared admin token has to be
// handed around for a publicly reachable deployment.
type OIDC struct {
	Issuer     string // exact "iss" value, e.g. https://cognito-idp.<region>.amazonaws.com/<pool id>
	Audience   string // required "aud" (client id / app id URI)
	Group      string // when set, GroupClaim must contain it
	GroupClaim string // "groups" (Entra, Okta), "cognito:groups", "roles"...
	HTTP       *http.Client
	Now        func() time.Time

	mu      sync.Mutex
	keys    map[string]*rsa.PublicKey
	fetched time.Time
}

var globalOIDC atomic.Pointer[OIDC]

// SetOIDC enables JWT authentication in Bearer for the whole process.
func SetOIDC(o *OIDC) { globalOIDC.Store(o) }

type ctxPrincipal struct{}

// Principal returns who called the management API ("admin-token", the JWT's
// email / preferred_username / sub, or "" when authentication is disabled).
func Principal(ctx context.Context) string { v, _ := ctx.Value(ctxPrincipal{}).(string); return v }

func (o *OIDC) now() time.Time {
	if o.Now != nil {
		return o.Now()
	}
	return time.Now()
}

func (o *OIDC) client() *http.Client {
	if o.HTTP != nil {
		return o.HTTP
	}
	return &http.Client{Timeout: 10 * time.Second}
}

func (o *OIDC) getJSON(ctx context.Context, url string, out any) error {
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return err
	}
	resp, err := o.client().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// refresh loads the provider's signing keys (at most once a minute).
func (o *OIDC) refresh(ctx context.Context) error {
	if time.Since(o.fetched) < time.Minute && o.keys != nil {
		return nil
	}
	var disc struct {
		JWKSURI string `json:"jwks_uri"`
	}
	if err := o.getJSON(ctx, strings.TrimRight(o.Issuer, "/")+"/.well-known/openid-configuration", &disc); err != nil {
		return err
	}
	var jwks struct {
		Keys []struct {
			Kty, Kid, N, E, Use string
		} `json:"keys"`
	}
	if err := o.getJSON(ctx, disc.JWKSURI, &jwks); err != nil {
		return err
	}
	keys := map[string]*rsa.PublicKey{}
	for _, k := range jwks.Keys {
		if k.Kty != "RSA" || (k.Use != "" && k.Use != "sig") {
			continue
		}
		n, err1 := base64.RawURLEncoding.DecodeString(k.N)
		e, err2 := base64.RawURLEncoding.DecodeString(k.E)
		if err1 != nil || err2 != nil {
			continue
		}
		keys[k.Kid] = &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(new(big.Int).SetBytes(e).Int64())}
	}
	o.keys, o.fetched = keys, time.Now()
	return nil
}

func (o *OIDC) key(ctx context.Context, kid string) (*rsa.PublicKey, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if k, ok := o.keys[kid]; ok {
		return k, nil
	}
	if err := o.refresh(ctx); err != nil {
		return nil, err
	}
	if k, ok := o.keys[kid]; ok {
		return k, nil
	}
	return nil, fmt.Errorf("unknown signing key %q", kid)
}

func claimHas(v any, want string) bool {
	switch x := v.(type) {
	case string:
		return x == want || strings.Contains(" "+x+" ", " "+want+" ")
	case []any:
		for _, e := range x {
			if s, ok := e.(string); ok && s == want {
				return true
			}
		}
	}
	return false
}

// Identity is who called the management API, as the authentication layer
// saw it. Roles inside tenants (client admin, BU edit/view) are worked out
// from it by the tenancy package.
type Identity struct {
	Subject  string         // email / preferred_username / upn / sub, or "admin-token"
	Groups   []string       // values of the group claim
	Claims   map[string]any // every claim of the token (nil for the admin token)
	AppOwner bool           // admin token, the App owner group, or authentication off (dev)
	Dev      bool           // no authentication configured at all
}

type ctxIdentity struct{}

// IdentityFrom returns the caller's identity (nil outside Bearer).
func IdentityFrom(ctx context.Context) *Identity {
	v, _ := ctx.Value(ctxIdentity{}).(*Identity)
	return v
}

// WithIdentity attaches an identity to a context (tests and Go callers).
func WithIdentity(ctx context.Context, id *Identity) context.Context {
	ctx = context.WithValue(ctx, ctxIdentity{}, id)
	return context.WithValue(ctx, ctxPrincipal{}, id.Subject)
}

// IsAppOwner reports whether the caller holds the App owner role.
func IsAppOwner(ctx context.Context) bool { id := IdentityFrom(ctx); return id != nil && id.AppOwner }

// ClaimString returns a string claim; a list claim gives its first value.
func (id *Identity) ClaimString(name string) string {
	if id == nil || id.Claims == nil {
		return ""
	}
	switch v := id.Claims[name].(type) {
	case string:
		return v
	case []any:
		if len(v) > 0 {
			s, _ := v[0].(string)
			return s
		}
	}
	return ""
}

func groupsOf(v any) []string {
	switch x := v.(type) {
	case string:
		return strings.Fields(x)
	case []any:
		out := make([]string, 0, len(x))
		for _, e := range x {
			if s, ok := e.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

func (o *OIDC) groupClaim() string {
	if o.GroupClaim == "" {
		return "groups"
	}
	return o.GroupClaim
}

// Verify checks signature, issuer, audience, time and group; it returns the
// principal name.
func (o *OIDC) Verify(ctx context.Context, tok string) (string, error) {
	id, err := o.VerifyIdentity(ctx, tok)
	if err != nil {
		return "", err
	}
	if o.Group != "" && !id.AppOwner {
		return "", fmt.Errorf("JWT lacks %s %q", o.groupClaim(), o.Group)
	}
	return id.Subject, nil
}

// VerifyIdentity checks signature, issuer, audience and time, and returns the
// identity. Group membership is not required here: App owner is the Group
// value, tenant roles come from the tenancy package.
func (o *OIDC) VerifyIdentity(ctx context.Context, tok string) (*Identity, error) {
	sub, c, err := o.verify(ctx, tok)
	if err != nil {
		return nil, err
	}
	id := &Identity{Subject: sub, Claims: c, Groups: groupsOf(c[o.groupClaim()])}
	for _, g := range id.Groups {
		if o.Group != "" && g == o.Group {
			id.AppOwner = true
		}
	}
	return id, nil
}

func (o *OIDC) verify(ctx context.Context, tok string) (string, map[string]any, error) {
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return "", nil, errors.New("not a JWT")
	}
	var hdr struct{ Alg, Kid string }
	hb, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil || json.Unmarshal(hb, &hdr) != nil {
		return "", nil, errors.New("bad JWT header")
	}
	if hdr.Alg != "RS256" {
		return "", nil, fmt.Errorf("unsupported JWT alg %q", hdr.Alg)
	}
	k, err := o.key(ctx, hdr.Kid)
	if err != nil {
		return "", nil, err
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return "", nil, errors.New("bad JWT signature encoding")
	}
	h := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(k, crypto.SHA256, h[:], sig); err != nil {
		// The provider may have replaced a key under the same id: reload the
		// key set (at most once a minute) and try once more.
		o.mu.Lock()
		_ = o.refresh(ctx)
		k2 := o.keys[hdr.Kid]
		o.mu.Unlock()
		if k2 == nil || k2.Equal(k) || rsa.VerifyPKCS1v15(k2, crypto.SHA256, h[:], sig) != nil {
			return "", nil, errors.New("JWT signature invalid")
		}
	}
	cb, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", nil, errors.New("bad JWT claims")
	}
	var c map[string]any
	if err := json.Unmarshal(cb, &c); err != nil {
		return "", nil, errors.New("bad JWT claims")
	}
	now := float64(o.now().Unix())
	if exp, _ := c["exp"].(float64); exp == 0 || now > exp+60 {
		return "", nil, errors.New("JWT expired")
	}
	if nbf, ok := c["nbf"].(float64); ok && now+60 < nbf {
		return "", nil, errors.New("JWT not yet valid")
	}
	if iss, _ := c["iss"].(string); iss != o.Issuer {
		return "", nil, errors.New("JWT issuer mismatch")
	}
	// Cognito access tokens carry client_id instead of aud.
	if !claimHas(c["aud"], o.Audience) && c["client_id"] != o.Audience {
		return "", nil, errors.New("JWT audience mismatch")
	}
	for _, n := range []string{"email", "preferred_username", "upn", "sub"} {
		if s, ok := c[n].(string); ok && s != "" {
			return s, c, nil
		}
	}
	return "oidc", c, nil
}
