import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { TedaWebClient, WebAPIError } from '../api/client';
import type { ChatOut, WebProjectInfo, WebSessionOut } from '../api/types';
import { BrandHome, BrandMark } from '../components/BrandMark';
import { WorkbenchView } from '../components/WorkbenchView';
import { AgentBoardView } from './AgentBoard';
import type { BoardInstruction } from './AgentBoard';
import { readDirectory } from './projectDirectory';
import type { ProjectDirectory } from './projectDirectory';
import { useProjectCreation } from './useProjectCreation';
import type { CreatorConnection } from './useProjectCreation';
import { advertisesBoardFunction, EMPTY_CHATS, useBoardProject } from './useBoardProject';
import type { BoardProject, BoardSelection } from './useBoardProject';
import { lockProject, observeLogout, reconnectVerified, signedOut } from './projectLogout';
import { useBoardField } from './useGoalRouting';
import { ReleaseExamples } from './ReleaseExamples';
import { TrashDialog, useTrash } from './TrashControls';
import { exampleId, type TrashEntry, type TrashSource, type TrashTarget } from './trashApi';
import { hasBoardFunction } from './useBoardProject';

const NO_PROJECTS: WebProjectInfo[] = [];

export const PROJECTS_ROOT = '/web/projects/';
const WORKBENCH_FRAGMENT = '#workbench';
const PROJECT_ENDPOINTS = new Set(['/web/session', '/web/api', '/web/logout', '/web/voice', '/web/resource',
  '/web/candidate/source', '/web/candidate/apk', '/web/candidate/web']);
const PROJECT_DRAFT_ENDPOINTS = new Set(['/web/draft']);
const MANAGED_ENDPOINTS = new Set(['/web/managed/preflight', '/web/managed/prepare', '/web/handoff']);
const CREATOR_ENDPOINTS = new Set([
  '/web/create', '/web/create/status', '/web/create/resume', '/web/route', '/web/route-threshold',
]);

type Connection = CreatorConnection | { error: string; loggedOut?: boolean };
type TrashConnection = Pick<CreatorConnection, 'client' | 'session'> | { error: string };

async function fetchProjectDirectory(signal: AbortSignal) {
  const response = await fetch(PROJECTS_ROOT + 'list', {
    credentials: 'same-origin', redirect: 'error', cache: 'no-store', signal,
  });
  if (!response.ok) throw new Error('无法读取项目列表。');
  return readDirectory(await response.json());
}

function useProjectDirectory() {
  const [directory, setDirectory] = useState<ProjectDirectory | null>(null);
  const [error, setError] = useState('');

  const request = useRef<AbortController | null>(null);
  const refresh = useCallback(() => {
    request.current?.abort();
    const controller = new AbortController();
    request.current = controller;
    void fetchProjectDirectory(controller.signal).then(fresh => {
      if (controller.signal.aborted) return;
      setDirectory(previous => {
        const preserve = (item: WebProjectInfo, previousItem?: WebProjectInfo) =>
          previousItem && item.label === previousItem.label && item.workspace_id === previousItem.workspace_id &&
          item.instance_id === previousItem.instance_id && item.revision === previousItem.revision &&
          item.goal_id === previousItem.goal_id && item.folder === previousItem.folder &&
          item.route_threshold === previousItem.route_threshold ? previousItem : item;
        return {
          ...fresh,
          creator: fresh.creator && preserve(fresh.creator, previous?.creator),
          trashController: fresh.trashController && preserve(fresh.trashController, previous?.trashController),
          projects: fresh.projects.map(item => preserve(item, previous?.projects.find(prior => prior.id === item.id))),
        };
      });
      setError('');
    }, problem => {
      if (!controller.signal.aborted) setError(problem instanceof Error ? problem.message : '无法读取项目列表。');
    });
  }, []);
  useEffect(() => {
    refresh();
    return () => request.current?.abort();
  }, [refresh]);
  return { directory, error, setDirectory, refresh, cancelRefresh: () => request.current?.abort() };

}

