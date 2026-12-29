import { ExclamationCircleOutlined, ReloadOutlined } from '@ant-design/icons';
import type { TaskBudgetAlertBinding, TaskBudgetFuncAvailability, TaskBudgetGetOut } from './types';
import { isTaskTerminalStage } from '../t55/pendingUtils';
import { formatCurrencySummary, formatDurationMs, policySourceLabel, priorityActionLabel } from './taskBudgetUtils';
import './taskBudget.css';

export interface TaskBudgetPanelProps {
  taskId: string | null;
  /** 任务阶段：终态任务不再提供调整入口 */
  taskStage?: string;
  snapshot: TaskBudgetGetOut | null;
  binding: TaskBudgetAlertBinding | null;
  loading: boolean;
  error: string;
  availability: TaskBudgetFuncAvailability;
  submitting: boolean;
  onOpenAlert: () => void;
  onOpenDetail: () => void;
  onOpenPolicy: () => void;
  onOpenPrefs: () => void;
  onReconcile: () => void;
  onRefresh: () => void;
}

/**
 * 详情栏中的任务预算区块：模型偏好与实际、时长、参考金额、缺口与可操作入口。
 * 无权限时按能力说明原因，不伪造控件；未知数值不显示为 0。
 */
export function TaskBudgetPanel({
  taskId,
  taskStage,
  snapshot,
  binding,
  loading,
  error,
  availability,
  submitting,
  onOpenAlert,
  onOpenDetail,
  onOpenPolicy,
  onOpenPrefs,
  onReconcile,
  onRefresh,
}: TaskBudgetPanelProps) {
  if (!taskId) return null;

  if (!availability.get) {
    return (
      <div className="field-help" data-testid="tb-panel-unavailable">
        预算与用量：当前后台未开放受管任务预算查询
        {availability.unavailableReasons['ui.task_budget.get']
          ? `（${availability.unavailableReasons['ui.task_budget.get']}）`
          : ''}
        。参考金额与时长仅在获授权的托管运行中可见。
      </div>
    );
  }

  const model = snapshot?.model;
  const usageRows = snapshot?.usage?.by_currency ?? [];
  const budget = snapshot?.budget;
  const amountSummary = usageRows.length
    ? usageRows.map((r) => formatCurrencySummary(r).headline).join('；')
    : '未知（无可信用量回执，不按 0 计）';

  return (
    <div className="tb-panel-summary" data-testid="tb-panel">
      <div className="tb-panel-row">
        <span>模型偏好 / 实际</span>
        <span className="mono">
          {model?.requested_model || '未知'} / {model?.actual_model || '未知'}
        </span>
      </div>
      <div className="tb-panel-row">
        <span>参考金额（分币种）</span>
        <span>{amountSummary}</span>
      </div>
      <div className="tb-panel-row">
        <span>累计执行 / 单次调用</span>
        <span>
          {budget?.cumulative_wall_ms !== undefined || snapshot?.usage?.wall_clock_ms !== undefined
            ? formatDurationMs(budget?.cumulative_wall_ms ?? snapshot?.usage?.wall_clock_ms)
            : '未知'}{' '}
          / {budget?.call_elapsed_ms !== undefined ? formatDurationMs(budget.call_elapsed_ms) : '未知'}
        </span>
      </div>
      <div className="tb-panel-row">
        <span>预算策略</span>
        <span>
          {policySourceLabel(snapshot?.policy_source ?? budget?.policy_scope)}
          {budget?.policy_scope ? ` · ${budget.policy_scope}` : ''}
        </span>
      </div>
      {binding ? (
        <div className="status-banner warn" role="status">
          <ExclamationCircleOutlined aria-hidden="true" /> 待处理预算提醒
          {binding.priorityAction ? ` · ${priorityActionLabel(binding.priorityAction)}` : ''}
          {binding.alert.triggers?.length ? `：${binding.alert.triggers[0].summary}` : ''}
        </div>
      ) : null}
      {error ? (
        <div className="field-help" role="status">
          {error}
        </div>
      ) : null}
      {loading && !snapshot ? <div className="field-help" role="status">正在读取预算...</div> : null}
      <div className="tb-panel-actions">
        {binding ? (
          <button type="button" className="btn btn-sm btn-primary" disabled={submitting} onClick={onOpenAlert}>
            处理预算提醒
          </button>
        ) : null}
        <button type="button" className="btn btn-sm" disabled={loading && snapshot?.task_id !== taskId} onClick={onOpenDetail}>
          预算详情
        </button>
        {availability.policy && !binding?.priorityAction && !isTaskTerminalStage(taskStage) ? (
          <button type="button" className="btn btn-sm" disabled={submitting} onClick={onOpenPolicy}>
            设置 / 调整预算
          </button>
        ) : null}
        {availability.reconcile ? (
          <button type="button" className="btn btn-sm" disabled={submitting} onClick={onReconcile}>
            核对原任务
          </button>
        ) : null}
        <button
          type="button"
          className="btn btn-sm btn-ghost"
          disabled={loading}
          aria-label="刷新预算快照"
          onClick={onRefresh}
        >
          <ReloadOutlined aria-hidden="true" />
        </button>
        <button type="button" className="btn btn-sm btn-ghost" onClick={onOpenPrefs}>
          全局预算偏好
        </button>
      </div>
    </div>
  );
}
