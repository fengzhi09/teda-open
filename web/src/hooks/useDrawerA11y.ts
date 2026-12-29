import { type RefObject, useEffect, useRef } from 'react';

const FOCUSABLE_SELECTOR = [
  'a[href]',
  'button:not([disabled])',
  'input:not([disabled]):not([type="hidden"])',
  'select:not([disabled])',
  'textarea:not([disabled])',
  'details > summary:first-of-type',
  '[tabindex]:not([tabindex="-1"])',
].join(', ');

function getFocusableElements(container: HTMLElement): HTMLElement[] {
  return Array.from(container.querySelectorAll<HTMLElement>(FOCUSABLE_SELECTOR)).filter(
    (el) => el.tabIndex >= 0 && !el.hasAttribute('disabled') && el.getAttribute('aria-hidden') !== 'true' &&
      !el.closest('[hidden], [inert]') && el.checkVisibility?.({ visibilityProperty: true }) !== false,
  );
}

/**
 * 将 inert 属性与 DOM property 同步到指定容器，确保在所有浏览器与 jsdom 环境中
 * 抽屉弹出时背景区域均不可交互且不可达。
 */
export function useInert(ref: RefObject<HTMLElement | null>, inert: boolean) {
  useEffect(() => {
    const el = ref.current;
    if (!el) return;
    const htmlEl = el as HTMLElement & { inert: boolean };
    if (inert) {
      htmlEl.inert = true;
      el.setAttribute('inert', '');
      el.setAttribute('aria-hidden', 'true');
    } else {
      htmlEl.inert = false;
      el.removeAttribute('inert');
      el.removeAttribute('aria-hidden');
    }
    return () => {
      htmlEl.inert = false;
      el.removeAttribute('inert');
      el.removeAttribute('aria-hidden');
    };
  }, [ref, inert]);
}

export interface UseModalDrawerOptions {
  open: boolean;
  containerRef: RefObject<HTMLElement | null>;
  onClose: () => void;
  restoreFocusRef?: RefObject<HTMLElement | null>;
  /** 存在更高层原生对话框打开时暂停抽屉 Esc 处理，避免同时关闭 */
  suspended?: boolean;
}

/**
 * 窄屏抽屉的无障碍行为封装：
 * - 打开时保存触发焦点并将焦点移入抽屉首控件（优先关闭按钮或首个可聚焦项）；
 * - 打开期间支持 Tab/Shift+Tab 焦点循环和 Esc 键关闭；
 * - 关闭时自动恢复焦点到打开前的触发元素。
 */
export function useModalDrawer({
  open,
  containerRef,
  onClose,
  restoreFocusRef,
  suspended = false,
}: UseModalDrawerOptions) {
  const prevActiveRef = useRef<HTMLElement | null>(null);
  const wasOpenRef = useRef(false);

  useEffect(() => {
    if (open && !wasOpenRef.current) {
      prevActiveRef.current = document.activeElement as HTMLElement | null;
      wasOpenRef.current = true;

      const focusIntoDrawer = () => {
        const container = containerRef.current;
        if (!container) return;
        const focusables = getFocusableElements(container);
        const preferred =
          container.querySelector<HTMLElement>('[data-drawer-initial-focus="true"]') ?? focusables[0];
        if (preferred) {
          preferred.focus();
        } else {
          container.focus();
        }
      };

      // 立即执行一次，保证同步测试与键盘交互即时落焦
      focusIntoDrawer();
    } else if (!open && wasOpenRef.current) {
      wasOpenRef.current = false;
      const target = restoreFocusRef?.current ?? prevActiveRef.current;
      if (target && target.isConnected && !target.hasAttribute('disabled')) {
        target.focus();
      }
      prevActiveRef.current = null;
    }
  }, [open, containerRef, restoreFocusRef]);

  useEffect(() => {
    if (!open || suspended) return;

    const handleKeyDown = (e: KeyboardEvent) => {
      if (e.key === 'Escape') {
        e.preventDefault();
        onClose();
        return;
      }

      if (e.key === 'Tab') {
        const container = containerRef.current;
        if (!container) return;
        const focusables = getFocusableElements(container);
        if (focusables.length === 0) {
          e.preventDefault();
          container.focus();
          return;
        }
        const first = focusables[0];
        const last = focusables[focusables.length - 1];
        const active = document.activeElement as HTMLElement | null;

        if (e.shiftKey) {
          if (!active || active === first || !container.contains(active)) {
            e.preventDefault();
            last.focus();
          }
        } else {
          if (!active || active === last || !container.contains(active)) {
            e.preventDefault();
            first.focus();
          }
        }
      }
    };

    document.addEventListener('keydown', handleKeyDown);
    return () => {
      document.removeEventListener('keydown', handleKeyDown);
    };
  }, [open, suspended, onClose, containerRef]);
}
