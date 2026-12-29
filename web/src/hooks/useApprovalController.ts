import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState } from 'react';
import { nextCommandId, type TedaWebClient } from '../api/client';
import type { BoardGoal, BoardTaskApprovalRef, TaskDetailOut, TaskEventOut } from '../api/types';
import {
  type ApprovalBinding,
  type ApprovalLiveValidation,
  type ApprovalOptionId,
  APPROVAL_CHECKING_REASON,
  approvalBindingRef,
  createApprovalBinding,
  findMatchingPermission,
  extractRejectionReasons,
  formatProblemNotice,
  isBackendChangedError,
  isDefinitiveRejectionError,
  isLaggingTaskDetail,
  isTaskTerminalStage,
  isUncertainCommandError,
  mergeTaskEventsInOrder,
  taskStageLabel,
  type UncertainApprovalCommand,
  validateApprovalBindingAgainstLive,
} from '../t55/pendingUtils';
import type { LiveReadOnlyCheckResult } from './useTaskLiveSync';
import { matchesTaskScope } from './workbenchTaskScope';

export interface UseApprovalControllerOptions {
  client: TedaWebClient;
  sessionInstanceId: string;
  canTasksGet: boolean;
  canTasksEvents?: boolean;
  canTasksRespond: boolean;
  liveGoal: BoardGoal | null;
  liveTaskDetail: TaskDetailOut | null;
  canReadTask: (taskId: string) => boolean;
  onTaskDetailUpdate: (detail: TaskDetailOut) => void;
  onReadOnlySync: (options?: { forceTaskGet?: boolean; forceBoardGet?: boolean }) => Promise<LiveReadOnlyCheckResult>;
  onNotice: (message: string) => void;
  onInstanceMismatch: (observedInstanceId: string) => void;
}

function approvalKey(taskId: string, run: string, grantEpoch: number, permissionRef: string): string {
  return `${taskId}\u0000${run}\u0000${grantEpoch}\u0000${permissionRef}`;
}

