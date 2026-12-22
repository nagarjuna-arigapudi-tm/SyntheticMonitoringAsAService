package cloud

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
)

// Ambient lazily creates clients that use the process's own cloud identity
// (workload identity, instance roles or the standard environment variables).
type Ambient struct {
	HC *http.Client

	mu    sync.Mutex
	aws   map[string]*AWS
	gcp   *GCP
	azure *Azure
}

// AWS returns an ambient AWS client for region ("" = AWS_REGION).
func (a *Ambient) AWS(region string) *AWS {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.aws == nil {
		a.aws = map[string]*AWS{}
	}
	if c, ok := a.aws[region]; ok {
		return c
	}
	c := NewAWS(AWSConfig{Region: region}, a.HC)
	a.aws[region] = c
	return c
}

// GCP returns the ambient GCP token source.
func (a *Ambient) GCP() (*GCP, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.gcp == nil {
		g, err := NewGCP(nil, a.HC)
		if err != nil {
			return nil, err
		}
		a.gcp = g
	}
	return a.gcp, nil
}

// Azure returns the ambient Azure token source.
func (a *Ambient) Azure() *Azure {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.azure == nil {
		a.azure = NewAzure(AzureConfig{}, a.HC)
	}
	return a.azure
}

// GCPKMSAPI and SecretManagerAPI are overridable for tests.
var (
	GCPKMSAPI        = "https://cloudkms.googleapis.com"
	GCPSecretManager = "https://secretmanager.googleapis.com"
)

func awsRegionFromARN(s string) string {
	p := strings.Split(s, ":")
	if len(p) > 3 && p[0] == "arn" {
		return p[3]
	}
	return ""
}

// IsKMSRef reports whether s names a cloud key (aws-kms:, gcp-kms:, azure-kv:).
func IsKMSRef(s string) bool {
	return strings.HasPrefix(s, "aws-kms:") || strings.HasPrefix(s, "gcp-kms:") || strings.HasPrefix(s, "azure-kv:")
}

// Wrap encrypts a small secret (a data key) with a cloud KMS key:
//
//	aws-kms:<key id, alias or ARN>
//	gcp-kms:projects/<p>/locations/<l>/keyRings/<r>/cryptoKeys/<k>
//	azure-kv:https://<vault>.vault.azure.net/keys/<name>[/<version>]
func (a *Ambient) Wrap(ctx context.Context, ref string, plain []byte) ([]byte, error) {
	kind, key, _ := strings.Cut(ref, ":")
	switch kind {
	case "aws-kms":
		var out struct {
			CiphertextBlob []byte `json:"CiphertextBlob"`
		}
		err := a.AWS(awsRegionFromARN(key)).CallJSON(ctx, "kms", "TrentService.Encrypt", "1.1",
			map[string]any{"KeyId": key, "Plaintext": plain}, &out)
		return out.CiphertextBlob, err
	case "gcp-kms":
		g, err := a.GCP()
		if err != nil {
			return nil, err
		}
		var out struct {
			Ciphertext []byte `json:"ciphertext"`
		}
		err = g.DoJSON(ctx, "POST", GCPKMSAPI+"/v1/"+key+":encrypt", map[string]any{"plaintext": plain}, &out)
		return out.Ciphertext, err
	case "azure-kv":
		var out struct {
			Kid   string `json:"kid"`
			Value string `json:"value"`
		}
		err := a.Azure().DoJSON(ctx, AzureScopeKeyVault, "POST", strings.TrimRight(key, "/")+"/wrapkey?api-version=7.4",
			map[string]string{"alg": "RSA-OAEP-256", "value": base64.RawURLEncoding.EncodeToString(plain)}, &out)
		if err != nil {
			return nil, err
		}
		return []byte(out.Kid + "\n" + out.Value), nil // unwrap needs the exact key version
	}
	return nil, fmt.Errorf("unknown KMS reference %q", ref)
}

