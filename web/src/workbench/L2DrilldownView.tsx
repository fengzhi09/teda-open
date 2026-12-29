import { BrandLink } from '../components/BrandMark';
import { taskStageLabel } from '../t55/pendingUtils';
import React, { useMemo, useRef, useState } from 'react';
import type {
  TaskArtifactOut,
  TaskDeliveryPreviewFileOut,
  TaskDetailOut,
  TaskEventOut,
  TaskLinkedSubtaskOut,
  TaskSummaryOut,
  TasksSteerPreviewOut,
} from '../api/types';
import { ModelResponse } from '../modelResponse/ModelResponse';
import type { C1ListTab } from './urlState';
import './L2DrilldownView.css';

export interface L2BotOption {
  ref: string;
  label: string;
  isolated?: boolean;
  taskId?: string;
}

export interface L2WorkspaceTab {
  id: string;
  kind: 'diff' | 'artifact';
  title: string;
  subtitle?: string;
  unifiedDiff?: string;
  content?: string;
  download?: { name: string; sha256: string };
  additions?: number;
  deletions?: number;
  anchorSeq?: number;
  loading?: boolean;
  error?: string;
}

export interface L2DrilldownViewProps {
  task: TaskDetailOut;
  events: TaskEventOut[];
  previewFiles: TaskDeliveryPreviewFileOut[];
  taskOptions?: TaskSummaryOut[];
  onSelectTask?: (taskId: string) => void;
  bots?: L2BotOption[];
  activeBotRef?: string;
  initialTab?: C1ListTab;
  initialAnchorSeq?: number;
  openTabs?: L2WorkspaceTab[];
  activeLeftTabId?: string;
  onSelectLeftTab?: (tabId: string) => void;
  onCloseLeftTab?: (tabId: string) => void;
  onSelectBot?: (botRef: string) => void;
  onSelectChangedFile?: (file: TaskDeliveryPreviewFileOut) => void;
  onOpenArtifact?: (artifact: TaskArtifactOut) => void;
  onAnchorChange?: (seq: number) => void;
  onTabChange?: (tab: C1ListTab) => void;
  onPreviewSteer?: (addition: string) => Promise<TasksSteerPreviewOut>;
  onConfirmSteer?: (addition: string, previewDigest: string) => Promise<void>;
  onPauseTask?: () => Promise<void>;
  onResumeTask?: () => Promise<void>;
  onCancelTask?: () => Promise<void>;
  showHome?: boolean;
  onBackToL3?: () => void;
}

type ToolCallItem = {
  id: string;
  seqStart: number;
  seqEnd: number;
  icon: string;
  actionLabel: string;
  title: string;
  isReadOnly: boolean;
  status: 'running' | 'completed' | 'failed' | 'denied';
  permissionNote?: string;
  rawLines: string[];
};

type StreamBlock =
  | { kind: 'narrative'; seqStart: number; seqEnd: number; text: string }
  | { kind: 'tool_call'; item: ToolCallItem }
  | { kind: 'explore_group'; seqStart: number; seqEnd: number; items: ToolCallItem[] }
  | { kind: 'event'; event: TaskEventOut };

function parseToolMeta(ev: TaskEventOut): { toolKind: string; toolTitle: string } {
  const txt = `${ev.command || ''} ${ev.text || ''}`;
  const kindMatch = txt.match(/\bkind=([^\s]+)/i);
  const titleMatch = txt.match(/\btitle=([^\s].*?)(?:\s+mode=|\s+rule=|$)/i);
  const toolKind = (kindMatch?.[1] || '').toLowerCase();
  const toolTitle = (titleMatch?.[1] || ev.command || ev.text || ev.kind || '').trim();
  return { toolKind, toolTitle };
}

function classifyToolAction(toolKind: string, toolTitle: string): { icon: string; label: string; isReadOnly: boolean } {
  const low = `${toolKind} ${toolTitle}`.toLowerCase();
  if (low.includes('glob') || low.includes('grep') || low.includes('search') || low.includes('find')) {
    return { icon: '🔎', label: '检索文件', isReadOnly: true };
  }
  if (toolKind === 'read' || low.startsWith('read') || low.includes(' read')) {
    return { icon: '📄', label: '读取文件', isReadOnly: true };
  }
  if (toolKind === 'edit' || low.includes('edit') || low.includes('write') || low.includes('patch')) {
    return { icon: '✏️', label: '编辑代码', isReadOnly: false };
  }
  if (toolKind === 'delete' || low.includes('delete') || low.includes('remove')) {
    return { icon: '🗑', label: '删除文件', isReadOnly: false };
  }
  if (toolKind === 'execute' || low.includes('bash') || low.includes('test') || low.includes('自测') || low.includes('verify')) {
    return { icon: '⚡', label: '执行命令', isReadOnly: false };
  }
  return { icon: '🔧', label: '工具调用', isReadOnly: false };
}

function isInternalNoiseEvent(ev: TaskEventOut): boolean {
  if (ev.kind === 'stage_changed' || ev.kind === 'run_started' || ev.kind === 'run_ended') return true;
  if (ev.kind === 'native_subagent' && ev.text?.includes('event=permission_auto_allowed')) return true;
  return false;
}

