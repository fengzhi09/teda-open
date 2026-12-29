// 与 internal/backend/web_auth.go、web_api.go 及 internal/uiprotocol 精确对齐的类型定义。

import type { TaskBudgetPolicy } from '../taskBudget/types';
import type { TaskSteerStateOut } from '../taskSteer/types';

export type {
  TaskSteerAcceptanceOut,
  TaskSteerAcceptanceStatus,
  TaskSteerAssertion,
  TaskSteerAssertionCheckOut,
  TaskSteerAssertionKind,
  TaskSteerCostImpactOut,
  TaskSteerDiffOut,
  TaskSteerEvidenceOut,
  TaskSteerGoalDiffOut,
  TaskSteerProfileDiffOut,
  TaskSteerProfileOption,
  TaskSteerProfileSummary,
  TaskSteerRecordOut,
  TaskSteerReviewAction,
  TaskSteerReviewOut,
  TaskSteerReviewStatus,
  TaskSteerStateOut,
  TaskSteerTimingOut,
  TaskSteerUnverifiedItemOut,
  TasksSteerCancelArgs,
  TasksSteerConfirmArgs,
  TasksSteerEditArgs,
  TasksSteerPreviewArgs,
  TasksSteerPreviewOut,
  TasksSteerReviewArgs,
  TaskVerificationSource,
} from '../taskSteer/types';

export type WebHandoffState = 'none' | 'ready' | 'active' | 'stopped' | 'paused' | 'error';

export interface WebHandoffHint {
  state: WebHandoffState;
  target_instance_id?: string;
  config_revision?: string;
  workspace_id?: string;
  execution_ready?: boolean;
  reason?: string;
}

export interface WebSessionOut {
  csrf: string;
  expires_at: string;
  instance_id: string;
  person_port?: string;
  handoff?: WebHandoffHint;
}

export interface WebProjectInfo {
  id: string;
  label: string;
  instance_id: string;
  workspace_id: string;
  folder?: string;
  goal_id?: string;
  route_threshold?: number;
  revision?: number;
}

export type WebProjectLocation =
  | { state: 'suggested'; label: string; reason: string; ref: string }
  | { state: 'saved'; label: string };

export interface WebProjectCreateRequest {
  command_id: string;
  label: string;
  objective: string;
  location_ref?: string;
  location_name?: string;
  advisor_id?: string;
}

export interface WebProjectCreationStatus {
  command_id: string;
  state: 'pending' | 'in_flight' | 'attached' | 'unknown';
  can_resume: boolean;
  label?: string;
  objective?: string;
  advisor_id?: string;
  project_id?: string;
  goal_id?: string;
  plan_command_id?: string;
  plan_state?: string;
}

export interface WebProjectCreationStatusOut {
  instance_id: string;
  workspace_id: string;
  creations: WebProjectCreationStatus[];
}

export interface WebProjectCreated {
  instance_id: string;
  workspace_id: string;
  project: WebProjectInfo;
  goal_id: string;
  location?: Extract<WebProjectLocation, { state: 'saved' }>;
}

export interface WebProjectRouteExecution {
  commandId: string;
  routeRef: string;
}

export interface WebGoalRouteExecution {
  commandId: string;
  routeRef?: string;
  goalRouteRef: string;
  routeWindowId: string;
}

export interface WebProjectRouteAdvice {
  route_ref?: string;
  action: 'new' | 'existing' | 'ask';
  project_id?: string;
  confusion?: number;
  threshold: number;
  reason: string;
  provider: string;
  model?: string;
}

export interface WebHandoffOut {
  csrf: string;
  expires_at: string;
  instance_id: string;
  previous_instance_id?: string;
  switched: boolean;
  revoked?: boolean;
  handoff?: WebHandoffHint;
}

export interface WebManagedAssertion {
  kind: string;
  name?: string;
  path: string;
  text?: string;
  json_path?: string[];
  value?: unknown;
}

export interface WebManagedPreflightArgs {
  profile?: string;
  isolation?: string;
  assertions?: WebManagedAssertion[];
}

export interface WebManagedCandidate {
  agent: string;
  agent_label?: string;
  provider?: string;
  model?: string;
  model_ref?: string;
  available: boolean;
  reason?: string;
}

export interface WebManagedPreflightOut {
  ready: boolean;
  registered: boolean;
  running: boolean;
  workspace_id?: string;
  config_revision?: string;
  instance_id?: string;
  plan_digest?: string;
  review_proof?: string;
  agent?: string;
  agent_label?: string;
  provider?: string;
  model?: string;
  model_ref?: string;
  isolation?: string;
  persistence_scope?: string;
  candidates?: WebManagedCandidate[];
  unavailable_kind?: string;
  reason?: string;
  remediation?: string;
  missing_fields?: string[];
}

export interface WebManagedPrepareArgs {
  profile: string;
  isolation?: string;
  assertions?: WebManagedAssertion[];
  workspace_id?: string;
  plan_digest?: string;
}

export interface WebManagedPrepareOut {
  ready: boolean;
  registered: boolean;
  running: boolean;
  workspace_id?: string;
  config_revision?: string;
  instance_id?: string;
  plan_digest?: string;
  review_proof?: string;
  agent?: string;
  model?: string;
  isolation?: string;
  persistence_scope?: string;
  reason?: string;
}

export interface WebLogoutOut {
  revoked: boolean;
  instance_id: string;
}

export interface UIProblem {
  code: string;
  message: string;
  retryable: boolean;
}

export interface UIErrorResponse {
  api_version?: string;
  request_id?: string;
  instance_id?: string;
  error?: UIProblem;
}

export interface UIBaseOut {
  api_version: string;
  request_id: string;
  instance_id: string;
}

export interface WorkspaceIdentityOut {
  workspace_id: string;
  label: string;
  status: string;
  read_only?: boolean;
  config_revision?: string;
  reason?: string;
  project_count: number;
}

export interface UnavailableCapability {
  func_name: string;
  reason: string;
}

export interface ChatAgent {
  ref: string;
  label: string;
  available: boolean;
  unavailable_reason?: string;
  default_model: string;
}

export type ChatL3Mode = 'default' | 'independent' | 'fixed_adviser' | 'error';

export interface ChatL3Capability {
  mode: ChatL3Mode | string;
  source?: string;
  model?: string;
  adviser_agent?: string;
  label?: string;
  error?: string;
}

export interface ChatCapabilities {
  goal_conversation?: { agent_refs: string[] };
  agents: ChatAgent[];
  l3?: ChatL3Capability;
}

export interface ChatUsage {
  prompt_tokens?: number;
  completion_tokens?: number;
  total_tokens?: number;
  elapsed_ms?: number;
  model?: string;
}

export interface TasksCapabilities {
  execution_available: boolean;
  mode: string;
  reason: string;
  native_goal: boolean;
  checkpoint_pause: boolean;
  event_budget: number;
  max_deadline_seconds: number;
  permission_mode?: string;
  permission_blacklist_count?: number;
}

export interface BoardSuiteInfo {
  suite_id: string;
  suite_revision: string;
  name: string;
  mode: string;
  summary: string;
  status_label: string;
  artifact_type?: string;
  effects?: string[];
}

export interface BoardTrustedSecretHostCapabilities {
  enabled: boolean;
  connected: boolean;
  receiver_service?: string;
  allowed_kinds?: string[];
  max_ttl_seconds?: number;
  web_handoff_only?: boolean;
}

export interface BoardCapabilities {
  available: boolean;
  reason?: string;
  suites: BoardSuiteInfo[];
  trusted_secret_host?: BoardTrustedSecretHostCapabilities;
}

export interface CapabilitiesOut extends UIBaseOut {
  workspace_label: string;
  workspace?: WorkspaceIdentityOut;
  resources: string[];
  functions: string[];
  unavailable: UnavailableCapability[];
  notes: string[];
  tasks: TasksCapabilities;
  chat: ChatCapabilities;
  board: BoardCapabilities;
  bsp_workbenches?: {
    suite_id: string;
    suite_revision: string;
    title: string;
    simulation: boolean;
    live: boolean;
  }[];
  interaction?: InteractionCapabilities;
  presales?: PresalesCapabilities;
}

export interface BoardDimensions {
  deliverable?: string;
  intent?: string;
  stage?: string;
  domain_object?: string;
}

export interface BoardSummary {
  topic_count: number;
  goal_count: number;
  active_goal_count: number;
  pending_question_count: number;
  delivery_count: number;
  held_suites: number;
  successful_calls: number;
}

