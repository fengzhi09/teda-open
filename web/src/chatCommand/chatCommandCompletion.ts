/**
 * 网页主对话的本地命令识别与光标后缀补全（T65/T67 网页侧核验）。
 *
 * 与终端 internal/tui/chatcmd.go 的入口规则保持一致：
 * - 只识别单行草稿；多行正文整体按自然语言处理，行内的 `L@session` 示例不会命中。
 * - 从光标左侧找最近的有效入口：`@` 左侧紧邻操作字母，字母左侧是起点、空白或开括号；
 *   反斜杠转义与普通邮箱不触发；光标右侧不参与。
 * - 操作字母与对象名严格区分大小写。
 *
 * 网页只登记后台已有只读能力的对象（task / agent / suite），不照搬终端尚未开放的对象，
 * 也不为缺失的能力虚构成功结果。
 */

export type ChatCommandOp = 'L' | 'V' | 'H';

export interface ChatCommandOpDef {
  key: ChatCommandOp;
  label: string;
}

export interface ChatCommandResourceDef {
  name: 'task' | 'agent' | 'suite';
  label: string;
}

/** 网页已接入的操作：列出、查看、帮助。U@ 等需写回选择状态的命令本端尚未开放。 */
export const WEB_CHAT_COMMAND_OPS: readonly ChatCommandOpDef[] = [
  { key: 'L', label: '列出' },
  { key: 'V', label: '查看' },
  { key: 'H', label: '帮助' },
];

/** 网页后台已有只读来源的对象；session/file/skill/kg 等终端对象未接入，不在此登记。 */
export const WEB_CHAT_COMMAND_RESOURCES: readonly ChatCommandResourceDef[] = [
  { name: 'task', label: '任务' },
  { name: 'agent', label: 'Agent' },
  { name: 'suite', label: '能力套件' },
];

export interface ChatCommandSpan {
  /** 需要替换的区间：操作字母起点到光标 */
  start: number;
  end: number;
}

export type ChatCommandMatch =
  | { kind: 'none' }
  | { kind: 'help'; op: ChatCommandOp; resource: string; span: ChatCommandSpan }
  | {
      kind: 'selector';
      op: ChatCommandOp;
      resource: string;
      typePrefix: string;
      query: string;
      explicitId: string;
      hasId: boolean;
      span: ChatCommandSpan;
    }
  | { kind: 'unresolved'; op: ChatCommandOp; token: string; span: ChatCommandSpan };

export interface ChatCommandCandidate {
  id: string;
  label: string;
  /** 候选来源：对象、任务、Agent、能力套件 */
  source: string;
  detail?: string;
  /** 选中后替换 span 的完整文本 */
  insert: string;
}

const OP_BY_KEY = new Map(WEB_CHAT_COMMAND_OPS.map((def) => [def.key, def]));
const RESOURCE_BY_NAME = new Map(WEB_CHAT_COMMAND_RESOURCES.map((def) => [def.name, def]));

function lookupOp(key: string): ChatCommandOpDef | undefined {
  return OP_BY_KEY.get(key as ChatCommandOp);
}

function isResourceName(name: string): boolean {
  return RESOURCE_BY_NAME.has(name as ChatCommandResourceDef['name']);
}

function resourcesWithPrefix(prefix: string): ChatCommandResourceDef[] {
  return WEB_CHAT_COMMAND_RESOURCES.filter((def) => def.name.startsWith(prefix));
}

function isBoundaryBefore(text: string, i: number): boolean {
  if (i < 0 || i >= text.length) return true;
  const ch = text[i];
  if (ch === ' ' || ch === '\t' || ch === '\n' || ch === '\r' || ch === '(' || ch === '[' || ch === '{' || ch === '<') {
    return true;
  }
  return ch === '（' || ch === '「' || ch === '《' || ch === '【';
}

