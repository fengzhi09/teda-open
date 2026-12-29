package goalcheck

// 固定的内置声明式验收脚本的权威实现。校验、规范化、脚本生成与固定资料识别都只在 goalcheck 内，
// backendlaunch 只保留薄适配，避免依赖环。
//
// 验收容器只把候选挂到 /candidate、把私有测试树挂到 /checks，并以 node /checks/check.js 运行。
// 写入私有测试树的 check.js 由两部分组成：一段固定不变的解释器代码，以及一行由 Go 生成、
// 经过 ValidateAssertions 校验的普通数据 SPEC；SPEC 以 JSON 字符串交给 JSON.parse，绝不作为 JS
// 对象字面量或表达式求值。旧断言只用 fs 读取 /candidate 下的普通文件并按数据求值，
// 不加载候选内文件、不 eval、不执行候选内的任何代码。
//
// js_export_equals 是唯一需要执行候选代码的类型：固定父进程 check.js 掌握预期值，只在 /candidate
// 处于现有隔离验收容器内时，以固定 argv 启动同目录的固定加载器子进程 export-loader.cjs；加载器经 stdin
// 收取一次性 nonce、候选相对路径、导出名与 JSON 参数，导入候选模块、调用导出，并把实际返回值经 fd 3
// 送回。父进程只接受带正确 nonce 的单条结果并做 JSON 深比较；候选的 process.exit(0)、死循环、抛错、
// console 输出、非 JSON 返回、缺少导出或异步拒绝都只能判失败。加载器不是沙箱，隔离仍由验收容器承担。
// 宿主从不运行用户工程代码。

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

const (
	ExportLoaderFile = "export-loader.cjs"
	SpecMarker       = "/*SPEC*/ \"null\""
)

