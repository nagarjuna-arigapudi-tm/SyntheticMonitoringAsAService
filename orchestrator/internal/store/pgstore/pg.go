// Package pgstore is the PostgreSQL implementation of the persistence handler.
// It uses database/sql; the pgx driver is registered in driver.go.
//
// All time comparisons that matter across sites (leases) use the database
// clock, so primary and DR orchestrators never disagree because of clock skew.
package pgstore

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/synmon-aas/orchestrator/internal/model"
	"github.com/synmon-aas/orchestrator/internal/store"
)

//go:embed schema.sql
var schema string

// Store is the PostgreSQL store.
type Store struct{ db *sql.DB }

// Open connects, applies the schema and returns a Store.
// dsn example: postgres://synmon:pw@db:5432/synmon?sslmode=verify-full
func Open(ctx context.Context, dsn string) (*Store, error) {
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, err
	}
	return initDB(ctx, db)
}

// initDB tunes the pool, waits for the database and applies the schema.
func initDB(ctx context.Context, db *sql.DB) (*Store, error) {
	db.SetMaxOpenConns(20)
	db.SetMaxIdleConns(5)
	db.SetConnMaxLifetime(30 * time.Minute)
	var lastErr error
	for i := 0; i < 30; i++ { // wait for the database during startup / failover
		if lastErr = db.PingContext(ctx); lastErr == nil {
			break
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	if lastErr != nil {
		return nil, fmt.Errorf("database not reachable: %w", lastErr)
	}
	// Serialise schema migration between concurrently starting services.
	if _, err := db.ExecContext(ctx, `SELECT pg_advisory_lock(424242)`); err != nil {
		return nil, err
	}
	_, err := db.ExecContext(ctx, schema)
	_, _ = db.ExecContext(ctx, `SELECT pg_advisory_unlock(424242)`)
	if err != nil {
		return nil, fmt.Errorf("apply schema: %w", err)
	}
	return &Store{db: db}, nil
}

func (s *Store) Ping(ctx context.Context) error { return s.db.PingContext(ctx) }
func (s *Store) Close() error                   { return s.db.Close() }

func notFound(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return store.ErrNotFound
	}
	return err
}

func isUnique(err error) bool {
	return err != nil && (strings.Contains(err.Error(), "23505") || strings.Contains(err.Error(), "duplicate key"))
}

func nt(t sql.NullTime) *time.Time {
	if !t.Valid {
		return nil
	}
	v := t.Time.UTC()
	return &v
}

// ---- jobs ----

func jobSpec(j *model.Job) ([]byte, error) {
	c := *j
	c.ID, c.Version, c.CreatedAt, c.UpdatedAt = "", 0, time.Time{}, time.Time{}
	return json.Marshal(c)
}

func (s *Store) setCenters(ctx context.Context, tx *sql.Tx, j *model.Job) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM job_centers WHERE job_id=$1`, j.ID); err != nil {
		return err
	}
	for _, c := range j.Centers {
		if _, err := tx.ExecContext(ctx, `INSERT INTO job_centers(job_id, center) VALUES($1,$2) ON CONFLICT DO NOTHING`, j.ID, c); err != nil {
			return err
		}
	}
	// Drop scheduler cursors for centers the job no longer runs at.
	_, err := tx.ExecContext(ctx, `DELETE FROM schedule_state ss WHERE ss.job_id=$1 AND NOT EXISTS
		(SELECT 1 FROM job_centers jc WHERE jc.job_id=ss.job_id AND jc.center=ss.center)`, j.ID)
	return err
}

func (s *Store) CreateJob(ctx context.Context, j *model.Job) error {
	if j.ID == "" {
		j.ID = newID()
	}
	spec, err := jobSpec(j)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	j.NormaliseScope()
	err = tx.QueryRowContext(ctx, `INSERT INTO jobs(id,name,type,enabled,spec,org,bu) VALUES($1,$2,$3,$4,$5::jsonb,$6,$7)
		RETURNING version, created_at, updated_at`, j.ID, j.Name, j.Type, j.Enabled, string(spec), j.Org, j.BU).
		Scan(&j.Version, &j.CreatedAt, &j.UpdatedAt)
	if isUnique(err) {
		return store.ErrConflict
	}
	if err != nil {
		return err
	}
	if err := s.setCenters(ctx, tx, j); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) UpdateJob(ctx context.Context, j *model.Job) error {
	spec, err := jobSpec(j)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	j.NormaliseScope()
	err = tx.QueryRowContext(ctx, `UPDATE jobs SET name=$2, type=$3, enabled=$4, spec=$5::jsonb, org=$7, bu=$8, version=version+1, updated_at=now()
		WHERE id=$1 AND ($6=0 OR version=$6) RETURNING version, created_at, updated_at`,
		j.ID, j.Name, j.Type, j.Enabled, string(spec), j.Version, j.Org, j.BU).Scan(&j.Version, &j.CreatedAt, &j.UpdatedAt)
	if isUnique(err) {
		return store.ErrConflict
	}
	if errors.Is(err, sql.ErrNoRows) {
		var n int
		_ = tx.QueryRowContext(ctx, `SELECT count(*) FROM jobs WHERE id=$1`, j.ID).Scan(&n)
		if n == 0 {
			return store.ErrNotFound
		}
		return store.ErrConflict
	}
	if err != nil {
		return err
	}
	if err := s.setCenters(ctx, tx, j); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) DeleteJob(ctx context.Context, id string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `DELETE FROM jobs WHERE id=$1`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return store.ErrNotFound
	}
	if _, err := tx.ExecContext(ctx, `UPDATE runs SET status='abandoned', error='job deleted' WHERE job_id=$1 AND status='pending'`, id); err != nil {
		return err
	}
	return tx.Commit()
}

const jobCols = `j.id, j.spec, j.version, j.created_at, j.updated_at, j.org, j.bu,
	COALESCE((SELECT string_agg(center, ',' ORDER BY center) FROM job_centers jc WHERE jc.job_id=j.id), '')`

func scanJob(sc interface{ Scan(...any) error }) (*model.Job, error) {
	var (
		id, centers string
		org, bu     string
		spec        []byte
		j           model.Job
		ver         int
		cr, up      time.Time
	)
	if err := sc.Scan(&id, &spec, &ver, &cr, &up, &org, &bu, &centers); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(spec, &j); err != nil {
		return nil, err
	}
	j.Org, j.BU = org, bu
	j.ID, j.Version, j.CreatedAt, j.UpdatedAt = id, ver, cr.UTC(), up.UTC()
	j.Centers = nil
	if centers != "" {
		j.Centers = strings.Split(centers, ",")
	}
	return &j, nil
}

func (s *Store) GetJob(ctx context.Context, id string) (*model.Job, error) {
	j, err := scanJob(s.db.QueryRowContext(ctx, `SELECT `+jobCols+` FROM jobs j
		WHERE j.id=$1 OR (j.org='default' AND j.name=$1) OR j.org||'/'||j.name=$1 LIMIT 1`, id))
	return j, notFound(err)
}

func (s *Store) ListJobs(ctx context.Context) ([]*model.Job, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+jobCols+` FROM jobs j ORDER BY j.name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*model.Job
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// ---- centers & workers ----

func (s *Store) UpsertCenter(ctx context.Context, c *model.Center) error {
	return s.db.QueryRowContext(ctx, `INSERT INTO centers(name,region,platform,description,shared_key,key_hash)
		VALUES($1,$2,$3,$4,$5,$6)
		ON CONFLICT(name) DO UPDATE SET region=EXCLUDED.region, platform=EXCLUDED.platform, description=EXCLUDED.description,
		  shared_key=COALESCE(EXCLUDED.shared_key, centers.shared_key),
		  key_hash=CASE WHEN EXCLUDED.shared_key IS NULL THEN centers.key_hash ELSE EXCLUDED.key_hash END
		RETURNING created_at`, c.Name, c.Region, c.Platform, c.Description, nilIfEmpty(c.SharedKey), c.KeyHash).Scan(&c.CreatedAt)
}

func nilIfEmpty(b []byte) any {
	if len(b) == 0 {
		return nil
	}
	return b
}

func (s *Store) GetCenter(ctx context.Context, name string) (*model.Center, error) {
	var c model.Center
	err := s.db.QueryRowContext(ctx, `SELECT name,region,platform,description,COALESCE(shared_key,''::bytea),key_hash,created_at FROM centers WHERE name=$1`, name).
		Scan(&c.Name, &c.Region, &c.Platform, &c.Description, &c.SharedKey, &c.KeyHash, &c.CreatedAt)
	if err != nil {
		return nil, notFound(err)
	}
	return &c, nil
}

func (s *Store) ListCenters(ctx context.Context) ([]*model.Center, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT name,region,platform,description,key_hash,created_at FROM centers ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*model.Center
	for rows.Next() {
		var c model.Center
		if err := rows.Scan(&c.Name, &c.Region, &c.Platform, &c.Description, &c.KeyHash, &c.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, &c)
	}
	return out, rows.Err()
}

func (s *Store) DeleteCenter(ctx context.Context, name string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM centers WHERE name=$1`, name)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return store.ErrNotFound
	}
	return nil
}

func (s *Store) UpsertWorker(ctx context.Context, w *model.Worker) error {
	return s.db.QueryRowContext(ctx, `INSERT INTO workers(center,id,host,version,capacity,running,kinds,last_seen)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8)
		ON CONFLICT(center,id) DO UPDATE SET host=EXCLUDED.host, version=EXCLUDED.version, capacity=EXCLUDED.capacity,
		  running=EXCLUDED.running, kinds=EXCLUDED.kinds, last_seen=EXCLUDED.last_seen
		RETURNING first_seen`, w.Center, w.ID, w.Host, w.Version, w.Capacity, w.Running, strings.Join(w.Kinds, ","), w.LastSeen).Scan(&w.FirstSeen)
}

func (s *Store) ListWorkers(ctx context.Context, center string) ([]*model.Worker, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT center,id,host,version,capacity,running,kinds,first_seen,last_seen FROM workers
		WHERE $1='' OR center=$1 ORDER BY center,id`, center)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*model.Worker
	for rows.Next() {
		var w model.Worker
		var kinds string
		if err := rows.Scan(&w.Center, &w.ID, &w.Host, &w.Version, &w.Capacity, &w.Running, &kinds, &w.FirstSeen, &w.LastSeen); err != nil {
			return nil, err
		}
		if kinds != "" {
			w.Kinds = strings.Split(kinds, ",")
		}
		out = append(out, &w)
	}
	return out, rows.Err()
}

