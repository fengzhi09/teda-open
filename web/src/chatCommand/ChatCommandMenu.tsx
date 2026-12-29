import { useId } from 'react';
import type { ChatCommandCandidate } from './chatCommandCompletion';
import './chatCommand.css';

export interface ChatCommandMenuProps {
  id?: string;
  open: boolean;
  candidates: ChatCommandCandidate[];
  activeIndex: number;
  loading: boolean;
  note: string;
  onActiveIndexChange: (index: number) => void;
  onPick: (candidate: ChatCommandCandidate) => void;
}

/**
 * 输入框下方的紧凑命令候选层：对象名 / 任务 / Agent / 能力套件，标注来源。
 * 只负责展示与选择，不发起任何模型请求。
 */
export function ChatCommandMenu({
  id,
  open,
  candidates,
  activeIndex,
  loading,
  note,
  onActiveIndexChange,
  onPick,
}: ChatCommandMenuProps) {
  const autoId = useId();
  const menuId = id ?? autoId;
  if (!open) return null;

  const boundedIndex = candidates.length > 0 ? Math.max(0, Math.min(activeIndex, candidates.length - 1)) : -1;
  const active = boundedIndex >= 0 ? candidates[boundedIndex] : null;

  return (
    <div className="chat-command-layer" data-testid="chat-command-menu">
      <div
        className="chat-command-menu"
        id={menuId}
        role="listbox"
        aria-label="命令候选"
        aria-activedescendant={active ? `${menuId}-${boundedIndex}` : undefined}
      >
        {candidates.map((candidate, index) => (
          <div
            key={`${candidate.source}:${candidate.id}`}
            id={`${menuId}-${index}`}
            role="option"
            aria-selected={index === boundedIndex}
            className="chat-command-option"
            onMouseDown={(event) => {
              // 保持输入框焦点与光标，避免点击候选时丢焦
              event.preventDefault();
              onPick(candidate);
            }}
            onMouseEnter={() => onActiveIndexChange(index)}
          >
            <span className="chat-command-option-id">{candidate.insert}</span>
            <span className="chat-command-option-label">{candidate.label}</span>
            {candidate.detail ? (
              <span className="chat-command-option-detail">{candidate.detail}</span>
            ) : null}
            <span className="chat-command-source">{candidate.source}</span>
          </div>
        ))}
        {candidates.length === 0 ? (
          <div className="chat-command-empty">
            {loading ? '正在读取候选…' : note || '没有匹配的候选；Esc 收起并保留草稿。'}
          </div>
        ) : null}
      </div>
      {note && candidates.length > 0 ? <div className="chat-command-note">{note}</div> : null}
    </div>
  );
}

export interface ChatCommandResultProps {
  notice: string;
}

/** 只读结果行：候选来源、选择结果或未接入说明，均由 aria-live 播报。 */
export function ChatCommandResult({ notice }: ChatCommandResultProps) {
  if (!notice) return null;
  return (
    <div className="chat-command-result" role="status" aria-live="polite" data-testid="chat-command-result">
      {notice}
    </div>
  );
}
