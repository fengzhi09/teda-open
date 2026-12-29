import DOMPurify from 'dompurify';

export function diagramSourceAllowed(source: string): boolean {
  return source.length <= 12000 && source.split('\n').length <= 200 &&
    !/(%%\s*\{|^\s*---|\bclick\s|<\/?[a-zA-Z!]|\b(?:https?|file|data|javascript):|@import|\bimage\s*:)/im.test(source);
}

// SVG is only displayed as a data image, never inserted into the active page.
export function safeDiagramImage(svg: string): string {
  if (svg.length > 1_000_000 || /<!DOCTYPE|<!ENTITY/i.test(svg)) throw new Error('diagram too large or unsupported');
  const input = new DOMParser().parseFromString(svg, 'image/svg+xml');
  if (input.querySelector('parsererror') || input.documentElement.localName !== 'svg') throw new Error('invalid svg');
  const clean = DOMPurify.sanitize(svg, {
    USE_PROFILES: { svg: true, svgFilters: true },
    ADD_TAGS: ['use', 'animate', 'animateTransform', 'animateMotion', 'mpath'],
    ADD_ATTR: ['path', 'rotate', 'keyPoints'],
    FORBID_TAGS: ['script', 'foreignObject', 'image', 'a', 'set', 'feImage'],
    FORBID_ATTR: ['xml:base'],
  });
  const doc = new DOMParser().parseFromString(clean, 'image/svg+xml');
  const root = doc.documentElement;
  if (doc.querySelector('parsererror') || root.localName !== 'svg') throw new Error('invalid svg');
  const viewBox = root.getAttribute('viewBox')?.trim().split(/[ ,]+/).map(Number);
  if (viewBox && (viewBox.length !== 4 || !viewBox.every(Number.isFinite) || viewBox[2] <= 0 || viewBox[3] <= 0)) throw new Error('invalid viewBox');
  const dimension = (name: string, fallback: number) => {
    const raw = root.getAttribute(name);
    if (!raw || raw.endsWith('%')) return fallback;
    if (!/^\d+(?:\.\d+)?(?:px)?$/.test(raw)) throw new Error('invalid dimensions');
    return Number.parseFloat(raw);
  };
  const width = viewBox?.[2] ?? dimension('width', 640);
  const height = viewBox?.[3] ?? dimension('height', 360);
  if (width <= 0 || height <= 0 || Math.max(width, height) > 16000 || width * height > 16_000_000) throw new Error('diagram dimensions too large');
  // Normalize intrinsic dimensions, including percentage-sized Mermaid roots.
  root.setAttribute('width', String(width)); root.setAttribute('height', String(height));
  root.setAttribute('xmlns', 'http://www.w3.org/2000/svg');
  const unsafeCss = (value: string, keyframes = false) => {
    let css = value.replace(/\/\*[\s\S]*?\*\//g, '');
    // Only keyframe headers may introduce at-rules; imports, fonts, namespaces,
    // escaped tokens and non-local URLs remain forbidden throughout their bodies.
    if (keyframes) css = css.replace(/@(?:-webkit-)?keyframes\s+[-_a-zA-Z][\w-]*\s*\{/gi, '{');
    return /[\\@]|(?:url|image-set|image|cross-fade|src|paint)\s*\(|(?:https?|data|javascript|file):/i.test(css.replace(/url\(\s*['"]?#[\w-]+['"]?\s*\)/gi, ''));
  };
  const elements = [root, ...root.querySelectorAll('*')];
  if (elements.length > 10000) throw new Error('too many svg elements');
  const animationTargets = /^(?:r|rx|ry|cx|cy|x|y|x1|x2|y1|y2|width|height|d|points|transform|opacity|fill|fill-opacity|stroke|stroke-width|stroke-opacity|stroke-dashoffset)$/;
  for (const element of elements) {
    if (element.namespaceURI !== 'http://www.w3.org/2000/svg') { element.remove(); continue; }
    if (element.localName === 'style' && unsafeCss(element.textContent ?? '', true)) { element.remove(); continue; }
    if (/^animate/i.test(element.localName) && (element.localName !== 'animateMotion' && !animationTargets.test(element.getAttribute('attributeName') ?? '') || [...element.attributes].some(attribute => unsafeCss(attribute.value) || /(?:https?|data|javascript|file):/i.test(attribute.value)))) { element.remove(); continue; }
    for (const attribute of [...element.attributes]) {
      if (/^on/i.test(attribute.name) || attribute.localName === 'href' && !/^#[\w-]+$/.test(attribute.value) || attribute.name === 'style' && unsafeCss(attribute.value) || /url\s*\(/i.test(attribute.value) && unsafeCss(attribute.value)) element.removeAttributeNode(attribute);
    }
  }
  return `data:image/svg+xml,${encodeURIComponent(new XMLSerializer().serializeToString(doc))}`;
}

export async function renderDiagram(source: string, dark: boolean): Promise<string> {
  if (!diagramSourceAllowed(source)) throw new Error('unsupported diagram input');
  const { createMermaid } = await import('mermaid');
  const mermaid = createMermaid();
  mermaid.initialize({ startOnLoad: false, securityLevel: 'strict', theme: dark ? 'dark' : 'default', maxTextSize: 12000, maxEdges: 200 });
  const { svg } = await mermaid.render('teda-diagram', source);
  return safeDiagramImage(svg);
}
