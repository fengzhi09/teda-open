import React, { useEffect, useId, useState } from 'react';
import {
  ExclamationCircleOutlined,
  KeyOutlined,
  ReloadOutlined,
  SafetyCertificateOutlined,
} from '@ant-design/icons';
import { NativeDialog } from '../components/NativeDialog';
import { updateInteractionDeliveryContext } from './interactionDeliveryContext';
import {
  actionLabel,
  containsSecretOrCredential,
  deliveryModeLabel,
  deliveryModeShortLabel,
  formatControlDisplay,
  formatShortDigest,
  formatTargetDisplay,
  formatTimestamp,
  isInteractionDeliveryMode,
  type ProposalDecisionBinding,
  type ProposalLiveValidation,
  scopeLabel,
  sideEffectLabel,
} from './interactionUtils';
import type { UncertainInteractionCommand } from './useInteractionController';

export interface InteractionApprovalDialogProps {
  open: boolean;
  binding: ProposalDecisionBinding | null;
  liveValidation: ProposalLiveValidation;
  canApproveFunc: boolean;
  canRejectFunc: boolean;
  canGrantFunc: boolean;
  submitting: boolean;
  uncertain: UncertainInteractionCommand | null;
  verifyingUncertain: boolean;
  errorMessage: string;
  onClose: () => void;
  onSubmitDecision: (decision: 'approve' | 'reject', reason: string) => void;
  onVerifyReadOnly: () => void;
  onJumpToGrant: (driverId: string) => void;
}

/**
 * B14 T58 单个受控动作待办审批对话框：
 * - 在原目标上下文显著展示操作、站点/窗口、控件、参数预览、预期影响与驱动/服务版本绑定；
 * - 未授权时严禁批准执行（可拒绝或跳转授权）；
 * - 严格禁止默认选中同意、单选按 Enter 隐式提交与表单隐式提交；
 * - 按 Esc 仅关闭，绝不误批准或误拒绝；
 * - 失联时禁止自动重发，仅允许只读核对回执与状态。
 */
