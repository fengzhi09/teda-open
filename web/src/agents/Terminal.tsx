import { TimedMessage } from '../components/TimedMessage';
import { BrandLink } from '../components/BrandMark';
import { ResourceProvider, ResourceText, ResourceLinksDisabled } from '../resources/ResourceProvider';
import { ThemeToggle } from '../theme/ThemeToggle';
import { activeAssistantIndex } from '../modelResponse/entries';
import { ModelResponse } from '../modelResponse/ModelResponse';
import { useCompletedAssistantEntries, useDisplayContext } from '../dataDisplay/useDisplayContext';
import type { DisplayContext } from '../dataDisplay/DataDisplayBlock';
import { MessageComposer } from './MessageComposer';
import type { VoiceInput } from '../voice/useVoiceInput';
import { VoiceStatus } from '../voice/VoiceControls';
import { TaskRunEvidence } from '../components/TaskRunEvidence';
import { DeliveryReviewPanel } from '../components/DeliveryReviewPanel';
import { currentCodingDelivery } from '../components/deliveryReview';
import { RunRetryAction } from './RunRetryAction';
import type { TaskRetryControl } from './useTaskRetry';
import { useCallback, useEffect, useRef, useState } from 'react';
import type { ComponentProps, KeyboardEvent, ReactNode } from 'react';
import type { BudgetQuote, ChatActivity, ChatEntry, ChatOut, TaskEventOut } from '../api/types';
import type { Card } from './cards';
import { latestInstruction } from './cards';
import { planningActionLabel } from '../goalStart/reviewedGoal';
import type { useSessions } from './useSessions';
import type { RunItem } from './useRuns';
import './terminal.css';

type UnknownRecord = Record<string, unknown>;

function asRecord(value: unknown): UnknownRecord | null {
  return value !== null && typeof value === 'object' && !Array.isArray(value) ? (value as UnknownRecord) : null;
}

function valueText(value: unknown, depth = 0): string {
  if (value == null) return '';
  if (typeof value === 'string') return value;
  if (typeof value === 'number' || typeof value === 'boolean') return String(value);
  if (depth > 2) return '';
  if (Array.isArray(value)) {
    return value.map((item) => valueText(item, depth + 1)).filter(Boolean).join(' / ');
  }
  const record = asRecord(value);
  if (!record) return '';
  return Object.entries(record)
    .map(([key, item]) => {
      const text = valueText(item, depth + 1);
      return text ? `${key}: ${text}` : '';
    })
    .filter(Boolean)
    .join('；');
}

function optionLabel(option: unknown): string {
  if (typeof option === 'string' || typeof option === 'number' || typeof option === 'boolean') return String(option);
  const record = asRecord(option);
  if (record) {
    for (const key of ['label', 'title', 'text', 'value', 'name', 'id']) {
      const text = valueText(record[key]);
      if (text) return text;
    }
  }
  return valueText(option);
}

function UnknownFields({ label, value, tone }: { label?: string; value: unknown; tone?: 'error' }) {
  const record = asRecord(value);
  const toneClass = tone === 'error' ? ' agt-fields--error' : '';
  if (!record) {
    const text = valueText(value);
    if (!text) return null;
    return (
      <div className={`agt-fields${toneClass}`}>
        {label ? <span className="agt-fields-title">{label}</span> : null}
        <span className="agt-fields-value">{text}</span>
      </div>
    );
  }
  const rows = Object.entries(record)
    .map(([key, item]) => ({ key, text: valueText(item) }))
    .filter((row) => row.text.length > 0);
  if (rows.length === 0) return null;
  return (
    <div className={`agt-fields${toneClass}`}>
      {label ? <span className="agt-fields-title">{label}</span> : null}
      {rows.map((row) => (
        <div className="agt-field-row" key={row.key}>
          <span className="agt-field-key">{row.key}</span>
          <span className="agt-field-value">{row.text}</span>
        </div>
      ))}
    </div>
  );
}

function entryTone(kind: string): 'user' | 'assistant' | 'status' | 'error' | 'other' {
  if (kind === 'user' || kind === 'assistant' || kind === 'status' || kind === 'error') return kind;
  return 'other';
}

function entryPrefix(kind: string): string {
  if (kind === 'user') return '你 ›';
  if (kind === 'assistant') return '助手 ›';
  if (kind === 'status') return '状态 ·';
  if (kind === 'error') return '错误 !';
  return `${kind || '日志'} ·`;
}

function formatMs(ms: number): string {
  if (ms < 1000) return `${Math.round(ms)}ms`;
  if (ms < 60000) return `${(ms / 1000).toFixed(1)}s`;
  const minutes = Math.floor(ms / 60000);
  const seconds = Math.round((ms % 60000) / 1000);
  return `${minutes}m${seconds}s`;
}

function formatEventTime(at: string): string {
  const date = new Date(at);
  if (Number.isNaN(date.getTime())) return at;
  return date.toLocaleTimeString('zh-CN', { hour12: false });
}

function eventTone(kind: string): 'error' | 'pending' | 'normal' {
  const key = kind.toLowerCase();
  if (/(error|fail|denied|reject|abort)/.test(key)) return 'error';
  if (/(approval|approve|permission|pending|wait|question|confirm|ask)/.test(key)) return 'pending';
  return 'normal';
}