func (s *Store) DeleteWorkersSeenBefore(ctx context.Context, t time.Time) (int, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM workers WHERE last_seen < $1`, t)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// ---- schedule ----

func (s *Store) GetScheduleStates(ctx context.Context) ([]model.ScheduleState, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT job_id, center, next_run_at FROM schedule_state`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.ScheduleState
	for rows.Next() {
		var st model.ScheduleState
		if err := rows.Scan(&st.JobID, &st.Center, &st.NextRunAt); err != nil {
			return nil, err
		}
		st.NextRunAt = st.NextRunAt.UTC()
		out = append(out, st)
	}
	return out, rows.Err()
}

func (s *Store) SetScheduleState(ctx context.Context, st model.ScheduleState) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO schedule_state(job_id,center,next_run_at) VALUES($1,$2,$3)
		ON CONFLICT(job_id,center) DO UPDATE SET next_run_at=EXCLUDED.next_run_at`, st.JobID, st.Center, st.NextRunAt)
	if err != nil && strings.Contains(err.Error(), "23503") { // job deleted meanwhile
		return nil
	}
	return err
}

func (s *Store) DeleteScheduleStates(ctx context.Context, jobID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM schedule_state WHERE job_id=$1`, jobID)
	return err
}

// ---- runs ----

const runCols = `id,job_id,job_name,job_type,job_version,max_attempts,center,scheduled_at,status,attempt,worker,preferred_worker,
	lease_token,lease_expires_at,handed_at,started_at,finished_at,result,error,report_status,report_attempts,report_error`

