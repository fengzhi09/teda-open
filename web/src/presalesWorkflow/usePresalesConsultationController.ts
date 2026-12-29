import type { PresalesController } from '../presales';
import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import type { TedaWebClient } from '../api/client';
import { resolveL3ChatSelection, type ResolvedL3ChatSelection } from '../api/chatL3';
import type { PresalesOpening } from '../api/presalesOpening';
import type {
  BoardGoal,
  BoardOut,
  BoardQuestion,
  BoardSuiteInfo,
  CapabilitiesOut,
  GoalsStartMaterialsOut,
  GoalsStartPresalesOut,
  PresalesDemandArgs,
  PresalesStatusOut,
} from '../api/types';
import {
  formatProblemNotice,
  isBackendChangedError,
  isUncertainCommandError,
} from '../t55/pendingUtils';
import { buildGoalStartSignature, isUncertainStartError } from '../goalStart/binding';
import type { GoalsStartArgs, GoalsStartOut } from '../goalStart/types';
import {
  buildPresalesDemandArgs,
  checkStoreBinding,
  EMPTY_PRESALES_DEMAND_FORM,
  inspectPresalesWorkflowMaterials,
  isPresalesClarifyQuestion,
  isPresalesDeliveryWithdrawn,
  latestPresalesDelivery,
  PRESALES_SUIT_ID,
  resolveEffectiveDeliveryCheck,
  sanitizePresalesUserText,
  type PresalesWorkflowAvailability,
} from './presalesWorkflowUtils';
import {
  answerPresalesAndContinue,
  newPresalesCommandId,
  reopenPresalesGoal,
  startPresalesWorkflowGoal,
} from './presalesWorkflowApi';
import {
  presalesReplyRefFromAnswerReceipt,
  type PresalesReplyRef,
} from './presalesReplyRead';

export interface PresalesConsultationFrozenCommand {
  commandId: string;
  args: GoalsStartArgs;
  signature: string;
  materials: GoalsStartMaterialsOut | null;
}

export interface PresalesConsultationRecord {
  id: string;
  sequence: number;
  shop?: { store: string; team: string };
  createdAt: number;
  words: string;
  title: string;
  titleEdited: boolean;
  command: PresalesConsultationFrozenCommand | null;
  submitting: boolean;
  opening: PresalesOpening | null;
  result: GoalsStartOut | null;
  startError: string;
  uncertain: boolean;
}

export interface PresalesConsultationReadiness {
  ready: boolean;
  gaps: string[];
  l3: ResolvedL3ChatSelection;
  l3Ready: boolean;
  l3Note: string;
  status: PresalesStatusOut | null;
  statusLoading: boolean;
  statusError: string;
  materials: GoalsStartMaterialsOut | null;
  materialAvailability: PresalesWorkflowAvailability;
  suiteOption: BoardSuiteInfo | null;
}

export interface PresalesConsultationPendingQuestionView {
  goalId: string;
  goalRevision: number;
  questionId: string;
  questionRevision: number;
  kind: string;
  kindLabel: string;
  prompt: string;
  purpose: string;
  live: boolean;
}

export interface PresalesConsultationResultView {
  kind: string;
  statusLabel: string;
  summary: string;
  draftText: string;
  copyable: boolean;
  invalidReason: string;
  pendingPrompt: string;
  pendingQuestion: PresalesConsultationPendingQuestionView | null;
  pendingUnverified: boolean;
  pendingStale: boolean;
  gaps: string[];
  goalId: string;
  goalRevision: number;
  sourceRevision: string;
  reviewStatus: string;
  reviewReason: string;
}

export interface PresalesConsultationOpeningView {
  commandId: string;
  text: string;
  invalidReason: string;
}

interface ConsultationScope {
  instanceId: string;
  workspaceId: string;
  configRevision: string;
  capabilities?: CapabilitiesOut | null;
}

// 可选配置修订仅在双方都为空或双方同值时通过；冻结命令/回执沿用同一口径，避免改版后缺值被当成通配符。
function normalizeConfigRevision(value: string | null | undefined): string {
  return (value ?? '').trim();
}

function configRevisionMatchesCurrent(
  frozen: string | null | undefined,
  scopeRevision: string | null | undefined,
  status: PresalesStatusOut | null,
  receiptRevisions: Array<string | null | undefined> = [],
): boolean {
  const expected = normalizeConfigRevision(frozen);
  if (normalizeConfigRevision(scopeRevision) !== expected) return false;
  if (status?.workspace && normalizeConfigRevision(status.workspace.config_revision) !== expected) return false;
  if (receiptRevisions.some((revision) => normalizeConfigRevision(revision) !== expected)) return false;
  return true;
}

function consultationScopeKey(scope: ConsultationScope): string {
  return JSON.stringify([
    scope.instanceId, scope.workspaceId, scope.configRevision,
    scope.capabilities?.presales?.available, scope.capabilities?.presales?.mode,
    scope.capabilities?.presales?.store, scope.capabilities?.presales?.revision,
    scope.capabilities?.presales?.formal_imported, scope.capabilities?.presales?.synthetic,
    scope.capabilities?.chat?.l3?.mode, scope.capabilities?.chat?.l3?.error, scope.capabilities?.chat?.l3?.model,
  ]);
}

export function safeConsultationTitle(words: string): string {
  let text = words.replace(/[\u0000-\u001f\u007f]+/g, ' ').replace(/\s+/g, ' ').trim();
  text = text.replace(/[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}/g, ' ');
  text = text.replace(/\b1[3-9]\d{9}\b/g, ' ');
  text = text.replace(/\b\d{7,}\b/g, ' ');
  text = text.replace(/(?:订单号?|单号|密码|验证码|口令|token|secret|api[_-]?key)\s*[:：]?\s*[A-Za-z0-9_-]+/gi, ' ');
  text = text.replace(/\s+/g, ' ').trim();
  if (!text) return '';
  return text.length > 24 ? text.slice(0, 24) : text;
}

function assessReadiness(
  scope: ConsultationScope,
  status: PresalesStatusOut | null,
  statusLoading: boolean,
  statusError: string,
  board: BoardOut | null | undefined,
): PresalesConsultationReadiness {
  const l3 = resolveL3ChatSelection(scope.capabilities?.chat);
  const l3Ready = !l3.blocked && l3.mode === 'independent' && l3.agent?.available === true;
  const l3Note = l3Ready
    ? '宿主已配置独立模式与 l3-model 登记。这里只核对配置与登记；实际模型可用性和预算由确认后的本次后端调用核实，本页不另外探测、安装或启动模型。'
    : l3.error || '宿主未提供可用的独立本机模型配置（需要 independent 模式且 l3-model 已登记可用）；本页不安装、不登记、不改设置或启动模型。';
  const materials = status?.materials ?? null;
  const materialAvailability = inspectPresalesWorkflowMaterials(materials, scope.capabilities?.presales);
  const suiteOption = board?.suites?.find(
    (option) => option.suite_id === PRESALES_SUIT_ID && Boolean(option.suite_revision?.trim()),
  ) ?? null;
  const gaps: string[] = [];
  if (!scope.instanceId) gaps.push('尚未取得后台实例身份，不能确认生成。');
  if (!scope.workspaceId) gaps.push('尚未取得当前工作空间身份，不能确认生成。');
  if (!scope.capabilities) gaps.push('尚未取得宿主能力与身份状态，不能确认生成。');
  if (statusLoading) {
    gaps.push('正在只读核对授权状态、资料与套件…');
  } else if (statusError) {
    gaps.push(statusError);
  } else if (!status) {
    gaps.push('尚未取得只读授权状态，不能确认生成。');
  } else {
    if (!status.instance_id) gaps.push('只读状态未提供后台实例身份，不能确认生成。');
    else if (scope.instanceId && status.instance_id !== scope.instanceId) {
      gaps.push('只读状态实例与当前后台实例不一致，请刷新后重新核对。');
    }
    if (!status.subject?.trim()) gaps.push('只读状态未提供真实主体身份，不能确认生成。');
    const statusWorkspaceId = status.workspace?.workspace_id?.trim() ?? '';
    if (!statusWorkspaceId) gaps.push('只读状态未提供工作空间身份，不能确认生成。');
    else if (scope.workspaceId && statusWorkspaceId !== scope.workspaceId) {
      gaps.push('只读状态工作空间与当前身份不一致，请刷新后重新核对。');
    }
    const scopeConfigRevision = normalizeConfigRevision(scope.configRevision);
    const statusConfigRevision = normalizeConfigRevision(status.workspace?.config_revision);
    if (scopeConfigRevision !== statusConfigRevision) {
      gaps.push(!statusConfigRevision
        ? '只读状态未提供当前配置修订，不能确认生成。'
        : '只读状态配置修订与当前会话不一致，请刷新后重新核对。');
    }
    if (!status.writable) gaps.push('当前工作空间为只读，不能确认生成。');
    if (!status.suite_authorized) gaps.push('当前预置客服套件未获授权或已停用，不能确认生成。');
    if (!status.available) {
      gaps.push(sanitizePresalesUserText(status.problem_reason || '当前客服能力不可用或授权未就绪，不能确认生成。'));
    }
    if (status.mode !== 'formal') gaps.push('尚未选择已授权的正式单店资料，不能确认生成。');
    if (status.synthetic) gaps.push('当前仅有合成演示资料，不能用于生成顾客草稿。');
    if (!status.formal_imported && status.mode === 'formal') {
      gaps.push('正式单店资料尚未完成导入核验，不能确认生成。');
    }
    if (!materials) {
      gaps.push('尚未取得已授权的单店资料、店铺与团队绑定。');
    } else if (!materialAvailability.usable) {
      gaps.push(sanitizePresalesUserText(materialAvailability.reason));
    } else if (!materials.revision?.trim()) {
      gaps.push('未取得当前授权资料修订，不能确认生成。');
    } else if (!materials.source?.trim()) {
      gaps.push('未取得当前授权资料来源，不能确认生成。');
    } else if (!materials.source_digest?.trim()) {
      gaps.push('未取得当前授权资料来源摘要，不能确认生成。');
    } else if (!materials.team?.trim()) {
      gaps.push('未取得当前授权团队绑定，不能确认生成。');
    }
    if (!board) {
      gaps.push('尚未取得看板内置套件列表，不能确认生成。');
    } else if (!suiteOption) {
      gaps.push('当前没有可用的客服套件修订（teda/customer-service 未就绪）。');
    }
  }
  if (!l3Ready) gaps.push(sanitizePresalesUserText(l3Note));
  return {
    ready: gaps.length === 0,
    gaps: Array.from(new Set(gaps.filter(Boolean))),
    l3,
    l3Ready,
    l3Note,
    status,
    statusLoading,
    statusError,
    materials,
    materialAvailability,
    suiteOption,
  };
}

