// Assertions turn a response (or page) into pass/fail results.
//
// { "name": "status ok", "source": "status",   "op": "eq",  "value": 200 }
// { "name": "fast",      "source": "latency",  "op": "lt",  "value": 800 }
// { "name": "healthy",   "source": "jsonpath", "path": "$.status", "op": "eq", "value": "UP" }
// { "name": "has items", "source": "jsonpath", "path": "$.items.length", "op": "gte", "value": 1 }
// { "name": "json ct",   "source": "header",   "path": "content-type", "op": "contains", "value": "json" }
// { "name": "body",      "source": "body",     "op": "matches", "value": "OK|ready" }
// { "name": "title",     "source": "title",    "op": "contains", "value": "Dashboard" }   (UI)
// { "name": "cert",      "source": "certExpiryDays", "op": "gt", "value": 14 }          (API, https)
//
// ops: eq ne gt gte lt lte contains notContains matches exists notExists in
import { first } from './jsonpath.js';

function test(actual, op, expected) {
  switch (op) {
    case 'eq': return actual === expected || (actual != null && String(actual) === String(expected));
    case 'ne': return !test(actual, 'eq', expected);
    case 'gt': return Number(actual) > Number(expected);
    case 'gte': return Number(actual) >= Number(expected);
    case 'lt': return Number(actual) < Number(expected);
    case 'lte': return Number(actual) <= Number(expected);
    case 'contains': return actual != null && String(actual).includes(String(expected));
    case 'notContains': return actual == null || !String(actual).includes(String(expected));
    case 'matches': return actual != null && new RegExp(expected).test(String(actual));
    case 'exists': return actual !== undefined && actual !== null;
    case 'notExists': return actual === undefined || actual === null;
    case 'in': return Array.isArray(expected) && expected.some((e) => test(actual, 'eq', e));
    default: throw new Error(`unknown assertion op ${op}`);
  }
}

// ctx: { status, headers, body, json, latencyMs, certExpiryDays, title, url }
export function sourceValue(a, ctx) {
  switch (a.source) {
    case 'status': return ctx.status;
    case 'latency': return ctx.latencyMs;
    case 'header': return ctx.headers?.[String(a.path).toLowerCase()];
    case 'body': return ctx.body;
    case 'jsonpath':
      if (ctx.json === undefined) return undefined;
      return first(ctx.json, a.path);
    case 'certExpiryDays': return ctx.certExpiryDays;
    case 'title': return ctx.title;
    case 'url': return ctx.url;
    default: throw new Error(`unknown assertion source ${a.source}`);
  }
}

export function evaluate(assertions, ctx) {
  return (assertions ?? []).map((a, i) => {
    const name = a.name || `assertion_${i}`;
    try {
      const actual = sourceValue(a, ctx);
      const passed = test(actual, a.op ?? 'eq', a.value);
      return { name, passed, actual: summarize(actual), expected: a.value, op: a.op ?? 'eq' };
    } catch (e) {
      return { name, passed: false, error: e.message };
    }
  });
}

function summarize(v) {
  if (typeof v === 'string' && v.length > 200) return v.slice(0, 200) + '…';
  if (v && typeof v === 'object') {
    const s = JSON.stringify(v);
    return s.length > 200 ? s.slice(0, 200) + '…' : v;
  }
  return v;
}
