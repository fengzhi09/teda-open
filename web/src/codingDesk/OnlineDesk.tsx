import { useCallback, useEffect, useRef, useState, type ReactNode } from 'react';
import { CodingDesk } from './CodingDesk';
import { readWork, type Decision, type Scope, type Work } from './protocol';

export function OnlineDesk({ client, instance, workspace, goalId, project, writable, tools }: Scope & {
  project: string; writable: boolean; tools?: ReactNode;
}) {
  const [work, setWork] = useState<Work>();
  const [error, setError] = useState('');
  const request = useRef<AbortController | null>(null);
  const load = useCallback(async (decision?: Decision) => {
    if (request.current) return;
    const controller = new AbortController();
    request.current = controller;
    setWork(undefined);
    setError('');
    try {
      const result = await readWork({ client, instance, workspace, goalId }, controller.signal, decision);
      if (!controller.signal.aborted) setWork(result);
    } catch (err) {
      if (!controller.signal.aborted) {
        const reason = err instanceof Error ? err.message : '读取工作台失败。';
        setError(reason + (decision ? ' 操作结果尚未核实，请先刷新状态。不会自动重试。' : ''));
      }
    } finally {
      if (request.current === controller) request.current = null;
    }
  }, [client, instance, workspace, goalId]);

  useEffect(() => {
    void load();
    return () => { request.current?.abort(); request.current = null; };
  }, [load]);

  const refresh = <button type="button" onClick={() => void load()}>刷新状态</button>;
  if (!work) return <div className="pr-desk">
    <div className="pr-panel">
      <h3>{project} · 编程工作台</h3>
      {error ? <><p role="alert">{error}</p><div className="pr-row">{refresh}{tools}</div></>
        : <p role="status">正在核对当前交付和托管状态…</p>}
    </div>
  </div>;
  return <CodingDesk work={work} project={project} onDecide={writable ? load : undefined}
    tools={<>{refresh}{tools}</>} />;
}
