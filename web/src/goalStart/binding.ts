import { CHAT_AGENT_REF_L3_MODEL } from '../api/chatL3';
import type {
  BoardGoal,
  GoalsPreviewManualOption,
  TaskProfileOut,
  WorkspaceIdentityOut,
} from '../api/types';
import { TedaWebClient, WebAPIError, isAuthExpiredError, normalizeProblemCode } from '../api/client';
import { cloneGoalAssertionForStart } from './assertionDisplay';
import type {
  ChatGoalAssertion,
  GoalStartBinding,
  GoalStartOwnershipMode,
  GoalStartSource,
  GoalsPreviewDetailedOut,
  GoalsPreviewExecutionDetailedOut,
  GoalsStartArgs,
  PendingUncertainGoalStart,
  TaskCombinationOut,
} from './types';

export const SUITE_CODING_ID = 'teda/coding';
export const SUITE_CUSTOMER_SERVICE_ID = 'teda/customer-service';

export function isCodingSuite(suiteId: string): boolean {
  return suiteId === SUITE_CODING_ID;
}

export function isCustomerServiceSuite(suiteId: string): boolean {
  return suiteId === SUITE_CUSTOMER_SERVICE_ID;
}

/** 保留兼容导出别名，严格匹配后端预置客服套件 teda/customer-service。 */
export function isPresalesSuite(suiteId: string): boolean {
  return isCustomerServiceSuite(suiteId);
}

/**
 * 只为编程套件构造本次提交的提议断言：必须是当前受控提议（source.kind === 'offer'），
 * 深拷贝并剥离界面临时字段；客服套件或已有目标/空白入口绝不携带断言。
 */
export function buildGoalStartPayloadAssertions(
  source: GoalStartSource | null,
  suiteId: string,
): ChatGoalAssertion[] | undefined {
  if (!isCodingSuite(suiteId) || source?.kind !== 'offer') return undefined;
  const assertions = source.offer.assertions ?? [];
  if (assertions.length === 0) return undefined;
  return assertions.map(cloneGoalAssertionForStart);
}

export function getGoalStartSourceKey(source: GoalStartSource | null): string | null {
  if (!source) {
    return null;
  }
  if (source.kind === 'offer') {
    return `offer:${source.scopeKey}:${source.offer.offer_id}`;
  }
  if (source.kind === 'scratch') {
    return source.draft
      ? JSON.stringify(['instruction', source.scopeKey, source.inputAgent, source.draft.objective])
      : `scratch:${source.scopeKey}`;
  }
  return `goal:${source.scopeKey}:${source.goal.id}`;
}

const pendingUncertainStore = new WeakMap<TedaWebClient, Map<string, PendingUncertainGoalStart>>();

function makeUncertainKey(backendInstanceId: string, sourceKey: string): string {
  return `${backendInstanceId}\u0000${sourceKey}`;
}

export function getPendingUncertainGoalStart(
  client: TedaWebClient,
  backendInstanceId: string,
  sourceKey: string,
): PendingUncertainGoalStart | null {
  const map = pendingUncertainStore.get(client);
  if (!map) return null;
  return map.get(makeUncertainKey(backendInstanceId, sourceKey)) ?? null;
}

export function savePendingUncertainGoalStart(
  client: TedaWebClient,
  record: PendingUncertainGoalStart,
): void {
  let map = pendingUncertainStore.get(client);
  if (!map) {
    map = new Map<string, PendingUncertainGoalStart>();
    pendingUncertainStore.set(client, map);
  }
  map.set(makeUncertainKey(record.backendInstanceId, record.sourceKey), record);
}

export function clearPendingUncertainGoalStart(
  client: TedaWebClient,
  backendInstanceId: string,
  sourceKey: string,
): void {
  const map = pendingUncertainStore.get(client);
  if (!map) return;
  map.delete(makeUncertainKey(backendInstanceId, sourceKey));
}

export function clearClientUncertainGoalStarts(client: TedaWebClient): void {
  pendingUncertainStore.delete(client);
}

export interface LiveGoalStartContext {
  backendInstanceId: string;
  workspaceId: string;
  configRevision?: string;
  scopeKey: string;
  liveOfferId?: string | null;
  liveGoal?: BoardGoal | null;
  ownershipMode?: GoalStartOwnershipMode | '';
}

