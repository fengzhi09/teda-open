import { unified } from 'unified';
import remarkParse from 'remark-parse';
import remarkGfm from 'remark-gfm';
import type { CapabilitiesOut, ChatActivity, ChatOut } from '../api/types';
import type { Thread } from './useSessions';
import { goalDisplayTitle, isCurrentGoalOffer } from '../goalStart/reviewedGoal';
import type { RunItem } from './useRuns';
import { hasUnconfirmedTaskStop, taskStageLabel } from '../t55/pendingUtils';
import { currentCodingDelivery, deliveryReviewLabel } from '../components/deliveryReview';

export type Lane = 'need' | 'working' | 'done';

export interface Card {
  id: string;
  lane: Lane;
  kind: 'thread' | 'workbench' | 'run';
  title: string;
  agent: string;
  summary: string;
  status: string;
  updated: string;
  thread?: Thread;
  run?: RunItem;
  chat?: ChatOut;
  scope?: string;
}

const WORKING_STAGES = new Set([
  'starting',
  'responding',
  'running',
  'queued',
  'executing',
  'freezing',
  'verifying',
  'reconciling',
  'pause_requested',
  'cancel_requested',
]);
const DONE_STAGES = new Set(['idle', 'closed', 'completed', 'succeeded', 'done']);
const NEED_STAGES = new Set(['cancelled', 'canceled', 'failed', 'paused', 'verification_failed', 'waiting_approval']);

function levelOf(value?: string | null): Lane | null {
  const key = (value ?? '').trim().toLowerCase();
  if (!key) return null;
  if (WORKING_STAGES.has(key)) return 'working';
  if (DONE_STAGES.has(key)) return 'done';
  if (NEED_STAGES.has(key)) return 'need';
  return null;
}

function statusLabel(raw: string, lane: Lane): string {
  const key = raw.trim();
  if (!key) return lane === 'need' ? '待处理' : lane === 'done' ? '已完成' : '进行中';
  const value = key.toLowerCase();
  if (value === 'idle') return '本轮结束';
  const known = taskStageLabel(value);
  if (known && known !== value) return known;
  switch (value) {
    case 'starting':
      return '启动中';
    case 'responding':
      return '生成中';
    case 'running':
      return '运行中';
    case 'queued':
      return '排队中';
    case 'executing':
      return '执行中';
    case 'freezing':
      return '冻结中';
    case 'verifying':
      return '校验中';
    case 'reconciling':
      return '对账中';
    case 'pause_requested':
      return '请求暂停';
    case 'cancel_requested':
      return '请求取消';
    case 'closed':
      return '已关闭';
    case 'completed':
      return '已完成';
    case 'succeeded':
      return '已完成';
    case 'done':
      return '已完成';
    case 'cancelled':
    case 'canceled':
      return '已取消';
    case 'failed':
      return '失败';
    case 'paused':
      return '已暂停';
    case 'verification_failed':
      return '校验失败';
    case 'waiting_approval':
      return '待确认';
  }
  return key;
}

function taskStatus(raw: string, lane: Lane): string {
  return statusLabel(raw, lane) || '状态未知';
}

function baseChatState(chat: ChatOut | undefined): { lane: Lane; status: string } | null {
  if (!chat) return null;
  if ((chat.error ?? '').trim()) return { lane: 'need', status: '出错' };
  if (chat.budget?.needs_confirmation) return { lane: 'need', status: '待确认预算' };
  const stage = (chat.stage ?? '').trim();
  const phase = (chat.activity?.phase ?? '').trim();
  if (stage) {
    const lane = levelOf(stage);
    if (lane) return { lane, status: statusLabel(stage, lane) };
  }
  if (phase) {
    const lane = levelOf(phase);
    if (lane) return { lane, status: statusLabel(phase, lane) };
  }
  if (stage || phase) return { lane: 'need', status: '状态未知' };
  return null;
}

function currentRoundEntries(chat: ChatOut | undefined): NonNullable<ChatOut['entries']> {
  const entries = chat?.entries ?? [];
  let start = entries.length;
  while (start > 0 && entries[start - 1].kind !== 'user') start -= 1;
  return entries.slice(start);
}

