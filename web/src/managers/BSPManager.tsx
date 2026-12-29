import type { ReactNode, RefObject } from 'react';
import { ManagerBadge, ManagerLink, ManagerRow, ManagerRows, WorkFacts } from './ManagerUI';
import { matches, relatedWork } from './navigation';
import type { BSPRoute, Navigate } from './navigation';
import { bspBindingChangeLabels, bspBindingLabels as bindingLabels } from './protocol';
import type { BSPInventory, BSPPackage, BSPRelease, BSPTarget, BSPVersion } from './protocol';

const targetLabels = {
  selected: '已选择', in_use: '在用 · 版本已固定', historical: '历史记录', unverified: '使用状态待核验',
};
const scopeLabels = new Map([['workspace', '工程'], ['store_team', '店铺与团队']]);
const inventoryLabels = {
  available: '', uninitialized: '尚未初始化', unverified: '暂无法核验',
};
const accessLabels = new Map([['public', '公开'], ['entitled', '按权益可见']]);

function versionName(version: BSPVersion) {
  const name = [version.publisher_id, version.suite_id].filter(Boolean).join(' / ');
  return [name, version.suite_revision === undefined ? '' : `修订 ${version.suite_revision}`].filter(Boolean).join(' · ');
}

function packageName(pkg: BSPPackage) {
  return `${pkg.source} / ${pkg.package_id} · 修订 ${pkg.package_revision}`;
}

function sameVersion(left: BSPVersion, right: BSPVersion) {
  return Boolean(left.publisher_id && left.suite_id && left.entry && left.suite_revision !== undefined &&
    left.publisher_id === right.publisher_id && left.suite_id === right.suite_id &&
    left.entry === right.entry && left.suite_revision === right.suite_revision);
}

function samePackage(left: BSPPackage | undefined, right: BSPPackage | undefined) {
  return Boolean(left && right && left.source === right.source &&
    left.package_id === right.package_id && left.package_revision === right.package_revision);
}

function releaseKey(release: BSPRelease, preset: boolean) {
  return JSON.stringify([preset, release.scope, release.publisher_id, release.suite_id,
    release.suite_revision, release.entry, release.package]);
}

function targetKey(target: BSPTarget) {
  return JSON.stringify([target.goal_id, target.goal_revision, target.task_id, target.run_id]);
}

const steps = [
  { title: '登记套件与修订', description: '登记发布者、适用行业与职业、套件修订以及资源包修订。清单记录入口、执行、验收与依赖。' },
  { title: '验收与发布', description: '独立核验入口、依赖、执行产物和撤权行为。通过后由具备权限的发布者发布获准的修订。' },
  { title: '目录可见与工程绑定', description: '按发布范围和当前身份查看目录。工程选用修订时核对安装与依赖，记录获准范围。' },
  { title: '核验授权与权益', description: '执行前按工程、身份、入口与操作核对授权及权益，解析确切的资源包修订。' },
  { title: '固定在途目标版本', description: '记录目标实际使用的套件和资源包修订。新目标使用当时获准的绑定，在途目标保留启动时固定的版本。' },
  { title: '升级、回退与撤权', description: '升级或回退会改变获准的新目标默认版本。撤权优先，相关实例后续操作须重新核验，历史引用保留供追溯。' },
];

export function BSPFlow({ route, navigate, detailHeading, host, project, leave, start }: {
  host: boolean; project?: string; leave: () => void; start?: () => void;
  route: Extract<BSPRoute, { tab: 'flow' }>; navigate: Navigate; detailHeading: RefObject<HTMLHeadingElement | null>;
}) {
  const step = steps[route.step] ?? steps[0];
  return <div className="manager-split manager-flow">
    <nav className="manager-list" aria-label="套件管理步骤">
      <ol className="manager-rows">
        {steps.map((item, index) => <ManagerRow key={item.title} current={index === route.step}
          title={<><span className="manager-step-index" aria-hidden="true">{index + 1}</span>{item.title}</>}
          onClick={() => navigate({ view: 'bsp', tab: 'flow', step: index })} />)}
      </ol>
    </nav>
    <section className="manager-detail">
      <h3 ref={detailHeading} tabIndex={-1}>{step.title}</h3>
      <p className="manager-note">{project ? `当前工程 · ${project}。可回到工作台在目标详情预览和选用获准套件。`
        : host ? '当前为看板宿主。先建项目，或在“查看范围”选择已有工程。' : '请在“查看范围”选择可连接的工程。'}</p>
      <p>这里只提供说明，不会登记、授权或更改绑定。请由有发布权限的发布者完成验收和发布。</p>
      <div className="manager-actions">
        {start ? <button type="button" className="btn btn-sm" onClick={start}>{project ? '返回工程工作台' : '去新建项目'}</button> : null}
        <ManagerLink onClick={leave}>关闭说明</ManagerLink>
      </div>
      <p>{step.description}</p>
      {route.step === 2 ? <dl className="manager-facts">
        <dt>实验</dt><dd>在隔离环境用样例验证候选修订，检查执行、验收和依赖。</dd>
        <dt>试行</dt><dd>在获准的团队、期限和操作范围内使用固定修订。</dd>
        <dt>正式</dt><dd>经独立验收与批准的修订，成为适用范围内新目标的默认版本。</dd>
      </dl> : null}
      {route.step < steps.length - 1 ? <div className="manager-detail-actions">
        <ManagerLink onClick={() => navigate({ view: 'bsp', tab: 'flow', step: route.step + 1 })}>下一步</ManagerLink>
      </div> : null}
    </section>
  </div>;
}

