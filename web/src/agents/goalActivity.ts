import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { z } from 'zod';
import { nextRequestId, normalizeProblemCode, WebAPIError, type TedaWebClient } from '../api/client';
import { clearGoalPosition, readGoalPosition, saveGoalPosition } from './goalReadingPosition';

const revision = z.number().int().positive();
const fact = z.object({
  key: z.string(), label: z.string(), value: z.string(), source: z.string(), version: z.union([z.string(), z.number()]),
});
const evidence = z.object({
  layer: z.enum(['L4', 'L3', 'L2', 'L1']), kind: z.string(), label: z.string(), status: z.string(),
  summary: z.string().optional(), historical: z.boolean().optional(), source: z.string(), version: z.union([z.string(), z.number()]),
  task_id: z.string().optional(), run_id: z.string().optional(), delegation_id: z.string().optional(),
  spec_revision: z.number().int().positive().optional(), candidate_id: z.string().optional(),
  patch_digest: z.string().optional(), snapshot_digest: z.string().optional(), ref: z.string().optional(),
});
const goal = z.object({
  goal_id: z.string().min(1), revision, spec_revision: z.number().int().nonnegative(),
  title: z.string(), objective_preview: z.string().optional(), status: z.string(), status_label: z.string(), lane: z.enum(['need', 'working', 'done']),
  next_step: z.string().optional(), current_action: z.string().optional(),
  failed: z.boolean().optional(), pending_count: z.number().int().nonnegative().optional(),
  facts: z.array(fact).optional(), evidence: z.array(evidence).optional(),
});
const page = z.object({
  api_version: z.literal('1'), request_id: z.string(), workspace_id: z.string(), instance_id: z.string(),
  goals: z.array(goal), next_cursor: z.string().optional(),
});

export type ActivityGoal = z.infer<typeof goal>;
export type ActivityEvidence = z.infer<typeof evidence>;
export type Scope = { expected_backend_instance_id: string; expected_workspace_id: string };

type Snapshot = {
  key: string;
  goals: ActivityGoal[];
  cursor?: string;
  error?: string;
  revisionMismatch?: boolean;
  positionInvalidated?: boolean;
  hasSnapshot?: boolean;
  checkedAt?: number;
  loading: boolean;
};

function mergePage(previous: ActivityGoal[], next: ActivityGoal[], target: string | undefined) {
  const byId = new Map(previous.map(item => [item.goal_id, item]));
  for (const item of next) {
    const prior = byId.get(item.goal_id);
    byId.set(item.goal_id, target && prior ? { ...item, evidence: [...(prior.evidence ?? []), ...(item.evidence ?? [])] } : item);
  }
  return [...byId.values()];
}

