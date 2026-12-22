package kvstore

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/synmon-aas/orchestrator/internal/model"
	"github.com/synmon-aas/orchestrator/internal/store"
)

// Item kinds (DynamoDB partition key values, Firestore collections, Cosmos
// partition key values).
const (
	kJob      = "job"
	kJobName  = "jobname" // name -> job id (uniqueness)
	kCenter   = "center"
	kWorker   = "worker" // center/worker
	kSched    = "sched"  // job|center
	kRun      = "run"
	kRunKey   = "runkey"  // job|center|scheduledAt -> run id (idempotent hand-off)
	kPending  = "pending" // center/<ts>/<run id>: hand-off queue
	kActive   = "active"  // <run id>: runs holding a worker lease
	kReport   = "report"  // <ts>/<run id>: reporting outbox
	kLease    = "lease"
	kSecret   = "secret"
	kResource = "resource"
	kConfig   = "config"
)

// Store implements store.Store on a KV backend.
//
// Unlike pgstore, lease expiry is judged with the orchestrator's own clock:
// run the hosts with NTP (every cloud VM / node does by default).
type Store struct {
	kv  KV
	now func() time.Time
}

// New wraps a backend.
func New(kv KV) *Store { return &Store{kv: kv, now: time.Now} }

// SetClock overrides time (tests).
func (s *Store) SetClock(f func() time.Time) { s.now = f }

// Backend returns the backend name.
func (s *Store) Backend() string { return s.kv.Name() }

func newID() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// ts is a fixed-width, lexically sortable UTC timestamp.
func ts(t time.Time) string { return t.UTC().Format("20060102T150405.000000000Z") }

func runKey(job, center string, t time.Time) string {
	return job + "|" + center + "|" + t.UTC().Format(time.RFC3339Nano)
}

func (s *Store) get(ctx context.Context, kind, id string, v any) (string, error) {
	it, err := s.kv.Get(ctx, kind, id)
	if errors.Is(err, ErrNotFound) {
		return "", store.ErrNotFound
	}
	if err != nil {
		return "", err
	}
	return it.Version, json.Unmarshal(it.Value, v)
}

func (s *Store) put(ctx context.Context, kind, id string, v any, c Cond) (string, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return s.kv.Put(ctx, kind, id, b, c)
}

// del deletes, ignoring a missing item.
func (s *Store) del(ctx context.Context, kind, id string) error {
	if err := s.kv.Delete(ctx, kind, id, Cond{}); err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	return nil
}

func list[T any](ctx context.Context, s *Store, kind, prefix string) ([]T, []Item, error) {
	items, err := s.kv.List(ctx, kind, prefix)
	if err != nil {
		return nil, nil, err
	}
	out := make([]T, 0, len(items))
	for _, it := range items {
		var v T
		if err := json.Unmarshal(it.Value, &v); err != nil {
			return nil, nil, fmt.Errorf("%s/%s: %w", kind, it.ID, err)
		}
		out = append(out, v)
	}
	return out, items, nil
}

var errSkip = errors.New("skip")

// update runs a read-modify-write loop with compare-and-swap. fn returns
// errSkip to leave the item unchanged.
func update[T any](ctx context.Context, s *Store, kind, id string, fn func(v *T) error) (*T, error) {
	for attempt := 0; attempt < 20; attempt++ {
		var v T
		ver, err := s.get(ctx, kind, id, &v)
		if err != nil {
			return nil, err
		}
		if err := fn(&v); err != nil {
			return &v, err
		}
		_, err = s.put(ctx, kind, id, &v, Cond{IfVersion: ver})
		if errors.Is(err, ErrCondition) {
			continue
		}
		return &v, err
	}
	return nil, fmt.Errorf("%s/%s: too much contention", kind, id)
}

// ---- records carrying fields that model types hide from JSON ----

type centerRec struct {
	model.Center
	Key  []byte `json:"sharedKeySealed,omitempty"`
	Hash string `json:"keyHash,omitempty"`
}

func (r centerRec) model() *model.Center {
	c := r.Center
	c.SharedKey, c.KeyHash = r.Key, r.Hash
	return &c
}

type runRec struct {
	model.Run
	Token string `json:"leaseToken,omitempty"`
}

