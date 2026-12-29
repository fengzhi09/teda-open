import { isAuthExpiredError, normalizeProblemCode, WebAPIError } from '../api/client';
import type {
  BoardGoal,
  BoardTaskApprovalRef,
  TaskDetailOut,
  TaskEventOut,
  TaskPermissionOut,
} from '../api/types';

export type ApprovalKind = 'coding_plan' | 'tool';
export type ApprovalOptionId = 'allow_once' | 'reject';
export type ApprovalBindingSource = 'goal_current_task' | 'focused_task';

export interface NormalizedPermissionOption {
  id: ApprovalOptionId;
  label: string;
  effect: string;
}

export interface ApprovalScopeDetail {
  kind: ApprovalKind;
  kindLabel: string;
  actionHeadline: string;
  readableSummary: string;
  workspaceLabel: string;
  profileLabel: string;
  verifierRef: string;
  verifierDigest: string;
  planDigest: string;
  targetFiles: string[];
  argv: string[];
  purpose: string;
  scopeSummary: string;
  grantScopeNote: string;
  rejectEffectNote: string;
  existingRejectionReasons: string[];
}

export interface ResolvedPendingApproval {
  source: ApprovalBindingSource;
  taskId: string;
  taskRevision: number;
  taskStage: string;
  approvalRef: BoardTaskApprovalRef;
  matchedTaskDetail: TaskDetailOut | null;
  matchedPerm: TaskPermissionOut | null;
}

export interface ApprovalBinding {
  source: ApprovalBindingSource;
  instanceId: string;
  goalId: string;
  goalTitle: string;
  goalRevision: number;
  goalSpecRevision: number;
  taskId: string;
  taskRevision: number;
  taskStage: string;
  run: string;
  grantEpoch: number;
  permissionRef: string;
  at: string;
  kind: ApprovalKind;
  displayedOptions: NormalizedPermissionOption[];
  perm: TaskPermissionOut;
  scope: ApprovalScopeDetail;
  detailLoaded: boolean;
}

export interface ApprovalLiveValidation {
  state: 'active' | 'checking' | 'handled' | 'stale' | 'instance_changed';
  reason: string;
}

export interface UncertainApprovalCommand {
  commandId: string;
  optionId: ApprovalOptionId;
  optionLabel: string;
  binding: ApprovalBinding;
  reason: string;
  verifiedAt?: string;
  verifiedStillPending?: boolean;
  verifiedSummary?: string;
}

const TERMINAL_TASK_STAGES = new Set([
  'succeeded',
  'completed',
  'done',
  'failed',
  'verification_failed',
  'canceled',
  'cancelled',
]);

const ACTIVE_TASK_STAGES = new Set([
  'queued',
  'starting',
  'running',
  'executing',
  'waiting_approval',
  'verifying',
  'reconciling',
]);

export function isTaskTerminalStage(stage?: string): boolean {
  if (!stage) return false;
  return TERMINAL_TASK_STAGES.has(stage.trim().toLowerCase());
}

export function isTaskActiveStage(stage?: string): boolean {
  if (!stage) return false;
  return ACTIVE_TASK_STAGES.has(stage.trim().toLowerCase());
}

export function hasUnconfirmedTaskStop(detail?: TaskDetailOut | null): boolean {
  return detail?.failure?.kind === 'stop_unconfirmed' ||
    Boolean(detail?.subagent_summary?.blocks_redispatch);
}

export function verificationVerdictLabel(verdict: string): string {
  switch (verdict) {
    case 'verified': return '独立验收已通过';
    case 'rejected': return '独立验收未通过';
    case 'inconclusive': return '独立验收未得出结论';
    default: return '验收状态待核对';
  }
}

export function taskStageLabel(stage?: string): string {
  switch ((stage ?? '').trim().toLowerCase()) {
    case 'queued':
      return '排队中';
    case 'starting':
      return '启动中';
    case 'running':
    case 'executing':
    case 'in_progress':
      return '执行中';
    case 'waiting_approval':
    case 'pending_approval':
      return '等待审批';
    case 'freezing':
      return '正在冻结候选';
    case 'verifying':
      return '独立验收中';
    case 'pending_review':
      return '待人工复核';
    case 'reconciling':
      return '状态核对中';
    case 'paused':
      return '已暂停';
    case 'pause_requested':
      return '请求暂停中';
    case 'cancel_requested':
      return '请求取消中';
    case 'succeeded':
    case 'completed':
    case 'done':
      return '已完成';
    case 'failed':
      return '已失败';
    case 'verification_failed':
      return '验收未通过';
    case 'canceled':
    case 'cancelled':
      return '已取消';
    default:
      return stage || '未知阶段';
  }
}

