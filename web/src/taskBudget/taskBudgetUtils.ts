import { normalizeProblemCode, WebAPIError } from '../api/client';
import type { CapabilitiesOut, TaskActivityOut, TaskDetailOut, TaskRunOut } from '../api/types';
import {
  FUNC_TASK_BUDGET_CHECK,
  FUNC_TASK_BUDGET_GET,
  FUNC_TASK_BUDGET_POLICY,
  FUNC_TASK_BUDGET_PREFS_GET,
  FUNC_TASK_BUDGET_PREFS_SET,
  FUNC_TASK_BUDGET_RESOLVE,
  FUNC_TASKS_RECONCILE,
  type TaskActivityContext,
  type TaskBudgetAction,
  type TaskBudgetAlertBinding,
  type TaskBudgetAlertOut,
  type TaskBudgetFuncAvailability,
  type TaskBudgetGetOut,
  type TaskBudgetOut,
  type TaskBudgetPolicy,
  type TaskBudgetPrefs,
  type TaskBudgetPriorityAction,
  type TaskBudgetScope,
  type TaskDetailWithBudgetOut,
  type TaskUsageAmountOut,
  type TaskUsageCurrencyOut,
  type TaskUsageTokensOut,
} from './types';

const VALID_ACTIONS = new Set<TaskBudgetAction>(['continue', 'extend', 'pause', 'stop']);
const VALID_SCOPES = new Set<TaskBudgetScope>(['task', 'run', 'next_step']);

/** 解析当前网页会话对受管任务预算与宿主的真实能力，绝不伪造未开放的功能。 */
export function resolveTaskBudgetAvailability(
  capabilities: CapabilitiesOut | null,
): TaskBudgetFuncAvailability {
  const unavailableReasons: Record<string, string> = {};
  for (const item of capabilities?.unavailable ?? []) {
    if (item.func_name) {
      unavailableReasons[item.func_name] = item.reason || '当前后台暂不可用。';
    }
  }
  const hasFunc = (fn: string): boolean => {
    if (!capabilities) return false;
    return capabilities.functions.includes(fn) && !(fn in unavailableReasons);
  };

  return {
    prefsGet: hasFunc(FUNC_TASK_BUDGET_PREFS_GET),
    prefsSet: hasFunc(FUNC_TASK_BUDGET_PREFS_SET),
    get: hasFunc(FUNC_TASK_BUDGET_GET),
    check: hasFunc(FUNC_TASK_BUDGET_CHECK),
    policy: hasFunc(FUNC_TASK_BUDGET_POLICY),
    resolve: hasFunc(FUNC_TASK_BUDGET_RESOLVE),
    reconcile: hasFunc(FUNC_TASKS_RECONCILE),
    singleTurnBudgetSet: hasFunc('ui.budget.set'),
    checkpointPause: Boolean(capabilities?.tasks?.checkpoint_pause),
    executionAvailable: Boolean(capabilities?.tasks?.execution_available),
    unavailableReasons,
  };
}

export function isAccessDeniedError(err: unknown): boolean {
  if (!(err instanceof WebAPIError)) return false;
  const code = normalizeProblemCode(err.code);
  return err.status === 403 || code === 'accessdenied' || code === 'forbidden';
}

export function isRevisionOrStateConflictError(err: unknown): boolean {
  if (!(err instanceof WebAPIError)) return false;
  const code = normalizeProblemCode(err.code);
  return (
    err.status === 409 ||
    code === 'revisionmismatch' ||
    code === 'conflict' ||
    code === 'invalidargument' ||
    code === 'notfound'
  );
}

/** 精确将百万分之一货币单位（micros）格式化为人类可读金额字符串（不引入浮点舍入误差）。 */
export function formatMicros(micros: number, currency?: string): string {
  const safe = Math.trunc(micros);
  const sign = safe < 0 ? '-' : '';
  const abs = Math.abs(safe);
  const whole = Math.floor(abs / 1_000_000);
  const frac = String(abs % 1_000_000).padStart(6, '0');
  const trimmedFrac = frac.replace(/0+$/, '');
  const displayFrac = trimmedFrac.length >= 2 ? trimmedFrac : frac.slice(0, 2);
  const amountText = `${sign}${whole}.${displayFrac}`;
  return currency ? `${amountText} ${currency}` : amountText;
}

