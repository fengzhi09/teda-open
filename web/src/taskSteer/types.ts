// 与 internal/uiprotocol/task_steer.go 精确对齐的长任务补充要求与调整模型协议类型。
// 客户端只传已登记的 profile_ref、command_id 与 preview_digest，
// 绝不传镜像、argv、环境变量、模型猜测名或宿主路径。

import type { TasksCapabilities, UIBaseOut } from '../api/types';
import type {
  TaskBudgetAlertOut,
  TaskGoalUsageOut,
  TaskUsageCurrencyOut,
  TaskUsagePriceOut,
} from '../taskBudget/types';

export const FUNC_TASKS_STEER_PREVIEW = 'ui.tasks.steer.preview';
export const FUNC_TASKS_STEER_CONFIRM = 'ui.tasks.steer.confirm';
export const FUNC_TASKS_STEER_EDIT = 'ui.tasks.steer.edit';
export const FUNC_TASKS_STEER_CANCEL = 'ui.tasks.steer.cancel';
export const FUNC_TASKS_STEER_REVIEW = 'ui.tasks.steer.review';

export const TASK_STEER_FUNCTIONS = [
  FUNC_TASKS_STEER_PREVIEW,
  FUNC_TASKS_STEER_CONFIRM,
  FUNC_TASKS_STEER_EDIT,
  FUNC_TASKS_STEER_CANCEL,
  FUNC_TASKS_STEER_REVIEW,
] as const;

export type TaskSteerStatus = 'pending' | 'applied' | 'canceled' | 'interrupted';
export type TaskSteerApplyMode = 'safe_point' | 'replan_dispatch';
export type TaskSteerEffectiveTiming = 'next_safe_point' | 'on_resume' | 'immediate' | 'blocked';
export type TaskSteerDispatchKind =
  | 'continue_from_checkpoint'
  | 'safe_point_handoff'
  | 'replan_new_run';
export type TaskSteerPriorityAction = '' | 'reconcile' | 'stop_pending' | 'pause_pending';

export type TaskSteerAssertionKind =
  | 'file_contains'
  | 'file_not_contains'
  | 'json_equals'
  | 'file_refs';

export type TaskSteerAcceptanceStatus =
  | 'not_required'
  | 'bound'
  | 'pending_verification'
  | 'human_approved'
  | 'human_rejected';

export type TaskSteerReviewAction = 'reverify' | 'approve' | 'reject';

export type TaskSteerReviewStatus =
  | 'pending'
  | 'approved'
  | 'rejected'
  | 'reverified'
  | 'reverify_failed'
  | 'expired'
  | 'superseded';

export type TaskVerificationSource =
  | 'machine'
  | 'machine_reverified'
  | 'human_approved'
  | 'human_rejected'
  | 'pending_human_review';

export interface TaskSteerAssertion {
  kind: TaskSteerAssertionKind | string;
  name?: string;
  path: string;
  text?: string;
  json_path?: string[];
  value?: unknown;
}

export interface TaskSteerAssertionDraft {
  id: string;
  kind: TaskSteerAssertionKind;
  name: string;
  path: string;
  text: string;
  jsonPathText: string;
  valueText: string;
}

export interface TaskSteerUnverifiedItemOut {
  steer_id: string;
  addition: string;
  goal_revision?: string;
  applied_run?: string;
  applied_revision?: number;
  applied_at?: string;
}

export interface TaskSteerAssertionCheckOut {
  name: string;
  kind: string;
  path: string;
  ok: boolean;
  reason?: string;
}