func (r runRec) model() *model.Run {
	m := r.Run
	m.LeaseToken = r.Token
	return &m
}

type secretRec struct {
	model.Secret
	Data []byte `json:"ciphertext"`
}

// ---- jobs ----

func (s *Store) CreateJob(ctx context.Context, j *model.Job) error {
	if j.ID == "" {
		j.ID = newID()
	}
	if _, err := s.put(ctx, kJobName, j.ScopedName(), j.ID, Cond{IfAbsent: true}); err != nil {
		if errors.Is(err, ErrCondition) {
			return store.ErrConflict
		}
		return err
	}
	now := s.now().UTC()
	j.Version, j.CreatedAt, j.UpdatedAt = 1, now, now
	if _, err := s.put(ctx, kJob, j.ID, j, Cond{IfAbsent: true}); err != nil {
		_ = s.del(ctx, kJobName, j.ScopedName())
		if errors.Is(err, ErrCondition) {
			return store.ErrConflict
		}
		return err
	}
	return nil
}

func (s *Store) UpdateJob(ctx context.Context, j *model.Job) error {
	var old model.Job
	ver, err := s.get(ctx, kJob, j.ID, &old)
	if err != nil {
		return err
	}
	if j.Version != 0 && j.Version != old.Version {
		return store.ErrConflict
	}
	renamed := old.ScopedName() != j.ScopedName()
	if renamed {
		if _, err := s.put(ctx, kJobName, j.ScopedName(), j.ID, Cond{IfAbsent: true}); err != nil {
			if errors.Is(err, ErrCondition) {
				var owner string
				if _, gerr := s.get(ctx, kJobName, j.ScopedName(), &owner); gerr != nil || owner != j.ID {
					return store.ErrConflict
				}
			} else {
				return err
			}
		}
	}
	j.Version, j.CreatedAt, j.UpdatedAt = old.Version+1, old.CreatedAt, s.now().UTC()
	if _, err := s.put(ctx, kJob, j.ID, j, Cond{IfVersion: ver}); err != nil {
		if renamed {
			_ = s.del(ctx, kJobName, j.ScopedName())
		}
		if errors.Is(err, ErrCondition) {
			return store.ErrConflict
		}
		return err
	}
	if renamed {
		_ = s.del(ctx, kJobName, old.ScopedName())
	}
	return nil
}

func (s *Store) DeleteJob(ctx context.Context, id string) error {
	var j model.Job
	if _, err := s.get(ctx, kJob, id, &j); err != nil {
		return err
	}
	if err := s.del(ctx, kJob, id); err != nil {
		return err
	}
	_ = s.del(ctx, kJobName, j.ScopedName())
	_ = s.DeleteScheduleStates(ctx, id)
	_, items, err := list[string](ctx, s, kPending, "")
	if err != nil {
		return err
	}
	for _, it := range items {
		runID := it.ID[strings.LastIndex(it.ID, "/")+1:]
		_, err := update(ctx, s, kRun, runID, func(r *runRec) error {
			if r.JobID != id || r.Status != model.RunPending {
				return errSkip
			}
			r.Status, r.Error = model.RunAbandoned, "job deleted"
			return nil
		})
		if err == nil {
			_ = s.del(ctx, kPending, it.ID)
		}
	}
	return nil
}

func (s *Store) GetJob(ctx context.Context, id string) (*model.Job, error) {
	var j model.Job
	if _, err := s.get(ctx, kJob, id, &j); err == nil {
		return &j, nil
	} else if !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	var realID string
	if _, err := s.get(ctx, kJobName, id, &realID); err != nil {
		return nil, err
	}
	if _, err := s.get(ctx, kJob, realID, &j); err != nil {
		return nil, err
	}
	return &j, nil
}

func (s *Store) ListJobs(ctx context.Context) ([]*model.Job, error) {
	js, _, err := list[model.Job](ctx, s, kJob, "")
	if err != nil {
		return nil, err
	}
	out := make([]*model.Job, len(js))
	for i := range js {
		out[i] = &js[i]
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Name < out[b].Name })
	return out, nil
}

// ---- centers & workers ----

