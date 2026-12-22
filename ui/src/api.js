// Thin API client. The bearer token (SSO ID token or admin token) is kept in
// sessionStorage only.
export const token = {
  get: () => sessionStorage.getItem('synmon-token') ?? '',
  set: (t) => sessionStorage.setItem('synmon-token', t),
  clear: () => sessionStorage.removeItem('synmon-token'),
};

export async function api(method, path, body) {
  const res = await fetch(path, {
    method,
    headers: {
      'Content-Type': 'application/json',
      ...(token.get() ? { Authorization: `Bearer ${token.get()}` } : {}),
    },
    body: body === undefined ? undefined : JSON.stringify(body),
  });
  if (res.status === 204) return null;
  const text = await res.text();
  let data;
  try { data = text ? JSON.parse(text) : null; } catch { data = text; }
  if (!res.ok) {
    const err = new Error(data?.error ?? `${res.status} ${res.statusText}`);
    err.status = res.status;
    throw err;
  }
  return data;
}

export const fmtTime = (t) => (t ? new Date(t).toLocaleString() : '—');
export const ago = (t) => {
  if (!t) return '—';
  const s = Math.round((Date.now() - new Date(t)) / 1000);
  if (s < 60) return `${s}s ago`;
  if (s < 3600) return `${Math.round(s / 60)}m ago`;
  return `${Math.round(s / 3600)}h ago`;
};
