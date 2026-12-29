import { useCallback, useEffect, useId, useLayoutEffect, useRef, useState } from 'react';
import { nextCommandId, WebAPIError } from '../api/client';
import {
  applyTrash, goalTrashKey, hostTrashKey, readTrash, targetKey, trashKey,
  type TrashCommand, type TrashEntry, type TrashSnapshot, type TrashSource, type TrashTarget,
} from './trashApi';
import './trash.css';

const channelName = 'teda-project-trash';
const emptyEntries: TrashEntry[] = [];
const trashDate = new Intl.DateTimeFormat('zh-CN', { dateStyle: 'medium', timeStyle: 'short' });
const targetNames = { project: '项目', goal: '目标', example: '示例' };
type ReadState = { source: TrashSource; snapshot?: TrashSnapshot; error?: string };
type DialogState = { mode: 'bin'; restored?: TrashTarget } | {
  mode: 'confirm'; command: TrashCommand; source?: TrashSource; error?: string; retryable?: boolean;
};
const isSameSource = (a: TrashSource | undefined, b: TrashSource | undefined) =>
  a?.client === b?.client && a?.csrf === b?.csrf && a?.instanceId === b?.instanceId && a?.workspaceId === b?.workspaceId;

function errorText(error: unknown, write: boolean) {
  if (error instanceof WebAPIError) {
    if (error.status === 403 || error.status === 401) return '当前会话无权执行此操作。请确认权限或重新进入项目。';
    if (error.message && error.status < 500) return error.message;
    if (error.status === 409) return '对象已变化或有未结束的工作。请刷新后核对当前状态。';
  }
  return write ? '尚未收到可核对的后台回执。可重试原操作，或关闭后刷新核对。' : '暂时无法读取回收站。请重试。';
}

