import { BrandLink } from '../components/BrandMark';
import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { nextCommandId, TedaWebClient } from '../api/client';
import type {
  CapabilitiesOut,
  GoalsRouteOut,
  L4BotSummaryOut,
  L4LaneGoalCard,
  L4OverviewOut,
  RetryWorkspaceOptionsOut,
  WebSessionOut,
} from '../api/types';
import { ThemeToggle } from '../theme/ThemeToggle';
import { FeedbackMetricsPanel } from './FeedbackMetricsPanel';
import './L4ControlView.css';

export interface L4ControlViewProps {
  routeInput: string;
  setRouteInput: (text: string) => void;
  client: TedaWebClient;
  session: WebSessionOut;
  onOpenL3Goal: (target: { projectId?: string; goalId?: string; taskId?: string }) => void;
  onSwitchLegacyWorkbench: () => void;
}

interface RouteDecisionState {
  commandId: string;
  inputText: string;
  action: 'new' | 'existing' | 'ask_user' | 'fallback';
  goalId?: string;
  goalRevision?: number;
  questionId?: string;
  prompt?: string;
  options?: { id: string; label: string; description?: string }[];
  reason: string;
  creationError?: string;
}

const LANE_META: Record<string, { icon: string; fallbackTitle: string; emptyHint: string }> = {
  pending_decision: { icon: '🟠', fallbackTitle: '待你拍板', emptyHint: '暂无待审批或待补答目标' },
  running: { icon: '🔵', fallbackTitle: 'Bot 运行中', emptyHint: '当前无在途隔离执行任务' },
  playable_review: { icon: '🟢', fallbackTitle: '可试玩终审', emptyHint: '暂无待终审验收交付' },
  backlog: { icon: '⚪', fallbackTitle: '规划挂起', emptyHint: '暂无挂起或待排期目标' },
};

function makeRouteWindowId(): string {
  const rand = Math.random().toString(36).slice(2, 10);
  return `l4win_${Date.now().toString(36)}_${rand}`;
}

function botIndicator(state: string) {
  if (state === 'failed' || state === 'verification_failed') return 'warn';
  if (['running', 'starting', 'responding', 'freezing', 'reconciling'].includes(state)) return 'running';
  return '';
}

