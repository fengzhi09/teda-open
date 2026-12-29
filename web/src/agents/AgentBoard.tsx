import { TrashButton, TrashLauncher, type TrashControls } from './TrashControls';
import { goalTrashTarget } from './trashApi';
import type { ReactNode } from 'react';
import { allowsDataDisplay } from '../api/client';
import { BrandHome, BrandLink, BrandMark } from '../components/BrandMark';
import { resolveL3ChatSelection } from '../api/chatL3';
import { ThemeToggle } from '../theme/ThemeToggle';
import { AgentManagers } from '../managers/AgentManagers';
import {
  ArrowLeftOutlined,
  CheckCircleOutlined,
  ExclamationCircleOutlined,
  MessageOutlined,
  ProjectOutlined,
  ReloadOutlined,
  SearchOutlined,
  SettingOutlined,
  SyncOutlined,
  ToolOutlined,
} from '@ant-design/icons';
import { useCallback, useContext, useEffect, useId, useLayoutEffect, useRef, useState } from 'react';
import type { KeyboardEvent as ReactKeyboardEvent } from 'react';
import { nextCommandId, WebAPIError, type PreparedChatSend, type TedaWebClient, type WebProjectDraftSendOut } from '../api/client';
import type { BoardOut, CapabilitiesOut, ChatCapabilities, ChatGoalOffer, ChatOut, GoalConversationBinding, WebProjectInfo, WebProjectLocation, WebProjectRouteAdvice, WebProjectRouteExecution, WebSessionOut } from '../api/types';
import type { Card, Lane } from './cards';
import { latestInstruction } from './cards';
import { Terminal } from './Terminal';
import { L2DrilldownLiveContainer } from '../workbench/L2DrilldownLiveContainer';
import { GoalConversation } from './GoalConversation';
import type { GoalConversationDraft } from './GoalConversation';
import { adviserReplyForOffer, isCurrentGoalOffer } from '../goalStart/reviewedGoal';
import { MessageComposer } from './MessageComposer';
import { SaveGoalDialog } from '../goalStart/SaveGoalDialog';
import { AgentAvailability } from './AgentAvailability';
import { ProjectLocationPrompt } from './ProjectLocationPrompt';
import { RouteThresholdDialog } from './RouteThresholdDialog';
import { ProjectRoutePrompt, type Recipient, routeAdviceSummary } from './ProjectRoutePrompt';
import { useVoiceInput } from '../voice/useVoiceInput';
import type { VoiceTarget } from '../voice/useVoiceInput';
import type { CreatorConnection, useProjectCreation } from './useProjectCreation';
import { advertisesBoardFunction, hasBoardFunction, useBoardProject } from './useBoardProject';
import type { BoardProject, BoardSelection } from './useBoardProject';
import { goalConversation } from './useSessions';
import { activateBoardCard, displayGoalTitle, GoalDetail, GoalGroups, HistoryCards, type LaneFilter } from './GoalBoard';
import type { ActivityGoal } from './goalActivity';
import { clearGoalPosition, goalReadingKey } from './goalReadingPosition';
import { getRouteWindowId, useBoardField, useGoalRouting, type GoalBinding, type GoalDraftOwner } from './useGoalRouting';
import { useBoardDraft } from './useBoardDraft';
import { confirmDraftForPlan, type GoalDraftConfirmation } from './goalDraftPlan';
import './board.css';

type KindFilter = 'all' | Card['kind'];
type RouteState = { phase: 'checking' } | { phase: 'choice'; advice?: WebProjectRouteAdvice; blocker?: string };
const AUTOMATIC_PROJECT = 'auto:project';

const LANES: Lane[] = ['need', 'working', 'done'];
const LANE_LABEL: Record<Lane, string> = { need: '需要你', working: '进行中', done: '已完成' };
const LANE_EMPTY: Record<Lane, string> = { need: '暂无待处理', working: '暂无进行中', done: '暂无已完成' };
const KIND_LABEL: Record<Card['kind'], string> = { thread: '会话', run: '任务', workbench: '工作台' };

function shortName(label: string) {
  const line = label.trim().split(/[。！？!?\n]/, 1)[0] || label;
  const chars = Array.from(line);
  return chars.length > 12 ? chars.slice(0, 12).join('') + '…' : line;
}

function pad2(n: number): string {
  return n < 10 ? `0${n}` : String(n);
}

function fullTime(iso: string): string {
  const t = Date.parse(iso);
  if (Number.isNaN(t)) return '';
  const d = new Date(t);
  return `${d.getFullYear()}-${pad2(d.getMonth() + 1)}-${pad2(d.getDate())} ${pad2(d.getHours())}:${pad2(d.getMinutes())}`;
}

function relTime(iso: string): string {
  const t = Date.parse(iso);
  if (Number.isNaN(t)) return '';
  const diff = Math.max(0, Date.now() - t);
  const mins = Math.floor(diff / 60000);
  if (mins < 1) return '刚刚';
  if (mins < 60) return `${mins} 分钟前`;
  const hours = Math.floor(mins / 60);
  if (hours < 24) return `${hours} 小时前`;
  const days = Math.floor(hours / 24);
  if (days < 30) return `${days} 天前`;
  const d = new Date(t);
  return `${d.getFullYear()}-${pad2(d.getMonth() + 1)}-${pad2(d.getDate())}`;
}

export function AgentBoard(props: {
  client: TedaWebClient;
  session: WebSessionOut;
  caps: CapabilitiesOut | null;
  board: BoardOut | null;
  chats: Record<string, ChatOut>;
  active: boolean;
  goalConversation?: BoardSelection;
  trash?: TrashControls;
  onExit: () => void;
  onGoalPreview?: (instruction: BoardInstruction) => void;
  onWorkbench: (goalId: string | null, taskId?: string, questionId?: string) => void;
}) {
  const [selected, setSelected] = useBoardField<BoardSelection | null>('single-selection', null);
  useEffect(() => {
    if (props.goalConversation) setSelected(props.goalConversation);
  }, [props.goalConversation]);
  const label = props.caps?.workspace?.label || props.caps?.workspace_label || '当前工作区';
  const removedGoals = props.trash?.goals('');
  const removed = removedGoals?.some(entry => entry.id === (selected?.activityGoalId ?? selected?.goalConversation?.goalId));
  useEffect(() => { if (removed) setSelected(null); }, [removed, setSelected]);
  const project = useBoardProject({ ...props, id: '', label, selected, removedGoals });
  return (
    <AgentBoardView
      projects={[project]}
      projectOptions={[project]}
      active={props.active}
      selected={removed ? null : selected}
      trash={props.trash}
      onSelect={setSelected}
      onExit={props.onExit}
      onGoalPreview={props.onGoalPreview ? (_, instruction) => props.onGoalPreview?.(instruction) : undefined}
      onWorkbench={(_, goalId, taskId, questionId) => props.onWorkbench(goalId, taskId, questionId)}
    />
  );
}

function availableConversation(project: BoardProject | undefined, goalId: string | undefined, agent: string) {
  if (!project || !goalId || !agent) return;
  const { caps, session } = project;
  const workspace = caps?.workspace?.workspace_id;
  if (!workspace || !session.instance_id || !caps?.chat.goal_conversation?.agent_refs.includes(agent) ||
    !hasBoardFunction(caps, 'ui.goals.conversation.get') || !hasBoardFunction(caps, 'ui.goals.conversation.send')) return;
  const goal = project.runs.board?.goals.find(item => item.id === goalId);
  if (!goal?.spec_revision) return;
  return {
    goal,
    binding: {
      expected_workspace_id: workspace,
      expected_backend_instance_id: session.instance_id,
      goal_id: goalId,
      agent_ref: agent,
    },
    scope: JSON.stringify([project.id, workspace, caps.workspace?.config_revision, goalId, agent]),
  };
}

interface ProjectCard {
  key: string;
  project: BoardProject;
  card: Card;
}

function composerTarget(id: string, ref: string, project?: BoardProject, goalId?: string, noGoal = false) {
  return advertisesBoardFunction(project?.caps, 'ui.goals.route')
    ? JSON.stringify([id, ref, project?.session.instance_id, project?.caps?.workspace?.workspace_id, goalId, noGoal])
    : JSON.stringify([id, ref]);
}

export interface BoardInstruction {
  text: string;
  agentRef: string;
  goalId?: string;
  propose?: boolean;
  planCommandId?: string;
  confirmedDraftRevision?: number;
  offer?: ChatGoalOffer;
  adviserReply?: string;
  consumeDraft?: () => void;
}

