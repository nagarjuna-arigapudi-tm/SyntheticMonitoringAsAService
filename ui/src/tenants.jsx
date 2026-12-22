import React, { useEffect, useState } from 'react';
import { api, fmtTime } from './api.js';
import { useMe, roleSummary } from './session.js';

const list = (s) => s.split(/[\s,]+/).map((x) => x.trim()).filter(Boolean);

function BUTable({ org, canManage, onChange, setErr }) {
  const [form, setForm] = useState({ name: '', description: '' });
  const add = async () => {
    try { await api('POST', `/v1/orgs/${org.name}/bus`, form); setForm({ name: '', description: '' }); onChange(); } catch (e) { setErr(e.message); }
  };
  const remove = async (b) => {
    if (!confirm(`Remove business unit ${b.name}? Only possible when it has no jobs and no secrets.`)) return;
    try { await api('DELETE', `/v1/orgs/${org.name}/bus/${b.name}`); onChange(); } catch (e) { setErr(e.message); }
  };
  return (
    <>
      <table className="compact">
        <thead><tr><th>Business unit</th><th>Edit group (SSO)</th><th>View group (SSO)</th><th>Created</th><th></th></tr></thead>
        <tbody>
          {org.bus.map((b) => (
            <tr key={b.name}><td><b>{b.name}</b><div className="muted">{b.description}</div></td><td><code>{b.editGroup}</code></td><td><code>{b.viewGroup}</code></td>
              <td>{fmtTime(b.createdAt)}{b.createdBy && <div className="muted small">{b.createdBy}</div>}</td>
              <td className="right">{canManage && <a href={location.hash} onClick={() => remove(b)}>Remove</a>}</td></tr>
          ))}
          {!org.bus.length && <tr><td colSpan="5" className="muted">No business units yet.</td></tr>}
        </tbody>
      </table>
      {canManage && (
        <div className="row add">
          <input placeholder="new BU name, e.g. payments" value={form.name} onChange={(e) => setForm({ ...form, name: e.target.value.toLowerCase() })} />
          <input placeholder="description" value={form.description} onChange={(e) => setForm({ ...form, description: e.target.value })} />
          <button className="primary" disabled={!form.name} onClick={add}>Add business unit</button>
        </div>
      )}
    </>
  );
}

/** Client admin: business units of the own ORG. */
export function BusinessUnitsPage() {
  const me = useMe();
  const [org, setOrg] = useState(null);
  const [err, setErr] = useState('');
  const load = () => api('GET', '/v1/orgs').then((o) => setOrg(o.find((x) => x.name === me.org))).catch((e) => setErr(e.message));
  useEffect(() => { load(); }, []);
  return (
    <>
      <header><h1>Business units · {me.orgDisplayName}</h1></header>
      <p className="muted">Each business unit has its own jobs, reports and secrets. After adding one, create its two groups in your SSO (names below) and add people:
        members of the <b>edit</b> group create, change and delete the BU's jobs, see its reports and set its secrets; members of the <b>view</b> group read its job configuration, reports and secret values.
        Client admins (group <code>{org?.effectiveClientAdminGroup}</code>) can do everything in the ORG.</p>
      {err && <div className="error">{err}</div>}
      {org && <section><BUTable org={org} canManage onChange={load} setErr={setErr} /></section>}
    </>
  );
}

const blankOrg = { name: '', displayName: '', claimValue: '', clientAdminGroup: '', secretRefPrefixes: '', sinkUrlPrefixes: '', disabled: false };

