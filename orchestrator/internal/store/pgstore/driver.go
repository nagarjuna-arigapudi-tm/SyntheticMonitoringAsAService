//go:build !nopgdriver

package pgstore

// Registers the "pgx" database/sql driver. Build with -tags nopgdriver only
// in offline environments that cannot download modules (pgstore then needs
// another driver registered under the name "pgx").
import _ "github.com/jackc/pgx/v5/stdlib"
