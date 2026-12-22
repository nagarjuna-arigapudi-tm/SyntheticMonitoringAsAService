package cloud

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

// AWSCredentials are temporary or long-lived AWS credentials.
type AWSCredentials struct {
	AccessKeyID     string
	SecretAccessKey string
	SessionToken    string
	Expires         time.Time // zero = does not expire
}

// AWSConfig selects how credentials are obtained. With no explicit keys the
// standard chain is used: environment variables, IRSA web identity
// (AWS_WEB_IDENTITY_TOKEN_FILE + AWS_ROLE_ARN), EKS Pod Identity
// (AWS_CONTAINER_CREDENTIALS_FULL_URI), then EC2 instance metadata (IMDSv2).
// RoleARN, when set, is assumed on top of the base credentials.
type AWSConfig struct {
	Region          string
	AccessKeyID     string
	SecretAccessKey string
	SessionToken    string
	RoleARN         string
	ExternalID      string
	SessionName     string
	// Endpoints overrides service endpoints (key: signing name such as "eks",
	// "sts", "kms", "dynamodb", "secretsmanager"), e.g. for LocalStack or tests.
	Endpoints map[string]string
}

// AWS signs and sends requests to AWS services.
type AWS struct {
	cfg  AWSConfig
	hc   *http.Client
	now  func() time.Time
	mu   sync.Mutex
	cred *AWSCredentials
}

// NewAWS builds an AWS client. Region falls back to AWS_REGION / AWS_DEFAULT_REGION.
func NewAWS(cfg AWSConfig, hc *http.Client) *AWS {
	if cfg.Region == "" {
		cfg.Region = firstEnv("AWS_REGION", "AWS_DEFAULT_REGION")
	}
	if cfg.SessionName == "" {
		cfg.SessionName = "synmon"
	}
	return &AWS{cfg: cfg, hc: client(hc), now: time.Now}
}

// Region returns the configured region.
func (a *AWS) Region() string { return a.cfg.Region }

func firstEnv(keys ...string) string {
	for _, k := range keys {
		if v := os.Getenv(k); v != "" {
			return v
		}
	}
	return ""
}

// Endpoint returns the base URL for a service. Order: explicit override,
// AWS_ENDPOINT_URL_<SERVICE>, AWS_ENDPOINT_URL, regional default.
func (a *AWS) Endpoint(service string) string {
	if e := a.cfg.Endpoints[service]; e != "" {
		return strings.TrimRight(e, "/")
	}
	envName := map[string]string{"secretsmanager": "SECRETS_MANAGER"}[service]
	if envName == "" {
		envName = strings.ToUpper(service)
	}
	if e := firstEnv("AWS_ENDPOINT_URL_"+envName, "AWS_ENDPOINT_URL"); e != "" {
		return strings.TrimRight(e, "/")
	}
	return fmt.Sprintf("https://%s.%s.amazonaws.com", service, a.cfg.Region)
}

// Credentials returns valid credentials, refreshing them when needed.
func (a *AWS) Credentials(ctx context.Context) (AWSCredentials, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.cred != nil && (a.cred.Expires.IsZero() || a.cred.Expires.Sub(a.now()) > 5*time.Minute) {
		return *a.cred, nil
	}
	base, err := a.baseCredentials(ctx)
	if err != nil {
		return AWSCredentials{}, err
	}
	if a.cfg.RoleARN != "" && os.Getenv("AWS_ROLE_ARN") != a.cfg.RoleARN {
		base, err = a.assumeRole(ctx, base)
		if err != nil {
			return AWSCredentials{}, fmt.Errorf("assume role %s: %w", a.cfg.RoleARN, err)
		}
	}
	a.cred = &base
	return base, nil
}