export interface TaskSteerReviewOut {
  status: TaskSteerReviewStatus | string;
  source?: TaskVerificationSource | string;
  permission_ref: string;
  review_digest: string;
  task_id: string;
  workspace_ref?: string;
  goal_id?: string;
  goal_revision?: string;
  run: string;
  grant_epoch: number;
  candidate_id: string;
  baseline_digest?: string;
  tree_digest?: string;
  patch_digest: string;
  snapshot_digest?: string;
  verifier_digest?: string;
  machine_passed: boolean;
  machine_verdict?: string;
  machine_summary?: string;
  unverified_items?: TaskSteerUnverifiedItemOut[];
  decision?: string;
  approver?: string;
  reason?: string;
  command_id?: string;
  added_assertions?: TaskSteerAssertion[];
  assertion_digest?: string;
  assertion_checks?: TaskSteerAssertionCheckOut[];
  created_at?: string;
  expires_at?: string;
  decided_at?: string;
  expired?: boolean;
  can_reverify: boolean;
  can_approve: boolean;
  can_reject: boolean;
  blocked_reason?: string;
}

export interface TaskSteerAcceptanceOut {
  status: TaskSteerAcceptanceStatus | string;
  assertion_count?: number;
  assertion_digest?: string;
  assertions?: TaskSteerAssertion[];
  pending_steer_ids?: string[];
  unverified_items?: TaskSteerUnverifiedItemOut[];
  review?: TaskSteerReviewOut;
  summary?: string;
}

export interface TaskSteerProfileSummary {
  profile_ref: string;
  profile_label?: string;
  profile_digest?: string;
  agent?: string;
  model?: string;
  model_ref?: string;
  network: boolean;
  network_mode?: string;
  destination?: string;
  available: boolean;
  unavailable_reason?: string;
}

export interface TaskSteerProfileOption extends TaskSteerProfileSummary {
  current?: boolean;
  compatible: boolean;
  incompatible_reason?: string;
}

export interface TaskSteerGoalDiffOut {
  changed: boolean;
  before_goal: string;
  addition?: string;
  after_goal: string;
  before_bytes: number;
  after_bytes: number;
  max_goal_bytes: number;
}

export interface TaskSteerProfileDiffOut {
  changed: boolean;
  before: TaskSteerProfileSummary;
  after: TaskSteerProfileSummary;
}

export interface TaskSteerDiffOut {
  goal: TaskSteerGoalDiffOut;
  profile: TaskSteerProfileDiffOut;
  acceptance?: TaskSteerAcceptanceOut;
  scope_unchanged: boolean;
  verifier_unchanged: boolean;
  workspace_ref?: string;
  verifier_ref?: string;
  verifier_digest?: string;
  allowed_paths?: string[];
}

export interface TaskSteerTimingOut {
  apply_mode: TaskSteerApplyMode | string;
  effective_apply_mode?: TaskSteerApplyMode | string;
  effective_timing: TaskSteerEffectiveTiming | string;
  safe_point: string;
  safe_point_summary: string;
  dispatch_kind: TaskSteerDispatchKind | string;
  treated_as_resume: boolean;
  requires_replan: boolean;
  requires_reapproval: boolean;
  requires_final_verify: boolean;
  invalidates_old_plan: boolean;
  invalidates_old_approvals: boolean;
  invalidates_stale_context: boolean;
  preserves_checkpoint: boolean;
  preserves_prior_evidence: boolean;
  preserves_spent_usage: boolean;
  replan_nodes?: string[];
  staged_for_replan_dispatch?: boolean;
  next_actions?: string[];
  follow_up_summary?: string;
}

/** 预算影响：目标累计时间、分币种参考用量、剩余阈值、待用户决定的提醒与独立预算入口。 */
export interface TaskSteerBudgetImpactOut {
  reference_only: boolean;
  policy_enabled?: boolean;
  currency?: string;
  cost_limit_micros?: number;
  max_cumulative_ms?: number;
  deadline?: string;
  cumulative_wall_ms?: number;
  spent_by_currency?: TaskUsageCurrencyOut[];
  goal_usage?: TaskGoalUsageOut;
  unknown_reasons?: string[];
  pending_alert?: TaskBudgetAlertOut;
  allowed_actions?: string[];
  requires_user_decision?: boolean;
  budget_exceeded?: boolean;
  budget_unknown?: boolean;
  remaining_micros?: number;
  remaining_time_ms?: number;
  next_step_price_known: boolean;
  adjust_entry?: string[];
  notes?: string[];
}

