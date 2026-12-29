import { useCallback, useEffect, useRef, useState, type SetStateAction } from 'react';
import { z } from 'zod';
import { nextCommandId, nextRequestId, WebAPIError, type PreparedChatSend } from '../api/client';
import type { WebProjectRouteExecution } from '../api/types';
import type { BoardProject } from './useBoardProject';

const goalBinding = z.object({
  goalId: z.string().min(1), revision: z.number().int().positive(), title: z.string(),
  projectId: z.string(), workspace: z.string(), instance: z.string(),
});
export type GoalBinding = z.infer<typeof goalBinding>;

const question = z.object({
  action: z.literal('ask_user'),
  question_id: z.string().min(1),
  prompt: z.string().min(1),
  options: z.array(z.object({ id: z.string().min(1), label: z.string().min(1), description: z.string().optional() })).default([]),
});
const chosen = z.object({
  action: z.enum(['new', 'existing']),
  goal_id: z.string().min(1),
  goal_revision: z.number().int().positive(),
  goal_route_ref: z.string().min(1),
});
const receipt = z.intersection(z.union([question, chosen]), z.object({
  api_version: z.literal('1'), request_id: z.string(),
  workspace_id: z.string().min(1), command_id: z.string().min(1), instance_id: z.string(),
}));

const draftOwner = z.object({ target: z.string().min(1), id: z.string().optional() });
export type GoalDraftOwner = z.infer<typeof draftOwner>;
type ConsumeDraft = (owner: GoalDraftOwner, text: string) => void;

const attempt = z.object({
  commandId: z.string().min(1),
  routeWindowId: z.string().min(1),
  agentRef: z.string().min(1),
  projectId: z.string(),
  workspace: z.string().min(1),
  instance: z.string().min(1),
  sessionExpiry: z.string().min(1),
  text: z.string().min(1),
  draftOwner: draftOwner.optional(),
  projectRouteRef: z.string().optional(),
  explicit: goalBinding.optional(),
  newGoal: z.boolean().optional(),
  question: question.optional(),
  answer: z.union([z.object({ option_id: z.string().min(1) }), z.object({ answer_text: z.string().min(1) })]).optional(),
});
type Attempt = z.infer<typeof attempt> & SendControl;
export type GoalRouteQuestion = z.infer<typeof question>;
type Answer = NonNullable<Attempt['answer']>;

export interface GoalSendArm {
  (prepared: PreparedChatSend, target: { goalId: string; goalRevision: number }): Promise<boolean>;
}

export interface SendControl {
  newGoal?: boolean;
  armSend?: GoalSendArm;
  onSettled?: () => void;
  onArmFailed?: () => void;
}

const ATTEMPT_KEY = 'teda.board.goal-submission';
const FIELD_KEY = 'teda.board.input:';
const WINDOW_KEY = 'teda.board.routing-window';

export function readBoardField<T>(key: string, fallback: T): T {
  try {
    const stored = sessionStorage.getItem(FIELD_KEY + key);
    return stored ? JSON.parse(stored) as T : fallback;
  } catch {
    return fallback;
  }
}

export function writeBoardField(key: string, value: unknown) {
  try { sessionStorage.setItem(FIELD_KEY + key, JSON.stringify(value)); } catch { /* 会话存储不可用。 */ }
}

export function removeBoardField(key: string) {
  try { sessionStorage.removeItem(FIELD_KEY + key); } catch { /* 会话存储不可用。 */ }
}

export function useBoardField<T>(key: string, fallback: T) {
  const [value, setValue] = useState(() => readBoardField(key, fallback));
  const current = useRef(value);
  const update = useCallback((action: SetStateAction<T>) => {
    const next = typeof action === 'function' ? (action as (previous: T) => T)(current.current) : action;
    if (Object.is(current.current, next)) return;
    current.current = next;
    writeBoardField(key, next);
    setValue(next);
  }, [key]);
  return [value, update] as const;
}

let pageWindowId: string | undefined;
export function getRouteWindowId() {
  if (pageWindowId) return pageWindowId;
  const navigation = performance.getEntriesByType('navigation')[0] as PerformanceNavigationTiming | undefined;
  try {
    // 从其他页面打开的新标签页可能复制原标签页的会话存储。
    if (navigation?.type === 'reload' || navigation?.type === 'back_forward') {
      const previous = sessionStorage.getItem(WINDOW_KEY);
      if (previous) return pageWindowId = previous;
    }
    const id = globalThis.crypto?.randomUUID?.() ?? nextCommandId('route-window');
    sessionStorage.setItem(WINDOW_KEY, id);
    return pageWindowId = id;
  } catch {
    return pageWindowId = nextCommandId('route-window');
  }
}

