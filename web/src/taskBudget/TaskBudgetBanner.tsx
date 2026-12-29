import type { TaskBudgetAlertBinding } from './types';
import { priorityActionLabel } from './taskBudgetUtils';
import './taskBudget.css';

export interface TaskBudgetBannerProps {
  binding: TaskBudgetAlertBinding | null;
  dialogOpen: boolean;
  submitting: boolean;
  onOpen: () => void;
}

/**
 * 待处理预算提醒横幅：提醒弹窗因用户输入或其他待答/审批对话框而未自动弹出时持续可见；
 * 关闭弹窗后仍保留入口，但不会代为确认，也不重复弹出。
 */
export function TaskBudgetBanner({ binding, dialogOpen, submitting, onOpen }: TaskBudgetBannerProps) {
  if (!binding || dialogOpen) return null;
  const first = binding.alert.triggers?.[0]?.summary ?? '预算策略已触发';
  return (
    <div className="tb-banner wb-cap-banner" role="region" aria-label="待处理预算提醒" data-testid="tb-banner">
      <div>
        <strong>预算提醒待处理：</strong>
        {first}
        {binding.priorityAction ? ` · ${priorityActionLabel(binding.priorityAction)}` : ''}
        <span className="tb-banner-note"> 不会自动确认，任务按后台策略等待你的决定。</span>
      </div>
      <div className="tb-banner-actions">
        <button type="button" className="btn btn-sm btn-primary" disabled={submitting} onClick={onOpen}>
          查看并处理
        </button>
      </div>
    </div>
  );
}
