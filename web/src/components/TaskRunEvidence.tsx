import type { TaskDetailOut, TaskEventOut, TaskRecoveryContextOut } from '../api/types';
import type { TaskSteerRecordOut } from '../taskSteer/types';
import { steerTimingLabel } from '../taskSteer/taskSteerUtils';
import { hasUnconfirmedTaskStop } from '../t55/pendingUtils';
import './taskRunEvidence.css';

const retryExperienceLabels: Record<string, string> = {
  selected_for_plan: '已纳入规划',
  selected_for_execution: '已纳入执行',
  not_authorized_or_context_mismatch: '未采用，授权或当前目标条件不匹配',
  no_applicable_verified_method: '未采用，未找到适用的已验证经验',
  changed_before_execution: '执行前已失效',
  unavailable: '未采用，经验核对失败',
};

const promptRoles = ['coding-plan', 'coding-execute'] as const;
const safePointLabels: Record<string, string> = {
  before_execute: '执行前',
  after_execute_safe_point: '执行结束后',
  paused_resume_checkpoint: '从暂停检查点恢复时',
  coding_sop_safe_point: '编程流程安全点',
};

function appliedPoint(steer: TaskSteerRecordOut): string {
  return safePointLabels[steer.safe_point ?? ''] || steer.safe_point || '未记录';
}

export function TaskSteerRunStatus({ detail }: { detail: TaskDetailOut }) {
  const pending = detail.steer?.pending;
  const applied = detail.steer?.last_applied;
  if (!pending && !applied) return null;
  return (
    <div className="task-run-evidence">
      {pending ? (
        <div>
          已排队 · <code>{pending.steer_id}</code> · 预计生效点{' '}
          {pending.staged_for_replan_dispatch ? '等待显式重规划派发' : steerTimingLabel(pending.effective_timing)}
          {pending.source_run ? <> · 原运行 <code>{pending.source_run}</code></> : null}
        </div>
      ) : null}
      {applied ? (
        <div>
          已采纳 · <code>{applied.steer_id}</code> · 实际生效点 {appliedPoint(applied)}
          {' · '}生效运行 <code>{applied.applied_run || '未记录'}</code>
          {applied.applied_revision ? ` · r${applied.applied_revision}` : ''}
          {applied.applied_at ? <> · <time dateTime={applied.applied_at}>{applied.applied_at}</time></> : null}
        </div>
      ) : null}
    </div>
  );
}

const recoveryStatus: Record<string, string> = {
  pending: '待组装',
  prepared: '已组装',
  used: '执行方已回执',
  unavailable: '无法恢复',
  selected: '已选入',
  missing: '缺项',
  retained: '已保留',
  reference_only: '仅保留引用',
};

function TaskRecoveryContext({ recovery }: { recovery: TaskRecoveryContextOut }) {
  return (
    <details>
      <summary>恢复来源 · {recoveryStatus[recovery.status] || recovery.status}</summary>
      <div>目标 <code>{recovery.goal_id}</code> · 修订 <code>{recovery.goal_revision || '未记录'}</code></div>
      <div>
        原运行 <code>{recovery.source_run}</code> · 当前运行 <code>{recovery.run}</code>
        {' · '}授权代次 {recovery.grant_epoch}
      </div>
      {recovery.dispatch_id ? <div>委托 <code>{recovery.dispatch_id}</code></div> : null}
      <dl>
        {recovery.entries.map((entry) => (
          <div key={entry.kind}>
            <dt>{entry.kind} · {recoveryStatus[entry.status] || entry.status}</dt>
            <dd>
              来源 {entry.source} · 依据 {entry.reason}
              {entry.revision ? <> · 修订 <code>{entry.revision}</code></> : null}
              {entry.ref ? <> · 引用 <code>{entry.ref}</code></> : null}
            </dd>
          </div>
        ))}
      </dl>
    </details>
  );
}

export function TaskRunEvidence({
  detail,
  events,
}: {
  detail: TaskDetailOut;
  events: TaskEventOut[];
}) {
  const receipts = events.filter((event) => event.dispatch || event.tool);
  const stopUnconfirmed = hasUnconfirmedTaskStop(detail);
  return (
    <div className="task-run-evidence">
      {stopUnconfirmed ? (
        <div className="status-banner warn" role="status">
          <strong>停止未确认</strong> · 原任务待核对
          {detail.failure?.run ? <> · 运行 <code>{detail.failure.run}</code></> : null}
          {detail.failure?.reason ? <div>{detail.failure.reason}</div> : null}
        </div>
      ) : null}
      <TaskSteerRunStatus detail={detail} />
      {detail.recovery_context ? <TaskRecoveryContext recovery={detail.recovery_context} /> : null}
      <details>
        <summary>运行、角色指引与回执</summary>
        {detail.runs.length === 0 ? <p>未记录运行</p> : null}
        {detail.runs.map((run) => (
          <dl key={run.run}>
            <div>
              <dt>运行</dt>
              <dd><code>{run.run}</code> · 授权代次 {run.grant_epoch}</dd>
            </div>
            <div>
              <dt>委托</dt>
              <dd>
                {run.dispatch_id ? <><code>{run.dispatch_id}</code> · {run.dispatch_status || '状态未记录'}</> : '未记录委托'}
              </dd>
            </div>
            {run.retry_experience ? (
              <div>
                <dt>重试经验</dt>
                <dd>
                  {retryExperienceLabels[run.retry_experience.status] || '后台返回了未识别的经验状态'}
                  {run.retry_experience.refs?.length ? (
                    <ul aria-label={run.retry_experience.status === 'changed_before_execution' ? '已失效的规划来源' : '重试经验来源'}>
                      {run.retry_experience.refs.map((ref) => (
                        <li key={JSON.stringify([ref.evidence_ref, ref.revision, ref.digest])}>
                          <code>{ref.evidence_ref}</code> · 修订 {ref.revision} · 摘要 <code>{ref.digest}</code>
                        </li>
                      ))}
                    </ul>
                  ) : null}
                </dd>
              </div>
            ) : null}
            {promptRoles.map((role) => {
              const revision = run.coding_prompts?.[role];
              return (
                <div key={role}>
                  <dt>{role}</dt>
                  <dd>
                    {revision?.version || revision?.sha256 ? (
                      <>修订 {revision.version || '未记录'} · SHA-256 <code>{revision.sha256 || '未记录'}</code></>
                    ) : '未记录角色指引'}
                  </dd>
                </div>
              );
            })}
          </dl>
        ))}
        {receipts.length ? (
          <ol aria-label="委托与工具回执">
            {receipts.map(({ seq, run, epoch, dispatch, tool }) => (
              <li key={seq}>
                #{seq} · 运行 <code>{run || '未记录'}</code> · 授权代次 {epoch}
                {dispatch ? <div>委托 <code>{dispatch.dispatch_id}</code> · {dispatch.status || '状态未记录'}</div> : null}
                {tool ? (
                  <div>
                    工具回执 {tool.status || '状态未记录'}
                    {' · '}调用 <code>{tool.call_id || '未记录'}</code>
                    {' · '}委托 <code>{tool.dispatch_id || '未记录'}</code>
                    {' · '}会话 <code>{tool.session_ref || '未记录'}</code>
                  </div>
                ) : null}
              </li>
            ))}
          </ol>
        ) : <p>当前事件页未记录委托或工具回执。</p>}
      </details>
    </div>
  );
}
