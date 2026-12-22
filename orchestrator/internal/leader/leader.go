// Package leader implements lease-based leader election through the
// persistence handler. Each singleton role (scheduler, liaison, reporter) has
// one lease; exactly one instance across the primary and DR (COB) sites holds
// it at any time.
//
// Failover behaviour:
//   - A leader renews its lease every LeaseRenew. If it cannot renew for
//     LeaseTTL it steps down by itself, so two leaders never overlap.
//   - An instance at the primary site takes an expired lease immediately.
//   - An instance at the DR site waits an extra DRTakeoverDelay after a
//     primary-held lease expires, so short primary hiccups don't flip sites.
//   - With PreferPrimarySite, a DR leader steps down as soon as a healthy
//     primary instance is seen again (controlled failback).
package leader

import (
	"context"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/synmon-aas/orchestrator/internal/store"
)

// Elector runs the election loop for one role.
type Elector struct {
	Store         store.Store
	Role          string
	ID            string
	Site          string
	TTL           time.Duration
	Renew         time.Duration
	DRDelay       time.Duration
	PreferPrimary bool
	OnChange      func(leader bool, epoch int64)

	leader    atomic.Bool
	epoch     atomic.Int64
	lastRenew time.Time
}

// IsLeader reports whether this instance currently holds the lease.
func (e *Elector) IsLeader() bool { return e.leader.Load() }

// Epoch is the fencing epoch of the current leadership term.
func (e *Elector) Epoch() int64 { return e.epoch.Load() }

// Run blocks until ctx is done, then releases the lease.
func (e *Elector) Run(ctx context.Context) {
	t := time.NewTicker(e.Renew)
	defer t.Stop()
	e.tick(ctx)
	for {
		select {
		case <-ctx.Done():
			if e.leader.Load() {
				c, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				_ = e.Store.ReleaseLease(c, e.Role, e.ID)
				cancel()
				e.set(false, e.epoch.Load())
			}
			return
		case <-t.C:
			e.tick(ctx)
		}
	}
}

func (e *Elector) set(v bool, epoch int64) {
	old := e.leader.Swap(v)
	e.epoch.Store(epoch)
	if old != v {
		slog.Info("leadership changed", "role", e.Role, "leader", v, "site", e.Site, "epoch", epoch, "instance", e.ID)
		if e.OnChange != nil {
			e.OnChange(v, epoch)
		}
	}
}

func (e *Elector) tick(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, e.Renew)
	defer cancel()
	now := time.Now()
	aliveRole := "alive-primary:" + e.Role

	if e.Site == "primary" && e.PreferPrimary {
		// Advertise that a healthy primary instance exists for this role.
		_, _, _ = e.Store.AcquireLease(ctx, aliveRole, e.ID, e.Site, e.TTL)
	}

	if e.Site == "dr" {
		leases, err := e.Store.ListLeases(ctx)
		if err != nil {
			e.onError(now, err)
			return
		}
		var cur, alive *struct {
			holder, site string
			exp          time.Time
		}
		for _, l := range leases {
			v := &struct {
				holder, site string
				exp          time.Time
			}{l.Holder, l.Site, l.ExpiresAt}
			switch l.Role {
			case e.Role:
				cur = v
			case aliveRole:
				alive = v
			}
		}
		primaryHealthy := alive != nil && alive.exp.After(now)
		if e.leader.Load() && e.PreferPrimary && primaryHealthy {
			slog.Info("primary site healthy again; DR instance stepping down", "role", e.Role)
			_ = e.Store.ReleaseLease(ctx, e.Role, e.ID)
			e.set(false, e.epoch.Load())
			return
		}
		if !e.leader.Load() {
			if e.PreferPrimary && primaryHealthy {
				return // let the primary site lead
			}
			if cur != nil && cur.site == "primary" && now.Before(cur.exp.Add(e.DRDelay)) {
				return // primary lease not expired long enough
			}
		}
	}

	l, ok, err := e.Store.AcquireLease(ctx, e.Role, e.ID, e.Site, e.TTL)
	if err != nil {
		e.onError(now, err)
		return
	}
	if ok {
		e.lastRenew = now
		e.set(true, l.Epoch)
	} else {
		e.set(false, l.Epoch)
	}
}

func (e *Elector) onError(now time.Time, err error) {
	slog.Warn("lease renewal failed", "role", e.Role, "err", err)
	// Step down before the lease could have expired elsewhere.
	if e.leader.Load() && now.Sub(e.lastRenew) > e.TTL-e.Renew {
		e.set(false, e.epoch.Load())
	}
}
