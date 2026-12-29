import { useEffect, useRef, useState } from 'react';
import type { ChatAgent } from '../api/types';

export function AgentAvailability({ agents, onCheck, saving }: {
  agents: ChatAgent[];
  onCheck: (signal: AbortSignal) => Promise<void>;
  saving: boolean;
}) {
  const [status, setStatus] = useState<'idle' | 'checking' | 'offline' | 'error'>('idle');
  const [checkedAt, setCheckedAt] = useState('');
  const names = agents.map(agent => agent.label).join(' 或 ');
  const request = useRef<AbortController | null>(null);
  useEffect(() => () => request.current?.abort(), []);

  const check = async () => {
    const controller = new AbortController();
    request.current = controller;
    setStatus('checking');
    try {
      await onCheck(AbortSignal.any([controller.signal, AbortSignal.timeout(15_000)]));
      if (controller.signal.aborted) return;
      setCheckedAt(new Date().toLocaleTimeString('zh-CN'));
      setStatus('offline');
    } catch {
      if (!controller.signal.aborted) setStatus('error');
    }
  };

  return (
    <div className="ag-availability">
      <span role="status">
        {status === 'error' ? '检查失败，请确认后台连接后重试。'
          : status === 'offline' ? '仍未检测到可用的智能体。'
            : '还不能发送，暂无可用的智能体。'}
      </span>
      {checkedAt && <span>上次检查 {checkedAt}</span>}
      <span>请在本机配置{names ? ` ${names}` : '智能体'}。</span>
      <button type="button" className="ag-btn" disabled={saving || status === 'checking'} onClick={check}>
        {status === 'checking' ? '正在检查…' : '重新检查'}
      </button>
      {agents.length > 0 && (
        <details>
          <summary>查看原因</summary>
          {agents.map(agent => (
            <p key={agent.ref}><strong>{agent.label}</strong> <span>{agent.unavailable_reason || '后台未提供原因。'}</span></p>
          ))}
        </details>
      )}
    </div>
  );
}
