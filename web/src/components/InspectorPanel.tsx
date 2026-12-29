import { InspectorTabs, type InspectorSection } from './InspectorTabs';
import { ModelResponse } from '../modelResponse/ModelResponse';
import { ResourceLinksDisabled } from '../resources/ResourceProvider';
import { FrozenDeliveryFile } from './FrozenDeliveryFile';
import { GoalSuiteBilling } from './GoalSuiteBilling';
import { GoalOptimizationSection, OPTIMIZATION_OPPORTUNITIES, SELECT_OPTIMIZATION } from '../governance/GoalOptimizationSection';
import { hasBoardFunction } from '../agents/useBoardProject';
import { TaskRunEvidence } from './TaskRunEvidence';
import { currentReviewDelivery } from './deliveryReview';
import { presalesDeliveryLabel } from '../presalesWorkflow/presalesWorkflowUtils';
import { DeliveryReviewPanel } from './DeliveryReviewPanel';
import { NativeDialog } from './NativeDialog';
import { type ReactNode, type RefObject, useEffect, useId, useMemo, useRef, useState } from 'react';
import {
  AppstoreOutlined,
  CheckCircleOutlined,
  CloseOutlined,
  ClusterOutlined,
  ExclamationCircleOutlined,
  FileTextOutlined,
  InfoCircleOutlined,
  ReloadOutlined,
  SlidersOutlined,
  SwapOutlined,
  ThunderboltOutlined,
} from '@ant-design/icons';
import {
  buildArtifactReadBinding,
  describeDeliveryUncertainReason,
  isDeliveryLookupNotFound,
  isDeliveryPendingError,
  isDeliveryResultUncertain,
  type TedaWebClient,
} from '../api/client';
import { resolveL3ChatSelection } from '../api/chatL3';
import type {
  ArtifactReadBinding,
  ArtifactsGetOut,
  BoardDelivery,
  BoardGoal,
  BoardQuestion,
  BoardTaskApprovalRef,
  CapabilitiesOut,
  GoalsPreviewOut,
  PresalesDeliveryCheckOut,
  TaskCandidateDeliveryOut,
  TaskCodingSOPCheckOut,
  TaskDeliveryBindingOut,
  TaskDeliveryPreviewFileOut,
  TaskDeliveryPreviewListOut,
  TaskDeliveryPreviewReadOut,
  TaskDeliveryRetestOut,
  TaskDetailOut,
  TaskEventOut,
  TaskSubagentOut,
  TaskSummaryOut,
} from '../api/types';
import {
  describeApprovalScope,
  extractRejectionReasons,
  isDigestOrHashLike,
  isSteerAcceptanceReviewApproval,
  isTaskTerminalStage,
  resolvePendingApprovalTarget,
  taskStageLabel,
  verificationVerdictLabel,
  verificationSourceLabel,
} from '../t55/pendingUtils';
import { InteractionInspectorSection } from '../interaction/InteractionInspectorSection';
import {
  deliveryStatusLabel,
  describeDeliveryVerificationStatus,
  findDeliveryVerificationMatch,
  isCodingDeliveryKind,
  isPresalesDeliveryKind,
} from '../interaction/interactionUtils';
import type { InteractionController } from '../interaction/useInteractionController';
import {
  PresalesInspectorSection,
  type PresalesMutationEvent,
} from '../presales';
import {
  isPresalesDeliveryWithdrawn,
  PRESALES_CONFLICT_LABELS,
  PRESALES_SUIT_ID,
  PresalesWorkflowSection,
  sanitizePresalesUserText,
  type PresalesWorkflowSectionProps,
} from '../presalesWorkflow';
import {
  ResourceSuggestionsSection,
  resolvePreviewResources,
} from '../goalStart/ResourceSuggestionsSection';
import { resolveExpectedRun } from '../taskSteer/taskSteerUtils';
import './reviewDetails.css';

/**
 * 返回客服草稿的撤回原因：明确实时核对结果优先；无核对结果时使用独立 withdrawn_reason；
 * 旧数据没有原因时诚实说明未记录，绝不把 source_note 当作撤回原因。
 */
function presalesWithdrawnReason(
  delivery: BoardDelivery,
  check: PresalesDeliveryCheckOut | null | undefined,
): string {
  if (check && (!check.delivery_id || check.delivery_id === delivery.id)) {
    if (check.summary?.trim()) return check.summary.trim();
    if (check.reason?.trim()) {
      const reason = check.reason.trim();
      if (reason === 'access_denied') return '店铺授权已撤销或无权访问';
      return PRESALES_CONFLICT_LABELS[reason] ?? reason;
    }
  }
  if (delivery.withdrawn_reason?.trim()) return delivery.withdrawn_reason.trim();
  return '旧数据未记录撤回原因。';
}

/**
 * T55 待答与审批回调桥接接口；工作台默认接通真实 T55 原生对话框，也允许外部注入或后续单元扩展。
 */
export interface T55PendingBridge {
  onOpenQuestion?: (goal: BoardGoal, question: BoardQuestion) => void;
  onOpenApproval?: (
    goal: BoardGoal,
    approval: BoardTaskApprovalRef,
    taskDetail: TaskDetailOut | null,
    taskId?: string,
  ) => void;
}

export interface InspectorPanelProps {
  open: boolean;
  request?: { section?: InspectorSection } | null;
  drawerMode?: boolean;
  panelRef?: RefObject<HTMLElement | null>;
  onClose: () => void;
  workspaceLabel?: string;
  instanceId?: string;
  capabilities: CapabilitiesOut | null;
  goal: BoardGoal | null;
  preview: GoalsPreviewOut | null;
  previewLoading: boolean;
  previewError: string;
  selectingSuite: boolean;
  onRequestPreview: () => void;
  onSelectSuite: (suiteId: string, suiteRevision: string, reason: string) => void;
  tasksList: Pick<TaskSummaryOut, 'task_id' | 'stage'>[];
  planning?: boolean;
  taskDetail: TaskDetailOut | null;
  approvalTaskDetail?: TaskDetailOut | null;
  taskLoading: boolean;
  taskError: string;
  taskEvents?: TaskEventOut[];
  taskEventTailConfirmed?: boolean;
  eventsError?: string;
  /** T69：事件页返回的归档标记，提示当前只显示未归档部分。 */
  archivedEvents?: number;
  archivedBeforeSeq?: number;
  onFocusTask?: (taskId: string) => void;
  onRefreshTask?: () => void;
  artifact: ArtifactsGetOut | null;
  artifactLoading: boolean;
  /** T60：产物读取被拒绝（错绑、过期、摘要不一致或分页异常）时展示的原因；绝不回退为旧预览。 */
  artifactError?: string;
  onLoadArtifact: (taskId: string, ref: string, binding?: ArtifactReadBinding) => void;
  pendingBridge?: T55PendingBridge;
  interactionController?: InteractionController;
  /** B16 T61：单店客服资料独立挂载所需客户端与事件回调（不依赖已建 Goal） */
  client?: TedaWebClient;
  canBoardApply?: boolean;
  deliveryReview?: {
    taskId: string | null;
    onBoardUpdate: React.ComponentProps<typeof DeliveryReviewPanel>['context']['onBoardUpdate'];
  };
  onInstanceMismatch?: (observedInstanceId: string) => void;
  storeSummary?: React.ReactNode;
  onPresalesChanged?: (event: PresalesMutationEvent) => void;
  onPresalesDialogOpenChange?: (open: boolean) => void;
  /** B16 T62：客服草稿工作流独立入口（与 T61 资料管理分开挂载） */
  presalesWorkflow?: Omit<
    PresalesWorkflowSectionProps,
    'client' | 'instanceId' | 'capabilitiesPresales' | 'goal' | 'canBoardApply'
  >;
  /** T69/T70/T71 任务预算区块（由工作台注入，保持本面板最小接线） */
  budgetSection?: React.ReactNode;
  onPlanOptimizationRetest?: (selectionId: string, summary: string) => void;
  /** T67/T71 运行中补充要求与换模型区块（由工作台注入，保持本面板最小接线） */
  steerSection?: React.ReactNode;
}

/** T60 三项独立检查的稳定顺序；缺失项也要显式展示为“未上报/未核实”。 */
const CODING_CHECK_ORDER = ['spec', 'standards', 'behavior'] as const;

const CODING_CHECK_LABELS: Record<string, string> = {
  spec: '范围与需求检查',
  standards: '工程规范检查',
  behavior: '行为验收检查',
};

const DELIVERY_CHECK_LABELS: Record<string, string> = {
  scope: '范围检查',
  standards: '工程规范',
  behavior: '行为验收',
  build: '构建检查',
  tests: '测试检查',
};

function codingCheckLabel(kind: string): string {
  return CODING_CHECK_LABELS[kind] ?? kind;
}

function codingCheckStatusLabel(status: string): string {
  switch (status) {
    case 'pass':
      return '通过';
    case 'fail':
      return '失败';
    case 'blocked':
      return '受阻';
    case 'pending_review':
      return '待复核';
    case 'env_error':
      return '环境错误';
    case 'skipped':
      return '已跳过';
    case '':
      return '未上报';
    default:
      return status;
  }
}

function codingCheckBadgeClass(status: string): string {
  if (status === 'pass') return 'accent';
  if (status === 'fail' || status === 'blocked' || status === 'env_error') return 'warn';
  return '';
}

/** 单项检查是否缺少与当前候选的摘要绑定；缺绑定时不得把该检查当作已核实通过。 */
function codingCheckBindingProblem(
  check: TaskCodingSOPCheckOut,
  patchDigest: string,
  snapshotDigest: string,
): string {
  if (!check.patch_digest && !check.snapshot_digest) {
    return '该项检查未登记补丁或快照摘要，无法核对是否属于当前候选，未核实。';
  }
  if (check.patch_digest && patchDigest && check.patch_digest !== patchDigest) {
    return '该项检查登记的补丁摘要与当前候选不一致，已拒绝采信。';
  }
  if (check.snapshot_digest && snapshotDigest && check.snapshot_digest !== snapshotDigest) {
    return '该项检查登记的快照摘要与当前候选不一致，已拒绝采信。';
  }
  return '';
}

interface DeliveryBindingArgs {
  expected_run: string;
  expected_candidate_id: string;
  expected_patch_digest: string;
  expected_verifier_digest: string;
  expected_workspace_ref: string;
  expected_goal_id: string;
}

/** 一次独立副本复测的原始请求绑定；未裁定的原请求与当前绑定一致时手动核对沿用，否则用当前任务详情构造。 */
interface DeliveryRetestRequest {
  task_id: string;
  binding: DeliveryBindingArgs;
}

/** 从当前任务详情与当前目标构造独立副本复测/预览的完整绑定；缺任一关键字段则不发起。 */
function buildDeliveryBinding(
  detail: TaskDetailOut | null,
  goal: BoardGoal | null,
): DeliveryBindingArgs | null {
  if (!detail?.coding_sop) return null;
  const run = resolveExpectedRun(detail);
  const patchDigest = (detail.coding_sop.patch_digest ?? '').trim();
  const patchArtifact = detail.artifacts?.find((item) => item.ref.startsWith('patch/'));
  const candidateId = (
    patchArtifact?.candidate_id ??
    patchArtifact?.ref.split('/')[1] ??
    ''
  ).trim();
  if (!run || !patchDigest || !candidateId) return null;
  return {
    expected_run: run,
    expected_candidate_id: candidateId,
    expected_patch_digest: patchDigest,
    expected_verifier_digest: (
      detail.verification?.verifier_digest ??
      detail.verifier_digest ??
      ''
    ).trim(),
    expected_workspace_ref: detail.workspace_ref,
    expected_goal_id: (detail.coding_sop.goal_id ?? goal?.id ?? '').trim(),
  };
}

function validateDeliveryBinding(
  bound: TaskDeliveryBindingOut | undefined,
  expected: DeliveryBindingArgs | null,
  detail: TaskDetailOut,
): string {
  if (!bound) {
    return '后台未返回独立副本绑定摘要，无法核对任务、运行、候选与摘要，未核实。';
  }
  if (bound.task_id !== detail.task_id) {
    return '独立副本报告不属于当前任务，已拒绝展示。';
  }
  if (expected?.expected_run && bound.run !== expected.expected_run) {
    return '独立副本报告的运行与当前任务运行不一致，已拒绝展示。';
  }
  if (expected?.expected_candidate_id && bound.candidate_id !== expected.expected_candidate_id) {
    return '独立副本报告的候选与当前冻结候选不一致，已拒绝展示。';
  }
  if (expected?.expected_patch_digest && bound.patch_digest !== expected.expected_patch_digest) {
    return '独立副本报告的补丁摘要与当前冻结候选不一致，已拒绝展示。';
  }
  if (
    expected?.expected_verifier_digest &&
    bound.verifier_digest !== expected.expected_verifier_digest
  ) {
    return '独立副本报告的验收器摘要与当前任务登记不一致，已拒绝展示。';
  }
  if (expected?.expected_goal_id && bound.goal_id && bound.goal_id !== expected.expected_goal_id) {
    return '独立副本报告的目标与当前目标不一致，已拒绝展示。';
  }
  if (
    expected?.expected_workspace_ref &&
    bound.workspace_ref &&
    bound.workspace_ref !== expected.expected_workspace_ref
  ) {
    return '独立副本报告的工程引用与当前任务登记不一致，已拒绝展示。';
  }
  if (!bound.tree_digest) {
    return '独立副本报告缺少树摘要，未核实。';
  }
  return '';
}

/**
 * 手动核对前确认原未裁定请求是否仍归属当前任务、当前运行、当前补丁与当前验收摘要；
 * 任一关键字段变化即视为旧请求不再属于当前版本，核对改用当前任务可信详情构造，不发送旧请求。
 */
