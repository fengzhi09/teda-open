import type { PresalesController, PresalesWorkspaceTab } from '../presales';
import type { WebSessionOut } from '../api/types';
import { SaveGoalDialog } from '../goalStart/SaveGoalDialog';
import { useEffect, useId, useRef, useState, type KeyboardEvent } from 'react';
import type { TedaWebClient } from '../api/client';
import type { BoardGoal, BoardOut, CapabilitiesOut } from '../api/types';
import { isTaskActiveStage } from '../t55/pendingUtils';
import { QuestionAnswerForm } from './PresalesWorkflowDialog';
import {
  isPresalesClarifyQuestion,
  isPresalesDeliveryWithdrawn,
  latestPresalesDelivery,
  PRESALES_SUIT_ID,
  resolveEffectiveDeliveryCheck,
  sanitizePresalesUserText,
} from './presalesWorkflowUtils';
import {
  usePresalesConsultationController,
  type PresalesConsultationRecord,
  type PresalesGoalEditState,
} from './usePresalesConsultationController';
import {
  presalesReplyRefFromDelivery,
  presalesReplyRefFromStart,
  replyScopeMatches,
  usePresalesReplyLive,
  type PresalesReplyRef,
  type PresalesReplyScope,
} from './presalesReplyRead';
import './presalesWorkflow.css';
import './presalesConsultation.css';

export interface PresalesConsultationViewProps {
  store?: PresalesController;
  session?: WebSessionOut;
  onManageStore?: (tab: PresalesWorkspaceTab) => void;
  saveRequest?: number;
  visible: boolean;
  focusNonce: number;
  client: TedaWebClient;
  instanceId: string;
  workspaceId: string;
  configRevision: string;
  workspaceLabel: string;
  projectLabel: string;
  capabilities?: CapabilitiesOut | null;
  board?: BoardOut | null;
  onExit: () => void;
  onBoardUpdate?: (board: BoardOut) => void;
  onInstanceMismatch?: (observedInstanceId: string) => void;
  onOpenGoal?: (goalId: string) => void;
  onOpenScoreQuestion?: (goalId: string) => void;
}

function consultationStatus(rec: PresalesConsultationRecord): string {
  if (rec.result) return rec.result.presales?.status_label || rec.result.presales?.status || '已收到回执';
  if (rec.submitting) return '生成中…';
  if (rec.command) return rec.startError ? '待核对' : '已确认';
  return rec.words.trim() ? '草稿' : '空白';
}

function consultationStore(rec: PresalesConsultationRecord, verifiedStore?: string): string {
  return rec.result?.presales?.materials.store || rec.shop?.store || verifiedStore || '店铺待核实';
}

function shortDigest(digest?: string): string {
  if (!digest) return '未提供';
  return digest.length > 16 ? `${digest.slice(0, 16)}…` : digest;
}

const FIT_FACT_LABEL: Record<string, string> = {
  out_of_stock: '缺货',
  stock_unknown: '库存待核实',
};

type FollowupBinding = PresalesReplyRef & { subject: string; consultationId: string };

function presalesObservationFacts(result: PresalesConsultationRecord['result']): string[] {
  const queries = result?.presales?.fit_queries ?? [];
  const seen = new Set<string>();
  const facts: string[] = [];
  for (const query of queries) {
    for (const item of query.observations ?? []) {
      const label = FIT_FACT_LABEL[item.state];
      if (!label) continue;
      const parts = [item.style, item.color, item.size].filter((part): part is string => Boolean(part?.trim()));
      if (!parts.length) continue;
      const key = `${parts.join('|')}|${item.state}`;
      if (seen.has(key)) continue;
      seen.add(key);
      facts.push(`${parts.join(' · ')}：${label}`);
    }
  }
  return facts;
}

