import { useEffect, useRef, useState } from 'react';
import { SourceList, TargetGroup, InstalledList } from './Choices';
import { createPlan, eligible, reviewPlan, type Row } from './plan';
import { request, readFiles, type Catalog, type Scope, type Sources } from './protocol';
import './import.css';

type Page = 'sources' | 'review' | 'installed';
const localSources: Sources = { local: true, files: [] };
const titles = { sources: '1 · 选择原始条目', review: '2 · 核对 BSP 与职业子项', installed: '已导入的本地能力' };

export function ImportPanel({ initial, project, scope }: {
  initial: 'sources' | 'installed'; project: string; scope: Scope;
}) {
  const [page, setPage] = useState<Page>(initial);
  const [data, setData] = useState<Catalog>();
  const [busy, setBusy] = useState<{ label: string; write: boolean }>();
  const [error, setError] = useState('');
  const [manual, setManual] = useState<Set<string>>();
  const [rows, setRows] = useState<Row[]>([]);
  const [remove, setRemove] = useState(new Set<string>());
  const [confirm, setConfirm] = useState(false);
  const sources = useRef<Sources>(localSources);
  const flight = useRef<AbortController | null>(null);
  const heading = useRef<HTMLHeadingElement>(null);
  const selected = manual ?? new Set(data?.items.filter(i => i.status === 'ready' && i.profession && i.suite_id).map(i => i.id));
  const plan = data ? reviewPlan(rows, data) : undefined;
  const canSuggest = !manual || manual.size > 0;

  async function run(label: string, work: (signal: AbortSignal) => Promise<void>, write = false) {
    if (flight.current) return;
    const controller = new AbortController();
    flight.current = controller;
    setBusy({label, write});
    setError('');
    try {
      await work(controller.signal);
    } catch (reason) {
      if (!controller.signal.aborted) {
        const note = reason instanceof Error ? reason.message : '请求未完成。';
        setError(note + (write ? ' 请先刷新已导入项核对结果，系统不会自动重试。' : ''));
      }
    } finally {
      if (flight.current === controller) {
        flight.current = null;
        setBusy(undefined);
      }
    }
  }

  function show(result: Catalog, target: Page, source = localSources) {
    setData(result);
    sources.current = source;
    setManual(undefined);
    setRows([]);
    setRemove(new Set());
    setConfirm(false);
    setPage(target);
  }

  function scan(files?: File[], folder = false) {
    void run('正在解析原始条目…', async signal => {
      const source = files ? await readFiles(files, folder) : localSources;
      if (signal.aborted) return;
      const result = await request(scope, { scan: true, sources: source }, signal);
      if (!signal.aborted) show(result, 'sources', source);
    });
  }
  function inventory() {
    void run('正在核对已导入项…', async signal => {
      const result = await request(scope, {}, signal);
      if (!signal.aborted) show(result, 'installed');
    });
  }
  useEffect(() => {
    if (initial === 'sources') scan(); else inventory();
    return () => { flight.current?.abort(); flight.current = null; };
  }, [initial]);
  useEffect(() => {
    heading.current?.focus();
    heading.current?.scrollIntoView({ block: 'nearest' });
  }, [page, error, data]);

  function next(auto: boolean) {
    if (!data) return;
    const proceed = (result: Catalog) => {
      const allowed = auto ? manual : selected;
      const proposed = createPlan(result, allowed);
      setRows(proposed);
      setData(result);
      setError('');
      setPage('review');
    };
    if (!auto) {
      if (rows.length) setPage('review'); else proceed(data);
      return;
    }
    const pending = data.items.filter(i => manual?.has(i.id) && !i.profession).slice(0, 24);
    if (manual && !pending.length) return proceed(data);
    void run('正在核对来源和职业建议…', async signal => {
      const result = await request(scope, { scan: true, sources: sources.current, suggest: true,
        ...(manual && { suggest_ids: pending.map(i => i.id) }) }, signal);
      if (signal.aborted) return;
      const hashes = new Map(result.items.map(item => [item.id, item.sha256]));
      if (data.revision !== result.revision || hashes.size !== data.items.length ||
          data.items.some(item => hashes.get(item.id) !== item.sha256)) {
        show(result, 'sources', sources.current);
        setError('来源或已导入项发生变化，请按新清单重新选择。');
        return;
      }
      proceed(result);
    });
  }

  function save() {
    if (!data || !plan) return;
    const expected_revision = data.revision;
    void run('正在提交并核对回执…', async signal => {
      const result = await request(scope, page === 'review'
        ? { action: 'import', expected_revision, sources: sources.current, selections: plan.selections }
        : { action: 'remove', expected_revision, remove_ids: [...remove] }, signal);
      if (!signal.aborted) show(result, 'installed');
    }, true);
  }

  const installed = page === 'installed';
  const receipt = data?.receipt;
  return <section className="imp-panel">
    <div className="manager-results imp-content">
      <div className="imp-bar">
        <h3 tabIndex={-1} ref={heading}>{titles[page]}</h3>
        <span>{project}</span>
      </div>
      {error && <p role="alert" className="imp-notice">{error}</p>}
      {busy && <p role="status">{busy.label}</p>}
      {!busy && data?.warnings.map(w => <p key={w} className="imp-notice">{w}</p>)}
      <fieldset disabled={!!busy} className="imp-body">
        <legend className="sr-only">{titles[page]}</legend>
        {page === 'sources' && <SourceList data={data} chosen={selected} local={sources.current.local}
          onChoose={ids => { setRows([]); setManual(ids); }} files={scan} rescan={() => scan()} />}
        {page === 'review' && data && plan && <>
          <p>勾选要写入的子项。改派可换职业，「再分配」可为另一职业添加同一项。更新会替换该职业原有条目。</p>
          {Array.from(plan.groups, ([key, group]) => <TargetGroup key={key} {...group} list={data.destinations}
            update={(ids, changes) => {
              const changed = new Set(ids);
              setRows(rows.map(row => changed.has(row.id) ? { ...row, ...changes } : row));
            }}
            copy={row => {
              setRows([{ id: rows.length, item: row.item, target: '', checked: false }, ...rows]);
              heading.current?.focus();
            }} />)}
        </>}
        {installed && <>
          {receipt && <p role="status" className="imp-receipt">
            最近回执 · 已{receipt.action === 'import' ? '导入' : '移除'} {receipt.count} 项 · 清单修订 {data.revision}
          </p>}
          <p>进入对应 BSP 的目标，点「职业包」启用技能、查看 MCP 授权和最近回执。导入只登记依赖，不启动服务。宿主已为本目标和职业核准的只读工具，从下一轮按需使用。</p>
          {data && <InstalledList data={data} chosen={remove} onChoose={ids => { setRemove(ids); setConfirm(false); }} />}
        </>}
      </fieldset>
    </div>
    <div className="imp-footer">
      {busy ? !busy.write && <button type="button" className="btn" onClick={() => flight.current?.abort()}>取消等待</button> :
        page === 'sources' ? <>
          <small>{data?.model ? '按标签归组，本机模型只按名称与说明辅助前 24 个待定项。手动分配不调用模型。' : '按来源标签归组。未配置独立本机模型，待定项请手动分配。'}</small>
          <div className="imp-bar">
            <button className="manager-link" type="button" onClick={inventory}>已导入 {data?.installed.length}</button>
            <button className="btn" type="button" disabled={!rows.length && !selected.size} onClick={() => next(false)}>
              {rows.length ? '返回核对' : '手动分配 ' + selected.size + ' 项'}</button>
            {!canSuggest && <button type="button" className="manager-link" onClick={() => { setManual(undefined); setRows([]); }}>重置为自动选择</button>}
            <button className="btn btn-primary" type="button" onClick={() => next(true)}
              disabled={!canSuggest || !data?.items.some(eligible)}>{manual ? '推荐所选的去向' : '自动选择并归组'}</button>
          </div>
        </> : page === 'review' && plan ? <>
          <small>{plan.selections.length > 500 && '每批最多 500 项，请减少勾选。'}本工程新增 {plan.selections.length - plan.updates} · 更新 {plan.updates} · 重复 {plan.duplicates} · 待分配 {plan.unassigned} · 冲突 {plan.conflicts}。仅保存选中项。导入不启动 MCP，调用前核对目标与宿主授权。</small>
          <div className="imp-bar">
            <button className="btn" type="button" onClick={() => { setError(''); setPage('sources'); }}>上一步</button>
            {error && <button className="btn" type="button" onClick={inventory}>刷新已导入项</button>}
            <button className="btn btn-primary" type="button" onClick={save}
              disabled={!!plan.conflicts || !plan.selections.length || plan.selections.length > 500}>确认导入 {plan.selections.length} 项</button>
          </div>
        </> : <>
          {confirm && <small>移除所选职业子项，保留原文件。已启用的职业包请先在目标内停用。</small>}
          <div className="imp-bar">
            <button className="btn" type="button" onClick={inventory}>刷新已导入项</button>
            <button className="btn" type="button" onClick={() => scan()}>导入本地能力</button>
            {remove.size > 0 && <button className="btn btn-danger" type="button"
              onClick={() => confirm ? save() : setConfirm(true)}>{confirm ? '确认移除' : '移除所选'} {remove.size} 项</button>}
          </div>
        </>}
    </div>
  </section>;
}
