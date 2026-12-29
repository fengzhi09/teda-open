import React, { type RefObject, useEffect, useId, useRef } from 'react';
import { CloseOutlined } from '@ant-design/icons';

const openDialogs: HTMLDialogElement[] = [];

function isTopDialog(dialog: HTMLDialogElement): boolean {
  const focusedDialog = document.activeElement?.closest('dialog[open]');
  return openDialogs[openDialogs.length - 1] === dialog &&
    (!focusedDialog || focusedDialog === dialog) &&
    !document.querySelector('[data-dialog-layer="menu"]');
}

let lastNonDialogTrigger: HTMLElement | null = null;

function isFocusableTarget(el: HTMLElement | null): el is HTMLElement {
  return Boolean(
    el &&
      el.isConnected &&
      el !== document.body &&
      el !== document.documentElement &&
      !el.hasAttribute('disabled') &&
      !el.closest('[inert]'),
  );
}

const DIALOG_FOCUSABLE_SELECTOR = [
  'a[href]',
  'button:not([disabled])',
  'input:not([disabled]):not([type="hidden"])',
  'select:not([disabled])',
  'textarea:not([disabled])',
  'details > summary:first-of-type',
  '[tabindex]:not([tabindex="-1"])',
].join(', ');

function getDialogFocusables(container: HTMLElement): HTMLElement[] {
  return Array.from(container.querySelectorAll<HTMLElement>(DIALOG_FOCUSABLE_SELECTOR)).filter(
    (el) => !el.hasAttribute('disabled') && el.getAttribute('aria-hidden') !== 'true' &&
      !el.closest('[hidden]') && el.checkVisibility?.({ visibilityProperty: true }) !== false,
  );
}

export interface NativeDialogProps {
  open: boolean;
  title: string;
  leading?: React.ReactNode;
  onClose: () => void;
  children: React.ReactNode;
  footer?: React.ReactNode;
  size?: 'default' | 'wide';
  className?: string;
  closeLabel?: string;
  closeDisabled?: boolean;
  /** 若原触发按钮在弹窗关闭时已卸载（如启动任务后切至新目标），回退到此焦点元素避免焦点落空 */
  fallbackFocusRef?: RefObject<HTMLElement | null>;
  initialFocusRef?: RefObject<HTMLElement | null>;
}

/**
 * 原生 <dialog> 模态对话框：
 * - 使用 showModal() 打开，浏览器自动将外部设为 inert 并支持 Esc 只关闭；
 * - 在 jsdom 与浏览器中均提供 Esc 关闭、Tab 焦点循环与安全默认焦点；
 * - 始终提供可见中文关闭按钮，accessible name 与可见文字一致；
 * - 关闭时自动恢复焦点到打开前的触发元素；互斥切换至另一对话框时不抢夺新对话框焦点。
 */
