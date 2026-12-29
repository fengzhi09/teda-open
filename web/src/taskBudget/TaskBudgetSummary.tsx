import type { TaskActivityOut, TaskEventOut } from '../api/types';
import {
  formatAttemptAmount,
  formatCurrencySummary,
  formatDurationMs,
  formatMicros,
  formatTimeShort,
  formatTokenUsage,
  policySourceLabel,
  resolveTrustedActivity,
  safeActivityLabel,
  scopeShortLabel,
} from './taskBudgetUtils';
import type {
  TaskBudgetAlertOut,
  TaskBudgetGetOut,
  TaskBudgetOut,
  TaskUsageCurrencyOut,
  TaskUsageOut,
} from './types';
import './taskBudget.css';

/** 参考金额与用量口径说明（分币种；未知不当零、不可推算）。 */
export function ReferenceOnlyNote({ compact = false }: { compact?: boolean }) {
  return (
    <div className={`tb-note${compact ? ' compact' : ''}`}>
      参考金额按公开输入/输出单价估算，仅用于比较任务规模；TEDA 不读取账户余额、不扣款，实际账单与套餐另计。
      {compact ? '' : ' 缺少参考单价或可信用量时显示未知，不按 0 元放行。'}
    </div>
  );
}

export function UsageCurrencyList({
  rows,
  emptyHint = '暂无可信用量回执：金额未知（不按 0 计），无法据此推算剩余费用。',
}: {
  rows?: TaskUsageCurrencyOut[];
  emptyHint?: string;
}) {
  if (!rows || rows.length === 0) {
    return (
      <div className="field-help" data-testid="tb-usage-empty">
        {emptyHint}
      </div>
    );
  }
  return (
    <ul className="tb-amount-list" aria-label="按币种参考金额">
      {rows.map((row) => {
        const summary = formatCurrencySummary(row);
        return (
          <li key={row.currency || 'unknown'} className={`tb-amount-row${summary.isUnknown ? ' is-unknown' : ''}`}>
            <div className="tb-amount-head">
              <span className={`badge${summary.isUnknown ? ' warn' : ' accent'}`}>{row.currency || '未知币种'}</span>
              <span className="tb-amount-value">{summary.headline}</span>
            </div>
            <div className="field-help">{summary.completeness}</div>
            <div className="tb-tokens">
              <span>输入 {formatTokenUsage({ known: row.input_tokens !== undefined, kind: 'input', count: row.input_tokens, source: 'attempt receipt' })}</span>
              <span>输出 {formatTokenUsage({ known: row.output_tokens !== undefined, kind: 'output', count: row.output_tokens, source: 'attempt receipt' })}</span>
            </div>
            {row.reasons?.length ? <div className="field-help">缺口：{row.reasons.join('；')}</div> : null}
          </li>
        );
      })}
    </ul>
  );
}

export function AttemptList({ usage }: { usage?: TaskUsageOut | null }) {
  const attempts = usage?.attempts ?? [];
  if (attempts.length === 0) return null;
  return (
    <details className="tb-details">
      <summary>分次用量明细（{attempts.length} 次{usage?.attempts_omitted ? `，另有 ${usage.attempts_omitted} 次未列出` : ''}）</summary>
      <ul className="tb-attempt-list">
        {attempts.map((a) => (
          <li key={`${a.run}-${a.attempt}-${a.phase}`} className="tb-attempt-row">
            <div className="tb-amount-head">
              <span className="badge mono">
                #{a.attempt} · {a.phase}
              </span>
              <span className="tb-amount-value">{formatAttemptAmount(a.reference)}</span>
            </div>
            <div className="tb-tokens">
              <span>输入 {formatTokenUsage(a.input)}</span>
              <span>输出 {formatTokenUsage(a.output)}</span>
              <span>耗时 {formatDurationMs(a.wall_clock_ms)}</span>
            </div>
          </li>
        ))}
      </ul>
    </details>
  );
}

export interface TimeRowsProps {
  budget?: TaskBudgetOut | null;
  usage?: TaskUsageOut | null;
  alert?: TaskBudgetAlertOut | null;
  latestActivity?: TaskActivityOut | null;
  currentRun?: string;
  currentEpoch?: number;
  runStartedAt?: string;
  activityAllowed?: boolean;
}

