import type { BoardOption, BoardQuestion, ChatDraftAnswer, ChatOut } from '../api/types';
import {
  formatQuestionKindLabel,
  isQuestionExpiredAt,
  type QuestionAnswerDraft,
  type QuestionAnswerPayload,
  type QuestionBinding,
  validateQuestionDraft,
} from '../t55/questionUtils';

/**
 * 对话内草稿期 ask_user（T68 / B12）。
 *
 * 边界（与 internal/uiprotocol/chat_question.go 及 internal/tui/chat_question.go 对齐）：
 * - 草稿问题只允许单选、多选、自填三类；评分、凭据、伪审批一律硬拒绝，不渲染输入框、不提交。
 * - 正式目标的五类问题（含评分、凭据）仍由 t55/QuestionDialog 处理：网页不接收明文密码或密钥，
 *   凭据只能由受信宿主（TEDA TUI）接收，网页仅提示转宿主并只读核对。
 * - 回答只用于澄清需求并恢复原对话步骤，绝不构成工具授权、文件写入、对外发送或目标立项确认；
 *   权限审批弹窗与答题控件相互独立。
 */

export type DraftQuestionInspection =
  | { state: 'active'; binding: DraftQuestionBinding }
  | { state: 'terminal'; status: string; notice: string }
  | { state: 'rejected'; reason: string };

export interface DraftQuestionBinding {
  /** 归属键：实例 + 工程 + 会话 + 顾问引用 + 作用域，任一变化都必须丢弃旧待答与旧回执 */
  ownerKey: string;
  instanceId: string;
  workspaceId: string;
  conversationRef: string;
  agentRef: string;
  scopeKey: string;
  questionId: string;
  questionRevision: number;
  kind: string;
  kindLabel: string;
  prompt: string;
  purpose: string;
  expiresAt: string;
  status: string;
  options: BoardOption[];
  allowCustom: boolean;
  allowEmpty: boolean;
  minSelect: number;
  maxSelect: number;
  minLength: number;
  maxLength: number;
}

export interface DraftQuestionOwner {
  instanceId: string;
  workspaceId?: string;
  conversationRef: string;
  agentRef: string;
  scopeKey: string;
}

export function draftQuestionOwnerKey(owner: DraftQuestionOwner): string {
  return [
    owner.instanceId,
    owner.workspaceId ?? '',
    owner.conversationRef,
    owner.agentRef,
    owner.scopeKey,
  ].join('\u0000');
}

export function draftQuestionKey(binding: DraftQuestionBinding): string {
  return `${binding.ownerKey}\u0000${binding.questionId}\u0000${binding.questionRevision}`;
}

export function isDraftQuestionBlockingInspection(inspection: DraftQuestionInspection): boolean {
  return inspection.state === 'active' || inspection.state === 'rejected';
}

/**
 * 结合对话阶段与草稿问题进行校验（对齐 TUI syncDraftQuestionFromSnapshot）：
 * starting / responding / closed 阶段不再展示草稿待答，确保回答受理后回到原步骤续接。
 */
export function inspectChatDraftQuestion(
  chat: Pick<ChatOut, 'stage' | 'draft_question'> | null | undefined,
  owner: DraftQuestionOwner,
  nowMs = Date.now(),
): DraftQuestionInspection {
  if (!chat || !chat.draft_question) {
    return { state: 'terminal', status: '', notice: '' };
  }
  const stage = String(chat.stage ?? '').trim().toLowerCase();
  if (stage === 'starting' || stage === 'responding' || stage === 'closed') {
    return { state: 'terminal', status: '', notice: '' };
  }
  return inspectDraftQuestion(chat.draft_question, owner, nowMs);
}

const DRAFT_QUESTION_KINDS = new Set(['single', 'multi', 'text']);

export function isDraftQuestionKindAllowed(kind: string): boolean {
  return DRAFT_QUESTION_KINDS.has(kind.trim().toLowerCase());
}

/**
 * 严格校验后台投影的草稿问题，规则与 TUI validateDraftQuestion 一致：
 * 凭据/评分/目标字段混入/未知题型/重复选项等一律拒绝；状态终态或过期按终态处理。
 */