export function useTrash(
  sources: readonly TrashSource[],
  { eager = true, onSync, onWrite, hostPending, hostConnectionError }: {
    eager?: boolean; onSync?: () => void; onWrite?: (command: TrashCommand) => void;
    hostPending?: boolean; hostConnectionError?: string;
  } = {},
) {
  const [states, setStates] = useState<Record<string, ReadState>>({});
  const [dialog, setDialog] = useState<DialogState | null>(null);
  const [busy, setBusy] = useState(false);
  const [notice, setNotice] = useState('');
  const sourcesRef = useRef(sources);
  sourcesRef.current = sources;
  const callbacks = useRef({ onSync, onWrite });
  callbacks.current = { onSync, onWrite };
  const reads = useRef(new Map<string, { source: TrashSource; controller: AbortController }>());
  const writing = useRef(false);
  const readStarted = useRef(eager);
  const channel = useRef<BroadcastChannel | null>(null);

  const refresh = useCallback((only?: string, restart = false) => {
    readStarted.current = true;
    for (const source of sourcesRef.current) {
      const key = trashKey(source);
      if (only && only !== key) continue;
      if (!restart && isSameSource(reads.current.get(key)?.source, source)) continue;
      reads.current.get(key)?.controller.abort();
      const controller = new AbortController();
      reads.current.set(key, { source, controller });
      void readTrash(source, controller.signal).then(snapshot => {
        if (controller.signal.aborted) return;
        setStates(previous => ({ ...previous, [key]: { source, snapshot } }));
      }, error => {
        if (controller.signal.aborted) return;
        setStates(previous => ({
          ...previous,
          [key]: { source, snapshot: isSameSource(previous[key]?.source, source) ? previous[key]?.snapshot : undefined,
            error: errorText(error, false) },
        }));
      }).finally(() => {
        if (reads.current.get(key)?.controller === controller) reads.current.delete(key);
      });
    }
  }, []);

  useEffect(() => {
    const current = new Map(sources.map(source => [trashKey(source), source]));
    for (const [key, request] of reads.current) {
      if (!isSameSource(current.get(key), request.source)) {
        request.controller.abort();
        reads.current.delete(key);
      }
    }
    setStates(previous => {
      const keep = Object.entries(previous).filter(([key, value]) => isSameSource(current.get(key), value.source));
      return keep.length === Object.keys(previous).length ? previous : Object.fromEntries(keep);
    });
    if (readStarted.current) refresh();
  }, [refresh, sources]);

  const syncEnabled = sources.length > 0 || Boolean(onSync);
  useEffect(() => {
    if (!syncEnabled) return;
    const requests = reads.current;
    const sync = () => {
      callbacks.current.onSync?.();
      if (readStarted.current) refresh();
    };
    const onShow = () => { if (document.visibilityState === 'visible') sync(); };
    channel.current = typeof BroadcastChannel === 'function' ? new BroadcastChannel(channelName) : null;
    if (channel.current) channel.current.onmessage = () => { refresh(undefined, true); callbacks.current.onSync?.(); };
    window.addEventListener('focus', sync);
    window.addEventListener('pageshow', sync);
    document.addEventListener('visibilitychange', onShow);
    return () => {
      channel.current?.close();
      channel.current = null;
      window.removeEventListener('focus', sync);
      window.removeEventListener('pageshow', sync);
      document.removeEventListener('visibilitychange', onShow);
      for (const request of requests.values()) request.controller.abort();
      requests.clear();
    };
  }, [refresh, syncEnabled]);

  const open = () => {
    setNotice('');
    refresh();
    setDialog({ mode: 'bin' });
  };
  const confirm = (target: TrashTarget, action: TrashCommand['action'] = 'delete') => {
    setNotice('');
    setDialog({
      mode: 'confirm', command: { action, target, id: nextCommandId('trash') },
      source: sourcesRef.current.find(item => trashKey(item) === targetKey(target)),
    });
  };
  const dismiss = () => {
    if (writing.current) return;
    setDialog(null);
  };
  const execute = async () => {
    if (dialog?.mode !== 'confirm' || writing.current) return;
    const { command } = dialog;
    const key = targetKey(command.target);
    const source = sourcesRef.current.find(item => trashKey(item) === key);
    if (!source || !isSameSource(source, dialog.source)) {
      setDialog({ ...dialog, error: '此操作所需的项目会话已不可用。请刷新后重新确认。', retryable: false });
      return;
    }
    writing.current = true;
    setBusy(true);
    try {
      const receipt = await applyTrash(source, command);
      reads.current.get(key)?.controller.abort();
      reads.current.delete(key);
      setStates(previous => {
        const snapshot = isSameSource(previous[key]?.source, source) ? previous[key]?.snapshot : undefined;
        const entries = (snapshot?.entries ?? []).filter(entry =>
          entry.id !== command.target.id || entry.kind !== command.target.kind);
        if (command.action === 'delete') entries.push({ ...command.target, revision: receipt.revision });
        return { ...previous, [key]: { source, snapshot: { ...snapshot, entries } } };
      });
      setNotice(`“${command.target.label}”${command.action === 'delete' ? '已移到回收站。' : '已恢复。'}`);
      setDialog(command.action === 'restore' ? { mode: 'bin', restored: command.target } : null);
      callbacks.current.onWrite?.(command);
      channel.current?.postMessage('refresh');
      refresh(key);
    } catch (error) {
      const retryable = !(error instanceof WebAPIError) || error.retryable || error.status >= 500 || [408, 429].includes(error.status);
      setDialog({ ...dialog, error: errorText(error, true), retryable });
    } finally {
      writing.current = false;
      setBusy(false);
    }
  };
  const currentState = (key: string) => {
    const state = states[key];
    return isSameSource(state?.source, sources.find(source => trashKey(source) === key)) ? state : undefined;
  };
  const host = currentState(hostTrashKey);
  const removedProjects = new Set(host?.snapshot?.entries.filter(entry => entry.kind === 'project').map(entry => entry.id));
  const entries = sources.flatMap(source => source.kind === 'goals' && removedProjects.has(source.projectId)
    ? [] : currentState(trashKey(source))?.snapshot?.entries ?? []);
  return {
    dialog, busy, notice, entries, open, confirm, dismiss, execute, refresh,
    hostAvailable: sources.some(source => source.kind === 'host'),
    exampleRevisions: host?.snapshot?.exampleRevisions,
    hostError: host?.error,
    goals: (id: string) => currentState(goalTrashKey(id))?.snapshot?.entries ?? emptyEntries,
    errors: [
      ...(hostConnectionError ? [hostConnectionError] : []),
      ...sources.flatMap(source => {
        const error = currentState(trashKey(source))?.error;
        return error ? [source.kind === 'host' ? error : `${source.label} · ${error}`] : [];
      }),
    ],
    loading: Boolean(hostPending || sources.some(source => !currentState(trashKey(source)))),
    canRestore: (entry: TrashEntry) => sources.some(source =>
      trashKey(source) === targetKey(entry) && (source.kind === 'host' || source.writable)),
  };
}

