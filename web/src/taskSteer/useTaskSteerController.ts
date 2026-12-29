import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState } from 'react';
import { nextCommandId, type TedaWebClient } from '../api/client';
import type { CapabilitiesOut, TaskDetailOut } from '../api/types';
import { matchesTaskScope } from '../hooks/workbenchTaskScope';
import {
  isBackendChangedError,
  isTaskTerminalStage,
  isUncertainCommandError,
} from '../t55/pendingUtils';
import {
  buildDraftFromPending,
  buildSteerBindingContext,
  defaultApplyModeForStage,
  describeSteerDrift,
  describeSteerReviewDrift,
  draftFingerprint,
  evaluateUncertainSteerVerification,
  resolveExpectedRun,
  resolveTaskSteerAvailability,
  steerPriorityLabel,
  steerReviewStatusLabel,
  validateAssertionDrafts,
} from './taskSteerUtils';
import type {
  TaskSteerAssertionDraft,
  TaskSteerAvailability,
  TaskSteerBindingContext,
  TaskSteerDialogMode,
  TaskSteerDraft,
  TaskSteerRecordOut,
  TaskSteerReviewAction,
  TasksSteerCancelArgs,
  TasksSteerConfirmArgs,
  TasksSteerEditArgs,
  TasksSteerPreviewOut,
  TasksSteerReviewArgs,
  UncertainTaskSteerCommand,
} from './types';

export interface UseTaskSteerControllerOptions {
  client: TedaWebClient;
  sessionInstanceId: string;
  capabilities: CapabilitiesOut | null;
  scopeKey: string;
  activeTaskId: string | null;
  taskDetail: TaskDetailOut | null;
  canReadTask: (taskId: string) => boolean;
  workspaceId: string;
  workspaceLabel: string;
  configRevision?: string;
  goalId: string;
  goalTitle: string;
  onTaskDetailUpdate: (detail: TaskDetailOut) => void;
  onReadOnlyProgressCheck?: () => Promise<void> | void;
  onNotice: (message: string) => void;
  onInstanceMismatch: (observedInstanceId: string) => void;
}

export interface TaskSteerController {
  availability: TaskSteerAvailability;
  open: boolean;
  mode: TaskSteerDialogMode;
  draft: TaskSteerDraft;
  targetSteerId: string | undefined;
  preview: TasksSteerPreviewOut | null;
  previewLoading: boolean;
  previewError: string;
  previewStale: boolean;
  refreshing: boolean;
  driftNotice: string;
  submitting: boolean;
  submitError: string;
  confirmedChecked: boolean;
  uncertain: UncertainTaskSteerCommand | null;
  binding: TaskSteerBindingContext | null;
  priorityAction: string;
  priorityNotice: string;
  isTerminalTask: boolean;
  checkingProgress: boolean;
  reviewOpen: boolean;
  reviewTaskDetail: TaskDetailOut | null;
  reviewAction: TaskSteerReviewAction;
  reviewCheckedSteerIds: string[];
  reviewConfirmedChecked: boolean;
  reviewReason: string;
  reviewAssertionDrafts: TaskSteerAssertionDraft[];
  reviewLoading: boolean;
  reviewRefreshing: boolean;
  reviewSubmitting: boolean;
  reviewError: string;
  reviewDriftNotice: string;
  reviewUncertain: UncertainTaskSteerCommand | null;
  setConfirmedChecked: (checked: boolean) => void;
  updateDraft: (patch: Partial<TaskSteerDraft>) => void;
  openCreate: (initialAddition?: string) => void;
  openEdit: (pending: TaskSteerRecordOut) => void;
  openCancel: (pending: TaskSteerRecordOut) => void;
  closeDialog: () => void;
  runPreview: () => Promise<TasksSteerPreviewOut | null>;
  refreshCrossClient: () => Promise<void>;
  submitConfirmed: () => Promise<void>;
  verifyUncertainReadOnly: () => Promise<void>;
  retryUncertainSameCommand: () => Promise<void>;
  dismissUncertain: () => void;
  checkProgressReadOnly: () => Promise<void>;
  openReview: (options?: { taskId?: string; initialAction?: TaskSteerReviewAction }) => void;
  closeReview: () => void;
  setReviewAction: (action: TaskSteerReviewAction) => void;
  toggleReviewSteerItem: (steerId: string, checked: boolean) => void;
  setReviewConfirmedChecked: (checked: boolean) => void;
  setReviewReason: (reason: string) => void;
  setReviewAssertionDrafts: (drafts: TaskSteerAssertionDraft[]) => void;
  refreshReviewCrossClient: () => Promise<void>;
  submitReview: () => Promise<void>;
  verifyReviewUncertainReadOnly: () => Promise<void>;
  retryReviewUncertainSameCommand: () => Promise<void>;
  dismissReviewUncertain: () => void;
}

function formatSteerError(err: unknown, fallback: string): string {
  if (err instanceof Error && err.message) return err.message;
  return fallback;
}

function emptyDraft(profileRef = '', stage?: string): TaskSteerDraft {
  return {
    addition: '',
    assertions: [],
    profileRef,
    applyMode: defaultApplyModeForStage(stage),
  };
}

/**
 * 长任务运行中补充要求与换模型控制器（T67/T71 网页侧）：
 * - 严格走公共协议 ui.tasks.steer.{preview,confirm,edit,cancel} 与 ui.tasks.get；
 * - 绑定目标、实例、项目/工作区、修订与运行；
 * - 任何预览失败、取消关闭、冲突或未知结果均保留原输入草稿；
 * - 写入结果未知时只核对不自动重发，仅核对未落盘后允许按原 command_id 显式重试；
 * - 切换目标/任务/实例立即中止在途请求并清空旧预览与待确认态，杜绝跨上下文误发。
 */
