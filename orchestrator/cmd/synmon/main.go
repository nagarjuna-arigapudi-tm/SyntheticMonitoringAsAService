// Command synmon runs one orchestrator microservice per process:
//
//	synmon api        management API (jobs, centers, runs, observability)
//	synmon scheduler  scheduler (leader-elected)
//	synmon liaison    liaison manager, worker-facing API (leader-elected)
//	synmon reporter   metrics labelling and push (leader-elected)
//	synmon secrets    secrets handler (internal store + Vault)
//	synmon cost       cost tracking API and metrics
//	synmon all        every service in one process (development only)
//	synmon keygen     print a new random master key
//	synmon keygen --kms <aws-kms:|gcp-kms:|azure-kv: key>
//	                  print a new master key wrapped by a cloud KMS key
//	synmon rewrap --to <key>
//	                  re-wrap SYNMON_MASTER_KEY_WRAPPED (from SYNMON_MASTER_KEY_KMS) with another KMS key
//	synmon ca-init <dir>
//	                  create the CA that signs monitoring-center client certificates
package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/synmon-aas/orchestrator/internal/api"
	"github.com/synmon-aas/orchestrator/internal/auth"
	"github.com/synmon-aas/orchestrator/internal/cloud"
	"github.com/synmon-aas/orchestrator/internal/config"
	"github.com/synmon-aas/orchestrator/internal/cost"
	"github.com/synmon-aas/orchestrator/internal/deploy"
	"github.com/synmon-aas/orchestrator/internal/leader"
	"github.com/synmon-aas/orchestrator/internal/liaison"
	"github.com/synmon-aas/orchestrator/internal/obs"
	"github.com/synmon-aas/orchestrator/internal/reporter"
	"github.com/synmon-aas/orchestrator/internal/scheduler"
	"github.com/synmon-aas/orchestrator/internal/secrets"
	"github.com/synmon-aas/orchestrator/internal/store"
	"github.com/synmon-aas/orchestrator/internal/store/kvstore"
	"github.com/synmon-aas/orchestrator/internal/store/memstore"
	"github.com/synmon-aas/orchestrator/internal/store/pgstore"
	"github.com/synmon-aas/orchestrator/internal/tenancy"
	"github.com/synmon-aas/orchestrator/internal/upgrade"
	"github.com/synmon-aas/orchestrator/internal/version"
)

func usage() {
	fmt.Fprintln(os.Stderr, "usage: synmon api|scheduler|liaison|reporter|secrets|cost|all|keygen [--kms <key>]|rewrap --to <key>|ca-init <dir>|version")
	os.Exit(2)
}

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	cmd := os.Args[1]
	switch cmd {
	case "keygen":
		if len(os.Args) == 4 && os.Args[2] == "--kms" {
			if err := keygenKMS(os.Args[3]); err != nil {
				fmt.Fprintln(os.Stderr, "keygen:", err)
				os.Exit(1)
			}
			return
		}
		fmt.Println(auth.NewSharedKey())
		return
	case "rewrap":
		if len(os.Args) != 4 || os.Args[2] != "--to" {
			usage()
		}
		if err := rewrap(os.Args[3]); err != nil {
			fmt.Fprintln(os.Stderr, "rewrap:", err)
			os.Exit(1)
		}
		return
	case "ca-init":
		if len(os.Args) != 3 {
			usage()
		}
		if err := caInit(os.Args[2]); err != nil {
			fmt.Fprintln(os.Stderr, "ca-init:", err)
			os.Exit(1)
		}
		return
	case "version":
		b, _ := json.MarshalIndent(version.Current(), "", "  ")
		fmt.Println(string(b))
		return
	case "api", "scheduler", "liaison", "reporter", "secrets", "cost", "all":
	default:
		usage()
	}
	obs.SetupLogging("synmon-" + cmd)
	if err := run(cmd); err != nil {
		slog.Error("fatal", "err", err)
		os.Exit(1)
	}
}

