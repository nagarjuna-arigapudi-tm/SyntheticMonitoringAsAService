// API check runner: makes the configured HTTP(S) request with per-phase
// timings, configurable TLS versions and timeouts, extracts JSON values with
// JSONPath and evaluates assertions.
import http from 'node:http';
import https from 'node:https';
import { evaluate } from '../assertions.js';
import { first } from '../jsonpath.js';
import { checkUrl, guardEnabled, guardedLookup } from '../egress.js';

const MAX_BODY = 5 * 1024 * 1024;

export const API_METRICS = [
  'duration_ms', 'dns_ms', 'connect_ms', 'tls_ms', 'ttfb_ms', 'download_ms',
  'status_code', 'response_bytes', 'cert_expiry_days', 'assertions', 'extracted',
];

function once(urlStr, opts, deadline) {
  const url = new URL(urlStr);
  const isHttps = url.protocol === 'https:';
  if (!isHttps && url.protocol !== 'http:') throw new Error(`unsupported protocol ${url.protocol}`);
  checkUrl(urlStr); // every hop, including redirects
  const t = { start: performance.now() };
  return new Promise((resolve, reject) => {
    const remaining = deadline - Date.now();
    if (remaining <= 0) return reject(new Error('timeout before request'));
    const req = (isHttps ? https : http).request(url, {
      method: opts.method,
      headers: opts.headers,
      agent: false, // fresh connection every check so DNS/TCP/TLS timings are real
      ...(guardEnabled() ? { lookup: guardedLookup } : {}),
      timeout: remaining,
      ...(isHttps ? {
        minVersion: opts.tls.minVersion,
        maxVersion: opts.tls.maxVersion,
        rejectUnauthorized: !opts.tls.insecureSkipVerify,
        ca: opts.tls.ca,
        cert: opts.tls.cert,
        key: opts.tls.key,
        servername: opts.tls.servername,
      } : {}),
    }, (res) => {
      t.ttfb = performance.now();
      let size = 0;
      const chunks = [];
      res.on('data', (c) => {
        size += c.length;
        if (size <= MAX_BODY) chunks.push(c);
      });
      res.on('end', () => {
        t.end = performance.now();
        let certExpiryDays;
        let tlsProtocol;
        if (isHttps && res.socket?.getPeerCertificate) {
          const cert = res.socket.getPeerCertificate();
          if (cert?.valid_to) certExpiryDays = (new Date(cert.valid_to) - Date.now()) / 86400000;
          tlsProtocol = res.socket.getProtocol?.();
        }
        resolve({ res, body: Buffer.concat(chunks), size, t, certExpiryDays, tlsProtocol, truncated: size > MAX_BODY });
      });
      res.on('error', reject);
    });
    req.on('socket', (s) => {
      s.once('lookup', () => { t.dns = performance.now(); });
      s.once('connect', () => { t.connect = performance.now(); });
      s.once('secureConnect', () => { t.tls = performance.now(); });
    });
    req.on('timeout', () => req.destroy(new Error(`timeout after ${opts.timeoutMs} ms`)));
    req.on('error', reject);
    if (opts.signal) opts.signal.addEventListener('abort', () => req.destroy(new Error('cancelled')), { once: true });
    req.end(opts.body);
  });
}

