// Package memstore is an in-process Store for tests and single-process dev
// mode. If a snapshot path is given, state is written to a JSON file after
// every change and loaded on start, so a restart resumes where it stopped.
package memstore

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"os"
	"sort"
	"sync"
	"time"

	"github.com/synmon-aas/orchestrator/internal/model"
	"github.com/synmon-aas/orchestrator/internal/store"
)

type state struct {
	Jobs      map[string]*model.Job          `json:"jobs"`
	Centers   map[string]*model.Center       `json:"centers"`
	Workers   map[string]*model.Worker       `json:"workers"`
	Schedule  map[string]model.ScheduleState `json:"schedule"`
	Runs      map[string]*model.Run          `json:"runs"`
	RunKeys   map[string]string              `json:"runKeys"`
	Leases    map[string]*model.Lease        `json:"leases"`
	Secrets   map[string]*model.Secret       `json:"secrets"`
	Resources map[string]*model.Resource     `json:"resources"`
	Config    map[string]string              `json:"config"`
	// unexported fields of Center/Secret need explicit persistence
	CenterKeys map[string][]byte `json:"centerKeys"`
	SecretData map[string][]byte `json:"secretData"`
	LeaseToks  map[string]string `json:"leaseTokens"`
}

// Store is the in-memory implementation.
type Store struct {
	mu   sync.Mutex
	s    state
	path string
	now  func() time.Time
}

// New creates a store. path may be empty for no persistence.
func New(path string) (*Store, error) {
	m := &Store{path: path, now: time.Now}
	m.s = state{
		Jobs: map[string]*model.Job{}, Centers: map[string]*model.Center{}, Workers: map[string]*model.Worker{},
		Schedule: map[string]model.ScheduleState{}, Runs: map[string]*model.Run{}, RunKeys: map[string]string{},
		Leases: map[string]*model.Lease{}, Secrets: map[string]*model.Secret{}, Resources: map[string]*model.Resource{},
		Config: map[string]string{}, CenterKeys: map[string][]byte{}, SecretData: map[string][]byte{}, LeaseToks: map[string]string{},
	}
	if path != "" {
		if b, err := os.ReadFile(path); err == nil {
			if err := json.Unmarshal(b, &m.s); err != nil {
				return nil, err
			}
			for n, c := range m.s.Centers {
				c.SharedKey = m.s.CenterKeys[n]
			}
			for n, s := range m.s.Secrets {
				s.Ciphertext = m.s.SecretData[n]
			}
			for id, r := range m.s.Runs {
				r.LeaseToken = m.s.LeaseToks[id]
			}
		} else if !os.IsNotExist(err) {
			return nil, err
		}
	}
	return m, nil
}

// SetClock overrides time (tests).
func (m *Store) SetClock(f func() time.Time) { m.now = f }

func (m *Store) persist() {
	if m.path == "" {
		return
	}
	for n, c := range m.s.Centers {
		m.s.CenterKeys[n] = c.SharedKey
	}
	for n, s := range m.s.Secrets {
		m.s.SecretData[n] = s.Ciphertext
	}
	m.s.LeaseToks = map[string]string{}
	for id, r := range m.s.Runs {
		if r.LeaseToken != "" {
			m.s.LeaseToks[id] = r.LeaseToken
		}
	}
	b, err := json.Marshal(m.s)
	if err != nil {
		return
	}
	tmp := m.path + ".tmp"
	if os.WriteFile(tmp, b, 0o600) == nil {
		_ = os.Rename(tmp, m.path)
	}
}

func clone[T any](v *T) *T {
	b, _ := json.Marshal(v)
	out := new(T)
	_ = json.Unmarshal(b, out)
	return out
}

func newID() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func runKey(job, center string, t time.Time) string {
	return job + "|" + center + "|" + t.UTC().Format(time.RFC3339Nano)
}

// ---- jobs ----

