// UI journey runner (Playwright). Each run gets a fresh, isolated browser
// context in a browser process shared by the worker. Steps are configurable
// (see docs/JOB_CONFIG.md); selectors can be CSS, XPath, text, role, test id,
// label, placeholder, alt text, title or id.
import fs from 'node:fs';
import path from 'node:path';
import { compare } from '../jsonpath.js';
import { log } from '../log.js';
import { checkUrl } from '../egress.js';

export const UI_METRICS = ['step_duration_ms', 'journey_duration_ms', 'page_timing', 'network', 'frames', 'errors'];

let pw;
const browsers = new Map();

async function browserFor(name) {
  if (!pw) {
    try {
      pw = await import('playwright');
    } catch {
      throw new Error('playwright is not installed in this monitoring center (npm i playwright && npx playwright install chromium)');
    }
  }
  let b = browsers.get(name);
  if (!b || !b.isConnected()) {
    const type = pw[name];
    if (!type) throw new Error(`unknown browser ${name}`);
    b = await type.launch({ headless: true, args: name === 'chromium' ? ['--disable-dev-shm-usage'] : [] });
    browsers.set(name, b);
  }
  return b;
}

export async function closeBrowsers() {
  for (const b of browsers.values()) await b.close().catch(() => {});
  browsers.clear();
}

// locate builds a Playwright locator from {type, value, name, exact, nth}.
export function locate(scope, sel) {
  if (!sel || !sel.value) throw new Error('step needs selector.value');
  let loc;
  switch (sel.type ?? 'css') {
    case 'css': loc = scope.locator(`css=${sel.value}`); break;
    case 'xpath': loc = scope.locator(`xpath=${sel.value}`); break;
    case 'text': loc = scope.getByText(sel.value, { exact: !!sel.exact }); break;
    case 'role': loc = scope.getByRole(sel.value, sel.name ? { name: sel.name, exact: !!sel.exact } : {}); break;
    case 'testid': loc = scope.getByTestId(sel.value); break;
    case 'label': loc = scope.getByLabel(sel.value, { exact: !!sel.exact }); break;
    case 'placeholder': loc = scope.getByPlaceholder(sel.value, { exact: !!sel.exact }); break;
    case 'alt': loc = scope.getByAltText(sel.value, { exact: !!sel.exact }); break;
    case 'title': loc = scope.getByTitle(sel.value, { exact: !!sel.exact }); break;
    case 'id': loc = scope.locator(`#${sel.value.replace(/([^\w-])/g, '\\$1')}`); break;
    default: throw new Error(`unknown selector type ${sel.type}`);
  }
  if (sel.nth !== undefined) loc = loc.nth(sel.nth);
  else if (sel.first) loc = loc.first();
  return loc;
}

// URL patterns: plain text matches as a substring; "re:<regex>" is a regular expression.
export function matchUrl(pattern, url) {
  if (!pattern) return false;
  if (pattern.startsWith('re:')) return new RegExp(pattern.slice(3)).test(url);
  return url.includes(pattern);
}

function textOk(actual, op, expected) {
  switch (op ?? 'contains') {
    case 'contains': return actual.includes(expected);
    case 'eq': return actual.trim() === String(expected);
    case 'matches': return new RegExp(expected).test(actual);
    case 'notContains': return !actual.includes(expected);
    default: return compare(actual, op, expected);
  }
}

const PAGE_TIMING_JS = () => new Promise((resolve) => {
  const nav = performance.getEntriesByType('navigation')[0];
  const fcp = performance.getEntriesByName('first-contentful-paint')[0];
  let lcp;
  let cls = 0;
  try {
    new PerformanceObserver((l) => { const e = l.getEntries(); lcp = e[e.length - 1]?.startTime; }).observe({ type: 'largest-contentful-paint', buffered: true });
    new PerformanceObserver((l) => { for (const e of l.getEntries()) if (!e.hadRecentInput) cls += e.value; }).observe({ type: 'layout-shift', buffered: true });
  } catch { /* not supported by this browser */ }
  setTimeout(() => resolve({
    ttfb: nav ? nav.responseStart - nav.startTime : undefined,
    domContentLoaded: nav ? nav.domContentLoadedEventEnd - nav.startTime : undefined,
    load: nav && nav.loadEventEnd > 0 ? nav.loadEventEnd - nav.startTime : undefined,
    transferBytes: nav?.transferSize,
    fcp: fcp?.startTime,
    lcp,
    cls,
    resources: performance.getEntriesByType('resource').length,
  }), 50);
});

