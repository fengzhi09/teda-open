import {
  useCallback,
  useEffect,
  useMemo,
  useRef,
  useState,
  type Dispatch,
  type SetStateAction,
} from 'react';
import { nextCommandId, normalizeProblemCode, WebAPIError, type TedaWebClient } from '../api/client';
import type { BoardQuestion, BudgetQuote, ChatDraftAnswer, ChatOut } from '../api/types';
import {
  buildDraftAnswer,
  buildDraftCancelAnswer,
  DRAFT_QUESTION_BUDGET_QUEUE_REASON,
  DRAFT_QUESTION_REJECTED_QUEUE_REASON,
  DRAFT_QUESTION_UNCERTAIN_QUEUE_REASON,
  draftQuestionKey,
  draftQuestionOwnerKey,
  type DraftQuestionBinding,
  inspectChatDraftQuestion,
  inspectDraftQuestion,
  isDraftQuestionBlockingInspection,
} from './draftQuestionUtils';
import {
  isBackendChangedError,
  isDefinitiveRejectionError,
  isUncertainCommandError,
} from '../t55/pendingUtils';
import {
  EMPTY_QUESTION_DRAFT,
  isQuestionExpiredAt,
  type QuestionAnswerDraft,
} from '../t55/questionUtils';

export interface FrozenDraftSendArgs {
  conversation_ref: string;
  agent_ref: string;
  command_id: string;
  expected_backend_instance_id: string;
  budget_approval?: string;
  goal_id?: string;
}

export interface UncertainDraftAnswer {
  /** 稳定题键（实例 + 对话 + 作用域 + 题号 + 修订），不含可能晚到的工作区/顾问 */
  itemKey: string;
  instanceId: string;
  workspaceId: string;
  /** 本机待答归属作用域（选中目标）；仅用于判断上下文是否仍是同一题，不发送给后台 */
  scopeKey: string;
  /** 归属补齐后的顾问引用；冻结发送参数仍以 frozenArgs.agent_ref 为准 */
  agentRef: string;
  commandId: string;
  frozenArgs: FrozenDraftSendArgs;
  answer: ChatDraftAnswer;
  summaryLabel: string;
  reason: string;
  verifiedAt?: string;
  verifiedStillPending?: boolean;
  verifiedSummary?: string;
}

export interface UseDraftQuestionOptions {
  client: TedaWebClient;
  sessionInstanceId: string;
  workspaceId?: string;
  scopeKey: string;
  conversationRef: string;
  agentRef: string;
  chat: ChatOut | null;
  goalId?: string | null;
  canChat: boolean;
  /** 普通消息发送是否在途；答题提交与普通发送互斥，避免同会话并发写入 */
  chatSending: boolean;
  onChatUpdate: (out: ChatOut) => void;
  onNotice: (message: string) => void;
  onPauseQueue: (scopeKey: string, reason: string) => void;
  onInstanceMismatch: (observedInstanceId: string) => void;
  /** 提交超时（毫秒），默认与 TUI chatSendTimeout 一致的 60 秒 */
  requestTimeoutMs?: number;
}

export interface DraftQuestionController {
  inspection: ReturnType<typeof inspectDraftQuestion>;
  binding: DraftQuestionBinding | null;
  answerDraft: QuestionAnswerDraft;
  setAnswerDraft: Dispatch<SetStateAction<QuestionAnswerDraft>>;
  submitting: boolean;
  uncertain: UncertainDraftAnswer | null;
  errorMessage: string;
  budgetQuote: BudgetQuote | null;
  active: boolean;
  blocksQueue: boolean;
  shouldPoll: boolean;
  rejectedReason: string;
  submitAnswer: () => void;
  cancelQuestion: (reason?: string) => void;
  verifyReadOnly: () => Promise<void>;
  retrySameCommand: () => void;
  confirmBudgetAndResend: () => void;
  declineBudget: () => void;
  collapse: () => void;
  expand: () => void;
  expanded: boolean;
  resetOnLogout: () => void;
}

interface PendingBudgetSend {
  /** 稳定题键，与 uncertain/横幅共用；不含可能晚到的工作区/顾问 */
  itemKey: string;
  instanceId: string;
  workspaceId: string;
  scopeKey: string;
  /** 归属补齐后的顾问引用；args.agent_ref 仍是冻结发送参数 */
  agentRef: string;
  args: FrozenDraftSendArgs;
  answer: ChatDraftAnswer;
  summaryLabel: string;
}

interface InFlightDraftMeta {
  /** 稳定题键，与 uncertain/预算凭据共用 */
  itemKey: string;
  instanceId: string;
  workspaceId: string;
  scopeKey: string;
  /** 归属补齐后的顾问引用；args.agent_ref 仍是冻结发送参数 */
  agentRef: string;
  args: FrozenDraftSendArgs;
  answer: ChatDraftAnswer;
  summaryLabel: string;
}

function isStateConflictRejection(err: unknown): boolean {
  if (!(err instanceof WebAPIError)) return false;
  const code = normalizeProblemCode(err.code);
  return (
    code === 'conflict' ||
    code === 'revisionmismatch' ||
    code === 'invalidstate' ||
    code === 'notfound'
  );
}

interface DraftQuestionIdentity {
  instanceId: string;
  workspaceId: string;
  conversationRef: string;
  agentRef: string;
  scopeKey: string;
}

interface DraftQuestionContextIdentity extends DraftQuestionIdentity {
  questionId: string;
  questionRevision: number;
}

const DEFAULT_AGENT_REF = 'default';

/** default/空顾问表示“尚未解析”，不能参与已知切换判定。 */
function isResolvedAgentRef(ref: string): boolean {
  return Boolean(ref) && ref !== DEFAULT_AGENT_REF;
}

