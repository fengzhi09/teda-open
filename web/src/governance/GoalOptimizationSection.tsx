import { useEffect, useLayoutEffect, useMemo, useRef, useState } from 'react';
import { isDeliveryResultUncertain, nextCommandId, type TedaWebClient } from '../api/client';
import type { BoardGoal, TaskDetailOut, UIBaseOut } from '../api/types';
import { bspBindingChangeLabels, bspBindingLabels, optimizationVersionShape, type BSPVersion } from '../managers/protocol';
import { isTaskTerminalStage } from '../t55/pendingUtils';
import { resolveExpectedRun } from '../taskSteer/taskSteerUtils';
import './goalOptimization.css';

export const OPTIMIZATION_OPPORTUNITIES = 'ui.governance.opportunities';
export const SELECT_OPTIMIZATION = 'ui.governance.select';

const digest = /^[0-9a-f]{64}$/;
const layers = /^(?:L[1-5])$/;

interface Opportunity {
  id: string;
  layer: string;
  kind: string;
  summary: string;
  step?: string;
  task_id: string;
  run_id: string;
  suite_id: string;
  suite_revision: string;
  evidence_digest: string;
  version_pinned: boolean;
}

interface OpportunitiesOut extends UIBaseOut {
  workspace_id: string;
  goal_id: string;
  goal_revision: number;
  opportunities: Opportunity[];
  comparisons?: Comparison[];
}

type ComparativeOutcome = 'pending' | 'incomparable' | 'improved' | 'regressed' | 'unchanged';
type VerificationStatus = 'verified' | 'rejected' | 'inconclusive' | 'unknown' | 'pending';

interface Sample {
  task_id: string;
  run_id: string;
  suite_id: string;
  suite_revision: string;
  version_pinned: boolean;
  verification_status: VerificationStatus;
  state: string;
}

interface Comparison {
  selection_id: string;
  opportunity_id: string;
  goal_revision: number;
  status: ComparativeOutcome;
  reason: string;
  attribution: 'unproven';
  opportunity: Opportunity;
  source: Sample;
  candidate?: Sample;
  version?: unknown;
}

const outcomes: Record<ComparativeOutcome, string> = {
  pending: '等待复测结果',
  incomparable: '样本暂不可比较',
  improved: '独立核验结果改善',
  regressed: '独立核验结果退步',
  unchanged: '独立核验结果无变化',
};

const verificationLabels: Record<VerificationStatus, string> = {
  verified: '核验通过',
  rejected: '核验未通过',
  inconclusive: '核验结论未定',
  unknown: '缺少核验结果',
  pending: '等待核验',
};

interface Selection {
  id: string;
  opportunity: Opportunity;
  goal_revision: number;
  selected_at: string;
}

interface SelectOut extends UIBaseOut {
  selection: Selection;
}

type SelectionAttempt = { commandId: string; receipt?: Selection };

const selectionsByClient = new WeakMap<TedaWebClient, Map<string, SelectionAttempt>>();

interface Scope {
  instanceId: string;
  csrf: string;
  workspaceId: string;
  goalId: string;
  goalRevision: number;
  taskId: string;
  taskRevision: number;
  runId?: string;
  suiteRevision: string;
}

interface Props {
  client: TedaWebClient;
  instanceId: string;
  workspaceId: string;
  goal: BoardGoal;
  taskDetail: TaskDetailOut | null;
  canSelect: boolean;
  onPlanRetest?: (selectionId: string, summary: string) => void;
}

function verifySession(client: TedaWebClient, scope: Scope) {
  const current = client.getSessionMeta();
  return current?.csrf === scope.csrf && current.instance_id === scope.instanceId &&
    Date.parse(current.expires_at) > Date.now();
}

function scopeArgs(scope: Scope) {
  return {
    expected_backend_instance_id: scope.instanceId,
    workspace_id: scope.workspaceId,
    goal_id: scope.goalId,
  };
}

function sameOpportunity(actual: Opportunity | undefined, expected: Opportunity) {
  return actual?.id === expected.id && actual.evidence_digest === expected.evidence_digest &&
    actual.task_id === expected.task_id && actual.run_id === expected.run_id &&
    actual.suite_id === expected.suite_id && actual.suite_revision === expected.suite_revision &&
    actual.kind === expected.kind && actual.summary === expected.summary && actual.layer === expected.layer &&
    actual.step === expected.step && actual.version_pinned === expected.version_pinned;
}

function selectionKey(scope: Scope, point: Opportunity) {
  return JSON.stringify([scope.instanceId, scope.workspaceId, scope.goalId, scope.goalRevision, point.id, point.evidence_digest]);
}

