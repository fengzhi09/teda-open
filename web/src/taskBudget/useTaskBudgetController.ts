import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState, type MutableRefObject } from 'react';
import { nextCommandId, type TedaWebClient, normalizeProblemCode, WebAPIError } from '../api/client';
import type { CapabilitiesOut, TaskDetailOut } from '../api/types';
import { isBackendChangedError, isUncertainCommandError, isTaskTerminalStage } from '../t55/pendingUtils';
import {
  checkTaskBudget,
  getTaskBudget,
  getTaskBudgetPrefs,
  resolveTaskBudgetAlert,
  setTaskBudgetPrefs,
  updateTaskBudgetPolicy,
} from './taskBudgetApi';
import {
  buildAlertKey,
  extractAlertBinding,
  isUserTypingInInput,
  resolveTaskBudgetAvailability,
  prefsSummary,
} from './taskBudgetUtils';
import type {
  TaskBudgetAction,
  TaskBudgetAlertBinding,
  TaskBudgetGetOut,
  TaskBudgetPolicy,
  TaskBudgetPrefs,
  TaskBudgetPrefsOut,
  TaskBudgetScope,
  TaskDetailWithBudgetOut,
  UncertainTaskBudgetCommand,
} from './types';

export type TaskBudgetDialogKind = 'alert' | 'detail' | 'prefs' | 'policy';

export interface UseTaskBudgetControllerOptions {
  client: TedaWebClient;
  sessionInstanceId: string;
  capabilities: CapabilitiesOut | null;
  /** 目标作用域键：切换目标即丢弃旧告警与旧快照 */
  scopeKey: string;
  activeTaskId: string | null;
  taskDetail: TaskDetailOut | null;
  workspaceId: string;
  workspaceRef: string;
  goalId: string;
  pollIntervalMs?: number;
  /** 其他必须保留焦点的对话框（待答、审批、任务确认、受控动作审批）是否已打开 */
  otherBlockingDialogOpen: boolean;
  /** 其他对话框（含队列编辑）的实时打开状态，自动弹出前读取 */
  otherDialogOpenRef?: MutableRefObject<boolean>;
  /** 自动弹出提醒前让宿主先收起互斥对话框 */
  onBeforeAutoOpenRef?: MutableRefObject<((kind: TaskBudgetDialogKind) => void) | null>;
  onTaskDetailUpdate: (detail: TaskDetailOut) => void;
  onNotice: (message: string) => void;
  onInstanceMismatch: (observedInstanceId: string) => void;
}

export interface TaskBudgetController {
  availability: ReturnType<typeof resolveTaskBudgetAvailability>;
  snapshot: TaskBudgetGetOut | null;
  loading: boolean;
  error: string;
  binding: TaskBudgetAlertBinding | null;
  dialog: TaskBudgetDialogKind | null;
  submitting: boolean;
  errorMessage: string;
  uncertain: UncertainTaskBudgetCommand | null;
  prefsOut: TaskBudgetPrefsOut | null;
  prefsLoading: boolean;
  openAlert: () => void;
  openDetail: () => void;
  openPrefs: () => void;
  openPolicy: () => void;
  closeDialog: () => void;
  refresh: () => Promise<TaskBudgetGetOut | null>;
  checkNow: () => Promise<void>;
  reconcile: () => Promise<void>;
  submitAlertAction: (action: TaskBudgetAction, policy?: TaskBudgetPolicy) => Promise<void>;
  submitPolicy: (scope: TaskBudgetScope, policy: TaskBudgetPolicy) => Promise<void>;
  savePrefs: (prefs: TaskBudgetPrefs) => Promise<void>;
  verifyUncertainReadOnly: () => Promise<void>;
  retryUncertainSameCommand: () => Promise<void>;
  dismissUncertain: () => void;
}

function formatBudgetError(err: unknown, fallback: string): string {
  if (err instanceof Error && err.message) return err.message;
  return fallback;
}

