import { createPortal } from 'react-dom';
import { type RefObject, useEffect, useId, useLayoutEffect, useRef, useState } from 'react';
import { ImportPanel } from './import/ImportPanel';
import { importRead, importApply } from './import/protocol';
import { hasBoardFunction, type BoardProject } from '../agents/useBoardProject';
import type { CreatorConnection } from '../agents/useProjectCreation';
import { allowsManagers, WebAPIError } from '../api/client';
import type { WebProjectInfo } from '../api/types';
import { BrandLink } from '../components/BrandMark';
import { NativeDialog } from '../components/NativeDialog';
import { BSPFlow, BSPManager } from './BSPManager';
import { MCPManager } from './MCPManager';
import { BSP_HOME, MCP_HOME, hasDetail } from './navigation';
import type { ManagerRoute } from './navigation';
import type { ManagersReadOut } from './protocol';
import './managers.css';

const projectKey = (id: string) => JSON.stringify(['project', id]);
const HOST = 'host';

const headings = {
  mcp: 'MCP 管理器',
  bsp: 'BSP 管理器',
};
const tabs: { label: string; route: ManagerRoute }[] = [
  { label: '智能体', route: MCP_HOME },
  { label: '服务', route: { view: 'mcp', tab: 'services' } },
  { label: '工具', route: { view: 'mcp', tab: 'tools' } },
  { label: '套件目录', route: BSP_HOME },
  { label: '工程绑定', route: { view: 'bsp', tab: 'bindings' } },
  { label: '目标使用', route: { view: 'bsp', tab: 'targets' } },
  { label: '怎么使用套件（只读）', route: { view: 'bsp', tab: 'flow', step: 0 } },
];
const searches = {
  agents: '搜索智能体',
  services: '搜索 MCP 服务',
  tools: '搜索 MCP 工具',
  catalog: '搜索套件、行业或职业',
  bindings: '搜索绑定',
  targets: '搜索目标、运行或任务',
};

type ReadResult = {
  key: string;
  client: CreatorConnection['client'];
  caps: CreatorConnection['caps'];
} & ({ data: ManagersReadOut; error?: never } | { data?: never; error: string });

