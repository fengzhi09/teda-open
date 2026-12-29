import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { WebAPIError, type TedaWebClient } from '../api/client';
import type { BoardDelivery, BoardGoal, PresalesQuoteItem, PresalesQuoteOut } from '../api/types';

type QuoteEvidence = Omit<PresalesQuoteOut, 'request_id' | 'api_version' | 'instance_id'>;

const offlineMessage = '连接不可用，报价待核实。';

interface PresalesQuoteProps {
  client: TedaWebClient;
  instanceId: string;
  goal: Pick<BoardGoal, 'id' | 'revision'>;
  delivery: Pick<BoardDelivery, 'id' | 'source_revision' | 'interactive_resource'>;
  items: PresalesQuoteItem[];
}

export function PresalesQuote({ client, instanceId, goal, delivery, items }: PresalesQuoteProps) {
  const [sku, setSKU] = useState(items[0].sku);
  const [quote, setQuote] = useState<QuoteEvidence>();
  const [title, setTitle] = useState('');
  const { id: goalId, revision: goalRevision } = goal;
  const { id: deliveryId, source_revision: sourceRevision } = delivery;
  const { source, package_id, revision, sha256, page_sha256 } = delivery.interactive_resource ?? {};
  const resource = useMemo(() => source !== undefined && package_id !== undefined &&
    revision !== undefined && sha256 !== undefined && page_sha256
    ? { source, package_id, revision, sha256, page_sha256 } : undefined, [source, package_id, revision, sha256, page_sha256]);
  const [message, setMessage] = useState('');
  const [pending, setPending] = useState(false);
  const read = useRef<AbortController | null>(null);

  useEffect(() => {
    function handleOffline() {
      read.current?.abort();
      read.current = null;
      setPending(false);
      setQuote(undefined);
      setMessage(offlineMessage);
    }
    window.addEventListener('offline', handleOffline);
    return () => {
      read.current?.abort();
      read.current = null;
      window.removeEventListener('offline', handleOffline);
    };
  }, []);

  useEffect(() => {
    if (!quote) return;
    const expiresAt = Date.parse(quote.expires_at);
    let timer: number;
    function checkExpiry() {
      const remaining = expiresAt - Date.now();
      if (remaining <= 0) {
        setQuote(undefined);
        setMessage('资料已超过有效期，报价待核实。');
        return;
      }
      timer = window.setTimeout(checkExpiry, Math.min(remaining, 2_147_483_647));
    }
    checkExpiry();
    return () => window.clearTimeout(timer);
  }, [quote]);

  const refresh = useCallback(async (background = false) => {
    if (read.current && !read.current.signal.aborted) return;
    if (!navigator.onLine) {
      setQuote(undefined);
      setMessage(offlineMessage);
      return;
    }
    const controller = new AbortController();
    read.current = controller;
    if (!background) {
      setPending(true);
      setQuote(undefined);
      setMessage('');
    }
    const timeout = window.setTimeout(() => {
      controller.abort();
      if (read.current === controller) {
        read.current = null;
        setQuote(undefined);
        setPending(false);
        setMessage(offlineMessage);
      }
    }, 5_000);
    try {
      const args = {
        expected_backend_instance_id: instanceId,
        goal_id: goalId,
        goal_revision: goalRevision,
        delivery_id: deliveryId,
        sku,
      };
      const response = resource
        ? await client.interactiveResource({ ...args, resource }, controller.signal)
        : await client.presalesQuote(args, controller.signal);
      const next = 'quote' in response ? response.quote : response;
      if (controller.signal.aborted) return;
      if (resource && (!('resource' in response) ||
          response.resource.source !== resource.source || response.resource.package_id !== resource.package_id ||
          response.resource.revision !== resource.revision || response.resource.sha256 !== resource.sha256 ||
          response.page_sha256 !== resource.page_sha256)) {
        setQuote(undefined);
        setMessage('交互资源修订已变化，报价待核实。');
      } else if (response.instance_id !== instanceId || next.goal_id !== goalId || next.goal_revision !== goalRevision ||
          next.delivery_id !== deliveryId || next.sku !== sku || String(next.revision) !== sourceRevision) {
        setQuote(undefined);
        setMessage('报价所属的目标或修订已变化，待核实。');
      } else if (!(Date.parse(next.expires_at) > Date.now())) {
        setQuote(undefined);
        setMessage('资料已超过有效期，报价待核实。');
      } else {
        setTitle('title' in response ? response.title : '');
        setQuote(next);
        setMessage('');
      }
    } catch (err) {
      if (!controller.signal.aborted) {
        setQuote(undefined);
        setMessage(err instanceof WebAPIError ? err.message : offlineMessage);
      }
    } finally {
      window.clearTimeout(timeout);
      if (read.current === controller) {
        read.current = null;
        if (!controller.signal.aborted) setPending(false);
      }
    }
  }, [client, instanceId, goalId, goalRevision, deliveryId, sourceRevision, resource, sku]);

  useEffect(() => {
    if (!resource || !quote) return;
    const timer = window.setTimeout(() => void refresh(true), 5_000);
    return () => window.clearTimeout(timer);
  }, [resource, quote, refresh]);

  return (
    <div className="pw-evidence">
      {resource
        ? <div>交互资源 {resource.source}/{resource.package_id} · 修订 {resource.revision} · 只读</div>
        : <div>旧版交付凭据 · 使用静态报价核对</div>}
      <label>
        核对商品
        <select value={sku} disabled={pending} onChange={(event) => {
          read.current?.abort();
          read.current = null;
          setSKU(event.target.value);
          setQuote(undefined);
          setMessage('');
        }}>
          {items.map((item) => <option value={item.sku} key={item.sku}>{item.name}（{item.sku}）</option>)}
        </select>
      </label>{' '}
      <button type="button" className="btn btn-sm" disabled={pending} onClick={() => void refresh()}>
        {pending ? '核对中…' : '刷新报价'}
      </button>
      <div role="status">
        {message || (quote && (resource ? <ResourceResult title={title} quote={quote} /> : (
          <>
            <div>上次核对 {quote.sku} · {quote.price}</div>
            <div>店铺 {quote.store} · 团队 {quote.team} · 资料修订 {quote.revision}</div>
            <div>来源 {quote.source}</div>
            <div>采集时间 <time dateTime={quote.collected_at}>{new Date(quote.collected_at).toLocaleString()}</time></div>
            <div>有效期至 <time dateTime={quote.expires_at}>{new Date(quote.expires_at).toLocaleString()}</time></div>
            <div>核对时间 <time dateTime={quote.checked_at}>{new Date(quote.checked_at).toLocaleString()}</time></div>
          </>
        )))}
      </div>
    </div>
  );
}

function ResourceResult({ title, quote }: { title: string; quote: QuoteEvidence }) {
  const body = document.createElement('main');
  const heading = document.createElement('strong');
  heading.textContent = title;
  body.append(heading);
  for (const text of [
    `商品 ${quote.sku} · ${quote.price}`,
    `店铺 ${quote.store} · 团队 ${quote.team}${quote.brand ? ` · 品牌 ${quote.brand}` : ''} · 资料修订 ${quote.revision}`,
    `来源 ${quote.source}`,
    `采集时间 ${new Date(quote.collected_at).toLocaleString()}`,
    `有效期至 ${new Date(quote.expires_at).toLocaleString()}`,
    `核对时间 ${new Date(quote.checked_at).toLocaleString()}`,
  ]) {
    const line = document.createElement('div');
    line.textContent = text;
    body.append(line);
  }
  return <iframe title="只读报价凭据" sandbox="" referrerPolicy="no-referrer"
    className="pw-interactive-result"
    srcDoc={`<!doctype html><html lang="zh"><meta charset="UTF-8"><meta http-equiv="Content-Security-Policy" content="default-src 'none'; base-uri 'none'; form-action 'none'">${body.outerHTML}</html>`}
  />;
}
