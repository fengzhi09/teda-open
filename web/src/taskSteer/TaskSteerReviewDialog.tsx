import { type RefObject, useId } from 'react';
import {
  CheckCircleOutlined,
  CloseCircleOutlined,
  ExclamationCircleOutlined,
  FileTextOutlined,
  ReloadOutlined,
  SafetyCertificateOutlined,
} from '@ant-design/icons';
import { NativeDialog } from '../components/NativeDialog';
import { buildArtifactReadBinding } from '../api/client';
import type {
  ArtifactReadBinding,
  ArtifactsGetOut,
  TaskArtifactOut,
  TaskDetailOut,
} from '../api/types';
import { taskStageLabel, verificationSourceLabel } from '../t55/pendingUtils';
import { resolveExpectedRun } from './taskSteerUtils';
import { TaskSteerAssertionEditor } from './TaskSteerAssertionEditor';
import {
  formatAssertionSummary,
  steerReviewActionLabel,
  steerReviewStatusLabel,
  validateAssertionDrafts,
} from './taskSteerUtils';
import type { TaskSteerController } from './useTaskSteerController';
import type { TaskSteerReviewAction } from './types';
import './taskSteer.css';

export interface TaskSteerReviewDialogProps {
  controller: TaskSteerController;
  artifact: ArtifactsGetOut | null;
  artifactLoading: boolean;
  /** T60：产物读取被拒绝（错绑、过期、摘要不一致或分页异常）时展示的原因。 */
  artifactError?: string;
  canReadArtifacts: boolean;
  onLoadArtifact: (taskId: string, ref: string, binding?: ArtifactReadBinding) => void;
  fallbackFocusRef?: RefObject<HTMLElement | null>;
}

/**
 * 冻结候选人工复核与补声明式断言复验对话框（F043/T71）：
 * - 明确区分常规执行审批（ui.tasks.permission）与本次冻结候选验收复核（ui.tasks.steer.review）；
 * - 只读展示全部来自当前可信回执的绑定字段（任务、目标修订、运行、授权代次、候选、补丁摘要、复核引用与摘要），不手填任何标识；
 * - 机器检查已失败时严禁人工转绿或复验；绝不自动核准；绝不新开 L2；
 * - 支持在弹窗内直接查看补丁差异与验收报告产物，支持补声明式断言复验、逐项勾选后明确核准或明确驳回；
 * - 支持丢回执只读核对后按原 command_id 重试、过期/失效拦截、Esc 不提交、跨端只读重检与焦点归还。
 */
