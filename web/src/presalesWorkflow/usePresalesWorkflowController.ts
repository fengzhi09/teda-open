import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { type TedaWebClient, WebAPIError } from '../api/client';
import type {
  BoardGoal,
  BoardOut,
  GoalsPreviewManualOption,
  PresalesCapabilities,
  PresalesDeliveryCheckOut,
  PresalesDemandArgs,
  PresalesDemandOut,
  ResourceSuggestions,
  SuiteSuggestion,
} from '../api/types';
import type { GoalsStartArgs, GoalsStartMaterialsOut, GoalsStartOut, GoalsStartPresalesOut } from '../goalStart/types';
import {
  formatProblemNotice,
  isBackendChangedError,
  isUncertainCommandError,
} from '../t55/pendingUtils';
import type { LiveReadOnlyCheckResult } from '../hooks/useTaskLiveSync';
import {
  answerPresalesAndContinue,
  newPresalesCommandId,
  previewPresalesWorkflow,
  reopenPresalesGoal,
  startPresalesWork,
  startPresalesWorkflowGoal,
} from './presalesWorkflowApi';
import {
  presalesReplyRefFromAnswerReceipt,
  type PresalesReplyRef,
} from './presalesReplyRead';
import {
  type PresalesDemandFormState,
  PRESALES_SUIT_ID,
  buildPresalesDemandArgs,
  checkStoreBinding,
  demandFormFromDemand,
  derivePresalesNoMatchOutcome,
  describeMissing,
  inspectPresalesWorkflowMaterials,
  isPresalesClarifyQuestion,
  isPresalesDeliveryWithdrawn,
  latestActivePresalesDelivery,
  latestPresalesDelivery,
  mergeMaterials,
  resolveEffectiveDeliveryCheck,
  sanitizePresalesUserText,
} from './presalesWorkflowUtils';

export type PresalesWorkflowMode = 'start' | 'answer' | 'score' | 'reopen' | 'blocked';

export type PresalesCommandKind = 'ans' | 'work' | 'reopen' | 'verify';

export interface PendingPresalesCommand {
  kind: PresalesCommandKind;
  commandId: string;
  /** 重开后立即生成的第二阶段确定性命令编号（仅 reopen 使用，重试复用绝不重派） */
  startCommandId?: string;
  /** 若第一步 reopen_goal 已明确成功、第二步 ui.goals.start 遇到不确定网络错，则重查时直接复用重开后的目标快照 */
  reopenedGoal?: BoardGoal;
  signature: string;
  label: string;
  message: string;
}

export interface PresalesAnswerInput {
  selectedIds: string[];
  useCustom: boolean;
  customText: string;
  text: string;
  skipped: boolean;
}

const EMPTY_ANSWER: PresalesAnswerInput = {
  selectedIds: [],
  useCustom: false,
  customText: '',
  text: '',
  skipped: false,
};

export interface UsePresalesWorkflowControllerOptions {
  client: TedaWebClient;
  sessionInstanceId: string;
  canBoardApply: boolean;
  open: boolean;
  liveGoal: BoardGoal | null;
  composerWords?: string;
  capabilitiesPresales?: PresalesCapabilities;
  /** 来自任务确认（ui.goals.start）的同目标最近一次结构化结果（如无匹配），保证主界面与弹窗一致 */
  initialResult?: GoalsStartPresalesOut | null;
  /** 将本弹窗新产生的结构化结果同步回主界面摘要区 */
  onResultChange?: (goalId: string, out: GoalsStartPresalesOut | null) => void;
  onBoardUpdate: (board: BoardOut) => void;
  onReadOnlySync: (options?: { forceBoardGet?: boolean }) => Promise<LiveReadOnlyCheckResult>;
  onNotice: (message: string) => void;
  onInstanceMismatch: (observedInstanceId: string) => void;
}