export interface BoardTopic {
  id: string;
  revision: number;
  title: string;
  summary?: string;
  goal_count: number;
  updated_at: string;
}

export interface BoardSuiteBinding {
  suite_id: string;
  suite_revision: string;
  name?: string;
  mode?: string;
  dimensions?: BoardDimensions;
  selection_reason?: string;
}

export interface BoardOption {
  id: string;
  label: string;
  description?: string;
  exclusive?: boolean;
}

export interface BoardScoreSpec {
  min: number;
  max: number;
  step: number;
  allow_skip?: boolean;
  labels?: Record<string, string>;
  delivery_id?: string;
  delivery_version?: number;
}

export interface BoardSecretMeta {
  kind: string;
  receiver_service: string;
  purpose: string;
  ttl_seconds: number;
  delivery_state?: string;
  delivery_id?: string;
  attempted_at?: string;
}

export interface GoalPlanWait {
  original_revision: number;
  domain_id: string;
  delegation_id: string;
  wait_point: string;
}

export interface GoalsPlanResumeOut extends UIBaseOut {
  goal_id: string;
  goal_revision: number;
  spec_revision: number;
  question_id: string;
  question_revision: number;
  wait: GoalPlanWait;
  workspace?: WorkspaceIdentityOut;
  goal: GoalStartDraft;
  workflow?: { manifest_digest?: string };
  plan_digest: string;
  question: string;
  answer: { text?: string; options?: BoardOption[]; custom_text?: string };
  suite_id: string;
  suite_revision: string;
  suggestion?: SuiteSuggestion;
  execution?: GoalsPreviewExecutionOut;
  scope?: GoalsPreviewScope;
  consumed_at: string;
  resumed_at: string;
  replayed: boolean;
}

export interface BoardQuestion {
  id: string;
  goal_id: string;
  goal_revision: number;
  question_revision: number;
  kind: string;
  kind_label: string;
  prompt: string;
  options?: BoardOption[];
  allow_custom?: boolean;
  allow_empty?: boolean;
  min_select?: number;
  max_select?: number;
  min_length?: number;
  max_length?: number;
  purpose?: string;
  plan_wait?: GoalPlanWait;
  score?: BoardScoreSpec;
  secret?: BoardSecretMeta;
  status: string;
  expires_at?: string;
}

export interface BoardScore {
  id: string;
  delivery_id?: string;
  delivery_version?: number;
  rater_kind: string;
  rater_label: string;
  skipped: boolean;
  value?: number;
  scale_label?: string;
  comment?: string;
  recorded_at: string;
}

export interface BoardEvidenceItem {
  source: string;
  ref_id?: string;
  revision?: string;
  snippet?: string;
  verified: boolean;
  note?: string;
}

export interface PresalesQuoteItem {
  sku: string;
  name: string;
}

export interface PresalesQuoteArgs {
  expected_backend_instance_id: string;
  goal_id: string;
  goal_revision: number;
  delivery_id: string;
  sku: string;
}

export interface PresalesQuoteOut extends UIBaseOut {
  workspace_id: string;
  goal_id: string;
  goal_revision: number;
  delivery_id: string;
  store: string;
  team: string;
  sku: string;
  brand?: string;
  price: string;
  source: string;
  revision: number;
  collected_at: string;
  expires_at: string;
  checked_at: string;
}

export interface InteractiveResourceRef {
  source: string;
  package_id: string;
  revision: number;
  sha256: string;
  page_sha256?: string;
}

export interface InteractiveResourceOut extends UIBaseOut {
  resource: InteractiveResourceRef;
  page_sha256: string;
  title: string;
  quote: Omit<PresalesQuoteOut, keyof UIBaseOut>;
}

export interface BoardDelivery {
  id: string;
  version: number;
  kind: string;
  status: string;
  status_label: string;
  run_id?: string;
  task_id?: string;
  summary?: string;
  draft?: string;
  source_revision?: string;
  source_digest?: string;
  evidence_count: number;
  evidence?: BoardEvidenceItem[];
  quote_items?: PresalesQuoteItem[];
  interactive_resource?: InteractiveResourceRef;
  pending_checks?: string[];
  conflicts?: string[];
  source_note?: string;
  /** 独立撤回原因；仅 withdrawn 状态由后端填充，绝不以 source_note 冒充。 */
  withdrawn_reason?: string;
  review?: BoardDeliveryReview;
  created_at: string;
}

export interface BoardRequiredCheck {
  id: string;
  label: string;
  scope: string;
  verifier_ref: string;
}

export interface BoardDeliveryReviewEvidence {
  receipt_ref?: string;
  receipt_digest?: string;
  run_id?: string;
  candidate_id?: string;
  patch_digest?: string;
  snapshot_digest?: string;
  report_ref?: string;
  report_digest?: string;
  verifier_digest?: string;
  verdict?: string;
}

export interface BoardDeliveryReview {
  criteria?: Array<BoardRequiredCheck & {
    status: string;
    reason?: string;
    evidence?: BoardDeliveryReviewEvidence;
  }>;
  status: 'pending' | 'blocked' | 'accepted' | 'returned';
  review_digest?: string;
  reason?: string;
  checked_criteria?: number[];
  acceptance?: string[];
  reviewed_at?: string;
  can_accept: boolean;
  can_return: boolean;
  limitations?: string[];
  evidence?: BoardDeliveryReviewEvidence;
}

export interface BoardRun {
  run_id: string;
  task_id?: string;
  invocation_id?: string;
  agent?: string;
  kind?: string;
  status: string;
  suite_id?: string;
  suite_revision?: string;
  summary?: string;
  started_at: string;
  finished_at?: string;
}

export interface BoardTaskApprovalRef {
  run: string;
  grant_epoch: number;
  permission_ref: string;
  purpose?: string;
  task_revision: number;
}

export interface BoardTaskRef {
  task_id: string;
  run_id?: string;
  agent?: string;
  goal_revision: number;
  spec_revision?: number;
  suite_id?: string;
  suite_revision?: string;
  stage?: string;
  status: string;
  status_label: string;
  summary?: string;
  reconcile_reason?: string;
  pending_approval?: BoardTaskApprovalRef;
  subagent_summary?: TaskSubagentSummaryOut;
  linked_at: string;
  updated_at?: string;
}

export interface BoardGoal {
  id: string;
  topic_id: string;
  revision: number;
  spec_revision: number;
  title: string;
  objective?: string;
  status: string;
  status_label: string;
  status_reason?: string;
  suite?: BoardSuiteBinding;
  constraints?: string[];
  required_checks?: BoardRequiredCheck[];
  required_check_history?: { spec_revision: number; checks: BoardRequiredCheck[] | null }[];
  acceptance?: string[];
  notes?: string[];
  pending_question?: BoardQuestion;
  plan_question?: BoardQuestion;
  current_task?: BoardTaskRef;
  /** B16 T62：客服目标当前归并后的顾客条件（仅客服套件目标返回） */
  presales_demand?: PresalesDemandOut;
  /** B16 T62：待审草稿最近一次实时复核结果（变价/缺货/撤权/换店/过期时 withdrawn=true） */
  presales_check?: PresalesDeliveryCheckOut;
  deliveries?: BoardDelivery[];
  scores?: BoardScore[];
  runs?: BoardRun[];
  updated_at: string;
}

export interface BoardReceipt {
  command_id: string;
  operation: string;
  target_id?: string;
  result_id?: string;
  revision?: number;
  replayed: boolean;
  summary?: string;
}

export interface KnowledgeValidation {
  source_faithfulness: string;
  professional_correctness: string;
  task_applicability: string;
  record_ref: string;
}

export type SuggestedResourceKind = 'knowledge' | 'experience' | 'tool' | string;

export type ResourceCandidateStatus =
  | 'ready'
  | 'needs_config'
  | 'needs_authorization'
  | 'unavailable'
  | 'unverified'
  | 'empty'
  | string;

export interface SuggestedResourceSource {
  service: string;
  ref: string;
  item_id?: string;
  version: string;
  snapshot_ref?: string;
  upstream_version?: string;
  locator?: string;
  digest?: string;
  release_ref?: string;
  index_revision?: string;
  endpoint_host?: string;
}

export interface SuggestedResourceScope {
  kind: string;
  workspace_id?: string;
  task_id?: string;
  purpose?: string;
  suite_id?: string;
  store?: string;
  actions?: string[];
  scopes?: string[];
  isolation_note?: string;
}