func scanRun(sc interface{ Scan(...any) error }) (*model.Run, error) {
	var (
		r            model.Run
		lease, st, f sql.NullTime
		result       []byte
	)
	if err := sc.Scan(&r.ID, &r.JobID, &r.JobName, &r.JobType, &r.JobVersion, &r.MaxAttempts, &r.Center, &r.ScheduledAt, &r.Status,
		&r.Attempt, &r.Worker, &r.PreferredWorker, &r.LeaseToken, &lease, &r.HandedAt, &st, &f, &result, &r.Error,
		&r.ReportStatus, &r.ReportAttempts, &r.ReportError); err != nil {
		return nil, err
	}
	r.ScheduledAt, r.HandedAt = r.ScheduledAt.UTC(), r.HandedAt.UTC()
	r.LeaseExpiresAt, r.StartedAt, r.FinishedAt = nt(lease), nt(st), nt(f)
	if len(result) > 0 {
		r.Result = json.RawMessage(result)
	}
	return &r, nil
}

func collectRuns(rows *sql.Rows, err error) ([]*model.Run, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*model.Run
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) CreateRun(ctx context.Context, r *model.Run) (bool, error) {
	if r.ID == "" {
		r.ID = newID()
	}
	if r.Status == "" {
		r.Status = model.RunPending
	}
	if r.Attempt == 0 {
		r.Attempt = 1
	}
	err := s.db.QueryRowContext(ctx, `INSERT INTO runs(id,job_id,job_name,job_type,job_version,max_attempts,center,scheduled_at,status,attempt,preferred_worker)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)
		ON CONFLICT (job_id,center,scheduled_at) DO NOTHING RETURNING handed_at`,
		r.ID, r.JobID, r.JobName, r.JobType, r.JobVersion, r.MaxAttempts, r.Center, r.ScheduledAt, r.Status, r.Attempt, r.PreferredWorker).Scan(&r.HandedAt)
	if errors.Is(err, sql.ErrNoRows) {
		_ = s.db.QueryRowContext(ctx, `SELECT id FROM runs WHERE job_id=$1 AND center=$2 AND scheduled_at=$3`, r.JobID, r.Center, r.ScheduledAt).Scan(&r.ID)
		return false, nil
	}
	return err == nil, err
}

