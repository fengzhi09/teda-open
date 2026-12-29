import { useState, type ReactNode } from 'react';
import { BranchesOutlined, CheckCircleOutlined, FileTextOutlined, PullRequestOutlined } from '@ant-design/icons';
import { actions, DecisionDialog } from './DecisionDialog';
import type { Action, Decision, Work } from './protocol';
import './coding.css';

const stages = {
  ready: ['待创建', '请核对交付和差异，再由作者创建合并请求。'],
  open: ['待审核', '请独立审核员查看差异并给出意见。通过后才能合并。'],
  changes_requested: ['待修改', '请按意见修改后重新送审，或由审核员复核。'],
  approved: ['已通过', '等待有合并权限的账号确认目标分支。'],
  merged: ['已合并', '合并已完成，目标签收仍由你决定。'],
  closed: ['已关闭', '本次请求已关闭。请在托管端核对处理结果。'],
  stale: ['版本冲突', '分支或交付已变化。请同步后重新验收、审核。'],
};
const roles: Record<string, string> = { author: '作者', reviewer: '审核员', merger: '合并者' };
const kinds = { add: '新增', delete: '删除', modify: '修改' };

function localPR(raw: string) {
  try {
    const url = new URL(raw);
    if (['http:', 'https:'].includes(url.protocol) && ['localhost', '127.0.0.1', '[::1]'].includes(url.hostname)
        && !url.username && !url.password && !url.search && !url.hash) return url.href;
  } catch { return; }
}

function Changes({ files = [], diff }: Pick<Work, 'files' | 'diff'>) {
  const [index, select] = useState(0);
  const [view, setView] = useState<'diff' | 'before' | 'after'>('diff');
  const file = files[index];
  return <section className="pr-panel pr-changes">
    <div className="pr-row"><h3><FileTextOutlined aria-hidden="true" /> 代码变更</h3>
      <span className="pr-meta">{files.length} 个文件</span></div>
    {!file && !diff && <p>暂无已核验的变更。执行编程任务并通过独立验收后，在这里查看交付。</p>}
    {file && <div className="pr-files" role="group" aria-label="变更文件">
      {files.map((item, i) => <button key={item.path} type="button" aria-pressed={i === index && view !== 'diff'}
        onClick={() => { select(i); setView(item.kind === 'delete' ? 'before' : 'after'); }}>
        <small>{kinds[item.kind]}</small> {item.path}
      </button>)}
    </div>}
    {file && <div className="pr-row pr-views" role="group" aria-label="代码版本">
      {diff && <button type="button" aria-pressed={view === 'diff'} onClick={() => setView('diff')}>全部差异</button>}
      {file.kind !== 'add' && <button type="button" aria-pressed={view === 'before'} onClick={() => setView('before')}>变更前</button>}
      {file.kind !== 'delete' && <button type="button" aria-pressed={view === 'after'} onClick={() => setView('after')}>变更后</button>}
    </div>}
    {view === 'diff' && diff ? <pre aria-label="代码差异" tabIndex={0}>{diff.split('\n').map((line, i) =>
      <span key={i} className={line.startsWith('+') ? 'pr-add' : line.startsWith('-') ? 'pr-del' :
        line.startsWith('@@') ? 'pr-hunk' : undefined}>{line}{'\n'}</span>)}</pre>
      : file && <pre aria-label={file.path} tabIndex={0}>{file[view === 'diff' ? 'after' : view] || '（空文件）'}</pre>}
  </section>;
}

function download(path: string, content: string) {
  const object = URL.createObjectURL(new Blob([content], { type: 'application/octet-stream' }));
  const a = document.createElement('a');
  a.download = path.split('/').pop() || 'delivery.txt';
  a.href = object;
  a.click();
  setTimeout(() => URL.revokeObjectURL(object), 30000);
}