function ProjectConnection({
  project,
  creator = false,
  onConnection,
  onTrashSession,
}: {
  project: WebProjectInfo;
  creator?: boolean;
} & (
  | { onConnection: (id: string, connection: Connection) => void; onTrashSession?: never }
  | { onConnection?: never; onTrashSession: (id: string, connection: TrashConnection) => void }
)) {
  useEffect(() => {
    const controller = new AbortController();
    const client = new TedaWebClient({
      projectBinding: { ...project, allowManagedHandoff: !creator && !onTrashSession },
      fetchImpl: (path, init) => {
        if (typeof path !== 'string' ||
            (!PROJECT_ENDPOINTS.has(path) && !PROJECT_DRAFT_ENDPOINTS.has(path) &&
             !(creator ? CREATOR_ENDPOINTS : MANAGED_ENDPOINTS).has(path))) {
          return Promise.reject(new WebAPIError(404, 'UNAVAILABLE', '此项目未开放该操作。'));
        }
        if (onTrashSession && path !== '/web/session' && path !== '/web/logout') {
          return Promise.reject(new WebAPIError(404, 'UNAVAILABLE', '此入口只管理当前看板。'));
        }
        return fetch(`${PROJECTS_ROOT}${project.id}${path}`, { ...init, redirect: 'error' });
      },
    });
    const fail = (error: string) => {
      if (!controller.signal.aborted) (onConnection ?? onTrashSession)(project.id, { error });
    };
    const unsubscribe = client.subscribeSessionExpired(reason => fail(reason || '项目会话已失效。'));
    const signal = AbortSignal.any([controller.signal, AbortSignal.timeout(15_000)]);
    const connect = async () => {
      const session = await client.restoreSession(signal);
      if (!session.csrf || !session.expires_at) throw new Error('项目会话回执无效。');
      if (onTrashSession) {
        if (session.instance_id !== project.instance_id) throw new Error('回收站会话对应的看板已变化。');
        if (!signal.aborted) onTrashSession(project.id, { client, session });
        return;
      }
      const caps = await client.getCapabilities(signal);
      if (!signal.aborted) onConnection(project.id, { client, session, caps });
    };
    // 两个页签首次连接或恢复同一项目时，共用的 Cookie 只能依次建立。
    const ready = navigator.locks
      ? navigator.locks.request('teda-project-session:' + project.id, { signal }, connect)
      : connect();
    void ready.catch(error => {
      fail(signal.aborted ? '连接项目超时。请重新加载页面。' :
        error instanceof Error ? error.message : '项目连接失败。');
    });
    return () => {
      unsubscribe();
      controller.abort();
      client.clearSession();
    };
  }, [project, creator, onConnection, onTrashSession]);
  return null;
}

function ProjectBoard({
  project,
  connection,
  chats,
  selected,
  overviewVisible,
  removedGoals,
  onBoard,
}: {
  project: WebProjectInfo;
  connection: Exclude<Connection, { error: string }>;
  chats: Record<string, ChatOut>;
  selected: BoardSelection | null;
  overviewVisible: boolean;
  removedGoals: readonly TrashEntry[];
  onBoard: (project: BoardProject) => void;
}) {
  const view = useBoardProject({
    ...connection, id: project.id, label: project.label, board: null, chats,
    active: true, selected, overviewVisible, removedGoals, projectGoal: project.goal_id, folder: project.folder,
  });
  useEffect(() => onBoard(view), [onBoard, view]);

  return null;
}

function route() {
  const match = /^\/web\/projects\/([A-Za-z0-9_-]+)\/$/.exec(window.location.pathname);
  const prefix = WORKBENCH_FRAGMENT + '?';
  const hash = window.location.hash;
  const params = new URLSearchParams(match && hash.startsWith(prefix) ? hash.slice(prefix.length) : '');
  return {
    projectId: match?.[1] ?? null,
    goalId: params.get('goal') || null,
    taskId: params.get('task') || null,
    questionId: params.get('question') || null,
  };
}

