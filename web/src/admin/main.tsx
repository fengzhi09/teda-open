/// <reference types="vite/client" />
import { StrictMode, useCallback, useEffect, useMemo, useState, type FormEvent, type ReactNode } from 'react';
import { createRoot } from 'react-dom/client';
import {
  Alert,
  App,
  Button,
  ConfigProvider,
  Drawer,
  Input,
  Modal,
  Segmented,
  Select,
  Skeleton,
  Spin,
} from 'antd';
import zhCN from 'antd/locale/zh_CN';
import {
  AuditOutlined,
  BoldOutlined,
  BulbOutlined,
  CodeOutlined,
  LayoutOutlined,
  DesktopOutlined,
  EditOutlined,
  EyeOutlined,
  FileTextOutlined,
  FolderOutlined,
  FontSizeOutlined,
  HistoryOutlined,
  ItalicOutlined,
  MessageOutlined,
  MinusOutlined,
  OrderedListOutlined,
  ReloadOutlined,
  RollbackOutlined,
  SaveOutlined,
  UnorderedListOutlined,
} from '@ant-design/icons';
import MDEditor, { commands, type ICommand } from '@uiw/react-md-editor';
import rehypeSanitize from 'rehype-sanitize';
import { BrandLink } from '../components/BrandMark';
import { initializeTheme, ThemeToggle, useTheme, useThemePalette } from '../theme/ThemeToggle';
import { PromptEvaluation } from './evaluation';
import { adminTheme } from './theme';
import '../styles/tokens.css';
import './admin.css';

type PromptMeta = { role: string; title: string; group: string; status: string };
type PromptVersion = { role: string; text: string; sha256: string };
type Load<T> = { phase: 'loading' } | { phase: 'error'; message: string } | { phase: 'ready'; data: T };
type Doc =
  | { phase: 'loading'; role: string }
  | { phase: 'error'; role: string; message: string }
  | { phase: 'ready'; role: string; saved: PromptVersion; draft: string };
type Mode = 'edit' | 'live' | 'preview';
type Group = { name: string; items: PromptMeta[] };

const API_BASE = '/api/prompts';
const TOKEN_KEY = 'teda.admin.token';
const DEFAULT_ROLE = 'l3-experience';
const SHORT_LINE_MAX = 60;
const SECTION_TITLES = ['优化方向', '检测重点'] as const;
type SectionTitle = (typeof SECTION_TITLES)[number];
const SECTION_HEADING = /^##\s+(优化方向|检测重点)\s*$/;

// 预览只渲染纯 Markdown：剥离 HTML、脚本、媒体与链接，防止提示词内容带出外链或追踪地址
const SANITIZE = {
  rehypePlugins: [rehypeSanitize],
  skipHtml: true,
  disallowedElements: ['img', 'iframe', 'video', 'audio', 'source', 'object', 'embed', 'script', 'style', 'a'],
  unwrapDisallowed: true,
};

function tool(label: string, icon: ReactNode, command: ICommand): ICommand {
  return {
    ...command,
    icon: (
      <>
        {icon}
        <span className="tool-label">{label}</span>
      </>
    ),
    // 组件默认提示是英文，这里同时改标题、悬浮提示与无障碍名称
    buttonProps: { ...command.buttonProps, 'aria-label': label, title: label },
  };
}

const TOOLS: ICommand[] = [
  tool('加粗', <BoldOutlined />, commands.bold),
  tool('斜体', <ItalicOutlined />, commands.italic),
  tool('标题', <FontSizeOutlined />, commands.heading),
  tool('引用', <MessageOutlined />, commands.quote),
  tool('代码', <CodeOutlined />, commands.code),
  tool('无序列表', <UnorderedListOutlined />, commands.unorderedListCommand),
  tool('有序列表', <OrderedListOutlined />, commands.orderedListCommand),
  tool('分隔线', <MinusOutlined />, commands.divider),
];

const MODE_OPTIONS: { label: string; value: Mode; icon: ReactNode }[] = [
  { label: '编辑', value: 'edit', icon: <EditOutlined /> },
  { label: '分栏', value: 'live', icon: <LayoutOutlined /> },
  { label: '预览', value: 'preview', icon: <EyeOutlined /> },
];

const NARROW_MODE_OPTIONS: { label: string; value: Mode; icon: ReactNode }[] = MODE_OPTIONS.filter(
  (option) => option.value !== 'live',
);

