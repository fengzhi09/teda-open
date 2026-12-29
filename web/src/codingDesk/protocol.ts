import { z } from 'zod';
import { nextCommandId, nextRequestId, type TedaWebClient } from '../api/client';

export const codingSuite = 'teda/coding';
export const readPR = 'ui.coding_pr.read';
export const applyPR = 'ui.coding_pr.apply';

const action = z.enum(['create', 'approve', 'request_changes', 'merge']);
export type Action = z.infer<typeof action>;
export interface Decision {
  action: Action;
  binding: string;
  comment?: string;
}

const text = z.string();
const file = z.object({ path: text.min(1), kind: z.enum(['add', 'modify', 'delete']), before: text, after: text });
const receipt = z.object({
  delivery_id: text, version: z.number().int(), task_id: text, run_id: text, candidate_id: text,
  patch_digest: text, report_digest: text, verifier_digest: text, verdict: text, summary: text,
});
const forge = z.object({
  status: z.enum(['ready', 'open', 'changes_requested', 'approved', 'merged', 'closed', 'stale']),
  repository: text, base_branch: text, head_branch: text, base_sha: text, head_sha: text, merge_sha: text,
  url: text, actor: text, role: text, author: text, reviewer: text, comment: text, title: text,
  number: z.number().int().nonnegative(), review_id: z.number().int().optional(), actions: z.array(action).nullish(),
});
const snapshot = z.object({
  api_version: z.literal('1'), request_id: text, instance_id: text, workspace_id: text,
  goal_id: text, goal_revision: z.number().int(), suite_id: z.literal(codingSuite),
  title: text, objective: text, acceptance: z.array(text).optional(), constraints: z.array(text).optional(),
  reason: text.optional(), command_id: text.optional(), binding: text.optional(), delivery: receipt.optional(),
  files: z.array(file).optional(), diff: text.optional(), forge: forge.optional(),
});
export type Work = Pick<z.infer<typeof snapshot>,
  'title' | 'objective' | 'constraints' | 'acceptance' | 'reason' | 'binding' | 'delivery' | 'files' | 'diff' | 'forge'>;
export type Pull = z.infer<typeof forge>;

export interface Scope {
  client: TedaWebClient;
  instance: string;
  workspace: string;
  goalId: string;
}

export async function readWork(scope: Scope, signal: AbortSignal, decision?: Decision): Promise<Work> {
  const request = nextRequestId('pr');
  const command = decision ? nextCommandId('pr') : undefined;
  const reply = snapshot.safeParse(await scope.client.call<unknown>(decision ? applyPR : readPR, {
    request_id: request, expected_backend_instance_id: scope.instance,
    expected_workspace_id: scope.workspace, goal_id: scope.goalId,
    ...(decision && { ...decision, confirmed: true, command_id: command }),
  }, signal));
  if (!reply.success || reply.data.request_id !== request || reply.data.command_id !== command ||
      reply.data.instance_id !== scope.instance || reply.data.workspace_id !== scope.workspace ||
      reply.data.goal_id !== scope.goalId) {
    throw new Error('回执与本次请求、工程或目标不符。');
  }
  return reply.data;
}
