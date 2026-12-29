import type {
  BoardDelivery,
  BoardGoal,
  BoardOption,
  BoardQuestion,
  BoardScoreSpec,
  BoardSecretMeta,
  PresalesDemandOut,
} from '../api/types';

import { describeMissing } from '../presalesWorkflow/presalesWorkflowUtils';

export const PRESALES_CUSTOMER_SERVICE_SUITE_ID = 'teda/customer-service';

export type QuestionKind = 'single' | 'multi' | 'text' | 'score' | 'secret' | string;

export interface QuestionBinding {
  instanceId: string;
  workspaceId?: string;
  suiteId?: string;
  suiteRevision?: string;
  presalesDemand?: PresalesDemandOut | null;
  presalesDemandFingerprint?: string;
  continuePresales?: boolean;
  goalId: string;
  goalTitle: string;
  goalObjective: string;
  goalRevision: number;
  goalSpecRevision: number;
  questionId: string;
  questionRevision: number;
  kind: QuestionKind;
  kindLabel: string;
  prompt: string;
  purpose: string;
  expiresAt: string;
  displayedOptions: BoardOption[];
  allowCustom: boolean;
  allowEmpty: boolean;
  minSelect: number;
  maxSelect: number;
  minLength: number;
  maxLength: number;
  score: BoardScoreSpec | null;
  secret: BoardSecretMeta | null;
}

export interface QuestionLiveValidation {
  state: 'active' | 'handled' | 'expired' | 'stale' | 'instance_changed';
  reason: string;
}

export interface QuestionAnswerDraft {
  selectedIds: string[];
  useCustom: boolean;
  customText: string;
  text: string;
  scoreInput: string;
  scoreSkipped: boolean;
  scoreComment: string;
}

export interface QuestionAnswerPayload {
  selected_ids?: string[];
  use_custom?: boolean;
  custom_text?: string;
  text?: string;
  skipped?: boolean;
  score_value?: number;
  score_comment?: string;
}

export interface QuestionValidationResult {
  ready: boolean;
  error: string;
  payload?: QuestionAnswerPayload;
  summaryLabel?: string;
}

export interface UncertainQuestionCommand {
  commandId: string;
  action: 'answer_question' | 'cancel_question';
  summaryLabel: string;
  binding: QuestionBinding;
  answerPayload?: QuestionAnswerPayload;
  cancelReason?: string;
  reason: string;
  verifiedAt?: string;
  verifiedStillPending?: boolean;
  verifiedSummary?: string;
}

export const EMPTY_QUESTION_DRAFT: QuestionAnswerDraft = {
  selectedIds: [],
  useCustom: false,
  customText: '',
  text: '',
  scoreInput: '',
  scoreSkipped: false,
  scoreComment: '',
};

export function runeCount(text: string): number {
  return Array.from(text).length;
}

export function isQuestionExpiredAt(expiresAt: string | undefined, nowMs = Date.now()): boolean {
  if (!expiresAt) return false;
  const parsed = Date.parse(expiresAt);
  if (Number.isNaN(parsed)) return false;
  return parsed <= nowMs;
}

export function formatQuestionKindLabel(kind: string, kindLabel?: string): string {
  if (kindLabel && kindLabel.trim()) return kindLabel.trim();
  switch (kind) {
    case 'single':
      return '单选';
    case 'multi':
      return '多选';
    case 'text':
      return '自填';
    case 'score':
      return '评分';
    case 'secret':
      return '凭据（仅宿主）';
    default:
      return kind || '待答问题';
  }
}

export function formatSecretKindLabel(kind?: string): string {
  switch ((kind ?? '').trim().toLowerCase()) {
    case 'passwd':
    case 'password':
      return '密码';
    case 'auth-key':
    case 'auth_key':
    case 'api_key':
    case 'token':
      return '访问密钥';
    default:
      return kind || '受保护凭据';
  }
}

export function isSecretDeliveryUncertain(
  question?: Pick<BoardQuestion, 'kind' | 'secret'> | null,
): boolean {
  if (!question) return false;
  return (
    String(question.kind ?? '').trim().toLowerCase() === 'secret' &&
    String(question.secret?.delivery_state ?? '').trim().toLowerCase() === 'uncertain'
  );
}

