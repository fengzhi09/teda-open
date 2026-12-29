import { WorkbenchLauncher, WorkbenchTemplates } from '../bsp/WorkbenchLauncher';
import { ProfessionManager } from '../professions/ProfessionManager';
import { ProjectPlanLink } from '../goalStart/ProjectPlanLink';
import { useEffect, useId, useLayoutEffect, useRef, useState, type DetailsHTMLAttributes, type MouseEvent, type ReactNode, type RefObject } from 'react';
import { useGoalActivity, type ActivityGoal, type ActivityEvidence } from './goalActivity';
import { hasBoardFunction, type BoardProject } from './useBoardProject';
import { useBoardField, type GoalBinding } from './useGoalRouting';
import { clearGoalPosition, goalReadingKey, readGoalPosition, saveGoalPosition } from './goalReadingPosition';
import type { Card, Lane } from './cards';

const lanes = { need: '需要你', working: '进行中', done: '已完成' };
export type LaneFilter = Lane | 'all';

export function activateBoardCard(event: MouseEvent<HTMLButtonElement>, open: (button: HTMLButtonElement) => void) {
  const selection = event.currentTarget.ownerDocument.getSelection();
  if (event.detail && selection?.rangeCount && !selection.isCollapsed && selection.getRangeAt(0).intersectsNode(event.currentTarget)) return;
  open(event.currentTarget);
}

export function displayGoalTitle(projectLabel: string, goal: ActivityGoal) {
  if (!goal.title || goal.title.trim() === projectLabel.trim()) {
    return goal.objective_preview?.split(/[。！？!?]/, 1)[0]?.trim() || goal.title || '未命名目标';
  }
  return goal.title;
}

const dateTime = new Intl.DateTimeFormat('zh-CN', { dateStyle: 'medium', timeStyle: 'short' });

function showFact(key: string, value: string) {
  if (!key.startsWith('when') || !/^\d{4}-\d{2}-\d{2}T/.test(value)) return value || '未知';
  const timestamp = Date.parse(value);
  return Number.isFinite(timestamp) ? dateTime.format(timestamp) : value;
}

function visibleStatus(item: ActivityGoal, project: BoardProject) {
  if (item.status === 'not_started') {
    const planning = project.planning || project.sessions.threads.some(t => t.goalId === item.goal_id &&
      (t.chat?.stage === 'starting' || t.chat?.stage === 'responding') && t.chat.entries?.some(entry => entry.planning_action));
    return planning ? '正在规划' : '待核对方案';
  }
  if (item.status === 'draft' && item.lane === 'need') return '等你确认草稿';
  return item.status_label || lanes[item.lane];
}

