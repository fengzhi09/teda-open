import { Component, lazy, Suspense, useCallback, useEffect, useMemo, useRef, useState } from 'react';
import type { ReactNode } from 'react';
import type { TedaWebClient } from '../api/client';
import { parseDisplayQuery, parseDisplayResponse } from './protocol';
import type { DisplayMessages, DisplayQuery } from './protocol';
import './dataDisplay.css';

const DisplaySurface = lazy(() => import('./DisplaySurface').then(module => ({ default: module.DisplaySurface })));

export interface DisplayContext {
  client: TedaWebClient;
  instanceId: string;
  workspaceId: string;
  scope?: string;
  projectLabel?: string;
}

type DisplayState =
  | { kind: 'idle' }
  | { kind: 'loading' }
  | { kind: 'ready'; messages: DisplayMessages; text: string }
  | { kind: 'failed'; text?: string }
  | { kind: 'expired' };

const failed = '数据展示暂不可用，请查看原始 JSON。';

class DisplayErrorBoundary extends Component<{ children: ReactNode; onError: () => void }, { failed: boolean }> {
  state = { failed: false };
  static getDerivedStateFromError() { return { failed: true }; }
  componentDidCatch() { this.props.onError(); }
  render() { return this.state.failed ? null : this.props.children; }
}

function DisplayRequest({ source, query, client, workspaceId, instanceId, projectLabel }: DisplayContext & {
  source: string;
  query: DisplayQuery;
}) {
  const [state, setState] = useState<DisplayState>({ kind: 'idle' });
  const pending = useRef<AbortController | null>(null);
  const progress = query.source === 'project_progress';
  const load = useCallback(async () => {
    if (pending.current) return;
    const controller = new AbortController();
    pending.current = controller;
    setState({ kind: 'loading' });
    try {
      const args = { workspace_id: workspaceId, instance_id: instanceId, query };
      const out = await client.readDataDisplay(args, controller.signal);
      controller.signal.throwIfAborted();
      const current = client.getSessionMeta();
      if (current?.instance_id !== instanceId || !(Date.parse(current.expires_at) > Date.now())) {
        setState({ kind: 'expired' });
        return;
      }
      const messages = parseDisplayResponse(out, args);
      setState(messages ? { kind: 'ready', messages, text: out.text } : { kind: 'failed' });
    } catch {
      if (!controller.signal.aborted) setState({ kind: 'failed' });
    } finally {
      if (pending.current === controller) pending.current = null;
    }
  }, [client, instanceId, query, workspaceId]);
  const fail = useCallback(() => {
    setState(current => current.kind === 'ready' ? { kind: 'failed', text: current.text } : current);
  }, []);

  useEffect(() => {
    let mounted = true;
    const expire = () => {
      pending.current?.abort();
      setState({ kind: 'expired' });
    };
    const unsubscribe = client.subscribeSessionExpired(expire);
    const session = client.getSessionMeta();
    const expiresAt = Date.parse(session?.expires_at ?? '');
    const delay = expiresAt - Date.now();
    const expiry = Number.isFinite(delay) && delay > 0 && delay <= 2_147_483_647
      ? window.setTimeout(expire, delay) : undefined;
    if (session?.instance_id !== instanceId || !(delay > 0)) expire();
    else if (!progress) queueMicrotask(() => { if (mounted) void load(); });

    return () => {
      mounted = false;
      pending.current?.abort();
      pending.current = null;
      unsubscribe();
      window.clearTimeout(expiry);
    };
  }, [client, instanceId, load, progress]);

  return <div className="data-display" data-teda-display={query.template}>
    {progress ? <div className="data-display-query">
      <span title={projectLabel || undefined}>范围：当前工程</span>
      <button type="button" aria-disabled={state.kind === 'loading' || state.kind === 'expired'}
        onClick={() => { if (state.kind !== 'loading' && state.kind !== 'expired') void load(); }}>
        {state.kind === 'ready' || state.kind === 'failed' ? '刷新' : '查看项目进度'}
      </button>
    </div> : <p className="data-display-meta">来源由本条助手消息声明。</p>}
    <div role="status">
      {state.kind === 'loading' && <p>正在加载数据展示…</p>}
      {state.kind === 'failed' && <p>{failed}</p>}
      {state.kind === 'expired' && <p>工程会话已失效，请重新连接后查看。</p>}
    </div>
    {state.kind === 'failed' && state.text && <p className="data-display-receipt">{state.text}</p>}
    {state.kind === 'ready' && <DisplayErrorBoundary onError={fail}><Suspense fallback={<p role="status">正在加载展示模板…</p>}>
      <DisplaySurface messages={state.messages} template={query.template} onError={fail} />
    </Suspense></DisplayErrorBoundary>}
    <details className="data-display-source" open={state.kind === 'failed' || state.kind === 'expired' || undefined}>
      <summary>原始 JSON</summary><pre><code>{source}</code></pre>
      {progress && state.kind === 'ready' && <pre className="data-display-receipt">{state.text}</pre>}
    </details>
  </div>;
}

export function DataDisplayBlock({ source, context }: { source: string; context: DisplayContext }) {
  const query = useMemo(() => parseDisplayQuery(source), [source]);
  if (!query) return <div className="data-display">
    <p>{failed}</p>
    <details className="data-display-source" open><summary>原始 JSON</summary><pre><code>{source}</code></pre></details>
  </div>;
  return <DisplayRequest {...context} key={JSON.stringify([context.instanceId, context.workspaceId, context.scope, source])}
    source={source} query={query} />;
}
