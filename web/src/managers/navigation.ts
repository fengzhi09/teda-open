export interface WorkReference {
  goal_id?: string;
  task_id?: string;
  run_id?: string;
}

export type MCPRoute =
  | { view: 'mcp'; tab: 'agents'; agentId?: string; related?: WorkReference }
  | { view: 'mcp'; tab: 'services'; serviceId?: string }
  | { view: 'mcp'; tab: 'tools'; selection?: { serviceId: string; name: string; top: number }; tool?: { serviceId: string; name: string; agentId?: string; schema?: 'input' | 'output' } };

export type BSPRoute =
  | { view: 'bsp'; tab: 'catalog'; releaseKey?: string }
  | { view: 'bsp'; tab: 'bindings' }
  | { view: 'bsp'; tab: 'targets'; targetKey?: string; related?: WorkReference }
  | { view: 'bsp'; tab: 'flow'; step: number };

export type ManagerRoute = MCPRoute | BSPRoute;
export type Navigate = (route: ManagerRoute) => void;

export const MCP_HOME: MCPRoute = { view: 'mcp', tab: 'agents' };
export const BSP_HOME: BSPRoute = { view: 'bsp', tab: 'catalog' };

export function hasDetail(route: ManagerRoute) {
  switch (route.tab) {
    case 'agents': return Boolean(route.agentId);
    case 'services': return Boolean(route.serviceId);
    case 'tools': return Boolean(route.tool);
    case 'catalog': return Boolean(route.releaseKey);
    case 'targets': return Boolean(route.targetKey);
    default: return false;
  }
}

export function relatedWork(reference: WorkReference, item: WorkReference) {
  const fields = (['task_id', 'run_id', 'goal_id'] as const).filter(key => reference[key]);
  return fields.length > 0 && fields.every(key => item[key] === reference[key]);
}

export function matches(query: string, ...values: (string | number | undefined)[]) {
  const words = query.trim().toLocaleLowerCase().split(/\s+/);
  const haystack = values.join(' ').toLocaleLowerCase();
  return words.every(word => haystack.includes(word));
}