export function GoalGroups({ projects, query, titlesOnly, status, selected, onGoal, onLegacy, onProject, onRuns, renderLegacy, projectAction, goalAction }: {
  projects: BoardProject[];
  query: string;
  titlesOnly: boolean;
  status: LaneFilter;
  selected?: { projectId: string; activityGoalId?: string } | null;
  onGoal: (project: BoardProject, goal: ActivityGoal, card: HTMLButtonElement) => void;
  onLegacy: (project: BoardProject, card: Card, button: HTMLButtonElement) => void;
  onProject: (project: BoardProject, button: HTMLButtonElement) => void;
  onRuns: (project: BoardProject, button: HTMLButtonElement) => void;
  renderLegacy: (project: BoardProject) => ReactNode;
  projectAction?: (project: BoardProject) => ReactNode;
  goalAction?: (project: BoardProject, goal: ActivityGoal) => ReactNode;
}) {
  const [collapsed, setCollapsed] = useBoardField<Record<string, boolean>>('project-folds', {});
  const groupId = useId();
  const terms = query.trim().toLocaleLowerCase().split(/\s+/).filter(Boolean);

  return projects.map(project => {
    if (!project.activityEnabled) return renderLegacy(project);
    const { goals, loading, more, error } = project.activity;
    const foldKey = JSON.stringify([project.id, project.session.instance_id, project.caps?.workspace?.workspace_id]);
    const attention = new Map(project.sessions.threads.flatMap(thread => thread.goalId && (thread.quote || thread.uncertain || thread.error)
      ? [[thread.goalId, thread.quote ? '待确认预算' : '待核对发送状态']] as const : []));
    const laneOf = (item: ActivityGoal) => attention.has(item.goal_id) ? 'need' : item.lane;
    const match = (text: string) => terms.every(term => text.toLocaleLowerCase().includes(term));
    const rank = (goal: ActivityGoal) => {
      const title = displayGoalTitle(project.label, goal);
      if (match(title)) return 0;
      const detail = [title, goal.objective_preview, goal.next_step, goal.current_action, visibleStatus(goal, project)].join(' ');
      if (match(detail)) return 1;
      if (!titlesOnly && match(project.label + ' ' + detail)) return 2;
      return 3;
    };
    const filtered = goals.filter(goal => (status === 'all' || laneOf(goal) === status) && rank(goal) < 3)
      .sort((left, right) => rank(left) - rank(right));
    const pending = goals.filter(item => laneOf(item) === 'need').length;
    const failed = goals.filter(item => item.failed).length;
    const action = projectAction?.(project);
    const expanded = !collapsed[foldKey];
    const goalsId = `${groupId}-${project.id}`;
    return (
      <section key={project.id} className="ag-project-group">
        <div className="ag-project-group-head">
          <button type="button" className="ag-btn ag-project-fold" aria-expanded={expanded} aria-controls={goalsId}
            aria-label={`${expanded ? '折叠' : '展开'}${project.label}目标`}
            onClick={() => setCollapsed(previous => ({ ...previous, [foldKey]: expanded }))}>
            <span aria-hidden="true">{expanded ? '▾' : '▸'}</span>
          </button>
          <button type="button" className="ag-project-entry" onClick={event => activateBoardCard(event, button => onProject(project, button))}>
            <strong>{project.label}</strong>
            <span className="ag-badge">{project.activity.checking ? '核对中…' : error && !goals.length
              ? '目标数未知' : `${goals.length}${more ? '+' : ''} 个目标`}</span>
            {pending > 0 ? <span className="ag-badge ag-badge-need">{pending} 待处理</span> : null}
            {failed > 0 ? <span className="ag-badge ag-badge-failed">{failed} 个失败目标</span> : null}
          </button>
          {!error && ['ui.board.get', 'ui.tasks.list'].some(name => hasBoardFunction(project.caps, name)) ?
            <button type="button" className="ag-btn" aria-label={`查看${project.label}的运行与任务`}
              onClick={event => onRuns(project, event.currentTarget)}>运行与任务</button> : null}
          {action}
        </div>
        <div id={goalsId} hidden={!expanded}>
          <ul className="ag-project-goals">
            {filtered.map(item => (
              <li key={item.goal_id} className="trash-row">
                <button type="button" className="ag-goal-card" data-card-id={JSON.stringify([project.id, item.goal_id])}
                  aria-current={selected?.projectId === project.id && selected.activityGoalId === item.goal_id ? 'true' : undefined}
                  onClick={event => activateBoardCard(event, button => onGoal(project, item, button))}>
                  <span className="ag-goal-card-top">
                    <strong title={displayGoalTitle(project.label, item)}>{displayGoalTitle(project.label, item)}</strong>
                    <span className={`ag-badge ag-badge-${item.failed ? 'failed' : item.lane}`}>
                      {visibleStatus(item, project)}
                    </span>
                  </span>
                  {rank(item) === 2 && <span className="ag-badge">项目名命中</span>}
                  {item.status === 'not_started' && <span>尚未执行</span>}
                  {item.objective_preview && item.objective_preview !== item.title ? (
                    <span className="ag-goal-card-preview">{item.objective_preview}</span>
                  ) : null}
                  {attention.has(item.goal_id) ? <span className="ag-goal-card-next">{attention.get(item.goal_id)}</span> : null}
                  {item.current_action ? (
                    <span className="ag-goal-card-next" title={item.current_action}>当前动作 · {item.current_action}</span>
                  ) : null}
                  {item.next_step && item.next_step.trim() !== item.current_action?.trim() ? (
                    <span className="ag-goal-card-next" title={item.next_step}>下一步 · {item.next_step}</span>
                  ) : null}
                </button>
                {goalAction?.(project, item)}
              </li>
            ))}
          </ul>
          {error ? <div className="ag-detail-controls">
            <p className="ag-project-empty" role="alert">{error}
              {project.activity.checkedAt && ` 上次读取于 ${dateTime.format(project.activity.checkedAt)}，内容可能已过期。`}
            </p>
            <button type="button" className="ag-btn" onClick={project.activity.refresh}>重新读取</button>
          </div> : null}
          {!error && filtered.length === 0 ? <p className="ag-project-empty">
            {loading ? '正在读取目标…' : goals.length ? '没有匹配的目标' : '暂无目标'}
          </p> : null}
          {!error && !project.activity.checking && !goals.length && <div className="ag-project-empty">
            <WorkbenchTemplates buttonClass="ag-btn" />
          </div>}
          {more ? <button type="button" className="ag-btn ag-load-goals" onClick={more} aria-disabled={loading}>加载更多目标</button> : null}
          {!error ? <ProjectHistory projectId={project.id} cards={project.cards.filter(card => !card.thread?.goalId && card.kind !== 'run' && (!card.scope || card.scope === '__initial__'))}
            heading="无目标会话" onHistory={(card, button) => onLegacy(project, card, button)} /> : null}
        </div>
      </section>
    );
  });

}