function identityOf(
  item: { instanceId: string; workspaceId: string; scopeKey: string },
  conversationRef: string,
  agentRef: string,
): DraftQuestionIdentity {
  return {
    instanceId: item.instanceId,
    workspaceId: item.workspaceId,
    conversationRef,
    agentRef,
    scopeKey: item.scopeKey,
  };
}

function contextOf(
  identity: DraftQuestionIdentity,
  questionId: string,
  questionRevision: number,
): DraftQuestionContextIdentity {
  return { ...identity, questionId, questionRevision };
}

function bindingIdentity(binding: DraftQuestionBinding): DraftQuestionIdentity {
  return identityOf(binding, binding.conversationRef, binding.agentRef);
}

/**
 * 已知归属切换判定：只比较双方都已知的字段。
 * 空工作区、default 顾问属于“尚未解析”，不能当成任意归属；只有已知值不同才算真实切换。
 * compareScope=false 用于“同一上下文内切换目标”，此时目标键变化但锁必须保留。
 */
function isSameDraftQuestionOwner(
  item: DraftQuestionIdentity,
  owner: DraftQuestionIdentity,
  compareScope: boolean,
): boolean {
  if (compareScope && item.scopeKey !== owner.scopeKey) return false;
  if (item.instanceId && owner.instanceId && item.instanceId !== owner.instanceId) return false;
  if (item.workspaceId && owner.workspaceId && item.workspaceId !== owner.workspaceId) return false;
  if (
    item.conversationRef &&
    owner.conversationRef &&
    item.conversationRef !== owner.conversationRef
  ) {
    return false;
  }
  if (
    isResolvedAgentRef(item.agentRef) &&
    isResolvedAgentRef(owner.agentRef) &&
    item.agentRef !== owner.agentRef
  ) {
    return false;
  }
  return true;
}

/**
 * 记住每个归属字段最后一次已知的取值。
 * 已知值回退为未知（空工作区、default 顾问）只是暂时解析不到，不能当成“另一归属”而清空作答，
 * 也不能在稍后补齐成另一个已知值时被误判成“从未切换”。
 */
function mergeKnownIdentity(
  prev: DraftQuestionIdentity,
  next: DraftQuestionIdentity,
): DraftQuestionIdentity {
  return {
    instanceId: next.instanceId || prev.instanceId,
    workspaceId: next.workspaceId || prev.workspaceId,
    conversationRef: next.conversationRef || prev.conversationRef,
    agentRef: isResolvedAgentRef(next.agentRef) ? next.agentRef : prev.agentRef,
    scopeKey: next.scopeKey || prev.scopeKey,
  };
}

/**
 * 判断在途提交或未确认回执是否仍属于当前展示的同一道待答问题。
 * 首次加载时工作区编号、对话引用与默认顾问可能晚于问题本身到达（此前为空或 default）；
 * 这类“由未知补齐为已知”不是上下文切换，不能据此清空用户已选答案、重新展开面板或中止在途提交。
 */
function isSameDraftQuestionContext(
  item: DraftQuestionContextIdentity,
  binding: DraftQuestionBinding | null,
): boolean {
  if (!binding) return false;
  if (
    item.questionId !== binding.questionId ||
    item.questionRevision !== binding.questionRevision
  ) {
    return false;
  }
  return isSameDraftQuestionOwner(item, bindingIdentity(binding), true);
}

/**
 * 每题交互状态（展开、已选答案、错误、预算确认、未确认回执）的稳定键。
 * 不含工作区编号与顾问引用：这两项在首次加载时可能晚于问题到达（此前为空/default），
 * 若纳入键会导致归属信息晚到时把用户刚收起或刚选择的状态当成“另一道题”而重置，
 * 也会让未确认回执与预算凭据从面板上消失。
 */
function draftQuestionStateKey(binding: DraftQuestionBinding): string {
  return [
    binding.instanceId,
    binding.conversationRef,
    binding.scopeKey,
    binding.questionId,
    String(binding.questionRevision),
  ].join('\u0000');
}

function uncertainIdentity(item: UncertainDraftAnswer): DraftQuestionIdentity {
  return identityOf(item, item.frozenArgs.conversation_ref, item.agentRef);
}

function uncertainContext(item: UncertainDraftAnswer): DraftQuestionContextIdentity {
  return contextOf(
    uncertainIdentity(item),
    String(item.answer.question_id ?? ''),
    Number(item.answer.question_revision ?? 0),
  );
}

function inFlightContext(item: InFlightDraftMeta): DraftQuestionContextIdentity {
  return contextOf(
    identityOf(item, item.args.conversation_ref, item.agentRef),
    String(item.answer.question_id ?? ''),
    Number(item.answer.question_revision ?? 0),
  );
}

function pendingBudgetContext(item: PendingBudgetSend): DraftQuestionContextIdentity {
  return contextOf(
    identityOf(item, item.args.conversation_ref, item.agentRef),
    String(item.answer.question_id ?? ''),
    Number(item.answer.question_revision ?? 0),
  );
}

function uncertainFromInFlight(
  item: InFlightDraftMeta,
  reason: string,
): UncertainDraftAnswer {
  return {
    itemKey: item.itemKey,
    instanceId: item.instanceId,
    workspaceId: item.workspaceId,
    scopeKey: item.scopeKey,
    agentRef: item.agentRef,
    commandId: item.args.command_id,
    frozenArgs: item.args,
    answer: item.answer,
    summaryLabel: item.summaryLabel,
    reason,
  };
}

