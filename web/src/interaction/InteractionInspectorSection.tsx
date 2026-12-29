import {
  DesktopOutlined,
  EyeOutlined,
  GlobalOutlined,
  KeyOutlined,
  PlusOutlined,
  ReloadOutlined,
  SafetyCertificateOutlined,
  StopOutlined,
} from '@ant-design/icons';
import type { BoardGoal } from '../api/types';
import {
  actionLabel,
  awaitingReceiptStageLabel,
  deliveryModeLabel,
  deliveryModeShortLabel,
  deliveryStatusLabel,
  describeDeliveryVerificationStatus,
  driverKindLabel,
  effectStatusLabel,
  formatControlDisplay,
  formatScopeRuleDisplay,
  formatShortDigest,
  formatTargetDisplay,
  formatTimestamp,
  grantStatusLabel,
  isCodingDeliveryKind,
  isGrantActiveNow,
  isPresalesDeliveryKind,
  proposalStatusLabel,
  receiptNeedsReconcile,
  receiptStatusLabel,
  scopeLabel,
  stopStateLabel,
} from './interactionUtils';
import type { InteractionController } from './useInteractionController';

export interface InteractionInspectorSectionProps {
  goal: BoardGoal;
  controller: InteractionController;
}

/**
 * 右侧详情面板内的「浏览器与桌面」独立分区：
 * - 展示真实驱动可用性与能力缺口（不伪造能力，未装驱动仍可查看说明）；
 * - 提供当前目标的按范围授权与撤权、结构化提案、逐项待办审批、停止与回执/证据入口；
 * - 信息按清晰分区组织，避免宽表格堆砌技术字段或无节制堆叠卡片。
 */