function acceptsPoint(scope: Scope, point: Opportunity) {
  return Boolean(point && digest.test(point.id) && digest.test(point.evidence_digest) && layers.test(point.layer) &&
    typeof point.summary === 'string' && point.summary.trim() && point.task_id === scope.taskId &&
    typeof point.run_id === 'string' && point.run_id && (!scope.runId || point.run_id === scope.runId) &&
    point.suite_id === 'teda/coding' && point.suite_revision === scope.suiteRevision &&
    typeof point.version_pinned === 'boolean');
}

function validSample(sample: Sample | undefined) {
  return Boolean(sample && typeof sample.task_id === 'string' && sample.task_id &&
    typeof sample.run_id === 'string' && sample.run_id && sample.suite_id === 'teda/coding' &&
    typeof sample.suite_revision === 'string' && sample.suite_revision && Object.hasOwn(verificationLabels, sample.verification_status) &&
    typeof sample.version_pinned === 'boolean' && typeof sample.state === 'string');
}

function acceptsComparison(scope: Scope, comparison: Comparison) {
  return Boolean(comparison && digest.test(comparison.selection_id) && digest.test(comparison.opportunity_id) &&
    comparison.opportunity?.id === comparison.opportunity_id && typeof comparison.opportunity.summary === 'string' &&
    Number.isSafeInteger(comparison.goal_revision) && comparison.goal_revision > 0 && comparison.goal_revision <= scope.goalRevision &&
    Object.hasOwn(outcomes, comparison.status) && typeof comparison.reason === 'string' &&
    comparison.attribution === 'unproven' && validSample(comparison.source) &&
    comparison.source.task_id === comparison.opportunity.task_id && comparison.source.run_id === comparison.opportunity.run_id &&
    comparison.source.suite_revision === comparison.opportunity.suite_revision &&
    (!comparison.candidate || validSample(comparison.candidate)));
}

function SampleSummary({ label, sample }: { label: string; sample: Sample }) {
  return <div>
    <dt>{label}</dt>
    <dd>{verificationLabels[sample.verification_status]}</dd>
    <dd>{sample.suite_id}@{sample.suite_revision} · {sample.version_pinned ? '已核对固定版本' : '缺少固定版本凭据'}</dd>
    <dd>任务 {sample.task_id} · 运行 {sample.run_id}</dd>
  </div>;
}

const versionStatusLabels = {
  baseline_unpinned: '原运行缺少固定版本凭据。',
  awaiting_candidate: '等待有凭据的新版本候选。',
  missing_comparable_replay: '当前绑定已有变化，等待同一业务样本的版本复测。',
  binding_unverified: '当前绑定待核验。',
};

function completeVersion(version: BSPVersion | undefined) {
  if (!version?.publisher_id || !version.suite_id || !version.entry || !version.suite_revision) return '';
  return `${version.publisher_id} / ${version.suite_id} · 修订 ${version.suite_revision}`;
}

function VersionProgress({ value }: { value: unknown }) {
  const parsed = optimizationVersionShape.safeParse(value);
  if (!parsed.success) return null;
  const { baseline, baseline_package: baselinePackage, current_binding: current, status } = parsed.data;
  const baselineName = completeVersion(baseline);
  const currentName = completeVersion(current?.version);
  return <div data-testid="optimization-version-progress">
    <p>{versionStatusLabels[status]}</p>
    <dl>
      {baselineName && baselinePackage && status !== 'baseline_unpinned' ? <div>
        <dt>原运行固定套件</dt><dd>{baselineName}</dd>
        <dd>{baselinePackage.package_id} · 资源包修订 {baselinePackage.package_revision}</dd>
      </div> : null}
      {current && status !== 'baseline_unpinned' && <div>
        <dt>当前工程绑定</dt><dd>{bspBindingLabels[current.status]}</dd>
        {currentName && <dd>{currentName}</dd>}
        {current.package && <dd>{current.package.package_id} · 资源包修订 {current.package.package_revision}</dd>}
        {current.binding_revision !== undefined && <dd>绑定修订 {current.binding_revision}</dd>}
        {current.last_change && <dd>最近变更 {bspBindingChangeLabels[current.last_change.action]} · <code>{current.last_change.receipt_id}</code></dd>}
      </div>}
    </dl>
  </div>;
}