type GoalNavigation = {
  goalName: (id: string) => string | undefined;
  openGoal: (id: string) => void;
};

function matchesTarget(release: BSPRelease, target: BSPTarget) {
  return sameVersion(release, target.version) &&
    (samePackage(release.package, target.package) || (target.status === 'selected' && !target.package));
}

function ReleaseDetails({ release, preset, inventory, navigate, goalName, openGoal }: GoalNavigation & {
  release: BSPRelease; preset: boolean; inventory: BSPInventory; navigate: Navigate;
}) {
  const bindings = inventory.bindings.filter(binding => (!release.scope || binding.scope === release.scope) &&
    binding.version && sameVersion(release, binding.version));
  const targets = inventory.targets.filter(target => matchesTarget(release, target));
  return <>
    <p><ManagerBadge tone={preset ? undefined : 'accent'}>{preset ? '预置声明' : '可见发布版本'}</ManagerBadge></p>
    <h4>目标使用 · {versionName(release)}</h4>
    {targets.length ? <ul className="manager-references">{targets.map(target => <li key={targetKey(target)}>
      {goalName(target.goal_id) && <ManagerLink onClick={() => openGoal(target.goal_id)}>{goalName(target.goal_id)}</ManagerLink>}
      <span>{targetLabels[target.status]}</span>
      <ManagerLink onClick={() => navigate({ view: 'bsp', tab: 'targets', targetKey: targetKey(target) })}>使用记录</ManagerLink>
      <code>{target.goal_id}</code>
    </li>)}</ul> : <p>{inventory.targets_status === 'available' ? '当前清单暂无可与此修订对应的目标。' : '尚未核实使用记录。'}</p>}
    {preset ? <p className="manager-muted">预置声明列出可用的定义。工程的实际绑定和使用记录见下方。</p> : null}
    <dl className="manager-facts">
      <dt>发布者 / 套件</dt><dd>{versionName(release) || '待核验'}</dd>
      {release.industry ? <><dt>行业</dt><dd>{release.industry}</dd></> : null}
      {release.profession ? <><dt>职业</dt><dd>{release.profession}</dd></> : null}
      {release.scope ? <><dt>范围</dt><dd>{scopeLabels.get(release.scope) ?? release.scope}</dd></> : null}
      {release.access ? <><dt>目录权限</dt><dd>{accessLabels.get(release.access) ?? release.access}</dd></> : null}
      {release.entry ? <><dt>入口</dt><dd><code>{release.entry}</code></dd></> : null}
      {release.package ? <><dt>资源包</dt><dd>{packageName(release.package)}</dd></> : null}
      <dt>执行</dt><dd>{release.execution || '清单未提供'}</dd>
      <dt>验收</dt><dd>{release.verification || '清单未提供'}</dd>
    </dl>
    <h4>可见依赖</h4>
    {release.dependencies?.length ? <ul className="manager-references">
      {release.dependencies.map(dep => <li key={JSON.stringify(dep)}>
        <code>{dep.entry}</code><span>{packageName(dep.package)}</span>
      </li>)}
    </ul> : <p>当前清单暂无可见依赖。</p>}
    <h4>工程绑定</h4>
    {bindings.length ? <ul className="manager-references">{bindings.map(binding => <li key={binding.scope}>
      {bindingLabels[binding.status]}{binding.binding_revision !== undefined ? ` · 绑定修订 ${binding.binding_revision}` : ''}
    </li>)}</ul> : <p>{inventory.catalog_status === 'available' ? '当前清单暂无此修订的已核验绑定。' : '尚未核实绑定。'}</p>}

  </>;
}

