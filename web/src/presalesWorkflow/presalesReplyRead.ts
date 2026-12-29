import { useCallback, useEffect, useRef, useState } from 'react';
import type { TedaWebClient } from '../api/client';
import type { BoardOut, GoalsStartPresalesOut } from '../api/types';
import type { GoalsStartOut } from '../goalStart/types';
import {
  isPresalesDeliveryWithdrawn,
  latestPresalesDelivery,
  resolveEffectiveDeliveryCheck,
} from './presalesWorkflowUtils';

/** 精确正式原件引用：只定位同版交付，不含正文，不以看板“最新”替代。 */
export interface PresalesReplyRef {
  workspaceId: string;
  goalId: string;
  goalRevision: number;
  goalSpecRevision: number;
  deliveryId: string;
  deliveryVersion: number;
  sourceRevision: string;
  sourceDigest: string;
  store: string;
  team: string;
  materialRevision: string;
  materialDigest: string;
  commandId?: string;
}

/** 当前页面活动范围与授权快照。 */
export interface PresalesReplyScope {
  instanceId: string;
  workspaceId: string;
  configRevision: string;
  activeKey: string;
  visible: boolean;
  formalAvailable: boolean;
  mode: string;
  authorized: boolean;
  store?: string;
  team?: string;
  materialRevision?: string;
  materialDigest?: string;
  goalId?: string;
  goalRevision?: number;
  goalSpecRevision?: number;
  deliveryId?: string;
  deliveryVersion?: number;
  deliveryWithdrawn?: boolean;
  plainClarify?: boolean;
  followupPending?: boolean;
}

export interface PresalesReplyReadEcho {
  api_version: string;
  request_id: string;
  instance_id: string;
  workspace_id: string;
  command_id: string;
  goal_id: string;
  goal_revision: number;
  goal_spec_revision: number;
  delivery_id: string;
  delivery_version: number;
  source_revision: string;
  source_digest: string;
  expires_at: string;
  draft: string;
}

export interface PresalesReplyView {
  status: 'idle' | 'loading' | 'ready' | 'error';
  draft: string;
  notice: string;
  expiresAt: number;
  key: string;
}

export const EMPTY_REPLY_VIEW: PresalesReplyView = {
  status: 'idle', draft: '', notice: '', expiresAt: 0, key: '',
};

type MinimalMaterials = { store?: string; team?: string; revision?: number | string; source_digest?: string } | null | undefined;

function materialFields(materials: MinimalMaterials) {
  return {
    store: (materials?.store || '').trim(),
    team: (materials?.team || '').trim(),
    materialRevision: materials?.revision ? String(materials.revision).trim() : '',
    materialDigest: (materials?.source_digest || '').trim(),
  };
}

/** 本轮结果：仅 draft、未发送、result_id===交付 id 且交付/来源字段齐全才产生引用。 */
export function presalesReplyRefFromStart(
  out: GoalsStartOut | null | undefined,
  commandId: string | undefined,
  workspaceId: string,
): PresalesReplyRef | null {
  const p: GoalsStartPresalesOut | undefined = out?.presales;
  if (!out || !p || !commandId || !workspaceId) return null;
  if (p.status !== 'draft' || p.sent !== false || p.replayed) return null;
  const d = p.delivery;
  if (p.pending_question) {
    const q = p.pending_question;
    if (q.kind !== 'score' || !d || q.score?.delivery_id !== d.id ||
        q.score?.delivery_version !== d.version) return null;
  }
  if (!d || !p.result_id || !d.id || p.result_id !== d.id) return null;
  if (!d.version || (d.status !== 'draft' && d.status !== 'ready')) return null;
  if (!out.goal_id || !out.goal_revision || !out.goal_spec_revision) return null;
  if (!d.source_revision || !d.source_digest) return null;
  if (p.source_revision && p.source_revision !== d.source_revision) return null;
  if (p.source_digest && p.source_digest !== d.source_digest) return null;
  const m = materialFields(p.materials);
  if (!m.store || !m.team) return null;
  return {
    workspaceId,
    goalId: out.goal_id,
    goalRevision: out.goal_revision,
    goalSpecRevision: out.goal_spec_revision,
    deliveryId: d.id,
    deliveryVersion: d.version,
    sourceRevision: d.source_revision,
    sourceDigest: d.source_digest,
    ...m,
    commandId,
  };
}

/**
 * 本轮显式普通补答的成功回包：仅 receipt、presales 与同目标当前交付逐项一致时产生精确引用。
 * 资料取自本次回包，不把看板缓存正文当作授权或必需内容。
 */
