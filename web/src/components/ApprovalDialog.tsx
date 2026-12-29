import React, { useEffect, useId, useState } from 'react';
import {
  CheckCircleOutlined,
  ExclamationCircleOutlined,
  FileTextOutlined,
  ReloadOutlined,
  SafetyCertificateOutlined,
} from '@ant-design/icons';
import type { ArtifactsGetOut, TaskDetailOut, TaskEventOut } from '../api/types';
import {
  type ApprovalBinding,
  type ApprovalLiveValidation,
  type ApprovalOptionId,
  taskStageLabel,
  type UncertainApprovalCommand,
} from '../t55/pendingUtils';
import { NativeDialog } from './NativeDialog';

export interface ApprovalDialogProps {
  open: boolean;
  binding: ApprovalBinding | null;
  liveValidation: ApprovalLiveValidation;
  taskDetail: TaskDetailOut | null;
  taskEvents: TaskEventOut[];
  artifact: ArtifactsGetOut | null;
  artifactLoading: boolean;
  canReadArtifacts: boolean;
  submitting: boolean;
  uncertain: UncertainApprovalCommand | null;
  verifying: boolean;
  errorMessage: string;
  onClose: () => void;
  onSubmitDecision: (optionId: ApprovalOptionId) => void;
  onVerifyReadOnly: () => void;
  onRetryUncertainSameCommand?: () => void;
  onLoadArtifact: (taskId: string, ref: string) => void;
}