export function useGoalActivity(
  client: TedaWebClient,
  credentials: string,
  scope: Scope | null,
  selected?: Pick<ActivityGoal, 'goal_id' | 'revision'>,
  { poll = false, visible = true, keepListSnapshot = false, readingPosition }: {
    poll?: boolean;
    visible?: boolean;
    keepListSnapshot?: boolean;
    readingPosition?: string;
  } = {},
) {
  const instance = scope?.expected_backend_instance_id;
  const workspace = scope?.expected_workspace_id;
  const goalId = selected?.goal_id;
  const goalRevision = selected?.revision;
  const key = instance && workspace ? JSON.stringify([credentials, instance, workspace, goalId, goalRevision]) : '';
  const [view, setView] = useState<Snapshot>({ key: '', goals: [], loading: false });
  const request = useRef<AbortController | null>(null);
  const pages = useRef(1);
  const pageScope = useRef('');
  const paused = useRef(false);

  const load = useCallback((cursor?: string, restart = false): void => {
    if (!key || !visible || paused.current || request.current) return;
    const controller = new AbortController();
    request.current = controller;
    setView(previous => previous.key === key && (!restart || !goalId && !previous.positionInvalidated)
      ? { ...previous, loading: true, error: undefined, revisionMismatch: undefined, positionInvalidated: undefined } : { key, goals: [], loading: true });
    void (async () => {
      let next = cursor;
      try {
        const depth = cursor ? 1 : pages.current;
        let loadedPages = 0;
        let goals: ActivityGoal[] = [];
        const cursors = new Set<string>();
        do {
          if (next) cursors.add(next);
          const requestId = nextRequestId('board-activity');
          const raw = await client.call<unknown>('ui.board.activity', {
            request_id: requestId, expected_backend_instance_id: instance, expected_workspace_id: workspace,
            ...(goalId && { goal_id: goalId, goal_revision: goalRevision }),
            ...(next && { cursor: next }),
            limit: goalId ? 12 : 24,
          }, controller.signal);
          if (controller.signal.aborted) return;
          const result = page.parse(raw);
          if (result.request_id !== requestId || result.workspace_id !== workspace || result.instance_id !== instance ||
              new Set(result.goals.map(item => item.goal_id)).size !== result.goals.length ||
              goalId && (result.goals.length !== 1 ||
                result.goals.some(item => item.goal_id !== goalId || item.revision !== goalRevision))) {
            throw new Error('目标活动回执范围已变化。');
          }
          next = result.next_cursor || undefined;
          if (next && cursors.has(next)) throw new Error('目标活动分页回执重复，请重新读取。');
          goals = mergePage(goals, result.goals, goalId);
          loadedPages += 1;
        } while (next && loadedPages < depth);
        pages.current = cursor ? pages.current + loadedPages : loadedPages;
        if (readingPosition) saveGoalPosition(readingPosition, { pages: pages.current });
        setView(previous => ({
          key, goals: cursor ? mergePage(previous.key === key ? previous.goals : [], goals, goalId) : goals,
          cursor: next, hasSnapshot: true, checkedAt: Date.now(), loading: false,
        }));
      } catch (error) {
        if (controller.signal.aborted) return;
        const revisionMismatch = error instanceof WebAPIError && error.status === 409 &&
          normalizeProblemCode(error.code) === 'revisionmismatch';
        if (revisionMismatch && next) {
          pages.current = 1;
          if (readingPosition) saveGoalPosition(readingPosition, { pages: 1 });
          request.current = null;
          load(undefined, true);
          return;
        }
        const denied = error instanceof WebAPIError && (error.status === 401 || error.status === 403);
        if (denied || goalId && revisionMismatch) paused.current = true;
        const positionInvalidated = denied || revisionMismatch || error instanceof WebAPIError && [404, 410].includes(error.status);
        if (readingPosition && positionInvalidated) clearGoalPosition(readingPosition);
        const message = error instanceof WebAPIError
          ? error.status === 401 || error.status === 403 ? '无权查看此范围。' : error.message
          : error instanceof z.ZodError ? '目标活动响应格式无效。'
          : error instanceof Error ? error.message : '暂时无法读取目标活动。';
        const invalid = error instanceof WebAPIError ? [400, 401, 403, 404, 409, 410].includes(error.status)
          : !(error instanceof TypeError);
        if (invalid) pages.current = 1;
        setView(previous => previous.key === key && !invalid ? { ...previous, error: message, loading: false } :
          { key, goals: [], error: message, revisionMismatch, positionInvalidated, loading: false });
      } finally {
        if (request.current === controller) request.current = null;
      }
    })();
  }, [client, goalId, goalRevision, instance, key, readingPosition, visible, workspace]);

  const loaded = visible && view.key === key;
  const retained = keepListSnapshot && !goalId && view.key === key;
  useEffect(() => {
    if (pageScope.current !== key) {
      pageScope.current = key;
      const savedPages = readingPosition ? readGoalPosition(readingPosition).pages : undefined;
      pages.current = savedPages && Number.isSafeInteger(savedPages) && savedPages > 0 ? savedPages : 1;
    }
    paused.current = false;
    if (!key) {
      setView({ key: '', goals: [], loading: false });
      return;
    }
    if (!visible) {
      setView(previous => keepListSnapshot && !goalId && previous.key === key
        ? { ...previous, loading: true, hasSnapshot: false }
        : { key: '', goals: [], loading: false });
      return;
    }
    load();
    const timer = poll ? window.setInterval(() => load(), 5000) : undefined;
    return () => {
      request.current?.abort();
      request.current = null;
      if (timer !== undefined) window.clearInterval(timer);
    };
  }, [goalId, keepListSnapshot, key, load, poll, readingPosition, visible]);
  const revalidate = useCallback((firstPage = false) => {
    request.current?.abort();
    request.current = null;
    paused.current = false;
    if (firstPage) pages.current = 1;
    load(undefined, true);
  }, [load]);
  return useMemo(() => ({
    goals: loaded || retained ? view.goals : [],
    loading: Boolean(key && (!loaded || view.loading)),
    checking: Boolean(key && (!loaded || view.loading && !view.hasSnapshot)),
    error: loaded ? view.error : undefined,
    checkedAt: loaded ? view.checkedAt : undefined,
    revisionMismatch: loaded && view.revisionMismatch,
    positionInvalidated: loaded && view.positionInvalidated,
    refresh: () => revalidate(true),
    revalidate,
    more: loaded && view.cursor ? () => load(view.cursor) : undefined,
  }), [key, load, loaded, retained, revalidate, view]);
}