export interface SuggestedResourceValidity {
  eligibility: string;
  verified: boolean;
  validation?: KnowledgeValidation;
  checked_at?: string;
  authorization_revision?: number;
  task_binding_revision?: number;
}

export interface SuggestedResourceCandidate {
  kind: SuggestedResourceKind;
  title: string;
  source: SuggestedResourceSource;
  scope: SuggestedResourceScope;
  evidence_tags?: string[];
  recall_sources?: string[];
  match_level?: string;
  validity: SuggestedResourceValidity;
  available: boolean;
  status: ResourceCandidateStatus;
  status_label: string;
  reason: string;
  requires?: string[];
  effects?: string[];
}

export interface ResourceSuggestionGroup {
  kind: SuggestedResourceKind;
  configured: boolean;
  available: boolean;
  status: ResourceCandidateStatus;
  status_label: string;
  degraded?: boolean;
  reason?: string;
  gaps?: string[];
  channel_notes?: string[];
  candidates: SuggestedResourceCandidate[];
}

export interface ResourceSuggestions {
  workspace_id?: string;
  query_scope?: string;
  checked_at?: string;
  knowledge: ResourceSuggestionGroup;
  experiences: ResourceSuggestionGroup;
  tools: ResourceSuggestionGroup;
}

export interface SuiteCandidate {
  suite_id: string;
  suite_revision?: string;
  name?: string;
  sources?: string[];
  match_level?: string;
  reason: string;
}

export interface SuiteSuggestion {
  goal_id: string;
  revision: number;
  recommended?: string;
  recommended_revision?: string;
  status?: string;
  decided_by?: string;
  reason: string;
  deliverable?: string;
  intent?: string;
  dimensions?: BoardDimensions;
  degraded?: boolean;
  needs_clarify?: boolean;
  unavailable?: boolean;
  clarify_prompt?: string;
  channel_notes?: string[];
  candidates: SuiteCandidate[];
  resources?: ResourceSuggestions;
}

export interface GoalMaintenanceOut {
  goal_id: string;
  topic_id: string;
  created: boolean;
}

export interface BoardOut extends UIBaseOut {
  maintenance?: GoalMaintenanceOut;
  workspace_label: string;
  workspace?: WorkspaceIdentityOut;
  summary: BoardSummary;
  topics: BoardTopic[];
  goals: BoardGoal[];
  suites: BoardSuiteInfo[];
  receipt?: BoardReceipt;
  suggestion?: SuiteSuggestion;
  /** B16 T62：客服套件 start_work / answer_question(continue) / reopen_goal 的结构化结果 */
  presales?: GoalsStartPresalesOut;
  /** B16 T62：verify_delivery 实时复核结果 */
  delivery_check?: PresalesDeliveryCheckOut;
}

export interface GoalStartDraft {
  title: string;
  objective: string;
  constraints?: string[];
  required_checks?: BoardRequiredCheck[];
  acceptance?: string[];
  note?: string;
}

export interface GoalsPreviewManualOption {
  suite_id: string;
  suite_revision: string;
  name: string;
  summary?: string;
  mode?: string;
  status: string;
  status_label: string;
  reason: string;
  required?: string[];
  effects?: string[];
  entry?: string;
  agents?: string[];
}

export interface TaskProfileOut {
  ref: string;
  label: string;
  agent: string;
  model: string;
  model_ref: string;
  digest: string;
  network: boolean;
  network_mode: string;
  destination: string;
  available: boolean;
  unavailable_reason?: string;
}

export interface TaskRefOut {
  ref: string;
  label: string;
}

export interface TaskWorkspaceOut {
  evidence_verifiers?: Array<{ ref: string; checks: Record<string, string> }>;
  required_evidence_by_verifier?: Record<string, BoardRequiredCheck[]>;
  ref: string;
  label: string;
  read_only?: TaskRefOut[];
  verifier_refs?: string[];
}

export interface TaskVerifierOut {
  ref: string;
  label: string;
  digest: string;
  allowed_paths: string[];
  checks: string[];
  workspace_refs?: string[];
  bound?: boolean;
}

export interface TaskCombinationOut {
  workspace_ref: string;
  workspace_label: string;
  verifier_ref: string;
  verifier_label: string;
  verifier_digest: string;
  read_only?: TaskRefOut[];
  allowed_paths: string[];
  checks: string[];
}

export interface GoalsPreviewExecutionOut {
  available: boolean;
  reason?: string;
  config_revision?: string;
  profiles: TaskProfileOut[];
  workspaces: TaskWorkspaceOut[];
  verifiers: TaskVerifierOut[];
  combinations?: TaskCombinationOut[];
  gaps?: string[];
}

export interface GoalsPreviewScope {
  status: 'planning_only' | 'contract_match';
  summary: string;
  suite_id?: string;
  suite_revision?: string;
  artifact_type?: string;
  verification_status: 'conditions_missing' | 'awaiting_evidence';
  verification_summary: string;
}

export interface GoalReviewRequest {
  goal_id: string;
  expected_goal_revision: number;
  expected_workspace_id: string;
  steps: string[];
  assertions?: ChatGoalAssertion[];
  profile_ref?: string;
  workspace_ref?: string;
  verifier_ref?: string;
  deadline_seconds?: number;
  budget_policy?: TaskBudgetPolicy;
  managed_preflight?: string;
  retest_selection_id?: string;
  authorization?: string;
}

export interface GoalReviewStep {
  id: string;
  summary: string;
  target_files: string[];
  verification: string;
}

export interface GoalCoverageOut {
  status: 'covered' | 'unclassified' | 'insufficient' | 'needs_authorization' | 'missing'
    | 'dependency_unavailable' | 'conflict';
  reason: string;
  dependency?: string;
  suite_id?: string;
  suite_revision?: string;
  proof?: string;
  expires_at?: string;
}

export interface GoalReviewOut {
  retest_selection_id?: string;
  coverage?: GoalCoverageOut;
  status: 'ready' | 'blocked';
  reason?: string;
  digest?: string;
  baseline_digest?: string;
  suite_id?: string;
  suite_revision?: string;
  summary?: string;
  target_files?: string[];
  artifact_platforms?: string[];
  artifact_platforms_set?: boolean;
  artifacts?: GoalReviewArtifactOut[];
  steps?: GoalReviewStep[];
  assertions?: ChatGoalAssertion[];
  expires_at?: string;
  authorization?: string;
  run_authorization_seconds?: number;
  budget_policy?: TaskBudgetPolicy;
  deadline_seconds?: number;
  agent?: string;
  model?: string;
  model_ref?: string;
  isolation?: string;
  verifier_digest?: string;
  profile_ref?: string;
  workspace_ref?: string;
  verifier_ref?: string;
  config_revision?: string;
}

export interface GoalReviewArtifactOut {
  platform: string;
  label: string;
  status: 'ready_to_build' | 'pending_freeze' | 'missing';
  input_basis: string;
  preset_digest?: string;
  toolchain_identity?: string;
  template_digest?: string;
  responsibility?: string;
  detail?: string;
}

export interface GoalsPreviewOut extends UIBaseOut {
  review?: GoalReviewOut;
  draft: GoalStartDraft;
  dimensions?: BoardDimensions;
  workspace?: WorkspaceIdentityOut;
  suggestion?: SuiteSuggestion;
  resources?: ResourceSuggestions;
  manual_options: GoalsPreviewManualOption[];
  execution?: GoalsPreviewExecutionOut;
  scope?: GoalsPreviewScope;
  /** B16 T62：客服套件已授权时的实时资料来源摘要；绝不回退演示 */
  presales_materials?: PresalesMaterialsOut;
  /** B16 T62：预览传入结构化顾客条件时返回经校验条件与缺项 */
  presales_demand?: PresalesDemandOut;
  notes?: string[];
}

export interface ChatBoundaryStatus {
  level: string;
  os_sandbox_verified: boolean;
  os_sandbox_backend?: string;
  cli_tool_boundary: string;
  protocol_perm_rejected: boolean;
  empty_work_dir: boolean;
  risk_summary?: string;
  recommend_independent?: boolean;
}

export interface ChatEntryDetail {
  kind: 'boundary' | 'model' | string;
  level?: 'info' | 'warning' | 'danger' | string;
  title: string;
  summary: string;
  body: string;
  requested_model?: string;
  served_model?: string;
  boundary?: ChatBoundaryStatus;
}

