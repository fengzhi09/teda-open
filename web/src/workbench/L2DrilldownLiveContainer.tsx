import { BrandLink } from '../components/BrandMark';
import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { nextCommandId, type TedaWebClient } from '../api/client';
import { goalTaskRows, matchesTaskScope } from '../hooks/workbenchTaskScope';
import { checkCopy, checkDigest, checkFile, frozenDelivery, type FrozenDelivery } from './L2DrilldownDelivery';
import { subscribeTaskStream } from '../api/stream';
import type {
  BoardGoal,
  TaskArtifactOut,
  TaskDeliveryPreviewFileOut,
  TaskDetailOut,
  TaskEventOut,
  TaskSummaryOut,
  TasksSteerPreviewOut,
} from '../api/types';
import {
  L2DrilldownView,
  STREAM_TAB_ID,
  type L2BotOption,
  type L2WorkspaceTab,
} from './L2DrilldownView';
import {
  DEFAULT_WORKBENCH_URL_STATE,
  readWorkbenchUrlStateFromLocation,
  serializeWorkbenchUrlState,
  type C1ListTab,
  type WorkbenchUrlState,
} from './urlState';

export type L2DrilldownLiveContainerProps = {
  client: TedaWebClient;
  instanceId: string;
  workspaceId: string;
  selectedGoal: BoardGoal | null;
  showHome?: boolean;
  serviceUnavailable?: string;
  retryService?: () => void;
  goals?: BoardGoal[];
  initialTaskId?: string;
  initialBotRef?: string;
  initialFileRef?: string;
  taskDetail: TaskDetailOut | null;
  taskEvents: TaskEventOut[];
} & (
  | { source: 'board'; onBackToL3?: never; canCall: (name: string) => boolean }
  | { source?: 'workbench'; onBackToL3: () => void; canCall?: never }
);

export function L2DrilldownLiveContainer(props: L2DrilldownLiveContainerProps) {
  const scope = JSON.stringify([props.instanceId, props.workspaceId, props.selectedGoal?.id, props.initialTaskId]);
  return <L2TaskLoader key={scope} {...props} />;
}

