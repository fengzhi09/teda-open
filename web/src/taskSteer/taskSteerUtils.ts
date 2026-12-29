import type { CapabilitiesOut, TaskDetailOut } from '../api/types';
import type { TaskUsageCurrencyOut } from '../taskBudget/types';
import {
  actionLabel,
  formatCurrencySummary,
  formatDurationMs,
  formatMicros,
} from '../taskBudget/taskBudgetUtils';
import {
  FUNC_TASKS_STEER_CANCEL,
  FUNC_TASKS_STEER_CONFIRM,
  FUNC_TASKS_STEER_EDIT,
  FUNC_TASKS_STEER_PREVIEW,
  FUNC_TASKS_STEER_REVIEW,
  type TaskSteerApplyMode,
  type TaskSteerAssertion,
  type TaskSteerAssertionDraft,
  type TaskSteerAssertionKind,
  type TaskSteerAvailability,
  type TaskSteerBindingContext,
  type TaskSteerBudgetImpactOut,
  type TaskSteerCostImpactOut,
  type TaskSteerDraft,
  type TaskSteerProfileSummary,
  type TaskSteerRecordOut,
  type TaskSteerReviewAction,
  type TaskSteerReviewOut,
  type TasksSteerPreviewOut,
  type UncertainTaskSteerCommand,
} from './types';

export function resolveTaskSteerAvailability(
  capabilities: CapabilitiesOut | null,
): TaskSteerAvailability {
  const funcs = new Set(capabilities?.functions ?? []);
  const unavailableReasons: Record<string, string> = {};
  for (const item of capabilities?.unavailable ?? []) {
    if (item.func_name && item.reason) {
      unavailableReasons[item.func_name] = item.reason;
    }
  }
  return {
    preview: funcs.has(FUNC_TASKS_STEER_PREVIEW),
    confirm: funcs.has(FUNC_TASKS_STEER_CONFIRM),
    edit: funcs.has(FUNC_TASKS_STEER_EDIT),
    cancel: funcs.has(FUNC_TASKS_STEER_CANCEL),
    review: funcs.has(FUNC_TASKS_STEER_REVIEW),
    unavailableReasons,
  };
}

let assertionDraftSeq = 0;

export function nextAssertionDraftId(): string {
  assertionDraftSeq += 1;
  return `asrt-${assertionDraftSeq}`;
}

export function createEmptyAssertionDraft(
  kind: TaskSteerAssertionKind = 'file_contains',
): TaskSteerAssertionDraft {
  return {
    id: nextAssertionDraftId(),
    kind,
    name: '',
    path: '',
    text: '',
    jsonPathText: '',
    valueText: '',
  };
}

export function assertionToDraft(assertion: TaskSteerAssertion): TaskSteerAssertionDraft {
  const kind: TaskSteerAssertionKind =
    assertion.kind === 'file_not_contains' ||
    assertion.kind === 'json_equals' ||
    assertion.kind === 'file_refs'
      ? assertion.kind
      : 'file_contains';
  const jsonPathText = assertion.json_path?.length
    ? assertion.json_path.some((seg) => seg.includes('.'))
      ? JSON.stringify(assertion.json_path)
      : assertion.json_path.join('.')
    : '';
  const valueText =
    assertion.value !== undefined ? JSON.stringify(assertion.value) : '';
  return {
    id: nextAssertionDraftId(),
    kind,
    name: assertion.name ?? '',
    path: assertion.path ?? '',
    text: assertion.text ?? '',
    jsonPathText,
    valueText,
  };
}

export function assertionKindLabel(kind?: string): string {
  switch (kind) {
    case 'file_contains':
      return '文件包含文本（file_contains）';
    case 'file_not_contains':
      return '文件不包含文本（file_not_contains）';
    case 'json_equals':
      return 'JSON 字段等于值（json_equals）';
    case 'file_refs':
      return 'JSON 引用路径存在（file_refs）';
    default:
      return kind || '未知断言类型';
  }
}

export function steerAcceptanceStatusLabel(status?: string): string {
  switch (status) {
    case 'not_required':
      return '无需额外验收';
    case 'bound':
      return '已绑定可机器核验断言';
    case 'pending_verification':
      return '未附断言（将进入冻结候选人工复核）';
    case 'human_approved':
      return '已人工复核核准';
    case 'human_rejected':
      return '已人工复核驳回';
    default:
      return status || '未指定';
  }
}

