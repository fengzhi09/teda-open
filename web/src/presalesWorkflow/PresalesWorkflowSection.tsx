import { useCallback, useEffect, useRef, useState } from 'react';
import { FileTextOutlined, ReloadOutlined } from '@ant-design/icons';
import type { TedaWebClient } from '../api/client';
import type { PresalesOpening } from '../api/presalesOpening';
import type { BoardGoal, BoardOut, PresalesCapabilities } from '../api/types';
import type { GoalsStartPresalesOut } from '../goalStart/types';
import type { PresalesReplyRef } from './presalesReplyRead';
import type { LiveReadOnlyCheckResult } from '../hooks/useTaskLiveSync';
import { QuestionDialog } from '../components/QuestionDialog';
import { useQuestionController } from '../hooks/useQuestionController';
import { PresalesWorkflowDialog } from './PresalesWorkflowDialog';
import { usePresalesWorkflowController } from './usePresalesWorkflowController';
import {
  describePresalesGoalSummaryStatus,
  detectPresalesEscalation,
  isPresalesDeliveryWithdrawn,
  latestPresalesDelivery,
  presalesDeliveryLabel,
  PRESALES_SUIT_ID,
  resolveEffectiveDeliveryCheck,
  sanitizePresalesUserText,
} from './presalesWorkflowUtils';
import './presalesWorkflow.css';

export interface PresalesWorkflowSectionProps {
  client: TedaWebClient;
  instanceId: string;
  capabilitiesPresales?: PresalesCapabilities;
  canBoardApply: boolean;
  goal: BoardGoal | null;
  /** 仅 L3 传入当前实例、工程和目标下尚未发送的主框文字。 */
  composerWords?: string;
  openOnEnable?: boolean;
  onOpenReview?: () => void;
  /** 来自任务确认（ui.goals.start）的同目标最近一次结构化结果（如无匹配），保证主界面与弹窗一致 */
  initialResult?: GoalsStartPresalesOut | null;
  firstReply?: { opening?: PresalesOpening; goalId?: string; goalRevision: number; autoOpen: boolean; formalRef?: PresalesReplyRef | null };
  workspaceId?: string;
  configRevision?: string;
  presalesAccess?: { formalAvailable: boolean; mode: string; authorized: boolean };
  onAutoOpen?: (receiptKey: string) => void;
  onResultChange?: (goalId: string, out: GoalsStartPresalesOut | null) => void;
  onBoardUpdate: (board: BoardOut) => void;
  onReadOnlySync: (options?: { forceBoardGet?: boolean }) => Promise<LiveReadOnlyCheckResult>;
  onNotice: (message: string) => void;
  onInstanceMismatch: (observedInstanceId: string) => void;
  onDialogOpenChange?: (open: boolean) => void;
  onOpenScoreQuestion?: (goal: BoardGoal) => void;
  /** 未建目标时的入口：打开任务确认，由用户选择客服套件并录入条件后明确发起 */
  onOpenGoalStart?: () => void;
  fallbackFocusRef?: React.RefObject<HTMLElement | null>;
}

/**
 * B16 T62 客服草稿独立入口（挂在 InspectorPanel，与 T61 资料管理分开）：
 * - 未建目标：提示先在任务确认中选择客服套件并录入条件；本区不替用户创建目标；
 * - 已建客服目标：展示真实状态（待补条件 / 待人工复核与评分 / 无匹配 / 草稿已撤回 / 待审），
 *   打开工作流弹窗就地答复、发起、重开与查看来源。
 */
