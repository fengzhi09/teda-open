/**
 * B16 T61 客服单店资料管理独立前端模块公开出口。
 *
 * 与 T62（客服目标需求追问、推荐草稿与交付评分视图）的清晰边界：
 * - T61 仅负责工作区级「单店商品与话术资料」的实时状态查询、重检、受控目录预检、
 *   明确确认发布、多店/演示切换与撤销授权，完全不依赖已建 Goal；
 * - T62 可在客服目标详情或需求/交付视图中直接复用：
 *   1) `PresalesStoreDialog` + `usePresalesController`：唤起单店资料管理弹窗并在换版/撤权时
 *      通过 `onMaterialsMutated` 立即刷新目标草稿与依据；
 *   2) `PresalesStoreWorkspace`：若 T62 需要内嵌独立页签或整页视图，可直接挂载该无壳组件；
 *   3) `classifyPresalesStatus` / `inspectPresalesAvailability`：共享一致的状态分类文案与不可用不回退演示语义。
 */

export {
  PresalesInspectorSection,
  type PresalesInspectorSectionProps,
} from './PresalesInspectorSection';
export {
  PresalesStoreDialog,
  type PresalesStoreDialogProps,
} from './PresalesStoreDialog';
export {
  PresalesStoreWorkspace,
  type PresalesStoreWorkspaceProps,
  type PresalesWorkspaceTab,
} from './PresalesStoreWorkspace';
export {
  usePresalesController,
  type PresalesConfirmMode,
  type PresalesController,
  type PresalesCurrentCheckState,
  type PresalesMutationEvent,
  type UsePresalesControllerOptions,
} from './usePresalesController';
export {
  commitPresalesPublish,
  commitPresalesRevoke,
  commitPresalesSelect,
  fetchPresalesCurrent,
  fetchPresalesStatus,
  runPresalesPreflight,
} from './presalesApi';
export {
  EMPTY_PREFLIGHT_FORM,
  FUNC_PRESALES_CURRENT,
  FUNC_PRESALES_PREFLIGHT,
  FUNC_PRESALES_PUBLISH,
  FUNC_PRESALES_REVOKE,
  FUNC_PRESALES_SELECT,
  FUNC_PRESALES_STATUS,
  buildPreflightRecommendationImpacts,
  buildPublishSignature,
  classifyPresalesStatus,
  clearPresalesClientMemory,
  evaluatePreflightPublishability,
  formatBytes,
  formatDateTime,
  formatPresalesError,
  inspectPresalesAvailability,
  isPresalesBackendChangedError,
  isPresalesUncertainError,
  normalizeRelativeSubDir,
  rootKindLabel,
  shortDigest,
  toPresalesUserNotice,
  validateRelativeSubDir,
  validateStoreId,
  validateStoreVersionBinding,
  validateTeamToken,
  type BindingCheckResult,
  type BoundStoreTarget,
  type FrozenPreflightState,
  type PendingUncertainPresalesCommand,
  type PreflightFormState,
  type PreflightImpactItem,
  type PresalesAvailability,
  type PresalesBadgeTone,
  type PresalesDisplayKind,
  type PresalesDisplayState,
  type PublishabilityResult,
} from './presalesUtils';