export function inspectDraftQuestion(
  question: BoardQuestion | null | undefined,
  owner: DraftQuestionOwner,
  nowMs = Date.now(),
): DraftQuestionInspection {
  if (!question) {
    return { state: 'terminal', status: '', notice: '' };
  }

  const kind = String(question.kind ?? '').trim().toLowerCase();
  if (kind === 'secret' || question.secret) {
    return {
      state: 'rejected',
      reason: '已拒绝非法草稿提问：模型草稿阶段禁止索取凭据或密钥，未提交且不泄露。',
    };
  }
  if (kind === 'score' || question.score) {
    return {
      state: 'rejected',
      reason: '已拒绝非法草稿提问：模型草稿阶段禁止发起评分题，评分仅限受信交付流程。',
    };
  }
  if (String(question.goal_id ?? '').trim() || Number(question.goal_revision ?? 0) !== 0) {
    return {
      state: 'rejected',
      reason: '已拒绝非法草稿提问：草稿提问不得携带目标编号或目标修订。',
    };
  }

  const status = String(question.status ?? '').trim().toLowerCase();
  if (status && status !== 'pending') {
    return { state: 'terminal', status, notice: draftQuestionTerminalNotice(status) };
  }
  if (isQuestionExpiredAt(question.expires_at, nowMs)) {
    return { state: 'terminal', status: 'expired', notice: draftQuestionTerminalNotice('expired') };
  }
  if (!isDraftQuestionKindAllowed(kind)) {
    return {
      state: 'rejected',
      reason: `已拒绝不支持的草稿题型（${question.kind || '未知'}）：仅限单选、多选或自填，不得伪装为审批或授权。`,
    };
  }
  if (!String(question.id ?? '').trim() || Number(question.question_revision ?? 0) === 0) {
    return { state: 'rejected', reason: '已拒绝非法草稿提问：缺少有效的问题编号或修订号。' };
  }
  if (!String(question.prompt ?? '').trim()) {
    return { state: 'rejected', reason: '已拒绝非法草稿提问：缺少问题说明。' };
  }

  const minLength = Number(question.min_length ?? 0);
  const maxLength = Number(question.max_length ?? 0);
  if (minLength < 0 || maxLength < 0 || (maxLength > 0 && minLength > maxLength)) {
    return { state: 'rejected', reason: '已拒绝非法草稿提问：输入长度范围无效。' };
  }
  const minSelect = Number(question.min_select ?? 0);
  const maxSelect = Number(question.max_select ?? 0);
  if (minSelect < 0 || maxSelect < 0 || (maxSelect > 0 && minSelect > maxSelect)) {
    return { state: 'rejected', reason: '已拒绝非法草稿提问：选项数量范围无效。' };
  }

  const options = (question.options ?? []).map((o) => ({ ...o }));
  if (kind === 'single' || kind === 'multi') {
    if (options.length === 0) {
      return { state: 'rejected', reason: '已拒绝非法草稿提问：选择题缺少候选项。' };
    }
    const seen = new Set<string>();
    for (const opt of options) {
      const id = String(opt.id ?? '').trim();
      if (!id || !String(opt.label ?? '').trim()) {
        return { state: 'rejected', reason: '已拒绝非法草稿提问：存在空选项编号或空选项名称。' };
      }
      if (seen.has(id)) {
        return { state: 'rejected', reason: `已拒绝非法草稿提问：存在重复选项编号 ${id}。` };
      }
      seen.add(id);
    }
    if (kind === 'multi') {
      const available = options.length + (question.allow_custom ? 1 : 0);
      if (minSelect > available) {
        return { state: 'rejected', reason: '已拒绝非法草稿提问：最少选择数超过可选项总数。' };
      }
    }
  }

  return {
    state: 'active',
    binding: {
      ownerKey: draftQuestionOwnerKey(owner),
      instanceId: owner.instanceId,
      workspaceId: owner.workspaceId ?? '',
      conversationRef: owner.conversationRef,
      agentRef: owner.agentRef,
      scopeKey: owner.scopeKey,
      questionId: question.id,
      questionRevision: Number(question.question_revision ?? 0),
      kind,
      kindLabel: formatQuestionKindLabel(kind, question.kind_label),
      prompt: question.prompt,
      purpose: question.purpose ?? '',
      expiresAt: question.expires_at ?? '',
      status: status || 'pending',
      options,
      allowCustom: Boolean(question.allow_custom),
      allowEmpty: Boolean(question.allow_empty),
      minSelect,
      maxSelect,
      minLength,
      maxLength,
    },
  };
}

export function draftQuestionTerminalNotice(status: string): string {
  switch (String(status ?? '').trim().toLowerCase()) {
    case 'expired':
      return '原待答问题已过期，已清除本地待答；草稿已保留。';
    case 'superseded':
      return '原待答问题已被新问题替代，已清除本地待答；草稿已保留。';
    case 'canceled':
    case 'cancelled':
      return '原待答问题已取消，已清除本地待答；草稿已保留。';
    case 'answered':
      return '原待答问题已由另一端回答，已清除本地待答；草稿已保留。';
    default:
      return `原待答问题已失效（状态：${status || '未知'}），已清除本地待答；草稿已保留。`;
  }
}

/**
 * 把草稿问题适配为 t55 的 QuestionBinding，从而复用同一套五类题型校验
 * （草稿阶段实际只会命中 single / multi / text 三类）。
 */