function L2TaskLoader({
  client,
  instanceId,
  workspaceId,
  selectedGoal,
  showHome,
  serviceUnavailable,
  retryService,
  goals,
  initialTaskId,
  initialBotRef,
  initialFileRef,
  taskDetail: propTaskDetail,
  taskEvents: propTaskEvents,
  source,
  canCall,
  onBackToL3,
}: L2DrilldownLiveContainerProps) {
  // 看板按工程和任务订阅读取，路由也由原看板维护。
  const fromBoard = source === 'board';
  const initialUrl = useMemo(() => fromBoard ? DEFAULT_WORKBENCH_URL_STATE : readWorkbenchUrlStateFromLocation(), [fromBoard]);
  const [taskSummaries, setTaskSummaries] = useState<TaskSummaryOut[]>([]);
  const [selectedTaskId, setSelectedTaskId] = useState<string>(
    initialTaskId || initialUrl.task || propTaskDetail?.task_id || '',
  );
  const [loadedTask, setLoadedTask] = useState<TaskDetailOut | null>(null);
  const [loadedEvents, setLoadedEvents] = useState<TaskEventOut[]>([]);
  const [loadingTasks, setLoadingTasks] = useState(false);
  const [loadError, setLoadError] = useState('');
  const [retry, setRetry] = useState(0);
  const [checkedAt, setCheckedAt] = useState('');

  const ownerTaskIds = useMemo(() => new Set(goalTaskRows(selectedGoal).map(row => row.task_id)), [selectedGoal]);
  const [startingTaskId] = useState(selectedTaskId);
  const [initialRun, setInitialRun] = useState(initialUrl.run);

  useEffect(() => {
    if (fromBoard) return;
    if (serviceUnavailable) {
      setLoadError(serviceUnavailable);
      setLoadingTasks(false);
      return;
    }
    const ctrl = new AbortController();
    setLoadingTasks(true);
    setLoadError('');
    client
      .listTasks({ limit: 30 }, ctrl.signal)
      .then(res => {
        if (ctrl.signal.aborted) return;
        if (res.instance_id !== instanceId) throw new Error('任务清单来自另一后台，请刷新。');
        const list = selectedGoal ? (res.tasks ?? []).filter(t => ownerTaskIds.has(t.task_id)) : res.tasks ?? [];
        setTaskSummaries(list);
        setCheckedAt(new Date().toLocaleTimeString());
        if (!selectedTaskId && !propTaskDetail && list.length > 0) {
          setSelectedTaskId(list[0].task_id);
        }
      })
      .catch(err => {
        if (!ctrl.signal.aborted) {
          setLoadError(err instanceof Error ? err.message : '读取真实任务列表失败');
        }
      })
      .finally(() => {
        if (!ctrl.signal.aborted) setLoadingTasks(false);
      });
    return () => ctrl.abort();
  }, [client, fromBoard, instanceId, ownerTaskIds, propTaskDetail, selectedGoal, selectedTaskId, retry, serviceUnavailable]);

  const effectiveTaskId = selectedTaskId || propTaskDetail?.task_id || '';
  const usePropTask = fromBoard || Boolean(
    propTaskDetail &&
    propTaskDetail.task_id === effectiveTaskId &&
    propTaskEvents.length > 0 &&
    (propTaskDetail.subtasks?.length ?? 0) > 0,
  );

  useEffect(() => {
    if (serviceUnavailable || !effectiveTaskId || usePropTask) {
      setLoadedTask(null);
      setLoadedEvents([]);
      return;
    }
    const ctrl = new AbortController();
    let disposed = false;
    let pollTimer: number | null = null;
    setLoadError('');

    let lastRevision = -1;
    const receive = (detail: TaskDetailOut, events: TaskEventOut[]) => {
      if (disposed) return;
      if (!detail || detail.instance_id !== instanceId ||
          !matchesTaskScope(detail, effectiveTaskId, instanceId, selectedGoal?.id ?? null)) {
        setLoadError('任务记录与当前目标或后台不一致，请返回原目标刷新。');
        return;
      }
      if (detail.revision < lastRevision) return;
      lastRevision = detail.revision;
      setLoadError('');
      setCheckedAt(new Date().toLocaleTimeString());
      setLoadedTask(detail);
      setLoadedEvents(events);
    };
    const fetchOnce = () => {
      Promise.all([
        client.getTask(effectiveTaskId, ctrl.signal),
        client.getTaskEvents({ task_id: effectiveTaskId, after_seq: 0, limit: 200 }, ctrl.signal),
      ])
        .then(([detail, evOut]) => {
          if (ctrl.signal.aborted || disposed) return;
          if (evOut.task_id !== effectiveTaskId || evOut.instance_id !== instanceId) {
            throw new Error('事件与当前任务或后台不一致，请刷新。');
          }
          receive(detail, evOut.events ?? []);
        })
        .catch(err => {
          if (!ctrl.signal.aborted && !disposed) {
            setLoadError(err instanceof Error ? err.message : '读取真实 L2 任务详情失败');
          }
        });
    };

    fetchOnce();

    // A1: 优先使用实时 SSE 流式推送（/web/api/stream?kind=task），断连或不支持时自动降级轮询
    const unsub = subscribeTaskStream({
      taskId: effectiveTaskId,
      onData: payload => {
        if (payload?.detail) receive(payload.detail, payload.events ?? []);
      },
      onError: () => {
        if (disposed || pollTimer !== null) return;
        pollTimer = window.setInterval(fetchOnce, 2000);
      },
    });

    return () => {
      disposed = true;
      ctrl.abort();
      unsub();
      if (pollTimer !== null) window.clearInterval(pollTimer);
    };
  }, [client, effectiveTaskId, instanceId, selectedGoal?.id, usePropTask, retry, serviceUnavailable]);

  const taskDetail = usePropTask ? propTaskDetail : loadedTask;
  const taskEvents = usePropTask ? propTaskEvents : loadedEvents;
  useEffect(() => {
    if (taskDetail?.task_id === startingTaskId && !initialRun) setInitialRun(taskDetail.runs?.[0]?.run ?? '');
  }, [initialRun, startingTaskId, taskDetail]);
  if (!taskDetail || !matchesTaskScope(taskDetail, effectiveTaskId, instanceId, selectedGoal?.id ?? null)) {
    if (fromBoard) return null;
    const noTask = selectedGoal && !ownerTaskIds.size && !effectiveTaskId;
    const waiting = !loadError && (loadingTasks || effectiveTaskId);
    return (
      <section className="l2c1-shell" aria-label="任务记录">
        <header className="l2c1-topbar">
          {showHome && <BrandLink />}
          <button type="button" className="btn btn-sm" onClick={onBackToL3}>← 返回目标</button>
          <strong>执行进度</strong>
        </header>
        <div className="task-progress-empty">
          <h2>{selectedGoal?.title || '工程任务'}</h2>
          <p role="status">{waiting ? '正在读取任务记录…' : noTask ? '尚未启动，没有关联任务。' :
            loadError ? '暂时无法核实执行状态。' : '当前没有可读取的任务记录。'}</p>
          {loadError && <p role="alert">{serviceUnavailable || '执行服务读取失败。'}{checkedAt ? `上次核对 ${checkedAt}` : '暂无成功读取记录。'}</p>}
          {!waiting && <div>
            {noTask && <button type="button" className="btn btn-primary" onClick={onBackToL3}>返回目标继续规划</button>}
            <button type="button" className="btn" onClick={() => { if (serviceUnavailable) retryService?.(); else setRetry(n => n + 1); }}>重新读取</button>
          </div>}
          <details><summary>诊断信息</summary>
            <p>L2 执行与 L1 工具 · ui.tasks.list / get / events</p>
            {loadError && <p>{loadError}</p>}
          </details>
        </div>
      </section>
    );
  }

  const owner = selectedGoal ?? goals?.find(g => goalTaskRows(g).some(row => row.task_id === effectiveTaskId)) ?? null;
  const latestRun = taskDetail.runs?.[0]?.run ?? '';
  const delivery = !canCall || (canCall('ui.tasks.delivery.preview.list') && canCall('ui.tasks.delivery.preview.read'))
    ? frozenDelivery(taskDetail, owner, instanceId) : null;
  const restore = effectiveTaskId === startingTaskId && (!initialRun || initialRun === latestRun);
  const scope = JSON.stringify([owner?.id, owner?.revision, effectiveTaskId, latestRun, taskDetail.grant_epoch, delivery,
    taskDetail.artifacts?.map(item => [item.ref, item.candidate_id, item.patch_digest])]);
  return (
    <L2DrilldownRun key={scope} showHome={showHome} client={client} instanceId={instanceId} workspaceId={workspaceId}
      taskDetail={taskDetail} taskEvents={taskEvents} boundGoalId={owner?.id} latestRun={latestRun}
      taskSummaries={taskSummaries} setSelectedTaskId={setSelectedTaskId} setLoadedTask={setLoadedTask}
      initialBotRef={restore ? initialBotRef : undefined} initialFileRef={restore ? initialFileRef : undefined}
      initialUrl={restore ? initialUrl : DEFAULT_WORKBENCH_URL_STATE} delivery={delivery} loadError={loadError}
      canCall={canCall} onBackToL3={onBackToL3} />
  );
}

