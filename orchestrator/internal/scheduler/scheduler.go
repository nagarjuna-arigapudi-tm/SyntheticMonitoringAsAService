// Package scheduler computes when each job runs at each monitoring center and
// hands runs to the liaison manager HandoffLead (default 60s) before their
// execution time.
//
// Crash safety: the hand-off is an idempotent insert into the runs table
// (unique on job, center, scheduled time) and the per job/center cursor is
// persisted after every hand-off. A restarted or failed-over scheduler reads
// the cursors and continues; anything already handed over is not duplicated.
package scheduler

import (
	"context"
	"hash/fnv"
	"log/slog"
	"time"

	"github.com/synmon-aas/orchestrator/internal/config"
	"github.com/synmon-aas/orchestrator/internal/cron"
	"github.com/synmon-aas/orchestrator/internal/model"
	"github.com/synmon-aas/orchestrator/internal/obs"
	"github.com/synmon-aas/orchestrator/internal/store"
)

// Leader reports whether this instance may act.
type Leader interface{ IsLeader() bool }

// Scheduler is the scheduling service.
type Scheduler struct {
	Store  store.Store
	Cfg    *config.Config
	Leader Leader
	Now    func() time.Time
}

func init() {
	obs.Default.Describe("synmon_scheduler_handoffs_total", "counter", "Runs handed over to the liaison manager")
	obs.Default.Describe("synmon_scheduler_missed_runs_total", "counter", "Runs skipped because the scheduler was down past the grace period")
	obs.Default.Describe("synmon_scheduler_tick_seconds", "gauge", "Duration of the last scheduler tick")
}

func (s *Scheduler) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

// Run blocks until ctx is done.
func (s *Scheduler) Run(ctx context.Context) {
	t := time.NewTicker(s.Cfg.SchedulerTick)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if s.Leader == nil || s.Leader.IsLeader() {
				start := time.Now()
				if err := s.Tick(ctx); err != nil {
					slog.Warn("scheduler tick failed", "err", err)
				}
				obs.Default.Set("synmon_scheduler_tick_seconds", nil, time.Since(start).Seconds())
			}
		}
	}
}

type timing struct {
	cron     *cron.Schedule
	interval time.Duration
}

func timingOf(j *model.Job) (*timing, error) {
	if j.Schedule.Cron != "" {
		c, err := cron.Parse(j.Schedule.Cron)
		if err != nil {
			return nil, err
		}
		return &timing{cron: c}, nil
	}
	return &timing{interval: time.Duration(j.Schedule.IntervalSeconds) * time.Second}, nil
}

// phase spreads interval jobs evenly over the interval instead of firing all
// of them at the same second (smoother load, fewer worker spikes).
func phase(jobID, center string, interval time.Duration) time.Duration {
	h := fnv.New64a()
	h.Write([]byte(jobID + "|" + center))
	return time.Duration(h.Sum64() % uint64(interval/time.Second) * uint64(time.Second))
}

func (t *timing) first(jobID, center string, now time.Time) time.Time {
	if t.cron != nil {
		return t.cron.Next(now)
	}
	base := now.Truncate(t.interval).Add(phase(jobID, center, t.interval))
	for !base.After(now) {
		base = base.Add(t.interval)
	}
	return base
}

func (t *timing) next(prev time.Time) time.Time {
	if t.cron != nil {
		return t.cron.Next(prev)
	}
	return prev.Add(t.interval)
}

func (t *timing) period(now time.Time) time.Duration {
	if t.cron != nil {
		n := t.cron.Next(now)
		return t.cron.Next(n).Sub(n)
	}
	return t.interval
}

// Tick hands over every run due within HandoffLead.
func (s *Scheduler) Tick(ctx context.Context) error {
	now := s.now()
	jobs, err := s.Store.ListJobs(ctx)
	if err != nil {
		return err
	}
	states, err := s.Store.GetScheduleStates(ctx)
	if err != nil {
		return err
	}
	cursor := make(map[string]time.Time, len(states))
	for _, st := range states {
		cursor[st.JobID+"|"+st.Center] = st.NextRunAt
	}
	horizon := now.Add(s.Cfg.HandoffLead)
	for _, j := range jobs {
		if !j.Enabled {
			continue
		}
		tm, err := timingOf(j)
		if err != nil {
			slog.Warn("bad schedule", "job", j.Name, "err", err)
			continue
		}
		for _, center := range j.Centers {
			next, ok := cursor[j.ID+"|"+center]
			// New job/center, or schedule shortened so the cursor is too far out.
			if !ok || next.Sub(now) > tm.period(now)+s.Cfg.HandoffLead {
				next = tm.first(j.ID, center, now)
				if err := s.Store.SetScheduleState(ctx, model.ScheduleState{JobID: j.ID, Center: center, NextRunAt: next}); err != nil {
					return err
				}
			}
			for !next.After(horizon) && !next.IsZero() {
				if next.Before(now.Add(-s.Cfg.MissedRunGrace)) {
					obs.Default.Add("synmon_scheduler_missed_runs_total", map[string]string{"center": center}, 1)
					// jump forward instead of replaying a long outage run by run
					next = tm.first(j.ID, center, now.Add(-s.Cfg.MissedRunGrace))
					continue
				}
				r := &model.Run{JobID: j.ID, JobName: j.Name, JobType: j.Type, JobVersion: j.Version,
					MaxAttempts: j.MaxAttempts, Center: center, ScheduledAt: next}
				created, err := s.Store.CreateRun(ctx, r)
				if err != nil {
					return err
				}
				if created {
					obs.Default.Add("synmon_scheduler_handoffs_total", map[string]string{"center": center}, 1)
					slog.Debug("handed over", "job", j.Name, "center", center, "at", next)
				}
				next = tm.next(next)
				if err := s.Store.SetScheduleState(ctx, model.ScheduleState{JobID: j.ID, Center: center, NextRunAt: next}); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
