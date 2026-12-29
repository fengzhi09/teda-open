// 与 internal/uiprotocol/task_budget.go 及 internal/uiprotocol/tasks_usage.go 精确对齐的类型定义。
// 预算与用量金额仅作公开参考估算，不扣款、不自动收费，也不借用业务 Permission 审批入口。

import type {
  TaskActivityOut,
  TaskDetailOut,
  TaskEventOut,
  TasksCapabilities,
  UIBaseOut,
} from '../api/types';

export const FUNC_TASK_BUDGET_PREFS_GET = 'ui.task_budget.prefs_get';
export const FUNC_TASK_BUDGET_PREFS_SET = 'ui.task_budget.prefs_set';
export const FUNC_TASK_BUDGET_GET = 'ui.task_budget.get';
export const FUNC_TASK_BUDGET_CHECK = 'ui.task_budget.check';
export const FUNC_TASK_BUDGET_POLICY = 'ui.task_budget.policy';
export const FUNC_TASK_BUDGET_RESOLVE = 'ui.task_budget.resolve';
export const FUNC_TASKS_RECONCILE = 'ui.tasks.reconcile';

export type TaskBudgetScope = 'task' | 'run' | 'next_step';
export type TaskBudgetAction = 'continue' | 'extend' | 'pause' | 'stop';
export type TaskBudgetCurrency = 'CNY' | 'USD' | '';
export type TaskBudgetAlertStatus =
  | 'pending'
  | 'continued'
  | 'extended'
  | 'paused'
  | 'stopped'
  | 'interrupted';
export type TaskBudgetQueryMode = 'task' | 'pre_start';
export type TaskBudgetPolicySource =
  | 'none'
  | 'inherited_prefs'
  | 'task'
  | 'run'
  | 'override';
export type TaskBudgetPriorityAction = '' | 'reconcile' | 'stop_pending' | 'pause_pending';
export type TaskUsageStatus = 'empty' | 'known' | 'partial' | 'unknown';

export interface TaskUsageModelOut {
  provider?: string;
  requested?: string;
  actual?: string;
  pricing?: string;
}

export interface TaskUsagePriceOut {
  id?: string;
  currency?: string;
  input_rate?: number;
  output_rate?: number;
  source?: string;
  effective_at?: string;
  known: boolean;
}

export interface TaskUsageTokensOut {
  known: boolean;
  kind: string;
  count?: number;
  source?: string;
  reason?: string;
}

export interface TaskUsageAmountOut {
  known: boolean;
  currency?: string;
  micros?: number;
  nano_micros?: number;
  ceil_micros?: number;
  reason?: string;
}

export interface TaskUsageCurrencyOut {
  currency?: string;
  attempts: number;
  known_attempts: number;
  unknown_attempts: number;
  known_micros?: number;
  known_nano_micros?: number;
  ceil_known_micros?: number;
  input_tokens?: number;
  output_tokens?: number;
  complete: boolean;
  reasons?: string[];
}

export interface TaskUsageContextOut {
  run?: string;
  phase?: string;
  context_tokens?: number;
  window_tokens?: number;
}

export interface TaskUsageAttemptOut {
  run: string;
  attempt: number;
  phase: string;
  model: TaskUsageModelOut;
  price?: TaskUsagePriceOut;
  input: TaskUsageTokensOut;
  output: TaskUsageTokensOut;
  context_tokens?: number;
  window_tokens?: number;
  reference: TaskUsageAmountOut;
  started_at?: string;
  ended_at?: string;
  wall_clock_ms: number;
}

export interface TaskGoalUsageOut {
  goal_id: string;
  status: TaskUsageStatus | string;
  task_count: number;
  task_ids?: string[];
  tasks_omitted?: number;
  runs: number;
  phases: number;
  unknown_phases: number;
  wall_clock_ms: number;
  billable_count: number;
  covered_attempts?: number;
  by_currency?: TaskUsageCurrencyOut[];
  unknown_reasons?: string[];
}

export interface TaskUsageOut {
  task_id: string;
  goal_id: string;
  status: TaskUsageStatus | string;
  reference_only: boolean;
  runs: number;
  phases: number;
  unknown_phases: number;
  wall_clock_ms: number;
  billable_count: number;
  covered_attempts?: number;
  by_currency?: TaskUsageCurrencyOut[];
  unknown_reasons?: string[];
  context?: TaskUsageContextOut;
  attempts?: TaskUsageAttemptOut[];
  attempts_omitted?: number;
  goal?: TaskGoalUsageOut;
}

export interface TaskBudgetPolicy {
  enabled: boolean;
  scope?: TaskBudgetScope | string;
  cost_enabled?: boolean;
  currency?: TaskBudgetCurrency | string;
  cost_limit_micros?: number;
  call_timeout_ms?: number;
  idle_timeout_ms?: number;
  max_cumulative_ms?: number;
  deadline?: string;
  stop_in_flight_on_time_limit?: boolean;
}

export interface TaskBudgetPrefs {
  enabled: boolean;
  cost_enabled: boolean;
  small_amount_exempt: boolean;
  currency?: TaskBudgetCurrency | string;
  small_amount_limit_micros?: number;
  call_timeout_ms?: number;
  idle_timeout_ms?: number;
  max_cumulative_ms?: number;
  stop_in_flight_on_time_limit?: boolean;
  revision: number;
}

export interface TaskBudgetTriggerOut {
  kind: string;
  category: string;
  summary: string;
}

