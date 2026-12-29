import { useEffect, useId, useRef, useState } from 'react';
import { nextCommandId, type TedaWebClient } from '../api/client';
import type { BoardGoal, BoardOut, CapabilitiesOut, PresalesStatusOut, WebSessionOut } from '../api/types';
import { NativeDialog } from '../components/NativeDialog';
import { hasBoardFunction } from '../agents/useBoardProject';
import { PRESALES_SUIT_ID } from '../presalesWorkflow/presalesWorkflowUtils';
import { safeConsultationTitle } from '../presalesWorkflow/usePresalesConsultationController';
import { formatProblemNotice, isUncertainCommandError } from '../t55/pendingUtils';
import './saveGoal.css';

type Props = {
  client: TedaWebClient;
  session: WebSessionOut;
  caps?: CapabilitiesOut | null;
  projectName: string;
  words: string;
  source: string;
  consultation?: { title: string; store?: PresalesStatusOut | null };
  onClose: () => void;
  onSaved: (board: BoardOut, goal: BoardGoal) => void;
};

function storeKey(status?: PresalesStatusOut | null) {
  if (!status?.available || !status.formal_imported || status.synthetic || status.mode !== 'formal') return '';
  const { store, team, revision, source_digest } = status.materials;
  return store && team && revision && source_digest ? JSON.stringify([store, team, revision, source_digest]) : '';
}

// 这里只提取原话中的金额字面值。金额用途和是否算预算均由客服核对。
function amountsIn(words: string) {
  return [...new Set(Array.from(words.matchAll(/(?:[¥￥]\s*(\d{1,8}(?:\.\d{1,2})?)|(?<![\d.])(\d{1,8}(?:\.\d{1,2})?)\s*元)/gu),
    match => match[1] || match[2]))].slice(0, 4);
}