export function useTaskSteerController({
  client,
  sessionInstanceId,
  capabilities,
  scopeKey,
  activeTaskId,
  taskDetail,
  canReadTask,
  workspaceId,
  workspaceLabel,
  configRevision = '',
  goalId,
  goalTitle,
  onTaskDetailUpdate,
  onReadOnlyProgressCheck,
  onNotice,
  onInstanceMismatch,
}: UseTaskSteerControllerOptions): TaskSteerController {
  const availability = useMemo(
    () => resolveTaskSteerAvailability(capabilities),
    [capabilities],
  );

  const [open, setOpen] = useState(false);
  const [mode, setMode] = useState<TaskSteerDialogMode>('create');
  const [targetSteerId, setTargetSteerId] = useState<string | undefined>(undefined);
  const [draftsByKey, setDraftsByKey] = useState<Record<string, TaskSteerDraft>>({});
  const [preview, setPreview] = useState<TasksSteerPreviewOut | null>(null);
  const [previewFp, setPreviewFp] = useState('');
  const [previewLoading, setPreviewLoading] = useState(false);
  const [previewError, setPreviewError] = useState('');
  const [refreshing, setRefreshing] = useState(false);
  const [driftNotice, setDriftNotice] = useState('');
  const [submitting, setSubmitting] = useState(false);
  const [submitError, setSubmitError] = useState('');
  const [confirmedChecked, setConfirmedChecked] = useState(false);
  const [uncertain, setUncertain] = useState<UncertainTaskSteerCommand | null>(null);
  const [checkingProgress, setCheckingProgress] = useState(false);

  // 冻结候选人工复核 / 补断言复验状态（严格与常规执行审批分离，绝不自动勾选或自动核准）
  const [reviewOpen, setReviewOpen] = useState(false);
  const [reviewTargetTaskId, setReviewTargetTaskId] = useState<string | null>(null);
  const [loadedReviewDetail, setLoadedReviewDetail] = useState<TaskDetailOut | null>(null);
  const [reviewAction, setReviewActionState] = useState<TaskSteerReviewAction>('reverify');
  const [reviewCheckedSteerIds, setReviewCheckedSteerIds] = useState<string[]>([]);
  const [reviewConfirmedChecked, setReviewConfirmedChecked] = useState(false);
  const [reviewReasonByKey, setReviewReasonByKey] = useState<Record<string, string>>({});
  const [reviewAssertionsByKey, setReviewAssertionsByKey] = useState<
    Record<string, TaskSteerAssertionDraft[]>
  >({});
  const [reviewLoading, setReviewLoading] = useState(false);
  const [reviewRefreshing, setReviewRefreshing] = useState(false);
  const [reviewSubmitting, setReviewSubmitting] = useState(false);
  const [reviewError, setReviewError] = useState('');
  const [reviewDriftNotice, setReviewDriftNotice] = useState('');
  const [reviewUncertain, setReviewUncertain] = useState<UncertainTaskSteerCommand | null>(null);

  const previewCtrlRef = useRef<AbortController | null>(null);
  const writeCtrlRef = useRef<AbortController | null>(null);
  const reviewReadCtrlRef = useRef<AbortController | null>(null);
  const reviewWriteCtrlRef = useRef<AbortController | null>(null);
  const contextGenRef = useRef(0);
  const reviewGenRef = useRef(0);

  const draftKey = `${scopeKey}::${activeTaskId ?? ''}`;
  const reviewDraftKey = `${scopeKey}::${reviewTargetTaskId ?? activeTaskId ?? ''}`;
  const currentDefaultProfile =
    taskDetail?.steer?.effective_profile?.profile_ref || taskDetail?.profile_ref || '';

  const draft = useMemo<TaskSteerDraft>(
    () => draftsByKey[draftKey] ?? emptyDraft(currentDefaultProfile, taskDetail?.stage),
    [draftsByKey, draftKey, currentDefaultProfile, taskDetail?.stage],
  );

  const reviewReason = reviewReasonByKey[reviewDraftKey] ?? '';
  const reviewAssertionDrafts = reviewAssertionsByKey[reviewDraftKey] ?? [];

  const canReadTaskRef = useRef(canReadTask);
  useLayoutEffect(() => {
    canReadTaskRef.current = canReadTask;
  }, [canReadTask]);

  const acceptTaskDetail = useCallback((detail: TaskDetailOut, taskId: string) => {
    if (!canReadTaskRef.current(taskId) || detail.task_id !== taskId) return false;
    const sameGoal = matchesTaskScope(detail, taskId, sessionInstanceId, goalId || null);
    if (!sameGoal) onTaskDetailUpdate(detail);
    return sameGoal;
  }, [goalId, onTaskDetailUpdate, sessionInstanceId]);

  const reviewTaskDetail = useMemo<TaskDetailOut | null>(() => {
    const targetId = reviewTargetTaskId || activeTaskId;
    if (!targetId || !canReadTask(targetId)) return null;
    const liveMatches = taskDetail && taskDetail.task_id === targetId ? taskDetail : null;
    const loadedMatches =
      loadedReviewDetail && loadedReviewDetail.task_id === targetId ? loadedReviewDetail : null;
    if (liveMatches && loadedMatches) {
      return liveMatches.revision >= loadedMatches.revision ? liveMatches : loadedMatches;
    }
    return liveMatches ?? loadedMatches;
  }, [activeTaskId, canReadTask, loadedReviewDetail, reviewTargetTaskId, taskDetail]);

  const setCurrentDraft = useCallback(
    (next: TaskSteerDraft) => {
      setDraftsByKey((prev) => ({ ...prev, [draftKey]: next }));
    },
    [draftKey],
  );

  // 切换目标或后台实例时重置全部瞬态（含复核弹窗与未知命令防串单）
  useEffect(() => {
    reviewGenRef.current += 1;
    reviewReadCtrlRef.current?.abort();
    reviewReadCtrlRef.current = null;
    reviewWriteCtrlRef.current?.abort();
    reviewWriteCtrlRef.current = null;
    setReviewOpen(false);
    setReviewTargetTaskId(null);
    setLoadedReviewDetail(null);
    setReviewCheckedSteerIds([]);
    setReviewConfirmedChecked(false);
    setReviewLoading(false);
    setReviewRefreshing(false);
    setReviewSubmitting(false);
    setReviewError('');
    setReviewDriftNotice('');
    setReviewUncertain(null);
  }, [scopeKey, sessionInstanceId]);

  // 切换目标、任务或后台实例时重置 steer 编辑瞬态（保留各任务草稿，清空旧预览与未知命令防串单）
  useEffect(() => {
    contextGenRef.current += 1;
    previewCtrlRef.current?.abort();
    previewCtrlRef.current = null;
    writeCtrlRef.current?.abort();
    writeCtrlRef.current = null;
    setOpen(false);
    setTargetSteerId(undefined);
    setPreview(null);
    setPreviewFp('');
    setPreviewLoading(false);
    setPreviewError('');
    setRefreshing(false);
    setDriftNotice('');
    setSubmitting(false);
    setSubmitError('');
    setConfirmedChecked(false);
    setUncertain(null);
  }, [scopeKey, activeTaskId, sessionInstanceId]);

  useEffect(() => {
    return () => {
      previewCtrlRef.current?.abort();
      writeCtrlRef.current?.abort();
      reviewReadCtrlRef.current?.abort();
      reviewWriteCtrlRef.current?.abort();
    };
  }, []);

  const isTerminalTask = Boolean(taskDetail && isTaskTerminalStage(taskDetail.stage));
  const priorityAction =
    preview?.priority_action || taskDetail?.steer?.priority_action || '';
  const priorityNotice = steerPriorityLabel(priorityAction);

  const binding = useMemo(
    () =>
      buildSteerBindingContext({
        instanceId: sessionInstanceId,
        workspaceId,
        workspaceLabel,
        goalId,
        goalTitle,
        taskDetail,
        preview,
        configRevision,
        steerId: targetSteerId,
      }),
    [
      sessionInstanceId,
      workspaceId,
      workspaceLabel,
      goalId,
      goalTitle,
      taskDetail,
      preview,
      configRevision,
      targetSteerId,
    ],
  );

  const currentFp = activeTaskId ? draftFingerprint(activeTaskId, targetSteerId, draft) : '';
  const previewStale =
    mode !== 'cancel' && (!preview || !preview.preview_digest || previewFp !== currentFp);

  const executePreview = useCallback(
    async (
      nextDraft: TaskSteerDraft,
      nextSteerId?: string,
      overrideDetail?: TaskDetailOut | null,
    ): Promise<TasksSteerPreviewOut | null> => {
      const detail = overrideDetail ?? taskDetail;
      const taskId = detail?.task_id || activeTaskId;
      if (!taskId || !availability.preview) {
        setPreviewError(
          availability.unavailableReasons['ui.tasks.steer.preview'] ||
            '当前后台未开放长任务调整预览能力。',
        );
        return null;
      }

      const assertionCheck = validateAssertionDrafts(nextDraft.assertions ?? []);
      if (!assertionCheck.valid) {
        setPreviewError(assertionCheck.globalError);
        return null;
      }

      previewCtrlRef.current?.abort();
      const ctrl = new AbortController();
      previewCtrlRef.current = ctrl;
      const gen = contextGenRef.current;

      setPreviewLoading(true);
      setPreviewError('');
      setConfirmedChecked(false);

      try {
        const expectedRun = resolveExpectedRun(detail ?? null, null);
        const out = await client.previewTaskSteer(
          {
            task_id: taskId,
            expected_workspace_id: workspaceId || undefined,
            expected_workspace_ref: detail?.workspace_ref || undefined,
            expected_goal_id: goalId || undefined,
            expected_run: expectedRun || undefined,
            expected_revision: detail?.revision,
            steer_id: nextSteerId,
            addition: nextDraft.addition.trim() || undefined,
            assertions: assertionCheck.assertions.length ? assertionCheck.assertions : undefined,
            profile_ref: nextDraft.profileRef.trim() || undefined,
            apply_mode: nextDraft.applyMode,
          },
          ctrl.signal,
        );
        if (ctrl.signal.aborted || gen !== contextGenRef.current) return null;
        if (out.instance_id && sessionInstanceId && out.instance_id !== sessionInstanceId) {
          onInstanceMismatch(out.instance_id);
          return null;
        }
        setPreview(out);
        setPreviewFp(draftFingerprint(taskId, nextSteerId, nextDraft));
        return out;
      } catch (err: unknown) {
        if (ctrl.signal.aborted || gen !== contextGenRef.current) return null;
        if (isBackendChangedError(err)) {
          onInstanceMismatch('');
          return null;
        }
        setPreviewError(formatSteerError(err, '只读预览失败，请检查绑定上下文或刷新任务后重试。'));
        return null;
      } finally {
        if (!ctrl.signal.aborted && gen === contextGenRef.current) {
          setPreviewLoading(false);
        }
      }
    },
    [
      activeTaskId,
      availability.preview,
      availability.unavailableReasons,
      client,
      goalId,
      onInstanceMismatch,
      sessionInstanceId,
      taskDetail,
      workspaceId,
    ],
  );

  const openCreate = useCallback(
    (initialAddition?: string) => {
      if (!activeTaskId) return;
      const existing = draftsByKey[draftKey];
      const trimmedInit = initialAddition?.trim() ?? '';
      const nextDraft: TaskSteerDraft = existing
        ? {
            ...existing,
            addition: trimmedInit || existing.addition,
            assertions: existing.assertions ?? [],
            profileRef: existing.profileRef || currentDefaultProfile,
          }
        : {
            addition: trimmedInit,
            assertions: [],
            profileRef: currentDefaultProfile,
            applyMode: defaultApplyModeForStage(taskDetail?.stage),
          };
      const pendingForPaused =
        taskDetail?.stage === 'paused' ? taskDetail?.steer?.pending?.steer_id : undefined;

      setMode('create');
      setTargetSteerId(pendingForPaused);
      setCurrentDraft(nextDraft);
      setPreview(null);
      setPreviewFp('');
      setPreviewError('');
      setSubmitError('');
      setDriftNotice('');
      setConfirmedChecked(false);
      setOpen(true);

      if (availability.preview) {
        void executePreview(nextDraft, pendingForPaused);
      }
    },
    [
      activeTaskId,
      availability.preview,
      currentDefaultProfile,
      draftKey,
      draftsByKey,
      executePreview,
      setCurrentDraft,
      taskDetail?.stage,
      taskDetail?.steer?.pending?.steer_id,
    ],
  );

  const openEdit = useCallback(
    (pending: TaskSteerRecordOut) => {
      if (!activeTaskId) return;
      const nextDraft = buildDraftFromPending(pending, currentDefaultProfile, taskDetail?.stage);
      setMode('edit');
      setTargetSteerId(pending.steer_id);
      setCurrentDraft(nextDraft);
      setPreview(null);
      setPreviewFp('');
      setPreviewError('');
      setSubmitError('');
      setDriftNotice('');
      setConfirmedChecked(false);
      setOpen(true);

      if (availability.preview) {
        void executePreview(nextDraft, pending.steer_id);
      }
    },
    [
      activeTaskId,
      availability.preview,
      currentDefaultProfile,
      executePreview,
      setCurrentDraft,
      taskDetail?.stage,
    ],
  );

  const openCancel = useCallback(
    (pending: TaskSteerRecordOut) => {
      if (!activeTaskId) return;
      setMode('cancel');
      setTargetSteerId(pending.steer_id);
      setPreview(null);
      setPreviewFp('');
      setPreviewError('');
      setSubmitError('');
      setDriftNotice('');
      setConfirmedChecked(false);
      setOpen(true);
    },
    [activeTaskId],
  );

  const closeDialog = useCallback(() => {
    previewCtrlRef.current?.abort();
    setOpen(false);
    setConfirmedChecked(false);
    setSubmitError('');
  }, []);

  const updateDraft = useCallback(
    (patch: Partial<TaskSteerDraft>) => {
      const next: TaskSteerDraft = { ...draft, ...patch };
      setCurrentDraft(next);
      setConfirmedChecked(false);
      setSubmitError('');
    },
    [draft, setCurrentDraft],
  );

  const runPreview = useCallback(
    () => executePreview(draft, targetSteerId),
    [draft, executePreview, targetSteerId],
  );

  const refreshCrossClient = useCallback(async () => {
    const taskId = taskDetail?.task_id || activeTaskId;
    if (!taskId || !canReadTaskRef.current(taskId)) return;
    const gen = contextGenRef.current;
    setRefreshing(true);
    setSubmitError('');
    setDriftNotice('');
    try {
      const latest = await client.getTask(taskId);
      if (gen !== contextGenRef.current) return;
      if (latest.instance_id && sessionInstanceId && latest.instance_id !== sessionInstanceId) {
        onInstanceMismatch(latest.instance_id);
        return;
      }
      if (!acceptTaskDetail(latest, taskId)) return;
      const drift = describeSteerDrift(taskDetail, latest, targetSteerId);
      onTaskDetailUpdate(latest);
      if (drift) {
        setDriftNotice(`跨端核对发现状态变化：${drift}。已保留你的输入，请复核后再操作。`);
        setConfirmedChecked(false);
      } else {
        setDriftNotice(`已只读核对最新状态（修订 r${latest.revision}），未发现其他端变更。`);
      }

      if (open && mode !== 'cancel' && availability.preview) {
        const nextSteerId =
          mode === 'edit' ? latest.steer?.pending?.steer_id : targetSteerId;
        if (mode === 'edit' && (!nextSteerId || (targetSteerId && nextSteerId !== targetSteerId))) {
          setPreview(null);
          setPreviewFp('');
          setPreviewError('原待生效调整已在另一端生效或撤回，无法继续编辑原条目。');
        } else {
          await executePreview(draft, nextSteerId, latest);
        }
      }
    } catch (err: unknown) {
      if (gen !== contextGenRef.current) return;
      if (isBackendChangedError(err)) {
        onInstanceMismatch('');
        return;
      }
      setSubmitError(formatSteerError(err, '只读刷新核对失败，未发送任何写入请求。'));
    } finally {
      if (gen === contextGenRef.current) {
        setRefreshing(false);
      }
    }
  }, [
    acceptTaskDetail,
    activeTaskId,
    availability.preview,
    client,
    draft,
    executePreview,
    mode,
    onInstanceMismatch,
    onTaskDetailUpdate,
    open,
    sessionInstanceId,
    targetSteerId,
    taskDetail,
  ]);

  const executeWrite = useCallback(
    async (
      kind: 'confirm' | 'edit' | 'cancel',
      args: TasksSteerConfirmArgs | TasksSteerEditArgs | TasksSteerCancelArgs,
      snapBinding: TaskSteerBindingContext,
    ) => {
      if (!canReadTaskRef.current(snapBinding.taskId)) return;
      writeCtrlRef.current?.abort();
      const ctrl = new AbortController();
      writeCtrlRef.current = ctrl;
      const gen = contextGenRef.current;

      setSubmitting(true);
      setSubmitError('');

      try {
        let updated: TaskDetailOut;
        if (kind === 'confirm') {
          updated = await client.confirmTaskSteer(args as TasksSteerConfirmArgs, ctrl.signal);
        } else if (kind === 'edit') {
          updated = await client.editTaskSteer(args as TasksSteerEditArgs, ctrl.signal);
        } else {
          updated = await client.cancelTaskSteer(args as TasksSteerCancelArgs, ctrl.signal);
        }
        if (ctrl.signal.aborted || gen !== contextGenRef.current) return;
        if (updated.instance_id && sessionInstanceId && updated.instance_id !== sessionInstanceId) {
          onInstanceMismatch(updated.instance_id);
          return;
        }
        if (!acceptTaskDetail(updated, snapBinding.taskId)) return;
        onTaskDetailUpdate(updated);
        setUncertain(null);
        setConfirmedChecked(false);
        setOpen(false);
        if (kind === 'confirm') {
          setCurrentDraft(
            emptyDraft(
              updated.steer?.effective_profile?.profile_ref || updated.profile_ref,
              updated.stage,
            ),
          );
          onNotice(
            updated.steer?.pending
              ? `已提交目标调整（${updated.steer.pending.steer_id}），将在约定安全点生效。`
              : `目标调整已确认提交（当前修订 r${updated.revision}）。`,
          );
        } else if (kind === 'edit') {
          onNotice(`已更新排队中的待生效调整（当前修订 r${updated.revision}）。`);
        } else {
          onNotice(`已撤回待生效调整（当前修订 r${updated.revision}）。`);
        }
      } catch (err: unknown) {
        if (ctrl.signal.aborted || gen !== contextGenRef.current) return;
        if (isBackendChangedError(err)) {
          onInstanceMismatch('');
          return;
        }
        const message = formatSteerError(err, '调整提交未收到确定回执。');
        if (isUncertainCommandError(err)) {
          setUncertain({
            kind,
            commandId: args.command_id,
            args,
            binding: snapBinding,
            reason: message,
            canRetrySameCommand: false,
          });
          setConfirmedChecked(false);
          onNotice('提交结果未知，已停止重发；请先只读核对原任务。');
        } else {
          setSubmitError(message);
          setConfirmedChecked(false);
        }
      } finally {
        if (!ctrl.signal.aborted && gen === contextGenRef.current) {
          setSubmitting(false);
        }
      }
    },
    [acceptTaskDetail, client, onInstanceMismatch, onNotice, onTaskDetailUpdate, sessionInstanceId, setCurrentDraft],
  );

  const submitConfirmed = useCallback(async () => {
    if (submitting || uncertain || !confirmedChecked || !binding) return;
    if (priorityAction) {
      setSubmitError(priorityNotice || '当前存在优先控制状态，无法提交调整。');
      return;
    }

    if (mode === 'cancel') {
      if (!availability.cancel || !targetSteerId) {
        setSubmitError('当前缺少撤回权限或待生效调整编号。');
        return;
      }
      const args: TasksSteerCancelArgs = {
        command_id: nextCommandId('steer-cancel'),
        task_id: binding.taskId,
        steer_id: targetSteerId,
        expected_revision: binding.revision,
        expected_backend_instance_id: binding.instanceId,
        expected_workspace_id: binding.workspaceId || undefined,
        expected_workspace_ref: binding.workspaceRef || undefined,
        expected_goal_id: binding.goalId || undefined,
        expected_run: binding.run || undefined,
      };
      await executeWrite('cancel', args, binding);
      return;
    }

    if (previewStale || !preview?.preview_digest) {
      setSubmitError('内容已变更或预览已过期，请先刷新只读预览后再确认。');
      return;
    }

    const assertionCheck = validateAssertionDrafts(draft.assertions ?? []);
    if (!assertionCheck.valid) {
      setSubmitError(assertionCheck.globalError);
      return;
    }
    const normalizedAssertions =
      assertionCheck.assertions.length > 0 ? assertionCheck.assertions : undefined;

    if (mode === 'edit') {
      if (!availability.edit || !targetSteerId || !preview.can_edit) {
        setSubmitError(preview.blocked_reason || '当前不可编辑该待生效调整。');
        return;
      }
      const args: TasksSteerEditArgs = {
        command_id: nextCommandId('steer-edit'),
        task_id: binding.taskId,
        steer_id: targetSteerId,
        expected_revision: binding.revision,
        expected_backend_instance_id: binding.instanceId,
        expected_workspace_id: binding.workspaceId || undefined,
        expected_workspace_ref: binding.workspaceRef || undefined,
        expected_goal_id: binding.goalId || undefined,
        expected_run: binding.run || undefined,
        expected_config_revision: binding.configRevision || undefined,
        preview_digest: preview.preview_digest,
        addition: draft.addition.trim() || undefined,
        assertions: normalizedAssertions,
        profile_ref: draft.profileRef.trim() || undefined,
        apply_mode: draft.applyMode,
      };
      await executeWrite('edit', args, binding);
      return;
    }

    if (!availability.confirm || !preview.can_apply) {
      setSubmitError(preview.blocked_reason || '当前不可确认发起调整。');
      return;
    }
    const args: TasksSteerConfirmArgs = {
      command_id: nextCommandId('steer-confirm'),
      task_id: binding.taskId,
      expected_revision: binding.revision,
      expected_backend_instance_id: binding.instanceId,
      expected_workspace_id: binding.workspaceId || undefined,
      expected_workspace_ref: binding.workspaceRef || undefined,
      expected_goal_id: binding.goalId || undefined,
      expected_run: binding.run || undefined,
      expected_config_revision: binding.configRevision || undefined,
      preview_digest: preview.preview_digest,
      steer_id: targetSteerId || undefined,
      addition: draft.addition.trim() || undefined,
      assertions: normalizedAssertions,
      profile_ref: draft.profileRef.trim() || undefined,
      apply_mode: draft.applyMode,
    };
    await executeWrite('confirm', args, binding);
  }, [
    availability.cancel,
    availability.confirm,
    availability.edit,
    binding,
    confirmedChecked,
    draft.addition,
    draft.applyMode,
    draft.assertions,
    draft.profileRef,
    executeWrite,
    mode,
    preview,
    previewStale,
    priorityAction,
    priorityNotice,
    submitting,
    targetSteerId,
    uncertain,
  ]);

  const verifyUncertainReadOnly = useCallback(async () => {
    if (!uncertain || !canReadTaskRef.current(uncertain.binding.taskId)) return;
    const gen = contextGenRef.current;
    setRefreshing(true);
    setSubmitError('');
    try {
      const latest = await client.getTask(uncertain.binding.taskId);
      if (gen !== contextGenRef.current) return;
      if (latest.instance_id && sessionInstanceId && latest.instance_id !== sessionInstanceId) {
        onInstanceMismatch(latest.instance_id);
        return;
      }
      if (!acceptTaskDetail(latest, uncertain.binding.taskId)) return;
      onTaskDetailUpdate(latest);
      const verdict = evaluateUncertainSteerVerification(uncertain, latest);
      setUncertain((prev) =>
        prev
          ? {
              ...prev,
              verifiedAt: new Date().toLocaleTimeString('zh-CN', { hour12: false }),
              verifiedOutcome: verdict.outcome,
              verifiedSummary: verdict.summary,
              canRetrySameCommand: verdict.canRetrySameCommand,
            }
          : null,
      );
      onNotice(verdict.summary);
    } catch (err: unknown) {
      if (gen !== contextGenRef.current) return;
      if (isBackendChangedError(err)) {
        onInstanceMismatch('');
        return;
      }
      setSubmitError(formatSteerError(err, '只读核对原任务失败，未重发原命令。'));
    } finally {
      if (gen === contextGenRef.current) {
        setRefreshing(false);
      }
    }
  }, [acceptTaskDetail, client, onInstanceMismatch, onNotice, onTaskDetailUpdate, sessionInstanceId, uncertain]);

  const retryUncertainSameCommand = useCallback(async () => {
    if (!uncertain || !uncertain.canRetrySameCommand || submitting || uncertain.kind === 'review') {
      return;
    }
    await executeWrite(
      uncertain.kind,
      uncertain.args as TasksSteerConfirmArgs | TasksSteerEditArgs | TasksSteerCancelArgs,
      uncertain.binding,
    );
  }, [executeWrite, submitting, uncertain]);

  const dismissUncertain = useCallback(() => {
    setUncertain(null);
    setSubmitError('');
  }, []);

  const checkProgressReadOnly = useCallback(async () => {
    if (checkingProgress) return;
    const gen = contextGenRef.current;
    setCheckingProgress(true);
    try {
      if (onReadOnlyProgressCheck) {
        await onReadOnlyProgressCheck();
      } else if (activeTaskId) {
        const latest = await client.getTask(activeTaskId);
        if (gen !== contextGenRef.current) return;
        if (latest.instance_id && sessionInstanceId && latest.instance_id !== sessionInstanceId) {
          onInstanceMismatch(latest.instance_id);
          return;
        }
        onTaskDetailUpdate(latest);
      }
      if (gen === contextGenRef.current) {
        onNotice('已完成只读进度核对（零模型调用，未改动对话草稿）。');
      }
    } catch (err: unknown) {
      if (gen !== contextGenRef.current) return;
      if (isBackendChangedError(err)) {
        onInstanceMismatch('');
        return;
      }
      onNotice(formatSteerError(err, '只读查进度失败。'));
    } finally {
      if (gen === contextGenRef.current) {
        setCheckingProgress(false);
      }
    }
  }, [
    activeTaskId,
    checkingProgress,
    client,
    onInstanceMismatch,
    onNotice,
    onReadOnlyProgressCheck,
    onTaskDetailUpdate,
    sessionInstanceId,
  ]);

  const openReview = useCallback(
    (options?: { taskId?: string; initialAction?: TaskSteerReviewAction }) => {
      const targetId = (options?.taskId ?? '').trim() || taskDetail?.task_id || activeTaskId;
      if (!targetId || !canReadTaskRef.current(targetId)) return;
      const gen = reviewGenRef.current;

      const matched =
        taskDetail && taskDetail.task_id === targetId
          ? taskDetail
          : loadedReviewDetail && loadedReviewDetail.task_id === targetId
            ? loadedReviewDetail
            : null;
      const rev = matched?.steer?.acceptance?.review ?? null;

      // 默认优先选择补断言复验或驳回，绝不自动核准、绝不自动勾选逐项核对
      const defaultAction: TaskSteerReviewAction =
        options?.initialAction ??
        (rev && !rev.machine_passed
          ? 'reject'
          : rev && rev.can_reverify
            ? 'reverify'
            : 'reject');

      setReviewTargetTaskId(targetId);
      setReviewActionState(defaultAction);
      setReviewCheckedSteerIds([]);
      setReviewConfirmedChecked(false);
      setReviewError('');
      setReviewDriftNotice('');
      setReviewOpen(true);

      // 始终执行一次只读刷新以拿取最新可信回执（避免使用过期的看板摘要）
      reviewReadCtrlRef.current?.abort();
      const ctrl = new AbortController();
      reviewReadCtrlRef.current = ctrl;
      setReviewLoading(true);
      void client
        .getTask(targetId, ctrl.signal)
        .then((latest) => {
          if (ctrl.signal.aborted || gen !== reviewGenRef.current) return;
          if (latest.instance_id && sessionInstanceId && latest.instance_id !== sessionInstanceId) {
            onInstanceMismatch(latest.instance_id);
            return;
          }
          if (!acceptTaskDetail(latest, targetId)) return;
          setLoadedReviewDetail(latest);
          if (!activeTaskId || activeTaskId === latest.task_id) {
            onTaskDetailUpdate(latest);
          }
          const latestRev = latest.steer?.acceptance?.review;
          if (latestRev && !latestRev.machine_passed) {
            setReviewActionState('reject');
          }
          if (matched) {
            const drift = describeSteerReviewDrift(matched, latest, rev);
            if (drift) {
              setReviewDriftNotice(`已刷新最新可信回执：${drift}。`);
            }
          }
        })
        .catch((err: unknown) => {
          if (ctrl.signal.aborted || gen !== reviewGenRef.current) return;
          if (isBackendChangedError(err)) {
            onInstanceMismatch('');
            return;
          }
          setReviewError(formatSteerError(err, '只读获取最新冻结候选回执失败，未发送任何写入请求。'));
        })
        .finally(() => {
          if (!ctrl.signal.aborted && gen === reviewGenRef.current) {
            setReviewLoading(false);
          }
        });
    },
    [
      acceptTaskDetail,
      activeTaskId,
      client,
      loadedReviewDetail,
      onInstanceMismatch,
      onTaskDetailUpdate,
      sessionInstanceId,
      taskDetail,
    ],
  );

  const closeReview = useCallback(() => {
    reviewReadCtrlRef.current?.abort();
    setReviewOpen(false);
    setReviewConfirmedChecked(false);
    setReviewError('');
  }, []);

  const setReviewAction = useCallback((next: TaskSteerReviewAction) => {
    setReviewActionState(next);
    setReviewConfirmedChecked(false);
    setReviewError('');
  }, []);

  const toggleReviewSteerItem = useCallback((steerId: string, checked: boolean) => {
    setReviewCheckedSteerIds((prev) => {
      if (checked) {
        return prev.includes(steerId) ? prev : [...prev, steerId];
      }
      return prev.filter((id) => id !== steerId);
    });
    setReviewError('');
  }, []);

  const setReviewReason = useCallback(
    (reason: string) => {
      setReviewReasonByKey((prev) => ({ ...prev, [reviewDraftKey]: reason }));
      setReviewError('');
    },
    [reviewDraftKey],
  );

  const setReviewAssertionDrafts = useCallback(
    (drafts: TaskSteerAssertionDraft[]) => {
      setReviewAssertionsByKey((prev) => ({ ...prev, [reviewDraftKey]: drafts }));
      setReviewConfirmedChecked(false);
      setReviewError('');
    },
    [reviewDraftKey],
  );

  const refreshReviewCrossClient = useCallback(async () => {
    const targetId = reviewTargetTaskId || reviewTaskDetail?.task_id || activeTaskId;
    if (!targetId || !canReadTaskRef.current(targetId)) return;
    const gen = reviewGenRef.current;
    reviewReadCtrlRef.current?.abort();
    const ctrl = new AbortController();
    reviewReadCtrlRef.current = ctrl;
    setReviewRefreshing(true);
    setReviewError('');
    setReviewDriftNotice('');
    try {
      const latest = await client.getTask(targetId, ctrl.signal);
      if (ctrl.signal.aborted || gen !== reviewGenRef.current) return;
      if (latest.instance_id && sessionInstanceId && latest.instance_id !== sessionInstanceId) {
        onInstanceMismatch(latest.instance_id);
        return;
      }
      if (!acceptTaskDetail(latest, targetId)) return;
      const prevDetail = reviewTaskDetail;
      const drift = describeSteerReviewDrift(
        prevDetail,
        latest,
        prevDetail?.steer?.acceptance?.review ?? null,
      );
      setLoadedReviewDetail(latest);
      if (!activeTaskId || activeTaskId === latest.task_id) {
        onTaskDetailUpdate(latest);
      }
      if (drift) {
        setReviewDriftNotice(`跨端核对发现复核状态变化：${drift}。已重置确认勾选，请核对最新回执。`);
        setReviewConfirmedChecked(false);
        setReviewCheckedSteerIds([]);
      } else {
        setReviewDriftNotice(`已跨端只读核对最新冻结候选回执（修订 r${latest.revision}），绑定未变化。`);
      }
    } catch (err: unknown) {
      if (ctrl.signal.aborted || gen !== reviewGenRef.current) return;
      if (isBackendChangedError(err)) {
        onInstanceMismatch('');
        return;
      }
      setReviewError(formatSteerError(err, '跨端只读核对冻结候选失败，未发送任何写入请求。'));
    } finally {
      if (!ctrl.signal.aborted && gen === reviewGenRef.current) {
        setReviewRefreshing(false);
      }
    }
  }, [
    acceptTaskDetail,
    activeTaskId,
    client,
    onInstanceMismatch,
    onTaskDetailUpdate,
    reviewTargetTaskId,
    reviewTaskDetail,
    sessionInstanceId,
  ]);

  const executeReviewWrite = useCallback(
    async (
      args: TasksSteerReviewArgs,
      snapBinding: TaskSteerBindingContext,
      action: TaskSteerReviewAction,
    ) => {
      if (!canReadTaskRef.current(snapBinding.taskId)) return;
      reviewWriteCtrlRef.current?.abort();
      const ctrl = new AbortController();
      reviewWriteCtrlRef.current = ctrl;
      const gen = reviewGenRef.current;

      setReviewSubmitting(true);
      setReviewError('');

      try {
        const updated = await client.reviewTaskSteer(args, ctrl.signal);
        if (ctrl.signal.aborted || gen !== reviewGenRef.current) return;
        if (updated.instance_id && sessionInstanceId && updated.instance_id !== sessionInstanceId) {
          onInstanceMismatch(updated.instance_id);
          return;
        }
        if (!acceptTaskDetail(updated, snapBinding.taskId)) return;
        setLoadedReviewDetail(updated);
        if (!activeTaskId || activeTaskId === updated.task_id) {
          onTaskDetailUpdate(updated);
        }
        setReviewUncertain(null);
        setReviewConfirmedChecked(false);
        setReviewCheckedSteerIds([]);

        const updatedReview = updated.steer?.acceptance?.review;
        if (action === 'reverify') {
          const passed = updatedReview?.status === 'reverified' || updated.stage === 'succeeded';
          onNotice(
            passed
              ? `补断言机器复验通过（冻结候选 ${args.expected_candidate_id || ''}，未新开 L2）。`
              : `补断言机器复验已完成：${steerReviewStatusLabel(updatedReview?.status)}（修订 r${updated.revision}）。`,
          );
          // 复验完成后保留弹窗以便用户直接查看每条 assertion_checks 结果
        } else if (action === 'approve') {
          onNotice(
            `已记录人工复核核准（修订 r${updated.revision}，已独立标注人工核准来源，未伪装机器通过）。`,
          );
          setReviewOpen(false);
        } else {
          onNotice(`已明确驳回冻结候选（修订 r${updated.revision}）。`);
          setReviewOpen(false);
        }
      } catch (err: unknown) {
        if (ctrl.signal.aborted || gen !== reviewGenRef.current) return;
        if (isBackendChangedError(err)) {
          onInstanceMismatch('');
          return;
        }
        const message = formatSteerError(err, '冻结候选复核提交未收到确定回执。');
        if (isUncertainCommandError(err)) {
          setReviewUncertain({
            kind: 'review',
            commandId: args.command_id,
            args,
            binding: snapBinding,
            reviewAction: action,
            reviewDigest: args.review_digest,
            permissionRef: args.permission_ref,
            reason: message,
            canRetrySameCommand: false,
          });
          setReviewConfirmedChecked(false);
          onNotice('复核提交结果未知，已停止重发；请先只读核对原任务。');
        } else {
          setReviewError(message);
          setReviewConfirmedChecked(false);
        }
      } finally {
        if (!ctrl.signal.aborted && gen === reviewGenRef.current) {
          setReviewSubmitting(false);
        }
      }
    },
    [acceptTaskDetail, activeTaskId, client, onInstanceMismatch, onNotice, onTaskDetailUpdate, sessionInstanceId],
  );

  const submitReview = useCallback(async () => {
    if (reviewSubmitting || reviewUncertain || !reviewConfirmedChecked) return;
    if (!availability.review) {
      setReviewError(
        availability.unavailableReasons['ui.tasks.steer.review'] ||
          '当前后台未开放冻结候选复核能力。',
      );
      return;
    }
    const detail = reviewTaskDetail;
    const rev = detail?.steer?.acceptance?.review ?? null;
    if (!detail || !rev) {
      setReviewError('尚未获取当前冻结候选的可信复核回执，请先刷新核对。');
      return;
    }
    if (detail.stage !== 'pending_review' || (rev.status !== 'pending' && rev.status !== 'expired')) {
      setReviewError(`当前任务不再处于待人工复核阶段（${steerReviewStatusLabel(rev.status)}），禁止提交。`);
      return;
    }
    if (!rev.permission_ref || !rev.review_digest) {
      setReviewError('当前回执缺少复核许可引用或复核绑定摘要，已禁止提交。');
      return;
    }

    // 强门禁：机器失败绝不可人工转绿或复验
    if (reviewAction === 'approve') {
      if (!rev.machine_passed || !rev.can_approve || rev.expired) {
        setReviewError(
          rev.blocked_reason ||
            (!rev.machine_passed
              ? '既有机器检查未通过，禁止人工确认放行或转绿。'
              : '人工复核审批已过期或当前不可核准。'),
        );
        return;
      }
      const unverified = rev.unverified_items ?? [];
      const unchecked = unverified.filter((it) => !reviewCheckedSteerIds.includes(it.steer_id));
      if (unchecked.length > 0) {
        setReviewError('请先逐项核对并勾选全部未核验补充要求，再执行人工核准。');
        return;
      }
    }

    let assertionsPayload: TasksSteerReviewArgs['assertions'];
    if (reviewAction === 'reverify') {
      if (!rev.machine_passed || !rev.can_reverify) {
        setReviewError(
          rev.blocked_reason || '既有机器检查未通过或当前不可补断言复验。',
        );
        return;
      }
      if (!reviewAssertionDrafts.length) {
        setReviewError('补断言复验至少需要填写 1 条声明式验收断言。');
        return;
      }
      const check = validateAssertionDrafts(reviewAssertionDrafts);
      if (!check.valid || !check.assertions.length) {
        setReviewError(check.globalError || '声明式断言不合法，请修正后再提交复验。');
        return;
      }
      assertionsPayload = check.assertions;
    }

    if (reviewAction === 'reject' && !rev.can_reject) {
      setReviewError(rev.blocked_reason || '当前不可执行驳回操作。');
      return;
    }

    const expectedSteerIds = (rev.unverified_items ?? [])
      .map((item) => item.steer_id)
      .filter(Boolean);
    const snapBinding: TaskSteerBindingContext = {
      instanceId: detail.instance_id || sessionInstanceId,
      workspaceId,
      workspaceRef: rev.workspace_ref || detail.workspace_ref || '',
      workspaceLabel: detail.workspace_label || workspaceLabel,
      goalId: rev.goal_id || detail.coding_sop?.goal_id || goalId,
      goalTitle,
      taskId: detail.task_id,
      revision: detail.revision,
      stage: detail.stage,
      run: rev.run,
      configRevision,
    };

    const args: TasksSteerReviewArgs = {
      command_id: nextCommandId(`steer-review-${reviewAction}`),
      task_id: detail.task_id,
      action: reviewAction,
      expected_revision: detail.revision,
      expected_backend_instance_id: detail.instance_id || sessionInstanceId,
      expected_workspace_id: workspaceId || undefined,
      expected_workspace_ref: rev.workspace_ref || detail.workspace_ref || undefined,
      expected_goal_id: rev.goal_id || detail.coding_sop?.goal_id || goalId || undefined,
      expected_goal_revision: rev.goal_revision || undefined,
      expected_run: rev.run || undefined,
      expected_grant_epoch: rev.grant_epoch,
      expected_patch_digest: rev.patch_digest || undefined,
      expected_candidate_id: rev.candidate_id || undefined,
      expected_steer_ids: expectedSteerIds.length > 0 ? expectedSteerIds : undefined,
      permission_ref: rev.permission_ref,
      review_digest: rev.review_digest,
      assertions: reviewAction === 'reverify' ? assertionsPayload : undefined,
      reason: reviewReason.trim() || undefined,
    };

    await executeReviewWrite(args, snapBinding, reviewAction);
  }, [
    availability.review,
    availability.unavailableReasons,
    configRevision,
    executeReviewWrite,
    goalId,
    goalTitle,
    reviewAction,
    reviewAssertionDrafts,
    reviewCheckedSteerIds,
    reviewConfirmedChecked,
    reviewReason,
    reviewSubmitting,
    reviewTaskDetail,
    reviewUncertain,
    sessionInstanceId,
    workspaceId,
    workspaceLabel,
  ]);

  const verifyReviewUncertainReadOnly = useCallback(async () => {
    if (!reviewUncertain || !canReadTaskRef.current(reviewUncertain.binding.taskId)) return;
    const gen = reviewGenRef.current;
    setReviewRefreshing(true);
    setReviewError('');
    try {
      const latest = await client.getTask(reviewUncertain.binding.taskId);
      if (gen !== reviewGenRef.current) return;
      if (latest.instance_id && sessionInstanceId && latest.instance_id !== sessionInstanceId) {
        onInstanceMismatch(latest.instance_id);
        return;
      }
      if (!acceptTaskDetail(latest, reviewUncertain.binding.taskId)) return;
      setLoadedReviewDetail(latest);
      if (!activeTaskId || activeTaskId === latest.task_id) {
        onTaskDetailUpdate(latest);
      }
      const verdict = evaluateUncertainSteerVerification(reviewUncertain, latest);
      setReviewUncertain((prev) =>
        prev
          ? {
              ...prev,
              verifiedAt: new Date().toLocaleTimeString('zh-CN', { hour12: false }),
              verifiedOutcome: verdict.outcome,
              verifiedSummary: verdict.summary,
              canRetrySameCommand: verdict.canRetrySameCommand,
            }
          : null,
      );
      onNotice(verdict.summary);
    } catch (err: unknown) {
      if (gen !== reviewGenRef.current) return;
      if (isBackendChangedError(err)) {
        onInstanceMismatch('');
        return;
      }
      setReviewError(formatSteerError(err, '只读核对冻结候选原任务失败，未重发原命令。'));
    } finally {
      if (gen === reviewGenRef.current) {
        setReviewRefreshing(false);
      }
    }
  }, [acceptTaskDetail, activeTaskId, client, onInstanceMismatch, onNotice, onTaskDetailUpdate, reviewUncertain, sessionInstanceId]);

  const retryReviewUncertainSameCommand = useCallback(async () => {
    if (
      !reviewUncertain ||
      !reviewUncertain.canRetrySameCommand ||
      reviewSubmitting ||
      reviewUncertain.kind !== 'review'
    ) {
      return;
    }
    const action = reviewUncertain.reviewAction ?? 'reject';
    await executeReviewWrite(
      reviewUncertain.args as TasksSteerReviewArgs,
      reviewUncertain.binding,
      action,
    );
  }, [executeReviewWrite, reviewSubmitting, reviewUncertain]);

  const dismissReviewUncertain = useCallback(() => {
    setReviewUncertain(null);
    setReviewError('');
  }, []);

  return {
    availability,
    open,
    mode,
    draft,
    targetSteerId,
    preview,
    previewLoading,
    previewError,
    previewStale,
    refreshing,
    driftNotice,
    submitting,
    submitError,
    confirmedChecked,
    uncertain,
    binding,
    priorityAction,
    priorityNotice,
    isTerminalTask,
    checkingProgress,
    reviewOpen,
    reviewTaskDetail,
    reviewAction,
    reviewCheckedSteerIds,
    reviewConfirmedChecked,
    reviewReason,
    reviewAssertionDrafts,
    reviewLoading,
    reviewRefreshing,
    reviewSubmitting,
    reviewError,
    reviewDriftNotice,
    reviewUncertain,
    setConfirmedChecked,
    updateDraft,
    openCreate,
    openEdit,
    openCancel,
    closeDialog,
    runPreview,
    refreshCrossClient,
    submitConfirmed,
    verifyUncertainReadOnly,
    retryUncertainSameCommand,
    dismissUncertain,
    checkProgressReadOnly,
    openReview,
    closeReview,
    setReviewAction,
    toggleReviewSteerItem,
    setReviewConfirmedChecked,
    setReviewReason,
    setReviewAssertionDrafts,
    refreshReviewCrossClient,
    submitReview,
    verifyReviewUncertainReadOnly,
    retryReviewUncertainSameCommand,
    dismissReviewUncertain,
  };
}
