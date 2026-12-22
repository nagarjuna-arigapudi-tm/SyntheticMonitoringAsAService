// Package liaison is the liaison manager: the only orchestrator component that
// monitoring-center workers talk to.
//
//   - Workers poll every WorkerPollInterval (default 20s) asking for work and
//     reporting their load. Runs due before the next poll are delivered early;
//     the worker starts them exactly at their scheduled time.
//   - Load distribution: pending runs are pre-assigned to the least-loaded live
//     worker of the center (preferred worker). Close to run time any free
//     worker may take them, so a slow poller never delays a run.
//   - While a run is held, the worker heartbeats every HeartbeatInterval
//     (default 4s). A run whose lease is not renewed for HeartbeatMisses
//     intervals is taken back and made available to another worker.
//   - All state lives in the persistence handler, so a crashed or failed-over
//     liaison manager resumes with leases intact.
package liaison

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"sort"
	"time"

	"github.com/synmon-aas/orchestrator/internal/auth"
	"github.com/synmon-aas/orchestrator/internal/config"
	"github.com/synmon-aas/orchestrator/internal/cost"
	"github.com/synmon-aas/orchestrator/internal/model"
	"github.com/synmon-aas/orchestrator/internal/obs"
	"github.com/synmon-aas/orchestrator/internal/secrets"
	"github.com/synmon-aas/orchestrator/internal/store"
	"github.com/synmon-aas/orchestrator/internal/version"
)

// Leader reports leadership for the liaison role.
type Leader interface {
	IsLeader() bool
	Epoch() int64
}

// Manager is the liaison manager service.
type Manager struct {
	Store   store.Store
	Cfg     *config.Config
	Leader  Leader
	Secrets secrets.Resolver
	Now     func() time.Time
}

func init() {
	obs.Default.Describe("synmon_liaison_runs_delivered_total", "counter", "Runs delivered to workers")
	obs.Default.Describe("synmon_liaison_runs_requeued_total", "counter", "Runs taken back from workers that stopped heartbeating")
	obs.Default.Describe("synmon_liaison_runs_abandoned_total", "counter", "Runs abandoned (max attempts or never picked up)")
	obs.Default.Describe("synmon_liaison_results_total", "counter", "Run results received from workers")
	obs.Default.Describe("synmon_liaison_rejected_protocol_total", "counter", "Worker polls refused because the worker protocol is older than n-1")
	obs.Default.Describe("synmon_liaison_stale_reports_total", "counter", "Worker reports rejected because the lease moved to another worker")
}

func (m *Manager) now() time.Time {
	if m.Now != nil {
		return m.Now().UTC()
	}
	return time.Now().UTC()
}

// ---- wire types (shared with monitoring-center/src/comm.js) ----

// PollRequest is sent by a worker every poll interval.
type PollRequest struct {
	Host    string `json:"host"`
	Version string `json:"version"` // worker release, e.g. 0.3.0
	// ProtocolVersion of the worker (0 = before versioning = 1). The liaison
	// accepts its own protocol and the previous one (n-1).
	ProtocolVersion int      `json:"protocolVersion,omitempty"`
	Capacity        int      `json:"capacity"`
	Running         int      `json:"running"`
	Kinds           []string `json:"kinds"`
	// Optional: what this worker's container/VM requested, for cost tracking.
	ResourceKind string              `json:"resourceKind,omitempty"`
	Resource     *model.ResourceSpec `json:"resource,omitempty"`
}

// WorkJob is the job definition delivered to a worker (no sink credentials:
// reporting happens in the orchestrator).
type WorkJob struct {
	ID         string          `json:"id"`
	Name       string          `json:"name"`
	Type       string          `json:"type"`
	Version    int             `json:"version"`
	TimeoutMs  int             `json:"timeoutMs"`
	API        json.RawMessage `json:"api,omitempty"`
	UI         json.RawMessage `json:"ui,omitempty"`
	Assertions json.RawMessage `json:"assertions,omitempty"`
	Metrics    []string        `json:"metrics,omitempty"`
	Secrets    []string        `json:"secrets,omitempty"`
}

// Assignment is one run handed to a worker.
type Assignment struct {
	RunID       string    `json:"runId"`
	LeaseToken  string    `json:"leaseToken"`
	ScheduledAt time.Time `json:"scheduledAt"`
	Attempt     int       `json:"attempt"`
	Job         WorkJob   `json:"job"`
}

