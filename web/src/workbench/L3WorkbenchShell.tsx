import { TimedMessage } from '../components/TimedMessage';
import { BrandHome, BrandLink } from '../components/BrandMark';
import { WorkbenchLauncher, WorkbenchTemplates } from '../bsp/WorkbenchLauncher';
import { ProfessionManager } from '../professions/ProfessionManager';
import { useCallback, useContext, useLayoutEffect, useEffect, useId, useMemo, useRef, useState } from 'react';
import { nextCommandId, normalizeProblemCode, TedaWebClient, WebAPIError } from '../api/client';
import { resolveL3ChatSelection } from '../api/chatL3';
import { useComposerDraft, type ComposerAttachment } from './useComposerDraft';
import { subscribeChatStream } from '../api/stream';
import type {
  BoardGoal,
  BoardOut,
  CapabilitiesOut,
  ChatActivity,
  ChatEntry,
  ChatOut,
  ExperienceItemOut,
  GoalConversationTurn,
  L4FeedbackMetricsOut,
  RetryWorkspaceOptionsOut,
  SuiteBillingGetOut,
  TaskDeliveryPreviewFileOut,
  TaskDetailOut,
  TaskPermissionOut,
  TaskSummaryOut,
  WebSessionOut,
} from '../api/types';
import type { TaskBudgetGetOut } from '../taskBudget/types';
import { currentReviewDelivery } from '../components/deliveryReview';
import { DeliveryReviewPanel } from '../components/DeliveryReviewPanel';
import type { ManagersReadOut } from '../managers/protocol';
import { ModelResponse } from '../modelResponse/ModelResponse';
import { PresalesWorkflowSection, PRESALES_SUIT_ID } from '../presalesWorkflow';
import { isTaskTerminalStage, taskStageLabel } from '../t55/pendingUtils';
import { ThemeToggle } from '../theme/ThemeToggle';
import { FeedbackMetricsPanel } from './FeedbackMetricsPanel';
import { L2DrilldownLiveContainer } from './L2DrilldownLiveContainer';
import {
  PendingDecisionDialog,
  type DecisionConfirmSelection,
  type ExecutableSuiteOption,
} from './PendingDecisionDialog';
import {
  ALLOWED_PERMISSION_OPTION_IDS,
  findExplicitAllowOnceOptionId,
  normalizePermissionOptions,
  type DecisionUtteranceSource,
  type PendingDecision,
  type PendingDecisionValidation,
  validateLivePermission,
  validatePendingDecision,
} from './pendingDecision';
import {
  readWorkbenchUrlStateFromLocation,
  serializeWorkbenchUrlState,
  type L3MainTab,
  type RightRailPanel,
} from './urlState';
import './L3WorkbenchShell.css';

export interface L3WorkbenchShellProps {
  client: TedaWebClient;
  session: WebSessionOut;
  initialGoalId?: string;
  initialTaskId?: string;
  onOpenL4Board: () => void;
  onSwitchLegacyWorkbench: () => void;
}

interface PersistedChatSnapshot {
  instanceId: string;
  workspaceId: string;
  conversationRef: string;
  agentRef: string;
  stage: string;
  lastCommandId: string;
  entries: ChatEntry[];
  updatedAt: number;
  goalTurns?: GoalConversationTurn[];
}

interface UsageBudgetSettings {
  enabled?: boolean;
  limit?: number;
  currency?: string;
  model?: string;
  input_rate?: number;
  output_rate?: number;
}

interface UsageBudgetState {
  settings?: UsageBudgetSettings | null;
  taskBudget?: TaskBudgetGetOut | null;
  billing?: SuiteBillingGetOut | null;
}

function chatStorageKey(workspaceId: string, goalId: string): string {
  return `teda.l3.chat.v1:${workspaceId || 'default'}:${goalId || '__workspace__'}`;
}

function readPersistedChat(workspaceId: string, goalId: string): PersistedChatSnapshot | null {
  const key = chatStorageKey(workspaceId, goalId);
  try {
    const raw = window.localStorage.getItem(key) ?? window.sessionStorage.getItem(key);
    if (!raw) return null;
    const parsed = JSON.parse(raw) as PersistedChatSnapshot;
    if (!parsed || !Array.isArray(parsed.entries)) return null;
    return parsed;
  } catch {
    return null;
  }
}

function writePersistedChat(workspaceId: string, goalId: string, snap: PersistedChatSnapshot): void {
  const key = chatStorageKey(workspaceId, goalId);
  const encoded = JSON.stringify(snap);
  try {
    window.localStorage.setItem(key, encoded);
  } catch {
    // 忽略浏览器存储配额错误
  }
  try {
    window.sessionStorage.setItem(key, encoded);
  } catch {
    // 忽略浏览器隐私模式配额错误
  }
}

interface CrossTopicArchivedItem {
  id: string;
  targetTopicKey: string;
  targetBot: string;
  sourceTopicKey: string;
  text: string;
  at: number;
}

function excludedContextStorageKey(workspaceId: string, goalId: string): string {
  return `teda.l3.ctx.excl.v1:${workspaceId || 'default'}:${goalId || '__workspace__'}`;
}

function readExcludedContextRefs(workspaceId: string, goalId: string): string[] {
  try {
    const raw = window.localStorage.getItem(excludedContextStorageKey(workspaceId, goalId));
    if (!raw) return [];
    const arr = JSON.parse(raw);
    return Array.isArray(arr) ? arr.filter((x): x is string => typeof x === 'string') : [];
  } catch {
    return [];
  }
}

function writeExcludedContextRefs(workspaceId: string, goalId: string, refs: string[]): void {
  try {
    window.localStorage.setItem(excludedContextStorageKey(workspaceId, goalId), JSON.stringify(refs));
  } catch {
    // 忽略存储配额
  }
}

function pinnedContextStorageKey(workspaceId: string, goalId: string): string {
  return `teda.l3.ctx.pin.v1:${workspaceId || 'default'}:${goalId || '__workspace__'}`;
}

function readPinnedContextRefs(workspaceId: string, goalId: string): string[] {
  try {
    const raw = window.localStorage.getItem(pinnedContextStorageKey(workspaceId, goalId)) ??
      window.sessionStorage.getItem(pinnedContextStorageKey(workspaceId, goalId));
    if (!raw) return [];
    const arr = JSON.parse(raw);
    return Array.isArray(arr) ? arr.filter((x): x is string => typeof x === 'string') : [];
  } catch {
    return [];
  }
}

function writePinnedContextRefs(workspaceId: string, goalId: string, refs: string[]): void {
  try {
    const encoded = JSON.stringify(refs);
    window.localStorage.setItem(pinnedContextStorageKey(workspaceId, goalId), encoded);
    window.sessionStorage.setItem(pinnedContextStorageKey(workspaceId, goalId), encoded);
  } catch {
    // 忽略存储配额
  }
}

function crossTopicStorageKey(workspaceId: string, goalId: string): string {
  return `teda.l3.xtopic.v1:${workspaceId || 'default'}:${goalId || '__workspace__'}`;
}

function readCrossTopicArchive(workspaceId: string, goalId: string): CrossTopicArchivedItem[] {
  try {
    const raw = window.localStorage.getItem(crossTopicStorageKey(workspaceId, goalId));
    if (!raw) return [];
    const arr = JSON.parse(raw);
    return Array.isArray(arr) ? (arr as CrossTopicArchivedItem[]) : [];
  } catch {
    return [];
  }
}

function writeCrossTopicArchive(workspaceId: string, goalId: string, items: CrossTopicArchivedItem[]): void {
  try {
    window.localStorage.setItem(crossTopicStorageKey(workspaceId, goalId), JSON.stringify(items));
  } catch {
    // 忽略存储配额
  }
}

function extractMentionTarget(text: string): string {
  const m = text.match(/@([^\s，。！？,:：]{1,24})/);
  return m ? m[1] : '';
}

function formatByteCount(bytes: number | undefined): string {
  const n = Math.max(0, bytes ?? 0);
  if (n >= 1024) return `${(n / 1024).toFixed(1)} KB`;
  return `${n} B`;
}

interface TaskFactSummary {
  stage: string;
  revision: number;
  verdict?: string;
  model?: string;
  artifactCount: number;
  playableRef?: string;
  subtaskDone: number;
  subtaskTotal: number;
  changedFiles: { file_ref: string; rel_path: string; additions?: number; deletions?: number }[];
}

function taskFacts(detail: TaskDetailOut, changedFiles: TaskFactSummary['changedFiles'] = []): TaskFactSummary {
  const subtasks = detail.subtasks ?? [];
  return {
    stage: detail.stage,
    revision: detail.revision,
    verdict: detail.verification?.verdict,
    model: detail.model,
    artifactCount: detail.artifacts?.length ?? 0,
    playableRef: detail.artifacts?.find(a => a.playable_entry_ref)?.playable_entry_ref,
    subtaskDone: subtasks.filter(s => s.status === 'done').length,
    subtaskTotal: subtasks.length,
    changedFiles,
  };
}

function hasBoardResult(goal: BoardGoal): boolean {
  const task = goal.current_task;
  if (!task || task.status === 'needs_reconcile') return true;
  if (!isTaskTerminalStage(task.status)) return false;
  if (task.status !== 'succeeded' || task.suite_id !== 'teda/coding') return true;
  const delivery = currentReviewDelivery(goal);
  return Boolean(delivery && (!task.run_id || task.run_id === delivery.run_id));
}

