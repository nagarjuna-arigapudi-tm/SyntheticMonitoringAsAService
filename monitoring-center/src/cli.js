// Run a job definition once, locally, without an orchestrator — for building
// and debugging job configs.
//   node src/cli.js examples/jobs/api-health.json [secrets.json]
// secrets.json maps secret names to values for ${secret:NAME} references.
import fs from 'node:fs';
import { RunSecrets } from './secrets.js';
import { execute } from './executor.js';
import { closeBrowsers } from './runners/ui.js';

const [jobFile, secretsFile] = process.argv.slice(2);
if (!jobFile) {
  console.error('usage: node src/cli.js <job.json> [secrets.json]');
  process.exit(2);
}
const job = JSON.parse(fs.readFileSync(jobFile, 'utf8'));
const remote = secretsFile ? JSON.parse(fs.readFileSync(secretsFile, 'utf8')) : {};
const secrets = new RunSecrets(remote, process.env.SYNMON_LOCAL_SECRETS_FILE);
const result = await execute(job, secrets, undefined, { artifactsDir: process.env.SYNMON_ARTIFACTS_DIR });
secrets.dispose();
await closeBrowsers();
console.log(JSON.stringify(result, null, 2));
process.exit(result.status === 'succeeded' ? 0 : 1);
