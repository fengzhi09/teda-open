export type SendMode = 'manual' | 'delayed' | 'direct';
export type Phase = 'idle' | 'merging' | 'thinking' | 'ready' | 'countdown' | 'manual' | 'sent';
export interface DraftResult {
  draft: string;
  can_send: boolean;
  reason: string;
  model: string;
  elapsed_ms: number;
  total_tokens?: number;
  profession?: { name: string; version: number; sha256: string };
}
export type Generate = (messages: string[], signal: AbortSignal) => Promise<DraftResult>;
export interface DeskMessage {
  id: string;
  from: 'buyer' | 'seller';
  text: string;
  at: number;
  receiptId?: string;
}
export interface Receipt {
  id: string;
  messageIds: string[];
  mode: SendMode;
  receivedAt: number;
  filledAt?: number;
  sentAt: number;
  deliveredAt: number;
  elapsedMs: number;
  waitMs: number;
  level: 'normal' | 'slow' | 'timeout';
}
export interface DeskState {
  buyer: string;
  mode: SendMode;
  phase: Phase;
  messages: DeskMessage[];
  receipts: Receipt[];
  pendingIds: string[];
  draft: string;
  note: string;
  result?: DraftResult;
  receivedAt?: number;
  filledAt?: number;
  sendAt?: number;
  now: number;
}
const mergeMs = 350;
const reviewMs = 5000;
const deadlineMs = 8000;
const timeOrigin = performance.timeOrigin;

function now(): number {
  return timeOrigin + performance.now();
}

function initial(buyer: string): DeskState {
  return {
    buyer, mode: 'manual', phase: 'idle', messages: [], receipts: [], pendingIds: [],
    draft: '', note: '', now: now(),
  };
}

function normalized(text: string) {
  return text.normalize('NFKC').replace(/\s+/gu, '').trim();
}

function level(elapsed: number): Receipt['level'] {
  return elapsed <= 5000 ? 'normal' : elapsed <= deadlineMs ? 'slow' : 'timeout';
}

/**
 * One isolated demonstration store. Only the selected buyer may be automated.
 * Delivery is an in-memory write to that buyer's inbox; there is no IM transport.
 */
export class DeskChannel {
  private state: DeskState;
  private readonly conversations = new Map<string, DeskState>();
  private readonly listeners = new Set<() => void>();
  private readonly storeDeliveries: number[] = [];
  private serial = 0;
  private batch?: AbortController;
  private timer?: ReturnType<typeof setTimeout>;
  private merge?: ReturnType<typeof setTimeout>;

  constructor(private readonly generate: Generate, buyer = 'A') {
    this.state = initial(buyer);
  }

  subscribe = (listener: () => void) => {
    this.listeners.add(listener);
    return () => { this.listeners.delete(listener); };
  };

  getSnapshot = () => this.state;

  private update(patch: Partial<DeskState>) {
    this.state = { ...this.state, ...patch, now: now() };
    for (const listener of this.listeners) listener();
  }

  private invalidate() {
    this.batch?.abort();
    this.batch = undefined;
    clearTimeout(this.timer);
    clearTimeout(this.merge);
    document.removeEventListener('visibilitychange', this.onVisibility);
    window.removeEventListener('pagehide', this.stop);
  }

  private onVisibility = () => {
    if (document.hidden) this.stop();
  };

  private takeOver(note: string, draft = this.state.draft) {
    this.invalidate();
    this.update({
      mode: 'manual', phase: this.state.pendingIds.length ? 'manual' : this.state.phase,
      draft, note, sendAt: undefined,
    });
  }

  stop = () => {
    this.takeOver('已停止自动处理，未发送的内容保留在当前示例会话。');
  };

  cancel() {
    this.takeOver('已取消自动处理，保留草稿。');
  }

  edit(text: string) {
    this.takeOver('人工编辑中，不会自动发送。', text);
  }

  selectBuyer(buyer: string) {
    if (!buyer || buyer === this.state.buyer) return;
    this.stop();
    this.conversations.set(this.state.buyer, this.state);
    this.state = this.conversations.get(buyer) ?? initial(buyer);
    this.update({});
  }

  /** Only later messages may use the new mode. Switching modes never submits a pending draft. */
  setMode(mode: SendMode) {
    if (mode === this.state.mode) return;
    if (this.state.pendingIds.length) {
      this.takeOver('本轮已转人工。新模式从下一轮开始，当前草稿不会补发。');
    }
    this.update({ mode });
  }

  getMessage(text: string, id = 'buyer-' + ++this.serial) {
    const s = this.state;
    if (!text.trim() || !id || id.startsWith('delivery-')) return;
    if (s.messages.some(m => m.id === id)) {
      this.update({ note: '已忽略重复投递，不会再次拟稿或发送。' });
      return;
    }
    this.invalidate();
    const at = now();
    const pendingIds = [...s.pendingIds, id];
    const messages: DeskMessage[] = [...s.messages, { id, text, at, from: 'buyer' }];
    const receivedAt = s.receivedAt ?? at;
    if (s.phase === 'manual' && s.pendingIds.length) {
      this.update({ messages, pendingIds, note: '收到追问，保留当前人工草稿，请合并核对后再发送。' });
      return;
    }
    this.update({
      messages, pendingIds, receivedAt, phase: 'merging', draft: '', result: undefined,
      filledAt: undefined, sendAt: undefined,
      note: pendingIds.length === 1 ? '正在接收买家问题。' : '已合并追问，旧稿与倒计时已作废。',
    });
    if (document.hidden) {
      this.stop();
      return;
    }
    document.addEventListener('visibilitychange', this.onVisibility);
    window.addEventListener('pagehide', this.stop);
    const batch = this.batch = new AbortController();
    const questions = messages.slice(-pendingIds.length).map(item => item.text);
    this.merge = setTimeout(() => void this.prepare(batch, questions), mergeMs);
    this.tick(batch);
  }