function TargetDetails({ target, releases, navigate, goalName, openGoal }: GoalNavigation & { target: BSPTarget; releases: BSPRelease[]; navigate: Navigate }) {
  const published = releases.find(release => sameVersion(release, target.version) &&
    samePackage(release.package, target.package));
  return <>
    <p><ManagerBadge tone={target.status === 'in_use' ? 'success' : undefined}>{targetLabels[target.status]}</ManagerBadge></p>
    <dl className="manager-facts">
      {goalName(target.goal_id) && <><dt>打开原目标</dt><dd>
        <ManagerLink onClick={() => openGoal(target.goal_id)}>{goalName(target.goal_id)}</ManagerLink></dd></>}
      <WorkFacts reference={target} />
      <dt>目标修订</dt><dd>{target.goal_revision}</dd>
      <dt>套件版本</dt><dd>{versionName(target.version) || '待核验'}</dd>
      {target.version.entry ? <><dt>套件入口</dt><dd><code>{target.version.entry}</code></dd></> : null}
      {target.package ? <><dt>资源包</dt><dd>{packageName(target.package)}</dd></> : null}
      {target.dependency ? <><dt>依赖</dt><dd>{target.dependency.entry} · {packageName(target.dependency.package)}</dd></> : null}
      {target.stage ? <><dt>使用阶段</dt><dd>{target.stage === 'formal' ? '正式' : target.stage === 'trial' ? '试行' : target.stage}</dd></> : null}
      {target.binding_revision !== undefined ? <><dt>绑定修订</dt><dd>{target.binding_revision}</dd></> : null}
    </dl>
    <div className="manager-detail-actions">
      {published ? <ManagerLink onClick={() => navigate({ view: 'bsp', tab: 'catalog', releaseKey: releaseKey(published, false) })}>查看发布版本</ManagerLink> : null}
      <ManagerLink onClick={() => navigate({ view: 'mcp', tab: 'agents', related: { goal_id: target.goal_id, task_id: target.task_id, run_id: target.run_id } })}>查找关联智能体</ManagerLink>
    </div>
  </>;
}

