import type { WebProjectInfo } from '../api/types';
import { clearProjectThreadDrafts } from './useSessions';
import { removeBoardField } from './useGoalRouting';

// 这里只保存停止自动连接的偏好。身份、工程及可用操作仍由宿主重新核验。
const marker = (project: WebProjectInfo) => 'teda.signed-out:' + JSON.stringify([project.id, project.workspace_id]);
const channel = 'teda-project-logout';
const localLocks = new Set<string>();

export function signedOut(project: WebProjectInfo) {
  const key = marker(project);
  if (localLocks.has(key)) return true;
  try { if (sessionStorage.getItem(key)) return true; } catch { /* 仍核对同源标记 */ }
  try { return Boolean(localStorage.getItem(key)); } catch { return false; }
}

export function lockProject(project: WebProjectInfo, announce = false) {
  const key = marker(project);
  localLocks.add(key);
  removeBoardField('workbench-drafts:' + JSON.stringify([project.id, project.workspace_id]));
  clearProjectThreadDrafts(project.id, project.workspace_id);
  try { sessionStorage.setItem(key, '1'); } catch { /* 当前页面仍保持注销 */ }
  if (!announce) return;
  try { localStorage.setItem(key, '1'); } catch { /* 继续通知其他标签 */ }
  if (typeof BroadcastChannel !== 'undefined') {
    const bus = new BroadcastChannel(channel);
    bus.postMessage(key);
    bus.close();
  }
}

export function reconnectVerified(project: WebProjectInfo) {
  const key = marker(project);
  localLocks.delete(key);
  try { sessionStorage.removeItem(key); } catch { /* 下次加载需重新核验 */ }
  try { localStorage.removeItem(key); } catch { /* 未获准持久化 */ }
}

export function observeLogout(projects: WebProjectInfo[], disconnect: (project: WebProjectInfo) => void) {
  const receive = (key: unknown) => {
    const project = projects.find(item => marker(item) === key);
    if (project && !localLocks.has(marker(project))) disconnect(project);
  };
  const onStorage = (event: StorageEvent) => { if (event.newValue === '1') receive(event.key); };
  const bus = typeof BroadcastChannel !== 'undefined' ? new BroadcastChannel(channel) : null;
  if (bus) bus.onmessage = event => receive(event.data);
  window.addEventListener('storage', onStorage);
  const check = () => projects.filter(signedOut).forEach(project => receive(marker(project)));
  window.addEventListener('pageshow', check);
  check();
  return () => {
    window.removeEventListener('storage', onStorage);
    window.removeEventListener('pageshow', check);
    bus?.close();
  };
}