/** 对话内草稿期 ask_user 控制器：状态与普通输入草稿、队列严格隔离。 */
export function useDraftQuestion({
  client,
  sessionInstanceId,
  workspaceId = '',
  scopeKey,
  conversationRef,
  agentRef,
  chat,
  goalId,
  canChat,
  chatSending,
  onChatUpdate,
  onNotice,
  onPauseQueue,
  onInstanceMismatch,
  requestTimeoutMs = 60000,
}: UseDraftQuestionOptions): DraftQuestionController {
  const [nowMs, setNowMs] = useState(() => Date.now());

  const ownerIdentity = useMemo<DraftQuestionIdentity>(
    () => ({
      instanceId: sessionInstanceId,
      workspaceId,
      conversationRef,
      agentRef,
      scopeKey,
    }),
    [agentRef, conversationRef, scopeKey, sessionInstanceId, workspaceId],
  );
  const ownerKey = useMemo(() => draftQuestionOwnerKey(ownerIdentity), [ownerIdentity]);

  const inspection = useMemo(
    () => inspectChatDraftQuestion(chat, ownerIdentity, nowMs),
    [chat, nowMs, ownerIdentity],
  );
  const binding = inspection.state === 'active' ? inspection.binding : null;
  const currentStateKey = binding ? draftQuestionStateKey(binding) : '';

  const [answerDraft, setAnswerDraftState] = useState<QuestionAnswerDraft>(EMPTY_QUESTION_DRAFT);
  const [submitting, setSubmitting] = useState(false);
  const [uncertainByKey, setUncertainByKey] = useState<Record<string, UncertainDraftAnswer>>({});
  const [errorMessage, setErrorMessageState] = useState('');
  const [budgetQuote, setBudgetQuoteState] = useState<BudgetQuote | null>(null);
  const [pendingBudget, setPendingBudget] = useState<PendingBudgetSend | null>(null);
  const [expandedByKey, setExpandedByKey] = useState<Record<string, boolean>>({});
  const [rejectedReason, setRejectedReason] = useState('');

  // 展开状态按题记录：新问题默认展开；用户收起后，归属信息晚到触发的重渲染不得再次打开
  const expanded = currentStateKey ? expandedByKey[currentStateKey] !== false : true;

  // 未确认回执按稳定题键取回；已知归属确实变化（非晚到补齐）时不得把旧锁带进新面板
  const uncertainEntry = currentStateKey ? (uncertainByKey[currentStateKey] ?? null) : null;
  const uncertain =
    uncertainEntry && isSameDraftQuestionContext(uncertainContext(uncertainEntry), binding)
      ? uncertainEntry
      : null;

  const genRef = useRef(0);
  const ownerKeyRef = useRef('');
  const identityRef = useRef<DraftQuestionIdentity>(ownerIdentity);
  const bindingKeyRef = useRef('');
  const rejectedKeyRef = useRef('');
  const prevActiveKeyRef = useRef('');
  const ctrlRef = useRef<AbortController | null>(null);
  const inFlightMetaRef = useRef<InFlightDraftMeta | null>(null);
  const uncertainRef = useRef<UncertainDraftAnswer | null>(null);
  uncertainRef.current = uncertain;
  const uncertainByKeyRef = useRef(uncertainByKey);
  uncertainByKeyRef.current = uncertainByKey;
  const answerDraftKeyRef = useRef('');
  const errorMessageKeyRef = useRef('');
  const budgetQuoteKeyRef = useRef('');
  const appliedBindingRef = useRef<DraftQuestionBinding | null>(null);

  // 记录状态属于哪道题：同一题的晚到初始化或归属解析不得清空用户刚输入/刚收起的状态
  const setAnswerDraft = useCallback<Dispatch<SetStateAction<QuestionAnswerDraft>>>(
    (action) => {
      answerDraftKeyRef.current = currentStateKey;
      setAnswerDraftState(action);
    },
    [currentStateKey],
  );

  const setErrorMessage = useCallback(
    (message: string) => {
      errorMessageKeyRef.current = currentStateKey;
      setErrorMessageState(message);
    },
    [currentStateKey],
  );

  const setBudgetQuote = useCallback(
    (quote: BudgetQuote | null) => {
      budgetQuoteKeyRef.current = currentStateKey;
      setBudgetQuoteState(quote);
    },
    [currentStateKey],
  );

  const clearUncertainKey = useCallback((key: string) => {
    if (!key) return;
    setUncertainByKey((prev) => {
      if (!(key in prev)) return prev;
      const copy = { ...prev };
      delete copy[key];
      return copy;
    });
  }, []);

  /** 清除仍属于当前归属上下文的未确认锁；其他目标/对话的锁保留，切回时可继续核对。 */
  const clearUncertainForContext = useCallback(
    (target: DraftQuestionIdentity, keepKey?: string) => {
      setUncertainByKey((prev) => {
        let changed = false;
        const next: Record<string, UncertainDraftAnswer> = {};
        for (const [k, item] of Object.entries(prev)) {
          if (k !== keepKey && isSameDraftQuestionOwner(uncertainIdentity(item), target, true)) {
            changed = true;
            continue;
          }
          next[k] = item;
        }
        return changed ? next : prev;
      });
    },
    [],
  );

  /**
   * 新问题或已知归属变化时收敛旧锁：
   * - 当前稳定题键上的条目，只有仍属于当前归属上下文才保留（切回原目标时冻结命令必须还在）；
   * - 其他题键上的条目，若属于当前上下文则一并清除，其他目标/对话的锁原样保留。
   */
  const dropUncertainForBinding = useCallback((target: DraftQuestionBinding) => {
    const stateKey = draftQuestionStateKey(target);
    const identity = bindingIdentity(target);
    setUncertainByKey((prev) => {
      let changed = false;
      const next: Record<string, UncertainDraftAnswer> = {};
      for (const [k, item] of Object.entries(prev)) {
        const belongs = isSameDraftQuestionOwner(uncertainIdentity(item), identity, true);
        if (k === stateKey ? !belongs : belongs) {
          changed = true;
          continue;
        }
        next[k] = item;
      }
      return changed ? next : prev;
    });
  }, []);

  /**
   * 同一题归属补齐：把晚到的工作区/顾问写回在途、未确认回执与预算凭据。
   * 实例与作用域在提交时已知；冻结的 command_id 与发送参数绝不改写，补齐只影响后续“已知切换”判定。
   */
  const resolveStoredIdentity = useCallback(
    (next: DraftQuestionBinding) => {
      const resolvedWorkspaceId = next.workspaceId;
      const resolvedAgentRef = next.agentRef;
      if (!resolvedWorkspaceId && !isResolvedAgentRef(resolvedAgentRef)) return;
      const inFlight = inFlightMetaRef.current;
      if (inFlight && isSameDraftQuestionContext(inFlightContext(inFlight), next)) {
        const agentRef = isResolvedAgentRef(inFlight.agentRef) ? inFlight.agentRef : resolvedAgentRef;
        if (inFlight.workspaceId !== resolvedWorkspaceId || inFlight.agentRef !== agentRef) {
          inFlightMetaRef.current = {
            ...inFlight,
            workspaceId: inFlight.workspaceId || resolvedWorkspaceId,
            agentRef,
          };
        }
      }
      const pending = pendingBudget;
      if (pending && isSameDraftQuestionContext(pendingBudgetContext(pending), next)) {
        const agentRef = isResolvedAgentRef(pending.agentRef) ? pending.agentRef : resolvedAgentRef;
        const workspaceId = pending.workspaceId || resolvedWorkspaceId;
        if (workspaceId !== pending.workspaceId || agentRef !== pending.agentRef) {
          setPendingBudget({ ...pending, workspaceId, agentRef });
        }
      }
      setUncertainByKey((prev) => {
        let changed = false;
        const nextMap: Record<string, UncertainDraftAnswer> = {};
        for (const [k, item] of Object.entries(prev)) {
          if (!isSameDraftQuestionContext(uncertainContext(item), next)) {
            nextMap[k] = item;
            continue;
          }
          const workspaceId = item.workspaceId || resolvedWorkspaceId;
          const agentRef = isResolvedAgentRef(item.agentRef) ? item.agentRef : resolvedAgentRef;
          if (workspaceId !== item.workspaceId || agentRef !== item.agentRef) {
            changed = true;
            nextMap[k] = { ...item, workspaceId, agentRef };
          } else {
            nextMap[k] = item;
          }
        }
        return changed ? nextMap : prev;
      });
    },
    [pendingBudget],
  );

  // 若草稿问题带有 expires_at，在到期瞬间刷新时钟以实时标记过期、禁用提交并解锁队列
  const rawExpiresAt = chat?.draft_question?.expires_at ?? '';
  useEffect(() => {
    if (!rawExpiresAt || inspection.state !== 'active') return;
    const expiresMs = Date.parse(rawExpiresAt);
    if (Number.isNaN(expiresMs)) return;
    const delta = expiresMs - Date.now();
    if (delta <= 0) {
      setNowMs(Date.now());
      return;
    }
    const timer = window.setTimeout(() => {
      setNowMs(Date.now());
    }, Math.min(delta + 20, 2147483647));
    return () => {
      window.clearTimeout(timer);
    };
  }, [inspection.state, rawExpiresAt]);

  useEffect(() => {
    return () => {
      ctrlRef.current?.abort();
      ctrlRef.current = null;
      inFlightMetaRef.current = null;
    };
  }, []);

  const resetOnLogout = useCallback(() => {
    genRef.current += 1;
    ctrlRef.current?.abort();
    ctrlRef.current = null;
    inFlightMetaRef.current = null;
    bindingKeyRef.current = '';
    rejectedKeyRef.current = '';
    prevActiveKeyRef.current = '';
    setAnswerDraft(EMPTY_QUESTION_DRAFT);
    setSubmitting(false);
    setUncertainByKey({});
    setErrorMessage('');
    setBudgetQuote(null);
    setPendingBudget(null);
    setRejectedReason('');
    setExpandedByKey({});
    answerDraftKeyRef.current = '';
    errorMessageKeyRef.current = '';
    budgetQuoteKeyRef.current = '';
    appliedBindingRef.current = null;
  }, [setAnswerDraft, setBudgetQuote, setErrorMessage]);

  // 归属（实例/工程/会话/顾问/作用域）变化：
  // - 已知值确实变化（双方均非空且不同）才是真实切换，清空旧作答与收起状态；
  // - 工作区/顾问由未知补齐为已知不是切换，保留同题状态、在途提交与冻结命令；
  // - 在途提交被中止时冻结原 command_id，切回原目标/对话后仍可只读核对，绝不自动重发。
  useEffect(() => {
    if (ownerKeyRef.current === ownerKey) return;
    const hadOwner = ownerKeyRef.current !== '';
    const prevIdentity = identityRef.current;
    // 作用域变化（切换目标）不算实例级身份变化：其他目标的锁必须保留。
    // 比较时使用最后一次已知归属：已知值回退为未知不等于切换，稍后补齐成另一已知值才算切换。
    const identityChanged = !isSameDraftQuestionOwner(prevIdentity, ownerIdentity, false);
    identityRef.current = mergeKnownIdentity(prevIdentity, ownerIdentity);

    const inFlight = inFlightMetaRef.current;
    const inFlightIsCurrent = inFlight
      ? isSameDraftQuestionContext(inFlightContext(inFlight), binding)
      : false;
    // 未确认回执按稳定题键隔离，其他目标/对话的遗留锁与当前题无关，绝不参与切换判定；
    // 否则“归属晚到”会被误判成切换，清空已选答案、推翻收起状态并中止在途提交。
    const contextSwitched = Boolean(inFlight && !inFlightIsCurrent);

    const uncertainValues = Object.values(uncertainByKeyRef.current);
    const hadPending =
      prevActiveKeyRef.current !== '' ||
      rejectedKeyRef.current !== '' ||
      uncertainValues.length > 0 ||
      inFlight !== null;

    ownerKeyRef.current = ownerKey;

    if (!contextSwitched && !identityChanged) {
      // 仅归属元数据晚到：不清空作答、不重新展开、不中止在途提交、不推进代次
      return;
    }

    genRef.current += 1;
    ctrlRef.current?.abort();
    ctrlRef.current = null;
    inFlightMetaRef.current = null;
    bindingKeyRef.current = '';
    rejectedKeyRef.current = '';
    prevActiveKeyRef.current = '';
    appliedBindingRef.current = null;

    setAnswerDraft(EMPTY_QUESTION_DRAFT);
    setSubmitting(false);
    setErrorMessage('');
    setBudgetQuote(null);
    setPendingBudget(null);
    setRejectedReason('');
    setExpandedByKey({});

    // 在途提交被上下文切换中止：冻结原 command_id 与参数，锁在原题键下等待只读核对
    if (inFlight) {
      const frozen = uncertainFromInFlight(
        inFlight,
        '切换会话或草稿中止了本机等待回执，后台可能已处理，已冻结原命令编号并锁定不自动重发；切回后请先只读核对最新状态。',
      );
      setUncertainByKey((prev) => ({ ...prev, [frozen.itemKey]: frozen }));
    }

    if (hadOwner && hadPending) {
      onNotice('会话、工程或草稿上下文已切换，原待答问题已丢弃；未发送的输入草稿已保留。');
    }
  }, [binding, onNotice, ownerIdentity, ownerKey]);

  // 依据最新 ChatOut 快照同步待答：终态、跨端已答、过期与非法提问都在此收敛
  useEffect(() => {
    const question: BoardQuestion | null | undefined = chat?.draft_question;
    if (inspection.state === 'active') {
      const key = draftQuestionKey(inspection.binding);
      if (bindingKeyRef.current !== key) {
        // 新问题或修订递增：清空旧作答，清理旧题的 uncertain，绝不复用上一题的答案。
        // 同一道题仅因工作区/顾问等归属信息晚到而换键时，保留用户刚输入或刚收起的状态。
        const stateKey = draftQuestionStateKey(inspection.binding);
        const previousBinding = appliedBindingRef.current;
        // 已知归属回退为未知时沿用最后一次已知值，避免稍后补齐成另一归属却被当成“同一题”而错投旧锁
        const appliedBinding =
          previousBinding === null
            ? inspection.binding
            : {
                ...inspection.binding,
                workspaceId: inspection.binding.workspaceId || previousBinding.workspaceId,
                agentRef: isResolvedAgentRef(inspection.binding.agentRef)
                  ? inspection.binding.agentRef
                  : previousBinding.agentRef,
              };
        const sameQuestion =
          previousBinding !== null &&
          isSameDraftQuestionContext(
            contextOf(
              bindingIdentity(appliedBinding),
              appliedBinding.questionId,
              appliedBinding.questionRevision,
            ),
            inspection.binding,
          );
        appliedBindingRef.current = appliedBinding;
        bindingKeyRef.current = key;
        rejectedKeyRef.current = '';
        setRejectedReason('');
        if (answerDraftKeyRef.current !== stateKey) {
          setAnswerDraft(EMPTY_QUESTION_DRAFT);
        }
        if (errorMessageKeyRef.current !== stateKey) {
          setErrorMessage('');
        }
        // 预算横幅与待确认凭据必须同键：只保留仍属于本题且两者一致的组合，
        // 避免“横幅还在、确认参数已丢”导致确认按钮点了没反应。
        const quoteBelongs = Boolean(budgetQuote) && budgetQuoteKeyRef.current === stateKey;
        const pendingBelongs = Boolean(pendingBudget && pendingBudget.itemKey === stateKey);
        // 任一凭据不再属于本题即成对清除：横幅与确认参数不得跨题、跨目标残留
        if (!quoteBelongs || !pendingBelongs) {
          if (budgetQuote) setBudgetQuote(null);
          setPendingBudget(null);
        }
        if (!sameQuestion) {
          // 新问题或已知归属变化：清除当前上下文旧锁，绝不复用上一题的冻结命令
          dropUncertainForBinding(appliedBinding);
        } else {
          // 同一题归属补齐：把晚到的工作区/实例写回在途、未确认与预算凭据
          resolveStoredIdentity(appliedBinding);
        }
      }
      const stateKey = draftQuestionStateKey(inspection.binding);
      const cur = uncertainByKeyRef.current[stateKey];
      if (
        cur &&
        chat?.last_command_id &&
        chat.last_command_id === cur.commandId &&
        cur.verifiedStillPending !== false
      ) {
        setUncertainByKey((prev) => {
          const latest = prev[stateKey];
          if (!latest) return prev;
          return {
            ...prev,
            [stateKey]: {
              ...latest,
              verifiedAt: new Date().toISOString(),
              verifiedStillPending: false,
              verifiedSummary: `后台已记录命令 ${latest.commandId}，但该问题尚未关闭，未自动重发。`,
            },
          };
        });
      }
      prevActiveKeyRef.current = key;
      return;
    }

    if (inspection.state === 'rejected') {
      const raw = question as BoardQuestion | null | undefined;
      const key = `${ownerKey}\u0000${raw?.id ?? ''}\u0000${raw?.question_revision ?? 0}\u0000${inspection.reason}`;
      if (rejectedKeyRef.current !== key) {
        rejectedKeyRef.current = key;
        setRejectedReason(inspection.reason);
        onPauseQueue(scopeKey, DRAFT_QUESTION_REJECTED_QUEUE_REASON);
        onNotice(inspection.reason);
      }
      prevActiveKeyRef.current = '';
      clearUncertainForContext(ownerIdentity);
      if (budgetQuote) {
        setPendingBudget(null);
        setBudgetQuote(null);
      }
      return;
    }

    // terminal（含快照里已无草稿问题、已答、过期、取消或对话已进入 starting/responding/closed）：
    // 清除本地待答与旧 uncertain，说明结果并保留未发送草稿
    setRejectedReason('');
    const hadOwnerUncertain = Object.values(uncertainByKeyRef.current).some((item) =>
      isSameDraftQuestionOwner(uncertainIdentity(item), ownerIdentity, true),
    );
    if (prevActiveKeyRef.current !== '' || hadOwnerUncertain) {
      prevActiveKeyRef.current = '';
      bindingKeyRef.current = '';
      clearUncertainForContext(ownerIdentity);
      setErrorMessage('');
      setBudgetQuote(null);
      setPendingBudget(null);
      const stage = String(chat?.stage ?? '').trim().toLowerCase();
      if (stage !== 'starting' && stage !== 'responding') {
        onNotice(
          inspection.state === 'terminal' && inspection.notice
            ? inspection.notice
            : hadOwnerUncertain
              ? '已核对：原待答问题已处理完成，未重复提交；草稿已保留。'
              : '原待答问题已结束（可能已回答或取消），已返回原对话；草稿已保留。',
        );
      }
    }
  }, [
    budgetQuote,
    chat?.draft_question,
    chat?.last_command_id,
    chat?.stage,
    clearUncertainForContext,
    dropUncertainForBinding,
    inspection,
    onNotice,
    onPauseQueue,
    ownerIdentity,
    ownerKey,
    pendingBudget,
    resolveStoredIdentity,
    scopeKey,
  ]);

  const syncReadOnlyAfterConflict = useCallback(
    async (convRef: string, gen: number) => {
      if (!convRef) return;
      try {
        const out = await client.getChat(convRef, undefined, {
          supportsDraftQuestion: true,
          goalId: goalId ?? undefined,
        });
        if (gen !== genRef.current) return;
        if (out.instance_id && sessionInstanceId && out.instance_id !== sessionInstanceId) {
          onInstanceMismatch(out.instance_id);
          return;
        }
        onChatUpdate(out);
      } catch {
        // 只读核对失败不覆盖原有明确错误提示
      }
    },
    [client, goalId, onChatUpdate, onInstanceMismatch, sessionInstanceId],
  );

  const executeSend = useCallback(
    async (
      itemKey: string,
      args: FrozenDraftSendArgs,
      answer: ChatDraftAnswer,
      summaryLabel: string,
    ) => {
      const gen = genRef.current;
      const ctrl = new AbortController();
      ctrlRef.current = ctrl;
      inFlightMetaRef.current = {
        itemKey,
        instanceId: args.expected_backend_instance_id,
        workspaceId,
        scopeKey,
        agentRef,
        args,
        answer,
        summaryLabel,
      };
      let timedOut = false;
      const timer = window.setTimeout(() => {
        timedOut = true;
        ctrl.abort();
      }, requestTimeoutMs);
      setSubmitting(true);
      setErrorMessage('');

      try {
        const out = await client.sendChat(
          {
            conversation_ref: args.conversation_ref,
            agent_ref: args.agent_ref,
            command_id: args.command_id,
            expected_backend_instance_id: args.expected_backend_instance_id,
            budget_approval: args.budget_approval,
            text: '',
            supports_draft_question: true,
            draft_answer: answer,
            goal_id: args.goal_id,
          },
          ctrl.signal,
        );
        if (gen !== genRef.current) return;
        if (out.instance_id && sessionInstanceId && out.instance_id !== sessionInstanceId) {
          onInstanceMismatch(out.instance_id);
          return;
        }

        if (out.budget?.needs_confirmation) {
          // 参考金额需用户再次确认：严禁用仅含 budget 的响应覆盖当前会话与待答问题，
          // 保留原入参与命令编号，绝不自动确认预算。
          setPendingBudget({ itemKey, instanceId: args.expected_backend_instance_id, workspaceId, scopeKey, agentRef, args, answer, summaryLabel });
          setBudgetQuote(out.budget);
          clearUncertainKey(itemKey);
          onPauseQueue(scopeKey, DRAFT_QUESTION_BUDGET_QUEUE_REASON);
          onNotice(
            '提交答复前需确认本次参考金额；确认后沿用原命令编号继续提交，未发草稿保持不变。',
          );
          return;
        }

        setPendingBudget(null);
        setBudgetQuote(null);
        clearUncertainKey(itemKey);
        setErrorMessage('');
        // 先标记本地已处理，避免快照同步把本次成功误判为“被另一端处理”
        prevActiveKeyRef.current = '';
        bindingKeyRef.current = '';
        onChatUpdate(out);
        const isCancel = Boolean(answer.cancel);
        onNotice(
          isCancel
            ? `已取消待答问题（命令 ${args.command_id}），原输入草稿已保留。`
            : `已提交答复「${summaryLabel}」（命令 ${args.command_id}），正在回到原对话步骤；原输入草稿已保留。`,
        );
        if (out.stage === 'failed' || out.stage === 'cancelled' || out.stage === 'closed') {
          onPauseQueue(scopeKey, '本轮对话未正常完成，待发送队列已暂停，核对后可手动继续。');
        }
      } catch (err: unknown) {
        if (gen !== genRef.current) return;
        // 已进入明确结果（成功、冲突、拒绝或未确认）：预算确认不再挂起
        setPendingBudget(null);
        setBudgetQuote(null);
        if (isBackendChangedError(err)) {
          setSubmitting(false);
          clearUncertainKey(itemKey);
          setErrorMessage('');
          return;
        }
        const detail = err instanceof Error ? err.message : '';
        if (isStateConflictRejection(err)) {
          clearUncertainKey(itemKey);
          const msg = `该待答问题状态可能已变更、过期或已被另一端处理${detail ? `（${detail}）` : ''}；未重复提交，正在只读核对最新状态。`;
          setErrorMessage(msg);
          onPauseQueue(scopeKey, '待答状态已变更，待发送队列已暂停；核对后可手动继续。');
          onNotice(msg);
          void syncReadOnlyAfterConflict(args.conversation_ref, gen);
          return;
        }
        if (isDefinitiveRejectionError(err)) {
          // 明确的参数校验拒绝：未被消费，保留已选内容允许修改后重答，旧命令不再复用
          clearUncertainKey(itemKey);
          setErrorMessage(`答复未通过后台校验：${detail || '请修改后重新提交。'}`);
          onPauseQueue(scopeKey, '答复校验未通过，待发送队列已暂停；处理待答后可手动继续。');
          onNotice('答复未通过后台校验，未提交；已选内容保留，可修改后重答。');
          return;
        }
        if (isUncertainCommandError(err)) {
          const reason = timedOut
            ? `提交答复等待回执超时（${Math.round(requestTimeoutMs / 1000)} 秒），后台是否已处理未知。`
            : `提交答复结果未确认${detail ? `（${detail}）` : ''}。`;
          setUncertainByKey((prev) => ({
            ...prev,
            [itemKey]: {
              itemKey,
              instanceId: args.expected_backend_instance_id,
              workspaceId,
              scopeKey,
              agentRef,
              commandId: args.command_id,
              frozenArgs: args,
              answer,
              summaryLabel,
              reason: `${reason}已锁定不自动重发，请先只读核对最新状态。`,
            },
          }));
          onPauseQueue(scopeKey, DRAFT_QUESTION_UNCERTAIN_QUEUE_REASON);
          onNotice('待答提交结果未确认，未自动重发；请先只读核对最新状态。');
          return;
        }
        setErrorMessage(detail || '提交答复失败，请稍后重试。');
      } finally {
        window.clearTimeout(timer);
        if (ctrlRef.current === ctrl) {
          ctrlRef.current = null;
        }
        if (inFlightMetaRef.current?.args.command_id === args.command_id) {
          inFlightMetaRef.current = null;
        }
        if (gen === genRef.current) {
          setSubmitting(false);
        }
      }
    },
    [
      agentRef,
      clearUncertainKey,
      client,
      onChatUpdate,
      onInstanceMismatch,
      onNotice,
      onPauseQueue,
      requestTimeoutMs,
      scopeKey,
      sessionInstanceId,
      setBudgetQuote,
      setErrorMessage,
      setPendingBudget,
      syncReadOnlyAfterConflict,
      workspaceId,
    ],
  );

  const submitAnswer = useCallback(() => {
    if (!binding || !canChat || submitting || uncertain || budgetQuote || pendingBudget || chatSending) {
      return;
    }
    if (isQuestionExpiredAt(binding.expiresAt, Date.now())) {
      setNowMs(Date.now());
      setErrorMessage('原待答问题已过期，已禁止提交答复。');
      return;
    }
    const built = buildDraftAnswer(binding, answerDraft);
    if (!built.answer) {
      setErrorMessage(built.error);
      return;
    }
    if (!binding.conversationRef) {
      setErrorMessage('缺少对话引用，无法提交草稿答复。');
      return;
    }
    void executeSend(
      draftQuestionStateKey(binding),
      {
        conversation_ref: binding.conversationRef,
        agent_ref: binding.agentRef,
        command_id: nextCommandId('dqans'),
        expected_backend_instance_id: binding.instanceId,
        goal_id: goalId ?? undefined,
      },
      built.answer,
      built.summaryLabel,
    );
  }, [
    answerDraft,
    binding,
    budgetQuote,
    canChat,
    chatSending,
    executeSend,
    goalId,
    pendingBudget,
    setErrorMessage,
    submitting,
    uncertain,
  ]);

  const cancelQuestion = useCallback(
    (reason?: string) => {
      if (!binding || !canChat || submitting || uncertain || budgetQuote || pendingBudget || chatSending) {
        return;
      }
      if (isQuestionExpiredAt(binding.expiresAt, Date.now())) {
        setNowMs(Date.now());
        setErrorMessage('原待答问题已过期，已清除本地待答。');
        return;
      }
      if (!binding.conversationRef) {
        setErrorMessage('缺少对话引用，无法取消待答问题。');
        return;
      }
      const answer = buildDraftCancelAnswer(binding);
      if (reason?.trim()) {
        // 协议未定义取消说明字段；说明仅用于本机提示，绝不塞入 text 伪装答复
        onNotice(`正在取消待答问题：${reason.trim()}`);
      }
      void executeSend(
        draftQuestionStateKey(binding),
        {
          conversation_ref: binding.conversationRef,
          agent_ref: binding.agentRef,
          command_id: nextCommandId('dqcancel'),
          expected_backend_instance_id: binding.instanceId,
          goal_id: goalId ?? undefined,
        },
        answer,
        '取消此待答问题',
      );
    },
    [
      binding,
      budgetQuote,
      canChat,
      chatSending,
      executeSend,
      goalId,
      onNotice,
      pendingBudget,
      setErrorMessage,
      submitting,
      uncertain,
    ],
  );

  const verifyReadOnly = useCallback(async () => {
    const cur = uncertainRef.current;
    if (!cur || !cur.frozenArgs.conversation_ref) return;
    const gen = genRef.current;
    setErrorMessage('');
    setNowMs(Date.now());
    try {
      const out = await client.getChat(cur.frozenArgs.conversation_ref, undefined, {
        supportsDraftQuestion: true,
        goalId: cur.frozenArgs.goal_id,
      });
      if (gen !== genRef.current) return;
      if (out.instance_id && sessionInstanceId && out.instance_id !== sessionInstanceId) {
        onInstanceMismatch(out.instance_id);
        return;
      }
      onChatUpdate(out);
      const next = inspectChatDraftQuestion(out, ownerIdentity, Date.now());
      if (next.state !== 'active') {
        prevActiveKeyRef.current = '';
        clearUncertainKey(cur.itemKey);
        onNotice(
          next.state === 'terminal' && next.notice
            ? `只读核对确认：${next.notice}`
            : '只读核对确认：原待答问题已处理完成，未重复提交；草稿已保留。',
        );
        return;
      }
      const stillSame =
        next.binding.questionId === cur.answer.question_id &&
        next.binding.questionRevision === cur.answer.question_revision;
      if (!stillSame) {
        clearUncertainKey(cur.itemKey);
        onNotice('只读核对确认：原待答问题已被新问题替代，未重复提交；草稿已保留。');
        return;
      }
      const recorded = out.last_command_id === cur.commandId;
      setUncertainByKey((prev) => {
        const latest = prev[cur.itemKey];
        if (!latest) return prev;
        return {
          ...prev,
          [cur.itemKey]: {
            ...latest,
            verifiedAt: new Date().toISOString(),
            verifiedStillPending: !recorded,
            verifiedSummary: recorded
              ? `后台已记录命令 ${latest.commandId}，但该问题尚未关闭，未自动重发。`
              : `后台仍待答且修订未变，未自动重发；如需继续可显式按原命令编号重新核对提交。`,
          },
        };
      });
    } catch (err: unknown) {
      if (gen !== genRef.current) return;
      setErrorMessage(err instanceof Error ? err.message : '只读核对失败，请稍后重试。');
    }
  }, [
    clearUncertainKey,
    client,
    onChatUpdate,
    onInstanceMismatch,
    ownerIdentity,
    onNotice,
    sessionInstanceId,
    setErrorMessage,
  ]);

  const retrySameCommand = useCallback(() => {
    const cur = uncertainRef.current;
    if (!cur || !cur.verifiedStillPending || submitting || chatSending) return;
    if (binding && isQuestionExpiredAt(binding.expiresAt, Date.now())) {
      setNowMs(Date.now());
      setErrorMessage('原待答问题已过期，已禁止重新提交。');
      return;
    }
    void executeSend(cur.itemKey, cur.frozenArgs, cur.answer, cur.summaryLabel);
  }, [binding, chatSending, executeSend, setErrorMessage, submitting]);

  const confirmBudgetAndResend = useCallback(() => {
    const pending = pendingBudget;
    if (!pending || !budgetQuote?.approval_id || submitting || chatSending) return;
    void executeSend(
      pending.itemKey,
      { ...pending.args, budget_approval: budgetQuote.approval_id },
      pending.answer,
      pending.summaryLabel,
    );
  }, [budgetQuote, chatSending, executeSend, pendingBudget, submitting]);

  const declineBudget = useCallback(() => {
    setPendingBudget(null);
    setBudgetQuote(null);
    onNotice('已暂不提交答复，已选内容与未发送草稿均已保留。');
  }, [onNotice, setBudgetQuote]);

  const collapse = useCallback(() => {
    if (!currentStateKey) return;
    // 首次点击立即写入本题的收起状态；后续任何归属更新或重渲染都不得再把它打开
    setExpandedByKey((prev) =>
      prev[currentStateKey] === false ? prev : { ...prev, [currentStateKey]: false },
    );
    onNotice('已暂收起待答问题；普通输入只会加入队列，不会代为作答。');
  }, [currentStateKey, onNotice]);

  const expand = useCallback(() => {
    if (!currentStateKey) return;
    setExpandedByKey((prev) =>
      prev[currentStateKey] === true ? prev : { ...prev, [currentStateKey]: true },
    );
  }, [currentStateKey]);

  const blocksQueue =
    isDraftQuestionBlockingInspection(inspection) ||
    submitting ||
    uncertain !== null ||
    budgetQuote !== null ||
    pendingBudget !== null;
  const shouldPoll =
    inspection.state === 'active' &&
    String(chat?.stage ?? '').trim().toLowerCase() !== 'closed';

  return {
    inspection,
    binding,
    answerDraft,
    setAnswerDraft,
    submitting,
    uncertain,
    errorMessage,
    budgetQuote,
    active: inspection.state === 'active',
    blocksQueue,
    shouldPoll,
    rejectedReason,
    submitAnswer,
    cancelQuestion,
    verifyReadOnly,
    retrySameCommand,
    confirmBudgetAndResend,
    declineBudget,
    collapse,
    expand,
    expanded,
    resetOnLogout,
  };
}