func (a *AWS) baseCredentials(ctx context.Context) (AWSCredentials, error) {
	if a.cfg.AccessKeyID != "" {
		return AWSCredentials{AccessKeyID: a.cfg.AccessKeyID, SecretAccessKey: a.cfg.SecretAccessKey, SessionToken: a.cfg.SessionToken}, nil
	}
	if id := os.Getenv("AWS_ACCESS_KEY_ID"); id != "" {
		return AWSCredentials{AccessKeyID: id, SecretAccessKey: os.Getenv("AWS_SECRET_ACCESS_KEY"), SessionToken: os.Getenv("AWS_SESSION_TOKEN")}, nil
	}
	if f, role := os.Getenv("AWS_WEB_IDENTITY_TOKEN_FILE"), os.Getenv("AWS_ROLE_ARN"); f != "" && role != "" {
		tok, err := os.ReadFile(f)
		if err != nil {
			return AWSCredentials{}, err
		}
		return a.assumeRoleWithWebIdentity(ctx, role, strings.TrimSpace(string(tok)))
	}
	if u := os.Getenv("AWS_CONTAINER_CREDENTIALS_FULL_URI"); u != "" {
		return a.containerCredentials(ctx, u)
	}
	if os.Getenv("AWS_EC2_METADATA_DISABLED") != "true" {
		if c, err := a.imdsCredentials(ctx); err == nil {
			return c, nil
		}
	}
	return AWSCredentials{}, fmt.Errorf("no AWS credentials: set keys, use IRSA / EKS Pod Identity, or run on EC2 with an instance role")
}

type stsCreds struct {
	AccessKeyID     string    `xml:"AccessKeyId"`
	SecretAccessKey string    `xml:"SecretAccessKey"`
	SessionToken    string    `xml:"SessionToken"`
	Expiration      time.Time `xml:"Expiration"`
}

func (c stsCreds) creds() AWSCredentials {
	return AWSCredentials{c.AccessKeyID, c.SecretAccessKey, c.SessionToken, c.Expiration}
}

