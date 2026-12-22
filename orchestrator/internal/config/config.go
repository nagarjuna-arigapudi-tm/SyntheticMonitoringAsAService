// Package config loads orchestrator settings from environment variables.
// Every timing value from the requirements is configurable here.
package config

import (
	"fmt"

	"github.com/synmon-aas/orchestrator/internal/version"
	"os"
	"strconv"
	"strings"
	"time"
)

// Config holds every orchestrator setting.
type Config struct {
	Site       string // "primary" or "dr" (COB site)
	InstanceID string // unique per process; defaults to hostname-pid
	ListenAddr string // HTTP(S) listen address for this service

	DatabaseURL  string // postgres DSN; empty => in-memory store
	SnapshotPath string // memstore snapshot file (dev only)

	// Persistence on public cloud.
	StoreBackend      string // postgres | memory | dynamodb | firestore | cosmos ("" = postgres if DatabaseURL else memory)
	DBAuth            string // password | aws-iam | gcp-iam | azure-ad (managed PostgreSQL token auth)
	DynamoTable       string
	DynamoRegion      string
	FirestoreProject  string
	FirestoreDatabase string
	FirestorePrefix   string
	CosmosEndpoint    string
	CosmosDatabase    string
	CosmosContainer   string
	CosmosKey         string // account key; leave empty to use Entra ID (workload identity)

	// Leadership / failover.
	LeaseTTL          time.Duration // lease validity; a dead leader is replaced after this
	LeaseRenew        time.Duration // renew interval (< LeaseTTL/2)
	DRTakeoverDelay   time.Duration // extra wait before a DR instance takes an expired lease
	PreferPrimarySite bool          // DR instances step down when a primary instance is healthy

	// Scheduler.
	HandoffLead    time.Duration // hand jobs to the liaison manager this long before run time (default 60s)
	SchedulerTick  time.Duration
	MissedRunGrace time.Duration // runs older than this when the scheduler recovers are skipped

	// Liaison manager.
	WorkerPollInterval time.Duration // how often workers ask for work (default 20s); sent to workers
	HeartbeatInterval  time.Duration // worker <-> liaison heartbeat while a job runs (default 4s)
	HeartbeatMisses    int           // missed heartbeats before the worker is presumed dead (default 3)
	WorkerDeadAfter    time.Duration // worker with no poll/heartbeat for this long is dead
	MaxJobsPerPoll     int
	StaleRunAfter      time.Duration // pending runs not picked up this long after their time are abandoned

	// Reporter.
	ReportBatch    int
	ReportInterval time.Duration
	RunRetention   time.Duration

	// Security.
	TLSCertFile       string
	TLSKeyFile        string
	ClientCAFile      string // CA that signs monitoring-center client certificates (mTLS)
	RequireClientCert bool
	MasterKey         string // base64 32-byte key for encrypting secrets and center keys at rest
	AdminToken        string // bearer token for the management API / UI (replace with OIDC in prod)
	InternalToken     string // service-to-service token (liaison/reporter -> secrets)
	SecretsURL        string // secrets service base URL ("" => in-process)
	// MasterKeyKMS + MasterKeyWrapped: the master key is stored only wrapped by
	// a cloud KMS key (aws-kms:, gcp-kms:, azure-kv:) and unwrapped at start-up.
	MasterKeyKMS     string
	MasterKeyWrapped string
	CloudSecrets     bool // resolve aws-sm:, gcp-sm:, azure-kv: secret references

	// OIDC for the management API (in addition to / instead of AdminToken).
	OIDCIssuer     string
	OIDCAudience   string
	OIDCAdminGroup string // App owner group in the groups / roles claim (default synthetic_monitoring_app_owner)
	OIDCGroupClaim string
	OIDCClientID   string // browser sign-in client (default: the audience)
	// Tenancy defaults until the App owner saves settings in the UI.
	TenantOrgClaim, TenantClientAdminGroup, TenantBUEditGroup, TenantBUViewGroup string
	OIDCScopes                                                                   string // scopes the UI asks for

	// Built-in CA that issues monitoring-center client certificates during
	// onboarding (PEM files). The liaison trusts its certificate via SYNMON_CLIENT_CA.
	CenterCACert  string
	CenterCAKey   string
	CenterCertTTL time.Duration

	// Cloud deployer.
	DeployEnabled        bool
	DeployAllowedTargets string // comma-separated API server host suffixes the deployer may contact ("" = any)

	// Vault.
	VaultAddr      string
	VaultToken     string
	VaultRole      string // kubernetes auth role (used when VaultToken is empty)
	VaultK8sMount  string
	VaultNamespace string
	VaultCACert    string

	// Cost.
	PricingFile      string
	SelfResource     string // JSON ResourceSpec this process registers for cost tracking
	SelfResourceKind string
	ComponentName    string

	CORSOrigin string

	// ConfigVersion is SYNMON_CONFIG_VERSION: the format of this environment.
	// Release n accepts n and n-1 (missing = 1, from before versioning).
	ConfigVersion int
}

