const fs = require('fs');
const path = require('path');
const { spawn } = require('child_process');
const boot = JSON.parse(process.env.TEDA_L2_BOOT);
function resolveTarget(base, rel) {
  if (!base) { return rel; }
  const root = base === 'home' ? process.env.HOME : (base === 'tmp' ? process.env.TMPDIR : '');
  if (!root || !path.isAbsolute(root) || !rel || path.isAbsolute(rel) || rel.split(/[\\/]/).includes('..')) { console.error('teda-launcher: invalid target path'); process.exit(78); }
  return path.join(root, rel);
}
let caPath = '';
if (boot.ca) {
  if (boot.ca.mode !== 'node_bundled' || !boot.ca.path || !boot.ca.env) { console.error('teda-launcher: unsupported ca mode'); process.exit(78); }
  const targetCA = resolveTarget(boot.ca.base, boot.ca.path);
  const pem = require('tls').rootCertificates.join('\n') + '\n';
  if (!pem.startsWith('-----BEGIN CERTIFICATE-----') || pem.length > boot.ca.max_bytes) { console.error('teda-launcher: bundled ca bundle empty or oversized'); process.exit(78); }
  fs.mkdirSync(path.dirname(targetCA), { recursive: true, mode: 0o700 });
  fs.writeFileSync(targetCA, pem, { mode: 0o600 });
  fs.chmodSync(targetCA, 0o600);
  caPath = targetCA;
  console.error('teda-launcher: ca node_bundled certs=' + (pem.match(/-----BEGIN CERTIFICATE-----/g) || []).length + ' sha256=' + require('crypto').createHash('sha256').update(pem).digest('hex').slice(0, 16));
}
for (const f of boot.files || []) {
  const targetPath = resolveTarget(f.base, f.path);
  let content = f.content;
  if (f.content_env) { content = process.env[f.content_env]; }
  if (f.lines_env) { content = f.lines_env.map((n) => process.env[n]).join('\n') + '\n'; }
  if (content === undefined) { console.error('teda-launcher: missing env for ' + f.path); process.exit(78); }
  fs.mkdirSync(path.dirname(targetPath), { recursive: true, mode: 0o700 });
  fs.writeFileSync(targetPath, content, { mode: 0o600 });
}
const env = Object.assign({}, process.env);
for (const k of boot.unset || []) { delete env[k]; }
for (const k of boot.set_env || []) { env[k[0]] = k[1]; }
for (const k of boot.set_env_path || []) { env[k[0]] = resolveTarget(k[1], k[2]); }
if (caPath) { env[boot.ca.env] = caPath; }
const child = spawn(boot.cmd[0], boot.cmd.slice(1), { stdio: 'inherit', env });
for (const sig of ['SIGTERM', 'SIGINT', 'SIGHUP']) { process.on(sig, () => { if (!child.killed) { child.kill(sig); } }); }
child.on('error', () => { process.exit(127); });
child.on('exit', (code, sig) => { process.exit(code === null ? (sig ? 128 + 15 : 1) : code); });
