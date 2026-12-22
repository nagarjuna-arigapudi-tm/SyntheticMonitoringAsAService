import React, { useEffect, useState } from 'react';
import { api, token, fmtTime } from './api.js';

// Cloud page: Kubernetes clusters on AWS / GCP / Azure (deploy targets),
// one-step onboarding of monitoring centers, package download and the
// deployment history with live rollout status.

const PROVIDERS = {
  aws: { label: 'Amazon EKS', fields: [['cluster', 'Cluster name', 'prod-eu'], ['region', 'Region', 'eu-west-1']] },
  gcp: { label: 'Google GKE', fields: [['cluster', 'Cluster name', 'centers'], ['region', 'Location', 'europe-west4'], ['project', 'Project', 'synmon-prod']] },
  azure: { label: 'Azure AKS', fields: [['cluster', 'Cluster name', 'centers-weu'], ['resourceGroup', 'Resource group', 'centers'], ['subscription', 'Subscription id', '']] },
  kubernetes: { label: 'Other Kubernetes', fields: [['endpoint', 'API server URL', 'https://k8s.example.com:6443'], ['caData', 'CA (base64 PEM)', '']] },
};

const CRED_FIELDS = {
  aws: [['roleArn', 'Role to assume (optional)', 'arn:aws:iam::<acct>:role/synmon-deployer'], ['externalId', 'External id (optional)', ''],
    ['accessKeyIdSecret', 'Access key id secret', ''], ['secretAccessKeySecret', 'Secret access key secret', '']],
  gcp: [['serviceAccountKeySecret', 'Service account key secret', '']],
  azure: [['tenantId', 'Tenant id', ''], ['clientId', 'Client id', ''], ['clientSecretSecret', 'Client secret secret', '']],
  kubernetes: [['tokenSecret', 'Service-account token secret', 'k8s-deployer-token']],
};

const emptyTarget = { name: '', provider: 'aws', registry: '', privateEndpoint: false, description: '', credentials: { source: 'workload' } };

async function download(path, body, fallbackName) {
  const res = await fetch(path, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json', ...(token.get() ? { Authorization: `Bearer ${token.get()}` } : {}) },
    body: JSON.stringify(body),
  });
  if (!res.ok) {
    const t = await res.text();
    let msg = t;
    try { msg = JSON.parse(t).error ?? t; } catch { /* plain text */ }
    throw new Error(msg);
  }
  const cd = res.headers.get('Content-Disposition') ?? '';
  const name = /filename="([^"]+)"/.exec(cd)?.[1] ?? fallbackName;
  const url = URL.createObjectURL(await res.blob());
  const a = document.createElement('a');
  a.href = url; a.download = name; a.click();
  setTimeout(() => URL.revokeObjectURL(url), 1000);
}

function Status({ s }) {
  const cls = { applied: 'succeeded', validated: 'running', removed: 'pending', packaged: 'assigned', failed: 'failed' }[s] ?? '';
  return <span className={`badge ${cls}`}>{s}</span>;
}

