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
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// GCPScopeCloudPlatform is the broad scope; IAM decides what is allowed.
const GCPScopeCloudPlatform = "https://www.googleapis.com/auth/cloud-platform"

// GCP issues OAuth2 access tokens for Google Cloud APIs. Credentials, in
// order: an explicit key JSON (service account or authorized user),
// GOOGLE_APPLICATION_CREDENTIALS, then the metadata server (GKE Workload
// Identity or the node's service account).
type GCP struct {
	key         *gcpKey
	hc          *http.Client
	now         func() time.Time
	MetadataURL string // default http://metadata.google.internal (GCE_METADATA_HOST overrides)
	cache       tokenCache
}

type gcpKey struct {
	Type         string `json:"type"`
	ClientEmail  string `json:"client_email"`
	PrivateKeyID string `json:"private_key_id"`
	PrivateKey   string `json:"private_key"`
	TokenURI     string `json:"token_uri"`
	ProjectID    string `json:"project_id"`
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
	RefreshToken string `json:"refresh_token"`
}

// NewGCP builds a GCP token source. keyJSON may be empty.
func NewGCP(keyJSON []byte, hc *http.Client) (*GCP, error) {
	g := &GCP{hc: client(hc), now: time.Now}
	if len(keyJSON) == 0 {
		if f := os.Getenv("GOOGLE_APPLICATION_CREDENTIALS"); f != "" {
			b, err := os.ReadFile(f)
			if err != nil {
				return nil, err
			}
			keyJSON = b
		}
	}
	if len(keyJSON) > 0 {
		var k gcpKey
		if err := json.Unmarshal(keyJSON, &k); err != nil {
			return nil, fmt.Errorf("parse GCP credentials: %w", err)
		}
		switch k.Type {
		case "service_account":
			if k.TokenURI == "" {
				k.TokenURI = "https://oauth2.googleapis.com/token"
			}
		case "authorized_user":
			k.TokenURI = "https://oauth2.googleapis.com/token"
		default:
			return nil, fmt.Errorf("unsupported GCP credential type %q (use a service account key or workload identity)", k.Type)
		}
		g.key = &k
	}
	g.MetadataURL = "http://metadata.google.internal"
	if h := os.Getenv("GCE_METADATA_HOST"); h != "" {
		g.MetadataURL = "http://" + h
	}
	return g, nil
}

// ProjectID returns the project of the key, or "" when using the metadata server.
func (g *GCP) ProjectID() string {
	if g.key != nil {
		return g.key.ProjectID
	}
	return ""
}

// Token returns an access token with the cloud-platform scope.
func (g *GCP) Token(ctx context.Context) (string, error) {
	return g.cache.get(ctx, GCPScopeCloudPlatform, g.fetch)
}

func (g *GCP) fetch(ctx context.Context) (string, time.Time, error) {
	var out struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	switch {
	case g.key != nil && g.key.Type == "service_account":
		jwt, err := g.signJWT()
		if err != nil {
			return "", time.Time{}, err
		}
		form := url.Values{"grant_type": {"urn:ietf:params:oauth:grant-type:jwt-bearer"}, "assertion": {jwt}}
		if err := postForm(ctx, g.hc, g.key.TokenURI, form, &out); err != nil {
			return "", time.Time{}, err
		}
	case g.key != nil:
		form := url.Values{"grant_type": {"refresh_token"}, "client_id": {g.key.ClientID},
			"client_secret": {g.key.ClientSecret}, "refresh_token": {g.key.RefreshToken}}
		if err := postForm(ctx, g.hc, g.key.TokenURI, form, &out); err != nil {
			return "", time.Time{}, err
		}
	default:
		if err := doJSON(ctx, g.hc, "GET", g.MetadataURL+"/computeMetadata/v1/instance/service-accounts/default/token",
			map[string]string{"Metadata-Flavor": "Google"}, nil, &out); err != nil {
			return "", time.Time{}, fmt.Errorf("GCP metadata server (workload identity): %w", err)
		}
	}
	if out.AccessToken == "" {
		return "", time.Time{}, errors.New("GCP token endpoint returned no access_token")
	}
	return out.AccessToken, g.now().Add(time.Duration(out.ExpiresIn) * time.Second), nil
}