/** 将输入框中的标准金额文本（最多 6 位小数）精确转为非负 micros 整数；空串返回 0，非法返回 null。 */
export function parseAmountToMicros(raw: string): number | null {
  const trimmed = raw.trim();
  if (!trimmed) return 0;
  const match = /^(\d+)(?:\.(\d{1,6}))?$/.exec(trimmed);
  if (!match) return null;
  const whole = Number(match[1]);
  const fracPadded = (match[2] ?? '').padEnd(6, '0');
  const frac = Number(fracPadded);
  const result = whole * 1_000_000 + frac;
  if (!Number.isSafeInteger(result) || result < 0) return null;
  return result;
}

/** 将 micros 转为表单输入框文本（0 时返回空串便于用户留空表示不限）。 */
export function microsToInputString(micros?: number): string {
  if (!micros || micros <= 0) return '';
  const abs = Math.trunc(Math.abs(micros));
  const whole = Math.floor(abs / 1_000_000);
  const frac = String(abs % 1_000_000).padStart(6, '0').replace(/0+$/, '');
  return frac ? `${whole}.${frac}` : String(whole);
}

/** 将毫秒转为可读时长，严格区分 0 与未知（undefined），保留不足整秒的毫秒小数部分避免无声抹除。 */
export function formatDurationMs(ms?: number | null): string {
  if (ms === undefined || ms === null || Number.isNaN(ms) || ms < 0) {
    return '未知';
  }
  const roundedMs = Math.round(ms);
  if (roundedMs === 0) return '0 秒';
  if (roundedMs < 1000) return `${roundedMs} 毫秒`;
  const totalSec = Math.floor(roundedMs / 1000);
  const remMs = roundedMs % 1000;
  const hours = Math.floor(totalSec / 3600);
  const mins = Math.floor((totalSec % 3600) / 60);
  const secs = totalSec % 60;
  const parts: string[] = [];
  if (hours > 0) parts.push(`${hours} 小时`);
  if (mins > 0) parts.push(`${mins} 分`);
  if (secs > 0 || remMs > 0 || parts.length === 0) {
    if (remMs > 0) {
      const frac = String(remMs).padStart(3, '0').replace(/0+$/, '');
      parts.push(`${secs}.${frac} 秒`);
    } else {
      parts.push(`${secs} 秒`);
    }
  }
  return parts.join(' ');
}

/** 将秒数输入框解析为毫秒（留空返回 0 表示不限制，不设人为上限）。 */
export function parseSecondsToMs(raw: string): number | null {
  const trimmed = raw.trim();
  if (!trimmed) return 0;
  if (!/^\d+(?:\.\d{1,3})?$/.test(trimmed)) return null;
  const sec = Number(trimmed);
  if (!Number.isFinite(sec) || sec < 0) return null;
  const ms = Math.round(sec * 1000);
  if (!Number.isSafeInteger(ms)) return null;
  return ms;
}

export function msToSecondsInput(ms?: number): string {
  if (!ms || ms <= 0) return '';
  const sec = ms / 1000;
  return Number.isInteger(sec) ? String(sec) : String(Number(sec.toFixed(3)));
}

/** 格式化单币种参考费用：未知绝不显示为 0，明确标注缺口与部分合计语义。 */
export function formatCurrencySummary(row: TaskUsageCurrencyOut): {
  headline: string;
  completeness: string;
  isUnknown: boolean;
  isPartial: boolean;
} {
  const cur = row.currency || '未知币种';
  if (row.known_attempts === 0 || row.known_micros === undefined) {
    return {
      headline: `未知（${cur}，不按 0 计）`,
      completeness: `共 ${row.attempts} 项均缺少可信计价依据`,
      isUnknown: true,
      isPartial: false,
    };
  }
  const amount = formatMicros(row.known_micros, row.currency);
  if (!row.complete || row.unknown_attempts > 0) {
    return {
      headline: `已知部分 ${amount}（含 ${row.unknown_attempts} 项未知未计入）`,
      completeness: `已计 ${row.known_attempts}/${row.attempts} 项，未知项不按零补齐`,
      isUnknown: false,
      isPartial: true,
    };
  }
  return {
    headline: amount,
    completeness: `已计 ${row.known_attempts}/${row.attempts} 项`,
    isUnknown: false,
    isPartial: false,
  };
}