function TargetForm({ onSaved, onError, edit }) {
  const [t, setT] = useState(edit ?? emptyTarget);
  useEffect(() => { setT(edit ?? emptyTarget); }, [edit]);
  const p = PROVIDERS[t.provider];
  const set = (k, v) => setT({ ...t, [k]: v });
  const setCred = (k, v) => setT({ ...t, credentials: { ...t.credentials, [k]: v } });
  const save = async () => {
    try {
      const body = { ...t };
      if (t.provider === 'kubernetes') body.credentials = { ...t.credentials, source: 'secrets' };
      await api('PUT', `/v1/deploy/targets/${encodeURIComponent(t.name)}`, body);
      setT(emptyTarget); onSaved();
    } catch (e) { onError(e.message); }
  };
  const source = t.provider === 'kubernetes' ? 'secrets' : t.credentials.source;
  return (
    <section>
      <h3>{edit ? `Edit target ${edit.name}` : 'Add a cluster'}</h3>
      <div className="grid">
        <label>Name<input value={t.name} disabled={!!edit} onChange={(e) => set('name', e.target.value)} placeholder="eks-eu-prod" /></label>
        <label>Provider<select value={t.provider} onChange={(e) => setT({ ...t, provider: e.target.value, credentials: { source: 'workload' } })}>
          {Object.entries(PROVIDERS).map(([k, v]) => <option key={k} value={k}>{v.label}</option>)}</select></label>
        {p.fields.map(([k, label, ph]) => (
          <label key={k}>{label}<input value={t[k] ?? ''} placeholder={ph} onChange={(e) => set(k, e.target.value)} /></label>
        ))}
        <label>Image registry (optional)<input value={t.registry ?? ''} onChange={(e) => set('registry', e.target.value)} placeholder="<acct>.dkr.ecr.<region>.amazonaws.com/synmon" /></label>
        {t.provider !== 'aws' && t.provider !== 'kubernetes' && (
          <label>Private endpoint<select value={String(!!t.privateEndpoint)} onChange={(e) => set('privateEndpoint', e.target.value === 'true')}><option value="false">no</option><option value="true">yes</option></select></label>
        )}
        {t.provider !== 'kubernetes' && (
          <label>Credentials<select value={source} onChange={(e) => setCred('source', e.target.value)}>
            <option value="workload">Workload identity (recommended)</option><option value="secrets">Stored secrets</option></select></label>
        )}
        {CRED_FIELDS[t.provider].filter(([k]) => source === 'secrets' || k === 'roleArn' || k === 'externalId' || (t.provider === 'azure' && k === 'clientId'))
          .map(([k, label, ph]) => (
            <label key={k}>{label}<input value={t.credentials[k] ?? ''} placeholder={ph} onChange={(e) => setCred(k, e.target.value)} /></label>
          ))}
        <label className="wide">Description<input value={t.description ?? ''} onChange={(e) => set('description', e.target.value)} /></label>
      </div>
      <p className="hint">Workload identity uses the orchestrator's own cloud identity (IRSA / EKS Pod Identity, GKE Workload Identity, Azure Workload Identity), so no cloud credential is stored. "Secret" fields take synmon secret names — internal, <code>vault:</code>, <code>aws-sm:</code>, <code>gcp-sm:</code> or <code>azure-kv:</code>. The cluster needs <code>deploy/kubernetes/target-cluster/deployer-rbac.yaml</code>.</p>
      <button className="primary" onClick={save} disabled={!t.name}>{edit ? 'Save target' : 'Add target'}</button>
    </section>
  );
}

