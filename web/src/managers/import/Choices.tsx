import { useState, type ChangeEvent } from 'react';
import { matches } from '../navigation';
import { eligible, targetKey, toggle, type Reviewed, type Row } from './plan';
import type { Catalog, Candidate, Destination, Installed } from './protocol';

function SelectGroup({ label, total, count, change }: {
  label: string; total: number; count: number; change: (checked: boolean) => void;
}) {
  return <label className="imp-check">
    <input type="checkbox" disabled={!total} checked={total > 0 && total === count}
      ref={field => { if (field) field.indeterminate = count > 0 && count < total; }}
      onChange={e => change(e.target.checked)} />
    {label} · {count}/{total}
  </label>;
}

function DestinationPicker({ list, label, value = '', select }: {
  list: Destination[]; label: string; value?: string; select: (key: string) => void;
}) {
  return <select aria-label={label} value={value} onChange={event => select(event.target.value)}>
    <option value="">{label}</option>
    {list.map(d => <option key={targetKey(d)} value={targetKey(d)}>{d.suite_name} · {d.name}</option>)}
  </select>;
}

function EntryInfo({ item }: { item: Candidate | Installed }) {
  return <details>
    <summary>{item.local ? '本机' : '所选文件'} · {item.source}{'status' in item && item.status === 'conflict' && ' · ' + item.sha256.slice(0, 8)}</summary>
    {'package_id' in item && item.package_id && <p>职业包编号 <code>{item.package_id}</code></p>}
    {'description' in item && item.description && <p>{item.description}</p>}
    {item.kind === 'mcp' && <p>{item.transport} · {item.local ? '本机来源，按目标和宿主授权核对' : '依赖声明，仍需绑定本机配置'}
      {item.env_keys?.length ? ' · 需要 ' + item.env_keys.join('、') : ''}</p>}
    <p>内容摘要 <code>{item.sha256}</code></p>
  </details>;
}

function kind(item: Candidate | Installed) {
  return item.kind === 'mcp' ? 'MCP' : 'Skill';
}

function FileChoice({ folder, choose }: { folder?: boolean; choose: (files: File[], folder: boolean) => void }) {
  function onChange(e: ChangeEvent<HTMLInputElement>) {
    const files = Array.from(e.target.files ?? []);
    e.target.value = '';
    if (files.length) choose(files, !!folder);
  }
  return <label className="btn btn-sm imp-file">
    {folder ? '选择文件夹' : '选择文件'}
    <input type="file" multiple accept={folder ? undefined : '.md,.json,.toml,.yaml,.yml'}
      ref={el => { if (el && folder) el.webkitdirectory = true; }} onChange={onChange} />
  </label>;
}

export function SourceList({ data, chosen, onChoose, files, local, rescan }: {
  data?: Catalog; chosen: Set<string>; onChoose: (ids: Set<string>) => void;
  files: (input: File[], folder: boolean) => void; local: boolean; rescan: () => void;
}) {
  const [query, search] = useState('');
  const [filter, setFilter] = useState('');
  const items = data?.items ?? [];
  const visible = items.filter(i => (!filter || i.kind === filter) &&
    matches(query, i.name, i.source, i.description, i.profession, i.suite_id, i.reason));
  const ids = visible.filter(eligible).map(i => i.id);
  const tags = new Map(data?.destinations.map(d => [targetKey(d), d]));
  return <>
    <div className="imp-bar">
      <button className="btn btn-sm" type="button" onClick={rescan}>{local ? '重新扫描本机' : '改用本机来源'}</button>
      <FileChoice choose={files} />
      <FileChoice choose={files} folder />
      <details><summary>支持哪些文件？</summary>
        <p>可多选 Markdown 技能和 JSON、TOML、YAML 配置。文件夹仅取 SKILL.md 和常见 MCP 配置。
          每批上限 768 KiB，选择后替换本批来源。文件交给当前工程的本地后台解析，不保存配置原文。</p>
      </details>
    </div>
    {items.length > 0 ? <>
      <div className="imp-bar">
        <label>搜索 <input type="search" value={query} placeholder="名称、说明或来源" onChange={e => search(e.target.value)} /></label>
        <select aria-label="条目类型" value={filter} onChange={e => setFilter(e.target.value)}>
          <option value="">全部类型</option><option value="skill">Skill</option><option value="mcp">MCP</option>
        </select>
        <SelectGroup label="全选筛选结果" total={ids.length} count={ids.filter(id => chosen.has(id)).length}
          change={checked => onChoose(toggle(chosen, ids, checked))} />
        <button className="manager-link" type="button" onClick={() => onChoose(new Set())}>清空选择</button>
      </div>
      {!visible.length && <p>无匹配条目，请调整搜索条件。</p>}
      {visible.map(item => {
        const dest = tags.get(targetKey(item));
        const badge = { ready: dest ? dest.suite_name + ' · ' + dest.name : '待归组', duplicate: '重复', disabled: '已禁用', conflict: '同名冲突 · 请手选' };
        return <div className="imp-row" key={item.id}>
          <div>
            <label className="imp-check">
              <input type="checkbox" checked={chosen.has(item.id)} disabled={!eligible(item)}
                onChange={e => onChoose(toggle(chosen, [item.id], e.target.checked))} />
              <span className="imp-kind">{kind(item)}</span> {item.name}
            </label>
            <EntryInfo item={item} />
          </div>
          <div>{badge[item.status]}{item.reason && <small>{item.reason}</small>}</div>
        </div>;
      })}
    </> : data && <p>未发现可用条目。可以直接选择技能文件或 MCP 配置。</p>}
  </>;
}