function submitBlockReason(
  rec: PresalesConsultationRecord | null,
  readiness: PresalesConsultationReadiness,
): string {
  if (!rec) return '尚未进入客服咨询。';
  if (rec.command) {
    return rec.submitting ? '本次确认命令已冻结并提交中，不会重复派发。' : '本次确认命令已冻结，如需核对请复用原命令。';
  }
  if (rec.shop && (rec.shop.store !== readiness.materials?.store || rec.shop.team !== readiness.materials?.team)) {
    return '店铺或团队已变化，原咨询仍保留在原店。';
  }
  if (!rec.words.trim()) return '请先填写本轮顾客原话。';
  if (!rec.title.trim()) return '请填写新议题与草稿短标题。';
  if (!readiness.ready) return `生成尚未就绪：${readiness.gaps[0]}`;
  return '';
}

function commandBindingInvalidReason(
  command: PresalesConsultationFrozenCommand,
  caps: CapabilitiesOut | null | undefined,
  goalId: string | null | undefined,
  board: BoardOut | null | undefined,
  authOnly = false,
): string {
  if (!caps) return '尚未取得宿主能力状态，旧稿不能沿用。';
  const capsPresales = caps.presales;
  if (!capsPresales) return '尚未取得授权状态，旧稿不能沿用。';
  if (!capsPresales.available) {
    return sanitizePresalesUserText(capsPresales.reason || '当前授权已失效，旧稿不能沿用。');
  }
  if (capsPresales.mode !== 'formal' || capsPresales.synthetic) {
    return '当前正式单店授权或资料模式已变化，旧稿不能沿用。';
  }
  const scopeConfigRevision = normalizeConfigRevision(board?.workspace?.config_revision) ||
    normalizeConfigRevision(caps.workspace?.config_revision);
  if (normalizeConfigRevision(command.args.expected_config_revision) !== scopeConfigRevision) {
    return '配置修订已变化，旧稿不能沿用。';
  }
  const materials = command.materials;
  if (capsPresales.store && materials?.store && capsPresales.store !== materials.store) {
    return '授权店铺已变化，旧稿不能沿用。';
  }
  if (capsPresales.revision && materials?.revision && String(capsPresales.revision) !== materials.revision) {
    return '资料修订已变化，旧稿不能沿用。';
  }
  if (!authOnly && goalId && board) {
    const goal = board.goals.find((item) => item.id === goalId);
    const check = goal?.presales_check;
    if (check && (check.withdrawn || !check.valid)) {
      return sanitizePresalesUserText(check.summary || check.reason || '宿主已撤回或判定旧稿不可沿用。');
    }
    const delivery = latestPresalesDelivery(goal ?? null);
    if (delivery && isPresalesDeliveryWithdrawn(delivery, check)) {
      return sanitizePresalesUserText(
        check?.summary || check?.reason || delivery.withdrawn_reason || '宿主已撤回旧稿，旧正文不可沿用。',
      );
    }
  }
  return '';
}

export function inspectConsultationOpening(
  rec: PresalesConsultationRecord | null,
  caps: CapabilitiesOut | null | undefined,
  board: BoardOut | null | undefined,
): PresalesConsultationOpeningView | null {
  if (!rec?.opening || !rec.command || rec.result) return null;
  const opening = rec.opening;
  const command = rec.command;
  if (opening.command_id !== command.commandId ||
      opening.instance_id !== command.args.expected_backend_instance_id) return null;
  const invalidReason = commandBindingInvalidReason(command, caps, opening.goal_id, board);
  return {
    commandId: opening.command_id,
    text: invalidReason ? '' : opening.draft,
    invalidReason,
  };
}

function isOpenConsultationQuestion(q: BoardQuestion | null | undefined): q is BoardQuestion {
  if (!q) return false;
  if (q.kind === 'score' || q.kind === 'secret') return false;
  const status = String(q.status ?? '').trim().toLowerCase();
  return !status || status === 'pending' || status === 'open';
}

export function inspectConsultationResult(
  rec: PresalesConsultationRecord | null,
  caps: CapabilitiesOut | null | undefined,
  board: BoardOut | null | undefined,
): PresalesConsultationResultView | null {
  const out = rec?.result;
  const p: GoalsStartPresalesOut | undefined = out?.presales;
  if (!rec || !out || !p) return null;
  const goal = board?.goals.find((item) => item.id === out.goal_id) ?? null;
  const kind = p.status || 'unknown';
  const isClarify = kind === 'ask_user';
  const delivery = p.delivery ?? latestPresalesDelivery(goal);
  const check = resolveEffectiveDeliveryCheck(goal, p.delivery_check ?? null);
  let invalidReason = '';
  if (p.sent) {
    invalidReason = '宿主回执标记为已发送，本视图不展示或复制该内容。';
  } else if (rec.command) {
    invalidReason = commandBindingInvalidReason(rec.command, caps, out.goal_id, board, isClarify);
  }
  const materialStore = p.materials?.store;
  const materialRevision = p.materials?.revision;
  if (!invalidReason && caps?.presales) {
    if (caps.presales.store && materialStore && caps.presales.store !== materialStore) {
      invalidReason = '授权店铺已变化，旧稿不能沿用。';
    } else if (caps.presales.revision && materialRevision && String(caps.presales.revision) !== materialRevision) {
      invalidReason = '资料修订已变化，旧稿不能沿用。';
    }
  }
  const draftInvalidReason = invalidReason || (() => {
    if (delivery && isPresalesDeliveryWithdrawn(delivery, check)) {
      return sanitizePresalesUserText(
        check?.summary || check?.reason || delivery.withdrawn_reason || '价格、库存、资料修订或授权已变化，旧稿已撤回且不可沿用。',
      );
    }
    if (check && (check.withdrawn || !check.valid)) {
      return sanitizePresalesUserText(check.summary || check.reason || '宿主实时复核未通过，旧稿不可沿用。');
    }
    if (goal && goal.revision >= out.goal_revision && goal.spec_revision !== out.goal_spec_revision) {
      return '原目标规格已变化，旧稿不能沿用。';
    }
    return '';
  })();
  const draftFromDelivery = delivery?.draft || p.delivery?.draft || '';
  const draftText = !draftInvalidReason && kind === 'draft' ? draftFromDelivery : '';
  const copyable = Boolean(!draftInvalidReason && draftText.trim() && kind === 'draft');
  const receiptQuestion = p.pending_question ?? null;
  let pendingPrompt = '';
  let pendingQuestion: PresalesConsultationPendingQuestionView | null = null;
  let pendingUnverified = false;
  let pendingStale = false;
  if (kind === 'ask_user') {
    const receiptBound = Boolean(
      receiptQuestion &&
      receiptQuestion.id?.trim() &&
      receiptQuestion.goal_id === out.goal_id &&
      receiptQuestion.goal_revision === out.goal_revision &&
      out.goal_revision > 0 && out.goal_spec_revision > 0 &&
      receiptQuestion.question_revision > 0 &&
      isOpenConsultationQuestion(receiptQuestion),
    );
    const receiptPrompt = receiptBound
      ? sanitizePresalesUserText(receiptQuestion?.prompt || '')
      : '';
    const boardQuestion = goal?.pending_question ?? null;
    const boardLive = Boolean(
      receiptBound && goal &&
      goal.suite?.suite_id === PRESALES_SUIT_ID &&
      goal.revision > 0 && goal.revision === out.goal_revision &&
      goal.spec_revision > 0 && goal.spec_revision === out.goal_spec_revision &&
      isOpenConsultationQuestion(boardQuestion) &&
      boardQuestion.id === receiptQuestion?.id &&
      boardQuestion.goal_id === goal.id &&
      boardQuestion.goal_revision === goal.revision &&
      boardQuestion.question_revision > 0 &&
      boardQuestion.question_revision === receiptQuestion?.question_revision &&
      (
        !sanitizePresalesUserText(boardQuestion.prompt || '') ||
        !receiptPrompt ||
        sanitizePresalesUserText(boardQuestion.prompt || '') === receiptPrompt
      ),
    );
    // 看板已对上本轮或更晚修订但问题不再一致，说明旧问题已被替换或关闭，立即隐藏。
    if (goal && goal.revision >= out.goal_revision && !boardLive) {
      pendingStale = true;
    } else if (!receiptBound) {
      pendingUnverified = true;
    } else {
      const boardPrompt = boardLive ? sanitizePresalesUserText(boardQuestion?.prompt || '') : '';
      const prompt = receiptPrompt || boardPrompt;
      if (!prompt) {
        pendingUnverified = true;
      } else {
        pendingPrompt = prompt;
        pendingQuestion = {
          goalId: out.goal_id,
          goalRevision: out.goal_revision,
          questionId: receiptQuestion!.id,
          questionRevision: receiptQuestion!.question_revision,
          kind: receiptQuestion!.kind || '',
          kindLabel: sanitizePresalesUserText(receiptQuestion!.kind_label || receiptQuestion!.kind || ''),
          prompt,
          purpose: sanitizePresalesUserText(receiptQuestion!.purpose || boardQuestion?.purpose || ''),
          live: boardLive,
        };
      }
    }
  }
  const review = delivery?.review;
  return {
    kind,
    statusLabel: sanitizePresalesUserText(p.status_label || p.status || ''),
    summary: sanitizePresalesUserText(p.summary || p.reason || ''),
    draftText,
    copyable,
    invalidReason: kind === 'draft' ? draftInvalidReason : invalidReason,
    pendingPrompt,
    pendingQuestion,
    pendingUnverified,
    pendingStale,
    gaps: (p.gaps ?? []).map((gap) => sanitizePresalesUserText(gap)).filter(Boolean),
    goalId: out.goal_id,
    goalRevision: out.goal_revision,
    sourceRevision: p.source_revision || delivery?.source_revision || '',
    reviewStatus: review?.status ?? '',
    reviewReason: sanitizePresalesUserText(review?.reason || ''),
  };
}