export function AgentManagers({ moreButton, projects, projectOptions, preferredProjectId, creator, creatorConnection, routing, connecting, multi, onWorkbench, onNewProject }: {
  moreButton: RefObject<HTMLButtonElement | null>;
  onWorkbench: (id: string, goalId: string | null) => void;
  onNewProject?: () => void;
  projects: BoardProject[];
  projectOptions: { id: string; label: string }[];
  preferredProjectId?: string;
  creator?: WebProjectInfo;
  creatorConnection?: CreatorConnection;
  routing: boolean;
  connecting: boolean;
  multi: boolean;
}) {
  const [importPage, setImportPage] = useState<'sources' | 'installed'>();
  const [history, setHistory] = useState<ManagerRoute[]>([]);
  const [lastMcpTab, setLastMcpTab] = useState(MCP_HOME);
  const [picked, setPicked] = useState<string>();
  const [searchesByScope, saveSearches] = useState<Record<string, string>>({});
  const [generation, reload] = useState(0);
  const [result, setResult] = useState<ReadResult>();
  const panel = useRef<HTMLDivElement>(null);
  const detailHeading = useRef<HTMLHeadingElement>(null);
  const focusDestination = useRef(false);
  const scopeInput = useId();
  const searchInput = useId();
  const route = history.at(-1);
  const managerView = route?.view;
  const choices = projectOptions.map(item => ({ ...item, key: projectKey(item.id) }));
  const defaultScope = choices.find(item => item.id === preferredProjectId)?.key ??
    (choices.length === 1 ? choices[0].key : creator ? HOST : '');
  const scope = picked ?? defaultScope;
  const scopeAvailable = scope === HOST ? Boolean(creator) : choices.some(item => item.key === scope);
  const selectedProject = projects.find(item => projectKey(item.id) === scope && scopeAvailable);
  const connection = scope === HOST && scopeAvailable ? creatorConnection : selectedProject;
  const canImport = selectedProject && hasBoardFunction(connection?.caps, importRead) && hasBoardFunction(connection?.caps, importApply);
  const workspace = connection?.caps?.workspace?.workspace_id;
  const instance = connection?.session.instance_id;
  const creatorMatches = scope !== HOST || (creator?.instance_id === instance && creator?.workspace_id === workspace);
  const goalName = (id: string) => {
    const activity = selectedProject?.activity;
    if (!activity || activity.error || activity.checking) return;
    return activity.goals.find(item => item.goal_id === id)?.title;
  };
  const client = connection?.client;
  const caps = connection?.caps;
  const host = creator ? {
    id: creator.id, label: creator.label, instanceId: creator.instance_id,
    connected: creator.instance_id === creatorConnection?.session.instance_id, routing,
  } : undefined;
  const showHost = scope === HOST || !scope;
  const expectRead = Boolean(route && route.tab !== 'flow' && scopeAvailable);
  const allowed = Boolean(expectRead && instance && creatorMatches && allowsManagers(caps, instance, workspace));
  const key = JSON.stringify([scope, workspace, instance, managerView, generation]);
  const current = allowed && result?.key === key && result.client === client && result.caps === caps ? result : undefined;
  const loading = allowed && !current;
  const searchKey = JSON.stringify([scope, route?.tab]);
  const query = searchesByScope[searchKey] ?? '';
  const related = route && 'related' in route && route.related;
  const activeRoute = route ?? MCP_HOME;

  useEffect(() => {
    if (!allowed || !client || !caps || !managerView || !workspace || !instance) return;
    const controller = new AbortController();
    void client.readManagers(caps, { workspace_id: workspace, expected_backend_instance_id: instance, view: managerView },
      controller.signal).then(
      data => {
        if (!controller.signal.aborted) setResult({ key, client, caps, data });
      },
      error => {
        if (controller.signal.aborted) return;
        const denied = error instanceof WebAPIError && (error.status === 401 || error.status === 403 || error.status === 409);
        setResult({ key, client, caps, error: denied
          ? '当前工程或读取授权已变化，请刷新后核对。'
          : '读取失败，请重试。' });
      },
    );
    return () => controller.abort();
  }, [allowed, client, caps, key, managerView, workspace, instance]);

  useLayoutEffect(() => {
    if (!focusDestination.current) return;
    const container = panel.current;
    if (!container) return;
    const detail = detailHeading.current;
    if (loading) {
      container.scrollTop = 0;
      return;
    }
    focusDestination.current = false;
    if (document.activeElement !== container && !container.closest('dialog')?.contains(document.activeElement)) return;
    container.scrollTop = 0;
    if (detail) {
      detail.focus({ preventScroll: true });
      detail.scrollIntoView?.({ block: 'nearest' });
    } else if (route?.tab === 'tools' && route.selection) {
      container.scrollTop = route.selection.top;
      const row = container.querySelector<HTMLButtonElement>('.manager-row[aria-current]');
      (row ?? container).focus({ preventScroll: true });
      row?.scrollIntoView?.({ block: 'nearest' });
    } else {
      if (container.parentElement) container.parentElement.scrollTop = 0;
      container.focus({ preventScroll: true });
    }
  }, [key, loading]);

  const resetRoute = (next: ManagerRoute) => {
    setHistory([next]);
    setResult(undefined);
    reload(value => value + 1);
  };
  const navigate = (next: ManagerRoute) => {
    panel.current?.focus({ preventScroll: true });
    focusDestination.current = true;
    if (next.view === 'mcp' && !hasDetail(next) && !('related' in next && next.related)) setLastMcpTab(next);
    if (route?.tab === 'tools' && !route.tool && next.tab === 'tools' && next.tool) {
      const { serviceId, name } = next.tool;
      const selection = { serviceId, name, top: panel.current?.scrollTop ?? 0 };
      setHistory(stack => [...stack.slice(0, -1), { ...route, selection }, next]);
    } else setHistory(stack => [...stack, next]);
    setResult(undefined);
    reload(value => value + 1);
  };
  const viewingSchema = route?.tab === 'tools' && Boolean(route.tool?.schema);
  const toolsList = history.map(item => item.tab === 'tools' && !item.tool).lastIndexOf(true);
  const back = (length = history.length - 1) => {
    panel.current?.focus({ preventScroll: true });
    focusDestination.current = true;
    setHistory(stack => stack.slice(0, length));
    setResult(undefined);
    reload(value => value + 1);
  };
  const leaveHelp = () => {
    const first = history.findIndex(item => item.tab === 'flow');
    if (first < 1) return resetRoute(BSP_HOME);
    setHistory(history.slice(0, first));
    reload(value => value + 1);
    focusDestination.current = true;
  };
  const close = () => {
    focusDestination.current = false;
    setImportPage(undefined);
    setHistory([]);
    setResult(undefined);
  };

  return <>
    {([MCP_HOME, BSP_HOME] as const).map(home => <button key={home.view} type="button" className="ag-btn"
      aria-haspopup="dialog" onClick={event => {
        event.currentTarget.focus();
        if (preferredProjectId !== undefined || !scopeAvailable) setPicked(undefined);
        resetRoute(home.view === 'mcp' ? lastMcpTab : home);
      }}>{headings[home.view]}</button>)}
    {/* 旋转到窄屏时「更多」收起，已打开的对话框仍须可见。 */}
    {createPortal(<NativeDialog leading={<BrandLink beforeHome={close} />} fallbackFocusRef={moreButton} open={Boolean(route)} title={importPage ? '本地能力 · BSP 管理器' : headings[activeRoute.view]}
      onClose={() => importPage ? setImportPage(undefined) : close()}
      closeLabel={importPage ? '返回管理器' : '返回看板'} className="agent-managers">
      {importPage ? canImport && client && workspace && instance && caps?.instance_id === instance ?
        <ImportPanel key={JSON.stringify([scope, workspace, instance])} initial={importPage}
          project={selectedProject.label} scope={{ client, workspace, instance }} /> :
        <div className="manager-results">
          <p className="manager-note">请选择工程。仅在所选工程中管理技能与 MCP 依赖。</p>
          <div className="manager-actions">{choices.map(option => <button type="button" className="btn"
            key={option.key} onClick={() => setPicked(option.key)}>{option.label}</button>)}</div>
          {selectedProject && !canImport && <p role="status">当前工程未开放本地能力管理，请核对连接与授权。</p>}
          {!choices.length && <p>尚无可选工程，请先在看板创建工程。</p>}
        </div> : route ? <>
        <div className="manager-toolbar">
          {multi ? <div className="manager-control">
            <label htmlFor={scopeInput}>查看范围</label>
            <select id={scopeInput} value={scopeAvailable ? scope : ''} onChange={event => {
              setPicked(event.target.value);
              resetRoute(route.view === 'mcp' ? MCP_HOME : BSP_HOME);
            }}>
              <option value="">选择工程</option>
              {creator ? <option value={HOST}>看板宿主 · {creator.label}</option> : null}
              {choices.map(item => <option value={item.key} key={item.key}>{item.label}</option>)}
            </select>
          </div> : <span className="manager-scope">{choices[0]?.label || '当前工程'}</span>}
          <div className="manager-actions">
            <button className="btn btn-primary btn-sm" type="button" onClick={() => setImportPage('sources')}
              title="只扫描所选工程与本机已登记的来源，确认前不写入">导入本地能力</button>
            <button className="btn btn-sm" type="button" onClick={() => setImportPage('installed')}>已导入</button>
          </div>
          <nav aria-label="管理器入口" className="manager-tabs">
            <button type="button" className="btn btn-sm" aria-current={route.view === 'mcp' ? 'page' : undefined}
              onClick={() => route.view !== 'mcp' && navigate(MCP_HOME)}>MCP 管理器</button>
            <button type="button" className="btn btn-sm" aria-current={route.view === 'bsp' ? 'page' : undefined}
              onClick={() => route.view !== 'bsp' && navigate(BSP_HOME)}>BSP 管理器</button>
          </nav>
        </div>
        <nav aria-label="管理器视图" className="manager-tabs manager-views">
          {tabs.filter(tab => tab.route.view === route.view).map(tab => <button type="button" key={tab.route.tab}
            className="btn btn-sm" aria-current={route.tab === tab.route.tab ? 'page' : undefined}
            onClick={() => {
              if (route.tab !== tab.route.tab || hasDetail(route) || related) navigate(tab.route);
            }}>{tab.label}</button>)}
        </nav>
        <div className="manager-toolbar manager-searchbar">
          {route.tab !== 'flow' && !related && !viewingSchema ? <div className="manager-control manager-search">
            <label htmlFor={searchInput} className="sr-only">{searches[route.tab]}</label>
            <input type="search" id={searchInput} autoComplete="off" value={query} placeholder={searches[route.tab]}
              onChange={event => {
                const value = event.target.value;
                saveSearches(previous => ({ ...previous, [searchKey]: value }));
              }} />
          </div> : null}
          <div className="manager-actions">
            {history.length > 1 ? <button type="button" className="btn btn-sm" onClick={() => back()}>返回上一步</button> : null}
            {viewingSchema && <button type="button" className="btn btn-sm" onClick={() =>
              toolsList >= 0 ? back(toolsList + 1) : navigate({ view: 'mcp', tab: 'tools' })}>返回工具列表</button>}
            {expectRead && allowed ? <button type="button" className="btn btn-sm" onClick={() => {
              setResult(undefined);
              reload(value => value + 1);
            }}>刷新核验</button> : null}
          </div>
        </div>
        <div ref={panel} className="manager-results" tabIndex={-1} role="region" aria-label="管理器结果"
          aria-busy={loading || undefined}>
          {route.view === 'mcp' && route.tab === 'agents' && !creator ? <p className="manager-note">
            此入口未提供看板宿主的 L4 工程路由信息。
          </p> : null}
          {scope === HOST && scopeAvailable ? <p className="manager-note">看板宿主范围。工程实例、绑定与目标使用记录可在各工程下查看。</p> : null}
          {loading ? <p className="manager-empty" role="status">正在重新核对当前范围…</p> : null}
          {current?.error ? <p className="manager-note" role="alert">{current.error}</p> : null}
          {!loading && !current && route.tab !== 'flow' ? <p className="manager-note">
            {!scopeAvailable ? choices.length ? '请选择一个工程查看实例和授权。' : '暂无可选工程。' :
              !client || !caps ? (connecting ? '正在连接所选范围…' : '所选范围的连接不可用。') :
                '当前范围未开放管理器读取权限。'}
          </p> : null}
          {current?.data ? <p className="manager-observed">
            核验时间 <time dateTime={current.data.observed_at}>{new Date(current.data.observed_at).toLocaleString('zh-CN')}</time>
          </p> : null}
          {route.view === 'mcp' && (current?.data?.view === 'mcp' || (showHost && host && route.tab === 'agents')) ?
            <MCPManager projectLabel={selectedProject?.label} goalName={goalName} route={route} inventory={current?.data?.view === 'mcp' ? current.data.mcp : undefined}
              host={showHost ? host : undefined} query={query} navigate={navigate} detailHeading={detailHeading} /> : null}
          {route.view === 'bsp' && (route.tab === 'flow' ? <BSPFlow route={route} navigate={navigate} detailHeading={detailHeading}
              project={selectedProject?.label} host={scope === HOST} leave={leaveHelp}
              start={selectedProject ? () => { close(); onWorkbench(selectedProject.id, null); }
                : scope === HOST && onNewProject ? () => { close(); requestAnimationFrame(onNewProject); } : undefined} />
            : current?.data?.view === 'bsp' ? <BSPManager route={route} inventory={current.data.bsp} query={query}
              goalName={goalName} openGoal={id => {
                if (!selectedProject || !goalName(id)) return;
                close();
                onWorkbench(selectedProject.id, id);
              }}
              navigate={navigate} detailHeading={detailHeading} /> : null)}
        </div>
      </> : null}
    </NativeDialog>, document.body)}
  </>;
}
