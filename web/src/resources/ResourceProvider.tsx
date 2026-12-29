import { createContext, useContext, useEffect, useId, useLayoutEffect, useRef, useState } from 'react';
import type { ReactNode } from 'react';
import { createPortal } from 'react-dom';
import type { TedaWebClient } from '../api/client';
import { classifyResource, scanResources } from './targets';
import { canPreviewFileName, FilePreview } from './FilePreview';
import './resources.css';

function fileActions(target: string) {
  const path = target.replace(/:\d+(?::\d+)?$/, '');
  return { preview: canPreviewFileName(path), open: !/\.(?:html?|svg|xml)$/i.test(path) };
}

type Selection = { target: string; trigger: HTMLElement };
type ResourceContextValue = { menuId: string; selected?: Selection; show: (value: Selection, toggle?: boolean) => void; shortcut: (value: Selection, secondary: boolean) => void };
const ResourceContext = createContext<ResourceContextValue | null>(null);
const actionIcons = {
  preview: 'M2 8s4-5 10-5 10 5 10 5-4 5-10 5S2 8 2 8Zm10-2a2 2 0 1 0 0 4 2 2 0 0 0 0-4',
  open: 'M13 3h7v7M20 3 9 14M10 4H4v16h16v-6',
  download: 'M12 3v12m-5-5 5 5 5-5M4 16v5h16v-5',
  browser: 'M21 12a9 9 0 1 1-18 0 9 9 0 0 1 18 0ZM3 12h18M12 3c-5 5-5 13 0 18 5-5 5-13 0-18Z',
  file: 'M14 2H5v20h14V7Zm0 0v5h5',
  copy: 'M9 7h12v14H9ZM15 7V3H3v14h6',
  check: 'm5 12 4 4L19 6',
};
function ActionIcon({ kind }: { kind: keyof typeof actionIcons }) {
  return <svg aria-hidden="true" focusable="false" viewBox="0 0 24 24" className="resource-action-icon"><path d={actionIcons[kind]} /></svg>;
}

export function ResourceLinksDisabled({ children }: { children: ReactNode }) {
  return <ResourceContext.Provider value={null}>{children}</ResourceContext.Provider>;
}

export function ResourceProvider({ client, workspaceId, children }: { client?: TedaWebClient; workspaceId?: string; children: ReactNode }) {
  const session = client?.getSessionMeta();
  return <ResourceScope scopeKey={`${workspaceId}:${session?.instance_id}:${session?.csrf}`} client={client} workspaceId={workspaceId}>{children}</ResourceScope>;
}