export interface PresalesGoalAnswerInput {
  selectedIds: string[];
  useCustom: boolean;
  customText: string;
  text: string;
  skipped: boolean;
}

const EMPTY_GOAL_ANSWER: PresalesGoalAnswerInput = {
  selectedIds: [],
  useCustom: false,
  customText: '',
  text: '',
  skipped: false,
};

export interface PresalesGoalAnswerCommand {
  commandId: string;
  instanceId: string;
  workspaceId: string;
  goalId: string;
  expectedRevision: number;
  questionId: string;
  questionRevision: number;
  questionKind: string;
  expectedConfigRevision: string;
  input: PresalesGoalAnswerInput;
}

export interface PresalesGoalFollowupCommand {
  commandId: string;
  startCommandId: string;
  instanceId: string;
  expectedWorkspaceId: string;
  expectedConfigRevision: string;
  goalId: string;
  topicId: string;
  title: string;
  constraints?: string[];
  acceptance?: string[];
  expectedRevision: number;
  objective: string;
  reason: string;
  presales: PresalesDemandArgs;
  suiteId: string;
  suiteRevision: string;
  materials: GoalsStartMaterialsOut;
  reopenedGoal: BoardGoal | null;
}

export interface PresalesGoalReceiptView {
  kind: 'answer' | 'followup';
  commandId: string;
  startCommandId?: string;
  goalId: string;
  goalRevision: number;
  statusLabel: string;
  summary: string;
  replayed: boolean;
  materials?: GoalsStartMaterialsOut;
  /** 仅普通补答成功回包中严格核对出的正式原件引用。 */
  answerReplyRef?: PresalesReplyRef | null;
}

export interface PresalesGoalEditState {
  answer: PresalesGoalAnswerInput;
  words: string;
  reasonDetail: string;
  submitting: boolean;
  answerCommand: PresalesGoalAnswerCommand | null;
  followupCommand: PresalesGoalFollowupCommand | null;
  answerPendingMessage: string;
  followupPendingMessage: string;
  error: string;
  notice: string;
  lastReceipt: PresalesGoalReceiptView | null;
  /** 最近一次续问派生启动的本次精确出参（仅 draft 时可用于正式原件引用）。 */
  followupStartOut: GoalsStartOut | null;
  /** 已输入答复绑定的原目标/规格/问题 ID 与正数修订，题面替换后旧值不得自动提交。 */
  answerBinding: { goalId: string; specRevision: number; questionId: string; questionRevision: number } | null;
}

export function emptyGoalEditState(): PresalesGoalEditState {
  return {
    answer: { ...EMPTY_GOAL_ANSWER, selectedIds: [] },
    words: '',
    reasonDetail: '',
    submitting: false,
    answerCommand: null,
    followupCommand: null,
    answerPendingMessage: '',
    followupPendingMessage: '',
    error: '',
    notice: '',
    lastReceipt: null,
    followupStartOut: null,
    answerBinding: null,
  };
}

function deriveGoalStartCommandId(base: string): string {
  const candidate = `${base}-gen`;
  return candidate.length <= 64 ? candidate : candidate.slice(0, 64);
}

function buildExistingGoalStartArgs(
  goal: BoardGoal,
  commandId: string,
  instanceId: string,
  workspaceId: string,
  configRevision: string,
  presalesArgs: PresalesDemandArgs | null,
  objectiveOverride?: string,
): GoalsStartArgs {
  return {
    command_id: commandId,
    expected_backend_instance_id: instanceId,
    ...(workspaceId ? { expected_workspace_id: workspaceId } : {}),
    ...(configRevision ? { expected_config_revision: configRevision } : {}),
    confirmed: true,
    topic_id: goal.topic_id,
    goal_id: goal.id,
    expected_goal_revision: goal.revision,
    draft: {
      title: goal.title,
      objective: objectiveOverride ?? goal.objective ?? '',
      ...(goal.constraints?.length ? { constraints: goal.constraints } : {}),
      ...(goal.acceptance?.length ? { acceptance: goal.acceptance } : {}),
    },
    suite_id: goal.suite?.suite_id || PRESALES_SUIT_ID,
    suite_revision: goal.suite?.suite_revision || '2',
    ...(presalesArgs ? { presales: presalesArgs } : {}),
  };
}

function answerInputProblem(q: BoardQuestion, a: PresalesGoalAnswerInput): string {
  if (q.kind === 'secret') return '网页通道不支持提交凭据题，请在受信宿主终端处理。';
  if (q.allow_empty === false && !q.allow_custom && a.selectedIds.length === 0 && !a.skipped) {
    return '请先选择一项再答复。';
  }
  if (q.kind === 'text' && !q.allow_empty && !a.text.trim() && !a.skipped) {
    return q.min_length ? `请至少输入 ${q.min_length} 个字符。` : '请先填写顾客真实补答内容。';
  }
  if (q.kind === 'single' && a.useCustom && !a.customText.trim()) return '请填写自填答复内容。';
  if (q.kind === 'single' && !a.useCustom && a.selectedIds.length === 0 && !a.skipped) {
    return '请选择一项或切换为自填。';
  }
  if (q.kind === 'multi' && a.selectedIds.length === 0 && !a.skipped && q.min_select !== 0) {
    return q.min_select ? `请至少选择 ${q.min_select} 项。` : '请至少选择一项。';
  }
  if (q.max_length && q.kind === 'text' && a.text.length > q.max_length) {
    return `答复不能超过 ${q.max_length} 个字符。`;
  }
  return '';
}

export function inspectGoalResult(
  goal: BoardGoal | null,
  caps: CapabilitiesOut | null | undefined,
  materials: GoalsStartMaterialsOut | null | undefined,
  pendingFollowup: boolean,
): PresalesConsultationResultView | null {
  if (!goal) return null;
  const delivery = latestPresalesDelivery(goal);
  const check = resolveEffectiveDeliveryCheck(goal, goal.presales_check ?? null);
  const pending = goal.pending_question ?? null;
  const clarify = Boolean(pending && isPresalesClarifyQuestion(goal));
  let authReason = '';
  if (pendingFollowup && !clarify) authReason = '本轮续问/更正已提交或待核对，旧待审稿暂不可复制。';
  if (!authReason && caps?.presales) {
    if (!caps.presales.available) {
      authReason = sanitizePresalesUserText(caps.presales.reason || '当前授权已失效，旧稿不能沿用。');
    } else if (caps.presales.mode !== 'formal' || caps.presales.synthetic) {
      authReason = '当前正式单店授权或资料模式已变化，旧稿不能沿用。';
    } else if (caps.presales.store && materials?.store && caps.presales.store !== materials.store) {
      authReason = '授权店铺已变化，旧稿不能沿用。';
    } else if (caps.presales.revision && materials?.revision &&
        String(caps.presales.revision) !== materials.revision) {
      authReason = '资料修订已变化，旧稿不能沿用。';
    }
  }
  let draftReason = authReason;
  if (!draftReason && delivery && isPresalesDeliveryWithdrawn(delivery, check)) {
    draftReason = sanitizePresalesUserText(
      check?.summary || check?.reason || delivery.withdrawn_reason || '旧稿已撤回，旧正文不可沿用。',
    );
  }
  if (!draftReason && check && (check.withdrawn || !check.valid)) {
    draftReason = sanitizePresalesUserText(check.summary || check.reason || '宿主实时复核未通过，旧稿不可沿用。');
  }
  const draftText = !clarify && !draftReason && delivery ? (delivery.draft || '') : '';
  const kind = clarify ? 'ask_user' : delivery ? 'draft' : (goal.status || 'idle');
  const pendingOk = Boolean(pending && pending.goal_id === goal.id && pending.goal_revision === goal.revision &&
    pending.question_revision > 0 && pending.id?.trim());
  return {
    kind,
    statusLabel: sanitizePresalesUserText(goal.status_label || goal.status || ''),
    summary: sanitizePresalesUserText(goal.status_reason || delivery?.summary || ''),
    draftText,
    copyable: Boolean(!clarify && !draftReason && draftText.trim()),
    invalidReason: clarify ? authReason : draftReason,
    pendingPrompt: clarify && pendingOk ? sanitizePresalesUserText(pending?.prompt || '') : '',
    pendingQuestion: null,
    pendingUnverified: false,
    pendingStale: clarify && Boolean(pending) && !pendingOk,
    gaps: [],
    goalId: goal.id,
    goalRevision: goal.revision,
    sourceRevision: delivery?.source_revision || '',
    reviewStatus: delivery?.review?.status ?? '',
    reviewReason: sanitizePresalesUserText(delivery?.review?.reason || ''),
  };
}

export interface UsePresalesConsultationControllerOptions {
  store?: PresalesController;
  client: TedaWebClient;
  visible: boolean;
  instanceId: string;
  workspaceId: string;
  configRevision: string;
  capabilities?: CapabilitiesOut | null;
  board?: BoardOut | null;
  onBoardUpdate?: (board: BoardOut) => void;
  onInstanceMismatch?: (observedInstanceId: string) => void;
}