function L2DrilldownRun({
  client, instanceId, workspaceId, taskDetail, taskEvents, boundGoalId, latestRun, taskSummaries, setSelectedTaskId,
  showHome, setLoadedTask, initialBotRef, initialFileRef, initialUrl, delivery: initialDelivery, loadError, canCall, onBackToL3,
}: {
  client: TedaWebClient;
  instanceId: string;
  workspaceId: string;
  taskDetail: TaskDetailOut;
  taskEvents: TaskEventOut[];
  boundGoalId?: string;
  latestRun: string;
  taskSummaries: TaskSummaryOut[];
  setSelectedTaskId: (taskId: string) => void;
  setLoadedTask: (task: TaskDetailOut) => void;
  initialBotRef?: string;
  initialFileRef?: string;
  initialUrl: WorkbenchUrlState;
  delivery: FrozenDelivery | null;
  loadError: string;
  canCall?: (name: string) => boolean;
  showHome?: boolean;
  onBackToL3?: () => void;
}) {
  const fromBoard = !onBackToL3;
  // 运行或交付绑定变化时由上层更换 key，旧请求不能再改写新运行的页签。
  const [delivery] = useState(initialDelivery);
  const reads = useRef(new Map<string, AbortController>());
  useEffect(() => {
    const pending = reads.current;
    return () => {
      pending.forEach(controller => controller.abort());
      pending.clear();
    };
  }, [client]);
  const [previewFiles, setPreviewFiles] = useState<TaskDeliveryPreviewFileOut[]>([]);
  const [previewError, setPreviewError] = useState(
    !delivery && (initialFileRef || initialUrl.file) ? '无法核对这份文件的交付版本，请返回原目标刷新。' : '',
  );

  // 多页签状态：左侧主画布支持常驻「命令流」+ 多个满高度 Diff / 产物页签
  const [openTabs, setOpenTabs] = useState<L2WorkspaceTab[]>([]);
  const [activeLeftTabId, setActiveLeftTabId] = useState<string>(STREAM_TAB_ID);

  const [activeBotRef, setActiveBotRef] = useState<string>(initialBotRef || initialUrl.bot || taskDetail.profile_ref || 'dev');
  const [c1Tab, setC1Tab] = useState<C1ListTab>(initialUrl.c1Tab);
  const [anchorSeq, setAnchorSeq] = useState<number>(initialUrl.anchor);

  const upsertTab = useCallback((nextTab: L2WorkspaceTab) => {
    setOpenTabs(prev => {
      const idx = prev.findIndex(t => t.id === nextTab.id);
      if (idx >= 0) {
        const copy = [...prev];
        copy[idx] = nextTab;
        return copy;
      }
      return [...prev, nextTab];
    });
  }, []);

  const handleCloseTab = useCallback((tabId: string) => {
    reads.current.get(tabId)?.abort();
    reads.current.delete(tabId);
    const remaining = openTabs.filter(t => t.id !== tabId);
    setOpenTabs(remaining);
    setActiveLeftTabId(cur => cur === tabId ? remaining.at(-1)?.id ?? STREAM_TAB_ID : cur);
  }, [openTabs]);

  const readTab = useCallback((
    tab: L2WorkspaceTab, read: (signal: AbortSignal) => Promise<Partial<L2WorkspaceTab>>,
  ) => {
    setActiveLeftTabId(tab.id);
    if (tab.anchorSeq) setAnchorSeq(tab.anchorSeq);
    if (reads.current.has(tab.id)) return;
    const ctrl = new AbortController();
    reads.current.set(tab.id, ctrl);
    upsertTab({ ...tab, loading: true });
    read(ctrl.signal).then(result => {
      if (!ctrl.signal.aborted) upsertTab({ ...tab, ...result });
    }).catch(err => {
      if (!ctrl.signal.aborted) upsertTab({ ...tab, error: err instanceof Error ? err.message : '读取失败，请重试。' });
    }).finally(() => {
      if (reads.current.get(tab.id) === ctrl) reads.current.delete(tab.id);
    });
  }, [upsertTab]);

  const handleSelectChangedFile = useCallback((file: TaskDeliveryPreviewFileOut) => {
    if (!delivery) return;
    readTab({
      id: `file:${file.file_ref}`, kind: 'diff', title: file.rel_path,
      additions: file.additions, deletions: file.deletions, anchorSeq: file.anchor_event_seq,
    }, async signal => {
      const res = await client.readTaskDeliveryPreview({ ...delivery.request, file_ref: file.file_ref }, signal);
      await checkFile(delivery, file, res);
      return {
        unifiedDiff: res.unified_diff, content: res.data, anchorSeq: res.anchor_event_seq ?? file.anchor_event_seq,
        download: { name: file.rel_path.split('/').pop()!, sha256: file.sha256 },
      };
    });
  }, [client, delivery, readTab]);

  const handleOpenArtifact = (art: TaskArtifactOut) => {
    const isPatch = art.kind === 'patch';
    readTab({
      id: `art:${art.ref}`, kind: 'artifact', title: isPatch ? '候选补丁 (patch)' : '独立验收报告',
      subtitle: art.ref, anchorSeq: art.anchor_event_seq,
    }, async signal => {
      if (canCall && !canCall('ui.artifacts.get')) throw new Error('当前工程未开放产物读取。');
      if (!latestRun || art.run !== latestRun || !art.candidate_id || !art.patch_digest ||
          (taskDetail.coding_sop?.patch_digest && art.patch_digest !== taskDetail.coding_sop.patch_digest) ||
          (delivery && (art.candidate_id !== delivery.request.expected_candidate_id ||
            art.patch_digest !== delivery.request.expected_patch_digest))) {
        throw new Error('产物与当前运行不一致，请刷新原任务。');
      }
      const res = await client.getArtifact({
        task_id: taskDetail.task_id, ref: art.ref, expected_run: latestRun, expected_candidate_id: art.candidate_id,
        expected_patch_digest: art.patch_digest, expected_verifier_digest: art.verifier_digest || taskDetail.verifier_digest,
      }, signal);
      const binding = res.binding;
      const text = res.data ?? res.content ?? '';
      if (!res.eof || res.instance_id !== instanceId || !binding?.verified || !binding.current_run ||
          binding.kind !== art.kind || !binding.content_digest ||
          (isPatch && binding.content_digest !== art.patch_digest) ||
          (delivery && !isPatch && binding.content_digest !== delivery.reportDigest)) {
        throw new Error('未取回与本次运行一致的完整产物。');
      }
      await checkDigest(text, binding.content_digest);
      return isPatch ? { unifiedDiff: text } : { content: text };
    });
  };

  // 同步真实 L2/L1 状态到 URL hash（#wb?...），F5 刷新原位恢复
  useEffect(() => {
    if (fromBoard) return;
    const activeFileRef = activeLeftTabId.startsWith('file:') ? activeLeftTabId.slice(5) : '';
    const hash = serializeWorkbenchUrlState({
      level: activeFileRef ? 'L1' : 'L2',
      proj: workspaceId,
      goal: boundGoalId ?? '',
      tab: 'chat',
      topic: '',
      bot: activeBotRef,
      task: taskDetail.task_id,
      run: latestRun,
      anchor: anchorSeq,
      file: activeFileRef,
      c1Tab,
      rail: '',
    });
    if (hash && window.location.hash !== hash) {
      window.history.replaceState(null, '', `${window.location.pathname}${hash}`);
    }
  }, [activeBotRef, activeLeftTabId, anchorSeq, c1Tab, fromBoard, latestRun, boundGoalId, taskDetail, workspaceId]);

  useEffect(() => {
    if (!delivery) return;
    const ctrl = new AbortController();
    client.listTaskDeliveryPreview(delivery.request, ctrl.signal)
      .then(res => {
        if (ctrl.signal.aborted) return;
        checkCopy(delivery, res);
        const files = (res.files ?? []).filter(f => f.changed && f.in_allowed_scope && !f.binary &&
          f.file_ref && f.rel_path && /^[0-9a-f]{64}$/.test(f.sha256));
        setPreviewFiles(files);
        const target = initialFileRef || initialUrl.file;
        const matched = files.find(file => file.file_ref === target);
        if (matched) handleSelectChangedFile(matched);
        else if (target) setPreviewError('原文件不属于当前可取回的完整文本，请重新选择。');
      })
      .catch(err => {
        if (!ctrl.signal.aborted) setPreviewError(err instanceof Error ? err.message : '无法核对冻结文件清单。');
      });
    return () => ctrl.abort();
  }, [client, delivery, handleSelectChangedFile, initialFileRef, initialUrl.file]);

  const handlePreviewSteer = useCallback(async (addition: string): Promise<TasksSteerPreviewOut> => {
    return client.previewTaskSteer({
      task_id: taskDetail.task_id,
      expected_workspace_id: workspaceId || undefined,
      expected_workspace_ref: taskDetail.workspace_ref || undefined,
      expected_goal_id: boundGoalId,
      expected_run: latestRun || undefined,
      expected_revision: taskDetail.revision,
      addition,
    });
  }, [boundGoalId, client, latestRun, taskDetail, workspaceId]);

  const handleConfirmSteer = useCallback(async (addition: string, previewDigest: string): Promise<void> => {
    const updated = await client.confirmTaskSteer({
      command_id: nextCommandId('steer'),
      task_id: taskDetail.task_id,
      expected_revision: taskDetail.revision,
      expected_backend_instance_id: instanceId,
      expected_workspace_id: workspaceId || undefined,
      expected_workspace_ref: taskDetail.workspace_ref || undefined,
      expected_goal_id: boundGoalId,
      expected_run: latestRun || undefined,
      preview_digest: previewDigest,
      addition,
    });
    setLoadedTask(updated);
  }, [boundGoalId, client, instanceId, latestRun, taskDetail, workspaceId]);

  const handlePauseTask = useCallback(async (): Promise<void> => {
    const updated = await client.pauseTask({
      command_id: nextCommandId('pause'),
      task_id: taskDetail.task_id,
      expected_revision: taskDetail.revision,
      expected_backend_instance_id: instanceId,
    });
    setLoadedTask(updated);
  }, [client, instanceId, taskDetail]);

  const handleResumeTask = useCallback(async (): Promise<void> => {
    const updated = await client.resumeTask({
      command_id: nextCommandId('resume'),
      task_id: taskDetail.task_id,
      expected_revision: taskDetail.revision,
      expected_backend_instance_id: instanceId,
    });
    setLoadedTask(updated);
  }, [client, instanceId, taskDetail]);

  const handleCancelTask = useCallback(async (): Promise<void> => {
    const updated = await client.cancelTask({
      command_id: nextCommandId('cancel'),
      task_id: taskDetail.task_id,
      expected_revision: taskDetail.revision,
      expected_backend_instance_id: instanceId,
    });
    setLoadedTask(updated);
  }, [client, instanceId, taskDetail]);

  const bots: L2BotOption[] = [
    { ref: taskDetail.profile_ref || 'dev', label: `🛠 ${taskDetail.profile_ref || '开发 Bot'}`, taskId: taskDetail.task_id },
  ];
  if (taskDetail.verifier_ref) {
    bots.push({ ref: taskDetail.verifier_ref, label: `🔍 独立验收 Bot（${taskDetail.verifier_ref}）`, isolated: true, taskId: taskDetail.task_id });
  }

  return (
    <div style={{ flex: 1, minHeight: 0, minWidth: 0, display: 'flex', flexDirection: 'column' }}>
      {(loadError || previewError) && (
        <div
          role="alert"
          style={{
            padding: '5px 12px',
            fontSize: 11.5,
            background: 'rgba(210,153,34,0.14)',
            color: '#d29922',
            borderBottom: '1px solid rgba(210,153,34,0.35)',
          }}
        >
          {loadError || previewError}
        </div>
      )}
      <L2DrilldownView
        showHome={showHome}
        task={taskDetail}
        events={taskEvents}
        previewFiles={previewFiles}
        taskOptions={taskSummaries}
        onSelectTask={setSelectedTaskId}
        bots={bots}
        activeBotRef={activeBotRef}
        initialTab={c1Tab}
        initialAnchorSeq={anchorSeq}
        openTabs={openTabs}
        activeLeftTabId={activeLeftTabId}
        onSelectLeftTab={setActiveLeftTabId}
        onCloseLeftTab={handleCloseTab}
        onSelectBot={(ref) => {
          setActiveBotRef(ref);
          setActiveLeftTabId(STREAM_TAB_ID);
        }}
        onSelectChangedFile={handleSelectChangedFile}
        onOpenArtifact={handleOpenArtifact}
        onAnchorChange={setAnchorSeq}
        onTabChange={setC1Tab}
        onPreviewSteer={!canCall || (canCall('ui.tasks.steer.preview') && canCall('ui.tasks.steer.confirm')) ? handlePreviewSteer : undefined}
        onConfirmSteer={handleConfirmSteer}
        onPauseTask={!canCall || canCall('ui.tasks.pause') ? handlePauseTask : undefined}
        onResumeTask={!canCall || canCall('ui.tasks.resume') ? handleResumeTask : undefined}
        onCancelTask={!canCall || canCall('ui.tasks.cancel') ? handleCancelTask : undefined}
        onBackToL3={onBackToL3 && (() => {
          window.history.replaceState(null, '', window.location.pathname);
          onBackToL3();
        })}
      />
    </div>
  );
}
