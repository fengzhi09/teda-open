import { useEffect, useRef, useState } from 'react';
import type { MouseEvent } from 'react';
import { copyDiagramPng, downloadDiagramPng } from './diagramPng';
import './diagramPreview.css';

type Props = {
  image: string;
  source?: string;
  kind: 'SVG' | 'Mermaid';
  label?: string;
  showInline?: boolean;
  onError: () => void;
};

export function DiagramPreview({ image, source, kind, label = `${kind} 图表`, showInline = true, onError }: Props) {
  const dialog = useRef<HTMLDialogElement>(null);
  const viewport = useRef<HTMLDivElement>(null);
  const [expanded, setExpanded] = useState(false);
  const [zoom, setZoom] = useState<number | null>(null);
  const [natural, setNatural] = useState({ width: 640, height: 360 });
  const [space, setSpace] = useState({ width: 0, height: 0 });
  const [status, setStatus] = useState('');
  const restore = useRef<(() => void) | undefined>(undefined);
  const invoker = useRef<HTMLButtonElement>(null);
  useEffect(() => {
    const element = dialog.current;
    if (!expanded || !element) return;
    element.showModal();
    let disposed = false;
    const fullscreenChanged = () => { if (!document.fullscreenElement && !disposed && element.open) element.close(); };
    document.addEventListener('fullscreenchange', fullscreenChanged);
    // Stop ancestor dialog/session capture handlers, retaining native cancel.
    const containEscape = (event: KeyboardEvent) => {
      if (event.key === 'Escape') event.stopImmediatePropagation();
    };
    window.addEventListener('keydown', containEscape, true);
    // The modal remains a full viewport layer when Fullscreen API is denied.
    const surface = element.firstElementChild as HTMLElement | null;
    if (surface?.requestFullscreen) void surface.requestFullscreen().catch(() => { /* Modal is the supported fallback. */ });
    return () => {
      disposed = true;
      document.removeEventListener('fullscreenchange', fullscreenChanged);
      window.removeEventListener('keydown', containEscape, true);
      if (element.open) element.close();
      restore.current?.(); restore.current = undefined;
      const button = invoker.current;
      const exiting = document.fullscreenElement === surface ? document.exitFullscreen().catch(() => { /* Already leaving fullscreen. */ }) : Promise.resolve();
      // Native fullscreen may clear focus after dialog.close(). Wait until both
      // transitions finish, and do not steal focus after navigation or a new input.
      void exiting.then(() => requestAnimationFrame(() => {
        if (!button?.isConnected || !button.getClientRects().length || dialog.current?.open) return;
        if (document.activeElement === document.body || document.activeElement === element || element.contains(document.activeElement)) button.focus({ preventScroll: true });
      }));
    };
  }, [expanded]);
  useEffect(() => {
    const element = viewport.current;
    if (!expanded || !element) return;
    const measure = () => setSpace({ width: element.clientWidth, height: element.clientHeight });
    measure();
    window.addEventListener('resize', measure);
    const observer = typeof ResizeObserver === 'undefined' ? undefined : new ResizeObserver(measure);
    observer?.observe(element);
    return () => { observer?.disconnect(); window.removeEventListener('resize', measure); };
  }, [expanded]);
  // The image-space includes a 16px gutter on each side, keeping all edges
  // reachable even when the proportional image exceeds both viewport axes.
  const scale = Math.min(Math.max(1, space.width - 32) / natural.width, Math.max(1, space.height - 32) / natural.height) * (zoom ?? 100) / 100;
  const size = { width: natural.width * scale, height: natural.height * scale };
  function expand(event: MouseEvent<HTMLButtonElement>) {
    invoker.current = event.currentTarget;
    const positions: [Element, number, number][] = [];
    for (let node = dialog.current?.parentElement; node; node = node.parentElement) positions.push([node, node.scrollLeft, node.scrollTop]);
    restore.current = () => { for (const [node, left, top] of positions) { node.scrollLeft = left; node.scrollTop = top; } };
    setZoom(null); setExpanded(true);
  }
  async function copyPng() {
    try { await copyDiagramPng(image); setStatus('PNG 已复制'); }
    catch { setStatus('PNG 复制失败，可下载 PNG 后使用。'); }
  }
  async function download() {
    try { await downloadDiagramPng(image); setStatus('PNG 已下载'); }
    catch { setStatus('PNG 下载失败。'); }
  }
  async function copySource() {
    if (source === undefined) return;
    try { await navigator.clipboard.writeText(source); setStatus('源码已复制'); }
    catch { setStatus('源码复制失败，请选择源码复制。'); }
  }
  const tools = <>
    <button type="button" data-diagram-copy-png onClick={() => void copyPng()}>复制 PNG</button>
    <button type="button" data-diagram-download-png onClick={() => void download()}>下载 PNG</button>
  </>;
  const img = (large = false) => <img data-svg-diagram={kind === 'SVG' ? '' : undefined} data-mermaid-diagram={kind === 'Mermaid' ? '' : undefined}
    className={large ? 'diagram-large-image' : 'model-diagram'} src={image} alt={source === undefined ? label : `${label}；结构说明见源码`} onError={onError}
    onLoad={event => { const image = event.currentTarget; if (image.naturalWidth && image.naturalHeight) setNatural({ width: image.naturalWidth, height: image.naturalHeight }); }}
    style={large ? size : undefined} />;
  return <>
    <div className="model-code-toolbar diagram-toolbar"><span>{kind}</span><div>
      <button type="button" data-diagram-fullscreen onClick={expand}>全屏</button>{tools}
      {source !== undefined && <button type="button" data-code-copy onClick={() => void copySource()}>复制代码</button>}
    </div></div>
    <p className="diagram-feedback" role="status">{!expanded ? status : ''}</p>
    {showInline && <div className="model-diagram-scroll" tabIndex={0}>{img()}</div>}
    {source !== undefined && <details data-mermaid-source={kind === 'Mermaid' ? '' : undefined} data-svg-source={kind === 'SVG' ? '' : undefined}><summary>图表源码</summary><pre><code>{source}</code></pre></details>}
    <dialog ref={dialog} data-diagram-dialog className="diagram-dialog" aria-label={label}
      onKeyDown={event => { if (event.key === 'Escape') event.stopPropagation(); }}
      onCancel={event => { event.preventDefault(); event.stopPropagation(); dialog.current?.close(); }} onClose={() => setExpanded(false)}>
      {expanded && <div className="diagram-fullscreen-surface"><div className="diagram-dialog-toolbar"><h1>{label}</h1><div>{tools}
        <button type="button" aria-label="缩小" onClick={() => setZoom(value => Math.max(25, (value ?? 100) - 25))}>−</button>
        <output>{zoom === null ? '适应' : `${zoom}%`}</output>
        <button type="button" aria-label="放大" onClick={() => setZoom(value => Math.min(400, (value ?? 100) + 25))}>+</button>
        <button type="button" onClick={() => setZoom(null)}>适应窗口</button>
        <button type="button" autoFocus onClick={() => dialog.current?.close()}>关闭</button>
      </div></div>
      <p className="diagram-feedback" role="status">{expanded ? status : ''}</p>
      <div ref={viewport} className="diagram-viewport" tabIndex={0}><div className="diagram-image-space" style={{ width: size.width + 32, height: size.height + 32 }}>{img(true)}</div></div></div>}
    </dialog>
  </>;
}
