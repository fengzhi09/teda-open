import { useEffect, useState } from 'react';
import { Alert, Button, Modal, Spin } from 'antd';

type EvaluationInfo = {
  enabled: boolean;
  model: string;
  samples: number;
  timeout_seconds: number;
  per_call_timeout_ms: number;
  pricing_available: boolean;
};

type Cost = {
  known: boolean;
  currency?: string;
  micros?: number;
  nanoMicros?: number;
  reason?: string;
};

type Outcome = {
  status: 'pass' | 'fail' | 'error';
  reason?: string;
  elapsed_ms: number;
  prompt_tokens?: number;
  completion_tokens?: number;
  total_tokens?: number;
  cost: Cost;
};

type Comparison = {
  id: string;
  change: 'improved' | 'regressed' | 'unchanged' | 'inconclusive';
  baseline: Outcome;
  candidate: Outcome;
};

type Report = {
  run_id: string;
  role: string;
  model: string;
  sample_sha256: string;
  baseline_sha256: string;
  candidate_sha256: string;
  elapsed_ms: number;
  cases: Comparison[];
};

type Draft = { role: string; baseline: string; text: string };
type State =
  | { phase: 'running'; draft: Draft }
  | { phase: 'ready'; draft: Draft; report: Report }
  | { phase: 'error'; draft: Draft; message: string };

type Props = {
  token: string;
  draft: Draft | null;
  disabled: boolean;
  request: <T>(token: string, path: string, init?: RequestInit) => Promise<T>;
};

const outcomeLabels = { pass: '通过', fail: '未通过', error: '运行失败' };
const changeLabels = { improved: '改善', regressed: '回退', unchanged: '无变化', inconclusive: '无法比较' };
const reasonLabels: Record<string, string> = {
  timeout: '达到单次调用时限',
  run_timeout: '达到本次评测总时限',
  reply_limit: '回复超出长度上限',
  model_error: '模型调用失败',
  model_mismatch: '模型与启动配置不符',
  incomplete: '模型回复未完成',
  output_mismatch: '回复与期望不一致',
};

function formatCost(cost: Cost) {
  if (!cost.known) return `费用未知${cost.reason ? `（${cost.reason}）` : ''}`;
  const micros = cost.micros ?? 0;
  const nano = String(cost.nanoMicros ?? 0).padStart(6, '0');
  const fraction = (String(micros % 1_000_000).padStart(6, '0') + nano).replace(/0+$/, '');
  const amount = Math.floor(micros / 1_000_000);
  return `参考费用 ${cost.currency} ${amount}${fraction ? `.${fraction}` : ''}`;
}

function OutcomeCell({ outcome }: { outcome: Outcome }) {
  const reason = outcome.reason ? reasonLabels[outcome.reason] : '';
  return (
    <td>
      <strong>{outcomeLabels[outcome.status]}</strong>
      {reason && <div>{reason}</div>}
      <div>{outcome.elapsed_ms} ms</div>
      <div>Token 输入 {outcome.prompt_tokens ?? '未知'} · 输出 {outcome.completion_tokens ?? '未知'}</div>
      {outcome.total_tokens !== undefined && <div>回执合计 {outcome.total_tokens} Token</div>}
      <div>{formatCost(outcome.cost)}</div>
    </td>
  );
}