// CheckScript 是固定脚本；唯一占位 /*SPEC*/ "null" 由 SpecLiteral 填入 JSON 数据字符串。
const CheckScript = `'use strict';
// 固定验收脚本：旧断言只读取 /candidate 下的普通文件；js_export_equals 由固定父进程把候选模块交给
// 固定加载器子进程执行，父进程掌握预期值，只比较子进程实际返回的 JSON 值。
const fs = require('fs');
const path = require('path');
const crypto = require('crypto');
const childProcess = require('child_process');
// 禁止候选用 SIGUSR1 打开本进程的 inspector；父进程只做固定裁决，不提供调试入口。
process.on('SIGUSR1', function () {});
let ROOT = '/candidate';
const SPEC = JSON.parse(/*SPEC*/ "null");
const LOADER = path.join(__dirname, 'export-loader.cjs');
const MAX_RESULT_BYTES = 1 << 20;
// 子进程只继承固定的必要环境项；不复制父进程的全部环境，也不转发 NODE_OPTIONS/NODE_PATH。
const LOADER_ENV_KEYS = ['PATH', 'HOME', 'LANG', 'LC_ALL', 'TZ'];
function loaderEnv() {
  const env = {};
  for (let i = 0; i < LOADER_ENV_KEYS.length; i++) {
    const key = LOADER_ENV_KEYS[i];
    if (typeof process.env[key] === 'string') env[key] = process.env[key];
  }
  return env;
}

function isRel(p) {
  return typeof p === 'string' && p.length > 0 && p.length <= 1024 && !p.includes('\\') && !p.includes(':') &&
    !p.startsWith('/') && p.split('/').every((s) => s && s !== '.' && s !== '..') && path.posix.normalize(p) === p;
}
function isModulePath(p) {
  return isRel(p) && (p.endsWith('.js') || p.endsWith('.mjs') || p.endsWith('.cjs'));
}
function regular(p) {
  if (!isRel(p)) throw new Error('path');
  const absRoot = fs.realpathSync(ROOT);
  const parts = p.split('/');
  let cur = ROOT;
  for (let i = 0; i < parts.length; i++) {
    cur = path.posix.join(cur, parts[i]);
    const st = fs.lstatSync(cur);
    if (st.isSymbolicLink()) throw new Error('symlink');
    if (i === parts.length - 1 ? !st.isFile() : !st.isDirectory()) throw new Error('regular');
  }
  const abs = fs.realpathSync(cur);
  const rootPrefix = absRoot.endsWith('/') ? absRoot : absRoot + '/';
  if (abs !== absRoot && !abs.startsWith(rootPrefix)) throw new Error('escape');
  return cur;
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
function isExportName(name) {
  if (typeof name !== 'string' || name.length === 0 || name.length > 64) return false;
  if (!/^[A-Za-z_$][A-Za-z0-9_$]*$/.test(name)) return false;
  switch (name) {
    case '__proto__': case 'prototype': case 'constructor':
    case '__defineGetter__': case '__defineSetter__':
    case '__lookupGetter__': case '__lookupSetter__':
    case 'hasOwnProperty': case 'isPrototypeOf':
    case 'propertyIsEnumerable': case 'toLocaleString':
    case 'toString': case 'valueOf':
      return false;
    default:
      return true;
  }
}
function jsExportEquals(a) {
  if (!isExportName(a.text)) throw new Error('export');
  if (a.json_path !== undefined) throw new Error('json_path');
  if (!isModulePath(a.path)) throw new Error('module');
  regular(a.path);
  const value = a.value;
  if (!value || typeof value !== 'object' || Array.isArray(value)) throw new Error('value');
  const keys = Object.keys(value);
  if (keys.length !== 2 || !Object.prototype.hasOwnProperty.call(value, 'args') ||
      !Object.prototype.hasOwnProperty.call(value, 'expected') || !Array.isArray(value.args)) throw new Error('value');
  const nonce = crypto.randomBytes(24).toString('hex');
  const loaderStat = fs.lstatSync(LOADER);
  if (!loaderStat.isFile() || loaderStat.isSymbolicLink()) throw new Error('loader');
  const request = JSON.stringify({ nonce: nonce, root: fs.realpathSync(ROOT), path: a.path, name: a.text, args: value.args });
  const res = childProcess.spawnSync(process.execPath, [LOADER], {
    input: request,
    stdio: ['pipe', 'ignore', 'ignore', 'pipe'],
    maxBuffer: MAX_RESULT_BYTES,
    env: loaderEnv()
  });
  if (res.error || res.status !== 0 || !res.output || !res.output[3]) throw new Error('loader');
  if (res.output[3].length > MAX_RESULT_BYTES) throw new Error('loader');
  const lines = res.output[3].toString('utf8').split('\n');
  if (lines.length !== 3 || lines[0] !== nonce || lines[2] !== '') throw new Error('loader');
  let report;
  try { report = JSON.parse(lines[1]); } catch (e) { throw new Error('loader'); }
  if (!report || report.ok !== true || !Object.prototype.hasOwnProperty.call(report, 'value')) throw new Error('export');
  return deepEqual(report.value, value.expected);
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
    case 'js_export_equals': return jsExportEquals(a);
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
  // 系统固定验收脚本只允许在验证容器的 /checks 部署、以 /candidate 为候选根启动加载器；
  // 其他宿主路径一律失败，避免被当作任意工程执行入口。
  if (__dirname !== '/checks' || ROOT !== '/candidate' || LOADER !== '/checks/export-loader.cjs') {
    console.log(JSON.stringify({ ok: false, results: [], error: 'deploy' }));
    process.exit(1);
  }
  const report = run(ROOT, SPEC);
  console.log(JSON.stringify(report));
  process.exit(report.ok ? 0 : 1);
}
`

