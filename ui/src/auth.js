// Browser sign-in with the organisation's SSO (OpenID Connect authorization
// code flow with PKCE; the UI is a public client and holds no secret). The ID
// token is kept in sessionStorage only and sent as the bearer token.
import { token } from './api.js';

const PKCE = 'synmon-pkce';
const LOGOUT = 'synmon-logout';

export async function authConfig() {
  try {
    const r = await fetch('/public/v1/auth-config');
    return r.ok ? await r.json() : { sso: false, tokenLogin: true };
  } catch {
    return { sso: false, tokenLogin: true };
  }
}

const b64url = (buf) => btoa(String.fromCharCode(...new Uint8Array(buf))).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '');
const random = (n) => b64url(crypto.getRandomValues(new Uint8Array(n)));

async function discovery(issuer) {
  const r = await fetch(`${issuer.replace(/\/$/, '')}/.well-known/openid-configuration`);
  if (!r.ok) throw new Error(`SSO discovery failed: ${r.status}`);
  return r.json();
}

const redirectUri = () => location.origin + location.pathname;

/** Sends the browser to the identity provider. */
export async function startLogin(cfg) {
  const d = await discovery(cfg.issuer);
  const verifier = random(32);
  const challenge = b64url(await crypto.subtle.digest('SHA-256', new TextEncoder().encode(verifier)));
  const st = { verifier, state: random(16), nonce: random(16), hash: location.hash, tokenEndpoint: d.token_endpoint, end: d.end_session_endpoint ?? '' };
  sessionStorage.setItem(PKCE, JSON.stringify(st));
  const q = new URLSearchParams({
    response_type: 'code', client_id: cfg.clientId, redirect_uri: redirectUri(), scope: cfg.scopes || 'openid profile email',
    state: st.state, nonce: st.nonce, code_challenge: challenge, code_challenge_method: 'S256',
  });
  location.assign(`${d.authorization_endpoint}?${q}`);
}

export function claims(tok = token.get()) {
  try { return JSON.parse(atob(tok.split('.')[1].replace(/-/g, '+').replace(/_/g, '/'))); } catch { return null; }
}

/** Completes a sign-in when the identity provider redirected back. */
export async function finishLogin(cfg) {
  const q = new URLSearchParams(location.search);
  if (!q.get('code') && !q.get('error')) return false;
  const st = JSON.parse(sessionStorage.getItem(PKCE) || '{}');
  sessionStorage.removeItem(PKCE);
  history.replaceState(null, '', location.pathname + (st.hash || ''));
  if (q.get('error')) throw new Error(`Sign-in failed: ${q.get('error_description') || q.get('error')}`);
  if (!st.state || q.get('state') !== st.state) throw new Error('Sign-in failed: the response did not match this browser session. Try again.');
  const res = await fetch(st.tokenEndpoint, {
    method: 'POST',
    headers: { 'Content-Type': 'application/x-www-form-urlencoded' },
    body: new URLSearchParams({ grant_type: 'authorization_code', code: q.get('code'), redirect_uri: redirectUri(), client_id: cfg.clientId, code_verifier: st.verifier }),
  });
  const t = await res.json().catch(() => ({}));
  if (!res.ok || !t.id_token) throw new Error(`Sign-in failed: ${t.error_description || t.error || res.status}`);
  if (claims(t.id_token)?.nonce !== st.nonce) throw new Error('Sign-in failed: nonce mismatch.');
  token.set(t.id_token);
  sessionStorage.setItem(LOGOUT, st.end);
  return true;
}

/** True when the stored token is a JWT past its expiry. */
export function expired() {
  const c = claims();
  return !!(c?.exp && c.exp * 1000 < Date.now());
}

export function signOut() {
  const end = sessionStorage.getItem(LOGOUT);
  const idt = token.get();
  sessionStorage.removeItem('synmon-token');
  sessionStorage.removeItem(LOGOUT);
  if (end && idt.includes('.')) {
    location.assign(`${end}?${new URLSearchParams({ id_token_hint: idt, post_logout_redirect_uri: redirectUri() })}`);
  } else {
    location.hash = '#/';
    location.reload();
  }
}
