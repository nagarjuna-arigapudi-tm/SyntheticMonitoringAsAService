//go:build nopgdriver

// Run with: go test -tags nopgdriver ./internal/store/pgstore/
// (registers a fake "pgx" driver instead of the real one).
package pgstore

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"net/url"
	"strings"
	"sync"
	"testing"
)

type fakeDriver struct {
	mu   sync.Mutex
	dsns []string
}

func (d *fakeDriver) Open(dsn string) (driver.Conn, error) {
	d.mu.Lock()
	d.dsns = append(d.dsns, dsn)
	d.mu.Unlock()
	return fakeConn{}, nil
}

type fakeConn struct{}

func (fakeConn) Prepare(string) (driver.Stmt, error) { return nil, driver.ErrSkip }
func (fakeConn) Close() error                        { return nil }
func (fakeConn) Begin() (driver.Tx, error)           { return nil, driver.ErrSkip }
func (fakeConn) ExecContext(context.Context, string, []driver.NamedValue) (driver.Result, error) {
	return driver.RowsAffected(0), nil
}

var fake = &fakeDriver{}

func init() { sql.Register("pgx", fake) }

func TestOpenWithTokenUsesFreshTokenPerConnection(t *testing.T) {
	n := 0
	tok := func(context.Context) (string, error) { n++; return "tok-" + string(rune('0'+n)), nil }
	st, err := OpenWithToken(context.Background(), "postgres://synmon@db.example.com:5432/synmon?aws_region=us-east-1", tok)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if len(fake.dsns) == 0 {
		t.Fatal("driver never opened")
	}
	u, _ := url.Parse(fake.dsns[0])
	pw, _ := u.User.Password()
	if !strings.HasPrefix(pw, "tok-") || u.Query().Get("sslmode") != "verify-full" || u.Query().Has("aws_region") {
		t.Fatalf("bad dsn %s", fake.dsns[0])
	}
	if _, err := OpenWithToken(context.Background(), "postgres://u@h/db?sslmode=disable", tok); err == nil {
		t.Fatal("sslmode=disable must be rejected for token auth")
	}
	if RedactDSN("postgres://u:secret@h/db") != "postgres://u:xxxxx@h/db" {
		t.Fatal(RedactDSN("postgres://u:secret@h/db"))
	}
}
