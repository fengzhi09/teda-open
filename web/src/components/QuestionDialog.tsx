import React, { useEffect, useId, useMemo, useRef, useState } from 'react';
import {
  CheckCircleOutlined,
  ExclamationCircleOutlined,
  LockOutlined,
  ReloadOutlined,
  SendOutlined,
} from '@ant-design/icons';
import type { BoardDelivery, BoardGoal, PresalesDeliveryCheckOut } from '../api/types';
import {
  buildScorePresets,
  EMPTY_QUESTION_DRAFT,
  formatPresalesConfirmedConditionsSummary,
  formatSecretKindLabel,
  isSecretDeliveryUncertain,
  type QuestionAnswerDraft,
  type QuestionAnswerPayload,
  type QuestionBinding,
  type QuestionLiveValidation,
  resolveReferencedDelivery,
  runeCount,
  toggleMultiCustomSelection,
  toggleMultiSelection,
  type UncertainQuestionCommand,
  validateQuestionDraft,
} from '../t55/questionUtils';
import {
  isPresalesDeliveryWithdrawn,
  PRESALES_CONFLICT_LABELS,
  sanitizePresalesUserText,
} from '../presalesWorkflow/presalesWorkflowUtils';
import { NativeDialog } from './NativeDialog';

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

export interface QuestionDialogProps {
  open: boolean;
  binding: QuestionBinding | null;
  liveGoal: BoardGoal | null;
  liveValidation: QuestionLiveValidation;
  submitting: boolean;
  verifying: boolean;
  focusAnswerOnOpen?: boolean;
  uncertain: UncertainQuestionCommand | null;
  errorMessage: string;
  onClose: () => void;
  onSubmitAnswer: (payload: QuestionAnswerPayload, summaryLabel: string) => void;
  onSubmitCancel: (reason: string) => void;
  onVerifyReadOnly: () => void;
  onRetryUncertainSameCommand?: () => void;
}

