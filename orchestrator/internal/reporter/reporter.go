// Package reporter labels the metrics collected by workers and pushes them to
// each job's observability endpoints (Prometheus remote write, OTLP collector,
// local debug file).
//
// It works from a durable outbox: finished runs are stored with
// report_status=pending, and the reporter marks them done only after every
// sink accepted the data. If a sink or the reporter itself is down, data is
// pushed when it comes back (up to 10 attempts).
package reporter

import (
	"context"
	"encoding/json"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"github.com/synmon-aas/orchestrator/internal/config"
	"github.com/synmon-aas/orchestrator/internal/model"
	"github.com/synmon-aas/orchestrator/internal/obs"
	"github.com/synmon-aas/orchestrator/internal/secrets"
	"github.com/synmon-aas/orchestrator/internal/store"
	"github.com/synmon-aas/orchestrator/internal/tenancy"
)

// Leader reports leadership for the reporter role.
type Leader interface{ IsLeader() bool }

// Reporter is the reporting service.
type Reporter struct {
	Store   store.Store
	Cfg     *config.Config
	Leader  Leader
	Secrets secrets.Resolver
	Pusher  *Pusher
	Tenancy *tenancy.Registry // nil: built from Store
}

func init() {
	obs.Default.Describe("synmon_reporter_samples_pushed_total", "counter", "Samples pushed to sinks")
	obs.Default.Describe("synmon_reporter_push_errors_total", "counter", "Failed pushes to sinks")
	obs.Default.Describe("synmon_reporter_backlog", "gauge", "Runs waiting to be reported (last batch size)")
}

// Run blocks until ctx is done.
func (r *Reporter) Run(ctx context.Context) {
	t := time.NewTicker(r.Cfg.ReportInterval)
	prune := time.NewTicker(time.Hour)
	defer t.Stop()
	defer prune.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if r.Leader == nil || r.Leader.IsLeader() {
				r.Flush(ctx)
			}
		case <-prune.C:
			if r.Leader == nil || r.Leader.IsLeader() {
				if n, err := r.Store.PruneRuns(ctx, time.Now().Add(-r.Cfg.RunRetention)); err == nil && n > 0 {
					slog.Info("pruned old runs", "count", n)
				}
			}
		}
	}
}

var metricNameRe = regexp.MustCompile(`[^a-zA-Z0-9_:]`)

// SanitizeName makes a metric name Prometheus-compatible.
func SanitizeName(n string) string {
	n = metricNameRe.ReplaceAllString(n, "_")
	if n == "" || (n[0] >= '0' && n[0] <= '9') {
		n = "_" + n
	}
	return n
}

// BuildSamples converts a finished run into labelled samples.
// Label precedence: metric labels < job labels < reserved labels.
func BuildSamples(job *model.Job, run *model.Run) []Sample {
	var res model.RunResult
	if len(run.Result) > 0 {
		_ = json.Unmarshal(run.Result, &res)
	}
	ts := time.Now().UnixMilli()
	if run.FinishedAt != nil {
		ts = run.FinishedAt.UnixMilli()
	}
	base := map[string]string{}
	for k, v := range job.Labels {
		base[k] = v
	}
	reserved := map[string]string{"job_name": job.Name, "job_type": job.Type, "center": run.Center}
	label := func(extra map[string]string) map[string]string {
		l := make(map[string]string, len(extra)+len(base)+len(reserved))
		for k, v := range extra {
			l[SanitizeName(k)] = v
		}
		for k, v := range base {
			l[k] = v
		}
		for k, v := range reserved {
			l[k] = v
		}
		return l
	}
	success := 0.0
	if run.Status == model.RunSucceeded {
		success = 1
	}
	out := []Sample{
		{Name: "synmon_check_success", Labels: label(nil), Value: success, TsMs: ts},
		{Name: "synmon_check_status", Labels: label(map[string]string{"status": run.Status}), Value: 1, TsMs: ts},
		{Name: "synmon_check_attempt", Labels: label(nil), Value: float64(run.Attempt), TsMs: ts},
	}
	if res.DurationMs > 0 {
		out = append(out, Sample{Name: "synmon_check_duration_ms", Labels: label(nil), Value: res.DurationMs, TsMs: ts})
	}
	for _, m := range res.Metrics {
		t := ts
		if m.TsMs > 0 {
			t = m.TsMs
		}
		out = append(out, Sample{Name: SanitizeName(m.Name), Labels: label(m.Labels), Value: m.Value, TsMs: t})
	}
	return out
}