export type TrashControls = ReturnType<typeof useTrash>;

export function TrashButton({ target, onRemove, disabled }: {
  target: TrashTarget;
  onRemove: (target: TrashTarget) => void;
  disabled?: boolean;
}) {
  const mounted = target.kind === 'project' && target.mounted;
  return (
    <button type="button" className="ag-btn trash-button" aria-haspopup="dialog" disabled={disabled}
      aria-label={`${mounted ? '移除' : '删除'}${targetNames[target.kind]} ${target.label}`}
      onClick={() => onRemove(target)}>{mounted ? '移除' : '删除'}</button>
  );
}

export function TrashLauncher({ controls }: { controls: TrashControls }) {
  return <button type="button" className="ag-btn trash-button" data-trash-launcher
    aria-haspopup="dialog" onClick={controls.open}>回收站</button>;
}

export function TrashDialog({ controls, openTarget }: {
  controls: TrashControls;
  openTarget?: (entry: TrashTarget) => (() => void) | undefined;
}) {
  const { dialog, busy, notice, dismiss } = controls;
  const ref = useRef<HTMLDialogElement>(null);
  const titleId = useId();
  const descriptionId = useId();
  const opened = dialog !== null;
  useLayoutEffect(() => {
    const modal = ref.current;
    if (!modal) return;
    if (opened && !modal.open) modal.showModal();
    if (!opened && modal.open) modal.close();
    if (!opened && notice && document.activeElement === document.body) {
      Array.from(document.querySelectorAll<HTMLButtonElement>('[data-trash-launcher]'))
        .find(button => button.getClientRects().length)?.focus();
    }
  }, [opened, notice]);

  const restored = dialog?.mode === 'bin' ? dialog.restored : undefined;
  const open = restored && openTarget?.(restored);
  const confirmation = dialog?.mode === 'confirm' ? dialog : null;
  const target = confirmation?.command.target;
  const restoring = confirmation?.command.action === 'restore';
  const mounted = target?.kind === 'project' && target.mounted;
  return (
    <>
      <dialog className="trash-dialog" ref={ref} aria-labelledby={titleId} aria-describedby={descriptionId}
        onCancel={event => { if (busy) event.preventDefault(); }} onClose={() => { if (!ref.current?.open) dismiss(); }}>
        {!opened ? null : target && confirmation ? (
          <form key={confirmation.command.id} onSubmit={event => { event.preventDefault(); void controls.execute(); }}>
            <h2 id={titleId}>{restoring ? '恢复' : mounted ? '移除' : '删除'}{targetNames[target.kind]}“{target.label}”？</h2>
            <p id={descriptionId}>
              {target.kind === 'project' && target.goalCount !== undefined ? `移除时包含 ${target.goalCount} 个目标。` : ''}
              {restoring
                ? target.kind === 'project' ? '项目和随项目移除的目标将回到看板。本机文件会保留。此前单独删除的目标仍在项目回收站。'
                  : target.kind === 'goal' ? `目标将恢复到项目“${target.projectLabel}”${target.topicTitle ? `的议题“${target.topicTitle}”` : ''}。本机文件会保留。` : '示例将重新显示在发布示例中。'
                : mounted ? '项目及其目标将从当前看板移除。磁盘上的项目文件会保留。可在本次看板的回收站恢复。下次通过 --project 指定此目录时，项目会重新挂载。'
                  : target.kind === 'project' ? '项目及其目标将从看板移到回收站。本机项目文件、验收和授权记录会保留。可在总看板的回收站恢复项目。'
                  : target.kind === 'goal' ? `目标将从“${target.projectLabel}”移到回收站。本机项目文件、验收和授权记录会保留。可在回收站恢复原目标。`
                    : '示例将从看板移到回收站。可在总看板的回收站恢复。'}
            </p>
            {confirmation.error ? <p className="trash-error" role="alert">{confirmation.error}</p> : null}
            <div className="trash-actions">
              <button autoFocus type="button" className="ag-btn trash-button" disabled={busy}
                onClick={restoring ? controls.open : dismiss}>{restoring ? '返回回收站' : '取消'}</button>
              <button type="submit" className="ag-btn trash-button"
                data-danger={!restoring || undefined} disabled={busy || Boolean(confirmation.error && !confirmation.retryable)}>
                {busy ? '正在等候回执…' : confirmation.retryable ? '重试原操作' : restoring ? '确认恢复' : '移到回收站'}
              </button>
            </div>
          </form>
        ) : (
          <>
            <h2 id={titleId}>回收站</h2>
            <p id={descriptionId}>要找回已删除项目中的目标，请先恢复项目。</p>
            {notice ? <p role="status">{notice}</p> : null}
            {restored && restored.kind !== 'example' && (open
              ? <button type="button" className="ag-btn" onClick={() => { dismiss(); open(); }}>
                  {restored.kind === 'goal' ? '打开原目标' : '打开原项目'}
                </button>
              : <p>已恢复，尚未核对可见范围。请刷新后在原项目查看。</p>)}
            {controls.errors.length ? <p className="trash-error" role="alert">{controls.errors.join(' ')}</p> : null}
            {controls.entries.length ? <ul className="trash-list">
              {controls.entries.map(entry => (
                <li key={JSON.stringify([targetKey(entry), entry.kind, entry.id])}>
                  <div>
                    <strong>{entry.label}</strong>
                    <small>{targetNames[entry.kind]}{entry.kind === 'goal' ? ` · 项目 ${entry.projectLabel}` : ''}
                      {entry.kind === 'goal' && entry.topicTitle ? ` · 议题 ${entry.topicTitle}` : ''}
                      {entry.kind === 'project' ? entry.goalCount === undefined ? ' · 目标数未记录' : ` · 包含 ${entry.goalCount} 个目标` : ''}
                      {entry.deletedAt ? <> · <time dateTime={entry.deletedAt}>{trashDate.format(new Date(entry.deletedAt))}</time></> : null}
                    </small>
                  </div>
                  <button type="button" className="ag-btn trash-button" disabled={!controls.canRestore(entry)}
                    aria-label={`恢复${targetNames[entry.kind]} ${entry.label}${entry.kind === 'goal' ? `（${entry.projectLabel}）` : ''}`}
                    onClick={() => controls.confirm(entry, 'restore')}>恢复</button>
                </li>
              ))}
            </ul> : <p>{controls.loading ? '正在读取回收站…' : controls.errors.length ? '读取失败，可刷新回收站重试。' : '回收站为空。'}</p>}
            <div className="trash-actions">
              <button type="button" className="ag-btn trash-button" onClick={() => controls.refresh(undefined, true)}>刷新回收站</button>
              <button autoFocus type="button" className="ag-btn trash-button" onClick={dismiss}>关闭</button>
            </div>
          </>
        )}
      </dialog>
    </>
  );
}
