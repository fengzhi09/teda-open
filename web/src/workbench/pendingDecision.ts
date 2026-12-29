import type { TaskDetailOut, TaskPermissionOptionItem } from '../api/types';

export type DecisionUtteranceSource =
  | 'composer'
  | 'goal_recent_turn'
  | 'goal_objective'
  | 'task_goal'
  | 'none';

export type AllowedPermissionOptionId = 'allow_once' | 'reject';

export interface FrozenPermissionOption {
  id: AllowedPermissionOptionId;
}

export interface PendingDecisionBase {
  id: string;
  kind: 'create_goal' | 'dispatch_l2' | 'permission';
  instanceId: string;
  workspaceId: string;
  workspaceLabel: string;
  contextGoalId: string;
  contextGoalTitle: string;
  contextGoalRevision: number;
  goalId: string;
  goalTitle: string;
  goalRevision: number;
  /** 冻结的本次真实原话/任务请求，确认时只使用它，不再读取输入框 */
  utterance: string;
  utteranceSource: DecisionUtteranceSource;
  utteranceTurnSequence?: number;
}

export interface PendingCreateGoalDecision extends PendingDecisionBase {
  kind: 'create_goal';
  requestId: string;
  topicRequestId: string;
}

export interface PendingDispatchDecision extends PendingDecisionBase {
  kind: 'dispatch_l2';
  requestId: string;
}

export interface PendingPermissionDecision extends PendingDecisionBase {
  kind: 'permission';
  requestId: string;
  taskId: string;
  taskRevision: number;
  taskGoal: string;
  taskProfileRef: string;
  run: string;
  grantEpoch: number;
  permissionRef: string;
  purpose: string;
  argv: string[];
  options: FrozenPermissionOption[];
  permissionAt?: string;
}

export type PendingDecision =
  | PendingCreateGoalDecision
  | PendingDispatchDecision
  | PendingPermissionDecision;

export interface PendingDecisionValidation {
  status: 'active' | 'stale';
  reason: string;
}

export interface PendingDecisionLiveContext {
  instanceId: string;
  workspaceId: string;
  currentGoalId: string;
  currentGoalRevision: number;
  currentGoalExists: boolean;
}

export const ALLOWED_PERMISSION_OPTION_IDS: AllowedPermissionOptionId[] = ['allow_once', 'reject'];

/** 只保留后端精确返回的 allow_once / reject；未知项、空项、标签一律忽略，绝不推断或兜底。 */
export function normalizePermissionOptions(
  items: TaskPermissionOptionItem[] | undefined,
): FrozenPermissionOption[] {
  const seen = new Set<AllowedPermissionOptionId>();
  const out: FrozenPermissionOption[] = [];
  for (const item of items ?? []) {
    const rawId = typeof item === 'string' ? item : item?.id;
    if (rawId !== 'allow_once' && rawId !== 'reject') continue;
    if (seen.has(rawId)) continue;
    seen.add(rawId);
    out.push({ id: rawId });
  }
  return out;
}

export function permissionOptionLabel(id: string): string {
  if (id === 'allow_once') return '允许一次';
  if (id === 'reject') return '拒绝';
  return '';
}

/** 既有 Auto/Full 例行计划放行只接受明确 allow_once，绝不回退其他项或默认值。 */
export function findExplicitAllowOnceOptionId(
  items: TaskPermissionOptionItem[] | undefined,
): string {
  const explicit = normalizePermissionOptions(items).find((opt) => opt.id === 'allow_once');
  return explicit ? explicit.id : '';
}