func (m *Store) CreateJob(_ context.Context, j *model.Job) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, x := range m.s.Jobs {
		if x.ScopedName() == j.ScopedName() {
			return store.ErrConflict
		}
	}
	if j.ID == "" {
		j.ID = newID()
	}
	now := m.now().UTC()
	j.Version, j.CreatedAt, j.UpdatedAt = 1, now, now
	m.s.Jobs[j.ID] = clone(j)
	m.persist()
	return nil
}

func (m *Store) UpdateJob(_ context.Context, j *model.Job) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	old, ok := m.s.Jobs[j.ID]
	if !ok {
		return store.ErrNotFound
	}
	if j.Version != 0 && j.Version != old.Version {
		return store.ErrConflict
	}
	for _, x := range m.s.Jobs {
		if x.ScopedName() == j.ScopedName() && x.ID != j.ID {
			return store.ErrConflict
		}
	}
	j.Version = old.Version + 1
	j.CreatedAt = old.CreatedAt
	j.UpdatedAt = m.now().UTC()
	m.s.Jobs[j.ID] = clone(j)
	m.persist()
	return nil
}

func (m *Store) DeleteJob(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.s.Jobs[id]; !ok {
		return store.ErrNotFound
	}
	delete(m.s.Jobs, id)
	for k, s := range m.s.Schedule {
		if s.JobID == id {
			delete(m.s.Schedule, k)
		}
	}
	for _, r := range m.s.Runs {
		if r.JobID == id && r.Status == model.RunPending {
			r.Status = model.RunAbandoned
			r.Error = "job deleted"
		}
	}
	m.persist()
	return nil
}

func (m *Store) GetJob(_ context.Context, id string) (*model.Job, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	j, ok := m.s.Jobs[id]
	if !ok {
		for _, x := range m.s.Jobs {
			if x.ScopedName() == id {
				return clone(x), nil
			}
		}
		return nil, store.ErrNotFound
	}
	return clone(j), nil
}

func (m *Store) ListJobs(_ context.Context) ([]*model.Job, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]*model.Job, 0, len(m.s.Jobs))
	for _, j := range m.s.Jobs {
		out = append(out, clone(j))
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Name < out[b].Name })
	return out, nil
}

// ---- centers & workers ----

func (m *Store) UpsertCenter(_ context.Context, c *model.Center) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if old, ok := m.s.Centers[c.Name]; ok {
		c.CreatedAt = old.CreatedAt
		if len(c.SharedKey) == 0 {
			c.SharedKey, c.KeyHash = old.SharedKey, old.KeyHash
		}
	} else {
		c.CreatedAt = m.now().UTC()
	}
	cc := clone(c)
	cc.SharedKey, cc.KeyHash = c.SharedKey, c.KeyHash
	m.s.Centers[c.Name] = cc
	m.persist()
	return nil
}

func (m *Store) GetCenter(_ context.Context, name string) (*model.Center, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.s.Centers[name]
	if !ok {
		return nil, store.ErrNotFound
	}
	cc := clone(c)
	cc.SharedKey, cc.KeyHash = c.SharedKey, c.KeyHash
	return cc, nil
}

func (m *Store) ListCenters(_ context.Context) ([]*model.Center, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []*model.Center
	for _, c := range m.s.Centers {
		cc := clone(c)
		cc.KeyHash = c.KeyHash
		out = append(out, cc)
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Name < out[b].Name })
	return out, nil
}

func (m *Store) DeleteCenter(_ context.Context, name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.s.Centers[name]; !ok {
		return store.ErrNotFound
	}
	delete(m.s.Centers, name)
	delete(m.s.CenterKeys, name)
	m.persist()
	return nil
}

func (m *Store) UpsertWorker(_ context.Context, w *model.Worker) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := w.Center + "/" + w.ID
	if old, ok := m.s.Workers[k]; ok {
		w.FirstSeen = old.FirstSeen
	} else {
		w.FirstSeen = m.now().UTC()
	}
	m.s.Workers[k] = clone(w)
	// workers are high-churn heartbeat data; not snapshotted on every poll
	return nil
}