export function presalesReplyRefFromAnswerReceipt(
  board: BoardOut | null | undefined,
  commandId: string | undefined,
  goalId: string | undefined,
  workspaceId: string | undefined,
): PresalesReplyRef | null {
  const receipt = board?.receipt;
  const p: GoalsStartPresalesOut | undefined = board?.presales;
  if (!board || !receipt || !p || !commandId || !goalId || !workspaceId) return null;
  if (receipt.command_id !== commandId) return null;
  if (receipt.operation !== 'answer_question') return null;
  if (receipt.target_id !== goalId) return null;
  if (p.status !== 'draft' || p.sent !== false) return null;
  const d = p.delivery;
  if (!d || !d.id || !d.version || !receipt.result_id || !p.result_id) return null;
  if (receipt.result_id !== p.result_id || p.result_id !== d.id) return null;
  if (d.status !== 'draft' && d.status !== 'ready') return null;
  if (!d.source_revision || !d.source_digest) return null;
  if (p.source_revision && p.source_revision !== d.source_revision) return null;
  if (p.source_digest && p.source_digest !== d.source_digest) return null;
  const m = materialFields(p.materials);
  if (!m.store || !m.team || !m.materialRevision || !m.materialDigest) return null;
  const observedWorkspace = board.workspace?.workspace_id;
  if (observedWorkspace && observedWorkspace !== workspaceId) return null;
  const goal = board.goals.find((item) => item.id === goalId) ?? null;
  if (!goal || !goal.revision || !goal.spec_revision) return null;
  const current = latestPresalesDelivery(goal);
  if (!current || current.id !== d.id || current.version !== d.version ||
      current.source_revision !== d.source_revision || current.source_digest !== d.source_digest) return null;
  if (current.status !== 'draft' && current.status !== 'ready') return null;
  const check = resolveEffectiveDeliveryCheck(goal, p.delivery_check ?? null);
  if (isPresalesDeliveryWithdrawn(current, check) || isPresalesDeliveryWithdrawn(d, p.delivery_check)) return null;
  if (check?.withdrawn || check?.valid === false) return null;
  if (p.delivery_check && (p.delivery_check.withdrawn || p.delivery_check.valid === false)) return null;
  const pending = goal.pending_question ?? null;
  if (pending) {
    if (pending.kind !== 'score') return null;
    if (pending.score?.delivery_id && pending.score.delivery_id !== d.id) return null;
    if (pending.score?.delivery_version && pending.score.delivery_version !== d.version) return null;
  }
  return {
    workspaceId,
    goalId: goal.id,
    goalRevision: goal.revision,
    goalSpecRevision: goal.spec_revision,
    deliveryId: d.id,
    deliveryVersion: d.version,
    sourceRevision: d.source_revision,
    sourceDigest: d.source_digest,
    ...m,
    commandId,
  };
}

/** 指定正式交付恢复：必须由调用方给出该目标的精确交付，不退到“最新旧份”。 */
export function presalesReplyRefFromDelivery(
  goal: { id: string; revision: number; spec_revision: number; pending_question?: { kind?: string } | null } | null,
  delivery: { id: string; version: number; draft?: string; status?: string; source_revision?: string; source_digest?: string } | null | undefined,
  workspaceId: string,
  materials: MinimalMaterials,
  opts?: { commandId?: string; plainClarify?: boolean; withdrawn?: boolean; invalid?: boolean },
): PresalesReplyRef | null {
  if (!goal || !delivery || !workspaceId) return null;
  if (!goal.id || !goal.revision || !goal.spec_revision) return null;
  if (opts?.plainClarify || opts?.withdrawn || opts?.invalid) return null;
  if (goal.pending_question) {
    const q = goal.pending_question as {
      kind?: string; score?: { delivery_id?: string; delivery_version?: number };
    };
    if (q.kind !== 'score' || q.score?.delivery_id !== delivery.id ||
        q.score?.delivery_version !== delivery.version) return null;
  }
  if (delivery.status !== 'draft' && delivery.status !== 'ready') return null;
  if (!delivery.id || !delivery.version) return null;
  if (!delivery.source_revision || !delivery.source_digest) return null;
  const m = materialFields(materials);
  if (!m.store || !m.team) return null;
  return {
    workspaceId,
    goalId: goal.id,
    goalRevision: goal.revision,
    goalSpecRevision: goal.spec_revision,
    deliveryId: delivery.id,
    deliveryVersion: delivery.version,
    sourceRevision: delivery.source_revision,
    sourceDigest: delivery.source_digest,
    ...m,
    commandId: opts?.commandId || undefined,
  };
}

