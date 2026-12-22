import { test } from 'node:test';
import assert from 'node:assert/strict';
import http from 'node:http';
import { query, first } from '../src/jsonpath.js';
import { evaluate } from '../src/assertions.js';
import { RunSecrets } from '../src/secrets.js';
import { scrub } from '../src/log.js';
import { runApi } from '../src/runners/api.js';

const doc = {
  status: 'UP',
  items: [{ id: 1, kind: 'a', price: 10 }, { id: 2, kind: 'b', price: 25 }],
  meta: { 'x-y': { count: 2 } },
};

test('jsonpath', () => {
  assert.equal(first(doc, '$.status'), 'UP');
  assert.equal(first(doc, '$.items[1].id'), 2);
  assert.equal(first(doc, '$.items[-1].kind'), 'b');
  assert.equal(first(doc, '$.items.length'), 2);
  assert.deepEqual(query(doc, '$.items[*].id'), [1, 2]);
  assert.deepEqual(query(doc, '$..price'), [10, 25]);
  assert.deepEqual(query(doc, "$.items[?(@.kind == 'b')].price"), [25]);
  assert.deepEqual(query(doc, '$.items[?(@.price > 15)].id'), [2]);
  assert.equal(first(doc, "$.meta['x-y'].count"), 2);
  assert.equal(first(doc, '$.missing.x'), undefined);
});

test('assertions', () => {
  const r = evaluate([
    { name: 's', source: 'status', op: 'eq', value: 200 },
    { name: 'j', source: 'jsonpath', path: '$.status', op: 'eq', value: 'UP' },
    { name: 'n', source: 'jsonpath', path: '$.items.length', op: 'gte', value: 3 },
    { name: 'h', source: 'header', path: 'Content-Type', op: 'contains', value: 'json' },
  ], { status: 200, json: doc, headers: { 'content-type': 'application/json' } });
  assert.deepEqual(r.map((x) => x.passed), [true, true, false, true]);
});

test('secrets substitution and redaction', () => {
  process.env.SYNMON_TEST_ENV = 'env-value-1';
  const s = new RunSecrets({ token: 'tok-12345' });
  const out = s.substitute({ h: 'Bearer ${secret:token}', e: '${env:SYNMON_TEST_ENV}', n: 5 });
  assert.deepEqual(out, { h: 'Bearer tok-12345', e: 'env-value-1', n: 5 });
  assert.equal(scrub('x tok-12345 y'), 'x *** y');
  assert.throws(() => s.substitute('${secret:nope}'), /not available/);
  s.dispose();
  assert.equal(scrub('tok-12345'), 'tok-12345');
});

test('api runner against local server', async () => {
  const srv = http.createServer((req, res) => {
    if (req.headers.authorization !== 'Bearer tok-12345') { res.writeHead(401).end(); return; }
    res.writeHead(200, { 'Content-Type': 'application/json' }).end(JSON.stringify(doc));
  });
  await new Promise((r) => srv.listen(0, r));
  const url = `http://127.0.0.1:${srv.address().port}/health`;
  const s = new RunSecrets({ token: 'tok-12345' });
  const job = {
    name: 't', type: 'api', timeoutMs: 5000,
    api: { url, headers: { Authorization: 'Bearer ${secret:token}' }, extract: [{ name: 'count', jsonPath: '$.items.length' }] },
    assertions: [{ name: 'up', source: 'jsonpath', path: '$.status', op: 'eq', value: 'UP' }, { name: 'fast', source: 'latency', op: 'lt', value: 2000 }],
  };
  const r = await runApi(job, s);
  assert.equal(r.status, 'succeeded', r.error);
  const names = r.metrics.map((m) => m.name);
  for (const n of ['synmon_http_duration_ms', 'synmon_http_status_code', 'synmon_http_ttfb_ms', 'synmon_assertion_passed', 'synmon_extracted_value']) {
    assert.ok(names.includes(n), `missing ${n}`);
  }
  assert.equal(r.output.extracted.count, 2);
  // wrong secret -> 401 -> failed with a readable reason
  const r2 = await runApi({ ...job, assertions: [{ name: 'status', source: 'status', op: 'eq', value: 200 }] }, new RunSecrets({ token: 'bad-1234' }));
  assert.equal(r2.status, 'failed');
  assert.match(r2.error, /status: expected eq 200, got 401/);
  // timeout
  const slow = http.createServer(() => {});
  await new Promise((r) => slow.listen(0, r));
  await assert.rejects(runApi({ name: 's', type: 'api', api: { url: `http://127.0.0.1:${slow.address().port}/`, timeoutMs: 300 } }, s), /timeout/);
  srv.close(); slow.close(); s.dispose();
  slow.closeAllConnections();
});

test('egress guard blocks cloud metadata endpoints', async () => {
  const { isBlockedAddress, checkUrl } = await import('../src/egress.js');
  for (const ip of ['169.254.169.254', '169.254.170.23', '::ffff:169.254.169.254', 'fd00:ec2::254', 'fe80::1', '100.100.100.200']) {
    assert.equal(isBlockedAddress(ip), true, ip);
  }
  for (const ip of ['10.0.0.1', '8.8.8.8', '2001:db8::1', '172.16.0.1']) assert.equal(isBlockedAddress(ip), false, ip);
  assert.throws(() => checkUrl('http://169.254.169.254/latest/meta-data/'), /blocked/);
  assert.throws(() => checkUrl('http://metadata.google.internal/computeMetadata/v1/'), /blocked/);
  assert.throws(() => checkUrl('http://[fd00:ec2::254]/'), /blocked/);
  checkUrl('https://example.com/health');
  const r = await runApi({ id: 'j', name: 'imds', type: 'api', timeoutMs: 2000, api: { url: 'http://169.254.169.254/latest/meta-data/' } },
    new RunSecrets({}), undefined).catch((e) => ({ error: e.message }));
  assert.match(JSON.stringify(r), /blocked/);
  process.env.SYNMON_BLOCK_METADATA = 'false';
  checkUrl('http://169.254.169.254/');
  delete process.env.SYNMON_BLOCK_METADATA;
});

test('config and protocol versions: current and n-1 accepted', async () => {
  const { checkConfigVersion, CONFIG_VERSION, PROTOCOL } = await import('../src/config.js');
  assert.equal(checkConfigVersion(undefined), 1);
  assert.equal(checkConfigVersion('1'), 1);
  assert.equal(checkConfigVersion(String(CONFIG_VERSION)), CONFIG_VERSION);
  assert.throws(() => checkConfigVersion(String(CONFIG_VERSION + 1)), /newer release/);
  assert.throws(() => checkConfigVersion('x'), /integer/);
  const { Comm } = await import('../src/comm.js');
  const c = Object.create(Comm.prototype);
  c.cfg = { protocolVersion: PROTOCOL };
  c.noteVersions({ release: '0.1.0', protocolVersion: 1 });
  c.noteVersions({ release: '0.1.0', protocolVersion: 1 });
  assert.equal(c.lastVersions, '0.1.0|1|undefined');
});
