// Small JSONPath implementation (no dependencies). Supports:
//   $                root
//   .name ['name']   child
//   [0] [-1]         array index (negative from end)
//   [*] .*           wildcard
//   ..name           recursive descent
//   [?(@.a == 'x')]  filter with ==, !=, >, <, >=, <= against string/number/bool/null,
//                    or existence: [?(@.a)]
//   .length          length of an array/string (as last segment)

function tokenize(path) {
  if (!path.startsWith('$')) throw new Error(`JSONPath must start with $: ${path}`);
  const toks = [];
  let i = 1;
  while (i < path.length) {
    if (path.startsWith('..', i)) {
      i += 2;
      const m = /^([A-Za-z_$][\w$-]*|\*)/.exec(path.slice(i));
      if (!m) throw new Error(`bad recursive segment at ${i} in ${path}`);
      toks.push({ t: 'desc', k: m[1] });
      i += m[1].length;
    } else if (path[i] === '.') {
      i++;
      const m = /^([A-Za-z_$][\w$-]*|\*)/.exec(path.slice(i));
      if (!m) throw new Error(`bad segment at ${i} in ${path}`);
      toks.push(m[1] === '*' ? { t: 'wild' } : { t: 'child', k: m[1] });
      i += m[1].length;
    } else if (path[i] === '[') {
      const end = findClose(path, i);
      const inner = path.slice(i + 1, end).trim();
      i = end + 1;
      if (inner === '*') toks.push({ t: 'wild' });
      else if (/^-?\d+$/.test(inner)) toks.push({ t: 'index', n: Number(inner) });
      else if (/^(['"]).*\1$/.test(inner)) toks.push({ t: 'child', k: inner.slice(1, -1) });
      else if (inner.startsWith('?(') && inner.endsWith(')')) toks.push({ t: 'filter', f: parseFilter(inner.slice(2, -1)) });
      else throw new Error(`unsupported bracket expression [${inner}]`);
    } else {
      throw new Error(`unexpected '${path[i]}' at ${i} in ${path}`);
    }
  }
  return toks;
}

function findClose(s, start) {
  let depth = 0;
  let q = null;
  for (let i = start; i < s.length; i++) {
    const c = s[i];
    if (q) { if (c === q) q = null; continue; }
    if (c === '"' || c === "'") q = c;
    else if (c === '[') depth++;
    else if (c === ']' && --depth === 0) return i;
  }
  throw new Error(`unclosed [ in ${s}`);
}

function parseFilter(expr) {
  const m = /^@((?:\.[\w$-]+)+)\s*(==|!=|>=|<=|>|<)?\s*(.*)$/.exec(expr.trim());
  if (!m) throw new Error(`unsupported filter ${expr}`);
  const keys = m[1].split('.').filter(Boolean);
  let val;
  if (m[2]) {
    const raw = m[3].trim();
    if (/^(['"]).*\1$/.test(raw)) val = raw.slice(1, -1);
    else if (raw === 'true' || raw === 'false') val = raw === 'true';
    else if (raw === 'null') val = null;
    else if (!Number.isNaN(Number(raw))) val = Number(raw);
    else throw new Error(`bad filter value ${raw}`);
  }
  return (node) => {
    let v = node;
    for (const k of keys) {
      if (v == null || typeof v !== 'object') return false;
      v = v[k];
    }
    if (!m[2]) return v !== undefined;
    return compare(v, m[2], val);
  };
}

export function compare(a, op, b) {
  switch (op) {
    case '==': return a === b || (typeof a !== typeof b && String(a) === String(b));
    case '!=': return !compare(a, '==', b);
    case '>': return Number(a) > Number(b);
    case '<': return Number(a) < Number(b);
    case '>=': return Number(a) >= Number(b);
    case '<=': return Number(a) <= Number(b);
  }
  return false;
}

function descend(node, k, out) {
  if (node && typeof node === 'object') {
    for (const [key, v] of Object.entries(node)) {
      if (k === '*' || key === k) out.push(v);
      descend(v, k, out);
    }
  }
}

// query returns all matches.
export function query(obj, path) {
  const toks = tokenize(path);
  let cur = [obj];
  toks.forEach((tok, idx) => {
    const next = [];
    const last = idx === toks.length - 1;
    for (const n of cur) {
      switch (tok.t) {
        case 'child':
          if (last && tok.k === 'length' && (Array.isArray(n) || typeof n === 'string')) next.push(n.length);
          else if (n && typeof n === 'object' && tok.k in n) next.push(n[tok.k]);
          break;
        case 'index':
          if (Array.isArray(n)) {
            const i = tok.n < 0 ? n.length + tok.n : tok.n;
            if (i >= 0 && i < n.length) next.push(n[i]);
          }
          break;
        case 'wild':
          if (n && typeof n === 'object') next.push(...Object.values(n));
          break;
        case 'desc':
          descend(n, tok.k, next);
          break;
        case 'filter':
          if (Array.isArray(n)) next.push(...n.filter(tok.f));
          else if (n && typeof n === 'object') next.push(...Object.values(n).filter(tok.f));
          break;
      }
    }
    cur = next;
  });
  return cur;
}

// first returns the first match or undefined.
export function first(obj, path) {
  const r = query(obj, path);
  return r.length ? r[0] : undefined;
}
