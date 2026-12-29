import { visit } from 'jsonc-parser';
import { z } from 'zod';
import type { UIBaseOut } from '../api/types';

const maxBytes = 32 * 1024;
const maxFallbackBytes = 3 * maxBytes;
const withinByteLimit = (text: string, limit: number) =>
  text.length <= limit && new TextEncoder().encode(text).byteLength <= limit;
const trimSpace = (text: string) => text.replace(/^\p{White_Space}+|\p{White_Space}+$/gu, '');
const bounded = (limit: number) => z.string().refine(value =>
  value.length <= limit * 2 && Array.from(value).length <= limit && !/[\uD800-\uDFFF]/u.test(value));
const required = (limit: number) => bounded(limit).pipe(z.string().refine(value => trimSpace(value).length > 0));
const optionalText = (limit: number) => bounded(limit).optional().transform(value => value || undefined);
// Zod 3 的数组和元组在报告长度超限后仍会遍历元素。先限长，再运行元素校验。
const arrayLength = (min: number, max = min) => z.custom<unknown[]>(value =>
  Array.isArray(value) && value.length >= min && value.length <= max);
const maxColumns = 12;
const maxNumberText = String(Number.MAX_SAFE_INTEGER);
const number = z.number().finite().min(-Number.MAX_SAFE_INTEGER).max(Number.MAX_SAFE_INTEGER);
const column = z.object({
  label: required(48),
  type: z.enum(['text', 'number']),
  unit: optionalText(16),
  description: optionalText(120),
}).strict();

const row = arrayLength(0, maxColumns).pipe(z.array(z.union([bounded(256), number, z.null()])));
const dataset = z.object({
  title: required(100),
  summary: optionalText(240),
  source_label: optionalText(120),
  as_of: optionalText(64),
  columns: arrayLength(1, maxColumns).pipe(z.array(column)),
  rows: arrayLength(0, 100).pipe(z.array(row)),
}).strict();

// SHA-256 of the immutable v1 resources returned by MCP resources/read.
const templates = {
  table: { component: 'DataTable', sha256: '4bf5d177f81ba98f6d8a33b0a7510c87ced119a67d5b7a7386ab4618cb82da95' },
  bar: { component: 'DataBar', sha256: '14f1042b93f2fcf9429f3b41bb67206757af4df028a8a73bb3bfeb1d5a844c88' },
  line: { component: 'DataLine', sha256: '094e28b3e5e2241a6b41b7550bc6e4a49d80ea0cabc6489cb3d4f69cf88b699a' },
} as const;
const template = z.enum(['table', 'bar', 'line']);
const progressTemplate = z.enum(['table', 'bar']);
const inline = z.object({ version: z.literal(1), template, source: z.literal('inline'), data: dataset }).strict();
const progress = z.object({ version: z.literal(1), template: progressTemplate, source: z.literal('project_progress') }).strict();

export type DisplayDataset = z.infer<typeof dataset>;
export type DisplayTemplate = z.infer<typeof template>;
export type DisplayQuery = z.infer<typeof inline> | z.infer<typeof progress>;

export interface DataDisplayReadArgs {
  workspace_id: string;
  instance_id: string;
  query: DisplayQuery;
}

export interface DataDisplayReadOut extends UIBaseOut {
  workspace_id: string;
  template_uri: string;
  template_sha256: string;
  messages: unknown[];
  text: string;
}

export const displayCatalogId = 'https://teda.local/a2ui/data-display/v1/catalog.json';
export const displayComponentName = (value: DisplayTemplate) => templates[value].component;
export const displaySurfaceId = (value: DisplayTemplate) => `teda-${value}`;

function validDataset(kind: DisplayTemplate, data: DisplayDataset) {
  const { columns, rows } = data;
  return (kind === 'table' || (columns.length === 2 && columns[0].type === 'text' && columns[1].type === 'number')) &&
    new Set(columns.map(item => trimSpace(item.label))).size === columns.length &&
    rows.every(row => row.length === columns.length && row.every((cell, index) =>
      cell === null || typeof cell === (columns[index].type === 'text' ? 'string' : 'number')));
}

