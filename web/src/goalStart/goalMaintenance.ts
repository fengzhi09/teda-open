import { nextCommandId, type TedaWebClient } from '../api/client';
import type { GoalCoverageOut, GoalMaintenanceOut } from '../api/types';
import { isDefinitiveGoalStartRejection } from './binding';
import type { ReviewSource } from './reviewedGoal';

type MaintenanceIntent = { commandId: string; draft?: GoalMaintenanceOut };

const intentsByClient = new WeakMap<TedaWebClient, Map<string, MaintenanceIntent>>();

function maintenanceKey(source: ReviewSource, proof: string) {
  return JSON.stringify([source.session.csrf, source.workspaceId, source.goal.id, source.goal.revision, proof]);
}

export function maintenanceSnapshot(client: TedaWebClient, source: ReviewSource, proof: string) {
  return intentsByClient.get(client)?.get(maintenanceKey(source, proof));
}

export function activeMaintenanceProof(coverage: GoalCoverageOut | undefined) {
  return coverage?.status === 'missing' && coverage.proof && coverage.expires_at &&
    Date.parse(coverage.expires_at) > Date.now() ? coverage.proof : undefined;
}

export async function ensureGoalMaintenance(
  client: TedaWebClient, source: ReviewSource, coverage: GoalCoverageOut, signal: AbortSignal,
): Promise<GoalMaintenanceOut> {
  const proof = activeMaintenanceProof(coverage);
  const isCurrent = () => {
    signal.throwIfAborted();
    const session = client.getSessionMeta();
    return session?.csrf === source.session.csrf && session.instance_id === source.session.instance_id &&
      Date.parse(session.expires_at) > Date.now();
  };
  if (!proof || !isCurrent()) throw new Error('维护登记已过期或工程已变化，请重新核对方案。');

  let intents = intentsByClient.get(client);
  if (!intents) {
    intents = new Map();
    intentsByClient.set(client, intents);
  }
  const key = maintenanceKey(source, proof);
  const intent = intents.get(key) ?? { commandId: nextCommandId('maintenance') };
  if (intent.draft) return intent.draft;
  intents.set(key, intent);
  const out = await client.applyBoard({
    action: 'ensure_maintenance',
    goal_id: source.goal.id,
    expected_revision: source.goal.revision,
    expected_backend_instance_id: source.session.instance_id,
    command_id: intent.commandId,
    maintenance: { approved: true, proof },
  }, signal).catch((error: unknown) => {
    if (isDefinitiveGoalStartRejection(error)) intents.delete(key);
    throw error;
  });

  const draft = out.maintenance;
  if (!isCurrent() || out.instance_id !== source.session.instance_id ||
      out.workspace?.workspace_id !== source.workspaceId || out.receipt?.command_id !== intent.commandId ||
      out.receipt.operation !== 'ensure_maintenance' || out.receipt.target_id !== source.goal.id ||
      out.receipt.result_id !== draft?.goal_id || !draft?.goal_id || draft.goal_id === source.goal.id ||
      !draft.topic_id || typeof draft.created !== 'boolean' ||
      !out.goals?.some(goal => goal.id === source.goal.id && goal.revision === source.goal.revision)) {
    throw new Error('未能将维护回执关联到原目标，请核对原登记。');
  }
  intents.set(key, { ...intent, draft });
  return draft;
}