func (m *Store) ListWorkers(_ context.Context, center string) ([]*model.Worker, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []*model.Worker
	for _, w := range m.s.Workers {
		if center == "" || w.Center == center {
			out = append(out, clone(w))
		}
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Center+out[a].ID < out[b].Center+out[b].ID })
	return out, nil
}

func (m *Store) DeleteWorkersSeenBefore(_ context.Context, t time.Time) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for k, w := range m.s.Workers {
		if w.LastSeen.Before(t) {
			delete(m.s.Workers, k)
			n++
		}
	}
	return n, nil
}

// ---- schedule ----

func (m *Store) GetScheduleStates(_ context.Context) ([]model.ScheduleState, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]model.ScheduleState, 0, len(m.s.Schedule))
	for _, s := range m.s.Schedule {
		out = append(out, s)
	}
	return out, nil
}

func (m *Store) SetScheduleState(_ context.Context, s model.ScheduleState) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.s.Schedule[s.JobID+"|"+s.Center] = s
	m.persist()
	return nil
}

func (m *Store) DeleteScheduleStates(_ context.Context, jobID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for k, s := range m.s.Schedule {
		if s.JobID == jobID {
			delete(m.s.Schedule, k)
		}
	}
	m.persist()
	return nil
}

// ---- runs ----

func (m *Store) CreateRun(_ context.Context, r *model.Run) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := runKey(r.JobID, r.Center, r.ScheduledAt)
	if id, ok := m.s.RunKeys[k]; ok {
		r.ID = id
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
	r.HandedAt = m.now().UTC()
	m.s.Runs[r.ID] = clone(r)
	m.s.RunKeys[k] = r.ID
	m.persist()
	return true, nil
}

func (m *Store) getRun(id string) *model.Run {
	r := m.s.Runs[id]
	if r == nil {
		return nil
	}
	c := clone(r)
	c.LeaseToken = r.LeaseToken
	return c
}

func (m *Store) GetRun(_ context.Context, id string) (*model.Run, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.getRun(id)
	if r == nil {
		return nil, store.ErrNotFound
	}
	return r, nil
}

