import type { WebSessionOut } from '../api/types';
export function ProjectPlanLink(props: { session: WebSessionOut | null; instanceId: string; workspaceId: string | undefined; goalId: string; specRevision: number; compact?: boolean }) {
  const { session, instanceId, workspaceId, goalId, specRevision, compact = false } = props;
  const port = session?.person_port;
  const valid = Boolean(session && session.instance_id === instanceId && instanceId && goalId && workspaceId &&
    typeof port === 'string' && /^[1-9][0-9]*$/.test(port) && Number(port) <= 65535 &&
    Number.isSafeInteger(specRevision) && specRevision > 0);
  if (!valid) return compact ? null : <p>需要先由受信宿主登记本人及本工程资料。</p>;
  const query = new URLSearchParams({ instance_id: instanceId, workspace_id: workspaceId!, goal_id: goalId, spec_revision: String(specRevision) });
  const link = (
    <a className="ag-btn" href={`http://teda-person.localhost:${port}/#project-plan?${query}`} target="_blank" rel="noopener noreferrer" title="请打开本人站并使用通行密钥">选择规划资料</a>
  );
  if (compact) return link;
  return (
    <div className="goal-plan-material">
      {link}
      <p>请在本人页输入此次需求，下方原输入框不读取该文件。</p>
      <details className="goal-option-help"><summary>？ 规划资料帮助</summary><p>同一目标、顾问、用途和版本只确认一次，换版、到期或撤回后失效，需要另批执行。</p></details>
    </div>
  );
}