export function isClosedOrPausedGoalStatus(status?: string): boolean {
  switch ((status ?? '').trim().toLowerCase()) {
    case 'paused':
    case 'canceled':
    case 'cancelled':
    case 'completed':
    case 'closed':
      return true;
    default:
      return false;
  }
}

export function clonePresalesDemand(
  demand: PresalesDemandOut | null | undefined,
): PresalesDemandOut | null {
  if (!demand) return null;
  return {
    ...demand,
    fit: demand.fit ? {
      ...demand.fit,
      styles: demand.fit.styles?.slice(),
      fallback_colors: demand.fit.fallback_colors?.slice(),
    } : undefined,
    preferences: demand.preferences ? [...demand.preferences] : undefined,
    constraints: demand.constraints ? [...demand.constraints] : undefined,
    missing: demand.missing ? [...demand.missing] : undefined,
  };
}

export function fingerprintPresalesDemand(
  demand: PresalesDemandOut | null | undefined,
): string {
  if (!demand) return '';
  const fit = demand.fit;
  return JSON.stringify({
    ...(fit ? { fit: {
      styles: fit.styles ?? [],
      chest_cm: fit.chest_cm ?? 0,
      waist_cm: fit.waist_cm ?? 0,
      primary_color: fit.primary_color ?? '',
      fallback_colors: fit.fallback_colors ?? [],
      quantity: fit.quantity ?? 0,
      each_style_quantity: fit.each_style_quantity ?? 0,
      asked_size: fit.asked_size ?? '',
    } } : {}),
    operation: (demand.operation ?? '').trim(),
    requested_store: (demand.requested_store ?? '').trim(),
    currency: (demand.currency ?? '').trim(),
    budget_fen: demand.budget_fen ?? null,
    limit: demand.limit ?? 0,
    occasion: (demand.occasion ?? '').trim(),
    preferences: demand.preferences ?? [],
    constraints: demand.constraints ?? [],
    missing: demand.missing ?? [],
  });
}

/**
 * 严格判定当前待答问题是否属于受信客服套件的可原地续跑澄清题：
 * - 目标必须绑定女装售前客服套件且处于活跃状态；
 * - 题型仅限 single / multi / text，且不含评分量表或凭据元信息；
 * - 评分题、凭据题、取消操作以及非售前目标绝不触发 continue_presales。
 */
export function isTrustedPresalesClarifyQuestion(
  goal: BoardGoal | null | undefined,
  question: BoardQuestion | null | undefined,
): boolean {
  if (!goal || !question) return false;
  if ((goal.suite?.suite_id ?? '').trim() !== PRESALES_CUSTOMER_SERVICE_SUITE_ID) {
    return false;
  }
  if (isClosedOrPausedGoalStatus(goal.status)) {
    return false;
  }
  if (question.goal_id && question.goal_id !== goal.id) {
    return false;
  }
  const status = (question.status ?? '').trim().toLowerCase();
  if (status && status !== 'pending') {
    return false;
  }
  if (question.score || question.secret) {
    return false;
  }
  const kind = (question.kind ?? '').trim().toLowerCase();
  return kind === 'single' || kind === 'multi' || kind === 'text';
}

