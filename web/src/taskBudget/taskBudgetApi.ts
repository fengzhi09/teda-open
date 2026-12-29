import type { TedaWebClient } from '../api/client';
import {
  FUNC_TASK_BUDGET_CHECK,
  FUNC_TASK_BUDGET_GET,
  FUNC_TASK_BUDGET_POLICY,
  FUNC_TASK_BUDGET_PREFS_GET,
  FUNC_TASK_BUDGET_PREFS_SET,
  FUNC_TASK_BUDGET_RESOLVE,
  type TaskBudgetAction,
  type TaskBudgetGetOut,
  type TaskBudgetPolicy,
  type TaskBudgetPrefs,
  type TaskBudgetPrefsOut,
  type TaskBudgetScope,
  type TaskDetailWithBudgetOut,
} from './types';

/**
 * 网页受限会话下的受管任务预算 RPC 客户端封装。
 * 严格复用 TedaWebClient.call（POST /web/api，same-origin HttpOnly Cookie + X-TEDA-CSRF + Teda-UI-Revision: 2），
 * 绝不读盘、绝不伪造配置、绝不绕过服务端校验。
 */

function cleanPolicy(policy: TaskBudgetPolicy): Record<string, unknown> {
  const out: Record<string, unknown> = {
    enabled: Boolean(policy.enabled),
  };
  if (policy.scope) out.scope = policy.scope;
  if (policy.cost_enabled) out.cost_enabled = true;
  if (policy.currency) out.currency = policy.currency;
  if (policy.cost_limit_micros && policy.cost_limit_micros > 0) {
    out.cost_limit_micros = Math.trunc(policy.cost_limit_micros);
  }
  if (policy.call_timeout_ms && policy.call_timeout_ms > 0) {
    out.call_timeout_ms = Math.trunc(policy.call_timeout_ms);
  }
  if (policy.idle_timeout_ms && policy.idle_timeout_ms > 0) {
    out.idle_timeout_ms = Math.trunc(policy.idle_timeout_ms);
  }
  if (policy.max_cumulative_ms && policy.max_cumulative_ms > 0) {
    out.max_cumulative_ms = Math.trunc(policy.max_cumulative_ms);
  }
  if (policy.deadline && policy.deadline.trim()) {
    out.deadline = policy.deadline.trim();
  }
  if (policy.stop_in_flight_on_time_limit) {
    out.stop_in_flight_on_time_limit = true;
  }
  return out;
}

function cleanPrefs(prefs: TaskBudgetPrefs): Record<string, unknown> {
  const out: Record<string, unknown> = {
    enabled: Boolean(prefs.enabled),
    cost_enabled: Boolean(prefs.cost_enabled),
    small_amount_exempt: Boolean(prefs.small_amount_exempt),
    revision: prefs.revision,
  };
  if (prefs.currency) out.currency = prefs.currency;
  if (prefs.small_amount_limit_micros && prefs.small_amount_limit_micros > 0) {
    out.small_amount_limit_micros = Math.trunc(prefs.small_amount_limit_micros);
  }
  if (prefs.call_timeout_ms && prefs.call_timeout_ms > 0) {
    out.call_timeout_ms = Math.trunc(prefs.call_timeout_ms);
  }
  if (prefs.idle_timeout_ms && prefs.idle_timeout_ms > 0) {
    out.idle_timeout_ms = Math.trunc(prefs.idle_timeout_ms);
  }
  if (prefs.max_cumulative_ms && prefs.max_cumulative_ms > 0) {
    out.max_cumulative_ms = Math.trunc(prefs.max_cumulative_ms);
  }
  if (prefs.stop_in_flight_on_time_limit) {
    out.stop_in_flight_on_time_limit = true;
  }
  return out;
}

export function getTaskBudgetPrefs(
  client: TedaWebClient,
  signal?: AbortSignal,
): Promise<TaskBudgetPrefsOut> {
  return client.call<TaskBudgetPrefsOut>(FUNC_TASK_BUDGET_PREFS_GET, {}, signal);
}

export interface SetTaskBudgetPrefsParams {
  expected_backend_instance_id: string;
  prefs: TaskBudgetPrefs;
}

export function setTaskBudgetPrefs(
  client: TedaWebClient,
  args: SetTaskBudgetPrefsParams,
  signal?: AbortSignal,
): Promise<TaskBudgetPrefsOut> {
  return client.call<TaskBudgetPrefsOut>(
    FUNC_TASK_BUDGET_PREFS_SET,
    {
      expected_backend_instance_id: args.expected_backend_instance_id,
      prefs: cleanPrefs(args.prefs),
    },
    signal,
  );
}

export interface GetTaskBudgetParams {
  task_id?: string;
  expected_workspace_id?: string;
  expected_workspace_ref?: string;
  expected_goal_id?: string;
  profile_ref?: string;
  workspace_ref?: string;
  verifier_ref?: string;
  goal_id?: string;
  policy_override?: TaskBudgetPolicy;
}

