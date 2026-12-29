'use strict';
// 固定验收脚本：只读取 /candidate 下的普通文件，按 SPEC 中的普通数据求值，不执行候选内任何代码。
const fs = require('fs');
const path = require('path');
let ROOT = '/candidate';
const SPEC = /*SPEC*/ null;

function isRel(p) {
  return typeof p === 'string' && p.length > 0 && p.length <= 1024 && !p.includes('\\') && !p.includes(':') &&
    !p.startsWith('/') && p.split('/').every((s) => s && s !== '.' && s !== '..') && path.posix.normalize(p) === p;
}
function regular(p) {
  if (!isRel(p)) throw new Error('path');
  const full = path.posix.join(ROOT, p);
  const st = fs.lstatSync(full);
  if (st.isSymbolicLink() || !st.isFile()) throw new Error('regular');
  return full;
}
function read(p) { return fs.readFileSync(regular(p), 'utf8'); }
function walk(v, keys) {
  for (const k of keys) {
    if (v === null || typeof v !== 'object' || !Object.prototype.hasOwnProperty.call(v, k)) throw new Error('json_path');
    v = v[k];
  }
  return v;
}
function deepEqual(a, b) {
  if (a === b) return true;
  if (a === null || b === null || typeof a !== 'object' || typeof b !== 'object') return false;
  if (Array.isArray(a) !== Array.isArray(b)) return false;
  const ka = Object.keys(a), kb = Object.keys(b);
  return ka.length === kb.length && ka.every((k) => Object.prototype.hasOwnProperty.call(b, k) && deepEqual(a[k], b[k]));
}
function evaluate(a) {
  switch (a.kind) {
    case 'file_contains': return typeof a.text === 'string' && read(a.path).includes(a.text);
    case 'file_not_contains': return typeof a.text === 'string' && !read(a.path).includes(a.text);
    case 'json_equals': return Array.isArray(a.json_path) && deepEqual(walk(JSON.parse(read(a.path)), a.json_path), a.value);
    case 'file_refs': {
      if (!Array.isArray(a.json_path)) return false;
      const refs = walk(JSON.parse(read(a.path)), a.json_path);
      return Array.isArray(refs) && refs.length > 0 && refs.every((r) => isRel(r) && regular(r));
    }
    default: return false;
  }
}
function run(root, spec) {
  ROOT = root;
  const results = [];
  let ok = Array.isArray(spec.assertions) && spec.assertions.length > 0;
  for (const a of spec.assertions || []) {
    const name = typeof a.name === 'string' && a.name ? a.name : a.kind + ':' + a.path;
    let passed = false;
    try { passed = evaluate(a) === true; } catch (e) { passed = false; }
    if (!passed) ok = false;
    results.push({ name, kind: a.kind, path: a.path, ok: passed });
  }
  return { ok, results };
}
module.exports = run;
module.exports.SPEC = SPEC;
if (require.main === module) {
  const report = run(ROOT, SPEC);
  console.log(JSON.stringify(report));
  process.exit(report.ok ? 0 : 1);
}