func (s *Store) GetRun(ctx context.Context, id string) (*model.Run, error) {
	r, err := scanRun(s.db.QueryRowContext(ctx, `SELECT `+runCols+` FROM runs WHERE id=$1`, id))
	return r, notFound(err)
}

func (s *Store) ListRuns(ctx context.Context, f store.RunFilter) ([]*model.Run, error) {
	if f.Limit <= 0 || f.Limit > 1000 {
		f.Limit = 100
	}
	return collectRuns(s.db.QueryContext(ctx, `SELECT `+runCols+` FROM runs
		WHERE ($1='' OR job_id=$1) AND ($2='' OR center=$2) AND ($3='' OR status=$3)
		ORDER BY scheduled_at DESC LIMIT $4`, f.JobID, f.Center, f.Status, f.Limit))
}

func (s *Store) ClaimRuns(ctx context.Context, center, worker string, kinds []string, dueBefore time.Time, max int, leaseUntil, preferGraceBefore time.Time) ([]*model.Run, error) {
	return collectRuns(s.db.QueryContext(ctx, `UPDATE runs SET status='assigned', worker=$2,
		  lease_token=md5(random()::text || clock_timestamp()::text || id), lease_expires_at=$5
		WHERE id IN (
		  SELECT id FROM runs
		  WHERE status='pending' AND center=$1 AND scheduled_at < $3
		    AND ($6='' OR job_type = ANY(string_to_array($6, ',')))
		    AND (preferred_worker='' OR preferred_worker=$2 OR scheduled_at < $7)
		  ORDER BY scheduled_at LIMIT $4
		  FOR UPDATE SKIP LOCKED)
		RETURNING `+runCols, center, worker, dueBefore, max, leaseUntil, strings.Join(kinds, ","), preferGraceBefore))
}

