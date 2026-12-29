import { TimedMessage } from '../components/TimedMessage';
import { ProjectPlanLink } from '../goalStart/ProjectPlanLink';
import { ModelResponse } from '../modelResponse/ModelResponse';
import { ResourceText, ResourceLinksDisabled } from '../resources/ResourceProvider';
import { useEffect, useRef, useState } from 'react';
import { nextCommandId, type TedaWebClient } from '../api/client';
import type { BoardGoal, ChatOut, ChatSendArgs, GoalsPlanResumeOut } from '../api/types';

interface Props {
  client: TedaWebClient;
  instanceId: string;
  workspaceId: string;
  goal: BoardGoal;
  instruction?: string;
  agent?: { ref: string; label: string };
  plan: GoalsPlanResumeOut | null;
  onPlan: (plan: GoalsPlanResumeOut | null) => void;
  onBoardChanged: () => Promise<unknown>;
  onOpenQuestion: (goal: BoardGoal) => void;
}

interface PlanningReply {
  instanceId: string;
  workspaceId: string;
  goalId: string;
  specRevision: number;
  revision: number;
  items: { kind: 'assistant' | 'status'; text: string; at?: string }[];
}

export function GoalPlanning({
  client, instanceId, workspaceId, goal, instruction, agent, plan, onPlan, onBoardChanged, onOpenQuestion,
}: Props) {
  const operation = useRef<AbortController | null>(null);
  const request = useRef<ChatSendArgs | undefined>(undefined);
  const [text, setText] = useState(instruction ?? '');
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const [chat, setChat] = useState<ChatOut | null>(null);
  const [reply, setReply] = useState<PlanningReply | null>(null);
  const q = goal.plan_question;
  const pending = goal.pending_question;
  const quote = chat?.budget?.needs_confirmation ? chat.budget : undefined;
  const canAsk = Boolean(agent && goal.suite && !pending);
  const replyCurrent = Boolean(reply && reply.instanceId === instanceId && reply.workspaceId === workspaceId &&
    reply.goalId === goal.id && reply.specRevision === goal.spec_revision &&
    (goal.revision === reply.revision ||
      (goal.revision === reply.revision + 1 && q?.plan_wait?.original_revision === reply.revision)));
  useEffect(() => () => operation.current?.abort(), []);

  async function run(action: (signal: AbortSignal) => Promise<void>) {
    if (operation.current) return;
    const controller = new AbortController();
    operation.current = controller;
    setBusy(true);
    setError('');
    try {
      await action(controller.signal);
    } catch (err) {
      if (!controller.signal.aborted) setError(err instanceof Error ? err.message : '规划请求失败。');
    } finally {
      operation.current = null;
      if (!controller.signal.aborted) setBusy(false);
    }
  }

  function ask(approval?: string) {
    if (!agent || !canAsk) return;
    const message = text.trim() || '请规划当前目标，并向我确认首轮的实施范围。';
    if (!approval && (request.current?.text !== message || request.current?.expected_goal_revision !== goal.revision)) {
      request.current = {
        command_id: nextCommandId('goal-plan'),
        conversation_ref: '',
        agent_ref: agent.ref,
        text: message,
        expected_backend_instance_id: instanceId,
        goal_id: goal.id,
        expected_goal_revision: goal.revision,
        plan_in_goal: true,
        supports_draft_question: true,
      };
    }
    const args = request.current;
    if (!args || args.expected_goal_revision !== goal.revision || args.agent_ref !== agent.ref) return;
    void run(async (signal) => {
      onPlan(null);
      setReply(null);
      let out = await client.sendChat({ ...args, budget_approval: approval }, signal);
      for (let poll = 0; ; poll += 1) {
        if (signal.aborted) return;
        if (out.instance_id !== instanceId) throw new Error('后台已切换，请重新打开原目标。');
        setChat(out);
        if (out.budget?.needs_confirmation) return;
        if ((out.stage !== 'starting' && out.stage !== 'responding') || !out.conversation_ref) break;
        if (poll >= 90) throw new Error('规划仍在进行，请刷新原目标查看问题。');
        await new Promise(resolve => window.setTimeout(resolve, 1000));
        if (signal.aborted) return;
        out = await client.getChat(out.conversation_ref, signal, { goalId: goal.id, supportsDraftQuestion: true });
      }
      if (out.stage === 'idle' && out.last_command_id && out.agent_ref &&
        out.last_command_id === args.command_id && out.agent_ref === args.agent_ref) {
        const items: PlanningReply['items'] = [];
        for (const entry of out.entries ?? []) {
          const text = (entry.text ?? '').trim();
          if (!text) continue;
          if (entry.kind === 'assistant' || entry.kind === 'status') items.push({ kind: entry.kind, text, at: entry.created_at });
        }
        if (items.length > 0) {
          setReply({
            instanceId,
            workspaceId,
            goalId: goal.id,
            specRevision: goal.spec_revision,
            revision: goal.revision,
            items,
          });
        }
      }
      request.current = undefined;
      await onBoardChanged();
      if (out.stage === 'failed' || out.stage === 'cancelled') {
        throw new Error(out.error || '本轮规划已结束，请重试。');
      }
    });
  }

  function resume() {
    if (!q || q.status !== 'answered' || q.goal_id !== goal.id || pending) return;
    void run(async (signal) => {
      onPlan(null);
      setReply(null);
      const out = await client.resumeGoalPlan(goal.id, q.id, q.question_revision, instanceId, signal);
      if (signal.aborted) return;
      if (out.instance_id !== instanceId || out.goal_id !== goal.id || out.question_id !== q.id ||
        out.question_revision !== q.question_revision || out.goal_revision !== goal.revision ||
        out.spec_revision !== goal.spec_revision || out.workspace?.workspace_id !== workspaceId ||
        out.suite_id !== goal.suite?.suite_id || out.suite_revision !== goal.suite?.suite_revision) {
        await onBoardChanged();
        throw new Error('目标、工作区或套件已经改变，请重新读取原目标。');
      }
      onPlan(out);
    });
  }

  return (
    <section className="goal-start-section goal-planning" aria-label="目标规划">
      <h4 className="goal-start-section-title">目标规划</h4>
      <p><strong>原目标</strong> <ResourceText text={goal.objective || '尚未记录目标正文。'} /></p>
      <strong>验收标准</strong>
      {goal.acceptance?.length ? (
        <ul>{goal.acceptance.map((item, index) => <li key={index}><ResourceText text={item} /></li>)}</ul>
      ) : <p>尚未记录可观察的验收标准。</p>}
      {pending ? (
        <div>
          <ModelResponse text={pending.prompt} />
          <button className="btn" type="button" onClick={() => onOpenQuestion(goal)}>答复原问题</button>
        </div>
      ) : null}
      {reply && replyCurrent && reply.items.length > 0 ? (
        <div className="goal-plan-reply">
          <p><strong>已收到规划回复</strong> · {plan ? '请核对方案，执行需单独授权。' : pending ? '请先答复原问题。' : '尚缺可核对的交付、执行范围与验收方式。'}</p>
          {reply.items.map((item, index) => (
            <TimedMessage key={`${item.at}:${index}`} at={item.at} sender={item.kind === 'assistant' ? '顾问' : '状态'}>
              {item.kind === 'assistant' ? <ModelResponse text={item.text} /> : <p>{item.text}</p>}
            </TimedMessage>
          ))}
        </div>
      ) : null}
      {!pending && q?.status === 'answered' ? (
        <button className="btn" type="button" disabled={busy} onClick={resume}>
          {plan ? '重新核对规划' : '继续规划'}
        </button>
      ) : null}
      {plan ? (
        <div className="goal-plan-result">
          <div><strong>原问题</strong><ModelResponse text={plan.question} /></div>
          <p>答复范围：<ResourceText text={[plan.answer.text, ...(plan.answer.options ?? []).map(option => option.label), plan.answer.custom_text].filter(Boolean).join('、')} /></p>
          {plan.suite_id === 'teda/coding' && (
            <p>通用编程适用于登记工程内的代码与检查。附加能力须有对应的登记和验收依据，缺少依据时仍待核验。</p>
          )}
          {plan.goal.required_checks?.length ? <ul aria-label="规划必验项">
            {plan.goal.required_checks.map(check => <li key={check.id}>
              {check.label} · 核验范围 {check.scope} · 验收器 {check.verifier_ref || '未登记'}
            </li>)}
          </ul> : null}
          {plan.execution?.reason && <ResourceLinksDisabled><ModelResponse text={plan.execution.reason} /></ResourceLinksDisabled>}
          <h5>如何核验</h5>
          {plan.execution?.combinations?.length ? <ul aria-label="已登记的工程与验收器组合">
            {plan.execution.combinations.map(combo => <li key={`${combo.workspace_ref}:${combo.verifier_ref}`}>
              {combo.workspace_label || combo.workspace_ref} · {combo.verifier_label || combo.verifier_ref}
              {combo.checks?.length ? <div>验收检查名称 {combo.checks.join('、')}</div> : null}
              <div>尚未记录具体核验方法。</div>
            </li>)}
          </ul> : <p>本次规划尚未记录可用的核验方法。</p>}
          <p><strong>实际证据</strong> 此处是规划回执。独立核验结果在交付复核时展示。</p>
          {(plan.execution?.gaps ?? []).map(gap => <ResourceLinksDisabled key={gap}><ModelResponse text={gap} /></ResourceLinksDisabled>)}
          <details>
            <summary>查看规划来源</summary>
            {plan.suggestion?.reason && <ResourceLinksDisabled><ModelResponse text={plan.suggestion.reason} /></ResourceLinksDisabled>}
            <p>目标规格 r{plan.spec_revision} · {plan.suite_id}@{plan.suite_revision}</p>
            <p>问题 {plan.question_id} · 委托 {plan.wait.delegation_id} · 等待点 {plan.wait.wait_point}</p>
            <p>规划摘要 {plan.plan_digest}</p>
            {plan.workflow?.manifest_digest && <p>工作流摘要 {plan.workflow.manifest_digest}</p>}
            <p>{plan.replayed ? '已取回原回执' : '已恢复规划'} · {plan.resumed_at}</p>
          </details>
        </div>
      ) : null}
      {canAsk && (
        <form className="goal-start-field" aria-label="给当前目标提问" method="post" onSubmit={event => {
          event.preventDefault();
          if (!busy && !quote) ask();
        }}>
          {agent?.ref === 'l3-model' ? (
            <ProjectPlanLink
              session={client.getSessionMeta?.() ?? null}
              instanceId={instanceId}
              workspaceId={workspaceId}
              goalId={goal.id}
              specRevision={goal.spec_revision}
            />
          ) : (
            null
          )}
          <label htmlFor="goal-plan-text">给当前目标的规划指令</label>
          <textarea name="instruction" id="goal-plan-text" rows={2} value={text} disabled={busy || Boolean(quote)}
            aria-describedby="goal-plan-agent"
            onChange={event => setText(event.target.value)}
            onKeyDown={event => {
              if (event.key === 'Enter' && (event.ctrlKey || event.metaKey) && !event.nativeEvent.isComposing) {
                event.preventDefault();
                event.currentTarget.form?.requestSubmit();
              }
            }} />
          <small id="goal-plan-agent">咨询渠道：{agent?.label}<br />需已选套件和可用顾问。开始规划会把指令和目标资料发给顾问，可能产生模型费用。是否另行确认取决于咨询预算设置。规划不授权执行。</small>
          <details className="goal-option-help">
            <summary>？ 目标规划帮助</summary>
            <p>未启用咨询预算，或满足小额自动通过条件时，指令会直接发送。需要确认时，可先核对参考估算或价格未知提示，再确认或取消。若有待答问题，请回到原目标答复后继续规划。</p>
          </details>
          <button className="btn" type="submit" disabled={busy || Boolean(quote)}>
            {q ? '发起新一轮规划' : '开始规划'}
          </button>
        </form>
      )}
      {!goal.suite && <p>请先选用此目标的预置套件。</p>}
      {goal.suite && !agent && !pending && <p>当前没有可用的规划咨询渠道。</p>}
      {quote && <div className="goal-start-field">
        <p>{quote.reason} {quote.known ? `参考估算 ${(quote.amount / 1_000_000).toLocaleString(undefined, { maximumFractionDigits: 6 })} ${quote.currency}` : ''}</p>
        <div>
          <button className="btn" type="button" disabled={busy}
            onClick={() => { setChat(null); request.current = undefined; }}>取消本次咨询</button>
          <button className="btn" type="button" disabled={busy || !quote.approval_id}
            onClick={() => ask(quote.approval_id)}>确认本次咨询费用</button>
        </div>
      </div>}
      <p role="status">{busy ? '正在核对原目标的规划…' : error}</p>
    </section>
  );
}
