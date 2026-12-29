import { nextCommandId, type TedaWebClient } from '../api/client';
import type {
  BoardGoal, ChatEntry, ChatGoalOffer, ChatOut, GoalReviewOut, GoalsPreviewOut, TaskProfileOut,
  WebManagedCandidate, WebManagedPreflightOut, WebSessionOut,
} from '../api/types';
import { isTaskTerminalStage } from '../t55/pendingUtils';
import { activeAssistantIndex } from '../modelResponse/entries';
import { isDefinitiveGoalStartRejection } from './binding';
import type {
  CanonicalReviewedPreview, GoalReviewOfferRef, GoalsStartArgs, GoalsStartOut,
  ReviewedGoalReviewOut, ReviewedGoalReviewRequest,
} from './types';

export const planningActionLabel = {
  draft: '系统 · 拟定方案',
  repair: '系统 · 补齐可核对的方案',
  retest: '系统 · 拟定复测方案',
} as const;

export function canReviewAfterRun(goal: BoardGoal) {
  const task = goal.current_task;
  return !task || (!task.pending_approval && isTaskTerminalStage(task.stage || task.status));
}

function matchesReviewedGoal(actual: BoardGoal | undefined, original: BoardGoal) {
  return actual && actual.revision === original.revision && actual.spec_revision === original.spec_revision &&
    !actual.pending_question && canReviewAfterRun(actual) &&
    actual.current_task?.task_id === original.current_task?.task_id &&
    actual.current_task?.run_id === original.current_task?.run_id;
}

export function isCurrentGoalOffer(offer: ChatGoalOffer | null | undefined, goal: BoardGoal | null): offer is ChatGoalOffer {
  return Boolean(goal && offer?.source_goal_id === goal.id && offer.source_goal_revision === goal.revision);
}

export function goalDisplayTitle(goal: Pick<BoardGoal, 'title' | 'objective'>) {
  const title = goal.title.trim();
  const objective = goal.objective?.trim();
  // Project creation derives its title from the first 24 Unicode code points.
  const excerpt = objective ? Array.from(objective).slice(0, 24).join('').trim() : '';
  return title && title === excerpt && objective !== title ? `${title}…` : title;
}

export function adviserReplyForOffer(chat: ChatOut | null | undefined, offer: ChatGoalOffer) {
  if (chat?.stage !== 'idle' || chat.last_command_id !== offer.command_id ||
      chat.goal_offer?.offer_id !== offer.offer_id || chat.conversation_ref !== offer.conversation_ref) return undefined;
  const index = activeAssistantIndex(chat.entries);
  return index >= 0 ? chat.entries?.[index].text.trim() : undefined;
}

export interface ReviewSource {
  goal: BoardGoal;
  offer: ChatGoalOffer;
  session: WebSessionOut;
  workspaceId: string;
  adviserReply?: string;
  transcript?: ChatEntry[];
}

type ReadyReview = ReviewedGoalReviewOut & {
  status: 'ready';
  digest: string;
  baseline_digest: string;
  suite_id: string;
  suite_revision: string;
};
type AuthorizedReview = ReadyReview & { authorization: string; expires_at: string };

export type ReadyPlan = {
  preview: GoalsPreviewOut;
  review: AuthorizedReview;
  preflight: WebManagedPreflightOut;
  profile?: TaskProfileOut;
  mode: 'direct' | 'handoff' | 'prepare';
  codeChangeConfirmed: boolean;
};

export function reviewAllowsCodeChangeConfirm(review?: GoalReviewOut | null) {
  return (review as ReviewedGoalReviewOut | null | undefined)?.can_confirm === true;
}

function offerReference(offer: ChatGoalOffer): GoalReviewOfferRef | undefined {
  if (!offer.conversation_ref || !offer.command_id || !offer.offer_id) return undefined;
  return {
    conversation_ref: offer.conversation_ref,
    command_id: offer.command_id,
    offer_id: offer.offer_id,
    ...(offer.agent_ref ? { agent_ref: offer.agent_ref } : {}),
  };
}

