import { type RefObject, useCallback } from 'react';
import { createPortal } from 'react-dom';
import { NativeDialog } from '../components/NativeDialog';
import type { PresalesController } from './usePresalesController';
import {
  PresalesStoreWorkspace,
  type PresalesWorkspaceTab,
} from './PresalesStoreWorkspace';

export interface PresalesStoreDialogProps {
  open: boolean;
  controller: PresalesController;
  initialTab?: PresalesWorkspaceTab;
  onClose: () => void;
  fallbackFocusRef?: RefObject<HTMLElement | null>;
}

/**
 * B16 T61 单店客服资料管理模态对话框入口（基于 NativeDialog）。
 * - 可从 InspectorPanel（无任何目标也能进入）或未来 T62 客服目标页按需唤起；
 * - 具备可见中文关闭按钮、Esc 仅关闭、Tab 焦点循环与关闭后焦点恢复；
 * - 关闭弹窗绝不视作同意，自动清除未提交勾选态，同时保留表单草稿与待核查原命令。
 */
export function PresalesStoreDialog({
  open,
  controller,
  initialTab = 'status',
  onClose,
  fallbackFocusRef,
}: PresalesStoreDialogProps) {
  const handleClose = useCallback(() => {
    controller.resetTransientConsentsOnClose();
    onClose();
  }, [controller, onClose]);

  return createPortal(
    <NativeDialog
      open={open}
      title="客服门店资料管理"
      size="wide"
      closeLabel="关闭"
      onClose={handleClose}
      fallbackFocusRef={fallbackFocusRef}
      footer={
        <div className="ps-dialog-footer">
          <span className="field-help">
            关闭弹窗不视作同意，也不会触发发布、切店或撤权。
          </span>
          <button type="button" className="btn btn-sm" onClick={handleClose}>
            关闭窗口
          </button>
        </div>
      }
    >
      {open ? (
        <PresalesStoreWorkspace
          key={initialTab}
          controller={controller}
          initialTab={initialTab}
          inDialog
        />
      ) : null}
    </NativeDialog>,
    // 弹层挂到 document.body：不嵌在详情区 <section> 内，避免详情区状态文案与弹窗内
    // 店铺列表重复匹配，也保证与窄屏详情抽屉（原生 dialog）互为独立顶层弹层。
    document.body,
  );
}