export function getTaskBudget(
  client: TedaWebClient,
  args: GetTaskBudgetParams,
  signal?: AbortSignal,
): Promise<TaskBudgetGetOut> {
  const payload: Record<string, unknown> = {};
  if (args.task_id?.trim()) payload.task_id = args.task_id.trim();
  if (args.expected_workspace_id?.trim()) {
    payload.expected_workspace_id = args.expected_workspace_id.trim();
  }
  if (args.expected_workspace_ref?.trim()) {
    payload.expected_workspace_ref = args.expected_workspace_ref.trim();
  }
  if (args.expected_goal_id?.trim()) {
    payload.expected_goal_id = args.expected_goal_id.trim();
  }
  if (!args.task_id?.trim()) {
    if (args.profile_ref?.trim()) payload.profile_ref = args.profile_ref.trim();
    if (args.workspace_ref?.trim()) payload.workspace_ref = args.workspace_ref.trim();
    if (args.verifier_ref?.trim()) payload.verifier_ref = args.verifier_ref.trim();
    if (args.goal_id?.trim()) payload.goal_id = args.goal_id.trim();
    if (args.policy_override) payload.policy_override = cleanPolicy(args.policy_override);
  }
  return client.call<TaskBudgetGetOut>(FUNC_TASK_BUDGET_GET, payload, signal);
}

export interface CheckTaskBudgetParams {
  task_id: string;
  expected_workspace_id?: string;
  expected_workspace_ref?: string;
  expected_goal_id?: string;
}

export function checkTaskBudget(
  client: TedaWebClient,
  args: CheckTaskBudgetParams,
  signal?: AbortSignal,
): Promise<TaskBudgetGetOut> {
  const payload: Record<string, unknown> = {
    task_id: args.task_id,
  };
  if (args.expected_workspace_id?.trim()) {
    payload.expected_workspace_id = args.expected_workspace_id.trim();
  }
  if (args.expected_workspace_ref?.trim()) {
    payload.expected_workspace_ref = args.expected_workspace_ref.trim();
  }
  if (args.expected_goal_id?.trim()) {
    payload.expected_goal_id = args.expected_goal_id.trim();
  }
  return client.call<TaskBudgetGetOut>(FUNC_TASK_BUDGET_CHECK, payload, signal);
}

export interface UpdateTaskBudgetPolicyParams {
  command_id: string;
  task_id: string;
  expected_revision: number;
  expected_backend_instance_id: string;
  expected_workspace_id?: string;
  expected_workspace_ref?: string;
  expected_goal_id?: string;
  bind?: TaskBudgetScope;
  target_run?: string;
  policy: TaskBudgetPolicy;
}

export function updateTaskBudgetPolicy(
  client: TedaWebClient,
  args: UpdateTaskBudgetPolicyParams,
  signal?: AbortSignal,
): Promise<TaskDetailWithBudgetOut> {
  const payload: Record<string, unknown> = {
    command_id: args.command_id,
    task_id: args.task_id,
    expected_revision: args.expected_revision,
    expected_backend_instance_id: args.expected_backend_instance_id,
    policy: cleanPolicy(args.policy),
  };
  if (args.expected_workspace_id?.trim()) {
    payload.expected_workspace_id = args.expected_workspace_id.trim();
  }
  if (args.expected_workspace_ref?.trim()) {
    payload.expected_workspace_ref = args.expected_workspace_ref.trim();
  }
  if (args.expected_goal_id?.trim()) {
    payload.expected_goal_id = args.expected_goal_id.trim();
  }
  if (args.bind) payload.bind = args.bind;
  if (args.target_run?.trim()) payload.target_run = args.target_run.trim();
  return client.call<TaskDetailWithBudgetOut>(FUNC_TASK_BUDGET_POLICY, payload, signal);
}

export interface ResolveTaskBudgetAlertParams {
  command_id: string;
  task_id: string;
  expected_revision: number;
  expected_backend_instance_id: string;
  expected_workspace_id?: string;
  expected_workspace_ref?: string;
  expected_goal_id?: string;
  alert_id: string;
  run: string;
  grant_epoch: number;
  policy_revision: number;
  action: TaskBudgetAction;
  policy?: TaskBudgetPolicy;
}

export function resolveTaskBudgetAlert(
  client: TedaWebClient,
  args: ResolveTaskBudgetAlertParams,
  signal?: AbortSignal,
): Promise<TaskDetailWithBudgetOut> {
  const payload: Record<string, unknown> = {
    command_id: args.command_id,
    task_id: args.task_id,
    expected_revision: args.expected_revision,
    expected_backend_instance_id: args.expected_backend_instance_id,
    alert_id: args.alert_id,
    run: args.run,
    grant_epoch: args.grant_epoch,
    policy_revision: args.policy_revision,
    action: args.action,
  };
  if (args.expected_workspace_id?.trim()) {
    payload.expected_workspace_id = args.expected_workspace_id.trim();
  }
  if (args.expected_workspace_ref?.trim()) {
    payload.expected_workspace_ref = args.expected_workspace_ref.trim();
  }
  if (args.expected_goal_id?.trim()) {
    payload.expected_goal_id = args.expected_goal_id.trim();
  }
  if (args.action === 'extend' && args.policy) {
    payload.policy = cleanPolicy(args.policy);
  }
  return client.call<TaskDetailWithBudgetOut>(FUNC_TASK_BUDGET_RESOLVE, payload, signal);
}

export function reconcileManagedTask(
  client: TedaWebClient,
  taskId: string,
  signal?: AbortSignal,
): Promise<TaskDetailWithBudgetOut> {
  return client.reconcileTask(taskId, signal) as Promise<TaskDetailWithBudgetOut>;
}