export function InteractionApprovalDialog({
  open,
  binding,
  liveValidation,
  canApproveFunc,
  canRejectFunc,
  canGrantFunc,
  submitting,
  uncertain,
  verifyingUncertain,
  errorMessage,
  onClose,
  onSubmitDecision,
  onVerifyReadOnly,
  onJumpToGrant,
}: InteractionApprovalDialogProps) {
  const [selectedDecision, setSelectedDecision] = useState<'approve' | 'reject' | ''>('');
  const [reason, setReason] = useState('');
  const [localError, setLocalError] = useState('');
  const radioGroupName = useId();
  const reasonInputId = useId();

  const bindingKey = binding
    ? `${binding.instanceId}:${binding.goalId}:${binding.goalRevision}:${binding.proposalId}:${binding.presentationDigest}`
    : '';

  // 每次打开或绑定对象变更时必须清空已选项，绝不复用旧决定或默认批准
  useEffect(() => {
    setSelectedDecision('');
    setReason('');
    setLocalError('');
  }, [open, bindingKey]);

  // 若实时校验导致原先选中的批准变为不可用，立即清空选择
  useEffect(() => {
    if (selectedDecision === 'approve' && (!liveValidation.canApprove || !canApproveFunc)) {
      setSelectedDecision('');
    }
    if (selectedDecision === 'reject' && (!liveValidation.canReject || !canRejectFunc)) {
      setSelectedDecision('');
    }
  }, [
    canApproveFunc,
    canRejectFunc,
    liveValidation.canApprove,
    liveValidation.canReject,
    selectedDecision,
  ]);

  if (!open || !binding) {
    return (
      <NativeDialog open={false} title="确认受控动作审批" onClose={onClose} size="wide">
        {null}
      </NativeDialog>
    );
  }

  const { proposal } = binding;
  const blockedByUncertain = Boolean(uncertain);
  const approveEnabled =
    !submitting && !blockedByUncertain && liveValidation.canApprove && canApproveFunc;
  const rejectEnabled =
    !submitting && !blockedByUncertain && liveValidation.canReject && canRejectFunc;
  const canSubmit =
    (selectedDecision === 'approve' && approveEnabled) ||
    (selectedDecision === 'reject' && rejectEnabled);

  const handleRadioKeyDown = (e: React.KeyboardEvent<HTMLInputElement>) => {
    if (e.key === 'Enter') {
      e.preventDefault();
    }
  };

  const handleFormSubmit = (e: React.FormEvent) => {
    e.preventDefault();
  };

  const handleExplicitSubmit = () => {
    if (!canSubmit || !selectedDecision) return;
    if (containsSecretOrCredential(reason)) {
      setLocalError('备注内容疑似包含密码、令牌或密钥特征，网页受控通道禁止提交密钥。');
      return;
    }
    setLocalError('');
    onSubmitDecision(selectedDecision, reason.trim());
  };

  const effectiveError = localError || errorMessage;

  return (
    <NativeDialog
      open={open}
      title="确认受控动作审批"
      onClose={onClose}
      size="wide"
      closeLabel="关闭"
      footer={
        <>
          <button type="button" className="btn" onClick={onClose}>
            暂不处理
          </button>
          {uncertain ? (
            <button
              type="button"
              className="btn btn-soft"
              disabled={verifyingUncertain}
              onClick={onVerifyReadOnly}
            >
              <ReloadOutlined aria-hidden="true" />
              <span>{verifyingUncertain ? '查验中...' : '只读核对回执与状态'}</span>
            </button>
          ) : (
            <button
              type="button"
              className={`btn${selectedDecision === 'reject' ? ' btn-danger' : ' btn-primary'}`}
              disabled={!canSubmit}
              onClick={handleExplicitSubmit}
            >
              <SafetyCertificateOutlined aria-hidden="true" />
              <span>{submitting ? '提交中...' : '提交决定'}</span>
            </button>
          )}
        </>
      }
    >
      <form key={bindingKey} className="t55-dialog-stack" onSubmit={handleFormSubmit}>
        <section className="t55-section-box" aria-label="受控动作范围与影响预览">
          <div className="t55-summary-head">
            <span className="badge accent">
              {actionLabel(proposal.action)} · {scopeLabel(proposal.required_scope)}
            </span>
            <span
              className={`badge${proposal.impact_preview.side_effect_level === 'state_change' ? ' warn' : ''}`}
            >
              {sideEffectLabel(proposal.impact_preview.side_effect_level)}
            </span>
            <span className="badge mono">
              {proposal.driver_id} v{proposal.driver_version}
            </span>
            {proposal.delivery ? (
              <span className="badge accent">
                {deliveryModeShortLabel(proposal.delivery.mode)} · v
                {proposal.delivery.delivery_version}
              </span>
            ) : null}
          </div>

          <div className="t55-question-prompt">
            {proposal.impact_preview.title || `${actionLabel(proposal.action)}确认`}
          </div>

          {proposal.impact_preview.summary ? (
            <div className="field-help">{proposal.impact_preview.summary}</div>
          ) : null}

          <dl className="t55-meta-grid">
            <div className="t55-meta-row">
              <dt>所属目标</dt>
              <dd>
                <span>{binding.goalTitle}</span>
                <span className="t55-meta-code">
                  {binding.goalId} · r{binding.goalRevision}
                </span>
              </dd>
            </div>
            <div className="t55-meta-row">
              <dt>站点 / 窗口</dt>
              <dd>{proposal.impact_preview.target_label || formatTargetDisplay(proposal.target)}</dd>
            </div>
            <div className="t55-meta-row">
              <dt>操作控件</dt>
              <dd>{proposal.impact_preview.control_label || formatControlDisplay(proposal.control)}</dd>
            </div>
            <div className="t55-meta-row">
              <dt>参数预览</dt>
              <dd>{proposal.impact_preview.input_preview || proposal.params_summary}</dd>
            </div>
            <div className="t55-meta-row">
              <dt>预期影响</dt>
              <dd>{proposal.expected.summary}</dd>
            </div>
            <div className="t55-meta-row">
              <dt>服务与版本</dt>
              <dd className="mono">
                驱动 {proposal.driver_id} v{proposal.driver_version}（实例{' '}
                {proposal.driver_instance_id || '-'}）· 后台 {binding.instanceId}
              </dd>
            </div>
            <div className="t55-meta-row">
              <dt>提案期限</dt>
              <dd>{formatTimestamp(proposal.expires_at)}</dd>
            </div>
            {proposal.delivery ? (
              <>
                <div className="t55-meta-row">
                  <dt>关联交付</dt>
                  <dd>
                    <span>{deliveryModeLabel(proposal.delivery.mode)}</span>
                    <span className="t55-meta-code">
                      {proposal.delivery.delivery_id} · v{proposal.delivery.delivery_version}
                    </span>
                  </dd>
                </div>
                {proposal.delivery.mode === 'coding_preview' ? (
                  <>
                    {proposal.delivery.preview_path ? (
                      <div className="t55-meta-row">
                        <dt>独立副本预览</dt>
                        <dd className="mono">{proposal.delivery.preview_path}</dd>
                      </div>
                    ) : null}
                    {proposal.delivery.patch_digest ? (
                      <div className="t55-meta-row">
                        <dt>冻结补丁摘要</dt>
                        <dd className="mono">{formatShortDigest(proposal.delivery.patch_digest)}</dd>
                      </div>
                    ) : null}
                  </>
                ) : null}
                {proposal.delivery.mode === 'presales_practice' ? (
                  <div className="t55-meta-row">
                    <dt>练习窗口边界</dt>
                    <dd>
                      获准单店 {proposal.delivery.store || '-'} ·{' '}
                      {proposal.delivery.practice_window ? '已确认练习窗口（practice_window）' : '未标记练习窗口'}
                      （仅填入对客正文，严禁发送、不带内部依据、证据不记正文）
                    </dd>
                  </div>
                ) : null}
              </>
            ) : null}
          </dl>

          {proposal.expected.assertions?.length ? (
            <div className="t55-list-block">
              <div className="prop-label">执行后核验断言（{proposal.expected.assertions.length}）</div>
              <ul className="t55-code-list">
                {proposal.expected.assertions.map((a, idx) => (
                  <li key={a.id || `${a.kind}-${idx}`}>
                    {a.kind}
                    {a.control_id ? ` [${a.control_id}]` : ''} → {a.expected_value}
                  </li>
                ))}
              </ul>
            </div>
          ) : null}

          <div className="t55-impact-note">
            {proposal.impact_preview.irreversible_note ||
              '外部交互动作一旦送达目标即可能产生外部影响，系统不承诺自动撤销。'}
          </div>
          {proposal.delivery?.mode === 'coding_preview' &&
          (proposal.action === 'read' ||
            proposal.action === 'screenshot' ||
            proposal.action === 'input' ||
            !proposal.expected.assertions?.length) ? (
            <div className="t55-impact-note muted">
              提示：本次单步动作批准并完成后仅表示该步受控读取/操作完成，不代表整份业务结果已通过；仍需核对完整边界条件断言。
            </div>
          ) : null}
          {liveValidation.grantCheck.matched && liveValidation.grantCheck.grant ? (
            <div className="t55-impact-note muted">
              {liveValidation.grantCheck.reason}（到期{' '}
              {formatTimestamp(liveValidation.grantCheck.grant.expires_at)}）
            </div>
          ) : null}
        </section>

        {liveValidation.state !== 'active' ? (
          <div className="status-banner warn" role="status" aria-live="polite">
            <ExclamationCircleOutlined aria-hidden="true" />{' '}
            <span>{liveValidation.reason}</span>
            {liveValidation.state === 'unauthorized_for_approve' && canGrantFunc ? (
              <div style={{ marginTop: 8 }}>
                <button
                  type="button"
                  className="btn btn-sm btn-soft"
                  onClick={() => {
                    if (
                      proposal.delivery &&
                      isInteractionDeliveryMode(proposal.delivery.mode)
                    ) {
                      updateInteractionDeliveryContext(binding.goalId, {
                        grantPreset: {
                          mode: proposal.delivery.mode,
                          deliveryId: proposal.delivery.delivery_id,
                          deliveryVersion: proposal.delivery.delivery_version,
                          previewPath: proposal.delivery.preview_path,
                          driverId: binding.driverId,
                          practiceWindow: proposal.delivery.mode === 'presales_practice',
                        },
                      });
                    }
                    onJumpToGrant(binding.driverId);
                  }}
                >
                  <KeyOutlined aria-hidden="true" />
                  <span>前往按范围授权</span>
                </button>
              </div>
            ) : null}
          </div>
        ) : null}

        {uncertain ? (
          <div className="status-banner warn" role="alert" aria-live="assertive">
            <div>
              <strong>审批提交结果未确认（已禁止自动重发）：</strong>
              {uncertain.reason}
            </div>
            <div className="field-help">
              冻结命令编号：<span className="mono">{uncertain.commandId}</span>
              {uncertain.verifiedSummary ? ` · ${uncertain.verifiedSummary}` : ''}
            </div>
          </div>
        ) : null}

        {effectiveError ? (
          <div className="status-banner error" role="alert" aria-live="assertive">
            <strong>审批未被接受：</strong>
            {effectiveError}
          </div>
        ) : null}

        <fieldset className="t55-choice-fieldset" disabled={submitting || blockedByUncertain}>
          <legend className="field-label">
            请选择本次单一决定（未选择不提交，按 Enter 不会隐式提交，按 Esc 仅关闭）
          </legend>
          <div className="t55-option-list">
            <label
              className={`t55-option-card${selectedDecision === 'approve' ? ' is-selected' : ''}`}
            >
              <input
                type="radio"
                name={radioGroupName}
                value="approve"
                checked={selectedDecision === 'approve'}
                disabled={!approveEnabled}
                onChange={() => setSelectedDecision('approve')}
                onKeyDown={handleRadioKeyDown}
              />
              <span className="t55-option-content">
                <span className="t55-option-title">仅批准本次动作（单次生效）</span>
                <span className="t55-option-desc">
                  严格按冻结的展示摘要、目标修订 r{binding.goalRevision} 与驱动版本 v
                  {binding.driverVersion} 放行一次，不会扩大授权范围。
                </span>
              </span>
            </label>

            <label
              className={`t55-option-card${selectedDecision === 'reject' ? ' is-selected is-reject' : ''}`}
            >
              <input
                type="radio"
                name={radioGroupName}
                value="reject"
                checked={selectedDecision === 'reject'}
                disabled={!rejectEnabled}
                onChange={() => setSelectedDecision('reject')}
                onKeyDown={handleRadioKeyDown}
              />
              <span className="t55-option-content">
                <span className="t55-option-title">拒绝此动作（两端均不可再批准）</span>
                <span className="t55-option-desc">
                  不调用任何驱动，立即将提案记为已拒绝；终端与网页均不能再次批准该提案。
                </span>
              </span>
            </label>
          </div>
        </fieldset>

        <div className="field-group" style={{ marginBottom: 0 }}>
          <label htmlFor={reasonInputId} className="field-label">
            决定说明（可选，禁止输入密码或密钥）
          </label>
          <input
            id={reasonInputId}
            type="text"
            className="text-input"
            value={reason}
            disabled={submitting || blockedByUncertain || (!approveEnabled && !rejectEnabled)}
            onChange={(e) => {
              setReason(e.target.value);
              if (localError) setLocalError('');
            }}
            onKeyDown={(e) => {
              if (e.key === 'Enter') {
                e.preventDefault();
              }
            }}
            placeholder="例如：已核实目标商品页与控件编号"
          />
        </div>

        <details className="t55-source-details">
          <summary>查看技术核对指纹：展示摘要、参数摘要与提案来源</summary>
          <div className="t55-source-body">
            <dl className="t55-meta-grid">
              <div className="t55-meta-row">
                <dt>提案编号</dt>
                <dd className="mono">{proposal.proposal_id}</dd>
              </div>
              <div className="t55-meta-row">
                <dt>展示摘要</dt>
                <dd className="mono">{proposal.presentation_digest}</dd>
              </div>
              <div className="t55-meta-row">
                <dt>参数摘要</dt>
                <dd className="mono">{formatShortDigest(proposal.params_digest)}</dd>
              </div>
              <div className="t55-meta-row">
                <dt>提案来源</dt>
                <dd className="mono">
                  {proposal.proposed_by.role} / {proposal.proposed_by.subject}
                  {proposal.proposed_by.client_id ? ` (${proposal.proposed_by.client_id})` : ''}
                </dd>
              </div>
              {proposal.run_id || proposal.step_id ? (
                <div className="t55-meta-row">
                  <dt>运行与步骤</dt>
                  <dd className="mono">
                    {proposal.run_id || '-'} / {proposal.step_id || '-'}
                  </dd>
                </div>
              ) : null}
              {proposal.target.observation_ref?.observation_id ||
              proposal.target.observation_ref?.revision ? (
                <div className="t55-meta-row">
                  <dt>前置观察</dt>
                  <dd className="mono">
                    {proposal.target.observation_ref.observation_id || '-'} · rev{' '}
                    {proposal.target.observation_ref.revision || '-'}
                  </dd>
                </div>
              ) : null}
            </dl>
          </div>
        </details>
      </form>
    </NativeDialog>
  );
}
