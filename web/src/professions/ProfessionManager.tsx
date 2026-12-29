import { BrandLink } from '../components/BrandMark';
import { CustomerWorkbenchLink } from '../bsp/WorkbenchLauncher';
import { useCallback, useEffect, useId, useRef, useState } from 'react';
import { createPortal } from 'react-dom';
import { FileAddOutlined, HistoryOutlined, ReadOutlined, UploadOutlined } from '@ant-design/icons';
import { nextCommandId, type TedaWebClient } from '../api/client';
import type { CapabilitiesOut } from '../api/types';
import { checkDigest } from '../workbench/L2DrilldownDelivery';
import { NativeDialog } from '../components/NativeDialog';
import { MCPAccess } from './MCPAccess';
import { EvaluationPanel } from './EvaluationPanel';
import {
  PROFESSION_APPLY, PROFESSION_READ, readProfessionFile, sameVersion, versionRef,
  type Operation, type ProfessionOut, type ProfessionVersion, type VersionRef,
} from './protocol';
import './professions.css';

interface ManagerProps {
  client: TedaWebClient;
  caps?: CapabilitiesOut | null;
  instance: string;
  goalId: string;
  goalTitle: string;
  project: string;
  fromBoard?: boolean;
}

export function ProfessionManager(props: ManagerProps) {
  const { caps, instance, goalId } = props;
  const workspace = caps?.workspace?.workspace_id;
  if (!workspace || !goalId || caps?.instance_id !== instance ||
      !caps.functions?.includes(PROFESSION_READ) || caps.unavailable?.some(item => item.func_name === PROFESSION_READ)) return null;
  return <Launcher key={JSON.stringify([instance, workspace, goalId])} {...props} workspace={workspace} />;
}

type BoundProps = ManagerProps & { workspace: string };

function Launcher(props: BoundProps) {
  const [open, setOpen] = useState(false);
  return <>
    <button type="button" className={props.fromBoard ? 'ag-btn' : 'l3wb-btn'}
      aria-haspopup="dialog" onClick={() => setOpen(true)}>职业包</button>
    {createPortal(
      <NativeDialog leading={<BrandLink beforeHome={() => setOpen(false)} />} open={open} title="目标职业包" className="profession-dialog"
        closeLabel="关闭" onClose={() => setOpen(false)}>
        {open && <ProfessionLibrary {...props} />}
      </NativeDialog>, document.body)}
  </>;
}

type ImportDraft = Awaited<ReturnType<typeof readProfessionFile>> & { package_id?: string };
type Panel = 'versions' | 'test' | 'reports';
const pages: Record<Panel, string> = { versions: '版本', test: '独立评测', reports: '评测记录' };

function uniquePackages(versions: ProfessionVersion[]) {
  const packages = new Map<string, ProfessionVersion>();
  for (const v of versions) {
    if ((packages.get(v.package_id)?.version ?? 0) < v.version) packages.set(v.package_id, v);
  }
  return Array.from(packages.values());
}

function role(v: ProfessionVersion) {
  return `${v.name} v${v.version}`;
}

function PlainText({ text }: { text: string }) {
  const [page, setPage] = useState(0);
  const chars = Array.from(text);
  const size = 600;
  return <>
    <pre className="prof-text">{chars.slice(page * size, (page + 1) * size).join('')}</pre>
    {chars.length > size && <div className="prof-row">
      <button type="button" className="btn btn-soft btn-sm" disabled={!page} onClick={() => setPage(page - 1)}>上一段</button>
      <span>{page + 1} / {Math.ceil(chars.length / size)}</span>
      <button type="button" className="btn btn-soft btn-sm" disabled={(page + 1) * size >= chars.length}
        onClick={() => setPage(page + 1)}>下一段</button>
    </div>}
  </>;
}

