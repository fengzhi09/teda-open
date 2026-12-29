import { useEffect, useLayoutEffect, useRef, useState, type RefObject } from 'react';
import type { TedaWebClient } from '../api/client';
import type { GoalCoverageOut, GoalMaintenanceOut, WebSessionOut } from '../api/types';
import { NativeDialog } from '../components/NativeDialog';
import { ModelResponse } from '../modelResponse/ModelResponse';
import { ResourceLinksDisabled } from '../resources/ResourceProvider';
import { formatGoalAssertion } from './assertionDisplay';
import { activeMaintenanceProof, ensureGoalMaintenance, maintenanceSnapshot } from './goalMaintenance';
import {
  checkReviewedGoal, continueReviewedStart, goalDisplayTitle, launchReviewedGoal, pendingReviewedStart, recoverReviewedStart,
  reviewAllowsCodeChangeConfirm, type PlanCheck, type ReviewSource,
} from './reviewedGoal';
import type { GoalsStartOut, ReviewedGoalReviewOut } from './types';
import './reviewedGoal.css';

type ReviewedContinuation = {
  client: object;
  scopeKey: string;
  sourceKey: string;
  workspaceId: string;
  goalId: string;
  commandId: string;
  pending: unknown;
};

type ReviewPhase =
  | PlanCheck
  | { kind: 'loading' }
  | { kind: 'starting'; message: string; displayed?: Extract<PlanCheck, { kind: 'ready' }>['plan'] }
  | { kind: 'uncertain'; reason: string; canContinue?: boolean; continuation?: ReviewedContinuation };

interface Props {
  client: TedaWebClient;
  source: ReviewSource | null;
  open: boolean;
  scopeKey: string;
  canTransition: boolean;
  canApprove: boolean;
  onClose: () => void;
  onDiscuss: () => void;
  canRegisterMaintenance: boolean;
  onOpenMaintenance: (draft: GoalMaintenanceOut) => void;
  onOpenPresales: (coverage: GoalCoverageOut) => void;
  onTransition: (session: WebSessionOut) => void;
  onStarted: (receipt: GoalsStartOut) => void;
  recoveredReceipt?: GoalsStartOut | null;
  fallbackFocusRef: RefObject<HTMLElement | null>;
}

function TextList({ items }: { items: string[] }) {
  return <ul>{items.map((item, index) => <li key={index}>{item}</li>)}</ul>;
}

function formatDuration(seconds: number) {
  if (seconds % 3600 === 0) return `${seconds / 3600} 小时`;
  if (seconds % 60 === 0) return `${seconds / 60} 分钟`;
  return `${seconds} 秒`;
}