export type ChatPlanningAction = 'draft' | 'repair' | 'retest';

export interface ChatEntry {
  created_at?: string;
  seq: number;
  kind: 'user' | 'assistant' | 'status' | 'error' | 'detail' | string;
  text: string;
  planning_action?: ChatPlanningAction;
  detail?: ChatEntryDetail;
}

export interface BudgetQuote {
  model: string;
  currency: string;
  reason: string;
  approval_id: string;
  input_tokens: number;
  output_tokens: number;
  amount: number;
  limit: number;
  known: boolean;
  needs_confirmation: boolean;
}

export interface ChatActivityAction {
  step?: number;
  op?: string;
  target?: string;
  outcome?: string;
}

export interface ChatActivity {
  phase: string;
  agent_ref?: string;
  agent_name?: string;
  step?: number;
  max_steps?: number;
  elapsed_ms: number;
  since_last_event_ms?: number;
  response_bytes: number;
  thinking_bytes?: number;
  tool_op?: string;
  tool_target?: string;
  last_action?: ChatActivityAction;
}

export type ChatGoalAssertionKind =
  | 'file_contains'
  | 'file_not_contains'
  | 'json_equals'
  | 'file_refs'
  | 'js_export_equals';

export interface ChatGoalAssertion {
  kind: ChatGoalAssertionKind | string;
  name?: string;
  path: string;
  text?: string;
  json_path?: string[];
  value?: unknown;
}

export interface ChatGoalOffer {
  retest_selection_id?: string;
  source_goal_id?: string;
  source_goal_revision?: number;
  presales?: PresalesDemandArgs;
  offer_id: string;
  command_id: string;
  conversation_ref?: string;
  agent_ref?: string;
  draft: GoalStartDraft;
  steps?: string[];
  dimensions?: BoardDimensions;
  assertions?: ChatGoalAssertion[];
}

export interface ChatDraftAnswer {
  question_id: string;
  question_revision: number;
  option_ids?: string[];
  text?: string;
  cancel?: boolean;
}

export interface ChatSendArgs {
  conversation_ref: string;
  agent_ref: string;
  command_id: string;
  text: string;
  expected_backend_instance_id?: string;
  budget_approval?: string;
  goal_route_ref?: string;
  route_window_id?: string;
  supports_data_display?: true;
  supports_draft_question?: boolean;
  draft_answer?: ChatDraftAnswer;
  goal_id?: string;
  plan_in_goal?: boolean;
  propose_goal?: boolean;
  planning_action?: ChatPlanningAction;
  retest_selection_id?: string;
  expected_goal_revision?: number;
}

export interface ChatGetArgs {
  conversation_ref: string;
  supports_draft_question?: boolean;
  goal_id?: string;
}

export interface ChatCancelArgs {
  conversation_ref: string;
  command_id: string;
  expected_backend_instance_id?: string;
  supports_draft_question?: boolean;
  goal_id?: string;
}

export interface ChatOut extends UIBaseOut {
  profession?: import('../professions/protocol').ProfessionVersion;
  goal_route_ref?: string;
  conversation_ref?: string;
  agent_ref?: string;
  stage?: string;
  last_command_id?: string;
  work_offer_id?: string;
  entries?: ChatEntry[];
  error?: string;
  budget?: BudgetQuote;
  activity?: ChatActivity;
  usage?: ChatUsage;
  goal_offer?: ChatGoalOffer | null;
  draft_question?: BoardQuestion | null;
}

export interface TaskSummaryOut {
  task_id: string;
  revision: number;
  stage: string;
  goal: string;
  attempts: number;
  profile_ref: string;
  updated_at: string;
}

export interface TasksListOut extends UIBaseOut {
  tasks: TaskSummaryOut[];
  next_cursor: string;
  has_more: boolean;
}

export interface TaskSubagentOut {
  goal_id?: string;
  task_id: string;
  parent_run: string;
  grant_epoch: number;
  launch_identity: string;
  root_session: string;
  session_id: string;
  parent_session_id: string;
  depth: number;
  title?: string;
  lifecycle: string;
  stop_reason?: string;
  observable: boolean;
  cancelable: boolean;
  control_mode: string;
  cancel_scope: string;
  inherited_deadline_at?: string;
  inherited_budget_ref?: string;
  cancel_state: string;
  cancel_attempts?: number;
  cancel_requested_at?: string;
  reconcile_state: string;
  container_state?: string;
  reconcile_detail?: string;
  first_seen_at: string;
  updated_at: string;
}

export interface TaskSubagentSummaryOut {
  total: number;
  active: number;
  cancelable: number;
  observed_only: number;
  cancel_requested: number;
  cancel_confirmed: number;
  cancel_failed: number;
  terminated: number;
  unconfirmed: number;
  blocks_redispatch: boolean;
  control_note?: string;
}

export interface TaskPromptRevision {
  version: string;
  sha256: string;
}

export interface TaskRetryExperienceOut {
  status: string;
  refs?: Array<{ evidence_ref: string; revision: number; digest: string }>;
}

export interface TasksRetryArgs {
  command_id: string;
  task_id: string;
  expected_revision: number;
  expected_backend_instance_id: string;
}

export interface RetryWorkspaceOptionsOut extends UIBaseOut {
  workspace?: WorkspaceIdentityOut;
  selected_workspace_ref: string;
  config_revision?: string;
  profiles?: TaskProfileOut[];
  verifiers?: TaskVerifierOut[];
  workspaces: TaskWorkspaceOut[];
  capabilities: TasksCapabilities;
}

export interface TaskRunOut {
  run: string;
  attempt: number;
  grant_epoch: number;
  command: string;
  dispatch_id?: string;
  dispatch_status?: string;
  container: string;
  profile_ref: string;
  started_at: string;
  retry_experience?: TaskRetryExperienceOut;
  prior_delegations_reported?: boolean;
  subagents?: TaskSubagentOut[];
  subagent_summary?: TaskSubagentSummaryOut;
  coding_prompts?: {
    'coding-plan': TaskPromptRevision;
    'coding-execute': TaskPromptRevision;
  };
}

export type TaskPermissionOptionItem = string | { id: string; label?: string };

export interface TaskPermissionOut {
  permission_ref: string;
  run: string;
  grant_epoch?: number;
  argv?: string[];
  purpose?: string;
  options?: TaskPermissionOptionItem[];
  at?: string;
}

export interface TaskArtifactOut {
  ref: string;
  kind?: string;
  title?: string;
  candidate_id?: string;
  run?: string;
  baseline?: string;
  size?: number;
  digest?: string;
  baseline_digest?: string;
  tree_digest?: string;
  patch_digest?: string;
  verifier_digest?: string;
  snapshot_digest?: string;
  summary?: string;
  anchor_event_seq?: number;
  playable_entry_ref?: string;
}

export interface TaskLinkedSubtaskOut {
  id: string;
  title: string;
  status: string;
  duration_ms?: number;
  anchor_event_seq?: number;
  rel_path?: string;
}

export interface TaskVerificationOut {
  verdict: string;
  verifier_digest: string;
  report_ref: string;
  report_digest_matched?: boolean;
  reason: string;
  source?: string;
  machine_passed?: boolean;
  machine_summary?: string;
  human_reviewed?: boolean;
  human_review_status?: string;
}

export interface TaskFailureOut {
  kind: string;
  reason: string;
  run: string;
}

export interface TaskCheckpointOut {
  id: string;
  run: string;
  tree_digest: string;
}

export interface TaskCodingSOPNodeOut {
  id: string;
  kind?: string;
  ref?: string;
  status: string;
  result?: string;
  summary?: string;
  started_at?: string;
  duration_ms?: number;
}

export interface TaskCodingSOPCheckOut {
  kind: string;
  status: string;
  snapshot_digest?: string;
  patch_digest?: string;
  summary?: string;
  findings?: string[];
}

export interface TaskCodingSOPOut {
  release_ref: string;
  goal_id?: string;
  goal_revision?: string;
  status: string;
  summary?: string;
  plan_digest?: string;
  grant_id?: string;
  snapshot_digest?: string;
  patch_digest?: string;
  changed_paths?: string[];
  nodes?: TaskCodingSOPNodeOut[];
  checks?: TaskCodingSOPCheckOut[];
  deliverable: boolean;
  auto_merged: boolean;
}

export interface TaskActivityOut {
  kind: string;
  label: string;
  run?: string;
  grant_epoch?: number;
  phase?: string;
  at: string;
}