export function isSteerAcceptanceReviewApproval(
  perm?: Pick<TaskPermissionOut, 'permission_ref' | 'argv' | 'purpose'> | BoardTaskApprovalRef | null,
): boolean {
  if (!perm) return false;
  const ref = (perm.permission_ref ?? '').trim();
  if (ref.startsWith('steer-review-')) {
    return true;
  }
  if ('argv' in perm && Array.isArray(perm.argv) && (perm.argv[0] ?? '').trim() === 'steer.acceptance.review') {
    return true;
  }
  return false;
}

export function verificationSourceLabel(source?: string): string {
  switch ((source ?? '').trim()) {
    case 'machine':
      return '纯机器验收';
    case 'machine_reverified':
      return '补断言机器复验';
    case 'human_approved':
      return '人工复核核准（非机器转绿）';
    case 'human_rejected':
      return '人工复核驳回';
    case 'pending_human_review':
      return '待人工复核';
    default:
      return source || '';
  }
}

export function classifyTaskApproval(perm: Pick<TaskPermissionOut, 'permission_ref' | 'argv' | 'purpose'>): ApprovalKind {
  const ref = (perm.permission_ref ?? '').trim();
  if (ref.startsWith('codingsop-approve-')) {
    return 'coding_plan';
  }
  const firstArg = (perm.argv?.[0] ?? '').trim();
  if (firstArg === 'codingsop.approve') {
    return 'coding_plan';
  }
  if ((perm.purpose ?? '').trim().toLowerCase().startsWith('approve coding plan')) {
    return 'coding_plan';
  }
  return 'tool';
}

export function optionDisplayForApproval(kind: ApprovalKind, id: ApprovalOptionId): NormalizedPermissionOption {
  if (kind === 'coding_plan') {
    if (id === 'allow_once') {
      return {
        id: 'allow_once',
        label: '同意本次计划（仅允许一次）',
        effect: '仅放行本次编程计划与已列出的目标文件范围执行，不授予后续步骤自动批准权限。',
      };
    }
    return {
      id: 'reject',
      label: '拒绝本次计划',
      effect: '拒绝本次编程计划审批，终止本次待审批运行并记录拒绝理由，不授予任何权限。',
    };
  }
  if (id === 'allow_once') {
    return {
      id: 'allow_once',
      label: '允许这次操作（仅允许一次）',
      effect: '仅放行本次列出的单次受控操作，后续其他操作仍需独立确认。',
    };
  }
  return {
    id: 'reject',
    label: '拒绝这次操作',
    effect: '拒绝当前受控操作，不授予本次权限，由后台更新任务状态并保留原目标上下文。',
  };
}

export function normalizePermissionOptions(
  perm: Pick<TaskPermissionOut, 'options'>,
  kind: ApprovalKind,
): NormalizedPermissionOption[] {
  const raw = perm.options ?? [];
  const seen = new Set<ApprovalOptionId>();
  const out: NormalizedPermissionOption[] = [];

  for (const item of raw) {
    const id = typeof item === 'string' ? item.trim() : (item?.id ?? '').trim();
    if (id !== 'allow_once' && id !== 'reject') {
      continue;
    }
    if (seen.has(id)) {
      continue;
    }
    seen.add(id);
    out.push(optionDisplayForApproval(kind, id));
  }

  if (out.length === 0) {
    return [
      optionDisplayForApproval(kind, 'allow_once'),
      optionDisplayForApproval(kind, 'reject'),
    ];
  }
  return out;
}

export function isDigestOrHashLike(text?: string): boolean {
  const s = (text ?? '').trim();
  if (!s || /\s/.test(s)) {
    return false;
  }
  if (/^(?:sha256|sha1|sha512|md5|blake2b?):[a-f0-9]{6,}$/i.test(s)) {
    return true;
  }
  if (/^[a-f0-9]{8,}$/i.test(s)) {
    return true;
  }
  if (/^(?:plan|digest|hash|snap|patch|tree|base|vd|pp)[-_:]?[a-f0-9]{6,}$/i.test(s)) {
    return true;
  }
  return false;
}

