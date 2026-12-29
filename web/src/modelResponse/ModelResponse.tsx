import { Children, isValidElement, memo, useEffect, useId, useLayoutEffect, useMemo, useRef, useState } from 'react';
import type { ReactNode } from 'react';
import Markdown from 'react-markdown';
import type { Components } from 'react-markdown';
import remarkGfm from 'remark-gfm';
import rehypePrism from 'rehype-prism-plus/common';
import { renderDiagram } from './diagram';
import { DiagramPreview } from './DiagramPreview';
import { SvgPreview } from './SvgPreview';
import { captureReadingAnchor, restoreReadingAnchor, scrollParent } from './readingAnchor';
import type { ReadingAnchor } from './readingAnchor';
import './modelResponse.css';
import { DataDisplayBlock } from '../dataDisplay/DataDisplayBlock';
import type { DisplayContext } from '../dataDisplay/DataDisplayBlock';
import { dataDisplayFences } from '../dataDisplay/markdown';
import { ResourceLink } from '../resources/ResourceProvider';
import { classifyResource, markdownResourceTarget, resourceLinksPlugin } from '../resources/targets';

function textOf(children: ReactNode): string {
  return Children.toArray(children).map(child => typeof child === 'string' || typeof child === 'number' ? String(child) : isValidElement<{ children?: ReactNode }>(child) ? textOf(child.props.children) : '').join('');
}

function CodeBlock({ children, streaming }: { children?: ReactNode; streaming: boolean }) {
  const code = Children.toArray(children).find(isValidElement) as React.ReactElement<{ className?: string }> | undefined;
  const language = /language-([\w-]+)/.exec(code?.props.className ?? '')?.[1] ?? 'text';
  const source = textOf(children).replace(/\n$/, '');
  const [copyState, setCopyState] = useState('复制代码');
  const [diagram, setDiagram] = useState('');
  const [error, setError] = useState('');
  const [dark, setDark] = useState(() => document.documentElement.dataset.theme !== 'light');
  useEffect(() => {
    if (language !== 'mermaid') return;
    const observer = new MutationObserver(() => setDark(document.documentElement.dataset.theme !== 'light'));
    observer.observe(document.documentElement, { attributes: true, attributeFilter: ['data-theme'] });
    return () => observer.disconnect();
  }, [language]);
  useEffect(() => {
    if (language !== 'mermaid' || streaming) return;
    let cancelled = false;
    setDiagram(''); setError('');
    const timer = window.setTimeout(() => {
      if (!cancelled) { setError('图表绘制超时，请查看源码。'); cancelled = true; }
    }, 8000);
    void renderDiagram(source, dark).then(
      image => { if (!cancelled) setDiagram(image); },
      () => { if (!cancelled) setError('图表无法显示，请查看源码。'); },
    ).finally(() => window.clearTimeout(timer));
    return () => { cancelled = true; window.clearTimeout(timer); };
  }, [language, source, streaming, dark]);
  async function copy() {
    try { await navigator.clipboard.writeText(source); setCopyState('已复制'); }
    catch { setCopyState('复制失败，请选择源码复制'); }
  }
  if (language === 'svg' && !streaming) return <SvgPreview source={source} />;
  return <div className="model-code" data-diagram-pending={language === 'mermaid' && !streaming && !diagram && !error}>
    {!diagram && <div className="model-code-toolbar"><span>{language}</span><button type="button" data-code-copy aria-label="复制代码" onClick={() => void copy()}>{copyState}</button></div>}
    {language === 'mermaid' ? <>
      {diagram ? <DiagramPreview image={diagram} source={source} kind="Mermaid" onError={() => { setDiagram(''); setError('图表无法显示，请查看源码。'); }} /> : <>
        <p className="model-diagram-status">{error || (streaming ? '生成结束后显示图表' : '正在绘制图表…')}</p>
        <details data-mermaid-source open><summary>图表源码</summary><pre><code>{source}</code></pre></details>
      </>}
    </> : <pre>{children}</pre>}
  </div>;
}

const MarkdownBody = memo(function MarkdownBody({ text, streaming, dataDisplay }: {
  text: string;
  streaming: boolean;
  dataDisplay?: DisplayContext;
}) {
  const components = useMemo<Components>(() => ({
    a: ({ children, href, node }) => {
      const literal = node?.properties?.['data-resource-target'];
      const target = typeof literal === 'string' ? literal : markdownResourceTarget(href ?? '');
      return classifyResource(target) ? <ResourceLink target={target}>{children}</ResourceLink> : <span className="model-link-text">{children}</span>;
    },
    code: ({ children, className, node }) => {
      const target = node?.properties?.['data-resource-inline-target'];
      return typeof target === 'string' ? <code><ResourceLink target={target}>{children}</ResourceLink></code> : <code className={className}>{children}</code>;
    },
    img: ({ alt }) => <span className="model-image-alt">[图片：{alt || '未加载'}]</span>,
    pre: ({ children, node }) => {
      const code = node?.children[0];
      if (!streaming && dataDisplay && code?.type === 'element' && code.properties['data-display-fence'] === 'closed') {
        return <DataDisplayBlock source={textOf(children).replace(/\n$/, '')} context={dataDisplay} />;
      }
      return <CodeBlock streaming={streaming}>{children}</CodeBlock>;
    },
    table: ({ children }) => <div className="model-table-scroll" tabIndex={0}><table>{children}</table></div>,
  }), [dataDisplay, streaming]);
  const plugins = dataDisplay && !streaming ? [remarkGfm, resourceLinksPlugin, dataDisplayFences] : [remarkGfm, resourceLinksPlugin];
  return <Markdown skipHtml remarkPlugins={plugins} rehypePlugins={[[rehypePrism, { ignoreMissing: true }]]}
    urlTransform={url => classifyResource(url) ? url : ''}
    components={components}>{text}</Markdown>;
});

