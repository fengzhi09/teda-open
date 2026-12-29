import {
  EditOutlined,
  ExclamationCircleOutlined,
  ReloadOutlined,
  SafetyCertificateOutlined,
  StopOutlined,
  SwapOutlined,
} from '@ant-design/icons';
import type { TaskDetailOut } from '../api/types';
import { isTaskTerminalStage, verificationSourceLabel } from '../t55/pendingUtils';
import {
  formatAssertionSummary,
  formatProfileLabel,
  steerAcceptanceStatusLabel,
  steerPriorityLabel,
  steerReviewStatusLabel,
  steerStatusLabel,
  steerTimingLabel,
} from './taskSteerUtils';
import type { TaskSteerController } from './useTaskSteerController';
import './taskSteer.css';

export interface TaskSteerPanelProps {
  taskDetail: TaskDetailOut | null;
  controller: TaskSteerController;
}

/**
 * 任务详情栏中的“运行中调整与模型档位”区块：
 * - 展示当前生效档位/模型、排队待生效调整（可编辑/撤回/跨端刷新核对）、最近已生效记录与保留证据；
 * - 后台未开放能力或处于优先控制态时清晰说明原因，不伪造控件。
 */
export function TaskSteerPanel({ taskDetail, controller }: TaskSteerPanelProps) {
  if (!taskDetail) return null;

  const { availability, refreshing, submitting } = controller;
  const steer = taskDetail.steer;
  const terminal = isTaskTerminalStage(taskDetail.stage);
  const priorityAction = steer?.priority_action || '';
  const priorityLabel = steerPriorityLabel(priorityAction);

  if (terminal && !steer) return null;

  if (!availability.preview && !steer) {
    return (
      <div className="field-help" data-testid="ts-panel-unavailable">
        运行中调整：当前后台未开放补充要求与换模型能力
        {availability.unavailableReasons['ui.tasks.steer.preview']
          ? `（${availability.unavailableReasons['ui.tasks.steer.preview']}）`
          : ''}
        。
      </div>
    );
  }

  const effectiveProfile = steer?.effective_profile ?? {
    profile_ref: taskDetail.profile_ref,
    model: taskDetail.model,
    network: false,
    available: true,
  };
  const pending = steer?.pending;
  const acceptance = steer?.acceptance;
  const review = acceptance?.review;
  const isPendingReview = taskDetail.stage === 'pending_review' && Boolean(review);
  const lastApplied = steer?.last_applied;
  const priorEvidence = steer?.prior_evidence ?? [];

  const canStartNew =
    !terminal &&
    !isPendingReview &&
    !priorityAction &&
    availability.preview &&
    availability.confirm &&
    (steer ? steer.can_steer || Boolean(steer.can_dispatch) : true);

  return (
    <div className="ts-panel" data-testid="task-steer-panel">
      <div className="ts-panel-row">
        <span>当前生效档位 / 模型</span>
        <span className="mono">{formatProfileLabel(effectiveProfile)}</span>
      </div>

      {!terminal && priorityLabel ? (
        <div className="status-banner warn" role="status">
          <ExclamationCircleOutlined aria-hidden="true" /> {priorityLabel}
        </div>
      ) : null}

      {!terminal && steer?.blocked_reason && !priorityLabel ? (
        <div className="field-help" role="status">
          状态说明：{steer.blocked_reason}
        </div>
      ) : null}

      {acceptance && (acceptance.status !== 'not_required' || review) ? (
        <div
          className={`ts-pending-card${isPendingReview ? ' is-review' : ''}`}
          data-testid="ts-panel-acceptance"
        >
          <div className="ts-pending-head">
            <span className={`badge ${isPendingReview ? 'warn' : 'accent'}`}>
              {steerAcceptanceStatusLabel(acceptance.status)}
            </span>
            {review ? (
              <span className="badge">{steerReviewStatusLabel(review.status)}</span>
            ) : null}
            {review?.source ? (
              <span className="badge">{verificationSourceLabel(review.source)}</span>
            ) : null}
          </div>
          {acceptance.summary ? (
            <div className="ts-pending-meta">{acceptance.summary}</div>
          ) : null}
          {acceptance.assertions?.length ? (
            <div className="ts-pending-text">
              已绑定声明式断言（{acceptance.assertions.length} 条）：
              {acceptance.assertions.map(formatAssertionSummary).join('；')}
            </div>
          ) : null}
          {review ? (
            <div className="ts-pending-meta mono">
              候选 {review.candidate_id} · 补丁 {review.patch_digest.slice(0, 18)}
              {review.goal_revision ? ` · 目标修订 ${review.goal_revision}` : ''}
            </div>
          ) : null}
          {review ? (
            <div className="ts-panel-actions">
              <button
                type="button"
                className={`btn btn-sm ${isPendingReview ? 'btn-primary' : ''}`}
                disabled={controller.reviewSubmitting}
                onClick={() => controller.openReview({ taskId: taskDetail.task_id })}
              >
                <SafetyCertificateOutlined aria-hidden="true" />
                <span>{isPendingReview ? '打开冻结候选复核' : '查看冻结候选复核记录'}</span>
              </button>
            </div>
          ) : null}
        </div>
      ) : null}

      {pending ? (
        <div className="ts-pending-card" data-testid="ts-panel-pending">
          <div className="ts-pending-head">
            <span className="badge accent">{steerStatusLabel(pending.status)}</span>
            <span className="mono">{pending.steer_id}</span>
            {pending.edit_count ? (
              <span className="badge">已改 {pending.edit_count} 次</span>
            ) : null}
          </div>
          <div className="ts-pending-meta">
            预计生效点：{pending.staged_for_replan_dispatch ? '等待显式重规划派发' : steerTimingLabel(pending.effective_timing)}
            {pending.safe_point ? `（${pending.safe_point}）` : ''}
          </div>
          {pending.diff.goal.changed ? (
            <div className="ts-pending-text">
              补充：{pending.diff.goal.addition || pending.diff.goal.after_goal}
            </div>
          ) : null}
          {pending.diff.acceptance ? (
            <div className="ts-pending-meta">
              补充验收：{steerAcceptanceStatusLabel(pending.diff.acceptance.status)}
              {pending.diff.acceptance.assertions?.length
                ? `（${pending.diff.acceptance.assertions.length} 条）`
                : ''}
            </div>
          ) : null}
          {pending.diff.profile.changed ? (
            <div className="ts-pending-text">
              档位：{formatProfileLabel(pending.diff.profile.before)} -&gt;{' '}
              {formatProfileLabel(pending.diff.profile.after)}
            </div>
          ) : null}
          <div className="ts-panel-actions">
            {availability.edit && steer?.can_edit && !priorityAction ? (
              <button
                type="button"
                className="btn btn-sm"
                disabled={submitting}
                onClick={() => controller.openEdit(pending)}
              >
                <EditOutlined aria-hidden="true" />
                <span>编辑待生效调整</span>
              </button>
            ) : null}
            {availability.cancel && steer?.can_cancel && !priorityAction ? (
              <button
                type="button"
                className="btn btn-sm btn-ghost"
                disabled={submitting}
                onClick={() => controller.openCancel(pending)}
              >
                <StopOutlined aria-hidden="true" />
                <span>撤回调整</span>
              </button>
            ) : null}
            <button
              type="button"
              className="btn btn-sm btn-ghost"
              disabled={refreshing}
              onClick={() => void controller.refreshCrossClient()}
            >
              <ReloadOutlined aria-hidden="true" />
              <span>{refreshing ? '核对中...' : '跨端核对'}</span>
            </button>
          </div>
        </div>
      ) : null}

      {lastApplied ? (
        <div className="ts-panel-row">
          <span>最近已生效</span>
          <span className="mono">
            {lastApplied.steer_id}
            {lastApplied.applied_revision ? ` · r${lastApplied.applied_revision}` : ''}
          </span>
        </div>
      ) : null}

      {priorEvidence.length > 0 ? (
        <div className="field-help">
          已保留 {priorEvidence.length} 条重规划前交付/验收证据（不丢失历史记录）。
        </div>
      ) : null}

      {controller.driftNotice ? (
        <div className="field-help" role="status" aria-live="polite">
          {controller.driftNotice}
        </div>
      ) : null}

      <div className="ts-panel-actions">
        {canStartNew ? (
          <button
            type="button"
            className="btn btn-sm"
            disabled={submitting}
            onClick={() => controller.openCreate()}
          >
            <SwapOutlined aria-hidden="true" />
            <span>{pending ? '按新方案调整 / 派发' : '补充要求 / 换模型'}</span>
          </button>
        ) : null}
        {!pending ? (
          <button
            type="button"
            className="btn btn-sm btn-ghost"
            disabled={refreshing}
            onClick={() => void controller.refreshCrossClient()}
          >
            <ReloadOutlined aria-hidden="true" />
            <span>{refreshing ? '核对中...' : '跨端刷新核对'}</span>
          </button>
        ) : null}
      </div>
    </div>
  );
}