function OnboardForm({ targets, defaults, onDone, onError }) {
  const [f, setF] = useState({ center: '', target: '', region: '', replicas: '', capacity: '', cpu: '', memory: '', autoscaleMax: '', spotNodes: false, externalSecret: false, workloadIdentity: '' });
  const [busy, setBusy] = useState('');
  const set = (k, v) => setF({ ...f, [k]: v });
  const options = () => {
    const o = {};
    if (f.replicas) o.replicas = Number(f.replicas);
    if (f.capacity) o.capacity = Number(f.capacity);
    if (f.cpu) o.cpu = f.cpu;
    if (f.memory) o.memory = f.memory;
    if (f.autoscaleMax) o.autoscale = { min: Number(f.replicas || 2), max: Number(f.autoscaleMax) };
    if (f.spotNodes) o.spotNodes = true;
    if (f.externalSecret) o.externalSecret = true;
    if (f.workloadIdentity) o.workloadIdentity = f.workloadIdentity;
    return o;
  };
  const go = async (mode) => {
    setBusy(mode);
    try {
      const body = { center: f.center, target: f.target, region: f.region, options: options() };
      if (mode === 'package') {
        if (!confirm('The package contains the center\'s shared key and client key. Download it?')) return;
        await download('/v1/onboard', { ...body, mode: 'package', format: 'script' }, `deploy-${f.center}.sh`);
      } else {
        const r = await api('POST', '/v1/onboard', { ...body, dryRun: mode === 'dry' });
        if (r.deployment?.status === 'failed') throw new Error(r.deployment.error);
      }
      onDone();
    } catch (e) { onError(e.message); } finally { setBusy(''); }
  };
  return (
    <section>
      <h3>Onboard a monitoring center</h3>
      <p className="hint">Registers the center, issues its shared key and a client certificate{defaults?.centerCA ? '' : ' (no center CA configured: none will be issued)'}, then deploys the workers; follow the rollout under Deployments. Liaison endpoints: {(defaults?.controllers ?? []).join(', ') || <span className="err">SYNMON_CENTER_CONTROLLERS not set</span>}</p>
      <div className="grid">
        <label>Center name<input value={f.center} onChange={(e) => set('center', e.target.value)} placeholder="frankfurt-eks" /></label>
        <label>Target cluster<select value={f.target} onChange={(e) => set('target', e.target.value)}><option value="">—</option>{targets.map((t) => <option key={t.name}>{t.name}</option>)}</select></label>
        <label>Region label<input value={f.region} onChange={(e) => set('region', e.target.value)} placeholder="(target region)" /></label>
        <label>Workers<input value={f.replicas} onChange={(e) => set('replicas', e.target.value)} placeholder="2" /></label>
        <label>Runs per worker<input value={f.capacity} onChange={(e) => set('capacity', e.target.value)} placeholder="4" /></label>
        <label>CPU / memory<input value={f.cpu && f.memory ? `${f.cpu}/${f.memory}` : f.cpu} onChange={(e) => { const [c, m] = e.target.value.split('/'); setF({ ...f, cpu: c ?? '', memory: m ?? '' }); }} placeholder="1/2Gi" /></label>
        <label>Autoscale up to<input value={f.autoscaleMax} onChange={(e) => set('autoscaleMax', e.target.value)} placeholder="(off)" /></label>
        <label>Spot / preemptible<select value={String(f.spotNodes)} onChange={(e) => set('spotNodes', e.target.value === 'true')}><option value="false">no</option><option value="true">yes</option></select></label>
        <label>Credentials via<select value={String(f.externalSecret)} onChange={(e) => set('externalSecret', e.target.value === 'true')}><option value="false">package Secret</option><option value="true">External Secrets / CSI</option></select></label>
        <label className="wide">Worker cloud identity (optional)<input value={f.workloadIdentity} onChange={(e) => set('workloadIdentity', e.target.value)} placeholder="IAM role ARN / GCP service account / Azure client id" /></label>
      </div>
      <div className="actions" style={{ justifyContent: 'flex-start' }}>
        <button onClick={() => go('dry')} disabled={!f.center || !f.target || !!busy}>{busy === 'dry' ? 'Validating…' : 'Validate (dry run)'}</button>
        <button className="primary" onClick={() => go('apply')} disabled={!f.center || !f.target || !!busy}>{busy === 'apply' ? 'Deploying…' : 'Onboard and deploy'}</button>
        <button onClick={() => go('package')} disabled={!f.center || !f.target || !!busy}>Onboard, download script</button>
      </div>
    </section>
  );
}

