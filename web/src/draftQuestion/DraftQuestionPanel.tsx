import React, { useEffect, useId, useMemo, useRef, useState } from 'react';
import { ExclamationCircleOutlined, ReloadOutlined, SendOutlined } from '@ant-design/icons';
import type { BudgetQuote } from '../api/types';
import {
  runeCount,
  toggleMultiCustomSelection,
  toggleMultiSelection,
  type QuestionAnswerDraft,
  validateQuestionDraft,
  type QuestionBinding,
} from '../t55/questionUtils';
import type { DraftQuestionBinding } from './draftQuestionUtils';
import type { UncertainDraftAnswer } from './useDraftQuestion';
import './draftQuestion.css';

export interface DraftQuestionPanelProps {
  binding: DraftQuestionBinding;
  answerDraft: QuestionAnswerDraft;
  onAnswerDraftChange: (next: QuestionAnswerDraft) => void;
  submitting: boolean;
  uncertain: UncertainDraftAnswer | null;
  errorMessage: string;
  budgetQuote: BudgetQuote | null;
  expanded: boolean;
  onSubmitAnswer: () => void;
  onCancelQuestion: (reason?: string) => void;
  onVerifyReadOnly: () => void;
  onRetrySameCommand: () => void;
  onConfirmBudget: () => void;
  onDeclineBudget: () => void;
  onCollapse: () => void;
  onExpand: () => void;
  onRestoreComposerFocus: () => void;
}

function toQuestionBinding(binding: DraftQuestionBinding): QuestionBinding {
  return {
    instanceId: binding.instanceId,
    goalId: '',
    goalTitle: '',
    goalObjective: '',
    goalRevision: 0,
    goalSpecRevision: 0,
    questionId: binding.questionId,
    questionRevision: binding.questionRevision,
    kind: binding.kind,
    kindLabel: binding.kindLabel,
    prompt: binding.prompt,
    purpose: binding.purpose,
    expiresAt: binding.expiresAt,
    displayedOptions: binding.options,
    allowCustom: binding.allowCustom,
    allowEmpty: binding.allowEmpty,
    minSelect: binding.minSelect,
    maxSelect: binding.maxSelect,
    minLength: binding.minLength,
    maxLength: binding.maxLength,
    score: null,
    secret: null,
  };
}

/**
 * 对话内草稿期待答面板：就地显示问题并复用 t55 的题型校验与选项控件样式。
 * 只处理单选、多选、自填；提交与取消都显式进行，Esc/关闭仅收起，绝不推断同意或代答。
 */