export function replyScopeMatches(scope: PresalesReplyScope, ref: PresalesReplyRef): boolean {
  if (!scope.visible || !scope.instanceId || !scope.formalAvailable || !scope.authorized) return false;
  if (scope.mode !== 'formal') return false;
  if (scope.workspaceId !== ref.workspaceId) return false;
  if (scope.store !== ref.store || scope.team !== ref.team) return false;
  if (scope.materialRevision !== ref.materialRevision) return false;
  if (scope.materialDigest !== ref.materialDigest) return false;
  if (scope.goalId !== ref.goalId) return false;
  if (scope.goalSpecRevision !== ref.goalSpecRevision) return false;
  if (scope.goalRevision === undefined || scope.goalRevision < ref.goalRevision) return false;
  if (scope.deliveryId && scope.deliveryId !== ref.deliveryId) return false;
  if (scope.deliveryVersion && scope.deliveryVersion !== ref.deliveryVersion) return false;
  if (scope.deliveryWithdrawn || scope.plainClarify || scope.followupPending) return false;
  return true;
}

function captureSession(client: TedaWebClient): { ok: boolean; instanceId: string; csrf: string; expires: number; now: number } {
  const meta = client.getSessionMeta();
  if (!meta || !meta.instance_id || !meta.csrf) return { ok: false, instanceId: '', csrf: '', expires: 0, now: Date.now() };
  const expires = Date.parse(meta.expires_at);
  const now = Date.now();
  return {
    ok: Number.isFinite(expires) && expires > now,
    instanceId: meta.instance_id, csrf: meta.csrf, expires, now,
  };
}

function sameSession(a: ReturnType<typeof captureSession>, b: ReturnType<typeof captureSession>): boolean {
  return a.ok && b.ok && a.instanceId === b.instanceId && a.csrf === b.csrf && a.expires === b.expires;
}

function sessionTag(client: TedaWebClient): string {
  const meta = client.getSessionMeta();
  if (!meta || !meta.instance_id || !meta.csrf) return '';
  let h = 5381;
  const raw = `${meta.instance_id}\u0000${meta.csrf}\u0000${meta.expires_at}`;
  for (let i = 0; i < raw.length; i += 1) h = ((h << 5) + h + raw.charCodeAt(i)) >>> 0;
  return `${meta.instance_id}:${h.toString(16)}`;
}

function echoMatches(scope: PresalesReplyScope, ref: PresalesReplyRef, out: PresalesReplyReadEcho, session: ReturnType<typeof captureSession>): boolean {
  if (!session.ok || out.instance_id !== scope.instanceId || out.instance_id !== session.instanceId) return false;
  if (out.workspace_id !== ref.workspaceId || out.goal_id !== ref.goalId) return false;
  if (out.goal_revision !== ref.goalRevision || out.goal_spec_revision !== ref.goalSpecRevision) return false;
  if (out.delivery_id !== ref.deliveryId || out.delivery_version !== ref.deliveryVersion) return false;
  if (out.source_revision !== ref.sourceRevision || out.source_digest !== ref.sourceDigest) return false;
  if (!out.command_id) return false;
  if (ref.commandId && out.command_id !== ref.commandId) return false;
  const exp = Date.parse(out.expires_at);
  if (!Number.isFinite(exp) || exp <= Date.now()) return false;
  return Boolean(out.draft && out.draft.trim());
}

