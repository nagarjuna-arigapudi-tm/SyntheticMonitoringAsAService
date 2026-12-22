// Package cloud holds minimal, dependency-free clients for the identity and
// token services of AWS, Google Cloud and Microsoft Azure. They are shared by
// the cloud deployer (EKS/GKE/AKS), managed-database IAM authentication,
// KMS-wrapped master keys, cloud secret managers and the DynamoDB / Firestore /
// Cosmos DB stores.
//
// Every client prefers workload identity (IRSA / EKS Pod Identity, GKE
// Workload Identity, Azure Workload Identity) and falls back to explicit
// credentials only when they are configured. Nothing here imports a cloud SDK:
// the orchestrator stays a single static binary with one third-party module.
package cloud

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Error is a non-2xx answer from a cloud API.
type Error struct {
	Status  int
	Code    string // provider error code / type, when known
	Message string
}

func (e *Error) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("%d %s: %s", e.Status, e.Code, e.Message)
	}
	return fmt.Sprintf("%d: %s", e.Status, e.Message)
}

// StatusOf returns the HTTP status of a cloud Error, or 0.
func StatusOf(err error) int {
	if e, ok := err.(*Error); ok {
		return e.Status
	}
	return 0
}

// DefaultClient is used when a caller passes a nil *http.Client.
var DefaultClient = &http.Client{Timeout: 30 * time.Second}

func client(hc *http.Client) *http.Client {
	if hc == nil {
		return DefaultClient
	}
	return hc
}

// readBody reads at most 32 MiB.
func readBody(r io.Reader) ([]byte, error) { return io.ReadAll(io.LimitReader(r, 32<<20)) }

// doJSON sends a request with an optional JSON body and decodes a JSON answer.
// headers may set Authorization and anything else.
func doJSON(ctx context.Context, hc *http.Client, method, url string, headers map[string]string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client(hc).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, err := readBody(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		return parseError(resp.StatusCode, b)
	}
	if out != nil && len(b) > 0 {
		return json.Unmarshal(b, out)
	}
	return nil
}

// parseError understands the common error shapes of the three clouds.
func parseError(status int, b []byte) *Error {
	e := &Error{Status: status, Message: strings.TrimSpace(string(b))}
	var g struct {
		Error any    `json:"error"` // GCP {error:{status,message}}, Azure {error:{code,message}}, OAuth "invalid_grant"
		Desc  string `json:"error_description"`
		Type  string `json:"__type"` // AWS JSON protocol
		Msg   string `json:"message"`
		Msg2  string `json:"Message"`
		Code  string `json:"code"` // Cosmos DB
	}
	if json.Unmarshal(b, &g) != nil {
		return e
	}
	switch v := g.Error.(type) {
	case string:
		e.Code, e.Message = v, g.Desc
	case map[string]any:
		if s, ok := v["status"].(string); ok {
			e.Code = s
		}
		if s, ok := v["code"].(string); ok && e.Code == "" {
			e.Code = s
		}
		if s, ok := v["message"].(string); ok {
			e.Message = s
		}
	}
	if g.Type != "" {
		e.Code = g.Type
		if i := strings.LastIndex(e.Code, "#"); i >= 0 {
			e.Code = e.Code[i+1:]
		}
	}
	if g.Code != "" && e.Code == "" {
		e.Code = g.Code
	}
	for _, m := range []string{g.Msg, g.Msg2} {
		if m != "" {
			e.Message = m
		}
	}
	return e
}

// token is a cached bearer token.
type token struct {
	value string
	exp   time.Time
}

// tokenCache refreshes a token a few minutes before it expires and lets only
// one caller fetch at a time.
type tokenCache struct {
	mu sync.Mutex
	m  map[string]token
}

func (c *tokenCache) get(ctx context.Context, key string, fetch func(context.Context) (string, time.Time, error)) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = map[string]token{}
	}
	if t, ok := c.m[key]; ok && time.Until(t.exp) > 3*time.Minute {
		return t.value, nil
	}
	v, exp, err := fetch(ctx)
	if err != nil {
		return "", err
	}
	if exp.IsZero() {
		exp = time.Now().Add(50 * time.Minute)
	}
	c.m[key] = token{v, exp}
	return v, nil
}
