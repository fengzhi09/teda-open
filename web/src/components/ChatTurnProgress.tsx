import { useEffect, useState, type ReactNode } from 'react';
import { CHAT_AGENT_REF_L3_MODEL } from '../api/chatL3';
import type { ChatActivity, ChatGoalOffer, ChatOut } from '../api/types';
import { NativeDialog } from './NativeDialog';

const phaseLabels: Record<string, string> = {
  starting: '正在准备请求',
  responding: '正在核对回复状态',
  waiting_model: '等待模型首次返回',
  receiving_model: '正在接收模型返回',
  running_tool: '正在处理本轮工具操作',
  cancelling: '正在中断',
  idle: '本轮已结束',
  cancelled: '本轮已中断',
  failed: '本轮失败',
  closed: '会话已关闭',
};
const operationLabels: Record<string, string> = { list: '列出文件', read: '读取文件', write: '写入文件' };
const outcomeLabels: Record<string, string> = { ok: '成功', rejected: '已拒绝', invalid_output: '返回无效' };

function validDuration(value: unknown): value is number {
  return typeof value === 'number' && Number.isFinite(value) && value >= 0;
}

function positiveCount(value: unknown): value is number {
  return typeof value === 'number' && Number.isSafeInteger(value) && value > 0;
}

function duration(ms: number): string {
  const seconds = Math.floor(ms / 1000);
  if (seconds < 60) return `${seconds} 秒`;
  return `${Math.floor(seconds / 60)} 分 ${seconds % 60} 秒`;
}

function decimalRate(value: number): string {
  return value < 0.1 ? '< 0.1' : value.toLocaleString('zh-CN', { maximumFractionDigits: 1 });
}

function byteRate(value: number): string {
  return value >= 1000 ? `${decimalRate(value / 1000)} KB/s` : `${decimalRate(value)} B/s`;
}

export function chatTurnKey(chat: ChatOut | null, instanceId: string, scope: string): string {
  return chat?.instance_id === instanceId && chat.conversation_ref && chat.last_command_id
    ? JSON.stringify([instanceId, scope, chat.conversation_ref, chat.last_command_id])
    : '';
}

export function chatTurnEntries(chat: ChatOut) {
  const entries = chat.entries ?? [];
  let input = entries.length - 1;
  while (input >= 0 && entries[input].kind !== 'user') input--;
  return input < 0 ? [] : entries.slice(input);
}

type TimelineEntry = { label: string; elapsed?: number };
type Sample = { step: number; bytes: number; eventElapsed: number };
type Observation = {
  phase: string;
  step: number;
  action: string | undefined;
  sampledAt: number;
  elapsed?: number;
  eventAge?: number;
  sample?: Sample;
  rate?: number;
  lastRate?: number;
  trace: TimelineEntry[];
  activeObserved: boolean;
  projectElapsed: boolean;
};
type TurnClock = { now: number; observed: Observation | null; liveElapsed?: number };
const snapshotFreshnessMs = 5000;

function labelForPhase(phase: string, activity?: ChatActivity): string {
  if (phase === 'waiting_model' && positiveCount(activity?.step) && activity.step > 1) {
    return '等待模型继续返回';
  }
  return phaseLabels[phase] ?? '本轮状态待更新';
}

function observe(prior: Observation | null, chat: ChatOut, running: boolean, disconnected: boolean, sampledAt: number): Observation {
  const activity = running ? chat.activity : undefined;
  const phase = activity?.phase || chat.stage || 'responding';
  const step = positiveCount(activity?.step) ? activity.step : 0;
  const confirmedElapsed = validDuration(activity?.elapsed_ms) ? activity.elapsed_ms : undefined;
  const elapsed = confirmedElapsed ?? prior?.elapsed;
  const eventAge = activity?.since_last_event_ms;
  const tool = activity?.tool_op ? operationLabels[activity.tool_op] : undefined;
  const last = activity?.last_action;
  const operation = last?.op ? operationLabels[last.op] : undefined;
  const outcome = last?.outcome ? outcomeLabels[last.outcome] : undefined;
  const action = operation && outcome ? `${last?.step ? `第 ${last.step} 步 · ` : ''}${operation} · ${outcome}` : prior?.action;
  const trace = [...(prior?.trace ?? [])];
  if (action && action !== prior?.action) trace.push({ label: action, elapsed });
  if (phase !== prior?.phase || (running && step !== prior?.step)) {
    const label = labelForPhase(phase, activity);
    trace.push({
      label: [step ? `第 ${step} 步` : '', label, tool].filter(Boolean).join(' · '),
      elapsed: activity ? elapsed : undefined,
    });
  }

  // 两次快照用同一步的服务端事件时间作差，排除轮询延迟和无文本事件。
  let sample: Sample | undefined;
  let rate: number | undefined;
  if (!disconnected && phase === 'receiving_model' && confirmedElapsed !== undefined &&
      validDuration(eventAge) && eventAge <= confirmedElapsed && positiveCount(activity?.response_bytes)) {
    sample = { step, bytes: activity.response_bytes, eventElapsed: confirmedElapsed - eventAge };
    const prev = prior?.sample;
    if (prev?.step === step) {
      const dt = sample.eventElapsed - prev.eventElapsed;
      const bytes = sample.bytes - prev.bytes;
      if (dt > 0 && bytes > 0) rate = bytes * 1000 / dt;
      else if (dt === 0 && bytes === 0) rate = prior?.rate;
    }
  }

  return {
    phase, step, action, elapsed, eventAge, sample, rate, sampledAt,
    lastRate: rate ?? prior?.lastRate,
    trace: trace.slice(-24),
    activeObserved: running || Boolean(prior?.activeObserved),
    projectElapsed: !disconnected && confirmedElapsed !== undefined,
  };
}