const sections = [
  { title: '独立验收', applies: (item: ActivityEvidence) => item.layer === 'L3' },
  { title: '执行与自测', applies: (item: ActivityEvidence) => item.layer === 'L2' },
  { title: '项目汇总', applies: (item: ActivityEvidence) => item.layer === 'L4' },
];

const evidenceFields: [keyof ActivityEvidence, string][] = [
  ['spec_revision', '需求版本'], ['candidate_id', '候选'], ['patch_digest', '变更摘要'],
  ['snapshot_digest', '快照摘要'], ['task_id', '任务'], ['run_id', '运行'],
  ['delegation_id', '委托'], ['ref', '来源引用'],
];

const statuses: Record<string, string> = {
  pass: '通过', passed: '通过', fail: '失败', failed: '失败', missing: '缺证', unknown: '未知',
  pending: '待处理', rejected: '驳回', running: '运行中', succeeded: '成功', completed: '已完成', ok: '通过',
  verification_failed: '验收失败', access_denied: '已撤权或无权查看', verified: '已核验', inconclusive: '未能判定',
  historical: '历史版本', answered: '已回答', started: '已开始', reported: '已回报', queued: '已排队',
  dispatched: '已委托', cancelled: '已取消', canceled: '已取消', timed_out: '已超时', denied: '已拒绝',
  active: '进行中', draft: '草稿', paused: '已暂停', done: '已完成', not_started: '尚未启动', stopped: '已停止',
  skipped: '已跳过', withheld: '未披露', requested: '已请求', dispatched_no_ack: '已委托，未回执', error: '出错',
  blocked: '已阻塞', env_error: '环境错误', verify_failed: '验收失败', pending_review: '待复核',
  referenced: '已记录调用', missing_id: '缺少调用引用', orphaned: '缺少关联回执', conflict: '回执冲突',
};

const statusByEvidence: Record<string, Record<string, string>> = {
  'L2:delegation': { accepted: '执行器已接收', reported: '执行器已回报', unknown: '执行器接收状态未知' },
  'L4:delivery': { ready: '可交付', superseded: '已有新版本', withdrawn: '已撤回', canceled: '已取消', cancelled: '已取消' },
  'L4:user_delivery_decision': { accepted: '已签收', returned: '已退回' },
  'L4:human_review': { human_approved: '人工复核通过', human_rejected: '人工复核驳回' },
  'L3:sop_check': { human_approved: '缺证', human_rejected: '缺证' },
};

function evidenceStatus(item: ActivityEvidence): string | undefined {
  const scoped = statusByEvidence[`${item.layer}:${item.kind}`];
  if (scoped && Object.hasOwn(scoped, item.status)) return scoped[item.status];
  return Object.hasOwn(statuses, item.status) ? statuses[item.status] : undefined;
}

