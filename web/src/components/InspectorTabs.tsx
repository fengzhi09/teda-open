import { useId, useLayoutEffect, useRef, useState, type ReactNode } from 'react';
import './inspectorTabs.css';

export type InspectorSection = 'workbench-task-progress' | 'workbench-delivery-evidence'
  | 'workbench-interaction-tools' | 'workbench-suite';

const names = {
  summary: '概览', question: '待答', approval: '审批', reconcile: '待核对',
  suite: '套件', resources: '资源', execution: '执行与顾问', workspace: '工作区', billing: '账单',
  progress: '进度', plan: '计划', adjust: '调整', budget: '预算',
  review: '复核', evidence: '记录', checks: '验收', artifacts: '产物', retest: '复测',
  browser: '浏览器与桌面', reply: '客服草稿', store: '门店资料',
};
type Page = keyof typeof names;
const groups: { title: string; pages: Page[] }[] = [
  { title: '概览', pages: ['summary', 'question', 'approval', 'reconcile'] },
  { title: '配置', pages: ['suite', 'resources', 'execution', 'workspace', 'billing'] },
  { title: '任务', pages: ['progress', 'plan', 'adjust', 'budget'] },
  { title: '交付', pages: ['review', 'evidence', 'checks', 'artifacts', 'retest'] },
  { title: '工具', pages: ['browser', 'reply', 'store'] },
];

function Tabs({ label, prefix, items, active, select }: {
  label: string;
  prefix: string;
  items: string[];
  active: number;
  select: (index: number) => void;
}) {
  return <div className="inspect-tabs" role="tablist" aria-label={label}>
    {items.map((title, index) => (
      <button type="button" role="tab" key={title} id={prefix + index}
        aria-selected={active === index} tabIndex={active === index ? 0 : -1}
        onClick={() => select(index)}
        onKeyDown={event => {
          if (event.altKey || event.ctrlKey || event.metaKey) return;
          const next = event.key === 'ArrowRight' ? (index + 1) % items.length :
            event.key === 'ArrowLeft' ? (index + items.length - 1) % items.length :
            event.key === 'Home' ? 0 : event.key === 'End' ? items.length - 1 : -1;
          if (next < 0) return;
          event.preventDefault();
          document.getElementById(prefix + next)?.focus();
          select(next);
        }}>{title}</button>
    ))}
  </div>;
}

interface Props {
  pages: Partial<Record<Page, ReactNode>>;
  request?: { section?: InspectorSection } | null;
  autoReply?: boolean;
  status?: string;
  blocked: boolean;
  reviewPending: boolean;
  preferReview: boolean;
}

export function InspectorTabs({ pages, request, autoReply, status, blocked, reviewPending, preferReview }: Props) {
  const id = useId();
  const body = useRef<HTMLDivElement>(null);
  const hasGoal = Boolean(pages.summary);
  const visible = hasGoal ? groups.map(group => ({
    ...group, pages: group.pages.filter(page => pages[page]),
  })).filter(group => group.pages.length) :
    (['workspace', 'execution', 'reply', 'store'] as Page[]).filter(page => pages[page])
      .map(page => ({ title: names[page], pages: [page] }));
  const pending = hasGoal ? visible[0]?.pages.find(page => page !== 'summary') : undefined;
  const first = pending ?? (preferReview && pages.review ? 'review' : visible[0]?.pages[0] ?? 'workspace');
  const [choice, setChoice] = useState<Page>(first);
  const active = pages[choice] ? choice : first;
  const primary = visible.findIndex(group => group.pages.includes(active));
  const group = visible[primary];
  const secondary = group?.pages.indexOf(active);
  const last = useRef(new Map<string, Page>());
  const select = (page: Page) => {
    const parent = visible.find(item => item.pages.includes(page));
    if (!parent) return;
    last.current.set(parent.title, page);
    setChoice(page);
    if (body.current) body.current.scrollTop = 0;
  };

  // 工程快捷入口只在跳转时定位；后续读回执或用户改签都不强制切回。
  useLayoutEffect(() => {
    const section = request?.section;
    if (autoReply) setChoice('reply');
    else if (section === 'workbench-interaction-tools') setChoice('browser');
    else if (section === 'workbench-delivery-evidence') setChoice(preferReview ? 'review' : 'evidence');
    else if (section === 'workbench-task-progress') setChoice('progress');
    else if (section === 'workbench-suite') setChoice('suite');
  }, [request, autoReply]);

  useLayoutEffect(() => {
    if (body.current) body.current.scrollTop = 0;
  }, [active]);

  if (!group) return <div role="status" className="inspector-section">暂未读取到详情。</div>;

  const mainId = id + '-main-';
  const subId = id + '-sub-';
  return <>
    {(status || blocked || pending) && <div className="inspect-status">
      {status && <span className="badge accent">{status}</span>}
      {blocked && <button type="button" onClick={() => select('execution')}>执行未就绪 ›</button>}
      {pending ? <button type="button" onClick={() => select(pending)}>待处理 · {names[pending]} ›</button>
        : reviewPending && pages.review && <button type="button" onClick={() => select('review')}>待复核 ›</button>}
    </div>}
    <Tabs label={hasGoal ? '目标详情分区' : '工作区详情分区'} items={visible.map(g => g.title)}
      active={primary} prefix={mainId} select={index => {
        const target = visible[index];
        const previous = last.current.get(target.title);
        select(previous && target.pages.includes(previous) ? previous : target.pages[0]);
      }} />
    <div className="inspect-group" role={group.pages.length > 1 ? 'tabpanel' : undefined}
      aria-labelledby={group.pages.length > 1 ? mainId + primary : undefined}>
      {group.pages.length > 1 && <Tabs label={group.title + '分区'} prefix={subId}
        items={group.pages.map(key => names[key])} active={secondary} select={index => select(group.pages[index])} />}
      <div className="wb-inspector-body" ref={body} tabIndex={0}
        role="tabpanel" aria-labelledby={group.pages.length > 1 ? subId + secondary : mainId + primary}>
        {Object.entries(pages).map(([key, contents]) => contents
          ? <div key={key} hidden={active !== key} className="inspect-page">{contents}</div> : null)}
      </div>
    </div>
  </>;
}
