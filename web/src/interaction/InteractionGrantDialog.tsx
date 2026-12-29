import { useEffect, useId, useState } from 'react';
import { DeleteOutlined, KeyOutlined, PlusOutlined } from '@ant-design/icons';
import type {
  BoardGoal,
  InteractionDeliveryVerification,
  InteractionDriverStatus,
  InteractionGrant,
  InteractionScope,
  InteractionTargetKind,
  InteractionTargetRef,
  InteractionTargetScopeRule,
} from '../api/types';
import { NativeDialog } from '../components/NativeDialog';
import {
  type DeliveryGrantPreset,
  useInteractionDeliveryContext,
} from './interactionDeliveryContext';
import {
  ALL_INTERACTION_SCOPES,
  containsSecretOrCredential,
  deliveryStatusLabel,
  driverKindLabel,
  formatScopeRuleDisplay,
  formatShortDigest,
  formatTargetDisplay,
  formatTimestamp,
  getSelectableDeliveriesForMode,
  MAX_GRANT_TTL_SECONDS,
  normalizeOrigin,
  scopeDescription,
  scopeLabel,
  validateRelativePreviewPath,
} from './interactionUtils';
import type { SubmitGrantInput } from './useInteractionController';

interface DraftScopeRule {
  id: number;
  kind: InteractionTargetKind;
  siteOrigin: string;
  pathPrefix: string;
  appId: string;
  windowId: string;
  processId: string;
  windowTitlePrefix: string;
  practiceWindow: boolean;
}

type GrantFormMode = 'standard' | 'coding_preview';

function defaultKindForDriver(driver?: InteractionDriverStatus | null): InteractionTargetKind {
  if (driver?.kind === 'desktop') return 'window';
  return 'site';
}

function createEmptyRule(
  id: number,
  kind: InteractionTargetKind,
  practiceWindow = false,
): DraftScopeRule {
  return {
    id,
    kind,
    siteOrigin: '',
    pathPrefix: '',
    appId: '',
    windowId: '',
    processId: '',
    windowTitlePrefix: '',
    practiceWindow: kind === 'window' && practiceWindow,
  };
}

export interface InteractionGrantDialogProps {
  open: boolean;
  goal: BoardGoal | null;
  drivers: InteractionDriverStatus[];
  defaultDriverId?: string;
  deliveryVerifications?: InteractionDeliveryVerification[];
  boundTargets?: InteractionTargetRef[];
  deliveryPreset?: DeliveryGrantPreset | null;
  submitting: boolean;
  errorMessage: string;
  onClose: () => void;
  onSubmit: (input: SubmitGrantInput) => void;
}

