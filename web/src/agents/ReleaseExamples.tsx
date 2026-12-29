import { type MouseEvent, useEffect, useId, useLayoutEffect, useRef, useState } from 'react';
import { NativeDialog } from '../components/NativeDialog';
import examples from './release-examples.json';
import './release-examples.css';

const { retail, coding } = examples;
const eventLabels: Record<string, string> = {
  start: '起跑',
  'checkpoint-1': '检查点一',
  'checkpoint-2': '检查点二',
  forward: '正向过线',
  reverse: '逆向过线',
};
const stockLabels: Record<string, string> = { out_of_stock: '缺货', in_stock: '有货' };
const queryLabels: Record<string, string> = { select: '查尺码和库存', review: '复核库存与报价' };
const retailTurnLabel = (index: number) => index === 0 ? '买家首问' : '买家追问';

function RetailPreview() {
  const first = retail.turns[0];
  return (
    <dl className="release-example-dialogue">
      <dt>顾客问</dt>
      <dd><blockquote>{first.input}</blockquote></dd>
      <dt>TEDA 的回复草稿</dt>
      <dd><blockquote>{first.draft}</blockquote></dd>
    </dl>
  );
}

function CodingPreview() {
  return (
    <>
      <p className="release-example-preview-rule">按顺序通过两个检查点，再正向过线才算一圈。</p>
      <dl className="release-example-results">
        {coding.checks.map(({ name, actual }) => (
          <div key={name}>
            <dt>{name}</dt>
            <dd><strong>{actual.laps} 圈</strong><span>{actual.seconds} 秒</span></dd>
          </div>
        ))}
      </dl>
    </>
  );
}

const cards = {
  'example-retail': {
    label: '云影连衣裙售前',
    category: '客服',
    result: `${retail.selected.color}色 ${retail.selected.size} 码可售，单价 ${retail.selected.priceFen / 100} 元`,
    Preview: RetailPreview,
  },
  'example-coding': {
    label: '太空飞车计圈',
    category: '软件开发',
    result: `${coding.checks.length} 条轨迹通过，漏点与逆向过线均不计圈`,
    Preview: CodingPreview,
  },
} as const;

type ExampleId = keyof typeof cards;
const cardIds: readonly ExampleId[] = ['example-retail', 'example-coding'];

type ExamplePage =
  | { kind: 'list' }
  | { kind: 'overview'; id: ExampleId }
  | { kind: 'retail-turn'; index: number }
  | { kind: 'coding-trace'; index: number }
  | { kind: 'coding-file' };

type ReadingPosition = { button: HTMLButtonElement; scrollTop: number };
type PageFrame = { page: ExamplePage; returnTo?: ReadingPosition };
const listFrame: PageFrame = { page: { kind: 'list' } };

function pageTitle(page: ExamplePage): string {
  switch (page.kind) {
    case 'list': return '发布示例';
    case 'overview': return cards[page.id].label;
    case 'retail-turn': return retailTurnLabel(page.index);
    case 'coding-trace': return '计圈轨迹与验证结果';
    case 'coding-file': return coding.filename;
  }
}

