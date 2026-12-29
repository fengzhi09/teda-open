import React, { type RefObject, useEffect, useRef, useState } from 'react';
import { UnorderedListOutlined } from '@ant-design/icons';
import { NativeDialog } from './NativeDialog';
import type { QueuedChatItem, ScopeQueueState } from './useChatQueue';

export { EMPTY_SCOPE_QUEUE, type QueuedChatItem, type ScopeQueueState } from './useChatQueue';

export interface ChatQueueTriggerButtonProps {
  buttonRef?: RefObject<HTMLButtonElement | null>;
  count: number;
  paused: boolean;
  open: boolean;
  onOpen: () => void;
}

export function ChatQueueTriggerButton({
  buttonRef,
  count,
  paused,
  open,
  onOpen,
}: ChatQueueTriggerButtonProps) {
  const label =
    count > 0
      ? `待发送 ${count} 条${paused ? '（已暂停）' : ''}`
      : '待发送 0 条';
  return (
    <button
      ref={buttonRef}
      type="button"
      className={`btn btn-sm queue-trigger-btn${count > 0 ? ' has-items' : ''}${
        count > 0 && paused ? ' is-paused' : ''
      }`}
      aria-haspopup="dialog"
      aria-expanded={open}
      title="查看、编辑或管理待发送队列 (F6)"
      onClick={onOpen}
    >
      <UnorderedListOutlined aria-hidden="true" />
      <span>{label}</span>
    </button>
  );
}

export interface ChatQueuePausedBannerProps {
  onEditHead?: () => void;
  stopped?: boolean;
  queue: ScopeQueueState;
  blockReason: string;
  canResume: boolean;
  onOpenQueue: () => void;
  onResume: () => void;
  onClear: () => void;
}

export function ChatQueuePausedBanner({
  onEditHead, stopped,
  queue,
  blockReason,
  canResume,
  onOpenQueue,
  onResume,
  onClear,
}: ChatQueuePausedBannerProps) {
  const head = queue.items[0];
  if (!head) return null;
  const preview = Array.from(head.text);
  const short = preview.length > 54 ? preview.slice(0, 54).join('') + '…' : head.text;
  const next = `下一条：「${short}」`;
  const edit = onEditHead
    ? <button type="button" className="btn btn-sm chat-queue-head" onClick={onEditHead} aria-label={`编辑队首消息 ${short}`}>{next}</button>
    : next;
  if (!queue.paused) return onEditHead ? <div className="chat-queue-banner-text">{edit}</div> : null;
  return (
    <div className="status-banner warn" role="status" aria-live="polite">
      <div className="chat-queue-banner-text">
        {stopped && <div>本轮已停止。</div>}
        <div>已暂停 {queue.items.length} 条。{edit}</div>
        {blockReason || (!stopped && queue.pauseReason)}
      </div>
      <div className="chat-queue-banner-actions">
        <button
          type="button"
          className="btn btn-sm"
          disabled={!canResume}
          onClick={onResume}
        >
          继续发送队列
        </button>
        <button type="button" className="btn btn-sm" onClick={onOpenQueue}>
          管理队列
        </button>
        <button type="button" className="btn btn-sm btn-ghost" onClick={onClear}>
          清空队列
        </button>
      </div>
    </div>
  );
}

export interface ChatQueueDialogProps {
  open: boolean;
  onClose: () => void;
  scopeLabel: string;
  sessionInstanceId: string;
  queue: ScopeQueueState;
  blockReason: string;
  hasDraft: boolean;
  canResume: boolean;
  fallbackFocusRef?: RefObject<HTMLElement | null>;
  editHead?: boolean;
  onEditingChange?: (editing: boolean) => void;
  onSaveEdit: (commandId: string, nextText: string) => boolean;
  onWithdraw: (commandId: string) => boolean;
  onDelete: (commandId: string) => void;
  onPause: () => void;
  onResume: () => void;
  onClear: () => void;
}

