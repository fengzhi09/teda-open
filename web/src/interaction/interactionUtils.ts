import { isAuthExpiredError, normalizeProblemCode, WebAPIError } from '../api/client';
import type {
  BoardDelivery,
  BoardGoal,
  CapabilitiesOut,
  InteractionAction,
  InteractionActionParams,
  InteractionCapabilities,
  InteractionControlRef,
  InteractionDeliveryMode,
  InteractionDeliveryVerification,
  InteractionDriverStatus,
  InteractionGetOut,
  InteractionGrant,
  InteractionProposal,
  InteractionReceipt,
  InteractionScope,
  InteractionTargetRef,
  InteractionTargetScopeRule,
} from '../api/types';

export const FUNC_INTERACTION_GET = 'ui.interaction.get';
export const FUNC_INTERACTION_GRANT = 'ui.interaction.grant';
export const FUNC_INTERACTION_REVOKE = 'ui.interaction.revoke';
export const FUNC_INTERACTION_PROPOSE = 'ui.interaction.propose';
export const FUNC_INTERACTION_APPROVE = 'ui.interaction.approve';
export const FUNC_INTERACTION_REJECT = 'ui.interaction.reject';
export const FUNC_INTERACTION_STOP = 'ui.interaction.stop';
export const FUNC_INTERACTION_RECONCILE = 'ui.interaction.reconcile';
export const FUNC_INTERACTION_EVIDENCE = 'ui.interaction.evidence';

export const ALL_INTERACTION_SCOPES: readonly InteractionScope[] = [
  'observe',
  'screenshot',
  'interact',
];

export const ALL_INTERACTION_ACTIONS: readonly InteractionAction[] = [
  'read',
  'verify',
  'screenshot',
  'click',
  'input',
  'navigate',
];

export const ALL_INTERACTION_DELIVERY_MODES: readonly InteractionDeliveryMode[] = [
  'coding_preview',
  'presales_practice',
];

export const CODING_PREVIEW_ALLOWED_ACTIONS: readonly InteractionAction[] = [
  'read',
  'verify',
  'screenshot',
  'input',
  'click',
];

export function isInteractionDeliveryMode(mode?: string | null): mode is InteractionDeliveryMode {
  return mode === 'coding_preview' || mode === 'presales_practice';
}

export function deliveryModeLabel(mode?: string | null): string {
  switch (mode) {
    case 'coding_preview':
      return '编程交付独立副本预览';
    case 'presales_practice':
      return '客服草稿练习窗口填充';
    default:
      return mode || '独立外部核验';
  }
}

export function deliveryModeShortLabel(mode?: string | null): string {
  switch (mode) {
    case 'coding_preview':
      return '交付预览';
    case 'presales_practice':
      return '练习窗口';
    default:
      return mode || '交付核验';
  }
}

export function isPresalesDeliveryKind(kind?: string | null): boolean {
  return (kind ?? '').trim() === 'presales_draft';
}

export function isCodingDeliveryKind(kind?: string | null): boolean {
  const k = (kind ?? '').trim();
  return k !== '' && k !== 'presales_draft';
}

export function deliveryStatusLabel(status?: string | null): string {
  switch ((status ?? '').trim().toLowerCase()) {
    case 'ready':
      return '已就绪';
    case 'withdrawn':
      return '已撤回';
    case 'superseded':
      return '已被新版替代';
    default:
      return status || '未知';
  }
}

export interface DeliveryVerificationDisplay {
  label: string;
  tone: 'accent' | 'warn' | 'muted';
  caveat: string;
  isSingleActionOnly: boolean;
}

/**
 * 如实区分原套件交付态与独立外部验证态：
 * - 绝不把单次 read/screenshot/input 等无完整业务断言的动作成功误报为“整份业务结果已通过”；
 * - 客服练习窗口仅表示对客正文已填入获准窗口，明确声明未发送且证据不记正文。
 */
export function describeDeliveryVerificationStatus(
  dv: Pick<
    InteractionDeliveryVerification,
    'mode' | 'verification_status' | 'mismatch' | 'mismatch_reason' | 'effect_status'
  >,
  latestReceipt?: InteractionReceipt | null,
): DeliveryVerificationDisplay {
  const status = (dv.verification_status || 'not_verified').trim().toLowerCase();
  const mode = (dv.mode || '').trim();

  if (dv.mismatch || status === 'mismatch') {
    return {
      label: '外部核验不一致（已阻断后续）',
      tone: 'warn',
      caveat:
        dv.mismatch_reason ||
        '外部验证证据与原交付预期不一致，同授权后续动作已阻断；原套件交付记录保持不变。',
      isSingleActionOnly: false,
    };
  }

  switch (status) {
    case 'not_verified':
      return {
        label: '尚未外部核验',
        tone: 'muted',
        caveat: '尚未发起外部浏览器或练习窗口核验，不影响原套件交付结果。',
        isSingleActionOnly: false,
      };
    case 'pending_approval':
      return {
        label: '待人工审批',
        tone: 'warn',
        caveat: '已生成冻结外部核验提案，等待人工单次审批后才会调用驱动。',
        isSingleActionOnly: false,
      };
    case 'running':
      return {
        label: '外部核验执行中',
        tone: 'muted',
        caveat: '外部工具正在受控执行，请以最终回执与断言为准。',
        isSingleActionOnly: false,
      };
    case 'verified': {
      if (mode === 'presales_practice') {
        return {
          label: '已填入练习窗口（仅填充，未发送）',
          tone: 'accent',
          caveat: '仅确认获准单店对客正文已填入已授权练习窗口，未执行发送，脱敏证据不记录正文。',
          isSingleActionOnly: false,
        };
      }
      if (latestReceipt) {
        const assertions = latestReceipt.assertions ?? [];
        const hasPassingAssertions =
          assertions.length > 0 && assertions.every((a) => a.passed);
        const isPureReadOrIntermediate =
          latestReceipt.action === 'read' ||
          latestReceipt.action === 'screenshot' ||
          latestReceipt.action === 'input' ||
          !hasPassingAssertions;

        if (isPureReadOrIntermediate) {
          return {
            label: '单步动作已完成（未判定整份业务通过）',
            tone: 'muted',
            caveat: `仅确认本次「${actionLabel(latestReceipt.action)}」动作执行完成，不代表整份业务结果已通过；请结合预期断言核验完整边界值（如库存 4→low、5→ok）。`,
            isSingleActionOnly: true,
          };
        }
        return {
          label: '最近核验动作断言通过（外部核验）',
          tone: 'accent',
          caveat:
            '仅确认最近一次外部核验动作与所附断言通过，与原套件验收历史相互独立；多项边界条件需逐一核验。',
          isSingleActionOnly: false,
        };
      }
      return {
        label: '外部动作已确认（非整份业务验收判定）',
        tone: 'muted',
        caveat:
          '仅反映最近一次受控外部动作已确认，不代表整份业务结果已全部通过；请打开回执核对具体动作与断言。',
        isSingleActionOnly: true,
      };
    }
    case 'needs_reconcile':
      return {
        label: '结果未知（需只读核对，禁止重试）',
        tone: 'warn',
        caveat: '外部动作中断、超时或断连，请使用只读核对查验实际结果，绝不自动重试。',
        isSingleActionOnly: false,
      };
    case 'stale':
      return {
        label: '外部验证已过时',
        tone: 'warn',
        caveat: '原交付已撤回或已被新版本替代，历史外部验证已过时，不可继续沿用。',
        isSingleActionOnly: false,
      };
    case 'blocked':
      return {
        label: '已阻断 / 未获批准',
        tone: 'warn',
        caveat: '外部核验提案被拒绝、取消、过期或执行前重查阻断，未影响原套件交付。',
        isSingleActionOnly: false,
      };
    case 'failed':
      return {
        label: '外部动作失败（原套件交付不受影响）',
        tone: 'warn',
        caveat: '外部工具执行失败，不等同于原套件失败，且未增加套件调用次数。',
        isSingleActionOnly: false,
      };
    default:
      return {
        label: status || '未知外部验证状态',
        tone: 'muted',
        caveat: '',
        isSingleActionOnly: false,
      };
  }
}