export function ApprovalDialog({
  open,
  binding,
  liveValidation,
  taskDetail,
  taskEvents,
  artifact,
  artifactLoading,
  canReadArtifacts,
  submitting,
  uncertain,
  verifying,
  errorMessage,
  onClose,
  onSubmitDecision,
  onVerifyReadOnly,
  onRetryUncertainSameCommand,
  onLoadArtifact,
}: ApprovalDialogProps) {
  const [selectedOption, setSelectedOption] = useState<ApprovalOptionId | ''>('');
  const radioGroupName = useId();

  const bindingKey = binding
    ? `${binding.instanceId}:${binding.goalId}:${binding.goalRevision}:${binding.taskId}:${binding.taskRevision}:${binding.run}:${binding.grantEpoch}:${binding.permissionRef}`
    : '';

  // 每次打开弹窗或绑定的审批项变更时必须清空已选项，绝不复用旧答案或默认同意
  useEffect(() => {
    setSelectedOption('');
  }, [open, bindingKey]);

  if (!open || !binding) {
    return (
      <NativeDialog open={false} title="人工审批确认" onClose={onClose} size="wide">
        {null}
      </NativeDialog>
    );
  }

  const isStaleOrHandled = liveValidation.state !== 'active';
  const canChoose = !submitting && !uncertain && !isStaleOrHandled;
  const selectedIsDisplayed =
    selectedOption !== '' && binding.displayedOptions.some((opt) => opt.id === selectedOption);
  const canSubmit = canChoose && selectedIsDisplayed;

  // 键盘与指针均只允许在「提交决定」按钮上显式触发提交，阻断表单隐式提交与 radio 按 Enter 提交
  const handleExplicitSubmit = () => {
    if (!canSubmit || !selectedOption) {
      return;
    }
    onSubmitDecision(selectedOption);
  };

  const handleFormSubmit = (e: React.FormEvent) => {
    e.preventDefault();
  };

  const handleRadioKeyDown = (e: React.KeyboardEvent<HTMLInputElement>) => {
    if (e.key === 'Enter') {
      e.preventDefault();
    }
  };

  const dialogTitle =
    binding.kind === 'coding_plan' ? '确认编程计划审批' : '确认受控操作审批';

  const matchedTaskDetail =
    taskDetail && taskDetail.task_id === binding.taskId ? taskDetail : null;
  const matchedArtifact =
    artifact && artifact.task_id === binding.taskId ? artifact : null;
  const recentEvents = taskEvents.slice(-6);

  const showReadableSummary = Boolean(
    binding.scope.readableSummary &&
      binding.scope.readableSummary !== binding.goalTitle &&
      !binding.scope.actionHeadline.includes(binding.scope.readableSummary),
  );

  return (
    <NativeDialog
      open={open}
      title={dialogTitle}
      onClose={onClose}
      size="wide"
      closeLabel="关闭"
      footer={
        <>
          <button type="button" className="btn" onClick={onClose}>
            {submitting ? '停止本机等待并关闭' : '暂不处理'}
          </button>
          {uncertain ? (
            <button
              type="button"
              className="btn btn-soft"
              disabled={verifying}
              onClick={onVerifyReadOnly}
            >
              <ReloadOutlined aria-hidden="true" />
              <span>{verifying ? '查验中...' : '只读核对最新状态'}</span>
            </button>
          ) : (
            <button
              type="button"
              className={`btn${selectedOption === 'reject' ? ' btn-danger' : ' btn-primary'}`}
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
        <section className="t55-section-box" aria-label="审批影响与真实范围">
          <div className="t55-summary-head">
            <span className="badge accent">{binding.scope.kindLabel}</span>
            <span className="badge">{taskStageLabel(binding.taskStage)}</span>
            {binding.goalTitle ? <span className="badge">{binding.goalTitle}</span> : null}
          </div>

          <div className="t55-question-prompt">{binding.scope.actionHeadline}</div>

          {showReadableSummary ? (
            <div className="field-help">
              {binding.kind === 'coding_plan' ? '计划说明：' : '操作说明：'}
              {binding.scope.readableSummary}
            </div>
          ) : null}

          <dl className="t55-meta-grid">
            <div className="t55-meta-row">
              <dt>关联目标</dt>
              <dd>{binding.goalTitle}</dd>
            </div>
            {binding.scope.workspaceLabel ? (
              <div className="t55-meta-row">
                <dt>目标工程</dt>
                <dd>{binding.scope.workspaceLabel}</dd>
              </div>
            ) : null}
            {binding.scope.verifierRef ? (
              <div className="t55-meta-row">
                <dt>独立验收器</dt>
                <dd className="mono">{binding.scope.verifierRef}</dd>
              </div>
            ) : null}
          </dl>

          {binding.scope.targetFiles.length > 0 ? (
            <div className="t55-list-block">
              <div className="prop-label">计划涉及的目标文件</div>
              <ul className="t55-code-list">
                {binding.scope.targetFiles.map((file) => (
                  <li key={file} className="mono">
                    {file}
                  </li>
                ))}
              </ul>
            </div>
          ) : null}

          <div className="t55-impact-note">{binding.scope.grantScopeNote}</div>
          <div className="t55-impact-note muted">{binding.scope.rejectEffectNote}</div>

          {!binding.detailLoaded ? (
            <div className="field-help" role="status">
              正在同步该任务的完整审批范围与目标文件…
            </div>
          ) : null}
        </section>

        {binding.scope.existingRejectionReasons.length > 0 ? (
          <div className="status-banner warn" role="status">
            <strong>已有拒绝或异常说明：</strong>
            {binding.scope.existingRejectionReasons.join('；')}
          </div>
        ) : null}

        {isStaleOrHandled ? (
          <div className="status-banner warn" role="status" aria-live="polite">
            <ExclamationCircleOutlined aria-hidden="true" />{' '}
            <span>{liveValidation.reason}</span>
          </div>
        ) : null}

        {uncertain ? (
          <div className="status-banner warn" role="alert" aria-live="assertive">
            <div>
              <strong>审批提交结果未确认（已禁止自动重发）：</strong>
              {uncertain.reason}
            </div>
            <div className="field-help">
              冻结命令编号：<span className="mono">{uncertain.commandId}</span> · 决定：
              {uncertain.optionLabel}
            </div>
            {uncertain.verifiedSummary ? (
              <div className="field-help">
                <CheckCircleOutlined aria-hidden="true" /> 查验结论：{uncertain.verifiedSummary}
              </div>
            ) : null}
            {uncertain.verifiedStillPending && onRetryUncertainSameCommand ? (
              <div style={{ marginTop: 8 }}>
                <button
                  type="button"
                  className="btn btn-sm"
                  disabled={submitting || verifying || isStaleOrHandled}
                  onClick={onRetryUncertainSameCommand}
                >
                  按原命令编号重新核对提交
                </button>
              </div>
            ) : null}
          </div>
        ) : null}

        {errorMessage ? (
          <div className="status-banner error" role="alert" aria-live="assertive">
            <strong>审批未被接受（真实拒绝理由）：</strong>
            {errorMessage}
          </div>
        ) : null}

        <fieldset className="t55-choice-fieldset" disabled={!canChoose}>
          <legend className="field-label">
            请选择本次单一决定（未选择不提交，需在「提交决定」按钮确认，按 Esc 仅关闭）
          </legend>
          <div className="t55-option-list">
            {binding.displayedOptions.map((opt) => {
              const checked = selectedOption === opt.id;
              return (
                <label
                  key={opt.id}
                  className={`t55-option-card${checked ? ' is-selected' : ''}${opt.id === 'reject' ? ' is-reject' : ''}`}
                >
                  <input
                    type="radio"
                    name={radioGroupName}
                    value={opt.id}
                    checked={checked}
                    disabled={!canChoose}
                    onChange={() => setSelectedOption(opt.id)}
                    onKeyDown={handleRadioKeyDown}
                  />
                  <span className="t55-option-content">
                    <span className="t55-option-title">{opt.label}</span>
                    <span className="t55-option-desc">{opt.effect}</span>
                  </span>
                </label>
              );
            })}
          </div>
        </fieldset>

        <details className="t55-source-details">
          <summary>查看技术详情：哈希校验、请求参数与运行实例号</summary>
          <div className="t55-source-body">
            <dl className="t55-meta-grid">
              <div className="t55-meta-row">
                <dt>许可引用</dt>
                <dd className="mono">{binding.permissionRef}</dd>
              </div>
              {binding.goalId ? (
                <div className="t55-meta-row">
                  <dt>目标标识</dt>
                  <dd className="mono">
                    {binding.goalId}
                    {binding.goalRevision > 0 ? ` · r${binding.goalRevision}` : ''}
                  </dd>
                </div>
              ) : null}
              <div className="t55-meta-row">
                <dt>任务与修订</dt>
                <dd className="mono">
                  {binding.taskId}
                  {binding.taskRevision > 0 ? ` · r${binding.taskRevision}` : ''}
                </dd>
              </div>
              <div className="t55-meta-row">
                <dt>运行与代次</dt>
                <dd className="mono">
                  {binding.run} · 代次 {binding.grantEpoch}
                </dd>
              </div>
              <div className="t55-meta-row">
                <dt>绑定实例</dt>
                <dd className="mono">{binding.instanceId}</dd>
              </div>
              {binding.scope.profileLabel ? (
                <div className="t55-meta-row">
                  <dt>档位与模型</dt>
                  <dd className="mono">{binding.scope.profileLabel}</dd>
                </div>
              ) : null}
              {binding.scope.verifierRef ? (
                <div className="t55-meta-row">
                  <dt>验收器指纹</dt>
                  <dd className="mono">
                    {binding.scope.verifierRef}
                    {binding.scope.verifierDigest ? ` (${binding.scope.verifierDigest})` : ''}
                  </dd>
                </div>
              ) : null}
              {binding.scope.planDigest ? (
                <div className="t55-meta-row">
                  <dt>计划校验指纹</dt>
                  <dd className="mono">{binding.scope.planDigest}</dd>
                </div>
              ) : null}
              {binding.scope.purpose ? (
                <div className="t55-meta-row">
                  <dt>原始请求说明</dt>
                  <dd>{binding.scope.purpose}</dd>
                </div>
              ) : null}
              {binding.at ? (
                <div className="t55-meta-row">
                  <dt>许可发起时间</dt>
                  <dd className="mono">{binding.at}</dd>
                </div>
              ) : null}
            </dl>

            {binding.scope.argv.length > 0 ? (
              <div className="t55-list-block">
                <div className="prop-label">请求参数</div>
                <code className="t55-inline-code">{binding.scope.argv.join(' ')}</code>
              </div>
            ) : null}
          </div>
        </details>

        <details className="t55-source-details">
          <summary>检查许可来源、关联产物与任务事件（只读）</summary>
          <div className="t55-source-body">
            {binding.at ? (
              <div className="field-help">许可发起时间：{binding.at}</div>
            ) : null}
            {!binding.detailLoaded ? (
              <div className="field-help">
                正在同步完整任务详情；请确认上方审批范围与所属任务后再提交。
              </div>
            ) : null}

            {matchedTaskDetail?.artifacts?.length ? (
              <div className="t55-list-block">
                <div className="prop-label">关联只读产物</div>
                <div className="artifact-list">
                  {matchedTaskDetail.artifacts.map((art) => (
                    <button
                      key={art.ref}
                      type="button"
                      className="btn btn-sm artifact-btn"
                      disabled={!canReadArtifacts || artifactLoading}
                      onClick={() => onLoadArtifact(binding.taskId, art.ref)}
                    >
                      <FileTextOutlined aria-hidden="true" />
                      <span>{art.ref}</span>
                    </button>
                  ))}
                </div>
                {matchedArtifact ? (
                  <pre className="artifact-viewer">
                    {matchedArtifact.content ?? matchedArtifact.data ?? '（空产物）'}
                  </pre>
                ) : null}
              </div>
            ) : (
              <div className="field-help">当前阶段暂无可预览的冻结产物。</div>
            )}

            {recentEvents.length > 0 ? (
              <div className="t55-list-block">
                <div className="prop-label">最近按序任务事件</div>
                <ul className="t55-event-list">
                  {recentEvents.map((ev) => (
                    <li key={ev.seq} className="t55-event-item">
                      <span className="badge mono">#{ev.seq}</span>
                      <span className="t55-event-text">{ev.text || ev.kind}</span>
                    </li>
                  ))}
                </ul>
              </div>
            ) : (
              <div className="field-help">暂无新增任务事件记录。</div>
            )}
          </div>
        </details>
      </form>
    </NativeDialog>
  );
}
