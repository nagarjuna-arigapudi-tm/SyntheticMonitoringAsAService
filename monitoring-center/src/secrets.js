// Secrets handler for a run.
//  - ${secret:NAME}  resolved by the orchestrator (internal store or Vault),
//                    released only to the worker holding the run's lease
//  - ${local:NAME}   resolved inside the monitoring center from
//                    SYNMON_LOCAL_SECRETS_FILE (JSON) — for secrets that must
//                    never leave the data center
//  - ${env:NAME}     from this container's environment
// Values live in memory for the duration of the run and are scrubbed from
// logs and results.
import fs from 'node:fs';
import { redact, forget } from './log.js';

const REF = /\$\{(secret|local|env):([A-Za-z0-9_.\-/:#]+)\}/g;

let localCache;
function localSecrets(file) {
  if (!file) return {};
  if (!localCache) {
    try {
      localCache = JSON.parse(fs.readFileSync(file, 'utf8'));
    } catch (e) {
      throw new Error(`cannot read local secrets file: ${e.message}`);
    }
  }
  return localCache;
}

export class RunSecrets {
  constructor(remote, localFile) {
    this.remote = remote ?? {};
    this.localFile = localFile;
    this.used = new Set();
    for (const v of Object.values(this.remote)) this.track(v);
  }

  track(v) {
    if (typeof v === 'string' && v && !this.used.has(v)) {
      redact(v);
      this.used.add(v);
    }
  }

  get(kind, name) {
    let v;
    if (kind === 'secret') v = this.remote[name];
    else if (kind === 'local') v = localSecrets(this.localFile)[name];
    else if (kind === 'env') v = process.env[name];
    if (v === undefined) throw new Error(`secret ${kind}:${name} is not available`);
    this.track(v);
    return String(v);
  }

  // value returns a secret by bare name ("token") or reference ("local:token").
  value(ref) {
    const m = /^(secret|local|env):(.+)$/.exec(ref);
    return m ? this.get(m[1], m[2]) : this.get('secret', ref);
  }

  // substitute replaces references in every string of a JSON-like value.
  substitute(obj) {
    if (typeof obj === 'string') return obj.replace(REF, (_, kind, name) => this.get(kind, name));
    if (Array.isArray(obj)) return obj.map((x) => this.substitute(x));
    if (obj && typeof obj === 'object') {
      const out = {};
      for (const [k, v] of Object.entries(obj)) out[k] = this.substitute(v);
      return out;
    }
    return obj;
  }

  dispose() {
    for (const v of this.used) forget(v);
    this.used.clear();
    this.remote = {};
  }
}
