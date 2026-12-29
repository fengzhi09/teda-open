import { useEffect, useId, useState, type FormEvent } from 'react';
import { NativeDialog } from '../components/NativeDialog';
import { prefsSummary, microsToInputString, msToSecondsInput, parseAmountToMicros, parseSecondsToMs } from './taskBudgetUtils';
import { GapList, ReferenceOnlyNote } from './TaskBudgetSummary';
import type { TaskBudgetFuncAvailability, TaskBudgetPrefs, TaskBudgetPrefsOut } from './types';
import './taskBudget.css';

export interface TaskBudgetPrefsDialogProps {
  open: boolean;
  prefsOut: TaskBudgetPrefsOut | null;
  loading: boolean;
  availability: TaskBudgetFuncAvailability;
  submitting: boolean;
  errorMessage: string;
  onClose: () => void;
  onSave: (prefs: TaskBudgetPrefs) => void;
  onRefresh?: () => void;
}

/**
 * 全局任务预算偏好（宿主设置，经 ui.task_budget.prefs_get/set 读写）：
 * - 默认关闭；开启后新任务未显式覆盖时继承；
 * - 小额免提醒需同时开启参考费用提醒，且仅在参考价已知时生效；
 * - 网页会话无权修改时只读展示并说明原因，不伪造控件。
 */
