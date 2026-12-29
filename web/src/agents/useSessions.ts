import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { nextCommandId, WebAPIError } from '../api/client';
import type { PreparedChatSend, TedaWebClient } from '../api/client';
import { getRouteWindowId } from './useGoalRouting';
import type { BudgetQuote, ChatOut, ChatSendArgs, WebGoalRouteExecution, WebProjectRouteExecution, WebSessionOut } from '../api/types';

export interface Thread {
  id: string;
  agent: string;
  goalId?: string;
  routeWindowId?: string;
  chat?: ChatOut;
  draft: string;
  retainedDraft?: string;
  storageIssue?: string;
  updated: string;
  busy?: boolean;
  error?: string;
  quote?: BudgetQuote;
  uncertain?: boolean;
}

export function goalConversation(threads: Thread[], goalId: string, agent: string) {
  const candidates = threads.filter(thread => thread.goalId === goalId && thread.agent === agent);
  if (candidates.length === 0) return { kind: 'new' } as const;
  if (candidates.length > 1) return { kind: 'blocked', reason: 'ambiguous' } as const;
  const [thread] = candidates;
  if (thread.chat?.stage !== 'idle' || !thread.chat.conversation_ref || thread.draft ||
      thread.busy || thread.quote || thread.uncertain || thread.error || thread.chat.budget?.needs_confirmation) {
    return { kind: 'blocked', reason: 'unavailable' } as const;
  }
  return { kind: 'continue', thread } as const;
}

type SendRoute = (WebProjectRouteExecution | WebGoalRouteExecution | { commandId: string }) & {
  armSend?: (prepared: PreparedChatSend) => Promise<boolean>;
  onSettled?: () => void;
  onArmFailed?: () => void;
};

interface Pending {
  goalRouteRef?: string;
  routeWindowId?: string;
  routeRef?: string;
  commandId: string;
  ref: string;
  agent: string;
  text: string;
  goalId?: string;
  approval?: string;
  armSend?: (prepared: PreparedChatSend) => Promise<boolean>;
  onSettled?: () => void;
  onArmFailed?: () => void;
}

interface Saved {
  id: string;
  ref: string;
  agent: string;
  goalId?: string;
  updated: string;
  routeWindowId?: string;
}

const POLL_MS = 1000;
const DRAFT_PREFIX = 'teda.agents.thread-draft:';

function draftPrefix(project: string, workspace: string) {
  return DRAFT_PREFIX + JSON.stringify([project, workspace]) + ':';
}

export function clearProjectThreadDrafts(project: string, workspace: string) {
  try {
    const prefix = draftPrefix(project, workspace);
    for (const key of Object.keys(sessionStorage)) {
      if (key.startsWith(prefix)) sessionStorage.removeItem(key);
    }
  } catch { /* 浏览器存储已被禁用，仍须继续注销。 */ }
}

const STORE_PREFIX = 'teda.agents.sessions:';

let localSeq = 0;

function newLocalId(): string {
  localSeq += 1;
  return `t-${Date.now().toString(36)}-${localSeq.toString(36)}-${Math.random().toString(36).slice(2, 8)}`;
}

function storageKey(session: WebSessionOut, projectScope: string): string {
  return `${STORE_PREFIX}${projectScope ? encodeURIComponent(projectScope) + ':' : ''}${encodeURIComponent(session.instance_id)}:${encodeURIComponent(session.expires_at)}`;
}