export function NativeDialog({
  open,
  title,
  leading,
  onClose,
  children,
  footer,
  size = 'default',
  className,
  closeLabel = '关闭',
  closeDisabled = false,
  fallbackFocusRef,
  initialFocusRef,
}: NativeDialogProps) {
  const dialogRef = useRef<HTMLDialogElement | null>(null);
  const triggerRef = useRef<HTMLElement | null>(null);
  const wasOpenRef = useRef(false);
  const titleId = useId();

  useEffect(() => {
    const dialog = dialogRef.current;
    if (!dialog) return;

    const isDialogOpen = Boolean(dialog.open) || dialog.hasAttribute('open');

    if (open && !wasOpenRef.current) {
      wasOpenRef.current = true;
      const activeEl = document.activeElement as HTMLElement | null;
      const activeIsOutsideDialog = Boolean(
        isFocusableTarget(activeEl) && !activeEl.closest('dialog'),
      );
      if (isFocusableTarget(activeEl) && !dialog.contains(activeEl)) {
        triggerRef.current = activeEl;
        if (activeIsOutsideDialog) lastNonDialogTrigger = activeEl;
      } else if (isFocusableTarget(lastNonDialogTrigger)) {
        triggerRef.current = lastNonDialogTrigger;
      } else {
        triggerRef.current = activeEl;
      }

      if (!isDialogOpen) {
        if (typeof dialog.showModal === 'function') {
          dialog.showModal();
        } else {
          dialog.setAttribute('open', 'true');
        }
      }
      const focusables = getDialogFocusables(dialog);
      const initial = initialFocusRef?.current;
      const preferred =
        (initial && dialog.contains(initial) && focusables.includes(initial) && !initial.hasAttribute('disabled')
          ? initial
          : null) ??
        dialog.querySelector<HTMLElement>('[data-dialog-initial-focus="true"]') ??
        focusables[0];
      if (preferred && !preferred.hasAttribute('disabled')) {
        preferred.focus();
      } else {
        dialog.focus();
      }
    } else if (!open && wasOpenRef.current) {
      wasOpenRef.current = false;
      if (isDialogOpen) {
        if (typeof dialog.close === 'function') {
          dialog.close();
        } else {
          dialog.removeAttribute('open');
        }
      }
      const activeEl = document.activeElement as HTMLElement | null;
      const anotherOpenDialog = activeEl?.closest('dialog[open]') ?? null;
      const focusInAnotherOpenDialog = Boolean(
        anotherOpenDialog && anotherOpenDialog !== dialog && !dialog.contains(activeEl),
      );
      const trigger = triggerRef.current;
      triggerRef.current = null;

      if (!focusInAnotherOpenDialog) {
        if (isFocusableTarget(trigger)) {
          trigger.focus();
        }
        // 响应式布局可能已折叠触发按钮，仍在 DOM 的按钮也可能无法接收焦点。
        if (document.activeElement !== trigger && isFocusableTarget(fallbackFocusRef?.current ?? null)) {
          fallbackFocusRef?.current?.focus();
        }
        if (!document.querySelector('dialog[open]')) {
          lastNonDialogTrigger = null;
        }
      }
    }
  }, [open, fallbackFocusRef]);

  useEffect(() => {
    const dialog = dialogRef.current;
    if (!open || !dialog) return;
    openDialogs.push(dialog);
    return () => {
      const index = openDialogs.indexOf(dialog);
      if (index >= 0) openDialogs.splice(index, 1);
    };
  }, [open]);

  useEffect(() => {
    const dialog = dialogRef.current;
    if (!dialog) return;
    const handleCancel = (e: Event) => {
      e.preventDefault();
      if (!closeDisabled && isTopDialog(dialog)) onClose();
    };
    dialog.addEventListener('cancel', handleCancel);
    return () => {
      dialog.removeEventListener('cancel', handleCancel);
    };
  }, [closeDisabled, onClose]);

  useEffect(() => {
    if (!open) return;

    const handleKeyDown = (e: KeyboardEvent) => {
      const dialog = dialogRef.current;
      if (!dialog || (!dialog.open && !dialog.hasAttribute('open')) || !isTopDialog(dialog)) return;

      if (e.key === 'Escape') {
        e.preventDefault();
        e.stopPropagation();
        e.stopImmediatePropagation();
        if (!closeDisabled) onClose();
        return;
      }

      if (e.key === 'Tab') {
        const focusables = getDialogFocusables(dialog);
        if (focusables.length === 0) {
          e.preventDefault();
          dialog.focus();
          return;
        }
        const first = focusables[0];
        const last = focusables[focusables.length - 1];
        const active = document.activeElement as HTMLElement | null;

        if (e.shiftKey) {
          if (!active || active === first || !dialog.contains(active)) {
            e.preventDefault();
            last.focus();
          }
        } else if (!active || active === last || !dialog.contains(active)) {
          e.preventDefault();
          first.focus();
        }
      }
    };

    document.addEventListener('keydown', handleKeyDown, true);
    return () => {
      document.removeEventListener('keydown', handleKeyDown, true);
    };
  }, [open, closeDisabled, onClose]);

  const dialogClassName = ['native-dialog', size === 'wide' && 'native-dialog-wide', className].filter(Boolean).join(' ');

  if (!open) {
    return <dialog ref={dialogRef} className={dialogClassName} aria-label={title} />;
  }

  return (
    <dialog ref={dialogRef} className={dialogClassName} aria-labelledby={titleId} tabIndex={-1}>
      <div className="dialog-head">
        {leading}
        <h2 id={titleId}>{title}</h2>
        <button
          type="button"
          className="btn btn-ghost btn-sm"
          onClick={onClose}
          disabled={closeDisabled}
          data-dialog-initial-focus="true"
        >
          <CloseOutlined aria-hidden="true" />
          <span>{closeLabel}</span>
        </button>
      </div>
      <div className="dialog-body">{children}</div>
      {footer ? <div className="dialog-foot">{footer}</div> : null}
    </dialog>
  );
}