export type PlanCheck =
  | { kind: 'ready'; plan: ReadyPlan }
  | { kind: 'choice'; candidates: WebManagedCandidate[] }
  | { kind: 'blocked'; reason: string; preview?: GoalsPreviewOut };

const staleRetest = '无法核对本次复测的原验收条件。请回到原目标核查已选改进点。';

const stalePlan = '目标、工程或可执行范围已变化。请核对当前方案后再继续。';
const expiredPlan = '方案核对已过期，请重新核对。';
const noVerifiedExecution = '当前工程缺少可以核对的执行和独立验收组合。';

function preflightBlocker(preflight: WebManagedPreflightOut) {
  return [preflight.reason, preflight.remediation].filter(Boolean).join(' ') || noVerifiedExecution;
}

function reviewBlocker(review?: GoalReviewOut) {
  if (review?.status === 'blocked' && review.reason) return review.reason;
  return review?.coverage?.status !== 'covered' ? review?.coverage?.reason : undefined;
}

function checkSession(client: TedaWebClient, session: WebSessionOut, signal: AbortSignal) {
  signal.throwIfAborted();
  const actual = client.getSessionMeta();
  if (!actual || actual.instance_id !== session.instance_id || actual.csrf !== session.csrf ||
      !(Date.parse(actual.expires_at) > Date.now())) throw new Error(stalePlan);
}

function readyReview(review?: GoalReviewOut): review is ReadyReview {
  return Boolean(review?.status === 'ready' && (!review.coverage || review.coverage.status === 'covered') && review.digest && review.baseline_digest &&
    review.suite_id && review.suite_revision);
}

function authorizedReview(review?: GoalReviewOut): review is AuthorizedReview {
  return Boolean(readyReview(review) && review.authorization && review.expires_at &&
    Date.parse(review.expires_at) > Date.now());
}

function checkPlanUnchanged(expected: ReadyReview, current?: GoalReviewOut) {
  if (!readyReview(current) || expected.digest !== current.digest ||
      expected.baseline_digest !== current.baseline_digest || expected.suite_id !== current.suite_id ||
      expected.suite_revision !== current.suite_revision) throw new Error(reviewBlocker(current) || stalePlan);
  if (Boolean(expected.artifact_platforms_set) !== Boolean(current.artifact_platforms_set) ||
      JSON.stringify(expected.artifact_platforms ?? null) !== JSON.stringify(current.artifact_platforms ?? null) ||
      JSON.stringify(expected.artifacts ?? []) !== JSON.stringify(current.artifacts ?? [])) throw new Error(stalePlan);
  if (expected.retest_selection_id !== current.retest_selection_id ||
      (expected.retest_selection_id &&
        (JSON.stringify(expected.assertions) !== JSON.stringify(current.assertions) ||
         JSON.stringify(expected.target_files) !== JSON.stringify(current.target_files)))) throw new Error(staleRetest);
}

function matchingProfile(preview: GoalsPreviewOut) {
  return preview.execution?.profiles.find(profile => profile.ref === preview.review?.profile_ref && profile.available);
}

function uniqueStrings(original?: string[], proposed?: string[]) {
  return [...new Set([...(original ?? []), ...(proposed ?? [])])];
}

type PreviewOptions = {
  proof?: string;
  confirmCodeChange?: boolean;
  canonical?: CanonicalReviewedPreview;
  authorization?: string;
};