export function ChatQueueDialog({
  open, editHead,
  onClose,
  scopeLabel,
  sessionInstanceId,
  queue,
  blockReason,
  hasDraft,
  canResume,
  fallbackFocusRef,
  onEditingChange,
  onSaveEdit,
  onWithdraw,
  onDelete,
  onPause,
  onResume,
  onClear,
}: ChatQueueDialogProps) {
  const [editingId, setEditingId] = useState<string | null>(null);
  const [editDraft, setEditDraft] = useState('');
  const [errorMessage, setErrorMessage] = useState('');
  const [noticeMessage, setNoticeMessage] = useState('');

  const bodyRef = useRef<HTMLDivElement | null>(null);
  const editButtonMapRef = useRef<Map<string, HTMLButtonElement | null>>(new Map());
  const pendingFocusCommandIdRef = useRef<string | null>(null);
  const pendingFocusCloseRef = useRef(false);

  useEffect(() => {
    onEditingChange?.(Boolean(open && editingId !== null));
  }, [editingId, onEditingChange, open]);

  useEffect(() => {
    if (!open) {
      setEditingId(null);
      setEditDraft('');
      setErrorMessage('');
      setNoticeMessage('');
      pendingFocusCommandIdRef.current = null;
      pendingFocusCloseRef.current = false;
    }
  }, [open]);

  useEffect(() => {
    if (editingId && !queue.items.some((item) => item.commandId === editingId)) {
      setEditingId(null);
      setEditDraft('');
    }
  }, [editingId, queue.items]);

  // 编辑保存/取消、删除或清空后保持合法键盘焦点，防止焦点落回 body
  useEffect(() => {
    if (!open) return;
    const focusCloseBtn = () => {
      const dialog = bodyRef.current?.closest('dialog');
      const closeBtn = dialog?.querySelector<HTMLElement>('[data-dialog-initial-focus="true"]');
      closeBtn?.focus();
    };
    if (pendingFocusCommandIdRef.current) {
      const cmdId = pendingFocusCommandIdRef.current;
      pendingFocusCommandIdRef.current = null;
      const btn = editButtonMapRef.current.get(cmdId);
      if (btn && btn.isConnected) {
        btn.focus();
      } else {
        focusCloseBtn();
      }
      return;
    }
    if (pendingFocusCloseRef.current) {
      pendingFocusCloseRef.current = false;
      focusCloseBtn();
    }
  }, [editingId, open, queue.items]);

  // 在行内编辑期间先于 NativeDialog 的 document 捕获阶段截获 Esc：
  // - 组合输入期间交给输入法取消，不退出编辑也不关弹窗；
  // - 非组合输入期间按 Esc 仅取消当前条目编辑并恢复焦点到该条「编辑」按钮。
  useEffect(() => {
    if (!open || editingId === null) return;
    const currentEditingId = editingId;
    const onWindowKeyDownCapture = (e: KeyboardEvent) => {
      if (e.key !== 'Escape') return;
      if (e.isComposing || e.keyCode === 229) {
        e.stopImmediatePropagation();
        return;
      }
      e.preventDefault();
      e.stopPropagation();
      e.stopImmediatePropagation();
      pendingFocusCommandIdRef.current = currentEditingId;
      setEditingId(null);
      setEditDraft('');
      setErrorMessage('');
    };
    window.addEventListener('keydown', onWindowKeyDownCapture, true);
    return () => {
      window.removeEventListener('keydown', onWindowKeyDownCapture, true);
    };
  }, [editingId, open]);

  const handleStartEdit = (item: QueuedChatItem) => {
    setEditingId(item.commandId);
    setEditDraft(item.text);
    setErrorMessage('');
    setNoticeMessage('');
  };

  useEffect(() => {
    if (open && editHead && queue.items[0]) handleStartEdit(queue.items[0]);
    // 仅进入对话框时取队首，后台状态更新不可覆盖正在编辑的新稿。
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open, editHead]);

  const handleCancelEdit = (commandId: string) => {
    pendingFocusCommandIdRef.current = commandId;
    setEditingId(null);
    setEditDraft('');
    setErrorMessage('');
  };

  const handleCommitEdit = (commandId: string) => {
    const trimmed = editDraft.trim();
    if (!trimmed) {
      setErrorMessage('待发送消息不能为空，如需移除请点击删除。');
      return;
    }
    const saved = onSaveEdit(commandId, editDraft);
    if (!saved) {
      setErrorMessage('该待发送消息已不存在，未保存修改。');
      setEditingId(null);
      setEditDraft('');
      return;
    }
    pendingFocusCommandIdRef.current = commandId;
    setEditingId(null);
    setEditDraft('');
    setErrorMessage('');
    setNoticeMessage('已保存修改，队列顺序保持不变。');
  };

  const handleWithdrawClick = (item: QueuedChatItem) => {
    setErrorMessage('');
    setNoticeMessage('');
    if (hasDraft) {
      setErrorMessage(
        '输入框已有未发送草稿，为避免覆盖请先清空或发送草稿后再撤回，或直接在此编辑保存。',
      );
      return;
    }
    const ok = onWithdraw(item.commandId);
    if (!ok) {
      setErrorMessage(
        '输入框已有未发送草稿，为避免覆盖请先清空或发送草稿后再撤回，或直接在此编辑保存。',
      );
    }
  };

  const handleDeleteClick = (item: QueuedChatItem, index: number) => {
    setErrorMessage('');
    const nextFocusTarget =
      queue.items[index + 1]?.commandId ?? queue.items[index - 1]?.commandId ?? null;
    if (nextFocusTarget) {
      pendingFocusCommandIdRef.current = nextFocusTarget;
    } else {
      pendingFocusCloseRef.current = true;
    }
    onDelete(item.commandId);
    if (editingId === item.commandId) {
      setEditingId(null);
      setEditDraft('');
    }
    setNoticeMessage('已删除该待发送消息，输入框草稿已保留。');
  };

  const handlePauseClick = () => {
    setErrorMessage('');
    onPause();
    setNoticeMessage('已暂停待发送队列，关闭弹窗后不会自动派发。');
  };

  const handleResumeClick = () => {
    if (!canResume) return;
    setErrorMessage('');
    onResume();
  };

  const handleClearClick = () => {
    setErrorMessage('');
    setEditingId(null);
    setEditDraft('');
    pendingFocusCloseRef.current = true;
    onClear();
    setNoticeMessage('已清空当前目标待发送队列。');
  };

  const handleEditKeyDown = (
    e: React.KeyboardEvent<HTMLTextAreaElement>,
    commandId: string,
  ) => {
    if (e.nativeEvent.isComposing || e.keyCode === 229) {
      return;
    }
    if (e.key === 'Enter' && (e.ctrlKey || e.metaKey)) {
      e.preventDefault();
      handleCommitEdit(commandId);
    }
  };

  const statusBannerText =
    queue.items.length > 0 && (queue.paused || blockReason)
      ? queue.pauseReason || blockReason || '待发送队列已暂停并保留，不会自动重投。'
      : '';

  return (
    <NativeDialog
      open={open}
      title={`待发送队列（${queue.items.length}）`}
      onClose={onClose}
      size="wide"
      fallbackFocusRef={fallbackFocusRef}
      footer={
        <>
          {queue.items.length > 0 && !queue.paused ? (
            <button type="button" className="btn btn-sm" onClick={handlePauseClick}>
              暂停队列
            </button>
          ) : null}
          {queue.items.length > 0 && queue.paused ? (
            <button
              type="button"
              className="btn btn-sm btn-primary"
              disabled={!canResume || editingId !== null}
              onClick={handleResumeClick}
            >
              继续发送队列
            </button>
          ) : null}
          {queue.items.length > 0 ? (
            <button
              type="button"
              className="btn btn-sm btn-ghost"
              onClick={handleClearClick}
            >
              清空队列
            </button>
          ) : null}
          <button type="button" className="btn btn-sm" onClick={onClose}>
            完成
          </button>
        </>
      }
    >
      <div ref={bodyRef} className="chat-queue-dialog-body">
        <p className="field-help chat-queue-intro">
          当前范围：{scopeLabel}。查看或编辑待发项期间队首不会被暗中派发，队列消息不会代为作答或自动批准；关闭弹窗或失焦不产生额外请求。
        </p>

        {statusBannerText ? (
          <div className="status-banner warn" role="status" aria-live="polite">
            {statusBannerText}
          </div>
        ) : null}

        {errorMessage ? (
          <div className="status-banner error" role="alert" aria-live="assertive">
            {errorMessage}
          </div>
        ) : null}

        {noticeMessage ? (
          <div className="status-banner" role="status" aria-live="polite">
            {noticeMessage}
          </div>
        ) : null}

        {queue.items.length === 0 ? (
          <div className="chat-queue-empty">
            当前目标暂无待发送消息。对话进行中继续发送消息时，会按原顺序暂存于此，不设条数与时长限制。
          </div>
        ) : (
          <ol className="chat-queue-list" aria-label="待发送消息列表">
            {queue.items.map((item, index) => {
              const isEditing = editingId === item.commandId;
              const isStaleInstance = Boolean(
                item.instanceId && sessionInstanceId && item.instanceId !== sessionInstanceId,
              );
              return (
                <li
                  key={item.commandId}
                  className="chat-queue-item"
                  aria-label={`第 ${index + 1} 条待发送消息`}
                >
                  <div className="chat-queue-item-head">
                    <span className="chat-queue-item-index">
                      第 {index + 1} 条{index === 0 ? ' · 队首' : ''}
                    </span>
                    <span className="chat-queue-item-badges">
                      {isStaleInstance ? (
                        <span className="badge warn">原后台实例（不自动发送）</span>
                      ) : null}
                    </span>
                  </div>

                  {isEditing ? (
                    <div className="chat-queue-editor">
                      <label
                        htmlFor={`queue-edit-${item.commandId}`}
                        className="sr-only"
                      >
                        编辑第 {index + 1} 条待发送消息
                      </label>
                      <textarea
                        id={`queue-edit-${item.commandId}`}
                        className="text-area chat-queue-textarea"
                        rows={3}
                        value={editDraft}
                        aria-invalid={Boolean(errorMessage) || undefined}
                        onChange={(e) => {
                          setEditDraft(e.target.value);
                          if (errorMessage) setErrorMessage('');
                        }}
                        onKeyDown={(e) => handleEditKeyDown(e, item.commandId)}
                        autoFocus
                      />
                      <div className="field-help chat-queue-edit-hint">
                        Enter 换行 · Ctrl+Enter 保存 · Esc 取消编辑
                      </div>
                      <div className="chat-queue-item-actions">
                        <button
                          type="button"
                          className="btn btn-sm btn-primary"
                          onClick={() => handleCommitEdit(item.commandId)}
                        >
                          保存
                        </button>
                        <button
                          type="button"
                          className="btn btn-sm btn-ghost"
                          onClick={() => handleCancelEdit(item.commandId)}
                        >
                          取消编辑
                        </button>
                      </div>
                    </div>
                  ) : (
                    <>
                      <button type="button" className="chat-queue-preview" onClick={() => handleStartEdit(item)}
                        disabled={editingId !== null}>{item.text}</button>
                      <div className="chat-queue-item-actions">
                        <button
                          ref={(el) => {
                            if (el) {
                              editButtonMapRef.current.set(item.commandId, el);
                            } else {
                              editButtonMapRef.current.delete(item.commandId);
                            }
                          }}
                          type="button"
                          className="btn btn-sm btn-ghost"
                          onClick={() => handleStartEdit(item)}
                        >
                          编辑
                        </button>
                        <button
                          type="button"
                          className="btn btn-sm btn-ghost"
                          onClick={() => handleWithdrawClick(item)}
                        >
                          移回输入框
                        </button>
                        {hasDraft && <span>输入框有草稿，移回会覆盖原文，已阻止。</span>}
                        <details>
                          <summary>更多操作</summary>
                          <button type="button" className="btn btn-sm btn-ghost"
                            onClick={() => handleDeleteClick(item, index)}>删除</button>
                        </details>
                      </div>
                    </>
                  )}
                </li>
              );
            })}
          </ol>
        )}
      </div>
    </NativeDialog>
  );
}
