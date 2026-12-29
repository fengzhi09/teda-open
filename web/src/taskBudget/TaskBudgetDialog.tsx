import { useEffect, useState } from 'react';
import type { TaskDetailOut } from '../api/types';
import { NativeDialog } from '../components/NativeDialog';
import {
  actionLabel,
  alertStatusLabel,
  normalizeAllowedScopes,
  priorityActionLabel,
  resolveTaskActivityContext,
} from './taskBudgetUtils';
import { TaskBudgetPolicyForm } from './TaskBudgetPolicyForm';
import {
  AttemptList,
  GapList,
  ModelRows,
  PolicyRows,
  RecentEvents,
  ReferenceOnlyNote,
  TimeRows,
  UsageCurrencyList,
} from './TaskBudgetSummary';
import type {
  TaskBudgetAction,
  TaskBudgetAlertBinding,
  TaskBudgetGetOut,
  TaskBudgetPolicy,
  TaskBudgetPrefsOut,
  TaskBudgetFuncAvailability,
  TaskBudgetScope,
  UncertainTaskBudgetCommand,
} from './types';
import './taskBudget.css';

export interface TaskBudgetDialogProps {
  open: boolean;
  /** alert：处理后端待处理提醒；detail：只读查看与调整入口 */
  mode: 'alert' | 'detail';
  binding: TaskBudgetAlertBinding | null;
  snapshot: TaskBudgetGetOut | null;
  taskDetail?: TaskDetailOut | null;
  prefs?: TaskBudgetPrefsOut | null;
  availability: TaskBudgetFuncAvailability;
  submitting: boolean;
  errorMessage: string;
  uncertain: UncertainTaskBudgetCommand | null;
  onClose: () => void;
  onAction: (action: TaskBudgetAction, policy?: TaskBudgetPolicy) => void;
  onReconcile: () => void;
  onCheckNow: () => void;
  onViewDetails: () => void;
  onOpenAlert: () => void;
  onOpenPolicy: () => void;
  onOpenPrefs: () => void;
  onVerifyUncertain: () => void;
  onRetryUncertain: () => void;
  onDismissUncertain: () => void;
}

function TriggerList({ binding }: { binding: TaskBudgetAlertBinding }) {
  const triggers = binding.alert.triggers ?? [];
  if (triggers.length === 0) {
    return <div className="field-help">后台未提供触发说明，请核对原任务。</div>;
  }
  return (
    <ul className="tb-trigger-list" aria-label="提醒触发原因">
      {triggers.map((t, idx) => (
        <li key={`${t.category}-${t.kind}-${idx}`} className="tb-trigger-row">
          <span className="badge warn">{t.category || t.kind}</span>
          <span>{t.summary}</span>
        </li>
      ))}
    </ul>
  );
}

/**
 * 预算提醒 / 预算详情弹窗：
 * - 可滚动正文、持续可见的关闭按钮；关闭、Esc、稍后处理均不提交任何决定；
 * - 行动按钮严格来自后端 AllowedActions 与 PriorityAction，不自行增删；
 * - 停止需二次明确确认；调整额度复用策略表单并说明作用域与生效时机；
 * - 写入不确定时只提供按原命令编号核对/重试，不换编号重发。
 */