func (s *Store) UpsertCenter(ctx context.Context, c *model.Center) error {
	for attempt := 0; attempt < 20; attempt++ {
		var old centerRec
		ver, err := s.get(ctx, kCenter, c.Name, &old)
		cond := Cond{IfAbsent: true}
		switch {
		case err == nil:
			cond = Cond{IfVersion: ver}
			c.CreatedAt = old.CreatedAt
			if len(c.SharedKey) == 0 {
				c.SharedKey, c.KeyHash = old.Key, old.Hash
			}
		case errors.Is(err, store.ErrNotFound):
			c.CreatedAt = s.now().UTC()
		default:
			return err
		}
		_, err = s.put(ctx, kCenter, c.Name, centerRec{Center: *c, Key: c.SharedKey, Hash: c.KeyHash}, cond)
		if errors.Is(err, ErrCondition) {
			continue
		}
		return err
	}
	return fmt.Errorf("center %s: too much contention", c.Name)
}

func (s *Store) GetCenter(ctx context.Context, name string) (*model.Center, error) {
	var r centerRec
	if _, err := s.get(ctx, kCenter, name, &r); err != nil {
		return nil, err
	}
	return r.model(), nil
}

func (s *Store) ListCenters(ctx context.Context) ([]*model.Center, error) {
	rs, _, err := list[centerRec](ctx, s, kCenter, "")
	if err != nil {
		return nil, err
	}
	out := make([]*model.Center, 0, len(rs))
	for _, r := range rs {
		c := r.model()
		c.SharedKey = nil // listing never needs key material
		out = append(out, c)
	}
	return out, nil
}

func (s *Store) DeleteCenter(ctx context.Context, name string) error {
	err := s.kv.Delete(ctx, kCenter, name, Cond{})
	if errors.Is(err, ErrNotFound) {
		return store.ErrNotFound
	}
	return err
}

func (s *Store) UpsertWorker(ctx context.Context, w *model.Worker) error {
	id := w.Center + "/" + w.ID
	var old model.Worker
	if _, err := s.get(ctx, kWorker, id, &old); err == nil {
		w.FirstSeen = old.FirstSeen
	} else {
		w.FirstSeen = s.now().UTC()
	}
	_, err := s.put(ctx, kWorker, id, w, Cond{})
	return err
}

func (s *Store) ListWorkers(ctx context.Context, center string) ([]*model.Worker, error) {
	prefix := ""
	if center != "" {
		prefix = center + "/"
	}
	ws, _, err := list[model.Worker](ctx, s, kWorker, prefix)
	if err != nil {
		return nil, err
	}
	var out []*model.Worker
	for i := range ws {
		out = append(out, &ws[i])
	}
	return out, nil
}

func (s *Store) DeleteWorkersSeenBefore(ctx context.Context, t time.Time) (int, error) {
	ws, items, err := list[model.Worker](ctx, s, kWorker, "")
	if err != nil {
		return 0, err
	}
	n := 0
	for i, w := range ws {
		if w.LastSeen.Before(t) && s.del(ctx, kWorker, items[i].ID) == nil {
			n++
		}
	}
	return n, nil
}

// ---- schedule ----

func (s *Store) GetScheduleStates(ctx context.Context) ([]model.ScheduleState, error) {
	out, _, err := list[model.ScheduleState](ctx, s, kSched, "")
	return out, err
}

func (s *Store) SetScheduleState(ctx context.Context, st model.ScheduleState) error {
	_, err := s.put(ctx, kSched, st.JobID+"|"+st.Center, st, Cond{})
	return err
}

func (s *Store) DeleteScheduleStates(ctx context.Context, jobID string) error {
	items, err := s.kv.List(ctx, kSched, jobID+"|")
	if err != nil {
		return err
	}
	for _, it := range items {
		if err := s.del(ctx, kSched, it.ID); err != nil {
			return err
		}
	}
	return nil
}

// ---- runs ----

func pendingID(r *model.Run) string { return r.Center + "/" + ts(r.ScheduledAt) + "/" + r.ID }
func reportID(r *model.Run) string  { return ts(r.ScheduledAt) + "/" + r.ID }

