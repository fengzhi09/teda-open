import { useId, useState, type ReactNode } from 'react';
import { CodingDesk } from './CodingDesk';
import type { Decision, Pull } from './protocol';

const title = '给库存服务补上低库存提醒';
const threshold = 5;
const before = "module.exports = () => 'ok';";
const after = "module.exports = n => n < " + threshold + " ? 'low' : 'ok';";
const author = '林舟';
const reviewer = '周青';
const merger = '程云';
const initial: Pull = {
  status: 'ready', number: 0, title, actor: author, role: 'author', author, reviewer: '', comment: '',
  base_branch: 'main', head_branch: 'fix/low-stock', repository: 'demo/stock', url: '',
  base_sha: '示例基线', head_sha: '示例 v1', merge_sha: '', actions: ['create'],
};

function Preview() {
  const field = useId();
  const [amount, setAmount] = useState('4');
  const n = Number(amount);
  return <div className="pr-preview">
    <label htmlFor={field}>试填库存</label>
    <input type="number" inputMode="numeric" id={field} value={amount} min={0} step={1}
      onChange={event => setAmount(event.target.value)} />
    <output htmlFor={field}>{amount && Number.isSafeInteger(n) && n >= 0 ? (n < threshold ? 'low' : 'ok') : '请输入非负整数'}</output>
  </div>;
}

export function SimulationDesk({ tools }: { tools?: ReactNode }) {
  const [pull, setPull] = useState(initial);
  const changed = pull.head_sha !== initial.head_sha;
  const code = changed ? '// 4 → low, 5 → ok\n' + after : after;
  function submit({ action, binding, comment = '' }: Decision) {
    if (binding !== pull.head_sha || !pull.actions?.includes(action)) return;
    switch (action) {
      case 'create':
        setPull({ ...pull, status: 'open', number: 1, actor: reviewer, role: 'reviewer', actions: ['approve', 'request_changes'] });
        break;
      case 'request_changes':
        setPull({ ...pull, status: 'changes_requested', reviewer, comment, role: 'author', actor: author, actions: [] });
        break;
      case 'approve':
        setPull({ ...pull, status: 'approved', reviewer, comment, actor: merger, role: 'merger', actions: ['merge'] });
        break;
      case 'merge':
        setPull({ ...pull, status: 'merged', merge_sha: '示例合并记录 · ' + pull.head_sha, actions: [] });
    }
  }
  return <CodingDesk demo project="库存服务示例 · 不连接仓库，退出后重置" onDecide={submit}
    work={{ title, objective: '库存小于 5 时返回 low，其余返回 ok。', acceptance: ['4 → low', '5 → ok'],
      binding: pull.head_sha, forge: pull, files: [{ path: 'stock.js', kind: 'modify', before: before + '\n', after: code + '\n' }],
      diff: ['--- a/stock.js', '+++ b/stock.js', changed ? '@@ -1 +1,2 @@' : '@@ -1 +1 @@', '-' + before,
        ...code.split('\n').map(line => '+' + line)].join('\n') }}
    tools={<>{pull !== initial && <button type="button" onClick={() => setPull(initial)}>重置示例</button>}{tools}</>}
    controls={<>
      {pull.status === 'approved' && <button type="button" onClick={() =>
        setPull({ ...pull, status: 'stale', base_sha: '新示例基线', role: 'author', actor: author, actions: [] })}>体验分支冲突</button>}
      {(pull.status === 'changes_requested' || pull.status === 'stale') && <button type="button" className="pr-primary"
        onClick={() => setPull({ ...pull, status: 'open', actor: reviewer, role: 'reviewer', head_sha: changed ? pull.head_sha + '′' : '示例 v2',
          actions: ['approve', 'request_changes'] })}>
        {pull.status === 'stale' ? '同步分支并重新送审' : changed ? '再次送审' : '补充边界示例并送审'}
      </button>}
    </>}
    product={pull.status === 'merged' ? <Preview /> : <p>仅在本页切换示例角色。合并后可试填库存并下载示例文件。</p>} />;
}
