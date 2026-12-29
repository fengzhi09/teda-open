import { useId } from 'react';

export const PRESALES_LANGUAGE_HELP =
  '仅限合成顾客原话。请录入原话或粘贴已核对的转写。确认生成后，TEDA 仅将当前目标原话提交给已登记的本机模型。模型未就绪时，可调整本机配置后重试，或取消勾选并手工录入。草稿须经客服复核。';

interface Props {
  words: string;
  enabled: boolean;
  onToggle?: (enabled: boolean) => void;
  onWordsChange?: (words: string) => void;
  disabled?: boolean;
  label?: string;
  description?: string;
  help?: string;
}

export function PresalesLanguageInput({ words, enabled, onToggle, onWordsChange, disabled, label = '当前目标顾客原话', description, help = PRESALES_LANGUAGE_HELP }: Props) {
  const id = useId();
  return (
    <div className="pw-language">
      {onToggle && <div>
        <label className="pw-language-choice">
          <input type="checkbox" checked={enabled} disabled={disabled}
            aria-describedby={id + '-help'} onChange={(event) => onToggle(event.target.checked)} />
          <span>用本机模型理解顾客原话</span>
        </label>
        <div className="field-help" id={id + '-help'}>{help}</div>
      </div>}
      {(enabled || words) && (
        <div className="goal-start-field">
          <label htmlFor={id + '-words'}>{label}</label>
          <textarea id={id + '-words'} rows={3} value={words} readOnly={!onWordsChange}
            aria-describedby={description ? id + '-words-help' : undefined}
            disabled={disabled} onChange={onWordsChange && ((event) => onWordsChange(event.target.value))} />
          {description && <div className="field-help" id={id + '-words-help'}>{description}</div>}
        </div>
      )}
    </div>
  );
}
