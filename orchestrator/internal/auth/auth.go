// Package auth holds the security primitives:
//   - Sealer: AES-256-GCM encryption at rest for secrets and center keys.
//   - Worker request signing: every monitoring-center request carries an
//     HMAC-SHA256 signature made with the center's shared key, on top of the
//     mutual-TLS client certificate.
//   - Bearer-token checks for the management API and service-to-service calls.
package auth

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Sealer encrypts small values with AES-256-GCM.
type Sealer struct {
	aead cipher.AEAD
	key  []byte
}

// NewSealer builds a Sealer from a base64-encoded 32-byte key. If key is
// empty a random key is generated (dev only: data won't survive a restart).
func NewSealer(b64 string) (*Sealer, bool, error) {
	var key []byte
	ephemeral := false
	if b64 == "" {
		key = make([]byte, 32)
		_, _ = rand.Read(key)
		ephemeral = true
	} else {
		var err error
		key, err = base64.StdEncoding.DecodeString(b64)
		if err != nil || len(key) != 32 {
			return nil, false, errors.New("master key must be base64 of exactly 32 bytes")
		}
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, false, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, false, err
	}
	return &Sealer{aead: aead, key: key}, ephemeral, nil
}

// Derive returns a Sealer with its own key, derived from this one with
// HKDF-SHA256 for the given label. Each tenant (ORG) gets its own data key
// this way, so a ciphertext of one ORG can never be opened with another's key.
func (s *Sealer) Derive(label string) *Sealer {
	// HKDF (RFC 5869) with an empty salt, one 32-byte output block.
	ext := hmac.New(sha256.New, make([]byte, sha256.Size))
	ext.Write(s.key)
	prk := ext.Sum(nil)
	exp := hmac.New(sha256.New, prk)
	exp.Write([]byte("synmon/" + label))
	exp.Write([]byte{1})
	k := exp.Sum(nil)
	block, _ := aes.NewCipher(k)
	aead, _ := cipher.NewGCM(block)
	return &Sealer{aead: aead, key: k}
}

// Seal encrypts plaintext; aad binds the ciphertext to its purpose/name.
func (s *Sealer) Seal(plain []byte, aad string) []byte {
	nonce := make([]byte, s.aead.NonceSize())
	_, _ = rand.Read(nonce)
	return s.aead.Seal(nonce, nonce, plain, []byte(aad))
}

// Open decrypts a value produced by Seal.
func (s *Sealer) Open(ct []byte, aad string) ([]byte, error) {
	n := s.aead.NonceSize()
	if len(ct) < n {
		return nil, errors.New("ciphertext too short")
	}
	return s.aead.Open(nil, ct[:n], ct[n:], []byte(aad))
}

// NewSharedKey returns a random 32-byte key, base64 encoded.
func NewSharedKey() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return base64.StdEncoding.EncodeToString(b)
}

// Fingerprint returns a short, non-reversible id for a key.
func Fingerprint(key []byte) string {
	h := sha256.Sum256(key)
	return hex.EncodeToString(h[:8])
}

// Header names used by monitoring-center workers.
const (
	HdrCenter    = "X-Synmon-Center"
	HdrWorker    = "X-Synmon-Worker"
	HdrTimestamp = "X-Synmon-Timestamp"
	HdrNonce     = "X-Synmon-Nonce"
	HdrSignature = "X-Synmon-Signature"
)

// MaxSkew is the accepted clock difference for signed requests.
const MaxSkew = 5 * time.Minute

// StringToSign builds the canonical string that is signed.
func StringToSign(method, pathAndQuery, ts, nonce string, body []byte) string {
	h := sha256.Sum256(body)
	return strings.Join([]string{method, pathAndQuery, ts, nonce, hex.EncodeToString(h[:])}, "\n")
}

// Sign returns the hex HMAC-SHA256 signature.
func Sign(key []byte, s string) string {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(s))
	return hex.EncodeToString(m.Sum(nil))
}

// KeyLookup returns the raw shared key for a center.
type KeyLookup func(ctx context.Context, center string) ([]byte, error)

type ctxKey int

const (
	ctxCenter ctxKey = iota
	ctxWorker
)

// CenterFrom returns the authenticated center name.
func CenterFrom(ctx context.Context) string { v, _ := ctx.Value(ctxCenter).(string); return v }

// WorkerFrom returns the authenticated worker id.
func WorkerFrom(ctx context.Context) string { v, _ := ctx.Value(ctxWorker).(string); return v }

// WorkerAuth verifies the mTLS client certificate (when present/required) and
// the HMAC signature of monitoring-center requests.
type WorkerAuth struct {
	Lookup      KeyLookup
	RequireCert bool

	mu     sync.Mutex
	nonces map[string]time.Time
	cache  map[string]cachedKey
}

type cachedKey struct {
	key []byte
	exp time.Time
}

func (a *WorkerAuth) key(ctx context.Context, center string) ([]byte, error) {
	a.mu.Lock()
	if a.cache == nil {
		a.cache = map[string]cachedKey{}
	}
	if c, ok := a.cache[center]; ok && time.Now().Before(c.exp) {
		a.mu.Unlock()
		return c.key, nil
	}
	a.mu.Unlock()
	k, err := a.Lookup(ctx, center)
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	a.cache[center] = cachedKey{k, time.Now().Add(60 * time.Second)}
	a.mu.Unlock()
	return k, nil
}

func (a *WorkerAuth) seenNonce(n string, now time.Time) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.nonces == nil {
		a.nonces = map[string]time.Time{}
	}
	if len(a.nonces) > 100000 {
		for k, t := range a.nonces {
			if now.Sub(t) > 2*MaxSkew {
				delete(a.nonces, k)
			}
		}
	}
	if _, ok := a.nonces[n]; ok {
		return true
	}
	a.nonces[n] = now
	return false
}