const MACHINE_KEY_VALUE_TOKEN_RE = /^[a-z][a-z0-9_.-]*=[a-z0-9_.:/@-]*$/i;

export function isMachineKeyValueSummary(text?: string): boolean {
  const s = (text ?? '').trim();
  if (!s) {
    return false;
  }
  return s.split(/\s+/).every((token) => MACHINE_KEY_VALUE_TOKEN_RE.test(token));
}

export function isMachineApprovalPurpose(text?: string): boolean {
  const s = (text ?? '').trim();
  if (!s) {
    return false;
  }
  if (/^approve coding plan\b/i.test(s)) {
    return true;
  }
  return isDigestOrHashLike(s);
}

function pickReadableText(candidates: Array<string | undefined>): string {
  for (const item of candidates) {
    const trimmed = (item ?? '').trim();
    if (
      trimmed &&
      !isMachineApprovalPurpose(trimmed) &&
      !isDigestOrHashLike(trimmed) &&
      !isMachineKeyValueSummary(trimmed)
    ) {
      return trimmed;
    }
  }
  return '';
}

export function extractRejectionReasons(
  taskDetail: TaskDetailOut | null,
  goal?: BoardGoal | null,
  events?: TaskEventOut[],
): string[] {
  const reasons: string[] = [];
  const pushUnique = (text?: string) => {
    const t = (text ?? '').trim();
    if (t && !reasons.includes(t)) {
      reasons.push(t);
    }
  };

  if (taskDetail?.failure?.reason) {
    pushUnique(taskDetail.failure.reason);
  }
  if (taskDetail?.verification?.reason && taskDetail.verification.verdict !== 'verified') {
    pushUnique(taskDetail.verification.reason);
  }
  if (
    taskDetail?.coding_sop?.summary &&
    (taskDetail.coding_sop.status === 'rejected' || taskDetail.coding_sop.status === 'failed')
  ) {
    pushUnique(taskDetail.coding_sop.summary);
  }
  const sameAsGoalCurrentTask =
    !taskDetail ||
    !goal?.current_task?.task_id ||
    taskDetail.task_id === goal.current_task.task_id;
  if (sameAsGoalCurrentTask && goal?.current_task?.reconcile_reason) {
    pushUnique(goal.current_task.reconcile_reason);
  }
  if (events?.length) {
    for (const ev of events) {
      const k = (ev.kind ?? '').toLowerCase();
      if (k.includes('reject') || k.includes('deny') || k.includes('fail')) {
        pushUnique(ev.text);
      }
    }
  }
  return reasons;
}