func (s *Store) SetPreferredWorker(ctx context.Context, runID, worker string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE runs SET preferred_worker=$2 WHERE id=$1 AND status='pending'`, runID, worker)
	return err
}

func (s *Store) Heartbeat(ctx context.Context, runID, token string, running bool, leaseUntil time.Time) error {
	res, err := s.db.ExecContext(ctx, `UPDATE runs SET lease_expires_at=$3,
		  status=CASE WHEN $4 AND status='assigned' THEN 'running' ELSE status END,
		  started_at=CASE WHEN $4 AND started_at IS NULL THEN now() ELSE started_at END
		WHERE id=$1 AND lease_token=$2 AND lease_token<>'' AND status IN ('assigned','running')`, runID, token, leaseUntil, running)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return s.staleOrMissing(ctx, runID)
	}
	return nil
}

func (s *Store) staleOrMissing(ctx context.Context, runID string) error {
	var n int
	_ = s.db.QueryRowContext(ctx, `SELECT count(*) FROM runs WHERE id=$1`, runID).Scan(&n)
	if n == 0 {
		return store.ErrNotFound
	}
	return store.ErrStaleLease
}

func (s *Store) CompleteRun(ctx context.Context, runID, token, status string, result []byte, errMsg string) error {
	var res any
	if len(result) > 0 {
		res = string(result)
	}
	r, err := s.db.ExecContext(ctx, `UPDATE runs SET status=$3, result=$4::jsonb, error=$5, finished_at=now(),
		  started_at=COALESCE(started_at, now()), lease_token='', lease_expires_at=NULL, report_status='pending'
		WHERE id=$1 AND lease_token=$2 AND lease_token<>'' AND status IN ('assigned','running')`, runID, token, status, res, errMsg)
	if err != nil {
		return err
	}
	if n, _ := r.RowsAffected(); n == 0 {
		return s.staleOrMissing(ctx, runID)
	}
	return nil
}

func (s *Store) RequeueExpired(ctx context.Context, now time.Time) (int, int, error) {
	rows, err := s.db.QueryContext(ctx, `WITH exp AS (
		  SELECT id FROM runs WHERE status IN ('assigned','running') AND lease_expires_at < $1 FOR UPDATE SKIP LOCKED)
		UPDATE runs r SET
		  status = CASE WHEN r.attempt >= r.max_attempts THEN 'abandoned' ELSE 'pending' END,
		  error = 'worker ' || r.worker || CASE WHEN r.attempt >= r.max_attempts
		          THEN ' stopped heartbeating; max attempts reached' ELSE ' stopped heartbeating; requeued' END,
		  finished_at = CASE WHEN r.attempt >= r.max_attempts THEN $1 ELSE NULL END,
		  report_status = CASE WHEN r.attempt >= r.max_attempts THEN 'pending' ELSE r.report_status END,
		  attempt = CASE WHEN r.attempt >= r.max_attempts THEN r.attempt ELSE r.attempt + 1 END,
		  worker = CASE WHEN r.attempt >= r.max_attempts THEN r.worker ELSE '' END,
		  started_at = CASE WHEN r.attempt >= r.max_attempts THEN r.started_at ELSE NULL END,
		  preferred_worker = '', lease_token = '', lease_expires_at = NULL
		FROM exp WHERE r.id = exp.id RETURNING r.status`, now)
	if err != nil {
		return 0, 0, err
	}
	defer rows.Close()
	rq, ab := 0, 0
	for rows.Next() {
		var st string
		if err := rows.Scan(&st); err != nil {
			return rq, ab, err
		}
		if st == model.RunPending {
			rq++
		} else {
			ab++
		}
	}
	return rq, ab, rows.Err()
}

func (s *Store) AbandonStale(ctx context.Context, t time.Time) (int, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE runs SET status='abandoned', error='not picked up by any worker in time',
		finished_at=now(), report_status='pending' WHERE status='pending' AND scheduled_at < $1`, t)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

