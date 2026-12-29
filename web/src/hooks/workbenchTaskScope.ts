import type { BoardGoal, TaskDetailOut, TaskSummaryOut } from '../api/types';

export type GoalTaskRow = Pick<TaskSummaryOut, 'task_id' | 'stage'>;

export function goalTaskRows(goal: BoardGoal | null): GoalTaskRow[] {
  const tasks = new Map<string, GoalTaskRow>();
  const current = goal?.current_task;
  if (current?.task_id) tasks.set(current.task_id, { task_id: current.task_id, stage: current.stage || current.status });
  for (const run of [...(goal?.runs ?? [])].reverse()) {
    if (run.task_id && !tasks.has(run.task_id)) {
      tasks.set(run.task_id, { task_id: run.task_id, stage: run.status });
    }
  }
  return [...tasks.values()];
}

export function matchesTaskScope(detail: TaskDetailOut, taskId: string, instanceId: string, goalId: string | null): boolean {
  return detail.task_id === taskId && (!detail.instance_id || detail.instance_id === instanceId) &&
    (!goalId || [detail.coding_sop?.goal_id, detail.recovery_context?.goal_id].every(owner => !owner || owner === goalId));
}