export function steerReviewStatusLabel(status?: string): string {
  switch (status) {
    case 'pending':
      return '待人工复核';
    case 'approved':
      return '已人工核准';
    case 'rejected':
      return '已人工驳回';
    case 'reverified':
      return '补断言机器复验通过';
    case 'reverify_failed':
      return '补断言机器复验未通过';
    case 'expired':
      return '复核审批已过期';
    case 'superseded':
      return '已被后续修订替代';
    default:
      return status || '未知';
  }
}

export function steerReviewActionLabel(action: TaskSteerReviewAction): string {
  switch (action) {
    case 'reverify':
      return '补充声明式断言并复验冻结候选';
    case 'approve':
      return '逐项核对后明确人工核准';
    case 'reject':
      return '明确驳回冻结候选';
  }
}

export function validateAcceptanceRelPath(rawPath: string): string | null {
  const p = rawPath.trim();
  if (!p) return '文件相对路径不能为空。';
  if (utf8ByteLength(p) > 1024) return '文件相对路径不能超过 1024 字节。';
  if (p.startsWith('/') || p.includes('\\') || p.includes('\u0000') || p.includes(':')) {
    return '必须使用候选内干净相对路径，禁止绝对路径、冒号或反斜杠。';
  }
  const segs = p.split('/');
  for (const seg of segs) {
    if (!seg || seg === '.' || seg === '..') {
      return '路径不能包含空段、"." 或 ".."。';
    }
  }
  return null;
}

export function parseJsonPathInput(raw: string): { path: string[]; error: string | null } {
  const trimmed = raw.trim();
  if (!trimmed) {
    return { path: [], error: 'JSON 路径不能为空（例如 meta.version 或 ["a","b"]）。' };
  }
  let segs: string[];
  if (trimmed.startsWith('[')) {
    try {
      const parsed: unknown = JSON.parse(trimmed);
      if (!Array.isArray(parsed) || parsed.length === 0 || !parsed.every((s) => typeof s === 'string')) {
        return { path: [], error: 'JSON 路径数组必须是非空字符串数组。' };
      }
      segs = parsed;
    } catch {
      return { path: [], error: 'JSON 路径数组格式无效。' };
    }
  } else {
    segs = trimmed.split('.');
    if (segs.some((s) => !s)) {
      return { path: [], error: '点分 JSON 路径不能包含空段。' };
    }
  }
  for (const key of segs) {
    if (key.includes('\u0000') || key.includes('\\')) {
      return { path: [], error: 'JSON 路径段不能包含反斜杠或控制字符。' };
    }
  }
  return { path: segs, error: null };
}

export interface AssertionValidationResult {
  assertions: TaskSteerAssertion[];
  errorsById: Record<string, string>;
  globalError: string;
  valid: boolean;
}

/** 校验并规范化声明式断言草稿列表；空列表视为合法（保留未提供断言的用法）。 */
export function validateAssertionDrafts(
  drafts: TaskSteerAssertionDraft[],
): AssertionValidationResult {
  if (!drafts.length) {
    return { assertions: [], errorsById: {}, globalError: '', valid: true };
  }
  if (drafts.length > 256) {
    return {
      assertions: [],
      errorsById: {},
      globalError: `声明式验收断言最多 256 条（当前 ${drafts.length} 条）。`,
      valid: false,
    };
  }
  const assertions: TaskSteerAssertion[] = [];
  const errorsById: Record<string, string> = {};

  for (const d of drafts) {
    const pathErr = validateAcceptanceRelPath(d.path);
    if (pathErr) {
      errorsById[d.id] = pathErr;
      continue;
    }
    const name = d.name.trim();
    if (utf8ByteLength(name) > 128) {
      errorsById[d.id] = '断言名称不能超过 128 字节。';
      continue;
    }
    const cleanPath = d.path.trim();
    if (d.kind === 'file_contains' || d.kind === 'file_not_contains') {
      const textBytes = utf8ByteLength(d.text);
      if (!d.text || textBytes > 4096) {
        errorsById[d.id] = '匹配文本必填且长度须在 1..4096 字节之间。';
        continue;
      }
      const item: TaskSteerAssertion = {
        kind: d.kind,
        path: cleanPath,
        text: d.text,
      };
      if (name) item.name = name;
      assertions.push(item);
      continue;
    }
    if (d.kind === 'json_equals') {
      const parsedPath = parseJsonPathInput(d.jsonPathText);
      if (parsedPath.error) {
        errorsById[d.id] = parsedPath.error;
        continue;
      }
      const rawVal = d.valueText.trim();
      if (!rawVal) {
        errorsById[d.id] = '期望 JSON 值不能为空（字符串请加双引号，如 "ok" 或 true / 1）。';
        continue;
      }
      if (utf8ByteLength(rawVal) > 16384) {
        errorsById[d.id] = '期望 JSON 值不能超过 16 KiB。';
        continue;
      }
      let parsedVal: unknown;
      try {
        parsedVal = JSON.parse(rawVal);
      } catch {
        errorsById[d.id] = '期望值必须是合法 JSON（例如 "v2"、true、42、["a"]）。';
        continue;
      }
      const item: TaskSteerAssertion = {
        kind: d.kind,
        path: cleanPath,
        json_path: parsedPath.path,
        value: parsedVal,
      };
      if (name) item.name = name;
      assertions.push(item);
      continue;
    }
    if (d.kind === 'file_refs') {
      const parsedPath = parseJsonPathInput(d.jsonPathText);
      if (parsedPath.error) {
        errorsById[d.id] = parsedPath.error;
        continue;
      }
      const item: TaskSteerAssertion = {
        kind: d.kind,
        path: cleanPath,
        json_path: parsedPath.path,
      };
      if (name) item.name = name;
      assertions.push(item);
      continue;
    }
    errorsById[d.id] = `不支持的断言类型：${String(d.kind)}`;
  }

  const hasError = Object.keys(errorsById).length > 0;
  return {
    assertions: hasError ? [] : assertions,
    errorsById,
    globalError: hasError ? '存在未填写完整或格式不合法的声明式断言，请修正或移除后再继续。' : '',
    valid: !hasError,
  };
}