export async function runApi(job, secrets, signal) {
  const spec = secrets.substitute(job.api);
  const timeoutMs = spec.timeoutMs ?? job.timeoutMs ?? 30000;
  const deadline = Date.now() + timeoutMs;
  const tlsCfg = spec.tls ?? {};
  const headers = { 'User-Agent': 'synmon-aas/0.1', Accept: 'application/json, */*', ...(spec.headers ?? {}) };
  let body = spec.body;
  if (body !== undefined && typeof body !== 'string') {
    body = JSON.stringify(body);
    headers['Content-Type'] ??= 'application/json';
  }
  if (body !== undefined) headers['Content-Length'] = Buffer.byteLength(body);
  let url = spec.url;
  if (spec.query) {
    const u = new URL(url);
    for (const [k, v] of Object.entries(spec.query)) u.searchParams.set(k, String(v));
    url = u.toString();
  }
  const opts = {
    method: (spec.method ?? 'GET').toUpperCase(),
    headers,
    body,
    timeoutMs,
    signal,
    tls: {
      minVersion: tlsCfg.minVersion, // 'TLSv1.2' | 'TLSv1.3'
      maxVersion: tlsCfg.maxVersion,
      insecureSkipVerify: !!tlsCfg.insecureSkipVerify,
      ca: tlsCfg.caSecret ? secrets.value(tlsCfg.caSecret) : undefined,
      cert: tlsCfg.clientCertSecret ? secrets.value(tlsCfg.clientCertSecret) : undefined,
      key: tlsCfg.clientKeySecret ? secrets.value(tlsCfg.clientKeySecret) : undefined,
      servername: tlsCfg.servername,
    },
  };

  const started = Date.now();
  let r;
  let redirects = 0;
  const maxRedirects = spec.followRedirects === false ? 0 : (spec.maxRedirects ?? 5);
  for (;;) {
    r = await once(url, opts, deadline);
    const loc = r.res.headers.location;
    if ([301, 302, 303, 307, 308].includes(r.res.statusCode) && loc && redirects < maxRedirects) {
      redirects++;
      url = new URL(loc, url).toString();
      if (r.res.statusCode === 303) { opts.method = 'GET'; opts.body = undefined; delete opts.headers['Content-Length']; }
      continue;
    }
    break;
  }
  const { res, t } = r;
  const text = r.body.toString('utf8');
  let json;
  if ((res.headers['content-type'] ?? '').includes('json') || spec.expectJson) {
    try { json = JSON.parse(text); } catch { json = undefined; }
  }
  const phase = (a, b) => (a !== undefined && b !== undefined ? Math.max(0, b - a) : undefined);
  const timings = {
    dns_ms: phase(t.start, t.dns),
    connect_ms: phase(t.dns ?? t.start, t.connect),
    tls_ms: phase(t.connect, t.tls),
    ttfb_ms: phase(t.start, t.ttfb),
    download_ms: phase(t.ttfb, t.end),
    duration_ms: Date.now() - started,
  };
  const ctx = {
    status: res.statusCode,
    headers: res.headers,
    body: text,
    json,
    latencyMs: timings.duration_ms,
    certExpiryDays: r.certExpiryDays,
  };

  const extracted = {};
  for (const ex of spec.extract ?? []) {
    extracted[ex.name] = json === undefined ? undefined : first(json, ex.jsonPath);
  }
  const assertions = evaluate(job.assertions, ctx);
  const passed = assertions.length ? assertions.every((a) => a.passed) : res.statusCode < 400;

  const want = new Set(job.metrics?.length ? job.metrics : API_METRICS);
  const metrics = [];
  const m = (name, value, labels) => {
    if (value !== undefined && value !== null && Number.isFinite(Number(value))) {
      metrics.push({ name: `synmon_http_${name}`, value: Number(value), labels });
    }
  };
  for (const k of ['duration_ms', 'dns_ms', 'connect_ms', 'tls_ms', 'ttfb_ms', 'download_ms']) {
    if (want.has(k)) m(k, timings[k]);
  }
  if (want.has('status_code')) m('status_code', res.statusCode);
  if (want.has('response_bytes')) m('response_bytes', r.size);
  if (want.has('cert_expiry_days') && r.certExpiryDays !== undefined) {
    metrics.push({ name: 'synmon_tls_cert_expiry_days', value: r.certExpiryDays });
  }
  if (want.has('assertions')) {
    for (const a of assertions) metrics.push({ name: 'synmon_assertion_passed', value: a.passed ? 1 : 0, labels: { assertion: a.name } });
  }
  if (want.has('extracted')) {
    for (const ex of spec.extract ?? []) {
      const v = extracted[ex.name];
      if (ex.metric !== false && v !== undefined && v !== null && Number.isFinite(Number(v)) && typeof v !== 'boolean') {
        metrics.push({ name: 'synmon_extracted_value', value: Number(v), labels: { field: ex.name } });
      } else if (typeof v === 'boolean' && ex.metric !== false) {
        metrics.push({ name: 'synmon_extracted_value', value: v ? 1 : 0, labels: { field: ex.name } });
      }
    }
  }

  return {
    status: passed ? 'succeeded' : 'failed',
    durationMs: timings.duration_ms,
    metrics,
    assertions,
    output: {
      httpStatus: res.statusCode,
      url,
      redirects,
      tlsProtocol: r.tlsProtocol,
      contentType: res.headers['content-type'],
      bodyTruncated: r.truncated,
      extracted,
      timings,
    },
    error: passed ? undefined : failureText(assertions, res.statusCode),
  };
}

function failureText(assertions, status) {
  const failed = assertions.filter((a) => !a.passed);
  if (!failed.length) return `HTTP ${status}`;
  return failed.map((a) => a.error ? `${a.name}: ${a.error}` : `${a.name}: expected ${a.op} ${JSON.stringify(a.expected)}, got ${JSON.stringify(a.actual)}`).join('; ');
}