export function useApprovalController({
  client,
  sessionInstanceId,
  canTasksGet,
  canTasksEvents = false,
  canTasksRespond,
  liveGoal,
  liveTaskDetail,
  canReadTask,
  onTaskDetailUpdate,
  onReadOnlySync,
  onNotice,
  onInstanceMismatch,
}: UseApprovalControllerOptions) {
  const [open, setOpen] = useState(false);
  const [binding, setBinding] = useState<ApprovalBinding | null>(null);
  const [boundTaskDetail, setBoundTaskDetail] = useState<TaskDetailOut | null>(null);
  const [boundTaskEvents, setBoundTaskEvents] = useState<TaskEventOut[]>([]);
  const [submitting, setSubmitting] = useState(false);
  const [verifying, setVerifying] = useState(false);
  const [errorMessage, setErrorMessage] = useState('');
  const [uncertainByItem, setUncertainByItem] = useState<Record<string, UncertainApprovalCommand>>({});

  const submitCtrlRef = useRef<AbortController | null>(null);
  const detailCtrlRef = useRef<AbortController | null>(null);
  const inFlightMetaRef = useRef<{
    key: string;
    commandId: string;
    optionId: ApprovalOptionId;
    optionLabel: string;
    binding: ApprovalBinding;
  } | null>(null);
  const openSessionGenRef = useRef(0);
  const canReadTaskRef = useRef(canReadTask);
  useLayoutEffect(() => {
    canReadTaskRef.current = canReadTask;
  }, [canReadTask]);

  const currentItemKey = binding
    ? approvalKey(binding.taskId, binding.run, binding.grantEpoch, binding.permissionRef)
    : '';
  const currentUncertain = currentItemKey ? (uncertainByItem[currentItemKey] ?? null) : null;

  // 严格只采用属于 binding.taskId 且不落后于 binding 修订的最新非滞后任务详情，绝不混入右侧聚焦的其他任务详情
  const effectiveLiveTask: TaskDetailOut | null = useMemo(() => {
    if (!binding || !canReadTask(binding.taskId)) return null;
    const isFreshMatch = (d: TaskDetailOut | null): d is TaskDetailOut =>
      Boolean(
        d &&
          d.task_id === binding.taskId &&
          (binding.taskRevision === 0 || d.revision === 0 || d.revision >= binding.taskRevision),
      );
    const liveMatches = isFreshMatch(liveTaskDetail) ? liveTaskDetail : null;
    const boundMatches = isFreshMatch(boundTaskDetail) ? boundTaskDetail : null;
    if (liveMatches && boundMatches) {
      return isLaggingTaskDetail(boundMatches, liveMatches) ? boundMatches : liveMatches;
    }
    return liveMatches ?? boundMatches;
  }, [binding, liveTaskDetail, boundTaskDetail, canReadTask]);

  const liveCheck: ApprovalLiveValidation = useMemo(() => {
    if (!binding) {
      return { state: 'handled', reason: '当前没有选中的待审批项。' };
    }
    if (!canReadTask(binding.taskId)) {
      return { state: 'stale', reason: '审批所属任务已不在当前目标范围。' };
    }
    return validateApprovalBindingAgainstLive(binding, sessionInstanceId, liveGoal, effectiveLiveTask);
  }, [binding, canReadTask, sessionInstanceId, liveGoal, effectiveLiveTask]);

  const liveValidation: ApprovalLiveValidation =
    liveCheck.state === 'active' && canTasksGet && !binding?.detailLoaded
      ? { state: 'checking', reason: APPROVAL_CHECKING_REASON }
      : liveCheck;

  // 打开的确认框可能最先只能取得看板引用。任务轮询随后读到同一许可时补齐范围，
  // 沿用原目标、运行与修订，不自动选中或提交任何决定。
  useEffect(() => {
    if (!open || !binding || binding.detailLoaded || liveCheck.state !== 'active' || !effectiveLiveTask || !liveGoal) {
      return;
    }
    const upgraded = createApprovalBinding(
      sessionInstanceId, liveGoal, approvalBindingRef(binding), effectiveLiveTask, binding.taskId,
    );
    if (upgraded?.detailLoaded) {
      setBinding(upgraded);
    }
  }, [open, binding, liveCheck.state, effectiveLiveTask, liveGoal, sessionInstanceId]);

  const clearUncertainForKey = useCallback((key: string) => {
    setUncertainByItem((prev) => {
      if (!(key in prev)) return prev;
      const copy = { ...prev };
      delete copy[key];
      return copy;
    });
  }, []);

  const resetOnScopeOrLogout = useCallback(() => {
    openSessionGenRef.current += 1;
    detailCtrlRef.current?.abort();
    detailCtrlRef.current = null;
    if (submitCtrlRef.current && inFlightMetaRef.current) {
      const meta = inFlightMetaRef.current;
      submitCtrlRef.current.abort();
      submitCtrlRef.current = null;
      inFlightMetaRef.current = null;
      setUncertainByItem((prev) => ({
        ...prev,
        [meta.key]: {
          commandId: meta.commandId,
          optionId: meta.optionId,
          optionLabel: meta.optionLabel,
          binding: meta.binding,
          reason: '切换目标或中止请求导致本机未收到审批回执，后台可能已处理，请先只读核对最新状态。',
        },
      }));
    }
    setSubmitting(false);
    setVerifying(false);
    setOpen(false);
    setBinding(null);
    setBoundTaskDetail(null);
    setBoundTaskEvents([]);
    setErrorMessage('');
  }, []);

  useEffect(() => {
    return () => {
      detailCtrlRef.current?.abort();
      submitCtrlRef.current?.abort();
    };
  }, []);

  // 已被终端或其他端处理后及时收起审批弹窗并说明最新状态
  useEffect(() => {
    if (!open || !binding || submitting || currentUncertain) {
      return;
    }
    if (liveValidation.state === 'handled') {
      setOpen(false);
      setBinding(null);
      setBoundTaskDetail(null);
      setBoundTaskEvents([]);
      setErrorMessage('');
      onNotice(`审批弹窗已自动收起：${liveValidation.reason}`);
    }
  }, [open, binding, submitting, currentUncertain, liveValidation, onNotice]);

  // 当最新任务详情中该待审批项已消失时，自动清理对应 item 的过期 uncertain 标记
  useEffect(() => {
    const snapshots = [liveTaskDetail, boundTaskDetail].filter(
      (item): item is TaskDetailOut => Boolean(item),
    );
    if (snapshots.length === 0) return;
    setUncertainByItem((prev) => {
      const entries = Object.entries(prev);
      if (entries.length === 0) return prev;
      let changed = false;
      const next: Record<string, UncertainApprovalCommand> = {};
      for (const [k, item] of entries) {
        const authoritative = snapshots.some((s) =>
          s.task_id === item.binding.taskId &&
          s.instance_id === item.binding.instanceId &&
          ((item.binding.taskRevision > 0 && s.revision > item.binding.taskRevision) ||
            (s.revision >= item.binding.taskRevision && isTaskTerminalStage(s.stage))) &&
          !findMatchingPermission(s, approvalBindingRef(item.binding)),
        );
        if (authoritative) {
          changed = true;
          continue;
        }
        next[k] = item;
      }
      return changed ? next : prev;
    });
  }, [liveTaskDetail, boundTaskDetail]);

  const openApproval = useCallback(
    (
      goal: BoardGoal,
      approvalRef: BoardTaskApprovalRef,
      taskDetail: TaskDetailOut | null,
      explicitTaskId?: string,
    ) => {
      const initialBinding = createApprovalBinding(
        sessionInstanceId,
        goal,
        approvalRef,
        taskDetail,
        explicitTaskId,
      );
      if (!initialBinding || !canReadTaskRef.current(initialBinding.taskId)) {
        onNotice('未找到可核对的待审批权限引用，请刷新任务状态后重试。');
        return;
      }

      openSessionGenRef.current += 1;
      const openGen = openSessionGenRef.current;
      detailCtrlRef.current?.abort();
      detailCtrlRef.current = null;

      const matchedInitialDetail =
        taskDetail &&
        matchesTaskScope(taskDetail, initialBinding.taskId, sessionInstanceId, initialBinding.goalId) &&
        (initialBinding.taskRevision === 0 ||
          taskDetail.revision === 0 ||
          taskDetail.revision >= initialBinding.taskRevision)
          ? taskDetail
          : null;

      setBinding(initialBinding);
      setBoundTaskDetail(matchedInitialDetail);
      setBoundTaskEvents([]);
      setErrorMessage('');
      setOpen(true);

      const needFetchDetail = !initialBinding.detailLoaded && canTasksGet;
      const needFetchEvents =
        canTasksEvents && (!liveTaskDetail || liveTaskDetail.task_id !== initialBinding.taskId);

      // 严格串行只读补齐审批所属真实任务的完整范围与事件，绝不混用其他焦点任务详情
      if (needFetchDetail || needFetchEvents) {
        const ctrl = new AbortController();
        detailCtrlRef.current = ctrl;
        void (async () => {
          try {
            if (needFetchDetail) {
              const detail = await client.getTask(initialBinding.taskId, ctrl.signal);
              if (ctrl.signal.aborted || openGen !== openSessionGenRef.current) return;
              if (detail.instance_id && sessionInstanceId && detail.instance_id !== sessionInstanceId) {
                onInstanceMismatch(detail.instance_id);
                return;
              }
              if (!canReadTaskRef.current(initialBinding.taskId)) return;
              if (detail.task_id !== initialBinding.taskId) return;
              if (!matchesTaskScope(detail, initialBinding.taskId, sessionInstanceId, initialBinding.goalId)) {
                onTaskDetailUpdate(detail);
                setErrorMessage('审批详情与当前目标归属不一致。');
                return;
              }
              if (!isLaggingTaskDetail(matchedInitialDetail, detail)) {
                setBoundTaskDetail(detail);
                onTaskDetailUpdate(detail);
              }
              const upgraded = createApprovalBinding(
                sessionInstanceId,
                goal,
                approvalRef,
                detail,
                initialBinding.taskId,
              );
              if (
                upgraded &&
                upgraded.detailLoaded &&
                (initialBinding.taskRevision === 0 || detail.revision === initialBinding.taskRevision)
              ) {
                setBinding(upgraded);
              } else if (
                !upgraded?.detailLoaded ||
                (initialBinding.taskRevision > 0 && detail.revision !== initialBinding.taskRevision)
              ) {
                // 真实任务已变更或已处理时顺便只读同步看板，避免旧引用继续停留
                void onReadOnlySync({ forceTaskGet: false, forceBoardGet: true });
              }
            }

            if (needFetchEvents && !ctrl.signal.aborted && openGen === openSessionGenRef.current &&
              canReadTaskRef.current(initialBinding.taskId)) {
              const evRes = await client.getTaskEvents(
                { task_id: initialBinding.taskId, after_seq: 0, limit: 50 },
                ctrl.signal,
              );
              if (ctrl.signal.aborted || openGen !== openSessionGenRef.current ||
                !canReadTaskRef.current(initialBinding.taskId)) return;
              if (evRes.instance_id && sessionInstanceId && evRes.instance_id !== sessionInstanceId) {
                onInstanceMismatch(evRes.instance_id);
                return;
              }
              if (!evRes.task_id || evRes.task_id === initialBinding.taskId) {
                setBoundTaskEvents(mergeTaskEventsInOrder([], evRes.events ?? []));
              }
            }
          } catch {
            // 保留已展示的基础引用，不伪造字段
          } finally {
            if (detailCtrlRef.current === ctrl) {
              detailCtrlRef.current = null;
            }
          }
        })();
      }
    },
    [
      canTasksEvents,
      canTasksGet,
      client,
      liveTaskDetail,
      onInstanceMismatch,
      onNotice,
      onReadOnlySync,
      onTaskDetailUpdate,
      sessionInstanceId,
    ],
  );

  const closeApproval = useCallback(() => {
    openSessionGenRef.current += 1;
    detailCtrlRef.current?.abort();
    detailCtrlRef.current = null;

    if (submitting && submitCtrlRef.current && inFlightMetaRef.current) {
      const meta = inFlightMetaRef.current;
      submitCtrlRef.current.abort();
      submitCtrlRef.current = null;
      inFlightMetaRef.current = null;
      setSubmitting(false);
      setUncertainByItem((prev) => ({
        ...prev,
        [meta.key]: {
          commandId: meta.commandId,
          optionId: meta.optionId,
          optionLabel: meta.optionLabel,
          binding: meta.binding,
          reason: '本机已停止等待审批回执（后台可能已处理，不代表已取消或已拒绝），请只读核对最新状态。',
        },
      }));
      onNotice(
        `已停止本机等待审批回执（命令 ${meta.commandId}），不代表已取消或已拒绝，请重新打开并只读核对。`,
      );
    }

    setOpen(false);
    setErrorMessage('');
  }, [onNotice, submitting]);

  const executeRespond = useCallback(
    async (
      targetBinding: ApprovalBinding,
      optionId: ApprovalOptionId,
      frozenCommandId?: string,
    ) => {
      if (!canReadTaskRef.current(targetBinding.taskId)) {
        setErrorMessage('审批所属任务已不在当前目标范围。');
        return;
      }
      if (!canTasksRespond) {
        setErrorMessage('当前网页会话未开放审批提交接口（ui.tasks.respond）。');
        return;
      }
      if (canTasksGet && !targetBinding.detailLoaded) {
        setErrorMessage(APPROVAL_CHECKING_REASON);
        return;
      }
      const optMeta = targetBinding.displayedOptions.find((o) => o.id === optionId);
      if (!optMeta) {
        setErrorMessage('所选决定不在当前已展示的合法选项范围内，已拒绝提交。');
        return;
      }

      const check = validateApprovalBindingAgainstLive(
        targetBinding,
        sessionInstanceId,
        liveGoal,
        effectiveLiveTask,
      );
      if (check.state !== 'active') {
        setErrorMessage(check.reason);
        return;
      }

      const itemKey = approvalKey(
        targetBinding.taskId,
        targetBinding.run,
        targetBinding.grantEpoch,
        targetBinding.permissionRef,
      );
      const commandId = frozenCommandId || nextCommandId('perm');
      const ctrl = new AbortController();
      submitCtrlRef.current = ctrl;
      inFlightMetaRef.current = {
        key: itemKey,
        commandId,
        optionId,
        optionLabel: optMeta.label,
        binding: targetBinding,
      };
      setSubmitting(true);
      setErrorMessage('');

      try {
        const out = await client.respondTaskPermission(
          {
            command_id: commandId,
            task_id: targetBinding.taskId,
            run: targetBinding.run,
            grant_epoch: targetBinding.grantEpoch,
            permission_ref: targetBinding.permissionRef,
            option_id: optionId,
            expected_revision: targetBinding.taskRevision,
            expected_backend_instance_id: targetBinding.instanceId,
          },
          ctrl.signal,
        );
        if (ctrl.signal.aborted) return;

        if (out.instance_id && targetBinding.instanceId && out.instance_id !== targetBinding.instanceId) {
          onInstanceMismatch(out.instance_id);
          return;
        }

        clearUncertainForKey(itemKey);
        setBoundTaskDetail(out);
        onTaskDetailUpdate(out);
        setOpen(false);
        setBinding(null);
        setBoundTaskEvents([]);
        setErrorMessage('');

        const reasons = extractRejectionReasons(out, liveGoal);
        const reasonSuffix =
          optionId === 'reject' && reasons.length > 0 ? `（拒绝理由：${reasons[0]}）` : '';
        onNotice(
          `已提交「${optMeta.label}」（命令 ${commandId}），当前任务阶段：${taskStageLabel(out.stage)}${reasonSuffix}`,
        );

        // 只读刷新看板与事件，确保目标列表状态同步收起“待审批”标签
        void onReadOnlySync({ forceTaskGet: false, forceBoardGet: true });
      } catch (err: unknown) {
        if (ctrl.signal.aborted) return;

        if (isBackendChangedError(err)) {
          setOpen(false);
          setBinding(null);
          setBoundTaskDetail(null);
          setBoundTaskEvents([]);
          return;
        }

        const msg = formatProblemNotice(err, '审批提交失败。');
        if (isDefinitiveRejectionError(err)) {
          clearUncertainForKey(itemKey);
          setErrorMessage(msg);
          // 明确拒绝后触发纯只读刷新；若右侧聚焦在其它任务，串行补查审批所属真实任务最新状态
          void onReadOnlySync({ forceTaskGet: true, forceBoardGet: true }).then((syncRes) => {
            if (
              syncRes.instanceMismatch ||
              !canReadTaskRef.current(targetBinding.taskId) ||
              !canTasksGet ||
              syncRes.taskDetail?.task_id === targetBinding.taskId
            ) {
              return;
            }
            const syncGen = openSessionGenRef.current;
            return client
              .getTask(targetBinding.taskId)
              .then((detail) => {
                if (syncGen !== openSessionGenRef.current) return;
                if (detail.instance_id && sessionInstanceId && detail.instance_id !== sessionInstanceId) {
                  onInstanceMismatch(detail.instance_id);
                  return;
                }
                if (!canReadTaskRef.current(targetBinding.taskId) || detail.task_id !== targetBinding.taskId) return;
                onTaskDetailUpdate(detail);
                if (matchesTaskScope(detail, targetBinding.taskId, sessionInstanceId, targetBinding.goalId)) {
                  setBoundTaskDetail(detail);
                }
              })
              .catch(() => {
                // 保持已展示的真实拒绝理由
              });
          });
        } else if (isUncertainCommandError(err)) {
          setUncertainByItem((prev) => ({
            ...prev,
            [itemKey]: {
              commandId,
              optionId,
              optionLabel: optMeta.label,
              binding: targetBinding,
              reason: `${msg}（后台是否已生效未知，禁止自动重发，请先只读核对最新状态。）`,
            },
          }));
          setErrorMessage('');
        } else {
          setErrorMessage(msg);
        }
      } finally {
        if (submitCtrlRef.current === ctrl) {
          submitCtrlRef.current = null;
        }
        if (inFlightMetaRef.current?.commandId === commandId) {
          inFlightMetaRef.current = null;
        }
        setSubmitting(false);
      }
    },
    [
      canTasksGet,
      canTasksRespond,
      clearUncertainForKey,
      client,
      effectiveLiveTask,
      liveGoal,
      onInstanceMismatch,
      onNotice,
      onReadOnlySync,
      onTaskDetailUpdate,
      sessionInstanceId,
    ],
  );

  const submitDecision = useCallback(
    (optionId: ApprovalOptionId) => {
      if (!binding || submitting || currentUncertain) {
        return;
      }
      void executeRespond(binding, optionId);
    },
    [binding, currentUncertain, executeRespond, submitting],
  );

  // 结果未知时只读查验最新任务与看板状态，绝不发任何写入请求
  const verifyUncertainReadOnly = useCallback(async () => {
    if (!binding || !currentUncertain || verifying || !canReadTaskRef.current(binding.taskId)) {
      return;
    }
    const itemKey = approvalKey(
      binding.taskId,
      binding.run,
      binding.grantEpoch,
      binding.permissionRef,
    );
    const verifyGen = openSessionGenRef.current;
    setVerifying(true);
    setErrorMessage('');
    try {
      const res = await onReadOnlySync({ forceTaskGet: true, forceBoardGet: true });
      if (verifyGen !== openSessionGenRef.current) {
        return;
      }
      if (res.instanceMismatch) {
        setOpen(false);
        setBinding(null);
        setBoundTaskDetail(null);
        setBoundTaskEvents([]);
        return;
      }
      const nextGoal =
        res.board?.goals.find((g) => g.id === binding.goalId) ?? liveGoal;

      let nextTask: TaskDetailOut | null =
        res.taskDetail && res.taskDetail.task_id === binding.taskId ? res.taskDetail : null;
      if (!canReadTaskRef.current(binding.taskId)) return;
      if (!nextTask && canTasksGet) {
        const fetched = await client.getTask(binding.taskId);
        if (verifyGen !== openSessionGenRef.current) {
          return;
        }
        if (fetched.instance_id && sessionInstanceId && fetched.instance_id !== sessionInstanceId) {
          onInstanceMismatch(fetched.instance_id);
          setOpen(false);
          setBinding(null);
          setBoundTaskDetail(null);
          setBoundTaskEvents([]);
          return;
        }
        if (!canReadTaskRef.current(binding.taskId) || fetched.task_id !== binding.taskId) return;
        onTaskDetailUpdate(fetched);
        if (!matchesTaskScope(fetched, binding.taskId, sessionInstanceId, binding.goalId)) {
          setErrorMessage('审批详情与当前目标归属不一致。');
          return;
        }
        nextTask = fetched;
        setBoundTaskDetail(fetched);
      }
      const check = validateApprovalBindingAgainstLive(
        binding,
        sessionInstanceId,
        nextGoal,
        nextTask,
      );

      if (check.state === 'handled') {
        clearUncertainForKey(itemKey);
        setOpen(false);
        setBinding(null);
        setBoundTaskDetail(null);
        setBoundTaskEvents([]);
        onNotice(`只读核对确认：${check.reason}`);
        return;
      }

      if (check.state === 'active' && findMatchingPermission(nextTask, approvalBindingRef(binding))) {
        setUncertainByItem((prev) => {
          const cur = prev[itemKey];
          if (!cur) return prev;
          return {
            ...prev,
            [itemKey]: {
              ...cur,
              verifiedAt: new Date().toISOString(),
              verifiedStillPending: true,
              verifiedSummary: `后台仍等待该审批且修订未变（任务 r${nextTask?.revision ?? binding.taskRevision}），未自动重发；如需继续可显式按原命令编号核对提交。`,
            },
          };
        });
        return;
      }

      setUncertainByItem((prev) => {
        const cur = prev[itemKey];
        if (!cur) return prev;
        return {
          ...prev,
          [itemKey]: {
            ...cur,
            verifiedAt: new Date().toISOString(),
            verifiedStillPending: false,
            verifiedSummary: check.state === 'checking' || !check.reason
              ? '只读核对尚未证实后台仍等待本次审批，原命令保持冻结。'
              : check.reason,
          },
        };
      });
    } catch (err: unknown) {
      setErrorMessage(formatProblemNotice(err, '只读查验失败，请稍后重试。'));
    } finally {
      setVerifying(false);
    }
  }, [
    binding,
    canTasksGet,
    clearUncertainForKey,
    client,
    currentUncertain,
    liveGoal,
    onInstanceMismatch,
    onNotice,
    onReadOnlySync,
    onTaskDetailUpdate,
    sessionInstanceId,
    verifying,
  ]);

  const retryUncertainSameCommand = useCallback(() => {
    if (!binding || !currentUncertain || !currentUncertain.verifiedStillPending || submitting || verifying) {
      return;
    }
    void executeRespond(currentUncertain.binding, currentUncertain.optionId, currentUncertain.commandId);
  }, [binding, currentUncertain, executeRespond, submitting, verifying]);

  return {
    open,
    binding,
    boundTaskDetail: effectiveLiveTask,
    boundTaskEvents: binding && canReadTask(binding.taskId) ? boundTaskEvents : [],
    liveValidation,
    submitting,
    verifying,
    errorMessage,
    uncertain: currentUncertain,
    openApproval,
    closeApproval,
    submitDecision,
    verifyUncertainReadOnly,
    retryUncertainSameCommand,
    resetOnScopeOrLogout,
  };
}