function EntryList({ entries, emptyText, running = false, displayForEntry }: {
  entries: ChatEntry[];
  emptyText: string;
  running?: boolean;
  displayForEntry: (entry: ChatEntry) => DisplayContext | undefined;
}) {
  const lastAssistant = activeAssistantIndex(entries);
  if (entries.length === 0) return <div className="agt-empty">{emptyText}</div>;
  return (
    <div className="agt-entries">
      {entries.map((entry, index) => (
        <TimedMessage className={`agt-entry agt-entry--${entryTone(entry.planning_action ? 'status' : entry.kind)}`} key={entry.seq}
          at={entry.created_at} headingClass="agt-entry-prefix"
          sender={entry.planning_action ? planningActionLabel[entry.planning_action] : entryPrefix(entry.kind)}>
          {entry.kind === 'assistant' && !entry.detail ? <ModelResponse text={entry.text} streaming={running && index === lastAssistant} dataDisplay={displayForEntry(entry)} /> : <span className="agt-entry-text"><ResourceText text={entry.text} /></span>}
        </TimedMessage>
      ))}
    </div>
  );
}

function ActivityBlock({ activity }: { activity?: ChatActivity }) {
  if (!activity) return null;
  const rows: string[] = [];
  if (activity.phase) rows.push(`阶段 ${activity.phase}`);
  const agent = activity.agent_name || activity.agent_ref;
  if (agent) rows.push(`Agent ${agent}`);
  if (activity.step != null) {
    rows.push(activity.max_steps != null ? `步骤 ${activity.step}/${activity.max_steps}` : `步骤 ${activity.step}`);
  }
  rows.push(`耗时 ${formatMs(activity.elapsed_ms)}`);
  if (activity.since_last_event_ms != null) rows.push(`距上次事件 ${formatMs(activity.since_last_event_ms)}`);
  if (activity.response_bytes > 0) rows.push(`响应 ${activity.response_bytes} B`);
  if (activity.tool_op || activity.tool_target) {
    rows.push(`工具 ${[activity.tool_op, activity.tool_target].filter(Boolean).join(' → ')}`);
  }
  const last = activity.last_action;
  if (last) {
    const parts: string[] = [];
    if (last.step != null) parts.push(`#${last.step}`);
    if (last.op) parts.push(last.op);
    if (last.target) parts.push(last.target);
    if (last.outcome) parts.push(`→ ${last.outcome}`);
    if (parts.length > 0) rows.push(`最近动作 ${parts.join(' ')}`);
  }
  return (
    <div className="agt-activity" role="status">
      <span className="agt-block-tag">活动</span>
      <div className="agt-activity-grid">
        {rows.map((row, index) => (
          <span key={index}>{row}</span>
        ))}
      </div>
    </div>
  );
}

export function QuoteBlock({ quote, uncertain }: { quote: BudgetQuote; uncertain?: boolean }) {
  const unknown = !quote.known;
  const amount = quote.known ? (Number(quote.amount) / 1_000_000).toFixed(6).replace(/\.?0+$/, '') : '';
  const limit = quote.known ? (Number(quote.limit) / 1_000_000).toFixed(6).replace(/\.?0+$/, '') : '';
  return (
    <div className={`agt-quote${quote.needs_confirmation ? ' agt-quote--pending' : ''}`}>
      <div className="agt-quote-head">
        <span className="agt-block-tag agt-block-tag--yellow">报价</span>
        <strong className="agt-quote-state">{unknown ? '未知 · 金额未知' : `已知 · 参考值 ${amount} ${quote.currency}`}</strong>
        {quote.needs_confirmation ? <span className="agt-quote-flag">待确认</span> : null}
        {uncertain ? <span className="agt-quote-flag">不确定</span> : null}
      </div>
      <div className="agt-quote-meta">
        <span>模型 {quote.model}</span>
        {!unknown ? <span>上限参考值 {limit} {quote.currency}</span> : null}
        <span>输入 {quote.input_tokens} / 输出 {quote.output_tokens} tokens</span>
      </div>
      {quote.reason ? <div className="agt-quote-reason">{quote.reason}</div> : null}
    </div>
  );
}

function ReceiptDetails({ chat, entries }: { chat?: ChatOut; entries: ChatEntry[] }) {
  const meta: string[] = [];
  if (chat?.conversation_ref) meta.push(`会话 ${chat.conversation_ref}`);
  if (chat?.agent_ref) meta.push(`Agent ${chat.agent_ref}`);
  if (chat?.stage) meta.push(`阶段 ${chat.stage}`);
  if (chat?.last_command_id) meta.push(`命令 ${chat.last_command_id}`);
  if (chat?.profession) meta.push(`本轮职业包 ${chat.profession.name} v${chat.profession.version} · ${chat.profession.sha256.slice(0, 12)}`);
  if (chat?.work_offer_id) meta.push(`邀约 ${chat.work_offer_id}`);
  if (entries.length === 0 && meta.length === 0) return null;
  return (
    <details className="agt-details">
      <summary>完整回执</summary>
      <div className="agt-details-body">
        {meta.length > 0 ? <div className="agt-receipt-meta">{meta.join(' · ')}</div> : null}
        {entries.length > 0 ? (
          <div className="agt-receipt-text">
            {entries.map((entry, index) => (
              <div key={`${entry.seq}-${index}`}>[{entry.planning_action ? planningActionLabel[entry.planning_action] : entry.kind}] {entry.text}</div>
            ))}
          </div>
        ) : null}
      </div>
    </details>
  );
}

