export type ResourceTarget = { kind: 'file' | 'url'; target: string };
export type ResourcePart = { text: string; target?: string };
const extensions = 'svg|mmd|mermaid|md|markdown|txt|csv|json|log|html|htm|xml|yaml|yml|pdf|doc|docx|ppt|pptx|xls|xlsx|odt|ods|odp|rtf|png|jpg|jpeg|gif|bmp|webp|avif|mp3|wav|ogg|m4a|flac|mp4|mov|webm|m4v|zip';
const fileEnd = new RegExp(`\\.(?:${extensions})(?::\\d+(?::\\d+)?)?$`, 'i');

export function classifyResource(target: string): ResourceTarget | null {
  if (!target || /[\x00-\x1f]/.test(target)) return null;
  if (/^https?:\/\//i.test(target)) {
    try {
      const url = new URL(target);
      return url.username || url.password ? null : { kind: 'url', target };
    } catch { return null; }
  }
  if (!/^[a-z]:[\\/]/i.test(target) && (/^[a-z][\w+.-]*:/i.test(target) || target.includes('://'))) return null;
  if (!fileEnd.test(target) || /[<>|*?]/.test(target)) return null;
  return { kind: 'file', target };
}

export function inlineResourceTarget(text: string): string | undefined {
  const resource = classifyResource(text);
  if (!resource) return undefined;
  if (resource.kind === 'url') return text;
  if (/[;&|`$]/.test(text)) return undefined;
  // Without an explicit directory prefix, an ASCII word followed by spaces
  // can be a command. Leave that ambiguous code fragment unchanged.
  if (resource.kind === 'file' && !/^(?:\.{1,2}[\\/]|~[\\/]|[\\/]|[a-z]:[\\/])/i.test(text) && /^[a-z][\w.-]*\s/i.test(text)) return undefined;
  if (resource.kind === 'file' && /\s(?:\.{1,2}[\\/]|~[\\/]|[\\/])/.test(text)) return undefined;
  return text;
}

const bracketPairs: Record<string, string> = { ')': '(', ']': '[', '}': '{', '）': '（' };
const openingBrackets = new Set(Object.values(bracketPairs));

function balancedPath(text: string): boolean {
  const opened: string[] = [];
  for (const char of text) {
    if (openingBrackets.has(char)) opened.push(char);
    else if (Object.hasOwn(bracketPairs, char) && opened.pop() !== bracketPairs[char]) return false;
  }
  return opened.length === 0;
}

function scanScheme(text: string, start: number, prefixLength: number, wrapper?: string) {
  const opened: string[] = [];
  const unmatchedClosings = new Set<number>();
  let end = start + prefixLength;
  let wrapped = false;
  for (; end < text.length && !/[\s<>"`“‘「『，。；！？、]/.test(text[end]); end++) {
    const char = text[end];
    if (openingBrackets.has(char)) opened.push(char);
    else if (Object.hasOwn(bracketPairs, char)) {
      const opening = bracketPairs[char];
      if (opened.at(-1) === opening) opened.pop();
      else if (opening === wrapper) { wrapped = true; break; }
      else unmatchedClosings.add(end);
    }
  }
  let targetEnd = end;
  while (targetEnd > start && (unmatchedClosings.has(targetEnd - 1) || /[.,;!?]/.test(text[targetEnd - 1]))) targetEnd--;
  return { target: text.slice(start, targetEnd), end: wrapped ? end + 1 : end, wrapped };
}

