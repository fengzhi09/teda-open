import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import type { TedaWebClient } from '../api/client';
import { goalTaskRows, matchesTaskScope, type GoalTaskRow } from '../hooks/workbenchTaskScope';
import type {
  BoardGoal,
  BoardOut,
  CapabilitiesOut,
  TaskDetailOut,
  TaskEventOut,
  TaskSummaryOut,
  TasksEventsOut,
  TasksListOut,
  WebSessionOut,
} from '../api/types';

export interface RunItem {
  id: string;
  task?: TaskSummaryOut;
  goal?: BoardGoal;
  history?: { goalId: string; title: string; task: GoalTaskRow };
  projectGoal?: boolean;
  detail?: TaskDetailOut;
}

const POLL_MS = 5000;
const EMPTY_EVENTS: TaskEventOut[] = [];
const EMPTY_TASKS: TaskSummaryOut[] = [];

function isAbort(err: unknown): boolean {
  return Boolean(err && typeof err === 'object' && (err as { name?: unknown }).name === 'AbortError');
}

function errorText(err: unknown, fallback: string): string {
  if (typeof err === 'string' && err.trim()) return err.trim();
  if (err && typeof err === 'object') {
    const data = err as { message?: unknown; detail?: unknown; reason?: unknown; error?: unknown };
    for (const key of ['message', 'detail', 'reason', 'error'] as const) {
      const value = data[key];
      if (typeof value === 'string' && value.trim()) return value.trim();
    }
  }
  return fallback;
}

// 仅按 caps.functions 判断读权限，缺失时降级为不请求
function canCall(caps: CapabilitiesOut | null, fn: string): boolean {
  if (!caps) return false;
  return Boolean(caps.functions?.includes(fn) && !caps.unavailable?.some((item) => item.func_name === fn));
}

function canRead(caps: CapabilitiesOut | null, domain: 'board' | 'tasks'): boolean {
  return canCall(caps, domain === 'board' ? 'ui.board.get' : 'ui.tasks.list');
}

async function fetchTasks(
  client: TedaWebClient,
  instanceId: string,
  signal: AbortSignal,
  isCurrent: () => boolean,
): Promise<{ list: TaskSummaryOut[]; error: string }> {
  const byId = new Map<string, TaskSummaryOut>();
  const seen = new Set<string>();
  let cursor = '';
  let error = '';
  for (let page = 0; page < 100; page += 1) {
    if (signal.aborted || !isCurrent()) break;
    try {
      const res: TasksListOut = await client.listTasks({ limit: 100, cursor }, signal);
      if (signal.aborted || !isCurrent()) break;
      if (res.instance_id && res.instance_id !== instanceId) return { list: [], error: '任务列表来自另一实例。' };
      for (const task of res.tasks ?? []) byId.set(task.task_id, task);
      if (!res.has_more) break;
      const next = (res.next_cursor ?? '').trim();
      // 空游标、重复游标立即停止，避免死循环
      if (!next || next === cursor || seen.has(next)) break;
      seen.add(next);
      cursor = next;
    } catch (err) {
      if (!isAbort(err) && !signal.aborted) error = errorText(err, '任务列表刷新失败');
      break;
    }
  }
  return { list: Array.from(byId.values()), error };
}

function mergeEvents(prev: TaskEventOut[], incoming: TaskEventOut[]): TaskEventOut[] {
  if (!incoming.length) return prev;
  const map = new Map<number, TaskEventOut>();
  for (const event of prev) map.set(event.seq, event);
  let changed = false;
  for (const event of incoming) {
    if (!map.has(event.seq)) {
      map.set(event.seq, event);
      changed = true;
    }
  }
  if (!changed) return prev;
  return Array.from(map.values()).sort((a, b) => a.seq - b.seq);
}

