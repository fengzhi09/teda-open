import type {
  BoardDimensions,
  BoardGoal,
  ChatGoalAssertion,
  ChatGoalAssertionKind,
  ChatGoalOffer,
  ChatOut,
  GoalStartDraft,
  BoardRequiredCheck,
  GoalsPreviewExecutionOut,
  GoalReviewOut,
  GoalReviewRequest,
  PresalesDemandArgs,
  GoalsPreviewOut,
  GoalsStartPresalesOut,
  TaskCombinationOut,
  TaskDetailOut,
  TaskProfileOut,
  TaskRefOut,
  TaskVerifierOut,
  TaskWorkspaceOut,
  UIBaseOut,
  WorkspaceIdentityOut,
} from '../api/types';
import type { TaskBudgetPolicy } from '../taskBudget/types';

export type {
  ChatGoalAssertion,
  ChatGoalAssertionKind,
  ChatGoalOffer,
  TaskCombinationOut,
  TaskRefOut,
};

export interface ChatOutWithOffer extends ChatOut {
  goal_offer?: ChatGoalOffer | null;
}

/** T315：引用原顾问提议时，后台重新核对活提议并返回可确认状态。 */
export interface GoalReviewOfferRef {
  conversation_ref: string;
  command_id: string;
  offer_id: string;
  agent_ref?: string;
}

export interface ReviewedGoalReviewRequest extends GoalReviewRequest {
  offer_ref?: GoalReviewOfferRef;
  confirm_code_change?: boolean;
}

export interface ReviewedGoalReviewOut extends GoalReviewOut {
  can_confirm?: boolean;
  source_status?: string;
}

export interface CanonicalReviewedPreview {
  draft: GoalStartDraft;
  dimensions?: BoardDimensions;
  steps: string[];
  assertions?: ChatGoalAssertion[];
}

export type TaskWorkspaceDetailedOut = TaskWorkspaceOut;

export type TaskVerifierDetailedOut = TaskVerifierOut;

export interface GoalsPreviewExecutionDetailedOut extends GoalsPreviewExecutionOut {
  profiles: TaskProfileOut[];
  workspaces: TaskWorkspaceDetailedOut[];
  verifiers: TaskVerifierDetailedOut[];
  combinations?: TaskCombinationOut[];
}

export interface GoalsPreviewDetailedOut extends GoalsPreviewOut {
  execution?: GoalsPreviewExecutionDetailedOut;
}

export interface GoalsStartArgs {
  command_id: string;
  expected_backend_instance_id: string;
  expected_workspace_id?: string;
  expected_config_revision?: string;
  confirmed: boolean;
  confirmed_plan_digest?: string;
  reviewed_plan?: { digest: string; steps: string[]; expires_at: string; approved: true; authorization: string; preparation?: string; retest_selection_id?: string };

  topic_id?: string;
  topic_title?: string;
  topic_summary?: string;
  goal_id?: string;
  expected_goal_revision?: number;

  draft: GoalStartDraft;
  suite_id: string;
  suite_revision: string;
  dimensions?: BoardDimensions;

  /**
   * 仅编程套件可传入：来源必须是用户已展示并确认的当前目标提议断言。
   * 客服套件绝不传入；只允许声明式断言数据，不接受宿主路径、脚本、argv、运行标记或摘要。
   */
  assertions?: ChatGoalAssertion[];

  profile_ref?: string;
  workspace_ref?: string;
  verifier_ref?: string;
  read_refs?: string[];
  deadline_seconds?: number;
  budget_policy?: TaskBudgetPolicy;
  /** B16 T62：仅客服套件可传入的结构化顾客条件与预期资料修订。 */
  presales?: PresalesDemandArgs;
  lookup_only?: boolean;
}

export type { GoalsStartMaterialsOut, GoalsStartPresalesOut } from '../api/types';

export interface GoalsStartOut extends UIBaseOut {
  command_id: string;
  replayed: boolean;
  workspace?: WorkspaceIdentityOut;
  config_revision?: string;
  topic_id: string;
  topic_created: boolean;
  goal_id: string;
  goal_revision: number;
  goal_spec_revision: number;
  goal_created: boolean;
  suite_id: string;
  suite_revision: string;
  task_id?: string;
  task?: TaskDetailOut;
  presales?: GoalsStartPresalesOut;
  lookup_pending?: boolean;
}

export type GoalStartOwnershipMode = 'existing_goal' | 'existing_topic' | 'new_topic';

export type GoalStartSource =
  | {
      kind: 'offer';
      offer: ChatGoalOffer;
      scopeKey: string;
      topicId?: string;
    }
  | {
      kind: 'goal';
      instruction?: string;
      presalesEntry?: { revision: string; dimensions?: BoardDimensions };
      inputAgent?: string;
      consumeDraft?: () => void;
      goal: BoardGoal;
      topicId: string;
      scopeKey: string;
    }
  | {
      /** B16 T62：未建目标时的直接入口：由用户在任务确认中显式选择归属议题或新建议题后新建客服目标 */
      kind: 'scratch';
      scopeKey: string;
      draft?: GoalStartDraft;
      customerWords?: string;
      inputAgent?: string;
      consumeDraft?: () => void;
    };

export interface GoalStartBinding {
  backendInstanceId: string;
  workspaceId: string;
  configRevision: string;
  scopeKey: string;
  sourceKind: 'offer' | 'goal' | 'scratch';
  offerId?: string;
  goalId?: string;
  goalRevision?: number;
  topicId?: string;
}

export interface PendingUncertainGoalStart {
  sourceKey: string;
  backendInstanceId: string;
  workspaceId: string;
  configRevision: string;
  goalRevision?: number;
  commandId: string;
  signature: string;
  message: string;
  ownershipMode: GoalStartOwnershipMode;
  topicId: string;
  topicTitle: string;
  suiteKey: string;
  profileRef: string;
  workspaceRef: string;
  verifierRef: string;
  readRefs: string[];
  deadlineSeconds?: string;
  requiredChecks?: BoardRequiredCheck[];
  instructionIntent?: string;
}
