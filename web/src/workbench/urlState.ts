/**
 * TEDA L4 -> L3 -> L2 -> L1 工作台 URL 锚点同步契约。
 * 保证 F5 刷新后精确回到原层级、项目、目标、主签、议题、运行号与命令定位点。
 */

export type WorkbenchLevel = 'L4' | 'L3' | 'L2' | 'L1';
export type L3MainTab = 'home' | 'chat';
export type RightRailPanel = '' | 'files' | 'branches' | 'mgmt';
export type C1ListTab = 'tasks' | 'artifacts' | 'changes';

export interface WorkbenchUrlState {
  level: WorkbenchLevel;
  proj: string;
  goal: string;
  tab: L3MainTab;
  topic: string;
  bot: string;
  task: string;
  run: string;
  anchor: number;
  file: string;
  c1Tab: C1ListTab;
  rail: RightRailPanel;
}

export const DEFAULT_WORKBENCH_URL_STATE: WorkbenchUrlState = {
  level: 'L4',
  proj: '',
  goal: '',
  tab: 'chat',
  topic: '',
  bot: '',
  task: '',
  run: '',
  anchor: 0,
  file: '',
  c1Tab: 'tasks',
  rail: '',
};

const VALID_LEVELS = new Set<WorkbenchLevel>(['L4', 'L3', 'L2', 'L1']);
const VALID_TABS = new Set<L3MainTab>(['home', 'chat']);
const VALID_RAILS = new Set<RightRailPanel>(['', 'files', 'branches', 'mgmt']);
const VALID_C1_TABS = new Set<C1ListTab>(['tasks', 'artifacts', 'changes']);

function cleanId(raw: string | null): string {
  if (!raw) return '';
  const trimmed = raw.trim();
  // 防注入与非法路径片段
  if (trimmed.length > 128 || trimmed.includes('..') || /[\r\n<>]/.test(trimmed)) return '';
  return trimmed;
}

export function parseWorkbenchUrlState(input: string): WorkbenchUrlState {
  let rawQuery = input;
  if (rawQuery.startsWith('#wb?')) rawQuery = rawQuery.slice(4);
  else if (rawQuery.startsWith('#?')) rawQuery = rawQuery.slice(2);
  else if (rawQuery.startsWith('#')) rawQuery = rawQuery.slice(1);
  else if (rawQuery.startsWith('?')) rawQuery = rawQuery.slice(1);
  const params = new URLSearchParams(rawQuery);
  const rawLevel = (params.get('level') ?? 'L4').toUpperCase() as WorkbenchLevel;
  let level: WorkbenchLevel = VALID_LEVELS.has(rawLevel) ? rawLevel : 'L4';

  const proj = cleanId(params.get('proj'));
  const goal = cleanId(params.get('goal'));
  const rawTab = (params.get('tab') ?? 'chat') as L3MainTab;
  const tab: L3MainTab = VALID_TABS.has(rawTab) ? rawTab : 'chat';
  const topic = cleanId(params.get('topic'));
  const bot = cleanId(params.get('bot'));
  const task = cleanId(params.get('task'));
  const run = cleanId(params.get('run'));
  const file = cleanId(params.get('file'));
  const rawAnchor = Number.parseInt(params.get('anchor') ?? '0', 10);
  const anchor = Number.isFinite(rawAnchor) && rawAnchor > 0 ? rawAnchor : 0;
  const rawC1 = (params.get('c1') ?? 'tasks') as C1ListTab;
  const c1Tab: C1ListTab = VALID_C1_TABS.has(rawC1) ? rawC1 : 'tasks';
  const rawRail = (params.get('rail') ?? '') as RightRailPanel;
  const rail: RightRailPanel = VALID_RAILS.has(rawRail) ? rawRail : '';

  // 层级完整性兜底：L3 可从空工程开始，L2/L1 需任务，L1 需文件引用
  if (level === 'L3' && !goal && (!proj || params.has('goal'))) {
    level = 'L4';
  }
  if ((level === 'L2' || level === 'L1') && !task) {
    level = goal ? 'L3' : 'L4';
  }
  if (level === 'L1' && !file) {
    level = task ? 'L2' : goal ? 'L3' : 'L4';
  }

  return { level, proj, goal, tab, topic, bot, task, run, anchor, file, c1Tab, rail };
}

export function serializeWorkbenchUrlState(state: WorkbenchUrlState): string {
  const params = new URLSearchParams();
  params.set('level', state.level);
  if (state.level !== 'L4') {
    if (state.proj) params.set('proj', state.proj);
    if (state.goal) params.set('goal', state.goal);
    if (state.level === 'L3') {
      params.set('tab', state.tab);
      if (state.topic) params.set('topic', state.topic);
    }
    if (state.level === 'L2' || state.level === 'L1') {
      if (state.bot) params.set('bot', state.bot);
      if (state.task) params.set('task', state.task);
      if (state.run) params.set('run', state.run);
      if (state.anchor > 0) params.set('anchor', String(state.anchor));
      if (state.c1Tab !== 'tasks') params.set('c1', state.c1Tab);
      if (state.level === 'L1' && state.file) params.set('file', state.file);
    }
    if (state.rail) params.set('rail', state.rail);
  }
  const qs = params.toString();
  return qs ? `#wb?${qs}` : '';
}

export function readWorkbenchUrlStateFromLocation(): WorkbenchUrlState {
  if (typeof window === 'undefined') return { ...DEFAULT_WORKBENCH_URL_STATE };
  return parseWorkbenchUrlState(window.location.hash || window.location.search);
}
