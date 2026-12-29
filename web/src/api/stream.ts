import type { ChatOut, TaskDetailOut, TaskEventOut } from './types';

export interface SubscribeChatStreamOptions {
  conversationRef: string;
  goalId?: string;
  streamBasePath?: string;
  onData: (out: ChatOut) => void;
  onDone?: () => void;
  onError?: () => void;
}

export interface SubscribeTaskStreamOptions {
  taskId: string;
  streamBasePath?: string;
  onData: (payload: { detail: TaskDetailOut; events: TaskEventOut[] }) => void;
  onDone?: () => void;
  onError?: () => void;
}

interface ListenerEntry {
  onData: (payload: unknown) => void;
  onDone?: () => void;
  onError?: () => void;
}

interface SharedStreamChannel {
  key: string;
  url: string;
  dataEvent: string;
  source: EventSource;
  listeners: Set<ListenerEntry>;
  lastPayload?: unknown;
  done: boolean;
  disposeSource: () => void;
}

const activeChannels = new Map<string, SharedStreamChannel>();
const BROADCAST_CHANNEL_NAME = 'teda.sse.hub.v1';
let sharedBroadcast: BroadcastChannel | null = null;
let unloadBound = false;

/**
 * 解析当前页面对应的 SSE 端点路径：
 * - 单后台直达模式（/web/）：/web/api/stream
 * - 多工程网关模式（/web/projects/<id>/...）：/web/projects/<id>/web/api/stream
 */
export function resolveStreamEndpoint(explicitBase?: string): string {
  if (explicitBase && explicitBase.trim()) {
    return explicitBase.trim();
  }
  if (typeof window !== 'undefined' && window.location?.pathname) {
    const m = window.location.pathname.match(/^(\/web\/projects\/[^/]+)\//);
    if (m) {
      return `${m[1]}/web/api/stream`;
    }
  }
  return '/web/api/stream';
}

function ensureBroadcastChannel(): BroadcastChannel | null {
  if (sharedBroadcast) return sharedBroadcast;
  if (typeof BroadcastChannel !== 'function') return null;
  try {
    const bc = new BroadcastChannel(BROADCAST_CHANNEL_NAME);
    bc.onmessage = (ev: MessageEvent) => {
      const msg = ev.data as { key?: string; kind?: 'data' | 'done'; payload?: unknown } | null;
      if (!msg?.key) return;
      const ch = activeChannels.get(msg.key);
      if (!ch) return;
      if (msg.kind === 'data' && msg.payload !== undefined) {
        ch.lastPayload = msg.payload;
        for (const l of Array.from(ch.listeners)) {
          try { l.onData(msg.payload); } catch { /* 单订阅者异常不影响多读其他订阅者 */ }
        }
      } else if (msg.kind === 'done') {
        ch.done = true;
        for (const l of Array.from(ch.listeners)) {
          try { l.onDone?.(); } catch { /* 忽略 */ }
        }
      }
    };
    sharedBroadcast = bc;
    return bc;
  } catch {
    return null;
  }
}

function bindPageUnloadCleanup() {
  if (unloadBound || typeof window === 'undefined' || typeof window.addEventListener !== 'function') return;
  unloadBound = true;
  const closeAll = () => {
    for (const ch of Array.from(activeChannels.values())) {
      ch.disposeSource();
    }
    activeChannels.clear();
  };
  window.addEventListener('pagehide', closeAll);
  window.addEventListener('beforeunload', closeAll);
}

function subscribeSharedStream(
  key: string,
  url: string,
  dataEvent: string,
  listener: ListenerEntry,
): () => void {
  if (typeof EventSource !== 'function') {
    listener.onError?.();
    return () => {};
  }

  bindPageUnloadCleanup();
  const bc = ensureBroadcastChannel();

  let ch = activeChannels.get(key);
  if (!ch || ch.done) {
    if (ch) {
      ch.disposeSource();
      activeChannels.delete(key);
    }
    let source: EventSource;
    try {
      source = new EventSource(url, { withCredentials: true });
    } catch {
      listener.onError?.();
      return () => {};
    }

    const listeners = new Set<ListenerEntry>();
    let closed = false;

    const handleData = (ev: Event) => {
      if (closed) return;
      let parsed: unknown;
      try {
        parsed = JSON.parse((ev as MessageEvent).data);
      } catch {
        handleError();
        return;
      }
      channel.lastPayload = parsed;
      try { bc?.postMessage({ key, kind: 'data', payload: parsed }); } catch { /* 忽略跨标签广播错误 */ }
      for (const l of Array.from(listeners)) {
        try { l.onData(parsed); } catch { /* 单读端报错不中断多读流 */ }
      }
    };

    const handleDone = () => {
      if (closed) return;
      channel.done = true;
      disposeSource();
      activeChannels.delete(key);
      try { bc?.postMessage({ key, kind: 'done' }); } catch { /* 忽略 */ }
      for (const l of Array.from(listeners)) {
        try { l.onDone?.(); } catch { /* 忽略 */ }
      }
    };

    const handleError = () => {
      if (closed) return;
      disposeSource();
      activeChannels.delete(key);
      for (const l of Array.from(listeners)) {
        try { l.onError?.(); } catch { /* 忽略 */ }
      }
    };

    const disposeSource = () => {
      if (closed) return;
      closed = true;
      source.removeEventListener(dataEvent, handleData);
      source.removeEventListener('done', handleDone);
      source.removeEventListener('error', handleError);
      source.close();
    };

    source.addEventListener(dataEvent, handleData);
    source.addEventListener('done', handleDone);
    source.addEventListener('error', handleError);

    const channel: SharedStreamChannel = {
      key,
      url,
      dataEvent,
      source,
      listeners,
      done: false,
      disposeSource,
    };
    activeChannels.set(key, channel);
    ch = channel;
  }

  ch.listeners.add(listener);

  // 多读绑定后加入的订阅者立即拿到最新缓存快照，避免白屏等待下一帧
  if (ch.lastPayload !== undefined) {
    try {
      listener.onData(ch.lastPayload);
    } catch {
      // 忽略
    }
  }

  const boundChannel = ch;
  return () => {
    boundChannel.listeners.delete(listener);
    if (boundChannel.listeners.size === 0) {
      boundChannel.disposeSource();
      if (activeChannels.get(key) === boundChannel) {
        activeChannels.delete(key);
      }
    }
  };
}

export function subscribeChatStream(opts: SubscribeChatStreamOptions): () => void {
  const params = new URLSearchParams({ kind: 'chat', conversation_ref: opts.conversationRef });
  if (opts.goalId) params.set('goal_id', opts.goalId);
  const endpoint = resolveStreamEndpoint(opts.streamBasePath);
  const url = `${endpoint}?${params.toString()}`;
  return subscribeSharedStream(`chat:${url}`, url, 'chat', {
    onData: (payload) => opts.onData(payload as ChatOut),
    onDone: opts.onDone,
    onError: opts.onError,
  });
}

export function subscribeTaskStream(opts: SubscribeTaskStreamOptions): () => void {
  const params = new URLSearchParams({ kind: 'task', task_id: opts.taskId });
  const endpoint = resolveStreamEndpoint(opts.streamBasePath);
  const url = `${endpoint}?${params.toString()}`;
  return subscribeSharedStream(`task:${url}`, url, 'task', {
    onData: (payload) => opts.onData(payload as { detail: TaskDetailOut; events: TaskEventOut[] }),
    onDone: opts.onDone,
    onError: opts.onError,
  });
}
