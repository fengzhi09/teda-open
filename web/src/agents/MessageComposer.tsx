import { useId, useLayoutEffect, useRef, useState } from 'react';
import { VoiceButton, VoiceStatus } from '../voice/VoiceControls';
import type { VoiceInput } from '../voice/useVoiceInput';
import type { ReactNode, Ref } from 'react';
import './terminal.css';

export function MessageComposer({
  binding,
  controls,
  inputRef,
  draft,
  readOnly,
  canSubmit,
  placeholder,
  onDraft,
  onSend,
  onPreview,
  previewLabel,
  submitHint,
  showShortcuts = true,
  submitLabel = '发送',
  confirmRecipient = false,
  voice,
}: {
  binding: string;
  controls?: ReactNode;
  inputRef?: Ref<HTMLTextAreaElement>;
  draft: string;
  readOnly?: boolean;
  canSubmit: boolean;
  placeholder: string;
  onDraft: (draft: string) => void;
  onSend: () => void;
  onPreview?: () => void;
  previewLabel: string;
  submitHint?: string;
  showShortcuts?: boolean;
  submitLabel?: string;
  confirmRecipient?: boolean;
  voice?: VoiceInput;
}) {
  const inputId = useId();
  const submit = useRef<HTMLButtonElement>(null);
  const hintId = useId();
  const [text, setText] = useState(draft);
  const [inputVersion, setInputVersion] = useState(0);
  const currentBinding = useRef(binding);
  const compositionStart = useRef<string | null>(null);
  const setVoiceComposing = voice?.setComposing;
  useLayoutEffect(() => () => setVoiceComposing?.(false), [setVoiceComposing]);
  useLayoutEffect(() => {
    if (currentBinding.current !== binding) {
      currentBinding.current = binding;
      if (compositionStart.current !== null) {
        compositionStart.current = null;
        setVoiceComposing?.(false);
        // A late IME event still targets the old textarea.
        setInputVersion(version => version + 1);
      }
    }
    if (compositionStart.current === null) setText(draft);
  }, [binding, draft, setVoiceComposing]);

  const endComposition = () => {
    compositionStart.current = null;
    setVoiceComposing?.(false);
  };

  return (
    <form
      method="post"
      aria-label="Agent 消息"
      onSubmit={(event) => {
        event.preventDefault();
        if (canSubmit && compositionStart.current === null) onSend();
      }}
    >
      {controls}
      <div className="agt-composer">
        <span className="agt-prompt" aria-hidden="true">›</span>
        <label className="sr-only" htmlFor={inputId}>输入指令</label>
        <textarea
          key={inputVersion}
          ref={inputRef}
          id={inputId}
          name="text"
          className="agt-input"
          rows={2}
          value={text}
          readOnly={readOnly}
          placeholder={placeholder}
          aria-describedby={hintId}
          spellCheck={false}
          onChange={(event) => {
            const value = event.currentTarget.value;
            setText(value);
            voice?.noteEdit();
            if (compositionStart.current !== null) {
              const input = event.nativeEvent;
              if (!(input instanceof InputEvent) || input.isComposing || input.inputType === 'insertCompositionText') return;
              endComposition();
            }
            onDraft(value);
          }}
          onCompositionStart={(event) => {
            compositionStart.current = event.currentTarget.value;
            setVoiceComposing?.(true);
          }}
          onCompositionEnd={(event) => {
            const start = compositionStart.current;
            if (start === null) return;
            endComposition();
            const value = event.currentTarget.value;
            if (readOnly || value === start) {
              setText(draft);
            } else {
              setText(value);
              onDraft(value);
            }
          }}
          onBlur={() => {
            if (compositionStart.current === null) return;
            endComposition();
            setText(draft);
          }}
          onKeyDown={(event) => {
            if (event.nativeEvent.isComposing || event.keyCode === 229 || compositionStart.current !== null) {
              if (event.key === 'Escape') event.stopPropagation();
              return;
            }
            if (event.key !== 'Enter' || event.shiftKey) return;
            event.preventDefault();
            if (!event.repeat && canSubmit) {
              if (confirmRecipient) submit.current?.focus();
              else event.currentTarget.form?.requestSubmit();
            }
          }}
        />
        <div className="agt-actionbar-actions">
          {voice ? <VoiceButton voice={voice} /> : null}
          {onPreview ? (
            <button type="button" className="agt-btn" onClick={() => {
              if (compositionStart.current === null) onPreview();
            }}>{previewLabel}</button>
          ) : null}
          <button ref={submit} type="submit" className="agt-send" disabled={!canSubmit}
            onKeyDown={event => {
              if (event.repeat && event.key === 'Enter') event.preventDefault();
            }}>{submitLabel}</button>
        </div>
      </div>
      {voice ? <VoiceStatus voice={voice} /> : null}
      <div className="agt-hints" id={hintId}>
        {submitHint ? <span className="agt-submit-hint">{submitHint}</span> : null}
        {showShortcuts && <span>Enter {confirmRecipient ? '核对收件人' : submitLabel}</span>}
        {showShortcuts && <span>Shift+Enter 换行</span>}
      </div>
    </form>
  );
}
