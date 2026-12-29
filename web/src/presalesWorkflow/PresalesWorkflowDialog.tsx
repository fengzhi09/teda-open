import { type RefObject, useCallback, useState } from 'react';
import { ReloadOutlined, SafetyCertificateOutlined } from '@ant-design/icons';
import type { TedaWebClient } from '../api/client';
import type { BoardGoal, BoardQuestion, GoalsStartPresalesOut } from '../api/types';
import type { PresalesOpening } from '../api/presalesOpening';
import { NativeDialog } from '../components/NativeDialog';
import { ResourceSuggestionsSection } from '../goalStart/ResourceSuggestionsSection';
import { PresalesQuote } from './PresalesQuote';
import { PresalesLanguageInput } from './PresalesLanguageInput';
import { PresalesDemandForm } from './PresalesDemandForm';
import {
  presalesReplyRefFromDelivery,
  presalesReplyRefFromStart,
  usePresalesReplyLive,
  type PresalesReplyRef,
  type PresalesReplyScope,
} from './presalesReplyRead';
import {
  isPresalesClarifyQuestion,
  resolveEffectiveDeliveryCheck,
} from './presalesWorkflowUtils';
import type { PresalesAnswerInput, PresalesWorkflowController } from './usePresalesWorkflowController';
import {
  classifyDeliveryCheck,
  describeConflicts,
  describeDemandSource,
  demandFormFromDemand,
  describePresalesStatus,
  formatBudgetFen,
  isPresalesDeliveryWithdrawn,
  latestPresalesDelivery,
  presalesDeliveryLabel,
  sanitizePresalesUserText,
} from './presalesWorkflowUtils';
import './presalesWorkflow.css';

export interface PresalesWorkflowDialogProps {
  open: boolean;
  client: TedaWebClient;
  instanceId: string;
  goal: BoardGoal | null;
  composerWords?: string;
  firstReply?: PresalesOpening;
  startResult?: GoalsStartPresalesOut | null;
  formalRef?: PresalesReplyRef | null;
  workspaceId?: string;
  configRevision?: string;
  presalesAccess?: { formalAvailable: boolean; mode: string; authorized: boolean };
  controller: PresalesWorkflowController;
  onClose: () => void;
  onOpenReview?: () => void;
  onOpenScoreQuestion?: (goal: BoardGoal, question: BoardQuestion) => void;
  fallbackFocusRef?: RefObject<HTMLElement | null>;
}

const FIT_OBSERVATION_LABEL: Record<string, string> = {
  in_stock: '当前可售',
  out_of_stock: '缺货',
  wrong_size_in_stock: '其他尺码有货，尺码不符',
  stock_unknown: '库存待核实',
  insufficient_stock: '可售件数不足',
  fit_unresolved: '净体围没有共同尺码',
  guide_missing: '缺少对应尺码表',
  over_budget: '超出预算',
};

function shortDigest(digest?: string): string {
  if (!digest) return '';
  return digest.length > 16 ? `${digest.slice(0, 16)}…` : digest;
}

export function QuestionAnswerForm({
  question,
  answer,
  setAnswer,
  hidePrompt,
}: {
  question: BoardQuestion;
  answer: PresalesAnswerInput;
  setAnswer: (next: PresalesAnswerInput) => void;
  hidePrompt?: boolean;
}) {
  const kind = question.kind;
  const toggle = (id: string) => {
    setAnswer({
      ...answer,
      selectedIds: answer.selectedIds.includes(id)
        ? answer.selectedIds.filter((x) => x !== id)
        : kind === 'single'
          ? [id]
          : [...answer.selectedIds, id],
    });
  };
  return (
    <div className="pw-question" aria-label="待补充的顾客条件">
      {!hidePrompt && <div className="pw-question-prompt">{question.prompt}</div>}
      {question.purpose ? <div className="field-help">{sanitizePresalesUserText(question.purpose)}</div> : null}
      {kind === 'single' || kind === 'multi' ? (
        <div className={kind === 'multi' ? 'pw-options multi' : 'pw-options'} role={kind === 'multi' ? 'group' : 'radiogroup'}>
          {question.options?.map((opt) => {
            const checked = answer.selectedIds.includes(opt.id);
            return (
              <label key={opt.id} className={checked ? 'pw-option selected' : 'pw-option'}>
                <input
                  type={kind === 'multi' ? 'checkbox' : 'radio'}
                  name={`pw-q-${question.id}`}
                  checked={checked}
                  onChange={() => toggle(opt.id)}
                />
                <span>{opt.label || opt.id}</span>
              </label>
            );
          })}
          {question.allow_custom ? (
            <label className={answer.useCustom ? 'pw-option selected' : 'pw-option'}>
              <input
                type={kind === 'multi' ? 'checkbox' : 'radio'}
                name={`pw-q-${question.id}`}
                checked={answer.useCustom}
                onChange={() => setAnswer({ ...answer, useCustom: !answer.useCustom })}
              />
              <span>自填</span>
            </label>
          ) : null}
        </div>
      ) : null}
      {question.allow_custom ? (
        <div className="goal-start-field">
          <label htmlFor={`pw-custom-${question.id}`}>自填答复</label>
          <input
            id={`pw-custom-${question.id}`}
            type="text"
            value={answer.customText}
            onChange={(e) => setAnswer({ ...answer, customText: e.target.value })}
            placeholder="例如 300"
          />
          <div className="field-help">预算按最多两位小数严格解析，300 与 300.01 视为不同预算。</div>
        </div>
      ) : null}
      {kind === 'text' ? (
        <div className="goal-start-field">
          <label htmlFor={`pw-text-${question.id}`}>答复内容</label>
          <textarea
            id={`pw-text-${question.id}`}
            value={answer.text}
            rows={2}
            onChange={(e) => setAnswer({ ...answer, text: e.target.value })}
          />
        </div>
      ) : null}
      {question.allow_empty ? (
        <label className="pw-skip">
          <input
            type="checkbox"
            checked={answer.skipped}
            onChange={(e) => setAnswer({ ...answer, skipped: e.target.checked })}
          />
          <span>顾客暂不确定，跳过此项</span>
        </label>
      ) : null}
    </div>
  );
}

