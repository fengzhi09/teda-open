import type { BoardProject } from './useBoardProject';
import { removeBoardField, readBoardField, writeBoardField } from './useGoalRouting';

type ReadingPosition = {
  pages?: number;
  scrollTop?: number;
  sections?: Record<string, boolean>;
};

export function goalReadingKey(project: BoardProject, goalId: string, revision: number) {
  return 'goal-reading:' + JSON.stringify([
    project.id, project.session.instance_id, project.caps?.workspace?.workspace_id, goalId, revision,
  ]);
}

export function readGoalPosition(key: string): ReadingPosition {
  return readBoardField<ReadingPosition | null>(key, null) ?? {};
}

export function saveGoalPosition(key: string, change: ReadingPosition) {
  writeBoardField(key, { ...readGoalPosition(key), ...change });
}

export function clearGoalPosition(key: string) {
  removeBoardField(key);
}
