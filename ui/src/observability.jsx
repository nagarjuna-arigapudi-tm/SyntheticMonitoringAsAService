import React, { useEffect, useState } from 'react';
import { api, ago } from './api.js';

function Stat({ label, value, tone }) {
  return <div className={`stat ${tone ?? ''}`}><div className="v">{value}</div><div className="l">{label}</div></div>;
}

export function ObservabilityPage() {
  const [d, setD] = useState(null);
  const [err, setErr] = useState('');
  useEffect(() => {
    const load = () => api('GET', '/v1/observability/overview').then((x) => { setD(x); setErr(''); }).catch((e) => setErr(e.message));
    load();
    const t = setInterval(load, 5000);
    return () => clearInterval(t);
  }, []);
  if (err) return <><header><h1>Observability</h1></header><div className="error">{err}{err.includes('unauthorized') && ' — set the admin token in the sidebar.'}</div></>;
  if (!d) return <p className="muted">Loading…</p>;
  const alive = d.centers.reduce((n, c) => n + c.aliveWorkers, 0);
  return (
    <>
      <header><h1>Observability</h1><span className="muted">auto-refresh 5s · {new Date(d.time).toLocaleTimeString()}</span></header>
      <div className="stats">
        <Stat label="Active orchestrator site" value={d.activeSite || 'none'} tone={d.activeSite === 'primary' ? 'good' : d.activeSite ? 'warn' : 'bad'} />
        <Stat label="Enabled jobs" value={`${d.jobs.enabled} / ${d.jobs.total}`} />
        <Stat label="Live workers" value={alive} tone={alive ? 'good' : 'bad'} />
        <Stat label="Runs waiting for a worker" value={d.pendingRuns} />
        <Stat label="Reports waiting to push" value={d.reportBacklog} tone={d.reportBacklog > 50 ? 'warn' : ''} />
      </div>

      <h2>Orchestrator services (leader per role)</h2>
      <table>
        <thead><tr><th>Role</th><th>Active instance</th><th>Site</th><th>Term (epoch)</th><th>Lease</th></tr></thead>
        <tbody>
          {(d.leases ?? []).map((l) => (
            <tr key={l.role}>
              <td>{l.role}</td><td><code>{l.holder}</code></td><td>{l.site}</td><td>{l.epoch}</td>
              <td>{l.active ? <span className="badge succeeded">renewed {ago(l.updatedAt)}</span> : <span className="badge failed">expired — failover pending</span>}</td>
            </tr>
          ))}
        </tbody>
      </table>
      <p className="hint">Failover: leases last {d.settings.leaseTTLSeconds}s; the DR site takes over {d.settings.drTakeoverDelaySeconds}s after a primary lease expires.
        Hand-off lead {d.settings.handoffLeadSeconds}s · worker poll {d.settings.workerPollSeconds}s · heartbeat {d.settings.heartbeatSeconds}s (dead after {d.settings.heartbeatMissesAllowed} misses).</p>

      <h2>Monitoring centers</h2>
      {d.centers.map((c) => {
        const r = c.runsLastHour;
        return (
          <section key={c.name} className="center">
            <div className="center-head">
              <strong>{c.name}</strong> <span className="muted">{c.region} · {c.platform}</span>
              <span className="spacer" />
              <span>{c.jobs} jobs</span>
              <span>success 1h: <b className={c.successRate1h == null ? '' : c.successRate1h > 0.98 ? 'good' : c.successRate1h > 0.9 ? 'warn' : 'bad'}>{c.successRate1h == null ? '—' : `${(c.successRate1h * 100).toFixed(1)}%`}</b></span>
              <span>load {c.running}/{c.capacity}</span>
              <span>pending {c.pendingRuns}</span>
            </div>
            <div className="muted small">last hour: {Object.entries(r).map(([k, v]) => `${k} ${v}`).join(' · ') || 'no runs'}</div>
            <table className="compact">
              <thead><tr><th>Worker</th><th>Status</th><th>Load</th><th>Kinds</th><th>Version</th><th>Last seen</th></tr></thead>
              <tbody>
                {c.workers.map((w) => (
                  <tr key={w.id}>
                    <td><code>{w.id}</code></td>
                    <td>{w.alive ? <span className="badge succeeded">alive</span> : <span className="badge failed">dead</span>}</td>
                    <td><div className="bar"><div style={{ width: `${Math.min(100, w.load * 100)}%` }} /></div> {w.running}/{w.capacity}</td>
                    <td>{(w.kinds ?? []).join(', ') || 'all'}</td><td>{w.version}</td><td>{ago(w.lastSeen)}</td>
                  </tr>
                ))}
                {!c.workers.length && <tr><td colSpan="6" className="muted">No worker has connected yet.</td></tr>}
              </tbody>
            </table>
          </section>
        );
      })}
    </>
  );
}
