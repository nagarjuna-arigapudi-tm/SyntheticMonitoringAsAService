package deploy

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/synmon-aas/orchestrator/internal/cloud"
	"github.com/synmon-aas/orchestrator/internal/model"
	"github.com/synmon-aas/orchestrator/internal/version"
)

// Target is a Kubernetes cluster monitoring centers can be deployed to.
type Target struct {
	// ConfigVersion of the target document (current release and n-1 accepted).
	ConfigVersion int    `json:"configVersion,omitempty"`
	Name          string `json:"name"`
	Provider      string `json:"provider"` // aws | gcp | azure | kubernetes
	Cluster       string `json:"cluster,omitempty"`
	// Region is the AWS region or the GCP location (region or zone).
	Region        string `json:"region,omitempty"`
	Project       string `json:"project,omitempty"`       // GCP
	Subscription  string `json:"subscription,omitempty"`  // Azure
	ResourceGroup string `json:"resourceGroup,omitempty"` // Azure
	// PrivateEndpoint uses the private API endpoint of a private GKE / AKS
	// cluster (the orchestrator must have network reach, e.g. VPC peering).
	PrivateEndpoint bool `json:"privateEndpoint,omitempty"`
	// Endpoint and CAData skip cloud discovery (required for "kubernetes").
	Endpoint string `json:"endpoint,omitempty"`
	CAData   string `json:"caData,omitempty"` // base64 PEM
	// Registry prefix for the worker image in this cloud (ECR / Artifact
	// Registry / ACR), e.g. 123456789012.dkr.ecr.eu-west-1.amazonaws.com/synmon.
	Registry    string            `json:"registry,omitempty"`
	Credentials TargetCredentials `json:"credentials"`
	Defaults    PackageOptions    `json:"defaults,omitempty"` // per-target package defaults
	Description string            `json:"description,omitempty"`
	CreatedAt   time.Time         `json:"createdAt"`
	UpdatedAt   time.Time         `json:"updatedAt"`
}

// TargetCredentials say how the deployer authenticates. Prefer "workload":
// the orchestrator's own cloud identity (IRSA / EKS Pod Identity, GKE
// Workload Identity, Azure Workload Identity), so no credential is stored.
// "secrets" reads named synmon secrets (internal, Vault or a cloud secret
// manager reference); the values never appear in API answers.
type TargetCredentials struct {
	Source string `json:"source"` // workload | secrets

	// AWS: optional role to assume (cross-account deploys), with ExternalID.
	RoleARN               string `json:"roleArn,omitempty"`
	ExternalID            string `json:"externalId,omitempty"`
	AccessKeyIDSecret     string `json:"accessKeyIdSecret,omitempty"`
	SecretAccessKeySecret string `json:"secretAccessKeySecret,omitempty"`

	// GCP: service account key JSON.
	ServiceAccountKeySecret string `json:"serviceAccountKeySecret,omitempty"`

	// Azure: app registration / user-assigned identity.
	TenantID           string `json:"tenantId,omitempty"`
	ClientID           string `json:"clientId,omitempty"`
	ClientSecretSecret string `json:"clientSecretSecret,omitempty"`

	// kubernetes: a service-account token for the synmon-deployer account.
	TokenSecret string `json:"tokenSecret,omitempty"`
}