/** 单步与累计时长分列；未知不显示为 0。 */
export function TimeRows({
  budget,
  usage,
  alert,
  latestActivity,
  currentRun,
  currentEpoch,
  runStartedAt,
  activityAllowed = true,
}: TimeRowsProps) {
  const callMs = budget?.call_elapsed_ms ?? alert?.call_elapsed_ms;
  const idleMs = budget?.idle_elapsed_ms ?? alert?.idle_elapsed_ms;
  const cumMs = budget?.cumulative_wall_ms ?? alert?.cumulative_wall_ms ?? usage?.wall_clock_ms;
  const trustedAct = resolveTrustedActivity({
    latestActivity,
    currentRun,
    currentEpoch,
    runStartedAt,
    activityAllowed,
    budget,
    alert,
  });
  const lastProgressAt = (() => {
    const a = trustedAct?.at;
    const b = budget?.last_progress_at;
    if (a && b) {
      const ta = Date.parse(a);
      const tb = Date.parse(b);
      if (Number.isNaN(tb)) return a;
      if (Number.isNaN(ta)) return b;
      return ta >= tb ? a : b;
    }
    return a ?? b;
  })();
  const items: Array<[string, string]> = [
    ['单次调用已用时', callMs !== undefined ? formatDurationMs(callMs) : '未知'],
    ['距上次有效进展', idleMs !== undefined ? formatDurationMs(idleMs) : '未知'],
    ['累计执行（墙钟并集）', cumMs !== undefined ? formatDurationMs(cumMs) : '未知'],
    ['最近有效进展', lastProgressAt ? formatTimeShort(lastProgressAt) : '未知'],
  ];
  if (trustedAct) {
    items.push(['最近可见活动', `${safeActivityLabel(trustedAct.kind)}（${formatTimeShort(trustedAct.at)}）`]);
  }
  return (
    <dl className="tb-prop-list">
      {items.map(([k, v]) => (
        <div key={k} className="tb-prop-row">
          <dt>{k}</dt>
          <dd>{v}</dd>
        </div>
      ))}
    </dl>
  );
}

export function PolicyRows({ snapshot }: { snapshot: TaskBudgetGetOut | null }) {
  const policy = snapshot?.effective_policy ?? snapshot?.budget?.policy ?? null;
  const limitRows: Array<[string, string]> = [];
  if (policy?.cost_enabled) {
    limitRows.push([
      '参考金额上限',
      policy.cost_limit_micros ? formatMicros(policy.cost_limit_micros, policy.currency) : '未设上限（仅提醒）',
    ]);
  }
  if (policy?.call_timeout_ms) limitRows.push(['单次调用超时', formatDurationMs(policy.call_timeout_ms)]);
  if (policy?.idle_timeout_ms) limitRows.push(['无进展超时', formatDurationMs(policy.idle_timeout_ms)]);
  if (policy?.max_cumulative_ms) limitRows.push(['累计执行上限', formatDurationMs(policy.max_cumulative_ms)]);
  if (policy?.deadline) limitRows.push(['截止时间', `${policy.deadline}（UTC）`]);
  if (policy?.stop_in_flight_on_time_limit) limitRows.push(['到时处理', '请求停止在途执行并等待核对']);
  return (
    <>
      <div className="tb-prop-list">
        <div className="tb-prop-row">
          <dt>策略来源</dt>
          <dd>
            {policySourceLabel(snapshot?.policy_source ?? snapshot?.budget?.policy_scope)}
            {snapshot?.budget?.policy_scope ? ` · ${scopeShortLabel(snapshot.budget.policy_scope)}` : ''}
          </dd>
        </div>
        {snapshot?.budget?.next_policy ? (
          <div className="tb-prop-row">
            <dt>待生效策略</dt>
            <dd>已设置，将在安全点生效（设置于 {formatTimeShort(snapshot.budget.next_policy_set_at)}）</dd>
          </div>
        ) : null}
      </div>
      {limitRows.length ? (
        <dl className="tb-prop-list">
          {limitRows.map(([k, v]) => (
            <div key={k} className="tb-prop-row">
              <dt>{k}</dt>
              <dd>{v}</dd>
            </div>
          ))}
        </dl>
      ) : (
        <div className="field-help">当前策略未设置金额或时间阈值。</div>
      )}
    </>
  );
}

export function ModelRows({ snapshot }: { snapshot: TaskBudgetGetOut | null }) {
  const m = snapshot?.model;
  const rows: Array<[string, string]> = [
    ['偏好 / 请求模型', m?.requested_model || m?.profile_label || '未知'],
    ['实际模型', m?.actual_model || '未知（尚无可信回执）'],
    ['计价参照', m?.pricing_model ?? snapshot?.pricing?.id ?? '未知'],
    ['执行档位', m?.profile_ref || '未知'],
  ];
  if (m && !m.available && m.unavailable_reason) {
    rows.push(['可用性', `不可用：${m.unavailable_reason}`]);
  }
  return (
    <dl className="tb-prop-list">
      {rows.map(([k, v]) => (
        <div key={k} className="tb-prop-row">
          <dt>{k}</dt>
          <dd>{v}</dd>
        </div>
      ))}
    </dl>
  );
}

export function RecentEvents({ events, limit = 6 }: { events?: TaskEventOut[]; limit?: number }) {
  if (!events?.length) {
    return <div className="field-help">暂无任务事件回执。</div>;
  }
  return (
    <ul className="t55-event-list tb-event-list" aria-label="最近任务事件">
      {events.slice(-limit).map((ev) => (
        <li key={`${ev.run}-${ev.seq}`} className="t55-event-item">
          <span className="badge mono">#{ev.seq}</span>
          <span className="t55-event-text">{ev.text || ev.kind}</span>
          <span className="tb-event-time">{formatTimeShort(ev.at)}</span>
        </li>
      ))}
    </ul>
  );
}

export function GapList({ gaps, label = '统计缺口' }: { gaps?: string[]; label?: string }) {
  if (!gaps?.length) return null;
  return (
    <div className="status-banner warn tb-gaps" role="status">
      <strong>{label}：</strong>
      {gaps.join('；')}
    </div>
  );
}