func (m *Store) ListRuns(_ context.Context, f store.RunFilter) ([]*model.Run, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []*model.Run
	for _, r := range m.s.Runs {
		if (f.JobID == "" || r.JobID == f.JobID) && (f.Center == "" || r.Center == f.Center) && (f.Status == "" || r.Status == f.Status) {
			out = append(out, clone(r))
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

func (m *Store) ClaimRuns(_ context.Context, center, worker string, kinds []string, dueBefore time.Time, max int, leaseUntil time.Time, preferGraceBefore time.Time) ([]*model.Run, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var cand []*model.Run
	for _, r := range m.s.Runs {
		if r.Status != model.RunPending || r.Center != center || !r.ScheduledAt.Before(dueBefore) || !contains(kinds, r.JobType) {
			continue
		}
		if r.PreferredWorker != "" && r.PreferredWorker != worker && !r.ScheduledAt.Before(preferGraceBefore) {
			continue
		}
		cand = append(cand, r)
	}
	sort.Slice(cand, func(a, b int) bool { return cand[a].ScheduledAt.Before(cand[b].ScheduledAt) })
	var out []*model.Run
	for _, r := range cand {
		if len(out) >= max {
			break
		}
		lu := leaseUntil.UTC()
		r.Status, r.Worker, r.LeaseToken, r.LeaseExpiresAt = model.RunAssigned, worker, newID(), &lu
		c := clone(r)
		c.LeaseToken = r.LeaseToken
		out = append(out, c)
	}
	if len(out) > 0 {
		m.persist()
	}
	return out, nil
}

func (m *Store) SetPreferredWorker(_ context.Context, runID, worker string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.s.Runs[runID]
	if !ok {
		return store.ErrNotFound
	}
	if r.Status == model.RunPending {
		r.PreferredWorker = worker
	}
	return nil
}

func (m *Store) Heartbeat(_ context.Context, runID, token string, running bool, leaseUntil time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.s.Runs[runID]
	if !ok {
		return store.ErrNotFound
	}
	if r.LeaseToken != token || (r.Status != model.RunAssigned && r.Status != model.RunRunning) {
		return store.ErrStaleLease
	}
	lu := leaseUntil.UTC()
	r.LeaseExpiresAt = &lu
	if running && r.Status == model.RunAssigned {
		now := m.now().UTC()
		r.Status, r.StartedAt = model.RunRunning, &now
	}
	return nil
}

func (m *Store) CompleteRun(_ context.Context, runID, token, status string, result []byte, errMsg string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.s.Runs[runID]
	if !ok {
		return store.ErrNotFound
	}
	if r.LeaseToken != token || (r.Status != model.RunAssigned && r.Status != model.RunRunning) {
		return store.ErrStaleLease
	}
	now := m.now().UTC()
	r.Status, r.Result, r.Error, r.FinishedAt = status, json.RawMessage(result), errMsg, &now
	if r.StartedAt == nil {
		r.StartedAt = &now
	}
	r.LeaseExpiresAt, r.LeaseToken = nil, ""
	r.ReportStatus = model.ReportPending
	m.persist()
	return nil
}

func (m *Store) RequeueExpired(_ context.Context, now time.Time) (int, int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rq, ab := 0, 0
	for _, r := range m.s.Runs {
		if (r.Status != model.RunAssigned && r.Status != model.RunRunning) || r.LeaseExpiresAt == nil || r.LeaseExpiresAt.After(now) {
			continue
		}
		if r.Attempt >= r.MaxAttempts {
			t := now.UTC()
			r.Status, r.Error, r.FinishedAt = model.RunAbandoned, "worker "+r.Worker+" stopped heartbeating; max attempts reached", &t
			r.ReportStatus = model.ReportPending
			ab++
		} else {
			r.Status, r.Attempt, r.Error = model.RunPending, r.Attempt+1, "worker "+r.Worker+" stopped heartbeating; requeued"
			r.Worker, r.PreferredWorker, r.StartedAt = "", "", nil
			rq++
		}
		r.LeaseExpiresAt, r.LeaseToken = nil, ""
	}
	if rq+ab > 0 {
		m.persist()
	}
	return rq, ab, nil
}

func (m *Store) AbandonStale(_ context.Context, t time.Time) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	now := m.now().UTC()
	for _, r := range m.s.Runs {
		if r.Status == model.RunPending && r.ScheduledAt.Before(t) {
			r.Status, r.Error, r.FinishedAt = model.RunAbandoned, "not picked up by any worker in time", &now
			r.ReportStatus = model.ReportPending
			n++
		}
	}
	if n > 0 {
		m.persist()
	}
	return n, nil
}

func (m *Store) RunStats(_ context.Context, since time.Time) ([]store.RunStats, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	agg := map[[2]string]int{}
	for _, r := range m.s.Runs {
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

func (m *Store) PruneRuns(_ context.Context, before time.Time) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for id, r := range m.s.Runs {
		if r.FinishedAt != nil && r.FinishedAt.Before(before) && r.ReportStatus != model.ReportPending {
			delete(m.s.RunKeys, runKey(r.JobID, r.Center, r.ScheduledAt))
			delete(m.s.Runs, id)
			n++
		}
	}
	if n > 0 {
		m.persist()
	}
	return n, nil
}

func (m *Store) PendingReports(_ context.Context, max int) ([]*model.Run, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []*model.Run
	for _, r := range m.s.Runs {
		if r.ReportStatus == model.ReportPending {
			out = append(out, clone(r))
		}
	}
	sort.Slice(out, func(a, b int) bool { return out[a].ScheduledAt.Before(out[b].ScheduledAt) })
	if len(out) > max {
		out = out[:max]
	}
	return out, nil
}

func (m *Store) MarkReported(_ context.Context, runID, status, errMsg string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.s.Runs[runID]
	if !ok {
		return store.ErrNotFound
	}
	r.ReportAttempts++
	r.ReportError = errMsg
	if status != model.ReportPending || r.ReportAttempts >= 10 {
		if status == model.ReportPending {
			status = model.ReportFailed
		}
		r.ReportStatus = status
	}
	m.persist()
	return nil
}

// ---- leases ----

func (m *Store) AcquireLease(_ context.Context, role, holder, site string, ttl time.Duration) (*model.Lease, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now().UTC()
	l, ok := m.s.Leases[role]
	if ok && l.Holder != holder && l.ExpiresAt.After(now) {
		return clone(l), false, nil
	}
	if !ok {
		l = &model.Lease{Role: role}
		m.s.Leases[role] = l
	}
	if l.Holder != holder {
		l.Epoch++
	}
	l.Holder, l.Site, l.ExpiresAt, l.UpdatedAt = holder, site, now.Add(ttl), now
	m.persist()
	return clone(l), true, nil
}

func (m *Store) ReleaseLease(_ context.Context, role, holder string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if l, ok := m.s.Leases[role]; ok && l.Holder == holder {
		l.ExpiresAt = m.now().UTC()
		m.persist()
	}
	return nil
}

func (m *Store) ListLeases(_ context.Context) ([]*model.Lease, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []*model.Lease
	for _, l := range m.s.Leases {
		out = append(out, clone(l))
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Role < out[b].Role })
	return out, nil
}

// ---- secrets ----

func (m *Store) PutSecret(_ context.Context, s *model.Secret) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now().UTC()
	if old, ok := m.s.Secrets[s.Name]; ok {
		s.CreatedAt = old.CreatedAt
	} else {
		s.CreatedAt = now
	}
	s.UpdatedAt = now
	c := clone(s)
	c.Ciphertext = s.Ciphertext
	m.s.Secrets[s.Name] = c
	m.persist()
	return nil
}

func (m *Store) GetSecret(_ context.Context, name string) (*model.Secret, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.s.Secrets[name]
	if !ok {
		return nil, store.ErrNotFound
	}
	c := clone(s)
	c.Ciphertext = s.Ciphertext
	return c, nil
}

func (m *Store) ListSecrets(_ context.Context) ([]*model.Secret, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []*model.Secret
	for _, s := range m.s.Secrets {
		out = append(out, clone(s))
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Name < out[b].Name })
	return out, nil
}

