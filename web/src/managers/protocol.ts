import { z } from 'zod';

export const MANAGERS_READ = 'ui.managers.read';
export type ManagerView = 'mcp' | 'bsp';

export interface ManagersReadArgs {
  workspace_id: string;
  expected_backend_instance_id: string;
  view: ManagerView;
}

const text = z.string();
const id = z.string().min(1);
const maybeText = text.optional();
const revision = z.number().int().nonnegative().optional();
const schema = z.custom<Record<string, unknown>>(value =>
  Boolean(value && typeof value === 'object' && !Array.isArray(value))).optional();
const list = <T extends z.ZodTypeAny>(entry: T, max: number) =>
  z.custom<unknown[]>(value => Array.isArray(value) && value.length <= max)
    .pipe(z.array(entry)).nullable().transform(items => items ?? []);

const grant = z.object({ service_id: id, name: id });
const agent = z.object({
  id, layer: z.enum(['L2', 'L3', 'L4']), name: id, state: id, evidence: text,
  mcp_state: z.enum(['verified', 'none', 'unknown', 'inactive', 'unavailable']),
  tools: list(grant, 256), goal_id: maybeText, task_id: maybeText, run_id: maybeText,
  agent_ref: maybeText, updated_at: maybeText,
});
const tool = z.object({
  name: id, title: maybeText, description: text, read_only: z.boolean().optional(),
  input_schema: schema, output_schema: schema,
});
const service = z.object({ id, name: id, source: text, tools: list(tool, 256) });
const mcp = z.object({
  agents: list(agent, 128), services: list(service, 128), truncated: z.boolean().optional(), note: maybeText,
});

const version = z.object({
  publisher_id: maybeText, suite_id: maybeText, suite_revision: revision, entry: maybeText,
});
const resourcePackage = z.object({
  source: id, package_id: id, package_revision: z.number().int().nonnegative(),
});
const dependency = z.object({ kind: text, entry: text, package: resourcePackage });
const release = version.extend({
  scope: maybeText, name: maybeText, access: maybeText, package: resourcePackage.optional(),
  industry: maybeText, profession: maybeText, dependencies: list(dependency, 24).optional(),
  execution: maybeText, verification: maybeText,
});
export const bspBindingLabels = {
  formal: '正式绑定', trial: '试行绑定', unbound: '未绑定', unverified: '绑定待核验',
};

export const bspBindingChangeLabels = {
  enable: '启用', trial: '开始试行', stop_trial: '结束试行',
  promote: '转为正式', upgrade: '升级', rollback: '回退',
};

const binding = z.object({
  entry: id, scope: maybeText, status: z.enum(['formal', 'trial', 'unbound', 'unverified']),
  version: version.optional(), package: resourcePackage.optional(), binding_revision: revision,
  last_change: z.object({
    receipt_id: id, action: z.enum(['enable', 'trial', 'stop_trial', 'promote', 'upgrade', 'rollback']),
  }).optional(),
});

export const optimizationVersionShape = z.object({
  status: z.enum(['baseline_unpinned', 'awaiting_candidate', 'missing_comparable_replay', 'binding_unverified']),
  baseline: version.optional(),
  baseline_package: resourcePackage.optional(),
  current_binding: binding.optional(),
});
const target = z.object({
  goal_id: id, goal_revision: z.number().int().nonnegative(), run_id: maybeText, task_id: maybeText,
  status: z.enum(['selected', 'in_use', 'historical', 'unverified']), version,
  package: resourcePackage.optional(), dependency: dependency.optional(), stage: maybeText, binding_revision: revision,
});
const inventoryState = z.enum(['available', 'uninitialized', 'unverified']);
const bsp = z.object({
  workspace_id: id, catalog_status: inventoryState, targets_status: inventoryState,
  presets: list(release, 60), releases: list(release, 60), bindings: list(binding, 128), targets: list(target, 80),
  truncated: z.boolean().optional(),
});

const envelope = z.object({
  api_version: z.literal('1'), request_id: id, instance_id: id, workspace_id: id,
  observed_at: text.refine(value => Number.isFinite(Date.parse(value))),
});
const mcpReply = envelope.extend({ mcp });
const bspReply = envelope.extend({ bsp });

export type MCPGrant = z.infer<typeof grant>;
export type MCPAgent = z.infer<typeof agent>;
export type MCPTool = z.infer<typeof tool>;
export type MCPService = z.infer<typeof service>;
export type MCPInventory = z.infer<typeof mcp>;
export type BSPVersion = z.infer<typeof version>;
export type OptimizationVersion = z.infer<typeof optimizationVersionShape>;
export type BSPPackage = z.infer<typeof resourcePackage>;
export type BSPRelease = z.infer<typeof release>;
export type BSPTarget = z.infer<typeof target>;
export type BSPInventory = z.infer<typeof bsp>;
export type ManagersReadOut =
  | ({ view: 'mcp' } & z.infer<typeof mcpReply>)
  | ({ view: 'bsp' } & z.infer<typeof bspReply>);

export function parseManagersReply(value: unknown, view: ManagerView): ManagersReadOut | undefined {
  if (view === 'mcp') {
    const parsed = mcpReply.safeParse(value);
    if (parsed.success) return { ...parsed.data, view };
  } else {
    const parsed = bspReply.safeParse(value);
    if (parsed.success) return { ...parsed.data, view };
  }
}