function readSaved(key: string): Saved[] {
  try {
    const raw = sessionStorage.getItem(key);
    if (!raw) return [];
    const data: unknown = JSON.parse(raw);
    if (!Array.isArray(data)) return [];
    const out: Saved[] = [];
    const ids = new Set<string>();
    const refs = new Set<string>();
    for (const item of data as unknown[]) {
      if (!item || typeof item !== 'object') continue;
      const x = item as Record<string, unknown>;
      if (
        typeof x.id !== 'string' ||
        typeof x.ref !== 'string' ||
        typeof x.agent !== 'string' ||
        typeof x.updated !== 'string'
      ) {
        continue;
      }
      if (x.routeWindowId && x.routeWindowId !== getRouteWindowId()) continue;
      if (!x.id || !x.ref || !x.agent) continue;
      if (ids.has(x.id) || refs.has(x.ref)) continue;
      ids.add(x.id);
      refs.add(x.ref);
      out.push({
        id: x.id, ref: x.ref, agent: x.agent, updated: x.updated,
        routeWindowId: typeof x.routeWindowId === 'string' ? x.routeWindowId : undefined, goalId: typeof x.goalId === 'string' ? x.goalId : undefined,
      });
    }
    try {
      // 迁移旧记录：移除 pending 中的正文、routeRef 与 goalRouteRef 等敏感字段。
      sessionStorage.setItem(key, JSON.stringify((data as unknown[]).map(item => {
        if (!item || typeof item !== 'object') return item;
        const { pending: _legacyPending, ...rest } = item as Record<string, unknown>;
        return rest;
      })));
    } catch { /* 存储不可用时忽略。 */ }
    return out;
  } catch {
    return [];
  }
}

function errorText(err: unknown, fallback: string): string {
  if (err instanceof Error && err.message) return err.message;
  if (typeof err === 'string' && err) return err;
  if (err && typeof err === 'object') {
    const message = (err as { message?: unknown }).message;
    if (typeof message === 'string' && message) return message;
  }
  return fallback;
}

function isRunningStage(stage?: string): boolean {
  return stage === 'starting' || stage === 'responding' || stage === 'cancelling';
}

function isClosedStage(stage?: string): boolean { return stage === 'closed'; }

function isLiveStage(stage?: string): boolean {
  return isRunningStage(stage) || stage === 'recovering';
}

function clearSentDraft(current: string, sent: string): string {
  return current === sent ? '' : current;
}

function mergeRemote(t: Thread, chat: ChatOut, now: string, keepQuote: boolean): Thread {
  const quote = chat.budget?.needs_confirmation && keepQuote ? chat.budget : t.quote;
  return { ...t, chat, updated: now, error: chat.error || undefined, quote };
}

function receiptInstances(chat: ChatOut): string[] {
  const r = chat as ChatOut & {
    instance_id?: unknown;
    backend_instance_id?: unknown;
    instance?: unknown;
  };
  const out: string[] = [];
  for (const v of [r.instance_id, r.backend_instance_id, r.instance]) {
    if (typeof v === 'string') out.push(v);
  }
  return out;
}

function checkInstance(chat: ChatOut, expected: string, required: boolean): string | null {
  const vals = receiptInstances(chat);
  if (vals.length === 0) return required ? '回执缺少实例标识' : null;
  return vals.every(v => v === expected) ? null : '回执实例不匹配';
}

function checkAgent(chat: ChatOut, expected: string, required: boolean): string | null {
  const agent = chat.agent_ref;
  if (typeof agent === 'string' && agent.length > 0) {
    return agent === expected ? null : '回执 agent 不匹配';
  }
  return required ? '回执缺少 agent' : null;
}

function checkRef(chat: ChatOut, expected: string, required: boolean): string | null {
  const ref = chat.conversation_ref;
  if (typeof ref === 'string' && ref.length > 0) {
    return expected.length > 0 && ref !== expected ? '回执会话引用不匹配' : null;
  }
  return required ? '回执缺少会话引用' : null;
}

function checkSendReceipt(
  value: ChatOut | null | undefined,
  instanceId: string,
  command: Pending,
): string | null {
  if (!value || typeof value !== 'object') return '回执无效';
  const inst = checkInstance(value, instanceId, true);
  if (inst) return inst;
  const needs = value.budget?.needs_confirmation === true;
  const agent = checkAgent(value, command.agent, !needs);
  if (agent) return agent;
  if (command.goalRouteRef && (!needs && value.goal_route_ref !== command.goalRouteRef ||
      (value.last_command_id && value.last_command_id !== command.commandId))) return '回执目标或提交编号不符';
  return checkRef(value, command.ref, !needs);
}

function checkRemoteReceipt(
  value: ChatOut | null | undefined,
  instanceId: string,
  ref: string,
  agent: string,
  requireInstance: boolean,
): string | null {
  if (!value || typeof value !== 'object') return '回执无效';
  const inst = checkInstance(value, instanceId, requireInstance);
  if (inst) return inst;
  const r = checkRef(value, ref, true);
  if (r) return r;
  return checkAgent(value, agent, false);
}

