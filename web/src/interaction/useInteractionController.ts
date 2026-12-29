import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { isAuthExpiredError, nextCommandId, type TedaWebClient } from '../api/client';
import type {
  BoardGoal,
  CapabilitiesOut,
  InteractionAction,
  InteractionActionParams,
  InteractionControlRef,
  InteractionDeliveryVerifyRequest,
  InteractionEvidenceOut,
  InteractionExpectedOutcome,
  InteractionGetOut,
  InteractionGrant,
  InteractionProposal,
  InteractionReceipt,
  InteractionScope,
  InteractionStopResult,
  InteractionTargetRef,
  InteractionTargetScopeRule,
} from '../api/types';
import {
  clearInteractionDeliveryContext,
  type DeliveryGrantPreset,
  type DeliveryProposePreset,
  updateInteractionDeliveryContext,
} from './interactionDeliveryContext';
import {
  approveInteraction,
  getInteraction,
  grantInteraction,
  proposeInteraction,
  readInteractionEvidence,
  reconcileInteraction,
  rejectInteraction,
  revokeInteraction,
  stopInteraction,
} from './interactionApi';
import {
  type AwaitingReceiptProposal,
  buildInteractionSnapshotFingerprint,
  createProposalDecisionBinding,
  deriveAwaitingReceiptProposals,
  detectInteractionSyncNotice,
  type DispatchedApprovalTracker,
  effectStatusLabel,
  evaluateGrantEffective,
  formatInteractionError,
  type GrantEffectiveEvaluation,
  inspectInteractionAvailability,
  isInteractionBackendChangedError,
  isInteractionUncertainError,
  type ProposalDecisionBinding,
  type ProposalLiveValidation,
  proposalStatusLabel,
  pruneDispatchedTrackers,
  receiptNeedsReconcile,
  receiptStatusLabel,
  stopStateLabel,
  validateProposalDecisionBinding,
} from './interactionUtils';

export const DEFAULT_INTERACTION_POLL_MS = 1500;
export const DEFAULT_INTERACTION_IDLE_POLL_MS = 3000;
const EVENT_BURST_COALESCE_MS = 50;
const MAX_POLL_ERROR_BACKOFF_MULTIPLIER = 3;

export interface UncertainInteractionCommand {
  commandId: string;
  operation: 'grant' | 'revoke' | 'propose' | 'approve' | 'reject' | 'stop' | 'reconcile';
  operationLabel: string;
  goalId: string;
  targetId?: string;
  reason: string;
  verifiedSummary?: string;
}

export interface SubmitGrantInput {
  driverId: string;
  driverVersion?: string;
  scopes: InteractionScope[];
  allowedTargets: InteractionTargetScopeRule[];
  ttlSeconds: number;
  deliveryVerify?: InteractionDeliveryVerifyRequest;
}

export interface SubmitProposeInput {
  driverId: string;
  driverVersion: string;
  action: InteractionAction;
  target: InteractionTargetRef;
  control?: InteractionControlRef;
  params?: InteractionActionParams;
  expected: InteractionExpectedOutcome;
  runId?: string;
  stepId?: string;
  ttlSeconds?: number;
  deliveryVerify?: InteractionDeliveryVerifyRequest;
}

export interface UseInteractionControllerOptions {
  client: TedaWebClient;
  sessionInstanceId: string;
  workspaceId?: string;
  capabilities: CapabilitiesOut | null;
  liveGoal: BoardGoal | null;
  pollIntervalMs?: number;
  idlePollIntervalMs?: number;
  inspectorVisible?: boolean;
  onNotice: (message: string) => void;
  onInstanceMismatch: (observedInstanceId: string) => void;
  onGoalRevisionAdvanced?: (goalId: string, revision: number) => void;
}

type FetchInteractionResult = {
  status: 'ok' | 'ignored' | 'error' | 'invalidated';
  data: InteractionGetOut | null;
};