function buildItems(board: BoardOut | null, tasks: TaskSummaryOut[], projectGoal?: string): RunItem[] {
  const byId = new Map<string, RunItem>();
  const order: string[] = [];
  const ensure = (id: string): RunItem => {
    let item = byId.get(id);
    if (!item) {
      item = { id };
      byId.set(id, item);
      order.push(id);
    }
    return item;
  };

  for (const goal of board?.goals ?? []) {
    const current = goal.current_task;
    if (current) {
      ensure(current.task_id).goal = goal;
    }
    const extra = goal.id === projectGoal || Boolean(goal.pending_question) || (goal.runs?.length ?? 0) > 0;
    if (extra) {
      const item = ensure(current ? current.task_id : 'goal:' + goal.id);
      item.goal = goal;
      if (goal.id === projectGoal && !current) item.projectGoal = true;
    }
  }
  for (const goal of board?.goals ?? []) {
    for (const task of goalTaskRows(goal)) {
      const item = ensure(task.task_id);
      if (!item.goal && !item.history) item.history = { goalId: goal.id, title: goal.title, task };
    }
  }
  for (const task of tasks) {
    ensure(task.task_id).task = task;
  }
  return order.map((id) => byId.get(id) as RunItem);
}

export function useRuns(
  client: TedaWebClient,
  session: WebSessionOut,
  caps: CapabilitiesOut | null,
  board: BoardOut | null,
  active: boolean,
  selectedId: string | null,
  projectGoal?: string,
  activity?: { goalId?: string; revision?: number; projectRuns?: boolean },
): { board: BoardOut | null; items: RunItem[]; events: TaskEventOut[]; loading: boolean; error: string; refresh: () => void; updateBoard: (next: BoardOut) => void } {
  const isCurrent = useCallback(() => {
    const current = client.getSessionMeta();
    return current?.instance_id === session.instance_id && current.csrf === session.csrf;
  }, [client, session.instance_id, session.csrf]);
  const boardOk = (!activity || activity.projectRuns || Boolean(activity.goalId)) && canRead(caps, 'board');
  const tasksOk = (!activity || activity.projectRuns) && canRead(caps, 'tasks');
  const boardGoal = activity?.projectRuns ? undefined : activity?.goalId;
  const boardGoalRevision = boardGoal ? activity?.revision : undefined;
  const workspaceId = caps?.workspace?.workspace_id;
  const taskScope = JSON.stringify([session.instance_id, session.csrf, workspaceId]);
  const boardScope = JSON.stringify([taskScope, boardGoal, boardGoalRevision]);

  const [boardSnapshot, setBoardSnapshot] = useState<{ scope: string; data: BoardOut } | null>(null);
  const latestBoard = boardOk && boardSnapshot?.scope === boardScope ? boardSnapshot.data : boardOk && !boardGoal ? board : null;
  const updateBoard = useCallback((next: BoardOut) => {
    if (boardGoal) next = { ...next, goals: next.goals.filter(goal => goal.id === boardGoal &&
      (!boardGoalRevision || goal.revision === boardGoalRevision)) };
    setBoardSnapshot(snapshot => {
      const previous = snapshot?.scope === boardScope ? snapshot.data : undefined;
      if (previous?.instance_id !== next.instance_id) return { scope: boardScope, data: next };
      const byId = new Map(previous.goals.map(goal => [goal.id, goal]));
      const goals = next.goals.map(goal => {
        const cached = byId.get(goal.id);
        return cached && cached.revision > goal.revision ? cached : goal;
      });
      return { scope: boardScope, data: { ...next, goals } };
    });
  }, [boardGoal, boardGoalRevision, boardScope]);
  const [taskList, setTaskList] = useState<{ scope: string; list: TaskSummaryOut[] } | null>(null);
  const tasks = tasksOk && taskList?.scope === taskScope ? taskList.list : EMPTY_TASKS;
  const [taskReply, setTaskView] = useState<{ scope: string; taskId: string; detail?: TaskDetailOut; events: TaskEventOut[] } | null>(null);
  const taskView = taskReply?.scope === taskScope ? taskReply : null;
  const [boardError, setBoardError] = useState('');
  const [detailError, setDetailError] = useState('');
  const [eventsError, setEventsError] = useState('');
  const [loading, setLoading] = useState(false);
  const [tick, setTick] = useState(0);

  const aliveRef = useRef(true);
  const loadingRef = useRef(0);
  const detailRefreshRef = useRef<(() => void) | null>(null);

  useEffect(() => {
    aliveRef.current = true;
    return () => {
      aliveRef.current = false;
    };
  }, []);

  useEffect(() => {
    if (board && !boardGoal) updateBoard(board);
  }, [board, boardGoal, updateBoard]);

  const begin = useCallback(() => {
    loadingRef.current += 1;
    if (aliveRef.current) setLoading(true);
  }, []);

  const finish = useCallback(() => {
    loadingRef.current = Math.max(0, loadingRef.current - 1);
    if (aliveRef.current && loadingRef.current === 0) setLoading(false);
  }, []);

  const refresh = useCallback(() => {
    setTick((value) => value + 1);
    detailRefreshRef.current?.();
  }, []);

  useEffect(() => {
    if (!active || !boardOk && !tasksOk) {
      setBoardError('');
      return;
    }
    const controller = new AbortController();
    let busy = false;

    const load = async () => {
      if (busy || controller.signal.aborted || !isCurrent()) return;
      busy = true;
      begin();
      let message = '';
      try {
        const jobs: Promise<void>[] = [];
        if (boardOk) {
          jobs.push(
            (async () => {
              try {
                const data: BoardOut = await client.getBoard({
                  include_closed: true, ...(boardGoal && { goal_id: boardGoal }),
                }, controller.signal);
                if (!controller.signal.aborted && isCurrent() && data.instance_id === session.instance_id &&
                    (!workspaceId || data.workspace?.workspace_id === workspaceId)) updateBoard(data);
              } catch (err) {
                if (!isAbort(err) && !controller.signal.aborted) message = errorText(err, '看板刷新失败');
              }
            })(),
          );
        }
        if (tasksOk) {
          jobs.push(
            (async () => {
              const result = await fetchTasks(client, session.instance_id, controller.signal, isCurrent);
              if (controller.signal.aborted || !isCurrent()) return;
              if (result.error) message = result.error;
              setTaskList({ scope: taskScope, list: result.list });
            })(),
          );
        }
        await Promise.all(jobs);
        if (!controller.signal.aborted) setBoardError(message);
      } finally {
        busy = false;
        finish();
      }
    };

    void load();
    const timer = window.setInterval(() => {
      void load();
    }, POLL_MS);
    return () => {
      window.clearInterval(timer);
      controller.abort();
    };
  }, [active, boardOk, tasksOk, client, tick, begin, finish, isCurrent, boardGoal, workspaceId, taskScope, session.instance_id, updateBoard]);

  const baseItems = useMemo(() => buildItems(latestBoard, tasks, projectGoal), [latestBoard, tasks, projectGoal]);
  const selectedTask = baseItems.find(item => item.id === selectedId && !item.id.startsWith('goal:'));
  const idForDetail = selectedTask?.id;
  const taskGoalId = selectedTask?.goal?.id ?? selectedTask?.history?.goalId ?? null;

  // 打开卡片才读取详情与事件，切换时立即隔离旧任务
  useEffect(() => {
    if (!active || !idForDetail) {
      setTaskView(null);
      setDetailError('');
      setEventsError('');
      detailRefreshRef.current = null;
      return;
    }
    const taskId = idForDetail;
    setTaskView({ scope: taskScope, taskId, events: [] });
    setDetailError('');
    setEventsError('');
    const controller = new AbortController();
    let detailBusy = false;
    let eventsBusy = false;
    let afterSeq = 0;
    let eventList: TaskEventOut[] = [];
    let scopeVerified = !taskGoalId || !canCall(caps, 'ui.tasks.get');

    const loadDetail = async () => {
      if (!canCall(caps, 'ui.tasks.get') || detailBusy || controller.signal.aborted || !isCurrent()) return;
      detailBusy = true;
      begin();
      try {
        const detail: TaskDetailOut = await client.getTask(taskId, controller.signal);
        if (controller.signal.aborted || !isCurrent()) return;
        scopeVerified = matchesTaskScope(detail, taskId, session.instance_id, taskGoalId);
        if (!scopeVerified) {
          setDetailError('任务回执与当前工程、目标或任务不匹配。');
          setTaskView({ scope: taskScope, taskId, events: [] });
          return;
        }
        setDetailError('');
        setTaskView({ scope: taskScope, taskId, detail, events: eventList });
      } catch (err) {
        if (!isAbort(err) && !controller.signal.aborted) setDetailError(errorText(err, '详情加载失败'));
      } finally {
        detailBusy = false;
        finish();
      }
    };

    const loadEvents = async () => {
      if (!canCall(caps, 'ui.tasks.events') || eventsBusy || controller.signal.aborted || !isCurrent()) return;
      eventsBusy = true;
      begin();
      try {
        for (let page = 0; page < 50 && !controller.signal.aborted && isCurrent(); page += 1) {
          const before = afterSeq;
          const res: TasksEventsOut = await client.getTaskEvents(
            { task_id: taskId, after_seq: afterSeq, limit: 200 },
            controller.signal,
          );
          if (controller.signal.aborted || !isCurrent()) return;
          if (res.task_id !== taskId || res.instance_id && res.instance_id !== session.instance_id) return;
          const merged = mergeEvents(eventList, res.events ?? []);
          const changed = merged !== eventList;
          eventList = merged;
          let maxSeq = afterSeq;
          for (const event of eventList) if (event.seq > maxSeq) maxSeq = event.seq;
          const next = typeof res.next_seq === 'number' && Number.isFinite(res.next_seq) ? res.next_seq : maxSeq;
          afterSeq = Math.max(before, maxSeq, next);
          setEventsError('');
          if (changed && scopeVerified) {
            setTaskView((prev) => {
              const detail = prev && prev.taskId === taskId ? prev.detail : undefined;
              return { scope: taskScope, taskId, detail, events: eventList };
            });
          }
          if (!res.has_more) break;
          if (afterSeq <= before) break;
        }
      } catch (err) {
        if (!isAbort(err) && !controller.signal.aborted) setEventsError(errorText(err, '事件加载失败'));
      } finally {
        eventsBusy = false;
        finish();
      }
    };

    const runOnce = () => {
      void loadDetail();
      void loadEvents();
    };
    detailRefreshRef.current = runOnce;
    runOnce();
    const timer = window.setInterval(runOnce, POLL_MS);
    return () => {
      controller.abort();
      window.clearInterval(timer);
      if (detailRefreshRef.current === runOnce) detailRefreshRef.current = null;
    };
  }, [active, caps, idForDetail, taskGoalId, taskScope, session.instance_id, client, begin, finish, isCurrent]);

  const items = useMemo(() => {
    if (!idForDetail || !taskView || taskView.taskId !== idForDetail || !taskView.detail) return baseItems;
    const detail = taskView.detail;
    return matchesTaskScope(detail, idForDetail, session.instance_id, taskGoalId)
      ? baseItems.map(item => item.id === idForDetail ? { ...item, detail } : item) : baseItems;
  }, [baseItems, idForDetail, session.instance_id, taskGoalId, taskView]);

  const events: TaskEventOut[] = idForDetail && taskView && taskView.taskId === idForDetail ? taskView.events : EMPTY_EVENTS;
  const taskError = idForDetail && taskView && taskView.taskId === idForDetail ? detailError || eventsError : '';

  return useMemo(() => ({ board: latestBoard, items, events, loading, error: boardError || taskError, refresh, updateBoard }),
    [latestBoard, items, events, loading, boardError, taskError, refresh, updateBoard]);
}
