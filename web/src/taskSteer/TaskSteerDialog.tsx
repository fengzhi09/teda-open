import { type RefObject, useId } from 'react';
import {
  CheckCircleOutlined,
  ExclamationCircleOutlined,
  ReloadOutlined,
  StopOutlined,
  SwapOutlined,
} from '@ant-design/icons';
import { NativeDialog } from '../components/NativeDialog';
import type { TaskDetailOut } from '../api/types';
import { TaskSteerAssertionEditor } from './TaskSteerAssertionEditor';
import {
  formatAssertionSummary,
  formatProfileLabel,
  steerAcceptanceStatusLabel,
  steerApplyModeLabel,
  steerDispatchKindLabel,
  steerNextActionsLabel,
  steerStagedDispatchSummary,
  steerStatusLabel,
  steerTimingLabel,
  summarizeBudgetImpact,
  summarizeCostImpact,
  utf8ByteLength,
  validateAssertionDrafts,
} from './taskSteerUtils';
import type { TaskSteerController } from './useTaskSteerController';
import type { TaskSteerApplyMode } from './types';
import './taskSteer.css';

export interface TaskSteerDialogProps {
  controller: TaskSteerController;
  taskDetail: TaskDetailOut | null;
  fallbackFocusRef?: RefObject<HTMLElement | null>;
}

/**
 * 长任务运行中补充要求与换模型结构化确认对话框：
 * - 复用 NativeDialog（原生 <dialog>、Esc 只关闭、Tab 循环、可见中文关闭按钮与焦点恢复）；
 * - 显式展示绑定上下文、结构化目标/模型差异、不变边界、生效时机与预算参考影响；
 * - 严格要求显式勾选确认后才发起写入；Enter/Esc/关闭均不代替确认；
 * - 未知结果禁止自动重发，仅允许只读核对原任务与核对未落盘后按原 command_id 重试。
 */
