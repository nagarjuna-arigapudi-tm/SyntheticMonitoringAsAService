// The signed-in user's roles (GET /v1/me) and the same permission rules the
// server enforces, so the UI only offers what the user may do. The server
// checks every call regardless.
import { createContext, useContext } from 'react';

export const Me = createContext(null);
export const useMe = () => useContext(Me);

const role = (me, bu) => me?.bus?.[bu] ?? {};
const inOrg = (me, org) => !!me?.org && me.org === org;

export const can = {
  see: (me, org, bu) => !!me && (me.appOwner || (inOrg(me, org) && (me.clientAdmin || role(me, bu).edit || role(me, bu).view))),
  edit: (me, org, bu) => !!me && (me.appOwner || (inOrg(me, org) && (me.clientAdmin || role(me, bu).edit))),
  readSecrets: (me, org, bu) => !!me && !me.appOwner && inOrg(me, org) && (me.clientAdmin || role(me, bu).view),
  admin: (me, org) => !!me && (me.appOwner || (inOrg(me, org) && me.clientAdmin)),
  createJobs: (me) => !!me && (me.appOwner || me.clientAdmin || Object.values(me.bus ?? {}).some((r) => r.edit)),
};

/** BUs of an ORG the user may put jobs or secrets in. */
export function editableBUs(me, org) {
  if (!org) return [];
  if (me.appOwner || (inOrg(me, org) && me.clientAdmin)) return (org && me.orgs?.find((o) => o.name === org)?.bus.map((b) => b.name)) ?? [];
  return Object.entries(me.bus ?? {}).filter(([, r]) => r.edit).map(([b]) => b).sort();
}

export function roleSummary(me) {
  if (!me) return '';
  if (me.appOwner) return me.dev ? 'App owner (no sign-in configured)' : 'App owner';
  const parts = [];
  if (me.clientAdmin) parts.push('client admin');
  for (const [bu, r] of Object.entries(me.bus ?? {})) parts.push(`${bu}: ${r.edit ? 'edit' : ''}${r.edit && r.view ? ' + ' : ''}${r.view ? 'view' : ''}`);
  return parts.join(' · ') || 'no role';
}
