package pgstore

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/synmon-aas/orchestrator/internal/cloud"
)

// Cloud database authentication modes (SYNMON_DB_AUTH).
const (
	AuthPassword = "password" // password in the DSN (default)
	AuthAWSIAM   = "aws-iam"  // Amazon RDS / Aurora IAM database authentication
	AuthGCPIAM   = "gcp-iam"  // Cloud SQL / AlloyDB IAM database authentication
	AuthAzureAD  = "azure-ad" // Azure Database for PostgreSQL with Entra ID
)

// TokenFunc returns a short-lived database password.
type TokenFunc func(ctx context.Context) (string, error)

// TokenFor builds the password source for a cloud auth mode. The DSN's user
// is the database role mapped to the workload identity:
//
//	aws-iam   a role GRANTed rds_iam; the pod's IAM role needs rds-db:connect
//	gcp-iam   the service account email without ".gserviceaccount.com"
//	azure-ad  the Entra ID principal name created with pgaadauth_create_principal
func TokenFor(mode, dsn string, amb *cloud.Ambient) (TokenFunc, error) {
	u, err := url.Parse(dsn)
	if err != nil {
		return nil, fmt.Errorf("SYNMON_DATABASE_URL must be a postgres:// URL for %s: %w", mode, err)
	}
	user := u.User.Username()
	if user == "" {
		return nil, fmt.Errorf("SYNMON_DATABASE_URL needs a user for %s", mode)
	}
	switch mode {
	case AuthAWSIAM:
		port := 5432
		if p := u.Port(); p != "" {
			port, _ = strconv.Atoi(p)
		}
		region := u.Query().Get("aws_region") // optional; else AWS_REGION
		aws := amb.AWS(region)
		return func(ctx context.Context) (string, error) {
			t, _, err := aws.RDSAuthToken(ctx, u.Hostname(), port, user)
			return t, err
		}, nil
	case AuthGCPIAM:
		g, err := amb.GCP()
		if err != nil {
			return nil, err
		}
		return g.Token, nil
	case AuthAzureAD:
		az := amb.Azure()
		return func(ctx context.Context) (string, error) { return az.Token(ctx, cloud.AzureScopePostgres) }, nil
	}
	return nil, fmt.Errorf("unknown SYNMON_DB_AUTH %q (password | aws-iam | gcp-iam | azure-ad)", mode)
}

// tokenConnector opens every new connection with a freshly minted token as
// the password, so connections keep working after the 15-60 minute token
// lifetime. It wraps whatever driver is registered as "pgx" through
// database/sql only.
type tokenConnector struct {
	drv   driver.Driver
	base  *url.URL
	token TokenFunc
}

func (c *tokenConnector) Connect(ctx context.Context) (driver.Conn, error) {
	tok, err := c.token(ctx)
	if err != nil {
		return nil, fmt.Errorf("database token: %w", err)
	}
	u := *c.base
	u.User = url.UserPassword(c.base.User.Username(), tok)
	if dc, ok := c.drv.(driver.DriverContext); ok {
		conn, err := dc.OpenConnector(u.String())
		if err != nil {
			return nil, err
		}
		return conn.Connect(ctx)
	}
	return c.drv.Open(u.String())
}

func (c *tokenConnector) Driver() driver.Driver { return c.drv }

// OpenWithToken connects using short-lived tokens as passwords. Cloud
// databases require TLS for token authentication: sslmode defaults to
// verify-full (put the provider's CA bundle in sslrootcert).
func OpenWithToken(ctx context.Context, dsn string, token TokenFunc) (*Store, error) {
	u, err := url.Parse(dsn)
	if err != nil {
		return nil, err
	}
	q := u.Query()
	q.Del("aws_region")
	if q.Get("sslmode") == "" {
		q.Set("sslmode", "verify-full")
	}
	if m := q.Get("sslmode"); m == "disable" || m == "allow" || m == "prefer" {
		return nil, fmt.Errorf("IAM / Entra ID database authentication needs TLS: sslmode=%s is not allowed", m)
	}
	u.RawQuery = q.Encode()
	probe, err := sql.Open("pgx", "")
	if err != nil {
		return nil, err
	}
	drv := probe.Driver()
	_ = probe.Close()
	return initDB(ctx, sql.OpenDB(&tokenConnector{drv: drv, base: u, token: token}))
}

// RedactDSN hides the password of a DSN for logs.
func RedactDSN(dsn string) string {
	u, err := url.Parse(dsn)
	if err != nil || u.User == nil {
		return strings.SplitN(dsn, "@", 2)[len(strings.SplitN(dsn, "@", 2))-1]
	}
	if _, ok := u.User.Password(); ok {
		u.User = url.UserPassword(u.User.Username(), "xxxxx")
	}
	return u.String()
}
