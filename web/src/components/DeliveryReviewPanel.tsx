import { ModelResponse } from '../modelResponse/ModelResponse';
import { ResourceText, ResourceLinksDisabled } from '../resources/ResourceProvider';
import { useEffect, useId, useRef, useState, useSyncExternalStore } from 'react';
import { nextCommandId, type TedaWebClient } from '../api/client';
import type { BoardDelivery, BoardGoal, BoardOut } from '../api/types';
import { formatProblemNotice, isUncertainCommandError } from '../t55/pendingUtils';
import { NativeDialog } from './NativeDialog';
import { isPresalesDeliveryWithdrawn } from '../presalesWorkflow/presalesWorkflowUtils';
import { currentReviewDelivery, deliveryReviewLabel } from './deliveryReview';
import './deliveryReview.css';
import './reviewDetails.css';

interface ReviewContext {
  client: TedaWebClient;
  instanceId: string;
  workspaceId?: string;
  projectLabel: string;
  canApply: boolean;
  canReadReport: boolean;
  onBoardUpdate: (out: BoardOut) => void;
}

type ReviewAction = 'accept_delivery' | 'return_delivery';

interface ReviewCommand {
  action: ReviewAction;
  command_id: string;
  goal_id: string;
  expected_revision: number;
  delivery_id: string;
  delivery_version: number;
  review_digest: string;
  checked_criteria: number[];
  reason?: string;
}

interface ReviewDraft {
  checked: number[];
  reason: string;
  command?: ReviewCommand;
}

// Keep unfinished input within its scoped client and frozen revision.
const draftsByClient = new WeakMap<TedaWebClient, Map<string, ReviewDraft>>();

function getDrafts(client: TedaWebClient) {
  const existing = draftsByClient.get(client);
  if (existing) return existing;
  const drafts = new Map<string, ReviewDraft>();
  draftsByClient.set(client, drafts);
  return drafts;
}

interface DecisionFeedback {
  conflicts: Set<string>;
  listeners: Map<string, Set<() => void>>;
}

// 只保留发生过冲突的版本和当前订阅，不保存原因或命令。
const feedbackByClient = new WeakMap<TedaWebClient, DecisionFeedback>();

function getDecisionFeedback(context: ReviewContext, goalId: string, delivery?: BoardDelivery) {
  let feedback = feedbackByClient.get(context.client);
  if (!feedback) {
    feedback = { conflicts: new Set(), listeners: new Map() };
    feedbackByClient.set(context.client, feedback);
  }
  const store = feedback;
  // 采纳会改变目标修订与复核摘要，结果归属仍是原交付版本。
  const key = JSON.stringify([context.instanceId, context.workspaceId, goalId,
    delivery?.task_id, delivery?.id, delivery?.version]);
  return {
    getSnapshot: () => store.conflicts.has(key),
    subscribe: (listener: () => void) => {
      let listeners = store.listeners.get(key);
      if (!listeners) {
        listeners = new Set();
        store.listeners.set(key, listeners);
      }
      listeners.add(listener);
      return () => {
        listeners.delete(listener);
        if (!listeners.size) store.listeners.delete(key);
      };
    },
    markCompeting: () => {
      if (store.conflicts.has(key)) return;
      store.conflicts.add(key);
      for (const listener of store.listeners.get(key) ?? []) listener();
    },
  };
}

function sameDelivery(delivery: BoardDelivery, candidate: BoardDelivery) {
  return candidate.id === delivery.id && candidate.version === delivery.version && candidate.task_id === delivery.task_id;
}

function matchesScope(context: ReviewContext, out: BoardOut) {
  return out.instance_id === context.instanceId &&
    (!context.workspaceId || out.workspace?.workspace_id === context.workspaceId) &&
    context.client.getSessionMeta()?.instance_id === context.instanceId;
}

type ReportRead =
  | { status: 'loading' }
  | { status: 'failed'; notice: string }
  | { status: 'ready'; raw: string; report: ParsedReport };

type CheckStatus = '通过' | '失败' | '无法判定' | '未验' | '未核实';

type ReportCheckRow = {
  name: string;
  status: CheckStatus;
  exitCode: number | null;
  skip: string | null;
  truncated: boolean;
};

type ParsedReport = {
  checks: ReportCheckRow[];
  scopeOk: boolean | null;
  changedPaths: string[] | null;
  verdict: string | null;
};

const sameDigest = (left: unknown, right: unknown) =>
  typeof left === 'string' && typeof right === 'string' && left.toLowerCase() === right.toLowerCase();

