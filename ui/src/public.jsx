import React, { useEffect, useState } from 'react';
import { fmtTime } from './api.js';

/** A published report, readable without signing in. */
export function PublicReport({ id }) {
  const [rep, setRep] = useState(null);
  const [err, setErr] = useState('');
  useEffect(() => {
    const load = () => fetch(`/public/v1/reports/${encodeURIComponent(id)}`)
      .then((r) => (r.ok ? r.json() : Promise.reject(new Error(r.status === 404 ? 'This report does not exist or is no longer public.' : `Error ${r.status}`))))
      .then(setRep).catch((e) => setErr(e.message));
    load();
    const t = setInterval(load, 60000);
    return () => clearInterval(t);
  }, [id]);
  if (err) return <div className="public-page"><div className="error">{err}</div></div>;
  if (!rep) return <div className="public-page"><p className="muted">Loading…</p></div>;
  const byCenter = {};
  for (const r of rep.runs) (byCenter[r.center] ??= []).push(r);
  const pct = rep.successRate24h == null ? '—' : `${(rep.successRate24h * 100).toFixed(1)}%`;
  const cls = rep.successRate24h == null ? '' : rep.successRate24h >= 0.99 ? 'good' : rep.successRate24h >= 0.9 ? 'warn' : 'bad';
  return (
    <div className="public-page">
      <header><h1>{rep.name}</h1><span className="muted">Updated {fmtTime(rep.generatedAt)}</span></header>
      {rep.description && <p>{rep.description}</p>}
      <div className="stats">
        <div className={`stat ${cls}`}><div className="v">{pct}</div><div className="l">checks passed, last 24 h</div></div>
        <div className="stat"><div className="v">{rep.runs.length}</div><div className="l">checks run, last 24 h</div></div>
        <div className="stat"><div className="v">{rep.centers.length}</div><div className="l">locations</div></div>
      </div>
      {rep.centers.map((c) => {
        const rs = byCenter[c] ?? [];
        const last = rs[0];
        return (
          <section key={c}>
            <h3>{c} {last && <span className={`badge ${last.status}`}>{last.status}</span>}</h3>
            <div className="strip">{rs.slice(0, 96).reverse().map((r, i) => <span key={i} className={`tick ${r.status}`} title={`${fmtTime(r.scheduledAt)} · ${r.status}${r.durationMs ? ` · ${Math.round(r.durationMs)} ms` : ''}`} />)}</div>
            {last && <p className="muted small">Last check {fmtTime(last.finishedAt || last.scheduledAt)}{last.durationMs ? ` · ${Math.round(last.durationMs)} ms` : ''}</p>}
            {!rs.length && <p className="muted small">No checks in the last 24 hours.</p>}
          </section>
        );
      })}
      <p className="muted small">Synthetic monitoring report shared by its owner · synmon-aas</p>
    </div>
  );
}
