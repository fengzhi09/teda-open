import { useState } from 'react';
import { createPortal } from 'react-dom';
import { nextCommandId, type TedaWebClient } from '../api/client';
import type { CapabilitiesOut } from '../api/types';
import { NativeDialog } from '../components/NativeDialog';
import { CustomerDesk } from './CustomerDesk';
import type { DraftResult, Generate } from './channel';
import { replay } from './examples';

interface Props {
  client: TedaWebClient;
  caps?: CapabilitiesOut | null;
  instance: string;
  goalId: string;
  title: string;
  className?: string;
}

const simulate = 'ui.presales.simulate';

export function DeskLauncher({ client, caps, instance, goalId, title, className }: Props) {
  const [open, setOpen] = useState(false);
  const [authorized, setAuthorized] = useState(false);
  const workspace = caps?.workspace?.workspace_id;
  const enabled = caps?.instance_id === instance && workspace && caps.functions?.includes(simulate) &&
    !caps.unavailable?.some(entry => entry.func_name === simulate);
  const generate: Generate = async (messages, signal) => {
    if (!authorized || !enabled) throw new Error('本机拟稿未授权。');
    const command = nextCommandId('demo');
    const reply = await client.call<DraftResult & {
      instance_id: string; workspace_id: string; goal_id: string; command_id: string;
    }>(simulate, {
      expected_workspace_id: workspace, expected_backend_instance_id: instance, goal_id: goalId,
      command_id: command, messages, confirmed: true,
    }, signal);
    if (signal.aborted || reply?.instance_id !== instance || reply.workspace_id !== workspace ||
        reply.goal_id !== goalId || reply.command_id !== command || typeof reply.draft !== 'string' ||
        typeof reply.can_send !== 'boolean' || !Number.isFinite(reply.elapsed_ms)) {
      throw new Error('本次拟稿回执与示例会话不匹配。');
    }
    return reply;
  };

  function close() {
    setAuthorized(false);
    setOpen(false);
  }

  return <>
    <button type="button" className={className ?? "btn btn-soft btn-sm"} onClick={() => setOpen(true)} aria-haspopup="dialog">客服工作台模板</button>
    {createPortal(<NativeDialog open={open} onClose={close} title="客服工作台模板"
      closeLabel="退出模板" className="desk-dialog">
      {open && (!authorized && enabled ? <div className="desk-consent">
        <span>示例会话 · {title}</span>
        <h3>用示例会话体验买家接待</h3>
        <p>本次打开期间，买家每轮提问将交给独立本机模型 {caps.chat?.l3?.model} 拟稿，费用未知。仅使用示例店铺资料。
          若当前目标启用了售前接待职业包，将按需加载该指引。</p>
        <p>默认只填草稿。自动发送须在本台另选，消息只到示例买家，不进入 TEDA 对话，不连接真实店铺。退出后清空示例会话。</p>
        <button type="button" className="btn btn-primary" onClick={() => setAuthorized(true)}>使用本机模型拟稿</button>
      </div> : <CustomerDesk key={enabled ? 'model' : 'sample'}
        generate={enabled ? generate : replay} model={enabled ? caps.chat?.l3?.model || '独立本机模型' : undefined} />)}
    </NativeDialog>, document.body)}
  </>;
}