function legacyHistoryMarker(item: ActivityEvidence) {
  return item.kind === 'goal_revision' || item.kind === 'historical_run' || item.kind === 'historical_verification' ||
    (item.kind === 'independent_verification' && item.label === '历史独立验收' &&
      (item.source === 'taskruntime.verification' || item.source === 'verification.report'));
}

function evidenceRun(item: ActivityEvidence) {
  return item.task_id && item.run_id ? JSON.stringify([item.task_id, item.run_id]) : undefined;
}

function splitEvidence(evidence: ActivityEvidence[]) {
  const previousRuns = new Set(evidence.flatMap(item => {
    const run = evidenceRun(item);
    const identifiesRun = item.kind === 'historical_run' || item.kind === 'historical_verification' ||
      item.kind === 'independent_verification';
    return run && identifiesRun && (item.historical ?? legacyHistoryMarker(item)) ? [run] : [];
  }));
  const current: ActivityEvidence[] = [];
  const historical: ActivityEvidence[] = [];
  for (const item of evidence) {
    const run = evidenceRun(item);
    const older = item.historical ?? (legacyHistoryMarker(item) || item.layer === 'L3' && run && previousRuns.has(run));
    (older ? historical : current).push(item);
  }
  return { current, historical };
}

function EvidenceProvenance({ item }: { item: ActivityEvidence }) {
  return (
    <details>
      <summary>来源与版本</summary>
      <dl>
        <div><dt>来源</dt><dd>{item.source}</dd></div>
        <div><dt>版本</dt><dd>{item.version}</dd></div>
        {!evidenceStatus(item) ? <div><dt>原始状态</dt><dd>{item.status}</dd></div> : null}
        {evidenceFields.filter(([field]) => item[field]).map(([field, label]) => (
          <div key={field}><dt>{label}</dt><dd>{item[field]}</dd></div>
        ))}
      </dl>
    </details>
  );
}

function EvidenceRows({ items }: { items: ActivityEvidence[] }) {
  const [page, setPage] = useState(0);
  const size = 5;
  const offset = Math.min(page, Math.max(0, Math.ceil(items.length / size) - 1)) * size;
  return (
    <>
    {items.length > size && <div className="ag-detail-controls">
      <button type="button" className="ag-btn" disabled={!offset} onClick={() => setPage(offset / size - 1)}>上一页</button>
      <span role="status">{offset + 1}–{Math.min(offset + size, items.length)} / {items.length}</span>
      <button type="button" className="ag-btn" disabled={offset + size >= items.length} onClick={() => setPage(offset / size + 1)}>下一页</button>
    </div>}
    <ul>{items.slice(offset, offset + size).map((item, index) => (
      <li key={JSON.stringify([item.layer, item.kind, item.source, item.version, index])}>
        <strong>{item.label}</strong> <span>{evidenceStatus(item) ?? '状态待核对'}</span>
        {item.summary ? <div>{item.summary}</div> : null}
        <EvidenceProvenance item={item} />
      </li>
    ))}</ul>
    </>
  );
}

const failedAction = new Set([
  'fail', 'failed', 'rejected', 'verification_failed', 'denied', 'access_denied', 'timed_out', 'error',
  'missing_id', 'orphaned', 'conflict',
]);

type DisclosureProps = Pick<DetailsHTMLAttributes<HTMLDetailsElement>, 'open' | 'onToggle' | 'name'>;

function ActionReceipts({ items, disclosure }: { items: ActivityEvidence[]; disclosure: DisclosureProps }) {
  const grouped = new Map<string, ActivityEvidence[]>();
  items.forEach((item, index) => {
    const parts = [item.task_id, item.run_id, item.delegation_id, item.ref];
    const key = parts.every(Boolean) ? JSON.stringify(parts) : String(index);
    const events = grouped.get(key);
    if (events) events.push(item);
    else grouped.set(key, [item]);
  });
  return (
    <details className="ag-detail-section" {...disclosure}>
      <summary>动作回执{items.length ? ` · ${items.length} 条事件` : ''}</summary>
      {grouped.size ? <ul>{[...grouped].map(([key, events]) => {
        const result = events.find(item => failedAction.has(item.status)) ?? events[events.length - 1];
        return <li key={key}>
          <details>
            <summary>{events[0].label} · {evidenceStatus(result) ?? '状态待核对'} · {events.length} 条事件</summary>
            <EvidenceRows items={events} />
          </details>
        </li>;
      })}</ul> : <p>暂无可见证据</p>}
    </details>
  );
}