function ProfessionLibrary({ client, caps, instance, workspace, goalId, goalTitle, project, fromBoard }: BoundProps) {
  const [data, setData] = useState<ProfessionOut>();
  const [selection, setSelection] = useState<VersionRef>();
  const [draft, setDraft] = useState<ImportDraft>();
  const [body, setBody] = useState<{ ref: VersionRef; text: string }>();
  const [panel, setPanel] = useState<Panel>('versions');
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const [toolNotice, setToolNotice] = useState('');
  const [notice, setNotice] = useState('');
  const [filter, setFilter] = useState('');
  const [needsRead, setNeedsRead] = useState(false);
  const file = useRef<HTMLInputElement>(null);
  const replace = useRef<ProfessionVersion | undefined>(undefined);
  const nameId = useId();
  const heading = useRef<HTMLHeadingElement>(null);
  const request = useRef<AbortController | undefined>(undefined);
  const writable = caps?.functions.includes(PROFESSION_APPLY) &&
    !caps.unavailable?.some(item => item.func_name === PROFESSION_APPLY);
  const versions = data?.versions ?? [];
  const packages = uniquePackages(versions);
  const active = data?.active;
  const selected = versions.find(v => sameVersion(v, selection)) ?? active ?? packages[0];
  const siblings = versions.filter(v => v.package_id === selected?.package_id).sort((a, b) => b.version - a.version);
  const isActive = sameVersion(active, selected);
  const rollback = active?.package_id === selected?.package_id && active && selected && selected.version < active.version;
  const running = data?.evaluations?.find(run => run.status === 'running');
  const canWrite = writable && !needsRead && !busy;
  const scope = { expected_backend_instance_id: instance, expected_workspace_id: workspace, goal_id: goalId };
  const focusDetail = () => requestAnimationFrame(() => heading.current?.focus());

  const read = useCallback(async (ref?: VersionRef) => {
    request.current?.abort();
    const ctrl = new AbortController();
    request.current = ctrl;
    setBusy(true);
    setToolNotice('');
    setError('');
    try {
      const result = await client.professions({
        expected_backend_instance_id: instance, expected_workspace_id: workspace, goal_id: goalId, ...ref,
      }, ctrl.signal);
      if (ctrl.signal.aborted) return;
      setData(result);
      setNeedsRead(false);
      setBody(ref ? { ref, text: result.text! } : undefined);
    } catch (err) {
      if (ctrl.signal.aborted) return;
      setNeedsRead(true);
      setError(err instanceof Error ? err.message : '未能读取职业包。');
    } finally {
      if (!ctrl.signal.aborted) setBusy(false);
    }
  }, [client, instance, workspace, goalId]);

  useEffect(() => {
    void read();
    return () => request.current?.abort();
  }, [read]);

  // 只在运行期间刷新评测。旧读不得覆盖写回执，也不替用户重试写入。
  useEffect(() => {
    if (!running || busy || needsRead) return;
    const ctrl = new AbortController();
    const timer = window.setTimeout(async () => {
      try {
        const next = await client.professions(scope, ctrl.signal);
        if (!ctrl.signal.aborted) setData(prev => prev && ({ ...prev, evaluations: next.evaluations }));
      } catch {
        if (!ctrl.signal.aborted) {
          setNeedsRead(true);
          setError('评测进度暂时无法读取，请重读记录。不会再次发起评测。');
        }
      }
    }, 1500);
    return () => { window.clearTimeout(timer); ctrl.abort(); };
  }, [running, busy, needsRead, client, instance, workspace, goalId]);

  function choose(version: ProfessionVersion, next: Panel = 'versions') {
    setSelection(versionRef(version));
    setDraft(undefined);
    setBody(undefined);
    setPanel(next);
    setNotice('');
    focusDetail();
  }

  async function apply(op: Operation, enableImported = false) {
    if (!data || !canWrite) return;
    request.current?.abort();
    const ctrl = new AbortController();
    request.current = ctrl;
    setBusy(true);
    setToolNotice('');
    setError('');
    setNotice('');
    let saved = false;
    try {
      const result = await client.professions({ ...scope, ...op, confirmed: true as const,
        command_id: nextCommandId('profession'), expected_revision: data.revision }, ctrl.signal);
      if (ctrl.signal.aborted) return;
      setData(result);
      switch (op.action) {
        case 'allow_mcp':
        case 'revoke_mcp': {
          const service = result.mcp?.find(item => item.id === op.mcp_id)?.name;
          setToolNotice(`${service} · ${op.action === 'allow_mcp'
            ? '已允许本目标从下一轮按需只读。' : '已撤销本目标授权。'}`);
          return;
        }
        case 'import': {
          const imported = result.imported!;
          const duplicate = versions.some(v => sameVersion(v, imported));
          const message = duplicate ? '内容已存在，未新增版本。' : '已保存到本机。';
          setFilter('');
          choose(imported);
          if (!enableImported) {
            setNotice(message + '启用状态未改变。');
            break;
          }
          saved = true;
          // 只认可刚预览的正文和这一笔导入的版本，不按名称或“最新版”猜测。
          if (!data.model || result.model !== data.model || result.revision !== data.revision + (duplicate ? 0 : 1) ||
              (op.package_id && imported.package_id !== op.package_id) ||
              imported.name.toLowerCase() !== op.name.toLowerCase() ||
              !result.versions.some(v => sameVersion(v, imported) && v.name === imported.name && v.version === imported.version) ||
              (active || result.active) && !sameVersion(active, result.active)) {
            throw new Error('导入版本或原绑定与预览不一致，未发起启用。');
          }
          await checkDigest(op.text, imported.sha256);
          if (ctrl.signal.aborted) return;
          if (sameVersion(active, imported) && !result.binding_error) {
            setNotice(message + '当前目标已启用此版本。');
            break;
          }
          const enabled = await client.professions({ ...scope, ...versionRef(imported), action: 'activate',
            expected_revision: result.revision, command_id: nextCommandId('profession'), confirmed: true }, ctrl.signal);
          if (ctrl.signal.aborted) return;
          if (enabled.revision !== result.revision + 1 || enabled.model !== data.model || enabled.binding_error) {
            throw new Error('启用回执与预览版本或模型不一致。');
          }
          setData(enabled);
          setNotice(message + '已在此目标启用，下轮独立本机模型对话生效。');
          break;
        }
        case 'activate':
          setNotice('已启用。下次在此目标用独立本机模型对话时生效。');
          break;
        case 'disable':
          setNotice('已停用。新对话轮次不会再加载该指引。');
          break;
        case 'evaluate':
          setPanel('reports');
          setNotice('已启动独立评测，关闭窗口后仍可回到评测记录。');
          break;
        case 'cancel':
          setNotice('已提交停止请求，请查看评测记录。');
      }
      focusDetail();
    } catch (err) {
      if (ctrl.signal.aborted) return;
      setNeedsRead(true);
      const reason = err instanceof Error ? err.message : '未收到操作回执，请先重读结果。';
      setError(saved ? '已导入，启用结果待核对。请重读当前状态，不会自动重试。' + reason : reason);
    } finally {
      if (!ctrl.signal.aborted) setBusy(false);
    }
  }

  function pickFile(target?: ProfessionVersion) {
    replace.current = target;
    file.current?.click();
  }

  async function previewFile(chosen?: File) {
    if (!chosen || !canWrite) return;
    setError('');
    setNotice('');
    setBusy(true);
    try {
      const parsed = await readProfessionFile(chosen);
      const target = replace.current;
      setDraft(target ? { ...parsed, name: target.name, package_id: target.package_id } : parsed);
      setPanel('versions');
      focusDetail();
    } catch (err) {
      setError(err instanceof Error ? err.message : '未能打开该文件，请重选。');
    } finally {
      setBusy(false);
    }
  }

  useEffect(() => {
    // 弹窗内外误放文件或网址都不能导致浏览器离开工程。
    const preventNavigation = (event: DragEvent) => event.preventDefault();
    window.addEventListener('dragover', preventNavigation);
    window.addEventListener('drop', preventNavigation);
    return () => {
      window.removeEventListener('dragover', preventNavigation);
      window.removeEventListener('drop', preventNavigation);
    };
  }, []);

  return <div className="prof-root" onDragOver={event => {
    event.preventDefault();
    event.dataTransfer.dropEffect = canWrite && event.dataTransfer.types.includes('Files') ? 'copy' : 'none';
  }} onDrop={event => {
    event.preventDefault();
    if (!canWrite || !data) return;
    const { files, items } = event.dataTransfer;
    const entries = Array.from(items).filter(item => item.kind === 'file');
    if (files.length !== 1 || entries.length !== 1 || entries[0].webkitGetAsEntry?.()?.isDirectory ||
        /^https?:/im.test(event.dataTransfer.getData('text/uri-list'))) {
      setError('请拖入单个本地 .md 文件，不能拖入网址、文件夹或多个文件。');
      return;
    }
    replace.current = undefined;
    void previewFile(files[0]);
  }}>
    <div className="prof-scope">
      <span>当前目标 · {project}</span>
      <strong>{goalTitle}</strong>
      <span>{active ? `${data?.binding_error ? '已暂停' : '已启用'} ${role(active)}` : '未启用职业包'}
        {data?.last_used && `　最近加载 ${role(data.last_used)}`}</span>
    </div>
    {data?.mcp && data.mcp.length > 0 && !draft && <>
      <div className="prof-feedback">
        {toolNotice && <p className="prof-note" role="status">{toolNotice}</p>}
        {needsRead && error && <p className="prof-error" role="alert">{error}</p>}
      </div>
      <MCPAccess items={data.mcp} canWrite={Boolean(canWrite)} busy={busy} stale={needsRead}
        onRead={() => void read()} onDecide={op => void apply(op)} />
    </>}
    <div className="prof-layout">
      <nav className="prof-packages" aria-label="职业包目录">
        <input type="file" hidden ref={file} accept=".md,text/markdown" onChange={e => {
          const chosen = e.currentTarget.files?.[0];
          e.currentTarget.value = '';
          void previewFile(chosen);
        }} />
        <button className="btn btn-soft" disabled={!canWrite || !data} type="button" onClick={() => pickFile()}>
          <FileAddOutlined aria-hidden="true" />导入本地文件
        </button>
        <small>也可拖入单份 SOUL.md 或 Agency 岗位 .md，最多 32 KiB。</small>
        {packages.length > 5 && <input className="text-input" type="search" aria-label="搜索职业包"
          placeholder="搜索职业包" value={filter} onChange={e => setFilter(e.target.value)} />}
        <div className="prof-list">
          {packages.filter(v => v.name.toLowerCase().includes(filter.trim().toLowerCase())).map(v =>
            <button key={v.package_id} type="button" aria-pressed={!draft && v.package_id === selected?.package_id}
              disabled={busy} onClick={() => choose(v)}>
              <strong>{v.name}</strong><small>最新 v{v.version}{active?.package_id === v.package_id && ` · 已启用 v${active.version}`}</small>
            </button>)}
        </div>
      </nav>
      <section className="prof-detail" aria-label="职业包详情">
        <h3 tabIndex={-1} ref={heading}>{draft ? '导入预览' : panel === 'reports' ? '本目标的评测记录' : selected ? role(selected) : busy ? '读取中…' : '职业包'}</h3>
        {data?.binding_error && <p className="prof-error" role="alert">{data.binding_error}</p>}
        {notice && <p className="prof-note" role="status">{notice}</p>}
        {error && !(needsRead && !draft && data?.mcp?.length) && <p className="prof-error" role="alert">{error}</p>}
        {needsRead && (draft || !data?.mcp?.length) && <button className="btn btn-soft" type="button" disabled={busy} onClick={() => void read()}>重读当前状态</button>}
        {!writable && <p>本次会话仅可查看职业包。</p>}
        {draft ? <>
          <label htmlFor={nameId}>职业名称</label>
          <input id={nameId} className="text-input" maxLength={80} disabled={Boolean(draft.package_id) || busy}
            value={draft.name} onChange={e => setDraft({ ...draft, name: e.target.value })} />
          <p>{draft.source} · {draft.package_id ? '新增版本，保留原版' : '新增职业包'}。只保存文本，不安装工具、不改权限，不执行文件内的模型或工具配置。</p>
          <PlainText key={draft.source} text={draft.text} />
          {data?.model && <section className="prof-action">
            <strong>仅此目标 · {data.model}</strong>
            <p>{active && `如切换将替换 ${role(active)}。`}下轮本机对话加载。启用或切换后保留对话记录，模型不沿用此前的上下文。</p>
            <button type="button" className="btn btn-primary" disabled={!canWrite || !draft.name.trim()}
              onClick={() => void apply({ ...draft, name: draft.name.trim(), action: 'import' }, true)}>导入并在此目标启用</button>
          </section>}
          <div className="prof-row">
            <button type="button" className="btn btn-soft" disabled={!canWrite || !draft.name.trim()}
              onClick={() => void apply({ ...draft, name: draft.name.trim(), action: 'import' })}>确认导入</button>
            <small>仅保存到本机</small>
            <button type="button" className="btn btn-ghost" disabled={busy} onClick={() => setDraft(undefined)}>取消导入</button>
          </div>
        </> : selected && data ? <>
          <div className="prof-row">
            {(Object.keys(pages) as Panel[]).map(page => <button type="button" key={page} className="btn btn-sm"
              aria-pressed={panel === page} onClick={() => { setPanel(page); setNotice(''); }}>
              {pages[page]}{page === 'reports' && running ? ' · 进行中' : ''}
            </button>)}
          </div>
          {panel === 'versions' ? <>
            {selected.package_id === 'presales' && <div className="prof-row">
              <p>前往售前 BSP 的客服工作台模板。授权仅本页生效，消息只发给示例买家。</p>
              <CustomerWorkbenchLink client={client} caps={caps} instance={instance} goalId={goalId} goalTitle={goalTitle} />
            </div>}
            {selected.package_id === 'delivery-review' && <p>按工程、需求、模块与 PR 核验交付证据，只给建议，不签收、不合并代码。</p>}
            {siblings.length > 1 && <div className="prof-row" aria-label="版本历史">
              <HistoryOutlined aria-hidden="true" />
              {siblings.map(v => <button type="button" disabled={busy} className="btn btn-sm" key={v.version}
                aria-pressed={sameVersion(v, selected)} onClick={() => choose(v)}>
                v{v.version}{sameVersion(v, active) && ' · 已启用'}
              </button>)}
            </div>}
            <p>{selected.source}{Date.parse(selected.created_at) > 0 && ` · ${new Date(selected.created_at).toLocaleString('zh-CN')}`}</p>
            <details><summary>SHA-256 · {selected.sha256.slice(0, 12)}</summary>
              <p>{selected.sha256}</p><p>职业包编号 {selected.package_id}</p>
            </details>
            <div className="prof-row">
              <button className="btn btn-soft btn-sm" type="button" disabled={busy} aria-expanded={sameVersion(body?.ref, selected)}
                onClick={() => body && sameVersion(body.ref, selected) ? setBody(undefined) : void read(versionRef(selected))}>
                <ReadOutlined aria-hidden="true" />{sameVersion(body?.ref, selected) ? '收起指引' : '查看指引'}
              </button>
              {selected.package_id.startsWith('bsp-') ? <span>在 BSP 管理器更新技能</span> :
                <button type="button" className="btn btn-ghost btn-sm" disabled={!canWrite} onClick={() => pickFile(selected)}>
                  <UploadOutlined aria-hidden="true" />导入新版本
                </button>}
            </div>
            {body && sameVersion(body.ref, selected) && <PlainText text={body.text} />}
            <section className="prof-action">
              <strong>{data.model ? `独立本机模型 · ${data.model}` : '尚未配置独立本机模型'}</strong>
              <p>{isActive ? '停用仅影响此目标后续轮次，已开始的对话不变。'
                : `仅此目标下轮对话加载。工具按岗位和宿主授权另行核对。${active ? '将替换 ' + role(active) + '。' : ''}`}</p>
              <small>启停或切换后保留对话记录，模型不沿用此前的上下文。</small>
              <button type="button" className={isActive ? 'btn btn-soft' : 'btn btn-primary'}
                disabled={!canWrite || (!isActive && !data.model)}
                onClick={() => void apply({ action: isActive ? 'disable' : 'activate', ...versionRef(selected) })}>
                {isActive ? '停用此版本' : rollback ? `回退到 v${selected.version}` : '在此目标启用'}
              </button>
            </section>
            <details>
              <summary>？ 怎样在对话中使用</summary>
              <p>在项目看板点「在此目标继续」，选择独立推理模型并发送。{!fromBoard && '也可以从项目看板进入原目标。'}
                普通咨询、外部顾问、编码工具不加载。切换版本无需重启，导入和评测不改变当前绑定。</p>
            </details>
          </> : <EvaluationPanel key={selected.sha256 + selected.package_id} version={selected} model={data.model}
            reports={data.evaluations ?? []} showReports={panel === 'reports'} disabled={!canWrite}
            onApply={apply} onReport={() => setPanel('reports')} />}
        </> : !busy && !error && <p>请选择本地职业说明文件。</p>}
      </section>
    </div>
  </div>;
}