export function TaskBudgetPrefsDialog({
  open,
  prefsOut,
  loading,
  availability,
  submitting,
  errorMessage,
  onClose,
  onSave,
  onRefresh,
}: TaskBudgetPrefsDialogProps) {
  const formId = useId();
  const prefs = prefsOut?.prefs;
  const canEdit = availability.prefsSet;
  const [enabled, setEnabled] = useState(false);
  const [costEnabled, setCostEnabled] = useState(false);
  const [smallExempt, setSmallExempt] = useState(false);
  const [currency, setCurrency] = useState('CNY');
  const [smallLimit, setSmallLimit] = useState('');
  const [callTimeout, setCallTimeout] = useState('');
  const [idleTimeout, setIdleTimeout] = useState('');
  const [maxCumulative, setMaxCumulative] = useState('');
  const [stopInFlight, setStopInFlight] = useState(false);
  const [formError, setFormError] = useState('');
  const [hydratedRev, setHydratedRev] = useState(-1);

  useEffect(() => {
    if (!open) {
      setHydratedRev(-1);
      setFormError('');
    }
  }, [open]);

  // 首次拿到后台偏好后同步表单；保存成功后以回执为准重新同步
  const hydratedRevision = prefs?.revision ?? -1;
  if (open && prefs && hydratedRev !== hydratedRevision) {
    setEnabled(Boolean(prefs.enabled));
    setCostEnabled(Boolean(prefs.cost_enabled));
    setSmallExempt(Boolean(prefs.small_amount_exempt));
    setCurrency(prefs.currency || 'CNY');
    setSmallLimit(microsToInputString(prefs.small_amount_limit_micros));
    setCallTimeout(msToSecondsInput(prefs.call_timeout_ms));
    setIdleTimeout(msToSecondsInput(prefs.idle_timeout_ms));
    setMaxCumulative(msToSecondsInput(prefs.max_cumulative_ms));
    setStopInFlight(Boolean(prefs.stop_in_flight_on_time_limit));
    setHydratedRev(hydratedRevision);
  }

  const handleSubmit = (e: FormEvent) => {
    e.preventDefault();
    setFormError('');
    const next: TaskBudgetPrefs = {
      enabled,
      cost_enabled: costEnabled,
      small_amount_exempt: smallExempt,
      currency,
      revision: prefs?.revision ?? 0,
    };
    if (smallExempt && !costEnabled) {
      setFormError('开启小额免提醒必须同时开启参考费用提醒。');
      return;
    }
    if (costEnabled) {
      const micros = parseAmountToMicros(smallLimit);
      if (micros === null) {
        setFormError('小额免提醒金额格式无效：最多 6 位小数。');
        return;
      }
      if (micros > 0) next.small_amount_limit_micros = micros;
    }
    const callMs = parseSecondsToMs(callTimeout);
    const idleMs = parseSecondsToMs(idleTimeout);
    const cumMs = parseSecondsToMs(maxCumulative);
    if (callMs === null || idleMs === null || cumMs === null) {
      setFormError('时间阈值格式无效：请填写秒数，最多 3 位小数。');
      return;
    }
    if (callMs > 0) next.call_timeout_ms = callMs;
    if (idleMs > 0) next.idle_timeout_ms = idleMs;
    if (cumMs > 0) next.max_cumulative_ms = cumMs;
    if (stopInFlight) next.stop_in_flight_on_time_limit = true;
    onSave(next);
  };

  const unavailableReason =
    availability.unavailableReasons['ui.task_budget.prefs_set'] ||
    availability.unavailableReasons['ui.task_budget.prefs_get'] ||
    '当前网页会话或后台未开放该设置。';

  return (
    <NativeDialog
      open={open}
      title="全局任务预算偏好"
      onClose={onClose}
      size="wide"
      footer={
        <>
          {availability.prefsGet && onRefresh ? (
            <button type="button" className="btn btn-ghost" disabled={submitting || loading} onClick={onRefresh}>
              {loading ? '读取中...' : '重新读取'}
            </button>
          ) : null}
          <button type="button" className="btn" disabled={submitting} onClick={onClose}>
            关闭
          </button>
          {canEdit ? (
            <button type="submit" form={formId} className="btn btn-primary" disabled={submitting || loading}>
              {submitting ? '保存中...' : '保存偏好'}
            </button>
          ) : null}
        </>
      }
    >
      <div className="tb-dialog-scroll" tabIndex={0} role="region" aria-label="全局预算偏好正文">
        <div aria-live="polite">
          {errorMessage ? (
            <div className="status-banner error" role="alert">
              {errorMessage}
            </div>
          ) : null}
        </div>
        {prefs && <p role="status"><strong>当前设置 · {prefsSummary(prefs)}</strong></p>}
        <p className="field-help">只影响今后新建的受管任务。单轮咨询单独核对，本次任务设置优先于默认值。</p>

        {!availability.prefsGet ? (
          <div className="status-banner warn" role="status">
            当前后台未提供全局预算偏好读取：{unavailableReason}
          </div>
        ) : null}
        {!canEdit ? (
          <div className="status-banner warn" role="status">
            当前网页会话无权修改宿主预算偏好，只能查看。{unavailableReason} 如需调整，请在本机受信宿主的设置中修改。
          </div>
        ) : null}

        {loading && !prefsOut ? (
          <div className="field-help" role="status">
            正在读取宿主预算偏好...
          </div>
        ) : null}

        {prefsOut ? (
          <form id={formId} className="tb-form" onSubmit={handleSubmit} noValidate>
            <div className="tb-form-row">
              <label className="tb-check">
                <input type="checkbox" checked={enabled} disabled={!canEdit} onChange={(e) => setEnabled(e.target.checked)} />
                <span>默认为新任务启用预算提醒</span>
              </label>
              <span className="field-help">
                当前修订 r{prefsOut.prefs.revision}。保存按修订比较，若宿主侧已被修改会要求重新读取。
              </span>
            </div>

            {enabled && <>
            <fieldset className="tb-fieldset" disabled={!canEdit}>
              <legend>时间阈值</legend>
              <div className="tb-form-grid">
                <div className="tb-form-row">
                  <label className="field-label" htmlFor={`${formId}-call`}>
                    单次调用超时（秒，留空不限）
                  </label>
                  <input
                    id={`${formId}-call`}
                    type="text"
                    inputMode="decimal"
                    className="text-input"
                    value={callTimeout}
                    disabled={!canEdit}
                    onChange={(e) => setCallTimeout(e.target.value)}
                  />
                </div>
                <div className="tb-form-row">
                  <label className="field-label" htmlFor={`${formId}-idle`}>
                    无进展超时（秒，留空不限）
                  </label>
                  <input
                    id={`${formId}-idle`}
                    type="text"
                    inputMode="decimal"
                    className="text-input"
                    value={idleTimeout}
                    disabled={!canEdit}
                    onChange={(e) => setIdleTimeout(e.target.value)}
                  />
                </div>
                <div className="tb-form-row">
                  <label className="field-label" htmlFor={`${formId}-cum`}>
                    累计执行上限（秒，留空不限）
                  </label>
                  <input
                    id={`${formId}-cum`}
                    type="text"
                    inputMode="decimal"
                    className="text-input"
                    value={maxCumulative}
                    disabled={!canEdit}
                    onChange={(e) => setMaxCumulative(e.target.value)}
                  />
                </div>
              </div>
            </fieldset>
            <details open={stopInFlight}>
              <summary>到期处理 · {stopInFlight ? '请求停止' : '仅提醒'}</summary>
              <label className="tb-check">
                <input
                  type="checkbox"
                  checked={stopInFlight}
                  disabled={!canEdit}
                  onChange={(e) => setStopInFlight(e.target.checked)}
                />
                <span>到达时间阈值时请求停止在途执行（否则仅提醒）</span>
              </label>
              <div className="field-help">
                到期先核对执行器；未确认的停止不会被当作已停止，也不会自动重发有副作用的步骤。
              </div>
            </details>
            <details open={costEnabled}>
              <summary>参考费用 · {costEnabled ? '已开启' : '已关闭'}{!prefsOut.pricing?.known ? ' · 单价未知' : ''}</summary>
              <ReferenceOnlyNote />
            <fieldset className="tb-fieldset" disabled={!canEdit}>
              <legend>参考费用</legend>
              <label className="tb-check">
                <input
                  type="checkbox"
                  checked={costEnabled}
                  disabled={!canEdit}
                  onChange={(e) => {
                    const checked = e.target.checked;
                    setCostEnabled(checked);
                    if (!checked) setSmallExempt(false);
                  }}
                />
                <span>开启参考费用提醒（按公开单价估算）</span>
              </label>
              {costEnabled ? (
                <>
                  <div className="tb-form-grid">
                    <div className="tb-form-row">
                      <label className="field-label" htmlFor={`${formId}-currency`}>
                        币种
                      </label>
                      <select
                        id={`${formId}-currency`}
                        className="select-input"
                        value={currency}
                        disabled={!canEdit}
                        onChange={(e) => setCurrency(e.target.value)}
                      >
                        <option value="CNY">CNY</option>
                        <option value="USD">USD</option>
                      </select>
                    </div>
                    <div className="tb-form-row">
                      <label className="field-label" htmlFor={`${formId}-small`}>
                        小额免提醒金额（留空为 0）
                      </label>
                      <input
                        id={`${formId}-small`}
                        type="text"
                        inputMode="decimal"
                        className="text-input"
                        value={smallLimit}
                        disabled={!canEdit || !smallExempt}
                        onChange={(e) => setSmallLimit(e.target.value)}
                      />
                    </div>
                  </div>
                  <label className="tb-check">
                    <input
                      type="checkbox"
                      checked={smallExempt}
                      disabled={!canEdit}
                      onChange={(e) => setSmallExempt(e.target.checked)}
                    />
                    <span>小额免提醒：参考价已知且估算不超过阈值时不提醒</span>
                  </label>
                  <div className="field-help">
                    免提醒只省略预算询问，不批准文件访问、外部操作或目标执行；价格未知时仍会询问。
                  </div>
                </>
              ) : null}
            </fieldset>

            {prefsOut.pricing ? (
              <div className="field-help">
                当前参考单价：{prefsOut.pricing_model || prefsOut.pricing.id || '未知模型'} ·{' '}
                {prefsOut.pricing.known ? '已知' : '未知'}（{prefsOut.pricing.source || '未标注来源'}）
              </div>
            ) : null}
            <GapList gaps={prefsOut.gaps} label="参考价缺口" />

            </details>
            </>}
            {formError ? (
              <div className="status-banner error" role="alert">
                {formError}
              </div>
            ) : null}
          </form>
        ) : null}
      </div>
    </NativeDialog>
  );
}