export function validateRelativePreviewPath(raw?: string): { valid: boolean; value: string; error?: string } {
  const trimmed = (raw ?? '').trim();
  if (!trimmed) {
    return { valid: true, value: '' };
  }
  if (containsSecretOrCredential(trimmed)) {
    return { valid: false, value: '', error: '相对预览路径疑似包含凭据或密钥，已拦截。' };
  }
  if (/^[a-z][a-z0-9+.-]*:/i.test(trimmed) || trimmed.startsWith('//')) {
    return {
      valid: false,
      value: '',
      error: '编程交付预览不接受 URL 或外部地址，只能填独立副本内的相对文件路径（如 index.html）。',
    };
  }
  if (trimmed.startsWith('/') || trimmed.startsWith('\\') || trimmed.includes('\\')) {
    return {
      valid: false,
      value: '',
      error: 'preview_path 必须为独立副本内的相对路径，禁止绝对路径或反斜杠。',
    };
  }
  if (trimmed.includes('?') || trimmed.includes('#')) {
    return {
      valid: false,
      value: '',
      error: 'preview_path 不能包含查询参数或锚点。',
    };
  }
  const segments = trimmed.split('/');
  if (segments.some((seg) => seg === '..' || seg === '.')) {
    return {
      valid: false,
      value: '',
      error: 'preview_path 禁止包含 .. 或 . 路径穿越片段。',
    };
  }
  return { valid: true, value: trimmed };
}

const DISALLOWED_CODING_PREVIEW_ROLES = new Set(['link', 'submit', 'menuitem']);
const DISALLOWED_CODING_PREVIEW_KEYWORDS = [
  'send',
  'submit',
  '发送',
  '发出',
  '提交',
  '群发',
  '外链',
  'http://',
  'https://',
];

export function isDisallowedCodingPreviewControl(control?: InteractionControlRef | null): boolean {
  if (!control) return false;
  const role = (control.role ?? '').trim().toLowerCase();
  if (DISALLOWED_CODING_PREVIEW_ROLES.has(role)) {
    return true;
  }
  const loc = (control.locator ?? '').trim().toLowerCase();
  if (
    loc.includes('href') ||
    loc.startsWith('a[') ||
    loc === 'a' ||
    loc.includes(' a ') ||
    loc.includes('>a') ||
    loc.includes('type="submit"') ||
    loc.includes("type='submit'") ||
    loc.includes('type=submit')
  ) {
    return true;
  }
  const combined = `${control.control_id ?? ''} ${control.label ?? ''} ${control.locator ?? ''}`
    .trim()
    .toLowerCase();
  return DISALLOWED_CODING_PREVIEW_KEYWORDS.some((kw) => combined.includes(kw));
}

export function findDeliveryVerificationMatch(
  delivery: Pick<BoardDelivery, 'id' | 'version'>,
  verifications: readonly InteractionDeliveryVerification[],
): InteractionDeliveryVerification | null {
  return (
    verifications.find(
      (dv) => dv.delivery_id === delivery.id && dv.delivery_version === delivery.version,
    ) ?? null
  );
}

export function getSelectableDeliveriesForMode(
  goal: BoardGoal | null,
  verifications: readonly InteractionDeliveryVerification[],
  mode: InteractionDeliveryMode,
): Array<{
  delivery_id: string;
  delivery_version: number;
  delivery_kind: string;
  delivery_status: string;
  is_latest: boolean;
  summary: string;
  store?: string;
  patch_digest?: string;
}> {
  const fromVer = verifications
    .filter((dv) =>
      mode === 'coding_preview'
        ? isCodingDeliveryKind(dv.delivery_kind) || dv.mode === 'coding_preview'
        : isPresalesDeliveryKind(dv.delivery_kind) || dv.mode === 'presales_practice',
    )
    .map((dv) => ({
      delivery_id: dv.delivery_id,
      delivery_version: dv.delivery_version,
      delivery_kind: dv.delivery_kind,
      delivery_status: dv.delivery_status,
      is_latest: dv.is_latest,
      summary: dv.delivery_summary || '',
      store: dv.store,
      patch_digest: dv.patch_digest,
    }));
  if (fromVer.length > 0) {
    return fromVer;
  }
  const raw = (goal?.deliveries ?? []).filter((d) =>
    mode === 'coding_preview' ? isCodingDeliveryKind(d.kind) : isPresalesDeliveryKind(d.kind),
  );
  if (raw.length === 0) return [];
  const latestVersion = Math.max(...raw.map((d) => d.version));
  return [...raw]
    .sort((a, b) => b.version - a.version)
    .map((d) => ({
      delivery_id: d.id,
      delivery_version: d.version,
      delivery_kind: d.kind,
      delivery_status: d.status,
      is_latest: d.version === latestVersion,
      summary: d.summary || '',
    }));
}

export const ASSERTION_KIND_OPTIONS = [
  { value: 'control_text_equals', label: '控件文本等于' },
  { value: 'control_text_contains', label: '控件文本包含' },
  { value: 'url_prefix', label: '地址前缀匹配' },
  { value: 'control_state', label: '控件状态匹配' },
] as const;

export const MAX_GRANT_TTL_SECONDS = 86400;
export const MAX_PROPOSAL_TTL_SECONDS = 1800;

export function scopeLabel(scope: string): string {
  switch (scope) {
    case 'observe':
      return '观察读取';
    case 'screenshot':
      return '局部截图';
    case 'interact':
      return '控件交互';
    default:
      return scope || '未知权限';
  }
}

export function scopeDescription(scope: string): string {
  switch (scope) {
    case 'observe':
      return '仅允许只读观察与核验，禁止输入文本、点击或跳转。';
    case 'screenshot':
      return '仅允许目标内局部或窗口截图，按目标私有保存，禁止全屏截图。';
    case 'interact':
      return '允许定向点击、非敏感文本输入与站内导航，每次执行前仍须人工单次批准。';
    default:
      return '未登记的作用域类型。';
  }
}

export function actionLabel(action: string): string {
  switch (action) {
    case 'read':
      return '读取控件';
    case 'verify':
      return '核验状态';
    case 'screenshot':
      return '局部截图';
    case 'click':
      return '点击控件';
    case 'input':
      return '输入非敏感文本';
    case 'navigate':
      return '站内导航';
    default:
      return action || '未知动作';
  }
}

export function requiredScopeForAction(action: string): InteractionScope | null {
  switch (action) {
    case 'read':
    case 'verify':
      return 'observe';
    case 'screenshot':
      return 'screenshot';
    case 'click':
    case 'input':
    case 'navigate':
      return 'interact';
    default:
      return null;
  }
}

export function driverKindLabel(kind: string): string {
  switch (kind) {
    case 'browser':
      return '浏览器';
    case 'desktop':
      return '桌面应用';
    case 'synthetic':
      return '合成测试驱动';
    default:
      return kind || '未知驱动';
  }
}

export function proposalStatusLabel(status: string): string {
  switch (status) {
    case 'pending':
      return '待审批';
    case 'approved':
      return '已批准';
    case 'rejected':
      return '已拒绝';
    case 'expired':
      return '已过期';
    case 'canceled':
      return '已取消';
    case 'claimed':
      return '已领取执行';
    case 'executed':
      return '已执行';
    default:
      return status || '未知状态';
  }
}

export function grantStatusLabel(status: string): string {
  switch (status) {
    case 'active':
      return '有效';
    case 'revoked':
      return '已撤权';
    case 'expired':
      return '已过期';
    default:
      return status || '未知';
  }
}

export function receiptStatusLabel(status: string): string {
  switch (status) {
    case 'running':
      return '执行中';
    case 'succeeded':
      return '已完成';
    case 'failed':
      return '失败';
    case 'canceled':
      return '已取消';
    case 'timed_out':
      return '已超时';
    case 'disconnected':
      return '连接中断';
    case 'revoked':
      return '因撤权中止';
    case 'interrupted':
      return '已中断';
    case 'unknown':
      return '状态未知';
    default:
      return status || '未知';
  }
}

export function effectStatusLabel(status: string): string {
  switch (status) {
    case 'not_applied':
      return '未生效';
    case 'confirmed':
      return '已确认生效';
    case 'unknown':
      return '外部效果未知';
    case 'reconciled_applied':
      return '核对确认已生效';
    case 'reconciled_not_applied':
      return '核对确认未生效';
    case 'verification_mismatch':
      return '结果与预期不符';
    default:
      return status || '未核实';
  }
}

export function stopStateLabel(state: string): string {
  switch (state) {
    case 'none':
      return '未停止';
    case 'stop_requested':
      return '已请求停止（待确认）';
    case 'stopped':
      return '已确认停止';
    default:
      return state || '未知';
  }
}

