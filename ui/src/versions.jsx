import React, { useEffect, useState } from 'react';
import { api, ago } from './api.js';

// Releases: which release every server component and worker runs, and
// whether the fleet is inside the supported window (current + n-1).
const CLS = { current: 'succeeded', 'n-1': 'pending', 'n+1': 'running', unknown: 'pending', unsupported: 'failed' };

export function VersionsPage() {
  const [v, setV] = useState(null);
  const [err, setErr] = useState('');
  useEffect(() => { api('GET', '/v1/versions').then(setV).catch((e) => setErr(e.message)); }, []);
  if (err) return <><header><h1>Releases</h1></header><div className="error">{err}</div></>;
  if (!v) return <p className="muted">Loading…</p>;
  const t = v.this;
  return (
    <>
      <header><h1>Releases</h1><span className="muted">This API runs release {t.release}; supported window {t.supportsReleases}</span></header>
      <div className="stats">
        <div className="stat"><div className="v">{t.release}</div><div className="l">Release of this service</div></div>
        <div className="stat"><div className="v">{t.minConfigVersion}–{t.configVersion}</div><div className="l">Config versions accepted</div></div>
        <div className="stat"><div className="v">{t.minProtocolVersion}–{t.protocolVersion}</div><div className="l">Worker protocols accepted</div></div>
        <div className="stat"><div className="v">{v.storeSchema || '—'}</div><div className="l">Store schema (this build: {t.minSchemaVersion}–{t.schemaVersion + 1})</div></div>
        <div className={`stat ${v.upgradeComplete ? 'good' : 'warn'}`}><div className="v">{v.upgradeComplete ? 'complete' : 'in progress'}</div><div className="l">Fleet on the current release</div></div>
      </div>
      {v.warnings?.length ? <div className="error">{v.warnings.map((w) => <div key={w}>{w}</div>)}</div> : null}
      <p className="hint">Every component accepts the current release and the previous one (n-1), so components and sites can be upgraded one at a time and rolled back to the previous stable release. See docs/VERSIONING.md for the upgrade and rollback order.</p>
      <table>
        <thead><tr><th>Component</th><th>Instance</th><th>Site / center</th><th>Release</th><th>Window</th><th>Seen</th></tr></thead>
        <tbody>{v.components.map((c) => (
          <tr key={c.id}><td>{c.component}</td><td><code>{c.id}</code></td><td>{c.site}</td><td>{c.release || '—'}</td>
            <td><span className={`badge ${CLS[c.compat] ?? ''}`}>{c.compat}</span></td><td>{ago(c.lastSeen)}</td></tr>
        ))}
        {!v.components.length && <tr><td colSpan="6" className="muted">No components have reported yet (orchestrator services report when SYNMON_SELF_RESOURCE is set; workers on every poll).</td></tr>}</tbody>
      </table>
    </>
  );
}