function ResourceScope({ client, workspaceId, scopeKey, children }: { client?: TedaWebClient; workspaceId?: string; scopeKey: string; children: ReactNode }) {
  const [selected, setSelected] = useState<Selection>();
  const [file, setFile] = useState<File>();
  const [error, setError] = useState('');
  const [busy, setBusy] = useState(false);
  const [copied, setCopied] = useState(false);
  const request = useRef<AbortController | null>(null);
  const menu = useRef<HTMLDivElement>(null);
  const picker = useRef<HTMLInputElement>(null);
  const id = useId();
  const modifier = /Mac|iPhone|iPad|iPod/.test(typeof navigator === 'undefined' ? '' : navigator.userAgent) ? '⌘' : 'Ctrl';
  const nativeFocus = typeof HTMLElement !== 'undefined' && 'focusGroup' in HTMLElement.prototype;
  const nativePopover = typeof HTMLElement !== 'undefined' && 'showPopover' in HTMLElement.prototype;
  const trigger = useRef<HTMLElement | null>(null);

  function cancel() { request.current?.abort(); request.current = null; setBusy(false); }
  function close(restore = true) {
    cancel();
    setSelected(undefined);
    setError('');
    if (restore) trigger.current?.focus({ preventScroll: true });
  }
  useEffect(() => () => request.current?.abort(), []);
  useLayoutEffect(() => { cancel(); setSelected(undefined); setFile(undefined); setError(''); }, [client, scopeKey]);
  useEffect(() => client?.subscribeSessionExpired?.(() => { cancel(); setSelected(undefined); setFile(undefined); }), [client]);
  useEffect(() => {
    if (!selected) return;
    const escape = (event: KeyboardEvent) => {
      if (event.key !== 'Escape') return;
      event.preventDefault(); event.stopPropagation(); event.stopImmediatePropagation(); close();
    };
    document.addEventListener('keydown', escape, true);
    return () => document.removeEventListener('keydown', escape, true);
  }, [selected]);
  useLayoutEffect(() => {
    const panel = menu.current;
    if (!selected || !panel) return;
    const anchor = `--resource-${id.replace(/[^a-z0-9-]/gi, '')}`;
    const previousAnchor = selected.trigger.style.getPropertyValue('anchor-name');
    if (typeof ToggleEvent === 'undefined' || !('source' in ToggleEvent.prototype)) {
      selected.trigger.style.setProperty('anchor-name', anchor);
      panel.style.setProperty('position-anchor', anchor);
    }
    if (nativePopover && panel.matches(':popover-open')) panel.hidePopover();
    if (nativePopover) (panel.showPopover as (options?: { source: HTMLElement }) => void)({ source: selected.trigger });
    function place() {
      if (typeof CSS !== 'undefined' && CSS.supports?.('position-area: block-end') && nativePopover) return;
      const rect = selected!.trigger.getBoundingClientRect();
      const size = panel!.getBoundingClientRect();
      panel!.style.left = `${Math.max(8, Math.min(rect.left, window.innerWidth - size.width - 8))}px`;
      panel!.style.top = `${Math.max(8, Math.min(rect.bottom + 5, window.innerHeight - size.height - 8))}px`;
    }
    place();
    const outside = (event: Event) => {
      if (!panel.contains(event.target as Node) && !selected.trigger.contains(event.target as Node)) close(false);
    };
    const toggled = (event: Event) => { if ((event as ToggleEvent).newState === 'closed') close(); };
    document.addEventListener('pointerdown', outside);
    document.addEventListener('focusin', outside);
    window.addEventListener('resize', place);
    window.addEventListener('scroll', place, true);
    panel.addEventListener('toggle', toggled);
    return () => {
      document.removeEventListener('pointerdown', outside);
      document.removeEventListener('focusin', outside);
      window.removeEventListener('resize', place);
      window.removeEventListener('scroll', place, true);
      panel.removeEventListener('toggle', toggled);
      if (previousAnchor) selected.trigger.style.setProperty('anchor-name', previousAnchor);
      else selected.trigger.style.removeProperty('anchor-name');
    };
  }, [selected]);

  async function act(action: 'preview' | 'download' | 'open' | 'browser', target = selected?.target) {
    if (!target || request.current || !client || !workspaceId) return;
    const controller = new AbortController();
    request.current = controller;
    setBusy(true); setError('');
    try {
      if (action === 'preview' || action === 'download') {
        const result = await client.resource(workspaceId, 'read', target.replace(/:\d+(?::\d+)?$/, ''), controller.signal);
        if (controller.signal.aborted) return;
        if (action === 'preview') { close(); setFile(result); }
        else {
          const url = URL.createObjectURL(result);
          const anchor = document.createElement('a');
          anchor.href = url; anchor.download = result.name; anchor.click();
          window.setTimeout(() => URL.revokeObjectURL(url), 1000);
          close();
        }
      } else {
        await client.resource(workspaceId, action, action === 'open' ? target.replace(/:\d+(?::\d+)?$/, '') : target, controller.signal);
        if (!controller.signal.aborted) close();
      }
    } catch (reason) {
      if (!controller.signal.aborted) setError(reason instanceof Error ? reason.message : '资源操作失败，请重试。');
    } finally { if (request.current === controller) { request.current = null; setBusy(false); } }
  }
  async function copy() {
    if (!selected) return;
    try { await navigator.clipboard.writeText(selected.target); setCopied(true); }
    catch { setError('复制失败，请选择上方完整地址手动复制。'); }
  }
  const isURL = selected && classifyResource(selected.target)?.kind === 'url';
  const role = nativeFocus ? undefined : 'menuitem';
  const fileOptions = fileActions(selected?.target ?? '');
  return <ResourceContext.Provider value={{ menuId: id, selected, show(value, toggle = true) {
    if (selected?.trigger === value.trigger) { if (toggle) close(); return; }
    cancel(); setError(''); setCopied(false); trigger.current = value.trigger; setSelected(value);
  }, shortcut(value, secondary) {
    const { target } = value;
    if (!(classifyResource(target)?.kind === 'url' && secondary)) {
      trigger.current = value.trigger; setError(''); setSelected(value);
    }
    if (classifyResource(target)?.kind === 'url') {
      if (secondary) window.open(target, '_blank', 'noopener,noreferrer');
      else void act('browser', target);
    } else {
      const options = fileActions(target);
      void act((secondary || !options.preview) && options.open ? 'open' : 'preview', target);
    }
  } }}>
    {children}
    {selected ? createPortal(<div id={id} ref={menu} className="resource-menu" data-dialog-layer="menu" {...(nativePopover ? { popover: 'auto' as const } : {})}>
      <div className="resource-menu-target"><span title={selected.target}>{selected.target}</span><button type="button" aria-label="复制完整地址" onKeyDown={event => {
        if (event.key !== 'Tab') return;
        if (event.shiftKey) { close(); return; }
        event.preventDefault();
        menu.current?.querySelector<HTMLElement>('[focusgroup] button:not(:disabled), [focusgroup] a')?.focus();
      }} onClick={() => void copy()}><ActionIcon kind={copied ? 'check' : 'copy'} /></button></div>
      <div {...({ focusgroup: 'menu nomemory' } as Record<string, string>)} role={nativeFocus ? undefined : 'menu'} aria-label="资源操作"
        onKeyDown={event => {
          if (event.key === 'Escape') { event.preventDefault(); event.stopPropagation(); close(); return; }
          if (event.key === 'Tab') {
            if (event.shiftKey) {
              event.preventDefault(); menu.current?.querySelector<HTMLElement>('[aria-label="复制完整地址"]')?.focus();
            } else close();
            return;
          }
          if (nativeFocus || !['ArrowDown', 'ArrowUp', 'Home', 'End'].includes(event.key)) return;
          const items = [...event.currentTarget.querySelectorAll<HTMLElement>('[role="menuitem"]:not(:disabled)')];
          const current = items.indexOf(document.activeElement as HTMLElement);
          const next = event.key === 'Home' ? 0 : event.key === 'End' ? items.length - 1 : (current + (event.key === 'ArrowUp' ? -1 : 1) + items.length) % items.length;
          event.preventDefault(); items[next]?.focus();
        }}>
        {isURL ? <>
          <button type="button" role={role} disabled={busy || !workspaceId || !client} onClick={() => void act('browser')}><ActionIcon kind="browser" />系统浏览器打开 <kbd aria-hidden="true">{modifier} + 点击</kbd></button>
          <a role={role} href={selected.target} target="_blank" rel="noopener noreferrer" onClick={() => close()}><ActionIcon kind="open" />在新标签页中打开 <kbd aria-hidden="true">⇧ + {modifier} + 点击</kbd></a>
        </> : <>
          {fileOptions.preview ? <button type="button" role={role} disabled={busy || !workspaceId || !client} onClick={() => void act('preview')}><ActionIcon kind="preview" />预览 <kbd aria-hidden="true">{modifier} + 点击</kbd></button> : null}
          {fileOptions.open ? <button type="button" role={role} disabled={busy || !workspaceId || !client} onClick={() => void act('open')}><ActionIcon kind="open" />默认程序打开 <kbd aria-hidden="true">{fileOptions.preview ? `⇧ + ${modifier} + 点击` : `${modifier} + 点击`}</kbd></button> : null}
          <button type="button" role={role} disabled={busy || !workspaceId || !client} onClick={() => void act('download')}><ActionIcon kind="download" />下载文件</button>
          <button type="button" role={role} disabled={busy} title="选择工程外文件，仅在浏览器本地预览，不会上传" onClick={() => picker.current?.click()}><ActionIcon kind="file" />选择本地文件预览…</button>
        </>}
      </div>
      {busy ? <p role="status">正在处理…</p> : null}
      {copied ? <p role="status">已复制</p> : null}
      {error ? <p role="alert">{error}</p> : null}
    </div>, selected.trigger.closest('dialog[open]') ?? document.body) : null}
    <input ref={picker} type="file" hidden aria-label="选择本地预览文件" onChange={event => {
      const chosen = event.target.files?.[0]; event.target.value = '';
      if (chosen) { close(); setFile(chosen); }
    }} />
    {file ? <ResourceLinksDisabled><FilePreview file={file} onClose={() => { setFile(undefined); requestAnimationFrame(() => trigger.current?.focus({ preventScroll: true })); }} /></ResourceLinksDisabled> : null}
  </ResourceContext.Provider>;
}