export function describeApprovalScope(
  detail: TaskDetailOut | null,
  perm: TaskPermissionOut,
  goal?: BoardGoal | null,
): ApprovalScopeDetail {
  const kind = classifyTaskApproval(perm);
  const kindLabel = kind === 'coding_plan' ? '编程计划审批' : '受控操作审批';
  const workspaceLabel = (detail?.workspace_label || detail?.workspace_ref || '').trim();
  const profileLabel = [detail?.profile_ref, detail?.model].filter(Boolean).join(' · ');
  let verifierRef = (detail?.verifier_ref || '').trim();
  const verifierDigest = (detail?.verifier_digest || '').trim();
  const argv = (perm.argv ?? []).map((s) => s.trim()).filter(Boolean);
  const purpose = (perm.purpose ?? '').trim();

  let planDigest = '';
  const targetFiles: string[] = [];
  if (kind === 'coding_plan') {
    if (argv.length >= 2 && argv[0] === 'codingsop.approve') {
      planDigest = argv[1];
      for (const f of argv.slice(2)) {
        if (!targetFiles.includes(f)) targetFiles.push(f);
      }
    }
    if (!planDigest && detail?.coding_sop?.plan_digest) {
      planDigest = detail.coding_sop.plan_digest.trim();
    }
    if (!planDigest && purpose) {
      const match = purpose.match(/^approve coding plan\s+([^\s()]+)/i);
      if (match?.[1]) {
        planDigest = match[1].trim();
      }
    }
    if (!verifierRef && purpose) {
      const match = purpose.match(/\bverifier=([^\s)]+)/i);
      if (match?.[1]) {
        verifierRef = match[1].trim();
      }
    }
    if (targetFiles.length === 0 && detail?.coding_sop?.changed_paths?.length) {
      for (const f of detail.coding_sop.changed_paths) {
        const trimmed = f.trim();
        if (trimmed && !targetFiles.includes(trimmed)) targetFiles.push(trimmed);
      }
    }
  }

  const sameAsGoalCurrentTask =
    !detail ||
    !goal?.current_task?.task_id ||
    detail.task_id === goal.current_task.task_id;
  const sopSummary =
    detail?.coding_sop?.summary &&
    detail.coding_sop.status !== 'rejected' &&
    detail.coding_sop.status !== 'failed'
      ? detail.coding_sop.summary
      : undefined;

  const readableSummary =
    kind === 'coding_plan'
      ? pickReadableText([
          sopSummary,
          purpose,
          sameAsGoalCurrentTask ? goal?.current_task?.summary : undefined,
          goal?.objective,
          goal?.title,
          detail?.goal,
        ])
      : pickReadableText([
          purpose,
          sameAsGoalCurrentTask ? goal?.current_task?.summary : undefined,
          goal?.title,
          detail?.goal,
        ]);

  let actionHeadline = '';
  const parts: string[] = [];
  if (kind === 'coding_plan') {
    const fileHead = targetFiles.slice(0, 3).join('、');
    if (targetFiles.length > 0) {
      const fileDesc =
        targetFiles.length > 3
          ? `${fileHead} 等 ${targetFiles.length} 个目标文件`
          : `${fileHead}（共 ${targetFiles.length} 个文件）`;
      const targetPart = workspaceLabel ? `在「${workspaceLabel}」中修改 ${fileDesc}` : `修改 ${fileDesc}`;
      const verifyPart = verifierRef ? `，修改后由 ${verifierRef} 独立验收` : '';
      actionHeadline = `请确认是否允许按当前编程计划${targetPart}${verifyPart}。`;
    } else {
      const goalName = (goal?.title || detail?.goal || '').trim();
      const wsPrefix = workspaceLabel ? `工程「${workspaceLabel}」中` : '';
      const goalPart = goalName ? `目标「${goalName}」的` : '';
      const verifyPart = verifierRef ? `（独立验收器 ${verifierRef}）` : '';
      actionHeadline = `请确认是否放行${wsPrefix}${goalPart}编程改动计划${verifyPart}，打开后可核对完整目标文件与影响范围。`;
    }

    if (workspaceLabel) parts.push(`工程 ${workspaceLabel}`);
    if (targetFiles.length > 0) {
      parts.push(
        targetFiles.length > 3 ? `修改文件 ${fileHead} 等 ${targetFiles.length} 项` : `修改文件 ${fileHead}`,
      );
    }
    if (verifierRef) parts.push(`独立验收 ${verifierRef}`);
    if (parts.length === 0 && readableSummary) parts.push(`编程改动计划：${readableSummary}`);
  } else {
    const readablePurpose =
      !isDigestOrHashLike(purpose) && !isMachineKeyValueSummary(purpose) ? purpose : '';
    const wsPart = workspaceLabel ? `（工程「${workspaceLabel}」）` : '';
    if (readablePurpose) {
      actionHeadline = `请确认是否允许本次受控操作：${readablePurpose}${wsPart}。`;
    } else if (argv.length > 0) {
      actionHeadline = `请确认是否允许执行受控命令：${argv.join(' ')}${wsPart}。`;
    } else {
      actionHeadline = `请确认是否放行本次受控执行操作${wsPart}。`;
    }

    if (readablePurpose) parts.push(readablePurpose);
    if (argv.length > 0) parts.push(`命令 ${argv.join(' ')}`);
    if (workspaceLabel) parts.push(`工程 ${workspaceLabel}`);
  }

  return {
    kind,
    kindLabel,
    actionHeadline,
    readableSummary,
    workspaceLabel,
    profileLabel,
    verifierRef,
    verifierDigest,
    planDigest,
    targetFiles,
    argv,
    purpose,
    scopeSummary: parts.join(' · ') || actionHeadline || '受控执行权限确认',
    grantScopeNote:
      kind === 'coding_plan'
        ? '真实批准范围仅覆盖当前冻结编程计划、绑定目标修订与列出的目标文件（单次授权 allow_once），绝不自动批准后续变更或工具操作。'
        : '真实批准范围仅限当前运行与本次许可引用对应的单次操作（allow_once），绝不扩大为持续授权。',
    rejectEffectNote:
      kind === 'coding_plan'
        ? '选择拒绝将直接驳回本次编程计划并记录拒绝结果（不修改工程文件，不授予执行权限）。'
        : '选择拒绝将拦截本次受控操作并由后台记录拒绝结果，不授予任何权限。',
    existingRejectionReasons: extractRejectionReasons(detail, goal),
  };
}