function readPreview(
  client: TedaWebClient,
  source: ReviewSource,
  session: WebSessionOut,
  signal: AbortSignal,
  options: PreviewOptions = {},
) {
  checkSession(client, session, signal);
  const { goal, offer, workspaceId } = source;
  const retest = offer.retest_selection_id;
  const canonical = options.canonical;
  const ref = canonical ? undefined : offerReference(offer);
  const review: ReviewedGoalReviewRequest = {
    goal_id: goal.id,
    expected_goal_revision: goal.revision,
    expected_workspace_id: workspaceId,
    steps: canonical ? canonical.steps : offer.steps ?? [],
    assertions: canonical ? (retest ? undefined : canonical.assertions) : (retest ? undefined : offer.assertions),
    managed_preflight: options.proof,
    retest_selection_id: retest,
    ...(ref ? { offer_ref: ref } : {}),
    ...(canonical && options.authorization ? { authorization: options.authorization } : {}),
    ...(!canonical && options.confirmCodeChange ? { confirm_code_change: true } : {}),
  };
  return client.previewGoals({
    expected_backend_instance_id: session.instance_id,
    draft: canonical ? canonical.draft : {
      title: goal.title,
      objective: goal.objective ?? '',
      constraints: retest ? goal.constraints : uniqueStrings(goal.constraints, offer.draft.constraints),
      acceptance: retest ? goal.acceptance : uniqueStrings(goal.acceptance, offer.draft.acceptance),
      required_checks: goal.required_checks,
    },
    dimensions: canonical ? canonical.dimensions : offer.dimensions,
    presales: canonical ? undefined : offer.presales,
    review,
  }, signal).then(preview => {
    checkSession(client, session, signal);
    if (preview.instance_id !== session.instance_id || preview.workspace?.workspace_id !== workspaceId) {
      throw new Error(stalePlan);
    }
    if (preview.review?.status === 'ready' && (preview.review.retest_selection_id !== retest ||
        (retest && (!preview.review.assertions?.length || !preview.review.target_files?.length)))) throw new Error(staleRetest);
    return preview;
  });
}

async function readCurrentOffer(client: TedaWebClient, source: ReviewSource, signal: AbortSignal) {
  if (!source.offer.conversation_ref) return;
  const out = await client.getChat(source.offer.conversation_ref, signal, {
    goalId: source.goal.id, supportsDraftQuestion: true,
  });
  checkSession(client, source.session, signal);
  if (out.instance_id !== source.session.instance_id || out.conversation_ref !== source.offer.conversation_ref ||
      out.goal_offer?.offer_id !== source.offer.offer_id || out.goal_offer.command_id !== source.offer.command_id ||
      !isCurrentGoalOffer(out.goal_offer, source.goal) ||
      out.goal_offer.retest_selection_id !== source.offer.retest_selection_id ||
      out.draft_question || out.stage === 'starting' || out.stage === 'responding' || out.budget?.needs_confirmation) {
    throw new Error('顾问方案已有变化。请回到原目标核对最新回复。');
  }
}

