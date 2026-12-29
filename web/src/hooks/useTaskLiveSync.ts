import { useCallback, useEffect, useLayoutEffect, useRef, useState } from 'react';
import type { TedaWebClient } from '../api/client';
import type { BoardOut, TaskDetailOut, TaskEventOut } from '../api/types';
import {
  isBackendChangedError,
  isCursorStaleError,
  isLaggingTaskDetail,
  isTaskTerminalStage,
  mergeTaskEventsInOrder,
} from '../t55/pendingUtils';

export const DEFAULT_LIVE_POLL_MS = 1500;
/** 看板空闲只读跟随节奏：明显低于活跃任务轮询，避免空看板时持续高频请求。 */
export const DEFAULT_IDLE_BOARD_POLL_MS = 2500;

export interface UseTaskLiveSyncOptions {
  client: TedaWebClient;
  sessionInstanceId: string;
  scopeKey: string;
  activeTaskId: string | null;
  taskDetail: TaskDetailOut | null;
  canBoardGet: boolean;
  canTasksGet: boolean;
  canTasksEvents: boolean;
  hasPendingItem: boolean;
  hasOpenPendingDialog: boolean;
  pollIntervalMs?: number;
  /** 空闲看板只读跟随间隔；未指定时使用低频默认值。 */
  idleBoardPollIntervalMs?: number;
  /** 用户主动暂停（例如撤回受管交接）后停止跟随，绝不自动复连。 */
  boardFollowPaused?: boolean;
  /**
   * 看板发现跟随的业务开关：仅当无选中目标、看板为空或整体看板空闲时开启。
   * 已选中目标且看板仍有活跃目标时关闭，避免工具只读跟随带来冗余看板读取。
   */
  boardFollowEnabled?: boolean;
  onTaskDetailUpdate: (detail: TaskDetailOut) => void;
  acceptsTaskDetail?: (detail: TaskDetailOut) => boolean;
  onBoardUpdate: (board: BoardOut) => void;
  onInstanceMismatch: (observedInstanceId: string) => void;
}

export interface LiveReadOnlyCheckResult {
  board: BoardOut | null;
  taskDetail: TaskDetailOut | null;
  events: TaskEventOut[];
  instanceMismatch: boolean;
}

/**
 * 待审批项指纹：只看仍需用户决定的权限引用（run/epoch/permission_ref），
 * 用于判断一次任务详情刷新是否改变了审批状态，从而决定是否补拉看板。
 */
function pendingApprovalSignature(detail: TaskDetailOut): string {
  if (!detail.pending?.length) return '';
  return detail.pending
    .map((item) => `${item.run}\u0000${item.grant_epoch ?? 0}\u0000${item.permission_ref}`)
    .sort()
    .join('\u0001');
}

/**
 * T55 串行轮询与按序事件订阅：
 * - 严格串行，不重叠发请求；
 * - 按 after_seq 游标有序合并 ui.tasks.events，命中 CursorStale 时自动回拉快照校正；
 * - 拒绝低修订/滞后任务快照回退；
 * - 卸载、切目标、注销时仅中止本机订阅，绝不发送任务取消命令。
 */