function scanUnquotedFiles(text: string): ResourcePart[] {
  // Find endpoints once, then inspect each preceding region once. Do not backtrack
  // over every possible path start in long prose or directory chains.
  const endpoints = new RegExp(`\\.(?:${extensions})(?::\\d+(?::\\d+)?)?(?![\\p{L}\\p{N}_/\\\\%+~([{（-]|\\.[\\p{L}\\p{N}_])`, 'giu');
  const parts: ResourcePart[] = [];
  let processed = 0, cursor = 0;
  for (const match of text.matchAll(endpoints)) {
    const end = match.index! + match[0].length;
    let base = processed, cutPath = false, slashSinceBoundary = false;
    for (let index = processed; index < end; index++) {
      if (/[\\/]/.test(text[index])) slashSinceBoundary = true;
      if (/[\n\r\t<>"，。；！？、：,;!?`]/.test(text[index])) {
        // A new sentence or line starts a new candidate; a quote embedded
        // in a path is ambiguous and must not expose its trailing filename.
        if (/["'`]/.test(text[index]) && slashSinceBoundary) cutPath = true;
        else cutPath = false;
        base = index + 1; slashSinceBoundary = false;
      }
    }
    const segment = text.slice(base, end);
    const prefixes = /(?:^|[\s（([{])((?:\.{1,2}[\\/]|~[\\/]|[\\/]|[a-z]:[\\/]))/giu;
    let offset = -1;
    for (const prefix of segment.matchAll(prefixes)) offset = prefix.index! + prefix[0].length - prefix[1].length;
    if (offset < 0) {
      const slash = segment.search(/[\\/]/);
      const head = slash < 0 ? segment : segment.slice(0, slash);
      offset = 0;
      for (let index = 0; index < head.length; index++) if (/\s/.test(head[index])) offset = index + 1;
    }
    const start = base + offset;
    const target = text.slice(start, end);
    processed = end;
    if (cutPath || !balancedPath(target) || !classifyResource(target)) continue;
    if (start > cursor) parts.push({ text: text.slice(cursor, start) });
    parts.push({ text: target, target });
    cursor = start + target.length;
  }
  if (cursor < text.length) parts.push({ text: text.slice(cursor) });
  return parts;
}

const quotePairs: Record<string, string> = { '`': '`', '"': '"', "'": "'", '“': '”', '‘': '’', '「': '」', '『': '』' };

export function scanResources(text: string): ResourcePart[] {
  const parts: ResourcePart[] = [];
  const schemePrefix = /(?<![a-z0-9_.+-])(?![a-z]:[\\/])(?:[a-z0-9_.+-]+:\/\/|[a-z][a-z0-9+-]*:)/iyu;
  const wrappedResource = /[([{（](?=https?:\/\/|(?:\.{1,2}|~)?[\\/]|[a-z]:[\\/])/iyu;
  let plainStart = 0, index = 0, protectedTail = false;
  const flushText = (end: number) => {
    if (end <= plainStart) return;
    const pending = text.slice(plainStart, end);
    if (protectedTail) parts.push({ text: pending });
    else parts.push(...scanUnquotedFiles(pending));
  };
  while (index < text.length) {
    const opening = text[index];
    const fence = (opening === '`' || opening === '~') && text.slice(index, index + 3) === opening.repeat(3);
    if (fence) {
      let width = 3;
      while (text[index + width] === opening) width++;
      const ending = text.indexOf(opening.repeat(width), index + width);
      const end = ending < 0 ? text.length : ending + width;
      flushText(index);
      parts.push({ text: text.slice(index, end) });
      index = plainStart = end;
      continue;
    }
    if (protectedTail) {
      wrappedResource.lastIndex = index;
      if (/[\s，。；！？、：]/.test(opening) || wrappedResource.test(text)) {
        flushText(index);
        plainStart = index;
        protectedTail = false;
      }
    }
    schemePrefix.lastIndex = index;
    const prefix = schemePrefix.exec(text)?.[0];
    const explicitURL = prefix && /^https?:\/\//i.test(prefix) &&
      (index === plainStart || /\p{Script=Han}/u.test(text[index - 1] ?? ''));
    if (prefix && (!protectedTail || explicitURL)) {
      flushText(index);
      const { target, end, wrapped } = scanScheme(text, index, prefix.length, text[index - 1]);
      if (classifyResource(target)?.kind === 'url') {
        parts.push({ text: target, target });
        const suffix = text.slice(index + target.length, end);
        if (suffix) parts.push({ text: suffix });
      } else parts.push({ text: text.slice(index, end) });
      protectedTail = wrapped;
      index = plainStart = end;
      continue;
    }
    if (!Object.hasOwn(quotePairs, opening)) { index++; continue; }
    if (opening === "'" && /[a-z]/i.test(text[index - 1] ?? '') && /[a-z]/i.test(text[index + 1] ?? '')) { index++; continue; }
    let tokenStart = index;
    while (tokenStart > plainStart && !/[\s，。；！？、：,;!?]/.test(text[tokenStart - 1])) tokenStart--;
    const beforeQuote = text.slice(tokenStart, index);
    const boundary = index === 0 || (protectedTail && index === plainStart) || /[\s，。；！？、：:（([{]/.test(text[index - 1]) ||
      (/\p{Script=Han}/u.test(text[index - 1]) && !/[\\/.%]/.test(beforeQuote));
    let closing = index + 1;
    if (boundary && opening === "'") {
      schemePrefix.lastIndex = closing;
      const quotedPrefix = schemePrefix.exec(text)?.[0];
      if (quotedPrefix) {
        const { target: quoted } = scanScheme(text, closing, quotedPrefix.length, text[index - 1]);
        const lastQuote = quoted.lastIndexOf("'");
        if (lastQuote >= 0 && /^\p{Script=Han}*$/u.test(quoted.slice(lastQuote + 1))) closing += lastQuote;
      }
    }
    while (closing < text.length && text[closing] !== quotePairs[opening] && text[closing] !== '\n') {
      if (text[closing] === '\\') closing++;
      closing++;
    }
    if (text[closing] !== quotePairs[opening]) {
      flushText(tokenStart);
      parts.push({ text: text.slice(tokenStart, closing) });
      index = plainStart = closing;
      continue;
    }
    const continuation = /[a-z0-9_.\\/]/i.test(text[closing + 1] ?? '');
    if (!boundary || continuation) {
      let end = closing + 1;
      while (end < text.length && !/[\s，。；！？、：,;!?]/.test(text[end])) end++;
      flushText(tokenStart);
      parts.push({ text: text.slice(tokenStart, end) });
      index = plainStart = end;
      continue;
    }
    flushText(index);
    const value = text.slice(index + 1, closing);
    const target = inlineResourceTarget(value);
    if (target) parts.push({ text: opening }, { text: value, target }, { text: text[closing] });
    else parts.push({ text: text.slice(index, closing + 1) });
    index = plainStart = closing + 1;
  }
  flushText(text.length);
  return parts;
}

interface MarkdownNode { type: string; value?: string; url?: string; children?: MarkdownNode[]; data?: { hProperties: Record<string, string> }; position?: { start: { offset?: number }; end: { offset?: number } } }
/** Only prose text is decorated. Code, raw evidence and existing link labels remain untouched. */
export function resourceLinksPlugin() {
  return (tree: MarkdownNode, file: { value?: unknown }) => {
    const source = String(file.value ?? '');
    const walk = (node: MarkdownNode) => {
      if (node.type === 'inlineCode') {
        const target = inlineResourceTarget(node.value ?? '');
        if (target) node.data = { hProperties: { 'data-resource-inline-target': target } };
      }
      if (!node.children || ['link', 'image', 'code', 'inlineCode', 'html'].includes(node.type)) return;
      const children: MarkdownNode[] = [];
      let prose: string[] = [];
      const flushProse = () => {
        for (const part of scanResources(prose.join(''))) children.push(part.target
          ? { type: 'link', url: part.target, data: { hProperties: { 'data-resource-target': part.target } }, children: [{ type: 'text', value: part.text }] }
          : { type: 'text', value: part.text });
        prose = [];
      };
      for (const child of node.children) {
        if (child.type === 'text') { prose.push(child.value ?? ''); continue; }
        const raw = child.type === 'link' ? source.slice(child.position?.start.offset, child.position?.end.offset) : '';
        if (/^https?:\/\//i.test(raw)) {
          // GFM autolinks can include sentence punctuation and split off an opening quote.
          prose.push(child.children?.map(item => item.value ?? '').join('') ?? '');
          continue;
        }
        flushProse();
        walk(child);
        children.push(child);
      }
      flushProse();
      node.children = children;
    };
    walk(tree);
  };
}

export function markdownResourceTarget(target: string): string {
  if (classifyResource(target)?.kind !== 'file') return target;
  try { return decodeURI(target); } catch { return target; }
}