// ExportLoaderScript 是固定的导出加载器：预期值从不进入本进程，只有候选根、相对路径、导出名、
// JSON 参数与一次性 nonce 经 stdin 传入；实际返回值经 fd 3 按约定行格式送回父进程。
const ExportLoaderScript = `'use strict';
// 固定导出加载器：父进程掌握预期值；本进程只导入候选模块、调用导出并回传实际返回值。
const fs = require('fs');
const path = require('path');
const { pathToFileURL } = require('url');
const stringify = JSON.stringify;
const hasOwn = Object.prototype.hasOwnProperty;
const objectKeys = Object.keys;
const objectCreate = Object.create;
const objectSetPrototypeOf = Object.setPrototypeOf;
const arrayIsArray = Array.isArray;
const arrayCtor = Array;
const numberIsFinite = Number.isFinite;
const objectGetPrototypeOf = Object.getPrototypeOf;
const reflectApply = Reflect.apply;
const setCtor = Set;
const writeSync = fs.writeSync.bind(fs);
const reallyExit = typeof process.reallyExit === 'function' ? process.reallyExit.bind(process) : process.exit.bind(process);

function isRel(p) {
  return typeof p === 'string' && p.length > 0 && p.length <= 1024 && !p.includes('\\') && !p.includes(':') &&
    !p.startsWith('/') && p.split('/').every((s) => s && s !== '.' && s !== '..') && path.posix.normalize(p) === p;
}
function isExportName(name) {
  if (typeof name !== 'string' || name.length === 0 || name.length > 64) return false;
  if (!/^[A-Za-z_$][A-Za-z0-9_$]*$/.test(name)) return false;
  switch (name) {
    case '__proto__': case 'prototype': case 'constructor':
    case '__defineGetter__': case '__defineSetter__':
    case '__lookupGetter__': case '__lookupSetter__':
    case 'hasOwnProperty': case 'isPrototypeOf':
    case 'propertyIsEnumerable': case 'toLocaleString':
    case 'toString': case 'valueOf':
      return false;
    default:
      return true;
  }
}
function fail(nonce, code) {
  try { writeSync(3, nonce + '\n' + stringify({ ok: false, error: code }) + '\n'); } catch (e) {}
  reallyExit(0);
}
function readStdin() {
  const chunks = [];
  for (;;) {
    const buf = Buffer.allocUnsafe(65536);
    let n;
    try { n = fs.readSync(0, buf, 0, buf.length, null); } catch (e) {
      if (e.code === 'EAGAIN') continue;
      if (e.code === 'EOF') break;
      throw e;
    }
    if (n === 0) break;
    chunks.push(buf.subarray(0, n));
  }
  return Buffer.concat(chunks).toString('utf8');
}
function checkFile(root, rel) {
  if (!isRel(rel)) throw new Error('path');
  const parts = rel.split('/');
  let cur = root;
  for (let i = 0; i < parts.length; i++) {
    cur = path.resolve(cur, parts[i]);
    const st = fs.lstatSync(cur);
    if (st.isSymbolicLink()) throw new Error('symlink');
    if (i === parts.length - 1 ? !st.isFile() : !st.isDirectory()) throw new Error('regular');
  }
  const realRoot = fs.realpathSync(root);
  const real = fs.realpathSync(cur);
  const rootPrefix = realRoot.endsWith('/') ? realRoot : realRoot + '/';
  if (real !== realRoot && !real.startsWith(rootPrefix)) throw new Error('escape');
  return cur;
}
function encodeValue(value) {
  const ancestors = new setCtor();
  let nodes = 0;
  function walk(v, depth) {
    if (++nodes > 200000 || depth > 64) throw new Error('limit');
    if (v === null) return null;
    const t = typeof v;
    if (t === 'string' || t === 'boolean') return v;
    if (t === 'number') {
      if (!numberIsFinite(v)) throw new Error('non-finite');
      return v;
    }
    if (t !== 'object') throw new Error('non-json');
    if (ancestors.has(v)) throw new Error('circular');
    if (typeof v.toJSON === 'function') throw new Error('non-json');
    ancestors.add(v);
    let out;
    if (arrayIsArray(v)) {
      out = new arrayCtor(v.length);
      objectSetPrototypeOf(out, null);
      for (let i = 0; i < v.length; i++) {
        if (!hasOwn.call(v, i)) throw new Error('sparse');
        out[i] = walk(v[i], depth + 1);
      }
    } else {
      const proto = objectGetPrototypeOf(v);
      if (proto !== Object.prototype && proto !== null) throw new Error('non-plain');
      out = objectCreate(null);
      const keys = objectKeys(v);
      for (let i = 0; i < keys.length; i++) out[keys[i]] = walk(v[keys[i]], depth + 1);
    }
    ancestors.delete(v);
    return out;
  }
  return walk(value, 0);
}
async function main() {
  let nonce = '';
  try {
    const req = JSON.parse(readStdin());
    if (!req || typeof req !== 'object' || arrayIsArray(req)) return fail('', 'request');
    nonce = typeof req.nonce === 'string' ? req.nonce : '';
    if (!/^[0-9a-f]{48}$/.test(nonce)) return fail('', 'nonce');
    if (typeof req.root !== 'string' || !path.isAbsolute(req.root)) return fail(nonce, 'root');
    if (typeof req.path !== 'string' || !isRel(req.path)) return fail(nonce, 'path');
    if (!req.path.endsWith('.js') && !req.path.endsWith('.mjs') && !req.path.endsWith('.cjs')) return fail(nonce, 'path');
    if (!isExportName(req.name)) return fail(nonce, 'name');
    if (!arrayIsArray(req.args)) return fail(nonce, 'args');
    const file = checkFile(req.root, req.path);
    const mod = await import(pathToFileURL(file).href);
    let fn = null;
    if (hasOwn.call(mod, req.name)) fn = mod[req.name];
    else if (hasOwn.call(mod, 'default')) {
      const d = mod.default;
      if (req.name === 'default') fn = d;
      else if (d !== null && (typeof d === 'object' || typeof d === 'function') && hasOwn.call(d, req.name)) fn = d[req.name];
    }
    if (typeof fn !== 'function') return fail(nonce, 'export');
    const value = await reflectApply(fn, undefined, req.args);
    const payload = stringify({ ok: true, value: encodeValue(value) });
    writeSync(3, nonce + '\n' + payload + '\n');
    reallyExit(0);
  } catch (e) {
    fail(nonce, 'call');
  }
}
main();
`

