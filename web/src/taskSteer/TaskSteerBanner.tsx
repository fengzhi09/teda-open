import {
  EditOutlined,
  EyeOutlined,
  ReloadOutlined,
  SafetyCertificateOutlined,
  StopOutlined,
  SwapOutlined,
} from '@ant-design/icons';
import type { TaskDetailOut } from '../api/types';
import { hasUnconfirmedTaskStop, isTaskTerminalStage, taskStageLabel, verificationVerdictLabel } from '../t55/pendingUtils';
import {
  steerAcceptanceStatusLabel,
  steerPriorityLabel,
  steerReviewStatusLabel,
  steerTimingLabel,
} from './taskSteerUtils';
import type { TaskSteerController } from './useTaskSteerController';
import './taskSteer.css';

export interface TaskSteerBannerProps {
  taskDetail: TaskDetailOut | null;
  boardStage?: string;
  onViewRun: () => void;
  composerText: string;
  controller: TaskSteerController;
  onOpenSteerDialog: (initialAddition?: string) => void;
  onOpenEditPending: () => void;
  onOpenCancelPending: () => void;
  onOpenReviewDialog?: () => void;
}

/**
 * 主对话区活动长任务操作区分条（T67/T71）：
 * 清晰区分三类用户意图：
 * 1) 目标干预（补充要求 / 换模型，结构化预览+显式确认，不打断原输入保留草稿）；
 * 2) 只读查进度（立即同步状态/事件，零模型调用，不发消息不改草稿）；
 * 3) 普通消息 / 普通排队（下方输入框回车或“发送/加入队列”）。
 */
