import { useCallback, useLayoutEffect, useMemo, useRef, useState } from 'react';
import { normalizeProblemCode, WebAPIError } from '../api/client';
import type { TedaWebClient } from '../api/client';
import type { BoardOut, CapabilitiesOut, TaskDetailOut, WebSessionOut } from '../api/types';
import { isCodingSuite } from '../goalStart/binding';
import { hasUnconfirmedTaskStop } from '../t55/pendingUtils';
import type { RunItem } from './useRuns';

export interface RetryTarget {
  projectId: string;
  workspaceId: string;
  workspaceRef: string;
  instanceId: string;
  taskId: string;
  goalId?: string;
  goalRevision?: number;
  revision: number;
  title: string;
  commandId: string;
}

type Attempt = {
  target: RetryTarget;
  phase: 'checking' | 'sending' | 'accepted' | 'uncertain' | 'blocked' | 'rejected';
  message: string;
};

type Options = {
  projectId: string;
  client: TedaWebClient;
  session: WebSessionOut;
  caps: CapabilitiesOut | null;
  run?: RunItem;
  allowed: boolean;
  refresh: () => void;
};

function isRetryableTask(detail: TaskDetailOut) {
  return (detail.stage === 'failed' || detail.stage === 'verification_failed') &&
    detail.capabilities?.execution_available === true && !hasUnconfirmedTaskStop(detail);
}

function retryTarget(options: Options): RetryTarget | null {
  const { run, caps, session } = options;
  const detail = run?.detail;
  if (!options.allowed || !run || !detail || !isRetryableTask(detail) || !detail.workspace_ref ||
      !caps?.workspace?.workspace_id || caps.workspace.read_only || !caps.tasks.execution_available ||
      !session.instance_id || caps.instance_id !== session.instance_id || detail.instance_id !== session.instance_id ||
      detail.task_id !== run.id || !Number.isSafeInteger(detail.revision) || detail.revision < 1) return null;
  const goal = run.goal;
  if ((goal && (goal.status !== 'active' || goal.pending_question || goal.current_task?.task_id !== detail.task_id)) ||
      (goal && detail.coding_sop?.goal_id && goal.id !== detail.coding_sop.goal_id)) return null;
  if (!detail.coding_sop && !detail.runs?.some((entry) => entry.coding_prompts) &&
      !isCodingSuite(goal?.current_task?.suite_id || goal?.suite?.suite_id || '')) return null;
  return {
    projectId: options.projectId,
    workspaceId: caps.workspace.workspace_id,
    workspaceRef: detail.workspace_ref,
    instanceId: session.instance_id,
    taskId: detail.task_id,
    goalId: goal?.id || detail.coding_sop?.goal_id,
    goalRevision: goal?.spec_revision,
    revision: detail.revision,
    title: goal?.title || detail.goal || detail.task_id,
    // The backend deduplicates the same task and revision even across page reloads.
    commandId: `retry-${detail.task_id}-${detail.revision}`,
  };
}

function sameTask(left: RetryTarget | null, right: RetryTarget) {
  return left !== null && left.projectId === right.projectId && left.workspaceId === right.workspaceId &&
    left.workspaceRef === right.workspaceRef && left.instanceId === right.instanceId &&
    left.taskId === right.taskId && left.goalId === right.goalId && left.goalRevision === right.goalRevision;
}

function matchesGoal(board: BoardOut, target: RetryTarget) {
  const goal = board.goals.find(entry => entry.id === target.goalId);
  return board.instance_id === target.instanceId &&
    board.workspace?.workspace_id === target.workspaceId && !board.workspace.read_only &&
    goal?.status === 'active' && !goal.pending_question && goal.current_task?.task_id === target.taskId &&
    (target.goalRevision === undefined || goal.spec_revision === target.goalRevision) &&
    isCodingSuite(goal.current_task.suite_id || goal.suite?.suite_id || '');
}

function matchesDetail(detail: TaskDetailOut, target: RetryTarget) {
  return detail.instance_id === target.instanceId && detail.task_id === target.taskId &&
    detail.workspace_ref === target.workspaceRef;
}

function hasReceipt(detail: TaskDetailOut | undefined, target: RetryTarget) {
  return Boolean(detail && matchesDetail(detail, target) && detail.revision > target.revision &&
    detail.runs?.some((run) => run.command === target.commandId));
}

function isBackendChanged(error: unknown) {
  return error instanceof WebAPIError && normalizeProblemCode(error.code) === 'backendchanged';
}

function isDefiniteRefusal(error: unknown) {
  return error instanceof WebAPIError && error.status >= 400 && error.status < 500 &&
    error.status !== 408 && error.status !== 429 && normalizeProblemCode(error.code) !== 'invalidresponse';
}

const acceptedMessage = '已收到新一轮重试回执。请在任务详情查看新计划，待审批时前往工作台确认。';
const uncertainMessage = '重试回执未确认。请只读刷新核对原任务，页面不会自动重发。';