function validNumberLiteral(literal: string, value: number) {
  const [coefficient, exponent = '0'] = literal.replace(/^-/, '').split(/[eE]/);
  const [integer, fraction = ''] = coefficient.split('.');
  const digits = integer + fraction;
  const significant = digits.replace(/^0+/, '');
  if (!significant) return true;
  if (value === 0 || !Number.isFinite(value)) return false;

  const integerLength = integer.length - (digits.length - significant.length) + Number(exponent);
  if (integerLength !== maxNumberText.length) return integerLength < maxNumberText.length;
  const leading = significant.slice(0, integerLength).padEnd(integerLength, '0');
  return leading < maxNumberText || (leading === maxNumberText && !/[1-9]/.test(significant.slice(integerLength)));
}

export function parseDisplayQuery(source: string): DisplayQuery | undefined {
  if (!withinByteLimit(source, maxBytes)) return;
  let value: unknown;
  try {
    const objects: Set<string>[] = [];
    const reject = () => { throw new Error('数据展示 JSON 无效'); };
    visit(source, {
      onObjectBegin: () => { objects.push(new Set()); },
      onObjectProperty: name => {
        const keys = objects[objects.length - 1];
        if (keys.has(name)) reject();
        keys.add(name);
      },
      onObjectEnd: () => { objects.pop(); },
      onLiteralValue: (value, offset, length) => {
        if (typeof value === 'number' && !validNumberLiteral(source.slice(offset, offset + length), value)) reject();
      },
      onError: reject,
    }, { disallowComments: true });
    value = JSON.parse(source);
  } catch {
    return;
  }
  const result = z.discriminatedUnion('source', [inline, progress]).safeParse(value);
  if (!result.success) return;
  const query = result.data;
  if (query.source === 'inline' && !validDataset(query.template, query.data)) return;
  return query;
}

const binding = z.object({ '@path': z.literal('/data') }).strict();
export const displayComponentSchema = z.object({ model: binding }).strict();

export function parseDisplayResponse(out: DataDisplayReadOut, args: DataDisplayReadArgs) {
  const { query } = args;
  const kind = query.template;
  const surfaceId = z.literal(displaySurfaceId(kind));
  const version = z.literal('1.0');
  if (out?.workspace_id !== args.workspace_id || out.instance_id !== args.instance_id ||
      out.template_uri !== `a2ui://teda/data-display/v1/${kind}` ||
      out.template_sha256 !== templates[kind].sha256 ||
      typeof out.text !== 'string' || !withinByteLimit(out.text, maxFallbackBytes)) return;
  const schema = arrayLength(3).pipe(z.tuple([
    z.object({
      version,
      createSurface: z.object({ surfaceId, catalogId: z.literal(displayCatalogId) }).strict(),
    }).strict(),
    z.object({
      version,
      updateComponents: z.object({
        surfaceId,
        components: arrayLength(1).pipe(z.tuple([displayComponentSchema.extend({
          id: z.literal('root'),
          component: z.literal(displayComponentName(kind)),
        })])),
      }).strict(),
    }).strict(),
    z.object({
      version,
      updateDataModel: z.object({
        surfaceId,
        path: z.literal('/'),
        value: z.object({
          version: z.literal(1),
          template: z.literal(kind),
          source: z.literal(query.source),
          data: dataset,
        }).strict(),
      }).strict(),
    }).strict(),
  ]));
  const parsed = schema.safeParse(out.messages);
  if (!parsed.success) return;
  const { data } = parsed.data[2].updateDataModel.value;
  if (!validDataset(kind, data) || !withinByteLimit(JSON.stringify(parsed.data[2].updateDataModel.value), maxBytes)) return;
  if (query.source === 'inline' && JSON.stringify(data) !== JSON.stringify(query.data)) return;
  return parsed.data;
}

export type DisplayMessages = NonNullable<ReturnType<typeof parseDisplayResponse>>;
