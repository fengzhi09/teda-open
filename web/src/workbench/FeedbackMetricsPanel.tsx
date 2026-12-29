import { useMemo, useState } from 'react';
import type { L4FeedbackMetricsOut } from '../api/types';
import './FeedbackMetricsPanel.css';

export interface FeedbackMetricsPanelProps {
  metrics?: L4FeedbackMetricsOut | null;
  compact?: boolean;
}

function fmtScore(v: number | null | undefined, suffix: string): string {
  if (v === null || v === undefined || !Number.isFinite(v)) return '—';
  return `${Math.round(v * 10) / 10}${suffix}`;
}

/**
 * L5 治理核心指标面板（严格遵循 docs/architecture/architecture-metrics.md 与 feedback-trends.html）：
 * - 共同优化方向：逐层自解决率 ↑（%） + L2–L4 决策困惑度 ↓（分）
 * - 左柱（粉红）：困惑度（分，每笔承接取各决策点首次有效评分的峰值，再求日均）
 * - 右柱（青绿）：本层自解决率（%）
 * - 缺分绝不填 0，显示「—」并注明「有效数 / 适用数」。
 */
export function FeedbackMetricsPanel({ metrics, compact = false }: FeedbackMetricsPanelProps) {
  const [selectedLayer, setSelectedLayer] = useState<string>('ALL');

  const layers = useMemo(() => {
    const raw = metrics?.by_layer ?? {};
    const ordered = ['L2', 'L3', 'L4'];
    const keys = [...ordered.filter(k => raw[k]), ...Object.keys(raw).filter(k => !ordered.includes(k))];
    return keys.map(k => ({ ...raw[k], layer: raw[k].layer || k }));
  }, [metrics?.by_layer]);
  const daily = useMemo(() => (metrics?.daily ?? []).slice(-14), [metrics?.daily]);

  const activeBucket = useMemo(() => {
    if (!metrics) return null;
    if (selectedLayer === 'ALL') return metrics;
    return layers.find(l => l.layer === selectedLayer) ?? metrics;
  }, [layers, metrics, selectedLayer]);

  const chartWidth = Math.max(360, daily.length * 56 + 64);
  const chartHeight = 168;
  const padL = 34;
  const padR = 16;
  const padT = 16;
  const padB = 28;
  const plotH = chartHeight - padT - padB;
  const slotW = daily.length > 0 ? (chartWidth - padL - padR) / daily.length : 56;

  const yOf = (val: number) => padT + plotH - (Math.max(0, Math.min(100, val)) / 100) * plotH;

  const confusionLinePts = daily
    .map((d, idx) => {
      if (d.confusion_mean === null || d.confusion_mean === undefined) return null;
      const x = padL + idx * slotW + slotW * 0.34;
      return `${x.toFixed(1)},${yOf(d.confusion_mean).toFixed(1)}`;
    })
    .filter((p): p is string => Boolean(p))
    .join(' ');

  const resolveLinePts = daily
    .map((d, idx) => {
      if (d.self_resolution_rate === null || d.self_resolution_rate === undefined) return null;
      const x = padL + idx * slotW + slotW * 0.66;
      return `${x.toFixed(1)},${yOf(d.self_resolution_rate).toFixed(1)}`;
    })
    .filter((p): p is string => Boolean(p))
    .join(' ');

  return (
    <section className={`fbm-card ${compact ? 'compact' : ''}`} aria-label="L5 治理指标：困惑度与逐层自解决率">
      <div className="fbm-head">
        <div className="fbm-title-group">
          <strong>📊 L5 治理信号 · 逐层自解决率 ↑ 与 决策困惑度 ↓</strong>
          <span className="fbm-status-pill" data-status={metrics?.source_status || 'empty'}>
            {metrics?.source_status === 'ok'
              ? '真实反馈事实'
              : metrics?.source_status === 'unavailable'
                ? '反馈库未就绪'
                : '暂无反馈样本'}
          </span>
        </div>
        {!compact && layers.length > 0 && (
          <div className="fbm-layer-tabs" role="tablist" aria-label="按责任层筛选">
            {['ALL', ...layers.map(l => l.layer || '').filter(Boolean)].map(layer => (
              <button
                key={layer}
                type="button"
                role="tab"
                aria-selected={selectedLayer === layer}
                className={`fbm-layer-btn ${selectedLayer === layer ? 'active' : ''}`}
                onClick={() => setSelectedLayer(layer)}
              >
                {layer === 'ALL' ? 'L2–L4 汇总' : layer}
              </button>
            ))}
          </div>
        )}
      </div>

      {/* KPI 四格（严格遵循缺分不填 0，标注有效数/适用数） */}
      <div className="fbm-kpi-grid">
        <div className="fbm-kpi confusion">
          <span className="fbm-kpi-label">决策困惑度 ↓（分）</span>
          <strong className="fbm-kpi-val">{fmtScore(activeBucket?.confusion_mean, ' 分')}</strong>
          <span className="fbm-kpi-sub">
            有效 {activeBucket?.confusion_valid ?? 0} / 适用 {activeBucket?.confusion_applicable ?? 0}（缺分不填零）
          </span>
        </div>
        <div className="fbm-kpi resolve">
          <span className="fbm-kpi-label">本层自解决率 ↑（%）</span>
          <strong className="fbm-kpi-val">{fmtScore(activeBucket?.self_resolution_rate, '%')}</strong>
          <span className="fbm-kpi-sub">
            本层自解 {activeBucket?.self_resolved ?? 0} / 承接 {activeBucket?.handlings ?? 0}
          </span>
        </div>
        <div className="fbm-kpi">
          <span className="fbm-kpi-label">上送直接解决率（%）</span>
          <strong className="fbm-kpi-val">{fmtScore(activeBucket?.direct_resolution_rate, '%')}</strong>
          <span className="fbm-kpi-sub">
            直接解决 {activeBucket?.direct_resolved ?? 0} / 上送 {activeBucket?.escalated ?? 0}
          </span>
        </div>
        <div className="fbm-kpi">
          <span className="fbm-kpi-label">上送后最终解决率（%）</span>
          <strong className="fbm-kpi-val">{fmtScore(activeBucket?.final_resolution_rate, '%')}</strong>
          <span className="fbm-kpi-sub">
            最终解决 {activeBucket?.final_resolved ?? 0} / 上送 {activeBucket?.escalated ?? 0}
          </span>
        </div>
      </div>

      {metrics?.note && (
        <div className="fbm-note">{metrics.note}</div>
      )}

      {/* 双柱日趋势图：左粉红柱 = 困惑度（分），右青绿柱 = 自解决率（%），共用 0-100 刻度 */}
      {!compact && (
        <div className="fbm-chart-wrap">
          <div className="fbm-legend">
            <span><i className="fbm-swatch confusion" /> 左柱：困惑度（分，每笔取决策点最高首评）</span>
            <span><i className="fbm-swatch resolve" /> 右柱：本层自解决率（%）</span>
            <span style={{ marginLeft: 'auto', opacity: 0.8 }}>0–100 共用刻度 · L1 不适用 · L5 不评分</span>
          </div>
          {daily.length === 0 ? (
            <div className="fbm-empty-chart">
              当前窗口内尚无按日反馈承接记录；待真实业务运行产生反馈回执后自动绘制双柱趋势图（不造假数、不填零）。
            </div>
          ) : (
            <div className="fbm-svg-scroll">
              <svg
                className="fbm-svg"
                viewBox={`0 0 ${chartWidth} ${chartHeight}`}
                width={chartWidth}
                height={chartHeight}
                role="img"
                aria-label="每日困惑度与自解决率双柱趋势图"
              >
                {[0, 25, 50, 75, 100].map(tick => (
                  <g key={tick}>
                    <line
                      x1={padL}
                      x2={chartWidth - padR}
                      y1={yOf(tick)}
                      y2={yOf(tick)}
                      stroke="rgba(148,163,184,0.18)"
                      strokeDasharray={tick === 0 ? undefined : '3 3'}
                    />
                    <text x={padL - 6} y={yOf(tick) + 3.5} textAnchor="end" fontSize="10" fill="#8b949e">
                      {tick}
                    </text>
                  </g>
                ))}
                {daily.map((d, idx) => {
                  const baseX = padL + idx * slotW;
                  const barW = Math.min(16, Math.max(8, slotW * 0.28));
                  const cVal = d.confusion_mean;
                  const rVal = d.self_resolution_rate;
                  return (
                    <g key={d.date}>
                      {cVal !== null && cVal !== undefined && (
                        <rect
                          x={baseX + slotW * 0.34 - barW / 2}
                          y={yOf(cVal)}
                          width={barW}
                          height={Math.max(2, yOf(0) - yOf(cVal))}
                          rx="3"
                          fill="#f472b6"
                          fillOpacity="0.82"
                        >
                          <title>{`${d.date} 困惑度：${fmtScore(cVal, ' 分')}（有效 ${d.confusion_valid}/${d.confusion_applicable}）`}</title>
                        </rect>
                      )}
                      {rVal !== null && rVal !== undefined && (
                        <rect
                          x={baseX + slotW * 0.66 - barW / 2}
                          y={yOf(rVal)}
                          width={barW}
                          height={Math.max(2, yOf(0) - yOf(rVal))}
                          rx="3"
                          fill="#34d399"
                          fillOpacity="0.82"
                        >
                          <title>{`${d.date} 本层自解决率：${fmtScore(rVal, '%')}（${d.self_resolved}/${d.handlings}）`}</title>
                        </rect>
                      )}
                      <text x={baseX + slotW / 2} y={chartHeight - 8} textAnchor="middle" fontSize="10" fill="#8b949e">
                        {d.date.slice(5)}
                      </text>
                    </g>
                  );
                })}
                {confusionLinePts && (
                  <polyline fill="none" stroke="#fbcfe8" strokeWidth="1.8" points={confusionLinePts} />
                )}
                {resolveLinePts && (
                  <polyline fill="none" stroke="#a7f3d0" strokeWidth="1.8" points={resolveLinePts} />
                )}
              </svg>
            </div>
          )}
        </div>
      )}

      {/* 分层明细表 */}
      {!compact && layers.length > 0 && (
        <div className="fbm-table-wrap">
          <table className="fbm-table">
            <thead>
              <tr>
                <th>责任层</th>
                <th>承接</th>
                <th>本层自解</th>
                <th>本层自解决率</th>
                <th>上送</th>
                <th>直接解决率</th>
                <th>最终解决率</th>
                <th>有效困惑度均值</th>
                <th>有效/适用</th>
              </tr>
            </thead>
            <tbody>
              {layers.map(row => (
                <tr key={row.layer}>
                  <td><strong>{row.layer}</strong></td>
                  <td>{row.handlings}</td>
                  <td>{row.self_resolved}</td>
                  <td className="fbm-num-resolve">{fmtScore(row.self_resolution_rate, '%')}</td>
                  <td>{row.escalated}</td>
                  <td>{fmtScore(row.direct_resolution_rate, '%')}</td>
                  <td>{fmtScore(row.final_resolution_rate, '%')}</td>
                  <td className="fbm-num-confusion">{fmtScore(row.confusion_mean, ' 分')}</td>
                  <td>{row.confusion_valid} / {row.confusion_applicable}</td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
    </section>
  );
}
