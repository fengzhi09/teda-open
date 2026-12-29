import { useEffect, useId, useState } from 'react';
import { ConfigProvider, Table, theme } from 'antd';
import type { TableProps } from 'antd';
import { A2uiSurface, createBinderlessComponentImplementation } from '@a2ui/react';
import type { ReactCatalogComponent } from '@a2ui/react';
import { Catalog, MessageProcessor, STRICT_VALIDATION } from '@a2ui/web_core';
import type { SurfaceModel } from '@a2ui/web_core';
import { DisplayChart } from './DisplayChart';
import {
  displayCatalogId, displayComponentName, displayComponentSchema, displaySurfaceId,
} from './protocol';
import type { DisplayDataset, DisplayMessages, DisplayQuery, DisplayTemplate } from './protocol';

type Row = { index: number; cells: DisplayDataset['rows'][number] };

function DisplayTable({ data }: { data: DisplayDataset }) {
  const [dark, setDark] = useState(() => document.documentElement.dataset.theme !== 'light');
  useEffect(() => {
    const sync = () => setDark(document.documentElement.dataset.theme !== 'light');
    document.addEventListener('teda:themechange', sync);
    return () => document.removeEventListener('teda:themechange', sync);
  }, []);
  const columns: TableProps<Row>['columns'] = data.columns.map((item, index) => ({
    key: index,
    align: item.type === 'number' ? 'right' : 'left',
    title: <>{item.label}{item.unit ? `（${item.unit}）` : ''}{item.description && <small>{item.description}</small>}</>,
    rowScope: index === 0 ? 'row' : undefined,
    render: (_, row) => row.cells[index] === null ? <span className="data-display-missing">未知</span> : String(row.cells[index]),
  }));
  return <div className="data-display-scroll data-display-table" role="region" tabIndex={0}
    aria-label={`${data.title}数据明细，可滚动`}>
    <ConfigProvider theme={{ algorithm: dark ? theme.darkAlgorithm : theme.defaultAlgorithm, token: { motion: false } }}>
      <Table size="small" caption={`${data.title} · 数据明细`} rowKey="index" columns={columns}
        locale={{ emptyText: '暂无数据' }} pagination={false}
        dataSource={data.rows.map((cells, index) => ({ index, cells }))} />
    </ConfigProvider>
  </div>;
}

const localTime = new Intl.DateTimeFormat('zh-CN', {
  year: 'numeric', month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit', second: '2-digit', hourCycle: 'h23',
});

function Dataset({ data, kind, progress }: { data: DisplayDataset; kind: DisplayTemplate; progress: boolean }) {
  const title = useId();
  const timestamp = progress && data.as_of ? Date.parse(data.as_of) : NaN;
  return <section className="data-display-dataset" aria-labelledby={title}>
    <h3 id={title}>{data.title}</h3>
    {data.summary && <p className="data-display-summary">{data.summary}</p>}
    <p className="data-display-meta">
      <span title={progress ? data.source_label : undefined}>来源：{progress ? '当前工程目标簿' : data.source_label || '未注明'}</span>
      <span title={progress ? data.as_of : undefined}>数据时间：{Number.isFinite(timestamp) ? localTime.format(timestamp) : data.as_of || '未知'}</span>
    </p>
    {kind === 'table' ? <DisplayTable data={data} /> : <>
      <DisplayChart data={data} kind={kind} />
      <details open={data.rows.length === 0 || undefined}>
        <summary>数据明细（{data.rows.length} 行）</summary>
        <DisplayTable data={data} />
      </details>
    </>}
  </section>;
}

const catalog = new Catalog(displayCatalogId, '1.0', (['table', 'bar', 'line'] as const).map(kind =>
  createBinderlessComponentImplementation({
    name: displayComponentName(kind),
    schema: displayComponentSchema,
    allowedParents: ['Surface'],
    allowedChildren: [],
  }, ({ context }) => {
    const binding = displayComponentSchema.parse(context.componentModel.properties).model;
    const data = context.dataContext.dataModel.get<DisplayDataset>(binding['@path']);
    const progress = context.dataContext.dataModel.get('/source') === 'project_progress';
    return <Dataset data={data} kind={kind} progress={progress} />;
  }),
), []);

export function DisplaySurface({ messages, template, onError }: {
  messages: DisplayMessages;
  template: DisplayQuery['template'];
  onError: () => void;
}) {
  const [surface, setSurface] = useState<SurfaceModel<ReactCatalogComponent>>();
  useEffect(() => {
    const processor = new MessageProcessor([catalog], undefined, { version: '1.0', validationConfig: STRICT_VALIDATION });
    try {
      processor.processMessages(messages);
      const created = processor.getSurface(displaySurfaceId(template));
      if (!created) throw new Error('数据模板未加载');
      setSurface(created);
    } catch {
      onError();
    }
    return () => processor.dispose();
  }, [messages, template, onError]);
  return surface ? <A2uiSurface surface={surface} /> : null;
}
