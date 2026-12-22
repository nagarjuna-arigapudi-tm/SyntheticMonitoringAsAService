import React, { useEffect, useState } from 'react';
import { api, fmtTime, ago } from './api.js';
import { useMe, can, editableBUs } from './session.js';

const API_METRICS = ['duration_ms', 'dns_ms', 'connect_ms', 'tls_ms', 'ttfb_ms', 'download_ms', 'status_code', 'response_bytes', 'cert_expiry_days', 'assertions', 'extracted'];
const UI_METRICS = ['step_duration_ms', 'journey_duration_ms', 'page_timing', 'network', 'frames', 'errors'];
const SOURCES = ['status', 'latency', 'jsonpath', 'header', 'body', 'certExpiryDays'];
const OPS = ['eq', 'ne', 'gt', 'gte', 'lt', 'lte', 'contains', 'notContains', 'matches', 'exists', 'notExists'];

const UI_TEMPLATE = [
  { name: 'open', action: 'goto', url: 'https://example.com/login', waitUntil: 'load' },
  { name: 'username', action: 'fill', selector: { type: 'css', value: '#username' }, valueSecret: 'app-user' },
  { name: 'password', action: 'fill', selector: { type: 'xpath', value: "//input[@type='password']" }, valueSecret: 'app-password' },
  { name: 'sign in', action: 'click', selector: { type: 'role', value: 'button', name: 'Sign in' } },
  { name: 'dashboard', action: 'waitForUrl', url: '/dashboard', timeoutMs: 20000 },
  { name: 'orders widget', action: 'waitForResponse', urlPattern: '/api/orders', status: 200 },
  { name: 'widget shows data', action: 'assertVisible', selector: { type: 'testid', value: 'orders-table' } },
];

const blankJob = () => ({
  name: '', description: '', type: 'api', enabled: true,
  schedule: { intervalSeconds: 60 }, centers: [], timeoutMs: 30000, maxAttempts: 2,
  api: { method: 'GET', url: 'https://', headers: {}, tls: { minVersion: 'TLSv1.2' }, extract: [] },
  ui: { browser: 'chromium', steps: UI_TEMPLATE, network: { widgets: [] } },
  assertions: [{ name: 'status is 200', source: 'status', op: 'eq', value: 200 }],
  metrics: [], labels: {}, sinks: [{ type: 'prometheus_remote_write', url: '', auth: { type: 'none' } }],
});

function Status({ s }) {
  return <span className={`badge ${s}`}>{s}</span>;
}

