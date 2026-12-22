import React, { useEffect, useState } from 'react';
import { createRoot } from 'react-dom/client';
import { api, token } from './api.js';
import { authConfig, finishLogin, startLogin, expired, signOut } from './auth.js';
import { Me, roleSummary } from './session.js';
import { JobsPage, JobEditor, JobDetail } from './jobs.jsx';
import { ObservabilityPage } from './observability.jsx';
import { CentersPage, SecretsPage } from './admin.jsx';
import { CostPage } from './cost.jsx';
import { CloudPage } from './deploy.jsx';
import { VersionsPage } from './versions.jsx';
import { TenantsPage, BusinessUnitsPage, AccessPage } from './tenants.jsx';
import { PublicReport } from './public.jsx';

// Minimal hash router: #/jobs, #/jobs/new, #/jobs/<id>, #/jobs/<id>/edit, ...
function useRoute(home) {
  const [hash, setHash] = useState(location.hash);
  useEffect(() => {
    const on = () => setHash(location.hash);
    addEventListener('hashchange', on);
    return () => removeEventListener('hashchange', on);
  }, []);
  return (hash.length > 2 ? hash : `#/${home}`).slice(2).split('/');
}

// Pages per role. The server enforces the same split.
const OWNER_NAV = [
  ['observability', 'Observability'], ['jobs', 'Jobs & reports'], ['centers', 'Monitoring centers'], ['cloud', 'Cloud'],
  ['secrets', 'Secrets'], ['tenants', 'Tenants'], ['cost', 'Cost'], ['releases', 'Releases'], ['access', 'My access'],
];
const tenantNav = (me) => [
  ['jobs', 'Jobs & reports'], ['secrets', 'Secrets'], ...(me.clientAdmin ? [['bus', 'Business units']] : []), ['access', 'My access'],
];

function SignIn({ cfg, err }) {
  const [v, setV] = useState('');
  const [busy, setBusy] = useState(false);
  const [msg, setMsg] = useState(err ?? '');
  return (
    <div className="signin">
      <div className="card">
        <div className="brand dark">synmon<span>·aas</span></div>
        <p className="muted">Synthetic monitoring as a service</p>
        {msg && <div className="error">{msg}</div>}
        {cfg?.sso && (
          <button className="primary wide" disabled={busy} onClick={async () => { setBusy(true); try { await startLogin(cfg); } catch (e) { setMsg(e.message); setBusy(false); } }}>
            Sign in with your organisation (SSO)
          </button>
        )}
        {(cfg?.tokenLogin || !cfg?.sso) && (
          <details open={!cfg?.sso}>
            <summary className="muted">Sign in with a token</summary>
            <div className="row">
              <input type="password" placeholder="Admin or bearer token" value={v} onChange={(e) => setV(e.target.value)} />
              <button onClick={() => { token.set(v); location.reload(); }} disabled={!v}>Sign in</button>
            </div>
          </details>
        )}
      </div>
    </div>
  );
}

function NoAccess({ me }) {
  return (
    <div className="signin">
      <div className="card">
        <h2>No access yet</h2>
        <p>Signed in as <b>{me.subject}</b>.</p>
        <div className="error">{me.problem}</div>
        <p className="muted">Your access comes from your organisation's SSO groups. Ask your client admin to add you to a business unit group, or the App owner to register your ORG.</p>
        <button onClick={signOut}>Sign out</button>
      </div>
    </div>
  );
}

function Shell({ me }) {
  const nav = me.appOwner ? OWNER_NAV : tenantNav(me);
  const [page, id, sub] = useRoute(me.appOwner ? 'observability' : 'jobs');
  const allowed = new Set(nav.map(([k]) => k));
  let body;
  if (!allowed.has(page)) body = <div className="error">This page is not available for your role.</div>;
  else if (page === 'jobs' && id === 'new') body = <JobEditor />;
  else if (page === 'jobs' && id && sub === 'edit') body = <JobEditor id={decodeURIComponent(id)} />;
  else if (page === 'jobs' && id) body = <JobDetail id={decodeURIComponent(id)} />;
  else if (page === 'jobs') body = <JobsPage />;
  else if (page === 'centers') body = <CentersPage />;
  else if (page === 'cloud') body = <CloudPage />;
  else if (page === 'secrets') body = <SecretsPage />;
  else if (page === 'tenants') body = <TenantsPage />;
  else if (page === 'bus') body = <BusinessUnitsPage />;
  else if (page === 'access') body = <AccessPage />;
  else if (page === 'cost') body = <CostPage />;
  else if (page === 'releases') body = <VersionsPage />;
  else body = <ObservabilityPage />;
  return (
    <div className="layout">
      <aside>
        <div className="brand">synmon<span>·aas</span></div>
        <nav>
          {nav.map(([k, label]) => (
            <a key={k} href={`#/${k}`} className={page === k ? 'active' : ''}>{label}</a>
          ))}
        </nav>
        <div className="who">
          <div className="who-name">{me.subject || 'development mode'}</div>
          {me.org && <div className="who-org">{me.orgDisplayName}</div>}
          <div className="who-role">{roleSummary(me)}</div>
          {!me.dev && <button className="small ghost" onClick={signOut}>Sign out</button>}
        </div>
      </aside>
      <main>{body}</main>
    </div>
  );
}

function App() {
  const [st, setSt] = useState({ loading: true });
  const isPublic = location.hash.startsWith('#/public/');
  useEffect(() => {
    if (isPublic) return;
    (async () => {
      const cfg = await authConfig();
      try {
        await finishLogin(cfg);
      } catch (e) {
        setSt({ cfg, signin: true, err: e.message });
        return;
      }
      if (expired()) token.clear();
      try {
        const me = await api('GET', '/v1/me');
        const orgs = me.appOwner || me.org ? await api('GET', '/v1/orgs').catch(() => []) : [];
        setSt({ cfg, me: { ...me, orgs } });
      } catch (e) {
        if (e.status === 401) setSt({ cfg, signin: true, err: token.get() ? 'Your sign-in has expired or was not accepted.' : '' });
        else setSt({ cfg, signin: true, err: e.message });
      }
    })();
  }, []);
  if (isPublic) return <PublicReport id={location.hash.split('/')[2]} />;
  if (st.loading) return <p className="muted pad">Loading…</p>;
  if (st.signin) return <SignIn cfg={st.cfg} err={st.err} />;
  const m = st.me;
  if (!m.appOwner && !(m.org && (m.clientAdmin || Object.keys(m.bus ?? {}).length))) return <NoAccess me={m} />;
  return <Me.Provider value={m}><Shell me={m} /></Me.Provider>;
}

createRoot(document.getElementById('root')).render(<App />);