const sha256Hex = async (text: string) => {
  const bytes = await crypto.subtle.digest('SHA-256', new TextEncoder().encode(text));
  return Array.from(new Uint8Array(bytes), byte => byte.toString(16).padStart(2, '0')).join('');
};

const readCheck = (value: unknown): ReportCheckRow => {
  if (!value || typeof value !== 'object' || Array.isArray(value)) {
    return { name: '未命名检查项', status: '未核实', exitCode: null, skip: null, truncated: false };
  }
  const item = value as Record<string, unknown>;
  const name = typeof item.name === 'string' && item.name.trim() ? item.name : '未命名检查项';
  const skip = typeof item.skipped === 'string' ? item.skipped : null;
  const badSkip = item.skipped !== undefined && typeof item.skipped !== 'string';
  const validExit = typeof item.exit_code === 'number' && Number.isFinite(item.exit_code) && Number.isInteger(item.exit_code);
  const exitCode = validExit ? (item.exit_code as number) : null;
  const truncated = item.truncated === true;
  const badTruncated = item.truncated !== undefined && typeof item.truncated !== 'boolean';
  const ok = item.ok === true ? true : item.ok === false ? false : null;
  let status: CheckStatus;
  if (skip !== null) status = '未验';
  else if (exitCode !== null && exitCode !== 0) status = '失败';
  else if (exitCode === 0 && truncated) status = '无法判定';
  else if (ok === false && exitCode !== null && !badTruncated) status = '失败';
  else if (ok === true && exitCode === 0 && !truncated && !badTruncated && !badSkip) status = '通过';
  else status = '未核实';
  return { name, status, exitCode, skip, truncated };
};

const parseIndependentReport = (raw: string): ParsedReport | null => {
  let parsed: unknown;
  try {
    parsed = JSON.parse(raw);
  } catch {
    return null;
  }
  if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) return null;
  const data = parsed as Record<string, unknown>;
  const changedPaths = Array.isArray(data.changed_paths) && data.changed_paths.every(path => typeof path === 'string')
    ? data.changed_paths as string[]
    : null;
  return {
    checks: Array.isArray(data.checks) ? data.checks.map(readCheck) : [],
    scopeOk: typeof data.scope_ok === 'boolean' ? data.scope_ok : null,
    changedPaths,
    verdict: typeof data.verdict === 'string' && data.verdict.trim() ? data.verdict : null,
  };
};

const verdictText = (verdict: string | null) => {
  if (verdict === null) return '未核实';
  if (verdict === 'rejected') return '已拒绝（rejected）';
  if (verdict === 'inconclusive') return '结论未定（inconclusive）';
  return verdict;
};