export function formatPresalesConfirmedConditionsSummary(
  demand: PresalesDemandOut | null | undefined,
): string[] {
  if (!demand) return [];
  const items: string[] = [];
  const fit = demand.fit;
  if (fit?.styles?.length) items.push(`款号：${fit.styles.join('、')}`);
  if (fit?.primary_color) items.push(`首选颜色：${fit.primary_color}`);
  if (fit?.fallback_colors?.length) items.push(`首选缺货时可换：${fit.fallback_colors.join('、')}`);
  if (fit?.quantity) items.push(`${(fit.styles?.length ?? 0) > 1 ? "购买总件数" : "购买件数"}：${fit.quantity} 件`);
  if (fit?.each_style_quantity) items.push(`每款件数：${fit.each_style_quantity} 件`);
  if (fit?.chest_cm) items.push(`净胸围：${fit.chest_cm} 厘米`);
  if (fit?.waist_cm) items.push(`净腰围：${fit.waist_cm} 厘米`);
  if (fit?.asked_size) items.push(`点名询问尺码：${fit.asked_size}`);
  if (demand.requested_store) items.push(`顾客指定店铺：${demand.requested_store}`);
  if (typeof demand.budget_fen === 'number' && demand.budget_fen > 0) {
    const yuan = (demand.budget_fen / 100).toFixed(demand.budget_fen % 100 === 0 ? 0 : 2);
    const cur = (demand.currency ?? '').trim();
    items.push(`单件预算：≤ ${yuan}${cur ? ` ${cur}` : ' 元'}`);
  }
  if (demand.currency?.trim()) {
    items.push(`币种：${demand.currency.trim()}`);
  }
  if (typeof demand.limit === 'number' && demand.limit > 0) {
    items.push(`款数：${demand.limit} 款`);
  }
  if (demand.occasion?.trim()) {
    items.push(`场合：${demand.occasion.trim()}`);
  }
  if (demand.preferences?.length) {
    items.push(`偏好：${demand.preferences.join('、')}`);
  }
  if (demand.constraints?.length) {
    items.push(`硬性条件：${demand.constraints.join('、')}`);
  }
  if (demand.missing?.length) {
    const labels = describeMissing(demand.missing);
    items.push(`尚缺必要条件：${labels.join('、')}`);
  }
  return items;
}

export function createQuestionBinding(
  instanceId: string,
  goal: BoardGoal,
  question: BoardQuestion,
  workspaceId = '',
): QuestionBinding {
  const presalesDemand = clonePresalesDemand(goal.presales_demand);
  return {
    instanceId,
    workspaceId: workspaceId.trim(),
    suiteId: (goal.suite?.suite_id ?? '').trim(),
    suiteRevision: (goal.suite?.suite_revision ?? '').trim(),
    presalesDemand,
    presalesDemandFingerprint: fingerprintPresalesDemand(presalesDemand),
    continuePresales: isTrustedPresalesClarifyQuestion(goal, question),
    goalId: goal.id,
    goalTitle: goal.title,
    goalObjective: goal.objective ?? '',
    goalRevision: goal.revision,
    goalSpecRevision: goal.spec_revision,
    questionId: question.id,
    questionRevision: question.question_revision,
    kind: question.kind,
    kindLabel: formatQuestionKindLabel(question.kind, question.kind_label),
    prompt: question.prompt,
    purpose: question.purpose ?? '',
    expiresAt: question.expires_at ?? '',
    displayedOptions: (question.options ?? []).map((o) => ({ ...o })),
    allowCustom: Boolean(question.allow_custom),
    allowEmpty: Boolean(question.allow_empty),
    minSelect: question.min_select ?? 0,
    maxSelect: question.max_select ?? 0,
    minLength: question.min_length ?? 0,
    maxLength: question.max_length ?? 0,
    score: question.score ? { ...question.score, labels: question.score.labels ? { ...question.score.labels } : undefined } : null,
    secret: question.secret ? { ...question.secret } : null,
  };
}