function ExampleCard({ id, featured, modalList, onOpen, onHide }: {
  id: ExampleId;
  featured: boolean;
  modalList: boolean;
  onOpen: (page: ExamplePage, button: HTMLButtonElement) => void;
  onHide: (id: ExampleId) => void;
}) {
  const { label, category, result, Preview } = cards[id];
  const headingId = useId();
  const detailButton = useRef<HTMLButtonElement>(null);

  function openDetails(button: HTMLButtonElement) {
    button.focus({ preventScroll: true });
    onOpen({ kind: 'overview', id }, button);
  }

  function openFromCard(event: MouseEvent<HTMLElement>) {
    if (!(event.target instanceof Element) ||
      event.target.closest('button, a, input, select, textarea, summary, label, [contenteditable]')) return;
    const selection = window.getSelection();
    if (selection?.rangeCount && !selection.isCollapsed &&
      selection.getRangeAt(0).intersectsNode(event.currentTarget)) return;
    if (detailButton.current) openDetails(detailButton.current);
  }

  return (
    <article className="release-example-card" aria-labelledby={headingId} onClick={openFromCard}>
      <div className="release-example-header">
        <span className="release-example-category"><span>离线样例</span>{category}</span>
        <button type="button" aria-label={`隐藏示例「${label}」`}
          onClick={() => onHide(id)}>隐藏</button>
      </div>
      <h3 id={headingId}>{label}</h3>
      {featured ? <Preview /> : <p className="release-example-result">{result}</p>}
      <button type="button" className="btn btn-ghost btn-sm release-example-detail" ref={detailButton}
        aria-label={`详情 · ${label}`} aria-haspopup={modalList ? undefined : 'dialog'}
        onClick={event => openDetails(event.currentTarget)}>详情</button>
    </article>
  );
}

function ExampleSource({ story }: { story: typeof retail.story }) {
  return <p className="release-example-source">离线样例 · {story.case} · <code>{story.path}</code></p>;
}

function RetailTurn({ index }: { index: number }) {
  const turn = retail.turns[index];
  const [copyStatus, setCopyStatus] = useState('');

  async function copyDraft() {
    try {
      await navigator.clipboard.writeText(turn.draft);
      setCopyStatus('回复草稿已复制。');
    } catch {
      setCopyStatus('无法写入剪贴板，可以选中草稿手动复制。');
    }
  }

  return (
    <>
      <h3>买家原话</h3>
      <blockquote>{turn.input}</blockquote>
      <h3>待客服确认的回复草稿</h3>
      <blockquote>{turn.draft}</blockquote>
      <button type="button" className="btn btn-sm" onClick={copyDraft}>复制回复草稿</button>
      <p role="status">{copyStatus}</p>
      <h3>查货理由与复核</h3>
      <p>{index === 0
        ? '根据净尺寸查适用的尺码，再按买家允许的颜色和预算核对库存与报价。'
        : '买家追问有库存的颜色和尺码。沿用上一轮确认的净尺寸、预算和换色条件，核对原草稿中的规格。'}</p>
      <ol className="release-example-steps">
        {turn.checks.map(check => (
          <li key={check.id}>
            <strong>{queryLabels[check.purpose] ?? check.purpose}</strong>
            <p className="release-example-source">{check.source} · {check.revision} · {check.id}</p>
            <ul>
              {check.observations.map(item => (
                <li key={item.sku}>
                  {item.style} {item.color}色 {item.size} 码 · {stockLabels[item.state] ?? item.state}
                  {' · '}{item.guide} 胸围 {item.band.chest.join('–')} 厘米、腰围 {item.band.waist.join('–')} 厘米
                </li>
              ))}
            </ul>
          </li>
        ))}
      </ol>
      <h3>权限核对记录</h3>
      <ul>{retail.denials.map(denial => <li key={denial}>{denial}</li>)}</ul>
      <ExampleSource story={retail.story} />
    </>
  );
}