// Validate checks a target definition.
func (t *Target) Validate() error {
	var errs []string
	if _, err := version.CheckConfig("deploy target", t.ConfigVersion); err != nil {
		return err
	}
	t.ConfigVersion = version.Config // 1 -> 2: unchanged fields
	if !model.ValidName(t.Name) {
		errs = append(errs, "invalid target name")
	}
	if t.Credentials.Source == "" {
		t.Credentials.Source = "workload"
	}
	if t.Credentials.Source != "workload" && t.Credentials.Source != "secrets" {
		errs = append(errs, "credentials.source must be workload or secrets")
	}
	c := t.Credentials
	need := func(cond bool, msg string) {
		if !cond {
			errs = append(errs, msg)
		}
	}
	switch t.Provider {
	case AWS:
		need(t.Cluster != "" && t.Region != "", "aws targets need cluster and region")
		if c.Source == "secrets" {
			need(c.AccessKeyIDSecret != "" && c.SecretAccessKeySecret != "", "credentials.accessKeyIdSecret and secretAccessKeySecret are required with source=secrets")
		}
	case GCP:
		need(t.Cluster != "" && t.Region != "" && t.Project != "", "gcp targets need cluster, region (location) and project")
		if c.Source == "secrets" {
			need(c.ServiceAccountKeySecret != "", "credentials.serviceAccountKeySecret is required with source=secrets")
		}
	case Azure:
		need(t.Cluster != "" && t.ResourceGroup != "" && t.Subscription != "", "azure targets need cluster, resourceGroup and subscription")
		if c.Source == "secrets" {
			need(c.TenantID != "" && c.ClientID != "" && c.ClientSecretSecret != "", "credentials.tenantId, clientId and clientSecretSecret are required with source=secrets")
		}
	case Kubernetes:
		need(t.Endpoint != "", "kubernetes targets need endpoint")
		need(c.TokenSecret != "", "kubernetes targets need credentials.tokenSecret")
		t.Credentials.Source = "secrets"
	default:
		errs = append(errs, "provider must be aws, gcp, azure or kubernetes")
	}
	if t.Endpoint != "" {
		if u, err := url.Parse(t.Endpoint); err != nil || u.Scheme != "https" {
			errs = append(errs, "endpoint must be an https URL")
		}
	}
	if t.CAData != "" {
		if _, err := base64.StdEncoding.DecodeString(t.CAData); err != nil {
			errs = append(errs, "caData must be base64-encoded PEM")
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("%s", strings.Join(errs, "; "))
	}
	return nil
}

// secretNames lists the synmon secrets a target references.
func (t *Target) secretNames() []string {
	if t.Credentials.Source != "secrets" {
		return nil
	}
	var out []string
	for _, s := range []string{t.Credentials.AccessKeyIDSecret, t.Credentials.SecretAccessKeySecret, t.Credentials.ServiceAccountKeySecret,
		t.Credentials.ClientSecretSecret, t.Credentials.TokenSecret} {
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

// Ref returns the cluster reference used in package instructions.
func (t *Target) Ref() ClusterRef {
	return ClusterRef{Provider: t.Provider, Cluster: t.Cluster, Region: t.Region, Project: t.Project, ResourceGroup: t.ResourceGroup, Subscription: t.Subscription}
}

// Connection is a resolved cluster.
type Connection struct {
	Kube     *Kube
	Endpoint string
	Identity string // who the deployer acts as (best effort)
}

// connect resolves endpoint, CA and token source for a target.
func (s *Service) connect(ctx context.Context, t *Target) (*Connection, error) {
	vals := map[string]string{}
	if names := t.secretNames(); len(names) > 0 {
		if s.Secrets == nil {
			return nil, fmt.Errorf("target %s uses secrets but no secrets resolver is configured", t.Name)
		}
		v, err := s.Secrets.Resolve(ctx, names)
		if err != nil {
			return nil, fmt.Errorf("target credentials: %w", err)
		}
		vals = v
	}
	c := t.Credentials
	endpoint, caData := t.Endpoint, t.CAData
	var token TokenFunc
	identity := "workload identity"
	switch t.Provider {
	case AWS:
		cfg := cloud.AWSConfig{Region: t.Region, RoleARN: c.RoleARN, ExternalID: c.ExternalID, SessionName: "synmon-deployer", Endpoints: s.AWSEndpoints}
		if c.Source == "secrets" {
			cfg.AccessKeyID, cfg.SecretAccessKey = vals[c.AccessKeyIDSecret], vals[c.SecretAccessKeySecret]
			identity = "access key"
		}
		if c.RoleARN != "" {
			identity = c.RoleARN
		}
		aws := cloud.NewAWS(cfg, s.HTTP)
		if endpoint == "" {
			cl, err := aws.DescribeEKSCluster(ctx, t.Cluster)
			if err != nil {
				return nil, fmt.Errorf("eks DescribeCluster %s: %w", t.Cluster, err)
			}
			endpoint, caData = cl.Endpoint, cl.CAData
		}
		token = func(ctx context.Context) (string, error) {
			tok, _, err := aws.EKSToken(ctx, t.Cluster)
			return tok, err
		}
	case GCP:
		var key []byte
		if c.Source == "secrets" {
			key = []byte(vals[c.ServiceAccountKeySecret])
		}
		g, err := cloud.NewGCP(key, s.HTTP)
		if err != nil {
			return nil, err
		}
		if c.Source == "secrets" {
			identity = "service account key"
		}
		if endpoint == "" {
			cl, err := g.DescribeGKECluster(ctx, t.Project, t.Region, t.Cluster, t.PrivateEndpoint)
			if err != nil {
				return nil, fmt.Errorf("gke clusters.get %s: %w", t.Cluster, err)
			}
			endpoint, caData = cl.Endpoint, cl.CAData
		}
		token = g.Token
	case Azure:
		cfg := cloud.AzureConfig{TenantID: c.TenantID, ClientID: c.ClientID}
		if c.Source == "secrets" {
			cfg.ClientSecret = vals[c.ClientSecretSecret]
			identity = "app " + c.ClientID
		}
		az := cloud.NewAzure(cfg, s.HTTP)
		if endpoint == "" {
			cl, err := az.DescribeAKSCluster(ctx, t.Subscription, t.ResourceGroup, t.Cluster, t.PrivateEndpoint)
			if err != nil {
				return nil, fmt.Errorf("aks listClusterUserCredential %s: %w", t.Cluster, err)
			}
			endpoint, caData = cl.Endpoint, cl.CAData
		}
		token = func(ctx context.Context) (string, error) { return az.Token(ctx, cloud.AzureScopeAKS) }
	case Kubernetes:
		tok := vals[c.TokenSecret]
		token = func(context.Context) (string, error) { return tok, nil }
		identity = "service-account token"
	default:
		return nil, fmt.Errorf("unknown provider %q", t.Provider)
	}
	if err := s.allowed(endpoint); err != nil {
		return nil, err
	}
	var ca []byte
	if caData != "" {
		b, err := base64.StdEncoding.DecodeString(caData)
		if err != nil {
			return nil, fmt.Errorf("cluster CA: %w", err)
		}
		ca = b
	}
	k, err := NewKube(endpoint, ca, token)
	if err != nil {
		return nil, err
	}
	return &Connection{Kube: k, Endpoint: endpoint, Identity: identity}, nil
}

// allowed enforces SYNMON_DEPLOY_ALLOWED_TARGETS (host suffixes), so the
// deployer cannot be pointed at arbitrary hosts.
func (s *Service) allowed(endpoint string) error {
	if len(s.AllowedHosts) == 0 {
		return nil
	}
	u, err := url.Parse(endpoint)
	if err != nil {
		return err
	}
	h := strings.ToLower(u.Hostname())
	for _, suf := range s.AllowedHosts {
		suf = strings.ToLower(strings.TrimSpace(suf))
		if suf != "" && (h == strings.TrimPrefix(suf, ".") || strings.HasSuffix(h, "."+strings.TrimPrefix(suf, "."))) {
			return nil
		}
	}
	return fmt.Errorf("API server %s is not in SYNMON_DEPLOY_ALLOWED_TARGETS", h)
}