function Delivery({ work, demo, children }: { work: Work; demo: boolean; children?: ReactNode }) {
  const { delivery, files, forge } = work;
  const merged = forge?.status === 'merged';
  return <section className="pr-panel">
    <h3><CheckCircleOutlined aria-hidden="true" /> {merged ? '合并与交付' : '验收与交付'}</h3>
    {merged && <p>目标分支 <code>{forge.base_branch}</code> · 合并提交 <code>{forge.merge_sha || '尚无回执'}</code></p>}
    {delivery && <>
      <p>交付 v{delivery.version} · {delivery.verdict === 'verified' ? '独立验收通过' : delivery.verdict}</p>
      <details><summary>查看验收依据</summary>
        <p>{delivery.summary}</p>
        <p>任务 {delivery.task_id} · 运行 {delivery.run_id}</p>
        <p>候选 {delivery.candidate_id}</p><p>补丁 {delivery.patch_digest}</p>
        <p>报告 {delivery.report_digest}</p><p>验收器 {delivery.verifier_digest}</p>
      </details>
    </>}
    {!delivery && !demo && <p>暂无本目标的已核验交付。</p>}
    {children}
    {merged && (demo || delivery) && files?.filter(f => f.kind !== 'delete').map(file =>
      <button key={file.path} type="button" onClick={() => download(file.path, file.after)}>下载 {file.path}</button>)}
  </section>;
}

interface Props {
  work: Work;
  project: string;
  demo?: boolean;
  tools?: ReactNode;
  controls?: ReactNode;
  product?: ReactNode;
  onDecide?: (decision: Decision) => void;
}

export function CodingDesk({ work, project, demo = false, tools, controls, product, onDecide }: Props) {
  const { title, objective, acceptance, constraints, forge, binding } = work;
  const [choice, choose] = useState<Action>();
  const link = !demo && forge?.url && localPR(forge.url);
  return <div className="pr-desk">
    <header className="pr-heading">
      <div className="pr-row">
        <span className={demo ? 'pr-sample' : 'pr-mode'}>{demo ? '编程工作台模板 · 仅本页生效' : '编程 BSP · 当前工程'}</span>
        <span className="pr-meta">{project}</span>
        <div className="pr-row pr-tools">{tools}</div>
      </div>
      <h2>{title}</h2>
      {objective && title !== objective && <p>{objective}</p>}
      {(acceptance?.length || constraints?.length) ? <details>
        <summary>需求与验收标准</summary>
        {acceptance?.map((s, i) => <p key={i}>验收 · {s}</p>)}
        {constraints?.map((s, i) => <p key={i}>约束 · {s}</p>)}
      </details> : null}
    </header>
    <div className="pr-grid">
      <section className="pr-panel pr-flow">
        <div className="pr-row">
          <h3><PullRequestOutlined aria-hidden="true" /> 合并请求 {forge && forge.number > 0 && '#' + forge.number}</h3>
          {forge && <strong role="status" className={'pr-status pr-' + forge.status}>{stages[forge.status][0]}</strong>}
        </div>
        {work.reason && <p className="pr-warning">{work.reason}</p>}
        {forge && <>
          <div><b>{forge.repository}</b> {link && <a href={link} target="_blank" rel="noreferrer">查看本机 PR ↗</a>}
            <p><BranchesOutlined aria-hidden="true" /> <code>{forge.head_branch} → {forge.base_branch}</code></p></div>
          {forge.reviewer && <div className="pr-feedback">
            <strong>{forge.reviewer} · {forge.status === 'open' || forge.status === 'stale' ? '上次意见' : '审核意见'}{forge.review_id ? ' #' + forge.review_id : ''}</strong><p>{forge.comment || '未附意见'}</p>
          </div>}
          <div><p className="pr-meta">{demo ? '示例身份' : '当前身份'} · {forge.actor}（{roles[forge.role] || '只读'}）</p>
            <p>{stages[forge.status][1]}</p></div>
          {binding && onDecide && <>
            <div className="pr-row">{forge.actions?.map(action =>
              <button type="button" key={action} className={action === 'request_changes' ? '' : 'pr-primary'}
                aria-haspopup="dialog" onClick={() => choose(action)}>{actions[action]}</button>)}</div>
            <DecisionDialog action={choice} binding={binding} pull={forge} demo={demo}
              onClose={() => choose(undefined)} onDecide={d => { choose(undefined); onDecide(d); }} />
          </>}
          {controls}
          <details>
            <summary>分支与版本</summary>
            {forge.title && <p>{forge.title}</p>}
            {forge.author && <p>作者 · {forge.author}</p>}
            <p>源分支 · {forge.head_sha || '等待创建'}</p>
            <p>目标分支 · {forge.base_sha || '等待核验'}</p>
          </details>
        </>}
      </section>
      <Changes key={binding} files={work.files} diff={work.diff} />
      <Delivery work={work} demo={demo}>{product}</Delivery>
    </div>
  </div>;
}