export function GoalOptimizationSection({
  client, instanceId, workspaceId, goal, taskDetail, canSelect, onPlanRetest,
}: Props) {
  const [snapshot, setSnapshot] = useState<{ scope: Scope; points: Opportunity[]; comparisons: Comparison[] }>();
  const [refresh, setRefresh] = useState(0);
  const [action, setAction] = useState<{ scope: Scope; pointId: string; status: 'sending' | 'uncertain' | 'selected'; reason?: string }>();
  const [changed, setChanged] = useState<Scope>();
  const [openComparison, setOpenComparison] = useState('');
  const comparisonScope = JSON.stringify([instanceId, workspaceId, goal.id]);
  const pending = useRef<AbortController | null>(null);

  const latestRun = [...(goal.runs ?? [])].reverse().find(item => item.task_id && item.suite_id === 'teda/coding');
  const taskId = goal.current_task?.task_id || latestRun?.task_id;
  const detail = taskDetail?.task_id === taskId ? taskDetail : null;
  const runId = (detail && resolveExpectedRun(detail)) || (goal.current_task ? goal.current_task.run_id : latestRun?.run_id);
  const stage = detail?.stage || goal.current_task?.stage || goal.current_task?.status || latestRun?.status;
  const suiteRevision = goal.suite?.suite_id === 'teda/coding' ? goal.suite.suite_revision : '';
  const csrf = client.getSessionMeta()?.csrf;
  const scope = useMemo<Scope | null>(() => csrf && workspaceId && taskId && suiteRevision
    ? { instanceId, csrf, workspaceId, goalId: goal.id, goalRevision: goal.revision, taskId,
        taskRevision: detail?.revision ?? 0, runId, suiteRevision }
    : null, [csrf, detail?.revision, goal.id, goal.revision, instanceId, runId, stage, suiteRevision, taskId, workspaceId]);

  useEffect(() => {
    if (!scope || !verifySession(client, scope)) return;
    const ctrl = new AbortController();
    const update = () => setRefresh(value => value + 1);
    window.addEventListener('focus', update);
    void client.call<OpportunitiesOut>(OPTIMIZATION_OPPORTUNITIES, scopeArgs(scope), ctrl.signal).then(
      out => {
        if (ctrl.signal.aborted) return;
        if (!verifySession(client, scope) || out.instance_id !== scope.instanceId ||
            out.workspace_id !== scope.workspaceId || out.goal_id !== scope.goalId ||
            out.goal_revision !== scope.goalRevision || !Array.isArray(out.opportunities)) {
          setSnapshot(undefined);
          return;
        }
        const byID = new Map<string, Opportunity>();
        for (const point of out.opportunities) {
          if (isTaskTerminalStage(stage) && stage !== 'canceled' && stage !== 'cancelled' && acceptsPoint(scope, point)) {
            byID.set(point.id, point);
          }
        }
        setSnapshot({
          scope, points: [...byID.values()],
          comparisons: Array.isArray(out.comparisons) ? out.comparisons.filter(comparison => acceptsComparison(scope, comparison)) : [],
        });
      },
      () => { if (!ctrl.signal.aborted) setSnapshot(undefined); },
    );
    return () => {
      ctrl.abort();
      window.removeEventListener('focus', update);
    };
  }, [client, refresh, scope, stage]);

  useLayoutEffect(() => () => pending.current?.abort(), [client, scope, canSelect]);

  function select(point: Opportunity) {
    if (!scope || snapshot?.scope !== scope || !canSelect || pending.current ||
        !verifySession(client, scope) || !snapshot.points.includes(point)) return;
    const key = selectionKey(scope, point);
    let selections = selectionsByClient.get(client);
    if (!selections) {
      selections = new Map();
      selectionsByClient.set(client, selections);
    }
    const attempt = selections.get(key) ?? { commandId: nextCommandId('optimization') };
    if (attempt.receipt) return;
    selections.set(key, attempt);
    const ctrl = new AbortController();
    pending.current = ctrl;
    setChanged(undefined);
    setAction({ scope, pointId: point.id, status: 'sending' });
    void client.call<SelectOut>(SELECT_OPTIMIZATION, {
      ...scopeArgs(scope),
      expected_goal_revision: scope.goalRevision,
      opportunity_id: point.id,
      evidence_digest: point.evidence_digest,
      command_id: attempt.commandId,
      approved: true,
    }, ctrl.signal).then(out => {
      if (ctrl.signal.aborted || !verifySession(client, scope)) return;
      const receipt = out.selection;
      if (out.instance_id !== scope.instanceId || !receipt || !digest.test(receipt.id) ||
          receipt.goal_revision !== scope.goalRevision || !sameOpportunity(receipt.opportunity, point) ||
          !Number.isFinite(Date.parse(receipt.selected_at))) throw new Error('未能核对改进点选取回执。');
      selections.set(key, { ...attempt, receipt });
      setAction({ scope, pointId: point.id, status: 'selected' });
      setRefresh(value => value + 1);
    }).catch((error: unknown) => {
      if (ctrl.signal.aborted) return;
      if (isDeliveryResultUncertain(error)) {
        setAction({ scope, pointId: point.id, status: 'uncertain', reason: '回执暂未确认，可核对原选取。' });
      } else {
        selections.delete(key);
        setAction(undefined);
        setChanged(scope);
        setSnapshot(undefined);
        setRefresh(value => value + 1);
      }
    }).finally(() => {
      if (pending.current === ctrl) pending.current = null;
    });
  }

  if (!scope || !verifySession(client, scope) || snapshot?.scope !== scope || (!snapshot.points.length && !snapshot.comparisons.length)) {
    return scope && changed === scope ? <p role="status" className="field-help">原改进点已有变化，已刷新证据。</p> : null;
  }

  const planRetest = (selectionId: string, summary: string) => {
    if (onPlanRetest && verifySession(client, scope)) onPlanRetest(selectionId, summary);
  };

  return <>
    {snapshot.points.length > 0 && <details className="goal-optimization" data-testid="goal-optimization-opportunities">
    <summary>可核对的改进点（{snapshot.points.length}）</summary>
    <ul className="goal-optimization-list">
      {snapshot.points.map(point => {
        const attempt = selectionsByClient.get(client)?.get(selectionKey(scope, point));
        const receipt = attempt?.receipt;
        const phase = action?.scope === scope && action.pointId === point.id ? action : undefined;
        return <li key={point.id}>
          <p>{point.summary}</p>
          <details>
            <summary>查看来源{receipt ? '与收据' : ''}</summary>
            <dl>
              <div><dt>来源层级</dt><dd>{point.layer}</dd></div>
              {point.step && <div><dt>执行步骤</dt><dd>{point.step}</dd></div>}
              <div><dt>任务</dt><dd>{point.task_id}</dd></div>
              <div><dt>运行</dt><dd>{point.run_id}</dd></div>
              <div><dt>流程版本</dt><dd>{point.suite_id}@{point.suite_revision}</dd></div>
              <div><dt>版本凭据</dt><dd>{point.version_pinned ? '已核对固定版本' : '缺少固定版本凭据'}</dd></div>
              {receipt && <div><dt>选取收据</dt>
                <dd><code>{receipt.id}</code></dd>
                <dd><time dateTime={receipt.selected_at}>{new Date(receipt.selected_at).toLocaleString('zh-CN')}</time></dd>
              </div>}
            </dl>
          </details>
          <div role="status" className="field-help">
            {receipt ? '已选为改进点，等待对照验证。' : phase?.status === 'sending' ? '正在保存私有选取…' : phase?.reason ?? ''}
          </div>
          {receipt && onPlanRetest && !snapshot.comparisons.some(item => item.selection_id === receipt.id) &&
            <button type="button" className="btn btn-sm" onClick={() => planRetest(receipt.id, point.summary)}>拟定原目标复测方案</button>}
          {canSelect && !receipt && <button type="button" className="btn btn-sm"
            onClick={() => select(point)} disabled={action?.scope === scope && action.status === 'sending'}>
            {attempt ? '核对原选取' : '选为改进点'}
          </button>}
        </li>;
      })}
    </ul>
    </details>}
    {snapshot.comparisons.length > 0 && <details className="goal-optimization" data-testid="goal-optimization-comparisons"
      open={openComparison === comparisonScope}
      onToggle={event => {
        if (event.target !== event.currentTarget) return;
        const open = event.currentTarget.open;
        setOpenComparison(previous => open ? comparisonScope : previous === comparisonScope ? '' : previous);
      }}>
      <summary>已选改进点与对照（{snapshot.comparisons.length}）</summary>
      <ul className="goal-optimization-list">
        {snapshot.comparisons.map(comparison => <li key={comparison.selection_id}>
          <p>{comparison.opportunity.summary}</p>
          <strong>{outcomes[comparison.status]}</strong>
          <p>{comparison.reason}</p>
          <details>
            <summary>查看对照样本与收据</summary>
            <dl>
              <SampleSummary label="原样本" sample={comparison.source} />
              {comparison.candidate && <SampleSummary label="复测样本" sample={comparison.candidate} />}
              <div><dt>选取收据</dt><dd><code>{comparison.selection_id}</code></dd></div>
            </dl>
            <VersionProgress value={comparison.version} />
            <p>结果变化的原因仍待验证。</p>
          </details>
          {onPlanRetest && comparison.status === 'pending' && !comparison.candidate &&
            comparison.goal_revision === scope.goalRevision && comparison.source.task_id === scope.taskId &&
            <button type="button" className="btn btn-sm" onClick={() => planRetest(comparison.selection_id, comparison.opportunity.summary)}>
              拟定原目标复测方案
            </button>}
        </li>)}
      </ul>
    </details>}
  </>;
}