// keygenKMS prints a fresh master key wrapped by a cloud KMS key. Only the
// wrapped form is ever stored (SYNMON_MASTER_KEY_WRAPPED); the orchestrator
// unwraps it at start-up with its workload identity.
func keygenKMS(ref string) error {
	if !cloud.IsKMSRef(ref) {
		return fmt.Errorf("key must start with aws-kms:, gcp-kms: or azure-kv:")
	}
	raw, err := auth.DecodeKey(auth.NewSharedKey())
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	wrapped, err := (&cloud.Ambient{}).Wrap(ctx, ref, raw)
	if err != nil {
		return err
	}
	fmt.Printf("SYNMON_MASTER_KEY_KMS=%s\nSYNMON_MASTER_KEY_WRAPPED=%s\n", ref, base64.StdEncoding.EncodeToString(wrapped))
	return nil
}

// rewrap moves the master key to another KMS key (or cloud) without
// changing it, so stored secrets stay readable.
func rewrap(to string) error {
	from, wrappedB64 := os.Getenv("SYNMON_MASTER_KEY_KMS"), os.Getenv("SYNMON_MASTER_KEY_WRAPPED")
	if !cloud.IsKMSRef(from) || wrappedB64 == "" || !cloud.IsKMSRef(to) {
		return fmt.Errorf("set SYNMON_MASTER_KEY_KMS and SYNMON_MASTER_KEY_WRAPPED, and pass --to aws-kms:|gcp-kms:|azure-kv:")
	}
	wrapped, err := base64.StdEncoding.DecodeString(wrappedB64)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	amb := &cloud.Ambient{}
	raw, err := amb.Unwrap(ctx, from, wrapped)
	if err != nil {
		return fmt.Errorf("unwrap with %s: %w", from, err)
	}
	out, err := amb.Wrap(ctx, to, raw)
	if err != nil {
		return fmt.Errorf("wrap with %s: %w", to, err)
	}
	fmt.Printf("SYNMON_MASTER_KEY_KMS=%s\nSYNMON_MASTER_KEY_WRAPPED=%s\n", to, base64.StdEncoding.EncodeToString(out))
	return nil
}

// caInit writes center-ca.crt / center-ca.key for onboarding.
func caInit(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	for _, f := range []string{"center-ca.crt", "center-ca.key"} {
		if _, err := os.Stat(filepath.Join(dir, f)); err == nil {
			return fmt.Errorf("%s already exists", filepath.Join(dir, f))
		}
	}
	cert, key, err := auth.NewSelfSignedCA("synmon-center-ca", 5*365*24*time.Hour)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "center-ca.crt"), cert, 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "center-ca.key"), key, 0o600); err != nil {
		return err
	}
	fmt.Printf("wrote %s/center-ca.crt and center-ca.key\n  api service:     SYNMON_CENTER_CA_CERT / SYNMON_CENTER_CA_KEY (keep the key in a cloud secret store)\n  liaison service: SYNMON_CLIENT_CA=center-ca.crt, SYNMON_REQUIRE_CLIENT_CERT=true\n", dir)
	return nil
}

