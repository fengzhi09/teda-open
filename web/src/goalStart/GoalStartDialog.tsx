import { ModelResponse } from '../modelResponse/ModelResponse';
import { ResourceText, ResourceLinksDisabled } from '../resources/ResourceProvider';
import { type RefObject, useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { CHAT_AGENT_REF_L3_MODEL } from '../api/chatL3';
import type {
  BoardGoal,
  BoardRequiredCheck,
  BoardTopic,
  GoalsPlanResumeOut,
  WebManagedAssertion,
  WebManagedPreflightOut,
  WebManagedPrepareOut,
  WebSessionOut,
} from '../api/types';
import { TedaWebClient, nextCommandId } from '../api/client';
import type { PresalesOpening } from '../api/presalesOpening';
import { RequiredChecksField } from '../components/RequiredChecksField';
import { NativeDialog } from '../components/NativeDialog';
import { formatGoalAssertion } from './assertionDisplay';
import {
  buildGoalStartPayloadAssertions,
  buildGoalStartSignature,
  clearClientUncertainGoalStarts,
  clearPendingUncertainGoalStart,
  deriveUniqueExecutionPrefill,
  evaluateGoalStartSubmittable,
  findSelectedCombination,
  formatGoalStartExecutionPrefillNotice,
  getExecutionCombinations,
  getGoalStartSourceKey,
  getPendingUncertainGoalStart,
  isCodingSuite,
  isCustomerServiceSuite,
  isUncertainStartError,
  parseGoalStartDeadlineSeconds,
  savePendingUncertainGoalStart,
  validateGoalStartBinding,
} from './binding';
import type {
  GoalStartBinding,
  GoalStartOwnershipMode,
  GoalStartSource,
  GoalsPreviewDetailedOut,
  GoalsStartArgs,
  GoalsStartOut,
  PendingUncertainGoalStart,
} from './types';
import {
  buildPresalesDemandArgs,
  describeMissing,
  EMPTY_PRESALES_DEMAND_FORM,
  inspectPresalesWorkflowMaterials,
  sanitizePresalesUserText,
  type PresalesDemandFormState,
} from '../presalesWorkflow';
import { PresalesLanguageInput } from '../presalesWorkflow/PresalesLanguageInput';
import { PresalesDemandForm } from '../presalesWorkflow/PresalesDemandForm';
import { canKeepPresalesOpening } from '../presalesWorkflow/presalesWorkflowUtils';
import {
  ResourceSuggestionsSection,
  resolvePreviewResources,
} from './ResourceSuggestionsSection';
import { getTaskBudget } from '../taskBudget/taskBudgetApi';
import { GapList, PolicyRows, ReferenceOnlyNote } from '../taskBudget/TaskBudgetSummary';
import type { TaskBudgetGetOut } from '../taskBudget/types';
import { GoalPlanning } from './GoalPlanning';
import './goalStart.css';

// 精确 ID 来自 internal/selection/builtin.go 的 DefaultTaxonomy。
const INSTRUCTION_INTENTS = [
  { id: 'develop', label: '研发' },
  { id: 'modify_code', label: '代码改动' },
  { id: 'consult', label: '客服接待' },
  { id: 'recommend', label: '推荐' },
  { id: 'pick_style', label: '选款' },
  { id: 'aftersales_exchange', label: '售后换码' },
  { id: 'lookup', label: '检索' },
  { id: 'search_files', label: '文件搜索' },
] as const;

export interface GoalStartDialogProps {
  open: boolean;
  source: GoalStartSource | null;
  client: TedaWebClient;
  backendInstanceId: string;
  liveWorkspaceId: string;
  liveConfigRevision?: string;
  liveScopeKey: string;
  liveOfferId: string | null;
  liveGoal: BoardGoal | null;
  topics: BoardTopic[];
  maxDeadlineSeconds?: number;
  planning?: {
    agent?: { ref: string; label: string };
    onBoardChanged: () => Promise<unknown>;
    onOpenQuestion: (goal: BoardGoal) => void;
    onSelectSuite: (suiteId: string, revision: string, reason: string) => Promise<void>;
    selectingSuite: boolean;
    canPreviewBudget?: boolean;
  };
  onClose: () => void;
  onStarted: (out: GoalsStartOut, opening?: PresalesOpening) => void;
  presalesAuthorizationLost?: boolean;
  onInstanceMismatch?: (observedInstanceId: string) => void;
  /** 受管准备后切换执行服务实例时更新上层会话；保留任务确认窗口，也不丢弃草稿。 */
  onSessionTransition?: (next: WebSessionOut) => void;
  fallbackFocusRef?: RefObject<HTMLElement | null>;
}

function buildDraftFromSource(source: GoalStartSource, liveGoal: BoardGoal | null) {
  if (source.kind === 'offer') {
    return source.offer.draft;
  }
  if (source.kind === 'scratch') {
    return source.draft ?? {
      title: '客服售前草稿',
      objective: '按顾客条件从当前授权单店资料生成带来源与限制、需人工复核的客服回复草稿',
    };
  }
  const effectiveGoal = liveGoal && liveGoal.id === source.goal.id ? liveGoal : source.goal;
  return {
    title: effectiveGoal.title,
    objective: effectiveGoal.objective || effectiveGoal.title,
    constraints: effectiveGoal.constraints,
    acceptance: effectiveGoal.acceptance,
    required_checks: effectiveGoal.required_checks,
  };
}

function isSavedUncertainCompatible(
  saved: PendingUncertainGoalStart,
  resolvedInstanceId: string,
  resolvedWorkspaceId: string,
  resolvedConfigRevision: string,
  resolvedGoalRevision?: number,
): boolean {
  if (saved.backendInstanceId !== resolvedInstanceId) {
    return false;
  }
  if (saved.workspaceId && resolvedWorkspaceId && saved.workspaceId !== resolvedWorkspaceId) {
    return false;
  }
  if (
    saved.configRevision &&
    resolvedConfigRevision &&
    saved.configRevision !== resolvedConfigRevision
  ) {
    return false;
  }
  if (
    saved.goalRevision !== undefined &&
    resolvedGoalRevision !== undefined &&
    saved.goalRevision !== resolvedGoalRevision
  ) {
    return false;
  }
  return true;
}

export function GoalStartDialog({
  open,
  source,
  client,
  backendInstanceId,
  liveWorkspaceId,
  liveConfigRevision = '',
  liveScopeKey,
  liveOfferId,
  liveGoal,
  topics,
  maxDeadlineSeconds = 0,
  planning,
  onClose,
  onStarted,
  presalesAuthorizationLost = false,
  onInstanceMismatch,
  onSessionTransition,
  fallbackFocusRef,
}: GoalStartDialogProps) {
  const [budgetRetry, setBudgetRetry] = useState(0);
  const [budgetView, setBudgetView] = useState<{ key: string; value?: TaskBudgetGetOut; error?: string }>();
  const [plan, setPlan] = useState<GoalsPlanResumeOut | null>(null);
  const [preview, setPreview] = useState<GoalsPreviewDetailedOut | null>(null);
  const [previewLoading, setPreviewLoading] = useState(false);
  const [previewError, setPreviewError] = useState('');
  const [contextNotice, setContextNotice] = useState('');
  const [binding, setBinding] = useState<GoalStartBinding | null>(null);

  // F008/T53：未登记工程由受信宿主只读预检并在原界面准备执行服务。
  const [managedPreflight, setManagedPreflight] = useState<WebManagedPreflightOut | null>(null);
  const [managedPreflightLoading, setManagedPreflightLoading] = useState(false);
  const [managedPreflightError, setManagedPreflightError] = useState('');
  const [selectedPrepareAgent, setSelectedPrepareAgent] = useState('');
  const [prepareBusy, setPrepareBusy] = useState(false);
  const [prepareError, setPrepareError] = useState('');
  const [preparedInstance, setPreparedInstance] = useState('');
  const [preparedSummary, setPreparedSummary] = useState<WebManagedPrepareOut | null>(null);
  const prepareBusyRef = useRef(false);
  const prepareAbortRef = useRef<AbortController | null>(null);
  const preflightKeyRef = useRef('');
  const planKeyRef = useRef('');
  const reloadedInstanceRef = useRef('');
  const prepareAgentTouchedRef = useRef(false);

  // 执行配置预填只在同一受信范围（实例、工作空间、配置修订、来源、套件）内推导一次；
  // 用户主动修改或清空后，同范围内绝不反复重置。
  const [executionPrefillNotice, setExecutionPrefillNotice] = useState('');
  const executionPrefillScopeRef = useRef('');
  const previewLoadingRef = useRef(false);

  // 绝不静默预选首个已有议题或未经用户选择的归属方式
  const [ownershipMode, setOwnershipMode] = useState<GoalStartOwnershipMode | ''>('');
  const [selectedTopicId, setSelectedTopicId] = useState('');
  const [newTopicTitle, setNewTopicTitle] = useState('');

  // 绝不静默预选第一个套件、档位、工程或验收器
  const [selectedSuiteKey, setSelectedSuiteKey] = useState('');
  const [selectedProfileRef, setSelectedProfileRef] = useState('');
  const [selectedWorkspaceRef, setSelectedWorkspaceRef] = useState('');
  const [selectedVerifierRef, setSelectedVerifierRef] = useState('');
  const [extraChecks, setExtraChecks] = useState<{ workspace: string; checks: BoardRequiredCheck[] }>();
  const [selectedReadRefs, setSelectedReadRefs] = useState<string[]>([]);
  const [deadlineSecondsInput, setDeadlineSecondsInput] = useState('');
  const [explicitConfirmed, setExplicitConfirmed] = useState(false);
  const [instructionIntent, setInstructionIntent] = useState('');
  const instructionIntentRef = useRef('');
  const presalesEntry = source?.kind === 'goal' ? source.presalesEntry : undefined;
  const hasInstruction = source?.kind === 'scratch' && Boolean(source.draft);

  // B16 T62：客服套件的结构化顾客条件（直接表单录入，可修改；不静默补齐）
  const [presalesForm, setPresalesForm] = useState<PresalesDemandFormState>({
    ...EMPTY_PRESALES_DEMAND_FORM,
  });
  const presalesFormRef = useRef(presalesForm);
  presalesFormRef.current = presalesForm;
  const presalesMaterialsRef = useRef<GoalsPreviewDetailedOut['presales_materials']>(undefined);
  const [enteredCustomerWords, setEnteredCustomerWords] = useState<string | null>(null);
  const customerWords = source?.kind === 'scratch'
    ? source.draft?.objective ?? enteredCustomerWords ?? source.customerWords ?? ''
    : source?.kind === 'goal'
      ? liveGoal?.id === source.goal.id ? liveGoal.objective ?? '' : source.goal.objective ?? ''
      : '';
  const customerWordsRef = useRef(customerWords);
  customerWordsRef.current = customerWords;
  const [presalesFormError, setPresalesFormError] = useState('');
  const selectedSuiteIdRef = useRef('');
  selectedSuiteIdRef.current = selectedSuiteKey.split('@')[0] ?? '';

  const [submitting, setSubmitting] = useState(false);
  const submittingRef = useRef(false);
  const [submitError, setSubmitError] = useState('');
  const submitButtonRef = useRef<HTMLButtonElement>(null);
  const [firstReply, setFirstReplyState] = useState<{ opening: PresalesOpening; source: string }>();
  const firstReplyRef = useRef(firstReply);
  const setFirstReply = useCallback((next: typeof firstReply) => {
    firstReplyRef.current = next;
    setFirstReplyState(next);
  }, []);
  const [uncertainCommand, setUncertainCommand] = useState<{
    signature: string;
    commandId: string;
    message: string;
  } | null>(null);

  useEffect(() => {
    if (open && !submitting && (submitError || uncertainCommand) && document.activeElement === document.body) {
      submitButtonRef.current?.focus();
    }
  }, [open, submitting, submitError, uncertainCommand]);

  const commandTrackerRef = useRef<{ signature: string; commandId: string } | null>(null);
  const previewAbortRef = useRef<AbortController | null>(null);
  const startAbortRef = useRef<AbortController | null>(null);
  const openGenRef = useRef(0);
  const mountedRef = useRef(true);

  const latestSourceRef = useRef(source);
  latestSourceRef.current = source;
  const latestInstanceIdRef = useRef(backendInstanceId);
  latestInstanceIdRef.current = backendInstanceId;
  const latestWorkspaceIdRef = useRef(liveWorkspaceId);
  latestWorkspaceIdRef.current = liveWorkspaceId;
  const latestConfigRevisionRef = useRef(liveConfigRevision);
  latestConfigRevisionRef.current = liveConfigRevision;
  const latestLiveGoalRef = useRef(liveGoal);
  latestLiveGoalRef.current = liveGoal;
  const latestOnCloseRef = useRef(onClose);
  latestOnCloseRef.current = onClose;
  const latestOnInstanceMismatchRef = useRef(onInstanceMismatch);
  latestOnInstanceMismatchRef.current = onInstanceMismatch;

  const sourceKey = getGoalStartSourceKey(source);

  const clearCurrentUncertain = useCallback(() => {
    setUncertainCommand(null);
    commandTrackerRef.current = null;
    const activeSourceKey = getGoalStartSourceKey(latestSourceRef.current);
    if (activeSourceKey) {
      clearPendingUncertainGoalStart(client, latestInstanceIdRef.current, activeSourceKey);
    }
  }, [client]);

  useEffect(() => {
    return client.subscribeSessionExpired(() => {
      clearClientUncertainGoalStarts(client);
      setFirstReply(undefined);
    });
  }, [client, setFirstReply]);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      openGenRef.current += 1;
      if (previewAbortRef.current) {
        previewAbortRef.current.abort();
        previewAbortRef.current = null;
      }
      if (startAbortRef.current) {
        startAbortRef.current.abort();
        startAbortRef.current = null;
      }
      if (prepareAbortRef.current) {
        prepareAbortRef.current.abort();
        prepareAbortRef.current = null;
      }
      submittingRef.current = false;
      prepareBusyRef.current = false;
    };
  }, []);

  const loadPreview = useCallback(
    async (options: { manualRefresh?: boolean; intent?: string } = {}) => {
      const src = latestSourceRef.current;
      const activeSourceKey = getGoalStartSourceKey(src);
      if (!src || !activeSourceKey) return;

      const manualRefresh = Boolean(options.manualRefresh);
      const frozenInstanceId = latestInstanceIdRef.current;
      const frozenWorkspaceId = latestWorkspaceIdRef.current;
      const frozenConfigRevision = latestConfigRevisionRef.current;
      const effectiveGoal =
        src.kind === 'goal'
          ? latestLiveGoalRef.current && latestLiveGoalRef.current.id === src.goal.id
            ? latestLiveGoalRef.current
            : src.goal
          : null;
      const draft = { ...buildDraftFromSource(src, effectiveGoal) };
      if (manualRefresh && isCustomerServiceSuite(selectedSuiteIdRef.current) &&
          presalesFormRef.current.interpretObjective && customerWordsRef.current.trim()) {
        draft.objective = customerWordsRef.current.trim();
      }
      const savedUncertain = getPendingUncertainGoalStart(client, frozenInstanceId, activeSourceKey);
      const fromInstruction = src.kind === 'scratch' && Boolean(src.draft);
      const chosenIntent = manualRefresh
        ? options.intent ?? instructionIntentRef.current
        : savedUncertain?.instructionIntent ?? '';
      if (fromInstruction) {
        instructionIntentRef.current = chosenIntent;
        setInstructionIntent(chosenIntent);
      }
      const intent = fromInstruction ? INSTRUCTION_INTENTS.find(option => option.id === chosenIntent)?.id : undefined;
      const dimensions = src.kind === 'offer' ? src.offer.dimensions
        : src.kind === 'goal' ? src.presalesEntry?.dimensions : intent ? { intent } : undefined;

      if (previewAbortRef.current) {
        previewAbortRef.current.abort();
      }
      const ctrl = new AbortController();
      previewAbortRef.current = ctrl;
      const gen = openGenRef.current;

      previewLoadingRef.current = true;
      setPreviewLoading(true);
      setPreviewError('');
      setContextNotice('');
      setSubmitError('');

      if (!manualRefresh) {
        if (savedUncertain) {
          setOwnershipMode(savedUncertain.ownershipMode);
          setSelectedTopicId(savedUncertain.topicId);
          setNewTopicTitle(savedUncertain.topicTitle);
          setSelectedSuiteKey(savedUncertain.suiteKey);
          setSelectedProfileRef(savedUncertain.profileRef);
          setSelectedWorkspaceRef(savedUncertain.workspaceRef);
          setExtraChecks({ workspace: savedUncertain.workspaceRef, checks: savedUncertain.requiredChecks ?? [] });
          setSelectedVerifierRef(savedUncertain.verifierRef);
          setSelectedReadRefs([...savedUncertain.readRefs]);
          setDeadlineSecondsInput(savedUncertain.deadlineSeconds ?? '');
          setExplicitConfirmed(true);
          setUncertainCommand({
            signature: savedUncertain.signature,
            commandId: savedUncertain.commandId,
            message: savedUncertain.message,
          });
          commandTrackerRef.current = {
            signature: savedUncertain.signature,
            commandId: savedUncertain.commandId,
          };
        } else {
          setUncertainCommand(null);
          commandTrackerRef.current = null;
          setExplicitConfirmed(false);
          setSelectedSuiteKey('');
          setSelectedProfileRef('');
          setSelectedWorkspaceRef('');
          setSelectedVerifierRef('');
          setSelectedReadRefs([]);
          setDeadlineSecondsInput('');
          if (src.kind === 'goal') {
            setOwnershipMode('existing_goal');
            setSelectedTopicId(effectiveGoal?.topic_id || '');
            setNewTopicTitle('');
          } else if (src.kind === 'offer' && src.topicId) {
            setOwnershipMode('existing_topic');
            setSelectedTopicId(src.topicId);
            setNewTopicTitle('');
          } else {
            // 严禁静默预选首个已有议题或擅自替用户决定归属
            setOwnershipMode('');
            setSelectedTopicId('');
            setNewTopicTitle('');
          }
        }
      } else {
        setExplicitConfirmed(false);
      }

      const frozenScopeKey = src.scopeKey;
      const frozenOfferId = src.kind === 'offer' ? src.offer.offer_id : undefined;
      const frozenGoalId = effectiveGoal?.id;
      const frozenGoalRevision = effectiveGoal?.revision;
      const frozenTopicId = effectiveGoal?.topic_id || (src.kind === 'offer' ? src.topicId : undefined);

      try {
        const presalesBuilt = buildPresalesDemandArgs(presalesFormRef.current, {
          materials: presalesMaterialsRef.current ?? null,
        });
        const out = (await client.previewGoals(
          {
            draft,
            dimensions,
            ...(manualRefresh && presalesBuilt.args && isCustomerServiceSuite(selectedSuiteIdRef.current)
              ? { presales: presalesBuilt.args }
              : {}),
            expected_backend_instance_id: frozenInstanceId,
          },
          ctrl.signal,
        )) as GoalsPreviewDetailedOut;
        if (
          ctrl.signal.aborted ||
          previewAbortRef.current !== ctrl ||
          !mountedRef.current ||
          gen !== openGenRef.current
        ) {
          return;
        }
        if (out.instance_id && frozenInstanceId && out.instance_id !== frozenInstanceId) {
          if (latestOnInstanceMismatchRef.current) {
            latestOnInstanceMismatchRef.current(out.instance_id);
            return;
          }
        }

        if (fromInstruction && out.dimensions?.intent !== intent) {
          throw new Error('后台回显的意图标签与本次选择不一致，请重新预览。');
        }
        const resolvedInstanceId = out.instance_id || frozenInstanceId;
        const resolvedWorkspaceId = out.workspace?.workspace_id || frozenWorkspaceId;
        const resolvedConfigRevision =
          out.execution?.config_revision ||
          out.workspace?.config_revision ||
          frozenConfigRevision ||
          '';

        setPreview(out);
        presalesMaterialsRef.current = out.presales_materials;
        if (src.kind === 'goal' && src.presalesEntry && !savedUncertain && !manualRefresh) {
          const option = out.manual_options.find(item => isCustomerServiceSuite(item.suite_id) &&
            item.suite_revision === src.presalesEntry?.revision && item.status === 'ready');
          if (option) setSelectedSuiteKey(`${option.suite_id}@${option.suite_revision}`);
          else setContextNotice('售前流程的核对结果已有变化，请回到原目标重新核对方案。');
        }
        setBinding({
          backendInstanceId: resolvedInstanceId,
          workspaceId: resolvedWorkspaceId,
          configRevision: resolvedConfigRevision,
          scopeKey: frozenScopeKey,
          sourceKind: src.kind,
          offerId: frozenOfferId,
          goalId: frozenGoalId,
          goalRevision: frozenGoalRevision,
          topicId: frozenTopicId,
        });

        if (savedUncertain) {
          const compatible = isSavedUncertainCompatible(
            savedUncertain,
            resolvedInstanceId,
            resolvedWorkspaceId,
            resolvedConfigRevision,
            frozenGoalRevision,
          );
          if (!compatible) {
            clearPendingUncertainGoalStart(client, frozenInstanceId, activeSourceKey);
            setUncertainCommand(null);
            commandTrackerRef.current = null;
            setExplicitConfirmed(false);
            setSelectedSuiteKey('');
            setSelectedProfileRef('');
            setSelectedWorkspaceRef('');
            setSelectedVerifierRef('');
            setExtraChecks(undefined);
            setSelectedReadRefs([]);
            setContextNotice(
              `原待核对命令 ${savedUncertain.commandId} 对应的后台实例、工作空间、配置或目标修订已变更，请重新核对预览后再确认。`,
            );
          }
        }
      } catch (err: unknown) {
        if (
          ctrl.signal.aborted ||
          previewAbortRef.current !== ctrl ||
          !mountedRef.current ||
          gen !== openGenRef.current
        ) {
          return;
        }
        if (!options.manualRefresh) {
          setPreview(null);
        }
        setBinding(null);
        setExplicitConfirmed(false);
        setPreviewError(err instanceof Error ? err.message : '获取任务预览失败。');
      } finally {
        if (previewAbortRef.current === ctrl) {
          previewAbortRef.current = null;
          previewLoadingRef.current = false;
          if (mountedRef.current && gen === openGenRef.current) {
            setPreviewLoading(false);
          }
        }
      }
    },
    [client],
  );

  // 仅在弹窗打开或打开来源（offer_id / goal_id）变化时加载预览；
  // 普通 board 轮询带来的 topics / liveGoal 对象身份刷新绝不重跑本 effect，避免清空用户输入与错误。
  useEffect(() => {
    setFirstReply(undefined);
    if (!open || !sourceKey) {
      openGenRef.current += 1;
      if (previewAbortRef.current) {
        previewAbortRef.current.abort();
        previewAbortRef.current = null;
      }
      if (startAbortRef.current) {
        startAbortRef.current.abort();
        startAbortRef.current = null;
      }
      submittingRef.current = false;
      previewLoadingRef.current = false;
      setExtraChecks(undefined);
      setPreviewLoading(false);
      setSubmitting(false);
      return;
    }
    openGenRef.current += 1;
    setEnteredCustomerWords(null);
    setPresalesForm((form) => ({ ...form, interpretObjective: undefined }));
    setExtraChecks(undefined);
    void loadPreview({ manualRefresh: false });
    return () => {
      openGenRef.current += 1;
      if (previewAbortRef.current) {
        previewAbortRef.current.abort();
        previewAbortRef.current = null;
      }
      if (startAbortRef.current) {
        startAbortRef.current.abort();
        startAbortRef.current = null;
      }
      submittingRef.current = false;
    };
  }, [open, sourceKey, loadPreview, setFirstReply]);

  const handleDialogClose = useCallback(() => {
    openGenRef.current += 1;
    setFirstReply(undefined);
    if (previewAbortRef.current) {
      previewAbortRef.current.abort();
      previewAbortRef.current = null;
      previewLoadingRef.current = false;
      setPreviewLoading(false);
    }
    if (startAbortRef.current) {
      startAbortRef.current.abort();
      startAbortRef.current = null;
    }
    if (prepareAbortRef.current) {
      prepareAbortRef.current.abort();
      prepareAbortRef.current = null;
    }
    submittingRef.current = false;
    prepareBusyRef.current = false;
    setPrepareBusy(false);
    setSubmitting(false);
    latestOnCloseRef.current();
  }, [setFirstReply]);

  const effectiveGoal = useMemo(() => {
    if (source?.kind !== 'goal') return null;
    if (liveGoal && liveGoal.id === source.goal.id) {
      return liveGoal;
    }
    return source.goal;
  }, [source, liveGoal]);

  const hasPendingQuestion = Boolean(effectiveGoal?.pending_question);
  const planningGoal = planning && effectiveGoal && source?.kind === 'goal' &&
    (!effectiveGoal.suite || isCodingSuite(effectiveGoal.suite.suite_id) || effectiveGoal.plan_question)
    ? effectiveGoal : null;
  const validPlan = plan && planningGoal &&
    plan.instance_id === backendInstanceId && plan.workspace?.workspace_id === liveWorkspaceId &&
    plan.goal_id === planningGoal.id && plan.goal_revision === planningGoal.revision &&
    plan.spec_revision === planningGoal.spec_revision && plan.question_id === planningGoal.plan_question?.id &&
    plan.question_revision === planningGoal.plan_question.question_revision && !hasPendingQuestion
    ? plan : null;

  useEffect(() => {
    if (!open) setPlan(null);
  }, [open]);

  const bindingValidation = useMemo(
    () =>
      validateGoalStartBinding(binding, {
        backendInstanceId,
        workspaceId: liveWorkspaceId,
        configRevision: liveConfigRevision,
        scopeKey: liveScopeKey,
        liveOfferId,
        liveGoal,
        ownershipMode,
      }),
    [
      binding,
      backendInstanceId,
      liveWorkspaceId,
      liveConfigRevision,
      liveScopeKey,
      liveOfferId,
      liveGoal,
      ownershipMode,
    ],
  );

  const selectedSuite = useMemo(() => {
    if (!preview || !selectedSuiteKey) return null;
    return (
      preview.manual_options.find(
        (opt) => `${opt.suite_id}@${opt.suite_revision}` === selectedSuiteKey,
      ) ?? null
    );
  }, [preview, selectedSuiteKey]);

  const showingPresales = Boolean(selectedSuite && isCustomerServiceSuite(selectedSuite.suite_id));
  const openingScopeValid = open && showingPresales && !presalesAuthorizationLost &&
    binding?.backendInstanceId === backendInstanceId && binding.workspaceId === liveWorkspaceId &&
    (!binding.configRevision || !liveConfigRevision || binding.configRevision === liveConfigRevision) &&
    binding.scopeKey === liveScopeKey;
  const openingScopeRef = useRef(openingScopeValid);
  openingScopeRef.current = openingScopeValid;
  const visibleOpening = openingScopeValid && firstReply && firstReply.source === sourceKey &&
    (!binding?.goalId || (liveGoal?.id === binding.goalId &&
      liveGoal.spec_revision <= firstReply.opening.goal_spec_revision)) ? firstReply.opening : undefined;
  useEffect(() => {
    if (firstReply && firstReplyRef.current === firstReply && !visibleOpening) setFirstReply(undefined);
  }, [firstReply, visibleOpening, setFirstReply]);

  const offerAssertions = useMemo<WebManagedAssertion[]>(() => {
    if (source?.kind !== 'offer') return [];
    return (source.offer.assertions ?? []).map((item) => ({
      kind: item.kind,
      name: item.name,
      path: item.path,
      text: item.text,
      json_path: item.json_path ? [...item.json_path] : undefined,
      value: item.value,
    }));
  }, [source]);

  const codingSelected = Boolean(selectedSuite && isCodingSuite(selectedSuite.suite_id));
  const needsManagedPrepare = Boolean(
    open &&
      codingSelected &&
      preview &&
      !preview.execution?.available &&
      !previewLoading &&
      !previewError,
  );
  const [preflightRetryTick, setPreflightRetryTick] = useState(0);

  // 打开或切换来源时清空上一轮受管准备状态，绝不复用旧实例的预检或准备回执。
  useEffect(() => {
    if (!open) return;
    setManagedPreflight(null);
    setManagedPreflightLoading(false);
    setManagedPreflightError('');
    setPrepareError('');
    setPreparedSummary(null);
    setPreparedInstance('');
    setSelectedPrepareAgent('');
    prepareAgentTouchedRef.current = false;
    preflightKeyRef.current = '';
    planKeyRef.current = '';
    reloadedInstanceRef.current = '';
    executionPrefillScopeRef.current = '';
    setExecutionPrefillNotice('');
  }, [open, sourceKey]);

  // 只读预检：先枚举宿主可用基础 Agent；选定档位后再取具体准备计划。预检零副作用。
  useEffect(() => {
    if (!needsManagedPrepare) return;
    const key = `${backendInstanceId}:${sourceKey}:${selectedSuiteKey}:${selectedPrepareAgent}`;
    if (selectedPrepareAgent) {
      if (managedPreflight?.plan_digest && managedPreflight.agent === selectedPrepareAgent) return;
      if (planKeyRef.current === key) return;
      planKeyRef.current = key;
    } else {
      if (preflightKeyRef.current === key) return;
      preflightKeyRef.current = key;
    }
    const ctrl = new AbortController();
    setManagedPreflightLoading(true);
    setManagedPreflightError('');
    const args = selectedPrepareAgent
      ? { profile: selectedPrepareAgent, assertions: offerAssertions }
      : { assertions: offerAssertions };
    client
      .preflightManaged(args, ctrl.signal)
      .then((out) => {
        if (ctrl.signal.aborted || !mountedRef.current) return;
        setManagedPreflight((prev) => {
          let candidates = out.candidates?.length ? out.candidates : prev?.candidates ?? [];
          if (out.agent && !candidates.some((item) => item.agent === out.agent)) {
            candidates = [
              ...candidates,
              {
                agent: out.agent,
                agent_label: out.agent_label,
                provider: out.provider,
                model: out.model,
                model_ref: out.model_ref,
                available: true,
              },
            ];
          }
          return { ...out, candidates };
        });
        if (!prepareAgentTouchedRef.current) {
          if (out.agent) {
            setSelectedPrepareAgent(out.agent);
          } else {
            const available = (out.candidates ?? []).filter((item) => item.available);
            if (available.length === 1) {
              setSelectedPrepareAgent(available[0].agent);
            }
          }
        }
      })
      .catch((err: unknown) => {
        if (ctrl.signal.aborted || !mountedRef.current) return;
        setManagedPreflightError(err instanceof Error ? err.message : '受信宿主预检失败。');
      })
      .finally(() => {
        if (mountedRef.current) setManagedPreflightLoading(false);
      });
    return () => ctrl.abort();
  }, [
    needsManagedPrepare,
    backendInstanceId,
    sourceKey,
    selectedSuiteKey,
    selectedPrepareAgent,
    managedPreflight,
    offerAssertions,
    client,
    preflightRetryTick,
  ]);

  // 受管交接后当前实例变化：在同一预览内重新核对正式执行能力，不关闭对话框。
  useEffect(() => {
    if (!preparedInstance || backendInstanceId !== preparedInstance) return;
    if (reloadedInstanceRef.current === preparedInstance) return;
    reloadedInstanceRef.current = preparedInstance;
    void loadPreview({ manualRefresh: true });
  }, [backendInstanceId, preparedInstance, loadPreview]);

  // 执行配置只按本次预览的唯一无歧义组合预填；仍需用户核对本次范围并显式勾选确认，由用户确认后才执行。
  const executionPreviewSignature = useMemo(() => {
    const exec = preview?.execution;
    return [
      exec?.available ? '1' : '0',
      exec?.config_revision ?? '',
      (exec?.profiles ?? []).map((p) => `${p.ref}:${p.available ? '1' : '0'}:${p.digest}`).join(','),
      (exec?.workspaces ?? [])
        .map((w) => `${w.ref}:${(w.verifier_refs ?? []).join('+')}`)
        .join(','),
      (exec?.verifiers ?? []).map((v) => `${v.ref}:${v.digest}`).join(','),
      (exec?.combinations ?? [])
        .map((c) => `${c.workspace_ref}:${c.verifier_ref}:${c.verifier_digest}`)
        .join(','),
    ].join('|');
  }, [preview?.execution]);

  const executionTrustScopeKey = useMemo(
    () =>
      [
        backendInstanceId,
        liveWorkspaceId,
        liveConfigRevision,
        liveScopeKey,
        liveOfferId ?? '',
        liveGoal?.id ?? '',
        liveGoal?.revision ?? 0,
        preview?.instance_id ?? '',
        preview?.workspace?.workspace_id ?? '',
        preview?.workspace?.status ?? '',
        binding?.scopeKey ?? '',
        binding?.goalRevision ?? '',
        executionPreviewSignature,
        selectedSuiteKey,
      ].join('\u0001'),
    [
      backendInstanceId,
      liveWorkspaceId,
      liveConfigRevision,
      liveScopeKey,
      liveOfferId,
      liveGoal?.id,
      liveGoal?.revision,
      preview?.instance_id,
      preview?.workspace?.workspace_id,
      preview?.workspace?.status,
      binding?.scopeKey,
      binding?.goalRevision,
      executionPreviewSignature,
      selectedSuiteKey,
    ],
  );

  useEffect(() => {
    if (!open) return;
    if (previewLoading || previewLoadingRef.current || previewError) return;
    // 已有待核对命令时必须原样恢复其选择，绝不以最新预览覆盖。
    if (commandTrackerRef.current) return;
    if (executionPrefillScopeRef.current === executionTrustScopeKey) return;
    executionPrefillScopeRef.current = executionTrustScopeKey;
    setExecutionPrefillNotice('');
    setExplicitConfirmed(false);
    if (selectedProfileRef || selectedWorkspaceRef || selectedVerifierRef || selectedReadRefs.length) {
      setSelectedProfileRef('');
      setSelectedWorkspaceRef('');
      setSelectedVerifierRef('');
      setSelectedReadRefs([]);
    }
    if (!bindingValidation.valid) return;
    const prefill = deriveUniqueExecutionPrefill(preview, {
      suiteId: selectedSuiteIdRef.current,
      workspaceId: binding?.workspaceId,
    });
    if (!prefill) return;
    setSelectedProfileRef(prefill.profileRef);
    setSelectedWorkspaceRef(prefill.workspaceRef);
    setSelectedVerifierRef(prefill.verifierRef);
    setSelectedReadRefs([]);
    setExecutionPrefillNotice(formatGoalStartExecutionPrefillNotice(prefill, preview?.workspace));
  }, [
    open,
    preview,
    previewLoading,
    previewError,
    executionTrustScopeKey,
    bindingValidation,
    binding?.workspaceId,
    selectedProfileRef,
    selectedWorkspaceRef,
    selectedVerifierRef,
    selectedReadRefs.length,
  ]);

  const handleRetryPreflight = useCallback(() => {
    preflightKeyRef.current = '';
    planKeyRef.current = '';
    setManagedPreflight(null);
    setManagedPreflightError('');
    setPreflightRetryTick((value) => value + 1);
  }, []);

  const handlePrepareAndConnect = useCallback(async () => {
    if (prepareBusyRef.current) return;
    const current = managedPreflight;
    if (!current) return;
    const profile = selectedPrepareAgent.trim();
    // 同工程受管服务已在运行时只做交接，不重复准备，因此不再要求选择新的基础 Agent 档位。
    if (!current.running && !profile) {
      setPrepareError('请先选择本次准备使用的基础 Agent 档位。');
      return;
    }
    if (!onSessionTransition) {
      setPrepareError('当前界面未提供执行服务会话切换能力，请刷新后重试。');
      return;
    }
    const ctrl = new AbortController();
    prepareAbortRef.current = ctrl;
    prepareBusyRef.current = true;
    setPrepareBusy(true);
    setPrepareError('');
    try {
      let instanceId = current.running ? current.instance_id : '';
      let configRevision = current.running ? current.config_revision : '';
      if (!current.running) {
        if (!current.ready || !current.plan_digest) {
          throw new Error('当前准备计划尚未就绪，请先完成只读预检。');
        }
        const out = await client.prepareManaged(
          {
            profile,
            assertions: offerAssertions,
            workspace_id: current.workspace_id,
            plan_digest: current.plan_digest,
          },
          ctrl.signal,
        );
        if (ctrl.signal.aborted || !mountedRef.current) return;
        setPreparedSummary(out);
        setManagedPreflight((prev) =>
          prev
            ? {
                ...prev,
                ready: true,
                registered: true,
                running: true,
                instance_id: out.instance_id,
                config_revision: out.config_revision,
                plan_digest: out.plan_digest || prev.plan_digest,
                agent: out.agent || prev.agent,
                model: out.model || prev.model,
                isolation: out.isolation || prev.isolation,
              }
            : prev,
        );
        instanceId = out.instance_id;
        configRevision = out.config_revision;
      }
      const handoff = await client.handoffToManaged(
        {
          expectedInstanceId: instanceId || undefined,
          expectedConfigRevision: configRevision || undefined,
        },
        ctrl.signal,
      );
      if (ctrl.signal.aborted || !mountedRef.current) return;
      const nextSession: WebSessionOut = {
        csrf: handoff.csrf,
        expires_at: handoff.expires_at,
        instance_id: handoff.instance_id,
        handoff: handoff.handoff,
      };
      setPreparedInstance(handoff.instance_id);
      setContextNotice('已准备并连接同工程受管执行服务，正在重新核对正式执行能力...');
      onSessionTransition(nextSession);
    } catch (err: unknown) {
      if (ctrl.signal.aborted) return;
      setPrepareError(err instanceof Error ? err.message : '准备执行服务失败，请原地重试。');
    } finally {
      if (prepareAbortRef.current === ctrl) {
        prepareAbortRef.current = null;
        prepareBusyRef.current = false;
        if (mountedRef.current) setPrepareBusy(false);
      }
    }
  }, [
    client,
    managedPreflight,
    offerAssertions,
    onSessionTransition,
    selectedPrepareAgent,
  ]);

  const execution = validPlan?.execution ?? preview?.execution;
  const combinations = useMemo(() => getExecutionCombinations(execution), [execution]);

  const availableWorkspaces = useMemo(() => {
    const map = new Map<string, { ref: string; label: string }>();
    for (const combo of combinations) {
      if (!map.has(combo.workspace_ref)) {
        map.set(combo.workspace_ref, {
          ref: combo.workspace_ref,
          label: combo.workspace_label || combo.workspace_ref,
        });
      }
    }
    for (const ws of execution?.workspaces ?? []) {
      if (!map.has(ws.ref)) {
        map.set(ws.ref, { ref: ws.ref, label: ws.label || ws.ref });
      }
    }
    return Array.from(map.values());
  }, [combinations, execution]);

  const verifiersForWorkspace = useMemo(() => {
    if (!selectedWorkspaceRef) return [];
    return combinations.filter((c) => c.workspace_ref === selectedWorkspaceRef);
  }, [combinations, selectedWorkspaceRef]);

  const selectedProfile = useMemo(() => {
    if (!execution || !selectedProfileRef) return null;
    const found = execution.profiles.find((p) => p.ref === selectedProfileRef) ?? null;
    if (!found || found.ref === CHAT_AGENT_REF_L3_MODEL || found.agent === CHAT_AGENT_REF_L3_MODEL) {
      return null;
    }
    return found;
  }, [execution, selectedProfileRef]);

  const selectedCombo = useMemo(
    () => findSelectedCombination(execution, selectedWorkspaceRef, selectedVerifierRef),
    [execution, selectedWorkspaceRef, selectedVerifierRef],
  );

  useEffect(() => {
    if (!selectedSuite || !isCustomerServiceSuite(selectedSuite.suite_id)) {
      setPresalesFormError('');
      return;
    }
    const built = buildPresalesDemandArgs(presalesForm, {
      materials: preview?.presales_materials ?? null,
    });
    setPresalesFormError(built.error || (presalesForm.interpretObjective && new TextEncoder().encode(customerWords.trim()).length > 4096
      ? '顾客原话最多 4096 字节。'
      : presalesForm.interpretObjective && !customerWords.trim() ? '请输入当前目标的合成顾客原话。' : ''));
  }, [presalesForm, customerWords, preview?.presales_materials, selectedSuite]);

  const parsedDeadline = useMemo(
    () => parseGoalStartDeadlineSeconds(deadlineSecondsInput, maxDeadlineSeconds),
    [deadlineSecondsInput, maxDeadlineSeconds],
  );
  const explicitMaxDeadline =
    typeof maxDeadlineSeconds === 'number' && Number.isFinite(maxDeadlineSeconds) && maxDeadlineSeconds > 0
      ? Math.floor(maxDeadlineSeconds)
      : 0;

  const checkWorkspace = execution?.workspaces?.find(item => item.ref === selectedWorkspaceRef);
  const minChecks = checkWorkspace?.required_evidence_by_verifier?.[selectedVerifierRef] ?? [];
  const sameScope = (a: BoardRequiredCheck, b: BoardRequiredCheck) =>
    a.id === b.id && a.scope === b.scope && a.verifier_ref === b.verifier_ref;
  const requiredChecks = useMemo(() => {
    if (ownershipMode === 'existing_goal') return effectiveGoal?.required_checks ?? [];
    const extras = extraChecks?.workspace === selectedWorkspaceRef ? extraChecks?.checks ?? [] : [];
    return [...minChecks, ...extras.filter(item => !minChecks.some(check => check.id === item.id))];
  }, [effectiveGoal, extraChecks, minChecks, ownershipMode, selectedWorkspaceRef]);
  const missingMinimum = minChecks.filter(check => !requiredChecks.some(item => sameScope(item, check)));
  const unavailableChecks = checkWorkspace ? requiredChecks.filter(check =>
    !checkWorkspace.evidence_verifiers?.some(item => item.ref === check.verifier_ref && item.checks[check.id] === check.scope)) : [];
  const scopeUnregistered = Boolean(selectedVerifierRef && checkWorkspace?.evidence_verifiers?.length &&
    !Object.hasOwn(checkWorkspace.required_evidence_by_verifier ?? {}, selectedVerifierRef));
  const checkBlockReason = scopeUnregistered ? '所选验收档位尚未登记必验范围。' : missingMinimum.length ? '原目标缺少所选档位的必验项，请先修订原目标。' :
    unavailableChecks.length ? '所选工程缺少原目标要求的验收器或检查范围。' : '';

  const budgetGoalId = validPlan?.goal_id;
  const needsBudgetPreview = Boolean(planning?.canPreviewBudget && budgetGoalId);
  const budgetKey = JSON.stringify([backendInstanceId, liveWorkspaceId, validPlan?.plan_digest, budgetRetry,
    selectedProfileRef, selectedWorkspaceRef, selectedVerifierRef]);
  const currentBudget = budgetView?.key === budgetKey ? budgetView : undefined;
  useEffect(() => {
    if (!open || !needsBudgetPreview || !selectedProfileRef || !selectedWorkspaceRef || !selectedVerifierRef) return;
    const controller = new AbortController();
    void getTaskBudget(client, {
      expected_workspace_id: liveWorkspaceId,
      expected_goal_id: budgetGoalId,
      goal_id: budgetGoalId,
      profile_ref: selectedProfileRef,
      workspace_ref: selectedWorkspaceRef,
      verifier_ref: selectedVerifierRef,
    }, controller.signal).then(value => {
      if (controller.signal.aborted) return;
      if (value.instance_id !== backendInstanceId || value.refs.workspace_id !== liveWorkspaceId ||
        value.refs.goal_id !== budgetGoalId || value.refs.workspace_ref !== selectedWorkspaceRef ||
        value.refs.verifier_ref !== selectedVerifierRef || value.model.profile_ref !== selectedProfileRef ||
        !value.reference_only || value.auto_charge) {
        throw new Error('预算回执与本次目标或执行组合不符。');
      }
      setBudgetView({ key: budgetKey, value });
    }).catch((err: unknown) => {
      if (!controller.signal.aborted) setBudgetView({
        key: budgetKey, error: err instanceof Error ? err.message : '预算核对失败。',
      });
    });
    return () => controller.abort();
  }, [open, needsBudgetPreview, client, backendInstanceId, liveWorkspaceId, budgetGoalId, budgetKey,
    selectedProfileRef, selectedWorkspaceRef, selectedVerifierRef]);

  const submitCheck = useMemo(
    () => {
      if (planningGoal && (!validPlan || selectedSuite?.suite_id !== validPlan.suite_id ||
        selectedSuite.suite_revision !== validPlan.suite_revision)) {
        return { canSubmit: false, blockReason: '请继续原目标的规划，并核对同一套件和范围。' };
      }
      if (needsBudgetPreview && !currentBudget?.value) {
        return { canSubmit: false, blockReason: currentBudget?.error || '请核对所选档位、工程、验收器与参考预算。' };
      }
      if (hasInstruction && !instructionIntent) {
        return { canSubmit: false, blockReason: '请选择意图标签，或明确选择不设置。' };
      }
      if (selectedSuite && isCodingSuite(selectedSuite.suite_id) && checkBlockReason) {
        return { canSubmit: false, blockReason: checkBlockReason };
      }
      if (selectedSuite && isCustomerServiceSuite(selectedSuite.suite_id) && presalesFormError) {
        return { canSubmit: false, blockReason: presalesFormError };
      }
      return evaluateGoalStartSubmittable({
        bindingValidation,
        preview,
        previewLoading,
        submitting,
        explicitConfirmed,
        ownershipMode,
        topicId: selectedTopicId,
        topicTitle: newTopicTitle,
        goalId: binding?.goalId ?? '',
        goalRevision: binding?.goalRevision ?? 0,
        hasPendingQuestion,
        selectedSuite,
        selectedProfile,
        workspaceRef: selectedWorkspaceRef,
        verifierRef: selectedVerifierRef,
        deadlineError:
          selectedSuite && isCodingSuite(selectedSuite.suite_id) ? parsedDeadline.error : '',
      });
    },
    [
      planningGoal,
      validPlan,
      needsBudgetPreview,
      currentBudget,
      hasInstruction,
      instructionIntent,
      checkBlockReason,
      presalesFormError,
      bindingValidation,
      preview,
      previewLoading,
      submitting,
      explicitConfirmed,
      ownershipMode,
      selectedTopicId,
      newTopicTitle,
      binding,
      hasPendingQuestion,
      selectedSuite,
      selectedProfile,
      selectedWorkspaceRef,
      selectedVerifierRef,
      parsedDeadline.error,
    ],
  );

  const buildPayloadWithoutCommandId = useCallback((): Omit<GoalsStartArgs, 'command_id'> | null => {
    if (!binding || !preview || !selectedSuite || !ownershipMode) return null;
    const base: Omit<GoalsStartArgs, 'command_id'> = {
      expected_backend_instance_id: binding.backendInstanceId,
      expected_workspace_id: binding.workspaceId || undefined,
      expected_config_revision: binding.configRevision || undefined,
      confirmed: true,
      draft: {
        ...preview.draft,
        ...(requiredChecks.length ? { required_checks: requiredChecks } : {}),
      },
      suite_id: selectedSuite.suite_id,
      suite_revision: selectedSuite.suite_revision,
      dimensions: preview.dimensions,
    };
    if (validPlan) {
      base.confirmed_plan_digest = validPlan.plan_digest;
      base.draft = validPlan.goal;
      if (currentBudget?.value) {
        base.budget_policy = currentBudget.value.effective_policy ?? { enabled: false };
      }
      base.expected_config_revision = validPlan.execution?.config_revision || binding.configRevision || undefined;
      delete base.dimensions;
    }

    if (ownershipMode === 'existing_goal') {
      base.goal_id = binding.goalId;
      base.expected_goal_revision = binding.goalRevision;
      if (binding.topicId) {
        base.topic_id = binding.topicId;
      }
    } else if (ownershipMode === 'existing_topic') {
      base.topic_id = selectedTopicId;
    } else {
      base.topic_title = newTopicTitle.trim();
    }

    if (isCustomerServiceSuite(selectedSuite.suite_id)) {
      const built = buildPresalesDemandArgs(presalesForm, {
        materials: preview.presales_materials ?? null,
      });
      if (built.error) {
        return null;
      }
      if (presalesForm.interpretObjective) {
        if (!customerWords.trim()) return null;
        base.draft = { ...base.draft, objective: customerWords.trim() };
      }
      if (built.args) base.presales = built.args;
      if (source?.kind === 'goal' && !presalesForm.interpretObjective) {
        base.presales = { ...base.presales, interpret_objective: false };
      }
    }

    if (isCodingSuite(selectedSuite.suite_id)) {
      if (parsedDeadline.error) {
        return null;
      }
      base.profile_ref = selectedProfileRef;
      base.workspace_ref = selectedWorkspaceRef;
      base.verifier_ref = selectedVerifierRef;
      // 只提交当前已展示并确认的提议断言；深拷贝并剥离界面临时字段，切换提议后绝不串用旧断言。
      const startAssertions = buildGoalStartPayloadAssertions(source, selectedSuite.suite_id);
      if (startAssertions) {
        base.assertions = startAssertions;
      }
      if (selectedReadRefs.length > 0) {
        base.read_refs = [...selectedReadRefs];
      }
      if (parsedDeadline.value > 0) {
        base.deadline_seconds = parsedDeadline.value;
      }
    }

    return base;
  }, [
    binding,
    validPlan,
    currentBudget,
    requiredChecks,
    preview,
    selectedSuite,
    ownershipMode,
    selectedTopicId,
    newTopicTitle,
    selectedProfileRef,
    selectedWorkspaceRef,
    selectedVerifierRef,
    selectedReadRefs,
    parsedDeadline,
    presalesForm,
    customerWords,
    source,
  ]);

  const executeStart = useCallback(
    async (reuseCommandId?: string) => {
      if (submittingRef.current || previewLoadingRef.current || !submitCheck.canSubmit || !binding || !ownershipMode) return;
      const baseArgs = buildPayloadWithoutCommandId();
      const activeSource = latestSourceRef.current;
      const activeSourceKey = getGoalStartSourceKey(activeSource);
      if (!baseArgs || !activeSourceKey) return;

      const sig = buildGoalStartSignature(baseArgs);
      let commandId = reuseCommandId;
      if (!commandId) {
        if (commandTrackerRef.current?.signature === sig) {
          commandId = commandTrackerRef.current.commandId;
        } else {
          commandId = nextCommandId('gstart');
          commandTrackerRef.current = { signature: sig, commandId };
        }
      } else {
        commandTrackerRef.current = { signature: sig, commandId };
      }

      const startCtrl = new AbortController();
      startAbortRef.current = startCtrl;
      const gen = openGenRef.current;

      const makePendingRecord = (message: string): PendingUncertainGoalStart => ({
        sourceKey: activeSourceKey,
        backendInstanceId: binding.backendInstanceId,
        workspaceId: binding.workspaceId,
        configRevision: binding.configRevision,
        goalRevision: binding.goalRevision,
        commandId: commandId!,
        signature: sig,
        message,
        ownershipMode,
        topicId: selectedTopicId,
        topicTitle: newTopicTitle,
        suiteKey: selectedSuiteKey,
        profileRef: selectedProfileRef,
        workspaceRef: selectedWorkspaceRef,
        verifierRef: selectedVerifierRef,
        readRefs: [...selectedReadRefs],
        deadlineSeconds: deadlineSecondsInput,
        requiredChecks: baseArgs.draft.required_checks,
        instructionIntent: hasInstruction ? instructionIntent : undefined,
      });

      submittingRef.current = true;
      setSubmitting(true);
      setFirstReply(undefined);
      setSubmitError('');
      setContextNotice('');

      try {
        const openingIsCurrent = (opening: PresalesOpening) =>
          !startCtrl.signal.aborted && mountedRef.current && gen === openGenRef.current &&
          getGoalStartSourceKey(latestSourceRef.current) === activeSourceKey && openingScopeRef.current &&
          customerWordsRef.current.trim() === baseArgs.draft.objective &&
          (!binding.goalId || (latestLiveGoalRef.current?.id === binding.goalId &&
            latestLiveGoalRef.current.spec_revision <= opening.goal_spec_revision));
        const out = await client.startGoal(
          {
            ...baseArgs,
            command_id: commandId,
          },
          startCtrl.signal,
          !reuseCommandId && baseArgs.presales?.interpret_objective ? (event) => {
            if (!openingIsCurrent(event)) return;
            setFirstReply({ opening: event, source: activeSourceKey });
          } : undefined,
        );
        if (startCtrl.signal.aborted) {
          const abortedMsg = `上次执行请求在关闭窗口时被中断，未确认后台回执。可复用原命令编号 ${commandId} 核查结果，不会重复创建目标。`;
          savePendingUncertainGoalStart(client, makePendingRecord(abortedMsg));
          return;
        }
        if (!mountedRef.current || gen !== openGenRef.current ||
            getGoalStartSourceKey(latestSourceRef.current) !== activeSourceKey) return;
        const opening = firstReplyRef.current?.opening;
        setFirstReply(undefined);
        if (
          out.instance_id &&
          binding.backendInstanceId &&
          out.instance_id !== binding.backendInstanceId
        ) {
          clearPendingUncertainGoalStart(client, binding.backendInstanceId, activeSourceKey);
          if (latestOnInstanceMismatchRef.current) {
            latestOnInstanceMismatchRef.current(out.instance_id);
            return;
          }
        }
        clearPendingUncertainGoalStart(client, binding.backendInstanceId, activeSourceKey);
        setUncertainCommand(null);
        commandTrackerRef.current = null;
        if (activeSource?.kind === 'scratch' && activeSource.consumeDraft && activeSource.draft &&
            getGoalStartSourceKey(latestSourceRef.current) === activeSourceKey &&
            activeSource.draft.objective.trim() === baseArgs.draft.objective.trim() &&
            out.instance_id === binding.backendInstanceId && out.workspace?.workspace_id === binding.workspaceId &&
            out.command_id === commandId && out.goal_created && out.goal_id) {
          activeSource.consumeDraft();
        }
        const currentMaterials = out.presales?.materials;
        const lockedMaterials = baseArgs.presales;
        if (opening && openingIsCurrent(opening) && canKeepPresalesOpening(out.presales) && currentMaterials &&
            (!lockedMaterials?.expected_source_revision || currentMaterials.revision === lockedMaterials.expected_source_revision) &&
            (!lockedMaterials?.expected_source_digest || currentMaterials.source_digest === lockedMaterials.expected_source_digest)) onStarted(out, opening);
        else onStarted(out);
      } catch (err: unknown) {
        if (startCtrl.signal.aborted) {
          const abortedMsg = `上次执行请求在关闭窗口时被中断，未收到后台启动回执。可复用原命令编号 ${commandId} 核查结果，不会重复创建目标。`;
          savePendingUncertainGoalStart(client, makePendingRecord(abortedMsg));
          return;
        }
        if (!mountedRef.current || gen !== openGenRef.current) return;
        setFirstReply(undefined);
        const msg = err instanceof Error ? err.message : '提交执行请求失败。';
        if (isUncertainStartError(err)) {
          const uncertainMsg = `未确认完整执行结果（${msg}）。可复用原命令编号 ${commandId} 核查结果，不会重复创建目标。`;
          savePendingUncertainGoalStart(client, makePendingRecord(uncertainMsg));
          setUncertainCommand({
            signature: sig,
            commandId,
            message: uncertainMsg,
          });
          setSubmitError('');
        } else {
          // 明确拒绝（含 409 Busy）：零副作用，不伪装成丢回执，并完整保留用户输入与选择
          clearPendingUncertainGoalStart(client, binding.backendInstanceId, activeSourceKey);
          commandTrackerRef.current = null;
          setUncertainCommand(null);
          if (baseArgs.confirmed_plan_digest) {
            setPlan(null);
            setExplicitConfirmed(false);
            void planning?.onBoardChanged();
            setSubmitError(`${msg} 请重新读取原目标并继续规划，核对来源和执行范围。`);
          } else {
            setSubmitError(msg);
          }
        }
      } finally {
        if (startAbortRef.current === startCtrl) {
          startAbortRef.current = null;
          submittingRef.current = false;
          if (mountedRef.current && gen === openGenRef.current) {
            setSubmitting(false);
          }
        }
      }
    },
    [
      submitCheck.canSubmit,
      binding,
      ownershipMode,
      buildPayloadWithoutCommandId,
      planning,
      hasInstruction,
      instructionIntent,
      client,
      onStarted,
      setFirstReply,
      selectedTopicId,
      newTopicTitle,
      selectedSuiteKey,
      selectedProfileRef,
      selectedWorkspaceRef,
      selectedVerifierRef,
      selectedReadRefs,
    ],
  );

  const recommendedSuiteId = preview?.suggestion?.recommended;
  const waitingForPlan = Boolean(planningGoal && !validPlan && !uncertainCommand && !submitting);
  const keepSubmitFocus = showingPresales && submitting;

  const footer = (
    <div className="goal-start-actions">
      {visibleOpening && <div className="field-help" role="status">正在核对草稿…</div>}
      {showingPresales && submitError &&
        <div className="goal-start-banner error" role="alert">后续答复未完成。{submitError}</div>}
      {showingPresales && uncertainCommand &&
        <div className="goal-start-banner warn" role="alert">{uncertainCommand.message}</div>}
      <div className="goal-start-footer">
        <button type="button" className="btn" onClick={handleDialogClose}>
          取消
        </button>
        <button
          type="button"
          className="btn"
          disabled={previewLoading || submitting}
          onClick={() => void loadPreview({ manualRefresh: true })}
        >
          {previewLoading ? '刷新预览中...' : '重新预览'}
        </button>
        {!waitingForPlan && <button
          type="button"
          ref={submitButtonRef}
          className="btn btn-primary"
          disabled={!keepSubmitFocus && !submitCheck.canSubmit}
          aria-disabled={keepSubmitFocus || undefined}
          data-goal-start-submit
          onClick={() => void executeStart(uncertainCommand?.commandId)}
        >
          {uncertainCommand
            ? submitting ? '核查中...' : '复用原命令核查'
            : submitting ? '正在提交…' : '确认执行'}
        </button>}
      </div>
    </div>
  );

  return (
    <NativeDialog
      open={open}
      title={waitingForPlan ? '查看执行条件' : '确认任务'}
      onClose={handleDialogClose}
      footer={footer}
      size="wide"
      closeLabel="关闭任务确认"
      fallbackFocusRef={fallbackFocusRef}
    >
      <div className="goal-start-dialog">
        <div role="status" aria-live="polite">
          {previewLoading ? (
            <div className="goal-start-banner">正在向受信后台核实可用套件、工程、档位与验收器...</div>
          ) : null}
          {previewError ? (
            <div className="goal-start-banner error">
              <div>预览失败：{previewError}</div>
              {!preview && source && source.kind !== 'scratch' ? (
                <div className="goal-offer-note">
                  已保留原目标：{source.kind === 'offer' ? source.offer.draft.title : source.goal.title}
                  （请点击“重新预览”核实后再确认执行）。
                </div>
              ) : null}
            </div>
          ) : null}
          {contextNotice ? (
            <div className="goal-start-banner warn">{contextNotice}</div>
          ) : null}
          {!previewLoading && !previewError && !bindingValidation.valid ? (
            <div className="goal-start-banner error">{bindingValidation.reason}</div>
          ) : null}
          {!previewLoading && !previewError && ownershipMode === 'existing_goal' && hasPendingQuestion ? (
            <div className="goal-start-banner warn">
              目标存在待答复问题，请先答复后再确认执行。
            </div>
          ) : null}
          {!showingPresales && submitError ? (
            <div className="goal-start-banner error">执行请求被拒绝：{submitError}</div>
          ) : null}
          {!showingPresales && uncertainCommand ? (
            <div className="goal-start-banner warn">{uncertainCommand.message}</div>
          ) : null}
        </div>

        {waitingForPlan && <section className="goal-start-section" aria-label="执行前还需准备">
          <strong>方案未齐，暂不能申请执行</strong>
          <p>{!planningGoal?.suite ? '先为原目标选用套件，选用不会调用模型或启动执行。' :
            hasPendingQuestion ? '请先答复原目标的问题。' : '请在下方继续规划，核对交付范围和独立验收方式。'}</p>
          {planningGoal?.suite && <p>已选用 {planningGoal.suite.name} · v{planningGoal.suite.suite_revision}</p>}
          {execution?.gaps?.length ? <p>执行配置待补齐 · {execution.gaps.join('、')}</p> : null}
          {preview && planning && !planningGoal?.suite && preview.manual_options.map(option =>
            <div key={option.suite_id}>
              <button type="button" className="btn btn-sm" disabled={planning.selectingSuite || option.status === 'not_offered'}
                onClick={() => void planning.onSelectSuite(option.suite_id, option.suite_revision, option.reason)}>只选用{option.name}</button>
              <p>{option.reason}</p>
            </div>)}
          {preview && <ResourceSuggestionsSection resources={resolvePreviewResources(preview)}
            suggestion={preview.suggestion} manualOptions={preview.manual_options} execution={preview.execution}
            blockingGaps={['尚无可执行方案', ...(execution?.gaps ?? [])]} />}
        </section>}

        {open && planning && planningGoal && source?.kind === 'goal' && (
          <GoalPlanning
            key={`${backendInstanceId}:${liveWorkspaceId}:${planningGoal.id}`}
            client={client} instanceId={backendInstanceId} workspaceId={liveWorkspaceId}
            goal={planningGoal} instruction={source.instruction} agent={planning.agent} plan={validPlan}
            onPlan={(next) => {
              setPlan(next);
              setExplicitConfirmed(false);
              if (next) setSelectedSuiteKey(`${next.suite_id}@${next.suite_revision}`);
            }}
            onBoardChanged={planning.onBoardChanged} onOpenQuestion={planning.onOpenQuestion}
          />
        )}

        {source?.kind === 'scratch' && source.draft ? (
          <section className="goal-start-section" aria-label="原始指令">
            <h4 className="goal-start-section-title">原始指令</h4>
            <p style={{ whiteSpace: 'pre-wrap', overflowWrap: 'anywhere' }}><ResourceText text={source.draft.objective} /></p>
            <div className="goal-start-field">
              <label htmlFor="goal-start-instruction-intent">任务意图</label>
              <select
                id="goal-start-instruction-intent"
                name="intent"
                required
                aria-describedby="goal-start-instruction-intent-help"
                value={instructionIntent}
                disabled={submitting || Boolean(uncertainCommand)}
                onChange={(event) => void loadPreview({ manualRefresh: true, intent: event.target.value })}
              >
                <option value="" disabled>选择意图标签</option>
                <option value="none">不设置意图</option>
                {INSTRUCTION_INTENTS.map(option => (
                  <option key={option.id} value={option.id}>{option.label}（{option.id}）</option>
                ))}
              </select>
              <div className="field-help" id="goal-start-instruction-intent-help">
                修复库存提醒等需要改源码的任务选「代码改动」。只查找库存实现时选「文件搜索」。
              </div>
            </div>
          </section>
        ) : null}
        {preview && !waitingForPlan ? (
          <>
            <section className="goal-start-section" aria-label="目标归属与绑定">
              <h4 className="goal-start-section-title">1. 目标归属与受信绑定</h4>
              <div className="goal-start-meta-grid">
                <div className="goal-start-meta-item">
                  <span className="goal-start-meta-label">工作空间身份</span>
                  <strong>
                    {preview.workspace?.label || preview.workspace?.workspace_id || '未固定'}
                  </strong>
                </div>
                <div className="goal-start-meta-item">
                  <span className="goal-start-meta-label">目标标题</span>
                  <strong>{preview.draft.title}</strong>
                </div>
              </div>
              <details open={!bindingValidation.valid}>
                <summary>查看绑定详情</summary>
                <div className="goal-start-meta-grid">
                  <div className="goal-start-meta-item">
                    <span className="goal-start-meta-label">后台实例</span>
                    <strong>{binding?.backendInstanceId || '未知'}</strong>
                  </div>
                  <div className="goal-start-meta-item">
                    <span className="goal-start-meta-label">配置修订</span>
                    <strong>{binding?.configRevision || '无'}</strong>
                  </div>
                  <div className="goal-start-meta-item">
                    <span className="goal-start-meta-label">工作空间标识</span>
                    <strong>{preview.workspace?.workspace_id || '未固定'}</strong>
                  </div>
                </div>
              </details>

              {source?.kind === 'goal' ? (
                <div className="goal-start-scope-box">
                  关联已有目标 <strong>{source.goal.title}</strong>（修订 r
                  {binding?.goalRevision ?? source.goal.revision}）。
                </div>
              ) : source?.kind === 'scratch' ? (
                <>
                  <div className="goal-start-scope-box">
                    {source.draft
                      ? '请选择议题、套件和执行配置，确认后启动。'
                      : '尚未创建目标：请选择归属议题或新建议题并显式选择客服套件；确认执行后才会创建持久目标。'}
                  </div>
                  <div style={{ marginTop: 10 }}>
                    <div className="goal-start-ownership-modes" role="radiogroup" aria-label="目标归属方式">
                      {topics.length > 0 ? (
                        <label>
                          <input
                            type="radio"
                            name="goal-ownership"
                            checked={ownershipMode === 'existing_topic'}
                            onChange={() => {
                              setOwnershipMode('existing_topic');
                              setExplicitConfirmed(false);
                              setSubmitError('');
                              clearCurrentUncertain();
                            }}
                          />
                          <span>在已有议题下新建目标</span>
                        </label>
                      ) : null}
                      <label>
                        <input
                          type="radio"
                          name="goal-ownership"
                          checked={ownershipMode === 'new_topic'}
                          onChange={() => {
                            setOwnershipMode('new_topic');
                            setExplicitConfirmed(false);
                            setSubmitError('');
                            clearCurrentUncertain();
                          }}
                        />
                        <span>新建议题并新建目标</span>
                      </label>
                    </div>
                    {ownershipMode === 'existing_topic' ? (
                      <div className="goal-start-field">
                        <label htmlFor="goal-start-topic-select-scratch">归属议题</label>
                        <select
                          id="goal-start-topic-select-scratch"
                          value={selectedTopicId}
                          onChange={(e) => {
                            setSelectedTopicId(e.target.value);
                            setExplicitConfirmed(false);
                            setSubmitError('');
                            clearCurrentUncertain();
                          }}
                        >
                          <option value="">请选择议题</option>
                          {topics.map((t) => (
                            <option key={t.id} value={t.id}>
                              {t.title} ({t.id})
                            </option>
                          ))}
                        </select>
                      </div>
                    ) : null}
                    {ownershipMode === 'new_topic' ? (
                      <div className="goal-start-field">
                        <label htmlFor="goal-start-topic-title-scratch">新建议题标题</label>
                        <input
                          id="goal-start-topic-title-scratch"
                          type="text"
                          value={newTopicTitle}
                          onChange={(e) => {
                            setNewTopicTitle(e.target.value);
                            setExplicitConfirmed(false);
                            setSubmitError('');
                            clearCurrentUncertain();
                          }}
                          placeholder="请输入新建议题标题"
                        />
                      </div>
                    ) : null}
                  </div>
                </>
              ) : (
                <div style={{ marginTop: 10 }}>
                  <div className="goal-start-ownership-modes" role="radiogroup" aria-label="目标归属方式">
                    {topics.length > 0 ? (
                      <label>
                        <input
                          type="radio"
                          name="goal-ownership"
                          checked={ownershipMode === 'existing_topic'}
                          onChange={() => {
                            setOwnershipMode('existing_topic');
                            setExplicitConfirmed(false);
                            setSubmitError('');
                            clearCurrentUncertain();
                          }}
                        />
                        <span>在已有议题下新建目标</span>
                      </label>
                    ) : null}
                    <label>
                      <input
                        type="radio"
                        name="goal-ownership"
                        checked={ownershipMode === 'new_topic'}
                        onChange={() => {
                          setOwnershipMode('new_topic');
                          setExplicitConfirmed(false);
                          setSubmitError('');
                          clearCurrentUncertain();
                        }}
                      />
                      <span>新建议题并新建目标</span>
                    </label>
                  </div>

                  {ownershipMode === 'existing_topic' ? (
                    <div className="goal-start-field">
                      <label htmlFor="goal-start-topic-select">归属议题</label>
                      <select
                        id="goal-start-topic-select"
                        value={selectedTopicId}
                        onChange={(e) => {
                          setSelectedTopicId(e.target.value);
                          setExplicitConfirmed(false);
                          setSubmitError('');
                          clearCurrentUncertain();
                        }}
                      >
                        <option value="">请选择议题</option>
                        {topics.map((t) => (
                          <option key={t.id} value={t.id}>
                            {t.title} ({t.id})
                          </option>
                        ))}
                      </select>
                    </div>
                  ) : null}

                  {ownershipMode === 'new_topic' ? (
                    <div className="goal-start-field">
                      <label htmlFor="goal-start-topic-title">新建议题标题</label>
                      <input
                        id="goal-start-topic-title"
                        type="text"
                        value={newTopicTitle}
                        onChange={(e) => {
                          setNewTopicTitle(e.target.value);
                          setExplicitConfirmed(false);
                          setSubmitError('');
                          clearCurrentUncertain();
                        }}
                        placeholder="请输入新建议题标题"
                      />
                    </div>
                  ) : null}
                </div>
              )}

              {!(planning && planningGoal && source?.kind === 'goal') && (
                <div className="goal-start-scope-box">
                  {source?.kind === 'goal' && <p><strong>原目标</strong> <ResourceText text={preview.draft.objective || '尚未记录目标正文。'} /></p>}
                  <strong>目标验收条件</strong>
                  <div><ResourceText text={preview.draft.acceptance?.length
                    ? preview.draft.acceptance.join('；')
                    : '尚未记录可观察的验收标准。'} /></div>
                </div>
              )}

              {offerAssertions.length > 0 ? (
                <div className="goal-start-scope-box" data-testid="goal-start-assertions">
                  <strong>核验方法与预期结果</strong>
                  <ul className="goal-offer-list">
                    {offerAssertions.map((item, idx) => (
                      <li key={`${idx}-${item.path}`} data-assertion-kind={item.kind}>
                        {formatGoalAssertion(item)}
                      </li>
                    ))}
                  </ul>
                  <div className="goal-offer-note">
                    文本检查只核对文件中的字面文本，不等于行为已验证；行为检查仅在隔离验收容器内调用导出，预览与确认前不执行项目代码；既有工程自定义检查会继续执行，新断言另行核对，不以旧检查通过替代；既有验收器是否支持 js_export_equals 需另行核实，不会用旧验收器冒充该行为检查。
                  </div>
                </div>
              ) : null}
            </section>

            <section className="goal-start-section" aria-label="预置套件选择">
              <h4 className="goal-start-section-title">{presalesEntry ? '已核对的售前流程' : '2. 显式选择预置套件'}</h4>
              {preview.scope && (
                <div className="goal-start-scope-box">
                  <div><strong>适用范围</strong><ResourceLinksDisabled><ModelResponse text={preview.scope.summary} /></ResourceLinksDisabled></div>
                  <div><strong>核验状态</strong><ResourceLinksDisabled><ModelResponse text={preview.scope.verification_summary} /></ResourceLinksDisabled></div>
                </div>
              )}
              <div className="goal-start-suite-list" role="radiogroup" aria-label="预置套件">
                {preview.manual_options.filter(option => !presalesEntry ||
                  (isCustomerServiceSuite(option.suite_id) && option.suite_revision === presalesEntry.revision)).map((opt) => {
                  const key = `${opt.suite_id}@${opt.suite_revision}`;
                  const checked = selectedSuiteKey === key;
                  const isReady = opt.status === 'ready';
                  return (
                    <label
                      key={key}
                      className={`goal-start-suite-option ${checked ? 'selected' : ''} ${!isReady ? 'unavailable' : ''}`}
                    >
                      <input
                        type="radio"
                        name="goal-start-suite"
                        value={key}
                        checked={checked}
                        disabled={Boolean(planningGoal?.suite) || Boolean(presalesEntry)}
                        onChange={() => {
                          setSelectedSuiteKey(key);
                          setExplicitConfirmed(false);
                          setSubmitError('');
                          clearCurrentUncertain();
                        }}
                      />
                      <div className="goal-start-suite-body">
                        <div className="goal-start-suite-head">
                          <strong>{opt.name}</strong>
                          <span className="goal-start-pill">{opt.suite_id}@{opt.suite_revision}</span>
                          <span className={`goal-start-pill ${isReady ? 'ready' : 'blocked'}`}>
                            {opt.status_label || opt.status}
                          </span>
                          {recommendedSuiteId === opt.suite_id ? (
                            <span className="goal-start-pill hint">{preview.scope?.status === 'planning_only' ? '候选参考' : '推荐参考'}</span>
                          ) : null}
                        </div>
                        <div>{sanitizePresalesUserText(opt.reason)}</div>
                        {opt.required?.length ? (
                          <div className="goal-offer-note">
                            所需能力：{opt.required.join('、')}
                          </div>
                        ) : null}
                        {opt.effects?.length ? (
                          <div className="goal-offer-note">
                            受控效果：{opt.effects.join('、')}
                          </div>
                        ) : null}
                      </div>
                    </label>
                  );
                })}
              </div>
              {planning && planningGoal && !planningGoal.suite && selectedSuite?.status === 'ready' && (
                <button className="btn" type="button" disabled={planning.selectingSuite}
                  onClick={() => void planning.onSelectSuite(selectedSuite.suite_id, selectedSuite.suite_revision, selectedSuite.reason)}>
                  为原目标选用此套件
                </button>
              )}
            </section>

            {selectedSuite && isCodingSuite(selectedSuite.suite_id) ? (
              <section className="goal-start-section" aria-label="编程套件执行配置">
                <h4 className="goal-start-section-title">3. 编程执行工程、档位与验收器</h4>

                {source?.kind === 'offer' && source.offer.agent_ref === CHAT_AGENT_REF_L3_MODEL ? (
                  <div className="goal-offer-note" data-testid="l3-l2-separation-note">
                    提案来源：L3 独立推理模型（l3-model）。下方须独立选择 L2 编程执行档位（mcode / Codex / Pi），绝不把顾问当成执行器。
                  </div>
                ) : null}

                {!execution?.available ? (
                  <div className="goal-start-banner error">
                    {execution?.reason || '当前未检测到可用的编程执行配置，无法执行。'}
                  </div>
                ) : null}

                {execution?.gaps?.length ? (
                  <div className="goal-start-banner warn" style={{ marginTop: 8 }}>
                    <strong>当前配置缺项：</strong>
                    <ul className="goal-offer-list">
                      {execution.gaps.map((gap, i) => (
                        <li key={`${i}-${gap}`}>{gap}</li>
                      ))}
                    </ul>
                  </div>
                ) : null}

                {executionPrefillNotice ? (
                  <div
                    className="goal-start-banner"
                    data-testid="goal-start-execution-prefill"
                    role="status"
                    style={{ marginTop: 8 }}
                  >
                    <div>{executionPrefillNotice}</div>
                    <button
                      type="button"
                      className="btn"
                      data-testid="goal-start-execution-prefill-clear"
                      style={{ marginTop: 8 }}
                      onClick={() => {
                        setSelectedProfileRef('');
                        setSelectedWorkspaceRef('');
                        setSelectedVerifierRef('');
                        setSelectedReadRefs([]);
                        setExecutionPrefillNotice('');
                        setExplicitConfirmed(false);
                        setSubmitError('');
                        clearCurrentUncertain();
                      }}
                    >
                      清除已带入配置
                    </button>
                  </div>
                ) : null}

                {!execution?.available ? (
                  <div className="goal-start-managed-prepare" data-testid="goal-start-managed-prepare">
                    <h5>本机执行服务预检（只读）</h5>
                    {managedPreflightLoading ? (
                      <div className="goal-offer-note">正在由受信宿主核对工程、基础 Agent 与准备计划...</div>
                    ) : null}
                    {managedPreflightError ? (
                      <div className="goal-start-banner error" role="alert">
                        <div>受信宿主预检失败：{managedPreflightError}</div>
                        <button type="button" className="btn" onClick={handleRetryPreflight}>
                          原地重试预检
                        </button>
                      </div>
                    ) : null}
                    {managedPreflight ? (
                      <>
                        <div className="goal-start-scope-box">
                          <div>
                            <strong>工程：</strong>
                            {preview.workspace?.label || managedPreflight.workspace_id || '未固定'}
                            {managedPreflight.workspace_id ? `（${managedPreflight.workspace_id}）` : ''}
                          </div>
                          <div>
                            <strong>持久化范围：</strong>
                            {managedPreflight.persistence_scope || '仅在当前用户私有数据目录登记，不改动工程源码目录。'}
                          </div>
                          <div>
                            <strong>将启动的本机服务：</strong>
                            本机受管共享后台（teda-backend，仅回环地址）
                            {managedPreflight.running
                              ? `（已在运行，实例 ${managedPreflight.instance_id || '未知'}）`
                              : '（准备后启动；预检阶段不会创建配置或进程）'}
                          </div>
                          <div>
                            <strong>基础 Agent 档位：</strong>
                            {managedPreflight.agent_label || managedPreflight.agent || '待选择'}
                            {managedPreflight.model ? ` · 模型 ${managedPreflight.model}` : ''}
                            {managedPreflight.isolation ? ` · 隔离 ${managedPreflight.isolation}` : ''}
                          </div>
                        </div>
                        <div className="goal-start-field">
                          <label htmlFor="goal-start-prepare-agent">选择本次准备使用的基础 Agent</label>
                          <select
                            id="goal-start-prepare-agent"
                            value={selectedPrepareAgent}
                            disabled={prepareBusy || managedPreflight.running}
                            onChange={(e) => {
                              prepareAgentTouchedRef.current = true;
                              setSelectedPrepareAgent(e.target.value);
                              setPrepareError('');
                            }}
                          >
                            <option value="">请选择基础 Agent 档位</option>
                            {(managedPreflight.candidates ?? []).map((candidate) => (
                              <option
                                key={candidate.agent}
                                value={candidate.agent}
                                disabled={!candidate.available}
                              >
                                {candidate.agent_label || candidate.agent} · {candidate.model || '模型未配置'}
                                {candidate.available ? '' : `（不可用：${candidate.reason || '本机未配置'}）`}
                              </option>
                            ))}
                          </select>
                        </div>
                        {managedPreflight.ready ? (
                          <div className="goal-start-banner">
                            {managedPreflight.reason || '准备计划已就绪。'}
                          </div>
                        ) : (
                          <div className="goal-start-banner warn">
                            <div>{managedPreflight.reason || '当前准备计划尚未就绪。'}</div>
                            {managedPreflight.missing_fields?.length ? (
                              <div>缺项：{managedPreflight.missing_fields.join('、')}</div>
                            ) : null}
                            {managedPreflight.remediation ? <div>{managedPreflight.remediation}</div> : null}
                          </div>
                        )}
                        {preparedSummary ? (
                          <div className="goal-offer-note">
                            已准备服务（实例 {preparedSummary.instance_id || '未知'}），等待连接并核对正式执行能力。
                          </div>
                        ) : null}
                        {prepareError ? (
                          <div className="goal-start-banner error" role="alert">
                            准备执行服务失败（原对话与草稿已保留）：{prepareError}
                          </div>
                        ) : null}
                        <div className="goal-start-prepare-actions">
                          {managedPreflight.running ? (
                            <button
                              type="button"
                              className="btn btn-primary"
                              disabled={!managedPreflight.ready || prepareBusy}
                              onClick={() => void handlePrepareAndConnect()}
                            >
                              {prepareBusy ? '正在连接...' : '连接执行服务并核对'}
                            </button>
                          ) : (
                            <button
                              type="button"
                              className="btn btn-primary"
                              disabled={
                                !managedPreflight.ready ||
                                !managedPreflight.plan_digest ||
                                prepareBusy ||
                                !selectedPrepareAgent
                              }
                              onClick={() => void handlePrepareAndConnect()}
                            >
                              {prepareBusy ? '正在准备服务...' : '准备执行服务并核对'}
                            </button>
                          )}
                          <button
                            type="button"
                            className="btn"
                            disabled={managedPreflightLoading || prepareBusy}
                            onClick={handleRetryPreflight}
                          >
                            重新预检
                          </button>
                        </div>
                        <div className="goal-offer-note">
                          准备服务不会提交目标、创建任务或触发审批与计费；选择下方的「确认执行」才会启动任务。
                        </div>
                      </>
                    ) : null}
                  </div>
                ) : null}

                <div className="goal-start-field">
                  <label htmlFor="goal-start-workspace">已登记工程（mcode / Codex 工程）</label>
                  <select
                    id="goal-start-workspace"
                    value={selectedWorkspaceRef}
                    onChange={(e) => {
                      setSelectedWorkspaceRef(e.target.value);
                      setExtraChecks(undefined);
                      setSelectedVerifierRef('');
                      setSelectedReadRefs([]);
                      setExecutionPrefillNotice('');
                      setExplicitConfirmed(false);
                      setSubmitError('');
                      clearCurrentUncertain();
                    }}
                  >
                    <option value="">请选择已登记工程</option>
                    {availableWorkspaces.map((ws) => (
                      <option key={ws.ref} value={ws.ref}>
                        {ws.label} ({ws.ref})
                      </option>
                    ))}
                  </select>
                </div>

                {checkWorkspace && selectedVerifierRef ? (
                  ownershipMode === 'existing_goal' ? (
                    <div className="goal-start-field">
                      <strong>原目标必验项</strong>
                      {requiredChecks.length ? <ul>{requiredChecks.map(check =>
                        <li key={check.id}>{check.label} · {check.scope}</li>)}</ul> :
                        <span>原目标尚无结构化必验项。</span>}
                      {missingMinimum.length ? <ul aria-label="所选档位缺少的必验项">{missingMinimum.map(check =>
                        <li key={check.id}>{check.label} · {check.scope}</li>)}</ul> : null}
                    </div>
                  ) : (
                    <RequiredChecksField workspaces={[checkWorkspace]} initial={[]} selected={requiredChecks}
                      locked={minChecks} disabled={submitting}
                      message={checkWorkspace.evidence_verifiers?.length ? undefined : '当前工程没有可选的已授权独立检查。'}
                      onChange={checks => {
                        setExtraChecks({ workspace: selectedWorkspaceRef, checks: checks.filter(check =>
                          !minChecks.some(item => sameScope(item, check))) });
                        setExplicitConfirmed(false);
                        clearCurrentUncertain();
                      }} />
                  )
                ) : null}

                <div className="goal-start-field">
                  <label htmlFor="goal-start-profile">执行档位（仅已核验可用档位可授权）</label>
                  <select
                    id="goal-start-profile"
                    value={selectedProfileRef}
                    onChange={(e) => {
                      setSelectedProfileRef(e.target.value);
                      setExecutionPrefillNotice('');
                      setExplicitConfirmed(false);
                      setSubmitError('');
                      clearCurrentUncertain();
                    }}
                  >
                    <option value="">请选择执行档位</option>
                    {(execution?.profiles ?? [])
                      .filter(
                        (p) =>
                          p.ref !== CHAT_AGENT_REF_L3_MODEL &&
                          p.agent !== CHAT_AGENT_REF_L3_MODEL,
                      )
                      .map((p) => (
                        <option key={p.ref} value={p.ref} disabled={!p.available}>
                          {p.label} · {p.agent} / {p.model}
                          {p.available
                            ? '（已核验可用）'
                            : `（不可用：${p.unavailable_reason || '未通过核验'}）`}
                        </option>
                      ))}
                  </select>
                </div>

                <div className="goal-start-field">
                  <label htmlFor="goal-start-verifier">独立验收器</label>
                  <select
                    id="goal-start-verifier"
                    value={selectedVerifierRef}
                    disabled={!selectedWorkspaceRef || verifiersForWorkspace.length === 0}
                    onChange={(e) => {
                      setSelectedVerifierRef(e.target.value);
                      setSelectedReadRefs([]);
                      setExecutionPrefillNotice('');
                      setExplicitConfirmed(false);
                      setSubmitError('');
                      clearCurrentUncertain();
                    }}
                  >
                    <option value="">
                      {!selectedWorkspaceRef
                        ? '请先选择已登记工程'
                        : verifiersForWorkspace.length === 0
                          ? '当前工程暂无后台绑定的独立验收器'
                          : '请选择独立验收器'}
                    </option>
                    {verifiersForWorkspace.map((combo) => (
                      <option key={combo.verifier_ref} value={combo.verifier_ref}>
                        {combo.verifier_label || combo.verifier_ref} ({combo.verifier_ref})
                      </option>
                    ))}
                  </select>
                </div>

                {selectedCombo?.read_only?.length ? (
                  <div className="goal-start-field">
                    <label>可选只读参考目录</label>
                    {selectedCombo.read_only.map((ro) => {
                      const checked = selectedReadRefs.includes(ro.ref);
                      return (
                        <label key={ro.ref} style={{ fontWeight: 400, display: 'flex', gap: 6 }}>
                          <input
                            type="checkbox"
                            checked={checked}
                            onChange={(e) => {
                              setSelectedReadRefs((prev) =>
                                e.target.checked
                                  ? [...prev, ro.ref]
                                  : prev.filter((item) => item !== ro.ref),
                              );
                              setExecutionPrefillNotice('');
                              setExplicitConfirmed(false);
                              setSubmitError('');
                              clearCurrentUncertain();
                            }}
                          />
                          <span>
                            {ro.label} ({ro.ref})
                          </span>
                        </label>
                      );
                    })}
                  </div>
                ) : null}

                <div className="goal-start-field">
                  <label htmlFor="goal-start-deadline-seconds">执行时限（秒，可选）</label>
                  <input
                    id="goal-start-deadline-seconds"
                    type="text"
                    inputMode="numeric"
                    placeholder="留空或 0 表示不设时限"
                    value={deadlineSecondsInput}
                    onChange={(e) => {
                      setDeadlineSecondsInput(e.target.value);
                      setExplicitConfirmed(false);
                      setSubmitError('');
                      clearCurrentUncertain();
                    }}
                  />
                  <div className="goal-offer-note" data-testid="goal-start-deadline-hint">
                    {explicitMaxDeadline > 0
                      ? `每次执行的期限（续跑/重派重新计时）；留空或 0 不设期限；后台显式上限 ${explicitMaxDeadline} 秒仅限制输入值。`
                      : '每次执行的期限（续跑/重派重新计时）；留空或 0 不设期限；当前无后台上限。'}
                  </div>
                  {parsedDeadline.error ? (
                    <div className="goal-start-banner error" role="alert" data-testid="goal-start-deadline-error">
                      {parsedDeadline.error}
                    </div>
                  ) : null}
                </div>

                <div className="goal-start-scope-box" data-testid="goal-start-scope-box">
                  {selectedCombo && <p>执行工程：{checkWorkspace?.label || selectedCombo.workspace_label || selectedWorkspaceRef}（{selectedWorkspaceRef}）</p>}
                  <div>
                    <strong>允许写入与检查范围：</strong>
                    {selectedCombo
                      ? selectedCombo.allowed_paths.length > 0
                        ? selectedCombo.allowed_paths.map(path => <span key={path}>{path}{' '}</span>)
                        : '仅受控执行副本内允许路径'
                      : '请先选择工程与验收器'}
                  </div>
                  {selectedCombo?.checks?.length ? <div>
                    <strong>验收检查名称：</strong> {selectedCombo.checks.join('、')}
                  </div> : null}
                  <div>
                    <strong>核验方法：</strong>
                    {offerAssertions.length > 0 ? '见上方结构化核验条件。' : selectedCombo ? '此组合尚未记录具体核验方法。' : '待选择验收器'}
                  </div>
                  <div>
                    <strong>网络与发送范围：</strong>
                    {selectedProfile
                      ? `${selectedProfile.network_mode || (selectedProfile.network ? '受限联网' : '无外网')} · 目标：${selectedProfile.destination || '无外部发送'}`
                      : '待选择执行档位'}
                  </div>
                  <div>
                    <strong>执行时限：</strong>
                    {parsedDeadline.error
                      ? '输入无效，请修正后再确认'
                      : parsedDeadline.value > 0
                        ? explicitMaxDeadline > 0
                          ? `每次执行 ${parsedDeadline.value} 秒（续跑/重派重新计时；后台显式上限 ${explicitMaxDeadline} 秒仅限制输入值）`
                          : `每次执行 ${parsedDeadline.value} 秒（续跑/重派重新计时；当前无后台上限）`
                        : explicitMaxDeadline > 0
                          ? `未设期限（留空不设期限；后台显式上限 ${explicitMaxDeadline} 秒仅限制输入值）`
                          : '未设期限（留空不设期限；当前无后台上限）'}
                  </div>
                  <div>
                    <strong>费用预估：</strong>
                    费用未知（执行前无法预估精确费用，受后台预算与审批策略约束）
                  </div>
                </div>
              </section>
            ) : null}

            {needsBudgetPreview && selectedProfileRef && selectedWorkspaceRef && selectedVerifierRef && (
              <section className="goal-start-section" aria-label="任务参考预算">
                <h4 className="goal-start-section-title">任务参考预算</h4>
                {currentBudget?.value ? <>
                  <PolicyRows snapshot={currentBudget.value} />
                  <GapList gaps={currentBudget.value.gaps} />
                  <ReferenceOnlyNote compact />
                </> : <p role="status">{currentBudget?.error || '正在核对参考预算…'}</p>}
                {currentBudget?.error && <button type="button" className="btn" onClick={() => setBudgetRetry(value => value + 1)}>
                  重新核对预算
                </button>}
              </section>
            )}

            {selectedSuite && isCustomerServiceSuite(selectedSuite.suite_id) ? (
              <section className="goal-start-section" aria-label="客服套件说明">
                <h4 className="goal-start-section-title">3. 客服套件：店铺资料状态与顾客条件</h4>
                <div className="goal-start-banner warn">
                  客服套件仅用于生成待人工审核草稿，不会作为编码任务执行，也不具备发送消息、建单或交易能力。
                </div>
                <div className="goal-start-scope-box">
                  <div>
                    <strong>当前状态：</strong>
                    {selectedSuite.status_label || selectedSuite.status}（{sanitizePresalesUserText(selectedSuite.reason)}）
                  </div>
                  <div>
                    <strong>费用预估：</strong>
                    费用未知（以实际调用为准）
                  </div>
                </div>
                {(() => {
                  const mats = preview.presales_materials ?? null;
                  const avail = inspectPresalesWorkflowMaterials(mats);
                  return (
                    <div className="goal-start-scope-box" data-testid="goal-start-presales-materials">
                      <div>
                        <strong>授权店铺 / 团队：</strong>
                        {mats?.store || '未确认'} / {mats?.team || '未确认'}
                      </div>
                      <div>
                        <strong>目录有效状态：</strong>
                        {mats ? `${mats.kind_label || mats.kind}${mats.synthetic ? '（合成演示，不可出稿）' : ''} · 修订 ${mats.revision || '无'}` : '尚未取得'}
                      </div>
                      <div>
                        <strong>可用范围：</strong>
                        {mats?.brands?.length ? mats.brands.join('、') : '未声明品牌'}
                        {mats?.expires_at ? ` · 有效至 ${mats.expires_at}` : ''}
                      </div>
                      {!avail.usable ? <div className="pw-field-error">{avail.reason}</div> : null}
                      {mats?.gaps?.length ? (
                        <div>资料缺口：{mats.gaps.map((g) => sanitizePresalesUserText(g)).join('；')}</div>
                      ) : null}
                    </div>
                  );
                })()}
                {(source?.kind === 'scratch' || (source?.kind === 'goal' && customerWords.trim())) && (
                  <PresalesLanguageInput words={customerWords} enabled={presalesForm.interpretObjective === true}
                    disabled={submitting}
                    onToggle={(enabled) => {
                      setPresalesForm({ ...presalesForm, interpretObjective: enabled });
                      setExplicitConfirmed(false);
                      clearCurrentUncertain();
                    }}
                    onWordsChange={source?.kind === 'scratch' && !source.draft ? (words) => {
                      setEnteredCustomerWords(words);
                      setExplicitConfirmed(false);
                      clearCurrentUncertain();
                    } : undefined} />
                )}
                {!presalesForm.interpretObjective && <PresalesDemandForm
                  form={presalesForm}
                  onChange={(next) => {
                    setPresalesForm(next);
                    setPresalesFormError('');
                    setExplicitConfirmed(false);
                    clearCurrentUncertain();
                  }}
                  materialsCurrency={preview.presales_materials?.currency}
                  compact
                  idPrefix="gsp"
                />}
                {!presalesForm.interpretObjective && preview.presales_demand?.missing?.length ? (
                  <div className="goal-start-banner warn" data-testid="goal-start-presales-missing">
                    未满足项：{describeMissing(preview.presales_demand.missing).join('、')}
                    。确认执行后将先向顾客询问这些条件，不会用演示数据替代。
                  </div>
                ) : null}
                {presalesFormError ? <div className="goal-start-banner error">{presalesFormError}</div> : null}
              </section>
            ) : null}

            {preview.notes?.length ? (
              <div className="goal-start-banner">
                {preview.notes.map((note, idx) => (
                  <div key={`${idx}-${note}`}>{sanitizePresalesUserText(note)}</div>
                ))}
              </div>
            ) : null}

            <ResourceSuggestionsSection
              resources={resolvePreviewResources(preview)}
              suggestion={preview.suggestion}
              manualOptions={preview.manual_options}
              execution={preview.execution}
              presalesMaterials={preview.presales_materials}
              isPresales={Boolean(selectedSuite && isCustomerServiceSuite(selectedSuite.suite_id))}
              adviserLabel={
                source?.kind === 'offer'
                  ? source.offer.agent_ref === CHAT_AGENT_REF_L3_MODEL
                    ? 'L3 独立推理模型（l3-model，与 L2 执行器独立）'
                    : source.offer.agent_ref || ''
                  : ''
              }
              blockingGaps={
                selectedSuite && isCustomerServiceSuite(selectedSuite.suite_id)
                  ? preview.presales_materials?.gaps ?? []
                  : execution?.gaps ?? []
              }
            />

            <label className="goal-start-confirm-box">
              <input
                type="checkbox"
                checked={explicitConfirmed}
                disabled={submitting}
                onChange={(e) => setExplicitConfirmed(e.target.checked)}
              />
              <span>
                我已核对目标内容、{hasInstruction ? '意图标签、' : ''}套件、工程、执行档位、允许文件与发送范围及验收条件，并授权本次执行。后续步骤仍需按其各自的权限确认。
              </span>
            </label>

            {!submitCheck.canSubmit && submitCheck.blockReason ? (
              <div className="goal-offer-note" role="status">
                当前不可提交：{submitCheck.blockReason}
              </div>
            ) : null}
          </>
        ) : null}
      </div>
    </NativeDialog>
  );
}