function describeDeliveryRecheckOwnership(
  detail: TaskDetailOut,
  request: DeliveryRetestRequest,
  goal: BoardGoal | null,
): string {
  if (detail.task_id !== request.task_id) {
    return '当前任务已切换，归属不明，未发送原复测核对。';
  }
  if (request.binding.expected_run && resolveExpectedRun(detail) !== request.binding.expected_run) {
    return '当前任务运行已变化，归属不明，未发送原复测核对。';
  }
  const patch = (detail.coding_sop?.patch_digest ?? '').trim();
  if (request.binding.expected_patch_digest && patch !== request.binding.expected_patch_digest) {
    return '当前冻结补丁已变化，归属不明，未发送原复测核对。';
  }
  const verifier = (
    detail.verification?.verifier_digest ??
    detail.verifier_digest ??
    ''
  ).trim();
  if (
    request.binding.expected_verifier_digest &&
    verifier !== request.binding.expected_verifier_digest
  ) {
    return '当前验收器摘要已变化，归属不明，未发送原复测核对。';
  }
  const patchArtifact = detail.artifacts?.find((item) => item.ref.startsWith('patch/'));
  const candidate = (
    patchArtifact?.candidate_id ??
    patchArtifact?.ref.split('/')[1] ??
    ''
  ).trim();
  if (request.binding.expected_candidate_id && candidate !== request.binding.expected_candidate_id) {
    return '当前冻结候选已变化，归属不明，未发送原复测核对。';
  }
  if (
    request.binding.expected_workspace_ref &&
    detail.workspace_ref !== request.binding.expected_workspace_ref
  ) {
    return '当前工程引用已变化，归属不明，未发送原复测核对。';
  }
  const goalId = (detail.coding_sop?.goal_id ?? goal?.id ?? '').trim();
  if (request.binding.expected_goal_id && goalId !== request.binding.expected_goal_id) {
    return '当前目标已切换，归属不明，未发送原复测核对。';
  }
  return '';
}

interface ArtifactBindingReview {
  ok: boolean;
  verified: boolean;
  reason: string;
}

/**
 * 复核产物是否绑定当前任务、当前运行与当前冻结候选：
 * - 返回绑定存在时必须逐项匹配，错绑、旧运行、后端未确认或摘要不一致一律拒绝展示；
 * - 旧后台未返回绑定时允许只读展示，但明确标记“未核实”，绝不声称已核对。
 */
function reviewArtifactBinding(
  artifact: ArtifactsGetOut,
  detail: TaskDetailOut,
): ArtifactBindingReview {
  if (artifact.task_id !== detail.task_id) {
    return { ok: false, verified: false, reason: '产物不属于当前任务，已拒绝展示。' };
  }
  const expectedRun = resolveExpectedRun(detail);
  const expectedPatch = (detail.coding_sop?.patch_digest ?? '').trim();
  const expectedVerifier = (detail.verification?.verifier_digest ?? '').trim();
  const bound = artifact.binding;
  if (!bound) {
    return {
      ok: true,
      verified: false,
      reason: '产物未返回绑定摘要，未核对运行、补丁与验收器摘要，按未核实展示。',
    };
  }
  if (bound.task_id !== detail.task_id || bound.ref !== artifact.ref) {
    return { ok: false, verified: false, reason: '产物绑定与请求的任务或引用不一致，已拒绝展示。' };
  }
  const expectedKind = artifact.ref.split('/')[0];
  if (expectedKind && bound.kind && bound.kind !== expectedKind) {
    return { ok: false, verified: false, reason: '产物类型与引用不一致，已拒绝展示。' };
  }
  if (!bound.current_run) {
    return { ok: false, verified: false, reason: '产物属于旧运行或已过期，已拒绝展示。' };
  }
  if (!bound.verified) {
    return { ok: false, verified: false, reason: '后端未确认产物实际内容与冻结候选一致，已拒绝展示。' };
  }
  if (expectedRun && bound.run !== expectedRun) {
    return { ok: false, verified: false, reason: '产物运行与当前任务运行不一致，已拒绝展示。' };
  }
  if (artifact.candidate_id && bound.candidate_id !== artifact.candidate_id) {
    return { ok: false, verified: false, reason: '产物候选与当前运行冻结候选不一致，已拒绝展示。' };
  }
  if (expectedPatch && bound.patch_digest !== expectedPatch) {
    return { ok: false, verified: false, reason: '产物补丁摘要与当前冻结候选不一致，已拒绝展示。' };
  }
  if (
    artifact.ref.startsWith('report/') &&
    expectedVerifier &&
    bound.verifier_digest !== expectedVerifier
  ) {
    return { ok: false, verified: false, reason: '产物验收器摘要与当前任务登记不一致，已拒绝展示。' };
  }
  return { ok: true, verified: true, reason: '' };
}

function deliveryCheckLabel(name: string): string {
  return DELIVERY_CHECK_LABELS[name] ?? name;
}

function stepDotClass(status: string): string {
  const s = status.toLowerCase();
  if (s === 'done' || s === 'completed' || s === 'passed' || s === 'ok') return 'status-dot';
  if (s === 'failed' || s === 'error' || s === 'rejected') return 'status-dot danger';
  if (s === 'running' || s === 'in_progress' || s === 'waiting') return 'status-dot warn';
  return 'status-dot muted';
}

function subagentLifecycleLabel(value?: string): string {
  switch (value) {
    case 'running':
      return '运行中';
    case 'requires_action':
      return '待动作';
    case 'idle':
      return '已空闲';
    case 'unset':
      return '未确认';
    case 'unknown':
      return '未知';
    case 'other':
      return '其他';
    default:
      return '未上报';
  }
}

function subagentControlLabel(sa: TaskSubagentOut): string {
  if (!sa.observable) return '不可见';
  if (sa.cancelable && sa.control_mode === 'cancelable') return '可取消';
  return '仅观察/不可单独取消';
}

function subagentCancelLabel(value?: string): string {
  switch (value) {
    case 'not_requested':
      return '未请求';
    case 'skipped_unsupported':
      return '已跳过（不支持取消）';
    case 'skipped_terminated':
      return '已跳过（已终止）';
    case 'requested':
      return '已请求取消（待确认）';
    case 'send_failed':
      return '取消发送失败（未核实）';
    case 'confirmed':
      return '已确认取消';
    default:
      return '未上报';
  }
}

function subagentReconcileLabel(value?: string): string {
  switch (value) {
    case 'active':
      return '活跃（未进入停机核对）';
    case 'terminated':
      return '已核实终止';
    case 'unconfirmed':
      return '停止未核实（阻止重发）';
    default:
      return '未上报';
  }
}

function subagentContainerLabel(value?: string): string {
  switch (value) {
    case 'running':
      return '容器运行中';
    case 'terminated':
      return '容器已终止';
    case 'missing':
      return '容器记录已回收';
    case 'unknown':
      return '容器状态未知';
    default:
      return '容器未上报';
  }
}

function subagentUsageLine(sa: TaskSubagentOut): string {
  const parts: string[] = [];
  if (sa.inherited_budget_ref) parts.push(`预算 ${sa.inherited_budget_ref}`);
  if (sa.inherited_deadline_at) parts.push(`截止 ${sa.inherited_deadline_at}`);
  const usage = parts.length > 0 ? `用量归属：${parts.join(' · ')}` : '用量归属：后台未提供独立预算/截止';
  return sa.reconcile_detail ? `${usage} · 核对说明：${sa.reconcile_detail}` : usage;
}

function TaskTime({ at }: { at: string }) {
  const date = new Date(at);
  return Number.isFinite(date.getTime())
    ? <time dateTime={at}>{date.toLocaleString('zh-CN', { hour12: false })}</time>
    : <>未记录</>;
}

function currentTaskSubagents(detail: TaskDetailOut): {
  subagents: TaskSubagentOut[];
  summary: TaskDetailOut['subagent_summary'];
} {
  if (detail.subagents?.length || detail.subagent_summary) {
    return { subagents: detail.subagents ?? [], summary: detail.subagent_summary };
  }
  const latestRun = detail.runs[detail.runs.length - 1];
  return { subagents: latestRun?.subagents ?? [], summary: latestRun?.subagent_summary };
}

function InspectorDetail({ scope, label, title, children }: {
  scope: string;
  label: string;
  title: string;
  children: (close: () => void) => ReactNode;
}) {
  const [openedScope, setOpenedScope] = useState<string | null>(null);
  useEffect(() => setOpenedScope(null), [scope]);
  const close = () => setOpenedScope(null);
  const open = openedScope === scope;
  return (
    <>
      <button type="button" className="btn btn-sm review-detail-trigger" aria-haspopup="dialog" onClick={event => {
        event.currentTarget.focus({ preventScroll: true });
        setOpenedScope(scope);
      }}>{label}</button>
      <NativeDialog open={open} title={title} onClose={close}
        closeLabel="返回目标详情" size="wide" className="review-detail-dialog">
        {open ? children(close) : null}
      </NativeDialog>
    </>
  );
}

function TaskSubagentSection({ detail, scope }: { detail: TaskDetailOut; scope: string }) {
  const { subagents, summary } = currentTaskSubagents(detail);
  if (!summary && subagents.length === 0) {
    return (
      <div className="field-help" data-testid="task-subagent-section">
        子运行：后台未上报结构化子运行记录（不从文本推断）。
      </div>
    );
  }
  return (
    <div className="suite-card" data-testid="task-subagent-section">
      <div className="suite-card-head">
        <span>子运行（后台结构化核对）</span>
        {summary ? <span className="badge">共 {summary.total} · 未确认 {summary.unconfirmed}</span> : null}
      </div>
      {summary ? (
        <div className="field-help" data-testid="task-subagent-summary">
          活跃 {summary.active} · 可取消 {summary.cancelable} · 仅观察 {summary.observed_only} · 已确认停止{' '}
          {summary.cancel_confirmed} · 未确认 {summary.unconfirmed}
        </div>
      ) : null}
      {summary?.control_note ? <div className="field-help">控制边界：{summary.control_note}</div> : null}
      {summary?.blocks_redispatch ? (
        <div className="status-banner warn" role="status">
          存在未确认子运行，已阻止重发；请先核对执行容器回收结果，再重新派发。上方“核对任务”为只读刷新。
        </div>
      ) : null}
      {subagents.length > 0 ? (
        <InspectorDetail scope={scope} label={`查看逐项归属与停止核对（${subagents.length}）`} title="逐项归属与停止核对">
          {() => <ul className="t55-event-list t69-subagent-list">
            {subagents.map((sa, index) => (
              <li key={`${sa.session_id}-${index}`} className="t55-event-item t69-subagent-item">
                <div className="t69-subagent-title">
                  <span className="badge mono">#{index + 1}</span>
                  <span>{sa.title || '子运行'}</span>
                  <span className="badge">{subagentLifecycleLabel(sa.lifecycle)}</span>
                  <span className="badge">{subagentControlLabel(sa)}</span>
                </div>
                <div className="t69-subagent-meta">
                  归属：目标 {sa.goal_id || '-'} · 父运行 {sa.parent_run} · 授权轮次 {sa.grant_epoch} · 深度{' '}
                  {sa.depth} · 会话 {sa.session_id}
                </div>
                <div className="t69-subagent-meta">
                  停止：{subagentCancelLabel(sa.cancel_state)} · 核对：{subagentReconcileLabel(sa.reconcile_state)}{' '}
                  · 容器：{subagentContainerLabel(sa.container_state)}
                </div>
                <div className="t69-subagent-meta">{subagentUsageLine(sa)}</div>
              </li>
            ))}
          </ul>}
        </InspectorDetail>
      ) : null}
    </div>
  );
}