export function useTaskRetry(options: Options) {
  const { projectId, client, session, caps, run, allowed, refresh } = options;
  const target = useMemo(() => retryTarget({ projectId, client, session, caps, run, allowed, refresh }),
    [projectId, client, session, caps, run, allowed, refresh]);
  const current = useRef<{ options: Options; target: RetryTarget | null } | null>(null);
  const attempts = useRef(new Map<string, Attempt>());
  const [, setVersion] = useState(0);

  useLayoutEffect(() => {
    current.current = { options, target };
    return () => { current.current = null; };
  });

  const detail = run?.detail;
  const prior = detail ? attempts.current.get(detail.task_id) : undefined;
  const attempt = detail && prior && matchesDetail(detail, prior.target) ? prior : undefined;
  const isConfirmed = attempt?.phase === 'uncertain' && hasReceipt(detail, attempt.target);
  const phase = isConfirmed ? 'accepted' : attempt?.phase;
  const status = isConfirmed ? acceptedMessage : attempt?.message;
  const pending = phase === 'checking' || phase === 'sending' || phase === 'uncertain';
  const blockedRevision = attempt?.target.revision === target?.revision &&
    (phase === 'accepted' || phase === 'rejected');
  const available = Boolean(target && !pending && !blockedRevision);

  const submit = useCallback(async (confirmed: RetryTarget) => {
    function record(attempt: Attempt) {
      attempts.current.set(attempt.target.taskId, attempt);
      if (current.current) setVersion(value => value + 1);
    }

    const start = current.current;
    if (!start || !sameTask(start.target, confirmed) || start.target?.revision !== confirmed.revision) return;
    const { client, session } = start.options;

    function pinned() {
      const latest = current.current;
      const meta = client.getSessionMeta();
      return latest?.options.client === client && latest.options.session.csrf === session.csrf &&
        sameTask(latest.target, confirmed) && latest.target?.revision === confirmed.revision &&
        meta?.csrf === session.csrf && meta.instance_id === confirmed.instanceId;
    }

    const previous = attempts.current.get(confirmed.taskId);
    if (!pinned() || (previous && previous.phase !== 'blocked' &&
        (previous.target.revision === confirmed.revision || previous.phase === 'checking' ||
          previous.phase === 'sending' || (previous.phase === 'uncertain' &&
            !hasReceipt(start.options.run?.detail, previous.target))))) return;

    record({ target: confirmed, phase: 'checking', message: '正在核对项目、任务与修订。' });
    const blocked = (message: string) => record({ target: confirmed, phase: 'blocked', message });
    try {
      const [latest, workspace, board] = await Promise.all([
        client.getTask(confirmed.taskId),
        client.getRetryWorkspace(confirmed.workspaceRef),
        confirmed.goalId ? client.getBoard({ include_closed: true }) : undefined,
      ]);
      if (!pinned() || !matchesDetail(latest, confirmed) || latest.revision !== confirmed.revision ||
          !isRetryableTask(latest) || workspace.instance_id !== confirmed.instanceId ||
          workspace.workspace?.workspace_id !== confirmed.workspaceId || workspace.workspace.read_only ||
          workspace.selected_workspace_ref !== confirmed.workspaceRef ||
          workspace.capabilities?.execution_available !== true ||
          !workspace.workspaces?.some((registered) => registered.ref === confirmed.workspaceRef) ||
          (confirmed.goalId && (!board || !matchesGoal(board, confirmed)))) {
        blocked('项目、任务修订或执行权限已变化，请刷新详情后重新确认。');
        start.options.refresh();
        return;
      }
    } catch (error) {
      blocked(isBackendChanged(error)
        ? '后台实例已更换，未发出重试。请重新加载项目。'
        : '暂时无法核对项目与任务，未发出重试。请刷新详情后再确认。');
      return;
    }

    record({ target: confirmed, phase: 'sending', message: '正在提交新一轮重试。' });
    try {
      const response = await client.retryTask({
        command_id: confirmed.commandId,
        task_id: confirmed.taskId,
        expected_revision: confirmed.revision,
        expected_backend_instance_id: confirmed.instanceId,
      });
      record(hasReceipt(response, confirmed)
        ? { target: confirmed, phase: 'accepted', message: acceptedMessage }
        : { target: confirmed, phase: 'uncertain', message: uncertainMessage });
    } catch (error) {
      if (isBackendChanged(error)) {
        record({ target: confirmed, phase: 'uncertain', message: '后台实例已更换，原重试回执无法核对。请重新加载项目。' });
      } else {
        record(isDefiniteRefusal(error)
          ? { target: confirmed, phase: 'rejected', message: '后台拒绝重试。请刷新核对当前任务状态和权限。' }
          : { target: confirmed, phase: 'uncertain', message: uncertainMessage });
      }
    } finally {
      start.options.refresh();
    }
  }, []);

  return useMemo(() => ({ target, available, status, phase, submit, refresh }),
    [target, available, status, phase, submit, refresh]);
}

export type TaskRetryControl = ReturnType<typeof useTaskRetry>;
