import { useEffect, useLayoutEffect, useRef, useState, useSyncExternalStore } from 'react';
import { DeskChannel, type DeskState, type Generate, type SendMode } from './channel';
import { questions } from './examples';
import './desk.css';

const buyers = { A: '小晴', B: '小林' };
const modes: Record<SendMode, string> = { manual: '仅填充', delayed: '填充后 5 秒自动发送', direct: '直接发送' };
const outcomes = { normal: '正常', slow: '慢响应', timeout: '超时' };
const seconds = (ms: number) => (Math.max(0, ms) / 1000).toFixed(2) + ' 秒';
const clock = new Intl.DateTimeFormat('zh-CN', { timeStyle: 'medium', hour12: false });

interface Props {
  model?: string;
  generate: Generate;
}

export function CustomerDesk({ model, generate }: Props) {
  const [channel] = useState(() => new DeskChannel(generate));
  const state = useSyncExternalStore(channel.subscribe, channel.getSnapshot);
  const { buyer, mode, phase, receipts, pendingIds, result, sendAt } = state;
  const buyerName = buyers[buyer as keyof typeof buyers];
  const [inputs, setInputs] = useState<Record<string, string>>({});
  const [candidate, setCandidate] = useState<SendMode>();
  const editor = useRef<HTMLTextAreaElement>(null);
  const incoming = inputs[buyer] ?? '';
  const exceedsLimit = new TextEncoder().encode(incoming).length > 512;
  const lastQuestion = state.messages.filter(m => m.from === 'buyer').at(-1);
  const latest = receipts.at(-1);
  const waiting = pendingIds.length > 0;
  const inReview = phase === 'countdown';
  const direct = mode !== 'manual';
  const remaining = Math.ceil(((sendAt ?? state.now) - state.now) / 1000);
  const onHold = phase === 'manual';

  // 关闭或换目标前同步撤销。已填稿必须完整进入可视区，才允许开始五秒复核。
  useLayoutEffect(() => () => {
    if (channel.getSnapshot().phase !== 'idle') channel.stop();
  }, [channel]);
  useEffect(() => {
    const field = editor.current;
    if (!field || mode !== 'delayed' || (phase !== 'ready' && phase !== 'countdown')) return;
    const bounds = field.getBoundingClientRect();
    if (phase === 'ready' && (bounds.top < 90 || bounds.bottom > innerHeight - 100)) {
      field.scrollIntoView({ block: 'center' });
    }
    const watch = new IntersectionObserver(entries => {
      if (entries[0].intersectionRatio < 0.99) {
        if (channel.getSnapshot().phase === 'countdown') channel.cancel();
      } else if (phase === 'ready') {
        channel.visible();
      }
    }, { threshold: [0, 0.99] });
    watch.observe(field);
    return () => watch.disconnect();
  }, [channel, phase, mode, buyer]);

  function selectMode(next: SendMode) {
    if (next === 'manual') {
      setCandidate(undefined);
      channel.setMode(next);
      return;
    }
    if (next === mode) return;
    if (direct) channel.setMode('manual');
    setCandidate(next);
  }

  function receive(text: string) {
    if (!text.trim()) return;
    setCandidate(undefined);
    channel.getMessage(text.trim());
  }

  return <div className="desk">
    <header className="desk-header">
      <div>
        <span className="desk-label">{model ? '本机拟稿 · ' + model : '离线 · 仅使用内置示例'}</span>
        <h2>客服工作台模板 <span>青禾女装</span></h2>
      </div>
      <div className="desk-buyers" role="group" aria-label="示例买家会话">
        {Object.entries(buyers).map(([id, name]) => <button type="button" key={id}
          aria-pressed={buyer === id} onClick={() => { setCandidate(undefined); channel.selectBuyer(id); }}>
          <span className="desk-avatar" aria-hidden="true">{name.slice(-1)}</span>{name}
        </button>)}
      </div>
      <span className="desk-muted">仅本页收发 · 不连接真实店铺</span>
    </header>

    <div className="desk-panes">
      <section className="desk-pane desk-customer" aria-label="示例买家端">
        <div className="desk-title"><h3>买家端 · {buyerName}</h3><span>咨询青禾女装</span></div>
        <div className="desk-product">
          <svg viewBox="0 0 56 56" aria-hidden="true"><rect width="56" height="56" rx="10" fill="#ffede3"/>
            <path d="M22 8q6 8 12 0l10 6-5 8-4-3-1 7 8 19q-14 6-28 0l8-19-1-7-4 3-5-8z" fill="#ae483e"/>
            <path d="M21 26h14m-10 2-4 16m9-16 3 16" stroke="#f3bfa8" fill="none" strokeWidth="1.5"/>
          </svg>
          <div><strong>D17 · 夏季连衣裙</strong><small>白色 / 红色　M 码</small></div>
          <strong>¥299</strong>
        </div>
        <Messages state={state} seller={false} buyer={buyerName} />
        <div className="desk-presets">
          <span>点选提问</span>
          {questions.map(([label, text]) => <button type="button" key={label} title={text} onClick={() => receive(text)}>{label}</button>)}
          <button type="button" onClick={() => { receive(questions[0][1]); receive(questions[1][1]); }}>连续追问</button>
          <button type="button" disabled={!lastQuestion} onClick={() => lastQuestion && channel.getMessage(lastQuestion.text, lastQuestion.id)}>重复投递</button>
        </div>
        <form className="desk-question" onSubmit={e => {
          e.preventDefault();
          if (!exceedsLimit) {
            receive(incoming);
            setInputs({ ...inputs, [buyer]: '' });
          }
        }}>
          <input type="text" aria-label="示例买家问题" placeholder="输入示例问题，请勿填写个人信息" value={incoming}
            onChange={event => setInputs({ ...inputs, [buyer]: event.target.value })} />
          <button className="desk-solid" disabled={!incoming.trim() || exceedsLimit}>提问</button>
          {exceedsLimit && <small role="alert">每条最多 512 字节，请缩短问题。</small>}
        </form>
      </section>

      <section className="desk-pane desk-staff" aria-label="渠道客服端">
        <div className="desk-title"><h3>客服端 · 回复{buyerName}</h3>
          <span>{waiting ? `${pendingIds.length} 条待回复` : '当前无待回复'}</span>
        </div>
        <div className="desk-modes" role="group" aria-label="本会话发送模式">
          {(Object.keys(modes) as SendMode[]).map(key => <button type="button" key={key} aria-pressed={mode === key}
            onClick={() => selectMode(key)}>{modes[key]}</button>)}
        </div>
        {candidate ? <div className="desk-confirm">
          <p>仅对{buyerName}新一轮提问，允许通过检查的草稿{candidate === 'direct' ? '立即发送' : '展示 5 秒后发送'}。切换买家或退出即停。</p>
          <button className="desk-solid" type="button" onClick={() => { channel.setMode(candidate); setCandidate(undefined); }}>确认授权</button>
          <button type="button" onClick={() => setCandidate(undefined)}>取消</button>
        </div> : <div className="desk-policy">
          <span>{mode === 'manual' ? '草稿不会自动发送' : mode === 'direct' ? '仅合规稿直发给' + buyerName : '编辑即停止本次自动发送'}</span>
          <button type="button" disabled={!direct && !waiting} onClick={() => channel.cancel()}>
            {inReview ? '取消自动发送' : '暂停自动处理'}
          </button>
        </div>}
        <Messages state={state} seller buyer={buyerName} />
        <div className={inReview ? 'desk-compose desk-counting' : 'desk-compose'}>
          <div className="desk-title">
            <label htmlFor="desk-reply">给{buyerName}的回复</label>
            {inReview && <strong role="timer">剩余 {Math.max(1, remaining)} 秒</strong>}
          </div>
          <textarea ref={editor} id="desk-reply" rows={3} value={state.draft} disabled={!waiting}
            placeholder={waiting ? '可直接接手，手动输入回复' : '买家提问后在此核对草稿'}
            onChange={e => { setCandidate(undefined); channel.edit(e.target.value); }} />
          <div className="desk-send">
            <p role="status">{state.note || '尚未收到问题。请从买家端发起咨询。'}</p>
            <button type="button" className="desk-solid"
              disabled={!waiting || !state.draft.trim() || inReview}
              onClick={() => { setCandidate(undefined); channel.sendMessage(); }}>手动发送</button>
          </div>
        </div>
      </section>
    </div>
    <footer className="desk-monitor">
      <div className="desk-stats">
        <div>本轮状态<strong>{waiting ? onHold ? '转人工' : '未发送' : latest ? '买家已收到' : '待咨询'}</strong></div>
        <div>合并问题<strong>{waiting ? pendingIds.length : latest?.messageIds.length ?? 0} 条</strong></div>
        <div>首次响应<strong>{receipts[0] ? seconds(receipts[0].waitMs) : '未收件'}</strong></div>
        <div>最近收件<strong>{latest ? outcomes[latest.level] + ' · ' + seconds(latest.waitMs) : '无回执'}</strong></div>
      </div>
      {result && <p>拟稿依据 · {result.model} · {result.profession ? result.profession.name + ' v' + result.profession.version : '内置约束'}
        {model && ` · ${seconds(result.elapsed_ms)} · ${result.total_tokens ?? '未知'} 词元`}</p>}
      <details key={buyer}><summary>收发回执与规则（{receipts.length}）</summary>
        <p>示例店铺 D17 白 M 缺货，红 M 有 3 件，单价 299 元。示例买家只会收到编辑框中的回复。关闭后不保存示例会话。</p>
        <p>连续消息等待 350 毫秒后合并。每轮从最早一问计时。5 秒内正常，超过 5 秒为慢响应，超过 8 秒转人工。每位买家 1 秒内至多一条，30 秒内相同回复不重发，全店 10 秒内最多 6 条。</p>
        <ol>{receipts.map(r => <li key={r.id}>{r.id} · {r.messageIds.join('、')} · {r.mode === 'manual' ? '手动发送' : modes[r.mode]}
          {r.filledAt !== undefined && ` · 填充 ${seconds(r.filledAt - r.receivedAt)}`} · 渠道发送 {seconds(r.elapsedMs)} · 买家收件 {seconds(r.waitMs)}（{outcomes[r.level]}）</li>)}</ol>
      </details>
    </footer>
  </div>;
}

function Messages({ state, seller, buyer }: { state: DeskState; seller: boolean; buyer: string }) {
  const list = useRef<HTMLDivElement>(null);
  useLayoutEffect(() => {
    const el = list.current;
    if (el) el.scrollTop = el.scrollHeight;
  }, [state.messages]);
  return <div className="desk-thread" ref={list} role="log" aria-label={seller ? '客服会话' : '买家会话'}>
    {!state.messages.length && <div className="desk-empty">
      <strong>{seller ? '等待买家提问' : '想问问这件衣服？'}</strong>
      {seller ? '只有实际发出的内容会出现在对方会话中。' : '试试询问白色 M 码，再追问能否换色。'}
    </div>}
    {state.messages.map(m => <div className="desk-message" data-self={seller === (m.from === 'seller')} key={m.id}>
      <small>{m.from === 'seller' ? '青禾女装' : buyer} · {clock.format(m.at)}
        {seller && m.from === 'buyer' && ` · ${m.id} · ${m.receiptId ? '已回复' : '待回复'}`}</small>
      <p>{m.text}</p>
    </div>)}
  </div>;
}
