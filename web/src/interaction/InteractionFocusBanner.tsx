import {
  CheckCircleOutlined,
  DesktopOutlined,
  ExclamationCircleOutlined,
  GlobalOutlined,
  ReloadOutlined,
  SafetyCertificateOutlined,
  StopOutlined,
} from '@ant-design/icons';
import type {
  BoardGoal,
  InteractionProposal,
  InteractionReceipt,
} from '../api/types';
import {
  actionLabel,
  type AwaitingReceiptProposal,
  awaitingReceiptStageLabel,
  deliveryModeShortLabel,
  effectStatusLabel,
  formatControlDisplay,
  formatTargetDisplay,
  receiptNeedsReconcile,
  receiptStatusLabel,
  scopeLabel,
  sideEffectLabel,
  stopStateLabel,
} from './interactionUtils';
import type { UncertainInteractionCommand } from './useInteractionController';

export interface InteractionFocusBannerProps {
  goal: BoardGoal;
  pendingProposals: InteractionProposal[];
  awaitingReceiptProposals?: AwaitingReceiptProposal[];
  activeOrReconcilableReceipts: InteractionReceipt[];
  uncertainWrite: UncertainInteractionCommand | null;
  verifyingUncertain: boolean;
  canStop: boolean;
  canReconcile: boolean;
  stoppingTarget: string | null;
  reconcilingReceiptId: string | null;
  onOpenApproval: (proposal: InteractionProposal) => void;
  onOpenReceipt: (receipt: InteractionReceipt) => void;
  onStopProposal: (proposalId: string) => void;
  onReconcileReceipt: (receipt: InteractionReceipt) => void;
  onVerifyUncertainReadOnly: () => void;
  onOpenToolsPanel: () => void;
}

/**
 * 原目标上下文内的受控动作待办与核对横幅：
 * - 显著展示单个待审批受控动作的操作、站点/窗口、控件、参数预览、预期影响与驱动版本；
 * - 若有运行中或中断待核对回执，就地提供停止与只读核对入口；
 * - 若发生失联未确认提交，严格禁止自动重发，仅提供只读回执核对。
 */