export interface BindingValidationResult {
  valid: boolean;
  reason?: string;
}

export function validateGoalStartBinding(
  binding: GoalStartBinding | null,
  live: LiveGoalStartContext,
): BindingValidationResult {
  if (!binding) {
    return { valid: false, reason: '尚未完成受控预览，请重新预览后再确认。' };
  }
  if (!binding.backendInstanceId || binding.backendInstanceId !== live.backendInstanceId) {
    return { valid: false, reason: '后台实例已变更，当前任务确认已失效，请重新预览。' };
  }
  if (binding.workspaceId && live.workspaceId && binding.workspaceId !== live.workspaceId) {
    return { valid: false, reason: '工作空间身份已变更，当前任务确认已失效，请重新预览。' };
  }
  if (binding.configRevision && live.configRevision && binding.configRevision !== live.configRevision) {
    return { valid: false, reason: '受信配置修订已变更，当前任务确认已失效，请重新预览后再确认。' };
  }
  if (binding.scopeKey !== live.scopeKey) {
    return { valid: false, reason: '当前议题或目标已切换，原任务确认已失效，请关闭后重新发起。' };
  }
  if (binding.sourceKind === 'offer') {
    if (!binding.offerId || live.liveOfferId !== binding.offerId) {
      return {
        valid: false,
        reason: '原目标提议已因新对话轮次、取消或刷新失效，请以最新提议重新预览。',
      };
    }
  }
  if (binding.sourceKind === 'goal' || live.ownershipMode === 'existing_goal') {
    if (!live.liveGoal || live.liveGoal.id !== binding.goalId) {
      return { valid: false, reason: '原目标已切换或不存在，当前任务确认已失效。' };
    }
    if (binding.goalRevision !== undefined && live.liveGoal.revision !== binding.goalRevision) {
      return {
        valid: false,
        reason: `目标修订已由 r${binding.goalRevision} 变更为 r${live.liveGoal.revision}，请重新预览后再确认。`,
      };
    }
  }
  return { valid: true };
}

/**
 * 严格使用后台返回的合法「工程 + 独立验收器」组合，绝不在前端自行合成未登记组合。
 */
export function getExecutionCombinations(
  execution: GoalsPreviewExecutionDetailedOut | undefined,
): TaskCombinationOut[] {
  if (!execution || !Array.isArray(execution.combinations)) {
    return [];
  }
  return execution.combinations;
}

export function findSelectedCombination(
  execution: GoalsPreviewExecutionDetailedOut | undefined,
  workspaceRef: string,
  verifierRef: string,
): TaskCombinationOut | null {
  if (!workspaceRef || !verifierRef) {
    return null;
  }
  return (
    getExecutionCombinations(execution).find(
      (item) => item.workspace_ref === workspaceRef && item.verifier_ref === verifierRef,
    ) ?? null
  );
}

/** 一次可预填的唯一执行配置：工程、执行档位与独立验收器全部来自本次预览的后台登记。 */
export interface GoalStartExecutionPrefill {
  profileRef: string;
  profileLabel: string;
  workspaceRef: string;
  workspaceLabel: string;
  verifierRef: string;
  verifierLabel: string;
  workspaceId: string;
}

export interface GoalStartExecutionPrefillContext {
  /** 当前显式选中的套件；只有编程套件允许预填执行配置。 */
  suiteId?: string;
  /** 当前界面已核对的工作空间身份；与预览不一致时绝不跨工作空间推断。 */
  workspaceId?: string;
}

/**
 * 仅在本次 ui.goals.preview 返回唯一无歧义组合时给出可预填配置：
 * 唯一可用执行档位（排除 L3 顾问）、唯一已登记「工程 + 独立验收器」组合，
 * 且该工程与验收器互相登记、与当前工作空间关联一致。任一条件不满足即返回 null，
 * 由用户显式选择；绝不把默认顾问当作执行器，也不跨工程/跨工作空间推断。
 */
