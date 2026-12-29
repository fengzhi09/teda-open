import { useState } from 'react';
import { NativeDialog } from '../components/NativeDialog';
import type { RetryTarget, TaskRetryControl } from './useTaskRetry';

export function RunRetryAction({ control, projectLabel }: { control: TaskRetryControl; projectLabel: string }) {
  const [confirmation, setConfirmation] = useState<RetryTarget | null>(null);
  const target = control.target;
  if (!target && !control.status && !confirmation) return null;
  const current = target && confirmation && target.projectId === confirmation.projectId &&
    target.workspaceId === confirmation.workspaceId && target.workspaceRef === confirmation.workspaceRef &&
    target.instanceId === confirmation.instanceId && target.commandId === confirmation.commandId &&
    target.goalId === confirmation.goalId && target.goalRevision === confirmation.goalRevision;

  return (
    <div>
      <div className="agt-panel-actions">
        {target ? (
          <button type="button" className="agt-btn" disabled={!control.available} onClick={() => setConfirmation(target)}>
            重试编码任务
          </button>
        ) : null}
        {control.phase === 'uncertain' || control.phase === 'blocked' || control.phase === 'rejected' ? (
          <button type="button" className="agt-btn" onClick={control.refresh}>只读刷新任务</button>
        ) : null}
      </div>
      {control.status ? <p className="agt-run-reason" role="status">{control.status}</p> : null}
      <NativeDialog open={confirmation !== null} title="确认重试编码任务" closeLabel="取消" onClose={() => setConfirmation(null)}
        footer={(
          <button type="button" className="btn btn-primary" disabled={!current || !control.available} onClick={() => {
            if (!confirmation || !current || !control.available) return;
            setConfirmation(null);
            void control.submit(confirmation);
          }}>
            确认重试
          </button>
        )}>
        {confirmation ? (
          <>
            <p>项目 <strong>{projectLabel}</strong> · 任务 <strong>{confirmation.title}</strong></p>
            <p>任务 ID <code>{confirmation.taskId}</code> · 修订 <code>r{confirmation.revision}</code></p>
            <p>重试将开启新一轮规划。请重新确认计划，工具权限按当前流程审批，上次的授权不会沿用。</p>
            {!current ? <p role="status">当前任务或修订已变化，请取消后重新核对。</p> : null}
          </>
        ) : null}
      </NativeDialog>
    </div>
  );
}