export interface TaskDetailOut extends UIBaseOut {
  task_id: string;
  revision: number;
  stage: string;
  goal: string;
  goal_mode: string;
  grant_epoch: number;
  attempts: number;
  profile_ref: string;
  model: string;
  workspace_ref: string;
  workspace_label: string;
  verifier_ref: string;
  verifier_digest?: string;
  profile_digest?: string;
  created_at: string;
  updated_at: string;
  runs: TaskRunOut[];
  subagents?: TaskSubagentOut[];
  subagent_summary?: TaskSubagentSummaryOut;
  pending: TaskPermissionOut[];
  subtasks?: TaskLinkedSubtaskOut[];
  artifacts: TaskArtifactOut[];
  verification?: TaskVerificationOut;
  coding_sop?: TaskCodingSOPOut;
  failure?: TaskFailureOut;
  checkpoint?: TaskCheckpointOut;
  steer?: TaskSteerStateOut;
  latest_activity?: TaskActivityOut;
  recovery_context?: TaskRecoveryContextOut;
  capabilities: TasksCapabilities;
}

export interface SuiteBillingBasisOut {
  at: string;
  kind: string;
  feature: string;
  price_revision: string;
  currency: string;
  minor: string;
}

export interface SuiteBillingGetOut extends UIBaseOut {
  goal_id: string;
  invocation_id: string;
  receipt_id: string;
  status: string;
  publisher_id: string;
  suite_id: string;
  suite_revision: number;
  entry: string;
  price_revision: string;
  currency: string;
  original_minor: string;
  net_minor: string;
  revision: number;
  lines: Array<{ at: string; kind: string; reference: string; minor: string; evidence?: string; reason?: string }>;
  basis?: SuiteBillingBasisOut[];
}

export interface TaskRecoveryContextOut {
  goal_id: string;
  goal_revision: string;
  source_run: string;
  run: string;
  grant_epoch: number;
  status: string;
  dispatch_id?: string;
  entries: Array<{
    kind: string;
    ref?: string;
    revision?: string;
    source: string;
    reason: string;
    status: string;
  }>;
}

export interface TaskEventOut {
  command?: string;
  dispatch?: { dispatch_id: string; status: string };
  tool?: { dispatch_id: string; call_id?: string; session_ref: string; status: string };
  seq: number;
  run: string;
  epoch: number;
  kind: string;
  text: string;
  at: string;
}

export interface TasksEventsOut extends UIBaseOut {
  task_id: string;
  events: TaskEventOut[];
  next_seq: number;
  has_more: boolean;
  archived_events?: number;
  archived_before_seq?: number;
  revision: number;
  stage: string;
}

/** 后端对本页产物完成任务、运行、候选、补丁与验收器摘要核对后的确认绑定；不含宿主路径。 */
export interface ArtifactBindingOut {
  task_id: string;
  ref: string;
  kind: string;
  run: string;
  candidate_id: string;
  baseline?: string;
  baseline_digest?: string;
  tree_digest?: string;
  patch_digest: string;
  verifier_digest?: string;
  snapshot_digest?: string;
  content_digest?: string;
  report_verdict?: string;
  current_run: boolean;
  verified: boolean;
}

export interface ArtifactsGetOut extends UIBaseOut {
  task_id: string;
  ref: string;
  offset?: number;
  content?: string;
  data?: string;
  eof?: boolean;
  next_offset?: number;
  kind?: string;
  run?: string;
  candidate_id?: string;
  baseline_digest?: string;
  tree_digest?: string;
  patch_digest?: string;
  verifier_digest?: string;
  snapshot_digest?: string;
  binding?: ArtifactBindingOut;
}

/** 读取产物时由调用方提供的预期绑定；服务端逐页严格核对，错绑、旧运行或摘要不符均拒绝。 */
export interface ArtifactReadBinding {
  expected_run?: string;
  expected_candidate_id?: string;
  expected_patch_digest?: string;
  expected_verifier_digest?: string;
}

// --- B15 / T60 独立副本交付复测与有界只读预览（与 internal/uiprotocol/tasks_delivery.go 精确对齐） ---

export interface TaskDeliveryBindingOut {
  task_id: string;
  run: string;
  candidate_id: string;
  workspace_ref?: string;
  goal_id?: string;
  goal_revision?: string;
  baseline?: string;
  baseline_digest: string;
  tree_digest: string;
  applied_digest?: string;
  patch_digest: string;
  verifier_digest?: string;
  snapshot_digest?: string;
  apply_id?: string;
  copy_kind?: string;
  read_only: boolean;
}

export interface TaskDeliveryCheckOut {
  name: string;
  exit_code: number;
  ok: boolean;
  reason?: string;
  truncated?: boolean;
  skipped?: string;
}

export interface TaskDeliveryRetestOut extends UIBaseOut {
  binding: TaskDeliveryBindingOut;
  changed_paths: string[];
  scope_ok: boolean;
  reused_frozen_copy: boolean;
  source_untouched: boolean;
  verdict: string;
  reason?: string;
  checks_digest?: string;
  report_digest: string;
  checks: TaskDeliveryCheckOut[];
  at: string;
}

export interface TaskDeliveryPreviewFileOut {
  file_ref: string;
  rel_path: string;
  size: number;
  sha256: string;
  changed: boolean;
  in_allowed_scope: boolean;
  binary: boolean;
  media_type: string;
  additions?: number;
  deletions?: number;
  anchor_event_seq?: number;
}

export interface TaskDeliveryPreviewListOut extends UIBaseOut {
  binding: TaskDeliveryBindingOut;
  files: TaskDeliveryPreviewFileOut[];
  total_files: number;
  truncated: boolean;
}

export interface TaskDeliveryPreviewReadOut extends UIBaseOut {
  binding: TaskDeliveryBindingOut;
  file: TaskDeliveryPreviewFileOut;
  data: string;
  unified_diff?: string;
  anchor_event_seq?: number;
  next_offset: number;
  eof: boolean;
}

export interface TaskCandidateArtifactOut {
  status: 'missing' | 'built_waiting_review' | 'invalid' | string;
  status_label: string;
  detail?: string;
  file_name?: string;
  sha256?: string;
  size?: number;
  manifest_digest?: string;
  built_at?: string;
  godot_version?: string;
  toolchain?: string;
  preset?: string;
  report_ref?: string;
}

export interface TaskCandidateDeliveryOut extends UIBaseOut {
  binding: TaskDeliveryBindingOut;
  source_available: boolean;
  android: TaskCandidateArtifactOut;
  web: TaskCandidateArtifactOut;
}

// --- B14 / T58 受控动作协议类型（与 internal/uiprotocol/interaction.go 精确对齐） ---

export type InteractionScope = 'observe' | 'screenshot' | 'interact';
export type InteractionAction = 'read' | 'screenshot' | 'click' | 'input' | 'navigate' | 'verify';
export type InteractionTargetKind = 'site' | 'window';
export type InteractionEvidenceEncoding = 'utf-8' | 'base64';
export type InteractionDeliveryMode = 'coding_preview' | 'presales_practice';
export type InteractionDeliveryVerificationStatus =
  | 'not_verified'
  | 'pending_approval'
  | 'running'
  | 'verified'
  | 'mismatch'
  | 'failed'
  | 'blocked'
  | 'needs_reconcile'
  | 'stale';

export interface InteractionDeliveryVerifyRequest {
  mode: InteractionDeliveryMode;
  delivery_id?: string;
  delivery_version?: number;
  preview_path?: string;
}

export interface InteractionDeliveryBinding {
  mode: InteractionDeliveryMode | string;
  delivery_id: string;
  delivery_version: number;
  delivery_kind: string;
  suite_id?: string;
  suite_revision?: string;
  goal_id: string;
  workspace_id: string;
  task_id?: string;
  source_run_id?: string;
  candidate_id?: string;
  apply_id?: string;
  content_digest: string;
  patch_digest?: string;
  verifier_digest?: string;
  preview_digest?: string;
  preview_path?: string;
  preview_url?: string;
  source_revision?: string;
  store?: string;
  practice_window?: boolean;
  summary?: string;
}

export interface InteractionDeliveryVerification {
  delivery_id: string;
  delivery_version: number;
  delivery_kind: string;
  delivery_status: string;
  delivery_summary?: string;
  suite_id?: string;
  task_id?: string;
  source_run_id?: string;
  candidate_id?: string;
  patch_digest?: string;
  store?: string;
  is_latest: boolean;