export function formatAssertionSummary(a: TaskSteerAssertion): string {
  const prefix = a.name ? `${a.name} · ` : '';
  switch (a.kind) {
    case 'file_contains':
      return `${prefix}${a.path} 包含 ${JSON.stringify(a.text ?? '')}`;
    case 'file_not_contains':
      return `${prefix}${a.path} 不包含 ${JSON.stringify(a.text ?? '')}`;
    case 'json_equals':
      return `${prefix}${a.path} [${(a.json_path ?? []).join('.')}] == ${JSON.stringify(a.value)}`;
    case 'file_refs':
      return `${prefix}${a.path} [${(a.json_path ?? []).join('.')}] 引用文件存在`;
    default:
      return `${prefix}${a.kind}:${a.path}`;
  }
}

export function steerPriorityLabel(action?: string): string {
  switch (action) {
    case 'reconcile':
      return '存在待核对状态，请先核对原任务';
    case 'stop_pending':
      return '停止请求处理中，暂停新增或编辑调整';
    case 'pause_pending':
      return '暂停请求处理中，暂停新增或编辑调整';
    default:
      return '';
  }
}

export function steerStatusLabel(status?: string): string {
  switch (status) {
    case 'pending':
      return '排队待生效';
    case 'applied':
      return '已生效';
    case 'canceled':
      return '已撤回';
    case 'interrupted':
      return '已中断';
    default:
      return status || '未知';
  }
}

export function steerApplyModeLabel(mode?: string): string {
  switch (mode) {
    case 'safe_point':
      return '安全点平滑生效';
    case 'replan_dispatch':
      return '重规划新派发（非恢复）';
    default:
      return mode || '安全点平滑生效';
  }
}

export function steerTimingLabel(timing?: string): string {
  switch (timing) {
    case 'next_safe_point':
      return '下一安全点生效';
    case 'on_resume':
      return '恢复执行时生效';
    case 'immediate':
      return '确认后立即生效';
    case 'blocked':
      return '当前被阻塞，暂不可生效';
    default:
      return timing || '未知生效时机';
  }
}

export function steerDispatchKindLabel(kind?: string): string {
  switch (kind) {
    case 'continue_from_checkpoint':
      return '沿当前检查点继续';
    case 'safe_point_handoff':
      return '安全点交接后续步骤';
    case 'replan_new_run':
      return '重规划并启动新运行（绝不当作恢复）';
    default:
      return kind || '未指定';
  }
}

export function formatProfileLabel(profile?: TaskSteerProfileSummary | null): string {
  if (!profile) return '未知档位';
  const name = profile.profile_label || profile.profile_ref || '未命名档位';
  const model = profile.model ? ` / ${profile.model}` : '';
  return `${name}${model}`;
}

