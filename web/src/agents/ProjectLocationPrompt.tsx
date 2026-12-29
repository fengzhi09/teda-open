import { useEffect, useId, useRef, useState } from 'react';
import type { WebProjectLocation } from '../api/types';

function folderIssue(name: string) {
  if (!name.trim()) return { message: '请填写文件夹名称。', index: 0 };
  const slash = name.search(/[/\\]/);
  if (slash >= 0) return { message: '只填文件夹名，不能包含 / 或 \\。', index: slash };
  const invalid = name.search(/^[.\s]|[.\s]$|[:*?"<>|\p{Cc}\p{Cf}\uFFFD]/u);
  if (invalid >= 0) return { message: '请去掉特殊字符或首尾的空格、句点。', index: invalid };
  if (new TextEncoder().encode(name).length > 120) return { message: '名称最多 120 字节（约 40 个汉字）。', index: name.length };
}

export function ProjectLocationPrompt({ location, initialTitle, agent, names, onConfirm, onCancel }: {
  location: WebProjectLocation;
  initialTitle: string;
  agent: string;
  names: string[];
  onConfirm: (name: string | undefined, title: string) => void;
  onCancel: () => void;
}) {
  const suggested = location.label.replace(/^~\//, '');
  const [custom, setCustom] = useState(false);
  const [name, setName] = useState(suggested);
  const [title, setTitle] = useState(initialTitle);
  const titleId = useId();
  const hintId = useId();
  const errorId = useId();
  const heading = useRef<HTMLParagraphElement>(null);
  const titleField = useRef<HTMLInputElement>(null);
  const input = useRef<HTMLInputElement>(null);
  const composing = useRef(false);
  const issue = custom ? folderIssue(name) : undefined;
  const titleError = !title.trim() ? '请填写项目名称。'
    : names.includes(title.trim()) ? '已有同名项目，请换个名称。'
      : new TextEncoder().encode(title.trim()).length > 120 ? '项目名称最多 120 字节。' : '';
  const reset = () => { setName(suggested); setCustom(false); };

  useEffect(() => {
    if (custom) {
      input.current?.focus();
      input.current?.select();
    } else heading.current?.focus();
  }, [custom]);

  return (
    <form className="ag-inline-prompt" aria-labelledby={titleId} method="post" noValidate
      onKeyDown={event => {
        if (composing.current || event.nativeEvent.isComposing || event.keyCode === 229) {
          if (!event.nativeEvent.isComposing && event.key === 'Enter') event.preventDefault();
          return;
        }
        if (event.key !== 'Escape') return;
        event.preventDefault();
        if (custom) reset();
        else onCancel();
      }}
      onCompositionStart={() => { composing.current = true; }}
      onCompositionEnd={() => { composing.current = false; }}
      onSubmit={event => {
        event.preventDefault();
        if (composing.current) return;
        if (issue) {
          input.current?.focus();
          input.current?.setSelectionRange(issue.index, issue.index + 1);
          return;
        }
        if (titleError) { titleField.current?.select(); return; }
        onConfirm(custom && name !== suggested ? name : undefined, title.trim());
      }}>
      <p className="ag-prompt-title" id={titleId} ref={heading} tabIndex={-1}>将新建项目 · {agent} 接收原指令，只开始规划，不启动执行。</p>
      <div className="ag-prompt-actions">
        <label>项目名称 <input className="ag-project-name" name="creation-title" required ref={titleField}
          value={title} onFocus={event => event.currentTarget.select()} onChange={event => setTitle(event.target.value)}
          aria-invalid={Boolean(titleError)} aria-describedby={titleError ? errorId : undefined} /></label>
        {custom ? (
          <label>新文件夹名称 ~/<input ref={input} name="location_name" className="ag-project-name" required
            aria-invalid={Boolean(issue)} aria-describedby={hintId} spellCheck={false}
            value={name} onChange={event => setName(event.target.value)} /></label>
        ) : <span>父目录 {location.label}</span>}
        {location.state === 'suggested' && <button type="button" className="ag-btn" onClick={() => custom ? reset() : setCustom(true)}>
          {custom ? '使用建议文件夹' : '更改文件夹'}
        </button>}
      </div>
      {titleError && <p id={errorId} role="alert">{titleError}</p>}
      <p id={hintId} role={issue ? 'alert' : undefined}>{issue?.message ??
        `将在 ${custom ? '~/' + name : location.label} 下创建独立子目录。${location.state === 'suggested' ? '确认后记住此父目录。' : ''}取消保留原话，不建目录、不发送。`}</p>
      <details>
        <summary>？ 位置帮助</summary>
        <p>~ 表示本机用户目录。{location.state === 'suggested' ? location.reason : '已确认的父目录由本机工作台管理。'}各项目使用各自的文件夹和权限。</p>
      </details>
      <div className="ag-prompt-actions">
        <button type="submit" className="agt-send">确认创建并发送</button>
        <button type="button" className="ag-btn" onClick={onCancel}>取消</button>
      </div>
    </form>
  );
}