export interface TaskSteerCostImpactOut {
  reference_only: boolean;
  auto_charge: boolean;
  current_model?: string;
  target_model?: string;
  pricing_model?: string;
  pricing?: TaskUsagePriceOut;
  pricing_model_mismatch?: boolean;
  spent_by_currency?: TaskUsageCurrencyOut[];
  unknown_reasons?: string[];
  budget_policy_enabled?: boolean;
  budget?: TaskSteerBudgetImpactOut;
  notes?: string[];
}

export interface TaskSteerRecordOut {
  steer_id: string;
  status: TaskSteerStatus | string;
  edit_count?: number;
  source_run?: string;
  applied_run?: string;
  base_revision: number;
  applied_revision?: number;
  base_grant_epoch: number;
  applied_grant_epoch?: number;
  base_goal_revision?: string;
  applied_goal_revision?: string;
  apply_mode?: TaskSteerApplyMode | string;
  staged_for_replan_dispatch?: boolean;
  effective_timing?: TaskSteerEffectiveTiming | string;
  safe_point?: string;
  dispatch_kind?: TaskSteerDispatchKind | string;
  requires_replan?: boolean;
  invalidated_old_plan?: boolean;
  invalidated_old_approvals?: boolean;
  preserved_checkpoint_id?: string;
  diff: TaskSteerDiffOut;
  reason?: string;
  created_at: string;
  updated_at: string;
  applied_at?: string;
  closed_at?: string;
}

export interface TaskSteerEvidenceOut {
  run: string;
  attempt: number;
  grant_epoch: number;
  profile_ref?: string;
  model?: string;
  goal_revision?: string;
  plan_digest?: string;
  grant_id?: string;
  checkpoint_id?: string;
  candidate_ref?: string;
  report_ref?: string;
  verdict?: string;
  coding_sop_status?: string;
  snapshot_digest?: string;
  patch_digest?: string;
  changed_paths?: string[];
  archived_at: string;
  reason?: string;
}

export interface TaskSteerStateOut {
  priority_action?: TaskSteerPriorityAction | string;
  can_steer: boolean;
  can_edit: boolean;
  can_cancel: boolean;
  can_dispatch?: boolean;
  blocked_reason?: string;
  effective_profile: TaskSteerProfileSummary;
  acceptance?: TaskSteerAcceptanceOut;
  pending?: TaskSteerRecordOut;
  last_applied?: TaskSteerRecordOut;
  history?: TaskSteerRecordOut[];
  history_omitted?: number;
  prior_evidence?: TaskSteerEvidenceOut[];
}

export interface TasksSteerPreviewArgs {
  task_id: string;
  expected_workspace_id?: string;
  expected_workspace_ref?: string;
  expected_goal_id?: string;
  expected_run?: string;
  expected_revision?: number;
  steer_id?: string;
  addition?: string;
  assertions?: TaskSteerAssertion[];
  profile_ref?: string;
  apply_mode?: TaskSteerApplyMode | string;
}

export interface TasksSteerPreviewOut extends UIBaseOut {
  task_id: string;
  revision: number;
  stage: string;
  grant_epoch: number;
  active_run?: string;
  last_run?: string;
  goal_id?: string;
  workspace_id?: string;
  workspace_ref?: string;
  config_revision?: string;
  preview_digest: string;
  priority_action?: TaskSteerPriorityAction | string;
  can_apply: boolean;
  can_edit: boolean;
  can_cancel: boolean;
  can_dispatch_after_confirm?: boolean;
  blocked_reason?: string;
  next_actions?: string[];
  follow_up_summary?: string;
  diff: TaskSteerDiffOut;
  timing: TaskSteerTimingOut;
  cost_impact: TaskSteerCostImpactOut;
  available_profiles: TaskSteerProfileOption[];
  current_pending?: TaskSteerRecordOut;
  last_applied?: TaskSteerRecordOut;
  capabilities: TasksCapabilities;
}

