package cloud

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Well-known Azure token scopes.
const (
	AzureScopeARM      = "https://management.azure.com/.default"
	AzureScopeAKS      = "6dae42f8-4368-4678-94ff-3960e28e3630/.default" // AKS AAD server application
	AzureScopeKeyVault = "https://vault.azure.net/.default"
	AzureScopePostgres = "https://ossrdbms-aad.database.windows.net/.default"
)

// AzureConfig selects the Entra ID credential. Empty fields fall back to
// AZURE_TENANT_ID / AZURE_CLIENT_ID / AZURE_CLIENT_SECRET /
// AZURE_FEDERATED_TOKEN_FILE (Azure Workload Identity sets the last three),
// then to managed identity through IMDS.
type AzureConfig struct {
	TenantID           string
	ClientID           string
	ClientSecret       string
	FederatedTokenFile string
	AuthorityHost      string // default https://login.microsoftonline.com (AZURE_AUTHORITY_HOST)
	IMDSURL            string // default http://169.254.169.254
}

// Azure issues Entra ID access tokens.
type Azure struct {
	cfg   AzureConfig
	hc    *http.Client
	now   func() time.Time
	cache tokenCache
}

// NewAzure builds an Azure token source.
func NewAzure(cfg AzureConfig, hc *http.Client) *Azure {
	if cfg.TenantID == "" {
		cfg.TenantID = os.Getenv("AZURE_TENANT_ID")
	}
	if cfg.ClientID == "" {
		cfg.ClientID = os.Getenv("AZURE_CLIENT_ID")
	}
	if cfg.ClientSecret == "" && cfg.FederatedTokenFile == "" {
		cfg.ClientSecret = os.Getenv("AZURE_CLIENT_SECRET")
		cfg.FederatedTokenFile = os.Getenv("AZURE_FEDERATED_TOKEN_FILE")
	}
	if cfg.AuthorityHost == "" {
		cfg.AuthorityHost = os.Getenv("AZURE_AUTHORITY_HOST")
	}
	if cfg.AuthorityHost == "" {
		cfg.AuthorityHost = "https://login.microsoftonline.com"
	}
	if cfg.IMDSURL == "" {
		cfg.IMDSURL = "http://169.254.169.254"
	}
	return &Azure{cfg: cfg, hc: client(hc), now: time.Now}
}

// Token returns an access token for scope (e.g. AzureScopeARM).
func (a *Azure) Token(ctx context.Context, scope string) (string, error) {
	return a.cache.get(ctx, scope, func(ctx context.Context) (string, time.Time, error) { return a.fetch(ctx, scope) })
}

func (a *Azure) fetch(ctx context.Context, scope string) (string, time.Time, error) {
	var out struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   any    `json:"expires_in"` // number (AAD) or string (IMDS)
		ExpiresOn   string `json:"expires_on"`
	}
	c := a.cfg
	if c.TenantID != "" && c.ClientID != "" && (c.ClientSecret != "" || c.FederatedTokenFile != "") {
		form := url.Values{"client_id": {c.ClientID}, "scope": {scope}, "grant_type": {"client_credentials"}}
		if c.FederatedTokenFile != "" {
			b, err := os.ReadFile(c.FederatedTokenFile)
			if err != nil {
				return "", time.Time{}, err
			}
			form.Set("client_assertion_type", "urn:ietf:params:oauth:client-assertion-type:jwt-bearer")
			form.Set("client_assertion", strings.TrimSpace(string(b)))
		} else {
			form.Set("client_secret", c.ClientSecret)
		}
		u := strings.TrimRight(c.AuthorityHost, "/") + "/" + url.PathEscape(c.TenantID) + "/oauth2/v2.0/token"
		if err := postForm(ctx, a.hc, u, form, &out); err != nil {
			return "", time.Time{}, err
		}
	} else {
		q := url.Values{"api-version": {"2018-02-01"}, "resource": {strings.TrimSuffix(scope, "/.default")}}
		if c.ClientID != "" {
			q.Set("client_id", c.ClientID) // user-assigned managed identity
		}
		ctx2, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if err := doJSON(ctx2, a.hc, "GET", c.IMDSURL+"/metadata/identity/oauth2/token?"+q.Encode(),
			map[string]string{"Metadata": "true"}, nil, &out); err != nil {
			return "", time.Time{}, fmt.Errorf("Azure managed identity (IMDS): %w", err)
		}
	}
	if out.AccessToken == "" {
		return "", time.Time{}, errors.New("Azure token endpoint returned no access_token")
	}
	exp := time.Time{}
	switch v := out.ExpiresIn.(type) {
	case float64:
		exp = a.now().Add(time.Duration(v) * time.Second)
	case string:
		if n, err := strconv.Atoi(v); err == nil {
			exp = a.now().Add(time.Duration(n) * time.Second)
		}
	}
	if exp.IsZero() && out.ExpiresOn != "" {
		if n, err := strconv.ParseInt(out.ExpiresOn, 10, 64); err == nil {
			exp = time.Unix(n, 0)
		}
	}
	return out.AccessToken, exp, nil
}

