import { useEffect, useId, useLayoutEffect, useRef, useState } from 'react';
import { safeDiagramImage } from '../modelResponse/diagram';
import { DiagramPreview } from '../modelResponse/DiagramPreview';
import type { DisplayDataset } from './protocol';

const formatTick = new Intl.NumberFormat('zh-CN', { maximumSignificantDigits: 3, notation: 'scientific' });
const formatDecimal = new Intl.NumberFormat('zh-CN', { maximumSignificantDigits: 3 });
const plotFontSize = 14;
const tickLabel = (value: number) => (value !== 0 && (Math.abs(value) < 0.01 || Math.abs(value) >= 10000)
  ? formatTick : formatDecimal).format(value);
const truncate = (text: string, length: number) => {
  const characters = Array.from(text);
  return characters.length <= length ? text : characters.slice(0, length - 1).join('') + '…';
};

function axisLabels(ticks: number[], position: (value: number) => number, space: number) {
  const shown = [0];
  for (const tick of ticks) {
    if (shown.every(other => Math.abs(position(tick) - position(other)) >= space)) shown.push(tick);
  }
  return new Set(shown);
}

function fitCategoryLabel(label: string, width: number) {
  const characters = Array.from(label);
  const advance = (character: string) => /^[0-9 ./:+TZ-]$/.test(character) ? 9 : plotFontSize;
  if (characters.reduce((length, character) => length + advance(character), 0) <= width) return label;

  const side = Math.max(0, (width - plotFontSize) / 2);
  const ends = [characters, [...characters].reverse()].map(characters => {
    let length = 0;
    return characters.filter(character => {
      length += advance(character);
      return length <= side;
    });
  });
  return ends[0].join('') + '…' + ends[1].reverse().join('');
}

type Point = { label: string; value: number | null };
type PointLabel = { index: number; text: string; x: number; y: number; start: number; end: number; anchor: 'start' | 'middle' | 'end' };

function lineValueLabels(
  rows: Point[],
  x: (index: number) => number,
  ordinate: (value: number) => number,
  left: number,
  right: number,
) {
  if (rows.length > 6) return [];
  const candidates = rows.flatMap(({ value }, index): PointLabel[] => {
    if (value === null) return [];
    const text = tickLabel(value);
    const width = text.length * 9;
    const pointY = ordinate(value);
    const xPoint = x(index);
    const anchor = rows.length === 1 ? 'middle' : index === 0 ? 'start' : index === rows.length - 1 ? 'end' : 'middle';
    const offset = anchor === 'end' ? width : anchor === 'middle' ? width / 2 : 0;
    const start = Math.min(right - width, Math.max(left, xPoint - offset));
    return [{ index, text, x: start + offset, y: pointY + (pointY < 44 ? 19 : -8), start, end: start + width, anchor }];
  });
  const priority = candidates.length < 2 ? candidates :
    [candidates[0], candidates[candidates.length - 1], ...candidates.slice(1, -1)];
  const visible: PointLabel[] = [];
  for (const label of priority) {
    if (visible.every(other => Math.abs(other.y - label.y) >= 20 ||
      other.end + 6 <= label.start || label.end + 6 <= other.start)) visible.push(label);
  }
  return visible.sort((a, b) => a.index - b.index);
}