function RunView({
  run,
  events,
  onWorkbench,
  retry,
  projectLabel,
  reviewContext,
}: {
  run: RunItem;
  events: TaskEventOut[];
  retry: TaskRetryControl;
  projectLabel: string;
  onWorkbench: (goalId: string | null, taskId?: string, questionId?: string) => void;
  reviewContext?: ComponentProps<typeof DeliveryReviewPanel>['context'];
}) {
  const { task, goal, detail } = run;
  const taskRef = goal?.current_task;
  const question = goal?.pending_question;
  const permissions = detail?.pending ?? [];
  const approval = taskRef?.pending_approval;
  const hasApproval = Boolean(approval) || permissions.length > 0;
  const taskId = detail?.task_id ?? task?.task_id ?? taskRef?.task_id ?? run.history?.task.task_id ?? '';
  const goalId = goal?.id ?? run.history?.goalId ?? null;
  const canOpen = Boolean(goalId || taskId);
  const openTarget = () => {
    if (!canOpen) return;
    onWorkbench(goalId, taskId || undefined);
  };
  const stage = detail?.stage ?? task?.stage ?? taskRef?.stage ?? run.history?.task.stage ?? '';
  const model = detail?.model ?? '';
  const attempts = detail?.attempts ?? task?.attempts;
  const profile = detail?.profile_ref ?? task?.profile_ref ?? '';
  const workspace = detail?.workspace_label ?? detail?.workspace_ref ?? '';
  const taskStatus = taskRef?.status_label || taskRef?.status || '';
  const questionOptions = (question?.options ?? []).map(optionLabel).filter((item) => item.length > 0);
  const acceptance = goal?.acceptance ?? [];

  return (
    <div className="agt-stack">
      <section className="agt-panel">
        <div className="agt-panel-head">
          <span className="agt-block-tag">任务</span>
          <span className="agt-panel-title">{goal?.title || taskRef?.summary || task?.goal || taskId || '任务详情'}</span>
        </div>
        {goal?.objective ? <div className="agt-run-objective"><strong>当前目标</strong> <ResourceText text={goal.objective} /></div> : null}
        {goal?.status_reason ? <div className="agt-run-reason">状态说明：{goal.status_reason}</div> : null}
        {taskRef?.summary && taskRef.summary !== (goal?.title || task?.goal) ? (
          <div>
            <p className="agt-run-reason">执行工程：{workspace || '未登记'}{detail?.workspace_ref ? `（${detail.workspace_ref}）` : ''}</p>
            <ResourceLinksDisabled><ModelResponse text={taskRef.summary} /></ResourceLinksDisabled>
          </div>
        ) : null}
        {taskRef?.reconcile_reason ? <div className="agt-run-reason">对账说明：{taskRef.reconcile_reason}</div> : null}
        <div className="agt-kv-grid">
          <div>
            <span>模型</span>
            <b>{model || '未提供'}</b>
          </div>
          <div>
            <span>阶段</span>
            <b>{stage || '未提供'}</b>
          </div>
          <div>
            <span>目标状态</span>
            <b>{goal?.status_label || '未提供'}</b>
          </div>
          <div>
            <span>任务状态</span>
            <b>{taskStatus || '未提供'}</b>
          </div>
          <div>
            <span>审批</span>
            <b className={hasApproval ? 'agt-text-pending' : undefined}>{hasApproval ? '待处理' : '无待审批'}</b>
          </div>
          {attempts != null ? (
            <div>
              <span>尝试</span>
              <b>{attempts}</b>
            </div>
          ) : null}
          {profile ? (
            <div>
              <span>Profile</span>
              <b>{profile}</b>
            </div>
          ) : null}
          {workspace ? (
            <div>
              <span>工作区</span>
              <b>{workspace}</b>
            </div>
          ) : null}
          {taskId ? (
            <div>
              <span>任务 ID</span>
              <b>{taskId}</b>
            </div>
          ) : null}
          {detail?.revision !== undefined ? <div><span>任务修订</span><b>{detail.revision}</b></div> : null}
        </div>
        <RunRetryAction control={retry} projectLabel={projectLabel} />
      </section>

      {goal && reviewContext ? <DeliveryReviewPanel key={goal.id} goal={goal} taskId={taskId} context={reviewContext} objectiveShown={Boolean(goal.objective)} /> : null}

      {question ? (
        <section className="agt-panel agt-panel--pending">
          <div className="agt-panel-head">
            <span className="agt-block-tag agt-block-tag--yellow">待答复</span>
            <span className="agt-panel-title">{question.kind_label || question.kind}</span>
            {question.status ? <span className="agt-muted">状态 {question.status}</span> : null}
          </div>
          <ModelResponse text={question.prompt} />
          {questionOptions.length > 0 ? (
            <ul className="agt-option-list">
              {questionOptions.map((option, index) => (
                <li key={index}><ResourceText text={option} /></li>
              ))}
            </ul>
          ) : null}
          <div className="agt-question-meta">
            {question.allow_custom ? <span>允许自定义</span> : null}
            {question.allow_empty ? <span>允许留空</span> : null}
            {question.min_select != null ? <span>最少选 {question.min_select}</span> : null}
            {question.max_select != null ? <span>最多选 {question.max_select}</span> : null}
            {question.min_length != null ? <span>最短 {question.min_length}</span> : null}
            {question.max_length != null ? <span>最长 {question.max_length}</span> : null}
            {question.expires_at ? <span>截止 {question.expires_at}</span> : null}
          </div>
          {question.purpose ? <div className="agt-question-purpose">{question.purpose}</div> : null}
        </section>
      ) : null}

      {hasApproval ? (
        <section className="agt-panel agt-panel--pending">
          <div className="agt-panel-head">
            <span className="agt-block-tag agt-block-tag--yellow">审批</span>
            <span className="agt-panel-title">{taskStatus || goal?.status_label || '待处理'}</span>
            {permissions.length > 0 ? <span className="agt-muted">{permissions.length} 项权限</span> : null}
          </div>
          {approval ? <UnknownFields label="审批请求" value={approval} /> : null}
          {permissions.map((permission, index) => {
            const argv = permission.argv ?? [];
            const options = permission.options ?? [];
            return (
              <div className="agt-permission" key={`${permission.permission_ref}-${index}`}>
                <div className="agt-permission-head">
                  <b>{permission.permission_ref}</b>
                  {permission.purpose ? <span>{permission.purpose}</span> : null}
                </div>
                <div className="agt-permission-meta">
                  <span>run {permission.run}</span>
                  {permission.grant_epoch != null ? <span>epoch {permission.grant_epoch}</span> : null}
                  {permission.at ? <span title={permission.at}>{permission.at}</span> : null}
                </div>
                {argv.length > 0 ? (
                  <details className="agt-details">
                    <summary>命令</summary>
                    <div className="agt-details-body agt-command">{argv.join(' ')}</div>
                  </details>
                ) : null}
                {options.length > 0 ? (
                  <details className="agt-details">
                    <summary>命令选项</summary>
                    <div className="agt-details-body">
                      <UnknownFields value={options} />
                    </div>
                  </details>
                ) : null}
              </div>
            );
          })}
          {!canOpen ? null : (
            <div className="agt-panel-actions">
              <button type="button" className="agt-btn agt-btn--pending" onClick={openTarget}>
                去处理审批
              </button>
            </div>
          )}
        </section>
      ) : null}

      {acceptance.length > 0 && !currentCodingDelivery(goal)?.review ? (
        <section className="agt-panel">
          <div className="agt-panel-head">
            <span className="agt-block-tag">验收</span>
            <span className="agt-muted">目标验收项</span>
          </div>
          <ul className="agt-list">
            {acceptance.map((item, index) => (
              <li key={index}><ResourceText text={item} /></li>
            ))}
          </ul>
        </section>
      ) : null}

      {detail ? (
        <section className="agt-panel">
          <TaskRunEvidence detail={detail} events={events} />
        </section>
      ) : null}

      {detail?.verification ? (
        <section className="agt-panel">
          <div className="agt-panel-head">
            <span className="agt-block-tag">验收结果</span>
          </div>
          <UnknownFields value={detail.verification} />
        </section>
      ) : null}

      {detail?.failure ? (
        <section className="agt-panel agt-panel--error">
          <div className="agt-panel-head">
            <span className="agt-block-tag agt-block-tag--red">错误</span>
          </div>
          <UnknownFields value={detail.failure} tone="error" />
        </section>
      ) : null}

      <section className="agt-panel">
        <div className="agt-panel-head">
          <span className="agt-block-tag">任务事件</span>
          <span className="agt-muted">{events.length} 条</span>
        </div>
        {events.length > 0 ? (
          <div className="agt-events">
            {events.map((event, index) => {
              const tone = eventTone(event.kind);
              return (
                <div className={`agt-event agt-event--${tone}`} key={`${event.seq}-${index}`}>
                  <div className="agt-event-head">
                    <span className="agt-event-prefix">{tone === 'error' ? '错误 !' : tone === 'pending' ? '待办 ·' : '事件 ·'}</span>
                    <span className="agt-event-kind">{event.kind}</span>
                    <span className="agt-event-meta" title={event.at}>
                      #{event.seq} · {formatEventTime(event.at)}
                    </span>
                  </div>
                  <div className="agt-event-text">{event.text}</div>
                </div>
              );
            })}
          </div>
        ) : (
          <div className="agt-empty">暂无任务事件</div>
        )}
        {events.length > 0 ? (
          <details className="agt-details">
            <summary>完整事件回执</summary>
            <div className="agt-details-body agt-receipt-text">
              {events.map((event, index) => (
                <div key={`${event.seq}-${index}`}>
                  #{event.seq} [{event.kind}] {formatEventTime(event.at)} · {event.text}
                </div>
              ))}
            </div>
          </details>
        ) : null}
      </section>
    </div>
  );
}

