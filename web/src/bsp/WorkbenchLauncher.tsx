import { useEffect, useState } from 'react';
import { createPortal } from 'react-dom';
import type { BoardSuiteBinding, CapabilitiesOut } from '../api/types';
import type { TedaWebClient } from '../api/client';
import { hasBoardFunction } from '../agents/useBoardProject';
import { NativeDialog } from '../components/NativeDialog';
import { OnlineDesk } from '../codingDesk/OnlineDesk';
import { SimulationDesk } from '../codingDesk/SimulationDesk';
import { applyPR, codingSuite, readPR } from '../codingDesk/protocol';
import { CustomerDesk } from '../customerDesk/CustomerDesk';
import { replay } from '../customerDesk/examples';
import { DeskLauncher } from '../customerDesk/DeskLauncher';

const customerSuite = 'teda/customer-service';
const restoreKey = 'teda.bsp.coding.open';

const codingTemplate = '编程工作台模板';
const customerTemplate = '客服工作台模板';

// 空目标入口只接收按钮样式，不接入工程、模型或托管客户端。
export function WorkbenchTemplates({ buttonClass }: { buttonClass: string }) {
  const [title, setTitle] = useState<typeof codingTemplate | typeof customerTemplate>();
  return <div className="pr-row">
    {([codingTemplate, customerTemplate] as const).map(name => <button type="button" key={name} className={buttonClass}
      aria-haspopup="dialog" onClick={() => setTitle(name)}>{name}</button>)}
    {createPortal(<NativeDialog open={Boolean(title)} title={title ?? '工作台模板'} className="desk-dialog"
      closeLabel="退出模板" onClose={() => setTitle(undefined)}>
      {title === codingTemplate && <SimulationDesk />}
      {title === customerTemplate && <CustomerDesk generate={replay} />}
    </NativeDialog>, document.body)}
  </div>;
}

interface Props {
  client: TedaWebClient;
  caps?: CapabilitiesOut | null;
  instance: string;
  goalId: string;
  goalTitle: string;
  project: string;
  suite?: BoardSuiteBinding;
  fromBoard?: boolean;
}

export function CustomerWorkbenchLink({ client, caps, instance, goalId, goalTitle, className }:
  Omit<Props, 'project'> & { className?: string }) {
  const entry = caps?.bsp_workbenches?.find(s => s.suite_id === customerSuite);
  if (!entry?.simulation && (caps?.bsp_workbenches || !hasBoardFunction(caps, 'ui.presales.simulate'))) return null;
  return <DeskLauncher client={client} caps={caps} instance={instance} goalId={goalId} title={goalTitle} className={className} />;
}

export function WorkbenchLauncher(props: Props) {
  const { caps, instance, goalId, suite } = props;
  const workspace = caps?.workspace?.workspace_id;
  if (!workspace || !goalId || caps?.instance_id !== instance || !caps.bsp_workbenches?.length) return null;
  return <Launcher key={JSON.stringify([instance, workspace, goalId, suite?.suite_id, suite?.suite_revision])}
    {...props} caps={caps} workspace={workspace} />;
}

function Launcher(props: Props & { caps: CapabilitiesOut; workspace: string }) {
  const [mode, setMode] = useState<'menu' | 'live' | 'sample'>();
  const { client, caps, workspace, instance, goalId, project, suite, fromBoard } = props;
  const entries = caps.bsp_workbenches ?? [];
  const coding = entries.find(s => s.suite_id === codingSuite);
  const customer = entries.find(s => s.suite_id === customerSuite);
  const bound = entries.find(s => s.suite_id === suite?.suite_id && s.suite_revision === suite.suite_revision);
  const live = bound?.suite_id === codingSuite && bound.live && hasBoardFunction(caps, readPR);
  const button = fromBoard ? 'ag-btn' : 'l3wb-btn';
  const scope = JSON.stringify([window.location.pathname, Boolean(fromBoard), instance, workspace, goalId, bound?.suite_id, bound?.suite_revision]);

  // 仅在离开页面时记住真实台。刷新后消费一次位置标记，由 OnlineDesk 重新核对权限和托管状态。
  useEffect(() => {
    if (!live) return;
    try {
      if (sessionStorage.getItem(restoreKey) === scope) {
        sessionStorage.removeItem(restoreKey);
        const navigation = performance.getEntriesByType('navigation')[0] as PerformanceNavigationTiming | undefined;
        if (navigation?.type === 'reload') setMode('live');
      }
    } catch { /* 禁用会话存储时手动打开。 */ }
  }, [live, scope]);
  useEffect(() => {
    if (!live || mode !== 'live') return;
    const remember = (event: PageTransitionEvent) => {
      if (!event.persisted) {
        try { sessionStorage.setItem(restoreKey, scope); } catch { /* 不影响本次操作。 */ }
      }
    };
    window.addEventListener('pagehide', remember);
    return () => window.removeEventListener('pagehide', remember);
  }, [live, mode, scope]);

  if (bound?.suite_id === customerSuite && bound.simulation) return <CustomerWorkbenchLink {...props} className={button} />;
  if (!live && !coding?.simulation && !customer?.simulation) return null;
  const demo = coding?.simulation && <button type="button" className="btn btn-soft" onClick={() => setMode('sample')}>{codingTemplate}</button>;
  const label = live ? bound.title : '工作台模板';
  return <>
    <button type="button" className={button} aria-haspopup="dialog" onClick={() => setMode(live ? 'live' : 'menu')}>{label}</button>
    {createPortal(<NativeDialog open={Boolean(mode)} className={mode === 'menu' ? undefined : 'desk-dialog'}
      title={mode === 'sample' ? codingTemplate : label} onClose={() => setMode(undefined)}>
      {mode === 'menu' && <>
        <p>选择业务套件（BSP）的工作台模板。仅使用示例资料，不改当前目标。要处理真实 PR，请进入已启用编程套件并获授权的目标。</p>
        <div className="pr-row">{demo}<CustomerWorkbenchLink {...props} /></div>
      </>}
      {mode === 'live' && live && <OnlineDesk client={client} instance={instance} workspace={workspace}
        goalId={goalId} project={project} writable={hasBoardFunction(caps, applyPR)} tools={demo} />}
      {mode === 'sample' && coding?.simulation && <SimulationDesk tools={<button type="button"
        onClick={() => setMode(live ? 'live' : 'menu')}>{live ? '返回当前工程' : '返回模板列表'}</button>} />}
    </NativeDialog>, document.body)}
  </>;
}