export function validateQuestionBindingAgainstLive(
  binding: QuestionBinding,
  liveInstanceId: string,
  liveGoal: BoardGoal | null,
  nowMs = Date.now(),
  liveWorkspaceId = '',
): QuestionLiveValidation {
  if (liveInstanceId && binding.instanceId && liveInstanceId !== binding.instanceId) {
    return {
      state: 'instance_changed',
      reason: '后台实例已更换，禁止提交原实例的待答内容。',
    };
  }

  const trimmedLiveWS = liveWorkspaceId.trim();
  if (trimmedLiveWS && binding.workspaceId && trimmedLiveWS !== binding.workspaceId) {
    return {
      state: 'instance_changed',
      reason: '所属工作区已更换，禁止向原工作区提交待答内容。',
    };
  }

  if (!liveGoal || liveGoal.id !== binding.goalId) {
    return {
      state: 'handled',
      reason: '所属目标已不存在或已切换，待答窗口已关闭。',
    };
  }

  if (isClosedOrPausedGoalStatus(liveGoal.status)) {
    return {
      state: 'stale',
      reason: `目标状态已变为「${liveGoal.status_label || liveGoal.status}」，当前不允许作答。`,
    };
  }

  const liveQ = liveGoal.pending_question;
  if (!liveQ) {
    return {
      state: 'handled',
      reason: '该待答问题已由其他端处理或已关闭。',
    };
  }
  if (liveQ.id !== binding.questionId) {
    return {
      state: 'handled',
      reason: `原待答问题已关闭，同一目标已进入新一轮「${formatQuestionKindLabel(liveQ.kind, liveQ.kind_label)}」待答。`,
    };
  }

  if (
    liveGoal.revision !== binding.goalRevision ||
    liveGoal.spec_revision !== binding.goalSpecRevision ||
    liveQ.question_revision !== binding.questionRevision
  ) {
    return {
      state: 'stale',
      reason: `目标或问题修订已更新（目标 r${liveGoal.revision} / 问题修订 ${liveQ.question_revision}），请关闭后核对最新问题。`,
    };
  }

  const liveSuiteId = (liveGoal.suite?.suite_id ?? '').trim();
  const liveSuiteRev = (liveGoal.suite?.suite_revision ?? '').trim();
  if (
    binding.suiteId !== undefined &&
    (liveSuiteId !== binding.suiteId || liveSuiteRev !== (binding.suiteRevision ?? ''))
  ) {
    return {
      state: 'stale',
      reason: '目标绑定的套件已变化，请关闭后重新核对。',
    };
  }

  if (
    binding.continuePresales &&
    fingerprintPresalesDemand(liveGoal.presales_demand) !== (binding.presalesDemandFingerprint ?? '')
  ) {
    return {
      state: 'stale',
      reason: '目标已确认的售前条件已变化，请关闭后重新核对再作答。',
    };
  }

  const liveOptionIds = (liveQ.options ?? []).map((o) => o.id);
  const boundOptionIds = binding.displayedOptions.map((o) => o.id);
  if (
    liveQ.kind !== binding.kind ||
    liveOptionIds.length !== boundOptionIds.length ||
    liveOptionIds.some((id, idx) => id !== boundOptionIds[idx])
  ) {
    return {
      state: 'stale',
      reason: '问题题型或候选项已变化，请关闭后重新核对。',
    };
  }

  if (isQuestionExpiredAt(liveQ.expires_at ?? binding.expiresAt, nowMs)) {
    return {
      state: 'expired',
      reason: '该待答问题已过期，已禁止提交答复；请刷新目标或关闭此窗口。',
    };
  }

  return { state: 'active', reason: '' };
}

export function resolveReferencedDelivery(
  goal: BoardGoal | null,
  binding: QuestionBinding,
): BoardDelivery | null {
  if (!goal?.deliveries?.length) return null;
  const spec = binding.score;
  if (!spec || (!spec.delivery_id && !spec.delivery_version)) {
    return goal.deliveries[goal.deliveries.length - 1] ?? null;
  }
  return (
    goal.deliveries.find((d) => {
      if (spec.delivery_id && d.id !== spec.delivery_id) return false;
      if (spec.delivery_version && d.version !== spec.delivery_version) return false;
      return true;
    }) ?? null
  );
}

export function buildScorePresets(spec: BoardScoreSpec | null): Array<{ value: number; label: string }> {
  if (!spec || spec.max <= spec.min) return [];
  const step = spec.step > 0 ? spec.step : 1;
  const rawCount = (spec.max - spec.min) / step;
  if (!Number.isFinite(rawCount) || rawCount < 1 || rawCount > 10) {
    return [];
  }
  const steps = Math.round(rawCount);
  if (Math.abs(rawCount - steps) > 1e-6) {
    return [];
  }
  const list: Array<{ value: number; label: string }> = [];
  for (let i = 0; i <= steps; i += 1) {
    const v = Number((spec.min + i * step).toFixed(6));
    const key = String(v);
    const desc = spec.labels?.[key] ?? '';
    list.push({ value: v, label: desc ? `${key} · ${desc}` : key });
  }
  return list;
}

