// Structured JSON logging. Secret values registered with redact() never reach logs.
// Reference-counted so concurrent runs sharing a secret don't unmask each other.
const redactions = new Map();

export function redact(value) {
  if (typeof value === 'string' && value.length >= 4) redactions.set(value, (redactions.get(value) ?? 0) + 1);
}
export function forget(value) {
  const n = redactions.get(value);
  if (n === undefined) return;
  if (n <= 1) redactions.delete(value);
  else redactions.set(value, n - 1);
}

export function scrub(text) {
  let s = String(text);
  for (const v of redactions.keys()) s = s.split(v).join('***');
  return s;
}

const level = process.env.SYNMON_LOG_LEVEL === 'debug' ? 0 : 1;
function emit(lvl, n, msg, fields) {
  if (n < level) return;
  const line = JSON.stringify({ time: new Date().toISOString(), level: lvl, msg, ...fields });
  process.stdout.write(scrub(line) + '\n');
}

export const log = {
  debug: (m, f) => emit('DEBUG', 0, m, f),
  info: (m, f) => emit('INFO', 1, m, f),
  warn: (m, f) => emit('WARN', 2, m, f),
  error: (m, f) => emit('ERROR', 3, m, f),
};
