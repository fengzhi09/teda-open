import { BrandHome, BrandMark } from './components/BrandMark';
import { type ReactNode, useCallback, useEffect, useMemo, useState } from 'react';
import { isAuthExpiredError, normalizeProblemCode, TedaWebClient, WebAPIError } from './api/client';
import type { WebSessionOut } from './api/types';
import { WorkbenchView } from './components/WorkbenchView';
import type { T55PendingBridge } from './components/InspectorPanel';
import { L3WorkbenchShell } from './workbench/L3WorkbenchShell';
import { L4ControlView } from './workbench/L4ControlView';
import { readWorkbenchUrlStateFromLocation, serializeWorkbenchUrlState } from './workbench/urlState';

export interface AppProps {
  client?: TedaWebClient;
  pendingBridge?: T55PendingBridge;
  livePollIntervalMs?: number;
  capabilityIntentTimeoutMs?: number;
}

export function App({
  client: injectedClient,
  pendingBridge,
  livePollIntervalMs,
  capabilityIntentTimeoutMs,
}: AppProps) {
  const [session, setSession] = useState<WebSessionOut | null>(null);
  // 会话不可用时的停止页：旧页面停止提交，仅保留重新加载
  const [stopPage, setStopPage] = useState<{ title: string; detail: string } | null>(null);
  const [useLegacyUI, setUseLegacyUI] = useState<boolean>(() => {
    if (typeof window === 'undefined') return false;
    const hash = window.location.hash;
    return hash === '#agents' || hash === '#legacy';
  });
  const [wbView, setWbView] = useState<'L4' | 'L3'>(() => {
    if (typeof window === 'undefined') return 'L3';
    const hash = window.location.hash;
    if (hash.startsWith('#wb?')) {
      const parsed = readWorkbenchUrlStateFromLocation();
      return parsed.level === 'L4' ? 'L4' : 'L3';
    }
    return 'L3';
  });
  const [homeVisit, setHomeVisit] = useState(0);
  const [routeInput, setRouteInput] = useState('');
  const [l3EntryTarget, setL3EntryTarget] = useState<{ projectId?: string; goalId?: string; taskId?: string; seq: number }>({ seq: 0 });

  const showStopPage = useCallback((title: string, detail: string) => {
    setRouteInput('');
    setSession(null);
    setStopPage({ title, detail });
  }, []);

  const handleSessionExpired = useCallback((reason?: string, err?: WebAPIError) => {
    const isBackendChanged =
      err !== undefined && normalizeProblemCode(err.code) === 'backendchanged';
    showStopPage(isBackendChanged ? '后台实例已更换' : '会话已失效', reason ?? '');
  }, [showStopPage]);

  const client = useMemo(
    () => injectedClient ?? new TedaWebClient(),
    [injectedClient],
  );

  useEffect(() => {
    return client.subscribeSessionExpired((reason, err) => {
      handleSessionExpired(reason, err);
    });
  }, [client, handleSessionExpired]);

  useEffect(() => {
    const controller = new AbortController();

    client
      .restoreSession(controller.signal)
      .then((out) => {
        if (controller.signal.aborted) return;
        setSession(out);
      })
      .catch((err: unknown) => {
        if (controller.signal.aborted) return;
        const isBackendChanged =
          err instanceof WebAPIError && normalizeProblemCode(err.code) === 'backendchanged';
        const isExpired = isAuthExpiredError(err);
        const title = isBackendChanged
          ? '后台实例已更换'
          : isExpired
            ? '会话已失效'
            : '连接失败';
        showStopPage(title, err instanceof Error ? err.message : '');
      });

    return () => {
      controller.abort();
    };
  }, [client, showStopPage]);

  const handleLogout = useCallback(async () => {
    try {
      await client.logout();
    } catch (err: unknown) {
      if (isAuthExpiredError(err)) {
        handleSessionExpired(err instanceof Error ? err.message : undefined);
        return;
      }
      throw err;
    }
    showStopPage('已注销', '');
  }, [client, handleSessionExpired, showStopPage]);

  const handleSessionTransition = useCallback((nextSession: WebSessionOut) => {
    setSession(nextSession);
  }, []);

  if (!session) {
    // 会话检查期间不显示中转页，恢复成功后直接进入看板
    if (!stopPage) return null;
    return (
      <main className="gate-shell">
        <section className="gate-card" aria-labelledby="gate-heading">
          <BrandMark />
          <h1 id="gate-heading" className="gate-title">{stopPage.title}</h1>
          {stopPage.detail ? <p className="gate-desc">{stopPage.detail}</p> : null}
          <button
            type="button"
            className="btn btn-primary gate-submit"
            onClick={() => window.location.reload()}
          >
            重新加载
          </button>
        </section>
      </main>
    );
  }

  // 独立工作台以当前工程的 L3 会议流为主页，沿用当前会话。
  const goHome = () => {
    if (useLegacyUI || wbView === 'L4') {
      window.history.replaceState(null, '', window.location.pathname);
      setL3EntryTarget({ seq: 0 });
      setUseLegacyUI(false);
      setWbView('L3');
    }
    setHomeVisit(v => v + 1);
  };
  const withHome = (page: ReactNode) => (
    <BrandHome.Provider value={{ href: window.location.pathname, visit: homeVisit, go: goHome }}>
      {page}
    </BrandHome.Provider>
  );

  if (!useLegacyUI && !injectedClient) {
    if (wbView === 'L4') {
      return withHome(
        <L4ControlView
          routeInput={routeInput}
          setRouteInput={setRouteInput}
          client={client}
          session={session}
          onOpenL3Goal={(target) => {
            setL3EntryTarget({ ...target, seq: Date.now() });
            const nextHash = serializeWorkbenchUrlState({
              level: target.taskId ? 'L2' : 'L3',
              proj: target.projectId || '',
              goal: target.goalId || '',
              tab: 'chat',
              topic: '',
              bot: '',
              task: target.taskId || '',
              run: '',
              anchor: 0,
              file: '',
              c1Tab: 'tasks',
              rail: '',
            });
            window.history.replaceState(null, '', `${window.location.pathname}${nextHash}`);
            setWbView('L3');
          }}
          onSwitchLegacyWorkbench={() => {
            window.history.replaceState(null, '', `${window.location.pathname}#agents`);
            setUseLegacyUI(true);
          }}
        />
      );
    }
    return withHome(
      <L3WorkbenchShell
        key={`l3-${l3EntryTarget.seq}`}
        client={client}
        session={session}
        initialGoalId={l3EntryTarget.goalId}
        initialTaskId={l3EntryTarget.taskId}
        onOpenL4Board={() => {
          const nextHash = serializeWorkbenchUrlState({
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
          });
          window.history.replaceState(null, '', `${window.location.pathname}${nextHash}`);
          setWbView('L4');
        }}
        onSwitchLegacyWorkbench={() => {
          window.history.replaceState(null, '', `${window.location.pathname}#legacy`);
          setUseLegacyUI(true);
        }}
      />
    );
  }

  return withHome(
    <WorkbenchView
      client={client}
      session={session}
      onLogout={handleLogout}
      onSessionTransition={handleSessionTransition}
      pendingBridge={pendingBridge}
      livePollIntervalMs={livePollIntervalMs}
      capabilityIntentTimeoutMs={capabilityIntentTimeoutMs}
      onReturnL3Workbench={!injectedClient ? () => setUseLegacyUI(false) : undefined}
    />
  );
}
