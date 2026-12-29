import { SchemaSummary, SchemaViewer } from './SchemaViewer';
import type { ReactNode, RefObject } from 'react';
import { ManagerBadge, ManagerLink, ManagerRow, ManagerRows, WorkFacts } from './ManagerUI';
import { matches, relatedWork } from './navigation';
import type { MCPRoute, Navigate } from './navigation';
import type { MCPAgent, MCPGrant, MCPInventory, MCPService, MCPTool } from './protocol';

export interface ManagerHost {
  id: string;
  label: string;
  instanceId: string;
  connected: boolean;
  routing: boolean;
}

const authorizationLabels: Record<MCPAgent['mcp_state'], string> = {
  verified: '已核验', none: '无 MCP 网关', unknown: '待核验', inactive: '无当前授权', unavailable: '当前不可用',
};

const instanceLabels = new Map([
  ['active', '活动中'], ['starting', '启动中'], ['responding', '回复中'], ['running', '运行中'],
  ['idle', '空闲'], ['cancel_requested', '正在取消'], ['cancelling', '正在取消'], ['pause_requested', '正在暂停'],
  ['paused', '已暂停'], ['freezing', '正在冻结产物'], ['verifying', '验收中'], ['pending_review', '待复核'],
  ['reconciling', '核对运行状态中'], ['succeeded', '已成功'], ['completed', '已完成'],
  ['canceled', '已取消'], ['cancelled', '本轮已取消'], ['failed', '失败'], ['verification_failed', '验收未通过'],
  ['inactive', '当前未运行'], ['closed', '已关闭'], ['historical', '历史记录'], ['unavailable', '不可用'],
]);
const instanceStatus = (agent: MCPAgent) => instanceLabels.get(agent.state) ?? '状态待核验';

const catalog = (service: MCPService) => service.id.startsWith('catalog-');
const serviceStatus = (service: MCPService) => catalog(service) ? '系统目录声明' : '运行时观测';
const toolTitle = (tool: MCPTool) => tool.title || tool.name;

function hasGrant(agent: MCPAgent, serviceId: string, name: string) {
  return agent.mcp_state === 'verified' && agent.tools.some(grant => grant.service_id === serviceId && grant.name === name);
}

function AgentDetails({ agent, owner, services, navigate }: { agent: MCPAgent; owner: string; services: MCPService[]; navigate: Navigate }) {
  const grants = agent.tools.filter(grant => !grant.service_id.startsWith('catalog-'));
  return <>
    <p><ManagerBadge tone={agent.mcp_state === 'verified' ? 'success' : undefined}>{authorizationLabels[agent.mcp_state]}</ManagerBadge></p>
    <dl className="manager-facts">
      <dt>层级</dt><dd>{agent.layer}</dd>
      <dt>实例状态</dt><dd>{instanceStatus(agent)}</dd>
      <dt>实例</dt><dd><code>{agent.id}</code></dd>
      <dt>归属</dt><dd>{owner}</dd>
      <WorkFacts reference={agent} />
      {agent.agent_ref ? <><dt>Agent</dt><dd><code>{agent.agent_ref}</code></dd></> : null}
    </dl>
    {agent.evidence ? <p className="manager-muted">{agent.evidence}</p> : null}
    <h4>已核验的工具授权</h4>
    {agent.mcp_state === 'verified'
      ? grants.length ? <ul className="manager-references">
        {grants.map((grant: MCPGrant) => {
          const service = services.find(item => item.id === grant.service_id && !catalog(item));
          const tool = service?.tools.find(item => item.name === grant.name);
          return <li key={JSON.stringify([grant.service_id, grant.name])}>
            {service && tool ? <ManagerLink onClick={() => navigate({
              view: 'mcp', tab: 'tools', tool: { serviceId: service.id, name: tool.name, agentId: agent.id },
            })}>{toolTitle(tool)}</ManagerLink> : <code>{grant.name}</code>}
            <span>{service?.name ?? '服务详情未返回'}</span>
          </li>;
        })}
      </ul> : <p>此实例当前没有已授权的 MCP 工具。</p>
      : <p>当前没有可确认的工具授权。</p>}
    {agent.goal_id || agent.task_id || agent.run_id ? <div className="manager-detail-actions">
      <ManagerLink onClick={() => navigate({ view: 'bsp', tab: 'targets', related: { goal_id: agent.goal_id, task_id: agent.task_id, run_id: agent.run_id } })}>查找关联套件</ManagerLink>
    </div> : null}
  </>;
}

function HostDetails({ host }: { host: ManagerHost }) {
  return <>
    <p><ManagerBadge>看板宿主</ManagerBadge></p>
    <dl className="manager-facts">
      <dt>宿主</dt><dd>{host.label}</dd>
      <dt>后台实例</dt><dd><code>{host.instanceId}</code></dd>
      <dt>路由状态</dt><dd>{host.routing ? '本窗口正在判断项目归属' : host.connected ? '本窗口暂无路由请求' : '宿主连接未就绪'}</dd>
      <dt>范围</dt><dd>看板的工程归属判断</dd>
    </dl>
    <p>此状态来自当前网页宿主。此入口无直接 MCP 工具。</p>
  </>;
}

