import {
  CheckCircleOutlined,
  CloseCircleOutlined,
  EyeOutlined,
  ReloadOutlined,
  StopOutlined,
} from '@ant-design/icons';
import type {
  InteractionEvidenceOut,
  InteractionEvidenceRef,
  InteractionReceipt,
} from '../api/types';
import { NativeDialog } from '../components/NativeDialog';
import {
  actionLabel,
  deliveryModeLabel,
  deliveryModeShortLabel,
  effectStatusLabel,
  evidenceKindLabel,
  formatByteSize,
  formatControlDisplay,
  formatShortDigest,
  formatTimestamp,
  isSafeImageMediaType,
  receiptNeedsReconcile,
  receiptStatusLabel,
  scopeLabel,
  stopStateLabel,
} from './interactionUtils';

export interface InteractionReceiptDialogProps {
  open: boolean;
  receipt: InteractionReceipt | null;
  canReconcile: boolean;
  canStop: boolean;
  canReadEvidence: boolean;
  reconciling: boolean;
  stopping: boolean;
  errorMessage: string;
  evidenceById: Record<string, InteractionEvidenceOut>;
  evidenceLoadingById: Record<string, boolean>;
  evidenceErrorById: Record<string, string>;
  onClose: () => void;
  onReconcile: (receipt: InteractionReceipt) => void;
  onStopProposal: (proposalId: string) => void;
  onLoadEvidence: (evidenceId: string) => void;
}

interface TaggedEvidence {
  stageLabel: string;
  ref: InteractionEvidenceRef;
}

/**
 * B14 T58 受控动作执行回执、断言核验、中断只读核对与私有证据检查对话框：
 * - 严格区分执行状态、外部效果状态与停止状态；
 * - 未知效果绝不自动重放，仅提供只读核对（ui.interaction.reconcile）；
 * - 私有证据按目标与证据编号经受限网页 API 按需加载，不含本机磁盘路径，撤权后诚实展示拒绝原因。
 */