export function InteractionFocusBanner({
  goal,
  pendingProposals,
  awaitingReceiptProposals = [],
  activeOrReconcilableReceipts,
  uncertainWrite,
  verifyingUncertain,
  canStop,
  canReconcile,
  stoppingTarget,
  reconcilingReceiptId,
  onOpenApproval,
  onOpenReceipt,
  onStopProposal,
  onReconcileReceipt,
  onVerifyUncertainReadOnly,
  onOpenToolsPanel,
}: InteractionFocusBannerProps) {
  const leadProposal = pendingProposals[0] ?? null;
  const leadAwaiting = awaitingReceiptProposals[0] ?? null;
  const leadReceipt = activeOrReconcilableReceipts[0] ?? null;

  if (!leadProposal && !leadAwaiting && !leadReceipt && !uncertainWrite) {
    return null;
  }

  return (
    <div className="ix-banner-stack wb-cap-banner">
      {uncertainWrite ? (
        <div className="status-banner warn" role="alert" aria-live="assertive">
          <div className="ix-inline-row">
            <span>
              <strong>{uncertainWrite.operationLabel}结果未确认（已禁止自动重发）：</strong>
              {uncertainWrite.reason}
            </span>
            <button
              type="button"
              className="btn btn-sm btn-soft"
              disabled={verifyingUncertain}
              onClick={onVerifyUncertainReadOnly}
            >
              <ReloadOutlined aria-hidden="true" />
              <span>{verifyingUncertain ? '查验中...' : '只读核对回执与状态'}</span>
            </button>
          </div>
          <div className="field-help">
            冻结命令编号：<span className="mono">{uncertainWrite.commandId}</span>
            {uncertainWrite.verifiedSummary ? ` · ${uncertainWrite.verifiedSummary}` : ''}
          </div>
        </div>
      ) : null}

      {leadProposal ? (
        <section
          className="t55-focus-banner ix-focus-banner"
          aria-label="当前目标待确认受控动作"
        >
          <div className="t55-focus-banner-body">
            <div className="t55-focus-banner-head">
              <span className="badge warn">
                {leadProposal.target.kind === 'window' ? (
                  <DesktopOutlined aria-hidden="true" />
                ) : (
                  <GlobalOutlined aria-hidden="true" />
                )}
                <span>
                  待审批动作 · {actionLabel(leadProposal.action)}（
                  {scopeLabel(leadProposal.required_scope)}）
                </span>
              </span>
              <span className="badge">
                {sideEffectLabel(leadProposal.impact_preview.side_effect_level)}
              </span>
              <span className="badge mono">
                {leadProposal.driver_id} v{leadProposal.driver_version}
              </span>
              {leadProposal.delivery ? (
                <span className="badge accent">
                  {deliveryModeShortLabel(leadProposal.delivery.mode)} · v
                  {leadProposal.delivery.delivery_version}
                </span>
              ) : null}
              {pendingProposals.length > 1 ? (
                <span className="badge accent">共 {pendingProposals.length} 项待审批</span>
              ) : null}
            </div>

            <div className="t55-focus-banner-text">
              <strong>{leadProposal.impact_preview.target_label || formatTargetDisplay(leadProposal.target)}</strong>
              {leadProposal.control?.control_id ? (
                <span> · 控件 {leadProposal.impact_preview.control_label || formatControlDisplay(leadProposal.control)}</span>
              ) : null}
            </div>

            <div className="field-help">
              预览：{leadProposal.impact_preview.input_preview || leadProposal.params_summary} · 预期：
              {leadProposal.expected.summary}（目标 r{goal.revision}）
            </div>
          </div>

          <div className="t55-focus-banner-actions">
            <button
              type="button"
              className="btn btn-sm btn-primary"
              onClick={() => onOpenApproval(leadProposal)}
            >
              <SafetyCertificateOutlined aria-hidden="true" />
              <span>审批此动作</span>
            </button>
            {canStop ? (
              <button
                type="button"
                className="btn btn-sm btn-danger"
                disabled={stoppingTarget !== null}
                onClick={() => onStopProposal(leadProposal.proposal_id)}
              >
                <StopOutlined aria-hidden="true" />
                <span>停止</span>
              </button>
            ) : null}
            {pendingProposals.length > 1 ? (
              <button
                type="button"
                className="btn btn-sm"
                onClick={onOpenToolsPanel}
              >
                查看全部待办
              </button>
            ) : null}
          </div>
        </section>
      ) : null}

      {leadAwaiting ? (
        <section
          className="ix-receipt-strip"
          role="status"
          aria-live="polite"
          aria-label="当前目标已派发待回执受控动作"
        >
          <div className="ix-receipt-strip-body">
            <span className="badge accent">
              <ReloadOutlined aria-hidden="true" />
              <span>
                {actionLabel(leadAwaiting.proposal.action)} ·{' '}
                {awaitingReceiptStageLabel(leadAwaiting)}
              </span>
            </span>
            <span className="badge mono">{leadAwaiting.proposal.proposal_id}</span>
            {awaitingReceiptProposals.length > 1 ? (
              <span className="badge">共 {awaitingReceiptProposals.length} 项待回执</span>
            ) : null}
            <span className="ix-receipt-strip-summary">
              {leadAwaiting.proposal.impact_preview.target_label ||
                formatTargetDisplay(leadAwaiting.proposal.target)}
              {' · '}
              尚未收到匹配回执，正在自动只读同步（不会重发审批）
            </span>
          </div>

          <div className="t55-focus-banner-actions">
            {canStop ? (
              <button
                type="button"
                className="btn btn-sm btn-danger"
                disabled={stoppingTarget !== null}
                onClick={() => onStopProposal(leadAwaiting.proposal.proposal_id)}
              >
                <StopOutlined aria-hidden="true" />
                <span>停止动作</span>
              </button>
            ) : null}
            <button
              type="button"
              className="btn btn-sm"
              onClick={onOpenToolsPanel}
            >
              查看工具状态
            </button>
          </div>
        </section>
      ) : null}

      {leadReceipt ? (
        <section
          className="ix-receipt-strip"
          aria-label="当前目标受控动作执行与核对状态"
        >
          <div className="ix-receipt-strip-body">
            <span className="badge accent">
              {receiptNeedsReconcile(leadReceipt) ? (
                <ExclamationCircleOutlined aria-hidden="true" />
              ) : (
                <CheckCircleOutlined aria-hidden="true" />
              )}
              <span>
                {actionLabel(leadReceipt.action)} · {receiptStatusLabel(leadReceipt.status)}
              </span>
            </span>
            <span className="badge">
              {effectStatusLabel(leadReceipt.effect_status)}
            </span>
            {leadReceipt.delivery ? (
              <span className="badge accent">
                {deliveryModeShortLabel(leadReceipt.delivery.mode)} · v
                {leadReceipt.delivery.delivery_version}
              </span>
            ) : null}
            {leadReceipt.stop_state !== 'none' ? (
              <span className="badge warn">{stopStateLabel(leadReceipt.stop_state)}</span>
            ) : null}
            <span className="ix-receipt-strip-summary">{leadReceipt.summary}</span>
          </div>

          <div className="t55-focus-banner-actions">
            {leadReceipt.status === 'running' && canStop ? (
              <button
                type="button"
                className="btn btn-sm btn-danger"
                disabled={stoppingTarget !== null}
                onClick={() => onStopProposal(leadReceipt.proposal_id)}
              >
                <StopOutlined aria-hidden="true" />
                <span>停止动作</span>
              </button>
            ) : null}
            {receiptNeedsReconcile(leadReceipt) && canReconcile ? (
              <button
                type="button"
                className="btn btn-sm btn-soft"
                disabled={reconcilingReceiptId !== null}
                onClick={() => onReconcileReceipt(leadReceipt)}
              >
                <ReloadOutlined aria-hidden="true" />
                <span>
                  {reconcilingReceiptId === leadReceipt.receipt_id ? '核对中...' : '只读核对结果'}
                </span>
              </button>
            ) : null}
            <button
              type="button"
              className="btn btn-sm"
              onClick={() => onOpenReceipt(leadReceipt)}
            >
              回执与证据
            </button>
          </div>
        </section>
      ) : null}
    </div>
  );
}