/** App owner: tenants and how SSO maps to roles. */
export function TenantsPage() {
  const [settings, setSettings] = useState(null);
  const [orgs, setOrgs] = useState([]);
  const [form, setForm] = useState(blankOrg);
  const [editing, setEditing] = useState(null);
  const [open, setOpen] = useState(null);
  const [err, setErr] = useState('');
  const [ok, setOk] = useState('');
  const load = () => Promise.all([api('GET', '/v1/tenancy/settings'), api('GET', '/v1/orgs')]).then(([s, o]) => { setSettings(s); setOrgs(o); }).catch((e) => setErr(e.message));
  useEffect(() => { load(); }, []);
  const saveSettings = async () => {
    try { setSettings(await api('PUT', '/v1/tenancy/settings', settings)); setOk('Settings saved. They apply to the next request of every user.'); setErr(''); load(); } catch (e) { setErr(e.message); }
  };
  const edit = (o) => { setEditing(o.name); setForm({ ...o, secretRefPrefixes: (o.secretRefPrefixes ?? []).join('\n'), sinkUrlPrefixes: (o.sinkUrlPrefixes ?? []).join('\n') }); };
  const saveOrg = async () => {
    const body = { ...form, secretRefPrefixes: list(form.secretRefPrefixes), sinkUrlPrefixes: list(form.sinkUrlPrefixes) };
    try {
      if (editing) await api('PUT', `/v1/orgs/${editing}`, body); else await api('POST', '/v1/orgs', body);
      setForm(blankOrg); setEditing(null); setErr(''); setOk(`ORG ${body.name} saved.`); load();
    } catch (e) { setErr(e.message); }
  };
  const removeOrg = async (o) => {
    if (!confirm(`Delete ORG ${o.name}? Only possible when it has no jobs and no secrets.`)) return;
    try { await api('DELETE', `/v1/orgs/${o.name}`); load(); } catch (e) { setErr(e.message); }
  };
  if (!settings) return err ? <div className="error">{err}</div> : <p className="muted">Loading…</p>;
  const s = settings;
  return (
    <>
      <header><h1>Tenants</h1></header>
      {err && <div className="error">{err}</div>}
      {ok && <div className="ok">{ok}</div>}
      <section>
        <h2>How sign-in maps to roles</h2>
        <p className="muted">A user's ORG is the value of the <b>{s.orgClaim}</b> claim in their SSO token; their role comes from the <b>{s.groupClaim}</b> claim.
          Members of <code>{s.appOwnerGroup || '(admin token only)'}</code> are App owners (set in the environment, not here). Use <code>{'{bu}'}</code> and optionally <code>{'{org}'}</code> in group names.</p>
        <div className="grid">
          <label>ORG claim<input value={s.orgClaim} onChange={(e) => setSettings({ ...s, orgClaim: e.target.value })} /></label>
          <label>Client admin group<input value={s.clientAdminGroup} onChange={(e) => setSettings({ ...s, clientAdminGroup: e.target.value })} /></label>
          <label>BU edit group<input value={s.buEditPattern} onChange={(e) => setSettings({ ...s, buEditPattern: e.target.value })} /></label>
          <label>BU view group<input value={s.buViewPattern} onChange={(e) => setSettings({ ...s, buViewPattern: e.target.value })} /></label>
        </div>
        <button className="primary" onClick={saveSettings}>Save settings</button>
      </section>

      <h2>ORGs</h2>
      <table>
        <thead><tr><th>ORG</th><th>Claim value</th><th>Client admin group</th><th>BUs</th><th>Limits</th><th></th></tr></thead>
        <tbody>
          {orgs.map((o) => (
            <React.Fragment key={o.name}>
              <tr>
                <td><b>{o.displayName || o.name}</b> <span className="muted">{o.name}</span>{o.disabled && <span className="badge failed">disabled</span>}</td>
                <td>{o.claimValue ? <code>{o.claimValue}</code> : <span className="muted">nobody signs in</span>}</td>
                <td><code>{o.effectiveClientAdminGroup}</code></td>
                <td><a href={location.hash} onClick={() => setOpen(open === o.name ? null : o.name)}>{o.bus.length} BU{o.bus.length === 1 ? '' : 's'}</a></td>
                <td className="small">secrets: {(o.secretRefPrefixes ?? []).join(', ') || 'own only'}<br />sinks: {(o.sinkUrlPrefixes ?? []).join(', ') || 'public https'}</td>
                <td className="right"><a href={location.hash} onClick={() => edit(o)}>Edit</a>{o.name !== 'default' && <> · <a href={location.hash} onClick={() => removeOrg(o)}>Delete</a></>}</td>
              </tr>
              {open === o.name && <tr><td colSpan="6"><BUTable org={o} canManage onChange={load} setErr={setErr} /></td></tr>}
            </React.Fragment>
          ))}
        </tbody>
      </table>

      <section>
        <h2>{editing ? `Edit ORG ${editing}` : 'Add an ORG'}</h2>
        <div className="grid">
          <label>Name (id)<input value={form.name} disabled={!!editing} onChange={(e) => setForm({ ...form, name: e.target.value.toLowerCase() })} placeholder="acme" /></label>
          <label>Display name<input value={form.displayName} onChange={(e) => setForm({ ...form, displayName: e.target.value })} placeholder="Acme Corp" /></label>
          <label>Value of the {s.orgClaim} claim<input value={form.claimValue} onChange={(e) => setForm({ ...form, claimValue: e.target.value })} placeholder="as your IdP sends it" /></label>
          <label>Client admin group (optional)<input value={form.clientAdminGroup} onChange={(e) => setForm({ ...form, clientAdminGroup: e.target.value })} placeholder={s.clientAdminGroup} /></label>
          <label className="wide">External secret references allowed (prefixes, one per line; * = any; empty = only the ORG's own secrets)
            <textarea rows={2} value={form.secretRefPrefixes} onChange={(e) => setForm({ ...form, secretRefPrefixes: e.target.value })} placeholder="vault:secret/data/acme/" /></label>
          <label className="wide">Metric sink URLs allowed (prefixes, one per line; * = any, incl. private networks and file sinks; empty = any public https endpoint)
            <textarea rows={2} value={form.sinkUrlPrefixes} onChange={(e) => setForm({ ...form, sinkUrlPrefixes: e.target.value })} placeholder="https://prometheus.acme.example.com/" /></label>
          <label className="inline"><input type="checkbox" checked={!!form.disabled} onChange={(e) => setForm({ ...form, disabled: e.target.checked })} /> Disabled (users lose access; jobs keep running)</label>
        </div>
        <button className="primary" disabled={!form.name} onClick={saveOrg}>{editing ? 'Save ORG' : 'Add ORG'}</button>
        {editing && <button onClick={() => { setEditing(null); setForm(blankOrg); }}>Cancel</button>}
      </section>
    </>
  );
}

/** Everyone: what the signed-in user may do, and why. */
export function AccessPage() {
  const me = useMe();
  const org = (me.orgs ?? []).find((o) => o.name === me.org);
  return (
    <>
      <header><h1>My access</h1></header>
      <section>
        <p>Signed in as <b>{me.subject || '(development mode)'}</b>{me.org && <> in ORG <b>{me.orgDisplayName}</b></>}.</p>
        <p>Role: <b>{roleSummary(me)}</b></p>
        {me.appOwner && <p className="muted">App owner: you run the platform and may change any job, BU or secret of any ORG. Secret values of tenants are never shown to you.</p>}
        {me.clientAdmin && <p className="muted">Client admin: every job, report and secret of {me.orgDisplayName}; you register business units and decide which reports are public.</p>}
        {org && (
          <table className="compact">
            <thead><tr><th>Business unit</th><th>Your access</th><th>Groups that grant it</th></tr></thead>
            <tbody>{org.bus.map((b) => {
              const r = me.bus?.[b.name] ?? {};
              const a = me.clientAdmin ? 'everything (client admin)' : [r.edit && 'edit jobs, set secrets', r.view && 'view jobs and secret values'].filter(Boolean).join('; ') || '—';
              return <tr key={b.name}><td>{b.name}</td><td>{a}</td><td><code>{b.editGroup}</code> · <code>{b.viewGroup}</code></td></tr>;
            })}</tbody>
          </table>
        )}
      </section>
    </>
  );
}