export function sideEffectLabel(level: string): string {
  if (level === 'state_change') return '可能改变外部状态';
  if (level === 'read_only') return '只读 / 无外部写入';
  return level || '未标注影响级别';
}

export function evidenceKindLabel(kind: string): string {
  if (kind === 'screenshot') return '局部截图';
  if (kind === 'observation') return '只读观察';
  return kind || '私有证据';
}

export function formatShortDigest(digest?: string): string {
  if (!digest) return '-';
  return digest.length > 16 ? `${digest.slice(0, 12)}…` : digest;
}

export function formatTimestamp(ts?: string): string {
  if (!ts) return '-';
  const parsed = Date.parse(ts);
  if (Number.isNaN(parsed)) return ts;
  try {
    return new Date(parsed).toLocaleString('zh-CN', { hour12: false });
  } catch {
    return ts;
  }
}

export function formatByteSize(bytes: number): string {
  if (!Number.isFinite(bytes) || bytes < 0) return '-';
  if (bytes < 1024) return `${bytes} B`;
  if (bytes < 1024 * 1024) return `${(bytes / 1024).toFixed(1)} KB`;
  return `${(bytes / (1024 * 1024)).toFixed(2)} MB`;
}

// --- 凭据 / 敏感控件前端护栏 ---

const RE_BEARER_OR_BASIC = /\b(bearer|basic)\s+[a-z0-9._~+/=-]{8,}/i;
const RE_AUTH_HEADER = /\bauthorization\s*[:=]\s*[^\s,;]{6,}/i;
const RE_KEY_VALUE_CRED =
  /\b(api[_-]?key|access[_-]?token|refresh[_-]?token|secret[_-]?key|client[_-]?secret|private[_-]?key|password|passwd|pwd|cookie|set-cookie|session[_-]?id|token)\s*[:=]\s*[^\s&;,]{4,}/i;
const RE_KNOWN_SECRET =
  /\b(sk-[a-z0-9_-]{12,}|ghp_[a-z0-9]{16,}|gho_[a-z0-9]{16,}|AKIA[0-9A-Z]{16}|xox[baprs]-[a-z0-9-]{10,}|eyJ[a-zA-Z0-9_-]{10,}\.[a-zA-Z0-9_-]{10,}\.[a-zA-Z0-9_-]{10,})/;
const RE_PEM_BLOCK = /-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----/;
const RE_URL_USERINFO = /https?:\/\/[^/\s@]+:[^/\s@]*@/i;
const SENSITIVE_QUERY_KEYS = [
  'token',
  'access_token',
  'api_key',
  'apikey',
  'secret',
  'password',
  'passwd',
  'auth',
  'authorization',
  'cookie',
  'session',
  'key',
];