export function deriveUniqueExecutionPrefill(
  preview: GoalsPreviewDetailedOut | null | undefined,
  context: GoalStartExecutionPrefillContext = {},
): GoalStartExecutionPrefill | null {
  const execution = preview?.execution;
  if (!preview || !execution?.available) {
    return null;
  }
  if (context.suiteId && !isCodingSuite(context.suiteId)) {
    return null;
  }
  const workspace = preview.workspace;
  if (!workspace?.workspace_id || workspace.status === 'ambiguous_legacy') {
    return null;
  }
  if (context.workspaceId && workspace.workspace_id !== context.workspaceId) {
    return null;
  }

  const profiles = (execution.profiles ?? []).filter(
    (item) =>
      item.available &&
      item.ref !== CHAT_AGENT_REF_L3_MODEL &&
      item.agent !== CHAT_AGENT_REF_L3_MODEL,
  );
  if (profiles.length !== 1) {
    return null;
  }
  const combinations = getExecutionCombinations(execution);
  if (combinations.length !== 1) {
    return null;
  }
  const combination = combinations[0];
  const registeredWorkspace = (execution.workspaces ?? []).find(
    (item) => item.ref === combination.workspace_ref,
  );
  if (!registeredWorkspace) {
    return null;
  }
  if (
    registeredWorkspace.verifier_refs?.length &&
    !registeredWorkspace.verifier_refs.includes(combination.verifier_ref)
  ) {
    return null;
  }
  const verifier = (execution.verifiers ?? []).find(
    (item) => item.ref === combination.verifier_ref,
  );
  if (!verifier) {
    return null;
  }
  if (
    verifier.workspace_refs?.length &&
    !verifier.workspace_refs.includes(combination.workspace_ref)
  ) {
    return null;
  }
  if (verifier.digest && combination.verifier_digest && verifier.digest !== combination.verifier_digest) {
    return null;
  }

  return {
    profileRef: profiles[0].ref,
    profileLabel: profiles[0].label,
    workspaceRef: combination.workspace_ref,
    workspaceLabel: combination.workspace_label || registeredWorkspace.label || combination.workspace_ref,
    verifierRef: combination.verifier_ref,
    verifierLabel: combination.verifier_label || verifier.label || combination.verifier_ref,
    workspaceId: workspace.workspace_id,
  };
}

/** 预填提示必须写明已带入的三项、唯一性依据与“仍需重新确认”，不冒充用户已授权。 */
export function formatGoalStartExecutionPrefillNotice(
  prefill: GoalStartExecutionPrefill,
  workspace?: WorkspaceIdentityOut,
): string {
  const workspaceLabel = workspace?.label ? `${workspace.label}（${workspace.workspace_id}）` : workspace?.workspace_id;
  return [
    '已带入本次预览核验出的唯一执行配置（仅预填，确认执行后才提交）：',
    `工程「${prefill.workspaceLabel}（${prefill.workspaceRef}）」· 执行档位「${prefill.profileLabel}」· 验收器「${prefill.verifierLabel}（${prefill.verifierRef}）」。`,
    `依据：ui.goals.preview 返回的唯一可用执行档位与唯一已登记「工程 + 独立验收器」组合${workspaceLabel ? `，并与当前工作空间「${workspaceLabel}」关联一致` : ''}。`,
    '请核对下方本次允许写入与检查范围及验收检查项，并重新勾选确认；可修改或清除。',
  ].join('');
}

/** 与后端 Go time.Duration(int64 纳秒) 可安全表示的最大整秒数一致，防止溢出。 */
export const MAX_GOAL_START_DEADLINE_SECONDS = 9223372036n;

export interface ParsedGoalStartDeadline {
  value: number;
  error: string;
}

export function parseGoalStartDeadlineSeconds(
  raw: string,
  maxDeadlineSeconds?: number,
): ParsedGoalStartDeadline {
  const trimmed = raw.trim();
  if (trimmed === '') {
    return { value: 0, error: '' };
  }
  if (!/^\d+$/.test(trimmed)) {
    return {
      value: 0,
      error: '执行时限只能是非负整数秒（留空或 0 表示不设时限）。',
    };
  }
  let parsed: bigint;
  try {
    parsed = BigInt(trimmed);
  } catch {
    return { value: 0, error: '执行时限超出可表示的时长上限。' };
  }
  if (parsed > MAX_GOAL_START_DEADLINE_SECONDS) {
    return { value: 0, error: '执行时限超出可表示的时长上限。' };
  }
  const value = Number(parsed);
  const limit =
    typeof maxDeadlineSeconds === 'number' && Number.isFinite(maxDeadlineSeconds) && maxDeadlineSeconds > 0
      ? Math.floor(maxDeadlineSeconds)
      : 0;
  if (limit > 0 && value > limit) {
    return { value: 0, error: `执行时限超过后台显式上限 ${limit} 秒。` };
  }
  return { value, error: '' };
}