const NOTE_STYLES: Record<SectionTitle, { modifier: string; icon: ReactNode }> = {
  优化方向: { modifier: 'note--direction', icon: <BulbOutlined /> },
  检测重点: { modifier: 'note--focus', icon: <AuditOutlined /> },
};

class ApiError extends Error {
  constructor(
    message: string,
    readonly status: number,
  ) {
    super(message);
    this.name = 'ApiError';
  }
}

async function request<T>(token: string, path: string, init: RequestInit = {}): Promise<T> {
  let response: Response;
  try {
    response = await fetch(`${API_BASE}${path}`, {
      ...init,
      headers: {
        Authorization: `Bearer ${token}`,
        ...(init.body ? { 'Content-Type': 'application/json' } : {}),
      },
    });
  } catch {
    throw new ApiError('无法连接本机管理服务，请确认服务已启动', 0);
  }

  let serverMessage = '';
  if (!response.ok) {
    try {
      const body: unknown = await response.json();
      if (body && typeof body === 'object' && 'error' in body && typeof body.error === 'string') {
        serverMessage = body.error;
      }
    } catch {
      // 响应体不是约定格式时退回到通用提示
    }
    if (response.status === 401) throw new ApiError('口令无效或已失效，请重新输入', 401);
    throw new ApiError(serverMessage || `请求失败（HTTP ${response.status}）`, response.status);
  }
  return (await response.json()) as T;
}

function describeError(error: unknown): string {
  if (error instanceof ApiError && error.status === 409) {
    return '保存冲突：服务器上的提示词已被其他窗口修改。当前草稿已保留且未覆盖，请先复制草稿内容，再重新读取最新版本后重新提交。';
  }
  return error instanceof Error ? error.message : '发生未知错误，请重试';
}

function storeToken(value: string) {
  try {
    sessionStorage.setItem(TOKEN_KEY, value);
  } catch {
    // 隐私模式下存储不可用，口令只在内存中保留
  }
}

function clearStoredToken() {
  try {
    sessionStorage.removeItem(TOKEN_KEY);
  } catch {
    // 同上
  }
}

function loadStoredToken(): string {
  try {
    return sessionStorage.getItem(TOKEN_KEY) ?? '';
  } catch {
    return '';
  }
}