function IndependentReport({ delivery, client, refreshEvidence }: {
  delivery: BoardDelivery;
  client: TedaWebClient;
  refreshEvidence: () => void;
}) {
  const [read, setRead] = useState<{ client: TedaWebClient; result: ReportRead } | null>(null);
  const request = useRef<AbortController | null>(null);
  const clientRef = useRef(client);
  clientRef.current = client;
  const result = read?.client === client ? read.result : null;
  useEffect(() => {
    setRead(null);
    return () => {
      request.current?.abort();
      request.current = null;
    };
  }, [client]);
  const evidence = delivery.review?.evidence;
  if (!evidence?.report_ref || !evidence.report_digest || !evidence.run_id ||
      !evidence.candidate_id || !evidence.patch_digest || !evidence.verifier_digest || !delivery.task_id) return null;
  const { report_ref, report_digest, run_id, candidate_id, patch_digest, verifier_digest, snapshot_digest } = evidence;
  const taskId = delivery.task_id;
  const closeReport = () => {
    request.current?.abort();
    request.current = null;
    setRead(null);
  };
  const readReport = async () => {
    if (request.current) return;
    const controller = new AbortController();
    request.current = controller;
    const capturedClient = client;
    const isCurrent = () =>
      !controller.signal.aborted && request.current === controller && clientRef.current === capturedClient;
    const show = (next: ReportRead) => {
      if (isCurrent()) setRead({ client: capturedClient, result: next });
    };
    show({ status: 'loading' });
    try {
      const artifact = await capturedClient.getArtifact({
        task_id: taskId, ref: report_ref, expected_run: run_id, expected_candidate_id: candidate_id,
        expected_patch_digest: patch_digest, expected_verifier_digest: verifier_digest,
      }, AbortSignal.any([controller.signal, AbortSignal.timeout(12000)]));
      if (!isCurrent()) return;
      if (!artifact || artifact.eof !== true || artifact.task_id !== taskId ||
          artifact.ref !== report_ref || artifact.kind !== 'report') {
        show({ status: 'failed', notice: '独立验收报告未完整返回或类型不匹配，未核实。' });
        return;
      }
      const binding = artifact.binding;
      const bindingMatches = binding != null &&
        binding.verified === true &&
        binding.current_run === true &&
        binding.task_id === taskId &&
        binding.ref === report_ref &&
        binding.kind === 'report' &&
        binding.run === run_id &&
        binding.candidate_id === candidate_id &&
        binding.patch_digest === patch_digest &&
        binding.verifier_digest === verifier_digest &&
        sameDigest(binding.content_digest, report_digest) &&
        (!snapshot_digest || sameDigest(binding.snapshot_digest, snapshot_digest));
      if (!bindingMatches) {
        show({ status: 'failed', notice: '报告与归档的冻结版本不一致。请刷新原目标以核对证据。' });
        refreshEvidence();
        return;
      }
      if (artifact.data !== undefined && typeof artifact.data !== 'string') {
        show({ status: 'failed', notice: '独立验收报告内容格式无效，未核实。' });
        return;
      }
      const raw = artifact.data ?? '';
      const digest = await sha256Hex(raw);
      if (!isCurrent()) return;
      if (!sameDigest(digest, report_digest)) {
        show({ status: 'failed', notice: '报告正文摘要与归档不一致，正文未核实。此处不提供摘要或原文；请关闭本面板后使用原报告按钮手动重试。' });
        return;
      }
      const report = parseIndependentReport(raw);
      if (!report) {
        show({ status: 'failed', notice: '独立验收报告不是可识别的结构化报告，未核实结果已排除。' });
        return;
      }
      show({ status: 'ready', raw, report });
    } catch (err) {
      if (isCurrent()) {
        show({ status: 'failed', notice: formatProblemNotice(err, '读取独立验收报告失败。') });
      }
    } finally {
      if (request.current === controller) request.current = null;
    }
  };
  return (
    <>
      <button type="button" className="btn btn-sm review-detail-trigger" aria-haspopup="dialog" onClick={event => {
        event.currentTarget.focus({ preventScroll: true });
        void readReport();
      }}>查看独立验收报告</button>
      <NativeDialog open={result !== null} title="独立验收报告内容（原始回执）" onClose={closeReport}
        closeLabel="返回交付复核" size="wide" className="review-detail-dialog">
        {result?.status === 'loading' ? <p role="status">正在读取独立验收报告…</p> : null}
        {result?.status === 'failed' ? <p role="alert">{result.notice}</p> : null}
        {result?.status === 'ready' ? (
          <>
            <p className="field-help">来源：本次冻结交付的独立验收报告（原始摘要已校验）。</p>
            <p>报告结论：{verdictText(result.report.verdict)}</p>
            {result.report.scopeOk !== null ? (
              <p>范围一致性：{result.report.scopeOk ? '一致' : '不一致'}</p>
            ) : null}
            {result.report.changedPaths !== null ? (
              <div>
                <p>变更文件：</p>
                {result.report.changedPaths.length ? (
                  <ul>
                    {result.report.changedPaths.map((path, index) => (
                      <li key={`${index}-${path}`}>{path}</li>
                    ))}
                  </ul>
                ) : <p>无</p>}
              </div>
            ) : null}
            <p className="field-help">仅覆盖报告列出的检查项，不推断未列出的内容；报告未提供结构化的数值预期值。</p>
            {result.report.checks.length === 0 ? (
              <p>报告未提供检查明细</p>
            ) : (
              <ul>
                {result.report.checks.map((check, index) => (
                  <li key={`${index}-${check.name}`}>
                    <span>{check.name}</span>
                    <span>；状态：{check.status}</span>
                    {check.exitCode !== null ? <span>；退出码：{check.exitCode}</span> : null}
                    {check.skip !== null ? <span>；跳过原因：{check.skip.trim() ? check.skip : '未提供原因'}</span> : null}
                    {check.truncated ? <span>；输出截断：是</span> : null}
                  </li>
                ))}
              </ul>
            )}
            <details>
              <summary>查看原始验收报告文本</summary>
              <pre className="delivery-review-report">{result.raw || '（空报告）'}</pre>
            </details>
          </>
        ) : null}
      </NativeDialog>
    </>
  );
}