/** 格式化单次阶段参考金额：未知绝不输出零。 */
export function formatAttemptAmount(amount: TaskUsageAmountOut): string {
  if (!amount.known || amount.micros === undefined) {
    return amount.reason ? `未知（${amount.reason}）` : '未知（不按 0 计）';
  }
  return formatMicros(amount.micros, amount.currency);
}

/** 格式化单侧输入/输出 Token：非已知回执绝不输出 0。 */
export function formatTokenUsage(tokens: TaskUsageTokensOut): string {
  if (!tokens.known || tokens.count === undefined) {
    return tokens.reason ? `未知（${tokens.reason}）` : '未知';
  }
  const suffix = tokens.source ? ` · ${tokens.source}` : '';
  return `${tokens.count.toLocaleString('en-US')} Token${suffix}`;
}

export function formatOptionalTokens(count?: number): string {
  if (count === undefined || count === null) return '未知';
  return `${count.toLocaleString('en-US')} Token`;
}

export function policySourceLabel(source?: string): string {
  switch (source) {
    case 'none':
      return '未启用限制（默认无预算提醒）';
    case 'inherited_prefs':
      return '继承全局默认偏好';
    case 'task':
      return '任务级覆盖策略';
    case 'run':
      return '当前运行级覆盖策略';
    case 'override':
      return '发起前临时覆盖预览';
    default:
      return source || '未知来源';
  }
}

export function scopeLabel(scope?: string): string {
  switch (scope) {
    case 'task':
      return '整个任务（后续运行持续生效）';
    case 'run':
      return '仅当前运行（结束后不继承）';
    case 'next_step':
      return '仅下一步（下次派发/检查生效）';
    default:
      return scope || '未指定';
  }
}

export function scopeShortLabel(scope?: string): string {
  switch (scope) {
    case 'task':
      return '整个任务';
    case 'run':
      return '仅当前运行';
    case 'next_step':
      return '仅下一步';
    default:
      return scope || '未指定';
  }
}

export function actionLabel(action: TaskBudgetAction | string): string {
  switch (action) {
    case 'continue':
      return '继续本次';
    case 'extend':
      return '调整额度/时限并继续';
    case 'pause':
      return '在检查点暂停';
    case 'stop':
      return '停止任务';
    default:
      return action;
  }
}

export function alertStatusLabel(status?: string): string {
  switch (status) {
    case 'pending':
      return '待处理';
    case 'continued':
      return '已选择继续';
    case 'extended':
      return '已调整预算并继续';
    case 'paused':
      return '已请求检查点暂停';
    case 'stopped':
      return '已请求停止';
    case 'interrupted':
      return '已中断/过期';
    default:
      return status || '未知状态';
  }
}

export function priorityActionLabel(priority?: string): string {
  switch (priority) {
    case 'reconcile':
      return '停止/恢复待核对（对账优先）';
    case 'stop_pending':
      return '已请求停止，等待执行器确认';
    case 'pause_pending':
      return '已请求暂停，等待检查点确认';
    default:
      return '';
  }
}

export function normalizePriorityAction(raw?: string): TaskBudgetPriorityAction {
  if (raw === 'reconcile' || raw === 'stop_pending' || raw === 'pause_pending') {
    return raw;
  }
  return '';
}

export function normalizeAllowedActions(raw?: string[]): TaskBudgetAction[] {
  if (!raw?.length) return [];
  const seen = new Set<TaskBudgetAction>();
  const out: TaskBudgetAction[] = [];
  for (const item of raw) {
    if (VALID_ACTIONS.has(item as TaskBudgetAction) && !seen.has(item as TaskBudgetAction)) {
      seen.add(item as TaskBudgetAction);
      out.push(item as TaskBudgetAction);
    }
  }
  return out;
}

export function normalizeAllowedScopes(raw?: string[]): TaskBudgetScope[] {
  if (!raw?.length) return [];
  const seen = new Set<TaskBudgetScope>();
  const out: TaskBudgetScope[] = [];
  for (const item of raw) {
    if (VALID_SCOPES.has(item as TaskBudgetScope) && !seen.has(item as TaskBudgetScope)) {
      seen.add(item as TaskBudgetScope);
      out.push(item as TaskBudgetScope);
    }
  }
  return out;
}

