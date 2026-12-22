import React, { useEffect, useState } from 'react';
import { api, fmtTime } from './api.js';
import { useMe, editableBUs } from './session.js';

export function CentersPage() {
  const [list, setList] = useState([]);
  const [form, setForm] = useState({ name: '', region: '', platform: 'ose', description: '' });
  const [issued, setIssued] = useState(null);
  const [err, setErr] = useState('');
  const load = () => api('GET', '/v1/centers').then(setList).catch((e) => setErr(e.message));
  useEffect(() => { load(); }, []);
  const create = async () => {
    try { setIssued(await api('POST', '/v1/centers', form)); setForm({ ...form, name: '' }); load(); } catch (e) { setErr(e.message); }
  };
  const rotate = async (n) => {
    if (!confirm(`Issue a new shared key for ${n}? Workers keep working only after you update their secret.`)) return;
    try { setIssued(await api('POST', `/v1/centers/${n}/rotate-key`)); } catch (e) { setErr(e.message); }
  };
  const remove = async (n) => {
    if (!confirm(`Delete center ${n}?`)) return;
    try { await api('DELETE', `/v1/centers/${n}`); load(); } catch (e) { setErr(e.message); }
  };
  return (
    <>
      <header><h1>Monitoring centers</h1></header>
      <p className="muted">A monitoring center is a location (data center / region) whose workers run checks. Each center has its own shared key; workers also present a client certificate whose CN or SAN is the center name. To run a center on EKS, GKE or AKS, use <a href="#/cloud">Cloud</a>: it registers the center, issues the key and certificate and deploys the workers in one step.</p>
      {err && <div className="error">{err}</div>}
      {issued && (
        <div className="ok">
          <b>Shared key for {issued.name}</b> (shown once — store it as the center's <code>SYNMON_SHARED_KEY</code> secret):
          <pre>{issued.sharedKey}</pre>
          <button className="small" onClick={() => navigator.clipboard?.writeText(issued.sharedKey)}>Copy</button> <button className="small" onClick={() => setIssued(null)}>Done</button>
        </div>
      )}
      <section>
        <div className="grid">
          <label>Name<input value={form.name} onChange={(e) => setForm({ ...form, name: e.target.value })} placeholder="mumbai-dc1" /></label>
          <label>Region<input value={form.region} onChange={(e) => setForm({ ...form, region: e.target.value })} placeholder="ap-south-1" /></label>
          <label>Platform<select value={form.platform} onChange={(e) => setForm({ ...form, platform: e.target.value })}><option value="ose">OpenShift</option><option value="k8s">Kubernetes</option><option value="podman">Podman on VM</option><option value="eks">Amazon EKS</option><option value="gke">Google GKE</option><option value="aks">Azure AKS</option></select></label>
          <label>Description<input value={form.description} onChange={(e) => setForm({ ...form, description: e.target.value })} /></label>
        </div>
        <button className="primary" onClick={create}>Add center</button>
      </section>
      <table>
        <thead><tr><th>Name</th><th>Region</th><th>Platform</th><th>Key fingerprint</th><th>Created</th><th></th></tr></thead>
        <tbody>{list.map((c) => (
          <tr key={c.name}><td>{c.name}</td><td>{c.region}</td><td>{c.platform}</td><td><code>{c.keyFingerprint ?? '—'}</code></td><td>{fmtTime(c.createdAt)}</td>
            <td className="right"><a href={location.hash} onClick={() => rotate(c.name)}>Rotate key</a> · <a href={location.hash} onClick={() => remove(c.name)}>Delete</a></td></tr>
        ))}</tbody>
      </table>
    </>
  );
}

export function SecretsPage() {
  const me = useMe();
  const [list, setList] = useState([]);
  const [org, setOrg] = useState(me.org || 'default');
  const [form, setForm] = useState({ bu: '', name: '', value: '', description: '' });
  const [shown, setShown] = useState({});
  const [err, setErr] = useState('');
  const load = () => api('GET', '/v1/secrets').then(setList).catch((e) => setErr(e.message));
  useEffect(() => { load(); }, []);
  const bus = editableBUs(me, org);
  const path = (s) => `/v1/secrets/${s.org}/${s.bu}/${encodeURIComponent(s.name)}`;
  const save = async () => {
    try {
      await api('PUT', path({ org, bu: form.bu, name: form.name }), { value: form.value, description: form.description });
      setForm({ ...form, name: '', value: '', description: '' }); setErr(''); load();
    } catch (e) { setErr(e.message); }
  };
  const remove = async (s) => {
    if (!confirm(`Delete secret ${s.name} of ${s.org}/${s.bu}? Jobs that use it will fail.`)) return;
    try { await api('DELETE', path(s)); load(); } catch (e) { setErr(e.message); }
  };
  const reveal = async (s) => {
    const k = `${s.org}/${s.bu}/${s.name}`;
    if (shown[k] !== undefined) { setShown({ ...shown, [k]: undefined }); return; }
    try { const r = await api('GET', `${path(s)}/value`); setShown({ ...shown, [k]: r.value }); } catch (e) { setErr(e.message); }
  };
  const rows = list.filter((s) => !me.appOwner || s.org === org);
  return (
    <>
      <header><h1>Secrets</h1></header>
      <p className="muted">Each business unit has its own secrets; a job can only use the secrets of its own BU, as <code>{'${secret:NAME}'}</code> or in fields ending in <code>Secret</code>. Values are encrypted with a key of their own per ORG and are released only to the worker running a job that needs them.
        {me.appOwner ? ' As App owner you can set, replace and delete tenant secrets, but never read their values.' : ' BU viewers and client admins can read values (each read is logged); BU editors can set and replace them.'}
        {' '}Values that must never leave a data center go in the center's local secrets file (<code>{'${local:NAME}'}</code>).</p>
      {err && <div className="error">{err}</div>}
      {me.appOwner && (
        <div className="filters"><label>ORG<select value={org} onChange={(e) => { setOrg(e.target.value); setForm({ ...form, bu: '' }); }}>
          {(me.orgs ?? []).map((o) => <option key={o.name} value={o.name}>{o.displayName || o.name}</option>)}</select></label></div>
      )}
      {bus.length > 0 && (
        <section>
          <div className="grid">
            <label>Business unit<select value={form.bu} onChange={(e) => setForm({ ...form, bu: e.target.value })}><option value="" disabled>choose…</option>{bus.map((b) => <option key={b}>{b}</option>)}</select></label>
            <label>Name<input value={form.name} onChange={(e) => setForm({ ...form, name: e.target.value })} placeholder="api-token" /></label>
            <label>Value<input type="password" autoComplete="new-password" value={form.value} onChange={(e) => setForm({ ...form, value: e.target.value })} /></label>
            <label>Description<input value={form.description} onChange={(e) => setForm({ ...form, description: e.target.value })} /></label>
          </div>
          <button className="primary" onClick={save} disabled={!form.bu || !form.name || !form.value}>Save secret</button>
          <span className="muted"> Saving an existing name replaces its value.</span>
        </section>
      )}
      <table>
        <thead><tr><th>Name</th><th>BU</th><th>Description</th><th>Updated</th><th>Value</th><th></th></tr></thead>
        <tbody>{rows.map((s) => {
          const k = `${s.org}/${s.bu}/${s.name}`;
          return (
            <tr key={k}><td><code>{s.name}</code>{s.legacy && <span className="muted small"> (from 0.2)</span>}</td><td>{s.bu}</td><td>{s.description}</td><td>{fmtTime(s.updatedAt)}</td>
              <td>{s.canRead ? (shown[k] !== undefined ? <><code className="secret">{shown[k]}</code> <a href={location.hash} onClick={() => reveal(s)}>Hide</a></> : <a href={location.hash} onClick={() => reveal(s)}>Reveal</a>)
                : <span className="muted">{me.appOwner ? 'hidden from App owner' : 'hidden'}</span>}</td>
              <td className="right">{s.canEdit && <a href={location.hash} onClick={() => remove(s)}>Delete</a>}</td></tr>
          );
        })}
        {!rows.length && <tr><td colSpan="6" className="muted">No secrets yet.</td></tr>}
        </tbody>
      </table>
    </>
  );
}