// PollResponse returns work and the timing the worker must use.
type PollResponse struct {
	Runs                []Assignment `json:"runs"`
	PollIntervalMs      int64        `json:"pollIntervalMs"`
	HeartbeatIntervalMs int64        `json:"heartbeatIntervalMs"`
	Epoch               int64        `json:"epoch"`
	// Version negotiation (protocol 2+; older workers ignore these fields).
	ProtocolVersion    int    `json:"protocolVersion"`    // what this exchange uses
	MinProtocolVersion int    `json:"minProtocolVersion"` // oldest still accepted
	Release            string `json:"release"`            // orchestrator release
	UpgradeAdvised     bool   `json:"upgradeAdvised,omitempty"`
}

// HeartbeatRequest renews leases for every run a worker holds.
type HeartbeatRequest struct {
	Capacity int `json:"capacity"`
	Running  int `json:"running"`
	Runs     []struct {
		RunID      string `json:"runId"`
		LeaseToken string `json:"leaseToken"`
		Started    bool   `json:"started"`
	} `json:"runs"`
}

// HeartbeatResponse lists runs the worker must stop (lease lost).
type HeartbeatResponse struct {
	Cancel []string `json:"cancel"`
}

// ResultRequest carries a finished run.
type ResultRequest struct {
	LeaseToken string          `json:"leaseToken"`
	Result     model.RunResult `json:"result"`
}

// Routes registers the worker API behind worker authentication.
func (m *Manager) Routes(mux *http.ServeMux, wa *auth.WorkerAuth) {
	h := func(f http.HandlerFunc) http.Handler { return wa.Middleware(m.leaderOnly(f)) }
	mux.Handle("POST /v1/worker/poll", h(m.poll))
	mux.Handle("POST /v1/worker/heartbeat", h(m.heartbeat))
	mux.Handle("POST /v1/worker/runs/{id}/secrets", h(m.secrets))
	mux.Handle("POST /v1/worker/runs/{id}/result", h(m.result))
}

// leaderOnly rejects worker calls on a standby so workers fail over to the
// active orchestrator (primary or DR).
func (m *Manager) leaderOnly(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if m.Leader != nil && !m.Leader.IsLeader() {
			hint := map[string]any{"error": "not the active liaison manager"}
			if ls, err := m.Store.ListLeases(r.Context()); err == nil {
				for _, l := range ls {
					if l.Role == "liaison" {
						hint["activeSite"], hint["activeInstance"] = l.Site, l.Holder
					}
				}
			}
			w.Header().Set("Retry-After", "2")
			obs.WriteJSON(w, http.StatusServiceUnavailable, hint)
			return
		}
		next(w, r)
	}
}

func (m *Manager) touchWorker(ctx context.Context, center, worker, host, version string, capacity, running int, kinds []string) {
	if capacity <= 0 {
		capacity = 1
	}
	_ = m.Store.UpsertWorker(ctx, &model.Worker{ID: worker, Center: center, Host: host, Version: version,
		Capacity: capacity, Running: running, Kinds: kinds, LastSeen: m.now()})
}

func (m *Manager) poll(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	center, worker := auth.CenterFrom(ctx), auth.WorkerFrom(ctx)
	var req PollRequest
	if err := obs.ReadJSONLoose(r, &req); err != nil {
		obs.Error(w, 400, err.Error())
		return
	}
	proto, err := version.CheckProtocol(req.ProtocolVersion)
	if err != nil {
		obs.Default.Add("synmon_liaison_rejected_protocol_total", map[string]string{"center": center}, 1)
		obs.WriteJSON(w, http.StatusUpgradeRequired, map[string]any{"error": err.Error(),
			"minProtocolVersion": version.MinProtocol(), "protocolVersion": version.Protocol, "release": version.Release})
		return
	}
	m.touchWorker(ctx, center, worker, req.Host, req.Version, req.Capacity, req.Running, req.Kinds)
	if req.Resource != nil && cost.IsKind(req.ResourceKind) {
		_ = m.Store.UpsertResource(ctx, &model.Resource{ID: "center:" + center + ":" + worker, Component: "monitoring-center:" + center,
			Kind: req.ResourceKind, Site: center, Spec: *req.Resource, Meta: json.RawMessage(`{"auto":true}`)})
	}
	resp := PollResponse{Runs: []Assignment{}, PollIntervalMs: m.Cfg.WorkerPollInterval.Milliseconds(),
		HeartbeatIntervalMs: m.Cfg.HeartbeatInterval.Milliseconds(),
		ProtocolVersion:     version.Negotiate(proto), MinProtocolVersion: version.MinProtocol(), Release: version.Release,
		UpgradeAdvised: proto < version.Protocol}
	if m.Leader != nil {
		resp.Epoch = m.Leader.Epoch()
	}
	free := req.Capacity - req.Running
	if free > m.Cfg.MaxJobsPerPoll {
		free = m.Cfg.MaxJobsPerPoll
	}
	if free > 0 {
		now := m.now()
		// Deliver everything that is due before this worker's next poll.
		dueBefore := now.Add(m.Cfg.WorkerPollInterval + 2*m.Cfg.HeartbeatInterval)
		// Close to run time, ignore the preferred-worker hint.
		openBefore := now.Add(2 * m.Cfg.HeartbeatInterval)
		runs, err := m.Store.ClaimRuns(ctx, center, worker, req.Kinds, dueBefore, free, now.Add(m.Cfg.LeaseTimeout()), openBefore)
		if err != nil {
			obs.Error(w, 500, err.Error())
			return
		}
		for _, run := range runs {
			job, err := m.Store.GetJob(ctx, run.JobID)
			if err != nil {
				_ = m.Store.CompleteRun(ctx, run.ID, run.LeaseToken, model.RunAbandoned, nil, "job no longer exists")
				continue
			}
			resp.Runs = append(resp.Runs, Assignment{RunID: run.ID, LeaseToken: run.LeaseToken, ScheduledAt: run.ScheduledAt,
				Attempt: run.Attempt, Job: WorkJob{ID: job.ID, Name: job.Name, Type: job.Type, Version: job.Version,
					TimeoutMs: job.TimeoutMs, API: job.API, UI: job.UI, Assertions: job.Assertions, Metrics: job.Metrics, Secrets: job.Secrets}})
			obs.Default.Add("synmon_liaison_runs_delivered_total", map[string]string{"center": center}, 1)
		}
	}
	obs.WriteJSON(w, 200, resp)
}

