export const PROFESSION_READ = 'ui.professions.read';
export const PROFESSION_APPLY = 'ui.professions.apply';

export interface ProfessionScope {
  expected_backend_instance_id: string;
  expected_workspace_id: string;
  goal_id: string;
}

export interface VersionRef {
  package_id: string;
  sha256: string;
}

export interface ProfessionVersion extends VersionRef {
  version: number;
  name: string;
  source: string;
  created_at: string;
}

export type Suite = 'presales' | 'delivery-review' | 'custom';
export interface ProfessionCase {
  id: string;
  input: string;
  expected: string;
}

export interface Outcome {
  status: 'pass' | 'fail' | 'error';
  reason?: string;
  answer?: string;
  elapsed_ms: number;
  total_tokens?: number;
}

export interface Comparison extends ProfessionCase {
  baseline?: Outcome;
  candidate?: Outcome;
  change: 'pending' | 'improved' | 'regressed' | 'unchanged' | 'inconclusive';
}

export interface Evaluation {
  run_id: string;
  version: ProfessionVersion;
  suite: Suite;
  sample_sha256: string;
  model: string;
  status: 'running' | 'completed' | 'cancelled' | 'interrupted';
  started_at: string;
  elapsed_ms: number;
  total_calls: number;
  completed_calls: number;
  cases: Comparison[];
  reason?: string;
}

export interface ProfessionMCP {
  id: string;
  name: string;
  profession: string;
  role_name: string;
  suite_id: string;
  status: 'auto' | 'paused' | 'confirm' | 'unavailable';
  reason: string;
  tools: string[];
  binding?: string;
  last?: {
    status: 'used' | 'failed' | 'revoked' | 'denied';
    tool: string;
    at: string;
    reason: string;
  };
}

export type MCPDecision = { action: 'allow_mcp' | 'revoke_mcp'; mcp_id: string; mcp_binding: string };

export type Operation =
  | MCPDecision
  | { action: 'import'; name: string; text: string; source: string; package_id?: string }
  | ({ action: 'activate' | 'disable' } & VersionRef)
  | ({ action: 'evaluate'; suite: Suite; cases?: ProfessionCase[] } & VersionRef)
  | { action: 'cancel'; run_id: string };

export type ProfessionArgs = ProfessionScope & (
  | { action?: never; package_id?: string; sha256?: string }
  | (Operation & { command_id: string; expected_revision: number; confirmed: true })
);

export interface ProfessionOut {
  instance_id: string;
  workspace_id: string;
  goal_id: string;
  revision: number;
  model?: string;
  versions: ProfessionVersion[];
  active?: ProfessionVersion;
  imported?: ProfessionVersion;
  binding_error?: string;
  mcp?: ProfessionMCP[];
  last_used?: ProfessionVersion;
  evaluations?: Evaluation[];
  text?: string;
}

export function versionRef({ package_id, sha256 }: VersionRef): VersionRef {
  return { package_id, sha256 };
}

export function sameVersion(a?: VersionRef, b?: VersionRef) {
  return Boolean(a && b && a.package_id === b.package_id && a.sha256 === b.sha256);
}

function validVersion(v: ProfessionVersion) {
  return v && typeof v.name === 'string' && Boolean(v.package_id) && v.version > 0 && /^[0-9a-f]{64}$/.test(v.sha256);
}

const nonempty = (value: unknown): value is string => typeof value === 'string' && Boolean(value.trim());

function validMCP(item: ProfessionMCP) {
  if (!item || ![item.id, item.name, item.profession, item.suite_id, item.reason].every(nonempty) ||
      typeof item.role_name !== 'string' || !['auto', 'confirm', 'paused', 'unavailable'].includes(item.status) ||
      !Array.isArray(item.tools) || !item.tools.every(nonempty) ||
      (item.binding !== undefined && !nonempty(item.binding)) ||
      (item.status !== 'unavailable' && (!item.binding || !item.tools.length))) return false;
  const last = item.last;
  return last === undefined || Boolean(last && ['used', 'failed', 'revoked', 'denied'].includes(last.status) &&
    nonempty(last.tool) && nonempty(last.at) && Number.isFinite(Date.parse(last.at)) && typeof last.reason === 'string');
}