export function containsSecretOrCredential(text?: string): boolean {
  if (!text || !text.trim()) return false;
  if (
    RE_BEARER_OR_BASIC.test(text) ||
    RE_AUTH_HEADER.test(text) ||
    RE_KEY_VALUE_CRED.test(text) ||
    RE_KNOWN_SECRET.test(text) ||
    RE_PEM_BLOCK.test(text) ||
    RE_URL_USERINFO.test(text)
  ) {
    return true;
  }
  // 检查内联 URL 敏感查询参数
  const urlMatches = text.match(/https?:\/\/[^\s"'<>]+/gi);
  if (urlMatches) {
    for (const candidate of urlMatches) {
      try {
        const u = new URL(candidate);
        if (u.username || u.password) return true;
        for (const [k] of u.searchParams.entries()) {
          const lk = k.toLowerCase();
          if (SENSITIVE_QUERY_KEYS.some((sk) => lk === sk || lk.includes(sk))) {
            return true;
          }
        }
      } catch {
        // 忽略非法 URL，交给结构校验
      }
    }
  }
  return false;
}

const SENSITIVE_CONTROL_ROLES = new Set([
  'password',
  'secret',
  'passphrase',
  'credential',
  'otp',
  'pin',
]);

const SENSITIVE_CONTROL_KEYWORDS = ['password', 'passwd', 'secret', '密码', '口令', '私钥', '密钥'];

export function isSensitiveControlInput(control?: InteractionControlRef | null): boolean {
  if (!control) return false;
  if (control.sensitive) return true;
  const role = (control.role ?? '').trim().toLowerCase();
  if (SENSITIVE_CONTROL_ROLES.has(role)) return true;
  const label = (control.label ?? '').trim().toLowerCase();
  const id = (control.control_id ?? '').trim().toLowerCase();
  const locator = (control.locator ?? '').trim().toLowerCase();
  const combined = `${label} ${id} ${locator}`;
  return SENSITIVE_CONTROL_KEYWORDS.some((kw) => combined.includes(kw));
}

export function isSafeImageMediaType(mediaType: string): boolean {
  const normalized = mediaType.split(';')[0]?.trim().toLowerCase() ?? '';
  return (
    normalized === 'image/png' ||
    normalized === 'image/jpeg' ||
    normalized === 'image/webp' ||
    normalized === 'image/gif'
  );
}

// --- 目标与授权规则格式化及匹配 ---

export function normalizeOrigin(raw: string): string | null {
  const trimmed = raw.trim();
  if (!trimmed || trimmed.includes('*')) return null;
  try {
    const u = new URL(trimmed);
    if (u.protocol !== 'http:' && u.protocol !== 'https:') return null;
    if (u.username || u.password) return null;
    return u.origin.toLowerCase();
  } catch {
    return null;
  }
}

export function validateHttpUrl(raw: string): { origin: string; normalizedUrl: string } | null {
  const trimmed = raw.trim();
  if (!trimmed || trimmed.includes('*')) return null;
  if (containsSecretOrCredential(trimmed)) return null;
  try {
    const u = new URL(trimmed);
    if (u.protocol !== 'http:' && u.protocol !== 'https:') return null;
    if (u.username || u.password) return null;
    if (u.pathname.includes('..')) return null;
    u.hash = '';
    return {
      origin: u.origin.toLowerCase(),
      normalizedUrl: u.toString(),
    };
  } catch {
    return null;
  }
}

function cleanPathPrefix(prefix: string): string {
  const trimmed = prefix.trim();
  if (!trimmed) return '';
  if (trimmed === '/') return '/';
  return trimmed.replace(/\/+$/, '');
}

function pathMatchesPrefix(targetPath: string, prefix: string): boolean {
  const clean = cleanPathPrefix(prefix);
  if (!clean || clean === '/') return true;
  const normTarget = targetPath || '/';
  if (normTarget === clean) return true;
  return normTarget.startsWith(`${clean}/`);
}

function urlMatchesRule(rawUrl: string, rule: InteractionTargetScopeRule): boolean {
  const parsed = validateHttpUrl(rawUrl);
  const ruleOrigin = normalizeOrigin(rule.site_origin ?? '');
  if (!parsed || !ruleOrigin || parsed.origin !== ruleOrigin) {
    return false;
  }
  if (!rule.path_prefix || rule.path_prefix === '/') {
    return true;
  }
  try {
    const u = new URL(parsed.normalizedUrl);
    return pathMatchesPrefix(u.pathname, rule.path_prefix);
  } catch {
    return false;
  }
}

export function targetMatchesRule(
  target: InteractionTargetRef,
  action: string,
  params: InteractionActionParams | undefined,
  rule: InteractionTargetScopeRule,
): boolean {
  if (target.kind !== rule.kind) return false;
  if (target.kind === 'site') {
    const targetOrigin = normalizeOrigin(target.site_origin || target.url || '');
    const ruleOrigin = normalizeOrigin(rule.site_origin ?? '');
    if (!targetOrigin || !ruleOrigin || targetOrigin !== ruleOrigin) return false;
    if (target.url && !urlMatchesRule(target.url, rule)) return false;
    if (action === 'navigate') {
      if (!params?.url || !urlMatchesRule(params.url, rule)) return false;
    }
    return true;
  }
  if (target.kind === 'window') {
    if (!rule.app_id || target.app_id !== rule.app_id) return false;
    if (rule.process_id && rule.process_id > 0 && target.process_id !== rule.process_id) {
      return false;
    }
    if (rule.window_id && target.window_id !== rule.window_id) {
      return false;
    }
    if (
      rule.window_title_prefix &&
      !(target.window_title ?? '').startsWith(rule.window_title_prefix)
    ) {
      return false;
    }
    return true;
  }
  return false;
}

export function formatTargetDisplay(target?: InteractionTargetRef | null): string {
  if (!target) return '未指定目标对象';
  if (target.kind === 'site') {
    return target.url || target.site_origin || '未知站点';
  }
  if (target.kind === 'window') {
    const parts: string[] = [];
    if (target.app_id) parts.push(`应用 ${target.app_id}`);
    if (target.window_id) parts.push(`窗口 ${target.window_id}`);
    if (target.process_id && target.process_id > 0) parts.push(`PID ${target.process_id}`);
    if (target.window_title) parts.push(`「${target.window_title}」`);
    return parts.join(' · ') || '未知窗口';
  }
  return `${target.kind}`;
}

export function formatScopeRuleDisplay(rule: InteractionTargetScopeRule): string {
  if (rule.kind === 'site') {
    const origin = rule.site_origin || '未知站点';
    return rule.path_prefix ? `${origin}${rule.path_prefix}` : origin;
  }
  if (rule.kind === 'window') {
    const parts: string[] = [`应用 ${rule.app_id || '-'}`];
    if (rule.window_id) parts.push(`窗口 ${rule.window_id}`);
    if (rule.process_id && rule.process_id > 0) parts.push(`PID ${rule.process_id}`);
    if (rule.window_title_prefix) parts.push(`标题前缀「${rule.window_title_prefix}」`);
    if (rule.practice_window) parts.push('练习窗口（practice_window）');
    return parts.join(' · ');
  }
  return rule.kind;
}

export function formatControlDisplay(control?: InteractionControlRef | null): string {
  if (!control || !control.control_id) return '目标级操作（无特定控件）';
  const suffix = [control.role, control.label].filter(Boolean).join(' / ');
  return suffix ? `${control.control_id}（${suffix}）` : control.control_id;
}

// --- 能力与驱动可用性诚实评估 ---

export interface InteractionFunctionAccess {
  get: boolean;
  grant: boolean;
  revoke: boolean;
  propose: boolean;
  approve: boolean;
  reject: boolean;
  stop: boolean;
  reconcile: boolean;
  evidence: boolean;
}

export interface InteractionAvailabilitySummary {
  capabilityKnown: boolean;
  funcs: InteractionFunctionAccess;
  protocolSupported: boolean;
  available: boolean;
  executionAvailable: boolean;
  drivers: InteractionDriverStatus[];
  usableDrivers: InteractionDriverStatus[];
  browserDrivers: InteractionDriverStatus[];
  desktopDrivers: InteractionDriverStatus[];
  otherDrivers: InteractionDriverStatus[];
  gaps: string[];
  reason: string;
}

export function inspectInteractionAvailability(
  capabilities: CapabilitiesOut | null,
  data: InteractionGetOut | null,
  loadError: string,
): InteractionAvailabilitySummary {
  const fnList = capabilities?.functions ?? [];
  const capabilityKnown = capabilities !== null;

  const funcs: InteractionFunctionAccess = {
    get: fnList.includes(FUNC_INTERACTION_GET),
    grant: fnList.includes(FUNC_INTERACTION_GRANT),
    revoke: fnList.includes(FUNC_INTERACTION_REVOKE),
    propose: fnList.includes(FUNC_INTERACTION_PROPOSE),
    approve: fnList.includes(FUNC_INTERACTION_APPROVE),
    reject: fnList.includes(FUNC_INTERACTION_REJECT),
    stop: fnList.includes(FUNC_INTERACTION_STOP),
    reconcile: fnList.includes(FUNC_INTERACTION_RECONCILE),
    evidence: fnList.includes(FUNC_INTERACTION_EVIDENCE),
  };

  const protocolSupported = funcs.get;
  const rawCap: InteractionCapabilities | null =
    data?.capabilities ?? capabilities?.interaction ?? null;
  const drivers: InteractionDriverStatus[] =
    data?.drivers?.length
      ? data.drivers
      : rawCap?.drivers?.length
        ? rawCap.drivers
        : [];
  const usableDrivers = drivers.filter((d) => d.enabled && d.available);
  const browserDrivers = drivers.filter((d) => d.kind === 'browser');
  const desktopDrivers = drivers.filter((d) => d.kind === 'desktop');
  const otherDrivers = drivers.filter((d) => d.kind !== 'browser' && d.kind !== 'desktop');

  const gaps: string[] = [];

  if (!capabilityKnown) {
    gaps.push('尚未核实后端受控动作能力，暂不开放写入操作。');
  } else if (!protocolSupported) {
    const unavailableItem = capabilities?.unavailable?.find(
      (item) => item.func_name === FUNC_INTERACTION_GET || item.func_name.startsWith('ui.interaction.'),
    );
    gaps.push(
      unavailableItem?.reason ||
        '当前网页会话未开放受控动作网页接口（缺少 ui.interaction.get），基础对话与工作区仍可继续。',
    );
  } else {
    if (loadError) {
      gaps.push(`读取受控动作状态失败：${loadError}`);
    }
    if (rawCap?.reason) {
      gaps.push(rawCap.reason);
    }
    if (rawCap && !rawCap.available && !rawCap.reason) {
      gaps.push('当前后端未启用受控动作引擎。');
    }
    if (data && drivers.length === 0) {
      gaps.push('当前尚未登记浏览器或桌面驱动，仍可查看说明；登记可用驱动后可发起授权与动作提案。');
    } else if (data || rawCap) {
      if (browserDrivers.length === 0) {
        gaps.push('浏览器驱动（BU）未登记。');
      } else if (!browserDrivers.some((d) => d.enabled && d.available)) {
        gaps.push('浏览器驱动（BU）已停用或当前不可用。');
      }
      if (desktopDrivers.length === 0) {
        gaps.push('桌面驱动（CU）未登记。');
      } else if (!desktopDrivers.some((d) => d.enabled && d.available)) {
        gaps.push('桌面驱动（CU）已停用或当前不可用。');
      }
    }
    const missingWriteFuncs: string[] = [];
    if (!funcs.grant) missingWriteFuncs.push('授权');
    if (!funcs.revoke) missingWriteFuncs.push('撤权');
    if (!funcs.propose) missingWriteFuncs.push('提案');
    if (!funcs.approve) missingWriteFuncs.push('批准');
    if (!funcs.reject) missingWriteFuncs.push('拒绝');
    if (!funcs.stop) missingWriteFuncs.push('停止');
    if (!funcs.reconcile) missingWriteFuncs.push('核对');
    if (!funcs.evidence) missingWriteFuncs.push('证据读取');
    if (missingWriteFuncs.length > 0 && protocolSupported) {
      gaps.push(`当前会话未开放以下受控动作接口：${missingWriteFuncs.join('、')}。`);
    }
  }

  return {
    capabilityKnown,
    funcs,
    protocolSupported,
    available: Boolean(protocolSupported && (rawCap?.available ?? usableDrivers.length > 0)),
    executionAvailable: Boolean(
      protocolSupported && (rawCap?.execution_available ?? usableDrivers.length > 0),
    ),
    drivers,
    usableDrivers,
    browserDrivers,
    desktopDrivers,
    otherDrivers,
    gaps,
    reason: gaps[0] ?? '',
  };
}

// --- 授权核对（镜像后端 findMatchingGrantTx） ---

export interface GrantMatchResult {
  matched: boolean;
  grant: InteractionGrant | null;
  reason: string;
}

export type GrantEffectiveBucket =
  | 'active'
  | 'revoked'
  | 'expired'
  | 'disabled'
  | 'pending_verify'
  | 'stale_revision'
  | 'goal_inactive'
  | 'goal_mismatch'
  | 'inactive';

export interface GrantEffectiveEvaluation {
  effective: boolean;
  bucket: GrantEffectiveBucket;
  label: string;
}

export interface GrantEffectiveContext {
  goalId?: string | null;
  goalRevision?: number;
  goalStatus?: string;
  drivers?: InteractionDriverStatus[];
  pendingRevokeGrantId?: string | null;
  nowMs?: number;
}

export function evaluateGrantEffective(
  grant: InteractionGrant,
  ctx: GrantEffectiveContext = {},
): GrantEffectiveEvaluation {
  if (ctx.goalId && grant.goal_id && grant.goal_id !== ctx.goalId) {
    return { effective: false, bucket: 'goal_mismatch', label: '异目标' };
  }
  const status = (grant.status ?? '').trim().toLowerCase();
  if (status === 'revoked' || Boolean(grant.revoked_at?.trim())) {
    return { effective: false, bucket: 'revoked', label: '已撤销' };
  }
  if (ctx.pendingRevokeGrantId && grant.grant_id === ctx.pendingRevokeGrantId) {
    return { effective: false, bucket: 'pending_verify', label: '撤权待核实' };
  }
  switch (status) {
    case 'disabled':
    case 'suspended':
    case 'paused':
    case 'inactive':
      return { effective: false, bucket: 'disabled', label: '已停用' };
    case 'canceled':
    case 'cancelled':
      return { effective: false, bucket: 'disabled', label: '已取消' };
    case '':
    case 'pending':
    case 'pending_verify':
    case 'pending_verification':
    case 'unverified':
    case 'verifying':
    case 'unknown':
      return { effective: false, bucket: 'pending_verify', label: '待核实' };
    case 'expired':
      return { effective: false, bucket: 'expired', label: '已过期' };
  }
  const exp = Date.parse(grant.expires_at);
  if (Number.isNaN(exp)) {
    return { effective: false, bucket: 'pending_verify', label: '待核实' };
  }
  const nowMs = ctx.nowMs ?? Date.now();
  if (nowMs >= exp) {
    return { effective: false, bucket: 'expired', label: '已过期' };
  }
  if (status !== 'active') {
    return { effective: false, bucket: 'inactive', label: '未生效' };
  }
  const goalStatus = (ctx.goalStatus ?? '').trim().toLowerCase();
  if (goalStatus && goalStatus !== 'active') {
    return { effective: false, bucket: 'goal_inactive', label: '目标非活动' };
  }
  const goalRevision = ctx.goalRevision ?? 0;
  if (goalRevision > 0) {
    if (!grant.goal_revision) {
      return { effective: false, bucket: 'pending_verify', label: '待核实' };
    }
    if (grant.goal_revision !== goalRevision) {
      return {
        effective: false,
        bucket: 'stale_revision',
        label: `旧修订 r${grant.goal_revision}`,
      };
    }
  }
  if (ctx.drivers?.length) {
    const driver = ctx.drivers.find((d) => d.id === grant.driver_id);
    if (driver) {
      if (!driver.enabled) {
        return { effective: false, bucket: 'disabled', label: '驱动已停用' };
      }
      if (grant.driver_version && driver.version && grant.driver_version !== driver.version) {
        return { effective: false, bucket: 'stale_revision', label: '驱动版本变更' };
      }
    }
  }
  return { effective: true, bucket: 'active', label: '有效' };
}

export function isGrantActiveNow(grant: InteractionGrant, nowMs = Date.now()): boolean {
  if (grant.status !== 'active' || Boolean(grant.revoked_at?.trim())) return false;
  const exp = Date.parse(grant.expires_at);
  if (Number.isNaN(exp)) return false;
  return nowMs < exp;
}

export function evaluateGrantForProposal(
  proposal: InteractionProposal,
  grants: InteractionGrant[],
  nowMs = Date.now(),
): GrantMatchResult {
  const requiresPracticeWindow = proposal.delivery?.mode === 'presales_practice';
  let seenRevoked = false;
  let seenExpired = false;
  let seenScopeDenied = false;
  let seenTargetOutOfScope = false;
  let seenNonPracticeWindow = false;
  let seenRevisionDrift = false;
  let seenDriverVerDrift = false;

  for (const g of grants) {
    if (g.goal_id !== proposal.goal_id || g.driver_id !== proposal.driver_id) {
      continue;
    }
    if (g.driver_version && proposal.driver_version && g.driver_version !== proposal.driver_version) {
      seenDriverVerDrift = true;
      continue;
    }
    const hasScope = g.scopes.includes(proposal.required_scope);
    const matchedRules = g.allowed_targets.filter((rule) =>
      targetMatchesRule(proposal.target, proposal.action, proposal.normalized_params, rule),
    );
    const matchesTarget = matchedRules.length > 0;
    const matchesPracticeWindow =
      !requiresPracticeWindow ||
      matchedRules.some((rule) => rule.kind === 'window' && Boolean(rule.practice_window));
    if (g.status === 'revoked') {
      if (hasScope && matchesTarget && matchesPracticeWindow) seenRevoked = true;
      continue;
    }
    const exp = Date.parse(g.expires_at);
    if (g.status === 'expired' || Number.isNaN(exp) || nowMs >= exp) {
      if (hasScope && matchesTarget && matchesPracticeWindow) seenExpired = true;
      continue;
    }
    if (g.goal_revision !== proposal.goal_revision) {
      if (hasScope && matchesTarget && matchesPracticeWindow) seenRevisionDrift = true;
      continue;
    }
    if (!hasScope) {
      seenScopeDenied = true;
      continue;
    }
    if (!matchesTarget) {
      seenTargetOutOfScope = true;
      continue;
    }
    if (!matchesPracticeWindow) {
      seenNonPracticeWindow = true;
      continue;
    }
    return {
      matched: true,
      grant: g,
      reason: requiresPracticeWindow
        ? `已匹配练习窗口有效授权 ${g.grant_id}（practice_window · ${scopeLabel(proposal.required_scope)}）`
        : `已匹配有效授权 ${g.grant_id}（${scopeLabel(proposal.required_scope)}）`,
    };
  }

  if (seenRevoked) {
    return {
      matched: false,
      grant: null,
      reason: `目标所需的「${scopeLabel(proposal.required_scope)}」授权已撤销，未授权不能执行。`,
    };
  }
  if (seenExpired) {
    return {
      matched: false,
      grant: null,
      reason: `目标所需的「${scopeLabel(proposal.required_scope)}」授权已过期，请重新按范围授权。`,
    };
  }
  if (seenRevisionDrift) {
    return {
      matched: false,
      grant: null,
      reason: '现有授权绑定于旧目标修订，请按当前目标修订重新授权。',
    };
  }
  if (seenNonPracticeWindow) {
    return {
      matched: false,
      grant: null,
      reason:
        '客服草稿仅允许填入已显式授权为练习窗口（practice_window=true）的具体窗口，普通窗口授权不可用于客服草稿填充。',
    };
  }
  if (seenTargetOutOfScope) {
    return {
      matched: false,
      grant: null,
      reason: '该提案的站点或窗口超出当前目标已授权范围，禁止越界执行。',
    };
  }
  if (seenScopeDenied) {
    return {
      matched: false,
      grant: null,
      reason: `当前授权未包含「${scopeLabel(proposal.required_scope)}」独立权限，只读或截图权限不能越权执行交互。`,
    };
  }
  if (seenDriverVerDrift) {
    return {
      matched: false,
      grant: null,
      reason: '授权绑定的驱动版本与该提案不一致，请按当前驱动版本重新授权。',
    };
  }
  return {
    matched: false,
    grant: null,
    reason: requiresPracticeWindow
      ? `当前目标缺少驱动「${proposal.driver_id}」的练习窗口（practice_window=true）交互授权，未授权不能批准执行。`
      : `当前目标缺少驱动「${proposal.driver_id}」的「${scopeLabel(proposal.required_scope)}」有效授权，未授权不能批准执行。`,
  };
}

// --- 审批绑定冻结与实时核验 ---

export interface ProposalDecisionBinding {
  instanceId: string;
  workspaceId?: string;
  goalId: string;
  goalTitle: string;
  goalRevision: number;
  proposalId: string;
  presentationDigest: string;
  paramsDigest: string;
  driverId: string;
  driverVersion: string;
  driverInstanceId: string;
  action: string;
  requiredScope: string;
  expiresAt: string;
  proposal: InteractionProposal;
}

export interface ProposalLiveValidation {
  state: 'active' | 'stale' | 'handled' | 'unauthorized_for_approve';
  reason: string;
  canApprove: boolean;
  canReject: boolean;
  grantCheck: GrantMatchResult;
  liveProposalStatus: string;
}

export function createProposalDecisionBinding(
  proposal: InteractionProposal,
  goal: BoardGoal,
  instanceId: string,
  workspaceId?: string,
): ProposalDecisionBinding {
  return {
    instanceId,
    workspaceId,
    goalId: goal.id,
    goalTitle: goal.title,
    goalRevision: proposal.goal_revision,
    proposalId: proposal.proposal_id,
    presentationDigest: proposal.presentation_digest,
    paramsDigest: proposal.params_digest,
    driverId: proposal.driver_id,
    driverVersion: proposal.driver_version,
    driverInstanceId: proposal.driver_instance_id,
    action: proposal.action,
    requiredScope: proposal.required_scope,
    expiresAt: proposal.expires_at,
    proposal,
  };
}

export function validateProposalDecisionBinding(
  binding: ProposalDecisionBinding,
  sessionInstanceId: string,
  liveGoal: BoardGoal | null,
  liveData: InteractionGetOut | null,
  nowMs = Date.now(),
): ProposalLiveValidation {
  const emptyGrant: GrantMatchResult = { matched: false, grant: null, reason: '' };

  if (!sessionInstanceId || binding.instanceId !== sessionInstanceId) {
    return {
      state: 'stale',
      reason: '后台服务实例已变化，旧审批视图已作废，禁止提交。',
      canApprove: false,
      canReject: false,
      grantCheck: emptyGrant,
      liveProposalStatus: binding.proposal.status,
    };
  }

  if (!liveGoal || liveGoal.id !== binding.goalId) {
    return {
      state: 'stale',
      reason: '已离开原目标上下文，该审批视图已自动作废。',
      canApprove: false,
      canReject: false,
      grantCheck: emptyGrant,
      liveProposalStatus: binding.proposal.status,
    };
  }

  if (liveGoal.revision !== binding.goalRevision) {
    return {
      state: 'stale',
      reason: `目标修订已由 r${binding.goalRevision} 变更为 r${liveGoal.revision}，原动作提案已失效，请重新发起提案。`,
      canApprove: false,
      canReject: false,
      grantCheck: emptyGrant,
      liveProposalStatus: binding.proposal.status,
    };
  }

  const liveProposals = liveData?.proposals ?? [];
  const liveProposal = liveProposals.find((p) => p.proposal_id === binding.proposalId) ?? null;

  if (liveData && liveData.goal_id === binding.goalId && !liveProposal) {
    return {
      state: 'handled',
      reason: '该提案已不在当前目标的提案列表中，可能已被处理或清理，禁止重复提交。',
      canApprove: false,
      canReject: false,
      grantCheck: emptyGrant,
      liveProposalStatus: 'unknown',
    };
  }

  const effectiveProposal = liveProposal ?? binding.proposal;

  if (effectiveProposal.goal_id !== binding.goalId) {
    return {
      state: 'stale',
      reason: '提案归属目标与当前目标不一致，已禁止提交。',
      canApprove: false,
      canReject: false,
      grantCheck: emptyGrant,
      liveProposalStatus: effectiveProposal.status,
    };
  }

  if (effectiveProposal.status !== 'pending') {
    return {
      state: 'handled',
      reason: `该提案当前状态已变更为「${proposalStatusLabel(effectiveProposal.status)}」（可能已在另一端处理），不能再次批准或拒绝。`,
      canApprove: false,
      canReject: false,
      grantCheck: emptyGrant,
      liveProposalStatus: effectiveProposal.status,
    };
  }

  if (effectiveProposal.presentation_digest !== binding.presentationDigest) {
    return {
      state: 'stale',
      reason: '提案展示摘要已变化，请关闭后重新核对最新预览。',
      canApprove: false,
      canReject: false,
      grantCheck: emptyGrant,
      liveProposalStatus: effectiveProposal.status,
    };
  }

  if (effectiveProposal.goal_revision !== binding.goalRevision) {
    return {
      state: 'stale',
      reason: `提案绑定的目标修订（r${effectiveProposal.goal_revision}）与审批视图（r${binding.goalRevision}）不一致，已失效。`,
      canApprove: false,
      canReject: false,
      grantCheck: emptyGrant,
      liveProposalStatus: effectiveProposal.status,
    };
  }

  const exp = Date.parse(effectiveProposal.expires_at);
  if (!Number.isNaN(exp) && nowMs >= exp) {
    return {
      state: 'handled',
      reason: '该提案已超过有效期，不能再批准或执行。',
      canApprove: false,
      canReject: false,
      grantCheck: emptyGrant,
      liveProposalStatus: 'expired',
    };
  }

  // 核对驱动登记状态、版本与实例绑定
  const liveDrivers = liveData?.drivers ?? [];
  if (liveData) {
    const matchedDriver = liveDrivers.find((d) => d.id === binding.driverId) ?? null;
    if (!matchedDriver) {
      return {
        state: 'stale',
        reason: `驱动「${binding.driverId}」已取消登记，原提案已失效。`,
        canApprove: false,
        canReject: true,
        grantCheck: emptyGrant,
        liveProposalStatus: effectiveProposal.status,
      };
    }
    if (!matchedDriver.enabled || !matchedDriver.available) {
      return {
        state: 'stale',
        reason: `驱动「${matchedDriver.title || matchedDriver.id}」已停用或不可用，无法批准执行（仍可拒绝该提案）。`,
        canApprove: false,
        canReject: true,
        grantCheck: emptyGrant,
        liveProposalStatus: effectiveProposal.status,
      };
    }
    if (matchedDriver.version !== binding.driverVersion) {
      return {
        state: 'stale',
        reason: `驱动版本已由 ${binding.driverVersion} 变更为 ${matchedDriver.version}，原提案已失效。`,
        canApprove: false,
        canReject: true,
        grantCheck: emptyGrant,
        liveProposalStatus: effectiveProposal.status,
      };
    }
    if (
      binding.driverInstanceId &&
      matchedDriver.instance_id &&
      matchedDriver.instance_id !== binding.driverInstanceId
    ) {
      return {
        state: 'stale',
        reason: `驱动运行实例已变化（期望 ${binding.driverInstanceId}，当前 ${matchedDriver.instance_id}），原提案已失效。`,
        canApprove: false,
        canReject: true,
        grantCheck: emptyGrant,
        liveProposalStatus: effectiveProposal.status,
      };
    }
  }

  // 若提案绑定了套件交付核验，实时核对原交付是否被撤回或已过时（旧版禁止继续批准）
  const boundDelivery = effectiveProposal.delivery;
  if (boundDelivery) {
    const matchedVer = (liveData?.delivery_verifications ?? []).find(
      (dv) =>
        dv.delivery_id === boundDelivery.delivery_id &&
        dv.delivery_version === boundDelivery.delivery_version,
    );
    const matchedBoardDelivery = (liveGoal.deliveries ?? []).find(
      (d) => d.id === boundDelivery.delivery_id && d.version === boundDelivery.delivery_version,
    );
    const liveDeliveryStatus = matchedVer?.delivery_status || matchedBoardDelivery?.status || '';
    const presalesWithdrawn =
      boundDelivery.mode === 'presales_practice' &&
      Boolean(
        liveGoal.presales_check?.withdrawn &&
          (!liveGoal.presales_check.delivery_id ||
            liveGoal.presales_check.delivery_id === boundDelivery.delivery_id),
      );
    if (liveDeliveryStatus === 'withdrawn' || presalesWithdrawn) {
      return {
        state: 'stale',
        reason: `关联交付 ${boundDelivery.delivery_id} v${boundDelivery.delivery_version} 已撤回，禁止批准执行（仍可拒绝该旧提案）。`,
        canApprove: false,
        canReject: true,
        grantCheck: emptyGrant,
        liveProposalStatus: effectiveProposal.status,
      };
    }
    if (
      (matchedVer && !matchedVer.is_latest) ||
      (liveDeliveryStatus && liveDeliveryStatus !== 'ready')
    ) {
      return {
        state: 'stale',
        reason: `关联交付 ${boundDelivery.delivery_id} v${boundDelivery.delivery_version} 已过时或非最新有效版本，禁止批准执行（仍可拒绝该旧提案）。`,
        canApprove: false,
        canReject: true,
        grantCheck: emptyGrant,
        liveProposalStatus: effectiveProposal.status,
      };
    }
  }

  // 核对授权范围：未授权不能误执行，但允许显式拒绝提案
  const grantCheck = evaluateGrantForProposal(effectiveProposal, liveData?.grants ?? [], nowMs);
  if (!grantCheck.matched) {
    return {
      state: 'unauthorized_for_approve',
      reason: grantCheck.reason,
      canApprove: false,
      canReject: true,
      grantCheck,
      liveProposalStatus: effectiveProposal.status,
    };
  }

  return {
    state: 'active',
    reason: '',
    canApprove: true,
    canReject: true,
    grantCheck,
    liveProposalStatus: effectiveProposal.status,
  };
}

// --- 错误分类（失联 / 换实例 / 拒绝原因） ---

export function isInteractionBackendChangedError(err: unknown): boolean {
  if (!(err instanceof WebAPIError)) return false;
  return normalizeProblemCode(err.code) === 'backendchanged';
}

export function isInteractionUncertainError(err: unknown): boolean {
  if (err instanceof DOMException && err.name === 'AbortError') return true;
  if (isAuthExpiredError(err)) return false;
  if (err instanceof WebAPIError) {
    if (err.retryable) return true;
    if (err.status >= 500 || err.status === 408 || err.status === 0) return true;
    const code = normalizeProblemCode(err.code);
    return (
      code === 'timeout' ||
      code === 'internal' ||
      code === 'invalidresponse' ||
      code === 'dependencyunavailable'
    );
  }
  return err instanceof TypeError;
}

export function formatInteractionError(err: unknown, fallback = '受控动作请求失败。'): string {
  if (err instanceof WebAPIError) {
    return err.code ? `${err.message}（${err.code}）` : err.message;
  }
  if (err instanceof Error && err.message) {
    return err.message;
  }
  return fallback;
}

export function receiptNeedsReconcile(receipt: InteractionReceipt): boolean {
  return (
    receipt.needs_reconcile ||
    receipt.effect_status === 'unknown' ||
    receipt.status === 'timed_out' ||
    receipt.status === 'disconnected' ||
    receipt.status === 'interrupted' ||
    receipt.status === 'unknown'
  );
}

// --- 已批准/已领取但首条匹配回执尚未抵达的中间状态跟进 ---

export interface DispatchedApprovalTracker {
  goalId: string;
  proposalId: string;
  approvalId?: string;
  dispatched: boolean;
  proposal: InteractionProposal;
}

export interface AwaitingReceiptProposal {
  proposal: InteractionProposal;
  /** 本网页当前会话已收到 approve 200 dispatched=true */
  locallyDispatched: boolean;
  /** 后台只读快照已确认该提案处于 approved / claimed */
  confirmedOnServer: boolean;
  stage: 'approved' | 'claimed';
}

/**
 * 严格按 proposal_id（与目标归属）匹配执行回执，禁止拿同动作/同目标的历史旧回执抵充。
 */
export function findReceiptForProposal(
  proposalId: string,
  goalId: string | null,
  receipts: InteractionReceipt[],
): InteractionReceipt | null {
  if (!proposalId) return null;
  return (
    receipts.find(
      (r) =>
        r.proposal_id === proposalId &&
        (!goalId || !r.goal_id || r.goal_id === goalId),
    ) ?? null
  );
}

function canApprovedProposalStillExecute(
  proposal: InteractionProposal,
  goalId: string,
  data: InteractionGetOut | null,
  liveGoal: BoardGoal | null,
  nowMs: number,
): boolean {
  const effectiveGoalStatus = data?.goal_status || liveGoal?.status || '';
  if (effectiveGoalStatus && effectiveGoalStatus !== 'active') {
    return false;
  }
  const effectiveGoalRevision =
    (data && data.goal_id === goalId && data.goal_revision) ||
    (liveGoal && liveGoal.id === goalId ? liveGoal.revision : 0);
  if (effectiveGoalRevision > 0 && proposal.goal_revision !== effectiveGoalRevision) {
    return false;
  }
  const exp = Date.parse(proposal.expires_at);
  if (!Number.isNaN(exp) && nowMs >= exp) {
    return false;
  }
  if (data && data.goal_id === goalId && Array.isArray(data.grants) && data.grants.length > 0) {
    if (!evaluateGrantForProposal(proposal, data.grants, nowMs).matched) {
      return false;
    }
  }
  return true;
}

export function isProposalAwaitingReceipt(
  proposal: InteractionProposal,
  goalId: string | null,
  data: InteractionGetOut | null,
  liveGoal: BoardGoal | null,
  nowMs = Date.now(),
): boolean {
  if (!goalId || proposal.goal_id !== goalId) {
    return false;
  }
  if (proposal.status !== 'approved' && proposal.status !== 'claimed') {
    return false;
  }
  const receipts = data?.receipts ?? [];
  if (findReceiptForProposal(proposal.proposal_id, goalId, receipts)) {
    return false;
  }
  if (proposal.status === 'claimed') {
    return true;
  }
  return canApprovedProposalStillExecute(proposal, goalId, data, liveGoal, nowMs);
}

export function deriveAwaitingReceiptProposals(params: {
  goalId: string | null;
  liveGoal: BoardGoal | null;
  data: InteractionGetOut | null;
  dispatchedById: Record<string, DispatchedApprovalTracker>;
  nowMs?: number;
}): AwaitingReceiptProposal[] {
  const { goalId, liveGoal, data, dispatchedById, nowMs = Date.now() } = params;
  if (!goalId) {
    return [];
  }

  const proposals = data && (!data.goal_id || data.goal_id === goalId) ? (data.proposals ?? []) : [];
  const receipts = data && (!data.goal_id || data.goal_id === goalId) ? (data.receipts ?? []) : [];
  const serverProposalIds = new Set(proposals.map((p) => p.proposal_id));

  const out: AwaitingReceiptProposal[] = [];
  const seenIds = new Set<string>();

  for (const prop of proposals) {
    if (!isProposalAwaitingReceipt(prop, goalId, data, liveGoal, nowMs)) {
      continue;
    }
    const tracker = dispatchedById[prop.proposal_id];
    seenIds.add(prop.proposal_id);
    out.push({
      proposal: prop,
      locallyDispatched: Boolean(tracker?.dispatched),
      confirmedOnServer: true,
      stage: prop.status === 'claimed' ? 'claimed' : 'approved',
    });
  }

  for (const tracker of Object.values(dispatchedById)) {
    if (
      tracker.goalId !== goalId ||
      !tracker.dispatched ||
      seenIds.has(tracker.proposalId) ||
      serverProposalIds.has(tracker.proposalId)
    ) {
      continue;
    }
    if (findReceiptForProposal(tracker.proposalId, goalId, receipts)) {
      continue;
    }
    if (!canApprovedProposalStillExecute(tracker.proposal, goalId, data, liveGoal, nowMs)) {
      continue;
    }
    seenIds.add(tracker.proposalId);
    out.push({
      proposal: tracker.proposal,
      locallyDispatched: true,
      confirmedOnServer: false,
      stage: 'approved',
    });
  }

  return out;
}

export function pruneDispatchedTrackers(
  current: Record<string, DispatchedApprovalTracker>,
  goalId: string,
  snapshot: InteractionGetOut,
  liveGoal: BoardGoal | null,
  nowMs = Date.now(),
): Record<string, DispatchedApprovalTracker> {
  const entries = Object.values(current);
  if (entries.length === 0) {
    return current;
  }

  const proposalsById = new Map(
    (snapshot.proposals ?? []).map((p) => [p.proposal_id, p]),
  );
  const receipts = snapshot.receipts ?? [];

  let changed = false;
  const next: Record<string, DispatchedApprovalTracker> = {};

  for (const tracker of entries) {
    if (tracker.goalId !== goalId || !tracker.dispatched) {
      changed = true;
      continue;
    }
    if (findReceiptForProposal(tracker.proposalId, goalId, receipts)) {
      changed = true;
      continue;
    }
    const liveProp = proposalsById.get(tracker.proposalId);
    if (liveProp) {
      if (!isProposalAwaitingReceipt(liveProp, goalId, snapshot, liveGoal, nowMs)) {
        changed = true;
        continue;
      }
      if (liveProp !== tracker.proposal) {
        changed = true;
        next[tracker.proposalId] = { ...tracker, proposal: liveProp };
      } else {
        next[tracker.proposalId] = tracker;
      }
      continue;
    }
    if (!canApprovedProposalStillExecute(tracker.proposal, goalId, snapshot, liveGoal, nowMs)) {
      changed = true;
      continue;
    }
    next[tracker.proposalId] = tracker;
  }

  return changed ? next : current;
}

export function awaitingReceiptStageLabel(item: AwaitingReceiptProposal): string {
  if (item.stage === 'claimed') {
    return '已领取执行中 · 待回执';
  }
  return item.locallyDispatched ? '已批准已派发 · 待回执' : '已批准 · 待回执';
}

export function buildInteractionSnapshotFingerprint(out: InteractionGetOut): string {
  const { request_id: _ignored, ...rest } = out;
  return JSON.stringify(rest);
}

export interface InteractionSyncDiffResult {
  notice: string | null;
  shouldClearEvidenceCache: boolean;
}

export function detectInteractionSyncNotice(params: {
  expectedGoalId: string;
  prev: InteractionGetOut | null;
  next: InteractionGetOut;
  prevAwaitingIds: Set<string>;
  prevTrackers: Record<string, DispatchedApprovalTracker>;
  prevGrantEvaluations: Record<string, GrantEffectiveEvaluation>;
  nextGrantEvaluations: Record<string, GrantEffectiveEvaluation>;
  nextActiveGrantCount: number;
}): InteractionSyncDiffResult {
  const {
    expectedGoalId,
    prev,
    next,
    prevAwaitingIds,
    prevTrackers,
    prevGrantEvaluations,
    nextGrantEvaluations,
    nextActiveGrantCount,
  } = params;

  const prevReceipts = prev?.receipts ?? [];
  const nextReceipts = next.receipts ?? [];
  const prevReceiptById = new Map(prevReceipts.map((r) => [r.receipt_id, r]));

  let notice: string | null = null;
  let arrivedReceiptId: string | null = null;
  let arrivedReceiptProposalId: string | null = null;

  // 1. 优先检测先前已派发/待回执的提案是否迎来了首条按 proposal_id 匹配的真实回执
  for (const propId of prevAwaitingIds) {
    const matchedRec = findReceiptForProposal(propId, expectedGoalId, nextReceipts);
    if (matchedRec && !prevReceiptById.has(matchedRec.receipt_id)) {
      arrivedReceiptId = matchedRec.receipt_id;
      arrivedReceiptProposalId = propId;
      notice = `同步提示：动作回执 ${matchedRec.receipt_id} 已抵达（${actionLabel(matchedRec.action)} · ${receiptStatusLabel(matchedRec.status)} / ${effectStatusLabel(matchedRec.effect_status)}）。`;
      break;
    }
  }

  if (!prev || prev.goal_id !== expectedGoalId) {
    return { notice, shouldClearEvidenceCache: false };
  }

  // 2. 检测另一端（如终端 TUI）导致的授权撤权，无条件标记清除本地受保护证据缓存
  const prevActiveGrantIds = new Set(
    (prev.grants ?? [])
      .filter((g) => prevGrantEvaluations[g.grant_id]?.effective || g.status === 'active')
      .map((g) => g.grant_id),
  );
  const newlyRevoked = (next.grants ?? []).filter(
    (g) =>
      (g.status === 'revoked' || Boolean(g.revoked_at?.trim())) &&
      prevActiveGrantIds.has(g.grant_id),
  );
  const shouldClearEvidenceCache = newlyRevoked.length > 0;
  if (!notice && newlyRevoked.length > 0) {
    notice = `同步提示：授权 ${newlyRevoked[0].grant_id} 已撤销，已清除受保护证据缓存。`;
  }

  // 3. 检测另一端产生的新执行回执或既有回执状态/核对变更
  if (!notice) {
    for (const r of nextReceipts) {
      if (r.receipt_id === arrivedReceiptId) continue;
      const prevR = prevReceiptById.get(r.receipt_id);
      if (!prevR) {
        notice = receiptNeedsReconcile(r)
          ? `跨端同步：收到待核对回执 ${r.receipt_id}（${actionLabel(r.action)} · ${receiptStatusLabel(r.status)} / ${effectStatusLabel(r.effect_status)}）。`
          : `跨端同步：收到执行回执 ${r.receipt_id}（${actionLabel(r.action)} · ${receiptStatusLabel(r.status)} / ${effectStatusLabel(r.effect_status)}）。`;
        break;
      }
      if (
        prevR.status !== r.status ||
        prevR.effect_status !== r.effect_status ||
        prevR.needs_reconcile !== r.needs_reconcile ||
        prevR.stop_state !== r.stop_state
      ) {
        notice = `跨端同步：回执 ${r.receipt_id} 状态已更新为「${receiptStatusLabel(r.status)} / ${effectStatusLabel(r.effect_status)}」。`;
        break;
      }
    }
  }

  // 4. 检测另一端新增待审批/待回执提案，或既有待决提案状态变化
  if (!notice) {
    const prevPropById = new Map((prev.proposals ?? []).map((p) => [p.proposal_id, p]));
    for (const p of next.proposals ?? []) {
      const prevP = prevPropById.get(p.proposal_id);
      if (!prevP) {
        if (p.status === 'pending') {
          notice = `跨端同步：收到新待审批动作提案 ${p.proposal_id}（${actionLabel(p.action)}）。`;
          break;
        }
        if (
          (p.status === 'approved' || p.status === 'claimed') &&
          !findReceiptForProposal(p.proposal_id, expectedGoalId, nextReceipts)
        ) {
          notice = `跨端同步：动作提案 ${p.proposal_id} 已由其他客户端批准（${proposalStatusLabel(p.status)}），正在自动只读跟进执行回执。`;
          break;
        }
        continue;
      }
      if (
        prevP.status === 'pending' &&
        p.status !== 'pending' &&
        p.proposal_id !== arrivedReceiptProposalId &&
        !(p.proposal_id in prevTrackers)
      ) {
        const awaitingReceipt =
          (p.status === 'approved' || p.status === 'claimed') &&
          !findReceiptForProposal(p.proposal_id, expectedGoalId, nextReceipts);
        notice = awaitingReceipt
          ? `同步提示：动作提案 ${p.proposal_id} 状态已更新为「${proposalStatusLabel(p.status)}」，正在只读跟进执行回执。`
          : `同步提示：动作提案 ${p.proposal_id} 状态已更新为「${proposalStatusLabel(p.status)}」。`;
        break;
      }
    }
  }

  // 5. 检测另一端新增授权或有效授权状态变化（过期、停用、修订漂移等）
  if (!notice) {
    const prevGrantById = new Map((prev.grants ?? []).map((g) => [g.grant_id, g]));
    for (const g of next.grants ?? []) {
      const prevG = prevGrantById.get(g.grant_id);
      const nextEval = nextGrantEvaluations[g.grant_id];
      if (!prevG) {
        notice = `跨端同步：检测到新授权 ${g.grant_id}（${nextEval?.label ?? grantStatusLabel(g.status)}），当前有效授权 ${nextActiveGrantCount} 项。`;
        break;
      }
      const prevEval = prevGrantEvaluations[g.grant_id];
      if (
        prevG.status !== g.status ||
        (prevEval && nextEval && (prevEval.effective !== nextEval.effective || prevEval.bucket !== nextEval.bucket))
      ) {
        notice = `跨端同步：授权 ${g.grant_id} 已变更为「${nextEval?.label ?? grantStatusLabel(g.status)}」，当前有效授权 ${nextActiveGrantCount} 项。`;
        break;
      }
    }
  }

  // 6. 检测跨端交付核验新增或状态/证据变更
  if (!notice) {
    const prevDVByKey = new Map(
      (prev.delivery_verifications ?? []).map((v) => [`${v.delivery_id}@${v.delivery_version}`, v]),
    );
    for (const v of next.delivery_verifications ?? []) {
      const key = `${v.delivery_id}@${v.delivery_version}`;
      const pv = prevDVByKey.get(key);
      if (!pv) {
        notice = `跨端同步：发现交付 ${v.delivery_id} v${v.delivery_version}（原交付：${deliveryStatusLabel(v.delivery_status)}）。`;
        break;
      }
      if (v.mismatch && !pv.mismatch) {
        notice = `跨端同步：交付 ${v.delivery_id} v${v.delivery_version} 外部核验不一致，已阻断同授权后续动作。`;
        break;
      }
      if (
        pv.delivery_status !== v.delivery_status ||
        pv.verification_status !== v.verification_status ||
        pv.is_latest !== v.is_latest ||
        pv.latest_receipt_id !== v.latest_receipt_id ||
        (pv.evidence_ids?.length ?? 0) !== (v.evidence_ids?.length ?? 0)
      ) {
        notice = `跨端同步：交付 ${v.delivery_id} v${v.delivery_version} 核验状态已更新（证据 ${v.evidence_ids?.length ?? 0} 条）。`;
        break;
      }
    }
  }

  return { notice, shouldClearEvidenceCache };
}
