import { useLayoutEffect, useMemo, useRef } from 'react';
import type { TedaWebClient } from '../api/client';
import type { ChatEntry, ChatOut } from '../api/types';
import type { DisplayContext } from './DataDisplayBlock';

export function useDisplayContext(
  client: TedaWebClient | undefined,
  instanceId: string | undefined,
  workspaceId: string | undefined,
  allowed: boolean,
  scope: string | undefined,
  projectLabel: string | undefined,
): DisplayContext | undefined {
  const session = allowed ? client?.getSessionMeta() : undefined;
  const csrf = session?.csrf;
  const activeInstance = session?.instance_id;
  return useMemo(() => allowed && client && instanceId && workspaceId && csrf && activeInstance === instanceId
    ? { client, instanceId, workspaceId, scope, projectLabel }
    : undefined, [activeInstance, allowed, client, csrf, instanceId, projectLabel, scope, workspaceId]);
}

export function useCompletedAssistantEntries(chat: ChatOut | null | undefined, context: DisplayContext | undefined) {
  const conversation = chat?.conversation_ref;
  const scope = chat?.instance_id === context?.instanceId && context && conversation
    ? JSON.stringify([context.workspaceId, context.instanceId, context.scope, conversation]) : '';
  const seen = useRef({ scope: '', entries: new Map<number, string>() });
  const latest = useMemo(() => {
    const completed = new Map<number, string>();
    if (!scope || chat?.stage !== 'idle' || chat.error) return completed;
    const entries = chat.entries ?? [];
    for (let index = entries.length - 1; index >= 0; index--) {
      const entry = entries[index];
      if (entry.kind === 'user') break;
      if (entry.kind === 'assistant' && !entry.detail) completed.set(entry.seq, entry.text);
    }
    return completed;
  }, [chat, scope]);

  useLayoutEffect(() => {
    if (seen.current.scope !== scope) seen.current = { scope, entries: new Map() };
    for (const [seq, text] of latest) seen.current.entries.set(seq, text);
  }, [latest, scope]);

  return (entry: ChatEntry) => {
    if (!scope) return undefined;
    const completed = latest.get(entry.seq) === entry.text ||
      (seen.current.scope === scope && seen.current.entries.get(entry.seq) === entry.text);
    return completed ? context : undefined;
  };
}