func (s *Store) RunStats(ctx context.Context, since time.Time) ([]store.RunStats, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT center, status, count(*) FROM runs WHERE scheduled_at > $1 GROUP BY center, status ORDER BY center, status`, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []store.RunStats
	for rows.Next() {
		var r store.RunStats
		if err := rows.Scan(&r.Center, &r.Status, &r.Count); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) PruneRuns(ctx context.Context, before time.Time) (int, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM runs WHERE finished_at < $1 AND report_status <> 'pending'`, before)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

func (s *Store) PendingReports(ctx context.Context, max int) ([]*model.Run, error) {
	return collectRuns(s.db.QueryContext(ctx, `SELECT `+runCols+` FROM runs WHERE report_status='pending' ORDER BY scheduled_at LIMIT $1`, max))
}

func (s *Store) MarkReported(ctx context.Context, runID, status, errMsg string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE runs SET report_attempts=report_attempts+1, report_error=$3,
		report_status = CASE WHEN $2 <> 'pending' THEN $2 WHEN report_attempts+1 >= 10 THEN 'failed' ELSE 'pending' END
		WHERE id=$1`, runID, status, errMsg)
	return err
}

// ---- leases ----

func (s *Store) AcquireLease(ctx context.Context, role, holder, site string, ttl time.Duration) (*model.Lease, bool, error) {
	var l model.Lease
	err := s.db.QueryRowContext(ctx, `INSERT INTO leases(role,holder,site,epoch,expires_at,updated_at)
		VALUES($1,$2,$3,1, now() + $4 * interval '1 millisecond', now())
		ON CONFLICT(role) DO UPDATE SET
		  epoch = CASE WHEN leases.holder = EXCLUDED.holder THEN leases.epoch ELSE leases.epoch + 1 END,
		  holder = EXCLUDED.holder, site = EXCLUDED.site, expires_at = EXCLUDED.expires_at, updated_at = now()
		WHERE leases.holder = EXCLUDED.holder OR leases.expires_at < now()
		RETURNING role, holder, site, epoch, expires_at, updated_at`, role, holder, site, ttl.Milliseconds()).
		Scan(&l.Role, &l.Holder, &l.Site, &l.Epoch, &l.ExpiresAt, &l.UpdatedAt)
	if err == nil {
		return &l, true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, false, err
	}
	err = s.db.QueryRowContext(ctx, `SELECT role, holder, site, epoch, expires_at, updated_at FROM leases WHERE role=$1`, role).
		Scan(&l.Role, &l.Holder, &l.Site, &l.Epoch, &l.ExpiresAt, &l.UpdatedAt)
	return &l, false, err
}

func (s *Store) ReleaseLease(ctx context.Context, role, holder string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE leases SET expires_at=now() WHERE role=$1 AND holder=$2`, role, holder)
	return err
}

