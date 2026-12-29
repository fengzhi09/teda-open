import { TimedMessage } from '../components/TimedMessage';
import { BrandLink } from '../components/BrandMark';
import { ResourceProvider, ResourceText } from '../resources/ResourceProvider';
import { ThemeToggle } from '../theme/ThemeToggle';
import { ModelResponse } from '../modelResponse/ModelResponse';
import { useDisplayContext } from '../dataDisplay/useDisplayContext';
import { useEffect, useRef, useState } from 'react';
import { isAuthExpiredError, isDeliveryResultUncertain, nextCommandId, normalizeProblemCode, WebAPIError } from '../api/client';
import type { TedaWebClient } from '../api/client';
import type {
  BoardGoal, ChatGoalOffer, BudgetQuote, GoalConversationBinding, GoalConversationOut,
  GoalConversationSendArgs, GoalConversationTurn,
} from '../api/types';
import { MessageComposer } from './MessageComposer';
import { QuoteBlock } from './Terminal';
import { goalDisplayTitle, isCurrentGoalOffer } from '../goalStart/reviewedGoal';

const PAGE_SIZE = 20;
const MAX_CONTEXT = 8;
const MAX_BYTES = 8192;
const statusLabel = { pending: '等待回执', completed: '已完成', failed: '未完成', unconfirmed: '执行结果未确认' };

export interface GoalConversationDraft {
  text: string;
  context?: string[];
  commandId?: string;
  sentText?: string;
}