func certAllowed(r *http.Request, center string) bool {
	if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
		return false
	}
	c := r.TLS.PeerCertificates[0]
	if c.Subject.CommonName == center || strings.HasPrefix(c.Subject.CommonName, center+".") {
		return true
	}
	for _, d := range c.DNSNames {
		if d == center || strings.HasPrefix(d, center+".") {
			return true
		}
	}
	return false
}

// Middleware wraps worker-facing handlers.
func (a *WorkerAuth) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		center, worker := r.Header.Get(HdrCenter), r.Header.Get(HdrWorker)
		ts, nonce, sig := r.Header.Get(HdrTimestamp), r.Header.Get(HdrNonce), r.Header.Get(HdrSignature)
		if center == "" || worker == "" || ts == "" || nonce == "" || sig == "" {
			http.Error(w, "missing authentication headers", http.StatusUnauthorized)
			return
		}
		if a.RequireCert && !certAllowed(r, center) {
			http.Error(w, "client certificate does not match center", http.StatusUnauthorized)
			return
		}
		ms, err := strconv.ParseInt(ts, 10, 64)
		now := time.Now()
		if err != nil || now.Sub(time.UnixMilli(ms)).Abs() > MaxSkew {
			http.Error(w, "timestamp outside allowed skew", http.StatusUnauthorized)
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, 16<<20))
		if err != nil {
			http.Error(w, "read body", http.StatusBadRequest)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		key, err := a.key(r.Context(), center)
		if err != nil || len(key) == 0 {
			http.Error(w, "unknown center", http.StatusUnauthorized)
			return
		}
		want := Sign(key, StringToSign(r.Method, r.URL.RequestURI(), ts, nonce, body))
		if !hmac.Equal([]byte(want), []byte(sig)) {
			http.Error(w, "bad signature", http.StatusUnauthorized)
			return
		}
		if a.seenNonce(center+"/"+nonce, now) {
			http.Error(w, "replayed request", http.StatusUnauthorized)
			return
		}
		ctx := context.WithValue(context.WithValue(r.Context(), ctxCenter, center), ctxWorker, worker)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// Bearer returns middleware requiring "Authorization: Bearer <token>": the
// static token, or a JWT accepted by the process-wide OIDC verifier (SetOIDC).
// It authenticates only and attaches an Identity; AppOwner and the tenancy
// package decide what the caller may do. With neither configured the check is
// disabled (dev only; logged at startup) and the caller counts as App owner.
func Bearer(token string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		o := globalOIDC.Load()
		if token == "" && o == nil {
			next.ServeHTTP(w, r.WithContext(WithIdentity(r.Context(), &Identity{AppOwner: true, Dev: true})))
			return
		}
		got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if token != "" && subtle.ConstantTimeCompare([]byte(got), []byte(token)) == 1 {
			next.ServeHTTP(w, r.WithContext(WithIdentity(r.Context(), &Identity{Subject: "admin-token", AppOwner: true})))
			return
		}
		if o != nil && strings.Count(got, ".") == 2 {
			id, err := o.VerifyIdentity(r.Context(), got)
			if err != nil {
				w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token", error_description="`+strings.ReplaceAll(err.Error(), `"`, "'")+`"`)
				http.Error(w, "unauthorized: "+err.Error(), http.StatusUnauthorized)
				return
			}
			next.ServeHTTP(w, r.WithContext(WithIdentity(r.Context(), id)))
			return
		}
		w.Header().Set("WWW-Authenticate", "Bearer")
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	})
}

// AppOwner is Bearer plus the App owner role: for platform endpoints
// (monitoring centers, cloud deploy, cost, releases, tenants).
func AppOwner(token string, next http.Handler) http.Handler {
	return Bearer(token, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !IsAppOwner(r.Context()) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"error":"forbidden: this needs the App owner role"}`)
			return
		}
		next.ServeHTTP(w, r)
	}))
}

// Internal guards service-to-service endpoints: only the static internal
// token is accepted, never an end-user JWT. With no token it stays open for
// single-process development, unless OIDC is on (a public deployment).
func Internal(token string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if token == "" {
			if globalOIDC.Load() != nil {
				http.Error(w, "SYNMON_INTERNAL_TOKEN is not configured", http.StatusForbidden)
				return
			}
			next.ServeHTTP(w, r)
			return
		}
		got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if subtle.ConstantTimeCompare([]byte(got), []byte(token)) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// SignRequest signs an outgoing request (used by tests and Go clients).
func SignRequest(r *http.Request, center, worker string, key, body []byte) {
	ts := strconv.FormatInt(time.Now().UnixMilli(), 10)
	nb := make([]byte, 12)
	_, _ = rand.Read(nb)
	nonce := hex.EncodeToString(nb)
	r.Header.Set(HdrCenter, center)
	r.Header.Set(HdrWorker, worker)
	r.Header.Set(HdrTimestamp, ts)
	r.Header.Set(HdrNonce, nonce)
	r.Header.Set(HdrSignature, Sign(key, StringToSign(r.Method, r.URL.RequestURI(), ts, nonce, body)))
}

// DecodeKey decodes a base64 shared key.
func DecodeKey(b64 string) ([]byte, error) {
	k, err := base64.StdEncoding.DecodeString(strings.TrimSpace(b64))
	if err != nil || len(k) < 16 {
		return nil, fmt.Errorf("shared key must be base64 and at least 16 bytes")
	}
	return k, nil
}