func (s *Store) CreateRun(ctx context.Context, r *model.Run) (bool, error) {
	k := runKey(r.JobID, r.Center, r.ScheduledAt)
	var existing string
	if _, err := s.get(ctx, kRunKey, k, &existing); err == nil {
		r.ID = existing
		return false, nil
	}
	if r.ID == "" {
		r.ID = newID()
	}
	if r.Status == "" {
		r.Status = model.RunPending
	}
	if r.Attempt == 0 {
		r.Attempt = 1
	}
	r.HandedAt = s.now().UTC()
	// The run is written before its idempotency key so a crash in between
	// never leaves a key pointing at nothing; a losing duplicate is removed.
	if _, err := s.put(ctx, kRun, r.ID, runRec{Run: *r}, Cond{IfAbsent: true}); err != nil {
		return false, err
	}
	if _, err := s.put(ctx, kRunKey, k, r.ID, Cond{IfAbsent: true}); err != nil {
		_ = s.del(ctx, kRun, r.ID)
		if errors.Is(err, ErrCondition) {
			if _, gerr := s.get(ctx, kRunKey, k, &existing); gerr == nil {
				r.ID = existing
			}
			return false, nil
		}
		return false, err
	}
	if r.Status == model.RunPending {
		if _, err := s.put(ctx, kPending, pendingID(r), r.ID, Cond{}); err != nil {
			return true, err
		}
	}
	return true, nil
}

func (s *Store) GetRun(ctx context.Context, id string) (*model.Run, error) {
	var r runRec
	if _, err := s.get(ctx, kRun, id, &r); err != nil {
		return nil, err
	}
	return r.model(), nil
}

func (s *Store) allRuns(ctx context.Context) ([]runRec, error) {
	rs, _, err := list[runRec](ctx, s, kRun, "")
	return rs, err
}

func (s *Store) ListRuns(ctx context.Context, f store.RunFilter) ([]*model.Run, error) {
	rs, err := s.allRuns(ctx)
	if err != nil {
		return nil, err
	}
	var out []*model.Run
	for _, r := range rs {
		if (f.JobID == "" || r.JobID == f.JobID) && (f.Center == "" || r.Center == f.Center) && (f.Status == "" || r.Status == f.Status) {
			m := r.Run
			out = append(out, &m)
		}
	}
	sort.Slice(out, func(a, b int) bool { return out[a].ScheduledAt.After(out[b].ScheduledAt) })
	if f.Limit > 0 && len(out) > f.Limit {
		out = out[:f.Limit]
	}
	return out, nil
}

func contains(xs []string, s string) bool {
	if len(xs) == 0 {
		return true
	}
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}

func (s *Store) ClaimRuns(ctx context.Context, center, worker string, kinds []string, dueBefore time.Time, max int, leaseUntil time.Time, preferGraceBefore time.Time) ([]*model.Run, error) {
	items, err := s.kv.List(ctx, kPending, center+"/")
	if err != nil {
		return nil, err
	}
	due := ts(dueBefore)
	var out []*model.Run
	for _, it := range items {
		if len(out) >= max {
			break
		}
		parts := strings.Split(it.ID, "/")
		if len(parts) < 3 {
			continue
		}
		if parts[len(parts)-2] >= due {
			break // sorted by scheduled time
		}
		runID := parts[len(parts)-1]
		token := newID()
		r, err := update(ctx, s, kRun, runID, func(r *runRec) error {
			if r.Status != model.RunPending {
				return errSkip
			}
			if !contains(kinds, r.JobType) {
				return errSkip
			}
			if r.PreferredWorker != "" && r.PreferredWorker != worker && !r.ScheduledAt.Before(preferGraceBefore) {
				return errSkip
			}
			lu := leaseUntil.UTC()
			r.Status, r.Worker, r.Token, r.LeaseExpiresAt = model.RunAssigned, worker, token, &lu
			return nil
		})
		switch {
		case errors.Is(err, store.ErrNotFound):
			_ = s.del(ctx, kPending, it.ID)
			continue
		case errors.Is(err, errSkip):
			if r != nil && r.Status != model.RunPending {
				_ = s.del(ctx, kPending, it.ID) // stale index entry
			}
			continue
		case err != nil:
			return out, err
		}
		_ = s.del(ctx, kPending, it.ID)
		_, _ = s.put(ctx, kActive, runID, runID, Cond{})
		out = append(out, r.model())
	}
	return out, nil
}