function ChartFrame({ label, description, minimumWidth, height, render }: {
  label: string;
  description: string;
  minimumWidth: number;
  height: number;
  render: (width: number) => React.ReactNode;
}) {
  const descriptionId = useId();
  const graphic = useRef<SVGSVGElement>(null);
  const viewport = useRef<HTMLDivElement>(null);
  const [width, setWidth] = useState(640);
  const [image, setImage] = useState('');
  useLayoutEffect(() => {
    const element = viewport.current;
    if (!element) return;
    const measure = () => {
      if (element.clientWidth) setWidth(Math.max(minimumWidth, element.clientWidth));
    };
    measure();
    if (typeof ResizeObserver === 'undefined') return;
    const observer = new ResizeObserver(measure);
    observer.observe(element);
    return () => observer.disconnect();
  }, [minimumWidth]);
  useEffect(() => {
    function snapshot() {
      const element = graphic.current;
      if (!element) return;
      const copy = element.cloneNode(true) as SVGSVGElement;
      const colors = window.getComputedStyle(element);
      const color = (token: string, fallback: string) => colors.getPropertyValue(token).trim() || fallback;
      const background = document.createElementNS(element.namespaceURI, 'rect');
      background.setAttribute('width', '100%');
      background.setAttribute('height', '100%');
      background.setAttribute('fill', color('--bg-canvas', '#fff'));
      copy.prepend(background);
      for (const text of copy.querySelectorAll('text')) {
        const value = text.classList.contains('data-display-value');
        text.setAttribute('fill', value ? color('--ink-primary', '#222') : color('--ink-secondary', '#444'));
        text.setAttribute('font-family', value ? 'monospace' : 'system-ui, sans-serif');
        text.setAttribute('font-size', String(plotFontSize));
      }
      for (const mark of copy.querySelectorAll('.data-display-series')) mark.setAttribute('fill', color('--accent-text', '#0969da'));
      for (const line of copy.querySelectorAll('line')) {
        line.setAttribute('stroke', line.classList.contains('data-display-zero')
          ? color('--ink-secondary', '#444') : color('--border-subtle', '#d0d7de'));
      }
      const series = copy.querySelector('.data-display-line');
      series?.setAttribute('stroke', color('--accent-text', '#0969da'));
      series?.setAttribute('stroke-width', '2');
      series?.setAttribute('stroke-linejoin', 'round');
      try { setImage(safeDiagramImage(new XMLSerializer().serializeToString(copy))); }
      catch { setImage(''); }
    }
    snapshot();
    document.addEventListener('teda:themechange', snapshot);
    return () => document.removeEventListener('teda:themechange', snapshot);
  }, [height, render, width]);
  const plot = <div ref={viewport} className="data-display-scroll data-display-plot" role="region" aria-label={label} tabIndex={0}>
    <svg ref={graphic} role="img" aria-label={label} aria-describedby={descriptionId}
      width={width} height={height} viewBox={`0 0 ${width} ${height}`}>
      {render(width)}
    </svg>
  </div>;
  return <figure className="data-display-chart">
    {image && <DiagramPreview kind="SVG" label={label} image={image} showInline={false} onError={() => setImage('')} />}
    {plot}
    <figcaption id={descriptionId}>{description}</figcaption>
  </figure>;
}