/**
 * 受管任务预算控制器（T69/T70/T71 网页侧）：
 * - 只走公共协议 ui.task_budget.*（同源、CSRF、实例冻结），不读盘、不伪造功能；
 * - 串行只读轮询当前任务快照，待处理告警只按 ID + Run + GrantEpoch + PolicyRevision 绑定；
 * - 自动弹出提醒前核对：其他待答/审批/草稿焦点对话框未打开、用户未正在输入；否则仅保留横幅；
 * - 关闭/跳过提醒绝不提交决定；同一告警键只主动弹出一次，避免轮询重复提醒；
 * - 切换实例、目标或任务时丢弃旧告警；写入不确定时按原 command_id 核对或重放，绝不换编号重发。
 */
export function useTaskBudgetController({
  client,
  sessionInstanceId,
  capabilities,
  scopeKey,
  activeTaskId,
  taskDetail,
  workspaceId,
  workspaceRef,
  goalId,
  pollIntervalMs = 1500,
  otherBlockingDialogOpen,
  otherDialogOpenRef,
  onBeforeAutoOpenRef,
  onTaskDetailUpdate,
  onNotice,
  onInstanceMismatch,
}: UseTaskBudgetControllerOptions): TaskBudgetController {
  const availability = useMemo(() => resolveTaskBudgetAvailability(capabilities), [capabilities]);

  const [snapshot, setSnapshot] = useState<TaskBudgetGetOut | null>(null);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState('');
  const [dialog, setDialog] = useState<TaskBudgetDialogKind | null>(null);
  const [submitting, setSubmitting] = useState(false);
  const [errorMessage, setErrorMessage] = useState('');
  const [uncertain, setUncertain] = useState<UncertainTaskBudgetCommand | null>(null);
  const [prefsOut, setPrefsOut] = useState<TaskBudgetPrefsOut | null>(null);
  const [prefsLoading, setPrefsLoading] = useState(false);

  const seenAlertKeysRef = useRef(new Set<string>());
  const otherBlockingRef = useRef(otherBlockingDialogOpen);
  const writeCtrlRef = useRef<AbortController | null>(null);
  const scopeGenRef = useRef(0);

  useEffect(() => {
    otherBlockingRef.current = otherBlockingDialogOpen;
  }, [otherBlockingDialogOpen]);

  const taskDetailWithBudget = taskDetail as TaskDetailWithBudgetOut | null;

  const binding = useMemo(() => {
    if (!activeTaskId) return null;
    return extractAlertBinding({
      instanceId: sessionInstanceId,
      workspaceId,
      workspaceRef: workspaceRef || taskDetailWithBudget?.workspace_ref || '',
      goalId,
      taskId: activeTaskId,
      snapshot,
      taskDetail: taskDetailWithBudget,
    });
  }, [activeTaskId, goalId, sessionInstanceId, snapshot, taskDetailWithBudget, workspaceId, workspaceRef]);

  // 切换实例 / 目标 / 任务：中止在途请求，丢弃旧快照、旧告警与未决写入记录
  useLayoutEffect(() => {
    scopeGenRef.current += 1;
    writeCtrlRef.current?.abort();
    writeCtrlRef.current = null;
    setSnapshot(null);
    setError('');
    setErrorMessage('');
    setUncertain(null);
    setDialog(null);
    setLoading(false);
    setSubmitting(false);
  }, [sessionInstanceId, scopeKey, activeTaskId]);

  const applySnapshot = useCallback((out: TaskBudgetGetOut) => {
    if (out.instance_id && out.instance_id !== sessionInstanceId) {
      onInstanceMismatch(out.instance_id);
      return;
    }
    if (!out.task_id || !activeTaskId || out.task_id !== activeTaskId) {
      return;
    }
    if (goalId && out.refs?.goal_id && out.refs.goal_id !== goalId) {
      setSnapshot(null);
      setError('预算回执与当前目标归属不一致。');
      return;
    }
    setSnapshot(out);
    setError('');
  }, [activeTaskId, goalId, onInstanceMismatch, sessionInstanceId]);

  const taskStage = taskDetail?.stage ?? snapshot?.stage ?? '';
  const taskTerminal =
    isTaskTerminalStage(taskDetail?.stage ?? snapshot?.stage ?? '') &&
    !snapshot?.budget?.pending_alert;
  const hasPendingAlert = Boolean(binding);
  const shouldRead = Boolean(activeTaskId && availability.get && (!snapshot || !taskTerminal || hasPendingAlert));

  // 串行只读轮询：仅在任务仍活跃或存在待处理提醒时继续，绝不重叠请求，不触发模型调用
  useEffect(() => {
    if (!shouldRead) return;
    const gen = scopeGenRef.current;
    let cancelled = false;
    let timer: number | undefined;
    let ctrl: AbortController | null = null;

    const schedule = () => {
      if (cancelled) return;
      timer = window.setTimeout(() => void run(), pollIntervalMs);
    };

    const run = async () => {
      if (cancelled) return;
      ctrl = new AbortController();
      setLoading(true);
      try {
        const out = await getTaskBudget(
          client,
          {
            task_id: activeTaskId!,
            expected_workspace_id: workspaceId || undefined,
            expected_workspace_ref: workspaceRef || taskDetailWithBudget?.workspace_ref || undefined,
            expected_goal_id: goalId || undefined,
          },
          ctrl.signal,
        );
        if (cancelled || gen !== scopeGenRef.current) return;
        applySnapshot(out);
        const stillActive = !isTaskTerminalStage(out.stage ?? taskStage) || Boolean(out.budget?.pending_alert);
        if (stillActive) schedule();
      } catch (err: unknown) {
        if (cancelled || ctrl.signal.aborted || gen !== scopeGenRef.current) return;
        if (isBackendChangedError(err)) {
          onInstanceMismatch('');
          return;
        }
        setError(formatBudgetError(err, '读取任务预算失败。'));
        schedule();
      } finally {
        if (!cancelled) setLoading(false);
      }
    };

    void run();

    return () => {
      cancelled = true;
      if (timer !== undefined) window.clearTimeout(timer);
      ctrl?.abort();
    };
  }, [
    activeTaskId,
    applySnapshot,
    availability.get,
    client,
    goalId,
    onInstanceMismatch,
    pollIntervalMs,
    shouldRead,
    taskStage,
    workspaceId,
    workspaceRef,
  ]);

  // 待处理告警：同一键只主动弹出一次；其他对话框打开或用户正在输入时仅保留横幅
  useEffect(() => {
    if (!binding) return;
    const key = buildAlertKey(binding.instanceId, binding.taskId, binding.alert);
    if (seenAlertKeysRef.current.has(key)) return;
    seenAlertKeysRef.current.add(key);
    if (otherBlockingRef.current || otherDialogOpenRef?.current || isUserTypingInInput()) {
      return;
    }
    onBeforeAutoOpenRef?.current?.('alert');
    setDialog('alert');
  }, [binding, onBeforeAutoOpenRef, otherDialogOpenRef]);

  // 告警已在任一端处理：关闭提醒弹窗并提示，不再重复弹出
  useEffect(() => {
    if (dialog === 'alert' && !binding) {
      setDialog(null);
      setErrorMessage('');
      onNotice('该预算提醒已处理或已过期，已按最新任务状态刷新。');
    }
  }, [binding, dialog, onNotice]);

  const refresh = useCallback(async (): Promise<TaskBudgetGetOut | null> => {
    if (!activeTaskId || !availability.get) return null;
    try {
      const out = await getTaskBudget(client, {
        task_id: activeTaskId,
        expected_workspace_id: workspaceId || undefined,
        expected_workspace_ref: workspaceRef || taskDetailWithBudget?.workspace_ref || undefined,
        expected_goal_id: goalId || undefined,
      });
      applySnapshot(out);
      return out;
    } catch (err: unknown) {
      if (isBackendChangedError(err)) {
        onInstanceMismatch('');
        return null;
      }
      setError(formatBudgetError(err, '读取任务预算失败。'));
      return null;
    }
  }, [activeTaskId, applySnapshot, availability.get, client, goalId, onInstanceMismatch, taskDetailWithBudget?.workspace_ref, workspaceId, workspaceRef]);

  const checkNow = useCallback(async () => {
    if (!activeTaskId || !availability.check) return;
    setSubmitting(true);
    setErrorMessage('');
    try {
      const out = await checkTaskBudget(client, {
        task_id: activeTaskId,
        expected_workspace_id: workspaceId || undefined,
        expected_workspace_ref: workspaceRef || taskDetailWithBudget?.workspace_ref || undefined,
        expected_goal_id: goalId || undefined,
      });
      applySnapshot(out);
      onNotice('已按当前策略完成一次预算核对（只读检查，不刷新无进展计时）。');
    } catch (err: unknown) {
      if (isBackendChangedError(err)) {
        onInstanceMismatch('');
        return;
      }
      setErrorMessage(formatBudgetError(err, '预算核对失败。'));
    } finally {
      setSubmitting(false);
    }
  }, [activeTaskId, applySnapshot, availability.check, client, goalId, onInstanceMismatch, onNotice, taskDetailWithBudget?.workspace_ref, workspaceId, workspaceRef]);

  const reconcile = useCallback(async () => {
    if (!activeTaskId || !availability.reconcile) return;
    setSubmitting(true);
    setErrorMessage('');
    try {
      const detail = await client.reconcileTask(activeTaskId);
      if (detail.instance_id && detail.instance_id !== sessionInstanceId) {
        onInstanceMismatch(detail.instance_id);
        return;
      }
      onTaskDetailUpdate(detail);
      onNotice('已按原任务核对托管状态；未确认的停止不会被当作已停止，也不会重新派发。');
      await refresh();
    } catch (err: unknown) {
      if (isBackendChangedError(err)) {
        onInstanceMismatch('');
        return;
      }
      setErrorMessage(formatBudgetError(err, '核对原任务失败。'));
    } finally {
      setSubmitting(false);
    }
  }, [activeTaskId, availability.reconcile, client, onInstanceMismatch, onNotice, onTaskDetailUpdate, refresh, sessionInstanceId]);

  const ownership = useMemo(
    () => ({
      expected_workspace_id: workspaceId || undefined,
      expected_workspace_ref: workspaceRef || taskDetailWithBudget?.workspace_ref || undefined,
      expected_goal_id: goalId || undefined,
    }),
    [goalId, taskDetailWithBudget?.workspace_ref, workspaceId, workspaceRef],
  );

  const runWrite = useCallback(async (
    kind: 'resolve' | 'policy',
    build: (commandId: string) => Promise<TaskDetailWithBudgetOut>,
    label: string,
    snapshotForUncertain: (commandId: string) => UncertainTaskBudgetCommand,
  ) => {
    setSubmitting(true);
    setErrorMessage('');
    const ctrl = new AbortController();
    writeCtrlRef.current?.abort();
    writeCtrlRef.current = ctrl;
    const frozen = uncertain?.kind === kind ? uncertain : null;
    const commandId = frozen?.commandId ?? nextCommandId(kind === 'resolve' ? 'tbresolve' : 'tbpolicy');
    try {
      const detail = await build(commandId);
      if (ctrl.signal.aborted) return;
      if (detail.instance_id && detail.instance_id !== sessionInstanceId) {
        onInstanceMismatch(detail.instance_id);
        return;
      }
      onTaskDetailUpdate(detail);
      setUncertain(null);
      setDialog(null);
      onNotice(`${label}已由后台确认。`);
      await refresh();
    } catch (err: unknown) {
      if (ctrl.signal.aborted) return;
      if (isBackendChangedError(err)) {
        onInstanceMismatch('');
        return;
      }
      if (isUncertainCommandError(err)) {
        setUncertain(snapshotForUncertain(commandId));
        setErrorMessage('');
        return;
      }
      setErrorMessage(formatBudgetError(err, `${label}失败。`));
    } finally {
      if (writeCtrlRef.current === ctrl) writeCtrlRef.current = null;
      if (!ctrl.signal.aborted) setSubmitting(false);
    }
  }, [onInstanceMismatch, onNotice, onTaskDetailUpdate, refresh, sessionInstanceId, uncertain]);

  const submitAlertAction = useCallback(async (action: TaskBudgetAction, policy?: TaskBudgetPolicy) => {
    const current = binding;
    if (!current || !availability.resolve) return;
    if (current.priorityAction) {
      setErrorMessage('任务处于停止/暂停待核对状态，只能先核对原任务，不能续额、继续或重派。');
      return;
    }
    if (!current.allowedActions.includes(action)) {
      setErrorMessage('后台当前不允许该决定，请刷新后按最新允许操作处理。');
      return;
    }
    const base = {
      task_id: current.taskId,
      expected_revision: current.taskRevision,
      expected_backend_instance_id: sessionInstanceId,
      ...ownership,
      alert_id: current.alertId,
      run: current.run,
      grant_epoch: current.grantEpoch,
      policy_revision: current.policyRevision,
      action,
    };
    const args = action === 'extend' && policy ? { ...base, policy } : base;
    const label = `「${action === 'continue' ? '继续本次' : action === 'extend' ? '调整额度并继续' : action === 'pause' ? '在检查点暂停' : '停止任务'}」决定`;
    await runWrite(
      'resolve',
      (commandId) => resolveTaskBudgetAlert(client, { ...args, command_id: commandId }),
      label,
      (commandId) => ({
        kind: 'resolve',
        commandId,
        taskId: current.taskId,
        instanceId: sessionInstanceId,
        actionLabel: label,
        reason: '提交结果未确认',
        alertKey: buildAlertKey(current.instanceId, current.taskId, current.alert),
        resolveArgs: args,
      }),
    );
  }, [availability.resolve, binding, ownership, runWrite, sessionInstanceId]);

  const submitPolicy = useCallback(async (scope: TaskBudgetScope, policy: TaskBudgetPolicy) => {
    if (!activeTaskId || !availability.policy) return;
    const expectedRevision = snapshot?.revision || taskDetail?.revision || 0;
    const args = {
      task_id: activeTaskId,
      expected_revision: expectedRevision,
      expected_backend_instance_id: sessionInstanceId,
      ...ownership,
      bind: scope,
      target_run:
        scope === 'run'
          ? snapshot?.budget?.bound_run || snapshot?.refs?.active_run || snapshot?.refs?.last_run || undefined
          : undefined,
      policy,
    };
    await runWrite(
      'policy',
      (commandId) => updateTaskBudgetPolicy(client, { ...args, command_id: commandId }),
      '任务预算策略更新',
      (commandId) => ({
        kind: 'policy',
        commandId,
        taskId: activeTaskId,
        instanceId: sessionInstanceId,
        actionLabel: '任务预算策略更新',
        reason: '提交结果未确认',
        policyArgs: args,
      }),
    );
  }, [activeTaskId, availability.policy, ownership, runWrite, sessionInstanceId, snapshot, taskDetail?.revision]);

  const savePrefs = useCallback(async (prefs: TaskBudgetPrefs) => {
    if (!availability.prefsSet) {
      setErrorMessage('当前网页会话无权修改宿主预算偏好，请在本机受信宿主中调整。');
      return;
    }
    setSubmitting(true);
    setErrorMessage('');
    try {
      const out = await setTaskBudgetPrefs(client, {
        expected_backend_instance_id: sessionInstanceId,
        prefs,
      });
      if (out.instance_id && out.instance_id !== sessionInstanceId) {
        onInstanceMismatch(out.instance_id);
        return;
      }
      setPrefsOut(out);
      onNotice(prefsSummary(out.prefs));
      await refresh();
    } catch (err: unknown) {
      if (isBackendChangedError(err)) {
        onInstanceMismatch('');
        return;
      }
      if (err instanceof WebAPIError && normalizeProblemCode(err.code) === 'revisionmismatch') {
        try {
          const current = await getTaskBudgetPrefs(client);
          if (current.instance_id !== sessionInstanceId) return onInstanceMismatch(current.instance_id);
          setErrorMessage(`偏好已被修改，本次未覆盖。你的修改（基于 r${prefs.revision}）为「${prefsSummary(prefs)}」当前设置（r${current.prefs.revision}）为「${prefsSummary(current.prefs)}」请核对后点重新读取。`);
          return;
        } catch (readError) {
          setErrorMessage(formatBudgetError(readError, '偏好已变化，暂时无法读取最新值。本次未覆盖。'));
          return;
        }
      }
      setErrorMessage(formatBudgetError(err, '保存预算偏好失败。'));
    } finally {
      setSubmitting(false);
    }
  }, [availability.prefsSet, client, onInstanceMismatch, onNotice, refresh, sessionInstanceId]);

  // 写入不确定：只读核对原告警是否已被该决定处理；可重放时沿用原 command_id
  const verifyUncertainReadOnly = useCallback(async () => {
    const item = uncertain;
    if (!item) return;
    setSubmitting(true);
    try {
      const latest = await refresh();
      if (!latest) {
        setUncertain({
          ...item,
          verifiedAt: new Date().toISOString(),
          verifiedCanReplay: false,
          verifiedSummary: '只读核对未能连通后台，请稍后重试核对。',
        });
        return;
      }
      let handled = false;
      let summary = '';
      if (item.kind === 'resolve') {
        const pending = latest.budget?.pending_alert ?? null;
        const alertId = item.resolveArgs?.alert_id ?? '';
        if (!pending || pending.id !== alertId || pending.status !== 'pending') {
          handled = true;
          summary = '原提醒已不在待处理列表，该决定已生效或已被其他端处理。';
        } else {
          summary = '原提醒仍待处理，可按原命令编号重试同一决定（后台按 command_id 幂等，不会重复执行）。';
        }
      } else {
        summary = '只读快照无法证明策略是否已写入，可按原命令编号重试（后台按 command_id 幂等，不会重复执行）。';
      }
      if (handled) {
        setUncertain(null);
        setDialog(null);
        onNotice(summary);
      } else {
        setUncertain({ ...item, verifiedAt: new Date().toISOString(), verifiedCanReplay: true, verifiedSummary: summary });
      }
    } finally {
      setSubmitting(false);
    }
  }, [onNotice, refresh, uncertain]);

  const retryUncertainSameCommand = useCallback(async () => {
    const item = uncertain;
    if (!item) return;
    if (item.kind === 'resolve' && item.resolveArgs) {
      const args = item.resolveArgs;
      await runWrite('resolve', (commandId) => resolveTaskBudgetAlert(client, { ...args, command_id: commandId }), item.actionLabel, (commandId) => ({ ...item, commandId }));
    } else if (item.kind === 'policy' && item.policyArgs) {
      const args = item.policyArgs;
      await runWrite('policy', (commandId) => updateTaskBudgetPolicy(client, { ...args, command_id: commandId }), item.actionLabel, (commandId) => ({ ...item, commandId }));
    }
  }, [client, runWrite, uncertain]);

  const dismissUncertain = useCallback(() => {
    setUncertain(null);
    setErrorMessage('');
  }, []);

  const openDialog = useCallback((kind: TaskBudgetDialogKind) => {
    setErrorMessage('');
    setDialog(kind);
  }, []);

  const openAlert = useCallback(() => openDialog('alert'), [openDialog]);
  const openDetail = useCallback(() => openDialog('detail'), [openDialog]);
  const openPrefs = useCallback(() => {
    openDialog('prefs');
    if (!availability.prefsGet) return;
    setPrefsLoading(true);
    const ctrl = new AbortController();
    void getTaskBudgetPrefs(client, ctrl.signal)
      .then((out) => {
        if (out.instance_id && out.instance_id !== sessionInstanceId) {
          onInstanceMismatch(out.instance_id);
          return;
        }
        setPrefsOut(out);
      })
      .catch((err: unknown) => {
        if (isBackendChangedError(err)) {
          onInstanceMismatch('');
          return;
        }
        setErrorMessage(formatBudgetError(err, '读取全局预算偏好失败。'));
      })
      .finally(() => setPrefsLoading(false));
  }, [availability.prefsGet, client, onInstanceMismatch, openDialog, sessionInstanceId]);

  const openPolicy = useCallback(() => openDialog('policy'), [openDialog]);
  const closeDialog = useCallback(() => {
    setDialog(null);
    setErrorMessage('');
  }, []);

  return {
    availability,
    snapshot,
    loading,
    error,
    binding,
    dialog,
    submitting,
    errorMessage,
    uncertain,
    prefsOut,
    prefsLoading,
    openAlert,
    openDetail,
    openPrefs,
    openPolicy,
    closeDialog,
    refresh,
    checkNow,
    reconcile,
    submitAlertAction,
    submitPolicy,
    savePrefs,
    verifyUncertainReadOnly,
    retryUncertainSameCommand,
    dismissUncertain,
  };
}
