import { StrictMode } from 'react';
import { initializeTheme } from './theme/ThemeToggle';
import { createRoot } from 'react-dom/client';
import './styles/tokens.css';
import './styles/app.css';
import { App } from './App';
import { PROJECTS_ROOT, ProjectsApp } from './agents/ProjectsApp';

initializeTheme();

const projects = window.location.pathname.startsWith(PROJECTS_ROOT);

// 仅项目总览入口无 hash 时直达智能体看板；工作台默认进入新的 L3 工作台（#agents / #legacy 才回旧版界面）
if (!window.location.hash && window.location.pathname === PROJECTS_ROOT) {
  history.replaceState(null, '', `${window.location.pathname}${window.location.search}#agents`);
}

createRoot(document.getElementById('root')!).render(
  <StrictMode>
    {projects ? <ProjectsApp /> : <App />}
  </StrictMode>,
);