export function InteractionGrantDialog({
  open,
  goal,
  drivers,
  defaultDriverId = '',
  deliveryVerifications: deliveryVerificationsProp,
  boundTargets: boundTargetsProp,
  deliveryPreset: deliveryPresetProp,
  submitting,
  errorMessage,
  onClose,
  onSubmit,
}: InteractionGrantDialogProps) {
  const deliveryCtx = useInteractionDeliveryContext(goal?.id);
  const deliveryVerifications = deliveryVerificationsProp ?? deliveryCtx.deliveryVerifications;
  const boundTargets = boundTargetsProp ?? deliveryCtx.boundTargets;
  const activePreset = deliveryPresetProp !== undefined ? deliveryPresetProp : deliveryCtx.grantPreset;

  const usableDrivers = drivers.filter((d) => d.enabled && d.available);
  const codingDeliveries = getSelectableDeliveriesForMode(
    goal,
    deliveryVerifications,
    'coding_preview',
  );
  const readyCodingDeliveries = codingDeliveries.filter(
    (d) => d.delivery_status === 'ready' && d.is_latest,
  );
  const boundWindowTargets = boundTargets.filter((t) => t.kind === 'window');

  const [grantMode, setGrantMode] = useState<GrantFormMode>('standard');
  const [driverId, setDriverId] = useState('');
  const [selectedScopes, setSelectedScopes] = useState<InteractionScope[]>([]);
  const [rules, setRules] = useState<DraftScopeRule[]>([createEmptyRule(1, 'site')]);
  const [selectedDeliveryKey, setSelectedDeliveryKey] = useState('');
  const [previewPath, setPreviewPath] = useState('');
  const [ttlSeconds, setTtlSeconds] = useState('900');
  const [localError, setLocalError] = useState('');
  const [nextRuleId, setNextRuleId] = useState(2);

  const driverSelectId = useId();
  const grantModeGroupName = useId();
  const codingDeliverySelectId = useId();
  const previewPathInputId = useId();
  const ttlInputId = useId();

  const presetKey = activePreset
    ? `${activePreset.mode}:${activePreset.deliveryId}:${activePreset.deliveryVersion}:${activePreset.previewPath ?? ''}:${activePreset.practiceWindow ? '1' : '0'}`
    : '';

  useEffect(() => {
    if (!open) return;

    const isCodingPreset = activePreset?.mode === 'coding_preview';
    const isPresalesPreset = activePreset?.mode === 'presales_practice';
    const nextMode: GrantFormMode = isCodingPreset ? 'coding_preview' : 'standard';

    let preferred =
      usableDrivers.find((d) => d.id === (activePreset?.driverId || defaultDriverId)) ?? null;
    if (!preferred && isCodingPreset) {
      preferred = usableDrivers.find((d) => d.kind === 'browser') ?? null;
    }
    if (!preferred && isPresalesPreset) {
      preferred = usableDrivers.find((d) => d.kind === 'desktop') ?? null;
    }
    if (!preferred) {
      preferred = usableDrivers[0] ?? null;
    }

    const nextDriverId = preferred?.id ?? '';
    setGrantMode(nextMode);
    setDriverId(nextDriverId);

    setSelectedScopes([]);

    const initialKind: InteractionTargetKind = isPresalesPreset
      ? 'window'
      : defaultKindForDriver(preferred);
    const firstRule = createEmptyRule(1, initialKind, Boolean(isPresalesPreset || activePreset?.practiceWindow));
    if (isPresalesPreset && boundWindowTargets.length > 0) {
      const boundWin = boundWindowTargets[0];
      firstRule.appId = boundWin.app_id ?? '';
      firstRule.windowId = boundWin.window_id ?? '';
      firstRule.processId = boundWin.process_id && boundWin.process_id > 0 ? String(boundWin.process_id) : '';
      firstRule.windowTitlePrefix = boundWin.window_title ?? '';
    }
    setRules([firstRule]);
    setNextRuleId(2);

    const defaultCodingDelivery =
      (activePreset?.mode === 'coding_preview'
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
      defaultCodingDelivery
        ? `${defaultCodingDelivery.delivery_id}@${defaultCodingDelivery.delivery_version}`
        : '',
    );
    setPreviewPath(activePreset?.mode === 'coding_preview' ? activePreset.previewPath ?? '' : '');
    setTtlSeconds('900');
    setLocalError('');
  }, [open, defaultDriverId, goal?.id, goal?.revision, drivers.length, presetKey]);

  const effectiveDrivers =
    grantMode === 'coding_preview'
      ? usableDrivers.filter((d) => d.kind === 'browser' || d.kind === 'synthetic')
      : usableDrivers;
  const activeDriver =
    effectiveDrivers.find((d) => d.id === driverId) ?? effectiveDrivers[0] ?? null;

  const selectedCodingDelivery =
    codingDeliveries.find(
      (d) => `${d.delivery_id}@${d.delivery_version}` === selectedDeliveryKey,
    ) ?? null;

  const handleGrantModeChange = (nextMode: GrantFormMode) => {
    setGrantMode(nextMode);
    setSelectedScopes([]);
    setLocalError('');
    if (nextMode === 'coding_preview') {
      const browserDrv =
        usableDrivers.find((d) => d.id === driverId && (d.kind === 'browser' || d.kind === 'synthetic')) ??
        usableDrivers.find((d) => d.kind === 'browser') ??
        usableDrivers[0] ??
        null;
      if (browserDrv) {
        setDriverId(browserDrv.id);
      }
      if (!selectedDeliveryKey && readyCodingDeliveries[0]) {
        setSelectedDeliveryKey(
          `${readyCodingDeliveries[0].delivery_id}@${readyCodingDeliveries[0].delivery_version}`,
        );
      }
    }
  };

  const handleDriverChange = (nextId: string) => {
    setDriverId(nextId);
    const drv = usableDrivers.find((d) => d.id === nextId) ?? null;
    setSelectedScopes([]);
    const nextKind = defaultKindForDriver(drv);
    setRules((prev) =>
      prev.map((r) =>
        !r.siteOrigin && !r.appId
          ? { ...r, kind: nextKind, practiceWindow: nextKind === 'window' ? r.practiceWindow : false }
          : r,
      ),
    );
    setLocalError('');
  };

  const toggleScope = (scope: InteractionScope) => {
    setSelectedScopes((prev) =>
      prev.includes(scope) ? prev.filter((s) => s !== scope) : [...prev, scope],
    );
    setLocalError('');
  };

  const updateRule = (id: number, patch: Partial<DraftScopeRule>) => {
    setRules((prev) =>
      prev.map((r) => {
        if (r.id !== id) return r;
        const next = { ...r, ...patch };
        if (next.kind !== 'window') {
          next.practiceWindow = false;
        }
        return next;
      }),
    );
    setLocalError('');
  };

  const fillRuleFromBoundWindow = (ruleId: number, target: InteractionTargetRef) => {
    updateRule(ruleId, {
      kind: 'window',
      appId: target.app_id ?? '',
      windowId: target.window_id ?? '',
      processId: target.process_id && target.process_id > 0 ? String(target.process_id) : '',
      windowTitlePrefix: target.window_title ?? '',
    });
  };

  const addRule = () => {
    setRules((prev) => [...prev, createEmptyRule(nextRuleId, defaultKindForDriver(activeDriver))]);
    setNextRuleId((n) => n + 1);
  };

  const removeRule = (id: number) => {
    setRules((prev) => (prev.length > 1 ? prev.filter((r) => r.id !== id) : prev));
  };

  const handleExplicitSubmit = () => {
    if (!goal || !activeDriver) {
      setLocalError('当前没有可用的受控动作驱动，无法授权。');
      return;
    }
    if (selectedScopes.length === 0) {
      setLocalError('请至少勾选一项独立权限（观察读取、局部截图或控件交互）。');
      return;
    }
    const parsedTtl = Number(ttlSeconds);
    if (!Number.isInteger(parsedTtl) || parsedTtl <= 0 || parsedTtl > MAX_GRANT_TTL_SECONDS) {
      setLocalError(`授权有效期必须为 1 至 ${MAX_GRANT_TTL_SECONDS} 之间的整数秒（最长 24 小时）。`);
      return;
    }

    if (grantMode === 'coding_preview') {
      if (!selectedCodingDelivery) {
        setLocalError('请选择当前目标下最新有效的编程交付（需明确绑定 delivery_id 与版本）。');
        return;
      }
      if (selectedCodingDelivery.delivery_status === 'withdrawn') {
        setLocalError(`交付 ${selectedCodingDelivery.delivery_id} v${selectedCodingDelivery.delivery_version} 已撤回，禁止授权核验。`);
        return;
      }
      if (selectedCodingDelivery.delivery_status !== 'ready' || !selectedCodingDelivery.is_latest) {
        setLocalError(
          `交付 ${selectedCodingDelivery.delivery_id} v${selectedCodingDelivery.delivery_version} 不是最新有效交付，禁止授权旧版本。`,
        );
        return;
      }
      const pathCheck = validateRelativePreviewPath(previewPath);
      if (!pathCheck.valid) {
        setLocalError(pathCheck.error || '相对预览路径非法。');
        return;
      }

      setLocalError('');
      onSubmit({
        driverId: activeDriver.id,
        driverVersion: activeDriver.version,
        scopes: selectedScopes,
        allowedTargets: [],
        ttlSeconds: parsedTtl,
        deliveryVerify: {
          mode: 'coding_preview',
          delivery_id: selectedCodingDelivery.delivery_id,
          delivery_version: selectedCodingDelivery.delivery_version,
          preview_path: pathCheck.value || undefined,
        },
      });
      return;
    }

    const builtTargets: InteractionTargetScopeRule[] = [];
    for (let i = 0; i < rules.length; i += 1) {
      const r = rules[i];
      if (r.kind === 'site') {
        if (containsSecretOrCredential(r.siteOrigin) || containsSecretOrCredential(r.pathPrefix)) {
          setLocalError(`第 ${i + 1} 条站点规则疑似包含凭据或密钥，已拦截。`);
          return;
        }
        const origin = normalizeOrigin(r.siteOrigin);
        if (!origin) {
          setLocalError(
            `第 ${i + 1} 条站点规则缺少合法来源（须为 http:// 或 https://，禁止通配符 * 或凭据）。`,
          );
          return;
        }
        const prefix = r.pathPrefix.trim();
        if (prefix && (!prefix.startsWith('/') || prefix.includes('..'))) {
          setLocalError(`第 ${i + 1} 条站点规则的路径前缀必须以 / 开头且不得包含 ..。`);
          return;
        }
        builtTargets.push({
          kind: 'site',
          site_origin: origin,
          path_prefix: prefix || undefined,
        });
      } else {
        const appId = r.appId.trim();
        const windowId = r.windowId.trim();
        const titlePrefix = r.windowTitlePrefix.trim();
        if (!appId || appId === '*') {
          setLocalError(`第 ${i + 1} 条窗口规则必须填写明确的应用标识（app_id），禁止通配符 *。`);
          return;
        }
        if (windowId === '*') {
          setLocalError(`第 ${i + 1} 条窗口规则禁止使用通配符 window_id。`);
          return;
        }
        if (r.practiceWindow && !windowId) {
          setLocalError(`第 ${i + 1} 条练习窗口规则必须明确绑定具体窗口编号（window_id）。`);
          return;
        }
        if (containsSecretOrCredential(titlePrefix) || containsSecretOrCredential(appId)) {
          setLocalError(`第 ${i + 1} 条窗口规则疑似包含凭据或密钥，已拦截。`);
          return;
        }
        let processId: number | undefined;
        if (r.processId.trim()) {
          const parsedPid = Number(r.processId.trim());
          if (!Number.isInteger(parsedPid) || parsedPid <= 0) {
            setLocalError(`第 ${i + 1} 条窗口规则的进程号（PID）必须为正整数。`);
            return;
          }
          processId = parsedPid;
        }
        builtTargets.push({
          kind: 'window',
          app_id: appId,
          window_id: windowId || undefined,
          process_id: processId,
          window_title_prefix: titlePrefix || undefined,
          practice_window: r.practiceWindow ? true : undefined,
        });
      }
    }

    setLocalError('');
    onSubmit({
      driverId: activeDriver.id,
      driverVersion: activeDriver.version,
      scopes: selectedScopes,
      allowedTargets: builtTargets,
      ttlSeconds: parsedTtl,
    });
  };

  const effectiveError = localError || errorMessage;
  const showModeSelector = codingDeliveries.length > 0 || activePreset?.mode === 'coding_preview';

  return (
    <NativeDialog
      open={open}
      title={grantMode === 'coding_preview' ? '授权交付预览' : '授予浏览器与桌面范围'}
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
            <KeyOutlined aria-hidden="true" />
            <span>
              {submitting
                ? '授权中...'
                : grantMode === 'coding_preview'
                  ? '确认授予交付预览范围'
                  : '确认授予范围'}
            </span>
          </button>
        </>
      }
    >
      <form className="t55-dialog-stack" onSubmit={(e) => e.preventDefault()}>
        <div className="field-help">
          授权严格绑定当前目标「{goal?.title ?? '-'}」（修订 r{goal?.revision ?? 0}），不可跨目标继承。
          仅划定允许范围，绝不代表自动批准或自动执行任何操作。
        </div>

        {showModeSelector ? (
          <fieldset className="t55-choice-fieldset" disabled={submitting}>
            <legend className="field-label">授权类型</legend>
            <div className="t55-option-list">
              <label className={`t55-option-card${grantMode === 'standard' ? ' is-selected' : ''}`}>
                <input
                  type="radio"
                  name={grantModeGroupName}
                  value="standard"
                  checked={grantMode === 'standard'}
                  onChange={() => handleGrantModeChange('standard')}
                  onKeyDown={(e) => {
                    if (e.key === 'Enter') e.preventDefault();
                  }}
                />
                <span className="t55-option-content">
                  <span className="t55-option-title">普通独立范围授权（站点或窗口 / 客服练习窗口）</span>
                  <span className="t55-option-desc">
                    手动指定精确站点来源或原生窗口；桌面窗口可显式勾选「客服草稿练习窗口（practice_window）」。
                  </span>
                </span>
              </label>

              <label
                className={`t55-option-card${grantMode === 'coding_preview' ? ' is-selected' : ''}`}
              >
                <input
                  type="radio"
                  name={grantModeGroupName}
                  value="coding_preview"
                  checked={grantMode === 'coding_preview'}
                  onChange={() => handleGrantModeChange('coding_preview')}
                  onKeyDown={(e) => {
                    if (e.key === 'Enter') e.preventDefault();
                  }}
                />
                <span className="t55-option-content">
                  <span className="t55-option-title">编程交付预览</span>
                  <span className="t55-option-desc">
                    仅允许当前目标的独立副本，预览地址由服务端生成。
                  </span>
                </span>
              </label>
            </div>
          </fieldset>
        ) : null}

        {activePreset?.mode === 'presales_practice' ? (
          <div className="status-banner warn" role="status">
            正在为客服草稿 <strong>{activePreset.deliveryId} v{activePreset.deliveryVersion}</strong>{' '}
            授权具体本地练习窗口：请确认应用与具体窗口编号并勾选「客服草稿练习窗口（practice_window）」。
            仅允许填入对客正文，严禁发送。
          </div>
        ) : null}

        <div className="field-group" style={{ marginBottom: 0 }}>
          <label htmlFor={driverSelectId} className="field-label">
            选择已启用的驱动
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

        <fieldset className="t55-choice-fieldset" disabled={submitting || !activeDriver}>
          <legend className="field-label">本次允许哪些操作？请主动选择</legend>
          {activeDriver?.scopes?.includes('observe') && (
            <button
              type="button"
              className="btn btn-sm"
              onClick={() => {
                setSelectedScopes(['observe']);
                setTtlSeconds('60');
                setLocalError('');
              }}
            >
              只读 1 分钟
            </button>
          )}
          <div className="t55-option-list">
            {ALL_INTERACTION_SCOPES.map((sc) => {
              const supported = Boolean(activeDriver?.scopes?.includes(sc));
              const checked = selectedScopes.includes(sc);
              return (
                <label key={sc} className={`t55-option-card${checked ? ' is-selected' : ''}`}>
                  <input
                    type="checkbox"
                    checked={checked}
                    disabled={!supported || submitting}
                    onChange={() => toggleScope(sc)}
                    onKeyDown={(e) => {
                      if (e.key === 'Enter') e.preventDefault();
                    }}
                  />
                  <span className="t55-option-content">
                    <span className="t55-option-title">
                      {scopeLabel(sc)}
                      {!supported ? '（当前驱动不支持）' : ''}
                    </span>
                    <span className="t55-option-desc">{scopeDescription(sc)}</span>
                  </span>
                </label>
              );
            })}
          </div>
        </fieldset>

        {grantMode === 'coding_preview' ? (
          <section className="ix-rule-box" aria-label="编程交付预览绑定">
            <span className="field-label">
              确认要预览的交付版本
            </span>

            <div className="field-group" style={{ marginBottom: 0 }}>
              <label htmlFor={codingDeliverySelectId} className="field-label">
                关联编程交付与版本 *
              </label>
              <select
                id={codingDeliverySelectId}
                className="select-input"
                value={selectedDeliveryKey}
                disabled={submitting || codingDeliveries.length === 0}
                onChange={(e) => {
                  setSelectedDeliveryKey(e.target.value);
                  setSelectedScopes([]);
                  setLocalError('');
                }}
              >
                {codingDeliveries.length === 0 ? (
                  <option value="">当前目标暂无可用编程交付</option>
                ) : (
                  codingDeliveries.map((d) => {
                    const key = `${d.delivery_id}@${d.delivery_version}`;
                    const valid = d.delivery_status === 'ready' && d.is_latest;
                    return (
                      <option key={key} value={key}>
                        {d.delivery_id} · v{d.delivery_version}（
                        {deliveryStatusLabel(d.delivery_status)}
                        {d.is_latest ? ' · 最新' : ' · 旧版不可授权'}
                        {valid ? '' : ' · 不可用'}）
                      </option>
                    );
                  })
                )}
              </select>
            </div>

            {selectedCodingDelivery ? (
              <div className="field-help">
                交付编号 <span className="mono">{selectedCodingDelivery.delivery_id}</span> · 版本{' '}
                <span className="mono">v{selectedCodingDelivery.delivery_version}</span> · 原状态{' '}
                <strong>{deliveryStatusLabel(selectedCodingDelivery.delivery_status)}</strong>
                {selectedCodingDelivery.patch_digest
                  ? ` · 冻结补丁 ${formatShortDigest(selectedCodingDelivery.patch_digest)}`
                  : ''}
              </div>
            ) : null}

            <div className="field-group" style={{ marginBottom: 0 }}>
              <label htmlFor={previewPathInputId} className="field-label">
                HTML 入口文件（可选）
              </label>
              <input
                id={previewPathInputId}
                type="text"
                className="text-input"
                value={previewPath}
                disabled={submitting}
                onChange={(e) => {
                  setPreviewPath(e.target.value);
                  if (localError) setLocalError('');
                }}
                placeholder="例如 index.html，留空自动选择"
              />
              <div className="field-help">
                仅接受独立副本内的相对路径，禁止网址、绝对路径和 ..。
              </div>
            </div>
          </section>
        ) : (
          <div className="t55-list-block">
            <div className="ix-subhead">
              <span>精确允许的站点或应用窗口范围（禁止通配符）</span>
              <button type="button" className="btn btn-sm" disabled={submitting} onClick={addRule}>
                <PlusOutlined aria-hidden="true" />
                <span>添加范围</span>
              </button>
            </div>

            {rules.map((rule, idx) => (
              <div key={rule.id} className="ix-rule-box">
                <div className="ix-compact-head">
                  <span className="field-label">范围规则 #{idx + 1}</span>
                  {rules.length > 1 ? (
                    <button
                      type="button"
                      className="btn btn-ghost btn-sm"
                      disabled={submitting}
                      onClick={() => removeRule(rule.id)}
                    >
                      <DeleteOutlined aria-hidden="true" />
                      <span>移除</span>
                    </button>
                  ) : null}
                </div>

                <div className="field-group" style={{ marginBottom: 0 }}>
                  <label htmlFor={`grant-rule-kind-${rule.id}`} className="field-label">
                    对象类型
                  </label>
                  <select
                    id={`grant-rule-kind-${rule.id}`}
                    className="select-input"
                    value={rule.kind}
                    disabled={submitting}
                    onChange={(e) =>
                      updateRule(rule.id, { kind: e.target.value as InteractionTargetKind })
                    }
                  >
                    <option value="site">浏览器站点（site）</option>
                    <option value="window">桌面应用窗口（window）</option>
                  </select>
                </div>

                {rule.kind === 'site' ? (
                  <div className="ix-form-grid">
                    <div className="field-group" style={{ marginBottom: 0 }}>
                      <label htmlFor={`grant-origin-${rule.id}`} className="field-label">
                        站点来源（Origin）*
                      </label>
                      <input
                        id={`grant-origin-${rule.id}`}
                        type="text"
                        className="text-input"
                        value={rule.siteOrigin}
                        disabled={submitting}
                        onChange={(e) => updateRule(rule.id, { siteOrigin: e.target.value })}
                        placeholder="例如：http://127.0.0.1:4173"
                      />
                    </div>
                    <div className="field-group" style={{ marginBottom: 0 }}>
                      <label htmlFor={`grant-path-${rule.id}`} className="field-label">
                        允许路径前缀（可选）
                      </label>
                      <input
                        id={`grant-path-${rule.id}`}
                        type="text"
                        className="text-input"
                        value={rule.pathPrefix}
                        disabled={submitting}
                        onChange={(e) => updateRule(rule.id, { pathPrefix: e.target.value })}
                        placeholder="例如：/catalog"
                      />
                    </div>
                  </div>
                ) : (
                  <>
                    {boundWindowTargets.length > 0 ? (
                      <div className="ix-inline-row">
                        <span className="field-help">已发现当前目标受信绑定窗口：</span>
                        <div className="ix-btn-row">
                          {boundWindowTargets.map((bt, btIdx) => (
                            <button
                              key={`${bt.app_id || ''}:${bt.window_id || btIdx}`}
                              type="button"
                              className="btn btn-sm btn-soft"
                              disabled={submitting}
                              onClick={() => fillRuleFromBoundWindow(rule.id, bt)}
                            >
                              填入：{formatTargetDisplay(bt)}
                            </button>
                          ))}
                        </div>
                      </div>
                    ) : null}

                    <div className="ix-form-grid">
                      <div className="field-group" style={{ marginBottom: 0 }}>
                        <label htmlFor={`grant-appid-${rule.id}`} className="field-label">
                          应用标识（app_id）*
                        </label>
                        <input
                          id={`grant-appid-${rule.id}`}
                          type="text"
                          className="text-input"
                          value={rule.appId}
                          disabled={submitting}
                          onChange={(e) => updateRule(rule.id, { appId: e.target.value })}
                          placeholder="例如：org.teda.draftpad"
                        />
                      </div>
                      <div className="field-group" style={{ marginBottom: 0 }}>
                        <label htmlFor={`grant-winid-${rule.id}`} className="field-label">
                          窗口编号（window_id）{rule.practiceWindow ? ' *' : '（可选）'}
                        </label>
                        <input
                          id={`grant-winid-${rule.id}`}
                          type="text"
                          className="text-input"
                          value={rule.windowId}
                          disabled={submitting}
                          onChange={(e) => updateRule(rule.id, { windowId: e.target.value })}
                          placeholder="例如：win-draft-1"
                        />
                      </div>
                      <div className="field-group" style={{ marginBottom: 0 }}>
                        <label htmlFor={`grant-pid-${rule.id}`} className="field-label">
                          进程号 PID（可选）
                        </label>
                        <input
                          id={`grant-pid-${rule.id}`}
                          type="number"
                          min={1}
                          className="text-input"
                          value={rule.processId}
                          disabled={submitting}
                          onChange={(e) => updateRule(rule.id, { processId: e.target.value })}
                          placeholder="例如：4321"
                        />
                      </div>
                      <div className="field-group" style={{ marginBottom: 0 }}>
                        <label htmlFor={`grant-wintitle-${rule.id}`} className="field-label">
                          窗口标题前缀（可选）
                        </label>
                        <input
                          id={`grant-wintitle-${rule.id}`}
                          type="text"
                          className="text-input"
                          value={rule.windowTitlePrefix}
                          disabled={submitting}
                          onChange={(e) => updateRule(rule.id, { windowTitlePrefix: e.target.value })}
                          placeholder="例如：客服练习窗口"
                        />
                      </div>
                    </div>

                    <label className="ix-checkbox-row">
                      <input
                        id={`grant-practice-window-${rule.id}`}
                        type="checkbox"
                        checked={rule.practiceWindow}
                        disabled={submitting}
                        onChange={(e) =>
                          updateRule(rule.id, { practiceWindow: e.target.checked })
                        }
                        onKeyDown={(e) => {
                          if (e.key === 'Enter') e.preventDefault();
                        }}
                      />
                      <span>
                        显式授权该具体窗口为「客服草稿练习窗口（practice_window）」（仅允许填入获准单店对客正文，严禁发送）
                      </span>
                    </label>
                  </>
                )}
              </div>
            ))}
          </div>
        )}

        <div className="field-group" style={{ marginBottom: 0 }}>
          <label htmlFor={ttlInputId} className="field-label">
            授权有效期（秒，1 ~ 86400）
          </label>
          <div className="ix-btn-row" style={{ marginBottom: 6 }}>
            {[
              { label: '5 分钟', val: '300' },
              { label: '15 分钟', val: '900' },
              { label: '30 分钟', val: '1800' },
              { label: '1 小时', val: '3600' },
            ].map((preset) => (
              <button
                key={preset.val}
                type="button"
                className={`btn btn-sm${ttlSeconds === preset.val ? ' btn-soft' : ''}`}
                disabled={submitting}
                onClick={() => setTtlSeconds(preset.val)}
              >
                {preset.label}
              </button>
            ))}
          </div>
          <input
            id={ttlInputId}
            type="number"
            min={1}
            max={MAX_GRANT_TTL_SECONDS}
            className="text-input"
            value={ttlSeconds}
            disabled={submitting}
            onChange={(e) => setTtlSeconds(e.target.value)}
          />
        </div>

        {effectiveError ? (
          <div className="status-banner error" role="alert" aria-live="assertive">
            {effectiveError}
          </div>
        ) : null}
      </form>
    </NativeDialog>
  );
}