function groupStreamBlocks(events: TaskEventOut[], showRawEvents: boolean): StreamBlock[] {
  if (showRawEvents) {
    const raw: StreamBlock[] = [];
    for (const ev of events) {
      const isTextChunk = ev.kind === 'assistant_text' && !ev.tool && !ev.command;
      if (isTextChunk) {
        const prev = raw[raw.length - 1];
        if (prev && prev.kind === 'narrative') {
          prev.text += ev.text;
          prev.seqEnd = ev.seq;
        } else {
          raw.push({ kind: 'narrative', seqStart: ev.seq, seqEnd: ev.seq, text: ev.text });
        }
      } else {
        raw.push({ kind: 'event', event: ev });
      }
    }
    return raw;
  }

  // Orca 模式：按 call_id / 命令对聚合工具调用，吸收权限审计注解，折叠连续只读探索操作
  const staged: StreamBlock[] = [];
  const callIndex = new Map<string, ToolCallItem>();

  for (const ev of events) {
    const isTextChunk = ev.kind === 'assistant_text' && !ev.tool && !ev.command;
    if (isTextChunk) {
      const prev = staged[staged.length - 1];
      if (prev && prev.kind === 'narrative') {
        prev.text += ev.text;
        prev.seqEnd = ev.seq;
      } else {
        staged.push({ kind: 'narrative', seqStart: ev.seq, seqEnd: ev.seq, text: ev.text });
      }
      continue;
    }

    // 把 permission_auto_allowed / permission_denied_blacklist 吸收到最近的工具卡片上
    if (ev.kind === 'native_subagent' && (ev.text?.includes('event=permission_auto_allowed') || ev.text?.includes('event=permission_denied_blacklist'))) {
      const isDeny = ev.text.includes('event=permission_denied_blacklist');
      const last = staged[staged.length - 1];
      if (last && last.kind === 'tool_call') {
        last.item.seqEnd = Math.max(last.item.seqEnd, ev.seq);
        last.item.permissionNote = isDeny ? '⛔ 黑名单拦截' : '✓ 自动放行';
        if (isDeny) last.item.status = 'denied';
        last.item.rawLines.push(`#${ev.seq} ${ev.text}`);
        continue;
      }
      if (!isDeny) continue;
    }

    if (isInternalNoiseEvent(ev)) {
      continue;
    }

    const callId = ev.tool?.call_id || '';
    const isToolLike = ev.kind === 'command_started' || ev.kind === 'command_finished' || ev.kind === 'command' || Boolean(callId);
    if (isToolLike) {
      const existing = callId ? callIndex.get(callId) : undefined;
      const line = `#${ev.seq} [${ev.kind}] ${ev.command || ev.text || ''}`.trim();
      if (existing) {
        existing.seqEnd = Math.max(existing.seqEnd, ev.seq);
        if (!existing.rawLines.includes(line)) existing.rawLines.push(line);
        if (ev.kind === 'command_finished' || ev.tool?.status === 'completed') {
          existing.status = (ev.text?.includes('exit=0') || ev.tool?.status === 'completed') ? 'completed' : 'failed';
        } else if (ev.tool?.status === 'failed') {
          existing.status = 'failed';
        }
        continue;
      }
      const { toolKind, toolTitle } = parseToolMeta(ev);
      const cls = classifyToolAction(toolKind, toolTitle);
      const item: ToolCallItem = {
        id: callId || `ev-${ev.seq}`,
        seqStart: ev.seq,
        seqEnd: ev.seq,
        icon: cls.icon,
        actionLabel: cls.label,
        title: toolTitle.slice(0, 72),
        isReadOnly: cls.isReadOnly,
        status: ev.kind === 'command_finished' || ev.tool?.status === 'completed' ? 'completed' : (ev.tool?.status === 'failed' ? 'failed' : 'running'),
        rawLines: [line],
      };
      if (callId) callIndex.set(callId, item);
      staged.push({ kind: 'tool_call', item });
      continue;
    }

    staged.push({ kind: 'event', event: ev });
  }

  // 把连续 2 条以上的只读探索工具调用折叠为一个「探索代码」分组
  const merged: StreamBlock[] = [];
  for (const blk of staged) {
    if (blk.kind === 'tool_call' && blk.item.isReadOnly && blk.item.status === 'completed') {
      const prev = merged[merged.length - 1];
      if (prev && prev.kind === 'explore_group') {
        prev.items.push(blk.item);
        prev.seqEnd = blk.item.seqEnd;
        continue;
      }
      if (prev && prev.kind === 'tool_call' && prev.item.isReadOnly && prev.item.status === 'completed') {
        merged[merged.length - 1] = {
          kind: 'explore_group',
          seqStart: prev.item.seqStart,
          seqEnd: blk.item.seqEnd,
          items: [prev.item, blk.item],
        };
        continue;
      }
    }
    merged.push(blk);
  }
  return merged;
}

function renderDiffLines(diff: string): React.ReactNode {
  let oldLn = 0;
  let newLn = 0;
  const rows = diff.split('\n').map((line, idx) => {
    const hunk = line.match(/^@@ -(\d+)(?:,\d+)? \+(\d+)(?:,\d+)? @@/);
    if (hunk) {
      oldLn = Number.parseInt(hunk[1], 10);
      newLn = Number.parseInt(hunk[2], 10);
      return (
        <div key={idx} className="l2c1-diff-row l2c1-diff-hunk">
          <span className="l2c1-diff-ln">…</span>
          <span className="l2c1-diff-ln">…</span>
          <span className="l2c1-diff-sign" />
          <span className="l2c1-diff-code">{line}</span>
        </div>
      );
    }
    if (line.startsWith('diff --git') || line.startsWith('---') || line.startsWith('+++')) {
      return (
        <div key={idx} className="l2c1-diff-row l2c1-diff-hunk">
          <span className="l2c1-diff-ln" />
          <span className="l2c1-diff-ln" />
          <span className="l2c1-diff-sign" />
          <span className="l2c1-diff-code">{line}</span>
        </div>
      );
    }
    if (line.startsWith('+')) {
      const curNew = newLn > 0 ? newLn++ : '';
      return (
        <div key={idx} className="l2c1-diff-row l2c1-diff-add">
          <span className="l2c1-diff-ln" />
          <span className="l2c1-diff-ln">{curNew}</span>
          <span className="l2c1-diff-sign">+</span>
          <span className="l2c1-diff-code">{line.slice(1) || ' '}</span>
        </div>
      );
    }
    if (line.startsWith('-')) {
      const curOld = oldLn > 0 ? oldLn++ : '';
      return (
        <div key={idx} className="l2c1-diff-row l2c1-diff-del">
          <span className="l2c1-diff-ln">{curOld}</span>
          <span className="l2c1-diff-ln" />
          <span className="l2c1-diff-sign">-</span>
          <span className="l2c1-diff-code">{line.slice(1) || ' '}</span>
        </div>
      );
    }
    const curOld = oldLn > 0 ? oldLn++ : '';
    const curNew = newLn > 0 ? newLn++ : '';
    return (
      <div key={idx} className="l2c1-diff-row l2c1-diff-ctx">
        <span className="l2c1-diff-ln">{curOld}</span>
        <span className="l2c1-diff-ln">{curNew}</span>
        <span className="l2c1-diff-sign"> </span>
        <span className="l2c1-diff-code">{line.startsWith(' ') ? line.slice(1) : (line || ' ')}</span>
      </div>
    );
  });
  return <div className="l2c1-diff-table">{rows}</div>;
}