export function CloudPage() {
  const [targets, setTargets] = useState([]);
  const [deps, setDeps] = useState([]);
  const [info, setInfo] = useState(null);
  const [edit, setEdit] = useState(null);
  const [tests, setTests] = useState({});
  const [live, setLive] = useState({});
  const [err, setErr] = useState('');
  const load = () => Promise.all([api('GET', '/v1/deploy/targets'), api('GET', '/v1/deploy/deployments'), api('GET', '/v1/deploy/providers')])
    .then(([t, d, p]) => { setTargets(t); setDeps(d); setInfo(p); }).catch((e) => setErr(e.message));
  useEffect(() => { load(); }, []);
  const test = async (n) => {
    setTests({ ...tests, [n]: { pending: true } });
    try { setTests((x) => ({ ...x, [n]: null })); const r = await api('POST', `/v1/deploy/targets/${n}/test`); setTests((x) => ({ ...x, [n]: r })); } catch (e) { setErr(e.message); }
  };
  const removeTarget = async (n) => {
    if (!confirm(`Remove target ${n}? Deployed centers keep running.`)) return;
    try { await api('DELETE', `/v1/deploy/targets/${n}`); load(); } catch (e) { setErr(e.message); }
  };
  const refresh = async (id) => {
    try { const d = await api('GET', `/v1/deploy/deployments/${id}`); setLive({ ...live, [id]: d.rollout }); } catch (e) { setErr(e.message); }
  };
  const rotate = async (center) => {
    if (!confirm(`Issue a new key and client certificate for ${center} and redeploy it? Workers restart one at a time.`)) return;
    try { await api('POST', '/v1/deploy/rotate', { center }); load(); } catch (e) { setErr(e.message); }
  };
  const undeploy = async (d) => {
    if (!confirm(`Remove center ${d.center}'s workers from ${d.target}? The center stays registered.`)) return;
    const ns = confirm('Also delete namespace ' + d.namespace + '?');
    try { await api('POST', '/v1/deploy/undeploy', { center: d.center, target: d.target, options: { namespace: d.namespace }, deleteNamespace: ns }); load(); } catch (e) { setErr(e.message); }
  };
  const yaml = async (d) => {
    try { await download('/v1/deploy/package', { center: d.center, target: d.target, options: d.options, format: 'yaml' }, `synmon-center-${d.center}.yaml`); } catch (e) { setErr(e.message); }
  };
  return (
    <>
      <header><h1>Cloud</h1><span className="muted">Deploy monitoring centers to Kubernetes on AWS, Google Cloud and Azure</span></header>
      {err && <div className="error" onClick={() => setErr('')}>{err}</div>}
      <h2>Clusters</h2>
      <table>
        <thead><tr><th>Target</th><th>Provider</th><th>Cluster</th><th>Credentials</th><th>Connectivity</th><th></th></tr></thead>
        <tbody>{targets.map((t) => {
          const r = tests[t.name];
          return (
            <tr key={t.name}>
              <td><b>{t.name}</b>{t.description ? <div className="muted small">{t.description}</div> : null}</td>
              <td>{PROVIDERS[t.provider]?.label ?? t.provider}</td>
              <td><code>{t.cluster || t.endpoint}</code> <span className="muted small">{t.region || t.resourceGroup || ''}{t.project ? ` · ${t.project}` : ''}</span></td>
              <td>{t.credentials.source === 'workload' ? 'workload identity' : 'stored secrets'}{t.credentials.roleArn ? <div className="muted small">assumes {t.credentials.roleArn}</div> : null}</td>
              <td>{r === undefined ? <span className="muted">—</span> : r === null || r.pending ? 'testing…'
                : r.ok ? <span className="good">ok · {r.serverVersion}</span> : <span className="err" title={r.error}>{r.stage}: {String(r.error).slice(0, 90)}</span>}</td>
              <td className="right"><a href={location.hash} onClick={() => test(t.name)}>Test</a> · <a href={location.hash} onClick={() => setEdit(t)}>Edit</a> · <a href={location.hash} onClick={() => removeTarget(t.name)}>Remove</a></td>
            </tr>
          );
        })}
        {!targets.length && <tr><td colSpan="6" className="muted">No clusters yet.</td></tr>}</tbody>
      </table>
      <TargetForm edit={edit} onSaved={() => { setEdit(null); load(); }} onError={setErr} />
      <OnboardForm targets={targets} defaults={info?.defaults} onDone={load} onError={setErr} />
      <h2>Deployments</h2>
      <table>
        <thead><tr><th>When</th><th>Action</th><th>Center</th><th>Target</th><th>Namespace</th><th>Status</th><th>Rollout</th><th>Cert expires</th><th></th></tr></thead>
        <tbody>{deps.map((d) => {
          const ro = live[d.id];
          return (
            <tr key={d.id}>
              <td>{fmtTime(d.createdAt)}<div className="muted small">{d.principal}</div></td>
              <td>{d.action}</td><td>{d.center}</td><td>{d.target}</td><td><code>{d.namespace}</code></td>
              <td><Status s={d.status} />{d.error ? <div className="err small" title={d.error}>{d.error.slice(0, 120)}</div> : null}
                {d.notes?.length ? <div className="muted small" title={d.notes.join('\n')}>{d.notes.length} note(s)</div> : null}</td>
              <td>{ro ? (ro.complete ? <span className="good">{ro.ready}/{ro.replicas} ready</span> : <span className="warn">{ro.ready ?? 0}/{ro.replicas ?? '?'} {ro.message ?? ''}</span>)
                : d.status === 'applied' ? <a href={location.hash} onClick={() => refresh(d.id)}>check</a> : '—'}</td>
              <td>{d.certNotAfter ? fmtTime(d.certNotAfter) : '—'}</td>
              <td className="right">{d.status === 'applied' && <><a href={location.hash} onClick={() => yaml(d)}>YAML</a> · <a href={location.hash} onClick={() => rotate(d.center)}>Rotate</a> · <a href={location.hash} onClick={() => undeploy(d)}>Undeploy</a></>}</td>
            </tr>
          );
        })}
        {!deps.length && <tr><td colSpan="9" className="muted">Nothing deployed yet.</td></tr>}</tbody>
      </table>
    </>
  );
}