const FRAME_TIMING_JS = () => {
  const nav = performance.getEntriesByType('navigation')[0];
  return nav ? { load: nav.loadEventEnd > 0 ? nav.loadEventEnd - nav.startTime : nav.duration, ttfb: nav.responseStart - nav.startTime } : null;
};

export async function runUi(job, secrets, signal, cfg = {}) {
  const ui = job.ui;
  const want = new Set(job.metrics?.length ? job.metrics : UI_METRICS);
  const journeyTimeout = job.timeoutMs ?? 60000;
  const browser = await browserFor(ui.browser ?? cfg.browser ?? 'chromium');
  const httpCredentials = ui.credentials?.usernameSecret
    ? { username: secrets.value(ui.credentials.usernameSecret), password: secrets.value(ui.credentials.passwordSecret) }
    : undefined;
  const context = await browser.newContext({
    viewport: ui.viewport ?? { width: 1366, height: 768 },
    userAgent: ui.userAgent,
    ignoreHTTPSErrors: !!ui.ignoreHTTPSErrors,
    httpCredentials,
    locale: ui.locale,
    extraHTTPHeaders: ui.headers ? secrets.substitute(ui.headers) : undefined,
  });
  context.setDefaultTimeout(ui.defaultTimeoutMs ?? 15000);
  const page = await context.newPage();
  const metrics = [];
  const steps = [];
  const metric = (name, value, labels) => {
    if (value !== undefined && value !== null && Number.isFinite(Number(value))) metrics.push({ name, value: Number(value), labels });
  };

  // Network capture for widget / query metrics.
  const net = ui.network ?? {};
  const requests = [];
  let failedRequests = 0;
  let jsErrors = 0;
  const seenResponses = []; // responses since the previous step began
  page.on('response', (r) => { seenResponses.push({ url: r.url(), status: r.status(), at: Date.now() }); if (seenResponses.length > 500) seenResponses.shift(); });
  page.on('pageerror', () => { jsErrors++; });
  page.on('requestfailed', () => { failedRequests++; });
  page.on('requestfinished', async (req) => {
    try {
      const url = req.url();
      const widget = (net.widgets ?? []).find((w) => matchUrl(w.urlPattern, url));
      const include = widget || (net.capture && (!net.include?.length || net.include.some((p) => matchUrl(p, url))));
      if (!include) return;
      const timing = req.timing();
      const resp = await req.response();
      requests.push({
        name: widget?.name ?? new URL(url).pathname,
        method: req.method(),
        status: resp?.status() ?? 0,
        durationMs: timing.responseEnd >= 0 ? timing.responseEnd : undefined,
        ttfbMs: timing.responseStart >= 0 ? timing.responseStart - Math.max(0, timing.requestStart) : undefined,
      });
    } catch { /* page closed */ }
  });

  const abort = () => context.close().catch(() => {});
  signal?.addEventListener('abort', abort, { once: true });
  const journeyStart = Date.now();
  const journeyDeadline = journeyStart + journeyTimeout;
  let scope = page; // page or a frame
  let failed;
  let title;
  let prevStepStart = Date.now();

  try {
    for (let i = 0; i < ui.steps.length; i++) {
      const raw = ui.steps[i];
      const step = { ...raw, value: raw.valueSecret ? secrets.value(raw.valueSecret) : secrets.substitute(raw.value) };
      const name = step.name ?? `${i + 1}_${step.action}`;
      const remaining = journeyDeadline - Date.now();
      if (remaining <= 0) throw new Error(`journey timeout (${journeyTimeout} ms) before step ${name}`);
      const timeout = Math.min(step.timeoutMs ?? ui.defaultTimeoutMs ?? 15000, remaining);
      const t0 = Date.now();
      const stepMetrics = { seenResponses, since: prevStepStart };
      prevStepStart = t0;
      try {
        await runStep(page, () => scope, (s) => { scope = s; }, step, timeout, stepMetrics, secrets);
        const dur = Date.now() - t0;
        steps.push({ name, action: step.action, passed: true, durationMs: dur });
        if (want.has('step_duration_ms')) metric('synmon_ui_step_duration_ms', dur, { step: name });
        metric('synmon_ui_step_passed', 1, { step: name });
        if (stepMetrics.responseMs !== undefined) metric('synmon_ui_response_ms', stepMetrics.responseMs, { step: name, response: stepMetrics.responseName ?? name });
        const collectTiming = step.action === 'goto' || step.action === 'collectPageMetrics' || (step.metrics ?? []).includes('page_timing');
        if (collectTiming && want.has('page_timing')) {
          const pt = await page.evaluate(PAGE_TIMING_JS).catch(() => null);
          if (pt) {
            metric('synmon_ui_page_ttfb_ms', pt.ttfb, { step: name });
            metric('synmon_ui_page_dom_content_loaded_ms', pt.domContentLoaded, { step: name });
            metric('synmon_ui_page_load_ms', pt.load, { step: name });
            metric('synmon_ui_page_fcp_ms', pt.fcp, { step: name });
            metric('synmon_ui_page_lcp_ms', pt.lcp, { step: name });
            metric('synmon_ui_page_cls', pt.cls, { step: name });
            metric('synmon_ui_page_transfer_bytes', pt.transferBytes, { step: name });
          }
        }
      } catch (e) {
        const dur = Date.now() - t0;
        steps.push({ name, action: step.action, passed: false, durationMs: dur, error: e.message.split('\n')[0] });
        if (want.has('step_duration_ms')) metric('synmon_ui_step_duration_ms', dur, { step: name });
        metric('synmon_ui_step_passed', 0, { step: name });
        if (!step.optional) {
          failed = `step "${name}" failed: ${e.message.split('\n')[0]}`;
          break;
        }
      }
    }

    title = await page.title().catch(() => undefined);
    if (want.has('frames')) {
      for (const f of page.frames()) {
        if (f === page.mainFrame()) continue;
        const ft = await f.evaluate(FRAME_TIMING_JS).catch(() => null);
        const label = f.name() || new URL(f.url() || 'about:blank').pathname;
        if (ft) {
          metric('synmon_ui_frame_load_ms', ft.load, { frame: label });
          metric('synmon_ui_frame_ttfb_ms', ft.ttfb, { frame: label });
        }
      }
    }
    if (failed && ui.screenshotOnFailure !== false && cfg.artifactsDir) {
      const file = path.join(cfg.artifactsDir, `${job.name}-${Date.now()}.png`);
      fs.mkdirSync(cfg.artifactsDir, { recursive: true });
      await page.screenshot({ path: file, fullPage: true }).catch(() => {});
      log.info('failure screenshot saved', { job: job.name, file });
    }
  } finally {
    signal?.removeEventListener('abort', abort);
    await context.close().catch(() => {});
  }

  const journeyMs = Date.now() - journeyStart;
  if (want.has('journey_duration_ms')) metric('synmon_ui_journey_duration_ms', journeyMs);
  if (want.has('network')) {
    for (const r of requests) {
      metric('synmon_ui_request_duration_ms', r.durationMs, { request: r.name, method: r.method, status: String(r.status) });
    }
    metric('synmon_ui_requests_captured', requests.length);
    metric('synmon_ui_requests_failed', failedRequests);
  }
  if (want.has('errors')) metric('synmon_ui_js_errors', jsErrors);

  return {
    status: failed ? 'failed' : 'succeeded',
    durationMs: journeyMs,
    metrics,
    assertions: steps.filter((s) => s.action?.startsWith('assert')).map((s) => ({ name: s.name, passed: s.passed, error: s.error })),
    output: { steps, title, requests: requests.slice(0, 100) },
    error: failed,
  };
}