export interface GoalStartSubmitCheckInput {
  bindingValidation: BindingValidationResult;
  preview: GoalsPreviewDetailedOut | null;
  previewLoading: boolean;
  submitting: boolean;
  explicitConfirmed: boolean;
  ownershipMode: GoalStartOwnershipMode | '';
  topicId: string;
  topicTitle: string;
  goalId: string;
  goalRevision: number;
  hasPendingQuestion?: boolean;
  selectedSuite: GoalsPreviewManualOption | null;
  selectedProfile: TaskProfileOut | null;
  workspaceRef: string;
  verifierRef: string;
  deadlineError?: string;
}

export interface GoalStartSubmitCheckResult {
  canSubmit: boolean;
  blockReason?: string;
}

export function evaluateGoalStartSubmittable(
  input: GoalStartSubmitCheckInput,
): GoalStartSubmitCheckResult {
  if (input.submitting) {
    return { canSubmit: false, blockReason: '正在提交执行请求，请勿重复点击。' };
  }
  if (input.previewLoading || !input.preview) {
    return { canSubmit: false, blockReason: '尚未获取最新任务预览。' };
  }
  if (!input.bindingValidation.valid) {
    return { canSubmit: false, blockReason: input.bindingValidation.reason };
  }
  if (!input.ownershipMode) {
    return {
      canSubmit: false,
      blockReason: '请先显式选择目标归属方式（在已有议题下新建目标，或新建议题并新建目标）。',
    };
  }
  if (input.ownershipMode === 'existing_goal') {
    if (!input.goalId || input.goalRevision <= 0) {
      return { canSubmit: false, blockReason: '缺少有效的已有目标编号或修订，无法关联已有目标。' };
    }
    if (input.hasPendingQuestion) {
      return { canSubmit: false, blockReason: '目标存在待答复问题，请先答复后再确认执行。' };
    }
  } else if (input.ownershipMode === 'existing_topic') {
    if (!input.topicId.trim()) {
      return { canSubmit: false, blockReason: '请选择要归属的已有议题。' };
    }
  } else if (input.ownershipMode === 'new_topic') {
    if (!input.topicTitle.trim()) {
      return { canSubmit: false, blockReason: '请填写新建议题标题。' };
    }
  }

  if (!input.selectedSuite) {
    return { canSubmit: false, blockReason: '请先显式选择一个预置套件。' };
  }
  if (input.selectedSuite.status !== 'ready') {
    return {
      canSubmit: false,
      blockReason: `当前套件状态为「${input.selectedSuite.status_label || input.selectedSuite.status}」：${input.selectedSuite.reason || '条件未满足，无法执行。'}`,
    };
  }

  if (isCodingSuite(input.selectedSuite.suite_id)) {
    const exec = input.preview.execution;
    if (!exec || !exec.available) {
      return {
        canSubmit: false,
        blockReason: exec?.reason || '当前编程执行环境尚未就绪，缺少必要配置，无法执行。',
      };
    }
    const combinations = getExecutionCombinations(exec);
    if (combinations.length === 0) {
      return {
        canSubmit: false,
        blockReason: '当前后台没有已登记允许的工程与独立验收器组合，无法执行。',
      };
    }
    if (!input.selectedProfile) {
      return { canSubmit: false, blockReason: '请显式选择一个可用的执行档位。' };
    }
    if (!input.selectedProfile.available) {
      return {
        canSubmit: false,
        blockReason: `所选执行档位不可用：${input.selectedProfile.unavailable_reason || '未通过后台可用性核验。'}`,
      };
    }
    if (!input.workspaceRef) {
      return { canSubmit: false, blockReason: '请显式选择一个已登记工程。' };
    }
    if (!input.verifierRef) {
      return { canSubmit: false, blockReason: '请显式选择一个独立验收器。' };
    }
    const combo = findSelectedCombination(exec, input.workspaceRef, input.verifierRef);
    if (!combo) {
      return { canSubmit: false, blockReason: '所选工程与验收器组合未获后台登记允许。' };
    }
    if (input.deadlineError) {
      return { canSubmit: false, blockReason: input.deadlineError };
    }
  }

  if (!input.explicitConfirmed) {
    return { canSubmit: false, blockReason: '请先勾选确认本次执行范围。' };
  }

  return { canSubmit: true };
}