export function JobsPage() {
  const me = useMe();
  const [jobs, setJobs] = useState(null);
  const [bu, setBu] = useState('');
  const [org, setOrg] = useState('');
  const [err, setErr] = useState('');
  const load = () => api('GET', '/v1/jobs').then(setJobs).catch((e) => setErr(e.message));
  useEffect(() => { load(); }, []);
  const toggle = async (j) => {
    try { await api('PUT', `/v1/jobs/${j.id}`, { ...j, enabled: !j.enabled }); load(); } catch (e) { setErr(e.message); }
  };
  const remove = async (j) => {
    if (!confirm(`Delete job ${j.name}?`)) return;
    try { await api('DELETE', `/v1/jobs/${j.id}`); load(); } catch (e) { setErr(e.message); }
  };
  const all = jobs ?? [];
  const orgs = [...new Set(all.map((j) => j.org))].sort();
  const bus = [...new Set(all.filter((j) => !org || j.org === org).map((j) => j.bu))].sort();
  const shown = all.filter((j) => (!org || j.org === org) && (!bu || j.bu === bu));
  const showOrg = me.appOwner;
  return (
    <>
      <header><h1>Monitoring jobs</h1>{can.createJobs(me) && <a className="btn primary" href="#/jobs/new">New job</a>}</header>
      <p className="muted">{me.appOwner ? 'All ORGs. As App owner you can change any job but never read tenant secret values.'
        : `Jobs of ${me.orgDisplayName} you can see. Open a job for its report.`}</p>
      {err && <div className="error">{err}</div>}
      <div className="filters">
        {showOrg && <label>ORG<select value={org} onChange={(e) => { setOrg(e.target.value); setBu(''); }}><option value="">all</option>{orgs.map((o) => <option key={o}>{o}</option>)}</select></label>}
        <label>Business unit<select value={bu} onChange={(e) => setBu(e.target.value)}><option value="">all</option>{bus.map((b) => <option key={b}>{b}</option>)}</select></label>
      </div>
      <table>
        <thead><tr><th>Name</th>{showOrg && <th>ORG</th>}<th>BU</th><th>Type</th><th>Schedule</th><th>Centers</th><th>Enabled</th><th></th></tr></thead>
        <tbody>
          {shown.map((j) => {
            const ed = can.edit(me, j.org, j.bu);
            return (
              <tr key={j.id}>
                <td><a href={`#/jobs/${j.id}`}>{j.name}</a> {j.public && <span className="badge public" title="Report readable by anyone with the link">public</span>}<div className="muted">{j.description}</div></td>
                {showOrg && <td>{j.org}</td>}
                <td>{j.bu}</td>
                <td>{j.type.toUpperCase()}</td>
                <td>{j.schedule.cron ? <code>{j.schedule.cron}</code> : `every ${j.schedule.intervalSeconds}s`}</td>
                <td>{j.centers.join(', ')}</td>
                <td><input type="checkbox" checked={j.enabled} disabled={!ed} onChange={() => toggle(j)} /></td>
                <td className="right">{ed ? <><a href={`#/jobs/${j.id}/edit`}>Edit</a> · <a onClick={() => remove(j)} href={location.hash}>Delete</a></> : <a href={`#/jobs/${j.id}`}>View</a>}</td>
              </tr>
            );
          })}
          {jobs && !shown.length && <tr><td colSpan="8" className="muted">No jobs here yet.</td></tr>}
        </tbody>
      </table>
    </>
  );
}

function PublishBox({ job, onChange }) {
  const [err, setErr] = useState('');
  const link = job.public && job.publicId ? `${location.origin}${location.pathname}#/public/${job.publicId}` : '';
  const set = async (pub) => {
    if (pub && !confirm('Make this report readable by anyone with the link? It shows the job name, description, centers and run results (status and timings), never configuration or secrets.')) return;
    try { await api('PUT', `/v1/jobs/${job.id}/public`, { public: pub }); onChange(); } catch (e) { setErr(e.message); }
  };
  return (
    <section>
      <h3>Report visibility</h3>
      {err && <div className="error">{err}</div>}
      {job.public ? (
        <>
          <p>This report is <b>public</b>: anyone with the link can read it without signing in.</p>
          <div className="row"><input readOnly value={link} /><button className="small" onClick={() => navigator.clipboard?.writeText(link)}>Copy</button><a className="btn small" href={link} target="_blank" rel="noreferrer">Open</a></div>
          <p><button onClick={() => set(false)}>Make private</button> <span className="muted">The link stops working; making it public again gives a new link.</span></p>
        </>
      ) : (
        <p>Only users with a role on BU <b>{job.bu}</b> can see this report. <button onClick={() => set(true)}>Make public…</button></p>
      )}
    </section>
  );
}

