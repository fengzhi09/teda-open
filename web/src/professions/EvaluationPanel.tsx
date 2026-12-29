import { useId, useState } from 'react';
import {
  customCases, sameVersion, versionRef,
  type Evaluation, type Operation, type Outcome, type ProfessionVersion, type Suite,
} from './protocol';

const suites: Record<Suite, string> = { presales: '售前接待', 'delivery-review': '交付复核', custom: '自定义' };
const runLabels = { running: '评测中', completed: '已完成', cancelled: '已停止', interrupted: '已中断' };
const changes = { pending: '待判定', improved: '改善', regressed: '退化', unchanged: '持平', inconclusive: '缺证' };

interface Props {
  version: ProfessionVersion;
  model?: string;
  reports: Evaluation[];
  showReports: boolean;
  disabled: boolean;
  onApply: (op: Operation) => void;
  onReport: () => void;
}

export function EvaluationPanel({ version, model, reports, showReports, disabled, onApply, onReport }: Props) {
  const recommended = version.package_id === 'presales' || version.package_id === 'delivery-review'
    ? version.package_id : 'custom';
  const [suite, setSuite] = useState<Suite>(recommended);
  const [json, setJson] = useState('');
  const [error, setError] = useState('');
  const [runId, setRunId] = useState('');
  const id = useId();
  const running = reports.find(r => r.status === 'running');
  const report = reports.find(r => r.run_id === runId) ?? reports.find(r => sameVersion(r.version, version)) ?? reports[0];
  if (showReports) return <>
    <p>本目标最近的评测，最多显示 12 份。结果只对应各自版本。</p>
    {report ? <>
      <label htmlFor={id}>查看记录</label>
      <select className="select-input" id={id} value={report.run_id} onChange={e => setRunId(e.currentTarget.value)}>
        {reports.map(r => <option key={r.run_id} value={r.run_id}>{r.version.name} v{r.version.version} · {suites[r.suite]} · {runLabels[r.status]} · {new Date(r.started_at).toLocaleString('zh-CN')}</option>)}
      </select>
      <Report key={report.run_id} run={report} disabled={disabled} onApply={onApply} />
    </> : <p>暂无评测记录。选「独立评测」对比同一模型有无职业包的表现。</p>}
  </>;

  function start() {
    try {
      const cases = suite === 'custom' ? customCases(json) : undefined;
      setRunId('');
      setError('');
      onApply({ ...versionRef(version), action: 'evaluate', suite, cases });
    } catch (err) {
      setError(err instanceof Error ? err.message : '请核对题集。');
    }
  }

  return <>
    <p>每题用同一模型分别回答两次，比较无职业包和使用 v{version.version} 的结果。独立判据核对答案，不改启用状态。</p>
    <fieldset className="prof-row">
      <legend>评测题集</legend>
      {(Object.keys(suites) as Suite[]).map(s => <label key={s}>
        <input type="radio" name={id} checked={s === suite} onChange={() => { setSuite(s); setError(''); }} />
        {suites[s]}
      </label>)}
    </fieldset>
    {suite === 'custom' ? <>
      <label htmlFor={id}>自定义题集（JSON 数组，1 至 8 题）</label>
      <textarea id={id} className="text-area" value={json} rows={4} spellCheck={false}
        placeholder={'[{"id":"1","input":"2 + 3 等于几？只写数字","expected":"5"}]'}
        onChange={e => { setJson(e.target.value); setError(''); }} />
      <details><summary>？ 题集格式和判分</summary>
        <p>每题含唯一编号 id、题面 input 和答案 expected，均为文本，上限依次是 96、4096、512 字节。
          只给模型题面，答案去除首尾空白后精确比对。请使用合成题，避免个人信息与密钥。</p>
      </details>
      {error && <p role="alert" className="prof-error">{error}</p>}
    </> : <p>内置 4 题，共 8 次调用。按结构化答案判定。</p>}
    <div className="prof-action">
      <strong>{model ? '独立本机模型 · ' + model : '请先配置独立本机模型'}</strong>
      <p>只使用本机模型，费用未知。不调用工具，不带对话历史。最多 5 分钟，题面、答案及结果保存在本机。</p>
      {running ? <button type="button" className="btn btn-soft" onClick={() => { setRunId(running.run_id); onReport(); }}>
        查看进行中的评测</button> :
        <button type="button" className="btn btn-primary" disabled={disabled || !model} onClick={start}>
          确认启动配对评测
        </button>}
    </div>
  </>;
}