export interface InteractionRevokeDialogProps {
  open: boolean;
  grant: InteractionGrant | null;
  submitting: boolean;
  errorMessage: string;
  onClose: () => void;
  onConfirmRevoke: (grant: InteractionGrant, reason: string) => void;
}

export function InteractionRevokeDialog({
  open,
  grant,
  submitting,
  errorMessage,
  onClose,
  onConfirmRevoke,
}: InteractionRevokeDialogProps) {
  const [reason, setReason] = useState('');
  const [localError, setLocalError] = useState('');
  const reasonId = useId();

  useEffect(() => {
    setReason('');
    setLocalError('');
  }, [open, grant?.grant_id]);

  if (!open || !grant) {
    return (
      <NativeDialog open={false} title="撤销受控动作授权" onClose={onClose}>
        {null}
      </NativeDialog>
    );
  }

  const handleConfirm = () => {
    if (containsSecretOrCredential(reason)) {
      setLocalError('撤权原因疑似包含凭据或密钥，已拦截。');
      return;
    }
    setLocalError('');
    onConfirmRevoke(grant, reason.trim() || '用户在网页端主动撤权');
  };

  const effectiveError = localError || errorMessage;

  return (
    <NativeDialog
      open={open}
      title="撤销受控动作授权"
      onClose={onClose}
      closeLabel="关闭"
      footer={
        <>
          <button type="button" className="btn" onClick={onClose}>
            取消
          </button>
          <button
            type="button"
            className="btn btn-danger"
            disabled={submitting}
            onClick={handleConfirm}
          >
            {submitting ? '撤权中...' : '确认撤权'}
          </button>
        </>
      }
    >
      <div className="t55-dialog-stack">
        <section className="t55-section-box" aria-label="待撤销授权摘要">
          <dl className="t55-meta-grid">
            <div className="t55-meta-row">
              <dt>授权编号</dt>
              <dd className="mono">{grant.grant_id}</dd>
            </div>
            <div className="t55-meta-row">
              <dt>绑定驱动</dt>
              <dd className="mono">
                {grant.driver_id}
                {grant.driver_version ? ` v${grant.driver_version}` : ''}
              </dd>
            </div>
            <div className="t55-meta-row">
              <dt>权限作用域</dt>
              <dd>{grant.scopes.map(scopeLabel).join('、')}</dd>
            </div>
            <div className="t55-meta-row">
              <dt>允许范围</dt>
              <dd>{grant.allowed_targets.map(formatScopeRuleDisplay).join('；')}</dd>
            </div>
            <div className="t55-meta-row">
              <dt>原到期时间</dt>
              <dd>{formatTimestamp(grant.expires_at)}</dd>
            </div>
          </dl>
          <div className="t55-impact-note">
            撤权将立即生效：依赖该授权的在途动作会同步收到停止信号，且撤权后将无法继续读取该范围对应的私有截图正文。
          </div>
        </section>

        <div className="field-group" style={{ marginBottom: 0 }}>
          <label htmlFor={reasonId} className="field-label">
            撤权原因（可选）
          </label>
          <input
            id={reasonId}
            type="text"
            className="text-input"
            value={reason}
            disabled={submitting}
            onChange={(e) => {
              setReason(e.target.value);
              if (localError) setLocalError('');
            }}
            placeholder="例如：测试验证已完成，收回交互权限"
          />
        </div>

        {effectiveError ? (
          <div className="status-banner error" role="alert" aria-live="assertive">
            {effectiveError}
          </div>
        ) : null}
      </div>
    </NativeDialog>
  );
}
