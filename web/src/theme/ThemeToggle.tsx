import { useState, useSyncExternalStore } from 'react';
import { NativeDialog } from '../components/NativeDialog';
import { useViewportLayout } from '../hooks/useViewportLayout';

export type Theme = 'dark' | 'light';
type ThemePalette = 'default' | 'aurora';
const themeKey = 'teda.theme';
const paletteKey = 'teda.theme.palette';
const themeChangeEvent = 'teda:themechange';
const parseTheme = (value: string | null | undefined): Theme => value === 'light' ? 'light' : 'dark';
const parsePalette = (value: string | null | undefined): ThemePalette => value === 'aurora' ? 'aurora' : 'default';

function applyPreferences({ theme, palette }: { theme?: Theme; palette?: ThemePalette }) {
  const { dataset } = document.documentElement;
  if (theme) {
    dataset.theme = theme;
    dataset.colorMode = theme;
    let meta = document.querySelector<HTMLMetaElement>('meta[name="color-scheme"]');
    if (!meta) {
      meta = document.createElement('meta');
      meta.name = 'color-scheme';
      document.head.append(meta);
    }
    meta.content = theme;
  }
  if (palette === 'aurora') dataset.themePalette = palette;
  if (palette === 'default') delete dataset.themePalette;
  document.dispatchEvent(new Event(themeChangeEvent));
}

function syncStoredTheme(event: StorageEvent) {
  const { key, storageArea } = event;
  if (key !== themeKey && key !== paletteKey && key !== null) return;
  try {
    if (storageArea !== localStorage) return;
    applyPreferences({
      theme: key !== paletteKey ? parseTheme(storageArea.getItem(themeKey)) : undefined,
      palette: key !== themeKey ? parsePalette(storageArea.getItem(paletteKey)) : undefined,
    });
  } catch { /* 存储受限时保留当前页面的外观 */ }
}

export function initializeTheme() {
  let theme: Theme = 'dark';
  let palette: ThemePalette = 'default';
  try {
    theme = parseTheme(localStorage.getItem(themeKey));
    palette = parsePalette(localStorage.getItem(paletteKey));
  } catch { /* 使用默认值 */ }
  applyPreferences({ theme, palette });
  window.addEventListener('storage', syncStoredTheme);
}

function readTheme() {
  return parseTheme(document.documentElement.dataset.theme);
}

function readPalette() {
  return parsePalette(document.documentElement.dataset.themePalette);
}

function subscribeTheme(listener: () => void) {
  document.addEventListener(themeChangeEvent, listener);
  return () => document.removeEventListener(themeChangeEvent, listener);
}

export function useTheme(): Theme {
  return useSyncExternalStore(subscribeTheme, readTheme);
}

export function useThemePalette(): ThemePalette {
  return useSyncExternalStore(subscribeTheme, readPalette);
}

export function ThemeToggle() {
  const { isNarrowNav } = useViewportLayout();
  const [open, setOpen] = useState(false);
  const [unsaved, setUnsaved] = useState(false);
  const theme = useTheme();
  const aurora = useThemePalette() === 'aurora';
  const toggleTheme = () => {
    const next = readTheme() === 'dark' ? 'light' : 'dark';
    applyPreferences({ theme: next });
    try { localStorage.setItem(themeKey, next); } catch { setUnsaved(true); }
  };
  const togglePalette = () => {
    const next = readPalette() === 'aurora' ? 'default' : 'aurora';
    applyPreferences({ palette: next });
    try {
      if (next === 'aurora') localStorage.setItem(paletteKey, next);
      else localStorage.removeItem(paletteKey);
    } catch { setUnsaved(true); }
  };
  const current = (theme === 'dark' ? '深色' : '浅色') + '主题 · ' + (aurora ? '极光' : '默认') + '配色';
  const controls = <>
    <span className="theme-controls">
      <button type="button" className="theme-toggle" onClick={toggleTheme}
        aria-label={theme === 'dark' ? '切换到浅色主题' : '切换到深色主题'}
        title={`当前为${current}`}>
        <span aria-hidden="true">{theme === 'dark' ? '☀' : '☾'}</span>
        {theme === 'dark' ? '浅色主题' : '深色主题'}
      </button>
      <button type="button" className="theme-toggle theme-toggle-aurora" onClick={togglePalette} aria-pressed={aurora}>
        <span className="theme-aurora-swatch" aria-hidden="true" />
        极光
        <span className="theme-aurora-check" aria-hidden="true">✓</span>
      </button>
    </span>
    {unsaved && <span role="status">无法保存外观偏好，本次更改仅对当前页面生效。</span>}
  </>;
  return isNarrowNav ? <>
    <button type="button" className="theme-toggle" aria-haspopup="dialog" onClick={() => setOpen(true)}>外观</button>
    <NativeDialog open={open} title="外观" onClose={() => setOpen(false)}>
      <p role="status">已选 {current}</p>
      {controls}
    </NativeDialog>
  </> : controls;
}