export function findMatchingPermission(
  taskDetail: TaskDetailOut | null,
  approvalRef: BoardTaskApprovalRef | null,
): TaskPermissionOut | null {
  if (!taskDetail?.pending?.length) {
    return null;
  }
  if (!approvalRef) {
    return taskDetail.pending[0] ?? null;
  }
  return (
    taskDetail.pending.find(
      (p) =>
        p.permission_ref === approvalRef.permission_ref &&
        p.run === approvalRef.run &&
        (p.grant_epoch ?? 0) === approvalRef.grant_epoch,
    ) ?? null
  );
}

function isSameApprovalRef(
  a: BoardTaskApprovalRef | null | undefined,
  b: BoardTaskApprovalRef | null | undefined,
): boolean {
  if (!a || !b) return false;
  return (
    a.permission_ref === b.permission_ref &&
    a.run === b.run &&
    a.grant_epoch === b.grant_epoch
  );
}

function isTaskDetailFreshForApproval(
  detail: TaskDetailOut | null | undefined,
  taskId: string,
  approvalRef: BoardTaskApprovalRef | null,
): detail is TaskDetailOut {
  if (!detail || !taskId || detail.task_id !== taskId) {
    return false;
  }
  if (
    approvalRef &&
    approvalRef.task_revision > 0 &&
    detail.revision > 0 &&
    detail.revision < approvalRef.task_revision
  ) {
    return false;
  }
  return true;
}

/**
 * 准确解析当前待审批项所属的真实任务与详情，杜绝跨任务混绑：
 * - 若目标 current_task 存在 pending_approval，审批严格归属于 goal.current_task.task_id，
 *   绝不使用右侧聚焦的其他任务详情；
 * - 若缓存的任务详情明显落后于看板 pending_approval.task_revision，则丢弃旧缓存避免混用过期范围；
 * - 若目标 current_task 无待审批，才回退检查当前聚焦任务的 pending。
 */
export function resolvePendingApprovalTarget(
  goal: BoardGoal | null,
  focusedTaskDetail: TaskDetailOut | null,
  taskDetailById?: Record<string, TaskDetailOut>,
): ResolvedPendingApproval | null {
  const goalTask = goal?.current_task ?? null;
  if (goalTask?.pending_approval && goalTask.task_id) {
    const taskId = goalTask.task_id;
    const approvalRef = goalTask.pending_approval;
    const rawDetail = isTaskDetailFreshForApproval(focusedTaskDetail, taskId, approvalRef)
      ? focusedTaskDetail
      : isTaskDetailFreshForApproval(taskDetailById?.[taskId], taskId, approvalRef)
        ? taskDetailById![taskId]
        : null;
    const matchedPerm = findMatchingPermission(rawDetail, approvalRef);
    const matchedTaskDetail = rawDetail && matchedPerm ? rawDetail : null;
    return {
      source: 'goal_current_task',
      taskId,
      taskRevision: matchedTaskDetail?.revision ?? approvalRef.task_revision ?? 0,
      taskStage: matchedTaskDetail?.stage || goalTask.stage || 'waiting_approval',
      approvalRef,
      matchedTaskDetail,
      matchedPerm,
    };
  }

  if (focusedTaskDetail?.pending?.length) {
    const p = focusedTaskDetail.pending[0];
    const approvalRef: BoardTaskApprovalRef = {
      run: p.run,
      grant_epoch: p.grant_epoch ?? focusedTaskDetail.grant_epoch,
      permission_ref: p.permission_ref,
      purpose: p.purpose,
      task_revision: focusedTaskDetail.revision,
    };
    return {
      source: 'focused_task',
      taskId: focusedTaskDetail.task_id,
      taskRevision: focusedTaskDetail.revision,
      taskStage: focusedTaskDetail.stage || 'waiting_approval',
      approvalRef,
      matchedTaskDetail: focusedTaskDetail,
      matchedPerm: p,
    };
  }

  return null;
}