func (s *Store) SetPreferredWorker(ctx context.Context, runID, worker string) error {
	_, err := update(ctx, s, kRun, runID, func(r *runRec) error {
		if r.Status != model.RunPending {
			return errSkip
		}
		r.PreferredWorker = worker
		return nil
	})
	if errors.Is(err, errSkip) {
		return nil
	}
	return err
}

var errStale = store.ErrStaleLease

func (s *Store) Heartbeat(ctx context.Context, runID, token string, running bool, leaseUntil time.Time) error {
	_, err := update(ctx, s, kRun, runID, func(r *runRec) error {
		if r.Token != token || (r.Status != model.RunAssigned && r.Status != model.RunRunning) {
			return errStale
		}
		lu := leaseUntil.UTC()
		r.LeaseExpiresAt = &lu
		if running && r.Status == model.RunAssigned {
			now := s.now().UTC()
			r.Status, r.StartedAt = model.RunRunning, &now
		}
		return nil
	})
	return err
}

func (s *Store) CompleteRun(ctx context.Context, runID, token, status string, result []byte, errMsg string) error {
	r, err := update(ctx, s, kRun, runID, func(r *runRec) error {
		if r.Token != token || (r.Status != model.RunAssigned && r.Status != model.RunRunning) {
			return errStale
		}
		now := s.now().UTC()
		r.Status, r.Result, r.Error, r.FinishedAt = status, json.RawMessage(result), errMsg, &now
		if r.StartedAt == nil {
			r.StartedAt = &now
		}
		r.LeaseExpiresAt, r.Token = nil, ""
		r.ReportStatus = model.ReportPending
		return nil
	})
	if err != nil {
		return err
	}
	_, _ = s.put(ctx, kReport, reportID(&r.Run), runID, Cond{})
	_ = s.del(ctx, kActive, runID)
	return nil
}

func (s *Store) RequeueExpired(ctx context.Context, now time.Time) (int, int, error) {
	items, err := s.kv.List(ctx, kActive, "")
	if err != nil {
		return 0, 0, err
	}
	rq, ab := 0, 0
	for _, it := range items {
		var result string
		r, err := update(ctx, s, kRun, it.ID, func(r *runRec) error {
			if r.Status != model.RunAssigned && r.Status != model.RunRunning {
				result = "gone"
				return errSkip
			}
			if r.LeaseExpiresAt == nil || r.LeaseExpiresAt.After(now) {
				result = ""
				return errSkip
			}
			if r.Attempt >= r.MaxAttempts {
				t := now.UTC()
				r.Status, r.Error, r.FinishedAt = model.RunAbandoned, "worker "+r.Worker+" stopped heartbeating; max attempts reached", &t
				r.ReportStatus = model.ReportPending
				result = "abandoned"
			} else {
				r.Status, r.Attempt, r.Error = model.RunPending, r.Attempt+1, "worker "+r.Worker+" stopped heartbeating; requeued"
				r.Worker, r.PreferredWorker, r.StartedAt = "", "", nil
				result = "requeued"
			}
			r.LeaseExpiresAt, r.Token = nil, ""
			return nil
		})
		if errors.Is(err, store.ErrNotFound) || (errors.Is(err, errSkip) && result == "gone") {
			_ = s.del(ctx, kActive, it.ID)
			continue
		}
		if err != nil {
			continue
		}
		switch result {
		case "requeued":
			_, _ = s.put(ctx, kPending, pendingID(&r.Run), r.ID, Cond{})
			rq++
		case "abandoned":
			_, _ = s.put(ctx, kReport, reportID(&r.Run), r.ID, Cond{})
			ab++
		}
		_ = s.del(ctx, kActive, it.ID)
	}
	return rq, ab, nil
}

