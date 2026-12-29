import { useEffect, useId, useState } from 'react';
import { DeleteOutlined, PlusOutlined, ThunderboltOutlined } from '@ant-design/icons';
import type {
  BoardGoal,
  InteractionAction,
  InteractionActionParams,
  InteractionControlRef,
  InteractionDeliveryVerification,
  InteractionDriverStatus,
  InteractionGrant,
  InteractionOutcomeAssertion,
  InteractionTargetKind,
  InteractionTargetRef,
  InteractionTargetScopeRule,
} from '../api/types';
import { NativeDialog } from '../components/NativeDialog';
import {
  type DeliveryProposePreset,
  useInteractionDeliveryContext,
} from './interactionDeliveryContext';
import {
  actionLabel,
  ALL_INTERACTION_ACTIONS,
  ASSERTION_KIND_OPTIONS,
  CODING_PREVIEW_ALLOWED_ACTIONS,
  containsSecretOrCredential,
  deliveryStatusLabel,
  driverKindLabel,
  formatControlDisplay,
  formatScopeRuleDisplay,
  formatShortDigest,
  formatTargetDisplay,
  getSelectableDeliveriesForMode,
  isDisallowedCodingPreviewControl,
  isGrantActiveNow,
  isSensitiveControlInput,
  MAX_PROPOSAL_TTL_SECONDS,
  normalizeOrigin,
  requiredScopeForAction,
  scopeLabel,
  validateHttpUrl,
  validateRelativePreviewPath,
} from './interactionUtils';
import type { SubmitProposeInput } from './useInteractionController';

interface DraftAssertionRow {
  id: number;
  kind: string;
  controlId: string;
  expectedValue: string;
}

type ProposeFormMode = 'standard' | 'coding_preview' | 'presales_practice';

const SAFE_CONTROL_ROLE_OPTIONS = [
  { value: '', label: '未指定' },
  { value: 'textbox', label: '文本框（textbox）' },
  { value: 'button', label: '按钮（button）' },
  { value: 'checkbox', label: '复选框（checkbox）' },
  { value: 'link', label: '链接（link）' },
  { value: 'status', label: '状态文本（status）' },
  { value: 'region', label: '内容区域（region）' },
] as const;

export interface InteractionProposeDialogProps {
  open: boolean;
  goal: BoardGoal | null;
  drivers: InteractionDriverStatus[];
  grants: InteractionGrant[];
  defaultDriverId?: string;
  deliveryVerifications?: InteractionDeliveryVerification[];
  boundTargets?: InteractionTargetRef[];
  safeControls?: InteractionControlRef[];
  deliveryPreset?: DeliveryProposePreset | null;
  submitting: boolean;
  errorMessage: string;
  onClose: () => void;
  onSubmit: (input: SubmitProposeInput) => void;
}

/**
 * B14 T58 / B17 T63 结构化受控动作提案表单（禁止手写 JSON）：
 * - 保留普通独立动作，同时支持 coding_preview 与 presales_practice 真实交付核验；
 * - coding_preview 不接受用户 URL 冒充交付，仅传可信 delivery_id、delivery_version 与相对 preview_path；
 * - presales_practice 仅允许 input 到已授权 practice_window，前端不注入草稿正文与文本断言，严禁发送；
 * - 提交后仅生成冻结提案供单次审批，绝不直接触发执行。
 */