export function QuestionDialog({
  open,
  binding,
  liveGoal,
  liveValidation,
  submitting,
  verifying,
  focusAnswerOnOpen = false,
  uncertain,
  errorMessage,
  onClose,
  onSubmitAnswer,
  onSubmitCancel,
  onVerifyReadOnly,
  onRetryUncertainSameCommand,
}: QuestionDialogProps) {
  const [draft, setDraft] = useState<QuestionAnswerDraft>(EMPTY_QUESTION_DRAFT);
  const [cancelReason, setCancelReason] = useState('');
  const [showCancelBox, setShowCancelBox] = useState(false);

  const formId = useId();
  const singleGroupName = useId();
  const customInputId = useId();
  const textInputId = useId();
  const scoreInputId = useId();
  const scoreCommentId = useId();
  const promptId = useId();
  const answerRef = useRef<HTMLTextAreaElement | null>(null);
  const cancelReasonId = useId();

  const bindingKey = binding
    ? `${binding.instanceId}:${binding.goalId}:${binding.goalRevision}:${binding.questionId}:${binding.questionRevision}`
    : '';

  // 每次打开或切换问题时清空旧作答草稿，绝不复用旧答案
  useEffect(() => {
    setDraft(EMPTY_QUESTION_DRAFT);
    setCancelReason('');
    setShowCancelBox(false);
  }, [open, bindingKey]);

  const validation = useMemo(() => {
    if (!binding) {
      return { ready: false, error: '' };
    }
    return validateQuestionDraft(binding, draft);
  }, [binding, draft]);

  const scorePresets = useMemo(
    () => (binding?.kind === 'score' ? buildScorePresets(binding.score) : []),
    [binding],
  );

  const referencedDelivery = useMemo(
    () => (binding ? resolveReferencedDelivery(liveGoal, binding) : null),
    [binding, liveGoal],
  );

  const presalesConditions = useMemo(
    () =>
      binding?.continuePresales
        ? formatPresalesConfirmedConditionsSummary(binding.presalesDemand)
        : [],
    [binding],
  );

  if (!open || !binding) {
    return (
      <NativeDialog open={false} title="待答问题" onClose={onClose} size="wide">
        {null}
      </NativeDialog>
    );
  }

  const isSecret = String(binding.kind ?? '').trim().toLowerCase() === 'secret';
  const liveMatchingQuestion =
    liveGoal?.pending_question?.id === binding.questionId ? liveGoal.pending_question : null;
  const effectiveSecret = liveMatchingQuestion?.secret ?? binding.secret;
  const isSecretUncertain = isSecretDeliveryUncertain({
    kind: binding.kind,
    secret: effectiveSecret ?? undefined,
  });
  const isInactive = liveValidation.state !== 'active';
  const canEdit = !submitting && !uncertain && !isInactive && !isSecret;
  const shouldFocusAnswer = focusAnswerOnOpen && binding?.kind === 'text' && canEdit;
  const canSubmitAnswer = canEdit && validation.ready && Boolean(validation.payload);

  const handleFormSubmit = (e: React.FormEvent) => {
    e.preventDefault();
    if (!canSubmitAnswer || !validation.payload) {
      return;
    }
    onSubmitAnswer(validation.payload, validation.summaryLabel || binding.kindLabel);
  };

  const title = isSecretUncertain
    ? '凭据交付未确认（请向接收方核对状态）'
    : isSecret
      ? '凭据提问（请转本机受信宿主完成）'
      : `答复待答问题 · ${binding.kindLabel}`;
  const deliveries = liveGoal?.deliveries ?? [];
  const scores = liveGoal?.scores ?? [];

  return (
    <NativeDialog
      open={open}
      title={title}
      onClose={onClose}
      size="wide"
      closeLabel="关闭"
      initialFocusRef={shouldFocusAnswer ? answerRef : undefined}
      footer={
        <>
          <button type="button" className="btn" onClick={onClose}>
            {submitting ? '停止本机等待并关闭' : '稍后处理'}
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
          ) : isSecret ? (
            <button
              type="button"
              className="btn btn-soft"
              disabled={verifying}
              onClick={onVerifyReadOnly}
            >
              <ReloadOutlined aria-hidden="true" />
              <span>
                {verifying
                  ? '核对中...'
                  : isSecretUncertain
                    ? '只读核对最新状态'
                    : '核对宿主是否已完成'}
              </span>
            </button>
          ) : (
            <button
              type="submit"
              form={formId}
              className="btn btn-primary"
              disabled={!canSubmitAnswer}
            >
              <SendOutlined aria-hidden="true" />
              <span>{submitting ? '提交中...' : '提交答复'}</span>
            </button>
          )}
        </>
      }
    >
      <form id={formId} className="t55-dialog-stack" onSubmit={handleFormSubmit}>
        <div className="t55-summary-card">
          <div className="t55-summary-head">
            <span className="badge accent">{binding.kindLabel}</span>
            <span className="badge mono">{binding.questionId}</span>
            <span className="badge mono">q{binding.questionRevision}</span>
          </div>

          <div id={promptId} className="t55-question-prompt">{binding.prompt}</div>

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
            {binding.purpose ? (
              <div className="t55-meta-row">
                <dt>提问原因</dt>
                <dd>{binding.purpose}</dd>
              </div>
            ) : null}
            {binding.expiresAt ? (
              <div className="t55-meta-row">
                <dt>截止时间</dt>
                <dd className="mono">{binding.expiresAt}</dd>
              </div>
            ) : null}
            <div className="t55-meta-row">
              <dt>绑定实例</dt>
              <dd className="mono">{binding.instanceId}</dd>
            </div>
            {binding.workspaceId ? (
              <div className="t55-meta-row">
                <dt>绑定工作区</dt>
                <dd className="mono">{binding.workspaceId}</dd>
              </div>
            ) : null}
            {presalesConditions.length > 0 ? (
              <div className="t55-meta-row">
                <dt>已确认条件与缺项</dt>
                <dd>{presalesConditions.join(' · ')}</dd>
              </div>
            ) : null}
          </dl>

          {binding.continuePresales && binding.presalesDemand?.fit ? (
            <p className="t55-impact-note">顾客修改已确认条件时，请关闭此窗口，在客服草稿工作流中重开原目标。</p>
          ) : null}
          <div className="t55-impact-note">
            {binding.continuePresales
              ? '答复将原子提交并继续原客服目标的售前草稿步骤（不另开目标、绝不外发或下单、不替代人工工具审批）；普通输入框草稿会保留。'
              : '答复仅用于推进原目标提问步骤，不会授权代码修改、对外发送或替代人工工具审批；普通输入框草稿会保留。'}
          </div>
        </div>

        <details className="t55-source-details" open={binding.kind === 'score' && Boolean(referencedDelivery)}>
          <summary>检查提问来源、目标说明与关联交付物依据（只读）</summary>
          <div className="t55-source-body">
            {binding.goalObjective ? (
              <div className="t55-list-block">
                <div className="prop-label">目标说明</div>
                <div className="field-help">{binding.goalObjective}</div>
              </div>
            ) : null}

            {liveGoal?.current_task ? (
              <div className="field-help">
                关联任务：<span className="mono">{liveGoal.current_task.task_id}</span>（
                {liveGoal.current_task.status_label || liveGoal.current_task.status}）
              </div>
            ) : null}

            {referencedDelivery ? (() => {
              const withdrawnPresales = isPresalesDeliveryWithdrawn(
                referencedDelivery,
                liveGoal?.presales_check,
              );
              return (
                <div className="suite-card">
                  <div className="suite-card-head">
                    <span>
                      关联交付物 v{referencedDelivery.version} · {referencedDelivery.kind}
                    </span>
                    <span className={`badge${withdrawnPresales ? ' warn' : ''}`}>
                      {withdrawnPresales
                        ? '已撤回'
                        : referencedDelivery.status_label || referencedDelivery.status}
                    </span>
                  </div>
                  {!withdrawnPresales && referencedDelivery.summary ? (
                    <div className="suite-card-reason">
                      {sanitizePresalesUserText(referencedDelivery.summary)}
                    </div>
                  ) : null}
                  {withdrawnPresales ? (
                    <div className="status-banner warn" role="status">
                      该客服草稿已撤回，旧正文与逐款依据已隐藏且不可沿用。
                      {`原因：${sanitizePresalesUserText(
                        presalesWithdrawnReason(referencedDelivery, liveGoal?.presales_check),
                      )}`}
                    </div>
                  ) : (
                    <>
                      {referencedDelivery.draft ? (
                        <pre className="artifact-viewer">{referencedDelivery.draft}</pre>
                      ) : null}
                      {referencedDelivery.source_note ? (
                        <div className="field-help">来源说明：{referencedDelivery.source_note}</div>
                      ) : null}
                      {referencedDelivery.pending_checks?.length ? (
                        <div className="field-help">
                          待核对项：{referencedDelivery.pending_checks.join('；')}
                        </div>
                      ) : null}
                      {referencedDelivery.evidence?.length ? (
                        <div className="t55-list-block">
                          <div className="prop-label">关联依据（{referencedDelivery.evidence.length}）</div>
                          <ul className="t55-event-list">
                            {referencedDelivery.evidence.map((ev, idx) => (
                              <li key={`${ev.source}-${ev.ref_id ?? idx}`} className="t55-event-item">
                                <span className={`badge${ev.verified ? ' accent' : ' warn'}`}>
                                  {ev.verified ? '已核实' : '待核实'}
                                </span>
                                <span className="t55-event-text">
                                  <strong>{ev.source}</strong>
                                  {ev.ref_id ? ` (${ev.ref_id})` : ''}
                                  {ev.snippet ? `：${ev.snippet}` : ''}
                                  {ev.note ? ` — ${ev.note}` : ''}
                                </span>
                              </li>
                            ))}
                          </ul>
                        </div>
                      ) : (
                        <div className="field-help">依据条数：{referencedDelivery.evidence_count}</div>
                      )}
                    </>
                  )}
                </div>
              );
            })() : deliveries.length > 0 ? (
              <div className="field-help">当前目标已有 {deliveries.length} 份交付物可在详情面板检查。</div>
            ) : (
              <div className="field-help">当前问题未引用具体交付物版本。</div>
            )}

            {scores.length > 0 ? (
              <div className="field-help">
                历史评分记录：{scores.length} 条（最新：
                {scores[scores.length - 1].skipped
                  ? '已跳过（不记零）'
                  : `${scores[scores.length - 1].value ?? '-'} 分`}
                ）
              </div>
            ) : null}
          </div>
        </details>

        {isInactive ? (
          <div className="status-banner warn" role="status" aria-live="polite">
            <ExclamationCircleOutlined aria-hidden="true" />{' '}
            <span>{liveValidation.reason}</span>
          </div>
        ) : null}

        {uncertain ? (
          <div className="status-banner warn" role="alert" aria-live="assertive">
            <div>
              <strong>提交结果未确认（已禁止自动重发）：</strong>
              {uncertain.reason}
            </div>
            <div className="field-help">
              冻结命令编号：<span className="mono">{uncertain.commandId}</span> · 内容：
              {uncertain.summaryLabel}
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
                  disabled={submitting || verifying}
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
            {errorMessage}
          </div>
        ) : null}

        {binding.kind === 'single' ? (
          <fieldset className="t55-choice-fieldset" disabled={!canEdit}>
            <legend className="field-label">请选择一项（未选择不提交）</legend>
            <div className="t55-option-list">
              {binding.displayedOptions.map((opt) => {
                const checked = !draft.useCustom && draft.selectedIds[0] === opt.id;
                return (
                  <label
                    key={opt.id}
                    className={`t55-option-card${checked ? ' is-selected' : ''}`}
                  >
                    <input
                      type="radio"
                      name={singleGroupName}
                      value={opt.id}
                      checked={checked}
                      disabled={!canEdit}
                      onChange={() =>
                        setDraft((prev) => ({
                          ...prev,
                          selectedIds: [opt.id],
                          useCustom: false,
                        }))
                      }
                    />
                    <span className="t55-option-content">
                      <span className="t55-option-title">{opt.label}</span>
                      {opt.description ? (
                        <span className="t55-option-desc">{opt.description}</span>
                      ) : null}
                    </span>
                  </label>
                );
              })}

              {binding.allowCustom ? (
                <label className={`t55-option-card${draft.useCustom ? ' is-selected' : ''}`}>
                  <input
                    type="radio"
                    name={singleGroupName}
                    value="__custom__"
                    checked={draft.useCustom}
                    disabled={!canEdit}
                    onChange={() =>
                      setDraft((prev) => ({
                        ...prev,
                        selectedIds: [],
                        useCustom: true,
                      }))
                    }
                  />
                  <span className="t55-option-content">
                    <span className="t55-option-title">其他（自填）</span>
                    <span className="t55-option-desc">填写上述候选未覆盖的具体方案或条件</span>
                  </span>
                </label>
              ) : null}
            </div>

            {binding.allowCustom && draft.useCustom ? (
              <div className="field-group" style={{ marginBottom: 0 }}>
                <label htmlFor={customInputId} className="field-label">
                  自填补充内容
                </label>
                <textarea
                  id={customInputId}
                  rows={2}
                  className="text-area"
                  value={draft.customText}
                  disabled={!canEdit}
                  placeholder="请输入具体补充内容..."
                  onChange={(e) =>
                    setDraft((prev) => ({ ...prev, customText: e.target.value }))
                  }
                />
                <div className="field-help">
                  当前 {runeCount(draft.customText)} 字
                  {binding.minLength > 0 ? ` · 至少 ${binding.minLength} 字` : ''}
                  {binding.maxLength > 0 ? ` · 最多 ${binding.maxLength} 字` : ''}
                </div>
              </div>
            ) : null}
          </fieldset>
        ) : null}

        {binding.kind === 'multi' ? (
          <fieldset className="t55-choice-fieldset" disabled={!canEdit}>
            <legend className="field-label">
              可选择多项（
              {binding.minSelect > 0 ? `至少 ${binding.minSelect} 项` : binding.allowEmpty ? '可不选' : '至少 1 项'}
              {binding.maxSelect > 0 ? `，最多 ${binding.maxSelect} 项` : ''}
              ）
            </legend>
            <div className="t55-option-list">
              {binding.displayedOptions.map((opt) => {
                const checked = draft.selectedIds.includes(opt.id);
                return (
                  <label
                    key={opt.id}
                    className={`t55-option-card${checked ? ' is-selected' : ''}`}
                  >
                    <input
                      type="checkbox"
                      checked={checked}
                      disabled={!canEdit}
                      onChange={() =>
                        setDraft((prev) => {
                          const next = toggleMultiSelection(
                            binding.displayedOptions,
                            prev.selectedIds,
                            prev.useCustom,
                            opt.id,
                          );
                          return {
                            ...prev,
                            selectedIds: next.selectedIds,
                            useCustom: next.useCustom,
                          };
                        })
                      }
                    />
                    <span className="t55-option-content">
                      <span className="t55-option-title">
                        {opt.label}{' '}
                        {opt.exclusive ? <span className="badge warn">互斥项</span> : null}
                      </span>
                      {opt.description ? (
                        <span className="t55-option-desc">{opt.description}</span>
                      ) : null}
                    </span>
                  </label>
                );
              })}

              {binding.allowCustom ? (
                <label className={`t55-option-card${draft.useCustom ? ' is-selected' : ''}`}>
                  <input
                    type="checkbox"
                    checked={draft.useCustom}
                    disabled={!canEdit}
                    onChange={(e) =>
                      setDraft((prev) => {
                        const next = toggleMultiCustomSelection(
                          binding.displayedOptions,
                          prev.selectedIds,
                          e.target.checked,
                        );
                        return {
                          ...prev,
                          selectedIds: next.selectedIds,
                          useCustom: next.useCustom,
                        };
                      })
                    }
                  />
                  <span className="t55-option-content">
                    <span className="t55-option-title">其他（自填）</span>
                    <span className="t55-option-desc">补充额外关注点（计入总选择项数）</span>
                  </span>
                </label>
              ) : null}
            </div>

            {binding.allowCustom && draft.useCustom ? (
              <div className="field-group" style={{ marginBottom: 0 }}>
                <label htmlFor={customInputId} className="field-label">
                  其他补充内容
                </label>
                <textarea
                  id={customInputId}
                  rows={2}
                  className="text-area"
                  value={draft.customText}
                  disabled={!canEdit}
                  placeholder="请输入补充项..."
                  onChange={(e) =>
                    setDraft((prev) => ({ ...prev, customText: e.target.value }))
                  }
                />
              </div>
            ) : null}
          </fieldset>
        ) : null}

        {binding.kind === 'text' ? (
          <div className="field-group" style={{ marginBottom: 0 }}>
            <label htmlFor={textInputId} className="field-label">
              请输入答复内容（保留多行原文）
            </label>
            <textarea
              ref={answerRef}
              id={textInputId}
              aria-describedby={shouldFocusAnswer ? promptId : undefined}
              rows={4}
              className="text-area"
              value={draft.text}
              disabled={!canEdit}
              placeholder="输入补充条件、预算或操作方式，支持多行换行..."
              onChange={(e) => setDraft((prev) => ({ ...prev, text: e.target.value }))}
            />
            <div className="field-help">
              当前 {runeCount(draft.text)} 字
              {binding.minLength > 0 ? ` · 至少 ${binding.minLength} 字` : ''}
              {binding.maxLength > 0 ? ` · 最多 ${binding.maxLength} 字` : ''}
              {binding.allowEmpty ? ' · 允许留空' : ' · 不能为空'}
            </div>
          </div>
        ) : null}

        {binding.kind === 'score' && binding.score ? (
          <section className="t55-section-box" aria-label="评分作答">
            <div className="t55-summary-head">
              <span className="t55-section-title">
                量表范围：{binding.score.min} – {binding.score.max}（步长 {binding.score.step || 1}）
              </span>
              {binding.score.delivery_version ? (
                <span className="badge mono">交付物 v{binding.score.delivery_version}</span>
              ) : null}
            </div>

            {scorePresets.length > 0 ? (
              <div className="t55-score-grid" role="group" aria-label="快捷分值选择">
                {scorePresets.map((preset) => {
                  const active = !draft.scoreSkipped && draft.scoreInput === String(preset.value);
                  return (
                    <button
                      key={preset.value}
                      type="button"
                      className={`btn btn-sm${active ? ' btn-soft' : ''}`}
                      aria-pressed={active}
                      disabled={!canEdit || draft.scoreSkipped}
                      onClick={() =>
                        setDraft((prev) => ({
                          ...prev,
                          scoreSkipped: false,
                          scoreInput: String(preset.value),
                        }))
                      }
                    >
                      {preset.label}
                    </button>
                  );
                })}
              </div>
            ) : null}

            <div className="field-group" style={{ marginBottom: 0 }}>
              <label htmlFor={scoreInputId} className="field-label">
                分值
              </label>
              <input
                id={scoreInputId}
                type="text"
                inputMode="decimal"
                className="text-input"
                value={draft.scoreInput}
                disabled={!canEdit || draft.scoreSkipped}
                placeholder={`输入 ${binding.score.min} 到 ${binding.score.max}（步长 ${binding.score.step || 1}）`}
                onChange={(e) =>
                  setDraft((prev) => ({
                    ...prev,
                    scoreSkipped: false,
                    scoreInput: e.target.value,
                  }))
                }
              />
            </div>

            {binding.score.allow_skip ? (
              <label className={`t55-option-card${draft.scoreSkipped ? ' is-selected' : ''}`}>
                <input
                  type="checkbox"
                  checked={draft.scoreSkipped}
                  disabled={!canEdit}
                  onChange={(e) =>
                    setDraft((prev) => ({
                      ...prev,
                      scoreSkipped: e.target.checked,
                      scoreInput: e.target.checked ? '' : prev.scoreInput,
                    }))
                  }
                />
                <span className="t55-option-content">
                  <span className="t55-option-title">跳过本次评分（不记零）</span>
                  <span className="t55-option-desc">
                    仅标记跳过，不会将本次交付物记录为 0 分。
                  </span>
                </span>
              </label>
            ) : null}

            <div className="field-group" style={{ marginBottom: 0 }}>
              <label htmlFor={scoreCommentId} className="field-label">
                补充评语（可选）
              </label>
              <textarea
                id={scoreCommentId}
                rows={2}
                className="text-area"
                value={draft.scoreComment}
                disabled={!canEdit}
                placeholder="可选：补充评分理由或修改建议..."
                onChange={(e) =>
                  setDraft((prev) => ({ ...prev, scoreComment: e.target.value }))
                }
              />
            </div>
          </section>
        ) : null}

        {isSecret ? (
          <section
            className="t55-secret-card"
            aria-label={isSecretUncertain ? '凭据交付未确认核对提示' : '凭据转宿主提示'}
          >
            <div className="t55-summary-head">
              <span className="badge warn">
                <LockOutlined aria-hidden="true" />{' '}
                {isSecretUncertain ? '交付未确认 · 禁止重发' : '仅受信宿主可处理'}
              </span>
              {effectiveSecret ? (
                <span className="badge">{formatSecretKindLabel(effectiveSecret.kind)}</span>
              ) : null}
            </div>

            {isSecretUncertain ? (
              <div className="status-banner warn" role="alert" aria-live="polite">
                <strong>凭据交付结果未确认（已停止且禁止重发）：</strong>
                本机受信宿主已向接收方发起凭据交付，但未收到确认回执；系统已持久锁定同一题，即使重启后台也不会再次派发。请先向接收方核对是否已收到，点击下方「只读核对最新状态」刷新；核实后若需解除目标阻塞以另行发起新提问，可使用下方「安全结束此未确认问题」（网页绝不会越权标为已交付）。
              </div>
            ) : (
              <div className="t55-impact-note">
                网页受限通道不会收集、传输或记录任何密码与密钥。请前往本机受信宿主终端（TEDA TUI），在同一目标「
                {binding.goalTitle}」（{binding.goalId} · r{binding.goalRevision}
                ）下完成此凭据提交；宿主完成后后台推进原步骤，网页可通过自动轮询或点击下方「核对宿主是否已完成」同步收起并恢复原目标状态，原输入草稿保持不变。
              </div>
            )}

            {effectiveSecret ? (
              <dl className="t55-meta-grid">
                <div className="t55-meta-row">
                  <dt>凭据类型</dt>
                  <dd>{formatSecretKindLabel(effectiveSecret.kind)}</dd>
                </div>
                <div className="t55-meta-row">
                  <dt>接收服务</dt>
                  <dd className="mono">{effectiveSecret.receiver_service}</dd>
                </div>
                <div className="t55-meta-row">
                  <dt>使用目的</dt>
                  <dd>{effectiveSecret.purpose}</dd>
                </div>
                <div className="t55-meta-row">
                  <dt>有效期</dt>
                  <dd>{effectiveSecret.ttl_seconds} 秒</dd>
                </div>
                {effectiveSecret.delivery_id ? (
                  <div className="t55-meta-row">
                    <dt>交付编号</dt>
                    <dd className="mono">{effectiveSecret.delivery_id}</dd>
                  </div>
                ) : null}
                {effectiveSecret.attempted_at ? (
                  <div className="t55-meta-row">
                    <dt>发起时间</dt>
                    <dd className="mono">{effectiveSecret.attempted_at}</dd>
                  </div>
                ) : null}
              </dl>
            ) : null}
          </section>
        ) : null}

        {!isSecret && validation.error && !isInactive && !uncertain ? (
          <div className="status-banner warn" role="status" aria-live="polite">
            {validation.error}
          </div>
        ) : null}

        {!uncertain && (!isInactive || (isSecretUncertain && liveValidation.state === 'expired')) ? (
          <div className="t55-cancel-zone">
            {!showCancelBox ? (
              <button
                type="button"
                className="btn btn-ghost btn-sm"
                disabled={submitting}
                onClick={() => setShowCancelBox(true)}
              >
                {isSecretUncertain
                  ? '需要安全结束此未确认问题？'
                  : isSecret
                    ? '需要取消此凭据待答问题？'
                    : '需要取消此待答问题？'}
              </button>
            ) : isSecret ? (
              <div
                className="t55-section-box"
                role="region"
                aria-label={isSecretUncertain ? '安全结束未确认凭据二次确认' : '取消凭据待答二次确认'}
              >
                <div className="t55-section-title">
                  {isSecretUncertain
                    ? '确认安全结束此未确认凭据问题'
                    : '确认取消此凭据待答问题'}
                </div>
                <div className="t55-impact-note">
                  {isSecretUncertain
                    ? '确认后果：本题将归档为「已取消 / 交付未确认」，绝不会标为已交付，也不会重发凭据；目标解除阻塞后可由本机受信宿主另行发起新提问。为防误贴密钥，凭据题结束不收集、不提交也不保存任何备注。'
                    : '确认后果：本题将被显式取消（不提交任何凭据，绝不会标为已交付），目标解除阻塞后如需提供凭据可由本机受信宿主另行发起。为防误贴密钥，凭据题取消不收集、不提交也不保存任何备注。'}
                </div>
                <div style={{ display: 'flex', gap: 8, flexWrap: 'wrap' }}>
                  <button
                    type="button"
                    className="btn btn-sm btn-danger"
                    disabled={submitting}
                    onClick={() => onSubmitCancel('')}
                  >
                    {submitting
                      ? '处理中...'
                      : isSecretUncertain
                        ? '确认安全结束此问题'
                        : '确认取消此问题'}
                  </button>
                  <button
                    type="button"
                    className="btn btn-sm btn-ghost"
                    disabled={submitting}
                    onClick={() => setShowCancelBox(false)}
                  >
                    {isSecretUncertain ? '暂不结束' : '收起取消选项'}
                  </button>
                </div>
              </div>
            ) : (
              <div className="t55-section-box">
                <div className="t55-section-title">
                  显式取消此待答问题（不提交答复）
                </div>
                <label htmlFor={cancelReasonId} className="field-label">
                  取消说明（可选）
                </label>
                <input
                  id={cancelReasonId}
                  type="text"
                  className="text-input"
                  value={cancelReason}
                  disabled={submitting}
                  placeholder="例如：暂不处理或条件已改变"
                  onChange={(e) => setCancelReason(e.target.value)}
                />
                <div style={{ display: 'flex', gap: 8, flexWrap: 'wrap' }}>
                  <button
                    type="button"
                    className="btn btn-sm btn-danger"
                    disabled={submitting}
                    onClick={() => onSubmitCancel(cancelReason)}
                  >
                    {submitting ? '处理中...' : '确认取消此问题'}
                  </button>
                  <button
                    type="button"
                    className="btn btn-sm btn-ghost"
                    disabled={submitting}
                    onClick={() => setShowCancelBox(false)}
                  >
                    收起取消选项
                  </button>
                </div>
              </div>
            )}
          </div>
        ) : null}
      </form>
    </NativeDialog>
  );
}
