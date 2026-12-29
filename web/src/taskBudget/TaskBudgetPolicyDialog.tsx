import { NativeDialog } from '../components/NativeDialog';
import { normalizeAllowedScopes, policySourceLabel, scopeLabel } from './taskBudgetUtils';
import { TaskBudgetPolicyForm } from './TaskBudgetPolicyForm';
import { PolicyRows, ReferenceOnlyNote } from './TaskBudgetSummary';
import type {
  TaskBudgetFuncAvailability,
  TaskBudgetGetOut,
  TaskBudgetPolicy,
  TaskBudgetScope,
  UncertainTaskBudgetCommand,
} from './types';
import './taskBudget.css';

export interface TaskBudgetPolicyDialogProps {
  open: boolean;
  snapshot: TaskBudgetGetOut | null;
  loading: boolean;
  availability: TaskBudgetFuncAvailability;
  submitting: boolean;
  errorMessage: string;
  uncertain?: UncertainTaskBudgetCommand | null;
  onClose: () => void;
  onSubmit: (scope: TaskBudgetScope, policy: TaskBudgetPolicy) => void;
  onVerifyUncertain?: () => void;
  onRetryUncertain?: () => void;
  onDismissUncertain?: () => void;
}

/**
 * 具体任务的预算策略设置 / 调整 / 关闭：
 * - 作用域只列后端 allowed_scopes；关闭（enabled=false）即对该作用域取消提醒；
 * - 明示当前来源、待生效策略和生效时机；待处理告警期间只允许下一步作用域（由后端决定）；
 * - 修订过期时由后台拒绝，界面提示重新读取，不自动覆盖。
 */
export function TaskBudgetPolicyDialog({
  open,
  snapshot,
  loading,
  availability,
  submitting,
  errorMessage,
  uncertain = null,
  onClose,
  onSubmit,
  onVerifyUncertain,
  onRetryUncertain,
  onDismissUncertain,
}: TaskBudgetPolicyDialogProps) {
  const scopes = normalizeAllowedScopes(snapshot?.budget?.allowed_scopes ?? snapshot?.allowed_scopes ?? []);
  const pendingAlert = Boolean(snapshot?.budget?.pending_alert);
  const current = snapshot?.effective_policy ?? snapshot?.budget?.policy ?? null;
  const priority = snapshot?.budget?.priority_action || snapshot?.priority_action || '';

  return (
    <NativeDialog
      open={open}
      title="任务预算策略"
      onClose={onClose}
      size="wide"
      footer={
        <button type="button" className="btn" disabled={submitting} onClick={onClose}>
          关闭
        </button>
      }
    >
      <div className="tb-dialog-scroll" tabIndex={0} role="region" aria-label="任务预算策略正文">
        <div aria-live="polite">
          {errorMessage && !uncertain ? (
            <div className="status-banner error" role="alert">
              {errorMessage}
            </div>
          ) : null}
        </div>
        {uncertain ? (
          <div className="status-banner warn tb-uncertain" role="alert">
            <div>
              上次{uncertain.actionLabel.startsWith('「') ? uncertain.actionLabel : `「${uncertain.actionLabel}」`}结果未确认（{uncertain.reason}）。请先按原命令编号核对，避免重复提交。
              {uncertain.verifiedSummary ? <div className="field-help">核对结果：{uncertain.verifiedSummary}</div> : null}
            </div>
            <div className="tb-inline-actions">
              {onVerifyUncertain ? (
                <button type="button" className="btn btn-sm" disabled={submitting} onClick={onVerifyUncertain}>
                  {submitting ? '核对中...' : '按原编号只读核对'}
                </button>
              ) : null}
              {onRetryUncertain ? (
                <button
                  type="button"
                  className="btn btn-sm btn-primary"
                  disabled={submitting || !uncertain.verifiedCanReplay}
                  onClick={onRetryUncertain}
                >
                  按原编号重试
                </button>
              ) : null}
              {onDismissUncertain ? (
                <button type="button" className="btn btn-sm btn-ghost" disabled={submitting} onClick={onDismissUncertain}>
                  稍后处理
                </button>
              ) : null}
            </div>
          </div>
        ) : null}
        <ReferenceOnlyNote />
        <div className="tb-summary-strip">
          <span className="badge">
            {policySourceLabel(snapshot?.policy_source ?? snapshot?.budget?.policy_scope)}
          </span>
          {snapshot ? <span className="badge mono">r{snapshot.revision}</span> : null}
          {snapshot?.budget?.policy_set_at ? (
            <span className="field-help">上次设置 {snapshot.budget.policy_set_at}</span>
          ) : null}
        </div>

        {priority ? (
          <div className="status-banner warn" role="status">
            任务处于停止/暂停待核对状态，暂不能调整预算；请先核对原任务。
          </div>
        ) : null}
        {pendingAlert ? (
          <div className="status-banner warn" role="status">
            当前存在待处理预算提醒：{scopes.length ? `此时只允许 ${scopes.map((s) => scopeLabel(s)).join('、')}。` : '后台暂不允许调整。'}
            如需同时继续执行，请在提醒窗口中选择“调整额度/时限并继续”。
          </div>
        ) : null}
        {!availability.policy ? (
          <div className="status-banner warn" role="status">
            {availability.unavailableReasons['ui.task_budget.policy'] || '当前网页会话无权修改任务预算策略。'}
            可在宿主终端或具备权限的界面调整。
          </div>
        ) : null}
        {loading && !snapshot ? (
          <div className="field-help" role="status">
            正在读取任务预算...
          </div>
        ) : null}

        <section className="tb-section" aria-label="当前策略">
          <h3 className="tb-section-title">当前策略</h3>
          <PolicyRows snapshot={snapshot} />
        </section>

        {snapshot && availability.policy && !priority ? (
          <section className="tb-section" aria-label="设置或调整策略">
            <h3 className="tb-section-title">设置 / 调整 / 关闭</h3>
            <div className="field-help">
              关闭开关并保存即对该作用域关闭提醒；保存后以后台修订校验，过期修改会被拒绝并要求重新读取。
            </div>
            <TaskBudgetPolicyForm
              allowedScopes={scopes}
              initialPolicy={current}
              initialScope={snapshot.budget?.policy_scope}
              submitting={submitting}
              disabled={Boolean(uncertain)}
              submitLabel="保存任务预算策略"
              onSubmit={onSubmit}
            />
          </section>
        ) : null}
      </div>
    </NativeDialog>
  );
}