export function PresalesWorkflowSection({
  client,
  instanceId,
  capabilitiesPresales,
  canBoardApply,
  goal,
  composerWords,
  openOnEnable,
  onOpenReview,
  initialResult = null,
  firstReply,
  workspaceId,
  configRevision,
  presalesAccess,
  onAutoOpen,
  onResultChange,
  onBoardUpdate,
  onReadOnlySync,
  onNotice,
  onInstanceMismatch,
  onDialogOpenChange,
  onOpenScoreQuestion,
  onOpenGoalStart,
  fallbackFocusRef,
}: PresalesWorkflowSectionProps) {
  const [open, setOpen] = useState(Boolean(firstReply?.autoOpen));
  const triggerRef = useRef<HTMLButtonElement | null>(null);
  const awaitingBoard = Boolean(firstReply && (!goal || goal.revision < firstReply.goalRevision));
  const presalesGoal = !awaitingBoard && goal?.suite?.suite_id === PRESALES_SUIT_ID ? goal : null;
  const isPresalesGoal = Boolean(presalesGoal);
  const workflowResult = presalesGoal || awaitingBoard ? initialResult : null;
  const controller = usePresalesWorkflowController({
    client,
    sessionInstanceId: instanceId,
    canBoardApply,
    open,
    liveGoal: presalesGoal,
    composerWords,
    capabilitiesPresales,
    initialResult: workflowResult,
    onResultChange,
    onBoardUpdate,
    onReadOnlySync,
    onNotice,
    onInstanceMismatch,
  });

  const score = useQuestionController({
    client, sessionInstanceId: instanceId, workspaceId, canBoardApply, liveGoal: presalesGoal,
    onBoardUpdate, onReadOnlySync, onNotice, onInstanceMismatch,
  });
  const setDialog = useCallback(
    (next: boolean) => {
      setOpen(next);
      onDialogOpenChange?.(next);
    },
    [onDialogOpenChange],
  );
  const openingCommand = firstReply?.autoOpen
    ? (firstReply.opening?.command_id ?? `goal:${firstReply.goalId ?? firstReply.goalRevision}`) : openOnEnable && presalesGoal ? presalesGoal.id : undefined;
  useEffect(() => {
    if (openingCommand) {
      setDialog(true);
      onAutoOpen?.(openingCommand);
    }
  }, [openingCommand, onAutoOpen, setDialog]);
  useEffect(() => () => onDialogOpenChange?.(false), [onDialogOpenChange]);

  const delivery = isPresalesGoal ? latestPresalesDelivery(goal) : null;
  const effectiveResult = isPresalesGoal ? (controller.result ?? initialResult ?? null) : null;
  const effectiveCheck = isPresalesGoal
    ? resolveEffectiveDeliveryCheck(goal, controller.deliveryCheck)
    : null;
  const withdrawn = Boolean(delivery && isPresalesDeliveryWithdrawn(delivery, effectiveCheck));
  const summary = describePresalesGoalSummaryStatus(isPresalesGoal ? goal : null, effectiveResult);
  const escalation = isPresalesGoal ? detectPresalesEscalation(goal) : null;

  return (
    <section id="workbench-presales-workflow-section" className="inspector-section" aria-label="客服草稿">
      <div className="inspector-section-head">
        <h3>
          <FileTextOutlined aria-hidden="true" />
          <span>客服草稿</span>
        </h3>
        <span className={`ps-badge${summary.badgeTone ? ` ${summary.badgeTone}` : ''}`}>
          {summary.badgeText}
        </span>
      </div>
      <div className="ps-inspector-summary">
        {escalation && escalation.kind === 'emotional' ? (
          <div
            className="ps-escalation-banner"
            role="status"
            aria-live="polite"
            aria-label="建议人工尽早介入预警"
            data-testid="presales-escalation-banner"
          >
            <div className="ps-escalation-title">🧡 建议人工尽早介入（情绪/反复未解预警）</div>
            <div className="ps-escalation-row">
              <strong>触发原因：</strong>
              <span>{sanitizePresalesUserText(escalation.reason)}</span>
            </div>
            <div className="ps-escalation-row">
              <strong>已提取需求摘要（避免人工重问）：</strong>
              <span>{escalation.demandSummary}</span>
            </div>
            <div className="ps-escalation-reply">
              <strong>建议安抚交接话术（仅供人工审阅修改后手动发送，绝不自动外发）：</strong>
              <p className="ps-escalation-reply-text">{escalation.suggestedCalmReply}</p>
            </div>
          </div>
        ) : null}
        <div className="ps-inspector-headline">{summary.headline}</div>
        <div className="ps-inspector-detail">{summary.detail}</div>
        {isPresalesGoal && delivery ? (
          <div className="prop-list">
            <div className="prop-item inline">
              <span className="prop-label">草稿版本</span>
              <span className="prop-value">
                v{delivery.version} · {presalesDeliveryLabel(delivery, withdrawn)}
              </span>
            </div>
            <div className="prop-item inline">
              <span className="prop-label">来源修订</span>
              <span className="prop-value">{delivery.source_revision || '未知'}</span>
            </div>
          </div>
        ) : null}
        {isPresalesGoal && withdrawn ? (
          <div className="status-banner warn" role="status" aria-live="polite">
            {sanitizePresalesUserText(
              effectiveCheck?.summary ||
                effectiveCheck?.reason ||
                delivery?.summary ||
                '价格、库存、资料修订或授权已变化，旧草稿已撤回且不可沿用。',
            )}
          </div>
        ) : null}
        <div className="ps-btn-row">
          {isPresalesGoal ? (
            <button
              ref={triggerRef}
              type="button"
              className="btn btn-sm btn-primary"
              aria-haspopup="dialog"
              onClick={() => setDialog(true)}
            >
              <span>打开客服草稿工作流</span>
            </button>
          ) : (
            <button
              ref={triggerRef}
              type="button"
              className="btn btn-sm btn-primary"
              disabled={!onOpenGoalStart}
              onClick={() => onOpenGoalStart?.()}
            >
              <span>{onOpenGoalStart ? '进入客服咨询或存为目标' : '请先选择客服目标'}</span>
            </button>
          )}
          <button
            type="button"
            className="btn btn-sm btn-ghost"
            disabled={!isPresalesGoal || !canBoardApply}
            onClick={() => void onReadOnlySync({ forceBoardGet: true })}
          >
            <ReloadOutlined aria-hidden="true" />
            <span>刷新目标状态</span>
          </button>
        </div>
      </div>
      <PresalesWorkflowDialog
        client={client}
        instanceId={instanceId}
        open={open}
        goal={presalesGoal}
        composerWords={composerWords}
        firstReply={firstReply?.opening}
        formalRef={firstReply?.formalRef ?? null}
        workspaceId={workspaceId}
        configRevision={configRevision}
        presalesAccess={presalesAccess}
        startResult={firstReply ? workflowResult : undefined}
        controller={controller}
        onClose={() => setDialog(false)}
        onOpenReview={onOpenReview}
        onOpenScoreQuestion={(g, question) => {
          setDialog(false);
          if (onOpenScoreQuestion) onOpenScoreQuestion(g);
          else score.openQuestion(g, question);
        }}
        fallbackFocusRef={fallbackFocusRef ?? triggerRef}
      />
      {score.open && <QuestionDialog
        open binding={score.binding} liveGoal={presalesGoal} liveValidation={score.liveValidation}
        submitting={score.submitting} verifying={score.verifying} uncertain={score.uncertain}
        errorMessage={score.errorMessage} onClose={score.closeQuestion}
        onSubmitAnswer={score.submitAnswer} onSubmitCancel={score.submitCancel}
        onVerifyReadOnly={() => void score.verifyReadOnly()}
        onRetryUncertainSameCommand={score.retryUncertainSameCommand}
      />}
    </section>
  );
}