export function GoalDetail({ project, goal, scrollHost, visible, waitingForList, binding, onBind, canBind, draftAction, onBack, onWorkbench, onConversation, onHistory, removeAction }: {
  project: BoardProject;
  goal: ActivityGoal & { restored?: boolean };
  scrollHost: RefObject<HTMLDivElement | null>;
  visible: boolean;
  waitingForList: boolean;
  binding: GoalBinding | null;
  onBind: (goal: ActivityGoal) => void;
  canBind: boolean;
  removeAction?: ReactNode;
  draftAction?: { confirm: (goal: ActivityGoal) => void; busy: boolean; retry: boolean; error?: string };
  onBack: () => void;
  onWorkbench: () => void;
  onConversation?: () => void;
  onHistory: (card: Card, button: HTMLButtonElement) => void;
}) {
  const workspace = project.caps?.workspace?.workspace_id;
  const readingKey = goalReadingKey(project, goal.goal_id, goal.revision);
  const detail = useGoalActivity(project.client, project.session.csrf, workspace ? {
    expected_workspace_id: workspace, expected_backend_instance_id: project.session.instance_id,
  } : null, goal, { poll: true, visible: visible && !waitingForList, readingPosition: readingKey });
  const revalidate = project.activity.revalidate;
  const revalidated = useRef<string | null>(null);
  const previousReading = useRef(readingKey);
  const positioned = useRef<string | null>(null);
  useEffect(() => {
    if (previousReading.current !== readingKey) clearGoalPosition(previousReading.current);
    previousReading.current = readingKey;
  }, [readingKey]);
  useEffect(() => {
    if (!detail.revisionMismatch || revalidated.current === readingKey) return;
    revalidated.current = readingKey;
    revalidate();
  }, [detail.revisionMismatch, readingKey, revalidate]);
  const current = detail.goals[0];
  const readingReady = Boolean(current && !detail.positionInvalidated);
  useLayoutEffect(() => {
    const host = scrollHost.current;
    if (!readingReady || !host) {
      positioned.current = null;
      return;
    }
    if (positioned.current !== readingKey) {
      positioned.current = readingKey;
      const top = readGoalPosition(readingKey).scrollTop;
      host.scrollTop = typeof top === 'number' && Number.isFinite(top) ? Math.max(0, top) : 0;
    }
    const save = () => saveGoalPosition(readingKey, { scrollTop: Math.max(0, host.scrollTop) });
    host.addEventListener('scroll', save, { passive: true });
    return () => host.removeEventListener('scroll', save);
  }, [readingKey, readingReady, scrollHost]);

  const accordionName = useId();
  const disclosure = (section: string, defaultOpen = false): DisclosureProps => ({
    name: accordionName,
    open: readGoalPosition(readingKey).sections?.[section] ?? defaultOpen,
    onToggle: event => {
      if (detail.positionInvalidated || waitingForList || event.target !== event.currentTarget || !event.currentTarget.isConnected) return;
      const open = event.currentTarget.open;
      const sections = readGoalPosition(readingKey).sections ?? {};
      // 只保存当前展开项。原生互斥折叠的两个 toggle 回调顺序不影响刷新结果。
      if (open) saveGoalPosition(readingKey, { sections: { requirements: false, [section]: true } });
      else if (sections[section] ?? defaultOpen) saveGoalPosition(readingKey, { sections: { ...sections, [section]: false } });
    },
  });
  const { current: evidence, historical } = splitEvidence(current?.evidence ?? []);
  const known = goal.restored && current ? current : goal;
  const history = project.cards.filter(card =>
    card.thread?.goalId === goal.goal_id || card.run?.goal?.id === goal.goal_id ||
    card.run?.history?.goalId === goal.goal_id || card.scope === goal.goal_id);
  const bound = binding?.projectId === project.id && binding.goalId === goal.goal_id && binding.revision === goal.revision &&
    binding.instance === project.session.instance_id && binding.workspace === workspace;
  return (
    <aside className="ag-goal-detail" aria-label="目标详情">
      <header>
        <button className="ag-btn" type="button" onClick={onBack}>返回看板</button>
        <span>{project.label}</span>
      </header>
      <div className="ag-goal-detail-body">
        {detail.error ? <div className="ag-detail-controls">
          <p role="alert">{detail.error}</p>
          <button type="button" className="ag-btn" onClick={detail.refresh}>重新读取</button>
        </div> : null}
        {detail.loading && !current ? <p role="status">正在读取目标详情…</p> : null}
        {!detail.error && (!goal.restored || current) ? <>
        <h2>{displayGoalTitle(project.label, known)}</h2>
        <span className={`ag-badge ag-badge-${known.failed ? 'failed' : known.lane}`}>{visibleStatus(known, project)}</span>
        {known.current_action ? <p><strong>当前动作</strong> {known.current_action}</p> : null}
        {known.next_step ? <p><strong>下一步</strong> {known.next_step}</p> : null}
        <div className="ag-detail-controls">
          {draftAction ? <button type="button" className="ag-btn ag-btn-primary" disabled={draftAction.busy || !current}
            onClick={() => draftAction.confirm(known)}>
            {draftAction.busy ? '正在核对草稿…' : draftAction.retry ? '核对原确认并拟案' : '确认目标并拟案'}
          </button> : null}
          <button type="button" className={draftAction ? 'ag-btn' : 'ag-btn ag-btn-primary'} disabled={bound || !canBind || !current} onClick={() => onBind(known)}>
            {bound ? '已绑定此目标' : '在此目标继续'}
          </button>
          {visible && current && current.goal_id === goal.goal_id && !detail.positionInvalidated &&
            <>
              <WorkbenchLauncher fromBoard client={project.client} caps={project.caps} instance={project.session.instance_id}
                goalId={goal.goal_id} goalTitle={displayGoalTitle(project.label, known)} project={project.label}
                suite={project.runs.board?.goals.find(g => g.id === goal.goal_id)?.suite} />
              <ProfessionManager fromBoard client={project.client} caps={project.caps} instance={project.session.instance_id}
                goalId={goal.goal_id} goalTitle={displayGoalTitle(project.label, known)} project={project.label} />
            </>}
          <button type="button" className="ag-btn" onClick={onWorkbench}>打开目标工作台</button>
          {current &&
            !waitingForList &&
            project.caps?.chat?.agents?.some(agent => agent.ref === 'l3-model' && agent.available) &&
            current.goal_id === goal.goal_id &&
            typeof current.spec_revision === 'number' &&
            current.spec_revision > 0 && (
              <ProjectPlanLink
                compact
                session={project.session}
                instanceId={project.session.instance_id}
                workspaceId={workspace}
                goalId={current.goal_id}
                specRevision={current.spec_revision}
              />
            )}
          {onConversation ? <button type="button" className="ag-btn" disabled={!current} onClick={onConversation}>原目标对话</button> : null}
          {removeAction}
        </div>
        {draftAction?.error ? <p role="alert">{draftAction.error}</p> : null}
        <details className="ag-detail-section" {...disclosure('requirements', true)}>
          <summary>需求与标准</summary>
          {current?.facts?.length ? <dl>
            {current.facts.map((fact, index) => (
              <div key={JSON.stringify([fact.key, fact.source, fact.version, index])}>
                <dt>{fact.label}</dt><dd className="ag-fact-value">{fact.key === 'where' && fact.value === workspace
                  ? project.label : showFact(fact.key, fact.value)}</dd>
              </div>
            ))}
          </dl> : <p>{detail.loading ? '正在读取…' : '暂无需求事实'}</p>}
          {current?.facts?.length ? (
            <details>
              <summary>需求来源与版本</summary>
              <dl>{current.facts.map((fact, index) => (
                <div key={JSON.stringify([fact.key, fact.source, fact.version, index])}>
                  <dt>{fact.label}</dt><dd>{fact.source} · {fact.version}</dd>
                  {fact.key === 'where' && fact.value === workspace ? <dd>{fact.value}</dd> : null}
                </div>
              ))}</dl>
            </details>
          ) : null}
        </details>
        {sections.map(({ title, applies }) => {
          const items = evidence.filter(applies);
          // 后台只在读回并核对候选绑定后才标记 verification.report。检查条目和缺证提示不能另算报告。
          const reports = new Set(items.filter(item => item.kind === 'independent_verification' &&
            item.source === 'verification.report' && item.candidate_id && item.version &&
            ['verified', 'failed', 'inconclusive'].includes(item.status)).map(item => item.version));
          const heading = title !== '独立验收' ? title + (items.length ? ` · ${items.length}` : '') :
            reports.size ? `独立验收 · ${reports.size} 份报告` :
              detail.more || !current ? '独立验收 · 待核对' : '缺独立验收 · 0 份报告';
          return (
            <details className="ag-detail-section" key={title} {...disclosure(title)}>
              <summary>{heading}</summary>
              {title === '独立验收' && <p>{reports.size ? '核对当前候选的检查结果、版本和产物后，再到目标工作台查看交付。'
                : '签收前需有本次候选的独立验收报告与对应产物。执行器自测不能代替独立验收。'}</p>}
              {items.length ? <EvidenceRows items={items} /> : <p>{detail.loading ? '正在读取…' : '暂无可见证据'}</p>}
            </details>
          );
        })}
        <ActionReceipts items={evidence.filter(item => item.layer === 'L1')} disclosure={disclosure('actions')} />
        {detail.more ? <button className="ag-btn" type="button" onClick={detail.more} aria-disabled={detail.loading}>加载更多证据</button> : null}
        {historical.length > 0 ? (
          <details className="ag-detail-section" {...disclosure('historical-evidence')}>
            <summary>历史规格、运行与验收 · {historical.length}</summary>
            <EvidenceRows items={historical} />
          </details>
        ) : null}
        </> : null}
        {!detail.error ? <>
        {history.filter(card => card.thread && (card.thread.quote || card.thread.uncertain || card.thread.error)).map(card => (
          <button key={card.id} type="button" className="ag-btn" onClick={event => onHistory(card, event.currentTarget)}>
            {card.thread?.quote ? '查看费用确认' : '查看发送状态'}
          </button>
        ))}
        {history.some(card => card.kind === 'run') ? <section aria-label="目标运行与任务">
          <h3>运行与任务</h3>
          <HistoryCards projectId={project.id} cards={history.filter(card => card.kind === 'run')} onHistory={onHistory} />
        </section> : null}
        <ProjectHistory projectId={project.id} cards={history.filter(card => card.kind !== 'run')} heading="会话与历史版本" onHistory={onHistory}
          disclosure={disclosure('conversations')} />
        </> : null}
      </div>
    </aside>
  );
}