function ServiceDetails({ service, navigate }: { service: MCPService; navigate: Navigate }) {
  return <>
    <p><ManagerBadge tone={catalog(service) ? undefined : 'accent'}>{serviceStatus(service)}</ManagerBadge></p>
    <dl className="manager-facts"><dt>来源</dt><dd>{service.source || '来源未提供'}</dd></dl>
    {catalog(service) ? <p className="manager-muted">目录提供工具定义。实例授权需在运行时核验。</p> : null}
    <h4>服务工具</h4>
    {service.tools.length ? <ul className="manager-references">
      {service.tools.map(tool => <li key={tool.name}>
        <ManagerLink onClick={() => navigate({ view: 'mcp', tab: 'tools', tool: { serviceId: service.id, name: tool.name } })}>
          {toolTitle(tool)}
        </ManagerLink>
        {tool.title && tool.title !== tool.name ? <code>{tool.name}</code> : null}
      </li>)}
    </ul> : <p>此服务暂无可见工具。</p>}
  </>;
}

function ToolDetails({ tool, service, agents, navigate, showSchema }: {
  showSchema: (kind: 'input' | 'output') => void;
  tool: MCPTool; service: MCPService; agents: MCPAgent[]; navigate: Navigate;
}) {
  const grants = catalog(service) ? [] : agents.filter(agent => hasGrant(agent, service.id, tool.name));
  return <>
    <p><ManagerBadge tone={catalog(service) ? undefined : 'accent'}>{serviceStatus(service)}</ManagerBadge></p>
    <p>{tool.description || '服务未提供用途说明。'}</p>
    <dl className="manager-facts">
      <dt>工具</dt><dd><code>{tool.name}</code></dd>
      <dt>所属服务</dt><dd><ManagerLink onClick={() => navigate({ view: 'mcp', tab: 'services', serviceId: service.id })}>{service.name}</ManagerLink></dd>
      <dt>来源</dt><dd>{service.source || '来源未提供'}</dd>
      <dt>操作属性</dt><dd>{tool.read_only === true ? '服务声明为只读' : tool.read_only === false ? '服务声明可能产生副作用' : '服务未声明是否只读'}</dd>
    </dl>
    <SchemaSummary label="输入参数" schema={tool.input_schema} open={() => showSchema('input')} />
    <SchemaSummary label="输出" schema={tool.output_schema} open={() => showSchema('output')} />
    <h4>当前获授权的实例</h4>
    {grants.length ? <ul className="manager-references">
      {grants.map(agent => <li key={agent.id}><ManagerLink onClick={() =>
        navigate({ view: 'mcp', tab: 'agents', agentId: agent.id })}>{agent.layer} {agent.name}</ManagerLink></li>)}
    </ul> : <p>{catalog(service) ? '此条目只来自系统目录，未提供任何实例的授权证明。' : '当前没有已核验的实例授权。'}</p>}
  </>;
}

