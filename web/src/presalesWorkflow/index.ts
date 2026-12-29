/**
 * B16 T62 客服按顾客条件生成可复核草稿的独立前端模块出口。
 *
 * 与 T61（单店资料管理）的边界：T61 负责资料发布/切换/撤权；本模块只消费
 * ui.goals.preview / ui.goals.start / ui.board.apply(answer_question+continue_presales /
 * reopen_goal / verify_delivery) 的真实结果，不另造简化路径，不用演示替换真实。
 */

export { PresalesDemandForm, type PresalesDemandFormProps } from './PresalesDemandForm';
export {
  PresalesConsultationView,
  type PresalesConsultationViewProps,
} from './PresalesConsultationView';
export {
  inspectConsultationOpening,
  inspectConsultationResult,
  safeConsultationTitle,
  usePresalesConsultationController,
  type PresalesConsultationController,
  type PresalesConsultationFrozenCommand,
  type PresalesConsultationOpeningView,
  type PresalesConsultationReadiness,
  type PresalesConsultationRecord,
  type PresalesConsultationResultView,
} from './usePresalesConsultationController';
export { PresalesWorkflowDialog, type PresalesWorkflowDialogProps } from './PresalesWorkflowDialog';
export {
  PresalesWorkflowSection,
  type PresalesWorkflowSectionProps,
} from './PresalesWorkflowSection';
export {
  usePresalesWorkflowController,
  type PendingPresalesCommand,
  type PresalesWorkflowController,
  type PresalesWorkflowMode,
} from './usePresalesWorkflowController';
export {
  answerPresalesAndContinue,
  BOARD_ACTION_ANSWER_QUESTION,
  BOARD_ACTION_REOPEN_GOAL,
  BOARD_ACTION_START_WORK,
  BOARD_ACTION_VERIFY_DELIVERY,
  FUNC_BOARD_APPLY,
  FUNC_GOALS_PREVIEW,
  FUNC_GOALS_START,
  newPresalesCommandId,
  previewPresalesWorkflow,
  reopenPresalesGoal,
  startPresalesWork,
  startPresalesWorkflowGoal,
  verifyPresalesDelivery,
} from './presalesWorkflowApi';
export {
  buildPresalesDemandArgs,
  checkStoreBinding,
  classifyDeliveryCheck,
  demandFormFromDemand,
  derivePresalesNoMatchOutcome,
  describeConflicts,
  describeDemandSource,
  describeMissing,
  describePresalesGoalSummaryStatus,
  describePresalesStatus,
  EMPTY_PRESALES_DEMAND_FORM,
  formatBudgetFen,
  inspectPresalesWorkflowMaterials,
  isPresalesClarifyQuestion,
  isPresalesDeliveryWithdrawn,
  latestActivePresalesDelivery,
  latestPresalesDelivery,
  mergeMaterials,
  parsePresalesBudget,
  PRESALES_CONFLICT_LABELS,
  PRESALES_MISSING_LABELS,
  PRESALES_OCCASIONS,
  PRESALES_SUIT_ID,
  resolveEffectiveDeliveryCheck,
  sanitizePresalesUserText,
  type BudgetParseResult,
  type BuildDemandResult,
  type PresalesDemandFormState,
  type PresalesDeliveryView,
  type PresalesDeliveryViewKind,
  type PresalesGoalSummaryView,
  type PresalesNoMatchOutcome,
  type PresalesWorkflowAvailability,
} from './presalesWorkflowUtils';