async function runStep(page, getScope, setScope, step, timeout, out, secrets) {
  const scope = getScope();
  const loc = () => locate(scope, step.selector);
  switch (step.action) {
    case 'goto':
      checkUrl(secrets.substitute(step.url)); // the NetworkPolicy also blocks metadata for sub-resources
      await page.goto(secrets.substitute(step.url), { waitUntil: step.waitUntil ?? 'load', timeout });
      setScope(page);
      return;
    case 'click': return loc().click({ timeout });
    case 'dblclick': return loc().dblclick({ timeout });
    case 'hover': return loc().hover({ timeout });
    case 'fill': return loc().fill(String(step.value ?? ''), { timeout });
    case 'type': return loc().pressSequentially(String(step.value ?? ''), { timeout, delay: step.delayMs ?? 20 });
    case 'press': return step.selector ? loc().press(step.key, { timeout }) : page.keyboard.press(step.key);
    case 'select': return loc().selectOption(step.value, { timeout });
    case 'check': return loc().check({ timeout });
    case 'uncheck': return loc().uncheck({ timeout });
    case 'waitFor': return loc().waitFor({ state: step.state ?? 'visible', timeout });
    case 'waitForLoad': return page.waitForLoadState(step.state ?? 'load', { timeout });
    case 'waitForUrl': {
      const u = step.url;
      return page.waitForURL(u.startsWith('re:') ? new RegExp(u.slice(3)) : (x) => x.toString().includes(u), { timeout });
    }
    case 'waitForResponse': {
      // The response may already have arrived during the previous step (e.g. the click that triggered it).
      out.responseName = step.responseName ?? step.urlPattern;
      const hit = out.seenResponses.find((r) => r.at >= out.since && matchUrl(step.urlPattern, r.url));
      if (hit) {
        out.responseMs = hit.at - out.since;
        if (step.status && hit.status !== step.status) throw new Error(`status ${hit.status} != ${step.status}`);
        return;
      }
      const t0 = Date.now();
      const resp = await page.waitForResponse((r) => matchUrl(step.urlPattern, r.url()), { timeout });
      out.responseMs = Date.now() - t0;
      if (step.status && resp.status() !== step.status) throw new Error(`status ${resp.status()} != ${step.status}`);
      return;
    }
    case 'assertText': {
      // Retry until the timeout: pages often fill elements in after the triggering response.
      const end = Date.now() + timeout;
      let text = '';
      for (;;) {
        text = (await loc().innerText({ timeout: Math.max(1, end - Date.now()) })) ?? '';
        if (textOk(text, step.op, step.value)) return;
        if (Date.now() >= end) break;
        await new Promise((r) => setTimeout(r, 100));
      }
      throw new Error(`text "${text.slice(0, 120)}" does not ${step.op ?? 'contain'} "${step.value}"`);
    }
    case 'assertVisible':
      await loc().waitFor({ state: 'visible', timeout });
      return;
    case 'assertHidden':
      await loc().waitFor({ state: 'hidden', timeout });
      return;
    case 'assertTitle': {
      const end = Date.now() + timeout;
      let t = '';
      do {
        t = await page.title();
        if (textOk(t, step.op, step.value)) return;
        await new Promise((r) => setTimeout(r, 100));
      } while (Date.now() < end);
      throw new Error(`title "${t}" does not ${step.op ?? 'contain'} "${step.value}"`);
    }
    case 'assertUrl':
      if (!textOk(page.url(), step.op, step.value)) throw new Error(`url ${page.url()} does not ${step.op ?? 'contain'} ${step.value}`);
      return;
    case 'frame': {
      const handle = await loc().elementHandle({ timeout });
      const frame = await handle?.contentFrame();
      if (!frame) throw new Error('selector is not an iframe');
      setScope(frame);
      return;
    }
    case 'mainFrame':
      setScope(page);
      return;
    case 'sleep':
      await new Promise((r) => setTimeout(r, Math.min(step.ms ?? 1000, timeout)));
      return;
    case 'screenshot':
      return; // handled via artifactsDir on failure; explicit screenshots are a no-op unless artifacts are enabled
    case 'collectPageMetrics':
      return;
    default:
      throw new Error(`unknown action ${step.action}`);
  }
}