function toQuestionBinding(binding: DraftQuestionBinding): QuestionBinding {
  return {
    instanceId: binding.instanceId,
    goalId: '',
    goalTitle: '',
    goalObjective: '',
    goalRevision: 0,
    goalSpecRevision: 0,
    questionId: binding.questionId,
    questionRevision: binding.questionRevision,
    kind: binding.kind,
    kindLabel: binding.kindLabel,
    prompt: binding.prompt,
    purpose: binding.purpose,
    expiresAt: binding.expiresAt,
    displayedOptions: binding.options,
    allowCustom: binding.allowCustom,
    allowEmpty: binding.allowEmpty,
    minSelect: binding.minSelect,
    maxSelect: binding.maxSelect,
    minLength: binding.minLength,
    maxLength: binding.maxLength,
    score: null,
    secret: null,
  };
}

export interface DraftAnswerBuildResult {
  answer?: ChatDraftAnswer;
  error: string;
  summaryLabel: string;
}

/**
 * 由作答草稿构造 ChatDraftAnswer。映射规则与 TUI buildChatDraftAnswer 一致：
 * - 单选自填：只传 text，不传 option_ids；
 * - 多选：传 option_ids，自填补充同时放入 text；
 * - 自填：保留多行原文。
 */
export function buildDraftAnswer(
  binding: DraftQuestionBinding,
  draft: QuestionAnswerDraft,
): DraftAnswerBuildResult {
  const result = validateQuestionDraft(toQuestionBinding(binding), draft);
  if (!result.ready || !result.payload) {
    return { error: result.error, summaryLabel: result.summaryLabel ?? '' };
  }
  const payload: QuestionAnswerPayload = result.payload;
  const answer: ChatDraftAnswer = {
    question_id: binding.questionId,
    question_revision: binding.questionRevision,
  };
  if (binding.kind === 'single') {
    if (payload.use_custom) {
      answer.text = payload.custom_text ?? '';
    } else {
      answer.option_ids = [...(payload.selected_ids ?? [])];
    }
  } else if (binding.kind === 'multi') {
    answer.option_ids = [...(payload.selected_ids ?? [])];
    if (payload.use_custom) {
      answer.text = payload.custom_text ?? '';
    }
  } else {
    answer.text = payload.text ?? '';
  }
  return { answer, error: '', summaryLabel: result.summaryLabel ?? '' };
}

export function buildDraftCancelAnswer(binding: DraftQuestionBinding): ChatDraftAnswer {
  return {
    question_id: binding.questionId,
    question_revision: binding.questionRevision,
    cancel: true,
  };
}

/** 草稿问题阻断队列的原因文案：队列只锁定，不代答、须经确认才执行。 */
export const DRAFT_QUESTION_QUEUE_REASON =
  '当前对话存在待答问题，待发送队列已暂停并保留；队列消息不会代为作答，请先完成待答问题。';

export const DRAFT_QUESTION_REJECTED_QUEUE_REASON =
  '收到非法草稿提问，待发送队列已暂停并保留；核对后可手动继续或清空。';

export const DRAFT_QUESTION_UNCERTAIN_QUEUE_REASON =
  '待答提交结果未确认，待发送队列已暂停并保留；请先只读核对，确认后可手动继续或清空。';

export const DRAFT_QUESTION_BUDGET_QUEUE_REASON =
  '提交答复前需确认参考金额，待发送队列已暂停并保留；队列消息不会自动确认预算。';

/**
 * 为正式目标五类待答问题生成主区提示文案：
 * 明确同一目标、评分关联交付物/跳过不记零、凭据仅限本机受信宿主与答完双端恢复、不构成工具授权。
 */
export function formatFormalQuestionBannerHint(question: BoardQuestion): string {
  const kind = String(question.kind ?? '').trim().toLowerCase();
  if (kind === 'secret') {
    if (String(question.secret?.delivery_state ?? '').trim().toLowerCase() === 'uncertain') {
      return '凭据已由本机受信宿主发出但未收到确认回执，系统已持久锁定同一题禁止重发（重启亦不会重派）；请向接收方核对状态，点击右侧「查看核对状态」可只读刷新或安全结束本题（网页绝不会越权标为已交付）。';
    }
    return '凭据仅由本机受信宿主（TEDA TUI）在同一目标下接收，网页不收集、不传输明文密码或密钥；宿主完成后双端自动同步并恢复原目标步骤，原输入草稿保留。';
  }
  if (kind === 'score') {
    return '评分关联当前目标交付物，支持跳过（不记零）；答复后回到原目标步骤，网页与终端读取同一目标状态，作答不构成工具授权。';
  }
  return '正式目标支持单选、多选、自填、评分与凭据五类问题；答复后回到原目标步骤并保留未发草稿，网页与终端读取同一目标状态，作答不构成工具授权，权限审批独立处理。';
}