export function TaskSteerReviewDialog({
  controller,
  artifact,
  artifactLoading,
  artifactError = '',
  canReadArtifacts,
  onLoadArtifact,
  fallbackFocusRef,
}: TaskSteerReviewDialogProps) {
  const reasonId = useId();
  const confirmId = useId();

  const {
    availability,
    reviewOpen,
    reviewTaskDetail,
    reviewAction,
    reviewCheckedSteerIds,
    reviewConfirmedChecked,
    reviewReason,
    reviewAssertionDrafts,
    reviewLoading,
    reviewRefreshing,
    reviewSubmitting,
    reviewError,
    reviewDriftNotice,
    reviewUncertain,
  } = controller;

  const detail: TaskDetailOut | null = reviewTaskDetail;
  const review = detail?.steer?.acceptance?.review ?? null;
  const unverifiedItems =
    review?.unverified_items?.length
      ? review.unverified_items
      : (detail?.steer?.acceptance?.unverified_items ?? []);

  const artifactReadBinding = (art: TaskArtifactOut): ArtifactReadBinding =>
    buildArtifactReadBinding({
      ref: art.ref,
      candidate_id: art.candidate_id ?? review?.candidate_id,
      patch_digest: art.patch_digest ?? review?.patch_digest ?? detail?.coding_sop?.patch_digest,
      verifier_digest:
        art.verifier_digest ??
        review?.verifier_digest ??
        (art.ref.startsWith('report/') ? detail?.verification?.verifier_digest : undefined),
      expectedRun: review?.run || (detail ? resolveExpectedRun(detail) : ''),
      expectedPatchDigest: review?.patch_digest ?? detail?.coding_sop?.patch_digest,
      expectedVerifierDigest:
        art.ref.startsWith('report/')
          ? review?.verifier_digest ?? detail?.verification?.verifier_digest
          : undefined,
    });

  const artifactVerifierBound = artifact
    ? artifact.ref.startsWith('report/')
      ? Boolean(
          review?.verifier_digest &&
            artifact.binding?.verifier_digest === review.verifier_digest,
        )
      : !artifact.binding?.verifier_digest ||
        artifact.binding.verifier_digest === review?.verifier_digest
    : false;

  const artifactBindingMatchesReview = Boolean(
    artifact?.binding &&
      detail &&
      review &&
      artifact.binding.task_id === detail.task_id &&
      artifact.binding.ref === artifact.ref &&
      artifact.binding.current_run &&
      artifact.binding.verified &&
      artifact.binding.run === review.run &&
      artifact.binding.candidate_id === review.candidate_id &&
      artifact.binding.patch_digest === review.patch_digest &&
      artifactVerifierBound,
  );

  const isPendingStage =
    detail?.stage === 'pending_review' &&
    Boolean(review) &&
    (review?.status === 'pending' || review?.status === 'expired');

  const machineFailed = Boolean(review && !review.machine_passed);
  const reviewExpired = Boolean(review && (review.expired || review.status === 'expired'));

  const canChooseReverify = Boolean(
    isPendingStage && review && review.machine_passed && review.can_reverify,
  );
  const canChooseApprove = Boolean(
    isPendingStage && review && review.machine_passed && review.can_approve && !reviewExpired,
  );
  const canChooseReject = Boolean(isPendingStage && review && review.can_reject);

  const assertionValidation = validateAssertionDrafts(reviewAssertionDrafts);
  const allUnverifiedChecked =
    unverifiedItems.length === 0 ||
    unverifiedItems.every((item) => reviewCheckedSteerIds.includes(item.steer_id));
  const checkedCount = unverifiedItems.filter((item) =>
    reviewCheckedSteerIds.includes(item.steer_id),
  ).length;

  const canSubmit = (() => {
    if (
      reviewSubmitting ||
      reviewRefreshing ||
      reviewLoading ||
      Boolean(reviewUncertain) ||
      !availability.review ||
      !isPendingStage ||
      !review ||
      !review.permission_ref ||
      !review.review_digest ||
      !reviewConfirmedChecked
    ) {
      return false;
    }
    if (reviewAction === 'reverify') {
      return (
        canChooseReverify &&
        reviewAssertionDrafts.length > 0 &&
        assertionValidation.valid &&
        assertionValidation.assertions.length > 0
      );
    }
    if (reviewAction === 'approve') {
      return canChooseApprove && allUnverifiedChecked;
    }
    return canChooseReject;
  })();

  const submitLabel = (() => {
    if (reviewSubmitting) {
      if (reviewAction === 'reverify') return '复验中...';
      if (reviewAction === 'approve') return '核准中...';
      return '驳回中...';
    }
    if (reviewAction === 'reverify') return '提交补断言复验（不新开 L2）';
    if (reviewAction === 'approve') return '明确人工核准冻结候选';
    return '明确驳回冻结候选';
  })();

  const footer = (
    <div className="ts-dialog-footer">
      <span className="ts-footer-note">
        关闭或按 Esc 不会提交复核，也不会发送给顾问；绝不自动核准，绝不新开 L2。
      </span>
      <button
        type="button"
        className="btn btn-sm"
        disabled={reviewRefreshing || reviewSubmitting || !detail}
        onClick={() => void controller.refreshReviewCrossClient()}
      >
        <ReloadOutlined aria-hidden="true" />
        <span>{reviewRefreshing ? '核对中...' : '跨端只读重检'}</span>
      </button>
      <button
        type="button"
        className="btn btn-sm btn-ghost"
        onClick={controller.closeReview}
      >
        关闭
      </button>
      {isPendingStage ? (
        <button
          type="button"
          className={`btn btn-sm ${
            reviewAction === 'reject' ? 'btn-danger' : 'btn-primary'
          }`}
          disabled={!canSubmit}
          onClick={() => void controller.submitReview()}
        >
          {reviewAction === 'reject' ? (
            <CloseCircleOutlined aria-hidden="true" />
          ) : (
            <CheckCircleOutlined aria-hidden="true" />
          )}
          <span>{submitLabel}</span>
        </button>
      ) : null}
    </div>
  );

  const actions: Array<{
    id: TaskSteerReviewAction;
    label: string;
    enabled: boolean;
    hint: string;
  }> = [
    {
      id: 'reverify',
      label: '补声明式断言复验',
      enabled: canChooseReverify,
      hint: '在同一冻结候选上用可信声明式断言做机器复验，不重新运行 L2。',
    },
    {
      id: 'approve',
      label: '逐项核对后人工核准',
      enabled: canChooseApprove,
      hint: '仅当既有机器检查全部通过且未过期时可用；独立记录为人工核准来源。',
    },
    {
      id: 'reject',
      label: '明确驳回候选',
      enabled: canChooseReject,
      hint: '驳回当前冻结候选并记录理由，不放行交付。',
    },
  ];

  return (
    <NativeDialog
      open={reviewOpen}
      title="冻结候选人工复核（补充要求验收 · 非执行审批）"
      onClose={controller.closeReview}
      footer={footer}
      size="wide"
      closeLabel="关闭"
      fallbackFocusRef={fallbackFocusRef}
    >
      <div className="ts-dialog-scroll" data-testid="task-steer-review-dialog">
        <div role="status" aria-live="polite" className="ts-live-region">
          {reviewLoading ? '正在只读拉取冻结候选最新可信回执...' : ''}
          {!reviewLoading && reviewRefreshing ? '正在跨端只读重检冻结候选状态...' : ''}
          {!reviewLoading && !reviewRefreshing && reviewDriftNotice ? reviewDriftNotice : ''}
        </div>

        <div className="ts-note ts-review-distinction" data-testid="ts-review-distinction">
          <SafetyCertificateOutlined aria-hidden="true" />{' '}
          <strong>本次操作为冻结候选补充要求验收复核（区别于常规执行审批）：</strong>
          所有运行、候选、补丁与复核引用均严格绑定当前可信回执，无需且禁止手填；所有动作均在同一冻结候选上结算，绝不新开 L2 执行。
        </div>

        {!availability.review ? (
          <div className="status-banner warn" role="alert">
            当前后台未开放冻结候选复核接口（ui.tasks.steer.review）
            {availability.unavailableReasons['ui.tasks.steer.review']
              ? `：${availability.unavailableReasons['ui.tasks.steer.review']}`
              : '，仅可只读查看。'}
          </div>
        ) : null}

        {reviewError ? (
          <div className="status-banner error" role="alert">
            {reviewError}
          </div>
        ) : null}

        {machineFailed ? (
          <div className="status-banner error" role="alert" data-testid="ts-review-machine-failed">
            <ExclamationCircleOutlined aria-hidden="true" />{' '}
            <strong>既有机器检查未通过，禁止人工核准或转绿：</strong>
            {review?.blocked_reason || review?.machine_summary || '请仅查看结果或明确驳回。'}
          </div>
        ) : null}

        {reviewExpired && !machineFailed ? (
          <div className="status-banner warn" role="alert" data-testid="ts-review-expired">
            <ExclamationCircleOutlined aria-hidden="true" />{' '}
            <strong>人工复核审批已过期：</strong>
            {review?.blocked_reason || '不能凭旧审批直接核准，可补充声明式断言复验或明确驳回。'}
          </div>
        ) : null}

        {reviewUncertain ? (
          <section
            className="ts-section ts-uncertain"
            aria-label="复核提交结果未知核对"
            data-testid="ts-review-uncertain-box"
          >
            <h3 className="ts-section-title">复核提交结果未知（未自动重发）</h3>
            <div className="ts-note">
              命令编号 <span className="mono">{reviewUncertain.commandId}</span> 未收到确定回执：
              {reviewUncertain.reason}。已停止自动重发，请先只读核对原任务。
            </div>
            {reviewUncertain.verifiedSummary ? (
              <div className="status-banner" role="status">
                {reviewUncertain.verifiedSummary}
                {reviewUncertain.verifiedAt ? `（核对时间 ${reviewUncertain.verifiedAt}）` : ''}
              </div>
            ) : null}
            <div className="ts-inline-actions">
              <button
                type="button"
                className="btn btn-sm btn-primary"
                disabled={reviewRefreshing || reviewSubmitting}
                onClick={() => void controller.verifyReviewUncertainReadOnly()}
              >
                <ReloadOutlined aria-hidden="true" />
                <span>{reviewRefreshing ? '核对中...' : '只读核对原任务'}</span>
              </button>
              {reviewUncertain.canRetrySameCommand ? (
                <button
                  type="button"
                  className="btn btn-sm"
                  disabled={reviewSubmitting || reviewRefreshing}
                  onClick={() => void controller.retryReviewUncertainSameCommand()}
                >
                  按原命令编号重试（{reviewUncertain.commandId}）
                </button>
              ) : null}
              <button
                type="button"
                className="btn btn-sm btn-ghost"
                disabled={reviewSubmitting}
                onClick={controller.dismissReviewUncertain}
              >
                收起提示
              </button>
            </div>
          </section>
        ) : null}

        {detail && review ? (
          <>
            <section className="ts-section" aria-label="冻结候选与可信回执绑定">
              <h3 className="ts-section-title">冻结候选与原任务绑定（只读可信回执）</h3>
              <div className="ts-summary-strip">
                <span className={`badge ${isPendingStage ? 'warn' : 'accent'}`}>
                  复核状态：{steerReviewStatusLabel(review.status)}
                </span>
                {review.source ? (
                  <span className="badge">
                    验收来源：{verificationSourceLabel(review.source)}
                  </span>
                ) : null}
                <span className="badge mono">
                  任务 {detail.task_id} · r{detail.revision}（{taskStageLabel(detail.stage)}）
                </span>
              </div>

              <dl className="ts-prop-list">
                <div className="ts-prop-row">
                  <dt>原任务目标</dt>
                  <dd>{detail.goal || '（空）'}</dd>
                </div>
                <div className="ts-prop-row">
                  <dt>目标与目标修订</dt>
                  <dd className="mono">
                    {review.goal_id || detail.coding_sop?.goal_id || '未绑定目标'}
                    {review.goal_revision ? ` · 修订 ${review.goal_revision}` : ''}
                  </dd>
                </div>
                <div className="ts-prop-row">
                  <dt>工作区与实例</dt>
                  <dd className="mono">
                    {detail.workspace_label || review.workspace_ref || detail.workspace_ref || '未知'}
                    {review.workspace_ref ? ` · ${review.workspace_ref}` : ''}
                    {detail.instance_id ? ` · 实例 ${detail.instance_id}` : ''}
                  </dd>
                </div>
                <div className="ts-prop-row">
                  <dt>绑定运行 / 授权代次</dt>
                  <dd className="mono">
                    {review.run} · epoch {review.grant_epoch}
                  </dd>
                </div>
                <div className="ts-prop-row">
                  <dt>冻结候选标识</dt>
                  <dd className="mono">{review.candidate_id}</dd>
                </div>
                <div className="ts-prop-row">
                  <dt>补丁摘要（patch_digest）</dt>
                  <dd className="mono">{review.patch_digest}</dd>
                </div>
                {review.snapshot_digest ? (
                  <div className="ts-prop-row">
                    <dt>快照摘要</dt>
                    <dd className="mono">{review.snapshot_digest}</dd>
                  </div>
                ) : null}
                {review.verifier_digest ? (
                  <div className="ts-prop-row">
                    <dt>验收器摘要</dt>
                    <dd className="mono">{review.verifier_digest}</dd>
                  </div>
                ) : null}
                <div className="ts-prop-row">
                  <dt>复核许可引用</dt>
                  <dd className="mono">{review.permission_ref}</dd>
                </div>
                <div className="ts-prop-row">
                  <dt>复核绑定摘要</dt>
                  <dd className="mono">{review.review_digest}</dd>
                </div>
                {review.expires_at ? (
                  <div className="ts-prop-row">
                    <dt>人工核准有效期至</dt>
                    <dd className="mono">
                      {review.expires_at}
                      {reviewExpired ? '（已过期）' : ''}
                    </dd>
                  </div>
                ) : null}
              </dl>
            </section>

            <section className="ts-section" aria-label="既有机器验收结果">
              <h3 className="ts-section-title">既有机器验收结果（不可人工转绿）</h3>
              <div className="ts-summary-strip">
                <span className={`badge ${review.machine_passed ? 'accent' : 'warn'}`}>
                  机器检查：{review.machine_passed ? '既有机器检查已通过' : '机器检查未通过'}
                </span>
                {review.machine_verdict ? (
                  <span className="badge mono">机器裁定 {review.machine_verdict}</span>
                ) : null}
              </div>
              {review.machine_summary ? (
                <div className="ts-note">{review.machine_summary}</div>
              ) : null}
              {detail.coding_sop?.checks?.length ? (
                <ul className="ts-check-list">
                  {detail.coding_sop.checks.map((chk) => (
                    <li key={chk.kind} className="ts-check-item">
                      <span className="mono">{chk.kind}</span>
                      <span className={`badge ${chk.status === 'pass' ? 'accent' : 'warn'}`}>
                        {chk.status}
                      </span>
                      {chk.summary ? <span>{chk.summary}</span> : null}
                    </li>
                  ))}
                </ul>
              ) : null}
              {detail.coding_sop?.changed_paths?.length ? (
                <div className="field-help">
                  变更文件：<span className="mono">{detail.coding_sop.changed_paths.join('、')}</span>
                </div>
              ) : null}
            </section>

            <section className="ts-section" aria-label="核对冻结候选差异与产物">
              <h3 className="ts-section-title">核对差异与冻结产物（只读）</h3>
              {detail.artifacts?.length ? (
                <div className="ts-inline-actions">
                  {detail.artifacts.map((art) => (
                    <button
                      key={art.ref}
                      type="button"
                      className="btn btn-sm"
                      disabled={!canReadArtifacts || artifactLoading}
                      onClick={() =>
                        onLoadArtifact(detail.task_id, art.ref, artifactReadBinding(art))
                      }
                    >
                      <FileTextOutlined aria-hidden="true" />
                      <span>查看 {art.ref}</span>
                    </button>
                  ))}
                </div>
              ) : (
                <div className="field-help">当前任务暂无可浏览产物列表。</div>
              )}
              {artifactError ? (
                <div className="status-banner error" role="alert" data-testid="ts-review-artifact-error">
                  {artifactError}
                </div>
              ) : null}
              {artifact && artifact.task_id === detail.task_id ? (
                artifactBindingMatchesReview ? (
                  <>
                    <div
                      className="field-help"
                      data-testid="ts-review-artifact-binding"
                      role="status"
                      aria-live="polite"
                    >
                      已核对产物绑定：运行{' '}
                      <span className="mono">{artifact.binding?.run}</span> · 候选{' '}
                      <span className="mono">{artifact.binding?.candidate_id}</span> · 补丁{' '}
                      <span className="mono">{artifact.binding?.patch_digest}</span>
                      {artifact.binding?.verifier_digest ? (
                        <>
                          {' '}
                          · 验收器{' '}
                          <span className="mono">{artifact.binding.verifier_digest}</span>
                        </>
                      ) : null}
                    </div>
                    <pre
                      className="artifact-viewer ts-review-artifact"
                      data-testid="ts-review-artifact"
                    >
                      {artifact.content ?? artifact.data ?? '（空产物）'}
                    </pre>
                  </>
                ) : (
                  <div
                    className="status-banner warn"
                    role="alert"
                    data-testid="ts-review-artifact-unverified"
                  >
                    {artifact.binding
                      ? '产物绑定与当前复核候选不一致，已拒绝展示。'
                      : '产物未返回绑定摘要，无法核对运行、候选、补丁与验收器，未核实。'}
                  </div>
                )
              ) : null}
            </section>

            <section className="ts-section" aria-label="尚未核实的补充要求明细">
              <h3 className="ts-section-title">
                尚未核实的补充要求（{unverifiedItems.length} 项）
                {reviewAction === 'approve' && isPendingStage && unverifiedItems.length > 0
                  ? ` · 已逐项核对 ${checkedCount} / ${unverifiedItems.length}`
                  : ''}
              </h3>
              {unverifiedItems.length === 0 ? (
                <div className="field-help">无待逐项核对明细。</div>
              ) : (
                <ul className="ts-unverified-list" data-testid="ts-review-unverified-list">
                  {unverifiedItems.map((item) => {
                    const checked = reviewCheckedSteerIds.includes(item.steer_id);
                    const showCheckbox = isPendingStage && reviewAction === 'approve' && canChooseApprove;
                    return (
                      <li key={item.steer_id} className="ts-unverified-item">
                        {showCheckbox ? (
                          <label className="ts-unverified-check">
                            <input
                              type="checkbox"
                              checked={checked}
                              disabled={reviewSubmitting}
                              onChange={(e) =>
                                controller.toggleReviewSteerItem(item.steer_id, e.target.checked)
                              }
                            />
                            <div className="ts-unverified-body">
                              <div className="ts-unverified-meta">
                                <span className="badge mono">{item.steer_id}</span>
                                {item.goal_revision ? (
                                  <span className="mono">目标修订 {item.goal_revision}</span>
                                ) : null}
                                {item.applied_run ? (
                                  <span className="mono">
                                    运行 {item.applied_run}
                                    {item.applied_revision ? ` · r${item.applied_revision}` : ''}
                                  </span>
                                ) : null}
                              </div>
                              <div className="ts-unverified-text">{item.addition}</div>
                            </div>
                          </label>
                        ) : (
                          <div className="ts-unverified-body">
                            <div className="ts-unverified-meta">
                              <span className="badge mono">{item.steer_id}</span>
                              {item.goal_revision ? (
                                <span className="mono">目标修订 {item.goal_revision}</span>
                              ) : null}
                              {item.applied_run ? (
                                <span className="mono">
                                  运行 {item.applied_run}
                                  {item.applied_revision ? ` · r${item.applied_revision}` : ''}
                                </span>
                              ) : null}
                            </div>
                            <div className="ts-unverified-text">{item.addition}</div>
                          </div>
                        )}
                      </li>
                    );
                  })}
                </ul>
              )}
            </section>

            {review.assertion_checks?.length ? (
              <section
                className="ts-section"
                aria-label="补断言机器复验结果"
                data-testid="ts-review-assertion-checks"
              >
                <h3 className="ts-section-title">补断言机器复验明细</h3>
                {review.assertion_digest ? (
                  <div className="field-help mono">断言摘要：{review.assertion_digest}</div>
                ) : null}
                <ul className="ts-check-list">
                  {review.assertion_checks.map((chk, idx) => (
                    <li key={`${chk.name}-${chk.path}-${idx}`} className="ts-check-item">
                      <span className={`badge ${chk.ok ? 'accent' : 'warn'}`}>
                        {chk.ok ? '通过' : '未通过'}
                      </span>
                      <span className="mono">
                        {chk.name || chk.kind} · {chk.path}
                      </span>
                      {chk.reason ? <span>{chk.reason}</span> : null}
                    </li>
                  ))}
                </ul>
              </section>
            ) : null}

            {!isPendingStage ? (
              <section className="ts-section" aria-label="复核结算结论">
                <h3 className="ts-section-title">复核结论（只读归档）</h3>
                <dl className="ts-prop-list">
                  <div className="ts-prop-row">
                    <dt>最终状态</dt>
                    <dd>{steerReviewStatusLabel(review.status)}</dd>
                  </div>
                  {review.decision ? (
                    <div className="ts-prop-row">
                      <dt>复核动作</dt>
                      <dd className="mono">{review.decision}</dd>
                    </div>
                  ) : null}
                  {review.approver ? (
                    <div className="ts-prop-row">
                      <dt>复核人</dt>
                      <dd>{review.approver}</dd>
                    </div>
                  ) : null}
                  {review.reason ? (
                    <div className="ts-prop-row">
                      <dt>复核说明</dt>
                      <dd>{review.reason}</dd>
                    </div>
                  ) : null}
                  {review.command_id ? (
                    <div className="ts-prop-row">
                      <dt>命令编号</dt>
                      <dd className="mono">{review.command_id}</dd>
                    </div>
                  ) : null}
                  {review.decided_at ? (
                    <div className="ts-prop-row">
                      <dt>结算时间</dt>
                      <dd className="mono">{review.decided_at}</dd>
                    </div>
                  ) : null}
                </dl>
                {review.added_assertions?.length ? (
                  <div className="field-help">
                    已附复验断言：{review.added_assertions.map(formatAssertionSummary).join('；')}
                  </div>
                ) : null}
              </section>
            ) : (
              <section className="ts-section" aria-label="选择本次复核动作">
                <h3 className="ts-section-title">选择冻结候选复核动作</h3>
                <div className="ts-action-tabs" role="radiogroup" aria-label="冻结候选复核动作">
                  {actions.map((item) => (
                    <label
                      key={item.id}
                      className={`ts-action-option${reviewAction === item.id ? ' is-active' : ''}${
                        !item.enabled ? ' is-disabled' : ''
                      }`}
                    >
                      <input
                        type="radio"
                        name="ts-review-action"
                        value={item.id}
                        checked={reviewAction === item.id}
                        disabled={!item.enabled || reviewSubmitting}
                        onChange={() => controller.setReviewAction(item.id)}
                      />
                      <div>
                        <div className="ts-action-option-title">{item.label}</div>
                        <div className="field-help">{item.hint}</div>
                      </div>
                    </label>
                  ))}
                </div>

                {reviewAction === 'reverify' ? (
                  <div className="ts-review-subblock">
                    <div className="field-label">补充可信声明式验收断言（至少 1 条）</div>
                    <TaskSteerAssertionEditor
                      drafts={reviewAssertionDrafts}
                      onChange={controller.setReviewAssertionDrafts}
                      disabled={reviewSubmitting || !canChooseReverify}
                      emptyHint="请至少添加 1 条声明式断言，后台将直接对当前冻结候选求值（不新开 L2）。"
                      addLabel="添加复验断言"
                      idPrefix="ts-review-asrt"
                      testId="ts-review-assertion-editor"
                    />
                  </div>
                ) : null}

                {reviewAction === 'approve' && unverifiedItems.length > 0 && !allUnverifiedChecked ? (
                  <div className="status-banner warn" role="status">
                    请先在上方「尚未核实的补充要求」列表中逐项勾选全部 {unverifiedItems.length} 项（当前已核对 {checkedCount} 项），再勾选最终确认。
                  </div>
                ) : null}

                <div className="ts-form-row">
                  <label htmlFor={reasonId} className="field-label">
                    复核说明 / 理由（可选，最多 1024 字节）
                  </label>
                  <textarea
                    id={reasonId}
                    className="composer-textarea ts-textarea"
                    rows={2}
                    value={reviewReason}
                    disabled={reviewSubmitting}
                    placeholder={
                      reviewAction === 'reject'
                        ? '说明驳回原因与未满足的补充要求...'
                        : reviewAction === 'approve'
                          ? '说明人工逐项核对的依据...'
                          : '说明补充声明式断言的验收依据...'
                    }
                    onChange={(e) => controller.setReviewReason(e.target.value)}
                  />
                </div>

                <label className="ts-confirm-check" htmlFor={confirmId}>
                  <input
                    id={confirmId}
                    type="checkbox"
                    checked={reviewConfirmedChecked}
                    disabled={
                      reviewSubmitting ||
                      Boolean(reviewUncertain) ||
                      (reviewAction === 'approve' && (!canChooseApprove || !allUnverifiedChecked)) ||
                      (reviewAction === 'reverify' && !canChooseReverify) ||
                      (reviewAction === 'reject' && !canChooseReject)
                    }
                    onChange={(e) => controller.setReviewConfirmedChecked(e.target.checked)}
                  />
                  <span>
                    我已核对冻结候选（<span className="mono">{review.candidate_id}</span>）、补丁摘要、机器结果与未核实明细，明确确认执行「
                    {steerReviewActionLabel(reviewAction)}」。
                  </span>
                </label>
              </section>
            )}
          </>
        ) : (
          <div className="status-banner warn" role="status">
            {reviewLoading
              ? '正在加载冻结候选复核信息...'
              : '未找到当前任务的冻结候选复核记录，请点击「跨端只读重检」。'}
          </div>
        )}
      </div>
    </NativeDialog>
  );
}
