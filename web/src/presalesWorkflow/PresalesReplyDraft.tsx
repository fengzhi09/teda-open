import { useEffect, useId, useRef } from 'react';
import './presalesWorkflow.css';

/** 只呈现已经活读并校验通过的正文；剪贴板由调用方经正式读口完成。 */
export function PresalesReplyDraft({
  text,
  checking = false,
  onCopy,
  copying = false,
  disabled = false,
  notice = '',
  label = '复制草稿',
}: {
  text: string;
  checking?: boolean;
  onCopy?: () => void;
  copying?: boolean;
  disabled?: boolean;
  notice?: string;
  label?: string;
}) {
  const titleId = useId();
  const textId = useId();
  const copyRef = useRef<HTMLButtonElement>(null);

  useEffect(() => {
    if (checking && document.activeElement?.closest('[data-goal-start-submit]')) {
      copyRef.current?.focus();
    }
  }, [checking]);

  return (
    <section className="pw-first-reply" aria-labelledby={titleId}>
      <h3 id={titleId}>第一条回复草稿</h3>
      {text ? <p id={textId} className="pw-first-reply-text" role="status">{text}</p> : (
        <p id={textId} className="pw-first-reply-text" role="status">{checking ? '正在核对草稿…' : '暂无法读取正式草稿。'}</p>
      )}
      <div className="pw-first-reply-actions">
        <button
          ref={copyRef}
          type="button"
          className="btn btn-sm"
          aria-describedby={textId}
          disabled={disabled || copying || !text}
          onClick={() => onCopy?.()}
        >
          {label}
        </button>
        <span className="field-help">请先人工审核。复制不会发送。</span>
      </div>
      {checking && <div className="field-help">正在查证后续答复…</div>}
      <span className="field-help" role="status">{notice}</span>
    </section>
  );
}
