import type { BoardGoal, BoardOut } from '../api/types';
import type { BoardProject } from './useBoardProject';

export interface GoalDraftConfirmation {
  commandId: string;
  goalId: string;
  revision: number;
  specRevision: number;
  agentRef: string;
}

export async function confirmDraftForPlan(project: BoardProject, intent: GoalDraftConfirmation, signal: AbortSignal) {
  const workspace = project.caps?.workspace?.workspace_id;
  const { instance_id: instance, csrf } = project.session;
  const { client } = project;
  const readTarget = (board: BoardOut): BoardGoal => {
    signal.throwIfAborted();
    const session = client.getSessionMeta();
    const target = board.goals?.find(goal => goal.id === intent.goalId);
    if (!workspace || session?.csrf !== csrf || session.instance_id !== instance || board.instance_id !== instance ||
        board.workspace?.workspace_id !== workspace || target?.spec_revision !== intent.specRevision ||
        target.pending_question || target.current_task || target.runs?.length || target.suite?.suite_id === 'teda/customer-service') {
      throw new Error('无法核对原草稿的工程、版本和执行状态。');
    }
    return target;
  };

  const before = readTarget(await client.getBoard({ goal_id: intent.goalId }, signal));
  const expectedRevision = intent.revision + 1;
  if (!(before.status === 'draft' && before.revision === intent.revision ||
        before.status === 'active' && before.revision === expectedRevision)) {
    throw new Error('草稿版本已变化，请重新查看目标。');
  }
  const board = await client.applyBoard({
    action: 'reopen_goal',
    expected_backend_instance_id: instance,
    command_id: intent.commandId,
    goal_id: intent.goalId,
    expected_revision: intent.revision,
  }, signal);
  const accepted = readTarget(board);
  if (accepted.status !== 'active' || accepted.revision !== expectedRevision ||
      board.receipt?.operation !== 'reopen_goal' || board.receipt.command_id !== intent.commandId ||
      board.receipt.target_id !== intent.goalId || board.receipt.revision !== accepted.revision) {
    throw new Error('无法核对原确认回执。当前未拟案，可重试核对。');
  }

  const current = readTarget(await client.getBoard({ goal_id: intent.goalId }, signal));
  if (current.status !== 'active' || current.revision !== accepted.revision) {
    throw new Error('确认后目标版本已变化，当前未拟案。');
  }
  return current;
}
