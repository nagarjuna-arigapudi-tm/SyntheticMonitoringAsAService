// Worker configuration from the environment. Every container in a monitoring
// center needs: the center name, the controller (primary + failover)
// endpoints, and the credentials (client certificate + shared key).
import fs from 'node:fs';
import os from 'node:os';

// Release identity and compatibility window (see docs/VERSIONING.md): this
// worker speaks protocol PROTOCOL and still accepts orchestrators that speak
// PROTOCOL-1; it reads configuration format CONFIG_VERSION and CONFIG_VERSION-1.
export const RELEASE = '0.3.0';
export const PROTOCOL = 2;
export const CONFIG_VERSION = 2;

/** Validates SYNMON_CONFIG_VERSION (missing = 1, from before versioning). */
export function checkConfigVersion(raw) {
  const v = raw === undefined || raw === '' ? 1 : Number(raw);
  if (!Number.isInteger(v)) throw new Error(`SYNMON_CONFIG_VERSION must be an integer, got ${raw}`);
  if (v > CONFIG_VERSION) throw new Error(`SYNMON_CONFIG_VERSION ${v} was written for a newer release; this worker (release ${RELEASE}) understands ${CONFIG_VERSION - 1} and ${CONFIG_VERSION}: upgrade the image or write version ${CONFIG_VERSION}`);
  if (v < CONFIG_VERSION - 1) throw new Error(`SYNMON_CONFIG_VERSION ${v} is no longer supported (supported: ${CONFIG_VERSION - 1} and ${CONFIG_VERSION})`);
  return v;
}

const env = (k, d) => (process.env[k] ?? '') !== '' ? process.env[k] : d;
const read = (p) => (p ? fs.readFileSync(p) : undefined);

export function loadConfig() {
  const controllers = [];
  if (env('SYNMON_CONTROLLERS')) {
    controllers.push(...env('SYNMON_CONTROLLERS').split(',').map((s) => s.trim()).filter(Boolean));
  } else {
    if (env('SYNMON_PRIMARY_URL')) controllers.push(env('SYNMON_PRIMARY_URL'));
    if (env('SYNMON_FAILOVER_URL')) controllers.push(env('SYNMON_FAILOVER_URL'));
  }
  const cfg = {
    center: env('SYNMON_CENTER'),
    workerId: env('SYNMON_WORKER_ID', `${os.hostname()}-${process.pid}`),
    controllers,
    sharedKey: env('SYNMON_SHARED_KEY') ? Buffer.from(env('SYNMON_SHARED_KEY'), 'base64') : undefined,
    tls: {
      cert: read(env('SYNMON_TLS_CERT')),
      key: read(env('SYNMON_TLS_KEY')),
      ca: read(env('SYNMON_CA')),
      insecureSkipVerify: env('SYNMON_INSECURE_SKIP_VERIFY', 'false') === 'true',
    },
    capacity: Number(env('SYNMON_CAPACITY', '4')),
    kinds: env('SYNMON_KINDS', 'api,ui').split(',').map((s) => s.trim()).filter(Boolean),
    // Defaults; the orchestrator's poll response overrides these.
    pollIntervalMs: Number(env('SYNMON_POLL_INTERVAL_MS', '20000')),
    heartbeatIntervalMs: Number(env('SYNMON_HEARTBEAT_INTERVAL_MS', '4000')),
    requestTimeoutMs: Number(env('SYNMON_REQUEST_TIMEOUT_MS', '10000')),
    primaryRetryMs: Number(env('SYNMON_PRIMARY_RETRY_MS', '60000')),
    localSecretsFile: env('SYNMON_LOCAL_SECRETS_FILE'),
    healthPort: Number(env('SYNMON_HEALTH_PORT', '9090')),
    shutdownGraceMs: Number(env('SYNMON_SHUTDOWN_GRACE_MS', '30000')),
    browser: env('SYNMON_BROWSER', 'chromium'),
    artifactsDir: env('SYNMON_ARTIFACTS_DIR', ''),
    resourceKind: env('SYNMON_RESOURCE_KIND'),
    resource: env('SYNMON_RESOURCE') ? JSON.parse(env('SYNMON_RESOURCE')) : undefined,
    version: RELEASE,
    protocolVersion: PROTOCOL,
    configVersion: checkConfigVersion(process.env.SYNMON_CONFIG_VERSION),
  };
  const missing = [];
  if (!cfg.center) missing.push('SYNMON_CENTER');
  if (!cfg.controllers.length) missing.push('SYNMON_PRIMARY_URL (and SYNMON_FAILOVER_URL)');
  if (!cfg.sharedKey) missing.push('SYNMON_SHARED_KEY');
  if (missing.length) throw new Error(`missing configuration: ${missing.join(', ')}`);
  if (cfg.controllers.some((u) => u.startsWith('http://'))) {
    console.warn(JSON.stringify({ level: 'WARN', msg: 'controller URL uses plain http; use https with mTLS in production' }));
  }
  return cfg;
}
