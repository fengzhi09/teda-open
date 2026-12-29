import { useEffect, useRef, useState, type HTMLAttributes, type MouseEvent, type ReactNode } from 'react';
import { ClockCircleOutlined } from '@ant-design/icons';
import '../styles/messageTime.css';

interface TimedMessageProps extends HTMLAttributes<HTMLElement> {
  at?: string;
  sender: ReactNode;
  headingClass?: string;
  badge?: ReactNode;
}

// 原始 UTC 时间保留在 time 上。消息顺序和身份仍由后台序号决定。
function localTime(at?: string) {
  if (typeof at !== 'string' || !/^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(\.\d{1,9})?Z$/.test(at)) return '';
  const d = new Date(at.replace(/\.\d+Z$/, 'Z'));
  if (!Number.isFinite(d.getTime()) || d.getUTCFullYear() < 2 || d.toISOString().slice(0, 19) !== at.slice(0, 19)) return '';
  const pad = (n: number) => String(n).padStart(2, '0');
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`;
}

export function TimedMessage({ at, sender, headingClass, badge, children, ...props }: TimedMessageProps) {
  const [open, setOpen] = useState(false);
  const pending = useRef<number | undefined>(undefined);
  useEffect(() => () => window.clearTimeout(pending.current), []);
  const label = open ? '收起消息时间' : '查看消息时间';
  const value = open ? localTime(at) : '';

  function toggle() {
    window.clearTimeout(pending.current);
    setOpen(wasOpen => !wasOpen);
  }

  function onBodyClick(event: MouseEvent<HTMLElement>) {
    window.clearTimeout(pending.current);
    const target = event.target;
    if (event.defaultPrevented || event.detail > 1 || !(target instanceof Element) ||
      !event.currentTarget.contains(target)) return;
    const action = target.closest('button, a, summary, details, input, textarea, select, label, [contenteditable], [role="button"], [role="link"], [role="tab"], [data-teda-display]');
    if (action && event.currentTarget.contains(action)) return;
    // 双击选词和拖选复制时，不能先改变消息的布局。
    const doc = event.currentTarget.ownerDocument;
    if (doc.getSelection()?.isCollapsed === false) return;
    pending.current = window.setTimeout(() => {
      if (doc.getSelection()?.isCollapsed !== false) toggle();
    }, 220);
  }

  return (
    <article {...props} data-timed-message="" onClick={onBodyClick}>
      <div className={headingClass ?? 'message-byline'}>
        <button type="button" className="message-clock" title={label} aria-expanded={open} onClick={toggle}>
          <span>{sender}</span>
          <ClockCircleOutlined aria-hidden="true" />
          <span className="message-clock-hint">{label}</span>
        </button>
        {badge}
      </div>
      {open && <small className="message-time" role="status">
        {value ? <time dateTime={at}>{value} · 本地时间</time> : '这条消息未记录时间'}
      </small>}
      {children}
    </article>
  );
}