export function AgentBoardView({
  projects,
  projectOptions,
  creator,
  creatorLocation,
  creatorConnection,
  readRouteThreshold,
  creation,
  loggedOut = [], reconnect, reconnecting,
  projectErrors = [],
  multi = false,
  connecting = false,
  active,
  selected,
  onSelect,
  onExit,
  onGoalPreview,
  onWorkbench: navigateWorkbench,
  trash,
  refreshDirectory,
  recheckAgents,
  routeNotice,
  examples,
  examplesOnly = false,
  examplesAction,
  mountedProjects,
}: {
  projects: BoardProject[];
  projectOptions: { id: string; label: string; revision?: number }[];
  trash?: TrashControls;
  refreshDirectory?: () => void;
  recheckAgents?: (id: string, signal: AbortSignal) => Promise<void>;
  routeNotice?: string;
  examples?: ReactNode;
  examplesOnly?: boolean;
  examplesAction?: ReactNode;
  mountedProjects?: boolean;
  creator?: WebProjectInfo;
  creatorLocation?: WebProjectLocation;
  creatorConnection?: CreatorConnection;
  readRouteThreshold?: (signal: AbortSignal) => Promise<number>;
  creation?: ReturnType<typeof useProjectCreation>;
  loggedOut?: string[];
  reconnect?: (id: string) => void;
  reconnecting?: string;
  projectErrors?: string[];
  multi?: boolean;
  connecting?: boolean;
  active: boolean;
  selected: BoardSelection | null;
  onSelect: (selection: BoardSelection | null) => void;
  onExit?: () => void;
  onGoalPreview?: (projectId: string, instruction: BoardInstruction) => void;
  onWorkbench: (projectId: string, goalId: string | null, taskId?: string, questionId?: string) => void;
}) {
  const discussionTrigger = useRef<HTMLElement | null>(null);
  const [discussion, setDiscussion] = useState<{ project: string; text: string } | null>(null);
  const startDiscussion = (project: string, text: string) => {
    discussionTrigger.current = document.activeElement instanceof HTMLElement ? document.activeElement : null;
    setDiscussion({ project, text });
    setSavedGoal('');
  };
  const closeDiscussion = () => {
    setDiscussion(null);
    requestAnimationFrame(() => discussionTrigger.current?.focus({ preventScroll: true }));
  };
  const discussionProject = projects.find(item => item.id === discussion?.project);
  const newThread = useRef<{ source: string; id: string } | null>(null);
  const [moreOpen, setMoreOpen] = useState(false);
  const moreButton = useRef<HTMLButtonElement>(null);
  const [scopeOpen, setScopeOpen] = useState(false);
  const [pickingGoal, setPickingGoal] = useState(false);
  const [titlesOnly, setTitlesOnly] = useState(false);
  const [query, setQuery] = useState('');
  const [kindFilter, setKindFilter] = useState<KindFilter>('all');
  const [laneFilter, setLaneFilter] = useState<LaneFilter>('all');
  const [runLane, setRunLane] = useState<LaneFilter>('all');
  const goalRouting = useGoalRouting();
  const freezeInFlight = useRef(false);
  const boardScope = multi ? 'projects' : 'single';
  const [projectSelection, setProjectId] = useBoardField<string | null>(boardScope + ':project', null);
  const [noGoalProject, setNoGoalProject] = useBoardField<string | null>(boardScope + ':no-goal', null);
  const [boundGoal, setBoundGoal] = useBoardField<GoalBinding | null>(boardScope + ':goal', null);
  const [draftConfirmations, setDraftConfirmations] = useBoardField<Record<string, GoalDraftConfirmation>>(boardScope + ':planning-confirmation', {});
  const [draftPlanBusy, setDraftPlanBusy] = useState(false);
  const [draftPlanError, setDraftPlanError] = useState('');
  const [sendError, setSendError] = useState('');
  const sendArmInFlight = useRef(false);
  const [sendRecovery, setSendRecovery] = useState<{ key: string; send: WebProjectDraftSendOut } | null>(null);
  const [sendStatusBusy, setSendStatusBusy] = useState(false);
  const [sendStatusRefresh, setSendStatusRefresh] = useState(0);
  const sendStatusSeqRef = useRef(0);
  const restoredPendingSendRef = useRef<{ commandId: string; editVersion: number; text: string; scopeKey: string; routeWindowId: string } | null>(null);
  const draftPlanRequest = useRef<AbortController | null>(null);
  const [answerText, setAnswerText] = useState('');
  useEffect(() => {
    try { sessionStorage.removeItem('teda.board.input:' + boardScope + ':clarification'); } catch { /* 存储不可用时无需迁移。 */ }
  }, [boardScope]);
  const goalTrigger = useRef<HTMLButtonElement>(null);
  const runsTrigger = useRef<HTMLButtonElement>(null);
  const terminalTrigger = useRef<HTMLButtonElement>(null);
  const conversationTrigger = useRef<HTMLElement>(null);
  const workbenchTrigger = useRef<HTMLElement>(null);
  const focusAfterBack = useRef<HTMLElement>(null);
  const goalDetailRef = useRef<HTMLDivElement>(null);
  const runsPageRef = useRef<HTMLDivElement>(null);
  const projectGone = Boolean(trash && projectSelection && projectSelection !== creator?.id &&
    projectSelection !== AUTOMATIC_PROJECT && !projectOptions.some(item => item.id === projectSelection));
  const bindingGone = Boolean(trash && boundGoal && (
    !projectOptions.some(item => item.id === boundGoal.projectId) ||
    trash.goals(boundGoal.projectId).some(entry => entry.id === boundGoal.goalId)));
  const pendingRoute = goalRouting.pending;
  const routeGone = Boolean(trash && pendingRoute && (
    !projectOptions.some(item => item.id === pendingRoute.projectId) ||
    trash.goals(pendingRoute.projectId).some(entry => entry.id === pendingRoute.explicit?.goalId)));
  const releaseFrozenPending = () => {
    const pending = goalRouting.pending;
    if (!pending) return;
    const board = projects.find(item => item.id === pending.projectId);
    const workspaceId = board?.caps?.workspace?.workspace_id;
    if (!board || !workspaceId || board.session.instance_id !== pending.instance ||
        !board.caps?.chat.agents.some(agent => agent.ref === pending.agentRef && agent.available)) return;
    void board.client.projectDraft(board.session, workspaceId, {
      entry: 'board_pending', op: 'release', tab_locator: getRouteWindowId(),
      advisor_id: pending.agentRef, goal_id: '', goal_revision: 0, command_id: pending.commandId,
    }).catch(() => {});
  };
  useEffect(() => {
    if (projectGone && !bindingGone) {
      setProjectId(null);
      setNoGoalProject(null);
    }
    if (routeGone) {
      releaseFrozenPending();
      goalRouting.cancel();
      setAnswerText('');
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [projectGone, bindingGone, routeGone, goalRouting.cancel, setProjectId, setNoGoalProject, setBoundGoal, setAnswerText]);
  const projectId = (projectGone && !bindingGone ? null : projectSelection) ?? (creator ? AUTOMATIC_PROJECT : '');
  const disconnected = loggedOut.includes(projectId);
  const automaticProject = Boolean(creator && projectId === AUTOMATIC_PROJECT);
  const creatingProject = Boolean(creator && projectId === creator.id);
  const usingCreator = automaticProject || creatingProject;
  const previousRecipient = useRef<{ project: string; goal: GoalBinding | null; consult: string | null } | null>(null);
  const [projectName, setProjectName] = useState('');
  const [confirmLocation, setConfirmLocation] = useState(false);
  const [routeState, setRouteState] = useState<RouteState | null>(null);
  const [routingSettings, setRoutingSettings] = useState<{ threshold?: number; error?: string } | null>(null);
  const thresholdRequest = useRef<AbortController | null>(null);
  const routeThreshold = creator?.route_threshold;
  const canConfigureRouting = automaticProject && Boolean(creatorConnection && readRouteThreshold) &&
    typeof routeThreshold === 'number' && Number.isInteger(routeThreshold) && routeThreshold >= 0 && routeThreshold <= 100;
  const closeRoutingSettings = useCallback(() => {
    thresholdRequest.current?.abort();
    thresholdRequest.current = null;
    setRoutingSettings(null);
  }, []);
  useEffect(() => {
    if (!canConfigureRouting || !active) closeRoutingSettings();
  }, [canConfigureRouting, active, closeRoutingSettings]);
  useEffect(() => () => thresholdRequest.current?.abort(), []);
  const [lastRoute, rememberRoute] = useState('');
  const routeRequest = useRef<AbortController | null>(null);
  const routeResult = useRef<(advice?: WebProjectRouteAdvice) => void>(undefined);
  const routeCommands = useRef(new WeakMap<{ text: string }, string>());
  const locationRoute = useRef<{ draft: { text: string }; route: WebProjectRouteExecution }>(undefined);
  const routedDraft = useRef<{ text: string }>(undefined);
  const cancelRouting = useCallback(() => {
    routeRequest.current?.abort();
    routeRequest.current = null;
    setRouteState(null);
  }, []);
  const projectNameHint = useId();
  const [creationGeneration, setCreationGeneration] = useState(0);
  const [creationChoice, setCreationChoice] = useState<{ commandId: string; draftId: string; busy: boolean } | null>(null);
  const [dismissedCreations, setDismissedCreations] = useState<string[]>([]);
  const freshCreationRef = useRef<string | null>(null);
  const freshNextRef = useRef(false);
  const [agentByProject, setAgentByProject] = useBoardField<Record<string, string>>(boardScope + ':agent', {});
  const [threadByTarget, setThreadByTarget] = useState<Record<string, string>>({});
  // 正文只留在页面内存或宿主短期内存，不再写入浏览器持久存储。
  const [draftByTarget, setDraftByTarget] = useState<Record<string, { text: string; id?: string }>>({});
  const logoutKey = JSON.stringify(loggedOut);
  useLayoutEffect(() => {
    if (!loggedOut.length) return;
    const retain = <T,>(entries: Record<string, T>) => Object.fromEntries(Object.entries(entries)
      .filter(([key]) => !loggedOut.some(id => key.startsWith('[' + JSON.stringify(id) + ','))));
    setDraftByTarget(retain);
    setThreadByTarget(retain);
    setDraftConfirmations(retain);
    if (boundGoal && loggedOut.includes(boundGoal.projectId)) setBoundGoal(null);
    if (noGoalProject && loggedOut.includes(noGoalProject)) setNoGoalProject(null);
    if (discussion && loggedOut.includes(discussion.project)) setDiscussion(null);
    if (goalRouting.pending && loggedOut.includes(goalRouting.pending.projectId)) {
      goalRouting.cancel();
      setAnswerText('');
    }
    if (disconnected) {
      setPickingGoal(false);
      setSendError('');
      setSendRecovery(null);
    }
  }, [logoutKey]);
  const creatorBindingKey = creatorConnection ? [creatorConnection.session.instance_id, creatorConnection.session.csrf, creator?.workspace_id].join(':') : '';
  useEffect(() => {
    setDraftByTarget({});
    setProjectName('');
  }, [creatorBindingKey]);
  // 清理旧版总看板正文与含授权引用的待路由记录，不触碰其他模块字段。
  useEffect(() => {
    try {
      sessionStorage.removeItem('teda.board.input:projects:draft');
      sessionStorage.removeItem('teda.board.input:single:draft');
      const legacy = sessionStorage.getItem('teda.board.goal-submission');
      if (legacy) {
        const parsed = JSON.parse(legacy) as Record<string, unknown> | null;
        if (parsed && typeof parsed === 'object' && ('text' in parsed || 'projectRouteRef' in parsed)) {
          sessionStorage.removeItem('teda.board.goal-submission');
        }
      }
    } catch { /* 存储不可用时无需迁移。 */ }
  }, []);
  const creating = useRef(new Set<string>());
  const boardRef = useRef<HTMLDivElement>(null);
  const searchRef = useRef<HTMLInputElement>(null);
  const inputRef = useRef<HTMLTextAreaElement>(null);
  const composerFocus = useRef(false);

  const revealMobileComposer = useCallback(() => {
    const input = inputRef.current;
    if (!input || document.activeElement !== input || window.innerWidth > 760) return;
    // 软键盘弹出后浏览器只保证光标可见，发送按钮在输入框下一行。
    input.closest('.agt-composer')?.scrollIntoView({ block: 'center', inline: 'nearest' });
  }, []);

  useEffect(() => {
    if (!active) return;
    const viewport = window.visualViewport ?? window;
    viewport.addEventListener('resize', revealMobileComposer);
    return () => viewport.removeEventListener('resize', revealMobileComposer);
  }, [active, revealMobileComposer]);

  const cards = projects.flatMap(project =>
    project.cards.map(card => ({ key: JSON.stringify([project.id, card.id]), project, card })),
  );
  if (multi) cards.sort((a, b) => b.card.updated.localeCompare(a.card.updated));

  const terminal = selected
    ? cards.find(item => item.project.id === selected.projectId && item.card.id === selected.cardId &&
      (!item.project.activityEnabled || !item.project.activity.error && selected.activityInstance === item.project.session.instance_id &&
        selected.activityWorkspace === item.project.caps?.workspace?.workspace_id))
    : undefined;
  useEffect(() => {
    const awaiting = newThread.current;
    if (!awaiting) return;
    if (!selected || !terminal || terminal.key !== awaiting.source) {
      newThread.current = null;
      return;
    }
    const created = terminal.project.cards.find(item => item.thread?.id === awaiting.id);
    if (!created) return;
    newThread.current = null;
    onSelect({ ...selected, cardId: created.id });
  }, [selected, terminal, onSelect]);
  const goalChat = selected?.goalConversation;
  const conversationDrafts = useRef(new WeakMap<TedaWebClient, Map<string, GoalConversationDraft>>());
  const getDrafts = (client: TedaWebClient) => {
    const existing = conversationDrafts.current.get(client);
    if (existing) return existing;
    const next = new Map<string, GoalConversationDraft>();
    conversationDrafts.current.set(client, next);
    return next;
  };
  const goalChatProject = active && goalChat ? projects.find(item => item.id === selected.projectId) : undefined;
  const goalChatTarget = goalChat && goalChatProject?.session.instance_id === goalChat.instanceId &&
    goalChatProject.caps?.workspace?.workspace_id === goalChat.workspaceId
    ? availableConversation(goalChatProject, goalChat.goalId, goalChat.agentRef) : undefined;
  const grouped = projects.some(item => item.activityEnabled);
  const readProject = selected?.activityGoalId
    ? projects.find(item => item.id === selected.projectId && item.activityEnabled) : undefined;
  const readAccess = readProject && selected && selected.activityInstance === readProject.session.instance_id &&
    selected.activityWorkspace === readProject.caps?.workspace?.workspace_id && !readProject.activity.error;
  const readGoal: (ActivityGoal & { restored?: boolean }) | undefined = readAccess && selected?.activityGoalId
    ? readProject.activity.goals.find(item => item.goal_id === selected.activityGoalId) ??
      (selected.activityRevision ? {
        goal_id: selected.activityGoalId, revision: selected.activityRevision, spec_revision: 0,
        title: '', status: '', status_label: '', lane: 'need' as const, restored: true,
      } : undefined)
    : undefined;
  const goalReading = Boolean(selected?.activityGoalId);
  const runsProject = selected?.projectRuns ? projects.find(item => item.id === selected.projectId && item.activityEnabled &&
    item.session.instance_id === selected.activityInstance && item.caps?.workspace?.workspace_id === selected.activityWorkspace) : undefined;
  // 本机后台重启后同一授权 workspace 的 instance_id 会更新；核对 workspace_id 一致后自动续绑，避免刷新后永远卡在“项目会话已变化”
  useEffect(() => {
    if (!selected || (!selected.projectRuns && !selected.activityGoalId)) return;
    const liveProject = projects.find(
      item =>
        item.id === selected.projectId &&
        item.activityEnabled &&
        item.caps?.workspace?.workspace_id &&
        item.caps.workspace.workspace_id === selected.activityWorkspace,
    );
    if (liveProject && liveProject.session.instance_id !== selected.activityInstance) {
      onSelect({ ...selected, activityInstance: liveProject.session.instance_id });
    }
  }, [onSelect, projects, selected]);
  useEffect(() => {
    if (selected && readGoal && !readGoal.restored && selected.activityRevision !== readGoal.revision) {
      onSelect({ ...selected, activityRevision: readGoal.revision });
    }
    if (readProject?.activity.positionInvalidated && selected?.activityGoalId && selected.activityRevision) {
      clearGoalPosition(goalReadingKey(readProject, selected.activityGoalId, selected.activityRevision));
    }
  }, [onSelect, readGoal, readProject, selected]);
  const draftScope = readProject && selected?.activityGoalId ? JSON.stringify([
    readProject.id, readProject.session.instance_id, readProject.caps?.workspace?.workspace_id,
    readProject.session.expires_at, selected.activityGoalId,
  ]) : '';
  const draftConfirmation = draftConfirmations[draftScope];
  const obsoleteDraftConfirmations = Object.keys(draftConfirmations).filter(key => {
    if (!trash) return false;
    const id = projectOptions.find(item => key.startsWith('[' + JSON.stringify(item.id) + ','))?.id;
    return id === undefined || trash.goals(id).some(entry => entry.id === draftConfirmations[key].goalId);
  });
  useEffect(() => {
    if (obsoleteDraftConfirmations.length) {
      setDraftConfirmations(previous => Object.fromEntries(Object.entries(previous)
        .filter(([key]) => !obsoleteDraftConfirmations.includes(key))));
    }
  }, [obsoleteDraftConfirmations, setDraftConfirmations]);
  const terminalOpen = Boolean(terminal || goalChat);
  const page = goalChat ? 'conversation' : terminal ? 'terminal' : goalReading ? 'goal' : selected?.projectRuns ? 'runs' : 'overview';
  const previousPage = useRef<string>(undefined);
  const locationPrompt = usingCreator && confirmLocation ? creatorLocation : null;
  const reviewingRoute = automaticProject && routeState;
  const loading = connecting || projects.some(project => project.runs.loading);
  const project = projects.find(item => item.id === projectId);
  const projectLabel = automaticProject ? '自动选择' : creatingProject ? '新建项目'
    : projectOptions.find(item => item.id === projectId)?.label ?? '';
  const creationProject = usingCreator && creator && creatorConnection ? { ...creatorConnection, id: creator.id, label: projectLabel } : null;
  const composerProject = creationProject ?? project;
  const routedProject = advertisesBoardFunction(project?.caps, 'ui.goals.route');
  const canRouteGoal = hasBoardFunction(project?.caps, 'ui.goals.route');
  const noGoal = routedProject && noGoalProject === projectId;
  const explicitGoal = !disconnected && boundGoal?.projectId === projectId ? boundGoal : null;
  const differentRecipient = Boolean(explicitGoal && selected?.activityGoalId && (
    selected.projectId !== explicitGoal.projectId || selected.activityGoalId !== explicitGoal.goalId));
  const readingName = readProject && readGoal && !readGoal.restored ? displayGoalTitle(readProject.label, readGoal) : '';
  const recipientTitle = shortName(explicitGoal?.title ?? '');
  const needsIdentifier = explicitGoal && (differentRecipient && shortName(readingName) === recipientTitle ||
    project?.activity.goals.some(item => item.goal_id !== explicitGoal.goalId && shortName(displayGoalTitle(projectLabel, item)) === recipientTitle));
  const recipientName = needsIdentifier ? `${recipientTitle} · ${explicitGoal.goalId.slice(-6)}` : recipientTitle;
  const viewedName = shortName(readingName);
  const mobileScope = goalReading || Boolean(project && routedProject);
  const [savedGoal, setSavedGoal] = useState('');
  const boundGoalSummary = project?.activity.goals.find(item => item.goal_id === explicitGoal?.goalId);
  const boundCurrent = !bindingGone && project && !project.activity.error && !project.activity.checking && explicitGoal && explicitGoal.instance === project.session.instance_id &&
    explicitGoal.workspace === project.caps?.workspace?.workspace_id && boundGoalSummary?.revision === explicitGoal.revision;
  const agents = composerProject?.caps?.chat.agents ?? [];
  const availableAgents = agents.filter(agent => agent.available);
  const [draftOptIn, setDraftOptIn] = useState('');
  const noAgents = Boolean(multi && composerProject?.caps && !availableAgents.length);
  const targetAgent = (id: string, chat: ChatCapabilities | undefined, automaticFallback = ''): string => {
    if (Object.hasOwn(agentByProject, id)) return agentByProject[id];
    const selection = resolveL3ChatSelection(chat);
    if (selection.mode !== 'default') return selection.agentRef;
    if (automaticFallback) return automaticFallback;
    const available = chat?.agents.filter(agent => agent.available) ?? [];
    return (!multi || id === AUTOMATIC_PROJECT || id === creator?.id || available.length === 1) ? available[0]?.ref ?? '' : '';
  };
  const agentRef = noAgents ? '' : targetAgent(projectId, composerProject?.caps?.chat);
  const firstReady = useRef(false);
  useEffect(() => {
    if (firstReady.current || !active || !automaticProject || !agentRef || projectOptions.length || terminalOpen || goalReading) return;
    firstReady.current = true;
    if (document.activeElement === document.body) inputRef.current?.focus({ preventScroll: true });
  }, [active, agentRef, automaticProject, projectOptions.length, terminalOpen, goalReading]);
  const draftPlanAgent = readProject ? draftConfirmation?.agentRef || targetAgent(readProject.id, readProject.caps?.chat) : '';
  const canConfirmDraft = Boolean(onGoalPreview && readProject && !readProject.caps?.workspace?.read_only &&
    ['ui.board.apply', 'ui.chat.send', 'ui.goals.preview'].every(name => hasBoardFunction(readProject.caps, name)) &&
    readProject.caps?.chat.agents.some(agent => agent.available && agent.ref === draftPlanAgent) &&
    (readGoal?.status === 'draft' || draftConfirmation));
  const selectionError = disconnected || agentRef ? '' : resolveL3ChatSelection(composerProject?.caps?.chat).error;
  const targetFor = (ref: string) => composerTarget(projectId, ref, project, explicitGoal?.goalId, noGoal);
  const target = targetFor(agentRef);
  const threadId = threadByTarget[target] ?? '';
  const threads = project?.cards.filter(card => card.thread?.agent === agentRef &&
    (!routedProject || noGoal && !card.thread.goalId && !explicitGoal)) ?? [];
  const threadCard = threads.find(card => card.thread?.id === threadId);
  const thread = threadCard?.thread;
  const canSend = hasBoardFunction(project?.caps, 'ui.chat.send') &&
    availableAgents.some(agent => agent.ref === agentRef);
  const canWriteProjectDraft = Boolean(multi && !agentRef && composerProject &&
    (usingCreator || hasBoardFunction(composerProject.caps, 'ui.chat.send')));
  const stage = thread?.chat?.stage;
  const running = stage === 'starting' || stage === 'responding' || stage === 'cancelling';
  const needsAttention = Boolean(thread?.quote || thread?.uncertain || thread?.error);
  const frozen = Boolean(thread?.quote || thread?.uncertain);
  const composerVisible = multi && active && !terminalOpen && !goalChat && !selected?.activityGoalId && !selected?.projectRuns;
  const automaticCreatorDraft = Boolean(automaticProject && creator && creatorConnection &&
    creatorConnection.caps?.instance_id === creatorConnection.session.instance_id &&
    creator.workspace_id === creatorConnection.caps?.workspace?.workspace_id);
  const hostPermission = Boolean(multi && (
    automaticProject ? automaticCreatorDraft : composerProject && hasBoardFunction(composerProject.caps, 'ui.chat.send')) &&
    (canWriteProjectDraft || availableAgents.some(agent => agent.ref === agentRef)));
  const hostTargetClient = automaticProject ? creatorConnection?.client : project?.client;
  const hostTargetSession = automaticProject ? creatorConnection?.session : project?.session;
  const hostSessionMeta = hostTargetClient?.getSessionMeta();
  const hostSessionCurrent = Boolean(hostTargetSession && hostSessionMeta &&
    hostSessionMeta.csrf === hostTargetSession.csrf && hostSessionMeta.instance_id === hostTargetSession.instance_id &&
    Date.parse(hostTargetSession.expires_at) > Date.now());
  let hostScope: import('./useBoardDraft').BoardDraftScope | null = null;
  if (hostPermission && hostSessionCurrent && !thread) {
    if (automaticProject) {
      if (creator && creatorConnection && automaticCreatorDraft) {
        hostScope = {
          client: creatorConnection.client, session: creatorConnection.session, workspaceId: creator.workspace_id,
          entry: 'board', advisorId: agentRef, goalId: '', goalRevision: 0,
        };
      }
    } else if (project && explicitGoal && boundCurrent && !project.activity.checking &&
        explicitGoal.projectId === project.id && explicitGoal.instance === project.session.instance_id &&
        explicitGoal.workspace === project.caps?.workspace?.workspace_id &&
        boundGoalSummary?.revision === explicitGoal.revision &&
        project.caps?.instance_id === project.session.instance_id) {
      hostScope = {
        client: project.client, session: project.session, workspaceId: explicitGoal.workspace,
        entry: 'board', advisorId: agentRef, goalId: explicitGoal.goalId, goalRevision: explicitGoal.revision,
      };
    } else if (project && routedProject && !explicitGoal && !usingCreator &&
        project.caps?.instance_id === project.session.instance_id && project.caps?.workspace?.workspace_id &&
        project.session.instance_id === hostTargetSession?.instance_id) {
      hostScope = {
        client: project.client, session: project.session, workspaceId: project.caps.workspace.workspace_id,
        entry: noGoal ? 'board_no_goal' : 'board_pending',
        advisorId: agentRef, goalId: '', goalRevision: 0,
      };
    }
  }
  const hostDraft = useBoardDraft(hostScope, Boolean(hostScope));
  const hostDraftActive = Boolean(hostScope);
  const hostDraftRouted = hostScope?.entry === 'board_no_goal' || hostScope?.entry === 'board_pending';
  const hostDraftFailed = hostDraftRouted && ['error', 'denied', 'changed'].includes(hostDraft.state.phase);
  const hostDraftUsable = hostDraftActive && !hostDraftFailed;
  const hostDraftScopeKeyRef = useRef('');
  hostDraftScopeKeyRef.current = hostDraft.scopeKey;
  const recoveryTarget = (() => {
    if (!hostScope || !project || !agentRef || usingCreator || automaticProject) return null;
    if (hostScope.entry === 'board') {
      return hostScope.goalId && hostScope.goalRevision > 0
        ? { goalId: hostScope.goalId, goalRevision: hostScope.goalRevision } : null;
    }
    if (hostScope.entry === 'board_pending' && readProject && readGoal && !readGoal.restored && selected &&
        readProject.id === project.id && readProject.session.instance_id === project.session.instance_id &&
        readProject.caps?.workspace?.workspace_id === hostScope.workspaceId &&
        selected.projectId === project.id && selected.activityGoalId === readGoal.goal_id &&
        selected.activityInstance === project.session.instance_id &&
        selected.activityWorkspace === hostScope.workspaceId &&
        selected.activityRevision === readGoal.revision && readGoal.revision > 0) {
      return { goalId: readGoal.goal_id, goalRevision: readGoal.revision };
    }
    return null;
  })();
  const recoveryTargetId = recoveryTarget?.goalId ?? '';
  const recoveryTargetRevision = recoveryTarget?.goalRevision ?? 0;
  const sendRecoveryKey = hostDraftUsable && hostScope && project && agentRef && !usingCreator && !automaticProject &&
    hostScope.entry !== 'board_no_goal' && recoveryTarget
    ? JSON.stringify([project.id, project.session.instance_id, hostScope.workspaceId, hostScope.entry,
      getRouteWindowId(), agentRef, recoveryTarget.goalId, recoveryTarget.goalRevision,
      project.session.csrf, project.session.expires_at])
    : '';
  const sendRecoveryKeyRef = useRef(sendRecoveryKey);
  sendRecoveryKeyRef.current = sendRecoveryKey;
  const degradeSendRecovery = useCallback((key: string, fallback?: WebProjectDraftSendOut) => {
    setSendRecovery(previous => {
      const base = previous?.key === key ? previous.send : fallback;
      if (!base) return previous;
      return { key, send: { ...base, state: 'unknown', retryable: false } };
    });
  }, []);
  const querySendStatus = useCallback((key: string, send?: WebProjectDraftSendOut) => {
    const scope = hostScope;
    const currentProject = project;
    if (!key || !scope || !currentProject || !agentRef) return;
    const seq = ++sendStatusSeqRef.current;
    const body: {
      entry: typeof scope.entry; op: 'send_status'; tab_locator: string; advisor_id: string; goal_id: string;
      goal_revision: number; command_id?: string; target_goal_id?: string; target_goal_revision?: number;
    } = {
      entry: scope.entry, op: 'send_status', tab_locator: getRouteWindowId(),
      advisor_id: scope.advisorId, goal_id: scope.goalId, goal_revision: scope.goalRevision,
    };
    if (recoveryTargetId) {
      body.target_goal_id = recoveryTargetId;
      body.target_goal_revision = recoveryTargetRevision;
    }
    if (send?.command_id) body.command_id = send.command_id;
    setSendStatusBusy(true);
    void (async () => {
      try {
        const out = await currentProject.client.projectDraft(currentProject.session, scope.workspaceId, body);
        if (seq !== sendStatusSeqRef.current || sendRecoveryKeyRef.current !== key) return;
        if (out.send && recoveryTargetId &&
            (out.send.goal_id !== recoveryTargetId || (out.send.goal_revision ?? 0) !== recoveryTargetRevision)) {
          degradeSendRecovery(key, send);
          return;
        }
        if (out.send) setSendRecovery({ key, send: out.send });
        else setSendRecovery(null);
      } catch {
        if (seq !== sendStatusSeqRef.current || sendRecoveryKeyRef.current !== key) return;
        // 读回失败不能推断未发送；保留 unknown 只读并移除已失时效的重试入口。
        degradeSendRecovery(key, send);
      } finally {
        if (seq === sendStatusSeqRef.current) setSendStatusBusy(false);
      }
    })();
  }, [agentRef, degradeSendRecovery, hostScope, project, recoveryTargetId, recoveryTargetRevision]);
  useEffect(() => {
    sendStatusSeqRef.current += 1;
    const seq = sendStatusSeqRef.current;
    if (!sendRecoveryKey || !hostDraftUsable || !hostScope || !project || !agentRef || !recoveryTargetId) {
      setSendRecovery(null);
      setSendStatusBusy(false);
      return;
    }
    const key = sendRecoveryKey;
    const scope = hostScope;
    const currentProject = project;
    const body: {
      entry: typeof scope.entry; op: 'send_status'; tab_locator: string; advisor_id: string; goal_id: string;
      goal_revision: number; target_goal_id: string; target_goal_revision: number;
    } = {
      entry: scope.entry, op: 'send_status', tab_locator: getRouteWindowId(),
      advisor_id: scope.advisorId, goal_id: scope.goalId, goal_revision: scope.goalRevision,
      target_goal_id: recoveryTargetId, target_goal_revision: recoveryTargetRevision,
    };
    setSendStatusBusy(true);
    void (async () => {
      try {
        const out = await currentProject.client.projectDraft(currentProject.session, scope.workspaceId, body);
        if (seq !== sendStatusSeqRef.current || sendRecoveryKeyRef.current !== key) return;
        if (out.send && (out.send.goal_id !== recoveryTargetId || (out.send.goal_revision ?? 0) !== recoveryTargetRevision)) {
          degradeSendRecovery(key);
          return;
        }
        if (out.send) setSendRecovery({ key, send: out.send });
        else setSendRecovery(null);
      } catch {
        if (seq !== sendStatusSeqRef.current || sendRecoveryKeyRef.current !== key) return;
        // 刷新只做一次只读状态查询；失败不推断未发送，也不触发任何重发。
        degradeSendRecovery(key);
      } finally {
        if (seq === sendStatusSeqRef.current) setSendStatusBusy(false);
      }
    })();
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [sendRecoveryKey, sendStatusRefresh, hostDraftUsable, recoveryTargetId, recoveryTargetRevision]);
  useEffect(() => () => { sendStatusSeqRef.current += 1; }, []);
  const retryFrozenSend = (send: WebProjectDraftSendOut) => {
    const scope = hostScope;
    const currentProject = project;
    const key = sendRecovery?.key ?? '';
    if (!scope || !currentProject || !key || !send.command_id ||
        send.state !== 'retryable' || !send.retryable || sendRecoveryKeyRef.current !== key || !recoveryTargetId) return;
    setSendStatusBusy(true);
    setSendError('');
    const body = {
      entry: scope.entry, tab_locator: getRouteWindowId(), advisor_id: scope.advisorId,
      goal_id: scope.goalId, goal_revision: scope.goalRevision, command_id: send.command_id,
      target_goal_id: recoveryTargetId, target_goal_revision: recoveryTargetRevision,
    };
    void (async () => {
      try {
        const result = await currentProject.client.retryProjectDraftSend(currentProject.session, scope.workspaceId, body);
        if (sendRecoveryKeyRef.current !== key) return;
        if (result.budget?.needs_confirmation) {
          setSendError('原命令需要费用确认，当前未派发；不会自动批准或改发新命令。');
        }
      } catch (error) {
        if (sendRecoveryKeyRef.current !== key) return;
        setSendError(error instanceof WebAPIError ? error.message : '重试同一命令未确认，请查看发送状态。');
      }
      if (sendRecoveryKeyRef.current !== key) return;
      querySendStatus(key, send);
    })();
  };
  const restoreOwnerKeyRef = useRef('');
  const pendingRestoreRef = useRef<{ key: string; controller: AbortController } | null>(null);
  const hostDraftObject = useRef<{ key: string; text: string; id?: string } | undefined>(undefined);
  if (hostDraftActive && hostDraft.scopeKey) {
    if (!hostDraftObject.current || hostDraftObject.current.key !== hostDraft.scopeKey) {
      hostDraftObject.current = { key: hostDraft.scopeKey, text: hostDraft.text, id: nextCommandId('board-draft') };
    } else if (hostDraftObject.current.text !== hostDraft.text) {
      hostDraftObject.current = { ...hostDraftObject.current, text: hostDraft.text };
    }
  } else if (!hostDraftActive) {
    hostDraftObject.current = undefined;
  }
  const pendingDraft = hostDraftUsable
    ? (hostDraftObject.current?.key === hostDraft.scopeKey ? hostDraftObject.current : undefined)
    : draftByTarget[target];
  useEffect(() => {
    if (!hostDraftUsable) return;
    setDraftByTarget(previous => {
      if (!previous[target]) return previous;
      const next = { ...previous };
      delete next[target];
      return next;
    });
  }, [hostDraftUsable, target]);
  const draft = disconnected ? '' : thread?.draft ?? pendingDraft?.text ?? '';
  const offlineLocked = noAgents && !draft && draftOptIn !== target;
  const draftUnverifiedMessage = composerVisible && !hostDraftActive && !thread && !goalRouting.pending
    ? !agentRef ? '未核定：Agent 尚未就绪，草稿仅在本页。'
      : explicitGoal && project?.activity.checking ? '未核定：正在核对目标版本，草稿仅在本页。'
        : explicitGoal && !boundCurrent ? '未核定：目标版本或工程会话尚未核对，草稿仅在本页。'
          : automaticProject && !creatorConnection ? '未核定：创建连接尚未就绪，草稿仅在本页。'
            : automaticProject && !automaticCreatorDraft ? '未核定：创建连接同实例同工作区尚未核对，草稿仅在本页。'
              : !hostPermission ? '未核定：当前入口未开放发送与草稿权限，草稿仅在本页。'
              : !hostSessionCurrent ? '未核定：当前会话或后台实例尚未核对，草稿仅在本页。'
                : '未核定：当前发送模式仅在本页保留草稿。'
    : '';
  const draftStatusText = disconnected ? '此项目会话已注销，发送已停用。可在项目行重新连接。' : noAgents && hostDraftActive && hostDraft.state.phase === 'saved' && !hostDraft.restored
    ? '草稿已暂存在本机，可在此页刷新后继续。'
    : hostDraftActive ? hostDraft.state.message
    : creatingProject ? '新项目草稿仅在本页，刷新前请先复制。'
    : canWriteProjectDraft ? '草稿仅在本页，重新加载前请先复制。' : draftUnverifiedMessage;
  const draftStatusAlert = hostDraftActive && ['error', 'denied', 'changed'].includes(hostDraft.state.phase);

  const restoreMode = hostScope?.entry === 'board_pending' || hostScope?.entry === 'board_no_goal';
  const restoreOwnerKey = hostDraftActive && project && agentRef && !usingCreator &&
    project.caps?.workspace?.workspace_id && !thread
    ? JSON.stringify([project.id, project.session.instance_id, project.caps?.workspace?.workspace_id, agentRef,
      getRouteWindowId(), project.session.expires_at, project.session.csrf])
    : '';
  const restoreKey = restoreMode && restoreOwnerKey ? restoreOwnerKey : '';
  restoreOwnerKeyRef.current = restoreOwnerKey;
  useEffect(() => {
    if (!restoreKey) {
      pendingRestoreRef.current?.controller.abort();
      pendingRestoreRef.current = null;
      restoredPendingSendRef.current = null;
      return;
    }
    const activeRestore = pendingRestoreRef.current;
    if (activeRestore?.key === restoreKey) return;
    activeRestore?.controller.abort();
    const controller = new AbortController();
    pendingRestoreRef.current = { key: restoreKey, controller };
    if (!project || !agentRef || goalRouting.pending || thread || usingCreator || !hostScope) return;
    const workspaceId = project.caps?.workspace?.workspace_id;
    if (!workspaceId) return;
    void (async () => {
      try {
        const out = await project.client.projectDraft(project.session, workspaceId, {
          entry: 'board_pending', op: 'restore', tab_locator: getRouteWindowId(),
          advisor_id: agentRef, goal_id: '', goal_revision: 0,
        }, controller.signal);
        if (controller.signal.aborted || pendingRestoreRef.current?.controller !== controller) return;
        if (!out.has_draft || !out.text || !out.command_id || !out.route_window_id || !out.question) return;
        if (out.route_window_id !== getRouteWindowId() || restoreOwnerKeyRef.current !== restoreKey) return;
        const text = out.text, commandId = out.command_id, editVersion = out.edit_version;
        let consumed = false;
        const consumeHost = () => {
          if (consumed) return;
          consumed = true;
          void (async () => {
            try {
              const result = await project.client.projectDraft(project.session, workspaceId, {
                entry: 'board_pending', op: 'consume', tab_locator: getRouteWindowId(),
                advisor_id: agentRef, goal_id: '', goal_revision: 0,
                command_id: commandId, edit_version: editVersion,
              });
              if (result.state === 'empty' && !result.has_draft && result.edit_version === editVersion &&
                  result.text === undefined && restoreOwnerKeyRef.current === restoreKey) {
                hostDraft.applyFrozenConsumed(editVersion, text, hostDraftScopeKeyRef.current);
              }
            } catch { /* 未确认消费时保留原冻结，等待下一次原命令核对。 */ }
          })();
        };
        const restored = goalRouting.restore(project, agentRef, {
          commandId, routeWindowId: out.route_window_id, text, question: out.question,
        }, consumeHost);
        restoredPendingSendRef.current = restored ? {
          commandId, editVersion, text, scopeKey: hostDraftScopeKeyRef.current,
          routeWindowId: out.route_window_id,
        } : null;
      } catch {
        if (pendingRestoreRef.current?.controller === controller) pendingRestoreRef.current = null;
      }
    })();
    return () => {
      if (pendingRestoreRef.current?.controller === controller) {
        controller.abort();
        pendingRestoreRef.current = null;
      }
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [restoreKey]);

  const startNewInput = () => {
    rememberRoute('');
    setSendError('');
    goalRouting.clearNotice();
    creation?.dismissSuccess();
    if (reviewingRoute) cancelRouting();
    if (locationPrompt) setConfirmLocation(false);
  };

  const setBoardDraft = (text: string) => {
    startNewInput();
    if (thread && project) project.sessions.draft(thread.id, text);
    else if (hostDraftActive) {
      if (!hostDraftFailed) hostDraft.change(text);
      if (hostDraftRouted) {
        setDraftByTarget(previous => ({ ...previous, [target]: {
          text, id: previous[target]?.id ?? pendingDraft?.id ?? nextCommandId('board-draft'),
        } }));
      }
    } else {
      if (canWriteProjectDraft && text && !Object.hasOwn(agentByProject, projectId)) {
        setAgentByProject(previous => ({ ...previous, [projectId]: '' }));
      }
      setDraftByTarget(previous => ({ ...previous, [target]: { text, id: nextCommandId('board-draft') } }));
    }
  };

  const selectAgent = (ref: string) => {
    if (goalRouting.pending) return;
    cancelRouting();
    setConfirmLocation(false);
    if (!hostDraftActive && canWriteProjectDraft && pendingDraft?.text && availableAgents.some(agent => agent.ref === ref)) {
      const nextTarget = targetFor(ref);
      const existingDraft = draftByTarget[nextTarget];
      let nextThread = '';
      if (existingDraft?.text && project) {
        nextThread = project.sessions.create(ref);
        project.sessions.draft(nextThread, pendingDraft.text);
      }
      creating.current.delete(nextTarget);
      setThreadByTarget(previous => ({ ...previous, [nextTarget]: nextThread }));
      setDraftByTarget(previous => ({
        ...previous, [target]: { text: '' }, [nextTarget]: existingDraft?.text ? existingDraft : pendingDraft,
      }));
    }
    setAgentByProject(previous => ({ ...previous, [projectId]: ref }));
  };

  const voiceProject = terminalOpen ? terminal?.project ?? composerProject : composerProject;
  const voiceThread = terminal && terminalOpen ? terminal.card.thread : thread;
  const voiceAgent = voiceProject?.caps?.chat.agents.find(item =>
    item.available && item.ref === (terminalOpen ? voiceThread?.agent : agentRef),
  );
  const voiceWorkspace = voiceProject?.caps?.workspace?.workspace_id;
  const voiceSession = voiceProject?.session;
  const terminalVoiceThread = terminalOpen ? terminal?.card.thread : undefined;
  const voiceTarget: VoiceTarget | null =
    active && !goalChat && !goalRouting.pending && (terminalOpen || !reviewingRoute) && voiceProject && voiceAgent && voiceWorkspace && voiceSession &&
    voiceProject.caps?.instance_id === voiceSession.instance_id &&
    !voiceThread?.quote && !voiceThread?.uncertain && !voiceThread?.chat?.budget?.needs_confirmation &&
    voiceThread?.chat?.stage !== 'closed'
      ? {
          binding: JSON.stringify([terminalOpen ? voiceProject.id : projectId, voiceSession.instance_id, voiceAgent.ref, explicitGoal?.goalId,
            voiceThread?.id ?? '', usingCreator && !terminal ? creationGeneration : 0]),
          label: [voiceProject.label, voiceAgent.label, terminal?.card.title ?? threadCard?.title ?? '新会话'].join(' / '),
          client: voiceProject.client,
          session: voiceSession,
          workspaceId: voiceWorkspace,
          draft: voiceThread?.draft ?? draft,
          setDraft: terminal && terminalVoiceThread
            ? text => terminal.project.sessions.draft(terminalVoiceThread.id, text)
            : setBoardDraft,
        }
      : null;
  const voice = useVoiceInput(voiceTarget, active && !goalChat && (!terminalOpen || Boolean(terminalVoiceThread)));

  useLayoutEffect(() => {
    if (!active || terminalOpen) {
      setConfirmLocation(false);
      cancelRouting();
    }
  }, [active, terminalOpen, cancelRouting]);

  useEffect(() => () => routeRequest.current?.abort(), []);

  useEffect(() => {
    if (selected?.cardId && !goalChat && !terminal && !loading && !selected.activityGoalId && !selected.projectRuns) onSelect(null);
  }, [selected, goalChat, terminal, loading, onSelect]);

  useEffect(() => {
    if (!active || terminalOpen) return;
    const onKey = (event: KeyboardEvent) => {
      if (event.isComposing || !(event.ctrlKey || event.metaKey) || event.altKey || event.shiftKey) return;
      if (event.key.toLowerCase() !== 'k' || document.activeElement?.closest('dialog[open]')) return;
      event.preventDefault();
      const input = searchRef.current;
      if (!input) return;
      input.focus();
      input.select();
    };
    window.addEventListener('keydown', onKey);
    return () => window.removeEventListener('keydown', onKey);
  }, [active, terminalOpen]);

  // 显式回首页才重置视图。普通返回仍定位原卡片，草稿和执行上下文始终保留。
  const homeVisit = useContext(BrandHome)?.visit ?? 0;
  useLayoutEffect(() => {
    if (!homeVisit) return;
    setMoreOpen(false);
    setScopeOpen(false);
    setPickingGoal(false);
    setQuery('');
    setTitlesOnly(false);
    setKindFilter('all');
    setLaneFilter('all');
    setRunLane('all');
    workbenchTrigger.current = null;
    focusAfterBack.current = null;
    const frame = requestAnimationFrame(() => {
      const view = boardRef.current;
      if (!view || view.closest('[hidden]')) return;
      view.scrollTop = 0;
      view.querySelectorAll('.ag-project-list, .ag-lane-list').forEach(list => { list.scrollTop = 0; });
      view.querySelector<HTMLElement>('.ag-identity .brand-link')?.focus({ preventScroll: true });
    });
    return () => cancelAnimationFrame(frame);
  }, [homeVisit]);

  useLayoutEffect(() => {
    if (!active) {
      previousPage.current = undefined;
      return;
    }
    const changedPage = previousPage.current !== page;
    previousPage.current = page;
    if (composerFocus.current) {
      composerFocus.current = false;
      inputRef.current?.focus({ preventScroll: true });
      return;
    }
    const trigger = workbenchTrigger.current ?? focusAfterBack.current;
    workbenchTrigger.current = null;
    focusAfterBack.current = null;
    const remountedCard = trigger?.dataset.cardId && !trigger.isConnected
      ? Array.from(boardRef.current?.querySelectorAll<HTMLButtonElement>('[data-card-id]') ?? [])
          .find(card => card.dataset.cardId === trigger.dataset.cardId && !card.closest('[hidden]')) : null;
    const returnTo = remountedCard || (trigger?.isConnected && !trigger.closest('[hidden]') ? trigger : null);
    if (returnTo) {
      returnTo.focus({ preventScroll: true });
      return;
    }
    if (!changedPage) return;
    const target = page === 'goal' ? goalDetailRef.current?.querySelector('button') :
      page === 'runs' ? runsPageRef.current?.querySelector('button') : page === 'overview' && trigger ? searchRef.current : null;
    target?.focus({ preventScroll: true });
  }, [active, page]);

  useLayoutEffect(() => {
    setDraftPlanBusy(false);
    setDraftPlanError('');
    return () => {
      draftPlanRequest.current?.abort();
      draftPlanRequest.current = null;
    };
  }, [active, draftScope]);

  const confirmAndPlan = (goal: ActivityGoal) => {
    if (!readProject || !canConfirmDraft || !onGoalPreview || goalRouting.pending || draftPlanRequest.current) return;
    const intent = draftConfirmation ?? {
      commandId: nextCommandId('confirm-draft'), goalId: goal.goal_id, revision: goal.revision,
      specRevision: goal.spec_revision, agentRef: draftPlanAgent,
    };
    const controller = new AbortController();
    draftPlanRequest.current = controller;
    setDraftPlanBusy(true);
    setDraftPlanError('');
    setDraftConfirmations(previous => ({ ...previous, [draftScope]: intent }));
    void confirmDraftForPlan(readProject, intent, controller.signal).then(confirmed => {
      if (controller.signal.aborted) return;
      setDraftConfirmations(previous => {
        const next = { ...previous };
        delete next[draftScope];
        return next;
      });
      onGoalPreview(readProject.id, {
        text: confirmed.objective ?? '', agentRef: intent.agentRef, goalId: confirmed.id,
        propose: true, confirmedDraftRevision: confirmed.revision,
      });
    }, (error: unknown) => {
      if (!controller.signal.aborted) {
        setDraftPlanError(error instanceof Error ? error.message : '确认回执未知。可核对原确认。');
        readProject.activity.refresh();
      }
    }).finally(() => {
      if (draftPlanRequest.current === controller) {
        draftPlanRequest.current = null;
        setDraftPlanBusy(false);
      }
    });
  };

  const openGoal = (dest: BoardProject, goal: ActivityGoal, button: HTMLButtonElement) => {
    setMoreOpen(false);
    setScopeOpen(false);
    goalTrigger.current = button;
    onSelect({
      projectId: dest.id, cardId: '', activityGoalId: goal.goal_id, activityRevision: goal.revision,
      activityWorkspace: dest.caps?.workspace?.workspace_id, activityInstance: dest.session.instance_id,
    });
  };

  const openProjectRuns = (dest: BoardProject, button: HTMLButtonElement) => {
    runsTrigger.current = button;
    setRunLane('all');
    onSelect({ projectId: dest.id, cardId: '', projectRuns: true,
      activityWorkspace: dest.caps?.workspace?.workspace_id, activityInstance: dest.session.instance_id });
  };

  const onWorkbench = (id: string, goalId: string | null, taskId?: string, questionId?: string, trigger = document.activeElement) => {
    workbenchTrigger.current = trigger instanceof HTMLElement ? trigger : null;
    navigateWorkbench(id, goalId, taskId, questionId);
  };

  const bindGoal = (dest: BoardProject, goal: ActivityGoal) => {
    setScopeOpen(false);
    setPickingGoal(false);
    const workspace = dest.caps?.workspace?.workspace_id;
    if (!workspace || goalRouting.pending || !hasBoardFunction(dest.caps, 'ui.goals.route')) return;
    cancelRouting();
    setConfirmLocation(false);
    setProjectId(dest.id);
    setNoGoalProject(null);
    setBoundGoal({
      projectId: dest.id, workspace, instance: dest.session.instance_id,
      goalId: goal.goal_id, revision: goal.revision, title: displayGoalTitle(dest.label, goal),
    });
    inputRef.current?.focus({ preventScroll: true });
  };

  const closeGoal = () => {
    focusAfterBack.current = goalTrigger.current ?? searchRef.current;
    onSelect(null);
  };

  const closeRuns = () => {
    focusAfterBack.current = runsTrigger.current ?? searchRef.current;
    onSelect(null);
  };

  const openCard = ({ card, project }: Pick<ProjectCard, 'card' | 'project'>, button: HTMLButtonElement) => {
    terminalTrigger.current = button;
    if (project.activityEnabled) {
      onSelect({ ...(selected?.projectId === project.id ? selected : undefined), projectId: project.id, cardId: card.id,
        activityWorkspace: project.caps?.workspace?.workspace_id, activityInstance: project.session.instance_id });
      return;
    }
    cancelRouting();
    setConfirmLocation(false);
    setProjectId(project.id);
    const agent = card.thread?.agent ?? targetAgent(project.id, project.caps?.chat);
    const key = composerTarget(project.id, agent, project, boundGoal?.projectId === project.id ? boundGoal.goalId : undefined,
      noGoalProject === project.id);
    if (card.thread) {
      setAgentByProject(previous => ({ ...previous, [project.id]: agent }));
    } else {
      creating.current.delete(key);
    }
    setThreadByTarget(previous => ({ ...previous, [key]: card.thread?.id ?? '' }));
    onSelect({ projectId: project.id, cardId: card.id });
  };

  const closeTerminal = () => {
    focusAfterBack.current = terminalTrigger.current ?? searchRef.current;
    onSelect(selected?.activityGoalId || selected?.projectRuns ? { ...selected, cardId: '' } : null);
  };

  const projectDelete = (item: { id: string; label: string; revision?: number }) =>
    trash && item.revision !== undefined
      ? <TrashButton target={{ kind: 'project', mounted: mountedProjects, id: item.id, label: item.label, revision: item.revision }}
        disabled={!trash.hostAvailable} onRemove={trash.confirm} />
      : null;
  const goalDelete = (item: BoardProject, goal: ActivityGoal) => {
    const workspaceId = item.caps?.workspace?.workspace_id;
    return trash && workspaceId && hasBoardFunction(item.caps, 'ui.board.apply') && !item.caps?.workspace?.read_only
      ? <TrashButton target={goalTrashTarget({ id: item.id, label: item.label, workspaceId },
        { id: goal.goal_id, label: displayGoalTitle(item.label, goal), revision: goal.revision })} onRemove={trash.confirm} />
      : null;
  };
  const refreshAll = () => {
    creation?.refreshCreations();
    refreshDirectory?.();
    trash?.refresh();
    for (const item of projects) {
      item.sessions.refresh();
      item.runs.refresh();
      item.activity.refresh();
    }
  };

  const handleNew = () => {
    if (terminal) {
      const { project, card } = terminal;
      setProjectId(project.id);
      const ref = card.thread?.agent ?? targetAgent(project.id, project.caps?.chat);
      setAgentByProject(previous => ({ ...previous, [project.id]: ref }));
      const key = composerTarget(project.id, ref, project, boundGoal?.projectId === project.id ? boundGoal.goalId : undefined,
        noGoalProject === project.id);
      creating.current.delete(key);
      setThreadByTarget(previous => ({ ...previous, [key]: '' }));
    }
    composerFocus.current = true;
    closeTerminal();
  };

  const onCardKeyDown = (event: ReactKeyboardEvent<HTMLDivElement>) => {
    if (event.nativeEvent.isComposing) return;
    const key = event.key;
    if (key !== 'ArrowLeft' && key !== 'ArrowRight' && key !== 'ArrowUp' && key !== 'ArrowDown') return;
    if (event.altKey || event.ctrlKey || event.metaKey) return;
    const root = boardRef.current;
    if (!root) return;
    const current = event.target instanceof HTMLElement ? event.target.closest('button[data-card-id]') : null;
    if (!current) return;
    const from = current.getBoundingClientRect();
    const fx = from.left + from.width / 2;
    const fy = from.top + from.height / 2;
    let best: HTMLButtonElement | null = null;
    let bestScore = Number.POSITIVE_INFINITY;
    const nodes = Array.from(root.querySelectorAll<HTMLButtonElement>('[data-card-id]'));
    for (const node of nodes) {
      if (node === current || node.closest('[hidden]')) continue;
      const rect = node.getBoundingClientRect();
      if (!rect.width || !rect.height) continue;
      const dx = rect.left + rect.width / 2 - fx;
      const dy = rect.top + rect.height / 2 - fy;
      let along = 0;
      let across = 0;
      if (key === 'ArrowRight') {
        along = dx;
        across = Math.abs(dy);
      } else if (key === 'ArrowLeft') {
        along = -dx;
        across = Math.abs(dy);
      } else if (key === 'ArrowDown') {
        along = dy;
        across = Math.abs(dx);
      } else {
        along = -dy;
        across = Math.abs(dx);
      }
      if (along <= 4) continue;
      const score = along + across * 2.2;
      if (score < bestScore) {
        bestScore = score;
        best = node;
      }
    }
    if (!best) return;
    event.preventDefault();
    best.focus();
  };

  const terms = query.trim().toLowerCase().split(/\s+/).filter(Boolean);
  const filtering = terms.length > 0 || kindFilter !== 'all';

  const matches = ({ card, project }: ProjectCard): boolean => {
    if (kindFilter !== 'all' && card.kind !== kindFilter) return false;
    if (terms.length === 0) return true;
    const thread = card.thread;
    const chat = card.chat ?? thread?.chat;
    const quote = thread?.quote;
    const hay = [
      card.id,
      KIND_LABEL[card.kind],
      card.kind,
      card.title,
      card.agent,
      card.summary,
      card.status,
      card.scope ?? '',
      project.label,
      project.caps?.workspace?.workspace_id ?? '',
      thread?.id ?? '',
      thread?.error ?? '',
      thread?.uncertain ? '不确定' : '',
      chat?.conversation_ref ?? '',
      chat?.last_command_id ?? '',
      chat?.work_offer_id ?? '',
      chat?.error ?? '',
      quote?.model ?? '',
      quote?.reason ?? '',
      ...(chat?.entries ?? []).map((entry) => entry.text ?? ''),
      card.run?.task?.task_id ?? '',
      card.run?.task?.goal ?? '',
      card.run?.task?.profile_ref ?? '',
      card.run?.task?.stage ?? '',
    ]
      .join(' ')
      .toLowerCase();
    return terms.every((term) => hay.includes(term));
  };

  const laneViews = LANES.map((lane) => {
    const laneCards = cards.filter(({ card }) => card.lane === lane);
    return { lane, total: laneCards.length, items: laneCards.filter(matches) };
  });

  const emptyText = (lane: Lane, total: number): string => {
    if (cards.length === 0 && loading) return '正在加载…';
    if (filtering && total > 0) return '没有匹配项';
    return LANE_EMPTY[lane];
  };

  const instruction = latestInstruction(thread?.chat, draft);
  const consumeDraft = multi && !thread && pendingDraft?.text === instruction
    ? () => {
        if (hostDraftActive) return;
        setDraftByTarget((previous) =>
          previous[target]?.id === pendingDraft?.id ? { ...previous, [target]: { text: '', id: nextCommandId('board-draft') } } : previous);
      }
    : undefined;
  const instructionGoalId = routedProject ? explicitGoal?.goalId : thread?.goalId || project?.projectGoal;
  const boardConversation = availableConversation(project, instructionGoalId, agentRef);
  const readConversation = availableConversation(readProject, readGoal?.goal_id,
    readProject ? targetAgent(readProject.id, readProject.caps?.chat) : '');
  const openGoalConversation = (dest: BoardProject, binding: GoalConversationBinding) => {
    conversationTrigger.current = document.activeElement instanceof HTMLElement ? document.activeElement : null;
    onSelect({
      ...(selected?.projectId === dest.id ? selected : { projectId: dest.id, cardId: '' }), goalConversation: {
        goalId: binding.goal_id, agentRef: binding.agent_ref,
        workspaceId: binding.expected_workspace_id, instanceId: binding.expected_backend_instance_id,
      },
    });
  };
  const closeGoalConversation = () => {
    focusAfterBack.current = conversationTrigger.current ?? inputRef.current;
    onSelect(selected && (selected.cardId || selected.activityGoalId || selected.projectRuns)
      ? { ...selected, goalConversation: undefined } : null);
  };
  const instructionGoal = project?.runs.board?.goals.find(goal => goal.id === instructionGoalId) ?? null;
  const boardOffer = thread?.chat?.instance_id === project?.session.instance_id &&
    isCurrentGoalOffer(thread?.chat?.goal_offer, instructionGoal) ? thread?.chat?.goal_offer : undefined;
  const firstPlanBinding = instructionGoalId ? (creation?.creations ?? []).find(item =>
    item.state === 'attached' && item.project_id === projectId && item.goal_id === instructionGoalId &&
    item.plan_state !== 'attached' && Boolean(item.plan_command_id && item.advisor_id)) : undefined;
  const previewInstruction = !usingCreator && onGoalPreview && hasBoardFunction(project?.caps, 'ui.goals.preview') &&
    agentRef && !frozen && !thread?.busy && !running && (instructionGoalId || instruction.trim())
    ? { text: firstPlanBinding ? (firstPlanBinding.objective ?? '') : instructionGoalId ? draft : instruction,
        agentRef: firstPlanBinding?.advisor_id ?? agentRef, goalId: firstPlanBinding?.goal_id ?? instructionGoalId,
        propose: Boolean(instructionGoalId && !boardOffer), offer: boardOffer,
        planCommandId: firstPlanBinding?.plan_command_id,
        adviserReply: boardOffer ? adviserReplyForOffer(thread?.chat, boardOffer) : undefined, consumeDraft }
    : null;
  const shortTitle = Array.from(draft.trim().split(/[。！？!?\n]/, 1)[0] || draft.trim()).slice(0, 16).join('');
  const projectLabelDraft = creatingProject ? projectName.trim() : '';
  const projectNameTooLong = new TextEncoder().encode(projectLabelDraft).length > 120;
  const mayCreate = Boolean(creationProject && !creation?.busy && !projectNameTooLong &&
    availableAgents.some(agent => agent.ref === agentRef) && draft.trim());
  const canSubmit = pickingGoal ? false : usingCreator
    ? mayCreate && !locationPrompt && !reviewingRoute && !routingSettings
    : canSend && !thread?.busy && !running && stage !== 'closed' && !frozen && Boolean(draft.trim()) &&
      (!explicitGoal || Boolean(boundCurrent)) && (!routedProject || canRouteGoal || noGoal || Boolean(thread));

  const clearLocalDraft = (ownerTarget: string, ownerId?: string) => {
    if (ownerId === undefined) return;
    setDraftByTarget(previous => {
      const source = previous[ownerTarget];
      if (source?.id !== ownerId) return previous;
      const next = { ...previous };
      delete next[ownerTarget];
      return next;
    });
  };
  const consumeDraftForSend = (hostToken?: import('./useBoardDraft').BoardDraftSendToken | null) => {
    if (hostDraftUsable) hostDraft.consume(hostToken === undefined ? hostDraft.captureSend() : hostToken);
    clearLocalDraft(target, pendingDraft?.id);
    if (creatingProject) setProjectName(previous => previous === projectName ? '' : previous);
    setCreationGeneration(previous => previous + 1);
  };
  const draftOwner = { target, id: pendingDraft?.id };
  const consumeGoalDraft = (owner: GoalDraftOwner, _text: string) => {
    if (hostDraftUsable) {
      hostDraft.consume(hostDraft.captureSend());
      clearLocalDraft(owner.target, owner.id);
      return;
    }
    clearLocalDraft(owner.target, owner.id);
  };
  const captureGoalConsume = (preset?: import('./useBoardDraft').BoardDraftSendToken | null) => {
    if (!hostDraftUsable) return consumeGoalDraft;
    const token = preset === undefined ? hostDraft.captureSend() : preset;
    return (owner: GoalDraftOwner, _text: string) => {
      if (token) hostDraft.consume(token);
      clearLocalDraft(owner.target, owner.id);
    };
  };
  const projectDraft = { identity: pendingDraft?.id ?? '', label: projectLabelDraft, objective: draft, agentRef, consume: consumeDraftForSend };
  // Unresolved host-frozen creations are matched by command identity only, never by title or text.
  const unresolvedCreations = (creation?.creations ?? []).filter(item =>
    item.state === 'pending' || item.state === 'in_flight');
  const unresolvedCreation = unresolvedCreations.find(item => !dismissedCreations.includes(item.command_id)) ?? null;
  const needsCreationChoice = (draftId?: string) =>
    Boolean(draftId && unresolvedCreation && unresolvedCreation.state === 'pending' && freshCreationRef.current !== draftId);

  const submitProject = (locationName?: string, title?: string) => {
    if (!mayCreate) return;
    setConfirmLocation(false);
    const fresh = freshNextRef.current || freshCreationRef.current === pendingDraft?.id;
    freshCreationRef.current = null;
    freshNextRef.current = false;
    setCreationChoice(null);
    const route = locationRoute.current?.draft === pendingDraft ? locationRoute.current?.route : undefined;
    locationRoute.current = undefined;
    const confirmed = locationPrompt?.state === 'suggested' ? locationPrompt : null;
    const hostToken = hostDraftActive ? hostDraft.captureSend() : null;
    creation?.submit({
      ...projectDraft, label: title ?? projectLabelDraft, route,
      consume: () => consumeDraftForSend(hostToken),
      onRouteStale: automaticProject ? reason => setRouteState({ phase: 'choice', blocker: reason }) : undefined,
    }, confirmed ? { suggestion: confirmed, name: locationName } : undefined, fresh);
  };

  const prepareNewProject = (route?: WebProjectRouteExecution) => {
    locationRoute.current = route && pendingDraft ? { draft: pendingDraft, route } : undefined;
    if (creatorLocation && !needsCreationChoice(pendingDraft?.id)) setConfirmLocation(true);
    else if (pendingDraft?.id && needsCreationChoice(pendingDraft.id)) {
      setCreationChoice({ commandId: unresolvedCreation!.command_id, draftId: pendingDraft.id, busy: false });
    } else submitProject();
  };

  const cancelCreation = () => {
    locationRoute.current = undefined;
    setConfirmLocation(false);
    const prior = previousRecipient.current;
    if (creatingProject) {
      setProjectId(prior?.project ?? AUTOMATIC_PROJECT);
      setBoundGoal(prior?.goal ?? null);
      setNoGoalProject(prior?.consult ?? null);
      previousRecipient.current = null;
    }
    rememberRoute('已取消新建，原指令仍在原草稿中。');
    const input = inputRef.current;
    input?.focus();
    input?.setSelectionRange(input.value.length, input.value.length);
  };

  const chooseProject = (id: string) => {
    cancelRouting();
    setConfirmLocation(false);
    setPickingGoal(false);
    if (creator && id === creator.id) {
      previousRecipient.current = { project: projectId, goal: boundGoal, consult: noGoalProject };
      inputRef.current?.focus({ preventScroll: true });
    } else previousRecipient.current = null;
    setBoundGoal(null);
    setNoGoalProject(null);
    setProjectId(id);
  };

  const routeDestination = (id: string) => {
    const project = projects.find(item => item.id === id);
    if (!project || !hasBoardFunction(project.caps, 'ui.chat.send')) return;
    const routesGoals = advertisesBoardFunction(project.caps, 'ui.goals.route');
    if (routesGoals && !hasBoardFunction(project.caps, 'ui.goals.route')) return;
    if (!routesGoals && !project.projectGoal) return;
    const ref = Object.hasOwn(agentByProject, AUTOMATIC_PROJECT) ? agentRef
      : targetAgent(id, project.caps?.chat, agentRef);
    if (!project.caps?.chat.agents.some(agent => agent.available && agent.ref === ref)) return;
    return { project, ref, goalId: project.projectGoal, routesGoals };
  };
  const routeBlocker = (id: string) => {
    const destination = routeDestination(id);
    if (!destination) return '建议的项目或 Agent 当前无法接收。';
    const { project, ref, goalId, routesGoals } = destination;
    if (routesGoals) return '';
    if (!goalId) return '此工程没有可续接目标。';
    if (project.planning) return `「${project.label}」正在启动第一次规划，请稍后重试。`;
    const target = goalConversation(project.sessions.threads, goalId, ref);
    if (target.kind !== 'blocked') return '';
    return target.reason === 'ambiguous'
      ? `「${project.label}」有多个对应会话。请在看板打开要继续的会话卡片。`
      : `「${project.label}」的对应会话暂不可续发。请在看板打开会话卡片查看状态。`;
  };
  const sendToProject = (id: string, advice?: WebProjectRouteAdvice, route?: WebProjectRouteExecution, recipient?: Recipient) => {
    const destination = routeDestination(id);
    if (!destination || !mayCreate || !pendingDraft || routedDraft.current === pendingDraft) return false;
    const { project, ref, goalId, routesGoals } = destination;
    if (routesGoals) {
      const workspace = project.caps?.workspace?.workspace_id;
      if (!workspace || (!recipient && !route)) return false;
      if (recipient?.kind === 'consult') {
        const id = project.sessions.create(ref);
        project.sessions.draft(id, draft);
        const commandId = nextCommandId('consult');
        const consume = captureGoalConsume();
        project.sessions.watchAccepted(commandId, () => consume(draftOwner, draft));
        project.sessions.send(id, { commandId });
        setRouteState(null);
        setProjectId(project.id);
        setAgentByProject(previous => ({ ...previous, [project.id]: ref }));
        setNoGoalProject(project.id);
        setBoundGoal(null);
        const key = composerTarget(project.id, ref, project, undefined, true);
        setThreadByTarget(previous => ({ ...previous, [key]: id }));
        return true;
      }
      let explicit: GoalBinding | undefined;
      if (recipient?.kind === 'existing') {
        const item = project.activity.goals.find(goal => goal.goal_id === recipient.id && goal.revision === recipient.revision);
        if (!item || project.activity.checking || project.activity.error) return false;
        explicit = { projectId: project.id, instance: project.session.instance_id, workspace,
          goalId: item.goal_id, revision: item.revision, title: displayGoalTitle(project.label, item) };
      }
      if (!goalRouting.start(project, ref, draft, draftOwner, captureGoalConsume(), explicit, route, undefined,
        { newGoal: recipient?.kind === 'new' })) return false;
      setRouteState(null);
      return true;
    }
    if (!goalId || project.planning) return false;
    const commandId = route?.commandId ?? nextCommandId('goal-send');
    const sendRoute = route ?? { commandId };
    const hostToken = hostDraftActive ? hostDraft.captureSend() : null;
    const stopAccepted = project.sessions.watchAccepted(commandId, () => {
      if (hostDraftActive) hostDraft.consume(hostToken);
      else consumeDraftForSend();
    });
    const accepted = project.sessions.sendForGoal(goalId, ref, draft, sendRoute);
    if (!accepted) { stopAccepted(); return false; }
    routedDraft.current = pendingDraft;
    setRouteState(null);
    rememberRoute(`已选择「${project.label}」的原目标会话。${routeAdviceSummary(advice)}`);
    return true;
  };

  useLayoutEffect(() => {
    routeResult.current = (advice) => {
      if (!active || terminalOpen || !automaticProject || !mayCreate) {
        setRouteState(null);
        return;
      }
      const supportedDecision = advice?.provider === 'valen' &&
        advice.model === 'Valen-Team/Valen-Decision-1.5-0.8B@dc9d3924ae3f129264b89ee6ce18ec30c8defb73';
      if (advice && supportedDecision && advice.confusion !== undefined && advice.confusion < advice.threshold) {
        const commandId = pendingDraft && routeCommands.current.get(pendingDraft);
        const route = commandId && advice.route_ref ? { commandId, routeRef: advice.route_ref } : undefined;
        if (route && advice.action === 'existing' && advice.project_id && sendToProject(advice.project_id, advice, route)) return;
        if (route && advice.action === 'new') {
          setRouteState(null);
          rememberRoute(`已选择新建项目。${routeAdviceSummary(advice)}`);
          prepareNewProject(route);
          return;
        }
      }
      if (!projectOptions.length && creatorLocation?.state === 'suggested' && !creation?.creations.length) {
        setRouteState(null);
        prepareNewProject();
        return;
      }
      let blocker = '';
      if (advice && advice.action !== 'ask' && !supportedDecision) {
        blocker = '自动选择暂不可用，请选择项目。';
      } else if (advice?.action === 'existing' && advice.project_id) {
        blocker = routeBlocker(advice.project_id);
      }
      setRouteState({ phase: 'choice', advice, blocker });
    };
  });

  const send = () => {
    if (!canSubmit || routeRequest.current || goalRouting.pending) return;
    startNewInput();
    if (automaticProject && creator && creatorConnection && pendingDraft) {
      if (pendingDraft.id && needsCreationChoice(pendingDraft.id)) {
        setCreationChoice({ commandId: unresolvedCreation!.command_id, draftId: pendingDraft.id, busy: false });
        return;
      }
      const controller = new AbortController();
      routeRequest.current = controller;
      setRouteState({ phase: 'checking' });
      const { client, session } = creatorConnection;
      const commandId = routeCommands.current.get(pendingDraft) ?? nextCommandId('project-route');
      routeCommands.current.set(pendingDraft, commandId);
      void client.routeProject(session, creator.workspace_id, draft, commandId, controller.signal).then(
        advice => { if (!controller.signal.aborted) routeResult.current?.(advice); },
        () => { if (!controller.signal.aborted) routeResult.current?.(); },
      ).finally(() => {
        if (routeRequest.current === controller) routeRequest.current = null;
      });
      return;
    }
    if (usingCreator) {
      if (creatingProject && creatorLocation?.state === 'saved' && !needsCreationChoice(pendingDraft?.id) &&
          !projectOptions.some(item => item.label === (projectLabelDraft || shortTitle))) {
        submitProject(undefined, projectLabelDraft || shortTitle);
      } else prepareNewProject();
      return;
    }
    if (!project) return;
    if (thread) {
      project.sessions.send(thread.id);
      return;
    }
    if (routedProject && !noGoal) {
      if (explicitGoal) {
        if (!hostDraftUsable || !hostScope || hostScope.entry !== 'board') {
          goalRouting.start(project, agentRef, draft, draftOwner, captureGoalConsume(), explicitGoal);
          return;
        }
        if (sendArmInFlight.current) return;
        sendArmInFlight.current = true;
        setSendError('');
        const text = draft;
        const scopeKey = hostDraft.scopeKey;
        const hostToken = hostDraft.captureSend();
        const explicit = explicitGoal;
        const owner = draftOwner;
        const projectRefValue = project;
        void (async () => {
          try {
            const snapshot = await hostDraft.captureArmSnapshot(text);
            if (!snapshot || snapshot.scopeKey !== scopeKey || snapshot.text !== text ||
                hostDraftScopeKeyRef.current !== scopeKey) {
              if (hostDraftScopeKeyRef.current === scopeKey) setSendError('原发送版本登记失败，原消息未发出。');
              return;
            }
            const started = goalRouting.start(projectRefValue, agentRef, text, owner, captureGoalConsume(hostToken), explicit, undefined, undefined, {
              armSend: (prepared, target) => hostDraft.armSend({
                commandId: String((prepared.funcArgs as unknown as Record<string, unknown>).command_id ?? ''),
                chatSend: { ...prepared.funcArgs } as unknown as Record<string, unknown>,
                targetGoalId: target.goalId, targetGoalRevision: target.goalRevision,
                initialGoalId: explicit.goalId, initialGoalRevision: explicit.revision,
                editVersion: snapshot.editVersion, text: snapshot.text, scopeKey: snapshot.scopeKey,
              }),
              onSettled: () => setSendStatusRefresh(previous => previous + 1),
              onArmFailed: () => setSendError('原发送登记失败，原消息未发出。'),
            });
            if (!started) setSendError('目标去向暂时无法开始，原消息未发出。');
          } finally {
            sendArmInFlight.current = false;
          }
        })();
        return;
      }
      const commandId = nextCommandId('goal-route');
      const workspaceId = project.caps?.workspace?.workspace_id;
      const freezeAvailable = hostScope?.entry === 'board_pending' && hostDraftUsable && Boolean(workspaceId);
      if (!freezeAvailable || !workspaceId) {
        goalRouting.start(project, agentRef, draft, draftOwner, captureGoalConsume(), undefined, undefined, commandId);
        return;
      }
      if (freezeInFlight.current) return;
      freezeInFlight.current = true;
      const scopeKey = hostDraft.scopeKey;
      const owner = draftOwner;
      const pendingId = pendingDraft?.id;
      const pendingText = draft;
      const release = () => {
        void project.client.projectDraft(project.session, workspaceId, {
          entry: 'board_pending', op: 'release', tab_locator: getRouteWindowId(),
          advisor_id: agentRef, goal_id: '', goal_revision: 0, command_id: commandId,
        }).catch(() => {});
      };
      void (async () => {
        try {
          const frozen = await hostDraft.freezePending(commandId);
          if (!frozen) {
            if (hostDraftScopeKeyRef.current === scopeKey) {
              goalRouting.start(project, agentRef, pendingText, owner, captureGoalConsume(), undefined, undefined, commandId);
            }
            return;
          }
          if (hostDraftScopeKeyRef.current !== scopeKey) {
            release();
            return;
          }
          let consumed = false;
          const consumeHost = () => {
            if (consumed) return;
            consumed = true;
            clearLocalDraft(target, pendingId);
            void (async () => {
              try {
                const result = await project.client.projectDraft(project.session, workspaceId, {
                  entry: 'board_pending', op: 'consume', tab_locator: getRouteWindowId(),
                  advisor_id: agentRef, goal_id: '', goal_revision: 0,
                  command_id: commandId, edit_version: frozen.editVersion,
                });
                if (result.state === 'empty' && !result.has_draft && result.edit_version === frozen.editVersion &&
                    result.text === undefined) {
                  hostDraft.applyFrozenConsumed(frozen.editVersion, frozen.text, scopeKey);
                }
              } catch { /* 未确认消费时保留原冻结，等待下一次原命令核对。 */ }
            })();
          };
          const started = goalRouting.start(project, agentRef, frozen.text, owner, consumeHost,
            undefined, undefined, commandId, {
              armSend: (prepared, target) => hostDraft.armSend({
                commandId: String((prepared.funcArgs as unknown as Record<string, unknown>).command_id ?? ''),
                chatSend: { ...prepared.funcArgs } as unknown as Record<string, unknown>,
                targetGoalId: target.goalId, targetGoalRevision: target.goalRevision,
                initialGoalId: '', initialGoalRevision: 0,
                editVersion: frozen.editVersion, text: frozen.text, scopeKey,
              }),
              onSettled: () => setSendStatusRefresh(previous => previous + 1),
              onArmFailed: () => setSendError('原发送登记失败，原消息未发出。'),
            });
          if (!started) release();
        } finally {
          freezeInFlight.current = false;
        }
      })();
      return;
    }
    if (creating.current.has(target)) return;
    const id = project.sessions.create(agentRef);
    creating.current.add(target);
    project.sessions.draft(id, draft);
    project.sessions.send(id);
    setThreadByTarget(previous => ({ ...previous, [target]: id }));
    setDraftByTarget(previous => ({ ...previous, [target]: { text: '' } }));
  };

  const errors = [
    ...projectErrors,
    ...projects.filter(item => item.runs.error && !item.caps?.unavailable?.some(side => side.func_name === 'ui.tasks.list'))
      .map(item => multi ? `${item.label} · ${item.runs.error}` : item.runs.error),
  ];

  const terminalThread = terminal?.card.thread;
  const terminalGoalId = terminalThread?.goalId || terminal?.card.run?.goal?.id || terminal?.card.run?.history?.goalId ||
    (terminal?.card.scope && terminal.card.scope !== '__initial__' ? terminal.card.scope : undefined);
  const terminalAgent = terminalThread?.agent || (terminal ? targetAgent(terminal.project.id, terminal.project.caps?.chat) : '');
  const historyGoal = terminal?.project.activity.goals.find(goal => goal.goal_id === terminalGoalId);
  const terminalConversation = availableConversation(terminal?.project, terminalGoalId, terminalAgent);
  const terminalGoal = terminal?.project.runs.board?.goals.find(goal => goal.id === terminalGoalId) ?? null;
  const terminalChat = terminalThread?.chat ?? terminal?.card.chat;
  const terminalOffer = terminalChat?.instance_id === terminal?.project.session.instance_id &&
    isCurrentGoalOffer(terminalChat?.goal_offer, terminalGoal) ? terminalChat?.goal_offer : undefined;
  const terminalCanSend = hasBoardFunction(terminal?.project.caps, 'ui.chat.send') &&
    Boolean(terminal?.project.caps?.chat.agents.some(agent => agent.ref === terminalThread?.agent && agent.available));

  const pendingProject = projects.find(item => item.id === goalRouting.pending?.projectId);
  const runCards = runsProject?.cards.filter(card => card.kind === 'run') ?? [];
  const visibleRuns = runCards.filter(card => runLane === 'all' || card.lane === runLane);
  const clarifying = Boolean(goalRouting.pending?.question && !goalRouting.pending.answer);
  const clarificationSendControl = (pending: typeof goalRouting.pending) => {
    const restored = restoredPendingSendRef.current;
    if (!pending || !restored || restored.commandId !== pending.commandId || !hostDraftUsable || !hostScope) {
      return undefined;
    }
    return {
      armSend: async (prepared: PreparedChatSend, target: { goalId: string; goalRevision: number }) => {
        if (!project || project.id !== pending.projectId || project.session.instance_id !== pending.instance ||
            project.caps?.workspace?.workspace_id !== pending.workspace ||
            hostScope.workspaceId !== pending.workspace || hostScope.advisorId !== pending.agentRef ||
            restored.routeWindowId !== getRouteWindowId()) {
          return false;
        }
        const commandId = String((prepared.funcArgs as unknown as Record<string, unknown>).command_id ?? '');
        try {
          const out = await project.client.projectDraft(project.session, pending.workspace, {
            entry: 'board_pending', op: 'arm_send', tab_locator: restored.routeWindowId,
            advisor_id: pending.agentRef, goal_id: '', goal_revision: 0,
            command_id: commandId, edit_version: restored.editVersion, text: restored.text,
            target_goal_id: target.goalId, target_goal_revision: target.goalRevision,
            initial_goal_id: '', initial_goal_revision: 0,
            chat_send: { ...prepared.funcArgs } as unknown as Record<string, unknown>,
          });
          return Boolean(out.send && out.send.command_id === commandId);
        } catch (error) {
          if (error instanceof WebAPIError && error.status === 401) return false;
          setSendError(error instanceof WebAPIError ? error.message : '原发送登记失败，原消息未发出。');
          return false;
        }
      },
      onSettled: () => setSendStatusRefresh(previous => previous + 1),
      onArmFailed: () => setSendError('原发送登记失败，原消息未发出。'),
    };
  };
  const submitClarification = () => {
    if (!pendingProject || !answerText.trim()) return;
    goalRouting.answer(pendingProject, { answer_text: answerText }, clarificationSendControl(goalRouting.pending));
    setAnswerText('');
  };
  const run = terminal?.card.kind === 'run' ? terminal.card.run : undefined;
  const runGoalId = run?.goal?.id ?? run?.history?.goalId;
  const terminalNode = terminal ? (
    <div className="ag-terminal-host" hidden={Boolean(goalChat)}>
      <Terminal
        key={terminal.key}
        executionView={run?.detail && hasBoardFunction(terminal.project.caps, 'ui.tasks.get') &&
          hasBoardFunction(terminal.project.caps, 'ui.tasks.events') ? (
            <L2DrilldownLiveContainer
              source="board"
              canCall={name => hasBoardFunction(terminal.project.caps, name)}
              client={terminal.project.client}
              instanceId={terminal.project.session.instance_id}
              workspaceId={terminal.project.caps?.workspace?.workspace_id ?? ''}
              selectedGoal={run.goal ?? terminal.project.runs.board?.goals.find(goal => goal.id === runGoalId) ?? null}
              initialTaskId={run.detail.task_id}
              taskDetail={run.detail}
              taskEvents={terminal.project.runs.events}
            />
          ) : null}
        card={terminal.card}
        projectLabel={terminal.project.label}
        projectFolder={terminal.project.folder}
        sessions={terminal.project.sessions}
        events={terminal.project.runs.events}
        retry={terminal.project.retry}
        dataDisplayAllowed={active && allowsDataDisplay(terminal.project.caps, terminal.project.session.instance_id, terminal.project.caps?.workspace?.workspace_id)}
        reviewContext={{
          client: terminal.project.client,
          instanceId: terminal.project.session.instance_id,
          workspaceId: terminal.project.caps?.workspace?.workspace_id,
          projectLabel: terminal.project.label,
          canApply: hasBoardFunction(terminal.project.caps, 'ui.board.apply'),
          canReadReport: hasBoardFunction(terminal.project.caps, 'ui.artifacts.get'),
          onBoardUpdate: terminal.project.runs.updateBoard,
        }}
        onBack={closeTerminal}
        backLabel={goalReading ? '返回目标详情' : selected?.projectRuns ? '返回运行与任务' : undefined}
        onGoalConversation={terminalConversation
          ? () => openGoalConversation(terminal.project, terminalConversation.binding) : undefined}
        onWorkbench={(goalId, taskId, questionId) => {
          if (terminalOffer && goalId === terminalOffer.source_goal_id && !taskId && !questionId && onGoalPreview) {
            onGoalPreview(terminal.project.id, { goalId, agentRef: terminalAgent, text: '', offer: terminalOffer,
              adviserReply: adviserReplyForOffer(terminalChat, terminalOffer) });
          } else {
            onWorkbench(terminal.project.id, goalId, taskId, questionId);
          }
        }}
        onNew={handleNew}
        newSession={terminal.project.activityEnabled && !run && terminalAgent ? {
          label: `${terminal.project.label} / ${historyGoal ? displayGoalTitle(terminal.project.label, historyGoal) : terminalGoalId ?? '仅咨询'}`,
          enabled: hasBoardFunction(terminal.project.caps, 'ui.chat.send') &&
            Boolean(terminal.project.caps?.chat.agents.some(agent => agent.ref === terminalAgent && agent.available)) &&
            (!terminalGoalId || Boolean(historyGoal && !terminal.project.activity.checking && !terminal.project.activity.error)),
          onSend: text => {
            if (newThread.current || !text.trim()) return;
            const { sessions } = terminal.project;
            const id = sessions.create(terminalAgent, terminalGoalId);
            newThread.current = { source: terminal.key, id };
            sessions.draft(id, text);
            sessions.send(id);
          },
        } : undefined}
        onSaveDiscussion={terminal.project.activityEnabled && terminalThread && !terminalThread.goalId
          ? text => startDiscussion(terminal.project.id, text) : undefined}
        onContinue={terminal.project.activityEnabled && terminalThread && !terminalThread.goalId && !goalRouting.pending ? () => {
          setProjectId(terminal.project.id);
          setAgentByProject(previous => ({ ...previous, [terminal.project.id]: terminalThread.agent }));
          setBoundGoal(null);
          setNoGoalProject(terminal.project.id);
          const threadTarget = composerTarget(terminal.project.id, terminalThread.agent, terminal.project, undefined, true);
          setThreadByTarget(previous => ({ ...previous, [threadTarget]: terminalThread.id }));
          composerFocus.current = true;
          closeTerminal();
        } : undefined}
        onRefresh={refreshAll}
        canSend={terminalCanSend}
        voice={voice}
        onGoalPreview={onGoalPreview && terminalThread && hasBoardFunction(terminal.project.caps, 'ui.goals.preview')
          ? (text) => onGoalPreview(terminal.project.id, {
            text, agentRef: terminalThread.agent, goalId: terminalThread.goalId,
            offer: terminalOffer, propose: Boolean(terminalThread.goalId && !terminalOffer),
            adviserReply: terminalOffer ? adviserReplyForOffer(terminalChat, terminalOffer) : undefined,
          }) : undefined}
        hasBoundPlan={Boolean(terminalOffer)}
        canCancel={hasBoardFunction(terminal.project.caps, 'ui.chat.cancel')}
      />
    </div>
  ) : null;

  const lifecycleNotice = (!trash?.dialog && trash?.notice) || routeNotice;
  return (
    <section className="ag-board" aria-label="智能体看板" data-view={page} data-expanded={scopeOpen} hidden={!active} onKeyDown={event => {
      if (event.key !== 'Escape' || event.defaultPrevented || event.nativeEvent.isComposing || event.keyCode === 229 ||
          event.target instanceof Element && event.target.closest('dialog[open]')) return;
      if (pickingGoal || moreOpen || scopeOpen) {
        event.preventDefault();
        setMoreOpen(false);
        setScopeOpen(false);
        setPickingGoal(false);
        return;
      }
      const back = page === 'goal' ? closeGoal : page === 'runs' ? closeRuns : page === 'conversation' ? closeGoalConversation : null;
      if (!back) return;
      event.preventDefault();
      event.stopPropagation();
      back();
    }}>
      {discussion && discussionProject && active && (
        <SaveGoalDialog client={discussionProject.client} session={discussionProject.session}
          caps={discussionProject.caps} projectName={discussionProject.label} words={discussion.text}
          source="工程咨询 · 上一条消息" onClose={closeDiscussion}
          onSaved={(board, goal) => {
            setSavedGoal(`已保存待规划目标「${goal.title}」，没有转发或执行。`);
            closeDiscussion();
            discussionProject.runs.updateBoard(board);
            discussionProject.activity.refresh();
          }} />
      )}
      {savedGoal && <div role="status" className="ag-notice">{savedGoal}
        <button type="button" className="ag-btn" onClick={() => setSavedGoal('')}>知道了</button>
      </div>}
      {lifecycleNotice ? <p className="trash-notice" role="status">{lifecycleNotice}</p> : null}
      {errors.length > 0 ? (
        <div className="ag-notice" role="alert">
          <ExclamationCircleOutlined aria-hidden="true" />
          <span>{errors.join(' / ')}</span>
        </div>
      ) : null}
      {goalChatProject && goalChatTarget ? (
        <div className="ag-terminal-host">
          <GoalConversation
            key={JSON.stringify([goalChatTarget.scope, goalChatTarget.binding.expected_backend_instance_id])}
            client={goalChatProject.client}
            binding={goalChatTarget.binding}
            goal={goalChatTarget.goal}
            project={goalChatProject.label}
            dataDisplayAllowed={allowsDataDisplay(goalChatProject.caps, goalChatTarget.binding.expected_backend_instance_id, goalChatTarget.binding.expected_workspace_id)}
            saved={getDrafts(goalChatProject.client).get(goalChatTarget.scope) ?? { text: goalChat?.text ?? '' }}
            onSave={value => getDrafts(goalChatProject.client).set(goalChatTarget.scope, value)}
            onBack={closeGoalConversation}
            backLabel={selected?.cardId ? '返回会话' : goalReading ? '返回目标详情' : undefined}
            onWorkbench={() => onWorkbench(goalChatProject.id, goalChatTarget.goal.id)}
            onNew={() => {
              const ref = goalChatTarget.binding.agent_ref;
              const dest = goalChatProject.id;
              const newTarget = composerTarget(dest, ref, goalChatProject, boundGoal?.projectId === dest ? boundGoal.goalId : undefined,
                noGoalProject === dest);
              setProjectId(dest);
              setAgentByProject(previous => ({ ...previous, [dest]: ref }));
              setThreadByTarget(previous => ({ ...previous, [newTarget]: '' }));
              creating.current.delete(newTarget);
              composerFocus.current = true;
              onSelect(null);
            }}
            onPlan={onGoalPreview && hasBoardFunction(goalChatProject.caps, 'ui.goals.preview') ? (text, offer, adviserReply) => {
              onGoalPreview(goalChatProject.id, {
                text, agentRef: goalChatTarget.binding.agent_ref, goalId: goalChatTarget.goal.id,
                offer, adviserReply, propose: !offer,
              });
            } : undefined}
          />
        </div>
      ) : active && goalChat ? (
        <div className="ag-notice" role="status">
          {loading ? '正在核对原目标和顾问。' : '当前项目、目标或登记顾问不可用。'}
          <button type="button" className="ag-btn" onClick={closeGoalConversation}>返回看板</button>
        </div>
      ) : null}
        {terminalNode}
        <div className="ag-board-content" hidden={terminalOpen}>
          <div className={examplesOnly ? 'ag-view ag-view-examples' : 'ag-view'} ref={boardRef} onKeyDown={onCardKeyDown}>
            {goalReading && <div className="ag-mobile-head">
              <BrandLink />
              <button type="button" className="ag-btn" onClick={closeGoal}>返回</button>
              <strong>{viewedName || '目标详情'}</strong>
              <button ref={moreButton} type="button" className="ag-btn" aria-expanded={moreOpen} onClick={() => setMoreOpen(!moreOpen)}>更多</button>
            </div>}
            <header className="ag-head" data-open={moreOpen}>
              <div className="ag-brand">
                <div className="ag-identity">
                  <BrandMark size={36} />
                </div>
                <h1 className="ag-title">{grouped ? '目标看板' : '智能体'}</h1>
                {!grouped && !examplesOnly ? <span className="ag-total" title={`共 ${cards.length} 项`}>{cards.length}</span> : null}
                <span className="ag-workspace">{multi ? '所有项目' : projectLabel}</span>
              </div>
              {!goalReading && grouped && <button ref={moreButton} type="button" className="ag-btn ag-mobile-more"
                aria-expanded={moreOpen} onClick={() => setMoreOpen(!moreOpen)}>更多</button>}
              <div className="ag-actions">
                <AgentManagers onWorkbench={onWorkbench} moreButton={moreButton}
                  onNewProject={creator && creatorConnection && !goalRouting.pending && !reviewingRoute && !locationPrompt ?
                    () => chooseProject(creator.id) : undefined}
                  projects={projects} projectOptions={projectOptions} preferredProjectId={project?.id}
                  creator={creator} creatorConnection={creatorConnection} routing={routeState?.phase === 'checking'}
                  connecting={connecting} multi={multi} />
                <ThemeToggle />
                {trash ? <TrashLauncher controls={trash} /> : null}
                {examplesAction}
                <button type="button" className="ag-btn" onClick={refreshAll} title="手动刷新">
                  <ReloadOutlined className={loading ? 'ag-spin' : undefined} aria-hidden="true" />
                  <span>刷新</span>
                </button>
                {multi && !usingCreator ? (
                  <button type="button" className="ag-btn" disabled={!project} onClick={() => onWorkbench(projectId, routedProject ? explicitGoal?.goalId ?? null : project?.projectGoal ?? null)}>
                    打开项目工作台
                  </button>
                ) : !multi ? (
                  <button type="button" className="ag-btn" onClick={onExit}>
                    <ArrowLeftOutlined aria-hidden="true" />
                    <span>回工作台</span>
                  </button>
                ) : null}
              </div>
            </header>

            {active && page === 'overview' ? examples : null}
            {multi && projectOptions.some(item => !projects.some(board => board.id === item.id && board.activityEnabled)) ? (
              <div className="trash-project-list" aria-label="管理项目" hidden={page !== 'overview'}>
                {projectOptions.filter(item => !projects.some(board => board.id === item.id && board.activityEnabled)).map(item => (
                  <div key={item.id} className="ag-project-group-head">
                    {loggedOut.includes(item.id) ? <>
                      <strong>{item.label}</strong>
                      <span>此项目会话已注销。重新连接时会核对项目和权限。</span>
                      <button type="button" className="ag-btn" disabled={Boolean(reconnecting)}
                        onClick={() => reconnect?.(item.id)}>{item.id === reconnecting ? '正在核对…' : '重新连接'}</button>
                    </> : <>
                      <button type="button" className="ag-project-entry"
                        onClick={event => activateBoardCard(event, button => onWorkbench(item.id, null, undefined, undefined, button))}>{item.label}</button>
                      {projectDelete(item)}
                    </>}
                  </div>
                ))}
              </div>
            ) : null}
            {!examplesOnly && <div className="ag-tools" hidden={page !== 'overview' && !terminalOpen}>
              <label className="ag-search">
                <SearchOutlined className="ag-search-icon" aria-hidden="true" />
                <input
                  ref={searchRef}
                  className="ag-input"
                  type="search"
                  value={query}
                  onChange={(event) => setQuery(event.target.value)}
                  placeholder="搜索项目 / Agent / 标题 / 回执"
                  aria-label="搜索项目、Agent、标题或回执"
                  autoComplete="off"
                  spellCheck={false}
                  enterKeyHint="search"
                />
                <span className="ag-kbd" aria-hidden="true">
                  Ctrl/⌘+K
                </span>
              </label>
              {grouped && query.trim() && <>
                <button type="button" className="ag-btn" aria-pressed={titlesOnly} onClick={() => setTitlesOnly(!titlesOnly)}>
                  {titlesOnly ? '同时搜项目' : '只搜目标'}
                </button>
                <button type="button" className="ag-btn" onClick={() => {
                  setQuery('');
                  setTitlesOnly(false);
                  searchRef.current?.focus();
                }}>清空筛选</button>
              </>}
              {grouped ? <div className="ag-status-filters" role="group" aria-label="按状态筛选">
                {([['all', '全部'], ...LANES.map(lane => [lane, LANE_LABEL[lane]])] as [LaneFilter, string][]).map(([value, label]) => (
                  <button key={value} type="button" className="ag-btn" aria-pressed={laneFilter === value}
                    onClick={() => setLaneFilter(value)}>{label}</button>
                ))}
              </div> : <select
                className="ag-select ag-filter"
                aria-label="按类型筛选"
                value={kindFilter}
                onChange={(event) => setKindFilter(event.target.value as KindFilter)}
              >
                <option value="all">全部类型</option>
                <option value="thread">会话</option>
                <option value="run">任务</option>
                <option value="workbench">工作台</option>
              </select>}
            </div>}
            {!examplesOnly && (grouped ? (
              <>
              <div className="ag-split" hidden={goalReading || Boolean(selected?.projectRuns)}>
                <div className="ag-project-list" aria-label="项目与目标">
                  <GoalGroups projects={projects} query={query} titlesOnly={titlesOnly} status={laneFilter} selected={selected}
                    projectAction={item => {
                      const option = projectOptions.find(option => option.id === item.id);
                      return option && projectDelete(option);
                    }}
                    goalAction={goalDelete}
                    onProject={(dest, button) => onWorkbench(dest.id, advertisesBoardFunction(dest.caps, 'ui.goals.route')
                      ? null : dest.projectGoal ?? null, undefined, undefined, button)}
                    onRuns={openProjectRuns}
                    onGoal={openGoal} onLegacy={(dest, card, button) => openCard({ project: dest, card }, button)}
                    renderLegacy={dest => (
                      <details className="ag-project-group" key={dest.id}>
                        <summary>{dest.label} · 旧版看板</summary>
                        <ul className="ag-project-goals">{dest.cards.filter(card => matches({ card, project: dest, key: card.id }) &&
                          (laneFilter === 'all' || card.lane === laneFilter)).map(card => (
                          <li key={card.id}><button type="button" className="ag-goal-card" data-card-id={JSON.stringify([dest.id, card.id])}
                            onClick={event => activateBoardCard(event, button => openCard({ card, project: dest }, button))}>{card.title} · {card.status}</button></li>
                        ))}</ul>
                      </details>
                    )} />
                </div>
              </div>
              {selected?.projectRuns ? <div className="ag-split">
                <div className="ag-detail-host" ref={runsPageRef}>
                  <section className="ag-goal-detail" aria-label="项目运行与任务">
                    <button type="button" className="ag-btn" onClick={closeRuns}>返回看板</button>
                    <h2>{runsProject ? `${runsProject.label} · 运行与任务` : '运行与任务'}</h2>
                    {runsProject?.activity.error || runsProject?.runs.error ? <p role="alert">{runsProject.activity.error || runsProject.runs.error}</p> : null}
                    {runsProject && !runsProject.activity.error ? <>
                      <div className="ag-status-filters" role="group" aria-label="按任务状态筛选">
                        {(['all', ...LANES] as LaneFilter[]).map(lane => (
                          <button type="button" className="ag-btn" key={lane} aria-pressed={runLane === lane}
                            onClick={() => setRunLane(lane)}>{lane === 'all' ? '全部' : LANE_LABEL[lane]}</button>
                        ))}
                      </div>
                      <HistoryCards projectId={runsProject.id} cards={visibleRuns}
                        onHistory={(card, button) => openCard({ project: runsProject, card }, button)} />
                      {!visibleRuns.length ? <p role="status">
                        {runsProject.runs.loading ? '正在读取运行与任务…' : runCards.length ? '没有符合状态的任务' : '暂无可见运行或任务'}
                      </p> : null}
                    </> : !runsProject ? <p role="status">正在核对项目或项目会话已变化。</p> : null}
                  </section>
                </div>
              </div> : null}
              {goalReading ? <div className="ag-split"><div className="ag-detail-host" ref={goalDetailRef}>
                {readProject && readGoal ? (
                    <GoalDetail key={JSON.stringify([readProject.id, readGoal.goal_id])} project={readProject}
                      goal={readGoal} scrollHost={goalDetailRef} visible={active}
                      waitingForList={readProject.activity.checking}
                      binding={boundGoal} onBind={goal => bindGoal(readProject, goal)} onBack={closeGoal}
                      canBind={hasBoardFunction(readProject.caps, 'ui.goals.route') && !goalRouting.pending}
                      draftAction={canConfirmDraft ? {
                        confirm: confirmAndPlan, busy: draftPlanBusy || Boolean(goalRouting.pending),
                        retry: Boolean(draftConfirmation), error: draftPlanError,
                      } : undefined}
                      removeAction={readGoal.restored || readProject.activity.checking ? null : goalDelete(readProject, readGoal)}
                      onWorkbench={() => onWorkbench(readProject.id, readGoal.goal_id)}
                      onConversation={readConversation ? () => openGoalConversation(readProject, readConversation.binding) : undefined}
                      onHistory={(card, button) => openCard({ project: readProject, card }, button)} />
                ) : (
                  <div className="ag-goal-detail">
                    <button type="button" className="ag-btn" onClick={closeGoal}>返回看板</button>
                    <p role="status">{readProject?.activity.error || (readProject?.activity.loading ? '正在恢复目标详情…' : '该目标的工作区或会话已变化。')}</p>
                  </div>
                )}
              </div></div> : null}
              </>
            ) : <div className="ag-lanes">
              {laneViews.map(({ lane, total, items }) => (
                <section key={lane} className={`ag-lane ag-lane-${lane}`} aria-label={LANE_LABEL[lane]}>
                  <div className="ag-lane-head">
                    <h2 className="ag-lane-name">
                      <span className="ag-lane-icon" aria-hidden="true">
                        {lane === 'need' ? (
                          <ExclamationCircleOutlined />
                        ) : lane === 'working' ? (
                          <SyncOutlined />
                        ) : (
                          <CheckCircleOutlined />
                        )}
                      </span>
                      <span>{LANE_LABEL[lane]}</span>
                    </h2>
                    <span className="ag-lane-count">{items.length}</span>
                  </div>
                  <div className="ag-lane-list">
                    {items.map((item) => {
                      const { key, card, project } = item;
                      const title = card.title.trim() || '未命名';
                      const agent = card.agent.trim() || '未指定 Agent';
                      const summary = card.summary.trim();
                      const statusText = card.status.trim() || LANE_LABEL[card.lane];
                      const projectLabel = project.label;
                      const rel = relTime(card.updated);
                      const full = fullTime(card.updated);
                      return (
                        <button
                          key={key}
                          type="button"
                          className={`ag-card ag-card-${card.kind}`}
                          data-card-id={key}
                          onClick={event => activateBoardCard(event, button => openCard(item, button))}
                        >
                          <span className="ag-card-top">
                            <span
                              className="ag-card-kind"
                              role="img"
                              aria-label={KIND_LABEL[card.kind]}
                              title={KIND_LABEL[card.kind]}
                            >
                              {card.kind === 'thread' ? (
                                <MessageOutlined aria-hidden="true" />
                              ) : card.kind === 'run' ? (
                                <ToolOutlined aria-hidden="true" />
                              ) : (
                                <ProjectOutlined aria-hidden="true" />
                              )}
                            </span>
                            <span className="ag-card-agent" title={card.agent || undefined}>
                              {agent}
                            </span>
                            <span className="ag-card-status" title={statusText}>
                              {statusText}
                            </span>
                          </span>
                          <span className="ag-card-title" title={title}>
                            {title}
                          </span>
                          {summary ? (
                            <span className="ag-card-summary" title={summary}>
                              {summary}
                            </span>
                          ) : null}
                          <span className="ag-card-meta">
                            {!card.run?.projectGoal || title !== projectLabel ? (
                              <span className="ag-card-project" title={`项目「${projectLabel}」`}>
                                {projectLabel}
                              </span>
                            ) : null}
                            {rel ? (
                              <span className="ag-card-time" title={full || undefined}>
                                {rel}
                              </span>
                            ) : null}
                          </span>
                        </button>
                      );
                    })}
                    {items.length === 0 ? <div className="ag-empty">{emptyText(lane, total)}</div> : null}
                  </div>
                </section>
              ))}
            </div>)}
          </div>
          <footer className="ag-board-footer" data-mobile-scope={mobileScope} onFocus={revealMobileComposer}>
            {noAgents && composerProject && recheckAgents && !clarifying && (
              <AgentAvailability key={projectId} agents={agents}
                saving={hostDraft.state.phase === 'saving' || hostDraft.state.phase === 'unsaved'}
                onCheck={signal => recheckAgents(composerProject.id, signal)} />
            )}
            <MessageComposer
              binding={JSON.stringify([target, threadId, goalRouting.pending?.question?.question_id])}
              voice={disconnected ? undefined : voice}
              inputRef={inputRef}
              controls={<>
                {mobileScope && !goalRouting.pending && <button type="button" className="ag-btn ag-mobile-scope"
                  aria-expanded={scopeOpen} onClick={() => setScopeOpen(!scopeOpen)}>
                  收件人 · {shortName(projectLabel)}{explicitGoal && shortName(projectLabel) !== recipientName ? ' / ' + recipientName
                    : noGoal ? ' / 仅咨询' : !explicitGoal && project ? ' / 自动判断' : ''} · {scopeOpen ? '收起' : '更改'}
                </button>}
                {explicitGoal && !goalRouting.pending ? (
                  <div className="ag-recipient" data-mismatch={differentRecipient}>
                    <strong role="status">{differentRecipient
                      ? `正在看「${viewedName || '另一目标'}」，草稿属于「${recipientName}」`
                      : `收件人 · ${projectLabel}${projectLabel === recipientName ? '' : ' / ' + recipientName}`}</strong>
                    {differentRecipient && readProject && readGoal && !readGoal.restored &&
                      hasBoardFunction(readProject.caps, 'ui.goals.route') ? (
                      <button type="button" className="ag-btn" disabled={readProject.activity.checking}
                        onClick={() => bindGoal(readProject, readGoal)}>切到{viewedName}</button>
                    ) : null}
                  </div>
                ) : null}
                <div className="ag-targets">
                  {explicitGoal && <details className="ag-recipient-detail">
                    <summary>核对收件人</summary>
                    <span>{projectLabel} / {explicitGoal.title} · {explicitGoal.goalId} · 修订 {explicitGoal.revision}</span>
                  </details>}
                  {offlineLocked && canWriteProjectDraft && (
                    <button type="button" className="ag-btn" onClick={() => {
                      setDraftOptIn(target);
                      inputRef.current?.focus();
                    }}>{hostDraftActive ? '在本机暂存草稿' : '仅在本页写草稿'}</button>
                  )}
                  {multi ? (
                    <div className="ag-project-target">
                      <label>
                        项目
                        <select name="project" className="ag-select" value={projectId} disabled={Boolean(goalRouting.pending)}
                          onChange={event => chooseProject(event.target.value)}>
                          {creator ? (
                            <>
                              <option value={AUTOMATIC_PROJECT}>自动选择</option>
                              <option value={creator.id}>新建项目</option>
                            </>
                          ) : <option value="">选择项目</option>}
                          {projectOptions.map(item => <option key={item.id} value={item.id}>{item.label}</option>)}
                        </select>
                      </label>
                      {creator && projectOptions.length > 0 && !goalRouting.pending && !reviewingRoute && !locationPrompt && (
                        <button type="button" className="ag-btn" onClick={() => creatingProject ? cancelCreation() : chooseProject(creator.id)}>
                          {creatingProject ? '取消新建' : '新建项目'}
                        </button>
                      )}
                      {canConfigureRouting ? (
                        <button type="button" className="ag-btn ag-route-settings" aria-label="自动选择设置" title="自动选择设置"
                          onClick={event => {
                            event.currentTarget.focus();
                            cancelRouting();
                            if (!readRouteThreshold) return;
                            thresholdRequest.current?.abort();
                            const request = new AbortController();
                            thresholdRequest.current = request;
                            setRoutingSettings({});
                            void readRouteThreshold(request.signal).then(
                              threshold => {
                                if (!request.signal.aborted) setRoutingSettings({ threshold });
                              },
                              error => {
                                if (!request.signal.aborted) setRoutingSettings({
                                  error: error instanceof Error ? error.message : '无法读取追问阈值。',
                                });
                              },
                            );
                          }}>
                          <SettingOutlined aria-hidden="true" />
                        </button>
                      ) : null}
                    </div>
                  ) : <span className="ag-current-project" title={projectLabel}>项目 {projectLabel}</span>}
                  <label hidden={noAgents || disconnected}>
                    Agent
                    <select name="agent" className="ag-select" aria-label="选择可用 Agent" value={agentRef}
                      disabled={!composerProject || !availableAgents.length || Boolean(goalRouting.pending)}
                      onChange={event => selectAgent(event.target.value)}>
                      <option value="">{composerProject?.caps ? '选择 Agent' : '暂无可用 Agent'}</option>
                      {agentRef && !agents.some(agent => agent.ref === agentRef) ? (
                        <option value={agentRef} disabled>{agentRef}（不可用）</option>
                      ) : null}
                      {agents.map(agent => (
                        <option key={agent.ref} value={agent.ref} disabled={!agent.available}>
                          {agent.label}{agent.default_model ? ` · ${agent.default_model}` : ''}
                          {agent.available ? '' : '（不可用）'}
                        </option>
                      ))}
                    </select>
                  </label>
                  {creatingProject ? (
                    <label>
                      将新建项目
                      <input name="project-name" className="ag-project-name" value={projectName || shortTitle}
                        placeholder="可改短名" onFocus={event => event.currentTarget.select()}
                        aria-invalid={projectNameTooLong || undefined}
                        aria-describedby={projectNameTooLong ? projectNameHint : undefined}
                        onChange={event => {
                          startNewInput();
                          setProjectName(event.target.value);
                        }} />
                    </label>
                  ) : null}
                  {project && routedProject ? (
                    <fieldset className="ag-modes" disabled={Boolean(goalRouting.pending)}>
                      <legend className="sr-only">投递方式</legend>
                      <label><input type="radio" name="mode" checked={!noGoal && !explicitGoal && !pickingGoal}
                        onChange={() => { setPickingGoal(false); setBoundGoal(null); setNoGoalProject(null); }} />自动判断</label>
                      <label><input type="radio" name="mode" checked={Boolean(explicitGoal || pickingGoal)}
                        onChange={() => setPickingGoal(true)} />指定目标</label>
                      <label><input type="radio" name="mode" checked={noGoal && !pickingGoal}
                        onChange={() => {
                          setPickingGoal(false);
                          setBoundGoal(null);
                          setNoGoalProject(project.id);
                          setScopeOpen(false);
                          inputRef.current?.focus();
                        }} />仅咨询</label>
                      {pickingGoal && <>
                        {project.activity.goals.map(item => (
                          <button key={item.goal_id} type="button" className="ag-btn"
                            disabled={!canRouteGoal || project.activity.checking || Boolean(project.activity.error)}
                            onClick={() => bindGoal(project, item)}>{displayGoalTitle(project.label, item)}</button>
                        ))}
                        {project.activity.more && <button type="button" className="ag-btn" onClick={project.activity.more}>更多目标</button>}
                        {!project.activity.goals.length && <span>当前没有可选目标</span>}
                        <button type="button" className="ag-btn" onClick={() => setPickingGoal(false)}>取消选择</button>
                      </>}
                    </fieldset>
                  ) : null}
                  {project && boardConversation ? (
                    <button type="button" className="ag-btn" onClick={() => {
                      const drafts = getDrafts(project.client);
                      if (!drafts.has(boardConversation.scope)) drafts.set(boardConversation.scope, { text: draft });
                      openGoalConversation(project, boardConversation.binding);
                    }}>原目标对话</button>
                  ) : null}
                  {threads.length > 0 ? (
                    <label>
                      会话
                      <select name="thread" className="ag-select" value={thread?.id ?? ''}
                        onChange={event => {
                          if (goalRouting.pending) return;
                          const value = event.target.value;
                          creating.current.delete(target);
                          setThreadByTarget(previous => ({ ...previous, [target]: value }));
                        }}>
                        <option value="">{noGoal ? '新咨询会话' : '新会话'}</option>
                        {threads.map(card => <option key={card.id} value={card.thread!.id}>{card.title}</option>)}
                      </select>
                    </label>
                  ) : null}
                  {threadCard && (needsAttention || thread?.busy || running || thread?.chat) ? (
                    <button type="button" className="ag-btn ag-open-thread" onClick={event => {
                      if (project) openCard({ card: threadCard, project }, event.currentTarget);
                    }}>
                      {thread?.quote && !thread.uncertain ? '查看费用确认'
                        : needsAttention ? '查看发送状态'
                          : thread?.busy || running ? '查看进行中的回复' : '查看会话'}
                    </button>
                  ) : null}
                </div>
              </>}
              draft={clarifying ? answerText : draft}
              showShortcuts={!disconnected && (clarifying || (!noAgents && !canWriteProjectDraft))}
              submitHint={pickingGoal ? '请选择收件目标或取消选择。' : clarifying ? '补充目标归属' : noAgents ? '配置完成后不会自动发送。'
                : canWriteProjectDraft ? '选择 Agent 后发送。'
                : project && routedProject ? `发送到：${project.label} / ${explicitGoal ? recipientName : noGoal || thread ? '无目标会话' : '发送时判断目标'}` :
                  usingCreator ? (creatorLocation?.state === 'saved'
                  ? creatingProject ? `在 ${creatorLocation.label} 下创建独立项目，向 ${agentRef} 发送原指令，只开始规划，不启动执行。` : `项目文件夹 ${creatorLocation.label}`
                  : automaticProject ? 'L4 会判断这条指令属于哪个项目。' : '发送后创建独立项目并开始规划。') : undefined}
              previewLabel={noGoal ? '将上一条消息转为目标草稿' : previewInstruction?.offer ? '核对方案' : previewInstruction?.goalId ? '规划目标' : draft.trim() ? '新建任务' : '用上一条消息新建任务'}
              onPreview={previewInstruction && !pickingGoal && !goalRouting.pending && (!noGoal || (!draft.trim() && thread?.chat?.stage === 'idle')) ? () => {
                if (noGoal) startDiscussion(projectId, previewInstruction.text);
                else onGoalPreview?.(projectId, previewInstruction);
              } : undefined}
              readOnly={disconnected || (clarifying ? goalRouting.busy : pickingGoal || frozen || offlineLocked || Boolean(locationPrompt || creation?.busy) || (!agentRef && !canWriteProjectDraft) ||
                Boolean(reviewingRoute || goalRouting.pending))}
              canSubmit={!disconnected && (clarifying ? Boolean(pendingProject && answerText.trim() && !goalRouting.busy) : canSubmit && !goalRouting.pending)}
              confirmRecipient={!clarifying && differentRecipient}
              submitLabel={clarifying ? '提交说明' : creatingProject && creatorLocation?.state === 'saved' ? '确认创建并发送' : differentRecipient ? `发给${recipientName}` : '发送'}
              placeholder={
                disconnected ? '此项目会话已注销' : clarifying ? '补充目标归属'
                  : !projectLabel ? '选择项目后输入指令'
                  : offlineLocked ? '还不能发送，可先查看离线示例'
                  : noAgents && canWriteProjectDraft ? '可以先写下需求'
                  : !agentRef && !canWriteProjectDraft ? '选择 Agent 后输入指令'
                    : creatingProject ? '描述你想做的项目'
                    : needsAttention ? '查看会话内的报价或发送状态'
                      : thread?.busy || running ? '回复进行中，可先写下一条'
                        : stage === 'closed' ? '会话已关闭，可选择新会话'
                          : '输入指令'
              }
              onDraft={clarifying ? setAnswerText : setBoardDraft}
              onSend={clarifying ? submitClarification : send}
            />
            {!clarifying && draftStatusText && !(noAgents && hostDraft.state.phase === 'empty') ? (
              <p role={draftStatusAlert ? 'alert' : 'status'} className="ag-draft-status">{draftStatusText}</p>
            ) : null}
            {!clarifying && sendError ? (
              <p role="alert" className="ag-draft-status">{sendError}</p>
            ) : null}
            {!clarifying && sendRecovery && sendRecovery.key === sendRecoveryKey ? (
              <details className="ag-send-recovery" open={sendRecovery.send.state !== 'accepted'}>
                <summary>{sendRecovery.send.state === 'accepted' ? '查看发送回执' : '核对原发送状态'}</summary>
                <p role="status" className="ag-draft-status">
                  {sendRecovery.send.state === 'accepted'
                    ? `发送已受理 · 原命令 ${sendRecovery.send.command_id}`
                    : sendRecovery.send.state === 'retryable'
                      ? `原命令尚未确认受理，可重试同一命令 · ${sendRecovery.send.command_id}`
                      : `发送状态待核对 · 原命令 ${sendRecovery.send.command_id}`}
                  {sendRecovery.send.goal_id ? ` · 目标 ${sendRecovery.send.goal_id}` : ''}
                  {sendRecovery.send.goal_revision ? ` · 修订 ${sendRecovery.send.goal_revision}` : ''}
                </p>
                <button type="button" className="ag-btn" disabled={sendStatusBusy}
                  onClick={() => querySendStatus(sendRecovery.key, sendRecovery.send)}>查看发送状态</button>
                {sendRecovery.send.state === 'retryable' && sendRecovery.send.retryable ? (
                  <button type="button" className="ag-btn" disabled={sendStatusBusy}
                    onClick={() => retryFrozenSend(sendRecovery.send)}>重试同一命令</button>
                ) : null}
              </details>
            ) : null}
            {explicitGoal && bindingGone ? <p role="alert">原收件目标已移除。已停止发送，请重新选择收件人。</p>
              : explicitGoal && project && !boundCurrent ? (
              project.activity.checking ? <p role="status">正在核对发送绑定…</p>
                : <p role="alert">{boundGoalSummary && boundGoalSummary.revision !== explicitGoal.revision
                  ? '绑定目标的版本已变化，请重新选择目标并核对原稿。'
                  : '请重新核对发送目标的版本。原稿已保留。'}</p>
            ) : null}
            {explicitGoal && !goalRouting.pending && (!routedProject || bindingGone) ? (
              <button type="button" className="ag-btn ag-clear-goal" onClick={() => { setBoundGoal(null); if (projectGone) setProjectId(null); }}>清除目标绑定</button>
            ) : null}
            {goalRouting.pending ? (
              <div className="ag-goal-question" aria-label="目标归属确认">
                <p><strong>{pendingProject?.label || '原工程'}</strong> · {goalRouting.pending.text}</p>
                {goalRouting.pending.question ? <p>{goalRouting.pending.question.prompt}</p> : null}
                {goalRouting.busy ? <p role="status">正在核对目标去向…</p> : null}
                {!goalRouting.busy && goalRouting.pending.question && !goalRouting.pending.answer ? (
                  <div className="ag-prompt-actions">
                    {goalRouting.pending.question.options.map(option => (
                      <button type="button" className="ag-btn" key={option.id} title={option.description} disabled={!pendingProject}
                        onClick={() => {
                          if (!pendingProject) return;
                          goalRouting.answer(pendingProject, { option_id: option.id }, clarificationSendControl(goalRouting.pending));
                          setAnswerText('');
                        }}>
                        <strong>{option.label}</strong>
                        {option.description ? <small>{option.description.split(' · 目标编号 ')[0]}</small> : null}
                      </button>
                    ))}
                  </div>
                ) : null}
                {!goalRouting.busy && (!goalRouting.pending.question || goalRouting.pending.answer) ? (
                  <button type="button" className="ag-btn" disabled={!pendingProject}
                    onClick={() => pendingProject && goalRouting.answer(pendingProject, undefined, clarificationSendControl(goalRouting.pending))}>重试判断</button>
                ) : null}
                <button type="button" className="ag-btn" onClick={() => { releaseFrozenPending(); goalRouting.cancel(); setAnswerText(''); }}>取消判断</button>
              </div>
            ) : null}
            {goalRouting.notice ? <p className="ag-creation-notice" role="status">{goalRouting.notice}</p> : null}
            {canConfigureRouting && creator && creatorConnection && routeThreshold !== undefined ? (
              <RouteThresholdDialog open={routingSettings !== null}
                threshold={routingSettings?.threshold} loadError={routingSettings?.error}
                onClose={closeRoutingSettings}
                onSave={async threshold => {
                  const { client, session } = creatorConnection;
                  await client.setRouteThreshold(session, creator.workspace_id, threshold);
                }} />
            ) : null}
            {locationPrompt ? (
              <ProjectLocationPrompt key={locationPrompt.label} location={locationPrompt}
                agent={agents.find(agent => agent.ref === agentRef)?.label ?? agentRef}
                initialTitle={projectLabelDraft || shortTitle} names={projectOptions.map(item => item.label)}
                onConfirm={submitProject} onCancel={cancelCreation} />
            ) : null}
            {reviewingRoute && reviewingRoute.phase === 'choice' ? (
              <ProjectRoutePrompt advice={reviewingRoute.advice} blocker={reviewingRoute.blocker}
                projects={projectOptions.filter(item => !routeBlocker(item.id)).map(item => {
                  const dest = routeDestination(item.id);
                  if (!dest?.routesGoals) return item;
                  const activity = dest.project.activity;
                  return { ...item, checking: activity.checking, more: activity.more,
                    goals: activity.error ? [] : activity.goals.filter(goal => goal.lane !== 'done')
                      .map(goal => ({ id: goal.goal_id, title: displayGoalTitle(item.label, goal), revision: goal.revision })) };
                })}
                onExisting={(id, recipient) => {
                  if (sendToProject(id, reviewingRoute.advice, undefined, recipient)) return;
                  const advice = reviewingRoute.advice;
                  const reason = routeBlocker(id) || '项目连接已变化，请重新选择。';
                  setRouteState({ phase: 'choice', advice, blocker: reason });
                }}
                onNew={() => {
                  setRouteState(null);
                  rememberRoute(`你选择了新建项目。 ${routeAdviceSummary(reviewingRoute.advice)}`);
                  prepareNewProject();
                }}
                onCancel={() => {
                  cancelRouting();
                  inputRef.current?.focus();
                }} />
            ) : null}
            {reviewingRoute && reviewingRoute.phase === 'checking' ? (
              <div className="ag-prompt-actions">
                <p className="ag-creation-notice" role="status">正在判断项目归属…</p>
                <button type="button" className="ag-btn" onClick={() => {
                  cancelRouting();
                  inputRef.current?.focus();
                }}>取消</button>
              </div>
            ) : null}
            {automaticProject && lastRoute ? (
              <p className="ag-creation-notice" role="status">{lastRoute}</p>
            ) : null}
            {selectionError ? <p className="ag-creation-notice" role="alert">{selectionError}</p> : null}
            {projectNameTooLong ? (
              <p id={projectNameHint} className="ag-creation-notice" role="alert">
                项目名称最多 120 字节（例如 40 个汉字），请缩短后发送。
              </p>
            ) : null}
            {creatorConnection && unresolvedCreations.length ? (
              <div className="ag-prompt-actions" role="region" aria-label="待恢复创建">
                {unresolvedCreations.map(item => {
                  const name = item.label?.trim() || item.command_id.slice(-8);
                  return (
                  <p key={item.command_id} className="ag-creation-notice" role="status">
                    {item.state === 'in_flight' ? '正在创建' : '待继续创建'}「{name}」{item.state === 'in_flight' ? '，请稍后核对。' : '，可继续原项目或另建新项目。'}
                    {item.state === 'pending' ? (
                      <>
                        <button type="button" className="ag-btn" disabled={Boolean(creation?.busy)} aria-label={`继续原项目「${name}」`} onClick={() => creation?.resume(item.command_id)}>继续原项目</button>
                        <button type="button" className="ag-btn" disabled={Boolean(creation?.busy)} aria-label={`另建新项目（放弃「${name}」）`} onClick={() => {
                          freshNextRef.current = true;
                          setDismissedCreations(previous => [...previous, item.command_id]);
                        }}>另建新项目</button>
                      </>
                    ) : null}
                  </p>
                  );
                })}
              </div>
            ) : null}
            {creatorConnection && creation?.creations.some(item => item.state === 'attached') && (
              <details className="ag-creation-receipts" open={creation.creations.some(item => item.state === 'attached' && item.plan_state !== 'attached')}>
                <summary>查看创建回执</summary>
            {creation.creations.filter(item => item.state === 'attached' && !loggedOut.includes(item.project_id ?? '')).map(item => {
              const name = item.label?.trim() || item.command_id.slice(-8);
              const planReady = item.plan_state === 'attached';
              const canContinue = !planReady && Boolean(item.project_id && item.goal_id && item.advisor_id && item.plan_command_id);
              return (
                <p key={item.command_id} className="ag-creation-notice" role="status">
                  已登记创建「{name}」。{planReady ? '首次规划已受理。'
                    : canContinue ? '首次规划受理状态未确认，可按原命令 ' + item.plan_command_id + ' 续接或刷新核对。'
                      : '首次规划受理状态未确认，缺少原命令绑定；请刷新核对。'}
                  {item.project_id ? <button type="button" className="ag-btn" aria-label={`打开原项目「${name}」`} onClick={() => onWorkbench(item.project_id!, item.goal_id || null)}>打开原项目</button> : null}
                  {canContinue && onGoalPreview ? (
                    <button type="button" className="ag-btn" aria-label={`继续首次规划「${name}」`} onClick={() => onGoalPreview(item.project_id!, {
                      goalId: item.goal_id, agentRef: item.advisor_id!, text: item.objective ?? '', propose: true, planCommandId: item.plan_command_id,
                    })}>继续首次规划（原命令 {item.plan_command_id}）</button>
                  ) : null}
                </p>
              );
            })}
              </details>
            )}
            {creationChoice && pendingDraft?.id === creationChoice.draftId && unresolvedCreation?.command_id === creationChoice.commandId ? (
              <div className="ag-prompt-actions">
                <p className="ag-creation-notice" role="status">
                  {creationChoice.busy ? '正在继续原项目…' : `有未完成的创建「${unresolvedCreation?.label ?? ''}」。继续原项目，还是按当前文字另建新项目？`}
                </p>
                <button type="button" className="ag-btn" disabled={creationChoice.busy || Boolean(creation?.busy)} onClick={() => {
                  setCreationChoice(previous => previous && { ...previous, busy: true });
                  creation?.resume(creationChoice.commandId);
                }}>继续原项目</button>
                <button type="button" className="ag-btn" disabled={creationChoice.busy || Boolean(creation?.busy)} onClick={() => {
                  freshCreationRef.current = creationChoice.draftId;
                  setCreationChoice(null);
                  if (creatorLocation?.state === 'suggested') setConfirmLocation(true);
                  else submitProject();
                }}>另建新项目</button>
              </div>
            ) : null}
            {creation?.notice ? (
              <p className="ag-creation-notice" role={creation.notice.kind === 'error' ? 'alert' : 'status'}>
                {creation.notice.text}
              </p>
            ) : null}
          </footer>
        </div>
    </section>
  );
}