func sinkSecretNames(s model.Sink) []string {
	if s.Auth == nil {
		return nil
	}
	var n []string
	for _, v := range []string{s.Auth.UsernameSecret, s.Auth.PasswordSecret, s.Auth.TokenSecret} {
		if v != "" {
			n = append(n, v)
		}
	}
	return n
}

// Flush reports one batch of pending runs.
func (r *Reporter) Flush(ctx context.Context) {
	runs, err := r.Store.PendingReports(ctx, r.Cfg.ReportBatch)
	if err != nil {
		slog.Warn("load pending reports", "err", err)
		return
	}
	obs.Default.Set("synmon_reporter_backlog", nil, float64(len(runs)))
	jobs := map[string]*model.Job{}
	for _, run := range runs {
		job, ok := jobs[run.JobID]
		if !ok {
			job, err = r.Store.GetJob(ctx, run.JobID)
			if err != nil {
				_ = r.Store.MarkReported(ctx, run.ID, model.ReportSkipped, "job deleted")
				continue
			}
			jobs[run.JobID] = job
		}
		if len(job.Sinks) == 0 {
			_ = r.Store.MarkReported(ctx, run.ID, model.ReportSkipped, "job has no sinks")
			continue
		}
		samples := BuildSamples(job, run)
		var errs []string
		job.NormaliseScope()
		pushCtx := ctx
		org, oerr := r.registry().Org(ctx, job.Org)
		if oerr != nil {
			_ = r.Store.MarkReported(ctx, run.ID, model.ReportFailed, "ORG "+job.Org+" not found")
			continue
		}
		if !org.AnySink() && len(org.SinkURLPrefixes) == 0 {
			pushCtx = WithEgressGuard(ctx)
		}
		for _, sink := range job.Sinks {
			if err := org.CheckSinkURL(sink.Type, sink.URL); err != nil {
				errs = append(errs, err.Error())
				continue
			}
			var c Creds
			if names := sinkSecretNames(sink); len(names) > 0 {
				if r.Secrets == nil {
					errs = append(errs, "secrets handler not configured")
					continue
				}
				vals, err := r.Secrets.ResolveFor(ctx, secrets.Scope{Org: job.Org, BU: job.BU}, names)
				if err != nil {
					errs = append(errs, err.Error())
					continue
				}
				c = Creds{Username: vals[sink.Auth.UsernameSecret], Password: vals[sink.Auth.PasswordSecret], Token: vals[sink.Auth.TokenSecret]}
			}
			pctx, cancel := context.WithTimeout(pushCtx, 20*time.Second)
			err := r.Pusher.Push(pctx, sink, c, samples)
			cancel()
			if err != nil {
				obs.Default.Add("synmon_reporter_push_errors_total", map[string]string{"sink": sink.Type}, 1)
				errs = append(errs, err.Error())
				continue
			}
			obs.Default.Add("synmon_reporter_samples_pushed_total", map[string]string{"sink": sink.Type}, float64(len(samples)))
		}
		status := model.ReportDone
		if len(errs) > 0 {
			status = model.ReportPending // retried next flush, up to 10 attempts
			slog.Warn("report failed", "run", run.ID, "job", job.Name, "errors", strings.Join(errs, "; "))
		}
		_ = r.Store.MarkReported(ctx, run.ID, status, strings.Join(errs, "; "))
	}
}

func (r *Reporter) registry() *tenancy.Registry {
	if r.Tenancy == nil {
		r.Tenancy = &tenancy.Registry{Store: r.Store}
	}
	return r.Tenancy
}