function ReviewEvidence({ delivery }: { delivery: BoardDelivery }) {
  const review = delivery.review;
  const evidence = review?.evidence;
  const presales = delivery.kind === 'presales_draft';
  const summary = delivery.summary && <ResourceLinksDisabled><ModelResponse text={delivery.summary} /></ResourceLinksDisabled>;
  const bindings = presales ? [
    ['资料修订', delivery.source_revision],
    ['资料摘要', delivery.source_digest],
  ].filter((entry): entry is [string, string] => Boolean(entry[1])) : [
    ['独立验收报告', evidence?.report_ref],
    ['冻结候选', evidence?.candidate_id],
    ['补丁摘要', evidence?.patch_digest],
    ['验收任务运行', evidence?.run_id],
    ['快照摘要', evidence?.snapshot_digest],
    ['报告摘要', evidence?.report_digest],
    ['交付资料摘要', delivery.source_digest],
    ['验收器摘要', evidence?.verifier_digest],
  ].filter((entry): entry is [string, string] => Boolean(entry[1]));
  const decided = review?.status === 'accepted' || review?.status === 'returned';
  const sources = (
    <>
      {!presales && <h4>实际证据</h4>}
      {!evidence?.report_ref && !review?.criteria?.some(item => item.evidence) && !delivery.evidence?.length
        ? <p>当前版本尚未提供可核对的证据。</p> : null}
      {evidence?.verdict ? <p>独立验收结论：{evidence.verdict === 'verified' ? '通过' : evidence.verdict}</p> : null}
      {bindings.length ? (
        <details className="delivery-review-source"><summary>交付来源与版本绑定</summary>
          <dl className="delivery-review-bindings">
            {bindings.map(([label, value]) => <div key={label}><dt>{label}</dt><dd><code>{value}</code></dd></div>)}
          </dl>
        </details>
      ) : null}
      {review?.criteria?.length ? (
        <>
          <strong>必验项与独立证据</strong>
          <ul>
            {review.criteria.map(item => {
              const status = item.status === 'passed' ? '通过' : item.status === 'failed' ? '失败' :
                item.status === 'missing' ? '未验' : '状态未知';
              return (
                <li key={item.id}>
                  <strong>{item.label} · {status}</strong>
                  <div>核验范围：{item.scope}</div>
                  <div>{item.verifier_ref
                    ? `登记验收器 ${item.verifier_ref}。当前记录未展开具体核验步骤。`
                    : '尚未记录核验方法或验收器。'}</div>
                  {item.reason ? <div>{item.reason}</div> : null}
                  {item.evidence ? (
                    <details className="delivery-review-source">
                      <summary>核验回执与版本绑定</summary>
                      <dl className="delivery-review-bindings">
                      {([
                        ['验收回执', item.evidence.receipt_ref],
                        ['回执摘要', item.evidence.receipt_digest],
                        ['独立报告', item.evidence.report_ref],
                        ['报告摘要', item.evidence.report_digest],
                        ['冻结候选', item.evidence.candidate_id],
                      ] as const).map(([label, value]) => value ?
                        <div key={label}><dt>{label}</dt><dd><code>{value}</code></dd></div> : null)}
                      </dl>
                    </details>
                  ) : <div>当前版本没有对应证据。</div>}
                </li>
              );
            })}
          </ul>
        </>
      ) : null}
      {delivery.evidence?.length ? (
        <ul>
          {delivery.evidence.map((item, index) => (
            <li key={index}>
              {item.source} · {item.verified ? '已核实' : '待核对'}
              {item.snippet || item.ref_id ? <div>{item.snippet || item.ref_id}</div> : null}
              {item.note ? <div>{item.note}</div> : null}
            </li>
          ))}
        </ul>
      ) : null}
      {delivery.pending_checks?.length || delivery.conflicts?.length || review?.limitations?.length ? (
        <>
          <p>验收范围与缺项</p>
          <ul>{[...(review?.limitations ?? []), ...(delivery.pending_checks ?? []), ...(delivery.conflicts ?? [])]
            .map((item, index) => <li key={index}>{item}</li>)}</ul>
        </>
      ) : null}
    </>
  );
  return (
    <>
      {!presales && summary}
      {presales && delivery.draft ? <div><strong>对客草稿</strong><pre className="delivery-review-report">{delivery.draft}</pre></div> : null}
      {presales ? (
        <>
          {summary && <details key={review?.status} className="delivery-review-source"><summary>生成时摘要</summary>{summary}</details>}
          <details className="delivery-review-source" key={delivery.id}>
            <summary>内部查证依据（{delivery.evidence?.length ?? 0} 条）与核对事项</summary>
            {sources}
          </details>
          {!decided && Boolean(delivery.conflicts?.length) &&
            <p role="alert">有 {delivery.conflicts?.length} 项资料冲突，请展开查证依据核对。</p>}
          <p>{decided ? '已记录客服决定，未发送消息、锁库存或交易。' :
            '请人工核对尺码、库存与报价。仅记录客服决定，不发送、不锁库存、不交易。'}</p>
        </>
      ) : sources}
      {review?.status === 'blocked' && review.reason ? <p>{review.reason}</p> : null}
    </>
  );
}