export function JobDetail({ id }) {
  const me = useMe();
  const [job, setJob] = useState(null);
  const [tick, setTick] = useState(0);
  const [runs, setRuns] = useState([]);
  const [open, setOpen] = useState(null);
  const [err, setErr] = useState('');
  useEffect(() => {
    const load = () => Promise.all([api('GET', `/v1/jobs/${id}`), api('GET', `/v1/jobs/${id}/runs?limit=50`)])
      .then(([j, r]) => { setJob(j); setRuns(r); }).catch((e) => setErr(e.message));
    load();
    const t = setInterval(load, 5000);
    return () => clearInterval(t);
  }, [id, tick]);
  if (err) return <div className="error">{err}</div>;
  if (!job) return <p className="muted">Loading…</p>;
  return (
    <>
      <header><h1>{job.name} {job.public && <span className="badge public">public</span>}</h1>{can.edit(me, job.org, job.bu) && <a className="btn" href={`#/jobs/${id}/edit`}>Edit</a>}</header>
      <p className="muted">{me.appOwner && <>ORG {job.org} · </>}BU {job.bu} · {job.type.toUpperCase()} · {job.schedule.cron || `every ${job.schedule.intervalSeconds}s`} · centers: {job.centers.join(', ')} · version {job.version}</p>
      {!can.edit(me, job.org, job.bu) && <details><summary className="muted">Configuration (read only)</summary><pre>{JSON.stringify(job, null, 2)}</pre></details>}
      {can.admin(me, job.org) && <PublishBox job={job} onChange={() => setTick(tick + 1)} />}
      <h2>Recent runs</h2>
      <table>
        <thead><tr><th>Scheduled</th><th>Center</th><th>Status</th><th>Attempt</th><th>Worker</th><th>Duration</th><th>Error</th></tr></thead>
        <tbody>
          {runs.map((r) => {
            const res = r.result ?? {};
            return (
              <React.Fragment key={r.id}>
                <tr onClick={() => setOpen(open === r.id ? null : r.id)} className="clickable">
                  <td>{fmtTime(r.scheduledAt)}</td><td>{r.center}</td><td><Status s={r.status} /></td>
                  <td>{r.attempt}</td><td>{r.worker || '—'}</td>
                  <td>{res.durationMs ? `${Math.round(res.durationMs)} ms` : '—'}</td>
                  <td className="err">{r.error}</td>
                </tr>
                {open === r.id && <tr><td colSpan="7"><pre>{JSON.stringify(res, null, 2)}</pre></td></tr>}
              </React.Fragment>
            );
          })}
        </tbody>
      </table>
    </>
  );
}

function KV({ value, onChange, placeholder }) {
  const [text, setText] = useState(Object.entries(value ?? {}).map(([k, v]) => `${k}=${v}`).join('\n'));
  return (
    <textarea rows={3} placeholder={placeholder} value={text} onChange={(e) => {
      setText(e.target.value);
      const o = {};
      for (const line of e.target.value.split('\n')) {
        const i = line.indexOf('=');
        if (i > 0) o[line.slice(0, i).trim()] = line.slice(i + 1).trim();
      }
      onChange(o);
    }} />
  );
}

function JsonField({ value, onChange, rows = 8 }) {
  const [text, setText] = useState(JSON.stringify(value ?? null, null, 2));
  const [bad, setBad] = useState(false);
  return (
    <>
      <textarea className={`mono ${bad ? 'bad' : ''}`} rows={rows} value={text} onChange={(e) => {
        setText(e.target.value);
        try { onChange(JSON.parse(e.target.value)); setBad(false); } catch { setBad(true); }
      }} />
      {bad && <div className="hint err">Invalid JSON</div>}
    </>
  );
}

function Rows({ items, onChange, cols, blank }) {
  const set = (i, k, v) => onChange(items.map((x, j) => (j === i ? { ...x, [k]: v } : x)));
  return (
    <div className="rows">
      {items.map((it, i) => (
        <div className="row" key={i}>
          {cols.map(([k, label, opts]) => opts
            ? <select key={k} value={it[k] ?? ''} onChange={(e) => set(i, k, e.target.value)}>{opts.map((o) => <option key={o}>{o}</option>)}</select>
            : <input key={k} placeholder={label} value={it[k] ?? ''} onChange={(e) => set(i, k, e.target.value)} />)}
          <button className="small" onClick={() => onChange(items.filter((_, j) => j !== i))}>✕</button>
        </div>
      ))}
      <button className="small" onClick={() => onChange([...items, blank()])}>+ add</button>
    </div>
  );
}

function coerce(v) {
  if (v === '' || v === undefined) return v;
  if (!Number.isNaN(Number(v)) && String(v).trim() !== '') return Number(v);
  if (v === 'true' || v === 'false') return v === 'true';
  return v;
}