export function InteractionProposeDialog({
  open,
  goal,
  drivers,
  grants,
  defaultDriverId = '',
  deliveryVerifications: deliveryVerificationsProp,
  boundTargets: boundTargetsProp,
  safeControls: safeControlsProp,
  deliveryPreset: deliveryPresetProp,
  submitting,
  errorMessage,
  onClose,
  onSubmit,
}: InteractionProposeDialogProps) {
  const deliveryCtx = useInteractionDeliveryContext(goal?.id);
  const deliveryVerifications = deliveryVerificationsProp ?? deliveryCtx.deliveryVerifications;
  const boundTargets = boundTargetsProp ?? deliveryCtx.boundTargets;
  const observedSafeControls = safeControlsProp ?? deliveryCtx.safeControls;
  const activePreset =
    deliveryPresetProp !== undefined ? deliveryPresetProp : deliveryCtx.proposePreset;

  const usableDrivers = drivers.filter((d) => d.enabled && d.available);
  const codingDeliveries = getSelectableDeliveriesForMode(
    goal,
    deliveryVerifications,
    'coding_preview',
  );
  const presalesDeliveries = getSelectableDeliveriesForMode(
    goal,
    deliveryVerifications,
    'presales_practice',
  );
  const readyCodingDeliveries = codingDeliveries.filter(
    (d) => d.delivery_status === 'ready' && d.is_latest,
  );
  const readyPresalesDeliveries = presalesDeliveries.filter(
    (d) => d.delivery_status === 'ready' && d.is_latest,
  );

  const [proposeMode, setProposeMode] = useState<ProposeFormMode>('standard');
  const [driverId, setDriverId] = useState('');
  const [action, setAction] = useState<InteractionAction>('read');
  const [targetKind, setTargetKind] = useState<InteractionTargetKind>('site');

  // 交付绑定字段
  const [selectedDeliveryKey, setSelectedDeliveryKey] = useState('');
  const [previewPath, setPreviewPath] = useState('');

  // 站点目标字段（仅普通独立动作）
  const [siteUrl, setSiteUrl] = useState('');
  const [siteOrigin, setSiteOrigin] = useState('');
  const [contextId, setContextId] = useState('');

  // 窗口目标字段
  const [appId, setAppId] = useState('');
  const [windowId, setWindowId] = useState('');
  const [processId, setProcessId] = useState('');
  const [windowTitle, setWindowTitle] = useState('');

  // 控件字段
  const [controlId, setControlId] = useState('');
  const [controlRole, setControlRole] = useState('');
  const [controlLabel, setControlLabel] = useState('');
  const [controlLocator, setControlLocator] = useState('');

  // 动作封闭参数
  const [inputText, setInputText] = useState('');
  const [clearFirst, setClearFirst] = useState(true);
  const [navigateUrl, setNavigateUrl] = useState('');
  const [readAttribute, setReadAttribute] = useState('');
  const [regionX, setRegionX] = useState('');
  const [regionY, setRegionY] = useState('');
  const [regionW, setRegionW] = useState('');
  const [regionH, setRegionH] = useState('');

  // 预期结果与断言
  const [expectedSummary, setExpectedSummary] = useState('');
  const [assertions, setAssertions] = useState<DraftAssertionRow[]>([]);
  const [nextAssertId, setNextAssertId] = useState(1);

  // 可选高级绑定
  const [obsId, setObsId] = useState('');
  const [obsRev, setObsRev] = useState('');
  const [obsDigest, setObsDigest] = useState('');
  const [runId, setRunId] = useState('');
  const [stepId, setStepId] = useState('');
  const [timeoutMs, setTimeoutMs] = useState('');
  const [ttlSeconds, setTtlSeconds] = useState('300');

  const [localError, setLocalError] = useState('');

  const modeGroupName = useId();
  const deliverySelectId = useId();
  const previewPathId = useId();
  const driverSelectId = useId();
  const actionSelectId = useId();
  const targetKindId = useId();
  const siteUrlId = useId();
  const siteOriginId = useId();
  const contextIdInput = useId();
  const appIdInput = useId();
  const windowIdInput = useId();
  const pidInput = useId();
  const windowTitleInput = useId();
  const controlIdInput = useId();
  const controlRoleId = useId();
  const controlLabelId = useId();
  const controlLocatorId = useId();
  const inputTextId = useId();
  const navigateUrlId = useId();
  const readAttrId = useId();
  const expectedSummaryId = useId();
  const ttlId = useId();

  const presetKey = activePreset
    ? `${activePreset.mode}:${activePreset.deliveryId}:${activePreset.deliveryVersion}:${activePreset.previewPath ?? ''}:${activePreset.action ?? ''}:${activePreset.control?.control_id ?? ''}`
    : '';

  const activePracticeRules: Array<{ grantId: string; driverId: string; rule: InteractionTargetScopeRule }> = [];
  for (const g of grants) {
    if (!isGrantActiveNow(g) || !g.scopes.includes('interact')) continue;
    for (const r of g.allowed_targets) {
      if (r.kind === 'window' && r.practice_window) {
        activePracticeRules.push({ grantId: g.grant_id, driverId: g.driver_id, rule: r });
      }
    }
  }
  const boundWindowTargets = boundTargets.filter((t) => t.kind === 'window');

  useEffect(() => {
    if (!open) return;

    const nextMode: ProposeFormMode = activePreset?.mode ?? 'standard';
    let preferred =
      usableDrivers.find((d) => d.id === (activePreset?.driverId || defaultDriverId)) ?? null;
    if (!preferred && nextMode === 'coding_preview') {
      preferred = usableDrivers.find((d) => d.kind === 'browser') ?? null;
    }
    if (!preferred && nextMode === 'presales_practice') {
      preferred = usableDrivers.find((d) => d.kind === 'desktop') ?? null;
    }
    if (!preferred) {
      preferred = usableDrivers[0] ?? null;
    }

    const nextDriverId = preferred?.id ?? '';
    const allowedActionsForMode =
      nextMode === 'coding_preview'
        ? CODING_PREVIEW_ALLOWED_ACTIONS.filter((a) => preferred?.actions?.includes(a))
        : nextMode === 'presales_practice'
          ? (['input'] as InteractionAction[]).filter((a) => preferred?.actions?.includes(a))
          : ALL_INTERACTION_ACTIONS.filter((a) => preferred?.actions?.includes(a));

    const nextAction: InteractionAction =
      nextMode === 'presales_practice'
        ? 'input'
        : activePreset?.action && allowedActionsForMode.includes(activePreset.action)
          ? activePreset.action
          : allowedActionsForMode[0] ?? 'read';

    const nextKind: InteractionTargetKind =
      nextMode === 'coding_preview'
        ? 'site'
        : nextMode === 'presales_practice'
          ? 'window'
          : preferred?.kind === 'desktop'
            ? 'window'
            : 'site';

    setProposeMode(nextMode);
    setDriverId(nextDriverId);
    setAction(nextAction);
    setTargetKind(nextKind);

    if (nextMode === 'coding_preview') {
      const targetDelivery =
        (activePreset
          ? codingDeliveries.find(
              (d) =>
                d.delivery_id === activePreset.deliveryId &&
                d.delivery_version === activePreset.deliveryVersion,
            )
          : null) ??
        readyCodingDeliveries[0] ??
        codingDeliveries[0] ??
        null;
      setSelectedDeliveryKey(
        targetDelivery ? `${targetDelivery.delivery_id}@${targetDelivery.delivery_version}` : '',
      );
      setPreviewPath(activePreset?.previewPath ?? '');
    } else if (nextMode === 'presales_practice') {
      const targetDelivery =
        (activePreset
          ? presalesDeliveries.find(
              (d) =>
                d.delivery_id === activePreset.deliveryId &&
                d.delivery_version === activePreset.deliveryVersion,
            )
          : null) ??
        readyPresalesDeliveries[0] ??
        presalesDeliveries[0] ??
        null;
      setSelectedDeliveryKey(
        targetDelivery ? `${targetDelivery.delivery_id}@${targetDelivery.delivery_version}` : '',
      );
      setPreviewPath('');
    } else {
      setSelectedDeliveryKey('');
      setPreviewPath('');
    }

    setSiteUrl('');
    setSiteOrigin('');
    setContextId('');

    if (nextMode === 'presales_practice') {
      const matchingPractice = activePracticeRules.find((item) => item.driverId === nextDriverId) ?? activePracticeRules[0];
      const matchingBound = boundWindowTargets[0];
      if (matchingPractice) {
        setAppId(matchingPractice.rule.app_id ?? '');
        setWindowId(matchingPractice.rule.window_id ?? matchingBound?.window_id ?? '');
        setProcessId(
          matchingPractice.rule.process_id && matchingPractice.rule.process_id > 0
            ? String(matchingPractice.rule.process_id)
            : matchingBound?.process_id && matchingBound.process_id > 0
              ? String(matchingBound.process_id)
              : '',
        );
        setWindowTitle(
          matchingPractice.rule.window_title_prefix ?? matchingBound?.window_title ?? '',
        );
      } else if (matchingBound) {
        setAppId(matchingBound.app_id ?? '');
        setWindowId(matchingBound.window_id ?? '');
        setProcessId(
          matchingBound.process_id && matchingBound.process_id > 0
            ? String(matchingBound.process_id)
            : '',
        );
        setWindowTitle(matchingBound.window_title ?? '');
      } else {
        setAppId('');
        setWindowId('');
        setProcessId('');
        setWindowTitle('');
      }
    } else {
      setAppId('');
      setWindowId('');
      setProcessId('');
      setWindowTitle('');
    }

    setControlId(activePreset?.control?.control_id ?? '');
    setControlRole(activePreset?.control?.role ?? '');
    setControlLabel(activePreset?.control?.label ?? '');
    setControlLocator(activePreset?.control?.locator ?? '');
    setInputText('');
    setClearFirst(true);
    setNavigateUrl('');
    setReadAttribute('');
    setRegionX('');
    setRegionY('');
    setRegionW('');
    setRegionH('');
    setExpectedSummary(
      nextMode === 'coding_preview'
        ? '在独立副本预览中核验当前交付效果'
        : nextMode === 'presales_practice'
          ? '仅将获准单店有效客服草稿的对客正文填入已授权练习窗口（不发送）'
          : '',
    );
    setAssertions([]);
    setNextAssertId(1);
    setObsId('');
    setObsRev('');
    setObsDigest('');
    setRunId(goal?.current_task?.run_id ?? '');
    setStepId('');
    setTimeoutMs('');
    setTtlSeconds('300');
    setLocalError('');
  }, [open, defaultDriverId, goal?.id, drivers.length, presetKey]);

  const effectiveDrivers =
    proposeMode === 'coding_preview'
      ? usableDrivers.filter((d) => d.kind === 'browser' || d.kind === 'synthetic')
      : proposeMode === 'presales_practice'
        ? usableDrivers.filter((d) => d.kind === 'desktop' || d.kind === 'synthetic')
        : usableDrivers;
  const activeDriver =
    effectiveDrivers.find((d) => d.id === driverId) ?? effectiveDrivers[0] ?? null;

  const supportedActions: InteractionAction[] =
    proposeMode === 'coding_preview'
      ? CODING_PREVIEW_ALLOWED_ACTIONS.filter((a) => activeDriver?.actions?.includes(a))
      : proposeMode === 'presales_practice'
        ? (['input'] as InteractionAction[]).filter((a) => activeDriver?.actions?.includes(a))
        : ALL_INTERACTION_ACTIONS.filter((a) => activeDriver?.actions?.includes(a));

  const effectiveAction: InteractionAction =
    proposeMode === 'presales_practice' ? 'input' : action;
  const reqScope = requiredScopeForAction(effectiveAction);

  const activeDriverGrants = grants.filter(
    (g) => g.driver_id === (activeDriver?.id ?? driverId) && isGrantActiveNow(g),
  );
  const hasMatchingScopeGrant = Boolean(
    reqScope &&
      activeDriverGrants.some((g) => {
        if (!g.scopes.includes(reqScope)) return false;
        if (proposeMode === 'presales_practice') {
          return g.allowed_targets.some((r) => r.kind === 'window' && Boolean(r.practice_window));
        }
        return true;
      }),
  );

  const modeDeliveries =
    proposeMode === 'coding_preview'
      ? codingDeliveries
      : proposeMode === 'presales_practice'
        ? presalesDeliveries
        : [];
  const selectedDelivery =
    modeDeliveries.find((d) => `${d.delivery_id}@${d.delivery_version}` === selectedDeliveryKey) ??
    null;

  const usableObservedControls = observedSafeControls.filter((c) => {
    if (isSensitiveControlInput(c)) return false;
    if (proposeMode === 'coding_preview' && isDisallowedCodingPreviewControl(c)) return false;
    return Boolean(c.control_id || c.locator);
  });

  const handleModeChange = (nextMode: ProposeFormMode) => {
    setProposeMode(nextMode);
    setLocalError('');

    if (nextMode === 'coding_preview') {
      const drv =
        usableDrivers.find((d) => d.id === driverId && (d.kind === 'browser' || d.kind === 'synthetic')) ??
        usableDrivers.find((d) => d.kind === 'browser') ??
        usableDrivers[0] ??
        null;
      if (drv) setDriverId(drv.id);
      setTargetKind('site');
      const allowed = CODING_PREVIEW_ALLOWED_ACTIONS.filter((a) => drv?.actions?.includes(a));
      if (!allowed.includes(action)) {
        setAction(allowed[0] ?? 'read');
      }
      const def = readyCodingDeliveries[0] ?? codingDeliveries[0] ?? null;
      setSelectedDeliveryKey(def ? `${def.delivery_id}@${def.delivery_version}` : '');
      setSiteUrl('');
      setSiteOrigin('');
      if (!expectedSummary.trim()) {
        setExpectedSummary('在独立副本预览中核验当前交付效果');
      }
    } else if (nextMode === 'presales_practice') {
      const drv =
        usableDrivers.find((d) => d.id === driverId && (d.kind === 'desktop' || d.kind === 'synthetic')) ??
        usableDrivers.find((d) => d.kind === 'desktop') ??
        usableDrivers[0] ??
        null;
      if (drv) setDriverId(drv.id);
      setTargetKind('window');
      setAction('input');
      const def = readyPresalesDeliveries[0] ?? presalesDeliveries[0] ?? null;
      setSelectedDeliveryKey(def ? `${def.delivery_id}@${def.delivery_version}` : '');
      setPreviewPath('');
      setInputText('');
      setAssertions([]);
      if (!expectedSummary.trim()) {
        setExpectedSummary('仅将获准单店有效客服草稿的对客正文填入已授权练习窗口（不发送）');
      }
      const practice = activePracticeRules.find((r) => !drv || r.driverId === drv.id) ?? activePracticeRules[0];
      if (practice) {
        setAppId(practice.rule.app_id ?? '');
        setWindowId(practice.rule.window_id ?? '');
        if (practice.rule.process_id && practice.rule.process_id > 0) {
          setProcessId(String(practice.rule.process_id));
        }
        if (practice.rule.window_title_prefix) {
          setWindowTitle(practice.rule.window_title_prefix);
        }
      }
    } else {
      setSelectedDeliveryKey('');
      setPreviewPath('');
    }
  };

  const handleDriverChange = (nextId: string) => {
    setDriverId(nextId);
    const drv = usableDrivers.find((d) => d.id === nextId) ?? null;
    if (proposeMode === 'presales_practice') {
      setAction('input');
      setTargetKind('window');
    } else if (proposeMode === 'coding_preview') {
      const nextSupported = CODING_PREVIEW_ALLOWED_ACTIONS.filter((a) => drv?.actions?.includes(a));
      if (nextSupported.length > 0 && !nextSupported.includes(action)) {
        setAction(nextSupported[0]);
      }
      setTargetKind('site');
    } else {
      const nextSupported = ALL_INTERACTION_ACTIONS.filter((a) => drv?.actions?.includes(a));
      if (nextSupported.length > 0 && !nextSupported.includes(action)) {
        setAction(nextSupported[0]);
      }
      if (drv?.kind === 'desktop') {
        setTargetKind('window');
      } else if (drv?.kind === 'browser') {
        setTargetKind('site');
      }
    }
    setLocalError('');
  };

  const handlePrefillFromGrant = (grant: InteractionGrant) => {
    const firstRule =
      proposeMode === 'presales_practice'
        ? grant.allowed_targets.find((r) => r.kind === 'window' && r.practice_window) ??
          grant.allowed_targets[0]
        : grant.allowed_targets[0];
    if (!firstRule) return;
    if (firstRule.kind === 'site' && proposeMode === 'standard') {
      setTargetKind('site');
      if (firstRule.site_origin) {
        setSiteOrigin(firstRule.site_origin);
        const path = firstRule.path_prefix || '/';
        setSiteUrl(`${firstRule.site_origin}${path}`);
      }
    } else if (firstRule.kind === 'window') {
      setTargetKind('window');
      if (firstRule.app_id) setAppId(firstRule.app_id);
      if (firstRule.window_id) setWindowId(firstRule.window_id);
      if (firstRule.process_id && firstRule.process_id > 0) {
        setProcessId(String(firstRule.process_id));
      }
      if (firstRule.window_title_prefix) setWindowTitle(firstRule.window_title_prefix);
    }
    setLocalError('');
  };

  const handleApplyPracticeWindowRule = (rule: InteractionTargetScopeRule) => {
    setTargetKind('window');
    if (rule.app_id) setAppId(rule.app_id);
    if (rule.window_id) setWindowId(rule.window_id);
    if (rule.process_id && rule.process_id > 0) setProcessId(String(rule.process_id));
    if (rule.window_title_prefix) setWindowTitle(rule.window_title_prefix);
    setLocalError('');
  };

  const handleApplyBoundWindow = (bt: InteractionTargetRef) => {
    setTargetKind('window');
    if (bt.app_id) setAppId(bt.app_id);
    if (bt.window_id) setWindowId(bt.window_id);
    if (bt.process_id && bt.process_id > 0) setProcessId(String(bt.process_id));
    if (bt.window_title) setWindowTitle(bt.window_title);
    setLocalError('');
  };

  const handlePickObservedControl = (ctrl: InteractionControlRef) => {
    setControlId(ctrl.control_id ?? '');
    setControlRole(ctrl.role ?? '');
    setControlLabel(ctrl.label ?? '');
    setControlLocator(ctrl.locator ?? (ctrl.control_id ? `#${ctrl.control_id}` : ''));
    setLocalError('');
  };

  const addAssertion = () => {
    setAssertions((prev) => [
      ...prev,
      {
        id: nextAssertId,
        kind: 'control_text_equals',
        controlId: controlId.trim(),
        expectedValue: '',
      },
    ]);
    setNextAssertId((n) => n + 1);
  };

  const updateAssertion = (id: number, patch: Partial<DraftAssertionRow>) => {
    setAssertions((prev) => prev.map((row) => (row.id === id ? { ...row, ...patch } : row)));
    setLocalError('');
  };

  const removeAssertion = (id: number) => {
    setAssertions((prev) => prev.filter((row) => row.id !== id));
  };

  const needsControl =
    proposeMode === 'presales_practice' ||
    effectiveAction === 'click' ||
    effectiveAction === 'input';
  const showControlSection =
    proposeMode === 'presales_practice' ||
    effectiveAction === 'click' ||
    effectiveAction === 'input' ||
    effectiveAction === 'read' ||
    effectiveAction === 'verify';

  const handleExplicitSubmit = () => {
    if (!goal || !activeDriver) {
      setLocalError('当前没有可用驱动，无法发起动作提案。');
      return;
    }

    // 0. 校验交付绑定（coding_preview / presales_practice）
    let deliveryVerify: SubmitProposeInput['deliveryVerify'];
    if (proposeMode === 'coding_preview' || proposeMode === 'presales_practice') {
      if (!selectedDelivery) {
        setLocalError('请明确选择要核验的目标交付（必须绑定 delivery_id 与 delivery_version）。');
        return;
      }
      if (selectedDelivery.delivery_status === 'withdrawn') {
        setLocalError(
          `交付 ${selectedDelivery.delivery_id} v${selectedDelivery.delivery_version} 已撤回，禁止发起核验提案。`,
        );
        return;
      }
      if (selectedDelivery.delivery_status !== 'ready' || !selectedDelivery.is_latest) {
        setLocalError(
          `交付 ${selectedDelivery.delivery_id} v${selectedDelivery.delivery_version} 已过时或非最新有效交付，禁止核验旧版本。`,
        );
        return;
      }
      if (proposeMode === 'coding_preview') {
        if (!CODING_PREVIEW_ALLOWED_ACTIONS.includes(effectiveAction)) {
          setLocalError('编程交付预览核验仅允许只读、核验、局部截图、定向输入或点击动作。');
          return;
        }
        const pathCheck = validateRelativePreviewPath(previewPath);
        if (!pathCheck.valid) {
          setLocalError(pathCheck.error || '相对预览路径非法。');
          return;
        }
        deliveryVerify = {
          mode: 'coding_preview',
          delivery_id: selectedDelivery.delivery_id,
          delivery_version: selectedDelivery.delivery_version,
          preview_path: pathCheck.value || undefined,
        };
      } else {
        deliveryVerify = {
          mode: 'presales_practice',
          delivery_id: selectedDelivery.delivery_id,
          delivery_version: selectedDelivery.delivery_version,
        };
      }
    }

    if (proposeMode === 'standard' && effectiveAction === 'navigate' && targetKind !== 'site') {
      setLocalError('站内导航动作仅适用于浏览器站点目标。');
      return;
    }

    // 1. 构造并校验目标对象
    const effectiveTargetKind: InteractionTargetKind =
      proposeMode === 'coding_preview'
        ? 'site'
        : proposeMode === 'presales_practice'
          ? 'window'
          : targetKind;

    const target: InteractionTargetRef = { kind: effectiveTargetKind };
    if (contextId.trim()) target.context_id = contextId.trim();

    if (proposeMode === 'coding_preview') {
      // coding_preview 端上绝不接受用户 URL 或站点来源冒充交付，只传 { kind: 'site' } 由服务端派生
    } else if (effectiveTargetKind === 'site') {
      if (!siteUrl.trim() && !siteOrigin.trim()) {
        setLocalError('站点目标必须填写目标页面地址或站点来源。');
        return;
      }
      if (siteUrl.trim()) {
        if (containsSecretOrCredential(siteUrl)) {
          setLocalError('目标页面地址疑似包含凭据或敏感查询参数，已拦截。');
          return;
        }
        const parsed = validateHttpUrl(siteUrl);
        if (!parsed) {
          setLocalError('目标页面地址必须为合法的 http:// 或 https:// 地址。');
          return;
        }
        target.url = parsed.normalizedUrl;
        target.site_origin = parsed.origin;
      }
      if (siteOrigin.trim()) {
        const origin = normalizeOrigin(siteOrigin);
        if (!origin) {
          setLocalError('站点来源必须为合法的 http:// 或 https:// 来源。');
          return;
        }
        if (target.site_origin && target.site_origin !== origin) {
          setLocalError('填写的站点来源与目标页面地址来源不一致。');
          return;
        }
        target.site_origin = origin;
      }
    } else {
      const cleanAppId = appId.trim();
      const cleanWindowId = windowId.trim();
      if (!cleanAppId || cleanAppId === '*') {
        setLocalError('窗口目标必须填写明确的应用标识（app_id）。');
        return;
      }
      if (!cleanWindowId || cleanWindowId === '*') {
        setLocalError('窗口目标必须填写明确的窗口编号（window_id）。');
        return;
      }
      if (containsSecretOrCredential(windowTitle) || containsSecretOrCredential(cleanAppId)) {
        setLocalError('窗口目标字段疑似包含凭据或密钥，已拦截。');
        return;
      }
      target.app_id = cleanAppId;
      target.window_id = cleanWindowId;
      if (processId.trim()) {
        const pid = Number(processId.trim());
        if (!Number.isInteger(pid) || pid <= 0) {
          setLocalError('进程号 PID 必须为正整数。');
          return;
        }
        target.process_id = pid;
      }
      if (windowTitle.trim()) target.window_title = windowTitle.trim();
    }

    if (obsId.trim() || obsRev.trim() || obsDigest.trim()) {
      target.observation_ref = {
        observation_id: obsId.trim() || undefined,
        revision: obsRev.trim() || undefined,
        digest: obsDigest.trim() || undefined,
      };
    }

    // 2. 构造并校验定向控件（拦截密码框/敏感控件；coding_preview 额外拦截外链/提交/发送控件）
    let control: InteractionControlRef | undefined;
    if (
      showControlSection &&
      (controlId.trim() || controlRole || controlLabel.trim() || controlLocator.trim())
    ) {
      control = {
        control_id: controlId.trim() || undefined,
        role: controlRole || undefined,
        label: controlLabel.trim() || undefined,
        locator: controlLocator.trim() || undefined,
      };
      if (isSensitiveControlInput(control)) {
        setLocalError('禁止对密码框、口令框或敏感控件发起网页受控动作提案。');
        return;
      }
      if (
        proposeMode === 'coding_preview' &&
        (effectiveAction === 'input' || effectiveAction === 'click') &&
        isDisallowedCodingPreviewControl(control)
      ) {
        setLocalError('编程交付预览禁止点击外链或触发提交/发送类控件。');
        return;
      }
    }
    if (needsControl) {
      if (proposeMode === 'coding_preview') {
        if (!control?.control_id && !control?.locator) {
          setLocalError(
            `${actionLabel(effectiveAction)}必须绑定明确的控件编号（control_id）或定位符（locator），禁止盲点或盲打。`,
          );
          return;
        }
      } else if (!control?.control_id) {
        setLocalError(
          `${actionLabel(effectiveAction)}必须绑定明确的控件编号（control_id），禁止盲点或盲打。`,
        );
        return;
      }
    }

    // 3. 构造封闭参数（拦截敏感文本与全屏；presales_practice 严禁前端注入正文）
    const params: InteractionActionParams = {};
    if (proposeMode === 'presales_practice') {
      params.clear_first = clearFirst;
    } else if (effectiveAction === 'input') {
      if (!inputText) {
        setLocalError('输入动作必须填写非敏感输入文本。');
        return;
      }
      if (containsSecretOrCredential(inputText)) {
        setLocalError('输入文本疑似包含密码、令牌或密钥特征，网页受控通道已拦截，绝不提交密钥。');
        return;
      }
      params.text = inputText;
      params.clear_first = clearFirst;
    } else if (effectiveAction === 'navigate') {
      if (!navigateUrl.trim()) {
        setLocalError('站内导航必须填写目标跳转地址。');
        return;
      }
      if (containsSecretOrCredential(navigateUrl)) {
        setLocalError('跳转地址疑似包含凭据或敏感参数，已拦截。');
        return;
      }
      const parsedNav = validateHttpUrl(navigateUrl);
      if (!parsedNav) {
        setLocalError('跳转地址必须为合法的 http:// 或 https:// 地址。');
        return;
      }
      params.url = parsedNav.normalizedUrl;
    } else if (effectiveAction === 'read' || effectiveAction === 'verify') {
      if (readAttribute.trim()) params.attribute = readAttribute.trim();
    } else if (effectiveAction === 'screenshot') {
      const anyRegion = Boolean(regionX.trim() || regionY.trim() || regionW.trim() || regionH.trim());
      if (anyRegion) {
        const x = Number(regionX);
        const y = Number(regionY);
        const width = Number(regionW);
        const height = Number(regionH);
        if (
          !Number.isInteger(x) ||
          !Number.isInteger(y) ||
          !Number.isInteger(width) ||
          !Number.isInteger(height) ||
          x < 0 ||
          y < 0 ||
          width <= 0 ||
          height <= 0
        ) {
          setLocalError('局部截图区域坐标须为非负整数且宽高须为正整数。');
          return;
        }
        params.region = { x, y, width, height };
      }
    }

    if (timeoutMs.trim()) {
      const parsedTimeout = Number(timeoutMs.trim());
      if (!Number.isInteger(parsedTimeout) || parsedTimeout <= 0) {
        setLocalError('超时时间（毫秒）必须为正整数。');
        return;
      }
      params.timeout_ms = parsedTimeout;
    }

    let parsedTtl: number | undefined;
    if (ttlSeconds.trim()) {
      const n = Number(ttlSeconds.trim());
      if (!Number.isInteger(n) || n <= 0 || n > MAX_PROPOSAL_TTL_SECONDS) {
        setLocalError(`提案有效期须在 1 至 ${MAX_PROPOSAL_TTL_SECONDS} 秒之间（最长 30 分钟）。`);
        return;
      }
      parsedTtl = n;
    }

    // 4. 校验预期结果与结构化断言
    const cleanSummary = expectedSummary.trim();
    if (!cleanSummary) {
      setLocalError('请填写预期影响说明（供人工审批与执行后核验使用）。');
      return;
    }
    if (containsSecretOrCredential(cleanSummary)) {
      setLocalError('预期影响说明疑似包含凭据或密钥，已拦截。');
      return;
    }

    const builtAssertions: InteractionOutcomeAssertion[] = [];
    if (proposeMode !== 'presales_practice') {
      for (let i = 0; i < assertions.length; i += 1) {
        const row = assertions[i];
        if (!row.expectedValue.trim()) {
          setLocalError(`第 ${i + 1} 条预期断言缺少期望值。`);
          return;
        }
        if (containsSecretOrCredential(row.expectedValue)) {
          setLocalError(`第 ${i + 1} 条预期断言疑似包含凭据或密钥，已拦截。`);
          return;
        }
        builtAssertions.push({
          id: `assert-${i + 1}`,
          kind: row.kind,
          control_id: row.controlId.trim() || undefined,
          expected_value: row.expectedValue.trim(),
        });
      }
    }

    setLocalError('');
    onSubmit({
      driverId: activeDriver.id,
      driverVersion: activeDriver.version,
      action: effectiveAction,
      target,
      control,
      params,
      expected: {
        summary: cleanSummary,
        assertions: builtAssertions.length > 0 ? builtAssertions : undefined,
      },
      runId: runId.trim() || undefined,
      stepId: stepId.trim() || undefined,
      ttlSeconds: parsedTtl,
      deliveryVerify,
    });
  };

  const effectiveError = localError || errorMessage;
  const showModeSelector =
    codingDeliveries.length > 0 ||
    presalesDeliveries.length > 0 ||
    activePreset !== null;
  const safeControlRolesForMode =
    proposeMode === 'coding_preview'
      ? SAFE_CONTROL_ROLE_OPTIONS.filter((opt) => opt.value !== 'link')
      : SAFE_CONTROL_ROLE_OPTIONS;

  return (
    <NativeDialog
      open={open}
      title={
        proposeMode === 'coding_preview'
          ? '新建编程交付预览核验提案'
          : proposeMode === 'presales_practice'
            ? '新建客服草稿练习窗口填充提案'
            : '新建受控动作提案'
      }
      onClose={onClose}
      size="wide"
      closeLabel="关闭"
      footer={
        <>
          <button type="button" className="btn" onClick={onClose}>
            取消
          </button>
          <button
            type="button"
            className="btn btn-primary"
            disabled={submitting || !activeDriver || !goal}
            onClick={handleExplicitSubmit}
          >
            <ThunderboltOutlined aria-hidden="true" />
            <span>{submitting ? '提交提案中...' : '提交结构化提案（不执行）'}</span>
          </button>
        </>
      }
    >
      <form className="t55-dialog-stack" onSubmit={(e) => e.preventDefault()}>
        <div className="field-help">
          本表单按封闭结构提交提案并冻结预览，绝不会直接调用驱动；生成提案后仍须在当前目标下经人工单次审批。
        </div>

        {showModeSelector ? (
          <fieldset className="t55-choice-fieldset" disabled={submitting}>
            <legend className="field-label">提案来源与核验模式</legend>
            <div className="t55-option-list">
              <label className={`t55-option-card${proposeMode === 'standard' ? ' is-selected' : ''}`}>
                <input
                  type="radio"
                  name={modeGroupName}
                  value="standard"
                  checked={proposeMode === 'standard'}
                  onChange={() => handleModeChange('standard')}
                  onKeyDown={(e) => {
                    if (e.key === 'Enter') e.preventDefault();
                  }}
                />
                <span className="t55-option-content">
                  <span className="t55-option-title">普通独立动作（不绑定套件交付）</span>
                  <span className="t55-option-desc">
                    保留普通受控浏览器/桌面动作路径，不附加 DeliveryVerify。
                  </span>
                </span>
              </label>

              {codingDeliveries.length > 0 || activePreset?.mode === 'coding_preview' ? (
                <label
                  className={`t55-option-card${proposeMode === 'coding_preview' ? ' is-selected' : ''}`}
                >
                  <input
                    type="radio"
                    name={modeGroupName}
                    value="coding_preview"
                    checked={proposeMode === 'coding_preview'}
                    onChange={() => handleModeChange('coding_preview')}
                    onKeyDown={(e) => {
                      if (e.key === 'Enter') e.preventDefault();
                    }}
                  />
                  <span className="t55-option-content">
                    <span className="t55-option-title">编程交付预览核验（coding_preview）</span>
                    <span className="t55-option-desc">
                      按授权在独立副本中核验页面内容，不接受外部地址。
                    </span>
                  </span>
                </label>
              ) : null}

              {presalesDeliveries.length > 0 || activePreset?.mode === 'presales_practice' ? (
                <label
                  className={`t55-option-card${proposeMode === 'presales_practice' ? ' is-selected' : ''}`}
                >
                  <input
                    type="radio"
                    name={modeGroupName}
                    value="presales_practice"
                    checked={proposeMode === 'presales_practice'}
                    onChange={() => handleModeChange('presales_practice')}
                    onKeyDown={(e) => {
                      if (e.key === 'Enter') e.preventDefault();
                    }}
                  />
                  <span className="t55-option-content">
                    <span className="t55-option-title">客服草稿填入练习窗口（presales_practice）</span>
                    <span className="t55-option-desc">
                      仅由服务端提取获准单店对客正文填入已授权练习窗口，严禁发送、不带内部依据、不记录正文。
                    </span>
                  </span>
                </label>
              ) : null}
            </div>
          </fieldset>
        ) : null}

        {proposeMode !== 'standard' ? (
          <section className="ix-rule-box" aria-label="绑定目标交付版本">
            <div className="field-group" style={{ marginBottom: 0 }}>
              <label htmlFor={deliverySelectId} className="field-label">
                关联交付与版本（delivery_id + delivery_version）*
              </label>
              <select
                id={deliverySelectId}
                className="select-input"
                value={selectedDeliveryKey}
                disabled={submitting || modeDeliveries.length === 0}
                onChange={(e) => {
                  setSelectedDeliveryKey(e.target.value);
                  setLocalError('');
                }}
              >
                {modeDeliveries.length === 0 ? (
                  <option value="">当前目标暂无可核验交付</option>
                ) : (
                  modeDeliveries.map((d) => {
                    const key = `${d.delivery_id}@${d.delivery_version}`;
                    return (
                      <option key={key} value={key}>
                        {d.delivery_id} · v{d.delivery_version}（
                        {deliveryStatusLabel(d.delivery_status)}
                        {d.is_latest ? ' · 最新' : ' · 旧版禁止核验'}
                        {d.store ? ` · 单店 ${d.store}` : ''}）
                      </option>
                    );
                  })
                )}
              </select>
            </div>

            {selectedDelivery ? (
              <div className="field-help">
                交付 <span className="mono">{selectedDelivery.delivery_id}</span> · 版本{' '}
                <span className="mono">v{selectedDelivery.delivery_version}</span> · 原套件状态{' '}
                <strong>{deliveryStatusLabel(selectedDelivery.delivery_status)}</strong>
                {selectedDelivery.patch_digest
                  ? ` · 补丁 ${formatShortDigest(selectedDelivery.patch_digest)}`
                  : ''}
                {selectedDelivery.store ? ` · 获准单店 ${selectedDelivery.store}` : ''}
              </div>
            ) : null}

            {proposeMode === 'coding_preview' ? (
              <div className="field-group" style={{ marginBottom: 0 }}>
                <label htmlFor={previewPathId} className="field-label">
                  独立副本相对预览路径（preview_path，可选）
                </label>
                <input
                  id={previewPathId}
                  type="text"
                  className="text-input"
                  value={previewPath}
                  disabled={submitting}
                  onChange={(e) => {
                    setPreviewPath(e.target.value);
                    if (localError) setLocalError('');
                  }}
                  placeholder="例如：product-card.html（留空由服务端自动定位）"
                />
                <div className="field-help">
                  预览地址由服务端从当前冻结补丁的独立副本派生，端上不接受用户填写 URL 冒充交付。
                </div>
              </div>
            ) : null}
          </section>
        ) : null}

        <div className="ix-form-grid">
          <div className="field-group" style={{ marginBottom: 0 }}>
            <label htmlFor={driverSelectId} className="field-label">
              目标驱动 *
            </label>
            <select
              id={driverSelectId}
              className="select-input"
              value={activeDriver?.id ?? ''}
              disabled={submitting || effectiveDrivers.length === 0}
              onChange={(e) => handleDriverChange(e.target.value)}
            >
              {effectiveDrivers.map((d) => (
                <option key={d.id} value={d.id}>
                  {d.title || d.id}（{driverKindLabel(d.kind)} · v{d.version}）
                </option>
              ))}
            </select>
          </div>

          <div className="field-group" style={{ marginBottom: 0 }}>
            <label htmlFor={actionSelectId} className="field-label">
              受控动作类型 *
            </label>
            <select
              id={actionSelectId}
              className="select-input"
              value={effectiveAction}
              disabled={
                submitting ||
                supportedActions.length === 0 ||
                proposeMode === 'presales_practice'
              }
              onChange={(e) => {
                setAction(e.target.value as InteractionAction);
                setLocalError('');
              }}
            >
              {supportedActions.map((a) => {
                const sc = requiredScopeForAction(a);
                return (
                  <option key={a} value={a}>
                    {proposeMode === 'presales_practice'
                      ? '定向填入对客正文（input · 严禁发送）'
                      : `${actionLabel(a)}（需「${sc ? scopeLabel(sc) : '-'}」权限）`}
                  </option>
                );
              })}
            </select>
          </div>
        </div>

        {proposeMode === 'presales_practice' ? (
          activePracticeRules.length > 0 ? (
            <div className="ix-inline-row">
              <span className="field-help">
                已授予练习窗口（practice_window）权限，点击直接绑定具体练习窗口：
              </span>
              <div className="ix-btn-row">
                {activePracticeRules.map((item, idx) => (
                  <button
                    key={`${item.grantId}-${idx}`}
                    type="button"
                    className="btn btn-sm btn-soft"
                    disabled={submitting}
                    onClick={() => handleApplyPracticeWindowRule(item.rule)}
                  >
                    选用：{formatScopeRuleDisplay(item.rule)}
                  </button>
                ))}
              </div>
            </div>
          ) : (
            <div className="status-banner warn" role="status">
              当前目标尚未授予带 <strong>practice_window=true</strong> 的本地练习窗口交互权限，
              未授权具体练习窗口无法填入客服草稿。请先为具体练习窗口授权。
            </div>
          )
        ) : activeDriverGrants.length > 0 ? (
          <div className="ix-inline-row">
            <span className="field-help">
              {hasMatchingScopeGrant
                ? `当前目标已具备「${reqScope ? scopeLabel(reqScope) : '-'}」有效授权${proposeMode === 'standard' ? '，可快速复用授权范围：' : '。'}`
                : `提示：当前有效授权尚未覆盖「${reqScope ? scopeLabel(reqScope) : '-'}」，生成提案后须先补授权才能批准。`}
            </span>
            {proposeMode === 'standard' ? (
              <button
                type="button"
                className="btn btn-sm"
                disabled={submitting}
                onClick={() => handlePrefillFromGrant(activeDriverGrants[0])}
              >
                填入已授权范围
              </button>
            ) : null}
          </div>
        ) : (
          <div className="status-banner warn" role="status">
            {proposeMode === 'coding_preview'
              ? '请先通过「授权交付预览」选择操作范围，再批准执行。'
              : '当前目标尚未对该驱动授予有效范围；你仍可先生成冻结预览提案，但在授予对应范围前将无法批准执行。'}
          </div>
        )}

        {/* 目标对象 */}
        {proposeMode === 'coding_preview' ? (
          <section className="ix-rule-box" aria-label="受控独立副本预览目标">
            <span className="field-label">目标对象（服务端锁定独立副本预览）</span>
            <div className="field-help">
              目标类型已锁定为受控站点（<span className="mono">site</span>
              ），真实预览来源与页面路径完全由服务端根据冻结补丁独立副本实时解析，端上不提供自定义 URL 输入框，严禁外部网址冒充交付。
            </div>
          </section>
        ) : (
          <section className="ix-rule-box" aria-label="目标站点或窗口">
            <div className="ix-compact-head">
              <span className="field-label">
                {proposeMode === 'presales_practice'
                  ? '已授权本地练习窗口（PracticeWindow）'
                  : '目标对象'}
              </span>
              {proposeMode === 'standard' ? (
                <select
                  id={targetKindId}
                  aria-label="目标对象类型"
                  className="select-input"
                  style={{ width: 'auto' }}
                  value={targetKind}
                  disabled={submitting}
                  onChange={(e) => setTargetKind(e.target.value as InteractionTargetKind)}
                >
                  <option value="site">浏览器站点（site）</option>
                  <option value="window">桌面应用窗口（window）</option>
                </select>
              ) : (
                <span className="badge accent">已锁定练习窗口（window）</span>
              )}
            </div>

            {proposeMode === 'standard' && targetKind === 'site' ? (
              <div className="ix-form-grid">
                <div className="field-group" style={{ marginBottom: 0 }}>
                  <label htmlFor={siteUrlId} className="field-label">
                    目标页面地址（URL）*
                  </label>
                  <input
                    id={siteUrlId}
                    type="text"
                    className="text-input"
                    value={siteUrl}
                    disabled={submitting}
                    onChange={(e) => setSiteUrl(e.target.value)}
                    placeholder="例如：http://127.0.0.1:4173/catalog/item"
                  />
                </div>
                <div className="field-group" style={{ marginBottom: 0 }}>
                  <label htmlFor={siteOriginId} className="field-label">
                    站点来源（可选，默认按 URL 推导）
                  </label>
                  <input
                    id={siteOriginId}
                    type="text"
                    className="text-input"
                    value={siteOrigin}
                    disabled={submitting}
                    onChange={(e) => setSiteOrigin(e.target.value)}
                    placeholder="例如：http://127.0.0.1:4173"
                  />
                </div>
                <div className="field-group" style={{ marginBottom: 0 }}>
                  <label htmlFor={contextIdInput} className="field-label">
                    隔离上下文编号（可选）
                  </label>
                  <input
                    id={contextIdInput}
                    type="text"
                    className="text-input"
                    value={contextId}
                    disabled={submitting}
                    onChange={(e) => setContextId(e.target.value)}
                    placeholder="例如：ctx-goal-1"
                  />
                </div>
              </div>
            ) : (
              <>
                {boundWindowTargets.length > 0 ? (
                  <div className="ix-inline-row">
                    <span className="field-help">当前进程已绑定受信窗口：</span>
                    <div className="ix-btn-row">
                      {boundWindowTargets.map((bt, idx) => (
                        <button
                          key={`${bt.app_id || ''}:${bt.window_id || idx}`}
                          type="button"
                          className="btn btn-sm"
                          disabled={submitting}
                          onClick={() => handleApplyBoundWindow(bt)}
                        >
                          {formatTargetDisplay(bt)}
                        </button>
                      ))}
                    </div>
                  </div>
                ) : null}

                <div className="ix-form-grid">
                  <div className="field-group" style={{ marginBottom: 0 }}>
                    <label htmlFor={appIdInput} className="field-label">
                      应用标识（app_id）*
                    </label>
                    <input
                      id={appIdInput}
                      type="text"
                      className="text-input"
                      value={appId}
                      disabled={submitting}
                      onChange={(e) => setAppId(e.target.value)}
                      placeholder="例如：org.teda.draftpad"
                    />
                  </div>
                  <div className="field-group" style={{ marginBottom: 0 }}>
                    <label htmlFor={windowIdInput} className="field-label">
                      窗口编号（window_id）*
                    </label>
                    <input
                      id={windowIdInput}
                      type="text"
                      className="text-input"
                      value={windowId}
                      disabled={submitting}
                      onChange={(e) => setWindowId(e.target.value)}
                      placeholder="例如：win-draft-1"
                    />
                  </div>
                  <div className="field-group" style={{ marginBottom: 0 }}>
                    <label htmlFor={pidInput} className="field-label">
                      进程号 PID（可选）
                    </label>
                    <input
                      id={pidInput}
                      type="number"
                      min={1}
                      className="text-input"
                      value={processId}
                      disabled={submitting}
                      onChange={(e) => setProcessId(e.target.value)}
                      placeholder="例如：4321"
                    />
                  </div>
                  <div className="field-group" style={{ marginBottom: 0 }}>
                    <label htmlFor={windowTitleInput} className="field-label">
                      窗口标题（可选）
                    </label>
                    <input
                      id={windowTitleInput}
                      type="text"
                      className="text-input"
                      value={windowTitle}
                      disabled={submitting}
                      onChange={(e) => setWindowTitle(e.target.value)}
                      placeholder="例如：客服练习窗口"
                    />
                  </div>
                </div>
              </>
            )}
          </section>
        )}

        {/* 定向控件 */}
        {showControlSection ? (
          <section className="ix-rule-box" aria-label="定向控件引用">
            <span className="field-label">
              定向控件
              {needsControl
                ? proposeMode === 'coding_preview'
                  ? '（输入与点击必须绑定明确受信控件，禁止外链/提交/发送控件）'
                  : '（点击与输入必须指定控件编号）'
                : '（可选）'}
            </span>

            {usableObservedControls.length > 0 ? (
              <div className="ix-inline-row">
                <span className="field-help">选用已观察到的受信控件：</span>
                <div className="ix-btn-row">
                  {usableObservedControls.map((ctrl, idx) => (
                    <button
                      key={`${ctrl.control_id || ''}:${ctrl.locator || idx}`}
                      type="button"
                      className="btn btn-sm btn-soft"
                      disabled={submitting}
                      onClick={() => handlePickObservedControl(ctrl)}
                    >
                      {formatControlDisplay(ctrl)}
                    </button>
                  ))}
                </div>
              </div>
            ) : null}

            <div className="ix-form-grid">
              <div className="field-group" style={{ marginBottom: 0 }}>
                <label htmlFor={controlIdInput} className="field-label">
                  控件编号（control_id）{needsControl ? ' *' : ''}
                </label>
                <input
                  id={controlIdInput}
                  type="text"
                  className="text-input"
                  value={controlId}
                  disabled={submitting}
                  onChange={(e) => setControlId(e.target.value)}
                  placeholder={
                    proposeMode === 'coding_preview'
                      ? '例如：stock / check / result'
                      : proposeMode === 'presales_practice'
                        ? '例如：reply-editor'
                        : '例如：qty-input / check-btn'
                  }
                />
              </div>
              <div className="field-group" style={{ marginBottom: 0 }}>
                <label htmlFor={controlRoleId} className="field-label">
                  控件角色（禁止密码/敏感控件）
                </label>
                <select
                  id={controlRoleId}
                  className="select-input"
                  value={controlRole}
                  disabled={submitting}
                  onChange={(e) => setControlRole(e.target.value)}
                >
                  {safeControlRolesForMode.map((opt) => (
                    <option key={opt.value} value={opt.value}>
                      {opt.label}
                    </option>
                  ))}
                </select>
              </div>
              <div className="field-group" style={{ marginBottom: 0 }}>
                <label htmlFor={controlLabelId} className="field-label">
                  控件名称（可选）
                </label>
                <input
                  id={controlLabelId}
                  type="text"
                  className="text-input"
                  value={controlLabel}
                  disabled={submitting}
                  onChange={(e) => setControlLabel(e.target.value)}
                  placeholder="例如：库存数量输入框"
                />
              </div>
              <div className="field-group" style={{ marginBottom: 0 }}>
                <label htmlFor={controlLocatorId} className="field-label">
                  定位描述（可选）
                </label>
                <input
                  id={controlLocatorId}
                  type="text"
                  className="text-input"
                  value={controlLocator}
                  disabled={submitting}
                  onChange={(e) => setControlLocator(e.target.value)}
                  placeholder="例如：#stock 或 #check"
                />
              </div>
            </div>
          </section>
        ) : null}

        {/* 动作专属参数 */}
        {proposeMode === 'presales_practice' ? (
          <section className="ix-rule-box" aria-label="客服草稿对客正文保护声明">
            <div className="field-help">
              <strong>对客正文由服务端受控注入：</strong>
              后台将实时复核当前获准单店的有效客服草稿，仅提取对客正文填入上述练习窗口输入控件；
              前端不注入正文、不附带内部依据、严禁点击发送，且脱敏证据不记录正文。
            </div>
            <label className="ix-checkbox-row">
              <input
                type="checkbox"
                checked={clearFirst}
                disabled={submitting}
                onChange={(e) => setClearFirst(e.target.checked)}
                onKeyDown={(e) => {
                  if (e.key === 'Enter') e.preventDefault();
                }}
              />
              <span>填入前先清空该练习窗口输入框原有内容（clear_first）</span>
            </label>
          </section>
        ) : effectiveAction === 'input' ? (
          <section className="ix-rule-box" aria-label="非敏感输入参数">
            <div className="field-group" style={{ marginBottom: 0 }}>
              <label htmlFor={inputTextId} className="field-label">
                非敏感输入文本 *（严禁输入密码、令牌或密钥）
              </label>
              <input
                id={inputTextId}
                type="text"
                className="text-input"
                value={inputText}
                disabled={submitting}
                onChange={(e) => setInputText(e.target.value)}
                placeholder={
                  proposeMode === 'coding_preview'
                    ? '例如：4 或 5'
                    : '例如：4 或 合成草稿测试内容'
                }
              />
            </div>
            <label className="ix-checkbox-row">
              <input
                type="checkbox"
                checked={clearFirst}
                disabled={submitting}
                onChange={(e) => setClearFirst(e.target.checked)}
                onKeyDown={(e) => {
                  if (e.key === 'Enter') e.preventDefault();
                }}
              />
              <span>输入前先清空该控件原有内容（clear_first）</span>
            </label>
          </section>
        ) : null}

        {proposeMode === 'standard' && effectiveAction === 'navigate' ? (
          <section className="ix-rule-box" aria-label="站内导航参数">
            <div className="field-group" style={{ marginBottom: 0 }}>
              <label htmlFor={navigateUrlId} className="field-label">
                目标跳转地址（须在已授权站点范围内）*
              </label>
              <input
                id={navigateUrlId}
                type="text"
                className="text-input"
                value={navigateUrl}
                disabled={submitting}
                onChange={(e) => setNavigateUrl(e.target.value)}
                placeholder="例如：http://127.0.0.1:4173/catalog/detail"
              />
            </div>
          </section>
        ) : null}

        {effectiveAction === 'read' || effectiveAction === 'verify' ? (
          <section className="ix-rule-box" aria-label="读取参数">
            <div className="field-group" style={{ marginBottom: 0 }}>
              <label htmlFor={readAttrId} className="field-label">
                读取属性名（可选）
              </label>
              <input
                id={readAttrId}
                type="text"
                className="text-input"
                value={readAttribute}
                disabled={submitting}
                onChange={(e) => setReadAttribute(e.target.value)}
                placeholder="例如：text / value"
              />
            </div>
          </section>
        ) : null}

        {effectiveAction === 'screenshot' ? (
          <section className="ix-rule-box" aria-label="局部截图区域">
            <span className="field-label">局部截图区域（可选；仅限目标范围内，禁止全屏）</span>
            <div className="ix-form-grid">
              <input
                type="number"
                min={0}
                aria-label="区域 X 坐标"
                className="text-input"
                value={regionX}
                disabled={submitting}
                onChange={(e) => setRegionX(e.target.value)}
                placeholder="X（如 0）"
              />
              <input
                type="number"
                min={0}
                aria-label="区域 Y 坐标"
                className="text-input"
                value={regionY}
                disabled={submitting}
                onChange={(e) => setRegionY(e.target.value)}
                placeholder="Y（如 0）"
              />
              <input
                type="number"
                min={1}
                aria-label="区域宽度"
                className="text-input"
                value={regionW}
                disabled={submitting}
                onChange={(e) => setRegionW(e.target.value)}
                placeholder="宽（如 640）"
              />
              <input
                type="number"
                min={1}
                aria-label="区域高度"
                className="text-input"
                value={regionH}
                disabled={submitting}
                onChange={(e) => setRegionH(e.target.value)}
                placeholder="高（如 360）"
              />
            </div>
          </section>
        ) : null}

        {/* 预期影响与断言 */}
        <section className="ix-rule-box" aria-label="预期影响与核验断言">
          <div className="field-group" style={{ marginBottom: 0 }}>
            <label htmlFor={expectedSummaryId} className="field-label">
              预期影响说明 *
            </label>
            <input
              id={expectedSummaryId}
              type="text"
              className="text-input"
              value={expectedSummary}
              disabled={submitting}
              onChange={(e) => setExpectedSummary(e.target.value)}
              placeholder="例如：填入 4 并点击核验后，状态标签显示 low"
            />
          </div>

          {proposeMode === 'coding_preview' ? (
            <div className="field-help">
              提示：单次读取成功仅确认页面可访问，不代表整份业务结果已通过；请在点击/核验步骤添加预期断言以核对全部边界值（例如库存 4→low、库存 5→ok）。
            </div>
          ) : null}

          {proposeMode === 'presales_practice' ? (
            <div className="field-help">
              安全约束：客服练习窗口提案由服务端自动附加窗口焦点与控件可编辑断言，禁止前端注入文本断言以防正文泄漏。
            </div>
          ) : (
            <>
              <div className="ix-subhead">
                <span>结构化预期断言（可选，供执行后自动核验）</span>
                <button
                  type="button"
                  className="btn btn-sm"
                  disabled={submitting}
                  onClick={addAssertion}
                >
                  <PlusOutlined aria-hidden="true" />
                  <span>添加断言</span>
                </button>
              </div>

              {assertions.map((row, idx) => (
                <div key={row.id} className="ix-compact-item">
                  <div className="ix-compact-head">
                    <span className="field-label">断言 #{idx + 1}</span>
                    <button
                      type="button"
                      className="btn btn-ghost btn-sm"
                      disabled={submitting}
                      onClick={() => removeAssertion(row.id)}
                    >
                      <DeleteOutlined aria-hidden="true" />
                      <span>移除</span>
                    </button>
                  </div>
                  <div className="ix-form-grid">
                    <select
                      aria-label={`断言 ${idx + 1} 类型`}
                      className="select-input"
                      value={row.kind}
                      disabled={submitting}
                      onChange={(e) => updateAssertion(row.id, { kind: e.target.value })}
                    >
                      {ASSERTION_KIND_OPTIONS.map((opt) => (
                        <option key={opt.value} value={opt.value}>
                          {opt.label}
                        </option>
                      ))}
                    </select>
                    <input
                      type="text"
                      aria-label={`断言 ${idx + 1} 控件编号`}
                      className="text-input"
                      value={row.controlId}
                      disabled={submitting}
                      onChange={(e) => updateAssertion(row.id, { controlId: e.target.value })}
                      placeholder="控件编号（如 result）"
                    />
                  </div>
                  <input
                    type="text"
                    aria-label={`断言 ${idx + 1} 期望值`}
                    className="text-input"
                    value={row.expectedValue}
                    disabled={submitting}
                    onChange={(e) => updateAssertion(row.id, { expectedValue: e.target.value })}
                    placeholder="期望值（如 low 或 ok）"
                  />
                </div>
              ))}
            </>
          )}
        </section>

        <details className="t55-source-details">
          <summary>可选绑定：前置观察修订、步骤标识与有效期</summary>
          <div className="t55-source-body">
            <div className="ix-form-grid">
              <input
                type="text"
                aria-label="前置观察编号"
                className="text-input"
                value={obsId}
                disabled={submitting}
                onChange={(e) => setObsId(e.target.value)}
                placeholder="observation_id"
              />
              <input
                type="text"
                aria-label="前置观察修订"
                className="text-input"
                value={obsRev}
                disabled={submitting}
                onChange={(e) => setObsRev(e.target.value)}
                placeholder="observation revision"
              />
              <input
                type="text"
                aria-label="前置观察摘要"
                className="text-input"
                value={obsDigest}
                disabled={submitting}
                onChange={(e) => setObsDigest(e.target.value)}
                placeholder="observation digest"
              />
              <input
                type="text"
                aria-label="关联运行编号"
                className="text-input"
                value={runId}
                disabled={submitting}
                onChange={(e) => setRunId(e.target.value)}
                placeholder="run_id"
              />
              <input
                type="text"
                aria-label="关联步骤编号"
                className="text-input"
                value={stepId}
                disabled={submitting}
                onChange={(e) => setStepId(e.target.value)}
                placeholder="step_id"
              />
              <input
                type="number"
                min={1}
                aria-label="执行超时毫秒"
                className="text-input"
                value={timeoutMs}
                disabled={submitting}
                onChange={(e) => setTimeoutMs(e.target.value)}
                placeholder="timeout_ms"
              />
            </div>
            <div className="field-group" style={{ marginBottom: 0 }}>
              <label htmlFor={ttlId} className="field-label">
                提案有效期（秒，最长 1800）
              </label>
              <input
                id={ttlId}
                type="number"
                min={1}
                max={MAX_PROPOSAL_TTL_SECONDS}
                className="text-input"
                value={ttlSeconds}
                disabled={submitting}
                onChange={(e) => setTtlSeconds(e.target.value)}
              />
            </div>
          </div>
        </details>

        {effectiveError ? (
          <div className="status-banner error" role="alert" aria-live="assertive">
            {effectiveError}
          </div>
        ) : null}
      </form>
    </NativeDialog>
  );
}