export function InteractionInspectorSection({
  goal,
  controller,
}: InteractionInspectorSectionProps) {
  const {
    availability,
    loading,
    loadError,
    actionError,
    grants,
    activeGrants,
    proposals,
    pendingProposals,
    awaitingReceiptProposals,
    receipts,
    auditEvents,
    deliveryVerifications,
    lastStopResult,
    uncertainWrite,
    verifyingUncertain,
    stoppingTarget,
    reconcilingReceiptId,
  } = controller;

  const usableBrowserDriver =
    availability.usableDrivers.find((d) => d.kind === 'browser') ??
    availability.usableDrivers.find((d) => d.kind === 'synthetic') ??
    null;
  const usableDesktopDriver =
    availability.usableDrivers.find((d) => d.kind === 'desktop') ??
    availability.usableDrivers.find((d) => d.kind === 'synthetic') ??
    null;

  const awaitingReceiptIds = new Set(
    awaitingReceiptProposals.map((item) => item.proposal.proposal_id),
  );
  const historicalProposals = proposals.filter(
    (p) => p.status !== 'pending' && !awaitingReceiptIds.has(p.proposal_id),
  );
  const inactiveGrants =
    controller.inactiveGrants ?? grants.filter((g) => !isGrantActiveNow(g));
  const grantEvaluationsById = controller.grantEvaluationsById;
  const displayGoalRevision = controller.data?.goal_revision || goal.revision;
  const hasStoppableWork =
    pendingProposals.length > 0 ||
    awaitingReceiptProposals.length > 0 ||
    receipts.some((r) => r.status === 'running' || r.stop_state === 'stop_requested');

  const environmentReady = availability.protocolSupported && availability.usableDrivers.length > 0 && !loadError;
  const scopeReady = environmentReady && displayGoalRevision === goal.revision &&
    activeGrants.some(grant => availability.usableDrivers.some(driver => driver.id === grant.driver_id));

  return (
    <section
      id="workbench-interaction-section"
      className="inspector-section"
      aria-label="浏览器与桌面受控工具"
    >
      <div className="inspector-section-head">
        <h3>
          <GlobalOutlined aria-hidden="true" />
          <span>浏览器与桌面</span>
        </h3>
        <div className="ix-head-actions">
          {availability.funcs.get ? (
            <button
              type="button"
              className="btn btn-ghost btn-sm"
              disabled={loading}
              onClick={() => void controller.refresh()}
            >
              <ReloadOutlined aria-hidden="true" />
              <span>{loading ? '同步中...' : '刷新同步'}</span>
            </button>
          ) : null}
        </div>
      </div>

      {/* 1. 工具可用性与诚实缺口说明 */}
      <div className="ix-subblock">
        <p role="status">
          {!environmentReady ? '先准备环境 · 请在本机登记并启用浏览器或桌面驱动，然后刷新同步。'
            : !scopeReady ? `环境可用 · 请核对「${goal.title}」r${goal.revision} 的目标范围授权。`
            : pendingProposals.length ? '提案待人工单次批准。' : '目标范围已授权 · 可提交操作提案，单次批准后才能执行。'}
        </p>
        <details><summary>环境和驱动详情</summary>
        <div className="ix-driver-rows" aria-label="已登记受控工具状态">
          {availability.drivers.length > 0 ? (
            availability.drivers.map((drv) => {
              const usable = drv.enabled && drv.available;
              return (
                <div key={drv.id} className="ix-driver-row">
                  <div className="ix-driver-main">
                    <span className="ix-driver-name">
                      {drv.kind === 'desktop' ? (
                        <DesktopOutlined aria-hidden="true" />
                      ) : (
                        <GlobalOutlined aria-hidden="true" />
                      )}
                      <span>{drv.title || drv.id}</span>
                    </span>
                    <span className="ix-driver-meta">
                      {driverKindLabel(drv.kind)} · v{drv.version}
                      {drv.scopes.length > 0
                        ? ` · ${drv.scopes.map(scopeLabel).join('/')}`
                        : ''}
                    </span>
                  </div>
                  <span className={`badge${usable ? ' accent' : ' warn'}`}>
                    {!drv.enabled ? '已停用' : !drv.available ? '不可用' : '可用'}
                  </span>
                </div>
              );
            })
          ) : (
            <div className="ix-driver-row">
              <div className="ix-driver-main">
                <span className="ix-driver-name">浏览器与桌面驱动</span>
                <span className="ix-driver-meta">
                  {availability.protocolSupported
                    ? loading
                      ? '正在核实驱动状态...'
                      : '当前未登记可用驱动'
                    : '受控动作接口未开放或尚未核实'}
                </span>
              </div>
              <span className="badge warn">
                {availability.capabilityKnown ? '不可用' : '未核实'}
              </span>
            </div>
          )}
        </div>

        {availability.gaps.length > 0 ? (
          <div className="status-banner warn" role="status" aria-live="polite">
            {availability.gaps.join(' ')}
          </div>
        ) : null}

        </details>
        {loadError ? (
          <div className="status-banner error" role="alert" aria-live="assertive">
            {loadError}
          </div>
        ) : null}

        {actionError ? (
          <div className="status-banner error" role="alert" aria-live="assertive">
            {actionError}
          </div>
        ) : null}

        {uncertainWrite ? (
          <div className="status-banner warn" role="alert" aria-live="assertive">
            <div>
              <strong>{uncertainWrite.operationLabel}结果未确认（已禁止自动重发）：</strong>
              {uncertainWrite.reason}
            </div>
            <div className="field-help">
              命令编号：<span className="mono">{uncertainWrite.commandId}</span>
              {uncertainWrite.verifiedSummary ? ` · ${uncertainWrite.verifiedSummary}` : ''}
            </div>
            <div className="ix-btn-row" style={{ marginTop: 6 }}>
              <button
                type="button"
                className="btn btn-sm btn-soft"
                disabled={verifyingUncertain}
                onClick={() => void controller.verifyReadOnlyAfterUncertain()}
              >
                <ReloadOutlined aria-hidden="true" />
                <span>{verifyingUncertain ? '查验中...' : '只读核对最新状态'}</span>
              </button>
              <button
                type="button"
                className="btn btn-sm btn-ghost"
                onClick={controller.dismissUncertainWrite}
              >
                关闭提示
              </button>
            </div>
          </div>
        ) : null}

        {lastStopResult ? (
          <div className="status-banner warn" role="status" aria-live="polite">
            <strong>最近停止状态：{stopStateLabel(lastStopResult.stop_state)}</strong>
            {lastStopResult.pending_stop_claims?.length ? (
              <span>
                （仍有 {lastStopResult.pending_stop_claims.length} 项在途动作等待确认停止，尚未确认完全停止）
              </span>
            ) : null}
            {lastStopResult.reason ? ` · ${lastStopResult.reason}` : ''}
          </div>
        ) : null}

        {/* 主操作栏：授权、提案、停止（保留普通独立动作） */}
        <div className="ix-btn-row">
          {environmentReady && <button
            type="button"
            className="btn btn-sm"
            disabled={!availability.funcs.grant || loading}
            onClick={() => {
              controller.prepareDeliveryGrant(null);
              controller.openGrantDialog();
            }}
          >
            <KeyOutlined aria-hidden="true" />
            <span>按范围授权</span>
          </button>}
          {scopeReady && <button
            type="button"
            className="btn btn-sm"
            disabled={!availability.funcs.propose || availability.usableDrivers.length === 0}
            onClick={() => {
              controller.prepareDeliveryPropose(null);
              controller.openProposeDialog();
            }}
          >
            <PlusOutlined aria-hidden="true" />
            <span>新建动作提案</span>
          </button>}
          {hasStoppableWork && availability.funcs.stop ? (
            <button
              type="button"
              className="btn btn-sm btn-danger"
              disabled={stoppingTarget !== null}
              onClick={() => void controller.requestStop()}
            >
              <StopOutlined aria-hidden="true" />
              <span>{stoppingTarget === '__goal__' ? '停止中...' : '停止本目标动作'}</span>
            </button>
          ) : null}
        </div>
      </div>

      {/* 1b. 当前目标套件交付独立外部核验视图（原套件交付态与外部验证态严格分离） */}
      {deliveryVerifications.length > 0 ? (
        <div className="ix-subblock" aria-label="目标交付独立外部验证">
          <div className="ix-subhead">
            <span>交付独立外部验证（{deliveryVerifications.length}）</span>
            <span className="field-help">原交付态与外部验证态分列</span>
          </div>
          <ul className="ix-compact-list">
            {deliveryVerifications.map((dv) => {
              const isPresales =
                dv.mode === 'presales_practice' || isPresalesDeliveryKind(dv.delivery_kind);
              const isCoding = !isPresales && (dv.mode === 'coding_preview' || isCodingDeliveryKind(dv.delivery_kind));
              const latestReceipt = dv.latest_receipt_id
                ? receipts.find((r) => r.receipt_id === dv.latest_receipt_id) ?? null
                : null;
              const verDisplay = describeDeliveryVerificationStatus(dv, latestReceipt);
              const canLaunch = dv.delivery_status === 'ready' && dv.is_latest;
              const targetDriver = isPresales ? usableDesktopDriver : usableBrowserDriver;

              return (
                <li
                  key={`${dv.delivery_id}@${dv.delivery_version}`}
                  className={`ix-compact-item${dv.mismatch ? ' is-pending' : ''}`}
                  data-delivery-verification={`${dv.delivery_id}@${dv.delivery_version}`}
                >
                  <div className="ix-compact-head">
                    <span className="ix-compact-title">
                      {deliveryModeLabel(dv.mode)} · <span className="mono">{dv.delivery_id}</span>{' '}
                      v{dv.delivery_version}
                    </span>
                    <span className={`badge${dv.is_latest ? ' accent' : ''}`}>
                      {dv.is_latest ? '最新版本' : '旧版本'}
                    </span>
                  </div>

                  <div className="ix-scope-pills">
                    <span className={`badge${dv.delivery_status === 'ready' ? ' accent' : ' warn'}`}>
                      原套件交付：{deliveryStatusLabel(dv.delivery_status)}
                    </span>
                    <span
                      className={`badge${
                        verDisplay.tone === 'accent'
                          ? ' accent'
                          : verDisplay.tone === 'warn'
                            ? ' warn'
                            : ''
                      }`}
                    >
                      外部验证：{verDisplay.label}
                    </span>
                    {dv.preserves_suite_history ? (
                      <span className="badge mono">套件调用 +{dv.suite_call_count_delta}</span>
                    ) : null}
                  </div>

                  {dv.delivery_summary ? (
                    <div className="ix-compact-desc">原交付摘要：{dv.delivery_summary}</div>
                  ) : null}

                  <div className="field-help">
                    {dv.store ? `获准单店 ${dv.store} · ` : ''}
                    {dv.patch_digest ? `冻结补丁 ${formatShortDigest(dv.patch_digest)} · ` : ''}
                    {dv.latest_proposal_id
                      ? `最近提案 ${dv.latest_proposal_id}（${proposalStatusLabel(dv.latest_proposal_status || '')}） · `
                      : ''}
                    {dv.latest_receipt_id
                      ? `最近回执 ${dv.latest_receipt_id}（${receiptStatusLabel(dv.latest_receipt_status || '')}${dv.effect_status ? ` / ${effectStatusLabel(dv.effect_status)}` : ''}） · `
                      : ''}
                    证据 {dv.evidence_ids?.length ?? 0} 条
                    {dv.checked_at ? ` · 核验于 ${formatTimestamp(dv.checked_at)}` : ''}
                  </div>

                  {dv.mismatch ? (
                    <div className="status-banner warn" role="status">
                      <strong>外部核验不一致（原套件记录不变）：</strong>
                      {dv.mismatch_reason || '外部证据与原交付预期不符，同授权后续动作已阻断；请排查并重新授权后再核验。'}
                    </div>
                  ) : verDisplay.caveat ? (
                    <div className="field-help">{verDisplay.caveat}</div>
                  ) : null}

                  {!canLaunch ? (
                    <div className="field-help">
                      {dv.delivery_status === 'withdrawn'
                        ? '该交付已撤回，禁止发起外部核验（仅保留历史只读记录）。'
                        : '旧版本或非就绪交付不可新发起外部核验，请仅核验最新有效交付。'}
                    </div>
                  ) : null}

                  <div className="ix-btn-row">
                    {canLaunch && isCoding ? (
                      <>
                        <button
                          type="button"
                          className="btn btn-sm"
                          disabled={!availability.funcs.grant || !targetDriver}
                          onClick={() => {
                            controller.prepareDeliveryGrant({
                              mode: 'coding_preview',
                              deliveryId: dv.delivery_id,
                              deliveryVersion: dv.delivery_version,
                              driverId: targetDriver?.id,
                            });
                            controller.openGrantDialog(targetDriver?.id ?? '');
                          }}
                        >
                          <KeyOutlined aria-hidden="true" />
                          <span>授权交付预览</span>
                        </button>
                        <button
                          type="button"
                          className="btn btn-sm btn-soft"
                          disabled={!availability.funcs.propose || !targetDriver}
                          onClick={() => {
                            controller.prepareDeliveryPropose({
                              mode: 'coding_preview',
                              deliveryId: dv.delivery_id,
                              deliveryVersion: dv.delivery_version,
                              driverId: targetDriver?.id,
                            });
                            controller.openProposeDialog(targetDriver?.id ?? '');
                          }}
                        >
                          <PlusOutlined aria-hidden="true" />
                          <span>核验交付预览</span>
                        </button>
                      </>
                    ) : null}

                    {canLaunch && isPresales ? (
                      <>
                        <button
                          type="button"
                          className="btn btn-sm"
                          disabled={!availability.funcs.grant || !targetDriver}
                          onClick={() => {
                            controller.prepareDeliveryGrant({
                              mode: 'presales_practice',
                              deliveryId: dv.delivery_id,
                              deliveryVersion: dv.delivery_version,
                              driverId: targetDriver?.id,
                              practiceWindow: true,
                            });
                            controller.openGrantDialog(targetDriver?.id ?? '');
                          }}
                        >
                          <KeyOutlined aria-hidden="true" />
                          <span>授权练习窗口</span>
                        </button>
                        <button
                          type="button"
                          className="btn btn-sm btn-soft"
                          disabled={!availability.funcs.propose || !targetDriver}
                          onClick={() => {
                            controller.prepareDeliveryPropose({
                              mode: 'presales_practice',
                              deliveryId: dv.delivery_id,
                              deliveryVersion: dv.delivery_version,
                              driverId: targetDriver?.id,
                              action: 'input',
                            });
                            controller.openProposeDialog(targetDriver?.id ?? '');
                          }}
                        >
                          <PlusOutlined aria-hidden="true" />
                          <span>填入练习窗口</span>
                        </button>
                      </>
                    ) : null}

                    {latestReceipt ? (
                      <button
                        type="button"
                        className="btn btn-sm"
                        onClick={() => controller.openReceiptDialog(latestReceipt)}
                      >
                        <EyeOutlined aria-hidden="true" />
                        <span>查看核验回执</span>
                      </button>
                    ) : null}
                  </div>
                </li>
              );
            })}
          </ul>
        </div>
      ) : null}

      {/* 2. 待确认动作提案（逐项人工审批） */}
      {pendingProposals.length > 0 ? (
      <div className="ix-subblock">
        <div className="ix-subhead">
          <span>待确认动作提案（{pendingProposals.length}）</span>
          <span className="field-help">目标 r{displayGoalRevision}</span>
        </div>

        {pendingProposals.length > 0 ? (
          <ul className="ix-compact-list">
            {pendingProposals.map((prop) => (
              <li key={prop.proposal_id} className="ix-compact-item is-pending">
                <div className="ix-compact-head">
                  <span className="ix-compact-title">
                    {actionLabel(prop.action)} · {scopeLabel(prop.required_scope)}
                  </span>
                  <span className="ix-scope-pills">
                    {prop.delivery ? (
                      <span className="badge accent">
                        {deliveryModeShortLabel(prop.delivery.mode)} v{prop.delivery.delivery_version}
                      </span>
                    ) : null}
                    <span className="badge warn">待审批</span>
                  </span>
                </div>
                <div className="ix-compact-desc">
                  {prop.impact_preview.target_label || formatTargetDisplay(prop.target)}
                  {prop.control?.control_id ? ` · ${formatControlDisplay(prop.control)}` : ''}
                </div>
                <div className="field-help">
                  {prop.impact_preview.input_preview || prop.params_summary} · 驱动{' '}
                  <span className="mono">
                    {prop.driver_id} v{prop.driver_version}
                  </span>
                </div>
                <div className="ix-btn-row">
                  <button
                    type="button"
                    className="btn btn-sm btn-primary"
                    onClick={() => controller.openApprovalDialog(prop)}
                  >
                    <SafetyCertificateOutlined aria-hidden="true" />
                    <span>审核批准 / 拒绝</span>
                  </button>
                  {availability.funcs.stop ? (
                    <button
                      type="button"
                      className="btn btn-sm btn-danger"
                      disabled={stoppingTarget !== null}
                      onClick={() => void controller.requestStop(prop.proposal_id)}
                    >
                      <StopOutlined aria-hidden="true" />
                      <span>停止</span>
                    </button>
                  ) : null}
                </div>
              </li>
            ))}
          </ul>
        ) : (
          <div className="field-help">
            当前目标暂无待审批的浏览器或桌面动作。提案在获得人工单次批准前不会触发任何驱动调用。
          </div>
        )}
      </div>
      ) : null}

      {/* 2b. 已批准/已领取但首条匹配回执尚未抵达的中间状态 */}
      {awaitingReceiptProposals.length > 0 ? (
        <div
          className="ix-subblock"
          role="status"
          aria-live="polite"
          aria-label="已派发待回执动作"
        >
          <div className="ix-subhead">
            <span>已派发待回执（{awaitingReceiptProposals.length}）</span>
            <span className="field-help">自动只读同步中</span>
          </div>
          <ul className="ix-compact-list">
            {awaitingReceiptProposals.map((item) => {
              const prop = item.proposal;
              return (
                <li key={prop.proposal_id} className="ix-compact-item is-pending">
                  <div className="ix-compact-head">
                    <span className="ix-compact-title">
                      {actionLabel(prop.action)} · {scopeLabel(prop.required_scope)}
                    </span>
                    <span className="badge accent">{awaitingReceiptStageLabel(item)}</span>
                  </div>
                  <div className="ix-compact-desc">
                    {prop.impact_preview.target_label || formatTargetDisplay(prop.target)}
                    {prop.control?.control_id ? ` · ${formatControlDisplay(prop.control)}` : ''}
                  </div>
                  <div className="field-help">
                    提案 <span className="mono">{prop.proposal_id}</span>
                    {' · '}
                    尚未收到匹配回执，正在持续只读核查（不会重发审批）。
                  </div>
                  {availability.funcs.stop ? (
                    <div className="ix-btn-row">
                      <button
                        type="button"
                        className="btn btn-sm btn-danger"
                        disabled={stoppingTarget !== null}
                        onClick={() => void controller.requestStop(prop.proposal_id)}
                      >
                        <StopOutlined aria-hidden="true" />
                        <span>停止</span>
                      </button>
                    </div>
                  ) : null}
                </li>
              );
            })}
          </ul>
        </div>
      ) : null}

      {/* 3. 当前目标有效授权与撤权 */}
      {environmentReady || grants.length > 0 ? (
      <div className="ix-subblock">
        <div className="ix-subhead">
          <span>目标范围授权（有效 {activeGrants.length}）</span>
        </div>

        {activeGrants.length > 0 ? (
          <ul className="ix-compact-list">
            {activeGrants.map((grant) => (
              <li key={grant.grant_id} className="ix-compact-item">
                <div className="ix-compact-head">
                  <span className="ix-compact-title">
                    {grant.driver_id}
                    {grant.driver_version ? ` v${grant.driver_version}` : ''}
                  </span>
                  <span className="badge accent">r{grant.goal_revision} · 有效</span>
                </div>
                <div className="ix-scope-pills">
                  {grant.scopes.map((sc) => (
                    <span key={sc} className="badge">
                      {scopeLabel(sc)}
                    </span>
                  ))}
                </div>
                <div className="ix-compact-desc">
                  {grant.allowed_targets.map(formatScopeRuleDisplay).join('；')}
                </div>
                <div className="ix-compact-foot">
                  <span className="field-help">到期：{formatTimestamp(grant.expires_at)}</span>
                  {availability.funcs.revoke ? (
                    <button
                      type="button"
                      className="btn btn-sm btn-danger"
                      onClick={() => controller.openRevokeDialog(grant)}
                    >
                      撤权
                    </button>
                  ) : null}
                </div>
              </li>
            ))}
          </ul>
        ) : (
          <div className="field-help">
            当前目标尚未授予浏览器或桌面范围权限。授权严格绑定本目标与当前修订，不可跨目标继承。
          </div>
        )}

        {inactiveGrants.length > 0 ? (
          <details className="t55-source-details">
            <summary>已撤销或过期授权（{inactiveGrants.length}）</summary>
            <div className="t55-source-body">
              <ul className="t55-event-list">
                {inactiveGrants.slice(0, 6).map((g) => (
                  <li key={g.grant_id} className="t55-event-item">
                    <span className="badge">
                      {grantEvaluationsById?.[g.grant_id]?.label ?? grantStatusLabel(g.status)}
                    </span>
                    <span className="t55-event-text">
                      {g.driver_id} · {g.scopes.map(scopeLabel).join('/')}
                      {g.revoked_reason ? `（${g.revoked_reason}）` : ''}
                    </span>
                  </li>
                ))}
              </ul>
            </div>
          </details>
        ) : null}
      </div>
      ) : null}

      {/* 4. 执行回执、核对与私有证据 */}
      {receipts.length > 0 ? (
      <div className="ix-subblock">
        <div className="ix-subhead">
          <span>执行回执与证据（{receipts.length}）</span>
          {awaitingReceiptProposals.length > 0 ? (
            <span className="field-help">待匹配回执 {awaitingReceiptProposals.length}</span>
          ) : null}
        </div>

        {receipts.length > 0 && awaitingReceiptProposals.length > 0 ? (
          <div className="field-help">
            另有 {awaitingReceiptProposals.length}{' '}
            项已派发动作等待匹配回执，历史旧回执不会抵充，正在自动只读同步。
          </div>
        ) : null}

        {receipts.length > 0 ? (
          <ul className="ix-compact-list">
            {receipts.slice(0, 6).map((rec) => {
              const needsRec = receiptNeedsReconcile(rec);
              const evidenceCount =
                (rec.before_evidence?.length ?? 0) +
                (rec.after_evidence?.length ?? 0) +
                (rec.reconciliations?.filter((x) => x.evidence).length ?? 0);
              return (
                <li
                  key={rec.receipt_id}
                  className={`ix-compact-item${needsRec ? ' is-pending' : ''}`}
                >
                  <div className="ix-compact-head">
                    <span className="ix-compact-title">{actionLabel(rec.action)}</span>
                    <span className={`badge${rec.status === 'succeeded' ? ' accent' : ' warn'}`}>
                      {receiptStatusLabel(rec.status)}
                    </span>
                  </div>
                  <div className="ix-scope-pills">
                    <span className="badge">{effectStatusLabel(rec.effect_status)}</span>
                    {rec.delivery ? (
                      <span className="badge accent">
                        {deliveryModeShortLabel(rec.delivery.mode)} {rec.delivery.delivery_id} v
                        {rec.delivery.delivery_version}
                      </span>
                    ) : null}
                    {rec.stop_state !== 'none' ? (
                      <span className="badge warn">{stopStateLabel(rec.stop_state)}</span>
                    ) : null}
                    {evidenceCount > 0 ? (
                      <span className="badge">证据 {evidenceCount}</span>
                    ) : null}
                  </div>
                  <div className="ix-compact-desc">{rec.summary}</div>
                  <div className="ix-btn-row">
                    <button
                      type="button"
                      className="btn btn-sm"
                      onClick={() => controller.openReceiptDialog(rec)}
                    >
                      <EyeOutlined aria-hidden="true" />
                      <span>查看回执与证据</span>
                    </button>
                    {needsRec && availability.funcs.reconcile ? (
                      <button
                        type="button"
                        className="btn btn-sm btn-soft"
                        disabled={reconcilingReceiptId !== null}
                        onClick={() => void controller.reconcileReceipt(rec)}
                      >
                        <ReloadOutlined aria-hidden="true" />
                        <span>
                          {reconcilingReceiptId === rec.receipt_id ? '核对中...' : '只读核对结果'}
                        </span>
                      </button>
                    ) : null}
                  </div>
                </li>
              );
            })}
          </ul>
        ) : awaitingReceiptProposals.length > 0 ? (
          <div className="field-help">
            暂无已落盘回执，有 {awaitingReceiptProposals.length}{' '}
            项已派发动作正在等待首条匹配回执（自动只读同步中）。
          </div>
        ) : (
          <div className="field-help">暂无受控动作执行回执。</div>
        )}
      </div>
      ) : null}

      {/* 5. 历史提案与脱敏审计折叠区 */}
      {historicalProposals.length > 0 || auditEvents.length > 0 ? (
        <details className="t55-source-details">
          <summary>
            历史提案（{historicalProposals.length}）与审计记录（{auditEvents.length}）
          </summary>
          <div className="t55-source-body">
            {historicalProposals.length > 0 ? (
              <ul className="t55-event-list">
                {historicalProposals.slice(0, 6).map((p) => (
                  <li key={p.proposal_id} className="t55-event-item">
                    <span className="badge">{proposalStatusLabel(p.status)}</span>
                    <span className="t55-event-text">
                      {actionLabel(p.action)} ·{' '}
                      {p.impact_preview.target_label || formatTargetDisplay(p.target)}
                    </span>
                  </li>
                ))}
              </ul>
            ) : null}
            {auditEvents.length > 0 ? (
              <ul className="t55-event-list">
                {auditEvents.slice(0, 8).map((ev) => (
                  <li key={ev.event_id} className="t55-event-item">
                    <span className="badge mono">{ev.actor_role}</span>
                    <span className="t55-event-text">{ev.summary}</span>
                  </li>
                ))}
              </ul>
            ) : null}
          </div>
        </details>
      ) : null}
    </section>
  );
}