export function TaskBudgetDialog({
  open,
  mode,
  binding,
  snapshot,
  taskDetail,
  prefs,
  availability,
  submitting,
  errorMessage,
  uncertain,
  onClose,
  onAction,
  onReconcile,
  onCheckNow,
  onViewDetails,
  onOpenAlert,
  onOpenPolicy,
  onOpenPrefs,
  onVerifyUncertain,
  onRetryUncertain,
  onDismissUncertain,
}: TaskBudgetDialogProps) {
  const [extending, setExtending] = useState(false);
  const [confirmingStop, setConfirmingStop] = useState(false);
  const isAlert = mode === 'alert' && binding !== null;
  const priority = binding?.priorityAction || snapshot?.priority_action || '';
  const allowedActions = binding?.allowedActions ?? [];
  const backendScopes = normalizeAllowedScopes(
    snapshot?.budget?.allowed_scopes ?? snapshot?.allowed_scopes ?? [],
  );
  const allowedScopes = backendScopes.length ? backendScopes : (['next_step'] as TaskBudgetScope[]);
  const activityCtx = resolveTaskActivityContext({
    snapshot,
    binding,
    taskDetail,
  });

  useEffect(() => {
    if (!open) {
      setExtending(false);
      setConfirmingStop(false);
    }
  }, [open, binding?.alertId]);

  const title = isAlert ? '受管任务预算提醒' : '任务预算详情';

  const uncertainBlock = uncertain ? (
    <div className="status-banner warn tb-uncertain" role="alert">
      <div>
        上次{uncertain.actionLabel.startsWith('「') ? uncertain.actionLabel : `「${uncertain.actionLabel}」`}结果未确认（{uncertain.reason}）。请先按原命令编号核对，避免重复执行。
        {uncertain.verifiedSummary ? <div className="field-help">核对结果：{uncertain.verifiedSummary}</div> : null}
      </div>
      <div className="tb-inline-actions">
        <button type="button" className="btn btn-sm" disabled={submitting} onClick={onVerifyUncertain}>
          {submitting ? '核对中...' : '按原编号只读核对'}
        </button>
        <button type="button" className="btn btn-sm btn-primary" disabled={submitting || !uncertain.verifiedCanReplay} onClick={onRetryUncertain}>
          按原编号重试
        </button>
        <button type="button" className="btn btn-sm btn-ghost" disabled={submitting} onClick={onDismissUncertain}>
          稍后处理
        </button>
      </div>
    </div>
  ) : null;

  const alertSection = isAlert && binding ? (
    <>
      <section className="tb-section" aria-label="提醒触发原因">
        <h3 className="tb-section-title">触发原因</h3>
        <TriggerList binding={binding} />
        {binding.alert.unknown_reasons?.length ? (
          <GapList gaps={binding.alert.unknown_reasons} label="未知用量项" />
        ) : null}
        {binding.alert.foreign_currencies?.length ? (
          <div className="field-help">
            另有 {binding.alert.foreign_currencies.length} 项其他币种用量未换算、未并入上限比较。
          </div>
        ) : null}
      </section>

      {priority ? (
        <section className="tb-section" aria-label="优先处理状态">
          <div className="status-banner warn" role="status">
            {priorityActionLabel(priority)}。此时不能续额、继续或重新派发，请先核对原任务的实际执行状态。
          </div>
        </section>
      ) : null}

      <section className="tb-section" aria-label="可用决定">
        <h3 className="tb-section-title">可用决定</h3>
        <div className="field-help">
          以下操作由后台按当前任务状态给出；关闭窗口或选择稍后处理均不会代为确认。
        </div>
        {allowedActions.length === 0 && !priority ? (
          <div className="field-help">后台暂未开放任何决定，请刷新或核对原任务。</div>
        ) : null}
        {!extending ? (
          <div className="tb-action-grid">
            {allowedActions.map((action) => {
              if (action === 'extend') {
                return (
                  <button
                    key={action}
                    type="button"
                    className="btn"
                    disabled={submitting || Boolean(uncertain) || !availability.resolve}
                    onClick={() => setExtending(true)}
                  >
                    {actionLabel(action)}
                  </button>
                );
              }
              if (action === 'stop') {
                return confirmingStop ? (
                  <div key={action} className="tb-stop-confirm" role="group" aria-label="确认停止">
                    <span>停止会先封住新派发并逐一核对有归属的运行，确认停止？</span>
                    <button
                      type="button"
                      className="btn btn-danger btn-sm"
                      disabled={submitting || !availability.resolve}
                      onClick={() => onAction('stop')}
                    >
                      确认停止
                    </button>
                    <button type="button" className="btn btn-sm" disabled={submitting} onClick={() => setConfirmingStop(false)}>
                      取消
                    </button>
                  </div>
                ) : (
                  <button
                    key={action}
                    type="button"
                    className="btn btn-danger"
                    disabled={submitting || Boolean(uncertain) || !availability.resolve}
                    onClick={() => setConfirmingStop(true)}
                  >
                    {actionLabel(action)}
                  </button>
                );
              }
              return (
                <button
                  key={action}
                  type="button"
                  className={`btn${action === 'continue' ? ' btn-primary' : ''}`}
                  disabled={submitting || Boolean(uncertain) || !availability.resolve}
                  onClick={() => onAction(action)}
                >
                  {actionLabel(action)}
                </button>
              );
            })}
          </div>
        ) : (
          <TaskBudgetPolicyForm
            allowedScopes={allowedScopes}
            initialPolicy={binding.effectivePolicy ?? snapshot?.effective_policy ?? null}
            initialScope={snapshot?.budget?.allowed_scopes?.[0] ?? 'next_step'}
            submitting={submitting}
            submitLabel="按此策略调整并继续"
            onSubmit={(scope, policy) => onAction('extend', { ...policy, scope })}
            onCancel={() => setExtending(false)}
          />
        )}
        {!availability.resolve && allowedActions.length > 0 ? (
          <div className="field-help">当前网页会话无权提交决定，请在本机受信宿主处理。</div>
        ) : null}
      </section>
    </>
  ) : null;

  return (
    <NativeDialog
      open={open}
      title={title}
      onClose={onClose}
      size="wide"
      closeLabel={isAlert ? '关闭（不确认）' : '关闭'}
      footer={
        <div className="tb-dialog-footer">
          <span className="tb-footer-note" aria-live="polite">
            {submitting ? '正在等待后台回执...' : ''}
          </span>
          <button type="button" className="btn btn-ghost" disabled={submitting} onClick={onClose}>
            {isAlert ? '稍后处理（不确认）' : '关闭'}
          </button>
          {isAlert ? (
            <button type="button" className="btn" disabled={submitting} onClick={onViewDetails}>
              查看详情
            </button>
          ) : binding ? (
            <button type="button" className="btn btn-primary" disabled={submitting} onClick={onOpenAlert}>
              处理待办提醒
            </button>
          ) : null}
        </div>
      }
    >
      <div className="tb-dialog-scroll" tabIndex={0} role="region" aria-label="预算提醒正文">
        <div className="tb-dialog-status" aria-live="polite">
          {errorMessage && !uncertain ? (
            <div className="status-banner error" role="alert">
              {errorMessage}
            </div>
          ) : null}
        </div>
        {uncertainBlock}

        {isAlert && binding ? (
          <div className="tb-summary-strip">
            <span className={`badge${binding.alert.blocking ? ' warn' : ' accent'}`}>
              {binding.alert.blocking ? '阻塞待处理' : '待处理'}
            </span>
            <span className="badge mono">r{binding.taskRevision}</span>
            <span className="field-help">
              创建 {binding.alert.created_at} · 更新 {binding.alert.updated_at} ·{' '}
              {alertStatusLabel(binding.alert.status)}
            </span>
          </div>
        ) : null}

        <ReferenceOnlyNote />
        {alertSection}

        <section className="tb-section" aria-label="参考费用与用量">
          <h3 className="tb-section-title">参考费用与用量</h3>
          <UsageCurrencyList
            rows={
              isAlert && binding?.alert.by_currency?.length
                ? binding.alert.by_currency
                : snapshot?.usage?.by_currency
            }
          />
          <AttemptList usage={snapshot?.usage} />
          {snapshot?.goal_usage ? (
            <details className="tb-details">
              <summary>目标累计（{snapshot.goal_usage.task_count} 个任务，不与任务明细重复加总）</summary>
              <UsageCurrencyList
                rows={snapshot.goal_usage.by_currency}
                emptyHint="目标暂无可信累计用量，金额未知（不按 0 计）。"
              />
              {snapshot.goal_usage.unknown_reasons?.length ? (
                <GapList gaps={snapshot.goal_usage.unknown_reasons} label="目标用量缺口" />
              ) : null}
            </details>
          ) : null}
        </section>

        <section className="tb-section" aria-label="时间与进展">
          <h3 className="tb-section-title">时间与进展</h3>
          <TimeRows
            budget={snapshot?.budget}
            usage={snapshot?.usage}
            alert={isAlert ? binding?.alert : undefined}
            latestActivity={activityCtx.latestActivity}
            currentRun={activityCtx.currentRun}
            currentEpoch={activityCtx.currentEpoch}
            runStartedAt={activityCtx.runStartedAt}
            activityAllowed={activityCtx.canShowActivity}
          />
          {snapshot?.budget?.waiting_user ? (
            <div className="status-banner warn" role="status">
              任务正在等待用户答复，无进展计时不代表执行器故障。
            </div>
          ) : null}
        </section>

        <section className="tb-section" aria-label="模型与策略">
          <h3 className="tb-section-title">模型偏好与实际</h3>
          <ModelRows snapshot={snapshot} />
          <h3 className="tb-section-title">当前预算策略</h3>
          <PolicyRows snapshot={snapshot} />
        </section>

        <section className="tb-section" aria-label="最近事件与核对">
          <h3 className="tb-section-title">最近事件</h3>
          <RecentEvents events={snapshot?.events} />
          <GapList gaps={snapshot?.gaps} />
          <div className="tb-inline-actions">
            {availability.reconcile ? (
              <button type="button" className="btn btn-sm" disabled={submitting} onClick={onReconcile}>
                核对原任务
              </button>
            ) : null}
            {availability.check ? (
              <button type="button" className="btn btn-sm" disabled={submitting} onClick={onCheckNow}>
                立即核对预算
              </button>
            ) : null}
            {availability.policy ? (
              <button type="button" className="btn btn-sm" disabled={submitting} onClick={onOpenPolicy}>
                设置 / 调整任务预算
              </button>
            ) : (
              <div className="field-help">当前网页会话无权修改任务预算策略。</div>
            )}
            <button type="button" className="btn btn-sm btn-ghost" disabled={submitting} onClick={onOpenPrefs}>
              全局预算偏好
            </button>
          </div>
          {prefs?.gaps?.length ? <GapList gaps={prefs.gaps} label="全局偏好缺口" /> : null}
        </section>
      </div>
    </NativeDialog>
  );
}