// AbandonStale scans all runs (not just the pending index) so a run whose
// index entry was lost to a crash is still cleaned up.
func (s *Store) AbandonStale(ctx context.Context, t time.Time) (int, error) {
	rs, err := s.allRuns(ctx)
	if err != nil {
		return 0, err
	}
	n := 0
	now := s.now().UTC()
	for _, cand := range rs {
		if cand.Status != model.RunPending || !cand.ScheduledAt.Before(t) {
			continue
		}
		r, err := update(ctx, s, kRun, cand.ID, func(r *runRec) error {
			if r.Status != model.RunPending || !r.ScheduledAt.Before(t) {
				return errSkip
			}
			r.Status, r.Error, r.FinishedAt = model.RunAbandoned, "not picked up by any worker in time", &now
			r.ReportStatus = model.ReportPending
			return nil
		})
		if err != nil {
			continue
		}
		_ = s.del(ctx, kPending, pendingID(&r.Run))
		_, _ = s.put(ctx, kReport, reportID(&r.Run), r.ID, Cond{})
		n++
	}
	return n, nil
}

func (s *Store) RunStats(ctx context.Context, since time.Time) ([]store.RunStats, error) {
	rs, err := s.allRuns(ctx)
	if err != nil {
		return nil, err
	}
	agg := map[[2]string]int{}
	for _, r := range rs {
		if r.ScheduledAt.After(since) {
			agg[[2]string{r.Center, r.Status}]++
		}
	}
	var out []store.RunStats
	for k, v := range agg {
		out = append(out, store.RunStats{Center: k[0], Status: k[1], Count: v})
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Center+out[a].Status < out[b].Center+out[b].Status })
	return out, nil
}

func (s *Store) PruneRuns(ctx context.Context, before time.Time) (int, error) {
	rs, err := s.allRuns(ctx)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, r := range rs {
		if r.FinishedAt != nil && r.FinishedAt.Before(before) && r.ReportStatus != model.ReportPending {
			if s.del(ctx, kRun, r.ID) == nil {
				_ = s.del(ctx, kRunKey, runKey(r.JobID, r.Center, r.ScheduledAt))
				n++
			}
		}
	}
	return n, nil
}

func (s *Store) PendingReports(ctx context.Context, max int) ([]*model.Run, error) {
	items, err := s.kv.List(ctx, kReport, "")
	if err != nil {
		return nil, err
	}
	var out []*model.Run
	for _, it := range items {
		if len(out) >= max {
			break
		}
		runID := it.ID[strings.LastIndex(it.ID, "/")+1:]
		var r runRec
		if _, err := s.get(ctx, kRun, runID, &r); err != nil || r.ReportStatus != model.ReportPending {
			_ = s.del(ctx, kReport, it.ID)
			continue
		}
		m := r.Run
		out = append(out, &m)
	}
	return out, nil
}

func (s *Store) MarkReported(ctx context.Context, runID, status, errMsg string) error {
	r, err := update(ctx, s, kRun, runID, func(r *runRec) error {
		r.ReportAttempts++
		r.ReportError = errMsg
		if status != model.ReportPending || r.ReportAttempts >= 10 {
			st := status
			if st == model.ReportPending {
				st = model.ReportFailed
			}
			r.ReportStatus = st
		}
		return nil
	})
	if err != nil {
		return err
	}
	if r.ReportStatus != model.ReportPending {
		_ = s.del(ctx, kReport, reportID(&r.Run))
	}
	return nil
}

// ---- leases ----

func (s *Store) AcquireLease(ctx context.Context, role, holder, site string, ttl time.Duration) (*model.Lease, bool, error) {
	for attempt := 0; attempt < 20; attempt++ {
		now := s.now().UTC()
		var l model.Lease
		ver, err := s.get(ctx, kLease, role, &l)
		cond := Cond{IfVersion: ver}
		switch {
		case errors.Is(err, store.ErrNotFound):
			l = model.Lease{Role: role}
			cond = Cond{IfAbsent: true}
		case err != nil:
			return nil, false, err
		case l.Holder != holder && l.ExpiresAt.After(now):
			return &l, false, nil
		}
		if l.Holder != holder {
			l.Epoch++
		}
		l.Holder, l.Site, l.ExpiresAt, l.UpdatedAt = holder, site, now.Add(ttl), now
		_, err = s.put(ctx, kLease, role, l, cond)
		if errors.Is(err, ErrCondition) {
			continue
		}
		if err != nil {
			return nil, false, err
		}
		return &l, true, nil
	}
	return nil, false, fmt.Errorf("lease %s: too much contention", role)
}

