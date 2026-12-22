// Package upgrade guards the persisted data across releases: it checks the
// store schema against this build and applies one-step, expand-only
// migrations, keeping the previous release (n-1) able to read the data.
package upgrade

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"

	"github.com/synmon-aas/orchestrator/internal/store"
	"github.com/synmon-aas/orchestrator/internal/version"
)

// SchemaKey is the store config key recording the data schema version.
const SchemaKey = "release.schema"

// Migrations upgrade stored data from schema n-1 to n. Keep them additive
// and idempotent: they may run concurrently from several services, and the
// n-1 release must still read the result. Schema 1 -> 2 (release 0.2) only
// adds optional fields (configVersion, cloud kinds), so it needs no data step.
var Migrations = map[int]func(ctx context.Context, st store.Store) error{
	2: func(context.Context, store.Store) error { return nil },
	// 2 -> 3 (release 0.3): tenants. Jobs gain org / bu (PostgreSQL adds
	// the columns in its schema file; documents without them belong to the
	// default ORG and BU), secrets of new tenants are stored under
	// t/<org>/<bu>/<name>. Existing data stays where it is.
	3: func(context.Context, store.Store) error { return nil },
}

// EnsureSchema checks the store's schema against this build and upgrades it
// by one step when this build is newer. It never lowers the recorded value,
// so rolling a component back to n-1 leaves the store readable for both.
func EnsureSchema(ctx context.Context, st store.Store) (stored int, err error) {
	v, err := st.GetConfig(ctx, SchemaKey)
	switch {
	case errors.Is(err, store.ErrNotFound):
		// A store from before versioning holds schema-1 data; a new one starts current.
		stored = version.Schema
		if jobs, jerr := st.ListJobs(ctx); jerr == nil && len(jobs) > 0 {
			stored = 1
		}
	case err != nil:
		return 0, err
	default:
		if stored, err = strconv.Atoi(v); err != nil {
			return 0, fmt.Errorf("%s: %q is not a number", SchemaKey, v)
		}
	}
	needUpgrade, err := version.CheckSchema(stored)
	if err != nil {
		return stored, err
	}
	if needUpgrade || stored == version.Schema {
		if needUpgrade {
			if m := Migrations[version.Schema]; m != nil {
				if err := m(ctx, st); err != nil {
					return stored, fmt.Errorf("migrate schema %d -> %d: %w", stored, version.Schema, err)
				}
			}
			slog.Info("store schema upgraded", "from", stored, "to", version.Schema, "release", version.Release)
		}
		if err := st.SetConfig(ctx, SchemaKey, strconv.Itoa(version.Schema)); err != nil {
			return stored, err
		}
		return version.Schema, nil
	}
	slog.Warn("store schema is one release ahead: running as the n-1 release (supported; upgrade when ready)", "store", stored, "build", version.Schema)
	return stored, nil
}
