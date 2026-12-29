import type { MCPDecision, ProfessionMCP } from './protocol';

const state = {
  auto: '本目标已自动允许',
  paused: '本目标已停用',
  confirm: '当前目标可启用',
  unavailable: '已登记 · 暂不可用',
};

const outcome = {
  used: '调用成功',
  failed: '调用失败',
  revoked: '授权已变更，结果已丢弃',
  denied: '已拒绝',
};

interface AccessProps {
  items: ProfessionMCP[];
  canWrite: boolean;
  busy: boolean;
  stale: boolean;
  onRead: () => void;
  onDecide: (op: MCPDecision) => void;
}

export function MCPAccess({ items, canWrite, busy, stale, onRead, onDecide }: AccessProps) {
  const allowed = items.filter(item => item.status === 'auto').length;
  return <section className="prof-mcp" aria-label="本目标 MCP 授权与回执">
    <div className="prof-row">
      <strong>MCP 按需使用</strong>
      <span>{stale ? '待重新核对' : `已允许 ${allowed} / ${items.length}`}</span>
      <button type="button" className="btn btn-soft btn-sm" disabled={busy} onClick={onRead}>刷新授权与回执</button>
    </div>
    <p>仅此目标的本机独立 L3 模型可用。下一轮起按需只读，撤销后立即拦截。</p>
    <div className="prof-mcp-services">
      {items.map(item => {
        const { binding, status, last } = item;
        const revoke = status === 'auto';
        const action = revoke ? '撤销本目标授权' : status === 'paused' ? '恢复本目标按需只读' : '允许本目标按需只读';
        return <article key={item.id} className="prof-action">
          <div className="prof-row">
            <strong>{item.name}</strong>
            <span className={!stale && revoke ? 'prof-allowed' : ''}>{stale ? '待重新核对' : state[status]}</span>
          </div>
          <small>{item.role_name || item.profession} · {item.suite_id}</small>
          {!stale && <p>{item.reason}</p>}
          {binding && status !== 'unavailable' && !stale && <>
            <p>只读工具　<code>{item.tools.join('、')}</code></p>
            <button type="button" className={revoke ? 'btn btn-soft' : 'btn btn-primary'}
              disabled={!canWrite} aria-label={`${action} · ${item.name} · ${item.role_name || item.profession}`}
              onClick={() => onDecide({ action: revoke ? 'revoke_mcp' : 'allow_mcp', mcp_id: item.id, mcp_binding: binding })}>
              {action}
            </button>
          </>}
          {last ? <details>
            <summary>最近回执 · {outcome[last.status]} · <time dateTime={last.at}>{new Date(last.at).toLocaleString('zh-CN')}</time></summary>
            <p><code>{last.tool}</code>　{last.reason}</p>
          </details> : <small>本目标暂无调用回执</small>}
        </article>;
      })}
    </div>
  </section>;
}