export async function checkReviewedGoal(
  client: TedaWebClient,
  source: ReviewSource,
  signal: AbortSignal,
  selectedAgent?: string,
  codeChangeConfirmed = false,
): Promise<PlanCheck> {
  const { session, workspaceId, offer } = source;
  await readCurrentOffer(client, source, signal);
  const preview = await readPreview(client, source, session, signal, { confirmCodeChange: codeChangeConfirmed });
  const review = preview.review;
  if (!readyReview(review)) {
    return { kind: 'blocked', preview, reason: reviewBlocker(review) ||
      '当前方案还不能核对执行范围。可继续和顾问调整方案。' };
  }
  const assertions = review.assertions;
  let preflight = await client.preflightManaged({ assertions }, signal);
  checkSession(client, session, signal);
  if (preflight.workspace_id !== workspaceId) throw new Error(stalePlan);

  if (preflight.running && preflight.instance_id === session.instance_id) {
    if (preflight.ready && authorizedReview(review) && review.config_revision &&
        review.config_revision === preflight.config_revision && matchingProfile(preview)) {
      return { kind: 'ready', plan: { preview, review, preflight, profile: matchingProfile(preview), mode: 'direct',
        codeChangeConfirmed } };
    }
    const reason = !preflight.ready ? preflightBlocker(preflight)
      : review.expires_at && Date.parse(review.expires_at) <= Date.now() ? expiredPlan : noVerifiedExecution;
    return { kind: 'blocked', preview, reason };
  }

  if (!preflight.running && !preflight.ready && preflight.unavailable_kind === 'profile_required') {
    const reported = preflight.candidates ?? [];
    const candidates = reported.filter(candidate => candidate.available);
    if (candidates.length === 0) {
      const reasons = uniqueStrings(reported.flatMap(candidate => candidate.reason?.trim() || []));
      return { kind: 'blocked', preview, reason: [
        '当前工程没有可用的执行档位。', ...reasons, '请管理员核对本机执行环境和模型登记。',
      ].join(' ') };
    }
    const agent = candidates.find(candidate => candidate.agent === (selectedAgent || offer.agent_ref)) ??
      (candidates.length === 1 && !selectedAgent ? candidates[0] : undefined);
    if (!agent) return { kind: 'choice', candidates };
    preflight = await client.preflightManaged({ profile: agent.agent, assertions }, signal);
    checkSession(client, session, signal);
    if (preflight.workspace_id !== workspaceId || preflight.agent !== agent.agent) throw new Error(stalePlan);
  }

  if (!preflight.ready || !preflight.agent || !preflight.model || !preflight.isolation ||
      !preflight.plan_digest || !preflight.review_proof ||
      (preflight.running && (!preflight.instance_id || !preflight.config_revision))) {
    return { kind: 'blocked', preview, reason: preflight.ready ? noVerifiedExecution : preflightBlocker(preflight) };
  }
  const authorized = await readPreview(client, source, session, signal, {
    proof: preflight.review_proof, confirmCodeChange: codeChangeConfirmed,
  });
  checkPlanUnchanged(review, authorized.review);
  if (!authorizedReview(authorized.review)) {
    const expiry = authorized.review?.expires_at;
    const reason = expiry && Date.parse(expiry) <= Date.now() ? expiredPlan : '当前方案的执行授权无法核对。';
    return { kind: 'blocked', preview: authorized, reason };
  }
  return { kind: 'ready', plan: { preview: authorized, review: authorized.review, preflight,
    mode: preflight.running ? 'handoff' : 'prepare', codeChangeConfirmed } };
}

type CommitRequest = { session: WebSessionOut; args: GoalsStartArgs };
const pendingStarts = new WeakMap<TedaWebClient, Map<string, CommitRequest>>();

export function pendingReviewedStart(client: TedaWebClient, workspaceId: string, goalId: string) {
  return pendingStarts.get(client)?.get(JSON.stringify([workspaceId, goalId]));
}

export async function sendReviewedStart(client: TedaWebClient, request: CommitRequest, signal: AbortSignal, lookupOnly = false): Promise<GoalsStartOut> {
  const { session, args } = request;
  checkSession(client, session, signal);
  const key = JSON.stringify([args.expected_workspace_id, args.goal_id]);
  let byGoal = pendingStarts.get(client);
  if (!byGoal) {
    byGoal = new Map();
    pendingStarts.set(client, byGoal);
  }
  const previous = byGoal.get(key);
  if (previous && previous !== request) throw new Error('请先核对原执行命令。');
  byGoal.set(key, request);
  const payload = lookupOnly ? { ...args, lookup_only: true } : args;
  const out = await client.startGoal(payload, signal).catch((problem: unknown) => {
    if (isDefinitiveGoalStartRejection(problem)) byGoal.delete(key);
    throw problem;
  });
  checkSession(client, session, signal);
  if (lookupOnly && out.lookup_pending) {
    if (out.instance_id !== session.instance_id || out.workspace?.workspace_id !== args.expected_workspace_id ||
        out.goal_id !== args.goal_id || out.command_id !== args.command_id ||
        out.suite_id !== args.suite_id || out.suite_revision !== args.suite_revision) {
      throw new Error('执行回执只查未能关联到原命令。');
    }
    return out;
  }
  if (out.instance_id !== session.instance_id || out.workspace?.workspace_id !== args.expected_workspace_id ||
      out.goal_id !== args.goal_id || out.command_id !== args.command_id || out.goal_created ||
      out.suite_id !== args.suite_id || out.suite_revision !== args.suite_revision || !out.task_id) {
    throw new Error('执行回执未能关联到本次授权。请核对原命令。');
  }
  byGoal.delete(key);
  return out;
}