export function createApprovalBinding(
  instanceId: string,
  goal: BoardGoal | null,
  approvalRef: BoardTaskApprovalRef | null,
  taskDetail: TaskDetailOut | null,
  explicitTaskId?: string,
): ApprovalBinding | null {
  const goalTaskId = (goal?.current_task?.task_id ?? '').trim();
  const goalPending = goal?.current_task?.pending_approval ?? null;
  const isGoalCurrentTaskApproval = Boolean(
    goalTaskId && approvalRef && isSameApprovalRef(goalPending, approvalRef),
  );
  const detailMatchesRef = Boolean(taskDetail && approvalRef && findMatchingPermission(taskDetail, approvalRef));

  const trimmedExplicit = (explicitTaskId ?? '').trim();
  const resolvedTaskId =
    trimmedExplicit ||
    (isGoalCurrentTaskApproval
      ? goalTaskId
      : detailMatchesRef
        ? taskDetail!.task_id
        : goalTaskId || taskDetail?.task_id || '');

  // 严格过滤 taskDetail：仅当 task_id 与审批所属真实任务一致且不落后于看板修订时才采用，绝不混用其它焦点任务详情
  const safeTaskDetail = isTaskDetailFreshForApproval(taskDetail, resolvedTaskId, approvalRef)
    ? taskDetail
    : null;

  const matchedPerm = findMatchingPermission(safeTaskDetail, approvalRef);
  const perm: TaskPermissionOut | null = matchedPerm
    ? {
        ...matchedPerm,
        argv: matchedPerm.argv ? [...matchedPerm.argv] : undefined,
        options: matchedPerm.options ? [...matchedPerm.options] : undefined,
      }
    : approvalRef
      ? {
          permission_ref: approvalRef.permission_ref,
          run: approvalRef.run,
          grant_epoch: approvalRef.grant_epoch,
          purpose: approvalRef.purpose,
          options: ['allow_once', 'reject'],
        }
      : null;

  if (!perm || !resolvedTaskId) {
    return null;
  }

  const source: ApprovalBindingSource =
    isGoalCurrentTaskApproval && (!trimmedExplicit || trimmedExplicit === goalTaskId)
      ? 'goal_current_task'
      : 'focused_task';

  const kind = classifyTaskApproval(perm);
  const displayedOptions = normalizePermissionOptions(perm, kind);
  const scope = describeApprovalScope(safeTaskDetail, perm, goal);

  return {
    source,
    instanceId: safeTaskDetail?.instance_id || instanceId,
    goalId: goal?.id || safeTaskDetail?.coding_sop?.goal_id || '',
    goalTitle: goal?.title || safeTaskDetail?.goal || '关联任务',
    goalRevision: goal?.revision ?? 0,
    goalSpecRevision: goal?.spec_revision ?? 0,
    taskId: resolvedTaskId,
    taskRevision: safeTaskDetail?.revision ?? approvalRef?.task_revision ?? 0,
    taskStage:
      safeTaskDetail?.stage ||
      (goalTaskId && goalTaskId === resolvedTaskId ? goal?.current_task?.stage : '') ||
      'waiting_approval',
    run: perm.run,
    grantEpoch: perm.grant_epoch ?? approvalRef?.grant_epoch ?? 0,
    permissionRef: perm.permission_ref,
    at: perm.at ?? '',
    kind,
    displayedOptions,
    perm,
    scope,
    detailLoaded: Boolean(matchedPerm && safeTaskDetail),
  };
}

export function approvalBindingRef(binding: ApprovalBinding): BoardTaskApprovalRef {
  return {
    permission_ref: binding.permissionRef,
    run: binding.run,
    grant_epoch: binding.grantEpoch,
    task_revision: binding.taskRevision,
    purpose: binding.perm.purpose,
  };
}

export const APPROVAL_CHECKING_REASON = '正在核对该审批的最新任务详情，请等候确认审批范围。';

