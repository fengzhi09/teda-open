import { useEffect, useRef, useState } from 'react';
import type { TedaWebClient } from '../api/client';
import type { BoardGoal, SuiteBillingBasisOut, SuiteBillingGetOut } from '../api/types';

const billingStatus: Record<string, string> = {
  reserved: '已预留',
  unknown: '待核对',
  succeeded: '已核实成功',
  failed: '已核实失败',
  canceled: '已取消',
  call_adjusted: '更正',
};

const basisLabels: Record<string, string> = {
  feature_granted: '功能授权',
  holding_granted: '套件持有',
  holding_updated: '持有条款更新',
};

function BillingBasis({ basis = [] }: { basis?: SuiteBillingBasisOut[] }) {
  const entries = basis.filter((entry) => Object.hasOwn(basisLabels, entry.kind));
  const hasFeature = entries.some((entry) => entry.kind === 'feature_granted');
  const hasHolding = entries.some((entry) => entry.kind !== 'feature_granted');

  return (
    <section aria-label="功能与持有依据">
      <h4>功能与持有依据</h4>
      {entries.length ? (
        <>
          <p className="field-help">以下金额按记录币种列示，不重复计入本次业务调用。</p>
          <ul>
            {entries.map((entry, index) => (
              <li key={JSON.stringify([entry.kind, entry.at, index])}>
                <div>{basisLabels[entry.kind]} · {entry.feature}</div>
                <div>价目 {entry.price_revision}</div>
                <div>{entry.kind === 'holding_updated' ? '更新事件额' : '记录金额'} · {entry.currency} 最小货币单位 {entry.minor}</div>
                {entry.kind === 'holding_updated' ? (
                  <div className="field-help">金额是本次条款更新的记录，持有定价须另查原依据。</div>
                ) : null}
                <time dateTime={entry.at}>{entry.at}</time>
              </li>
            ))}
          </ul>
          {!hasFeature ? <p className="field-help">无法从原单核对功能授权依据。</p> : null}
          {!hasHolding ? <p className="field-help">无法从原单核对持有依据。</p> : null}
        </>
      ) : (
        <p className="field-help">无法从原单核对功能授权或持有依据。</p>
      )}
    </section>
  );
}

export function GoalSuiteBilling({
  client, goal, instanceId,
}: {
  client: TedaWebClient;
  goal: BoardGoal;
  instanceId: string;
}) {
  const ids = [...new Set((goal.runs ?? []).flatMap((run) => run.invocation_id ? [run.invocation_id] : []))].reverse();
  const [selected, setSelected] = useState('');
  const [receipt, setReceipt] = useState<SuiteBillingGetOut>();
  const [error, setError] = useState('');
  const [loading, setLoading] = useState(false);
  const request = useRef<AbortController | null>(null);
  const invocation = ids.includes(selected) ? selected : ids[0];

  useEffect(() => () => request.current?.abort(), []);
  if (!invocation) return null;

  const read = async () => {
    request.current?.abort();
    const controller = new AbortController();
    request.current = controller;
    setReceipt(undefined);
    setError('');
    setLoading(true);
    try {
      const response = await client.call<SuiteBillingGetOut>(
        'ui.suite.billing.get', { goal_id: goal.id, invocation_id: invocation }, controller.signal,
      );
      if (controller.signal.aborted) return;
      if (response.instance_id !== instanceId || response.goal_id !== goal.id || response.invocation_id !== invocation) {
        setError('账单回执与当前目标或调用不一致。');
        return;
      }
      setReceipt(response);
    } catch (err: unknown) {
      if (!controller.signal.aborted) {
        setError(err instanceof Error ? err.message : '读取套件账单失败。');
      }
    } finally {
      if (!controller.signal.aborted) setLoading(false);
    }
  };

  return (
    <section className="inspector-section task-run-evidence" aria-label="套件调用账单">
      <h3 className="prop-label">套件调用账单</h3>
      <label>
        业务调用
        <select
          className="select-input"
          value={invocation}
          onChange={(event) => {
            request.current?.abort();
            setSelected(event.target.value);
            setError('');
            setLoading(false);
            setReceipt(undefined);
          }}
        >
          {ids.map((id) => <option key={id} value={id}>{id}</option>)}
        </select>
      </label>
      <button type="button" className="btn btn-sm" disabled={loading} onClick={() => void read()}>
        核对原单
      </button>
      {error ? <div role="status" className="status-banner warn">{error}</div> : null}
      {receipt?.invocation_id === invocation ? (
        <div className="task-run-evidence">
          <div>本机预览 · {billingStatus[receipt.status] || receipt.status} · 更正修订 {receipt.revision}</div>
          <div>原收据 <code>{receipt.receipt_id}</code></div>
          <div>{receipt.publisher_id}/{receipt.suite_id}@{receipt.suite_revision} · {receipt.entry}</div>
          <div>
            价目 {receipt.price_revision} · {receipt.currency} 最小货币单位
            {' · '}原单 {receipt.original_minor} · 更正后 {receipt.net_minor}
          </div>
          <h4>业务调用与更正记录</h4>
          <ul>
            {receipt.lines.map((line) => (
              <li key={JSON.stringify([line.at, line.kind, line.reference])}>
                {billingStatus[line.kind] || line.kind} · {line.minor}
                {' · '}<code>{line.reference}</code> · <time dateTime={line.at}>{line.at}</time>
                {line.evidence ? <div>依据 <code>{line.evidence}</code></div> : null}
                {line.reason ? <div>{line.reason}</div> : null}
              </li>
            ))}
          </ul>
          <BillingBasis basis={receipt.basis} />
        </div>
      ) : null}
    </section>
  );
}
