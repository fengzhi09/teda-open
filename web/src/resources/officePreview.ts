export type OfficeSummary = { notes: string[]; sections: { title: string; paragraphs?: string[]; rows?: string[][]; rowNumbers?: string[] }[] };
const MAX_XML = 2 * 1024 * 1024;
const elements = (node: Document | Element, name: string) => Array.from(node.getElementsByTagNameNS('*', name));
const children = (node: Element, name: string) => Array.from(node.children).filter(child => child.localName === name);
function spreadsheetText(node: Element | undefined): string {
  if (!node) return '';
  return Array.from(node.children).map(child => {
    if (child.localName === 't') return child.textContent ?? '';
    if (child.localName === 'r') return children(child, 't').map(text => text.textContent ?? '').join('');
    return '';
  }).join('');
}
function sharedString(value: string, strings: string[]): string {
  const indexText = value.trim();
  if (!/^\d+$/.test(indexText)) return '';
  const index = Number(indexText);
  return Number.isSafeInteger(index) && index < strings.length ? strings[index] : '';
}
function xml(bytes: Uint8Array): Document {
  const source = new TextDecoder('utf-8', { fatal: true }).decode(bytes);
  if (/<!DOCTYPE|<!ENTITY/i.test(source)) throw new Error('文档包含不支持的 XML 声明。');
  const doc = new DOMParser().parseFromString(source, 'application/xml');
  if (doc.querySelector('parsererror') || doc.getElementsByTagName('*').length > 30000) throw new Error('文档损坏或元素数量超过预览上限。');
  return doc;
}
const relationshipId = (node: Element) => node.getAttributeNS('http://schemas.openxmlformats.org/officeDocument/2006/relationships', 'id') || node.getAttributeNS('http://purl.oclc.org/ooxml/officeDocument/relationships', 'id') || node.getAttribute('r:id') || '';
export async function readOfficePreview(bytes: Uint8Array, format: string): Promise<OfficeSummary> {
  if (bytes.length > 16 * 1024 * 1024 || bytes[0] !== 80 || bytes[1] !== 75) throw new Error('Office 文件损坏或超过预览上限。');
  const { unzipSync } = await import('fflate');
  let count = 0, total = 0, selectedBytes = 0;
  const metadata = new Set(['ppt/presentation.xml', 'ppt/_rels/presentation.xml.rels', 'xl/workbook.xml', 'xl/_rels/workbook.xml.rels']);
  const files = unzipSync(bytes, { filter: entry => {
    if (++count > 512 || (total += entry.originalSize) > 32 * 1024 * 1024 || entry.originalSize > 8 * 1024 * 1024) throw new Error('解压内容超过预览上限。');
    if (/vbaProject|vbaData|macros/i.test(entry.name)) throw new Error('含宏的文档不支持预览。');
    if (entry.name.includes('..') || entry.name.startsWith('/') || entry.name.includes('\\')) throw new Error('文档内部路径无效。');
    const selected = metadata.has(entry.name) || entry.name === 'word/document.xml' || /^ppt\/slides\/slide\d+\.xml$/.test(entry.name) || /^xl\/(sharedStrings\.xml|worksheets\/sheet\d+\.xml)$/.test(entry.name);
    if (entry.compression === 0 && entry.size !== entry.originalSize) throw new Error('压缩包长度无效。');
    if (selected && ((selectedBytes += entry.originalSize) > 8 * 1024 * 1024 || entry.originalSize > MAX_XML)) throw new Error('文档内容超过预览上限。');
    return selected;
  } });
  const sections: OfficeSummary['sections'] = [], notes: string[] = [];
  function paragraphs(name: string, title: string) {
    const doc = xml(files[name]);
    const all = elements(doc, 'p');
    if (all.length > 2000) notes.push(`${title}仅显示前 2000 段。`);
    const paragraphs = all.slice(0, 2000).map(p => elements(p, 't').map(t => t.textContent ?? '').join('')).filter(Boolean);
    sections.push({ title, paragraphs });
  }
  function orderedParts(root: 'ppt' | 'xl', metadataName: string, child: string, targetPattern: RegExp): { name: string; title: string }[] {
    const meta = files[`${root}/${metadataName}.xml`], rels = files[`${root}/_rels/${metadataName}.xml.rels`];
    if (meta && rels) {
      const targets = new Map(elements(xml(rels), 'Relationship').filter(rel => rel.getAttribute('TargetMode') !== 'External').map(rel => [rel.getAttribute('Id'), rel.getAttribute('Target') ?? '']));
      return elements(xml(meta), child).map((node, index) => {
        const target = targets.get(relationshipId(node)) ?? '';
        // Only recognized package-local parts are allowed. Relationships never trigger a fetch.
        const local = target.replace(new RegExp(`^/${root}/`), '').replace(/^\.\//, '');
        const name = targetPattern.test(local) ? `${root}/${local}` : '';
        if (!name || !files[name]) throw new Error('文档引用的页面或工作表缺失，无法保证内容顺序。');
        return { name, title: root === 'xl' ? node.getAttribute('name') || `工作表 ${index + 1}` : `幻灯片 ${index + 1}` };
      });
    }
    notes.push(root === 'xl' ? '缺少工作簿索引，按内部文件编号展示。工作表名称与顺序可能不同。' : '缺少演示文稿索引，按内部文件编号展示。幻灯片顺序可能不同。');
    return Object.keys(files).filter(name => targetPattern.test(name.replace(`${root}/`, ''))).sort((a, b) => a.localeCompare(b, undefined, { numeric: true })).map((name, index) => ({ name, title: root === 'xl' ? `工作表 ${index + 1}` : `幻灯片 ${index + 1}` }));
  }
  if (format === 'docx' && files['word/document.xml']) {
    notes.push('只读正文概要，最多 2000 段。不还原分页、版式、图片、页眉页脚或批注。');
    paragraphs('word/document.xml', '正文');
  }
  if (format === 'pptx') {
    notes.push('只读幻灯片文本概要，最多 50 张、每张 2000 段。不还原版式、图片、动画或讲者备注。');
    orderedParts('ppt', 'presentation', 'sldId', /^slides\/slide\d+\.xml$/).slice(0, 50).forEach(part => paragraphs(part.name, part.title));
  }
  if (format === 'xlsx') {
    notes.push('只读单元格概要，最多 20 张表、每表前 200 个有记录的行和 A 至 AN 列。公式仅显示已有缓存值，空缓存保持空白。不加载外部链接、图片或批注。');
    const strings = files['xl/sharedStrings.xml'] ? elements(xml(files['xl/sharedStrings.xml']), 'si').slice(0, 20000).map(spreadsheetText) : [];
    let cellCount = 0;
    for (const part of orderedParts('xl', 'workbook', 'sheet', /^worksheets\/sheet\d+\.xml$/).slice(0, 20)) {
      const sourceRows = elements(xml(files[part.name]), 'row').slice(0, 200);
      const rows = sourceRows.map(row => {
        const values: string[] = [];
        for (const cell of elements(row, 'c').slice(0, 40)) {
          if (++cellCount > 8000) throw new Error('单元格数量超过预览上限。');
          const column = /^[A-Z]+/.exec(cell.getAttribute('r') ?? '')?.[0];
          const index = column ? [...column].reduce((n, char) => n * 26 + char.charCodeAt(0) - 64, 0) - 1 : values.length;
          if (index >= 40) continue;
          const value = children(cell, 'v')[0]?.textContent ?? '';
          values[index] = cell.getAttribute('t') === 's' ? sharedString(value, strings) : cell.getAttribute('t') === 'inlineStr' ? spreadsheetText(children(cell, 'is')[0]) : value;
        }
        return Array.from({ length: values.length }, (_, index) => values[index] ?? '');
      });
      sections.push({ title: part.title, rows, rowNumbers: sourceRows.map((row, index) => row.getAttribute('r') || String(index + 1)) });
    }
  }
  if (!sections.length) throw new Error('未找到可读的 Office 内容，文件可能损坏或格式不符。');
  return { sections, notes };
}