function restoreAttempt() {
  try {
    // 旧版待路由记录含正文与路由授权引用，迁移时直接清理，不再跨刷新恢复。
    if (sessionStorage.getItem(ATTEMPT_KEY) !== null) sessionStorage.removeItem(ATTEMPT_KEY);
  } catch { /* 浏览器禁用存储时仍可在本页继续。 */ }
  return null;
}

function saveAttempt(_value: Attempt | null) {
  try {
    // 正文与 route_ref 等授权引用只留在当前页面内存，不写入浏览器持久存储。
    sessionStorage.removeItem(ATTEMPT_KEY);
  } catch { /* 浏览器禁用存储时仍可在本页继续。 */ }
}

function matchesProject(value: Attempt, project: BoardProject) {
  return project.id === value.projectId && project.session.instance_id === value.instance &&
    project.caps?.workspace?.workspace_id === value.workspace && project.session.expires_at === value.sessionExpiry &&
    Date.parse(value.sessionExpiry) > Date.now() &&
    project.caps.chat.agents.some(agent => agent.ref === value.agentRef && agent.available);
}

export function useGoalRouting() {
  const [pending, setPending] = useState<Attempt | null>(restoreAttempt);
  const current = useRef(pending);
  const request = useRef<AbortController | null>(null);
  const [busy, setBusy] = useState(false);
  const [notice, setNotice] = useState('');
  const consumers = useRef<Map<string, { consume: ConsumeDraft; stop?: () => void; unsubscribe: () => void }>>(new Map());
  const dropConsumer = useCallback((commandId: string) => {
    const entry = consumers.current.get(commandId);
    if (!entry) return;
    consumers.current.delete(commandId);
    entry.stop?.();
    entry.unsubscribe();
  }, []);
  const commit = (value: Attempt | null) => {
    current.current = value;
    saveAttempt(value);
    setPending(value);
  };
  const cancel = () => {
    dropConsumer(current.current?.commandId ?? '');
    request.current?.abort();
    request.current = null;
    commit(null);
    setBusy(false);
    setNotice('');
  };
  useEffect(() => () => {
    request.current?.abort();
    request.current = null;
    for (const entry of consumers.current.values()) {
      entry.stop?.();
      entry.unsubscribe();
    }
    consumers.current.clear();
  }, []);

  const run = (value: Attempt, project: BoardProject) => {
    if (request.current) return;
    if (!matchesProject(value, project)) {
      dropConsumer(value.commandId);
      setNotice('工程会话或 Agent 已变化。请取消当前判断，核对去向后再次发送原稿。');
      return;
    }
    const controller = new AbortController();
    request.current = controller;
    setBusy(true);
    setNotice('');
    commit(value);
    void (async () => {
      try {
        const requestId = nextRequestId('goal-route');
        const raw = await project.client.call<unknown>('ui.goals.route', {
          request_id: requestId, expected_backend_instance_id: value.instance, expected_workspace_id: value.workspace,
          command_id: value.commandId, route_window_id: value.routeWindowId, text: value.text, agent_ref: value.agentRef,
          ...(value.newGoal && { new_goal: true }),
          ...(value.explicit && { goal_id: value.explicit.goalId, goal_revision: value.explicit.revision }),
          ...(value.question && value.answer && { question_id: value.question.question_id, ...value.answer }),
        }, controller.signal, value.projectRouteRef);
        if (controller.signal.aborted || current.current !== value) return;
        const result = receipt.parse(raw);
        const session = project.client.getSessionMeta();
        if (session?.csrf !== project.session.csrf || result.request_id !== requestId || result.workspace_id !== value.workspace ||
            result.command_id !== value.commandId || result.instance_id !== value.instance) {
          throw new Error('目标去向回执范围已变化。');
        }
        if (value.newGoal && result.action !== 'new') throw new Error('新目标回执不匹配。');
        if (result.action === 'ask_user') {
          commit({ ...value, question: result, answer: undefined });
          return;
        }
        if (value.explicit && (result.action !== 'existing' || result.goal_id !== value.explicit.goalId ||
            result.goal_revision !== value.explicit.revision)) {
          throw new Error('目标去向回执与绑定目标不同。');
        }
        const stored = consumers.current.get(value.commandId);
        if (!stored) return;
        const stopAccepted = project.sessions.watchAccepted(value.commandId, () => {
          const entry = consumers.current.get(value.commandId);
          if (!entry) return;
          dropConsumer(value.commandId);
          entry.consume(value.draftOwner ?? { target: '' }, value.text);
          setNotice('发送已受理。');
        });
        const entry = consumers.current.get(value.commandId);
        if (entry) entry.stop = stopAccepted;
        const accepted = project.sessions.sendForGoal(result.goal_id, value.agentRef, value.text, {
          commandId: value.commandId, routeRef: value.projectRouteRef, goalRouteRef: result.goal_route_ref,
          routeWindowId: value.routeWindowId,
          ...(value.armSend && !value.projectRouteRef ? {
            armSend: (prepared: PreparedChatSend) => value.armSend!(prepared, {
              goalId: result.goal_id, goalRevision: result.goal_revision,
            }),
          } : {}),
          ...(value.onSettled ? { onSettled: value.onSettled } : {}),
          ...(value.onArmFailed ? { onArmFailed: value.onArmFailed } : {}),
        });
        if (!accepted) {
          dropConsumer(value.commandId);
          setNotice('该目标会话暂时不能接收。原稿仍保留，可稍后重试。');
          return;
        }
        commit(null);
        project.activity.refresh();
        setNotice(result.action === 'new' ? '已登记新目标。可在目标详情查看发送状态。' : '发送已发起。可在目标详情查看回执。');
      } catch (error) {
        if (controller.signal.aborted || current.current !== value) return;
        dropConsumer(value.commandId);
        setNotice(error instanceof WebAPIError
          ? error.message : '目标去向尚未确认。原稿仍保留，可重试。');
      } finally {
        if (request.current === controller) {
          request.current = null;
          setBusy(false);
        }
      }
    })();
  };

  return {
    pending, busy, notice, cancel,
    clearNotice: () => setNotice(''),
    start(project: BoardProject, agentRef: string, text: string, owner: GoalDraftOwner, consume: ConsumeDraft,
      explicit?: GoalBinding, route?: WebProjectRouteExecution, routeCommandId?: string, sendControl?: SendControl) {
      if (request.current || current.current || !project.caps?.workspace?.workspace_id) return false;
      const commandId = route?.commandId ?? routeCommandId ?? nextCommandId('goal-route');
      dropConsumer(commandId);
      const unsubscribe = project.client.subscribeSessionExpired(() => {
        dropConsumer(commandId);
        if (current.current?.commandId === commandId) {
          request.current?.abort();
          request.current = null;
          commit(null);
          setBusy(false);
          setNotice('当前会话已失效或已注销，原稿未确认发送。');
        }
      });
      consumers.current.set(commandId, { consume, unsubscribe });
      run({
        commandId, routeWindowId: getRouteWindowId(),
        text, draftOwner: owner, agentRef, projectId: project.id, workspace: project.caps.workspace.workspace_id,
        instance: project.session.instance_id, sessionExpiry: project.session.expires_at,
        explicit, newGoal: sendControl?.newGoal, projectRouteRef: route?.routeRef,
        ...(sendControl?.armSend && !route?.routeRef ? { armSend: sendControl.armSend } : {}),
        ...(sendControl?.onSettled ? { onSettled: sendControl.onSettled } : {}),
        ...(sendControl?.onArmFailed ? { onArmFailed: sendControl.onArmFailed } : {}),
      }, project);
      return true;
    },
    restore(project: BoardProject, agentRef: string, value: {
      commandId: string; routeWindowId: string; text: string; question: GoalRouteQuestion;
    }, consume: ConsumeDraft) {
      if (request.current || current.current || !project.caps?.workspace?.workspace_id || !value.text ||
          !value.commandId || !value.routeWindowId) return false;
      const parsedQuestion = question.safeParse(value.question);
      if (!parsedQuestion.success) return false;
      const restored: Attempt = {
        commandId: value.commandId, routeWindowId: value.routeWindowId, text: value.text, agentRef,
        projectId: project.id, workspace: project.caps.workspace.workspace_id,
        instance: project.session.instance_id, sessionExpiry: project.session.expires_at,
        question: parsedQuestion.data,
      };
      if (!matchesProject(restored, project)) return false;
      dropConsumer(value.commandId);
      const unsubscribe = project.client.subscribeSessionExpired(() => {
        dropConsumer(value.commandId);
        if (current.current?.commandId === value.commandId) {
          request.current?.abort();
          request.current = null;
          commit(null);
          setBusy(false);
          setNotice('当前会话已失效或已注销，原稿未确认发送。');
        }
      });
      consumers.current.set(value.commandId, { consume, unsubscribe });
      commit(restored);
      setBusy(false);
      setNotice('');
      return true;
    },
    answer(project: BoardProject, answer?: Answer, sendControl?: SendControl) {
      const value = current.current;
      if (!value || request.current || (value.answer && answer)) return;
      run(answer ? {
        ...value, answer,
        ...(sendControl?.armSend && !value.armSend ? { armSend: sendControl.armSend } : {}),
        ...(sendControl?.onSettled && !value.onSettled ? { onSettled: sendControl.onSettled } : {}),
        ...(sendControl?.onArmFailed && !value.onArmFailed ? { onArmFailed: sendControl.onArmFailed } : {}),
      } : value, project);
    },
  };
}
