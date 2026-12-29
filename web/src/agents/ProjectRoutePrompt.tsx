import { useEffect, useId, useRef, useState } from 'react';
import type { WebProjectRouteAdvice } from '../api/types';

const scoreFormat = new Intl.NumberFormat('en-US', { maximumFractionDigits: 2 });

export function routeAdviceSummary(advice?: WebProjectRouteAdvice) {
  if (advice?.confusion === undefined) return '';
  const score = `困惑度 ${scoreFormat.format(advice.confusion)}/100`;
  return `${score}（追问阈值 ${scoreFormat.format(advice.threshold)}）`;
}

export type Recipient = { kind: 'existing'; id: string; revision: number } | { kind: 'new' | 'consult' };
type ProjectChoice = {
  id: string;
  label: string;
  goals?: { id: string; title: string; revision: number }[];
  checking?: boolean;
  more?: () => void;
};

export function ProjectRoutePrompt({ advice, blocker, projects, onExisting, onNew, onCancel }: {
  advice?: WebProjectRouteAdvice;
  blocker?: string;
  projects: ProjectChoice[];
  onExisting: (id: string, recipient?: Recipient) => void;
  onNew: () => void;
  onCancel: () => void;
}) {
  const titleId = useId();
  const projectId = useId();
  const title = useRef<HTMLParagraphElement>(null);
  const [project, setProject] = useState('');
  const selected = projects.find(item => item.id === project);
  const routed = projects.some(item => item.goals);
  useEffect(() => title.current?.focus(), [project]);

  return (
    <form className="ag-inline-prompt" aria-labelledby={titleId} method="post" onKeyDown={event => {
      if (event.key !== 'Escape' || event.nativeEvent.isComposing || event.keyCode === 229) return;
      event.preventDefault();
      if (project) setProject('');
      else onCancel();
    }} onSubmit={event => {
      event.preventDefault();
      if (selected && !selected.goals) onExisting(project);
    }}>
      <p className="ag-prompt-title" id={titleId} ref={title} tabIndex={-1}>
        {selected?.goals ? `发给「${selected.label}」中的哪一项？` : '请选择收件项目'}
      </p>
      {blocker ? <p>{blocker}</p> : null}
      {advice?.confusion !== undefined ? <details><summary>？ 自动判断依据</summary><p>{routeAdviceSummary(advice)}</p></details> : null}
      <div className="ag-prompt-actions">
        <button type="button" className="ag-btn" onClick={onNew}>新建项目</button>
        {routed ? projects.map(item => (
          <button type="button" className="ag-btn" key={item.id} aria-pressed={item.id === project}
            onClick={() => setProject(item.id)}>{item.label}</button>
        )) : projects.length > 0 ? (
          <>
            <label htmlFor={projectId}>已有项目</label>
            <select id={projectId} className="ag-select" name="route-project"
              value={project} onChange={event => setProject(event.target.value)}>
              <option value="">请选择</option>
              {projects.map(item => <option key={item.id} value={item.id}>{item.label}</option>)}
            </select>
            <button type="submit" className="agt-send" disabled={!project}>发送到项目</button>
          </>
        ) : null}
        <button type="button" className="ag-btn" onClick={onCancel}>取消</button>
      </div>
      {selected && routed && <div className="ag-prompt-actions">
        {selected.goals ? <>
          {selected.checking ? <span role="status">正在核对目标…</span> : selected.goals.map(item => (
            <button type="button" key={item.id} className="ag-btn"
              onClick={() => onExisting(project, { kind: 'existing', id: item.id, revision: item.revision })}>
              发给{item.title}{selected.goals?.some(other => other.id !== item.id && other.title === item.title) && `（${item.id}）`}
            </button>
          ))}
          {selected.more && <button type="button" className="ag-btn" onClick={selected.more}>更多目标</button>}
          <button type="button" className="ag-btn" onClick={() => onExisting(project, { kind: 'new' })}>新建独立目标并发送</button>
          <button type="button" className="ag-btn" onClick={() => onExisting(project, { kind: 'consult' })}>仅咨询并发送</button>
        </> : <button type="submit" className="agt-send">发给{selected.label}的原目标</button>}
      </div>}
      {project && !selected && <p role="alert">原收件项目已不可用，请重新选择。</p>}
    </form>
  );
}