export function validateApprovalBindingAgainstLive(
  binding: ApprovalBinding,
  liveInstanceId: string,
  liveGoal: BoardGoal | null,
  liveTask: TaskDetailOut | null,
): ApprovalLiveValidation {
  if (liveInstanceId && binding.instanceId && liveInstanceId !== binding.instanceId) {
    return {
      state: 'instance_changed',
      reason: '后台实例已更换，禁止使用旧实例上下文提交审批。',
    };
  }
  const matchedLiveTask = liveTask && liveTask.task_id === binding.taskId ? liveTask : null;
  if (matchedLiveTask?.instance_id && binding.instanceId && matchedLiveTask.instance_id !== binding.instanceId) {
    return {
      state: 'instance_changed',
      reason: '任务快照所属后台实例与当前已展示审批不一致，已禁止提交。',
    };
  }

  if (liveGoal && binding.goalId && liveGoal.id !== binding.goalId) {
    return {
      state: 'stale',
      reason: '当前查看的目标已切换，原目标审批已失效，请关闭后重新核对。',
    };
  }

  if (liveGoal && binding.goalId && liveGoal.id === binding.goalId) {
    if (liveGoal.status === 'canceled' || liveGoal.status === 'paused') {
      return {
        state: 'stale',
        reason: `目标状态已变为「${liveGoal.status_label || liveGoal.status}」，原审批已失效。`,
      };
    }
    if (liveGoal.pending_question) {
      return {
        state: 'stale',
        reason: '目标当前存在待答问题，待批准操作已暂停，请先处理待答问题。',
      };
    }
    if (
      (binding.goalRevision > 0 && liveGoal.revision !== binding.goalRevision) ||
      (binding.goalSpecRevision > 0 && liveGoal.spec_revision !== binding.goalSpecRevision)
    ) {
      return {
        state: 'stale',
        reason: `目标修订已变更为 r${liveGoal.revision}（原展示为 r${binding.goalRevision}），请关闭后核对最新状态。`,
      };
    }
  }

  const goalTask = liveGoal?.id === binding.goalId && liveGoal.current_task?.task_id === binding.taskId
    ? liveGoal.current_task : null;
  const bindingRef = approvalBindingRef(binding);
  const boardRef = goalTask?.pending_approval;
  const boardStillMatches = isSameApprovalRef(boardRef, bindingRef);
  if (matchedLiveTask) {
    const found = findMatchingPermission(matchedLiveTask, bindingRef);
    if (!found) {
      const revision = matchedLiveTask.revision;
      if (boardStillMatches && boardRef && binding.taskRevision > 0 && boardRef.task_revision > binding.taskRevision &&
          revision <= binding.taskRevision) {
        return {
          state: 'stale',
          reason: `任务修订已更新为 r${boardRef.task_revision}（原展示为 r${binding.taskRevision}），请关闭后重新核对。`,
        };
      }
      const older = revision > 0 && binding.taskRevision > 0 && revision < binding.taskRevision;
      // 进度与许可事件可以共用同一修订。看板的确切许可和同修订、无许可的非终态详情并存时，
      // 只能等待读到一致的范围；缺一份投影不足以宣称另一个端已经处理。
      if (older || (boardStillMatches && (revision === 0 || revision <= binding.taskRevision) &&
          !isTaskTerminalStage(matchedLiveTask.stage))) {
        return { state: 'checking', reason: APPROVAL_CHECKING_REASON };
      }
      const stageText = taskStageLabel(matchedLiveTask.stage);
      const reasons = extractRejectionReasons(matchedLiveTask, liveGoal);
      const suffix = reasons.length > 0 ? `（${reasons[0]}）` : '';
      return {
        state: 'handled',
        reason: `该审批项已处理或已关闭，当前任务阶段：${stageText}${suffix}。`,
      };
    }
    if (binding.taskRevision > 0 && matchedLiveTask.revision !== binding.taskRevision) {
      return {
        state: 'stale',
        reason: `任务修订已更新为 r${matchedLiveTask.revision}（原展示为 r${binding.taskRevision}），请关闭并重新打开以核对最新范围。`,
      };
    }
    const nextKind = classifyTaskApproval(found);
    const nextOpts = normalizePermissionOptions(found, nextKind).map((o) => o.id);
    const prevOpts = binding.displayedOptions.map((o) => o.id);
    if (
      binding.detailLoaded && (
        nextKind !== binding.kind ||
        nextOpts.length !== prevOpts.length ||
        nextOpts.some((id, idx) => id !== prevOpts[idx])
      )
    ) {
      return {
        state: 'stale',
        reason: '审批可选决定范围已变化，请关闭后重新核对。',
      };
    }
  }

  // 无匹配任务详情，或本次确认来自目标卡片时，仍核对看板上的许可引用。
  if (goalTask && (!matchedLiveTask || binding.source === 'goal_current_task')) {
    const ref = boardRef;
    const boardRefLagsBehindLiveTask = Boolean(
      ref &&
        ref.task_revision > 0 &&
        matchedLiveTask &&
        ref.task_revision < matchedLiveTask.revision,
    );
    if (!boardRefLagsBehindLiveTask) {
      if (
        !ref ||
        ref.permission_ref !== binding.permissionRef ||
        ref.run !== binding.run ||
        ref.grant_epoch !== binding.grantEpoch
      ) {
        return {
          state: 'handled',
          reason: `该审批项已由其他端处理或已关闭，当前任务状态：${goalTask.status_label || goalTask.status}。`,
        };
      }
      if (binding.taskRevision > 0 && ref.task_revision > 0 && ref.task_revision !== binding.taskRevision) {
        return {
          state: 'stale',
          reason: `任务修订已更新为 r${ref.task_revision}（原展示为 r${binding.taskRevision}），请关闭后重新核对。`,
        };
      }
    }
  }

  return { state: 'active', reason: '' };
}