export function BSPManager({ route, inventory, query, navigate, detailHeading, goalName, openGoal }: GoalNavigation & {
  route: Exclude<BSPRoute, { tab: 'flow' }>;
  inventory: BSPInventory;
  query: string;
  navigate: Navigate;
  detailHeading: RefObject<HTMLHeadingElement | null>;
}) {
  const { presets, releases, bindings, targets, catalog_status, targets_status } = inventory;
  const empty = query.trim() ? '暂无匹配项。' : '';
  let content: ReactNode;
  if (route.tab === 'catalog') {
    const all = [...releases.map(release => ({ release, preset: false })), ...presets.map(release => ({ release, preset: true }))];
    const visible = ({ release }: typeof all[number]) => matches(query, release.name, release.publisher_id,
      release.suite_id, release.suite_revision, release.entry, release.industry, release.profession, release.package?.package_id);
    const selected = all.find(({ release, preset }) => releaseKey(release, preset) === route.releaseKey);
    const suiteKey = (release: BSPRelease) => release.publisher_id && release.suite_id
      ? JSON.stringify([release.publisher_id, release.suite_id]) : releaseKey(release, false);
    const groups = new Map<string, typeof all>();
    for (const item of all) {
      const key = suiteKey(item.release);
      if (!groups.has(key)) groups.set(key, []);
      groups.get(key)!.push(item);
    }
    const choose = (item: typeof all[number]) => navigate({
      view: 'bsp', tab: 'catalog', releaseKey: releaseKey(item.release, item.preset),
    });
    const summary = ({ release, preset }: typeof all[number]) => {
      if (preset) return `预置声明 · 修订 ${release.suite_revision ?? '待核实'}`;
      const scope = scopeLabels.get(release.scope ?? '') ?? release.scope ?? '范围待核实';
      const binding = bindings.find(item => item.scope === release.scope && item.entry === release.entry);
      const state = !binding || binding.status === 'unverified' ? '绑定待核验' : binding.status === 'unbound' ? '未绑定'
        : binding.version && sameVersion(release, binding.version) ? bindingLabels[binding.status] : '另有绑定修订';
      return `${scope} · 已发布修订 ${release.suite_revision ?? '待核实'} · ${state}`;
    };
    const group = selected && groups.get(suiteKey(selected.release));
    content = <div className="manager-split" data-detail={Boolean(route.releaseKey)}>
      <ManagerRows title="业务套件" empty={empty || '暂无可见套件。'}>
        {[...groups].filter(([, items]) => items.some(visible)).map(([key, items]) => {
          const first = items.find(visible)!;
          const names = [...new Set(items.map(({ release }) => release.name || release.suite_id || '未命名套件'))];
          const versions = items.filter(item => !item.preset);
          const usage = targets.filter(target => items.some(({ release }) => matchesTarget(release, target)));
          const status = versions.length ? versions.map(summary).join(' / ') :
            catalog_status === 'unverified' ? '发布状态待核验' : '仅有预置声明';
          return <ManagerRow key={key} title={names.join(' / ')} current={group === items}
            meta={[first.release.publisher_id, status, usage.length ? `${usage.length} 条使用记录` : ''].filter(Boolean).join(' · ')}
            onClick={() => choose(first)} />;
        })}
      </ManagerRows>
      {route.releaseKey ? <section className="manager-detail">
        <h3 ref={detailHeading} tabIndex={-1}>{selected?.release.name || selected?.release.suite_id || '套件详情'}</h3>
        {group && group.length > 1 && <nav className="manager-tabs" aria-label="范围与修订">
          {group.map(item => <button type="button" className="btn btn-sm" key={releaseKey(item.release, item.preset)}
            aria-current={selected === item ? 'page' : undefined} onClick={() => choose(item)}>{summary(item)}</button>)}
        </nav>}
        {selected ? <ReleaseDetails {...selected} inventory={inventory} navigate={navigate} goalName={goalName} openGoal={openGoal} />
          : <p>此修订当前已不可查看。</p>}
      </section> : <p className="manager-placeholder">选择套件，核对声明、可见发布、绑定与目标使用。</p>}
    </div>;
  } else if (route.tab === 'bindings') {
    const visible = bindings.filter(binding => matches(query, binding.entry, binding.scope,
      bindingLabels[binding.status], binding.version && versionName(binding.version)));
    content = visible.length ? <ul className="manager-rows manager-bindings">
      {visible.map(binding => <li key={JSON.stringify([binding.scope, binding.entry])}>
        <strong>{binding.entry}</strong>
        <ManagerBadge tone={binding.status === 'formal' ? 'success' : binding.status === 'trial' ? 'warn' : undefined}>{bindingLabels[binding.status]}</ManagerBadge>
        <dl className="manager-facts">
          {binding.scope ? <><dt>范围</dt><dd>{scopeLabels.get(binding.scope) ?? binding.scope}</dd></> : null}
          {binding.version ? <><dt>套件版本</dt><dd>{versionName(binding.version)}</dd></> : null}
          {binding.binding_revision !== undefined ? <><dt>绑定修订</dt><dd>{binding.binding_revision}</dd></> : null}
          {binding.package ? <><dt>资源包</dt><dd>{packageName(binding.package)}</dd></> : null}
          {binding.last_change ? <><dt>最近绑定变更</dt><dd>
            {bspBindingChangeLabels[binding.last_change.action]} · <code>{binding.last_change.receipt_id}</code>
          </dd></> : null}
        </dl>
      </li>)}
    </ul> : <p className="manager-empty">{empty || '当前工程暂无可见的绑定记录。'}</p>;
  } else {
    const related = route.related;
    const visible = related ? targets.filter(target => relatedWork(related, target))
      : targets.filter(target => matches(query, goalName(target.goal_id), target.goal_id, target.task_id, target.run_id, versionName(target.version), targetLabels[target.status]));
    const selected = targets.find(target => targetKey(target) === route.targetKey);
    content = <div className="manager-split" data-detail={Boolean(route.targetKey)}>
      <ManagerRows title="目标使用" empty={related ? '当前清单未核实此实例与套件的关联。' : empty || '暂无可见目标使用记录。'}>
        {visible.map(target => <ManagerRow key={targetKey(target)} title={goalName(target.goal_id) || target.goal_id} meta={versionName(target.version)}
          status={<ManagerBadge tone={target.status === 'in_use' ? 'success' : undefined}>{targetLabels[target.status]}</ManagerBadge>}
          current={route.targetKey === targetKey(target)}
          onClick={() => navigate({ ...route, targetKey: targetKey(target) })} />)}
      </ManagerRows>
      {route.targetKey ? <section className="manager-detail">
        <h3 ref={detailHeading} tabIndex={-1}>{selected ? goalName(selected.goal_id) || selected.goal_id : '目标使用详情'}</h3>
        {selected ? <TargetDetails goalName={goalName} openGoal={openGoal} target={selected} releases={releases} navigate={navigate} /> : <p>此目标的套件记录当前已不可查看。</p>}
      </section> : <p className="manager-placeholder">选择一个目标查看套件版本。</p>}
    </div>;
  }
  return <>
    {catalog_status !== 'available' ? <p className="manager-note">工程套件目录{inventoryLabels[catalog_status]}。</p> : null}
    {targets_status !== 'available' ? <p className="manager-note">目标使用记录{inventoryLabels[targets_status]}。</p> : null}
    {inventory.truncated ? <p className="manager-note">当前清单只显示部分结果。</p> : null}
    {content}
  </>;
}