export function utf8ByteLength(text: string): number {
  if (!text) return 0;
  if (typeof TextEncoder !== 'undefined') {
    return new TextEncoder().encode(text).length;
  }
  return text.length;
}

/** 提取任务当前活动运行或最近一次运行标识，供预期运行绑定使用。 */
export function resolveExpectedRun(
  detail: TaskDetailOut | null,
  preview?: TasksSteerPreviewOut | null,
): string {
  if (preview?.active_run) return preview.active_run;
  if (preview?.last_run) return preview.last_run;
  if (!detail?.runs?.length) return '';
  return detail.runs.reduce((latest, candidate) =>
    candidate.attempt > latest.attempt ? candidate : latest,
  ).run;
}

export function buildSteerBindingContext(params: {
  instanceId: string;
  workspaceId: string;
  workspaceLabel: string;
  goalId: string;
  goalTitle: string;
  taskDetail: TaskDetailOut | null;
  preview: TasksSteerPreviewOut | null;
  configRevision?: string;
  steerId?: string;
}): TaskSteerBindingContext | null {
  const taskId = params.preview?.task_id || params.taskDetail?.task_id || '';
  if (!taskId) return null;
  return {
    instanceId: params.preview?.instance_id || params.instanceId,
    workspaceId: params.preview?.workspace_id || params.workspaceId,
    workspaceRef: params.preview?.workspace_ref || params.taskDetail?.workspace_ref || '',
    workspaceLabel: params.taskDetail?.workspace_label || params.workspaceLabel || '',
    goalId: params.preview?.goal_id || params.goalId,
    goalTitle: params.goalTitle,
    taskId,
    revision: params.preview?.revision ?? params.taskDetail?.revision ?? 0,
    stage: params.preview?.stage || params.taskDetail?.stage || '',
    run: resolveExpectedRun(params.taskDetail, params.preview),
    configRevision: params.preview?.config_revision || params.configRevision || '',
    steerId: params.steerId || params.preview?.current_pending?.steer_id,
    previewDigest: params.preview?.preview_digest,
  };
}

/** 构造预览入参签名，用于判断表单（含声明式断言）是否已改动并使旧预览摘要失效。 */
export function draftFingerprint(
  taskId: string,
  steerId: string | undefined,
  draft: TaskSteerDraft,
): string {
  const assertionSig = (draft.assertions ?? []).map((a) => [
    a.kind,
    a.name.trim(),
    a.path.trim(),
    a.text,
    a.jsonPathText.trim(),
    a.valueText.trim(),
  ]);
  return JSON.stringify([
    taskId,
    steerId ?? '',
    draft.addition.trim(),
    draft.profileRef.trim(),
    draft.applyMode,
    assertionSig,
  ]);
}

export function defaultApplyModeForStage(stage?: string): TaskSteerApplyMode {
  return stage === 'paused' ? 'replan_dispatch' : 'safe_point';
}

export function buildDraftFromPending(
  pending?: TaskSteerRecordOut | null,
  fallbackProfileRef = '',
  stage?: string,
): TaskSteerDraft {
  if (!pending) {
    return {
      addition: '',
      assertions: [],
      profileRef: fallbackProfileRef,
      applyMode: defaultApplyModeForStage(stage),
    };
  }
  const applyMode: TaskSteerApplyMode =
    pending.apply_mode === 'replan_dispatch' ? 'replan_dispatch' : 'safe_point';
  const assertions = (pending.diff?.acceptance?.assertions ?? []).map(assertionToDraft);
  return {
    addition: pending.diff?.goal?.addition ?? '',
    assertions,
    profileRef: pending.diff?.profile?.after?.profile_ref || fallbackProfileRef,
    applyMode,
  };
}

/** 跨端只读刷新后对比冻结候选复核快照，生成清晰的漂移提示；无变化返回空串。 */
export function describeSteerReviewDrift(
  prev: TaskDetailOut | null,
  next: TaskDetailOut,
  expectedReview?: TaskSteerReviewOut | null,
): string {
  if (!prev || prev.task_id !== next.task_id) return '';
  const reasons: string[] = [];
  if (next.revision !== prev.revision) {
    reasons.push(`任务修订已从 r${prev.revision} 更新为 r${next.revision}`);
  }
  if (next.stage !== prev.stage) {
    reasons.push(`任务阶段已变为 ${next.stage}`);
  }
  const prevRev = expectedReview ?? prev.steer?.acceptance?.review ?? null;
  const nextRev = next.steer?.acceptance?.review ?? null;
  if (prevRev) {
    if (!nextRev) {
      reasons.push('原待人工复核记录已不存在');
    } else {
      if (nextRev.review_digest !== prevRev.review_digest) {
        reasons.push('复核绑定摘要已变更，旧复核上下文已失效');
      }
      if (nextRev.status !== prevRev.status) {
        reasons.push(`复核状态已变为「${steerReviewStatusLabel(nextRev.status)}」`);
      }
      if (!prevRev.expired && nextRev.expired) {
        reasons.push('人工复核审批已过期，不可继续直接核准');
      }
    }
  } else if (nextRev && next.stage === 'pending_review') {
    reasons.push('任务已进入待人工复核阶段');
  }
  return reasons.join('；');
}

