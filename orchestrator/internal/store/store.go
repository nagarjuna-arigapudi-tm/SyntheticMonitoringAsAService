// Package store is the persistence handler: the single interface through which
// every orchestrator service reads and writes durable state. A crashed service
// restarts, reads its state back from here and continues.
//
// Two implementations exist: pgstore (PostgreSQL, used in every real
// deployment) and memstore (in-process, with optional JSON snapshot file, used
// for tests and the single-process "all" dev mode).
package store

import (
	"context"
	"errors"
	"time"

	"github.com/synmon-aas/orchestrator/internal/model"
)

var (
	ErrNotFound = errors.New("not found")
	ErrConflict = errors.New("conflict")
	// ErrStaleLease is returned when a worker reports on a run whose lease
	// token no longer matches (the run was reassigned to another worker).
	ErrStaleLease = errors.New("stale lease")
)

// RunFilter selects runs for listing.
type RunFilter struct {
	JobID  string
	Center string
	Status string
	Limit  int
}

// RunStats summarises recent runs for observability.
type RunStats struct {
	Center string `json:"center"`
	Status string `json:"status"`
	Count  int    `json:"count"`
}

// Store is the persistence handler interface.
type Store interface {
	// Jobs and the job <-> center relation (primary source of truth).
	CreateJob(ctx context.Context, j *model.Job) error
	UpdateJob(ctx context.Context, j *model.Job) error // bumps Version; ErrConflict on version mismatch
	DeleteJob(ctx context.Context, id string) error
	GetJob(ctx context.Context, id string) (*model.Job, error)
	ListJobs(ctx context.Context) ([]*model.Job, error)

	// Monitoring centers and their workers.
	UpsertCenter(ctx context.Context, c *model.Center) error
	GetCenter(ctx context.Context, name string) (*model.Center, error)
	ListCenters(ctx context.Context) ([]*model.Center, error)
	DeleteCenter(ctx context.Context, name string) error
	UpsertWorker(ctx context.Context, w *model.Worker) error
	ListWorkers(ctx context.Context, center string) ([]*model.Worker, error) // center "" = all
	DeleteWorkersSeenBefore(ctx context.Context, t time.Time) (int, error)

	// Scheduler cursor.
	GetScheduleStates(ctx context.Context) ([]model.ScheduleState, error)
	SetScheduleState(ctx context.Context, s model.ScheduleState) error
	DeleteScheduleStates(ctx context.Context, jobID string) error

	// Runs: hand-off queue (status pending) and execution history.
	// CreateRun is idempotent on (job, center, scheduledAt): returns false if it already existed.
	CreateRun(ctx context.Context, r *model.Run) (bool, error)
	GetRun(ctx context.Context, id string) (*model.Run, error)
	ListRuns(ctx context.Context, f RunFilter) ([]*model.Run, error)
	// ClaimRuns atomically assigns up to max pending runs for the center that are
	// due before dueBefore and either prefer this worker or have no live
	// preference (preferredWorker empty or preferExpiredBefore passed).
	ClaimRuns(ctx context.Context, center, worker string, kinds []string, dueBefore time.Time, max int, leaseUntil time.Time, preferGraceBefore time.Time) ([]*model.Run, error)
	SetPreferredWorker(ctx context.Context, runID, worker string) error
	// Heartbeat extends the lease and optionally marks the run as running.
	Heartbeat(ctx context.Context, runID, token string, running bool, leaseUntil time.Time) error
	CompleteRun(ctx context.Context, runID, token string, status string, result []byte, errMsg string) error
	// RequeueExpired puts runs whose lease expired back to pending (attempt+1)
	// or abandons them once maxAttempts is reached. Returns counts.
	RequeueExpired(ctx context.Context, now time.Time) (requeued, abandoned int, err error)
	// AbandonStale abandons pending runs scheduled before t (too late to be useful).
	AbandonStale(ctx context.Context, t time.Time) (int, error)
	RunStats(ctx context.Context, since time.Time) ([]RunStats, error)
	PruneRuns(ctx context.Context, before time.Time) (int, error)

	// Reporting outbox.
	PendingReports(ctx context.Context, max int) ([]*model.Run, error)
	MarkReported(ctx context.Context, runID, status, errMsg string) error

	// Leadership leases (one active holder per role across primary and DR).
	AcquireLease(ctx context.Context, role, holder, site string, ttl time.Duration) (*model.Lease, bool, error)
	ReleaseLease(ctx context.Context, role, holder string) error
	ListLeases(ctx context.Context) ([]*model.Lease, error)

	// Internally maintained secrets (ciphertext only).
	PutSecret(ctx context.Context, s *model.Secret) error
	GetSecret(ctx context.Context, name string) (*model.Secret, error)
	ListSecrets(ctx context.Context) ([]*model.Secret, error)
	DeleteSecret(ctx context.Context, name string) error

	// Cost: tracked infrastructure resources.
	UpsertResource(ctx context.Context, r *model.Resource) error
	StopResource(ctx context.Context, id string, at time.Time) error
	ListResources(ctx context.Context, includeStopped bool) ([]*model.Resource, error)

	// Application config key/value (persisted settings).
	GetConfig(ctx context.Context, key string) (string, error)
	SetConfig(ctx context.Context, key, value string) error

	Ping(ctx context.Context) error
	Close() error
}