// openStore selects the persistence backend.
func openStore(ctx context.Context, cfg *config.Config, cmd string, amb *cloud.Ambient) (store.Store, error) {
	backend := cfg.StoreBackend
	if backend == "" {
		backend = "memory"
		if cfg.DatabaseURL != "" {
			backend = "postgres"
		}
	}
	switch backend {
	case "postgres":
		if cfg.DatabaseURL == "" {
			return nil, fmt.Errorf("SYNMON_STORE=postgres needs SYNMON_DATABASE_URL")
		}
		if cfg.DBAuth == "" || cfg.DBAuth == pgstore.AuthPassword {
			return pgstore.Open(ctx, cfg.DatabaseURL)
		}
		tok, err := pgstore.TokenFor(cfg.DBAuth, cfg.DatabaseURL, amb)
		if err != nil {
			return nil, err
		}
		slog.Info("database token authentication", "mode", cfg.DBAuth, "dsn", pgstore.RedactDSN(cfg.DatabaseURL))
		return pgstore.OpenWithToken(ctx, cfg.DatabaseURL, tok)
	case "memory":
		if cmd != "all" {
			return nil, fmt.Errorf("a persistent store is required for %q: set SYNMON_DATABASE_URL or SYNMON_STORE (in-memory only works with 'all')", cmd)
		}
		slog.Warn("using in-memory store (development only)", "snapshot", cfg.SnapshotPath)
		return memstore.New(cfg.SnapshotPath)
	}
	var kv kvstore.KV
	switch backend {
	case "dynamodb":
		kv = &kvstore.DynamoDB{AWS: amb.AWS(cfg.DynamoRegion), Table: cfg.DynamoTable}
	case "firestore":
		g, err := amb.GCP()
		if err != nil {
			return nil, err
		}
		project := cfg.FirestoreProject
		if project == "" {
			project = g.ProjectID()
		}
		if project == "" {
			return nil, fmt.Errorf("SYNMON_FIRESTORE_PROJECT (or GOOGLE_CLOUD_PROJECT) is required")
		}
		kv = &kvstore.Firestore{GCP: g, Project: project, Database: cfg.FirestoreDatabase, Prefix: cfg.FirestorePrefix}
	case "cosmos":
		if cfg.CosmosEndpoint == "" {
			return nil, fmt.Errorf("SYNMON_COSMOS_ENDPOINT is required")
		}
		kv = &kvstore.Cosmos{Endpoint: cfg.CosmosEndpoint, Database: cfg.CosmosDatabase, Container: cfg.CosmosContainer, Azure: amb.Azure(), Key: cfg.CosmosKey}
	}
	var lastErr error
	for i := 0; i < 30; i++ { // wait for credentials / network during start-up
		c, cancel := context.WithTimeout(ctx, 10*time.Second)
		lastErr = kv.Ping(c)
		cancel()
		if lastErr == nil {
			slog.Info("key-value store", "backend", kv.Name())
			return kvstore.New(kv), nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	return nil, fmt.Errorf("%s not reachable: %w", kv.Name(), lastErr)
}

type app struct {
	cfg     *config.Config
	store   store.Store
	sealer  *auth.Sealer
	tenancy *tenancy.Registry
	mux     *http.ServeMux
	wg      sync.WaitGroup
	ctx     context.Context
	ready   []func(context.Context) error
	amb     *cloud.Ambient
}

func (a *app) goRun(f func(context.Context)) {
	a.wg.Add(1)
	go func() { defer a.wg.Done(); f(a.ctx) }()
}

func (a *app) elector(role string) *leader.Elector {
	e := &leader.Elector{Store: a.store, Role: role, ID: a.cfg.InstanceID + "/" + role, Site: a.cfg.Site,
		TTL: a.cfg.LeaseTTL, Renew: a.cfg.LeaseRenew, DRDelay: a.cfg.DRTakeoverDelay, PreferPrimary: a.cfg.PreferPrimarySite}
	obs.Default.Describe("synmon_leader", "gauge", "1 if this instance is the active leader for the role")
	e.OnChange = func(l bool, _ int64) {
		v := 0.0
		if l {
			v = 1
		}
		obs.Default.Set("synmon_leader", map[string]string{"role": role, "site": a.cfg.Site}, v)
	}
	e.OnChange(false, 0)
	a.goRun(e.Run)
	return e
}

func (a *app) secretsService() (*secrets.Service, error) {
	s := &secrets.Service{Store: a.store, Sealer: a.sealer, Tenancy: a.tenancy}
	if a.cfg.CloudSecrets {
		s.Cloud = a.amb
	}
	if a.cfg.VaultAddr != "" {
		v, err := secrets.NewVault(a.cfg.VaultAddr, a.cfg.VaultToken, a.cfg.VaultRole, a.cfg.VaultK8sMount, a.cfg.VaultNamespace, a.cfg.VaultCACert)
		if err != nil {
			return nil, err
		}
		s.Vault = v
	}
	return s, nil
}

// deployService builds the cloud deployer / onboarding API.
func (a *app) deployService() (*deploy.Service, error) {
	res, err := a.resolver()
	if err != nil {
		return nil, err
	}
	ds := &deploy.Service{Store: a.store, Sealer: a.sealer, Secrets: res, CertTTL: a.cfg.CenterCertTTL, AdminToken: a.cfg.AdminToken,
		DefaultImage: os.Getenv("SYNMON_CENTER_IMAGE")}
	for _, c := range strings.Split(os.Getenv("SYNMON_CENTER_CONTROLLERS"), ",") {
		if c = strings.TrimSpace(c); c != "" {
			ds.Controllers = append(ds.Controllers, c)
		}
	}
	for _, h := range strings.Split(a.cfg.DeployAllowedTargets, ",") {
		if h = strings.TrimSpace(h); h != "" {
			ds.AllowedHosts = append(ds.AllowedHosts, h)
		}
	}
	if f := os.Getenv("SYNMON_CENTER_SERVER_CA"); f != "" {
		b, err := os.ReadFile(f)
		if err != nil {
			return nil, fmt.Errorf("SYNMON_CENTER_SERVER_CA: %w", err)
		}
		ds.ServerCA = string(b)
	}
	if a.cfg.CenterCACert != "" {
		ca, err := auth.LoadCA(a.cfg.CenterCACert, a.cfg.CenterCAKey)
		if err != nil {
			return nil, err
		}
		ds.CA = ca
	}
	return ds, nil
}

// resolver uses the remote secrets service when configured, else in-process.
func (a *app) resolver() (secrets.Resolver, error) {
	if a.cfg.SecretsURL != "" {
		return &secrets.Client{BaseURL: a.cfg.SecretsURL, Token: a.cfg.InternalToken}, nil
	}
	return a.secretsService()
}

func run(cmd string) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	amb := &cloud.Ambient{}
	st, err := openStore(ctx, cfg, cmd, amb)
	if err != nil {
		return err
	}
	defer st.Close()
	// Release compatibility gate: refuse a store more than one release away,
	// upgrade one that is one release behind (expand-only).
	if _, err := upgrade.EnsureSchema(ctx, st); err != nil {
		return err
	}
	if cfg.ConfigVersion < version.Config {
		slog.Warn("SYNMON_CONFIG_VERSION is the previous format (supported); update the service configuration", "have", cfg.ConfigVersion, "current", version.Config)
	}

	if cfg.MasterKeyKMS != "" {
		wrapped, err := base64.StdEncoding.DecodeString(cfg.MasterKeyWrapped)
		if err != nil {
			return fmt.Errorf("SYNMON_MASTER_KEY_WRAPPED: %w", err)
		}
		c, cancel := context.WithTimeout(ctx, 30*time.Second)
		raw, err := amb.Unwrap(c, cfg.MasterKeyKMS, wrapped)
		cancel()
		if err != nil {
			return fmt.Errorf("unwrap master key with %s: %w", cfg.MasterKeyKMS, err)
		}
		cfg.MasterKey = base64.StdEncoding.EncodeToString(raw)
		slog.Info("master key unwrapped with cloud KMS", "key", cfg.MasterKeyKMS)
	}
	if cfg.OIDCIssuer != "" {
		auth.SetOIDC(&auth.OIDC{Issuer: cfg.OIDCIssuer, Audience: cfg.OIDCAudience, Group: cfg.OIDCAdminGroup, GroupClaim: cfg.OIDCGroupClaim})
		slog.Info("management API accepts OIDC tokens", "issuer", cfg.OIDCIssuer, "appOwnerGroup", cfg.OIDCAdminGroup)
	}
	sealer, ephemeral, err := auth.NewSealer(cfg.MasterKey)
	if err != nil {
		return err
	}
	if ephemeral {
		slog.Warn("SYNMON_MASTER_KEY not set: using a random key; stored secrets and center keys will be unreadable after restart")
	}
	if cfg.AdminToken == "" && cfg.OIDCIssuer == "" {
		slog.Warn("neither SYNMON_ADMIN_TOKEN nor SYNMON_OIDC_ISSUER set: management API is unauthenticated (development only)")
	}

	a := &app{cfg: cfg, store: st, sealer: sealer, mux: http.NewServeMux(), ctx: ctx, amb: amb,
		tenancy: &tenancy.Registry{Store: st, AppOwnerGroup: cfg.OIDCAdminGroup, GroupClaim: cfg.OIDCGroupClaim,
			Defaults: tenancy.Settings{OrgClaim: cfg.TenantOrgClaim, ClientAdminGroup: cfg.TenantClientAdminGroup,
				BUEditPattern: cfg.TenantBUEditGroup, BUViewPattern: cfg.TenantBUViewGroup}}}
	a.ready = append(a.ready, st.Ping)
	component := cfg.ComponentName
	if component == "" {
		component = "orchestrator-" + cmd
	}
	a.goRun(func(c context.Context) {
		cost.SelfRegister(c, st, cfg.InstanceID, component, cfg.SelfResourceKind, cfg.Site, cfg.SelfResource)
	})

	all := cmd == "all"
	if all || cmd == "api" {
		(&api.API{Store: st, Cfg: cfg, Sealer: sealer, Tenancy: a.tenancy}).Routes(a.mux)
		if cfg.DeployEnabled {
			ds, err := a.deployService()
			if err != nil {
				return err
			}
			ds.Routes(a.mux)
		}
	}
	if all || cmd == "secrets" {
		svc, err := a.secretsService()
		if err != nil {
			return err
		}
		svc.Routes(a.mux, cfg.AdminToken, cfg.InternalToken)
	}
	if all || cmd == "cost" {
		cs := &cost.Service{Store: st, DefaultFile: cfg.PricingFile}
		cs.Routes(a.mux, cfg.AdminToken)
		cs.Metrics()
		a.goRun(func(c context.Context) {
			t := time.NewTicker(time.Minute)
			defer t.Stop()
			for {
				select {
				case <-c.Done():
					return
				case <-t.C:
					cs.ExpireStale(c)
				}
			}
		})
	}
	if all || cmd == "scheduler" {
		e := a.elector("scheduler")
		s := &scheduler.Scheduler{Store: st, Cfg: cfg, Leader: e}
		a.goRun(s.Run)
	}
	if all || cmd == "liaison" {
		e := a.elector("liaison")
		res, err := a.resolver()
		if err != nil {
			return err
		}
		m := &liaison.Manager{Store: st, Cfg: cfg, Leader: e, Secrets: res}
		wa := &auth.WorkerAuth{Lookup: api.CenterKeyLookup(st, sealer), RequireCert: cfg.RequireClientCert}
		m.Routes(a.mux, wa)
		a.goRun(m.Run)
		// Expose leadership to load balancers / routes: only the leader is "active".
		a.mux.HandleFunc("GET /active", func(w http.ResponseWriter, _ *http.Request) {
			if !e.IsLeader() {
				http.Error(w, "standby", http.StatusServiceUnavailable)
				return
			}
			w.Write([]byte("active"))
		})
	}
	if all || cmd == "reporter" {
		e := a.elector("reporter")
		res, err := a.resolver()
		if err != nil {
			return err
		}
		dir := os.Getenv("SYNMON_FILE_SINK_DIR")
		if dir == "" {
			dir = "./metrics-debug"
		}
		r := &reporter.Reporter{Store: st, Cfg: cfg, Leader: e, Secrets: res, Pusher: reporter.NewPusher(dir), Tenancy: a.tenancy}
		a.goRun(r.Run)
	}

	obs.Health(a.mux, func(c context.Context) error {
		for _, f := range a.ready {
			if err := f(c); err != nil {
				return err
			}
		}
		return nil
	})

	var handler http.Handler = obs.AccessLog(a.mux)
	handler = obs.CORS(cfg.CORSOrigin, handler)
	tlsCfg, err := obs.TLSConfig(cfg.ClientCAFile, cfg.RequireClientCert)
	if err != nil {
		return err
	}
	slog.Info("starting", "service", cmd, "release", version.Release, "protocol", version.Protocol, "schema", version.Schema,
		"configVersion", cfg.ConfigVersion, "site", cfg.Site, "instance", cfg.InstanceID)
	err = obs.Serve(ctx, cfg.ListenAddr, handler, cfg.TLSCertFile, cfg.TLSKeyFile, tlsCfg)
	stop()
	a.wg.Wait()
	return err
}