// Unwrap reverses Wrap.
func (a *Ambient) Unwrap(ctx context.Context, ref string, wrapped []byte) ([]byte, error) {
	kind, key, _ := strings.Cut(ref, ":")
	switch kind {
	case "aws-kms":
		var out struct {
			Plaintext []byte `json:"Plaintext"`
		}
		err := a.AWS(awsRegionFromARN(key)).CallJSON(ctx, "kms", "TrentService.Decrypt", "1.1",
			map[string]any{"KeyId": key, "CiphertextBlob": wrapped}, &out)
		return out.Plaintext, err
	case "gcp-kms":
		g, err := a.GCP()
		if err != nil {
			return nil, err
		}
		var out struct {
			Plaintext []byte `json:"plaintext"`
		}
		err = g.DoJSON(ctx, "POST", GCPKMSAPI+"/v1/"+key+":decrypt", map[string]any{"ciphertext": wrapped}, &out)
		return out.Plaintext, err
	case "azure-kv":
		kid, val, ok := strings.Cut(string(wrapped), "\n")
		if !ok {
			return nil, fmt.Errorf("azure-kv wrapped key must be '<kid>\\n<value>'")
		}
		var out struct {
			Value string `json:"value"`
		}
		if err := a.Azure().DoJSON(ctx, AzureScopeKeyVault, "POST", kid+"/unwrapkey?api-version=7.4",
			map[string]string{"alg": "RSA-OAEP-256", "value": val}, &out); err != nil {
			return nil, err
		}
		return base64.RawURLEncoding.DecodeString(strings.TrimRight(out.Value, "="))
	}
	return nil, fmt.Errorf("unknown KMS reference %q", ref)
}

// IsSecretRef reports whether s names a cloud secret manager entry.
func IsSecretRef(s string) bool {
	return strings.HasPrefix(s, "aws-sm:") || strings.HasPrefix(s, "gcp-sm:") || strings.HasPrefix(s, "azure-kv:")
}

// FetchSecret reads a cloud secret manager entry. An optional #field picks one
// field of a JSON secret.
//
//	aws-sm:<secret id or ARN>[#field]
//	gcp-sm:projects/<p>/secrets/<name>[/versions/<v>][#field]
//	azure-kv:https://<vault>.vault.azure.net/secrets/<name>[/<version>][#field]
func (a *Ambient) FetchSecret(ctx context.Context, ref string) (string, error) {
	ref, field, _ := strings.Cut(ref, "#")
	kind, name, _ := strings.Cut(ref, ":")
	var v string
	switch kind {
	case "aws-sm":
		var out struct {
			SecretString string `json:"SecretString"`
			SecretBinary []byte `json:"SecretBinary"`
		}
		if err := a.AWS(awsRegionFromARN(name)).CallJSON(ctx, "secretsmanager", "secretsmanager.GetSecretValue", "1.1",
			map[string]string{"SecretId": name}, &out); err != nil {
			return "", err
		}
		v = out.SecretString
		if v == "" {
			v = string(out.SecretBinary)
		}
	case "gcp-sm":
		g, err := a.GCP()
		if err != nil {
			return "", err
		}
		if !strings.Contains(name, "/versions/") {
			name += "/versions/latest"
		}
		var out struct {
			Payload struct {
				Data []byte `json:"data"`
			} `json:"payload"`
		}
		if err := g.DoJSON(ctx, "GET", GCPSecretManager+"/v1/"+name+":access", nil, &out); err != nil {
			return "", err
		}
		v = string(out.Payload.Data)
	case "azure-kv":
		u, err := url.Parse(name)
		if err != nil || !strings.Contains(u.Path, "/secrets/") {
			return "", fmt.Errorf("azure-kv secret ref must be https://<vault>.vault.azure.net/secrets/<name>")
		}
		var out struct {
			Value string `json:"value"`
		}
		if err := a.Azure().DoJSON(ctx, AzureScopeKeyVault, "GET", name+"?api-version=7.4", nil, &out); err != nil {
			return "", err
		}
		v = out.Value
	default:
		return "", fmt.Errorf("unknown cloud secret reference %q", ref)
	}
	if field == "" {
		return v, nil
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(v), &m); err != nil {
		return "", fmt.Errorf("secret %s is not JSON; cannot select #%s", ref, field)
	}
	f, ok := m[field]
	if !ok {
		return "", fmt.Errorf("secret %s has no field %q", ref, field)
	}
	if s, ok := f.(string); ok {
		return s, nil
	}
	b, _ := json.Marshal(f)
	return string(b), nil
}