export function SaveGoalDialog({ client, session, caps, projectName, words, source, consultation, onClose, onSaved }: Props) {
  const formId = useId();
  const [board, setBoard] = useState<BoardOut>();
  const [topic, setTopic] = useState('');
  const [title, setTitle] = useState(() => consultation?.title || safeConsultationTitle(words));
  const [budget, setBudget] = useState('');
  const [manual, setManual] = useState('');
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const [retry, setRetry] = useState(0);
  const [uncertain, setUncertain] = useState(false);
  const [origin] = useState(() => ({ words, source, workspace: caps?.workspace?.workspace_id, session, store: storeKey(consultation?.store) }));
  const pending = useRef<{ id: string; topicId: string; payload: string } | null>(null);
  const request = useRef<AbortController | null>(null);
  const writable = hasBoardFunction(caps, 'ui.board.apply') && hasBoardFunction(caps, 'ui.board.get');
  const changed = !origin.workspace || caps?.workspace?.workspace_id !== origin.workspace ||
    session.instance_id !== origin.session.instance_id || session.csrf !== origin.session.csrf ||
    source !== origin.source || words !== origin.words || storeKey(consultation?.store) !== origin.store;
  const matches = (out: BoardOut | PresalesStatusOut) => out.instance_id === session.instance_id &&
    out.workspace?.workspace_id === origin.workspace && client.getSessionMeta()?.csrf === session.csrf;

  useEffect(() => {
    if (!writable || changed) return;
    const ctrl = new AbortController();
    setError('');
    client.getBoard({}, ctrl.signal).then(out => {
      if (ctrl.signal.aborted) return;
      if (!matches(out)) throw new Error('工程或会话已变化，请返回原会话重试。');
      setBoard(out);
      if (out.topics.length === 1 && !consultation) setTopic(out.topics[0].id);
    }).catch(problem => {
      if (!ctrl.signal.aborted) setError(formatProblemNotice(problem, '读取议题失败。'));
    });
    return () => { ctrl.abort(); request.current?.abort(); };
  }, [client, session.csrf, changed, writable, retry]);

  const suite = board?.suites.find(item => item.suite_id === PRESALES_SUIT_ID);
  const material = consultation?.store?.materials;
  const store = origin.store ? `${material?.store} / ${material?.team} · v${material?.revision}` : '门店待核对';
  const noTopic = board?.topics.length === 0;
  const newTopic = consultation ? '客服咨询' : '工程讨论';
  const blocked = !writable ? '当前工程没有保存目标的权限。' : changed ? '工程、门店或原文已变化，请返回原咨询重新核对。'
    : consultation && board && !suite ? '本工程未提供已授权的客服套件。' : '';
  const allowed = board && !blocked && title.trim() && words.trim() && (topic || noTopic) && (!consultation || budget);

  async function save() {
    if (!allowed || busy || request.current || !board) return;
    setError('');
    setBusy(true);
    const ctrl = new AbortController();
    request.current = ctrl;
    let submitted = false;
    try {
      if (!matches(board)) throw new Error('请返回原工程重新核对。');
      if (consultation && origin.store) {
        const status = await client.getPresalesStatus({ expected_backend_instance_id: session.instance_id }, ctrl.signal);
        if (!matches(status) || !status.writable || !status.suite_authorized || storeKey(status) !== origin.store) {
          throw new Error('门店版本或授权已变化，请返回原咨询重检资料。');
        }
      }
      const payload = {
        title: title.trim(), objective: words.trim(), note: source, save_as_draft: true,
        ...(consultation && suite ? { suite_id: suite.suite_id, suite_revision: suite.suite_revision,
          constraints: [`咨询来源门店 ${store}，执行前重新核对库存与授权。`, `顾客预算 · ${budget}`] } : {}),
      };
      const signature = JSON.stringify([topic, payload]);
      if (pending.current?.payload !== signature) {
        pending.current = { payload: signature, id: nextCommandId('save'), topicId: topic };
      }
      const cmd = pending.current;
      const apply = (action: string, command_id: string, args: object) => {
        ctrl.signal.throwIfAborted();
        if (!matches(board)) throw new Error('会话已变化，请重新核对。');
        submitted = true;
        return client.applyBoard({ action, command_id, expected_backend_instance_id: session.instance_id, ...args }, ctrl.signal);
      };
      if (!cmd.topicId) {
        const out = await apply('create_topic', cmd.id + '-topic', { title: newTopic });
        const id = out.receipt?.target_id;
        if (!matches(out) || !id || out.receipt?.command_id !== cmd.id + '-topic' || !out.topics.some(t => t.id === id)) {
          throw new Error('未核实新建议题回执，请重试核对。');
        }
        cmd.topicId = id;
      }
      const out = await apply('create_goal', cmd.id, { topic_id: cmd.topicId, ...payload });
      const goal = out.goals.find(item => item.id === out.receipt?.target_id);
      if (!matches(out) || out.receipt?.command_id !== cmd.id || out.receipt.operation !== 'create_goal' ||
          !goal || goal.topic_id !== cmd.topicId || goal.status !== 'draft' || goal.current_task || goal.runs?.length) {
        throw new Error('未核实目标草稿回执，请重试核对。');
      }
      if (!ctrl.signal.aborted) onSaved(out, goal);
    } catch (problem) {
      if (!ctrl.signal.aborted) {
        setUncertain(submitted && (isUncertainCommandError(problem) || problem instanceof TypeError ||
          (problem instanceof Error && problem.message.includes('回执'))));
        setError(formatProblemNotice(problem, '保存失败，原文已保留。'));
      }
    } finally {
      request.current = null;
      if (!ctrl.signal.aborted) setBusy(false);
    }
  }

  return <NativeDialog open title={consultation ? '存为客服目标' : '转为目标草稿'} onClose={onClose} closeDisabled={busy}
    footer={<>
      <button type="button" className="btn" disabled={busy} onClick={onClose}>取消</button>
      {!blocked && board && <button className="btn btn-primary" type="button" disabled={!allowed || busy} onClick={save}>
        {busy ? '保存中…' : uncertain ? '核对原保存回执' : '保存目标'}
      </button>}
    </>}>
    <div className="save-goal">
      <strong>{projectName} · {source}</strong>
      <span>保存为待规划目标。不会启动执行、发送消息或产生模型费用。</span>
      {blocked ? <p role="alert">{blocked}</p> : !board ? error ?
        <button className="btn" type="button" onClick={() => setRetry(value => value + 1)}>重新读取议题</button> :
        <p role="status">正在核对工程和议题…</p> :
        <fieldset disabled={busy || uncertain}>
          <legend>原话与归属</legend>
          <blockquote>{words}</blockquote>
          <label htmlFor={formId}>目标名（必填）</label>
          <input id={formId} className="field-input" required value={title} onChange={event => setTitle(event.target.value)} />
          {noTopic ? <p>保存时一并创建「{newTopic}」议题</p> : <fieldset>
            <legend>所属议题（必选）</legend>
            <div className="save-goal-choices">{board.topics.map(item =>
              <button className="btn" type="button" key={item.id} aria-pressed={topic === item.id} onClick={() => setTopic(item.id)}>{item.title}</button>)}</div>
          </fieldset>}
          {consultation && <>
            <strong>{suite?.name} · {store}</strong>
            <fieldset>
              <legend>顾客预算（必选，可待问）</legend>
              <div className="save-goal-choices">{[...amountsIn(words).flatMap(value => [`总计 ${value} 元`, `单件 ${value} 元`]), '待问顾客'].map(value =>
                <button key={value} type="button" className="btn" aria-pressed={budget === value} onClick={() => setBudget(value)}>{value}</button>)}</div>
              <details><summary>手动说明金额和用途</summary>
                <label htmlFor={formId + '-manual'}>预算说明</label>
                <input id={formId + '-manual'} value={manual} onChange={event => { setManual(event.target.value); setBudget(event.target.value.trim()); }} />
              </details>
            </fieldset>
          </>}
        </fieldset>}
      {error && <p role="alert">{error}</p>}
    </div>
  </NativeDialog>;
}