function artifactFriendlyTitle(art: TaskArtifactOut): string {
  if (art.title && art.title !== art.ref) return art.title;
  if (art.kind === 'patch' || art.ref.startsWith('patch/')) return '候选补丁 (patch)';
  if (art.kind === 'report' || art.ref.startsWith('report/')) return '独立验收报告 (report)';
  return art.ref;
}

function saveCopy({ download, content: text }: L2WorkspaceTab) {
  if (!download || text === undefined) return;
  const url = URL.createObjectURL(new Blob([text], { type: 'application/octet-stream' }));
  const link = document.createElement('a');
  link.href = url;
  link.download = download.name;
  link.click();
  window.setTimeout(() => URL.revokeObjectURL(url), 30_000);
}

export const STREAM_TAB_ID = '__stream__';

function formatSubtaskTitle(raw: string): string {
  const m = raw.match(/^command started\s+kind=([^\s]+)\s+title=(.+)$/i);
  if (!m) return raw;
  const cls = classifyToolAction(m[1], m[2]);
  return `${cls.icon} ${cls.label} · ${m[2].trim()}`;
}

export function L2DrilldownView({
  task,
  events,
  previewFiles,
  taskOptions = [],
  onSelectTask,
  bots = [],
  activeBotRef,
  initialTab = 'tasks',
  initialAnchorSeq = 0,
  openTabs = [],
  activeLeftTabId = STREAM_TAB_ID,
  onSelectLeftTab,
  onCloseLeftTab,
  onSelectBot,
  onSelectChangedFile,
  onOpenArtifact,
  onAnchorChange,
  onTabChange,
  onPreviewSteer,
  onConfirmSteer,
  onPauseTask,
  onResumeTask,
  onCancelTask,
  showHome,
  onBackToL3,
}: L2DrilldownViewProps) {
  const [activeTab, setActiveTab] = useState<C1ListTab>(initialTab);
  const [anchorSeq, setAnchorSeq] = useState<number>(initialAnchorSeq);
  const [diffModeByTab, setDiffModeByTab] = useState<Record<string, 'diff' | 'full'>>({});
  const [showRawEvents, setShowRawEvents] = useState<boolean>(false);
  const [expandedTools, setExpandedTools] = useState<Record<string, boolean>>({});
  const [copiedTabPath, setCopiedTabPath] = useState<string>('');
  const [steerInput, setSteerInput] = useState<string>('');
  const [steerPreview, setSteerPreview] = useState<TasksSteerPreviewOut | null>(null);
  const [steerBusy, setSteerBusy] = useState<boolean>(false);
  const [controlNotice, setControlNotice] = useState<string>('');
  const [controlError, setControlError] = useState<string>('');
  const streamScrollRef = useRef<HTMLDivElement | null>(null);

  const isTerminalTask = ['succeeded', 'failed', 'verification_failed', 'canceled', 'cancelled'].includes(task.stage);
  const isPausedTask = task.stage === 'paused';
  const showInterventionBar = !isTerminalTask && Boolean(onPreviewSteer || onPauseTask || onResumeTask || onCancelTask);

  const runControlAction = async (label: string, fn?: () => Promise<void>) => {
    if (!fn || steerBusy) return;
    setSteerBusy(true);
    setControlError('');
    setControlNotice('');
    try {
      await fn();
      setControlNotice(`已提交「${label}」指令并获后端回执。`);
    } catch (err) {
      setControlError(err instanceof Error ? err.message : `${label}失败`);
    } finally {
      setSteerBusy(false);
    }
  };

  const handleSteerPreviewClick = async () => {
    const text = steerInput.trim();
    if (!text || !onPreviewSteer || steerBusy) return;
    setSteerBusy(true);
    setControlError('');
    setControlNotice('');
    try {
      const out = await onPreviewSteer(text);
      setSteerPreview(out);
    } catch (err) {
      setControlError(err instanceof Error ? err.message : '预览中途纠偏失败');
    } finally {
      setSteerBusy(false);
    }
  };

  const handleSteerConfirmClick = async () => {
    if (!steerPreview || !onConfirmSteer || steerBusy) return;
    setSteerBusy(true);
    setControlError('');
    try {
      await onConfirmSteer(steerInput.trim(), steerPreview.preview_digest);
      setSteerPreview(null);
      setSteerInput('');
      setControlNotice('✓ 中途纠偏要求已确认并持久化，将在安全点生效。');
    } catch (err) {
      setControlError(err instanceof Error ? err.message : '确认注入纠偏失败');
    } finally {
      setSteerBusy(false);
    }
  };

  const subtasks: TaskLinkedSubtaskOut[] = useMemo(() => task.subtasks ?? [], [task.subtasks]);
  const streamBlocks = useMemo(() => groupStreamBlocks(events, showRawEvents), [events, showRawEvents]);
  const changedFiles = useMemo(() => previewFiles.filter(f => f.changed), [previewFiles]);
  const doneCount = useMemo(
    () => subtasks.filter(s => s.status === 'done' || s.status === 'passed').length,
    [subtasks],
  );

  const activeDocTab = useMemo(
    () => openTabs.find(t => t.id === activeLeftTabId) ?? null,
    [activeLeftTabId, openTabs],
  );

  const pickAnchor = (seq: number | undefined, switchToStream = false) => {
    const next = seq && seq > 0 ? seq : 0;
    setAnchorSeq(next);
    if (next > 0) onAnchorChange?.(next);
    if (switchToStream) onSelectLeftTab?.(STREAM_TAB_ID);
  };

  const switchTab = (next: C1ListTab) => {
    setActiveTab(next);
    onTabChange?.(next);
  };

  const latestRun = task.runs?.[0];
  const artifacts = task.artifacts ?? [];
  const activeBot = bots.find(b => b.ref === activeBotRef);
  const isIsolatedVerifier = Boolean(activeBot?.isolated);
  const visibleStreamBlocks = useMemo(() => {
    if (!isIsolatedVerifier) return streamBlocks;
    // 独立验收隔离视角：强隔离开发过程叙事，仅保留运行生命周期、验收事件与权限审计记录
    return streamBlocks.filter(blk => blk.kind !== 'narrative');
  }, [isIsolatedVerifier, streamBlocks]);
  const reportArtifact = useMemo(
    () => (task.artifacts ?? []).find(a => a.kind === 'report' || a.ref.includes('report')) ?? null,
    [task.artifacts],
  );

  const timelineTicks = useMemo(
    () => visibleStreamBlocks.map((blk, idx) => {
      const seqStart = blk.kind === 'tool_call' ? blk.item.seqStart : blk.kind === 'event' ? blk.event.seq : blk.seqStart;
      const seqEnd = blk.kind === 'tool_call' ? blk.item.seqEnd : blk.kind === 'event' ? blk.event.seq : blk.seqEnd;
      const isError =
        (blk.kind === 'tool_call' && (blk.item.status === 'failed' || blk.item.status === 'denied')) ||
        (blk.kind === 'event' && (blk.event.tool?.status === 'failed' || blk.event.kind === 'error'));
      const isMilestone = isError || idx === 0 || blk.kind === 'narrative';
      const isAnchor = anchorSeq > 0 && anchorSeq >= seqStart && anchorSeq <= seqEnd;
      return { seqStart, isError, isMilestone, isAnchor, label: `命令 #${seqStart}（#${seqStart}–#${seqEnd}）` };
    }),
    [anchorSeq, visibleStreamBlocks],
  );

  const jumpToSeq = (seq: number) => {
    pickAnchor(seq, true);
    const container = streamScrollRef.current;
    const row = container?.querySelector(`[data-c1-seq="${seq}"]`) as HTMLElement | null;
    row?.scrollIntoView?.({ behavior: 'smooth', block: 'center' });
  };

  return (
    <section className="l2c1-shell" aria-label="L2/L1 执行流与关联下钻透视页">
      <header className="l2c1-topbar">
        <div className="l2c1-topbar-left">
          {showHome && <BrandLink />}
          {onBackToL3 && <button type="button" className="l2c1-btn primary" onClick={onBackToL3}>
            ← 返回目标
          </button>}
          {bots.length > 0 && (
            <div className="l2c1-bot-pills" role="group" aria-label="切换透视 Bot">
              {bots.map(b => {
                const isActive = b.ref === activeBotRef && (!b.taskId || b.taskId === task.task_id);
                return (
                  <button
                    key={`${b.taskId || ''}:${b.ref}`}
                    type="button"
                    className={`l2c1-btn l2c1-bot-pill ${isActive ? 'primary' : ''}`}
                    aria-pressed={isActive}
                    onClick={() => {
                      if (b.taskId && b.taskId !== task.task_id) onSelectTask?.(b.taskId);
                      onSelectBot?.(b.ref);
                    }}
                  >
                    {b.label}
                    {b.isolated ? ' (隔离)' : ''}
                  </button>
                );
              })}
            </div>
          )}
          {taskOptions.length > 1 && onSelectTask && (
            <div className="l2c1-bot-pills" role="group" aria-label="切换同目标任务运行">
              {taskOptions.slice(0, 4).map((item, idx) => {
                const isActive = item.task_id === task.task_id;
                const shortGoal = item.goal.replace(/\s+/g, ' ').slice(0, 10);
                return (
                  <button
                    key={`runpill-${item.task_id}`}
                    type="button"
                    className={`l2c1-btn l2c1-bot-pill ${isActive ? 'primary' : ''}`}
                    aria-pressed={isActive}
                    onClick={() => onSelectTask(item.task_id)}
                    title={`#${idx + 1} ${item.goal} (${item.stage})`}
                  >
                    🛠 {item.profile_ref || '任务'} · {shortGoal} ({item.stage})
                  </button>
                );
              })}
            </div>
          )}
          {taskOptions.length > 4 && onSelectTask && (
            <select
              className="l2c1-task-select"
              aria-label="切换真实 L2 任务"
              value={task.task_id}
              onChange={e => onSelectTask(e.target.value)}
            >
              {taskOptions.slice(0, 12).map(item => (
                <option key={item.task_id} value={item.task_id}>
                  {item.goal.slice(0, 28)} ({item.stage})
                </option>
              ))}
            </select>
          )}
        </div>
        <div className="l2c1-topbar-right">
          <span className={`l2c1-badge ${task.stage === 'succeeded' || task.stage === 'completed' ? 'ok' : 'warn'}`}>
            {subtasks.length > 0 ? `${doneCount}/${subtasks.length} 完成 · ` : ''}
            {task.pending?.length ? '等待单次批准' : taskStageLabel(task.stage)}
          </span>
          {latestRun && <span className="l2c1-badge l2c1-mono">{latestRun.run}</span>}
        </div>
      </header>

      <div className="task-progress-line" role="status">
        <strong>{task.goal}</strong>
        <span>最近变化 {task.updated_at ? new Date(task.updated_at).toLocaleString() : '时间未知'}</span>
        <span>独立验收 · {task.verification?.verdict === 'verified' ? '通过' : task.verification?.verdict === 'rejected'
          ? '未通过' : task.verification ? '结论待核对' : '缺报告'}</span>
        <span>{task.pending?.length ? '请返回目标核对授权范围' : isTerminalTask ? '请核对本次产物和验收报告' : '可在下方查看最近执行记录'}</span>
      </div>
      <div className="l2c1-split">
        {/* 左 68%：多页签工作区（常驻「命令流」+ 按需打开多个满高度 Diff / 产物页签，绝不裁切挤压） */}
        <div className="l2c1-stream-wrap">
          <div className="l2c1-left-tabbar" role="tablist" aria-label="L2/L1 主画布多页签">
            <button
              type="button"
              role="tab"
              aria-selected={!activeDocTab}
              className={`l2c1-left-tab ${!activeDocTab ? 'active' : ''}`}
              onClick={() => onSelectLeftTab?.(STREAM_TAB_ID)}
            >
              <span>命令流 ({streamBlocks.length}段)</span>
            </button>
            {openTabs.map(tab => {
              const isAct = activeDocTab?.id === tab.id;
              return (
                <div
                  key={tab.id}
                  role="tab"
                  aria-selected={isAct}
                  className={`l2c1-left-tab ${isAct ? 'active' : ''}`}
                  onClick={() => onSelectLeftTab?.(tab.id)}
                >
                  <span>{tab.kind === 'diff' ? '📝 ' : '📦 '}{tab.title}</span>
                  {typeof tab.additions === 'number' && (
                    <span className="l2c1-mono" style={{ fontSize: 10.5, color: '#3fb950' }}>
                      +{tab.additions}/-{tab.deletions ?? 0}
                    </span>
                  )}
                  <button
                    type="button"
                    className="l2c1-tab-close"
                    aria-label={`关闭 ${tab.title}`}
                    onClick={e => {
                      e.stopPropagation();
                      onCloseLeftTab?.(tab.id);
                    }}
                  >
                    ✕
                  </button>
                </div>
              );
            })}
          </div>

          {!activeDocTab ? (
            <div className="l2c1-stream-body">
              <div className="l2c1-stream" ref={streamScrollRef}>
                {isIsolatedVerifier && (
                  <div
                    role="status"
                    style={{
                      marginBottom: 8,
                      padding: '8px 10px',
                      borderRadius: 8,
                      border: '1px solid rgba(63,185,80,0.55)',
                      background: 'rgba(46,160,67,0.12)',
                      fontSize: 11.5,
                      display: 'flex',
                      flexDirection: 'column',
                      gap: 5,
                    }}
                  >
                    <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center', gap: 8, flexWrap: 'wrap' }}>
                      <strong style={{ color: '#3fb950' }}>
                        🔍 独立验收隔离视角（已强隔离开发过程对话）
                      </strong>
                      {reportArtifact && onOpenArtifact && (
                        <button
                          type="button"
                          className="l2c1-btn primary"
                          onClick={() => onOpenArtifact(reportArtifact)}
                        >
                          📦 打开独立验收报告
                        </button>
                      )}
                    </div>
                    <div style={{ color: 'var(--ink-secondary, #9fb0c3)' }}>
                      仅读取冻结候选副本（{task.verification?.report_ref || reportArtifact?.candidate_id || '待冻结'}）与独立验收断言，不含开发者草稿；跨项目越权读默认拦截并留痕。
                    </div>
                    {task.verification && (
                      <div style={{ display: 'flex', gap: 8, flexWrap: 'wrap', fontSize: 11 }}>
                        <span className={`l2c1-badge ${task.verification.verdict === 'verified' ? 'ok' : 'warn'}`}>
                          独立裁决：{task.verification.verdict}
                        </span>
                        {task.verification.verifier_digest && (
                          <span className="l2c1-badge l2c1-mono">验收摘要：{task.verification.verifier_digest.slice(0, 14)}</span>
                        )}
                      </div>
                    )}
                  </div>
                )}

                <div className="l2c1-stream-meta">
                  <span>
                    {isIsolatedVerifier
                      ? `🔍 ${activeBot?.label} · 隔离视角已过滤开发叙事（${visibleStreamBlocks.length} 项核验/审计）`
                      : `${task.profile_ref || '执行 Bot'} · ${visibleStreamBlocks.length} 个折叠步骤（共 ${events.length} 条原始事件）`}
                  </span>
                  <div style={{ display: 'flex', alignItems: 'center', gap: 6 }}>
                    {anchorSeq > 0 && <span className="l2c1-badge warn">📍 已定位 seq #{anchorSeq}</span>}
                    <button
                      type="button"
                      className="l2c1-btn"
                      style={{ padding: '2px 7px', fontSize: 10.5 }}
                      onClick={() => setShowRawEvents(v => !v)}
                    >
                      {showRawEvents ? '折叠工具视图' : `显示原始事件 (${events.length})`}
                    </button>
                  </div>
                </div>

                {visibleStreamBlocks.length === 0 ? (
                  <div style={{ color: '#8b949e', padding: '18px 4px' }}>
                    {isIsolatedVerifier ? '独立验收隔离视角无开发过程日志；请点击右侧「产物」查看冻结独立验收报告。' : '暂无 L2/L1 执行命令事件。'}
                  </div>
                ) : (
                  <div className="l2c1-cmd-list">
                    {visibleStreamBlocks.map((blk, idx) => {
                      if (blk.kind === 'narrative') {
                        const isAnchored = anchorSeq >= blk.seqStart && anchorSeq <= blk.seqEnd;
                        return (
                          <div
                            key={`n-${blk.seqStart}-${idx}`}
                            data-c1-seq={blk.seqStart}
                            className={`l2c1-narrative ${isAnchored ? 'anchored' : ''}`}
                            onClick={() => pickAnchor(blk.seqStart)}
                          >
                            <div style={{ fontSize: 10.5, color: '#8b949e', marginBottom: 4 }}>
                              {isAnchored ? '📍 ' : ''}🤖 {task.profile_ref || 'Bot'} 回复（#{blk.seqStart}–#{blk.seqEnd}）
                            </div>
                            <ModelResponse
                              text={blk.text}
                              streaming={!isTerminalTask && idx === visibleStreamBlocks.length - 1}
                            />
                          </div>
                        );
                      }
                      if (blk.kind === 'explore_group') {
                        const groupKey = `exp-${blk.seqStart}-${blk.seqEnd}`;
                        const isOpen = Boolean(expandedTools[groupKey]);
                        const isAnchored = anchorSeq >= blk.seqStart && anchorSeq <= blk.seqEnd;
                        const summaryNames = Array.from(new Set(blk.items.map(i => i.title))).slice(0, 3).join(' / ');
                        return (
                          <div key={groupKey} data-c1-seq={blk.seqStart} className={`l2c1-explore-group ${isAnchored ? 'anchored' : ''}`}>
                            <button
                              type="button"
                              className="l2c1-tool-head"
                              onClick={() => setExpandedTools(p => ({ ...p, [groupKey]: !p[groupKey] }))}
                            >
                              <span className="l2c1-cmd-text">
                                {isOpen ? '▾ ' : '▸ '}🔎 探索代码 · {blk.items.length} 项只读操作（{summaryNames}）
                              </span>
                              <span style={{ flexShrink: 0, fontSize: 11, color: '#3fb950' }}>
                                ✓ 全部完成 · #{blk.seqStart}–#{blk.seqEnd}
                              </span>
                            </button>
                            {isOpen && (
                              <div className="l2c1-explore-items">
                                {blk.items.map(item => (
                                  <div key={item.id} className="l2c1-tool-body" style={{ borderRadius: 6, border: '1px solid #222730' }}>
                                    <div style={{ color: '#e6edf3', fontWeight: 600 }}>
                                      {item.icon} {item.actionLabel} · {item.title} {item.permissionNote ? `(${item.permissionNote})` : ''}
                                    </div>
                                    {item.rawLines.join('\n')}
                                  </div>
                                ))}
                              </div>
                            )}
                          </div>
                        );
                      }
                      if (blk.kind === 'tool_call') {
                        const item = blk.item;
                        const isOpen = Boolean(expandedTools[item.id]);
                        const isAnchored = anchorSeq >= item.seqStart && anchorSeq <= item.seqEnd;
                        const statusColor = item.status === 'failed' || item.status === 'denied' ? '#f85149' : '#3fb950';
                        const statusText = item.status === 'denied' ? '已拦截' : item.status === 'failed' ? '失败' : item.status === 'running' ? '运行中' : '已完成';
                        return (
                          <div key={item.id} data-c1-seq={item.seqStart} className={`l2c1-tool-card ${isAnchored ? 'anchored' : ''}`}>
                            <button
                              type="button"
                              className="l2c1-tool-head"
                              onClick={() => {
                                pickAnchor(item.seqStart);
                                setExpandedTools(p => ({ ...p, [item.id]: !p[item.id] }));
                              }}
                            >
                              <span className="l2c1-cmd-text">
                                {isOpen ? '▾ ' : '▸ '}{item.icon} <strong>{item.actionLabel}</strong> · {item.title}
                              </span>
                              <span style={{ flexShrink: 0, display: 'inline-flex', alignItems: 'center', gap: 6, fontSize: 11 }}>
                                {item.permissionNote && <span style={{ color: '#8b949e' }}>{item.permissionNote}</span>}
                                <span style={{ color: statusColor }}>{statusText}</span>
                                <span style={{ color: '#6e7681' }}>#{item.seqStart}</span>
                              </span>
                            </button>
                            {isOpen && (
                              <div className="l2c1-tool-body">
                                {item.rawLines.join('\n')}
                              </div>
                            )}
                          </div>
                        );
                      }
                      const ev = blk.event;
                      const isAnchored = anchorSeq > 0 && ev.seq === anchorSeq;
                      const label = ev.command || ev.text || ev.kind;
                      const statusLabel = ev.tool?.status || ev.kind;
                      return (
                        <button
                          key={ev.seq}
                          type="button"
                          data-c1-seq={ev.seq}
                          className={`l2c1-cmd-row ${isAnchored ? 'anchored' : ''}`}
                          onClick={() => pickAnchor(ev.seq)}
                        >
                          <span className="l2c1-cmd-text">
                            <span aria-hidden="true">{isAnchored ? '📍 ' : '>_ '}</span>
                            <span>{label}</span>
                          </span>
                          <span style={{ flexShrink: 0, color: statusLabel === 'failed' ? '#f85149' : '#3fb950' }}>
                            #{ev.seq} · {statusLabel}
                          </span>
                        </button>
                      );
                    })}
                  </div>
                )}
              </div>

              {showInterventionBar && (
                <div className="l2c1-steer-bar" aria-label="L2 运行中干预栏">
                  <div className="l2c1-steer-row">
                    {onPreviewSteer && (
                      <>
                        <input
                          type="text"
                          className="l2c1-steer-input"
                          value={steerInput}
                          onChange={e => {
                            setSteerInput(e.target.value);
                            if (steerPreview) setSteerPreview(null);
                          }}
                          onKeyDown={e => {
                            if (e.key === 'Enter') {
                              e.preventDefault();
                              void handleSteerPreviewClick();
                            }
                          }}
                          placeholder="运行中补充要求或纠偏（先预览安全点再确认注入）…"
                        />
                        <button
                          type="button"
                          className="l2c1-btn"
                          disabled={steerBusy || !steerInput.trim()}
                          onClick={() => void handleSteerPreviewClick()}
                        >
                          {steerBusy ? '处理中…' : '预览纠偏'}
                        </button>
                      </>
                    )}
                    {isPausedTask && onResumeTask ? (
                      <button type="button" className="l2c1-btn primary" disabled={steerBusy} onClick={() => void runControlAction('继续运行', onResumeTask)}>
                        ▶ 继续
                      </button>
                    ) : onPauseTask ? (
                      <button type="button" className="l2c1-btn" disabled={steerBusy} onClick={() => void runControlAction('暂停检查点', onPauseTask)}>
                        ⏸ 暂停
                      </button>
                    ) : null}
                    {onCancelTask && (
                      <button type="button" className="l2c1-btn" disabled={steerBusy} onClick={() => void runControlAction('停止任务', onCancelTask)}>
                        ⏹ 停止
                      </button>
                    )}
                  </div>
                  {steerPreview && (
                    <div className="l2c1-steer-preview" role="status">
                      <div>
                        <strong>安全点预览：</strong>
                        {steerPreview.timing?.safe_point_summary || steerPreview.timing?.effective_timing || '将在下一安全点注入'}
                        {steerPreview.blocked_reason ? `（受阻：${steerPreview.blocked_reason}）` : ''}
                      </div>
                      <div style={{ display: 'flex', gap: 6, flexShrink: 0 }}>
                        <button
                          type="button"
                          className="l2c1-btn primary"
                          disabled={steerBusy || !steerPreview.can_apply}
                          onClick={() => void handleSteerConfirmClick()}
                        >
                          ✓ 确认注入
                        </button>
                        <button type="button" className="l2c1-btn" onClick={() => setSteerPreview(null)}>
                          取消
                        </button>
                      </div>
                    </div>
                  )}
                  {(controlNotice || controlError) && (
                    <div style={{ fontSize: 11, color: controlError ? '#f85149' : '#3fb950' }}>
                      {controlError || controlNotice}
                    </div>
                  )}
                </div>
              )}

              <nav className="l2c1-timeline-ruler" aria-label="命令时间轴刻度尺">
                {timelineTicks.map((tick, i) => (
                  <button
                    key={`tick-${tick.seqStart}-${i}`}
                    type="button"
                    className={`l2c1-ruler-tick${tick.isMilestone ? ' milestone' : ''}${tick.isError ? ' error' : ''}${tick.isAnchor ? ' anchored' : ''}`}
                    aria-label={`时间轴跳转 #${tick.seqStart}`}
                    title={tick.label}
                    onClick={() => jumpToSeq(tick.seqStart)}
                  />
                ))}
              </nav>

              <div className="l2c1-minimap" aria-hidden="true">
                {visibleStreamBlocks.slice(0, 24).map((blk, i) => {
                  const hit = blk.kind === 'narrative' || blk.kind === 'explore_group'
                    ? anchorSeq >= blk.seqStart && anchorSeq <= blk.seqEnd
                    : blk.kind === 'tool_call'
                      ? anchorSeq >= blk.item.seqStart && anchorSeq <= blk.item.seqEnd
                      : anchorSeq > 0 && blk.event.seq === anchorSeq;
                  return <span key={i} className={`l2c1-tick ${hit ? 'anchored' : ''}`} />;
                })}
              </div>
            </div>
          ) : (
            <div className="l2c1-doc-view" data-testid="l1-doc-tab-view">
              <div className="l2c1-doc-head">
                <div style={{ display: 'flex', alignItems: 'center', gap: 8, minWidth: 0 }}>
                  <strong style={{ color: '#3fb950' }}>
                    {activeDocTab.kind === 'diff' ? 'L1 原子变更：' : '冻结产物：'}
                    {activeDocTab.title}
                  </strong>
                  {activeDocTab.subtitle && (
                    <span className="l2c1-mono" style={{ fontSize: 10.5, color: '#8b949e' }}>
                      {activeDocTab.subtitle}
                    </span>
                  )}
                </div>
                <div className="l2c1-doc-actions">
                  {activeDocTab.download && activeDocTab.content !== undefined && (
                    <button type="button" className="l2c1-btn primary" onClick={() => saveCopy(activeDocTab)}>
                      下载 {activeDocTab.download.name}
                    </button>
                  )}
                  {activeDocTab.kind === 'diff' && (
                    <button
                      type="button"
                      className="l2c1-btn"
                      onClick={() => {
                        void navigator.clipboard?.writeText(activeDocTab.title).then(() => {
                          setCopiedTabPath(activeDocTab.id);
                          window.setTimeout(() => setCopiedTabPath(''), 1500);
                        });
                      }}
                    >
                      {copiedTabPath === activeDocTab.id ? '✓ 已复制路径' : '📋 复制路径'}
                    </button>
                  )}
                  {activeDocTab.kind === 'diff' && activeDocTab.unifiedDiff && activeDocTab.content !== undefined && (
                    <div className="l2c1-seg" style={{ padding: 1 }}>
                      <button
                        type="button"
                        className={(diffModeByTab[activeDocTab.id] ?? 'diff') === 'diff' ? 'active' : ''}
                        onClick={() => setDiffModeByTab(p => ({ ...p, [activeDocTab.id]: 'diff' }))}
                      >
                        Diff 差异
                      </button>
                      <button
                        type="button"
                        className={diffModeByTab[activeDocTab.id] === 'full' ? 'active' : ''}
                        onClick={() => setDiffModeByTab(p => ({ ...p, [activeDocTab.id]: 'full' }))}
                      >
                        完整文件
                      </button>
                    </div>
                  )}
                  {activeDocTab.anchorSeq ? (
                    <button
                      type="button"
                      className="l2c1-btn"
                      onClick={() => pickAnchor(activeDocTab.anchorSeq, true)}
                    >
                      📍 回命令流 #{activeDocTab.anchorSeq}
                    </button>
                  ) : null}
                  <button
                    type="button"
                    className="l2c1-btn"
                    onClick={() => onCloseLeftTab?.(activeDocTab.id)}
                  >
                    ✕ 关闭页签
                  </button>
                </div>
              </div>
              {activeDocTab.download && (
                <div className="l2c1-file-digest">已核对独立副本 · SHA-256 <code>{activeDocTab.download.sha256}</code></div>
              )}
              <div className="l2c1-doc-body">
                {activeDocTab.loading ? (
                  <div style={{ color: '#8b949e' }}>正在按只读运行绑定加载内容…</div>
                ) : activeDocTab.error ? (
                  <div role="alert" style={{ color: '#f85149' }}>读取失败：{activeDocTab.error}</div>
                ) : activeDocTab.kind === 'diff' && (diffModeByTab[activeDocTab.id] ?? 'diff') === 'diff' && activeDocTab.unifiedDiff ? (
                  renderDiffLines(activeDocTab.unifiedDiff)
                ) : activeDocTab.kind === 'artifact' && activeDocTab.unifiedDiff ? (
                  renderDiffLines(activeDocTab.unifiedDiff)
                ) : (
                  activeDocTab.content || '（空内容）'
                )}
              </div>
            </div>
          )}
        </div>

        {/* 右 32%：C1 任务 / 产物 / 变更双向关联下钻栏 */}
        <aside className="l2c1-side" aria-label="任务、产物与变更关联下钻栏">
          <div className="l2c1-seg" role="tablist">
            <button
              type="button"
              role="tab"
              aria-selected={activeTab === 'tasks'}
              className={activeTab === 'tasks' ? 'active' : ''}
              onClick={() => switchTab('tasks')}
            >
              任务 {subtasks.length > 0 ? `${doneCount}/${subtasks.length}` : '0'}
            </button>
            <button
              type="button"
              role="tab"
              aria-selected={activeTab === 'artifacts'}
              className={activeTab === 'artifacts' ? 'active' : ''}
              onClick={() => switchTab('artifacts')}
            >
              产物 {artifacts.length}
            </button>
            <button
              type="button"
              role="tab"
              aria-selected={activeTab === 'changes'}
              className={activeTab === 'changes' ? 'active' : ''}
              onClick={() => switchTab('changes')}
            >
              变更 {changedFiles.length}
            </button>
          </div>

          {activeTab === 'tasks' && (
            <div className="l2c1-list">
              {subtasks.length === 0 ? (
                <div style={{ color: 'var(--ink-muted)', fontSize: 11.5 }}>暂无拆分子任务</div>
              ) : (
                subtasks.map(st => {
                  const isAnchored = anchorSeq > 0 && st.anchor_event_seq === anchorSeq;
                  return (
                    <button
                      key={st.id}
                      type="button"
                      className={`l2c1-item ${isAnchored ? 'anchored' : ''}`}
                      onClick={() => pickAnchor(st.anchor_event_seq, true)}
                    >
                      <span style={{ minWidth: 0, overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}>
                        {st.status === 'done' ? '✓ ' : st.status === 'failed' ? '✕ ' : '▶ '}
                        {formatSubtaskTitle(st.title)}
                      </span>
                      <span className="l2c1-mono" style={{ fontSize: 10.5, opacity: 0.8, flexShrink: 0 }}>
                        {isAnchored ? '📍定位中' : st.anchor_event_seq ? `#${st.anchor_event_seq}` : st.status}
                      </span>
                    </button>
                  );
                })
              )}
            </div>
          )}

          {activeTab === 'artifacts' && (
            <div className="l2c1-list">
              {artifacts.length === 0 ? (
                <div style={{ color: 'var(--ink-muted)', fontSize: 11.5 }}>暂无冻结产物</div>
              ) : (
                artifacts.map(art => {
                  const tabId = `art:${art.ref}`;
                  const isOpen = activeDocTab?.id === tabId;
                  return (
                    <div key={art.ref} className={`l2c1-item ${isOpen ? 'anchored' : ''}`}>
                      <button
                        type="button"
                        style={{
                          background: 'transparent',
                          border: 0,
                          textAlign: 'left',
                          cursor: 'pointer',
                          padding: 0,
                          flex: 1,
                          minWidth: 0,
                        }}
                        onClick={() => onOpenArtifact?.(art)}
                      >
                        <div style={{ fontWeight: 650, color: 'var(--ink-primary, #e6edf3)' }}>
                          {artifactFriendlyTitle(art)}
                        </div>
                        <div
                          className="l2c1-mono"
                          style={{
                            fontSize: 10,
                            opacity: 0.72,
                            overflow: 'hidden',
                            textOverflow: 'ellipsis',
                            whiteSpace: 'nowrap',
                          }}
                          title={art.ref}
                        >
                          {art.ref}
                        </div>
                      </button>
                      <button
                        type="button"
                        className="l2c1-btn primary"
                        onClick={() => onOpenArtifact?.(art)}
                      >
                        {art.playable_entry_ref ? '▶ 试玩' : '查看'}
                      </button>
                    </div>
                  );
                })
              )}
            </div>
          )}

          {activeTab === 'changes' && (
            <div className="l2c1-list">
              {changedFiles.length === 0 ? (
                <div style={{ color: 'var(--ink-muted)', fontSize: 11.5 }}>暂无冻结变更文件</div>
              ) : (
                changedFiles.map(file => {
                  const tabId = `file:${file.file_ref}`;
                  const isSelected = activeDocTab?.id === tabId;
                  return (
                    <button
                      key={file.file_ref}
                      type="button"
                      className={`l2c1-item l2c1-mono ${isSelected ? 'anchored' : ''}`}
                      onClick={() => {
                        if (file.anchor_event_seq) pickAnchor(file.anchor_event_seq, false);
                        onSelectChangedFile?.(file);
                      }}
                    >
                      <span style={{ overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap', minWidth: 0 }}>
                        {file.rel_path}
                      </span>
                      <span style={{ flexShrink: 0 }}>
                        {typeof file.additions === 'number' && (
                          <span style={{ color: '#3fb950', marginRight: 4 }}>+{file.additions}</span>
                        )}
                        {typeof file.deletions === 'number' && (
                          <span style={{ color: '#f85149' }}>-{file.deletions}</span>
                        )}
                      </span>
                    </button>
                  );
                })
              )}
            </div>
          )}
        </aside>
      </div>
    </section>
  );
}