function ReportTable({ report }: { report: Report }) {
  const improved = report.cases.filter((row) => row.change === 'improved').length;
  const regressed = report.cases.filter((row) => row.change === 'regressed').length;
  const inconclusive = report.cases.filter((row) => row.change === 'inconclusive').length;
  return (
    <>
      <p>
        改善 {improved} · 回退 {regressed} · 无变化 {report.cases.length - improved - regressed - inconclusive}
        {' · '}无法比较 {inconclusive} · 总耗时 {report.elapsed_ms} ms
      </p>
      <dl className="evaluation-identity">
        <dt>评测</dt><dd><code title={report.run_id}>{report.run_id.slice(0, 12)}</code></dd>
        <dt>样本</dt><dd><code title={report.sample_sha256}>{report.sample_sha256.slice(0, 12)}</code></dd>
        <dt>基线</dt><dd><code title={report.baseline_sha256}>{report.baseline_sha256.slice(0, 12)}</code></dd>
        <dt>候选</dt><dd><code title={report.candidate_sha256}>{report.candidate_sha256.slice(0, 12)}</code></dd>
      </dl>
      <div className="evaluation-table" role="region" aria-labelledby="evaluation-caption" tabIndex={0}>
        <table>
          <caption id="evaluation-caption">逐例评测结果</caption>
          <thead><tr>
            <th scope="col">样本</th>
            <th scope="col">基线</th>
            <th scope="col">候选</th>
            <th scope="col">变化</th>
          </tr></thead>
          <tbody>
            {report.cases.map((row) => (
              <tr key={row.id}>
                <th scope="row">{row.id}</th>
                <OutcomeCell outcome={row.baseline} />
                <OutcomeCell outcome={row.candidate} />
                <td className={`eval-change eval-${row.change}`}>{changeLabels[row.change]}</td>
              </tr>
            ))}
          </tbody>
        </table>
      </div>
    </>
  );
}

export function PromptEvaluation({ token, draft, disabled, request }: Props) {
  const [info, setInfo] = useState<EvaluationInfo | null>(null);
  const [open, setOpen] = useState(false);
  const [state, setState] = useState<State | null>(null);

  useEffect(() => {
    let active = true;
    request<EvaluationInfo>(token, '/evaluation').then((result) => {
      if (active) setInfo(result);
    }).catch(() => {
      if (active) setInfo(null);
    });
    return () => { active = false; };
  }, [request, token]);

  if (!info?.enabled) return null;

  const running = state?.phase === 'running';
  const stale = state && (!draft ||
    state.draft.role !== draft.role || state.draft.text !== draft.text || state.draft.baseline !== draft.baseline
  );

  async function run() {
    if (!draft || disabled || state?.phase === 'running') return;
    const pending = { phase: 'running', draft } as const;
    setState(pending);
    try {
      const report = await request<Report>(token, `/${encodeURIComponent(draft.role)}/evaluate`, {
        method: 'POST',
        body: JSON.stringify({ expected: draft.baseline, text: draft.text }),
      });
      if (report.role !== draft.role || report.baseline_sha256 !== draft.baseline || report.model !== info?.model) {
        throw new Error('评测响应与当前角色、基线或模型不一致');
      }
      setState((current) => current === pending ? { phase: 'ready', draft, report } : current);
    } catch (err) {
      const message = err instanceof Error ? err.message : '评测失败，请重试';
      setState((current) => current === pending ? { phase: 'error', draft, message } : current);
    }
  }

  return (
    <>
      <Button onClick={() => setOpen(true)} disabled={(!draft || disabled) && !state}>对照评测</Button>
      <Modal
        open={open}
        title="提示词对照评测"
        width={840}
        onCancel={() => setOpen(false)}
        footer={[
          <Button key="close" onClick={() => setOpen(false)}>关闭</Button>,
          <Button key="run" type="primary" onClick={() => void run()} loading={running} disabled={!draft || disabled}>
            运行对照
          </Button>,
        ]}
      >
        <p>本机模型 <code>{info.model}</code> · {info.samples} 个样本 · 总时限 {info.timeout_seconds} 秒 · 单次上限 {info.per_call_timeout_ms} ms{' · '}{info.pricing_available ? '已配置参考价格' : '参考价格未配置'}</p>
        <p>同一模型分别测试磁盘基线和未保存草稿。基线和候选按样本轮流先发，单次耗时包含等待模型回复。结果按预先设置的期望文本判定。保存仍需在编辑器里确认。</p>
        {!draft && <p>先在编辑器中修改正文，再运行对照。</p>}
        {stale && <Alert type="warning" showIcon message="以下评测对应先前的草稿。当前稿件或基线已变化。" />}
        {running && <p className="evaluation-progress" role="status"><Spin size="small" /> 正在对照评测…</p>}
        {state?.phase === 'error' && <Alert type="error" showIcon message={state.message} />}
        {state?.phase === 'ready' && <ReportTable report={state.report} />}
      </Modal>
    </>
  );
}