function CodingTrace({ initialIndex, onOpen }: { initialIndex: number; onOpen: (page: ExamplePage, button: HTMLButtonElement) => void }) {
  const [index, setIndex] = useState(initialIndex);
  const check = coding.checks[index];
  const { expected, actual } = check;
  const passed = actual.laps === expected.laps && actual.seconds === expected.seconds;
  return (
    <>
      <div className="ag-prompt-actions" role="group" aria-label="查看验证轨迹">
        {coding.checks.map(({ name }, checkIndex) => (
          <button type="button" key={name} className="ag-btn" aria-pressed={checkIndex === index}
            onClick={() => setIndex(checkIndex)}>{name}</button>
        ))}
        <button type="button" className="ag-btn"
          onClick={event => onOpen({ kind: 'coding-file' }, event.currentTarget)}>查看文件 {coding.filename}</button>
      </div>
      <div aria-live="polite">
        <h3>{check.name}</h3>
        <p>预期 {expected.laps} 圈、{expected.seconds} 秒。实测 {actual.laps} 圈、{actual.seconds} 秒。{passed ? '验证通过。' : '验证未通过。'}</p>
        <p>首个不符点 · {passed ? '无' : actual.laps !== expected.laps ? '圈数' : '用时'}。本记录不计入当前项目。</p>
        <ol className="release-example-steps">
          {check.trace.map(event => <li key={event.atMs}>{event.atMs / 1000} 秒 · {eventLabels[event.kind] ?? event.kind}</li>)}
        </ol>
      </div>
      <ExampleSource story={coding.story} />
    </>
  );
}

function ExampleOverview({ id, onOpen }: {
  id: ExampleId;
  onOpen: (page: ExamplePage, button: HTMLButtonElement) => void;
}) {
  if (id === 'example-retail') {
    return (
      <>
        <p>示例店铺售前。{cards[id].result}。</p>
        <ul className="release-example-materials">
          {retail.turns.map((turn, index) => (
            <li key={turn.input}>
              <button type="button" className="btn btn-ghost btn-sm"
                onClick={event => onOpen({ kind: 'retail-turn', index }, event.currentTarget)}>
                查看{retailTurnLabel(index)}
              </button>
              <blockquote>{turn.input}</blockquote>
            </li>
          ))}
        </ul>
        <ul className="release-example-steps">
          {retail.denials.map(denial => <li key={denial}>{denial}</li>)}
        </ul>
        <ExampleSource story={retail.story} />
      </>
    );
  }
  return (
    <>
      <h3>用户原话</h3>
      <blockquote>{coding.input}</blockquote>
      <p>在临时工程中以 TEDA 的目标验收器复跑发布候选。比赛用时来自输入轨迹。</p>
      <ul className="release-example-materials">
        {coding.checks.map(({ name, actual }, index) => (
          <li key={name}>
            <button type="button" className="btn btn-ghost btn-sm"
              onClick={event => onOpen({ kind: 'coding-trace', index }, event.currentTarget)}>查看{name}</button>
            <span>{actual.laps} 圈 · {actual.seconds} 秒</span>
          </li>
        ))}
      </ul>
      <button type="button" className="btn btn-sm"
        onClick={event => onOpen({ kind: 'coding-file' }, event.currentTarget)}>查看文件 {coding.filename}</button>
      <ExampleSource story={coding.story} />
    </>
  );
}