export function buildGoalStartSignature(args: Omit<GoalsStartArgs, 'command_id'>): string {
  return JSON.stringify({
    inst: args.expected_backend_instance_id,
    ws: args.expected_workspace_id ?? '',
    cfg: args.expected_config_revision ?? '',
    topic_id: args.topic_id ?? '',
    topic_title: args.topic_title ?? '',
    topic_summary: args.topic_summary ?? '',
    goal_id: args.goal_id ?? '',
    goal_rev: args.expected_goal_revision ?? 0,
    plan_digest: args.confirmed_plan_digest ?? '',
    draft: args.draft,
    ...(args.presales ? { presales: args.presales } : {}),
    suite_id: args.suite_id,
    suite_revision: args.suite_revision,
    dimensions: args.dimensions ?? null,
    // 断言是本次命令的一部分：换断言即换命令，绝不复用旧 command_id。
    assertions: args.assertions ?? [],
    profile_ref: args.profile_ref ?? '',
    workspace_ref: args.workspace_ref ?? '',
    verifier_ref: args.verifier_ref ?? '',
    read_refs: [...(args.read_refs ?? [])].sort(),
    deadline_seconds: args.deadline_seconds ?? 0,
    budget_policy: args.budget_policy ?? null,
  });
}

const DEFINITIVE_GOAL_START_REJECTION_CODES = new Set([
  'busy',
  'invalidargument',
  'versionunsupported',
  'unknownfunction',
  'unauthenticated',
  'sessionexpired',
  'csrfinvalid',
  'accessdenied',
  'capabilityunavailable',
  'consentrequired',
  'notfound',
  'evidenceunavailable',
  'conflict',
  'revisionmismatch',
  'invalidstate',
  'backendchanged',
  'registrationchanged',
  'cursorstale',
  'snapshotexpired',
  'planstale',
  'planmismatch',
  'modelrejected',
  'budgetexceeded',
]);

/**
 * 判断后台是否返回了明确的零副作用拒绝（例如 409 Busy、参数/修订/状态/权限拒绝）。
 * 尽管 Busy 在协议上标注 retryable=true，但它明确表示后台未创建目标也未启动新任务，绝非“丢回执”。
 */
export function isDefinitiveGoalStartRejection(err: unknown): boolean {
  if (!(err instanceof WebAPIError)) {
    return false;
  }
  if (isAuthExpiredError(err)) {
    return true;
  }
  const code = normalizeProblemCode(err.code);
  if (DEFINITIVE_GOAL_START_REJECTION_CODES.has(code)) {
    return true;
  }
  // 4xx（除 408 请求超时、499 传输中断）均为确定性业务/协议拒绝
  if (err.status >= 400 && err.status < 500 && err.status !== 408 && err.status !== 499) {
    return true;
  }
  return false;
}

export function isUncertainStartError(err: unknown): boolean {
  if (err instanceof WebAPIError) {
    if (isDefinitiveGoalStartRejection(err)) {
      return false;
    }
    if (err.status >= 500 || err.status === 408 || err.status === 499 || err.status === 0) {
      return true;
    }
    const code = normalizeProblemCode(err.code);
    if (
      code === 'timeout' ||
      code === 'unavailable' ||
      code === 'dependencyunavailable' ||
      code === 'networkerror' ||
      code === 'canceled'
    ) {
      return true;
    }
    return Boolean(err.retryable);
  }
  if (err instanceof Error) {
    if (err.name === 'AbortError') return false;
    return true;
  }
  return false;
}
