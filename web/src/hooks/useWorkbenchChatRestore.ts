import { useLayoutEffect, useMemo, useState } from 'react';
import { getRouteWindowId, readBoardField, removeBoardField, writeBoardField } from '../agents/useGoalRouting';
import type { TedaWebClient } from '../api/client';
import type { ChatOut, WebSessionOut } from '../api/types';

interface RestoreOptions {
  client: TedaWebClient;
  session: WebSessionOut;
  projectId?: string;
  workspaceId?: string;
  goalId: string | null;
  agent: string;
  chat: ChatOut | null;
  ready: boolean;
  onRestore: (scope: string, chat: ChatOut) => void;
}

interface Bookmark {
  ref: string;
  command: string;
}

function readBookmark(key: string): Bookmark | null {
  const data = readBoardField<Partial<Bookmark> | null>(key, null);
  return typeof data?.ref === 'string' && data.ref && typeof data.command === 'string' && data.command
    ? { ref: data.ref, command: data.command } : null;
}

// 仅保存已受理的对话及命令引用。正文、审批、草稿和发送动作不从书签恢复。
export function useWorkbenchChatRestore({ client, session, projectId, workspaceId, goalId, agent, chat, ready, onRestore }: RestoreOptions) {
  const key = ready && workspaceId && agent && session.expires_at ? 'workbench-chat:' + JSON.stringify([
    getRouteWindowId(), projectId ?? '', workspaceId, session.instance_id, session.expires_at, agent, goalId,
  ]) : '';
  const [attempt, setAttempt] = useState(0);
  const [failed, setFailed] = useState('');
  const pending = useMemo(() => key && !chat ? readBookmark(key) : null, [key, chat, attempt]);

  useLayoutEffect(() => {
    if (!key || !chat) return;
    if (chat.stage === 'closed') {
      removeBoardField(key);
    } else if (chat.instance_id === session.instance_id && chat.agent_ref === agent &&
      chat.conversation_ref && chat.last_command_id && !chat.budget?.needs_confirmation) {
      writeBoardField(key, { ref: chat.conversation_ref, command: chat.last_command_id });
    }
  }, [key, chat, session.instance_id, agent]);

  useLayoutEffect(() => {
    if (!pending) return;
    const ctrl = new AbortController();
    setFailed('');
    void client.getChat(pending.ref, ctrl.signal, {
      supportsDraftQuestion: true, goalId: goalId ?? undefined, restore: true,
    }).then(out => {
      if (ctrl.signal.aborted) return;
      if (out.instance_id !== session.instance_id || out.agent_ref !== agent || out.conversation_ref !== pending.ref ||
        out.last_command_id !== pending.command || !out.stage || out.stage === 'closed') {
        setFailed(key);
        return;
      }
      onRestore(goalId ?? '__initial__', out);
    }).catch(() => {
      if (!ctrl.signal.aborted) setFailed(key);
    });
    return () => ctrl.abort();
  }, [pending, key, client, session.instance_id, agent, goalId, onRestore]);

  function retry() {
    setFailed('');
    setAttempt(n => n + 1);
  }

  return {
    pending: Boolean(pending),
    failed: Boolean(pending && failed === key),
    retry,
    forget: () => { removeBoardField(key); retry(); },
  };
}