// 验收断言类型。它们只是数据，由固定的内置 node 脚本在验收容器内对 /candidate 的真实内容求值。
const (
	// KindFileContains 要求相对文件存在且为普通文件，内容包含 Text。
	KindFileContains = "file_contains"
	// KindFileNotContains 要求相对文件存在且为普通文件，内容不包含 Text。
	KindFileNotContains = "file_not_contains"
	// KindJSONEquals 要求相对 JSON 文件中 JSONPath 指向的值与 Value 严格相等。
	KindJSONEquals = "json_equals"
	// KindFileRefs 要求相对 JSON 文件中 JSONPath 指向的字符串数组每一项都是候选内的干净相对路径，且指向普通文件。
	KindFileRefs = "file_refs"
	// KindJSExportEquals 要求候选内相对路径的 JS 模块导出名为 Text 的函数，以 Value.args 调用后
	// 的实际返回值与 Value.expected 做 JSON 深比较。Text 只是单个导出名，不接受表达式或原型名；
	// Value 只允许 args 与 expected 两个键，禁止 json_path。执行只发生在隔离验收容器内的固定子进程中。
	KindJSExportEquals = "js_export_equals"
)

// CheckFile 是固定验收脚本的文件名；ExportLoaderFile 是固定导出加载器的文件名。
const CheckFile = "check.js"

// ErrAssertion 表示验收断言不合法；只接受普通数据与干净的相对路径。
var ErrAssertion = errors.New("验收断言不合法")