export function TaskSteerDialog({
  controller,
  taskDetail,
  fallbackFocusRef,
}: TaskSteerDialogProps) {
  const additionId = useId();
  const profileId = useId();
  const applyModeId = useId();
  const confirmCheckId = useId();

  const {
    availability,
    open,
    mode,
    draft,
    targetSteerId,
    preview,
    previewLoading,
    previewError,
    previewStale,
    refreshing,
    driftNotice,
    submitting,
    submitError,
    confirmedChecked,
    uncertain,
    binding,
    priorityAction,
    priorityNotice,
  } = controller;

  const title =
    mode === 'edit'
      ? '编辑待生效调整（补充要求 / 换模型）'
      : mode === 'cancel'
        ? '撤回待生效调整'
        : '运行中补充要求 / 换模型';

  const pendingRecord =
    taskDetail?.steer?.pending &&
    (!targetSteerId || taskDetail.steer.pending.steer_id === targetSteerId)
      ? taskDetail.steer.pending
      : preview?.current_pending;

  const costSummary = summarizeCostImpact(preview?.cost_impact);
  const budgetSummary = summarizeBudgetImpact(preview?.cost_impact.budget);
  const stagedSummary = steerStagedDispatchSummary(preview);
  const nextActionsText = steerNextActionsLabel(preview?.next_actions ?? preview?.timing.next_actions);
  const additionBytes = utf8ByteLength(draft.addition);
  const maxGoalBytes = preview?.diff.goal.max_goal_bytes ?? 0;
  const assertionValidation = validateAssertionDrafts(draft.assertions ?? []);
  const canChooseReplan =
    (preview?.stage ?? taskDetail?.stage) === 'paused' ||
    preview?.timing.apply_mode === 'replan_dispatch';

  const blockedReason = priorityNotice || preview?.blocked_reason || '';

  const canSubmit = (() => {
    if (submitting || refreshing || previewLoading || Boolean(uncertain) || Boolean(priorityAction)) {
      return false;
    }
    if (!confirmedChecked || !binding) return false;
    if (mode === 'cancel') {
      return availability.cancel && Boolean(targetSteerId) && Boolean(pendingRecord);
    }
    if (!assertionValidation.valid) return false;
    if (previewStale || !preview?.preview_digest) return false;
    if (mode === 'edit') {
      return availability.edit && Boolean(targetSteerId) && preview.can_edit;
    }
    return availability.confirm && preview.can_apply;
  })();

  const backendRefuses =
    mode !== 'cancel' &&
    Boolean(preview) &&
    (Boolean(preview?.blocked_reason) ||
      (mode === 'edit' ? !preview?.can_edit : !preview?.can_apply));
  const submitLabel =
    mode === 'cancel'
      ? submitting
        ? '撤回中...'
        : '确认撤回调整'
      : mode === 'edit'
        ? submitting
          ? '保存中...'
          : '确认保存编辑'
        : backendRefuses
          ? '当前不可提交'
          : submitting
            ? '提交中...'
            : stagedSummary
              ? '确认仅暂存调整'
              : '确认发起调整';

  const footer = (
    <div className="ts-dialog-footer">
      <span className="ts-footer-note">
        关闭或按 Esc 不会提交修改，原输入草稿将保留。
      </span>
      <button
        type="button"
        className="btn btn-sm"
        disabled={refreshing || submitting}
        onClick={() => void controller.refreshCrossClient()}
      >
        <ReloadOutlined aria-hidden="true" />
        <span>{refreshing ? '核对中...' : '跨端刷新核对'}</span>
      </button>
      <button type="button" className="btn btn-sm btn-ghost" onClick={controller.closeDialog}>
        取消（保留输入）
      </button>
      <button
        type="button"
        className={`btn btn-sm ${mode === 'cancel' ? 'btn-danger' : 'btn-primary'}`}
        disabled={!canSubmit}
        onClick={() => void controller.submitConfirmed()}
      >
        {mode === 'cancel' ? (
          <StopOutlined aria-hidden="true" />
        ) : (
          <CheckCircleOutlined aria-hidden="true" />
        )}
        <span>{submitLabel}</span>
      </button>
    </div>
  );

  return (
    <NativeDialog
      open={open}
      title={title}
      onClose={controller.closeDialog}
      footer={footer}
      size="wide"
      closeLabel="关闭"
      fallbackFocusRef={fallbackFocusRef}
    >
      <div className="ts-dialog-scroll" data-testid="task-steer-dialog">
        <div role="status" aria-live="polite" className="ts-live-region">
          {previewLoading ? '正在获取只读差异与影响预览...' : ''}
          {!previewLoading && refreshing ? '正在跨端只读核对最新任务状态...' : ''}
          {!previewLoading && !refreshing && driftNotice ? driftNotice : ''}
        </div>

        {priorityAction ? (
          <div className="status-banner warn" role="alert" data-testid="ts-priority-banner">
            <ExclamationCircleOutlined aria-hidden="true" />{' '}
            {priorityNotice || '当前任务处于优先控制状态，暂停新增或编辑调整。'}
          </div>
        ) : null}

        {submitError ? (
          <div className="status-banner error" role="alert">
            {submitError}
          </div>
        ) : null}

        {previewError ? (
          <div className="status-banner error" role="alert">
            {previewError}
          </div>
        ) : null}

        {uncertain ? (
          <section className="ts-section ts-uncertain" aria-label="未知提交结果核对" data-testid="ts-uncertain-box">
            <h3 className="ts-section-title">提交结果未知（未自动重发）</h3>
            <div className="ts-note">
              命令编号 <span className="mono">{uncertain.commandId}</span> 未收到确定回执：
              {uncertain.reason}。为避免重复派发，已停止自动重发，请先只读核对原任务。
            </div>
            {uncertain.verifiedSummary ? (
              <div className="status-banner" role="status">
                {uncertain.verifiedSummary}
                {uncertain.verifiedAt ? `（核对时间 ${uncertain.verifiedAt}）` : ''}
              </div>
            ) : null}
            <div className="ts-inline-actions">
              <button
                type="button"
                className="btn btn-sm btn-primary"
                disabled={refreshing || submitting}
                onClick={() => void controller.verifyUncertainReadOnly()}
              >
                <ReloadOutlined aria-hidden="true" />
                <span>{refreshing ? '核对中...' : '只读核对原任务'}</span>
              </button>
              {uncertain.canRetrySameCommand ? (
                <button
                  type="button"
                  className="btn btn-sm"
                  disabled={submitting || refreshing}
                  onClick={() => void controller.retryUncertainSameCommand()}
                >
                  按原命令编号重试（{uncertain.commandId}）
                </button>
              ) : null}
              <button
                type="button"
                className="btn btn-sm btn-ghost"
                disabled={submitting}
                onClick={controller.dismissUncertain}
              >
                收起提示（保留草稿）
              </button>
            </div>
          </section>
        ) : null}

        {binding ? (
          <section className="ts-section" aria-label="绑定上下文核对">
            <h3 className="ts-section-title">绑定上下文</h3>
            <dl className="ts-prop-list">
              <div className="ts-prop-row">
                <dt>目标</dt>
                <dd>
                  {binding.goalTitle || '未命名目标'}{' '}
                  {binding.goalId ? <span className="mono">({binding.goalId})</span> : null}
                </dd>
              </div>
              <div className="ts-prop-row">
                <dt>后台实例</dt>
                <dd className="mono">{binding.instanceId || '未知'}</dd>
              </div>
              <div className="ts-prop-row">
                <dt>工作区 / 项目</dt>
                <dd>
                  {binding.workspaceLabel || binding.workspaceRef || '未知'}
                  {binding.workspaceRef ? (
                    <span className="mono"> · {binding.workspaceRef}</span>
                  ) : null}
                  {binding.workspaceId ? (
                    <span className="mono"> · {binding.workspaceId}</span>
                  ) : null}
                </dd>
              </div>
              <div className="ts-prop-row">
                <dt>任务与修订</dt>
                <dd className="mono">
                  {binding.taskId} · r{binding.revision}（{binding.stage || '未知阶段'}）
                </dd>
              </div>
              <div className="ts-prop-row">
                <dt>绑定运行</dt>
                <dd className="mono">{binding.run || '尚无活动运行'}</dd>
              </div>
              {binding.configRevision ? (
                <div className="ts-prop-row">
                  <dt>配置修订</dt>
                  <dd className="mono">{binding.configRevision}</dd>
                </div>
              ) : null}
              {binding.steerId ? (
                <div className="ts-prop-row">
                  <dt>调整编号</dt>
                  <dd className="mono">{binding.steerId}</dd>
                </div>
              ) : null}
              {binding.previewDigest ? (
                <div className="ts-prop-row">
                  <dt>预览校验摘要</dt>
                  <dd className="mono">{binding.previewDigest}</dd>
                </div>
              ) : null}
            </dl>
          </section>
        ) : null}

        {mode === 'cancel' ? (
          <section className="ts-section" aria-label="撤回待生效调整详情">
            <h3 className="ts-section-title">待撤回条目摘要</h3>
            {pendingRecord ? (
              <dl className="ts-prop-list">
                <div className="ts-prop-row">
                  <dt>状态</dt>
                  <dd>
                    {steerStatusLabel(pendingRecord.status)}
                    {pendingRecord.edit_count ? ` · 已编辑 ${pendingRecord.edit_count} 次` : ''}
                  </dd>
                </div>
                <div className="ts-prop-row">
                  <dt>原计划生效点</dt>
                  <dd>
                    {steerTimingLabel(pendingRecord.effective_timing)}
                    {pendingRecord.safe_point ? `（${pendingRecord.safe_point}）` : ''}
                  </dd>
                </div>
                <div className="ts-prop-row">
                  <dt>补充要求内容</dt>
                  <dd>{pendingRecord.diff.goal.addition || '（未变更目标文本）'}</dd>
                </div>
                <div className="ts-prop-row">
                  <dt>执行档位 / 模型</dt>
                  <dd>
                    {pendingRecord.diff.profile.changed
                      ? `${formatProfileLabel(pendingRecord.diff.profile.before)} -> ${formatProfileLabel(pendingRecord.diff.profile.after)}`
                      : `保持 ${formatProfileLabel(pendingRecord.diff.profile.before)}`}
                  </dd>
                </div>
                {pendingRecord.diff.acceptance ? (
                  <div className="ts-prop-row">
                    <dt>补充验收断言</dt>
                    <dd>
                      {steerAcceptanceStatusLabel(pendingRecord.diff.acceptance.status)}
                      {pendingRecord.diff.acceptance.assertions?.length
                        ? `（${pendingRecord.diff.acceptance.assertions.length} 条：${pendingRecord.diff.acceptance.assertions.map(formatAssertionSummary).join('；')}）`
                        : ''}
                    </dd>
                  </div>
                ) : null}
              </dl>
            ) : (
              <div className="status-banner warn" role="status">
                未找到该待生效调整，可能已在另一端生效或撤回。请点击「跨端刷新核对」。
              </div>
            )}
            <div className="ts-note">
              撤回仅移除尚未生效的排队调整，不会中断当前正在执行的任务。暂停、恢复与停止请使用原控制入口。
            </div>
          </section>
        ) : (
          <>
            <section className="ts-section" aria-label="补充要求与模型档位编辑">
              <h3 className="ts-section-title">变更内容输入</h3>
              <div className="ts-form-row">
                <label htmlFor={additionId} className="field-label">
                  补充要求（留空则仅切换允许模型/档位）
                </label>
                <textarea
                  id={additionId}
                  className="composer-textarea ts-textarea"
                  rows={3}
                  value={draft.addition}
                  disabled={submitting}
                  placeholder="例如：补充边界单测，输出变更清单；不扩大工作区范围。"
                  onChange={(e) => controller.updateDraft({ addition: e.target.value })}
                />
                <div className="field-help">
                  当前补充 {additionBytes} 字节
                  {maxGoalBytes > 0 ? ` · 目标总上限 ${maxGoalBytes} 字节` : ''}
                </div>
              </div>

              <div className="ts-form-grid">
                <div className="ts-form-row">
                  <label htmlFor={profileId} className="field-label">
                    可选执行档位 / 允许模型（仅后台已登记选项）
                  </label>
                  <select
                    id={profileId}
                    className="ts-select"
                    value={draft.profileRef}
                    disabled={submitting || !preview?.available_profiles?.length}
                    onChange={(e) => controller.updateDraft({ profileRef: e.target.value })}
                  >
                    {!preview?.available_profiles?.length ? (
                      <option value={draft.profileRef}>
                        {draft.profileRef || '等待只读预览载入已登记档位...'}
                      </option>
                    ) : (
                      preview.available_profiles.map((opt) => {
                        const disabledOpt = !opt.available || !opt.compatible;
                        const reason = opt.unavailable_reason || opt.incompatible_reason;
                        const tag = opt.current ? '（当前）' : disabledOpt ? '（不可选）' : '';
                        return (
                          <option
                            key={opt.profile_ref}
                            value={opt.profile_ref}
                            disabled={disabledOpt}
                          >
                            {formatProfileLabel(opt)}
                            {tag}
                            {reason ? ` - ${reason}` : ''}
                          </option>
                        );
                      })
                    )}
                  </select>
                </div>

                <div className="ts-form-row">
                  <label htmlFor={applyModeId} className="field-label">
                    生效方式
                  </label>
                  <select
                    id={applyModeId}
                    className="ts-select"
                    value={draft.applyMode}
                    disabled={submitting || !canChooseReplan}
                    onChange={(e) =>
                      controller.updateDraft({ applyMode: e.target.value as TaskSteerApplyMode })
                    }
                  >
                    <option value="safe_point">{steerApplyModeLabel('safe_point')}</option>
                    {canChooseReplan ? (
                      <option value="replan_dispatch">
                        {steerApplyModeLabel('replan_dispatch')}
                      </option>
                    ) : null}
                  </select>
                </div>
              </div>

              <div className="ts-form-row">
                <div className="field-label">
                  声明式验收断言（可选；留空则保留未提供断言的用法）
                </div>
                <TaskSteerAssertionEditor
                  drafts={draft.assertions ?? []}
                  onChange={(nextAssertions) =>
                    controller.updateDraft({ assertions: nextAssertions })
                  }
                  disabled={submitting}
                  emptyHint="当前未附加声明式验收断言。你可以直接提交补充要求；既有机器验收通过后将自动进入冻结候选人工复核，不会自动标为全目标成功。"
                  addLabel="添加声明式断言"
                  idPrefix="ts-steer-asrt"
                  testId="ts-steer-assertion-editor"
                />
              </div>

              <div className="ts-inline-actions">
                <button
                  type="button"
                  className="btn btn-sm"
                  disabled={
                    previewLoading || submitting || !availability.preview || !assertionValidation.valid
                  }
                  onClick={() => void controller.runPreview()}
                >
                  <SwapOutlined aria-hidden="true" />
                  <span>{previewLoading ? '预览计算中...' : '刷新只读预览'}</span>
                </button>
                {previewStale ? (
                  <span className="field-help" role="status">
                    草稿已变更或尚未获取匹配预览（含声明式断言），请先点击「刷新只读预览」核对差异与影响。
                  </span>
                ) : null}
              </div>
            </section>

            {preview ? (
              <>
                <section className="ts-section" aria-label="变更内容与不变边界">
                  <h3 className="ts-section-title">差异预览与不变边界</h3>
                  <div className="ts-summary-strip">
                    <span className={`badge ${preview.diff.scope_unchanged ? 'accent' : 'warn'}`}>
                      {preview.diff.scope_unchanged ? '工作范围未扩大' : '工作范围有变化'}
                    </span>
                    <span className={`badge ${preview.diff.verifier_unchanged ? 'accent' : 'warn'}`}>
                      {preview.diff.verifier_unchanged ? '验收器未变更' : '验收器有变化'}
                    </span>
                    {preview.diff.verifier_ref ? (
                      <span className="badge mono">验收器 {preview.diff.verifier_ref}</span>
                    ) : null}
                  </div>

                  <div className="ts-diff-grid">
                    <div className="ts-diff-card">
                      <div className="ts-diff-label">
                        变更前目标（{preview.diff.goal.before_bytes} 字节）
                      </div>
                      <pre className="ts-diff-pre">{preview.diff.goal.before_goal || '（空）'}</pre>
                    </div>
                    <div className="ts-diff-card is-after">
                      <div className="ts-diff-label">
                        变更后目标（{preview.diff.goal.after_bytes} / {preview.diff.goal.max_goal_bytes} 字节）
                      </div>
                      <pre className="ts-diff-pre">{preview.diff.goal.after_goal || '（空）'}</pre>
                    </div>
                  </div>

                  <dl className="ts-prop-list">
                    <div className="ts-prop-row">
                      <dt>档位与模型变更</dt>
                      <dd>
                        {preview.diff.profile.changed
                          ? `${formatProfileLabel(preview.diff.profile.before)} -> ${formatProfileLabel(preview.diff.profile.after)}`
                          : `不变（${formatProfileLabel(preview.diff.profile.before)}）`}
                      </dd>
                    </div>
                    {preview.diff.allowed_paths?.length ? (
                      <div className="ts-prop-row">
                        <dt>允许路径边界</dt>
                        <dd className="mono">{preview.diff.allowed_paths.join('、')}</dd>
                      </div>
                    ) : null}
                    {preview.diff.acceptance ? (
                      <div className="ts-prop-row" data-testid="ts-preview-acceptance">
                        <dt>补充验收绑定</dt>
                        <dd>
                          <div>
                            <span
                              className={`badge ${
                                preview.diff.acceptance.status === 'bound'
                                  ? 'accent'
                                  : preview.diff.acceptance.status === 'pending_verification'
                                    ? 'warn'
                                    : ''
                              }`}
                            >
                              {steerAcceptanceStatusLabel(preview.diff.acceptance.status)}
                            </span>
                            {preview.diff.acceptance.assertion_digest ? (
                              <span className="mono">
                                {' '}
                                · {preview.diff.acceptance.assertion_digest}
                              </span>
                            ) : null}
                          </div>
                          {preview.diff.acceptance.summary ? (
                            <div className="field-help">{preview.diff.acceptance.summary}</div>
                          ) : null}
                          {preview.diff.acceptance.assertions?.length ? (
                            <ul className="ts-mini-list">
                              {preview.diff.acceptance.assertions.map((item, idx) => (
                                <li key={`${item.kind}-${item.path}-${idx}`} className="mono">
                                  {formatAssertionSummary(item)}
                                </li>
                              ))}
                            </ul>
                          ) : null}
                        </dd>
                      </div>
                    ) : null}
                  </dl>
                </section>

                <section className="ts-section" aria-label="生效点与执行影响">
                  <h3 className="ts-section-title">生效点与影响</h3>
                  <dl className="ts-prop-list">
                    <div className="ts-prop-row">
                      <dt>生效时机</dt>
                      <dd>{steerTimingLabel(preview.timing.effective_timing)}</dd>
                    </div>
                    <div className="ts-prop-row">
                      <dt>安全点说明</dt>
                      <dd>{preview.timing.safe_point_summary || preview.timing.safe_point || '未知'}</dd>
                    </div>
                    <div className="ts-prop-row">
                      <dt>派发语义</dt>
                      <dd>
                        {steerDispatchKindLabel(preview.timing.dispatch_kind)}
                        {!preview.timing.treated_as_resume &&
                        preview.timing.dispatch_kind === 'replan_new_run'
                          ? '（不会复用旧计划作为恢复）'
                          : ''}
                      </dd>
                    </div>
                    <div className="ts-prop-row">
                      <dt>影响项</dt>
                      <dd>
                        {[
                          preview.timing.requires_replan ? '需要重规划' : '沿当前计划推进',
                          preview.timing.requires_reapproval ? '需重新审批' : '无需重审批',
                          preview.timing.requires_final_verify ? '保留独立终验' : '',
                          preview.timing.invalidates_old_plan ? '旧计划失效' : '',
                          preview.timing.invalidates_old_approvals ? '旧审批失效' : '',
                          preview.timing.invalidates_stale_context ? '旧上下文失效' : '',
                        ]
                          .filter(Boolean)
                          .join('；')}
                      </dd>
                    </div>
                    <div className="ts-prop-row">
                      <dt>保留项</dt>
                      <dd>
                        {[
                          preview.timing.preserves_checkpoint ? '保留既有检查点' : '',
                          preview.timing.preserves_prior_evidence ? '保留既有交付与验收证据' : '',
                          preview.timing.preserves_spent_usage ? '保留已耗用量记录' : '',
                        ]
                          .filter(Boolean)
                          .join('；') || '按后台策略处理'}
                      </dd>
                    </div>
                    {preview.timing.replan_nodes?.length ? (
                      <div className="ts-prop-row">
                        <dt>涉及重规划节点</dt>
                        <dd className="mono">{preview.timing.replan_nodes.join(' -> ')}</dd>
                      </div>
                    ) : null}
                  </dl>
                </section>

                {stagedSummary ? (
                  <div className="status-banner warn" role="status" data-testid="ts-staged-dispatch-banner">
                    <ExclamationCircleOutlined aria-hidden="true" /> {stagedSummary}
                  </div>
                ) : null}
                {nextActionsText ? (
                  <div className="field-help" role="status" data-testid="ts-next-actions">
                    后续动作：{nextActionsText}
                    {preview.can_dispatch_after_confirm
                      ? '；确认后可继续以重规划派发（新运行）生效。'
                      : ''}
                  </div>
                ) : null}

                <section className="ts-section" aria-label="预算与参考费用影响">
                  <h3 className="ts-section-title">预算与参考费用影响（仅参考估算，不自动扣费）</h3>
                  <dl className="ts-prop-list">
                    <div className="ts-prop-row">
                      <dt>模型变化</dt>
                      <dd className="mono">{costSummary.modelTransition}</dd>
                    </div>
                    <div className="ts-prop-row">
                      <dt>参考单价</dt>
                      <dd>{costSummary.priceSummary}</dd>
                    </div>
                    {!preview.cost_impact.budget ? (
                      <div className="ts-prop-row">
                        <dt>已累计参考用量</dt>
                        <dd>{costSummary.spentSummary}</dd>
                      </div>
                    ) : null}
                    <div className="ts-prop-row">
                      <dt>目标累计时间</dt>
                      <dd data-testid="ts-budget-goal-time">
                        {budgetSummary.goalTime}
                        {budgetSummary.goalTimeDetail ? `（${budgetSummary.goalTimeDetail}）` : ''}
                        {budgetSummary.available ? '（按目标保留，换模型、重跑或重规划都不会清零）' : ''}
                      </dd>
                    </div>
                    <div className="ts-prop-row">
                      <dt>本任务参考用量</dt>
                      <dd data-testid="ts-budget-task-spent">{budgetSummary.taskSpent}</dd>
                    </div>
                    {budgetSummary.goalSpent ? (
                      <div className="ts-prop-row">
                        <dt>目标累计参考用量</dt>
                        <dd data-testid="ts-budget-goal-spent">{budgetSummary.goalSpent}</dd>
                      </div>
                    ) : null}
                    <div className="ts-prop-row">
                      <dt>预算策略</dt>
                      <dd>{budgetSummary.policy}</dd>
                    </div>
                    <div className="ts-prop-row">
                      <dt>剩余阈值</dt>
                      <dd data-testid="ts-budget-remaining">{budgetSummary.remaining}</dd>
                    </div>
                  </dl>
                  {budgetSummary.unknownReasons.length > 0 ? (
                    <div className="status-banner warn" role="status" data-testid="ts-budget-unknown">
                      预算未知说明：{budgetSummary.unknownReasons.join('；')}
                    </div>
                  ) : null}
                  {budgetSummary.pendingAlert ? (
                    <div className="status-banner warn" role="alert" data-testid="ts-budget-alert">
                      <ExclamationCircleOutlined aria-hidden="true" /> 预算提醒：
                      {budgetSummary.pendingAlert.summary}
                      {`（${budgetSummary.pendingAlert.blocking ? '阻断重派发/调整，' : ''}正等待你的决定）`}
                      {budgetSummary.pendingAlert.allowedActions.length > 0 ? (
                        <div>可操作：{budgetSummary.pendingAlert.allowedActions.join(' / ')}</div>
                      ) : null}
                      {budgetSummary.requiresUserDecision ? (
                        <div>本次调整不会代为决定预算提醒，也不会自动授权、修改预算或重复派发。</div>
                      ) : null}
                      {budgetSummary.entryHint ? <div>{budgetSummary.entryHint}</div> : null}
                    </div>
                  ) : null}
                  {budgetSummary.notes.length > 0 ? (
                    <div className="ts-note" role="status" data-testid="ts-budget-notes">
                      {budgetSummary.notes.map((note) => (
                        <div key={note}>{note}</div>
                      ))}
                    </div>
                  ) : null}
                  {costSummary.warnings.length > 0 ? (
                    <div className="status-banner warn" role="status">
                      {costSummary.warnings.join('；')}
                    </div>
                  ) : null}
                </section>
              </>
            ) : null}
          </>
        )}

        {blockedReason ? (
          <div className="status-banner warn" role="status">
            当前不可提交：{blockedReason}
          </div>
        ) : null}

        <label className="ts-confirm-check" htmlFor={confirmCheckId}>
          <input
            id={confirmCheckId}
            type="checkbox"
            checked={confirmedChecked}
            disabled={
              submitting ||
              Boolean(uncertain) ||
              Boolean(priorityAction) ||
              (mode !== 'cancel' && previewStale)
            }
            onChange={(e) => controller.setConfirmedChecked(e.target.checked)}
          />
          <span>
            {mode === 'cancel'
              ? '我已核对目标、实例与调整编号，确认撤回这条尚未生效的调整。'
              : stagedSummary
                ? '我已核对绑定上下文、变更内容、生效点、预算影响与「仅暂存」语义，显式确认暂存本次调整（不会自动生效）。'
                : '我已核对绑定上下文、变更内容、生效点与预算影响，显式确认发起本次调整。'}
          </span>
        </label>
      </div>
    </NativeDialog>
  );
}