export interface TasksSteerConfirmArgs {
  command_id: string;
  task_id: string;
  expected_revision: number;
  expected_backend_instance_id: string;
  expected_workspace_id?: string;
  expected_workspace_ref?: string;
  expected_goal_id?: string;
  expected_run?: string;
  expected_config_revision?: string;
  preview_digest: string;
  steer_id?: string;
  addition?: string;
  assertions?: TaskSteerAssertion[];
  profile_ref?: string;
  apply_mode?: TaskSteerApplyMode | string;
}

export interface TasksSteerEditArgs {
  command_id: string;
  task_id: string;
  steer_id: string;
  expected_revision: number;
  expected_backend_instance_id: string;
  expected_workspace_id?: string;
  expected_workspace_ref?: string;
  expected_goal_id?: string;
  expected_run?: string;
  expected_config_revision?: string;
  preview_digest: string;
  addition?: string;
  assertions?: TaskSteerAssertion[];
  profile_ref?: string;
  apply_mode?: TaskSteerApplyMode | string;
}

export interface TasksSteerCancelArgs {
  command_id: string;
  task_id: string;
  steer_id: string;
  expected_revision: number;
  expected_backend_instance_id: string;
  expected_workspace_id?: string;
  expected_workspace_ref?: string;
  expected_goal_id?: string;
  expected_run?: string;
}

export interface TasksSteerReviewArgs {
  command_id: string;
  task_id: string;
  action: TaskSteerReviewAction | string;
  expected_revision: number;
  expected_backend_instance_id: string;
  expected_workspace_id?: string;
  expected_workspace_ref?: string;
  expected_goal_id?: string;
  expected_goal_revision?: string;
  expected_run?: string;
  expected_grant_epoch?: number;
  expected_patch_digest?: string;
  expected_candidate_id?: string;
  expected_steer_ids?: string[];
  permission_ref: string;
  review_digest: string;
  assertions?: TaskSteerAssertion[];
  reason?: string;
}

export interface TaskSteerAvailability {
  preview: boolean;
  confirm: boolean;
  edit: boolean;
  cancel: boolean;
  review: boolean;
  unavailableReasons: Record<string, string>;
}

export type TaskSteerDialogMode = 'create' | 'edit' | 'cancel';

export interface TaskSteerDraft {
  addition: string;
  assertions: TaskSteerAssertionDraft[];
  profileRef: string;
  applyMode: TaskSteerApplyMode;
}

export interface TaskSteerBindingContext {
  instanceId: string;
  workspaceId: string;
  workspaceRef: string;
  workspaceLabel: string;
  goalId: string;
  goalTitle: string;
  taskId: string;
  revision: number;
  stage: string;
  run: string;
  configRevision: string;
  steerId?: string;
  previewDigest?: string;
}

export type TaskSteerUncertainKind = 'confirm' | 'edit' | 'cancel' | 'review';

export interface UncertainTaskSteerCommand {
  kind: TaskSteerUncertainKind;
  commandId: string;
  args:
    | TasksSteerConfirmArgs
    | TasksSteerEditArgs
    | TasksSteerCancelArgs
    | TasksSteerReviewArgs;
  binding: TaskSteerBindingContext;
  reviewAction?: TaskSteerReviewAction;
  reviewDigest?: string;
  permissionRef?: string;
  reason: string;
  verifiedAt?: string;
  verifiedOutcome?:
    | 'applied_or_pending'
    | 'canceled'
    | 'still_pending'
    | 'not_found'
    | 'drifted'
    | 'resolved';
  verifiedSummary?: string;
  canRetrySameCommand?: boolean;
}