func (s *Store) ListLeases(ctx context.Context) ([]*model.Lease, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT role, holder, site, epoch, expires_at, updated_at FROM leases ORDER BY role`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*model.Lease
	for rows.Next() {
		var l model.Lease
		if err := rows.Scan(&l.Role, &l.Holder, &l.Site, &l.Epoch, &l.ExpiresAt, &l.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, &l)
	}
	return out, rows.Err()
}

// ---- secrets ----

func (s *Store) PutSecret(ctx context.Context, sec *model.Secret) error {
	return s.db.QueryRowContext(ctx, `INSERT INTO secrets(name,description,ciphertext) VALUES($1,$2,$3)
		ON CONFLICT(name) DO UPDATE SET description=EXCLUDED.description, ciphertext=EXCLUDED.ciphertext, updated_at=now()
		RETURNING created_at, updated_at`, sec.Name, sec.Description, sec.Ciphertext).Scan(&sec.CreatedAt, &sec.UpdatedAt)
}

func (s *Store) GetSecret(ctx context.Context, name string) (*model.Secret, error) {
	var sec model.Secret
	err := s.db.QueryRowContext(ctx, `SELECT name,description,ciphertext,created_at,updated_at FROM secrets WHERE name=$1`, name).
		Scan(&sec.Name, &sec.Description, &sec.Ciphertext, &sec.CreatedAt, &sec.UpdatedAt)
	if err != nil {
		return nil, notFound(err)
	}
	return &sec, nil
}

func (s *Store) ListSecrets(ctx context.Context) ([]*model.Secret, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT name,description,created_at,updated_at FROM secrets ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*model.Secret
	for rows.Next() {
		var sec model.Secret
		if err := rows.Scan(&sec.Name, &sec.Description, &sec.CreatedAt, &sec.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, &sec)
	}
	return out, rows.Err()
}

func (s *Store) DeleteSecret(ctx context.Context, name string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM secrets WHERE name=$1`, name)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return store.ErrNotFound
	}
	return nil
}

// ---- resources ----

func (s *Store) UpsertResource(ctx context.Context, r *model.Resource) error {
	spec, _ := json.Marshal(r.Spec)
	var meta any
	if len(r.Meta) > 0 {
		meta = string(r.Meta)
	}
	var started any
	if !r.StartedAt.IsZero() {
		started = r.StartedAt
	}
	return s.db.QueryRowContext(ctx, `INSERT INTO resources(id,component,kind,site,spec,meta,started_at,last_seen)
		VALUES($1,$2,$3,$4,$5::jsonb,$6::jsonb,COALESCE($7::timestamptz, now()),now())
		ON CONFLICT(id) DO UPDATE SET component=EXCLUDED.component, kind=EXCLUDED.kind, site=EXCLUDED.site,
		  spec=EXCLUDED.spec, meta=EXCLUDED.meta, last_seen=now(),
		  started_at=CASE WHEN resources.stopped_at IS NULL THEN resources.started_at ELSE now() END,
		  stopped_at=NULL
		RETURNING started_at, last_seen`, r.ID, r.Component, r.Kind, r.Site, string(spec), meta, started).Scan(&r.StartedAt, &r.LastSeen)
}

func (s *Store) StopResource(ctx context.Context, id string, at time.Time) error {
	res, err := s.db.ExecContext(ctx, `UPDATE resources SET stopped_at=COALESCE(stopped_at,$2) WHERE id=$1`, id, at)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return store.ErrNotFound
	}
	return nil
}

func (s *Store) ListResources(ctx context.Context, includeStopped bool) ([]*model.Resource, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id,component,kind,site,spec,COALESCE(meta,'null'::jsonb),started_at,stopped_at,last_seen
		FROM resources WHERE $1 OR stopped_at IS NULL ORDER BY id`, includeStopped)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*model.Resource
	for rows.Next() {
		var r model.Resource
		var spec, meta []byte
		var stopped sql.NullTime
		if err := rows.Scan(&r.ID, &r.Component, &r.Kind, &r.Site, &spec, &meta, &r.StartedAt, &stopped, &r.LastSeen); err != nil {
			return nil, err
		}
		_ = json.Unmarshal(spec, &r.Spec)
		if string(meta) != "null" {
			r.Meta = json.RawMessage(meta)
		}
		r.StoppedAt = nt(stopped)
		out = append(out, &r)
	}
	return out, rows.Err()
}

// ---- config ----

func (s *Store) GetConfig(ctx context.Context, key string) (string, error) {
	var v string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM app_config WHERE key=$1`, key).Scan(&v)
	return v, notFound(err)
}

func (s *Store) SetConfig(ctx context.Context, key, value string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO app_config(key,value) VALUES($1,$2) ON CONFLICT(key) DO UPDATE SET value=EXCLUDED.value`, key, value)
	return err
}

var _ store.Store = (*Store)(nil)