export function toggleMultiSelection(
  options: BoardOption[],
  currentSelected: string[],
  currentUseCustom: boolean,
  targetId: string,
): { selectedIds: string[]; useCustom: boolean } {
  const optMap = new Map(options.map((o) => [o.id, o]));
  const target = optMap.get(targetId);
  if (!target) {
    return { selectedIds: currentSelected, useCustom: currentUseCustom };
  }

  const exists = currentSelected.includes(targetId);
  if (exists) {
    return {
      selectedIds: currentSelected.filter((id) => id !== targetId),
      useCustom: currentUseCustom,
    };
  }

  if (target.exclusive) {
    return {
      selectedIds: [targetId],
      useCustom: false,
    };
  }

  const nextSelected = currentSelected.filter((id) => !optMap.get(id)?.exclusive);
  nextSelected.push(targetId);
  return {
    selectedIds: nextSelected,
    useCustom: currentUseCustom,
  };
}

export function toggleMultiCustomSelection(
  options: BoardOption[],
  currentSelected: string[],
  nextUseCustom: boolean,
): { selectedIds: string[]; useCustom: boolean } {
  if (!nextUseCustom) {
    return { selectedIds: currentSelected, useCustom: false };
  }
  const optMap = new Map(options.map((o) => [o.id, o]));
  return {
    selectedIds: currentSelected.filter((id) => !optMap.get(id)?.exclusive),
    useCustom: true,
  };
}

function validateTextBounds(
  value: string,
  allowEmpty: boolean,
  minLength: number,
  maxLength: number,
): string {
  if (value.trim() === '' && !allowEmpty) {
    return '内容不能为空。';
  }
  const len = runeCount(value);
  if (minLength > 0 && len < minLength) {
    return `至少需要输入 ${minLength} 个字符（当前 ${len} 个）。`;
  }
  if (maxLength > 0 && len > maxLength) {
    return `不能超过 ${maxLength} 个字符（当前 ${len} 个）。`;
  }
  return '';
}