export function DraftQuestionPanel({
  binding,
  answerDraft,
  onAnswerDraftChange,
  submitting,
  uncertain,
  errorMessage,
  budgetQuote,
  expanded,
  onSubmitAnswer,
  onCancelQuestion,
  onVerifyReadOnly,
  onRetrySameCommand,
  onConfirmBudget,
  onDeclineBudget,
  onCollapse,
  onExpand,
  onRestoreComposerFocus,
}: DraftQuestionPanelProps) {
  const [showCancelBox, setShowCancelBox] = useState(false);
  const [cancelReason, setCancelReason] = useState('');
  const panelRef = useRef<HTMLElement | null>(null);
  const expandBtnRef = useRef<HTMLButtonElement | null>(null);
  const focusExpandOnCollapseRef = useRef(false);
  // 仅在新问题到达或重新展开时自动聚焦；同一道题的轮询刷新、归属补齐不得抢走输入框焦点
  const lastAutoFocusQuestionRef = useRef('');
  const titleId = useId();
  const statusId = useId();
  const singleGroupName = useId();
  const customInputId = useId();
  const textInputId = useId();
  const cancelReasonId = useId();

  const key = `${binding.ownerKey}\u0000${binding.questionId}\u0000${binding.questionRevision}`;
  useEffect(() => {
    setShowCancelBox(false);
    setCancelReason('');
  }, [key]);

  const validation = useMemo(
    () => validateQuestionDraft(toQuestionBinding(binding), answerDraft),
    [answerDraft, binding],
  );
  const canEdit = !submitting && !uncertain && !budgetQuote;
  const canSubmit = canEdit && validation.ready;

  // 新问题到达或展开时把焦点移到面板，便于键盘直接作答；
  // 若存在更高优先级模态弹窗（审批/待答/队列/任务确认），绝不抢夺其焦点。
  useEffect(() => {
    if (!expanded) {
      // 收起后再次展开视为一次新的作答意图，允许重新聚焦
      lastAutoFocusQuestionRef.current = '';
      if (focusExpandOnCollapseRef.current) {
        focusExpandOnCollapseRef.current = false;
        if (!document.querySelector('dialog[open]')) {
          expandBtnRef.current?.focus();
        }
      }
      return;
    }
    if (document.querySelector('dialog[open]')) return;
    const el = panelRef.current;
    if (!el) return;
    const active = document.activeElement as HTMLElement | null;
    if (active && el.contains(active)) return;
    const questionKey = `${binding.questionId}\u0000${binding.questionRevision}`;
    if (lastAutoFocusQuestionRef.current === questionKey) return;
    lastAutoFocusQuestionRef.current = questionKey;
    el.focus();
  }, [expanded, key]);

  const handleKeyDown = (e: React.KeyboardEvent<HTMLElement>) => {
    if (e.nativeEvent.isComposing || e.keyCode === 229) return;
    if (e.key === 'Escape') {
      e.preventDefault();
      e.stopPropagation();
      if (showCancelBox) {
        setShowCancelBox(false);
        return;
      }
      if (budgetQuote) {
        onDeclineBudget();
        return;
      }
      focusExpandOnCollapseRef.current = false;
      onCollapse();
      onRestoreComposerFocus();
    }
  };

  const handleCollapseClick = () => {
    focusExpandOnCollapseRef.current = true;
    onCollapse();
  };

  const updateDraft = (patch: Partial<QuestionAnswerDraft>) => {
    onAnswerDraftChange({ ...answerDraft, ...patch });
  };

  const handleSubmit = (e: React.FormEvent) => {
    e.preventDefault();
    if (!canSubmit) return;
    onSubmitAnswer();
  };

  if (!expanded) {
    return (
      <div className="dq-collapsed-bar" role="status" aria-live="polite">
        <button
          ref={expandBtnRef}
          type="button"
          className="btn btn-sm"
          aria-expanded="false"
          aria-controls={titleId}
          onClick={onExpand}
        >
          展开待答问题（{binding.kindLabel}）
        </button>
        <span className="field-help">普通输入只会加入队列，不会代为作答。</span>
      </div>
    );
  }

  return (
    <section
      ref={panelRef}
      className="dq-panel"
      tabIndex={-1}
      role="region"
      aria-labelledby={titleId}
      onKeyDown={handleKeyDown}
    >
      <div className="dq-head">
        <h3 id={titleId} className="dq-title" tabIndex={-1}>
          对话内待答 · {binding.kindLabel}
        </h3>
        <div className="dq-head-actions">
          <span className="badge mono">{binding.questionId}</span>
          <span className="badge mono">q{binding.questionRevision}</span>
          <button type="button" className="btn btn-sm btn-ghost" onClick={handleCollapseClick}>
            收起待答（稍后处理）
          </button>
        </div>
      </div>

      <div className="dq-prompt">{binding.prompt}</div>

      {binding.purpose ? (
        <div className="field-help">
          提问原因：{binding.purpose}
        </div>
      ) : null}

      {binding.expiresAt ? (
        <div className="field-help">
          截止时间：<span className="mono">{binding.expiresAt}</span>
        </div>
      ) : null}

      <div className="dq-impact-note">
        答复仅用于澄清需求并回到原对话步骤，不会授权代码修改、对外发送或替代工具审批；未发送的输入草稿会保留。
      </div>

      {uncertain ? (
        <div className="status-banner warn" role="alert" aria-live="assertive">
          <div>
            <ExclamationCircleOutlined aria-hidden="true" /> <strong>提交结果未确认：</strong>
            {uncertain.reason}
          </div>
          <div className="field-help">
            冻结命令编号：<span className="mono">{uncertain.commandId}</span> · 内容：
            {uncertain.summaryLabel}
          </div>
          {uncertain.verifiedSummary ? (
            <div className="field-help">{uncertain.verifiedSummary}</div>
          ) : null}
          <div className="dq-actions">
            <button
              type="button"
              className="btn btn-sm"
              disabled={submitting}
              onClick={onVerifyReadOnly}
            >
              <ReloadOutlined aria-hidden="true" />
              <span>只读核对最新状态</span>
            </button>
            {uncertain.verifiedStillPending ? (
              <button
                type="button"
                className="btn btn-sm btn-soft"
                disabled={submitting}
                onClick={onRetrySameCommand}
              >
                按原命令编号重新核对提交
              </button>
            ) : null}
          </div>
        </div>
      ) : null}

      {budgetQuote ? (
        <div className="status-banner warn" role="alert" aria-live="assertive">
          <div>
            <strong>提交答复前需确认参考金额：</strong>
            {budgetQuote.known
              ? `${budgetQuote.amount} ${budgetQuote.currency}（模型 ${budgetQuote.model}）`
              : `价格未知（模型 ${budgetQuote.model}）`}
            ，{budgetQuote.reason || '该金额仅为参考估算，不代表扣款。'}
          </div>
          <div className="field-help">确认后沿用原命令编号继续提交，不会重复发送答复。</div>
          <div className="dq-actions">
            <button
              type="button"
              className="btn btn-sm btn-primary"
              disabled={submitting}
              onClick={onConfirmBudget}
            >
              确认参考金额并继续提交答复
            </button>
            <button
              type="button"
              className="btn btn-sm btn-ghost"
              disabled={submitting}
              onClick={onDeclineBudget}
            >
              暂不提交
            </button>
          </div>
        </div>
      ) : null}

      {errorMessage ? (
        <div className="status-banner error" role="alert" aria-live="assertive">
          {errorMessage}
        </div>
      ) : null}

      <form className="dq-form" onSubmit={handleSubmit}>
        {binding.kind === 'single' ? (
          <fieldset className="t55-choice-fieldset" disabled={!canEdit}>
            <legend className="field-label">请选择一项（未选择不提交）</legend>
            <div className="t55-option-list">
              {binding.options.map((opt) => {
                const checked = !answerDraft.useCustom && answerDraft.selectedIds[0] === opt.id;
                return (
                  <label key={opt.id} className={`t55-option-card${checked ? ' is-selected' : ''}`}>
                    <input
                      type="radio"
                      name={singleGroupName}
                      value={opt.id}
                      checked={checked}
                      disabled={!canEdit}
                      onChange={() =>
                        updateDraft({ selectedIds: [opt.id], useCustom: false })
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
                <label
                  className={`t55-option-card${answerDraft.useCustom ? ' is-selected' : ''}`}
                >
                  <input
                    type="radio"
                    name={singleGroupName}
                    value="__custom__"
                    checked={answerDraft.useCustom}
                    disabled={!canEdit}
                    onChange={() => updateDraft({ selectedIds: [], useCustom: true })}
                  />
                  <span className="t55-option-content">
                    <span className="t55-option-title">其他（自填）</span>
                  </span>
                </label>
              ) : null}
            </div>
            {binding.allowCustom && answerDraft.useCustom ? (
              <div className="field-group" style={{ marginBottom: 0 }}>
                <label htmlFor={customInputId} className="field-label">
                  自填补充内容
                </label>
                <textarea
                  id={customInputId}
                  rows={2}
                  className="text-area"
                  value={answerDraft.customText}
                  disabled={!canEdit}
                  placeholder="请输入具体补充内容..."
                  onChange={(e) => updateDraft({ customText: e.target.value })}
                />
                <div className="field-help">
                  当前 {runeCount(answerDraft.customText)} 字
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
              {binding.minSelect > 0
                ? `至少 ${binding.minSelect} 项`
                : binding.allowEmpty
                  ? '可不选'
                  : '至少 1 项'}
              {binding.maxSelect > 0 ? `，最多 ${binding.maxSelect} 项` : ''}）
            </legend>
            <div className="t55-option-list">
              {binding.options.map((opt) => {
                const checked = answerDraft.selectedIds.includes(opt.id);
                return (
                  <label key={opt.id} className={`t55-option-card${checked ? ' is-selected' : ''}`}>
                    <input
                      type="checkbox"
                      checked={checked}
                      disabled={!canEdit}
                      onChange={() => {
                        const next = toggleMultiSelection(
                          binding.options,
                          answerDraft.selectedIds,
                          answerDraft.useCustom,
                          opt.id,
                        );
                        updateDraft({ selectedIds: next.selectedIds, useCustom: next.useCustom });
                      }}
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
                <label
                  className={`t55-option-card${answerDraft.useCustom ? ' is-selected' : ''}`}
                >
                  <input
                    type="checkbox"
                    checked={answerDraft.useCustom}
                    disabled={!canEdit}
                    onChange={(e) => {
                      const next = toggleMultiCustomSelection(
                        binding.options,
                        answerDraft.selectedIds,
                        e.target.checked,
                      );
                      updateDraft({ selectedIds: next.selectedIds, useCustom: next.useCustom });
                    }}
                  />
                  <span className="t55-option-content">
                    <span className="t55-option-title">其他（自填）</span>
                    <span className="t55-option-desc">补充额外关注点（计入总选择项数）</span>
                  </span>
                </label>
              ) : null}
            </div>
            {binding.allowCustom && answerDraft.useCustom ? (
              <div className="field-group" style={{ marginBottom: 0 }}>
                <label htmlFor={customInputId} className="field-label">
                  其他补充内容
                </label>
                <textarea
                  id={customInputId}
                  rows={2}
                  className="text-area"
                  value={answerDraft.customText}
                  disabled={!canEdit}
                  placeholder="请输入补充项..."
                  onChange={(e) => updateDraft({ customText: e.target.value })}
                />
                <div className="field-help">
                  当前 {runeCount(answerDraft.customText)} 字
                  {binding.minLength > 0 ? ` · 至少 ${binding.minLength} 字` : ''}
                  {binding.maxLength > 0 ? ` · 最多 ${binding.maxLength} 字` : ''}
                </div>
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
              id={textInputId}
              rows={4}
              className="text-area"
              value={answerDraft.text}
              disabled={!canEdit}
              placeholder="输入补充条件、预算或操作方式，支持多行换行..."
              onChange={(e) => updateDraft({ text: e.target.value })}
            />
            <div className="field-help">
              当前 {runeCount(answerDraft.text)} 字
              {binding.minLength > 0 ? ` · 至少 ${binding.minLength} 字` : ''}
              {binding.maxLength > 0 ? ` · 最多 ${binding.maxLength} 字` : ''}
              {binding.allowEmpty ? ' · 允许留空' : ' · 不能为空'}
            </div>
          </div>
        ) : null}

        {validation.error && !uncertain && !budgetQuote ? (
          <div className="status-banner warn" role="status" aria-live="polite" id={statusId}>
            {validation.error}
          </div>
        ) : null}

        {!budgetQuote ? (
          <div className="dq-actions">
            {/* 未确认锁定期间仍展示提交按钮但保持禁用，明确“不能换号重发”，而不是让按钮凭空消失 */}
            <button
              type="submit"
              className="btn btn-primary"
              disabled={!canSubmit || submitting}
            >
              <SendOutlined aria-hidden="true" />
              <span>{submitting ? '提交中...' : '提交答复'}</span>
            </button>
            {!uncertain && !showCancelBox ? (
              <button
                type="button"
                className="btn btn-ghost btn-sm"
                disabled={submitting}
                onClick={() => setShowCancelBox(true)}
              >
                需要取消此待答问题？
              </button>
            ) : null}
          </div>
        ) : null}

        {showCancelBox && !uncertain && !budgetQuote ? (
          <div className="t55-section-box dq-cancel-zone">
            <div className="t55-section-title">显式取消此待答问题（不提交答复）</div>
            <label htmlFor={cancelReasonId} className="field-label">
              取消说明（可选，仅用于本机提示）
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
            <div className="dq-actions">
              <button
                type="button"
                className="btn btn-sm btn-danger"
                disabled={submitting}
                onClick={() => {
                  setShowCancelBox(false);
                  onCancelQuestion(cancelReason);
                  setCancelReason('');
                }}
              >
                确认取消此问题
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
        ) : null}
      </form>
    </section>
  );
}