/**
 * 客服草稿工作流弹窗：店铺资料状态 → 顾客条件（可修改）→ 明确发起/重开 → 可见草稿、来源、未满足项、
 * 人工复核提示、评分与历史审计。所有写操作都需用户在本弹窗明确点击；刷新只做只读核实。
 * 草稿经宿主撤回或复核失效后，工作面板不再展示旧草稿正文与逐款依据，仅保留审计版本、撤回原因与原评分。
 */
export function PresalesWorkflowDialog({
  open,
  client,
  instanceId,
  goal,
  composerWords,
  firstReply,
  startResult,
  formalRef,
  workspaceId,
  configRevision,
  presalesAccess,
  controller,
  onClose,
  onOpenReview,
  onOpenScoreQuestion,
  fallbackFocusRef,
}: PresalesWorkflowDialogProps) {
  const {
    form,
    fitChanged,
    setForm,
    mode,
    bindingError,
    materials,
    availability,
    storeBindingError,
    demandOut,
    previewResources,
    previewSuggestion,
    previewManualOptions,
    missingLabels,
    previewLoading,
    result: workflowResult,
    deliveryCheck,
    noMatchOutcome,
    verifying,
    submitting,
    error,
    notice,
    pendingCommand,
    reopenReason,
    setReopenReason,
    reopenWords,
    setReopenWords,
    explicitConfirmed,
    setExplicitConfirmed,
    refresh,
    submitAnswer,
    submitStartOrReopen,
    retryPending,
    resetFormToGoal,
    clearError,
  } = controller;

  const fromWorkbench = composerWords !== undefined;
  const original = goal?.objective?.trim() ?? '';
  const newWords = composerWords && composerWords !== original ? composerWords : '';
  const differentStart = Boolean(newWords && mode === 'start');
  const editedWords = mode === 'reopen' && form.interpretObjective && reopenWords.trim() !== original;
  const wordsChanged = Boolean(newWords || editedWords);
  const [manualOpen, setManualOpen] = useState(false);
  const requiresChoice = fromWorkbench && !form.interpretObjective && !manualOpen;
  const blocked = fromWorkbench && (Boolean(bindingError) || !availability.usable || Boolean(storeBindingError) || differentStart);

  const closeDialog = useCallback(() => {
    if (fromWorkbench && !submitting && !pendingCommand) {
      setExplicitConfirmed(false);
      setManualOpen(false);
      if (form.interpretObjective) setForm({ ...form, interpretObjective: false });
    }
    onClose();
  }, [onClose, fromWorkbench, submitting, pendingCommand, setExplicitConfirmed, setForm, form]);

  const result = workflowResult ?? startResult;
  const delivery = latestPresalesDelivery(goal);
  const effectiveDelivery = delivery ?? result?.delivery ?? null;
  const checkView = classifyDeliveryCheck(deliveryCheck ?? null);
  const deliveryWithdrawn = Boolean(
    effectiveDelivery && isPresalesDeliveryWithdrawn(effectiveDelivery, deliveryCheck),
  );
  const startOutRef = controller.startOut
    ? presalesReplyRefFromStart(controller.startOut, controller.startOut.command_id, workspaceId || '')
    : null;
  const goalCheck = resolveEffectiveDeliveryCheck(goal, deliveryCheck);
  const goalClarify = Boolean(goal?.pending_question && isPresalesClarifyQuestion(goal));
  const restoredRef = goal && delivery && workspaceId
    ? presalesReplyRefFromDelivery(goal, delivery, workspaceId, materials, {
        plainClarify: goalClarify,
        withdrawn: deliveryWithdrawn,
        invalid: goalCheck?.valid === false || goalCheck?.withdrawn === true,
      })
    : null;
  const verifiedAnswerRef = controller.answerReplyRef;
  const answerRefUsable = Boolean(
    verifiedAnswerRef && goal && verifiedAnswerRef.goalId === goal.id &&
    (!goal.pending_question || goal.pending_question.kind === 'score') &&
    !goalClarify && result?.status !== 'ask_user' && !deliveryWithdrawn &&
    goalCheck?.valid !== false && goalCheck?.withdrawn !== true &&
    !controller.submitting && !controller.pendingCommand,
  );
  const rawReplyRef: PresalesReplyRef | null = !open || wordsChanged || fitChanged || mode === 'answer' || goalClarify || result?.status === 'ask_user'
    ? null
    : answerRefUsable && verifiedAnswerRef
      ? verifiedAnswerRef
      : controller.outcomeKind === 'answer'
        ? null
        : result?.status === 'draft' || result?.status === undefined
          ? startOutRef
            ? (deliveryWithdrawn ? null : startOutRef)
            : formalRef
              ? (deliveryWithdrawn || goalCheck?.valid === false ? null : formalRef)
              : controller.outcomeKind === 'history' ? restoredRef : null
          : null;
  const replyRef: PresalesReplyRef | null = rawReplyRef && goal && effectiveDelivery &&
    goal.id === rawReplyRef.goalId &&
    effectiveDelivery.id === rawReplyRef.deliveryId && effectiveDelivery.version === rawReplyRef.deliveryVersion &&
    effectiveDelivery.source_revision === rawReplyRef.sourceRevision &&
    effectiveDelivery.source_digest === rawReplyRef.sourceDigest &&
    goal.spec_revision === rawReplyRef.goalSpecRevision && goal.revision >= rawReplyRef.goalRevision
    ? { ...rawReplyRef, goalRevision: goal.revision }
    : (rawReplyRef && !goal ? rawReplyRef : null);
  const replyScope: PresalesReplyScope = {
    instanceId,
    workspaceId: workspaceId || '',
    configRevision: configRevision || '',
    activeKey: `dialog:${instanceId}:${goal?.id || ''}:${replyRef?.deliveryId || ''}`,
    visible: open,
    formalAvailable: presalesAccess?.formalAvailable !== false,
    mode: presalesAccess?.mode || 'formal',
    authorized: presalesAccess?.authorized !== false,
    store: materials?.store || '',
    team: materials?.team || '',
    materialRevision: materials?.revision ? String(materials.revision) : '',
    materialDigest: materials?.source_digest || '',
    goalId: goal?.id,
    goalRevision: goal?.revision,
    goalSpecRevision: goal?.spec_revision,
    deliveryId: effectiveDelivery?.id,
    deliveryVersion: effectiveDelivery?.version,
    deliveryWithdrawn,
    plainClarify: goalClarify,
  };
  const liveReply = usePresalesReplyLive(client, replyRef, replyScope);
  const draftUsable = Boolean(
    effectiveDelivery &&
      !deliveryWithdrawn && !fitChanged && !wordsChanged &&
      checkView.kind !== 'withdrawn' &&
      checkView.kind !== 'invalid',
  );
  const pendingQuestion = goal?.pending_question ?? null;
  const staleResultHidden = deliveryWithdrawn || checkView.kind === 'invalid' || fitChanged || wordsChanged;
  const followUp = mode === 'answer'
    ? pendingQuestion
    : (firstReply || !goal) && result?.status === 'ask_user' ? result.pending_question : null;
  const evidence = draftUsable
    ? result?.evidence?.length
      ? result.evidence
      : (effectiveDelivery?.evidence ?? [])
    : [];
  const pendingChecks = draftUsable
    ? (result?.pending_checks?.length ? result.pending_checks : (effectiveDelivery?.pending_checks ?? [])).map((item) =>
        sanitizePresalesUserText(item),
      )
    : [];
  const conflicts = describeConflicts(deliveryCheck?.conflicts ?? result?.conflicts);
  const materialsUsable = availability.usable;
  const demandSourceLabel = describeDemandSource(demandOut?.source);

  const primaryLabel =
    mode === 'answer'
      ? '答复并继续生成草稿'
      : mode === 'start'
        ? noMatchOutcome
          ? '修改条件后重新生成'
          : '发起并生成草稿'
        : mode === 'reopen'
          ? '在原目标重开并重新生成'
          : '';

  const section3Title =
    mode === 'answer'
      ? '就地答复并继续原目标'
      : mode === 'score'
        ? '草稿评分'
        : mode === 'reopen'
          ? '在原目标重开'
          : noMatchOutcome
            ? '修改条件后重新生成'
            : '明确发起';

  const statusBadgeText = fitChanged && !deliveryWithdrawn && effectiveDelivery ? '条件修改待确认' : deliveryWithdrawn
    ? checkView.kind === 'withdrawn' || checkView.kind === 'invalid'
      ? checkView.headline
      : '草稿已撤回'
    : !effectiveDelivery && noMatchOutcome
      ? noMatchOutcome.headline
      : checkView.headline;

  const statusBadgeClass =
    fitChanged || deliveryWithdrawn || (!effectiveDelivery && noMatchOutcome) || checkView.kind === 'withdrawn' || checkView.kind === 'invalid'
      ? 'ps-badge warn'
      : checkView.kind === 'valid'
        ? 'ps-badge accent'
        : 'ps-badge';

  const withdrawnReasonText = sanitizePresalesUserText(
    checkView.kind === 'withdrawn' || checkView.kind === 'invalid'
      ? checkView.detail
      : effectiveDelivery?.summary || '价格、库存、资料修订或店铺授权已变化，旧草稿不可沿用。',
  );

  const draftBody = draftUsable && effectiveDelivery && !followUp ? (
    <>
      {liveReply.view.status === 'ready' && liveReply.view.draft ? (
        <>
          <div className="pw-draft" data-testid="pw-draft-text">
            {liveReply.view.draft.split(/\r?\n/).map((line, index) => (
              <p key={index} className="pw-draft-line">{line || '\u00a0'}</p>
            ))}
          </div>
          <div className="pw-first-reply-actions">
            {onOpenReview && (effectiveDelivery.review?.status === 'pending' || effectiveDelivery.review?.status === 'blocked') && (
              <button type="button" className="btn btn-sm" onClick={() => { closeDialog(); onOpenReview(); }}>
                核对并采纳或退回
              </button>
            )}
            <button
              type="button"
              className="btn btn-sm"
              disabled={!replyRef || liveReply.copying}
              onClick={() => void liveReply.copy()}
            >复制草稿</button>
            <span className="field-help">请先人工审核。复制不会发送。</span>
          </div>
          {liveReply.notice ? <span className="field-help" role="status">{liveReply.notice}</span> : null}
        </>
      ) : (
        <div className="status-banner warn" role="status">
          {liveReply.view.status === 'loading'
            ? '正在核对草稿…'
            : (liveReply.view.notice || (result?.status === 'draft' && !replyRef
              ? '已保留本次业务结果；当前回执没有可核验的正式原件命令，暂不可复制正文。'
              : '暂无法读取正式草稿。'))}
        </div>
      )}
      {effectiveDelivery.review?.status === 'accepted' ? (
        <div className="status-banner" role="status">客服已采纳此版本，草稿未外发。</div>
      ) : (
        <div className="status-banner warn">
          <strong>需人工复核：</strong>
          草稿仅供客服审核。可在「客服草稿复核」采纳或退回此版本。
        </div>
      )}
    </>
  ) : null;

  const answerForm = mode === 'answer' && pendingQuestion && (
    <>
      <QuestionAnswerForm key={`${pendingQuestion.id}:${pendingQuestion.question_revision}`} question={pendingQuestion}
        answer={controller.answer} setAnswer={controller.setAnswer} />
      {newWords && (pendingQuestion.kind === 'text' || pendingQuestion.allow_custom) && (
        <button type="button" className="btn btn-sm" disabled={submitting || blocked}
          onClick={() => controller.setAnswer({
            selectedIds: [], skipped: false, useCustom: pendingQuestion.kind !== 'text',
            text: pendingQuestion.kind === 'text' ? newWords : '',
            customText: pendingQuestion.kind === 'text' ? '' : newWords,
          })}>
          用主输入框文字填写答复
        </button>
      )}
      <div className="field-help">答复后会在当前目标继续生成。</div>
    </>
  );

  const footer = (
    <div className="pw-footer">
      <button type="button" className="btn" disabled={submitting} onClick={closeDialog}>
        关闭
      </button>
      <button type="button" className="btn" disabled={previewLoading || verifying || submitting} onClick={() => void refresh()}>
        <ReloadOutlined aria-hidden="true" />
        <span>{previewLoading || verifying ? '核实中...' : '只读核实（不重派）'}</span>
      </button>
      {mode === 'answer' || mode === 'start' || mode === 'reopen' ? (
        <button
          type="button"
          className="btn btn-primary"
          disabled={submitting || previewLoading || Boolean(bindingError) || blocked ||
            (mode !== 'answer' && (!explicitConfirmed || requiresChoice))}
          onClick={() => {
            clearError();
            if (mode === 'answer') void submitAnswer();
            else void submitStartOrReopen();
          }}
        >
          {submitting ? '提交中...' : primaryLabel}
        </button>
      ) : null}
    </div>
  );

  return (
    <NativeDialog
      open={open}
      title="客服草稿：按顾客条件生成可复核草稿"
      onClose={closeDialog}
      footer={footer}
      size="wide"
      closeDisabled={submitting}
      closeLabel="关闭客服草稿"
      fallbackFocusRef={fallbackFocusRef}
    >
      <div className="pw-dialog" data-testid="presales-workflow-dialog">
        {firstReply && !deliveryWithdrawn && checkView.kind !== 'invalid' && result?.status !== 'draft' && !followUp && (
          <div className="field-help" role="status">正在核对草稿…</div>
        )}
        {(followUp || (!staleResultHidden && (draftBody || noMatchOutcome || result?.summary || result?.reason))) && (
          <section className="goal-start-section" aria-label="后续查证结果">
            <h3 className="goal-start-section-title">{followUp ? '待补充的顾客条件' : '后续查证结果'}</h3>
            {followUp
              ? answerForm || <p>{followUp.prompt}</p>
              : draftBody || <p>{sanitizePresalesUserText(noMatchOutcome?.detail || result?.summary || result?.reason || '')}</p>}
          </section>
        )}
        <div role="status" aria-live="polite" className="pw-live">
          {error ? <div className="status-banner error">{sanitizePresalesUserText(error)}</div> : null}
          {notice ? <div className="status-banner warn">{sanitizePresalesUserText(notice)}</div> : null}
          {pendingCommand ? (
            <div className="status-banner warn" role="alert">
              <div>{pendingCommand.message}</div>
              <button type="button" className="btn btn-sm btn-primary" disabled={submitting} onClick={() => void retryPending()}>
                复用原命令核查
              </button>
            </div>
          ) : null}
        </div>

        <section className="goal-start-section" aria-label="店铺、团队与目录状态">
          <h4 className="goal-start-section-title">1. 当前授权店铺与资料状态</h4>
          {fromWorkbench && !materialsUsable ? (
            <div className="status-banner warn" role="status">
              {previewLoading ? '正在核实单店资料…' : <>
                <strong>暂不能生成草稿。</strong> {materials?.kind === 'none' ? '当前没有已发布的单店资料。' : availability.reason}
                <div>请管理员在「客服门店资料」核对授权并预检发布。保留原话，资料就绪后点「只读核实」。</div>
              </>}
            </div>
          ) : materials ? (
            <div className="goal-start-meta-grid">
              <div className="goal-start-meta-item">
                <span className="goal-start-meta-label">店铺</span>
                <strong>{materials.store || '未确认'}</strong>
              </div>
              <div className="goal-start-meta-item">
                <span className="goal-start-meta-label">团队</span>
                <strong>{materials.team || '未确认'}</strong>
              </div>
              <div className="goal-start-meta-item">
                <span className="goal-start-meta-label">目录有效状态</span>
                <strong>
                  {materials.kind_label || materials.kind}
                  {materials.synthetic ? '（合成演示，不可出稿）' : ''}
                </strong>
              </div>
              <div className="goal-start-meta-item">
                <span className="goal-start-meta-label">资料修订</span>
                <strong>
                  {materials.revision || '无'}
                  {materials.source_digest ? ` · ${shortDigest(materials.source_digest)}` : ''}
                </strong>
              </div>
              <div className="goal-start-meta-item">
                <span className="goal-start-meta-label">可用范围</span>
                <strong>{materials.brands?.length ? materials.brands.join('、') : '未声明品牌'}</strong>
              </div>
              <div className="goal-start-meta-item">
                <span className="goal-start-meta-label">时效</span>
                <strong>
                  {materials.expires_at ? `至 ${materials.expires_at}` : '未声明'}
                  {materials.collected_at ? `（采集 ${materials.collected_at}）` : ''}
                </strong>
              </div>
            </div>
          ) : (
            <div className="field-help">{previewLoading ? '正在核实单店资料…' : '尚未取得单店资料状态。'}</div>
          )}
          {!fromWorkbench && !materialsUsable ? <div className="status-banner warn">{availability.reason}</div> : null}
          {materials?.gaps?.length ? (
            <details className="pw-optional">
              <summary>查看店铺资料缺口</summary>
              {materials.gaps.map((g) => sanitizePresalesUserText(g)).join('；')}
            </details>
          ) : null}
          {storeBindingError ? <div className="status-banner error">{storeBindingError}</div> : null}
          <div className="goal-start-scope-box">
            <SafetyCertificateOutlined aria-hidden="true" /> 草稿仅依据当前授权店铺的资料生成，不从其他店铺借用信息；
            不具备发送、下单、收款或跨店搜索能力。
          </div>
          {previewResources && (!fromWorkbench || materialsUsable) ? (
            <div style={{ marginTop: 8 }}>
              <ResourceSuggestionsSection
                compact
                isPresales
                resources={previewResources}
                suggestion={previewSuggestion}
                manualOptions={previewManualOptions}
                presalesMaterials={materials}
                blockingGaps={materials?.gaps ?? []}
              />
            </div>
          ) : null}
        </section>

        <section className="goal-start-section" aria-label="顾客条件">
          <h4 className="goal-start-section-title">2. 顾客原话与条件</h4>
          {newWords && mode !== 'reopen' && (
            <div className="status-banner warn" role="status">
              <strong>主输入框本轮原话（未提交）</strong>
              <div className="pw-first-reply-text">{newWords}</div>
              {differentStart
                ? '这段话与当前目标不同。关闭后点「＋ 目标」，确认新建再点「客服套件」。如要继续原目标，请先清空主输入框。'
                : '这段话尚未写入原目标。请先处理当前问题，其他顾客请用「＋ 目标」另建咨询。'}
            </div>
          )}
          {mode === 'reopen' && newWords && (
            <div className="field-help">原目标记录「{original}」</div>
          )}
          {(original || (mode === 'reopen' && newWords)) && (
            <PresalesLanguageInput
              words={mode === 'reopen' ? reopenWords : original}
              label={mode === 'reopen' ? '本轮顾客续话（作为原目标新原话）' : undefined}
              help={fromWorkbench ? '仅限合成顾客原话。确认生成后才调用已登记的本机模型。也可不勾选，手动核对条件。' : undefined}
              description={mode === 'reopen'
                ? '选用本机模型并确认重开后，这段续话才会替换原话。手动方式只使用下方条件。'
                : undefined}
              enabled={form.interpretObjective === true}
              onToggle={!blocked && (mode === 'start' || mode === 'reopen')
                ? (enabled) => { setManualOpen(false); setForm({ ...form, interpretObjective: enabled }); } : undefined}
              onWordsChange={mode === 'reopen' && form.interpretObjective === true
                ? setReopenWords : undefined}
              disabled={submitting} />
          )}
          {!form.interpretObjective && (
            <details className="pw-optional" open={!fromWorkbench || manualOpen}
              onToggle={event => {
                if (!fromWorkbench) return;
                setManualOpen(event.currentTarget.open);
                if (!event.currentTarget.open) setExplicitConfirmed(false);
              }}>
              <summary>手动核对或修改顾客条件</summary>
              <PresalesDemandForm form={form} onChange={next => {
                setExplicitConfirmed(false);
                setForm(next);
              }} materialsCurrency={materials?.currency} disabled={submitting} />
              <div className="pw-form-actions">
                <button type="button" className="btn btn-sm btn-ghost" disabled={submitting} onClick={resetFormToGoal}>
                  恢复为目标已记录条件
                </button>
              </div>
            </details>
          )}
          {form.interpretObjective && demandOut && (
            <details>
              <summary>核对已记录的结构化条件</summary>
              <PresalesDemandForm form={demandFormFromDemand(demandOut)} onChange={() => undefined}
                materialsCurrency={materials?.currency} disabled />
            </details>
          )}
          {missingLabels.length && (!fromWorkbench || manualOpen || mode === 'answer') ? (
            <div className="status-banner warn" role="status">
              <strong>未满足项：</strong>
              {missingLabels.join('、')}。缺少条件时会先向顾客询问，不会用演示数据替代。
            </div>
          ) : null}
          {(!fromWorkbench || manualOpen) && (demandOut?.budget_fen !== undefined || demandSourceLabel) ? (
            <div className="field-help">
              {demandOut?.budget_fen !== undefined
                ? `当前已记录预算：${formatBudgetFen(demandOut.budget_fen)} ${demandOut.currency ?? ''}（按分严格判定）`
                : ''}
              {demandOut?.budget_fen !== undefined && demandSourceLabel ? ' · ' : ''}
              {demandSourceLabel ? `条件来源类型：${demandSourceLabel}` : ''}
            </div>
          ) : null}
        </section>

        {(!blocked || bindingError || mode === 'answer' || mode === 'score') && <section className="goal-start-section" aria-label="发起与答复">
          <h4 className="goal-start-section-title">3. {section3Title}</h4>
          {bindingError ? <div className="status-banner error">{bindingError}</div> : null}
          {!followUp && answerForm}
          {mode === 'score' && pendingQuestion ? (
            <>
              <div className="status-banner">
                可以先查看草稿和核对报价。评分只记录草稿的帮助度。
              </div>
              {onOpenScoreQuestion && (!fromWorkbench || (
                !blocked && liveReply.view.status === 'ready' && pendingQuestion.score?.delivery_id === effectiveDelivery?.id &&
                pendingQuestion.score?.delivery_version === effectiveDelivery?.version
              )) ? (
                <button type="button" className="btn" onClick={() => onOpenScoreQuestion(goal!, pendingQuestion)}>
                  打开评分
                </button>
              ) : null}
            </>
          ) : null}
          {(mode === 'start' || mode === 'reopen') && !bindingError ? (
            <>
              {mode === 'reopen' ? (
                <div className="goal-start-field">
                  <label htmlFor="pw-reopen-reason">重开原因</label>
                  <input
                    id="pw-reopen-reason"
                    type="text"
                    value={reopenReason}
                    disabled={submitting}
                    onChange={(e) => {
                      setReopenReason(e.target.value);
                      setExplicitConfirmed(false);
                    }}
                    placeholder="例如 顾客放宽预算至 300.01 元重新看款"
                  />
                  <div className="field-help">
                    重开原因仅供内部记录。确认后重新核实本店资料，撤回旧待审稿，保留历史交付和已答评分。
                    {pendingQuestion?.kind === 'score' && '本次尚未作答的评分将取消。'}
                  </div>
                </div>
              ) : noMatchOutcome ? (
                <div className="status-banner warn">
                  上次条件下没有可推荐商品（未放宽条件、未跨店借货）；可在上方调整顾客条件并确认后，在同一原目标重新生成。
                </div>
              ) : (
                <div className="status-banner">
                  发起后将在当前目标内按条件生成待人工审核草稿；条件不完整时会先向顾客提问。
                </div>
              )}
              <label className="goal-start-confirm-box">
                <input
                  type="checkbox"
                  checked={explicitConfirmed}
                  disabled={submitting || requiresChoice || blocked}
                  onChange={(e) => setExplicitConfirmed(e.target.checked)}
                />
                <span>我已核对店铺、顾客条件与验收条件，明确发起生成草稿（不会外发、下单或收款）。</span>
              </label>
            </>
          ) : null}
        </section>}

        {(!fromWorkbench || effectiveDelivery || noMatchOutcome) && <section className="goal-start-section" aria-label="草稿交付与来源">
          <h4 className="goal-start-section-title">4. 草稿、来源与人工复核</h4>
          <div className="pw-check-row" role="status" aria-live="polite">
            <span className={statusBadgeClass}>{statusBadgeText}</span>
            {verifying ? <span className="field-help">正在实时核实价格、库存、修订与授权…</span> : null}
          </div>

          {effectiveDelivery ? (
            <>
              {draftUsable ? (draftBody && !followUp ? null : draftBody) : (fitChanged || wordsChanged) && !deliveryWithdrawn ? (
                <div className="status-banner warn" role="status">
                  {wordsChanged ? '本轮原话已变更。' : '款号查询条件已修改，请确认后在原目标重开。'}旧稿暂停展示。
                </div>
              ) : (
                <div className="status-banner error" role="alert" data-testid="pw-withdrawn-notice">
                  <strong>该草稿已撤回，旧正文与逐款依据已隐藏且不可沿用：</strong>
                  {withdrawnReasonText}
                </div>
              )}

              <div className="goal-start-meta-grid">
                <div className="goal-start-meta-item">
                  <span className="goal-start-meta-label">来源修订</span>
                  <strong>
                    {effectiveDelivery.source_revision || result?.source_revision || '未知'}
                    {effectiveDelivery.source_digest || result?.source_digest
                      ? ` · ${shortDigest(effectiveDelivery.source_digest || result?.source_digest)}`
                      : ''}
                  </strong>
                </div>
                <div className="goal-start-meta-item">
                  <span className="goal-start-meta-label">交付版本</span>
                  <strong>
                    {effectiveDelivery.id} v{effectiveDelivery.version}
                  </strong>
                </div>
                <div className="goal-start-meta-item">
                  <span className="goal-start-meta-label">状态</span>
                  <strong>
                    {presalesDeliveryLabel(effectiveDelivery, deliveryWithdrawn, describePresalesStatus(result))}
                  </strong>
                </div>
              </div>

              {draftUsable && evidence.length ? (
                <details className="pw-evidence" open data-testid="pw-evidence-details">
                  <summary>逐款依据（内部证据，与对客草稿分开）</summary>
                  <ul>
                    {evidence.map((ev, idx) => (
                      <li key={`${idx}-${ev.ref_id ?? ev.source}`}>
                        <span className={`goal-start-pill ${ev.verified ? 'ready' : 'blocked'}`}>
                          {ev.verified ? '已核实' : '待核实'}
                        </span>{' '}
                        {ev.source}
                        {ev.ref_id ? ` · ${ev.ref_id}` : ''}
                        {ev.revision ? ` · ${ev.revision}` : ''}
                        {ev.snippet ? ` — ${ev.snippet}` : ''}
                        {ev.note ? `（${ev.note}）` : ''}
                      </li>
                    ))}
                  </ul>
                </details>
              ) : null}

              {open && draftUsable && goal && delivery?.quote_items?.length ? (
                <PresalesQuote
                  key={JSON.stringify([instanceId, goal.id, goal.revision, delivery.id, delivery.source_revision,
                    delivery.interactive_resource, delivery.quote_items.map(item => item.sku)])}
                  client={client}
                  instanceId={instanceId}
                  goal={goal}
                  delivery={delivery}
                  items={delivery.quote_items}
                />
              ) : null}

              {draftUsable && pendingChecks.length ? (
                <div className="status-banner warn">
                  <strong>待核实项：</strong>
                  {pendingChecks.join('；')}
                </div>
              ) : null}

              {conflicts.length ? (
                <div className="status-banner error" role="alert">
                  <strong>冲突明细：</strong>
                  <ul className="pw-conflicts">
                    {conflicts.map((c, idx) => (
                      <li key={`${idx}-${c}`}>{c}</li>
                    ))}
                  </ul>
                </div>
              ) : null}
            </>
          ) : !noMatchOutcome ? (
            <div className="field-help">{checkView.detail}</div>
          ) : null}
          {noMatchOutcome && !fitChanged && !wordsChanged && (
            <div className="status-banner warn" role="status" data-testid="pw-no-match-notice">
              <div>
                <strong>{noMatchOutcome.kind === 'no_match' ? '当前条件无匹配商品：' : '单店资料待补齐：'}</strong>
                {!firstReply && noMatchOutcome.detail}
              </div>
              {noMatchOutcome.gaps.length ? (
                <ul className="pw-conflicts">
                  {noMatchOutcome.gaps.map((g, idx) => (
                    <li key={`${idx}-${g}`}>{g}</li>
                  ))}
                </ul>
              ) : null}
              {result?.fit_queries?.length && availability.usable &&
                result.materials.store === materials?.store && result.materials.revision === materials?.revision &&
                result.materials.source_digest === materials?.source_digest ? (
                  <details className="pw-evidence">
                    <summary>单店查证记录</summary>
                    {result.fit_queries.map((query) => (
                      <div key={query.id}>
                        <div>店铺 {result.materials.store} · 修订 {query.revision} · 查询 {query.id} · <time dateTime={query.as_of}>{new Date(query.as_of).toLocaleString()}</time></div>
                        <ul>
                          {(query.observations ?? []).map((item, index) => (
                            <li key={index}>
                              {[item.style, item.color, item.size, FIT_OBSERVATION_LABEL[item.state] ?? "可售条件待核实", item.sku, item.guide, item.guide_revision, item.receipt].filter(Boolean).join(' · ')}
                            </li>
                          ))}
                        </ul>
                      </div>
                    ))}
                  </details>
                ) : null}
            </div>
          )}

        </section>}

        {(!fromWorkbench || goal?.deliveries?.length || goal?.scores?.length) ? <section className="goal-start-section" aria-label="历史交付与评分">
          <h4 className="goal-start-section-title">5. 历史交付与评分</h4>
          {goal?.deliveries?.length ? (
            <ul className="pw-history">
              {goal.deliveries.map((d) => (
                <li key={d.id}>
                  v{d.version} · {presalesDeliveryLabel(d, isPresalesDeliveryWithdrawn(d, d.id === effectiveDelivery?.id ? deliveryCheck : null))} · 来源修订 {d.source_revision || '未知'}
                  {d.summary ? ` · ${sanitizePresalesUserText(d.summary)}` : ''}
                </li>
              ))}
            </ul>
          ) : (
            <div className="field-help">暂无历史交付。</div>
          )}
          {goal?.scores?.length ? (
            <ul className="pw-history">
              {goal.scores.map((sc) => (
                <li key={sc.id}>
                  {sc.rater_label || sc.rater_kind} · 草稿 {sc.delivery_id || '未知'} v{sc.delivery_version || '?'} ·{' '}
                  {sc.skipped ? '跳过评分' : `${sc.value ?? '-'} 分${sc.scale_label ? `（${sc.scale_label}）` : ''}`}
                  {sc.comment ? ` · ${sc.comment}` : ''}
                </li>
              ))}
            </ul>
          ) : (
            <div className="field-help">暂无评分记录。</div>
          )}
        </section> : null}
      </div>
    </NativeDialog>
  );
}