function ReviewRecord({ delivery }: { delivery: BoardDelivery }) {
  const review = delivery.review;
  if (review?.status !== 'accepted' && review?.status !== 'returned') return null;
  const checked = review.checked_criteria ?? [];
  const reviewedAt = delivery.kind === 'presales_draft' && review.reviewed_at && Number.isFinite(Date.parse(review.reviewed_at))
    ? new Date(review.reviewed_at).toLocaleString('zh-CN') : review.reviewed_at;
  return (
    <>
      <p role="status"><strong>{delivery.kind === 'presales_draft' && review.status === 'accepted' ? '客服已采纳草稿' : deliveryReviewLabel(review.status)}</strong></p>
      {review.reviewed_at ? <p>决定时间 <time dateTime={review.reviewed_at}>{reviewedAt}</time></p> : null}
      {review.reason ? <p>{review.reason}</p> : null}
      {review.acceptance?.length ? (
        <ul>{review.acceptance.map((item, index) => <li key={index}>{checked.includes(index) ? '已核对：' : '未核对：'}{item}</li>)}</ul>
      ) : checked.length ? <p>已记录 {checked.length} 项人工核对。</p> : null}
    </>
  );
}

function ReviewForm({ goal, delivery, context, draftKey, checking, setNotice, markCompeting, refreshEvidence }: {
  goal: BoardGoal;
  delivery: BoardDelivery;
  context: ReviewContext;
  draftKey: string;
  checking: boolean;
  setNotice: (value: string) => void;
  markCompeting: () => void;
  refreshEvidence: () => void;
}) {
  const review = delivery.review!;
  const presales = delivery.kind === 'presales_draft';
  const acceptLabel = presales ? '采纳草稿' : '接受交付';
  const returnLabel = presales ? '退回草稿' : '退回交付';
  const criteria = goal.acceptance ?? [];
  const reasonId = useId();
  const drafts = getDrafts(context.client);
  const [draft, setDraft] = useState<ReviewDraft>(() => drafts.get(draftKey) ?? { checked: [], reason: '' });
  const [confirmation, setConfirmation] = useState<ReviewCommand | null>(null);
  const [busy, setBusy] = useState(false);
  const [stale, setStale] = useState(false);
  const busyRef = useRef(false);
  const reasonLimit = 4096;
  const reasonTooLong = new TextEncoder().encode(draft.reason.trim()).length > reasonLimit;
  const canApply = !checking && !stale && context.canApply && Boolean(review.review_digest);
  const canAccept = canApply && review.can_accept && draft.checked.length === criteria.length;
  const canReturn = canApply && review.can_return && Boolean(draft.reason.trim()) && !reasonTooLong;
  const updateDraft = (next: ReviewDraft) => {
    drafts.set(draftKey, next);
    setDraft(next);
  };

  const prepare = (action: ReviewAction) => {
    if (busyRef.current || draft.command || !(action === 'accept_delivery' ? canAccept : canReturn)) return;
    setConfirmation({
      action, command_id: nextCommandId('review-delivery'), goal_id: goal.id,
      expected_revision: goal.revision, delivery_id: delivery.id, delivery_version: delivery.version,
      review_digest: review.review_digest!, checked_criteria: [...draft.checked].sort((a, b) => a - b),
      ...(action === 'return_delivery' ? { reason: draft.reason.trim() } : {}),
    });
  };

  async function checkDecision() {
    const out = await context.client.getBoard({ include_closed: true }, AbortSignal.timeout(12000));
    if (!matchesScope(context, out)) throw new Error('复核回执来自不同项目或后台实例。');
    const updatedGoal = out.goals.find(item => item.id === goal.id);
    const updated = updatedGoal?.deliveries?.find(item => sameDelivery(delivery, item));
    if (!updatedGoal || !updated || updatedGoal.revision < goal.revision) return 'unknown';
    context.onBoardUpdate(out);
    if (updated.review?.status === 'accepted' || updated.review?.status === 'returned') return updated.review.status;
    const current = currentReviewDelivery(updatedGoal);
    if (updatedGoal.revision !== goal.revision || !current || !sameDelivery(delivery, current) ||
      updated.review?.review_digest !== review.review_digest) return 'changed';
    return 'unchanged';
  }

  async function resolve(write?: ReviewCommand) {
    if (busyRef.current || context.client.getSessionMeta()?.instance_id !== context.instanceId) return;
    busyRef.current = true;
    setBusy(true);
    setConfirmation(null);
    setNotice(write ? '正在提交复核决定…' : '正在核对复核回执…');
    const awaiting = write ? { ...draft, command: write } : draft;
    let rejection = '';
    if (write) updateDraft(awaiting);
    try {
      if (write) {
        try {
          const out = await context.client.applyBoard({
            ...write, expected_backend_instance_id: context.instanceId,
          }, AbortSignal.timeout(12000));
          const result = out.goals?.find(item => item.id === goal.id);
          const recorded = result?.deliveries?.find(item => sameDelivery(delivery, item));
          const expectedStatus = write.action === 'accept_delivery' ? 'accepted' : 'returned';
          if (matchesScope(context, out) && out.receipt?.command_id === write.command_id &&
            out.receipt.operation === 'review_delivery' && out.receipt.target_id === goal.id &&
            out.receipt.result_id === delivery.id && recorded?.review?.status === expectedStatus) {
            drafts.delete(draftKey);
            context.onBoardUpdate(out);
            setNotice('');
            return;
          }
        } catch (err) {
          if (!isUncertainCommandError(err)) rejection = formatProblemNotice(err, '后台拒绝了复核决定。');
        }
      }
      const result = await checkDecision();
      if (result === 'accepted' || result === 'returned') {
        drafts.delete(draftKey);
        const intended = write ?? awaiting.command;
        const competing = intended && result !== (intended.action === 'accept_delivery' ? 'accepted' : 'returned');
        if (competing) markCompeting();
        setNotice('');
      } else if (result === 'changed') {
        drafts.delete(draftKey);
        setDraft({ checked: [], reason: '' });
        setStale(true);
        setNotice('交付或目标修订已变化，请重新核对和确认。');
      } else if (rejection) {
        updateDraft({ checked: draft.checked, reason: draft.reason });
        setNotice(rejection);
        refreshEvidence();
      } else if (result === 'unchanged' && awaiting.command) {
        setNotice('尚未查到复核决定。你可以重试同一决定。');
      } else {
        setNotice('暂时无法确认复核决定，请再次核对回执。');
      }
    } catch (err) {
      setNotice(rejection || formatProblemNotice(err, '暂时无法确认复核决定，请再次核对回执。'));
    } finally {
      busyRef.current = false;
      setBusy(false);
    }
  }

  const isAccept = confirmation?.action === 'accept_delivery';
  const canConfirm = isAccept ? canAccept : canReturn;
  return (
    <>
      {(!presales || criteria.length > 0) && <fieldset disabled={busy || stale || Boolean(draft.command)} className="delivery-review-checks">
        <legend>逐项核对目标验收条件</legend>
        {criteria.length ? criteria.map((criterion, index) => (
          <label key={index}>
            <input name="checked_criteria" type="checkbox" checked={draft.checked.includes(index)}
              onChange={event => updateDraft({ ...draft, checked: event.target.checked
                ? [...draft.checked, index] : draft.checked.filter(item => item !== index) })} />
            <span>{criterion}</span>
          </label>
        )) : <p>原目标未列出分项验收条件。</p>}
      </fieldset>}
      {(review.can_return || draft.reason) ? (
        <div className="delivery-review-reason">
          <label htmlFor={reasonId}>退回原因</label>
          <textarea id={reasonId} name="reason" rows={2} value={draft.reason}
            aria-invalid={reasonTooLong || undefined} aria-describedby={reasonTooLong ? reasonId + '-length' : undefined}
            disabled={busy || stale || Boolean(draft.command) || !context.canApply || !review.can_return}
            onChange={event => updateDraft({ ...draft, reason: event.target.value })} />
          {reasonTooLong ? <p id={reasonId + '-length'}>退回原因最多 {reasonLimit} 字节，请缩短后提交。</p> : null}
        </div>
      ) : null}
      {!context.canApply ? <p>当前会话可查看复核记录。提交决定需要看板写入能力。</p> : null}
      <div className="delivery-review-actions">
        {draft.command ? (
          <>
            <button type="button" className="btn btn-sm" disabled={busy} onClick={() => void resolve()}>核对复核回执</button>
            <button type="button" className="btn btn-sm" disabled={busy || !canApply}
              onClick={() => { if (draft.command) void resolve(draft.command); }}>重试同一决定</button>
          </>
        ) : (
          <>
            <button type="button" className="btn btn-sm" disabled={busy || !canAccept} onClick={() => prepare('accept_delivery')}>{acceptLabel}</button>
            <button type="button" className="btn btn-sm" disabled={busy || !canReturn} onClick={() => prepare('return_delivery')}>{returnLabel}</button>
          </>
        )}
      </div>
      <NativeDialog open={confirmation !== null} title={`确认${isAccept ? acceptLabel : returnLabel}`}
        closeLabel="取消" onClose={() => setConfirmation(null)}
        footer={<button type="button" className="btn btn-primary" disabled={!canConfirm || busy}
          onClick={() => { if (confirmation && canConfirm) void resolve(confirmation); }}>
          {isAccept ? (presales ? '确认采纳' : '确认接受') : '确认退回'}
        </button>}>
        <p>项目 <strong>{context.projectLabel}</strong> · 目标 <strong>{goal.title}</strong></p>
        <p>交付 <code>{delivery.id}</code> · 版本 {delivery.version}</p>
        {isAccept ? (
          <p>{presales ? '采纳后，目标标记为已完成。此次确认仅记录客服决定，不对客发送。' : '接受后，目标会标记为已完成。确认只记录本次交付的用户决定。'}</p>
        ) : (
          <><p>退回后，目标保持进行中，原证据保留。</p><p>{confirmation?.reason}</p></>
        )}
      </NativeDialog>
    </>
  );
}