export function JobEditor({ id }) {
  const me = useMe();
  const [job, setJob] = useState(id ? null : { ...blankJob(), org: me.org || 'default', bu: '' });
  const [centers, setCenters] = useState([]);
  const [secrets, setSecrets] = useState([]);
  const [raw, setRaw] = useState(false);
  const [msg, setMsg] = useState({});
  useEffect(() => {
    api('GET', '/v1/centers').then(setCenters).catch(() => {});
    api('GET', '/v1/secrets').then(setSecrets).catch(() => {});
    if (id) api('GET', `/v1/jobs/${id}`).then((j) => setJob({ ...blankJob(), ...j, api: j.api ?? blankJob().api, ui: j.ui ?? blankJob().ui })).catch((e) => setMsg({ err: e.message }));
  }, [id]);
  useEffect(() => {
    if (id || !job || job.bu) return;
    const c = editableBUs(me, job.org);
    if (c.length === 1) setJob((j) => ({ ...j, bu: c[0] }));
  }, [job?.org]);
  if (!job) return <p className="muted">Loading…</p>;
  const set = (patch) => setJob({ ...job, ...patch });
  const payload = () => {
    const p = { ...job, assertions: (job.assertions ?? []).map((a) => ({ ...a, value: coerce(a.value) })) };
    if (p.type === 'api') delete p.ui; else delete p.api;
    for (const k of ['id', 'createdAt', 'updatedAt', 'secrets', 'publicId']) delete p[k];
    return p;
  };
  const validate = async () => {
    try { const r = await api('POST', '/v1/jobs/validate', payload()); setMsg({ ok: `Valid. Secrets used: ${r.secrets?.join(', ') || 'none'}` }); }
    catch (e) { setMsg({ err: e.message }); }
  };
  const save = async () => {
    try {
      const r = id ? await api('PUT', `/v1/jobs/${id}`, payload()) : await api('POST', '/v1/jobs', payload());
      location.hash = `#/jobs/${r.id}`;
    } catch (e) { setMsg({ err: e.message }); }
  };
  const metricChoices = job.type === 'api' ? API_METRICS : UI_METRICS;
  const buChoices = editableBUs(me, job.org);
  const scopeSecrets = secrets.filter((s) => s.org === job.org && s.bu === job.bu);
  const sched = job.schedule.cron !== undefined && job.schedule.cron !== null && !job.schedule.intervalSeconds ? 'cron' : 'interval';

  return (
    <>
      <header>
        <h1>{id ? `Edit ${job.name}` : 'New monitoring job'}</h1>
        <label className="inline"><input type="checkbox" checked={raw} onChange={(e) => setRaw(e.target.checked)} /> Edit as JSON (same as the API)</label>
      </header>
      {raw ? (
        <section><JsonField rows={30} value={payload()} onChange={(v) => setJob({ ...blankJob(), ...v })} /></section>
      ) : (
        <>
          <section>
            <h2>1 · What to monitor</h2>
            <div className="grid">
              {me.appOwner && (
                <label>ORG<select value={job.org} disabled={!!id && !me.appOwner} onChange={(e) => set({ org: e.target.value, bu: '' })}>
                  {(me.orgs ?? []).map((o) => <option key={o.name} value={o.name}>{o.displayName || o.name}</option>)}
                </select></label>
              )}
              <label>Business unit<select value={job.bu} onChange={(e) => set({ bu: e.target.value })}>
                <option value="" disabled>choose…</option>
                {buChoices.map((b) => <option key={b}>{b}</option>)}
              </select></label>
              <label>Name<input value={job.name} onChange={(e) => set({ name: e.target.value })} placeholder="payments-api-health" /></label>
              <label>Type
                <select value={job.type} onChange={(e) => set({ type: e.target.value, metrics: [] })}>
                  <option value="api">API endpoint</option><option value="ui">UI journey (Playwright)</option>
                </select>
              </label>
              <label className="wide">Description<input value={job.description ?? ''} onChange={(e) => set({ description: e.target.value })} /></label>
            </div>
            {job.type === 'api' ? (
              <div className="grid">
                <label>Method<select value={job.api.method} onChange={(e) => set({ api: { ...job.api, method: e.target.value } })}>{['GET', 'POST', 'PUT', 'PATCH', 'DELETE', 'HEAD'].map((m) => <option key={m}>{m}</option>)}</select></label>
                <label className="wide">URL<input value={job.api.url} onChange={(e) => set({ api: { ...job.api, url: e.target.value } })} /></label>
                <label className="wide">Headers (JSON; use {'${secret:NAME}'} for secrets)<JsonField rows={3} value={job.api.headers} onChange={(v) => set({ api: { ...job.api, headers: v } })} /></label>
                <label className="wide">Body (optional)<textarea rows={3} value={typeof job.api.body === 'string' ? job.api.body : job.api.body ? JSON.stringify(job.api.body) : ''} onChange={(e) => set({ api: { ...job.api, body: e.target.value || undefined } })} /></label>
                <label>Min TLS<select value={job.api.tls?.minVersion ?? ''} onChange={(e) => set({ api: { ...job.api, tls: { ...job.api.tls, minVersion: e.target.value || undefined } } })}><option value="">default</option><option>TLSv1.2</option><option>TLSv1.3</option></select></label>
                <label>Max TLS<select value={job.api.tls?.maxVersion ?? ''} onChange={(e) => set({ api: { ...job.api, tls: { ...job.api.tls, maxVersion: e.target.value || undefined } } })}><option value="">default</option><option>TLSv1.2</option><option>TLSv1.3</option></select></label>
                <label className="inline"><input type="checkbox" checked={!!job.api.tls?.insecureSkipVerify} onChange={(e) => set({ api: { ...job.api, tls: { ...job.api.tls, insecureSkipVerify: e.target.checked } } })} /> Skip certificate verification</label>
                <div className="wide"><div className="lbl">Extract JSON values (JSONPath)</div>
                  <Rows items={job.api.extract ?? []} onChange={(v) => set({ api: { ...job.api, extract: v } })} cols={[['name', 'name'], ['jsonPath', '$.data.count']]} blank={() => ({ name: '', jsonPath: '$.' })} />
                </div>
              </div>
            ) : (
              <div className="grid">
                <label>Browser<select value={job.ui.browser} onChange={(e) => set({ ui: { ...job.ui, browser: e.target.value } })}><option>chromium</option><option>firefox</option><option>webkit</option></select></label>
                <label>Basic-auth user secret<input value={job.ui.credentials?.usernameSecret ?? ''} onChange={(e) => set({ ui: { ...job.ui, credentials: { ...job.ui.credentials, usernameSecret: e.target.value } } })} /></label>
                <label>Basic-auth password secret<input value={job.ui.credentials?.passwordSecret ?? ''} onChange={(e) => set({ ui: { ...job.ui, credentials: { ...job.ui.credentials, passwordSecret: e.target.value } } })} /></label>
                <label className="wide">Journey steps — selector types: css, xpath, text, role, testid, label, placeholder, alt, title, id
                  <JsonField rows={16} value={job.ui.steps} onChange={(v) => set({ ui: { ...job.ui, steps: v } })} />
                </label>
                <label className="wide">Widget / query metrics (requests to time on the page)
                  <JsonField rows={4} value={job.ui.network} onChange={(v) => set({ ui: { ...job.ui, network: v } })} />
                </label>
              </div>
            )}
          </section>

          <section>
            <h2>2 · When and where</h2>
            <div className="grid">
              <label>Schedule
                <select value={sched} onChange={(e) => set({ schedule: e.target.value === 'cron' ? { cron: '*/5 * * * *' } : { intervalSeconds: 60 } })}>
                  <option value="interval">Every N seconds</option><option value="cron">Cron (UTC)</option>
                </select>
              </label>
              {sched === 'interval'
                ? <label>Interval (s)<input type="number" min="10" value={job.schedule.intervalSeconds} onChange={(e) => set({ schedule: { intervalSeconds: Number(e.target.value) } })} /></label>
                : <label>Cron<input value={job.schedule.cron} onChange={(e) => set({ schedule: { cron: e.target.value } })} /></label>}
              <label>Timeout (ms)<input type="number" value={job.timeoutMs} onChange={(e) => set({ timeoutMs: Number(e.target.value) })} /></label>
              <label>Max attempts<input type="number" min="1" value={job.maxAttempts} onChange={(e) => set({ maxAttempts: Number(e.target.value) })} /></label>
              <div className="wide"><div className="lbl">Monitoring centers</div>
                {centers.map((c) => (
                  <label key={c.name} className="inline"><input type="checkbox" checked={job.centers.includes(c.name)}
                    onChange={(e) => set({ centers: e.target.checked ? [...job.centers, c.name] : job.centers.filter((x) => x !== c.name) })} /> {c.name} <span className="muted">{c.region}</span></label>
                ))}
                {!centers.length && <span className="muted">No centers yet — add one under Monitoring centers.</span>}
              </div>
              <label className="inline"><input type="checkbox" checked={job.enabled} onChange={(e) => set({ enabled: e.target.checked })} /> Enabled</label>
            </div>
          </section>

          <section>
            <h2>3 · Checks and metrics</h2>
            {job.type === 'api' && (
              <>
                <div className="lbl">Assertions</div>
                <Rows items={job.assertions ?? []} onChange={(v) => set({ assertions: v })}
                  cols={[['name', 'name'], ['source', 'source', SOURCES], ['path', 'path / header'], ['op', 'op', OPS], ['value', 'expected']]}
                  blank={() => ({ name: '', source: 'jsonpath', path: '$.', op: 'eq', value: '' })} />
              </>
            )}
            <div className="lbl">Metrics to collect (none selected = all)</div>
            <div>{metricChoices.map((m) => (
              <label key={m} className="inline"><input type="checkbox" checked={job.metrics?.includes(m) ?? false}
                onChange={(e) => set({ metrics: e.target.checked ? [...(job.metrics ?? []), m] : job.metrics.filter((x) => x !== m) })} /> {m}</label>
            ))}</div>
          </section>

          <section>
            <h2>4 · Labels and destinations</h2>
            <div className="grid">
              <label className="wide">Labels applied to every metric (key=value per line)<KV value={job.labels} onChange={(v) => set({ labels: v })} placeholder={'team=payments\nenv=prod'} /></label>
            </div>
            <div className="lbl">Metric endpoints</div>
            <Rows items={(job.sinks ?? []).map((s) => ({ ...s, url: s.type === 'file' ? s.path : s.url, authType: s.auth?.type ?? 'none', u: s.auth?.usernameSecret, p: s.auth?.passwordSecret ?? s.auth?.tokenSecret }))}
              onChange={(v) => set({ sinks: v.map(({ authType, u, p, ...s }) => ({ ...s, ...(s.type === 'file' ? { path: s.url, url: undefined } : { path: undefined }), auth: authType === 'none' ? undefined : authType === 'basic' ? { type: 'basic', usernameSecret: u, passwordSecret: p } : { type: authType, tokenSecret: p, headerName: s.headerName } })) })}
              cols={[['type', 'type', ['prometheus_remote_write', 'otlp', 'file']], ['url', 'URL (or file path)'], ['authType', 'auth', ['none', 'basic', 'bearer']], ['u', 'user secret'], ['p', 'password/token secret']]}
              blank={() => ({ type: 'prometheus_remote_write', url: '', authType: 'none' })} />
            <p className="hint">Secrets of BU {job.bu || '…'}: {scopeSecrets.map((s) => s.name).join(', ') || 'none'} (add them under Secrets). A job can only use its own BU's secrets. Vault or cloud secret-manager references work only where the App owner allowed their prefix for your ORG; sinks must be public https endpoints unless the App owner allowed more.</p>
          </section>
        </>
      )}
      {msg.err && <div className="error">{msg.err}</div>}
      {msg.ok && <div className="ok">{msg.ok}</div>}
      <div className="actions"><button onClick={validate}>Validate</button><button className="primary" onClick={save}>Save job</button></div>
    </>
  );
}

export { Status, ago };