func (m *Manager) heartbeat(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	center, worker := auth.CenterFrom(ctx), auth.WorkerFrom(ctx)
	var req HeartbeatRequest
	if err := obs.ReadJSONLoose(r, &req); err != nil {
		obs.Error(w, 400, err.Error())
		return
	}
	m.touchWorker(ctx, center, worker, r.Header.Get("X-Synmon-Host"), "", req.Capacity, req.Running, nil)
	resp := HeartbeatResponse{Cancel: []string{}}
	until := m.now().Add(m.Cfg.LeaseTimeout())
	for _, hb := range req.Runs {
		if err := m.Store.Heartbeat(ctx, hb.RunID, hb.LeaseToken, hb.Started, until); err != nil {
			resp.Cancel = append(resp.Cancel, hb.RunID)
		}
	}
	obs.WriteJSON(w, 200, resp)
}

// ownedRun loads a run and checks the caller holds its lease.
func (m *Manager) ownedRun(ctx context.Context, id, token string) (*model.Run, error) {
	run, err := m.Store.GetRun(ctx, id)
	if err != nil {
		return nil, err
	}
	if run.Center != auth.CenterFrom(ctx) || run.Worker != auth.WorkerFrom(ctx) || run.LeaseToken == "" || run.LeaseToken != token {
		return nil, store.ErrStaleLease
	}
	return run, nil
}