function firstProposalParagraph(reply: string) {
  const paragraph = reply.split(/\n\s*\n/).map(block =>
    block.split('\n').filter(line => !/^#{1,6}\s/.test(line.trim())).join('\n').trim(),
  ).find(Boolean) || reply;
  const characters = Array.from(paragraph);
  return characters.length > 170 ? `${characters.slice(0, 170).join('')}…` : paragraph;
}

export function ReviewedGoalDialog({
  client, source, open, scopeKey, canTransition, canApprove, onClose, onDiscuss,
  canRegisterMaintenance, onOpenMaintenance, onOpenPresales, onTransition, onStarted, fallbackFocusRef, recoveredReceipt,
}: Props) {
  const [phase, setPhase] = useState<ReviewPhase>({ kind: 'loading' });
  const [selectedAgent, setSelectedAgent] = useState('');
  const [codeChangeConfirmed, setCodeChangeConfirmed] = useState(false);
  const [userConfirmedSource, setUserConfirmedSource] = useState(false);
  const [registration, setRegistration] = useState<{ pending: boolean; problem?: string; definitive?: boolean }>({ pending: false });
  const check = useRef<AbortController | null>(null);
  const command = useRef<AbortController | null>(null);
  const sourceKey = source ? JSON.stringify([source.workspaceId, source.goal.id, source.goal.revision, source.offer.offer_id, source.offer.retest_selection_id, source.session.instance_id]) : '';
  const sourceRef = useRef(source);
  sourceRef.current = source;

  function verify(snapshot: ReviewSource, agent?: string, confirmed = codeChangeConfirmed) {
    check.current?.abort();
    const ctrl = new AbortController();
    check.current = ctrl;
    if (pendingReviewedStart(client, snapshot.workspaceId, snapshot.goal.id)) {
      setPhase({ kind: 'uncertain', reason: '执行回执暂未确认。请先核对同一命令。' });
      return;
    }
    setRegistration({ pending: false });
    setPhase({ kind: 'loading' });
    void checkReviewedGoal(client, snapshot, ctrl.signal, agent, confirmed).then(
      result => {
        if (ctrl.signal.aborted) return;
        const reviewed = result.kind === 'ready' ? result.plan.preview.review
          : result.kind === 'blocked' ? result.preview?.review : undefined;
        if ((reviewed as ReviewedGoalReviewOut | undefined)?.source_status === 'user_confirmed') setUserConfirmedSource(true);
        setPhase(result);
      },
      error => {
        if (!ctrl.signal.aborted) setPhase({
          kind: 'blocked', reason: error instanceof Error ? error.message : '暂时无法核对执行范围。',
        });
      },
    );
  }

  useEffect(() => {
    if (!open || !sourceRef.current) return;
    setSelectedAgent('');
    setCodeChangeConfirmed(false);
    setUserConfirmedSource(false);
    if (recoveredReceipt) {
      check.current?.abort();
      const entered = enterPendingContinuation(
        recoveredReceipt, sourceRef.current, scopeKey, sourceKey,
      );
      if (entered !== 'ready' && entered !== 'expired') {
        setPhase({ kind: 'blocked', reason: '原执行回执无法确认，当前仅只读。' });
      }
      return () => check.current?.abort();
    }
    verify(sourceRef.current, undefined, false);
    return () => check.current?.abort();
    // 方案和目标按来源版本核对，不能因状态轮询产生新对象而重新加载。
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [client, open, sourceKey, recoveredReceipt]);

  const viewRef = useRef({ open, client, scopeKey, sourceKey });
  viewRef.current = { open, client, scopeKey, sourceKey };

  function enterPendingContinuation(
    receipt: GoalsStartOut,
    requestSource: ReviewSource,
    requestScopeKey: string,
    requestSourceKey: string,
    expectedPending?: NonNullable<ReturnType<typeof pendingReviewedStart>>,
  ): 'ready' | 'expired' | 'pending' | 'conflict' {
    const hasTask = Boolean(receipt.task_id);
    const lookupPending = Boolean(receipt.lookup_pending);
    if (hasTask === lookupPending || hasTask) return 'conflict';
    if (!lookupPending) return 'conflict';
    const currentSource = sourceRef.current;
    const view = viewRef.current;
    const liveMeta = client.getSessionMeta();
    const pending = pendingReviewedStart(client, requestSource.workspaceId, requestSource.goal.id);
    const commandId = receipt.command_id;
    const now = Date.now();
    const pendingExpires = sessionExpiry(pending?.session?.expires_at);
    const metaExpires = sessionExpiry(liveMeta?.expires_at);
    if (!pending || !commandId || pending.args.command_id !== commandId) return 'pending';
    if (expectedPending && pending !== expectedPending) return 'pending';
    if (!currentSource || !view.open || view.client !== client) return 'pending';
    if (view.scopeKey !== requestScopeKey || view.sourceKey !== requestSourceKey) return 'pending';
    if (!liveMeta || pending.session.instance_id !== liveMeta.instance_id ||
        pending.session.csrf !== liveMeta.csrf) return 'pending';
    if (!Number.isFinite(pendingExpires) || pendingExpires <= now ||
        !Number.isFinite(metaExpires) || metaExpires <= now) return 'pending';
    if (receipt.instance_id !== pending.session.instance_id ||
        receipt.command_id !== commandId ||
        receipt.goal_id !== requestSource.goal.id ||
        receipt.workspace?.workspace_id !== requestSource.workspaceId) return 'pending';
    if (pending.args.goal_id !== requestSource.goal.id ||
        pending.args.expected_workspace_id !== requestSource.workspaceId ||
        pending.args.expected_goal_revision !== requestSource.goal.revision) return 'pending';
    const approvalExpires = Date.parse(pending.args.reviewed_plan?.expires_at ?? '');
    if (Number.isFinite(approvalExpires) && approvalExpires <= now) {
      setPhase({
        kind: 'uncertain',
        reason: '原批准已过期，仍可核对原执行回执。',
        canContinue: false,
      });
      return 'expired';
    }
    const proof: ReviewedContinuation = {
      client,
      scopeKey: requestScopeKey,
      sourceKey: requestSourceKey,
      workspaceId: requestSource.workspaceId,
      goalId: requestSource.goal.id,
      commandId,
      pending,
    };
    if (!continuationValid(proof)) return 'pending';
    setPhase({
      kind: 'uncertain',
      reason: '原命令尚无已派发任务。可明确继续原已批准的执行。',
      canContinue: true,
      continuation: proof,
    });
    return 'ready';
  }

  function sessionExpiry(value: unknown): number {
    if (typeof value === 'number') return value < 1e12 ? value * 1000 : value;
    if (typeof value === 'string') {
      const numeric = Number(value);
      if (Number.isFinite(numeric)) return numeric < 1e12 ? numeric * 1000 : numeric;
      return Date.parse(value);
    }
    if (value instanceof Date) return value.getTime();
    return Number.NaN;
  }

  function continuationValid(proof: ReviewedContinuation): boolean {
    const view = viewRef.current;
    const currentSource = sourceRef.current;
    if (!view.open || !currentSource || view.client !== client) return false;
    if (proof.client !== client || currentSource.goal.id !== view.scopeKey) return false;
    if (proof.scopeKey !== view.scopeKey || proof.sourceKey !== view.sourceKey) return false;
    if (proof.workspaceId !== currentSource.workspaceId || proof.goalId !== currentSource.goal.id) return false;
    const pending = pendingReviewedStart(client, currentSource.workspaceId, currentSource.goal.id);
    if (!pending) return false;
    const { session, args } = pending;
    if (!session || !args) return false;
    const proofPending = proof.pending && typeof proof.pending === 'object' ? proof.pending as unknown as typeof pending : null;
    if (!proofPending) return false;
    if (!(pending === proofPending || args === proofPending.args) && args.command_id !== proof.commandId) return false;
    if (args.command_id !== proof.commandId) return false;
    if (args.goal_id !== currentSource.goal.id || args.goal_id !== view.scopeKey) return false;
    if (args.expected_workspace_id !== currentSource.workspaceId) return false;
    const meta = client.getSessionMeta();
    if (!meta) return false;
    if (session.instance_id !== meta.instance_id || session.csrf !== meta.csrf) return false;
    const now = Date.now();
    const expiresAt = sessionExpiry(session.expires_at);
    const metaExpiresAt = sessionExpiry(meta.expires_at);
    if (!Number.isFinite(expiresAt) || expiresAt <= now) return false;
    if (!Number.isFinite(metaExpiresAt) || metaExpiresAt <= now) return false;
    const approvedUntil = Date.parse(args.reviewed_plan?.expires_at ?? '');
    if (!(approvedUntil > Date.now())) return false;
    return true;
  }

  function activeContinuation(): ReviewedContinuation | null {
    if (phase.kind !== 'uncertain' || !phase.continuation) return null;
    return continuationValid(phase.continuation) ? phase.continuation : null;
  }

  useLayoutEffect(() => () => command.current?.abort(), [client, scopeKey, sourceKey, open]);

  function submit(recover = false, continueExec = false) {
    if (!source || command.current) return;
    const lookupOnly = recover && !continueExec;
    if (continueExec) {
      if (!activeContinuation()) {
        bumpContinuationView();
        return;
      }
    } else if (!recover && (phase.kind !== 'ready' || !canApprove)) return;
    const requestSource = source;
    const requestScopeKey = scopeKey;
    const requestSourceKey = sourceKey;
    const requestPending = pendingReviewedStart(client, requestSource.workspaceId, requestSource.goal.id);
    const requestCommandId = requestPending?.args.command_id;
    const requestPendingSession = requestPending?.session;
    const requestMeta = client.getSessionMeta();
    if (lookupOnly) {
      const now = Date.now();
      const pendingExpires = sessionExpiry(requestPendingSession?.expires_at);
      const metaExpires = sessionExpiry(requestMeta?.expires_at);
      const currentSource = sourceRef.current;
      const view = viewRef.current;
      const pendingValid = Boolean(requestPending && requestCommandId && requestPendingSession && requestMeta &&
        requestPending.args.goal_id === requestSource.goal.id &&
        requestPending.args.expected_workspace_id === requestSource.workspaceId &&
        requestPendingSession.instance_id === requestMeta.instance_id &&
        requestPendingSession.csrf === requestMeta.csrf &&
        Number.isFinite(pendingExpires) && pendingExpires > now &&
        Number.isFinite(metaExpires) && metaExpires > now &&
        currentSource && currentSource.goal.id === requestSource.goal.id &&
        currentSource.workspaceId === requestSource.workspaceId &&
        view.open && view.client === client && view.scopeKey === requestScopeKey &&
        view.sourceKey === requestSourceKey);
      if (!pendingValid) {
        setPhase({ kind: 'uncertain', reason: '原执行命令暂不可核对，请只读查看。', canContinue: false });
        return;
      }
    }
    const ctrl = new AbortController();
    command.current = ctrl;
    const displayed = phase.kind === 'ready' ? phase.plan : undefined;
    const report = (message: string) => setPhase({ kind: 'starting', message, displayed });
    report('正在核对原目标和本次授权…');
    const result = continueExec
      ? continueReviewedStart(client, requestSource.workspaceId, requestSource.goal.id, ctrl.signal)
      : recover
        ? recoverReviewedStart(client, requestSource.workspaceId, requestSource.goal.id, ctrl.signal)
        : phase.kind === 'ready'
          ? launchReviewedGoal(client, requestSource, phase.plan, ctrl.signal, onTransition, report)
          : Promise.reject(new Error('请先核对方案。'));
    void result.then(receipt => {
      if (ctrl.signal.aborted) return;
      const hasTask = Boolean(receipt.task_id);
      const lookupPending = Boolean(receipt.lookup_pending);
      if (hasTask === lookupPending) {
        setPhase({ kind: 'uncertain', reason: '原执行回执状态矛盾，暂不能确认。请只读查看。', canContinue: false });
        return;
      }
      if (recover || continueExec) {
        const now = Date.now();
        const liveMeta = client.getSessionMeta();
        const currentSource = sourceRef.current;
        const view = viewRef.current;
        const pendingExpires = sessionExpiry(requestPendingSession?.expires_at);
        const liveExpires = sessionExpiry(liveMeta?.expires_at);
        const responseValid = Boolean(requestPending && requestCommandId && requestPendingSession &&
          receipt.instance_id === requestPendingSession.instance_id &&
          receipt.command_id === requestCommandId &&
          receipt.goal_id === requestSource.goal.id &&
          receipt.workspace?.workspace_id === requestSource.workspaceId &&
          liveMeta && requestPendingSession.instance_id === liveMeta.instance_id &&
          requestPendingSession.csrf === liveMeta.csrf &&
          Number.isFinite(pendingExpires) && pendingExpires > now &&
          Number.isFinite(liveExpires) && liveExpires > now &&
          currentSource && currentSource.goal.id === requestSource.goal.id &&
          currentSource.workspaceId === requestSource.workspaceId &&
          view.open && view.client === client && view.scopeKey === requestScopeKey &&
          view.sourceKey === requestSourceKey);
        if (!responseValid) {
          setPhase({ kind: 'uncertain', reason: '原执行回执无法确认，请只读查看。', canContinue: false });
          return;
        }
      }
      if (lookupPending && !hasTask) {
        const reason = '原命令尚无已派发任务。可明确继续原已批准的执行。';
        if (lookupOnly) {
          const entered = enterPendingContinuation(
            receipt, requestSource, requestScopeKey, requestSourceKey, requestPending,
          );
          if (entered !== 'ready' && entered !== 'expired') {
            setPhase({ kind: 'uncertain', reason, canContinue: false });
          }
          return;
        }
        setPhase({ kind: 'uncertain', reason, canContinue: false });
        return;
      }
      onStarted(receipt);
    }, error => {
      if (ctrl.signal.aborted) return;
      const reason = error instanceof Error ? error.message : '暂时无法核对执行回执。';
      setPhase(pendingReviewedStart(client, source.workspaceId, source.goal.id)
        ? { kind: 'uncertain', reason } : { kind: 'blocked', reason });
    }).finally(() => {
      if (command.current === ctrl) command.current = null;
    });
  }

  const ready = phase.kind === 'ready' ? phase.plan : phase.kind === 'starting' ? phase.displayed : undefined;
  const preview = ready?.preview ?? (phase.kind === 'blocked' ? phase.preview : undefined);
  const review = preview?.review;
  const coverage = review?.coverage;
  const expiresAt = coverage?.status === 'missing' ? coverage.expires_at : review?.expires_at;
  const [expiredAt, setExpiredAt] = useState('');
  useEffect(() => {
    if (!expiresAt) return;
    const delay = Date.parse(expiresAt) - Date.now();
    if (delay > 2_147_483_647) return;
    const timer = window.setTimeout(() => setExpiredAt(expiresAt), Math.max(0, delay));
    return () => window.clearTimeout(timer);
  }, [expiresAt]);
  const [continuationClock, setContinuationClock] = useState(0);
  function bumpContinuationView() {
    setContinuationClock(value => value + 1);
  }
  const reviewedPending = open && source && source.goal.id === scopeKey
    ? pendingReviewedStart(client, source.workspaceId, source.goal.id)
    : undefined;
  const reviewedApprovalExpiresAt = reviewedPending?.args.reviewed_plan?.expires_at;
  const reviewedApprovalExpires = reviewedApprovalExpiresAt ? Date.parse(reviewedApprovalExpiresAt) : Number.NaN;
  useEffect(() => {
    if (phase.kind !== 'uncertain' || !open || !source || source.goal.id !== scopeKey) return;
    if (!Number.isFinite(reviewedApprovalExpires)) return;
    const delay = reviewedApprovalExpires - Date.now();
    if (delay <= 0 || delay > 2_147_483_647) return;
    const timer = window.setTimeout(bumpContinuationView, delay);
    return () => window.clearTimeout(timer);
  }, [phase.kind, reviewedApprovalExpires, open, scopeKey, sourceKey, continuationClock]);
  const expired = Boolean(expiresAt && (expiredAt === expiresAt || Date.parse(expiresAt) <= Date.now()));
  const starting = phase.kind === 'starting' || registration.pending;
  const blocked = phase.kind === 'blocked' ? phase.reason : expired ? '方案核对已过期，请更新后再授权。' : '';
  const reviewedSession = reviewedPending?.session;
  const reviewedMeta = client.getSessionMeta();
  const reviewedSessionExpires = sessionExpiry(reviewedSession?.expires_at);
  const reviewedMetaExpires = sessionExpiry(reviewedMeta?.expires_at);
  const reviewedSessionValid = Boolean(reviewedSession && reviewedMeta
    && reviewedSession.instance_id === reviewedMeta.instance_id
    && reviewedSession.csrf === reviewedMeta.csrf
    && Number.isFinite(reviewedSessionExpires) && reviewedSessionExpires > Date.now()
    && Number.isFinite(reviewedMetaExpires) && reviewedMetaExpires > Date.now());
  const continuationNotice = phase.kind === 'uncertain' && phase.reason.includes('可明确继续') && reviewedSessionValid
    ? !Number.isFinite(reviewedApprovalExpires)
      ? '原批准期限缺失或无效，无法核对；仍可核对原执行回执。'
      : reviewedApprovalExpires <= Date.now()
        ? '原批准已过期，请重新核对方案；仍可核对原执行回执。'
        : ''
    : '';
  const proof = activeMaintenanceProof(coverage);
  const maintenance = source && coverage?.proof && coverage.status === 'missing'
    ? maintenanceSnapshot(client, source, coverage.proof) : undefined;
  const recordedDraft = maintenance?.draft;
  const canRegister = canRegisterMaintenance && canApprove && !expired && proof && !recordedDraft && !registration.definitive;
  const presalesEntry = coverage?.status === 'covered' && coverage.suite_id === 'teda/customer-service' &&
    Boolean(coverage.suite_revision);
  const reviewDraft = preview?.draft ?? source?.offer.draft;
  const steps = review?.steps?.length ? review.steps : undefined;
  const suggestedSteps = source?.offer.steps ?? [];
  const hasScope = Boolean(steps?.length || suggestedSteps.length || review?.target_files?.length);
  const retestSelectionId = source?.offer.retest_selection_id;
  const originalChecks = Boolean(retestSelectionId && review?.retest_selection_id === retestSelectionId && review.assertions?.length);
  const acceptance = retestSelectionId ? preview?.draft.acceptance ?? source?.goal.acceptance ?? []
    : reviewDraft?.acceptance ?? [];
  const assertions = retestSelectionId ? (originalChecks ? review?.assertions ?? [] : [])
    : review?.assertions ?? source?.offer.assertions ?? [];
  const budget = review?.budget_policy;
  const profile = ready?.profile;
  const agent = review?.agent || profile?.agent || ready?.preflight.agent;
  const model = review?.model || profile?.model || ready?.preflight.model;
  const isolation = review?.isolation || ready?.preflight.isolation;
  const reply = source?.adviserReply?.trim() || '';
  const replyExcerpt = reply ? firstProposalParagraph(reply) : '';
  const note = source?.offer.draft.note?.trim();
  const verifications = (steps ?? []).map(step => step.verification.trim());
  const sharedVerification = verifications.length > 1 && verifications.every(item => item === verifications[0])
    ? verifications[0] : '';
  const canLaunch = Boolean(phase.kind === 'ready' && !expired && canApprove && (phase.plan.mode === 'direct' || canTransition));
  const sourceStatus = (preview?.review as ReviewedGoalReviewOut | undefined)?.source_status;
  const showUserConfirmedSource = userConfirmedSource || sourceStatus === 'user_confirmed';
  const canConfirmCodeChange = phase.kind === 'blocked' && canApprove && !codeChangeConfirmed &&
    reviewAllowsCodeChangeConfirm(preview?.review);

  function confirmCodeChange() {
    if (!source || command.current || !canConfirmCodeChange) return;
    setCodeChangeConfirmed(true);
    verify(source, selectedAgent, true);
  }

  function registerMaintenance() {
    if (command.current || !source || !coverage || !canRegister) return;
    const ctrl = new AbortController();
    command.current = ctrl;
    setRegistration({ pending: true });
    void ensureGoalMaintenance(client, source, coverage, ctrl.signal).then(
      () => { if (!ctrl.signal.aborted) setRegistration({ pending: false }); },
      error => {
        if (!ctrl.signal.aborted) setRegistration({
          pending: false,
          problem: error instanceof Error ? error.message : '暂时无法核对维护回执。',
          definitive: !maintenanceSnapshot(client, source, proof ?? ''),
        });
      },
    ).finally(() => {
      if (command.current === ctrl) command.current = null;
    });
  }

  return <NativeDialog open={open} title="核对方案" size="wide" closeDisabled={starting}
    onClose={onClose} fallbackFocusRef={fallbackFocusRef}
    footer={<>
      <button type="button" className="btn" disabled={starting} onClick={onDiscuss}>
        {blocked && !coverage ? '完善方案' : '继续讨论'}
      </button>
      {recordedDraft ? (
        <button type="button" className="btn btn-primary" disabled={!canApprove}
          onClick={() => onOpenMaintenance(recordedDraft)}>打开维护草稿</button>
      ) : canRegister ? (
        <button type="button" className="btn btn-primary" disabled={starting}
          onClick={registerMaintenance}>{maintenance ? '核对原维护登记' : '登记维护并继续'}</button>
      ) : presalesEntry && coverage ? (
        <button type="button" className="btn btn-primary" disabled={!canApprove}
          onClick={() => onOpenPresales(coverage)}>打开售前草稿入口</button>
      ) : phase.kind === 'uncertain' ? (
        <><button type="button" className="btn btn-primary" onClick={() => submit(true)}>核对执行回执</button>
          {activeContinuation() && <button type="button" className="btn btn-primary" onClick={() => submit(false, true)}>继续原已批准的执行</button>}</>
      ) : blocked ? (
        <button type="button" className="btn" onClick={() => source && verify(source, selectedAgent)}>重新核对方案</button>
      ) : (
        <button type="button" className="btn btn-primary" disabled={!canLaunch} onClick={() => submit()}>按方案执行并验证</button>
      )}
    </>}>
    <section className="reviewed-goal" aria-label="本目标的交付方案" data-testid="reviewed-goal-plan">
      {coverage && coverage.status !== 'covered' && <section className="reviewed-scope" aria-label="流程覆盖核对" data-testid="goal-coverage-review">
        <h4>流程覆盖核对</h4>
        <p>{coverage.reason}</p>
        {!recordedDraft && (coverage.status === 'missing' && proof
          ? <p>可登记独立的流程维护草稿。原目标仍可继续咨询，草稿待后续核对和批准。</p>
          : <p>可保留原方案，继续与顾问讨论和核对业务范围。</p>)}
        {coverage.status === 'missing' && expired && !recordedDraft && <p>维护登记核对已过期，请重新核对方案。</p>}
        {registration.problem && <p className="status-banner warn" role="alert">{registration.problem}</p>}
        <div role="status">{registration.pending ? '正在登记流程维护草稿…' : maintenance?.draft
          ? maintenance.draft.created ? '已登记维护草稿，等待核对。可继续讨论原目标。'
            : '已关联既有维护草稿。可继续讨论原目标。' : ''}</div>
      </section>}
      {source && <div>
        <h3>{goalDisplayTitle(source.goal)}</h3>
        {source.goal.objective && source.goal.objective.trim() !== source.goal.title.trim() && <p className="reviewed-objective">{source.goal.objective}</p>}
      </div>}
      {showUserConfirmedSource && <p className="status-banner" role="status">分类来源：用户确认修改本工程代码。</p>}
      {((blocked && (coverage?.status === 'covered' || blocked !== coverage?.reason)) || phase.kind === 'uncertain') &&
        <p className="status-banner warn" role="alert">{blocked || (phase.kind === 'uncertain' ? continuationNotice || phase.reason : '')}</p>}
      {(replyExcerpt || note) && <section aria-label="顾问建议">
        <h4>顾问建议</h4>
        <ResourceLinksDisabled>
          {replyExcerpt && <ModelResponse text={replyExcerpt} />}
          {note && !replyExcerpt.includes(note) && <ModelResponse text={note} />}
          {reply && reply !== replyExcerpt && <details>
            <summary>查看顾问原文</summary>
            <ModelResponse text={reply} />
          </details>}
        </ResourceLinksDisabled>
        {ready && <small>下方的交付、验收和执行范围定义本次授权。</small>}
      </section>}
      {hasScope && <section aria-label="实施与交付">
        <h4>实施与交付</h4>
        {steps ? <ol className="reviewed-steps">{steps.map((step, index) =>
          <li key={step.id}>
            <strong>{step.summary}</strong>
            {!sharedVerification && verifications[index] && verifications.indexOf(verifications[index]) === index &&
              <span>{verifications[index]}</span>}
          </li>)}</ol> : <TextList items={suggestedSteps} />}
        {Boolean(review?.target_files?.length) && <div className="reviewed-files" aria-label="计划交付文件">
          {review?.target_files?.map(path => <code key={path}>{path}</code>)}
        </div>}
      </section>}
      {review?.artifact_platforms_set && <section aria-label="平台实物与缺项">
        <h4>平台实物</h4>
        {!review.artifact_platforms?.length
          ? <p>本次仅交付源码，未承诺 Android 或网页平台实物；原生导出不会为本次运行开启。</p>
          : <ul>
            {review.artifact_platforms.map(platform => {
              const item = review.artifacts?.find(a => a.platform === platform);
              return <li key={platform}>
                <strong>{item?.label ?? platform}</strong>
                {item && <span>{item.status === 'ready_to_build' ? '可安排独立构建（冻结后）'
                  : item.status === 'pending_freeze' ? '拟写配置，待冻结核对' : '当前缺项'}</span>}
                {item?.detail && <p>{item.detail}</p>}
                {item?.responsibility && <small>{item.responsibility}</small>}
              </li>;
            })}
          </ul>}
      </section>}
      {(acceptance.length > 0 || assertions.length > 0 || ready || retestSelectionId) && <section aria-label="怎样验收">
        <h4>{retestSelectionId ? '沿用原验收条件' : '怎样验收'}</h4>
        {retestSelectionId ? <p>{originalChecks ? '本次复测使用原运行中你批准的独立检查。'
          : blocked ? '当前无法确认原运行的独立检查。' : '正在核对原运行中你批准的独立检查。'}</p> : null}
        {acceptance.length > 0 && <TextList items={acceptance} />}
        {sharedVerification
          ? <p>{sharedVerification}</p>
          : ready && <p>可登记的检查由独立验收器在隔离副本中执行。</p>}
        {originalChecks ? <TextList items={assertions.map(formatGoalAssertion)} /> :
          assertions.length > 0 && <details>
          <summary>{ready ? '查看自动检查' : '查看建议的检查'}</summary>
          <TextList items={assertions.map(formatGoalAssertion)} />
        </details>}
      </section>}
      {ready && <section className="reviewed-scope" aria-label="本次执行授权">
        <h4>本次执行授权</h4>
        <dl>
          <div><dt>执行档位</dt><dd>{[agent, model].filter(Boolean).join(' · ')}</dd></div>
          <div><dt>隔离方式</dt><dd>{isolation}</dd></div>
          <div><dt>执行费用</dt><dd>{budget?.cost_enabled && budget.cost_limit_micros
            ? `预算上限 ${(budget.cost_limit_micros / 1_000_000).toLocaleString()} ${budget.currency ?? ''}`
            : '按已配置的模型及预算规则执行，费用以实际用量为准。'}</dd></div>
          {Boolean(review?.deadline_seconds) && <div><dt>执行期限</dt><dd>{formatDuration(review?.deadline_seconds ?? 0)}</dd></div>}
          {budget?.deadline && <div><dt>预算截止</dt><dd><time dateTime={budget.deadline}>
            {new Date(budget.deadline).toLocaleString('zh-CN')}
          </time></dd></div>}
          {Boolean(review?.run_authorization_seconds) && <div>
            <dt>授权最长时长</dt><dd>{formatDuration(review?.run_authorization_seconds ?? 0)}</dd>
          </div>}
        </dl>
        <p>授权范围限当前工程的隔离执行和独立验收。交付后由你体验、退回或签收。写回宿主、对外发送、合并和发布需分别操作。</p>
        {ready.mode === 'prepare' && ready.preflight.persistence_scope && <p>{ready.preflight.persistence_scope}</p>}
        {ready.mode !== 'direct' && !canTransition && <p>当前入口无法连接执行服务。请从工程看板打开目标。</p>}
      </section>}
      {(review?.summary || Boolean(reviewDraft?.constraints?.length)) && <details>
        <summary>查看完整执行约定</summary>
        {review?.summary ? <ResourceLinksDisabled><ModelResponse text={review.summary} /></ResourceLinksDisabled>
          : <TextList items={reviewDraft?.constraints ?? []} />}
      </details>}
      {canConfirmCodeChange && <section className="reviewed-scope" aria-label="确认修改本工程代码">
        <h4>确认修改本工程代码</h4>
        <p>原顾问提议的分类还不足以直接匹配适用流程。确认后只会按原提议重新核对只读预览和独立验收范围，不会准备执行服务或派发任务；此确认独立于最终批准执行，你仍需在核对完成后单独批准。</p>
        <button type="button" className="btn" disabled={starting} onClick={confirmCodeChange}>确认修改本工程代码</button>
      </section>}
      {phase.kind === 'choice' && <fieldset className="reviewed-scope">
        <legend>选择本次执行模型</legend>
        {phase.candidates.map(candidate => <label key={candidate.agent}>
          <input type="radio" name="reviewed-execution-agent" checked={selectedAgent === candidate.agent}
            onChange={() => setSelectedAgent(candidate.agent)} />
          {[candidate.agent_label || candidate.agent, candidate.model].filter(Boolean).join(' · ')}
        </label>)}
        <button type="button" className="btn" disabled={!selectedAgent}
          onClick={() => source && verify(source, selectedAgent)}>核对此执行档位</button>
      </fieldset>}
      {phase.kind === 'ready' && !canApprove && <p className="status-banner warn" role="status">
        当前目标或对话有新的状态，请先回到原目标核对。
      </p>}
      <div role="status">{phase.kind === 'loading' ? '正在核对执行范围…' : phase.kind === 'starting' ? phase.message : ''}</div>
    </section>
  </NativeDialog>;
}
