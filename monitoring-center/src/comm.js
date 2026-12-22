// Communication handler: talks to the orchestrator's liaison manager.
//  - signs every request (HMAC-SHA256 with the center's shared key) over mTLS
//  - fails over between the primary and DR controllers: on a network error or
//    a 503 "standby" answer it moves to the next controller, and periodically
//    retries the primary so it returns after a failback.
import crypto from 'node:crypto';
import http from 'node:http';
import https from 'node:https';
import { log } from './log.js';

export class LeaseLostError extends Error {}

export class Comm {
  constructor(cfg) {
    this.cfg = cfg;
    this.active = 0; // index into cfg.controllers
    this.lastPrimaryTry = Date.now();
    this.agent = new https.Agent({
      keepAlive: true,
      cert: cfg.tls.cert,
      key: cfg.tls.key,
      ca: cfg.tls.ca,
      rejectUnauthorized: !cfg.tls.insecureSkipVerify,
      minVersion: 'TLSv1.2',
    });
    this.plainAgent = new http.Agent({ keepAlive: true });
  }

  get activeController() {
    return this.cfg.controllers[this.active];
  }

  sign(method, pathAndQuery, body) {
    const ts = String(Date.now());
    const nonce = crypto.randomBytes(12).toString('hex');
    const bodyHash = crypto.createHash('sha256').update(body).digest('hex');
    const sts = [method, pathAndQuery, ts, nonce, bodyHash].join('\n');
    const sig = crypto.createHmac('sha256', this.cfg.sharedKey).update(sts).digest('hex');
    return {
      'X-Synmon-Center': this.cfg.center,
      'X-Synmon-Worker': this.cfg.workerId,
      'X-Synmon-Timestamp': ts,
      'X-Synmon-Nonce': nonce,
      'X-Synmon-Signature': sig,
    };
  }

  rawRequest(base, method, path, payload) {
    const body = Buffer.from(payload === undefined ? '' : JSON.stringify(payload));
    const url = new URL(path, base);
    const isHttps = url.protocol === 'https:';
    const headers = {
      'Content-Type': 'application/json',
      'Content-Length': body.length,
      'X-Synmon-Host': this.cfg.workerId,
      ...this.sign(method, url.pathname + url.search, body),
    };
    return new Promise((resolve, reject) => {
      const req = (isHttps ? https : http).request(
        url,
        { method, headers, agent: isHttps ? this.agent : this.plainAgent, timeout: this.cfg.requestTimeoutMs },
        (res) => {
          const chunks = [];
          res.on('data', (c) => chunks.push(c));
          res.on('end', () => {
            const text = Buffer.concat(chunks).toString();
            let json;
            try { json = text ? JSON.parse(text) : undefined; } catch { json = undefined; }
            resolve({ status: res.statusCode, json, text });
          });
        },
      );
      req.on('timeout', () => req.destroy(new Error('request timeout')));
      req.on('error', reject);
      req.end(body);
    });
  }

  // request tries the active controller, failing over through the list.
  async request(method, path, payload) {
    const n = this.cfg.controllers.length;
    // Periodically go back to the primary (index 0) to follow a failback.
    if (this.active !== 0 && Date.now() - this.lastPrimaryTry > this.cfg.primaryRetryMs) {
      this.lastPrimaryTry = Date.now();
      try {
        const r = await this.rawRequest(this.cfg.controllers[0], method, path, payload);
        if (r.status !== 503) {
          log.info('primary controller active again; switching back', { controller: this.cfg.controllers[0] });
          this.active = 0;
          return r;
        }
      } catch { /* stay on current */ }
    }
    let lastErr;
    for (let i = 0; i < n; i++) {
      const idx = (this.active + i) % n;
      const base = this.cfg.controllers[idx];
      try {
        const r = await this.rawRequest(base, method, path, payload);
        if (r.status === 503) {
          lastErr = new Error(`controller ${base} is standby (active site: ${r.json?.activeSite ?? 'unknown'})`);
          continue;
        }
        if (idx !== this.active) {
          log.warn('failed over to controller', { from: this.activeController, to: base });
          this.active = idx;
        }
        return r;
      } catch (e) {
        lastErr = e;
      }
    }
    throw new Error(`no controller reachable: ${lastErr?.message}`);
  }

  async poll(load) {
    const body = {
      host: this.cfg.workerId,
      version: this.cfg.version,
      protocolVersion: this.cfg.protocolVersion,
      capacity: this.cfg.capacity,
      running: load.running,
      kinds: this.cfg.kinds,
    };
    if (this.cfg.resource && this.cfg.resourceKind) {
      body.resource = this.cfg.resource;
      body.resourceKind = this.cfg.resourceKind;
    }
    const r = await this.request('POST', '/v1/worker/poll', body);
    if (r.status === 426) {
      // The orchestrator is two or more releases ahead: this worker must be upgraded.
      throw new Error(`poll: orchestrator release ${r.json?.release ?? '?'} no longer accepts protocol ${this.cfg.protocolVersion} (oldest accepted: ${r.json?.minProtocolVersion}); upgrade the monitoring-center image`);
    }
    if (r.status !== 200) throw new Error(`poll: HTTP ${r.status} ${r.text}`);
    this.noteVersions(r.json);
    return r.json;
  }

  // Logs once per change where the orchestrator stands in the n / n-1 window.
  // Protocol 2 only adds optional fields, so a protocol-1 orchestrator (an
  // n-1 release, e.g. after a rollback) needs no behaviour change here.
  noteVersions(resp) {
    const key = `${resp?.release}|${resp?.protocolVersion}|${resp?.upgradeAdvised}`;
    if (key === this.lastVersions) return;
    this.lastVersions = key;
    const proto = resp?.protocolVersion ?? 1;
    if (proto < this.cfg.protocolVersion) {
      log.warn('orchestrator speaks an older protocol (n-1 release); running in compatibility mode', { orchestratorRelease: resp?.release ?? '<0.2', protocol: proto });
    } else if (resp?.upgradeAdvised) {
      log.warn('orchestrator is one release ahead; this worker is supported (n-1) but should be upgraded', { orchestratorRelease: resp.release });
    } else {
      log.info('orchestrator release', { orchestratorRelease: resp?.release, protocol: proto });
    }
  }

  async heartbeat(runs, running) {
    const r = await this.request('POST', '/v1/worker/heartbeat', {
      capacity: this.cfg.capacity,
      running,
      runs: runs.map((x) => ({ runId: x.runId, leaseToken: x.leaseToken, started: x.started })),
    });
    if (r.status !== 200) throw new Error(`heartbeat: HTTP ${r.status} ${r.text}`);
    return r.json;
  }

  async secrets(runId, leaseToken) {
    const r = await this.request('POST', `/v1/worker/runs/${encodeURIComponent(runId)}/secrets`, { leaseToken });
    if (r.status === 409) throw new LeaseLostError('lease lost');
    if (r.status !== 200) throw new Error(`secrets: HTTP ${r.status} ${r.json?.error ?? r.text}`);
    return r.json.values ?? {};
  }

  async result(runId, leaseToken, result) {
    const r = await this.request('POST', `/v1/worker/runs/${encodeURIComponent(runId)}/result`, { leaseToken, result });
    if (r.status === 409) throw new LeaseLostError('lease lost');
    if (r.status !== 204) throw new Error(`result: HTTP ${r.status} ${r.text}`);
  }
}