export function DeliveryReviewPanel({ goal, taskId, context, objectiveShown = false }: {
  goal: BoardGoal;
  taskId?: string | null;
  objectiveShown?: boolean;
  context: ReviewContext;
}) {
  const titleId = useId();
  const [notice, setNotice] = useState('');
  const [confirmed, setConfirmed] = useState<{ key: string; delivery?: BoardDelivery; notice: string }>();
  const [refreshCount, refresh] = useState(0);
  const refreshEvidence = () => {
    setConfirmed(undefined);
    refresh(count => count + 1);
  };
  const current = currentReviewDelivery(goal);
  const presales = current?.kind === 'presales_draft';
  const selected = current && (presales || !taskId || current.task_id === taskId) ? current : undefined;
  const feedback = getDecisionFeedback(context, goal.id, selected);
  const competingDecision = useSyncExternalStore(feedback.subscribe, feedback.getSnapshot);
  const draftKey = JSON.stringify([context.instanceId, context.workspaceId, goal.id, goal.revision,
    selected?.task_id, selected?.id, selected?.version, selected?.review?.review_digest]);
  const pending = selected?.review?.status === 'pending' || selected?.review?.status === 'blocked';
  const { client, instanceId, workspaceId } = context;
  const goalId = goal.id;
  const revision = goal.revision;
  const deliveryId = selected?.id;
  const deliveryVersion = selected?.version;
  const deliveryTaskId = selected?.task_id;
  const reviewDigest = selected?.review?.review_digest;
  const scoped = confirmed?.key === draftKey ? confirmed : undefined;
  const needsCheck = pending && !scoped?.delivery;
  useEffect(() => {
    if (!pending) return;
    const controller = new AbortController();
    const signal = AbortSignal.any([controller.signal, AbortSignal.timeout(12000)]);
    void client.getBoard({ goal_id: goalId, include_closed: true }, signal).then(out => {
      if (controller.signal.aborted) return;
      const updatedGoal = out.goals.find(item => item.id === goalId);
      const updated = updatedGoal?.deliveries?.find(item =>
        item.id === deliveryId && item.version === deliveryVersion && item.task_id === deliveryTaskId);
      const sameScope = out.instance_id === instanceId && client.getSessionMeta()?.instance_id === instanceId &&
        (!workspaceId || out.workspace?.workspace_id === workspaceId);
      if (!sameScope || !updated?.review || !updatedGoal || updatedGoal.revision < revision) {
        setConfirmed({ key: draftKey, notice: '无法核对当前版本，请刷新复核依据。' });
      } else if ((updatedGoal.revision !== revision || (updated.review.review_digest !== reviewDigest && !(presales && !reviewDigest))) &&
        updated.review.status !== 'accepted' && updated.review.status !== 'returned') {
        setConfirmed({ key: draftKey, notice: '目标已更新，请刷新看板后重新核对。' });
      } else {
        setConfirmed({ key: draftKey, delivery: updated, notice: '' });
      }
    }).catch(err => {
      if (!controller.signal.aborted) {
        setConfirmed({ key: draftKey, notice: formatProblemNotice(err, '无法核对当前版本，请刷新复核依据。') });
      }
    });
    return () => controller.abort();
  }, [client, instanceId, workspaceId, goalId, draftKey, revision, deliveryId, deliveryVersion,
    deliveryTaskId, reviewDigest, pending, presales, refreshCount]);
  const delivery = selected?.review?.status === 'blocked' && (!presales || Boolean(reviewDigest)) && scoped?.delivery?.review?.status === 'pending'
    ? selected : scoped?.delivery ?? selected;
  const history = (goal.deliveries ?? []).filter(item => item.kind === (presales ? 'presales_draft' : 'coding_patch') &&
    (!delivery || !sameDelivery(delivery, item)) &&
    (item.review?.status === 'accepted' || item.review?.status === 'returned'));
  if (!delivery && !history.length) return null;
  const status = delivery?.review?.status;
  const withdrawn = isPresalesDeliveryWithdrawn(delivery, goal.presales_check);
  return (
    <section className="delivery-review agt-panel" aria-labelledby={titleId}>
      <h3 id={titleId}>{presales ? '客服草稿复核' : '交付复核'}</h3>
      {delivery ? (
        <>
          {presales ? <strong>当前草稿 v{delivery.version} · {context.projectLabel}</strong> :
            <p>{context.projectLabel} · {goal.title} · 目标修订 {goal.revision} · 交付 {delivery.id} · 版本 {delivery.version}</p>}
          {!objectiveShown && <p><strong>当前目标</strong> <ResourceText text={goal.objective || '尚未记录目标正文。'} /></p>}
          {status === 'accepted' || status === 'returned' ? <ReviewRecord delivery={delivery} /> : (
            <p><strong>{deliveryReviewLabel(status)}</strong></p>
          )}
          {goal.constraints?.length ? (
            <><p>目标约束</p><ul>{goal.constraints.map((item, index) => <li key={index}>{item}</li>)}</ul></>
          ) : null}
          {(status !== 'accepted' && status !== 'returned' && !delivery.review?.criteria?.length && goal.required_checks?.length) ? (
            <ul aria-label="必验项">
              {goal.required_checks.map(item => <li key={item.id}>
                {item.label} · 状态未知 · 范围：{item.scope}
                <div>{item.verifier_ref ? `登记验收器 ${item.verifier_ref}，尚无独立回执。` : '尚未记录核验方法或验收器。'}</div>
              </li>)}
            </ul>
          ) : null}
          {!presales && !delivery.review?.criteria?.length && !goal.required_checks?.length
            ? <p><strong>如何核验</strong> 当前复核未列出分项核验方法。</p> : null}
          {withdrawn ? <p role="status">此版本已撤回，不能再沿用原草稿和逐款依据。</p>
            : (!presales || !needsCheck) ? <ReviewEvidence delivery={delivery} /> : null}
          {context.canReadReport ? <IndependentReport client={client} delivery={delivery} refreshEvidence={refreshEvidence}
            key={JSON.stringify([draftKey, delivery.review?.review_digest, delivery.review?.evidence])} /> : null}
          {needsCheck ? (
            <>
              <p role="status">{scoped?.notice || '正在核对冻结交付…'}</p>
              {scoped?.notice ? (
                <button type="button" className="btn btn-sm" onClick={refreshEvidence}>刷新复核依据</button>
              ) : null}
            </>
          ) : null}
          {status === 'pending' || status === 'blocked' ? (
            <ReviewForm key={draftKey} draftKey={draftKey} goal={goal} delivery={delivery}
              context={context} checking={needsCheck} setNotice={setNotice} markCompeting={feedback.markCompeting} refreshEvidence={refreshEvidence} />
          ) : !status ? <p>当前后台未提供用户复核结果。</p> : null}
        </>
      ) : null}
      {history.map(item => (
        <details key={`${item.id}:${item.version}`}>
          <summary>{deliveryReviewLabel(item.review?.status)} · 交付 {item.id} · 版本 {item.version}</summary>
          <ReviewRecord delivery={item} />
          {isPresalesDeliveryWithdrawn(item, goal.presales_check)
            ? <p>此版本已撤回，旧正文和逐款依据已隐藏。</p>
            : <ReviewEvidence delivery={item} />}
        </details>
      ))}
      <div role="status">{competingDecision ? '此版本已有另一项决定，请查看已记录的结果。' : notice}</div>
    </section>
  );
}