function ProjectHistory({ projectId, cards, heading, onHistory, disclosure }: {
  projectId: string;
  cards: Card[];
  heading: string;
  disclosure?: DisclosureProps;
  onHistory: (card: Card, button: HTMLButtonElement) => void;
}) {
  const [limit, setLimit] = useState(8);
  return (
    <details className="ag-detail-section" {...disclosure}>
      <summary>{heading}{cards.length ? ` · ${cards.length}` : ''}</summary>
      {cards.length ? <HistoryCards projectId={projectId} cards={cards.slice(0, limit)} onHistory={onHistory} /> : <p>暂无记录</p>}
      {cards.length > limit ? <button className="ag-btn" type="button" onClick={() => setLimit(limit + 8)}>显示更早记录</button> : null}
    </details>
  );
}

export function HistoryCards({ projectId, cards, onHistory }: {
  projectId: string;
  cards: Card[];
  onHistory: (card: Card, button: HTMLButtonElement) => void;
}) {
  return <ul className="ag-project-goals">
    {cards.map(card => <li key={card.id}>
      <button type="button" className="ag-goal-card" data-card-id={JSON.stringify([projectId, card.id])}
        onClick={event => activateBoardCard(event, button => onHistory(card, button))}>
        <strong>{card.title}</strong>
        <span className={`ag-badge ag-badge-${card.lane}`}>{card.status}</span>
        {card.summary ? <span className="ag-goal-card-preview">{card.summary}</span> : null}
      </button>
    </li>)}
  </ul>;
}