func (s *Store) ReleaseLease(ctx context.Context, role, holder string) error {
	_, err := update(ctx, s, kLease, role, func(l *model.Lease) error {
		if l.Holder != holder {
			return errSkip
		}
		l.ExpiresAt = s.now().UTC()
		return nil
	})
	if errors.Is(err, errSkip) || errors.Is(err, store.ErrNotFound) {
		return nil
	}
	return err
}

func (s *Store) ListLeases(ctx context.Context) ([]*model.Lease, error) {
	ls, _, err := list[model.Lease](ctx, s, kLease, "")
	if err != nil {
		return nil, err
	}
	out := make([]*model.Lease, len(ls))
	for i := range ls {
		out[i] = &ls[i]
	}
	return out, nil
}

// ---- secrets ----

func (s *Store) PutSecret(ctx context.Context, sec *model.Secret) error {
	now := s.now().UTC()
	var old secretRec
	if _, err := s.get(ctx, kSecret, sec.Name, &old); err == nil {
		sec.CreatedAt = old.CreatedAt
	} else {
		sec.CreatedAt = now
	}
	sec.UpdatedAt = now
	_, err := s.put(ctx, kSecret, sec.Name, secretRec{Secret: *sec, Data: sec.Ciphertext}, Cond{})
	return err
}

func (s *Store) GetSecret(ctx context.Context, name string) (*model.Secret, error) {
	var r secretRec
	if _, err := s.get(ctx, kSecret, name, &r); err != nil {
		return nil, err
	}
	m := r.Secret
	m.Ciphertext = r.Data
	return &m, nil
}

func (s *Store) ListSecrets(ctx context.Context) ([]*model.Secret, error) {
	rs, _, err := list[secretRec](ctx, s, kSecret, "")
	if err != nil {
		return nil, err
	}
	out := make([]*model.Secret, 0, len(rs))
	for _, r := range rs {
		m := r.Secret
		out = append(out, &m)
	}
	return out, nil
}

func (s *Store) DeleteSecret(ctx context.Context, name string) error {
	err := s.kv.Delete(ctx, kSecret, name, Cond{})
	if errors.Is(err, ErrNotFound) {
		return store.ErrNotFound
	}
	return err
}

// ---- resources ----

func (s *Store) UpsertResource(ctx context.Context, r *model.Resource) error {
	now := s.now().UTC()
	var old model.Resource
	if _, err := s.get(ctx, kResource, r.ID, &old); err == nil && old.StoppedAt == nil {
		r.StartedAt = old.StartedAt
	} else if r.StartedAt.IsZero() {
		r.StartedAt = now
	}
	r.LastSeen, r.StoppedAt = now, nil
	_, err := s.put(ctx, kResource, r.ID, r, Cond{})
	return err
}

func (s *Store) StopResource(ctx context.Context, id string, at time.Time) error {
	_, err := update(ctx, s, kResource, id, func(r *model.Resource) error {
		if r.StoppedAt != nil {
			return errSkip
		}
		t := at.UTC()
		r.StoppedAt = &t
		return nil
	})
	if errors.Is(err, errSkip) {
		return nil
	}
	return err
}

func (s *Store) ListResources(ctx context.Context, includeStopped bool) ([]*model.Resource, error) {
	rs, _, err := list[model.Resource](ctx, s, kResource, "")
	if err != nil {
		return nil, err
	}
	var out []*model.Resource
	for i := range rs {
		if includeStopped || rs[i].StoppedAt == nil {
			out = append(out, &rs[i])
		}
	}
	return out, nil
}

// ---- config ----

func (s *Store) GetConfig(ctx context.Context, key string) (string, error) {
	var v string
	_, err := s.get(ctx, kConfig, key, &v)
	return v, err
}

func (s *Store) SetConfig(ctx context.Context, key, value string) error {
	_, err := s.put(ctx, kConfig, key, value, Cond{})
	return err
}

func (s *Store) Ping(ctx context.Context) error { return s.kv.Ping(ctx) }
func (s *Store) Close() error                   { return nil }

var _ store.Store = (*Store)(nil)
