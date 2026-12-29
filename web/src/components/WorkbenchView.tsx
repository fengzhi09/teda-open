import { useWorkbenchChatRestore } from '../hooks/useWorkbenchChatRestore';
import { TimedMessage } from './TimedMessage';
import type { InspectorSection } from './InspectorTabs';
import { ResourceProvider, ResourceText } from '../resources/ResourceProvider';
import { ThemeToggle } from '../theme/ThemeToggle';
import { L2DrilldownLiveContainer } from '../workbench/L2DrilldownLiveContainer';
import { readWorkbenchUrlStateFromLocation } from '../workbench/urlState';
import { activeAssistantIndex } from '../modelResponse/entries';
import { ModelResponse } from '../modelResponse/ModelResponse';
import { useCompletedAssistantEntries, useDisplayContext } from '../dataDisplay/useDisplayContext';
import React, { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState } from 'react';
import { AgentBoard } from '../agents/AgentBoard';
import { TrashButton, TrashDialog, TrashLauncher, useTrash, type TrashControls } from '../agents/TrashControls';
import { goalTrashTarget, type TrashEntry, type TrashSource } from '../agents/trashApi';
import { readBoardField, writeBoardField } from '../agents/useGoalRouting';
import { QuoteBlock } from '../agents/Terminal';
import { ChatTurnProgress, chatTurnEntries, chatTurnKey } from './ChatTurnProgress';
import { hasBoardFunction } from '../agents/useBoardProject';
import type { BoardSelection } from '../agents/useBoardProject';
import { RequiredChecksField, sameRequiredCheck } from './RequiredChecksField';
import { currentReviewDelivery } from './deliveryReview';
import type { BoardInstruction } from '../agents/AgentBoard';
import {
  CloseOutlined,
  EditOutlined,
  FolderAddOutlined,
  GlobalOutlined,
  LogoutOutlined,
  MenuOutlined,
  MessageOutlined,
  PlusOutlined,
  ReloadOutlined,
  SearchOutlined,
  SendOutlined,
  SlidersOutlined,
  StopOutlined,
  ThunderboltOutlined,
} from '@ant-design/icons';
import {
  isAuthExpiredError,
  allowsDataDisplay,
  nextCommandId,
  TedaWebClient,
  WebAPIError,
} from '../api/client';
import {
  CHAT_AGENT_REF_L3_MODEL,
  resolveL3ChatSelection,
} from '../api/chatL3';
import type {
  BoardGoal,
  BoardRequiredCheck,
  TaskWorkspaceOut,
  BoardOut,
  BoardTopic,
  CapabilitiesOut,
  ChatOut,
  ChatSendArgs,
  GoalsPreviewOut,
  InteractionGrant,
  InteractionProposal,
  InteractionReceipt,
  TaskDetailOut,
  TaskSummaryOut,
  WebHandoffHint,
  WebSessionOut,
} from '../api/types';
import { useInert, useModalDrawer } from '../hooks/useDrawerA11y';
import { useApprovalController } from '../hooks/useApprovalController';
import { useQuestionController } from '../hooks/useQuestionController';
import { useTaskArtifact } from '../hooks/useTaskArtifact';
import { useTaskFocus } from '../hooks/useTaskFocus';
import { goalTaskRows, matchesTaskScope } from '../hooks/workbenchTaskScope';
import { useTaskLiveSync } from '../hooks/useTaskLiveSync';
import { useViewportLayout } from '../hooks/useViewportLayout';
import {
  describeApprovalScope,
  isBackendChangedError,
  isLaggingTaskDetail,
  isSteerAcceptanceReviewApproval,
  isTaskTerminalStage,
  resolvePendingApprovalTarget,
} from '../t55/pendingUtils';
import { ApprovalDialog } from './ApprovalDialog';
import { BrandEmblem, BrandLink, BrandMark } from './BrandMark';
import {
  ChatQueueDialog,
  ChatQueuePausedBanner,
  ChatQueueTriggerButton,
} from './ChatQueueDialog';
import { useChatQueue } from './useChatQueue';
import { InspectorPanel, type T55PendingBridge } from './InspectorPanel';
import { NativeDialog } from './NativeDialog';
import { QuestionDialog } from './QuestionDialog';
import { DraftQuestionPanel } from '../draftQuestion/DraftQuestionPanel';
import { ChatCommandMenu, ChatCommandResult } from '../chatCommand/ChatCommandMenu';
import {
  agentCandidates,
  applyChatCommandCandidate,
  chatCommandHelp,
  commandTokenLabel,
  matchChatSelector,
  objectCandidates,
  suiteCandidates,
  taskCandidates,
  type ChatCommandCandidate,
  type ChatCommandMatch,
} from '../chatCommand/chatCommandCompletion';
import {
  formatFormalQuestionBannerHint,
  inspectChatDraftQuestion,
} from '../draftQuestion/draftQuestionUtils';
import { useDraftQuestion } from '../draftQuestion/useDraftQuestion';
import { GoalOfferCard } from '../goalStart/GoalOfferCard';
import { GoalStartDialog } from '../goalStart/GoalStartDialog';
import { ReviewedGoalDialog } from '../goalStart/ReviewedGoalDialog';
import { adviserReplyForOffer, canReviewAfterRun, goalDisplayTitle, isCurrentGoalOffer, pendingReviewedStart, planningActionLabel, recoverReviewedStart, type ReviewSource } from '../goalStart/reviewedGoal';
import type {
  ChatGoalOffer,
  ChatOutWithOffer,
  GoalStartSource,
  GoalsStartOut,
  GoalsStartPresalesOut,
} from '../goalStart/types';
import type { PresalesOpening } from '../api/presalesOpening';
import { InteractionApprovalDialog } from '../interaction/InteractionApprovalDialog';
import { InteractionFocusBanner } from '../interaction/InteractionFocusBanner';
import {
  InteractionGrantDialog,
  InteractionRevokeDialog,
} from '../interaction/InteractionGrantDialog';
import { InteractionProposeDialog } from '../interaction/InteractionProposeDialog';
import { InteractionReceiptDialog } from '../interaction/InteractionReceiptDialog';
import { useInteractionController } from '../interaction/useInteractionController';
import { type PresalesMutationEvent, type PresalesWorkspaceTab, PresalesStoreDialog, usePresalesController } from '../presales';
import { StoreSummary } from '../presales/PresalesInspectorSection';
import { SaveGoalDialog } from '../goalStart/SaveGoalDialog';
import { PresalesConsultationView } from '../presalesWorkflow';
import { canKeepPresalesOpening, isPresalesDeliveryWithdrawn, presalesDeliveryLabel, PRESALES_SUIT_ID } from '../presalesWorkflow/presalesWorkflowUtils';
import { presalesReplyRefFromStart } from '../presalesWorkflow/presalesReplyRead';
import { TaskBudgetDialog } from '../taskBudget/TaskBudgetDialog';
import { TaskBudgetPolicyDialog } from '../taskBudget/TaskBudgetPolicyDialog';
import { TaskBudgetPrefsDialog } from '../taskBudget/TaskBudgetPrefsDialog';
import { TaskBudgetBanner } from '../taskBudget/TaskBudgetBanner';
import { TaskBudgetPanel } from '../taskBudget/TaskBudgetPanel';
import {
  useTaskBudgetController,
  type TaskBudgetDialogKind,
} from '../taskBudget/useTaskBudgetController';
import { TaskSteerBanner } from '../taskSteer/TaskSteerBanner';
import { TaskSteerDialog } from '../taskSteer/TaskSteerDialog';
import { TaskSteerPanel } from '../taskSteer/TaskSteerPanel';
import { TaskSteerReviewDialog } from '../taskSteer/TaskSteerReviewDialog';
import { useTaskSteerController } from '../taskSteer/useTaskSteerController';
import './workbenchDetails.css';

export interface WorkbenchViewProps {
  client: TedaWebClient;
  session: WebSessionOut;
  onLogout: () => Promise<void>;
  projectView?: {
    projectId?: string;
    label?: string;
    trash?: TrashControls;
    openRestored?: React.ComponentProps<typeof TrashDialog>['openTarget'];
    routeNotice?: string;
    removeProject?: () => void;
    mounted?: boolean;
    removedGoals?: readonly TrashEntry[];
    draftKey?: string;
    goalId: string | null;
    taskId: string | null;
    questionId?: string | null;
    instruction?: BoardInstruction;
    firstPlan?: { goalId: string; planCommandId: string; agentRef: string; text: string };
    chats: Record<string, ChatOut>;
    onGoalConversation?: (selection: NonNullable<BoardSelection['goalConversation']>) => void;
    onChats: (chats: Record<string, ChatOut>) => void;
    onInstructionHandled?: () => void;
    onBack: () => void;
    origin?: { label: string; onReturn: () => void };
  };
  onSessionTransition?: (nextSession: WebSessionOut) => void;
  pendingBridge?: T55PendingBridge;
  /** 可选覆盖 T55 串行轮询间隔（毫秒），默认 1500ms。 */
  livePollIntervalMs?: number;
  /** 可选覆盖能力未返回时待核实发送意图的核对超时（毫秒），默认 15000ms。 */
  capabilityIntentTimeoutMs?: number;
  /** 从 #agents 智能体看板点“回工作台”时返回新版 L3 工作台。 */
  onReturnL3Workbench?: () => void;
}

const CHAT_POLL_MS = 1200;
const CAPABILITY_INTENT_TIMEOUT_MS = 15000;

interface UncertainChatSend {
  commandId: string;
  text: string;
  scopeKey: string;
  agentRef: string;
  conversationRef: string;
  reason: 'failed' | 'aborted';
  errorMessage?: string;
}

interface InFlightChatSend {
  gen: number;
  scopeKey: string;
  commandId: string;
  text: string;
  agentRef: string;
  conversationRef: string;
  fromQueue: boolean;
}

/**
 * 能力（ui.capabilities.get）尚未返回时按下的发送意图：
 * 只记录正文与当时的实例/工程/会话/目标归属，绝不向 default 占位偷发；
 * 能力就绪且归属仍匹配后按真实优先级解析出的顾问引用自动发送一次。
 */
interface PendingCapabilityChatSend {
  scopeKey: string;
  text: string;
  commandId: string;
  conversationRef: string;
  goalId: string | null;
  instanceId: string;
  workspaceId: string;
  createdAt: number;
  /** 有值表示已停止自动发送（超时/配置错误/归属变化/撤回），正文保留待用户处理 */
  heldReason?: string;
}

interface DispatchChatOptions {
  commandId?: string;
  fromQueue?: boolean;
  agentRef?: string;
  conversationRef?: string;
  proposal?: ProposalTurn;
  budgetApproval?: string;
}

interface ProposalTurn {
  args: ChatSendArgs;
  previous: ChatOut | undefined;
  csrf: string;
}

const EMPTY_BOARD_TOPICS: BoardTopic[] = [];

type InspectorDrawer = { instanceId: string; goalId: string | null; section?: InspectorSection };
type ChatDetailSelection = { scope: string } & (
  | { kind: 'message'; seq: number }
  | { kind: 'progress'; turnKey: string }
);

type ActiveWorkbenchDialog =
  | 'topic'
  | 'goal'
  | 'goalStart'
  | 'queue'
  | 'approval'
  | 'question'
  | 'interactionApproval'
  | 'interactionGrant'
  | 'interactionRevoke'
  | 'interactionPropose'
  | 'interactionReceipt'
  | 'budgetAlert'
  | 'budgetDetail'
  | 'budgetPrefs'
  | 'budgetPolicy'
  | 'steer'
  | 'steerReview';

const TASK_BUDGET_DIALOG_KIND: Record<TaskBudgetDialogKind, ActiveWorkbenchDialog> = {
  alert: 'budgetAlert',
  detail: 'budgetDetail',
  prefs: 'budgetPrefs',
  policy: 'budgetPolicy',
};

function isUncertainWriteError(err: unknown): boolean {
  if (!(err instanceof WebAPIError)) {
    return true;
  }
  if (isAuthExpiredError(err)) {
    return false;
  }
  return err.retryable || err.status >= 500 || err.status === 408 || err.status === 429;
}

function mergeBoardWithoutLag(prev: BoardOut | null, next: BoardOut): BoardOut {
  if (!prev || prev.instance_id !== next.instance_id) {
    return next;
  }
  const prevGoalsById = new Map(prev.goals.map((g) => [g.id, g]));
  let replaced = false;
  const mergedGoals = next.goals.map((ng) => {
    const pg = prevGoalsById.get(ng.id);
    prevGoalsById.delete(ng.id);
    if (pg && ng.revision < pg.revision) {
      replaced = true;
      return pg;
    }
    return ng;
  });
  for (const goal of prevGoalsById.values()) {
    if (goal.status === 'completed' && currentReviewDelivery(goal)?.review?.status === 'accepted') {
      mergedGoals.push(goal);
      replaced = true;
    }
  }
  if (!replaced) {
    return next;
  }
  return {
    ...next,
    goals: mergedGoals,
  };
}

function instructionSource(instruction: BoardInstruction, scopeKey: string): GoalStartSource {
  const title = instruction.text.trim().split(/\r?\n/, 1)[0];
  return {
    kind: 'scratch',
    scopeKey,
    draft: { title: Array.from(title).slice(0, 80).join(''), objective: instruction.text },
    inputAgent: instruction.agentRef,
    consumeDraft: instruction.consumeDraft,
  };
}