export interface TaskBudgetAlertOut {
  id: string;
  run?: string;
  step?: string;
  grant_epoch: number;
  policy_revision: number;
  task_revision?: number;
  status: TaskBudgetAlertStatus | string;
  blocking?: boolean;
  triggers: TaskBudgetTriggerOut[];
  by_currency?: TaskUsageCurrencyOut[];
  foreign_currencies?: TaskUsageCurrencyOut[];
  unknown_attempt_ids?: string[];
  unknown_reasons?: string[];
  cumulative_wall_ms?: number;
  idle_elapsed_ms?: number;
  call_elapsed_ms?: number;
  created_at: string;
  updated_at: string;
  resolved_at?: string;
  resolved_action?: string;
  resolved_reason?: string;
  allowed_actions?: string[];
}

export interface TaskBudgetOut {
  reference_only: boolean;
  auto_charge: boolean;
  policy_revision: number;
  policy?: TaskBudgetPolicy;
  policy_scope?: TaskBudgetScope | string;
  bound_run?: string;
  policy_set_at?: string;
  next_policy?: TaskBudgetPolicy;
  next_policy_set_at?: string;
  last_progress_at?: string;
  idle_elapsed_ms?: number;
  call_elapsed_ms?: number;
  cumulative_wall_ms?: number;
  waiting_user?: boolean;
  priority_action?: TaskBudgetPriorityAction | string;
  allowed_scopes?: string[];
  allowed_actions?: string[];
  pending_alert?: TaskBudgetAlertOut;
  alert_history?: TaskBudgetAlertOut[];
  alert_history_omitted?: number;
}

export interface TaskBudgetModelOut {
  profile_ref?: string;
  profile_label?: string;
  profile_digest?: string;
  agent?: string;
  provider?: string;
  requested_model?: string;
  actual_model?: string;
  model_ref?: string;
  pricing_model?: string;
  available: boolean;
  unavailable_reason?: string;
}

export interface TaskBudgetRefsOut {
  workspace_id?: string;
  workspace_ref?: string;
  workspace_label?: string;
  verifier_ref?: string;
  verifier_digest?: string;
  goal_id?: string;
  task_id?: string;
  active_run?: string;
  last_run?: string;
  config_revision?: string;
}

export interface TaskBudgetPrefsOut extends UIBaseOut {
  reference_only: boolean;
  auto_charge: boolean;
  separate_from_single_turn: boolean;
  prefs: TaskBudgetPrefs;
  pricing?: TaskUsagePriceOut;
  pricing_model?: string;
  gaps?: string[];
}

export interface TaskBudgetGetOut extends UIBaseOut {
  mode: TaskBudgetQueryMode | string;
  reference_only: boolean;
  auto_charge: boolean;
  separate_from_single_turn: boolean;
  task_id?: string;
  revision?: number;
  stage?: string;
  grant_epoch?: number;
  policy_source: TaskBudgetPolicySource | string;
  effective_policy?: TaskBudgetPolicy;
  budget?: TaskBudgetOut;
  usage?: TaskUsageOut;
  goal_usage?: TaskGoalUsageOut;
  model: TaskBudgetModelOut;
  refs: TaskBudgetRefsOut;
  pricing?: TaskUsagePriceOut;
  global_prefs: TaskBudgetPrefs;
  priority_action?: TaskBudgetPriorityAction | string;
  allowed_scopes?: string[];
  allowed_actions?: string[];
  events?: TaskEventOut[];
  gaps?: string[];
  capabilities: TasksCapabilities;
}

export interface TaskDetailWithBudgetOut extends TaskDetailOut {
  usage?: TaskUsageOut;
  budget?: TaskBudgetOut;
}

export interface TaskBudgetAlertBinding {
  instanceId: string;
  workspaceId: string;
  workspaceRef: string;
  goalId: string;
  taskId: string;
  taskRevision: number;
  alertId: string;
  run: string;
  grantEpoch: number;
  policyRevision: number;
  alert: TaskBudgetAlertOut;
  allowedActions: TaskBudgetAction[];
  priorityAction: TaskBudgetPriorityAction;
  effectivePolicy?: TaskBudgetPolicy;
}

export interface UncertainTaskBudgetCommand {
  kind: 'resolve' | 'policy';
  commandId: string;
  taskId: string;
  instanceId: string;
  actionLabel: string;
  reason: string;
  /** resolve 专用绑定快照 */
  alertKey?: string;
  resolveArgs?: {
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
  };
  /** policy 专用绑定快照 */
  policyArgs?: {
    task_id: string;
    expected_revision: number;
    expected_backend_instance_id: string;
    expected_workspace_id?: string;
    expected_workspace_ref?: string;
    expected_goal_id?: string;
    bind?: TaskBudgetScope;
    target_run?: string;
    policy: TaskBudgetPolicy;
  };
  verifiedAt?: string;
  verifiedCanReplay?: boolean;
  verifiedSummary?: string;
}

export interface TaskBudgetFuncAvailability {
  prefsGet: boolean;
  prefsSet: boolean;
  get: boolean;
  check: boolean;
  policy: boolean;
  resolve: boolean;
  reconcile: boolean;
  singleTurnBudgetSet: boolean;
  checkpointPause: boolean;
  executionAvailable: boolean;
  unavailableReasons: Record<string, string>;
}

/** 当前任务进度弹窗解析后的活动绑定上下文（绑定真实任务、运行与授权代次，绝不盲取 runs[0]）。 */
export interface TaskActivityContext {
  latestActivity: TaskActivityOut | null;
  currentRun?: string;
  currentEpoch?: number;
  runStartedAt?: string;
  canShowActivity: boolean;
}