export function useInteractionController({
  client,
  sessionInstanceId,
  workspaceId,
  capabilities,
  liveGoal,
  pollIntervalMs = DEFAULT_INTERACTION_POLL_MS,
  idlePollIntervalMs,
  inspectorVisible = true,
  onNotice,
  onInstanceMismatch,
  onGoalRevisionAdvanced,
}: UseInteractionControllerOptions) {
  const [data, setData] = useState<InteractionGetOut | null>(null);
  const [loading, setLoading] = useState(false);
  const [loadError, setLoadError] = useState('');
  const [actionError, setActionError] = useState('');
  const [lastStopResult, setLastStopResult] = useState<InteractionStopResult | null>(null);
  const [instanceInvalidated, setInstanceInvalidated] = useState(false);
  const [grantEvalNowMs, setGrantEvalNowMs] = useState<number>(() => Date.now());
  const [pageVisible, setPageVisible] = useState<boolean>(() =>
    typeof document === 'undefined' ? true : document.visibilityState !== 'hidden',
  );

  // 对话框开关与冻结上下文
  const [approvalBinding, setApprovalBinding] = useState<ProposalDecisionBinding | null>(null);
  const [approvalSubmitting, setApprovalSubmitting] = useState(false);
  const [approvalError, setApprovalError] = useState('');

  const [grantDialogOpen, setGrantDialogOpen] = useState(false);
  const [grantDefaultDriverId, setGrantDefaultDriverId] = useState<string>('');
  const [grantPreset, setGrantPreset] = useState<DeliveryGrantPreset | null>(null);
  const [grantSubmitting, setGrantSubmitting] = useState(false);
  const [grantError, setGrantError] = useState('');

  const [revokeTarget, setRevokeTarget] = useState<InteractionGrant | null>(null);
  const [revokeSubmitting, setRevokeSubmitting] = useState(false);
  const [revokeError, setRevokeError] = useState('');

  const [proposeDialogOpen, setProposeDialogOpen] = useState(false);
  const [proposeDefaultDriverId, setProposeDefaultDriverId] = useState<string>('');
  const [proposePreset, setProposePreset] = useState<DeliveryProposePreset | null>(null);
  const [proposeSubmitting, setProposeSubmitting] = useState(false);
  const [proposeError, setProposeError] = useState('');

  const [selectedReceiptId, setSelectedReceiptId] = useState<string | null>(null);
  const [reconcilingReceiptId, setReconcilingReceiptId] = useState<string | null>(null);
  const [receiptError, setReceiptError] = useState('');
  const [stoppingTarget, setStoppingTarget] = useState<string | null>(null);

  const [evidenceById, setEvidenceById] = useState<Record<string, InteractionEvidenceOut>>({});
  const [evidenceLoadingById, setEvidenceLoadingById] = useState<Record<string, boolean>>({});
  const [evidenceErrorById, setEvidenceErrorById] = useState<Record<string, string>>({});

  const [uncertainWrite, setUncertainWrite] = useState<UncertainInteractionCommand | null>(null);
  const [verifyingUncertain, setVerifyingUncertain] = useState(false);
  const [dispatchedAwaitingById, setDispatchedAwaitingById] = useState<
    Record<string, DispatchedApprovalTracker>
  >({});

  const scopeGenRef = useRef(0);
  const getSeqRef = useRef(0);
  const appliedGetSeqRef = useRef(0);
  const minGetSeqRef = useRef(0);
  const activeGoalIdRef = useRef<string | null>(liveGoal?.id ?? null);
  const activeSessionInstanceIdRef = useRef<string>(sessionInstanceId);
  const instanceInvalidatedRef = useRef(false);
  const liveGoalRef = useRef<BoardGoal | null>(liveGoal);
  const capabilitiesRef = useRef<CapabilitiesOut | null>(capabilities);
  const uncertainWriteRef = useRef<UncertainInteractionCommand | null>(uncertainWrite);
  const controllersRef = useRef(new Set<AbortController>());
  const prevDataRef = useRef<InteractionGetOut | null>(null);
  const prevSnapshotFingerprintRef = useRef<string>('');
  const prevEffectiveGrantSigRef = useRef<string>('');
  const prevGrantEvaluationsRef = useRef<Record<string, GrantEffectiveEvaluation>>({});
  const dispatchedAwaitingRef = useRef<Record<string, DispatchedApprovalTracker>>({});
  const lastNotifiedGoalRevRef = useRef<{ goalId: string; revision: number } | null>(null);
  const writeInFlightCountRef = useRef(0);
  const explicitGetCountRef = useRef(0);
  const pageVisibleRef = useRef(pageVisible);
  const bgSyncCtrlRef = useRef<AbortController | null>(null);
  const bgSyncStartedAtRef = useRef(0);
  const bgSyncStartedByEventRef = useRef(false);
  const bgSyncQueuedRef = useRef(false);
  const bgPollTimerRef = useRef<number | undefined>(undefined);
  const bgPollErrorsRef = useRef(0);
  const bgRunnerTokenRef = useRef(0);
  const canFollowGoalRef = useRef(false);
  const needsFastPollRef = useRef(false);
  const activePollMsRef = useRef(Math.max(10, pollIntervalMs));
  const idlePollMsRef = useRef(
    idlePollIntervalMs !== undefined
      ? Math.max(Math.max(10, pollIntervalMs), idlePollIntervalMs)
      : Math.max(10, pollIntervalMs) * 2,
  );
  const scheduleBgPollRef = useRef<() => void>(() => {});
  const runBgSyncNowRef = useRef<
    (reason: 'poll' | 'visible' | 'focus' | 'online' | 'panel_open') => void
  >(() => {});
  const fetchGoalInteractionCoreRef = useRef<
    (options?: { silent?: boolean; signal?: AbortSignal; fromBackground?: boolean }) => Promise<FetchInteractionResult>
  >(async () => ({ status: 'ignored', data: null }));
  const onNoticeRef = useRef(onNotice);
  const onInstanceMismatchRef = useRef(onInstanceMismatch);
  const onGoalRevisionAdvancedRef = useRef(onGoalRevisionAdvanced);

  liveGoalRef.current = liveGoal;
  capabilitiesRef.current = capabilities;
  uncertainWriteRef.current = uncertainWrite;
  pageVisibleRef.current = pageVisible;

  useEffect(() => {
    onNoticeRef.current = onNotice;
    onInstanceMismatchRef.current = onInstanceMismatch;
    onGoalRevisionAdvancedRef.current = onGoalRevisionAdvanced;
  }, [onNotice, onInstanceMismatch, onGoalRevisionAdvanced]);

  const clearBgPollTimer = useCallback(() => {
    if (bgPollTimerRef.current !== undefined) {
      window.clearTimeout(bgPollTimerRef.current);
      bgPollTimerRef.current = undefined;
    }
  }, []);

  const stopBackgroundSync = useCallback(() => {
    bgRunnerTokenRef.current += 1;
    clearBgPollTimer();
    if (bgSyncCtrlRef.current) {
      bgSyncCtrlRef.current.abort();
      bgSyncCtrlRef.current = null;
    }
    bgSyncQueuedRef.current = false;
    bgSyncStartedByEventRef.current = false;
  }, [clearBgPollTimer]);

  const setDispatchedTrackers = useCallback(
    (
      updater: (
        prev: Record<string, DispatchedApprovalTracker>,
      ) => Record<string, DispatchedApprovalTracker>,
    ) => {
      const next = updater(dispatchedAwaitingRef.current);
      if (next !== dispatchedAwaitingRef.current) {
        dispatchedAwaitingRef.current = next;
        setDispatchedAwaitingById(next);
      }
    },
    [],
  );

  const bumpReadWatermark = useCallback(() => {
    getSeqRef.current += 1;
    minGetSeqRef.current = getSeqRef.current;
    // 若有早于本次写操作的后台静默轮询在途，立即中止并重新按最新节奏调度，防止旧慢请求卡住后续只读跟进
    if (bgSyncCtrlRef.current) {
      bgRunnerTokenRef.current += 1;
      bgSyncCtrlRef.current.abort();
      bgSyncCtrlRef.current = null;
      bgSyncQueuedRef.current = false;
      scheduleBgPollRef.current();
    }
  }, []);

  const effectiveWorkspaceId = workspaceId || data?.workspace?.workspace_id || undefined;

  const availability = useMemo(
    () => inspectInteractionAvailability(capabilities, data, loadError),
    [capabilities, data, loadError],
  );

  const createCtrl = useCallback(() => {
    const ctrl = new AbortController();
    controllersRef.current.add(ctrl);
    return ctrl;
  }, []);

  const releaseCtrl = useCallback((ctrl: AbortController) => {
    controllersRef.current.delete(ctrl);
  }, []);

  const abortAllRequests = useCallback(() => {
    stopBackgroundSync();
    for (const ctrl of controllersRef.current) {
      ctrl.abort();
    }
    controllersRef.current.clear();
  }, [stopBackgroundSync]);

  const markInstanceInvalidated = useCallback(() => {
    instanceInvalidatedRef.current = true;
    setInstanceInvalidated(true);
    stopBackgroundSync();
  }, [stopBackgroundSync]);

  const beginWrite = useCallback(() => {
    writeInFlightCountRef.current += 1;
  }, []);

  const endWrite = useCallback(() => {
    writeInFlightCountRef.current = Math.max(0, writeInFlightCountRef.current - 1);
    if (
      writeInFlightCountRef.current === 0 &&
      explicitGetCountRef.current === 0 &&
      bgSyncQueuedRef.current &&
      !bgSyncCtrlRef.current
    ) {
      bgSyncQueuedRef.current = false;
      runBgSyncNowRef.current('focus');
    }
  }, []);

  const patchLocalSnapshot = useCallback((updatedSnapshot: InteractionGetOut) => {
    prevDataRef.current = updatedSnapshot;
    prevSnapshotFingerprintRef.current = buildInteractionSnapshotFingerprint(updatedSnapshot);
    prevEffectiveGrantSigRef.current = '';
    setData(updatedSnapshot);
  }, []);

  const checkInstance = useCallback(
    (observed?: string): boolean => {
      if (observed && sessionInstanceId && observed !== sessionInstanceId) {
        markInstanceInvalidated();
        onInstanceMismatchRef.current(observed);
        return false;
      }
      return true;
    },
    [markInstanceInvalidated, sessionInstanceId],
  );

  const resetOnScopeOrLogout = useCallback(() => {
    const prevGoalId = activeGoalIdRef.current;
    scopeGenRef.current += 1;
    getSeqRef.current += 1;
    appliedGetSeqRef.current = getSeqRef.current;
    minGetSeqRef.current = getSeqRef.current;
    abortAllRequests();
    bgPollErrorsRef.current = 0;
    lastNotifiedGoalRevRef.current = null;
    if (prevGoalId) {
      clearInteractionDeliveryContext(prevGoalId);
    }
    prevDataRef.current = null;
    prevSnapshotFingerprintRef.current = '';
    prevEffectiveGrantSigRef.current = '';
    prevGrantEvaluationsRef.current = {};
    dispatchedAwaitingRef.current = {};
    setDispatchedAwaitingById({});
    setData(null);
    setLoading(false);
    setLoadError('');
    setActionError('');
    setLastStopResult(null);
    setApprovalBinding(null);
    setApprovalSubmitting(false);
    setApprovalError('');
    setGrantDialogOpen(false);
    setGrantDefaultDriverId('');
    setGrantPreset(null);
    setGrantSubmitting(false);
    setGrantError('');
    setRevokeTarget(null);
    setRevokeSubmitting(false);
    setRevokeError('');
    setProposeDialogOpen(false);
    setProposeDefaultDriverId('');
    setProposePreset(null);
    setProposeSubmitting(false);
    setProposeError('');
    setSelectedReceiptId(null);
    setReconcilingReceiptId(null);
    setReceiptError('');
    setStoppingTarget(null);
    setEvidenceById({});
    setEvidenceLoadingById({});
    setEvidenceErrorById({});
    setUncertainWrite(null);
    setVerifyingUncertain(false);
  }, [abortAllRequests]);

  // 离开原目标或切换服务实例自动作废所有弹窗、请求与缓存
  const goalId = liveGoal?.id ?? null;
  const goalRevision = liveGoal?.revision ?? 0;

  useEffect(() => {
    const goalChanged = activeGoalIdRef.current !== goalId;
    const instanceChanged = activeSessionInstanceIdRef.current !== sessionInstanceId;
    if (goalChanged || instanceChanged) {
      const prevGoalId = activeGoalIdRef.current;
      activeGoalIdRef.current = goalId;
      activeSessionInstanceIdRef.current = sessionInstanceId;
      if (prevGoalId) {
        clearInteractionDeliveryContext(prevGoalId);
      }
      if (instanceChanged) {
        instanceInvalidatedRef.current = false;
        setInstanceInvalidated(false);
      }
      resetOnScopeOrLogout();
    }
  }, [goalId, sessionInstanceId, resetOnScopeOrLogout]);

  useEffect(() => {
    return () => {
      if (activeGoalIdRef.current) {
        clearInteractionDeliveryContext(activeGoalIdRef.current);
      }
      abortAllRequests();
    };
  }, [abortAllRequests]);

  const applySyncedSnapshot = useCallback(
    (next: InteractionGetOut, expectedGoalId: string) => {
      if (next.goal_id && next.goal_id !== expectedGoalId) {
        return;
      }
      const nowMs = Date.now();
      const prev = prevDataRef.current;
      const prevTrackers = dispatchedAwaitingRef.current;
      const prevAwaitingIds = new Set<string>(
        deriveAwaitingReceiptProposals({
          goalId: expectedGoalId,
          liveGoal: liveGoalRef.current,
          data: prev,
          dispatchedById: prevTrackers,
          nowMs,
        }).map((item) => item.proposal.proposal_id),
      );

      const nextGoalRevision = next.goal_revision || liveGoalRef.current?.revision || 0;
      const nextGoalStatus = next.goal_status || liveGoalRef.current?.status || '';
      const nextDrivers = next.drivers?.length
        ? next.drivers
        : next.capabilities?.drivers?.length
          ? next.capabilities.drivers
          : capabilitiesRef.current?.interaction?.drivers ?? [];
      const pendingRevokeId =
        uncertainWriteRef.current?.operation === 'revoke'
          ? uncertainWriteRef.current.targetId ?? null
          : null;

      const nextGrantEvaluations: Record<string, GrantEffectiveEvaluation> = {};
      let nextActiveGrantCount = 0;
      const grantSigParts: string[] = [];
      for (const g of next.grants ?? []) {
        const evalRes = evaluateGrantEffective(g, {
          goalId: expectedGoalId,
          goalRevision: nextGoalRevision,
          goalStatus: nextGoalStatus,
          drivers: nextDrivers,
          pendingRevokeGrantId: pendingRevokeId,
          nowMs,
        });
        nextGrantEvaluations[g.grant_id] = evalRes;
        if (evalRes.effective) {
          nextActiveGrantCount += 1;
        }
        grantSigParts.push(`${g.grant_id}:${evalRes.bucket}`);
      }
      const nextEffectiveGrantSig = grantSigParts.join('|');
      const nextFingerprint = buildInteractionSnapshotFingerprint(next);

      const prunedTrackers = pruneDispatchedTrackers(
        prevTrackers,
        expectedGoalId,
        next,
        liveGoalRef.current,
        nowMs,
      );

      // 快照内容、实时授权生效判定及追踪器均无变化时，跳过多余状态写入以保护焦点与未提交输入
      if (
        prev &&
        prev.goal_id === expectedGoalId &&
        nextFingerprint === prevSnapshotFingerprintRef.current &&
        nextEffectiveGrantSig === prevEffectiveGrantSigRef.current &&
        prunedTrackers === prevTrackers
      ) {
        return;
      }

      if (prunedTrackers !== prevTrackers) {
        dispatchedAwaitingRef.current = prunedTrackers;
        setDispatchedAwaitingById(prunedTrackers);
      }

      const prevGrantEvaluations = prevGrantEvaluationsRef.current;
      prevSnapshotFingerprintRef.current = nextFingerprint;
      prevEffectiveGrantSigRef.current = nextEffectiveGrantSig;
      prevGrantEvaluationsRef.current = nextGrantEvaluations;
      prevDataRef.current = next;
      setGrantEvalNowMs(nowMs);
      setData(next);

      const diff = detectInteractionSyncNotice({
        expectedGoalId,
        prev,
        next,
        prevAwaitingIds,
        prevTrackers,
        prevGrantEvaluations,
        nextGrantEvaluations,
        nextActiveGrantCount,
      });

      if (diff.shouldClearEvidenceCache) {
        setEvidenceById({});
      }
      if (diff.notice) {
        onNoticeRef.current(diff.notice);
      }

      if (
        next.goal_revision &&
        liveGoalRef.current &&
        liveGoalRef.current.id === expectedGoalId &&
        next.goal_revision > liveGoalRef.current.revision
      ) {
        const lastNotified = lastNotifiedGoalRevRef.current;
        if (
          !lastNotified ||
          lastNotified.goalId !== expectedGoalId ||
          lastNotified.revision !== next.goal_revision
        ) {
          lastNotifiedGoalRevRef.current = {
            goalId: expectedGoalId,
            revision: next.goal_revision,
          };
          onGoalRevisionAdvancedRef.current?.(expectedGoalId, next.goal_revision);
        }
      }
    },
    [],
  );

  const fetchGoalInteractionCore = useCallback(
    async (
      options: { silent?: boolean; signal?: AbortSignal; fromBackground?: boolean } = {},
    ): Promise<FetchInteractionResult> => {
      if (!goalId || !availability.funcs.get || instanceInvalidatedRef.current) {
        return { status: 'ignored', data: null };
      }
      const expectedGoalId = goalId;
      const expectedSessionInst = sessionInstanceId;
      const expectedWsId = workspaceId;
      const gen = scopeGenRef.current;
      const reqSeq = ++getSeqRef.current;
      const ownCtrl = options.signal ? null : createCtrl();
      const signal = options.signal ?? ownCtrl!.signal;
      if (!options.fromBackground) {
        explicitGetCountRef.current += 1;
      }
      if (!options.silent) {
        setLoading(true);
      }
      try {
        const out = await getInteraction(
          client,
          {
            goal_id: expectedGoalId,
            expected_workspace_id: expectedWsId,
            include_delivery_verifications: true,
            include_audit: true,
          },
          signal,
        );
        if (
          signal.aborted ||
          gen !== scopeGenRef.current ||
          expectedGoalId !== activeGoalIdRef.current ||
          expectedSessionInst !== activeSessionInstanceIdRef.current ||
          reqSeq < minGetSeqRef.current ||
          reqSeq < appliedGetSeqRef.current
        ) {
          return { status: 'ignored', data: null };
        }
        if (!checkInstance(out.instance_id)) {
          return { status: 'invalidated', data: null };
        }
        if (out.goal_id && out.goal_id !== expectedGoalId) {
          return { status: 'ignored', data: null };
        }
        if (
          expectedWsId &&
          out.workspace?.workspace_id &&
          out.workspace.workspace_id !== expectedWsId
        ) {
          return { status: 'ignored', data: null };
        }
        appliedGetSeqRef.current = reqSeq;
        setLoadError('');
        applySyncedSnapshot(out, expectedGoalId);
        if (!options.fromBackground) {
          bgPollErrorsRef.current = 0;
          if (bgPollTimerRef.current !== undefined) {
            scheduleBgPollRef.current();
          }
        }
        return { status: 'ok', data: out };
      } catch (err: unknown) {
        if (
          signal.aborted ||
          gen !== scopeGenRef.current ||
          expectedGoalId !== activeGoalIdRef.current ||
          expectedSessionInst !== activeSessionInstanceIdRef.current ||
          reqSeq < minGetSeqRef.current ||
          reqSeq < appliedGetSeqRef.current
        ) {
          return { status: 'ignored', data: null };
        }
        if (isInteractionBackendChangedError(err) || isAuthExpiredError(err)) {
          markInstanceInvalidated();
          return { status: 'invalidated', data: null };
        }
        setLoadError(formatInteractionError(err, '读取受控动作状态失败。'));
        return { status: 'error', data: null };
      } finally {
        if (ownCtrl) {
          releaseCtrl(ownCtrl);
        }
        if (!options.fromBackground) {
          explicitGetCountRef.current = Math.max(0, explicitGetCountRef.current - 1);
          if (
            explicitGetCountRef.current === 0 &&
            writeInFlightCountRef.current === 0 &&
            bgSyncQueuedRef.current &&
            !bgSyncCtrlRef.current
          ) {
            bgSyncQueuedRef.current = false;
            runBgSyncNowRef.current('focus');
          }
        }
        if (!options.silent && gen === scopeGenRef.current) {
          setLoading(false);
        }
      }
    },
    [
      applySyncedSnapshot,
      availability.funcs.get,
      checkInstance,
      client,
      createCtrl,
      goalId,
      markInstanceInvalidated,
      releaseCtrl,
      sessionInstanceId,
      workspaceId,
    ],
  );

  fetchGoalInteractionCoreRef.current = fetchGoalInteractionCore;

  const fetchGoalInteraction = useCallback(
    async (options: { silent?: boolean; signal?: AbortSignal } = {}): Promise<InteractionGetOut | null> => {
      const res = await fetchGoalInteractionCore(options);
      return res.data;
    },
    [fetchGoalInteractionCore],
  );

  // 选中目标、目标修订变化、会话实例切换或能力核实后立即拉取一次只读状态
  useEffect(() => {
    if (!goalId || !availability.funcs.get || instanceInvalidated) {
      return;
    }
    const alreadyAtRevision =
      prevDataRef.current?.goal_id === goalId &&
      goalRevision > 0 &&
      prevDataRef.current?.goal_revision === goalRevision;
    void fetchGoalInteraction({ silent: alreadyAtRevision });
  }, [goalId, goalRevision, sessionInstanceId, availability.funcs.get, instanceInvalidated, fetchGoalInteraction]);

  const grants = useMemo(() => data?.grants ?? [], [data?.grants]);
  const proposals = useMemo(() => data?.proposals ?? [], [data?.proposals]);
  const receipts = useMemo(() => data?.receipts ?? [], [data?.receipts]);
  const auditEvents = useMemo(() => data?.audit_events ?? [], [data?.audit_events]);
  const deliveryVerifications = useMemo(
    () => data?.delivery_verifications ?? [],
    [data?.delivery_verifications],
  );
  const boundTargets = useMemo(() => data?.bound_targets ?? [], [data?.bound_targets]);

  const safeControls = useMemo(() => {
    const out: InteractionControlRef[] = [];
    const seen = new Set<string>();
    for (const ev of Object.values(evidenceById)) {
      for (const ctrl of ev.safe_controls ?? []) {
        const key = `${ctrl.control_id || ''}|${ctrl.locator || ''}|${ctrl.role || ''}`;
        if (!key || key === '||' || seen.has(key)) continue;
        seen.add(key);
        out.push(ctrl);
      }
    }
    return out;
  }, [evidenceById]);

  useEffect(() => {
    if (!goalId) return;
    updateInteractionDeliveryContext(goalId, {
      deliveryVerifications,
      boundTargets,
      safeControls,
      grantPreset,
      proposePreset,
    });
  }, [boundTargets, deliveryVerifications, goalId, grantPreset, proposePreset, safeControls]);

  const effectiveGoalRevision = data?.goal_revision || liveGoal?.revision || 0;
  const effectiveGoalStatus = data?.goal_status || liveGoal?.status || '';
  const pendingRevokeGrantId =
    uncertainWrite?.operation === 'revoke' ? uncertainWrite.targetId ?? null : null;

  const grantEvaluationsById = useMemo(() => {
    const map: Record<string, GrantEffectiveEvaluation> = {};
    for (const g of grants) {
      map[g.grant_id] = evaluateGrantEffective(g, {
        goalId,
        goalRevision: effectiveGoalRevision,
        goalStatus: effectiveGoalStatus,
        drivers: availability.drivers,
        pendingRevokeGrantId,
        nowMs: grantEvalNowMs,
      });
    }
    return map;
  }, [
    availability.drivers,
    effectiveGoalRevision,
    effectiveGoalStatus,
    goalId,
    grantEvalNowMs,
    grants,
    pendingRevokeGrantId,
  ]);

  const activeGrants = useMemo(
    () => grants.filter((g) => grantEvaluationsById[g.grant_id]?.effective),
    [grantEvaluationsById, grants],
  );

  const inactiveGrants = useMemo(
    () => grants.filter((g) => !grantEvaluationsById[g.grant_id]?.effective),
    [grantEvaluationsById, grants],
  );

  const pendingProposals = useMemo(
    () => proposals.filter((p) => p.status === 'pending'),
    [proposals],
  );

  const awaitingReceiptProposals: AwaitingReceiptProposal[] = useMemo(
    () =>
      deriveAwaitingReceiptProposals({
        goalId,
        liveGoal,
        data,
        dispatchedById: dispatchedAwaitingById,
        nowMs: grantEvalNowMs,
      }),
    [data, dispatchedAwaitingById, goalId, grantEvalNowMs, liveGoal],
  );

  const activeOrReconcilableReceipts = useMemo(
    () =>
      receipts.filter(
        (r) =>
          r.status === 'running' ||
          r.stop_state === 'stop_requested' ||
          receiptNeedsReconcile(r),
      ),
    [receipts],
  );

  const selectedReceipt: InteractionReceipt | null = useMemo(() => {
    if (!selectedReceiptId) return null;
    return receipts.find((r) => r.receipt_id === selectedReceiptId) ?? null;
  }, [receipts, selectedReceiptId]);

  const approvalValidation: ProposalLiveValidation = useMemo(() => {
    if (!approvalBinding) {
      return {
        state: 'handled',
        reason: '当前没有选中的待确认动作提案。',
        canApprove: false,
        canReject: false,
        grantCheck: { matched: false, grant: null, reason: '' },
        liveProposalStatus: 'unknown',
      };
    }
    return validateProposalDecisionBinding(
      approvalBinding,
      sessionInstanceId,
      liveGoal,
      data,
    );
  }, [approvalBinding, data, liveGoal, sessionInstanceId]);

  const anyDialogOpen = Boolean(
    approvalBinding ||
      grantDialogOpen ||
      revokeTarget ||
      proposeDialogOpen ||
      selectedReceiptId,
  );

  const engineExplicitlyUnavailable = Boolean(data?.capabilities && !data.capabilities.available);
  const canFollowGoal = Boolean(
    goalId &&
      availability.funcs.get &&
      !engineExplicitlyUnavailable &&
      !instanceInvalidated,
  );

  // 高频活跃跟进：存在待决提案、已批准/已领取待首条匹配回执的提案、在途/待核对回执、未确认写操作或打开受控动作对话框
  // 空闲跨端跟随：无弹窗且处于终态/空闲时退避为低频串行只读跟进（仅跟随当前选中目标且仅在页面可见时运行）
  const needsFastPoll = Boolean(
    canFollowGoal &&
      (pendingProposals.length > 0 ||
        awaitingReceiptProposals.length > 0 ||
        activeOrReconcilableReceipts.length > 0 ||
        anyDialogOpen ||
        uncertainWrite !== null),
  );

  const effectiveFastPollMs = Math.max(10, pollIntervalMs);
  const effectiveIdlePollMs =
    idlePollIntervalMs !== undefined
      ? Math.max(effectiveFastPollMs, idlePollIntervalMs)
      : effectiveFastPollMs * 2;

  canFollowGoalRef.current = canFollowGoal;
  needsFastPollRef.current = needsFastPoll;
  activePollMsRef.current = effectiveFastPollMs;
  idlePollMsRef.current = effectiveIdlePollMs;

  const computeNextBgDelayMs = useCallback(() => {
    const base = needsFastPollRef.current ? activePollMsRef.current : idlePollMsRef.current;
    const errs = bgPollErrorsRef.current;
    if (errs <= 1) {
      return base;
    }
    const mult = Math.min(MAX_POLL_ERROR_BACKOFF_MULTIPLIER, errs);
    return base * mult;
  }, []);

  const runBgSyncNow = useCallback(
    (reason: 'poll' | 'visible' | 'focus' | 'online' | 'panel_open') => {
      if (
        !canFollowGoalRef.current ||
        !pageVisibleRef.current ||
        instanceInvalidatedRef.current ||
        (typeof document !== 'undefined' && document.visibilityState === 'hidden')
      ) {
        return;
      }

      if (writeInFlightCountRef.current > 0 || explicitGetCountRef.current > 0) {
        if (reason !== 'poll') {
          bgSyncQueuedRef.current = true;
        }
        if (!bgSyncCtrlRef.current && bgPollTimerRef.current === undefined) {
          scheduleBgPollRef.current();
        }
        return;
      }

      if (bgSyncCtrlRef.current) {
        if (reason !== 'poll') {
          const elapsed = Date.now() - bgSyncStartedAtRef.current;
          if (!(bgSyncStartedByEventRef.current && elapsed < EVENT_BURST_COALESCE_MS)) {
            bgSyncQueuedRef.current = true;
          }
        }
        return;
      }

      clearBgPollTimer();
      const token = bgRunnerTokenRef.current;
      const ctrl = new AbortController();
      bgSyncCtrlRef.current = ctrl;
      bgSyncStartedAtRef.current = Date.now();
      bgSyncStartedByEventRef.current = reason !== 'poll';

      void fetchGoalInteractionCoreRef
        .current({ silent: true, signal: ctrl.signal, fromBackground: true })
        .then((res) => {
          if (token !== bgRunnerTokenRef.current || ctrl.signal.aborted) {
            return;
          }
          if (res.status === 'ok') {
            bgPollErrorsRef.current = 0;
          } else if (res.status === 'error') {
            bgPollErrorsRef.current = Math.min(
              bgPollErrorsRef.current + 1,
              MAX_POLL_ERROR_BACKOFF_MULTIPLIER,
            );
          }
        })
        .catch(() => {
          if (token === bgRunnerTokenRef.current && !ctrl.signal.aborted) {
            bgPollErrorsRef.current = Math.min(
              bgPollErrorsRef.current + 1,
              MAX_POLL_ERROR_BACKOFF_MULTIPLIER,
            );
          }
        })
        .finally(() => {
          if (bgSyncCtrlRef.current === ctrl) {
            bgSyncCtrlRef.current = null;
          }
          if (token !== bgRunnerTokenRef.current) {
            return;
          }
          if (
            !canFollowGoalRef.current ||
            !pageVisibleRef.current ||
            instanceInvalidatedRef.current
          ) {
            bgSyncQueuedRef.current = false;
            return;
          }
          if (bgSyncQueuedRef.current) {
            bgSyncQueuedRef.current = false;
            runBgSyncNowRef.current('focus');
            return;
          }
          scheduleBgPollRef.current();
        });
    },
    [clearBgPollTimer],
  );

  const scheduleBgPoll = useCallback(() => {
    clearBgPollTimer();
    if (
      !canFollowGoalRef.current ||
      !pageVisibleRef.current ||
      instanceInvalidatedRef.current ||
      bgSyncCtrlRef.current !== null
    ) {
      return;
    }
    const token = bgRunnerTokenRef.current;
    const delayMs = computeNextBgDelayMs();
    bgPollTimerRef.current = window.setTimeout(() => {
      bgPollTimerRef.current = undefined;
      if (token !== bgRunnerTokenRef.current) {
        return;
      }
      runBgSyncNowRef.current('poll');
    }, delayMs);
  }, [clearBgPollTimer, computeNextBgDelayMs]);

  runBgSyncNowRef.current = runBgSyncNow;
  scheduleBgPollRef.current = scheduleBgPoll;

  // 串行只读跟随：页面不可见/无选中目标/实例失效时立即暂停，可见期间按活跃或空闲节奏串行拉取
  useEffect(() => {
    if (!canFollowGoal || !pageVisible || instanceInvalidated) {
      stopBackgroundSync();
      return;
    }
    if (!bgSyncCtrlRef.current) {
      scheduleBgPoll();
    }
    return () => {
      clearBgPollTimer();
    };
  }, [
    canFollowGoal,
    pageVisible,
    instanceInvalidated,
    needsFastPoll,
    effectiveFastPollMs,
    effectiveIdlePollMs,
    goalId,
    sessionInstanceId,
    stopBackgroundSync,
    scheduleBgPoll,
    clearBgPollTimer,
  ]);

  // 页面切回可见、窗口重新获得焦点或网络恢复在线时，立即串行静默补拉一次（绝不并发重叠，绝不重发写命令）
  useEffect(() => {
    if (typeof window === 'undefined' || typeof document === 'undefined') {
      return;
    }
    const handleVisibilityChange = () => {
      const visible = document.visibilityState !== 'hidden';
      const wasVisible = pageVisibleRef.current;
      pageVisibleRef.current = visible;
      setPageVisible(visible);
      if (visible && !wasVisible) {
        bgPollErrorsRef.current = 0;
        runBgSyncNowRef.current('visible');
      } else if (!visible) {
        stopBackgroundSync();
      }
    };
    const handleWindowFocus = () => {
      if (document.visibilityState === 'hidden') return;
      bgPollErrorsRef.current = 0;
      runBgSyncNowRef.current('focus');
    };
    const handleWindowOnline = () => {
      if (document.visibilityState === 'hidden') return;
      bgPollErrorsRef.current = 0;
      runBgSyncNowRef.current('online');
    };
    document.addEventListener('visibilitychange', handleVisibilityChange);
    window.addEventListener('focus', handleWindowFocus);
    window.addEventListener('online', handleWindowOnline);
    return () => {
      document.removeEventListener('visibilitychange', handleVisibilityChange);
      window.removeEventListener('focus', handleWindowFocus);
      window.removeEventListener('online', handleWindowOnline);
    };
  }, [stopBackgroundSync]);

  // 右侧详情面板从关闭重新打开时，立即串行静默同步当前选中目标
  const prevInspectorVisibleRef = useRef(inspectorVisible);
  const prevInspectorGoalRef = useRef<string | null>(goalId);
  useEffect(() => {
    const wasVisible = prevInspectorVisibleRef.current;
    const sameGoal = prevInspectorGoalRef.current === goalId;
    prevInspectorVisibleRef.current = inspectorVisible;
    prevInspectorGoalRef.current = goalId;
    if (!wasVisible && inspectorVisible && sameGoal && goalId) {
      bgPollErrorsRef.current = 0;
      runBgSyncNowRef.current('panel_open');
    }
  }, [goalId, inspectorVisible]);

  // --- 只读核对未确认写入（失联只查回执不重发） ---

  const verifyReadOnlyAfterUncertain = useCallback(async () => {
    if (!uncertainWrite || !goalId) return;
    setVerifyingUncertain(true);
    try {
      const latest = await fetchGoalInteraction({ silent: true });
      if (!latest) {
        setUncertainWrite((prev) =>
          prev
            ? {
                ...prev,
                verifiedSummary: '只读查验仍未连上后台，已禁止自动重发，请稍后再次只读核对。',
              }
            : null,
        );
        return;
      }

      if (
        (uncertainWrite.operation === 'approve' || uncertainWrite.operation === 'reject') &&
        uncertainWrite.targetId
      ) {
        const matchedProp = (latest.proposals ?? []).find(
          (p) => p.proposal_id === uncertainWrite.targetId,
        );
        const matchedRec = (latest.receipts ?? []).find(
          (r) => r.proposal_id === uncertainWrite.targetId,
        );
        if (matchedRec) {
          const summary = `已通过只读查询确认回执 ${matchedRec.receipt_id}：执行「${receiptStatusLabel(matchedRec.status)}」、效果「${effectStatusLabel(matchedRec.effect_status)}」。未重发审批命令。`;
          setUncertainWrite(null);
          setApprovalBinding(null);
          onNoticeRef.current(summary);
          return;
        }
        if (matchedProp && matchedProp.status !== 'pending') {
          const awaitingReceipt =
            matchedProp.status === 'approved' || matchedProp.status === 'claimed';
          const summary = awaitingReceipt
            ? `已通过只读查询确认提案 ${matchedProp.proposal_id} 当前状态为「${proposalStatusLabel(matchedProp.status)}」，尚未见匹配回执，将继续只读跟进且未重发命令。`
            : `已通过只读查询确认提案 ${matchedProp.proposal_id} 当前状态为「${proposalStatusLabel(matchedProp.status)}」，未重发命令。`;
          setUncertainWrite(null);
          if (awaitingReceipt) {
            setApprovalBinding(null);
          }
          onNoticeRef.current(summary);
          return;
        }
        setUncertainWrite((prev) =>
          prev
            ? {
                ...prev,
                verifiedSummary:
                  '只读核对显示提案仍处于待审批，且未发现关联回执；系统不会自动重发，如需继续请关闭后重新审阅再手动决定。',
              }
            : null,
        );
        return;
      }

      if (uncertainWrite.operation === 'revoke' && uncertainWrite.targetId) {
        const matchedGrant = (latest.grants ?? []).find(
          (g) => g.grant_id === uncertainWrite.targetId,
        );
        if (matchedGrant && matchedGrant.status === 'revoked') {
          setEvidenceById({});
          setUncertainWrite(null);
          setRevokeTarget(null);
          onNoticeRef.current(`只读核对确认：授权 ${matchedGrant.grant_id} 已撤销。`);
          return;
        }
      }

      if (uncertainWrite.operation === 'reconcile' && uncertainWrite.targetId) {
        const matchedRec = (latest.receipts ?? []).find(
          (r) => r.receipt_id === uncertainWrite.targetId,
        );
        if (matchedRec) {
          setUncertainWrite(null);
          onNoticeRef.current(
            `只读核对完成：回执 ${matchedRec.receipt_id} 当前效果为「${effectStatusLabel(matchedRec.effect_status)}」。`,
          );
          return;
        }
      }

      setUncertainWrite((prev) =>
        prev
          ? {
              ...prev,
              verifiedSummary: '已完成最新目标状态只读同步，未自动重发原命令，请结合列表核对后再决定。',
            }
          : null,
      );
    } finally {
      setVerifyingUncertain(false);
    }
  }, [fetchGoalInteraction, goalId, uncertainWrite]);

  const dismissUncertainWrite = useCallback(() => {
    setUncertainWrite(null);
  }, []);

  // --- 打开 / 关闭各独立操作对话框 ---

  const openApprovalDialog = useCallback(
    (proposal: InteractionProposal) => {
      if (!liveGoal || proposal.goal_id !== liveGoal.id) {
        return;
      }
      setApprovalError('');
      setActionError('');
      setUncertainWrite(null);
      setApprovalBinding(
        createProposalDecisionBinding(
          proposal,
          liveGoal,
          sessionInstanceId,
          effectiveWorkspaceId,
        ),
      );
    },
    [effectiveWorkspaceId, liveGoal, sessionInstanceId],
  );

  const closeApprovalDialog = useCallback(() => {
    setApprovalBinding(null);
    setApprovalError('');
  }, []);

  const prepareDeliveryGrant = useCallback(
    (preset: DeliveryGrantPreset | null) => {
      setGrantPreset(preset);
      if (goalId) {
        updateInteractionDeliveryContext(goalId, { grantPreset: preset });
      }
    },
    [goalId],
  );

  const openGrantDialog = useCallback((defaultDriverId = '') => {
    setGrantError('');
    setActionError('');
    setGrantDefaultDriverId(defaultDriverId);
    setGrantDialogOpen(true);
  }, []);

  const closeGrantDialog = useCallback(() => {
    setGrantDialogOpen(false);
    setGrantPreset(null);
    if (goalId) {
      updateInteractionDeliveryContext(goalId, { grantPreset: null });
    }
    setGrantError('');
  }, [goalId]);

  const openRevokeDialog = useCallback((grant: InteractionGrant) => {
    setRevokeError('');
    setActionError('');
    setRevokeTarget(grant);
  }, []);

  const closeRevokeDialog = useCallback(() => {
    setRevokeTarget(null);
    setRevokeError('');
  }, []);

  const prepareDeliveryPropose = useCallback(
    (preset: DeliveryProposePreset | null) => {
      setProposePreset(preset);
      if (goalId) {
        updateInteractionDeliveryContext(goalId, { proposePreset: preset });
      }
    },
    [goalId],
  );

  const openProposeDialog = useCallback((defaultDriverId = '') => {
    setProposeError('');
    setActionError('');
    setProposeDefaultDriverId(defaultDriverId);
    setProposeDialogOpen(true);
  }, []);

  const closeProposeDialog = useCallback(() => {
    setProposeDialogOpen(false);
    setProposePreset(null);
    if (goalId) {
      updateInteractionDeliveryContext(goalId, { proposePreset: null });
    }
    setProposeError('');
  }, [goalId]);

  const openReceiptDialog = useCallback((receipt: InteractionReceipt) => {
    setReceiptError('');
    setSelectedReceiptId(receipt.receipt_id);
  }, []);

  const closeReceiptDialog = useCallback(() => {
    setSelectedReceiptId(null);
    setReceiptError('');
  }, []);

  // --- 写命令提交（严格幂等 command_id，失联不重发） ---

  const submitGrant = useCallback(
    async (input: SubmitGrantInput): Promise<boolean> => {
      if (!liveGoal || !availability.funcs.grant || grantSubmitting) {
        return false;
      }
      const commandId = nextCommandId('ix-grant');
      const gen = scopeGenRef.current;
      const ctrl = createCtrl();
      beginWrite();
      setGrantSubmitting(true);
      setGrantError('');
      try {
        const out = await grantInteraction(
          client,
          {
            command_id: commandId,
            expected_backend_instance_id: sessionInstanceId,
            expected_workspace_id: effectiveWorkspaceId,
            goal_id: liveGoal.id,
            expected_goal_revision: liveGoal.revision,
            driver_id: input.driverId,
            driver_version: input.driverVersion,
            scopes: input.scopes,
            allowed_targets: input.deliveryVerify ? [] : input.allowedTargets,
            ttl_seconds: input.ttlSeconds,
            delivery_verify: input.deliveryVerify,
          },
          ctrl.signal,
        );
        if (ctrl.signal.aborted || gen !== scopeGenRef.current) return false;
        if (!checkInstance(out.instance_id)) return false;
        setGrantDialogOpen(false);
        setGrantPreset(null);
        updateInteractionDeliveryContext(liveGoal.id, { grantPreset: null });
        setUncertainWrite(null);
        bumpReadWatermark();
        onNoticeRef.current(
          input.deliveryVerify?.mode === 'coding_preview'
            ? `已为交付 ${input.deliveryVerify.delivery_id} v${input.deliveryVerify.delivery_version} 授予独立副本预览范围（${out.grant.grant_id}）。`
            : `已为当前目标授予驱动「${out.grant.driver_id}」范围权限（${out.grant.grant_id}）。`,
        );
        void fetchGoalInteraction({ silent: true });
        return true;
      } catch (err: unknown) {
        if (ctrl.signal.aborted || gen !== scopeGenRef.current) return false;
        if (isInteractionBackendChangedError(err) || isAuthExpiredError(err)) {
          markInstanceInvalidated();
          return false;
        }
        const msg = formatInteractionError(err, '授予受控动作范围失败。');
        setGrantError(msg);
        if (isInteractionUncertainError(err)) {
          setUncertainWrite({
            commandId,
            operation: 'grant',
            operationLabel: '按范围授权',
            goalId: liveGoal.id,
            reason: `授权请求通信未确认（${msg}），已禁止自动重发，请先只读核对当前授权列表。`,
          });
        }
        return false;
      } finally {
        releaseCtrl(ctrl);
        endWrite();
        if (gen === scopeGenRef.current) setGrantSubmitting(false);
      }
    },
    [
      availability.funcs.grant,
      beginWrite,
      bumpReadWatermark,
      checkInstance,
      client,
      createCtrl,
      effectiveWorkspaceId,
      endWrite,
      fetchGoalInteraction,
      grantSubmitting,
      liveGoal,
      markInstanceInvalidated,
      releaseCtrl,
      sessionInstanceId,
    ],
  );

  const submitRevoke = useCallback(
    async (grant: InteractionGrant, reason: string): Promise<boolean> => {
      if (!liveGoal || !availability.funcs.revoke || revokeSubmitting) {
        return false;
      }
      if (grant.goal_id !== liveGoal.id) {
        setRevokeError('授权不属于当前目标，已拒绝撤权。');
        return false;
      }
      const commandId = nextCommandId('ix-revoke');
      const gen = scopeGenRef.current;
      const ctrl = createCtrl();
      beginWrite();
      setRevokeSubmitting(true);
      setRevokeError('');
      try {
        const out = await revokeInteraction(
          client,
          {
            command_id: commandId,
            expected_backend_instance_id: sessionInstanceId,
            expected_workspace_id: effectiveWorkspaceId,
            goal_id: liveGoal.id,
            grant_id: grant.grant_id,
            reason,
          },
          ctrl.signal,
        );
        if (ctrl.signal.aborted || gen !== scopeGenRef.current) return false;
        if (!checkInstance(out.instance_id)) return false;
        bumpReadWatermark();
        setEvidenceById({});
        setRevokeTarget(null);
        setUncertainWrite(null);
        const currentSnapshot = prevDataRef.current;
        if (currentSnapshot && currentSnapshot.goal_id === liveGoal.id) {
          const updatedSnapshot: InteractionGetOut = {
            ...currentSnapshot,
            grants: (currentSnapshot.grants ?? []).map((g) =>
              g.grant_id === out.grant.grant_id ? out.grant : g,
            ),
          };
          patchLocalSnapshot(updatedSnapshot);
          setDispatchedTrackers((prev) =>
            pruneDispatchedTrackers(prev, liveGoal.id, updatedSnapshot, liveGoal),
          );
        }
        onNoticeRef.current(`已撤销授权 ${out.grant.grant_id}，并已同步清理私有证据缓存。`);
        void fetchGoalInteraction({ silent: true });
        return true;
      } catch (err: unknown) {
        if (ctrl.signal.aborted || gen !== scopeGenRef.current) return false;
        if (isInteractionBackendChangedError(err) || isAuthExpiredError(err)) {
          markInstanceInvalidated();
          return false;
        }
        const msg = formatInteractionError(err, '撤销授权失败。');
        setRevokeError(msg);
        if (isInteractionUncertainError(err)) {
          setUncertainWrite({
            commandId,
            operation: 'revoke',
            operationLabel: '撤销授权',
            goalId: liveGoal.id,
            targetId: grant.grant_id,
            reason: `撤权请求通信未确认（${msg}），已禁止自动重发，请先只读查验最新授权状态。`,
          });
        }
        return false;
      } finally {
        releaseCtrl(ctrl);
        endWrite();
        if (gen === scopeGenRef.current) setRevokeSubmitting(false);
      }
    },
    [
      availability.funcs.revoke,
      beginWrite,
      bumpReadWatermark,
      checkInstance,
      client,
      createCtrl,
      effectiveWorkspaceId,
      endWrite,
      fetchGoalInteraction,
      liveGoal,
      markInstanceInvalidated,
      patchLocalSnapshot,
      releaseCtrl,
      revokeSubmitting,
      sessionInstanceId,
      setDispatchedTrackers,
    ],
  );

  const submitPropose = useCallback(
    async (input: SubmitProposeInput): Promise<InteractionProposal | null> => {
      if (!liveGoal || !availability.funcs.propose || proposeSubmitting) {
        return null;
      }
      const commandId = nextCommandId('ix-propose');
      const gen = scopeGenRef.current;
      const ctrl = createCtrl();
      beginWrite();
      setProposeSubmitting(true);
      setProposeError('');
      try {
        const out = await proposeInteraction(
          client,
          {
            command_id: commandId,
            expected_backend_instance_id: sessionInstanceId,
            expected_workspace_id: effectiveWorkspaceId,
            goal_id: liveGoal.id,
            expected_goal_revision: liveGoal.revision,
            run_id: input.runId,
            step_id: input.stepId,
            driver_id: input.driverId,
            driver_version: input.driverVersion,
            target: input.target,
            control: input.control,
            action: input.action,
            params: input.params,
            expected: input.expected,
            ttl_seconds: input.ttlSeconds,
            delivery_verify: input.deliveryVerify,
          },
          ctrl.signal,
        );
        if (ctrl.signal.aborted || gen !== scopeGenRef.current) return null;
        if (!checkInstance(out.instance_id)) return null;
        bumpReadWatermark();
        setProposeDialogOpen(false);
        setProposePreset(null);
        updateInteractionDeliveryContext(liveGoal.id, { proposePreset: null });
        setUncertainWrite(null);
        onNoticeRef.current(
          out.proposal.delivery
            ? `已生成交付核验冻结提案 ${out.proposal.proposal_id}（绑定 ${out.proposal.delivery.delivery_id} v${out.proposal.delivery.delivery_version}，等待人工单次审批）。`
            : `已生成冻结动作提案 ${out.proposal.proposal_id}（尚未执行，等待人工单次审批）。`,
        );
        await fetchGoalInteraction({ silent: true });
        return out.proposal;
      } catch (err: unknown) {
        if (ctrl.signal.aborted || gen !== scopeGenRef.current) return null;
        if (isInteractionBackendChangedError(err) || isAuthExpiredError(err)) {
          markInstanceInvalidated();
          return null;
        }
        const msg = formatInteractionError(err, '创建动作提案失败。');
        setProposeError(msg);
        if (isInteractionUncertainError(err)) {
          setUncertainWrite({
            commandId,
            operation: 'propose',
            operationLabel: '提交动作提案',
            goalId: liveGoal.id,
            reason: `提案提交通信未确认（${msg}），已禁止自动重发，请先只读查验提案列表。`,
          });
        }
        return null;
      } finally {
        releaseCtrl(ctrl);
        endWrite();
        if (gen === scopeGenRef.current) setProposeSubmitting(false);
      }
    },
    [
      availability.funcs.propose,
      beginWrite,
      bumpReadWatermark,
      checkInstance,
      client,
      createCtrl,
      effectiveWorkspaceId,
      endWrite,
      fetchGoalInteraction,
      liveGoal,
      markInstanceInvalidated,
      proposeSubmitting,
      releaseCtrl,
      sessionInstanceId,
    ],
  );

  const submitProposalDecision = useCallback(
    async (decision: 'approve' | 'reject', reason: string): Promise<boolean> => {
      if (!approvalBinding || !liveGoal || approvalSubmitting || uncertainWrite) {
        return false;
      }
      const currentValidation = validateProposalDecisionBinding(
        approvalBinding,
        sessionInstanceId,
        liveGoal,
        data,
      );
      if (decision === 'approve' && (!currentValidation.canApprove || !availability.funcs.approve)) {
        setApprovalError(
          currentValidation.reason || '当前不满足批准条件或会话未开放批准接口，已阻止提交。',
        );
        return false;
      }
      if (decision === 'reject' && (!currentValidation.canReject || !availability.funcs.reject)) {
        setApprovalError(
          currentValidation.reason || '当前不满足拒绝条件或会话未开放拒绝接口，已阻止提交。',
        );
        return false;
      }

      const commandId = nextCommandId(decision === 'approve' ? 'ix-approve' : 'ix-reject');
      const gen = scopeGenRef.current;
      const ctrl = createCtrl();
      beginWrite();
      setApprovalSubmitting(true);
      setApprovalError('');
      try {
        const out =
          decision === 'approve'
            ? await approveInteraction(
                client,
                {
                  command_id: commandId,
                  expected_backend_instance_id: approvalBinding.instanceId,
                  expected_workspace_id: approvalBinding.workspaceId,
                  goal_id: approvalBinding.goalId,
                  proposal_id: approvalBinding.proposalId,
                  expected_goal_revision: approvalBinding.goalRevision,
                  presentation_digest: approvalBinding.presentationDigest,
                  reason,
                },
                ctrl.signal,
              )
            : await rejectInteraction(
                client,
                {
                  command_id: commandId,
                  expected_backend_instance_id: approvalBinding.instanceId,
                  expected_workspace_id: approvalBinding.workspaceId,
                  goal_id: approvalBinding.goalId,
                  proposal_id: approvalBinding.proposalId,
                  reason,
                },
                ctrl.signal,
              );

        if (ctrl.signal.aborted || gen !== scopeGenRef.current) return false;
        if (!checkInstance(out.instance_id)) return false;

        bumpReadWatermark();
        const decidedProposalId = approvalBinding.proposalId;
        const decidedGoalId = approvalBinding.goalId;
        const nextProposalStatus = decision === 'approve' ? 'approved' : 'rejected';

        if (decision === 'approve' && out.dispatched) {
          const approvedProposal: InteractionProposal = {
            ...approvalBinding.proposal,
            status: 'approved',
          };
          setDispatchedTrackers((prev) => ({
            ...prev,
            [decidedProposalId]: {
              goalId: decidedGoalId,
              proposalId: decidedProposalId,
              approvalId: out.approval?.approval_id,
              dispatched: true,
              proposal: approvedProposal,
            },
          }));
        } else {
          setDispatchedTrackers((prev) => {
            if (!(decidedProposalId in prev)) return prev;
            const copy = { ...prev };
            delete copy[decidedProposalId];
            return copy;
          });
        }

        const currentSnapshot = prevDataRef.current;
        if (currentSnapshot && currentSnapshot.goal_id === decidedGoalId) {
          const updatedSnapshot: InteractionGetOut = {
            ...currentSnapshot,
            proposals: (currentSnapshot.proposals ?? []).map((p) =>
              p.proposal_id === decidedProposalId ? { ...p, status: nextProposalStatus } : p,
            ),
          };
          patchLocalSnapshot(updatedSnapshot);
        }

        setApprovalBinding(null);
        setUncertainWrite(null);
        onNoticeRef.current(
          decision === 'approve'
            ? `已批准提案 ${decidedProposalId}${out.dispatched ? '，后台已受理派发，正在自动只读同步执行回执。' : '，收据已记录。'}`
            : `已拒绝提案 ${decidedProposalId}（两端均不可再批准）。`,
        );
        void fetchGoalInteraction({ silent: true });
        return true;
      } catch (err: unknown) {
        if (ctrl.signal.aborted || gen !== scopeGenRef.current) return false;
        if (isInteractionBackendChangedError(err) || isAuthExpiredError(err)) {
          markInstanceInvalidated();
          return false;
        }
        const msg = formatInteractionError(
          err,
          decision === 'approve' ? '批准受控动作失败。' : '拒绝受控动作失败。',
        );
        setApprovalError(msg);
        if (isInteractionUncertainError(err)) {
          setUncertainWrite({
            commandId,
            operation: decision,
            operationLabel: decision === 'approve' ? '批准动作提案' : '拒绝动作提案',
            goalId: approvalBinding.goalId,
            targetId: approvalBinding.proposalId,
            reason: `提交决定后连接中断或响应未确认（${msg}）。系统已禁止自动重发，请点击只读核对查验后台回执与提案状态。`,
          });
        } else {
          // 明确拒绝（如另一端已先处理、修订冲突、驱动变更等）：只读同步最新状态
          bumpReadWatermark();
          void fetchGoalInteraction({ silent: true });
        }
        return false;
      } finally {
        releaseCtrl(ctrl);
        endWrite();
        if (gen === scopeGenRef.current) setApprovalSubmitting(false);
      }
    },
    [
      approvalBinding,
      approvalSubmitting,
      availability.funcs.approve,
      availability.funcs.reject,
      beginWrite,
      bumpReadWatermark,
      checkInstance,
      client,
      createCtrl,
      data,
      endWrite,
      fetchGoalInteraction,
      liveGoal,
      markInstanceInvalidated,
      patchLocalSnapshot,
      releaseCtrl,
      sessionInstanceId,
      setDispatchedTrackers,
      uncertainWrite,
    ],
  );

  const requestStop = useCallback(
    async (proposalId?: string, reason = '用户在网页工作台请求停止'): Promise<boolean> => {
      if (!liveGoal || !availability.funcs.stop || stoppingTarget) {
        return false;
      }
      const key = proposalId || '__goal__';
      const commandId = nextCommandId('ix-stop');
      const gen = scopeGenRef.current;
      const ctrl = createCtrl();
      beginWrite();
      setStoppingTarget(key);
      setActionError('');
      try {
        const out = await stopInteraction(
          client,
          {
            command_id: commandId,
            expected_backend_instance_id: sessionInstanceId,
            expected_workspace_id: effectiveWorkspaceId,
            goal_id: liveGoal.id,
            proposal_id: proposalId,
            reason,
          },
          ctrl.signal,
        );
        if (ctrl.signal.aborted || gen !== scopeGenRef.current) return false;
        if (!checkInstance(out.instance_id)) return false;
        bumpReadWatermark();
        if (out.stop.canceled_proposals?.length) {
          const canceledSet = new Set(out.stop.canceled_proposals);
          setDispatchedTrackers((prev) => {
            let changed = false;
            const next: Record<string, DispatchedApprovalTracker> = {};
            for (const [id, tracker] of Object.entries(prev)) {
              if (canceledSet.has(id)) {
                changed = true;
              } else {
                next[id] = tracker;
              }
            }
            return changed ? next : prev;
          });
        }
        setLastStopResult(out.stop);
        const stateText = stopStateLabel(out.stop.stop_state);
        const detailParts: string[] = [];
        if (out.stop.canceled_proposals?.length) {
          detailParts.push(`已取消提案 ${out.stop.canceled_proposals.length} 项`);
        }
        if (out.stop.stopped_claims?.length) {
          detailParts.push(`已停止执行 ${out.stop.stopped_claims.length} 项`);
        }
        if (out.stop.pending_stop_claims?.length) {
          detailParts.push(`仍有 ${out.stop.pending_stop_claims.length} 项在途动作等待确认停止`);
        }
        onNoticeRef.current(
          `停止状态：${stateText}${detailParts.length ? `（${detailParts.join('，')}）` : ''}。`,
        );
        void fetchGoalInteraction({ silent: true });
        return true;
      } catch (err: unknown) {
        if (ctrl.signal.aborted || gen !== scopeGenRef.current) return false;
        if (isInteractionBackendChangedError(err) || isAuthExpiredError(err)) {
          markInstanceInvalidated();
          return false;
        }
        const msg = formatInteractionError(err, '请求停止受控动作失败。');
        setActionError(msg);
        if (isInteractionUncertainError(err)) {
          setUncertainWrite({
            commandId,
            operation: 'stop',
            operationLabel: '停止受控动作',
            goalId: liveGoal.id,
            targetId: proposalId,
            reason: `停止请求响应未确认（${msg}），请先只读查验在途状态，切勿误判已停止。`,
          });
        }
        return false;
      } finally {
        releaseCtrl(ctrl);
        endWrite();
        if (gen === scopeGenRef.current) setStoppingTarget(null);
      }
    },
    [
      availability.funcs.stop,
      beginWrite,
      bumpReadWatermark,
      checkInstance,
      client,
      createCtrl,
      effectiveWorkspaceId,
      endWrite,
      fetchGoalInteraction,
      liveGoal,
      markInstanceInvalidated,
      releaseCtrl,
      sessionInstanceId,
      setDispatchedTrackers,
      stoppingTarget,
    ],
  );

  const reconcileReceipt = useCallback(
    async (receipt: InteractionReceipt): Promise<boolean> => {
      if (!liveGoal || !availability.funcs.reconcile || reconcilingReceiptId) {
        return false;
      }
      if (receipt.goal_id !== liveGoal.id) {
        setReceiptError('回执不属于当前目标，已拒绝核对。');
        return false;
      }
      const commandId = nextCommandId('ix-reconcile');
      const gen = scopeGenRef.current;
      const ctrl = createCtrl();
      beginWrite();
      setReconcilingReceiptId(receipt.receipt_id);
      setReceiptError('');
      setActionError('');
      try {
        const out = await reconcileInteraction(
          client,
          {
            command_id: commandId,
            expected_backend_instance_id: sessionInstanceId,
            expected_workspace_id: effectiveWorkspaceId,
            goal_id: liveGoal.id,
            receipt_id: receipt.receipt_id,
          },
          ctrl.signal,
        );
        if (ctrl.signal.aborted || gen !== scopeGenRef.current) return false;
        if (!checkInstance(out.instance_id)) return false;
        bumpReadWatermark();
        setUncertainWrite(null);
        const currentSnapshot = prevDataRef.current;
        if (currentSnapshot && currentSnapshot.goal_id === liveGoal.id) {
          const nextReceipts = (currentSnapshot.receipts ?? []).map((r) =>
            r.receipt_id === out.receipt.receipt_id ? out.receipt : r,
          );
          patchLocalSnapshot({ ...currentSnapshot, receipts: nextReceipts });
        }
        onNoticeRef.current(
          `只读核对完成（未重放动作）：回执 ${out.receipt.receipt_id} 效果为「${effectStatusLabel(out.receipt.effect_status)}」。`,
        );
        void fetchGoalInteraction({ silent: true });
        return true;
      } catch (err: unknown) {
        if (ctrl.signal.aborted || gen !== scopeGenRef.current) return false;
        if (isInteractionBackendChangedError(err) || isAuthExpiredError(err)) {
          markInstanceInvalidated();
          return false;
        }
        const msg = formatInteractionError(err, '只读核对执行结果失败。');
        setReceiptError(msg);
        setActionError(msg);
        if (isInteractionUncertainError(err)) {
          setUncertainWrite({
            commandId,
            operation: 'reconcile',
            operationLabel: '只读核对回执',
            goalId: liveGoal.id,
            targetId: receipt.receipt_id,
            reason: `核对请求通信中断（${msg}），请先只读刷新回执状态。`,
          });
        }
        return false;
      } finally {
        releaseCtrl(ctrl);
        endWrite();
        if (gen === scopeGenRef.current) setReconcilingReceiptId(null);
      }
    },
    [
      availability.funcs.reconcile,
      beginWrite,
      bumpReadWatermark,
      checkInstance,
      client,
      createCtrl,
      effectiveWorkspaceId,
      endWrite,
      fetchGoalInteraction,
      liveGoal,
      markInstanceInvalidated,
      patchLocalSnapshot,
      reconcilingReceiptId,
      releaseCtrl,
      sessionInstanceId,
    ],
  );

  const loadEvidence = useCallback(
    async (evidenceId: string): Promise<void> => {
      if (!liveGoal || !availability.funcs.evidence || !evidenceId) return;
      const gen = scopeGenRef.current;
      const ctrl = createCtrl();
      setEvidenceLoadingById((prev) => ({ ...prev, [evidenceId]: true }));
      setEvidenceErrorById((prev) => {
        if (!(evidenceId in prev)) return prev;
        const copy = { ...prev };
        delete copy[evidenceId];
        return copy;
      });
      try {
        const out = await readInteractionEvidence(
          client,
          {
            goal_id: liveGoal.id,
            evidence_id: evidenceId,
            expected_workspace_id: effectiveWorkspaceId,
          },
          ctrl.signal,
        );
        if (ctrl.signal.aborted || gen !== scopeGenRef.current) return;
        if (!checkInstance(out.instance_id)) return;
        if (out.evidence.goal_id && out.evidence.goal_id !== liveGoal.id) {
          setEvidenceErrorById((prev) => ({
            ...prev,
            [evidenceId]: '证据归属目标与当前目标不一致，已拒绝展示。',
          }));
          return;
        }
        setEvidenceById((prev) => ({ ...prev, [evidenceId]: out }));
      } catch (err: unknown) {
        if (ctrl.signal.aborted || gen !== scopeGenRef.current) return;
        if (isInteractionBackendChangedError(err) || isAuthExpiredError(err)) {
          markInstanceInvalidated();
          return;
        }
        // 若权限已撤销，清除可能残余的旧缓存并如实展示错误
        setEvidenceById((prev) => {
          if (!(evidenceId in prev)) return prev;
          const copy = { ...prev };
          delete copy[evidenceId];
          return copy;
        });
        setEvidenceErrorById((prev) => ({
          ...prev,
          [evidenceId]: formatInteractionError(err, '无法读取受保护证据内容。'),
        }));
      } finally {
        releaseCtrl(ctrl);
        if (gen === scopeGenRef.current) {
          setEvidenceLoadingById((prev) => ({ ...prev, [evidenceId]: false }));
        }
      }
    },
    [
      availability.funcs.evidence,
      checkInstance,
      client,
      createCtrl,
      effectiveWorkspaceId,
      liveGoal,
      markInstanceInvalidated,
      releaseCtrl,
    ],
  );

  return {
    data,
    loading,
    loadError,
    actionError,
    availability,
    grants,
    activeGrants,
    inactiveGrants,
    grantEvaluationsById,
    proposals,
    pendingProposals,
    awaitingReceiptProposals,
    receipts,
    activeOrReconcilableReceipts,
    auditEvents,
    deliveryVerifications,
    boundTargets,
    safeControls,
    lastStopResult,
    uncertainWrite,
    verifyingUncertain,
    anyDialogOpen,
    // 审批状态
    approvalBinding,
    approvalOpen: approvalBinding !== null,
    approvalValidation,
    approvalSubmitting,
    approvalError,
    openApprovalDialog,
    closeApprovalDialog,
    submitProposalDecision,
    // 授权与撤权状态
    grantDialogOpen,
    grantDefaultDriverId,
    grantPreset,
    grantSubmitting,
    grantError,
    prepareDeliveryGrant,
    openGrantDialog,
    closeGrantDialog,
    submitGrant,
    revokeTarget,
    revokeOpen: revokeTarget !== null,
    revokeSubmitting,
    revokeError,
    openRevokeDialog,
    closeRevokeDialog,
    submitRevoke,
    // 结构化提案状态
    proposeDialogOpen,
    proposeDefaultDriverId,
    proposePreset,
    proposeSubmitting,
    proposeError,
    prepareDeliveryPropose,
    openProposeDialog,
    closeProposeDialog,
    submitPropose,
    // 回执与私有证据状态
    selectedReceipt,
    receiptOpen: selectedReceipt !== null,
    reconcilingReceiptId,
    receiptError,
    openReceiptDialog,
    closeReceiptDialog,
    reconcileReceipt,
    evidenceById,
    evidenceLoadingById,
    evidenceErrorById,
    loadEvidence,
    // 停止与同步
    stoppingTarget,
    requestStop,
    refresh: () => fetchGoalInteraction(),
    verifyReadOnlyAfterUncertain,
    dismissUncertainWrite,
    resetOnScopeOrLogout,
  };
}

export type InteractionController = ReturnType<typeof useInteractionController>;