function ProjectGate({
  message,
  reconnect,
  onBack,
}: {
  message: string;
  reconnect?: () => void;
  onBack?: () => void;
}) {
  return (
    <main className="gate-shell">
      <section className="gate-card">
        <BrandMark />
        <h1 className="gate-title">{message}</h1>
        {reconnect && <>
          <p>仅重连这个项目。宿主会重新核对当前会话、工程和权限。</p>
          <button type="button" className="btn" onClick={reconnect}>重新连接</button>
        </>}
        {onBack ? (
          <button type="button" className="btn" onClick={onBack}>回总看板</button>
        ) : (
          <button type="button" className="btn" onClick={() => window.location.reload()}>重新加载</button>
        )}
      </section>
    </main>
  );
}

export function ProjectsApp() {
  const { directory, error, setDirectory, refresh, cancelRefresh } = useProjectDirectory();
  const [location, setLocation] = useState(route);
  const [instruction, setInstruction] = useState<{ projectId: string; draft: BoardInstruction } | null>(null);
  const [overviewVisited, setOverviewVisited] = useState(location.projectId === null);
  const [selected, setSelected] = useBoardField<BoardSelection | null>('projects-selection', null);
  const [connections, setConnections] = useState<Record<string, Connection>>({});
  const [boards, setBoards] = useState<Record<string, BoardProject>>({});
  const [hiddenExamples, setHiddenExamples] = useBoardField<string[]>('hidden-examples', []);
  const [homeVisit, setHomeVisit] = useState(0);
  const [examplesOpen, setExamplesOpen] = useState(false);
  const [chats, setChats] = useState<Record<string, Record<string, ChatOut>>>({});
  const creator = directory?.creator;
  const trashController = directory?.trashController;
  const [mountedSession, setMountedSession] = useState<{ id: string; connection: TrashConnection }>();
  const setMountedConnection = useCallback((id: string, connection: TrashConnection) => setMountedSession({ id, connection }), []);
  const boundMounted = mountedSession?.id === trashController?.id ? mountedSession?.connection : undefined;
  const boundCreator = creator && Object.hasOwn(connections, creator.id) ? connections[creator.id] : undefined;
  const creation = useProjectCreation(creator, boundCreator && !('error' in boundCreator) ? boundCreator : undefined,
    (project, plan, creatorLocation) => {
      const existing = directory?.projects.find(item => item.id === project.id);
      if (existing) {
        if (existing.instance_id !== project.instance_id || existing.workspace_id !== project.workspace_id ||
            existing.goal_id !== project.goal_id) throw new Error('新项目回执与已有项目冲突。');
        // Project already in the directory: only an explicit continuation binds the original first-plan command.
        if (plan.planAccepted) setInstruction(null);
        else setInstruction({ projectId: existing.id, draft: {
          goalId: existing.goal_id ?? plan.goalId, agentRef: plan.agentRef, text: plan.objective, propose: true, planCommandId: plan.commandId,
        } });
        goWorkbench(existing.id, existing.goal_id ?? plan.goalId);
        return;
      }
      cancelRefresh();
      setDirectory(previous => previous && {
        ...previous, hasRealProjects: true, projects: [...previous.projects, project],
        creatorLocation: creatorLocation ?? previous.creatorLocation,
      });
      setInstruction({ projectId: project.id, draft: {
        goalId: plan.goalId, agentRef: plan.agentRef, text: plan.objective, propose: true, planCommandId: plan.commandId,
      } });
      goWorkbench(project.id, plan.goalId);
    },
    async (signal) => {
      const fresh = await fetchProjectDirectory(signal);
      if (!fresh.creatorLocation || fresh.creator?.id !== creator?.id ||
          fresh.creator?.instance_id !== creator?.instance_id || fresh.creator?.workspace_id !== creator?.workspace_id) {
        throw new Error('创建入口已变更。');
      }
      if (!signal.aborted) setDirectory(previous => previous && { ...previous, creatorLocation: fresh.creatorLocation });
    },
  );
  useEffect(() => {
    if (!location.projectId) void creation.refreshCreations();
  }, [location.projectId, creation.refreshCreations]);
  const readRouteThreshold = async (signal: AbortSignal) => {
    const { creator: fresh } = await fetchProjectDirectory(signal);
    if (!fresh || fresh.id !== creator?.id || fresh.instance_id !== creator.instance_id ||
        fresh.workspace_id !== creator.workspace_id) throw new Error('创建入口已变更。');
    const value = fresh.route_threshold;
    if (typeof value !== 'number' || !Number.isInteger(value) || value < 0 || value > 100) {
      throw new Error('创建入口未提供有效的追问阈值。');
    }
    return value;
  };
  const updateLocation = useCallback(() => {
    const next = route();
    if (!next.projectId) {
      setOverviewVisited(true);
      setInstruction(null);
    }
    setLocation(next);
  }, []);

  useEffect(() => {
    window.addEventListener('popstate', updateLocation);
    window.addEventListener('hashchange', updateLocation);
    return () => {
      window.removeEventListener('popstate', updateLocation);
      window.removeEventListener('hashchange', updateLocation);
    };
  }, [updateLocation]);

  const setConnection = useCallback((id: string, connection: Connection) => {
    setConnections(previous => ({ ...previous, [id]: connection }));
    if ('error' in connection) {
      setSelected(previous => previous?.projectId === id ? null : previous);
      setBoards(previous => {
        const next = { ...previous };
        delete next[id];
        return next;
      });
    }
  }, []);

  const recheckAgents = async (id: string, signal: AbortSignal) => {
    const connection = connections[id];
    if (!connection || 'error' in connection) throw new Error('项目连接已变化。');
    const caps = await connection.client.getCapabilities(signal);
    if (signal.aborted) return;
    setConnections(previous => previous[id] === connection ? { ...previous, [id]: { ...connection, caps } } : previous);
  };

  const updateProjectSession = useCallback((id: string, client: TedaWebClient, session: WebSessionOut) => {
    const isCurrent = () => {
      const current = client.getSessionMeta();
      return current?.csrf === session.csrf && current.instance_id === session.instance_id;
    };
    if (!isCurrent()) return;
    setConnections(previous => {
      const connection = previous[id];
      if (!connection || 'error' in connection || connection.client !== client || !isCurrent()) return previous;
      return { ...previous, [id]: { ...connection, session } };
    });
    setSelected(previous => previous?.projectId === id && previous.goalConversation &&
      previous.goalConversation.instanceId !== session.instance_id ? null : previous);
    void client.getCapabilities().then(caps => {
      setConnections(previous => {
        const connection = previous[id];
        if (!connection || 'error' in connection || connection.client !== client || !isCurrent()) return previous;
        return { ...previous, [id]: { client, session, caps } };
      });
    }, () => {
      setBoards(previous => {
        if (!isCurrent() || !Object.hasOwn(previous, id)) return previous;
        const next = { ...previous };
        delete next[id];
        return next;
      });
    });
  }, []);

  const setBoard = useCallback((project: BoardProject) => {
    setBoards(previous => ({ ...previous, [project.id]: project }));
  }, []);

  const goOverview = useCallback(() => {
    history.pushState(null, '', PROJECTS_ROOT + '#agents');
    updateLocation();
  }, [updateLocation]);

  const goHome = () => {
    setSelected(null);
    setExamplesOpen(false);
    setHomeVisit(current => current + 1);
    if (window.location.pathname + window.location.search + window.location.hash !== PROJECTS_ROOT + '#agents') goOverview();
  };

  const goWorkbench = (projectId: string, goalId: string | null, taskId?: string, questionId?: string) => {
    const params = new URLSearchParams();
    if (goalId) params.set('goal', goalId);
    if (taskId) params.set('task', taskId);
    if (questionId) params.set('question', questionId);
    const fragment = params.size ? `${WORKBENCH_FRAGMENT}?${params}` : WORKBENCH_FRAGMENT;
    history.pushState({ fromOverview: !location.projectId }, '', `${PROJECTS_ROOT}${projectId}/${fragment}`);
    updateLocation();
  };

  const projectId = location.projectId;
  const saveChats = useCallback((value: Record<string, ChatOut>) => {
    if (projectId) setChats(previous => ({ ...previous, [projectId]: value }));
  }, [projectId]);

  const projects = directory?.projects ?? NO_PROJECTS;
  const [retrying, setRetrying] = useState<string>();
  const disconnect = useCallback((project: WebProjectInfo, announce = false) => {
    lockProject(project, announce);
    setRetrying(previous => previous === project.id ? undefined : previous);
    setInstruction(previous => previous?.projectId === project.id ? null : previous);
    setConnection(project.id, { error: '此项目会话已注销。', loggedOut: true });
    setChats(previous => {
      const next = { ...previous };
      delete next[project.id];
      return next;
    });
  }, [setConnection]);
  useEffect(() => observeLogout(projects, disconnect), [projects, disconnect]);
  const sessionContext = useRef({ projects, retrying });
  sessionContext.current = { projects, retrying };
  const onProjectConnection = useCallback((id: string, connection: Connection) => {
    const item = sessionContext.current.projects.find(project => project.id === id);
    if (!item) return;
    if (signedOut(item)) {
      if (id !== sessionContext.current.retrying) return;
      setRetrying(undefined);
      if (!('error' in connection)) reconnectVerified(item);
    }
    setConnection(id, connection);
  }, [setConnection]);
  const loggedOut = projects.filter(signedOut).map(item => item.id);
  const reconnect = (id: string) => { if (!retrying && loggedOut.includes(id)) setRetrying(id); };
  const lifecycleAvailable = directory?.removedExampleIds !== undefined || Boolean(trashController);
  const trashSources = useMemo(() => {
    const sources: TrashSource[] = [];
    if (trashController && boundMounted && !('error' in boundMounted)) {
      sources.push({ kind: 'host', mounted: true, client: boundMounted.client, prefix: PROJECTS_ROOT + trashController.id,
        instanceId: boundMounted.session.instance_id, workspaceId: trashController.workspace_id, csrf: boundMounted.session.csrf });
    } else if (lifecycleAvailable && creator && boundCreator && !('error' in boundCreator)) {
      sources.push({ kind: 'host', client: boundCreator.client, prefix: PROJECTS_ROOT + creator.id,
        instanceId: boundCreator.session.instance_id, workspaceId: creator.workspace_id, csrf: boundCreator.session.csrf });
    }
    for (const item of projects) {
      const connection = connections[item.id];
      if (!lifecycleAvailable || !connection || 'error' in connection ||
          !hasBoardFunction(connection.caps, 'ui.board.get')) continue;
      sources.push({ kind: 'goals', projectId: item.id, label: item.label, client: connection.client,
        instanceId: connection.session.instance_id, workspaceId: item.workspace_id, csrf: connection.session.csrf,
        writable: hasBoardFunction(connection.caps, 'ui.board.apply') && !connection.caps.workspace?.read_only });
    }
    return sources;
  }, [lifecycleAvailable, creator, boundCreator, trashController, boundMounted, projects, connections]);
  const hostConnection = trashController ? boundMounted : boundCreator;
  const trash = useTrash(trashSources, {
    hostPending: lifecycleAvailable && Boolean((trashController || creator) && !hostConnection),
    hostConnectionError: hostConnection && 'error' in hostConnection ? hostConnection.error : undefined,
    onSync: refresh,
    onWrite: ({ target, action }) => {
      if (target.kind === 'goal') return;
      if (target.kind === 'project' && action === 'delete') {
        setDirectory(previous => previous && {
          ...previous, projects: previous.projects.filter(item => item.id !== target.id),
        });
      }
      refresh();
    },
  });
  const availableProjects = projects.filter(item => !trash.entries.some(entry => entry.kind === 'project' && entry.id === item.id));
  const openRestored = (entry: TrashTarget) => {
    if (entry.kind === 'example') return;
    const item = availableProjects.find(row => row.id === (entry.kind === 'goal' ? entry.projectId : entry.id));
    if (!item || loggedOut.includes(item.id) || (entry.kind === 'goal' && item.workspace_id !== entry.workspaceId)) return;
    const connection = connections[item.id];
    if (!connection || 'error' in connection) return;
    return () => goWorkbench(item.id, entry.kind === 'goal' ? entry.id : item.goal_id ?? null);
  };
  const activeProject = availableProjects.find(project => project.id === projectId);
  const currentRemovedGoals = trash.goals(projectId ?? '');
  const routeGoalDeleted = currentRemovedGoals.some(entry => entry.id === location.goalId);
  const chosenCard = selected && boards[selected.projectId]?.cards.find(card => card.id === selected.cardId);
  const selectedGoal = selected?.activityGoalId ?? selected?.goalConversation?.goalId ??
    chosenCard?.thread?.goalId ?? chosenCard?.run?.goal?.id ?? chosenCard?.run?.history?.goalId ?? chosenCard?.scope ??
    (selected?.cardId.startsWith('workbench:') ? selected.cardId.slice('workbench:'.length) : undefined);
  const removedSelection = Boolean(selected && directory && (!availableProjects.some(item => item.id === selected.projectId) ||
    trash.goals(selected.projectId).some(entry => entry.id === selectedGoal)));
  const visibleSelection = removedSelection || (selected && loggedOut.includes(selected.projectId)) ? null : selected;
  const [exitedProject, setExitedProject] = useState<string | null>(null);
  const routeNotice = routeGoalDeleted ? '原目标已移到回收站。'
    : exitedProject && !availableProjects.some(item => item.id === exitedProject)
      ? '原项目已不可用。可在回收站查看可恢复的项目。' : '';
  useEffect(() => {
    if (removedSelection) setSelected(null);
  }, [removedSelection, setSelected]);
  useEffect(() => {
    if (!directory || !projectId) return;
    if (!activeProject) {
      history.replaceState(null, '', PROJECTS_ROOT + '#agents');
      updateLocation();
      setExitedProject(projectId);
    } else if (routeGoalDeleted) {
      // Keep other drafts and queues in the mounted workbench.
      history.replaceState(null, '', PROJECTS_ROOT + projectId + '/' + WORKBENCH_FRAGMENT);
    }
  }, [directory, projectId, activeProject, routeGoalDeleted, updateLocation]);
  useEffect(() => {
    if (!directory) return;
    const present = new Set(directory.projects.map(item => item.id));
    const prune = <T,>(previous: Record<string, T>) => {
      const entries = Object.entries(previous).filter(([id]) => id === creator?.id || present.has(id));
      return entries.length === Object.keys(previous).length ? previous : Object.fromEntries(entries);
    };
    setBoards(prune);
    setConnections(prune);
    setChats(prune);
  }, [directory, creator?.id]);
  const instructionRemoved = instruction && (!availableProjects.some(item => item.id === instruction.projectId) ||
    trash.goals(instruction.projectId).some(entry => entry.id === instruction.draft.goalId));
  useEffect(() => {
    if (directory && instructionRemoved) setInstruction(null);
  }, [directory, instructionRemoved]);
  const activeConnection = activeProject && Object.hasOwn(connections, activeProject.id)
    ? connections[activeProject.id] : undefined;
  const activeClient = activeConnection && !('error' in activeConnection) ? activeConnection.client : undefined;
  const transitionActiveProject = useCallback((session: WebSessionOut) => {
    if (projectId && activeClient) updateProjectSession(projectId, activeClient, session);
  }, [projectId, activeClient, updateProjectSession]);

  if (error && !directory) return <ProjectGate message={error} />;

  const attached = availableProjects.filter(project => overviewVisited || project.id === projectId);
  const boardProjects = availableProjects.flatMap(project => {
    const board = boards[project.id];
    const connection = connections[project.id];
    return board && connection && !('error' in connection) && board.session.csrf === connection.session.csrf ? [board] : [];
  });

  const removedIds = trash.exampleRevisions
    ? trash.entries.filter(entry => entry.kind === 'example').map(entry => entry.id)
    : directory?.removedExampleIds ?? [];
  const examplesReady = creator && Boolean(boundCreator && (
    'error' in boundCreator || trash.exampleRevisions || trash.hostError));
  const showExamples = lifecycleAvailable && examplesReady && !trashController;
  const hasProjects = Boolean(directory?.hasRealProjects || projects.length);
  const hasExamples = exampleId.options.some(id => !removedIds.includes(id));
  const examplesOnly = Boolean(showExamples && hasExamples && !hasProjects &&
    trash.exampleRevisions && !trash.hostError && !error);
  const removeProject = (item: WebProjectInfo) => item.revision !== undefined
    ? trash.confirm({ kind: 'project', mounted: Boolean(trashController), id: item.id, label: item.label, revision: item.revision }) : undefined;
  const projectDraftKey = activeProject && 'workbench-drafts:' + JSON.stringify([activeProject.id, activeProject.workspace_id]);
  const activeFirstPlan = activeProject ? (() => {
    const item = creation.creations.find(entry => entry.state === 'attached' && entry.project_id === activeProject.id &&
      Boolean(entry.goal_id) && entry.goal_id === (activeProject.goal_id ?? entry.goal_id) && entry.plan_state !== 'attached' &&
      Boolean(entry.plan_command_id && entry.advisor_id));
    return item ? { goalId: item.goal_id!, planCommandId: item.plan_command_id!, agentRef: item.advisor_id!, text: item.objective ?? '' } : undefined;
  })() : undefined;

  return (
    <BrandHome.Provider value={{ href: PROJECTS_ROOT + '#agents', visit: homeVisit, go: goHome }}>
      {!projectId && <TrashDialog controls={trash} openTarget={openRestored} />}
      {(overviewVisited || lifecycleAvailable) && creator ? (
        <ProjectConnection key={creator.id} project={creator} creator onConnection={setConnection} />
      ) : null}
      {trashController ? (
        <ProjectConnection key={trashController.id} project={trashController} onTrashSession={setMountedConnection} />
      ) : null}
      {attached.filter(project => !signedOut(project) || project.id === retrying).map(project => (
        <ProjectConnection key={project.id} project={project} onConnection={onProjectConnection} />
      ))}
      {attached.map(project => {
        const connection = Object.hasOwn(connections, project.id) ? connections[project.id] : undefined;
        return connection && !('error' in connection) && connection.caps.instance_id === connection.session.instance_id ? (
          <ProjectBoard key={project.id} project={project} connection={connection}
            chats={Object.hasOwn(chats, project.id) ? chats[project.id] : EMPTY_CHATS} selected={visibleSelection}
            removedGoals={trash.goals(project.id)}
            overviewVisible={!projectId} onBoard={setBoard} />
        ) : null;
      })}
      {overviewVisited ? (
        <AgentBoardView
          multi
          active={!projectId}
          projects={boardProjects}
          projectOptions={availableProjects}
          loggedOut={loggedOut} reconnect={reconnect} reconnecting={retrying}
          creator={creator}
          creatorLocation={directory?.creatorLocation}
          readRouteThreshold={readRouteThreshold}
          creatorConnection={boundCreator && !('error' in boundCreator) ? boundCreator : undefined}
          creation={creation}
          projectErrors={[...(boundMounted && 'error' in boundMounted ? [`回收站 · ${boundMounted.error}`] : []), ...(boundCreator && 'error' in boundCreator ? [`新建项目 · ${boundCreator.error}`] : []), ...projects.flatMap(project => {
            const connection = Object.hasOwn(connections, project.id) ? connections[project.id] : undefined;
            return connection && 'error' in connection && !connection.loggedOut ? [`${project.label} · ${connection.error}`] : [];
          })]}
          connecting={!directory || Boolean(creator && !boundCreator) || projects.some(project => !Object.hasOwn(connections, project.id))}
          selected={visibleSelection}
          trash={lifecycleAvailable ? trash : undefined}
          refreshDirectory={refresh}
          recheckAgents={recheckAgents}
          routeNotice={routeNotice || error}
          mountedProjects={Boolean(trashController)}
          examplesOnly={examplesOnly}
          examplesAction={creator && lifecycleAvailable && hasProjects && hasExamples ?
            <button type="button" className="ag-btn" aria-expanded={examplesOpen}
              onClick={() => setExamplesOpen(!examplesOpen)}>{examplesOpen ? '收起示例' : '看看 TEDA 怎么做'}</button> : null}
          examples={showExamples && (!hasProjects || examplesOpen) ? <ReleaseExamples hasRealProjects={false} featured={examplesOnly}
            {...(hasProjects ? { onClose: () => setExamplesOpen(false) } : {})}
            removedIds={removedIds} hidden={hiddenExamples}
            onRestore={id => setHiddenExamples(previous => id ? previous.filter(value => value !== id) : [])}
            onHide={id => {
              setHiddenExamples(previous => [...previous, id]);
            }} /> : null}
          onSelect={setSelected}
          onWorkbench={goWorkbench}
          onGoalPreview={(id, draft) => {
            setInstruction({ projectId: id, draft });
            goWorkbench(id, draft.goalId ?? null);
          }}
        />
      ) : null}
      {projectId && directory ? (
        !activeProject ? <ProjectGate message="项目不在当前列表中。" onBack={goOverview} />
          : loggedOut.includes(projectId)
            ? <ProjectGate message={retrying === projectId ? '正在核对项目会话…' : activeConnection && 'error' in activeConnection && !activeConnection.loggedOut
                ? `无法重连${activeProject.label} · ${activeConnection.error}` : `${activeProject.label} · 此项目会话已注销`}
                reconnect={retrying ? undefined : () => reconnect(projectId)} onBack={goOverview} />
          : activeConnection && 'error' in activeConnection
            ? <ProjectGate message={activeConnection.error} onBack={goOverview} />
            : activeConnection ? (
              <WorkbenchView
                key={JSON.stringify(location)}
                client={activeConnection.client}
                session={activeConnection.session}
                onSessionTransition={transitionActiveProject}
                onLogout={async () => {
                  await activeConnection.client.logout();
                  disconnect(activeProject, true);
                  goOverview();
                }}
                projectView={{
                  trash: lifecycleAvailable ? trash : undefined, openRestored,
                  routeNotice: routeNotice || error,
                  projectId, label: activeProject.label,
                  mounted: Boolean(trashController),
                  removeProject: activeProject.revision !== undefined ? () => removeProject(activeProject) : undefined,
                  removedGoals: currentRemovedGoals,
                  draftKey: projectDraftKey,
                  goalId: routeGoalDeleted ? null : location.goalId ?? (!location.taskId && instruction?.projectId !== projectId &&
                    !advertisesBoardFunction(activeConnection.caps, 'ui.goals.route') ? activeProject.goal_id ?? null : null),
                  taskId: routeGoalDeleted ? null : location.taskId,
                  questionId: routeGoalDeleted ? null : location.questionId,
                  chats: Object.hasOwn(chats, projectId) ? chats[projectId] : EMPTY_CHATS,
                  onChats: saveChats,
                  onBack: () => { setSelected(null); goOverview(); },
                  origin: history.state?.fromOverview && visibleSelection?.projectId === projectId
                    ? { label: visibleSelection.cardId ? visibleSelection.cardId.startsWith('run:') ? '返回任务记录' : '返回会话'
                      : visibleSelection.activityGoalId ? '返回目标详情' : '返回运行与任务', onReturn: goOverview }
                    : undefined,
                  onInstructionHandled: () => setInstruction(previous => previous?.projectId === projectId ? null : previous),
                  onGoalConversation: goalConversation => {
                    setSelected({ projectId, cardId: '', goalConversation });
                    goOverview();
                  },
                  instruction: instruction?.projectId === projectId ? instruction.draft : undefined,
                  firstPlan: activeFirstPlan,
                }}
              />
            ) : null
      ) : null}
    </BrandHome.Provider>
  );
}
