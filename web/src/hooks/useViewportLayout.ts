import { useEffect, useState } from 'react';

export const NAV_DRAWER_MAX_WIDTH = 768;
export const INSPECTOR_DRAWER_MAX_WIDTH = 960;

export interface ViewportLayout {
  /** 侧栏切换为抽屉模式（<= 768px） */
  isNarrowNav: boolean;
  /** 详情切换为抽屉模式（<= 960px） */
  isNarrowInspector: boolean;
}

function matchesMaxWidth(maxWidth: number): boolean {
  if (typeof window === 'undefined') return false;
  if (typeof window.matchMedia === 'function') {
    return window.matchMedia(`(max-width: ${maxWidth}px)`).matches;
  }
  return window.innerWidth <= maxWidth;
}

function readViewportLayout(): ViewportLayout {
  return {
    isNarrowNav: matchesMaxWidth(NAV_DRAWER_MAX_WIDTH),
    isNarrowInspector: matchesMaxWidth(INSPECTOR_DRAWER_MAX_WIDTH),
  };
}

/**
 * 监听视口宽度变化，保持 JS 抽屉状态与 CSS 响应式断点严格同步。
 */
export function useViewportLayout(): ViewportLayout {
  const [layout, setLayout] = useState<ViewportLayout>(readViewportLayout);

  useEffect(() => {
    const sync = () => {
      const next = readViewportLayout();
      setLayout((prev) =>
        prev.isNarrowNav === next.isNarrowNav && prev.isNarrowInspector === next.isNarrowInspector
          ? prev
          : next,
      );
    };

    window.addEventListener('resize', sync);

    const mqs: MediaQueryList[] = [];
    if (typeof window.matchMedia === 'function') {
      const navMq = window.matchMedia(`(max-width: ${NAV_DRAWER_MAX_WIDTH}px)`);
      const insMq = window.matchMedia(`(max-width: ${INSPECTOR_DRAWER_MAX_WIDTH}px)`);
      mqs.push(navMq, insMq);
      for (const mq of mqs) {
        if (typeof mq.addEventListener === 'function') {
          mq.addEventListener('change', sync);
        } else if (typeof mq.addListener === 'function') {
          mq.addListener(sync);
        }
      }
    }

    sync();

    return () => {
      window.removeEventListener('resize', sync);
      for (const mq of mqs) {
        if (typeof mq.removeEventListener === 'function') {
          mq.removeEventListener('change', sync);
        } else if (typeof mq.removeListener === 'function') {
          mq.removeListener(sync);
        }
      }
    };
  }, []);

  return layout;
}
