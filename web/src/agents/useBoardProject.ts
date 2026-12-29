import { useEffect, useMemo, useRef } from 'react';
import type { TedaWebClient } from '../api/client';
import type { BoardOut, CapabilitiesOut, ChatOut, WebSessionOut } from '../api/types';
import { makeCards } from './cards';
import { useRuns } from './useRuns';
import { useSessions } from './useSessions';
import { useTaskRetry } from './useTaskRetry';
import { useGoalActivity } from './goalActivity';
import type { TrashEntry } from './trashApi';

export interface BoardSelection {
  projectId: string;
  cardId: string;
  activityGoalId?: string;
  activityRevision?: number;
  activityWorkspace?: string;
  activityInstance?: string;
  projectRuns?: boolean;
  goalConversation?: { goalId: string; agentRef: string; workspaceId: string; instanceId: string; text?: string };
}

const NO_REMOVED_GOALS: readonly TrashEntry[] = [];

export const EMPTY_CHATS: Record<string, ChatOut> = {};

export function useBoardProject({
  id,
  label,
  client,
  session,
  caps,
  board,
  chats,
  active,
  selected,
  overviewVisible = active,
  removedGoals = NO_REMOVED_GOALS,
  projectGoal,
  planning = false,
  folder,
}: {
  id: string;
  label: string;
  client: TedaWebClient;
  session: WebSessionOut;
  caps: CapabilitiesOut | null;
  board: BoardOut | null;
  chats: Record<string, ChatOut>;
  active: boolean;
  selected: BoardSelection | null;
  overviewVisible?: boolean;
  removedGoals?: readonly TrashEntry[];
  projectGoal?: string;
  planning?: boolean;
  folder?: string;
}) {
  const runId = selected?.projectId === id && selected.cardId.startsWith('run:')
    ? selected.cardId.slice(4)
    : null;
  const workspace = caps?.workspace?.workspace_id;
  const sessions = useSessions(client, session, active, id, workspace);
  const activityEnabled = caps?.instance_id === session.instance_id &&
    advertisesBoardFunction(caps, 'ui.board.activity');
  const activityReadable = Boolean(workspace && activityEnabled && hasBoardFunction(caps, 'ui.board.activity'));
  const query = useGoalActivity(client, session.csrf, activityReadable && workspace ? {
    expected_backend_instance_id: session.instance_id, expected_workspace_id: workspace,
  } : null, undefined, { poll: true, visible: overviewVisible, keepListSnapshot: true });
  const removedIds = useMemo(() => new Set(removedGoals.map(entry => entry.id)), [removedGoals]);
  const activity = useMemo(() => ({
    ...query, goals: query.goals.filter(goal => !removedIds.has(goal.goal_id)),
    error: activityEnabled && !activityReadable ? '当前工程未开放目标活动读取。' : query.error,
  }), [activityEnabled, activityReadable, query, removedIds]);
  const conversation = selected?.projectId === id ? selected.goalConversation : undefined;
  const conversationGoal = conversation && conversation.workspaceId === workspace &&
    conversation.instanceId === session.instance_id ? conversation.goalId : undefined;
  const activitySelection = activityReadable && !activity.error && selected?.projectId === id &&
    selected.activityWorkspace === workspace && selected.activityInstance === session.instance_id ? selected : null;
  const runs = useRuns(client, session, caps, board, active && (!activityEnabled || overviewVisible),
    !activityEnabled || activitySelection || conversationGoal ? runId : null, projectGoal, activityEnabled ? {
      goalId: conversationGoal ?? activitySelection?.activityGoalId,
      revision: activitySelection?.activityRevision,
      projectRuns: activitySelection?.projectRuns,
    } : undefined);
  const retry = useTaskRetry({
    projectId: id, client, session, caps, run: runs.items.find((item) => item.id === runId),
    allowed: active && ['ui.tasks.retry', 'ui.tasks.get', 'ui.tasks.options'].every((name) => hasBoardFunction(caps, name)),
    refresh: runs.refresh,
  });
  const cards = useMemo(() => makeCards(sessions.threads, runs.items, chats, caps,
    projectGoal && !removedIds.has(projectGoal) ? projectGoal : undefined).filter(card =>
    !removedIds.has(card.thread?.goalId ?? card.run?.goal?.id ?? card.run?.history?.goalId ?? card.scope ?? '')),
    [sessions.threads, runs.items, chats, caps, projectGoal, removedIds]);
  const refreshAfterTrash = useRef(() => {});
  refreshAfterTrash.current = () => {
    query.revalidate();
    runs.refresh();
    sessions.refresh();
  };
  const removedKey = JSON.stringify([...removedIds].sort());
  const previousRemoved = useRef(removedKey);
  useEffect(() => {
    if (removedKey !== previousRemoved.current) {
      previousRemoved.current = removedKey;
      refreshAfterTrash.current();
    }
  }, [removedKey]);

  return useMemo(() => ({ id, label, client, session, caps, cards, sessions, runs, retry, projectGoal, planning, folder, activity, activityEnabled }),
    [id, label, client, session, caps, cards, sessions, runs, retry, projectGoal, planning, folder, activity, activityEnabled]);
}

export type BoardProject = ReturnType<typeof useBoardProject>;

export function hasBoardFunction(caps: CapabilitiesOut | null | undefined, name: string): boolean {
  return Boolean(caps?.functions?.includes(name) && !caps.unavailable?.some((item) => item.func_name === name));
}

export function advertisesBoardFunction(caps: CapabilitiesOut | null | undefined, name: string): boolean {
  return Boolean(caps?.functions?.includes(name) || caps?.unavailable?.some(item => item.func_name === name));
}