export async function readPresalesReply(
  client: TedaWebClient,
  scope: PresalesReplyScope,
  ref: PresalesReplyRef,
  signal?: AbortSignal,
): Promise<{ ok: true; out: PresalesReplyReadEcho; expiresAt: number } | { ok: false; error: string }> {
  if (!replyScopeMatches(scope, ref)) return { ok: false, error: '暂无法读取正式草稿。' };
  if (typeof navigator !== 'undefined' && navigator.onLine === false) {
    return { ok: false, error: '暂无法读取正式草稿。' };
  }
  const session = captureSession(client);
  if (!session.ok || session.instanceId !== scope.instanceId) {
    return { ok: false, error: '暂无法读取正式草稿。' };
  }
  const args: Record<string, unknown> = {
    expected_backend_instance_id: scope.instanceId,
    expected_workspace_id: ref.workspaceId,
    goal_id: ref.goalId,
    goal_revision: ref.goalRevision,
    goal_spec_revision: ref.goalSpecRevision,
    delivery_id: ref.deliveryId,
    delivery_version: ref.deliveryVersion,
    source_revision: ref.sourceRevision,
    source_digest: ref.sourceDigest,
  };
  if (ref.commandId) args.command_id = ref.commandId;
  try {
    const out = await client.call<PresalesReplyReadEcho>('ui.presales.reply.read', args, signal);
    const after = captureSession(client);
    if (!sameSession(session, after)) return { ok: false, error: '暂无法读取正式草稿。' };
    if (!echoMatches(scope, ref, out, after)) return { ok: false, error: '暂无法读取正式草稿。' };
    const effective = Math.min(Date.parse(out.expires_at), after.expires);
    if (!Number.isFinite(effective) || effective <= Date.now()) {
      return { ok: false, error: '暂无法读取正式草稿。' };
    }
    return { ok: true, out, expiresAt: effective };
  } catch {
    return { ok: false, error: '暂无法读取正式草稿。' };
  }
}

function keyOf(ref: PresalesReplyRef | null, scope: PresalesReplyScope, client?: TedaWebClient): string {
  return JSON.stringify([ref, scope, client ? sessionTag(client) : '']);
}

/**
 * 统一活读 Hook：首次显示前活读、到期/断线/撤权撤下、复制再次活读后只写一次剪贴板。
 * 渲染当下即按 key 与当前会话判断，旧 key 的正文不会渲染。
 */