  mode?: InteractionDeliveryMode | string;
  verification_status: InteractionDeliveryVerificationStatus | string;
  effect_status?: string;
  mismatch?: boolean;
  mismatch_reason?: string;
  summary?: string;
  latest_proposal_id?: string;
  latest_proposal_status?: string;
  latest_receipt_id?: string;
  latest_receipt_status?: string;
  evidence_ids?: string[];
  checked_at?: string;
  preserves_suite_history: boolean;
  suite_call_count_delta: number;
}

export interface InteractionCommandMeta {
  command_id: string;
  expected_backend_instance_id: string;
  expected_workspace_id?: string;
  goal_id: string;
}

export interface InteractionCaller {
  role: string;
  subject: string;
  client_id?: string;
}

export interface InteractionDriverStatus {
  id: string;
  kind: string;
  version: string;
  instance_id: string;
  title?: string;
  summary?: string;
  actions: string[];
  scopes: string[];
  enabled: boolean;
  available: boolean;
}

export interface InteractionCapabilities {
  available: boolean;
  execution_available: boolean;
  driver_count: number;
  enabled_count: number;
  drivers: InteractionDriverStatus[];
  supported_scopes: string[];
  supported_actions: string[];
  reason?: string;
}

export interface InteractionObservationRef {
  observation_id?: string;
  revision?: string;
  digest?: string;
  observed_at?: string;
}

export interface InteractionTargetRef {
  kind: InteractionTargetKind | string;
  context_id?: string;
  site_origin?: string;
  url?: string;
  app_id?: string;
  process_id?: number;
  window_id?: string;
  window_title?: string;
  observation_ref?: InteractionObservationRef;
}

export interface InteractionTargetScopeRule {
  kind: InteractionTargetKind | string;
  site_origin?: string;
  path_prefix?: string;
  app_id?: string;
  process_id?: number;
  window_id?: string;
  window_title_prefix?: string;
  /** 仅用于窗口授权规则：显式标记该已绑定窗口获准作为客服草稿练习窗口。 */
  practice_window?: boolean;
}

export interface InteractionControlRef {
  control_id?: string;
  role?: string;
  locator?: string;
  label?: string;
  sensitive?: boolean;
}

export interface InteractionRegion {
  x: number;
  y: number;
  width: number;
  height: number;
}

export interface InteractionActionParams {
  text?: string;
  sensitive?: boolean;
  clear_first?: boolean;
  url?: string;
  attribute?: string;
  region?: InteractionRegion;
  full_screen?: boolean;
  max_bytes?: number;
  timeout_ms?: number;
}

export interface InteractionOutcomeAssertion {
  id?: string;
  kind: string;
  control_id?: string;
  expected_value: string;
}

export interface InteractionExpectedOutcome {
  summary: string;
  assertions?: InteractionOutcomeAssertion[];
}

export interface InteractionAssertionResult {
  id?: string;
  kind: string;
  control_id?: string;
  passed: boolean;
  summary?: string;
  actual_hash?: string;
  evaluated_at: string;
}

export interface InteractionImpactPreview {
  title: string;
  summary: string;
  target_label: string;
  control_label?: string;
  action_summary: string;
  input_preview?: string;
  side_effect_level: string;
  irreversible_note: string;
}

export interface InteractionGrant {
  grant_id: string;
  goal_id: string;
  goal_revision: number;
  subject: string;
  driver_id: string;
  driver_version?: string;
  scopes: string[];
  allowed_targets: InteractionTargetScopeRule[];
  status: string;
  granted_by: InteractionCaller;
  created_at: string;
  expires_at: string;
  revoked_at?: string;
  revoked_by?: InteractionCaller;
  revoked_reason?: string;
}

export interface InteractionProposal {
  proposal_id: string;
  goal_id: string;
  goal_revision: number;
  subject: string;
  run_id: string;
  step_id: string;
  driver_id: string;
  driver_version: string;
  driver_instance_id: string;
  target: InteractionTargetRef;
  control?: InteractionControlRef;
  action: string;
  required_scope: string;
  normalized_params: InteractionActionParams;
  params_digest: string;
  params_summary: string;
  impact_preview: InteractionImpactPreview;
  expected: InteractionExpectedOutcome;
  delivery?: InteractionDeliveryBinding;
  presentation_digest: string;
  status: string;
  proposed_by: InteractionCaller;
  created_at: string;
  expires_at: string;
  decided_at?: string;
}

export interface InteractionApprovalReceipt {
  approval_id: string;
  proposal_id: string;
  goal_id: string;
  goal_revision: number;
  subject: string;
  grant_id?: string;
  decision: string;
  presentation_digest: string;
  delivery?: InteractionDeliveryBinding;
  allowed_scope: string;
  reason?: string;
  decided_by: InteractionCaller;
  decided_at: string;
  claim_id?: string;
  claimed_at?: string;
}

export interface InteractionEvidenceRef {
  evidence_id: string;
  goal_id: string;
  proposal_id?: string;
  receipt_id?: string;
  kind: string;
  media_type: string;
  byte_size: number;
  sha256: string;
  summary: string;
  observation_ref?: InteractionObservationRef;
  captured_at: string;
}

export interface InteractionReconciliationRecord {
  reconcile_id: string;
  receipt_id: string;
  goal_id: string;
  checked_by: InteractionCaller;
  checked_at: string;
  effect_status: string;
  summary: string;
  evidence?: InteractionEvidenceRef;
  assertions?: InteractionAssertionResult[];
  rollback_promised: boolean;
}

export interface InteractionReceipt {
  receipt_id: string;
  proposal_id: string;
  approval_id?: string;
  claim_id?: string;
  driver_receipt_id?: string;
  goal_id: string;
  goal_revision: number;
  subject: string;
  run_id: string;
  step_id: string;
  driver_id: string;
  driver_version: string;
  driver_instance_id: string;
  action: string;
  required_scope: string;
  params_digest: string;
  params_summary: string;
  delivery?: InteractionDeliveryBinding;
  status: string;
  effect_status: string;
  stop_state: string;
  stop_reason?: string;
  needs_reconcile: boolean;
  rollback_promised: boolean;
  summary: string;
  error_code?: string;
  error_message?: string;
  before_evidence?: InteractionEvidenceRef[];
  after_evidence?: InteractionEvidenceRef[];
  assertions?: InteractionAssertionResult[];
  reconciliations?: InteractionReconciliationRecord[];
  approval_to_dispatch_ms: number;
  duplicate_receipt_hits: number;
  started_at: string;
  finished_at?: string;
}

export interface InteractionAuditEvent {
  event_id: string;
  goal_id: string;
  proposal_id?: string;
  receipt_id?: string;
  grant_id?: string;
  kind: string;
  actor_role: string;
  actor_id: string;
  client_id?: string;
  action?: string;
  status?: string;
  summary: string;
  created_at: string;
}

export interface InteractionStopResult {
  goal_id: string;
  proposal_id?: string;
  stop_state: string;
  canceled_proposals?: string[];
  stopped_claims?: string[];
  pending_stop_claims?: string[];
  reason?: string;
}

export interface InteractionGetOut extends UIBaseOut {
  workspace?: WorkspaceIdentityOut;
  subject: string;
  capabilities: InteractionCapabilities;
  goal_id?: string;
  goal_revision?: number;
  goal_status?: string;
  drivers: InteractionDriverStatus[];
  bound_targets?: InteractionTargetRef[];
  grants?: InteractionGrant[];
  proposals?: InteractionProposal[];
  receipts?: InteractionReceipt[];
  audit_events?: InteractionAuditEvent[];
  delivery_verifications?: InteractionDeliveryVerification[];
}

export interface InteractionGrantOut extends UIBaseOut {
  command_id: string;
  replayed: boolean;
  grant: InteractionGrant;
}

export interface InteractionProposeOut extends UIBaseOut {
  command_id: string;
  replayed: boolean;
  proposal: InteractionProposal;
}

export interface InteractionDecisionOut extends UIBaseOut {
  command_id: string;
  replayed: boolean;
  approval: InteractionApprovalReceipt;
  dispatched?: boolean;
}

export interface InteractionStopOut extends UIBaseOut {
  command_id: string;
  replayed: boolean;
  stop: InteractionStopResult;
}

export interface InteractionReconcileOut extends UIBaseOut {
  command_id: string;
  replayed: boolean;
  receipt: InteractionReceipt;
}

