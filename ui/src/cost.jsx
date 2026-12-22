import React, { useEffect, useState } from 'react';
import { api, ago } from './api.js';

const money = (v, c) => `${c ?? ''} ${Number(v ?? 0).toFixed(2)}`;

function Group({ title, data, currency }) {
  const rows = Object.entries(data ?? {}).sort((a, b) => b[1].total - a[1].total);
  const max = Math.max(0.0001, ...rows.map(([, v]) => v.total));
  return (
    <section>
      <h3>{title}</h3>
      <table className="compact">
        <tbody>{rows.map(([k, v]) => (
          <tr key={k}><td>{k || '—'}</td><td style={{ width: '45%' }}><div className="bar"><div style={{ width: `${(v.total / max) * 100}%` }} /></div></td>
            <td className="right">{money(v.total, currency)}</td><td className="muted right">compute {v.compute.toFixed(2)} · storage {v.storage.toFixed(2)}</td></tr>
        ))}</tbody>
      </table>
    </section>
  );
}

export function CostPage() {
  const [sum, setSum] = useState(null);
  const [pricing, setPricing] = useState(null);
  const [pricingText, setPricingText] = useState('');
  const [res, setRes] = useState({ id: '', component: '', kind: 'vm', site: 'primary', spec: '{"instanceType":"medium-4c8g","disks":[{"class":"ssd","sizeGB":100}]}' });
  const [err, setErr] = useState('');
  const load = () => Promise.all([api('GET', '/v1/cost/summary'), api('GET', '/v1/cost/pricing')])
    .then(([s, p]) => { setSum(s); setPricing(p); setPricingText(JSON.stringify(p, null, 2)); }).catch((e) => setErr(e.message));
  useEffect(() => { load(); }, []);
  const savePricing = async () => { try { await api('PUT', '/v1/cost/pricing', JSON.parse(pricingText)); load(); } catch (e) { setErr(e.message); } };
  const addRes = async () => {
    try { await api('POST', '/v1/cost/resources', { ...res, spec: JSON.parse(res.spec) }); load(); } catch (e) { setErr(e.message); }
  };
  const stop = async (id) => { try { await api('DELETE', `/v1/cost/resources/${encodeURIComponent(id)}`); load(); } catch (e) { setErr(e.message); } };
  if (err) return <><header><h1>Cost</h1></header><div className="error">{err}</div></>;
  if (!sum) return <p className="muted">Loading…</p>;
  const c = sum.currency;
  return (
    <>
      <header><h1>Cost</h1><span className="muted">{new Date(sum.from).toLocaleDateString()} – {new Date(sum.to).toLocaleString()}</span></header>
      <div className="stats">
        <div className="stat"><div className="v">{money(sum.total.total, c)}</div><div className="l">Month to date</div></div>
        <div className="stat"><div className="v">{money(sum.monthlyRunRate.total, c)}</div><div className="l">Monthly run-rate (running now)</div></div>
        <div className="stat"><div className="v">{money(sum.monthlyRunRate.compute, c)}</div><div className="l">Run-rate compute</div></div>
        <div className="stat"><div className="v">{money(sum.monthlyRunRate.storage, c)}</div><div className="l">Run-rate storage</div></div>
      </div>
      <div className="two">
        <Group title="By component" data={sum.byComponent} currency={c} />
        <Group title="By site / center" data={sum.bySite} currency={c} />
      </div>
      <Group title="By platform" data={sum.byKind} currency={c} />

      <h2>Tracked resources</h2>
      <p className="hint">Orchestrator services register themselves (SYNMON_SELF_RESOURCE) and workers report what their container or VM requested. Anything not seen for 15 minutes is stopped automatically. Add resources the offering uses that don't report themselves (database VMs, load balancers).</p>
      <table>
        <thead><tr><th>Resource</th><th>Component</th><th>Platform</th><th>Requested</th><th>Running since</th><th className="right">Hourly</th><th className="right">This window</th><th></th></tr></thead>
        <tbody>{sum.resources.map((r) => (
          <tr key={r.id}>
            <td><code>{r.id}</code>{r.warnings?.length ? <div className="err small">{r.warnings.join('; ')}</div> : null}</td>
            <td>{r.component}</td><td>{r.kind.toUpperCase()} · {r.site}</td>
            <td className="small">{r.kind === 'vm'
              ? `${r.spec.instanceType} + ${(r.spec.disks ?? []).map((d) => `${d.sizeGB}GB ${d.class}`).join(', ') || 'no disks'}`
              : `${r.spec.replicas ?? 1} × (${r.spec.cpu} CPU, ${r.spec.memoryGiB} GiB) + ${(r.spec.pvcs ?? []).map((d) => `${d.sizeGB}GB ${d.class}`).join(', ') || 'no PVCs'}`}</td>
            <td>{r.stoppedAt ? `stopped ${ago(r.stoppedAt)}` : ago(r.startedAt)}</td>
            <td className="right">{r.hourly.total.toFixed(4)}</td><td className="right">{r.window.total.toFixed(2)}</td>
            <td>{!r.stoppedAt && <a href={location.hash} onClick={() => stop(r.id)}>Stop</a>}</td>
          </tr>
        ))}</tbody>
      </table>
      <section>
        <h3>Register a resource</h3>
        <div className="grid">
          <label>ID<input value={res.id} onChange={(e) => setRes({ ...res, id: e.target.value })} placeholder="pg-primary-vm" /></label>
          <label>Component<input value={res.component} onChange={(e) => setRes({ ...res, component: e.target.value })} placeholder="orchestrator-db" /></label>
          <label>Platform<select value={res.kind} onChange={(e) => setRes({ ...res, kind: e.target.value, spec: e.target.value === 'vm' ? '{"instanceType":"medium-4c8g","disks":[{"class":"ssd","sizeGB":100}]}' : '{"cpu":1,"memoryGiB":2,"replicas":2,"pvcs":[{"class":"standard","sizeGB":20}]}' })}><option value="vm">VM</option><option value="ose">OpenShift</option></select></label>
          <label>Site<input value={res.site} onChange={(e) => setRes({ ...res, site: e.target.value })} /></label>
          <label className="wide">Requested resources (JSON)<textarea className="mono" rows={2} value={res.spec} onChange={(e) => setRes({ ...res, spec: e.target.value })} /></label>
        </div>
        <button onClick={addRes}>Register</button>
      </section>
      <section>
        <h3>Price catalog ({pricing?.currency})</h3>
        <p className="hint">VM: instance type price per hour + disk price per GB-month. OpenShift: CPU core-hour and memory GiB-hour × replicas + persistent storage per GB-month.</p>
        <textarea className="mono" rows={18} value={pricingText} onChange={(e) => setPricingText(e.target.value)} />
        <button onClick={savePricing}>Save prices</button>
      </section>
    </>
  );
}