function threadState(
  thread: Thread,
  chat: ChatOut | undefined,
  planning: boolean,
  awaitingPlanReview: boolean,
): { lane: Lane; status: string } {
  if ((thread.error ?? '').trim()) return { lane: 'need', status: '出错' };
  if (thread.quote?.needs_confirmation) return { lane: 'need', status: '待确认预算' };
  if (thread.uncertain) return { lane: 'need', status: '状态未知' };
  const base = baseChatState(chat);
  if (base?.lane === 'need') return base;
  if (base?.lane === 'working') return base;
  if (thread.busy) return { lane: 'working', status: '运行中' };
  if (thread.draft.trim()) return { lane: 'need', status: '草稿' };
  if (planning && chat?.stage === 'idle') {
    const round = currentRoundEntries(chat);
    if (round.some(entry => entry.kind === 'error' && entry.text.trim())) return { lane: 'need', status: '出错' };
    if (!round.some(entry => entry.kind === 'assistant' && entry.text.trim())) {
      return { lane: 'need', status: '本轮无回复' };
    }
    if (awaitingPlanReview) return { lane: 'need', status: '待确认方案' };
  }
  if (base?.lane === 'done') return base;
  const entries = chat?.entries ?? [];
  if (entries.length > 0) {
    const last = entries[entries.length - 1];
    if (last.kind === 'error') return { lane: 'need', status: '出错' };
    return { lane: 'done', status: '本轮结束' };
  }
  return { lane: 'need', status: '草稿' };
}

function workbenchState(chat: ChatOut): { lane: Lane; status: string } {
  const base = baseChatState(chat);
  if (base) return base;
  const entries = chat.entries ?? [];
  if (entries.length > 0) {
    const last = entries[entries.length - 1];
    if (last.kind === 'error') return { lane: 'need', status: '出错' };
    return { lane: 'done', status: '本轮结束' };
  }
  return { lane: 'need', status: '状态未知' };
}

function runState(item: RunItem): { lane: Lane; status: string } {
  const goal = item.goal;
  const detail = item.detail;
  const task = item.task;
  const ref = goal?.current_task;
  if (hasUnconfirmedTaskStop(detail)) return { lane: 'need', status: '停止未确认' };
  if (goal?.pending_question) return { lane: 'need', status: '待回答' };
  if (ref?.pending_approval) return { lane: 'need', status: '待确认' };
  if (detail?.pending?.length) return { lane: 'need', status: '待确认' };
  if (detail?.failure) return { lane: 'need', status: '失败' };
  if (item.projectGoal && !goal?.runs?.length) return { lane: 'need', status: '目标已创建' };

  const raw =
    detail?.stage ||
    task?.stage ||
    ref?.stage ||
    ref?.status ||
    item.history?.task.stage ||
    goal?.status ||
    goal?.runs?.at(-1)?.status ||
    '';
  const lane = levelOf(raw);
  if (lane === 'done') {
    const delivery = currentCodingDelivery(goal);
    if (delivery) {
      const reviewStatus = delivery.review?.status;
      return {
        lane: reviewStatus === 'accepted' ? 'done' : 'need',
        status: deliveryReviewLabel(reviewStatus),
      };
    }
  }
  if (lane) return { lane, status: taskStatus(raw, lane) };
  return { lane: 'need', status: '状态未知' };
}

function agentLabel(ref: string | undefined, fallback: string, caps: CapabilitiesOut | null): string {
  const key = (ref ?? '').trim();
  if (!key) return fallback;
  const agents = caps?.chat?.agents ?? [];
  const hit = agents.find((agent) => agent.ref === key || agent.label === key);
  return (hit?.label || key).trim();
}

export function latestInstruction(chat: ChatOut | undefined, draft: string): string {
  if (draft.trim()) return draft;
  const entries = chat?.entries ?? [];
  for (let i = entries.length - 1; i >= 0; i -= 1) {
    if (entries[i].kind === 'user' && !entries[i].planning_action) return entries[i].text;
  }
  return '';
}