export function usePresalesReplyLive(
  client: TedaWebClient,
  ref: PresalesReplyRef | null,
  scope: PresalesReplyScope,
) {
  const [stored, setStored] = useState<PresalesReplyView>(EMPTY_REPLY_VIEW);
  const [copying, setCopying] = useState(false);
  const refRef = useRef(ref);
  const scopeRef = useRef(scope);
  refRef.current = ref;
  scopeRef.current = scope;
  const liveKey = ref ? keyOf(ref, scope, client) : '';
  const genRef = useRef(0);
  const resolvedCommandRef = useRef<{ key: string; commandId: string } | null>(null);
  const copyAbortRef = useRef<AbortController | null>(null);
  const copyInFlightRef = useRef(false);

  const invalidate = useCallback((error: string, key = '') => {
    genRef.current += 1;
    copyAbortRef.current?.abort();
    copyAbortRef.current = null;
    copyInFlightRef.current = false;
    setCopying(false);
    setStored({ status: 'error', draft: '', notice: error, expiresAt: 0, key });
  }, []);

  useEffect(() => {
    const currentRef = refRef.current;
    const currentScope = scopeRef.current;
    if (!currentRef) {
      genRef.current += 1;
      resolvedCommandRef.current = null;
      setStored(EMPTY_REPLY_VIEW);
      return;
    }
    if (!replyScopeMatches(currentScope, currentRef)) {
      resolvedCommandRef.current = null;
      invalidate('暂无法读取正式草稿。', liveKey);
      return;
    }
    const controller = new AbortController();
    copyAbortRef.current?.abort();
    copyInFlightRef.current = false;
    setCopying(false);
    const gen = ++genRef.current;
    const key = liveKey;
    const startRef = currentRef;
    setStored({ status: 'loading', draft: '', notice: '', expiresAt: 0, key });
    void readPresalesReply(client, currentScope, startRef, controller.signal).then((res) => {
      if (gen !== genRef.current || controller.signal.aborted) return;
      if (!res.ok) {
        resolvedCommandRef.current = null;
        invalidate(res.error, key);
        return;
      }
      if (!replyScopeMatches(scopeRef.current, startRef)) {
        resolvedCommandRef.current = null;
        invalidate('暂无法读取正式草稿。', key);
        return;
      }
      if (!startRef.commandId && res.out.command_id) {
        resolvedCommandRef.current = { key, commandId: res.out.command_id };
      }
      setStored({ status: 'ready', draft: res.out.draft, notice: '', expiresAt: res.expiresAt, key });
    });
    return () => { controller.abort(); };
  }, [client, liveKey, invalidate]);

  useEffect(() => {
    if (stored.status !== 'ready' || !stored.expiresAt) return;
    const remaining = stored.expiresAt - Date.now();
    if (remaining <= 0) { invalidate('暂无法读取正式草稿。', stored.key); return; }
    const timer = window.setTimeout(() => invalidate('暂无法读取正式草稿。', stored.key), remaining + 1);
    return () => window.clearTimeout(timer);
  }, [stored.status, stored.expiresAt, stored.key, invalidate]);

  useEffect(() => {
    const onDrop = () => invalidate('暂无法读取正式草稿。', keyOf(refRef.current, scopeRef.current));
    window.addEventListener('offline', onDrop);
    window.addEventListener('online', onDrop);
    const unsubscribe = client.subscribeSessionExpired(() => invalidate('暂无法读取正式草稿。'));
    return () => {
      window.removeEventListener('offline', onDrop);
      window.removeEventListener('online', onDrop);
      unsubscribe();
      genRef.current += 1;
      copyAbortRef.current?.abort();
      copyInFlightRef.current = false;
    };
  }, [client, invalidate]);

  const copy = useCallback(async () => {
    if (copyInFlightRef.current) return;
    const currentRef = refRef.current;
    const currentScope = scopeRef.current;
    if (!currentRef || !replyScopeMatches(currentScope, currentRef)) {
      invalidate('暂无法读取正式草稿。', keyOf(currentRef, currentScope, client));
      return;
    }
    if (stored.status !== 'ready' || stored.key !== liveKey || !stored.draft.trim()) return;
    if (typeof navigator !== 'undefined' && navigator.onLine === false) {
      invalidate('暂无法读取正式草稿。', liveKey);
      return;
    }
    const captured = captureSession(client);
    if (!captured.ok || typeof navigator === 'undefined' || !navigator.clipboard?.writeText) {
      invalidate('暂无法读取正式草稿。', liveKey);
      return;
    }
    const resolved = resolvedCommandRef.current?.key === liveKey ? resolvedCommandRef.current.commandId : '';
    const copyRef = resolved && !currentRef.commandId ? { ...currentRef, commandId: resolved } : currentRef;
    const key = liveKey;
    const gen = genRef.current;
    copyInFlightRef.current = true;
    setCopying(true);
    const controller = new AbortController();
    copyAbortRef.current = controller;
    try {
      const res = await readPresalesReply(client, currentScope, copyRef, controller.signal);
      if (gen !== genRef.current || controller.signal.aborted) return;
      if (!res.ok) { resolvedCommandRef.current = null; invalidate(res.error, key); return; }
      const nowSession = captureSession(client);
      if (!sameSession(captured, nowSession) || nowSession.instanceId !== currentScope.instanceId ||
          (typeof navigator !== 'undefined' && navigator.onLine === false) ||
          res.expiresAt <= Date.now() || res.out.draft !== stored.draft ||
          !replyScopeMatches(scopeRef.current, currentRef) ||
          keyOf(refRef.current, scopeRef.current, client) !== key) {
        invalidate('暂无法读取正式草稿。', key);
        return;
      }
      await navigator.clipboard.writeText(res.out.draft);
      if (gen !== genRef.current || keyOf(refRef.current, scopeRef.current, client) !== key ||
          !sameSession(captured, captureSession(client))) {
        invalidate('暂无法读取正式草稿。', key);
        return;
      }
      setStored((prev) => (prev.key === key ? { ...prev, notice: '已复制草稿，请先人工审核。复制不会发送。' } : prev));
    } catch {
      if (gen === genRef.current && !controller.signal.aborted) invalidate('暂无法读取正式草稿。', key);
    } finally {
      if (copyAbortRef.current === controller) copyAbortRef.current = null;
      if (gen === genRef.current) {
        copyInFlightRef.current = false;
        setCopying(false);
      }
    }
  }, [client, invalidate, liveKey, stored.status, stored.key, stored.draft]);

  const captured = captureSession(client);
  const keyCurrent = Boolean(ref && liveKey && stored.key === liveKey && captured.ok &&
    captured.instanceId === scope.instanceId);
  const view: PresalesReplyView = keyCurrent ? stored : {
    status: ref ? 'loading' : 'idle', draft: '', notice: '', expiresAt: 0, key: liveKey,
  };
  let text = view.status === 'ready' && ref && replyScopeMatches(scope, ref) &&
    view.expiresAt > Date.now() && view.expiresAt > captured.now ? view.draft : '';
  let finalView = { ...view, draft: text };
  if (view.status === 'ready' && !text) {
    text = '';
    finalView = { status: 'error', draft: '', notice: '暂无法读取正式草稿。', expiresAt: 0, key: liveKey };
  }
  return { view: finalView, notice: text ? view.notice : '', copying, copy };
}

export type PresalesReplyLive = ReturnType<typeof usePresalesReplyLive>;
