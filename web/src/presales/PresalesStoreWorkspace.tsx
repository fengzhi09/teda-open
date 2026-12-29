import { useEffect, useId, useRef, useState } from 'react';
import {
  CheckCircleOutlined,
  CloudUploadOutlined,
  ExclamationCircleOutlined,
  FolderOpenOutlined,
  ReloadOutlined,
  SafetyCertificateOutlined,
  ShopOutlined,
  StopOutlined,
  SwapOutlined,
} from '@ant-design/icons';
import type { PresalesStoreVersionOut } from '../api/types';
import type { PresalesController } from './usePresalesController';
import {
  formatBytes,
  formatDateTime,
  rootKindLabel,
  shortDigest,
  toPresalesUserNotice,
} from './presalesUtils';
import './presales.css';

export type PresalesWorkspaceTab = 'status' | 'import';

export interface PresalesStoreWorkspaceProps {
  controller: PresalesController;
  initialTab?: PresalesWorkspaceTab;
  /** 置于弹窗内部时启用弹层滚动高度约束；作为独立页面直接挂载时为 false */
  inDialog?: boolean;
}

function isSameActiveFormal(
  status: PresalesController['status'],
  ver: PresalesStoreVersionOut,
): boolean {
  return Boolean(
    status &&
      status.mode === 'formal' &&
      status.available &&
      status.active_store === ver.store &&
      status.active_team === ver.team &&
      status.current?.revision === ver.revision &&
      status.current?.source_digest === ver.source_digest,
  );
}

/**
 * B16 T61 单店客服资料管理独立视图组件（不依赖已建 Goal，可直接嵌入弹窗或独立页面，供 T62 复用）。
 * 严格遵循：先选受信目录只读预检 -> 展示版本/规模/异常/受影响建议 -> 用户明确确认后发布/切换/撤销；
 * 预检不切换；不可用绝不回退演示；丢回执保留原 command_id 供复核；跨终端刷新保留表单编辑。
 */