function chatTitle(chat: ChatOut | undefined, draft: string, fallback = '新会话'): string {
  const first = (chat?.entries ?? []).find((entry) => entry.kind === 'user' && !entry.planning_action && (entry.text ?? '').trim());
  if (first) return (first.text ?? '').trim();
  const text = draft.trim();
  return text || fallback;
}

function activityText(activity: ChatActivity): string {
  const phase = (activity.phase ?? '').trim();
  const lane = levelOf(phase) ?? 'working';
  const head = phase ? statusLabel(phase, lane) : '';
  const tool = [activity.tool_op, activity.tool_target]
    .filter((value): value is string => Boolean(value && value.trim()))
    .map((value) => value.trim())
    .join(' ');
  if (head && tool) return `${head}：${tool}`;
  return head || tool || '';
}

const summaryParser = unified().use(remarkParse).use(remarkGfm);
const SUMMARY_LENGTH = 160;

type SummaryNode = { type: string; value?: string; children?: SummaryNode[] };

function summaryText(node: SummaryNode): string {
  if (node.type === 'text' || node.type === 'inlineCode') return node.value ?? '';
  if (node.type === 'break') return ' ';
  if (['code', 'html', 'image', 'imageReference', 'definition'].includes(node.type)) return '';
  const separator = ['root', 'table', 'tableRow', 'list', 'listItem', 'blockquote'].includes(node.type) ? ' ' : '';
  return (node.children ?? []).map(summaryText).join(separator);
}

function assistantSummary(text: string): string {
  const parsed = summaryParser.parse(text.slice(0, 12000));
  const plain = summaryText(parsed).replace(/\s+/g, ' ').trim();
  if (!plain) return '助手已回复，打开查看详情';
  const characters = Array.from(plain);
  return characters.length > SUMMARY_LENGTH ? characters.slice(0, SUMMARY_LENGTH - 1).join('') + '…' : plain;
}

function chatSummary(chat: ChatOut | undefined, draft: string, error?: string, quote?: Thread['quote']): string {
  const budget = quote?.needs_confirmation ? quote : chat?.budget?.needs_confirmation ? chat.budget : undefined;
  if (budget) {
    const model = (budget.model ?? '').trim();
    return model ? `待确认预算：${model}` : '待确认预算';
  }
  const err = (error ?? '').trim() || (chat?.error ?? '').trim();
  if (err) return err;
  const entries = currentRoundEntries(chat);
  let reply = '';
  let note = '';
  for (let i = entries.length - 1; i >= 0; i -= 1) {
    const entry = entries[i];
    const text = (entry.text ?? '').trim();
    if (!text) continue;
    if (entry.kind === 'error') return text;
    if (entry.kind === 'assistant') reply ||= text;
    else note ||= text;
  }
  if (draft.trim()) return `草稿：${draft.trim()}`;
  return (reply ? assistantSummary(reply) : '') || note || (chat?.activity ? activityText(chat.activity) : '');
}

function runTitle(item: RunItem): string {
  return (item.goal && goalDisplayTitle(item.goal)) || item.detail?.goal?.trim() || item.task?.goal?.trim() ||
    (item.history ? `${item.history.title} · 历史任务` : '任务');
}

function runSummary(item: RunItem): string {
  const goal = item.goal;
  const detail = item.detail;
  const ref = goal?.current_task;
  const question = (goal?.pending_question?.prompt ?? '').trim();
  if (question) return question;
  const purpose = (ref?.pending_approval?.purpose ?? '').trim();
  if (purpose) return `待确认：${purpose}`;
  if (ref?.pending_approval) return '待确认操作';
  if (detail?.pending?.length) return `待确认 ${detail.pending.length} 项`;
  if (hasUnconfirmedTaskStop(detail)) return '核对原任务的停止结果';
  if (detail?.failure) return '任务失败，需要处理';
  const reason = (goal?.status_reason ?? '').trim();
  if (reason) return reason;
  const reconcile = (ref?.reconcile_reason ?? '').trim();
  if (reconcile) return reconcile;
  const brief = (ref?.summary ?? '').trim();
  if (brief) return brief;
  const runs = goal?.runs ?? [];
  for (let i = runs.length - 1; i >= 0; i -= 1) {
    const summary = (runs[i].summary ?? '').trim();
    if (summary) return summary;
  }
  const deliveries = goal?.deliveries ?? [];
  for (let i = deliveries.length - 1; i >= 0; i -= 1) {
    const summary = (deliveries[i].summary ?? '').trim();
    if (summary) return summary;
  }
  const objective = (goal?.objective ?? '').trim();
  return objective === item.goal?.title.trim() ? '' : objective;
}