func env(k, def string) string {
	if v, ok := os.LookupEnv(k); ok && v != "" {
		return v
	}
	return def
}

func dur(k string, def time.Duration) time.Duration {
	v := os.Getenv(k)
	if v == "" {
		return def
	}
	if d, err := time.ParseDuration(v); err == nil {
		return d
	}
	if n, err := strconv.Atoi(v); err == nil { // plain seconds
		return time.Duration(n) * time.Second
	}
	return def
}

func integer(k string, def int) int {
	if n, err := strconv.Atoi(os.Getenv(k)); err == nil {
		return n
	}
	return def
}

func boolean(k string, def bool) bool {
	v := strings.ToLower(os.Getenv(k))
	switch v {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	}
	return def
}

// Load reads the config from the environment. Prefix: SYNMON_.
func Load() (*Config, error) {
	host, _ := os.Hostname()
	c := &Config{
		Site:                   env("SYNMON_SITE", "primary"),
		InstanceID:             env("SYNMON_INSTANCE_ID", fmt.Sprintf("%s-%d", host, os.Getpid())),
		ListenAddr:             env("SYNMON_LISTEN", ":8080"),
		DatabaseURL:            env("SYNMON_DATABASE_URL", ""),
		SnapshotPath:           env("SYNMON_SNAPSHOT_PATH", ""),
		StoreBackend:           env("SYNMON_STORE", ""),
		DBAuth:                 env("SYNMON_DB_AUTH", "password"),
		DynamoTable:            env("SYNMON_DYNAMODB_TABLE", "synmon"),
		DynamoRegion:           env("SYNMON_DYNAMODB_REGION", ""),
		FirestoreProject:       env("SYNMON_FIRESTORE_PROJECT", env("GOOGLE_CLOUD_PROJECT", "")),
		FirestoreDatabase:      env("SYNMON_FIRESTORE_DATABASE", "(default)"),
		FirestorePrefix:        env("SYNMON_FIRESTORE_PREFIX", "synmon_"),
		CosmosEndpoint:         env("SYNMON_COSMOS_ENDPOINT", ""),
		CosmosDatabase:         env("SYNMON_COSMOS_DATABASE", "synmon"),
		CosmosContainer:        env("SYNMON_COSMOS_CONTAINER", "synmon"),
		CosmosKey:              env("SYNMON_COSMOS_KEY", ""),
		LeaseTTL:               dur("SYNMON_LEASE_TTL", 15*time.Second),
		LeaseRenew:             dur("SYNMON_LEASE_RENEW", 5*time.Second),
		DRTakeoverDelay:        dur("SYNMON_DR_TAKEOVER_DELAY", 10*time.Second),
		PreferPrimarySite:      boolean("SYNMON_PREFER_PRIMARY", true),
		HandoffLead:            dur("SYNMON_HANDOFF_LEAD", 60*time.Second),
		SchedulerTick:          dur("SYNMON_SCHEDULER_TICK", time.Second),
		MissedRunGrace:         dur("SYNMON_MISSED_RUN_GRACE", 5*time.Minute),
		WorkerPollInterval:     dur("SYNMON_WORKER_POLL_INTERVAL", 20*time.Second),
		HeartbeatInterval:      dur("SYNMON_HEARTBEAT_INTERVAL", 4*time.Second),
		HeartbeatMisses:        integer("SYNMON_HEARTBEAT_MISSES", 3),
		MaxJobsPerPoll:         integer("SYNMON_MAX_JOBS_PER_POLL", 10),
		ReportBatch:            integer("SYNMON_REPORT_BATCH", 200),
		ReportInterval:         dur("SYNMON_REPORT_INTERVAL", 2*time.Second),
		RunRetention:           dur("SYNMON_RUN_RETENTION", 7*24*time.Hour),
		TLSCertFile:            env("SYNMON_TLS_CERT", ""),
		TLSKeyFile:             env("SYNMON_TLS_KEY", ""),
		ClientCAFile:           env("SYNMON_CLIENT_CA", ""),
		RequireClientCert:      boolean("SYNMON_REQUIRE_CLIENT_CERT", false),
		MasterKey:              env("SYNMON_MASTER_KEY", ""),
		AdminToken:             env("SYNMON_ADMIN_TOKEN", ""),
		InternalToken:          env("SYNMON_INTERNAL_TOKEN", ""),
		SecretsURL:             env("SYNMON_SECRETS_URL", ""),
		MasterKeyKMS:           env("SYNMON_MASTER_KEY_KMS", ""),
		MasterKeyWrapped:       env("SYNMON_MASTER_KEY_WRAPPED", ""),
		CloudSecrets:           boolean("SYNMON_CLOUD_SECRETS", true),
		OIDCIssuer:             env("SYNMON_OIDC_ISSUER", ""),
		OIDCAudience:           env("SYNMON_OIDC_AUDIENCE", ""),
		OIDCAdminGroup:         env("SYNMON_OIDC_ADMIN_GROUP", ""),
		OIDCGroupClaim:         env("SYNMON_OIDC_GROUP_CLAIM", "groups"),
		OIDCClientID:           env("SYNMON_OIDC_CLIENT_ID", ""),
		TenantOrgClaim:         env("SYNMON_TENANT_ORG_CLAIM", ""),
		TenantClientAdminGroup: env("SYNMON_TENANT_CLIENT_ADMIN_GROUP", ""),
		TenantBUEditGroup:      env("SYNMON_TENANT_BU_EDIT_GROUP", ""),
		TenantBUViewGroup:      env("SYNMON_TENANT_BU_VIEW_GROUP", ""),
		OIDCScopes:             env("SYNMON_OIDC_SCOPES", "openid profile email"),
		CenterCACert:           env("SYNMON_CENTER_CA_CERT", ""),
		CenterCAKey:            env("SYNMON_CENTER_CA_KEY", ""),
		CenterCertTTL:          dur("SYNMON_CENTER_CERT_TTL", 90*24*time.Hour),
		DeployEnabled:          boolean("SYNMON_DEPLOY_ENABLED", true),
		DeployAllowedTargets:   env("SYNMON_DEPLOY_ALLOWED_TARGETS", ""),
		VaultAddr:              env("VAULT_ADDR", ""),
		VaultToken:             env("VAULT_TOKEN", ""),
		VaultRole:              env("VAULT_K8S_ROLE", ""),
		VaultK8sMount:          env("VAULT_K8S_MOUNT", "kubernetes"),
		VaultNamespace:         env("VAULT_NAMESPACE", ""),
		VaultCACert:            env("VAULT_CACERT", ""),
		PricingFile:            env("SYNMON_PRICING_FILE", ""),
		SelfResource:           env("SYNMON_SELF_RESOURCE", ""),
		SelfResourceKind:       env("SYNMON_SELF_RESOURCE_KIND", "ose"),
		ComponentName:          env("SYNMON_COMPONENT", ""),
		CORSOrigin:             env("SYNMON_CORS_ORIGIN", ""),
	}
	cv, err := version.CheckConfig("SYNMON_CONFIG_VERSION", integer("SYNMON_CONFIG_VERSION", 0))
	if err != nil {
		return nil, err
	}
	c.ConfigVersion = cv
	c.WorkerDeadAfter = dur("SYNMON_WORKER_DEAD_AFTER", time.Duration(c.HeartbeatMisses)*c.HeartbeatInterval+c.WorkerPollInterval)
	c.StaleRunAfter = dur("SYNMON_STALE_RUN_AFTER", 2*c.WorkerPollInterval+30*time.Second)
	if c.Site != "primary" && c.Site != "dr" {
		return nil, fmt.Errorf("SYNMON_SITE must be primary or dr")
	}
	if c.LeaseRenew*2 > c.LeaseTTL {
		return nil, fmt.Errorf("SYNMON_LEASE_RENEW must be at most half of SYNMON_LEASE_TTL")
	}
	switch c.StoreBackend {
	case "", "postgres", "memory", "dynamodb", "firestore", "cosmos":
	default:
		return nil, fmt.Errorf("SYNMON_STORE must be postgres, memory, dynamodb, firestore or cosmos")
	}
	if (c.MasterKeyKMS == "") != (c.MasterKeyWrapped == "") {
		return nil, fmt.Errorf("set both SYNMON_MASTER_KEY_KMS and SYNMON_MASTER_KEY_WRAPPED (see: synmon keygen --kms)")
	}
	if c.MasterKeyKMS != "" && c.MasterKey != "" {
		return nil, fmt.Errorf("set either SYNMON_MASTER_KEY or SYNMON_MASTER_KEY_KMS, not both")
	}
	if c.OIDCIssuer != "" && c.OIDCAudience == "" {
		return nil, fmt.Errorf("SYNMON_OIDC_AUDIENCE is required with SYNMON_OIDC_ISSUER")
	}
	if c.OIDCClientID == "" {
		c.OIDCClientID = c.OIDCAudience
	}
	if c.OIDCIssuer != "" && c.OIDCAdminGroup == "" {
		// Since 0.3 every signed-in user is a tenant user unless in this group;
		// before, an empty value made every signed-in user an administrator.
		c.OIDCAdminGroup = "synthetic_monitoring_app_owner"
	}
	if c.HeartbeatInterval <= 0 || c.WorkerPollInterval <= 0 || c.HandoffLead <= 0 {
		return nil, fmt.Errorf("intervals must be positive")
	}
	return c, nil
}

// LeaseTimeout is how long a run lease lasts without a heartbeat.
func (c *Config) LeaseTimeout() time.Duration {
	return time.Duration(c.HeartbeatMisses) * c.HeartbeatInterval
}