/** 跨端只读刷新后对比新旧快照，生成清晰的漂移提示；无变化返回空串。 */
export function describeSteerDrift(
  prev: TaskDetailOut | null,
  next: TaskDetailOut,
  expectedSteerId?: string,
): string {
  if (!prev || prev.task_id !== next.task_id) return '';
  const reasons: string[] = [];
  if (next.revision !== prev.revision) {
    reasons.push(`任务修订已从 r${prev.revision} 更新为 r${next.revision}`);
  }
  if (next.stage !== prev.stage) {
    reasons.push(`任务阶段已变为 ${next.stage}`);
  }
  const prevPending = prev.steer?.pending;
  const nextPending = next.steer?.pending;
  if (expectedSteerId) {
    if (!nextPending) {
      if (next.steer?.last_applied?.steer_id === expectedSteerId) {
        reasons.push('该待生效调整已在另一端或安全点生效');
      } else {
        reasons.push('该待生效调整已不在排队中（可能已撤回或关闭）');
      }
    } else if (nextPending.steer_id !== expectedSteerId) {
      reasons.push(`待生效调整编号已变更为 ${nextPending.steer_id}`);
    } else if (
      prevPending &&
      ((nextPending.edit_count ?? 0) !== (prevPending.edit_count ?? 0) ||
        nextPending.updated_at !== prevPending.updated_at)
    ) {
      reasons.push('待生效调整内容已在另一端被更新');
    }
  } else if (!prevPending && nextPending) {
    reasons.push(`另一端已新增待生效调整 ${nextPending.steer_id}`);
  }
  return reasons.join('；');
}