// 口令只允许在地址栏出现一次：读取后立刻用 replaceState 清除，避免留在历史记录或被整段复制
function takeTokenFromHash(): string {
  const match = /(?:^|[#&])token=([^&]*)/.exec(location.hash);
  if (!match) return '';
  history.replaceState(null, '', location.pathname + location.search);
  try {
    return decodeURIComponent(match[1]);
  } catch {
    return match[1];
  }
}

const hashToken = takeTokenFromHash();
if (hashToken) storeToken(hashToken);
const bootToken = hashToken || loadStoredToken();

function useMediaQuery(query: string): boolean {
  const [matches, setMatches] = useState(() => window.matchMedia(query).matches);
  useEffect(() => {
    const mql = window.matchMedia(query);
    const onChange = () => setMatches(mql.matches);
    onChange();
    mql.addEventListener('change', onChange);
    return () => mql.removeEventListener('change', onChange);
  }, [query]);
  return matches;
}

const shortSha = (sha256: string) => sha256.slice(0, 8);
const countChars = (text: string) => text.replace(/\s/g, '').length;

function toGroups(prompts: PromptMeta[], keyword = ''): Group[] {
  const needle = keyword.trim().toLowerCase();
  const buckets = new Map<string, PromptMeta[]>();
  for (const item of prompts) {
    const name = item.group || '未分组';
    if (needle && !`${item.title} ${item.role} ${name}`.toLowerCase().includes(needle)) continue;
    const bucket = buckets.get(name) ?? [];
    bucket.push(item);
    buckets.set(name, bucket);
  }
  // Map 保留首次出现的顺序，因此目录顺序与后端一致
  return [...buckets].map(([name, items]) => ({ name, items }));
}

function describeStatus(status: string): { label: string; on: boolean } {
  const label = status.trim() || '未知';
  return { label, on: label === '支持加载' };
}

function readSections(text: string): Record<SectionTitle, { count: number; body: string }> {
  const sections: Record<SectionTitle, { count: number; body: string }> = {
    优化方向: { count: 0, body: '' },
    检测重点: { count: 0, body: '' },
  };
  let current: SectionTitle | null = null;
  for (const line of text.split(/\r?\n/)) {
    const heading = SECTION_HEADING.exec(line);
    if (heading) {
      current = heading[1] as SectionTitle;
      sections[current].count += 1;
      continue;
    }
    // 遇到下一个一级或二级标题即结束本节，三级标题视为节内内容
    if (current && /^#{1,2}\s/.test(line)) current = null;
    if (current) sections[current].body += `${line}\n`;
  }
  return sections;
}

function shortLines(body: string): string[] {
  return body
    .split(/\r?\n/)
    .map((line) => line.replace(/^\s*(?:[-*+]|\d+[.)])\s*/, '').trim())
    .filter((line) => line !== '' && !line.startsWith('#') && !line.startsWith('```') && line.length <= SHORT_LINE_MAX);
}

function validateDraft(text: string): string | null {
  const sections = readSections(text);
  for (const title of SECTION_TITLES) {
    const { count, body } = sections[title];
    if (count === 0) return `缺少“## ${title}”一节，请补充后再保存`;
    if (count > 1) return `“## ${title}”出现了 ${count} 次，请只保留一处`;
    if (!body.trim()) return `“## ${title}”一节内容为空，请补充后再保存`;
  }
  return null;
}

function StateLine({ text }: { text: string }) {
  return (
    <div className="state-line" role="status">
      <Spin size="small" />
      <span>{text}</span>
    </div>
  );
}

function TokenGate({ authError, onSubmit }: { authError: string; onSubmit: (token: string) => void }) {
  const [value, setValue] = useState('');
  const [error, setError] = useState('');

  const handleSubmit = (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault();
    const token = value.trim();
    if (!token) {
      setError('请输入管理口令');
      return;
    }
    onSubmit(token);
  };

  return (
    <main className="gate">
      <form className="gate-card" onSubmit={handleSubmit}>
        <div className="gate-head">
          <BrandLink className="gate-brand" size={32}
            onHome={() => document.getElementById('admin-token')?.focus()}>
            <span>TEDA 系统管理</span>
          </BrandLink>
          <ThemeToggle />
        </div>
        <p className="gate-lead">请输入管理口令以进入提示词编辑台。</p>
        <label htmlFor="admin-token">管理口令</label>
        <Input.Password
          id="admin-token"
          size="large"
          value={value}
          onChange={(event) => {
            setValue(event.target.value);
            setError('');
          }}
          autoComplete="off"
          spellCheck={false}
          placeholder="粘贴 #token= 后面的口令"
          aria-invalid={error ? true : undefined}
          aria-describedby="gate-help"
        />
        {error && (
          <p className="gate-error" role="alert">
            {error}
          </p>
        )}
        {authError && <Alert className="gate-alert" type="error" showIcon message={authError} />}
        <Button type="primary" size="large" block htmlType="submit">
          进入管理台
        </Button>
        <p id="gate-help" className="gate-help">
          口令是启动命令中 <code>#token=</code> 后面的那一串字符。它只保存在本机浏览器的当前会话里，仅用于访问本机管理接口，不会显示，也不会发往其他地方。
        </p>
      </form>
    </main>
  );
}

function Notes({ text, status }: { text: string | null; status?: string }) {
  const noteHints: Record<string, string> = {
    '角色模板': '这份模板可编辑，尚未接入自动调度。',
    '支持加载': '启动新后台时通过 TEDA_PROMPT_DIR 加载，已运行的后台保留原版本。',
    '候选模板': '这份候选模板尚未接入后台。',
  };
  const sections = useMemo(() => (text === null ? null : readSections(text)), [text]);
  return (
    <aside className="notes" aria-label="要点便笺">
      {SECTION_TITLES.map((title) => {
        const section = sections?.[title];
        const items = section ? shortLines(section.body) : [];
        return (
          <section key={title} className={`note ${NOTE_STYLES[title].modifier}`}>
            <h2 className="note-title">
              <span className="note-icon" aria-hidden="true">
                {NOTE_STYLES[title].icon}
              </span>
              <span>{title}</span>
              <span className="note-count">{text === null ? '—' : items.length}</span>
            </h2>
            {section && section.count !== 1 && (
              <p className="note-warn">
                {section.count === 0 ? `正文缺少“## ${title}”一节` : `“## ${title}”出现了 ${section.count} 次，请只保留一处`}
              </p>
            )}
            {items.length > 0 ? (
              <ol className="note-list">
                {items.map((item, index) => (
                  <li key={index}>{item}</li>
                ))}
              </ol>
            ) : (
              <p className="note-empty">
                {text === null ? '加载正文后显示。' : `在正文“## ${title}”下写短句，会实时显示在这里，可直接在编辑器中修改。`}
              </p>
            )}
          </section>
        );
      })}
      <p className="note-tip">两组内容提取自正文，修改请直接在编辑器中进行。</p>
      {status && noteHints[status] ? (
        <p className="note-tip">{noteHints[status]}</p>
      ) : null}
    </aside>
  );
}

function Workspace({ token, onUnauthorized }: { token: string; onUnauthorized: (message: string) => void }) {
  const { modal } = App.useApp();
  const narrow = useMediaQuery('(max-width: 1000px)');

  const [list, setList] = useState<Load<PromptMeta[]>>({ phase: 'loading' });
  const [listSeq, setListSeq] = useState(0);
  const [keyword, setKeyword] = useState('');
  const [selectedRole, setSelectedRole] = useState<string | null>(null);
  const [doc, setDoc] = useState<Doc | null>(null);
  const [docSeq, setDocSeq] = useState(0);
  const [mode, setMode] = useState<Mode>(() => (narrow ? 'edit' : 'live'));
  const [saving, setSaving] = useState(false);
  const [confirmOpen, setConfirmOpen] = useState(false);
  const [error, setError] = useState('');
  const effectiveMode: Mode = narrow && mode === 'live' ? 'edit' : mode;
  const [conflict, setConflict] = useState(false);
  const [notice, setNotice] = useState('');
  const [historyOpen, setHistoryOpen] = useState(false);
  const [history, setHistory] = useState<Load<PromptVersion[]>>({ phase: 'loading' });
  const [historySeq, setHistorySeq] = useState(0);
  const [historyPick, setHistoryPick] = useState<PromptVersion | null>(null);

  const failWith = useCallback(
    (err: unknown, fallback: (message: string) => void) => {
      if (err instanceof ApiError && err.status === 401) onUnauthorized(describeError(err));
      else fallback(describeError(err));
    },
    [onUnauthorized],
  );

  // 各请求都用 cancelled 标记丢弃过期响应，避免快速切换时旧结果覆盖新选择
  useEffect(() => {
    let cancelled = false;
    setList({ phase: 'loading' });
    request<PromptMeta[]>(token, '')
      .then((items) => {
        if (!cancelled) setList({ phase: 'ready', data: items });
      })
      .catch((err: unknown) => {
        if (!cancelled) failWith(err, (message) => setList({ phase: 'error', message }));
      });
    return () => {
      cancelled = true;
    };
  }, [token, failWith, listSeq]);

  useEffect(() => {
    if (list.phase !== 'ready') return;
    const roles = list.data.map((item) => item.role);
    if (!selectedRole || !roles.includes(selectedRole)) {
      setSelectedRole(roles.includes(DEFAULT_ROLE) ? DEFAULT_ROLE : (roles[0] ?? null));
    }
  }, [list, selectedRole]);

  useEffect(() => {
    if (!selectedRole) {
      setDoc(null);
      return;
    }
    const role = selectedRole;
    let cancelled = false;
    setDoc({ phase: 'loading', role });
    setError('');
    setConflict(false);
    setNotice('');
    request<PromptVersion>(token, `/${encodeURIComponent(role)}`)
      .then((saved) => {
        if (!cancelled) setDoc({ phase: 'ready', role, saved, draft: saved.text });
      })
      .catch((err: unknown) => {
        if (!cancelled) failWith(err, (message) => setDoc({ phase: 'error', role, message }));
      });
    return () => {
      cancelled = true;
    };
  }, [selectedRole, token, failWith, docSeq]);

  // 只展示与当前选中角色对应的正文，选中变化到新正文到达之间不显示旧内容
  const current = doc && doc.role === selectedRole ? doc : null;
  const ready = current?.phase === 'ready' ? current : null;
  const dirty = ready !== null && ready.draft !== ready.saved.text;
  const meta = list.phase === 'ready' ? (list.data.find((item) => item.role === selectedRole) ?? null) : null;
  const currentTitle = meta?.title ?? selectedRole ?? '';
  const status = meta ? describeStatus(meta.status) : null;
  const historyRole = ready?.role ?? null;

  useEffect(() => {
    if (!historyOpen) return;
    if (!historyRole) {
      setHistory({ phase: 'error', message: '正文尚未加载，无法读取历史' });
      return;
    }
    let cancelled = false;
    setHistory({ phase: 'loading' });
    setHistoryPick(null);
    request<PromptVersion[]>(token, `/${encodeURIComponent(historyRole)}/history`)
      .then((items) => {
        if (!cancelled) setHistory({ phase: 'ready', data: items });
      })
      .catch((err: unknown) => {
        if (!cancelled) {
          if (err instanceof ApiError && err.status === 401) {
            clearStoredToken();
            setHistory({
              phase: 'error',
              message: '登录口令已失效。当前稿件仍在编辑器中，请先复制草稿内容，再用终端给出的新链接重新打开；草稿不会保存到本地。',
            });
          } else {
            setHistory({ phase: 'error', message: describeError(err) });
          }
        }
      });
    return () => {
      cancelled = true;
    };
  }, [historyOpen, historyRole, token, historySeq]);

  useEffect(() => {
    const guard = (event: BeforeUnloadEvent) => {
      if (!dirty) return;
      event.preventDefault();
      // 部分浏览器要求设置 returnValue 才会弹出离开确认
      event.returnValue = '';
    };
    window.addEventListener('beforeunload', guard);
    return () => window.removeEventListener('beforeunload', guard);
  }, [dirty]);

  const groups = useMemo(() => toGroups(list.phase === 'ready' ? list.data : [], keyword), [list, keyword]);
  const selectOptions = useMemo(
    () =>
      toGroups(list.phase === 'ready' ? list.data : []).map((group) => ({
        label: `${group.name}（${group.items.length}）`,
        options: group.items.map((item) => ({ value: item.role, label: item.title, search: `${item.title} ${item.role} ${group.name}` })),
      })),
    [list],
  );
  const toolbar = useMemo(() => TOOLS.map((item) => ({ ...item, buttonProps: { ...item.buttonProps, disabled: saving } })), [saving]);

  const doSave = useCallback(async () => {
    if (!ready) return;
    setSaving(true);
    setError('');
    setConflict(false);
    setNotice('');
    try {
      const next = await request<PromptVersion>(token, `/${encodeURIComponent(ready.role)}`, {
        method: 'PUT',
        body: JSON.stringify({ expected: ready.saved.sha256, text: ready.draft }),
      });
      setDoc((prev) => (prev?.phase === 'ready' && prev.role === next.role ? { ...prev, saved: next, draft: next.text } : prev));
      setNotice(`已保存，新摘要 ${shortSha(next.sha256)}`);
    } catch (err) {
      const unauthorized = err instanceof ApiError && err.status === 401;
      if (unauthorized) {
        clearStoredToken();
        setError('登录口令已失效。当前稿件仍在编辑器中，请先复制草稿内容，再用终端给出的新链接重新打开；草稿不会保存到本地。');
      } else {
        setError(describeError(err));
      }
      setConflict(!unauthorized && err instanceof ApiError && err.status === 409);
    } finally {
      setSaving(false);
    }
  }, [ready, token]);

  const requestSave = useCallback(() => {
    if (!ready || saving || confirmOpen || historyOpen) return;
    const problem = validateDraft(ready.draft);
    if (problem) {
      setError(problem);
      return;
    }
    setError('');
    setConfirmOpen(true);
  }, [ready, saving, confirmOpen, historyOpen]);

  useEffect(() => {
    const onKeyDown = (event: KeyboardEvent) => {
      if ((event.ctrlKey || event.metaKey) && !event.altKey && event.key.toLowerCase() === 's') {
        event.preventDefault();
        requestSave();
      }
    };
    window.addEventListener('keydown', onKeyDown);
    return () => window.removeEventListener('keydown', onKeyDown);
  }, [requestSave]);

  const updateDraft = (text?: string) => {
    // 保存期间冻结正文，避免请求中的内容与草稿不一致
    if (saving) return;
    setDoc((prev) => (prev?.phase === 'ready' ? { ...prev, draft: text ?? '' } : prev));
    setNotice('');
  };

  const confirmLose = (content: string, okText: string, onOk: () => void) => {
    modal.confirm({ title: '有未保存的修改', content, okText, okButtonProps: { danger: true }, cancelText: '继续编辑', onOk });
  };

  const switchRole = (role: string) => {
    if (saving || role === selectedRole) return;
    if (dirty && ready) {
      confirmLose(`“${currentTitle}”有未保存的修改，切换后将丢失。`, '放弃并切换', () => setSelectedRole(role));
      return;
    }
    setSelectedRole(role);
  };

  const goHome = () => {
    if (saving) return;
    const roles = list.phase === 'ready' ? list.data.map(item => item.role) : [];
    const role = roles.includes(DEFAULT_ROLE) ? DEFAULT_ROLE : roles[0];
    const reset = () => {
      setHistoryOpen(false);
      setKeyword('');
      setMode(narrow ? 'edit' : 'live');
      if (role) setSelectedRole(role);
    };
    if (dirty && ready && role && role !== selectedRole) {
      confirmLose(`“${currentTitle}”有未保存的修改，返回主页将丢失这些修改。`, '放弃并返回主页', reset);
    } else reset();
  };

  const reload = () => {
    if (!ready || saving) return;
    if (dirty) {
      confirmLose(`会从服务器重新加载“${currentTitle}”，当前草稿将被替换。`, '丢弃并重新读取', () => setDocSeq((n) => n + 1));
      return;
    }
    setDocSeq((n) => n + 1);
  };

  const restoreHistory = () => {
    if (!ready || !historyPick || saving) return;
    const pick = historyPick;
    const apply = () => {
      setDoc({ ...ready, draft: pick.text });
      setNotice(`已将历史版本（摘要 ${shortSha(pick.sha256)}）恢复为待保存稿，尚未保存`);
      setHistoryOpen(false);
    };
    if (dirty) {
      confirmLose(`恢复历史版本会覆盖“${currentTitle}”当前的未保存修改。`, '覆盖并恢复', apply);
      return;
    }
    apply();
  };

  return (
    <>
      <header className="topbar">
        <BrandLink className="brand" size={32} onHome={goHome}>
          <span className="brand-name">TEDA</span>
          <span className="brand-sep" aria-hidden="true">
            /
          </span>
          <span className="brand-sub">系统管理</span>
        </BrandLink>
        <div className="topbar-actions">
          <span className="local-badge">
            <DesktopOutlined /> 本机管理
          </span>
          <ThemeToggle />
        </div>
      </header>

      <div className="body">
        {!narrow && (
          <aside className="side" aria-label="系统提示词目录">
            <div className="side-head">
              <h2 className="side-title">系统提示词目录</h2>
              {list.phase === 'ready' && <span className="side-total">{list.data.length}</span>}
            </div>
            <div className="side-search">
              <label htmlFor="role-search">搜索</label>
              <Input
                id="role-search"
                allowClear
                placeholder="标题、角色或分组"
                value={keyword}
                onChange={(event) => setKeyword(event.target.value)}
              />
            </div>
            <nav className="side-list" aria-label="角色列表" aria-busy={list.phase === 'loading'}>
              {list.phase === 'loading' && (
                <>
                  <Skeleton active title={false} paragraph={{ rows: 10 }} />
                  <span className="sr-only" role="status">
                    正在加载目录
                  </span>
                </>
              )}
              {list.phase === 'error' && (
                <p className="side-note" role="alert">
                  目录加载失败，请在右侧重试。
                </p>
              )}
              {list.phase === 'ready' && groups.length === 0 && (
                <p className="side-note">{keyword.trim() ? '没有匹配的目录' : '目录为空'}</p>
              )}
              {list.phase === 'ready' &&
                groups.map((group) => (
                  <div className="group" key={group.name}>
                    <div className="group-head">
                      <FolderOutlined />
                      <span className="group-name">{group.name}</span>
                      <span className="group-count">{group.items.length}</span>
                    </div>
                    {group.items.map((item) => (
                      <button
                        key={item.role}
                        type="button"
                        className="role"
                        aria-current={item.role === selectedRole ? 'true' : undefined}
                        disabled={saving}
                        onClick={() => switchRole(item.role)}
                      >
                        <FileTextOutlined />
                        <span className="role-text">
                          <span className="role-title">{item.title}</span>
                          <span className="role-id">{item.role}</span>
                        </span>
                      </button>
                    ))}
                  </div>
                ))}
            </nav>
          </aside>
        )}

        <main className="main">
          <div className="main-head">
            <div className="role-meta">
              {narrow ? (
                <div className="role-picker">
                  <label htmlFor="role-select">目录</label>
                  <Select<string>
                    id="role-select"
                    showSearch
                    placeholder="选择提示词"
                    value={selectedRole ?? undefined}
                    onChange={(value) => switchRole(value)}
                    options={selectOptions}
                    optionFilterProp="search"
                    notFoundContent="没有匹配的目录"
                    loading={list.phase === 'loading'}
                    disabled={list.phase !== 'ready' || saving}
                  />
                </div>
              ) : (
                <>
                  <h1 className="head-title">{currentTitle || '系统提示词'}</h1>
                  {selectedRole && <code className="head-role-id">{selectedRole}</code>}
                </>
              )}
              {status && <span className={`status ${status.on ? 'is-on' : 'is-off'}`}>{status.label}</span>}
              {ready && (
                <span className="head-sha" title={`SHA-256：${ready.saved.sha256}`}>
                  摘要 <code>{shortSha(ready.saved.sha256)}</code>
                </span>
              )}
            </div>
            <div className="role-actions">
              <Button icon={<ReloadOutlined />} onClick={reload} disabled={!ready || saving}>
                重新读取
              </Button>
              <Button icon={<HistoryOutlined />} onClick={() => setHistoryOpen(true)} disabled={!ready || saving}>
                历史版本
              </Button>
              <PromptEvaluation
                token={token}
                draft={ready && dirty ? { role: ready.role, baseline: ready.saved.sha256, text: ready.draft } : null}
                disabled={saving}
                request={request}
              />
              <Button type="primary" icon={<SaveOutlined />} onClick={requestSave} disabled={!ready || saving}>
                保存修改
              </Button>
            </div>
          </div>

          {error && (
            <Alert
              className="main-alert"
              type="error"
              showIcon
              closable
              message={error}
              action={
                conflict ? (
                  <Button size="small" onClick={reload}>
                    重新读取最新版本
                  </Button>
                ) : undefined
              }
              onClose={() => {
                setError('');
                setConflict(false);
              }}
            />
          )}
          {list.phase === 'error' && (
            <Alert
              className="main-alert"
              type="error"
              showIcon
              message={`目录加载失败：${list.message}`}
              action={
                <Button size="small" onClick={() => setListSeq((n) => n + 1)}>
                  重试
                </Button>
              }
            />
          )}

          <div className="work">
            <section className="canvas" aria-label="正文编辑区" aria-busy={saving}>
              <div className="canvas-head">
                <span className="canvas-label" id="prompt-text-label">
                  正文（Markdown）
                </span>
                <div className="canvas-mode">
                  <span id="mode-label">视图</span>
                  <Segmented<Mode>
                    aria-labelledby="mode-label"
                    value={effectiveMode}
                    onChange={setMode}
                    options={narrow ? NARROW_MODE_OPTIONS : MODE_OPTIONS}
                  />
                </div>
              </div>
              <div className="editor-host">
                {ready ? (
                  <MDEditor
                    className="md-editor"
                    value={ready.draft}
                    onChange={updateDraft}
                    preview={effectiveMode}
                    commands={toolbar}
                    extraCommands={[]}
                    visibleDragbar={false}
                    height="100%"
                    minHeight={320}
                    previewOptions={SANITIZE}
                    textareaProps={{ readOnly: saving, spellCheck: false, 'aria-labelledby': 'prompt-text-label' }}
                  />
                ) : (
                  <div className="canvas-state">
                    {list.phase === 'loading' && <StateLine text="正在加载目录…" />}
                    {list.phase === 'ready' && list.data.length === 0 && <p>目录为空：服务端没有返回任何提示词。</p>}
                    {current?.phase === 'loading' && <StateLine text="正在加载正文…" />}
                    {current?.phase === 'error' && (
                      <>
                        <p role="alert">正文加载失败：{current.message}</p>
                        <Button onClick={() => setDocSeq((n) => n + 1)}>重试</Button>
                      </>
                    )}
                  </div>
                )}
                {saving && (
                  <div className="saving-mask" role="status">
                    <Spin /> 正在保存…
                  </div>
                )}
              </div>
              <footer className="canvas-foot">
                <span className="foot-count">{ready ? `${countChars(ready.draft).toLocaleString('zh-CN')} 字` : '— 字'}</span>
                <span className={`foot-state ${saving ? 'is-saving' : dirty ? 'is-dirty' : 'is-clean'}`}>
                  {saving ? '正在保存…' : ready ? (dirty ? '有未保存的修改' : '已与服务器一致') : '尚未加载'}
                </span>
                <span className="foot-notice" role="status">
                  {notice}
                </span>
                <span className="foot-kbd">
                  <kbd>Ctrl</kbd> / <kbd>⌘</kbd> + <kbd>S</kbd> 保存
                </span>
              </footer>
            </section>

            <Notes text={ready?.draft ?? null} status={meta?.status} />
          </div>
        </main>
      </div>

      <Modal
        open={confirmOpen}
        centered
        title="确认保存"
        okText="确认保存"
        cancelText="继续编辑"
        width={920}
        maskClosable={false}
        onOk={() => {
          setConfirmOpen(false);
          void doSave();
        }}
        onCancel={() => setConfirmOpen(false)}
      >
        <p className="compare-note">只更新目录中这一个角色的提示词模板；接入的角色是否读取这份模板，还取决于后台配置。</p>
        {ready && (
          <div className="compare-grid">
            <section aria-label="当前已保存的内容">
              <h3>
                当前已保存 <code>{shortSha(ready.saved.sha256)}</code>
              </h3>
              <pre>{ready.saved.text}</pre>
            </section>
            <section aria-label="待保存的内容">
              <h3>待保存（草稿）</h3>
              <pre>{ready.draft}</pre>
            </section>
          </div>
        )}
      </Modal>

      <Drawer className="history-drawer" open={historyOpen} width="min(560px, 100vw)" title="历史版本" onClose={() => setHistoryOpen(false)}>
        <p className="history-sub">
          角色 <code>{historyRole}</code> · 由新到旧排列
        </p>
        {history.phase === 'loading' && <StateLine text="正在加载历史版本…" />}
        {history.phase === 'error' && (
          <Alert
            type="error"
            showIcon
            message={history.message}
            action={
              <Button size="small" onClick={() => setHistorySeq((n) => n + 1)}>
                重试
              </Button>
            }
          />
        )}
        {history.phase === 'ready' && history.data.length === 0 && <p className="history-empty">暂无历史版本。</p>}
        {history.phase === 'ready' && history.data.length > 0 && (
          <>
            <ul className="history-list" aria-label="历史版本列表">
              {history.data.map((version, index) => (
                <li key={`${version.sha256}-${index}`}>
                  <button
                    type="button"
                    className="history-item"
                    aria-pressed={historyPick?.sha256 === version.sha256}
                    onClick={() => setHistoryPick(version)}
                  >
                    <span className="history-idx">{index + 1}</span>
                    <code>{shortSha(version.sha256)}</code>
                    {ready && version.sha256 === ready.saved.sha256 && <span className="tag-current">当前版本</span>}
                    <span className="history-size">{countChars(version.text).toLocaleString('zh-CN')} 字</span>
                  </button>
                </li>
              ))}
            </ul>
            <div className="history-preview">
              {historyPick ? (
                <>
                  <div className="history-preview-head">
                    预览 · 摘要 <code>{shortSha(historyPick.sha256)}</code>
                  </div>
                  <div className="history-preview-body">
                    <MDEditor.Markdown {...SANITIZE} source={historyPick.text} />
                  </div>
                  <div className="history-actions">
                    <Button type="primary" icon={<RollbackOutlined />} onClick={restoreHistory}>
                      恢复为待保存稿
                    </Button>
                    <span className="history-hint">恢复后只是草稿，仍需点击“保存修改”才会生效。</span>
                  </div>
                </>
              ) : (
                <p className="history-hint history-placeholder">选择上方版本以预览。</p>
              )}
            </div>
          </>
        )}
      </Drawer>
    </>
  );
}

function AdminApp() {
  const appearance = useTheme();
  const palette = useThemePalette();
  const theme = useMemo(() => adminTheme(appearance), [appearance, palette]);
  const [token, setToken] = useState(bootToken);
  const [authError, setAuthError] = useState('');

  const handleUnauthorized = useCallback((message: string) => {
    clearStoredToken();
    setAuthError(message);
    setToken('');
  }, []);

  const handleToken = useCallback((value: string) => {
    storeToken(value);
    setAuthError('');
    setToken(value);
  }, []);

  return (
    <ConfigProvider locale={zhCN} theme={theme}>
      <App className="app-shell">
        {token ? <Workspace token={token} onUnauthorized={handleUnauthorized} /> : <TokenGate authError={authError} onSubmit={handleToken} />}
      </App>
    </ConfigProvider>
  );
}

initializeTheme();

createRoot(document.getElementById('root')!).render(
  <StrictMode>
    <AdminApp />
  </StrictMode>,
);