export function validateQuestionDraft(
  binding: QuestionBinding,
  draft: QuestionAnswerDraft,
): QuestionValidationResult {
  if (binding.kind === 'secret') {
    return {
      ready: false,
      error: '网页受限通道不接收密码或密钥，请在本机受信宿主终端完成。',
    };
  }

  if (binding.kind === 'single') {
    const optMap = new Map(binding.displayedOptions.map((o) => [o.id, o]));
    if (draft.useCustom) {
      if (!binding.allowCustom) {
        return { ready: false, error: '当前问题不支持自填选项。' };
      }
      if (draft.customText.trim() === '') {
        return { ready: false, error: '' };
      }
      const err = validateTextBounds(draft.customText, false, binding.minLength, binding.maxLength);
      if (err) {
        return { ready: false, error: err };
      }
      return {
        ready: true,
        error: '',
        payload: {
          use_custom: true,
          custom_text: draft.customText,
        },
        summaryLabel: `其他（自填）：${draft.customText.trim().slice(0, 24)}`,
      };
    }

    if (draft.selectedIds.length === 0) {
      return { ready: false, error: '' };
    }
    const chosenId = draft.selectedIds[0];
    const chosen = optMap.get(chosenId);
    if (!chosen || draft.selectedIds.length !== 1) {
      return { ready: false, error: '请选择一个已展示的合法选项。' };
    }
    return {
      ready: true,
      error: '',
      payload: {
        selected_ids: [chosen.id],
      },
      summaryLabel: chosen.label,
    };
  }

  if (binding.kind === 'multi') {
    const optMap = new Map(binding.displayedOptions.map((o) => [o.id, o]));
    const dedupIds: string[] = [];
    let hasExclusive = false;
    for (const id of draft.selectedIds) {
      const opt = optMap.get(id);
      if (!opt) {
        return { ready: false, error: '包含未展示或无效选项，请重新选择。' };
      }
      if (!dedupIds.includes(id)) {
        dedupIds.push(id);
        if (opt.exclusive) hasExclusive = true;
      }
    }

    if (draft.useCustom && !binding.allowCustom) {
      return { ready: false, error: '当前问题不支持自填补充项。' };
    }

    const total = dedupIds.length + (draft.useCustom ? 1 : 0);
    const minSel = binding.minSelect > 0 ? binding.minSelect : binding.allowEmpty ? 0 : 1;
    const maxSel = binding.maxSelect;

    if (total === 0 && !binding.allowEmpty) {
      return { ready: false, error: '' };
    }
    if (hasExclusive && total > 1) {
      return { ready: false, error: '互斥选项不能与其他选项或自填内容同时选择。' };
    }
    if (total < minSel) {
      return { ready: false, error: `至少需要选择 ${minSel} 项（当前已选 ${total} 项）。` };
    }
    if (maxSel > 0 && total > maxSel) {
      return { ready: false, error: `最多只能选择 ${maxSel} 项（当前已选 ${total} 项）。` };
    }

    if (draft.useCustom) {
      if (draft.customText.trim() === '') {
        return { ready: false, error: '已勾选“其他（自填）”，请填写具体内容。' };
      }
      const err = validateTextBounds(draft.customText, false, binding.minLength, binding.maxLength);
      if (err) {
        return { ready: false, error: err };
      }
    }

    const labels = dedupIds.map((id) => optMap.get(id)?.label ?? id);
    if (draft.useCustom) labels.push(`其他：${draft.customText.trim().slice(0, 16)}`);

    const payload: QuestionAnswerPayload = {
      selected_ids: dedupIds,
    };
    if (draft.useCustom) {
      payload.use_custom = true;
      payload.custom_text = draft.customText;
    }

    return {
      ready: true,
      error: '',
      payload,
      summaryLabel: labels.join('、') || '空选择',
    };
  }

  if (binding.kind === 'text') {
    if (draft.text.trim() === '' && !binding.allowEmpty) {
      return { ready: false, error: '' };
    }
    const err = validateTextBounds(draft.text, binding.allowEmpty, binding.minLength, binding.maxLength);
    if (err) {
      return { ready: false, error: err };
    }
    return {
      ready: true,
      error: '',
      payload: {
        text: draft.text,
      },
      summaryLabel: draft.text.trim() ? `文本答复（${runeCount(draft.text)} 字）` : '空答复',
    };
  }

  if (binding.kind === 'score') {
    const spec = binding.score;
    if (!spec) {
      return { ready: false, error: '缺少有效评分量表信息，无法提交。' };
    }
    const trimmedComment = draft.scoreComment.trim();
    if (draft.scoreSkipped) {
      if (!spec.allow_skip) {
        return { ready: false, error: '当前评分题不允许跳过。' };
      }
      const payload: QuestionAnswerPayload = {
        skipped: true,
      };
      if (trimmedComment) {
        payload.score_comment = trimmedComment;
      }
      return {
        ready: true,
        error: '',
        payload,
        summaryLabel: '跳过评分（不记零）',
      };
    }

    const raw = draft.scoreInput.trim();
    if (raw === '') {
      return { ready: false, error: '' };
    }
    const num = Number(raw);
    if (!Number.isFinite(num)) {
      return { ready: false, error: '评分分值必须为有效数字。' };
    }
    if (num < spec.min - 1e-9 || num > spec.max + 1e-9) {
      return {
        ready: false,
        error: `评分分值必须在 ${spec.min} 到 ${spec.max} 之间。`,
      };
    }
    const step = spec.step > 0 ? spec.step : 1;
    const quotient = (num - spec.min) / step;
    if (Math.abs(quotient - Math.round(quotient)) > 1e-9) {
      return {
        ready: false,
        error: `评分分值必须符合步长 ${step}（从 ${spec.min} 起步）。`,
      };
    }

    const payload: QuestionAnswerPayload = {
      score_value: num,
    };
    if (trimmedComment) {
      payload.score_comment = trimmedComment;
    }
    return {
      ready: true,
      error: '',
      payload,
      summaryLabel: `${num} 分（量表 ${spec.min}–${spec.max}）`,
    };
  }

  return { ready: false, error: `暂不支持的题型：${binding.kind}` };
}