func (g *GCP) signJWT() (string, error) {
	blk, _ := pem.Decode([]byte(g.key.PrivateKey))
	if blk == nil {
		return "", errors.New("GCP key: private_key is not PEM")
	}
	var priv *rsa.PrivateKey
	if k, err := x509.ParsePKCS8PrivateKey(blk.Bytes); err == nil {
		var ok bool
		if priv, ok = k.(*rsa.PrivateKey); !ok {
			return "", errors.New("GCP key: not an RSA key")
		}
	} else if k, err2 := x509.ParsePKCS1PrivateKey(blk.Bytes); err2 == nil {
		priv = k
	} else {
		return "", fmt.Errorf("GCP key: %w", err)
	}
	now := g.now().Unix()
	enc := func(v any) string { b, _ := json.Marshal(v); return base64.RawURLEncoding.EncodeToString(b) }
	unsigned := enc(map[string]string{"alg": "RS256", "typ": "JWT", "kid": g.key.PrivateKeyID}) + "." +
		enc(map[string]any{"iss": g.key.ClientEmail, "scope": GCPScopeCloudPlatform, "aud": g.key.TokenURI, "iat": now, "exp": now + 3600})
	h := sha256.Sum256([]byte(unsigned))
	sig, err := rsa.SignPKCS1v15(rand.Reader, priv, crypto.SHA256, h[:])
	if err != nil {
		return "", err
	}
	return unsigned + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

// DoJSON calls a Google API with a bearer token.
func (g *GCP) DoJSON(ctx context.Context, method, url string, in, out any) error {
	tok, err := g.Token(ctx)
	if err != nil {
		return err
	}
	return doJSON(ctx, g.hc, method, url, map[string]string{"Authorization": "Bearer " + tok}, in, out)
}

// GKECluster is what the deployer needs from clusters.get.
type GKECluster struct {
	Endpoint string `json:"endpoint"` // https URL
	CAData   string `json:"caData"`   // base64 PEM
	Version  string `json:"version"`
	Status   string `json:"status"`
}

// GKEAPI is the Kubernetes Engine API base URL (overridable for tests).
var GKEAPI = "https://container.googleapis.com"

// DescribeGKECluster returns the endpoint and CA of a GKE cluster. With
// private clusters, privateEndpoint selects the control plane's internal IP.
func (g *GCP) DescribeGKECluster(ctx context.Context, project, location, name string, privateEndpoint bool) (*GKECluster, error) {
	var out struct {
		Endpoint   string `json:"endpoint"`
		Status     string `json:"status"`
		Version    string `json:"currentMasterVersion"`
		MasterAuth struct {
			CA string `json:"clusterCaCertificate"`
		} `json:"masterAuth"`
		PrivateClusterConfig struct {
			PrivateEndpoint string `json:"privateEndpoint"`
		} `json:"privateClusterConfig"`
	}
	u := fmt.Sprintf("%s/v1/projects/%s/locations/%s/clusters/%s", GKEAPI, url.PathEscape(project), url.PathEscape(location), url.PathEscape(name))
	if err := g.DoJSON(ctx, "GET", u, nil, &out); err != nil {
		return nil, err
	}
	ep := out.Endpoint
	if privateEndpoint && out.PrivateClusterConfig.PrivateEndpoint != "" {
		ep = out.PrivateClusterConfig.PrivateEndpoint
	}
	if ep != "" && !strings.HasPrefix(ep, "https://") {
		ep = "https://" + ep
	}
	return &GKECluster{Endpoint: ep, CAData: out.MasterAuth.CA, Version: out.Version, Status: out.Status}, nil
}

func postForm(ctx context.Context, hc *http.Client, u string, form url.Values, out any) error {
	req, err := http.NewRequestWithContext(ctx, "POST", u, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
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
	return json.Unmarshal(b, out)
}