export interface InteractionEvidenceOut extends UIBaseOut {
  evidence: InteractionEvidenceRef;
  encoding: InteractionEvidenceEncoding | string;
  text?: string;
  content_base64?: string;
  safe_controls?: InteractionControlRef[];
}

// --- B16 T61：单店客服资料管理与实时查询受限协议类型（与 internal/uiprotocol/presales.go 精确对齐）---

export type PresalesMode = 'formal' | 'demo' | 'none' | string;

export type PresalesProblemCode =
  | 'not_configured'
  | 'revoked'
  | 'expired'
  | 'corrupted'
  | 'unavailable'
  | string;

export type PresalesRootKind =
  | 'configured'
  | 'project'
  | 'project_read'
  | 'workspace'
  | 'read_root'
  | string;

export interface PresalesCapabilities {
  available: boolean;
  writable: boolean;
  mode: PresalesMode;
  formal_imported: boolean;
  synthetic: boolean;
  root_count: number;
  store?: string;
  team?: string;
  revision?: number;
  problem_code?: PresalesProblemCode;
  reason?: string;
}

export interface PresalesMaterialsOut {
  kind: 'demo' | 'none' | 'formal' | string;
  kind_label: string;
  source?: string;
  revision?: string;
  synthetic: boolean;
  formal_imported: boolean;
  store?: string;
  team?: string;
  brands?: string[];
  source_digest?: string;
  currency?: string;
  collected_at?: string;
  expires_at?: string;
  gaps?: string[];
}

export interface PresalesStoreCandidateDir {
  sub_dir: string;
  has_catalog: boolean;
}

export interface PresalesStoreRootOut {
  root_ref: string;
  label: string;
  kind: PresalesRootKind;
  candidates?: PresalesStoreCandidateDir[];
}

export interface PresalesStoreVersionOut {
  store: string;
  revision: number;
  source: string;
  source_digest: string;
  team: string;
  brands: string[];
  collected_at: string;
  expires_at: string;
  currency: string;
  active: boolean;
  expired: boolean;
}

export interface PresalesPreflightReportOut {
  schema: number;
  subject: string;
  workspace_id: string;
  store: string;
  team: string;
  brands: string[];
  revision: number;
  source: string;
  source_digest: string;
  preflight_digest: string;
  collected_at: string;
  expires_at: string;
  currency: string;
  product_count: number;
  guide_count: number;
  unknown_price: number;
  unknown_stock: number;
  out_of_stock: number;
  off_sale: number;
  duplicate_skus?: string[];
  missing_guides?: string[];
  mixed_currency?: string[];
  warnings?: string[];
  bytes: number;
  expired: boolean;
  already_exists: boolean;
  conflict: boolean;
}

export interface PresalesStatusArgs {
  expected_backend_instance_id?: string;
}

export interface PresalesStatusOut extends UIBaseOut {
  workspace: WorkspaceIdentityOut;
  subject: string;
  channel: string;
  suite_authorized: boolean;
  writable: boolean;
  mode: PresalesMode;
  available: boolean;
  formal_imported: boolean;
  synthetic: boolean;
  active_store?: string;
  active_team?: string;
  current?: PresalesStoreVersionOut | null;
  published_stores?: PresalesStoreVersionOut[];
  materials: PresalesMaterialsOut;
  roots: PresalesStoreRootOut[];
  problem_code?: PresalesProblemCode;
  problem_reason?: string;
  unresolved?: string[];
}

export interface PresalesCurrentArgs {
  expected_backend_instance_id?: string;
  store?: string;
  team?: string;
}

export interface PresalesCurrentOut extends UIBaseOut {
  workspace: WorkspaceIdentityOut;
  subject: string;
  version: PresalesStoreVersionOut;
  materials: PresalesMaterialsOut;
}

export interface PresalesPreflightArgs {
  inspect_candidate?: boolean;
  expected_backend_instance_id: string;
  expected_workspace_id?: string;
  expected_subject?: string;
  root_ref: string;
  sub_dir: string;
  store: string;
  team: string;
  brands: string[];
  revision?: number;
}

export interface PresalesPreflightOut extends UIBaseOut {
  workspace: WorkspaceIdentityOut;
  subject: string;
  channel: string;
  root_ref: string;
  sub_dir: string;
  preflight: PresalesPreflightReportOut;
}

export interface PresalesPublishArgs {
  command_id: string;
  expected_backend_instance_id: string;
  expected_workspace_id: string;
  expected_subject: string;
  confirmed: boolean;
  root_ref: string;
  sub_dir: string;
  store: string;
  team: string;
  brands: string[];
  revision: number;
  source_digest: string;
  preflight_digest: string;
}

export interface PresalesPublishOut extends UIBaseOut {
  command_id: string;
  replayed: boolean;
  workspace: WorkspaceIdentityOut;
  subject: string;
  channel: string;
  root_ref: string;
  sub_dir: string;
  version: PresalesStoreVersionOut;
  materials: PresalesMaterialsOut;
}

export interface PresalesRevokeArgs {
  command_id: string;
  expected_backend_instance_id: string;
  expected_workspace_id: string;
  expected_subject: string;
  confirmed: boolean;
  store: string;
  team: string;
  expected_revision: number;
  expected_source_digest: string;
  revoke_store_wide?: boolean;
}

export interface PresalesRevokeOut extends UIBaseOut {
  command_id: string;
  replayed: boolean;
  workspace: WorkspaceIdentityOut;
  subject: string;
  channel: string;
  store: string;
  team: string;
  revoked_revision: number;
  source_digest: string;
  revoke_store_wide?: boolean;
  revoked: boolean;
  active_affected: boolean;
}

export interface PresalesSelectArgs {
  command_id: string;
  expected_backend_instance_id: string;
  expected_workspace_id: string;
  expected_subject: string;
  confirmed: boolean;
  mode: PresalesMode;
  store?: string;
  team?: string;
  expected_revision?: number;
  expected_source_digest?: string;
  allow_synthetic_demo?: boolean;
}

export interface PresalesSelectOut extends UIBaseOut {
  command_id: string;
  replayed: boolean;
  workspace: WorkspaceIdentityOut;
  subject: string;
  channel: string;
  mode: PresalesMode;
  available: boolean;
  synthetic: boolean;
  version?: PresalesStoreVersionOut | null;
  materials: PresalesMaterialsOut;
}

// --- B16 T62：客服按顾客条件生成可复核草稿（与 internal/uiprotocol/presales_workflow.go 精确对齐）---

/** 结构化顾客条件；Operation 仅允许留空或 "recommend"，宿主对 send/order/after_sales 零查货拒绝。 */
export interface PresalesFitDemand {
  styles?: string[];
  chest_cm?: number;
  waist_cm?: number;
  primary_color?: string;
  fallback_colors?: string[];
  quantity?: number;
  each_style_quantity?: number;
  asked_size?: string;
}

export interface PresalesDemandArgs {
  interpret_objective?: boolean;
  fit?: PresalesFitDemand;
  operation?: '' | 'recommend' | string;
  requested_store?: string;
  currency?: string;
  /** 单件最高预算（整数分），30000 = 300 元，30001 = 300.01 元；与 budget_text 同传时必须一致。 */
  budget_fen?: number;
  budget_text?: string;
  limit?: number;
  occasion?: string;
  preferences?: string[];
  constraints?: string[];
  explanation?: string;
  ask_preferences?: boolean;
  ask_constraints?: boolean;
  expected_source_revision?: string;
  expected_source_digest?: string;
}

/** 经后端校验并归并后的顾客条件投影（不含凭据或未授权店铺信息）。 */
export interface PresalesDemandOut {
  fit?: PresalesFitDemand;
  operation?: string;
  requested_store?: string;
  currency?: string;
  budget_fen?: number;
  limit?: number;
  occasion?: string;
  preferences?: string[];
  constraints?: string[];
  explanation?: string;
  source?: string;
  missing?: string[];
}

export interface PresalesConflictOut {
  kind: string;
  sku?: string;
  receipt?: string;
  detail: string;
}

/** 待审草稿实时复核结果；变价、缺货、过期、版本漂移、跨店或撤权时 withdrawn=true 且 valid=false。 */
export interface PresalesDeliveryCheckOut {
  goal_id: string;
  delivery_id: string;
  delivery_version: number;
  valid: boolean;
  withdrawn: boolean;
  reason?: string;
  summary?: string;
  current_revision?: string;
  prior_revision?: string;
  conflicts?: PresalesConflictOut[];
  revision?: number;
}

