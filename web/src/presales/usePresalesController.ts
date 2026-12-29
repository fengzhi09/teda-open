import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { nextCommandId, type TedaWebClient } from '../api/client';
import type {
  CapabilitiesOut,
  PresalesCurrentOut,
  PresalesPreflightOut,
  PresalesPublishArgs,
  PresalesRevokeArgs,
  PresalesSelectArgs,
  PresalesStatusOut,
  PresalesStoreVersionOut,
} from '../api/types';
import {
  commitPresalesPublish,
  commitPresalesRevoke,
  commitPresalesSelect,
  fetchPresalesCurrent,
  fetchPresalesStatus,
  runPresalesPreflight,
} from './presalesApi';
import {
  type BoundStoreTarget,
  EMPTY_PREFLIGHT_FORM,
  type FrozenPreflightState,
  type PendingUncertainPresalesCommand,
  type PreflightFormState,
  type PresalesAvailability,
  type PresalesDisplayState,
  buildPreflightRecommendationImpacts,
  buildPublishSignature,
  classifyPresalesStatus,
  clearPresalesClientMemory,
  clearStoredUncertainPresalesCommand,
  evaluatePreflightPublishability,
  formatPresalesError,
  getStoredLastPublishedSignature,
  getStoredPresalesFormDraft,
  getStoredUncertainPresalesCommand,
  inspectPresalesAvailability,
  isPresalesBackendChangedError,
  isPresalesUncertainError,
  normalizeRelativeSubDir,
  saveStoredLastPublishedSignature,
  saveStoredPresalesFormDraft,
  saveStoredUncertainPresalesCommand,
  validateRelativeSubDir,
  validateStoreVersionBinding,
} from './presalesUtils';

export interface PresalesMutationEvent {
  action: 'publish' | 'select' | 'revoke';
  replayed: boolean;
  status: PresalesStatusOut | null;
  notice: string;
}

export interface PresalesCurrentCheckState {
  scopeLabel: string;
  store?: string;
  team?: string;
  checkedAt: string;
  out: PresalesCurrentOut | null;
  error: string;
}

export type PresalesConfirmMode =
  | { kind: 'none' }
  | { kind: 'select_formal'; target: BoundStoreTarget }
  | { kind: 'select_demo' }
  | { kind: 'select_none' }
  | { kind: 'revoke'; target: BoundStoreTarget };

export interface UsePresalesControllerOptions {
  client: TedaWebClient;
  sessionInstanceId: string;
  /** 未传（undefined）表示独立页直接探测模式；null 表示能力加载中；CapabilitiesOut 表示已获取工作区能力 */
  capabilities?: CapabilitiesOut | null;
  /** 是否开启只读定时轻同步（例如打开管理弹窗时），0 表示仅手动/聚焦/变更后刷新 */
  pollIntervalMs?: number;
  pollEnabled?: boolean;
  /** T62 集成回调：每次拉取到最新实时状态时通知外部（不依赖 goal） */
  onStatusChange?: (status: PresalesStatusOut) => void;
  /** 工作台与 T62 集成回调：发布/切店/撤权成功后触发，强制联动刷新能力与草稿上下文 */
  onMaterialsMutated?: (event: PresalesMutationEvent) => void;
  onInstanceMismatch?: (observedInstanceId: string) => void;
}

function summarizeUncertainReadOnly(
  cmd: PendingUncertainPresalesCommand,
  latest: PresalesStatusOut | null,
): string {
  if (!latest) {
    return '只读核对未能获取最新状态，请稍后重试或用原命令复核回执。';
  }
  if (cmd.action === 'publish') {
    const p = cmd.payload;
    const hit =
      (latest.current &&
        latest.current.store === p.store &&
        latest.current.team === p.team &&
        latest.current.revision === p.revision &&
        latest.current.source_digest === p.source_digest) ||
      (latest.published_stores ?? []).some(
        (v) =>
          v.store === p.store &&
          v.team === p.team &&
          v.revision === p.revision &&
          v.source_digest === p.source_digest,
      );
    if (hit) {
      return `只读核对结果：服务端已生效店铺 ${p.store}/${p.team} v${p.revision}（摘要一致），该次发布已落盘；可点击「用原命令复核回执」幂等收口或关闭提示，切勿新建重复发布。`;
    }
    return `只读核对结果：服务端尚未显示店铺 ${p.store}/${p.team} v${p.revision}，原命令可能尚未落盘或正在收口；请点击「用原命令复核回执」按原 command_id 安全核查。`;
  }
  if (cmd.action === 'revoke') {
    const p = cmd.payload;
    const stillPublished = (latest.published_stores ?? []).some(
      (v) =>
        v.store === p.store &&
        v.team === p.team &&
        v.revision === p.expected_revision &&
        v.source_digest === p.expected_source_digest,
    );
    if (!stillPublished) {
      return `只读核对结果：店铺 ${p.store}/${p.team} v${p.expected_revision} 已不在有效已发布列表中（撤权已生效）；可点击「用原命令复核回执」确认回执或关闭提示。`;
    }
    return `只读核对结果：店铺 ${p.store}/${p.team} v${p.expected_revision} 当前仍在已发布列表中；请点击「用原命令复核回执」按原 command_id 核查。`;
  }
  const p = cmd.payload;
  const matched =
    p.mode === 'formal'
      ? latest.mode === 'formal' &&
        latest.active_store === p.store &&
        latest.active_team === p.team &&
        latest.current?.revision === p.expected_revision &&
        latest.current?.source_digest === p.expected_source_digest
      : latest.mode === p.mode;
  if (matched) {
    return '只读核对结果：工作区当前活动资料模式已与原切换目标一致；可点击「用原命令复核回执」收口或关闭提示。';
  }
  return '只读核对结果：工作区当前活动资料尚未变更为目标状态；请点击「用原命令复核回执」按原 command_id 核查。';
}