export function InteractionReceiptDialog({
  open,
  receipt,
  canReconcile,
  canStop,
  canReadEvidence,
  reconciling,
  stopping,
  errorMessage,
  evidenceById,
  evidenceLoadingById,
  evidenceErrorById,
  onClose,
  onReconcile,
  onStopProposal,
  onLoadEvidence,
}: InteractionReceiptDialogProps) {
  if (!open || !receipt) {
    return (
      <NativeDialog open={false} title="受控动作回执与证据" onClose={onClose} size="wide">
        {null}
      </NativeDialog>
    );
  }

  const needsReconcile = receiptNeedsReconcile(receipt);
  const allEvidence: TaggedEvidence[] = [
    ...(receipt.before_evidence ?? []).map((ref) => ({ stageLabel: '执行前', ref })),
    ...(receipt.after_evidence ?? []).map((ref) => ({ stageLabel: '执行后', ref })),
    ...(receipt.reconciliations ?? [])
      .filter((r): r is typeof r & { evidence: InteractionEvidenceRef } => Boolean(r.evidence))
      .map((r) => ({ stageLabel: '只读核对', ref: r.evidence })),
  ];

  const showNoRollbackNotice =
    !receipt.rollback_promised &&
    receipt.effect_status !== 'not_applied' &&
    receipt.effect_status !== 'reconciled_not_applied';

  return (
    <NativeDialog
      open={open}
      title="受控动作回执与证据"
      onClose={onClose}
      size="wide"
      closeLabel="关闭"
      footer={
        <>
          {receipt.status === 'running' && canStop ? (
            <button
              type="button"
              className="btn btn-danger"
              disabled={stopping}
              onClick={() => onStopProposal(receipt.proposal_id)}
            >
              <StopOutlined aria-hidden="true" />
              <span>{stopping ? '停止中...' : '停止此动作'}</span>
            </button>
          ) : null}
          {needsReconcile && canReconcile ? (
            <button
              type="button"
              className="btn btn-soft"
              disabled={reconciling}
              onClick={() => onReconcile(receipt)}
            >
              <ReloadOutlined aria-hidden="true" />
              <span>{reconciling ? '只读核对中...' : '只读核对实际结果（不重放）'}</span>
            </button>
          ) : null}
          <button type="button" className="btn btn-primary" onClick={onClose}>
            完成
          </button>
        </>
      }
    >
      <div className="t55-dialog-stack">
        <section className="t55-section-box" aria-label="回执状态与影响核对">
          <div className="t55-summary-head">
            <span className="badge accent">
              {actionLabel(receipt.action)} · {scopeLabel(receipt.required_scope)}
            </span>
            <span className={`badge${receipt.status === 'succeeded' ? ' accent' : ' warn'}`}>
              执行：{receiptStatusLabel(receipt.status)}
            </span>
            <span
              className={`badge${
                receipt.effect_status === 'confirmed' ||
                receipt.effect_status === 'reconciled_applied'
                  ? ' accent'
                  : ' warn'
              }`}
            >
              效果：{effectStatusLabel(receipt.effect_status)}
            </span>
            {receipt.stop_state !== 'none' ? (
              <span className="badge warn">{stopStateLabel(receipt.stop_state)}</span>
            ) : null}
            {receipt.delivery ? (
              <span className="badge accent">
                {deliveryModeShortLabel(receipt.delivery.mode)} · v
                {receipt.delivery.delivery_version}
              </span>
            ) : null}
          </div>

          <dl className="t55-meta-grid">
            <div className="t55-meta-row">
              <dt>结果摘要</dt>
              <dd>{receipt.summary || '-'}</dd>
            </div>
            {receipt.delivery ? (
              <>
                <div className="t55-meta-row">
                  <dt>关联交付绑定</dt>
                  <dd>
                    <span>{deliveryModeLabel(receipt.delivery.mode)}</span>
                    <span className="t55-meta-code">
                      {receipt.delivery.delivery_id} · v{receipt.delivery.delivery_version}
                    </span>
                  </dd>
                </div>
                {receipt.delivery.mode === 'coding_preview' &&
                (receipt.delivery.preview_path || receipt.delivery.patch_digest) ? (
                  <div className="t55-meta-row">
                    <dt>预览与补丁</dt>
                    <dd className="mono">
                      {receipt.delivery.preview_path || '-'}
                      {receipt.delivery.patch_digest
                        ? ` · 补丁 ${formatShortDigest(receipt.delivery.patch_digest)}`
                        : ''}
                    </dd>
                  </div>
                ) : null}
                {receipt.delivery.mode === 'presales_practice' ? (
                  <div className="t55-meta-row">
                    <dt>单店与窗口边界</dt>
                    <dd>
                      获准单店 {receipt.delivery.store || '-'} · 练习窗口（仅填充未发送，证据不记正文）
                    </dd>
                  </div>
                ) : null}
              </>
            ) : null}
            <div className="t55-meta-row">
              <dt>参数摘要</dt>
              <dd className="mono">{receipt.params_summary || '-'}</dd>
            </div>
            <div className="t55-meta-row">
              <dt>目标与修订</dt>
              <dd className="mono">
                {receipt.goal_id} · r{receipt.goal_revision}
              </dd>
            </div>
            <div className="t55-meta-row">
              <dt>驱动版本</dt>
              <dd className="mono">
                {receipt.driver_id} v{receipt.driver_version}（实例 {receipt.driver_instance_id || '-'}）
              </dd>
            </div>
            {receipt.stop_reason ? (
              <div className="t55-meta-row">
                <dt>停止说明</dt>
                <dd>{receipt.stop_reason}</dd>
              </div>
            ) : null}
            {receipt.error_code || receipt.error_message ? (
              <div className="t55-meta-row">
                <dt>异常信息</dt>
                <dd>
                  {receipt.error_message || '-'}
                  {receipt.error_code ? `（${receipt.error_code}）` : ''}
                </dd>
              </div>
            ) : null}
          </dl>

          {showNoRollbackNotice ? (
            <div className="t55-impact-note">
              已生效或效果未知的外部动作不承诺自动撤销；若因断连或超时无法确认结果，请使用「只读核对实际结果」查验，绝不自动重放。
            </div>
          ) : null}
          {receipt.delivery?.mode === 'coding_preview' &&
          receipt.status === 'succeeded' &&
          (receipt.action === 'read' ||
            receipt.action === 'screenshot' ||
            receipt.action === 'input' ||
            !(receipt.assertions && receipt.assertions.length > 0)) ? (
            <div className="t55-impact-note muted">
              核验边界说明：本次「{actionLabel(receipt.action)}
              」单步动作成功仅表示该次外部操作/读取完成，不代表整份业务结果已通过；请结合完整预期断言（如库存 4→low、5→ok）综合判定，且原套件历史保持不变。
            </div>
          ) : null}
          {receipt.delivery?.mode === 'presales_practice' ? (
            <div className="t55-impact-note muted">
              客服练习窗口核验说明：仅将获准单店对客正文填入已授权练习窗口，未执行发送、不携带内部依据，且脱敏证据不记录草稿正文。
            </div>
          ) : null}
        </section>

        {errorMessage ? (
          <div className="status-banner error" role="alert" aria-live="assertive">
            {errorMessage}
          </div>
        ) : null}

        {/* 断言核验结果 */}
        {receipt.assertions?.length ? (
          <section className="t55-section-box" aria-label="预期断言核验结果">
            <h3 className="t55-section-title">预期断言核验（{receipt.assertions.length}）</h3>
            <ul className="t55-event-list">
              {receipt.assertions.map((a, idx) => (
                <li key={a.id || `${a.kind}-${idx}`} className="t55-event-item">
                  <span className={`badge${a.passed ? ' accent' : ' warn'}`}>
                    {a.passed ? (
                      <CheckCircleOutlined aria-hidden="true" />
                    ) : (
                      <CloseCircleOutlined aria-hidden="true" />
                    )}
                    <span>{a.passed ? '通过' : '未通过'}</span>
                  </span>
                  <span className="t55-event-text">
                    <strong>{a.kind}</strong>
                    {a.control_id ? ` [${a.control_id}]` : ''}
                    {a.summary ? `：${a.summary}` : ''}
                    {a.actual_hash ? (
                      <span className="t55-meta-code"> · hash {formatShortDigest(a.actual_hash)}</span>
                    ) : null}
                  </span>
                </li>
              ))}
            </ul>
          </section>
        ) : null}

        {/* 只读核对记录 */}
        {receipt.reconciliations?.length ? (
          <section className="t55-section-box" aria-label="只读核对记录">
            <h3 className="t55-section-title">只读核对记录（{receipt.reconciliations.length}）</h3>
            <ul className="ix-compact-list">
              {receipt.reconciliations.map((rec) => (
                <li key={rec.reconcile_id} className="ix-compact-item">
                  <div className="ix-compact-head">
                    <span className="badge accent">{effectStatusLabel(rec.effect_status)}</span>
                    <span className="field-help">{formatTimestamp(rec.checked_at)}</span>
                  </div>
                  <div className="ix-compact-desc">{rec.summary}</div>
                  {!rec.rollback_promised ? (
                    <div className="field-help">已发生操作不承诺自动撤销。</div>
                  ) : null}
                </li>
              ))}
            </ul>
          </section>
        ) : null}

        {/* 私有证据按需加载（不含路径） */}
        <section className="t55-section-box" aria-label="目标私有证据">
          <h3 className="t55-section-title">目标私有证据（{allEvidence.length}）</h3>
          {allEvidence.length > 0 ? (
            <ul className="ix-compact-list">
              {allEvidence.map(({ stageLabel, ref }) => {
                const loaded = evidenceById[ref.evidence_id];
                const isLoading = Boolean(evidenceLoadingById[ref.evidence_id]);
                const evError = evidenceErrorById[ref.evidence_id];
                const canRenderImg =
                  loaded &&
                  loaded.encoding === 'base64' &&
                  Boolean(loaded.content_base64) &&
                  isSafeImageMediaType(loaded.evidence.media_type);

                return (
                  <li key={ref.evidence_id} className="ix-compact-item">
                    <div className="ix-compact-head">
                      <span className="ix-compact-title">
                        [{stageLabel}] {evidenceKindLabel(ref.kind)} · {ref.summary}
                      </span>
                      <span className="badge mono">
                        {ref.media_type} · {formatByteSize(ref.byte_size)}
                      </span>
                    </div>
                    <div className="field-help">
                      采集时间：{formatTimestamp(ref.captured_at)} · SHA-256{' '}
                      <span className="mono">{formatShortDigest(ref.sha256)}</span>
                    </div>

                    <div className="ix-btn-row">
                      <button
                        type="button"
                        className="btn btn-sm"
                        disabled={!canReadEvidence || isLoading}
                        onClick={() => onLoadEvidence(ref.evidence_id)}
                      >
                        <EyeOutlined aria-hidden="true" />
                        <span>
                          {isLoading
                            ? '读取中...'
                            : loaded
                              ? '重新读取私有证据'
                              : '加载私有证据'}
                        </span>
                      </button>
                    </div>

                    {evError ? (
                      <div className="status-banner error" role="alert" aria-live="assertive">
                        {evError}
                      </div>
                    ) : null}

                    {loaded ? (
                      <>
                        {loaded.encoding === 'utf-8' ? (
                          <pre className="artifact-viewer">{loaded.text ?? '（空文本证据）'}</pre>
                        ) : canRenderImg ? (
                          <img
                            className="ix-evidence-img"
                            src={`data:${loaded.evidence.media_type};base64,${loaded.content_base64}`}
                            alt={`${stageLabel}${evidenceKindLabel(loaded.evidence.kind)}：${loaded.evidence.summary}`}
                          />
                        ) : (
                          <div className="field-help">
                            已核验二进制证据（{loaded.evidence.media_type}，
                            {formatByteSize(loaded.evidence.byte_size)}），当前类型不以内嵌脚本方式渲染。
                          </div>
                        )}
                        {loaded.safe_controls?.length ? (
                          <div className="field-help">
                            <strong>已识别受信控件（已过滤敏感控件）：</strong>
                            {loaded.safe_controls.map(formatControlDisplay).join('；')}
                          </div>
                        ) : null}
                      </>
                    ) : null}
                  </li>
                );
              })}
            </ul>
          ) : (
            <div className="field-help">该回执未附带私有证据引用。</div>
          )}
        </section>

        <details className="t55-source-details">
          <summary>查看技术编号与调度指标</summary>
          <div className="t55-source-body">
            <dl className="t55-meta-grid">
              <div className="t55-meta-row">
                <dt>回执编号</dt>
                <dd className="mono">{receipt.receipt_id}</dd>
              </div>
              <div className="t55-meta-row">
                <dt>提案编号</dt>
                <dd className="mono">{receipt.proposal_id}</dd>
              </div>
              {receipt.approval_id ? (
                <div className="t55-meta-row">
                  <dt>批准收据</dt>
                  <dd className="mono">{receipt.approval_id}</dd>
                </div>
              ) : null}
              {receipt.claim_id ? (
                <div className="t55-meta-row">
                  <dt>领取编号</dt>
                  <dd className="mono">{receipt.claim_id}</dd>
                </div>
              ) : null}
              <div className="t55-meta-row">
                <dt>审批至派发</dt>
                <dd className="mono">{receipt.approval_to_dispatch_ms} ms</dd>
              </div>
              <div className="t55-meta-row">
                <dt>重复回执命中</dt>
                <dd className="mono">{receipt.duplicate_receipt_hits}</dd>
              </div>
              <div className="t55-meta-row">
                <dt>开始 / 结束</dt>
                <dd className="mono">
                  {formatTimestamp(receipt.started_at)} /{' '}
                  {receipt.finished_at ? formatTimestamp(receipt.finished_at) : '进行中'}
                </dd>
              </div>
            </dl>
          </div>
        </details>
      </div>
    </NativeDialog>
  );
}