// --- 客服套件启动/重开的结构化结果（与 internal/uiprotocol/goals_start.go 对齐；供 goalStart 与 T62 共用）---

/** 客服套件当前可用于审核的资料来源、修订与真实缺口；演示资料恒标 synthetic，绝不冒充正式店铺事实。 */
export interface GoalsStartMaterialsOut {
  kind: 'demo' | 'none' | 'formal' | string;
  kind_label: string;
  source?: string;
  revision?: string;
  synthetic: boolean;
  formal_imported: boolean;
  store?: string;
  team?: string;
  brands?: string[];
  source_digest?: string;
  currency?: string;
  collected_at?: string;
  expires_at?: string;
  gaps?: string[];
}

export interface PresalesFitQuery {
  id: string;
  purpose: string;
  revision: string;
  as_of: string;
  observations: {
    style: string;
    color?: string;
    size?: string;
    sku?: string;
    receipt?: string;
    guide?: string;
    guide_revision?: string;
    band?: { chest: number[]; waist: number[] };
    state: string;
  }[];
}

export interface GoalsStartPresalesOut {
  fit_queries?: PresalesFitQuery[];
  status: 'draft' | 'ask_user' | 'needs_materials' | 'no_match' | string;
  status_label: string;
  summary: string;
  result_id?: string;
  run_id?: string;
  replayed: boolean;
  review_required: boolean;
  sent: boolean;
  reason?: string;
  source_revision?: string;
  source_digest?: string;
  demand?: PresalesDemandOut;
  pending_question?: BoardQuestion;
  delivery?: BoardDelivery;
  delivery_check?: PresalesDeliveryCheckOut;
  evidence?: BoardEvidenceItem[];
  pending_checks?: string[];
  conflicts?: PresalesConflictOut[];
  materials: GoalsStartMaterialsOut;
  gaps?: string[];
  next_actions?: string[];
}

export interface GoalConversationBinding {
  expected_workspace_id: string;
  expected_backend_instance_id: string;
  goal_id: string;
  agent_ref: string;
}

export interface GoalConversationSendArgs extends GoalConversationBinding {
  goal_revision: number;
  command_id: string;
  text: string;
  budget_approval?: string;
  context_command_ids?: string[];
  topic_id?: string;
  topic_title?: string;
  target_agent_ref?: string;
  pin_context_refs?: string[];
  exclude_context_refs?: string[];
}

export interface GoalConversationExcludedSource {
  kind: string;
  source: string;
  ref: string;
  reason: string;
}

export interface GoalConversationCrossTopicRef {
  target_topic_id: string;
  target_topic_title: string;
  target_turn_seq?: number;
  isolated_from_current_topic: boolean;
}

export interface GoalConversationCompressedCard {
  task_id: string;
  run_id: string;
  bot_ref: string;
  bot_name?: string;
  status: string;
  duration_ms?: number;
  command_count?: number;
  summary: string;
  anchor_event_seq?: number;
  artifact_count?: number;
  changed_file_count?: number;
}

export interface GoalConversationTurn {
  input_at?: string;
  reply_at?: string;
  sequence: number;
  command_id: string;
  status: 'pending' | 'completed' | 'failed' | 'unconfirmed';
  goal_revision: number;
  input?: string;
  reply?: string;
  goal_offer?: ChatGoalOffer | null;
  context_sources?: { kind: string; source: string; ref: string; revision: number; reason: string }[];
  excluded_sources?: GoalConversationExcludedSource[];
  run?: { run_id: string; guest_boot_id?: string; model_calls: number; boundary_verified: boolean; stop_confirmed: boolean };
  topic_id?: string;
  topic_title?: string;
  sender_kind?: 'user' | 'bot' | string;
  from_agent_ref?: string;
  to_agent_ref?: string;
  cross_topic_ref?: GoalConversationCrossTopicRef | null;
  compressed_card?: GoalConversationCompressedCard | null;
}

export interface GoalConversationOut {
  instance_id: string;
  workspace_id: string;
  goal_id: string;
  agent_ref: string;
  turns: GoalConversationTurn[];
  budget?: BudgetQuote;
}

export type L4LaneId = 'pending_decision' | 'running' | 'playable_review' | 'backlog';

export interface L4OverviewArgs {
  expected_backend_instance_id: string;
  expected_workspace_id?: string;
  window_hours?: number;
}

export interface L4LaneGoalCard {
  project_id: string;
  project_label: string;
  project_icon?: string;
  goal_id: string;
  goal_title: string;
  goal_revision: number;
  lane: L4LaneId | string;
  stage_label: string;
  progress_pct: number;
  acceptance_done?: number;
  acceptance_all?: number;
  pending_badge?: string;
  lead_bot_ref?: string;
  lead_bot_name?: string;
  active_task_id?: string;
  active_run_id?: string;
  updated_at?: string;
}

export interface L4SwimlaneOut {
  lane: L4LaneId | string;
  title: string;
  cards: L4LaneGoalCard[];
}

export interface L4BotSummaryOut {
  agent_ref: string;
  role: string;
  name: string;
  layer: string;
  state: string;
  status_label: string;
  project_id?: string;
  goal_id?: string;
  task_id?: string;
  run_id?: string;
  isolated?: boolean;
  progress_label?: string;
}

export interface L4UsageSummaryOut {
  window_hours: number;
  window_label: string;
  total_tokens: number;
  tool_calls: number;
}

export interface L4FeedbackBucketOut {
  layer?: string;
  handlings: number;
  self_resolved: number;
  self_resolution_rate?: number | null;
  escalated: number;
  direct_resolved: number;
  direct_resolution_rate?: number | null;
  final_resolved: number;
  final_resolution_rate?: number | null;
  confusion_mean?: number | null;
  confusion_valid: number;
  confusion_applicable: number;
}

export interface L4FeedbackDailyOut {
  date: string;
  handlings: number;
  self_resolved: number;
  self_resolution_rate?: number | null;
  confusion_mean?: number | null;
  confusion_valid: number;
  confusion_applicable: number;
  by_layer?: Record<string, L4FeedbackBucketOut>;
}

export interface L4FeedbackMetricsOut {
  source_status: 'ok' | 'empty' | 'unavailable' | string;
  note?: string;
  source_binding?: string;
  handlings: number;
  self_resolved: number;
  self_resolution_rate?: number | null;
  escalated: number;
  direct_resolved: number;
  direct_resolution_rate?: number | null;
  final_resolved: number;
  final_resolution_rate?: number | null;
  confusion_mean?: number | null;
  confusion_valid: number;
  confusion_applicable: number;
  by_layer: Record<string, L4FeedbackBucketOut>;
  daily: L4FeedbackDailyOut[];
}

export interface L4OverviewOut extends UIBaseOut {
  observed_at: string;
  lanes: L4SwimlaneOut[];
  active_bots: L4BotSummaryOut[];
  usage_summary: L4UsageSummaryOut;
  feedback_metrics?: L4FeedbackMetricsOut;
}

export interface GoalRouteOption {
  id: string;
  label: string;
  description?: string;
}

export interface GoalsRouteArgs {
  expected_backend_instance_id: string;
  expected_workspace_id: string;
  command_id: string;
  text: string;
  agent_ref: string;
  route_window_id: string;
  goal_id?: string;
  goal_revision?: number;
  question_id?: string;
  option_id?: string;
  answer_text?: string;
}

export interface GoalsRouteOut extends UIBaseOut {
  workspace_id: string;
  command_id: string;
  action: 'new' | 'existing' | 'ask_user' | string;
  goal_id?: string;
  goal_revision?: number;
  goal_route_ref?: string;
  question_id?: string;
  prompt?: string;
  options?: GoalRouteOption[];
}

export interface ExperienceItemOut {
  id: string;
  workspace_id: string;
  source_task_id: string;
  source_goal_id: string;
  title: string;
  summary: string;
  applicability: string[];
  exclusions: string[];
  scope: 'private' | string;
  shared: boolean;
  status: 'candidate' | 'authorized' | 'revoked' | string;
  authorized_goal_ids: string[];
  verified_digest: string;
  created_at: string;
  updated_at: string;
  active_for_goal: boolean;
}

export interface ExperienceListOut extends UIBaseOut {
  goal_id: string;
  items: ExperienceItemOut[];
}

export interface ExperienceMutationOut extends UIBaseOut {
  experience: ExperienceItemOut;
  replayed: boolean;
}