/** 根据只读刷新回来的最新 TaskDetailOut 核对未知写入命令的结果，决定是否允许按原编号重试。 */
export function evaluateUncertainSteerVerification(
  uncertain: UncertainTaskSteerCommand,
  latest: TaskDetailOut,
): {
  outcome: NonNullable<UncertainTaskSteerCommand['verifiedOutcome']>;
  summary: string;
  canRetrySameCommand: boolean;
} {
  if (uncertain.kind === 'review') {
    const rev = latest.steer?.acceptance?.review;
    if (rev && rev.command_id && rev.command_id === uncertain.commandId) {
      return {
        outcome: 'resolved',
        summary: `核对结果：原复核命令 ${uncertain.commandId} 已完成落盘（当前状态：${steerReviewStatusLabel(rev.status)}，修订 r${latest.revision}），无需重发。`,
        canRetrySameCommand: false,
      };
    }
    if (latest.stage !== 'pending_review' || !rev || rev.status !== 'pending') {
      const statusText = rev ? steerReviewStatusLabel(rev.status) : latest.stage;
      return {
        outcome: 'resolved',
        summary: `核对结果：该冻结候选复核已结束或状态已变化（当前：${statusText}，修订 r${latest.revision}），无需重发。`,
        canRetrySameCommand: false,
      };
    }
    if (
      latest.revision !== uncertain.binding.revision ||
      (uncertain.reviewDigest && rev.review_digest !== uncertain.reviewDigest) ||
      (uncertain.permissionRef && rev.permission_ref !== uncertain.permissionRef)
    ) {
      return {
        outcome: 'drifted',
        summary: `核对结果：任务修订或复核绑定摘要已变更（当前 r${latest.revision}），旧复核命令不可重放，请刷新后重新核对。`,
        canRetrySameCommand: false,
      };
    }
    if (uncertain.reviewAction === 'approve' && (rev.expired || !rev.can_approve || !rev.machine_passed)) {
      return {
        outcome: 'drifted',
        summary: `核对结果：当前复核已不允许人工核准（${rev.blocked_reason || '可能已过期或机器检查未通过'}），禁止重发原核准命令。`,
        canRetrySameCommand: false,
      };
    }
    if (uncertain.reviewAction === 'reverify' && (!rev.can_reverify || !rev.machine_passed)) {
      return {
        outcome: 'drifted',
        summary: `核对结果：当前复核已不允许补断言复验（${rev.blocked_reason || '机器检查未通过'}），禁止重发。`,
        canRetrySameCommand: false,
      };
    }
    return {
      outcome: 'still_pending',
      summary: `核对结果：冻结候选仍处于待人工复核（修订 r${latest.revision}，绑定摘要未变），原命令尚未落盘，可按原命令编号重试。`,
      canRetrySameCommand: true,
    };
  }

  const pending = latest.steer?.pending;
  const lastApplied = latest.steer?.last_applied;
  const expectedSteerId = uncertain.binding.steerId;

  if (uncertain.kind === 'cancel') {
    if (!pending || (expectedSteerId && pending.steer_id !== expectedSteerId)) {
      if (expectedSteerId && lastApplied?.steer_id === expectedSteerId) {
        return {
          outcome: 'applied_or_pending',
          summary: `核对结果：调整 ${expectedSteerId} 已先于撤回生效（当前修订 r${latest.revision}），无需重试撤回。`,
          canRetrySameCommand: false,
        };
      }
      return {
        outcome: 'canceled',
        summary: `核对结果：待生效调整已不在队列中（当前修订 r${latest.revision}），撤回已达成，无需重发。`,
        canRetrySameCommand: false,
      };
    }
    if (latest.revision === uncertain.binding.revision) {
      return {
        outcome: 'still_pending',
        summary: `核对结果：调整 ${pending.steer_id} 仍处于排队待生效（修订仍为 r${latest.revision}），可按原命令编号重试撤回。`,
        canRetrySameCommand: true,
      };
    }
    return {
      outcome: 'drifted',
      summary: `核对结果：任务修订已变更为 r${latest.revision}，请先刷新后再确认是否撤回。`,
      canRetrySameCommand: false,
    };
  }

  if (uncertain.kind === 'edit') {
    if (!pending || (expectedSteerId && pending.steer_id !== expectedSteerId)) {
      return {
        outcome: 'drifted',
        summary: `核对结果：原待生效调整 ${expectedSteerId ?? ''} 已结束或变更（当前修订 r${latest.revision}），不可再重放旧编辑。`,
        canRetrySameCommand: false,
      };
    }
    if (latest.revision > uncertain.binding.revision) {
      return {
        outcome: 'applied_or_pending',
        summary: `核对结果：待生效调整 ${pending.steer_id} 已更新至修订 r${latest.revision}（编辑次数 ${pending.edit_count ?? 0}），请确认内容无需重发。`,
        canRetrySameCommand: false,
      };
    }
    return {
      outcome: 'still_pending',
      summary: `核对结果：任务修订仍为 r${latest.revision}，原编辑尚未落盘，可按原命令编号安全重试。`,
      canRetrySameCommand: true,
    };
  }

  // kind === 'confirm'
  if (latest.revision > uncertain.binding.revision) {
    if (pending) {
      return {
        outcome: 'applied_or_pending',
        summary: `核对结果：调整已排队待生效（${pending.steer_id}，当前修订 r${latest.revision}），无需重发。`,
        canRetrySameCommand: false,
      };
    }
    if (lastApplied && (lastApplied.applied_revision ?? 0) >= latest.revision) {
      return {
        outcome: 'applied_or_pending',
        summary: `核对结果：调整已直接生效（${lastApplied.steer_id}，当前修订 r${latest.revision}），无需重发。`,
        canRetrySameCommand: false,
      };
    }
    return {
      outcome: 'drifted',
      summary: `核对结果：任务修订已从 r${uncertain.binding.revision} 前进到 r${latest.revision}，请先刷新预览核对后再决定。`,
      canRetrySameCommand: false,
    };
  }
  return {
    outcome: 'not_found',
    summary: `核对结果：任务修订仍为 r${latest.revision} 且未看到新增调整，可按原命令编号重试提交。`,
    canRetrySameCommand: true,
  };
}