/** 按给定的操作字母表截断 rest，避免把同一行里的下一个命令入口并入当前对象名。 */
function cutAtNextEntry(rest: string): string {
  for (let p = 1; p < rest.length; p += 1) {
    if (rest[p] !== '@' || rest[p - 1] === '\\') continue;
    if (lookupOp(rest[p - 1]) && p - 2 >= 0 && isBoundaryBefore(rest, p - 2)) {
      return rest.slice(0, p - 1);
    }
  }
  return rest;
}

interface ScannedEntry {
  op: ChatCommandOpDef;
  span: ChatCommandSpan;
  name: string;
  tail: string;
  emptyRest: boolean;
  spaceAfterAt: boolean;
}

function scanCommandToken(text: string, cursor: number): ScannedEntry | null {
  const bounded = Math.max(0, Math.min(cursor, text.length));
  const left = text.slice(0, bounded);
  let at = -1;
  let op: ChatCommandOpDef | undefined;
  for (let p = left.length - 1; p >= 0; p -= 1) {
    if (left[p] !== '@' || p === 0 || left[p - 1] === '\\') continue;
    const def = lookupOp(left[p - 1]);
    if (def && isBoundaryBefore(left, p - 2)) {
      at = p;
      op = def;
      break;
    }
  }
  if (at < 0 || !op) return null;

  const rest = cutAtNextEntry(left.slice(at + 1));
  const entry: ScannedEntry = {
    op,
    span: { start: at - 1, end: bounded },
    name: '',
    tail: '',
    emptyRest: false,
    spaceAfterAt: false,
  };
  if (rest === '') {
    entry.emptyRest = true;
    return entry;
  }
  if (rest[0] === ' ' || rest[0] === '\t') {
    entry.spaceAfterAt = true;
    return entry;
  }
  const end = rest.search(/[ \t#]/);
  const cut = end < 0 ? rest.length : end;
  entry.name = rest.slice(0, cut);
  entry.tail = rest.slice(cut);
  return entry;
}

/**
 * 以光标为界向左找最近的命令入口；只看光标左侧文本。
 * 多行草稿、邮箱、转义入口、`@` 后紧跟空白均不识别。
 */
export function matchChatSelector(text: string, cursor: number): ChatCommandMatch {
  if (/[\r\n]/.test(text)) return { kind: 'none' };
  const entry = scanCommandToken(text, cursor);
  if (!entry) return { kind: 'none' };
  const op = entry.op.key;
  if (entry.op.key === 'H') {
    return {
      kind: 'help',
      op,
      resource: entry.name,
      span: entry.span,
    };
  }
  if (entry.spaceAfterAt) {
    return { kind: 'unresolved', op, token: `${op}@`, span: entry.span };
  }

  const match: Extract<ChatCommandMatch, { kind: 'selector' }> = {
    kind: 'selector',
    op,
    resource: '',
    typePrefix: '',
    query: '',
    explicitId: '',
    hasId: false,
    span: entry.span,
  };
  if (entry.tail.startsWith('#')) {
    match.hasId = true;
    match.explicitId = entry.tail.slice(1);
  } else if (entry.tail !== '') {
    match.query = entry.tail.replace(/^[ \t]+/, '');
  }
  if (entry.name === '') return match;

  if (isResourceName(entry.name)) {
    match.resource = entry.name;
    return match;
  }
  if (resourcesWithPrefix(entry.name).length > 0) {
    match.typePrefix = entry.name;
    return match;
  }
  if (entry.name.includes('.') && !entry.tail.startsWith('#')) {
    // 含点号且无 # 的片段按域名/邮箱放行，不拦截普通自然语言。
    return { kind: 'none' };
  }
  return { kind: 'unresolved', op, token: `${op}@${entry.name}`, span: entry.span };
}

/** 对象名候选：`L@`、`L@ta` 等尚未写全对象时使用。 */
export function objectCandidates(match: ChatCommandMatch): ChatCommandCandidate[] {
  if (match.kind !== 'selector' || match.resource !== '' || match.hasId) return [];
  return resourcesWithPrefix(match.typePrefix).map((def) => ({
    id: def.name,
    label: def.label,
    source: '对象',
    insert: `${match.op}@${def.name}`,
  }));
}

/** 任务候选：来源为后台任务列表（只读）。 */
export function taskCandidates(
  match: ChatCommandMatch,
  tasks: ReadonlyArray<{ task_id: string; goal?: string; stage?: string }>,
): ChatCommandCandidate[] {
  if (match.kind !== 'selector' || match.resource !== 'task' || match.hasId) return [];
  const query = match.query.trim().toLowerCase();
  return tasks
    .filter((task) => {
      if (!query) return true;
      return (
        task.task_id.toLowerCase().includes(query) ||
        (task.goal ?? '').toLowerCase().includes(query)
      );
    })
    .map((task) => ({
      id: task.task_id,
      label: task.goal || `任务 ${task.task_id}`,
      source: '任务',
      detail: task.stage,
      insert: `${match.op}@task#${task.task_id}`,
    }));
}

/** Agent 候选：来源为顾问能力。 */
export function agentCandidates(
  match: ChatCommandMatch,
  agents: ReadonlyArray<{ ref: string; label: string; available?: boolean }>,
): ChatCommandCandidate[] {
  if (match.kind !== 'selector' || match.resource !== 'agent' || match.hasId) return [];
  return agents.map((agent) => ({
    id: agent.ref,
    label: agent.label || agent.ref,
    source: 'Agent',
    detail: agent.available === false ? '不可用' : undefined,
    insert: `${match.op}@agent#${agent.ref}`,
  }));
}

/** 能力套件候选：来源为看板只读元数据。 */
export function suiteCandidates(
  match: ChatCommandMatch,
  suites: ReadonlyArray<{ suite_id: string; name?: string; mode?: string }>,
): ChatCommandCandidate[] {
  if (match.kind !== 'selector' || match.resource !== 'suite' || match.hasId) return [];
  return suites.map((suite) => ({
    id: suite.suite_id,
    label: suite.name || suite.suite_id,
    source: '能力套件',
    detail: suite.mode,
    insert: `${match.op}@suite#${suite.suite_id}`,
  }));
}


/** 网页已接入命令的帮助文案；不列出本端未开放的对象或操作。 */
export function chatCommandHelp(resource: string): string {
  if (!resource) {
    return '网页已接入：L@task 列出任务、L@agent 列出 Agent、L@suite 列出能力套件、V@task#编号 查看任务、V@suite#编号 查看套件、H@ 查看本帮助。';
  }
  switch (resource) {
    case 'task':
      return 'task（任务）已接入：L@task 列出后台任务；V@task#编号 只读查看任务详情。均不发送给聊天模型。';
    case 'agent':
      return 'agent（Agent）已接入：L@agent 列出顾问能力中的基础 Agent 与编码档位（只读）。';
    case 'suite':
      return 'suite（能力套件）已接入：L@suite 列出预置套件；V@suite#编号 查看版本、交付物与副作用（只读）。';
    default:
      return `网页未接入 ${resource} 对象：不会补全，也不会发送给聊天模型；Esc 收起并保留草稿。`;
  }
}

export function commandTokenLabel(match: ChatCommandMatch): string {
  if (match.kind === 'none') return '';
  if (match.kind === 'help') return `${match.op}@${match.resource}`;
  if (match.kind === 'unresolved') return match.token;
  const idPart = match.hasId ? `#${match.explicitId}` : '';
  return `${match.op}@${match.resource || match.typePrefix}${idPart}`;
}


/** 应用候选：只替换 span，保留前后原文与多行内容。 */
export function applyChatCommandCandidate(
  text: string,
  span: ChatCommandSpan,
  insert: string,
): { text: string; cursor: number } {
  const start = Math.max(0, Math.min(span.start, text.length));
  const end = Math.max(start, Math.min(span.end, text.length));
  return {
    text: `${text.slice(0, start)}${insert}${text.slice(end)}`,
    cursor: start + insert.length,
  };
}
