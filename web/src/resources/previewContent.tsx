import { createElement } from 'react';
import type { ReactNode } from 'react';
import type { DefaultTreeAdapterMap } from 'parse5';

const readableTags = new Set('h1 h2 h3 h4 h5 h6 p div span br hr strong b em i u s blockquote pre code ul ol li table thead tbody tfoot tr th td caption dl dt dd sup sub'.split(' '));
const discardTags = new Set('script style template iframe object embed link meta base noscript'.split(' '));
/** Parse outside the browser DOM so source event handlers and resource URLs have no side effects. */
export async function htmlReading(source: string): Promise<ReactNode[]> {
  const { parseFragment } = await import('parse5');
  const fragment = parseFragment(source);
  let count = 0;
  function visit(node: DefaultTreeAdapterMap['childNode'], depth: number): ReactNode {
    if (++count > 20000 || depth > 80) throw new Error('HTML 元素数量超过预览上限。');
    if ('value' in node) return node.value;
    if (!('tagName' in node)) return null;
    const tag = node.tagName;
    if (discardTags.has(tag)) return null;
    if (tag === 'img') return `[图片：${node.attrs.find(attribute => attribute.name === 'alt')?.value || '未加载'}]`;
    const children = node.childNodes.map(child => visit(child, depth + 1));
    return readableTags.has(tag) ? createElement(tag, { key: count }, ...children) : children;
  }
  return fragment.childNodes.map(node => visit(node, 0));
}
export function csvRows(source: string): string[][] {
  const rows: string[][] = []; let row: string[] = [], value = '', quoted = false;
  function field() { if (row.length < 40) row.push(value); value = ''; }
  for (let index = 0; index < source.length && rows.length < 200; index++) {
    const char = source[index];
    if (char === '"') { if (quoted && source[index + 1] === '"') { value += '"'; index++; } else quoted = !quoted; }
    else if (char === ',' && !quoted) field();
    else if ((char === '\n' || char === '\r') && !quoted) { field(); rows.push(row); row = []; if (char === '\r' && source[index + 1] === '\n') index++; }
    else value += char;
  }
  if (rows.length < 200 && (value || row.length)) { field(); rows.push(row); }
  return rows;
}
export function PreviewTable({ rows, rowNumbers }: { rows: string[][]; rowNumbers?: string[] }) {
  const columns = Math.max(0, ...rows.map(row => row.length));
  return <div className="file-preview-table" tabIndex={0} aria-label="表格内容"><table>
    <thead><tr><th scope="col">行</th>{Array.from({ length: columns }, (_, index) => <th scope="col" key={index}>{index < 26 ? String.fromCharCode(65 + index) : `A${String.fromCharCode(65 + index - 26)}`}</th>)}</tr></thead>
    <tbody>{rows.map((row, index) => <tr key={index}><th scope="row">{rowNumbers?.[index] ?? index + 1}</th>{Array.from({ length: columns }, (_, column) => <td key={column}>{row[column] ?? ''}</td>)}</tr>)}</tbody>
  </table></div>;
}