export function ResourceLink({ target, children }: { target: string; children: ReactNode }) {
  const context = useContext(ResourceContext);
  const reference = useRef<HTMLButtonElement>(null);
  const resource = classifyResource(target);
  if (!resource) return <>{children}</>;
  if (!context) return children === target ? <>{children}</> : <span className="model-link-text">{children}<span className="model-link-target"> ({target})</span></span>;
  const expanded = Boolean(reference.current && context.selected?.trigger === reference.current);
  return <button ref={reference} type="button" className="resource-link" title={target} aria-haspopup="menu" aria-expanded={expanded} aria-controls={expanded ? context.menuId : undefined}
    onClick={event => {
      event.stopPropagation();
      if (event.ctrlKey || event.metaKey) { context.shortcut({ target, trigger: event.currentTarget }, event.shiftKey); return; }
      context.show({ target, trigger: event.currentTarget });
      if (event.detail === 0) requestAnimationFrame(() => document.querySelector<HTMLElement>('.resource-menu [focusgroup] button:not(:disabled), .resource-menu [focusgroup] a')?.focus());
    }} onKeyDown={event => {
      if (event.key !== 'ArrowDown') return;
      event.preventDefault(); event.stopPropagation(); context.show({ target, trigger: event.currentTarget }, false);
      requestAnimationFrame(() => document.querySelector<HTMLElement>('.resource-menu [focusgroup] button:not(:disabled), .resource-menu [focusgroup] a')?.focus());
    }}>{children}</button>;
}

export function ResourceText({ text }: { text: string }) {
  return <>{scanResources(text).map((part, index) => part.target ? <ResourceLink key={index} target={part.target}>{part.text}</ResourceLink> : part.text)}</>;
}