/** 告警唯一五元组键（绑定实例 + 任务 + 告警编号 + 运行 + 授权代次 + 策略修订）。 */
export function buildAlertKey(
  instanceId: string,
  taskId: string,
  alert: Pick<TaskBudgetAlertOut, 'id' | 'run' | 'grant_epoch' | 'policy_revision'>,
): string {
  return `${instanceId}\u0000${taskId}\u0000${alert.id}\u0000${alert.run ?? ''}\u0000${alert.grant_epoch}\u0000${alert.policy_revision}`;
}

/** 从快照与任务详情提炼当前最新的待处理告警绑定，严格仅采信后端 AllowedActions 与 PriorityAction。 */
export function extractAlertBinding(params: {
  instanceId: string;
  workspaceId: string;
  workspaceRef: string;
  goalId: string;
  taskId: string;
  snapshot: TaskBudgetGetOut | null;
  taskDetail: TaskDetailWithBudgetOut | null;
}): TaskBudgetAlertBinding | null {
  const { instanceId, workspaceId, workspaceRef, goalId, taskId, snapshot, taskDetail } = params;
  if (!taskId) return null;

  const snapMatches = snapshot && snapshot.task_id === taskId ? snapshot : null;
  const detailMatches = taskDetail && taskDetail.task_id === taskId ? taskDetail : null;

  // 选择修订更高的一侧作为最新 budget 源，避免滞后数据覆盖
  let budget: TaskBudgetOut | null = null;
  let taskRevision = 0;
  let effectivePolicy: TaskBudgetPolicy | undefined;

  const snapRev = snapMatches?.revision ?? 0;
  const detailRev = detailMatches?.revision ?? 0;

  if (detailMatches?.budget && (!snapMatches?.budget || detailRev > snapRev)) {
    budget = detailMatches.budget;
    taskRevision = detailRev;
    effectivePolicy = detailMatches.budget.policy ?? snapMatches?.effective_policy;
  } else if (snapMatches?.budget) {
    budget = snapMatches.budget;
    taskRevision = Math.max(snapRev, detailRev);
    effectivePolicy = snapMatches.effective_policy ?? snapMatches.budget.policy;
  }

  const alert = budget?.pending_alert ?? null;
  if (!alert || !alert.id || alert.status !== 'pending') {
    return null;
  }

  const priorityAction = normalizePriorityAction(
    budget?.priority_action || snapMatches?.priority_action,
  );
  const rawActions =
    priorityAction !== ''
      ? []
      : alert.allowed_actions?.length
        ? alert.allowed_actions
        : budget?.allowed_actions?.length
          ? budget.allowed_actions
          : snapMatches?.allowed_actions ?? [];

  const resolvedRun = alert.run || budget?.bound_run || snapMatches?.refs?.active_run || '';
  const resolvedTaskRev = alert.task_revision && alert.task_revision > 0 ? alert.task_revision : taskRevision;

  return {
    instanceId,
    workspaceId: snapMatches?.refs?.workspace_id || workspaceId,
    workspaceRef: snapMatches?.refs?.workspace_ref || detailMatches?.workspace_ref || workspaceRef,
    goalId: snapMatches?.refs?.goal_id || goalId,
    taskId,
    taskRevision: resolvedTaskRev,
    alertId: alert.id,
    run: resolvedRun,
    grantEpoch: alert.grant_epoch,
    policyRevision: alert.policy_revision,
    alert,
    allowedActions: normalizeAllowedActions(rawActions),
    priorityAction,
    effectivePolicy,
  };
}

/** 检查用户当前是否正在文本输入控件中编辑，避免弹窗抢走输入按键或破坏草稿焦点。 */
export function isUserTypingInInput(): boolean {
  if (typeof document === 'undefined') return false;
  const active = document.activeElement as HTMLElement | null;
  if (!active || active === document.body || active === document.documentElement) {
    return false;
  }
  const tag = active.tagName.toUpperCase();
  if (tag === 'TEXTAREA') return true;
  if (tag === 'INPUT') {
    const type = ((active as HTMLInputElement).type || 'text').toLowerCase();
    return !['button', 'submit', 'reset', 'checkbox', 'radio'].includes(type);
  }
  if (active.isContentEditable) return true;
  return false;
}