export function L4ControlView({
  routeInput,
  setRouteInput,
  client,
  session,
  onOpenL3Goal,
  onSwitchLegacyWorkbench,
}: L4ControlViewProps) {
  const routeWindowIdRef = useRef<string>(makeRouteWindowId());
  const [caps, setCaps] = useState<CapabilitiesOut | null>(null);
  const [overview, setOverview] = useState<L4OverviewOut | null>(null);
  const [taskOpts, setTaskOpts] = useState<RetryWorkspaceOptionsOut | null>(null);
  const [loading, setLoading] = useState(true);
  const [loadError, setLoadError] = useState('');
  const overviewRequest = useRef<AbortController | null>(null);
  const [selectedProjectId, setSelectedProjectId] = useState<string>('');
  const [showMetricsPanel, setShowMetricsPanel] = useState<boolean>(false);

  // L4 全域自然语言路由状态
  const [routing, setRouting] = useState(false);
  const [routeDecision, setRouteDecision] = useState<RouteDecisionState | null>(null);
  const [applyingDecision, setApplyingDecision] = useState(false);

  const workspaceId = caps?.workspace?.workspace_id ?? '';
  const workspaceLabel = caps?.workspace?.label ?? caps?.workspace_label ?? '当前工作区';

  const loadOverview = useCallback(async () => {
    overviewRequest.current?.abort();
    const request = new AbortController();
    overviewRequest.current = request;
    const { signal } = request;
    try {
      const [cRes, ovRes, optRes] = await Promise.allSettled([
        client.getCapabilities(signal),
        client.getL4Overview({
          expected_backend_instance_id: session.instance_id,
          window_hours: 4,
        }, signal),
        client.getRetryWorkspace('', signal),
      ]);
      if (signal.aborted) return;
      if (cRes.status === 'fulfilled') setCaps(cRes.value);
      if (optRes.status === 'fulfilled') setTaskOpts(optRes.value);
      if (ovRes.status === 'fulfilled') {
        setLoadError('');
        setOverview(ovRes.value);
      } else {
        setLoadError(ovRes.reason instanceof TypeError ? '总控看板未更新，请检查本机后台连接。'
          : (ovRes.reason instanceof Error && ovRes.reason.message) || '无法读取 L4 总控视图');
      }
    } finally {
      if (overviewRequest.current === request) overviewRequest.current = null;
      if (!signal.aborted) setLoading(false);
    }
  }, [client, session.instance_id]);

  useEffect(() => {
    void loadOverview();
    const timer = window.setInterval(() => {
      if (!overviewRequest.current) void loadOverview();
    }, 8000);
    return () => {
      overviewRequest.current?.abort();
      window.clearInterval(timer);
    };
  }, [loadOverview]);

  // 汇总左轨项目清单（来自 L4 泳道上报 + 已登记工作空间，不编造假项目）
  const projects = useMemo(() => {
    const map = new Map<string, { id: string; label: string; icon: string; badge: number }>();
    if (workspaceId || workspaceLabel) {
      const id = workspaceId || 'workspace';
      map.set(id, { id, label: workspaceLabel, icon: '🚀', badge: 0 });
    }
    for (const ws of taskOpts?.workspaces ?? []) {
      const key = ws.ref || ws.label;
      if (!key) continue;
      if (!Array.from(map.values()).some(p => p.label === ws.label || p.id === key)) {
        map.set(key, { id: key, label: ws.label || ws.ref, icon: '📦', badge: 0 });
      }
    }
    for (const lane of overview?.lanes ?? []) {
      for (const card of lane.cards ?? []) {
        const key = card.project_id || workspaceId || 'workspace';
        const prev = map.get(key) ?? {
          id: key,
          label: card.project_label || workspaceLabel,
          icon: card.project_icon || '📦',
          badge: 0,
        };
        if (lane.lane === 'pending_decision' || lane.lane === 'running' || lane.lane === 'playable_review') {
          prev.badge += 1;
        }
        map.set(key, prev);
      }
    }
    return Array.from(map.values());
  }, [overview, taskOpts, workspaceId, workspaceLabel]);

  const filteredLanes = useMemo(() => {
    const lanes = overview?.lanes ?? [
      { lane: 'pending_decision', title: '待你拍板', cards: [] },
      { lane: 'running', title: 'Bot 运行中', cards: [] },
      { lane: 'playable_review', title: '可试玩终审', cards: [] },
      { lane: 'backlog', title: '规划挂起', cards: [] },
    ];
    if (!selectedProjectId) return lanes;
    return lanes.map(l => ({
      ...l,
      cards: (l.cards ?? []).filter(c => c.project_id === selectedProjectId || c.project_label === selectedProjectId),
    }));
  }, [overview, selectedProjectId]);

  const allExistingCards = useMemo(() => {
    const out: L4LaneGoalCard[] = [];
    for (const lane of overview?.lanes ?? []) {
      for (const c of lane.cards ?? []) out.push(c);
    }
    return out;
  }, [overview]);

  const applyRouteResponse = (cmdId: string, text: string, out: GoalsRouteOut) => {
    if (out.action === 'ask_user') {
      setRouteDecision({
        commandId: cmdId,
        inputText: text,
        action: 'ask_user',
        questionId: out.question_id,
        prompt: out.prompt || '检测到多个可能归属，请明确目标或项目归属（绝不静默混写）。',
        options: out.options ?? [],
        reason: 'L4 路由判定存在归属歧义，先向你澄清再落盘。',
      });
      return;
    }
    if (out.action === 'existing' && out.goal_id) {
      setRouteDecision({
        commandId: cmdId,
        inputText: text,
        action: 'existing',
        goalId: out.goal_id,
        goalRevision: out.goal_revision,
        reason: `L4 匹配到已有目标（${out.goal_id}），可直接进入该目标会议流继续推进。`,
      });
      return;
    }
    setRouteDecision({
      commandId: cmdId,
      inputText: text,
      action: 'new',
      goalId: out.goal_id,
      goalRevision: out.goal_revision,
      reason: out.goal_id
        ? `L4 已创建独立新目标（${out.goal_id}，与现有目标严格隔离），可立即进入 L3 会话看板推进。`
        : 'L4 判定为独立新目标/新议题（不会覆盖或混入已有项目目标），确认后自动建立并进入 L3。',
    });
    if (out.goal_id) {
      void loadOverview();
    }
  };

  const handleRouteSubmit = async () => {
    const text = routeInput.trim();
    if (!text || routing) return;
    setRouting(true);
    setRouteDecision(null);
    const cmdId = nextCommandId('l4route');
    let activeWsId = workspaceId;
    let activeAgentRef = caps?.chat?.agents?.find(a => a.available)?.ref || 'l3-model';
    if (!activeWsId) {
      try {
        const freshCaps = await client.getCapabilities();
        setCaps(freshCaps);
        activeWsId = freshCaps.workspace?.workspace_id || '';
        activeAgentRef = freshCaps.chat?.agents?.find(a => a.available)?.ref || activeAgentRef;
      } catch {
        // 保持兜底
      }
    }
    try {
      const out = await client.routeGoal({
        expected_backend_instance_id: session.instance_id,
        expected_workspace_id: activeWsId || 'workspace',
        command_id: cmdId,
        text,
        agent_ref: activeAgentRef,
        route_window_id: routeWindowIdRef.current,
      });
      applyRouteResponse(cmdId, text, out);
    } catch (err) {
      // 后端路由模型未配置或受限时，透明展示原因并交由用户显式选择新建或归入，绝不误写到已有目标
      const msg = err instanceof Error ? err.message : 'L4 自动路由暂不可用';
      setRouteDecision({
        commandId: cmdId,
        inputText: text,
        action: 'fallback',
        reason: `${msg}。为防止串写，请直接确认新建独立目标或选择已有目标：`,
      });
    } finally {
      setRouting(false);
    }
  };

  const handleAnswerRouteOption = async (optionId: string) => {
    if (!routeDecision || routing) return;
    setRouting(true);
    const agentRef = caps?.chat?.agents?.find(a => a.available)?.ref || 'l3-model';
    try {
      const out = await client.routeGoal({
        expected_backend_instance_id: session.instance_id,
        expected_workspace_id: workspaceId || 'workspace',
        command_id: routeDecision.commandId,
        text: routeDecision.inputText,
        agent_ref: agentRef,
        route_window_id: routeWindowIdRef.current,
        question_id: routeDecision.questionId,
        option_id: optionId,
      });
      applyRouteResponse(routeDecision.commandId, routeDecision.inputText, out);
    } catch (err) {
      setRouteDecision({
        ...routeDecision,
        action: 'fallback',
        reason: err instanceof Error ? err.message : '提交澄清答复失败，请直接确认新建独立目标。',
      });
    } finally {
      setRouting(false);
    }
  };

  const handleCreateGoalFromRoute = async () => {
    if (!routeDecision || applyingDecision) return;
    if (routeDecision.goalId) {
      const gid = routeDecision.goalId;
      setRouteInput('');
      setRouteDecision(null);
      onOpenL3Goal({ projectId: workspaceId, goalId: gid });
      return;
    }
    setApplyingDecision(true);
    try {
      const title = routeDecision.inputText.length > 42
        ? `${routeDecision.inputText.slice(0, 42)}…`
        : routeDecision.inputText;
      const b1 = await client.applyBoard({
        action: 'create_topic',
        command_id: nextCommandId('l4topic'),
        title: title,
        summary: '由 L4 全域自然语言路由创建的独立议题',
      });
      const createdTopic = b1.topics?.[b1.topics.length - 1] ?? b1.topics?.[0];
      let newGoalId = '';
      if (createdTopic?.id) {
        const b2 = await client.applyBoard({
          action: 'create_goal',
          command_id: nextCommandId('l4goal'),
          topic_id: createdTopic.id,
          title,
          objective: routeDecision.inputText,
        });
        const createdGoal = (b2.goals ?? []).find(g => g.topic_id === createdTopic.id) ?? b2.goals?.[b2.goals.length - 1];
        newGoalId = createdGoal?.id ?? '';
      }
      setRouteInput('');
      setRouteDecision(null);
      await loadOverview();
      if (newGoalId) {
        onOpenL3Goal({ projectId: workspaceId, goalId: newGoalId });
      }
    } catch (err) {
      const creationError = err instanceof Error ? err.message : '创建独立目标失败';
      setRouteDecision(current => current?.commandId === routeDecision.commandId ? { ...current, creationError } : current);
    } finally {
      setApplyingDecision(false);
    }
  };

  const handleClickBot = (bot: L4BotSummaryOut) => {
    if (bot.task_id) {
      onOpenL3Goal({ projectId: bot.project_id || workspaceId, goalId: bot.goal_id, taskId: bot.task_id });
      return;
    }
    onOpenL3Goal({ projectId: bot.project_id || workspaceId, goalId: bot.goal_id });
  };

  const usage = overview?.usage_summary;
  const activeBots = !loadError && Array.isArray(overview?.active_bots) ? overview.active_bots : null;
  const botStatus = loading ? '正在加载智能体状态…'
    : !activeBots ? '未能读取智能体状态，请刷新重试。' : '暂无活跃的智能体。';

  return (
    <div className="l4wb-root">
      {/* 区 1：最左 56px 图标轨（顶 🌐 L4 + 各项目快捷切换 + 旧版回退） */}
      <aside className="l4wb-rail" aria-label="L4 全局与项目图标轨">
        <div className="l4wb-rail-group">
          <BrandLink />
          <button
            type="button"
            className="l4wb-icon-btn active"
            title="🌐 L4 跨域总控（当前）"
            onClick={() => setSelectedProjectId('')}
          >
            🌐
          </button>
          <div className="l4wb-rail-sep" />
          {projects.map(p => (
            <button
              key={p.id}
              type="button"
              className={`l4wb-icon-btn${selectedProjectId === p.id ? ' active' : ''}`}
              title={`进入工程：${p.label}`}
              onClick={() => onOpenL3Goal({ projectId: p.id })}
            >
              {p.icon}
              {p.badge > 0 && <span className="l4wb-dot-badge">{p.badge}</span>}
            </button>
          ))}
        </div>

        <div className="l4wb-rail-group">
          <button
            type="button"
            className="l4wb-icon-btn"
            style={{ fontSize: 11 }}
            title="切换到旧版看板"
            onClick={onSwitchLegacyWorkbench}
          >
            旧版
          </button>
          <span
            style={{
              width: 30,
              height: 30,
              borderRadius: '50%',
              background: 'var(--bg-elevated, #21262d)',
              border: '1px solid var(--border-subtle, #30363d)',
              display: 'inline-flex',
              alignItems: 'center',
              justifyContent: 'center',
              fontSize: 11,
              fontWeight: 700,
            }}
            title="个人空间 · 单管理员"
          >
            A
          </span>
        </div>
      </aside>

      {/* 右主区：L4 顶栏 + 全局活跃 Bot 条 + 4 列跨项目状态泳道 + 底部全域路由框 */}
      <div className="l4wb-main">
        <header className="l4wb-topbar">
          <div className="l4wb-title-row">
            <strong style={{ fontSize: 13.5 }}>🌐 L4 跨域总控</strong>
            <span style={{ fontSize: 11.5, color: 'var(--ink-muted, #7d8590)' }}>
              跨项目 4 列状态泳道 · 仅汇总 L3 上报状态
            </span>
            {projects.length > 0 && (
              <div style={{ display: 'flex', alignItems: 'center', gap: 5, marginLeft: 4 }}>
                <button
                  type="button"
                  className={`l4wb-btn${selectedProjectId === '' ? ' primary' : ''}`}
                  style={{ padding: '2px 8px', fontSize: 11 }}
                  onClick={() => setSelectedProjectId('')}
                >
                  全部项目 ({projects.length})
                </button>
                {projects.map(p => (
                  <button
                    key={`flt-${p.id}`}
                    type="button"
                    className={`l4wb-btn${selectedProjectId === p.id ? ' primary' : ''}`}
                    style={{ padding: '2px 8px', fontSize: 11 }}
                    onClick={() => setSelectedProjectId(prev => (prev === p.id ? '' : p.id))}
                  >
                    {p.icon} {p.label}
                  </button>
                ))}
              </div>
            )}
          </div>

          <div className="l4wb-actions-row">
            <button
              type="button"
              className={`l4wb-btn${showMetricsPanel ? ' primary' : ''}`}
              onClick={() => setShowMetricsPanel(v => !v)}
              title="查看 L5 治理指标：决策困惑度（↓）与逐层自解决率（↑）"
            >
              📊 困惑度 / 自解决率
              {overview?.feedback_metrics?.confusion_mean != null
                ? ` · ${Math.round(overview.feedback_metrics.confusion_mean)}分`
                : ''}
            </button>
            <span className="l4wb-pill info" title="4 小时进度会脱敏用量汇总">
              📊 {usage?.window_label || '近 4 小时'} · {(usage?.total_tokens ?? 0).toLocaleString()} tokens · {usage?.tool_calls ?? 0} calls
            </span>
            <button type="button" className="l4wb-btn" onClick={() => void loadOverview()}>
              ↻ 刷新
            </button>
            <button
              type="button"
              className="l4wb-btn primary"
              onClick={() => onOpenL3Goal({ projectId: selectedProjectId || workspaceId })}
            >
              进入 L3 工作台 →
            </button>
            <ThemeToggle />
          </div>
        </header>

        {/* 顶部「🤖 全局活跃 Bot 状态条」 */}
        <section className="l4wb-bot-strip" aria-label="全局活跃 Bot 状态条">
          <span style={{ fontSize: 11.5, fontWeight: 700, color: 'var(--ink-secondary, #9fb0c3)', flexShrink: 0 }}>
            🤖 智能体状态{activeBots?.length ? ` (${activeBots.length})` : ''}
          </span>
          {!activeBots?.length ? (
            <span role="status" style={{ fontSize: 12, color: 'var(--ink-secondary, #9fb0c3)' }}>{botStatus}</span>
          ) : (
            activeBots.map((bot, idx) => {
              return (
                <button
                  key={`${bot.agent_ref}-${bot.task_id || idx}`}
                  type="button"
                  className="l4wb-bot-chip"
                  onClick={() => handleClickBot(bot)}
                  title={`${bot.name}（${bot.layer}）· ${bot.status_label}`}
                >
                  <span className={`l4wb-bot-dot ${botIndicator(bot.state)}`} />
                  <strong>{bot.name}</strong>
                  <span style={{ fontSize: 10.5, color: 'var(--ink-secondary, #9fb0c3)' }}>
                    [{bot.layer}] {bot.status_label}
                  </span>
                </button>
              );
            })
          )}
        </section>

        {loadError && (
          <div style={{ padding: '6px 14px', fontSize: 11.5, color: '#f0883e', background: 'rgba(240,136,62,0.1)' }}>
            提示：{loadError}
          </div>
        )}

        {/* 主区：跨项目 4 列状态泳道 */}
        <main className="l4wb-lanes" aria-label="跨项目 4 列状态泳道">
          {filteredLanes.map(lane => {
            const meta = LANE_META[lane.lane] ?? { icon: '•', fallbackTitle: lane.title, emptyHint: '暂无目标' };
            const cards = lane.cards ?? [];
            return (
              <section key={lane.lane} className="l4wb-lane" aria-label={lane.title || meta.fallbackTitle}>
                <div className={`l4wb-lane-head ${lane.lane}`}>
                  <span>{meta.icon} {lane.title || meta.fallbackTitle}</span>
                  <span className="l4wb-pill" style={{ padding: '1px 7px', fontSize: 10.5 }}>{cards.length}</span>
                </div>
                <div className="l4wb-lane-body">
                  {loading && cards.length === 0 ? (
                    <div className="l4wb-empty">加载中…</div>
                  ) : cards.length === 0 ? (
                    <div className="l4wb-empty">{meta.emptyHint}</div>
                  ) : (
                    cards.map((card, idx) => (
                      <article key={`${card.goal_id || card.active_task_id || idx}`} className="l4wb-card">
                        <div className="l4wb-card-top">
                          <span>{card.project_icon || '📦'} {card.project_label}</span>
                          {card.pending_badge && (
                            <span className={`l4wb-pill ${lane.lane === 'playable_review' ? 'ok' : 'warn'}`} style={{ padding: '0 6px', fontSize: 10 }}>
                              {card.pending_badge}
                            </span>
                          )}
                        </div>
                        <div className="l4wb-card-title">{card.goal_title}</div>
                        <div className="l4wb-progress-track" aria-label={`进度 ${card.progress_pct}%`}>
                          <div
                            className={`l4wb-progress-fill${card.progress_pct >= 95 ? ' done' : ''}`}
                            style={{ width: `${Math.max(4, Math.min(100, card.progress_pct || 0))}%` }}
                          />
                        </div>
                        <div className="l4wb-card-meta">
                          <span>{card.stage_label}</span>
                          <span>
                            {card.acceptance_all ? `验收 ${card.acceptance_done ?? 0}/${card.acceptance_all}` : `${card.progress_pct}%`}
                          </span>
                        </div>
                        <div className="l4wb-card-meta">
                          <span>🤖 {card.lead_bot_name || '常驻顾问'}</span>
                          {card.goal_revision > 0 && <span>r{card.goal_revision}</span>}
                        </div>
                        <div className="l4wb-card-actions">
                          <button
                            type="button"
                            className="l4wb-btn primary"
                            style={{ padding: '3px 8px', fontSize: 11 }}
                            onClick={() => onOpenL3Goal({ projectId: card.project_id, goalId: card.goal_id })}
                          >
                            进入 L3 →
                          </button>
                          {card.active_task_id && (
                            <button
                              type="button"
                              className="l4wb-btn"
                              style={{ padding: '3px 8px', fontSize: 11 }}
                              onClick={() => onOpenL3Goal({
                                projectId: card.project_id,
                                goalId: card.goal_id,
                                taskId: card.active_task_id,
                              })}
                            >
                              📍 透视 L2/L1
                            </button>
                          )}
                        </div>
                      </article>
                    ))
                  )}
                </div>
              </section>
            );
          })}
        </main>

        {/* L5 治理指标区：困惑度（↓）与逐层自解决率 / 最终解决率（↑）双柱趋势图与分层明细 */}
        {showMetricsPanel && (
          <div style={{ padding: '0 14px 10px', flexShrink: 0, maxHeight: '46vh', overflowY: 'auto' }}>
            <FeedbackMetricsPanel metrics={overview?.feedback_metrics} />
          </div>
        )}

        {/* 底部「L4 全域自然语言路由框」 */}
        <footer className="l4wb-router" aria-label="L4 全域自然语言路由框">
          {routeDecision && (
            <div className="l4wb-route-card" role="status">
              <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center', gap: 8 }}>
                <strong>
                  🧭 L4 可解释路由裁决（
                  {routeDecision.action === 'ask_user'
                    ? '待你澄清归属'
                    : routeDecision.action === 'existing'
                      ? '命中已有目标'
                      : routeDecision.action === 'new'
                        ? '建议新建独立目标'
                        : '需人工确认归属'}
                  ）
                </strong>
                <button type="button" className="l4wb-btn" style={{ padding: '2px 7px' }} onClick={() => setRouteDecision(null)}>
                  ✕ 关闭
                </button>
              </div>
              <div style={{ color: 'var(--ink-secondary, #9fb0c3)' }}>
                原话：「{routeDecision.inputText}」 · {routeDecision.reason}
              </div>
              {routeDecision.prompt && (
                <div style={{ fontWeight: 600 }}>{routeDecision.prompt}</div>
              )}
              {routeDecision.creationError && <div role="alert">{routeDecision.creationError}</div>}
              <div style={{ display: 'flex', gap: 6, flexWrap: 'wrap', alignItems: 'center' }}>
                {routeDecision.action === 'ask_user' && (routeDecision.options ?? []).map(opt => (
                  <button
                    key={opt.id}
                    type="button"
                    className="l4wb-btn"
                    disabled={routing}
                    onClick={() => void handleAnswerRouteOption(opt.id)}
                  >
                    {opt.label}{opt.description ? ` · ${opt.description}` : ''}
                  </button>
                ))}
                {routeDecision.action === 'existing' && routeDecision.goalId && (
                  <button
                    type="button"
                    className="l4wb-btn primary"
                    onClick={() => onOpenL3Goal({ projectId: workspaceId, goalId: routeDecision.goalId })}
                  >
                    进入匹配目标 ({routeDecision.goalId}) →
                  </button>
                )}
                {(routeDecision.action === 'new' || routeDecision.action === 'fallback' || routeDecision.action === 'ask_user') && (
                  <button
                    type="button"
                    className="l4wb-btn primary"
                    disabled={applyingDecision}
                    onClick={() => void handleCreateGoalFromRoute()}
                  >
                    {applyingDecision
                      ? '正在创建独立目标…'
                      : routeDecision.goalId
                        ? `进入新目标 (${routeDecision.goalId}) →`
                        : '＋ 新建独立目标并进入 L3 →'}
                  </button>
                )}
                {routeDecision.action === 'fallback' && allExistingCards.slice(0, 3).map(card => (
                  card.goal_id ? (
                    <button
                      key={`fb-${card.goal_id}`}
                      type="button"
                      className="l4wb-btn"
                      onClick={() => onOpenL3Goal({ projectId: card.project_id, goalId: card.goal_id })}
                    >
                      归入已有：{card.goal_title}
                    </button>
                  ) : null
                ))}
              </div>
            </div>
          )}

          <div className="l4wb-route-input-row">
            <input
              className="l4wb-route-input"
              aria-label="L4 全域自然语言指令框"
              value={routeInput}
              onChange={e => setRouteInput(e.target.value)}
              onKeyDown={e => {
                if (e.key === 'Enter') {
                  e.preventDefault();
                  void handleRouteSubmit();
                }
              }}
              placeholder="不选项目也不选 Bot，直接输入需求（例如：新建项目，做蒸汽太空射击 Godot 原型；或：再建一个太空飞车）…"
            />
            <button
              type="button"
              className="l4wb-btn primary"
              disabled={routing || !routeInput.trim()}
              onClick={() => void handleRouteSubmit()}
            >
              {routing ? 'L4 路由判定中…' : '🧭 L4 智能路由'}
            </button>
          </div>
        </footer>
      </div>
    </div>
  );
}