export function WorkbenchView({
  client,
  session,
  onLogout,
  projectView,
  onSessionTransition,
  pendingBridge,
  livePollIntervalMs,
  capabilityIntentTimeoutMs,
  onReturnL3Workbench,
}: WorkbenchViewProps) {
  const { isNarrowNav, isNarrowInspector } = useViewportLayout();
  const capabilityIntentTimeout = capabilityIntentTimeoutMs ?? CAPABILITY_INTENT_TIMEOUT_MS;

  const [capabilities, setCapabilities] = useState<CapabilitiesOut | null>(null);
  const [capError, setCapError] = useState('');
  // 能力读取失败后的显式重试序号：递增即重跑会话级能力读取副作用
  const [capabilityRetrySeq, setCapabilityRetrySeq] = useState(0);
  const [rawBoard, setBoard] = useState<BoardOut | null>(null);
  const trashWorkspace = capabilities?.workspace?.workspace_id;
  const trashWritable = hasBoardFunction(capabilities, 'ui.board.apply') && !capabilities?.workspace?.read_only;
  const trashProjectLabel = projectView?.label ?? capabilities?.workspace?.label ?? '当前工作区';
  const localTrashSources = useMemo<TrashSource[]>(() =>
    !projectView && trashWorkspace && hasBoardFunction(capabilities, 'ui.board.get')
      ? [{ kind: 'goals', projectId: '', label: trashProjectLabel, client, instanceId: session.instance_id,
        workspaceId: trashWorkspace, csrf: session.csrf, writable: trashWritable }]
      : [], [Boolean(projectView), capabilities, client, session.instance_id, session.csrf, trashWorkspace, trashWritable, trashProjectLabel]);
  const localTrash = useTrash(localTrashSources, { eager: false });
  const trash = projectView ? projectView.trash : localTrashSources.length ? localTrash : undefined;
  const removedGoals = projectView?.removedGoals ?? localTrash.goals('');
  const removedIds = useMemo(() => new Set(removedGoals.map(entry => entry.id)), [removedGoals]);
  const removedKey = JSON.stringify([...removedIds].sort());
  const board = useMemo(() => rawBoard && removedIds.size
    ? { ...rawBoard, goals: rawBoard.goals.filter(goal => !removedIds.has(goal.id)) } : rawBoard, [rawBoard, removedIds]);
  const [boardLoading, setBoardLoading] = useState(false);
  const [boardError, setBoardError] = useState('');
  // 能力未返回时接收的发送意图（FIFO），能力就绪并核对归属后自动发送一次
  const [pendingCapabilitySends, setPendingCapabilitySends] = useState<
    PendingCapabilityChatSend[]
  >([]);
  const pendingCapabilitySendsRef = useRef<PendingCapabilityChatSend[]>([]);

  const [filterText, setFilterText] = useState('');
  const [selectedGoalId, setSelectedGoalId] = useState<string | null>(projectView?.goalId ?? null);
  // 智能体看板：首次访问后持续挂载，URL #agents 支持刷新恢复
  const [boardConversation, setBoardConversation] = useState<BoardSelection>();
  const [agentsOpen, setAgentsOpen] = useState(() => {
    const st = readWorkbenchUrlStateFromLocation();
    if (st.level === 'L2' || st.level === 'L1') return false;
    return !projectView && window.location.hash === '#agents';
  });
  const [agentsVisited, setAgentsVisited] = useState(!projectView && window.location.hash === '#agents');
  const agentsTriggerRef = useRef<HTMLButtonElement | null>(null);

  useEffect(() => {
    if (!agentsOpen && agentsVisited) {
      agentsTriggerRef.current?.focus();
    }
  }, [agentsOpen, agentsVisited]);

  const [desktopInspectorOpen, setDesktopInspectorOpen] = useState(true);
  const [narrowNavOpen, setNarrowNavOpen] = useState(false);
  const [inspectorDrawer, setInspectorDrawer] = useState<InspectorDrawer | null>(() =>
    isNarrowInspector && projectView?.taskId
      ? { instanceId: session.instance_id, goalId: projectView.goalId }
      : null);
  const [chatDetailSelection, setChatDetailSelection] = useState<ChatDetailSelection | null>(null);

  // 对话状态（按目标隔离：转录、草稿、未确认命令与错误互不串单；待发队列由 useChatQueue 管理）
  const [chatByScope, setChatByScope] = useState<Record<string, ChatOut>>(projectView?.chats ?? {});
  const syncProjectChats = projectView?.onChats;
  useEffect(() => syncProjectChats?.(chatByScope), [chatByScope, syncProjectChats]);
  // 草稿与“保留待放回”项共用一个状态原子：回填时按同一份草稿状态分类，
  // 输入框已被占用则转入保留横幅，保证任何正文都有落点且不覆盖新草稿
  const [composerRestoreState, setComposerRestoreState] = useState<{
    drafts: Record<string, string>;
    held: PendingCapabilityChatSend[];
  }>(() => ({
    drafts: projectView?.draftKey ? readBoardField(projectView.draftKey, {}) : {},
    held: [],
  }));
  const draftByScope = composerRestoreState.drafts;
  useLayoutEffect(() => {
    if (projectView?.draftKey) writeBoardField(projectView.draftKey, draftByScope);
  }, [projectView?.draftKey, draftByScope]);
  const setDraftByScope = useCallback(
    (updater: (prev: Record<string, string>) => Record<string, string>) => {
      setComposerRestoreState((prev) => {
        const nextDrafts = updater(prev.drafts);
        if (nextDrafts === prev.drafts) return prev;
        return { ...prev, drafts: nextDrafts };
      });
    },
    [],
  );
  const heldCapabilitySends = composerRestoreState.held;
  const setHeldCapabilitySends = useCallback(
    (updater: (prev: PendingCapabilityChatSend[]) => PendingCapabilityChatSend[]) => {
      setComposerRestoreState((prev) => {
        const nextHeld = updater(prev.held);
        if (nextHeld === prev.held) return prev;
        return { ...prev, held: nextHeld };
      });
    },
    [],
  );
  const [uncertainByScope, setUncertainByScope] = useState<Record<string, UncertainChatSend>>({});
  const [chatErrorByScope, setChatErrorByScope] = useState<Record<string, string>>({});
  const [sendingChat, setSendingChat] = useState(false);
  // 主对话本地命令补全：只看单行草稿与当前光标，不发起模型请求
  const [composerSelectionStart, setComposerSelectionStart] = useState(0);
  const [composerFocused, setComposerFocused] = useState(false);
  const [commandMenuIndex, setCommandMenuIndex] = useState(0);
  const [commandMenuDismissed, setCommandMenuDismissed] = useState<{
    text: string;
    cursor: number;
  } | null>(null);
  const [commandNotice, setCommandNotice] = useState('');
  const [workspaceCommandTasks, setCommandTasks] = useState<TaskSummaryOut[] | null>(null);
  const [commandTasksLoading, setCommandTasksLoading] = useState(false);
  const [commandTasksError, setCommandTasksError] = useState('');
  const completionUndoRef = useRef<Array<{ before: string; after: string; cursor: number }>>([]);
  const pendingSelectionRef = useRef<number | null>(null);

  // 右侧详情状态
  const [preview, setPreview] = useState<GoalsPreviewOut | null>(null);
  const [previewLoading, setPreviewLoading] = useState(false);
  const [previewError, setPreviewError] = useState('');
  const [selectingSuite, setSelectingSuite] = useState(false);
  const [goalStartSource, setGoalStartSource] = useState<GoalStartSource | null>(() =>
    projectView?.instruction && !projectView.instruction.goalId ? instructionSource(projectView.instruction, '__initial__') : null,
  );
  const [reviewSource, setReviewSource] = useState<ReviewSource | null>(null);
  const [reviewReceipt, setReviewReceipt] = useState<GoalsStartOut | null>(null);
  const [reviewedTranscript, setReviewedTranscript] = useState<{
    goalId: string; workspaceId: string; instanceId: string; taskId: string;
    entries: NonNullable<ChatOut['entries']>;
  }>();
  const proposalTurns = useRef(new Map<string, ProposalTurn>());
  const lastPlanByScope = useRef(new Map<string, { key: string; revision: number }>());
  const proposalAdvisers = useRef(new Map<string, {
    csrf: string; conversation: string; agent: string;
  }>());
  const reviewFenceRef = useRef(false);
  reviewFenceRef.current = Boolean(reviewSource);
  const [reviewRecoveredReceipt, setReviewRecoveredReceipt] = useState<GoalsStartOut | null>(null);
  const [reviewReopened, setReviewReopened] = useState(false);
  const reviewCloseBindingRef = useRef<{
    source: ReviewSource;
    commandId: string;
    workspaceId: string;
    goalId: string;
  } | null>(null);
  const reviewLiveScopeRef = useRef<{
    scopeKey: string | null;
    goalId: string | null;
    goalRevision: ReviewSource['goal']['revision'] | null;
    workspaceId: string | undefined;
  }>({ scopeKey: null, goalId: null, goalRevision: null, workspaceId: undefined });
  const creationInstruction = useRef(projectView?.instruction?.propose ? projectView.instruction : undefined);
  const [presalesDialogOpen, setPresalesDialogOpen] = useState(false);
  const [presalesWorkflowDialogOpen, setPresalesWorkflowDialogOpen] = useState(false);
  const [l2DrilldownOpen, setL2DrilldownOpen] = useState(() => {
    const st = readWorkbenchUrlStateFromLocation();
    return st.level === 'L2' || st.level === 'L1';
  });
  const progressDialog = useRef<HTMLDialogElement>(null);
  useLayoutEffect(() => {
    const dialog = progressDialog.current;
    if (!l2DrilldownOpen || !dialog) return;
    if (dialog.showModal) dialog.showModal();
    else dialog.setAttribute('open', '');
    return () => dialog.close?.();
  }, [l2DrilldownOpen]);
  const [presalesConsultationOpen, setPresalesConsultationOpen] = useState(false);
  const [presalesConsultationFocus, setPresalesConsultationFocus] = useState(0);
  const presalesEntryRef = useRef<HTMLButtonElement | null>(null);
  const [firstReplyReceipt, setFirstReplyReceipt] = useState<{
    opening?: PresalesOpening;
    formalRef?: import('../presalesWorkflow/presalesReplyRead').PresalesReplyRef | null;
    goalId: string;
    goalRevision: number;
    goalSpecRevision: number;
    configRevision?: string;
    session: WebSessionOut;
    store: string | undefined;
    sourceRevision: string | undefined;
    autoOpen: boolean;
  }>();
  const [presalesOutcomeByGoal, setPresalesOutcomeByGoal] = useState<
    Record<string, GoalsStartPresalesOut | null>
  >({});

  const [focusedTaskId, setFocusedTaskId] = useState<string | null>(projectView?.taskId ?? null);
  const [taskDetails, setTaskDetails] = useState<Record<string, TaskDetailOut>>({});
  const boardGoal: BoardGoal | null = useMemo(() => {
    if (!board || !selectedGoalId) return null;
    return board.goals.find((g) => g.id === selectedGoalId) ?? null;
  }, [board, selectedGoalId]);

  const [startReceipt, setStartReceipt] = useState<{
    instance: string; goal: string; task: string; replayed: boolean;
  } | null>(null);
  const registeredTasks = useMemo(() => goalTaskRows(boardGoal), [boardGoal]);
  const foreignTasks = useMemo(() => new Set(
    (board?.goals ?? []).flatMap(goal => goal.id === selectedGoalId ? [] : goalTaskRows(goal).map(task => task.task_id)),
  ), [board?.goals, selectedGoalId]);
  const startedTaskId = startReceipt?.instance === session.instance_id && startReceipt.goal === selectedGoalId
    ? startReceipt.task : undefined;
  const canReadTask = useCallback((taskId: string) => {
    const detail = taskDetails[taskId];
    if (detail && !matchesTaskScope(detail, taskId, session.instance_id, selectedGoalId)) return false;
    return selectedGoalId === null || (!foreignTasks.has(taskId) &&
      (taskId === startedTaskId || registeredTasks.some(task => task.task_id === taskId)));
  }, [foreignTasks, registeredTasks, selectedGoalId, session.instance_id, startedTaskId, taskDetails]);
  const selectedGoal = useMemo(() => boardGoal?.current_task && !canReadTask(boardGoal.current_task.task_id)
    ? { ...boardGoal, current_task: undefined } : boardGoal, [boardGoal, canReadTask]);
  const activeTaskId = focusedTaskId && canReadTask(focusedTaskId) ? focusedTaskId : selectedGoal?.current_task?.task_id ?? null;
  const taskDetail = activeTaskId ? taskDetails[activeTaskId] ?? null : null;
  const taskDetailById = useMemo(() => Object.fromEntries(
    Object.entries(taskDetails).filter(([id]) => canReadTask(id)),
  ), [canReadTask, taskDetails]);
  const tasksList = useMemo(() => registeredTasks.filter(task => canReadTask(task.task_id)), [canReadTask, registeredTasks]);
  const { artifact, artifactLoading, artifactError, resetArtifact, handleLoadArtifact } =
    useTaskArtifact(client, activeTaskId, taskDetail, taskDetailById, selectedGoalId, canReadTask);

  // 创建议题 / 创建目标对话框
  const topicTitleRef = useRef<HTMLInputElement>(null);
  const goalTitleRef = useRef<HTMLInputElement>(null);
  const [newTopicId, setNewTopicId] = useState<string>();
  const [topicDialogOpen, setTopicDialogOpen] = useState(false);
  const [topicTitle, setTopicTitle] = useState('');
  const [topicSummary, setTopicSummary] = useState('');
  const [goalDialogOpen, setGoalDialogOpen] = useState(false);
  const [goalTopicId, setGoalTopicId] = useState('');
  const [editingChecksGoal, setEditingChecksGoal] = useState<BoardGoal | null>(null);
  const [editedCheckObjective, setEditedCheckObjective] = useState('');
  const [requiredChecks, setRequiredChecks] = useState<BoardRequiredCheck[]>([]);
  const [confirmedCheckRemoval, setConfirmedCheckRemoval] = useState(false);
  const [checkWorkspaces, setCheckWorkspaces] = useState<TaskWorkspaceOut[]>([]);
  const [checkOptionsStatus, setCheckOptionsStatus] = useState('');
  const [checkRetry, setCheckRetry] = useState(0);
  const [lastChecked, setLastChecked] = useState('');
  const hasChecks = !checkOptionsStatus && checkWorkspaces.some(workspace =>
    workspace.evidence_verifiers?.some(verifier => Object.keys(verifier.checks).length > 0));
  const goalSubmitBusy = useRef(false);
  const [goalTitle, setGoalTitle] = useState('');
  const goalTopic = board?.topics.find(topic => topic.id === goalTopicId);
  const existingGoal = board?.goals.find(goal => goal.topic_id === goalTopicId && goal.title === goalTitle.trim());
  const [goalObjective, setGoalObjective] = useState('');
  const [dialogSubmitting, setDialogSubmitting] = useState(false);
  const [dialogError, setDialogError] = useState('');

  const [statusNotice, setStatusNotice] = useState('');
  const boardTaskStage = selectedGoal?.current_task?.task_id === activeTaskId ? selectedGoal?.current_task?.stage : undefined;
  const pendingStart = startReceipt && startReceipt.instance === session.instance_id &&
    startReceipt.goal === selectedGoalId && startReceipt.task === activeTaskId && !taskDetail && !boardTaskStage;
  const composerNotice = statusNotice || (pendingStart
    ? `${startReceipt.replayed ? '已找到原任务' : '已启动任务'} ${startReceipt.task}，正在核对进度…` : '');
  const [logoutError, setLogoutError] = useState('');
  const [loggingOut, setLoggingOut] = useState(false);

  // 同工程受管交接状态（仅驻留内存，绝不存盘或写入地址栏）
  const [handoffHint, setHandoffHint] = useState<WebHandoffHint | null>(session.handoff ?? null);
  const [handoffBusy, setHandoffBusy] = useState(false);
  const [handoffError, setHandoffError] = useState('');
  const [handoffPaused, setHandoffPaused] = useState(session.handoff?.state === 'paused');
  const handoffInFlightRef = useRef(false);
  const autoFocusPendingGoalRef = useRef(false);
  const probeDisabledRef = useRef(false);
  const lastAutoAttemptKeyRef = useRef('');

  useEffect(() => {
    if (session.handoff) {
      setHandoffHint(session.handoff);
      if (session.handoff.state === 'paused') {
        setHandoffPaused(true);
      } else if (session.handoff.state === 'active') {
        setHandoffPaused(false);
      }
    }
  }, [session.handoff]);

  // 焦点与无障碍引用
  const mainRef = useRef<HTMLElement | null>(null);
  const sidebarRef = useRef<HTMLElement | null>(null);
  const inspectorRef = useRef<HTMLElement | null>(null);
  const navTriggerRef = useRef<HTMLButtonElement | null>(null);
  const inspectorTriggerRef = useRef<HTMLButtonElement | null>(null);
  const inspectorReturnFocusRef = useRef<HTMLElement | null>(null);
  const inspectorReturnSectionRef = useRef<HTMLElement | null>(null);
  const composerInputRef = useRef<HTMLTextAreaElement | null>(null);
  const commandMenuId = React.useId();
  const [editQueueHead, setEditQueueHead] = useState(false);
  const queueTriggerRef = useRef<HTMLButtonElement | null>(null);

  useEffect(() => {
    if (!isNarrowNav) setNarrowNavOpen(false);
  }, [isNarrowNav]);

  const sidebarVisible = !isNarrowNav || narrowNavOpen;
  const inspectorDocked = !isNarrowInspector && desktopInspectorOpen;
  const activeInspector = !agentsOpen && inspectorDrawer?.instanceId === session.instance_id &&
    inspectorDrawer.goalId === selectedGoalId ? inspectorDrawer : null;
  const inspectorVisible = inspectorDocked || Boolean(activeInspector);
  const activeDrawer: 'nav' | 'inspector' | null =
    isNarrowNav && narrowNavOpen
      ? 'nav'
      : activeInspector
        ? 'inspector'
        : null;

  useEffect(() => {
    if (inspectorDrawer && !activeInspector) setInspectorDrawer(null);
  }, [activeInspector, inspectorDrawer]);

  const openNavDrawer = useCallback(() => {
    setInspectorDrawer(null);
    setNarrowNavOpen(true);
  }, []);

  const closeNavDrawer = useCallback(() => {
    setNarrowNavOpen(false);
  }, []);

  const openInspector = useCallback((section?: InspectorSection, goalId = selectedGoalId, trigger = document.activeElement) => {
    inspectorReturnFocusRef.current = trigger instanceof HTMLElement && mainRef.current?.contains(trigger)
      ? trigger : inspectorTriggerRef.current;
    inspectorReturnSectionRef.current = inspectorReturnFocusRef.current?.closest('section') ?? null;
    setNarrowNavOpen(false);
    setInspectorDrawer({ instanceId: session.instance_id, goalId, section });
  }, [selectedGoalId, session.instance_id]);

  const openInspectorFromButton = (event: React.MouseEvent<HTMLButtonElement>) => {
    event.currentTarget.focus({ preventScroll: true });
    openInspector();
  };

  const closeInspectorDrawer = useCallback(() => {
    const trigger = inspectorReturnFocusRef.current;
    if (!trigger?.isConnected || trigger.hasAttribute('disabled')) {
      const section = inspectorReturnSectionRef.current;
      // 切换任务时输入区会按新任务更新按钮，返回时从原分区找回同一个操作。
      const replacement = trigger instanceof HTMLButtonElement && section?.isConnected
        ? Array.from(section.querySelectorAll('button:not(:disabled)')).find(button =>
          button.textContent === trigger.textContent)
        : undefined;
      inspectorReturnFocusRef.current = replacement instanceof HTMLElement ? replacement : inspectorTriggerRef.current;
    }
    setInspectorDrawer(null);
  }, []);

  const closeInspector = useCallback(() => {
    if (activeInspector) closeInspectorDrawer();
    else setDesktopInspectorOpen(false);
  }, [activeInspector, closeInspectorDrawer]);

  const closeActiveDrawer = useCallback(() => {
    setNarrowNavOpen(false);
    closeInspectorDrawer();
  }, [closeInspectorDrawer]);

  // 窄屏弹层打开时背景完全不可交互（inert + aria-hidden）
  useInert(mainRef, activeDrawer !== null);
  useInert(sidebarRef, !isNarrowNav && activeDrawer === 'inspector');

  // 代次与 AbortController 管理：切换目标、注销、卸载时立即中止旧请求并复位加载态，防止旧结果串单或界面卡死
  const scopeGenRef = useRef(0);
  const activeControllersRef = useRef<Set<AbortController>>(new Set());
  const sessionControllersRef = useRef<Set<AbortController>>(new Set());
  const inFlightChatRef = useRef<InFlightChatSend | null>(null);
  const chatByScopeRef = useRef<Record<string, ChatOut>>(chatByScope);
  const draftByScopeRef = useRef<Record<string, string>>({});
  draftByScopeRef.current = draftByScope;
  const uncertainByScopeRef = useRef<Record<string, UncertainChatSend>>({});
  const queueControlRef = useRef<{
    pauseScope: (scopeKey: string, reason: string) => void;
    pauseAllScopes: (reason: string) => void;
    bindConversationRef: (scopeKey: string, scopeGen: number, conversationRef: string) => void;
    closeDialog: () => void;
  }>({
    pauseScope: () => {},
    pauseAllScopes: () => {},
    bindConversationRef: () => {},
    closeDialog: () => {},
  });
  const dispatchChatRef = useRef<(text: string, options?: DispatchChatOptions) => Promise<void>>(
    async () => {},
  );
  const closeOtherDialogsRef = useRef<(except?: ActiveWorkbenchDialog) => void>(() => {});
  const budgetBeforeAutoOpenRef = useRef<((kind: TaskBudgetDialogKind) => void) | null>(null);
  const queueDialogOpenRef = useRef(false);
  const topicCommandRef = useRef<{ signature: string; commandId: string } | null>(null);
  const goalCommandRef = useRef<{ signature: string; commandId: string } | null>(null);
  const suiteCommandRef = useRef<{ signature: string; commandId: string } | null>(null);

  const createController = useCallback(() => {
    const ctrl = new AbortController();
    activeControllersRef.current.add(ctrl);
    return ctrl;
  }, []);

  const releaseController = useCallback((ctrl: AbortController) => {
    activeControllersRef.current.delete(ctrl);
  }, []);

  const createSessionController = useCallback(() => {
    const ctrl = new AbortController();
    sessionControllersRef.current.add(ctrl);
    return ctrl;
  }, []);

  const releaseSessionController = useCallback((ctrl: AbortController) => {
    sessionControllersRef.current.delete(ctrl);
  }, []);

  const setChatForScope = useCallback((scopeKey: string, next: ChatOut) => {
    chatByScopeRef.current = { ...chatByScopeRef.current, [scopeKey]: next };
    setChatByScope(chatByScopeRef.current);
  }, []);

  const setUncertainForScope = useCallback((scopeKey: string, next: UncertainChatSend | null) => {
    if (next) {
      uncertainByScopeRef.current = { ...uncertainByScopeRef.current, [scopeKey]: next };
    } else if (scopeKey in uncertainByScopeRef.current) {
      const copy = { ...uncertainByScopeRef.current };
      delete copy[scopeKey];
      uncertainByScopeRef.current = copy;
    }
    setUncertainByScope(uncertainByScopeRef.current);
  }, []);

  const setChatErrorForScope = useCallback((scopeKey: string, message: string) => {
    setChatErrorByScope((prev) => {
      if (!message) {
        if (!(scopeKey in prev)) return prev;
        const copy = { ...prev };
        delete copy[scopeKey];
        return copy;
      }
      return { ...prev, [scopeKey]: message };
    });
  }, []);

  const setComposerTextForScope = useCallback((scopeKey: string, value: string) => {
    setDraftByScope((prev) => {
      if (prev[scopeKey] === value) return prev;
      const next = { ...prev, [scopeKey]: value };
      draftByScopeRef.current = next;
      return next;
    });
  }, []);

  const syncPendingCapabilitySends = useCallback(
    (next: PendingCapabilityChatSend[]) => {
      pendingCapabilitySendsRef.current = next;
      setPendingCapabilitySends(next);
    },
    [],
  );

  /**
   * 把未自动发送的待核实正文放回对应目标的输入框：
   * 该目标当前没有新草稿时立即放回；已有下一条草稿时绝不覆盖，改为保留项供用户显式放回或删除。
   * 草稿与保留项在同一状态原子内更新，分类与回填基于同一份输入框状态，任何条目都有落点。
   */
  const restorePendingCapabilitySends = useCallback(
    (items: PendingCapabilityChatSend[], notice: string) => {
      if (items.length === 0) return;
      setComposerRestoreState((prev) => {
        const drafts = { ...prev.drafts };
        const newHeld: PendingCapabilityChatSend[] = [];
        for (const item of items) {
          if ((drafts[item.scopeKey] ?? '').trim()) {
            newHeld.push({ ...item, heldReason: notice });
          } else {
            drafts[item.scopeKey] = [drafts[item.scopeKey] ?? '', item.text]
              .filter(Boolean)
              .join('\n');
          }
        }
        const heldIds = new Set(newHeld.map((item) => item.commandId));
        const held = [
          ...prev.held.filter((item) => !heldIds.has(item.commandId)),
          ...newHeld,
        ];
        draftByScopeRef.current = drafts;
        return { drafts, held };
      });
      setStatusNotice(notice);
    },
    [],
  );

  const abortInFlightRequests = useCallback(
    (mode: 'switch_goal' | 'logout' | 'unmount' | 'handoff') => {
      const inFlight = inFlightChatRef.current;
      inFlightChatRef.current = null;

      scopeGenRef.current += 1;
      for (const ctrl of activeControllersRef.current) {
        ctrl.abort();
      }
      activeControllersRef.current.clear();

      if (mode === 'unmount' || mode === 'handoff') {
        for (const ctrl of sessionControllersRef.current) {
          ctrl.abort();
        }
        sessionControllersRef.current.clear();
        if (mode === 'unmount') {
          return;
        }
      }

      // 立即复位全部在途加载态，避免旧代次中止后按钮或面板永久卡死
      setSendingChat(false);
      setPreviewLoading(false);
      setSelectingSuite(false);
      resetArtifact();
      setBoardLoading(false);
      setDialogSubmitting(false);

      // 若在途对话发送被中止，按原目标保留草稿正文；受管切换时绝不跨实例保留旧 command_id/conversation_ref
      if (inFlight) {
        if (mode !== 'handoff') {
          const abortReason =
            mode === 'logout'
              ? '点击注销中止了在途发送，服务端是否已接收未确认，原正文与命令编号已保留。'
              : '切换目标中止了在途发送，服务端是否已接收未确认，原正文与命令编号已保留。';
          setUncertainForScope(inFlight.scopeKey, {
            commandId: inFlight.commandId,
            text: inFlight.text,
            scopeKey: inFlight.scopeKey,
            agentRef: inFlight.agentRef,
            conversationRef: inFlight.conversationRef,
            reason: 'aborted',
            errorMessage: abortReason,
          });
        }
        setDraftByScope((prev) => {
          if (prev[inFlight.scopeKey]?.trim()) return prev;
          const next = { ...prev, [inFlight.scopeKey]: inFlight.text };
          draftByScopeRef.current = next;
          return next;
        });
        queueControlRef.current.pauseScope(
          inFlight.scopeKey,
          mode === 'handoff'
            ? '已切换执行服务，原待发送队列已暂停并保留，不会跨实例派发。'
            : '原目标在途发送已中止，待发送队列已暂停并保留，不会跨目标派发。',
        );
      }
    },
    [resetArtifact, setUncertainForScope],
  );

  useEffect(() => {
    return () => {
      abortInFlightRequests('unmount');
    };
  }, [abortInFlightRequests]);

  const currentScopeKey = selectedGoalId ?? '__initial__';
  useEffect(() => setCommandNotice(''), [currentScopeKey]);
  const unavailableGoal = selectedGoalId !== null && !selectedGoal;
  const currentChat = unavailableGoal ? null : chatByScope[currentScopeKey] ?? null;
  const currentTurnKey = chatTurnKey(currentChat, session.instance_id, currentScopeKey);
  const chatDetailScope = JSON.stringify([session.instance_id, currentScopeKey, currentChat?.conversation_ref]);
  const chatDetail = !agentsOpen && currentChat?.instance_id === session.instance_id &&
    chatDetailSelection?.scope === chatDetailScope ? chatDetailSelection : null;
  const detailEntry = chatDetail?.kind === 'message'
    ? currentChat?.entries?.find(entry => entry.seq === chatDetail.seq && entry.detail)
    : undefined;
  const messageDetail = detailEntry?.detail;
  const closeChatDetail = useCallback(() => setChatDetailSelection(null), []);
  const [disconnectedTurnKey, setDisconnectedTurnKey] = useState('');
  const composerText = unavailableGoal ? '' : draftByScope[currentScopeKey] ?? '';
  const currentUncertain = uncertainByScope[currentScopeKey] ?? null;
  const chatError = chatErrorByScope[currentScopeKey] ?? '';

  // 仅单行草稿且光标位于命令后缀时才进入本地补全；多行正文整体按自然语言处理
  const chatCommandMatch = useMemo(
    () => matchChatSelector(composerText, composerSelectionStart),
    [composerText, composerSelectionStart],
  );
  const chatCommandKey = JSON.stringify(chatCommandMatch);
  const chatCommandSuppressed =
    commandMenuDismissed !== null &&
    commandMenuDismissed.text === composerText &&
    commandMenuDismissed.cursor === composerSelectionStart;
  const chatCommandMenuOpen =
    composerFocused && !chatCommandSuppressed && chatCommandMatch.kind !== 'none';
  const composerEndCommand =
    matchChatSelector(composerText, composerText.length).kind !== 'none';
  const commandTasks = useMemo(() => selectedGoalId === null ? workspaceCommandTasks :
    tasksList.map(task => ({ ...task, goal: selectedGoal?.title })), [selectedGoal?.title, selectedGoalId, tasksList, workspaceCommandTasks]);
  const chatCommandCandidates = useMemo(() => {
    if (chatCommandMatch.kind === 'selector') {
      if (chatCommandMatch.resource === 'task') {
        return taskCandidates(chatCommandMatch, commandTasks ?? []);
      }
      if (chatCommandMatch.resource === 'agent') {
        return agentCandidates(chatCommandMatch, capabilities?.chat.agents ?? []);
      }
      if (chatCommandMatch.resource === 'suite') {
        return suiteCandidates(chatCommandMatch, board?.suites ?? []);
      }
    }
    return objectCandidates(chatCommandMatch);
  }, [board, capabilities, chatCommandMatch, commandTasks]);
  const selectedTopic: BoardTopic | null = useMemo(() => {
    if (!board || !selectedGoal) return null;
    return board.topics.find((t) => t.id === selectedGoal.topic_id) ?? null;
  }, [board, selectedGoal]);

  const workspaceLabel = board?.workspace_label || capabilities?.workspace_label || '本地工作区';

  const l3Selection = useMemo(
    () => resolveL3ChatSelection(capabilities?.chat),
    [capabilities],
  );

  const defaultAgentRef = l3Selection.agentRef;
  const defaultAgentLabel = l3Selection.adviserSummary;
  const l3ConfigError = l3Selection.error;

  const capabilitiesLoaded = capabilities !== null;
  const chatSendSupported =
    !capabilitiesLoaded || capabilities.functions.includes('ui.chat.send');
  // 真实派发必须等能力返回：能力未知时绝不向 default 占位偷发
  const workspaceId = board?.workspace?.workspace_id || capabilities?.workspace?.workspace_id;
  const restoration = useWorkbenchChatRestore({
    client, session, projectId: projectView?.projectId, workspaceId, goalId: selectedGoalId,
    agent: defaultAgentRef, chat: currentChat, onRestore: setChatForScope,
    ready: !unavailableGoal && !l3Selection.blocked && !loggingOut &&
      capabilities?.instance_id === session.instance_id && capabilities.functions.includes('ui.chat.get'),
  });
  const canChat = !restoration.pending && capabilitiesLoaded && chatSendSupported && !l3Selection.blocked;
  // 输入框在能力未返回时保持可编辑，用于接收发送意图
  const composerEnabled = !restoration.pending && !unavailableGoal && chatSendSupported && !l3Selection.blocked;
  const canBoardGet = !capabilities || capabilities.functions.includes('ui.board.get');
  const canBoardApply = !capabilities || capabilities.functions.includes('ui.board.apply');
  const canPreview = Boolean(capabilities?.functions?.includes('ui.goals.preview'));
  const canGoalsStart = Boolean(capabilities?.functions?.includes('ui.goals.start'));
  const hasTaskRuntime = Boolean(
    capabilities?.tasks &&
      (capabilities.tasks.execution_available ||
        (capabilities.tasks.mode && capabilities.tasks.mode !== 'none')),
  );
  const canTasksList =
    hasTaskRuntime && Boolean(capabilities?.functions?.includes('ui.tasks.list'));
  const canTasksGet =
    hasTaskRuntime && Boolean(capabilities?.functions?.includes('ui.tasks.get'));
  const canTasksEvents =
    hasTaskRuntime && Boolean(capabilities?.functions?.includes('ui.tasks.events'));
  const canTasksRespond =
    hasTaskRuntime && Boolean(capabilities?.functions?.includes('ui.tasks.respond'));
  const canReadArtifacts =
    hasTaskRuntime && Boolean(capabilities?.functions?.includes('ui.artifacts.get'));

  // 候选变化时回到首项；Esc 收起只在原文与光标都未变时保持
  useEffect(() => {
    setCommandMenuIndex(0);
  }, [chatCommandKey]);

  useEffect(() => {
    if (
      commandMenuDismissed &&
      (commandMenuDismissed.text !== composerText ||
        commandMenuDismissed.cursor !== composerSelectionStart)
    ) {
      setCommandMenuDismissed(null);
    }
  }, [commandMenuDismissed, composerSelectionStart, composerText]);

  // 补全后把真实光标放到插入文本末尾（受控 textarea 默认会跳到末尾）
  useEffect(() => {
    const pending = pendingSelectionRef.current;
    if (pending === null) return;
    pendingSelectionRef.current = null;
    const el = composerInputRef.current;
    if (!el) return;
    el.focus();
    const max = el.value.length;
    const pos = Math.max(0, Math.min(pending, max));
    el.setSelectionRange(pos, pos);
  }, [composerText]);

  // 目标内从看板登记取候选。仅工作区全局查询直接读取全局任务列表。
  useEffect(() => {
    if (
      selectedGoalId !== null ||
      chatCommandMatch.kind !== 'selector' ||
      chatCommandMatch.resource !== 'task' ||
      chatCommandMatch.hasId
    ) {
      setCommandTasks(null);
      setCommandTasksLoading(false);
      return;
    }
    if (!canTasksList) {
      setCommandTasks(null);
      setCommandTasksLoading(false);
      return;
    }
    const ctrl = new AbortController();
    setCommandTasksLoading(true);
    setCommandTasksError('');
    const timer = window.setTimeout(() => {
      client
        .listTasks({ query: chatCommandMatch.query || undefined, limit: 20 }, ctrl.signal)
        .then((out) => {
          if (ctrl.signal.aborted) return;
          if (out.instance_id && out.instance_id !== session.instance_id) {
            setCommandTasks([]);
            setCommandTasksError('任务列表与当前后台实例不一致。');
            return;
          }
          setCommandTasks(out.tasks ?? []);
        })
        .catch((err: unknown) => {
          if (ctrl.signal.aborted) return;
          setCommandTasks([]);
          setCommandTasksError(err instanceof Error ? err.message : '未知错误');
        })
        .finally(() => {
          if (!ctrl.signal.aborted) setCommandTasksLoading(false);
        });
    }, 120);
    return () => {
      window.clearTimeout(timer);
      ctrl.abort();
    };
  }, [canTasksList, chatCommandKey, chatCommandMatch, client, selectedGoalId, session.instance_id]);

  const chatCommandNote = useMemo(() => {
    if (chatCommandMatch.kind === 'help') return chatCommandHelp(chatCommandMatch.resource);
    if (chatCommandMatch.kind === 'unresolved') {
      return `未识别的命令 ${chatCommandMatch.token}：网页未接入该对象，不会发送给聊天模型；Esc 收起并保留草稿。`;
    }
    if (chatCommandMatch.kind === 'selector' && chatCommandMatch.resource === 'task' && !chatCommandMatch.hasId) {
      if (selectedGoalId !== null) return '只列出当前目标登记的任务。';
      if (!canTasksList) return '网页未接入任务执行服务，未读取任务；Esc 收起并保留草稿。';
      if (commandTasksError) return `读取任务候选失败：${commandTasksError}；Esc 收起并保留草稿。`;
      if (commandTasksLoading) return '正在读取后台任务候选…';
    }
    if (chatCommandMatch.kind === 'selector' && chatCommandMatch.hasId) {
      return `已选择 ${commandTokenLabel(chatCommandMatch)}；Enter 只读查看，Esc 收起并保留草稿。`;
    }
    if (
      chatCommandMatch.kind === 'selector' &&
      !chatCommandMatch.resource &&
      !chatCommandMatch.typePrefix
    ) {
      return '选择对象：task / agent / suite；↑↓ 选择，Tab 或 Enter 补全，Esc 收起并保留草稿。';
    }
    return '';
  }, [canTasksList, chatCommandMatch, commandTasksError, commandTasksLoading, selectedGoalId]);

  const applyBoardSafely = useCallback((next: BoardOut) => {
    setBoard((prev) => mergeBoardWithoutLag(prev, next));
  }, []);

  const applyDeliveryReviewBoard = useCallback((next: BoardOut) => {
    applyBoardSafely({ ...next, goals: next.goals.filter(goal =>
      (goal.status !== 'completed' && goal.status !== 'canceled') || goal.id === selectedGoalId) });
  }, [applyBoardSafely, selectedGoalId]);

  const applyTaskDetailSafely = useCallback((next: TaskDetailOut) => {
    setTaskDetails((prev) => {
      const existing = prev[next.task_id] ?? null;
      if (isLaggingTaskDetail(existing, next)) {
        return prev;
      }
      return { ...prev, [next.task_id]: next };
    });
  }, []);

  const handleInstanceMismatch = useCallback(
    (observedInstanceId: string) => {
      // 交接先提交受信客户端会话，React 层的旧作用域随后才退出。
      // 只能忽略旧作用域看到同一已核准新实例的冲突，其他实例仍锁定。
      if (client.isManagedSessionTransition(session.instance_id, observedInstanceId)) {
        return;
      }
      setGoalStartSource(null);
      setReviewSource(null);
      setTopicDialogOpen(false);
      setGoalDialogOpen(false);
      queueControlRef.current.closeDialog();
      queueControlRef.current.pauseAllScopes(
        '检测到后台实例已更换，原待发送队列已暂停并保留，不会发送至新实例。',
      );
      if (pendingCapabilitySendsRef.current.length > 0) {
        const pendingItems = pendingCapabilitySendsRef.current;
        pendingCapabilitySendsRef.current = [];
        setPendingCapabilitySends([]);
        restorePendingCapabilitySends(
          pendingItems,
          '检测到后台实例已更换，待核实消息已保留在原目标输入框，未自动发送。',
        );
      }
      abortInFlightRequests('logout');
      client.invalidateForBackendChanged(
        `检测到后台实例已更换（期望 ${session.instance_id}，实际返回 ${observedInstanceId}），旧页面已停止提交，请重新加载页面。`,
      );
    },
    [abortInFlightRequests, client, restorePendingCapabilitySends, session.instance_id],
  );

  const liveSyncRunnerRef = useRef<
    (options?: { forceTaskGet?: boolean; forceBoardGet?: boolean }) => Promise<{
      board: BoardOut | null;
      taskDetail: TaskDetailOut | null;
      events: Array<{ seq: number; run: string; epoch: number; kind: string; text: string; at: string }>;
      instanceMismatch: boolean;
    }>
  >(async () => ({ board: null, taskDetail: null, events: [], instanceMismatch: false }));

  const runReadOnlySyncFromRef = useCallback(
    (options?: { forceTaskGet?: boolean; forceBoardGet?: boolean }) =>
      liveSyncRunnerRef.current(options),
    [],
  );

  const approval = useApprovalController({
    client,
    sessionInstanceId: session.instance_id,
    canTasksGet,
    canTasksEvents,
    canTasksRespond,
    liveGoal: selectedGoal,
    liveTaskDetail: taskDetail,
    canReadTask,
    onTaskDetailUpdate: applyTaskDetailSafely,
    onReadOnlySync: runReadOnlySyncFromRef,
    onNotice: setStatusNotice,
    onInstanceMismatch: handleInstanceMismatch,
  });

  const configRevision =
    board?.workspace?.config_revision || capabilities?.workspace?.config_revision || '';
  const boardTopics = board?.topics ?? EMPTY_BOARD_TOPICS;

  const [focusQuestionAnswerOnOpen, setFocusQuestionAnswerOnOpen] = useState(false);
  const question = useQuestionController({
    client,
    sessionInstanceId: session.instance_id,
    workspaceId,
    canBoardApply,
    liveGoal: selectedGoal,
    onBoardUpdate: applyBoardSafely,
    onReadOnlySync: runReadOnlySyncFromRef,
    onNotice: setStatusNotice,
    onInstanceMismatch: handleInstanceMismatch,
  });

  const handleInteractionGoalRevisionAdvanced = useCallback(() => {
    if (canBoardGet) {
      void runReadOnlySyncFromRef({ forceTaskGet: false, forceBoardGet: true });
    }
  }, [canBoardGet, runReadOnlySyncFromRef]);

  const interaction = useInteractionController({
    client,
    sessionInstanceId: session.instance_id,
    workspaceId,
    capabilities,
    liveGoal: selectedGoal,
    inspectorVisible,
    pollIntervalMs: livePollIntervalMs,
    onNotice: setStatusNotice,
    onInstanceMismatch: handleInstanceMismatch,
    onGoalRevisionAdvanced: handleInteractionGoalRevisionAdvanced,
  });

  const handleOpenInteractionTools = useCallback(() => {
    openInspector('workbench-interaction-tools');
  }, [openInspector]);

  const handleViewDelivery = useCallback(() => {
    openInspector('workbench-delivery-evidence');
  }, [openInspector]);

  const handleViewRun = useCallback((event?: React.MouseEvent<HTMLButtonElement>) => {
    openInspector('workbench-task-progress', undefined, event?.currentTarget);
  }, [openInspector]);

  const currentPendingQuestion = selectedGoal?.pending_question ?? null;

  const pendingApprovalTarget = useMemo(
    () => resolvePendingApprovalTarget(selectedGoal, taskDetail, taskDetailById),
    [selectedGoal, taskDetail, taskDetailById],
  );

  const currentPendingApproval = pendingApprovalTarget?.approvalRef ?? null;

  const currentApprovalScope = useMemo(() => {
    if (!pendingApprovalTarget) return null;
    return describeApprovalScope(
      pendingApprovalTarget.matchedTaskDetail,
      pendingApprovalTarget.matchedPerm ?? {
        permission_ref: pendingApprovalTarget.approvalRef.permission_ref,
        run: pendingApprovalTarget.approvalRef.run,
        grant_epoch: pendingApprovalTarget.approvalRef.grant_epoch,
        purpose: pendingApprovalTarget.approvalRef.purpose,
      },
      selectedGoal,
    );
  }, [pendingApprovalTarget, selectedGoal]);

  const goalStartOpen = goalStartSource !== null;
  const isChatRunning =
    currentChat?.stage === 'starting' || currentChat?.stage === 'responding';
  const showTurnProgress = Boolean(currentTurnKey && !currentChat?.budget?.needs_confirmation &&
    (isChatRunning || (!sendingChat && currentChat?.stage)));
  const turnDetailsOpen = showTurnProgress && chatDetail?.kind === 'progress' &&
    chatDetail.turnKey === currentTurnKey;
  useEffect(() => {
    if (chatDetailSelection && !detailEntry && !turnDetailsOpen) closeChatDetail();
  }, [chatDetailSelection, closeChatDetail, detailEntry, turnDetailsOpen]);
  const currentGoalOffer = (currentChat as ChatOutWithOffer | null)?.goal_offer ?? null;
  const boundGoalOffer = currentChat?.instance_id === session.instance_id &&
    isCurrentGoalOffer(currentGoalOffer, selectedGoal) ? currentGoalOffer : null;
  const currentOfferKey = currentGoalOffer?.offer_id || currentChat?.work_offer_id || '';

  budgetBeforeAutoOpenRef.current = (kind: TaskBudgetDialogKind) => {
    closeOtherDialogsRef.current(TASK_BUDGET_DIALOG_KIND[kind]);
  };

  // T67/T71 运行中补充要求与换模型：只走 ui.tasks.steer.*，保留原输入，未知结果核对不重发
  const handleReadOnlyProgressCheck = useCallback(async () => {
    await runReadOnlySyncFromRef({ forceTaskGet: true, forceBoardGet: true });
  }, [runReadOnlySyncFromRef]);

  const steer = useTaskSteerController({
    client,
    sessionInstanceId: session.instance_id,
    capabilities,
    scopeKey: currentScopeKey,
    activeTaskId,
    taskDetail,
    canReadTask,
    workspaceId: workspaceId ?? '',
    workspaceLabel,
    configRevision: capabilities?.workspace?.config_revision ?? '',
    goalId: selectedGoal?.id ?? '',
    goalTitle: selectedGoal?.title ?? '',
    onTaskDetailUpdate: applyTaskDetailSafely,
    onReadOnlyProgressCheck: handleReadOnlyProgressCheck,
    onNotice: setStatusNotice,
    onInstanceMismatch: handleInstanceMismatch,
  });

  // 受管任务预算（T69/T70/T71）：只读轮询 ui.task_budget.get，提醒仅按后端 AllowedActions 处理
  const budget = useTaskBudgetController({
    client,
    sessionInstanceId: session.instance_id,
    capabilities,
    scopeKey: currentScopeKey,
    activeTaskId: selectedGoalId !== null && canTasksGet && !taskDetail ? null : activeTaskId,
    taskDetail,
    workspaceId: workspaceId ?? '',
    workspaceRef: taskDetail?.workspace_ref ?? '',
    goalId: selectedGoal?.id ?? '',
    pollIntervalMs: livePollIntervalMs,
    otherBlockingDialogOpen:
      approval.open ||
      question.open ||
      goalStartOpen ||
      Boolean(reviewSource) ||
      interaction.anyDialogOpen ||
      presalesDialogOpen ||
      presalesWorkflowDialogOpen ||
      steer.open ||
      steer.reviewOpen,
    otherDialogOpenRef: queueDialogOpenRef,
    onBeforeAutoOpenRef: budgetBeforeAutoOpenRef,
    onTaskDetailUpdate: applyTaskDetailSafely,
    onNotice: setStatusNotice,
    onInstanceMismatch: handleInstanceMismatch,
  });

  const otherDialogOpen =
    topicDialogOpen ||
    goalDialogOpen ||
    goalStartOpen ||
    Boolean(reviewSource) ||
    presalesDialogOpen ||
    presalesWorkflowDialogOpen ||
    approval.open ||
    question.open ||
    interaction.anyDialogOpen ||
    budget.dialog !== null ||
    steer.open ||
    steer.reviewOpen;

  const handleOpenExclusiveQueueDialog = useCallback(() => {
    closeOtherDialogsRef.current('queue');
  }, []);

  const handleQueueDispatch = useCallback(
    (
      text: string,
      opts: { commandId: string; fromQueue: boolean; agentRef: string; conversationRef: string },
    ) => dispatchChatRef.current(text, opts),
    [],
  );

  const handleDraftQuestionChatUpdate = useCallback(
    (out: ChatOut) => {
      setChatForScope(currentScopeKey, out);
      if (out.conversation_ref) {
        queueControlRef.current.bindConversationRef(
          currentScopeKey,
          scopeGenRef.current,
          out.conversation_ref,
        );
      }
    },
    [currentScopeKey, setChatForScope],
  );

  const handleDraftQuestionPauseQueue = useCallback((scopeKey: string, reason: string) => {
    queueControlRef.current.pauseScope(scopeKey, reason);
  }, []);

  // T68 对话内草稿期 ask_user：独立答题控件，回答只恢复原对话步骤，不授权、不代替审批。
  const proposalAdviser = proposalAdvisers.current.get(currentScopeKey);
  const draftQuestionAgent = proposalAdviser?.csrf === session.csrf &&
    proposalAdviser.conversation === currentChat?.conversation_ref ? proposalAdviser.agent : defaultAgentRef;
  const draftQuestion = useDraftQuestion({
    client,
    sessionInstanceId: session.instance_id,
    workspaceId: workspaceId ?? '',
    scopeKey: currentScopeKey,
    conversationRef: currentChat?.conversation_ref ?? '',
    agentRef: draftQuestionAgent,
    chat: currentChat,
    goalId: selectedGoalId,
    canChat,
    chatSending: sendingChat,
    onChatUpdate: handleDraftQuestionChatUpdate,
    onNotice: setStatusNotice,
    onPauseQueue: handleDraftQuestionPauseQueue,
    onInstanceMismatch: handleInstanceMismatch,
  });

  const chatQueue = useChatQueue({
    sessionInstanceId: session.instance_id,
    sessionKey: `${session.instance_id}:${session.csrf}:${session.expires_at}`,
    currentScopeKey,
    scopeGenRef,
    defaultAgentRef,
    canChat,
    sendingChat,
    isChatRunning,
    inFlightChatRef,
    currentChat,
    chatByScopeRef,
    composerText,
    draftByScopeRef,
    hasUncertain: currentUncertain !== null || draftQuestion.uncertain !== null,
    hasPendingQuestion: Boolean(currentPendingQuestion || draftQuestion.blocksQueue),
    hasPendingApproval: Boolean(currentPendingApproval || interaction.pendingProposals.length > 0),
    hasBudgetConfirmation: Boolean(
      currentChat?.budget?.needs_confirmation || draftQuestion.budgetQuote?.needs_confirmation,
    ),
    currentOfferKey,
    otherDialogOpen: otherDialogOpen || presalesConsultationOpen,
    blockingDialogOpen:
      presalesConsultationOpen ||
      approval.open ||
      question.open ||
      goalStartOpen ||
      interaction.approvalOpen ||
      budget.dialog === 'alert',
    activeDrawerOpen: activeDrawer !== null,
    composerInputRef,
    onOpenExclusiveDialog: handleOpenExclusiveQueueDialog,
    setComposerTextForScope,
    onDispatchMessage: handleQueueDispatch,
    onNotice: setStatusNotice,
  });

  useEffect(() => {
    if (!chatQueue.dialogOpen) setEditQueueHead(false);
  }, [chatQueue.dialogOpen]);

  queueControlRef.current = {
    pauseScope: chatQueue.pauseScope,
    pauseAllScopes: chatQueue.pauseAllScopes,
    bindConversationRef: chatQueue.bindConversationRef,
    closeDialog: chatQueue.closeDialog,
  };
  queueDialogOpenRef.current = chatQueue.dialogOpen;

  const hasPendingItem = Boolean(
    selectedGoal?.pending_question ||
      currentPendingApproval ||
      board?.goals.some((g) => Boolean(g.pending_question || g.current_task?.pending_approval)),
  );

  // 看板发现跟随仅服务于“尚未选中目标 / 看板为空 / 整体看板空闲”的发现场景；
  // 已选中且仍有活跃目标时关闭，避免工具区同修订只读跟随触发冗余看板读取。
  const boardFollowEnabled = Boolean(
    !selectedGoal || !board || board.goals.length === 0 || board.summary.active_goal_count === 0,
  );

  const { taskEvents, eventTailRevision, eventsError, archivedEvents, archivedBeforeSeq, runReadOnlySyncStep } =
    useTaskLiveSync({
    client,
    sessionInstanceId: session.instance_id,
    scopeKey: currentScopeKey,
    activeTaskId,
    taskDetail,
    canBoardGet,
    canTasksGet,
    canTasksEvents,
    hasPendingItem,
    hasOpenPendingDialog:
      approval.open ||
      question.open ||
      goalStartOpen ||
      presalesWorkflowDialogOpen ||
      interaction.anyDialogOpen ||
      budget.dialog === 'alert' ||
      (budget.dialog === 'detail' &&
        Boolean(activeTaskId && !isTaskTerminalStage(taskDetail?.stage))) ||
      steer.open ||
      steer.reviewOpen,
    pollIntervalMs: livePollIntervalMs,
    idleBoardPollIntervalMs: livePollIntervalMs,
    boardFollowPaused: handoffPaused,
    boardFollowEnabled,
    onTaskDetailUpdate: applyTaskDetailSafely,
    acceptsTaskDetail: detail => matchesTaskScope(detail, detail.task_id, session.instance_id, selectedGoalId),
    onBoardUpdate: applyBoardSafely,
    onInstanceMismatch: handleInstanceMismatch,
  });

  useEffect(() => {
    liveSyncRunnerRef.current = (options) => {
      const ctrl = createController();
      return runReadOnlySyncStep(ctrl.signal, options).finally(() => {
        releaseController(ctrl);
      });
    };
  }, [createController, releaseController, runReadOnlySyncStep]);

  const anyDialogOpen = l2DrilldownOpen || otherDialogOpen || chatQueue.dialogOpen || Boolean(detailEntry) || turnDetailsOpen;

  useModalDrawer({
    open: activeDrawer === 'nav',
    containerRef: sidebarRef,
    onClose: closeNavDrawer,
    restoreFocusRef: navTriggerRef,
    suspended: anyDialogOpen || Boolean(trash?.dialog),
  });

  useModalDrawer({
    open: activeDrawer === 'inspector',
    containerRef: inspectorRef,
    onClose: closeInspectorDrawer,
    restoreFocusRef: inspectorReturnFocusRef,
    suspended: anyDialogOpen || Boolean(trash?.dialog),
  });

  useEffect(() => {
    if (activeDrawer !== 'inspector' || !activeInspector?.section) return;
    const section = inspectorRef.current?.querySelector<HTMLElement>(`#${activeInspector.section}`);
    if (section instanceof HTMLDetailsElement) {
      section.open = true;
      section.querySelector('summary')?.focus({ preventScroll: true });
    } else {
      section?.focus({ preventScroll: true });
    }
    section?.scrollIntoView?.({ block: 'start' });
  }, [activeDrawer, activeInspector, selectedGoal?.id]);

  const closeOtherDialogs = useCallback(
    (except?: ActiveWorkbenchDialog) => {
      closeChatDetail();
      if (except !== 'topic') {
        topicCommandRef.current = null;
        setTopicDialogOpen(false);
      }
      if (except !== 'goal') {
        goalCommandRef.current = null;
        setGoalDialogOpen(false);
      }
      if (except !== 'goalStart') {
        setGoalStartSource(null);
      }
      if (except !== 'queue') {
        chatQueue.closeDialog();
      }
      if (except !== 'approval' && approval.open) {
        approval.closeApproval();
      }
      if (except !== 'question' && question.open) {
        question.closeQuestion();
      }
      if (except !== 'interactionApproval' && interaction.approvalOpen) {
        interaction.closeApprovalDialog();
      }
      if (except !== 'interactionGrant' && interaction.grantDialogOpen) {
        interaction.closeGrantDialog();
      }
      if (except !== 'interactionRevoke' && interaction.revokeOpen) {
        interaction.closeRevokeDialog();
      }
      if (except !== 'interactionPropose' && interaction.proposeDialogOpen) {
        interaction.closeProposeDialog();
      }
      if (except !== 'interactionReceipt' && interaction.receiptOpen) {
        interaction.closeReceiptDialog();
      }
      if (budget.dialog !== null && !except?.startsWith('budget')) {
        budget.closeDialog();
      }
      if (except !== 'steer' && steer.open) {
        steer.closeDialog();
      }
      if (except !== 'steerReview' && steer.reviewOpen) {
        steer.closeReview();
      }
    },
    [approval, budget, chatQueue, closeChatDetail, interaction, question, steer],
  );
  closeOtherDialogsRef.current = closeOtherDialogs;

  const guardedSteer = useMemo(
    () => ({
      ...steer,
      openCreate: (initialAddition?: string) => {
        closeOtherDialogs('steer');
        steer.openCreate(initialAddition);
      },
      openEdit: (pending: NonNullable<NonNullable<TaskDetailOut['steer']>['pending']>) => {
        closeOtherDialogs('steer');
        steer.openEdit(pending);
      },
      openCancel: (pending: NonNullable<NonNullable<TaskDetailOut['steer']>['pending']>) => {
        closeOtherDialogs('steer');
        steer.openCancel(pending);
      },
      openReview: (options?: {
        taskId?: string;
        initialAction?: 'reverify' | 'approve' | 'reject';
      }) => {
        if (options?.taskId && !canReadTask(options.taskId)) return;
        closeOtherDialogs('steerReview');
        steer.openReview(options);
      },
    }),
    [canReadTask, closeOtherDialogs, steer],
  );

  const guardedInteraction = useMemo(
    () => ({
      ...interaction,
      openApprovalDialog: (proposal: InteractionProposal) => {
        if (!selectedGoal || proposal.goal_id !== selectedGoal.id) {
          return;
        }
        closeOtherDialogs('interactionApproval');
        interaction.openApprovalDialog(proposal);
      },
      openGrantDialog: (defaultDriverId = '') => {
        closeOtherDialogs('interactionGrant');
        interaction.openGrantDialog(defaultDriverId);
      },
      openRevokeDialog: (grant: InteractionGrant) => {
        closeOtherDialogs('interactionRevoke');
        interaction.openRevokeDialog(grant);
      },
      openProposeDialog: (defaultDriverId = '') => {
        closeOtherDialogs('interactionPropose');
        interaction.openProposeDialog(defaultDriverId);
      },
      openReceiptDialog: (receipt: InteractionReceipt) => {
        closeOtherDialogs('interactionReceipt');
        interaction.openReceiptDialog(receipt);
      },
      refresh: () => {
        if (canBoardGet || (activeTaskId && canTasksGet)) {
          void runReadOnlySyncFromRef({
            forceTaskGet: Boolean(activeTaskId),
            forceBoardGet: canBoardGet,
          });
        }
        return interaction.refresh();
      },
    }),
    [
      activeTaskId,
      canBoardGet,
      canTasksGet,
      closeOtherDialogs,
      interaction,
      runReadOnlySyncFromRef,
      selectedGoal,
    ],
  );

  const effectivePendingBridge: T55PendingBridge = useMemo(
    () => ({
      onOpenQuestion:
        pendingBridge?.onOpenQuestion ??
        ((goal, q) => {
          setFocusQuestionAnswerOnOpen(false);
          closeOtherDialogs('question');
          question.openQuestion(goal, q);
        }),
      onOpenApproval:
        pendingBridge?.onOpenApproval ??
        ((goal, approvalRef, detail, taskId) => {
          if (
            isSteerAcceptanceReviewApproval(approvalRef) ||
            detail?.stage === 'pending_review' ||
            goal.current_task?.stage === 'pending_review' ||
            goal.current_task?.status === 'pending_review'
          ) {
            guardedSteer.openReview({
              taskId: taskId || detail?.task_id || goal.current_task?.task_id,
            });
            return;
          }
          closeOtherDialogs('approval');
          approval.openApproval(goal, approvalRef, detail, taskId);
        }),
    }),
    [
      pendingBridge?.onOpenQuestion,
      pendingBridge?.onOpenApproval,
      closeOtherDialogs,
      question,
      approval,
      guardedSteer,
    ],
  );

  const [questionTarget, setQuestionTarget] = useState(() =>
    projectView?.questionId && projectView.goalId
      ? { goalId: projectView.goalId, questionId: projectView.questionId }
      : null,
  );
  useEffect(() => {
    if (!questionTarget || selectedGoal?.id !== questionTarget.goalId) return;
    setQuestionTarget(null);
    if (currentPendingQuestion?.id === questionTarget.questionId) {
      effectivePendingBridge.onOpenQuestion?.(selectedGoal, currentPendingQuestion);
    }
  }, [questionTarget, selectedGoal, currentPendingQuestion, effectivePendingBridge]);

  const refreshBoard = useCallback(
    async (goalIdToKeep?: string | null) => {
      if (!canBoardGet) return;
      const ctrl = createController();
      const gen = scopeGenRef.current;
      setBoardLoading(true);
      setBoardError('');
      try {
        let out = await client.getBoard({}, ctrl.signal);
        if (ctrl.signal.aborted || gen !== scopeGenRef.current) return;
        if (out.instance_id && session.instance_id && out.instance_id !== session.instance_id) {
          handleInstanceMismatch(out.instance_id);
          return;
        }
        const goalId = goalIdToKeep ?? selectedGoalId;
        if (goalId && !out.goals.some(goal => goal.id === goalId)) {
          const closed = await client.getBoard({ goal_id: goalId, include_closed: true }, ctrl.signal);
          if (ctrl.signal.aborted || gen !== scopeGenRef.current) return;
          if (closed.instance_id !== out.instance_id) {
            handleInstanceMismatch(closed.instance_id);
            return;
          }
          const accepted = closed.goals.find(goal =>
            goal.id === goalId && currentReviewDelivery(goal)?.review?.status === 'accepted');
          if (accepted) out = { ...out, goals: [...out.goals, accepted] };
        }
        applyBoardSafely(out);
        if (goalIdToKeep !== undefined) {
          setSelectedGoalId(
            goalIdToKeep && out.goals.some((g) => g.id === goalIdToKeep) ? goalIdToKeep : null,
          );
        } else if (autoFocusPendingGoalRef.current) {
          autoFocusPendingGoalRef.current = false;
          const hasHomeDraft = Boolean(draftByScopeRef.current.__initial__?.trim());
          if (!selectedGoalId && !hasHomeDraft && !anyDialogOpen) {
            const candidate =
              out.goals.find((g) => Boolean(g.current_task?.pending_approval)) ??
              out.goals.find((g) =>
                Boolean(g.current_task?.task_id && !isTaskTerminalStage(g.current_task.stage)),
              );
            if (candidate) {
              setSelectedGoalId(candidate.id);
            }
          }
        }
      } catch (err: unknown) {
        if (ctrl.signal.aborted || gen !== scopeGenRef.current) return;
        setBoardError(err instanceof Error ? err.message : '加载目标簿失败。');
      } finally {
        releaseController(ctrl);
        if (gen === scopeGenRef.current) {
          setBoardLoading(false);
        }
      }
    },
    [
      anyDialogOpen,
      applyBoardSafely,
      canBoardGet,
      client,
      createController,
      handleInstanceMismatch,
      releaseController,
      selectedGoalId,
      session.instance_id,
    ],
  );

  // 受控交接后的跨实例隔离清理：完整保留原对话记录视图与全部草稿，
  // 但强制剥离旧实例的 conversation_ref、command_id、旧提议、旧预览、旧任务、旧审批与旧工具授权状态。
  const applyManagedSessionTransition = useCallback(
    (nextSession: WebSessionOut, options: {
      switchedToManaged: boolean;
      notice: string;
      keepGoalStart?: boolean;
    }) => {
      abortInFlightRequests('handoff');
      closeOtherDialogs(options.keepGoalStart ? 'goalStart' : undefined);
      queueControlRef.current.closeDialog();
      queueControlRef.current.pauseAllScopes(
        '已切换执行服务，原待发送队列已暂停并保留，不会跨实例派发。',
      );
      approval.resetOnScopeOrLogout();
      question.resetOnScopeOrLogout();
      setQuestionTarget(null);
      interaction.resetOnScopeOrLogout();

      // 保留对话历史只读转录供参考，但彻底剥离跨实例不可复用的引用与提议
      const sanitizedChats: Record<string, ChatOut> = {};
      for (const [scopeKey, chat] of Object.entries(chatByScopeRef.current)) {
        sanitizedChats[scopeKey] = {
          ...chat,
          instance_id: nextSession.instance_id,
          conversation_ref: '',
          stage: 'idle',
          last_command_id: '',
          work_offer_id: '',
          error: '',
          activity: undefined,
          usage: undefined,
          goal_offer: null,
          draft_question: null,
        };
      }
      chatByScopeRef.current = sanitizedChats;
      setChatByScope(sanitizedChats);
      uncertainByScopeRef.current = {};
      setUncertainByScope({});

      setPreview(null);
      setPreviewError('');
      if (!options.keepGoalStart) setGoalStartSource(null);
      setFocusedTaskId(null);
      setTaskDetails({});
      setBoard(null);
      if (pendingCapabilitySendsRef.current.length > 0) {
        const pendingItems = pendingCapabilitySendsRef.current;
        pendingCapabilitySendsRef.current = [];
        setPendingCapabilitySends([]);
        restorePendingCapabilitySends(
          pendingItems,
          '后台实例已更换，待核实消息已保留在原目标输入框，未自动发送。',
        );
      }
      setCapabilities(null);
      setCapError('');
      setHandoffError('');
      setHandoffHint(nextSession.handoff ?? null);
      setHandoffPaused(nextSession.handoff?.state === 'paused');
      autoFocusPendingGoalRef.current = options.switchedToManaged;
      setStatusNotice(options.notice);
      onSessionTransition?.(nextSession);
    },
    [
      abortInFlightRequests,
      approval,
      closeOtherDialogs,
      interaction,
      onSessionTransition,
      question,
      restorePendingCapabilitySends,
    ],
  );

  const performManagedHandoff = useCallback(
    async (
      options: { expectedInstanceId?: string; expectedConfigRevision?: string; manual?: boolean } = {},
    ) => {
      if (handoffInFlightRef.current || reviewFenceRef.current || (!options.manual && proposalTurns.current.has(currentScopeKey))) return;
      if (!onSessionTransition) return;
      handoffInFlightRef.current = true;
      setHandoffBusy(true);
      if (options.manual) {
        setHandoffError('');
        setHandoffPaused(false);
      }
      const ctrl = createSessionController();
      try {
        const out = await client.handoffToManaged(
          {
            expectedInstanceId: options.expectedInstanceId,
            expectedConfigRevision: options.expectedConfigRevision,
          },
          ctrl.signal,
        );
        if (ctrl.signal.aborted) return;
        const nextSession: WebSessionOut = {
          csrf: out.csrf,
          expires_at: out.expires_at,
          instance_id: out.instance_id,
          handoff: out.handoff,
        };
        if (out.switched || out.instance_id !== session.instance_id) {
          applyManagedSessionTransition(nextSession, {
            switchedToManaged: true,
            notice: `已受控切换至同工程受管执行服务（实例 ${out.instance_id}），原对话与草稿已保留，旧实例待确认与提议已隔离。`,
          });
        } else {
          setHandoffHint(out.handoff ?? null);
          setHandoffPaused(false);
          setHandoffError('');
          onSessionTransition(nextSession);
        }
      } catch (err: unknown) {
        if (ctrl.signal.aborted) return;
        if (isAuthExpiredError(err) || isBackendChangedError(err)) {
          return;
        }
        setHandoffError(
          err instanceof Error
            ? `同工程受管交接失败（已保留原对话与草稿）：${err.message}`
            : '同工程受管交接失败，已保留原对话与草稿，可重试或继续咨询。',
        );
      } finally {
        releaseSessionController(ctrl);
        handoffInFlightRef.current = false;
        setHandoffBusy(false);
      }
    },
    [
      applyManagedSessionTransition,
      client,
      createSessionController,
      currentScopeKey,
      onSessionTransition,
      releaseSessionController,
      session.instance_id,
    ],
  );

  const handleRevokeManagedHandoff = useCallback(async () => {
    if (handoffInFlightRef.current) return;
    if (!onSessionTransition) return;
    handoffInFlightRef.current = true;
    setHandoffBusy(true);
    setHandoffError('');
    const ctrl = createSessionController();
    try {
      const out = await client.revokeManagedHandoff(ctrl.signal);
      if (ctrl.signal.aborted) return;
      const nextSession: WebSessionOut = {
        csrf: out.csrf,
        expires_at: out.expires_at,
        instance_id: out.instance_id,
        handoff: out.handoff,
      };
      if (out.switched || out.instance_id !== session.instance_id) {
        applyManagedSessionTransition(nextSession, {
          switchedToManaged: false,
          notice: '已撤回至普通临时服务并暂停自动切换，原对话与草稿已保留。',
        });
      } else {
        setHandoffHint(out.handoff ?? null);
        setHandoffPaused(true);
        setStatusNotice('已暂停自动切换至受管执行服务，保留当前基础咨询模式。');
        onSessionTransition(nextSession);
      }
    } catch (err: unknown) {
      if (ctrl.signal.aborted) return;
      if (isAuthExpiredError(err) || isBackendChangedError(err)) {
        return;
      }
      setHandoffError(
        err instanceof Error ? `撤回受管交接失败：${err.message}` : '撤回受管交接失败，请重试。',
      );
    } finally {
      releaseSessionController(ctrl);
      handoffInFlightRef.current = false;
      setHandoffBusy(false);
    }
  }, [
    applyManagedSessionTransition,
    client,
    createSessionController,
    onSessionTransition,
    releaseSessionController,
    session.instance_id,
  ]);

  // 能力读取失败后的显式重试：在当前窗口重跑读取，不需要刷新页面
  const handleRetryCapabilities = useCallback(() => {
    setCapError('');
    setCapabilityRetrySeq((seq) => seq + 1);
  }, []);

  // 初始化加载能力（会话级，受管交接更换实例后重新拉取）与目标簿
  useEffect(() => {
    const ctrl = createSessionController();

    client
      .getCapabilities(ctrl.signal)
      .then((cap) => {
        if (ctrl.signal.aborted) return;
        if (cap.instance_id && session.instance_id && cap.instance_id !== session.instance_id) {
          handleInstanceMismatch(cap.instance_id);
          return;
        }
        setCapabilities(cap);
        setCapError('');
        // 重试成功后清除过期的能力失败提示，避免恢复后仍显示“能力不可用”
        setChatErrorByScope((prev) => {
          let changed = false;
          const next: Record<string, string> = {};
          for (const [scopeKey, message] of Object.entries(prev)) {
            if (message.includes('读取顾问能力失败')) {
              changed = true;
              continue;
            }
            next[scopeKey] = message;
          }
          return changed ? next : prev;
        });
      })
      .catch((err: unknown) => {
        if (ctrl.signal.aborted) return;
        // 能力未知时继续使用旧能力或向 default 占位发送都可能错投；明确进入不可外发状态，
        // 但保留输入框与待核实正文，并提供当前窗口内可用的重试入口。
        setCapabilities(null);
        setCapError(
          err instanceof Error
            ? `读取顾问能力失败，消息暂不能发送：${err.message}；正文已保留，可点击“重试读取能力”。`
            : '读取顾问能力失败，消息暂不能发送；正文已保留，可点击“重试读取能力”。',
        );
        const pendingItems = pendingCapabilitySendsRef.current;
        if (pendingItems.length > 0) {
          pendingCapabilitySendsRef.current = [];
          setPendingCapabilitySends([]);
          restorePendingCapabilitySends(
            pendingItems,
            '读取顾问能力失败，待核实消息已保留在输入框，未自动发送；请重试读取能力后再发送。',
          );
        }
      })
      .finally(() => {
        releaseSessionController(ctrl);
      });

    return () => {
      ctrl.abort();
      releaseSessionController(ctrl);
    };
  }, [
    capabilityRetrySeq,
    client,
    createSessionController,
    handleInstanceMismatch,
    releaseSessionController,
    restorePendingCapabilitySends,
    session.instance_id,
  ]);

  // 当页面通过 /web/session 初始化即发现同工程受管服务已就绪且用户未暂停时，立即执行一次受控交接
  useEffect(() => {
    if (!onSessionTransition || handoffPaused || reviewSource || creationInstruction.current || handoffInFlightRef.current) return;
    if (
      session.handoff?.state === 'ready' &&
      session.handoff.target_instance_id &&
      session.handoff.target_instance_id !== session.instance_id
    ) {
      const attemptKey = `${session.instance_id}->${session.handoff.target_instance_id}:${session.handoff.config_revision ?? ''}`;
      if (lastAutoAttemptKeyRef.current === attemptKey) return;
      lastAutoAttemptKeyRef.current = attemptKey;
      void performManagedHandoff({
        expectedInstanceId: session.handoff.target_instance_id,
        expectedConfigRevision: session.handoff.config_revision,
      });
    }
  }, [
    handoffPaused,
    reviewSource,
    onSessionTransition,
    performManagedHandoff,
    session.handoff,
    session.instance_id,
  ]);

  // 未受管临时服务下的轻量串行可见性感知探测（只调 /web/session，不污染 /web/api 统计，
  // 检测到同工程已核验受管实例后执行显式受控交接；不可见标签页自动停轮询）
  const shouldProbeManagedHandoff = Boolean(
    onSessionTransition &&
      !handoffPaused &&
      !reviewSource &&
      !creationInstruction.current &&
      !probeDisabledRef.current &&
      session.handoff?.state !== 'active' &&
      capabilities !== null &&
      !capabilities.tasks?.execution_available,
  );

  useEffect(() => {
    if (!shouldProbeManagedHandoff) {
      return;
    }

    const probeIntervalMs = Math.min(Math.max(livePollIntervalMs ?? 2000, 300), 2500);
    let cancelled = false;
    let timer: number | undefined;
    let activeCtrl: AbortController | null = null;

    const runProbe = async () => {
      if (cancelled || handoffInFlightRef.current || probeDisabledRef.current) {
        return;
      }
      if (typeof document !== 'undefined' && document.visibilityState === 'hidden') {
        return;
      }
      if (inFlightChatRef.current) {
        return;
      }
      const ctrl = new AbortController();
      activeCtrl = ctrl;
      try {
        const res = await client.probeSession(ctrl.signal);
        if (cancelled || ctrl.signal.aborted) return;
        const hint = res.handoff ?? null;
        if (!hint) {
          // 后台未提供 handoff 提示（非共享临时模式），停止后续探测
          probeDisabledRef.current = true;
          return;
        }
        setHandoffHint(hint);
        if (hint.state === 'paused') {
          setHandoffPaused(true);
          return;
        }
        if (
          hint.state === 'ready' &&
          hint.target_instance_id &&
          hint.target_instance_id !== session.instance_id
        ) {
          const attemptKey = `${session.instance_id}->${hint.target_instance_id}:${hint.config_revision ?? ''}`;
          if (lastAutoAttemptKeyRef.current !== attemptKey) {
            lastAutoAttemptKeyRef.current = attemptKey;
            await performManagedHandoff({
              expectedInstanceId: hint.target_instance_id,
              expectedConfigRevision: hint.config_revision,
            });
          }
          return;
        }
        if (hint.state === 'error' && hint.reason) {
          setHandoffError(hint.reason);
        } else if (hint.state === 'none') {
          setHandoffError('');
        }
      } catch (err: unknown) {
        if (cancelled || ctrl.signal.aborted) return;
        if (isAuthExpiredError(err) || isBackendChangedError(err)) {
          return;
        }
        if (err instanceof WebAPIError && (err.status === 404 || err.status === 405)) {
          probeDisabledRef.current = true;
        }
      } finally {
        if (activeCtrl === ctrl) {
          activeCtrl = null;
        }
      }
    };

    const scheduleNext = () => {
      if (cancelled || probeDisabledRef.current) return;
      if (typeof document !== 'undefined' && document.visibilityState === 'hidden') {
        return;
      }
      timer = window.setTimeout(() => {
        if (cancelled) return;
        void runProbe().finally(() => {
          scheduleNext();
        });
      }, probeIntervalMs);
    };

    const handleVisibilityChange = () => {
      if (cancelled) return;
      if (typeof document !== 'undefined' && document.visibilityState === 'hidden') {
        if (timer !== undefined) {
          window.clearTimeout(timer);
          timer = undefined;
        }
        return;
      }
      if (timer !== undefined) {
        window.clearTimeout(timer);
        timer = undefined;
      }
      void runProbe().finally(() => {
        scheduleNext();
      });
    };

    scheduleNext();
    if (typeof document !== 'undefined') {
      document.addEventListener('visibilitychange', handleVisibilityChange);
    }

    return () => {
      cancelled = true;
      if (timer !== undefined) {
        window.clearTimeout(timer);
      }
      activeCtrl?.abort();
      if (typeof document !== 'undefined') {
        document.removeEventListener('visibilitychange', handleVisibilityChange);
      }
    };
  }, [
    client,
    livePollIntervalMs,
    performManagedHandoff,
    session.instance_id,
    shouldProbeManagedHandoff,
  ]);

  useEffect(() => {
    void refreshBoard();
  }, [refreshBoard]);

  // 切换目标时：保留原目标队列（暂停）与在途未确认命令、中止旧请求并复位加载态，隔离新目标视图
  const handleSelectGoal = useCallback(
    (goalId: string | null) => {
      setNewTopicId(undefined);
      if (goalId === selectedGoalId) {
        setNarrowNavOpen(false);
        return;
      }
      const prevScopeKey = selectedGoalId ?? '__initial__';
      const hadInFlight = inFlightChatRef.current !== null;
      const hadQueued = chatQueue.hasItemsInScope(prevScopeKey);
      const pendingForPrev = pendingCapabilitySendsRef.current.filter(
        (item) => item.scopeKey === prevScopeKey,
      );
      if (pendingForPrev.length > 0) {
        const restPending = pendingCapabilitySendsRef.current.filter(
          (item) => item.scopeKey !== prevScopeKey,
        );
        pendingCapabilitySendsRef.current = restPending;
        setPendingCapabilitySends(restPending);
        restorePendingCapabilitySends(
          pendingForPrev,
          '已切换目标，原目标待核实消息已保留在原目标输入框，未自动发送。',
        );
      }
      if (hadQueued) {
        chatQueue.pauseScope(
          prevScopeKey,
          '切换目标后原目标待发送队列已暂停并保留，不会跨目标派发。',
        );
      }
      approval.resetOnScopeOrLogout();
      question.resetOnScopeOrLogout();
      setQuestionTarget(null);
      interaction.resetOnScopeOrLogout();
      topicCommandRef.current = null;
      goalCommandRef.current = null;
      setTopicDialogOpen(false);
      setGoalDialogOpen(false);
      setGoalStartSource(null);
      setReviewSource(null);
      chatQueue.closeDialog();
      abortInFlightRequests('switch_goal');
      suiteCommandRef.current = null;
      setSelectedGoalId(goalId);
      setCommandNotice('');
      setFocusedTaskId(null);
      setPreview(null);
      setPreviewError('');
      setTaskDetails({});
      setNarrowNavOpen(false);
      if (hadInFlight || hadQueued) {
        setStatusNotice('已切换目标；原目标未完成或排队消息已保留，不会发往当前目标。');
      } else {
        setStatusNotice('');
      }
    },
    [
      abortInFlightRequests,
      approval,
      chatQueue,
      interaction,
      question,
      restorePendingCapabilitySends,
      selectedGoalId,
    ],
  );

  const openPresalesConsultation = useCallback(() => {
    // 即使普通顾问能力尚未返回，也在进入客服时立即清除原异步派发意图并退回原作用域输入框，
    // 防止退出客服后晚到能力读取结果触发自动发送。
    const pendingItems = pendingCapabilitySendsRef.current;
    if (pendingItems.length > 0) {
      pendingCapabilitySendsRef.current = [];
      setPendingCapabilitySends([]);
      restorePendingCapabilitySends(
        pendingItems,
        '已进入客服模式，原工作台待核实消息已保留在原作用域输入框，未自动发送；退出后需手动发送。',
      );
    }
    chatQueue.pauseScope(
      currentScopeKey,
      '进入客服模式后原工作台待发送队列已暂停并保留，退出后需手动继续，不会自动发送。',
    );
    chatQueue.closeDialog();
    setPresalesConsultationOpen(true);
    setPresalesConsultationFocus((value) => value + 1);
  }, [chatQueue, currentScopeKey, restorePendingCapabilitySends]);
  const exitPresalesConsultation = useCallback(() => {
    setPresalesConsultationOpen(false);
    presalesEntryRef.current?.focus();
  }, []);
  const handleOpenPresalesGoal = useCallback((goalId: string) => {
    setPresalesConsultationOpen(false);
    handleSelectGoal(goalId);
  }, [handleSelectGoal]);

  // 只替换本页地址。切换目标不重挂工作台，待发队列仍由原目标管理。
  useEffect(() => {
    if (!projectView?.projectId || unavailableGoal || !window.location.hash.startsWith('#workbench')) return;
    if (window.location.pathname !== '/web/projects/' + projectView.projectId + '/') return;
    const params = new URLSearchParams(window.location.hash.split('?')[1]);
    if ((params.get('goal') || null) === selectedGoalId) return;
    const fragment = selectedGoalId ? '#workbench?goal=' + encodeURIComponent(selectedGoalId) : '#workbench';
    history.replaceState(history.state, '', fragment);
  }, [projectView?.projectId, selectedGoalId, unavailableGoal]);
  const selectedGoalRemoved = selectedGoalId !== null && removedIds.has(selectedGoalId);
  useLayoutEffect(() => {
    if (!selectedGoalRemoved) return;
    if (creationInstruction.current?.goalId === selectedGoalId) creationInstruction.current = undefined;
    handleSelectGoal(null);
  }, [handleSelectGoal, selectedGoalId, selectedGoalRemoved]);
  const syncTrashBoard = useRef(() => {});
  syncTrashBoard.current = () => {
    if (removedIds.size) {
      setBoard(previous => previous && { ...previous, goals: previous.goals.filter(goal => !removedIds.has(goal.id)) });
      setChatByScope(previous => Object.fromEntries(Object.entries(previous).filter(([id]) => !removedIds.has(id))));
    }
    if (!selectedGoalRemoved) void refreshBoard();
  };
  const previousRemovedKey = useRef(removedKey);
  useEffect(() => {
    if (previousRemovedKey.current !== removedKey) {
      previousRemovedKey.current = removedKey;
      syncTrashBoard.current();
    }
  }, [removedKey]);

  const handleFocusTask = useCallback(
    (taskId: string) => {
      if (!canReadTask(taskId)) return;
      setFocusedTaskId(taskId);
      resetArtifact();
    },
    [canReadTask, resetArtifact],
  );

  const refreshCapabilities = useCallback(() => {
    const ctrl = createSessionController();
    void client.getCapabilities(ctrl.signal).then(cap => {
      if (ctrl.signal.aborted) return;
      if (cap.instance_id !== session.instance_id) return handleInstanceMismatch(cap.instance_id);
      setCapabilities(cap);
      setCapError('');
    }).catch(problem => {
      if (!ctrl.signal.aborted) setCapError(problem instanceof Error ? problem.message : '工程能力读取失败。');
    }).finally(() => releaseSessionController(ctrl));
  }, [client, session.instance_id, createSessionController, handleInstanceMismatch, releaseSessionController]);

  const handleRefreshTask = useCallback(() => {
    void runReadOnlySyncFromRef({ forceTaskGet: true, forceBoardGet: true });
    void interaction.refresh();
  }, [interaction, runReadOnlySyncFromRef]);

  const handleRefreshAll = useCallback(() => {
    void refreshBoard(selectedGoalId);
    if (activeTaskId) {
      void runReadOnlySyncFromRef({ forceTaskGet: true, forceBoardGet: false });
    }
    void interaction.refresh();
  }, [activeTaskId, interaction, refreshBoard, runReadOnlySyncFromRef, selectedGoalId]);

  const openAgents = useCallback(() => {
    setAgentsOpen(true);
    setAgentsVisited(true);
    if (!window.location.hash) {
      history.replaceState(null, '', `${window.location.pathname}${window.location.search}#agents`);
    }
  }, []);

  const closeAgents = useCallback(() => {
    setAgentsOpen(false);
    const wasAgents = window.location.hash === '#agents';
    if (wasAgents) {
      history.replaceState(null, '', `${window.location.pathname}${window.location.search}`);
      if (onReturnL3Workbench) {
        onReturnL3Workbench();
      }
    }
  }, [onReturnL3Workbench]);

  const handleBoardWorkbench = useCallback(
    (goalId: string | null, taskId?: string, questionId?: string) => {
      closeAgents();
      handleSelectGoal(goalId);
      setQuestionTarget(goalId && questionId ? { goalId, questionId } : null);
      void refreshBoard();
      if (taskId) {
        setFocusedTaskId(taskId);
        openInspector('workbench-task-progress', goalId);
      }
    },
    [closeAgents, handleSelectGoal, refreshBoard, openInspector],
  );

  const { taskLoading, taskError } = useTaskFocus({
    client,
    instanceId: session.instance_id,
    taskId: activeTaskId,
    canTasksGet,
    createController,
    releaseController,
    onDetail: applyTaskDetailSafely,
    onInstanceMismatch: handleInstanceMismatch,
  });

  // 在途对话或存在活跃草稿期待答时轮询 ui.chat.get：
  // 前者持续至进入终态；后者用于发现另一端已答、过期或被新问题替代，收敛后立即停止轮询。
  useEffect(() => {
    if (!(isChatRunning || draftQuestion.shouldPoll) || !currentChat?.conversation_ref) return;
    const convRef = currentChat.conversation_ref;
    const commandId = currentChat.last_command_id;
    const scopeKey = currentScopeKey;
    const gen = scopeGenRef.current;

    let cancelled = false;
    let timer: number | undefined;
    let pollCtrl: AbortController | null = null;

    const schedulePoll = () => {
      if (cancelled || gen !== scopeGenRef.current) return;
      timer = window.setTimeout(() => {
        if (cancelled || gen !== scopeGenRef.current) return;
        const ctrl = createController();
        pollCtrl = ctrl;
        client
          .getChat(convRef, ctrl.signal, {
            supportsDraftQuestion: true,
            goalId: selectedGoalId ?? undefined,
          })
          .then((out) => {
            if (cancelled || ctrl.signal.aborted || gen !== scopeGenRef.current) return;
            if (out.instance_id && session.instance_id && out.instance_id !== session.instance_id) {
              handleInstanceMismatch(out.instance_id);
              return;
            }
            const active = chatByScopeRef.current[scopeKey];
            if (active?.conversation_ref !== convRef || active.last_command_id !== commandId) return;
            if (out.conversation_ref && out.conversation_ref !== convRef) return;
            if (isChatRunning && active.stage !== 'starting' && active.stage !== 'responding') return;
            if (isChatRunning && (out.last_command_id !== commandId ||
                (active.activity?.phase === 'cancelling' && (out.stage === 'starting' || out.stage === 'responding') &&
                  out.activity?.phase !== 'cancelling'))) {
              schedulePoll();
              return;
            }
            setDisconnectedTurnKey(key => key === currentTurnKey ? '' : key);
            setChatForScope(scopeKey, out);
            if (out.stage === 'cancelled') setStatusNotice('');
            const unc = uncertainByScopeRef.current[scopeKey];
            if (unc && out.last_command_id && out.last_command_id === unc.commandId) {
              setUncertainForScope(scopeKey, null);
            }
            if (
              out.stage === 'failed' ||
              out.stage === 'cancelled' ||
              out.stage === 'closed' ||
              out.budget?.needs_confirmation
            ) {
              chatQueue.pauseScope(
                scopeKey,
                out.budget?.needs_confirmation
                  ? '当前对话需确认预算后才能继续，待发送队列已暂停并保留；队列消息不会自动确认预算。'
                  : '本轮对话未正常完成，待发送队列已暂停，核对后可手动继续。',
              );
            }
            const nextDraftActive =
              inspectChatDraftQuestion(out, {
                instanceId: session.instance_id,
                workspaceId: workspaceId ?? '',
                conversationRef: convRef,
                agentRef: draftQuestionAgent,
                scopeKey,
              }).state === 'active';
            if (out.stage === 'starting' || out.stage === 'responding' || nextDraftActive) {
              schedulePoll();
            }
          })
          .catch((err: unknown) => {
            if (cancelled || ctrl.signal.aborted || gen !== scopeGenRef.current) return;
            if (isAuthExpiredError(err) || isBackendChangedError(err)) {
              return;
            }
            if (currentTurnKey) setDisconnectedTurnKey(currentTurnKey);
            // 轮询瞬时错误不覆盖已有转录，但暂停队列防止断线恢复后未经核对自动派发
            chatQueue.pauseScope(
              scopeKey,
              '连接中断或读取回复失败，待发送队列已暂停并保留；恢复核对后可手动继续或清空。',
            );
            schedulePoll();
          })
          .finally(() => {
            releaseController(ctrl);
            if (pollCtrl === ctrl) {
              pollCtrl = null;
            }
          });
      }, CHAT_POLL_MS);
    };

    schedulePoll();

    return () => {
      cancelled = true;
      if (timer !== undefined) {
        window.clearTimeout(timer);
      }
      pollCtrl?.abort();
    };
  }, [
    isChatRunning,
    currentChat?.conversation_ref,
    currentChat?.last_command_id,
    currentTurnKey,
    draftQuestion.shouldPoll,
    currentScopeKey,
    draftQuestionAgent,
    selectedGoalId,
    workspaceId,
    client,
    createController,
    releaseController,
    chatQueue.pauseScope,
    handleInstanceMismatch,
    session.instance_id,
    setChatForScope,
    setUncertainForScope,
  ]);

  // 发送单条对话（写入操作，绝不自动重发；仅同一未确认逻辑消息复用原 command_id 做幂等核对）
  const dispatchChatMessage = useCallback(
    async (text: string, options: DispatchChatOptions = {}) => {
      // 保留原文（空行与缩进），仅规范化行尾；空白草稿才视为空
      const trimmed = text.replace(/\r\n?/g, '\n');
      if ((!trimmed.trim() && !options.proposal?.args.planning_action) || !canChat ||
          (options.proposal && inFlightChatRef.current)) return;
      if (options.proposal && (options.proposal.args.expected_goal_revision !== selectedGoal?.revision ||
          options.proposal.args.goal_id !== selectedGoalId || options.proposal.csrf !== session.csrf ||
          !selectedGoal || selectedGoal.pending_question || !canReviewAfterRun(selectedGoal))) return;

      const scopeKey = currentScopeKey;
      const gen = scopeGenRef.current;
      const currentScopeChat = chatByScopeRef.current[scopeKey];
      const convRef = options.conversationRef ?? currentScopeChat?.conversation_ref ?? '';
      const agentRef = options.agentRef ?? defaultAgentRef;

      const prevUncertain = uncertainByScopeRef.current[scopeKey];
      let commandId = options.commandId;
      if (!commandId) {
        if (
          prevUncertain &&
          prevUncertain.scopeKey === scopeKey &&
          prevUncertain.text === trimmed &&
          prevUncertain.agentRef === agentRef &&
          prevUncertain.conversationRef === convRef &&
          !proposalTurns.current.has(scopeKey)
        ) {
          commandId = prevUncertain.commandId;
        } else {
          commandId = nextCommandId('chat');
        }
      }

      if (prevUncertain && prevUncertain.commandId !== commandId) {
        setUncertainForScope(scopeKey, null);
      }
      setChatErrorForScope(scopeKey, '');
      if (!options.proposal) proposalTurns.current.delete(scopeKey);

      const ctrl = createController();
      inFlightChatRef.current = {
        gen,
        scopeKey,
        commandId,
        text: trimmed,
        agentRef,
        conversationRef: convRef,
        fromQueue: Boolean(options.fromQueue),
      };
      setSendingChat(true);

      try {
        const out = await client.sendChat(
          {
            conversation_ref: convRef,
            agent_ref: agentRef,
            command_id: commandId,
            text: trimmed,
            supports_draft_question: true,
            goal_id: selectedGoalId ?? undefined,
            ...(options.proposal?.args ?? {}),
            budget_approval: options.budgetApproval,
          },
          ctrl.signal,
        );
        if (ctrl.signal.aborted || gen !== scopeGenRef.current) return;
        if (out.instance_id && session.instance_id && out.instance_id !== session.instance_id) {
          handleInstanceMismatch(out.instance_id);
          return;
        }

        if (options.proposal && out.conversation_ref && out.agent_ref === options.proposal.args.agent_ref) {
          proposalAdvisers.current.set(scopeKey, {
            csrf: session.csrf, conversation: out.conversation_ref, agent: out.agent_ref,
          });
        }
        // 收到权威回执后立即清除未确认命令，绝不按正文永久去重
        setUncertainForScope(scopeKey, null);
        setChatForScope(scopeKey, options.proposal && out.budget?.needs_confirmation
          ? { ...options.proposal.previous, ...out }
          : out);

        if (out.conversation_ref) {
          chatQueue.bindConversationRef(scopeKey, gen, out.conversation_ref);
        }

        if (
          out.stage === 'failed' ||
          out.stage === 'cancelled' ||
          out.stage === 'closed' ||
          out.budget?.needs_confirmation
        ) {
          chatQueue.pauseScope(
            scopeKey,
            out.budget?.needs_confirmation
              ? '当前对话需确认预算后才能继续，待发送队列已暂停并保留；队列消息不会自动确认预算。'
              : '本轮对话未正常完成，待发送队列已暂停，核对后可手动继续。',
          );
        }
      } catch (err: unknown) {
        if (ctrl.signal.aborted || gen !== scopeGenRef.current) return;
        const msg = err instanceof Error ? err.message : '发送消息失败。';
        setChatErrorForScope(scopeKey, msg);

        if (!isAuthExpiredError(err) && !options.proposal?.args.planning_action) {
          setDraftByScope((prev) => {
            if (prev[scopeKey]?.trim()) return prev;
            const next = { ...prev, [scopeKey]: trimmed };
            draftByScopeRef.current = next;
            return next;
          });
        }

        if (isUncertainWriteError(err)) {
          setUncertainForScope(scopeKey, {
            commandId,
            text: trimmed,
            scopeKey,
            agentRef,
            conversationRef: convRef,
            reason: 'failed',
            errorMessage: msg,
          });
        } else {
          setUncertainForScope(scopeKey, null);
          if (options.proposal) proposalTurns.current.delete(scopeKey);
        }

        chatQueue.pauseScope(scopeKey, '上一条发送未完成，待发送队列已暂停，不会自动重投。');
      } finally {
        releaseController(ctrl);
        if (
          inFlightChatRef.current?.gen === gen &&
          inFlightChatRef.current?.commandId === commandId
        ) {
          inFlightChatRef.current = null;
        }
        if (gen === scopeGenRef.current) {
          setSendingChat(false);
        }
      }
    },
    [
      canChat,
      currentScopeKey,
      defaultAgentRef,
      createController,
      client,
      releaseController,
      chatQueue.bindConversationRef,
      chatQueue.pauseScope,
      handleInstanceMismatch,
      selectedGoal,
      selectedGoalId,
      session.csrf,
      session.instance_id,
      setChatErrorForScope,
      setChatForScope,
      setUncertainForScope,
    ],
  );
  dispatchChatRef.current = dispatchChatMessage;

  // 应用候选：只替换命令区间，保留前后原文；记录一步可撤回的补全编辑
  const handleApplyCommandCandidate = useCallback(
    (candidate: ChatCommandCandidate, match: ChatCommandMatch = chatCommandMatch) => {
      if (match.kind === 'none') return;
      const applied = applyChatCommandCandidate(composerText, match.span, candidate.insert);
      completionUndoRef.current = [
        ...completionUndoRef.current.slice(-19),
        { before: composerText, after: applied.text, cursor: composerSelectionStart },
      ];
      pendingSelectionRef.current = applied.cursor;
      setComposerTextForScope(currentScopeKey, applied.text);
      setCommandMenuDismissed(null);
      setCommandMenuIndex(0);
      setCommandNotice(`已补全 ${candidate.insert}（来源：${candidate.source}）；未发送给聊天模型。`);
    },
    [chatCommandMatch, composerSelectionStart, composerText, currentScopeKey, setComposerTextForScope],
  );

  // 本地执行只读命令：显示来源与结果，保留草稿，绝不发送给聊天模型
  const handleExecuteChatCommand = useCallback(
    async (match: ChatCommandMatch) => {
      if (match.kind === 'none') return;
      if (match.kind === 'help') {
        setCommandNotice(chatCommandHelp(match.resource));
        return;
      }
      if (match.kind === 'unresolved') {
        setCommandNotice(
          `未识别的命令 ${match.token}：网页未接入该对象，不会发送给聊天模型；Esc 收起并保留草稿。`,
        );
        return;
      }
      if (!match.resource) {
        setCommandNotice('请先选择对象：task / agent / suite；Tab 补全，Esc 收起并保留草稿。');
        return;
      }
      if (match.hasId && !match.explicitId) {
        setCommandNotice('请输入完整编号（如 V@task#tsk-1）；Esc 收起并保留草稿。');
        return;
      }
      if (match.resource === 'task') {
        if (!match.hasId) {
          if (selectedGoalId === null && !canTasksList) {
            setCommandNotice('网页未接入任务执行服务，未读取任务；草稿已保留，未发送给聊天模型。');
            return;
          }
          if (selectedGoalId === null && (commandTasksLoading || commandTasks === null)) {
            setCommandNotice('正在读取后台任务候选…');
            return;
          }
          const count = taskCandidates(match, commandTasks ?? []).length;
          const source = selectedGoalId === null ? '后台任务列表' : '当前目标登记';
          setCommandNotice(count > 0
            ? `任务候选 ${count} 条（来源：${source}，只读）；↑↓ 选择，Tab 或 Enter 补全。`
            : `没有匹配的任务（来源：${source}）；草稿已保留，未发送给聊天模型。`);
          return;
        }
        if (!canTasksGet) {
          setCommandNotice('网页未接入任务详情读取；草稿已保留，未发送给聊天模型。');
          return;
        }
        if (!canReadTask(match.explicitId)) {
          setCommandNotice('当前目标未登记此任务。原稿已保留。');
          return;
        }
        const ctrl = createController();
        const scope = scopeGenRef.current;
        try {
          const detail = await client.getTask(match.explicitId, ctrl.signal);
          if (ctrl.signal.aborted || scope !== scopeGenRef.current) return;
          if (!matchesTaskScope(detail, match.explicitId, session.instance_id, selectedGoalId)) {
            setCommandNotice('任务详情归属未能核对。原稿已保留。');
            return;
          }
          setCommandNotice(
            `已查看任务 ${detail.task_id}（来源：后台任务详情，只读）：阶段 ${detail.stage}；草稿已保留，未发送给聊天模型。`,
          );
        } catch (err: unknown) {
          if (ctrl.signal.aborted || scope !== scopeGenRef.current) return;
          setCommandNotice(
            `读取任务 ${match.explicitId} 失败：${err instanceof Error ? err.message : '未知错误'}；草稿已保留，未发送给聊天模型。`,
          );
        } finally {
          releaseController(ctrl);
        }
        return;
      }
      if (match.resource === 'agent') {
        const agents = capabilities?.chat.agents ?? [];
        if (!match.hasId) {
          setCommandNotice(
            agents.length > 0
              ? `Agent 候选 ${agents.length} 条（来源：顾问能力，只读）；↑↓ 选择，Tab 或 Enter 补全。`
              : '顾问能力未返回可用 Agent；草稿已保留，未发送给聊天模型。',
          );
          return;
        }
        const agent = agents.find((item) => item.ref === match.explicitId);
        setCommandNotice(
          agent
            ? `已选择 Agent ${agent.ref}（${agent.label}，来源：顾问能力，只读）；草稿已保留，未发送给聊天模型。`
            : `未找到 Agent ${match.explicitId}（来源：顾问能力）；草稿已保留，未发送给聊天模型。`,
        );
        return;
      }
      if (match.resource === 'suite') {
        const suites = board?.suites ?? [];
        if (!match.hasId) {
          setCommandNotice(
            suites.length > 0
              ? `能力套件候选 ${suites.length} 条（来源：看板只读元数据）；↑↓ 选择，Tab 或 Enter 补全。`
              : '看板未返回可用能力套件；草稿已保留，未发送给聊天模型。',
          );
          return;
        }
        const suite = suites.find((item) => item.suite_id === match.explicitId);
        setCommandNotice(
          suite
            ? `已选择能力套件 ${suite.suite_id}（${suite.name}，来源：看板只读元数据）；草稿已保留，未发送给聊天模型。`
            : `未找到能力套件 ${match.explicitId}（来源：看板只读元数据）；草稿已保留，未发送给聊天模型。`,
        );
      }
    },
    [board, canReadTask, canTasksGet, canTasksList, capabilities, client, commandTasks, commandTasksLoading,
      createController, releaseController, selectedGoalId, session.instance_id],
  );

  const handleSubmitComposer = useCallback(() => {
    // 客服模式下普通输入区退出交互，禁止通过回车或发送按钮派发普通草稿。
    if (presalesConsultationOpen) return;
    // T65：发送保留原文（含空行与缩进），只做行尾规范化；不再用 trim() 截掉首尾空白
    const trimmed = composerText.replace(/\r\n?/g, '\n');
    if (!trimmed.trim() || !composerEnabled) return;
    const scopeKey = currentScopeKey;

    // 单行命令后缀不发给聊天模型：本地只读处理并保留草稿
    const endCommand = matchChatSelector(trimmed, trimmed.length);
    if (endCommand.kind !== 'none') {
      void handleExecuteChatCommand(endCommand);
      return;
    }

    // 能力未返回：绝不向 default 占位偷发，只接收发送意图并显示核实中，
    // 正文先移出输入框，能力就绪且归属仍匹配后自动发送一次。
    if (!capabilitiesLoaded) {
      if (capError) {
        setChatErrorForScope(
          scopeKey,
          '读取顾问能力失败，消息未发送，正文已保留在输入框；请点击上方“重试读取能力”。',
        );
        return;
      }
      const pendingItem: PendingCapabilityChatSend = {
        scopeKey,
        text: trimmed,
        commandId: nextCommandId('chat'),
        conversationRef: chatByScopeRef.current[scopeKey]?.conversation_ref ?? '',
        goalId: selectedGoalId ?? null,
        instanceId: session.instance_id,
        workspaceId: workspaceId ?? '',
        createdAt: Date.now(),
      };
      syncPendingCapabilitySends([...pendingCapabilitySendsRef.current, pendingItem]);
      setComposerTextForScope(scopeKey, '');
      setStatusNotice(
        '核实中：正在核对顾问能力，核实后自动发送这条消息；可继续输入下一条，不会覆盖草稿。',
      );
      return;
    }

    setComposerTextForScope(scopeKey, '');
    if (chatQueue.shouldEnqueueSubmit) {
      chatQueue.enqueueMessage(scopeKey, trimmed);
      return;
    }
    setStatusNotice('');
    void dispatchChatMessage(trimmed);
  }, [
    presalesConsultationOpen,
    composerEnabled,
    composerText,
    capabilitiesLoaded,
    capError,
    currentScopeKey,
    chatQueue,
    setChatErrorForScope,
    setComposerTextForScope,
    syncPendingCapabilitySends,
    dispatchChatMessage,
    selectedGoalId,
    session.instance_id,
    workspaceId,
  ]);

  // 能力就绪后核对归属仍匹配，按真实优先级把待核实消息自动发送一次
  useEffect(() => {
    if (!capabilitiesLoaded || restoration.pending) return;
    const items = pendingCapabilitySendsRef.current;
    if (items.length === 0) return;
    pendingCapabilitySendsRef.current = [];
    setPendingCapabilitySends([]);

    if (presalesConsultationOpen) {
      restorePendingCapabilitySends(
        items,
        '已进入客服模式，原工作台待核实消息已保留在原作用域输入框，未自动发送；退出后需手动发送。',
      );
      return;
    }

    if (!chatSendSupported || l3Selection.blocked || !l3Selection.agentRef) {
      restorePendingCapabilitySends(
        items,
        l3Selection.error ||
          '当前顾问能力不可用，原消息已保留在输入框，未自动发送。',
      );
      return;
    }
    if (capError) {
      restorePendingCapabilitySends(
        items,
        '读取顾问能力失败，原消息已保留在输入框，未自动发送。',
      );
      return;
    }

    const now = Date.now();
    const sendable: PendingCapabilityChatSend[] = [];
    const held: PendingCapabilityChatSend[] = [];
    for (const item of items) {
      const liveConversationRef =
        chatByScopeRef.current[item.scopeKey]?.conversation_ref ?? '';
      const matches =
        item.scopeKey === currentScopeKey &&
        item.instanceId === session.instance_id &&
        item.conversationRef === liveConversationRef &&
        (!item.workspaceId || !workspaceId || item.workspaceId === workspaceId);
      if (!matches || now - item.createdAt > capabilityIntentTimeout) {
        held.push(item);
      } else {
        sendable.push(item);
      }
    }
    if (held.length > 0) {
      restorePendingCapabilitySends(
        held,
        '对话归属已变化或核实超时，原消息已保留在输入框，未自动发送。',
      );
    }
    if (sendable.length === 0) return;

    // 与普通聊天共用同一待发送队列：入队即统一适用待答/审批/预算/运行中/未确认等隔离，
    // 绝不在能力回执路径上直接外发；队列空闲时仍按 FIFO 自动送达首条。
    setStatusNotice(
      chatQueue.shouldEnqueueSubmit
        ? '顾问能力已核实，原消息已按顺序加入待发送队列，当前对话空闲后依次发送。'
        : '顾问能力已核实，正在自动发送原消息。',
    );
    for (const item of sendable) {
      chatQueue.enqueueMessage(
        item.scopeKey,
        item.text,
        {
          commandId: item.commandId,
          conversationRef:
            item.conversationRef ||
            chatByScopeRef.current[item.scopeKey]?.conversation_ref ||
            '',
          agentRef: l3Selection.agentRef,
        },
      );
    }
  }, [
    presalesConsultationOpen,
    capabilitiesLoaded,
    restoration.pending,
    capError,
    chatSendSupported,
    chatQueue.enqueueMessage,
    chatQueue.shouldEnqueueSubmit,
    capabilityIntentTimeout,
    currentScopeKey,
    l3Selection,
    restorePendingCapabilitySends,
    session.instance_id,
    workspaceId,
  ]);

  // 核对超时：保留正文、不自动错发；能力晚到也不会再补发
  useEffect(() => {
    if (pendingCapabilitySends.length === 0) return;
    const earliest = Math.min(...pendingCapabilitySends.map((item) => item.createdAt));
    const delay = Math.max(0, earliest + capabilityIntentTimeout - Date.now());
    const timer = window.setTimeout(() => {
      const items = pendingCapabilitySendsRef.current;
      if (items.length === 0) return;
      const now = Date.now();
      const expired = items.filter((item) => now - item.createdAt >= capabilityIntentTimeout);
      if (expired.length === 0) return;
      const held = items.filter((item) => now - item.createdAt < capabilityIntentTimeout);
      pendingCapabilitySendsRef.current = held;
      setPendingCapabilitySends(held);
      restorePendingCapabilitySends(
        expired,
        '顾问能力核实超时，原消息已保留在输入框，未自动发送。',
      );
    }, delay + 16);
    return () => window.clearTimeout(timer);
  }, [capabilityIntentTimeout, pendingCapabilitySends, restorePendingCapabilitySends]);

  const handleWithdrawPendingCapabilitySends = useCallback(() => {
    const items = pendingCapabilitySendsRef.current;
    if (items.length === 0) return;
    pendingCapabilitySendsRef.current = [];
    setPendingCapabilitySends([]);
    restorePendingCapabilitySends(
      items,
      '已撤回待核实消息，正文已放回输入框，未自动发送。',
    );
  }, [restorePendingCapabilitySends]);

  const handlePutBackHeldCapabilitySend = useCallback(
    (item: PendingCapabilityChatSend) => {
      if (item.scopeKey !== currentScopeKey) {
        setStatusNotice('请先切回原目标，再将保留的原消息放回输入框。');
        return;
      }
      if ((draftByScopeRef.current[item.scopeKey] ?? '').trim()) {
        setStatusNotice('当前目标输入框已有草稿，请先发送或清空后再放回原消息。');
        return;
      }
      setDraftByScope((prev) => {
        const next = { ...prev, [item.scopeKey]: item.text };
        draftByScopeRef.current = next;
        return next;
      });
      setHeldCapabilitySends((prev) =>
        prev.filter((held) => held.commandId !== item.commandId),
      );
      setStatusNotice('原消息已放回输入框，未自动发送。');
    },
    [currentScopeKey],
  );

  const handleDiscardHeldCapabilitySend = useCallback((commandId: string) => {
    setHeldCapabilitySends((prev) => prev.filter((item) => item.commandId !== commandId));
  }, []);

  const handleRetryUncertainChat = useCallback(() => {
    const uncertain = uncertainByScopeRef.current[currentScopeKey];
    if (
      !uncertain ||
      !canChat ||
      sendingChat ||
      isChatRunning ||
      draftQuestion.submitting ||
      inFlightChatRef.current !== null
    ) {
      return;
    }
    setDraftByScope((prev) => {
      if (prev[currentScopeKey]?.trim() !== uncertain.text) return prev;
      const next = { ...prev, [currentScopeKey]: '' };
      draftByScopeRef.current = next;
      return next;
    });
    setStatusNotice('');
    const proposal = proposalTurns.current.get(currentScopeKey);
    void dispatchChatMessage(uncertain.text, {
      commandId: uncertain.commandId,
      agentRef: uncertain.agentRef,
      conversationRef: uncertain.conversationRef,
      proposal: proposal?.args.command_id === uncertain.commandId ? proposal : undefined,
    });
  }, [
    canChat,
    currentScopeKey,
    sendingChat,
    isChatRunning,
    draftQuestion.submitting,
    dispatchChatMessage,
    handleExecuteChatCommand,
  ]);

  const handleDismissUncertainChat = useCallback(() => {
    proposalTurns.current.delete(currentScopeKey);
    setUncertainForScope(currentScopeKey, null);
    setChatErrorForScope(currentScopeKey, '');
  }, [currentScopeKey, setChatErrorForScope, setUncertainForScope]);

  const handleComposerKeyDown = (e: React.KeyboardEvent<HTMLTextAreaElement>) => {
    // 组合输入期间 Enter / Tab / Esc 均不参与本地命令处理
    if (e.nativeEvent.isComposing || e.keyCode === 229) {
      return;
    }
    const el = e.currentTarget;
    const cursor = el.selectionStart ?? composerText.length;
    const match = matchChatSelector(composerText, cursor);
    const suppressed =
      commandMenuDismissed !== null &&
      commandMenuDismissed.text === composerText &&
      commandMenuDismissed.cursor === cursor;
    const menuOpen = composerFocused && !suppressed && match.kind !== 'none';
    const candidates =
      match.kind === 'selector'
        ? match.resource === 'task'
          ? taskCandidates(match, commandTasks ?? [])
          : match.resource === 'agent'
            ? agentCandidates(match, capabilities?.chat.agents ?? [])
            : match.resource === 'suite'
              ? suiteCandidates(match, board?.suites ?? [])
              : objectCandidates(match)
        : [];
    const activeCandidate =
      candidates.length > 0 ? candidates[Math.max(0, Math.min(commandMenuIndex, candidates.length - 1))] : null;

    if (e.key === 'Escape') {
      if (menuOpen) {
        // Esc 只收起候选层，保留草稿与光标，不触发中断当前轮次
        e.preventDefault();
        e.stopPropagation();
        setCommandMenuDismissed({ text: composerText, cursor });
        setCommandMenuIndex(0);
        return;
      }
      if (isChatRunning && !anyDialogOpen && !activeDrawer) {
        e.preventDefault();
        void handleCancelChat();
      }
      return;
    }

    // 撤回最近一次补全：仅在正文仍是补全结果时恢复原文与原光标
    if ((e.ctrlKey || e.metaKey) && !e.altKey && (e.key === 'z' || e.key === 'Z')) {
      const top = completionUndoRef.current[completionUndoRef.current.length - 1];
      if (top && top.after === composerText) {
        e.preventDefault();
        completionUndoRef.current.pop();
        pendingSelectionRef.current = top.cursor;
        setComposerTextForScope(currentScopeKey, top.before);
        setCommandMenuDismissed(null);
        setCommandNotice('已撤回命令补全，原草稿已恢复。');
        return;
      }
      return;
    }

    if (e.key === 'ArrowDown' || e.key === 'ArrowUp') {
      if (menuOpen && candidates.length > 0) {
        e.preventDefault();
        const delta = e.key === 'ArrowDown' ? 1 : -1;
        setCommandMenuIndex((index) => (index + delta + candidates.length) % candidates.length);
      }
      return;
    }

    if (e.key === 'Tab' && menuOpen) {
      e.preventDefault();
      if (activeCandidate) {
        handleApplyCommandCandidate(activeCandidate, match);
      }
      return;
    }

    if (e.key === 'Enter' && !e.shiftKey) {
      // 组合键不提交、不补全；Shift+Enter 交给浏览器换行
      if (e.ctrlKey || e.metaKey || e.altKey) return;
      if (menuOpen) {
        e.preventDefault();
        if (activeCandidate) {
          handleApplyCommandCandidate(activeCandidate, match);
        } else {
          void handleExecuteChatCommand(match);
        }
        return;
      }
      e.preventDefault();
      handleSubmitComposer();
    }
  };

  const focusComposer = useCallback(() => {
    composerInputRef.current?.focus();
  }, []);

  const handleCancelChat = useCallback(async () => {
    if (!currentChat?.conversation_ref || !currentChat.last_command_id) return;
    const scopeKey = currentScopeKey;
    const gen = scopeGenRef.current;
    const ctrl = createController();
    try {
      const out = await client.cancelChat(
        {
          conversation_ref: currentChat.conversation_ref,
          command_id: currentChat.last_command_id,
          supports_draft_question: true,
          goal_id: selectedGoalId ?? undefined,
        },
        ctrl.signal,
      );
      if (ctrl.signal.aborted || gen !== scopeGenRef.current) return;
      if (out.instance_id && out.instance_id !== session.instance_id) {
        handleInstanceMismatch(out.instance_id);
        return;
      }
      const active = chatByScopeRef.current[scopeKey];
      if (chatTurnKey(active, session.instance_id, scopeKey) !== currentTurnKey ||
          (active.stage !== 'starting' && active.stage !== 'responding') ||
          out.conversation_ref !== currentChat.conversation_ref ||
          out.last_command_id !== currentChat.last_command_id) return;
      setDisconnectedTurnKey(key => key === currentTurnKey ? '' : key);
      setChatForScope(scopeKey, out);
      if (out.stage === 'cancelled' || out.stage === 'failed' || out.stage === 'closed') {
        chatQueue.pauseScope(scopeKey, '本轮已中断，待发送队列已暂停，核对后可手动继续。');
      }
      setStatusNotice(out.stage === 'cancelled' ? (chatQueue.hasItemsInScope(scopeKey) ? '' : '本轮已停止。')
        : out.stage === 'failed' || out.stage === 'closed' ? '本轮已结束，请核对回复状态。'
          : '停止请求已发，等待确认。');
    } catch (err: unknown) {
      if (ctrl.signal.aborted || gen !== scopeGenRef.current) return;
      setChatErrorForScope(scopeKey, err instanceof Error ? err.message : '中断失败。');
    } finally {
      releaseController(ctrl);
    }
  }, [
    currentChat,
    currentScopeKey,
    currentTurnKey,
    handleInstanceMismatch,
    session.instance_id,
    createController,
    client,
    releaseController,
    chatQueue.pauseScope,
    chatQueue.hasItemsInScope,
    selectedGoalId,
    setChatErrorForScope,
    setChatForScope,
  ]);

  const handleRequestPreview = useCallback(async () => {
    if (!selectedGoal) return;
    const gen = scopeGenRef.current;
    const ctrl = createController();
    setPreviewLoading(true);
    setPreviewError('');
    try {
      const out = await client.previewGoals(
        {
          draft: {
            title: selectedGoal.title,
            objective: selectedGoal.objective || selectedGoal.title,
            constraints: selectedGoal.constraints,
            acceptance: selectedGoal.acceptance,
          },
        },
        ctrl.signal,
      );
      if (ctrl.signal.aborted || gen !== scopeGenRef.current) return;
      setPreview(out);
    } catch (err: unknown) {
      if (ctrl.signal.aborted || gen !== scopeGenRef.current) return;
      setPreviewError(err instanceof Error ? err.message : '套件预览失败。');
    } finally {
      releaseController(ctrl);
      if (gen === scopeGenRef.current) setPreviewLoading(false);
    }
  }, [selectedGoal, createController, client, releaseController]);

  const handleQuickPreview = useCallback(() => {
    openInspector('workbench-suite');
    void handleRequestPreview();
  }, [openInspector, handleRequestPreview]);

  const handleCloseGoalStart = useCallback(() => {
    setGoalStartSource(null);
  }, []);

  const openReviewedGoal = useCallback((goal: BoardGoal, offer: ChatGoalOffer, adviserReply?: string) => {
    if (!workspaceId || !isCurrentGoalOffer(offer, goal) || goal.id !== selectedGoalId) return;
    const current = client.getSessionMeta();
    if (current?.instance_id !== session.instance_id || current.csrf !== session.csrf) return;
    const pendingRetest = proposalTurns.current.get(goal.id)?.args.retest_selection_id;
    if (pendingRetest && offer.retest_selection_id !== pendingRetest) {
      setStatusNotice('复测方案未能关联原验收。请核对当前改进点后再拟定方案。');
      return;
    }
    closeOtherDialogs();
    setNarrowNavOpen(false);
    setReviewRecoveredReceipt(null);
    setReviewReopened(false);
    reviewFenceRef.current = true;
    const activeChat = chatByScopeRef.current[goal.id];
    const reply = activeChat?.instance_id === session.instance_id ? adviserReplyForOffer(activeChat, offer) : undefined;
    setReviewSource({
      goal, offer, workspaceId, session,
      adviserReply: adviserReply ?? reply,
      transcript: reply ? activeChat?.entries : undefined,
    });
  }, [client, closeOtherDialogs, selectedGoalId, session, workspaceId]);

  const handleOpenGoalStartFromOffer = useCallback(
    (offer: ChatGoalOffer) => {
      if (offer.source_goal_id) {
        if (selectedGoal && offer === boundGoalOffer) openReviewedGoal(selectedGoal, offer);
        return;
      }
      // 严禁把无关的当前选中目标或议题静默绑到新目标提议上，由用户确认任务时显式选择归属
      closeOtherDialogs('goalStart');
      setNarrowNavOpen(false);
      setGoalStartSource({
        kind: 'offer',
        offer,
        scopeKey: currentScopeKey,
      });
    },
    [boundGoalOffer, closeOtherDialogs, currentScopeKey, openReviewedGoal, selectedGoal],
  );

  const handlePresalesChanged = useCallback(
    (event: PresalesMutationEvent) => {
      setFirstReplyReceipt(undefined);
      setPreview(null);
      setPreviewError('');
      if (event.notice) {
        setStatusNotice(event.notice);
      }
      refreshCapabilities();
      if (canBoardGet) {
        void runReadOnlySyncFromRef({ forceBoardGet: true });
      }
    },
    [canBoardGet, refreshCapabilities, runReadOnlySyncFromRef],
  );

  const [storeTab, setStoreTab] = useState<PresalesWorkspaceTab>('status');
  const openStore = (tab: PresalesWorkspaceTab) => {
    setStoreTab(tab);
    setPresalesDialogOpen(true);
  };
  const store = usePresalesController({
    client, sessionInstanceId: session.instance_id, capabilities, pollEnabled: presalesDialogOpen,
    onMaterialsMutated: handlePresalesChanged, onInstanceMismatch: handleInstanceMismatch,
  });
  const [saveRequest, setSaveRequest] = useState(0);
  const [saveDiscussion, setSaveDiscussion] = useState('');
  const canPlanGoal = Boolean(capabilities?.functions.includes('ui.goals.plan.resume'));
  const instructionPlanAgentRef = goalStartSource?.kind === 'goal' ? goalStartSource.inputAgent : undefined;
  const instructionPlanAgent = instructionPlanAgentRef
    ? capabilities?.chat.agents.find(agent => agent.ref === instructionPlanAgentRef)
    : undefined;
  const planAgent = l3Selection.mode === 'default' && instructionPlanAgentRef
    ? instructionPlanAgent?.available ? { ref: instructionPlanAgent.ref, label: instructionPlanAgent.label } : undefined
    : l3Selection.agent?.available ? { ref: defaultAgentRef, label: defaultAgentLabel } : undefined;
  const planInstructionRef = useRef(projectView?.instruction?.goalId &&
    !projectView.instruction.propose && !projectView.instruction.offer ? projectView.instruction : null);
  const openInstructionPlan = useCallback((instruction: BoardInstruction, goal: BoardGoal) => {
    closeOtherDialogs('goalStart');
    setGoalStartSource({
      kind: 'goal', goal, topicId: goal.topic_id, scopeKey: goal.id,
      instruction: instruction.text, inputAgent: instruction.agentRef, consumeDraft: instruction.consumeDraft,
    });
  }, [closeOtherDialogs]);

  useEffect(() => {
    const instruction = planInstructionRef.current;
    if (!instruction || instruction.goalId !== selectedGoal?.id || !selectedGoal) return;
    planInstructionRef.current = null;
    openInstructionPlan(instruction, selectedGoal);
  }, [openInstructionPlan, selectedGoal]);

  const handleOpenGoalStartFromGoal = useCallback(() => {
    if (!selectedGoal) return;
    closeOtherDialogs('goalStart');
    setNarrowNavOpen(false);
    setGoalStartSource({
      kind: 'goal',
      goal: selectedGoal,
      topicId: selectedGoal.topic_id,
      scopeKey: currentScopeKey,
    });
  }, [closeOtherDialogs, selectedGoal, currentScopeKey]);

  const handleOpenGoalStartScratch = () => {
    if (!presalesConsultationOpen) openPresalesConsultation();
    else setSaveRequest(previous => previous + 1);
  };

  const handleOpenScoreQuestion = useCallback(
    (goal: BoardGoal, focusAnswer = false) => {
      if (!goal.pending_question) return;
      setFocusQuestionAnswerOnOpen(focusAnswer);
      closeOtherDialogs('question');
      question.openQuestion(goal, goal.pending_question);
    },
    [closeOtherDialogs, question],
  );

  const handleGoalStartSessionTransition = useCallback(
    (nextSession: WebSessionOut) => {
      applyManagedSessionTransition(nextSession, {
        switchedToManaged: true,
        keepGoalStart: true,
        notice: '已切换执行服务，原对话与草稿已保留。',
      });
    },
    [applyManagedSessionTransition],
  );

  const handleGoalStarted = useCallback(
    (out: GoalsStartOut, opening?: PresalesOpening) => {
      if (out.instance_id && session.instance_id && out.instance_id !== session.instance_id) {
        handleInstanceMismatch(out.instance_id);
        return;
      }

      setGoalStartSource(null);
      const switchingGoal = out.goal_id !== selectedGoalId;
      if (switchingGoal) {
        const prevScopeKey = selectedGoalId ?? '__initial__';
        if (chatQueue.hasItemsInScope(prevScopeKey)) {
          chatQueue.pauseScope(
            prevScopeKey,
            '已启动并切换至新目标，原目标待发送队列已暂停并保留，不会跨目标派发。',
          );
        }
        chatQueue.closeDialog();
        approval.resetOnScopeOrLogout();
        question.resetOnScopeOrLogout();
        interaction.resetOnScopeOrLogout();
        abortInFlightRequests('switch_goal');
        suiteCommandRef.current = null;
        setPreview(null);
        setPreviewError('');
        setTaskDetails({});
        setSelectedGoalId(out.goal_id);
        setCommandNotice('');
      }

      if (out.task_id) {
        setFocusedTaskId(out.task_id);
        if (out.task?.task_id === out.task_id) applyTaskDetailSafely(out.task);
        closeInspectorDrawer();
        if (!isNarrowInspector) setDesktopInspectorOpen(true);
        setStartReceipt({
          instance: session.instance_id, goal: out.goal_id, task: out.task_id, replayed: Boolean(out.replayed),
        });
        setStatusNotice('');
      } else if (out.presales) {
        setFocusedTaskId(null);
        const formalRef = presalesReplyRefFromStart(
          out, out.command_id, out.workspace?.workspace_id || workspaceId || '',
        );
        setFirstReplyReceipt({
          opening, formalRef, goalId: out.goal_id, goalRevision: out.goal_revision, goalSpecRevision: out.goal_spec_revision, configRevision: out.config_revision, session, autoOpen: true,
          store: out.presales.materials.store, sourceRevision: out.presales.materials.revision,
        });
        setPresalesOutcomeByGoal((prev) => ({ ...prev, [out.goal_id]: out.presales ?? null }));
        if (isNarrowInspector) openInspector(undefined, out.goal_id);
        else setDesktopInspectorOpen(true);
        setStatusNotice(
          out.replayed
            ? `已核查并定位客服套件结果：${out.presales.summary}`
            : `客服套件已执行：${out.presales.summary}`,
        );
      } else {
        if (switchingGoal) setFocusedTaskId(null);
        setStatusNotice(`已提交目标 ${out.goal_id} 的执行请求。`);
      }

      if (canBoardGet) {
        const gen = scopeGenRef.current;
        const ctrl = createController();
        void client
          .getBoard({}, ctrl.signal)
          .then((nextBoard) => {
            if (ctrl.signal.aborted || gen !== scopeGenRef.current) return;
            if (
              nextBoard.instance_id &&
              session.instance_id &&
              nextBoard.instance_id !== session.instance_id
            ) {
              handleInstanceMismatch(nextBoard.instance_id);
              return;
            }
            applyBoardSafely(nextBoard);
          })
          .catch(() => {
            // 看板刷新失败不覆盖已确认的任务定位
          })
          .finally(() => {
            releaseController(ctrl);
          });
      }

      if (!switchingGoal) {
        void interaction.refresh();
      }
    },
    [
      abortInFlightRequests,
      applyBoardSafely,
      applyTaskDetailSafely,
      approval,
      canBoardGet,
      chatQueue,
      client,
      closeInspectorDrawer,
      createController,
      handleInstanceMismatch,
      interaction,
      isNarrowInspector,
      openInspector,
      question,
      releaseController,
      selectedGoalId,
      session,
    ],
  );

  const openingReceipt = firstReplyReceipt?.opening;
  const receiptGoalId = openingReceipt?.goal_id ?? firstReplyReceipt?.goalId;
  const openingGoal = receiptGoalId ? board?.goals.find(goal => goal.id === receiptGoalId) : undefined;
  const openingResult = receiptGoalId ? presalesOutcomeByGoal[receiptGoalId] : undefined;
  const openingDelivery = openingGoal?.deliveries?.find(delivery => delivery.id === openingResult?.delivery?.id);
  const currentPresales = capabilities?.presales;
  const replyBindingLost = Boolean(firstReplyReceipt && (
    firstReplyReceipt.session !== session || (openingReceipt && openingReceipt.workspace_id !== workspaceId) ||
    (firstReplyReceipt.configRevision && configRevision && firstReplyReceipt.configRevision !== configRevision) ||
    (openingReceipt && !canKeepPresalesOpening(openingResult)) ||
    currentPresales?.available === false ||
    (currentPresales?.revision && firstReplyReceipt.sourceRevision && String(currentPresales.revision) !== firstReplyReceipt.sourceRevision) ||
    (currentPresales?.store && firstReplyReceipt.store && currentPresales.store !== firstReplyReceipt.store) ||
    (openingGoal && openingGoal.revision >= firstReplyReceipt.goalRevision && (
      openingGoal.spec_revision !== (openingReceipt?.goal_spec_revision ?? firstReplyReceipt.goalSpecRevision) ||
      isPresalesDeliveryWithdrawn(openingDelivery, null) ||
      openingGoal.presales_check?.withdrawn || openingGoal.presales_check?.valid === false))
  ));
  useEffect(() => {
    if (replyBindingLost) setFirstReplyReceipt(undefined);
  }, [replyBindingLost]);
  const selectedReply = !replyBindingLost && receiptGoalId === selectedGoalId ? firstReplyReceipt : undefined;

  reviewLiveScopeRef.current = {
    scopeKey: selectedGoalId,
    goalId: selectedGoal?.id ?? null,
    goalRevision: selectedGoal?.revision ?? null,
    workspaceId,
  };
  const canProposeGoal = hasBoardFunction(capabilities, 'ui.chat.send') && canPreview;
  const awaitingReviewedStart = selectedGoal && workspaceId
    ? pendingReviewedStart(client, workspaceId, selectedGoal.id) : undefined;
  const proposalBlocked = Boolean(reviewSource || currentUncertain || currentChat?.budget?.needs_confirmation ||
    draftQuestion.blocksQueue || currentPendingApproval || isChatRunning || sendingChat || handoffBusy ||
    chatQueue.shouldEnqueueSubmit || awaitingReviewedStart);
  const proposal = proposalTurns.current.get(currentScopeKey);
  const lastPlan = lastPlanByScope.current.get(currentScopeKey);
  const planningTurn = Boolean(selectedGoal && currentTurnKey && currentChat && (
    (lastPlan?.key === currentTurnKey && lastPlan.revision === selectedGoal.revision) ||
    proposal?.args.command_id === currentChat.last_command_id ||
    chatTurnEntries(currentChat)[0]?.planning_action ||
    boundGoalOffer?.command_id === currentChat.last_command_id
  ));

  const proposeGoal = useCallback((text: string, agentRef?: string, retestSelectionId?: string, freshConversation = false, fixedCommandId?: string) => {
    if (!selectedGoal || !workspaceId || !canChat || !canProposeGoal || proposalBlocked ||
        selectedGoal.pending_question || !canReviewAfterRun(selectedGoal) || inFlightChatRef.current) return false;
    const current = client.getSessionMeta();
    if (current?.instance_id !== session.instance_id || current.csrf !== session.csrf) return false;
    const previous = chatByScopeRef.current[currentScopeKey];
    const requested = capabilities?.chat.agents.find(
      agent => agent.ref === (agentRef || defaultAgentRef) && agent.available,
    )?.ref;
    if (!requested) {
      setStatusNotice('所选顾问暂不可用。仍可在原目标继续选择顾问并拟定方案。');
      return false;
    }
    const args: ChatSendArgs = {
      command_id: fixedCommandId ?? nextCommandId('goal-plan'),
      conversation_ref: !freshConversation && !retestSelectionId && previous?.agent_ref === requested && previous.stage !== 'closed'
        ? previous.conversation_ref ?? '' : '',
      agent_ref: requested,
      text: text.trim() ? text.replace(/\r\n?/g, '\n') : '',
      planning_action: retestSelectionId ? 'retest' : text.trim() ? undefined : 'draft',
      retest_selection_id: retestSelectionId,
      goal_id: selectedGoal.id,
      expected_goal_revision: selectedGoal.revision,
      expected_backend_instance_id: session.instance_id,
      propose_goal: true,
      supports_draft_question: true,
    };
    const turn: ProposalTurn = { args, previous, csrf: session.csrf };
    proposalTurns.current.set(currentScopeKey, turn);
    setStatusNotice('顾问正在按原目标拟定方案…');
    void dispatchChatMessage(args.text, {
      commandId: args.command_id, agentRef: args.agent_ref, conversationRef: args.conversation_ref, proposal: turn,
    });
    return true;
  }, [capabilities, canChat, canProposeGoal, client, currentScopeKey, defaultAgentRef, dispatchChatMessage,
    proposalBlocked, selectedGoal, session.csrf, session.instance_id, workspaceId]);

  useEffect(() => {
    if (!proposal || !currentChat || currentChat.budget?.needs_confirmation ||
        currentChat.last_command_id !== proposal.args.command_id || sendingChat || isChatRunning) return;
    if (!selectedGoal || proposal.args.expected_goal_revision !== selectedGoal.revision ||
        proposal.args.goal_id !== selectedGoal.id || proposal.csrf !== session.csrf) {
      proposalTurns.current.delete(currentScopeKey);
      setStatusNotice('原目标或会话已有变化。可在当前目标重新拟定方案。');
      return;
    }
    if (currentTurnKey) lastPlanByScope.current.set(currentScopeKey, { key: currentTurnKey, revision: selectedGoal.revision });
    const canContinue = currentChat.stage === 'idle' && !currentChat.error &&
      !selectedGoal.pending_question && canReviewAfterRun(selectedGoal) && !currentChat.draft_question &&
      !draftQuestion.blocksQueue && !currentPendingApproval && !reviewSource;
    proposalTurns.current.delete(currentScopeKey);
    if (proposal.args.retest_selection_id && currentChat.goal_offer &&
        currentChat.goal_offer.retest_selection_id !== proposal.args.retest_selection_id) {
      setChatForScope(currentScopeKey, { ...currentChat, goal_offer: null });
      setStatusNotice('复测方案未能关联原验收。请核对当前改进点后再拟定方案。');
      return;
    }
    setStatusNotice(canContinue && !boundGoalOffer
      ? '顾问回复已保留。可以继续讨论或请顾问补齐可核对的方案。' : '');
    if (canContinue && boundGoalOffer) openReviewedGoal(selectedGoal, boundGoalOffer);
  }, [boundGoalOffer, currentChat, currentPendingApproval, currentScopeKey, currentTurnKey, draftQuestion.blocksQueue,
    isChatRunning, openReviewedGoal, proposal, reviewSource, selectedGoal, sendingChat, session.csrf, setChatForScope]);

  useEffect(() => {
    const instruction = creationInstruction.current ?? (projectView?.instruction?.offer ? projectView.instruction : undefined);
    if (!instruction || !selectedGoal || instruction.goalId !== selectedGoal.id || !capabilities) return;
    const confirmedRevision = instruction.confirmedDraftRevision;
    if (confirmedRevision && (selectedGoal.status !== 'active' || selectedGoal.revision !== confirmedRevision)) {
      if (selectedGoal.revision < confirmedRevision) return;
      creationInstruction.current = undefined;
      projectView?.onInstructionHandled?.();
      setStatusNotice('确认后目标版本已变化，请按当前目标重新拟案。');
      return;
    }
    if (instruction.offer) {
      if (isCurrentGoalOffer(instruction.offer, selectedGoal)) openReviewedGoal(selectedGoal, instruction.offer, instruction.adviserReply);
    } else if (selectedGoal.pending_question) {
      handleOpenScoreQuestion(selectedGoal);
    } else if (boundGoalOffer && !confirmedRevision) {
      openReviewedGoal(selectedGoal, boundGoalOffer);
    } else if (!proposeGoal(instruction.text, instruction.agentRef, undefined, Boolean(confirmedRevision), instruction.planCommandId)) {
      if (handoffBusy) return;
      if (instruction.planCommandId) {
        // A frozen first plan must never be copied into the persistent composer draft.
        setStatusNotice('首次规划受理状态未确认，请按原命令 ' + instruction.planCommandId + ' 续接或回总看板核对。');
      } else if (instruction.text && !composerText.trim()) {
        setComposerTextForScope(currentScopeKey, instruction.text);
      }
    } else {
      instruction.consumeDraft?.();
    }
    creationInstruction.current = undefined;
    projectView?.onInstructionHandled?.();
  }, [boundGoalOffer, capabilities, composerText, currentScopeKey, handleOpenScoreQuestion, handoffBusy,
    openReviewedGoal, projectView, proposeGoal, selectedGoal, setComposerTextForScope]);

  const requestMissingPlan = () => {
    if (!selectedGoal || !currentChat?.conversation_ref || !currentChat.agent_ref || currentChat.stage !== 'idle' ||
        currentChat.error || !planningTurn || boundGoalOffer || selectedGoal.pending_question ||
        currentChat.draft_question || proposalBlocked || !canChat || !canProposeGoal ||
        inFlightChatRef.current || client.getSessionMeta()?.csrf !== session.csrf) return;
    const args: ChatSendArgs = {
      command_id: nextCommandId('goal-plan'), text: '', planning_action: 'repair',
      conversation_ref: currentChat.conversation_ref, agent_ref: currentChat.agent_ref, propose_goal: true,
      goal_id: selectedGoal.id, expected_goal_revision: selectedGoal.revision,
      expected_backend_instance_id: session.instance_id, supports_draft_question: true,
    };
    const repair = { args, previous: currentChat, csrf: session.csrf };
    proposalTurns.current.set(currentScopeKey, repair);
    void dispatchChatMessage('', { commandId: args.command_id, agentRef: args.agent_ref,
      conversationRef: args.conversation_ref, proposal: repair });
  };

  const handlePlanCurrentGoal = () => {
    if (!selectedGoal) return;
    if (selectedGoal.pending_question) {
      handleOpenScoreQuestion(selectedGoal, true);
    } else if (boundGoalOffer && !proposalBlocked) {
      openReviewedGoal(selectedGoal, boundGoalOffer);
    } else if (selectedGoal.plan_question?.status === 'answered' || !canProposeGoal) {
      handleOpenGoalStartFromGoal();
    } else if (projectView?.firstPlan && projectView.firstPlan.goalId === selectedGoal.id) {
      // A frozen first plan keeps its original command until the host records acceptance.
      const firstPlan = projectView.firstPlan;
      if (proposeGoal(firstPlan.text || selectedGoal.objective || '', firstPlan.agentRef, undefined, false, firstPlan.planCommandId)) {
        if (composerText.trim()) setComposerTextForScope(currentScopeKey, '');
      } else {
        setStatusNotice('首次规划受理状态未确认，请按原命令 ' + firstPlan.planCommandId + ' 续接或回总看板核对。');
      }
    } else if (proposeGoal(composerText) && composerText.trim()) {
      setComposerTextForScope(currentScopeKey, '');
    }
  };

  const handleCloseReview = useCallback(() => {
    if (reviewSource && workspaceId) {
      const pending = pendingReviewedStart(client, workspaceId, reviewSource.goal.id);
      if (pending && pending.args.command_id) {
        reviewCloseBindingRef.current = {
          source: reviewSource,
          commandId: pending.args.command_id,
          workspaceId,
          goalId: reviewSource.goal.id,
        };
      }
    }
    setReviewRecoveredReceipt(null);
    setReviewSource(null);
  }, [client, reviewSource, workspaceId]);

  const reviewRecovery = useRef<AbortController | null>(null);
  const [recoveringReview, setRecoveringReview] = useState(false);
  const reviewSessionExpiry = (value: unknown): number => {
    if (typeof value === 'number') return value < 1e12 ? value * 1000 : value;
    if (typeof value === 'string') {
      const numeric = Number(value);
      if (Number.isFinite(numeric)) return numeric < 1e12 ? numeric * 1000 : numeric;
      return Date.parse(value);
    }
    if (value instanceof Date) return value.getTime();
    return Number.NaN;
  };
  const recoverReviewedExecution = async () => {
    if (reviewRecovery.current || !selectedGoal || !workspaceId) return;
    const requestGoal = selectedGoal;
    const requestGoalId = requestGoal.id;
    const requestGoalRevision = requestGoal.revision;
    const requestWorkspaceId = workspaceId;
    const requestScopeKey = selectedGoalId;
    const requestScopeGen = scopeGenRef.current;
    if (reviewFenceRef.current || requestScopeKey !== requestGoalId) return;
    const requestPending = pendingReviewedStart(client, requestWorkspaceId, requestGoalId);
    if (!requestPending) return;
    const requestCommandId = requestPending.args.command_id;
    const requestPendingSession = requestPending.session;
    const requestMeta = client.getSessionMeta();
    const now = Date.now();
    const pendingExpires = reviewSessionExpiry(requestPendingSession?.expires_at);
    const metaExpires = reviewSessionExpiry(requestMeta?.expires_at);
    if (!requestCommandId) return;
    if (requestPending.args.goal_id && requestPending.args.goal_id !== requestGoalId) return;
    if (requestPending.args.expected_workspace_id &&
        requestPending.args.expected_workspace_id !== requestWorkspaceId) return;
    if (!requestPendingSession || !requestMeta) {
        setStatusNotice("当前会话无法核对原执行命令。请在有权访问的目标中查看已关联任务。原执行结果仍待核实。");
        return;
    }
    if (requestPendingSession.instance_id !== requestMeta.instance_id ||
        requestPendingSession.csrf !== requestMeta.csrf) {
        setStatusNotice("当前会话无法核对原执行命令。请在有权访问的目标中查看已关联任务。原执行结果仍待核实。");
        return;
    }
    if (!Number.isFinite(pendingExpires) || pendingExpires <= now ||
        !Number.isFinite(metaExpires) || metaExpires <= now) {
        setStatusNotice("当前会话无法核对原执行命令。请在有权访问的目标中查看已关联任务。原执行结果仍待核实。");
        return;
    }
    const ctrl = createController();
    reviewRecovery.current = ctrl;
    setRecoveringReview(true);
    const liveScopeValid = () => {
      const live = reviewLiveScopeRef.current;
      const meta = client.getSessionMeta();
      if (!meta || !requestPendingSession) return false;
      if (meta.instance_id !== requestPendingSession.instance_id || meta.csrf !== requestPendingSession.csrf) return false;
      const currentMetaExpires = reviewSessionExpiry(meta.expires_at);
      if (!Number.isFinite(currentMetaExpires) || currentMetaExpires <= Date.now()) return false;
      if (reviewFenceRef.current) return false;
      if (scopeGenRef.current !== requestScopeGen) return false;
      return live.scopeKey === requestScopeKey && live.goalId === requestGoalId &&
        live.workspaceId === requestWorkspaceId && live.goalRevision === requestGoalRevision;
    };
    try {
      const receipt = await recoverReviewedStart(client, requestWorkspaceId, requestGoalId, ctrl.signal);
      if (ctrl.signal.aborted) return;
      const hasTask = Boolean(receipt.task_id);
      const lookupPending = Boolean(receipt.lookup_pending);
      if (hasTask === lookupPending) {
        if (liveScopeValid()) setStatusNotice('原执行回执状态矛盾，暂不能确认。请核对原执行命令。');
        return;
      }
      const receiptMatches = receipt.instance_id === requestPendingSession.instance_id &&
        receipt.command_id === requestCommandId &&
        receipt.goal_id === requestGoalId &&
        receipt.workspace?.workspace_id === requestWorkspaceId;
      if (!receiptMatches) {
        if (liveScopeValid()) setStatusNotice('原执行回执与当前核对不一致，暂不能确认。请核对原执行命令。');
        return;
      }
      if (hasTask) {
        if (!liveScopeValid()) return;
        setReviewReceipt(receipt);
        return;
      }
      if (!liveScopeValid()) return;
      const currentPending = pendingReviewedStart(client, requestWorkspaceId, requestGoalId);
      const binding = reviewCloseBindingRef.current;
      const currentPendingExpires = reviewSessionExpiry(currentPending?.session?.expires_at);
      const reopenedValid = Boolean(currentPending && currentPending === requestPending &&
        binding && binding.commandId === requestCommandId && binding.goalId === requestGoalId &&
        binding.workspaceId === requestWorkspaceId && binding.source.goal.id === requestGoalId &&
        binding.source.workspaceId === requestWorkspaceId &&
        binding.source.goal.revision === requestGoalRevision &&
        currentPending.args.command_id === requestCommandId &&
        currentPending.args.goal_id === requestGoalId &&
        currentPending.args.expected_workspace_id === requestWorkspaceId &&
        currentPending.args.expected_goal_revision === binding.source.goal.revision &&
        currentPending.args.expected_goal_revision === requestGoalRevision &&
        currentPending.session.instance_id === requestPendingSession.instance_id &&
        currentPending.session.csrf === requestPendingSession.csrf &&
        Number.isFinite(currentPendingExpires) && currentPendingExpires > Date.now());
      if (!reopenedValid || !binding) {
        setStatusNotice('原命令尚待派发，可核对原执行回执。');
        return;
      }
      setReviewRecoveredReceipt(receipt);
      setReviewReopened(true);
      reviewFenceRef.current = true;
      setReviewSource(binding.source);
    } catch (problem) {
      if (!ctrl.signal.aborted) setStatusNotice(problem instanceof Error ? problem.message : '未能核对原执行命令。');
    } finally {
      reviewRecovery.current = null;
      releaseController(ctrl);
      setRecoveringReview(false);
    }
  };

  useEffect(() => {
    if (!reviewReceipt || reviewReceipt.instance_id !== session.instance_id) return;
    setReviewReceipt(null);
    setReviewSource(null);
    if (reviewReceipt.goal_id !== selectedGoalId) return;
    if (reviewReceipt.task_id && reviewSource?.transcript && reviewSource.goal.id === reviewReceipt.goal_id &&
        reviewSource.workspaceId === reviewReceipt.workspace?.workspace_id) {
      setReviewedTranscript({ goalId: reviewReceipt.goal_id, workspaceId: reviewSource.workspaceId, instanceId: session.instance_id,
        taskId: reviewReceipt.task_id, entries: reviewSource.transcript });
    }
    handleGoalStarted(reviewReceipt);
  }, [handleGoalStarted, reviewReceipt, reviewSource, selectedGoalId, session.instance_id]);

  const proposalQuote = proposal?.csrf === session.csrf && proposal.args.expected_goal_revision === selectedGoal?.revision
    && currentChat?.budget?.needs_confirmation ? currentChat.budget : undefined;

  const handleSelectSuite = useCallback(
    async (suiteId: string, suiteRevision: string, reason: string) => {
      if (!selectedGoal || !canBoardApply) return;
      const sig = `${selectedGoal.id}\u0000${selectedGoal.revision}\u0000${suiteId}\u0000${suiteRevision}\u0000${reason}`;
      const commandId =
        suiteCommandRef.current?.signature === sig
          ? suiteCommandRef.current.commandId
          : nextCommandId('suite');
      suiteCommandRef.current = { signature: sig, commandId };

      const gen = scopeGenRef.current;
      const ctrl = createController();
      setSelectingSuite(true);
      setPreviewError('');
      try {
        const out = await client.applyBoard(
          {
            command_id: commandId,
            action: 'select_suite',
            goal_id: selectedGoal.id,
            expected_revision: selectedGoal.revision,
            suite_id: suiteId,
            suite_revision: suiteRevision,
            reason,
          },
          ctrl.signal,
        );
        if (ctrl.signal.aborted || gen !== scopeGenRef.current) return;
        const updated = out.goals.find(goal => goal.id === selectedGoal.id);
        if (!updated || out.instance_id !== session.instance_id || out.workspace?.workspace_id !== workspaceId ||
            out.receipt?.command_id !== commandId || out.receipt.target_id !== updated.id ||
            out.receipt.revision !== updated.revision || updated.suite?.suite_id !== suiteId ||
            updated.suite.suite_revision !== suiteRevision) {
          setPreviewError('选择回执与当前目标版本不符，请重新预览并核对套件。');
          return;
        }
        suiteCommandRef.current = null;
        setBoard(out);
        setStatusNotice(`已选用「${updated.suite.name || suiteId}」· 仅绑定到「${updated.title}」，未发起规划或执行。`);
      } catch (err: unknown) {
        if (ctrl.signal.aborted || gen !== scopeGenRef.current) return;
        if (!isUncertainWriteError(err)) {
          suiteCommandRef.current = null;
        }
        setPreviewError(err instanceof Error ? err.message : '选用套件失败。');
      } finally {
        releaseController(ctrl);
        if (gen === scopeGenRef.current) setSelectingSuite(false);
      }
    },
    [
      selectedGoal,
      canBoardApply,
      createController,
      client,
      releaseController,
      workspaceId,
      session.instance_id,
    ],
  );

  const openCreateTopicDialog = useCallback(() => {
    closeOtherDialogs('topic');
    setNarrowNavOpen(false);
    setDialogError('');
    topicCommandRef.current = null;
    setTopicDialogOpen(true);
  }, [closeOtherDialogs]);

  useEffect(() => {
    if (!goalDialogOpen) return;
    const ctrl = new AbortController();
    if (!checkRetry) {
      setCheckWorkspaces([]);
      setLastChecked('');
    }
    setCheckOptionsStatus('正在读取工程的可用检查…');
    void client.getRetryWorkspace('', ctrl.signal).then(out => {
      if (ctrl.signal.aborted) return;
      if (out.instance_id !== session.instance_id || (workspaceId && out.workspace?.workspace_id !== workspaceId)) {
        setCheckOptionsStatus('后台范围已变化，请刷新后核对可用检查。');
        return;
      }
      setLastChecked(new Date().toLocaleTimeString());
      setCheckWorkspaces(out.workspaces ?? []);
      setCheckOptionsStatus(out.workspaces?.some(w => w.evidence_verifiers?.some(v => Object.keys(v.checks).length))
        ? '' : '当前没有可选的已授权独立检查。');
    }).catch(err => {
      if (!ctrl.signal.aborted) setCheckOptionsStatus(
        err instanceof WebAPIError && err.status === 403 ? '当前会话无权读取可用检查。' : '暂时无法读取可用检查。');
    });
    return () => ctrl.abort();
  }, [client, goalDialogOpen, session.instance_id, workspaceId, checkRetry]);

  const openCreateGoalDialog = useCallback((topicId?: string) => {
    closeOtherDialogs('goal');
    setNarrowNavOpen(false);
    setDialogError('');
    setEditingChecksGoal(null);
    setRequiredChecks([]);
    setConfirmedCheckRemoval(false);
    goalCommandRef.current = null;
    setGoalTopicId(topicId ?? newTopicId ?? selectedGoal?.topic_id ??
      (board?.topics.length === 1 ? board.topics[0].id : ''));
    setCheckRetry(0);
    setGoalDialogOpen(true);
  }, [board?.topics, closeOtherDialogs, newTopicId, selectedGoal?.topic_id]);

  const openEditChecksDialog = () => {
    if (!selectedGoal || !canBoardApply) return;
    closeOtherDialogs('goal');
    setNarrowNavOpen(false);
    setDialogError('');
    setEditingChecksGoal(selectedGoal);
    setEditedCheckObjective(selectedGoal.objective ?? '');
    setRequiredChecks(selectedGoal.required_checks ?? []);
    setConfirmedCheckRemoval(false);
    goalCommandRef.current = null;
    setCheckRetry(0);
    setGoalDialogOpen(true);
  };

  const removedChecks = (editingChecksGoal?.required_checks ?? []).filter(
    check => !requiredChecks.some(item => check.id === item.id && check.scope === item.scope && check.verifier_ref === item.verifier_ref));
  const checksChanged = requiredChecks.length !== (editingChecksGoal?.required_checks?.length ?? 0) ||
    requiredChecks.some(check => !editingChecksGoal?.required_checks?.some(item => sameRequiredCheck(check, item)));
  const narrowedObjective = editedCheckObjective.trim();
  const removalReady = removedChecks.length === 0 || (confirmedCheckRemoval && Boolean(narrowedObjective) &&
    narrowedObjective !== (editingChecksGoal?.objective ?? '').trim());

  const handleCreateTopic = async (e: React.FormEvent) => {
    e.preventDefault();
    const title = topicTitle.trim();
    const summary = topicSummary.trim();
    if (!title) {
      setDialogError('请填写议题标题。');
      return;
    }
    const sig = `${title}\u0000${summary}`;
    const commandId =
      topicCommandRef.current?.signature === sig
        ? topicCommandRef.current.commandId
        : nextCommandId('topic');
    topicCommandRef.current = { signature: sig, commandId };

    const gen = scopeGenRef.current;
    const ctrl = createController();
    setDialogSubmitting(true);
    setDialogError('');
    try {
      const out = await client.applyBoard(
        {
          command_id: commandId,
          action: 'create_topic',
          title,
          summary,
        },
        ctrl.signal,
      );
      if (ctrl.signal.aborted || gen !== scopeGenRef.current) return;
      topicCommandRef.current = null;
      setBoard(out);
      const created = out.topics.find(topic => topic.id === out.receipt?.result_id);
      setNewTopicId(created?.id ?? '');
      if (created) {
        setFilterText('');
        setNarrowNavOpen(isNarrowNav);
      }
      setTopicTitle('');
      setTopicSummary('');
      setTopicDialogOpen(false);
      setStatusNotice(created ? `已创建议题「${title}」，可在该行新建目标。` : '议题已创建，未能核对编号，请在列表中选择所属议题。');
    } catch (err: unknown) {
      if (ctrl.signal.aborted || gen !== scopeGenRef.current) return;
      if (!isUncertainWriteError(err)) {
        topicCommandRef.current = null;
      }
      setDialogError(err instanceof Error ? err.message : '创建议题失败。');
    } finally {
      releaseController(ctrl);
      if (gen === scopeGenRef.current) {
        setDialogSubmitting(false);
      }
    }
  };

  const handleCreateGoal = async (e: React.FormEvent) => {
    e.preventDefault();
    if (goalSubmitBusy.current || !canBoardApply) return;
    if (editingChecksGoal && (!hasChecks || !checksChanged || !removalReady)) return;
    const title = editingChecksGoal?.title ?? goalTitle.trim();
    const tId = editingChecksGoal?.topic_id || goalTopic?.id;
    if (!tId) {
      setDialogError('请先选择或创建一个议题。');
      return;
    }
    if (!title) {
      goalTitleRef.current?.focus();
      setDialogError('请填写目标标题。');
      return;
    }
    if (!editingChecksGoal && existingGoal) {
      setDialogError('此议题已有同名目标，请换名或打开已有目标。');
      goalTitleRef.current?.focus();
      return;
    }
    const objective = goalObjective.trim() || title;
    const args = editingChecksGoal ? {
      action: 'update_goal',
      goal_id: editingChecksGoal.id,
      expected_revision: editingChecksGoal.revision,
      required_checks: requiredChecks,
      confirm_required_checks: true,
      ...(removedChecks.length ? { objective: narrowedObjective } : {}),
    } : {
      action: 'create_goal',
      topic_id: tId,
      title,
      objective,
      ...(requiredChecks.length ? { required_checks: requiredChecks, confirm_required_checks: true } : {}),
    };
    const sig = JSON.stringify([session.instance_id, args]);
    const commandId =
      goalCommandRef.current?.signature === sig
        ? goalCommandRef.current.commandId
        : nextCommandId('goal');
    goalCommandRef.current = { signature: sig, commandId };

    const gen = scopeGenRef.current;
    const ctrl = createController();
    goalSubmitBusy.current = true;
    setDialogSubmitting(true);
    setDialogError('');
    try {
      const out = await client.applyBoard(
        {
          command_id: commandId,
          ...args,
          expected_backend_instance_id: session.instance_id,
        },
        ctrl.signal,
      );
      if (ctrl.signal.aborted || gen !== scopeGenRef.current) return;
      goalCommandRef.current = null;
      setBoard(out);
      if (editingChecksGoal) {
        setGoalDialogOpen(false);
        setStatusNotice('已更新原目标的必验项。');
        return;
      }
      // 仅在服务端回执明确返回 result_id 且存在于目标列表时自动切换，绝不回退到不确定的末尾目标
      const rawResultId = out.receipt?.result_id?.trim() ?? '';
      const createdId =
        rawResultId && out.goals.some((g) => g.id === rawResultId) ? rawResultId : null;
      setGoalTitle('');
      setGoalObjective('');
      setGoalDialogOpen(false);
      if (createdId) {
        handleSelectGoal(createdId);
        setStatusNotice(`已创建目标「${title}」`);
      } else {
        setStatusNotice(`已创建目标「${title}」，未返回明确目标编号，未自动切换当前目标，请在左侧列表选择。`);
      }
    } catch (err: unknown) {
      if (ctrl.signal.aborted || gen !== scopeGenRef.current) return;
      if (!isUncertainWriteError(err)) {
        goalCommandRef.current = null;
      }
      setDialogError(err instanceof Error ? err.message : '保存目标失败。');
    } finally {
      goalSubmitBusy.current = false;
      releaseController(ctrl);
      if (gen === scopeGenRef.current) {
        setDialogSubmitting(false);
      }
    }
  };

  const handleLogoutClick = async () => {
    if (loggingOut) return;
    setLoggingOut(true);
    setLogoutError('');
    approval.resetOnScopeOrLogout();
    question.resetOnScopeOrLogout();
    draftQuestion.resetOnLogout();
    interaction.resetOnScopeOrLogout();
    setGoalStartSource(null);
    setTopicDialogOpen(false);
    setGoalDialogOpen(false);
    chatQueue.closeDialog();
    setTaskDetails({});
    abortInFlightRequests('logout');
    try {
      await onLogout();
    } catch (err: unknown) {
      const detail = err instanceof Error ? err.message : '无法确认服务端已清除当前会话。';
      setLogoutError(`注销失败，服务端尚未撤销当前网页会话（刷新后仍可能恢复），请重试：${detail}`);
      setNarrowNavOpen(false);
    } finally {
      setLoggingOut(false);
    }
  };

  // 按关键词筛选议题和目标
  const filteredTopics = useMemo(() => {
    if (!board) return [];
    const q = filterText.trim().toLowerCase();
    return board.topics
      .map((topic) => {
        const topicGoals = board.goals.filter((g) => g.topic_id === topic.id);
        if (!q) return { topic, goals: topicGoals };
        const topicMatch = topic.title.toLowerCase().includes(q);
        const matchedGoals = topicMatch
          ? topicGoals
          : topicGoals.filter(
              (g) =>
                g.title.toLowerCase().includes(q) ||
                (g.objective ?? '').toLowerCase().includes(q),
            );
        if (!topicMatch && matchedGoals.length === 0) return null;
        return { topic, goals: matchedGoals };
      })
      .filter((item): item is NonNullable<typeof item> => item !== null);
  }, [board, filterText]);

  const hasAnyHistory = Boolean(board && (board.topics.length > 0 || board.goals.length > 0));
  const hasChatEntries = Boolean(currentChat?.entries?.length);
  const archivedPlanning = reviewedTranscript && reviewedTranscript.entries === currentChat?.entries &&
    reviewedTranscript.goalId === selectedGoalId && reviewedTranscript.workspaceId === workspaceId &&
    reviewedTranscript.instanceId === session.instance_id && reviewedTranscript.taskId === activeTaskId;

  const presalesDraft = selectedGoal?.suite?.suite_id === PRESALES_SUIT_ID ? currentReviewDelivery(selectedGoal) : undefined;
  const canShowGoalPlan = Boolean(selectedGoal && !selectedGoal.current_task &&
    (canProposeGoal || canPlanGoal) && (!selectedGoal.suite || selectedGoal.suite.suite_id === 'teda/coding'));
  const canAuthorizeReview = Boolean(reviewSource && selectedGoal?.id === reviewSource.goal.id &&
    selectedGoal.revision === reviewSource.goal.revision && !selectedGoal.pending_question && canReviewAfterRun(selectedGoal) &&
    workspaceId === reviewSource.workspaceId && session.csrf === reviewSource.session.csrf &&
    !currentPendingApproval && !currentChat?.budget?.needs_confirmation && !draftQuestion.blocksQueue &&
    !sendingChat && !isChatRunning && !handoffBusy && !awaitingReviewedStart);

  const goalConversationAgents = selectedGoal?.spec_revision && workspaceId &&
    hasBoardFunction(capabilities, 'ui.goals.conversation.get') && hasBoardFunction(capabilities, 'ui.goals.conversation.send')
    ? capabilities?.chat.goal_conversation?.agent_refs ?? [] : [];

  const shellClassName = [
    'workbench-shell',
    isNarrowNav
      ? 'layout-narrow-nav'
      : isNarrowInspector
        ? 'layout-narrow-inspector'
        : '',
  ]
    .filter(Boolean)
    .join(' ');

  const activeAssistant = activeAssistantIndex(currentChat?.entries);
  const dataDisplay = useDisplayContext(client, session.instance_id, workspaceId,
    !agentsOpen && allowsDataDisplay(capabilities, session.instance_id, workspaceId),
    JSON.stringify([currentScopeKey, currentChat?.conversation_ref]), workspaceLabel);
  const displayForEntry = useCompletedAssistantEntries(currentChat, dataDisplay);
  const lifecycleNotice = (!trash?.dialog && trash?.notice) || projectView?.routeNotice;

  return (
    <ResourceProvider client={client} workspaceId={workspaceId}>
      {trash ? <TrashDialog controls={trash} openTarget={entry => {
        if (entry.kind === 'goal' && entry.projectId === (projectView?.projectId ?? '')) {
          if (entry.workspaceId !== trashWorkspace || !board?.goals.some(goal => goal.id === entry.id)) return;
          return () => handleSelectGoal(entry.id);
        }
        return projectView?.openRestored?.(entry);
      }} /> : null}
      <div
        className={shellClassName}
        style={agentsOpen ? { display: 'none' } : undefined}
        inert={agentsOpen}
      >
      {activeDrawer ? (
        <div
          className="drawer-backdrop"
          aria-hidden="true"
          onClick={closeActiveDrawer}
        />
      ) : null}

      {sidebarVisible ? (
        <aside
          ref={sidebarRef}
          id="workbench-sidebar"
          className={`wb-sidebar${isNarrowNav ? ' drawer-mode' : ''}`}
          role={isNarrowNav ? 'dialog' : undefined}
          aria-modal={isNarrowNav ? 'true' : undefined}
          aria-label="议题与目标导航"
          tabIndex={isNarrowNav ? -1 : undefined}
        >
          <div className="wb-sidebar-header">
            <BrandMark subtitle={workspaceLabel} />
            {isNarrowNav ? (
              <button
                type="button"
                className="btn btn-ghost btn-sm"
                onClick={closeNavDrawer}
                data-drawer-initial-focus="true"
              >
                <CloseOutlined aria-hidden="true" />
                <span>关闭</span>
              </button>
            ) : null}
          </div>

          <div className="wb-sidebar-search">
            <label htmlFor="board-filter-input" className="sr-only">
              筛选议题与目标
            </label>
            <div className="search-input-wrap">
              <span className="search-input-icon" aria-hidden="true">
                <SearchOutlined aria-hidden="true" />
              </span>
              <input
                id="board-filter-input"
                type="search"
                className="text-input"
                value={filterText}
                onChange={(e) => setFilterText(e.target.value)}
                placeholder="搜索议题或目标..."
              />
            </div>
            <div className="wb-sidebar-create-row">
              <button
                type="button"
                className="btn btn-sm wb-sidebar-create-btn"
                disabled={!canBoardApply}
                onClick={openCreateTopicDialog}
              >
                <PlusOutlined aria-hidden="true" />
                <span>新建议题</span>
              </button>
              <button
                type="button"
                className="btn btn-sm wb-sidebar-create-btn"
                disabled={!canBoardApply || !board?.topics.length}
                onClick={() => openCreateGoalDialog()}
              >
                <PlusOutlined aria-hidden="true" />
                <span>新建目标</span>
              </button>
              {selectedGoal ? (
                <button type="button" className="btn btn-sm wb-sidebar-create-btn"
                  disabled={!canBoardApply} onClick={openEditChecksDialog}>
                  修改必验项
                </button>
              ) : null}
            </div>
          </div>

          <div className="wb-sidebar-toolbar">
            <span className="wb-sidebar-section-label">议题与目标</span>
            <button
              type="button"
              className="btn btn-sm wb-sidebar-action-btn"
              disabled={!canBoardGet || boardLoading}
              onClick={handleRefreshAll}
            >
              <ReloadOutlined aria-hidden="true" />
              <span>刷新</span>
            </button>
          </div>

          <div className="wb-list-scroll">
            <button
              type="button"
              className={`wb-home-link${selectedGoalId === null ? ' active' : ''}`}
              aria-current={selectedGoalId === null ? 'page' : undefined}
              onClick={() => handleSelectGoal(null)}
            >
              <span className="wb-home-link-left">
                <MessageOutlined aria-hidden="true" />
                <span>工作台咨询</span>
              </span>
            </button>

            {boardError ? (
              <div className="status-banner error" role="alert" style={{ marginBottom: 10 }}>
                {boardError}
              </div>
            ) : null}

            {filteredTopics.length === 0 ? (
              <div className="wb-sidebar-empty">
                {hasAnyHistory ? '没有匹配的议题或目标。' : '当前工作区暂无议题与目标，可点击上方新建。'}
              </div>
            ) : (
              filteredTopics.map(({ topic, goals }) => (
                <div key={topic.id} className="topic-group">
                  <div className="topic-header">
                    <span className="topic-title-text" title={topic.title}>
                      {topic.title}
                    </span>
                    <span className="topic-count">{goals.length}</span>
                    {canBoardApply && <button type="button" className="btn btn-ghost btn-sm"
                      aria-label={`在此新建目标 · ${topic.title}`}
                      onClick={() => { setNewTopicId(topic.id); openCreateGoalDialog(topic.id); }}>
                      在此新建目标
                    </button>}
                  </div>
                  <div className="goal-list">
                    {goals.map((goal) => {
                      const isActive = selectedGoalId === goal.id;
                      return (
                        <div key={goal.id} className="trash-row">
                        <button
                          type="button"
                          className={`goal-item${isActive ? ' active' : ''}`}
                          aria-current={isActive ? 'true' : undefined}
                          onClick={() => handleSelectGoal(goal.id)}
                        >
                          <span className="goal-item-title" title={goal.objective || goal.title}>
                            {goalDisplayTitle(goal)}
                          </span>
                          <span className="goal-item-meta">
                            <span>{goal.status_label || goal.status}</span>
                            {draftByScope[goal.id]?.trim() && <span className="goal-meta-pill">未发送草稿</span>}
                            {goal.suite ? (
                              <span className="goal-meta-pill">
                                {goal.suite.name || goal.suite.suite_id}
                              </span>
                            ) : null}
                            {goal.pending_question ? (
                              <span className="goal-meta-pill warn">
                                {goal.pending_question.kind === 'secret' &&
                                String(goal.pending_question.secret?.delivery_state ?? '').trim().toLowerCase() ===
                                  'uncertain'
                                  ? '凭据未确认'
                                  : '待答'}
                              </span>
                            ) : null}
                            {goal.current_task?.pending_approval ? (
                              <span className="goal-meta-pill warn">
                                {isSteerAcceptanceReviewApproval(
                                  goal.current_task.pending_approval,
                                ) ||
                                goal.current_task.stage === 'pending_review' ||
                                goal.current_task.status === 'pending_review'
                                  ? '待人工复核'
                                  : '待审批'}
                              </span>
                            ) : null}
                          </span>
                        </button>
                        {trash && trashWorkspace && trashWritable && goal.revision >= 1 ? <TrashButton
                          target={goalTrashTarget({ id: projectView?.projectId ?? '', label: trashProjectLabel, workspaceId: trashWorkspace },
                            { id: goal.id, label: goalDisplayTitle(goal), revision: goal.revision })}
                          onRemove={trash.confirm} /> : null}
                        </div>
                      );
                    })}
                  </div>
                </div>
              ))
            )}
          </div>

          <div className="wb-sidebar-footer">
            <span className="wb-session-indicator">
              <span className="status-dot" aria-hidden="true" />
              <span className="wb-session-indicator-text">{projectView?.label ?? '已连接本地实例'}</span>
            </span>
            <button
              type="button"
              className="btn btn-sm btn-ghost"
              disabled={loggingOut}
              onClick={handleLogoutClick}
            >
              <LogoutOutlined aria-hidden="true" />
              <span>{loggingOut ? '注销中...' : projectView ? '注销本项目会话' : '注销'}</span>
            </button>
          </div>
        </aside>
      ) : null}

      <main ref={mainRef} className="wb-main">
        <header className="wb-main-header">
          <div className="wb-main-header-left">
            {isNarrowNav && <BrandLink />}
            {isNarrowNav ? (
              <button
                ref={navTriggerRef}
                type="button"
                className="btn btn-sm"
                aria-expanded={narrowNavOpen}
                aria-controls="workbench-sidebar"
                onClick={openNavDrawer}
              >
                <MenuOutlined aria-hidden="true" />
                <span>导航</span>
              </button>
            ) : null}

            <div className="wb-main-heading-group">
              <div className="wb-main-title-row">
                <h1 className="wb-main-title" title={selectedGoal ? selectedGoal.objective || selectedGoal.title : '首次咨询与工作台'}>
                  {selectedGoal ? goalDisplayTitle(selectedGoal) : '首次咨询与工作台'}
                </h1>
                {selectedGoal ? (
                  <span className="badge accent">{selectedGoal.status_label || selectedGoal.status}</span>
                ) : null}
                {l3Selection.mode === 'independent' || l3Selection.mode === 'fixed_adviser' ? (
                  <span className="badge" title={l3Selection.adviserSummary} data-testid="l3-adviser-badge">
                    {l3Selection.adviserSummary}
                  </span>
                ) : l3Selection.mode === 'error' ? (
                  <span className="badge danger" data-testid="l3-adviser-badge">
                    L3 配置错误
                  </span>
                ) : null}
              </div>
              {selectedGoal?.objective && selectedGoal.objective.trim() !== selectedGoal.title.trim() ? (
                <div className="wb-main-sub" title={selectedGoal.objective}>
                  {selectedGoal.objective}
                </div>
              ) : !selectedGoal ? (
                <div className="wb-main-sub" title={workspaceLabel}>
                  {workspaceLabel}
                </div>
              ) : null}
            </div>
          </div>

          <div className="wb-main-header-actions">
            <button
              ref={presalesEntryRef}
              type="button"
              className="btn btn-sm"
              aria-pressed={presalesConsultationOpen}
              onClick={openPresalesConsultation}
            >
              客服
            </button>
            <button
              type="button"
              className={`btn btn-sm ${l2DrilldownOpen ? 'btn-primary' : ''}`}
              aria-pressed={l2DrilldownOpen}
              onClick={() => setL2DrilldownOpen(v => !v)}
            >
              执行进度
            </button>
            <ThemeToggle />
            {hasChatEntries && canShowGoalPlan && !boundGoalOffer && (
              <button type="button" className="btn btn-sm" onClick={handlePlanCurrentGoal}
                disabled={proposalBlocked && !selectedGoal?.pending_question}>
                {selectedGoal?.plan_question?.status === 'answered' ? '继续规划' : '完善方案'}
              </button>
            )}
            {hasChatEntries && canShowGoalPlan && canGoalsStart && (
              <button type="button" className="btn btn-sm" onClick={boundGoalOffer ? handlePlanCurrentGoal : handleOpenGoalStartFromGoal}>查看执行条件</button>
            )}
            {selectedGoal && workspaceId && goalConversationAgents.map(agentRef => (
              <button key={agentRef} type="button" className="btn btn-sm" onClick={() => {
                const goalConversation = {
                  goalId: selectedGoal.id, agentRef, text: composerText, workspaceId, instanceId: session.instance_id,
                };
                closeOtherDialogs();
                if (projectView?.onGoalConversation) projectView.onGoalConversation(goalConversation);
                else {
                  setBoardConversation({ projectId: '', cardId: '', goalConversation });
                  openAgents();
                }
              }}>原目标对话 · {capabilities?.chat.agents.find(agent => agent.ref === agentRef)?.label || agentRef}</button>
            ))}
            {selectedGoal ? (
              <button
                type="button"
                className="btn btn-sm"
                aria-controls="workbench-interaction-tools"
                onClick={handleOpenInteractionTools}
              >
                <GlobalOutlined aria-hidden="true" />
                <span>浏览器与桌面</span>
                {interaction.pendingProposals.length > 0 ? (
                  <span className="badge warn">{interaction.pendingProposals.length}</span>
                ) : null}
              </button>
            ) : null}
            <button
              type="button"
              className="btn btn-sm"
              aria-haspopup="dialog"
              disabled={!budget.availability.prefsGet}
              title={
                budget.availability.prefsGet
                  ? '查看或修改宿主的受管任务预算偏好'
                  : budget.availability.unavailableReasons['ui.task_budget.prefs_get'] ||
                    '当前后台未开放全局任务预算偏好'
              }
              onClick={() => {
                closeOtherDialogs('budgetPrefs');
                budget.openPrefs();
              }}
            >
              <SlidersOutlined aria-hidden="true" />
              <span>预算偏好</span>
            </button>
            {trash ? <TrashLauncher controls={trash} /> : null}
            {projectView?.removeProject ? <button type="button" className="btn btn-sm trash-button" disabled={!trash?.hostAvailable}
              aria-haspopup="dialog" aria-label={`${projectView.mounted ? '移除项目' : '删除项目'} ${trashProjectLabel}`}
              onClick={projectView.removeProject}>{projectView.mounted ? '移除项目' : '删除项目'}</button> : null}
            {projectView ? (
              <>
                {projectView.origin && <button type="button" className="btn btn-sm" onClick={projectView.origin.onReturn}>
                  {projectView.origin.label}
                </button>}
                <button type="button" className="btn btn-sm" onClick={projectView.onBack}>回总看板</button>
              </>
            ) : (
              <button
                ref={agentsTriggerRef}
                type="button"
                className="btn btn-sm"
                aria-label="智能体看板"
                aria-expanded={agentsOpen}
                onClick={openAgents}
              >
                <MessageOutlined aria-hidden="true" />
                <span>智能体</span>
              </button>
            )}
            <button
              ref={inspectorTriggerRef}
              type="button"
              className="btn btn-sm"
              aria-haspopup="dialog"
              aria-controls="workbench-inspector"
              onClick={openInspectorFromButton}
            >
              <SlidersOutlined aria-hidden="true" />
              <span>显示详情</span>
            </button>
          </div>
        </header>

        {l2DrilldownOpen ? (
          <dialog className="task-progress-dialog" ref={progressDialog} aria-label="执行进度"
            onClose={() => setL2DrilldownOpen(false)}>
            <L2DrilldownLiveContainer showHome
              serviceUnavailable={!canTasksList || !hasBoardFunction(capabilities, 'ui.tasks.list')
                ? capError || capabilities?.tasks?.reason || '当前工程未连接执行服务或未开放任务读取。' : undefined}
              retryService={refreshCapabilities}
              client={client}
              instanceId={session.instance_id}
              workspaceId={workspaceId ?? ''}
              selectedGoal={selectedGoal}
              taskDetail={taskDetail}
              taskEvents={taskEvents}
              onBackToL3={() => progressDialog.current?.close()}
            />
          </dialog>
        ) : null}

        {lifecycleNotice ? <p className="trash-notice" role="status">{lifecycleNotice}</p> : null}
        {logoutError ? (
          <div className="status-banner error wb-cap-banner" role="alert" aria-live="assertive">
            {logoutError}
          </div>
        ) : null}

        {capError ? (
          <div
            className="status-banner warn wb-cap-banner"
            role="status"
            aria-live="polite"
            data-testid="capability-error-banner"
          >
            <span>{capError}</span>
            <button
              type="button"
              className="btn btn-sm"
              onClick={handleRetryCapabilities}
            >
              重试读取能力
            </button>
          </div>
        ) : null}

        {onSessionTransition &&
        (handoffError ||
          handoffHint?.state === 'active' ||
          handoffHint?.state === 'paused' ||
          handoffHint?.state === 'error' ||
          handoffHint?.state === 'stopped') ? (
          <div
            className={`status-banner ${handoffError || handoffHint?.state === 'error' ? 'warn' : 'info'} wb-cap-banner`}
            role="status"
            aria-live="polite"
            data-testid="managed-handoff-banner"
          >
            <div>
              {handoffHint?.state === 'active' ? (
                <span>
                  已受控切换至同工程受管执行服务（实例{' '}
                  <span className="mono">{session.instance_id}</span>
                  ），当前查看与审批均直连受管实例。
                </span>
              ) : handoffHint?.state === 'paused' || handoffPaused ? (
                <span>
                  已暂停切换至受管执行服务，保留基础咨询模式与原草稿。
                </span>
              ) : handoffError ? (
                <span>{handoffError}</span>
              ) : (
                <span>{handoffHint?.reason || '当前工程受管执行服务状态变化。'}</span>
              )}
            </div>
            <div style={{ display: 'flex', gap: 8, flexWrap: 'wrap', marginTop: 6 }}>
              {handoffHint?.state === 'active' ? (
                <button
                  type="button"
                  className="btn btn-sm"
                  disabled={handoffBusy}
                  onClick={() => void handleRevokeManagedHandoff()}
                >
                  {handoffBusy ? '撤回中...' : '撤回至普通咨询'}
                </button>
              ) : (
                <button
                  type="button"
                  className="btn btn-sm btn-primary"
                  disabled={handoffBusy}
                  onClick={() => {
                    lastAutoAttemptKeyRef.current = '';
                    void performManagedHandoff({
                      expectedInstanceId:
                        handoffHint?.state === 'ready' ? handoffHint.target_instance_id : undefined,
                      expectedConfigRevision:
                        handoffHint?.state === 'ready' ? handoffHint.config_revision : undefined,
                      manual: true,
                    });
                  }}
                >
                  {handoffBusy
                    ? '正在核验并切换...'
                    : handoffError
                      ? '重试连接受管服务'
                      : '连接受管服务'}
                </button>
              )}
            </div>
          </div>
        ) : null}

        {!selectedGoal && board?.goals.some((g) => Boolean(g.current_task?.pending_approval)) ? (
          (() => {
            const pendingGoal = board.goals.find((g) => Boolean(g.current_task?.pending_approval));
            if (!pendingGoal || !pendingGoal.current_task?.pending_approval) return null;
            const approvalScope = describeApprovalScope(
              null,
              pendingGoal.current_task.pending_approval,
              pendingGoal,
            );
            return (
              <div
                className="t55-focus-banner wb-cap-banner"
                role="region"
                aria-label="同工程目标待审批提醒"
                data-testid="home-pending-approval-banner"
              >
                <div className="t55-focus-banner-body">
                  <div className="t55-focus-banner-head">
                    <span className="badge warn">需要你审批 · {approvalScope.kindLabel}</span>
                    <span className="badge mono">任务 {pendingGoal.current_task.task_id}</span>
                  </div>
                  <div className="t55-focus-banner-text">
                    {pendingGoal.title} · {approvalScope.actionHeadline}
                  </div>
                </div>
                <div className="t55-focus-banner-actions">
                  <button
                    type="button"
                    className="btn btn-sm btn-primary"
                    onClick={() => handleSelectGoal(pendingGoal.id)}
                  >
                    查看并审批
                  </button>
                </div>
              </div>
            );
          })()
        ) : null}

        {l3ConfigError ? (
          <div
            className="status-banner error wb-cap-banner"
            role="alert"
            aria-live="assertive"
            data-testid="l3-config-error-banner"
          >
            <div>
              <strong>L3 模型配置错误：</strong>
              {l3ConfigError}
            </div>
            <div className="field-help">
              已阻止静默外发，不会自动改用 mcode 或 Codex；请修复 L3 配置文件或环境变量后重启后台。
            </div>
          </div>
        ) : null}

        <TaskBudgetBanner
          binding={budget.binding}
          dialogOpen={budget.dialog === 'alert'}
          submitting={budget.submitting}
          onOpen={() => {
            closeOtherDialogs('budgetAlert');
            budget.openAlert();
          }}
        />

        {selectedGoal && currentPendingQuestion ? (() => {
          const secretUncertain =
            currentPendingQuestion.kind === 'secret' &&
            String(currentPendingQuestion.secret?.delivery_state ?? '').trim().toLowerCase() === 'uncertain';
          return (
          <div className="t55-focus-banner wb-cap-banner" role="region" aria-label="当前目标待答提醒">
            <div className="t55-focus-banner-body" role="status" aria-live="polite">
              <div className="t55-focus-banner-head">
                <span className="badge warn">
                  {secretUncertain
                    ? '凭据交付未确认 · 禁止重发'
                    : `待答 · ${currentPendingQuestion.kind_label || currentPendingQuestion.kind}`}
                </span>
                <span className="badge mono">{currentPendingQuestion.id}</span>
                <span className="badge mono">
                  r{selectedGoal.revision} · q{currentPendingQuestion.question_revision}
                </span>
              </div>
              <div className="t55-focus-banner-text">
                <strong>
                  {secretUncertain
                    ? '凭据交付未确认（待向接收方核对）：'
                    : `目标待答问题（${currentPendingQuestion.kind_label || currentPendingQuestion.kind}）：`}
                </strong>
                {currentPendingQuestion.prompt}
              </div>
              <div className="field-help">
                {formatFormalQuestionBannerHint(currentPendingQuestion)}
              </div>
            </div>
            <div className="t55-focus-banner-actions">
              {selectedGoal.deliveries?.length ? (
                <button type="button" className="btn btn-sm" onClick={handleViewDelivery}>查看交付</button>
              ) : null}
              <button
                type="button"
                className="btn btn-sm btn-primary"
                onClick={() =>
                  effectivePendingBridge.onOpenQuestion?.(selectedGoal, currentPendingQuestion)
                }
              >
                {secretUncertain ? '查看核对状态' : '打开作答弹窗'}
              </button>
            </div>
          </div>
          );
        })() : null}

        {selectedGoal && pendingApprovalTarget && currentApprovalScope ? (
          (() => {
            const isSteerReview =
              isSteerAcceptanceReviewApproval(
                pendingApprovalTarget.matchedPerm ?? pendingApprovalTarget.approvalRef,
              ) ||
              pendingApprovalTarget.taskStage === 'pending_review' ||
              selectedGoal.current_task?.stage === 'pending_review' ||
              selectedGoal.current_task?.status === 'pending_review';
            return (
              <div
                className="t55-focus-banner wb-cap-banner"
                role="region"
                aria-label={isSteerReview ? '当前目标待人工复核提醒' : '当前目标待审批提醒'}
                data-testid={isSteerReview ? 'ts-focus-review-banner' : undefined}
              >
                <div className="t55-focus-banner-body">
                  <div className="t55-focus-banner-head">
                    <span className="badge warn">
                      {isSteerReview
                        ? '需要人工复核 · 冻结候选验收（非执行审批）'
                        : `需要你审批 · ${currentApprovalScope.kindLabel}`}
                    </span>
                    <span className="badge mono">任务 {pendingApprovalTarget.taskId}</span>
                  </div>
                  <div className="t55-focus-banner-text">
                    {isSteerReview
                      ? pendingApprovalTarget.approvalRef.purpose ||
                        currentApprovalScope.actionHeadline
                      : currentApprovalScope.actionHeadline}
                  </div>
                  {!isSteerReview &&
                  currentApprovalScope.readableSummary &&
                  currentApprovalScope.readableSummary !== selectedGoal.title &&
                  !currentApprovalScope.actionHeadline.includes(
                    currentApprovalScope.readableSummary,
                  ) ? (
                    <div className="field-help">{currentApprovalScope.readableSummary}</div>
                  ) : null}
                </div>
                <div className="t55-focus-banner-actions">
                  <button
                    type="button"
                    className="btn btn-sm btn-primary"
                    onClick={() =>
                      effectivePendingBridge.onOpenApproval?.(
                        selectedGoal,
                        pendingApprovalTarget.approvalRef,
                        pendingApprovalTarget.matchedTaskDetail,
                        pendingApprovalTarget.taskId,
                      )
                    }
                  >
                    {isSteerReview ? '打开冻结候选复核' : '打开审批确认'}
                  </button>
                </div>
              </div>
            );
          })()
        ) : null}

        {selectedGoal ? (
          <InteractionFocusBanner
            goal={selectedGoal}
            pendingProposals={interaction.pendingProposals}
            awaitingReceiptProposals={interaction.awaitingReceiptProposals}
            activeOrReconcilableReceipts={interaction.activeOrReconcilableReceipts}
            uncertainWrite={interaction.uncertainWrite}
            verifyingUncertain={interaction.verifyingUncertain}
            canStop={interaction.availability.funcs.stop}
            canReconcile={interaction.availability.funcs.reconcile}
            stoppingTarget={interaction.stoppingTarget}
            reconcilingReceiptId={interaction.reconcilingReceiptId}
            onOpenApproval={guardedInteraction.openApprovalDialog}
            onOpenReceipt={guardedInteraction.openReceiptDialog}
            onStopProposal={(proposalId) => void interaction.requestStop(proposalId)}
            onReconcileReceipt={(receipt) => void interaction.reconcileReceipt(receipt)}
            onVerifyUncertainReadOnly={() => void interaction.verifyReadOnlyAfterUncertain()}
            onOpenToolsPanel={handleOpenInteractionTools}
          />
        ) : null}

        <PresalesStoreDialog controller={store} open={presalesDialogOpen} initialTab={storeTab}
          onClose={() => setPresalesDialogOpen(false)} />
        {saveDiscussion && <SaveGoalDialog client={client} session={session} caps={capabilities}
          projectName={projectView?.label || workspaceLabel} source="工程咨询 · 上一条消息" words={saveDiscussion}
          onClose={() => setSaveDiscussion('')} onSaved={(out, goal) => {
            applyBoardSafely(out);
            setSaveDiscussion('');
            setStatusNotice(`已保存「${goal.title}」为待规划目标，未启动执行。`);
          }} />}
        <PresalesConsultationView
          key={JSON.stringify([session.instance_id, workspaceId])}
          store={store} session={session} onManageStore={openStore} saveRequest={saveRequest}
          visible={presalesConsultationOpen}
          focusNonce={presalesConsultationFocus}
          client={client}
          instanceId={session.instance_id}
          workspaceId={workspaceId ?? ''}
          configRevision={configRevision}
          workspaceLabel={workspaceLabel}
          projectLabel={projectView?.label ?? workspaceLabel}
          capabilities={capabilities}
          board={board}
          onExit={exitPresalesConsultation}
          onBoardUpdate={applyBoardSafely}
          onInstanceMismatch={handleInstanceMismatch}
          onOpenGoal={handleOpenPresalesGoal}
          onOpenScoreQuestion={(goalId) => {
            const scoreGoal = board?.goals.find((goal) => goal.id === goalId);
            if (scoreGoal) handleOpenScoreQuestion(scoreGoal);
          }}
        />

        <div className="wb-conversation" style={presalesConsultationOpen ? { display: 'none' } : undefined}>
          <div className="wb-conversation-inner">
            {currentChat && showTurnProgress ? (
              <ChatTurnProgress
                key={currentTurnKey}
                chat={currentChat}
                running={isChatRunning}
                disconnected={disconnectedTurnKey === currentTurnKey}
                planning={planningTurn}
                onSupplement={selectedGoal && !proposalBlocked && canProposeGoal && currentChat.conversation_ref &&
                  !selectedGoal.pending_question && !currentChat.draft_question && !currentChat.error && !boundGoalOffer
                  ? requestMissingPlan : undefined}
                goalTitle={selectedGoal?.title}
                offer={boundGoalOffer?.command_id === currentChat.last_command_id ? boundGoalOffer ?? undefined : undefined}
                needsAnswer={Boolean(draftQuestion.binding)}
                detailsOpen={turnDetailsOpen}
                onOpenDetails={() => setChatDetailSelection({ scope: chatDetailScope, kind: 'progress', turnKey: currentTurnKey })}
                onCloseDetails={closeChatDetail}
                cancel={isChatRunning ? (
                  <button type="button" className="btn btn-sm btn-danger" onClick={() => void handleCancelChat()}>
                    <StopOutlined aria-hidden="true" />
                    <span>中断本轮 (Esc)</span>
                  </button>
                ) : null}
              />
            ) : null}

            {restoration.pending && (restoration.failed ? (
              <div className="chat-entry status" role="alert">
                <p>无法核对原对话。草稿已保留，没有重发消息。</p>
                <button className="btn btn-sm" type="button" onClick={restoration.retry}>重新读取</button>
                <button className="btn btn-sm" type="button" onClick={restoration.forget}>另开对话</button>
              </div>
            ) : <div className="chat-entry status" role="status">正在读取原对话…</div>)}
            {!hasChatEntries && !restoration.pending && !selectedGoal ? (
              <section className="empty-stage" aria-label="工作台开始指引">
                <BrandEmblem />
                <div className="empty-stage-eyebrow">{workspaceLabel}</div>
                <h2>直接描述你的目标或问题</h2>
                <p className="empty-stage-desc">
                  在下方发起首次咨询，或创建持久议题与目标后按依据选用套件推进。
                </p>

                <div className="empty-context-bar" aria-label="当前工作区上下文">
                  <span className="empty-context-item">
                    <span>议题与目标</span>
                    <strong>
                      {board
                        ? `${board.summary.topic_count} 个议题 · ${board.summary.goal_count} 个目标`
                        : '加载中'}
                    </strong>
                  </span>
                  <span className="empty-context-divider" aria-hidden="true">
                    /
                  </span>
                  <span className="empty-context-item">
                    <span>L3 顾问</span>
                    <strong>{defaultAgentLabel}</strong>
                  </span>
                  <span className="empty-context-divider" aria-hidden="true">
                    /
                  </span>
                  <span className="empty-context-item">
                    <span>L2 执行</span>
                    <strong>
                      {capabilities?.tasks?.execution_available
                        ? l3Selection.mode === 'independent' || l3Selection.mode === 'fixed_adviser'
                          ? '执行服务就绪（与 L3 独立）'
                          : '执行服务就绪'
                        : '基础咨询模式'}
                    </strong>
                  </span>
                </div>

                <div className="empty-actions">
                  <button
                    type="button"
                    className="btn btn-soft"
                    disabled={!canBoardApply}
                    onClick={openCreateTopicDialog}
                  >
                    <FolderAddOutlined aria-hidden="true" />
                    <span>新建议题</span>
                  </button>
                  {board?.topics.length ? (
                    <button
                      type="button"
                      className="btn"
                      disabled={!canBoardApply}
                      onClick={() => openCreateGoalDialog()}
                    >
                      <PlusOutlined aria-hidden="true" />
                      <span>新建目标</span>
                    </button>
                  ) : null}
                  {board?.goals.length ? (
                    <button
                      type="button"
                      className="btn"
                      onClick={() => handleSelectGoal(board.goals[0].id)}
                    >
                      <SlidersOutlined aria-hidden="true" />
                      <span>打开最近目标</span>
                    </button>
                  ) : null}
                  <button type="button" className="btn" onClick={focusComposer}>
                    <EditOutlined aria-hidden="true" />
                    <span>开始输入</span>
                  </button>
                  <button type="button" className="btn" aria-haspopup="dialog" onClick={openInspectorFromButton}>
                    <SlidersOutlined aria-hidden="true" />
                    <span>查看工作区详情</span>
                  </button>
                </div>
              </section>
            ) : null}

            {!hasChatEntries && !restoration.pending && selectedGoal ? (
              <section className="empty-stage" aria-label="当前目标开始指引">
                <BrandEmblem />
                <div className="empty-stage-eyebrow">
                  {selectedTopic ? `议题 · ${selectedTopic.title}` : '当前目标'}
                </div>
                <h2>{presalesDraft
                  ? `客服草稿 v${presalesDraft.version} · ${presalesDeliveryLabel(presalesDraft, isPresalesDeliveryWithdrawn(presalesDraft, selectedGoal.presales_check))}`
                  : '围绕当前目标继续推进'}</h2>
                <p className="empty-stage-desc">
                  {presalesDraft ? '在目标详情查看本次草稿、查证依据与人工决定。客服稿不会自动发给顾客。'
                    : selectedGoal.suite
                    ? `已绑定套件「${selectedGoal.suite.name || selectedGoal.suite.suite_id}」。可在下方继续沟通细节，或在详情面板核对步骤与依据。`
                    : '可以先请顾问给出方案、交付范围和核验办法。'}
                </p>

                <div className="empty-context-bar" aria-label="当前目标上下文">
                  <span className="empty-context-item">
                    <span>状态</span>
                    <strong>
                      {selectedGoal.status_label || selectedGoal.status} (r{selectedGoal.revision})
                    </strong>
                  </span>
                  <span className="empty-context-divider" aria-hidden="true">
                    /
                  </span>
                  <span className="empty-context-item">
                    <span>套件</span>
                    <strong>
                      {selectedGoal.suite
                        ? selectedGoal.suite.name || selectedGoal.suite.suite_id
                        : '尚未选用'}
                    </strong>
                  </span>
                  <span className="empty-context-divider" aria-hidden="true">
                    /
                  </span>
                  <span className="empty-context-item">
                    <span>任务</span>
                    <strong>
                      {selectedGoal.current_task
                        ? selectedGoal.current_task.status_label || selectedGoal.current_task.status
                        : '暂无关联任务'}
                    </strong>
                  </span>
                </div>

                {selectedGoal.objective ? (
                  <div className="empty-objective-box">
                    <div className="empty-objective-label">目标说明</div>
                    <div>{selectedGoal.objective}</div>
                  </div>
                ) : null}

                <div className="empty-actions">
                  {presalesDraft ? (
                    <button type="button" className="btn btn-primary" onClick={handleViewDelivery}>
                      查看客服草稿与决定
                    </button>
                  ) : canShowGoalPlan || (canPreview && canGoalsStart) ? (
                    <button type="button" className="btn btn-primary"
                      onClick={canShowGoalPlan ? handlePlanCurrentGoal : handleOpenGoalStartFromGoal}
                      disabled={canShowGoalPlan && proposalBlocked && !selectedGoal.pending_question}>
                      <ThunderboltOutlined aria-hidden="true" />
                      <span>{canShowGoalPlan ? selectedGoal.pending_question ? '答复原问题'
                        : selectedGoal.plan_question?.status === 'answered' ? '继续规划' : '拟订方案' : '新建任务'}</span>
                    </button>
                  ) : null}
                  {canShowGoalPlan && <span className="field-help">拟订方案会调用当前顾问，可能产生模型费用。执行须另行批准。</span>}
                  {canShowGoalPlan && canGoalsStart && <button type="button" className="btn" onClick={handleOpenGoalStartFromGoal}>
                    查看执行条件
                  </button>}
                  {canPreview && (
                    <details>
                      <summary>高级设置</summary>
                      {presalesDraft && canGoalsStart &&
                        <button type="button" className="btn" onClick={handleOpenGoalStartFromGoal}>新建任务</button>}
                      <button type="button" className="btn btn-soft" disabled={previewLoading} onClick={handleQuickPreview}>
                        {previewLoading ? '预览中…' : '预览并选用套件'}
                      </button>
                    </details>
                  )}
                  <button type="button" className="btn" aria-haspopup="dialog" onClick={openInspectorFromButton}>
                    <SlidersOutlined aria-hidden="true" />
                    <span>查看目标详情</span>
                  </button>
                  <button type="button" className="btn" onClick={focusComposer}>
                    <EditOutlined aria-hidden="true" />
                    <span>输入目标说明</span>
                  </button>
                </div>
              </section>
            ) : null}

            {currentChat?.entries && (() => {
              const entries = currentChat.entries;
              const lastInput = archivedPlanning
                ? entries.reduce((last, entry, index) => entry.kind === 'user' ? index : last, -1)
                : -1;
              const historicPlanningEntries: React.ReactNode[] = [];
              const visibleEntries = entries.map((entry, index) => {
                const isL3ModelChat = currentChat.agent_ref === CHAT_AGENT_REF_L3_MODEL;
                const actualModel =
                  currentChat.usage?.model?.trim() ||
                  currentChat.activity?.agent_name?.trim() ||
                  l3Selection.model;
                const assistantRole = isL3ModelChat
                  ? actualModel
                    ? `L3 顾问 · ${actualModel}`
                    : 'L3 顾问（独立模型）'
                  : '顾问';
                const systemPlanningLabel = entry.planning_action && planningActionLabel[entry.planning_action];
                const entryRole =
                  systemPlanningLabel || (entry.kind === 'user'
                    ? '你'
                    : entry.kind === 'assistant'
                      ? assistantRole
                      : entry.kind === 'error'
                        ? '错误'
                        : entry.kind === 'detail'
                          ? '详情'
                          : '状态');
                const detail = entry.detail;
                const row = (
                  <TimedMessage
                    key={`${chatDetailScope}:${entry.seq}`}
                    at={entry.created_at}
                    sender={entryRole}
                    headingClass="chat-entry-role"
                    className={`chat-entry ${systemPlanningLabel ? 'status' : entry.kind}`}
                    data-planning-action={entry.planning_action}
                    data-detail-kind={detail?.kind}
                  >
                    {detail ? (
                      <button
                        type="button"
                        className="btn btn-sm wb-message-detail-trigger"
                        aria-haspopup="dialog"
                        data-detail-level={detail.level}
                        data-testid={`chat-detail-${detail.kind}`}
                        onClick={event => {
                          event.currentTarget.focus({ preventScroll: true });
                          setChatDetailSelection({ scope: chatDetailScope, kind: 'message', seq: entry.seq });
                        }}
                      >
                        {detail.summary || entry.text || '查看消息详情'}
                      </button>
                    ) : (
                      entry.kind === 'assistant' ? <ModelResponse text={entry.text} streaming={isChatRunning && index === activeAssistant} dataDisplay={displayForEntry(entry)} /> : <div><ResourceText text={entry.text} /></div>
                    )}
                  </TimedMessage>
                );
                if (lastInput >= 0 && index > lastInput && (entry.kind === 'status' || detail?.kind === 'boundary')) {
                  historicPlanningEntries.push(row);
                  return null;
                }
                return row;
              });

              return <div className="chat-transcript" aria-live="polite">
                {visibleEntries}
                {historicPlanningEntries.length > 0 && <details className="chat-entry status">
                  <summary>拟案时的权限与状态</summary>
                  {historicPlanningEntries}
                </details>}
              </div>;
            })()}

            {draftQuestion.binding && currentChat?.draft_question ? (
              <DraftQuestionPanel
                binding={draftQuestion.binding}
                answerDraft={draftQuestion.answerDraft}
                onAnswerDraftChange={draftQuestion.setAnswerDraft}
                submitting={draftQuestion.submitting}
                uncertain={draftQuestion.uncertain}
                errorMessage={draftQuestion.errorMessage}
                budgetQuote={draftQuestion.budgetQuote}
                expanded={draftQuestion.expanded}
                onSubmitAnswer={draftQuestion.submitAnswer}
                onCancelQuestion={draftQuestion.cancelQuestion}
                onVerifyReadOnly={() => void draftQuestion.verifyReadOnly()}
                onRetrySameCommand={draftQuestion.retrySameCommand}
                onConfirmBudget={draftQuestion.confirmBudgetAndResend}
                onDeclineBudget={draftQuestion.declineBudget}
                onCollapse={draftQuestion.collapse}
                onExpand={draftQuestion.expand}
                onRestoreComposerFocus={focusComposer}
              />
            ) : null}

            {!draftQuestion.binding && draftQuestion.rejectedReason && currentChat?.draft_question ? (
              <div className="status-banner error" role="alert" aria-live="assertive">
                <div>{draftQuestion.rejectedReason}</div>
                <div className="field-help">
                  网页不会为该问题渲染输入框或提交答复；待发送队列已暂停，核对后可手动继续或清空。
                </div>
              </div>
            ) : null}

            {boundGoalOffer ? (
              <GoalOfferCard offer={boundGoalOffer} canPreview={canPreview}
                canStart={!proposalBlocked} bound onOpenPreview={handleOpenGoalStartFromOffer} />
            ) : currentGoalOffer && !currentGoalOffer.source_goal_id && !currentGoalOffer.source_goal_revision ? (
              <GoalOfferCard offer={currentGoalOffer} canPreview={canPreview}
                canStart={canGoalsStart} onOpenPreview={handleOpenGoalStartFromOffer} />
            ) : null}

            {proposalQuote && proposal && <section className="status-banner warn" aria-label="规划费用确认">
              <QuoteBlock quote={proposalQuote} />
              <button type="button" className="btn btn-sm" disabled={sendingChat}
                onClick={() => {
                  proposalTurns.current.delete(currentScopeKey);
                  setChatForScope(currentScopeKey, proposal.previous ?? { ...currentChat!, budget: undefined, stage: 'idle' });
                  if (!proposal.args.planning_action &&
                      !composerText.trim()) setComposerTextForScope(currentScopeKey, proposal.args.text);
                  setStatusNotice('已取消本轮规划费用确认。');
                }}>取消本次咨询</button>
              <button type="button" className="btn btn-primary btn-sm" disabled={sendingChat || !proposalQuote.approval_id}
                onClick={() => void dispatchChatMessage(proposal.args.text, {
                  commandId: proposal.args.command_id, agentRef: proposal.args.agent_ref,
                  conversationRef: proposal.args.conversation_ref, proposal, budgetApproval: proposalQuote.approval_id,
                })}>确认本次咨询费用</button>
            </section>}

            {awaitingReviewedStart && !reviewSource && <div className="status-banner warn">
              <p>本次执行回执暂未确认。</p>
              <button type="button" className="btn" disabled={recoveringReview}
                onClick={() => void recoverReviewedExecution()}>核对原执行命令</button>
            </div>}

            {chatError ? (
              <div className="status-banner error" role="alert" aria-live="assertive">
                <div>{chatError}</div>
                {currentUncertain ? (
                  <div style={{ marginTop: 8, display: 'flex', flexDirection: 'column', gap: 6 }}>
                    <div>
                      未确认发送已保留原文「{currentUncertain.text}」，不会自动重投；人工重发将复用原命令编号核对。
                    </div>
                    <div style={{ display: 'flex', gap: 8, flexWrap: 'wrap' }}>
                      <button
                        type="button"
                        className="btn btn-sm"
                        disabled={!canChat || sendingChat || isChatRunning || draftQuestion.submitting}
                        onClick={handleRetryUncertainChat}
                      >
                        按原命令核对重试
                      </button>
                      <button
                        type="button"
                        className="btn btn-sm btn-ghost"
                        onClick={handleDismissUncertainChat}
                      >
                        忽略
                      </button>
                    </div>
                  </div>
                ) : null}
              </div>
            ) : currentUncertain ? (
              <div className="status-banner warn" role="status" aria-live="polite">
                <div>
                  {currentUncertain.errorMessage || '原在途发送已被中止，服务端状态未确认，未自动重发。'}
                  原正文：「{currentUncertain.text}」
                </div>
                <div style={{ marginTop: 8, display: 'flex', gap: 8, flexWrap: 'wrap' }}>
                  <button
                    type="button"
                    className="btn btn-sm"
                    disabled={!canChat || sendingChat || isChatRunning}
                    onClick={handleRetryUncertainChat}
                  >
                    按原命令核对重试
                  </button>
                  <button
                    type="button"
                    className="btn btn-sm btn-ghost"
                    onClick={handleDismissUncertainChat}
                  >
                    忽略
                  </button>
                </div>
              </div>
            ) : null}

            <ChatQueuePausedBanner
              stopped={currentChat?.stage === 'cancelled'}
              onEditHead={() => { setEditQueueHead(true); chatQueue.openDialog(); }}
              queue={chatQueue.currentQueue}
              blockReason={chatQueue.blockReason}
              canResume={chatQueue.canResumeQueue}
              onOpenQueue={chatQueue.openDialog}
              onResume={chatQueue.resumeQueue}
              onClear={chatQueue.clearScope}
            />

            {pendingCapabilitySends.length > 0 || heldCapabilitySends.length > 0 ? (
              <div
                className="status-banner warn"
                role="status"
                aria-live="polite"
                aria-atomic="true"
                data-testid="pending-capability-send-banner"
              >
                {pendingCapabilitySends.length > 0 ? (
                  <div>
                    核实中：正在核对顾问能力，核实后自动发送 {pendingCapabilitySends.length} 条消息；
                    可继续输入下一条，不会覆盖当前草稿。
                  </div>
                ) : null}
                {heldCapabilitySends.length > 0 ? (
                  <div style={{ display: 'flex', flexDirection: 'column', gap: 6 }}>
                    <div>以下消息未自动发送，正文已保留：</div>
                    {heldCapabilitySends.map((item) => (
                      <div
                        key={item.commandId}
                        style={{ display: 'flex', gap: 8, flexWrap: 'wrap', alignItems: 'center' }}
                      >
                        <span>「{item.text}」</span>
                        <span className="field-help">{item.heldReason}</span>
                        <button
                          type="button"
                          className="btn btn-sm"
                          onClick={() => handlePutBackHeldCapabilitySend(item)}
                        >
                          放回输入框
                        </button>
                        <button
                          type="button"
                          className="btn btn-sm btn-ghost"
                          onClick={() => handleDiscardHeldCapabilitySend(item.commandId)}
                        >
                          删除
                        </button>
                      </div>
                    ))}
                  </div>
                ) : null}
                {pendingCapabilitySends.length > 0 ? (
                  <div style={{ marginTop: 8 }}>
                    <button
                      type="button"
                      className="btn btn-sm btn-ghost"
                      onClick={handleWithdrawPendingCapabilitySends}
                    >
                      撤回未发消息
                    </button>
                  </div>
                ) : null}
              </div>
            ) : null}
          </div>
        </div>

        <section className="wb-composer" aria-label="对话输入区" aria-hidden={presalesConsultationOpen || undefined} style={presalesConsultationOpen ? { display: 'none' } : undefined}>
          <div className="wb-composer-inner">
            <TaskSteerBanner
              taskDetail={taskDetail}
              boardStage={boardTaskStage}
              onViewRun={handleViewRun}
              composerText={composerText}
              controller={guardedSteer}
              onOpenSteerDialog={(initial) => guardedSteer.openCreate(initial)}
              onOpenEditPending={() => {
                if (taskDetail?.steer?.pending) {
                  guardedSteer.openEdit(taskDetail.steer.pending);
                }
              }}
              onOpenCancelPending={() => {
                if (taskDetail?.steer?.pending) {
                  guardedSteer.openCancel(taskDetail.steer.pending);
                }
              }}
              onOpenReviewDialog={() => {
                if (taskDetail?.task_id) {
                  guardedSteer.openReview({ taskId: taskDetail.task_id });
                }
              }}
            />
            <div className="composer-label-row">
              <label htmlFor="workbench-composer-input" className="field-label">
                {unavailableGoal ? (boardLoading ? '正在核对目标…' : '目标不可用，请重新选择') :
                  selectedGoal ? `向目标「${goalDisplayTitle(selectedGoal)}」发送消息` : '自然语言输入'}
              </label>
              {composerNotice ? (
                <span className="field-help" role="status" aria-live="polite">
                  {composerNotice}
                </span>
              ) : null}
            </div>

            <div className="composer-shell">
              <textarea
                ref={composerInputRef}
                id="workbench-composer-input"
                className="composer-textarea"
                rows={2}
                placeholder={
                  selectedGoal
                    ? '补充目标上下文、约束条件或下一步要求...'
                    : '描述你的目标、问题或需要的改动...'
                }
                value={composerText}
                onChange={(e) => {
                  setComposerTextForScope(currentScopeKey, e.target.value);
                  setComposerSelectionStart(e.target.selectionStart ?? e.target.value.length);
                  setCommandMenuDismissed(null);
                  setCommandMenuIndex(0);
                  setCommandNotice('');
                }}
                onSelect={(e) => setComposerSelectionStart(e.currentTarget.selectionStart ?? 0)}
                onFocus={(e) => {
                  setComposerFocused(true);
                  setComposerSelectionStart(e.currentTarget.selectionStart ?? 0);
                }}
                onBlur={() => setComposerFocused(false)}
                onKeyDown={handleComposerKeyDown}
                aria-describedby={chatCommandMenuOpen ? commandMenuId : undefined}
                disabled={!composerEnabled}
              />

              <ChatCommandMenu
                id={commandMenuId}
                open={chatCommandMenuOpen}
                candidates={chatCommandCandidates}
                activeIndex={commandMenuIndex}
                loading={
                  commandTasksLoading ||
                  (chatCommandMatch.kind === 'selector' &&
                    chatCommandMatch.resource === 'task' &&
                    !chatCommandMatch.hasId &&
                    commandTasks === null &&
                    canTasksList)
                }
                note={chatCommandNote}
                onActiveIndexChange={setCommandMenuIndex}
                onPick={handleApplyCommandCandidate}
              />

              <div className="composer-toolbar">
                <div className="composer-hints">
                  <span className="composer-hint-item">
                    <kbd className="kbd">Enter</kbd>
                    <span>发送</span>
                  </span>
                  <span className="composer-hint-item">
                    <kbd className="kbd">Shift+Enter</kbd>
                    <span>换行</span>
                  </span>
                  <span className="composer-hint-item">
                    <kbd className="kbd">F6</kbd>
                    <span>队列</span>
                  </span>
                  <span className="composer-hint-item">
                    <kbd className="kbd">Tab</kbd>
                    <span>命令补全</span>
                  </span>
                  <span className="composer-hint-note">输入法组合期间不提交</span>
                </div>

                <div className="composer-toolbar-right" onKeyDown={event => {
                  if (event.key !== 'Escape' || event.defaultPrevented || event.repeat || event.nativeEvent.isComposing ||
                    event.keyCode === 229 || event.target !== queueTriggerRef.current || !isChatRunning ||
                    anyDialogOpen || activeDrawer) return;
                  event.preventDefault();
                  void handleCancelChat();
                }}>
                  <ChatQueueTriggerButton
                    buttonRef={queueTriggerRef}
                    count={chatQueue.currentQueue.items.length}
                    paused={chatQueue.currentQueue.paused}
                    open={chatQueue.dialogOpen}
                    onOpen={chatQueue.openDialog}
                  />
                  <button
                    type="button"
                    className="btn btn-primary composer-send-btn"
                    disabled={!composerEnabled || !composerText.trim()}
                    onClick={handleSubmitComposer}
                  >
                    <SendOutlined aria-hidden="true" />
                    <span>
                      {composerEndCommand
                        ? '执行命令'
                        : chatQueue.shouldEnqueueSubmit
                          ? '加入队列'
                          : '发送'}
                    </span>
                  </button>
                </div>
              </div>

              <ChatCommandResult notice={commandNotice} />
            </div>
          </div>
        </section>
      </main>

      {activeInspector && inspectorDocked ? <div className="wb-inspector-dock-space" aria-hidden="true" /> : null}
      <InspectorPanel
        open={inspectorVisible}
        request={activeInspector}
        drawerMode={Boolean(activeInspector)}
        panelRef={inspectorRef}
        onClose={closeInspector}
        workspaceLabel={workspaceLabel}
        instanceId={session.instance_id}
        capabilities={capabilities}
        goal={selectedGoal}
        preview={preview}
        previewLoading={previewLoading}
        previewError={previewError}
        selectingSuite={selectingSuite}
        onRequestPreview={() => void handleRequestPreview()}
        onSelectSuite={(suiteId, suiteRevision, reason) =>
          void handleSelectSuite(suiteId, suiteRevision, reason)
        }
        tasksList={tasksList}
        planning={planningTurn && isChatRunning}
        taskDetail={taskDetail}
        approvalTaskDetail={pendingApprovalTarget?.matchedTaskDetail ?? null}
        taskLoading={taskLoading}
        taskError={taskError}
        taskEvents={taskEvents}
        taskEventTailConfirmed={eventTailRevision !== undefined && eventTailRevision === taskDetail?.revision}
        eventsError={eventsError}
        archivedEvents={archivedEvents}
        archivedBeforeSeq={archivedBeforeSeq}
        onFocusTask={handleFocusTask}
        onRefreshTask={handleRefreshTask}
        artifact={artifact}
        artifactLoading={artifactLoading}
        artifactError={artifactError}
        onLoadArtifact={(taskId, ref, binding) => void handleLoadArtifact(taskId, ref, binding)}
        pendingBridge={effectivePendingBridge}
        interactionController={guardedInteraction}
        client={client}
        onInstanceMismatch={handleInstanceMismatch}
        storeSummary={<StoreSummary controller={store} capabilities={capabilities}
          setDialogState={(_, tab) => openStore(tab)} />}
        onPresalesChanged={handlePresalesChanged}
        onPresalesDialogOpenChange={setPresalesDialogOpen}
        canBoardApply={canBoardApply}
        deliveryReview={{ taskId: activeTaskId, onBoardUpdate: applyDeliveryReviewBoard }}
        presalesWorkflow={{
          initialResult: selectedGoalId ? (presalesOutcomeByGoal[selectedGoalId] ?? null) : null,
          firstReply: selectedReply,
          workspaceId: workspaceId ?? '',
          configRevision,
          presalesAccess: {
            formalAvailable: capabilities?.presales?.available !== false,
            mode: capabilities?.presales?.mode || 'formal',
            authorized: capabilities?.presales?.available !== false && !capabilities?.presales?.synthetic,
          },
          onAutoOpen: (receiptKey) => setFirstReplyReceipt(prev => prev && (prev.opening?.command_id ?? `goal:${prev.goalId}`) === receiptKey
            ? { ...prev, autoOpen: false } : prev),
          onResultChange: (gid, out) =>
            setPresalesOutcomeByGoal((prev) => ({ ...prev, [gid]: out })),
          onBoardUpdate: applyBoardSafely,
          onReadOnlySync: runReadOnlySyncFromRef,
          onNotice: setStatusNotice,
          onInstanceMismatch: handleInstanceMismatch,
          onDialogOpenChange: setPresalesWorkflowDialogOpen,
          onOpenScoreQuestion: handleOpenScoreQuestion,
          onOpenGoalStart: handleOpenGoalStartScratch,
          fallbackFocusRef: composerInputRef,
        }}
        onPlanOptimizationRetest={selectedGoal?.status === 'active' && !selectedGoal.pending_question &&
          canProposeGoal && canChat && !proposalBlocked && canReviewAfterRun(selectedGoal) ? (selectionId, summary) => {
            if (proposeGoal(summary, undefined, selectionId)) {
              closeInspectorDrawer();
            }
          } : undefined}
        steerSection={<TaskSteerPanel taskDetail={taskDetail} controller={guardedSteer} />}
        budgetSection={
          <TaskBudgetPanel
            taskId={taskDetail?.task_id ?? null}
            taskStage={taskDetail?.stage}
            snapshot={budget.snapshot}
            binding={budget.binding}
            loading={budget.loading}
            error={budget.error}
            availability={budget.availability}
            submitting={budget.submitting}
            onOpenAlert={() => {
              closeOtherDialogs('budgetAlert');
              budget.openAlert();
            }}
            onOpenDetail={() => {
              closeOtherDialogs('budgetDetail');
              budget.openDetail();
            }}
            onOpenPolicy={() => {
              closeOtherDialogs('budgetPolicy');
              budget.openPolicy();
            }}
            onOpenPrefs={() => {
              closeOtherDialogs('budgetPrefs');
              budget.openPrefs();
            }}
            onReconcile={() => void budget.reconcile()}
            onRefresh={() => void budget.refresh()}
          />
        }
      />

      <NativeDialog
        open={Boolean(messageDetail)}
        title={messageDetail?.title || messageDetail?.summary || '消息详情'}
        onClose={closeChatDetail}
        fallbackFocusRef={composerInputRef}
        className="wb-detail-dialog"
        size="wide"
      >
        {messageDetail ? (
          <div className="wb-message-detail">
            <div>{messageDetail.body}</div>
            {messageDetail.requested_model || messageDetail.served_model ? (
              <p className="chat-entry-detail-models">
                请求模型：{messageDetail.requested_model || '未说明'}；实际提供方：{messageDetail.served_model || '未说明'}
              </p>
            ) : null}
          </div>
        ) : null}
      </NativeDialog>

      <TaskSteerDialog
        controller={guardedSteer}
        taskDetail={taskDetail}
        fallbackFocusRef={composerInputRef}
      />

      <TaskSteerReviewDialog
        controller={guardedSteer}
        artifact={artifact}
        artifactLoading={artifactLoading}
        artifactError={artifactError}
        canReadArtifacts={canReadArtifacts}
        onLoadArtifact={(taskId, ref, binding) => void handleLoadArtifact(taskId, ref, binding)}
        fallbackFocusRef={composerInputRef}
      />

      <TaskBudgetDialog
        open={budget.dialog === 'alert' || budget.dialog === 'detail'}
        mode={budget.dialog === 'alert' ? 'alert' : 'detail'}
        binding={budget.binding}
        snapshot={budget.snapshot}
        taskDetail={taskDetail}
        prefs={budget.prefsOut}
        availability={budget.availability}
        submitting={budget.submitting}
        errorMessage={budget.errorMessage}
        uncertain={budget.uncertain?.kind === 'resolve' ? budget.uncertain : null}
        onClose={budget.closeDialog}
        onAction={(action, policy) => void budget.submitAlertAction(action, policy)}
        onReconcile={() => void budget.reconcile()}
        onCheckNow={() => void budget.checkNow()}
        onViewDetails={() => budget.openDetail()}
        onOpenAlert={() => {
          closeOtherDialogs('budgetAlert');
          budget.openAlert();
        }}
        onOpenPolicy={() => {
          closeOtherDialogs('budgetPolicy');
          budget.openPolicy();
        }}
        onOpenPrefs={() => {
          closeOtherDialogs('budgetPrefs');
          budget.openPrefs();
        }}
        onVerifyUncertain={() => void budget.verifyUncertainReadOnly()}
        onRetryUncertain={() => void budget.retryUncertainSameCommand()}
        onDismissUncertain={budget.dismissUncertain}
      />

      <TaskBudgetPolicyDialog
        open={budget.dialog === 'policy'}
        snapshot={budget.snapshot}
        loading={budget.loading}
        availability={budget.availability}
        submitting={budget.submitting}
        errorMessage={budget.errorMessage}
        uncertain={budget.uncertain?.kind === 'policy' ? budget.uncertain : null}
        onClose={budget.closeDialog}
        onSubmit={(scope, policy) => void budget.submitPolicy(scope, policy)}
        onVerifyUncertain={() => void budget.verifyUncertainReadOnly()}
        onRetryUncertain={() => void budget.retryUncertainSameCommand()}
        onDismissUncertain={budget.dismissUncertain}
      />

      <TaskBudgetPrefsDialog
        open={budget.dialog === 'prefs'}
        prefsOut={budget.prefsOut}
        loading={budget.prefsLoading}
        availability={budget.availability}
        submitting={budget.submitting}
        errorMessage={budget.errorMessage}
        onClose={budget.closeDialog}
        onSave={(prefs) => void budget.savePrefs(prefs)}
        onRefresh={budget.openPrefs}
      />

      <ApprovalDialog
        open={approval.open}
        binding={approval.binding}
        liveValidation={approval.liveValidation}
        taskDetail={
          approval.boundTaskDetail &&
          approval.binding &&
          approval.boundTaskDetail.task_id === approval.binding.taskId
            ? approval.boundTaskDetail
            : taskDetail && approval.binding && taskDetail.task_id === approval.binding.taskId
              ? taskDetail
              : null
        }
        taskEvents={
          approval.binding && activeTaskId === approval.binding.taskId
            ? taskEvents
            : approval.boundTaskEvents
        }
        artifact={artifact}
        artifactLoading={artifactLoading}
        canReadArtifacts={canReadArtifacts}
        submitting={approval.submitting}
        uncertain={approval.uncertain}
        verifying={approval.verifying}
        errorMessage={approval.errorMessage}
        onClose={approval.closeApproval}
        onSubmitDecision={approval.submitDecision}
        onVerifyReadOnly={() => void approval.verifyUncertainReadOnly()}
        onRetryUncertainSameCommand={approval.retryUncertainSameCommand}
        onLoadArtifact={(taskId, ref) => void handleLoadArtifact(taskId, ref)}
      />

      <QuestionDialog
        open={question.open}
        binding={question.binding}
        liveGoal={selectedGoal}
        liveValidation={question.liveValidation}
        submitting={question.submitting}
        verifying={question.verifying}
        focusAnswerOnOpen={canBoardApply && focusQuestionAnswerOnOpen}
        uncertain={question.uncertain}
        errorMessage={question.errorMessage}
        onClose={question.closeQuestion}
        onSubmitAnswer={question.submitAnswer}
        onSubmitCancel={question.submitCancel}
        onVerifyReadOnly={() => void question.verifyReadOnly()}
        onRetryUncertainSameCommand={question.retryUncertainSameCommand}
      />

      <InteractionApprovalDialog
        open={interaction.approvalOpen}
        binding={interaction.approvalBinding}
        liveValidation={interaction.approvalValidation}
        canApproveFunc={interaction.availability.funcs.approve}
        canRejectFunc={interaction.availability.funcs.reject}
        canGrantFunc={interaction.availability.funcs.grant}
        submitting={interaction.approvalSubmitting}
        uncertain={interaction.uncertainWrite}
        verifyingUncertain={interaction.verifyingUncertain}
        errorMessage={interaction.approvalError}
        onClose={interaction.closeApprovalDialog}
        onSubmitDecision={(decision, reason) =>
          void interaction.submitProposalDecision(decision, reason)
        }
        onVerifyReadOnly={() => void interaction.verifyReadOnlyAfterUncertain()}
        onJumpToGrant={(driverId) => {
          guardedInteraction.openGrantDialog(driverId);
        }}
      />

      <InteractionGrantDialog
        open={interaction.grantDialogOpen}
        goal={selectedGoal}
        drivers={interaction.availability.drivers}
        defaultDriverId={interaction.grantDefaultDriverId}
        submitting={interaction.grantSubmitting}
        errorMessage={interaction.grantError}
        onClose={interaction.closeGrantDialog}
        onSubmit={(input) => void interaction.submitGrant(input)}
      />

      <InteractionRevokeDialog
        open={interaction.revokeOpen}
        grant={interaction.revokeTarget}
        submitting={interaction.revokeSubmitting}
        errorMessage={interaction.revokeError}
        onClose={interaction.closeRevokeDialog}
        onConfirmRevoke={(grant, reason) => void interaction.submitRevoke(grant, reason)}
      />

      <InteractionProposeDialog
        open={interaction.proposeDialogOpen}
        goal={selectedGoal}
        drivers={interaction.availability.drivers}
        grants={interaction.activeGrants}
        defaultDriverId={interaction.proposeDefaultDriverId}
        submitting={interaction.proposeSubmitting}
        errorMessage={interaction.proposeError}
        onClose={interaction.closeProposeDialog}
        onSubmit={(input) => void interaction.submitPropose(input)}
      />

      <InteractionReceiptDialog
        open={interaction.receiptOpen}
        receipt={interaction.selectedReceipt}
        canReconcile={interaction.availability.funcs.reconcile}
        canStop={interaction.availability.funcs.stop}
        canReadEvidence={interaction.availability.funcs.evidence}
        reconciling={
          Boolean(
            interaction.selectedReceipt &&
              interaction.reconcilingReceiptId === interaction.selectedReceipt.receipt_id,
          )
        }
        stopping={interaction.stoppingTarget !== null}
        errorMessage={interaction.receiptError}
        evidenceById={interaction.evidenceById}
        evidenceLoadingById={interaction.evidenceLoadingById}
        evidenceErrorById={interaction.evidenceErrorById}
        onClose={interaction.closeReceiptDialog}
        onReconcile={(receipt) => void interaction.reconcileReceipt(receipt)}
        onStopProposal={(proposalId) => void interaction.requestStop(proposalId)}
        onLoadEvidence={(evidenceId) => void interaction.loadEvidence(evidenceId)}
      />

      <ChatQueueDialog
        open={chatQueue.dialogOpen}
        editHead={editQueueHead}
        onClose={() => { setEditQueueHead(false); chatQueue.closeDialog(); }}
        scopeLabel={selectedGoal ? `目标「${selectedGoal.title}」` : '工作台咨询'}
        sessionInstanceId={session.instance_id}
        queue={chatQueue.currentQueue}
        blockReason={chatQueue.blockReason}
        hasDraft={composerText.trim().length > 0}
        canResume={chatQueue.canResumeQueue}
        fallbackFocusRef={queueTriggerRef}
        onEditingChange={chatQueue.setEditingActive}
        onSaveEdit={chatQueue.saveItem}
        onWithdraw={chatQueue.withdrawItem}
        onDelete={chatQueue.deleteItem}
        onPause={chatQueue.pauseManually}
        onResume={chatQueue.resumeQueue}
        onClear={chatQueue.clearScope}
      />

      <NativeDialog
        open={topicDialogOpen}
        initialFocusRef={topicTitleRef}
        title="新建持久议题"
        onClose={() => {
          topicCommandRef.current = null;
          setTopicDialogOpen(false);
        }}
        footer={
          <>
            <button
              type="button"
              className="btn"
              onClick={() => {
                topicCommandRef.current = null;
                setTopicDialogOpen(false);
              }}
            >
              取消
            </button>
            <button
              type="submit"
              form="create-topic-form"
              className="btn btn-primary"
              disabled={dialogSubmitting}
            >
              {dialogSubmitting ? '创建中...' : '创建议题'}
            </button>
          </>
        }
      >
        <form id="create-topic-form" onSubmit={handleCreateTopic}>
          <div className="field-group">
            <label htmlFor="topic-title-input" className="field-label">
              议题标题 <span aria-hidden="true">*</span>
            </label>
            <input
              id="topic-title-input" ref={topicTitleRef}
              type="text"
              required
              className="text-input"
              value={topicTitle}
              onChange={(e) => setTopicTitle(e.target.value)}
            />
          </div>
          <div className="field-group">
            <label htmlFor="topic-summary-input" className="field-label">
              议题摘要（可选）
            </label>
            <textarea
              id="topic-summary-input"
              rows={2}
              className="text-area"
              value={topicSummary}
              onChange={(e) => setTopicSummary(e.target.value)}
            />
          </div>
          {dialogError ? (
            <div className="status-banner error" role="alert">
              {dialogError}
            </div>
          ) : null}
        </form>
      </NativeDialog>

      <NativeDialog
        open={goalDialogOpen}
        initialFocusRef={goalTitleRef}
        title={editingChecksGoal ? `修改必验项 · ${editingChecksGoal.title}` : `新建持久目标 · ${goalTopic?.title || '请选择所属议题'}`}
        onClose={() => {
          if (goalSubmitBusy.current) return;
          goalCommandRef.current = null;
          setGoalDialogOpen(false);
        }}
        footer={
          <>
            <button
              type="button"
              className="btn"
              onClick={() => {
                if (goalSubmitBusy.current) return;
          goalCommandRef.current = null;
                setGoalDialogOpen(false);
              }}
            >
              取消
            </button>
            {(!editingChecksGoal || hasChecks) && <button
              type="submit"
              form="create-goal-form"
              className="btn btn-primary"
              disabled={dialogSubmitting || Boolean(editingChecksGoal && (!checksChanged || !removalReady))}
            >
              {dialogSubmitting ? '提交中…' : editingChecksGoal ? '保存必验项' : '创建目标'}
            </button>}
          </>
        }
      >
        <form id="create-goal-form" onSubmit={handleCreateGoal}>
          {!editingChecksGoal ? <>
          <div className="field-group">
            <label htmlFor="goal-topic-select" className="field-label">
              所属议题 <span aria-hidden="true">*</span>
            </label>
            <select
              id="goal-topic-select"
              className="select-input"
              value={goalTopic?.id ?? ''}
              required
              onChange={(e) => { setDialogError(''); setGoalTopicId(e.target.value); }}
            >
              {!goalTopic && <option value="">{goalTopicId ? '原议题已不可用，请改选' : '选择议题'}</option>}
              {(board?.topics ?? []).map((t) => (
                <option key={t.id} value={t.id}>
                  {t.title}
                </option>
              ))}
            </select>
          </div>
          <div className="field-group">
            <label htmlFor="goal-title-input" className="field-label">
              目标标题 <span aria-hidden="true">*</span>
            </label>
            <input
              id="goal-title-input" ref={goalTitleRef}
              type="text"
              required
              className="text-input"
              value={goalTitle}
              onChange={(e) => { setGoalTitle(e.target.value); setDialogError(''); }}
              onInvalid={() => setDialogError('请填写目标标题。')}
              aria-invalid={dialogError && (!goalTitle.trim() || existingGoal) ? true : undefined}
              aria-describedby={dialogError ? 'goal-create-error' : undefined}
            />
            {dialogError && <div id="goal-create-error" role="alert" className="status-banner error">
              {dialogError}
              {existingGoal && <button type="button" className="btn btn-sm" onClick={() => {
                setGoalDialogOpen(false);
                handleSelectGoal(existingGoal.id);
              }}>打开已有目标</button>}
            </div>}
          </div>
          <div className="field-group">
            <label htmlFor="goal-objective-input" className="field-label">
              目标说明（选填）
            </label>
            <textarea
              id="goal-objective-input"
              rows={3}
              className="text-area"
              value={goalObjective}
              onChange={(e) => setGoalObjective(e.target.value)}
            />
          </div>
          </> : null}
          {!hasChecks && <>
            {editingChecksGoal && <p role="status">{checkOptionsStatus || '缺少可用的独立验收器或检查权限。'}</p>}
            <details>
              <summary>已授权检查暂不可用 · 查看配置指引</summary>
              <p>请工程管理员核对「{projectView?.label || workspaceLabel}」的独立验收器、允许检查的文件范围和当前账号权限。
                在执行服务中登记该工程可用的检查项后，返回这里重检。原有必验项会保留。</p>
              {lastChecked && <p>最近核对时间 {lastChecked}</p>}
              <button type="button" className="btn btn-sm" onClick={() => setCheckRetry(n => n + 1)}>重新核对检查项</button>
            </details>
            {requiredChecks.length > 0 && <p>保留的检查 · {requiredChecks.map(item => item.label).join('、')}</p>}
          </>}
          {hasChecks && <RequiredChecksField workspaces={checkWorkspaces} initial={editingChecksGoal?.required_checks ?? []}
            selected={requiredChecks} disabled={dialogSubmitting} message={checkOptionsStatus}
            onChange={checks => { setRequiredChecks(checks); setConfirmedCheckRemoval(false); }} />}
          {hasChecks && <button type="button" className="btn btn-sm" onClick={() => setCheckRetry(n => n + 1)}>重新核对检查项</button>}
          {editingChecksGoal?.required_check_history?.length ? (
            <details>
              <summary>历史验收范围</summary>
              {editingChecksGoal.required_check_history.map(revision => (
                <div key={revision.spec_revision}>
                  <strong>规格修订 {revision.spec_revision}</strong>
                  {revision.checks?.length ? <ul>{revision.checks.map(check =>
                    <li key={check.id}>{check.label} · {check.scope}</li>)}</ul> : <p>该修订无必验项。</p>}
                </div>
              ))}
            </details>
          ) : null}
          {removedChecks.length ? (
            <fieldset className="delivery-review-checks" disabled={dialogSubmitting}>
              <legend>确认缩小验收范围</legend>
              <p>这次修订将移除以下必验项。请同步更新目标说明，后续验收仍须符合所选档位的必验范围。</p>
              <ul>{removedChecks.map(check => <li key={check.id}>{check.label} · {check.scope}</li>)}</ul>
              <label htmlFor="required-check-objective">收窄后的目标说明</label>
              <textarea id="required-check-objective" className="text-area" rows={3} value={editedCheckObjective}
                onChange={event => { setEditedCheckObjective(event.target.value); setConfirmedCheckRemoval(false); }} />
              <label>
                <input type="checkbox" checked={confirmedCheckRemoval}
                  onChange={event => setConfirmedCheckRemoval(event.target.checked)} />
                我确认按上述范围修订原目标
              </label>
            </fieldset>
          ) : null}
          {editingChecksGoal && dialogError ? (
            <div className="status-banner error" role="alert">
              {dialogError}
            </div>
          ) : null}
        </form>
      </NativeDialog>

      <ReviewedGoalDialog open={Boolean(reviewSource)} source={reviewSource} scopeKey={currentScopeKey}
        client={client} canTransition={Boolean(onSessionTransition)} canApprove={canAuthorizeReview && !reviewReopened}
        canRegisterMaintenance={hasBoardFunction(capabilities, 'ui.board.apply')}
        onOpenMaintenance={draft => {
          setReviewSource(null);
          handleSelectGoal(draft.goal_id);
          void refreshBoard(draft.goal_id);
        }}
        onOpenPresales={coverage => {
          if (!reviewSource || !canAuthorizeReview || !coverage.suite_revision) return;
          setReviewSource(null);
          closeOtherDialogs('goalStart');
          setGoalStartSource({
            kind: 'goal', goal: reviewSource.goal, topicId: reviewSource.goal.topic_id, scopeKey: currentScopeKey,
            presalesEntry: { revision: coverage.suite_revision, dimensions: reviewSource.offer.dimensions },
          });
        }}
        onClose={handleCloseReview}
        onDiscuss={() => { handleCloseReview(); window.setTimeout(focusComposer, 0); }}
        onTransition={handleGoalStartSessionTransition}
        onStarted={receipt => { setReviewRecoveredReceipt(null); setReviewReceipt(receipt); }}
        recoveredReceipt={reviewRecoveredReceipt}
        fallbackFocusRef={composerInputRef} />
      <GoalStartDialog
        open={goalStartOpen}
        source={goalStartSource}
        client={client}
        backendInstanceId={session.instance_id}
        liveWorkspaceId={workspaceId ?? ''}
        liveConfigRevision={configRevision}
        liveScopeKey={currentScopeKey}
        liveOfferId={currentGoalOffer?.offer_id ?? null}
        liveGoal={selectedGoal}
        topics={boardTopics}
        maxDeadlineSeconds={capabilities?.tasks?.max_deadline_seconds ?? 0}
        planning={canPlanGoal ? {
          agent: canChat ? planAgent : undefined,
          onBoardChanged: refreshBoard,
          onOpenQuestion: (goal) => {
            if (!goal.pending_question) return;
            setFocusQuestionAnswerOnOpen(false);
            closeOtherDialogs('question');
            question.openQuestion(goal, goal.pending_question);
          },
          onSelectSuite: handleSelectSuite,
          selectingSuite,
          canPreviewBudget: capabilities?.functions.includes('ui.task_budget.get'),
        } : undefined}
        onClose={handleCloseGoalStart}
        onStarted={handleGoalStarted}
        presalesAuthorizationLost={capabilities?.presales?.available === false}
        onInstanceMismatch={handleInstanceMismatch}
        onSessionTransition={handleGoalStartSessionTransition}
        fallbackFocusRef={composerInputRef}
      />
      </div>
      {agentsVisited ? (
        <AgentBoard
          key={session.instance_id}
          client={client}
          session={session}
          caps={capabilities}
          board={board}
          chats={chatByScope}
          active={agentsOpen}
          goalConversation={boardConversation}
          trash={trash}
          onExit={closeAgents}
          onGoalPreview={(instruction) => {
            if (!instruction.goalId && !instruction.offer) {
              setSaveDiscussion(instruction.text);
              return;
            }
            closeAgents();
            closeOtherDialogs('goalStart');
            if (instruction.goalId && instruction.confirmedDraftRevision) {
              creationInstruction.current = instruction;
              handleSelectGoal(instruction.goalId);
              return;
            }
            const goal = board?.goals.find(goal => goal.id === instruction.goalId);
            if (goal) {
              if (instruction.propose || instruction.offer) {
                if (goal.id !== selectedGoalId) {
                  creationInstruction.current = instruction;
                  handleSelectGoal(goal.id);
                } else if (goal.pending_question) {
                  handleOpenScoreQuestion(goal);
                } else if (instruction.offer && isCurrentGoalOffer(instruction.offer, goal)) {
                  openReviewedGoal(goal, instruction.offer, instruction.adviserReply);
                } else if (boundGoalOffer) {
                  openReviewedGoal(goal, boundGoalOffer);
                } else if (proposeGoal(instruction.text, instruction.agentRef)) {
                  instruction.consumeDraft?.();
                }
              } else if (goal.id === selectedGoalId) {
                openInstructionPlan(instruction, goal);
              } else {
                planInstructionRef.current = instruction;
                handleSelectGoal(goal.id);
              }
            } else if (!instruction.goalId) {
              setGoalStartSource(instructionSource(instruction, currentScopeKey));
            }
          }}
          onWorkbench={handleBoardWorkbench}
        />
      ) : null}
    </ResourceProvider>
  );
}
