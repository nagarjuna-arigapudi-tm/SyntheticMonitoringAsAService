// Monitoring-center worker.
//
// Loop:
//   1. Poll the liaison manager every pollInterval (default 20s; the
//      orchestrator's answer sets the real value) reporting free capacity.
//   2. Each delivered run is started exactly at its scheduled time.
//   3. While any run is held, one batched heartbeat every heartbeatInterval
//      (default 4s) renews all leases. Runs the orchestrator no longer
//      recognises (lease lost) are cancelled.
//   4. Results are posted with retry; metrics are labelled and pushed to
//      observability endpoints by the orchestrator's reporter.
import http from 'node:http';
import { loadConfig } from './config.js';
import { Comm, LeaseLostError } from './comm.js';
import { RunSecrets } from './secrets.js';
import { execute } from './executor.js';
import { closeBrowsers } from './runners/ui.js';
import { log } from './log.js';

const cfg = loadConfig();
const comm = new Comm(cfg);
const held = new Map(); // runId -> { runId, leaseToken, started, job, timer, abort }
let pollIntervalMs = cfg.pollIntervalMs;
let heartbeatIntervalMs = cfg.heartbeatIntervalMs;
let stopping = false;
let lastContact = 0;
const stats = { delivered: 0, succeeded: 0, failed: 0, error: 0, leaseLost: 0, pollErrors: 0 };

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
// Heartbeat loop sleep that can be cut short when new runs arrive, so a fresh
// lease is renewed immediately rather than after a full interval.
let wakeHeartbeat = () => {};
const hbSleep = (ms) => new Promise((r) => { const t = setTimeout(r, ms); wakeHeartbeat = () => { clearTimeout(t); r(); }; });
const runningCount = () => [...held.values()].filter((r) => r.started).length;

async function postResult(entry, result) {
  for (let attempt = 0; attempt < 6; attempt++) {
    try {
      await comm.result(entry.runId, entry.leaseToken, result);
      return;
    } catch (e) {
      if (e instanceof LeaseLostError) {
        stats.leaseLost++;
        log.warn('result rejected: lease moved to another worker', { run: entry.runId });
        return;
      }
      log.warn('posting result failed, retrying', { run: entry.runId, err: e.message });
      await sleep(Math.min(1000 * 2 ** attempt, 15000));
    }
  }
  log.error('giving up posting result; the orchestrator will requeue the run', { run: entry.runId });
}

async function start(entry) {
  if (!held.has(entry.runId)) return; // cancelled before start
  entry.started = true;
  const job = entry.job;
  log.info('run started', { run: entry.runId, job: job.name, type: job.type, attempt: entry.attempt });
  let secrets;
  try {
    const remote = job.secrets?.length ? await comm.secrets(entry.runId, entry.leaseToken) : {};
    secrets = new RunSecrets(remote, cfg.localSecretsFile);
    const result = await execute(job, secrets, entry.abort.signal, cfg);
    if (entry.abort.signal.aborted) return; // lease lost mid-run; don't report
    stats[result.status] = (stats[result.status] ?? 0) + 1;
    log.info('run finished', { run: entry.runId, job: job.name, status: result.status, ms: result.durationMs, error: result.error });
    await postResult(entry, result);
  } catch (e) {
    if (e instanceof LeaseLostError) {
      stats.leaseLost++;
      return;
    }
    stats.error++;
    log.error('run error', { run: entry.runId, err: e.message });
    await postResult(entry, { status: 'error', durationMs: 0, metrics: [], error: e.message, startedAt: new Date().toISOString(), finishedAt: new Date().toISOString() });
  } finally {
    secrets?.dispose();
    held.delete(entry.runId);
  }
}

function accept(a) {
  if (held.has(a.runId)) return;
  const entry = { ...a, started: false, abort: new AbortController() };
  held.set(a.runId, entry);
  stats.delivered++;
  const delay = Math.max(0, new Date(a.scheduledAt).getTime() - Date.now());
  entry.timer = setTimeout(() => start(entry), delay);
  log.debug('run accepted', { run: a.runId, job: a.job.name, inMs: delay });
}

function cancel(runId, reason) {
  const e = held.get(runId);
  if (!e) return;
  clearTimeout(e.timer);
  e.abort.abort();
  held.delete(runId);
  stats.leaseLost++;
  log.warn('run cancelled', { run: runId, reason });
}

async function pollLoop() {
  while (!stopping) {
    try {
      const resp = await comm.poll({ running: held.size });
      lastContact = Date.now();
      if (resp.pollIntervalMs) pollIntervalMs = resp.pollIntervalMs;
      if (resp.heartbeatIntervalMs) heartbeatIntervalMs = resp.heartbeatIntervalMs;
      for (const a of resp.runs ?? []) accept(a);
      if (resp.runs?.length) wakeHeartbeat();
    } catch (e) {
      stats.pollErrors++;
      log.warn('poll failed', { err: e.message });
    }
    await sleep(stopping ? 0 : pollIntervalMs);
  }
}

async function heartbeatLoop() {
  while (!stopping || held.size) {
    if (held.size) {
      try {
        const resp = await comm.heartbeat([...held.values()], runningCount());
        lastContact = Date.now();
        for (const id of resp.cancel ?? []) cancel(id, 'orchestrator no longer recognises the lease');
      } catch (e) {
        log.warn('heartbeat failed', { err: e.message, held: held.size });
      }
    }
    await hbSleep(heartbeatIntervalMs);
  }
}

// Health and self-metrics for the container platform.
const server = http.createServer((req, res) => {
  if (req.url === '/healthz') {
    res.end('ok');
  } else if (req.url === '/readyz') {
    const ok = Date.now() - lastContact < 3 * pollIntervalMs;
    res.writeHead(ok ? 200 : 503).end(ok ? 'ok' : 'no recent contact with orchestrator');
  } else if (req.url === '/metrics') {
    const lbl = `center="${cfg.center}",worker="${cfg.workerId}"`;
    const lines = [
      `synmon_worker_capacity{${lbl}} ${cfg.capacity}`,
      `synmon_worker_runs_held{${lbl}} ${held.size}`,
      `synmon_worker_runs_running{${lbl}} ${runningCount()}`,
      `synmon_worker_active_controller{${lbl},controller="${comm.activeController}"} 1`,
      ...Object.entries(stats).map(([k, v]) => `synmon_worker_${k}_total{${lbl}} ${v}`),
    ];
    res.writeHead(200, { 'Content-Type': 'text/plain; version=0.0.4' }).end(lines.join('\n') + '\n');
  } else {
    res.writeHead(404).end();
  }
});

async function shutdown(sig) {
  if (stopping) return;
  stopping = true;
  log.info('shutting down', { signal: sig, held: held.size });
  // Runs not yet started are released (stop heartbeating -> requeued elsewhere).
  for (const e of [...held.values()]) if (!e.started) { clearTimeout(e.timer); held.delete(e.runId); }
  const deadline = Date.now() + cfg.shutdownGraceMs;
  while (held.size && Date.now() < deadline) await sleep(250);
  await closeBrowsers();
  server.close();
  process.exit(0);
}
process.on('SIGTERM', () => shutdown('SIGTERM'));
process.on('SIGINT', () => shutdown('SIGINT'));

server.listen(cfg.healthPort, () => {
  log.info('monitoring-center worker started', {
    center: cfg.center, worker: cfg.workerId, controllers: cfg.controllers, capacity: cfg.capacity, kinds: cfg.kinds,
  });
});
pollLoop();
heartbeatLoop();