export function usePresalesController({
  client,
  sessionInstanceId,
  capabilities,
  pollIntervalMs = 0,
  pollEnabled = false,
  onStatusChange,
  onMaterialsMutated,
  onInstanceMismatch,
}: UsePresalesControllerOptions) {
  const availability: PresalesAvailability = useMemo(
    () => inspectPresalesAvailability(capabilities),
    [capabilities],
  );

  const [status, setStatus] = useState<PresalesStatusOut | null>(null);
  const [statusLoading, setStatusLoading] = useState(false);
  const [statusError, setStatusError] = useState('');
  const [lastRefreshedAt, setLastRefreshedAt] = useState('');

  const [currentLoading, setCurrentLoading] = useState(false);
  const [currentCheck, setCurrentCheck] = useState<PresalesCurrentCheckState | null>(null);

  const [form, setFormState] = useState<PreflightFormState>(
    () => getStoredPresalesFormDraft(client, sessionInstanceId) ?? EMPTY_PREFLIGHT_FORM,
  );
  const [preflightLoading, setPreflightLoading] = useState(false);
  const [preflightError, setPreflightError] = useState('');
  const [frozenPreflight, setFrozenPreflight] = useState<FrozenPreflightState | null>(null);
  const [publishConfirmed, setPublishConfirmed] = useState(false);

  const [confirmMode, setConfirmMode] = useState<PresalesConfirmMode>({ kind: 'none' });
  const [actionConfirmed, setActionConfirmed] = useState(false);
  const [demoSyntheticConfirmed, setDemoSyntheticConfirmed] = useState(false);
  const [revokeStoreWide, setRevokeStoreWide] = useState(false);

  const [writeSubmitting, setWriteSubmitting] = useState(false);
  const [actionError, setActionError] = useState('');
  const [actionNotice, setActionNotice] = useState('');

  const [uncertainCommand, setUncertainCommand] = useState<PendingUncertainPresalesCommand | null>(
    () => getStoredUncertainPresalesCommand(client, sessionInstanceId),
  );
  const [verifyingUncertain, setVerifyingUncertain] = useState(false);
  const [replayingUncertain, setReplayingUncertain] = useState(false);

  const [lastPublishedSignature, setLastPublishedSignature] = useState<string | null>(
    () => getStoredLastPublishedSignature(client, sessionInstanceId),
  );

  const mountedRef = useRef(true);
  const statusSeqRef = useRef(0);
  const appliedStatusSeqRef = useRef(0);
  const currentSeqRef = useRef(0);
  const appliedCurrentSeqRef = useRef(0);
  const preflightSeqRef = useRef(0);
  const writeInFlightRef = useRef(false);

  const statusAbortRef = useRef<AbortController | null>(null);
  const currentAbortRef = useRef<AbortController | null>(null);
  const preflightAbortRef = useRef<AbortController | null>(null);
  const writeAbortRef = useRef<AbortController | null>(null);

  const publishCmdTrackerRef = useRef<{ signature: string; commandId: string } | null>(null);

  const latestStatusRef = useRef<PresalesStatusOut | null>(status);
  latestStatusRef.current = status;
  const latestInstanceIdRef = useRef(sessionInstanceId);
  latestInstanceIdRef.current = sessionInstanceId;
  const latestOnStatusChangeRef = useRef(onStatusChange);
  latestOnStatusChangeRef.current = onStatusChange;
  const latestOnMaterialsMutatedRef = useRef(onMaterialsMutated);
  latestOnMaterialsMutatedRef.current = onMaterialsMutated;
  const latestOnInstanceMismatchRef = useRef(onInstanceMismatch);
  latestOnInstanceMismatchRef.current = onInstanceMismatch;

  const cancelPreflight = useCallback(() => {
    preflightAbortRef.current?.abort();
    setPreflightLoading(false);
    setPublishConfirmed(false);
  }, []);

  const restartImport = useCallback(() => {
    cancelPreflight();
    setFrozenPreflight(null);
    setPreflightError('');
    setActionNotice('');
    setActionError('');
  }, [cancelPreflight]);

  const selectRootAndCandidate = useCallback(
    (directory: PreflightFormState) => {
      // 输入变化立刻作废旧预检，不能等到下一轮停笔后才取消。
      restartImport();
      setFormState(directory);
      saveStoredPresalesFormDraft(client, latestInstanceIdRef.current, directory);
    },
    [client, restartImport],
  );

  const handleObservedInstance = useCallback((observedInstanceId?: string): boolean => {
    const expected = latestInstanceIdRef.current;
    if (observedInstanceId && expected && observedInstanceId !== expected) {
      clearPresalesClientMemory(client);
      setUncertainCommand(null);
      setFrozenPreflight(null);
      setConfirmMode({ kind: 'none' });
      latestOnInstanceMismatchRef.current?.(observedInstanceId);
      return true;
    }
    return false;
  }, [client]);

  useEffect(() => {
    return client.subscribeSessionExpired(() => {
      clearPresalesClientMemory(client);
      if (mountedRef.current) {
        setUncertainCommand(null);
        setFrozenPreflight(null);
        setConfirmMode({ kind: 'none' });
      }
    });
  }, [client]);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      statusAbortRef.current?.abort();
      currentAbortRef.current?.abort();
      preflightAbortRef.current?.abort();
      writeAbortRef.current?.abort();
      writeInFlightRef.current = false;
    };
  }, []);

  // 会话实例变化时同步内存暂存（避免跨实例串用未确认命令或旧草稿）
  useEffect(() => {
    setUncertainCommand(getStoredUncertainPresalesCommand(client, sessionInstanceId));
    cancelPreflight();
    setFormState(getStoredPresalesFormDraft(client, sessionInstanceId) ?? EMPTY_PREFLIGHT_FORM);
    setLastPublishedSignature(getStoredLastPublishedSignature(client, sessionInstanceId));
    setFrozenPreflight(null);
    setConfirmMode({ kind: 'none' });
    setPublishConfirmed(false);
    setActionConfirmed(false);
    setDemoSyntheticConfirmed(false);
    setRevokeStoreWide(false);
    setCurrentCheck(null);
    setStatus(null);
    setStatusError('');
  }, [cancelPreflight, client, sessionInstanceId]);

  const refreshStatus = useCallback(
    async (options: { silent?: boolean } = {}): Promise<PresalesStatusOut | null> => {
      if (!availability.protocolSupported) {
        return null;
      }
      const seq = statusSeqRef.current + 1;
      statusSeqRef.current = seq;
      const expectedInstance = latestInstanceIdRef.current;

      if (statusAbortRef.current) {
        statusAbortRef.current.abort();
      }
      const ctrl = new AbortController();
      statusAbortRef.current = ctrl;

      if (!options.silent) {
        setStatusLoading(true);
      }
      setStatusError('');

      try {
        const out = await fetchPresalesStatus(
          client,
          { expected_backend_instance_id: expectedInstance },
          ctrl.signal,
        );
        if (!mountedRef.current || ctrl.signal.aborted) {
          return null;
        }
        if (seq < appliedStatusSeqRef.current) {
          return null;
        }
        if (handleObservedInstance(out.instance_id)) {
          return null;
        }
        appliedStatusSeqRef.current = seq;
        setStatus(out);
        setStatusError('');
        setLastRefreshedAt(new Date().toISOString());
        latestOnStatusChangeRef.current?.(out);
        return out;
      } catch (err: unknown) {
        if (!mountedRef.current || ctrl.signal.aborted) {
          return null;
        }
        if (err instanceof DOMException && err.name === 'AbortError') {
          return null;
        }
        if (seq < appliedStatusSeqRef.current) {
          return null;
        }
        if (isPresalesBackendChangedError(err)) {
          latestOnInstanceMismatchRef.current?.('changed');
          return null;
        }
        setStatusError(formatPresalesError(err, '读取单店客服资料状态失败。'));
        return null;
      } finally {
        if (statusAbortRef.current === ctrl) {
          statusAbortRef.current = null;
        }
        if (mountedRef.current && seq === statusSeqRef.current) {
          setStatusLoading(false);
        }
      }
    },
    [availability.protocolSupported, client, handleObservedInstance],
  );

  // 能力确认开放后首次拉取实时状态（未开放时绝不盲发 ui.presales.status）
  useEffect(() => {
    if (!availability.protocolSupported) {
      return;
    }
    void refreshStatus();
  }, [availability.protocolSupported, refreshStatus, sessionInstanceId]);

  // 打开管理视图时的轻轮询（仅只读刷新 status，绝不冲掉用户表单编辑）
  useEffect(() => {
    if (!pollEnabled || !availability.protocolSupported || pollIntervalMs <= 0) {
      return;
    }
    const timer = window.setInterval(() => {
      if (writeInFlightRef.current) return;
      void refreshStatus({ silent: true });
    }, pollIntervalMs);
    return () => {
      window.clearInterval(timer);
    };
  }, [availability.protocolSupported, pollEnabled, pollIntervalMs, refreshStatus]);

  // 跨终端切回浏览器窗口时自动只读刷新一次（保持当前表单编辑）
  useEffect(() => {
    if (!availability.protocolSupported) {
      return;
    }
    const handleFocusOrVisible = () => {
      if (document.visibilityState === 'hidden') return;
      if (writeInFlightRef.current) return;
      void refreshStatus({ silent: true });
    };
    window.addEventListener('focus', handleFocusOrVisible);
    document.addEventListener('visibilitychange', handleFocusOrVisible);
    return () => {
      window.removeEventListener('focus', handleFocusOrVisible);
      document.removeEventListener('visibilitychange', handleFocusOrVisible);
    };
  }, [availability.protocolSupported, refreshStatus]);

  const verifyCurrent = useCallback(
    async (scope?: { store?: string; team?: string }): Promise<PresalesCurrentOut | null> => {
      if (!availability.funcs.current) {
        return null;
      }
      const seq = currentSeqRef.current + 1;
      currentSeqRef.current = seq;
      const expectedInstance = latestInstanceIdRef.current;

      if (currentAbortRef.current) {
        currentAbortRef.current.abort();
      }
      const ctrl = new AbortController();
      currentAbortRef.current = ctrl;

      const store = scope?.store?.trim() || '';
      const team = scope?.team?.trim() || '';
      const scopeLabel = store && team ? `店铺 ${store} / 团队 ${team}` : '当前活动正式单店';

      setCurrentLoading(true);
      setActionError('');

      try {
        const out = await fetchPresalesCurrent(
          client,
          {
            expected_backend_instance_id: expectedInstance,
            ...(store && team ? { store, team } : {}),
          },
          ctrl.signal,
        );
        if (!mountedRef.current || ctrl.signal.aborted) {
          return null;
        }
        if (seq < appliedCurrentSeqRef.current) {
          return null;
        }
        if (handleObservedInstance(out.instance_id)) {
          return null;
        }
        appliedCurrentSeqRef.current = seq;
        setCurrentCheck({
          scopeLabel,
          store: out.version.store,
          team: out.version.team,
          checkedAt: new Date().toISOString(),
          out,
          error: '',
        });

        // 若实时重检出的修订/摘要与缓存状态不同，立即刷新全量状态
        const prevCur = latestStatusRef.current?.current;
        if (
          !prevCur ||
          prevCur.store !== out.version.store ||
          prevCur.team !== out.version.team ||
          prevCur.revision !== out.version.revision ||
          prevCur.source_digest !== out.version.source_digest
        ) {
          void refreshStatus({ silent: true });
        }
        return out;
      } catch (err: unknown) {
        if (!mountedRef.current || ctrl.signal.aborted) {
          return null;
        }
        if (err instanceof DOMException && err.name === 'AbortError') {
          return null;
        }
        if (seq < appliedCurrentSeqRef.current) {
          return null;
        }
        if (isPresalesBackendChangedError(err)) {
          latestOnInstanceMismatchRef.current?.('changed');
          return null;
        }
        const msg = formatPresalesError(err, '实时重检当前单店版本失败。');
        setCurrentCheck({
          scopeLabel,
          store: store || undefined,
          team: team || undefined,
          checkedAt: new Date().toISOString(),
          out: null,
          error: msg,
        });
        // 实时重检发现未发布/撤权/过期/损坏时立即同步主状态，确保不保留过期的“可用”展示
        void refreshStatus({ silent: true });
        return null;
      } finally {
        if (currentAbortRef.current === ctrl) {
          currentAbortRef.current = null;
        }
        if (mountedRef.current && seq === currentSeqRef.current) {
          setCurrentLoading(false);
        }
      }
    },
    [availability.funcs.current, client, handleObservedInstance, refreshStatus],
  );

  const runPreflight = useCallback(async (directory: PreflightFormState): Promise<PresalesPreflightOut | null> => {
    selectRootAndCandidate(directory);
    const curStatus = latestStatusRef.current;
    const { rootRef, subDir } = directory;
    if (!curStatus?.writable || !curStatus.suite_authorized ||
        !curStatus.roots?.some(root => root.root_ref === rootRef)) {
      setPreflightError('请重新核对当前工作空间、客服套件和资料目录的授权。');
      return null;
    }
    const subDirErr = validateRelativeSubDir(subDir);
    if (subDirErr) {
      setPreflightError(subDirErr);
      return null;
    }
    const seq = ++preflightSeqRef.current;
    const ctrl = new AbortController();
    preflightAbortRef.current = ctrl;

    const normalizedSubDir = normalizeRelativeSubDir(subDir);
    const expectedInstance = latestInstanceIdRef.current;

    setPreflightLoading(true);

    try {
      const out = await runPresalesPreflight(
        client,
        {
          expected_backend_instance_id: expectedInstance,
          expected_workspace_id: curStatus?.workspace.workspace_id,
          expected_subject: curStatus?.subject,
          root_ref: rootRef,
          sub_dir: normalizedSubDir,
          inspect_candidate: true,
          store: '',
          team: '',
          brands: [],
        },
        ctrl.signal,
      );
      if (!mountedRef.current || ctrl.signal.aborted || seq !== preflightSeqRef.current) {
        return null;
      }
      if (handleObservedInstance(out.instance_id)) {
        return null;
      }
      const report = out.preflight;
      if (out.workspace.workspace_id !== curStatus.workspace.workspace_id ||
          out.subject !== curStatus.subject || out.root_ref !== rootRef || out.sub_dir !== normalizedSubDir) {
        setPreflightError('预检结果与当前工程、用户或目录不符，请重新核对。');
        return null;
      }
      const sig = buildPublishSignature({
        backendInstanceId: expectedInstance,
        workspaceId: out.workspace.workspace_id,
        subject: out.subject,
        rootRef: out.root_ref,
        subDir: out.sub_dir,
        store: report.store,
        team: report.team,
        brands: report.brands,
        revision: report.revision,
        sourceDigest: report.source_digest,
        preflightDigest: report.preflight_digest,
      });

      setFrozenPreflight({
        out,
        backendInstanceId: expectedInstance,
        workspaceId: out.workspace.workspace_id,
        subject: out.subject,
        signature: sig,
      });
      publishCmdTrackerRef.current = null;
      return out;
    } catch (err: unknown) {
      if (!mountedRef.current || ctrl.signal.aborted || seq !== preflightSeqRef.current) {
        return null;
      }
      if (err instanceof DOMException && err.name === 'AbortError') {
        return null;
      }
      if (isPresalesBackendChangedError(err)) {
        latestOnInstanceMismatchRef.current?.('changed');
        return null;
      }
      setPreflightError(formatPresalesError(err, '只读预检失败，当前生效资料未改变。'));
      return null;
    } finally {
      if (preflightAbortRef.current === ctrl) {
        preflightAbortRef.current = null;
      }
      if (mountedRef.current && seq === preflightSeqRef.current) {
        setPreflightLoading(false);
      }
    }
  }, [client, handleObservedInstance, selectRootAndCandidate]);

  const publishability = useMemo(
    () =>
      evaluatePreflightPublishability({
        frozen: frozenPreflight,
        form,
        status,
        sessionInstanceId,
        hasPendingUncertainPublish: uncertainCommand?.action === 'publish',
        lastPublishedSignature,
      }),
    [
      form,
      frozenPreflight,
      lastPublishedSignature,
      sessionInstanceId,
      status,
      uncertainCommand,
    ],
  );

  const preflightImpacts = useMemo(
    () =>
      frozenPreflight
        ? buildPreflightRecommendationImpacts(frozenPreflight.out.preflight, status)
        : [],
    [frozenPreflight, status],
  );

  const confirmBindingValidation = useMemo(() => {
    if (confirmMode.kind === 'select_formal') {
      return validateStoreVersionBinding(confirmMode.target, status, sessionInstanceId, 'select');
    }
    if (confirmMode.kind === 'revoke') {
      return validateStoreVersionBinding(confirmMode.target, status, sessionInstanceId, 'revoke');
    }
    if (confirmMode.kind === 'select_demo') {
      if (!status) return { valid: false, reason: '尚未核实最新资料状态。' };
      if (!status.writable) return { valid: false, reason: '当前工作空间为只读模式。' };
      if (!status.suite_authorized) {
        return { valid: false, reason: '预置客服套件未获授权或已停用，无法启用演示模式。' };
      }
      return { valid: true };
    }
    if (confirmMode.kind === 'select_none') {
      if (!status) return { valid: false, reason: '尚未核实最新资料状态。' };
      if (!status.writable) return { valid: false, reason: '当前工作空间为只读模式。' };
      return { valid: true };
    }
    return { valid: true };
  }, [confirmMode, sessionInstanceId, status]);

  const recordUncertain = useCallback(
    (cmd: PendingUncertainPresalesCommand) => {
      saveStoredUncertainPresalesCommand(client, cmd);
      setUncertainCommand(cmd);
    },
    [client],
  );

  const clearUncertain = useCallback(() => {
    clearStoredUncertainPresalesCommand(client, latestInstanceIdRef.current);
    setUncertainCommand(null);
  }, [client]);

  const submitPublish = useCallback(async (): Promise<boolean> => {
    if (writeInFlightRef.current) {
      return false;
    }
    setActionError('');
    setActionNotice('');

    if (!frozenPreflight) {
      setActionError('请先执行只读预检后再确认发布。');
      return false;
    }
    if (!publishability.canPublish) {
      setActionError(publishability.blockedReason || '当前预检结果不满足发布条件。');
      return false;
    }
    if (!publishConfirmed) {
      setActionError('请先勾选明确确认项，再提交正式单店资料发布。');
      return false;
    }

    const report = frozenPreflight.out.preflight;
    const expectedInstance = latestInstanceIdRef.current;

    if (
      !publishCmdTrackerRef.current ||
      publishCmdTrackerRef.current.signature !== frozenPreflight.signature
    ) {
      publishCmdTrackerRef.current = {
        signature: frozenPreflight.signature,
        commandId: nextCommandId('presales-pub'),
      };
    }
    const commandId = publishCmdTrackerRef.current.commandId;

    const payload: PresalesPublishArgs = {
      command_id: commandId,
      expected_backend_instance_id: expectedInstance,
      expected_workspace_id: frozenPreflight.workspaceId,
      expected_subject: frozenPreflight.subject,
      confirmed: true,
      root_ref: frozenPreflight.out.root_ref,
      sub_dir: frozenPreflight.out.sub_dir,
      store: report.store,
      team: report.team,
      brands: report.brands,
      revision: report.revision,
      source_digest: report.source_digest,
      preflight_digest: report.preflight_digest,
    };

    writeInFlightRef.current = true;
    statusAbortRef.current?.abort();
    setWriteSubmitting(true);
    const ctrl = new AbortController();
    writeAbortRef.current = ctrl;

    try {
      const out = await commitPresalesPublish(client, payload, ctrl.signal);
      if (!mountedRef.current || ctrl.signal.aborted) {
        return false;
      }
      if (handleObservedInstance(out.instance_id)) {
        return false;
      }
      saveStoredLastPublishedSignature(client, expectedInstance, frozenPreflight.signature);
      setLastPublishedSignature(frozenPreflight.signature);
      setFrozenPreflight(null);
      publishCmdTrackerRef.current = null;
      clearUncertain();
      setPublishConfirmed(false);

      const latest = await refreshStatus();
      const notice = out.replayed
        ? `已按原命令核实店铺 ${out.version.store}/${out.version.team} v${out.version.revision} 发布结果（幂等回放），并已刷新状态。`
        : `店铺 ${out.version.store}/${out.version.team} v${out.version.revision} 已启用，${latest ? '资料状态已更新。' : '当前咨询尚未同步，请只重试同步。'}`;
      setActionNotice(notice);
      latestOnMaterialsMutatedRef.current?.({
        action: 'publish',
        replayed: out.replayed,
        status: latest,
        notice,
      });
      return true;
    } catch (err: unknown) {
      if (!mountedRef.current || ctrl.signal.aborted) {
        return false;
      }
      if (err instanceof DOMException && err.name === 'AbortError') {
        return false;
      }
      if (isPresalesBackendChangedError(err)) {
        latestOnInstanceMismatchRef.current?.('changed');
        return false;
      }
      const msg = formatPresalesError(err, '发布正式单店资料失败。');
      if (isPresalesUncertainError(err)) {
        recordUncertain({
          action: 'publish',
          actionLabel: '发布正式单店资料',
          payload,
          commandId,
          backendInstanceId: expectedInstance,
          workspaceId: payload.expected_workspace_id,
          subject: payload.expected_subject,
          summary: `店铺 ${payload.store} / 团队 ${payload.team} · v${payload.revision}`,
          errorMessage: msg,
          createdAt: new Date().toISOString(),
        });
        setActionError(
          `发布回执丢失或超时（已禁止自动重发和重复发布）：${msg}。请使用原命令编号核查回执或先只读核对状态。`,
        );
      } else {
        publishCmdTrackerRef.current = null;
        setPublishConfirmed(false);
        setActionError(msg);
        // 确定性拒绝/冲突后刷新实时状态（原生效资料不变）
        void refreshStatus({ silent: true });
      }
      return false;
    } finally {
      if (writeAbortRef.current === ctrl) {
        writeAbortRef.current = null;
      }
      writeInFlightRef.current = false;
      if (mountedRef.current) {
        setWriteSubmitting(false);
      }
    }
  }, [
    clearUncertain,
    client,
    frozenPreflight,
    handleObservedInstance,
    publishConfirmed,
    publishability,
    recordUncertain,
    refreshStatus,
  ]);

  const openSelectFormalConfirm = useCallback(
    (ver: PresalesStoreVersionOut) => {
      const cur = latestStatusRef.current;
      if (!cur) return;
      setActionError('');
      setActionNotice('');
      setActionConfirmed(false);
      setDemoSyntheticConfirmed(false);
      setRevokeStoreWide(false);
      setConfirmMode({
        kind: 'select_formal',
        target: {
          store: ver.store,
          team: ver.team,
          revision: ver.revision,
          sourceDigest: ver.source_digest,
          brands: ver.brands ?? [],
          expiresAt: ver.expires_at,
          currency: ver.currency,
          backendInstanceId: latestInstanceIdRef.current,
          workspaceId: cur.workspace.workspace_id,
          subject: cur.subject,
        },
      });
    },
    [],
  );

  const openSelectDemoConfirm = useCallback(() => {
    setActionError('');
    setActionNotice('');
    setActionConfirmed(false);
    setDemoSyntheticConfirmed(false);
    setRevokeStoreWide(false);
    setConfirmMode({ kind: 'select_demo' });
  }, []);

  const openSelectNoneConfirm = useCallback(() => {
    setActionError('');
    setActionNotice('');
    setActionConfirmed(false);
    setDemoSyntheticConfirmed(false);
    setRevokeStoreWide(false);
    setConfirmMode({ kind: 'select_none' });
  }, []);

  const openRevokeConfirm = useCallback((ver: PresalesStoreVersionOut) => {
    const cur = latestStatusRef.current;
    if (!cur) return;
    setActionError('');
    setActionNotice('');
    setActionConfirmed(false);
    setDemoSyntheticConfirmed(false);
    setRevokeStoreWide(false);
    setConfirmMode({
      kind: 'revoke',
      target: {
        store: ver.store,
        team: ver.team,
        revision: ver.revision,
        sourceDigest: ver.source_digest,
        brands: ver.brands ?? [],
        expiresAt: ver.expires_at,
        currency: ver.currency,
        backendInstanceId: latestInstanceIdRef.current,
        workspaceId: cur.workspace.workspace_id,
        subject: cur.subject,
      },
    });
  }, []);

  const cancelConfirmMode = useCallback(() => {
    setConfirmMode({ kind: 'none' });
    setActionConfirmed(false);
    setDemoSyntheticConfirmed(false);
    setRevokeStoreWide(false);
  }, []);

  const submitConfirmedModeAction = useCallback(async (): Promise<boolean> => {
    if (writeInFlightRef.current) {
      return false;
    }
    setActionError('');
    setActionNotice('');

    if (confirmMode.kind === 'none') {
      return false;
    }
    if (!confirmBindingValidation.valid) {
      setActionError(confirmBindingValidation.reason || '当前绑定已失效，请刷新后重试。');
      return false;
    }
    if (!actionConfirmed) {
      setActionError('请先勾选明确确认项后再执行操作。');
      return false;
    }
    if (confirmMode.kind === 'select_demo' && !demoSyntheticConfirmed) {
      setActionError('启用合成演示模式必须勾选双重明确确认项，确认不会将其当作真实门店事实。');
      return false;
    }

    const curStatus = latestStatusRef.current;
    if (!curStatus) {
      setActionError('尚未获取到最新工作区状态，请先刷新。');
      return false;
    }

    const expectedInstance = latestInstanceIdRef.current;
    const ctrl = new AbortController();
    writeAbortRef.current = ctrl;
    statusAbortRef.current?.abort();
    writeInFlightRef.current = true;
    setWriteSubmitting(true);

    try {
      if (confirmMode.kind === 'revoke') {
        const t = confirmMode.target;
        const commandId = nextCommandId('presales-rev');
        const payload: PresalesRevokeArgs = {
          command_id: commandId,
          expected_backend_instance_id: expectedInstance,
          expected_workspace_id: t.workspaceId,
          expected_subject: t.subject,
          confirmed: true,
          store: t.store,
          team: t.team,
          expected_revision: t.revision,
          expected_source_digest: t.sourceDigest,
          ...(revokeStoreWide ? { revoke_store_wide: true } : {}),
        };
        try {
          const out = await commitPresalesRevoke(client, payload, ctrl.signal);
          if (!mountedRef.current || ctrl.signal.aborted) return false;
          if (handleObservedInstance(out.instance_id)) return false;

          clearUncertain();
          cancelConfirmMode();
          setCurrentCheck(null);
          const latest = await refreshStatus();
          const notice = `已撤销店铺 ${out.store}（团队 ${out.team}，v${out.revoked_revision}）资料授权${out.revoke_store_wide ? '（含整店全部团队）' : ''}${out.active_affected ? '，当前生效资料已立即停用且绝不回退演示' : ''}，并已刷新最新状态。`;
          setActionNotice(notice);
          latestOnMaterialsMutatedRef.current?.({
            action: 'revoke',
            replayed: out.replayed,
            status: latest,
            notice,
          });
          return true;
        } catch (err: unknown) {
          if (!mountedRef.current || ctrl.signal.aborted) return false;
          if (err instanceof DOMException && err.name === 'AbortError') return false;
          if (isPresalesBackendChangedError(err)) {
            latestOnInstanceMismatchRef.current?.('changed');
            return false;
          }
          const msg = formatPresalesError(err, '撤销单店资料授权失败。');
          if (isPresalesUncertainError(err)) {
            recordUncertain({
              action: 'revoke',
              actionLabel: '撤销单店资料授权',
              payload,
              commandId,
              backendInstanceId: expectedInstance,
              workspaceId: payload.expected_workspace_id,
              subject: payload.expected_subject,
              summary: `撤销店铺 ${payload.store} / 团队 ${payload.team} · v${payload.expected_revision}`,
              errorMessage: msg,
              createdAt: new Date().toISOString(),
            });
            setActionError(
              `撤权回执丢失或超时（已禁止自动重发）：${msg}。请使用原命令复核回执或只读核对状态。`,
            );
          } else {
            setActionError(msg);
            void refreshStatus({ silent: true });
          }
          return false;
        }
      }

      // select: formal / demo / none
      const commandId = nextCommandId('presales-sel');
      let payload: PresalesSelectArgs;
      let summary = '';
      if (confirmMode.kind === 'select_formal') {
        const t = confirmMode.target;
        payload = {
          command_id: commandId,
          expected_backend_instance_id: expectedInstance,
          expected_workspace_id: t.workspaceId,
          expected_subject: t.subject,
          confirmed: true,
          mode: 'formal',
          store: t.store,
          team: t.team,
          expected_revision: t.revision,
          expected_source_digest: t.sourceDigest,
        };
        summary = `切换至正式店铺 ${t.store} / 团队 ${t.team} · v${t.revision}`;
      } else if (confirmMode.kind === 'select_demo') {
        payload = {
          command_id: commandId,
          expected_backend_instance_id: expectedInstance,
          expected_workspace_id: curStatus.workspace.workspace_id,
          expected_subject: curStatus.subject,
          confirmed: true,
          mode: 'demo',
          allow_synthetic_demo: true,
        };
        summary = '切换为合成演示演练模式';
      } else {
        payload = {
          command_id: commandId,
          expected_backend_instance_id: expectedInstance,
          expected_workspace_id: curStatus.workspace.workspace_id,
          expected_subject: curStatus.subject,
          confirmed: true,
          mode: 'none',
        };
        summary = '清空当前资料选择（回到未配置态）';
      }

      try {
        const out = await commitPresalesSelect(client, payload, ctrl.signal);
        if (!mountedRef.current || ctrl.signal.aborted) return false;
        if (handleObservedInstance(out.instance_id)) return false;

        clearUncertain();
        cancelConfirmMode();
        setCurrentCheck(null);
        const latest = await refreshStatus();
        const notice =
          out.mode === 'formal' && out.version
            ? `已切换生效资料至正式店铺 ${out.version.store}/${out.version.team} v${out.version.revision}，并已刷新最新状态。`
            : out.mode === 'demo'
              ? '已按双重确认切换为合成演示演练模式（非正式门店事实），并已刷新最新状态。'
              : '已清空当前工作区资料选择，回到未配置态，并已刷新最新状态。';
        setActionNotice(notice);
        latestOnMaterialsMutatedRef.current?.({
          action: 'select',
          replayed: out.replayed,
          status: latest,
          notice,
        });
        return true;
      } catch (err: unknown) {
        if (!mountedRef.current || ctrl.signal.aborted) return false;
        if (err instanceof DOMException && err.name === 'AbortError') return false;
        if (isPresalesBackendChangedError(err)) {
          latestOnInstanceMismatchRef.current?.('changed');
          return false;
        }
        const msg = formatPresalesError(err, '切换单店资料失败，已保留原有生效资料。');
        if (isPresalesUncertainError(err)) {
          recordUncertain({
            action: 'select',
            actionLabel: '切换单店资料来源',
            payload,
            commandId,
            backendInstanceId: expectedInstance,
            workspaceId: payload.expected_workspace_id,
            subject: payload.expected_subject,
            summary,
            errorMessage: msg,
            createdAt: new Date().toISOString(),
          });
          setActionError(
            `切换回执丢失或超时（已禁止自动重发）：${msg}。请使用原命令复核回执或先只读核对状态。`,
          );
        } else {
          // 切换失败绝不乐观修改当前状态，保留原资料并同步最新状态
          setActionError(`${msg}（当前原生效资料已保留。）`);
          void refreshStatus({ silent: true });
        }
        return false;
      }
    } finally {
      if (writeAbortRef.current === ctrl) {
        writeAbortRef.current = null;
      }
      writeInFlightRef.current = false;
      if (mountedRef.current) {
        setWriteSubmitting(false);
      }
    }
  }, [
    actionConfirmed,
    cancelConfirmMode,
    clearUncertain,
    client,
    confirmBindingValidation,
    confirmMode,
    demoSyntheticConfirmed,
    handleObservedInstance,
    recordUncertain,
    refreshStatus,
    revokeStoreWide,
  ]);

  const verifyUncertainReadOnly = useCallback(async () => {
    if (!uncertainCommand || verifyingUncertain) return;
    setVerifyingUncertain(true);
    setActionError('');
    try {
      const latest = await refreshStatus();
      if (!mountedRef.current) return;
      const summary = summarizeUncertainReadOnly(uncertainCommand, latest);
      const updated: PendingUncertainPresalesCommand = {
        ...uncertainCommand,
        verifiedSummary: summary,
      };
      recordUncertain(updated);
    } finally {
      if (mountedRef.current) {
        setVerifyingUncertain(false);
      }
    }
  }, [recordUncertain, refreshStatus, uncertainCommand, verifyingUncertain]);

  const replayUncertainCommand = useCallback(async (): Promise<boolean> => {
    if (!uncertainCommand || writeInFlightRef.current || replayingUncertain) {
      return false;
    }
    const cmd = uncertainCommand;
    statusAbortRef.current?.abort();
    writeInFlightRef.current = true;
    setReplayingUncertain(true);
    setActionError('');
    setActionNotice('');

    const ctrl = new AbortController();
    writeAbortRef.current = ctrl;

    try {
      if (cmd.action === 'publish') {
        const out = await commitPresalesPublish(client, cmd.payload, ctrl.signal);
        if (!mountedRef.current || ctrl.signal.aborted) return false;
        if (handleObservedInstance(out.instance_id)) return false;

        const sig = buildPublishSignature({
          backendInstanceId: cmd.backendInstanceId,
          workspaceId: cmd.payload.expected_workspace_id,
          subject: cmd.payload.expected_subject,
          rootRef: cmd.payload.root_ref,
          subDir: cmd.payload.sub_dir,
          store: cmd.payload.store,
          team: cmd.payload.team,
          brands: cmd.payload.brands,
          revision: cmd.payload.revision,
          sourceDigest: cmd.payload.source_digest,
          preflightDigest: cmd.payload.preflight_digest,
        });
        saveStoredLastPublishedSignature(client, cmd.backendInstanceId, sig);
        setLastPublishedSignature(sig);
        publishCmdTrackerRef.current = null;
        clearUncertain();
        setPublishConfirmed(false);
        const latest = await refreshStatus();
        const notice = `已按原命令（${cmd.commandId}）核实店铺 ${out.version.store}/${out.version.team} v${out.version.revision} 发布结果${out.replayed ? '（幂等回放，未重复发布）' : ''}，并已刷新状态。`;
        setActionNotice(notice);
        latestOnMaterialsMutatedRef.current?.({
          action: 'publish',
          replayed: out.replayed,
          status: latest,
          notice,
        });
        return true;
      }

      if (cmd.action === 'revoke') {
        const out = await commitPresalesRevoke(client, cmd.payload, ctrl.signal);
        if (!mountedRef.current || ctrl.signal.aborted) return false;
        if (handleObservedInstance(out.instance_id)) return false;

        clearUncertain();
        cancelConfirmMode();
        setCurrentCheck(null);
        const latest = await refreshStatus();
        const notice = `已按原命令（${cmd.commandId}）核实店铺 ${out.store}/${out.team} v${out.revoked_revision} 撤权结果${out.replayed ? '（幂等回放）' : ''}，并已刷新状态。`;
        setActionNotice(notice);
        latestOnMaterialsMutatedRef.current?.({
          action: 'revoke',
          replayed: out.replayed,
          status: latest,
          notice,
        });
        return true;
      }

      const out = await commitPresalesSelect(client, cmd.payload, ctrl.signal);
      if (!mountedRef.current || ctrl.signal.aborted) return false;
      if (handleObservedInstance(out.instance_id)) return false;

      clearUncertain();
      cancelConfirmMode();
      setCurrentCheck(null);
      const latest = await refreshStatus();
      const notice = `已按原命令（${cmd.commandId}）核实资料切换结果${out.replayed ? '（幂等回放）' : ''}，并已刷新状态。`;
      setActionNotice(notice);
      latestOnMaterialsMutatedRef.current?.({
        action: 'select',
        replayed: out.replayed,
        status: latest,
        notice,
      });
      return true;
    } catch (err: unknown) {
      if (!mountedRef.current || ctrl.signal.aborted) return false;
      if (err instanceof DOMException && err.name === 'AbortError') return false;
      if (isPresalesBackendChangedError(err)) {
        latestOnInstanceMismatchRef.current?.('changed');
        return false;
      }
      const msg = formatPresalesError(err, '按原命令复核回执失败。');
      if (isPresalesUncertainError(err)) {
        recordUncertain({
          ...cmd,
          errorMessage: msg,
        });
        setActionError(`原命令复核仍未收到确认回执：${msg}。已保留原 command_id，请稍后重试或只读核对。`);
      } else {
        recordUncertain({
          ...cmd,
          verifiedSummary: `原命令复核返回明确拒绝：${msg}`,
        });
        setActionError(`原命令复核返回明确错误：${msg}`);
        void refreshStatus({ silent: true });
      }
      return false;
    } finally {
      if (writeAbortRef.current === ctrl) {
        writeAbortRef.current = null;
      }
      writeInFlightRef.current = false;
      if (mountedRef.current) {
        setReplayingUncertain(false);
      }
    }
  }, [
    cancelConfirmMode,
    clearUncertain,
    client,
    handleObservedInstance,
    recordUncertain,
    refreshStatus,
    replayingUncertain,
    uncertainCommand,
  ]);

  const dismissUncertainCommand = useCallback(() => {
    clearUncertain();
    publishCmdTrackerRef.current = null;
    setActionError('');
  }, [clearUncertain]);

  const resetTransientConsentsOnClose = useCallback(() => {
    // 关闭弹窗绝不视作同意，并清空临时勾选态与待确认选择，但保留表单草稿与待核查原命令
    cancelPreflight();
    setConfirmMode({ kind: 'none' });
    setActionConfirmed(false);
    setDemoSyntheticConfirmed(false);
    setRevokeStoreWide(false);
  }, [cancelPreflight]);

  const displayState: PresalesDisplayState = useMemo(
    () =>
      classifyPresalesStatus({
        availability,
        status,
        loading: statusLoading,
        loadError: statusError,
        capabilities: capabilities ?? null,
      }),
    [availability, capabilities, status, statusError, statusLoading],
  );

  return {
    availability,
    status,
    statusLoading,
    statusError,
    lastRefreshedAt,
    displayState,
    currentLoading,
    currentCheck,
    form,
    selectRootAndCandidate,
    preflightLoading,
    preflightError,
    frozenPreflight,
    preflightImpacts,
    publishability,
    publishConfirmed,
    setPublishConfirmed,
    confirmMode,
    confirmBindingValidation,
    actionConfirmed,
    setActionConfirmed,
    demoSyntheticConfirmed,
    setDemoSyntheticConfirmed,
    revokeStoreWide,
    setRevokeStoreWide,
    writeSubmitting,
    actionError,
    actionNotice,
    uncertainCommand,
    verifyingUncertain,
    replayingUncertain,
    refreshStatus,
    verifyCurrent,
    runPreflight,
    restartImport,
    submitPublish,
    openSelectFormalConfirm,
    openSelectDemoConfirm,
    openSelectNoneConfirm,
    openRevokeConfirm,
    cancelConfirmMode,
    submitConfirmedModeAction,
    verifyUncertainReadOnly,
    replayUncertainCommand,
    dismissUncertainCommand,
    resetTransientConsentsOnClose,
  };
}

export type PresalesController = ReturnType<typeof usePresalesController>;