export function makeCards(
  threads: Thread[],
  runs: RunItem[],
  chats: Record<string, ChatOut>,
  caps: CapabilitiesOut | null,
  projectGoal?: string,
): Card[] {
  const cards: Card[] = [];
  const goal = projectGoal ? runs.find(item => item.goal?.id === projectGoal)?.goal : undefined;
  const awaitingPlanReview = !goal || (goal.status === 'active' &&
    !goal.current_task && !goal.runs?.length && !goal.deliveries?.length);
  const hasPlanningThread = Boolean(projectGoal && threads.some(thread => thread.goalId === projectGoal));

  for (const thread of threads) {
    const chat = thread.chat;
    const planning = Boolean(projectGoal && thread.goalId === projectGoal);
    const state = threadState(thread, chat, planning, awaitingPlanReview);
    cards.push({
      id: 'thread:' + thread.id,
      lane: state.lane,
      kind: 'thread',
      title: planning ? '项目规划' : chatTitle(chat, thread.draft),
      agent: agentLabel(thread.agent, '助手', caps),
      summary: chatSummary(chat, thread.draft, thread.error, thread.quote),
      status: state.status,
      updated: thread.updated,
      thread,
      chat,
    });
  }

  for (const [scope, chat] of Object.entries(chats ?? {})) {
    const readyToReview = chat.stage === 'idle' && runs.some(item => item.goal?.id === scope &&
      !item.goal.current_task && isCurrentGoalOffer(chat.goal_offer, item.goal));
    const state = readyToReview ? { lane: 'need' as const, status: '待核对方案' } : workbenchState(chat);
    cards.push({
      id: 'workbench:' + scope,
      lane: state.lane,
      kind: 'workbench',
      title: readyToReview ? '原目标方案' : chatTitle(chat, ''),
      agent: agentLabel(chat.agent_ref, '工作台', caps),
      summary: chatSummary(chat, ''),
      status: state.status,
      updated: '',
      chat,
      scope,
    });
  }

  for (const item of runs) {
    if (item.projectGoal && awaitingPlanReview && hasPlanningThread && !item.goal?.pending_question) continue;
    const state = runState(item);
    const goal = item.goal;
    const detail = item.detail;
    const task = item.task;
    const ref = goal?.current_task;
    const goalRuns = goal?.runs ?? [];
    const latestRun = goalRuns.length > 0 ? goalRuns[goalRuns.length - 1] : undefined;
    let latestAgent = '';
    for (let i = goalRuns.length - 1; i >= 0; i -= 1) {
      const agent = (goalRuns[i].agent ?? '').trim();
      if (agent) {
        latestAgent = agent;
        break;
      }
    }
    const agentRef =
      (ref?.agent ?? '').trim() ||
      latestAgent ||
      (task?.profile_ref ?? '').trim() ||
      (detail?.profile_ref ?? '').trim();
    const updated =
      detail?.updated_at ||
      task?.updated_at ||
      ref?.updated_at ||
      goal?.updated_at ||
      latestRun?.finished_at ||
      latestRun?.started_at ||
      ref?.linked_at ||
      '';
    cards.push({
      id: 'run:' + item.id,
      lane: state.lane,
      kind: 'run',
      title: runTitle(item),
      agent: agentLabel(agentRef, '任务', caps),
      summary: runSummary(item) || (item.history ? `历史任务 · ${item.id}` : ''),
      status: state.status,
      updated,
      run: item,
    });
  }

  return cards;
}