export function validateReply(out: ProfessionOut, args: ProfessionArgs) {
  if (!out || out.workspace_id !== args.expected_workspace_id || out.instance_id !== args.expected_backend_instance_id ||
      out.goal_id !== args.goal_id) throw new Error('职业包回执不属于当前目标，请重新打开。');
  if (out.mcp !== undefined && (!Array.isArray(out.mcp) || !out.mcp.every(validMCP) ||
      new Set(out.mcp.map(item => item.id)).size !== out.mcp.length)) {
    throw new Error('工具授权清单或调用回执不完整，请重新读取。');
  }
  if (args.action === 'allow_mcp' || args.action === 'revoke_mcp') {
    const expected = args.action === 'allow_mcp' ? 'auto' : 'paused';
    if (out.revision !== args.expected_revision + 1 || out.mcp?.find(item => item.id === args.mcp_id)?.status !== expected) {
      throw new Error('未取得本目标的工具授权回执，请刷新核对。');
    }
  }
  if (!Number.isSafeInteger(out.revision) || out.revision < 0 || !Array.isArray(out.versions) ||
      !out.versions.every(validVersion) ||
      (args.action === 'import' && !out.versions.some(v => sameVersion(v, out.imported))) ||
      (args.action === 'activate' && !sameVersion(args, out.active)) ||
      (args.action === 'disable' && out.active) || (out.active && !out.versions.some(v => sameVersion(v, out.active))) ||
      (out.last_used && !validVersion(out.last_used)) || (out.evaluations &&
        (!Array.isArray(out.evaluations) || !out.evaluations.every(e => e && validVersion(e.version) && Array.isArray(e.cases)))) ||
      (!args.action && args.sha256 && (typeof out.text !== 'string' || !out.versions.some(v =>
        v.package_id === args.package_id && v.sha256 === args.sha256)))) {
    throw new Error('职业包回执不完整，请重读当前版本。');
  }
  return out;
}

const bytes = (value: string) => new TextEncoder().encode(value).length;

export async function readProfessionFile(file: File) {
  if (!/\.md$/i.test(file.name) || bytes(file.name) > 120 || Array.from(file.name).length > 80 || /[:/\\]/.test(file.name)) {
    throw new Error('请选本地 .md 文件，文件名最多 80 字且不超过 120 字节。');
  }
  if (!file.size || file.size > 32768) throw new Error('请选非空的 Markdown 文件，最大 32 KiB。');
  const raw = await file.arrayBuffer();
  let text: string;
  try {
    text = new TextDecoder('utf-8', { fatal: true, ignoreBOM: true }).decode(raw);
  } catch {
    throw new Error('请先将文件另存为 UTF-8 编码。');
  }
  if (!text.trim() || text.includes('\0')) throw new Error('文件为空白或包含无效字符。');
  // 仅提取显示名称。文件正文按原样送给本机，不解释 YAML 中的工具或脚本。
  const meta = /^\uFEFF?---\s*\r?\n([\s\S]*?)\r?\n---[ \t]*\r?$/m.exec(text);
  const title = (meta && /^name:[ \t]*(.+)$/im.exec(meta[1])?.[1]?.trim().replace(/^["']|["']$/g, '')) ||
    /^#\s+(.+)$/m.exec(text)?.[1]?.trim() || file.name.slice(0, -3);
  return { name: Array.from(title.replace(/[:/\\]/g, '·')).slice(0, 80).join(''), text, source: file.name };
}

export function customCases(json: string): ProfessionCase[] {
  let data: unknown;
  try { data = JSON.parse(json); } catch { throw new Error('请检查题集的 JSON 格式。'); }
  if (!Array.isArray(data) || !data.length || data.length > 8) throw new Error('自定义题集需含 1 至 8 题。');
  const ids = new Set<string>();
  return data.map((item, index) => {
    const { id, input, expected } = item ?? {};
    if (![id, input, expected].every(s => typeof s === 'string' && s.trim()) ||
        bytes(id) > 96 || bytes(input) > 4096 || bytes(expected) > 512 || ids.has(id.trim())) {
      throw new Error(`第 ${index + 1} 题需有唯一编号、题面与预期答案。请检查格式和长度。`);
    }
    ids.add(id.trim());
    return { id: id.trim(), input, expected };
  });
}