export function summarizeCostImpact(cost?: TaskSteerCostImpactOut | null): {
  modelTransition: string;
  priceSummary: string;
  spentSummary: string;
  warnings: string[];
} {
  if (!cost) {
    return {
      modelTransition: '未知',
      priceSummary: '未知（后台未返回参考单价）',
      spentSummary: '未知',
      warnings: [],
    };
  }
  const current = cost.current_model || '未知';
  const target = cost.target_model || current;
  const modelTransition = current === target ? current : `${current} -> ${target}`;

  let priceSummary = '未知（无公开参考价，不按 0 计）';
  if (cost.pricing?.known) {
    const cur = cost.pricing.currency || '';
    const inRate = cost.pricing.input_rate ?? 0;
    const outRate = cost.pricing.output_rate ?? 0;
    priceSummary = `${cur} 输入 ${inRate} / 输出 ${outRate}${cost.pricing.source ? `（${cost.pricing.source}）` : ''}`;
  } else if (cost.unknown_reasons?.length) {
    priceSummary = `未知（${cost.unknown_reasons.join('；')}）`;
  }

  const spentSummary = cost.spent_by_currency?.length
    ? cost.spent_by_currency.map((item) => formatCurrencySummary(item).headline).join('；')
    : '暂无已计费参考用量';

  const warnings: string[] = [];
  if (cost.pricing_model_mismatch) {
    warnings.push(
      `目标模型（${target}）与计价参考模型（${cost.pricing_model || '未知'}）不一致，请谨慎核对参考费用。`,
    );
  }
  if (cost.notes?.length) {
    warnings.push(...cost.notes);
  }

  return { modelTransition, priceSummary, spentSummary, warnings };
}

export interface TaskSteerBudgetSummary {
  /** 后端是否返回了 budget 明细；false 时全部按未知展示，绝不按零处理。 */
  available: boolean;
  goalTime: string;
  goalTimeDetail: string;
  taskSpent: string;
  goalSpent: string;
  policy: string;
  remaining: string;
  unknownReasons: string[];
  pendingAlert: { summary: string; blocking: boolean; allowedActions: string[] } | null;
  requiresUserDecision: boolean;
  entryHint: string;
  notes: string[];
}

function dedupeTexts(items: Array<string | undefined>): string[] {
  const seen = new Set<string>();
  const out: string[] = [];
  for (const item of items) {
    const text = (item ?? '').trim();
    if (!text || seen.has(text)) continue;
    seen.add(text);
    out.push(text);
  }
  return out;
}

function spentByCurrency(rows?: TaskUsageCurrencyOut[]): string {
  if (!rows?.length) return '';
  return rows.map((row) => formatCurrencySummary(row).headline).join('；');
}

function remainingMoney(micros?: number, currency?: string): string {
  if (micros === undefined) return '未知';
  const cur = currency || '';
  if (micros < 0) return `已超 ${formatMicros(Math.abs(micros), cur)}`;
  return formatMicros(micros, cur);
}

function remainingTime(ms?: number): string {
  if (ms === undefined) return '未知';
  if (ms < 0) return `已超 ${formatDurationMs(Math.abs(ms))}`;
  return formatDurationMs(ms);
}

/**
 * 汇总 cost_impact.budget：目标累计时间、分币种参考用量、剩余阈值、待决定的预算提醒。
 * 金额只是公开参考单价的估算，不是账单；未知值保留原因，绝不按 0 处理。
 */