export function GoalConversation({
  client, binding, goal, project, saved, onSave, onBack, backLabel = '返回看板', onWorkbench, onNew, onPlan, dataDisplayAllowed,
}: {
  client: TedaWebClient;
  binding: GoalConversationBinding;
  goal: BoardGoal;
  project: string;
  saved: GoalConversationDraft;
  onSave: (value: GoalConversationDraft) => void;
  onBack: () => void;
  backLabel?: string;
  onWorkbench?: () => void;
  onNew: () => void;
  onPlan?: (text: string, offer?: ChatGoalOffer, adviserReply?: string) => void;
  dataDisplayAllowed?: boolean;
}) {
  const [draft, setDraft] = useState(saved);
  const [turns, setTurns] = useState<GoalConversationTurn[]>([]);
  const [quote, setQuote] = useState<{ args: GoalConversationSendArgs; budget: BudgetQuote }>();
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const [authExpired, setAuthExpired] = useState(false);
  const dataDisplay = useDisplayContext(
    client, binding.expected_backend_instance_id, binding.expected_workspace_id,
    Boolean(dataDisplayAllowed && !authExpired), binding.goal_id, project,
  );
  const [more, setMore] = useState(false);
  const [after, setAfter] = useState(0);
  const request = useRef<AbortController | null>(null);
  const heading = useRef<HTMLHeadingElement>(null);
  const turnElements = useRef(new Map<string, HTMLElement>());
  const resultToReveal = useRef('');
  useEffect(() => {
    if (!resultToReveal.current) return;
    turnElements.current.get(resultToReveal.current)?.scrollIntoView?.({ block: 'nearest' });
    resultToReveal.current = '';
  }, [turns]);
  const [initialLoaded, setInitialLoaded] = useState(false);
  const revision = useRef(goal.spec_revision);
  revision.current = goal.spec_revision;

  function updateDraft(value: GoalConversationDraft) {
    onSave(value);
    setDraft(value);
  }

  function merge(incoming: GoalConversationTurn[]) {
    setTurns(previous => {
      const byCommand = new Map(previous.map(turn => [turn.command_id, turn]));
      for (const turn of incoming) byCommand.set(turn.command_id, turn);
      return [...byCommand.values()].sort((a, b) => a.sequence - b.sequence);
    });
  }

  function accept(out: GoalConversationOut) {
    if (out.instance_id !== binding.expected_backend_instance_id ||
      out.workspace_id !== binding.expected_workspace_id || out.goal_id !== binding.goal_id ||
      out.agent_ref !== binding.agent_ref || !Array.isArray(out.turns)) {
      throw new WebAPIError(409, 'BackendChanged', '项目、后台或顾问已变化，请重新打开原目标。');
    }
  }

  async function run(action: (signal: AbortSignal) => Promise<void>, failed?: (reason: unknown) => void) {
    if (request.current) return;
    const controller = new AbortController();
    request.current = controller;
    setError('');
    setBusy(true);
    try {
      await action(controller.signal);
    } catch (reason) {
      if (!controller.signal.aborted) {
        if (isAuthExpiredError(reason)) setAuthExpired(true);
        setError(isAuthExpiredError(reason) ? '会话已失效，请返回看板重新连接。' :
          reason instanceof Error ? reason.message : '连接中断，请核对原命令回执。');
        failed?.(reason);
      }
    } finally {
      if (request.current === controller) {
        request.current = null;
        setBusy(false);
      }
    }
  }

  function settle(turn: GoalConversationTurn) {
    if (turn.command_id !== draft.commandId || turn.status === 'pending') return;
    updateDraft({
      text: turn.status === 'completed' && draft.text === draft.sentText ? '' : draft.text,
      context: draft.context,
    });
  }

  function loadPage(cursor: number) {
    return run(async signal => {
      const out = await client.getGoalConversation({ ...binding, after_sequence: cursor, limit: PAGE_SIZE }, signal);
      if (signal.aborted) return;
      accept(out);
      if (cursor === 0) setTurns(out.turns);
      else merge(out.turns);
      setAfter(out.turns.at(-1)?.sequence ?? cursor);
      setMore(out.turns.length === PAGE_SIZE);
      setInitialLoaded(true);
      const submitted = out.turns.find(turn => turn.command_id === draft.commandId);
      if (submitted) settle(submitted);
    });
  }

  const pendingId = draft.commandId || turns.find(turn => turn.status === 'pending')?.command_id;
  function lookup(commandId: string) {
    return run(async signal => {
      const out = await client.getGoalConversation({ ...binding, command_id: commandId }, signal);
      if (signal.aborted) return;
      accept(out);
      const turn = out.turns.find(item => item.command_id === commandId);
      if (!turn) throw new Error('暂时没有此命令的回执。');
      if (turn.status !== 'pending') resultToReveal.current = turn.command_id;
      merge([turn]);
      settle(turn);
    });
  }

  useEffect(() => {
    heading.current?.focus();
    void loadPage(0);
    return () => {
      request.current?.abort();
      request.current = null;
    };
    // The board remounts this view on a project, instance, goal or adviser change.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);
  const pendingTurn = turns.find(turn => turn.command_id === pendingId);
  useEffect(() => {
    if (!pendingId || busy || authExpired || error || pendingTurn?.status !== 'pending') return;
    const timer = window.setTimeout(() => void lookup(pendingId), 1500);
    return () => window.clearTimeout(timer);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [pendingId, pendingTurn, busy, authExpired, error]);

  function send() {
    const args: GoalConversationSendArgs = {
      ...binding,
      command_id: nextCommandId('goal-turn'),
      goal_revision: goal.spec_revision,
      text: draft.text,
      context_command_ids: draft.context,
    };
    submit(args);
  }

  function submit(args: GoalConversationSendArgs) {
    if (request.current || authExpired || args.goal_revision !== revision.current) return;
    const submitted = { ...draft, commandId: args.command_id, sentText: args.text };
    updateDraft(submitted);
    setQuote(undefined);
    void run(async signal => {
      const out = await client.sendGoalConversation(args, signal);
      if (signal.aborted) return;
      accept(out);
      if (out.budget?.needs_confirmation && out.turns.length === 0) {
        updateDraft(draft);
        if (args.goal_revision === revision.current) setQuote({ args, budget: out.budget });
        return;
      }
      const turn = out.turns.find(item => item.command_id === args.command_id);
      if (!turn) throw new Error('未取得本轮回执，请核对原命令。');
      resultToReveal.current = turn.command_id;
      merge([turn]);
      if (turn.status !== 'pending') {
        updateDraft({ text: turn.status === 'completed' ? '' : args.text, context: draft.context });
      }
    }, reason => {
      const code = reason instanceof WebAPIError ? normalizeProblemCode(reason.code) : '';
      if (code === 'busy' || (code !== 'conflict' && !isAuthExpiredError(reason) && !isDeliveryResultUncertain(reason))) {
        updateDraft(draft);
      }
    });
  }

  function changeContext(context?: string[]) {
    setQuote(undefined);
    updateDraft({ ...draft, context });
  }

  const frozen = busy || Boolean(pendingId) || authExpired;
  const inputTooLong = new TextEncoder().encode(draft.text).length > MAX_BYTES;
  const quoteCurrent = quote && quote.args.goal_revision === goal.spec_revision;
  const usable = turns.filter(turn => turn.status === 'completed');
  const latestTurn = turns.at(-1);
  const currentOffer = latestTurn?.status === 'completed' && latestTurn.goal_revision === goal.spec_revision &&
    isCurrentGoalOffer(latestTurn.goal_offer, goal) ? latestTurn.goal_offer : undefined;
  return (
    <ResourceProvider client={client} workspaceId={binding.expected_workspace_id}>
    <section className="agt-term agt-goal-conversation" aria-label="原目标对话">
      <header className="agt-term-top">
        <div className="agt-term-id">
          <BrandLink />
          <div className="agt-term-heading">
            <h1 className="agt-term-title" ref={heading} tabIndex={-1}>原目标对话 · {goalDisplayTitle(goal)}</h1>
            <div className="agt-term-meta">{project} · {binding.agent_ref} · 规格 {goal.spec_revision}</div>
            {goal.objective && goal.objective.trim() !== goal.title.trim() && <div className="agt-term-meta">{goal.objective}</div>}
          </div>
        </div>
        <div className="agt-term-actions">
            <ThemeToggle />
          {onWorkbench ? <button type="button" className="agt-btn" onClick={() => currentOffer && onPlan ? onPlan('', currentOffer, latestTurn?.reply) : onWorkbench()}>打开原目标</button> : null}
          <button type="button" className="agt-btn" onClick={onBack}>{backLabel}</button>
          <button type="button" className="agt-btn agt-btn--primary" onClick={onNew}>新顾问会话</button>
        </div>
      </header>
      <div className="agt-term-main">
        <div className="agt-log" role="region" aria-label="原目标历史回执" tabIndex={0}>
          <div className="agt-log-inner">
            <div className="agt-term-actions">
              <button type="button" className="agt-btn" disabled={busy || authExpired} onClick={() => void loadPage(0)}>刷新历史</button>
              {more ? <button type="button" className="agt-btn" disabled={busy || authExpired} onClick={() => void loadPage(after)}>读取后续轮次</button> : null}
            </div>
            {initialLoaded && !turns.length ? <p className="agt-empty">此顾问暂无原目标对话回执。</p> : null}
            {turns.map(turn => (
              <article key={turn.command_id} className="agt-details" ref={element => {
                if (element) turnElements.current.set(turn.command_id, element);
                else turnElements.current.delete(turn.command_id);
              }}>
                <strong>轮次 {turn.sequence} · {statusLabel[turn.status] ?? turn.status} · 规格 {turn.goal_revision}</strong>
                {turn.input && <TimedMessage sender="你" at={turn.input_at}>
                  <div className="agt-entry-text"><ResourceText text={turn.input} /></div>
                </TimedMessage>}
                {turn.reply && <TimedMessage sender="顾问" at={turn.reply_at}>
                  <ModelResponse text={turn.reply} streaming={turn.status === 'pending'} dataDisplay={turn.status === 'completed' ? dataDisplay : undefined} />
                </TimedMessage>}
                <details className="agt-details">
                  <summary>上下文来源与回执</summary>
                  <div className="agt-receipt-meta">{turn.command_id}</div>
                  <ul>{turn.context_sources?.map(source => (
                    <li key={JSON.stringify([source.kind, source.source, source.ref, source.revision])}>
                      {source.source} · {source.ref} · 修订 {source.revision} · {source.reason}
                    </li>
                  ))}</ul>
                  {turn.run ? <div>运行 {turn.run.run_id} · 启动 {turn.run.guest_boot_id || '未知'} · 模型调用 {turn.run.model_calls}
                    {' · '}{turn.run.boundary_verified ? '边界已验证' : '边界未验证'} · {turn.run.stop_confirmed ? '已确认停止' : '停止未确认'}</div> : null}
                </details>
              </article>
            ))}
          </div>
        </div>
      </div>
      <footer className="agt-term-bottom">
        {error ? <p role="alert" className="agt-error-text">{error}</p> : null}
        {pendingId ? (
          <div className="agt-pending">
            <span role="status">等待核对命令 {pendingId}</span>
            <button type="button" className="agt-btn" disabled={busy || authExpired} onClick={() => void lookup(pendingId)}>核对原命令回执</button>
          </div>
        ) : null}
        {quoteCurrent ? (
          <div className="agt-pending">
            <QuoteBlock quote={quote.budget} />
            <button type="button" className="agt-btn agt-btn--pending" disabled={frozen || !quote.budget.approval_id}
              onClick={() => submit({ ...quote.args, budget_approval: quote.budget.approval_id })}>确认本次消息费用</button>
            <button type="button" className="agt-btn" onClick={() => setQuote(undefined)}>取消费用确认</button>
          </div>
        ) : null}
        <MessageComposer
          binding={JSON.stringify(binding)}
          draft={draft.text}
          controls={
            <fieldset className="agt-goal-context" disabled={frozen}>
              <legend>下条消息的上下文</legend>
              <button type="button" className="agt-btn" aria-pressed={draft.context === undefined} onClick={() => changeContext()}>最近 3 条回执</button>
              <button type="button" className="agt-btn" aria-pressed={draft.context?.length === 0} onClick={() => changeContext([])}>仅目标和标签</button>
              {usable.length ? <details className="agt-goal-context-picks">
                <summary>选择历史回执（{draft.context?.length ?? 0}/{MAX_CONTEXT}）</summary>
                {usable.map(turn => {
                  const checked = draft.context?.includes(turn.command_id) ?? false;
                  return <label key={turn.command_id} className="agt-field-row">
                    <input type="checkbox" checked={checked} disabled={!checked && (draft.context?.length ?? 0) >= MAX_CONTEXT}
                      onChange={() => changeContext(checked
                        ? draft.context?.filter(id => id !== turn.command_id)
                        : [...(draft.context ?? []), turn.command_id])} />
                    <span>轮次 {turn.sequence} · {turn.input?.slice(0, 80)}</span>
                  </label>;
                })}
              </details> : null}
            </fieldset>
          }
          readOnly={frozen}
          canSubmit={!frozen && !quoteCurrent && initialLoaded && Boolean(draft.text.trim()) && !inputTooLong}
          placeholder="向此顾问发送原目标消息"
          submitHint={inputTooLong ? '消息超过 8192 字节，草稿已保留。' : undefined}
          previewLabel={currentOffer ? '核对方案' : '规划此目标'}
          onPreview={!frozen && !quoteCurrent && !inputTooLong && onPlan
            ? () => onPlan(draft.text, currentOffer, currentOffer ? latestTurn?.reply : undefined) : undefined}
          onDraft={text => { setQuote(undefined); updateDraft({ ...draft, text }); }}
          onSend={send}
        />
      </footer>
    </section>
    </ResourceProvider>
  );
}