export function TaskSteerBanner({
  taskDetail,
  boardStage,
  onViewRun,
  composerText,
  controller,
  onOpenSteerDialog,
  onOpenEditPending,
  onOpenCancelPending,
  onOpenReviewDialog,
}: TaskSteerBannerProps) {
  if (!taskDetail && !boardStage) return null;

  const stage = taskDetail?.stage ?? boardStage;
  const terminal = isTaskTerminalStage(stage);
  const stopUnconfirmed = hasUnconfirmedTaskStop(taskDetail);
  const verdict = taskDetail?.verification?.verdict;
  const rejected = stage === 'verification_failed' || (terminal && verdict === 'rejected');
  const stageLabel = stopUnconfirmed ? '停止未确认'
    : rejected ? '独立验收未通过'
      : terminal && verdict === 'verified' && stage === 'succeeded' ? verificationVerdictLabel(verdict)
        : taskStageLabel(stage);
  const steer = terminal ? undefined : taskDetail?.steer;
  const pending = steer?.pending;
  const review = steer?.acceptance?.review;
  const isPendingReview = stage === 'pending_review' && Boolean(review);
  const priorityAction = steer?.priority_action || '';
  const priorityLabel = steerPriorityLabel(priorityAction);
  const canOpenSteer =
    Boolean(taskDetail) && !terminal && !isPendingReview &&
    !priorityAction &&
    controller.availability.preview &&
    controller.availability.confirm &&
    (steer ? steer.can_steer || Boolean(steer.can_dispatch) : true);

  return (
    <div
      className={`ts-chat-bar${isPendingReview ? ' is-review' : ''}`}
      role="region"
      aria-label={isPendingReview ? '冻结候选待人工复核与只读查进度' : '本次运行进度'}
      data-testid="task-steer-chat-bar"
    >
      <div className="ts-chat-bar-meta">
        <strong className={`badge ${isPendingReview || rejected || stopUnconfirmed ? 'warn' : 'accent'}`}
          role="status" data-testid="current-task-stage">
          {isPendingReview ? '待人工复核（非执行审批）' : stageLabel}
        </strong>
        {rejected ? <span className="ts-chat-bar-hint">本次运行未形成可交付版本。</span> : null}
        {isPendingReview ? (
          <span className="ts-chat-bar-hint">冻结候选等待补断言复验或人工核准/驳回。下方输入仍发普通消息给顾问。</span>
        ) : null}
      </div>

      {isPendingReview && review ? (
        <div className="ts-chat-bar-sub warn" role="status" data-testid="ts-chat-bar-review-info">
          冻结候选 <span className="mono">{review.candidate_id}</span> ·{' '}
          {steerReviewStatusLabel(review.status)} · 尚有{' '}
          {review.unverified_items?.length ?? steer?.acceptance?.unverified_items?.length ?? 0} 项未核实补充要求
          {review.machine_passed ? '（既有机器检查已通过）' : '（机器检查未通过，禁止人工转绿）'}
        </div>
      ) : null}

      {priorityLabel ? (
        <div className="ts-chat-bar-sub warn" role="status">
          {priorityLabel}（暂停/恢复/停止/预算按原控制入口处理）
        </div>
      ) : null}

      {pending ? (
        <div className="ts-chat-bar-sub" role="status">
          排队待生效调整 <span className="mono">{pending.steer_id}</span>（
          {pending.staged_for_replan_dispatch ? '等待显式重规划派发' : steerTimingLabel(pending.effective_timing)}
          {pending.diff.acceptance
            ? ` · ${steerAcceptanceStatusLabel(pending.diff.acceptance.status)}${
                pending.diff.acceptance.assertions?.length
                  ? ` ${pending.diff.acceptance.assertions.length} 条`
                  : ''
              }`
            : ''}
          ）{pending.diff.goal.addition ? `：${pending.diff.goal.addition}` : ''}
        </div>
      ) : null}

      <div className="ts-chat-bar-actions">
        {isPendingReview && taskDetail ? (
          <button
            type="button"
            className="btn btn-sm btn-primary"
            disabled={controller.reviewSubmitting}
            onClick={() =>
              onOpenReviewDialog
                ? onOpenReviewDialog()
                : controller.openReview({ taskId: taskDetail.task_id })
            }
          >
            <SafetyCertificateOutlined aria-hidden="true" />
            <span>打开冻结候选复核</span>
          </button>
        ) : null}

        <button
          type="button"
          className="btn btn-sm"
          disabled={controller.checkingProgress}
          onClick={() => void controller.checkProgressReadOnly()}
        >
          <EyeOutlined aria-hidden="true" />
          <span>{controller.checkingProgress ? '查询中...' : '只读查进度'}</span>
        </button>

        {terminal && taskDetail ? (
          <button type="button" className="btn btn-sm btn-ghost" onClick={onViewRun}>
            查看运行结果
          </button>
        ) : null}

        {canOpenSteer ? (
          <button
            type="button"
            className="btn btn-sm btn-soft"
            disabled={controller.submitting}
            onClick={() => onOpenSteerDialog(composerText.trim() || undefined)}
          >
            <SwapOutlined aria-hidden="true" />
            <span>
              {composerText.trim() ? '按当前草稿补充要求 / 换模型' : '补充要求 / 换模型'}
            </span>
          </button>
        ) : !terminal && taskDetail && !isPendingReview && !controller.availability.preview && !pending ? (
          <span className="field-help">
            当前后台未开放运行中调整（仅支持只读查进度与普通排队）
          </span>
        ) : null}

        {pending && controller.availability.edit && steer?.can_edit && !priorityAction ? (
          <button
            type="button"
            className="btn btn-sm"
            disabled={controller.submitting}
            onClick={onOpenEditPending}
          >
            <EditOutlined aria-hidden="true" />
            <span>编辑待生效</span>
          </button>
        ) : null}

        {pending && controller.availability.cancel && steer?.can_cancel && !priorityAction ? (
          <button
            type="button"
            className="btn btn-sm btn-ghost"
            disabled={controller.submitting}
            onClick={onOpenCancelPending}
          >
            <StopOutlined aria-hidden="true" />
            <span>撤回待生效</span>
          </button>
        ) : null}

        {pending || isPendingReview ? (
          <button
            type="button"
            className="btn btn-sm btn-ghost"
            disabled={controller.refreshing || controller.reviewRefreshing}
            onClick={() =>
              void (isPendingReview
                ? controller.refreshReviewCrossClient()
                : controller.refreshCrossClient())
            }
          >
            <ReloadOutlined aria-hidden="true" />
            <span>
              {controller.refreshing || controller.reviewRefreshing ? '核对中...' : '跨端核对'}
            </span>
          </button>
        ) : null}
      </div>
    </div>
  );
}