export function MCPManager({ route, inventory, host, query, navigate, detailHeading, projectLabel, goalName }: {
  projectLabel?: string;
  goalName: (id: string) => string | undefined;
  route: MCPRoute;
  inventory?: MCPInventory;
  host?: ManagerHost;
  query: string;
  navigate: Navigate;
  detailHeading: RefObject<HTMLHeadingElement | null>;
}) {
  const agents = inventory?.agents ?? [];
  const services = inventory?.services ?? [];
  const empty = query.trim() ? '暂无匹配项。' : '';
  const hostId = host ? `host:${host.id}` : undefined;
  let label = '';
  let emptyList = empty;
  let rows: ReactNode[];
  let title: string | undefined;
  let detail: ReactNode;
  if (route.tab === 'agents') {
    label = '智能体实例';
    const reference = route.related;
    const project = projectLabel || '当前工程';
    const ownership = (agent: MCPAgent) => agent.goal_id ? goalName(agent.goal_id) || '目标 · ' + agent.goal_id.slice(-8) : '未关联具体目标';
    const shortId = (agent: MCPAgent) => {
      const suffix = agent.id.slice(-8);
      return agents.some(item => item.id !== agent.id && item.id.endsWith(suffix)) ? agent.id : suffix;
    };
    const updated = (agent: MCPAgent) => agent.updated_at && Number.isFinite(Date.parse(agent.updated_at))
      ? '最近活动 ' + new Date(agent.updated_at).toLocaleString('zh-CN') : '活动时间未提供';
    const related = reference && agents.filter(agent => relatedWork(reference, agent));
    const listed = related ?? agents.filter(agent => matches(query, agent.name, ownership(agent), project, agent.layer, agent.id, instanceStatus(agent),
      agent.agent_ref, agent.goal_id, agent.task_id, agent.run_id, authorizationLabels[agent.mcp_state]));
    rows = listed.map(agent => <ManagerRow key={agent.id} title={<>{agent.name} · {ownership(agent)} <code>#{shortId(agent)}</code></>}
      meta={[project, agent.layer, instanceStatus(agent), updated(agent)].filter(Boolean).join(' · ')}
      status={<ManagerBadge tone={agent.mcp_state === 'verified' ? 'success' : undefined}>{authorizationLabels[agent.mcp_state]}</ManagerBadge>}
      current={route.agentId === agent.id}
      onClick={() => navigate({ ...route, agentId: agent.id })} />);
    if (!route.related && host && matches(query, 'L4', '工程路由', '看板宿主', host.label, host.instanceId)) {
      rows.unshift(<ManagerRow key={hostId} title="L4 工程路由" meta={host.label}
        status={<ManagerBadge>看板宿主</ManagerBadge>} current={route.agentId === hostId}
        onClick={() => navigate({ view: 'mcp', tab: 'agents', agentId: hostId })} />);
    }
    emptyList ||= route.related ? '当前清单未核实与此目标关联的实例。' : '暂无可见智能体实例。';
    if (route.agentId) {
      const agent = agents.find(item => item.id === route.agentId);
      title = host && route.agentId === hostId ? 'L4 工程路由' : agent?.name ?? '智能体实例';
      detail = host && route.agentId === hostId ? <HostDetails host={host} />
        : agent ? <AgentDetails agent={agent} owner={project + ' · ' + ownership(agent)} services={services} navigate={navigate} />
          : <p>此实例已不可查看，当前授权无法确认。</p>;
    }
  } else if (route.tab === 'services') {
    label = 'MCP 服务';
    rows = services.filter(service => matches(query, service.name, service.id, service.source, serviceStatus(service)))
      .map(service => <ManagerRow key={service.id} title={service.name} meta={service.source}
        status={<ManagerBadge>{serviceStatus(service)}</ManagerBadge>} current={route.serviceId === service.id}
        onClick={() => navigate({ view: 'mcp', tab: 'services', serviceId: service.id })} />);
    emptyList ||= '暂无可见 MCP 服务。';
    if (route.serviceId) {
      const service = services.find(item => item.id === route.serviceId);
      title = service?.name ?? 'MCP 服务详情';
      detail = service ? <ServiceDetails service={service} navigate={navigate} /> : <p>此服务已不可查看。</p>;
    }
  } else {
    label = 'MCP 工具';
    const selectedTool = route.tool ?? route.selection;
    const matching = services.flatMap(service => service.tools
      .filter(tool => matches(query, tool.name, tool.title, tool.description, service.name, serviceStatus(service)))
      .map(tool => ({ service, tool })));
    const exact = query.trim().toLocaleLowerCase();
    const isExact = (tool: MCPTool) => tool.name.toLocaleLowerCase() === exact || tool.title?.toLocaleLowerCase() === exact;
    const exactMatches = matching.filter(({ tool }) => isExact(tool));
    rows = (exactMatches.length ? exactMatches : matching).map(({ service, tool }) =>
      <ManagerRow key={JSON.stringify([service.id, tool.name])}
        title={toolTitle(tool)} meta={tool.name === toolTitle(tool) ? service.name : `${service.name} · ${tool.name}`}
        status={<ManagerBadge>{serviceStatus(service)}</ManagerBadge>}
        current={selectedTool?.serviceId === service.id && selectedTool.name === tool.name}
        onClick={() => navigate({ view: 'mcp', tab: 'tools', tool: { serviceId: service.id, name: tool.name } })} />);
    emptyList ||= '暂无可见 MCP 工具。';
    if (route.tool) {
      const { serviceId, name, agentId } = route.tool;
      const service = services.find(item => item.id === serviceId);
      const tool = service?.tools.find(item => item.name === name);
      const authorized = !agentId || agents.some(agent => agent.id === agentId && hasGrant(agent, serviceId, name));
      title = authorized && tool ? toolTitle(tool) : 'MCP 工具详情';
      const selected = route.tool;
      if (authorized && tool && selected.schema) {
        return <SchemaViewer tool={tool} kind={selected.schema} heading={detailHeading} />;
      }
      detail = authorized && service && tool ? <ToolDetails tool={tool} service={service} agents={agents} navigate={navigate}
        showSchema={schema => navigate({ ...route, tool: { ...selected, schema } })} />
        : <p>此工具或该实例的授权当前已不可用。</p>;
    }
  }

  return <>
    {inventory?.note ? <p className="manager-note">{inventory.note}</p> : null}
    {inventory?.truncated ? <p className="manager-note">当前清单只显示部分结果。</p> : null}
    <div className="manager-split" data-detail={Boolean(title)}>
      <ManagerRows title={label} empty={emptyList}>{rows}</ManagerRows>
      {title ? <section className="manager-detail">
        <h3 ref={detailHeading} tabIndex={-1}>{title}</h3>
        {detail}
      </section> : <p className="manager-placeholder">选择一项查看详情。</p>}
    </div>
  </>;
}
