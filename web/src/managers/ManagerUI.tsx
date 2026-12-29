import type { ReactNode } from 'react';
import type { WorkReference } from './navigation';

export function ManagerRows({ title, empty, children }: { title: string; empty: string; children: ReactNode[] }) {
  return (
    <div className="manager-list">
      <h3 className="manager-list-title">{title}<span>{children.length} 项</span></h3>
      {children.length ? <ul className="manager-rows">{children}</ul> : <p className="manager-empty">{empty}</p>}
    </div>
  );
}

export function ManagerRow({ title, meta, status, current, onClick }: {
  title: ReactNode; meta?: string; status?: ReactNode; current?: boolean; onClick: () => void;
}) {
  return (
    <li>
      <button type="button" className="manager-row" onClick={onClick} aria-current={current ? 'true' : undefined}>
        <span><strong>{title}</strong>{meta ? <small>{meta}</small> : null}</span>
        {status}
      </button>
    </li>
  );
}

export function ManagerBadge({ children, tone }: { children: ReactNode; tone?: 'success' | 'warn' | 'accent' }) {
  return <span className="manager-badge" data-tone={tone}>{children}</span>;
}

export function ManagerLink({ children, onClick }: { children: ReactNode; onClick: () => void }) {
  return <button type="button" className="manager-link" onClick={onClick}>{children}</button>;
}

export function WorkFacts({ reference }: { reference: WorkReference }) {
  return <>
    {reference.goal_id ? <><dt>目标</dt><dd><code>{reference.goal_id}</code></dd></> : null}
    {reference.task_id ? <><dt>任务</dt><dd><code>{reference.task_id}</code></dd></> : null}
    {reference.run_id ? <><dt>运行</dt><dd><code>{reference.run_id}</code></dd></> : null}
  </>;
}
