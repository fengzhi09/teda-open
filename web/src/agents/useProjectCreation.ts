import { useCallback, useEffect, useRef, useState } from 'react';
import { nextCommandId, WebAPIError } from '../api/client';
import type { TedaWebClient } from '../api/client';
import type { CapabilitiesOut, WebProjectCreateRequest, WebProjectCreationStatus, WebProjectInfo, WebProjectLocation, WebProjectRouteExecution, WebSessionOut } from '../api/types';
import { readLocation, readProjectInfo } from './projectDirectory';

export interface ProjectCreationDraft {
  identity: string;
  label: string;
  objective: string;
  agentRef: string;
  consume: () => void;
  route?: WebProjectRouteExecution;
  onRouteStale?: (reason: string) => void;
}

export interface PlanRequest {
  goalId: string;
  objective: string;
  agentRef: string;
  commandId: string;
  planAccepted?: boolean;
}

export type CreatorConnection = { client: TedaWebClient; session: WebSessionOut; caps: CapabilitiesOut };
type SuggestedLocation = Extract<WebProjectLocation, { state: 'suggested' }>;
type ConfirmedLocation = { suggestion: SuggestedLocation; name?: string };
type SavedLocation = Extract<WebProjectLocation, { state: 'saved' }>;
type CreationNotice = { text: string; kind: 'pending' | 'success' | 'error' };
type CreationAttempt = { identity: string; request: WebProjectCreateRequest; location?: ConfirmedLocation; routeRef?: string; outcomeUnknown: boolean };

const ADVISOR = /^[A-Za-z0-9._:-]{1,64}$/;