function buildExistingGoalStartArgs(
  goal: BoardGoal,
  commandId: string,
  sessionInstanceId: string,
  presalesArgs: PresalesDemandArgs | null,
  objectiveOverride?: string,
): GoalsStartArgs {
  return {
    command_id: commandId,
    expected_backend_instance_id: sessionInstanceId,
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

function deriveStartCommandId(baseCommandId: string): string {
  const candidate = `${baseCommandId}-gen`;
  return candidate.length <= 64 ? candidate : candidate.slice(0, 64);
}

/**
 * B16 T62 客服草稿工作流控制器：
 * - 条件表单按目标绑定，支持恢复目标已答条件（含预算），普通轮询刷新绝不覆盖用户输入或重派命令；
 * - 答复澄清题使用 continue_presales 在原目标原地续跑，普通草稿输入不丢失；
 * - 重开前实时核实单店授权、实际修订与摘要，先 reopen_goal（撤回旧待审稿并保留历史与评分），
 *   再经 ui.goals.start 复用同一原目标生成新版本草稿（或返回结构化无匹配/追问）；
 * - 跨端竞争导致旧答复被拒时保留输入与绑定状态，只刷新看板并提示；
 * - 草稿是否可沿用只信宿主实时复核与看板撤回态，撤回后立即清除本地过期正文缓存。
 */
export function usePresalesWorkflowController({
  client,
  sessionInstanceId,
  canBoardApply,
  open,
  liveGoal,
  composerWords,
  capabilitiesPresales,
  initialResult = null,
  onResultChange,
  onBoardUpdate,
  onReadOnlySync,
  onNotice,
  onInstanceMismatch,
}: UsePresalesWorkflowControllerOptions) {
  void onNotice;
  const goalId = liveGoal?.id ?? '';
  const [form, setFormState] = useState<PresalesDemandFormState>(demandFormFromDemand(null));
  const [materials, setMaterials] = useState<GoalsStartMaterialsOut | null>(null);
  const [demandOut, setDemandOut] = useState<PresalesDemandOut | null>(null);
  const [previewResources, setPreviewResources] = useState<ResourceSuggestions | null>(null);
  const [previewSuggestion, setPreviewSuggestion] = useState<SuiteSuggestion | null>(null);
  const [previewManualOptions, setPreviewManualOptions] = useState<GoalsPreviewManualOption[]>([]);
  const [previewLoading, setPreviewLoading] = useState(false);
  const [result, setResult] = useState<GoalsStartPresalesOut | null>(initialResult);
  const [startOut, setStartOut] = useState<GoalsStartOut | null>(null);
  const [outcomeKind, setOutcomeKind] = useState<'history' | 'start' | 'answer'>('history');
  const [deliveryCheck, setDeliveryCheck] = useState<PresalesDeliveryCheckOut | null>(null);
  const [submitting, setSubmitting] = useState(false);
  const [error, setError] = useState('');
  const [notice, setNotice] = useState('');
  const [pendingCommand, setPendingCommand] = useState<PendingPresalesCommand | null>(null);
  const [answerReplyRef, setAnswerReplyRef] = useState<PresalesReplyRef | null>(null);
  const [answer, setAnswer] = useState<PresalesAnswerInput>({ ...EMPTY_ANSWER });
  const answerBindingRef = useRef<{ goalId: string; specRevision: number; questionId: string; questionRevision: number } | null>(null);
  const questionKeyRef = useRef('');
  const questionKey = `${goalId}:${liveGoal?.spec_revision ?? 0}:${liveGoal?.pending_question?.id ?? ''}:${liveGoal?.pending_question?.question_revision ?? 0}`;
  useEffect(() => {
    if (questionKeyRef.current === questionKey) return;
    questionKeyRef.current = questionKey;
    answerBindingRef.current = null;
    setAnswer({ ...EMPTY_ANSWER });
  }, [questionKey]);
  const updateAnswer = useCallback((next: PresalesAnswerInput) => {
    const g = liveGoalRef.current;
    const q = g?.pending_question;
    answerBindingRef.current = g && q && q.question_revision > 0 && q.goal_id === g.id
      ? { goalId: g.id, specRevision: g.spec_revision, questionId: q.id, questionRevision: q.question_revision }
      : null;
    setAnswer(next);
  }, []);
  const [reopenReason, setReopenReason] = useState('');
  const [reopenWords, setReopenWordsState] = useState('');
  const [explicitConfirmed, setExplicitConfirmed] = useState(false);

  const trackedGoalIdRef = useRef<string>('');
  const formDirtyRef = useRef<boolean>(false);
  const prevOpenRef = useRef<boolean>(open);
  const pendingRef = useRef<PendingPresalesCommand | null>(null);
  const submitRef = useRef(false);
  const mountedRef = useRef(true);
  const genRef = useRef(0);
  const readAbortRef = useRef<AbortController | null>(null);
  const actionAbortRef = useRef<AbortController | null>(null);
  const verifiedKeyRef = useRef('');
  const liveGoalRef = useRef(liveGoal);
  liveGoalRef.current = liveGoal;
  const materialsRef = useRef(materials);
  materialsRef.current = materials;
  const demandRef = useRef(demandOut);
  demandRef.current = demandOut;
  const formRef = useRef(form);
  formRef.current = form;

  const setReopenWords = useCallback((next: string) => {
    setReopenWordsState(next);
    setExplicitConfirmed(false);
  }, []);

  const setForm = useCallback((next: PresalesDemandFormState) => {
    formDirtyRef.current = true;
    if (next.fit !== formRef.current.fit || next.interpretObjective !== formRef.current.interpretObjective) {
      setExplicitConfirmed(false);
    }
    setFormState(next);
  }, []);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      genRef.current += 1;
      readAbortRef.current?.abort();
      readAbortRef.current = null;
      actionAbortRef.current?.abort();
      actionAbortRef.current = null;
      submitRef.current = false;
    };
  }, []);

  useEffect(() => {
    return client.subscribeSessionExpired(() => {
      pendingRef.current = null;
      setPendingCommand(null);
      setAnswerReplyRef(null);
    });
  }, [client]);

  // 目标切换或目标归并条件更新时同步预填表单（如答复预算 300 后、评分后重开均恢复已答条件）；
  // 用户正在手动编辑（formDirtyRef=true）时绝不覆盖用户输入。
  const goalDemandKey = useMemo(
    () => JSON.stringify(liveGoal?.presales_demand ?? null),
    [liveGoal?.presales_demand],
  );
  useEffect(() => {
    const demand = liveGoal?.presales_demand ?? null;
    const justOpened = open && !prevOpenRef.current;
    prevOpenRef.current = open;

    if (trackedGoalIdRef.current !== goalId) {
      trackedGoalIdRef.current = goalId;
      formDirtyRef.current = false;
      setFormState(demandFormFromDemand(demand ?? initialResult?.demand ?? null));
      setDemandOut(demand ?? initialResult?.demand ?? null);
      setPreviewResources(null);
      setPreviewSuggestion(null);
      setPreviewManualOptions([]);
      setResult(initialResult ?? null);
      setStartOut(null);
      setOutcomeKind('history');
      setAnswerReplyRef(null);
      answerBindingRef.current = null;
      setDeliveryCheck(liveGoal?.presales_check ?? initialResult?.delivery_check ?? null);
      setAnswer({ ...EMPTY_ANSWER });
      setReopenReason('');
      setReopenWordsState(liveGoal?.objective ?? '');
      setExplicitConfirmed(false);
      setError('');
      setNotice('');
      pendingRef.current = null;
      setPendingCommand(null);
      verifiedKeyRef.current = '';
      return;
    }

    if (demand) {
      setDemandOut(demand);
      if (!formDirtyRef.current) {
        setFormState(demandFormFromDemand(demand));
      } else if (justOpened) {
        // 弹窗重新打开时，若某些字段仍为空则用目标最新已答条件补全空位，保留已改字段
        setFormState((prev) => ({ ...demandFormFromDemand(demand), ...stripEmpty(prev) }));
      }
    }
  }, [goalId, goalDemandKey, open, initialResult, liveGoal?.presales_check, liveGoal?.presales_demand, liveGoal?.objective]);

  useEffect(() => {
    if (composerWords === undefined) return;
    setReopenWords(composerWords || liveGoal?.objective || '');
    setReopenReason('');
  }, [composerWords, goalId, liveGoal?.objective, liveGoal?.spec_revision, setReopenWords]);

  // 同步外部任务确认（ui.goals.start）刚传入的结构化结果（如 F040 无匹配），保证主界面与弹窗一致。
  useEffect(() => {
    if (!goalId || !initialResult) return;
    const active = latestActivePresalesDelivery(liveGoalRef.current);
    const withdrawn = isPresalesDeliveryWithdrawn(active, liveGoalRef.current?.presales_check);
    if (active && !withdrawn && initialResult.status !== 'draft') {
      return;
    }
    setResult((prev) => prev ?? initialResult);
    if (initialResult.materials) {
      setMaterials((prev) => mergeMaterials(prev, initialResult.materials));
    }
    if (initialResult.demand && !demandRef.current) {
      setDemandOut(initialResult.demand);
      if (!formDirtyRef.current) {
        setFormState(demandFormFromDemand(initialResult.demand));
      }
    }
    if (initialResult.delivery_check) {
      setDeliveryCheck((prev) => prev ?? initialResult.delivery_check ?? null);
    }
  }, [goalId, initialResult]);

  // 实时同步看板最新撤回/复核状态（F042）：宿主撤权/变价/换店撤回旧稿后，立即清除本地有效草稿缓存。
  const liveDelivery = latestPresalesDelivery(liveGoal);
  const liveCheck = liveGoal?.presales_check ?? null;
  useEffect(() => {
    if (!liveGoal) return;
    if (liveCheck) {
      setDeliveryCheck((prev) => resolveEffectiveDeliveryCheck(liveGoal, prev));
    }
    if (liveDelivery && isPresalesDeliveryWithdrawn(liveDelivery, liveCheck)) {
      setResult((prev) => {
        if (!prev) return prev;
        if (prev.status === 'draft' && (!prev.delivery || prev.delivery.id === liveDelivery.id)) {
          return {
            ...prev,
            delivery: undefined,
            evidence: undefined,
            pending_checks: undefined,
            delivery_check: liveCheck ?? prev.delivery_check,
          };
        }
        return prev;
      });
    }
  }, [liveGoal, liveCheck, liveDelivery?.id, liveDelivery?.status, liveDelivery?.version]);

  const applyBoardSafely = useCallback(
    (board: BoardOut, frozenGoalId: string) => {
      if (
        board.instance_id &&
        sessionInstanceId &&
        board.instance_id !== sessionInstanceId
      ) {
        onInstanceMismatch(board.instance_id);
        return false;
      }
      if (frozenGoalId && liveGoalRef.current?.id === frozenGoalId) {
        onBoardUpdate(board);
      }
      return true;
    },
    [onBoardUpdate, onInstanceMismatch, sessionInstanceId],
  );

  const absorbPresalesOut = useCallback(
    (presales: GoalsStartPresalesOut | null, fallbackCheck: PresalesDeliveryCheckOut | null, goal: BoardGoal | null) => {
      const frozenGoalId = goal?.id ?? liveGoalRef.current?.id ?? '';
      if (presales) {
        setResult(presales);
        if (frozenGoalId) onResultChange?.(frozenGoalId, presales);
        setMaterials((prev) => mergeMaterials(prev, presales.materials));
        if (presales.demand) {
          setDemandOut(presales.demand);
          if (!formDirtyRef.current) {
            setFormState(demandFormFromDemand(presales.demand));
          } else {
            setFormState((prev) => ({ ...demandFormFromDemand(presales.demand), ...stripEmpty(prev) }));
          }
        }
        const check = presales.delivery_check ?? fallbackCheck ?? goal?.presales_check ?? null;
        if (check) setDeliveryCheck(check);
        else if (presales.status === 'no_match' || presales.status === 'needs_materials') {
          setDeliveryCheck(null);
        }
      } else if (fallbackCheck) {
        setDeliveryCheck(fallbackCheck);
      } else if (goal?.presales_check) {
        setDeliveryCheck(goal.presales_check);
      }
      if (goal?.presales_demand) {
        setDemandOut(goal.presales_demand);
        if (!formDirtyRef.current) {
          setFormState(demandFormFromDemand(goal.presales_demand));
        } else {
          setFormState((prev) => ({ ...demandFormFromDemand(goal.presales_demand), ...stripEmpty(prev) }));
        }
      }
    },
    [onResultChange],
  );

  const absorbOutcome = useCallback(
    (board: BoardOut, frozenGoalId: string) => {
      const goal = board.goals.find((g) => g.id === frozenGoalId) ?? null;
      absorbPresalesOut(board.presales ?? null, board.delivery_check ?? null, goal);
    },
    [absorbPresalesOut],
  );

  const refresh = useCallback(async () => {
    const goal = liveGoalRef.current;
    if (!open || !goal) return;
    const gen = genRef.current;
    readAbortRef.current?.abort();
    const ctrl = new AbortController();
    readAbortRef.current = ctrl;
    setPreviewLoading(true);
    setError('');
    try {
      const built = buildPresalesDemandArgs(formRef.current, {
        materials: materialsRef.current,
      });
      const out = await previewPresalesWorkflow(
        client,
        {
          draft: {
            title: goal.title,
            objective: goal.objective || goal.title,
            constraints: goal.constraints,
            acceptance: goal.acceptance,
          },
          presales: built.args ?? {},
          expected_backend_instance_id: sessionInstanceId,
        },
        ctrl.signal,
      );
      if (ctrl.signal.aborted || !mountedRef.current || gen !== genRef.current) return;
      if (out.instance_id && sessionInstanceId && out.instance_id !== sessionInstanceId) {
        onInstanceMismatch(out.instance_id);
        return;
      }
      if (out.presales_materials) {
        setMaterials((prev) => mergeMaterials(prev, out.presales_materials));
      }
      if (out.presales_demand) {
        setDemandOut(out.presales_demand);
      }
      setPreviewResources(out.resources ?? out.suggestion?.resources ?? null);
      setPreviewSuggestion(out.suggestion ?? null);
      setPreviewManualOptions(out.manual_options ?? []);
    } catch (err: unknown) {
      if (ctrl.signal.aborted || !mountedRef.current || gen !== genRef.current) return;
      setError(formatProblemNotice(err, '核实单店资料与顾客条件失败。'));
    } finally {
      if (readAbortRef.current === ctrl) {
        readAbortRef.current = null;
        if (mountedRef.current && gen === genRef.current) setPreviewLoading(false);
      }
    }

    // 正式原件读取只走 ui.presales.reply.read；展示/复制路径不再自动触发 verify_delivery 写入。
  }, [applyBoardSafely, canBoardApply, client, onInstanceMismatch, open, sessionInstanceId]);

  // 打开弹窗或目标修订变化时只做只读刷新；绝不重派命令、不清空输入与绑定、不中断在途写动作。
  const goalRevision = liveGoal?.revision ?? 0;
  useEffect(() => {
    if (!open || !goalId) {
      genRef.current += 1;
      verifiedKeyRef.current = '';
      readAbortRef.current?.abort();
      readAbortRef.current = null;
      return;
    }
    if (submitRef.current) return;
    void refresh();
  }, [open, goalId, goalRevision, refresh]);

  const availability = useMemo(
    () => inspectPresalesWorkflowMaterials(materials, capabilitiesPresales),
    [materials, capabilitiesPresales],
  );

  const storeBindingError = useMemo(
    () => checkStoreBinding(materials, demandOut),
    [materials, demandOut],
  );

  const builtDemand = useMemo(
    () => buildPresalesDemandArgs(form, { materials }),
    [form, materials],
  );

  const missingLabels = useMemo(
    () => describeMissing(demandOut?.missing, { defaultCurrency: materials?.currency }),
    [demandOut, materials?.currency],
  );

  const effectiveDeliveryCheck = useMemo(
    () => resolveEffectiveDeliveryCheck(liveGoal, deliveryCheck),
    [liveGoal, deliveryCheck],
  );

  const noMatchOutcome = useMemo(
    () => derivePresalesNoMatchOutcome(liveGoal, result),
    [liveGoal, result],
  );

  const pendingQuestion = liveGoal?.pending_question ?? null;
  const hasDelivery = Boolean(latestPresalesDelivery(liveGoal));
  const recordedFit = liveGoal?.presales_demand?.fit;
  const fitChanged = Boolean(form.fit && (recordedFit || form.fit.styles.trim()) &&
    JSON.stringify(form.fit) !== JSON.stringify(demandFormFromDemand(liveGoal?.presales_demand).fit));
  const mode: PresalesWorkflowMode = useMemo(() => {
    if (!liveGoal || liveGoal.suite?.suite_id !== PRESALES_SUIT_ID) return 'blocked';
    if (fitChanged && (hasDelivery || recordedFit)) return 'reopen';
    if (hasDelivery && pendingQuestion?.kind === 'score' && pendingQuestion.score?.allow_skip &&
        composerWords && composerWords !== liveGoal.objective?.trim()) return 'reopen';
    if (pendingQuestion) {
      return isPresalesClarifyQuestion(liveGoal) ? 'answer' : 'score';
    }
    return hasDelivery ? 'reopen' : 'start';
  }, [liveGoal, pendingQuestion, hasDelivery, recordedFit, fitChanged, composerWords]);

  const bindingError = useMemo(() => {
    if (!liveGoal) return '请先选择一个客服目标。';
    if (composerWords !== undefined && liveGoal.status === 'completed') return '咨询已完成，仅供核对。';
    if (!canBoardApply) return '当前会话没有看板写权限，无法发起客服草稿。';
    if (liveGoal.suite?.suite_id !== PRESALES_SUIT_ID) {
      return '当前目标未绑定客服套件，不能生成客服草稿。';
    }
    return '';
  }, [liveGoal, canBoardApply, composerWords]);

  const submitAnswer = useCallback(async () => {
    setStartOut(null);
    setOutcomeKind('answer');
    setAnswerReplyRef(null);
    const goal = liveGoalRef.current;
    const q = goal?.pending_question;
    if (!goal || !q || mode !== 'answer' || submitRef.current) return;
    const bound = answerBindingRef.current;
    if (!q.question_revision || q.question_revision <= 0 || q.goal_id !== goal.id ||
        !bound || bound.goalId !== goal.id || bound.specRevision !== goal.spec_revision ||
        bound.questionId !== q.id || bound.questionRevision !== q.question_revision) {
      setError('题面已更新或尚未绑定当前问题；请重新填写后再提交，旧值不会自动提交。');
      return;
    }
    if (q.allow_empty === false && !q.allow_custom && answer.selectedIds.length === 0 && !answer.skipped) {
      setError('请先选择一项再答复。');
      return;
    }
    if (q.kind === 'text' && !q.allow_empty && !answer.text.trim() && !answer.skipped) {
      setError(q.min_length ? `请至少输入 ${q.min_length} 个字符。` : '请先填写答复内容。');
      return;
    }
    if (q.kind === 'single' && answer.useCustom && !answer.customText.trim()) {
      setError('请填写自填答复内容。');
      return;
    }
    if (q.kind === 'single' && !answer.useCustom && answer.selectedIds.length === 0 && !answer.skipped) {
      setError('请选择一项或切换为自填。');
      return;
    }
    if (q.kind === 'multi' && answer.selectedIds.length === 0 && !answer.skipped && q.min_select !== 0) {
      setError(q.min_select ? `请至少选择 ${q.min_select} 项。` : '请至少选择一项。');
      return;
    }

    const signature = [
      'ans',
      goal.id,
      goal.revision,
      q.id,
      q.question_revision,
      answer.selectedIds.join(','),
      answer.useCustom ? '1' : '0',
      answer.customText,
      answer.text,
      answer.skipped ? '1' : '0',
    ].join('|');

    const prevPending = pendingRef.current;
    const commandId =
      prevPending && prevPending.signature === signature
        ? prevPending.commandId
        : newPresalesCommandId('ans');
    pendingRef.current = {
      kind: 'ans',
      commandId,
      signature,
      label: '答复并继续生成草稿',
      message: '',
    };

    const ctrl = new AbortController();
    actionAbortRef.current?.abort();
    actionAbortRef.current = ctrl;
    const gen = genRef.current;
    submitRef.current = true;
    setSubmitting(true);
    setError('');
    setNotice('');
    try {
      const board = await answerPresalesAndContinue(
        client,
        {
          commandId,
          goalId: goal.id,
          expectedRevision: goal.revision,
          questionId: q.id,
          questionRevision: q.question_revision,
          selectedIds: answer.selectedIds,
          useCustom: answer.useCustom,
          customText: answer.useCustom ? answer.customText : undefined,
          text: q.kind === 'text' ? answer.text : undefined,
          skipped: answer.skipped,
        },
        ctrl.signal,
      );
      if (ctrl.signal.aborted) {
        setPendingCommand({
          ...pendingRef.current!,
          message: `答复并继续生成草稿在关闭窗口时被中断，未确认后台回执；可复用原命令编号 ${commandId} 核查结果，不会重复执行。`,
        });
        return;
      }
      if (!mountedRef.current || gen !== genRef.current) return;
      if (!applyBoardSafely(board, goal.id)) return;
      pendingRef.current = null;
      setPendingCommand(null);
      absorbOutcome(board, goal.id);
      setAnswerReplyRef(presalesReplyRefFromAnswerReceipt(
        board, commandId, goal.id, board.workspace?.workspace_id || '',
      ));
      verifiedKeyRef.current = '';
      answerBindingRef.current = null;
      setAnswer({ ...EMPTY_ANSWER });
      setExplicitConfirmed(false);
      setNotice(
        board.presales?.status === 'ask_user'
          ? '已记录本项条件，继续补充下一项顾客条件。'
          : board.presales?.status === 'draft'
            ? '已生成待人工审核草稿，请在下方核对来源与限制；草稿不会外发。'
            : board.presales?.status === 'no_match'
              ? sanitizePresalesUserText(
                  board.presales.summary || '按当前条件没有可推荐商品，未凑数；可修改条件后重新生成。',
                )
              : '',
      );
      void onReadOnlySync({ forceBoardGet: true });
    } catch (err: unknown) {
      if (ctrl.signal.aborted) {
        if (mountedRef.current && pendingRef.current) {
          setPendingCommand({
            ...pendingRef.current,
            message: `答复并继续生成草稿被中断，未确认后台回执；可复用原命令编号 ${commandId} 核查结果，不会重复执行。`,
          });
        }
        return;
      }
      if (!mountedRef.current || gen !== genRef.current) return;
      const msg = formatProblemNotice(err, '答复并继续生成草稿失败。');
      if (isBackendChangedError(err)) {
        pendingRef.current = null;
        setPendingCommand(null);
        setError(msg);
        return;
      }
      if (isUncertainCommandError(err)) {
        setPendingCommand({
          ...pendingRef.current!,
          message: `未收到后台回执（${msg}）。可复用原命令编号 ${commandId} 核查结果，不会重复执行。`,
        });
        setError('');
        return;
      }
      pendingRef.current = null;
      setPendingCommand(null);
      setError(msg);
      const code = err instanceof WebAPIError ? err.code.toLowerCase() : '';
      if (
        code.includes('revision') ||
        code === 'invalidstate' ||
        code === 'conflict' ||
        code === 'notfound'
      ) {
        setNotice('目标已被另一端更新，本次旧答复未生效；您的输入已保留，请核对最新待答项后再提交。');
        void onReadOnlySync({ forceBoardGet: true });
      }
    } finally {
      if (actionAbortRef.current === ctrl) actionAbortRef.current = null;
      submitRef.current = false;
      if (mountedRef.current && gen === genRef.current) setSubmitting(false);
    }
  }, [absorbOutcome, answer, applyBoardSafely, client, mode, onReadOnlySync]);

  const submitStartOrReopen = useCallback(async () => {
    const goal = liveGoalRef.current;
    if (!goal || (mode !== 'start' && mode !== 'reopen') || submitRef.current) return;
    setAnswerReplyRef(null);
    if (!explicitConfirmed) {
      setError('请先勾选确认，明确发起后才会创建或重开草稿。');
      return;
    }
    if (builtDemand.error) {
      setError(builtDemand.error);
      return;
    }
    if (!availability.usable) {
      setError(availability.reason);
      return;
    }
    if (storeBindingError) {
      setError(storeBindingError);
      return;
    }
    const isReopen = mode === 'reopen';
    const modelReopen = isReopen && formRef.current.interpretObjective === true;
    const currentObjective = (goal.objective ?? '').trim();
    const submittedObjective = modelReopen ? reopenWords.trim() : currentObjective;
    if (formRef.current.interpretObjective && (!submittedObjective ||
        new TextEncoder().encode(submittedObjective).length > 4096)) {
      setError(isReopen
        ? '请填写本轮顾客续话（作为原目标新原话，最多 4096 字节）。'
        : '请核对当前目标的合成顾客原话（最多 4096 字节）。');
      return;
    }
    if (!formRef.current.interpretObjective && goal.presales_demand?.fit && !formRef.current.fit?.styles.trim()) {
      setError('原目标已记录款号，请填写修正后的明确款号。');
      return;
    }
    if (isReopen && !reopenReason.trim()) {
      setError('请填写重开原因（例如顾客调整预算或场合）。');
      return;
    }

    const label = isReopen ? '在原目标重开并重新生成' : noMatchOutcome ? '修改条件后重新生成' : '发起并生成草稿';
    const signature = [
      isReopen ? 'reopen' : 'work',
      goal.id,
      goal.revision,
      JSON.stringify(formRef.current),
      reopenReason.trim(),
      modelReopen ? submittedObjective : '',
    ].join('|');

    const prevPending = pendingRef.current;
    const reusePending = prevPending && prevPending.signature === signature ? prevPending : null;
    const commandId = reusePending
      ? reusePending.commandId
      : newPresalesCommandId(isReopen ? 'reopen' : 'start');
    const startCommandId = reusePending?.startCommandId ?? deriveStartCommandId(commandId);
    pendingRef.current = {
      kind: isReopen ? 'reopen' : 'work',
      commandId,
      startCommandId,
      reopenedGoal: reusePending?.reopenedGoal,
      signature,
      label,
      message: '',
    };

    const ctrl = new AbortController();
    actionAbortRef.current?.abort();
    actionAbortRef.current = ctrl;
    const gen = genRef.current;
    submitRef.current = true;
    setSubmitting(true);
    setError('');
    setNotice('');

    try {
      // 1. 生成或重开前先只读核实当前授权店铺、实际资料修订与摘要，杜绝沿用过时修订或来源类型。
      let freshMaterials = materialsRef.current;
      let freshDemand = demandRef.current;
      try {
        const preBuilt = buildPresalesDemandArgs(formRef.current, { materials: freshMaterials });
        const previewOut = await previewPresalesWorkflow(
          client,
          {
            draft: {
              title: goal.title,
              objective: submittedObjective || goal.title,
              constraints: goal.constraints,
              acceptance: goal.acceptance,
            },
            presales: preBuilt.args ?? {},
            expected_backend_instance_id: sessionInstanceId,
          },
          ctrl.signal,
        );
        if (ctrl.signal.aborted || !mountedRef.current || gen !== genRef.current) return;
        if (previewOut.instance_id && sessionInstanceId && previewOut.instance_id !== sessionInstanceId) {
          onInstanceMismatch(previewOut.instance_id);
          return;
        }
        if (previewOut.presales_materials) {
          freshMaterials = mergeMaterials(freshMaterials, previewOut.presales_materials);
          setMaterials(freshMaterials);
        }
        if (previewOut.presales_demand) {
          freshDemand = previewOut.presales_demand;
          setDemandOut(freshDemand);
        }
      } catch (preErr: unknown) {
        if (ctrl.signal.aborted || !mountedRef.current || gen !== genRef.current) return;
        pendingRef.current = null;
        setPendingCommand(null);
        setError(formatProblemNotice(preErr, '重新核实单店授权与资料修订失败，已取消发起。'));
        return;
      }

      const freshAvail = inspectPresalesWorkflowMaterials(freshMaterials, capabilitiesPresales);
      if (!freshAvail.usable) {
        pendingRef.current = null;
        setPendingCommand(null);
        setError(freshAvail.reason);
        return;
      }
      const freshStoreErr = checkStoreBinding(freshMaterials, freshDemand);
      if (freshStoreErr) {
        pendingRef.current = null;
        setPendingCommand(null);
        setError(freshStoreErr);
        return;
      }
      const freshBuilt = buildPresalesDemandArgs({
        ...formRef.current, interpretObjective: formRef.current.interpretObjective ?? false,
      }, { materials: freshMaterials });
      if (freshBuilt.error) {
        pendingRef.current = null;
        setPendingCommand(null);
        setError(freshBuilt.error);
        return;
      }

      // 2. 重开模式：先执行 reopen_goal（撤回旧待审稿，保留原目标 ID、历史版本、依据与评分），
      //    再紧接经 ui.goals.start 复用同一原目标生成新版本草稿。
      let targetGoal = goal;
      if (isReopen) {
        if (pendingRef.current?.reopenedGoal) {
          targetGoal = pendingRef.current.reopenedGoal;
        } else {
          const reopenedBoard = await reopenPresalesGoal(
            client,
            {
              commandId,
              goalId: goal.id,
              expectedRevision: goal.revision,
              reason: reopenReason.trim(),
              ...(modelReopen ? { objective: submittedObjective } : {}),
              presales: freshBuilt.args,
              withdrawActiveDraft: true,
            },
            ctrl.signal,
          );
          if (ctrl.signal.aborted) {
            setPendingCommand({
              ...pendingRef.current!,
              message: `${label}在关闭窗口时被中断，未确认后台回执；可复用原命令编号 ${commandId} 核查结果，不会重复执行。`,
            });
            return;
          }
          if (!mountedRef.current || gen !== genRef.current) return;
          if (!applyBoardSafely(reopenedBoard, goal.id)) return;
          const updatedGoal = reopenedBoard.goals.find((g) => g.id === goal.id);
          if (!updatedGoal) {
            pendingRef.current = null;
            setPendingCommand(null);
            setError('重开成功但未在看板中找到原目标，请刷新后核对最新状态。');
            void onReadOnlySync({ forceBoardGet: true });
            return;
          }
          targetGoal = updatedGoal;
          if (pendingRef.current) {
            const updatedSignature = [
              'reopen',
              goal.id,
              updatedGoal.revision,
              JSON.stringify(formRef.current),
              reopenReason.trim(),
              modelReopen ? submittedObjective : '',
            ].join('|');
            pendingRef.current = {
              ...pendingRef.current,
              reopenedGoal: updatedGoal,
              signature: updatedSignature,
            };
          }
        }
      }

      // 3. 在原目标启动客服套件生成新草稿（或返回结构化无匹配/待补条件），
      //    优先走 ui.goals.start（复用同一 goal_id 与最新修订），确保无匹配结构化返回而非报错。
      const canStartGoal = typeof client.startGoal === 'function';
      if (canStartGoal) {
        const startOut: GoalsStartOut = await startPresalesWorkflowGoal(
          client,
          buildExistingGoalStartArgs(targetGoal, startCommandId, sessionInstanceId, freshBuilt.args,
            modelReopen ? submittedObjective : undefined),
          ctrl.signal,
        );
        if (ctrl.signal.aborted) {
          setPendingCommand({
            ...pendingRef.current!,
            message: `${label}在生成新草稿阶段被中断，未确认后台回执；可复用原命令编号 ${startCommandId} 核查结果，不会重复执行。`,
          });
          return;
        }
        if (!mountedRef.current || gen !== genRef.current) return;
        if (startOut.instance_id && sessionInstanceId && startOut.instance_id !== sessionInstanceId) {
          onInstanceMismatch(startOut.instance_id);
          return;
        }
        pendingRef.current = null;
        setPendingCommand(null);
        formDirtyRef.current = false;
        verifiedKeyRef.current = '';
        setExplicitConfirmed(false);
        if (isReopen) {
          setReopenReason('');
          setReopenWordsState(targetGoal.objective || '');
        }
        setStartOut(startOut);
        setOutcomeKind('start');
        absorbPresalesOut(startOut.presales ?? null, startOut.presales?.delivery_check ?? null, targetGoal);
        const pStatus = startOut.presales?.status;
        const dlvVer = startOut.presales?.delivery?.version;
        setNotice(
          pStatus === 'draft'
            ? isReopen
              ? `已在原目标重开并生成新版待审草稿${dlvVer ? `（v${dlvVer}）` : ''}，原历史交付、依据与评分均保留；草稿不会外发。`
              : `已按当前条件生成待审草稿${dlvVer ? `（v${dlvVer}）` : ''}，请核对来源与限制；草稿不会外发。`
            : pStatus === 'ask_user'
              ? '条件仍不完整，请就地答复后续问题。'
              : pStatus === 'no_match'
                ? sanitizePresalesUserText(
                    startOut.presales?.summary ||
                      '资料完整，但没有满足本次条件的款式；未放宽预算、库存、场合或店铺范围。',
                  )
                : pStatus === 'needs_materials'
                  ? sanitizePresalesUserText(startOut.presales?.summary || '单店资料待补齐，未生成草稿。')
                  : '已提交至后台，正在同步最新草稿状态。',
        );
        void onReadOnlySync({ forceBoardGet: true });
        return;
      }

      // 兼容回退：未注入 startGoal 时走看板 start_work
      const board = await startPresalesWork(
        client,
        {
          commandId: startCommandId,
          goalId: targetGoal.id,
          expectedRevision: targetGoal.revision,
          presales: freshBuilt.args,
        },
        ctrl.signal,
      );
      if (ctrl.signal.aborted) {
        setPendingCommand({
          ...pendingRef.current!,
          message: `${label}在关闭窗口时被中断，未确认后台回执；可复用原命令编号 ${startCommandId} 核查结果，不会重复执行。`,
        });
        return;
      }
      if (!mountedRef.current || gen !== genRef.current) return;
      if (!applyBoardSafely(board, targetGoal.id)) return;
      pendingRef.current = null;
      setPendingCommand(null);
      formDirtyRef.current = false;
      verifiedKeyRef.current = '';
      setExplicitConfirmed(false);
      if (isReopen) {
        setReopenReason('');
        setReopenWordsState(targetGoal.objective || '');
      }
      absorbOutcome(board, targetGoal.id);
      setNotice(
        board.presales?.status === 'draft'
          ? '已按当前条件在原目标生成待审草稿，历史交付、依据与评分均保留。'
          : board.presales?.status === 'ask_user'
            ? '条件仍不完整，请就地答复后续问题。'
            : board.presales?.status === 'no_match'
              ? sanitizePresalesUserText(
                  board.presales.summary || '按当前条件没有可推荐商品，未凑数；可修改条件后重新生成。',
                )
              : '',
      );
      void onReadOnlySync({ forceBoardGet: true });
    } catch (err: unknown) {
      if (ctrl.signal.aborted) {
        if (mountedRef.current && pendingRef.current) {
          const pendingCmd = pendingRef.current.reopenedGoal
            ? pendingRef.current.startCommandId || commandId
            : commandId;
          setPendingCommand({
            ...pendingRef.current,
            message: `${label}被中断，未确认后台回执；可复用原命令编号 ${pendingCmd} 核查结果，不会重复执行。`,
          });
        }
        return;
      }
      if (!mountedRef.current || gen !== genRef.current) return;
      const reopenedAlready = Boolean(isReopen && pendingRef.current?.reopenedGoal);
      const msg = formatProblemNotice(err, `${label}失败。`);
      if (isBackendChangedError(err)) {
        pendingRef.current = null;
        setPendingCommand(null);
        setError(msg);
        return;
      }
      if (isUncertainCommandError(err)) {
        const pendingCmd = reopenedAlready
          ? pendingRef.current?.startCommandId || commandId
          : commandId;
        setPendingCommand({
          ...pendingRef.current!,
          message: `未收到后台回执（${msg}）。可复用原命令编号 ${pendingCmd} 核查结果，不会重复执行。`,
        });
        setError('');
        return;
      }
      pendingRef.current = null;
      setPendingCommand(null);
      setError(msg);
      const code = err instanceof WebAPIError ? err.code.toLowerCase() : '';
      if (
        code.includes('revision') ||
        code === 'invalidstate' ||
        code === 'conflict' ||
        code === 'notfound'
      ) {
        setNotice('目标或资料状态已变化，本次操作未生成新草稿；您的输入已保留，请核对最新状态后再提交。');
        void onReadOnlySync({ forceBoardGet: true });
      } else if (reopenedAlready) {
        setNotice('原草稿已撤回，但新版草稿生成失败；历史版本、依据与评分均保留，请核对最新状态后重试。');
        void onReadOnlySync({ forceBoardGet: true });
      }
    } finally {
      if (actionAbortRef.current === ctrl) actionAbortRef.current = null;
      submitRef.current = false;
      if (mountedRef.current && gen === genRef.current) setSubmitting(false);
    }
  }, [
    absorbOutcome,
    absorbPresalesOut,
    applyBoardSafely,
    availability,
    builtDemand,
    capabilitiesPresales,
    client,
    explicitConfirmed,
    mode,
    noMatchOutcome,
    onInstanceMismatch,
    onReadOnlySync,
    reopenReason,
    reopenWords,
    sessionInstanceId,
    storeBindingError,
  ]);

  const retryPending = useCallback(async () => {
    const pending = pendingRef.current;
    if (!pending) return;
    if (pending.kind === 'ans') {
      await submitAnswer();
      return;
    }
    await submitStartOrReopen();
  }, [submitAnswer, submitStartOrReopen]);

  const resetFormToGoal = useCallback(() => {
    formDirtyRef.current = false;
    setFormState(demandFormFromDemand(liveGoalRef.current?.presales_demand ?? demandRef.current ?? null));
    setError('');
  }, []);

  return {
    form,
    fitChanged,
    setForm,
    mode,
    bindingError,
    materials,
    availability,
    storeBindingError,
    demandOut,
    previewResources,
    previewSuggestion,
    previewManualOptions,
    missingLabels,
    builtDemand,
    previewLoading,
    result,
    startOut,
    outcomeKind,
    deliveryCheck: effectiveDeliveryCheck,
    noMatchOutcome,
    verifying: false,
    answerReplyRef,
    submitting,
    error,
    notice,
    pendingCommand,
    answer,
    setAnswer: updateAnswer,
    reopenReason,
    setReopenReason,
    reopenWords,
    setReopenWords,
    explicitConfirmed,
    setExplicitConfirmed,
    refresh,
    submitAnswer,
    submitStartOrReopen,
    retryPending,
    resetFormToGoal,
    clearError: () => setError(''),
  };
}

export type PresalesWorkflowController = ReturnType<typeof usePresalesWorkflowController>;

/** 已有输入（用户刚修改）优先于后端归并条件，避免刷新覆盖。 */
function stripEmpty(prev: PresalesDemandFormState): Partial<PresalesDemandFormState> {
  const out: Partial<PresalesDemandFormState> = {};
  if (prev.interpretObjective !== undefined) out.interpretObjective = prev.interpretObjective;
  if (prev.fit) out.fit = prev.fit;
  if (prev.budgetText.trim()) out.budgetText = prev.budgetText;
  if (prev.currency.trim()) out.currency = prev.currency;
  if (prev.limitText.trim()) out.limitText = prev.limitText;
  if (prev.occasion.trim()) out.occasion = prev.occasion;
  if (prev.preferencesText.trim()) out.preferencesText = prev.preferencesText;
  if (prev.constraintsText.trim()) out.constraintsText = prev.constraintsText;
  if (prev.explanation.trim()) out.explanation = prev.explanation;
  return out;
}