export function L3WorkbenchShell({
  client,
  session,
  initialGoalId,
  initialTaskId,
  onOpenL4Board,
  onSwitchLegacyWorkbench,
}: L3WorkbenchShellProps) {
  const initialUrl = useMemo(() => readWorkbenchUrlStateFromLocation(), []);

  const [caps, setCaps] = useState<CapabilitiesOut | null>(null);
  const [board, setBoard] = useState<BoardOut | null>(null);
  const [capabilitiesFailed, setCapabilitiesFailed] = useState(false);
  const workspaceLoad = useRef(0);
  const [deliveryIssue, setDeliveryIssue] = useState('');
  const [taskListError, setTaskListError] = useState('');
  const [workspaceTasks, setWorkspaceTasks] = useState<TaskSummaryOut[]>([]);
  const [managersMCP, setManagersMCP] = useState<Extract<ManagersReadOut, { view: 'mcp' }> | null>(null);
  const [managersBSP, setManagersBSP] = useState<Extract<ManagersReadOut, { view: 'bsp' }> | null>(null);

  const [goalsCollapsed, setGoalsCollapsed] = useState(false);
  const [selectedGoalId, setSelectedGoalId] = useState<string>(initialGoalId || initialUrl.goal || '');
  const [mainTab, setMainTab] = useState<L3MainTab>(initialUrl.tab || 'chat');
  const [rightRail, setRightRail] = useState<RightRailPanel>(initialUrl.rail || '');
  const [drillTaskId, setDrillTaskId] = useState<string>(
    initialTaskId || (initialUrl.level === 'L2' || initialUrl.level === 'L1' ? initialUrl.task : ''),
  );
  const [drillBotRef, setDrillBotRef] = useState<string>(initialUrl.bot || '');
  const [drillFileRef, setDrillFileRef] = useState<string>(initialUrl.file || '');
  const [selectedCardTaskId, setSelectedCardTaskId] = useState<string>('');
  const [taskFactsMap, setTaskFactsMap] = useState<Record<string, TaskFactSummary>>({});
  const [moreMenuOpen, setMoreMenuOpen] = useState(false);
  // BU-W05: 议题切换与跨议题 @Bot 隔离归档
  const [activeTopicKey, setActiveTopicKey] = useState<string>(initialUrl.topic || 'main');
  const [crossTopicArchive, setCrossTopicArchive] = useState<CrossTopicArchivedItem[]>([]);
  // BU-W09: 动态上下文来源解释与前端剔除/撤权纠偏（默认折叠进输入栏小胶囊，点击展开）
  const [excludedContextRefs, setExcludedContextRefs] = useState<string[]>([]);
  const [pinnedContextRefs, setPinnedContextRefs] = useState<string[]>([]);
  const [contextPanelOpen, setContextPanelOpen] = useState<boolean>(false);
  const [goalTurns, setGoalTurns] = useState<GoalConversationTurn[]>([]);
  const [collapsedTopics, setCollapsedTopics] = useState<Record<string, boolean>>({});
  const [selectedAgentRef, setSelectedAgentRef] = useState<string>('');
  const fileInputRef = useRef<HTMLInputElement | null>(null);
  const [usageBudget, setUsageBudget] = useState<UsageBudgetState | null>(null);
  // BU-W03: 右轨真实工程文件与冻结变更列表
  const [rightFiles, setRightFiles] = useState<{ taskId: string; files: TaskDeliveryPreviewFileOut[] }>({ taskId: '', files: [] });
  const [rightFilesLoading, setRightFilesLoading] = useState(false);

  // L3 会话状态（按 workspace + goal 持久化，根治 F5 刷新空屏）
  const [chatSnap, setChatSnap] = useState<PersistedChatSnapshot | null>(null);
  const [chatActivity, setChatActivity] = useState<ChatActivity | null>(null);
  const [chatLastSyncAt, setChatLastSyncAt] = useState<number>(0);
  const [liveTickSec, setLiveTickSec] = useState<number>(0);
  const [cancellingChat, setCancellingChat] = useState(false);
  const [restoredNotice, setRestoredNotice] = useState<string>('');
  const [composerHint, setComposerHint] = useState('');
  const [focusComposerTick, setFocusComposerTick] = useState(0);
  const composerInputRef = useRef<HTMLTextAreaElement | null>(null);
  const [sending, setSending] = useState(false);
  const [chatError, setChatError] = useState('');

  // 类型化待决策对象：新建目标 / 交棒 L2 / 本人权限统一走同一决策窗
  const [pendingDecision, setPendingDecision] = useState<PendingDecision | null>(null);
  const [decisionSubmitting, setDecisionSubmitting] = useState(false);
  const [decisionError, setDecisionError] = useState('');
  const [dispatchLoading, setDispatchLoading] = useState(false);
  const [dispatchOptions, setDispatchOptions] = useState<RetryWorkspaceOptionsOut | null>(null);
  const [dispatchOptionsError, setDispatchOptionsError] = useState('');
  const [activeTaskDetail, setActiveTaskDetail] = useState<TaskDetailOut | null>(null);
  const [goalTurnsOwner, setGoalTurnsOwner] = useState({ scope: '', agentRef: '' });
  const autoApprovedPermRefs = useRef<Set<string>>(new Set());
  const autoApprovedTaskIds = useRef<Set<string>>(new Set());
  const promptedPermissionKeysRef = useRef<Set<string>>(new Set());
  const [goalTaskLinks, setGoalTaskLinks] = useState<Record<string, string[]>>({});

  // B3: 私有经验沉淀、授权复用与一键撤权状态
  const [experiences, setExperiences] = useState<ExperienceItemOut[]>([]);
  const [expBusyId, setExpBusyId] = useState<string>('');
  const [expNotice, setExpNotice] = useState<string>('');
  const [presalesToOpen, setPresalesToOpen] = useState('');
  const reviewRef = useRef<HTMLDivElement>(null);
  const [enablingPresales, setEnablingPresales] = useState<boolean>(false);
  const [feedbackMetrics, setFeedbackMetrics] = useState<L4FeedbackMetricsOut | null>(null);
  const streamRef = useRef<HTMLDivElement | null>(null);

  const workspaceId = caps?.workspace?.workspace_id || '';
  const workspaceLabel = caps?.workspace_label || caps?.workspace?.label || '当前工程';

  const allGoals: BoardGoal[] = useMemo(() => board?.goals ?? [], [board]);

  const selectedGoal = useMemo(
    () => allGoals.find(g => g.id === selectedGoalId) ?? allGoals[0] ?? null,
    [allGoals, selectedGoalId],
  );
  const effectiveGoalId = selectedGoal?.id ?? '';
  const closedPresales = selectedGoal?.suite?.suite_id === PRESALES_SUIT_ID && selectedGoal.status === 'completed';
  const requestedGoalRef = useRef('');
  requestedGoalRef.current = selectedGoalId || effectiveGoalId;

  const goalOwnedTaskIds = useCallback((g: BoardGoal | null | undefined): Set<string> => {
    const ids = new Set<string>();
    if (!g) return ids;
    if (g.current_task?.task_id) ids.add(g.current_task.task_id);
    for (const d of g.deliveries ?? []) {
      if (d.task_id) ids.add(d.task_id);
    }
    for (const tid of goalTaskLinks[g.id] ?? []) {
      ids.add(tid);
    }
    return ids;
  }, [goalTaskLinks]);

  const currentGoalOwnedTaskIds = useMemo(() => goalOwnedTaskIds(selectedGoal), [goalOwnedTaskIds, selectedGoal]);

  const tasks = useMemo(() => {
    if (!selectedGoal) return [];
    return workspaceTasks.filter(t => currentGoalOwnedTaskIds.has(t.task_id));
  }, [currentGoalOwnedTaskIds, selectedGoal, workspaceTasks]);

  const availabilityId = useId();
  const adviser = resolveL3ChatSelection(caps?.chat);
  const defaultAdviserRef = adviser.agentRef;
  const defaultAdviserLabel = adviser.label;
  const effectiveAgentRef = selectedAgentRef || defaultAdviserRef;
  const currentAgent = caps?.chat?.agents?.find(agent => agent.ref === effectiveAgentRef);
  const ordinaryChatAvailable = Boolean(currentAgent?.available && caps?.functions?.includes('ui.chat.send'));
  const goalChatAvailable = Boolean(selectedGoal?.spec_revision &&
    caps?.chat?.goal_conversation?.agent_refs?.includes(effectiveAgentRef) &&
    caps.functions.includes('ui.goals.conversation.send'));
  const canSend = Boolean(!closedPresales && workspaceId && !capabilitiesFailed && !adviser.blocked && (ordinaryChatAvailable || goalChatAvailable));
  const canOpenDispatch = !closedPresales && !capabilitiesFailed && (caps?.functions?.includes('ui.goals.start') || caps?.tasks?.execution_available);
  const chatIssue = adviser.error || currentAgent?.unavailable_reason || '请检查顾问配置。';
  const [chatReason, ...chatDetails] = chatIssue.split('。').filter(Boolean);
  const { draft, update: updateDraft, clearSubmitted } = useComposerDraft(session.instance_id, workspaceId, effectiveGoalId);
  const { text: composerText, attachments: composerAttachments } = draft;
  const setComposerText = (text: string) => updateDraft(prev => ({ ...prev, text }));
  const goalContextKey = `${workspaceId}:${effectiveGoalId}:${session.instance_id}`;
  const activeGoalKeyRef = useRef(goalContextKey);
  activeGoalKeyRef.current = goalContextKey;

  const mergeGoalTurns = useCallback((incoming: GoalConversationTurn[]) => {
    if (!incoming.length) return;
    setGoalTurns(prev => {
      const map = new Map<string, GoalConversationTurn>();
      for (const t of prev) map.set(t.command_id, t);
      for (const t of incoming) map.set(t.command_id, { ...map.get(t.command_id), ...t });
      return Array.from(map.values()).sort((a, b) => (a.sequence || 0) - (b.sequence || 0));
    });
  }, []);

  // 恢复和回查只读原工程、原目标和原顾问的账本。功能已登记时也可能被当前会话禁用。
  const goalReaders = !capabilitiesFailed && caps?.instance_id === session.instance_id &&
    caps.functions?.includes('ui.goals.conversation.get') &&
    !caps.unavailable?.some(item => item.func_name === 'ui.goals.conversation.get') &&
    goalTurnsOwner.scope === goalContextKey && workspaceId && effectiveGoalId
    ? caps.chat?.goal_conversation?.agent_refs : undefined;
  const readGoalTurns = useCallback(async (agentRef: string, signal: AbortSignal, commandId?: string) => {
    if (!agentRef || !goalReaders?.includes(agentRef) || typeof client.getGoalConversation !== 'function') return;
    const res = await client.getGoalConversation({
      expected_workspace_id: workspaceId,
      expected_backend_instance_id: session.instance_id,
      goal_id: effectiveGoalId,
      agent_ref: agentRef,
      ...(commandId ? { command_id: commandId } : { limit: 50 }),
    }, signal);
    if (signal.aborted || res.instance_id !== session.instance_id || res.workspace_id !== workspaceId ||
        res.goal_id !== effectiveGoalId || res.agent_ref !== agentRef || !res.turns?.length) return;
    const turns = commandId ? res.turns.filter(turn => turn.command_id === commandId) : res.turns;
    mergeGoalTurns(turns);
    // 只有当前快照对应的原命令才能结束等待。其他轮次的完成回执不能清除本轮中断。
    setChatSnap(prev => {
      if (!prev?.lastCommandId || prev.workspaceId !== workspaceId || prev.agentRef !== agentRef ||
          prev.instanceId !== session.instance_id || activeGoalKeyRef.current !== goalContextKey) return prev;
      const receipt = turns.find(turn => turn.command_id === prev.lastCommandId);
      if (!receipt) return prev;
      const stage = { completed: 'idle', pending: 'responding', failed: 'failed', unconfirmed: 'interrupted' }[receipt.status];
      if (prev.stage === stage && prev.goalTurns?.some(turn =>
        turn.command_id === receipt.command_id && turn.status === receipt.status)) return prev;
      const next = {
        ...prev, stage, updatedAt: Date.now(),
        goalTurns: prev.goalTurns?.map(turn => turn.command_id === receipt.command_id ? receipt : turn),
      };
      writePersistedChat(workspaceId, effectiveGoalId, next);
      return next;
    });
  }, [client, effectiveGoalId, goalContextKey, goalReaders, mergeGoalTurns, session.instance_id, workspaceId]);

  useEffect(() => {
    const ctrl = new AbortController();
    void readGoalTurns(goalTurnsOwner.agentRef, ctrl.signal).catch(() => { /* 保留已恢复的原话 */ });
    return () => ctrl.abort();
  }, [goalTurnsOwner.agentRef, readGoalTurns]);

  const pendingTurn = goalTurns.find(turn => turn.status === 'pending' && turn.command_id);
  const pendingAgent = pendingTurn?.to_agent_ref ||
    (pendingTurn && pendingTurn.command_id === chatSnap?.lastCommandId ? chatSnap.agentRef : goalTurnsOwner.agentRef);
  useEffect(() => {
    const commandId = pendingTurn?.command_id;
    if (!commandId || !goalReaders?.includes(pendingAgent)) return;
    const ctrl = new AbortController();
    const timer = window.setInterval(() => {
      void readGoalTurns(pendingAgent, ctrl.signal, commandId).catch(() => { /* 下一轮继续只读核对 */ });
    }, 1500);
    return () => { ctrl.abort(); window.clearInterval(timer); };
  }, [goalReaders, pendingAgent, pendingTurn?.command_id, readGoalTurns]);

  // 1. 加载真实能力、看板目标与真实 L2 任务列表
  const loadWorkspaceData = useCallback(async (signal?: AbortSignal) => {
    const load = ++workspaceLoad.current;
    const stale = () => signal?.aborted || load !== workspaceLoad.current;
    const [capRes, boardRes] = await Promise.allSettled([
      client.getCapabilities(signal),
      client.getBoard(undefined, signal),
    ]);
    if (stale()) return;
    const available = capRes.status === 'fulfilled' ? capRes.value : null;
    setCapabilitiesFailed(!available);
    if (available) setCaps(available);
    const canList = available?.tasks?.execution_available &&
      available.functions?.includes('ui.tasks.list') &&
      !available.unavailable?.some(item => item.func_name === 'ui.tasks.list');
    if (!canList) {
      setWorkspaceTasks([]);
      setTaskFactsMap({});
      setRightFiles({ taskId: '', files: [] });
      setTaskListError('');
    }
    if (boardRes.status === 'fulfilled') {
      const current = boardRes.value;
      const goalId = requestedGoalRef.current;
      if (goalId && !current.goals.some(goal => goal.id === goalId)) {
        try {
          const closed = await client.getBoard({ goal_id: goalId, include_closed: true }, signal);
          if (stale() || requestedGoalRef.current !== goalId) return;
          const accepted = closed.goals.find(goal => goal.id === goalId && goal.status === 'completed' &&
            goal.suite?.suite_id === PRESALES_SUIT_ID && currentReviewDelivery(goal)?.review?.status === 'accepted');
          if (accepted && closed.instance_id === current.instance_id && closed.instance_id === session.instance_id &&
              current.workspace?.workspace_id && closed.workspace?.workspace_id === current.workspace.workspace_id) {
            setBoard({ ...current, goals: [...current.goals, accepted] });
          } else setBoard(current);
        } catch {
          if (stale()) return;
          setBoard(current);
          setChatError('未能核对已完成的目标，请刷新数据。');
        }
      } else setBoard(current);
    }
    if (!canList) return;
    try {
      const result = await client.listTasks({ limit: 30 }, signal);
      if (stale()) return;
      setWorkspaceTasks(result.tasks ?? []);
      setTaskListError('');
    } catch (err) {
      if (stale()) return;
      setWorkspaceTasks([]);
      setTaskListError(err instanceof Error ? err.message : '请刷新数据重试。');
    }
  }, [client, session.instance_id]);

  useEffect(() => {
    const ctrl = new AbortController();
    void loadWorkspaceData(ctrl.signal);
    // 预加载一次已登记工作空间与只读参考目录，支撑左轨多项目与动态上下文来源展示
    client.getRetryWorkspace('', ctrl.signal)
      .then(opts => {
        if (!ctrl.signal.aborted) setDispatchOptions(opts);
      })
      .catch(() => { /* 无任务运行时时静默忽略 */ });
    if (typeof client.getL4Overview === 'function') {
      client.getL4Overview({ expected_backend_instance_id: session.instance_id, window_hours: 24 }, ctrl.signal)
        .then(ov => {
          if (!ctrl.signal.aborted && ov.feedback_metrics) setFeedbackMetrics(ov.feedback_metrics);
        })
        .catch(() => { /* 无 L4 概览时静默忽略 */ });
    }
    return () => ctrl.abort();
  }, [client, loadWorkspaceData, session.instance_id]);

  // 2. 切目标或 F5 刷新时：先瞬时从 sessionStorage 恢复历史（零空屏），再对账真实 ui.chat.get
  // 严禁把已退出旧实例的 responding/starting 快照伪装成“仍在运行”！
  useEffect(() => {
    if (!workspaceId) return;
    setExcludedContextRefs(readExcludedContextRefs(workspaceId, effectiveGoalId));
    setPinnedContextRefs(readPinnedContextRefs(workspaceId, effectiveGoalId));
    setCrossTopicArchive(readCrossTopicArchive(workspaceId, effectiveGoalId));
    const saved = readPersistedChat(workspaceId, effectiveGoalId);
    setGoalTurnsOwner({
      scope: goalContextKey,
      agentRef: saved?.goalTurns?.length ? saved.agentRef : defaultAdviserRef,
    });
    setGoalTurns(saved?.goalTurns ?? []);
    setChatActivity(null);
    setChatLastSyncAt(0);
    setChatError('');

    if (!saved) {
      setChatSnap(null);
      setRestoredNotice('');
      return;
    }

    const wasInFlight = saved.stage === 'starting' || saved.stage === 'responding' || saved.stage === 'running';
    const goalTurn = saved.goalTurns?.find(turn => turn.command_id === saved.lastCommandId);
    if (goalTurn || !saved.conversationRef || saved.instanceId !== session.instance_id) {
      const normalized: PersistedChatSnapshot = wasInFlight
        ? { ...saved, stage: 'interrupted', updatedAt: Date.now() }
        : saved;
      setChatSnap(normalized);
      if (wasInFlight) {
        writePersistedChat(workspaceId, effectiveGoalId, normalized);
        setRestoredNotice('');
      } else if (saved.conversationRef && !goalTurn) {
        setRestoredNotice('已保留上次对话快照（后台实例已更新，继续发话将无缝开启新轮次）');
      } else {
        setRestoredNotice('');
      }
      return;
    }

    setChatSnap(saved);
    const ctrl = new AbortController();
    client
      .getChat(saved.conversationRef, ctrl.signal, { goalId: effectiveGoalId || undefined })
      .then((live: ChatOut) => {
        if (ctrl.signal.aborted) return;
        const mergedEntries = (live.entries && live.entries.length > 0) ? live.entries : saved.entries;
        const updated: PersistedChatSnapshot = {
          instanceId: session.instance_id,
          workspaceId,
          conversationRef: live.conversation_ref || saved.conversationRef,
          agentRef: live.agent_ref || saved.agentRef,
          stage: live.stage || saved.stage,
          lastCommandId: live.last_command_id || saved.lastCommandId,
          entries: mergedEntries,
          updatedAt: Date.now(),
        };
        setChatSnap(updated);
        setChatActivity(live.activity ?? null);
        setChatLastSyncAt(Date.now());
        if (live.error) setChatError(live.error);
        writePersistedChat(workspaceId, effectiveGoalId, updated);
        setRestoredNotice('已从后端原位恢复对话进度（未重复发问或扣费）');
      })
      .catch(() => {
        if (ctrl.signal.aborted) return;
        if (wasInFlight) {
          const stopped: PersistedChatSnapshot = { ...saved, stage: 'interrupted', updatedAt: Date.now() };
          setChatSnap(stopped);
          writePersistedChat(workspaceId, effectiveGoalId, stopped);
          setRestoredNotice('未在当前后台找到上次在途会话（已停止计时，未在运行，可重新发话）');
        } else {
          setRestoredNotice('已从本页缓存保留原对话进度');
        }
      });
    return () => ctrl.abort();
  }, [client, effectiveGoalId, session.instance_id, workspaceId]);

  useEffect(() => setComposerHint(''), [goalContextKey]);

  const promptComposerForUtterance = useCallback((message: string) => {
    setMainTab('chat');
    setComposerHint(message);
    setFocusComposerTick(t => t + 1);
  }, []);

  useEffect(() => {
    if (focusComposerTick === 0 || mainTab !== 'chat') return;
    composerInputRef.current?.focus();
  }, [focusComposerTick, mainTab]);

  // 3. 在途回复实时同步（优先走 A1 SSE 推送 /web/api/stream?kind=chat，不支持或断开时自动无缝回退 1.2s 轮询）
  const trackingGoalTurn = chatSnap?.goalTurns?.some(turn => turn.command_id === chatSnap.lastCommandId);
  const activePollConvRef = chatSnap?.instanceId === session.instance_id && !trackingGoalTurn ? chatSnap.conversationRef : '';
  const activePollStage = chatSnap?.stage ?? '';
  useEffect(() => {
    if (!activePollConvRef) return;
    if (activePollStage !== 'starting' && activePollStage !== 'responding' && activePollStage !== 'running') return;
    let alive = true;
    let fallbackTimer: number | null = null;
    let consecutiveErrors = 0;

    const applyLiveChat = (live: ChatOut) => {
      if (!alive) return;
      consecutiveErrors = 0;
      setChatActivity(live.activity ?? null);
      setChatLastSyncAt(Date.now());
      if (live.error) setChatError(live.error);
      setChatSnap(prev => {
        if (!prev) return prev;
        const next: PersistedChatSnapshot = {
          instanceId: session.instance_id,
          workspaceId,
          conversationRef: live.conversation_ref || prev.conversationRef,
          agentRef: live.agent_ref || prev.agentRef,
          stage: live.stage || 'idle',
          lastCommandId: live.last_command_id || prev.lastCommandId,
          entries: live.entries && live.entries.length > 0 ? live.entries : prev.entries,
          updatedAt: Date.now(),
        };
        writePersistedChat(workspaceId, effectiveGoalId, next);
        return next;
      });
    };

    const pollOnce = () => {
      client
        .getChat(activePollConvRef, undefined, { goalId: effectiveGoalId || undefined })
        .then(applyLiveChat)
        .catch(() => {
          if (!alive) return;
          consecutiveErrors += 1;
          if (consecutiveErrors >= 2) {
            if (fallbackTimer !== null) {
              window.clearInterval(fallbackTimer);
              fallbackTimer = null;
            }
            setChatError('与后台在途会话连接已断开（后台可能已重启），已停止等待，未在继续运行。');
            setChatSnap(prev => {
              if (!prev) return prev;
              const stopped: PersistedChatSnapshot = { ...prev, stage: 'interrupted', updatedAt: Date.now() };
              writePersistedChat(workspaceId, effectiveGoalId, stopped);
              return stopped;
            });
          }
        });
    };

    const unsub = subscribeChatStream({
      conversationRef: activePollConvRef,
      goalId: effectiveGoalId || undefined,
      onData: applyLiveChat,
      onDone: () => {
        pollOnce();
      },
      onError: () => {
        if (!alive || fallbackTimer !== null) return;
        pollOnce();
        fallbackTimer = window.setInterval(pollOnce, 1200);
      },
    });

    return () => {
      alive = false;
      unsub();
      if (fallbackTimer !== null) window.clearInterval(fallbackTimer);
    };
  }, [activePollConvRef, activePollStage, client, effectiveGoalId, session.instance_id, workspaceId]);

  // 3d. B3: 加载当前工作区私有经验清单（默认私有、显式授权后才进入当前目标上下文）
  const loadExperiences = useCallback(async (signal?: AbortSignal) => {
    if (typeof client.listExperiences !== 'function') return;
    try {
      const res = await client.listExperiences(
        {
          goal_id: effectiveGoalId || undefined,
          workspace_id: workspaceId || undefined,
          expected_workspace_id: workspaceId || undefined,
        },
        signal,
      );
      if (!signal?.aborted) setExperiences(res.items ?? []);
    } catch {
      // 静默忽略未启用经验存储的测试 mock
    }
  }, [client, effectiveGoalId, workspaceId]);

  useEffect(() => {
    if (!workspaceId) return;
    const ctrl = new AbortController();
    void loadExperiences(ctrl.signal);
    return () => ctrl.abort();
  }, [loadExperiences, workspaceId]);

  const handleExtractExperience = async (taskId: string) => {
    if (typeof client.extractExperience !== 'function' || expBusyId) return;
    setExpBusyId(taskId);
    setExpNotice('');
    setChatError('');
    try {
      const res = await client.extractExperience({
        command_id: nextCommandId('expext'),
        task_id: taskId,
        expected_backend_instance_id: session.instance_id,
        workspace_id: workspaceId || undefined,
        expected_workspace_id: workspaceId || undefined,
      });
      setExpNotice(`✓ 已沉淀为私有经验候选「${res.experience.title}」（默认未授权复用、不对外分享），可在「🧠 上下文」中审核授权。`);
      setContextPanelOpen(true);
      await loadExperiences();
    } catch (err) {
      setChatError(err instanceof Error ? err.message : '抽取私有经验失败');
    } finally {
      setExpBusyId('');
    }
  };

  const handleToggleExperienceAuth = async (item: ExperienceItemOut) => {
    if (expBusyId) return;
    setExpBusyId(item.id);
    setExpNotice('');
    setChatError('');
    try {
      if (item.active_for_goal) {
        await client.revokeExperience({
          command_id: nextCommandId('exprev'),
          experience_id: item.id,
          goal_id: effectiveGoalId || undefined,
          expected_backend_instance_id: session.instance_id,
          workspace_id: workspaceId || undefined,
          expected_workspace_id: workspaceId || undefined,
        });
        setExpNotice(`⛔ 已撤销私有经验「${item.title}」在当前目标的复用授权（下轮不再注入）。`);
      } else {
        await client.authorizeExperience({
          command_id: nextCommandId('expauth'),
          experience_id: item.id,
          goal_id: effectiveGoalId || undefined,
          expected_backend_instance_id: session.instance_id,
          workspace_id: workspaceId || undefined,
          expected_workspace_id: workspaceId || undefined,
        });
        setExpNotice(`✓ 已授权私有经验「${item.title}」仅在当前目标边界内复用。`);
      }
      await loadExperiences();
    } catch (err) {
      setChatError(err instanceof Error ? err.message : '更新经验授权失败');
    } finally {
      setExpBusyId('');
    }
  };

  // B2: 一键在 L3 启用女装客服 BSP 业务套件（≤2 步完成绑定）
  const handleEnablePresalesSuite = async () => {
    if (enablingPresales) return;
    setEnablingPresales(true);
    setChatError('');
    try {
      let goalId = selectedGoal?.id || '';
      let goalRev = selectedGoal?.revision || 0;
      let topicId = board?.topics?.[0]?.id || '';
      if (!goalId) {
        if (!topicId) {
          const b1 = await client.applyBoard({
            action: 'create_topic',
            command_id: nextCommandId('topic'),
            title: '女装售前接待',
            summary: '由 L3 工作台建立客服接待议题',
          });
          setBoard(b1);
          topicId = b1.topics?.[0]?.id ?? '';
        }
        if (topicId) {
          const title = composerText.trim() || '女装售前咨询与报价核验';
          const b2 = await client.applyBoard({
            action: 'create_goal',
            command_id: nextCommandId('goal'),
            topic_id: topicId,
            title,
            objective: title,
          });
          setBoard(b2);
          const resultId = b2.receipt?.result_id ?? '';
          const created = resultId ? b2.goals?.find(g => g.id === resultId) : undefined;
          if (!created) throw new Error('新建目标回执缺少 result_id 或未找到对应目标，无法确认归属。');
          goalId = created.id;
          goalRev = created.revision;
          setSelectedGoalId(created.id);
        }
      }
      if (goalId && selectedGoal?.suite?.suite_id !== PRESALES_SUIT_ID) {
        const b3 = await client.applyBoard({
          action: 'select_suite',
          command_id: nextCommandId('pssuite'),
          goal_id: goalId,
          expected_revision: goalRev,
          suite_id: PRESALES_SUIT_ID,
          suite_revision: '2',
          reason: '用户在 L3 工作台启用女装客服 BSP 业务套件',
        });
        setPresalesToOpen(goalId);
        setBoard(b3);
      }
      setRestoredNotice('已启用客服套件。打开客服草稿，核对店铺资料和顾客原话。');
    } catch (err) {
      setChatError(err instanceof Error ? err.message : '启用客服套件失败');
    } finally {
      setEnablingPresales(false);
    }
  };

  // 3b. 严格绑定当前后台实例的在途状态：旧实例快照绝不伪装成正在运行或空转计时
  const isSameLiveInstance = Boolean(chatSnap && chatSnap.instanceId === session.instance_id);
  const isInFlight = sending || (
    isSameLiveInstance &&
    (chatSnap?.stage === 'responding' || chatSnap?.stage === 'starting' || chatSnap?.stage === 'running')
  );
  useEffect(() => {
    if (!isInFlight) {
      setLiveTickSec(0);
      return;
    }
    const timer = window.setInterval(() => setLiveTickSec(s => s + 1), 1000);
    return () => window.clearInterval(timer);
  }, [isInFlight]);

  // 3c. 为 L3 压缩任务卡异步拉取真实事实摘要（验收结论、产物数、变更文件及 +/- 行数）
  useEffect(() => {
    if (tasks.length === 0 || typeof client.getTask !== 'function') return;
    const targets = tasks.slice(0, 5).filter(t => {
      const fact = taskFactsMap[t.task_id];
      return isTaskTerminalStage(t.stage) && (fact?.stage !== t.stage || fact.revision !== t.revision);
    });
    if (targets.length === 0) return;
    const ctrl = new AbortController();
    Promise.allSettled(
      targets.map(async t => {
        const detail = await client.getTask(t.task_id, ctrl.signal);
        if (detail.task_id !== t.task_id || detail.stage !== t.stage || detail.revision !== t.revision) throw new Error('任务回执与当前请求不一致');
        const runId = detail.runs?.[detail.runs.length - 1]?.run ?? '';
        const art = detail.artifacts?.find(a => a.candidate_id) ?? detail.artifacts?.[0];
        let changedFiles: TaskFactSummary['changedFiles'] = [];
        if (runId && art?.candidate_id && typeof client.listTaskDeliveryPreview === 'function') {
          try {
            const preview = await client.listTaskDeliveryPreview({
              task_id: detail.task_id,
              expected_run: runId,
              expected_candidate_id: art.candidate_id,
              expected_patch_digest: art.patch_digest,
              expected_verifier_digest: detail.verifier_digest,
              expected_workspace_ref: detail.workspace_ref,
              expected_goal_id: selectedGoal?.id,
              expected_backend_instance_id: session.instance_id,
            }, ctrl.signal);
            changedFiles = (preview.files ?? [])
              .filter(f => f.changed)
              .slice(0, 4)
              .map(f => ({
                file_ref: f.file_ref,
                rel_path: f.rel_path,
                additions: f.additions,
                deletions: f.deletions,
              }));
          } catch {
            // 预览不可用时回退仅展示任务级摘要
          }
        }
        return { taskId: t.task_id, fact: taskFacts(detail, changedFiles) };
      }),
    ).then(results => {
      if (ctrl.signal.aborted) return;
      const nextPatch: Record<string, TaskFactSummary> = {};
      for (const r of results) {
        if (r.status === 'fulfilled') {
          nextPatch[r.value.taskId] = r.value.fact;
        }
      }
      if (Object.keys(nextPatch).length > 0) {
        setTaskFactsMap(prev => ({ ...prev, ...nextPatch }));
      }
    });
    return () => ctrl.abort();
  }, [client, selectedGoal?.current_task?.task_id, selectedGoal?.id, session.instance_id, taskFactsMap, tasks]);

  const homeVisit = useContext(BrandHome)?.visit ?? 0;
  const previousVisit = useRef(homeVisit);
  useLayoutEffect(() => {
    if (previousVisit.current === homeVisit) return;
    previousVisit.current = homeVisit;
    setDrillTaskId('');
    setDrillBotRef('');
    setDrillFileRef('');
    setMainTab('chat');
    setActiveTopicKey('main');
    setRightRail('');
    setMoreMenuOpen(false);
    setGoalsCollapsed(false);
  }, [homeVisit]);

  // 4. 同步 URL hash（#wb?...），F5 刷新精确定位层/目标/主签/右轨
  useEffect(() => {
    if (drillTaskId || !workspaceId) return; // L2DrilldownLiveContainer 自己管 L2/L1 hash
    const hash = serializeWorkbenchUrlState({
      level: 'L3',
      proj: workspaceId,
      goal: effectiveGoalId,
      tab: mainTab,
      topic: activeTopicKey === 'main' ? '' : activeTopicKey,
      bot: '',
      task: '',
      run: '',
      anchor: 0,
      file: '',
      c1Tab: 'tasks',
      rail: rightRail,
    });
    if (hash && window.location.hash !== hash) {
      window.history.replaceState(null, '', `${window.location.pathname}${hash}`);
    }
  }, [activeTopicKey, drillTaskId, effectiveGoalId, mainTab, rightRail, workspaceId]);

  // 5. 右轨打开「管理」时拉取真实 MCP / BSP 清单；打开「文件」时拉取最新冻结副本文件清单
  useEffect(() => {
    if (rightRail === 'files' && tasks.length > 0) {
      const target = tasks.find(t => t.stage === 'succeeded' || t.stage === 'pending_review') ?? tasks[0];
      if (!target || rightFiles.taskId === target.task_id) return;
      const ctrl = new AbortController();
      setRightFilesLoading(true);
      client.getTask(target.task_id, ctrl.signal)
        .then(detail => {
          if (ctrl.signal.aborted || detail.task_id !== target.task_id) return;
          const runId = detail.runs?.[detail.runs.length - 1]?.run ?? '';
          const art = detail.artifacts?.find(a => a.candidate_id) ?? detail.artifacts?.[0];
          if (!runId || !art?.candidate_id) {
            setRightFiles({ taskId: target.task_id, files: [] });
            return;
          }
          return client.listTaskDeliveryPreview({
            task_id: detail.task_id,
            expected_run: runId,
            expected_candidate_id: art.candidate_id,
            expected_patch_digest: art.patch_digest,
            expected_verifier_digest: detail.verifier_digest,
            expected_workspace_ref: detail.workspace_ref,
            expected_goal_id: selectedGoal?.id,
            expected_backend_instance_id: session.instance_id,
          }, ctrl.signal).then(res => {
            if (!ctrl.signal.aborted) {
              setRightFiles({ taskId: detail.task_id, files: res.files ?? [] });
            }
          });
        })
        .catch(() => {
          if (!ctrl.signal.aborted) setRightFiles({ taskId: target.task_id, files: [] });
        })
        .finally(() => {
          if (!ctrl.signal.aborted) setRightFilesLoading(false);
        });
      return () => {
        ctrl.abort();
        setRightFilesLoading(false);
      };
    }
    if (rightRail !== 'mgmt' || !caps || !workspaceId) return;
    const ctrl = new AbortController();
    Promise.allSettled([
      client.readManagers(caps, { workspace_id: workspaceId, expected_backend_instance_id: session.instance_id, view: 'mcp' }, ctrl.signal),
      client.readManagers(caps, { workspace_id: workspaceId, expected_backend_instance_id: session.instance_id, view: 'bsp' }, ctrl.signal),
    ]).then(([mcpRes, bspRes]) => {
      if (ctrl.signal.aborted) return;
      if (mcpRes.status === 'fulfilled' && mcpRes.value.view === 'mcp') setManagersMCP(mcpRes.value);
      if (bspRes.status === 'fulfilled' && bspRes.value.view === 'bsp') setManagersBSP(bspRes.value);
    });
    return () => ctrl.abort();
  }, [caps, client, rightFiles.taskId, rightRail, selectedGoal?.current_task?.task_id, selectedGoal?.id, session.instance_id, tasks, workspaceId]);

  // 5c. 右轨「⚙ 管理」打开时读取真实用量与预算（getBudget/getSuiteBilling 或通用 call 兜底，缺失时静默降级）
  useEffect(() => {
    if (rightRail !== 'mgmt') return;
    const ctrl = new AbortController();
    const extClient = client as TedaWebClient & {
      getBudget?: (signal?: AbortSignal) => Promise<{ settings?: UsageBudgetSettings }>;
      getSuiteBilling?: (args?: Record<string, unknown>, signal?: AbortSignal) => Promise<SuiteBillingGetOut>;
    };
    const load = async () => {
      const next: UsageBudgetState = {};
      const tasksToRun: Promise<void>[] = [];

      tasksToRun.push((async () => {
        try {
          if (typeof extClient.getBudget === 'function') {
            const b = await extClient.getBudget(ctrl.signal);
            next.settings = b?.settings ?? null;
          } else if (typeof client.call === 'function') {
            const b = await client.call<{ settings?: UsageBudgetSettings }>('ui.budget.get', {}, ctrl.signal);
            next.settings = b?.settings ?? null;
          }
        } catch { /* 预算接口未开放 */ }
      })());

      tasksToRun.push((async () => {
        try {
          if (typeof client.call === 'function') {
            next.taskBudget = await client.call<TaskBudgetGetOut>('ui.task_budget.get', {
              expected_workspace_id: workspaceId || undefined,
              ...(effectiveGoalId ? { goal_id: effectiveGoalId, expected_goal_id: effectiveGoalId } : {}),
              ...(tasks[0] ? { task_id: tasks[0].task_id } : {}),
            }, ctrl.signal);
          }
        } catch { /* 任务预算未开放 */ }
      })());

      const invocationId = (selectedGoal?.runs ?? []).filter(r => r.invocation_id).slice(-1)[0]?.invocation_id;
      tasksToRun.push((async () => {
        try {
          if (typeof extClient.getSuiteBilling === 'function') {
            next.billing = await extClient.getSuiteBilling({ goal_id: effectiveGoalId }, ctrl.signal);
          } else if (invocationId && typeof client.call === 'function') {
            next.billing = await client.call<SuiteBillingGetOut>('ui.suite.billing.get', {
              goal_id: effectiveGoalId,
              invocation_id: invocationId,
            }, ctrl.signal);
          }
        } catch { /* 套件计费未开放或无调用单 */ }
      })());

      await Promise.allSettled(tasksToRun);
      if (!ctrl.signal.aborted) setUsageBudget(next);
    };
    void load();
    return () => ctrl.abort();
  }, [client, effectiveGoalId, rightRail, selectedGoal?.runs, tasks, workspaceId]);

  // 5b. 活跃 L2 任务仅从当前目标明确拥有的 task_id 中选择；不回落全局首项或未认领推断
  const activeTaskId = useMemo(() => {
    if (!selectedGoal) return '';
    const active = tasks.find(
      t => currentGoalOwnedTaskIds.has(t.task_id) && !isTaskTerminalStage(t.stage),
    );
    return active?.task_id ?? '';
  }, [currentGoalOwnedTaskIds, selectedGoal, tasks]);

  useEffect(() => {
    if (!activeTaskId || !effectiveGoalId || !workspaceId) {
      setActiveTaskDetail(null);
      return;
    }
    const ctrl = new AbortController();
    let inFlight = false;
    setActiveTaskDetail(prev => (prev && prev.task_id === activeTaskId ? prev : null));
    const pollOnce = () => {
      if (ctrl.signal.aborted || inFlight) return;
      inFlight = true;
      client.getTask(activeTaskId, ctrl.signal)
        .then(detail => {
          if (ctrl.signal.aborted || detail.task_id !== activeTaskId) return;
          setActiveTaskDetail(detail);
          if (isTaskTerminalStage(detail.stage)) {
            const { stage, revision, attempts, updated_at } = detail;
            setWorkspaceTasks(prev => prev.map(t => t.task_id === activeTaskId && t.revision <= revision
              ? { ...t, stage, revision, attempts, updated_at } : t));
            setRightFiles(prev => prev.taskId === activeTaskId ? { taskId: '', files: [] } : prev);
          }
        })
        .catch(() => { /* 下一轮继续只读核对 */ })
        .finally(() => { inFlight = false; });
    };
    pollOnce();
    const timer = window.setInterval(pollOnce, 1600);
    return () => {
      ctrl.abort();
      window.clearInterval(timer);
    };
  }, [activeTaskId, client, effectiveGoalId, workspaceId]);

  // 终态任务和目标交付分别读取。只补查当前目标，不能用“执行成功”合成签收依据。
  const resultTaskId = selectedGoal && !hasBoardResult(selectedGoal)
    ? tasks.find(t => t.task_id === selectedGoal.current_task?.task_id && isTaskTerminalStage(t.stage))?.task_id
    : undefined;
  const goalRevision = selectedGoal?.revision ?? 0;
  useEffect(() => {
    setDeliveryIssue('');
    if (!resultTaskId || !workspaceId) return;
    const ctrl = new AbortController();
    const delays = [400, 1200, 3000, 8000];
    let timer: number | undefined;
    let attempts = 0;
    const sync = async () => {
      timer = undefined;
      try {
        const result = await client.getBoard({ goal_id: effectiveGoalId, include_closed: true },
          AbortSignal.any([ctrl.signal, AbortSignal.timeout(12000)]));
        if (ctrl.signal.aborted) return;
        if (result.instance_id !== session.instance_id || result.workspace?.workspace_id !== workspaceId) {
          setDeliveryIssue('交付记录来自不同工程或后台实例，请重新连接原工程。');
          return;
        }
        const fresh = result.goals.find(g => g.id === effectiveGoalId);
        if (fresh && fresh.revision >= goalRevision && fresh.current_task?.task_id !== resultTaskId) {
          setDeliveryIssue('该目标的执行任务已变更，请点「刷新数据」核对新任务。');
          return;
        }
        if (fresh && fresh.revision >= goalRevision && hasBoardResult(fresh)) {
          setBoard(prev => prev && ({ ...prev, goals: prev.goals.map(g =>
            g.id === effectiveGoalId && g.current_task?.task_id === resultTaskId && g.revision <= fresh.revision ? fresh : g) }));
          return;
        }
      } catch {
        if (ctrl.signal.aborted) return;
      }
      if (attempts >= delays.length) {
        setDeliveryIssue('任务已结束，仍在核对本轮交付记录。恢复连接后会自动重试。');
      }
      timer = window.setTimeout(() => void sync(), delays[attempts++] ?? 30000);
    };
    const reconnect = () => {
      if (timer === undefined || document.hidden) return;
      window.clearTimeout(timer);
      void sync();
    };
    void sync();
    window.addEventListener('online', reconnect);
    document.addEventListener('visibilitychange', reconnect);
    return () => {
      ctrl.abort();
      window.clearTimeout(timer);
      window.removeEventListener('online', reconnect);
      document.removeEventListener('visibilitychange', reconnect);
    };
  }, [client, effectiveGoalId, goalRevision, resultTaskId, session.instance_id, workspaceId]);

  // 仅当当前目标明确拥有当前活动任务时才暴露该任务详情；切目标立即隐藏旧审批
  const activeTaskDetailForGoal = useMemo(() => (
    activeTaskId && activeTaskDetail && activeTaskDetail.task_id === activeTaskId && currentGoalOwnedTaskIds.has(activeTaskDetail.task_id)
      ? activeTaskDetail
      : null
  ), [activeTaskDetail, activeTaskId, currentGoalOwnedTaskIds]);
  const activeTaskOwnedByCurrentGoal = Boolean(activeTaskDetailForGoal);

  // L2/L1 仅在后端明确标记 auto/full、本次为已授权启动任务、且后端明确给出 allow_once 时放行例行计划；
  // 缺能力、未知、拒绝或其他选项绝不自动放行或兜底。
  useEffect(() => {
    if (!activeTaskDetailForGoal || !activeTaskDetailForGoal.pending?.length) return;
    const mode = caps?.tasks?.permission_mode;
    if (mode !== 'auto' && mode !== 'full') return;
    const isAuthorizedAutoTask = autoApprovedTaskIds.current.has(activeTaskDetailForGoal.task_id);
    if (!isAuthorizedAutoTask) return;
    if (!selectedGoal || !currentGoalOwnedTaskIds.has(activeTaskDetailForGoal.task_id)) return;
    const routinePlanPerm = activeTaskDetailForGoal.pending.find(
      p => p.permission_ref.startsWith('codingsop-approve-') && !autoApprovedPermRefs.current.has(p.permission_ref),
    );
    if (!routinePlanPerm) return;
    const optionId = findExplicitAllowOnceOptionId(routinePlanPerm.options);
    if (optionId !== 'allow_once') return;
    autoApprovedPermRefs.current.add(routinePlanPerm.permission_ref);
    client.respondTaskPermission({
      command_id: nextCommandId('autoplan'),
      task_id: activeTaskDetailForGoal.task_id,
      run: routinePlanPerm.run,
      grant_epoch: routinePlanPerm.grant_epoch ?? activeTaskDetailForGoal.grant_epoch,
      permission_ref: routinePlanPerm.permission_ref,
      option_id: optionId,
      expected_revision: activeTaskDetailForGoal.revision,
      expected_backend_instance_id: session.instance_id,
    }).then(updated => {
      if (activeGoalKeyRef.current !== goalContextKey) return;
      setActiveTaskDetail(updated);
      setRestoredNotice('✓ 已按后台 Auto/Full 模式自动核准例行计划（仅提交后端明确提供的 allow_once）');
    }).catch(() => {
      autoApprovedPermRefs.current.delete(routinePlanPerm.permission_ref);
    });
  }, [activeTaskDetailForGoal, caps?.tasks?.permission_mode, client, currentGoalOwnedTaskIds, goalContextKey, selectedGoal, session.instance_id]);

  // 待决策：冻结原话/目标归属/工程/请求 id，禁止切目标误用、重入与过期提交
  const recentSameGoalUtterance = useCallback((goalId: string): { text: string; sequence?: number } => {
    if (!goalId) return { text: '' };
    if (goalTurnsOwner.scope === goalContextKey && effectiveGoalId === goalId) {
      const userTurns = goalTurns
        .filter(t => t.sender_kind !== 'bot' && typeof t.input === 'string' && t.input.trim())
        .sort((a, b) => (b.sequence || 0) - (a.sequence || 0));
      if (userTurns.length > 0) {
        return { text: (userTurns[0].input || '').trim(), sequence: userTurns[0].sequence };
      }
    }
    if (workspaceId) {
      const persisted = readPersistedChat(workspaceId, goalId);
      const userEntries = (persisted?.entries ?? []).filter(
        e => e.kind === 'user' && typeof e.text === 'string' && e.text.trim(),
      );
      if (userEntries.length > 0) {
        return { text: userEntries[userEntries.length - 1].text.trim() };
      }
    }
    return { text: '' };
  }, [effectiveGoalId, goalContextKey, goalTurns, goalTurnsOwner, workspaceId]);

  const executableSuites = useMemo<ExecutableSuiteOption[]>(() => {
    const map = new Map<string, ExecutableSuiteOption>();
    for (const s of [...(board?.suites ?? []), ...(caps?.board?.suites ?? [])]) {
      if (!s || s.suite_id !== 'teda/coding' || !s.suite_revision) continue;
      const key = `${s.suite_id}@${s.suite_revision}`;
      if (!map.has(key)) {
        map.set(key, {
          suite_id: s.suite_id,
          suite_revision: s.suite_revision,
          name: s.name || s.suite_id,
          mode: s.mode,
          summary: s.summary,
          status_label: s.status_label,
        });
      }
    }
    return Array.from(map.values());
  }, [board?.suites, caps?.board?.suites]);

  const decisionCostCapText = useMemo(() => {
    const settings = usageBudget?.settings;
    if (!settings) return '未知（后端未返回预算配置）';
    if (!settings.enabled) return '未启用参考预算上限';
    if (settings.limit === undefined || settings.limit === null) return '未知（未返回预算限额）';
    const currency = settings.currency ? ` ${settings.currency}` : '';
    return `参考预算限额 ${settings.limit}${currency}`;
  }, [usageBudget]);

  const decisionCostEstimateText = '未知（后端未返回本轮估价）';

  const decisionAuthModeText = useMemo(() => {
    const mode = caps?.tasks?.permission_mode;
    const count = caps?.tasks?.permission_blacklist_count;
    if (!mode) return '未知（后端未返回 L2/L1 权限模式）';
    const modeLabel = mode === 'ask' ? '逐次确认（ask）' : mode === 'auto' || mode === 'full' ? `自动放行（${mode}）` : mode;
    return count !== undefined ? `${modeLabel}；黑名单 ${count} 条拦截` : modeLabel;
  }, [caps?.tasks?.permission_blacklist_count, caps?.tasks?.permission_mode]);

  const decisionLiveGoal = useMemo(() => {
    if (!pendingDecision) return null;
    const targetId = pendingDecision.kind === 'create_goal'
      ? pendingDecision.contextGoalId
      : pendingDecision.goalId;
    if (!targetId) return null;
    return allGoals.find(g => g.id === targetId) ?? null;
  }, [allGoals, pendingDecision]);

  const decisionValidation = useMemo<PendingDecisionValidation>(() => {
    if (!pendingDecision) return { status: 'active', reason: '' };
    const currentGoal = allGoals.find(g => g.id === effectiveGoalId) ?? null;
    return validatePendingDecision(pendingDecision, {
      instanceId: session.instance_id,
      workspaceId,
      currentGoalId: currentGoal?.id ?? '',
      currentGoalRevision: currentGoal?.revision ?? 0,
      currentGoalExists: Boolean(currentGoal),
    });
  }, [allGoals, effectiveGoalId, pendingDecision, session.instance_id, workspaceId]);

  const permissionLiveValidation = useMemo(() => {
    if (!pendingDecision || pendingDecision.kind !== 'permission') return null;
    const owns = Boolean(
      selectedGoal &&
      pendingDecision.goalId === effectiveGoalId &&
      currentGoalOwnedTaskIds.has(pendingDecision.taskId),
    );
    return validateLivePermission(pendingDecision, owns ? activeTaskDetailForGoal : null, owns, effectiveGoalId);
  }, [activeTaskDetailForGoal, currentGoalOwnedTaskIds, effectiveGoalId, pendingDecision, selectedGoal]);

  const closePendingDecision = () => {
    if (decisionSubmitting) return;
    setPendingDecision(null);
    setDecisionError('');
    setDispatchOptionsError('');
  };

  const openCreateGoalDecision = () => {
    if (decisionSubmitting) return;
    if (composerAttachments.length > 0) {
      promptComposerForUtterance('新建目标和交棒只使用文字。请先在对话中发送或移除附件。');
      return;
    }
    const utterance = composerText.trim();
    if (!utterance) {
      promptComposerForUtterance('请先在主输入框写下目标文字，再点「＋ 目标」。');
      return;
    }
    const contextGoal = selectedGoal;
    setDecisionError('');
    setDispatchOptionsError('');
    setPendingDecision({
      id: nextCommandId('dec'),
      kind: 'create_goal',
      instanceId: session.instance_id,
      workspaceId,
      workspaceLabel,
      contextGoalId: contextGoal?.id ?? '',
      contextGoalTitle: contextGoal?.title ?? '',
      contextGoalRevision: contextGoal?.revision ?? 0,
      goalId: '',
      goalTitle: '',
      goalRevision: 0,
      utterance,
      utteranceSource: 'composer',
      requestId: nextCommandId('goal'),
      topicRequestId: nextCommandId('topic'),
    });
  };

  const openDispatchDecision = async () => {
    if (decisionSubmitting) return;
    if (composerAttachments.length > 0) {
      promptComposerForUtterance('新建目标和交棒只使用文字。请先在对话中发送或移除附件。');
      return;
    }
    const typed = composerText.trim();
    let utterance = typed;
    let utteranceSource: DecisionUtteranceSource = typed ? 'composer' : 'none';
    let utteranceTurnSequence: number | undefined;
    if (!utterance && effectiveGoalId) {
      const recent = recentSameGoalUtterance(effectiveGoalId);
      if (recent.text) {
        utterance = recent.text;
        utteranceSource = 'goal_recent_turn';
        utteranceTurnSequence = recent.sequence;
      } else if (selectedGoal?.objective?.trim() || selectedGoal?.title?.trim()) {
        utterance = (selectedGoal.objective || selectedGoal.title || '').trim();
        utteranceSource = 'goal_objective';
      }
    }
    if (!utterance) {
      promptComposerForUtterance('请先在主输入框写下本轮需求，再点「🚀 交棒 L2 执行」。');
      return;
    }
    const contextGoal = selectedGoal;
    setDecisionError('');
    setDispatchOptionsError('');
    setPendingDecision({
      id: nextCommandId('dec'),
      kind: 'dispatch_l2',
      instanceId: session.instance_id,
      workspaceId,
      workspaceLabel,
      contextGoalId: contextGoal?.id ?? '',
      contextGoalTitle: contextGoal?.title ?? '',
      contextGoalRevision: contextGoal?.revision ?? 0,
      goalId: contextGoal?.id ?? '',
      goalTitle: contextGoal?.title ?? '',
      goalRevision: contextGoal?.revision ?? 0,
      utterance,
      utteranceSource,
      utteranceTurnSequence,
      requestId: nextCommandId('l3start'),
    });
    setDispatchLoading(true);
    try {
      const opts = await client.getRetryWorkspace('');
      setDispatchOptions(opts);
    } catch (err) {
      setDispatchOptionsError(err instanceof Error ? err.message : '无法读取 L2 执行档位');
    } finally {
      setDispatchLoading(false);
    }
  };

  // 去重键绑定工程、目标、任务、run、grant_epoch、permission_ref：轮询、取消、切换目标返回都不重弹
  const permissionPromptKey = useCallback(
    (taskId: string, perm: TaskPermissionOut, detailGrantEpoch?: number) =>
      [workspaceId, effectiveGoalId, taskId, perm.run, perm.grant_epoch ?? detailGrantEpoch ?? '', perm.permission_ref].join('|'),
    [effectiveGoalId, workspaceId],
  );

  const openPermissionDecision = (perm: TaskPermissionOut) => {
    const detail = activeTaskDetailForGoal;
    if (decisionSubmitting || !detail || !selectedGoal || !activeTaskOwnedByCurrentGoal) return;
    promptedPermissionKeysRef.current.add(permissionPromptKey(detail.task_id, perm, detail.grant_epoch));
    const utterance = (detail.goal || '').trim();
    setDecisionError('');
    setDispatchOptionsError('');
    setPendingDecision({
      id: nextCommandId('dec'),
      kind: 'permission',
      instanceId: session.instance_id,
      workspaceId,
      workspaceLabel,
      contextGoalId: effectiveGoalId,
      contextGoalTitle: selectedGoal.title,
      contextGoalRevision: selectedGoal.revision ?? 0,
      goalId: effectiveGoalId,
      goalTitle: selectedGoal.title,
      goalRevision: selectedGoal.revision ?? 0,
      utterance,
      utteranceSource: utterance ? 'task_goal' : 'none',
      requestId: nextCommandId('perm'),
      taskId: detail.task_id,
      taskRevision: detail.revision,
      taskGoal: detail.goal,
      taskProfileRef: detail.profile_ref || '',
      run: perm.run,
      grantEpoch: perm.grant_epoch ?? detail.grant_epoch,
      permissionRef: perm.permission_ref,
      purpose: perm.purpose || '',
      argv: perm.argv ?? [],
      options: normalizePermissionOptions(perm.options),
      permissionAt: perm.at,
    });
  };

  // 主对话页收到本目标新的待审批权限时，仅在真正需要本人决定且无其他弹窗/提交/下钻时主动打开一次；
  // 主动与手工打开都记作已提示；Esc 后保留原卡片可手动重开；不自动提交、不抢 Auto/Full 合法授权的例行计划。
  useEffect(() => {
    if (mainTab !== 'chat' || pendingDecision || decisionSubmitting || isInFlight || cancellingChat || drillTaskId) return;
    if (!selectedGoal || !effectiveGoalId || !workspaceId) return;
    const detail = activeTaskDetailForGoal;
    if (!detail || !activeTaskOwnedByCurrentGoal) return;
    if (typeof document !== 'undefined' && document.querySelector('dialog[open]')) return;
    const mode = caps?.tasks?.permission_mode;
    const autoAuthorizedTask = autoApprovedTaskIds.current.has(detail.task_id);
    const candidate = (detail.pending ?? []).find(perm => {
      if (normalizePermissionOptions(perm.options).length === 0) return false;
      if (autoApprovedPermRefs.current.has(perm.permission_ref)) return false;
      const autoRoutinePlan =
        (mode === 'auto' || mode === 'full') &&
        autoAuthorizedTask &&
        perm.permission_ref.startsWith('codingsop-approve-') &&
        findExplicitAllowOnceOptionId(perm.options) === 'allow_once';
      if (autoRoutinePlan) return false;
      return !promptedPermissionKeysRef.current.has(permissionPromptKey(detail.task_id, perm, detail.grant_epoch));
    });
    if (!candidate) return;
    openPermissionDecision(candidate);
  }, [
    activeTaskDetailForGoal,
    activeTaskOwnedByCurrentGoal,
    cancellingChat,
    caps?.tasks?.permission_mode,
    decisionSubmitting,
    drillTaskId,
    effectiveGoalId,
    isInFlight,
    mainTab,
    openPermissionDecision,
    pendingDecision,
    permissionPromptKey,
    selectedGoal,
    workspaceId,
  ]);

  const handleConfirmDecision = async (selection: DecisionConfirmSelection) => {
    const decision = pendingDecision;
    if (!decision || decisionSubmitting) return;
    const currentGoal = allGoals.find(g => g.id === effectiveGoalId) ?? null;
    const validation = validatePendingDecision(decision, {
      instanceId: session.instance_id,
      workspaceId,
      currentGoalId: currentGoal?.id ?? '',
      currentGoalRevision: currentGoal?.revision ?? 0,
      currentGoalExists: Boolean(currentGoal),
    });
    if (validation.status !== 'active') {
      setDecisionError(validation.reason);
      return;
    }
    setDecisionError('');

    if (decision.kind === 'create_goal') {
      const utterance = decision.utterance.trim();
      if (!utterance) {
        setDecisionError('未找到可用目标文字；请取消后在主输入框填写。');
        return;
      }
      setDecisionSubmitting(true);
      try {
        let latestBoard = board;
        let topicId = latestBoard?.topics?.[0]?.id ?? '';
        if (!topicId) {
          latestBoard = await client.applyBoard({
            action: 'create_topic',
            command_id: decision.topicRequestId,
            title: '核心工作议题',
            summary: '由 L3 工作台在用户确认新建目标后建立',
          });
          setBoard(latestBoard);
          topicId = latestBoard.topics?.[0]?.id ?? '';
        }
        if (!topicId) throw new Error('无法创建或取得工作议题');
        const updated = await client.applyBoard({
          action: 'create_goal',
          command_id: decision.requestId,
          topic_id: topicId,
          title: utterance,
          objective: utterance,
        });
        setBoard(updated);
        const resultId = updated.receipt?.result_id ?? '';
        const created = resultId ? updated.goals?.find(g => g.id === resultId) : undefined;
        if (!created) throw new Error('新建目标回执缺少 result_id 或未找到对应目标，无法确认归属。');
        setSelectedGoalId(created.id);
        if (decision.utteranceSource === 'composer' && composerText.trim() === decision.utterance) {
          clearSubmitted();
        }
        setPendingDecision(null);
        setRestoredNotice('✓ 已从当前文字新建目标（未发送给旧目标，未启动执行）');
        await loadWorkspaceData();
      } catch (err) {
        setDecisionError(err instanceof Error ? err.message : '新建目标失败');
      } finally {
        setDecisionSubmitting(false);
      }
      return;
    }

    if (decision.kind === 'dispatch_l2') {
      const utterance = decision.utterance.trim();
      if (!utterance) {
        setDecisionError('未找到本轮原话；请取消后在主输入框填写。');
        return;
      }
      const suite = executableSuites.find(
        s => s.suite_id === selection.suiteId && s.suite_revision === selection.suiteRevision,
      );
      const profileOk = (dispatchOptions?.profiles ?? []).some(
        p => p.ref === selection.profileRef && p.available,
      );
      const workspaceOk = (dispatchOptions?.workspaces ?? []).some(w => w.ref === selection.workspaceRef);
      const verifierOk = (dispatchOptions?.verifiers ?? []).some(v => v.ref === selection.verifierRef);
      if (
        !suite ||
        !selection.profileRef ||
        !profileOk ||
        !selection.workspaceRef ||
        !workspaceOk ||
        !selection.verifierRef ||
        !verifierOk
      ) {
        setDecisionError('所选套件、执行者、工程或独立验收器不可用；请重新点选。');
        return;
      }
      setDecisionSubmitting(true);
      try {
        const targetGoal = decision.goalId
          ? allGoals.find(g => g.id === decision.goalId) ?? null
          : null;
        if (decision.goalId && !targetGoal) throw new Error('当前目标已不存在，请取消后重新发起。');
        const title = decision.goalId ? (decision.goalTitle || utterance) : utterance;
        const objective = utterance;
        let goalId = decision.goalId || '';
        let goalRev = targetGoal?.revision ?? decision.goalRevision;
        let goalSuiteId = targetGoal?.suite?.suite_id || '';
        let goalSuiteRev = targetGoal?.suite?.suite_revision || '';
        let goalObjective = targetGoal?.objective || '';
        let topicId = board?.topics?.[0]?.id || '';
        if (!goalId) {
          if (!topicId) {
            const b1 = await client.applyBoard({
              action: 'create_topic',
              command_id: `${decision.requestId}-topic`,
              title: '核心工作议题',
              summary: '由 L3 决策窗授权后建立',
            });
            setBoard(b1);
            topicId = b1.topics?.[0]?.id ?? '';
          }
          if (!topicId) throw new Error('无法创建或取得工作议题');
          const b2 = await client.applyBoard({
            action: 'create_goal',
            command_id: `${decision.requestId}-goal`,
            topic_id: topicId,
            title,
            objective,
          });
          setBoard(b2);
          const resultId = b2.receipt?.result_id ?? '';
          const created = resultId ? b2.goals?.find(g => g.id === resultId) : undefined;
          if (!created) throw new Error('新建目标回执缺少 result_id 或未找到对应目标，无法确认归属。');
          goalId = created.id;
          goalRev = created.revision;
          goalSuiteId = created.suite?.suite_id || '';
          goalSuiteRev = created.suite?.suite_revision || '';
          goalObjective = created.objective || '';
          setSelectedGoalId(created.id);
        }
        if (goalId && targetGoal?.status === 'completed') {
          const bReopen = await client.applyBoard({
            action: 'reopen_goal',
            command_id: `${decision.requestId}-reopen`,
            goal_id: goalId,
            expected_revision: goalRev,
            reason: '同一目标下进入新一轮需求演进迭代',
          });
          setBoard(bReopen);
          const reopened = (bReopen.goals ?? []).find(g => g.id === goalId);
          if (reopened) {
            goalRev = reopened.revision;
            goalObjective = reopened.objective || '';
          }
        }
        if (goalId && objective !== goalObjective.trim()) {
          const bUpd = await client.applyBoard({
            action: 'update_goal',
            command_id: `${decision.requestId}-updgoal`,
            goal_id: goalId,
            expected_revision: goalRev,
            objective,
          });
          setBoard(bUpd);
          const updated = (bUpd.goals ?? []).find(g => g.id === goalId);
          if (updated) {
            goalRev = updated.revision;
            goalObjective = updated.objective || objective;
          }
        }
        if (goalId && (goalSuiteId !== suite.suite_id || goalSuiteRev !== suite.suite_revision)) {
          const b3 = await client.applyBoard({
            action: 'select_suite',
            command_id: `${decision.requestId}-suite`,
            goal_id: goalId,
            expected_revision: goalRev,
            suite_id: suite.suite_id,
            suite_revision: suite.suite_revision,
            reason: '用户在 L3 决策窗明确点选套件并授权受控 L2 执行',
          });
          setBoard(b3);
          const updatedGoal = (b3.goals ?? []).find(g => g.id === goalId);
          if (updatedGoal) goalRev = updatedGoal.revision;
        }
        const started = await client.startGoal({
          command_id: decision.requestId,
          expected_workspace_id: decision.workspaceId || workspaceId || undefined,
          expected_config_revision: dispatchOptions?.config_revision || undefined,
          confirmed: true,
          ...(goalId ? { goal_id: goalId, expected_goal_revision: goalRev } : { topic_id: topicId }),
          draft: { title, objective },
          suite_id: suite.suite_id,
          suite_revision: suite.suite_revision,
          profile_ref: selection.profileRef || '',
          workspace_ref: selection.workspaceRef || '',
          verifier_ref: selection.verifierRef || '',
          read_refs: selection.readRefs ?? [],
        });
        const startedTaskId = started?.task?.task_id;
        if (startedTaskId) {
          autoApprovedTaskIds.current.add(startedTaskId);
          if (goalId) {
            setGoalTaskLinks(prev => {
              const cur = prev[goalId] ?? [];
              if (cur.includes(startedTaskId)) return prev;
              return { ...prev, [goalId]: [...cur, startedTaskId] };
            });
          }
        }
        if (decision.utteranceSource === 'composer' && composerText.trim() === decision.utterance) {
          clearSubmitted();
        }
        setPendingDecision(null);
        setRestoredNotice('✓ 已按你的明确授权启动隔离 L2 执行（不改原工程，独立验收）');
        await loadWorkspaceData();
      } catch (err) {
        setDecisionError(err instanceof Error ? err.message : '启动 L2 执行失败');
        void loadWorkspaceData();
      } finally {
        setDecisionSubmitting(false);
      }
      return;
    }

    const optionId = selection.permissionOptionId || '';
    const owns = Boolean(
      selectedGoal &&
      effectiveGoalId &&
      decision.goalId === effectiveGoalId &&
      currentGoalOwnedTaskIds.has(decision.taskId),
    );
    const liveCheck = validateLivePermission(
      decision,
      owns ? activeTaskDetailForGoal : null,
      owns,
      effectiveGoalId,
    );
    if (!liveCheck.ok) {
      setDecisionError(liveCheck.reason);
      return;
    }
    const isAllowedExactId =
      (optionId === 'allow_once' || optionId === 'reject') &&
      ALLOWED_PERMISSION_OPTION_IDS.includes(optionId) &&
      liveCheck.options.some(opt => opt.id === optionId);
    if (!isAllowedExactId) {
      setDecisionError('只接受后端明确返回的 allow_once 或 reject 选项；未知或缺失选项不会提交。');
      return;
    }
    setDecisionSubmitting(true);
    try {
      const updated = await client.respondTaskPermission({
        command_id: decision.requestId,
        task_id: decision.taskId,
        run: decision.run,
        grant_epoch: decision.grantEpoch,
        permission_ref: decision.permissionRef,
        option_id: optionId,
        expected_revision: decision.taskRevision,
        expected_backend_instance_id: decision.instanceId,
      });
      setActiveTaskDetail(updated);
      setPendingDecision(null);
      setRestoredNotice('✓ 已按所选明确选项提交权限决定');
      await loadWorkspaceData();
    } catch (err) {
      setDecisionError(err instanceof Error ? err.message : '提交权限决定失败');
    } finally {
      setDecisionSubmitting(false);
    }
  };

  // 动态上下文候选来源列表（目标规格 + 已授权只读参考目录 + L3 压缩任务摘要）
  const availableContextSources = useMemo(() => {
    const list: { ref: string; label: string; kind: string; removable: boolean }[] = [
      {
        ref: `goal:${effectiveGoalId || 'workspace'}`,
        label: selectedGoal ? `目标规格 · ${selectedGoal.title.slice(0, 18)}` : `工程目标 · ${workspaceLabel}`,
        kind: 'goal_spec',
        removable: false,
      },
    ];
    for (const ws of dispatchOptions?.workspaces ?? []) {
      for (const ro of ws.read_only ?? []) {
        const ref = `read:${ro.ref}`;
        if (!list.some(item => item.ref === ref)) {
          list.push({
            ref,
            label: `${ro.label || ro.ref} (${ro.ref})`,
            kind: 'read_only_ref',
            removable: true,
          });
        }
      }
    }
    if (tasks.length > 0) {
      list.push({
        ref: `compressed:${tasks[0].task_id}`,
        label: `L3 压缩卡 · ${tasks[0].profile_ref || 'L2'}（不重传原始命令全量日志）`,
        kind: 'compressed_card',
        removable: true,
      });
    }
    return list;
  }, [dispatchOptions, effectiveGoalId, selectedGoal, tasks, workspaceLabel]);

  const toggleExcludeContext = (ref: string) => {
    setExcludedContextRefs(prev => {
      const isAdding = !prev.includes(ref);
      const next = isAdding ? [...prev, ref] : prev.filter(x => x !== ref);
      if (workspaceId) writeExcludedContextRefs(workspaceId, effectiveGoalId, next);
      if (isAdding) {
        setPinnedContextRefs(pinPrev => {
          if (!pinPrev.includes(ref)) return pinPrev;
          const nextPins = pinPrev.filter(x => x !== ref);
          if (workspaceId) writePinnedContextRefs(workspaceId, effectiveGoalId, nextPins);
          return nextPins;
        });
      }
      return next;
    });
  };

  const togglePinContext = (ref: string) => {
    setPinnedContextRefs(prev => {
      const isAdding = !prev.includes(ref);
      const next = isAdding ? [...prev, ref] : prev.filter(x => x !== ref);
      if (workspaceId) writePinnedContextRefs(workspaceId, effectiveGoalId, next);
      if (isAdding) {
        setExcludedContextRefs(exPrev => {
          if (!exPrev.includes(ref)) return exPrev;
          const nextEx = exPrev.filter(x => x !== ref);
          if (workspaceId) writeExcludedContextRefs(workspaceId, effectiveGoalId, nextEx);
          return nextEx;
        });
      }
      return next;
    });
  };

  const handleFilesSelected = async (files: FileList | null) => {
    if (!files || files.length === 0) return;
    const list = Array.from(files).slice(0, 5);
    const added: ComposerAttachment[] = [];
    for (const file of list) {
      const isImage = file.type.startsWith('image/');
      if (isImage) {
        const previewUrl = await new Promise<string>((resolve) => {
          const reader = new FileReader();
          reader.onload = () => resolve(typeof reader.result === 'string' ? reader.result : '');
          reader.onerror = () => resolve('');
          reader.readAsDataURL(file);
        });
        added.push({
          id: nextCommandId('att'),
          name: file.name,
          kind: 'image',
          mime: file.type || 'image/png',
          size: file.size,
          ref: `attachment:image:${file.name}:${file.size}`,
          previewUrl: previewUrl || undefined,
        });
      } else if (file.size <= 32 * 1024) {
        const content = await new Promise<string>((resolve) => {
          try {
            const reader = new FileReader();
            reader.onload = () => resolve(typeof reader.result === 'string' ? reader.result : '');
            reader.onerror = () => {
              if (typeof file.text === 'function') file.text().then(resolve).catch(() => resolve(''));
              else resolve('');
            };
            reader.readAsText(file);
          } catch {
            if (typeof file.text === 'function') file.text().then(resolve).catch(() => resolve(''));
            else resolve('');
          }
        });
        added.push({
          id: nextCommandId('att'),
          name: file.name,
          kind: 'text',
          mime: file.type || 'text/plain',
          size: file.size,
          ref: `attachment:file:${file.name}`,
          content,
        });
      } else {
        added.push({
          id: nextCommandId('att'),
          name: file.name,
          kind: 'text',
          mime: file.type || 'text/plain',
          size: file.size,
          ref: `attachment:file:${file.name}`,
          note: '超过 32KB，仅附文件元数据引用',
        });
      }
    }
    updateDraft(prev => ({
      ...prev,
      attachments: [...prev.attachments, ...added].slice(0, 8),
      missingAttachments: false,
    }));
  };

  // 6. 发送真实消息给常驻顾问 Bot（优先走带 pin/exclude 与上下文回执的 sendGoalConversation；不支持时回退 sendChat）
  const handleSend = async () => {
    const text = composerText.trim();
    if (!canSend || (!text && composerAttachments.length === 0) || sending) return;
    const sendGoalKey = goalContextKey;
    const sameGoal = () => activeGoalKeyRef.current === sendGoalKey;
    setSending(true);
    setComposerHint('');
    setChatError('');

    const attachmentLines = composerAttachments.map(a => {
      if (a.kind === 'image') return `[附件图片: ${a.name} · ${a.mime} · ${a.size}B · ${a.ref}]`;
      if (typeof a.content === 'string') return `[附件文本: ${a.name} (${a.size}B)]\n${a.content}`;
      return `[附件元数据: ${a.name} · ${a.size}B · ${a.note || '仅元数据'}]`;
    });
    const composedText = [text || '请查收我附上的文件/截图参考。', ...attachmentLines].filter(Boolean).join('\n\n');

    const mention = extractMentionTarget(text);
    if (mention) {
      const targetTopicKey = `bot:${mention}`;
      const archivedItem: CrossTopicArchivedItem = {
        id: nextCommandId('xtopic'),
        targetTopicKey,
        targetBot: mention,
        sourceTopicKey: activeTopicKey,
        text: composedText,
        at: Date.now(),
      };
      setCrossTopicArchive(prev => {
        const next = [...prev, archivedItem];
        if (workspaceId) writeCrossTopicArchive(workspaceId, effectiveGoalId, next);
        return next;
      });
    }

    const cmdId = nextCommandId('l3');
    const prevEntries = chatSnap?.entries ?? [];
    const nextSeq = prevEntries.reduce((max, e) => Math.max(max, e.seq || 0), 0) + 1;
    const optimisticUser: ChatEntry = {
      seq: nextSeq,
      kind: 'user',
      text: composedText,
    };
    const sameInstanceConv = chatSnap && chatSnap.instanceId === session.instance_id
      ? chatSnap.conversationRef
      : '';

    const pendingSnap: PersistedChatSnapshot = {
      instanceId: session.instance_id,
      workspaceId,
      conversationRef: sameInstanceConv,
      agentRef: effectiveAgentRef,
      stage: 'responding',
      lastCommandId: cmdId,
      entries: [...prevEntries, optimisticUser],
      updatedAt: Date.now(),
    };
    setChatSnap(pendingSnap);
    if (workspaceId) writePersistedChat(workspaceId, effectiveGoalId, pendingSnap);
    clearSubmitted();

    if (selectedGoal?.id && workspaceId && typeof client.sendGoalConversation === 'function') {
      try {
        const out = await client.sendGoalConversation({
          expected_workspace_id: workspaceId,
          expected_backend_instance_id: session.instance_id,
          goal_id: selectedGoal.id,
          agent_ref: effectiveAgentRef,
          goal_revision: selectedGoal.spec_revision || selectedGoal.revision || 1,
          command_id: cmdId,
          text: composedText,
          pin_context_refs: pinnedContextRefs,
          exclude_context_refs: excludedContextRefs,
          ...(activeTopicKey && activeTopicKey !== 'main' && !activeTopicKey.startsWith('bot:')
            ? { topic_id: activeTopicKey }
            : {}),
        });
        const mergedMap = new Map<string, GoalConversationTurn>();
        for (const t of goalTurns) mergedMap.set(t.command_id, t);
        for (const t of out.turns ?? []) mergedMap.set(t.command_id, { ...mergedMap.get(t.command_id), ...t });
        const mergedTurns = Array.from(mergedMap.values()).sort((a, b) => (a.sequence || 0) - (b.sequence || 0));
        const replies = (out.turns ?? []).filter(t => t.status === 'completed' && t.reply).map(t => t.reply as string);
        const hasPending = (out.turns ?? []).some(t => t.status === 'pending');
        const nextEntries = replies.length > 0
          ? [...prevEntries, optimisticUser, ...replies.map((r, i) => ({ seq: nextSeq + 1 + i, kind: 'assistant', text: r }))]
          : [...prevEntries, optimisticUser];
        const nextSnap: PersistedChatSnapshot = {
          ...pendingSnap,
          stage: hasPending ? 'responding' : 'idle',
          entries: nextEntries,
          updatedAt: Date.now(),
          goalTurns: mergedTurns,
        };
        if (workspaceId) writePersistedChat(workspaceId, effectiveGoalId, nextSnap);
        if (!sameGoal()) {
          setSending(false);
          return;
        }
        mergeGoalTurns(out.turns ?? []);
        setChatSnap(nextSnap);
        setSending(false);
        return;
      } catch (err) {
        const code = err instanceof WebAPIError ? normalizeProblemCode(err.code) : '';
        const message = err instanceof Error ? err.message : '';
        const capabilityFallback =
          code === 'capabilityunavailable' || code === 'funcnotfound';
        const needsGoalContext = excludedContextRefs.length > 0 || pinnedContextRefs.length > 0 ||
          activeTopicKey !== 'main' || Boolean(mention);
        if (!capabilityFallback || !ordinaryChatAvailable || needsGoalContext) {
          if (sameGoal()) {
            if (capabilityFallback) {
              updateDraft(prev => prev.text || prev.attachments.length ? prev : draft);
            }
            setChatError(capabilityFallback && needsGoalContext
              ? '目标对话不可用。为保留本轮来源和议题限制，未转为普通对话。'
              : message || '发送失败');
            setChatSnap(prev => {
              const stopped = prev ? { ...prev, stage: 'interrupted' } : prev;
              if (stopped && workspaceId) writePersistedChat(workspaceId, effectiveGoalId, stopped);
              return stopped;
            });
          }
          setSending(false);
          return;
        }
      }
    }
    if (!sameGoal()) {
      setSending(false);
      return;
    }

    const outboundText = excludedContextRefs.length > 0
      ? `[动态上下文纠偏：用户已剔除/撤权以下来源，本轮禁止引用：${excludedContextRefs.join(', ')}]\n${composedText}`
      : composedText;

    try {
      const out = await client.sendChat({
        conversation_ref: sameInstanceConv,
        agent_ref: effectiveAgentRef,
        command_id: cmdId,
        text: outboundText,
        expected_backend_instance_id: session.instance_id,
        goal_id: effectiveGoalId || undefined,
      });
      const finalEntries = out.entries && out.entries.length > 0
        ? out.entries
        : [...prevEntries, optimisticUser];
      const nextSnap: PersistedChatSnapshot = {
        instanceId: session.instance_id,
        workspaceId,
        conversationRef: out.conversation_ref || sameInstanceConv,
        agentRef: out.agent_ref || effectiveAgentRef,
        stage: out.stage || 'idle',
        lastCommandId: out.last_command_id || cmdId,
        entries: finalEntries,
        updatedAt: Date.now(),
      };
      if (workspaceId) writePersistedChat(workspaceId, effectiveGoalId, nextSnap);
      if (!sameGoal()) return;
      setChatSnap(nextSnap);
      setChatActivity(out.activity ?? null);
      setChatLastSyncAt(Date.now());
      if (out.error) setChatError(out.error);
    } catch (err) {
      if (!sameGoal()) return;
      setChatError(err instanceof Error ? err.message : '发送失败');
      setChatSnap(prev => {
        const stopped = prev ? { ...prev, stage: 'interrupted' } : prev;
        if (stopped && workspaceId) writePersistedChat(workspaceId, effectiveGoalId, stopped);
        return stopped;
      });
    } finally {
      setSending(false);
    }
  };

  const handleCancelChatTurn = async () => {
    if (!chatSnap?.conversationRef || !chatSnap.lastCommandId || cancellingChat) return;
    const cancelGoalKey = goalContextKey;
    setCancellingChat(true);
    try {
      const out = await client.cancelChat({
        conversation_ref: chatSnap.conversationRef,
        command_id: chatSnap.lastCommandId,
        expected_backend_instance_id: session.instance_id,
        goal_id: effectiveGoalId || undefined,
      });
      if (activeGoalKeyRef.current !== cancelGoalKey) return;
      setChatActivity(out.activity ?? null);
      setChatLastSyncAt(Date.now());
      const nextSnap: PersistedChatSnapshot = {
        ...chatSnap,
        stage: out.stage || 'cancelled',
        entries: out.entries && out.entries.length > 0 ? out.entries : chatSnap.entries,
        updatedAt: Date.now(),
      };
      setChatSnap(nextSnap);
      if (workspaceId) writePersistedChat(workspaceId, effectiveGoalId, nextSnap);
    } catch (err) {
      setChatError(err instanceof Error ? err.message : '中断本轮失败');
    } finally {
      setCancellingChat(false);
    }
  };

  const visibleEntries = chatSnap?.entries ?? [];
  const failedTurnStart = chatSnap?.stage === 'failed'
    ? visibleEntries.reduce((start, item, index) => item.kind === 'user' ? index : start, -1)
    : visibleEntries.length;
  const lastEntryLen = visibleEntries.length > 0 ? visibleEntries[visibleEntries.length - 1].text.length : 0;

  const topicGroups = useMemo(() => {
    const map = new Map<string, GoalConversationTurn[]>();
    for (const t of goalTurns) {
      const key = t.topic_title || t.topic_id || '主议题';
      const arr = map.get(key) ?? [];
      arr.push(t);
      map.set(key, arr);
    }
    return Array.from(map.entries()).map(([key, turns]) => ({ key, turns }));
  }, [goalTurns]);

  const currentTopicTitle = useMemo(() => {
    const last = goalTurns[goalTurns.length - 1];
    return last ? (last.topic_title || last.topic_id || '主议题') : '主议题';
  }, [goalTurns]);

  const isPresalesGoal = Boolean(selectedGoal?.suite?.suite_id === PRESALES_SUIT_ID);
  const hasPlayableFact = tasks.some(t => {
    const fact = taskFactsMap[t.task_id];
    return fact && (fact.playableRef || fact.artifactCount > 0);
  });
  const hasPlayableEntry = Boolean(
    hasPlayableFact ||
    selectedGoal?.deliveries?.some(d => d.interactive_resource || d.task_id || d.status === 'pending_review') ||
    isPresalesGoal ||
    ((tasks.length > 0 || selectedGoal) &&
      /游戏|试玩|playable|game/i.test(`${selectedGoal?.title || ''} ${selectedGoal?.objective || ''} ${tasks.map(t => t.goal).join(' ')}`)),
  );

  const handleOneClickPlay = () => {
    const targetTask =
      tasks.find(t => taskFactsMap[t.task_id]?.playableRef) ??
      tasks.find(t => (taskFactsMap[t.task_id]?.artifactCount ?? 0) > 0) ??
      tasks[0];
    if (targetTask && !isPresalesGoal) {
      setDrillFileRef('');
      setDrillBotRef('');
      setDrillTaskId(targetTask.task_id);
      return;
    }
    setMainTab('chat');
    setRestoredNotice('已进入试玩/验收入口：可在下方复核交付、试玩客服或查看 L2 执行产物。');
  };

  const renderContextSourceRow = (
    s: { kind: string; ref: string; reason: string },
    keyPrefix: string,
    fromExcludedList: boolean,
  ) => {
    const pinned = pinnedContextRefs.includes(s.ref);
    const excluded = excludedContextRefs.includes(s.ref) || fromExcludedList;
    return (
      <div key={`${keyPrefix}-${s.ref}`} className="l3wb-ctx-source-row">
        <div className="l3wb-ctx-source-meta">
          <span className="l3wb-pill" style={{ padding: '0 5px', fontSize: 10 }}>{s.kind}</span>
          <code className="l3wb-ctx-ref">{s.ref}</code>
          <span className="l3wb-ctx-reason">{s.reason || (fromExcludedList ? '后端已排除' : '')}</span>
          {fromExcludedList && <span className="l3wb-pill warn" style={{ padding: '0 5px', fontSize: 10 }}>本轮未引用</span>}
        </div>
        <div style={{ display: 'flex', gap: 4, flexShrink: 0 }}>
          <button
            type="button"
            className={`l3wb-btn ${pinned ? 'primary' : ''}`}
            style={{ padding: '2px 7px', fontSize: 10.5 }}
            aria-pressed={pinned}
            title={pinned ? '取消固定该上下文来源' : '固定到后续轮次上下文'}
            onClick={() => togglePinContext(s.ref)}
          >
            📌 固定
          </button>
          <button
            type="button"
            className={`l3wb-btn ${excluded ? 'accent-soft' : ''}`}
            style={{ padding: '2px 7px', fontSize: 10.5 }}
            aria-pressed={excluded}
            title={excluded ? '恢复下一轮引用该来源' : '下一轮剔除该上下文来源'}
            onClick={() => toggleExcludeContext(s.ref)}
          >
            ✕ 下轮剔除
          </button>
        </div>
      </div>
    );
  };

  const renderGoalTurnItem = (turn: GoalConversationTurn) => {
    const usedCount = turn.context_sources?.length ?? 0;
    const excludedCount = turn.excluded_sources?.length ?? 0;
    return (
      <div key={`gt-${turn.command_id}`} className="l3wb-gt-item">
        {turn.input && (
          <TimedMessage className="l3wb-user-msg" at={turn.input_at} headingClass="l3wb-msg-meta"
            sender={`👤 你${turn.topic_title ? ` · ${turn.topic_title}` : ''}`}>
            {turn.input}
          </TimedMessage>
        )}
        {(turn.status === 'failed' || turn.status === 'unconfirmed') && (
          <div className="l3wb-notice warn" role="status">
            {turn.status === 'failed' ? '本轮回复失败，未自动重发。' : '本轮结果尚未确认，请先刷新核对。'}
          </div>
        )}
        {((turn.status === 'completed' && turn.reply) || turn.status === 'pending') && (
          <TimedMessage className="l3wb-bot-msg" at={turn.reply_at} headingClass="l3wb-bot-head"
            sender={<strong style={{ color: 'var(--accent-text, #58a6ff)' }}>
              🧭 {caps?.chat?.agents?.find(a => a.ref === (turn.to_agent_ref || effectiveAgentRef))?.label || defaultAdviserLabel}
            </strong>}
            badge={<span className="l3wb-bot-role">{turn.status === 'pending' ? '回复中' : `轮次 #${turn.sequence}`}</span>}>
            <div className="l3wb-bot-body">
              <ModelResponse text={turn.reply || '正在生成回复…'} streaming={turn.status === 'pending'} />
            </div>
            {(usedCount > 0 || excludedCount > 0) && (
              <details className="l3wb-ctx-details">
                <summary>🔍 上下文依据（已用 {usedCount} · 已排除 {excludedCount}）</summary>
                <div className="l3wb-ctx-source-list">
                  {(turn.context_sources ?? []).map(s => renderContextSourceRow(s, `cs-${turn.command_id}`, false))}
                  {(turn.excluded_sources ?? []).map(s => renderContextSourceRow(s, `exs-${turn.command_id}`, true))}
                </div>
              </details>
            )}
          </TimedMessage>
        )}
      </div>
    );
  };

  // 流式正常渲染：仅当用户已在底部 120px 内时平滑跟随新内容，不抢夺向上翻阅历史时的滚动条（严格置于条件 return 之前）
  useEffect(() => {
    if (drillTaskId || mainTab !== 'chat') return;
    const el = streamRef.current;
    if (!el) return;
    const distanceToBottom = el.scrollHeight - el.scrollTop - el.clientHeight;
    if (distanceToBottom <= 120) {
      el.scrollTop = el.scrollHeight;
    }
  }, [chatActivity?.response_bytes, chatActivity?.thinking_bytes, drillTaskId, lastEntryLen, mainTab, visibleEntries.length]);

  // 全宽钻入已打磨好的第 1 轮多页签 L2/L1 (C1) 透视页
  if (drillTaskId) {
    return (
      <div className="l3wb-root">
        <div className="l3wb-rail">
          <div className="l3wb-rail-group">
            <BrandLink />
            <button type="button" className="l3wb-icon-btn" onClick={onOpenL4Board} title="L4 跨域总控看板">
              🌐
            </button>
            <div className="l3wb-rail-sep" />
            <button
              type="button"
              className="l3wb-icon-btn active"
              onClick={() => setDrillTaskId('')}
              title={`返回 ${workspaceLabel} L3`}
            >
              🚀
            </button>
          </div>
          <div className="l3wb-rail-group">
            <span className="l3wb-avatar" title="当前用户">A</span>
          </div>
        </div>
        <div style={{ flex: 1, minWidth: 0, display: 'flex', flexDirection: 'column', overflow: 'hidden' }}>
          <L2DrilldownLiveContainer
            client={client}
            instanceId={session.instance_id}
            workspaceId={workspaceId}
            selectedGoal={selectedGoal}
            goals={allGoals}
            initialTaskId={drillTaskId}
            initialBotRef={drillBotRef}
            initialFileRef={drillFileRef}
            taskDetail={null}
            taskEvents={[]}
            onBackToL3={() => {
              setDrillTaskId('');
              setDrillBotRef('');
              setDrillFileRef('');
            }}
          />
        </div>
      </div>
    );
  }

  return (
    <div className="l3wb-root">
      {/* 区 1：最左 56px 图标轨（顶 🌐 L4 + 当前工程 + 折叠键 + 账户） */}
      <aside className="l3wb-rail" aria-label="项目与全局图标轨">
        <div className="l3wb-rail-group">
          <BrandLink />
          <button
            type="button"
            className="l3wb-icon-btn"
            onClick={onOpenL4Board}
            title="返回 🌐 L4 跨域总控看板"
          >
            🌐
          </button>
          <div className="l3wb-rail-sep" />
          <button
            type="button"
            className="l3wb-icon-btn active"
            title={workspaceLabel}
          >
            🚀
            {tasks.length > 0 && <span className="l3wb-dot-badge">{tasks.length}</span>}
          </button>
          {(dispatchOptions?.workspaces ?? [])
            .filter(w => w.label !== workspaceLabel)
            .map(w => (
              <button
                key={`ws-${w.ref}`}
                type="button"
                className="l3wb-icon-btn"
                title={`切换或查看工程：${w.label}`}
                onClick={onOpenL4Board}
              >
                📦
              </button>
            ))}
        </div>

        <div className="l3wb-rail-group">
          <button
            type="button"
            className="l3wb-icon-btn sm"
            onClick={() => setGoalsCollapsed(v => !v)}
            title={goalsCollapsed ? '展开目标列' : '折叠目标列'}
          >
            {goalsCollapsed ? '⇥' : '⇤'}
          </button>
          <span className="l3wb-avatar" title="个人空间 · 单管理员">A</span>
        </div>
      </aside>

      {/* 区 1 第二列：目标列表（可一键折叠） */}
      {!goalsCollapsed && (
        <aside className="l3wb-goals-col" aria-label="本项目目标列表">
          <div className="l3wb-col-head">
            <strong style={{ fontSize: 12.5, overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}>
              {workspaceLabel}
            </strong>
            <button
              type="button"
              className="l3wb-btn"
              style={{ padding: '2px 7px', fontSize: 11 }}
              onClick={openCreateGoalDecision}
              aria-haspopup="dialog"
              title="用主输入框当前文字新建目标（先打开决策窗，不发送给旧目标）"
            >
              ＋ 目标
            </button>
          </div>

          <div className="l3wb-goals-list">
            {allGoals.length === 0 ? (
              <div className="l3wb-goals-empty">
                <strong>{board ? '还没有目标' : '尚未读取目标'}</strong>
                {board && <span>写下需求，点「＋ 目标」保存。</span>}
                {board && <WorkbenchTemplates buttonClass="l3wb-btn" />}
              </div>
            ) : (
              allGoals.map(g => {
                const isAct = selectedGoal?.id === g.id;
                return (
                  <button
                    key={g.id}
                    type="button"
                    className={`l3wb-goal-card ${isAct ? 'active' : ''}`}
                    onClick={() => setSelectedGoalId(g.id)}
                  >
                    <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center', gap: 4 }}>
                      <strong style={{ fontSize: 12, overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}>
                        🎯 {g.title}
                      </strong>
                      <span className="l3wb-pill accent" style={{ padding: '0 5px', fontSize: 10 }}>
                        {g.status_label || g.status}
                      </span>
                    </div>
                    {g.objective && g.objective !== g.title && (
                      <div style={{ fontSize: 10.5, color: 'var(--ink-secondary, #9fb0c3)', overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}>
                        {g.objective}
                      </div>
                    )}
                  </button>
                );
              })
            )}
          </div>
        </aside>
      )}

      {/* 区 2：顶部面包屑 + 2 主签 + 主画布 + 最右 60px 竖向 3 工程轨 */}
      <main className="l3wb-main">
        <header className="l3wb-topbar">
          <div className="l3wb-topbar-left">
            <button type="button" className="l3wb-btn" onClick={onOpenL4Board}>
              🌐 L4 总控
            </button>
            <span style={{ color: 'var(--ink-muted, #7d8590)' }}>›</span>
            <strong
              className="l3wb-breadcrumb-title"
              title={`${workspaceLabel} / ${selectedGoal?.title || '未选择目标'}`}
            >
              {workspaceLabel} / {selectedGoal?.title || '未选择目标'}
            </strong>
            <div style={{ display: 'flex', gap: 4, marginLeft: 8 }} role="tablist">
              <button
                type="button"
                role="tab"
                aria-selected={mainTab === 'home'}
                className={`l3wb-tab ${mainTab === 'home' ? 'active' : ''}`}
                onClick={() => setMainTab('home')}
              >
                🎯 目标主页
              </button>
              <button
                type="button"
                role="tab"
                aria-selected={mainTab === 'chat'}
                className={`l3wb-tab ${mainTab === 'chat' ? 'active' : ''}`}
                onClick={() => setMainTab('chat')}
              >
                💬 会话看板
              </button>
            </div>
          </div>

          <div className="l3wb-topbar-right">
            {selectedGoal && <WorkbenchLauncher client={client} caps={caps} instance={session.instance_id}
              goalId={selectedGoal.id} goalTitle={selectedGoal.title} project={workspaceLabel} suite={selectedGoal.suite} />}
            {mainTab === 'home' && hasPlayableEntry && (
              <button
                type="button"
                className="l3wb-btn primary l3wb-play-btn"
                onClick={handleOneClickPlay}
              >
                ▶ 一键试玩 / 进入验收
              </button>
            )}
            <span className="l3wb-pill accent l3wb-roster-chip" title={`常驻顾问：${defaultAdviserLabel}`}>
              🧭 {defaultAdviserLabel}
            </span>
            {tasks.slice(0, 2).map(t => (
              <button
                key={`tb-${t.task_id}`}
                type="button"
                className={`l3wb-pill ${t.stage === 'succeeded' ? 'ok' : 'warn'} l3wb-roster-chip`}
                style={{ cursor: 'pointer' }}
                onClick={() => {
                  setDrillFileRef('');
                  setDrillBotRef('');
                  setDrillTaskId(t.task_id);
                }}
                title={`进入 ${t.profile_ref} 的 L2/L1 (C1) 透视页`}
              >
                🛠 {t.profile_ref}
              </button>
            ))}
            {tasks.length > 0 && (
              <button
                type="button"
                className="l3wb-btn primary"
                onClick={() => {
                  setDrillFileRef('');
                  setDrillBotRef('');
                  setDrillTaskId(tasks[0].task_id);
                }}
              >
                📍 L2/L1 透视 (C1)
              </button>
            )}
            <button
              type="button"
              className="l3wb-btn"
              title="刷新工作台数据"
              aria-label="刷新数据"
              onClick={() => void loadWorkspaceData()}
            >
              刷新数据
            </button>
            <div className="l3wb-more-wrap">
              <button
                type="button"
                className="l3wb-btn"
                aria-expanded={moreMenuOpen}
                aria-label="更多视图与主题"
                onClick={() => setMoreMenuOpen(v => !v)}
              >
                ⋯
              </button>
              {moreMenuOpen && (
                <div className="l3wb-more-pop" role="menu">
                  <div className="l3wb-more-row">
                    <span>外观主题</span>
                    <ThemeToggle />
                  </div>
                  <button
                    type="button"
                    className="l3wb-btn"
                    style={{ width: '100%', justifyContent: 'center' }}
                    onClick={() => {
                      setMoreMenuOpen(false);
                      onSwitchLegacyWorkbench();
                    }}
                  >
                    切换到旧版界面
                  </button>
                </div>
              )}
            </div>
          </div>
        </header>

        <div className="l3wb-body-split">
          <div className="l3wb-center">
            {mainTab === 'home' ? (
              /* 区 4：目标主页（真实数据驱动） */
              <div className="l3wb-home">
                <div className="l3wb-card-box" style={{ borderColor: 'rgba(56,139,253,0.45)', background: 'rgba(56,139,253,0.08)' }}>
                  <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center', flexWrap: 'wrap', gap: 8 }}>
                    <div>
                      <strong style={{ fontSize: 15 }}>
                        🎯 {selectedGoal?.title || `${workspaceLabel} · 未选择目标`}
                      </strong>
                      <div style={{ fontSize: 12, color: 'var(--ink-secondary, #9fb0c3)', marginTop: 3 }}>
                        {selectedGoal?.objective || '在会话看板写下需求，可保存为目标或查看执行条件。'}
                      </div>
                    </div>
                    <div style={{ display: 'flex', gap: 6 }}>
                      <button type="button" className="l3wb-btn primary" onClick={() => setMainTab('chat')}>
                        💬 进入会话看板
                      </button>
                      {tasks.length > 0 && (
                        <button type="button" className="l3wb-btn" onClick={() => setDrillTaskId(tasks[0].task_id)}>
                          📍 透视最新 L2 任务
                        </button>
                      )}
                    </div>
                  </div>
                </div>

                <section className="l3wb-card-box l3wb-5w3h-card" aria-label="5W3H 目标与验收核对卡">
                  <strong style={{ fontSize: 13 }}>🧭 5W3H 目标与验收核对卡</strong>
                  <div className="l3wb-5w3h-grid">
                    <div className="l3wb-5w3h-item">
                      <span className="l3wb-5w3h-tag">Why / What · 目标</span>
                      <div>{selectedGoal?.objective || selectedGoal?.title || '尚未填写目标描述'}</div>
                    </div>
                    <div className="l3wb-5w3h-item">
                      <span className="l3wb-5w3h-tag">What check · 验收标准</span>
                      {selectedGoal?.acceptance?.length ? (
                        <ul>
                          {selectedGoal.acceptance.map((a, i) => <li key={`acc-${i}`}>{a}</li>)}
                        </ul>
                      ) : (
                        <div className="l3wb-muted-text">未单列验收条款（按目标描述核对）</div>
                      )}
                    </div>
                    <div className="l3wb-5w3h-item">
                      <span className="l3wb-5w3h-tag">How much / 约束</span>
                      {selectedGoal?.constraints?.length ? (
                        <ul>
                          {selectedGoal.constraints.map((c, i) => <li key={`con-${i}`}>{c}</li>)}
                        </ul>
                      ) : (
                        <div className="l3wb-muted-text">无额外约束记录</div>
                      )}
                    </div>
                    <div className="l3wb-5w3h-item">
                      <span className="l3wb-5w3h-tag">How to verify · 必检项</span>
                      {selectedGoal?.required_checks?.length ? (
                        <ul>
                          {selectedGoal.required_checks.map(rc => (
                            <li key={rc.id}>{rc.label}（{rc.scope} · {rc.verifier_ref}）</li>
                          ))}
                        </ul>
                      ) : (
                        <div className="l3wb-muted-text">未登记专项 required_checks</div>
                      )}
                    </div>
                  </div>
                </section>

                <div className="l3wb-home-grid">
                  <div className="l3wb-card-box">
                    <strong>🤖 参会 Bot 阵容</strong>
                    <div style={{ display: 'flex', flexDirection: 'column', gap: 6, fontSize: 12 }}>
                      <div style={{ display: 'flex', justifyContent: 'space-between' }}>
                        <span>🧭 {currentAgent?.label || defaultAdviserLabel}</span>
                        <span className={`l3wb-pill ${canSend ? 'ok' : 'warn'}`}>{canSend ? '可对话' : '对话未就绪'}</span>
                      </div>
                      {tasks.slice(0, 3).map(t => (
                        <div key={t.task_id} style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center' }}>
                          <span>🛠 {t.profile_ref || 'L2 执行 Bot'}</span>
                          <button type="button" className="l3wb-btn" onClick={() => setDrillTaskId(t.task_id)}>
                            {t.stage} · 进 C1 →
                          </button>
                        </div>
                      ))}
                    </div>
                  </div>

                  <div className="l3wb-card-box">
                    <strong>📦 真实 L2 执行任务与产物下钻（{tasks.length}）</strong>
                    {tasks.length === 0 ? (
                      <div style={{ color: 'var(--ink-muted, #7d8590)', fontSize: 12 }}>暂无已运行的 L2 任务</div>
                    ) : (
                      tasks.slice(0, 5).map(t => (
                        <div key={t.task_id} style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center', gap: 8 }}>
                          <span style={{ overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}>
                            {t.goal}
                          </span>
                          <button type="button" className="l3wb-btn primary" onClick={() => setDrillTaskId(t.task_id)}>
                            📍 定位 C1
                          </button>
                        </div>
                      ))
                    )}
                  </div>
                </div>

                <FeedbackMetricsPanel metrics={feedbackMetrics} compact />
              </div>
            ) : (
              /* 区 3：L3 多 Bot 会议流（Orca 居中阅读宽 + Markdown + 真实 L3 压缩事实卡 + 实时思考态） */
              <>
                <div className="l3wb-stream" ref={streamRef}>
                  <div className="l3wb-stream-inner">
                    {restoredNotice && (
                      <div className="l3wb-notice" role="status">
                        <span>✓ {restoredNotice}</span>
                        <button type="button" className="l3wb-btn" style={{ padding: '1px 6px', fontSize: 10.5 }} onClick={() => setRestoredNotice('')}>
                          ✕
                        </button>
                      </div>
                    )}

                    {chatError && !visibleEntries.some(e => e.kind === 'error' && e.text === chatError) && (
                      <div className="l3wb-notice warn" role="alert">
                        <span>提示：{chatError}</span>
                        <button type="button" className="l3wb-btn" style={{ padding: '1px 6px', fontSize: 10.5 }} onClick={() => setChatError('')}>
                          ✕
                        </button>
                      </div>
                    )}

                    {expNotice && (
                      <div className="l3wb-notice" role="status">
                        <span>{expNotice}</span>
                        <button type="button" className="l3wb-btn" style={{ padding: '1px 6px', fontSize: 10.5 }} onClick={() => setExpNotice('')}>
                          ✕
                        </button>
                      </div>
                    )}

                    {/* B2: 女装客服 BSP 业务卡（当目标绑定客服套件时直接内联于 L3，无需切旧版） */}
                    {selectedGoal && selectedGoal.suite?.suite_id === PRESALES_SUIT_ID && (
                      <div className="l3wb-presales-wrap" aria-label="女装客服 BSP 业务卡">
                        <PresalesWorkflowSection
                          key={JSON.stringify([session.instance_id, workspaceId, effectiveGoalId])}
                          composerWords={closedPresales ? '' : composerText.trim()}
                          openOnEnable={presalesToOpen === effectiveGoalId}
                          onAutoOpen={() => setPresalesToOpen('')}
                          onOpenReview={() => requestAnimationFrame(() => {
                            reviewRef.current?.focus();
                            reviewRef.current?.scrollIntoView({ block: 'start' });
                          })}
                          client={client}
                          instanceId={session.instance_id}
                          capabilitiesPresales={caps?.presales}
                          canBoardApply={!closedPresales && Boolean(caps?.board?.available)}
                          goal={selectedGoal}
                          workspaceId={workspaceId}
                          configRevision={caps?.workspace?.config_revision}
                          onBoardUpdate={nextBoard => setBoard(nextBoard)}
                          onReadOnlySync={async () => {
                            await loadWorkspaceData();
                            let freshBoard = board;
                            try {
                              freshBoard = await client.getBoard();
                              setBoard(freshBoard);
                            } catch {
                              // 保留已加载 board
                            }
                            return {
                              board: freshBoard,
                              taskDetail: activeTaskDetailForGoal,
                              events: [],
                              instanceMismatch: false,
                            };
                          }}
                          onNotice={msg => setRestoredNotice(msg)}
                          onInstanceMismatch={() => setChatError('后台实例已变更，请刷新页面核对最新状态。')}
                        />
                      </div>
                    )}

                    {/* A2: 交付复核与最终签收卡（D01–D09：接受该版 / 写明原因退回，严格绑定修订与摘要） */}
                    {resultTaskId && deliveryIssue && (
                      <div role="status" className="l3wb-notice warn">{deliveryIssue}</div>
                    )}
                    {selectedGoal && !resultTaskId && (selectedGoal.deliveries?.length ?? 0) > 0 && (
                      <div ref={reviewRef} tabIndex={-1} className="l3wb-review-wrap" aria-label="L3 内联交付复核与签收">
                        <DeliveryReviewPanel
                          goal={selectedGoal}
                          taskId={selectedGoal.current_task?.task_id ?? null}
                          context={{
                            client,
                            instanceId: session.instance_id,
                            workspaceId: workspaceId || undefined,
                            projectLabel: workspaceLabel,
                            canApply: Boolean(caps?.board?.available),
                            canReadReport: true,
                            onBoardUpdate: nextBoard => setBoard(nextBoard),
                          }}
                        />
                      </div>
                    )}

                    {/* BU-W05: 议题切换条（主议题 vs 跨议题 @Bot 隔离归档） */}
                    {crossTopicArchive.length > 0 && (
                      <div
                        style={{
                          display: 'flex',
                          alignItems: 'center',
                          gap: 6,
                          flexWrap: 'wrap',
                          padding: '6px 8px',
                          borderRadius: 7,
                          border: '1px solid var(--border-subtle, #30363d)',
                          background: 'var(--bg-surface, #161b22)',
                          fontSize: 11.5,
                        }}
                        aria-label="议题隔离切换条"
                      >
                        <button
                          type="button"
                          className={`l3wb-btn ${activeTopicKey === 'main' ? 'primary' : ''}`}
                          style={{ padding: '2px 8px', fontSize: 11 }}
                          onClick={() => setActiveTopicKey('main')}
                        >
                          💬 主议题（当前）
                        </button>
                        {Array.from(new Set(crossTopicArchive.map(i => i.targetTopicKey))).map(tKey => {
                          const cnt = crossTopicArchive.filter(i => i.targetTopicKey === tKey).length;
                          const label = tKey.replace(/^bot:/, '@');
                          return (
                            <button
                              key={tKey}
                              type="button"
                              className={`l3wb-btn ${activeTopicKey === tKey ? 'primary' : ''}`}
                              style={{ padding: '2px 8px', fontSize: 11 }}
                              onClick={() => setActiveTopicKey(tKey)}
                            >
                              📌 归档议题 {label} ({cnt})
                            </button>
                          );
                        })}
                      </div>
                    )}

                    {activeTopicKey !== 'main' && (
                      <div
                        className="l3wb-cross-card"
                        style={{ borderColor: 'rgba(63,185,80,0.55)', background: 'rgba(46,160,67,0.08)' }}
                        aria-label="目标议题归档视图"
                      >
                        <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center', gap: 8 }}>
                          <strong style={{ fontSize: 12, color: '#3fb950' }}>
                            📌 目标议题归档：{activeTopicKey.replace(/^bot:/, '@')}（已与主议题上下文强隔离）
                          </strong>
                          <button type="button" className="l3wb-btn" style={{ padding: '2px 7px' }} onClick={() => setActiveTopicKey('main')}>
                            ← 回到主议题
                          </button>
                        </div>
                        {crossTopicArchive
                          .filter(i => i.targetTopicKey === activeTopicKey)
                          .map(item => (
                            <div key={item.id} className="l3wb-user-msg" style={{ maxWidth: '100%' }}>
                              <div style={{ fontSize: 10.5, color: 'var(--accent-text, #58a6ff)', marginBottom: 2 }}>
                                <strong>👤 你 → @{item.targetBot}（来自跨议题插话归档）</strong>
                              </div>
                              {item.text}
                            </div>
                          ))}
                      </div>
                    )}

                    {/* 需本人处理的权限统一走决策弹窗入口；取消只关窗并保留此待处理入口 */}
                    {activeTaskDetailForGoal && (activeTaskDetailForGoal.pending?.length ?? 0) > 0 && (
                      <div className="l3wb-perm-card" role="status" aria-label="待本人处理权限">
                        <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center', gap: 8, flexWrap: 'wrap' }}>
                          <strong style={{ color: '#ff9f1c', fontSize: 12 }}>
                            ⚠ 待你审批 · {activeTaskDetailForGoal.profile_ref} 请求工具权限（{activeTaskDetailForGoal.pending.length} 项）
                          </strong>
                          <span className="l3wb-pill warn" style={{ fontSize: 10 }}>
                            需在决策窗由本人选择
                          </span>
                        </div>
                        <div style={{ fontSize: 11.5, color: 'var(--ink-secondary, #9fb0c3)' }}>
                          当前目标：{selectedGoal?.title}（任务 {activeTaskDetailForGoal.task_id}）；请在决策窗核对原话、范围与 5W3H 后，按后端明确选项处理。
                        </div>
                        <div style={{ display: 'flex', flexDirection: 'column', gap: 6 }}>
                          {activeTaskDetailForGoal.pending.map(perm => (
                            <div key={perm.permission_ref} className="l3wb-perm-row">
                              <div style={{ minWidth: 0, flex: 1 }}>
                                <div style={{ fontSize: 12, fontWeight: 550 }}>{perm.purpose || perm.permission_ref}</div>
                                <div style={{ fontSize: 11, color: 'var(--ink-muted, #7d8590)' }}>
                                  任务：{activeTaskDetailForGoal.goal}（运行 {perm.run}）
                                </div>
                              </div>
                              <button
                                type="button"
                                className="l3wb-btn primary"
                                disabled={decisionSubmitting}
                                onClick={() => openPermissionDecision(perm)}
                              >
                                打开权限决策窗
                              </button>
                            </div>
                          ))}
                        </div>
                      </div>
                    )}

                    {/* 真实 L2 任务压缩为高信息密度事实记录卡（严格按当前目标过滤，含验收结论 + 变更文件直达 C1 Diff） */}
                    {tasks.map(t => {
                      const isSel = selectedCardTaskId === t.task_id;
                      const live = activeTaskDetailForGoal?.task_id === t.task_id ? activeTaskDetailForGoal : null;
                      const cached = taskFactsMap[t.task_id];
                      const fact = live ? taskFacts(live) : cached?.stage === t.stage && cached.revision === t.revision ? cached : undefined;
                      const isVerified = t.stage === 'succeeded' && fact?.verdict === 'verified';
                      return (
                        <div key={t.task_id} className={`l3wb-comp-card ${isSel ? 'selected' : ''}`}>
                          <button
                            type="button"
                            className="l3wb-comp-trigger"
                            onClick={() => setSelectedCardTaskId(cur => (cur === t.task_id ? '' : t.task_id))}
                          >
                            <div className="l3wb-comp-head">
                              <span style={{ display: 'flex', alignItems: 'center', gap: 6, flexWrap: 'wrap' }}>
                                <strong style={{ color: isVerified ? 'var(--success, #3fb950)' : '#ff9f1c' }}>
                                  🛠 {t.profile_ref || 'L2 执行 Bot'} · L3 压缩任务记录卡
                                </strong>
                                <span className={`l3wb-pill ${isVerified ? 'ok' : 'warn'}`} style={{ padding: '0 6px', fontSize: 10 }}>
                                  {isVerified ? '✓ 独立验收通过' : taskStageLabel(live?.stage ?? t.stage)} · {live?.attempts ?? t.attempts} 次运行
                                </span>
                                {fact?.model && (
                                  <span className="l3wb-pill" style={{ padding: '0 6px', fontSize: 10 }}>
                                    {fact.model}
                                  </span>
                                )}
                              </span>
                              <span style={{ color: 'var(--ink-muted, #7d8590)', fontSize: 11 }}>
                                {isSel ? '▾ 收起操作' : '▸ 展开定位'}
                              </span>
                            </div>
                            <div className="l3wb-comp-goal">{t.goal}</div>
                            <div className="l3wb-comp-facts">
                              {fact && fact.subtaskTotal > 0 && (
                                <span className="l3wb-fact-chip">📋 步骤 {fact.subtaskDone}/{fact.subtaskTotal}</span>
                              )}
                              {fact && fact.artifactCount > 0 && (
                                <span className="l3wb-fact-chip">📦 产物 {fact.artifactCount}</span>
                              )}
                              {fact && fact.changedFiles.length > 0 ? (
                                fact.changedFiles.map(f => (
                                  <span
                                    key={f.file_ref}
                                    role="button"
                                    tabIndex={0}
                                    className="l3wb-fact-chip file"
                                    title={`直达 ${f.rel_path} 双栏红绿 Diff`}
                                    onClick={ev => {
                                      ev.stopPropagation();
                                      setDrillBotRef('');
                                      setDrillFileRef(f.file_ref);
                                      setDrillTaskId(t.task_id);
                                    }}
                                    onKeyDown={ev => {
                                      if (ev.key === 'Enter' || ev.key === ' ') {
                                        ev.preventDefault();
                                        ev.stopPropagation();
                                        setDrillBotRef('');
                                        setDrillFileRef(f.file_ref);
                                        setDrillTaskId(t.task_id);
                                      }
                                    }}
                                  >
                                    📝 {f.rel_path}{' '}
                                    <span style={{ color: '#3fb950' }}>+{f.additions ?? 0}</span>
                                    <span style={{ color: '#f85149' }}>/-{f.deletions ?? 0}</span>
                                  </span>
                                ))
                              ) : (
                                <span className="l3wb-fact-muted">
                                  任务 {t.task_id.slice(0, 14)} · 单击展开 C1 透视与隔离验收入口
                                </span>
                              )}
                            </div>
                          </button>
                          {isSel && (
                            <div className="l3wb-comp-actions">
                              <button
                                type="button"
                                className="l3wb-btn primary"
                                onClick={() => {
                                  setDrillBotRef('');
                                  setDrillFileRef('');
                                  setDrillTaskId(t.task_id);
                                }}
                              >
                                📍 定位到 L2/L1 工作信息流 (C1) →
                              </button>
                              <button
                                type="button"
                                className="l3wb-btn"
                                onClick={() => {
                                  setDrillBotRef(dispatchOptions?.verifiers?.[0]?.ref || 'stock');
                                  setDrillFileRef('');
                                  setDrillTaskId(t.task_id);
                                }}
                              >
                                🔍 独立验收隔离视角
                              </button>
                              <button
                                type="button"
                                className="l3wb-btn"
                                onClick={() => setComposerText(`@${t.profile_ref || '开发Bot'} 请同步任务 ${t.task_id} 的最新核验细节：`)}
                              >
                                ↩ 追问此任务
                              </button>
                              {(isVerified || t.stage === 'succeeded') && typeof client.extractExperience === 'function' && (
                                <button
                                  type="button"
                                  className="l3wb-btn"
                                  disabled={expBusyId === t.task_id}
                                  onClick={() => void handleExtractExperience(t.task_id)}
                                >
                                  {expBusyId === t.task_id ? '沉淀中…' : '✨ 沉淀私有经验'}
                                </button>
                              )}
                            </div>
                          )}
                        </div>
                      );
                    })}

                    {/* 真实双向对话流（Orca 居中阅读流 + 完整 Markdown + 跨议题 @Bot 标识） */}
                    {visibleEntries.length === 0 && !goalTurns.length && tasks.length === 0 && (
                      <div style={{ textAlign: 'center', padding: '20px 12px', color: 'var(--ink-muted, #7d8590)' }}>
                        在下方写一次需求。{canSend && '点发送与顾问对话。'}点「＋ 目标」保存目标。
                        {canOpenDispatch && '要执行任务，点「交棒 L2 执行」核对配置和费用。'}
                      </div>
                    )}

                    {goalTurns.length > 0 && (topicGroups.length > 1 ? (
                      topicGroups.map(group => {
                        const isCollapsed = collapsedTopics[group.key] ?? (group.key !== currentTopicTitle);
                        return (
                          <section key={`tg-${group.key}`} className="l3wb-topic-group" aria-label={`议题 ${group.key}`}>
                            <button
                              type="button"
                              className="l3wb-topic-toggle"
                              aria-expanded={!isCollapsed}
                              onClick={() => setCollapsedTopics(prev => ({ ...prev, [group.key]: !isCollapsed }))}
                            >
                              <span>{isCollapsed ? '▸' : '▾'} 💬 {group.key}</span>
                              <span className="l3wb-pill" style={{ padding: '0 6px', fontSize: 10.5 }}>{group.turns.length} 轮</span>
                            </button>
                            {!isCollapsed && (
                              <div className="l3wb-topic-body">
                                {group.turns.map(turn => renderGoalTurnItem(turn))}
                              </div>
                            )}
                          </section>
                        );
                      })
                    ) : (
                      goalTurns.map(turn => renderGoalTurnItem(turn))
                    ))}

                    {goalTurns.length === 0 && visibleEntries.map((entry, idx) => {
                      const key = `${goalContextKey}:${chatSnap?.conversationRef}:${entry.seq}`;
                      if (entry.kind === 'user') {
                        const mention = extractMentionTarget(entry.text);
                        if (mention) {
                          return (
                            <div key={key} className="l3wb-cross-card">
                              <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center', gap: 6, flexWrap: 'wrap' }}>
                                <span style={{ fontSize: 11, color: '#ff9f1c', fontWeight: 700 }}>
                                  ↪ 显式 @点将 / 跨议题插话（目标对象：@{mention} · 上下文按议题强隔离）
                                </span>
                                <button
                                  type="button"
                                  className="l3wb-btn"
                                  style={{ padding: '1px 7px', fontSize: 10.5 }}
                                  onClick={() => setActiveTopicKey(`bot:${mention}`)}
                                >
                                  查看 @{mention} 议题归档 →
                                </button>
                              </div>
                              <TimedMessage className="l3wb-user-msg" style={{ maxWidth: '100%' }} at={entry.created_at}
                                headingClass="l3wb-msg-meta" sender={`👤 你 → @${mention}`}>
                                {entry.text}
                              </TimedMessage>
                            </div>
                          );
                        }
                        return (
                          <TimedMessage key={key} className="l3wb-user-msg" at={entry.created_at}
                            headingClass="l3wb-msg-meta" sender="👤 你">
                            {entry.text}
                          </TimedMessage>
                        );
                      }
                      if (entry.kind !== 'assistant' || idx > failedTurnStart) {
                        const error = entry.kind === 'error';
                        const label = error ? '回复失败' : entry.kind === 'assistant' ? '回复未完成' : '状态';
                        return (
                          <TimedMessage key={key} at={entry.created_at} sender={label}
                            className={error ? 'l3wb-notice warn' : 'l3wb-status-line'} role={error ? 'status' : undefined}>
                            <span>{entry.text}</span>
                          </TimedMessage>
                        );
                      }
                      return (
                        <TimedMessage key={key} at={entry.created_at} className="l3wb-bot-msg" headingClass="l3wb-bot-head"
                          sender={<strong style={{ color: 'var(--accent-text, #58a6ff)' }}>🧭 {defaultAdviserLabel}</strong>}
                          badge={<span className="l3wb-bot-role">常驻顾问</span>}>
                          <div className="l3wb-bot-body">
                            <ModelResponse
                              text={entry.text}
                              streaming={isInFlight && idx === visibleEntries.length - 1}
                            />
                          </div>
                        </TimedMessage>
                      );
                    })}

                    {!isInFlight && (chatSnap?.stage === 'interrupted' || chatSnap?.stage === 'failed') && (() => {
                      const lastUser = [...visibleEntries].reverse().find(e => e.kind === 'user');
                      return (
                        <div className="l3wb-notice warn" role="status">
                          <span>{chatSnap.stage === 'failed'
                            ? '请核对原话后决定是否重发。'
                            : '上次后台重启或断连已中断该轮回复。请先核对原请求。'}</span>
                          {lastUser && (
                            <button
                              type="button"
                              className="l3wb-btn primary"
                              style={{ padding: '2px 8px', fontSize: 11 }}
                              disabled={Boolean(composerText || composerAttachments.length)}
                              onClick={() => setComposerText(lastUser.text)}
                            >
                              ↻ 填入上一句重发
                            </button>
                          )}
                        </div>
                      );
                    })()}

                    {isInFlight && (() => {
                      const hasRealActivity = chatActivity !== null;
                      const elapsedSec = hasRealActivity
                        ? Math.max(0, Math.round((chatActivity?.elapsed_ms ?? 0) / 1000))
                        : liveTickSec;
                      const isThinking = chatActivity?.phase === 'thinking';
                      const isReceiving = chatActivity?.phase === 'receiving_model';
                      const thinkingBytes = chatActivity?.thinking_bytes ?? 0;
                      const responseBytes = chatActivity?.response_bytes ?? 0;
                      return (
                        <div className={`l3wb-thinking-card ${isThinking ? 'thinking' : ''}`} role="status" aria-live="polite">
                          <div className="l3wb-thinking-head">
                            <span className="l3wb-thinking-title">
                              <span className="l3wb-pulse-dot" aria-hidden="true" />
                              <strong>
                                {isThinking
                                  ? `🧠 ${chatActivity?.agent_name || defaultAdviserLabel} 正在深度思考中`
                                  : isReceiving
                                    ? `✍️ ${chatActivity?.agent_name || defaultAdviserLabel} 正在生成正文`
                                    : chatActivity?.phase === 'waiting_model'
                                      ? `⏳ ${chatActivity?.agent_name || defaultAdviserLabel} 正在准备响应`
                                      : `🔗 正在连接 ${chatActivity?.agent_name || defaultAdviserLabel}`}
                              </strong>
                            </span>
                            {chatSnap?.conversationRef && chatSnap?.lastCommandId && (
                              <button
                                type="button"
                                className="l3wb-btn"
                                style={{ padding: '2px 8px', fontSize: 11 }}
                                disabled={cancellingChat}
                                onClick={() => void handleCancelChatTurn()}
                              >
                                {cancellingChat ? '中断中…' : '⏹ 中断本轮'}
                              </button>
                            )}
                          </div>
                          <div className="l3wb-thinking-meta">
                            <span>已用时 {elapsedSec} 秒</span>
                            {thinkingBytes > 0 && (
                              <span className="l3wb-pill accent" style={{ padding: '0 6px', fontSize: 10.5 }}>
                                思考流 {formatByteCount(thinkingBytes)}
                              </span>
                            )}
                            {responseBytes > 0 && (
                              <span className="l3wb-pill ok" style={{ padding: '0 6px', fontSize: 10.5 }}>
                                已收正文 {formatByteCount(responseBytes)}
                              </span>
                            )}
                            <span>状态：{chatSnap?.stage || 'starting'}</span>
                            {chatLastSyncAt > 0 && (
                              <span>同步：{new Date(chatLastSyncAt).toLocaleTimeString()}</span>
                            )}
                          </div>
                        </div>
                      );
                    })()}
                  </div>
                </div>

                {/* 底部居中容器：可折叠动态上下文抽屉 + 输入盒 */}
                <div className="l3wb-composer-wrap">
                  {taskListError && <div className="l3wb-notice warn" role="alert">读取任务列表失败。{taskListError}</div>}
                  {closedPresales && <div className="l3wb-notice" id={availabilityId}>此咨询已完成，仅供核对。新咨询请写下原话，再点「＋ 目标」。</div>}
                  {!canSend && !closedPresales && (
                    <div className="l3wb-notice warn" role="status" id={availabilityId}>
                      {capabilitiesFailed ? '未能核对当前工程和顾问配置，请点「刷新数据」重试。' : caps ? (
                        <div>
                          对话未就绪。{chatReason}。配置后点「刷新数据」。
                          {chatDetails.length > 0 && <details>
                            <summary>配置说明</summary>
                            {chatDetails.join('。')}。
                          </details>}
                        </div>
                      ) : '正在核对工程和顾问配置。'}
                    </div>
                  )}
                  {draft.storageUnavailable && <div className="l3wb-notice warn" role="status">浏览器暂存不可用，刷新前请另存草稿。</div>}
                  {draft.missingAttachments && <div className="l3wb-notice warn" role="status">刷新后仅保留文字，请重新添加附件。</div>}
                  {composerHint && (
                    <div className="l3wb-notice" role="status">{composerHint}</div>
                  )}
                  {/* BU-W09: 动态上下文来源解释与前端剔除/撤权纠偏抽屉（默认折叠，点击输入栏小胶囊展开） */}
                  {contextPanelOpen && (
                    <div className="l3wb-ctx-drawer" aria-label="动态上下文来源与纠偏">
                      <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center', gap: 8 }}>
                        <strong style={{ fontSize: 11.5, color: 'var(--ink-secondary, #9fb0c3)' }}>
                          🧠 动态上下文来源与撤权纠偏
                        </strong>
                        <button
                          type="button"
                          className="l3wb-btn"
                          style={{ padding: '1px 6px', fontSize: 10.5 }}
                          onClick={() => setContextPanelOpen(false)}
                        >
                          收起
                        </button>
                      </div>
                      <div style={{ display: 'flex', flexWrap: 'wrap', gap: 5, alignItems: 'center' }}>
                        {availableContextSources
                          .filter(s => !excludedContextRefs.includes(s.ref))
                          .map(s => (
                            <span key={s.ref} className="l3wb-pill ok" style={{ fontSize: 10.5, gap: 4 }}>
                              ✓ {s.label}
                              {s.removable && (
                                <button
                                  type="button"
                                  aria-label={`剔除上下文 ${s.label}`}
                                  onClick={() => toggleExcludeContext(s.ref)}
                                  style={{
                                    border: 'none',
                                    background: 'transparent',
                                    color: 'inherit',
                                    cursor: 'pointer',
                                    padding: '0 2px',
                                    fontWeight: 700,
                                  }}
                                  title="剔除/撤权该上下文来源，下一轮不再引用"
                                >
                                  ✕
                                </button>
                              )}
                            </span>
                          ))}
                        {excludedContextRefs.map(ref => {
                          const meta = availableContextSources.find(s => s.ref === ref);
                          return (
                            <span key={`ex-${ref}`} className="l3wb-pill warn" style={{ fontSize: 10.5, gap: 4 }}>
                              ⛔ 已剔除：{meta?.label || ref}（下轮禁引用）
                              <button
                                type="button"
                                aria-label={`恢复上下文 ${meta?.label || ref}`}
                                onClick={() => toggleExcludeContext(ref)}
                                style={{
                                  border: 'none',
                                  background: 'transparent',
                                  color: 'inherit',
                                  cursor: 'pointer',
                                  padding: '0 2px',
                                  fontWeight: 700,
                                }}
                              >
                                ↺
                              </button>
                            </span>
                          );
                        })}
                        {crossTopicArchive.length > 0 && (
                          <span className="l3wb-pill" style={{ fontSize: 10.5 }}>
                            🔒 跨议题 @Bot 引文已隔离（不混入主议题）
                          </span>
                        )}
                      </div>
                      {experiences.length > 0 && (
                        <div className="l3wb-exp-list" aria-label="私有经验库与复用授权">
                          <div style={{ fontSize: 11, fontWeight: 650, color: 'var(--ink-secondary, #9fb0c3)' }}>
                            ✨ 本工程私有经验（默认不自动注入、严禁对外分享）
                          </div>
                          {experiences.map(item => (
                            <div key={item.id} className="l3wb-exp-row">
                              <div style={{ minWidth: 0, flex: 1 }}>
                                <div style={{ display: 'flex', alignItems: 'center', gap: 6, flexWrap: 'wrap' }}>
                                  <strong style={{ fontSize: 11.5 }}>{item.title}</strong>
                                  <span className={`l3wb-pill ${item.active_for_goal ? 'ok' : 'warn'}`} style={{ padding: '0 5px', fontSize: 9.5 }}>
                                    {item.active_for_goal ? '✓ 本目标已授权复用' : item.status === 'revoked' ? '⛔ 已撤权' : '私有候选（未授权）'}
                                  </span>
                                  <span className="l3wb-pill" style={{ padding: '0 5px', fontSize: 9.5 }}>私有 · 不共享</span>
                                </div>
                                <div style={{ fontSize: 10.5, color: 'var(--ink-muted, #7d8590)', overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}>
                                  {item.summary}
                                </div>
                              </div>
                              <button
                                type="button"
                                className={`l3wb-btn ${item.active_for_goal ? '' : 'primary'}`}
                                style={{ padding: '2px 8px', fontSize: 10.5 }}
                                disabled={expBusyId === item.id}
                                onClick={() => void handleToggleExperienceAuth(item)}
                              >
                                {expBusyId === item.id ? '处理中…' : item.active_for_goal ? '⛔ 撤权' : '✓ 授权复用'}
                              </button>
                            </div>
                          ))}
                        </div>
                      )}
                    </div>
                  )}

                  {(pinnedContextRefs.length > 0 || excludedContextRefs.length > 0) && (
                    <div className="l3wb-ctx-chipbar" aria-label="下一轮上下文固定与剔除">
                      <span style={{ fontSize: 11, color: 'var(--ink-secondary, #9fb0c3)' }}>下轮生效：</span>
                      {pinnedContextRefs.map(ref => (
                        <span key={`pinchip-${ref}`} className="l3wb-pill accent" style={{ fontSize: 10.5, gap: 4 }}>
                          📌 {ref}
                          <button type="button" aria-label={`取消固定 ${ref}`} onClick={() => togglePinContext(ref)} className="l3wb-chip-x">✕</button>
                        </span>
                      ))}
                      {excludedContextRefs.map(ref => (
                        <span key={`exchip-${ref}`} className="l3wb-pill warn" style={{ fontSize: 10.5, gap: 4 }}>
                          ⛔ {ref}
                          <button type="button" aria-label={`取消剔除 ${ref}`} onClick={() => toggleExcludeContext(ref)} className="l3wb-chip-x">✕</button>
                        </span>
                      ))}
                    </div>
                  )}

                  {/* 底部增强输入盒 */}
                  <div className="l3wb-composer">
                    {composerAttachments.length > 0 && (
                      <div className="l3wb-att-list" aria-label="待发送附件">
                        {composerAttachments.map(a => (
                          <span key={a.id} className="l3wb-att-chip" title={`${a.name} · ${formatByteCount(a.size)}`}>
                            {a.kind === 'image' && a.previewUrl ? (
                              <img src={a.previewUrl} alt={a.name} className="l3wb-att-thumb" />
                            ) : (
                              <span>📄</span>
                            )}
                            <span className="l3wb-att-name">{a.name}</span>
                            <span style={{ color: 'var(--ink-muted, #7d8590)', fontSize: 10 }}>{formatByteCount(a.size)}</span>
                            <button
                              type="button"
                              className="l3wb-chip-x"
                              aria-label={`移除附件 ${a.name}`}
                              onClick={() => updateDraft(prev => ({ ...prev, attachments: prev.attachments.filter(x => x.id !== a.id) }))}
                            >
                              ✕
                            </button>
                          </span>
                        ))}
                      </div>
                    )}
                    <textarea
                      ref={composerInputRef}
                      className="l3wb-textarea"
                      aria-label="主输入框"
                      aria-describedby={canSend ? undefined : availabilityId}
                      readOnly={!workspaceId}
                      value={composerText}
                      onChange={e => {
                        setComposerText(e.target.value);
                        if (composerHint) setComposerHint('');
                      }}
                      onKeyDown={e => {
                        if (e.key === 'Enter' && !e.shiftKey) {
                          if (e.nativeEvent.isComposing || e.keyCode === 229) return;
                          e.preventDefault();
                          void handleSend();
                        }
                      }}
                      placeholder={canSend ? `直接发话给 ${currentAgent?.label || defaultAdviserLabel}，或输入 @Bot…` : '写下需求，可先保存为目标…'}
                    />
                    <div className="l3wb-composer-foot">
                      <div style={{ display: 'flex', flexWrap: 'wrap', gap: 5, alignItems: 'center' }}>
                        <select
                          disabled={adviser.blocked}
                          className="l3wb-model-select"
                          aria-label="选择 Agent 模型"
                          title="切换本条消息使用的顾问模型 / Agent"
                          value={effectiveAgentRef}
                          onChange={e => setSelectedAgentRef(e.target.value)}
                        >
                          {(caps?.chat?.agents?.length
                            ? caps.chat.agents
                            : [{ ref: effectiveAgentRef, label: defaultAdviserLabel }]
                          ).map(a => (
                            <option key={a.ref} value={a.ref}>{a.label || a.ref}</option>
                          ))}
                        </select>
                        <input
                          ref={fileInputRef}
                          type="file"
                          accept="image/*,.md,.txt,.json,.js,.ts,.go,.py"
                          style={{ display: 'none' }}
                          aria-label="选择附件或截图文件"
                          onChange={e => {
                            void handleFilesSelected(e.target.files);
                            e.target.value = '';
                          }}
                        />
                        <button
                          type="button"
                          className="l3wb-btn"
                          style={{ padding: '2px 8px', fontSize: 11 }}
                          disabled={!workspaceId}
                          onClick={() => fileInputRef.current?.click()}
                          title="附加截图或 32KB 以内小文本文件"
                        >
                          📎 附件/截图
                        </button>
                        <button
                          type="button"
                          className={`l3wb-btn ${contextPanelOpen || excludedContextRefs.length > 0 || experiences.some(e => e.active_for_goal) ? 'accent-soft' : ''}`}
                          style={{ padding: '2px 8px', fontSize: 11 }}
                          aria-expanded={contextPanelOpen}
                          onClick={() => setContextPanelOpen(v => !v)}
                          title="展开动态上下文来源解释、私有经验授权与剔除/撤权纠偏"
                        >
                          🧠 上下文 {availableContextSources.filter(s => !excludedContextRefs.includes(s.ref)).length + experiences.filter(e => e.active_for_goal).length} 项
                          {excludedContextRefs.length > 0 ? ` · 已剔除 ${excludedContextRefs.length}` : ''}
                        </button>
                        {selectedGoal && <ProfessionManager client={client} caps={caps} instance={session.instance_id}
                          goalId={selectedGoal.id} goalTitle={selectedGoal.title} project={workspaceLabel} />}
                        <button
                          type="button"
                          className="l3wb-btn"
                          style={{ padding: '2px 7px', fontSize: 11 }}
                          onClick={() => setComposerText(composerText ? `${composerText} @mcode ` : '@mcode ')}
                        >
                          @Bot
                        </button>
                        {canOpenDispatch && (
                          <button
                            type="button"
                            className={`l3wb-btn ${pendingDecision?.kind === 'dispatch_l2' ? 'primary' : ''}`}
                            style={{ padding: '2px 8px', fontSize: 11 }}
                            onClick={() => void openDispatchDecision()}
                            aria-haspopup="dialog"
                            title="本次主输入文字或当前目标最近用户原话发起本轮 L2 执行（先打开决策窗）"
                          >
                            🚀 交棒 L2 执行
                          </button>
                        )}
                        {caps?.board?.available && selectedGoal?.suite?.suite_id !== PRESALES_SUIT_ID && (
                          <button
                            type="button"
                            className="l3wb-btn"
                            style={{ padding: '2px 8px', fontSize: 11 }}
                            disabled={enablingPresales}
                            onClick={() => void handleEnablePresalesSuite()}
                            title="为当前目标启用女装客服 BSP 业务套件（支持预算改口与单店核价）"
                          >
                            {enablingPresales ? '启用中…' : '👗 客服套件'}
                          </button>
                        )}
                      </div>
                      <button
                        type="button"
                        className="l3wb-btn primary"
                        disabled={!canSend || sending || (!composerText.trim() && composerAttachments.length === 0)}
                        onClick={() => void handleSend()}
                      >
                        {sending ? '发送中…' : '发送 ↵'}
                      </button>
                    </div>
                  </div>
                </div>
              </>
            )}
          </div>

          {/* 区 2 最右并排工程抽屉 */}
          {rightRail !== '' && (
            <aside className="l3wb-right-panel" aria-label="右侧工程并排对照">
              <div className="l3wb-col-head">
                <strong style={{ fontSize: 12 }}>
                  {rightRail === 'files' ? '📁 工程文件与变更' : rightRail === 'branches' ? '🌿 分支与运行副本' : '⚙ 项目管理（BSP / MCP）'}
                </strong>
                <button type="button" className="l3wb-btn" style={{ padding: '2px 6px' }} onClick={() => setRightRail('')}>
                  ✕
                </button>
              </div>
              <div className="l3wb-right-body">
                {rightRail === 'files' && (
                  <>
                    <div style={{ color: 'var(--ink-secondary, #9fb0c3)', fontWeight: 600 }}>当前工程：{workspaceLabel}</div>
                    {(dispatchOptions?.workspaces ?? []).some(w => (w.read_only?.length ?? 0) > 0) && (
                      <div className="l3wb-card-box" style={{ padding: 8 }}>
                        <strong style={{ fontSize: 11 }}>📚 已授权只读参考目录</strong>
                        {(dispatchOptions?.workspaces ?? []).flatMap(w => w.read_only ?? []).map(ro => (
                          <div key={`ro-${ro.ref}`} style={{ fontSize: 11, display: 'flex', justifyContent: 'space-between', alignItems: 'center' }}>
                            <span>📄 {ro.label || ro.ref}</span>
                            <span className="l3wb-pill" style={{ padding: '0 5px', fontSize: 9.5 }}>只读</span>
                          </div>
                        ))}
                      </div>
                    )}
                    <div className="l3wb-card-box" style={{ padding: 8 }}>
                      <strong style={{ fontSize: 11 }}>📝 冻结候选文件树</strong>
                      {rightFilesLoading ? (
                        <div style={{ fontSize: 11, color: 'var(--ink-muted, #7d8590)' }}>正在加载冻结文件列表…</div>
                      ) : currentGoalOwnedTaskIds.has(rightFiles.taskId) && rightFiles.files.length > 0 ? (
                        rightFiles.files.map(f => (
                          <button
                            key={f.file_ref}
                            type="button"
                            className="l3wb-goal-card"
                            style={{ padding: '6px 8px' }}
                            onClick={() => {
                              setDrillBotRef('');
                              setDrillFileRef(f.changed ? f.file_ref : '');
                              setDrillTaskId(rightFiles.taskId);
                            }}
                          >
                            <div style={{ display: 'flex', justifyContent: 'space-between', fontSize: 11.5 }}>
                              <strong>{f.changed ? '📝 ' : '📄 '}{f.rel_path}</strong>
                              {f.changed && (
                                <span style={{ color: '#3fb950', fontSize: 10.5 }}>
                                  +{f.additions ?? 0}/-{f.deletions ?? 0}
                                </span>
                              )}
                            </div>
                          </button>
                        ))
                      ) : tasks.length === 0 ? (
                        <div style={{ fontSize: 11, color: 'var(--ink-muted, #7d8590)' }}>暂无冻结变更文件；运行任务后可直达 C1 看只读 Diff。</div>
                      ) : (
                        tasks.map(t => (
                          <button key={t.task_id} type="button" className="l3wb-goal-card" onClick={() => setDrillTaskId(t.task_id)}>
                            <strong style={{ fontSize: 11.5 }}>📝 {t.goal.slice(0, 26)}</strong>
                            <span style={{ fontSize: 10.5, color: 'var(--accent-text, #58a6ff)' }}>点击打开 C1 查看变更文件与 Diff →</span>
                          </button>
                        ))
                      )}
                    </div>
                  </>
                )}
                {rightRail === 'branches' && (
                  <>
                    <div style={{ color: 'var(--ink-secondary, #9fb0c3)' }}>隔离运行与冻结候选记录</div>
                    {tasks.length === 0 ? (
                      <div style={{ color: 'var(--ink-muted, #7d8590)' }}>暂无冻结运行分支。</div>
                    ) : (
                      tasks.map(t => (
                        <div key={t.task_id} className="l3wb-goal-card">
                          <strong style={{ fontSize: 11.5 }}>🌿 {t.task_id}</strong>
                          <span style={{ fontSize: 10.5, color: 'var(--ink-secondary, #9fb0c3)' }}>
                            状态：{t.stage} · 尝试 {t.attempts} 次
                          </span>
                        </div>
                      ))
                    )}
                  </>
                )}
                {rightRail === 'mgmt' && (
                  <>
                    <div className="l3wb-card-box" style={{ padding: 9 }} aria-label="用量与预算">
                      <strong style={{ fontSize: 11.5 }}>💰 用量与预算</strong>
                      {usageBudget?.settings ? (
                        <div style={{ fontSize: 11, display: 'flex', flexDirection: 'column', gap: 3 }}>
                          <div style={{ display: 'flex', justifyContent: 'space-between' }}>
                            <span>参考预算：{usageBudget.settings.enabled ? '已启用' : '未启用'}</span>
                            {usageBudget.settings.limit ? (
                              <span className="l3wb-pill accent" style={{ padding: '0 5px', fontSize: 9.5 }}>
                                限额 {usageBudget.settings.limit} {usageBudget.settings.currency || ''}
                              </span>
                            ) : null}
                          </div>
                          {usageBudget.settings.model && (
                            <span style={{ color: 'var(--ink-muted, #7d8590)', fontSize: 10.5 }}>计价模型：{usageBudget.settings.model}</span>
                          )}
                        </div>
                      ) : null}
                      {usageBudget?.taskBudget?.usage?.by_currency?.length ? (
                        usageBudget.taskBudget.usage.by_currency.map((c, i) => (
                          <div key={`uc-${i}`} style={{ fontSize: 11 }}>
                            已知费用：{c.known_micros !== undefined ? `${(c.known_micros / 1e6).toFixed(4)} ${c.currency || ''}` : '待核算'}（{c.known_attempts}/{c.attempts} 次）
                            {c.input_tokens !== undefined && <span> · 入 {c.input_tokens} tok</span>}
                            {c.output_tokens !== undefined && <span> · 出 {c.output_tokens} tok</span>}
                          </div>
                        ))
                      ) : null}
                      {usageBudget?.taskBudget?.goal_usage ? (
                        <div style={{ fontSize: 11 }}>目标累计：{usageBudget.taskBudget.goal_usage.runs} 次运行 · {usageBudget.taskBudget.goal_usage.task_count} 个任务</div>
                      ) : null}
                      {usageBudget?.billing ? (
                        <div style={{ fontSize: 11 }}>
                          套件结算（{usageBudget.billing.status}）：{usageBudget.billing.net_minor} {usageBudget.billing.currency}
                        </div>
                      ) : null}
                      {!usageBudget?.settings && !usageBudget?.taskBudget?.usage && !usageBudget?.billing && (
                        <div style={{ fontSize: 11, color: 'var(--ink-muted, #7d8590)' }}>
                          预算/计费接口暂未返回数据（当前工作区 {tasks.length} 个 L2 任务{tasks.some(t => t.stage === 'succeeded') ? `，已完成 ${tasks.filter(t => t.stage === 'succeeded').length} 个` : ''}）。
                        </div>
                      )}
                    </div>
                    <div className="l3wb-card-box" style={{ padding: 9 }}>
                      <strong style={{ fontSize: 11.5 }}>🔌 MCP 活跃 Agent 与服务</strong>
                      {managersMCP?.mcp?.agents?.length ? (
                        managersMCP.mcp.agents.map(ag => (
                          <div key={ag.id} style={{ fontSize: 11, display: 'flex', justifyContent: 'space-between' }}>
                            <span>{ag.name} ({ag.layer})</span>
                            <span className="l3wb-pill ok" style={{ padding: '0 5px', fontSize: 9.5 }}>{ag.mcp_state}</span>
                          </div>
                        ))
                      ) : (
                        <div style={{ fontSize: 11, color: 'var(--ink-muted, #7d8590)' }}>
                          已连接 {managersMCP?.mcp?.services?.length ?? 0} 个 MCP 服务
                        </div>
                      )}
                    </div>
                    <div className="l3wb-card-box" style={{ padding: 9 }}>
                      <strong style={{ fontSize: 11.5 }}>🧩 BSP 业务套件</strong>
                      {managersBSP?.bsp?.presets?.length ? (
                        managersBSP.bsp.presets.map((su, i) => (
                          <div key={su.suite_id || i} style={{ fontSize: 11, display: 'flex', justifyContent: 'space-between' }}>
                            <span>{su.name || su.suite_id}</span>
                            <span className="l3wb-pill accent" style={{ padding: '0 5px', fontSize: 9.5 }}>{su.verification || '预置'}</span>
                          </div>
                        ))
                      ) : (
                        <div style={{ fontSize: 11, color: 'var(--ink-muted, #7d8590)' }}>
                          目录状态：{managersBSP?.bsp?.catalog_status ?? '待查'} · 绑定 {managersBSP?.bsp?.bindings?.length ?? 0} 项
                        </div>
                      )}
                    </div>
                  </>
                )}
              </div>
            </aside>
          )}

          {/* 区 2：最右 60px 竖向 3 工程轨 */}
          <aside className="l3wb-right-rail" aria-label="工程视角竖轨">
            <button
              type="button"
              className={`l3wb-rail-tab ${rightRail === 'files' ? 'active' : ''}`}
              onClick={() => setRightRail(r => (r === 'files' ? '' : 'files'))}
            >
              <span>📁</span>
              <span>文件</span>
            </button>
            <button
              type="button"
              className={`l3wb-rail-tab ${rightRail === 'branches' ? 'active' : ''}`}
              onClick={() => setRightRail(r => (r === 'branches' ? '' : 'branches'))}
            >
              <span>🌿</span>
              <span>分支</span>
            </button>
            <button
              type="button"
              className={`l3wb-rail-tab ${rightRail === 'mgmt' ? 'active' : ''}`}
              onClick={() => setRightRail(r => (r === 'mgmt' ? '' : 'mgmt'))}
            >
              <span>⚙</span>
              <span>管理</span>
            </button>
          </aside>
        </div>
      </main>

      <PendingDecisionDialog
        decision={pendingDecision}
        validation={decisionValidation}
        liveGoal={decisionLiveGoal}
        dispatchOptions={dispatchOptions}
        dispatchOptionsLoading={dispatchLoading}
        dispatchOptionsError={dispatchOptionsError}
        suites={executableSuites}
        costCapText={decisionCostCapText}
        costEstimateText={decisionCostEstimateText}
        authModeText={decisionAuthModeText}
        permissionValidation={permissionLiveValidation}
        submitting={decisionSubmitting}
        errorMessage={decisionError}
        onClose={closePendingDecision}
        onConfirm={(selection) => void handleConfirmDecision(selection)}
      />
    </div>
  );
}
