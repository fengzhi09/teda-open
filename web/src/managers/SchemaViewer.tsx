import { useLayoutEffect, useMemo, useRef, useState, type RefObject } from 'react';
import type { MCPTool } from './protocol';

type Definition = Record<string, unknown>;
const object = (value: unknown): Definition =>
  value && typeof value === 'object' && !Array.isArray(value) ? value as Definition : {};

function fields(schema: Definition, parent = '') {
  const required = Array.isArray(schema.required) ? schema.required : [];
  return Object.entries(object(schema.properties)).map(([name, field]) => {
    const definition = object(field);
    const types = Array.isArray(definition.type) ? definition.type.filter(type => typeof type === 'string').join(' / ')
      : typeof definition.type === 'string' ? definition.type : '';
    const sample = [definition.examples, definition.enum].find((values): values is unknown[] => Array.isArray(values) && values.length > 0)?.[0];
    const example = ['string', 'boolean', 'number'].includes(typeof sample) ? JSON.stringify(sample) : '';
    return { path: parent + name, definition, types, example, required: required.includes(name),
      description: typeof definition.description === 'string' ? definition.description : '' };
  });
}

function FieldList({ rows }: { rows: ReturnType<typeof fields> }) {
  return <ul className="manager-schema-fields">{rows.map(row => <li key={row.path}>
    <div><code>{row.path}</code><span>{row.types || '类型未声明'}</span>
      <span>{row.required ? '必填' : '选填'}</span>{row.example && <span>如 {row.example}</span>}
    </div>
    {row.description && <small>{row.description}</small>}
  </li>)}</ul>;
}

export function SchemaSummary({ label, schema, open }: { label: string; schema?: Definition; open: () => void }) {
  const items = schema && fields(schema);
  return <>
    <h4 className="manager-actions">{label}
      {schema && <button type="button" className="manager-link" onClick={open}>查看{label}定义</button>}
    </h4>
    {!schema ? <p>服务未提供结构定义。</p> : <>
      {typeof schema.description === 'string' && <p>{schema.description}</p>}
      {items?.length ? <FieldList rows={items.sort((a, b) => Number(b.required) - Number(a.required)).slice(0, 6)} />
        : <p>{typeof schema.type === 'string' ? '类型 ' + schema.type : '未声明独立字段。'}</p>}
      {items && items.length > 6 && <small>共 {items.length} 个字段，打开定义可检索全部字段。</small>}
    </>}
  </>;
}

function indexFields(schema: Definition) {
  const rows = fields(schema);
  for (const field of rows) {
    const array = field.definition.type === 'array';
    rows.push(...fields(array ? object(field.definition.items) : field.definition, field.path + (array ? '[].' : '.')));
  }
  return rows;
}

// 保留所有分隔符，复制和下载始终使用同一份完整原文。
// 同时限制单页行数和字符数，避免一条很长的说明占满手机屏幕。
function schemaPages(json: string) {
  const pages: string[] = [];
  const sections: { name: string; page: number }[] = [];
  let text = '';
  let lines = 0;
  const flush = () => { pages.push(text); text = ''; lines = 0; };
  for (const line of json.match(/[^\n]*\n|[^\n]+$/g) ?? []) {
    if (text && (lines === 16 || text.length + line.length > 400)) flush();
    const key = /^  "([^"]+)":/.exec(line);
    if (key) sections.push({ name: key[1], page: pages.length });
    for (const char of line) {
      if (text.length + char.length > 400) flush();
      text += char;
    }
    lines++;
  }
  if (text) flush();
  return { pages, sections };
}

export function SchemaViewer({ tool, kind, heading }: {
  tool: MCPTool; kind: 'input' | 'output'; heading: RefObject<HTMLHeadingElement | null>;
}) {
  const schema = kind === 'input' ? tool.input_schema : tool.output_schema;
  const [query, setQuery] = useState('');
  const [raw, setRaw] = useState(false);
  const [notice, setNotice] = useState('');
  const [page, setPage] = useState(0);
  const pager = useRef<HTMLElement>(null);
  useLayoutEffect(() => {
    if (raw) pager.current?.scrollIntoView?.({ block: 'start' });
  }, [raw, page]);
  const json = JSON.stringify(schema, null, 2) ?? '';
  const { pages, sections } = useMemo(() => schemaPages(json), [json]);
  const last = pages.length - 1;
  if (!schema) return <p>此工具当前未提供定义，请返回查看工具权限。</p>;
  const rows = indexFields(schema).filter(item =>
    [item.path, item.description, item.types].join(' ').toLowerCase().includes(query.trim().toLowerCase()));
  const copy = async () => {
    try { await navigator.clipboard.writeText(json); setNotice('已复制完整定义。'); }
    catch { setNotice('浏览器未允许复制，可下载完整 JSON。'); }
  };
  const download = () => {
    const link = document.createElement('a');
    link.href = URL.createObjectURL(new Blob([json], { type: 'application/json' }));
    link.download = tool.name.replace(/[^a-zA-Z0-9_-]/g, '_') + '-' + kind + '.json';
    link.click();
    setTimeout(() => URL.revokeObjectURL(link.href), 1000);
  };
  return <section className="manager-detail manager-schema" data-raw={raw}>
    <h3 ref={heading} tabIndex={-1}>{tool.title || tool.name} · {kind === 'input' ? '输入参数' : '输出'}定义</h3>
    <div className="manager-control manager-definition-actions">
      <button type="button" className="btn btn-sm" onClick={() => setRaw(!raw)}>{raw ? '返回字段索引' : '查看原始 Schema'}</button>
      <button type="button" className="btn btn-sm" onClick={copy}>复制定义</button>
      <button type="button" className="btn btn-sm" onClick={download}>下载 JSON</button>
      {raw ? <label>定位章节 <select value="" onChange={event => {
        const target = sections[Number(event.target.value)];
        if (target) setPage(target.page);
      }}><option value="" disabled>选择章节</option>
        {sections.map(({ name }, i) => <option key={i} value={i}>{name}</option>)}
      </select></label> : <label>搜索字段 <input type="search" autoComplete="off" value={query}
        onChange={event => setQuery(event.target.value)} /></label>}
      <span role="status">{notice}</span>
    </div>
    {raw ? <>
      {last > 0 && <nav ref={pager} className="manager-schema-pages" aria-label="原始定义翻页">
        <button type="button" className="btn btn-sm" disabled={!page} onClick={() => setPage(0)}>首页</button>
        <button type="button" className="btn btn-sm" disabled={!page} onClick={() => setPage(page - 1)}>上一页</button>
        <output>第 {page + 1} / {pages.length} 页</output>
        <button type="button" className="btn btn-sm" disabled={page === last} onClick={() => setPage(page + 1)}>下一页</button>
        <button type="button" className="btn btn-sm" disabled={page === last} onClick={() => setPage(last)}>末页</button>
      </nav>}
      <pre aria-label={`原始定义第 ${page + 1} 页`}>{pages[page]}</pre>
    </>
      : rows.length ? <FieldList rows={rows} /> : <p>没有匹配的字段。可查看原始 Schema。</p>}
  </section>;
}
