import { useId, useState, type FormEvent } from 'react';
import {
  datetimeLocalToRFC3339,
  microsToInputString,
  msToSecondsInput,
  parseAmountToMicros,
  parseSecondsToMs,
  scopeLabel,
  toDatetimeLocalValue,
} from './taskBudgetUtils';
import type { TaskBudgetPolicy, TaskBudgetScope } from './types';
import './taskBudget.css';

export interface TaskBudgetPolicyFormProps {
  /** 可选作用域，严格来自后端 allowed_scopes */
  allowedScopes: TaskBudgetScope[];
  initialPolicy?: TaskBudgetPolicy | null;
  initialScope?: TaskBudgetScope | string;
  submitting: boolean;
  submitLabel: string;
  disabled?: boolean;
  onSubmit: (scope: TaskBudgetScope, policy: TaskBudgetPolicy) => void;
  onCancel?: () => void;
}

const CURRENCIES = ['CNY', 'USD'] as const;

/**
 * 任务级预算策略表单：作用域仅限后端允许项；留空表示不限制（不设人为上限）；
 * 金额精确到百万分之一，时间以秒输入；关闭开关即对该作用域关闭提醒。
 */
export function TaskBudgetPolicyForm({
  allowedScopes,
  initialPolicy,
  initialScope,
  submitting,
  submitLabel,
  disabled = false,
  onSubmit,
  onCancel,
}: TaskBudgetPolicyFormProps) {
  const formId = useId();
  const scopes = allowedScopes.length ? allowedScopes : (['task'] as TaskBudgetScope[]);
  const initial = initialPolicy ?? null;
  const [enabled, setEnabled] = useState(Boolean(initial?.enabled));
  const initialScopeResolved = (initialScope ?? initial?.scope) as TaskBudgetScope | undefined;
  const [scope, setScope] = useState<TaskBudgetScope>(
    initialScopeResolved && scopes.includes(initialScopeResolved) ? initialScopeResolved : scopes[0],
  );
  const [costEnabled, setCostEnabled] = useState(Boolean(initial?.cost_enabled));
  const [currency, setCurrency] = useState<string>(initial?.currency || 'CNY');
  const [costLimit, setCostLimit] = useState(microsToInputString(initial?.cost_limit_micros));
  const [callTimeout, setCallTimeout] = useState(msToSecondsInput(initial?.call_timeout_ms));
  const [idleTimeout, setIdleTimeout] = useState(msToSecondsInput(initial?.idle_timeout_ms));
  const [maxCumulative, setMaxCumulative] = useState(msToSecondsInput(initial?.max_cumulative_ms));
  const [deadline, setDeadline] = useState(toDatetimeLocalValue(initial?.deadline));
  const [stopInFlight, setStopInFlight] = useState(Boolean(initial?.stop_in_flight_on_time_limit));
  const [formError, setFormError] = useState('');

  const handleSubmit = (e: FormEvent) => {
    e.preventDefault();
    setFormError('');
    const policy: TaskBudgetPolicy = { enabled, scope };
    if (enabled) {
      if (costEnabled) {
        const micros = parseAmountToMicros(costLimit);
        if (micros === null) {
          setFormError('参考金额上限格式无效：最多 6 位小数，例如 12.5。');
          return;
        }
        policy.cost_enabled = true;
        policy.currency = currency;
        if (micros > 0) policy.cost_limit_micros = micros;
      }
      const callMs = parseSecondsToMs(callTimeout);
      const idleMs = parseSecondsToMs(idleTimeout);
      const cumMs = parseSecondsToMs(maxCumulative);
      if (callMs === null || idleMs === null || cumMs === null) {
        setFormError('时间阈值格式无效：请填写秒数，最多 3 位小数。');
        return;
      }
      if (callMs > 0) policy.call_timeout_ms = callMs;
      if (idleMs > 0) policy.idle_timeout_ms = idleMs;
      if (cumMs > 0) policy.max_cumulative_ms = cumMs;
      if (deadline.trim()) {
        const iso = datetimeLocalToRFC3339(deadline);
        if (!iso) {
          setFormError('截止时间无效。');
          return;
        }
        policy.deadline = iso;
      }
      if (stopInFlight) policy.stop_in_flight_on_time_limit = true;
    }
    onSubmit(scope, policy);
  };

  return (
    <form id={formId} className="tb-form" onSubmit={handleSubmit} noValidate>
      <div className="tb-form-row">
        <label className="tb-check">
          <input
            type="checkbox"
            checked={enabled}
            disabled={disabled}
            onChange={(e) => setEnabled(e.target.checked)}
          />
          <span>对此作用域启用预算提醒</span>
        </label>
        <span className="field-help">
          关闭后该作用域不施加金额或时间提醒；不影响工具授权与执行时限。
        </span>
      </div>

      <div className="tb-form-row">
        <label className="field-label" htmlFor={`${formId}-scope`}>
          作用域与生效时机
        </label>
        <select
          id={`${formId}-scope`}
          className="select-input"
          value={scope}
          disabled={disabled || scopes.length <= 1}
          onChange={(e) => setScope(e.target.value as TaskBudgetScope)}
        >
          {scopes.map((s) => (
            <option key={s} value={s}>
              {scopeLabel(s)}
            </option>
          ))}
        </select>
      </div>

      <fieldset className="tb-fieldset" disabled={disabled || !enabled}>
        <legend>参考费用</legend>
        <div className="tb-form-row">
          <label className="tb-check">
            <input
              type="checkbox"
              checked={costEnabled}
              disabled={disabled || !enabled}
              onChange={(e) => setCostEnabled(e.target.checked)}
          />
            <span>按公开单价估算的参考费用提醒</span>
          </label>
        </div>
        {costEnabled ? (
          <div className="tb-form-grid">
            <div className="tb-form-row">
              <label className="field-label" htmlFor={`${formId}-currency`}>
                币种
              </label>
              <select
                id={`${formId}-currency`}
                className="select-input"
                value={currency}
                disabled={disabled || !enabled}
                onChange={(e) => setCurrency(e.target.value)}
              >
                {CURRENCIES.map((c) => (
                  <option key={c} value={c}>
                    {c}
                  </option>
                ))}
              </select>
            </div>
            <div className="tb-form-row">
              <label className="field-label" htmlFor={`${formId}-cost`}>
                参考金额上限（留空不限）
              </label>
              <input
                id={`${formId}-cost`}
                type="text"
                inputMode="decimal"
                className="text-input"
                value={costLimit}
                disabled={disabled || !enabled}
                aria-invalid={formError.includes('金额') ? 'true' : undefined}
                onChange={(e) => setCostLimit(e.target.value)}
              />
            </div>
          </div>
        ) : null}
        <div className="field-help">
          仅为估算：缺少参考单价或用量回执时金额为未知，不按 0 计，也不会自动放行。
        </div>
      </fieldset>

      <fieldset className="tb-fieldset" disabled={disabled || !enabled}>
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
              disabled={disabled || !enabled}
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
              disabled={disabled || !enabled}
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
              disabled={disabled || !enabled}
              onChange={(e) => setMaxCumulative(e.target.value)}
            />
          </div>
          <div className="tb-form-row">
            <label className="field-label" htmlFor={`${formId}-deadline`}>
              截止时间（本地，可留空）
            </label>
            <input
              id={`${formId}-deadline`}
              type="datetime-local"
              className="text-input"
              value={deadline}
              disabled={disabled || !enabled}
              onChange={(e) => setDeadline(e.target.value)}
            />
          </div>
        </div>
        <div className="tb-form-row">
          <label className="tb-check">
            <input
              type="checkbox"
              checked={stopInFlight}
              disabled={disabled || !enabled}
              onChange={(e) => setStopInFlight(e.target.checked)}
            />
            <span>到达时间阈值时请求停止在途执行（否则仅提醒）</span>
          </label>
        </div>
        <div className="field-help">
          到期先核对执行器状态，聊天取消不等于任务已停止；只有勾选后才会对有归属的运行发起停止并等待确认。
        </div>
      </fieldset>

      {formError ? (
        <div className="status-banner error" role="alert">
          {formError}
        </div>
      ) : null}

      <div className="tb-form-actions">
        {onCancel ? (
          <button type="button" className="btn" disabled={submitting} onClick={onCancel}>
            取消
          </button>
        ) : null}
        <button type="submit" className="btn btn-primary" disabled={submitting || disabled}>
          {submitting ? '提交中...' : submitLabel}
        </button>
      </div>
    </form>
  );
}
