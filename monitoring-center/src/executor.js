// Executes one job definition with a secrets context. Shared by the worker
// loop and the local CLI.
import { runApi } from './runners/api.js';
import { runUi } from './runners/ui.js';
import { scrub } from './log.js';

export async function execute(job, secrets, signal, cfg) {
  const startedAt = new Date();
  let result;
  try {
    if (job.type === 'api') result = await runApi(job, secrets, signal);
    else if (job.type === 'ui') result = await runUi(job, secrets, signal, cfg);
    else throw new Error(`unknown job type ${job.type}`);
  } catch (e) {
    const failedTarget = /timeout|ECONNREFUSED|ENOTFOUND|ECONNRESET|EHOSTUNREACH|certificate|SSL|TLS|socket hang up|EAI_AGAIN/i.test(e.message);
    result = {
      status: failedTarget ? 'failed' : 'error',
      durationMs: Date.now() - startedAt.getTime(),
      metrics: [],
      error: e.message,
    };
  }
  result.startedAt = startedAt.toISOString();
  result.finishedAt = new Date().toISOString();
  // Never let a secret value leave the worker inside a result.
  return JSON.parse(scrub(JSON.stringify(result)));
}