export const ModelResponse = memo(function ModelResponse({ text, streaming = false, dataDisplay }: {
  text: string;
  streaming?: boolean;
  dataDisplay?: DisplayContext;
}) {
  const body = useRef<HTMLDivElement>(null);
  const follow = useRef(true);
  const reading = useRef<ReadingAnchor | undefined>(undefined);
  const restoring = useRef(false);
  const wasStreaming = useRef(streaming);
  const [long, setLong] = useState(false);
  const [collapsed, setCollapsed] = useState(false);
  const id = useId();
  useLayoutEffect(() => {
    const element = body.current;
    if (element && wasStreaming.current && !streaming && reading.current) {
      restoring.current = true;
      restoreReadingAnchor(element, reading.current);
    }
    wasStreaming.current = streaming;
  }, [streaming]);
  useEffect(() => {
    const element = body.current;
    if (!element || streaming || collapsed || !restoring.current || !reading.current) return;
    const parent = scrollParent(element);
    const events = ['wheel', 'touchstart', 'pointerdown', 'keydown'];
    let frame = 0;
    const stopRestoring = () => {
      restoring.current = false;
      for (const name of events) parent.removeEventListener(name, stopRestoring);
      observer.disconnect();
      element.removeEventListener('load', finishIfSettled, true);
      cancelAnimationFrame(frame);
    };
    const finishIfSettled = () => {
      cancelAnimationFrame(frame);
      frame = requestAnimationFrame(() => {
        if (element.querySelector('[data-diagram-pending="true"]') ||
            [...element.querySelectorAll('img')].some(image => !image.complete)) return;
        if (reading.current) restoreReadingAnchor(element, reading.current);
        stopRestoring();
      });
    };
    const observer = new MutationObserver(finishIfSettled);
    observer.observe(element, { subtree: true, childList: true, attributes: true });
    for (const name of events) parent.addEventListener(name, stopRestoring, { passive: true });
    element.addEventListener('load', finishIfSettled, true);
    finishIfSettled();
    return stopRestoring;
  }, [streaming, collapsed]);
  useEffect(() => {
    const element = body.current;
    if (!element) return;
    const measure = () => {
      if (collapsed && !streaming) return;
      setLong(element.scrollHeight > Math.min(window.innerHeight * .42, 384) + 8);
      if (streaming && follow.current) element.scrollTop = element.scrollHeight;
      if (!streaming && restoring.current && reading.current) restoreReadingAnchor(element, reading.current);
    };
    measure();
    window.addEventListener('resize', measure);
    if (typeof ResizeObserver === 'undefined') return () => window.removeEventListener('resize', measure);
    const observer = new ResizeObserver(measure);
    observer.observe(element);
    if (element.firstElementChild) observer.observe(element.firstElementChild);
    return () => { observer.disconnect(); window.removeEventListener('resize', measure); };
  }, [text, streaming, collapsed]);
  return <div className="model-response" data-model-response data-streaming={streaming} data-collapsed={collapsed && !streaming}>
    <div id={id} ref={body} className="model-response-body" hidden={collapsed && !streaming}
      tabIndex={streaming && long ? 0 : undefined}
      onScroll={event => {
        event.stopPropagation();
        if (!streaming) return;
        const el = event.currentTarget;
        follow.current = el.scrollHeight - el.scrollTop - el.clientHeight < 8;
        reading.current = follow.current ? undefined : captureReadingAnchor(el);
      }}
      onWheel={event => { if (event.deltaY < 0) follow.current = false; }}
      onKeyDown={event => { if (['ArrowUp', 'PageUp', 'Home'].includes(event.key)) follow.current = false; }}>
      <div className="model-response-content">{!streaming && /^(?:<\?xml[^>]*>\s*)?<svg[\s/>]/i.test(text.trim()) && /(?:<\/svg>|\/>)\s*$/i.test(text.trim()) ? <SvgPreview source={text.trim()} /> : <MarkdownBody text={text} streaming={streaming} dataDisplay={dataDisplay} />}</div>
    </div>

    {!streaming && long ? <button type="button" className="model-response-toggle" aria-expanded={!collapsed} aria-controls={id} onClick={() => {
      restoring.current = false;
      if (collapsed && body.current) {
        setCollapsed(false);
        requestAnimationFrame(() => body.current?.scrollIntoView?.({ block: 'start' }));
      } else setCollapsed(true);
    }}>{collapsed ? '展开回复' : '收起回复'}</button> : null}
  </div>;
});