export function validatePendingDecision(
  decision: PendingDecision,
  ctx: PendingDecisionLiveContext,
): PendingDecisionValidation {
  if (ctx.instanceId !== decision.instanceId) {
    return { status: 'stale', reason: '后台实例已更新，此待决策已失效；请返回后重新发起。' };
  }
  if (ctx.workspaceId !== decision.workspaceId) {
    return { status: 'stale', reason: '当前工程已切换，此待决策已失效；请返回后重新发起。' };
  }
  if (!ctx.currentGoalExists && decision.contextGoalId) {
    return { status: 'stale', reason: '原目标已不存在，此待决策已失效；请返回后重新发起。' };
  }
  if (ctx.currentGoalId !== decision.contextGoalId) {
    return { status: 'stale', reason: '当前目标已切换，此待决策已失效；请返回后重新发起。' };
  }
  if (
    decision.contextGoalId &&
    decision.contextGoalRevision > 0 &&
    ctx.currentGoalRevision !== decision.contextGoalRevision
  ) {
    return { status: 'stale', reason: '当前目标修订已变化，此待决策需返回后重新确认。' };
  }
  if (
    decision.kind === 'dispatch_l2' &&
    decision.goalId &&
    (ctx.currentGoalId !== decision.goalId || !ctx.currentGoalExists)
  ) {
    return { status: 'stale', reason: '待启动的目标已变化，此待决策需返回后重新确认。' };
  }
  return { status: 'active', reason: '' };
}

export interface LivePermissionValidation {
  ok: boolean;
  reason: string;
  options: FrozenPermissionOption[];
  missingOptions: boolean;
  unauthorized: boolean;
}

export function validateLivePermission(
  decision: PendingPermissionDecision,
  liveDetail: TaskDetailOut | null,
  currentGoalOwnsTask: boolean,
  currentGoalId: string,
): LivePermissionValidation {
  if (!currentGoalId || decision.goalId !== currentGoalId || !currentGoalOwnsTask) {
    return {
      ok: false,
      reason: currentGoalId
        ? '当前目标无权处理此权限（该待处理权限不属于当前目标的任务）。'
        : '当前未选择目标，无权处理此权限。',
      options: [],
      missingOptions: false,
      unauthorized: true,
    };
  }
  if (!liveDetail || liveDetail.task_id !== decision.taskId) {
    return {
      ok: false,
      reason: '任务状态已变化；请返回后从待处理入口重新打开。',
      options: [],
      missingOptions: false,
      unauthorized: false,
    };
  }
  if (liveDetail.revision !== decision.taskRevision) {
    return {
      ok: false,
      reason: '任务状态已更新；请返回后从待处理入口重新打开确认。',
      options: [],
      missingOptions: false,
      unauthorized: false,
    };
  }
  const perm = (liveDetail.pending ?? []).find(
    (p) =>
      p.permission_ref === decision.permissionRef &&
      p.run === decision.run &&
      (p.grant_epoch ?? liveDetail.grant_epoch) === decision.grantEpoch,
  );
  if (!perm) {
    return {
      ok: false,
      reason: '该权限已处理或已失效；请返回后查看最新待处理入口。',
      options: [],
      missingOptions: false,
      unauthorized: false,
    };
  }
  const liveOptions = normalizePermissionOptions(perm.options);
  if (liveOptions.length === 0) {
    return {
      ok: false,
      reason: '后端未提供明确可处理的选项（仅支持 allow_once 与 reject），不会默认放行。',
      options: [],
      missingOptions: true,
      unauthorized: false,
    };
  }
  const frozenIds = decision.options.map((opt) => opt.id);
  const liveIds = liveOptions.map((opt) => opt.id);
  const sameOptions =
    frozenIds.length === liveIds.length && frozenIds.every((id, index) => id === liveIds[index]);
  if (!sameOptions) {
    return {
      ok: false,
      reason: '后端权限选项已变化；请返回后从待处理入口重新打开确认。',
      options: liveOptions,
      missingOptions: false,
      unauthorized: false,
    };
  }
  return { ok: true, reason: '', options: liveOptions, missingOptions: false, unauthorized: false };
}

export function utteranceSourceLabel(source: DecisionUtteranceSource, turnSequence?: number): string {
  switch (source) {
    case 'composer':
      return '主输入框当前文字';
    case 'goal_recent_turn':
      return turnSequence ? `当前目标最近用户原话（轮次 #${turnSequence}）` : '当前目标最近用户原话';
    case 'goal_objective':
      return '当前目标已保存说明';
    case 'task_goal':
      return '当前任务真实请求';
    default:
      return '未知';
  }
}