export function isLaggingTaskDetail(cur: TaskDetailOut | null, next: TaskDetailOut): boolean {
  if (!cur || cur.task_id !== next.task_id) {
    return false;
  }
  if (cur.revision > 0 && next.revision > 0 && next.revision < cur.revision) {
    return true;
  }
  if (
    isTaskTerminalStage(cur.stage) &&
    !isTaskTerminalStage(next.stage) &&
    (next.revision === 0 || next.revision <= cur.revision)
  ) {
    return true;
  }
  const curStage = (cur.stage ?? '').trim().toLowerCase();
  if (
    (curStage === 'cancel_requested' || curStage === 'pause_requested') &&
    isTaskActiveStage(next.stage) &&
    (next.revision === 0 || next.revision <= cur.revision)
  ) {
    return true;
  }
  return false;
}

export function mergeTaskEventsInOrder(
  existing: TaskEventOut[],
  incoming: TaskEventOut[],
): TaskEventOut[] {
  if (incoming.length === 0) return existing;
  const bySeq = new Map<number, TaskEventOut>();
  for (const ev of existing) {
    bySeq.set(ev.seq, ev);
  }
  for (const ev of incoming) {
    if (!bySeq.has(ev.seq)) {
      bySeq.set(ev.seq, ev);
    }
  }
  return Array.from(bySeq.values()).sort((a, b) => a.seq - b.seq);
}

export function isBackendChangedError(err: unknown): boolean {
  return err instanceof WebAPIError && normalizeProblemCode(err.code) === 'backendchanged';
}

export function isCursorStaleError(err: unknown): boolean {
  return err instanceof WebAPIError && normalizeProblemCode(err.code) === 'cursorstale';
}

export function isDefinitiveRejectionError(err: unknown): boolean {
  if (!(err instanceof WebAPIError)) {
    return false;
  }
  if (isAuthExpiredError(err)) {
    return true;
  }
  const code = normalizeProblemCode(err.code);
  return (
    code === 'invalidargument' ||
    code === 'accessdenied' ||
    code === 'secretrejected' ||
    code === 'notfound' ||
    code === 'conflict' ||
    code === 'revisionmismatch' ||
    code === 'invalidstate' ||
    code === 'registrationchanged' ||
    code === 'capabilityunavailable' ||
    code === 'unknownfunction' ||
    code === 'versionunsupported'
  );
}

export function isUncertainCommandError(err: unknown): boolean {
  if (err instanceof DOMException && err.name === 'AbortError') {
    return true;
  }
  if (!(err instanceof WebAPIError)) {
    return true;
  }
  const code = normalizeProblemCode(err.code);
  if (code === 'secretdeliveryuncertain') {
    return true;
  }
  if (isDefinitiveRejectionError(err)) {
    return false;
  }
  return err.retryable || err.status >= 500 || err.status === 408 || err.status === 429;
}

const FIXED_SECRET_PROBLEM_MESSAGES: Record<string, string> = {
  secretdeliveryuncertain:
    '凭据交付回执未确认，已停止且禁止重发；请先向接收方核对状态，核实后再安全结束本题或另行发起。',
  secretrejected:
    '受信凭据接收方明确拒绝了本次交付（未生效，未自动重发）；请核对后在本机受信宿主重试或取消。',
};

export function formatProblemNotice(err: unknown, fallback: string): string {
  if (err instanceof WebAPIError) {
    const fixed = FIXED_SECRET_PROBLEM_MESSAGES[normalizeProblemCode(err.code)];
    if (fixed) {
      return fixed;
    }
    return err.message || fallback;
  }
  if (err instanceof Error && err.message) {
    return err.message;
  }
  return fallback;
}
