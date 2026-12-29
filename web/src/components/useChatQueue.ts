import { type RefObject, useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { nextCommandId } from '../api/client';
import type { ChatOut } from '../api/types';

export interface QueuedChatItem {
  commandId: string;
  text: string;
  scopeKey: string;
  scopeGen: number;
  agentRef: string;
  conversationRef: string;
  instanceId: string;
}

export interface ScopeQueueState {
  items: QueuedChatItem[];
  paused: boolean;
  pauseReason: string;
}

export const EMPTY_SCOPE_QUEUE: ScopeQueueState = {
  items: [],
  paused: false,
  pauseReason: '',
};

export interface QueueDispatchRequest {
  commandId: string;
  fromQueue: boolean;
  agentRef: string;
  conversationRef: string;
}

/** 入队时可沿用既有发送意图的身份，保证未确认重试仍复用原 command_id 与归属 */
export interface EnqueueChatItemOptions {
  commandId?: string;
  conversationRef?: string;
  agentRef?: string;
}

export interface UseChatQueueOptions {
  sessionInstanceId: string;
  sessionKey: string;
  currentScopeKey: string;
  scopeGenRef: RefObject<number>;
  defaultAgentRef: string;
  canChat: boolean;
  sendingChat: boolean;
  isChatRunning: boolean;
  inFlightChatRef: RefObject<unknown | null>;
  currentChat: ChatOut | null;
  chatByScopeRef: RefObject<Record<string, ChatOut>>;
  composerText: string;
  draftByScopeRef: RefObject<Record<string, string>>;
  hasUncertain: boolean;
  hasPendingQuestion: boolean;
  hasPendingApproval: boolean;
  hasBudgetConfirmation: boolean;
  currentOfferKey: string;
  otherDialogOpen: boolean;
  blockingDialogOpen: boolean;
  activeDrawerOpen: boolean;
  composerInputRef: RefObject<HTMLTextAreaElement | null>;
  onOpenExclusiveDialog: () => void;
  setComposerTextForScope: (scopeKey: string, value: string) => void;
  onDispatchMessage: (text: string, options: QueueDispatchRequest) => Promise<void> | void;
  onNotice: (message: string) => void;
}

export interface ChatQueueController {
  currentQueue: ScopeQueueState;
  dialogOpen: boolean;
  blockReason: string;
  canResumeQueue: boolean;
  shouldEnqueueSubmit: boolean;
  hasItemsInScope: (scopeKey: string) => boolean;
  openDialog: () => void;
  closeDialog: () => void;
  setEditingActive: (editing: boolean) => void;
  enqueueMessage: (
    scopeKey: string,
    text: string,
    options?: EnqueueChatItemOptions,
  ) => void;
  pauseScope: (scopeKey: string, reason: string) => void;
  pauseAllScopes: (reason: string) => void;
  bindConversationRef: (scopeKey: string, scopeGen: number, conversationRef: string) => void;
  saveItem: (commandId: string, nextText: string) => boolean;
  withdrawItem: (commandId: string) => boolean;
  deleteItem: (commandId: string) => void;
  pauseManually: () => void;
  resumeQueue: () => void;
  clearScope: () => void;
}

const PAUSE_REASON_QUESTION =
  '当前目标存在待答问题，待发送队列已暂停并保留；队列消息不会代为作答，请先完成待答问题。';
const PAUSE_REASON_APPROVAL =
  '当前目标存在待审批事项，待发送队列已暂停并保留；队列消息不会代为批准，请先完成审批核对。';
const PAUSE_REASON_BUDGET =
  '当前对话需确认预算后才能继续，待发送队列已暂停并保留；队列消息不会自动确认预算。';
const PAUSE_REASON_UNCERTAIN =
  '上一条发送结果未确认，请先按原命令核对重试或忽略后再继续发送队列。';
const PAUSE_REASON_OFFER =
  '模型已给出方案提议，待发送队列已暂停并保留；队列消息不会自动确认启动，审阅后可手动继续或清空。';
const PAUSE_REASON_DIALOG_OPEN =
  '查看或编辑队列期间上一轮已回复完成，待发送队列已暂停并保留；关闭后不会自动派发，核对后请点击「继续发送队列」。';
const PAUSE_REASON_INSTANCE_MISMATCH =
  '队列中存在原后台实例的待发送消息，不能跨实例自动发送；请撤回核对、编辑删除或清空队列。';
const PAUSE_REASON_CLOSED =
  '当前对话已结束，原待发送队列不能直接续发；请撤回编辑或清空队列。';

function removeQueueItemFromRecord(
  prev: Record<string, ScopeQueueState>,
  scopeKey: string,
  commandId: string,
): Record<string, ScopeQueueState> {
  const q = prev[scopeKey];
  if (!q) return prev;
  const remaining = q.items.filter((item) => item.commandId !== commandId);
  if (remaining.length === q.items.length) return prev;
  if (remaining.length === 0) {
    const copy = { ...prev };
    delete copy[scopeKey];
    return copy;
  }
  return {
    ...prev,
    [scopeKey]: {
      ...q,
      items: remaining,
    },
  };
}

/**
 * 按目标隔离的对话待发送队列控制器（React 组件内本地状态，无平行全局单例）：
 * - 对齐 TUI F6 队列模型：FIFO 顺序、查看/编辑保存/撤回再编辑/删除/暂停/恢复/清空；
 * - 不设人为条数、内容长度或过期时间限制；
 * - 开着弹窗或编辑待发项期间绝不暗中派发队首，关闭弹窗或失焦不产生额外请求；
 * - 与待答、审批、预算确认、目标提议、不确定命令状态、目标切换与重连严格保持一致。
 */
export function useChatQueue({
  sessionInstanceId,
  sessionKey,
  currentScopeKey,
  scopeGenRef,
  defaultAgentRef,
  canChat,
  sendingChat,
  isChatRunning,
  inFlightChatRef,
  currentChat,
  chatByScopeRef,
  composerText,
  draftByScopeRef,
  hasUncertain,
  hasPendingQuestion,
  hasPendingApproval,
  hasBudgetConfirmation,
  currentOfferKey,
  otherDialogOpen,
  blockingDialogOpen,
  activeDrawerOpen,
  composerInputRef,
  onOpenExclusiveDialog,
  setComposerTextForScope,
  onDispatchMessage,
  onNotice,
}: UseChatQueueOptions): ChatQueueController {
  const [queueByScope, setQueueByScope] = useState<Record<string, ScopeQueueState>>({});
  const [dialogOpen, setDialogOpen] = useState(false);

  const queueByScopeRef = useRef(queueByScope);
  queueByScopeRef.current = queueByScope;

  const editingActiveRef = useRef(false);
  const focusComposerAfterCloseRef = useRef(false);
  const acknowledgedOfferByScopeRef = useRef<Record<string, string>>({});
  const prevSessionRef = useRef({ key: sessionKey, instanceId: sessionInstanceId });

  const currentQueue = queueByScope[currentScopeKey] ?? EMPTY_SCOPE_QUEUE;

  const hasInstanceMismatchItem = useMemo(
    () =>
      Boolean(
        sessionInstanceId &&
          currentQueue.items.some(
            (item) => item.instanceId && item.instanceId !== sessionInstanceId,
          ),
      ),
    [currentQueue.items, sessionInstanceId],
  );

  const blockReason = useMemo(() => {
    if (hasUncertain) return PAUSE_REASON_UNCERTAIN;
    if (hasPendingQuestion) return PAUSE_REASON_QUESTION;
    if (hasPendingApproval) return PAUSE_REASON_APPROVAL;
    if (hasBudgetConfirmation) return PAUSE_REASON_BUDGET;
    if (hasInstanceMismatchItem) return PAUSE_REASON_INSTANCE_MISMATCH;
    if (currentChat?.stage === 'closed') return PAUSE_REASON_CLOSED;
    return '';
  }, [
    currentChat?.stage,
    hasBudgetConfirmation,
    hasInstanceMismatchItem,
    hasPendingApproval,
    hasPendingQuestion,
    hasUncertain,
  ]);

  const canResumeQueue =
    canChat &&
    !sendingChat &&
    !isChatRunning &&
    inFlightChatRef.current === null &&
    !blockingDialogOpen &&
    blockReason === '';

  const shouldEnqueueSubmit =
    sendingChat ||
    isChatRunning ||
    inFlightChatRef.current !== null ||
    hasPendingQuestion ||
    hasPendingApproval ||
    hasBudgetConfirmation ||
    currentQueue.items.length > 0;

  const hasItemsInScope = useCallback((scopeKey: string) => {
    return (queueByScopeRef.current[scopeKey]?.items.length ?? 0) > 0;
  }, []);

  const pauseScope = useCallback((scopeKey: string, reason: string) => {
    setQueueByScope((prev) => {
      const q = prev[scopeKey];
      if (!q || q.items.length === 0) return prev;
      if (q.paused && q.pauseReason === reason) return prev;
      return {
        ...prev,
        [scopeKey]: {
          ...q,
          paused: true,
          pauseReason: reason || q.pauseReason,
        },
      };
    });
  }, []);

  const pauseAllScopes = useCallback((reason: string) => {
    setQueueByScope((prev) => {
      let changed = false;
      const next: Record<string, ScopeQueueState> = {};
      for (const [scopeKey, q] of Object.entries(prev)) {
        if (q.items.length > 0 && (!q.paused || q.pauseReason !== reason)) {
          changed = true;
          next[scopeKey] = {
            ...q,
            paused: true,
            pauseReason: reason,
          };
        } else {
          next[scopeKey] = q;
        }
      }
      return changed ? next : prev;
    });
  }, []);

  const bindConversationRef = useCallback(
    (scopeKey: string, scopeGen: number, conversationRef: string) => {
      if (!conversationRef) return;
      setQueueByScope((prev) => {
        const q = prev[scopeKey];
        if (!q || q.items.length === 0) return prev;
        let changed = false;
        const nextItems = q.items.map((item) => {
          if (item.scopeGen === scopeGen && !item.conversationRef) {
            changed = true;
            return { ...item, conversationRef };
          }
          return item;
        });
        if (!changed) return prev;
        return { ...prev, [scopeKey]: { ...q, items: nextItems } };
      });
    },
    [],
  );

  const enqueueMessage = useCallback(
    (scopeKey: string, text: string, options: EnqueueChatItemOptions = {}) => {
      const item: QueuedChatItem = {
        commandId: options.commandId || nextCommandId('chat'),
        text,
        scopeKey,
        scopeGen: scopeGenRef.current,
        agentRef: options.agentRef || defaultAgentRef,
        conversationRef:
          options.conversationRef ||
          chatByScopeRef.current[scopeKey]?.conversation_ref ||
          '',
        instanceId: sessionInstanceId,
      };
      const immediatePauseReason = hasPendingQuestion
        ? PAUSE_REASON_QUESTION
        : hasPendingApproval
          ? PAUSE_REASON_APPROVAL
          : hasBudgetConfirmation
            ? PAUSE_REASON_BUDGET
            : '';

      setQueueByScope((prev) => {
        const existing = prev[scopeKey] ?? EMPTY_SCOPE_QUEUE;
        return {
          ...prev,
          [scopeKey]: {
            items: [...existing.items, item],
            paused: immediatePauseReason ? true : existing.paused,
            pauseReason: immediatePauseReason || existing.pauseReason,
          },
        };
      });

      if (hasPendingQuestion) {
        onNotice('当前目标有待答问题，消息已排入待发送队列并暂停');
      } else if (hasPendingApproval) {
        onNotice('当前目标有待审批事项，消息已排入待发送队列并暂停');
      } else if (hasBudgetConfirmation) {
        onNotice('当前对话待确认预算，消息已排入待发送队列并暂停');
      } else {
        onNotice('已加入待发送队列');
      }
    },
    [
      chatByScopeRef,
      defaultAgentRef,
      hasBudgetConfirmation,
      hasPendingApproval,
      hasPendingQuestion,
      onNotice,
      scopeGenRef,
      sessionInstanceId,
    ],
  );

  const openDialog = useCallback(() => {
    onOpenExclusiveDialog();
    setDialogOpen(true);
  }, [onOpenExclusiveDialog]);

  const closeDialog = useCallback(() => {
    editingActiveRef.current = false;
    const q = queueByScopeRef.current[currentScopeKey];
    if (
      q &&
      q.items.length > 0 &&
      !q.paused &&
      !sendingChat &&
      !isChatRunning &&
      inFlightChatRef.current === null
    ) {
      pauseScope(currentScopeKey, PAUSE_REASON_DIALOG_OPEN);
    }
    setDialogOpen(false);
  }, [currentScopeKey, inFlightChatRef, isChatRunning, pauseScope, sendingChat]);

  const setEditingActive = useCallback((editing: boolean) => {
    editingActiveRef.current = editing;
  }, []);

  const saveItem = useCallback(
    (commandId: string, nextText: string): boolean => {
      const scopeKey = currentScopeKey;
      const existing = queueByScopeRef.current[scopeKey];
      if (!existing || !existing.items.some((item) => item.commandId === commandId)) {
        return false;
      }
      setQueueByScope((prev) => {
        const q = prev[scopeKey];
        if (!q || !q.items.some((item) => item.commandId === commandId)) return prev;
        return {
          ...prev,
          [scopeKey]: {
            ...q,
            items: q.items.map((item) =>
              item.commandId === commandId ? { ...item, text: nextText } : item,
            ),
          },
        };
      });
      onNotice('已更新待发送消息');
      return true;
    },
    [currentScopeKey, onNotice],
  );

  const withdrawItem = useCallback(
    (commandId: string): boolean => {
      const scopeKey = currentScopeKey;
      const liveDraft = (draftByScopeRef.current[scopeKey] ?? composerText).trim();
      if (liveDraft.length > 0) {
        return false;
      }
      const target = (queueByScopeRef.current[scopeKey] ?? EMPTY_SCOPE_QUEUE).items.find(
        (item) => item.commandId === commandId,
      );
      if (!target) {
        return false;
      }
      setQueueByScope((prev) => removeQueueItemFromRecord(prev, scopeKey, commandId));
      setComposerTextForScope(scopeKey, target.text);
      editingActiveRef.current = false;
      focusComposerAfterCloseRef.current = true;
      setDialogOpen(false);
      onNotice('已撤回至输入框');
      return true;
    },
    [composerText, currentScopeKey, draftByScopeRef, onNotice, setComposerTextForScope],
  );

  const deleteItem = useCallback(
    (commandId: string) => {
      const scopeKey = currentScopeKey;
      setQueueByScope((prev) => removeQueueItemFromRecord(prev, scopeKey, commandId));
      onNotice('已删除待发送消息');
    },
    [currentScopeKey, onNotice],
  );

  const pauseManually = useCallback(() => {
    if ((queueByScopeRef.current[currentScopeKey]?.items.length ?? 0) === 0) {
      return;
    }
    pauseScope(currentScopeKey, '核对后再继续发送。');
  }, [currentScopeKey, pauseScope]);

  const resuming = useRef<string | null>(null);
  useEffect(() => { resuming.current = null; }, [currentQueue.items[0]?.commandId, currentQueue.paused, currentScopeKey]);
  const resumeQueue = useCallback(() => {
    if (!canResumeQueue) {
      return;
    }
    const scopeKey = currentScopeKey;
    const q = queueByScopeRef.current[scopeKey];
    if (!q?.paused || !q.items.length || editingActiveRef.current || resuming.current === q.items[0].commandId) return;
    resuming.current = q.items[0].commandId;
    const currentGen = scopeGenRef.current;
    const convRef = chatByScopeRef.current[scopeKey]?.conversation_ref ?? '';
    if (currentOfferKey) {
      acknowledgedOfferByScopeRef.current[scopeKey] = currentOfferKey;
    }
    editingActiveRef.current = false;
    setDialogOpen(false);

    const stage = chatByScopeRef.current[scopeKey]?.stage;
    // 上一轮 failed / cancelled 终止后，用户显式点击恢复时按序派发队首一条（与 TUI r 一致）
    if (stage === 'failed' || stage === 'cancelled') {
      const head = q.items[0];
      setQueueByScope((prev) => {
        const cur = prev[scopeKey];
        if (!cur || cur.items.length === 0 || cur.items[0].commandId !== head.commandId) {
          return prev;
        }
        const nextRest = cur.items.slice(1).map((item) => ({
          ...item,
          scopeGen: currentGen,
          agentRef: defaultAgentRef,
          conversationRef: item.conversationRef || convRef,
        }));
        if (nextRest.length === 0) {
          const copy = { ...prev };
          delete copy[scopeKey];
          return copy;
        }
        return {
          ...prev,
          [scopeKey]: {
            items: nextRest,
            paused: false,
            pauseReason: '',
          },
        };
      });
      onNotice('已恢复待发送队列');
      void onDispatchMessage(head.text, {
        commandId: head.commandId,
        fromQueue: true,
        agentRef: defaultAgentRef,
        conversationRef: head.conversationRef || convRef,
      });
      return;
    }

    setQueueByScope((prev) => {
      const cur = prev[scopeKey];
      if (!cur || cur.items.length === 0) return prev;
      return {
        ...prev,
        [scopeKey]: {
          items: cur.items.map((item) => ({
            ...item,
            scopeGen: currentGen,
            agentRef: defaultAgentRef,
            conversationRef: item.conversationRef || convRef,
          })),
          paused: false,
          pauseReason: '',
        },
      };
    });
    onNotice('已恢复待发送队列');
  }, [
    canResumeQueue,
    chatByScopeRef,
    currentOfferKey,
    currentScopeKey,
    defaultAgentRef,
    onDispatchMessage,
    onNotice,
    scopeGenRef,
  ]);

  const clearScope = useCallback(() => {
    const scopeKey = currentScopeKey;
    setQueueByScope((prev) => {
      if (!(scopeKey in prev)) return prev;
      const copy = { ...prev };
      delete copy[scopeKey];
      return copy;
    });
    onNotice('已清空当前目标待发送队列');
  }, [currentScopeKey, onNotice]);

  // 撤回至输入框关闭弹窗后（在 NativeDialog 关闭恢复焦点之后）将焦点精确移至主输入框末尾
  useEffect(() => {
    if (!dialogOpen && focusComposerAfterCloseRef.current) {
      focusComposerAfterCloseRef.current = false;
      const input = composerInputRef.current;
      if (input && input.isConnected && !input.disabled) {
        input.focus();
        const len = input.value.length;
        try {
          input.setSelectionRange(len, len);
        } catch {
          // 忽略不支持 setSelectionRange 的环境
        }
      }
    }
  }, [composerInputRef, dialogOpen]);

  // 待答、待审批、预算确认等阻断态到达时立即暂停队列，避免任何自动派发或代答/代批
  useEffect(() => {
    if (hasPendingQuestion) {
      pauseScope(currentScopeKey, PAUSE_REASON_QUESTION);
    } else if (hasPendingApproval) {
      pauseScope(currentScopeKey, PAUSE_REASON_APPROVAL);
    } else if (hasBudgetConfirmation) {
      pauseScope(currentScopeKey, PAUSE_REASON_BUDGET);
    }
  }, [
    currentScopeKey,
    hasBudgetConfirmation,
    hasPendingApproval,
    hasPendingQuestion,
    pauseScope,
  ]);

  // 新目标/工作提议出现时暂停队列，防止 queued 文本被误当成方案确认
  useEffect(() => {
    if (!currentOfferKey) return;
    if (acknowledgedOfferByScopeRef.current[currentScopeKey] === currentOfferKey) return;
    pauseScope(currentScopeKey, PAUSE_REASON_OFFER);
  }, [currentOfferKey, currentScopeKey, pauseScope]);

  // 监听离线/重连：断线时暂停并保留原队列，重连后不自动乱发，等待用户核对或明确清空
  useEffect(() => {
    const onOffline = () => {
      pauseAllScopes('网络连接已断开，待发送队列已暂停并保留；恢复连接后请核对再继续或清空。');
    };
    window.addEventListener('offline', onOffline);
    return () => {
      window.removeEventListener('offline', onOffline);
    };
  }, [pauseAllScopes]);

  // 会话刷新/重连或后台实例变化：保留原条目并暂停，绝不向未知或新实例自动派发
  useEffect(() => {
    const prev = prevSessionRef.current;
    if (prev.key === sessionKey) {
      return;
    }
    const instanceChanged = Boolean(
      prev.instanceId && sessionInstanceId && prev.instanceId !== sessionInstanceId,
    );
    prevSessionRef.current = { key: sessionKey, instanceId: sessionInstanceId };
    pauseAllScopes(
      instanceChanged
        ? '后台实例已变更，原待发送队列已暂停并保留供查看、编辑或清空，不会自动发送至新实例。'
        : '会话已重新连接，待发送队列已暂停并保留；核对后可手动继续或清空。',
    );
  }, [pauseAllScopes, sessionInstanceId, sessionKey]);

  // 对话正常空闲且无阻断态、未打开队列弹窗时，严格按 FIFO 与代次顺序消费队首一条
  useEffect(() => {
    if (
      // 顾问能力未返回时绝不向 default 占位派发队列消息
      !canChat ||
      sendingChat ||
      isChatRunning ||
      inFlightChatRef.current !== null ||
      currentQueue.paused ||
      currentQueue.items.length === 0
    ) {
      return;
    }
    if (blockReason) {
      pauseScope(currentScopeKey, blockReason);
      return;
    }
    if (blockingDialogOpen) {
      return;
    }
    if (
      currentChat &&
      (currentChat.stage === 'failed' ||
        currentChat.stage === 'cancelled' ||
        currentChat.stage === 'closed')
    ) {
      return;
    }
    if (currentOfferKey && acknowledgedOfferByScopeRef.current[currentScopeKey] !== currentOfferKey) {
      pauseScope(currentScopeKey, PAUSE_REASON_OFFER);
      return;
    }
    // 开着弹窗/编辑待发项期间，即使上一轮已结束也不暗中派发队首，并转为暂停态，
    // 保证用户按 Esc、关闭弹窗或失焦时不产生任何额外网络请求。
    if (dialogOpen) {
      pauseScope(currentScopeKey, PAUSE_REASON_DIALOG_OPEN);
      return;
    }
    const [head] = currentQueue.items;
    const currentGen = scopeGenRef.current;
    if (
      head.scopeKey !== currentScopeKey ||
      head.scopeGen !== currentGen ||
      head.agentRef !== defaultAgentRef ||
      (head.instanceId && sessionInstanceId && head.instanceId !== sessionInstanceId)
    ) {
      pauseScope(
        currentScopeKey,
        '目标、实例或会话代次已变化，待发送队列已暂停，核对后可手动继续或清空。',
      );
      return;
    }
    setQueueByScope((prev) => removeQueueItemFromRecord(prev, currentScopeKey, head.commandId));
    void onDispatchMessage(head.text, {
      commandId: head.commandId,
      fromQueue: true,
      agentRef: head.agentRef,
      conversationRef: head.conversationRef || currentChat?.conversation_ref || '',
    });
  }, [
    blockReason,
    blockingDialogOpen,
    canChat,
    currentChat,
    currentOfferKey,
    currentQueue,
    currentScopeKey,
    defaultAgentRef,
    dialogOpen,
    inFlightChatRef,
    isChatRunning,
    onDispatchMessage,
    pauseScope,
    scopeGenRef,
    sendingChat,
    sessionInstanceId,
  ]);

  // 对齐 TUI F6 快捷键：无其它弹窗或抽屉打开、非组合输入、未在编辑条目时，按 F6 打开/关闭队列弹窗
  useEffect(() => {
    const onKeyDown = (e: KeyboardEvent) => {
      if (
        e.key !== 'F6' ||
        e.ctrlKey ||
        e.metaKey ||
        e.altKey ||
        e.shiftKey ||
        e.isComposing ||
        e.keyCode === 229
      ) {
        return;
      }
      if (otherDialogOpen || activeDrawerOpen) {
        return;
      }
      if (dialogOpen && editingActiveRef.current) {
        return;
      }
      e.preventDefault();
      if (dialogOpen) {
        closeDialog();
      } else {
        onOpenExclusiveDialog();
        setDialogOpen(true);
      }
    };
    window.addEventListener('keydown', onKeyDown);
    return () => window.removeEventListener('keydown', onKeyDown);
  }, [activeDrawerOpen, closeDialog, dialogOpen, onOpenExclusiveDialog, otherDialogOpen]);

  return useMemo(
    () => ({
      currentQueue,
      dialogOpen,
      blockReason,
      canResumeQueue,
      shouldEnqueueSubmit,
      hasItemsInScope,
      openDialog,
      closeDialog,
      setEditingActive,
      enqueueMessage,
      pauseScope,
      pauseAllScopes,
      bindConversationRef,
      saveItem,
      withdrawItem,
      deleteItem,
      pauseManually,
      resumeQueue,
      clearScope,
    }),
    [
      bindConversationRef,
      blockReason,
      canResumeQueue,
      clearScope,
      closeDialog,
      currentQueue,
      deleteItem,
      dialogOpen,
      enqueueMessage,
      hasItemsInScope,
      openDialog,
      pauseAllScopes,
      pauseManually,
      pauseScope,
      resumeQueue,
      saveItem,
      setEditingActive,
      shouldEnqueueSubmit,
      withdrawItem,
    ],
  );
}