  private tick(batch: AbortController) {
    if (batch !== this.batch) return;
    const { receivedAt, sendAt } = this.state;
    if (receivedAt === undefined) return;
    const at = now();
    if (at - receivedAt > deadlineMs) {
      this.takeOver('本轮超过 8 秒，已转人工，不再自动发送。');
      return;
    }
    if (sendAt !== undefined && at >= sendAt) {
      this.deliver('delayed');
      return;
    }
    this.update({});
    const due = sendAt ?? receivedAt + deadlineMs;
    this.timer = setTimeout(() => this.tick(batch), Math.max(1, Math.min(100, Math.ceil(due - at))));
  }

  private async prepare(batch: AbortController, messages: string[]) {
    if (this.batch !== batch) return;
    const remaining = deadlineMs - (now() - this.state.receivedAt!);
    if (remaining <= 0) {
      this.takeOver('本轮超过 8 秒，已转人工，不再自动发送。');
      return;
    }
    this.update({ phase: 'thinking', note: '正在拟稿，尚未发送。' });
    try {
      const signal = AbortSignal.any([batch.signal, AbortSignal.timeout(Math.ceil(remaining))]);
      const result = await this.generate(messages, signal);
      if (this.batch !== batch) return;
      if (signal.aborted || now() - this.state.receivedAt! > deadlineMs) {
        this.takeOver('拟稿超时，请人工接手。');
        return;
      }
      const draft = result.draft.trim();
      this.update({ draft, result, filledAt: now() });
      if (!draft || result.can_send !== true) {
        this.takeOver(result.reason || '未通过发送检查，需要人工处理。');
      } else if (this.state.mode === 'direct') {
        this.deliver('direct');
      } else if (this.state.mode === 'delayed') {
        this.update({ phase: 'ready', note: '待草稿显示后开始倒计时。' });
      } else {
        this.invalidate();
        this.update({ phase: 'ready', note: '已填充，只有手动确认才会发送。' });
      }
    } catch {
      if (this.batch === batch) {
        this.takeOver('本轮未取得可用草稿，请人工接手。');
      }
    }
  }

  /** Called after the desk has displayed the draft, never at inference start. */
  visible() {
    const s = this.state;
    if (!this.batch || s.mode !== 'delayed' || s.phase !== 'ready' || document.hidden) return;
    const filledAt = now();
    const sendAt = filledAt + reviewMs;
    if (sendAt > s.receivedAt! + deadlineMs) {
      this.takeOver('剩余时间不够完整核对 5 秒，已转人工。');
      return;
    }
    this.update({ phase: 'countdown', sendAt, filledAt, note: '将在倒计时结束后发送给当前示例买家。' });
  }

  sendMessage() {
    this.deliver('manual');
  }

  private blocked(text: string, at: number) {
    const previous = this.state.receipts.at(-1);
    if (previous && at - previous.sentAt < 1000) return '同一会话 1 秒内只能发送一次。';
    if (this.state.messages.some(m => m.from === 'seller' && at - m.at < 30000 && normalized(text) === normalized(m.text))) {
      return '该买家 30 秒内已收到相同答复，已阻止重复发送。';
    }
    while (this.storeDeliveries.length && at - this.storeDeliveries[0] >= 10000) this.storeDeliveries.shift();
    if (this.storeDeliveries.length >= 6) return '本店 10 秒内已发送 6 次，请稍后再试。';
    return '';
  }

  private deliver(mode: SendMode) {
    const s = this.state;
    const text = s.draft.trim();
    const sentAt = now();
    if (s.receivedAt === undefined || !s.pendingIds.length || !text) return;
    if (mode !== 'manual' && (s.mode !== mode || document.hidden || !s.result?.can_send ||
        text !== s.result.draft.trim() || sentAt - s.receivedAt > deadlineMs)) {
      this.takeOver('已停止自动发送，请核对本轮内容。');
      return;
    }
    if (mode === 'delayed' && (s.sendAt === undefined || sentAt < s.sendAt)) return;
    if (mode === 'manual' && s.result && s.result.can_send !== true && normalized(text) === normalized(s.result.draft)) {
      this.takeOver('该稿未通过检查，请人工修改后再发送。');
      return;
    }
    const reason = this.blocked(text, sentAt);
    if (reason) {
      this.takeOver(reason);
      return;
    }
    this.invalidate();
    const id = 'delivery-' + ++this.serial;
    const messages = s.messages.map(m => s.pendingIds.includes(m.id) ? { ...m, receiptId: id } : m);
    const deliveredAt = now();
    messages.push({ id, from: 'seller', text, at: deliveredAt, receiptId: id });
    const waitMs = deliveredAt - s.receivedAt;
    const receipt: Receipt = {
      id, messageIds: s.pendingIds, mode, receivedAt: s.receivedAt, filledAt: s.filledAt,
      sentAt, deliveredAt, elapsedMs: sentAt - s.receivedAt, waitMs, level: level(waitMs),
    };
    this.storeDeliveries.push(sentAt);
    this.update({
      phase: 'sent', draft: '', pendingIds: [], messages, receipts: [...s.receipts, receipt],
      note: '当前示例买家已收到答复。', sendAt: undefined, receivedAt: undefined,
    });
  }
}