// DoJSON calls an Azure API with a token for scope.
func (a *Azure) DoJSON(ctx context.Context, scope, method, url string, in, out any) error {
	tok, err := a.Token(ctx, scope)
	if err != nil {
		return err
	}
	return doJSON(ctx, a.hc, method, url, map[string]string{"Authorization": "Bearer " + tok}, in, out)
}

// AKSCluster is what the deployer needs from a managed cluster.
type AKSCluster struct {
	Endpoint string `json:"endpoint"`
	CAData   string `json:"caData"`
}

// ARMAPI is the Azure Resource Manager base URL (overridable for tests and
// sovereign clouds).
var ARMAPI = "https://management.azure.com"

var (
	kcServerRe = regexp.MustCompile(`(?m)^\s*server:\s*"?([^"\s]+)"?\s*$`)
	kcCARe     = regexp.MustCompile(`(?m)^\s*certificate-authority-data:\s*"?([A-Za-z0-9+/=]+)"?\s*$`)
)

// ParseKubeconfigCluster extracts the first cluster's server and CA from a
// kubeconfig (enough for the user credential kubeconfig AKS returns).
func ParseKubeconfigCluster(kc string) (server, caData string, err error) {
	m1, m2 := kcServerRe.FindStringSubmatch(kc), kcCARe.FindStringSubmatch(kc)
	if m1 == nil || m2 == nil {
		return "", "", errors.New("kubeconfig has no server / certificate-authority-data")
	}
	return m1[1], m2[1], nil
}

// DescribeAKSCluster returns the API server and CA of an AKS cluster through
// listClusterUserCredential (works for Entra ID clusters with local accounts
// disabled; the token itself comes from Token(AzureScopeAKS)).
// privateFQDN asks for the private endpoint of a private cluster.
func (a *Azure) DescribeAKSCluster(ctx context.Context, subscription, resourceGroup, name string, privateFQDN bool) (*AKSCluster, error) {
	u := fmt.Sprintf("%s/subscriptions/%s/resourceGroups/%s/providers/Microsoft.ContainerService/managedClusters/%s/listClusterUserCredential?api-version=2024-05-01",
		ARMAPI, url.PathEscape(subscription), url.PathEscape(resourceGroup), url.PathEscape(name))
	if privateFQDN {
		u += "&server-fqdn=private"
	}
	var out struct {
		Kubeconfigs []struct {
			Value string `json:"value"`
		} `json:"kubeconfigs"`
	}
	if err := a.DoJSON(ctx, AzureScopeARM, "POST", u, nil, &out); err != nil {
		return nil, err
	}
	if len(out.Kubeconfigs) == 0 {
		return nil, errors.New("AKS returned no kubeconfig")
	}
	kc, err := base64.StdEncoding.DecodeString(out.Kubeconfigs[0].Value)
	if err != nil {
		return nil, err
	}
	server, ca, err := ParseKubeconfigCluster(string(kc))
	if err != nil {
		return nil, err
	}
	return &AKSCluster{Endpoint: server, CAData: ca}, nil
}
