import { z } from 'zod';
import { TedaWebClient, WebAPIError } from '../api/client';

export const exampleLabels = {
  'example-coding': '太空飞车计圈',
  'example-retail': '云影连衣裙售前',
};
export type ExampleId = keyof typeof exampleLabels;
export const exampleId = z.enum(['example-coding', 'example-retail']);
export const revision = z.number().int().positive().max(Number.MAX_SAFE_INTEGER);
const id = z.string().min(1);
const removed = { id, revision, deleted_at: z.string().datetime({ offset: true }) };
const hostTrashScope = z.object({
  instance_id: id,
  workspace_id: id,
  projects: z.array(z.object({ ...removed, label: id, goal_count: z.number().int().nonnegative().optional() })),
});
const hostTrash = hostTrashScope.extend({
  examples: z.array(z.object({ ...removed, id: exampleId })),
  example_revisions: z.object({ 'example-coding': revision, 'example-retail': revision }),
});
const mountedTrash = hostTrashScope.extend({
  examples: z.tuple([]), example_revisions: z.object({}).strict(),
});
const goalTrash = z.object({
  instance_id: id,
  workspace: z.object({ workspace_id: id }),
  trashed_goals: z.array(z.object({ ...removed, title: id, topic_title: id.optional() })),
});
const writeReceipt = z.object({
  command_id: id, operation: id, target_id: id, revision, replayed: z.boolean(),
});

export type TrashTarget = {
  id: string;
  label: string;
  revision: number;
} & (
  | { kind: 'project'; mounted?: boolean; goalCount?: number }
  | { kind: 'example' }
  | { kind: 'goal'; topicTitle?: string; projectId: string; projectLabel: string; workspaceId: string }
);
export type TrashEntry = TrashTarget & { deletedAt?: string };
export type TrashCommand = { action: 'delete' | 'restore'; target: TrashTarget; id: string };
export type TrashSource = {
  instanceId: string;
  workspaceId: string;
  csrf: string;
} & (
  | { kind: 'host'; prefix: string; client: TedaWebClient; mounted?: boolean }
  | { kind: 'goals'; projectId: string; label: string; client: TedaWebClient; writable: boolean }
);

export type TrashSnapshot = { entries: TrashEntry[]; exampleRevisions?: Record<ExampleId, number> };
export const hostTrashKey = 'host';
export const goalTrashKey = (projectId: string) => 'goals:' + projectId;
export const trashKey = (source: TrashSource) => source.kind === 'host' ? hostTrashKey : goalTrashKey(source.projectId);
export const targetKey = (target: TrashTarget) => target.kind === 'goal' ? goalTrashKey(target.projectId) : hostTrashKey;

async function hostCall(source: Extract<TrashSource, { kind: 'host' }>, path: string,
  args: Record<string, unknown>, signal?: AbortSignal): Promise<unknown> {
  const response = await fetch(source.prefix + path, {
    method: 'POST', credentials: 'same-origin', redirect: 'error', cache: 'no-store',
    headers: { 'Content-Type': 'application/json', 'X-TEDA-CSRF': source.csrf },
    body: JSON.stringify({ instance_id: source.instanceId, workspace_id: source.workspaceId, ...args }), signal,
  });
  const body = await response.json().catch(() => null);
  if (!response.ok) {
    const error = z.object({ error: z.object({ code: id, message: id, retryable: z.boolean().optional() }) }).safeParse(body);
    throw new WebAPIError(response.status, error.data?.error.code ?? 'HTTP_ERROR',
      error.data?.error.message ?? '', error.data?.error.retryable);
  }
  return body;
}

function checkScope(source: TrashSource, instance: string, workspace: string) {
  if (instance !== source.instanceId || workspace !== source.workspaceId ||
      source.client.getSessionMeta()?.csrf !== source.csrf) {
    throw new Error('回收站回执与当前项目或会话不一致。');
  }
}

export async function readTrash(source: TrashSource, signal?: AbortSignal): Promise<TrashSnapshot> {
  const timeout = AbortSignal.timeout(15_000);
  const readSignal = signal ? AbortSignal.any([signal, timeout]) : timeout;
  if (source.kind === 'host') {
    const raw = await hostCall(source, '/web/trash', {}, readSignal);
    if (source.mounted) {
      const out = mountedTrash.parse(raw);
      checkScope(source, out.instance_id, out.workspace_id);
      return { entries: out.projects.map(row => ({
        kind: 'project', mounted: true, goalCount: row.goal_count, id: row.id, label: row.label, revision: row.revision, deletedAt: row.deleted_at,
      })) };
    }
    const out = hostTrash.parse(raw);
    checkScope(source, out.instance_id, out.workspace_id);
    return {
      entries: [
        ...out.projects.map(row => ({ kind: 'project' as const, goalCount: row.goal_count, id: row.id, label: row.label, revision: row.revision, deletedAt: row.deleted_at })),
        ...out.examples.map(row => ({ kind: 'example' as const, id: row.id, label: exampleLabels[row.id], revision: row.revision, deletedAt: row.deleted_at })),
      ],
      exampleRevisions: out.example_revisions,
    };
  }
  const out = goalTrash.parse(await source.client.call('ui.board.get', { trash: true }, readSignal));
  checkScope(source, out.instance_id, out.workspace.workspace_id);
  return {
    entries: out.trashed_goals.map(row => ({
      kind: 'goal', topicTitle: row.topic_title, id: row.id, label: row.title, revision: row.revision, deletedAt: row.deleted_at,
      projectId: source.projectId, projectLabel: source.label, workspaceId: source.workspaceId,
    })),
  };
}

export async function applyTrash(source: TrashSource, command: TrashCommand) {
  checkScope(source, source.instanceId, source.workspaceId);
  const signal = AbortSignal.timeout(15_000);
  const { target } = command;
  const action = command.action + '_' + target.kind;
  const args = { action, command_id: command.id, expected_revision: target.revision, confirmed: true };
  let receipt;
  if (source.kind === 'goals' && target.kind === 'goal' && source.writable &&
      source.projectId === target.projectId && source.workspaceId === target.workspaceId) {
    const out = await source.client.applyBoard({ ...args, goal_id: target.id }, signal);
    checkScope(source, out.instance_id, out.workspace?.workspace_id ?? '');
    receipt = writeReceipt.parse(out.receipt);
  } else if (source.kind === 'host' && (target.kind === 'project'
    ? Boolean(target.mounted) === Boolean(source.mounted) : target.kind === 'example' && !source.mounted)) {
    const out = z.object({ instance_id: id, workspace_id: id, receipt: writeReceipt }).parse(
      await hostCall(source, '/web/trash/apply', { ...args, target_id: target.id }, signal),
    );
    checkScope(source, out.instance_id, out.workspace_id);
    receipt = out.receipt;
  } else {
    throw new WebAPIError(403, 'AccessDenied', '当前没有此项操作权限。');
  }
  if (receipt.command_id !== command.id || receipt.operation !== action ||
      receipt.target_id !== target.id || receipt.revision !== target.revision + 1) {
    throw new Error('未能核对该操作的后台回执。');
  }
  return receipt;
}

export function goalTrashTarget(project: { id: string; label: string; workspaceId: string },
  goal: { id: string; label: string; revision: number }): TrashTarget {
  return { kind: 'goal', projectId: project.id, projectLabel: project.label, workspaceId: project.workspaceId, ...goal };
}