func (m *Store) DeleteSecret(_ context.Context, name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.s.Secrets[name]; !ok {
		return store.ErrNotFound
	}
	delete(m.s.Secrets, name)
	delete(m.s.SecretData, name)
	m.persist()
	return nil
}

// ---- resources ----

func (m *Store) UpsertResource(_ context.Context, r *model.Resource) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now().UTC()
	if old, ok := m.s.Resources[r.ID]; ok && old.StoppedAt == nil {
		r.StartedAt = old.StartedAt
	} else if r.StartedAt.IsZero() {
		r.StartedAt = now
	}
	r.LastSeen = now
	r.StoppedAt = nil
	m.s.Resources[r.ID] = clone(r)
	m.persist()
	return nil
}

func (m *Store) StopResource(_ context.Context, id string, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.s.Resources[id]
	if !ok {
		return store.ErrNotFound
	}
	if r.StoppedAt == nil {
		t := at.UTC()
		r.StoppedAt = &t
		m.persist()
	}
	return nil
}

func (m *Store) ListResources(_ context.Context, includeStopped bool) ([]*model.Resource, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []*model.Resource
	for _, r := range m.s.Resources {
		if includeStopped || r.StoppedAt == nil {
			out = append(out, clone(r))
		}
	}
	sort.Slice(out, func(a, b int) bool { return out[a].ID < out[b].ID })
	return out, nil
}

// ---- config ----

func (m *Store) GetConfig(_ context.Context, key string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	v, ok := m.s.Config[key]
	if !ok {
		return "", store.ErrNotFound
	}
	return v, nil
}

func (m *Store) SetConfig(_ context.Context, key, value string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.s.Config[key] = value
	m.persist()
	return nil
}

func (m *Store) Ping(context.Context) error { return nil }
func (m *Store) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.persist()
	return nil
}

var _ store.Store = (*Store)(nil)
