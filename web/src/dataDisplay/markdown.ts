interface FenceNode {
  type: string;
  lang?: string | null;
  position?: { start: { offset?: number }; end: { offset?: number } };
  data?: { hProperties?: Record<string, string> };
}

export function dataDisplayFences() {
  return (tree: { children: FenceNode[] }, file: { value?: unknown }) => {
    const source = String(file.value ?? '');
    let remaining = 6;
    for (const node of tree.children) {
      if (remaining === 0) break;
      if (node.type !== 'code' || node.lang !== 'teda-display') continue;
      const start = node.position?.start.offset;
      const end = node.position?.end.offset;
      if (start === undefined || end === undefined) continue;
      const lines = source.slice(start, end).split(/\r\n?|\n/);
      const fence = /^(`{3,}|~{3,})[ \t]*teda-display[ \t]*$/.exec(lines[0])?.[1];
      const close = /^ {0,3}(`{3,}|~{3,})[ \t]*$/.exec(lines.at(-1) ?? '')?.[1];
      if (!fence || !close || lines.length < 2 || fence[0] !== close[0] || fence.length > close.length) continue;
      remaining--;
      node.data ??= {};
      node.data.hProperties = { ...node.data.hProperties, 'data-display-fence': 'closed' };
    }
  };
}