export async function launchReviewedGoal(
  client: TedaWebClient,
  source: ReviewSource,
  plan: ReadyPlan,
  signal: AbortSignal,
  transition: (session: WebSessionOut) => void,
  phase: (message: string) => void,
): Promise<GoalsStartOut> {
  const { goal, workspaceId, offer } = source;
  const { preflight, review } = plan;
  const approvedSteps = review.steps?.map(step => step.summary) ?? offer.steps ?? [];
  const canonicalPreview: CanonicalReviewedPreview = {
    draft: plan.preview.draft,
    dimensions: plan.preview.dimensions,
    steps: approvedSteps,
    assertions: review.assertions,
  };
  let session = source.session;
  checkSession(client, session, signal);
  if (!authorizedReview(review) || !isCurrentGoalOffer(offer, goal)) throw new Error(stalePlan);

  const [, original, before] = await Promise.all([
    readCurrentOffer(client, source, signal),
    client.getBoard({ goal_id: goal.id }, signal),
    readPreview(client, source, session, signal, {
      proof: plan.mode === 'direct' ? undefined : preflight.review_proof,
      confirmCodeChange: plan.codeChangeConfirmed,
    }),
  ]);
  checkSession(client, session, signal);
  const currentGoal = original.goals.find(item => item.id === goal.id);
  if (original.instance_id !== session.instance_id || original.workspace?.workspace_id !== workspaceId ||
      !matchesReviewedGoal(currentGoal, goal)) {
    throw new Error(stalePlan);
  }
  checkPlanUnchanged(review, before.review);
  if (!authorizedReview(review) || !authorizedReview(before.review)) throw new Error('方案已过期，请重新核对。');
  if (JSON.stringify(review.budget_policy) !== JSON.stringify(before.review.budget_policy) ||
      review.deadline_seconds !== before.review.deadline_seconds) throw new Error(stalePlan);
  const commandId = nextCommandId('reviewed-goal');
  let configRevision = preflight.config_revision;
  let instanceId = preflight.instance_id;
  let preparation: string | undefined;

  if (plan.mode === 'prepare') {
    phase('正在为原工程准备执行与独立验收服务…');
    const prepared = await client.prepareManaged({
      profile: preflight.agent!,
      // This flow requests the host default during preflight. Keep that request when
      // preparing; the resolved isolation is checked against the receipt below.
      assertions: review.assertions,
      workspace_id: workspaceId,
      plan_digest: preflight.plan_digest,
    }, signal);
    checkSession(client, session, signal);
    if (!prepared.ready || !prepared.running || !prepared.registered || !prepared.instance_id ||
        !prepared.config_revision || !prepared.review_proof || prepared.workspace_id !== workspaceId ||
        prepared.plan_digest !== preflight.plan_digest || prepared.agent !== preflight.agent ||
        prepared.model !== preflight.model || prepared.isolation !== preflight.isolation ||
        (configRevision && prepared.config_revision !== configRevision)) throw new Error(stalePlan);
    configRevision = prepared.config_revision;
    instanceId = prepared.instance_id;
    preparation = prepared.review_proof;
  }

  if (plan.mode !== 'direct') {
    phase('正在接回同一工程并核对已授权方案…');
    if (!instanceId || !configRevision) throw new Error(stalePlan);
    const handoff = await client.handoffToManaged({
      expectedInstanceId: instanceId,
      expectedConfigRevision: configRevision,
    }, signal);
    const previous = session;
    session = handoff;
    checkSession(client, session, signal);
    if (!handoff.switched || handoff.previous_instance_id !== previous.instance_id || handoff.csrf === previous.csrf ||
        handoff.instance_id !== instanceId || handoff.handoff?.state !== 'active' ||
        handoff.handoff.config_revision !== configRevision || handoff.handoff.workspace_id !== workspaceId) {
      throw new Error(stalePlan);
    }
    transition(session);
  }

  const [capabilities, board, current] = await Promise.all([
    client.getCapabilities(signal),
    client.getBoard({ goal_id: goal.id }, signal),
    readPreview(client, source, session, signal, { canonical: canonicalPreview, authorization: review.authorization }),
  ]);
  checkSession(client, session, signal);
  const actualGoal = board.goals.find(item => item.id === goal.id);
  if (capabilities.instance_id !== session.instance_id || capabilities.workspace?.workspace_id !== workspaceId ||
      capabilities.workspace.config_revision !== configRevision || !capabilities.tasks?.execution_available ||
      !capabilities.functions.includes('ui.goals.start') ||
      capabilities.unavailable?.some(item => item.func_name === 'ui.goals.start') ||
      board.instance_id !== session.instance_id || board.workspace?.workspace_id !== workspaceId ||
      !matchesReviewedGoal(actualGoal, goal)) {
    throw new Error(stalePlan);
  }
  checkPlanUnchanged(review, current.review);
  const liveReview = current.review!;
  const profile = matchingProfile(current);
  if (!profile || !liveReview.workspace_ref || !liveReview.verifier_ref || liveReview.config_revision !== configRevision ||
      (review.agent || preflight.agent) !== (liveReview.agent || profile.agent) ||
      (review.model || preflight.model) !== (liveReview.model || profile.model) ||
      (review.model_ref || preflight.model_ref || profile.model_ref) !== (liveReview.model_ref || profile.model_ref) ||
      (review.isolation || preflight.isolation) !== liveReview.isolation ||
      JSON.stringify(review.budget_policy) !== JSON.stringify(liveReview.budget_policy) ||
      review.deadline_seconds !== liveReview.deadline_seconds ||
      (review.verifier_digest && review.verifier_digest !== liveReview.verifier_digest) ||
      !authorizedReview(review)) throw new Error(stalePlan);

  phase('正在提交执行命令并等待任务回执…');
  return sendReviewedStart(client, {
    session,
    args: {
      command_id: commandId,
      expected_backend_instance_id: session.instance_id,
      expected_workspace_id: workspaceId,
      expected_config_revision: configRevision,
      confirmed: true,
      goal_id: goal.id,
      expected_goal_revision: goal.revision,
      topic_id: goal.topic_id,
      draft: plan.preview.draft,
      dimensions: plan.preview.dimensions,
      suite_id: review.suite_id,
      suite_revision: review.suite_revision,
      assertions: review.assertions,
      profile_ref: profile.ref,
      workspace_ref: liveReview.workspace_ref,
      verifier_ref: liveReview.verifier_ref,
      reviewed_plan: {
        digest: review.digest,
        steps: offer.steps ?? [],
        expires_at: review.expires_at,
        approved: true,
        authorization: review.authorization,
        preparation,
        retest_selection_id: review.retest_selection_id,
      },
    },
  }, signal);
}

export async function recoverReviewedStart(
  client: TedaWebClient, workspaceId: string, goalId: string, signal: AbortSignal,
) {
  const request = pendingReviewedStart(client, workspaceId, goalId);
  if (!request) throw new Error('当前会话没有待核对的执行命令。');
  checkSession(client, request.session, signal);
  const board = await client.getBoard({ goal_id: goalId, include_closed: true }, signal);
  if (board.instance_id !== request.session.instance_id || board.workspace?.workspace_id !== workspaceId ||
      !board.goals.some(goal => goal.id === goalId)) throw new Error(stalePlan);
  return sendReviewedStart(client, request, signal, true);
}

export async function continueReviewedStart(
  client: TedaWebClient, workspaceId: string, goalId: string, signal: AbortSignal,
) {
  const request = pendingReviewedStart(client, workspaceId, goalId);
  if (!request) throw new Error('当前会话没有可继续的原执行命令。');
  checkSession(client, request.session, signal);
  return sendReviewedStart(client, request, signal, false);
}