export function PresalesStoreWorkspace({
  controller,
  initialTab = 'status',
  inDialog = false,
}: PresalesStoreWorkspaceProps) {
  const [activeTab, setActiveTab] = useState<PresalesWorkspaceTab>(initialTab);
  const idPrefix = useId();

  const {
    availability,
    status,
    statusLoading,
    statusError,
    lastRefreshedAt,
    displayState,
    currentLoading,
    currentCheck,
    form,
    selectRootAndCandidate,
    preflightLoading,
    preflightError,
    frozenPreflight,
    preflightImpacts,
    publishability,
    publishConfirmed,
    setPublishConfirmed,
    confirmMode,
    confirmBindingValidation,
    actionConfirmed,
    setActionConfirmed,
    demoSyntheticConfirmed,
    setDemoSyntheticConfirmed,
    revokeStoreWide,
    setRevokeStoreWide,
    writeSubmitting,
    actionError,
    actionNotice,
    uncertainCommand,
    verifyingUncertain,
    replayingUncertain,
    refreshStatus,
    verifyCurrent,
    runPreflight,
    submitPublish,
    openSelectFormalConfirm,
    openSelectDemoConfirm,
    openSelectNoneConfirm,
    openRevokeConfirm,
    cancelConfirmMode,
    submitConfirmedModeAction,
    verifyUncertainReadOnly,
    replayUncertainCommand,
    dismissUncertainCommand,
  } = controller;

  const roots = status?.roots ?? [];
  const publishedStores = status?.published_stores ?? [];
  const selectedRoot = roots.find((r) => r.root_ref === form.rootRef) ?? null;
  const rootMissingFromLatest = Boolean(form.rootRef && status && !selectedRoot);
  const writable = Boolean(status?.writable);
  const suiteAuthorized = Boolean(status?.suite_authorized);

  const statusTabId = `${idPrefix}-tab-status`;
  const importTabId = `${idPrefix}-tab-import`;
  const statusPanelId = `${idPrefix}-panel-status`;
  const importPanelId = `${idPrefix}-panel-import`;

  const [pendingDirectory, setPendingDirectory] = useState<typeof form | null>(null);
  const composing = useRef(false);
  const report = useRef<HTMLElement>(null);
  const selectedInput = useRef<HTMLInputElement>(null);
  const focusOnResult = useRef(false);
  const canInspect = writable && suiteAuthorized && availability.funcs.preflight && !writeSubmitting;
  const canConfirm = canInspect && selectedRoot && availability.funcs.publish && publishability.canPublish;
  const inspect = (directory: typeof form) => {
    setPendingDirectory(null);
    focusOnResult.current = true;
    void runPreflight(directory);
  };

  useEffect(() => {
    if (frozenPreflight && focusOnResult.current) report.current?.focus();
  }, [frozenPreflight]);

  useEffect(() => {
    if (!pendingDirectory || pendingDirectory !== form) return;
    if (!canInspect || activeTab !== 'import') {
      setPendingDirectory(null);
      return;
    }
    const timer = window.setTimeout(() => {
      setPendingDirectory(null);
      void runPreflight(pendingDirectory);
    }, 750);
    return () => window.clearTimeout(timer);
  }, [activeTab, canInspect, form, pendingDirectory, runPreflight]);

  return (
    <div
      className={`ps-workspace${inDialog ? ' ps-workspace-in-dialog' : ''}`}
      data-testid="presales-store-workspace"
    >
      {/* 1. 丢回执待核查原命令横幅（跨标签恒可见，防止重复发布或盲重发） */}
      {uncertainCommand ? (
        <section
          className="ps-card is-warn"
          role="alert"
          aria-live="assertive"
          aria-label="待核查原命令回执"
        >
          <div className="ps-card-head">
            <h3 className="ps-card-title">
              <ExclamationCircleOutlined aria-hidden="true" />
              <span>{uncertainCommand.actionLabel}回执未确认（已禁止自动重发）</span>
            </h3>
            <span className="ps-badge mono">{uncertainCommand.commandId}</span>
          </div>
          <div className="ps-inspector-detail">
            目标：{uncertainCommand.summary}。原因：{uncertainCommand.errorMessage}
          </div>
          {uncertainCommand.verifiedSummary ? (
            <div className="ps-inspector-detail" role="status" aria-live="polite">
              <strong>{uncertainCommand.verifiedSummary}</strong>
            </div>
          ) : null}
          <div className="ps-btn-row">
            <button
              type="button"
              className="btn btn-sm btn-primary"
              disabled={replayingUncertain || writeSubmitting}
              onClick={() => void replayUncertainCommand()}
            >
              <SafetyCertificateOutlined aria-hidden="true" />
              <span>{replayingUncertain ? '核查原命令中...' : '用原命令复核回执'}</span>
            </button>
            <button
              type="button"
              className="btn btn-sm btn-soft"
              disabled={verifyingUncertain || replayingUncertain}
              onClick={() => void verifyUncertainReadOnly()}
            >
              <ReloadOutlined aria-hidden="true" />
              <span>{verifyingUncertain ? '只读核对中...' : '只读核对最新状态'}</span>
            </button>
            <button
              type="button"
              className="btn btn-sm btn-ghost"
              disabled={replayingUncertain}
              onClick={dismissUncertainCommand}
            >
              关闭此提示
            </button>
          </div>
        </section>
      ) : null}

      {/* 2. 全局实时错误与状态回执提示 */}
      {statusError ? (
        <div className="status-banner error" role="alert" aria-live="assertive">
          {statusError}
        </div>
      ) : null}

      {actionError ? (
        <div className="status-banner error" role="alert" aria-live="assertive">
          {actionError}
        </div>
      ) : null}

      {actionNotice ? (
        <div className="status-banner" role="status" aria-live="polite">
          {actionNotice}
        </div>
      ) : null}

      {/* 3. 分区导航 */}
      <div
        className="ps-tabs"
        role="tablist"
        aria-label="客服门店资料分区"
        onKeyDown={(e) => {
          if (e.key === 'ArrowRight' || e.key === 'ArrowLeft') {
            e.preventDefault();
            const next: PresalesWorkspaceTab = activeTab === 'status' ? 'import' : 'status';
            setActiveTab(next);
            const nextEl = document.getElementById(next === 'status' ? statusTabId : importTabId);
            nextEl?.focus();
          }
        }}
      >
        <button
          id={statusTabId}
          type="button"
          role="tab"
          aria-selected={activeTab === 'status'}
          aria-controls={statusPanelId}
          tabIndex={activeTab === 'status' ? 0 : -1}
          className="ps-tab-btn"
          onClick={() => setActiveTab('status')}
        >
          <ShopOutlined aria-hidden="true" />
          <span>当前状态与切店撤权</span>
        </button>
        <button
          id={importTabId}
          type="button"
          role="tab"
          aria-selected={activeTab === 'import'}
          aria-controls={importPanelId}
          tabIndex={activeTab === 'import' ? 0 : -1}
          className="ps-tab-btn"
          onClick={() => setActiveTab('import')}
        >
          <CloudUploadOutlined aria-hidden="true" />
          <span>受信目录预检与发布</span>
          {frozenPreflight ? <span className="ps-badge accent">已预检</span> : null}
        </button>
      </div>

      {/* 4. 标签页一：当前状态、实时重检、切换与撤权 */}
      <div
        id={statusPanelId}
        role="tabpanel"
        aria-labelledby={statusTabId}
        hidden={activeTab !== 'status'}
      >
        {activeTab === 'status' ? (
          <div className="ps-workspace">
            {status?.mode === 'demo' && <details className="ps-card">
              <summary>查看合成演示样例（只读）</summary>
              <p>示例顾客问「250 元以内有通勤裙吗？」</p>
              <p>演练时先核对总预算或单件预算，再检查在售状态与库存。示例不生成正式顾客草稿。</p>
            </details>}
            {/* 当前生效状态总览 */}
            <section
              className={`ps-card${
                displayState.badgeTone === 'danger'
                  ? ' is-danger'
                  : displayState.badgeTone === 'warn'
                    ? ' is-warn'
                    : displayState.badgeTone === 'accent'
                      ? ' is-accent'
                      : ''
              }`}
              aria-label="当前工作区单店资料状态"
            >
              <div className="ps-card-head">
                <h3 className="ps-card-title">
                  <ShopOutlined aria-hidden="true" />
                  <span>当前资料状态</span>
                </h3>
                <span className={`ps-badge ${displayState.badgeTone}`}>
                  {displayState.badgeLabel}
                </span>
              </div>

              <div className="ps-inspector-headline">{displayState.headline}</div>
              <div className="ps-inspector-detail">{displayState.detail}</div>

              {displayState.noDemoFallbackNote ? (
                <div className="ps-inspector-detail" role="status" aria-live="polite">
                  <strong>安全保障：</strong>
                  {displayState.noDemoFallbackNote}
                </div>
              ) : null}

              {status ? (
                <div className="ps-meta-grid">
                  <div className="ps-meta-item">
                    <span className="ps-meta-label">工作区</span>
                    <span className="ps-meta-value">
                      {status.workspace.label || status.workspace.workspace_id}
                    </span>
                  </div>
                  <div className="ps-meta-item">
                    <span className="ps-meta-label">写权限与套件授权</span>
                    <span className="ps-meta-value">
                      {status.writable ? '允许变更' : '只读工作区'} ·{' '}
                      {status.suite_authorized ? '客服套件已授权' : '客服套件未授权'}
                    </span>
                  </div>
                  <div className="ps-meta-item">
                    <span className="ps-meta-label">当前店铺 / 团队</span>
                    <span className="ps-meta-value">
                      {status.current
                        ? `${status.current.store} / ${status.current.team}`
                        : status.active_store || status.active_team
                          ? `${status.active_store || '-'} / ${status.active_team || '-'}`
                          : '未绑定'}
                    </span>
                  </div>
                  <div className="ps-meta-item">
                    <span className="ps-meta-label">授权品牌与币种</span>
                    <span className="ps-meta-value">
                      {status.current?.brands?.length
                        ? `${status.current.brands.join('、')} · ${status.current.currency || '-'}`
                        : status.materials?.brands?.length
                          ? `${status.materials.brands.join('、')} · ${status.materials.currency || '-'}`
                          : '-'}
                    </span>
                  </div>
                  <div className="ps-meta-item">
                    <span className="ps-meta-label">生效版本与摘要</span>
                    <span
                      className="ps-meta-value mono"
                      title={status.current?.source_digest || status.materials?.source_digest || ''}
                    >
                      {status.current
                        ? `v${status.current.revision} · ${shortDigest(status.current.source_digest)}`
                        : status.materials?.revision
                          ? `${status.materials.revision}`
                          : '-'}
                    </span>
                  </div>
                  <div className="ps-meta-item">
                    <span className="ps-meta-label">有效期至 / 最近核验</span>
                    <span className="ps-meta-value">
                      {status.current?.expires_at ? formatDateTime(status.current.expires_at) : '-'}{' '}
                      {lastRefreshedAt ? `（已刷新）` : ''}
                    </span>
                  </div>
                </div>
              ) : null}

              {status?.unresolved?.length ? (
                <ul className="ps-impact-list">
                  {status.unresolved
                    .map((item) => toPresalesUserNotice(item))
                    .filter((item): item is string => Boolean(item))
                    .map((item, idx) => (
                      <li key={idx} className="ps-impact-item">
                        {item}
                      </li>
                    ))}
                </ul>
              ) : null}

              <div className="ps-btn-row">
                <button
                  type="button"
                  className="btn btn-sm"
                  disabled={!availability.funcs.status || statusLoading}
                  onClick={() => void refreshStatus()}
                >
                  <ReloadOutlined aria-hidden="true" />
                  <span>{statusLoading ? '重检中...' : '重检资料状态'}</span>
                </button>
                {availability.funcs.current ? (
                  <button
                    type="button"
                    className="btn btn-sm"
                    disabled={currentLoading || !status}
                    onClick={() => void verifyCurrent()}
                  >
                    <CheckCircleOutlined aria-hidden="true" />
                    <span>{currentLoading ? '核验中...' : '实时核验当前版本'}</span>
                  </button>
                ) : null}
                {availability.funcs.preflight && writable ? (
                  <button
                    type="button"
                    className="btn btn-sm btn-primary"
                    onClick={() => setActiveTab('import')}
                  >
                    <CloudUploadOutlined aria-hidden="true" />
                    <span>去预检导入新资料</span>
                  </button>
                ) : null}
              </div>

              {currentCheck ? (
                <div
                  className={`status-banner${currentCheck.error ? ' error' : ''}`}
                  role={currentCheck.error ? 'alert' : 'status'}
                  aria-live={currentCheck.error ? 'assertive' : 'polite'}
                >
                  {currentCheck.error ? (
                    <>
                      <strong>实时核验失败（{currentCheck.scopeLabel}）：</strong>
                      {currentCheck.error}
                    </>
                  ) : currentCheck.out ? (
                    <>
                      <strong>实时核验通过（{currentCheck.scopeLabel}）：</strong>
                      店铺 {currentCheck.out.version.store} / 团队 {currentCheck.out.version.team} ·
                      v{currentCheck.out.version.revision} · 品牌{' '}
                      {currentCheck.out.version.brands.join('、')} · 摘要{' '}
                      <span className="mono" title={currentCheck.out.version.source_digest}>
                        {shortDigest(currentCheck.out.version.source_digest)}
                      </span>{' '}
                      · 有效期至 {formatDateTime(currentCheck.out.version.expires_at)}
                    </>
                  ) : null}
                </div>
              ) : null}
            </section>

            {/* 显式二次确认区（切店 / 合成演示 / 清空选择 / 撤权） */}
            {confirmMode.kind !== 'none' ? (
              <section
                className={`ps-card${confirmMode.kind === 'revoke' ? ' is-danger' : ' is-warn'}`}
                aria-label="资料变更明确确认"
              >
                <div className="ps-card-head">
                  <h3 className="ps-card-title">
                    {confirmMode.kind === 'revoke' ? (
                      <StopOutlined aria-hidden="true" />
                    ) : (
                      <SwapOutlined aria-hidden="true" />
                    )}
                    <span>
                      {confirmMode.kind === 'select_formal'
                        ? '确认切换至已发布正式店铺'
                        : confirmMode.kind === 'select_demo'
                          ? '双重确认：切换为合成演示演练模式'
                          : confirmMode.kind === 'select_none'
                            ? '确认清空当前资料选择'
                            : '确认撤销单店资料授权'}
                    </span>
                  </h3>
                  <span className="ps-badge warn">需用户明确确认</span>
                </div>

                {!confirmBindingValidation.valid ? (
                  <div className="status-banner error" role="alert" aria-live="assertive">
                    {confirmBindingValidation.reason}
                  </div>
                ) : null}

                {confirmMode.kind === 'select_formal' ? (
                  <div className="ps-inspector-detail">
                    将把当前工作区生效资料切换为：店铺{' '}
                    <strong>{confirmMode.target.store}</strong> / 团队{' '}
                    <strong>{confirmMode.target.team}</strong> ·{' '}
                    <span className="mono">v{confirmMode.target.revision}</span> · 品牌{' '}
                    {confirmMode.target.brands.join('、') || '-'} · 摘要{' '}
                    <span className="mono" title={confirmMode.target.sourceDigest}>
                      {shortDigest(confirmMode.target.sourceDigest)}
                    </span>
                    （有效期至 {formatDateTime(confirmMode.target.expiresAt)}
                    ）。切换失败时原生效资料保持不变。
                  </div>
                ) : null}

                {confirmMode.kind === 'select_demo' ? (
                  <div className="ps-inspector-detail">
                    合成演示模式仅包含示例商品与话术，用于人工审核流程演练；绝不代表真实门店事实，不得用于真实对客回复。
                  </div>
                ) : null}

                {confirmMode.kind === 'select_none' ? (
                  <div className="ps-inspector-detail">
                    清空后工作区将回到「未导入/未配置」状态，不会自动回退到演示资料；后续可随时重新选用已发布店铺或导入新版本。
                  </div>
                ) : null}

                {confirmMode.kind === 'revoke' ? (
                  <>
                    <div className="ps-inspector-detail">
                      即将撤销店铺 <strong>{confirmMode.target.store}</strong> / 团队{' '}
                      <strong>{confirmMode.target.team}</strong> 当前生效版本{' '}
                      <span className="mono">v{confirmMode.target.revision}</span>（摘要{' '}
                      <span className="mono" title={confirmMode.target.sourceDigest}>
                        {shortDigest(confirmMode.target.sourceDigest)}
                      </span>
                      ）。撤权后立即生效、绝不回退演示、重启不恢复，并立即刷新工作区状态。
                    </div>
                    <label className="ps-confirm-box">
                      <input
                        type="checkbox"
                        checked={revokeStoreWide}
                        disabled={!confirmBindingValidation.valid || writeSubmitting}
                        onChange={(e) => setRevokeStoreWide(e.target.checked)}
                      />
                      <span>
                        同时撤销店铺 {confirmMode.target.store} 下全部团队的授权（整店撤权）
                      </span>
                    </label>
                  </>
                ) : null}

                <label
                  className={`ps-confirm-box${
                    !confirmBindingValidation.valid || writeSubmitting ? ' is-disabled' : ''
                  }`}
                >
                  <input
                    type="checkbox"
                    checked={actionConfirmed}
                    disabled={!confirmBindingValidation.valid || writeSubmitting}
                    onChange={(e) => setActionConfirmed(e.target.checked)}
                  />
                  <span>
                    {confirmMode.kind === 'select_formal'
                      ? `我已核对店铺 ${confirmMode.target.store}/${confirmMode.target.team} v${confirmMode.target.revision} 及摘要绑定，明确确认切换`
                      : confirmMode.kind === 'select_demo'
                        ? '确认一：我明确要求将当前工作区资料模式切换为合成演示演练'
                        : confirmMode.kind === 'select_none'
                          ? '我明确确认清空当前工作区资料选择，回到未配置态'
                          : `我已核对店铺 ${confirmMode.target.store}/${confirmMode.target.team} v${confirmMode.target.revision}，明确确认立即撤销授权`}
                  </span>
                </label>

                {confirmMode.kind === 'select_demo' ? (
                  <label
                    className={`ps-confirm-box${
                      !confirmBindingValidation.valid || writeSubmitting ? ' is-disabled' : ''
                    }`}
                  >
                    <input
                      type="checkbox"
                      checked={demoSyntheticConfirmed}
                      disabled={!confirmBindingValidation.valid || writeSubmitting}
                      onChange={(e) => setDemoSyntheticConfirmed(e.target.checked)}
                    />
                    <span>
                      确认二：我已知晓合成演示非真实门店商品与话术，不会用于真实对客（allow_synthetic_demo）
                    </span>
                  </label>
                ) : null}

                <div className="ps-btn-row">
                  <button
                    type="button"
                    className={`btn btn-sm ${
                      confirmMode.kind === 'revoke' ? 'btn-danger' : 'btn-primary'
                    }`}
                    disabled={
                      !confirmBindingValidation.valid ||
                      !actionConfirmed ||
                      (confirmMode.kind === 'select_demo' && !demoSyntheticConfirmed) ||
                      writeSubmitting
                    }
                    onClick={() => void submitConfirmedModeAction()}
                  >
                    <span>
                      {writeSubmitting
                        ? '提交中...'
                        : confirmMode.kind === 'revoke'
                          ? '确认立即撤销授权'
                          : confirmMode.kind === 'select_demo'
                            ? '确认启用合成演示'
                            : confirmMode.kind === 'select_none'
                              ? '确认清空选择'
                              : '确认切换生效店铺'}
                    </span>
                  </button>
                  <button
                    type="button"
                    className="btn btn-sm btn-ghost"
                    disabled={writeSubmitting}
                    onClick={cancelConfirmMode}
                  >
                    取消
                  </button>
                </div>
              </section>
            ) : null}

            {/* 已发布正式店铺候选列表 */}
            <section className="ps-card" aria-label="已发布单店资料列表">
              <div className="ps-card-head">
                <h3 className="ps-card-title">
                  <SwapOutlined aria-hidden="true" />
                  <span>已发布正式门店（{publishedStores.length}）</span>
                </h3>
                <span className="field-help">按实时核验修订切换或撤权</span>
              </div>

              {publishedStores.length > 0 ? (
                <ul className="ps-list">
                  {publishedStores.map((ver) => {
                    const activeNow = isSameActiveFormal(status, ver);
                    const selectable = !ver.expired && ver.active && writable && availability.funcs.select;
                    return (
                      <li
                        key={`${ver.store}::${ver.team}`}
                        className={`ps-list-item${activeNow ? ' is-active' : ''}${
                          ver.expired ? ' is-expired' : ''
                        }`}
                      >
                        <div className="ps-card-head">
                          <strong>
                            店铺 {ver.store} · 团队 {ver.team} · v{ver.revision}
                          </strong>
                          <span
                            className={`ps-badge ${
                              ver.expired
                                ? 'danger'
                                : !ver.active
                                  ? 'warn'
                                  : activeNow
                                    ? 'accent'
                                    : 'muted'
                            }`}
                          >
                            {ver.expired
                              ? '已过期（拒绝选用）'
                              : !ver.active
                                ? '已停用'
                                : activeNow
                                  ? '当前生效'
                                  : '正式可用'}
                          </span>
                        </div>
                        <div className="ps-inspector-detail">
                          品牌：{ver.brands?.length ? ver.brands.join('、') : '-'} · 币种：
                          {ver.currency || '-'} · 有效期至：{formatDateTime(ver.expires_at)}
                        </div>
                        <div className="field-help">
                          来源：{ver.source || '-'} · 摘要：
                          <span className="mono" title={ver.source_digest}>
                            {shortDigest(ver.source_digest)}
                          </span>
                        </div>
                        <div className="ps-btn-row">
                          {availability.funcs.current ? (
                            <button
                              type="button"
                              className="btn btn-sm"
                              disabled={currentLoading}
                              onClick={() =>
                                void verifyCurrent({ store: ver.store, team: ver.team })
                              }
                            >
                              实时核验
                            </button>
                          ) : null}
                          {availability.funcs.select ? (
                            <button
                              type="button"
                              className="btn btn-sm btn-soft"
                              disabled={!selectable || activeNow || writeSubmitting}
                              onClick={() => openSelectFormalConfirm(ver)}
                            >
                              {activeNow
                                ? '当前已生效'
                                : ver.expired
                                  ? '已过期不可切换'
                                  : '切换至该店铺'}
                            </button>
                          ) : null}
                          {availability.funcs.revoke ? (
                            <button
                              type="button"
                              className="btn btn-sm btn-danger"
                              disabled={!writable || writeSubmitting}
                              onClick={() => openRevokeConfirm(ver)}
                            >
                              撤销授权
                            </button>
                          ) : null}
                        </div>
                      </li>
                    );
                  })}
                </ul>
              ) : (
                <div className="field-help">
                  当前工作空间暂无已发布的正式单店版本。可前往「受信目录预检与发布」选择授权目录执行只读预检并确认导入。
                </div>
              )}
            </section>

            {/* 显式演示演练与清空模式 */}
            {availability.funcs.select ? (
              <section className="ps-card" aria-label="其他资料模式控制">
                <div className="ps-card-head">
                  <h3 className="ps-card-title">
                    <SafetyCertificateOutlined aria-hidden="true" />
                    <span>演示演练与模式重置</span>
                  </h3>
                </div>
                <div className="field-help">
                  合成演示仅用于演练，不能生成正式顾客草稿。正式资料失效不会自动切回演示。
                </div>
                <div className="ps-btn-row">
                  <button
                    type="button"
                    className="btn btn-sm"
                    disabled={
                      !writable ||
                      !suiteAuthorized ||
                      status?.mode === 'demo' ||
                      writeSubmitting
                    }
                    onClick={openSelectDemoConfirm}
                  >
                    {status?.mode === 'demo' ? '当前为合成演示' : '切换为合成演示演练'}
                  </button>
                  <button
                    type="button"
                    className="btn btn-sm btn-ghost"
                    disabled={!writable || status?.mode === 'none' || writeSubmitting}
                    onClick={openSelectNoneConfirm}
                  >
                    清空当前资料选择
                  </button>
                </div>
              </section>
            ) : null}
          </div>
        ) : null}
      </div>

      {/* 5. 标签页二：受控根目录候选、只读预检、准入说明与明确确认发布 */}
      <div
        id={importPanelId}
        role="tabpanel"
        aria-labelledby={importTabId}
        hidden={activeTab !== 'import'}
      >
        {activeTab === 'import' ? (
          <div className="ps-workspace">
            <section className="ps-card" aria-label="选择受控资料目录与绑定范围">
              <div className="ps-card-head">
                <h3 className="ps-card-title">
                  <FolderOpenOutlined aria-hidden="true" />
                  <span>第一步：选择或填写资料目录</span>
                </h3>
                <span className="ps-badge accent">预检只读 · 绝不切换</span>
              </div>

              <div className="field-help">
                选择目录或填入相对路径，停笔后自动只读预检。店铺、团队、品牌和版本从资料中读取，核对后才能启用。
              </div>

              {status && !status.writable ? (
                <div className="status-banner warn" role="status" aria-live="polite">
                  当前工作空间为只读模式，不能执行资料预检与发布。
                </div>
              ) : null}

              {rootMissingFromLatest ? (
                <div className="status-banner warn" role="alert" aria-live="assertive">
                  你之前选择的受控根目录（{form.rootRef}）已不在最新授权目录列表中；已保留你已填写的表单内容，请重新选择有效根目录。
                </div>
              ) : null}

              {roots.length > 0 ? (
                <div className="ps-root-grid" aria-label="已授权受信根目录候选">
                  {roots.map((root, index) => {
                    const isSelectedRoot = form.rootRef === root.root_ref;
                    const candidates = root.candidates ?? [];
                    const inputId = `${idPrefix}-directory-${index}`;
                    const subDir = isSelectedRoot ? form.subDir : '';
                    const error = isSelectedRoot && preflightError;
                    const edit = (value: string) => {
                      const directory = { rootRef: root.root_ref, subDir: value };
                      focusOnResult.current = false;
                      selectRootAndCandidate(directory);
                      setPendingDirectory(!composing.current && value.trim() ? directory : null);
                    };
                    return (
                      <div
                        key={root.root_ref}
                        className={`ps-root-card${isSelectedRoot ? ' is-selected' : ''}`}
                      >
                        <div className="ps-card-head">
                          <strong>{root.label}</strong>
                          <span className="ps-badge">{rootKindLabel(root.kind)}</span>
                        </div>
                        <form
                          className="ps-field"
                          aria-label={`手动填写 ${root.label} 下的相对目录`}
                          method="post"
                          onSubmit={(event) => {
                            event.preventDefault();
                            if (!composing.current && canInspect) inspect({ rootRef: root.root_ref, subDir });
                          }}
                        >
                          <label htmlFor={inputId}>手动填写相对目录</label>
                          <div className="ps-directory-row">
                            <input
                              id={inputId}
                              ref={isSelectedRoot ? selectedInput : undefined}
                              type="text"
                              name="sub_dir"
                              placeholder="如 stores/store-a 或 ."
                              autoCapitalize="none"
                              autoCorrect="off"
                              spellCheck={false}
                              enterKeyHint="done"
                              required
                              disabled={!canInspect}
                              value={subDir}
                              aria-label={roots.length > 1 ? `手动填写相对目录 · ${root.label}` : undefined}
                              aria-invalid={Boolean(error)}
                              aria-describedby={error ? `${inputId}-error` : undefined}
                              onCompositionStart={() => {
                                composing.current = true;
                                edit(subDir);
                              }}
                              onCompositionEnd={event => {
                                composing.current = false;
                                edit(event.currentTarget.value);
                              }}
                              onChange={event => edit(event.target.value)}
                            />
                            <button type="submit" className="btn btn-sm"
                              disabled={!canInspect || (isSelectedRoot && preflightLoading)}>
                              只读预检
                            </button>
                          </div>
                          {error && <div id={`${inputId}-error`} className="status-banner error" role="alert">{error}</div>}
                        </form>
                        {candidates.length > 0 && (
                          <div className="ps-candidate-list">
                            {candidates.map((cand) => {
                              const pressed =
                                isSelectedRoot && form.subDir.trim() === cand.sub_dir;
                              const labelText =
                                cand.sub_dir === '.' ? '根目录 (.)' : cand.sub_dir;
                              return (
                                <button
                                  key={`${root.root_ref}::${cand.sub_dir}`}
                                  type="button"
                                  className="ps-candidate-btn"
                                  aria-pressed={pressed}
                                  disabled={!canInspect}
                                  onClick={() => inspect({ rootRef: root.root_ref, subDir: cand.sub_dir })}
                                >
                                  <span>{labelText}</span>
                                  {cand.has_catalog ? (
                                    <span className="ps-badge accent">只读预检</span>
                                  ) : null}
                                </button>
                              );
                            })}
                          </div>
                        )}
                      </div>
                    );
                  })}
                </div>
              ) : (
                <div className="status-banner warn" role="status" aria-live="polite">
                  {status
                    ? '当前工作空间尚未登记可用的受控本地资料根目录，请联系本机启动配置添加资料根目录。'
                    : '尚未加载受控根目录列表，请点击“重检资料状态”。'}
                </div>
              )}

              <details className="field-help">
                <summary>？ 如何填写目录</summary>
                只填写上方受信根目录内含 store.json 的文件夹路径，根目录本身填「.」。
                不接受绝对路径或「..」。资料更新后可点「只读预检」重新核对。
              </details>
              <button type="button" className="btn btn-sm btn-ghost" disabled={statusLoading || preflightLoading}
                onClick={() => { setPendingDirectory(null); controller.restartImport(); void refreshStatus(); }}>
                <ReloadOutlined aria-hidden="true" /><span>刷新目录候选</span>
              </button>
              {preflightLoading && <span role="status">正在只读预检…</span>}
            </section>

            {/* 第二步：准入前预检报告、受影响建议与明确确认发布 */}
            {frozenPreflight ? (
              <section
                className={`ps-card${
                  frozenPreflight.out.preflight.expired || frozenPreflight.out.preflight.conflict
                    ? ' is-danger'
                    : publishability.dirty || publishability.stale
                      ? ' is-warn'
                      : ''
                }`}
                aria-label="预检准入报告与确认发布"
                tabIndex={-1} ref={report}
              >
                <div className="ps-card-head">
                  <h3 className="ps-card-title">
                    <CheckCircleOutlined aria-hidden="true" />
                    <span>第二步：核对资料并确认发布</span>
                  </h3>
                  <span
                    className={`ps-badge ${
                      frozenPreflight.out.preflight.expired ||
                      frozenPreflight.out.preflight.conflict
                        ? 'danger'
                        : publishability.dirty || publishability.stale
                          ? 'warn'
                          : 'accent'
                    }`}
                  >
                    {frozenPreflight.out.preflight.expired
                      ? '已过期 · 拒绝准入'
                      : frozenPreflight.out.preflight.conflict
                        ? '版本冲突 · 拒绝覆盖'
                        : publishability.dirty
                          ? '参数已变更 · 需重预检'
                          : publishability.stale
                            ? '预检已失效 · 需重预检'
                            : '预检通过 · 待确认发布'}
                  </span>
                </div>

                {!publishability.canPublish && publishability.blockedReason ? (
                  <div className="status-banner error" role="alert" aria-live="assertive">
                    {publishability.blockedReason}
                  </div>
                ) : null}

                {publishability.advisoryWarning ? (
                  <div className="status-banner warn" role="status" aria-live="polite">
                    {publishability.advisoryWarning}
                  </div>
                ) : null}

                <div className="ps-inspector-detail">
                  预检目录：{selectedRoot?.label ?? form.rootRef} / {frozenPreflight.out.sub_dir}
                </div>
                <div className="ps-meta-grid">
                  <div className="ps-meta-item">
                    <span className="ps-meta-label">目标店铺 / 团队 / 版本</span>
                    <span className="ps-meta-value">
                      <strong>
                        {frozenPreflight.out.preflight.store} /{' '}
                        {frozenPreflight.out.preflight.team} · v
                        {frozenPreflight.out.preflight.revision}
                      </strong>
                    </span>
                  </div>
                  <div className="ps-meta-item">
                    <span className="ps-meta-label">授权品牌与币种</span>
                    <span className="ps-meta-value">
                      {frozenPreflight.out.preflight.brands.join('、')} ·{' '}
                      {frozenPreflight.out.preflight.currency || '-'}
                    </span>
                  </div>
                  <div className="ps-meta-item">
                    <span className="ps-meta-label">采集时间 / 有效期至</span>
                    <span className="ps-meta-value">
                      {formatDateTime(frozenPreflight.out.preflight.collected_at)} /{' '}
                      {formatDateTime(frozenPreflight.out.preflight.expires_at)}
                    </span>
                  </div>
                  <div className="ps-meta-item">
                    <span className="ps-meta-label">绑定校验摘要（自动附带，无需复制）</span>
                    <span
                      className="ps-meta-value mono"
                      title={`源摘要: ${frozenPreflight.out.preflight.source_digest} | 预检摘要: ${frozenPreflight.out.preflight.preflight_digest}`}
                    >
                      源 {shortDigest(frozenPreflight.out.preflight.source_digest)} · 预检{' '}
                      {shortDigest(frozenPreflight.out.preflight.preflight_digest)}
                    </span>
                  </div>
                </div>

                <div className="ps-stat-grid" aria-label="预检规模与异常统计">
                  <div className="ps-stat-box">
                    <span className="ps-stat-label">商品条目</span>
                    <span className="ps-stat-num">
                      {frozenPreflight.out.preflight.product_count}
                    </span>
                  </div>
                  <div className="ps-stat-box">
                    <span className="ps-stat-label">品牌/搭配指南</span>
                    <span className="ps-stat-num">
                      {frozenPreflight.out.preflight.guide_count}
                    </span>
                  </div>
                  <div className="ps-stat-box">
                    <span className="ps-stat-label">资料体积</span>
                    <span className="ps-stat-num">
                      {formatBytes(frozenPreflight.out.preflight.bytes)}
                    </span>
                  </div>
                  <div
                    className={`ps-stat-box${
                      frozenPreflight.out.preflight.unknown_price > 0 ? ' is-warn' : ''
                    }`}
                  >
                    <span className="ps-stat-label">缺少价格</span>
                    <span className="ps-stat-num">
                      {frozenPreflight.out.preflight.unknown_price}
                    </span>
                  </div>
                  <div
                    className={`ps-stat-box${
                      frozenPreflight.out.preflight.unknown_stock > 0 ||
                      frozenPreflight.out.preflight.out_of_stock > 0
                        ? ' is-warn'
                        : ''
                    }`}
                  >
                    <span className="ps-stat-label">缺库存 / 无货</span>
                    <span className="ps-stat-num">
                      {frozenPreflight.out.preflight.unknown_stock} /{' '}
                      {frozenPreflight.out.preflight.out_of_stock}
                    </span>
                  </div>
                  <div className="ps-stat-box">
                    <span className="ps-stat-label">已下架</span>
                    <span className="ps-stat-num">
                      {frozenPreflight.out.preflight.off_sale}
                    </span>
                  </div>
                </div>

                <div>
                  <div className="ps-meta-label" style={{ marginBottom: 4 }}>
                    异常与受影响的客服推荐建议
                  </div>
                  <ul className="ps-impact-list">
                    {preflightImpacts.map((item, idx) => (
                      <li key={idx} className={`ps-impact-item ${item.tone}`}>
                        {item.text}
                      </li>
                    ))}
                  </ul>
                </div>

                <label
                  className={`ps-confirm-box${
                    !canConfirm ? ' is-disabled' : ''
                  }`}
                >
                  <input
                    type="checkbox"
                    checked={publishConfirmed}
                    disabled={!canConfirm}
                    onChange={(e) => setPublishConfirmed(e.target.checked)}
                  />
                  <span>
                    我已核对店铺 {frozenPreflight.out.preflight.store}（团队{' '}
                    {frozenPreflight.out.preflight.team}、版本 v
                    {frozenPreflight.out.preflight.revision}
                    ）的规模、异常与推荐影响，明确确认发布并启用该正式单店资料
                  </span>
                </label>

                <div className="ps-btn-row">
                  <button
                    type="button"
                    className="btn btn-sm btn-primary"
                    disabled={!canConfirm || !publishConfirmed}
                    onClick={async () => { if (await submitPublish()) setActiveTab('status'); }}
                  >
                    <CloudUploadOutlined aria-hidden="true" />
                    <span>{writeSubmitting ? '正在发布...' : '确认发布正式资料'}</span>
                  </button>
                  <button type="button" className="btn btn-sm" disabled={writeSubmitting}
                    onClick={() => {
                      controller.restartImport();
                      selectedInput.current?.focus();
                    }}>返回目录重新核对</button>
                </div>
              </section>
            ) : null}
          </div>
        ) : null}
      </div>
    </div>
  );
}