export function InspectorPanel({
  open,
  request,
  drawerMode = false,
  panelRef,
  onClose,
  workspaceLabel,
  instanceId,
  capabilities,
  goal,
  preview,
  previewLoading,
  previewError,
  selectingSuite,
  onRequestPreview,
  onSelectSuite,
  tasksList,
  planning = false,
  taskDetail,
  approvalTaskDetail = null,
  taskLoading,
  taskError,
  taskEvents = [],
  taskEventTailConfirmed = false,
  eventsError = '',
  archivedEvents = 0,
  archivedBeforeSeq = 0,
  onFocusTask,
  onRefreshTask,
  artifact,
  artifactLoading,
  artifactError = '',
  onLoadArtifact,
  pendingBridge,
  interactionController,
  client,
  canBoardApply = false,
  deliveryReview,
  onInstanceMismatch,
  storeSummary,
  onPresalesChanged,
  onPresalesDialogOpenChange,
  presalesWorkflow,
  budgetSection,
  onPlanOptimizationRetest,
  steerSection,
}: InspectorPanelProps) {
  const titleId = useId();
  const taskProgressRef = useRef<HTMLElement>(null);

  const currentRun = taskDetail ? resolveExpectedRun(taskDetail) : '';
  const goalScope = JSON.stringify([instanceId, capabilities?.workspace?.workspace_id, goal?.id, goal?.revision]);
  const taskScope = JSON.stringify([goalScope, taskDetail?.task_id, currentRun]);
  const taskFinished = isTaskTerminalStage(taskDetail?.stage);
  const lastTaskEvent = taskFinished && taskEventTailConfirmed ? taskEvents.at(-1) : undefined;
  const lastTaskEventSeq = lastTaskEvent && lastTaskEvent.seq > 0 && Number.isFinite(Date.parse(lastTaskEvent.at))
    ? lastTaskEvent.seq : undefined;
  const lastTaskEventLabel = lastTaskEvent?.kind === 'stage_changed' || lastTaskEvent?.kind === 'failed'
    ? taskStageLabel(taskDetail?.stage)
    : lastTaskEvent?.tool ? '工具回执已登记' : '任务事件已登记';
  const deliveryBinding = useMemo(
    () => buildDeliveryBinding(taskDetail, goal),
    [taskDetail, goal],
  );
  // 绑定键覆盖任务、完整复测绑定、目标修订与后台实例；刷新但内容不变时保留结果，
  // 切任务、切运行、换补丁/候选/验收器/工程、改目标修订或换实例时全部作废。
  const deliveryScope = taskDetail
    ? [
        taskScope,
        deliveryBinding ? JSON.stringify(deliveryBinding) : '',
        taskDetail.coding_sop?.goal_revision ?? '',
        taskDetail.coding_sop?.deliverable ? '1' : '0',
      ].join('|')
    : '';
  const deliveryRequestSeqRef = useRef(0);
  const [deliveryReport, setDeliveryReport] = useState<TaskDeliveryRetestOut | null>(null);
  const [deliveryPreview, setDeliveryPreview] = useState<TaskDeliveryPreviewListOut | null>(null);
  const [previewScope, setPreviewScope] = useState<string | null>(null);
  const deliveryFileScope = useRef('');
  const [deliveryFile, setDeliveryFile] = useState<TaskDeliveryPreviewReadOut | null>(null);
  const [deliveryLoading, setDeliveryLoading] = useState(false);
  // 在途动作：retest 为首次复测，lookup 为只读核对；只用于区分两个按钮的加载提示。
  const [deliveryInflight, setDeliveryInflight] = useState<'' | 'retest' | 'lookup'>('');
  const [deliveryError, setDeliveryError] = useState('');
  const [deliveryUncertain, setDeliveryUncertain] = useState<{
    request: DeliveryRetestRequest;
    reason: string;
  } | null>(null);
  // 非空表示下方报告是上次核验的同绑定完整报告：保留原绑定、原报告与时间，本次核对未重新核实。
  const [deliveryReportStaleReason, setDeliveryReportStaleReason] = useState('');
  const [candidateDelivery, setCandidateDelivery] = useState<TaskCandidateDeliveryOut | null>(null);
  const [candidateDeliveryError, setCandidateDeliveryError] = useState('');
  const [candidateBusy, setCandidateBusy] = useState(false);
  const candidateRequestSeqRef = useRef(0);
  const candidateScopeRef = useRef('');
  candidateScopeRef.current = deliveryScope;
  const candidateAbortRef = useRef<AbortController | null>(null);
  useEffect(() => {
    return () => {
      candidateAbortRef.current?.abort();
      candidateAbortRef.current = null;
    };
  }, [deliveryScope, client]);

  const canDeliveryRetest = Boolean(
    capabilities?.functions?.includes('ui.tasks.delivery.retest'),
  );
  const canDeliveryPreview = Boolean(
    capabilities?.functions?.includes('ui.tasks.delivery.preview.list') &&
      capabilities?.functions?.includes('ui.tasks.delivery.preview.read'),
  );
  const canCandidateDelivery = Boolean(
    capabilities?.functions?.includes('ui.tasks.delivery.candidate'),
  );
  const hasDeliveryClient = Boolean(client);
  const previewOpen = previewScope === deliveryScope && canDeliveryPreview && hasDeliveryClient;

  // 切换任务、运行、补丁/候选/验收器绑定、目标修订或后台实例时丢弃旧报告、旧预览、
  // 旧未裁定状态与旧回执，并让在途响应因序号失效而被拒用。
  useEffect(() => {
    deliveryRequestSeqRef.current += 1;
    setDeliveryReport(null);
    setDeliveryPreview(null);
    setPreviewScope(null);
    setDeliveryFile(null);
    setDeliveryError('');
    setDeliveryUncertain(null);
    setDeliveryReportStaleReason('');
    setDeliveryLoading(false);
    setDeliveryInflight('');
  }, [deliveryScope, client]);

  // 复测权限被撤回或客户端失效时同样清除旧结果，拒绝继续用过期权限核对。
  useEffect(() => {
    if (hasDeliveryClient && canDeliveryRetest) return;
    deliveryRequestSeqRef.current += 1;
    setDeliveryReport(null);
    setDeliveryPreview(null);
    setPreviewScope(null);
    setDeliveryFile(null);
    setDeliveryError('');
    setDeliveryUncertain(null);
    setDeliveryReportStaleReason('');
    setDeliveryLoading(false);
    setDeliveryInflight('');
  }, [hasDeliveryClient, canDeliveryRetest]);

  useEffect(() => {
    if ((open && canDeliveryPreview) || previewScope === null) return;
    deliveryRequestSeqRef.current += 1;
    setPreviewScope(null);
    setDeliveryPreview(null);
    setDeliveryFile(null);
    setDeliveryLoading(false);
    setDeliveryError('');
  }, [open, canDeliveryPreview, previewScope]);

  // 原任务右侧工作台入口：读取独立构建收据只读状态；跨任务或过期响应一律丢弃。
  const loadCandidateDelivery = async (
    detail: TaskDetailOut,
    binding: DeliveryBindingArgs,
    scope: string,
    refresh: boolean,
  ) => {
    if (!client || !canCandidateDelivery || candidateScopeRef.current !== scope) return;
    const seq = candidateRequestSeqRef.current + 1;
    candidateRequestSeqRef.current = seq;
    if (refresh) {
      setCandidateBusy(true);
      setCandidateDeliveryError('');
    }
    try {
      const out = await client.getTaskCandidateDelivery({ ...binding, task_id: detail.task_id });
      if (seq !== candidateRequestSeqRef.current || candidateScopeRef.current !== scope) return;
      const problem = validateDeliveryBinding(out.binding, binding, detail);
      if (problem) {
        setCandidateDeliveryError(problem);
        return;
      }
      setCandidateDelivery(out);
    } catch (err) {
      if (seq !== candidateRequestSeqRef.current || candidateScopeRef.current !== scope) return;
      setCandidateDeliveryError(err instanceof Error ? err.message : '读取独立构建状态失败。');
    } finally {
      if (refresh && seq === candidateRequestSeqRef.current && candidateScopeRef.current === scope) setCandidateBusy(false);
    }
  };

  useEffect(() => {
    candidateRequestSeqRef.current += 1;
    setCandidateDelivery(null);
    setCandidateDeliveryError('');
    setCandidateBusy(false);
    if (!client || !taskDetail || !deliveryBinding || !canCandidateDelivery) return;
    void loadCandidateDelivery(taskDetail, deliveryBinding, deliveryScope, false);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [deliveryScope, canCandidateDelivery, client, taskDetail, deliveryBinding]);

  if (!open) {
    return null;
  }

  const canPreview = Boolean(capabilities?.functions?.includes('ui.goals.preview'));
  const canApplyBoard = Boolean(capabilities?.functions?.includes('ui.board.apply'));
  const canReadArtifacts = Boolean(capabilities?.functions?.includes('ui.artifacts.get'));
  const executionAvailable = Boolean(capabilities?.tasks?.execution_available);
  const resolvedWorkspaceLabel = workspaceLabel || capabilities?.workspace_label || '本地工作区';
  const executionLabel = executionAvailable
    ? capabilities?.tasks.mode || '可用'
    : capabilities?.tasks.reason || '未启用（可继续基础工作）';

  // 执行或核对一次独立副本复测。recheck=true 时只带 lookup_only 只读查回执，
  // 不重新计算、不新建 L2；服务端对同一绑定返回持久回执，无回执时返回 notfound 且不启动复测，
  // 因此重复核对不会重复执行检查。
  const executeDeliveryRetest = async (
    request: DeliveryRetestRequest,
    recheck: boolean,
  ) => {
    if (!client || !taskDetail) return;
    const seq = deliveryRequestSeqRef.current + 1;
    deliveryRequestSeqRef.current = seq;
    setDeliveryLoading(true);
    setDeliveryInflight(recheck ? 'lookup' : 'retest');
    setDeliveryError('');
    setDeliveryReportStaleReason('');
    // 核对不先清旧报告：临时核对错误时保留同绑定完整报告并标记为上次核验；首执行仍先清空。
    if (!recheck) {
      setDeliveryReport(null);
      setDeliveryPreview(null);
      setDeliveryFile(null);
      setDeliveryUncertain(null);
    }
    try {
      const out = await client.verifyTaskDeliveryRetest({
        ...request.binding,
        task_id: request.task_id,
        reuse_frozen_copy: false,
        // 仅手动核对以条件展开传入 lookup_only:true 只读查回执；首次复测省略该字段。
        ...(recheck ? { lookup_only: true } : {}),
      });
      if (seq !== deliveryRequestSeqRef.current) return;
      const problem = validateDeliveryBinding(out.binding, request.binding, taskDetail);
      if (problem) {
        setDeliveryError(problem);
        setDeliveryReport(null);
        setDeliveryUncertain(null);
        return;
      }
      if (!out.report_digest) {
        setDeliveryError('独立副本复测报告缺少报告摘要，未核实。');
        setDeliveryReport(null);
        setDeliveryUncertain(null);
        return;
      }
      setDeliveryUncertain(null);
      // 新回执可能对应另一应用标识：旧报告及其预览随之作废。
      setDeliveryPreview(null);
      setDeliveryFile(null);
      setPreviewScope(null);
      setDeliveryReport(out);
    } catch (err) {
      if (seq !== deliveryRequestSeqRef.current) return;
      // 临时核对错误且已有同绑定完整报告：保留原绑定、原报告与时间，只标记为上次核验。
      if (recheck && deliveryReport && isDeliveryResultUncertain(err) && !isDeliveryPendingError(err)) {
        setDeliveryReportStaleReason(describeDeliveryUncertainReason(err));
        return;
      }
      // 其余失败以服务端当前状态为准：旧报告不再当作当前结果展示。
      setDeliveryReport(null);
      setDeliveryPreview(null);
      setDeliveryFile(null);
      setPreviewScope(null);
      if (recheck && isDeliveryLookupNotFound(err)) {
        // 手动核对无回执可查：说明执行状态未知并保留核对入口，不降级为首次复测、不重发。
        setDeliveryError('');
        setDeliveryUncertain({
          request,
          reason: '尚无可核实的复测回执，执行状态未知。本次核对没有启动复测。',
        });
        return;
      }
      if (isDeliveryResultUncertain(err)) {
        // 结果未裁定：说明后台在途等状态并保留原绑定供人工核对，绝不把超时/断线误报为通过或失败。
        setDeliveryError('');
        setDeliveryUncertain({ request, reason: describeDeliveryUncertainReason(err) });
        return;
      }
      setDeliveryUncertain(null);
      setDeliveryError(err instanceof Error ? err.message : '独立副本复测失败。');
    } finally {
      if (seq === deliveryRequestSeqRef.current) {
        setDeliveryLoading(false);
        setDeliveryInflight('');
      }
    }
  };

  const runDeliveryRetest = async () => {
    if (!client || !taskDetail || !deliveryBinding) return;
    await executeDeliveryRetest(
      { task_id: taskDetail.task_id, binding: deliveryBinding },
      false,
    );
  };

  // 只读核对当前选中任务与运行的复测结果：原未裁定请求与当前绑定一致时沿用它，否则用当前任务
  // 可信详情构造；只带 lookup_only 查回执，不自动重发、不新建复测或新开 L2，也不回退为首次触发。
  const recheckDeliveryRetest = async () => {
    if (!client || !taskDetail || !deliveryBinding || !canDeliveryRetest) return;
    const current: DeliveryRetestRequest = { task_id: taskDetail.task_id, binding: deliveryBinding };
    const origin = deliveryUncertain?.request;
    const stale = origin ? describeDeliveryRecheckOwnership(taskDetail, origin, goal) : '';
    // 旧未裁定请求已不属于当前任务、运行、补丁或验收摘要：丢弃，不让旧版本代替当前版本。
    if (stale) setDeliveryUncertain(null);
    await executeDeliveryRetest(origin && !stale ? origin : current, true);
  };

  const loadDeliveryPreview = async () => {
    if (!client || !taskDetail || !deliveryBinding || !deliveryReport) return;
    const seq = deliveryRequestSeqRef.current + 1;
    deliveryRequestSeqRef.current = seq;
    setDeliveryLoading(true);
    setDeliveryError('');
    setDeliveryFile(null);
    setDeliveryPreview(null);
    setPreviewScope(deliveryScope);
    try {
      const out = await client.listTaskDeliveryPreview({
        ...deliveryBinding,
        task_id: taskDetail.task_id,
        apply_id: deliveryReport.binding.apply_id || undefined,
        max_files: 200,
      });
      if (seq !== deliveryRequestSeqRef.current) return;
      const problem = validateDeliveryBinding(out.binding, deliveryBinding, taskDetail);
      if (problem) {
        setDeliveryError(problem);
        return;
      }
      setDeliveryPreview(out);
    } catch (err) {
      if (seq !== deliveryRequestSeqRef.current) return;
      setDeliveryError(err instanceof Error ? err.message : '读取独立副本文件列表失败。');
    } finally {
      if (seq === deliveryRequestSeqRef.current) setDeliveryLoading(false);
    }
  };

  const closeDeliveryPreview = () => {
    deliveryRequestSeqRef.current += 1;
    setPreviewScope(null);
    setDeliveryPreview(null);
    setDeliveryFile(null);
    setDeliveryLoading(false);
    setDeliveryError('');
  };

  const readDeliveryFile = async (file: TaskDeliveryPreviewFileOut) => {
    if (!client || !taskDetail || !deliveryBinding) return;
    setDeliveryFile(null);
    if (file.binary) {
      setDeliveryError('二进制文件不提供网页预览。');
      return;
    }
    const seq = deliveryRequestSeqRef.current + 1;
    deliveryRequestSeqRef.current = seq;
    setDeliveryLoading(true);
    setDeliveryError('');
    setDeliveryFile(null);
    try {
      const out = await client.readTaskDeliveryPreview({
        ...deliveryBinding,
        task_id: taskDetail.task_id,
        file_ref: file.file_ref,
        apply_id: deliveryReport?.binding.apply_id || undefined,
      });
      if (seq !== deliveryRequestSeqRef.current) return;
      const problem = validateDeliveryBinding(out.binding, deliveryBinding, taskDetail);
      if (problem) {
        setDeliveryError(problem);
        return;
      }
      if (!out.file) {
        setDeliveryError('预览页缺少文件条目，未核实。');
        return;
      }
      if (out.file.sha256 && file.sha256 && out.file.sha256 !== file.sha256) {
        setDeliveryError('预览文件摘要与独立副本文件索引不一致，已拒绝展示。');
        return;
      }
      deliveryFileScope.current = deliveryScope;
      setDeliveryFile(out);
    } catch (err) {
      if (seq !== deliveryRequestSeqRef.current) return;
      setDeliveryError(err instanceof Error ? err.message : '读取独立副本文件失败。');
    } finally {
      if (seq === deliveryRequestSeqRef.current) setDeliveryLoading(false);
    }
  };

  const refreshCandidateDelivery = async () => {
    if (!taskDetail || !deliveryBinding) return;
    await loadCandidateDelivery(taskDetail, deliveryBinding, deliveryScope, true);
  };

  const downloadCandidateFile = async (kind: 'source' | 'apk' | 'web') => {
    if (!client || !taskDetail || !deliveryBinding || !canCandidateDelivery) return;
    const workspaceId = capabilities?.workspace?.workspace_id ?? '';
    if (!workspaceId) {
      setCandidateDeliveryError('缺少当前工程会话绑定，无法取件。');
      return;
    }
    const scope = deliveryScope;
    const detail = taskDetail;
    const binding = deliveryBinding;
    candidateAbortRef.current?.abort();
    const controller = new AbortController();
    candidateAbortRef.current = controller;
    setCandidateBusy(true);
    setCandidateDeliveryError('');
    try {
      const file = await client.downloadTaskCandidateFile(kind, workspaceId, {
        ...binding,
        task_id: detail.task_id,
      }, controller.signal);
      // 旧任务/旧运行请求、跨工程或卸载后完成的旧 Blob 一律丢弃，不得在 B 工程触发下载。
      if (controller.signal.aborted || candidateScopeRef.current !== scope) return;
      const url = URL.createObjectURL(file);
      const anchor = document.createElement('a');
      anchor.href = url;
      anchor.download = file.name;
      anchor.click();
      window.setTimeout(() => URL.revokeObjectURL(url), 30000);
      if (kind === 'apk') await loadCandidateDelivery(detail, binding, scope, false);
    } catch (err) {
      if (controller.signal.aborted || candidateScopeRef.current !== scope) return;
      setCandidateDeliveryError(err instanceof Error ? err.message : '取件失败。');
    } finally {
      if (candidateAbortRef.current === controller) candidateAbortRef.current = null;
      if (candidateScopeRef.current === scope) setCandidateBusy(false);
    }
  };

  const approvalTaskCache = approvalTaskDetail
    ? { [approvalTaskDetail.task_id]: approvalTaskDetail }
    : undefined;
  const pendingApprovalTarget = resolvePendingApprovalTarget(goal, taskDetail, approvalTaskCache);
  const effectiveApproval = pendingApprovalTarget?.approvalRef ?? null;
  const approvalScope = pendingApprovalTarget
    ? describeApprovalScope(
        pendingApprovalTarget.matchedTaskDetail,
        pendingApprovalTarget.matchedPerm ?? {
          permission_ref: pendingApprovalTarget.approvalRef.permission_ref,
          run: pendingApprovalTarget.approvalRef.run,
          grant_epoch: pendingApprovalTarget.approvalRef.grant_epoch,
          purpose: pendingApprovalTarget.approvalRef.purpose,
        },
        goal,
      )
    : null;
  const approvalBelongsToOtherTask = Boolean(
    pendingApprovalTarget && taskDetail && taskDetail.task_id !== pendingApprovalTarget.taskId,
  );
  const focusedDiffersFromGoalTask = Boolean(
    taskDetail && goal?.current_task?.task_id && taskDetail.task_id !== goal.current_task.task_id,
  );

  const rejectionReasons = extractRejectionReasons(taskDetail, goal, taskEvents);
  const otherTasks = tasksList.filter(task => task.task_id !== taskDetail?.task_id);
  const taskChoices = (selectTask = onFocusTask) => otherTasks.map(task => selectTask ? (
    <button key={task.task_id} type="button" className="step-row step-row-btn" onClick={() => selectTask(task.task_id)}>
      <span className="step-row-name">{task.task_id}</span>
      <span className="badge">{taskStageLabel(task.stage)}</span>
    </button>
  ) : (
    <div key={task.task_id} className="step-row">
      <span className="step-row-name">{task.task_id}</span>
      <span className="badge">{taskStageLabel(task.stage)}</span>
    </div>
  ));

  const codingCheckItems = (() => {
    const sop = taskDetail?.coding_sop;
    if (!sop) return [];
    const reported = sop.checks ?? [];
    const known = new Set<string>(CODING_CHECK_ORDER);
    const byKind = new Map(reported.map((check) => [check.kind, check] as const));
    const missingKind = (kind: string): TaskCodingSOPCheckOut => ({
      kind,
      status: '',
      summary: '后台未上报该项独立检查结论，未核实。',
      findings: [],
    });
    return [
      ...CODING_CHECK_ORDER.map((kind) => byKind.get(kind) ?? missingKind(kind)),
      ...reported.filter((check) => !known.has(check.kind)),
    ];
  })();

  const artifactReview = artifact && taskDetail ? reviewArtifactBinding(artifact, taskDetail) : null;
  // 首次复测与只读核对共用同一资格：已可交付、绑定完整、接口可用且无在途动作，不因其他收据或附件放宽。
  const deliveryActionDisabled = Boolean(
    !client ||
      !canDeliveryRetest ||
      deliveryLoading ||
      !deliveryBinding ||
      !taskDetail?.coding_sop?.deliverable,
  );

  const currentDelivery = currentReviewDelivery(goal);
  const presalesDraft = goal?.suite?.suite_id === PRESALES_SUIT_ID ? currentDelivery : undefined;
  const reviewSupported = client && instanceId && deliveryReview && (presalesDraft ||
    (currentDelivery && (!deliveryReview.taskId || currentDelivery.task_id === deliveryReview.taskId)) ||
    goal?.deliveries?.some(item => item.kind === 'coding_patch' &&
      (item.review?.status === 'accepted' || item.review?.status === 'returned')));
  const supportPlan = taskDetail?.coding_sop?.summary || taskDetail?.coding_sop?.plan_digest ||
    taskDetail?.coding_sop?.changed_paths?.length;
  const adviser = capabilities?.chat?.l3 && resolveL3ChatSelection(capabilities.chat);
  const primaryReview = open && goal && presalesDraft && client && instanceId && deliveryReview ? (
    <div id="workbench-delivery-evidence" tabIndex={-1}>
      <DeliveryReviewPanel key={JSON.stringify([instanceId, goal.id])}
        goal={goal} context={{
          client, instanceId, workspaceId: capabilities?.workspace?.workspace_id,
          projectLabel: workspaceLabel || '本地工作区', canApply: canApplyBoard && canBoardApply,
          canReadReport: false,
          onBoardUpdate: deliveryReview.onBoardUpdate,
        }} />
    </div>
  ) : null;

  return (
    <aside
      ref={panelRef}
      id="workbench-inspector"
      className={`wb-inspector${drawerMode ? ' drawer-mode' : ''}`}
      role={drawerMode ? 'dialog' : undefined}
      aria-modal={drawerMode ? 'true' : undefined}
      aria-labelledby={titleId}
      tabIndex={drawerMode ? -1 : undefined}
    >
      <div className="wb-inspector-header">
        <span id={titleId} className="wb-inspector-title">
          <SlidersOutlined aria-hidden="true" />
          <span>{goal ? '目标详情' : '工作区详情'}</span>
        </span>
        <button
          type="button"
          className="btn btn-ghost btn-sm"
          onClick={onClose}
          data-drawer-initial-focus={drawerMode ? 'true' : undefined}
        >
          <CloseOutlined aria-hidden="true" />
          <span>{drawerMode ? '关闭' : '收起'}</span>
        </button>
      </div>

      <InspectorTabs key={JSON.stringify([instanceId, capabilities?.workspace?.workspace_id, goal?.id])}
        request={request} autoReply={presalesWorkflow?.firstReply?.autoOpen}
        status={goal ? `${goal.status_label || goal.status} · r${goal.revision}` : undefined}
        blocked={Boolean(capabilities && !executionAvailable || preview?.execution?.gaps?.length)}
        reviewPending={currentDelivery?.review?.status === 'pending'}
        preferReview={Boolean(primaryReview)}
        pages={{
          summary: goal && <section className="inspector-section">
            <div className="inspector-section-head">
              <h3><AppstoreOutlined aria-hidden="true" />当前目标</h3>
            </div>
            <strong>{goal.title}</strong>
            {goal.status_reason && <p className="field-help">{goal.status_reason}</p>}
            <div className="prop-list">
              <div className="prop-item inline">
                <span className="prop-label">业务套件</span>
                <span className="prop-value">{goal.suite
                  ? `${goal.suite.name || goal.suite.suite_id} · v${goal.suite.suite_revision}` : '未选套件'}</span>
              </div>
              <div className="prop-item inline">
                <span className="prop-label">任务</span>
                <span className="prop-value">{goal.current_task?.status_label || (taskDetail ? taskStageLabel(taskDetail.stage)
                  : taskError ? '读取失败，请在任务页核对' : taskLoading ? '读取中…' : planning ? '拟定方案中' : '尚无当前任务')}</span>
              </div>
              <div className="prop-item inline">
                <span className="prop-label">交付记录</span>
                <span className="prop-value">{goal.deliveries?.length ?? 0} 项</span>
              </div>
            </div>
            {goal.objective && goal.title !== goal.objective && <div className="prop-item">
              <span className="prop-label">目标说明</span>
              <span className="prop-value">{goal.objective}</span>
            </div>}
          </section>,
          question: goal?.pending_question && <section className="inspector-section">
            <h3><ExclamationCircleOutlined aria-hidden="true" />待答问题</h3>
              {goal.pending_question ? (() => {
                const secretUncertain =
                  goal.pending_question.kind === 'secret' &&
                  String(goal.pending_question.secret?.delivery_state ?? '').trim().toLowerCase() === 'uncertain';
                return (
                <div className="suite-card is-warn">
                  <div className="suite-card-head">
                    <span>{secretUncertain ? '凭据交付未确认' : '待答问题'}</span>
                    <span className="badge warn">
                      {secretUncertain
                        ? '禁止重发'
                        : goal.pending_question.kind_label || goal.pending_question.kind}
                    </span>
                  </div>
                  <div className="suite-card-reason">{goal.pending_question.prompt}</div>
                  {secretUncertain ? (
                    <div className="field-help">
                      凭据已由本机受信宿主发出但未收到接收方确认回执，已禁止重发；请向接收方核对状态，可查看核对状态或安全结束本题（不会越权标为已交付）。
                    </div>
                  ) : goal.pending_question.kind === 'secret' ? (
                    <div className="field-help">
                      凭据提问：网页不收密码或密钥，请转本机受信宿主终端完成。
                    </div>
                  ) : goal.pending_question.purpose ? (
                    <div className="field-help">{goal.pending_question.purpose}</div>
                  ) : null}
                  {pendingBridge?.onOpenQuestion ? (
                    <div>
                      <button
                        type="button"
                        className="btn btn-sm btn-primary"
                        onClick={() => pendingBridge.onOpenQuestion?.(goal, goal.pending_question!)}
                      >
                        {secretUncertain ? '查看核对状态' : '前往作答'}
                      </button>
                    </div>
                  ) : (
                    <div className="field-help">待 T55 待答面板接入后可在此提交答复。</div>
                  )}
                </div>
                );
              })() : null}

          </section>,
          approval: goal && pendingApprovalTarget && effectiveApproval && approvalScope && <section className="inspector-section">
            <h3><ExclamationCircleOutlined aria-hidden="true" />待审批</h3>
              {pendingApprovalTarget && effectiveApproval && approvalScope ? (
                (() => {
                  const isSteerReview =
                    isSteerAcceptanceReviewApproval(
                      pendingApprovalTarget.matchedPerm ?? effectiveApproval,
                    ) || pendingApprovalTarget.taskStage === 'pending_review';
                  return (
                    <div className="suite-card is-warn">
                      <div className="suite-card-head">
                        <span className="suite-card-head-title">
                          {isSteerReview
                            ? '冻结候选人工复核（非执行审批）'
                            : approvalScope.kindLabel}
                        </span>
                        <span className="badge warn">
                          {isSteerReview ? '待人工复核' : '待审批'}
                        </span>
                      </div>
                      <div className="suite-card-reason">
                        {isSteerReview
                          ? effectiveApproval.purpose || approvalScope.actionHeadline
                          : approvalScope.actionHeadline}
                      </div>
                      {!isSteerReview &&
                      approvalScope.readableSummary &&
                      approvalScope.readableSummary !== goal.title &&
                      !approvalScope.actionHeadline.includes(approvalScope.readableSummary) ? (
                        <div className="field-help">{approvalScope.readableSummary}</div>
                      ) : null}
                      {approvalBelongsToOtherTask ? (
                        <div className="field-help">
                          {isSteerReview ? '该冻结候选复核' : '该审批'}属于任务{' '}
                          <span className="mono">{pendingApprovalTarget.taskId}</span>
                          {pendingApprovalTarget.taskRevision > 0
                            ? `（r${pendingApprovalTarget.taskRevision}）`
                            : ''}
                          ，打开后将直接核对该真实任务，不受当前右侧浏览任务影响。
                        </div>
                      ) : null}
                      <div className="field-help">
                        所属任务 <span className="mono">{pendingApprovalTarget.taskId}</span> ·{' '}
                        {isSteerReview ? '复核引用' : '许可'}{' '}
                        <span className="mono">{effectiveApproval.permission_ref}</span>
                      </div>
                      {pendingBridge?.onOpenApproval ? (
                        <div>
                          <button
                            type="button"
                            className="btn btn-sm btn-primary"
                            onClick={() =>
                              pendingBridge.onOpenApproval?.(
                                goal,
                                pendingApprovalTarget.approvalRef,
                                pendingApprovalTarget.matchedTaskDetail,
                                pendingApprovalTarget.taskId,
                              )
                            }
                          >
                            {isSteerReview ? '打开冻结候选复核' : '前往审批'}
                          </button>
                        </div>
                      ) : (
                        <div className="field-help">待审批面板接入后可在此处理。</div>
                      )}
                    </div>
                  );
                })()
              ) : null}

          </section>,
          reconcile: !effectiveApproval && goal?.current_task?.reconcile_reason && <section className="inspector-section">
            <div className="status-banner warn" role="status">待核对 · {goal.current_task.reconcile_reason}</div>
          </section>,
          execution: <>
            <section className="inspector-section">
              <h3><SlidersOutlined aria-hidden="true" />执行绑定</h3>
              {preview?.execution?.gaps?.length ? (
                <div className="status-banner warn" role="status">
                  执行缺口 · {preview.execution.gaps.join('；')}
                </div>
              ) : null}
              {taskDetail ? (
                <div className="prop-grid-two">
                  <div className="prop-item">
                    <span className="prop-label">L2 执行档位</span>
                    <span className="prop-value mono">{taskDetail.profile_ref || '-'}</span>
                  </div>
                  <div className="prop-item">
                    <span className="prop-label">L2 实际模型</span>
                    <span className="prop-value mono">{taskDetail.model || '-'}</span>
                  </div>
                  <div className="prop-item">
                    <span className="prop-label">验收器</span>
                    <span className="prop-value mono">{taskDetail.verifier_ref || '-'}</span>
                  </div>
                  <div className="prop-item">
                    <span className="prop-label">执行模式</span>
                    <span className="prop-value">{executionLabel}</span>
                  </div>
                </div>
              ) : (
                <div className="prop-list">
                  <div className="prop-item inline">
                    <span className="prop-label">执行服务</span>
                    <span className="prop-value">{executionLabel}</span>
                  </div>
                </div>
              )}
            </section>

            {adviser && <section className="inspector-section" aria-label="L3 顾问配置">
              <h3><InfoCircleOutlined aria-hidden="true" />L3 顾问</h3>
              <div className="prop-list">
                <div className="prop-item inline">
                  <span className="prop-label">顾问模式</span>
                  <span className="prop-value">{adviser.adviserSummary}</span>
                </div>
                {adviser.model && !adviser.adviserSummary.includes(adviser.model) && (
                  <div className="prop-item inline">
                    <span className="prop-label">实际模型</span>
                    <span className="prop-value mono">{adviser.model}</span>
                  </div>
                )}
                {adviser.error && <div className="status-banner error" role="alert">{adviser.error}</div>}
              </div>
            </section>}
          </>,
          suite: goal && (
            <section id="workbench-suite" className="inspector-section" tabIndex={-1}>
              <div className="inspector-section-head">
                <h3>
                  <ThunderboltOutlined aria-hidden="true" />
                  <span>套件预览与选用</span>
                </h3>
                <button
                  type="button"
                  className="btn btn-sm"
                  disabled={!canPreview || previewLoading}
                  onClick={onRequestPreview}
                >
                  <ThunderboltOutlined aria-hidden="true" />
                  <span>{previewLoading ? '预览中...' : '预览套件'}</span>
                </button>
              </div>

              <div className="field-help">只选用套件，不发起规划或执行。</div>
              <details className="goal-option-help">
                <summary>？ 套件选用帮助</summary>
                <p>预览可查看套件的适用范围和缺少的执行条件。标为‘待配置’时，仍可选用获准的套件。执行前需补齐条件并另行确认。</p>
              </details>

              {previewError ? (
                <div className="status-banner error" role="alert">
                  {previewError}
                </div>
              ) : null}

              {preview ? (
                <div className="inspector-item-list">
                  {preview.manual_options.map((opt) => {
                    const isBound =
                      goal.suite?.suite_id === opt.suite_id &&
                      goal.suite?.suite_revision === opt.suite_revision;
                    return (
                      <div
                        key={`${opt.suite_id}@${opt.suite_revision}`}
                        className={`suite-card${isBound ? ' is-bound' : ''}`}
                      >
                        <div className="suite-card-head">
                          <span className="suite-card-head-title">{opt.name}</span>
                          <span className={`badge ${opt.status === 'ready' ? 'accent' : 'warn'}`}>
                            {opt.status_label || opt.status}
                          </span>
                        </div>
                        <div className="suite-card-reason">{opt.reason}</div>
                        <div>
                          <button
                            type="button"
                            className={`btn btn-sm${isBound ? ' btn-soft' : ''}`}
                            disabled={!canApplyBoard || selectingSuite || isBound || opt.status === 'not_offered'}
                            onClick={() => onSelectSuite(opt.suite_id, opt.suite_revision, opt.reason)}
                          >
                            {isBound ? '当前已选用' : '只选用'}
                          </button>
                          {isBound && <span className="field-help" role="status"> 目标 r{goal.revision} · 选用不会发起规划或执行</span>}
                        </div>
                      </div>
                    );
                  })}
                  {preview.suggestion?.reason && <details className="goal-option-help">
                    <summary>查看匹配依据</summary>
                    <p>{preview.suggestion.reason}</p>
                  </details>}
                </div>
              ) : (
                <div className="field-help">
                  在「执行与顾问」查看当前执行条件。
                </div>
              )}
            </section>

          ),
          resources: goal && <section className="inspector-section">
            <div className="inspector-section-head">
              <h3>资源与能力建议</h3>
              <button type="button" className="btn btn-sm" disabled={!canPreview || previewLoading} onClick={onRequestPreview}>
                {previewLoading ? '核对中…' : preview ? '刷新资源' : '核对资源'}
              </button>
            </div>
            {previewError && <div className="status-banner error" role="alert">{previewError}</div>}
            {preview ? <ResourceSuggestionsSection compact inlineDetails
              resources={resolvePreviewResources(preview)}
              suggestion={preview.suggestion}
              manualOptions={preview.manual_options}
              execution={preview.execution}
              presalesMaterials={preview.presales_materials}
              isPresales={goal.suite?.suite_id === PRESALES_SUIT_ID || preview.suggestion?.recommended === PRESALES_SUIT_ID}
              adviserLabel={adviser?.adviserSummary ?? ''}
              blockingGaps={preview.execution?.gaps ?? []}
            /> : <p className="field-help">{canPreview ? '核对当前目标可用的能力、工具和模型。' : '当前工程不支持资源预览。'}</p>}
          </section>,
          progress: goal && (
            <section ref={taskProgressRef} id="workbench-task-progress" className="inspector-section" tabIndex={-1} aria-label="任务进度">
              <div className="inspector-section-head">
                <h3>
                  <ClusterOutlined aria-hidden="true" />
                  <span>任务进度</span>
                </h3>
                {taskDetail && onRefreshTask ? (
                  <button
                    type="button"
                    className="btn btn-ghost btn-sm"
                    disabled={taskLoading}
                    onClick={onRefreshTask}
                  >
                    <ReloadOutlined aria-hidden="true" />
                    <span>核对任务</span>
                  </button>
                ) : null}
              </div>

              {taskLoading ? (
                <div className="field-help" role="status">
                  正在加载任务详情...
                </div>
              ) : null}
              {taskError ? (
                <div className="status-banner error" role="alert">
                  {taskError}
                </div>
              ) : null}

              {taskDetail ? (
                <div className="inspector-item-list">
                  {focusedDiffersFromGoalTask && goal.current_task?.task_id ? (
                    <div className="status-banner warn" role="status">
                      <div>
                        当前浏览的是任务 <span className="mono">{taskDetail.task_id}</span>，目标主任务为{' '}
                        <span className="mono">{goal.current_task.task_id}</span>。
                      </div>
                      {onFocusTask ? (
                        <div style={{ marginTop: 6 }}>
                          <button
                            type="button"
                            className="btn btn-sm"
                            onClick={() => onFocusTask(goal.current_task!.task_id)}
                          >
                            切回目标当前任务
                          </button>
                        </div>
                      ) : null}
                    </div>
                  ) : null}

                  <div className="prop-item inline">
                    <span className="prop-label">任务编号</span>
                    <span className="prop-value mono">{taskDetail.task_id}</span>
                  </div>
                  <div className="prop-item inline">
                    <span className="prop-label">当前阶段</span>
                    <span className="badge" title={taskDetail.stage}>
                      {taskStageLabel(taskDetail.stage)} · r{taskDetail.revision}
                    </span>
                  </div>

                  <div className="prop-item">
                    <span className="prop-label">任务时间</span>
                    <span className="prop-value">
                      创建 <TaskTime at={taskDetail.created_at} /> · 更新 <TaskTime at={taskDetail.updated_at} />
                    </span>
                  </div>
                  {!taskFinished && taskDetail.latest_activity ? <div className="prop-item">
                    <span className="prop-label">最近操作</span>
                    <span className="prop-value">{taskDetail.latest_activity.label} · <TaskTime at={taskDetail.latest_activity.at} /></span>
                  </div> : null}
                  {onFocusTask && otherTasks.length ? (
                    <InspectorDetail scope={taskScope} label="查看此目标的其他任务" title="此目标的其他任务">
                      {close => <div className="step-list">{taskChoices(taskId => {
                        close();
                        onFocusTask(taskId);
                        requestAnimationFrame(() => {
                          if (document.activeElement === document.body) {
                            taskProgressRef.current?.focus({ preventScroll: true });
                          }
                        });
                      })}</div>}
                    </InspectorDetail>
                  ) : null}
                  <TaskRunEvidence detail={taskDetail} events={taskEvents} />
                  <TaskSubagentSection detail={taskDetail} scope={taskScope} />

                  {taskDetail.coding_sop?.nodes?.length ? (
                    <div>
                      <div className="prop-label" style={{ marginBottom: 5 }}>
                        步骤节点
                      </div>
                      <div className="step-list">
                        {taskDetail.coding_sop.nodes.map((node) => (
                          <div key={node.id} className="step-row">
                            <span className="step-row-name">
                              <span className={stepDotClass(node.status)} aria-hidden="true" />
                              <span>{node.id}</span>
                            </span>
                            <span className="badge">{node.status}</span>
                          </div>
                        ))}
                      </div>
                    </div>
                  ) : null}

                  {archivedEvents > 0 || archivedBeforeSeq > 0 ? (
                    <div className="status-banner warn" role="status" data-testid="task-events-archived">
                      较早 {archivedEvents} 条事件已归档
                      {archivedBeforeSeq > 0 ? `（序号 < ${archivedBeforeSeq}）` : ''}
                      ；以下仅为未归档部分，不代表完整历史。
                    </div>
                  ) : null}

                  {taskEvents.length > 0 ? (
                    <div>
                      <div className="prop-label" style={{ marginBottom: 5 }}>
                        按序任务事件（未归档 {taskEvents.length}）
                      </div>
                      <ul className="t55-event-list">
                        {taskEvents.slice(-5).map((ev) => (
                          <li key={ev.seq} className="t55-event-item">
                            <span className="badge mono">#{ev.seq}</span>
                            <div className="t55-event-text">
                              {ev.seq === lastTaskEventSeq
                                ? <span><strong>最后一条记录</strong> · {lastTaskEventLabel}</span>
                                : <span>{ev.text || ev.kind}</span>}
                              <small className="field-help"><TaskTime at={ev.at} /></small>
                            </div>
                          </li>
                        ))}
                      </ul>
                    </div>
                  ) : null}

                  {eventsError ? (
                    <div className="field-help" role="status">
                      事件同步提示：{eventsError}
                    </div>
                  ) : null}

                </div>
              ) : taskLoading ? null : otherTasks.length > 0 ? (
                <div className="step-list">{taskChoices()}</div>
              ) : (
                <div className="field-help">{planning
                  ? '顾问正在拟定方案。获准执行并登记任务后，这里会显示任务轨迹。'
                  : '当前目标暂无关联任务。'}</div>
              )}
            </section>

          ),
          plan: goal && taskDetail && supportPlan ? <section className="inspector-section">
                  {(taskDetail.coding_sop?.summary || taskDetail.coding_sop?.changed_paths?.length) ? (
                    <p className="field-help">执行工程：{taskDetail.workspace_label || taskDetail.workspace_ref || '未登记'}{taskDetail.workspace_ref ? `（${taskDetail.workspace_ref}）` : ''}</p>
                  ) : null}
                  {taskDetail.coding_sop?.summary &&
                  !isDigestOrHashLike(taskDetail.coding_sop.summary) ? (
                    <div className="prop-item">
                      <span className="prop-label">计划说明</span>
                      <ResourceLinksDisabled><ModelResponse text={taskDetail.coding_sop.summary} /></ResourceLinksDisabled>
                    </div>
                  ) : null}

                  {taskDetail.coding_sop?.changed_paths?.length ? (
                    <div className="prop-item">
                      <span className="prop-label">计划涉及文件</span>
                      <span className="prop-value mono">
                        {taskDetail.coding_sop.changed_paths.map(path => <span key={path}>{path}{' '}</span>)}
                      </span>
                    </div>
                  ) : null}

                  {taskDetail.coding_sop?.plan_digest ? (
                    <div className="prop-item inline">
                      <span className="prop-label">计划校验指纹</span>
                      <span className="prop-value mono">{taskDetail.coding_sop.plan_digest}</span>
                    </div>
                  ) : null}

          </section> : null,
          checks: goal && taskDetail && (taskDetail.verification || taskDetail.coding_sop || rejectionReasons.length) ?
            <section className="inspector-section">
                  {taskDetail.verification ? (
                    <div className="suite-card">
                      <div className="suite-card-head">
                        <span>独立验收结论</span>
                        <span className={`badge ${taskDetail.verification.verdict === 'verified' ? 'accent' : 'warn'}`}>
                          {verificationVerdictLabel(taskDetail.verification.verdict)}
                        </span>
                      </div>
                      {taskDetail.verification.source ? (
                        <div className="field-help">
                          验收来源：{verificationSourceLabel(taskDetail.verification.source)}
                        </div>
                      ) : null}
                      {taskDetail.verification.machine_summary ? (
                        <div className="field-help">
                          机器结果：{taskDetail.verification.machine_summary}
                        </div>
                      ) : null}
                      {taskDetail.verification.reason && !rejectionReasons.includes(taskDetail.verification.reason.trim()) ? (
                        <div className="suite-card-reason">{taskDetail.verification.reason}</div>
                      ) : null}
                    </div>
                  ) : null}

                  {taskDetail.coding_sop ? (
                    <div className="suite-card" data-testid="coding-sop-checks">
                      <div className="suite-card-head">
                        <span>三项独立检查</span>
                        <span className="badge">互不替代</span>
                      </div>
                      <div className="field-help" data-testid="coding-checks-binding">
                        当前目标：{goal?.title || taskDetail.goal || '-'}
                        {taskDetail.coding_sop.goal_id
                          ? `（${taskDetail.coding_sop.goal_id}${
                              taskDetail.coding_sop.goal_revision
                                ? ` · ${taskDetail.coding_sop.goal_revision}`
                                : ''
                            }）`
                          : '（未登记目标）'}
                        {' · '}当前运行：<span className="mono">{currentRun || '-'}</span>
                        {' · '}补丁：
                        <span className="mono">{taskDetail.coding_sop.patch_digest || '未上报'}</span>
                      </div>
                      {taskDetail.coding_sop.goal_id && goal?.id &&
                      taskDetail.coding_sop.goal_id !== goal.id ? (
                        <div className="status-banner warn" role="alert">
                          检查记录的目标与当前目标不一致，已拒绝采信。
                        </div>
                      ) : null}
                      <div className="inspector-item-list" data-testid="coding-check-list">
                        {codingCheckItems.map((check) => {
                          const bindingProblem = codingCheckBindingProblem(
                            check,
                            taskDetail.coding_sop?.patch_digest ?? '',
                            taskDetail.coding_sop?.snapshot_digest ?? '',
                          );
                          const status = check.status || '未上报';
                          return (
                            <div
                              key={check.kind}
                              className="suite-card"
                              data-testid={`coding-check-${check.kind}`}
                              data-status={status}
                            >
                              <div className="suite-card-head">
                                <span>{codingCheckLabel(check.kind)}</span>
                                <span
                                  className={`badge ${
                                    bindingProblem ? 'warn' : codingCheckBadgeClass(status)
                                  }`}
                                >
                                  {bindingProblem ? '未核实' : codingCheckStatusLabel(status)}
                                </span>
                              </div>
                              {check.summary && (check.status === '' || !bindingProblem) ? (
                                <div className="suite-card-reason">{check.summary}</div>
                              ) : null}
                              {check.findings?.length && (check.status === '' || !bindingProblem) ? (
                                <ul className="t55-event-list">
                                  {check.findings.map((finding, idx) => (
                                    <li key={`${check.kind}-finding-${idx}`} className="t55-event-item">
                                      <span className="t55-event-text">{finding}</span>
                                    </li>
                                  ))}
                                </ul>
                              ) : null}
                              <div className="field-help">
                                依据：
                                {bindingProblem && check.status !== ''
                                  ? '摘要绑定不一致，结论已拒绝采信'
                                  : check.summary || '未上报结论'}
                                {check.patch_digest ? (
                                  <>
                                    {' · 补丁 '}
                                    <span className="mono">{check.patch_digest}</span>
                                  </>
                                ) : (
                                  ' · 未登记补丁摘要'
                                )}
                                {check.snapshot_digest ? (
                                  <>
                                    {' · 快照 '}
                                    <span className="mono">{check.snapshot_digest}</span>
                                  </>
                                ) : null}
                              </div>
                              {bindingProblem ? (
                                <div className="status-banner warn" role="alert">
                                  {bindingProblem}
                                </div>
                              ) : null}
                            </div>
                          );
                        })}
                      </div>
                      <div className="field-help">
                        产物存在不代表检查通过；每项结论独立展示，未上报或未绑定摘要均按未核实处理。
                      </div>
                    </div>
                  ) : null}

                  {rejectionReasons.length > 0 ? (
                    <div className="status-banner warn" role="status">
                      <strong>拒绝 / 异常说明：</strong>
                      {rejectionReasons.join('；')}
                    </div>
                  ) : null}

            </section> : null,
          artifacts: goal && taskDetail && (taskDetail.artifacts?.length || artifact || artifactError || artifactLoading) ?
            <section className="inspector-section">
                  {taskDetail.artifacts?.length ? (
                    <div>
                      <div className="prop-label" style={{ marginBottom: 5 }}>
                        关联产物
                      </div>
                      <div className="field-help">
                        产物存在不代表检查通过；读取时逐页核对当前任务、运行、候选、补丁与验收器摘要。
                      </div>
                      <div className="artifact-list">
                        {taskDetail.artifacts.map((art) => (
                          <button
                            key={art.ref}
                            type="button"
                            className="btn btn-sm artifact-btn"
                            disabled={!canReadArtifacts || artifactLoading}
                            onClick={() =>
                              onLoadArtifact(
                                taskDetail.task_id,
                                art.ref,
                                buildArtifactReadBinding({
                                  ref: art.ref,
                                  candidate_id: art.candidate_id,
                                  patch_digest: art.patch_digest,
                                  verifier_digest: art.verifier_digest,
                                  expectedRun: currentRun,
                                  expectedPatchDigest: taskDetail.coding_sop?.patch_digest,
                                  expectedVerifierDigest: art.ref.startsWith('report/')
                                    ? taskDetail.verification?.verifier_digest
                                    : undefined,
                                }),
                              )
                            }
                          >
                            <FileTextOutlined aria-hidden="true" />
                            <span>{art.ref}</span>
                          </button>
                        ))}
                      </div>
                    </div>
                  ) : null}

                  {artifactError ? (
                    <div className="status-banner error" role="alert" data-testid="artifact-error">
                      {artifactError}
                    </div>
                  ) : null}

                  {artifact && artifact.task_id === taskDetail.task_id ? (
                    artifactReview?.ok ? (
                      <>
                        {artifactReview.verified ? (
                          <div
                            className="field-help"
                            data-testid="artifact-binding-verified"
                            role="status"
                            aria-live="polite"
                          >
                            已核对产物绑定：目标{' '}
                            <span className="mono">
                              {goal?.id || taskDetail.coding_sop?.goal_id || '-'}
                            </span>{' '}
                            · 运行{' '}
                            <span className="mono">
                              {artifact.binding?.run || artifact.run || '-'}
                            </span>{' '}
                            · 候选{' '}
                            <span className="mono">
                              {artifact.binding?.candidate_id || artifact.candidate_id || '-'}
                            </span>{' '}
                            · 补丁{' '}
                            <span className="mono">
                              {artifact.binding?.patch_digest || artifact.patch_digest || '-'}
                            </span>
                            {artifact.binding?.verifier_digest ? (
                              <>
                                {' '}
                                · 验收器 <span className="mono">{artifact.binding.verifier_digest}</span>
                              </>
                            ) : null}
                          </div>
                        ) : (
                          <div
                            className="status-banner warn"
                            role="status"
                            aria-live="polite"
                            data-testid="artifact-binding-unverified"
                          >
                            {artifactReview.reason}
                          </div>
                        )}
                        <pre className="artifact-viewer" data-testid="artifact-content">
                          {artifact.content ?? artifact.data ?? '（空产物）'}
                        </pre>
                      </>
                    ) : (
                      <div
                        className="status-banner error"
                        role="alert"
                        data-testid="artifact-binding-rejected"
                      >
                        {artifactReview?.reason}
                      </div>
                    )
                  ) : null}

            </section> : null,
          retest: goal && taskDetail?.coding_sop && (
              <section className="inspector-section" aria-label="独立副本应用与复测">
                <div className="inspector-section-head">
                  <h3>
                    <CheckCircleOutlined aria-hidden="true" />
                    <span>独立副本应用与复测</span>
                  </h3>
                  <div className="inspector-summary-strip">
                    <button
                      type="button"
                      className="btn btn-sm"
                      disabled={deliveryActionDisabled}
                      aria-busy={deliveryLoading && deliveryInflight === 'retest'}
                      onClick={() => void runDeliveryRetest()}
                      data-testid="delivery-retest-button"
                    >
                      <span>在独立副本应用并复测</span>
                    </button>
                    <button
                      type="button"
                      className="btn btn-sm"
                      disabled={deliveryActionDisabled}
                      aria-busy={deliveryLoading && deliveryInflight === 'lookup'}
                      onClick={() => void recheckDeliveryRetest()}
                      data-testid="delivery-recheck-button"
                    >
                      <span>核对复测结果（不重跑）</span>
                    </button>
                  </div>
                </div>
                <div className="field-help">
                  仅在你明确点击时于隔离副本应用冻结补丁并复测；不写回原工程，不新开 L2，不自动重发。
                  「核对复测结果（不重跑）」只按当前任务与运行读取已有回执，不启动复测，也不自动查询。
                </div>
                {deliveryLoading && deliveryInflight ? (
                  <div className="field-help" role="status" aria-live="polite">
                    {deliveryInflight === 'lookup'
                      ? '正在核对复测结果（只读，不重跑，不启动复测）…'
                      : '正在独立副本应用冻结补丁并复测…'}
                  </div>
                ) : null}
                {canCandidateDelivery && deliveryBinding ? (
                  <div className="suite-card" data-testid="candidate-delivery">
                    <div className="suite-card-head">
                      <span>独立构建收据与完整源码取件</span>
                      <span className="badge accent">
                        {candidateDeliveryError ? '未核实' : candidateDelivery ? 'Android / Web 独立收据' : '核验中…'}
                      </span>
                    </div>
                    {candidateDelivery ? (
                      <div className="field-help">
                        运行 <span className="mono">{candidateDelivery.binding.run}</span> · 候选{' '}
                        <span className="mono">{candidateDelivery.binding.candidate_id}</span> · 源码树{' '}
                        <span className="mono">{candidateDelivery.binding.tree_digest}</span>
                      </div>
                    ) : null}
                    {candidateDeliveryError ? (
                      <div className="status-banner error" role="alert" data-testid="candidate-delivery-error">
                        {candidateDeliveryError}
                      </div>
                    ) : null}
                    {candidateDelivery ? (
                      <div data-testid="candidate-android-status" role="status">
                        <div className="field-help">
                          Android 构建：{candidateDelivery.android.status_label}
                          {candidateDelivery.android.detail ? `（${candidateDelivery.android.detail}）` : ''}
                        </div>
                        {candidateDelivery.android.status === 'built_waiting_review' ? (
                          <div className="field-help" data-testid="candidate-android-ready">
                            产物 <span className="mono">{candidateDelivery.android.file_name}</span> · 大小{' '}
                            {candidateDelivery.android.size ?? 0} 字节 · 包摘要{' '}
                            <span className="mono">{candidateDelivery.android.sha256}</span>
                            {candidateDelivery.android.manifest_digest ? (
                              <>
                                {' '}· 清单摘要 <span className="mono">{candidateDelivery.android.manifest_digest}</span>
                              </>
                            ) : null}
                            {candidateDelivery.android.godot_version ? (
                              <>{' '}· Godot <span className="mono">{candidateDelivery.android.godot_version}</span></>
                            ) : null}
                            {candidateDelivery.android.preset ? (
                              <>{' '}· 预设 <span className="mono">{candidateDelivery.android.preset}</span></>
                            ) : null}
                            {candidateDelivery.android.toolchain ? (
                              <>{' '}· 工具链 <span className="mono">{candidateDelivery.android.toolchain}</span></>
                            ) : null}
                            {candidateDelivery.android.report_ref ? (
                              <>{' '}· 报告引用 <span className="mono">{candidateDelivery.android.report_ref}</span></>
                            ) : null}
                            {candidateDelivery.android.built_at ? (
                              <>{' '}· 构建时间 <span className="mono">{candidateDelivery.android.built_at}</span></>
                            ) : null}
                          </div>
                        ) : null}
                      </div>
                    ) : null}
                    {candidateDelivery ? (
                      <div data-testid="candidate-web-status" role="status">
                        <div className="field-help">
                          Web 构建：{candidateDelivery.web.status_label}
                          {candidateDelivery.web.detail ? `（${candidateDelivery.web.detail}）` : ''}
                        </div>
                        {candidateDelivery.web.status === 'built_waiting_review' ? (
                          <div className="field-help" data-testid="candidate-web-ready">
                            包 <span className="mono">{candidateDelivery.web.file_name}</span> · 大小{' '}
                            {candidateDelivery.web.size ?? 0} 字节 · 包摘要{' '}
                            <span className="mono">{candidateDelivery.web.sha256}</span>
                            {candidateDelivery.web.manifest_digest ? (
                              <>
                                {' '}· 清单摘要 <span className="mono">{candidateDelivery.web.manifest_digest}</span>
                              </>
                            ) : null}
                            {candidateDelivery.web.godot_version ? (
                              <>{' '}· Godot <span className="mono">{candidateDelivery.web.godot_version}</span></>
                            ) : null}
                            {candidateDelivery.web.preset ? (
                              <>{' '}· 预设 <span className="mono">{candidateDelivery.web.preset}</span></>
                            ) : null}
                            {candidateDelivery.web.toolchain ? (
                              <>{' '}· 工具链 <span className="mono">{candidateDelivery.web.toolchain}</span></>
                            ) : null}
                            {candidateDelivery.web.report_ref ? (
                              <>{' '}· 报告引用 <span className="mono">{candidateDelivery.web.report_ref}</span></>
                            ) : null}
                            {candidateDelivery.web.built_at ? (
                              <>{' '}· 构建时间 <span className="mono">{candidateDelivery.web.built_at}</span></>
                            ) : null}
                          </div>
                        ) : null}
                      </div>
                    ) : null}
                    <div className="inspector-summary-strip" style={{ marginTop: 8 }}>
                      {candidateDelivery?.android.status === 'built_waiting_review' ? (
                        <button
                          type="button"
                          className="btn btn-sm"
                          disabled={candidateBusy}
                          onClick={() => void downloadCandidateFile('apk')}
                          data-testid="candidate-apk-download"
                        >
                          {candidateBusy ? '处理中...' : '下载独立 APK'}
                        </button>
                      ) : null}
                      {candidateDelivery?.web.status === 'built_waiting_review' ? (
                        <button
                          type="button"
                          className="btn btn-sm"
                          disabled={candidateBusy}
                          onClick={() => void downloadCandidateFile('web')}
                          data-testid="candidate-web-download"
                        >
                          {candidateBusy ? '处理中...' : '下载网页 ZIP'}
                        </button>
                      ) : null}
                      <button
                        type="button"
                        className="btn btn-sm"
                        disabled={candidateBusy}
                        onClick={() => void downloadCandidateFile('source')}
                        data-testid="candidate-source-download"
                      >
                        下载完整源码 ZIP（验收取件）
                      </button>
                      <button
                        type="button"
                        className="btn btn-sm"
                        disabled={candidateBusy}
                        onClick={() => void refreshCandidateDelivery()}
                        data-testid="candidate-verify-refresh"
                      >
                        重新核验冻结候选与产物
                      </button>
                    </div>
                    <div className="field-help">
                      只读取件：Android APK 与网页 ZIP 为同一冻结候选的独立收据，互不覆盖；网页 ZIP 需在独立 localhost 来源打开，不在 TEDA 同源运行。构建状态不表示试玩通过，也不改变验收、复核或签收决定。
                    </div>
                  </div>
                ) : null}

                {!canDeliveryRetest ? (
                  <div className="status-banner warn" role="status">
                    后台未开放独立副本复测接口（ui.tasks.delivery.retest）。
                  </div>
                ) : null}
                {!taskDetail.coding_sop.deliverable ? (
                  <div className="status-banner warn" role="status">
                    当前候选未形成可交付结论，独立副本复测不可用。
                  </div>
                ) : null}
                {!deliveryBinding ? (
                  <div className="status-banner warn" role="status">
                    缺少完整冻结候选绑定（运行、候选、补丁摘要），不能发起独立副本复测。
                  </div>
                ) : null}
                {deliveryUncertain ? (
                  <div
                    className="status-banner warn"
                    role="status"
                    aria-live="polite"
                    data-testid="delivery-pending"
                  >
                    <strong>验收未裁定：</strong>
                    {deliveryUncertain.reason}
                    不会自动重发或重跑，也不会据此标记通过或失败。
                    <div className="field-help">
                      请点击「核对复测结果（不重跑）」按原任务、原运行、原补丁与原验收摘要手动核对；
                      核对只读取同一后台结果，不新建复测或新开 L2。
                    </div>
                  </div>
                ) : null}
                {deliveryError && !previewOpen ? (
                  <div className="status-banner error" role="alert" data-testid="delivery-error">
                    {deliveryError}
                  </div>
                ) : null}
                {deliveryReport ? (
                  <div
                    className="suite-card"
                    data-testid="delivery-report"
                    role="status"
                    aria-live="polite"
                  >
                    <div className="suite-card-head">
                      <span>
                        {deliveryReportStaleReason ? '上次核验的报告（独立副本复测报告）' : '独立副本复测报告'}
                      </span>
                      <span className="badge accent">{deliveryReport.verdict || '未裁定'}</span>
                    </div>
                    {deliveryReportStaleReason ? (
                      <div className="status-banner warn">
                        上次核验的报告：以下保留原绑定、原报告与原时间，本次核对未重新核实。
                        {deliveryReportStaleReason}
                      </div>
                    ) : null}
                    <div className="field-help">
                      目标 <span className="mono">{deliveryReport.binding.goal_id || '-'}</span>
                      {deliveryReport.binding.goal_revision ? (
                        <>
                          {' '}
                          · 修订 <span className="mono">{deliveryReport.binding.goal_revision}</span>
                        </>
                      ) : null}{' '}
                      · 工程 <span className="mono">{deliveryReport.binding.workspace_ref || '-'}</span>
                      {' · '}运行 <span className="mono">{deliveryReport.binding.run}</span> · 候选{' '}
                      <span className="mono">{deliveryReport.binding.candidate_id}</span> · 补丁{' '}
                      <span className="mono">{deliveryReport.binding.patch_digest}</span>
                      {deliveryReport.binding.verifier_digest ? (
                        <>
                          {' '}
                          · 验收器{' '}
                          <span className="mono">{deliveryReport.binding.verifier_digest}</span>
                        </>
                      ) : null}
                      {deliveryReport.binding.apply_id ? (
                        <>
                          {' '}
                          · 应用标识{' '}
                          <span className="mono">{deliveryReport.binding.apply_id}</span>
                        </>
                      ) : null}
                    </div>
                    <div className="inspector-summary-strip">
                      <span className={`badge ${deliveryReport.scope_ok ? 'accent' : 'warn'}`}>
                        {deliveryReport.scope_ok ? '范围符合' : '范围不符'}
                      </span>
                      <span
                        className={`badge ${deliveryReport.source_untouched ? 'accent' : 'warn'}`}
                      >
                        {deliveryReport.source_untouched ? '原工程未改动' : '原工程可能被改动'}
                      </span>
                      <span className={`badge ${deliveryReport.reused_frozen_copy ? 'accent' : ''}`}>
                        {deliveryReport.reused_frozen_copy ? '复用冻结副本' : '新应用冻结副本'}
                      </span>
                    </div>
                    {deliveryReport.reason ? (
                      <div className="suite-card-reason">{deliveryReport.reason}</div>
                    ) : null}
                    <div className="field-help">
                      变更文件：
                      <span className="mono">
                        {(deliveryReport.changed_paths ?? []).join('、') || '无'}
                      </span>
                    </div>
                    <ul className="t55-event-list">
                      {(deliveryReport.checks ?? []).map((check, idx) => (
                        <li key={`${check.name}-${idx}`} className="t55-event-item">
                          <span className={`badge ${check.ok ? 'accent' : 'warn'}`}>
                            {check.ok ? '通过' : '未通过'}
                          </span>
                          <span className="t55-event-text">
                            {deliveryCheckLabel(check.name)}
                            {check.skipped ? `（${check.skipped}）` : ''}
                            {check.reason ? `：${check.reason}` : ''}
                            {check.truncated ? '（输出已截断）' : ''}
                          </span>
                        </li>
                      ))}
                    </ul>
                    <div className="field-help">
                      报告摘要：<span className="mono">{deliveryReport.report_digest}</span>
                      {deliveryReport.checks_digest ? (
                        <>
                          {' '}
                          · 检查摘要 <span className="mono">{deliveryReport.checks_digest}</span>
                        </>
                      ) : null}
                      {deliveryReport.at ? <> · 时间 {deliveryReport.at}</> : null}
                    </div>
                    <div className="inspector-summary-strip" style={{ marginTop: 8 }}>
                      <button
                        type="button"
                        className="btn btn-sm review-detail-trigger"
                        aria-haspopup="dialog"
                        disabled={!client || !canDeliveryPreview}
                        aria-disabled={deliveryLoading}
                        onClick={event => {
                          if (deliveryLoading) return;
                          event.currentTarget.focus({ preventScroll: true });
                          void loadDeliveryPreview();
                        }}
                        data-testid="delivery-preview-button"
                      >
                        {deliveryLoading && !deliveryInflight ? '读取中...' : '读取独立副本文件（只读，不重跑）'}
                      </button>
                    </div>
                  </div>
                ) : null}
                <NativeDialog open={previewOpen} title="独立副本文件" onClose={closeDeliveryPreview}
                  closeLabel="返回交付证据" size="wide" className="review-detail-dialog">
                  {deliveryError ? <p className="status-banner error" role="alert">{deliveryError}</p> : null}
                  {deliveryLoading ? <p role="status">正在读取独立副本…</p> : null}
                  {deliveryPreview ? (
                    <div data-testid="delivery-preview-list">
                      <p className="field-help">
                        独立副本文件（{deliveryPreview.total_files}）
                        {deliveryPreview.truncated ? ' · 已截断' : ''}
                      </p>
                      <div className="field-help">
                        预览只读，不会触发复测或重跑；文件内容来自本次实际应用的独立副本。
                      </div>
                      <ul className="t55-event-list">
                        {(deliveryPreview.files ?? []).map((file) => (
                          <li key={file.file_ref} className="t55-event-item">
                            <button
                              type="button"
                              className="btn btn-sm review-detail-trigger"
                              disabled={file.binary}
                              aria-disabled={deliveryLoading}
                              onClick={() => { if (!deliveryLoading) void readDeliveryFile(file); }}
                            >
                              <span className="mono">{file.rel_path}</span>
                            </button>
                            <span className={`badge ${file.in_allowed_scope ? 'accent' : 'warn'}`}>
                              {file.in_allowed_scope ? '范围内' : '范围外'}
                            </span>
                            <span className="badge">{file.changed ? '已变更' : '未变更'}</span>
                            {file.binary ? <span className="badge">二进制</span> : null}
                          </li>
                        ))}
                      </ul>
                    </div>
                  ) : null}
                  {deliveryFile && deliveryFileScope.current === deliveryScope ? (
                    <FrozenDeliveryFile key={`${deliveryScope}:${deliveryFile.file.file_ref}:${deliveryFile.file.sha256}`}
                      value={deliveryFile} />
                  ) : null}
                </NativeDialog>
              </section>

          ),
          billing: goal?.runs?.some(run => run.invocation_id) && client && instanceId &&
            capabilities?.functions.includes('ui.suite.billing.get') &&
            !capabilities.unavailable?.some(item => item.func_name === 'ui.suite.billing.get') && (
              <GoalSuiteBilling key={JSON.stringify([instanceId, goal.id, goal.revision])}
                client={client} goal={goal} instanceId={instanceId} />

          ),
          adjust: goal && taskDetail && steerSection && (
              <section className="inspector-section" aria-label="运行中调整与模型档位">
                <div className="inspector-section-head">
                  <h3>
                    <SwapOutlined aria-hidden="true" />
                    <span>补充要求与换模型</span>
                  </h3>
                </div>
                {steerSection}
              </section>

          ),
          budget: goal && taskDetail && budgetSection && (
              <section className="inspector-section" aria-label="任务预算与用量">
                <div className="inspector-section-head">
                  <h3>
                    <SlidersOutlined aria-hidden="true" />
                    <span>预算与用量（参考估算）</span>
                  </h3>
                </div>
                {budgetSection}
              </section>

          ),
          review: primaryReview ?? (reviewSupported && goal && client && instanceId && deliveryReview &&
            goal.suite?.suite_id !== PRESALES_SUIT_ID && (
              <DeliveryReviewPanel key={JSON.stringify([instanceId, goal.id, deliveryReview.taskId])}
                goal={goal} taskId={deliveryReview.taskId} context={{
                  client, instanceId, workspaceId: capabilities?.workspace?.workspace_id,
                  projectLabel: workspaceLabel || '本地工作区', canApply: canApplyBoard && canBoardApply,
                  canReadReport: Boolean(capabilities?.functions?.includes('ui.artifacts.get') &&
                    !capabilities.unavailable?.some(item => item.func_name === 'ui.artifacts.get')),
                  onBoardUpdate: deliveryReview.onBoardUpdate,
                }} />

          )),
          evidence: goal && (
            <section id={primaryReview ? undefined : 'workbench-delivery-evidence'} className="inspector-section" tabIndex={-1} aria-label="证据与交付物">
              <div className="inspector-section-head">
                <h3>
                  <CheckCircleOutlined aria-hidden="true" />
                  <span>证据与交付物</span>
                </h3>
              </div>

              {client && instanceId && capabilities?.workspace?.workspace_id &&
                capabilities.instance_id === instanceId && !capabilities.workspace.read_only &&
                hasBoardFunction(capabilities, OPTIMIZATION_OPPORTUNITIES) && (
                  <GoalOptimizationSection client={client} instanceId={instanceId}
                    workspaceId={capabilities.workspace.workspace_id} goal={goal} taskDetail={taskDetail}
                    canSelect={hasBoardFunction(capabilities, SELECT_OPTIMIZATION)} onPlanRetest={onPlanOptimizationRetest} />
                )}

              {goal.deliveries?.length ? (
                <div className="inspector-item-list">
                  {(() => {
                    const latestCodingVersion = Math.max(
                      0,
                      ...goal.deliveries
                        .filter((item) => isCodingDeliveryKind(item.kind))
                        .map((item) => item.version),
                    );
                    const latestPresalesVersion = Math.max(
                      0,
                      ...goal.deliveries
                        .filter((item) => isPresalesDeliveryKind(item.kind))
                        .map((item) => item.version),
                    );
                    const usableBrowserDriver =
                      interactionController?.availability.usableDrivers.find(
                        (drv) => drv.kind === 'browser',
                      ) ??
                      interactionController?.availability.usableDrivers.find(
                        (drv) => drv.kind === 'synthetic',
                      ) ??
                      null;
                    const usableDesktopDriver =
                      interactionController?.availability.usableDrivers.find(
                        (drv) => drv.kind === 'desktop',
                      ) ??
                      interactionController?.availability.usableDrivers.find(
                        (drv) => drv.kind === 'synthetic',
                      ) ??
                      null;

                    const deliveryCard = (d: BoardDelivery) => {
                      const withdrawnPresales = isPresalesDeliveryWithdrawn(d, goal.presales_check);
                      const withdrawDetail = presalesWithdrawnReason(d, goal.presales_check);
                      const matchedVer = interactionController
                        ? findDeliveryVerificationMatch(
                            d,
                            interactionController.deliveryVerifications,
                          )
                        : null;
                      const matchedReceipt =
                        matchedVer?.latest_receipt_id && interactionController
                          ? interactionController.receipts.find(
                              (r) => r.receipt_id === matchedVer.latest_receipt_id,
                            ) ?? null
                          : null;
                      const isPresalesDlv = isPresalesDeliveryKind(d.kind);
                      const isCodingDlv = !isPresalesDlv && isCodingDeliveryKind(d.kind);
                      const isLatestDlv =
                        matchedVer !== null
                          ? matchedVer.is_latest
                          : isPresalesDlv
                            ? d.version === latestPresalesVersion
                            : d.version === latestCodingVersion;
                      const effectiveOriginalStatus = withdrawnPresales ? 'withdrawn' : d.status;
                      const verDisplay = matchedVer
                        ? describeDeliveryVerificationStatus(matchedVer, matchedReceipt)
                        : null;
                      const canLaunchDeliveryVerify = Boolean(
                        interactionController &&
                          effectiveOriginalStatus === 'ready' &&
                          isLatestDlv &&
                          !withdrawnPresales,
                      );

                      return (
                        <div key={d.id} className="suite-card" data-delivery-card={`${d.id}@${d.version}`}>
                          <div className="suite-card-head">
                            <span className="suite-card-head-title">
                              {isPresalesDlv ? `客服草稿 v${d.version}` : `v${d.version} · ${d.kind}`}
                            </span>
                            <span className={`badge${withdrawnPresales ? ' warn' : ' accent'}`}>
                              {isPresalesDlv
                                ? presalesDeliveryLabel(d, withdrawnPresales)
                                : `原套件交付：${d.status_label || deliveryStatusLabel(d.status)}`}
                            </span>
                          </div>
                          <div className="field-help">
                            交付编号 <span className="mono">{d.id}</span>
                            {d.source_revision ? ` · 来源修订：${d.source_revision}` : ''}
                            {isLatestDlv ? ' · 最新版本' : ' · 旧版本'}
                          </div>
                          {!withdrawnPresales && d.summary &&
                            !(isPresalesDlv && (d.review?.status === 'accepted' || d.review?.status === 'returned')) ? (
                            <div className="suite-card-reason">
                              <ResourceLinksDisabled><ModelResponse text={sanitizePresalesUserText(d.summary)} /></ResourceLinksDisabled>
                            </div>
                          ) : null}

                          {interactionController ? (
                            <div className="ix-subblock" aria-label={`交付 ${d.id} 独立外部验证状态`}>
                              <div className="ix-scope-pills">
                                <span
                                  className={`badge${
                                    verDisplay?.tone === 'accent'
                                      ? ' accent'
                                      : verDisplay?.tone === 'warn'
                                        ? ' warn'
                                        : ''
                                  }`}
                                >
                                  外部验证：{verDisplay ? verDisplay.label : '尚未外部核验'}
                                </span>
                                {matchedVer?.preserves_suite_history ? (
                                  <span className="badge mono">
                                    套件调用 +{matchedVer.suite_call_count_delta}
                                  </span>
                                ) : null}
                              </div>

                              {matchedVer?.mismatch ? (
                                <div className="status-banner warn" role="status">
                                  外部核验不一致（不改写原套件交付）：
                                  {matchedVer.mismatch_reason || '证据与预期不符，已阻断后续动作。'}
                                </div>
                              ) : verDisplay?.caveat ? (
                                <div className="field-help">{verDisplay.caveat}</div>
                              ) : null}

                              <div className="ix-btn-row">
                                {canLaunchDeliveryVerify && isCodingDlv ? (
                                  <>
                                    <button
                                      type="button"
                                      className="btn btn-sm"
                                      disabled={
                                        !interactionController.availability.funcs.grant ||
                                        !usableBrowserDriver
                                      }
                                      onClick={() => {
                                        interactionController.prepareDeliveryGrant({
                                          mode: 'coding_preview',
                                          deliveryId: d.id,
                                          deliveryVersion: d.version,
                                          driverId: usableBrowserDriver?.id,
                                        });
                                        interactionController.openGrantDialog(
                                          usableBrowserDriver?.id ?? '',
                                        );
                                      }}
                                    >
                                      授权交付预览
                                    </button>
                                    <button
                                      type="button"
                                      className="btn btn-sm btn-soft"
                                      disabled={
                                        !interactionController.availability.funcs.propose ||
                                        !usableBrowserDriver
                                      }
                                      onClick={() => {
                                        interactionController.prepareDeliveryPropose({
                                          mode: 'coding_preview',
                                          deliveryId: d.id,
                                          deliveryVersion: d.version,
                                          driverId: usableBrowserDriver?.id,
                                        });
                                        interactionController.openProposeDialog(
                                          usableBrowserDriver?.id ?? '',
                                        );
                                      }}
                                    >
                                      核验交付预览
                                    </button>
                                  </>
                                ) : null}

                                {canLaunchDeliveryVerify && isPresalesDlv ? (
                                  <>
                                    <button
                                      type="button"
                                      className="btn btn-sm"
                                      disabled={
                                        !interactionController.availability.funcs.grant ||
                                        !usableDesktopDriver
                                      }
                                      onClick={() => {
                                        interactionController.prepareDeliveryGrant({
                                          mode: 'presales_practice',
                                          deliveryId: d.id,
                                          deliveryVersion: d.version,
                                          driverId: usableDesktopDriver?.id,
                                          practiceWindow: true,
                                        });
                                        interactionController.openGrantDialog(
                                          usableDesktopDriver?.id ?? '',
                                        );
                                      }}
                                    >
                                      授权练习窗口
                                    </button>
                                    <button
                                      type="button"
                                      className="btn btn-sm btn-soft"
                                      disabled={
                                        !interactionController.availability.funcs.propose ||
                                        !usableDesktopDriver
                                      }
                                      onClick={() => {
                                        interactionController.prepareDeliveryPropose({
                                          mode: 'presales_practice',
                                          deliveryId: d.id,
                                          deliveryVersion: d.version,
                                          driverId: usableDesktopDriver?.id,
                                          action: 'input',
                                        });
                                        interactionController.openProposeDialog(
                                          usableDesktopDriver?.id ?? '',
                                        );
                                      }}
                                    >
                                      填入练习窗口
                                    </button>
                                  </>
                                ) : null}

                                {matchedReceipt ? (
                                  <button
                                    type="button"
                                    className="btn btn-sm"
                                    onClick={() =>
                                      interactionController.openReceiptDialog(matchedReceipt)
                                    }
                                  >
                                    查看外部核验回执
                                  </button>
                                ) : null}
                              </div>
                            </div>
                          ) : null}

                          {withdrawnPresales ? (
                            <div className="status-banner warn" role="status">
                              该客服草稿已撤回，旧正文与逐款依据已隐藏且不可沿用。
                              {`原因：${sanitizePresalesUserText(withdrawDetail)}`}
                            </div>
                          ) : (
                            <>
                              <div className="field-help">依据条数：{d.evidence_count}</div>
                              {d.draft || d.evidence?.length || d.pending_checks?.length || d.source_note ? (
                                <InspectorDetail scope={JSON.stringify([goalScope, d.id, d.version, d.source_digest, d.source_revision])}
                                  label="检查交付物草稿与来源依据" title="交付物草稿与来源依据">
                                  {() => <div className="t55-source-body">
                                    {d.draft ? <pre className="artifact-viewer">{d.draft}</pre> : null}
                                    {d.source_note ? (
                                      <div className="field-help">来源说明：{d.source_note}</div>
                                    ) : null}
                                    {d.pending_checks?.length ? (
                                      <div className="field-help">待核对项：{d.pending_checks.join('；')}</div>
                                    ) : null}
                                    {d.evidence?.length ? (
                                      <ul className="t55-event-list">
                                        {d.evidence.map((ev, idx) => (
                                          <li key={`${ev.source}-${ev.ref_id ?? idx}`} className="t55-event-item">
                                            <span className={`badge${ev.verified ? ' accent' : ' warn'}`}>
                                              {ev.verified ? '已核实' : '待核实'}
                                            </span>
                                            <span className="t55-event-text">
                                              <strong>{ev.source}</strong>
                                              {ev.ref_id ? ` (${ev.ref_id})` : ''}
                                              {ev.snippet ? `：${ev.snippet}` : ''}
                                            </span>
                                          </li>
                                        ))}
                                      </ul>
                                    ) : null}
                                  </div>}
                                </InspectorDetail>
                              ) : null}
                            </>
                          )}
                        </div>
                      );
                    };
                    if (!presalesDraft) return goal.deliveries.map(deliveryCard);
                    const history = goal.deliveries.filter(item => item !== presalesDraft)
                      .sort((a, b) => b.version - a.version);
                    return <>
                      {deliveryCard(presalesDraft)}
                      {history.length > 0 && <details key={presalesDraft.id} className="inspector-disclosure">
                        <summary>历史交付（{history.length}）</summary>
                        {history.map(deliveryCard)}
                      </details>}
                    </>;
                  })()}
                </div>
              ) : (
                <div className="field-help" data-testid="goal-delivery-status">
                  {taskDetail?.stage === 'verification_failed' || taskDetail?.verification?.verdict === 'rejected'
                    ? '本次运行未形成可交付版本。独立验收结果已记录在任务详情。'
                    : '当前目标暂无交付物。'}
                </div>
              )}

              {goal.scores?.length ? (
                <div className="inspector-item-list">
                  <div className="prop-label">评分记录</div>
                  {goal.scores.map((sc) => (
                    <div key={sc.id} className="suite-card">
                      <div className="suite-card-head">
                        <span>
                          {sc.delivery_version ? `v${sc.delivery_version} · ` : ''}
                          {sc.rater_label || sc.rater_kind}
                        </span>
                        <span className="badge">
                          {sc.skipped ? '已跳过（不记零）' : `${sc.value ?? '-'} 分`}
                        </span>
                      </div>
                      {sc.scale_label ? <div className="field-help">量表：{sc.scale_label}</div> : null}
                      {sc.comment ? <div className="suite-card-reason">{sc.comment}</div> : null}
                    </div>
                  ))}
                </div>
              ) : null}
            </section>

          ),
          browser: goal && interactionController && (
            <div id="workbench-interaction-tools" tabIndex={-1}>
              {interactionController.availability.capabilityKnown && !interactionController.availability.executionAvailable &&
                <div className="status-banner warn">浏览器与桌面操作当前不可执行。</div>}
              <InteractionInspectorSection goal={goal} controller={interactionController} />
            </div>
          ),
          reply: client && instanceId && presalesWorkflow && (
                <PresalesWorkflowSection
                  key={presalesWorkflow.firstReply?.opening?.goal_id ?? presalesWorkflow.firstReply?.goalId ?? goal?.id ?? ''}
                  {...presalesWorkflow}
                  client={client}
                  instanceId={instanceId}
                  capabilitiesPresales={capabilities?.presales}
                  goal={goal}
                  canBoardApply={canBoardApply}
                />

          ),
          store: client && instanceId && (storeSummary ?? (
              <PresalesInspectorSection
                client={client}
                instanceId={instanceId}
                capabilities={capabilities}
                onInstanceMismatch={onInstanceMismatch}
                onPresalesChanged={onPresalesChanged}
                onDialogOpenChange={onPresalesDialogOpenChange}
              />

          )),
          workspace: <>
        <section className="inspector-section instance-detail-block">
          <div className="inspector-section-head">
            <h3>
              <InfoCircleOutlined aria-hidden="true" />
              <span>工作区与实例</span>
            </h3>
          </div>
          <div className="prop-list">
            <div className="prop-item inline">
              <span className="prop-label">当前工作区</span>
              <span className="prop-value">{resolvedWorkspaceLabel}</span>
            </div>
            {instanceId ? (
              <div className="prop-item">
                <span className="prop-label">实例编号</span>
                <span className="instance-id-value" title={instanceId}>
                  {instanceId}
                </span>
              </div>
            ) : null}
          </div>
        </section>

            {!goal && <section className="inspector-section">
              <h3><AppstoreOutlined aria-hidden="true" />查看目标</h3>
              <div className="field-help">在导航中选择或新建目标后，可在此查看套件、任务、待处理事项与交付记录。</div>
            </section>}
          </>,
        }} />
    </aside>
  );
}