export function usePresalesConsultationController({
  store,
  client,
  visible,
  instanceId,
  workspaceId,
  configRevision,
  capabilities,
  board,
  onBoardUpdate,
  onInstanceMismatch,
}: UsePresalesConsultationControllerOptions) {
  const [records, setRecords] = useState<PresalesConsultationRecord[]>([]);
  const recordsRef = useRef<PresalesConsultationRecord[]>([]);
  const [activeId, setActiveId] = useState<string | null>(null);
  const activeIdRef = useRef<string | null>(null);
  const [selectedGoalId, setSelectedGoalId] = useState<string | null>(null);
  const selectedGoalIdRef = useRef<string | null>(null);
  const [goalStates, setGoalStates] = useState<Record<string, PresalesGoalEditState>>({});
  const goalStatesRef = useRef<Record<string, PresalesGoalEditState>>({});
  const sequenceRef = useRef(0);
  const mountedRef = useRef(true);
  const inFlightRef = useRef(new Set<string>());
  const [localStatus, setStatus] = useState<PresalesStatusOut | null>(null);
  const [localLoading, setStatusLoading] = useState(false);
  const [localError, setStatusError] = useState('');
  const statusLoading = store ? store.statusLoading || store.writeSubmitting : localLoading;
  const statusError = store ? store.statusError : localError;
  const status = store ? statusError || statusLoading ? null : store.status : localStatus;
  const statusRef = useRef<PresalesStatusOut | null>(null);
  statusRef.current = status;
  const statusLoadingRef = useRef(statusLoading);
  statusLoadingRef.current = statusLoading;
  const statusErrorRef = useRef(statusError);
  statusErrorRef.current = statusError;
  const statusRequestRef = useRef<{ controller: AbortController } | null>(null);
  const latestBoardRef = useRef(board);
  latestBoardRef.current = board;
  const latestOnBoardUpdateRef = useRef(onBoardUpdate);
  latestOnBoardUpdateRef.current = onBoardUpdate;
  const latestOnInstanceMismatchRef = useRef(onInstanceMismatch);
  latestOnInstanceMismatchRef.current = onInstanceMismatch;
  const scopeRef = useRef<ConsultationScope>({ instanceId, workspaceId, configRevision, capabilities });
  scopeRef.current = { instanceId, workspaceId, configRevision, capabilities };

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      statusRequestRef.current?.controller.abort();
      statusRequestRef.current = null;
    };
  }, []);

  const commitRecords = useCallback((next: PresalesConsultationRecord[]) => {
    recordsRef.current = next;
    setRecords(next);
  }, []);

  const patchRecord = useCallback(
    (
      id: string,
      patch: Partial<PresalesConsultationRecord> | ((rec: PresalesConsultationRecord) => PresalesConsultationRecord),
    ) => {
      const prev = recordsRef.current;
      let changed = false;
      const next = prev.map((rec) => {
        if (rec.id !== id) return rec;
        const updated = typeof patch === 'function' ? patch(rec) : { ...rec, ...patch };
        if (updated === rec) return rec;
        changed = true;
        return updated;
      });
      if (changed) commitRecords(next);
    },
    [commitRecords],
  );

  const setActive = useCallback((id: string | null) => {
    activeIdRef.current = id;
    setActiveId(id);
  }, []);

  const setSelectedGoal = useCallback((id: string | null) => {
    selectedGoalIdRef.current = id;
    setSelectedGoalId(id);
  }, []);

  const patchGoalState = useCallback((
    goalId: string,
    patch: Partial<PresalesGoalEditState> | ((prev: PresalesGoalEditState) => PresalesGoalEditState),
  ) => {
    const prevMap = goalStatesRef.current;
    const prev = prevMap[goalId] ?? emptyGoalEditState();
    const next = typeof patch === 'function' ? patch(prev) : { ...prev, ...patch };
    if (next === prev && prevMap[goalId]) return;
    if (JSON.stringify(next) === JSON.stringify(prev) && prevMap[goalId]) return;
    const nextMap = { ...prevMap, [goalId]: next };
    goalStatesRef.current = nextMap;
    setGoalStates(nextMap);
  }, []);

  const makeRecord = useCallback((): PresalesConsultationRecord => {
    sequenceRef.current += 1;
    return {
      id: `pc-${Date.now().toString(36)}-${sequenceRef.current}`,
      sequence: sequenceRef.current,
      createdAt: Date.now(),
      words: '',
      title: '',
      titleEdited: false,
      command: null,
      submitting: false,
      opening: null,
      result: null,
      startError: '',
      uncertain: false,
    };
  }, []);

  const createNewConsultation = useCallback((words = '') => {
    const rec = makeRecord();
    rec.words = words;
    rec.title = safeConsultationTitle(words);
    commitRecords([...recordsRef.current, rec]);
    setSelectedGoal(null);
    setActive(rec.id);
    return rec.id;
  }, [commitRecords, makeRecord, setActive, setSelectedGoal]);

  const selectConsultation = useCallback((id: string) => {
    if (!recordsRef.current.some((rec) => rec.id === id)) return;
    setSelectedGoal(null);
    setActive(id);
  }, [setActive, setSelectedGoal]);

  const selectGoal = useCallback((id: string | null) => {
    setSelectedGoal(id);
  }, [setSelectedGoal]);

  const prepareEntry = useCallback(() => {
    if (selectedGoalIdRef.current) return;
    const editable = recordsRef.current.find(rec => rec.id === activeIdRef.current) ??
      [...recordsRef.current].reverse().find((rec) => !rec.command && !rec.submitting);
    if (editable) {
      setSelectedGoal(null);
      setActive(editable.id);
      return editable.id;
    }
    return createNewConsultation();
  }, [createNewConsultation, setActive, setSelectedGoal]);

  const updateWords = useCallback((id: string, words: string) => {
    const rec = recordsRef.current.find((item) => item.id === id);
    if (!rec || rec.command || rec.submitting) return;
    const title = rec.titleEdited ? rec.title : (words.trim() ? safeConsultationTitle(words) : '');
    patchRecord(id, { words, title, startError: '' });
  }, [patchRecord]);

  const updateTitle = useCallback((id: string, title: string) => {
    const rec = recordsRef.current.find((item) => item.id === id);
    if (!rec || rec.command || rec.submitting) return;
    patchRecord(id, { title, titleEdited: true });
  }, [patchRecord]);

  const clearDraft = useCallback((id: string) => {
    const rec = recordsRef.current.find((item) => item.id === id);
    if (!rec || rec.command || rec.submitting) return;
    patchRecord(id, {
      words: '', title: '', titleEdited: false, startError: '', shop: undefined,
    });
  }, [patchRecord]);

  const loadStatus = useCallback(() => {
    const current = scopeRef.current;
    statusRequestRef.current?.controller.abort();
    statusRequestRef.current = null;
    setStatus(null);
    setStatusError('');
    if (!current.instanceId) {
      setStatusLoading(false);
      setStatusError('尚未取得后台实例身份，不能读取只读授权状态。');
      return;
    }
    const controller = new AbortController();
    statusRequestRef.current = { controller };
    setStatusLoading(true);
    void client.getPresalesStatus({ expected_backend_instance_id: current.instanceId }, controller.signal)
      .then((out) => {
        if (controller.signal.aborted || !mountedRef.current) return;
        if (statusRequestRef.current?.controller !== controller) return;
        if (!out.instance_id || out.instance_id !== current.instanceId) {
          if (out.instance_id) latestOnInstanceMismatchRef.current?.(out.instance_id);
          setStatus(null);
          setStatusError('只读状态实例与当前后台实例不一致，请刷新后重新核对。');
          return;
        }
        if (!out.workspace?.workspace_id ||
            (current.workspaceId && out.workspace.workspace_id !== current.workspaceId)) {
          setStatus(null);
          setStatusError('只读状态工作空间与当前身份不一致，请刷新后重新核对。');
          return;
        }
        setStatus(out);
        setStatusError('');
      })
      .catch((err: unknown) => {
        if (controller.signal.aborted || !mountedRef.current) return;
        if (statusRequestRef.current?.controller !== controller) return;
        setStatus(null);
        setStatusError(sanitizePresalesUserText(err instanceof Error ? err.message : '读取只读授权状态失败。'));
      })
      .finally(() => {
        if (statusRequestRef.current?.controller === controller) {
          statusRequestRef.current = null;
          if (mountedRef.current) setStatusLoading(false);
        }
      });
  }, [client]);

  const refreshStatus = store?.refreshStatus ?? loadStatus;
  // 首次取得正式门店后锁定已有原话。更换门店时保留原咨询，只能由用户复制原话到新的咨询。
  useEffect(() => {
    if (!status?.available || !status.formal_imported || !status.suite_authorized || status.synthetic ||
        status.mode !== 'formal' || status.instance_id !== instanceId || status.workspace?.workspace_id !== workspaceId) return;
    const { store, team } = status.materials;
    if (!store || !team || !records.some(item => item.words.trim() && !item.command && !item.shop)) return;
    commitRecords(records.map(item => item.words.trim() && !item.command && !item.shop ? { ...item, shop: { store, team } } : item));
  }, [commitRecords, records, status, instanceId, workspaceId]);

  const activeRecord = useMemo(
    () => records.find((rec) => rec.id === activeId) ?? null,
    [activeId, records],
  );
  const scope: ConsultationScope = { instanceId, workspaceId, configRevision, capabilities };
  const scopeKey = consultationScopeKey(scope);
  const statusScopeKey = JSON.stringify([instanceId, workspaceId, configRevision]);
  const sharedRefresh = store?.refreshStatus;
  const activeReadiness = useMemo(
    () => assessReadiness(scope, status, statusLoading, statusError, board),
    // eslint-disable-next-line react-hooks/exhaustive-deps
    [scopeKey, status, statusLoading, statusError, board],
  );
  const activeBlockReason = useMemo(
    () => submitBlockReason(activeRecord, activeReadiness),
    [activeReadiness, activeRecord],
  );
  const activeResultView = useMemo(
    () => inspectConsultationResult(activeRecord, capabilities, board),
    [activeRecord, capabilities, board],
  );
  const activeOpeningView = useMemo(
    () => inspectConsultationOpening(activeRecord, capabilities, board),
    [activeRecord, capabilities, board],
  );

  // 只读状态只取授权、资料、主体、工作空间与套件授权，不携带顾客原话，也不触发语义召回或规划。
  useEffect(() => {
    if (!visible) return;
    if (sharedRefresh) { void sharedRefresh(); return; }
    loadStatus();
    return () => {
      if (statusRequestRef.current) {
        statusRequestRef.current.controller.abort();
        statusRequestRef.current = null;
        setStatusLoading(false);
      }
    };
  }, [visible, loadStatus, statusScopeKey, sharedRefresh]);

  const refreshBoardAfterResult = useCallback((expectedInstanceId: string) => {
    void client.getBoard({}).then((nextBoard) => {
      if (!mountedRef.current) return;
      if (nextBoard.instance_id && expectedInstanceId && nextBoard.instance_id !== expectedInstanceId) {
        latestOnInstanceMismatchRef.current?.(nextBoard.instance_id);
        return;
      }
      latestOnBoardUpdateRef.current?.(nextBoard);
    }).catch(() => {
      // 只读看板刷新失败不覆盖已核对的宿主回执。
    });
  }, [client]);

  const executeStart = useCallback(async (
    id: string,
    frozen: PresalesConsultationFrozenCommand,
  ) => {
    inFlightRef.current.add(id);
    const expectedInstance = frozen.args.expected_backend_instance_id;
    try {
      const out = await client.startGoal(frozen.args, undefined, (opening: PresalesOpening) => {
        if (!mountedRef.current) return;
        const rec = recordsRef.current.find((item) => item.id === id);
        if (!rec || rec.command?.commandId !== frozen.commandId) return;
        if (opening.instance_id !== expectedInstance || opening.command_id !== frozen.commandId) return;
        if (!configRevisionMatchesCurrent(frozen.args.expected_config_revision, scopeRef.current.configRevision, statusRef.current)) return;
        patchRecord(id, { opening });
      });
      if (!mountedRef.current) return;
      const rec = recordsRef.current.find((item) => item.id === id);
      if (!rec || rec.command?.commandId !== frozen.commandId) return;
      if (out.instance_id && out.instance_id !== expectedInstance) {
        latestOnInstanceMismatchRef.current?.(out.instance_id);
        patchRecord(id, { submitting: false, startError: '后台实例已变化，未展示该回执；请在新实例重新核对。' });
        return;
      }
      if (scopeRef.current.instanceId && scopeRef.current.instanceId !== expectedInstance) {
        patchRecord(id, { submitting: false, startError: '会话实例已变化，未把该回执写入当前咨询。' });
        return;
      }
      if (out.command_id && out.command_id !== frozen.commandId) {
        patchRecord(id, {
          submitting: false, uncertain: true,
          startError: `后台回执命令号与本次确认不一致，未确认完整结果。可复用原命令 ${frozen.commandId} 核对，不会改用新命令。`,
        });
        return;
      }
      if (out.workspace?.workspace_id && frozen.args.expected_workspace_id &&
          out.workspace.workspace_id !== frozen.args.expected_workspace_id) {
        patchRecord(id, { submitting: false, startError: '后台回执工作空间与本次确认不一致，未展示该回执。' });
        return;
      }
      if (!configRevisionMatchesCurrent(
        frozen.args.expected_config_revision, scopeRef.current.configRevision, statusRef.current,
        [out.config_revision, out.workspace?.config_revision],
      )) {
        patchRecord(id, { submitting: false, startError: '配置修订已变化，未展示该回执；请按最新状态重新核对后再新建咨询。' });
        return;
      }
      if (!out.goal_id || !out.presales) {
        patchRecord(id, {
          submitting: false, uncertain: true,
          startError: `未确认完整客服结果。可复用原命令 ${frozen.commandId} 核对，不会重复创建目标。`,
        });
        return;
      }
      patchRecord(id, {
        result: out,
        submitting: false,
        startError: '',
        uncertain: false,
      });
      refreshBoardAfterResult(expectedInstance);
    } catch (err: unknown) {
      if (!mountedRef.current) return;
      const rec = recordsRef.current.find((item) => item.id === id);
      if (!rec || rec.command?.commandId !== frozen.commandId) return;
      const msg = sanitizePresalesUserText(err instanceof Error ? err.message : '提交生成失败。');
      if (isUncertainStartError(err)) {
        patchRecord(id, {
          submitting: false,
          uncertain: true,
          startError: `未确认完整执行结果（${msg}）。可复用原命令 ${frozen.commandId} 核查结果，不会重复创建目标或改用新命令。`,
        });
      } else {
        patchRecord(id, {
          submitting: false,
          uncertain: false,
          startError: `未生成草稿：${msg}。已停止，不自动重试；如为预算、授权或范围拒绝，请按宿主提示处理后再新建咨询。`,
        });
      }
    } finally {
      inFlightRef.current.delete(id);
      if (mountedRef.current) {
        const rec = recordsRef.current.find((item) => item.id === id);
        if (rec && rec.command?.commandId === frozen.commandId && rec.submitting) {
          patchRecord(id, { submitting: false });
        }
      }
    }
  }, [client, patchRecord, refreshBoardAfterResult]);

  const submitConsultation = useCallback((id: string) => {
    const rec = recordsRef.current.find((item) => item.id === id);
    if (!rec || rec.command || rec.submitting || inFlightRef.current.has(id)) return;
    const currentScope = scopeRef.current;
    const currentStatus = statusRef.current;
    const readiness = assessReadiness(
      currentScope,
      currentStatus,
      statusLoadingRef.current,
      statusErrorRef.current,
      latestBoardRef.current,
    );
    const reason = submitBlockReason(rec, readiness);
    if (reason) {
      patchRecord(id, { startError: reason });
      return;
    }
    if (!currentStatus || !currentStatus.workspace || !readiness.suiteOption) return;
    const expectedWorkspaceId = currentStatus.workspace.workspace_id.trim();
    const expectedConfigRevision = normalizeConfigRevision(currentStatus.workspace.config_revision);
    if (!expectedWorkspaceId) {
      patchRecord(id, { startError: '尚未取得工作空间身份，未提交。' });
      return;
    }
    if (!configRevisionMatchesCurrent(expectedConfigRevision, currentScope.configRevision, currentStatus)) {
      patchRecord(id, { startError: '配置修订已变化，未提交。' });
      return;
    }
    const materials = currentStatus.materials;
    const built = buildPresalesDemandArgs(
      { ...EMPTY_PRESALES_DEMAND_FORM, interpretObjective: true },
      { materials },
    );
    if (built.error || !built.args) {
      patchRecord(id, { startError: built.error || '尚未取得当前授权资料来源，未提交。' });
      return;
    }
    const title = rec.title.trim();
    const words = rec.words.trim();
    const commandId = newPresalesCommandId('start');
    const baseArgs: Omit<GoalsStartArgs, 'command_id'> = {
      expected_backend_instance_id: currentScope.instanceId,
      expected_workspace_id: expectedWorkspaceId,
      ...(expectedConfigRevision ? { expected_config_revision: expectedConfigRevision } : {}),
      confirmed: true,
      topic_title: title,
      draft: { title, objective: words },
      suite_id: readiness.suiteOption.suite_id,
      suite_revision: readiness.suiteOption.suite_revision,
      presales: built.args,
    };
    const signature = buildGoalStartSignature(baseArgs);
    const frozen: PresalesConsultationFrozenCommand = {
      commandId,
      args: { ...baseArgs, command_id: commandId },
      signature,
      materials,
    };
    patchRecord(id, {
      command: frozen,
      submitting: true,
      startError: '',
      uncertain: false,
      opening: null,
    });
    void executeStart(id, frozen);
  }, [executeStart, patchRecord]);

  const updateGoalAnswer = useCallback(
    (goalId: string, next: PresalesGoalAnswerInput | ((prev: PresalesGoalAnswerInput) => PresalesGoalAnswerInput)) => {
      const goal = latestBoardRef.current?.goals.find((g) => g.id === goalId) ?? null;
      const q = goal?.pending_question ?? null;
      const bound = goal && q && q.question_revision > 0 && q.goal_id === goal.id
        ? { goalId: goal.id, specRevision: goal.spec_revision, questionId: q.id, questionRevision: q.question_revision }
        : null;
      patchGoalState(goalId, (prev) => ({
        ...prev,
        answer: typeof next === 'function' ? next(prev.answer) : { ...next, selectedIds: [...next.selectedIds] },
        answerBinding: bound,
        error: '',
        notice: '',
      }));
    },
    [patchGoalState],
  );

  const updateGoalWords = useCallback((goalId: string, words: string) => {
    patchGoalState(goalId, { words, error: '', notice: '' });
  }, [patchGoalState]);

  const updateGoalReasonDetail = useCallback((goalId: string, reasonDetail: string) => {
    patchGoalState(goalId, { reasonDetail, error: '', notice: '' });
  }, [patchGoalState]);

  const executeGoalAnswer = useCallback(async (
    goalId: string,
    frozen: PresalesGoalAnswerCommand,
  ) => {
    const flightKey = `ans:${goalId}`;
    inFlightRef.current.add(flightKey);
    const configChanged = () => !configRevisionMatchesCurrent(
      frozen.expectedConfigRevision, scopeRef.current.configRevision, statusRef.current,
    );
    try {
      if (configChanged()) {
        patchGoalState(goalId, {
          submitting: false,
          answerPendingMessage: `配置修订已变化，未提交补答。可复用原命令编号 ${frozen.commandId} 核对结果，不会重复提交或冒用其他回执。`,
        });
        return;
      }
      const board = await answerPresalesAndContinue(client, {
        commandId: frozen.commandId,
        goalId: frozen.goalId,
        expectedRevision: frozen.expectedRevision,
        questionId: frozen.questionId,
        questionRevision: frozen.questionRevision,
        selectedIds: frozen.input.selectedIds,
        useCustom: frozen.input.useCustom,
        customText: frozen.input.useCustom ? frozen.input.customText : undefined,
        text: frozen.questionKind === 'text' ? frozen.input.text : undefined,
        skipped: frozen.input.skipped,
      });
      if (!mountedRef.current) return;
      const cur = goalStatesRef.current[goalId];
      if (!cur || cur.answerCommand?.commandId !== frozen.commandId) return;
      if (board.instance_id && board.instance_id !== frozen.instanceId) {
        latestOnInstanceMismatchRef.current?.(board.instance_id);
        patchGoalState(goalId, {
          submitting: false,
          error: '后台实例已变化，未展示该回执；请在新实例重新核对。',
        });
        return;
      }
      if (scopeRef.current.instanceId && scopeRef.current.instanceId !== frozen.instanceId) {
        patchGoalState(goalId, { submitting: false, error: '会话实例已变化，未把该回执写入当前目标。' });
        return;
      }
      const observedWs = board.workspace?.workspace_id;
      if (observedWs && frozen.workspaceId && observedWs !== frozen.workspaceId) {
        patchGoalState(goalId, { submitting: false, error: '后台回执工作空间与本次目标不一致，未展示该回执。' });
        return;
      }
      if (board.receipt?.command_id && board.receipt.command_id !== frozen.commandId) {
        patchGoalState(goalId, {
          submitting: false,
          answerPendingMessage: `后台回执命令号与本次补答不一致，未确认完整结果。可复用原命令 ${frozen.commandId} 核对，不会改用新命令。`,
        });
        return;
      }
      if (board.receipt?.target_id && board.receipt.target_id !== frozen.goalId) {
        patchGoalState(goalId, {
          submitting: false,
          answerPendingMessage: `后台回执目标与本次原目标不一致，未确认完整结果。可复用原命令 ${frozen.commandId} 核对。`,
        });
        return;
      }
      if (!configRevisionMatchesCurrent(
        frozen.expectedConfigRevision, scopeRef.current.configRevision, statusRef.current,
        [board.workspace?.config_revision],
      )) {
        patchGoalState(goalId, {
          submitting: false,
          answerPendingMessage: `配置修订已变化，未使用该回执。可复用原命令编号 ${frozen.commandId} 核对结果，不会重复提交或冒用其他回执。`,
        });
        return;
      }
      latestOnBoardUpdateRef.current?.(board);
      const updatedGoal = board.goals.find((g) => g.id === frozen.goalId);
      const p = board.presales;
      const answerReplyRef = presalesReplyRefFromAnswerReceipt(
        board, frozen.commandId, frozen.goalId, frozen.workspaceId,
      );
      patchGoalState(goalId, {
        submitting: false,
        answerCommand: null,
        answer: { ...EMPTY_GOAL_ANSWER, selectedIds: [] },
        answerBinding: null,
        answerPendingMessage: '',
        error: '',
        notice: p?.status === 'ask_user'
          ? '已记录本项条件，继续补充下一项顾客条件；未改动其他目标。'
          : p?.status === 'draft'
            ? '已生成待人工审核草稿，请核对来源与限制；草稿不会外发。'
            : p?.status === 'no_match'
              ? sanitizePresalesUserText(p.summary || '按当前条件没有可推荐商品，未凑数；可修改条件后重新生成。')
              : (p?.summary ? sanitizePresalesUserText(p.summary) : '已提交补答并继续原目标。'),
        followupStartOut: null,
        lastReceipt: {
          kind: 'answer',
          commandId: frozen.commandId,
          goalId: frozen.goalId,
          goalRevision: updatedGoal?.revision ?? frozen.expectedRevision,
          statusLabel: sanitizePresalesUserText(p?.status_label || p?.status || '已记录答复'),
          summary: sanitizePresalesUserText(p?.summary || ''),
          replayed: Boolean(board.receipt?.replayed),
          materials: p?.materials,
          answerReplyRef,
        },
      });
    } catch (err: unknown) {
      if (!mountedRef.current) return;
      const cur = goalStatesRef.current[goalId];
      if (!cur || cur.answerCommand?.commandId !== frozen.commandId) return;
      const msg = sanitizePresalesUserText(formatProblemNotice(err, '补答并继续生成草稿失败。'));
      if (isUncertainCommandError(err)) {
        patchGoalState(goalId, {
          submitting: false,
          error: '',
          answerPendingMessage: `未收到后台回执（${msg}）。可复用原命令编号 ${frozen.commandId} 核对结果，不会重复提交或冒用其他目标的回执。`,
        });
        return;
      }
      patchGoalState(goalId, {
        submitting: false,
        answerCommand: null,
        answerPendingMessage: '',
        error: msg,
      });
      const code = (err as { code?: string } | null)?.code?.toLowerCase?.() ?? '';
      if (isBackendChangedError(err)) {
        patchGoalState(goalId, (prev) => ({ ...prev, notice: '后台实例已变化，请刷新后重新核对原目标。' }));
      } else if (
        code.includes('revision') || code === 'invalidstate' || code === 'conflict' || code === 'notfound' ||
        code === 'registrationchanged'
      ) {
        patchGoalState(goalId, (prev) => ({
          ...prev,
          notice: '目标已被另一端更新或配置已变化，本次旧补答未生效；你的输入已保留，请核对最新待答项后再提交。',
        }));
        refreshBoardAfterResult(frozen.instanceId);
      }
    } finally {
      inFlightRef.current.delete(flightKey);
      if (mountedRef.current) {
        const cur = goalStatesRef.current[goalId];
        if (cur?.submitting && cur.answerCommand?.commandId === frozen.commandId) {
          patchGoalState(goalId, { submitting: false });
        }
      }
    }
  }, [client, patchGoalState, refreshBoardAfterResult]);

  const submitGoalAnswer = useCallback((goalId: string) => {
    const flightKey = `ans:${goalId}`;
    const state = goalStatesRef.current[goalId] ?? emptyGoalEditState();
    if (state.submitting || state.answerCommand || inFlightRef.current.has(flightKey)) return;
    const currentScope = scopeRef.current;
    const board = latestBoardRef.current;
    const goal = board?.goals.find((g) => g.id === goalId && g.suite?.suite_id === PRESALES_SUIT_ID) ?? null;
    const q = goal?.pending_question ?? null;
    const fail = (message: string) => patchGoalState(goalId, { error: message, notice: '' });
    if (!goal || !q) return fail('当前原目标没有待答问题。');
    if (!isPresalesClarifyQuestion(goal)) return fail('只有普通澄清题可直接补答；评分或待审批请按原目标处理。');
    if (goal.current_task?.pending_approval) return fail('该原目标有待审批事项，请先在原目标完成审批，本页不自动处理或重开。');
    if (!currentScope.instanceId) return fail('尚未取得后台实例身份，未提交补答。');
    if (!currentScope.capabilities || currentScope.capabilities.functions.includes('ui.board.apply')) {
      // 能力未取到时按工作台同口径保守放行，由宿主写守卫校验。
    } else return fail('当前会话没有看板写权限，无法提交补答。');
    const readiness = assessReadiness(
      currentScope, statusRef.current, statusLoadingRef.current, statusErrorRef.current, board,
    );
    if (!readiness.ready) return fail(`尚未就绪：${readiness.gaps[0]}`);
    if (!q.question_revision || q.question_revision <= 0 || q.goal_id !== goal.id ||
        !state.answerBinding || state.answerBinding.goalId !== goal.id ||
        state.answerBinding.specRevision !== goal.spec_revision ||
        state.answerBinding.questionId !== q.id ||
        state.answerBinding.questionRevision !== q.question_revision) {
      return fail('题面已更新或尚未绑定当前问题；请重新填写后再提交，旧值不会自动提交。');
    }
    const inputProblem = answerInputProblem(q, state.answer);
    if (inputProblem) return fail(inputProblem);
    const workspaceId = statusRef.current?.workspace?.workspace_id?.trim() || currentScope.workspaceId || '';
    if (!workspaceId) return fail('尚未取得工作空间身份，未提交补答。');
    const configRevision = normalizeConfigRevision(statusRef.current?.workspace?.config_revision);
    const frozen: PresalesGoalAnswerCommand = {
      commandId: newPresalesCommandId('ans'),
      instanceId: currentScope.instanceId,
      workspaceId,
      goalId: goal.id,
      expectedRevision: goal.revision,
      questionId: q.id,
      questionRevision: q.question_revision,
      questionKind: q.kind,
      expectedConfigRevision: configRevision,
      input: { ...state.answer, selectedIds: [...state.answer.selectedIds] },
    };
    patchGoalState(goalId, (prev) => ({
      ...prev,
      answerCommand: frozen,
      submitting: true,
      answerPendingMessage: '',
      error: '',
      notice: '',
      lastReceipt: prev.lastReceipt ? { ...prev.lastReceipt, answerReplyRef: null } : null,
    }));
    void executeGoalAnswer(goalId, frozen);
  }, [executeGoalAnswer, patchGoalState]);

  const retryGoalAnswer = useCallback((goalId: string) => {
    const state = goalStatesRef.current[goalId];
    const frozen = state?.answerCommand;
    if (!frozen || state.submitting || inFlightRef.current.has(`ans:${goalId}`)) return;
    patchGoalState(goalId, { submitting: true, answerPendingMessage: '', error: '' });
    void executeGoalAnswer(goalId, frozen);
  }, [executeGoalAnswer, patchGoalState]);

  const executeGoalFollowup = useCallback(async (
    goalId: string,
    frozen: PresalesGoalFollowupCommand,
  ) => {
    const flightKey = `reopen:${goalId}`;
    inFlightRef.current.add(flightKey);
    let pending = frozen;
    const configChanged = () => !configRevisionMatchesCurrent(
      pending.expectedConfigRevision, scopeRef.current.configRevision, statusRef.current,
    );
    try {
      if (configChanged()) {
        patchGoalState(goalId, {
          submitting: false,
          ...(pending.reopenedGoal ? {} : { followupCommand: null }),
          followupPendingMessage: '',
          error: '配置修订已变化，未提交续问；请按最新状态重新核对后确认。',
        });
        return;
      }
      if (!pending.reopenedGoal) {
        const reopenedBoard = await reopenPresalesGoal(client, {
          commandId: pending.commandId,
          goalId: pending.goalId,
          expectedRevision: pending.expectedRevision,
          reason: pending.reason,
          objective: pending.objective,
          presales: pending.presales,
          withdrawActiveDraft: true,
        });
        if (!mountedRef.current) return;
        if (reopenedBoard.instance_id && reopenedBoard.instance_id !== pending.instanceId) {
          latestOnInstanceMismatchRef.current?.(reopenedBoard.instance_id);
          patchGoalState(goalId, {
            submitting: false,
            error: '后台实例已变化，重开回执未展示；请在新实例重新核对原目标，不会向错误实例续跑。',
          });
          return;
        }
        if (scopeRef.current.instanceId && scopeRef.current.instanceId !== pending.instanceId) {
          patchGoalState(goalId, { submitting: false, error: '会话实例已变化，未把重开回执写入当前目标。' });
          return;
        }
        const observedWs = reopenedBoard.workspace?.workspace_id;
        if (observedWs && pending.expectedWorkspaceId && observedWs !== pending.expectedWorkspaceId) {
          patchGoalState(goalId, { submitting: false, error: '重开回执工作空间与本次原目标不一致，未展示该回执。' });
          return;
        }
        if (reopenedBoard.receipt?.command_id && reopenedBoard.receipt.command_id !== pending.commandId) {
          patchGoalState(goalId, {
            submitting: false,
            followupPendingMessage: `重开回执命令号与本次确认不一致，未确认完整结果。可复用原命令 ${pending.commandId} 核对，不会改用新命令。`,
          });
          return;
        }
        if (reopenedBoard.receipt?.target_id && reopenedBoard.receipt.target_id !== pending.goalId) {
          patchGoalState(goalId, {
            submitting: false,
            followupPendingMessage: `重开回执目标与本次原目标不一致，未确认完整结果。可复用原命令 ${pending.commandId} 核对。`,
          });
          return;
        }
        if (!configRevisionMatchesCurrent(
          pending.expectedConfigRevision, scopeRef.current.configRevision, statusRef.current,
          [reopenedBoard.workspace?.config_revision],
        )) {
          patchGoalState(goalId, {
            submitting: false,
            followupPendingMessage: '',
            error: '配置修订已变化，未继续派生启动新稿；重开可能已生效，请刷新核对原目标后重新确认。',
            notice: '原待审稿可能已撤回，历史已答评分保留；请按最新状态重新核对。',
          });
          refreshBoardAfterResult(pending.instanceId);
          return;
        }
        latestOnBoardUpdateRef.current?.(reopenedBoard);
        const updatedGoal = reopenedBoard.goals.find((g) => g.id === pending.goalId);
        if (!updatedGoal) {
          patchGoalState(goalId, {
            submitting: false,
            error: '',
            notice: '重开已受理但未在看板找到原目标；历史记录已保留，请复用原命令核对后重新确认。',
            followupPendingMessage: `重开已受理但未找到原目标快照，可复用原命令编号 ${pending.commandId} 核对，不会重复撤稿或取消其他目标评分。`,
          });
          refreshBoardAfterResult(pending.instanceId);
          return;
        }
        pending = { ...pending, reopenedGoal: updatedGoal };
        patchGoalState(goalId, (prev) => ({ ...prev, followupCommand: pending, followupStartOut: null }));
      }

      if (configChanged()) {
        patchGoalState(goalId, {
          submitting: false,
          followupPendingMessage: '',
          error: '配置修订已变化，未继续派生启动新稿；请按最新状态重新核对后确认。',
        });
        return;
      }
      const targetGoal = pending.reopenedGoal!;
      const startArgs = buildExistingGoalStartArgs(
        targetGoal, pending.startCommandId, pending.instanceId,
        pending.expectedWorkspaceId, pending.expectedConfigRevision,
        pending.presales, pending.objective,
      );
      const startOut = await startPresalesWorkflowGoal(client, startArgs);
      if (!mountedRef.current) return;
      const cur = goalStatesRef.current[goalId];
      if (!cur || cur.followupCommand?.commandId !== pending.commandId) return;
      if (startOut.instance_id && startOut.instance_id !== pending.instanceId) {
        latestOnInstanceMismatchRef.current?.(startOut.instance_id);
        patchGoalState(goalId, {
          submitting: false,
          error: '后台实例已变化，启动回执未展示；旧待审稿已撤回，历史与已答评分保留。',
        });
        return;
      }
      if (scopeRef.current.instanceId && scopeRef.current.instanceId !== pending.instanceId) {
        patchGoalState(goalId, { submitting: false, error: '会话实例已变化，未把启动回执写入当前目标。' });
        return;
      }
      if (startOut.command_id && startOut.command_id !== pending.startCommandId) {
        patchGoalState(goalId, {
          submitting: false,
          error: '',
          followupPendingMessage: `启动回执命令号与派生启动命令不一致，未确认完整结果。请复用原派生启动命令 ${pending.startCommandId} 核对原命令来路，不会换新命令或重复撤稿。`,
        });
        return;
      }
      if (startOut.workspace?.workspace_id && pending.expectedWorkspaceId &&
          startOut.workspace.workspace_id !== pending.expectedWorkspaceId) {
        patchGoalState(goalId, {
          submitting: false,
          error: '',
          followupPendingMessage: `启动回执工作空间与本次确认不一致，未确认完整结果。请复用原派生启动命令 ${pending.startCommandId} 核对。`,
        });
        return;
      }
      if (!startOut.goal_id || startOut.goal_id !== pending.goalId) {
        patchGoalState(goalId, {
          submitting: false,
          error: '',
          followupPendingMessage: `启动回执目标与本次原目标不一致，未确认完整结果。重开已生效，请复用原派生启动命令 ${pending.startCommandId} 核对原命令来路，不会另建目标。`,
        });
        return;
      }
      if (!configRevisionMatchesCurrent(
        pending.expectedConfigRevision, scopeRef.current.configRevision, statusRef.current,
        [startOut.config_revision, startOut.workspace?.config_revision],
      )) {
        patchGoalState(goalId, {
          submitting: false,
          followupPendingMessage: '',
          error: '配置修订已变化，未展示启动回执；请按最新状态重新核对原目标后确认。',
        });
        refreshBoardAfterResult(pending.instanceId);
        return;
      }
      if (!startOut.presales) {
        patchGoalState(goalId, {
          submitting: false,
          error: '',
          followupPendingMessage: `未确认完整客服结果。重开已生效，旧待审稿已撤回；请复用原派生启动命令 ${pending.startCommandId} 核对原命令来路，不会重复撤稿或另建目标。`,
        });
        refreshBoardAfterResult(pending.instanceId);
        return;
      }
      const p = startOut.presales;
      const dlvVer = p.delivery?.version;
      patchGoalState(goalId, {
        submitting: false,
        followupCommand: null,
        followupPendingMessage: '',
        words: '',
        reasonDetail: '',
        error: '',
        notice: p.status === 'draft'
          ? `已在原目标重开并生成新版待审草稿${dlvVer ? `（v${dlvVer}）` : ''}；宿主按现行规则撤回旧待审稿并取消本目标旧稿未答评分（如有），历史已答评分与采纳/退回记录保留；草稿不会外发。`
          : p.status === 'ask_user'
            ? '已重开原目标，条件仍不完整，请在原问题补答；旧待审稿已撤回，历史已答评分保留。'
            : p.status === 'no_match'
              ? sanitizePresalesUserText(p.summary || '按顾客续话查证后没有满足条件的商品，未放宽条件或凑数；旧待审稿已撤回，历史已答评分保留。')
              : p.status === 'needs_materials'
                ? sanitizePresalesUserText(p.summary || '单店资料待补齐，未生成草稿；旧待审稿已撤回，历史已答评分保留。')
                : (p.summary ? sanitizePresalesUserText(p.summary) : '已在原目标重开并提交宿主核对。'),
        followupStartOut: startOut,
        lastReceipt: {
          kind: 'followup',
          commandId: pending.commandId,
          startCommandId: pending.startCommandId,
          goalId: pending.goalId,
          goalRevision: startOut.goal_revision,
          statusLabel: sanitizePresalesUserText(p.status_label || p.status || '已提交'),
          summary: sanitizePresalesUserText(p.summary || ''),
          replayed: Boolean(startOut.replayed),
          materials: p.materials,
        },
      });
      refreshBoardAfterResult(pending.instanceId);
    } catch (err: unknown) {
      if (!mountedRef.current) return;
      const cur = goalStatesRef.current[goalId];
      if (!cur || cur.followupCommand?.commandId !== pending.commandId) return;
      const reopenedAlready = Boolean(pending.reopenedGoal);
      const msg = sanitizePresalesUserText(formatProblemNotice(err, '在原目标续问/更正失败。'));
      const uncertain = isUncertainStartError(err) || isUncertainCommandError(err);
      if (uncertain) {
        patchGoalState(goalId, {
          submitting: false,
          error: '',
          notice: reopenedAlready
            ? '原待审稿已撤回，历史已答评分保留；新版草稿启动回执尚未确认，可按原派生启动命令核对。'
            : cur.notice,
          followupPendingMessage: reopenedAlready
            ? `重开已生效（目标修订 r${pending.reopenedGoal!.revision}），但未收到启动回执（${msg}）。请复用原派生启动命令 ${pending.startCommandId} 核对原命令来路，不会重复撤稿、取消其他目标评分或新建目标。`
            : `未收到重开回执（${msg}）。可复用原命令编号 ${pending.commandId} 核对，不会重复撤稿、取消其他目标评分或另建目标。`,
        });
        if (reopenedAlready) refreshBoardAfterResult(pending.instanceId);
        return;
      }
      const code = (err as { code?: string } | null)?.code?.toLowerCase?.() ?? '';
      patchGoalState(goalId, {
        submitting: false,
        followupCommand: null,
        followupPendingMessage: '',
        error: msg,
        notice: reopenedAlready
          ? '原旧待审稿已撤回，但新版草稿生成失败；历史版本、依据与已答评分保留，请核对最新状态后重新确认。'
          : (code.includes('revision') || code === 'invalidstate' || code === 'conflict' || code === 'notfound' ||
            code === 'registrationchanged'
            ? '目标、配置或资料状态已变化，本次重开未生效；你的续话已保留，请重新核对后确认。'
            : cur.notice),
      });
      if (reopenedAlready) {
        refreshBoardAfterResult(pending.instanceId);
      } else if (
        code.includes('revision') || code === 'invalidstate' || code === 'conflict' || code === 'notfound' ||
        code === 'registrationchanged'
      ) {
        refreshBoardAfterResult(pending.instanceId);
      }
      if (isBackendChangedError(err) && scopeRef.current.instanceId !== pending.instanceId) {
        latestOnInstanceMismatchRef.current?.(pending.instanceId);
      }
    } finally {
      inFlightRef.current.delete(flightKey);
      if (mountedRef.current) {
        const cur = goalStatesRef.current[goalId];
        if (cur?.submitting && cur.followupCommand?.commandId === frozen.commandId) {
          patchGoalState(goalId, { submitting: false });
        }
      }
    }
  }, [client, patchGoalState, refreshBoardAfterResult]);

  const submitGoalFollowup = useCallback((goalId: string) => {
    const flightKey = `reopen:${goalId}`;
    const state = goalStatesRef.current[goalId] ?? emptyGoalEditState();
    if (inFlightRef.current.has(flightKey) || state.submitting) return;
    const fail = (message: string) => patchGoalState(goalId, { error: message, notice: '' });
    if (state.followupCommand) {
      return fail(`已有待核对的本轮续问命令 ${state.followupCommand.reopenedGoal ? state.followupCommand.startCommandId : state.followupCommand.commandId}，请先复用原命令核对，不会重复派发。`);
    }
    const currentScope = scopeRef.current;
    const board = latestBoardRef.current;
    const goal = board?.goals.find((g) => g.id === goalId && g.suite?.suite_id === PRESALES_SUIT_ID) ?? null;
    if (!goal) return fail('所选原目标已不在当前看板，请重新选择。');
    if (goal.pending_question && isPresalesClarifyQuestion(goal)) {
      return fail('当前原目标有待澄清问题，请先提交普通补答；普通澄清不进入重开撤稿或取消待答评分分支。');
    }
    if (goal.current_task?.pending_approval) {
      return fail('该原目标有待审批事项，请先在原目标处理审批；本页不自动批准、取消或重开。');
    }
    if (goal.pending_question && !isPresalesClarifyQuestion(goal) && goal.pending_question.kind !== 'score') {
      return fail('当前原目标有待处理事项，请按原目标处理；本页只接普通澄清补答、续问与更正。');
    }
    if (!currentScope.instanceId) return fail('尚未取得后台实例身份，未提交续问。');
    if (currentScope.capabilities && !currentScope.capabilities.functions.includes('ui.board.apply')) {
      return fail('当前会话没有看板写权限，无法提交续问。');
    }
    const readiness = assessReadiness(
      currentScope, statusRef.current, statusLoadingRef.current, statusErrorRef.current, board,
    );
    if (!readiness.ready) return fail(`尚未就绪：${readiness.gaps[0]}`);
    const currentStatus = statusRef.current;
    const materials = currentStatus?.materials ?? null;
    const workspaceId = currentStatus?.workspace?.workspace_id?.trim() || currentScope.workspaceId || '';
    const configRevision = normalizeConfigRevision(currentStatus?.workspace?.config_revision);
    if (!currentStatus?.workspace || !workspaceId || !materials) {
      return fail('尚未取得工作空间或当前授权资料，未提交续问。');
    }
    const objective = state.words.trim();
    if (!objective) return fail('请先填写本轮顾客续话或更正内容（顾客原话）。');
    if (new TextEncoder().encode(objective).length > 4096) {
      return fail('本轮顾客续话最多 4096 字节，请精简后重新确认。');
    }
    const built = buildPresalesDemandArgs(
      { ...EMPTY_PRESALES_DEMAND_FORM, interpretObjective: true },
      { materials },
    );
    if (built.error || !built.args) return fail(built.error || '尚未取得当前授权资料来源，未提交续问。');
    const storeErr = checkStoreBinding(materials, null);
    if (storeErr) return fail(storeErr);
    const detail = state.reasonDetail.trim();
    const reason = detail ? `客服提交本轮续问：${detail}` : '客服提交本轮续问';
    const commandId = newPresalesCommandId('reopen');
    const frozen: PresalesGoalFollowupCommand = {
      commandId,
      startCommandId: deriveGoalStartCommandId(commandId),
      instanceId: currentScope.instanceId,
      expectedWorkspaceId: workspaceId,
      expectedConfigRevision: configRevision,
      goalId: goal.id,
      topicId: goal.topic_id,
      title: goal.title,
      constraints: goal.constraints ? [...goal.constraints] : undefined,
      acceptance: goal.acceptance ? [...goal.acceptance] : undefined,
      expectedRevision: goal.revision,
      objective,
      reason,
      presales: built.args,
      suiteId: readiness.suiteOption?.suite_id || PRESALES_SUIT_ID,
      suiteRevision: readiness.suiteOption?.suite_revision || '2',
      materials: { ...materials },
      reopenedGoal: null,
    };
    patchGoalState(goalId, {
      followupCommand: frozen,
      submitting: true,
      followupPendingMessage: '',
      error: '',
      notice: '',
    });
    void executeGoalFollowup(goalId, frozen);
  }, [executeGoalFollowup, patchGoalState]);

  const retryGoalFollowup = useCallback((goalId: string) => {
    const state = goalStatesRef.current[goalId];
    const frozen = state?.followupCommand;
    if (!frozen || state.submitting || inFlightRef.current.has(`reopen:${goalId}`)) return;
    patchGoalState(goalId, { submitting: true, followupPendingMessage: '', error: '' });
    void executeGoalFollowup(goalId, frozen);
  }, [executeGoalFollowup, patchGoalState]);

  const retryCommand = useCallback((id: string) => {
    const rec = recordsRef.current.find((item) => item.id === id);
    if (!rec?.command || rec.submitting || rec.result || inFlightRef.current.has(id)) return;
    if (!configRevisionMatchesCurrent(rec.command.args.expected_config_revision, scopeRef.current.configRevision, statusRef.current)) {
      patchRecord(id, { startError: '配置修订已变化，未重试原命令；请按最新状态重新核对后再新建咨询。' });
      return;
    }
    patchRecord(id, { submitting: true, startError: '', uncertain: false });
    void executeStart(id, rec.command);
  }, [executeStart, patchRecord]);

  const canBoardApply = !capabilities || capabilities.functions.includes('ui.board.apply');
  const goalList = useMemo(
    () => (board?.goals ?? []).filter((g) => g.suite?.suite_id === PRESALES_SUIT_ID),
    [board],
  );
  const selectedGoal = useMemo(
    () => goalList.find((g) => g.id === selectedGoalId) ?? null,
    [goalList, selectedGoalId],
  );
  const selectedGoalState = selectedGoal
    ? (goalStates[selectedGoal.id] ?? emptyGoalEditState())
    : null;
  const activeGoalState = activeRecord?.result?.goal_id
    ? (goalStates[activeRecord.result.goal_id] ?? null)
    : null;
  const selectedGoalResultView = useMemo(
    () => inspectGoalResult(
      selectedGoal, capabilities,
      selectedGoalState?.followupCommand?.materials ?? selectedGoalState?.lastReceipt?.materials ?? status?.materials ?? null,
      Boolean(selectedGoalState?.followupCommand),
    ),
    [selectedGoal, capabilities, selectedGoalState?.followupCommand?.materials,
      selectedGoalState?.lastReceipt?.materials, status?.materials],
  );
  const selectedGoalAnswerBlockReason = useMemo(() => {
    if (!selectedGoal || !selectedGoalState) return '请先显式选择已授权客服目标。';
    if (selectedGoalState.submitting || selectedGoalState.answerCommand) {
      return selectedGoalState.submitting
        ? '补答已冻结并提交中，不会重复派发。'
        : '补答命令已冻结待核对，请复用原命令核对。';
    }
    if (!canBoardApply) return '当前会话没有看板写权限，无法提交补答。';
    if (selectedGoal.current_task?.pending_approval) return '该原目标有待审批事项，请先在原目标完成审批。';
    if (!selectedGoal.pending_question || !isPresalesClarifyQuestion(selectedGoal)) {
      return '当前原目标没有可直接补答的普通澄清题。';
    }
    if (!activeReadiness.ready) return `尚未就绪：${activeReadiness.gaps[0]}`;
    return answerInputProblem(selectedGoal.pending_question, selectedGoalState.answer);
  }, [activeReadiness, canBoardApply, selectedGoal, selectedGoalState]);
  const selectedGoalFollowupBlockReason = useMemo(() => {
    if (!selectedGoal || !selectedGoalState) return '请先显式选择已授权客服目标。';
    if (selectedGoalState.submitting || selectedGoalState.followupCommand) {
      return selectedGoalState.submitting
        ? '本轮续问已冻结并提交中，不会重复派发。'
        : '本轮续问命令已冻结待核对，请复用原命令核对。';
    }
    if (!canBoardApply) return '当前会话没有看板写权限，无法提交续问。';
    if (selectedGoal.current_task?.pending_approval) {
      return '该原目标有待审批事项，请先在原目标处理审批；本页不自动批准、取消或重开。';
    }
    if (selectedGoal.pending_question && isPresalesClarifyQuestion(selectedGoal)) {
      return '当前原目标有待澄清问题，请先提交普通补答；普通澄清不进入重开撤稿或取消待答评分分支。';
    }
    if (selectedGoal.pending_question && selectedGoal.pending_question.kind !== 'score') {
      return '当前原目标有待处理事项，请按原目标处理；本页只接普通澄清补答、续问与更正。';
    }
    if (!activeReadiness.ready) return `尚未就绪：${activeReadiness.gaps[0]}`;
    const words = selectedGoalState.words.trim();
    if (!words) return '请先填写本轮顾客续话或更正内容（顾客原话）。';
    if (new TextEncoder().encode(words).length > 4096) return '本轮顾客续话最多 4096 字节，请精简后重新确认。';
    return '';
  }, [activeReadiness, canBoardApply, selectedGoal, selectedGoalState]);

  return {
    records,
    activeId,
    activeRecord,
    activeReadiness,
    activeBlockReason,
    activeResultView,
    activeOpeningView,
    canSubmit: Boolean(activeRecord && !activeBlockReason && !activeRecord.command && !activeRecord.submitting),
    createNewConsultation,
    selectConsultation,
    prepareEntry,
    updateWords,
    updateTitle,
    clearDraft,
    refreshStatus,
    submitConsultation,
    retryCommand,
    canBoardApply,
    selectedGoalId,
    goalList,
    selectedGoal,
    selectedGoalState,
    activeGoalState,
    selectedGoalResultView,
    selectedGoalAnswerBlockReason,
    selectedGoalFollowupBlockReason,
    selectGoal,
    updateGoalAnswer,
    updateGoalWords,
    updateGoalReasonDetail,
    submitGoalAnswer,
    retryGoalAnswer,
    submitGoalFollowup,
    retryGoalFollowup,
  };
}

export type PresalesConsultationController = ReturnType<typeof usePresalesConsultationController>;