export function Terminal(props: {
  card: Card;
  executionView?: ReactNode;
  projectLabel: string;
  projectFolder?: string;
  sessions: ReturnType<typeof useSessions>;
  events: TaskEventOut[];
  retry: TaskRetryControl;
  reviewContext?: ComponentProps<typeof DeliveryReviewPanel>['context'];
  dataDisplayAllowed?: boolean;
  onBack: () => void;
  backLabel?: string;
  onWorkbench: (goalId: string | null, taskId?: string, questionId?: string) => void;
  onNew: () => void;
  newSession?: { label: string; enabled: boolean; onSend: (text: string) => void };
  onSaveDiscussion?: (text: string) => void;
  onContinue?: () => void;
  onRefresh: () => void;
  onGoalConversation?: () => void;
  onGoalPreview?: (text: string) => void;
  hasBoundPlan?: boolean;
  voice?: VoiceInput;
  canSend: boolean;
  canCancel: boolean;
}) {
  const { card, projectLabel, projectFolder, sessions, voice, events, retry: taskRetry,
    onBack, onWorkbench, onNew, onRefresh, onGoalPreview, canSend, canCancel } = props;
  const [starting, setStarting] = useState(false);
  const [newDraft, setNewDraft] = useState('');
  const thread = card.thread;
  const isThread = card.kind === 'thread';
  const isWorkbench = card.kind === 'workbench';
  const isRun = card.kind === 'run';
  const [executionOpen, setExecutionOpen] = useState(false);
  const showExecution = executionOpen && Boolean(props.executionView);
  const chat: ChatOut | undefined = isThread ? thread?.chat : isWorkbench ? card.chat : undefined;
  const running = chat?.stage === 'starting' || chat?.stage === 'responding';
  const closed = chat?.stage === 'closed';
  const entries = chat?.entries ?? [];
  const dataDisplay = useDisplayContext(
    props.reviewContext?.client, props.reviewContext?.instanceId, props.reviewContext?.workspaceId,
    Boolean(props.dataDisplayAllowed), chat?.conversation_ref, projectLabel,
  );
  const displayForEntry = useCompletedAssistantEntries(chat, dataDisplay);
  const threadQuote = thread?.quote;
  const displayQuote: BudgetQuote | undefined = isThread
    ? (threadQuote ?? chat?.budget)
    : isWorkbench
      ? chat?.budget
      : undefined;
  const pendingQuote = isThread && displayQuote?.needs_confirmation ? displayQuote : undefined;
  const threadFrozen = isThread && Boolean(thread) && (Boolean(pendingQuote) || Boolean(thread?.uncertain));
  const canInterrupt =
    isThread &&
    Boolean(thread) &&
    canCancel &&
    !thread?.busy &&
    running &&
    Boolean(chat?.last_command_id);
  const threadErrors =
    isThread && thread
      ? Array.from(new Set([thread.error, chat?.error].filter((item): item is string => Boolean(item))))
      : [];
  const draft = thread?.draft ?? '';
  const canSubmit =
    isThread &&
    Boolean(thread) &&
    canSend &&
    !thread?.busy &&
    !running &&
    !closed &&
    !thread?.uncertain &&
    !threadFrozen &&
    draft.trim().length > 0;
  const placeholder = thread?.uncertain
    ? '发送未确认，原稿已保留'
    : pendingQuote
      ? '确认费用或放弃后可继续'
      : thread?.busy || running
        ? '本轮进行中，可先写下一条'
        : closed
          ? '会话已关闭'
          : '输入指令';
  const instruction = latestInstruction(chat, draft);
  const pendingCopy = '存在未完成报价，原稿已冻结。请确认费用或放弃。';

  const run = card.run;
  const runGoal = run?.goal;
  const runTaskId = run?.detail?.task_id ?? run?.task?.task_id ?? runGoal?.current_task?.task_id ?? run?.history?.task.task_id ?? '';
  const runGoalId = runGoal?.id ?? run?.history?.goalId ?? null;
  const runHasQuestion = Boolean(runGoal?.pending_question);
  const runHasApproval =
    Boolean(runGoal?.current_task?.pending_approval) || (run?.detail?.pending?.length ?? 0) > 0;
  const runCanOpen = Boolean(runGoalId || runTaskId);
  const scope = card.scope ?? '__initial__';
  const goWorkbench = () => onWorkbench(scope === '__initial__' ? null : scope);
  const openRun = (questionId?: string) => {
    if (!runCanOpen) return;
    onWorkbench(runGoalId, runTaskId || undefined, questionId);
  };

  const rootRef = useRef<HTMLDivElement>(null);
  const logRef = useRef<HTMLDivElement>(null);
  const inputRef = useRef<HTMLTextAreaElement>(null);
  const stickRef = useRef(true);
  const manualReadingRef = useRef(false);
  const scrollGestureRef = useRef<{ kind: 'pointer' | 'touch'; end: () => void } | null>(null);
  const logSizeRef = useRef({ scrollHeight: 0, clientHeight: 0 });

  const activity = chat?.activity;
  const lastEntry = entries.length > 0 ? entries[entries.length - 1] : undefined;
  const lastEvent = events.length > 0 ? events[events.length - 1] : undefined;
  const runQuestion = runGoal?.pending_question;
  const quoteKey = displayQuote
    ? `${displayQuote.approval_id}:${displayQuote.known ? '1' : '0'}:${displayQuote.amount}:${displayQuote.needs_confirmation ? '1' : '0'}:${displayQuote.reason.length}`
    : '';
  const activityKey = activity
    ? `${activity.phase}:${activity.elapsed_ms}:${activity.step ?? ''}:${activity.response_bytes}:${activity.tool_op ?? ''}:${activity.tool_target ?? ''}:${activity.last_action?.op ?? ''}:${activity.last_action?.target ?? ''}:${activity.last_action?.outcome ?? ''}`
    : '';
  const runKey = run
    ? `${run.id}:${runGoal?.status ?? ''}:${runGoal?.status_label ?? ''}:${runGoal?.status_reason ?? ''}:${runQuestion?.id ?? ''}:${runQuestion?.prompt.length ?? 0}:${runGoal?.current_task?.status ?? ''}:${runGoal?.current_task?.pending_approval ? '1' : '0'}:${run.detail?.stage ?? ''}:${run.detail?.model ?? ''}:${run.detail?.pending?.length ?? 0}:${run.detail?.verification ? '1' : '0'}:${run.detail?.failure ? '1' : '0'}`
    : '';
  const contentKey = [
    card.id,
    entries.length,
    chat?.stage ?? '',
    lastEntry ? `${lastEntry.seq}:${lastEntry.kind}:${lastEntry.text.length}` : '',
    chat?.error ?? '',
    activityKey,
    quoteKey,
    thread?.error ?? '',
    thread?.busy ? '1' : '0',
    thread?.uncertain ? '1' : '0',
    events.length,
    lastEvent ? `${lastEvent.seq}:${lastEvent.kind}:${lastEvent.text.length}` : '',
    runKey,
    threadFrozen ? '1' : '0',
  ].join('|');

  // 切换卡片时强制滚到最新并聚焦输入
  useEffect(() => {
    manualReadingRef.current = false;
    scrollGestureRef.current?.end();
    stickRef.current = !isRun;
    const log = logRef.current;
    if (log) log.scrollTop = isRun ? 0 : log.scrollHeight;
    if (isThread) inputRef.current?.focus({ preventScroll: true });
    else rootRef.current?.focus({ preventScroll: true });
  }, [card.id, isRun, isThread]);

  useEffect(() => {
    if (starting) inputRef.current?.focus();
  }, [starting]);

  const updateLogPosition = useCallback((log: HTMLDivElement) => {
    const { scrollHeight, clientHeight } = log;
    logSizeRef.current = { scrollHeight, clientHeight };
    if (stickRef.current) log.scrollTop = scrollHeight;
  }, []);

  useEffect(() => {
    if (logRef.current) updateLogPosition(logRef.current);
  }, [contentKey, updateLogPosition]);

  useEffect(() => {
    const log = logRef.current;
    if (!log || typeof ResizeObserver === 'undefined') return;
    const observer = new ResizeObserver(() => updateLogPosition(log));
    observer.observe(log);
    if (log.firstElementChild) observer.observe(log.firstElementChild);
    return () => observer.disconnect();
  }, [card.id, updateLogPosition]);

  useEffect(() => () => scrollGestureRef.current?.end(), []);

  const startScrollGesture = (kind: 'pointer' | 'touch') => {
    if (scrollGestureRef.current?.kind === kind) return;
    scrollGestureRef.current?.end();
    const events = kind === 'pointer'
      ? ['pointerup', 'pointercancel', 'blur']
      : ['touchend', 'touchcancel', 'blur'];
    const end = () => {
      scrollGestureRef.current = null;
      for (const event of events) window.removeEventListener(event, end);
    };
    scrollGestureRef.current = { kind, end };
    for (const event of events) window.addEventListener(event, end);
  };

  const handleScroll = (event: React.UIEvent<HTMLDivElement>) => {
    if (event.target !== event.currentTarget || manualReadingRef.current) return;
    const { scrollHeight, scrollTop, clientHeight } = event.currentTarget;
    const size = logSizeRef.current;
    // 重排产生的 scroll 不改变跟随状态；原生手势期间以用户位置为准。
    if (!scrollGestureRef.current &&
        (scrollHeight !== size.scrollHeight || clientHeight !== size.clientHeight)) return;
    stickRef.current = scrollHeight - scrollTop - clientHeight <= 8;
  };

  const pauseForResponseAction = (event: { target: EventTarget | null }) => {
    const target = event.target;
    if (target instanceof Element && target.closest('[data-model-response]') && target.closest('button, summary')) {
      manualReadingRef.current = true;
      scrollGestureRef.current?.end();
      stickRef.current = false;
    }
  };

  const submit = () => {
    if (!isThread || !thread || !canSubmit) return;
    manualReadingRef.current = false;
    scrollGestureRef.current?.end();
    stickRef.current = true;
    sessions.send(thread.id);
  };

  const interrupt = () => {
    if (!isThread || !thread || !canInterrupt) return;
    sessions.cancel(thread.id);
  };

  const retry = () => {
    if (
      !isThread ||
      !thread ||
      !thread.uncertain ||
      !canSend ||
      thread.busy ||
      running ||
      closed
    ) {
      return;
    }
    sessions.retry(thread.id);
  };

  const confirm = () => {
    if (
      !isThread ||
      !thread ||
      !canSend ||
      !pendingQuote ||
      thread.uncertain ||
      thread.busy ||
      running ||
      closed
    ) {
      return;
    }
    sessions.confirm(thread.id);
  };

  const abandon = () => {
    if (
      !isThread ||
      !thread ||
      !canSend ||
      thread.busy ||
      running ||
      closed
    ) {
      return;
    }
    sessions.abandon(thread.id);
  };

  const onRootKeyDown = (event: KeyboardEvent<HTMLDivElement>) => {
    if (event.key !== 'Escape') return;
    if (event.defaultPrevented || event.nativeEvent.isComposing || event.keyCode === 229 ||
        event.target instanceof Element && event.target.closest('dialog[open]')) return;
    event.preventDefault();
    event.stopPropagation();
    onBack();
  };

  if (starting && props.newSession) {
    const start = props.newSession;
    return (
      <section className="agt-term agt-term--thread" aria-label="新会话"
        onKeyDown={event => {
          if (event.key !== 'Escape' || event.defaultPrevented || event.nativeEvent.isComposing || event.keyCode === 229) return;
          event.stopPropagation();
          setStarting(false);
        }}>
        <header className="agt-term-top">
          <div className="agt-term-id">
            <BrandLink />
            <h1 className="agt-term-title">新会话 · {start.label}</h1>
          </div>
          <button type="button" className="agt-btn" onClick={() => setStarting(false)}>返回原会话</button>
        </header>
        <div className="agt-term-main"><div className="agt-log">
          <p>首次发送才保存新会话，原会话和草稿仍保留。</p>
          {!start.enabled && <p role="alert">收件目标或智能体暂不可用，请返回核对。</p>}
        </div></div>
        <footer className="agt-term-bottom">
          <MessageComposer binding={card.id + ':new'} draft={newDraft} inputRef={inputRef} onDraft={setNewDraft}
            canSubmit={start.enabled && Boolean(newDraft.trim())} placeholder="输入新会话的第一条消息"
            submitHint={`发给 ${start.label}`} previewLabel="" onSend={() => start.onSend(newDraft)} />
        </footer>
      </section>
    );
  }

  return (
    <ResourceProvider client={props.reviewContext?.client} workspaceId={props.reviewContext?.workspaceId}>
    <div
      className={`agt-term agt-term--${card.kind}`}
      ref={rootRef}
      tabIndex={-1}
      onKeyDown={onRootKeyDown}
      role="region"
      aria-label="TEDA 终端"
    >
      <header className="agt-term-top">
        <div className="agt-term-id">
          <BrandLink />
          <div className="agt-term-heading">
            <h1 className="agt-term-title" title={card.title}>
              {card.title}
            </h1>
            <div className="agt-term-meta">
              <span className="agt-term-agent">{projectLabel}</span>
              {props.onSaveDiscussion && <span className="agt-badge">仅咨询 · 无目标会话</span>}
              {projectFolder ? (
                <span className="agt-term-agent">项目目录 <code>{projectFolder}</code></span>
              ) : null}
              <span className="agt-term-agent">Agent {card.agent || '—'}</span>
              <span className={`agt-badge agt-badge--${card.lane}`}>{card.status || '—'}</span>
              {isThread && thread && running ? (
                <span className="agt-busy">
                  <span className="agt-dot" aria-hidden="true" />
                  运行中
                </span>
              ) : null}
            </div>
          </div>
        </div>
        <div className="agt-term-actions">
            <ThemeToggle />
          {props.onGoalConversation ? <button type="button" className="agt-btn" onClick={props.onGoalConversation}>原目标对话</button> : null}
          {thread?.goalId ? (
            <button type="button" className="agt-btn" onClick={() => onWorkbench(thread.goalId ?? null)}>
              打开原目标
            </button>
          ) : null}
          {props.executionView && (
            <button type="button" className="agt-btn" onClick={() => setExecutionOpen(!showExecution)}>
              {showExecution ? '返回任务详情' : '执行流与文件'}
            </button>
          )}
          <button type="button" className="agt-btn" onClick={onBack}>
            {props.backLabel ?? '返回看板'}
          </button>
          <button type="button" className="agt-btn" onClick={onRefresh}>
            刷新
          </button>
          {props.onContinue ? <button type="button" className="agt-btn" onClick={props.onContinue}>继续此会话</button> : null}
          <button type="button" className="agt-btn agt-btn--primary" onClick={props.newSession ? () => setStarting(true) : onNew}>
            {props.newSession ? thread?.goalId || isWorkbench && scope !== '__initial__' ? '同一目标开新会话' : '新咨询会话' : '新会话'}
          </button>
        </div>
      </header>

      <div className="agt-term-main">
        {showExecution && <ResourceLinksDisabled>{props.executionView}</ResourceLinksDisabled>}
        <div
          hidden={showExecution}
          className="agt-log"
          ref={logRef}
          onScroll={handleScroll}
          onPointerDownCapture={event => {
            if (event.target === event.currentTarget) {
              manualReadingRef.current = false;
              startScrollGesture('pointer');
            } else pauseForResponseAction(event);
          }}
          onTouchMoveCapture={() => {
            manualReadingRef.current = false;
            startScrollGesture('touch');
          }}
          onClickCapture={pauseForResponseAction}
          onScrollCapture={event => {
            const target = event.target;
            if (target instanceof HTMLElement && target.classList.contains('model-response-body') &&
                target.scrollHeight - target.scrollTop - target.clientHeight > 32) stickRef.current = false;
          }}
          onWheel={event => {
            if (!event.deltaY) return;
            manualReadingRef.current = event.deltaY < 0;
            if (event.deltaY < 0) stickRef.current = false;
          }}
          onKeyDownCapture={event => {
            if (['ArrowUp', 'PageUp', 'Home'].includes(event.key)) {
              manualReadingRef.current = true;
              stickRef.current = false;
            } else if (['ArrowDown', 'PageDown', 'End'].includes(event.key)) manualReadingRef.current = false;
          }}
          role="log"
          aria-live="polite"
          aria-relevant="additions text"
          tabIndex={-1}
        >
          <div className="agt-log-inner">
            {isThread ? (
              thread ? (
                <>
                  <EntryList key={chat?.conversation_ref} running={running} entries={entries} displayForEntry={displayForEntry} emptyText="暂无对话记录，输入指令开始会话。" />
                  <ActivityBlock activity={activity} />
                  {thread?.uncertain ? (
                    <div className="agt-pending">
                      <div className="agt-pending-text">上轮状态不确定，原稿已保留。请重试同一命令或放弃。</div>
                      <div className="agt-pending-actions">
                        <button
                          type="button"
                          className="agt-btn agt-btn--pending"
                          onClick={retry}
                          disabled={
                            !canSend ||
                            Boolean(thread?.busy) ||
                            running ||
                            closed
                          }
                        >
                          重试同一命令
                        </button>
                        <button
                          type="button"
                          className="agt-btn"
                          onClick={abandon}
                          disabled={
                            !canSend ||
                            Boolean(thread?.busy) ||
                            running ||
                            closed
                          }
                        >
                          放弃
                        </button>
                      </div>
                    </div>
                  ) : null}
                  {displayQuote ? <QuoteBlock quote={displayQuote} uncertain={thread?.uncertain} /> : null}
                  {pendingQuote && !thread?.uncertain ? (
                    <div className="agt-pending">
                      <div className="agt-pending-text">{pendingCopy}</div>
                      <div className="agt-pending-actions">
                        <button
                          type="button"
                          className="agt-btn agt-btn--pending"
                          onClick={confirm}
                          disabled={
                            !canSend ||
                            Boolean(thread?.busy) ||
                            running ||
                            closed
                          }
                        >
                          确认费用
                        </button>
                        <button
                          type="button"
                          className="agt-btn"
                          onClick={abandon}
                          disabled={
                            !canSend ||
                            Boolean(thread?.busy) ||
                            running ||
                            closed
                          }
                        >
                          放弃
                        </button>
                      </div>
                    </div>
                  ) : null}
                  {threadErrors.map((message, index) => (
                    <div className="agt-error" key={`${index}-${message.slice(0, 12)}`}>
                      <span className="agt-block-tag agt-block-tag--red">错误</span>
                      <span className="agt-error-text">{message}</span>
                    </div>
                  ))}

                  {isThread && thread && running ? (
                    <div className="agt-runbar">
                      <span className="agt-runbar-text">
                        <span className="agt-dot" aria-hidden="true" />
                        本轮运行中{chat?.last_command_id ? ` · 命令 ${chat.last_command_id}` : ' · 缺少命令标识'}
                      </span>
                      <button
                        type="button"
                        className="agt-btn agt-btn--danger"
                        onClick={interrupt}
                        disabled={!canInterrupt}
                        title={
                          !canCancel
                            ? '当前会话不可取消'
                            : thread?.busy
                              ? '请求处理中，暂不能中断'
                              : !chat?.last_command_id
                                ? '缺少 last_command_id，无法中断本轮'
                                : '中断本轮'
                        }
                      >
                        中断本轮
                      </button>
                    </div>
                  ) : null}
                  <ReceiptDetails chat={chat} entries={entries} />
                </>
              ) : (
                <div className="agt-empty">会话数据不可用</div>
              )
            ) : null}

            {isWorkbench ? (
              <>
                <div className="agt-readonly-note">
                  <span className="agt-block-tag">只读</span>
                  <span>工作台转录预览，不在此处发送消息。</span>
                </div>
                <EntryList key={chat?.conversation_ref} running={running} entries={entries} displayForEntry={displayForEntry} emptyText="暂无工作台转录" />
                <ActivityBlock activity={activity} />
                {displayQuote ? <QuoteBlock quote={displayQuote} /> : null}
                {chat?.error ? (
                  <div className="agt-error">
                    <span className="agt-block-tag agt-block-tag--red">错误</span>
                    <span className="agt-error-text">{chat.error}</span>
                  </div>
                ) : null}
                <ReceiptDetails chat={chat} entries={entries} />
              </>
            ) : null}

            {isRun ? (
              run ? (
                <RunView run={run} events={events} retry={taskRetry} projectLabel={projectLabel}
                  onWorkbench={onWorkbench} reviewContext={props.reviewContext} />
              ) : (
                <div className="agt-empty">任务数据不可用</div>
              )
            ) : null}
          </div>
        </div>
      </div>

      <footer className="agt-term-bottom">
        {isThread && thread ? (
          <MessageComposer
            binding={thread.id}
            voice={voice}
            inputRef={inputRef}
            draft={draft}
            readOnly={threadFrozen}
            canSubmit={canSubmit}
            placeholder={placeholder}
            onDraft={(text) => sessions.draft(thread.id, text)}
            onSend={submit}
            previewLabel={props.onSaveDiscussion ? '将上一条消息转为目标草稿' : props.hasBoundPlan ? '核对方案' : thread.goalId ? '规划目标' : draft.trim() ? '新建任务' : '用上一条消息新建任务'}
            onPreview={props.onSaveDiscussion
              ? !draft && chat?.stage === 'idle' && instruction.trim() && !threadFrozen && !thread.busy
                ? () => props.onSaveDiscussion?.(instruction) : undefined
              : onGoalPreview && (thread.goalId || instruction.trim()) && !threadFrozen && !thread.busy && !running
              ? () => onGoalPreview(thread.goalId ? draft : instruction)
              : undefined}
          />
        ) : isWorkbench ? (
          <div className="agt-actionbar">
            <span className="agt-actionbar-label">只读转录 · 不在此处另起对话</span>
            <button type="button" className="agt-btn agt-btn--primary" onClick={goWorkbench}>
              回原对话继续
            </button>
          </div>
        ) : isRun ? (
          <div className="agt-actionbar">
            <span className="agt-actionbar-label">
              {taskRetry.target || taskRetry.status || currentCodingDelivery(runGoal)
                ? '任务详情' : '只读任务视图 · 不向任务发送聊天'}
            </span>
            <div className="agt-actionbar-actions">
              {runHasQuestion ? (
                <button type="button" className="agt-btn agt-btn--pending" onClick={() => openRun(runQuestion?.id)} disabled={!runCanOpen}>
                  去答复问题
                </button>
              ) : null}
              {runHasApproval ? (
                <button type="button" className="agt-btn agt-btn--pending" onClick={() => openRun()} disabled={!runCanOpen}>
                  去处理审批
                </button>
              ) : null}
              {!runHasQuestion && !runHasApproval ? (
                <button type="button" className="agt-btn" onClick={() => openRun()} disabled={!runCanOpen}>
                  回目标任务
                </button>
              ) : null}
            </div>
          </div>
        ) : null}
        {!isThread && voice ? <VoiceStatus voice={voice} /> : null}
        <div className="agt-hints">
          {isThread && thread ? (
            <>
              <span>Esc {props.backLabel ?? '返回看板'}</span>
              <span role="status">{thread.storageIssue || (thread.retainedDraft && thread.retainedDraft === draft
                ? '已存本机，关闭标签页后清除' : '草稿只在此页，刷新会丢失未暂存的修改')}</span>
              {chat?.conversation_ref && draft && draft !== thread.retainedDraft && !threadFrozen &&
                <button type="button" className="agt-btn" disabled={thread.busy}
                  onClick={() => sessions.retain(thread.id, true)}>{thread.retainedDraft ? '更新本机暂存' : '在本机暂存草稿'}</button>}
              {thread.retainedDraft && <button type="button" className="agt-btn" disabled={thread.busy}
                onClick={() => sessions.retain(thread.id, false)}>清除本机暂存</button>}
            </>
          ) : (
            <>
              {!isRun || (!taskRetry.target && !taskRetry.status) ? <span>只读</span> : null}
              <span>Esc {props.backLabel ?? '返回看板'}</span>
            </>
          )}
        </div>
      </footer>
    </div>
    </ResourceProvider>
  );
}