func (m *Manager) secrets(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var req struct {
		LeaseToken string `json:"leaseToken"`
	}
	if err := obs.ReadJSONLoose(r, &req); err != nil {
		obs.Error(w, 400, err.Error())
		return
	}
	run, err := m.ownedRun(ctx, r.PathValue("id"), req.LeaseToken)
	if err != nil {
		obs.Error(w, 409, "run not held by this worker")
		return
	}
	job, err := m.Store.GetJob(ctx, run.JobID)
	if err != nil {
		obs.Error(w, 404, "job not found")
		return
	}
	vals := map[string]string{}
	if len(job.Secrets) > 0 {
		if m.Secrets == nil {
			obs.Error(w, 503, "secrets handler not configured")
			return
		}
		job.NormaliseScope()
		if vals, err = m.Secrets.ResolveFor(ctx, secrets.Scope{Org: job.Org, BU: job.BU}, job.Secrets); err != nil {
			obs.Error(w, 422, err.Error())
			return
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	obs.WriteJSON(w, 200, map[string]any{"values": vals})
}

func (m *Manager) result(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var req ResultRequest
	if err := obs.ReadJSONLoose(r, &req); err != nil {
		obs.Error(w, 400, err.Error())
		return
	}
	run, err := m.ownedRun(ctx, r.PathValue("id"), req.LeaseToken)
	if err != nil {
		obs.Default.Add("synmon_liaison_stale_reports_total", nil, 1)
		obs.Error(w, 409, "run not held by this worker (lease expired and run was reassigned)")
		return
	}
	switch req.Result.Status {
	case model.RunSucceeded, model.RunFailed, model.RunError:
	default:
		obs.Error(w, 400, "result.status must be succeeded, failed or error")
		return
	}
	b, _ := json.Marshal(req.Result)
	if err := m.Store.CompleteRun(ctx, run.ID, req.LeaseToken, req.Result.Status, b, req.Result.Error); err != nil {
		if errors.Is(err, store.ErrStaleLease) {
			obs.Error(w, 409, err.Error())
			return
		}
		obs.Error(w, 500, err.Error())
		return
	}
	obs.Default.Add("synmon_liaison_results_total", map[string]string{"center": run.Center, "status": req.Result.Status}, 1)
	w.WriteHeader(204)
}

// Run executes the background loops (reaper and load-based assigner) while leader.
func (m *Manager) Run(ctx context.Context) {
	reap := time.NewTicker(m.Cfg.HeartbeatInterval)
	assign := time.NewTicker(2 * time.Second)
	housekeeping := time.NewTicker(10 * time.Minute)
	defer reap.Stop()
	defer assign.Stop()
	defer housekeeping.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-reap.C:
			if m.Leader == nil || m.Leader.IsLeader() {
				m.Reap(ctx)
			}
		case <-assign.C:
			if m.Leader == nil || m.Leader.IsLeader() {
				if err := m.Assign(ctx); err != nil {
					slog.Warn("assign failed", "err", err)
				}
			}
		case <-housekeeping.C:
			if m.Leader == nil || m.Leader.IsLeader() {
				_, _ = m.Store.DeleteWorkersSeenBefore(ctx, m.now().Add(-24*time.Hour))
			}
		}
	}
}

// Reap requeues runs from workers that stopped heartbeating and abandons
// runs nobody picked up in time.
func (m *Manager) Reap(ctx context.Context) {
	now := m.now()
	rq, ab, err := m.Store.RequeueExpired(ctx, now)
	if err != nil {
		slog.Warn("requeue failed", "err", err)
		return
	}
	if rq+ab > 0 {
		slog.Info("reclaimed runs from dead workers", "requeued", rq, "abandoned", ab)
		obs.Default.Add("synmon_liaison_runs_requeued_total", nil, float64(rq))
		obs.Default.Add("synmon_liaison_runs_abandoned_total", nil, float64(ab))
	}
	if n, err := m.Store.AbandonStale(ctx, now.Add(-m.Cfg.StaleRunAfter)); err == nil && n > 0 {
		slog.Warn("abandoned runs never picked up", "count", n)
		obs.Default.Add("synmon_liaison_runs_abandoned_total", nil, float64(n))
	}
}

// Assign pre-assigns pending runs to the least-loaded live worker per center.
func (m *Manager) Assign(ctx context.Context) error {
	pending, err := m.Store.ListRuns(ctx, store.RunFilter{Status: model.RunPending, Limit: 1000})
	if err != nil || len(pending) == 0 {
		return err
	}
	workers, err := m.Store.ListWorkers(ctx, "")
	if err != nil {
		return err
	}
	now := m.now()
	live := map[string][]*model.Worker{}
	alive := map[string]bool{}
	for _, w := range workers {
		if now.Sub(w.LastSeen) <= m.Cfg.WorkerDeadAfter {
			live[w.Center] = append(live[w.Center], w)
			alive[w.Center+"/"+w.ID] = true
		}
	}
	// predicted load includes runs already preferred for each worker
	extra := map[string]int{}
	for _, r := range pending {
		if r.PreferredWorker != "" && alive[r.Center+"/"+r.PreferredWorker] {
			extra[r.Center+"/"+r.PreferredWorker]++
		}
	}
	sort.Slice(pending, func(a, b int) bool { return pending[a].ScheduledAt.Before(pending[b].ScheduledAt) })
	for _, r := range pending {
		if r.PreferredWorker != "" && alive[r.Center+"/"+r.PreferredWorker] {
			continue
		}
		var best *model.Worker
		bestLoad := 0.0
		for _, w := range live[r.Center] {
			if !w.Supports(r.JobType) {
				continue
			}
			load := float64(w.Running+extra[w.Center+"/"+w.ID]) / float64(max(w.Capacity, 1))
			if best == nil || load < bestLoad {
				best, bestLoad = w, load
			}
		}
		if best == nil {
			continue // no live worker; any worker that polls may take it
		}
		if err := m.Store.SetPreferredWorker(ctx, r.ID, best.ID); err == nil {
			extra[best.Center+"/"+best.ID]++
		}
	}
	return nil
}