export function useProjectCreation(
  creator: WebProjectInfo | undefined,
  connection: CreatorConnection | undefined,
  onCreated: (project: WebProjectInfo, plan: PlanRequest, location: SavedLocation | undefined) => void,
  refreshLocation: (signal: AbortSignal) => Promise<void>,
) {
  const [busy, setBusy] = useState(false);
  const [notice, setNotice] = useState<CreationNotice | null>(null);
  const [creations, setCreations] = useState<WebProjectCreationStatus[]>([]);
  const bindingKey = connection && creator ? `${creator.id}:${creator.workspace_id}:${connection.session.instance_id}:${connection.session.csrf}` : '';
  const showSuccess = useRef(false);
  const attempt = useRef<CreationAttempt | null>(null);
  const running = useRef<AbortController | null>(null);

  useEffect(() => () => { running.current?.abort(); }, []);

  const dismissSuccess = useCallback(() => {
    showSuccess.current = false;
    setNotice(previous => previous?.kind === 'success' ? null : previous);
  }, []);

  const refreshCreations = useCallback(async (signal?: AbortSignal) => {
    if (!creator || !connection) return;
    try {
      const out = await connection.client.creationStatus(connection.session, creator.workspace_id, undefined, signal);
      if (!signal?.aborted && out.instance_id === connection.session.instance_id &&
          out.workspace_id === creator.workspace_id) setCreations(out.creations);
    } catch (error) {
      if (!signal?.aborted) {
        // Never keep another connection's frozen draft or label after a failed status query.
        setCreations([]);
        setNotice({ text: error instanceof Error ? error.message : '无法核对原创建状态。', kind: 'error' });
      }
    }
  }, [creator, connection]);

  useEffect(() => {
    setCreations([]);
    setNotice(null);
    const controller = new AbortController();
    void refreshCreations(controller.signal);
    return () => controller.abort();
  }, [refreshCreations, bindingKey]);

  const finish = (result: Awaited<ReturnType<TedaWebClient['createProject']>>, request: WebProjectCreateRequest,
    agentRef: string, draftAgentRef: string, location: ConfirmedLocation | undefined, commandId: string, planAccepted = false) => {
    const project = readProjectInfo(result.project);
    if (project.id === creator?.id || project.instance_id === creator?.instance_id ||
        project.workspace_id === creator?.workspace_id || !project.folder || !result.goal_id || project.goal_id !== result.goal_id) {
      throw new Error('新项目回执缺少项目、目录或目标的关联信息。');
    }
    const saved = readLocation(result.location);
    if (saved && saved.state !== 'saved') throw new Error('项目文件夹回执无效。');
    const confirmedLabel = location?.name ? `~/${location.name}` : location?.suggestion.label;
    // The first planning command is fixed before the first card is ever sent and shared by normal and resumed paths.
    const plan: PlanRequest = {
      goalId: result.goal_id, objective: request.objective, agentRef: agentRef || request.advisor_id || draftAgentRef,
      commandId: 'goal-plan-' + commandId, planAccepted,
    };
    onCreated(project, plan, saved ?? (confirmedLabel ? { state: 'saved', label: confirmedLabel } : undefined));
  };

  const submit = (draft: ProjectCreationDraft, confirmed?: ConfirmedLocation, fresh = false) => {
    if (!creator || !connection || running.current || !draft.objective.trim() ||
        !connection.caps.chat.agents.some(agent => agent.ref === draft.agentRef && agent.available)) return;
    // Reuse an attempted command only through the explicit draft operation identity, never by matching text.
    let current = !fresh && attempt.current && attempt.current.identity === draft.identity &&
      attempt.current.outcomeUnknown ? attempt.current : null;
    if (!current) {
      const commandId = draft.route?.commandId ?? nextCommandId('project');
      current = {
        identity: draft.identity, location: confirmed, routeRef: draft.route?.routeRef, outcomeUnknown: false,
        request: {
          command_id: commandId, label: draft.label, objective: draft.objective,
          ...(ADVISOR.test(draft.agentRef) && { advisor_id: draft.agentRef }),
          ...(confirmed && { location_ref: confirmed.suggestion.ref }),
          ...(confirmed?.name && { location_name: confirmed.name }),
        },
      };
    }
    attempt.current = current;
    const controller = new AbortController();
    running.current = controller;
    showSuccess.current = true;
    setBusy(true);
    setNotice({ text: '正在创建项目…', kind: 'pending' });

    void (async () => {
      try {
        const result = await (current!.routeRef
          ? connection.client.createProject(connection.session, creator.workspace_id, current!.request, controller.signal, current!.routeRef)
          : connection.client.createProject(connection.session, creator.workspace_id, current!.request, controller.signal));
        if (controller.signal.aborted) return;
        current!.outcomeUnknown = false;
        finish(result, current!.request, current!.request.advisor_id ?? '', draft.agentRef, current!.location, current!.request.command_id);
        draft.consume();
        attempt.current = null;
        setNotice(showSuccess.current ? { text: `已创建「${readProjectInfo(result.project).label}」。`, kind: 'success' } : null);
        void refreshCreations();
      } catch (error) {
        if (controller.signal.aborted) return;
        const reason = error instanceof Error ? error.message : '创建回执不可用。';
        const code = error instanceof WebAPIError ? error.code : '';
        if (code === 'ProjectLocationConflict') {
          attempt.current = null;
          try {
            await refreshLocation(controller.signal);
          } catch {
            if (!controller.signal.aborted) setNotice({ text: '无法更新项目文件夹。请重新发送原稿以核对位置。', kind: 'error' });
            return;
          }
          if (!controller.signal.aborted) setNotice({ text: `${reason} 请重新发送原稿以核对位置。`, kind: 'error' });
        } else {
          if (code === 'ProjectRouteStale' && current) {
            current.routeRef = undefined;
            draft.onRouteStale?.(reason);
          }
          if (code === 'InvalidArgument' || code === 'AccessDenied' || code === 'RateLimited') {
            // Rejected before acceptance: never keep a pseudo-resumable record, next explicit send uses a new command.
            current!.outcomeUnknown = false;
          } else {
            current!.outcomeUnknown = true;
          }
          if (code === 'RateLimited' || code === 'InvalidArgument') attempt.current = null;
          setNotice({ text: `${reason} 请用原稿核对或重试创建。`, kind: 'error' });
        }
        void refreshCreations();
      } finally {
        if (!controller.signal.aborted) setBusy(false);
        if (running.current === controller) running.current = null;
      }
    })();
  };

  // Explicit same-command continuation of a host-frozen creation. Read-only status never calls this.
  const resume = (commandId: string) => {
    if (!creator || !connection || running.current) return;
    const controller = new AbortController();
    running.current = controller;
    setBusy(true);
    setNotice({ text: '正在继续原项目…', kind: 'pending' });
    void (async () => {
      try {
        const result = await connection.client.resumeCreation(connection.session, creator.workspace_id, commandId, controller.signal);
        if (controller.signal.aborted) return;
        const original = creations.find(item => item.command_id === commandId);
        const request: WebProjectCreateRequest = {
          command_id: commandId, label: original?.label ?? '', objective: original?.objective ?? '',
          ...(original?.advisor_id && { advisor_id: original.advisor_id }),
        };
        finish(result, request, original?.advisor_id ?? '', original?.advisor_id ?? '', undefined, commandId,
          original?.plan_state === 'attached');
        setNotice(showSuccess.current ? { text: `已继续原项目「${readProjectInfo(result.project).label}」。`, kind: 'success' } : null);
        attempt.current = null;
        void refreshCreations();
      } catch (error) {
        if (controller.signal.aborted) return;
        const reason = error instanceof Error ? error.message : '无法继续原创建。';
        setNotice({ text: reason, kind: 'error' });
        void refreshCreations();
      } finally {
        if (!controller.signal.aborted) setBusy(false);
        if (running.current === controller) running.current = null;
      }
    })();
  };

  return { busy, notice, submit, creations, refreshCreations, resume, dismissSuccess };
}