export function formatTimeShort(iso?: string): string {
  if (!iso) return '-';
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return iso;
  return d.toLocaleTimeString('zh-CN', {
    hour12: false,
    hour: '2-digit',
    minute: '2-digit',
    second: '2-digit',
  });
}

export function toDatetimeLocalValue(iso?: string): string {
  if (!iso) return '';
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return '';
  const pad = (n: number) => String(n).padStart(2, '0');
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}T${pad(d.getHours())}:${pad(d.getMinutes())}`;
}

export function datetimeLocalToRFC3339(localVal: string): string | null {
  const trimmed = localVal.trim();
  if (!trimmed) return '';
  const d = new Date(trimmed);
  if (Number.isNaN(d.getTime())) return null;
  return d.toISOString();
}

const ACTIVITY_ELIGIBLE_STAGES = new Set([
  'starting',
  'running',
  'executing',
  'freezing',
  'verifying',
]);

/** 仅按活动类型白名单映射受控中文标签，绝不渲染原始命令、参数或 label/phase 原文。 */
export function safeActivityLabel(kind: string): string {
  switch (kind.trim()) {
    case 'command_started':
      return '正在执行命令/工具';
    case 'command_finished':
      return '刚完成命令/工具执行';
    case 'assistant_text':
      return '正在生成输出';
    case 'native_subagent':
      return '子代理活动更新';
    default:
      return '收到执行活动';
  }
}

function isBlockingPendingAlert(alert?: TaskBudgetAlertOut | null): boolean {
  return Boolean(alert && alert.status === 'pending' && alert.blocking);
}

function pickActiveRunFromDetail(detail: TaskDetailOut, expectedEpoch: number): TaskRunOut | null {
  const runs = detail.runs ?? [];
  if (runs.length === 0 || expectedEpoch <= 0) return null;
  const sameEpoch = runs.filter(
    (r) => Boolean(r.run?.trim()) && r.grant_epoch === expectedEpoch,
  );
  if (sameEpoch.length === 0) return null;
  const candidates =
    detail.attempts > 0
      ? sameEpoch.filter((r) => r.attempt === detail.attempts)
      : sameEpoch;
  if (candidates.length === 0) return null;
  if (candidates.length === 1) return candidates[0];
  let best: TaskRunOut | null = null;
  let bestTime = -Infinity;
  let tied = false;
  for (const r of candidates) {
    const ts = Date.parse(r.started_at);
    if (Number.isNaN(ts)) continue;
    if (ts > bestTime) {
      bestTime = ts;
      best = r;
      tied = false;
    } else if (ts === bestTime) {
      tied = true;
    }
  }
  return tied ? null : best;
}

/** 校验最近可见活动是否严格绑定当前活跃运行与授权代次，且任务不处于等待用户/非活跃状态。 */
export function resolveTrustedActivity(params: {
  latestActivity?: TaskActivityOut | null;
  currentRun?: string;
  currentEpoch?: number;
  runStartedAt?: string;
  activityAllowed?: boolean;
  budget?: TaskBudgetOut | null;
  alert?: TaskBudgetAlertOut | null;
}): TaskActivityOut | null {
  const {
    latestActivity,
    currentRun,
    currentEpoch,
    runStartedAt,
    activityAllowed = true,
    budget,
    alert,
  } = params;
  if (!activityAllowed) return null;
  if (budget?.waiting_user) return null;
  if (normalizePriorityAction(budget?.priority_action)) return null;
  if (isBlockingPendingAlert(alert) || isBlockingPendingAlert(budget?.pending_alert)) return null;
  if (!latestActivity) return null;

  const kind = latestActivity.kind?.trim();
  const at = latestActivity.at?.trim();
  const actRun = latestActivity.run?.trim();
  const expectedRun = currentRun?.trim();
  if (!kind || !at || !actRun || !expectedRun) return null;
  if (actRun !== expectedRun) return null;
  if (
    currentEpoch === undefined ||
    currentEpoch <= 0 ||
    latestActivity.grant_epoch === undefined ||
    latestActivity.grant_epoch <= 0 ||
    latestActivity.grant_epoch !== currentEpoch
  ) {
    return null;
  }

  const actTs = Date.parse(at);
  if (Number.isNaN(actTs)) return null;
  if (runStartedAt) {
    const startTs = Date.parse(runStartedAt);
    if (!Number.isNaN(startTs) && actTs < startTs) {
      return null;
    }
  }
  return latestActivity;
}

/**
 * 解析当前任务进度弹窗的活动绑定上下文：
 * - 按真实 task_id 过滤，防止跨任务串味；
 * - 优先采信后端 refs.active_run，绝不盲取 runs[0] 或回退 last_run；
 * - 旧运行、旧代次、等待用户、待核对或已结束任务一律不提示正在活动。
 */
export function resolveTaskActivityContext(params: {
  snapshot?: TaskBudgetGetOut | null;
  binding?: TaskBudgetAlertBinding | null;
  taskDetail?: TaskDetailOut | null;
}): TaskActivityContext {
  const { snapshot, binding, taskDetail } = params;
  const targetTaskId =
    binding?.taskId?.trim() ||
    snapshot?.task_id?.trim() ||
    taskDetail?.task_id?.trim() ||
    '';
  if (!targetTaskId) {
    return { latestActivity: null, canShowActivity: false };
  }

  const matchedSnapshot =
    snapshot && snapshot.task_id === targetTaskId ? snapshot : null;
  const matchedDetail =
    taskDetail && taskDetail.task_id === targetTaskId ? taskDetail : null;
  const matchedBinding =
    binding && binding.taskId === targetTaskId ? binding : null;

  if (!matchedDetail || !matchedDetail.latest_activity) {
    return { latestActivity: null, canShowActivity: false };
  }

  const snapRev = matchedSnapshot?.revision ?? 0;
  const detailRev = matchedDetail.revision ?? 0;
  const detailNewer = Boolean(matchedSnapshot && detailRev > snapRev);
  const snapNewer = Boolean(matchedSnapshot && snapRev > detailRev);

  const detailStage = (matchedDetail.stage ?? '').trim().toLowerCase();
  const snapStage = (matchedSnapshot?.stage ?? '').trim().toLowerCase();
  const effectiveStages = detailNewer
    ? [detailStage || snapStage].filter(Boolean)
    : snapNewer
      ? [snapStage || detailStage].filter(Boolean)
      : [detailStage, snapStage].filter(Boolean);
  if (
    effectiveStages.length === 0 ||
    effectiveStages.some((st) => !ACTIVITY_ELIGIBLE_STAGES.has(st))
  ) {
    return { latestActivity: null, canShowActivity: false };
  }

  const detailBudget = (matchedDetail as TaskDetailWithBudgetOut).budget;
  const snapBudget = matchedSnapshot?.budget;

  if (matchedBinding?.priorityAction) {
    return { latestActivity: null, canShowActivity: false };
  }
  if (!snapNewer && normalizePriorityAction(detailBudget?.priority_action)) {
    return { latestActivity: null, canShowActivity: false };
  }
  if (
    !detailNewer &&
    (normalizePriorityAction(snapBudget?.priority_action) ||
      normalizePriorityAction(matchedSnapshot?.priority_action))
  ) {
    return { latestActivity: null, canShowActivity: false };
  }

  const waitingFlag = detailNewer
    ? Boolean(detailBudget ? detailBudget.waiting_user : snapBudget?.waiting_user)
    : snapNewer
      ? Boolean(snapBudget?.waiting_user)
      : Boolean(detailBudget?.waiting_user || snapBudget?.waiting_user);
  const hasPendingPermission = !snapNewer && (matchedDetail.pending?.length ?? 0) > 0;
  const hasBlockingAlert =
    detailNewer && detailBudget
      ? isBlockingPendingAlert(detailBudget.pending_alert)
      : snapNewer && snapBudget
        ? isBlockingPendingAlert(snapBudget.pending_alert)
        : isBlockingPendingAlert(snapBudget?.pending_alert) ||
          isBlockingPendingAlert(detailBudget?.pending_alert) ||
          isBlockingPendingAlert(matchedBinding?.alert);
  if (waitingFlag || hasPendingPermission || hasBlockingAlert) {
    return { latestActivity: null, canShowActivity: false };
  }

  const detailEpoch = matchedDetail.grant_epoch > 0 ? matchedDetail.grant_epoch : undefined;
  const snapEpoch =
    matchedSnapshot?.grant_epoch && matchedSnapshot.grant_epoch > 0
      ? matchedSnapshot.grant_epoch
      : undefined;
  if (
    !detailNewer &&
    !snapNewer &&
    detailEpoch !== undefined &&
    snapEpoch !== undefined &&
    detailEpoch !== snapEpoch
  ) {
    return { latestActivity: null, canShowActivity: false };
  }
  const currentEpoch = detailNewer
    ? (detailEpoch ?? snapEpoch)
    : snapNewer
      ? (snapEpoch ?? detailEpoch)
      : (detailEpoch ?? snapEpoch);
  if (!currentEpoch || currentEpoch <= 0) {
    return { latestActivity: null, canShowActivity: false };
  }
  if (
    matchedBinding &&
    !detailNewer &&
    matchedBinding.grantEpoch > 0 &&
    matchedBinding.grantEpoch !== currentEpoch
  ) {
    return { latestActivity: null, canShowActivity: false };
  }

  const runs = matchedDetail.runs ?? [];
  const snapActiveRun = matchedSnapshot?.refs?.active_run?.trim() || '';
  const snapHasAuthoritativeRefs = Boolean(
    matchedSnapshot &&
      !detailNewer &&
      matchedSnapshot.refs &&
      (matchedSnapshot.refs.task_id === targetTaskId ||
        matchedSnapshot.refs.active_run ||
        matchedSnapshot.refs.last_run),
  );
  if (snapHasAuthoritativeRefs && !snapActiveRun) {
    return { latestActivity: null, canShowActivity: false };
  }

  let currentRun = '';
  let runStartedAt: string | undefined;

  if (!detailNewer && snapActiveRun) {
    if (matchedBinding?.run?.trim() && matchedBinding.run.trim() !== snapActiveRun) {
      return { latestActivity: null, canShowActivity: false };
    }
    currentRun = snapActiveRun;
    const matchedRun = runs.find((r) => r.run?.trim() === currentRun);
    if (matchedRun) {
      if (matchedRun.grant_epoch > 0 && matchedRun.grant_epoch !== currentEpoch) {
        return { latestActivity: null, canShowActivity: false };
      }
      runStartedAt = matchedRun.started_at;
    }
  } else if (matchedBinding && !detailNewer && matchedBinding.run.trim()) {
    currentRun = matchedBinding.run.trim();
    const matchedRun = runs.find((r) => r.run?.trim() === currentRun);
    if (matchedRun) {
      if (matchedRun.grant_epoch > 0 && matchedRun.grant_epoch !== currentEpoch) {
        return { latestActivity: null, canShowActivity: false };
      }
      runStartedAt = matchedRun.started_at;
    }
  } else {
    const picked = pickActiveRunFromDetail(matchedDetail, currentEpoch);
    if (!picked) {
      return { latestActivity: null, canShowActivity: false };
    }
    currentRun = picked.run.trim();
    runStartedAt = picked.started_at;
  }

  const trusted = resolveTrustedActivity({
    latestActivity: matchedDetail.latest_activity,
    currentRun,
    currentEpoch,
    runStartedAt,
    activityAllowed: true,
    budget: detailNewer && detailBudget ? detailBudget : snapBudget ?? detailBudget,
    alert: matchedBinding?.alert,
  });

  if (!trusted) {
    return {
      latestActivity: null,
      currentRun,
      currentEpoch,
      runStartedAt,
      canShowActivity: false,
    };
  }

  return {
    latestActivity: trusted,
    currentRun,
    currentEpoch,
    runStartedAt,
    canShowActivity: true,
  };
}


export function prefsSummary(prefs: TaskBudgetPrefs): string {
  if (!prefs.enabled) return '今后的受管任务已关闭默认提醒。';
  return [
    '今后的受管任务已开启提醒',
    prefs.call_timeout_ms && `单次 ${msToSecondsInput(prefs.call_timeout_ms)} 秒`,
    prefs.idle_timeout_ms && `无进展 ${msToSecondsInput(prefs.idle_timeout_ms)} 秒`,
    prefs.max_cumulative_ms && `累计 ${msToSecondsInput(prefs.max_cumulative_ms)} 秒`,
    prefs.cost_enabled && '参考费用提醒已开启',
    prefs.small_amount_exempt && `小额免提醒上限 ${prefs.currency} ${microsToInputString(prefs.small_amount_limit_micros)}`,
    prefs.stop_in_flight_on_time_limit ? '到达时间阈值时请求停止' : '仅提醒',
  ].filter(Boolean).join('，') + '。';
}