// ValidateAssertions 只接受普通数据：固定类型、干净相对路径、有界的文本与 JSON 值。
func ValidateAssertions(assertions []Assertion) error {
	if len(assertions) > 256 {
		return fmt.Errorf("%w：断言数量过多", ErrAssertion)
	}
	for i, a := range assertions {
		if err := ValidateRelPath(a.Path); err != nil {
			return fmt.Errorf("%w：第 %d 条的路径 %q", ErrAssertion, i+1, a.Path)
		}
		if len(a.Name) > 128 {
			return fmt.Errorf("%w：第 %d 条名称过长", ErrAssertion, i+1)
		}
		switch a.Kind {
		case KindFileContains, KindFileNotContains:
			if a.Text == "" || len(a.Text) > 4096 {
				return fmt.Errorf("%w：第 %d 条需要 1 到 4096 字节的文本", ErrAssertion, i+1)
			}
		case KindJSONEquals:
			if len(a.JSONPath) == 0 || len(a.Value) == 0 || !json.Valid(a.Value) || len(a.Value) > 16<<10 {
				return fmt.Errorf("%w：第 %d 条需要 json_path 与合法的 value", ErrAssertion, i+1)
			}
			for _, key := range a.JSONPath {
				if strings.ContainsAny(key, "\x00\\") {
					return fmt.Errorf("%w：第 %d 条的 json_path 含非法字符", ErrAssertion, i+1)
				}
			}
		case KindFileRefs:
			if len(a.JSONPath) == 0 {
				return fmt.Errorf("%w：第 %d 条需要 json_path", ErrAssertion, i+1)
			}
		case KindJSExportEquals:
			if a.JSONPath != nil {
				return fmt.Errorf("%w：第 %d 条禁止 json_path", ErrAssertion, i+1)
			}
			if err := ValidateJSExport(a.Path, a.Text, a.Value); err != nil {
				return fmt.Errorf("%w：第 %d 条 %w", ErrAssertion, i+1, err)
			}
		default:
			return fmt.Errorf("%w：第 %d 条类型 %q 不受支持", ErrAssertion, i+1, a.Kind)
		}
	}
	return nil
}

// ValidateRelPath 校验候选内相对路径：非空、无绝对路径、无 .. 段、无反斜杠与控制字符。
func ValidateRelPath(p string) error {
	if p == "" || len(p) > 1024 || strings.HasPrefix(p, "/") || strings.ContainsAny(p, "\x00\\") ||
		filepath.IsAbs(p) || strings.ContainsRune(p, ':') {
		return ErrAssertion
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return ErrAssertion
		}
	}
	if path.Clean(p) != p {
		return ErrAssertion
	}
	return nil
}