export function useTaskLiveSync({
  client,
  sessionInstanceId,
  scopeKey,
  activeTaskId,
  taskDetail,
  canBoardGet,
  canTasksGet,
  canTasksEvents,
  hasPendingItem,
  hasOpenPendingDialog,
  pollIntervalMs = DEFAULT_LIVE_POLL_MS,
  idleBoardPollIntervalMs = DEFAULT_IDLE_BOARD_POLL_MS,
  boardFollowPaused = false,
  boardFollowEnabled = true,
  onTaskDetailUpdate,
  acceptsTaskDetail,
  onBoardUpdate,
  onInstanceMismatch,
}: UseTaskLiveSyncOptions) {
  const [taskEvents, setTaskEvents] = useState<TaskEventOut[]>([]);
  const [eventTailRevision, setEventTailRevision] = useState<number>();
  const [eventsError, setEventsError] = useState('');
  // 事件页返回的归档标记：只增不减，供详情页说明当前仅是未归档部分。
  const [archivedEvents, setArchivedEvents] = useState(0);
  const [archivedBeforeSeq, setArchivedBeforeSeq] = useState(0);
  const [pageVisible, setPageVisible] = useState(
    () => typeof document === 'undefined' || document.visibilityState !== 'hidden',
  );

  const eventScope = useRef<{ key: string; lifetime: AbortController } | null>(null);
  const eventScopeKey = JSON.stringify([sessionInstanceId, scopeKey, activeTaskId]);
  const afterSeqRef = useRef(0);
  const eventsRef = useRef<TaskEventOut[]>([]);
  const archivedEventsRef = useRef(0);
  const archivedBeforeSeqRef = useRef(0);
  // 事件推进后详情/看板读取失败时置位，下一轮即使没有新事件也补读，避免审批状态漏读。
  const detailRetryRef = useRef(false);
  const boardRetryRef = useRef(false);
  const taskDetailRef = useRef<TaskDetailOut | null>(taskDetail);
  const hasPendingItemRef = useRef(hasPendingItem);
  const hasOpenPendingDialogRef = useRef(hasOpenPendingDialog);
  const onTaskDetailUpdateRef = useRef(onTaskDetailUpdate);
  const acceptsTaskDetailRef = useRef(acceptsTaskDetail);
  const onBoardUpdateRef = useRef(onBoardUpdate);
  const onInstanceMismatchRef = useRef(onInstanceMismatch);
  // 旧实例/会话失效后置位，直到会话实例或工作区切换才解除，避免挂起页面继续复连。
  const instanceInvalidatedRef = useRef(false);

  useEffect(() => {
    instanceInvalidatedRef.current = false;
  }, [sessionInstanceId, scopeKey]);

  useEffect(() => {
    if (typeof document === 'undefined') {
      return;
    }
    const handleVisibilityChange = () => {
      setPageVisible(document.visibilityState !== 'hidden');
    };
    document.addEventListener('visibilitychange', handleVisibilityChange);
    return () => document.removeEventListener('visibilitychange', handleVisibilityChange);
  }, []);

  useEffect(() => {
    taskDetailRef.current = taskDetail;
  }, [taskDetail]);

  useEffect(() => {
    hasPendingItemRef.current = hasPendingItem;
    hasOpenPendingDialogRef.current = hasOpenPendingDialog;
  }, [hasPendingItem, hasOpenPendingDialog]);

  useEffect(() => {
    onTaskDetailUpdateRef.current = onTaskDetailUpdate;
    acceptsTaskDetailRef.current = acceptsTaskDetail;
    onBoardUpdateRef.current = onBoardUpdate;
    onInstanceMismatchRef.current = onInstanceMismatch;
  }, [acceptsTaskDetail, onTaskDetailUpdate, onBoardUpdate, onInstanceMismatch]);

  // 切换目标或任务时重置事件游标与时间线
  useLayoutEffect(() => {
    const scope = new AbortController();
    eventScope.current = { key: eventScopeKey, lifetime: scope };
    afterSeqRef.current = 0;
    eventsRef.current = [];
    archivedEventsRef.current = 0;
    archivedBeforeSeqRef.current = 0;
    detailRetryRef.current = false;
    boardRetryRef.current = false;
    setTaskEvents([]);
    setEventTailRevision(undefined);
    setEventsError('');
    setArchivedEvents(0);
    setArchivedBeforeSeq(0);
    return () => scope.abort();
  }, [eventScopeKey]);

  const checkInstance = useCallback(
    (observed?: string): boolean => {
      if (observed && sessionInstanceId && observed !== sessionInstanceId) {
        onInstanceMismatchRef.current(observed);
        return false;
      }
      return true;
    },
    [sessionInstanceId],
  );

  // 执行一次纯只读的串行拉取（先按序补事件，再拉任务详情与看板）
  const runReadOnlySyncStep = useCallback(
    async (
      signal: AbortSignal,
      options: { forceTaskGet?: boolean; forceBoardGet?: boolean } = {},
    ): Promise<LiveReadOnlyCheckResult> => {
      const scope = eventScope.current;
      const expired = () =>
        signal.aborted || scope?.key !== eventScopeKey || scope.lifetime.signal.aborted ||
        scope !== eventScope.current;
      const staleResult = { board: null, taskDetail: null, events: [], instanceMismatch: false };
      if (expired()) return staleResult;
      let latestDetail = taskDetailRef.current;
      let latestBoard: BoardOut | null = null;
      let needTaskGet = Boolean(options.forceTaskGet) || detailRetryRef.current;
      let needBoardGet = Boolean(options.forceBoardGet) || boardRetryRef.current;

      if (activeTaskId && canTasksEvents) {
        try {
          let pages = 0;
          let hasMore = true;
          while (hasMore && pages < 3 && !expired()) {
            pages += 1;
            const evRes = await client.getTaskEvents(
              { task_id: activeTaskId, after_seq: afterSeqRef.current, limit: 100 },
              signal,
            );
            if (expired()) return staleResult;
            if (!checkInstance(evRes.instance_id)) {
              return { board: null, taskDetail: latestDetail, events: eventsRef.current, instanceMismatch: true };
            }
            if (evRes.task_id && evRes.task_id !== activeTaskId) {
              break;
            }
            setEventTailRevision(!evRes.has_more && isTaskTerminalStage(evRes.stage) && evRes.revision > 0
              ? evRes.revision : undefined);
            let addedEvents = false;
            if (evRes.events?.length) {
              const merged = mergeTaskEventsInOrder(eventsRef.current, evRes.events);
              // 仅当确实合并进新序号才算事件推进；服务端重复投递旧事件不得触发额外读取。
              addedEvents = merged.length > eventsRef.current.length;
              eventsRef.current = merged;
              setTaskEvents(merged);
            }
            if (evRes.next_seq > afterSeqRef.current) {
              afterSeqRef.current = evRes.next_seq;
            }
            const archivedCount = evRes.archived_events ?? 0;
            if (archivedCount > archivedEventsRef.current) {
              archivedEventsRef.current = archivedCount;
              setArchivedEvents(archivedCount);
            }
            const archivedBefore = evRes.archived_before_seq ?? 0;
            if (archivedBefore > archivedBeforeSeqRef.current) {
              archivedBeforeSeqRef.current = archivedBefore;
              setArchivedBeforeSeq(archivedBefore);
            }
            const cur = taskDetailRef.current;
            // 修订号不随 permission_requested 等进度事件递增，任务详情里的待审批项却会变化；
            // 因此只要时间线确有新事件，就必须重读一次任务详情，不能只依赖修订/阶段变化。
            const snapshotChanged = Boolean(
              !cur ||
                (evRes.revision > 0 && evRes.revision > cur.revision) ||
                (evRes.stage && evRes.stage !== cur.stage && evRes.revision >= cur.revision),
            );
            if (addedEvents || snapshotChanged) {
              needTaskGet = true;
              if (snapshotChanged) {
                needBoardGet = true;
              }
            }
            hasMore = Boolean(evRes.has_more);
          }
          setEventsError('');
        } catch (err: unknown) {
          if (expired()) return staleResult;
          if (isBackendChangedError(err)) {
            return { board: null, taskDetail: latestDetail, events: eventsRef.current, instanceMismatch: true };
          }
          if (isCursorStaleError(err)) {
            afterSeqRef.current = 0;
            needTaskGet = true;
            setEventsError('事件游标已落后，正在重新对齐任务快照...');
          } else {
            setEventsError(err instanceof Error ? err.message : '拉取任务事件失败。');
          }
        }
      }

      const pollPending = hasPendingItemRef.current || hasOpenPendingDialogRef.current;

      if (activeTaskId && canTasksGet && (needTaskGet || pollPending)) {
        try {
          const detail = await client.getTask(activeTaskId, signal);
          if (expired()) return staleResult;
          if (!checkInstance(detail.instance_id)) {
            return { board: null, taskDetail: latestDetail, events: eventsRef.current, instanceMismatch: true };
          }
          if (detail.task_id === activeTaskId && !isLaggingTaskDetail(taskDetailRef.current, detail)) {
            if (acceptsTaskDetailRef.current?.(detail) === false) {
              onTaskDetailUpdateRef.current(detail);
              return staleResult;
            }
            // 待审批项出现或消失时补拉一次看板，让目标卡片上的待审批引用同步；
            // 其余事件推进只读任务详情，避免高频整板请求。
            if (
              taskDetailRef.current &&
              pendingApprovalSignature(taskDetailRef.current) !== pendingApprovalSignature(detail)
            ) {
              needBoardGet = true;
            }
            taskDetailRef.current = detail;
            latestDetail = detail;
            detailRetryRef.current = false;
            onTaskDetailUpdateRef.current(detail);
          }
        } catch (err: unknown) {
          if (expired()) return staleResult;
          if (isBackendChangedError(err)) {
            return { board: null, taskDetail: latestDetail, events: eventsRef.current, instanceMismatch: true };
          }
          detailRetryRef.current = true;
        }
      }

      if (canBoardGet && (needBoardGet || pollPending)) {
        try {
          const boardOut = await client.getBoard({}, signal);
          if (expired()) return staleResult;
          if (!checkInstance(boardOut.instance_id)) {
            return { board: null, taskDetail: latestDetail, events: eventsRef.current, instanceMismatch: true };
          }
          latestBoard = boardOut;
          boardRetryRef.current = false;
          onBoardUpdateRef.current(boardOut);
        } catch (err: unknown) {
          if (expired()) return staleResult;
          if (isBackendChangedError(err)) {
            return { board: null, taskDetail: latestDetail, events: eventsRef.current, instanceMismatch: true };
          }
          boardRetryRef.current = true;
        }
      }

      return {
        board: latestBoard,
        taskDetail: latestDetail,
        events: eventsRef.current,
        instanceMismatch: false,
      };
    },
    [
      activeTaskId,
      canBoardGet,
      canTasksEvents,
      canTasksGet,
      checkInstance,
      client,
      eventScopeKey,
    ],
  );

  // 任务首次聚焦时立即拉取一次按序事件（不等待首个轮询间隔）
  useEffect(() => {
    if (!activeTaskId || !canTasksEvents) {
      return;
    }
    const ctrl = new AbortController();
    void runReadOnlySyncStep(ctrl.signal, { forceTaskGet: false, forceBoardGet: false });
    return () => {
      ctrl.abort();
    };
  }, [activeTaskId, canTasksEvents, scopeKey, runReadOnlySyncStep]);

  const taskNeedsPolling = Boolean(
    activeTaskId && canTasksEvents && (
      !taskDetail || !isTaskTerminalStage(taskDetail.stage) ||
      (eventTailRevision !== taskDetail.revision && taskEvents.length > 0)
    ),
  );
  const shouldPoll = taskNeedsPolling || hasPendingItem || hasOpenPendingDialog;

  // 串行轮询：当前一轮结束后再调度下一轮，卸载/切换时仅结束订阅
  useEffect(() => {
    if (!shouldPoll) {
      return;
    }

    let cancelled = false;
    let timer: number | undefined;
    let activeCtrl: AbortController | null = null;

    const scheduleNext = () => {
      if (cancelled) return;
      timer = window.setTimeout(() => {
        if (cancelled) return;
        const ctrl = new AbortController();
        activeCtrl = ctrl;
        void runReadOnlySyncStep(ctrl.signal)
          .then((res) => {
            if (cancelled || ctrl.signal.aborted || res.instanceMismatch) {
              return;
            }
            scheduleNext();
          })
          .catch(() => {
            if (!cancelled && !ctrl.signal.aborted) {
              scheduleNext();
            }
          })
          .finally(() => {
            if (activeCtrl === ctrl) {
              activeCtrl = null;
            }
          });
      }, pollIntervalMs);
    };

    scheduleNext();

    return () => {
      cancelled = true;
      if (timer !== undefined) {
        window.clearTimeout(timer);
      }
      activeCtrl?.abort();
    };
  }, [shouldPoll, pollIntervalMs, runReadOnlySyncStep]);

  // 看板空闲只读跟随：无选中目标、任务终态且无待处理项时仍低频读取看板，
  // 让另一端（受管实例或 TUI）新增/更新目标自动出现；只读、绝不写命令或抢选目标。
  const idleBoardFollow = Boolean(
    canBoardGet &&
      boardFollowEnabled &&
      !shouldPoll &&
      pageVisible &&
      !boardFollowPaused,
  );

  useEffect(() => {
    if (!idleBoardFollow) {
      return;
    }

    let cancelled = false;
    let timer: number | undefined;
    let activeCtrl: AbortController | null = null;
    let errorCount = 0;

    function scheduleNext(delayMs: number) {
      if (cancelled || instanceInvalidatedRef.current) return;
      if (typeof document !== 'undefined' && document.visibilityState === 'hidden') return;
      timer = window.setTimeout(() => {
        void tick();
      }, delayMs);
    }

    async function tick() {
      if (
        cancelled ||
        instanceInvalidatedRef.current ||
        (typeof document !== 'undefined' && document.visibilityState === 'hidden')
      ) {
        return;
      }
      const ctrl = new AbortController();
      activeCtrl = ctrl;
      try {
        const boardOut = await client.getBoard({}, ctrl.signal);
        if (cancelled || ctrl.signal.aborted) return;
        if (!checkInstance(boardOut.instance_id)) {
          instanceInvalidatedRef.current = true;
          return;
        }
        errorCount = 0;
        onBoardUpdateRef.current(boardOut);
      } catch (err: unknown) {
        if (cancelled || ctrl.signal.aborted) return;
        if (isBackendChangedError(err)) {
          instanceInvalidatedRef.current = true;
          return;
        }
        errorCount = Math.min(errorCount + 1, 3);
      } finally {
        if (activeCtrl === ctrl) {
          activeCtrl = null;
        }
        if (!cancelled && !instanceInvalidatedRef.current) {
          scheduleNext(idleBoardPollIntervalMs * (errorCount + 1));
        }
      }
    }

    scheduleNext(idleBoardPollIntervalMs);

    return () => {
      cancelled = true;
      if (timer !== undefined) {
        window.clearTimeout(timer);
      }
      activeCtrl?.abort();
    };
  }, [idleBoardFollow, idleBoardPollIntervalMs, client, checkInstance]);

  return {
    taskEvents,
    eventTailRevision,
    eventsError,
    archivedEvents,
    archivedBeforeSeq,
    runReadOnlySyncStep,
  };
}