export function TargetGroup({ dest, list, rows, update, copy }: {
  dest?: Destination; list: Destination[]; rows: Reviewed[];
  update: (ids: number[], changes: Partial<Pick<Row, 'target' | 'checked'>>) => void;
  copy: (row: Row) => void;
}) {
  const active = rows.filter(r => !r.duplicate);
  const name = dest ? dest.suite_name + ' / ' + dest.name : '待分配 · 暂不导入';
  return <fieldset className="imp-group">
    <legend>{name}</legend>
    <div className="imp-bar">
      {dest && active.length > 0 && <SelectGroup label="选中本组" total={active.length} count={active.filter(r => r.checked).length}
        change={checked => update(active.map(r => r.id), { checked })} />}
      <DestinationPicker label={dest ? '整组改派' : '整组分配到'} list={list}
        select={target => { if (target) update(rows.map(r => r.id), { target, checked: true }); }} />
    </div>
    {rows.map(row => {
      const {item, duplicate, old, conflict} = row;
      const status = conflict ? '同名冲突，请只选一项' : duplicate ? '已导入 · 跳过' : old ? '更新 · 替换本职业旧版' : row.target ? '新增' : '待分配';
      return <div key={row.id} className="imp-row">
        <div>
          <label className="imp-check">
            <input type="checkbox" disabled={duplicate || !row.target} checked={!!row.target && !duplicate && row.checked}
              onChange={e => update([row.id], { checked: e.target.checked })} />
            <span className="imp-kind">{kind(item)}</span> {item.name}
          </label>
          <EntryInfo item={item} />
          {item.reason && <small>{item.reason}</small>}
        </div>
        <div className="imp-bar">
          <span className={old || conflict ? 'imp-notice' : ''}>{status}</span>
          <DestinationPicker list={list} label={item.name + ' 的去向'} value={row.target}
            select={target => update([row.id], { target, checked: !!target })} />
          {row.target && list.length > 1 && <button type="button" className="manager-link"
            onClick={() => copy(row)}>再分配</button>}
        </div>
      </div>;
    })}
  </fieldset>;
}

export function InstalledList({ data, chosen, onChoose }: {
  data: Catalog; chosen: Set<string>; onChoose: (ids: Set<string>) => void;
}) {
  const [query, search] = useState('');
  const dest = new Map(data.destinations.map(d => [targetKey(d), d.suite_name + ' · ' + d.name]));
  const groups = new Map<string, Installed[]>();
  for (const i of data.installed) {
    const target = targetKey(i);
    if (!matches(query, i.name, dest.get(target), i.source, kind(i), i.package_id)) continue;
    if (!groups.has(target)) groups.set(target, []);
    groups.get(target)!.push(i);
  }
  return <>
    <div className="imp-bar"><label>搜索已导入项 <input type="search" value={query} onChange={e => search(e.target.value)} /></label>
      <span>共 {data.installed.length} 项</span></div>
    {!groups.size && <p>{query ? '无匹配条目。' : '本工程还没有导入本地能力。'}</p>}
    {Array.from(groups, ([key, items]) => <fieldset className="imp-group" key={key}>
      <legend>{dest.get(key) ?? items[0].suite_id + ' / ' + items[0].profession}</legend>
      {items.map(item => <div key={item.id} className="imp-row">
        <div>
          <label className="imp-check"><input type="checkbox" checked={chosen.has(item.id)}
            onChange={e => onChoose(toggle(chosen, [item.id], e.target.checked))} />
            <span className="imp-kind">{kind(item)}</span>{item.name}
          </label>
          <EntryInfo item={item} />
        </div>
        <span>{item.kind === 'skill' ? (dest.get(key) ?? item.profession) + ' · v' + item.package_version :
          item.stale ? '来源已变更 · 请重新导入' : item.local ? '本机已登记 · 在目标的「职业包」核对授权' : '依赖声明 · 待绑定本机配置'}</span>
      </div>)}
    </fieldset>)}
  </>;
}