export function PresalesConsultationView({
  store, session, onManageStore, saveRequest,
  visible,
  focusNonce,
  client,
  instanceId,
  workspaceId,
  configRevision,
  workspaceLabel,
  projectLabel,
  capabilities,
  board,
  onExit,
  onBoardUpdate,
  onInstanceMismatch,
  onOpenGoal,
  onOpenScoreQuestion,
}: PresalesConsultationViewProps) {
  const controller = usePresalesConsultationController({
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
  });
  const { activeRecord: active, activeReadiness: readiness, activeResultView: resultView,
    activeOpeningView: openingView, activeGoalState } = controller;
  const status = readiness.status;
  const [saving, setSaving] = useState(false);
  const [saved, setSaved] = useState<Record<string, { id: string; title: string; words: string }>>({});
  const [clearId, setClearId] = useState('');
  const [modelHelp, setModelHelp] = useState(false);
  const lastSaveRequest = useRef(saveRequest);
  const verifiedStore = status?.active_store || readiness.materials?.store || '';
  const textareaRef = useRef<HTMLTextAreaElement | null>(null);
  const helpButtonRef = useRef<HTMLButtonElement | null>(null);
  const pendingFocusRef = useRef(false);
  const lastFocusNonceRef = useRef(0);
  useEffect(() => {
    if (!visible || saveRequest === lastSaveRequest.current) return;
    lastSaveRequest.current = saveRequest;
    if (active?.words.trim() && !active.command) setSaving(true);
    else textareaRef.current?.focus();
  }, [active, saveRequest, visible]);
  const goalAnswerRef = useRef<HTMLDivElement | null>(null);
  const followupRef = useRef<HTMLTextAreaElement | null>(null);
  const goalResultRef = useRef<HTMLElement | null>(null);
  const goalFocusPendingRef = useRef(false);
  const goalResultFocusPendingRef = useRef(false);
  const [goalFocusNonce, setGoalFocusNonce] = useState(0);
  const [helpOpen, setHelpOpen] = useState(false);
  const [followupOpen, setFollowupOpen] = useState(false);
  const [followupBinding, setFollowupBinding] = useState<Record<string, FollowupBinding>>({});

  const viewRef = useRef<HTMLElement | null>(null);
  const confirmAreaRef = useRef<HTMLFormElement | null>(null);
  const revealRef = useRef<{
    kind: 'consult' | 'answer' | 'followup';
    id: string;
    commandId?: string;
    startCommandId?: string;
    questionId?: string;
    questionRevision?: number;
    receiptAtSubmit?: PresalesGoalEditState['lastReceipt'];
  } | null>(null);
  const revealedKeyRef = useRef('');
  const userAwayRef = useRef(false);
  const programmaticScrollRef = useRef(false);
  const focusInView = (el: HTMLElement) => {
    el.focus({ preventScroll: true });
    const view = viewRef.current;
    if (!view) return;
    const rect = el.getBoundingClientRect();
    const vRect = view.getBoundingClientRect();
    const vv = window.visualViewport;
    const visTop = Math.max(vRect.top, vv ? vv.offsetTop : vRect.top);
    const visBottom = Math.min(vRect.bottom, vv ? vv.offsetTop + vv.height : vRect.bottom);
    const innerTop = visTop + 8;
    const innerBottom = visBottom - 8;
    let delta = 0;
    if (rect.top < innerTop) delta = rect.top - innerTop;
    else if (rect.bottom > innerBottom) delta = rect.bottom - innerBottom;
    if (delta === 0) return;
    const maxScroll = Math.max(0, view.scrollHeight - view.clientHeight);
    const nextScroll = Math.max(0, Math.min(maxScroll, view.scrollTop + delta));
    if (nextScroll !== view.scrollTop) {
      programmaticScrollRef.current = true;
      view.scrollTop = nextScroll;
    }
  };
  const disarmReveal = () => {
    revealRef.current = null;
    userAwayRef.current = true;
  };
  const armReveal = (
    kind: 'consult' | 'answer' | 'followup',
    id: string,
    receiptAtSubmit: PresalesGoalEditState['lastReceipt'] = null,
  ) => {
    userAwayRef.current = false;
    revealRef.current = { kind, id, receiptAtSubmit };
  };
  const uid = useId().replace(/:/g, '');
  const wordsId = `pc-words-${uid}`;
  const wordsHelpId = `pc-words-help-${uid}`;
  const costHelpId = `pc-cost-help-${uid}`;
  const titleId = `pc-title-${uid}`;
  const titleHelpId = `pc-title-help-${uid}`;
  const helpId = `pc-help-${uid}`;
  const followupId = `pc-followup-${uid}`;
  const followupHelpId = `pc-followup-help-${uid}`;
  const reasonId = `pc-reason-${uid}`;
  const selectedGoal = controller.selectedGoal;
  const selectedGoalState = controller.selectedGoalState;
  const selectedPendingQ = selectedGoal?.pending_question ?? null;
  const selectedClarify = Boolean(selectedGoal && selectedPendingQ && isPresalesClarifyQuestion(selectedGoal));
  const selectedScorePending = Boolean(selectedPendingQ && !selectedClarify);
  const selectedAnswerBound = Boolean(
    selectedClarify && selectedGoal && selectedPendingQ && selectedPendingQ.question_revision > 0 &&
    selectedPendingQ.goal_id === selectedGoal.id && selectedGoalState?.answerBinding &&
    selectedGoalState.answerBinding.goalId === selectedGoal.id &&
    selectedGoalState.answerBinding.specRevision === selectedGoal.spec_revision &&
    selectedGoalState.answerBinding.questionId === selectedPendingQ.id &&
    selectedGoalState.answerBinding.questionRevision === selectedPendingQ.question_revision,
  );
  const armAnswerReveal = () => {
    if (!selectedGoal || !selectedPendingQ) return;
    const frozen = selectedGoalState?.answerCommand;
    const matching = frozen && frozen.goalId === selectedGoal.id &&
      frozen.questionId === selectedPendingQ.id &&
      frozen.questionRevision === selectedPendingQ.question_revision ? frozen.commandId : undefined;
    userAwayRef.current = false;
    revealRef.current = {
      kind: 'answer',
      id: selectedGoal.id,
      commandId: matching,
      questionId: selectedPendingQ.id,
      questionRevision: selectedPendingQ.question_revision,
      receiptAtSubmit: selectedGoalState?.lastReceipt ?? null,
    };
  };

  useEffect(() => {
    if (!visible || focusNonce === lastFocusNonceRef.current) return;
    lastFocusNonceRef.current = focusNonce;
    pendingFocusRef.current = true;
    controller.prepareEntry();
  }, [controller, focusNonce, visible]);

  useEffect(() => {
    if (!visible || !pendingFocusRef.current) return;
    const field = textareaRef.current;
    if (field && !field.disabled) {
      pendingFocusRef.current = false;
      field.focus({ preventScroll: true });
    }
  }, [active?.id, active?.command, active?.submitting, focusNonce, visible]);

  useEffect(() => {
    if (!visible || !goalFocusPendingRef.current || !selectedGoal) return;
    const el = selectedClarify
      ? goalAnswerRef.current?.querySelector<HTMLElement>('textarea,input:not([type="hidden"]):not([disabled])')
      : followupRef.current;
    if (el && !(el as HTMLInputElement).disabled) {
      goalFocusPendingRef.current = false;
      focusInView(el);
    }
  }, [visible, goalFocusNonce, selectedClarify, selectedGoal?.id,
    selectedPendingQ?.id, selectedPendingQ?.question_revision, selectedGoal?.revision]);

  const materials = readiness.materials;
  const presalesCaps = capabilities?.presales;
  const authorized = Boolean(status?.suite_authorized && status?.available !== false &&
    presalesCaps?.available !== false && (presalesCaps?.mode === undefined || presalesCaps.mode === 'formal') && !presalesCaps?.synthetic);
  const scopeBase = {
    instanceId, workspaceId, configRevision,
    visible: visible && Boolean(active || controller.selectedGoalId),
    formalAvailable: presalesCaps?.available !== false && status?.available !== false,
    mode: presalesCaps?.mode || 'formal',
    authorized,
    store: readiness.status?.active_store || materials?.store || '',
    team: readiness.status?.active_team || materials?.team || '',
    materialRevision: materials?.revision ? String(materials.revision) : '',
    materialDigest: materials?.source_digest || '',
  };
  const currentGoal = active?.result ? (board?.goals.find((g) => g.id === active.result?.goal_id) ?? null) : null;
  const currentDelivery = currentGoal ? latestPresalesDelivery(currentGoal) : null;
  const currentCheck = currentGoal ? resolveEffectiveDeliveryCheck(currentGoal, currentGoal.presales_check ?? null) : null;
  const currentPlainClarify = Boolean(currentGoal?.pending_question && isPresalesClarifyQuestion(currentGoal));
  const currentRefBase: PresalesReplyRef | null = active?.result && visible && !currentPlainClarify && !controller.selectedGoalId
    ? presalesReplyRefFromStart(active.result, active.command?.commandId, workspaceId)
    : null;
  const currentReplyRef: PresalesReplyRef | null = currentRefBase && currentGoal && currentDelivery && !currentPlainClarify &&
    currentDelivery.id === currentRefBase.deliveryId && currentDelivery.version === currentRefBase.deliveryVersion &&
    !isPresalesDeliveryWithdrawn(currentDelivery, currentCheck) && !currentCheck?.withdrawn && currentCheck?.valid !== false &&
    currentGoal.spec_revision === currentRefBase.goalSpecRevision
    ? { ...currentRefBase, goalRevision: currentGoal.revision }
    : (currentRefBase && !currentGoal ? currentRefBase : null);
  const currentReplyScope: PresalesReplyScope = {
    ...scopeBase,
    visible: scopeBase.visible && !controller.selectedGoalId,
    activeKey: `consult:${active?.id || ''}`,
    goalId: active?.result?.goal_id,
    goalRevision: currentGoal?.revision ?? active?.result?.goal_revision,
    goalSpecRevision: currentGoal?.spec_revision ?? active?.result?.goal_spec_revision,
    deliveryId: currentDelivery?.id ?? active?.result?.presales?.delivery?.id,
    deliveryVersion: currentDelivery?.version ?? active?.result?.presales?.delivery?.version,
    deliveryWithdrawn: Boolean(currentDelivery && isPresalesDeliveryWithdrawn(currentDelivery, currentCheck)),
    plainClarify: currentPlainClarify,
  };
  const consultLatestReplyRef: PresalesReplyRef | null = (() => {
    if (!visible || !active || !active.result || !active.command || active.submitting || controller.selectedGoalId) return null;
    if (!activeGoalState || activeGoalState.submitting || activeGoalState.followupCommand || activeGoalState.answerCommand) return null;
    if (!status || !authorized || !scopeBase.formalAvailable || scopeBase.mode !== 'formal') return null;
    if (!instanceId || status.instance_id !== instanceId || active.result.instance_id !== instanceId ||
        active.command.args.expected_backend_instance_id !== instanceId) return null;
    if (!workspaceId || status.workspace?.workspace_id !== workspaceId ||
        active.command.args.expected_workspace_id !== workspaceId) return null;
    if (active.result.workspace?.workspace_id && active.result.workspace.workspace_id !== workspaceId) return null;
    const goalId = active.result.goal_id;
    const pendingQ = currentGoal?.pending_question ?? null;
    const binding = followupBinding[goalId];
    if (!goalId || !currentGoal || currentGoal.id !== goalId || currentGoal.suite?.suite_id !== PRESALES_SUIT_ID) return null;
    if (!binding || binding.consultationId !== active.id || !binding.subject || status.subject !== binding.subject) return null;
    if (binding.workspaceId !== workspaceId || binding.goalId !== goalId) return null;
    const firstCommandId = active.command.commandId;
    if (!firstCommandId || binding.commandId !== firstCommandId || active.result.command_id !== firstCommandId) return null;
    if (!currentRefBase) return null;
    if (binding.goalSpecRevision !== currentRefBase.goalSpecRevision ||
        binding.deliveryId !== currentRefBase.deliveryId || binding.deliveryVersion !== currentRefBase.deliveryVersion ||
        binding.sourceRevision !== currentRefBase.sourceRevision || binding.sourceDigest !== currentRefBase.sourceDigest ||
        binding.store !== currentRefBase.store || binding.team !== currentRefBase.team ||
        binding.materialRevision !== currentRefBase.materialRevision || binding.materialDigest !== currentRefBase.materialDigest) return null;
    const receipt = activeGoalState.lastReceipt;
    const followupOut = activeGoalState.followupStartOut;
    if (!receipt || receipt.kind !== 'followup' || receipt.goalId !== goalId ||
        !receipt.startCommandId || !followupOut) return null;
    if (followupOut.goal_id !== goalId || followupOut.command_id !== receipt.startCommandId ||
        receipt.goalRevision !== followupOut.goal_revision) return null;
    if (followupOut.instance_id !== instanceId ||
        (followupOut.workspace?.workspace_id && followupOut.workspace.workspace_id !== workspaceId)) return null;
    const expectedConfig = (active.command.args.expected_config_revision ?? '').trim();
    if ((configRevision ?? '').trim() !== expectedConfig ||
        (status.workspace?.config_revision ?? '').trim() !== expectedConfig ||
        (followupOut.config_revision ?? '').trim() !== expectedConfig ||
        (followupOut.workspace?.config_revision ?? '').trim() !== expectedConfig) return null;
    const targetRef = presalesReplyRefFromStart(followupOut, receipt.startCommandId, workspaceId);
    if (!targetRef || targetRef.goalId !== goalId || targetRef.workspaceId !== workspaceId) return null;
    if (targetRef.deliveryVersion <= binding.deliveryVersion) return null;
    if (targetRef.sourceRevision !== binding.sourceRevision || targetRef.sourceDigest !== binding.sourceDigest) return null;
    if (targetRef.store !== binding.store || targetRef.team !== binding.team ||
        targetRef.materialRevision !== binding.materialRevision || targetRef.materialDigest !== binding.materialDigest) return null;
    if (!currentDelivery || currentGoal.spec_revision !== targetRef.goalSpecRevision ||
        currentDelivery.id !== targetRef.deliveryId || currentDelivery.version !== targetRef.deliveryVersion ||
        currentDelivery.source_revision !== targetRef.sourceRevision ||
        currentDelivery.source_digest !== targetRef.sourceDigest) return null;
    if (currentGoal.revision < targetRef.goalRevision) return null;
    if (currentDelivery.status !== 'draft' && currentDelivery.status !== 'ready') return null;
    if (isPresalesDeliveryWithdrawn(currentDelivery, currentCheck) ||
        currentCheck?.withdrawn || currentCheck?.valid === false) return null;
    if (currentGoal.current_task?.pending_approval) return null;
    if (isTaskActiveStage(currentGoal.current_task?.stage) ||
        isTaskActiveStage(currentGoal.current_task?.status)) return null;
    if (pendingQ) {
      if (pendingQ.kind !== 'score') return null;
      if (pendingQ.score?.delivery_id && pendingQ.score.delivery_id !== currentDelivery.id) return null;
      if (pendingQ.score?.delivery_version && pendingQ.score.delivery_version !== currentDelivery.version) return null;
    }
    if (!replyScopeMatches(currentReplyScope, targetRef)) return null;
    return { ...targetRef, goalRevision: currentGoal.revision };
  })();
  const currentReply = usePresalesReplyLive(client, currentReplyRef, currentReplyScope);
  const selGoal = controller.selectedGoal;
  const selState = controller.selectedGoalState;
  const selectedCheck = selGoal ? resolveEffectiveDeliveryCheck(selGoal, selGoal.presales_check ?? null) : null;
  const selectedPlainClarify = Boolean(selGoal?.pending_question && isPresalesClarifyQuestion(selGoal));
  const selectedWithdrawn = Boolean(selectedCheck?.withdrawn || selectedCheck?.valid === false);
  const selReceipt = selState?.lastReceipt ?? null;
  const followupOut = selReceipt?.kind === 'followup' ? selState?.followupStartOut ?? null : null;
  const answerReplyRef = selReceipt?.kind === 'answer' ? selReceipt.answerReplyRef ?? null : null;
  const selectedDelivery = selGoal && !selectedPlainClarify ? latestPresalesDelivery(selGoal) : null;
  const selectedReplyRef: PresalesReplyRef | null = (() => {
    if (!selGoal || !visible || selectedPlainClarify) return null;
    if (answerReplyRef) {
      if (answerReplyRef.goalId !== selGoal.id || answerReplyRef.workspaceId !== workspaceId) return null;
      if (selGoal.spec_revision !== answerReplyRef.goalSpecRevision) return null;
      if (!selectedDelivery || selectedDelivery.id !== answerReplyRef.deliveryId ||
          selectedDelivery.version !== answerReplyRef.deliveryVersion ||
          selectedDelivery.source_revision !== answerReplyRef.sourceRevision ||
          selectedDelivery.source_digest !== answerReplyRef.sourceDigest) return null;
      if (selectedWithdrawn || selectedCheck?.withdrawn || selectedCheck?.valid === false) return null;
      if (isPresalesDeliveryWithdrawn(selectedDelivery, selectedCheck)) return null;
      if (selGoal.pending_question && selGoal.pending_question.kind !== 'score') return null;
      if (selState?.answerCommand || selState?.followupCommand || selState?.submitting) return null;
      if (selGoal.revision < answerReplyRef.goalRevision) return null;
      return { ...answerReplyRef, goalRevision: selGoal.revision };
    }
    if (selReceipt?.kind === 'answer') return null;
    if (followupOut && selReceipt?.startCommandId) {
      const ref = presalesReplyRefFromStart(followupOut, selReceipt.startCommandId, workspaceId);
      if (!ref) return null;
      const d = followupOut.presales?.delivery;
      if (!d || d.status === 'withdrawn' || d.status === 'invalid') return null;
      if (selectedDelivery && (selectedDelivery.id !== ref.deliveryId || selectedDelivery.version !== ref.deliveryVersion)) return null;
      if (selectedWithdrawn || selectedCheck?.valid === false) return null;
      return selGoal.spec_revision === ref.goalSpecRevision ? { ...ref, goalRevision: selGoal.revision } : null;
    }
    if (selReceipt?.kind === 'followup') return null;
    return presalesReplyRefFromDelivery(selGoal, selectedDelivery, workspaceId, {
      store: materials?.store || '', team: materials?.team || '', revision: materials?.revision,
      source_digest: materials?.source_digest,
    }, {
      plainClarify: selectedPlainClarify,
      withdrawn: selectedWithdrawn,
      invalid: selectedCheck?.valid === false,
    });
  })();
  const selectedReplyScope: PresalesReplyScope = {
    ...scopeBase,
    activeKey: `goal:${selGoal?.id || ''}`,
    goalId: selGoal?.id,
    goalRevision: selGoal?.revision,
    goalSpecRevision: selGoal?.spec_revision,
    deliveryId: selectedDelivery?.id,
    deliveryVersion: selectedDelivery?.version,
    deliveryWithdrawn: selectedWithdrawn,
    plainClarify: selectedPlainClarify,
    followupPending: Boolean(selState?.followupCommand),
  };
  const selectedReply = usePresalesReplyLive(client, selectedReplyRef, selectedReplyScope);

  useEffect(() => {
    if (!visible) {
      goalResultFocusPendingRef.current = false;
      return;
    }
    if (!goalResultFocusPendingRef.current || !selectedGoal) return;
    const el = goalResultRef.current;
    goalResultFocusPendingRef.current = false;
    if (!el) return;
    focusInView(el);
  }, [visible, controller.selectedGoalId, selectedGoal, controller.selectedGoalResultView]);

  useEffect(() => {
    if (!visible) {
      revealRef.current = null;
      return;
    }
    const pending = revealRef.current;
    if (!pending) return;
    let el: HTMLElement | null = null;
    let key = '';
    if (pending.kind === 'consult') {
      if (!active || active.id !== pending.id) { revealRef.current = null; return; }
      const cmd = active.command?.commandId;
      if (!pending.commandId) {
        if (!cmd) return;
        pending.commandId = cmd;
      } else if (cmd && pending.commandId !== cmd) {
        revealRef.current = null;
        return;
      }
      const ov = openingView;
      const rv = resultView;
      if (ov?.invalidReason || rv?.invalidReason) { revealRef.current = null; return; }
      void ov;
      const validResult = Boolean(
        active.result && rv && !rv.invalidReason && rv.kind === 'draft' && rv.copyable && rv.draftText.trim(),
      ) || Boolean(
        active.result && rv && !rv.invalidReason && rv.kind === 'ask_user' &&
        rv.pendingQuestion?.live && rv.pendingQuestion.prompt.trim(),
      );
      if (!validResult) return;
      key = `c:${active.id}:${pending.commandId}`;
      el = viewRef.current?.querySelector<HTMLElement>('[data-pc-first-result="consult"]') ?? null;
    } else if (pending.kind === 'answer') {
      if (!selectedGoal || selectedGoal.id !== pending.id || !selectedGoalState) { revealRef.current = null; return; }
      if (!pending.commandId) {
        const cmd = selectedGoalState.answerCommand;
        if (!cmd) {
          if (!selectedGoalState.submitting && selectedGoalState.error) revealRef.current = null;
          return;
        }
        if (cmd.goalId !== selectedGoal.id ||
            (pending.questionId && (cmd.questionId !== pending.questionId ||
              (pending.questionRevision !== undefined && cmd.questionRevision !== pending.questionRevision)))) {
          revealRef.current = null;
          return;
        }
        pending.commandId = cmd.commandId;
      } else if (selectedGoalState.answerCommand &&
          selectedGoalState.answerCommand.commandId !== pending.commandId) {
        revealRef.current = null;
        return;
      }
      const receipt = selectedGoalState.lastReceipt;
      // 只认点击提交后新到的同目标补答回执；成功时 answerCommand 会与 lastReceipt 同批清空，
      // 因此这里复用已记下的命令号，不再依赖 answerCommand 仍存在。
      if (!receipt || receipt === pending.receiptAtSubmit) return;
      if (receipt.kind !== 'answer' || receipt.goalId !== selectedGoal.id ||
          receipt.commandId !== pending.commandId) {
        return;
      }
      if (receipt.goalRevision !== selectedGoal.revision) {
        if (!(selectedReplyRef && selectedReplyRef.goalId === selectedGoal.id &&
              selectedReplyRef.commandId === pending.commandId &&
              selectedGoal.revision >= receipt.goalRevision)) return;
      }
      const nextQ = selectedGoal.pending_question ?? null;
      const nextClarify = Boolean(
        nextQ && isPresalesClarifyQuestion(selectedGoal) &&
        nextQ.id?.trim() && nextQ.goal_id === selectedGoal.id &&
        nextQ.goal_revision === selectedGoal.revision && nextQ.question_revision > 0 &&
        (nextQ.id !== pending.questionId || nextQ.question_revision !== pending.questionRevision),
      );
      if (nextClarify && nextQ) {
        if (userAwayRef.current) { revealRef.current = null; return; }
        const focusedNow = document.activeElement as HTMLElement | null;
        const inAnswerArea = Boolean(
          focusedNow && (goalAnswerRef.current?.contains(focusedNow) || confirmAreaRef.current?.contains(focusedNow)),
        );
        const focusLost = !focusedNow || focusedNow === document.body;
        if (!inAnswerArea && !focusLost) { revealRef.current = null; return; }
        const input = goalAnswerRef.current?.querySelector<HTMLElement>('textarea,input:not([type="hidden"]):not([disabled])');
        if (!input || (input as HTMLInputElement).disabled) return;
        focusInView(input);
        revealedKeyRef.current = `af:${selectedGoal.id}:${pending.commandId}:${nextQ.id}:${nextQ.question_revision}`;
        revealRef.current = null;
        return;
      }
      const rv = controller.selectedGoalResultView;
      if (!rv || rv.invalidReason) {
        revealRef.current = null;
        return;
      }
      if (!selectedReplyRef || selectedReplyRef.commandId !== pending.commandId) {
        revealRef.current = null;
        return;
      }
      if (selectedReply.view.status !== 'ready' || !selectedReply.view.draft.trim()) {
        if (selectedReply.view.status === 'error') revealRef.current = null;
        return;
      }
      key = `a:${selectedGoal.id}:${pending.commandId}:${selectedReplyRef.deliveryId}:${selectedReplyRef.deliveryVersion}`;
      el = viewRef.current?.querySelector<HTMLElement>('[data-pc-first-result="goal"]') ?? null;
    } else {
      if (!selectedGoal || selectedGoal.id !== pending.id || !selectedGoalState) { revealRef.current = null; return; }
      const f = selectedGoalState.followupCommand;
      if (!pending.commandId) {
        if (!f) return;
        pending.commandId = f.commandId;
        pending.startCommandId = f.startCommandId;
      } else {
        if (f && f.commandId !== pending.commandId) { revealRef.current = null; return; }
        if (pending.startCommandId === undefined && f && f.commandId === pending.commandId) {
          pending.startCommandId = f.startCommandId;
        }
      }
      const receipt = selectedGoalState.lastReceipt;
      if (!receipt || receipt === pending.receiptAtSubmit) return;
      if (receipt.kind !== 'followup' || receipt.goalId !== selectedGoal.id) return;
      if (receipt.commandId !== pending.commandId) return;
      if (pending.startCommandId && receipt.startCommandId !== pending.startCommandId) return;
      const rv = controller.selectedGoalResultView;
      if (!rv || rv.invalidReason || !rv.copyable || !rv.draftText.trim()) {
        if (rv?.invalidReason) revealRef.current = null;
        return;
      }
      key = `f:${selectedGoal.id}:${pending.commandId}`;
      el = viewRef.current?.querySelector<HTMLElement>('[data-pc-first-result="goal"]') ?? null;
    }
    if (!el) return;
    if (revealedKeyRef.current === key || userAwayRef.current) { revealRef.current = null; return; }
    const focused = document.activeElement as HTMLElement | null;
    const inConfirm = Boolean(
      focused && (confirmAreaRef.current?.contains(focused) || focused.closest('.pc-confirm-zone')),
    );
    const focusLost = !focused || focused === document.body;
    if (!inConfirm && !focusLost) { revealRef.current = null; return; }
    const view = viewRef.current;
    if (!view) return;
    const vRect = view.getBoundingClientRect();
    const vv = window.visualViewport;
    const visTop = Math.max(vRect.top, vv ? vv.offsetTop : vRect.top);
    const visBottom = Math.min(vRect.bottom, vv ? vv.offsetTop + vv.height : vRect.bottom);
    if (visBottom - visTop <= 16) return;
    const copyBtn = el.querySelector<HTMLElement>('.pw-first-reply-actions button') ?? el;
    const textEl = el.querySelector<HTMLElement>('.pw-first-reply-text, .pw-draft') ?? el;
    const textRect = textEl.getBoundingClientRect();
    const copyRect = copyBtn.getBoundingClientRect();
    const blockTop = Math.min(textRect.top, copyRect.top);
    const blockBottom = Math.max(textRect.bottom, copyRect.bottom);
    const innerTop = visTop + 8;
    const innerBottom = visBottom - 8;
    let delta = 0;
    if (blockBottom - blockTop > innerBottom - innerTop) {
      // 首项文字与复制整体高于可见区时优先保证首项开头可见。
      if (blockTop < innerTop || blockTop > innerBottom - 24) delta = blockTop - innerTop;
    } else if (blockBottom > innerBottom) {
      delta = blockBottom - innerBottom;
    } else if (blockTop < innerTop) {
      delta = blockTop - innerTop;
    }
    if (delta !== 0) {
      const maxScroll = Math.max(0, view.scrollHeight - view.clientHeight);
      const nextScroll = Math.max(0, Math.min(maxScroll, view.scrollTop + delta));
      if (nextScroll !== view.scrollTop) {
        programmaticScrollRef.current = true;
        view.scrollTop = nextScroll;
      }
    }
    revealedKeyRef.current = key;
    revealRef.current = null;
  }, [visible, active, active?.id, active?.command?.commandId, active?.result, openingView, resultView,
    selectedGoal, controller.selectedGoalId, selectedGoalState, selectedGoalState?.answerCommand?.commandId,
    selectedGoalState?.followupCommand?.commandId, selectedGoalState?.lastReceipt,
    selectedClarify, selectedPendingQ?.id, selectedPendingQ?.question_revision,
    selectedReplyRef, selectedReply.view.status, selectedReply.view.draft,
    controller.selectedGoalResultView]);

  const canStartFollowupFromDraft = Boolean(
    visible && !controller.selectedGoalId &&
    currentReplyRef && currentGoal && currentDelivery && currentReply.view.status === 'ready' &&
    resultView && !resultView.invalidReason && resultView.kind === 'draft' &&
    resultView.copyable && resultView.draftText.trim() &&
    currentReplyRef.goalId === currentGoal.id && currentReplyRef.goalId === resultView.goalId &&
    controller.canBoardApply && authorized && readiness.ready &&
    !currentPlainClarify && !currentGoal.current_task?.pending_approval &&
    (!currentGoal.pending_question || currentGoal.pending_question.kind === 'score') &&
    currentGoal.revision >= currentReplyRef.goalRevision &&
    currentDelivery.source_revision === currentReplyRef.sourceRevision &&
    currentDelivery.source_digest === currentReplyRef.sourceDigest,
  );
  const previousStore = active?.shop;
  const anotherStore = Boolean(previousStore && (materials?.store !== previousStore.store || materials?.team !== previousStore.team));
  const storeReady = Boolean(status?.available && status.suite_authorized && status.formal_imported &&
    status.mode === 'formal' && !status.synthetic && readiness.materialAvailability.usable);
  const savedGoal = active && saved[active.id]?.words === active.words ? saved[active.id] : undefined;
  const canSave = Boolean(active?.words.trim() && session && !active.command && !anotherStore && !savedGoal &&
    !readiness.statusLoading && !readiness.statusError);
  const handleNew = (words = '') => {
    disarmReveal();
    revealedKeyRef.current = '';
    pendingFocusRef.current = true;
    goalFocusPendingRef.current = false;
    goalResultFocusPendingRef.current = false;
    setFollowupOpen(false);
    controller.createNewConsultation(words);
  };
  const handleSelectGoal = (goalId: string) => {
    disarmReveal();
    revealedKeyRef.current = '';
    pendingFocusRef.current = false;
    goalFocusPendingRef.current = true;
    goalResultFocusPendingRef.current = false;
    setFollowupOpen(false);
    controller.selectGoal(goalId);
    setGoalFocusNonce((value) => value + 1);
  };
  const handleViewLatestReply = (goalId: string) => {
    disarmReveal();
    revealedKeyRef.current = '';
    pendingFocusRef.current = false;
    goalFocusPendingRef.current = false;
    goalResultFocusPendingRef.current = true;
    setFollowupOpen(false);
    controller.selectGoal(goalId);
  };
  const handleContinueFollowup = () => {
    if (!canStartFollowupFromDraft || !currentReplyRef || !currentGoal) return;
    const binding: FollowupBinding = {
      ...currentReplyRef, subject: status?.subject || '', consultationId: active?.id || '',
    };
    setFollowupBinding((prev) => ({ ...prev, [binding.goalId]: binding }));
    handleSelectGoal(binding.goalId);
    setFollowupOpen(true);
  };
  const handleSelectRecord = (id: string) => {
    disarmReveal();
    revealedKeyRef.current = '';
    goalFocusPendingRef.current = false;
    goalResultFocusPendingRef.current = false;
    pendingFocusRef.current = true;
    setFollowupOpen(false);
    controller.selectConsultation(id);
  };
  const preventImplicitSubmit = (event: KeyboardEvent<HTMLFormElement>) => {
    if (event.key !== 'Enter' || event.defaultPrevented) return;
    const target = event.target as HTMLElement | null;
    if (!target || target.tagName === 'TEXTAREA') return;
    if (target.tagName === 'BUTTON' && (target as HTMLButtonElement).type === 'submit') return;
    event.preventDefault();
  };
  const shortGoalRef = (id: string) => (id.length > 12 ? `${id.slice(0, 6)}…${id.slice(-4)}` : id);
  const goalStatusText = (g: BoardGoal) => {
    const q = g.pending_question;
    if (q) {
      if (isPresalesClarifyQuestion(g)) return `待澄清 · 问题修订 r${q.question_revision}`;
      return q.kind === 'score' ? '待评分' : '待处理';
    }
    if (g.current_task?.pending_approval) return '待审批';
    const d = latestPresalesDelivery(g);
    const chk = resolveEffectiveDeliveryCheck(g, g.presales_check ?? null);
    if (d && isPresalesDeliveryWithdrawn(d, chk)) return '旧稿已撤回';
    if (d) return `待审草稿 v${d.version}`;
    return g.status_label || g.status;
  };

  const closeHelp = () => {
    setHelpOpen(false);
    helpButtonRef.current?.focus();
  };

  const locked = Boolean(active && (active.command || active.submitting));
  const modelName = readiness.l3.model || readiness.l3.label || 'l3-model';
  const option = readiness.suiteOption;
  const submitLabel = locked
    ? active?.submitting ? '正在提交本次确认…（不会重复派发）' : '本次确认已冻结'
    : '确认生成待审草稿';
  const activeFacts = active?.result ? presalesObservationFacts(active.result) : [];
  const followupBindingIssue = (() => {
    const binding = selectedGoal ? followupBinding[selectedGoal.id] : undefined;
    if (!binding || !selectedGoal || !selectedGoalState) return '';
    if (!visible) return '';
    if (selectedGoalState.submitting || selectedGoalState.followupCommand) return '';
    const receipt = selectedGoalState.lastReceipt;
    if (receipt?.kind === 'followup' && receipt.goalId === binding.goalId &&
        receipt.goalRevision > binding.goalRevision) return '';
    if (!authorized || !readiness.ready) {
      return '当前授权或资料未就绪，续问绑定暂不可用；请重新核对后再续问。';
    }
    if (selectedGoal.current_task?.pending_approval || selectedClarify) {
      return '原目标出现待审批或待澄清事项，续问绑定已暂停；请先处理后再重新选择。';
    }
    if (selectedGoal.pending_question && selectedGoal.pending_question.kind !== 'score') {
      return '原目标出现待处理事项，续问绑定已暂停；请重新选择。';
    }
    if (status?.subject !== binding.subject) {
      return '店铺、主体或授权资料已变化，续问绑定已失效；请重新选择当前有效正式稿。';
    }
    if (selectedGoal.revision !== binding.goalRevision || selectedGoal.spec_revision !== binding.goalSpecRevision) {
      return '展开后原目标已更新，原稿已变化，已禁止提交；请重新选择当前有效正式稿后再续问。';
    }
    if (!selectedDelivery || selectedDelivery.source_revision !== binding.sourceRevision ||
        selectedDelivery.source_digest !== binding.sourceDigest) {
      return '展开后正式稿已换稿或版本变化，续问绑定已失效；请重新选择当前有效正式稿后再续问。';
    }
    if (selectedWithdrawn || selectedCheck?.withdrawn || selectedCheck?.valid === false ||
        isPresalesDeliveryWithdrawn(selectedDelivery, selectedCheck)) {
      return '原正式稿已失效或撤回，续问绑定已失效；请重新选择当前有效正式稿后再续问。';
    }
    if (!replyScopeMatches(selectedReplyScope, binding)) {
      return '店铺、主体或授权资料已变化，续问绑定已失效；请重新选择当前有效正式稿。';
    }
    return '';
  })();

  return (
    <section
      ref={viewRef}
      className="pc-view"
      aria-label="客服新咨询"
      hidden={!visible}
      style={visible ? undefined : { display: 'none' }}
      onPointerDownCapture={(event) => {
        const target = event.target as HTMLElement | null;
        if (!target?.closest('.pc-confirm-zone')) disarmReveal();
      }}
      onKeyDownCapture={(event) => {
        if (event.key !== 'Tab') return;
        const target = event.target as HTMLElement | null;
        if (!target?.closest('.pc-confirm-zone')) disarmReveal();
      }}
      onFocusCapture={(event) => {
        const target = event.target as HTMLElement | null;
        if (!target?.closest('.pc-confirm-zone')) disarmReveal();
      }}
      onClickCapture={(event) => {
        const target = event.target as HTMLElement | null;
        if (target?.closest('summary')) disarmReveal();
      }}
      onScroll={() => {
        if (programmaticScrollRef.current) {
          programmaticScrollRef.current = false;
          return;
        }
        disarmReveal();
      }}
    >
      <header className="pc-head">
        <div>
          <h2 className="pc-title">客服新咨询</h2>
        </div>
        <div className="pc-head-actions">
          <button type="button" className="btn btn-sm" onClick={() => handleNew()}>新咨询</button>
          <button type="button" className="btn btn-sm btn-ghost" onClick={onExit}>退出客服视图</button>
        </div>
      </header>

      {controller.records.length > 1 ? (
        <div className="pc-list" aria-label="本次工作台客服咨询">
          {controller.records.map((rec) => (
            <button
              key={rec.id}
              type="button"
              className={`pc-list-item${rec.id === controller.activeId ? ' active' : ''}`}
              aria-current={rec.id === controller.activeId ? 'true' : undefined}
              onClick={() => handleSelectRecord(rec.id)}
            >
              <strong>{rec.title || '新咨询'}</strong><span>#{rec.sequence}</span>
              <span>{consultationStore(rec, verifiedStore)}</span>
              <span>{consultationStatus(rec)}</span>
            </button>
          ))}
        </div>
      ) : null}

      {controller.selectedGoalId ? (
        selectedGoal && selectedGoalState ? (
          <>
            <div className="pc-summary pc-identity" aria-label="原目标补答与续问简短摘要">
              <div className="pc-identity-row">
                <span className="pc-identity-item"><strong>原咨询：</strong>{selectedGoal.title?.trim() || shortGoalRef(selectedGoal.id)}</span>
                <span className="pc-identity-item"><strong>店铺：</strong>{materials?.store || status?.active_store || '正在核对店铺'}</span>
                <span className="pc-identity-item"><strong>现行授权：</strong>{!authorized ? '未就绪' : (
                  selectedReplyRef && selectedReply.view.status === 'error' ? '需重新核对（本稿）' : '已授权'
                )}</span>
              </div>
              <div><strong>本机模型费用未知，可能产生费用。</strong>另需真实独立批准时显示额度、币种和范围，由你明确确认。</div>
              <div><strong>仅出待审草稿：</strong>供人工审核，不自动发送。当前状态：{goalStatusText(selectedGoal)}{selectedClarify ? ' · 待顾客补充' : ''}</div>
            </div>

            <div className="pc-budget field-help"><strong>顾客商品预算：</strong>按本轮原话处理，不代填金额，也不当作模型费用。</div>

            {readiness.gaps.length ? (
              <div className="status-banner warn pc-gaps" role="status">
                <strong>当前未就绪（相关提交按钮禁用，宿主规则保持不变）：</strong>
                <ul>{readiness.gaps.map((gap, index) => <li key={index}>{gap}</li>)}</ul>
              </div>
            ) : null}

            <div role="status" aria-live="polite">
              {selectedGoalState.error ? <div className="status-banner error">{sanitizePresalesUserText(selectedGoalState.error)}</div> : null}
              {selectedGoalState.notice ? <div className="status-banner warn">{sanitizePresalesUserText(selectedGoalState.notice)}</div> : null}
            </div>

            {selectedClarify && selectedPendingQ ? (
              <section className="pc-primary" aria-label="原问题普通澄清补答">
                <h3 className="pc-question-title">待顾客补充：{sanitizePresalesUserText(selectedPendingQ.prompt)}</h3>
                <form ref={confirmAreaRef} className="pc-primary pc-confirm-zone" noValidate
                  onSubmit={(event) => { event.preventDefault(); armAnswerReveal(); controller.submitGoalAnswer(selectedGoal.id); }}
                  onKeyDown={preventImplicitSubmit}
                >
                  <div ref={goalAnswerRef}>
                    <QuestionAnswerForm
                      key={`${selectedGoal.id}:${selectedPendingQ.id}:${selectedPendingQ.question_revision}`}
                      question={selectedPendingQ}
                      hidePrompt
                      answer={selectedAnswerBound ? selectedGoalState.answer : { selectedIds: [], useCustom: false, customText: '', text: '', skipped: false }}
                      setAnswer={(next) => controller.updateGoalAnswer(selectedGoal.id, next)}
                    />
                  </div>
                  <div className="field-help">仅限合成内容，请勿填写联系方式、订单号或凭据。</div>
                  {controller.selectedGoalAnswerBlockReason ? (
                    <div className="field-help pc-block-reason" role="status">{controller.selectedGoalAnswerBlockReason}</div>
                  ) : null}
                  <button type="submit" className="btn btn-primary pc-submit"
                    disabled={Boolean(controller.selectedGoalAnswerBlockReason) || selectedGoalState.submitting || !selectedAnswerBound}
                  >
                    {selectedGoalState.submitting ? '正在提交本次补答…（不会重复派发）' : '确认提交补答'}
                  </button>
                  {selectedGoalState.answerCommand && selectedGoalState.submitting ? (
                    <div className="field-help">本次补答已冻结命令 {selectedGoalState.answerCommand.commandId}；切换编辑区不会清理或重发，迟到回执只更新本目标。</div>
                  ) : null}
                </form>
                {selectedGoalState.answerCommand && !selectedGoalState.submitting ? (
                  <div className="status-banner warn pc-retry pc-confirm-zone" role="alert">
                    <div>{selectedGoalState.answerPendingMessage || `补答命令 ${selectedGoalState.answerCommand.commandId} 已冻结待核对；可复用原命令核对结果。`}</div>
                    <button type="button" className="btn btn-sm btn-primary"
                      onClick={() => { armAnswerReveal(); controller.retryGoalAnswer(selectedGoal.id); }}
                    >复用原补答命令核对</button>
                  </div>
                ) : null}
              </section>
            ) : null}

            {controller.selectedGoalResultView ? (
              <section ref={goalResultRef} tabIndex={-1} className="pc-result" aria-label="原目标当前宿主结果" data-pc-first-result="goal">
                <h3>原目标当前结果</h3>
                <div className="field-help">
                  状态：{controller.selectedGoalResultView.statusLabel || controller.selectedGoalResultView.kind}
                  {controller.selectedGoalResultView.kind === 'draft' ? (controller.selectedGoalResultView.reviewStatus === 'accepted' ? ' · 客服已采纳（未外发）' : controller.selectedGoalResultView.reviewStatus === 'returned' ? ` · 客服已退回${controller.selectedGoalResultView.reviewReason ? `：${controller.selectedGoalResultView.reviewReason}` : ''}` : ' · 待人工复核') : ''}
                </div>
                {controller.selectedGoalResultView.invalidReason ? (
                  <div className="status-banner error" role="alert">
                    旧稿已失效，已禁用展示与复制：{controller.selectedGoalResultView.invalidReason}
                  </div>
                ) : controller.selectedGoalResultView.kind === 'draft' ? (
                  selectedReplyRef ? (
                    selectedReply.view.status === 'ready' ? (
                      <>
                        <div className="pw-draft" data-testid="pc-goal-result-text">
                          {selectedReply.view.draft.split(/\r?\n/).map((line, index) => (
                            <p key={index} className="pw-draft-line">{line || '\u00a0'}</p>
                          ))}
                        </div>
                        <div className="pw-first-reply-actions">
                          <button type="button" className="btn btn-sm btn-primary"
                            disabled={!selectedReplyRef || selectedReply.copying || !selectedReply.view.draft}
                            onClick={() => void selectedReply.copy()}
                          >复制草稿</button>
                          <span className="field-help">请先人工审核。复制不会发送。</span>
                        </div>
                        <div className="status-banner warn">草稿仅待人工审核；不发送、不锁库、不建单、不交易。</div>
                        {selectedReply.notice ? <span className="field-help" role="status">{selectedReply.notice}</span> : null}
                      </>
                    ) : (
                      <div className="status-banner warn" role="status">
                        {selectedReply.view.status === 'loading' ? '正在核对草稿…' : (selectedReply.view.notice || '暂无法读取正式草稿。')}
                      </div>
                    )
                  ) : (
                    <div className="status-banner warn" role="status">
                      {controller.selectedGoalResultView.summary || controller.selectedGoalResultView.statusLabel || '本轮未取得可复核的正式草稿。'}
                    </div>
                  )
                ) : controller.selectedGoalResultView.pendingPrompt && !selectedClarify ? (
                  <div className="status-banner warn">待顾客补充：{controller.selectedGoalResultView.pendingPrompt}</div>
                ) : controller.selectedGoalResultView.summary && !selectedClarify ? (
                  <div className="status-banner warn" role="status">{controller.selectedGoalResultView.summary}</div>
                ) : null}
              </section>
            ) : null}

            <div className="pc-secondary">
              {selectedScorePending && onOpenScoreQuestion ? (
                <button type="button" className="btn btn-sm" onClick={() => onOpenScoreQuestion(selectedGoal.id)}>
                  打开原评分入口（不自动评分或跳过）
                </button>
              ) : null}
              {onOpenGoal ? (
                <button type="button" className="btn btn-sm btn-ghost" onClick={() => onOpenGoal(selectedGoal.id)}>
                  在工作台打开此目标复核
                </button>
              ) : null}
            </div>

            {!selectedClarify ? (
              <details className="pc-details pc-followup-details" open={followupOpen}
                onToggle={(event) => setFollowupOpen(event.currentTarget.open)}>
                <summary>可选：继续续问或更正本目标（需再次确认）</summary>
                <section className="pc-primary" aria-label="原目标续问与更正">
                  <h3>原目标续问/更正（目标 {shortGoalRef(selectedGoal.id)} · 修订 r{selectedGoal.revision}）</h3>
                  {selectedScorePending ? (
                    <div className="status-banner warn">
                      当前原目标旧稿待评分：明确提交本轮续问/更正后，宿主 reopen_goal 会取消本目标该旧稿未答评分并撤回旧待审稿；不自动写零分、跳过评分或采纳，也不取消其他目标评分；已答评分永久保留。可另用本页「打开原评分入口」按钮处理评分。
                    </div>
                  ) : null}
                  <div className="status-banner warn">
                    提交前告知：本次会在原目标保持 goal_id，撤下当前待审旧稿（如有），并按宿主现行 reopen_goal 规则取消本目标旧稿未答评分（如有）；保留已答评分、历史版本、依据及采纳/退回记录。仍按上方店铺、身份、本机模型、费用与合成输入限制生成供人工审核的草稿；不接商务外发、不锁库、不建单、不交易，不自动批准或取消待审批。
                  </div>
                  <form ref={confirmAreaRef} className="pc-primary pc-confirm-zone" noValidate
                    onSubmit={(event) => {
                      event.preventDefault();
                      if (followupBindingIssue || controller.selectedGoalFollowupBlockReason) return;
                      armReveal('followup', selectedGoal.id, selectedGoalState.lastReceipt);
                      controller.submitGoalFollowup(selectedGoal.id);
                    }}
                    onKeyDown={preventImplicitSubmit}
                  >
                    <div className="goal-start-field">
                      <label htmlFor={followupId}>本轮顾客续话或更正（仅限合成内容）</label>
                      <textarea
                        ref={followupRef}
                        id={followupId}
                        name="goalFollowupWords"
                        rows={4}
                        value={selectedGoalState.words}
                        disabled={selectedGoalState.submitting || Boolean(selectedGoalState.followupCommand)}
                        aria-describedby={followupHelpId}
                        onChange={(event) => controller.updateGoalWords(selectedGoal.id, event.target.value)}
                      />
                      <div id={followupHelpId} className="field-help">
                        顾客原话单独传递，不混入审计原因；请勿填写联系方式、订单号、凭据等敏感信息。普通 Enter 仅换行，只有明确点击下方按钮才提交 reopen_goal 并按宿主返回的新修订派生启动命令。
                      </div>
                    </div>
                    {followupBindingIssue ? (
                      <div className="status-banner warn pc-block-reason" role="status">{followupBindingIssue}</div>
                    ) : null}
                    {controller.selectedGoalFollowupBlockReason ? (
                      <div className="field-help pc-block-reason" role="status">{controller.selectedGoalFollowupBlockReason}</div>
                    ) : null}
                    <button type="submit" className="btn btn-primary pc-submit"
                      disabled={Boolean(controller.selectedGoalFollowupBlockReason) || selectedGoalState.submitting || Boolean(followupBindingIssue)}
                    >
                      {selectedGoalState.submitting
                        ? '正在提交本轮续问/更正…（不会重复派发）'
                        : selectedScorePending
                          ? '确认续问并关闭旧稿待评分'
                          : `确认在原目标续问/更正并用本机模型「${modelName}」重新生成待审草稿`}
                    </button>
                    {selectedGoalState.followupCommand && selectedGoalState.submitting ? (
                      <div className="field-help">
                        已冻结原目标 {selectedGoalState.followupCommand.goalId} · 重开命令 {selectedGoalState.followupCommand.commandId} · 派生启动命令 {selectedGoalState.followupCommand.startCommandId}；切换编辑区不会清理或重发，迟到回执只更新本目标。
                      </div>
                    ) : null}
                  </form>
                  {selectedGoalState.followupCommand && !selectedGoalState.submitting ? (
                    <div className="status-banner warn pc-retry pc-confirm-zone" role="alert">
                      <div>{selectedGoalState.followupPendingMessage || `本轮续问命令已冻结（重开 ${selectedGoalState.followupCommand.commandId} / 派生启动 ${selectedGoalState.followupCommand.startCommandId}），请复用原命令核对。`}</div>
                      <button type="button" className="btn btn-sm btn-primary"
                        onClick={() => { armReveal('followup', selectedGoal.id, selectedGoalState.lastReceipt); controller.retryGoalFollowup(selectedGoal.id); }}
                      >复用原命令核对并续接原派生启动</button>
                    </div>
                  ) : null}
                  <details className="pc-details">
                    <summary>可选：补充本次重开的内部审计原因（不送入模型）</summary>
                    <label htmlFor={reasonId}>详细原因（可选）</label>
                    <input id={reasonId} type="text" value={selectedGoalState.reasonDetail} maxLength={200}
                      disabled={selectedGoalState.submitting || Boolean(selectedGoalState.followupCommand)}
                      onChange={(event) => controller.updateGoalReasonDetail(selectedGoal.id, event.target.value)} />
                    <div className="field-help">未填写时审计原因固定记为本轮实际动作「客服提交本轮续问」；顾客原话与审计原因分开传递。</div>
                  </details>
                </section>
              </details>
            ) : null}

            <details className="pc-details">
              <summary>技术标识、来源与模型详情（可选）</summary>
              <div>目标完整标识：{selectedGoal.id} · 目标修订 r{selectedGoal.revision} · 规格修订 r{selectedGoal.spec_revision}</div>
              <div>身份与工程：{workspaceLabel || '未取得'} · {projectLabel || workspaceLabel || '当前工程'} · 工作空间 {status?.workspace?.workspace_id || workspaceId || '未取得'} · 配置修订 {status?.workspace?.config_revision || configRevision || '未取得'} · 实例 {instanceId || '未取得'} · 主体 {status?.subject || '未取得'}</div>
              <div>授权资料与范围：{materials ? `${materials.kind_label || materials.kind} · 修订 ${materials.revision || '未知'} · 团队 ${materials.team || '未确认'} · 摘要 ${shortDigest(materials.source_digest)} · 品牌/范围 ${materials.brands?.length ? materials.brands.join('、') : '未声明'} · 币种 ${materials.currency || '未声明'} · 有效至 ${materials.expires_at || '未声明'}` : (readiness.statusLoading ? '正在只读核对授权资料…' : '尚未取得已授权资料')}</div>
              <div>客服套件修订：{option ? `${option.name || PRESALES_SUIT_ID} · ${option.suite_id}@${option.suite_revision} · ${option.status_label || '内置修订'} · 宿主套件授权${status?.suite_authorized ? '已授权' : '未授权'}` : '尚未取得可用的 teda/customer-service 修订'}</div>
              <div>本机模型：{readiness.l3.adviserSummary}{readiness.l3.model ? ` · ${readiness.l3.model}` : ''} · {readiness.l3Ready ? '宿主配置就绪（仅配置/登记，非模型实证）' : '未就绪'}</div>
              <div className="field-help">{readiness.l3Note}</div>
              <div>原目标结果标识：{controller.selectedGoalResultView ? `目标 ${controller.selectedGoalResultView.goalId}（r${controller.selectedGoalResultView.goalRevision}）${controller.selectedGoalResultView.sourceRevision ? ` · 来源修订 ${controller.selectedGoalResultView.sourceRevision}` : ''}` : '尚无'}{selectedPendingQ ? ` · 当前问题 ${selectedPendingQ.id}（修订 r${selectedPendingQ.question_revision}）` : ' · 当前无待答问题'}</div>
              {selectedGoalState.lastReceipt ? (
                <div>
                  最近回执：{selectedGoalState.lastReceipt.kind === 'answer' ? '普通澄清补答' : '原目标续问/更正'} · 命令 {selectedGoalState.lastReceipt.commandId}
                  {selectedGoalState.lastReceipt.startCommandId ? ` · 派生启动命令 ${selectedGoalState.lastReceipt.startCommandId}` : ''}
                  {' '}· 目标修订 r{selectedGoalState.lastReceipt.goalRevision}
                  {selectedGoalState.lastReceipt.replayed ? ' · 宿主重放原命令回执' : ''}
                  {selectedGoalState.lastReceipt.summary ? ` · ${selectedGoalState.lastReceipt.summary}` : ''}
                </div>
              ) : null}
              {controller.selectedGoalResultView?.summary ? <div>结果摘要：{controller.selectedGoalResultView.summary}</div> : null}
              <div className="field-help">开发说明：普通补答只回答当次问题并继续原目标；续问/更正保持 goal_id，经 reopen_goal 后派生启动命令；同一目标已有待核对命令时不会重复派发；评分入口独立。</div>
            </details>
            <details className="pc-help">
              <summary aria-label="原目标补答、续问与更正帮助">？ 帮助</summary>
              <p>补答仅适用于普通澄清题，携带原目标、问题 ID 与问题修订，通过 answer_question + continue_presales 在原目标继续，不进入重开撤稿或取消待答评分分支。</p>
              <p>续问或更正保持 goal_id，经宿主 reopen_goal 撤旧待审稿并按现行规则取消本目标旧稿未答评分，再用返回的新修订派生 ui.goals.start；启动回执丢失时只复用原派生启动命令核对，不重复撤稿或另建目标。</p>
              <p>从有效正式稿点「续问此咨询」复用原目标续问表单，绑定原目标修订、交付号版本与来源；切到别的目标或历史不会清除各目标续问输入，回到原目标且原交付未变时可恢复；换稿、版本变化或失效撤回时提交前禁用并提示重新选择。</p>
              <p>同一目标已有待核对命令时不会被切换编辑区清理或重发；迟到回执只更新原目标。过期、撤回或被别的目标改写的旧稿不可复制；评分入口独立，不自动写零分、跳过或采纳。</p>
            </details>
          </>
        ) : (
          <div className="status-banner warn" role="status">
            所选原目标已不在当前看板；不会自动改写其他目标。请从下方「历史已授权客服目标」重新选择目标，或点「新咨询」开始空白独立咨询。
          </div>
        )
      ) : !active ? (
        <p className="field-help">点击「新咨询」开始独立新咨询。</p>
      ) : (

        <>
          <div id={costHelpId} className="pc-summary pc-identity" aria-label="本轮客服简短摘要">
            <strong>咨询 #{active.sequence} · {consultationStatus(active)}</strong>
            <div className="pc-readiness" role="status">
              <div>
                {readiness.statusLoading ? '正在同步门店资料…' : readiness.statusError ?
                  store?.actionNotice || '门店状态读取失败，尚未核对店铺。' :
                  storeReady ? `店铺 ${materials?.store} · 团队 ${materials?.team} · v${materials?.revision} · 已授权`
                    : status?.synthetic ? '演示仅供演练，正式门店未连接' : '门店未连接或授权不可用'}
                {readiness.statusError ?
                  <button type="button" className="btn btn-sm" onClick={() => void controller.refreshStatus()}>只重试同步</button> :
                  onManageStore && !readiness.statusLoading &&
                    <button className="btn btn-sm" type="button" onClick={() => onManageStore(storeReady || !status?.writable ? 'status' : 'import')}>
                      {storeReady ? '查看门店资料' : '准备门店资料'}
                    </button>}
              </div>
              <div>
                {readiness.l3Ready ? `本机模型已配置 · ${modelName}` : '本机模型未就绪'}
                {!readiness.l3Ready && <button type="button" className="btn btn-sm" aria-expanded={modelHelp}
                  onClick={() => setModelHelp(value => !value)}>查看模型配置指引</button>}
              </div>
            </div>
            {modelHelp && !readiness.l3Ready && <p>请在本机配置独立顾问模式和 l3-model，重连工作台后再核对。{readiness.l3Note}</p>}
            {storeReady && readiness.gaps.filter(gap => gap !== sanitizePresalesUserText(readiness.l3Note)).map(gap => <p key={gap}>{gap}</p>)}
            {anotherStore && previousStore && <div className="status-banner warn">
              此咨询属于 {previousStore.store} / {previousStore.team}，已隔离旧稿。
              {storeReady && !active.command && <button type="button" className="btn btn-sm" onClick={() => handleNew(active.words)}>仅复制顾客原话到当前店新咨询</button>}
            </div>}
          </div>

          <form
            ref={confirmAreaRef}
            className="pc-primary pc-confirm-zone"
            onSubmit={(event) => {
              event.preventDefault();
              armReveal('consult', active.id);
              controller.submitConsultation(active.id);
            }}
            noValidate
          >
            <div className="goal-start-field">
              <label htmlFor={wordsId}>本轮顾客原话</label>
              <textarea
                ref={textareaRef}
                id={wordsId}
                name="customerWords"
                rows={4}
                value={active.words}
                disabled={locked || anotherStore}
                aria-describedby={`${wordsHelpId} ${costHelpId}`}
                onChange={(event) => controller.updateWords(active.id, event.target.value)}
              />
              <div id={wordsHelpId} className="field-help">
                仅限合成内容，请勿填写联系方式、订单号或凭据。Enter 换行；只有明确点击下方按钮才会开始生成。
              </div>
              <div className="pc-budget field-help"><strong>顾客商品预算：</strong>按本轮原话处理，不代填金额，也不当作模型费用。</div>
            </div>
            {!active.command && (!active.words.trim() || !active.title.trim()) && <div className="field-help">{controller.activeBlockReason}</div>}
            <span className="field-help">本机模型费用未知，可能产生费用。只生成待审草稿，不发送、不锁库存、不交易。</span>
            {active.command && !active.result ? (
              <div className="field-help">
                本次已冻结命令 {active.command.commandId}；退出、切换咨询或新开咨询都不会重复派发或撤回其他咨询。
              </div>
            ) : null}
            <button type="submit" className="btn btn-primary pc-submit" disabled={!controller.canSubmit}>
              {submitLabel}
            </button>
          </form>

          {!active.command && session && <div className="pc-secondary">
            {savedGoal ? <span role="status">已保存「{savedGoal.title}」，待规划，未执行。
              <button className="btn btn-sm" type="button" onClick={() => onOpenGoal?.(savedGoal.id)}>查看已保存目标</button>
            </span> : <button type="button" className="btn btn-sm" disabled={!canSave} onClick={() => setSaving(true)}>存为客服目标</button>}
            {saving && canSave && <SaveGoalDialog client={client} session={session} caps={capabilities}
              projectName={projectLabel || workspaceLabel} words={active.words} source={`客服咨询 #${active.sequence}`}
              consultation={{ title: active.title, store: status }} onClose={() => setSaving(false)}
              onSaved={(out, goal) => {
                setSaving(false);
                onBoardUpdate?.(out);
                setSaved(previous => ({ ...previous, [active.id]: { id: goal.id, title: goal.title, words: active.words } }));
              }} />}
          </div>}
          {active.command && active.startError && !active.result ? (
            <div className="status-banner warn pc-retry pc-confirm-zone" role="alert">
              <div>{sanitizePresalesUserText(active.startError)}</div>
              {active.uncertain ? (
                <button
                  type="button"
                  className="btn btn-sm btn-primary"
                  disabled={active.submitting}
                  onClick={() => { armReveal('consult', active.id); controller.retryCommand(active.id); }}
                >
                  复用原命令与入参重试/核对
                </button>
              ) : previousStore && storeReady && !anotherStore && !readiness.statusError && !readiness.statusLoading ? (
                <button type="button" className="btn btn-sm" disabled={active.submitting}
                  onClick={() => handleNew(active.words)}>
                  复制原话到新咨询并更正
                </button>
              ) : null}
            </div>
          ) : null}

          {openingView && !active.result ? (
            <section className="pw-first-reply pc-opening" aria-label="宿主首条回复草稿" data-pc-first-result="consult">
              <h3>第一条回复草稿</h3>
              <div className="status-banner warn" role="status">
                {openingView.invalidReason
                  ? `首条旧稿已失效，不可复制或沿用：${openingView.invalidReason}`
                  : '早期首项不展示或复制缓存稿；请等待本轮正式交付后活读原件。'}
              </div>
            </section>
          ) : null}

          {active.result && resultView ? (
            <section className="pc-result" aria-label="宿主本轮客服结果" data-pc-first-result="consult">
              <h3>本轮结果</h3>
              <div className="field-help">
                状态：{resultView.statusLabel || resultView.kind}
                {resultView.kind === 'draft' ? (resultView.reviewStatus === 'accepted' ? ' · 客服已采纳（未外发）' : resultView.reviewStatus === 'returned' ? ` · 客服已退回${resultView.reviewReason ? `：${resultView.reviewReason}` : ''}` : ' · 待人工复核') : ''}
              </div>

              {resultView.invalidReason ? (
                <>
                  <div className="status-banner error" role="alert">
                    旧稿已失效，已禁用展示与复制：{resultView.invalidReason}
                  </div>
                  {consultLatestReplyRef ? (
                    <div className="pw-first-reply-actions">
                      <button
                        type="button"
                        className="btn btn-sm"
                        onClick={() => handleViewLatestReply(consultLatestReplyRef.goalId)}
                      >
                        查看本咨询最新稿
                      </button>
                      <span className="field-help">只读查看本咨询同一目标的最新正式稿；不重填、不续问、不写入。</span>
                    </div>
                  ) : null}
                </>
              ) : null}
              {!resultView.invalidReason && resultView.kind === 'ask_user' ? (
                resultView.pendingQuestion ? (
                  <div className="status-banner warn" data-pc-pending-question={resultView.pendingQuestion.questionId}
                    data-pc-pending-live={resultView.pendingQuestion.live ? 'true' : 'false'}>
                    <div><strong>待顾客补充</strong></div>
                    <div className="pw-first-reply-text" data-pc-pending-prompt="true">{resultView.pendingQuestion.prompt}</div>
                    {resultView.pendingQuestion.purpose ? (
                      <div className="field-help">{resultView.pendingQuestion.purpose}</div>
                    ) : null}
                    <div className="pw-first-reply-actions">
                      <button
                        type="button"
                        className="btn btn-sm btn-primary"
                        disabled={!resultView.pendingQuestion.live}
                        onClick={() => {
                          if (resultView.pendingQuestion?.live) handleSelectGoal(resultView.pendingQuestion.goalId);
                        }}
                      >补答此咨询</button>
                      <span className="field-help">
                        {resultView.pendingQuestion.live
                          ? '核对完成，可点「补答此咨询」打开原目标补答表单。'
                          : '正在核对本次补问，核对后可补答。'}
                      </span>
                    </div>
                  </div>
                ) : resultView.pendingUnverified ? (
                  <div className="status-banner warn" role="status">
                    本轮有待顾客补充的条件，但当前没有可核验的问题提示；请到看板原目标核对当前待答项后再补答，本视图不代造问题。
                  </div>
                ) : resultView.pendingStale ? (
                  <div className="field-help" role="status">看板已有更新，旧待补充问题已隐藏；请以看板最新状态为准。</div>
                ) : null
              ) : null}
              {!resultView.invalidReason && resultView.kind === 'draft' ? (
                currentReplyRef && resultView.copyable && resultView.draftText.trim() ? (
                  currentReply.view.status === 'ready' ? (
                    <>
                      <div className="pw-draft" data-testid="pc-result-text">
                        {currentReply.view.draft.split(/\r?\n/).map((line, index) => (
                          <p key={index} className="pw-draft-line">{line || '\u00a0'}</p>
                        ))}
                      </div>
                      <div className="pw-first-reply-actions">
                        <button
                          type="button"
                          className="btn btn-sm btn-primary"
                          disabled={!currentReplyRef || currentReply.copying || !currentReply.view.draft}
                          onClick={() => void currentReply.copy()}
                        >
                          复制草稿
                        </button>
                        <button
                          type="button"
                          className="btn btn-sm"
                          disabled={!canStartFollowupFromDraft}
                          onClick={handleContinueFollowup}
                        >
                          续问此咨询
                        </button>
                        <span className="field-help">请先人工审核。复制不会发送；点「续问此咨询」会展开原目标续问表单，仍需再次确认提交。</span>
                      </div>
                      <div className="status-banner warn">草稿仅待人工审核；不发送、不锁库、不建单、不交易。</div>
                      {currentReply.notice ? <span className="field-help" role="status">{currentReply.notice}</span> : null}
                    </>
                  ) : (
                    <div className="status-banner warn" role="status">
                      {currentReply.view.status === 'loading' ? '正在核对草稿…' : (currentReply.view.notice || '暂无法读取正式草稿。')}
                    </div>
                  )
                ) : (
                  <div className="status-banner warn" role="status">
                    {resultView.summary || resultView.statusLabel || '本轮未取得可复核的正式草稿。'}
                  </div>
                )
              ) : null}
              {!resultView.invalidReason && resultView.kind !== 'draft' && resultView.kind !== 'ask_user' ? (
                activeFacts.length ? (
                  <div className="status-banner warn" role="status" data-pc-fit-facts="true">
                    <strong>查证结果：</strong>
                    <ul>{activeFacts.map((fact, index) => <li key={index}>{fact}</li>)}</ul>
                  </div>
                ) : (
                  <div className="status-banner warn" role="status">
                    {resultView.summary || resultView.statusLabel || '已收到回执，暂无可用正式草稿。'}
                  </div>
                )
              ) : null}
              {resultView.kind === 'ask_user' ? (
                <div className="field-help">
                  {resultView.pendingQuestion?.live
                    ? '可点「补答此咨询」直接进入已匹配原目标的补答表单，也可从下方「历史已授权客服目标」列表显式选择该目标后提交；本视图不代答、不自动建单。'
                    : '可从下方「历史已授权客服目标」列表显式选择该目标后提交普通补答或续问；本视图不代答、不自动建单。'}
                </div>
              ) : null}
              {resultView.kind === 'draft' ? (
                <div className="field-help">可从下方「历史已授权客服目标」列表显式选择该目标后提交普通补答、续问或更正；当前提交只生成这一轮待审草稿。</div>
              ) : null}
              <div className="pc-result-actions">
                {onOpenGoal && resultView.goalId ? (
                  <button type="button" className="btn btn-sm" onClick={() => onOpenGoal(resultView.goalId)}>
                    在工作台打开此目标复核
                  </button>
                ) : null}
              </div>
            </section>
          ) : null}

          <details className="pc-details">
            <summary>技术标识、来源与模型详情（可选）</summary>
            <div>身份与工程：{workspaceLabel || '未取得'} · {projectLabel || workspaceLabel || '当前工程'} · 工作空间 {status?.workspace?.workspace_id || workspaceId || '未取得'} · 配置修订 {status?.workspace?.config_revision || configRevision || '未取得'} · 实例 {instanceId || '未取得'} · 主体 {status?.subject || '未取得'}</div>
            <div>授权资料与范围：{materials ? `${materials.kind_label || materials.kind} · 修订 ${materials.revision || '未知'} · 摘要 ${shortDigest(materials.source_digest)} · 品牌/范围 ${materials.brands?.length ? materials.brands.join('、') : '未声明'} · 有效至 ${materials.expires_at || '未声明'}` : (readiness.statusLoading ? '正在只读核对授权资料…' : '尚未取得已授权资料')}</div>
            <div>客服套件修订：{option ? `${option.name || PRESALES_SUIT_ID} · ${option.suite_id}@${option.suite_revision} · ${option.status_label || '内置修订'} · 宿主套件授权${status?.suite_authorized ? '已授权' : '未授权'}` : '尚未取得可用的 teda/customer-service 修订'}</div>
            <div>本机模型：{readiness.l3.adviserSummary}{readiness.l3.model ? ` · ${readiness.l3.model}` : ''} · {readiness.l3Ready ? '宿主配置就绪（仅配置/登记，非模型实证）' : '未就绪'}</div>
            <div className="field-help">{readiness.l3Note}</div>
          </details>

          <div className="pc-secondary">
            <button
              ref={helpButtonRef}
              type="button"
              className="btn btn-sm btn-ghost pc-help-trigger"
              aria-label="客服新咨询说明与限制"
              aria-expanded={helpOpen}
              aria-controls={helpId}
              onClick={() => setHelpOpen((open) => !open)}
              onKeyDown={(event) => {
                if (event.key === 'Escape' && helpOpen) {
                  event.stopPropagation();
                  setHelpOpen(false);
                }
              }}
            >
              ？
            </button>
            <span className="field-help">帮助可跳过；触屏点按或键盘 Enter/Space 打开，Esc 关闭并返回此按钮。</span>
          </div>
          {helpOpen ? (
            <div
              id={helpId}
              className="pc-help"
              role="region"
              aria-label="客服新咨询说明与限制"
              tabIndex={-1}
              onKeyDown={(event) => {
                if (event.key === 'Escape') {
                  event.preventDefault();
                  event.stopPropagation();
                  closeHelp();
                }
              }}
            >
              <p>先确认「当前咨询」和授权店铺，再填写本轮顾客原话；点“确认…”按钮才会生成待审草稿。</p>
              <p>收到待顾客补充时，核对本次题面后点「补答此咨询」，在下方补答表单点「确认提交补答」。</p>
              <p>待审核草稿可人工审核后复制；复制和生成都不会自动发送顾客消息。</p>
              <p>续问或更正可在有效正式稿旁点「续问此咨询」，或从历史目标显式选择；表单绑定原目标修订、交付版本与来源，仅原目标原交付未变时可恢复，换稿或失效会禁用提交并提示重新选择。追溯标识、来源或费用细节见「技术标识、来源与模型详情」。</p>
              <button type="button" className="btn btn-sm" onClick={closeHelp}>关闭帮助</button>
            </div>
          ) : null}

          <div className="goal-start-field pc-title-field">
            <label htmlFor={titleId}>新议题与草稿短标题（可编辑）</label>
            <input
              id={titleId}
              type="text"
              name="consultationTitle"
              value={active.title}
              disabled={locked}
              maxLength={120}
              autoComplete="off"
              aria-describedby={titleHelpId}
              onChange={(event) => controller.updateTitle(active.id, event.target.value)}
            />
            <div id={titleHelpId} className="field-help">
              预填只取本轮原话中的安全片段，可编辑；作为新议题标题与草稿标题，绝不传入现有 goal_id 或借用现有议题。
            </div>
          </div>

          <details className="pc-details">
            <summary>展开本次只读核对详情</summary>
            <div>只读状态：{status
              ? `${status.writable ? '可写' : '只读'} · ${status.available ? '可用' : '不可用'} · 套件${status.suite_authorized ? '已授权' : '未授权'} · ${status.mode}`
              : (readiness.statusLoading ? '正在核对' : '尚未取得')}</div>
            <div>工作空间与主体：{status?.workspace?.workspace_id || '未取得'} · 配置修订 {status?.workspace?.config_revision || '未取得'} · {status?.subject || '未取得'}</div>
            <div>资料：{materials
              ? `${materials.kind_label || materials.kind} · 修订 ${materials.revision || '未知'} · 摘要 ${shortDigest(materials.source_digest)} · 来源 ${materials.source || '未声明'} · 店铺绑定 ${materials.store || '未确认'} / ${materials.team || '未确认'}`
              : '尚未取得'}</div>
            <div>套件：{option
              ? `${option.name || PRESALES_SUIT_ID} ${option.suite_revision} · ${option.status_label || '内置修订'}`
              : '尚未取得可用修订'}</div>
            <div>本轮结果标识：{resultView ? `目标 ${resultView.goalId}（r${resultView.goalRevision}）${resultView.sourceRevision ? ` · 来源修订 ${resultView.sourceRevision}` : ''}` : '尚无'}{resultView?.pendingQuestion ? ` · 问题 ${resultView.pendingQuestion.questionId}（修订 r${resultView.pendingQuestion.questionRevision}）` : ''}</div>
            {active.result?.presales ? (
              <>
                <div>回执诊断：状态 {active.result.presales.status}{active.result.presales.status_label ? `（${active.result.presales.status_label}）` : ''} · 摘要 {active.result.presales.summary || '无'} · 原因 {active.result.presales.reason || '无'} · 发送 {active.result.presales.sent ? '是' : '否'} · 需审核 {active.result.presales.review_required ? '是' : '否'}</div>
                {active.result.presales.gaps?.length ? <div>缺项/原因码：{active.result.presales.gaps.join('；')}</div> : null}
                {active.result.presales.pending_checks?.length ? <div>待核对：{active.result.presales.pending_checks.join('；')}</div> : null}
                {active.result.presales.fit_queries?.length ? (
                  <div>结构化查证观察：{active.result.presales.fit_queries.map((query) => `${query.id}@r${query.revision}: ${(query.observations ?? []).map((item) => [item.style, item.color, item.size, item.sku, item.state, item.receipt].filter(Boolean).join('/')).join('，') || '无'}`).join('；')}</div>
                ) : null}
              </>
            ) : null}
            {resultView?.summary ? <div>结果摘要：{resultView.summary}</div> : null}
            {resultView?.gaps.length ? <div>缺项与原因：{resultView.gaps.join('；')}</div> : null}
            <div className="field-help">首次确认前只用非语义只读状态核对授权、资料、主体、工作空间与套件，不调用通用预览或语义召回，也不把本轮原话交给任何读请求；确认后由宿主原样核对套件与资料来源。待顾客补充只显示当次有效题面，不提供复制，也不调用正式交付读；看板问题 ID/修订与本次回执独立核对。</div>
            <div className="field-help">开发说明：新咨询只生成本轮待审草稿；相同措辞各有独立标识，普通 Enter 在原话框只换行；费用未知不代填金额，预算、授权或修订变化时宿主会拒绝或撤回旧稿。</div>
          </details>

          <div className="pc-secondary">
            {clearId === active.id ? <>
              <span>清空咨询 #{active.sequence}「{active.title}」的原话和标题？</span>
              <button type="button" className="btn btn-sm" onClick={() => setClearId('')}>取消</button>
              <button type="button" className="btn btn-sm" disabled={locked}
                onClick={() => { controller.clearDraft(active.id); setClearId(''); }}>确认清空</button>
            </> : <button type="button" className="btn btn-sm btn-ghost" disabled={locked || !active.words}
              onClick={() => setClearId(active.id)}>清空咨询 #{active.sequence} 草稿</button>}
          </div>
        </>
      )}

      {controller.goalList.length > 0 ? (
        <section className="pc-goal-picker" aria-label="已授权客服目标列表">
          <details className="pc-details">
            <summary>历史已授权客服目标（可选：显式切换后补答或续问）</summary>
            <div className="pc-list" role="group" aria-label="选择已授权客服原目标">
              {controller.goalList.map((g) => (
                <button
                  key={g.id}
                  type="button"
                  className={`pc-list-item${controller.selectedGoalId === g.id ? ' active' : ''}`}
                  aria-current={controller.selectedGoalId === g.id ? 'true' : undefined}
                  onClick={() => handleSelectGoal(g.id)}
                >
                  <span>目标 {shortGoalRef(g.id)}</span>
                  <span>r{g.revision}</span>
                  <span>{verifiedStore || '受信店铺'}</span>
                  <span>{goalStatusText(g)}</span>
                </button>
              ))}
            </div>
          </details>
        </section>
      ) : null}
    </section>
  );
}