// AssertionPaths 返回断言涉及的候选相对路径（去重排序），作为固定验收器的 allowed_paths。
func AssertionPaths(assertions []Assertion) []string {
	seen := map[string]bool{}
	for _, a := range assertions {
		seen[a.Path] = true
	}
	out := make([]string, 0, len(seen))
	for p := range seen {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// CanonicalAssertions 返回校验后的规范化副本：名称去空白、Value 规范化。摘要与固定脚本共用同一规范串。
func CanonicalAssertions(assertions []Assertion) ([]Assertion, error) {
	if err := ValidateAssertions(assertions); err != nil {
		return nil, err
	}
	normalized := append([]Assertion(nil), assertions...)
	for i := range normalized {
		normalized[i].Name = strings.TrimSpace(normalized[i].Name)
		canonical, err := canonicalValue(normalized[i].Kind, normalized[i].Value)
		if err != nil {
			return nil, err
		}
		normalized[i].Value = canonical
	}
	return normalized, nil
}

// Spec 把断言序列化为脚本内的 JSON 数据；数值经 UseNumber 保留原文，摘要与脚本共用同一规范串。
func Spec(assertions []Assertion) (string, error) {
	normalized, err := CanonicalAssertions(assertions)
	if err != nil {
		return "", err
	}
	raw, err := json.Marshal(struct {
		Assertions []Assertion `json:"assertions"`
	}{normalized})
	if err != nil {
		return "", ErrAssertion
	}
	spec := string(raw)
	spec = strings.ReplaceAll(spec, "\u2028", "\\u2028")
	spec = strings.ReplaceAll(spec, "\u2029", "\\u2029")
	return spec, nil
}

// SpecLiteral 把断言序列化为脚本内的 JSON.parse 字符串字面量；数据只作为字符串解析，
// 不作为 JS 对象字面量，也不参与表达式求值。
func SpecLiteral(assertions []Assertion) (string, error) {
	spec, err := Spec(assertions)
	if err != nil {
		return "", err
	}
	encoded, err := json.Marshal(spec)
	if err != nil {
		return "", ErrAssertion
	}
	return string(encoded), nil
}

// Files 返回已校验断言对应的固定验收脚本文件（check.js 含本次断言数据，export-loader.cjs 为固定加载器）。
// 纯函数，不触碰磁盘；调用方负责以私有权限写入受管测试树并拒绝符号链接等异常类型。
func Files(assertions []Assertion) (map[string][]byte, error) {
	literal, err := SpecLiteral(assertions)
	if err != nil {
		return nil, err
	}
	script := strings.Replace(CheckScript, SpecMarker, literal, 1)
	return map[string][]byte{
		CheckFile:        []byte(script),
		ExportLoaderFile: []byte(ExportLoaderScript),
	}, nil
}

// IdentifyFixedFiles 严格核对一组文件是否恰好是系统固定验收资料：check.js 必须由固定模板单次替换
// SPEC 占位生成，export-loader.cjs 必须逐字节等于固定加载器，且内嵌断言必须仍然合法。
// 任何差异都返回 ok=false，用于辨认旧版私有自动验收登记；绝不据此把自定义检查猜测为自动资料。
func IdentifyFixedFiles(files map[string][]byte) (string, bool) {
	if len(files) != 2 {
		return "", false
	}
	if !bytes.Equal(files[ExportLoaderFile], []byte(ExportLoaderScript)) {
		return "", false
	}
	check := files[CheckFile]
	if bytes.Contains(check, []byte(SpecMarker)) {
		return "", false
	}
	fixed := strings.SplitN(CheckScript, SpecMarker, 2)
	if len(fixed) != 2 {
		return "", false
	}
	prefix, suffix := []byte(fixed[0]), []byte(fixed[1])
	if !bytes.HasPrefix(check, prefix) || !bytes.HasSuffix(check, suffix) || len(check) <= len(prefix)+len(suffix) {
		return "", false
	}
	literal := check[len(prefix) : len(check)-len(suffix)]
	var spec string
	if err := json.Unmarshal(literal, &spec); err != nil {
		return "", false
	}
	var parsed struct {
		Assertions []Assertion `json:"assertions"`
	}
	if err := json.Unmarshal([]byte(spec), &parsed); err != nil {
		return "", false
	}
	if _, err := CanonicalAssertions(parsed.Assertions); err != nil {
		return "", false
	}
	return spec, true
}

// canonicalValue 返回写入摘要与固定脚本的数据原文。js_export_equals 用 UseNumber 解码后
// 重新编码，既按对象键排序稳定摘要，又保留数值字面量，避免经过 float64 失真；其余类型沿用 any
// 规范化，既有登记的摘要语义不变。
func canonicalValue(kind string, value json.RawMessage) (json.RawMessage, error) {
	if len(value) == 0 {
		return nil, nil
	}
	if kind == KindJSExportEquals {
		dec := json.NewDecoder(bytes.NewReader(value))
		dec.UseNumber()
		var v any
		if err := dec.Decode(&v); err != nil {
			return nil, ErrAssertion
		}
		if _, err := dec.Token(); err != io.EOF {
			return nil, ErrAssertion
		}
		canonical, err := json.Marshal(v)
		if err != nil {
			return nil, ErrAssertion
		}
		return canonical, nil
	}
	var v any
	if err := json.Unmarshal(value, &v); err != nil {
		return nil, ErrAssertion
	}
	canonical, err := json.Marshal(v)
	if err != nil {
		return nil, ErrAssertion
	}
	return canonical, nil
}
