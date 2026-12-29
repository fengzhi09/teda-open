const BLOCKS = 'h1,h2,h3,h4,h5,h6,p,li,pre,table';
export type ReadingAnchor = { element: Element; index: number; top: number; parent: HTMLElement };

export function scrollParent(element: HTMLElement): HTMLElement {
  let parent = element.parentElement;
  while (parent) {
    if (/(auto|scroll)/.test(getComputedStyle(parent).overflowY)) return parent;
    parent = parent.parentElement;
  }
  return (document.scrollingElement ?? document.documentElement) as HTMLElement;
}

export function captureReadingAnchor(body: HTMLElement): ReadingAnchor | undefined {
  const parent = scrollParent(body);
  const top = Math.max(body.getBoundingClientRect().top, parent.getBoundingClientRect().top);
  const blocks = [...body.querySelectorAll(BLOCKS)];
  const index = blocks.findIndex(element => element.getBoundingClientRect().bottom > top + 1);
  if (index < 0) return;
  return { element: blocks[index], index, top: blocks[index].getBoundingClientRect().top, parent };
}

export function restoreReadingAnchor(body: HTMLElement, anchor: ReadingAnchor) {
  const element = anchor.element.isConnected ? anchor.element : body.querySelectorAll(BLOCKS)[anchor.index];
  if (element) anchor.parent.scrollTop += element.getBoundingClientRect().top - anchor.top;
}