export function DisplayChart({ data, kind }: { data: DisplayDataset; kind: 'bar' | 'line' }) {
  if (data.rows.length === 0) return null;
  const rows = data.rows.map(([label, value]) => ({
    label: label === null ? '未知' : String(label),
    value: typeof value === 'number' ? value : null,
  }));
  const values = rows.flatMap(({ value }) => value === null ? [] : [value]);
  if (values.length === 0) return <p>所有数值均未知。</p>;

  const low = Math.min(0, ...values);
  const high = Math.max(0, ...values);
  const span = high - low || 1;
  const ticks = low === 0 && high === 0 ? [0] : [...new Set([low, high, 0])];
  const unit = data.columns[1].unit;
  const measure = [data.columns[1].label, unit && `（${unit}）`].filter(Boolean).join('');
  const valueLabel = (value: number | null) => value === null ? '未知' : [String(value), unit].filter(Boolean).join(' ');
  const label = `${data.title} · ${kind === 'bar' ? '条形图' : '折线图'}`;
  const note = values.length < rows.length ? '，缺失值标为未知' : '';
  if (kind === 'bar') {
    const longest = Math.max(...values.map(value => String(value).length));
    const rowLabels = rows.map(({ label: row }) => truncate(row, 9));
    const left = 14 * Math.max(...rowLabels.map(row => Array.from(row).length)) + 16;
    const rightInset = Math.max(30, longest * 8.5) + 17;
    const top = 29, step = 27;
    const height = top + step * rows.length + 8;
    return <ChartFrame label={label} description={measure + note + '。具体数值见数据明细。'}
      minimumWidth={left + rightInset + 92} height={height} render={width => {
        const x = (value: number) => left + (value - low) / span * (width - rightInset - left);
        const zero = x(0);
        const labeled = axisLabels(ticks, x, 78);
        return <>
          {ticks.map(tick => <g key={tick}>
            <line className={tick === 0 ? 'data-display-zero' : 'data-display-grid'} x1={x(tick)} x2={x(tick)} y1={top - 7} y2={height - 8} />
            {labeled.has(tick) && <text x={x(tick)} y={16}
              textAnchor={x(tick) < tickLabel(tick).length * 4 + 4 ? 'start' : 'middle'}>{tickLabel(tick)}</text>}
          </g>)}
          {rows.map(({ label: row, value }, index) => {
            const y = top + step * index + step / 2;
            const end = value === null ? zero : x(value);
            return <g key={index}>
              <title>{`${row} · ${valueLabel(value)}`}</title>
              <text x={left - 8} y={y} textAnchor="end" dominantBaseline="middle">{rowLabels[index]}</text>
              {value !== null && <>
                <rect className="data-display-series" x={Math.min(zero, end)} y={y - 6} width={Math.abs(zero - end)} height={12} rx={2} />
                {value === 0 && <circle className="data-display-series" cx={zero} cy={y} r={3} />}
              </>}
              <text className="data-display-value" x={width - 8} y={y} textAnchor="end" dominantBaseline="middle">
                {value === null ? '未知' : String(value)}
              </text>
            </g>;
          })}
        </>;
      }} />;
  }

  const height = 254, top = 25, bottom = 208;
  const left = Math.max(...ticks.map(tick => tickLabel(tick).length)) * 9 + 14;
  const y = (value: number) => bottom - (value - low) / span * (bottom - top);
  const labeled = axisLabels(ticks, y, 21);
  return <ChartFrame label={label} description={`${measure}。依数据顺序绘制，未知值处断线。具体数值见数据明细。`}
    minimumWidth={left + 155} height={height} render={width => {
      const right = width - 25;
      const x = (index: number) => rows.length === 1 ? (left + right) / 2 : left + index / (rows.length - 1) * (right - left);
      const path = rows.map(({ value }, index) => value === null ? '' :
        `${index > 0 && rows[index - 1].value !== null ? 'L' : 'M'} ${x(index)} ${y(value)}`).join(' ');
      const labelCount = Math.min(6, rows.length, Math.max(2, Math.floor((right - left) / 95) + 1));
      const labelIndices = Array.from({ length: labelCount }, (_, index) =>
        Math.round(index * (rows.length - 1) / (labelCount - 1 || 1)));
      const gaps = labelIndices.slice(1).map((index, i) => x(index) - x(labelIndices[i]));
      const categoryWidth = Math.floor((Math.min(width - 24, ...gaps) - 8) / (labelCount === 2 ? 2 : 1.5));
      const labels = lineValueLabels(rows, x, y, left, right);
      return <>
        {ticks.map(tick => <g key={tick}>
          <line className={tick === 0 ? 'data-display-zero' : 'data-display-grid'} x1={left} x2={right} y1={y(tick)} y2={y(tick)} />
          {labeled.has(tick) && <text x={left - 7} y={y(tick)} textAnchor="end" dominantBaseline="middle">{tickLabel(tick)}</text>}
        </g>)}
        <path className="data-display-line" fill="none" d={path} />
        {rows.map(({ label: row, value }, index) => <g key={index}>
          <title>{`${row} · ${valueLabel(value)}`}</title>
          {value !== null && <circle className="data-display-series" cx={x(index)} cy={y(value)} r={3} />}
        </g>)}
        {labels.map(label => <text className="data-display-value" key={label.index} x={label.x}
          y={label.y} textAnchor={label.anchor}>{label.text}</text>)}
        {labelIndices.map(index => <text key={index} x={x(index)} y={bottom + 23}
          textAnchor={rows.length === 1 ? 'middle' : index === 0 ? 'start' : index === rows.length - 1 ? 'end' : 'middle'}>
          {fitCategoryLabel(rows[index].label, categoryWidth)}
        </text>)}
      </>;
    }} />;
}