function advanceClock(clock: TurnClock, time: number): TurnClock {
  const now = Math.max(clock.now, time);
  const { observed } = clock;
  const sinceSample = observed ? now - observed.sampledAt : 0;
  if (!observed?.projectElapsed || observed.elapsed === undefined || sinceSample > snapshotFreshnessMs) {
    return { ...clock, now };
  }
  const projected = observed.elapsed + sinceSample;
  // A late snapshot can confirm less time than the browser has already displayed.
  // Keep this floor for live display only. Terminal and disconnected views use confirmed time.
  return { ...clock, now, liveElapsed: Math.max(clock.liveElapsed ?? projected, projected) };
}

export function ChatTurnProgress({
  chat, running, disconnected, planning, goalTitle, offer, needsAnswer, cancel,
  detailsOpen, onOpenDetails, onCloseDetails, onSupplement,
}: {
  chat: ChatOut;
  running: boolean;
  disconnected: boolean;
  planning: boolean;
  goalTitle?: string;
  offer?: ChatGoalOffer;
  needsAnswer: boolean;
  onSupplement?: () => void;
  cancel?: ReactNode;
  detailsOpen: boolean;
  onOpenDetails: () => void;
  onCloseDetails: () => void;
}) {
  const [{ now, observed, liveElapsed }, setClock] = useState<TurnClock>(() => ({
    now: performance.now(), observed: null,
  }));
  useEffect(() => {
    const sampledAt = performance.now();
    setClock(prior => advanceClock({
      ...prior, observed: observe(prior.observed, chat, running, disconnected, sampledAt),
    }, sampledAt));
  }, [chat, running, disconnected]);
  useEffect(() => {
    if (!running) return;
    const timer = window.setInterval(() => {
      const tick = performance.now();
      setClock(prior => advanceClock(prior, tick));
    }, 1000);
    return () => window.clearInterval(timer);
  }, [running]);

  if (!running && chat.stage === 'idle' && !chat.usage && !offer && !needsAnswer && !observed?.activeObserved && !(planning && onSupplement)) return null;

  const activity = running ? chat.activity : undefined;
  const usage = !running && chat.stage === 'idle' ? chat.usage : undefined;
  const phase = activity?.phase || chat.stage || 'responding';
  const turnHasText = chatTurnEntries(chat).some(entry => entry.kind === 'assistant' && !entry.detail && entry.text.trim());
  const bytes = activity?.response_bytes;
  const sinceObserved = observed ? Math.max(0, now - observed.sampledAt) : 0;
  const stale = running && (disconnected || sinceObserved > snapshotFreshnessMs);
  const live = running && !stale;
  const elapsed = live ? liveElapsed ?? observed?.elapsed : observed?.elapsed;
  const eventAge = observed?.eventAge;
  const measuredDuration = validDuration(usage?.elapsed_ms) && usage.elapsed_ms > 0 ? usage.elapsed_ms : undefined;
  const tokens = [
    positiveCount(usage?.prompt_tokens) && `输入 ${usage.prompt_tokens}`,
    positiveCount(usage?.completion_tokens) && `输出 ${usage.completion_tokens}`,
    positiveCount(usage?.total_tokens) && `合计 ${usage.total_tokens}`,
  ].filter(Boolean).join(' / ');
  const tokenRate = turnHasText && measuredDuration && positiveCount(usage?.completion_tokens)
    ? decimalRate(usage.completion_tokens * 1000 / measuredDuration) : undefined;
  const planCounts = [
    offer?.steps?.length ? `${offer.steps.length} 个步骤` : '',
    offer?.assertions?.length ? `${offer.assertions.length} 项检查` : '',
  ].filter(Boolean).join('、');
  const response = chat.stage === 'cancelled' ? (turnHasText ? '已停止接收，部分正文仍在对话中。' : '已停止接收，本轮没有可见正文。')
    : chat.stage === 'failed' ? '未完成，请查看本轮提示。'
    : chat.stage === 'closed' ? '会话已关闭。'
    : stale ? '暂时读不到最新状态。'
    : running ? turnHasText ? '已有正文，可在对话中查看。'
      : positiveCount(bytes) ? '已收到模型返回，正文尚未显示。' : '尚未收到本步模型返回。'
    : offer ? `顾问已回复，方案已返回${planCounts ? `，包含${planCounts}` : ''}，待核对并单独批准执行。`
    : needsAnswer ? '顾问需要你补充信息。'
    : planning && turnHasText ? '顾问已回复，尚未取得可核对的方案。没有启动执行。'
    : turnHasText ? '顾问已回复，可在对话中查看。' : '本轮未留下可见答复。';

  const title = planning ? '方案拟定进度' : '本轮对话进度';
  const label = stale ? '暂未同步' : labelForPhase(phase, activity);
  const model = chat.agent_ref === CHAT_AGENT_REF_L3_MODEL ? activity?.agent_name || usage?.model : undefined;
  const liveRate = live && phase === 'receiving_model' && observed?.phase === phase &&
    observed.step === (activity?.step ?? 0) &&
    observed.rate && validDuration(eventAge) && eventAge + sinceObserved < snapshotFreshnessMs
    ? byteRate(observed.rate) : undefined;
  const finishedRate = !running && chat.stage === 'idle' && turnHasText && observed?.lastRate
    ? byteRate(observed.lastRate) : undefined;

  const metrics = (
    <dl className="chat-progress-metrics">
        {measuredDuration ? <div><dt>模型请求用时</dt><dd>{(measuredDuration / 1000).toFixed(1)} 秒</dd></div>
          : elapsed !== undefined ? <div><dt>{live ? '本轮已用时' : '最近已确认用时'}</dt><dd>{duration(elapsed)}</dd></div>
          : running ? <div><dt>本轮已用时</dt><dd>等待计时数据</dd></div> : null}
        {running ? (
          <div><dt>{validDuration(eventAge) ? '最近活动' : '最近同步'}</dt>
            <dd>{stale || !observed ? '暂不可用' : duration((validDuration(eventAge) ? eventAge : 0) + sinceObserved) + '前'}</dd></div>
        ) : null}
        {live && positiveCount(bytes) ? <div><dt>本步响应</dt><dd>{bytes.toLocaleString('zh-CN')} B</dd></div> : null}
        {liveRate ? <div><dt>模型返回接收速率</dt><dd>{liveRate}</dd></div> : null}
        {tokens ? <div><dt>模型用量（token）</dt><dd>{tokens}</dd></div> : null}
        {tokenRate ? <div><dt>平均输出（含等待）</dt><dd>{tokenRate} token/s</dd></div> : null}
        {finishedRate ? <div><dt>最近一次接收速率</dt><dd>{finishedRate}</dd></div> : null}
    </dl>
  );

  return (
    <>
      <section className="chat-progress" aria-label={title}>
        <div className="chat-progress-head">
          <div className="chat-progress-heading">
            <strong>{title}</strong>
            <span className="chat-progress-status" role="status">
              <span className={`status-dot ${chat.stage === 'idle' ? '' : 'warn'}`} aria-hidden="true" />
              {label}
            </span>
          </div>
          {cancel}
        </div>
        <p className="chat-progress-summary">{response}</p>
        {planning && chat.stage === 'idle' && !running && !stale && !offer && !needsAnswer && turnHasText &&
          <details>
            <summary>查看待补齐的方案内容</summary>
            <ul>
              <li>交付项和实施步骤需有可核对的清单。</li>
              <li>入口、交付文件和改动范围需要与原目标对应。</li>
              <li>验收方式需说明可独立执行的检查。</li>
            </ul>
            <p>原回复保留在下方。补齐只向同一顾问请求缺项，可能产生模型费用。</p>
            {onSupplement && <button className="btn btn-sm" type="button" onClick={onSupplement}>请顾问补齐缺项</button>}
          </details>}
        {metrics}
        <button
          type="button"
          className="btn btn-sm"
          aria-haspopup="dialog"
          onClick={event => {
            event.currentTarget.focus({ preventScroll: true });
            onOpenDetails();
          }}
        >
          本轮进度详情
        </button>
      </section>
      <NativeDialog open={detailsOpen} title="本轮进度详情" onClose={onCloseDetails} className="wb-detail-dialog" size="wide">
        <p role="status">{label}</p>
        {metrics}
        {goalTitle ? <p>当前目标「{goalTitle}」。{planning ? '顾问根据目标拟案，执行需另行批准。' : ''}</p> : null}
        {model ? <p>本轮独立模型 {model}</p> : null}
        {liveRate || finishedRate ? <p>接收速率按后台两次有效响应字节增量与事件时间计算。</p> : null}
        <p>以下是本页观察到的状态，刷新后不会恢复。</p>
        {observed?.trace.length ? <ol className="wb-turn-timeline">
          {observed.trace.map(({ label: item, elapsed: time }, index) => (
            <li key={index}>{item}{time !== undefined ? <small> · 观察于本轮 {duration(time)}</small> : null}</li>
          ))}
        </ol> : null}
      </NativeDialog>
    </>
  );
}