export function ReleaseExamples({ hasRealProjects, removedIds, onHide, featured = false, onClose, hidden = [], onRestore }: {
  hasRealProjects: boolean;
  removedIds: readonly string[];
  hidden?: readonly string[];
  onRestore?: (id?: ExampleId) => void;
  onHide: (id: string, label: string) => void;
  featured?: boolean;
  onClose?: () => void;
}) {
  const headingId = useId();
  const headingRef = useRef<HTMLHeadingElement>(null);
  const pagesRef = useRef<HTMLDivElement>(null);
  const restorePosition = useRef<ReadingPosition | null>(null);
  const [stack, setStack] = useState<PageFrame[]>([listFrame]);
  const [exit, setExit] = useState(false);
  const [lastHidden, setLastHidden] = useState<ExampleId>();
  const visibleIds = cardIds.filter(id => !removedIds.includes(id));
  const modalList = Boolean(onClose);
  const overview = stack[1]?.page;
  const overviewRemoved = overview?.kind === 'overview' && !visibleIds.includes(overview.id);
  const frames = overviewRemoved ? [listFrame] : stack;
  const current = frames[frames.length - 1].page;
  const inlineList = !modalList && !hasRealProjects && visibleIds.length > 0;
  const open = !exit && (modalList || (inlineList && frames.length > 1));

  function openPage(page: ExamplePage, button: HTMLButtonElement) {
    setStack([...frames, {
      page,
      returnTo: { button, scrollTop: pagesRef.current?.closest('.dialog-body')?.scrollTop ?? 0 },
    }]);
  }

  function goBack() {
    if (frames.length === 1) {
      setExit(true);
      return;
    }
    restorePosition.current = frames[frames.length - 1].returnTo ?? null;
    setStack(frames.slice(0, -1));
  }

  function hide(id: ExampleId) {
    setLastHidden(id);
    onHide(id, cards[id].label);
  }

  useLayoutEffect(() => {
    const position = restorePosition.current;
    restorePosition.current = null;
    const body = pagesRef.current?.closest('.dialog-body');
    const dialog = body?.closest('dialog[open]');
    if (!body || !dialog) return;
    const target = position?.button.isConnected ? position.button
      : dialog.querySelector<HTMLElement>('[data-dialog-initial-focus]');
    target?.focus({ preventScroll: true });
    body.scrollTop = position?.scrollTop ?? 0;
  }, [current]);

  useEffect(() => {
    if (overviewRemoved) setStack([listFrame]);
  }, [overviewRemoved]);

  useEffect(() => {
    if (!exit || !onClose) return;
    onClose();

  }, [exit, onClose, onHide]);

  const list = (
    <section className="release-examples" aria-labelledby={headingId}>
      <div className="release-examples-heading">
        {modalList
          ? <p id={headingId}>示例店铺与离线代码验收，可查看记录和结果。</p>
          : <>
            <h2 id={headingId} ref={headingRef} tabIndex={-1}>{featured ? '看看 TEDA 怎么做' : '发布示例'}</h2>
            <p>离线样例，库存和价格来自示例店铺。不会发送消息或改动你的项目。</p>
          </>}
      </div>
      {hidden.length > 0 && onRestore && <div className="ag-prompt-actions">
        {lastHidden && hidden.includes(lastHidden) && <>
          <span role="status">已隐藏「{cards[lastHidden].label}」</span>
          <button type="button" className="ag-btn" onClick={() => onRestore(lastHidden)}>撤销隐藏</button>
        </>}
        <button type="button" className="ag-btn" onClick={() => onRestore()}>显示已隐藏样例</button>
      </div>}
      {visibleIds.length ? (
        <div className="release-examples-grid">
          {visibleIds.filter(id => !hidden.includes(id)).map(id => <ExampleCard key={id} id={id} featured={featured} modalList={modalList}
            onOpen={openPage} onHide={hide} />)}
        </div>
      ) : <p>示例已移除，可在回收站恢复。</p>}
    </section>
  );

  return (
    <>
      {inlineList && list}
      <NativeDialog open={open} title={pageTitle(current)} className="release-example-dialog"
        onClose={goBack} closeLabel={current.kind === 'list' ? '关闭' : frames.length > 2 ? '返回详情' : '返回示例'}
        fallbackFocusRef={headingRef}>
        <div ref={pagesRef}>
          {frames.slice(modalList ? 0 : 1).map(({ page }) => (
            <div className={page.kind === 'list' ? undefined : 'release-example-body'}
              hidden={page !== current} key={page.kind}>
              {page.kind === 'list' && list}
              {page.kind === 'overview' && <ExampleOverview id={page.id} onOpen={openPage} />}
              {page.kind === 'retail-turn' && <RetailTurn index={page.index} />}
              {page.kind === 'coding-trace' && <CodingTrace initialIndex={page.index} onOpen={openPage} />}
              {page.kind === 'coding-file' && <>
                <pre tabIndex={0} aria-label={`示例文件 ${coding.filename}`}><code>{coding.code}</code></pre>
                <ExampleSource story={coding.story} />
              </>}
            </div>
          ))}
        </div>
      </NativeDialog>
    </>
  );
}
