import { useId } from 'react';
import type { PresalesDemandFormState, PresalesFitForm } from './presalesWorkflowUtils';
import { EMPTY_PRESALES_FIT_FORM, PRESALES_OCCASIONS } from './presalesWorkflowUtils';
import { formatBudgetFen, parsePresalesBudget } from './presalesWorkflowUtils';
import './presalesWorkflow.css';

export interface PresalesDemandFormProps {
  form: PresalesDemandFormState;
  onChange: (next: PresalesDemandFormState) => void;
  /** 当前单店资料币种，用于币种默认项；不自动改写用户输入 */
  materialsCurrency?: string;
  disabled?: boolean;
  compact?: boolean;
  idPrefix?: string;
}

const FIT_FIELDS = [
  { key: 'chest', label: '已确认净胸围（厘米）', numeric: true },
  { key: 'waist', label: '已确认净腰围（厘米）', numeric: true },
  { key: 'color', label: '顾客首选颜色' },
  { key: 'fallback', label: '顾客同意首选缺货才考虑的颜色（可选，逗号分隔）' },
  { key: 'quantity', label: '购买件数', numeric: true },
  { key: 'eachStyleQuantity', label: '每款件数（顾客确认各款数量相同时填写）', numeric: true },
  { key: 'askedSize', label: '顾客点名询问的尺码（可选）' },
] as const;

const CURRENCIES = ['CNY', 'USD', 'EUR', 'JPY', 'HKD'];

/**
 * 顾客条件表单：预算严格按分判定（300 与 300.01 不同），款数、场合、偏好与硬性条件可修改。
 * 任何字段都不静默补齐；格式错误就地提示并阻止发起。
 */
export function PresalesDemandForm({
  form,
  onChange,
  materialsCurrency,
  disabled = false,
  compact = false,
  idPrefix = 'pw',
}: PresalesDemandFormProps) {
  const reactId = useId();
  const pid = `${idPrefix}-${reactId.replace(/:/g, '')}`;
  const budget = form.budgetText.trim() ? parsePresalesBudget(form.budgetText) : null;
  const budgetFenText = budget?.ok ? formatBudgetFen(budget.fen) : '';
  const currencyOptions = Array.from(
    new Set([...(materialsCurrency ? [materialsCurrency.toUpperCase()] : []), ...CURRENCIES]),
  );
  const set = <K extends keyof PresalesDemandFormState>(key: K, value: PresalesDemandFormState[K]) =>
    onChange({ ...form, [key]: value });

  const fit = form.fit ?? EMPTY_PRESALES_FIT_FORM;
  const setFit = (key: keyof PresalesFitForm, value: string) =>
    set('fit', key === 'styles' && !value.trim() ? { ...EMPTY_PRESALES_FIT_FORM, styles: value } : { ...fit, [key]: value });

  return (
    <div className={`pw-demand-form${compact ? ' compact' : ''}`}>
      <div className="goal-start-field">
        <label htmlFor={`${pid}-styles`}>顾客指定的款号（可选，逗号分隔）</label>
        <input id={`${pid}-styles`} type="text" value={fit.styles} disabled={disabled}
          onChange={(e) => setFit('styles', e.target.value)} />
      </div>
      {fit.styles.trim() && <div className="pw-form-grid">
        {FIT_FIELDS.map(({ key, label, ...field }) => (
          <div key={key} className="goal-start-field">
            <label htmlFor={`${pid}-${key}`}>{label}</label>
            <input id={`${pid}-${key}`} type="text" inputMode={'numeric' in field ? 'numeric' : undefined}
              name={key} value={fit[key] ?? ''} disabled={disabled} onChange={(e) => setFit(key, e.target.value)} />
          </div>
        ))}
      </div>}
      <div className="pw-form-grid">
        <div className="goal-start-field">
          <label htmlFor={`${pid}-budget`}>单件最高预算</label>
          <input
            id={`${pid}-budget`}
            type="text"
            inputMode="decimal"
            value={form.budgetText}
            disabled={disabled}
            onChange={(e) => set('budgetText', e.target.value)}
            placeholder="例如 300 或 300.01"
            aria-describedby={`${pid}-budget-help`}
          />
          <div id={`${pid}-budget-help`} className={budget && !budget.ok ? 'pw-field-error' : 'field-help'}>
            {budget && !budget.ok
              ? budget.error
              : budgetFenText
                ? `按 ${budgetFenText} 元严格判定，不会把 300.01 元的款式纳入 300 元预算。`
                : '缺少预算时会先向顾客询问，不会替顾客假定预算。'}
          </div>
        </div>
        <div className="goal-start-field">
          <label htmlFor={`${pid}-currency`}>币种</label>
          <select
            id={`${pid}-currency`}
            value={form.currency}
            disabled={disabled}
            onChange={(e) => set('currency', e.target.value)}
          >
            <option value="">跟随店铺资料币种</option>
            {currencyOptions.map((c) => (
              <option key={c} value={c}>
                {c}
              </option>
            ))}
          </select>
        </div>
        <div className="goal-start-field">
          <label htmlFor={`${pid}-limit`}>期望推荐款数</label>
          <input
            id={`${pid}-limit`}
            type="text"
            inputMode="numeric"
            value={form.limitText}
            disabled={disabled}
            onChange={(e) => set('limitText', e.target.value)}
            placeholder="例如 2"
          />
          <div className="field-help">最终交付受套件上限约束，缺货或无匹配时不凑数。</div>
        </div>
        <div className="goal-start-field">
          <label htmlFor={`${pid}-occasion`}>使用场合</label>
          <input
            id={`${pid}-occasion`}
            type="text"
            list={`${pid}-occasion-list`}
            value={form.occasion}
            disabled={disabled}
            onChange={(e) => set('occasion', e.target.value)}
            placeholder="例如 通勤"
          />
          <datalist id={`${pid}-occasion-list`}>
            {PRESALES_OCCASIONS.map((o) => (
              <option key={o} value={o} />
            ))}
          </datalist>
        </div>
      </div>
      <div className="goal-start-field">
        <label htmlFor={`${pid}-prefs`}>偏好（可选，用逗号分隔）</label>
        <input
          id={`${pid}-prefs`}
          type="text"
          value={form.preferencesText}
          disabled={disabled}
          onChange={(e) => set('preferencesText', e.target.value)}
          placeholder="例如 纯色、有口袋"
        />
      </div>
      <div className="goal-start-field">
        <label htmlFor={`${pid}-constraints`}>必须满足的条件（可选，用逗号分隔）</label>
        <input
          id={`${pid}-constraints`}
          type="text"
          value={form.constraintsText}
          disabled={disabled}
          onChange={(e) => set('constraintsText', e.target.value)}
          placeholder="例如 有口袋"
        />
      </div>
      <div className="goal-start-field">
        <label htmlFor={`${pid}-explanation`}>需求说明（可选）</label>
        <textarea
          id={`${pid}-explanation`}
          value={form.explanation}
          disabled={disabled}
          rows={2}
          onChange={(e) => set('explanation', e.target.value)}
          placeholder="不含承诺发货、合身、下单或收款等承诺"
        />
      </div>
    </div>
  );
}