export function summarizeBudgetImpact(
  budget?: TaskSteerBudgetImpactOut | null,
): TaskSteerBudgetSummary {
  if (!budget) {
    return {
      available: false,
      goalTime: '未知（后台未返回预算明细，不按 0 计）',
      goalTimeDetail: '',
      taskSpent: '未知（后台未返回分币种用量，不按 0 计）',
      goalSpent: '',
      policy: '未知（后台未返回预算策略）',
      remaining: '未知',
      unknownReasons: [],
      pendingAlert: null,
      requiresUserDecision: false,
      entryHint: '',
      notes: [],
    };
  }

  const goal = budget.goal_usage;
  let goalTime = '未知（后台未返回累计时长，不按 0 计）';
  if (budget.cumulative_wall_ms && budget.cumulative_wall_ms > 0) {
    goalTime = formatDurationMs(budget.cumulative_wall_ms);
  } else if (goal?.wall_clock_ms && goal.wall_clock_ms > 0) {
    goalTime = formatDurationMs(goal.wall_clock_ms);
  }

  const detailParts: string[] = [];
  if (goal && (goal.task_count > 0 || goal.runs > 0)) {
    detailParts.push(`目标累计覆盖 ${goal.task_count} 个任务 / ${goal.runs} 次运行`);
    if (goal.tasks_omitted) detailParts.push(`另有 ${goal.tasks_omitted} 个任务未列出`);
  }
  if (goal?.unknown_phases) detailParts.push(`${goal.unknown_phases} 个阶段用量未知`);

  let policy = '未启用额外预算阈值';
  if (budget.policy_enabled) {
    const parts = ['已启用'];
    if (budget.currency) parts.push(`币种 ${budget.currency}`);
    if (budget.cost_limit_micros) {
      parts.push(`参考金额上限 ${formatMicros(budget.cost_limit_micros, budget.currency)}`);
    }
    if (budget.max_cumulative_ms) parts.push(`累计时限 ${formatDurationMs(budget.max_cumulative_ms)}`);
    if (budget.deadline) parts.push(`截止 ${budget.deadline}`);
    policy = parts.join(' · ');
  }

  const remainingParts: string[] = [];
  if (budget.remaining_micros !== undefined || budget.remaining_time_ms !== undefined) {
    remainingParts.push(`参考金额 ${remainingMoney(budget.remaining_micros, budget.currency)}`);
    remainingParts.push(`累计时间 ${remainingTime(budget.remaining_time_ms)}`);
  }
  const remaining =
    remainingParts.length > 0
      ? remainingParts.join(' · ')
      : budget.budget_unknown
        ? '未知（预算存在未知用量，不按 0 计）'
        : '未设置预算阈值（无剩余额度判定）';

  const unknownReasons = dedupeTexts([
    ...(budget.unknown_reasons ?? []),
    ...(goal?.unknown_reasons ?? []),
  ]);
  if (budget.budget_unknown) {
    unknownReasons.unshift('预算存在未知用量或未知价格，不能据此认定仍有余量；未知不按零元处理。');
  }

  let pendingAlert: TaskSteerBudgetSummary['pendingAlert'] = null;
  const alert = budget.pending_alert;
  if (alert) {
    const summaries = (alert.triggers ?? [])
      .map((trigger) => (trigger.summary || trigger.kind || '').trim())
      .filter(Boolean);
    pendingAlert = {
      summary:
        summaries.length > 0
          ? summaries.join('；')
          : alert.cumulative_wall_ms
            ? `累计时间已达 ${formatDurationMs(alert.cumulative_wall_ms)}`
            : '预算策略已触发',
      blocking: Boolean(alert.blocking),
      allowedActions: (alert.allowed_actions ?? []).map((action) => actionLabel(action)),
    };
  }

  const requiresUserDecision = Boolean(budget.requires_user_decision);
  const entryHint =
    requiresUserDecision || pendingAlert
      ? '关闭本对话框后，在任务页「预算提醒待处理」横幅点「查看并处理」，可选择 继续 / 调额 / 暂停 / 停止；本次调整不会代为决定。'
      : '';

  return {
    available: true,
    goalTime,
    goalTimeDetail: detailParts.join(' · '),
    taskSpent:
      spentByCurrency(budget.spent_by_currency) ||
      '未知（后台未返回分币种用量，不按 0 计）',
    goalSpent: goal ? spentByCurrency(goal.by_currency) || '未知（无分币种记录，不按 0 计）' : '',
    policy,
    remaining,
    unknownReasons,
    pendingAlert,
    requiresUserDecision,
    entryHint,
    notes: dedupeTexts(budget.notes ?? []),
  };
}

export function steerNextActionLabel(action?: string): string {
  switch (action) {
    case 'replan_dispatch':
      return '重规划派发（新运行）';
    case 'edit':
      return '修改待生效调整';
    case 'cancel':
      return '取消待生效调整';
    case 'dispatch':
      return '派发';
    default:
      return action || '';
  }
}

export function steerNextActionsLabel(actions?: string[]): string {
  return (actions ?? [])
    .map((action) => steerNextActionLabel(action).trim())
    .filter(Boolean)
    .join(' / ');
}

/** 暂存型重规划：确认只暂存，必须随后以 replan_dispatch 派发为新运行。 */
export function steerStagedDispatchSummary(preview?: TasksSteerPreviewOut | null): string {
  if (!preview?.timing.staged_for_replan_dispatch) return '';
  const followUp = preview.timing.follow_up_summary || preview.follow_up_summary || '';
  return (
    '确认后仅暂存待生效调整，不会自动恢复或派发；需随后以「重规划派发（新运行）」生效（非检查点恢复），或修改/取消。' +
    (followUp ? ` ${followUp}` : '')
  );
}
