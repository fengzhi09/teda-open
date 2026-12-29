import { useCallback, useEffect, useState } from 'react';
import {
  CloudUploadOutlined,
  ExclamationCircleOutlined,
  ReloadOutlined,
  ShopOutlined,
  SlidersOutlined,
} from '@ant-design/icons';
import type { TedaWebClient } from '../api/client';
import type { CapabilitiesOut, PresalesStatusOut } from '../api/types';
import {
  type PresalesMutationEvent,
  usePresalesController,
} from './usePresalesController';
import { PresalesStoreDialog } from './PresalesStoreDialog';
import type { PresalesWorkspaceTab } from './PresalesStoreWorkspace';
import './presales.css';

export interface PresalesInspectorSectionProps {
  client: TedaWebClient;
  instanceId: string;
  capabilities: CapabilitiesOut | null;
  onInstanceMismatch?: (observedInstanceId: string) => void;
  onPresalesChanged?: (event: PresalesMutationEvent) => void;
  onStatusChange?: (status: PresalesStatusOut) => void;
  onDialogOpenChange?: (open: boolean) => void;
  pollIntervalMs?: number;
}

/**
 * 挂载在工作台 InspectorPanel 内的「客服门店资料」独立入口分区（B16 T61）。
 * 不依赖已创建的议题或目标：新用户零历史、未建任何 Goal 也可直接查看状态、
 * 浏览受控目录候选、只读预检、确认发布、多店切换与撤销授权。
 */
export function PresalesInspectorSection({
  client,
  instanceId,
  capabilities,
  onInstanceMismatch,
  onPresalesChanged,
  onStatusChange,
  onDialogOpenChange,
  pollIntervalMs = 0,
}: PresalesInspectorSectionProps) {
  const [dialogOpen, setDialogOpen] = useState(false);
  const [dialogTab, setDialogTab] = useState<PresalesWorkspaceTab>('status');

  const controller = usePresalesController({
    client,
    sessionInstanceId: instanceId,
    capabilities,
    pollIntervalMs,
    pollEnabled: dialogOpen,
    onStatusChange,
    onMaterialsMutated: onPresalesChanged,
    onInstanceMismatch,
  });

  const setDialogState = useCallback(
    (nextOpen: boolean, nextTab?: PresalesWorkspaceTab) => {
      if (nextTab) {
        setDialogTab(nextTab);
      }
      setDialogOpen(nextOpen);
      onDialogOpenChange?.(nextOpen);
    },
    [onDialogOpenChange],
  );

  // 卸载或会话失效时确保关闭弹窗并通知宿主解除弹层占用态
  useEffect(() => {
    const unsubscribe = client.subscribeSessionExpired(() => {
      setDialogOpen(false);
      onDialogOpenChange?.(false);
    });
    return () => {
      unsubscribe();
      onDialogOpenChange?.(false);
    };
  }, [client, onDialogOpenChange]);

  return <>
    <StoreSummary controller={controller} capabilities={capabilities} setDialogState={setDialogState} />
    <PresalesStoreDialog open={dialogOpen} controller={controller} initialTab={dialogTab} onClose={() => setDialogState(false)} />
  </>;
}

export function StoreSummary({ controller, capabilities, setDialogState }: {
  controller: ReturnType<typeof usePresalesController>;
  capabilities: CapabilitiesOut | null;
  setDialogState: (open: boolean, tab: PresalesWorkspaceTab) => void;
}) {
  const {
    availability,
    status,
    statusLoading,
    statusError,
    displayState,
    uncertainCommand,
    refreshStatus,
  } = controller;

  const publishedCount = status?.published_stores?.length ?? 0;
  const rootCount = status?.roots?.length ?? capabilities?.presales?.root_count ?? 0;

  return (
    <section
      id="workbench-presales-section"
      className="inspector-section"
      aria-label="客服门店资料"
    >
      <div className="inspector-section-head">
        <h3>
          <ShopOutlined aria-hidden="true" />
          <span>客服门店资料</span>
        </h3>
        <span className={`ps-badge ${displayState.badgeTone}`}>{displayState.badgeLabel}</span>
      </div>

      <div className="ps-inspector-summary">
        <div className="ps-inspector-headline">{displayState.headline}</div>
        <div className="ps-inspector-detail">{displayState.detail}</div>

        {displayState.noDemoFallbackNote ? (
          <div className="status-banner warn" role="status" aria-live="polite">
            {displayState.noDemoFallbackNote}
          </div>
        ) : null}

        {status ? (
          <div className="prop-list">
            <div className="prop-item inline">
              <span className="prop-label">已发布店铺</span>
              <span className="prop-value">{publishedCount} 个</span>
            </div>
            <div className="prop-item inline">
              <span className="prop-label">受控资料根</span>
              <span className="prop-value">{rootCount} 个</span>
            </div>
            {status.current?.brands?.length ? (
              <div className="prop-item inline">
                <span className="prop-label">当前授权品牌</span>
                <span className="prop-value">{status.current.brands.join('、')}</span>
              </div>
            ) : null}
          </div>
        ) : null}

        {statusError ? (
          <div className="status-banner error" role="alert" aria-live="assertive">
            {statusError}
          </div>
        ) : null}

        {uncertainCommand ? (
          <div className="status-banner warn" role="alert" aria-live="assertive">
            <div>
              <ExclamationCircleOutlined aria-hidden="true" />{' '}
              <strong>{uncertainCommand.actionLabel}回执待核查</strong>（
              <span className="mono">{uncertainCommand.commandId}</span>）
            </div>
            <div style={{ marginTop: 6 }}>
              <button
                type="button"
                className="btn btn-sm btn-primary"
                onClick={() => setDialogState(true, 'status')}
              >
                打开核查原命令
              </button>
            </div>
          </div>
        ) : null}

        {availability.protocolSupported ? (
          <div className="ps-btn-row">
            <button
              type="button"
              className="btn btn-sm btn-primary"
              onClick={() => setDialogState(true, 'status')}
            >
              <SlidersOutlined aria-hidden="true" />
              <span>管理门店资料</span>
            </button>
            {availability.funcs.preflight && status?.writable ? (
              <button
                type="button"
                className="btn btn-sm"
                onClick={() => setDialogState(true, 'import')}
              >
                <CloudUploadOutlined aria-hidden="true" />
                <span>预检导入资料</span>
              </button>
            ) : null}
            <button
              type="button"
              className="btn btn-sm btn-ghost"
              disabled={statusLoading}
              onClick={() => void refreshStatus()}
            >
              <ReloadOutlined aria-hidden="true" />
              <span>{statusLoading ? '核验中...' : '重检资料状态'}</span>
            </button>
          </div>
        ) : (
          <div className="field-help">{availability.unavailableReason}</div>
        )}
      </div>

    </section>
  );
}