export function useSessions(
  client: TedaWebClient,
  session: WebSessionOut,
  active: boolean,
  projectScope = '',
  workspace = '',
): {
  threads: Thread[];
  create: (agent: string, goalId?: string) => string;
  draft: (id: string, text: string) => void;
  retain: (id: string, save: boolean) => void;
  send: (id: string, route?: SendRoute) => void;
  sendForGoal: (goalId: string, agent: string, text: string, route?: SendRoute) => boolean;
  watchAccepted: (commandId: string, listener: (chat: ChatOut) => void) => () => void;
  confirm: (id: string) => void;
  abandon: (id: string) => void;
  retry: (id: string) => void;
  cancel: (id: string) => void;
  refresh: () => void;
} {
  const [threads, setThreads] = useState<Thread[]>([]);
  const threadsRef = useRef<Thread[]>([]);
  const clientRef = useRef(client);
  clientRef.current = client;
  const sessionRef = useRef(session);
  sessionRef.current = session;
  const activeRef = useRef(active);
  activeRef.current = active;
  const key = storageKey(session, projectScope);

  const draftKey = useCallback((item: Pick<Thread, 'goalId' | 'agent' | 'id'>, ref: string) =>
    draftPrefix(projectScope, workspace) + JSON.stringify([key, item.goalId, item.agent, item.id, ref]), [key, projectScope, workspace]);

  const genRef = useRef(0);
  const abortRef = useRef<AbortController | null>(null);
  const readyKeyRef = useRef('');
  const refsRef = useRef<Map<string, string>>(new Map());
  const pendingRef = useRef<Map<string, Pending>>(new Map());
  const restoringRef = useRef<Set<string>>(new Set());
  const brokenRef = useRef<Set<string>>(new Set());
  const versionRef = useRef<Map<string, number>>(new Map());
  const pollLockRef = useRef(0);
  const pollTokenRef = useRef(0);
  const refreshQueuedRef = useRef(false);
  const acceptedListenersRef = useRef<Map<string, Set<(chat: ChatOut) => void>>>(new Map());

  const watchAccepted = useCallback((commandId: string, listener: (chat: ChatOut) => void) => {
    let listeners = acceptedListenersRef.current.get(commandId);
    if (!listeners) {
      listeners = new Set();
      acceptedListenersRef.current.set(commandId, listeners);
    }
    listeners.add(listener);
    return () => {
      const current = acceptedListenersRef.current.get(commandId);
      if (!current) return;
      current.delete(listener);
      if (current.size === 0) acceptedListenersRef.current.delete(commandId);
    };
  }, []);

  const notifyAccepted = useCallback((commandId: string, chat: ChatOut) => {
    const listeners = acceptedListenersRef.current.get(commandId);
    if (!listeners) return;
    acceptedListenersRef.current.delete(commandId);
    for (const listener of listeners) listener(chat);
  }, []);

  const goalSendAccepted = useCallback((pending: Pending | undefined, threadGoalId: string | undefined, chat: ChatOut) => {
    if (!pending?.goalId || threadGoalId !== pending.goalId) return false;
    if (chat.budget?.needs_confirmation === true) return false;
    if (chat.stage === 'failed' || chat.stage === 'cancelled' || chat.stage === 'closed' || Boolean(chat.error)) return false;
    if (!chat.last_command_id || chat.last_command_id !== pending.commandId) return false;
    if (checkInstance(chat, sessionRef.current.instance_id, true)) return false;
    if (typeof chat.conversation_ref !== 'string' || !chat.conversation_ref) return false;
    if (pending.ref && chat.conversation_ref !== pending.ref) return false;
    if (chat.agent_ref && chat.agent_ref !== pending.agent) return false;
    if (pending.goalRouteRef && chat.goal_route_ref !== pending.goalRouteRef) return false;
    return true;
  }, []);

  const isCurrent = useCallback(() => {
    const current = clientRef.current.getSessionMeta();
    const expected = sessionRef.current;
    return readyKeyRef.current === storageKey(expected, projectScope) &&
      current?.instance_id === expected.instance_id && current.csrf === expected.csrf;
  }, [projectScope]);

  const patchThread = useCallback((id: string, fn: (t: Thread) => Thread) => {
    const current = threadsRef.current;
    const index = current.findIndex(t => t.id === id);
    if (index < 0) return;
    const next = current.slice();
    next[index] = fn(current[index]);
    threadsRef.current = next;
    setThreads(next);
  }, []);

  const retain = useCallback((id: string, save: boolean) => {
    const thread = threadsRef.current.find(item => item.id === id);
    const ref = refsRef.current.get(id);
    if (!ref || !thread || !isCurrent() || restoringRef.current.has(id) || brokenRef.current.has(id)) return;
    try {
      const storage = draftKey(thread, ref);
      if (save && thread.draft) sessionStorage.setItem(storage, thread.draft);
      else sessionStorage.removeItem(storage);
      patchThread(id, current => ({ ...current, retainedDraft: save ? current.draft : undefined, storageIssue: undefined }));
    } catch {
      patchThread(id, current => ({ ...current, storageIssue: save
        ? '暂存失败，请先复制本页内容。' : '未能清理本机暂存，请重试。' }));
    }
  }, [draftKey, isCurrent, patchThread]);

  useEffect(() => {
    if (!threads.some(t => t.chat && t.draft !== (t.retainedDraft ?? ''))) return;
    const warn = (event: BeforeUnloadEvent) => {
      event.preventDefault();
      event.returnValue = true;
    };
    window.addEventListener('beforeunload', warn);
    return () => window.removeEventListener('beforeunload', warn);
  }, [threads]);

  const persist = useCallback(() => {
    const storeKey = storageKey(sessionRef.current, projectScope);
    if (readyKeyRef.current !== storeKey) return;
    const data: Saved[] = [];
    for (const t of threadsRef.current) {
      const ref = refsRef.current.get(t.id) ?? '';
      if (!ref) continue;
      // 只存会话恢复所需标识；正文、routeRef 与 goalRouteRef 仅留内存。
      data.push({ id: t.id, ref, agent: t.agent, goalId: t.goalId, updated: t.updated, routeWindowId: t.routeWindowId });
    }
    try {
      sessionStorage.setItem(storeKey, JSON.stringify(data));
    } catch {
      // 忽略存储不可用
    }
  }, [projectScope]);

  const bumpVersion = useCallback((id: string) => {
    versionRef.current.set(id, (versionRef.current.get(id) ?? 0) + 1);
  }, []);

  const applyRemote = useCallback(
    (gen: number, id: string, chat: ChatOut, ref: string) => {
      if (genRef.current !== gen) return;
      refsRef.current.set(id, ref);
      brokenRef.current.delete(id);
      const now = new Date().toISOString();
      const pending = pendingRef.current.get(id);
      const threadGoal = threadsRef.current.find(t => t.id === id)?.goalId;
      if (goalSendAccepted(pending, threadGoal, chat)) {
        if (threadsRef.current.find(t => t.id === id)?.retainedDraft === pending?.text && pending) retain(id, false);
        pendingRef.current.delete(id);
        if (pending) notifyAccepted(pending.commandId, chat);
        patchThread(id, t => ({
          ...mergeRemote(t, chat, now, false), uncertain: undefined, error: undefined, quote: undefined,
          draft: pending ? clearSentDraft(t.draft, pending.text) : t.draft,
        }));
      } else {
        patchThread(id, t => mergeRemote(t, chat, now, Boolean(pending)));
      }
      persist();
    },
    [goalSendAccepted, notifyAccepted, patchThread, persist, retain],
  );

  const baseAllowed = useCallback((t: Thread): boolean => {
    if (t.busy) return false;
    const stage = t.chat?.stage;
    if (isRunningStage(stage) || isClosedStage(stage)) return false;
    if (restoringRef.current.has(t.id) || brokenRef.current.has(t.id)) return false;
    return true;
  }, []);

  const runPoll = useCallback(
    async (allThreads: boolean) => {
      if (!isCurrent()) return;
      if (pollLockRef.current !== 0) {
        if (allThreads) refreshQueuedRef.current = true;
        return;
      }
      const token = ++pollTokenRef.current;
      pollLockRef.current = token;
      const gen = genRef.current;
      const signal = abortRef.current?.signal;
      let includeIdle = allThreads;
      try {
        while (genRef.current === gen && !signal?.aborted && isCurrent()) {
          refreshQueuedRef.current = false;
          // 串行轮询：锁内按序 getChat，旧版本响应直接丢弃
          const ids = threadsRef.current
            .filter(t => {
              if (t.busy || restoringRef.current.has(t.id)) return false;
              const ref = refsRef.current.get(t.id) ?? t.chat?.conversation_ref;
              if (!ref) return false;
              if (includeIdle) return true;
              if (brokenRef.current.has(t.id)) return false;
              return isLiveStage(t.chat?.stage) || !!t.uncertain;
            })
            .map(t => t.id);

          for (const id of ids) {
            if (genRef.current !== gen || signal?.aborted || !isCurrent()) break;
            const t = threadsRef.current.find(x => x.id === id);
            if (!t) continue;
            if (t.busy || restoringRef.current.has(id)) continue;
            const ref = refsRef.current.get(id) ?? t.chat?.conversation_ref;
            if (!ref) continue;
            if (!includeIdle) {
              if (brokenRef.current.has(id)) continue;
              if (!isLiveStage(t.chat?.stage) && !t.uncertain) continue;
            }
            const version = versionRef.current.get(id) ?? 0;
            try {
              const chat = await (t.goalId
                ? clientRef.current.getChat(ref, signal, { goalId: t.goalId })
                : clientRef.current.getChat(ref, signal));
              if (genRef.current !== gen || signal?.aborted || !isCurrent()) return;
              if ((versionRef.current.get(id) ?? 0) !== version) continue;
              if ((refsRef.current.get(id) ?? t.chat?.conversation_ref) !== ref) continue;
              const current = threadsRef.current.find(x => x.id === id);
              if (!current || current.busy) continue;
              const problem = checkRemoteReceipt(
                chat,
                sessionRef.current.instance_id,
                ref,
                current.agent,
                false,
              );
              if (problem) {
                patchThread(id, x => ({ ...x, error: problem }));
                continue;
              }
              applyRemote(gen, id, chat, ref);
            } catch (e) {
              if (genRef.current !== gen || signal?.aborted || !isCurrent()) return;
              if ((versionRef.current.get(id) ?? 0) !== version) continue;
              patchThread(id, x => ({
                ...x,
                error: errorText(e, includeIdle ? '刷新失败' : '轮询失败'),
              }));
            }
          }

          if (refreshQueuedRef.current && genRef.current === gen) {
            refreshQueuedRef.current = false;
            includeIdle = true;
            continue;
          }
          break;
        }
      } finally {
        if (pollLockRef.current === token) pollLockRef.current = 0;
      }
    },
    [applyRemote, isCurrent, patchThread],
  );

  const runCommand = useCallback(
    (id: string, command: Pending) => {
      if (!isCurrent()) return;
      const gen = genRef.current;
      const signal = abortRef.current?.signal;
      const expectedInstance = sessionRef.current.instance_id;
      pendingRef.current.set(id, command);
      bumpVersion(id);
      patchThread(id, t => ({ ...t, busy: true, error: undefined }));

      if (command.goalRouteRef) persist();
      const args: ChatSendArgs = {
        conversation_ref: command.ref,
        agent_ref: command.agent,
        command_id: command.commandId,
        text: command.text,
        ...(command.goalId ? { goal_id: command.goalId } : {}),
        ...(command.goalRouteRef ? { goal_route_ref: command.goalRouteRef, route_window_id: command.routeWindowId } : {}),
      };
      if (command.approval !== undefined) args.budget_approval = command.approval;
      const prepared = clientRef.current.prepareChatSend(args, command.routeRef);

      void (async () => {
        const markUncertain = (message: string) => {
          patchThread(id, t => ({ ...t, busy: false, uncertain: true, error: message }));
        };
        let sendEntered = false;
        try {
          if (command.armSend && command.approval === undefined) {
            const armed = await command.armSend(prepared);
            if (!armed) {
              if (genRef.current !== gen || !isCurrent()) return;
              pendingRef.current.delete(id);
              bumpVersion(id);
              command.onArmFailed?.();
              patchThread(id, t => ({ ...t, busy: false, uncertain: false, error: '原发送登记失败，原消息未发出。' }));
              return;
            }
            if (genRef.current !== gen || !isCurrent() || !threadsRef.current.some(t => t.id === id)) {
              pendingRef.current.delete(id);
              bumpVersion(id);
              if (genRef.current === gen && isCurrent()) {
                patchThread(id, t => ({ ...t, busy: false, uncertain: false, error: '当前会话已变化，原消息未发出。' }));
              }
              return;
            }
          }
          sendEntered = true;
          const receipt = await clientRef.current.sendChatPrepared(prepared, signal);
          if (genRef.current !== gen || !isCurrent()) return;
          bumpVersion(id);

          const problem = checkSendReceipt(receipt, expectedInstance, command);
          if (problem) {
            markUncertain(problem);
            return;
          }

          const quote = receipt.budget;
          if (quote?.needs_confirmation) {
            const current = pendingRef.current.get(id) ?? command;
            pendingRef.current.set(id, { ...current, approval: undefined });
            const now = new Date().toISOString();
            patchThread(id, t => ({
              ...t,
              busy: false,
              quote,
              uncertain: undefined,
              error: receipt.error || undefined,
              updated: now,
            }));
            persist();
            return;
          }

          const nextRef = receipt.conversation_ref;
          if (!nextRef) {
            markUncertain('回执缺少会话引用');
            return;
          }
          const conflict = Array.from(refsRef.current.entries()).some(
            ([tid, r]) => tid !== id && r === nextRef,
          );
          if (conflict) {
            markUncertain('回执会话引用与已有会话冲突');
            return;
          }

          refsRef.current.set(id, nextRef);
          if (threadsRef.current.find(item => item.id === id)?.retainedDraft !== undefined) retain(id, false);
          pendingRef.current.delete(id);
          if (command.goalId ? goalSendAccepted(command, threadsRef.current.find(t => t.id === id)?.goalId, receipt)
            : receipt.last_command_id === command.commandId && !receipt.error) {
            notifyAccepted(command.commandId, receipt);
          }
          brokenRef.current.delete(id);
          const now = new Date().toISOString();
          patchThread(id, t => ({
            ...mergeRemote(t, receipt, now, false),
            busy: false,
            quote: undefined,
            uncertain: undefined,
            draft: clearSentDraft(t.draft, command.text),
          }));
          persist();
        } catch (e) {
          if (genRef.current !== gen || !isCurrent()) return;
          bumpVersion(id);
          if (!command.goalRouteRef && command.routeRef && e instanceof WebAPIError && e.code === 'ProjectRouteStale') {
            pendingRef.current.set(id, { ...command, routeRef: undefined });
            markUncertain(e.message);
            return;
          }
          markUncertain(errorText(e, '发送未确认，请核对后重试'));
        } finally {
          if (sendEntered) command.onSettled?.();
        }
      })();
    },
    [bumpVersion, goalSendAccepted, isCurrent, notifyAccepted, patchThread, persist, retain],
  );

  const create = useCallback((agent: string, goalId?: string, routeWindowId?: string): string => {
    const id = newLocalId();
    const now = new Date().toISOString();
    const next = [...threadsRef.current, { id, agent, goalId, routeWindowId, draft: '', updated: now }];
    threadsRef.current = next;
    setThreads(next);
    return id;
  }, []);

  const draft = useCallback(
    (id: string, text: string) => {
      patchThread(id, t => ({ ...t, draft: text }));
    },
    [patchThread],
  );

  const send = useCallback(
    (id: string, route?: SendRoute) => {
      const t = threadsRef.current.find(x => x.id === id);
      if (!t || !baseAllowed(t)) return;
      if (t.quote || t.uncertain || pendingRef.current.has(id)) return;
      const text = t.draft;
      if (!text.trim()) return;
      const ref = refsRef.current.get(id) ?? t.chat?.conversation_ref ?? '';
      if (t.chat?.stage === 'recovering' && !ref) return;
      const goalRoute = route && 'goalRouteRef' in route ? route : undefined;
      const routeRef = route && 'routeRef' in route ? route.routeRef : undefined;
      runCommand(id, {
        commandId: route?.commandId ?? nextCommandId(), routeRef, ref, agent: t.agent, text, goalId: t.goalId,
        goalRouteRef: goalRoute?.goalRouteRef, routeWindowId: goalRoute?.routeWindowId,
        armSend: route?.armSend, onSettled: route?.onSettled, onArmFailed: route?.onArmFailed,
      });
    },
    [baseAllowed, runCommand],
  );

  const sendForGoal = useCallback((goalId: string, agent: string, text: string, route?: SendRoute) => {
    if (!isCurrent() || !text.trim()) return false;
    const windowId = route && 'goalRouteRef' in route ? route.routeWindowId : undefined;
    const candidates = threadsRef.current.filter(thread => thread.routeWindowId === windowId);
    if (windowId && candidates.some(thread => thread.goalId === goalId && thread.agent === agent &&
        (pendingRef.current.get(thread.id)?.commandId === route?.commandId ||
          thread.chat?.last_command_id === route?.commandId))) return true;
    const target = goalConversation(candidates, goalId, agent);
    if (target.kind === 'blocked') return false;
    if (target.kind === 'continue' && !baseAllowed(target.thread)) return false;
    const id = target.kind === 'continue' ? target.thread.id : create(agent, goalId, windowId);
    draft(id, text);
    send(id, route);
    return true;
  }, [baseAllowed, create, draft, isCurrent, send]);

  const confirm = useCallback(
    (id: string) => {
      const t = threadsRef.current.find(x => x.id === id);
      if (!t || !baseAllowed(t)) return;
      const quote = t.quote;
      const pending = pendingRef.current.get(id);
      if (!quote || !quote.needs_confirmation || !pending) return;
      runCommand(id, { ...pending, approval: quote.approval_id });
    },
    [baseAllowed, runCommand],
  );

  const abandon = useCallback(
    (id: string) => {
      const t = threadsRef.current.find(x => x.id === id);
      if (!t || t.busy) return;
      const pending = pendingRef.current.get(id);
      if (!t.quote && !t.uncertain && !pending) return;
      pendingRef.current.delete(id);
      bumpVersion(id);
      if (t.routeWindowId && !refsRef.current.has(id) && !t.chat?.conversation_ref) {
        const remaining = threadsRef.current.filter(thread => thread.id !== id);
        threadsRef.current = remaining;
        setThreads(remaining);
        persist();
        return;
      }
      const now = new Date().toISOString();
      patchThread(id, x => ({
        ...x,
        quote: undefined,
        uncertain: undefined,
        error: undefined,
        draft: pending?.goalRouteRef ? clearSentDraft(x.draft, pending.text) : x.draft,
        updated: now,
      }));
      persist();
    },
    [bumpVersion, patchThread, persist],
  );

  const retry = useCallback(
    (id: string) => {
      const t = threadsRef.current.find(x => x.id === id);
      if (!t || !t.uncertain || !baseAllowed(t)) return;
      const pending = pendingRef.current.get(id);
      if (!pending) return;
      if (t.quote?.needs_confirmation && !pending.approval) return;
      runCommand(id, pending);
    },
    [baseAllowed, runCommand],
  );

  const cancel = useCallback(
    (id: string) => {
      if (!isCurrent()) return;
      const t = threadsRef.current.find(x => x.id === id);
      if (!t || t.busy) return;
      const ref = refsRef.current.get(id) ?? t.chat?.conversation_ref;
      const last = t.chat?.last_command_id;
      if (!ref || !last) return;
      if (isClosedStage(t.chat?.stage)) return;
      refsRef.current.set(id, ref);
      const gen = genRef.current;
      const signal = abortRef.current?.signal;
      const expectedInstance = sessionRef.current.instance_id;
      const agent = t.agent;
      bumpVersion(id);
      patchThread(id, x => ({ ...x, busy: true }));

      void (async () => {
        try {
          const receipt = await clientRef.current.cancelChat(
            { conversation_ref: ref, command_id: last, ...(t.goalId ? { goal_id: t.goalId } : {}) },
            signal,
          );
          if (genRef.current !== gen || !isCurrent()) return;
          bumpVersion(id);
          const problem = checkRemoteReceipt(receipt, expectedInstance, ref, agent, false);
          if (problem) {
            patchThread(id, x => ({ ...x, busy: false, error: problem }));
            if (activeRef.current) void runPoll(false);
            return;
          }
          brokenRef.current.delete(id);
          const now = new Date().toISOString();
          const keepQuote = pendingRef.current.has(id);
          patchThread(id, x => ({ ...mergeRemote(x, receipt, now, keepQuote), busy: false }));
          persist();
        } catch (e) {
          if (genRef.current !== gen || !isCurrent()) return;
          bumpVersion(id);
          patchThread(id, x => ({
            ...x,
            busy: false,
            error: errorText(e, '取消失败'),
          }));
        }
        if (genRef.current === gen && activeRef.current) void runPoll(false);
      })();
    },
    [bumpVersion, isCurrent, patchThread, persist, runPoll],
  );

  const refresh = useCallback(() => {
    void runPoll(true);
  }, [runPoll]);

  useEffect(() => {
    const gen = ++genRef.current;
    abortRef.current?.abort();
    const controller = new AbortController();
    abortRef.current = controller;
    pollTokenRef.current += 1;
    pollLockRef.current = 0;
    refreshQueuedRef.current = false;
    readyKeyRef.current = '';
    refsRef.current = new Map();
    pendingRef.current = new Map();
    restoringRef.current = new Set();
    brokenRef.current = new Set();
    versionRef.current = new Map();
    acceptedListenersRef.current.clear();

    const saved = readSaved(key);
    const restored: Thread[] = [];
    for (const s of saved) {
      if (s.ref) {
        refsRef.current.set(s.id, s.ref);
        restoringRef.current.add(s.id);
      }
      restored.push({
        id: s.id, agent: s.agent, goalId: s.goalId, routeWindowId: s.routeWindowId, draft: '', updated: s.updated,
      });
    }
    threadsRef.current = restored;
    setThreads(restored);
    readyKeyRef.current = key;

    for (const s of saved) {
      const id = s.id;
      const ref = s.ref;
      if (!ref) continue;
      const agent = s.agent;
      const version = versionRef.current.get(id) ?? 0;
      void (async () => {
        try {
          if (!isCurrent()) return;
          const chat = await (s.goalId
            ? clientRef.current.getChat(ref, controller.signal, { goalId: s.goalId })
            : clientRef.current.getChat(ref, controller.signal));
          if (genRef.current !== gen || controller.signal.aborted || !isCurrent()) return;
          if ((versionRef.current.get(id) ?? 0) !== version) return;
          const problem = checkRemoteReceipt(
            chat,
            sessionRef.current.instance_id,
            ref,
            agent,
            false,
          );
          if (problem) {
            brokenRef.current.add(id);
            patchThread(id, t => ({ ...t, error: problem }));
            return;
          }
          applyRemote(gen, id, chat, ref);
          // 只在原会话回执核验后恢复。读取期间用户输入的新稿优先。
          try {
            const retained = sessionStorage.getItem(draftKey(s, ref));
            if (retained) patchThread(id, t => ({ ...t, draft: t.draft || retained, retainedDraft: retained }));
          } catch {
            patchThread(id, t => ({ ...t, storageIssue: '无法读取本机暂存。请先复制本页内容。' }));
          }
        } catch (e) {
          if (genRef.current !== gen || controller.signal.aborted || !isCurrent()) return;
          if ((versionRef.current.get(id) ?? 0) !== version) return;
          brokenRef.current.add(id);
          patchThread(id, t => ({ ...t, error: errorText(e, '会话恢复失败') }));
        } finally {
          if (genRef.current === gen) restoringRef.current.delete(id);
        }
      })();
    }

    return () => {
      controller.abort();
      if (genRef.current === gen) genRef.current += 1;
      pollTokenRef.current += 1;
      pollLockRef.current = 0;
      refreshQueuedRef.current = false;
    };
  }, [key, draftKey, applyRemote, isCurrent, patchThread]);

  useEffect(() => {
    if (!active) return;
    const timer = setInterval(() => {
      void runPoll(false);
    }, POLL_MS);
    return () => clearInterval(timer);
  }, [active, runPoll]);

  return useMemo(() => ({ threads, create, draft, retain, send, sendForGoal, watchAccepted, confirm, abandon, retry, cancel, refresh }),
    [threads, create, draft, retain, send, sendForGoal, watchAccepted, confirm, abandon, retry, cancel, refresh]);
}