function Report({ run, disabled, onApply }: { run: Evaluation; disabled: boolean; onApply: Props['onApply'] }) {
  const running = run.status === 'running';
  const pairs = run.cases.filter(c => c.baseline && c.candidate && c.baseline.status !== 'error' && c.candidate.status !== 'error');
  const stats = [
    ['无包答对', pairs.filter(c => c.baseline?.status === 'pass').length],
    ['有包答对', pairs.filter(c => c.candidate?.status === 'pass').length],
    ['改善', pairs.filter(c => c.change === 'improved').length],
    ['退化', pairs.filter(c => c.change === 'regressed').length],
  ];
  const outcomes = run.cases.flatMap(c => [c.baseline, c.candidate]).filter(Boolean);
  const tokens = outcomes.filter(o => o?.total_tokens !== undefined);
  return <>
    <div className="prof-action">
      <strong>{run.version.name} v{run.version.version} · {suites[run.suite]}</strong>
      <div role="status">{runLabels[run.status]} · {run.completed_calls} / {run.total_calls} 次 · {run.model}</div>
      {running && <>
        <progress aria-label="已完成的模型调用" max={run.total_calls} value={run.completed_calls} />
        <button className="btn btn-soft btn-sm" type="button" disabled={disabled}
          onClick={() => onApply({ action: 'cancel', run_id: run.run_id })}>停止评测</button>
      </>}
      {run.reason && <p>{run.reason}</p>}
      <div className="prof-stats">
        {stats.map(([label, n]) => <div key={label}><small>{label}</small><strong>{n}</strong></div>)}
      </div>
      <small>有效配对 {pairs.length} / {run.cases.length} 题，{running ? '待判定或缺证' : '缺证'} {run.cases.length - pairs.length} 题不计胜负。</small>
      <small>{(run.elapsed_ms / 1000).toFixed(1)} 秒 · {tokens.length ?
        `${tokens.reduce((n, o) => n + (o?.total_tokens ?? 0), 0)} 词元${tokens.length === outcomes.length ? '' : '（部分用量）'}`
        : '用量未知'} · 费用未知</small>
    </div>
    <details><summary>核对版本和题集摘要</summary>
      <p>记录 {run.run_id}</p><p>职业包 SHA-256 {run.version.sha256}</p><p>题集 SHA-256 {run.sample_sha256}</p>
    </details>
    {run.cases.map(c => <details key={c.id} className="prof-case">
      <summary><strong>{c.id}</strong> · {c.change === 'pending' && !running ? '缺证' : changes[c.change]}</summary>
      <p>题面</p><pre>{c.input}</pre>
      <p>预期</p><pre>{c.expected}</pre>
      <Answer name="无职业包" outcome={c.baseline} />
      <Answer name="使用职业包" outcome={c.candidate} />
    </details>)}
  </>;
}

function Answer({ name, outcome }: { name: string; outcome?: Outcome }) {
  return <>
    <p>{name} · {outcome ? ({ pass: '通过', fail: '未通过', error: '缺证' })[outcome.status] : '未收到回执'}
      {outcome?.total_tokens != null && ` · ${outcome.total_tokens} 词元`}</p>
    {outcome?.reason && <p>{outcome.reason}</p>}
    {outcome?.answer && <pre>{outcome.answer}</pre>}
  </>;
}
