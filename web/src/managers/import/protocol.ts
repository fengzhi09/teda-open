import { z } from 'zod';
import { nextCommandId, nextRequestId, type TedaWebClient } from '../../api/client';

export const importRead = 'ui.bsp_import.read';
export const importApply = 'ui.bsp_import.apply';
export interface Scope { client: TedaWebClient; instance: string; workspace: string }
export interface Sources { local: boolean; files: { name: string; text: string }[] }

const text = z.string();
const key = text.min(1);
const count = z.number().int().nonnegative();
const destination = z.object({ suite_id: key, suite_name: key, profession: key, name: key });
const entry = z.object({
  id: key, sha256: key, kind: z.enum(['skill', 'mcp']), name: key, source: key, local: z.boolean(),
  transport: text.optional(), env_keys: z.array(text).optional(),
});
const candidate = entry.extend({
  status: z.enum(['ready', 'duplicate', 'conflict', 'disabled']), description: text.optional(),
  reason: text.optional(), suite_id: text.optional(), profession: text.optional(),
});
const installed = entry.extend({
  suite_id: key, profession: key, package_id: text.optional(), package_version: count.optional(), stale: z.boolean().optional(),
});
const result = z.object({
  api_version: z.literal('1'), request_id: key, instance_id: key, workspace_id: key, revision: count, model: text.optional(),
  destinations: z.array(destination), installed: z.array(installed), items: z.array(candidate), warnings: z.array(text),
  receipt: z.object({ command_id: key, action: z.enum(['import', 'remove']), count }).optional(),
});
export type Destination = z.infer<typeof destination>;
export type Candidate = z.infer<typeof candidate>;
export type Installed = z.infer<typeof installed>;
export type Catalog = z.infer<typeof result>;
export type Selection = Pick<Installed, 'id' | 'sha256' | 'suite_id' | 'profession'> & {replace?: true};
export type Operation =
  | { scan?: true; sources?: Sources; suggest?: boolean; suggest_ids?: string[] }
  | { action: 'import'; expected_revision: number; selections: Selection[]; sources: Sources }
  | { action: 'remove'; expected_revision: number; remove_ids: string[] };

export async function request(scope: Scope, op: Operation, signal: AbortSignal) {
  const requestId = nextRequestId('bsp');
  const write = 'action' in op;
  const commandId = write ? nextCommandId('bsp') : undefined;
  const { sources, ...operation } = { sources: undefined as Sources | undefined, ...op };
  const args = {
    request_id: requestId, expected_workspace_id: scope.workspace, expected_backend_instance_id: scope.instance,
    ...operation, ...sources, ...(write ? { confirmed: true, command_id: commandId } : {}),
  };
  if (new TextEncoder().encode(JSON.stringify(args)).length > (1 << 20) - 1024) {
    throw new Error('这批内容超出单次请求上限，请减少文件后分批导入。');
  }
  const reply = result.safeParse(await scope.client.call<unknown>(write ? importApply : importRead, args, signal));
  if (!reply.success || reply.data.request_id !== requestId || reply.data.instance_id !== scope.instance ||
      reply.data.workspace_id !== scope.workspace ||
      (write && (reply.data.receipt?.command_id !== commandId || reply.data.receipt?.action !== op.action))) throw new Error('回执与本次操作或工程不符，请重新核对。');
  return reply.data;
}

export async function readFiles(files: File[], folder: boolean): Promise<Sources> {
  const accepted = folder ? files.filter(f =>
    /^(skill\.md|\.?mcp(?:[-_.]?(servers?|config))?\.(json|toml|ya?ml))$/i.test(f.name) ||
    /(?:^|\/)\.codex\/config\.toml$/i.test(f.webkitRelativePath)) : files;
  if (!accepted.length) throw new Error('未找到 SKILL.md 或 MCP 配置。可直接选择具体文件。');
  if (accepted.length > 500 || accepted.reduce((sum, file) => sum + file.size, 0) > 768 * 1024) {
    throw new Error('每批最多 500 个文件，合计最多 768 KiB，请分批选择。');
  }
  const input = [];
  for (const file of accepted) {
    try {
      const text = new TextDecoder('utf-8', { fatal: true }).decode(await file.arrayBuffer());
      input.push({ name: file.name, text });
    } catch {
      throw new Error('无法读取所选文件，请核对权限和 UTF-8 编码。');
    }
  }
  return { local: false, files: input };
}