func (a *AWS) assumeRoleWithWebIdentity(ctx context.Context, role, tok string) (AWSCredentials, error) {
	form := url.Values{"Action": {"AssumeRoleWithWebIdentity"}, "Version": {"2011-06-15"}, "RoleArn": {role},
		"RoleSessionName": {a.cfg.SessionName}, "WebIdentityToken": {tok}, "DurationSeconds": {"3600"}}
	req, _ := http.NewRequestWithContext(ctx, "POST", a.Endpoint("sts")+"/", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	var out struct {
		C stsCreds `xml:"AssumeRoleWithWebIdentityResult>Credentials"`
	}
	if err := a.sendXML(req, &out); err != nil {
		return AWSCredentials{}, err
	}
	return out.C.creds(), nil
}

func (a *AWS) assumeRole(ctx context.Context, base AWSCredentials) (AWSCredentials, error) {
	form := url.Values{"Action": {"AssumeRole"}, "Version": {"2011-06-15"}, "RoleArn": {a.cfg.RoleARN},
		"RoleSessionName": {a.cfg.SessionName}, "DurationSeconds": {"3600"}}
	if a.cfg.ExternalID != "" {
		form.Set("ExternalId", a.cfg.ExternalID)
	}
	body := []byte(form.Encode())
	req, _ := http.NewRequestWithContext(ctx, "POST", a.Endpoint("sts")+"/", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	SignV4(req, body, base, a.cfg.Region, "sts", a.now())
	var out struct {
		C stsCreds `xml:"AssumeRoleResult>Credentials"`
	}
	if err := a.sendXML(req, &out); err != nil {
		return AWSCredentials{}, err
	}
	return out.C.creds(), nil
}

func (a *AWS) sendXML(req *http.Request, out any) error {
	resp, err := a.hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, err := readBody(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		var e struct {
			Code    string `xml:"Error>Code"`
			Message string `xml:"Error>Message"`
		}
		_ = xml.Unmarshal(b, &e)
		if e.Code == "" {
			e.Message = string(b)
		}
		return &Error{Status: resp.StatusCode, Code: e.Code, Message: e.Message}
	}
	return xml.Unmarshal(b, out)
}

type jsonCreds struct {
	AccessKeyID     string    `json:"AccessKeyId"`
	SecretAccessKey string    `json:"SecretAccessKey"`
	Token           string    `json:"Token"`
	Expiration      time.Time `json:"Expiration"`
}

// containerCredentials reads EKS Pod Identity / ECS task credentials.
func (a *AWS) containerCredentials(ctx context.Context, u string) (AWSCredentials, error) {
	h := map[string]string{}
	if f := os.Getenv("AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE"); f != "" {
		b, err := os.ReadFile(f)
		if err != nil {
			return AWSCredentials{}, err
		}
		h["Authorization"] = strings.TrimSpace(string(b))
	} else if t := os.Getenv("AWS_CONTAINER_AUTHORIZATION_TOKEN"); t != "" {
		h["Authorization"] = t
	}
	var c jsonCreds
	if err := doJSON(ctx, a.hc, "GET", u, h, nil, &c); err != nil {
		return AWSCredentials{}, err
	}
	return AWSCredentials{c.AccessKeyID, c.SecretAccessKey, c.Token, c.Expiration}, nil
}

// imdsCredentials uses IMDSv2 (session token required, hop limit 1 on EKS
// nodes keeps pods from reaching it unless the node allows it).
func (a *AWS) imdsCredentials(ctx context.Context) (AWSCredentials, error) {
	base := firstEnv("AWS_EC2_METADATA_SERVICE_ENDPOINT")
	if base == "" {
		base = "http://169.254.169.254"
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "PUT", base+"/latest/api/token", nil)
	req.Header.Set("X-aws-ec2-metadata-token-ttl-seconds", "21600")
	resp, err := a.hc.Do(req)
	if err != nil {
		return AWSCredentials{}, err
	}
	tok, _ := readBody(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		return AWSCredentials{}, fmt.Errorf("imds token: %d", resp.StatusCode)
	}
	h := map[string]string{"X-aws-ec2-metadata-token": string(tok)}
	req, _ = http.NewRequestWithContext(ctx, "GET", base+"/latest/meta-data/iam/security-credentials/", nil)
	req.Header.Set("X-aws-ec2-metadata-token", string(tok))
	resp, err = a.hc.Do(req)
	if err != nil {
		return AWSCredentials{}, err
	}
	role, _ := readBody(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		return AWSCredentials{}, fmt.Errorf("imds: no instance role")
	}
	var c jsonCreds
	if err := doJSON(ctx, a.hc, "GET", base+"/latest/meta-data/iam/security-credentials/"+strings.TrimSpace(strings.SplitN(string(role), "\n", 2)[0]), h, nil, &c); err != nil {
		return AWSCredentials{}, err
	}
	return AWSCredentials{c.AccessKeyID, c.SecretAccessKey, c.Token, c.Expiration}, nil
}

// ---- Signature Version 4 ----

func hmacSHA256(key []byte, s string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(s))
	return h.Sum(nil)
}

func sha256Hex(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// uriEncode is the strict RFC 3986 encoding AWS requires.
func uriEncode(s string, encodeSlash bool) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if ('A' <= c && c <= 'Z') || ('a' <= c && c <= 'z') || ('0' <= c && c <= '9') || c == '-' || c == '_' || c == '.' || c == '~' || (c == '/' && !encodeSlash) {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

func canonicalQuery(q url.Values) string {
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		vs := append([]string(nil), q[k]...)
		sort.Strings(vs)
		for _, v := range vs {
			parts = append(parts, uriEncode(k, true)+"="+uriEncode(v, true))
		}
	}
	return strings.Join(parts, "&")
}

func canonicalURI(u *url.URL, service string) string {
	p := u.EscapedPath()
	if p == "" {
		return "/"
	}
	if service == "s3" {
		return p
	}
	// Every service but S3 signs the already-escaped path encoded once more.
	segs := strings.Split(p, "/")
	for i, s := range segs {
		segs[i] = uriEncode(s, true)
	}
	return strings.Join(segs, "/")
}

func signingKey(secret, date, region, service string) []byte {
	k := hmacSHA256([]byte("AWS4"+secret), date)
	k = hmacSHA256(k, region)
	k = hmacSHA256(k, service)
	return hmacSHA256(k, "aws4_request")
}

// SignV4 adds SigV4 Authorization (and x-amz-date / security token) headers.
func SignV4(req *http.Request, body []byte, c AWSCredentials, region, service string, t time.Time) {
	t = t.UTC()
	amzDate := t.Format("20060102T150405Z")
	date := t.Format("20060102")
	req.Header.Set("X-Amz-Date", amzDate)
	if c.SessionToken != "" {
		req.Header.Set("X-Amz-Security-Token", c.SessionToken)
	}
	host := req.Host
	if host == "" {
		host = req.URL.Host
	}
	headers := map[string]string{"host": host}
	for k, vs := range req.Header {
		lk := strings.ToLower(k)
		if lk == "authorization" || lk == "user-agent" || lk == "content-length" {
			continue
		}
		headers[lk] = strings.Join(strings.Fields(strings.Join(vs, ",")), " ")
	}
	names := make([]string, 0, len(headers))
	for k := range headers {
		names = append(names, k)
	}
	sort.Strings(names)
	var ch strings.Builder
	for _, n := range names {
		ch.WriteString(n + ":" + headers[n] + "\n")
	}
	signed := strings.Join(names, ";")
	creq := strings.Join([]string{req.Method, canonicalURI(req.URL, service), canonicalQuery(req.URL.Query()), ch.String(), signed, sha256Hex(body)}, "\n")
	scope := date + "/" + region + "/" + service + "/aws4_request"
	sts := "AWS4-HMAC-SHA256\n" + amzDate + "\n" + scope + "\n" + sha256Hex([]byte(creq))
	sig := hex.EncodeToString(hmacSHA256(signingKey(c.SecretAccessKey, date, region, service), sts))
	req.Header.Set("Authorization", fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s", c.AccessKeyID, scope, signed, sig))
}

// PresignV4 returns a presigned URL (query-string auth). extraHeaders are
// signed but must be sent by whoever uses the URL (or, for EKS tokens, are
// re-added by the API server).
func PresignV4(method, rawURL string, extraHeaders map[string]string, c AWSCredentials, region, service string, t time.Time, expires time.Duration) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", err
	}
	t = t.UTC()
	amzDate := t.Format("20060102T150405Z")
	date := t.Format("20060102")
	scope := date + "/" + region + "/" + service + "/aws4_request"
	headers := map[string]string{"host": u.Host}
	for k, v := range extraHeaders {
		headers[strings.ToLower(k)] = v
	}
	names := make([]string, 0, len(headers))
	for k := range headers {
		names = append(names, k)
	}
	sort.Strings(names)
	signed := strings.Join(names, ";")
	q := u.Query()
	q.Set("X-Amz-Algorithm", "AWS4-HMAC-SHA256")
	q.Set("X-Amz-Credential", c.AccessKeyID+"/"+scope)
	q.Set("X-Amz-Date", amzDate)
	q.Set("X-Amz-Expires", fmt.Sprint(int(expires.Seconds())))
	q.Set("X-Amz-SignedHeaders", signed)
	if c.SessionToken != "" {
		q.Set("X-Amz-Security-Token", c.SessionToken)
	}
	var ch strings.Builder
	for _, n := range names {
		ch.WriteString(n + ":" + strings.TrimSpace(headers[n]) + "\n")
	}
	cq := canonicalQuery(q)
	creq := strings.Join([]string{method, canonicalURI(u, service), cq, ch.String(), signed, sha256Hex(nil)}, "\n")
	sts := "AWS4-HMAC-SHA256\n" + amzDate + "\n" + scope + "\n" + sha256Hex([]byte(creq))
	sig := hex.EncodeToString(hmacSHA256(signingKey(c.SecretAccessKey, date, region, service), sts))
	u.RawQuery = cq + "&X-Amz-Signature=" + sig
	return u.String(), nil
}

// Do signs and sends a request; it returns the body of a 2xx answer.
func (a *AWS) Do(ctx context.Context, method, rawURL, service string, headers map[string]string, body []byte) ([]byte, error) {
	c, err := a.Credentials(ctx)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	SignV4(req, body, c, a.cfg.Region, service, a.now())
	resp, err := a.hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, err := readBody(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		return nil, parseError(resp.StatusCode, b)
	}
	return b, nil
}

// CallJSON calls an AWS JSON-protocol API (KMS, Secrets Manager, DynamoDB).
// version is "1.0" (DynamoDB) or "1.1".
func (a *AWS) CallJSON(ctx context.Context, service, target, version string, in, out any) error {
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	b, err := a.Do(ctx, "POST", a.Endpoint(service)+"/", service, map[string]string{
		"X-Amz-Target": target, "Content-Type": "application/x-amz-json-" + version}, body)
	if err != nil {
		return err
	}
	if out != nil && len(b) > 0 {
		return json.Unmarshal(b, out)
	}
	return nil
}

// EKSToken returns a bearer token for an EKS cluster's API server: a
// presigned STS GetCallerIdentity URL bound to the cluster name (the same
// thing `aws eks get-token` prints). It is valid for 15 minutes.
func (a *AWS) EKSToken(ctx context.Context, cluster string) (string, time.Time, error) {
	c, err := a.Credentials(ctx)
	if err != nil {
		return "", time.Time{}, err
	}
	now := a.now()
	u, err := PresignV4("GET", a.Endpoint("sts")+"/?Action=GetCallerIdentity&Version=2011-06-15",
		map[string]string{"x-k8s-aws-id": cluster}, c, a.cfg.Region, "sts", now, 60*time.Second)
	if err != nil {
		return "", time.Time{}, err
	}
	return "k8s-aws-v1." + base64.RawURLEncoding.EncodeToString([]byte(u)), now.Add(14 * time.Minute), nil
}

// EKSCluster is the part of DescribeCluster the deployer needs.
type EKSCluster struct {
	Endpoint string `json:"endpoint"`
	CAData   string `json:"caData"` // base64 PEM
	Version  string `json:"version"`
	Status   string `json:"status"`
}

// DescribeEKSCluster looks up an EKS cluster's API endpoint and CA.
func (a *AWS) DescribeEKSCluster(ctx context.Context, name string) (*EKSCluster, error) {
	b, err := a.Do(ctx, "GET", a.Endpoint("eks")+"/clusters/"+url.PathEscape(name), "eks", nil, nil)
	if err != nil {
		return nil, err
	}
	var out struct {
		Cluster struct {
			Endpoint             string `json:"endpoint"`
			Version              string `json:"version"`
			Status               string `json:"status"`
			CertificateAuthority struct {
				Data string `json:"data"`
			} `json:"certificateAuthority"`
		} `json:"cluster"`
	}
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, err
	}
	return &EKSCluster{Endpoint: out.Cluster.Endpoint, CAData: out.Cluster.CertificateAuthority.Data, Version: out.Cluster.Version, Status: out.Cluster.Status}, nil
}

// RDSAuthToken returns an IAM database authentication token for Amazon RDS /
// Aurora PostgreSQL, used as the password (valid 15 minutes).
func (a *AWS) RDSAuthToken(ctx context.Context, host string, port int, user string) (string, time.Time, error) {
	c, err := a.Credentials(ctx)
	if err != nil {
		return "", time.Time{}, err
	}
	now := a.now()
	u, err := PresignV4("GET", fmt.Sprintf("https://%s:%d/?Action=connect&DBUser=%s", host, port, url.QueryEscape(user)),
		nil, c, a.cfg.Region, "rds-db", now, 15*time.Minute)
	if err != nil {
		return "", time.Time{}, err
	}
	return strings.TrimPrefix(u, "https://"), now.Add(14 * time.Minute), nil
}
