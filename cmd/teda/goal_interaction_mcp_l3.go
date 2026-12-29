package main

// 宿主 L3 受控动作 MCP 真实消费协调器（B14 T58）。
//
// 本文件把已启动受管/显式持久化目标与受信 teda-mcp 启动器接通为真实生产消费链路：
//   - L3 属于宿主（cmd/teda），复用 goalInteractionMCPManager.openInteractionMCPInternal 与
//     backendlaunch.LaunchInteractionMCP，绝不把原生凭据、桥接租约或 MCP 连接文件交给不可信 L2；
//   - 普通聊天与只读 Plan 阶段完全不加载 MCP，也不阻塞 goalEntryHost.Start；
//   - 目标经用户确认启动后，按当前目标阶段需求（驱动/授权/回执/交互核验需求）自动打开并保持
//     受信 teda-mcp 会话，经官方 mcp.Client 实际执行 ListTools、teda_interaction_discover、
//     只读套件流程/规则上下文（teda_coding_workflow_inspect / teda_presales_rules_inspect）与
//     脱敏执行回执（teda_interaction_receipt），并维护脱敏 L3 上下文快照与工具选择视图；
//   - 任何动作提案都必须经已核验人工授权（活跃 Grant 或本宿主已确认启动记录），确认前零执行，
//     批准与执行仍严格由人在 TUI/网页端完成；
//   - 目标切换、结束、暂停、运行终结、连接断开、实例变更、撤权与宿主退出均立即停止子进程、
//     撤销租约、清理临时凭据并同步收口 L3 上下文（撤权后不静默自动重启提权）。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"teda/internal/backendlaunch"
	"teda/internal/interaction"
	"teda/internal/interactionmcp"
	"teda/internal/session"
	"teda/internal/suitemcp"
	"teda/internal/uiprotocol"
)

const (
	l3MCPCallTimeout         = 15 * time.Second
	l3MCPConnectTimeout      = 15 * time.Second
	l3MCPBackendQueryTimeout = 5 * time.Second
)

// GoalL3MCPStatus 描述宿主 L3 受控动作 MCP 消费协调器的当前阶段状态。
type GoalL3MCPStatus string

const (
	// GoalL3MCPIdle 表示尚未绑定已启动的持久目标（普通对话或只读 Plan 阶段，不加载 MCP）。
	GoalL3MCPIdle GoalL3MCPStatus = "idle"
	// GoalL3MCPDeferred 表示目标已启动但当前阶段尚无受控工具需求，暂不启动 teda-mcp。
	GoalL3MCPDeferred GoalL3MCPStatus = "deferred"
	// GoalL3MCPActive 表示宿主 L3 已连接真实 teda-mcp 并完成工具发现与上下文消费，会话处于实时看护中。
	GoalL3MCPActive GoalL3MCPStatus = "active"
	// GoalL3MCPUnavailable 表示当前阶段有需求但本机缺少 teda-mcp 或桥接不可用（不阻塞目标开工与普通对话）。
	GoalL3MCPUnavailable GoalL3MCPStatus = "mcp_unavailable"
	// GoalL3MCPRevoked 表示授权撤回、驱动停用或宿主显式撤权后已停止 MCP 子进程与租约（不自动重启提权）。
	GoalL3MCPRevoked GoalL3MCPStatus = "revoked"
	// GoalL3MCPClosed 表示目标结束、暂停、切换、断线或宿主退出后已完成回收。
	GoalL3MCPClosed GoalL3MCPStatus = "closed"
)

// GoalL3StageHint 保存从已确认目标计划提取的非敏感阶段语义线索，用于判断无驱动时是否需要交互工具发现说明。
type GoalL3StageHint struct {
	Title       string
	Objective   string
	Constraints []string
	Acceptance  []string
	RunID       string
	StepID      string
}

// GoalL3MCPToolInfo 记录 L3 经真实 MCP ListTools 发现的单个已登记工具摘要（不含凭据）。
type GoalL3MCPToolInfo struct {
	Name        string
	Title       string
	Description string
	ReadOnly    bool
}

// GoalL3GrantSummary 记录后台当前对本目标生效的人工授权驱动摘要（不含凭据）。
type GoalL3GrantSummary struct {
	GrantID   string
	DriverID  string
	Scopes    []string
	ExpiresAt time.Time
}

// GoalL3SuiteContext 记录 L3 经同一目标绑定 MCP 会话消费的只读套件流程/规则上下文摘要。
type GoalL3SuiteContext struct {
	ToolName       string
	SuiteID        string
	SuiteRevision  string
	GoalID         string
	GoalRevision   uint64
	ArtifactType   string
	ManifestDigest string
	ExecuteSteps   int
	VerifySteps    int
	Summary        string
	FetchedAt      time.Time
}

// GoalL3ReceiptEvidence 记录 L3 经真实 MCP teda_interaction_receipt 消费的脱敏目标执行回执证据。
// 绝不包含原始截图正文、私有路径或凭据。
type GoalL3ReceiptEvidence struct {
	ReceiptID        string
	ProposalID       string
	GoalID           string
	GoalRevision     string
	RunID            string
	StepID           string
	DriverID         string
	DriverVersion    string
	Action           interaction.ActionKind
	Status           interaction.ReceiptStatus
	EffectStatus     interaction.EffectStatus
	StopState        interaction.StopState
	StopReason       string
	NeedsReconcile   bool
	RollbackPromised bool
	Summary          string
	ErrorCode        string
	EvidenceIDs      []string
	Assertions       []interaction.AssertionResult
	Redacted         bool
	ConsumedAt       time.Time
}

// GoalL3MCPContext 是宿主 L3 为当前已启动受管目标维护的实时脱敏 MCP 工具与证据上下文快照。
// 绝不含任何原生凭据、桥接租约令牌、MCP 令牌或原始私有证据正文。
type GoalL3MCPContext struct {
	Status              GoalL3MCPStatus
	DemandReasons       []string
	BackendInstanceID   string
	WorkspaceID         string
	GoalID              string
	GoalRevision        uint64
	SuiteID             string
	SuiteRevision       string
	TaskID              string
	RunID               string
	StepID              string
	Purpose             backendlaunch.InteractionMCPPurpose
	Transport           backendlaunch.InteractionMCPTransport
	LeaseID             string
	BoundGrantID        string
	ProposalEligible    bool
	ReceiptEligible     bool
	RequiresUserConfirm bool

	DiscoveredTools  []GoalL3MCPToolInfo
	Discovery        *interactionmcp.DiscoverOutput
	SuiteContext     *GoalL3SuiteContext
	ConsumedReceipts map[string]GoalL3ReceiptEvidence
	ActiveGrants     []GoalL3GrantSummary
	Gaps             []interactionmcp.DiscoveryGap

	LastSyncAt        time.Time
	LastError         string
	CloseReason       string
	SyncCount         int
	DiscoveryCalls    int
	SuiteContextCalls int
	ReceiptCalls      int
	ProposalCalls     int
}

// Format 确保任何格式化输出都不包含敏感信息。
func (c GoalL3MCPContext) Format(f fmt.State, _ rune) {
	fmt.Fprintf(f, "GoalL3MCPContext{Status:%s Goal:%s@%d Run:%s Step:%s Purpose:%s Tools:%d Receipts:%d ProposalEligible:%t CloseReason:%s}",
		c.Status, c.GoalID, c.GoalRevision, c.RunID, c.StepID, c.Purpose,
		len(c.DiscoveredTools), len(c.ConsumedReceipts), c.ProposalEligible, c.CloseReason)
}

// GoString 确保 %#v 不泄漏敏感信息。
func (c GoalL3MCPContext) GoString() string { return fmt.Sprintf("%v", c) }

// Clone 返回深拷贝，避免并发读写共享底层切片或映射。
func (c GoalL3MCPContext) Clone() GoalL3MCPContext {
	out := c
	out.DemandReasons = slices.Clone(c.DemandReasons)
	out.DiscoveredTools = slices.Clone(c.DiscoveredTools)
	out.Gaps = slices.Clone(c.Gaps)
	if len(c.ActiveGrants) > 0 {
		out.ActiveGrants = make([]GoalL3GrantSummary, len(c.ActiveGrants))
		for i, g := range c.ActiveGrants {
			g.Scopes = slices.Clone(g.Scopes)
			out.ActiveGrants[i] = g
		}
	}
	if c.Discovery != nil {
		cp := *c.Discovery
		cp.AllowedActions = slices.Clone(c.Discovery.AllowedActions)
		cp.Scopes = slices.Clone(c.Discovery.Scopes)
		cp.ForbiddenCapabilities = slices.Clone(c.Discovery.ForbiddenCapabilities)
		cp.Gaps = slices.Clone(c.Discovery.Gaps)
		if len(c.Discovery.Drivers) > 0 {
			cp.Drivers = make([]interactionmcp.DriverView, len(c.Discovery.Drivers))
			for i, d := range c.Discovery.Drivers {
				d.Actions = slices.Clone(d.Actions)
				d.Scopes = slices.Clone(d.Scopes)
				cp.Drivers[i] = d
			}
		}
		out.Discovery = &cp
	}
	if c.SuiteContext != nil {
		cp := *c.SuiteContext
		out.SuiteContext = &cp
	}
	if len(c.ConsumedReceipts) > 0 {
		out.ConsumedReceipts = make(map[string]GoalL3ReceiptEvidence, len(c.ConsumedReceipts))
		for k, v := range c.ConsumedReceipts {
			v.EvidenceIDs = slices.Clone(v.EvidenceIDs)
			v.Assertions = slices.Clone(v.Assertions)
			out.ConsumedReceipts[k] = v
		}
	} else {
		out.ConsumedReceipts = nil
	}
	return out
}

// RenderContextBrief 生成可供宿主上下文与目标回执展示复用的脱敏中文摘要（绝不含凭据或原始证据正文）。
func (c GoalL3MCPContext) RenderContextBrief() string {
	var b strings.Builder
	fmt.Fprintf(&b, "L3 受控工具上下文（状态：%s", c.Status)
	if c.GoalID != "" {
		fmt.Fprintf(&b, "，目标：%s@r%d", safeText(c.GoalID), c.GoalRevision)
	}
	if c.Purpose != "" {
		fmt.Fprintf(&b, "，通道目的：%s", safeText(string(c.Purpose)))
	}
	b.WriteString("）")
	if len(c.DiscoveredTools) > 0 {
		names := make([]string, 0, len(c.DiscoveredTools))
		for _, t := range c.DiscoveredTools {
			names = append(names, safeText(t.Name))
		}
		fmt.Fprintf(&b, "\n- 已发现 MCP 工具（%d）：%s", len(names), strings.Join(names, ", "))
	}
	if c.Discovery != nil {
		fmt.Fprintf(&b, "\n- 受控驱动：总数 %d，就绪 %d，可提案=%t，人工确认=%t",
			c.Discovery.TotalDrivers, c.Discovery.ReadyDrivers, c.ProposalEligible, c.RequiresUserConfirm)
		for _, d := range c.Discovery.Drivers {
			fmt.Fprintf(&b, "\n  * %s(%s v%s) ready=%t", safeText(d.ID), safeText(string(d.Kind)), safeText(d.Version), d.Ready)
			if d.Gap != "" {
				fmt.Fprintf(&b, " 缺口=%s", safeText(d.Gap))
			}
		}
	}
	if c.SuiteContext != nil {
		fmt.Fprintf(&b, "\n- 套件上下文（%s）：%s", safeText(c.SuiteContext.ToolName), safeText(c.SuiteContext.Summary))
	}
	if len(c.ConsumedReceipts) > 0 {
		ids := make([]string, 0, len(c.ConsumedReceipts))
		for id := range c.ConsumedReceipts {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		fmt.Fprintf(&b, "\n- 已消费脱敏目标回执（%d）：", len(ids))
		for _, id := range ids {
			r := c.ConsumedReceipts[id]
			fmt.Fprintf(&b, "\n  * %s [%s/%s] status=%s effect=%s evidence_refs=%d %s",
				safeText(r.ReceiptID), safeText(r.DriverID), safeText(string(r.Action)),
				safeText(string(r.Status)), safeText(string(r.EffectStatus)),
				len(r.EvidenceIDs), safeText(r.Summary))
		}
	}
	if len(c.Gaps) > 0 {
		parts := make([]string, 0, len(c.Gaps))
		for _, g := range c.Gaps {
			parts = append(parts, fmt.Sprintf("%s: %s", safeText(g.Code), redactSafeText(g.Summary)))
		}
		fmt.Fprintf(&b, "\n- 缺口与限制：%s", strings.Join(parts, "；"))
	}
	if c.CloseReason != "" {
		fmt.Fprintf(&b, "\n- 回收原因：%s", safeText(c.CloseReason))
	}
	if c.LastError != "" {
		fmt.Fprintf(&b, "\n- 最近提示：%s", redactSafeText(c.LastError))
	}
	return b.String()
}

// GoalL3ToolSelectionRequest 描述 L3 按当前目标动作需求从真实 MCP 发现结果中选择工具与驱动的请求。
type GoalL3ToolSelectionRequest struct {
	DriverKind interaction.DriverKind
	DriverID   string
	Action     interaction.ActionKind
}

// GoalL3ToolSelectionResult 描述 L3 基于实时 MCP 发现结果选出的工具、驱动与授权状态（确认前零执行）。
type GoalL3ToolSelectionResult struct {
	Selected            bool
	MCPToolName         string
	DriverID            string
	DriverKind          interaction.DriverKind
	DriverVersion       string
	Action              interaction.ActionKind
	RequiredScope       interaction.Scope
	SideEffectLevel     interaction.SideEffectLevel
	CanProposeNow       bool
	RequiresUserConfirm bool
	BoundGrantID        string
	BlockingGaps        []interactionmcp.DiscoveryGap
	Reason              string
}

// GoalL3DiscoverRequest 描述宿主 L3 按需显式刷新目标工具发现上下文的请求。
type GoalL3DiscoverRequest struct {
	GoalID               string
	ExpectedGoalRevision uint64
	RunID                string
	StepID               string
	DriverKind           string
	DriverID             string
	AllowedDrivers       []string
	ProposalAuth         *GoalInteractionProposalAuth
	Transport            backendlaunch.InteractionMCPTransport
}

// GoalL3ProposeRequest 描述宿主 L3 经受信 MCP 通道提交结构化动作提案的请求（仅生成待确认预览，确认前零执行）。
type GoalL3ProposeRequest struct {
	GoalID               string
	ExpectedGoalRevision uint64
	RunID                string
	StepID               string
	ProposalAuth         *GoalInteractionProposalAuth
	Transport            backendlaunch.InteractionMCPTransport
	Input                interactionmcp.ProposeInput
}

// GoalL3MCPConsumer 定义宿主 L3 对受管持久目标 MCP 工具发现、工具选择、受控提案与脱敏回执消费的精确接口。
type GoalL3MCPConsumer interface {
	CurrentL3MCPContext() GoalL3MCPContext
	WaitL3MCPSync(ctx context.Context) (GoalL3MCPContext, error)
	SelectGoalInteractionTool(req GoalL3ToolSelectionRequest) GoalL3ToolSelectionResult
	DiscoverGoalToolsViaMCP(ctx context.Context, req GoalL3DiscoverRequest) (GoalL3MCPContext, error)
	ProposeGoalActionViaMCP(ctx context.Context, req GoalL3ProposeRequest) (interactionmcp.ProposeOutput, error)
	ConsumeGoalReceiptViaMCP(ctx context.Context, receiptID string) (GoalL3ReceiptEvidence, error)
}

var _ GoalL3MCPConsumer = (*goalEntryHost)(nil)

// --- 内部 L3 消费协调器实现 ---

type goalInteractionMCPL3 struct {
	manager *goalInteractionMCPManager

	// callMu 串行化对活 MCP 客户端的调用与会话切换，避免并发替换 client。
	callMu sync.Mutex

	mu             sync.Mutex
	coordGen       atomic.Uint64
	coordCancel    context.CancelFunc
	coordDone      chan struct{}
	activeGoalKey  string
	liveSession    *GoalInteractionMCPSession
	liveMCPClient  *mcp.ClientSession
	ctxSnap        GoalL3MCPContext
	syncSeq        uint64
	notifyCh       chan struct{}
	revokedGrants  map[string]struct{}
	revokedHold    bool
	unavailableKey string
}

func newGoalInteractionMCPL3(manager *goalInteractionMCPManager) *goalInteractionMCPL3 {
	return &goalInteractionMCPL3{
		manager:       manager,
		ctxSnap:       GoalL3MCPContext{Status: GoalL3MCPIdle, RequiresUserConfirm: true},
		notifyCh:      make(chan struct{}),
		revokedGrants: make(map[string]struct{}),
	}
}

func goalBindingKey(b *startedGoalBinding) string {
	if b == nil {
		return ""
	}
	return fmt.Sprintf("%s|%s|%s|%d|%s",
		strings.TrimSpace(b.caps.InstanceID),
		strings.TrimSpace(b.workspaceID),
		strings.TrimSpace(b.goalID),
		b.goalRevision,
		strings.TrimSpace(b.taskID),
	)
}

func (l *goalInteractionMCPL3) isSameActiveGoal(b *startedGoalBinding) bool {
	if l == nil || b == nil {
		return false
	}
	key := goalBindingKey(b)
	if key == "" {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.activeGoalKey != key {
		return false
	}
	return l.coordCancel != nil && l.ctxSnap.Status != GoalL3MCPClosed && l.ctxSnap.Status != GoalL3MCPRevoked
}

func (l *goalInteractionMCPL3) isCoordGenCurrent(gen uint64) bool {
	if l == nil {
		return false
	}
	return l.coordGen.Load() == gen
}

func (l *goalInteractionMCPL3) snapshot() GoalL3MCPContext {
	if l == nil {
		return GoalL3MCPContext{Status: GoalL3MCPIdle, RequiresUserConfirm: true}
	}
	l.mu.Lock()
	snap := l.ctxSnap.Clone()
	l.mu.Unlock()
	return snap
}

func (l *goalInteractionMCPL3) waitSync(ctx context.Context) (GoalL3MCPContext, error) {
	return l.waitCondition(ctx, func(s GoalL3MCPContext) bool {
		return s.SyncCount > 0 || s.Status == GoalL3MCPClosed || s.Status == GoalL3MCPRevoked || s.Status == GoalL3MCPUnavailable
	})
}

func (l *goalInteractionMCPL3) waitCondition(ctx context.Context, pred func(GoalL3MCPContext) bool) (GoalL3MCPContext, error) {
	if l == nil {
		return GoalL3MCPContext{Status: GoalL3MCPIdle, RequiresUserConfirm: true}, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	for {
		l.mu.Lock()
		snap := l.ctxSnap.Clone()
		ch := l.notifyCh
		l.mu.Unlock()
		if pred(snap) {
			return snap, nil
		}
		select {
		case <-ctx.Done():
			return snap, ctx.Err()
		case <-ch:
		}
	}
}

func (l *goalInteractionMCPL3) broadcastLocked() {
	close(l.notifyCh)
	l.notifyCh = make(chan struct{})
}

func (l *goalInteractionMCPL3) publishSnapshot(fn func(*GoalL3MCPContext)) GoalL3MCPContext {
	l.mu.Lock()
	fn(&l.ctxSnap)
	l.ctxSnap.RequiresUserConfirm = true
	snap := l.ctxSnap.Clone()
	l.broadcastLocked()
	l.mu.Unlock()

	if l.manager != nil {
		l.manager.mu.Lock()
		cb := l.manager.opts.OnL3ContextUpdated
		l.manager.mu.Unlock()
		if cb != nil {
			cb(snap)
		}
	}
	return snap
}

// suspendForManualOpen 在外部调用方直接调用 OpenInteractionMCP 接管原始会话前，
// 优雅中止后台 L3 协调循环，防止与手动打开发生 openGen 竞争；不预先关闭底层会话或 stdio，
// 以便后续 detachActiveBeforeSwitch 锁定精确的业务关闭原因码。
func (l *goalInteractionMCPL3) suspendForManualOpen(m *goalInteractionMCPManager) {
	if l == nil {
		return
	}
	if m != nil {
		m.mu.Lock()
		m.openGen++
		m.mu.Unlock()
	}
	l.mu.Lock()
	l.coordGen.Add(1)
	cancel := l.coordCancel
	done := l.coordDone
	l.coordCancel = nil
	l.coordDone = nil
	l.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
}

// closeMCPClientForSession 在底层 GoalInteractionMCPSession 已完成 CloseWithReason 后释放关联的 MCP 客户端。
func (l *goalInteractionMCPL3) closeMCPClientForSession(sess *GoalInteractionMCPSession) {
	if l == nil || sess == nil {
		return
	}
	l.mu.Lock()
	var cli *mcp.ClientSession
	if l.liveSession == sess {
		cli = l.liveMCPClient
		l.liveSession = nil
		l.liveMCPClient = nil
	}
	l.mu.Unlock()
	if cli != nil {
		_ = cli.Close()
	}
}

// onSessionClosed 由 GoalInteractionMCPSession 的 OnClosed 钩子触发（此时底层关闭原因码已锁定且子进程已停）。
func (l *goalInteractionMCPL3) onSessionClosed(sess *GoalInteractionMCPSession, reason string) {
	if l == nil || sess == nil {
		return
	}
	l.mu.Lock()
	wasLive := l.liveSession == sess
	var cli *mcp.ClientSession
	if wasLive {
		cli = l.liveMCPClient
		l.liveSession = nil
		l.liveMCPClient = nil
	}
	shouldMark := wasLive && reason != "session_replaced" && reason != "superseded"
	if shouldMark {
		if isRevocationCloseReason(reason) {
			if gid := strings.TrimSpace(sess.boundGrantID); gid != "" {
				l.revokedGrants[gid] = struct{}{}
			}
			l.revokedHold = true
			l.ctxSnap.Status = GoalL3MCPRevoked
		} else {
			l.ctxSnap.Status = GoalL3MCPClosed
		}
		l.ctxSnap.CloseReason = reason
		l.ctxSnap.ProposalEligible = false
		l.ctxSnap.BoundGrantID = ""
		l.ctxSnap.LeaseID = ""
		l.ctxSnap.RequiresUserConfirm = true
		l.broadcastLocked()
	}
	snap := l.ctxSnap.Clone()
	l.mu.Unlock()

	if cli != nil {
		_ = cli.Close()
	}
	if shouldMark && l.manager != nil {
		l.manager.mu.Lock()
		cb := l.manager.opts.OnL3ContextUpdated
		l.manager.mu.Unlock()
		if cb != nil {
			cb(snap)
		}
	}
}

func isRevocationCloseReason(reason string) bool {
	switch strings.TrimSpace(reason) {
	case "grant_revoked", "driver_disabled", "revoked", "goal_revoked", "authorization_revoked":
		return true
	}
	return false
}

// stop 停止后台 L3 协调循环，并在底层会话已关闭的前提下释放 MCP 客户端并更新状态。
func (l *goalInteractionMCPL3) stop(reason string, status GoalL3MCPStatus) {
	l.stopForGoal("", reason, status)
}

func (l *goalInteractionMCPL3) stopForGoal(goalID, reason string, status GoalL3MCPStatus) {
	if l == nil {
		return
	}
	l.mu.Lock()
	if goalID != "" && l.ctxSnap.GoalID != goalID {
		l.mu.Unlock()
		return
	}
	stoppingGen := l.coordGen.Add(1)
	cancel := l.coordCancel
	done := l.coordDone
	l.coordCancel = nil
	l.coordDone = nil
	l.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}

	l.mu.Lock()
	if !l.isCoordGenCurrent(stoppingGen) {
		l.mu.Unlock()
		return
	}
	cli := l.liveMCPClient
	l.liveMCPClient = nil
	l.liveSession = nil
	if status != "" {
		l.ctxSnap.Status = status
		if reason != "" {
			l.ctxSnap.CloseReason = reason
		}
		l.ctxSnap.ProposalEligible = false
		l.ctxSnap.BoundGrantID = ""
		l.ctxSnap.LeaseID = ""
		l.ctxSnap.RequiresUserConfirm = true
		if status == GoalL3MCPRevoked {
			l.revokedHold = true
		}
		l.broadcastLocked()
	}
	snap := l.ctxSnap.Clone()
	l.mu.Unlock()

	if cli != nil {
		_ = cli.Close()
	}
	if status != "" && l.manager != nil {
		l.manager.mu.Lock()
		cb := l.manager.opts.OnL3ContextUpdated
		l.manager.mu.Unlock()
		if cb != nil {
			cb(snap)
		}
	}
}

// stopIfBoundToGoal 仅在当前 L3 协调器绑定于指定 goalID 时停止并标记撤权，不影响其他目标。
func (l *goalInteractionMCPL3) stopIfBoundToGoal(goalID, reason string) {
	if target := strings.TrimSpace(goalID); target != "" {
		l.stopForGoal(target, reason, GoalL3MCPRevoked)
	}
}

// startForGoal 为新启动的受管/显式持久目标（含无套件绑定的独立受控动作目标）启动非阻塞 L3 消费协调循环。
// 仅在目标具备真实持久 GoalID、GoalRevision 且后台支持看板/受控动作时运行；
// 绝不阻塞 goalEntryHost.Start，也绝不干扰普通对话或极简桩测试。
func (l *goalInteractionMCPL3) startForGoal(binding *startedGoalBinding) {
	if l == nil || l.manager == nil || binding == nil {
		return
	}
	if binding.client == nil || binding.goalID == "" || binding.goalRevision == 0 {
		return
	}
	if !binding.caps.Board.Available && binding.caps.Interaction == nil {
		return
	}

	l.manager.mu.Lock()
	closed := l.manager.closed
	pollInterval := l.manager.opts.PollInterval
	l.manager.mu.Unlock()
	if closed {
		return
	}
	if pollInterval <= 0 {
		pollInterval = defaultInteractionMonitorInterval
	}

	// 先停止旧目标的协调循环（旧底层会话已在 RecordStartedGoal 中先按精确原因关闭）。
	l.stop("", "")

	coordCtx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})

	l.mu.Lock()
	myGen := l.coordGen.Add(1)
	l.coordCancel = cancel
	l.coordDone = done
	l.activeGoalKey = goalBindingKey(binding)
	l.revokedGrants = make(map[string]struct{})
	l.revokedHold = false
	l.unavailableKey = ""
	l.ctxSnap = GoalL3MCPContext{
		Status:              GoalL3MCPDeferred,
		BackendInstanceID:   strings.TrimSpace(binding.caps.InstanceID),
		WorkspaceID:         binding.workspaceID,
		GoalID:              binding.goalID,
		GoalRevision:        binding.goalRevision,
		SuiteID:             binding.suiteID,
		SuiteRevision:       binding.suiteRev,
		TaskID:              binding.taskID,
		RunID:               binding.runID,
		StepID:              binding.stepID,
		RequiresUserConfirm: true,
		ConsumedReceipts:    make(map[string]GoalL3ReceiptEvidence),
	}
	l.broadcastLocked()
	l.mu.Unlock()

	go l.runCoordinatorLoop(coordCtx, done, myGen, binding, pollInterval)
}

func (l *goalInteractionMCPL3) runCoordinatorLoop(
	ctx context.Context,
	done chan struct{},
	myGen uint64,
	binding *startedGoalBinding,
	pollInterval time.Duration,
) {
	defer close(done)

	// 立即执行首轮阶段需求评估与按需 MCP 工具发现/上下文消费。
	if stopLoop := l.syncOnce(ctx, myGen, binding); stopLoop {
		return
	}

	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if stopLoop := l.syncOnce(ctx, myGen, binding); stopLoop {
				return
			}
		}
	}
}

type l3StageDemand struct {
	stopReason       string
	hasDemand        bool
	purpose          backendlaunch.InteractionMCPPurpose
	proposalAuth     *GoalInteractionProposalAuth
	allowedDrivers   []string
	boundGrantID     string
	demandReasons    []string
	activeGrants     []GoalL3GrantSummary
	receiptIDs       []string
	runID            string
	stepID           string
	goal             uiprotocol.BoardGoal
	revokedGrantSeen bool
}

func (l *goalInteractionMCPL3) syncOnce(ctx context.Context, myGen uint64, binding *startedGoalBinding) (stopLoop bool) {
	if ctx.Err() != nil || !l.isCoordGenCurrent(myGen) {
		return true
	}

	l.callMu.Lock()
	defer l.callMu.Unlock()

	if ctx.Err() != nil || !l.isCoordGenCurrent(myGen) {
		return true
	}

	qCtx, qCancel := context.WithTimeout(ctx, l3MCPBackendQueryTimeout)
	defer qCancel()

	// 1. 核验实时后台看板、任务运行与受控动作状态。
	board, err := binding.client.BoardGet(qCtx, uiprotocol.BoardGetArgs{GoalID: binding.goalID})
	if err != nil {
		if ctx.Err() != nil || !l.isCoordGenCurrent(myGen) {
			return true
		}
		reason := "backend_connection_lost"
		if isBackendChangedErr(err) {
			reason = "backend_changed"
		}
		l.terminateSessionAndCloseContext(reason, safeText(err.Error()))
		return true
	}
	expectedInst := strings.TrimSpace(binding.caps.InstanceID)
	if expectedInst != "" && strings.TrimSpace(board.InstanceID) != expectedInst {
		l.terminateSessionAndCloseContext("backend_changed", "后台实例已变化")
		return true
	}
	if binding.workspaceID != "" && (board.Workspace == nil || strings.TrimSpace(board.Workspace.WorkspaceID) != binding.workspaceID || board.Workspace.ReadOnly) {
		l.terminateSessionAndCloseContext("workspace_changed", "后台工作空间已变化或转为只读")
		return true
	}

	var goal *uiprotocol.BoardGoal
	for i := range board.Goals {
		if board.Goals[i].ID == binding.goalID {
			goal = &board.Goals[i]
			break
		}
	}
	if goal == nil {
		l.terminateSessionAndCloseContext("goal_ended", "")
		return true
	}
	if goal.Status == "paused" {
		l.terminateSessionAndCloseContext("goal_paused", "")
		return true
	}
	if goal.Status != "active" {
		l.terminateSessionAndCloseContext("goal_ended", "")
		return true
	}
	if goal.Revision != binding.goalRevision {
		l.terminateSessionAndCloseContext("goal_revision_changed", "")
		return true
	}
	if binding.suiteID != "" {
		if goal.Suite == nil ||
			strings.TrimSpace(goal.Suite.SuiteID) != binding.suiteID ||
			strings.TrimSpace(goal.Suite.SuiteRevision) != binding.suiteRev {
			l.terminateSessionAndCloseContext("goal_suite_changed", "")
			return true
		}
	}

	var taskDetail *uiprotocol.TaskDetailOut
	if binding.taskID != "" {
		if goal.CurrentTask == nil || strings.TrimSpace(goal.CurrentTask.TaskID) != binding.taskID {
			l.terminateSessionAndCloseContext("goal_run_ended", "")
			return true
		}
		if strings.TrimSpace(goal.CurrentTask.Stage) == "paused" {
			l.terminateSessionAndCloseContext("goal_paused", "")
			return true
		}
		if isTerminalTaskStage(goal.CurrentTask.Stage) {
			l.terminateSessionAndCloseContext("goal_run_ended", "")
			return true
		}
		var detail uiprotocol.TaskDetailOut
		if err := binding.client.Call(qCtx, uiprotocol.FuncTasksGet, uiprotocol.TasksGetArgs{TaskID: binding.taskID}, &detail); err != nil {
			if ctx.Err() != nil || !l.isCoordGenCurrent(myGen) {
				return true
			}
			reason := "backend_connection_lost"
			if isBackendChangedErr(err) {
				reason = "backend_changed"
			}
			l.terminateSessionAndCloseContext(reason, safeText(err.Error()))
			return true
		}
		if strings.TrimSpace(detail.Stage) == "paused" {
			l.terminateSessionAndCloseContext("goal_paused", "")
			return true
		}
		if isTerminalTaskStage(detail.Stage) {
			l.terminateSessionAndCloseContext("goal_run_ended", "")
			return true
		}
		taskDetail = &detail
	} else if binding.runID != "" && !binding.standaloneActionRun {
		runAlive := false
		for _, r := range goal.Runs {
			if strings.TrimSpace(r.RunID) == binding.runID && r.FinishedAt == nil && !isTerminalOrPausedRunStatus(r.Status) {
				runAlive = true
				break
			}
		}
		if !runAlive {
			l.terminateSessionAndCloseContext("goal_run_ended", "")
			return true
		}
	}

	iget, err := binding.client.InteractionGet(qCtx, uiprotocol.InteractionGetArgs{
		ExpectedWorkspaceID:  binding.workspaceID,
		GoalID:               goal.ID,
		ExpectedGoalRevision: goal.Revision,
	})
	if err != nil {
		if ctx.Err() != nil || !l.isCoordGenCurrent(myGen) {
			return true
		}
		if isBackendChangedErr(err) {
			l.terminateSessionAndCloseContext("backend_changed", safeText(err.Error()))
			return true
		}
		if isTransportOrTimeoutErr(err) {
			l.terminateSessionAndCloseContext("backend_connection_lost", safeText(err.Error()))
			return true
		}
		// 后台暂未提供受控动作路由或状态暂不可用：不阻塞目标执行。
		l.publishSnapshot(func(s *GoalL3MCPContext) {
			s.Status = GoalL3MCPUnavailable
			s.LastError = safeText(err.Error())
			s.LastSyncAt = l.manager.now()
			s.SyncCount++
		})
		return true
	}

	// 2. 评估当前目标阶段需求。
	l.mu.Lock()
	revokedCopy := make(map[string]struct{}, len(l.revokedGrants))
	for k := range l.revokedGrants {
		revokedCopy[k] = struct{}{}
	}
	revokedHold := l.revokedHold
	consumedCopy := make(map[string]GoalL3ReceiptEvidence, len(l.ctxSnap.ConsumedReceipts))
	for k, v := range l.ctxSnap.ConsumedReceipts {
		consumedCopy[k] = v
	}
	curSess := l.liveSession
	curCli := l.liveMCPClient
	unavailKey := l.unavailableKey
	l.mu.Unlock()

	demand := assessGoalStageDemand(binding, *goal, taskDetail, iget, consumedCopy, revokedCopy, l.manager.now())

	// 若当前会话绑定的授权被撤销或驱动停用，记录并进入撤权保持态，绝不自动重开。
	if curSess != nil && curSess.boundGrantID != "" && demand.boundGrantID != curSess.boundGrantID {
		stillActive := false
		for _, g := range demand.activeGrants {
			if g.GrantID == curSess.boundGrantID {
				stillActive = true
				break
			}
		}
		if !stillActive {
			revokeReason := "grant_revoked"
			for _, g := range iget.Grants {
				if g.GrantID == curSess.boundGrantID && g.Status == "active" && g.RevokedAt == nil {
					for _, d := range iget.Drivers {
						if strings.TrimSpace(d.ID) == strings.TrimSpace(g.DriverID) && !d.Enabled {
							revokeReason = "driver_disabled"
							break
						}
					}
					break
				}
			}
			l.mu.Lock()
			l.revokedGrants[curSess.boundGrantID] = struct{}{}
			l.revokedHold = true
			l.mu.Unlock()
			_ = curSess.CloseWithReason(ctx, revokeReason)
			l.closeMCPClientForSession(curSess)
			l.publishSnapshot(func(s *GoalL3MCPContext) {
				s.Status = GoalL3MCPRevoked
				s.CloseReason = revokeReason
				s.ProposalEligible = false
				s.BoundGrantID = ""
				s.ActiveGrants = demand.activeGrants
				s.LastSyncAt = l.manager.now()
				s.SyncCount++
			})
			return false
		}
	}

	// 撤权保持态：仅当出现新的、未曾撤销的有效人工 Grant 时才解除保持态，绝不静默重开。
	if revokedHold {
		if demand.purpose == backendlaunch.InteractionMCPPurposePropose && demand.boundGrantID != "" {
			l.mu.Lock()
			l.revokedHold = false
			l.unavailableKey = ""
			l.mu.Unlock()
		} else {
			l.publishSnapshot(func(s *GoalL3MCPContext) {
				s.Status = GoalL3MCPRevoked
				s.ProposalEligible = false
				s.BoundGrantID = ""
				s.ActiveGrants = demand.activeGrants
				s.LastSyncAt = l.manager.now()
				s.SyncCount++
			})
			return false
		}
	}

	// 若当前阶段尚无受控动作需求（例如无驱动且目标纯非交互），暂不拉起 teda-mcp。
	if !demand.hasDemand {
		l.publishSnapshot(func(s *GoalL3MCPContext) {
			if curSess == nil || curSess.Closed() {
				s.Status = GoalL3MCPDeferred
			}
			s.DemandReasons = nil
			s.ActiveGrants = demand.activeGrants
			s.RunID = demand.runID
			s.StepID = demand.stepID
			s.LastSyncAt = l.manager.now()
			s.SyncCount++
		})
		return false
	}

	// 若此前同目标同目的因缺少 teda-mcp 或原生连接失败，不刷屏重复拉起进程，待目的/授权变化再尝试。
	attemptKey := fmt.Sprintf("%s@%d|%s|%s", goal.ID, goal.Revision, demand.purpose, demand.boundGrantID)
	if unavailKey == attemptKey && (curSess == nil || curSess.Closed()) {
		return false
	}

	// 3. 判断是否需要通过受信启动器新建或升级 teda-mcp 会话，还是复用已存活的 MCP 客户端。
	needOpen := curSess == nil || curSess.Closed() || curCli == nil
	if !needOpen {
		snap := curSess.Snapshot()
		switch {
		case snap.GoalID != goal.ID || snap.GoalRevision != goal.Revision:
			needOpen = true
		case demand.purpose == backendlaunch.InteractionMCPPurposePropose && (!snap.AllowPropose || curSess.boundGrantID != demand.boundGrantID):
			needOpen = true
		case demand.purpose == backendlaunch.InteractionMCPPurposeReceipt && !snap.AllowReceipt:
			needOpen = true
		}
	}

	if needOpen {
		l.manager.mu.Lock()
		transport := l.manager.opts.Transport
		l.manager.mu.Unlock()

		openCtx, openCancel := context.WithTimeout(ctx, l3MCPConnectTimeout)
		// 对编码 DAG 任务留空 RunID/StepID 由 openInteractionMCPInternal 实时从后台解析最新活动运行与步骤，
		// 避免异步阶段推进瞬间产生步骤 TOCTOU 漂移；独立受控动作目标显式透传已核验的动作 run/step。
		openReq := GoalInteractionMCPRequest{
			GoalID:               goal.ID,
			ExpectedGoalRevision: goal.Revision,
			Purpose:              demand.purpose,
			ProposalAuth:         demand.proposalAuth,
			AllowedDrivers:       demand.allowedDrivers,
			Transport:            transport,
		}
		if binding.standaloneActionRun {
			openReq.RunID = demand.runID
			openReq.StepID = demand.stepID
		}
		sess, cli, err := l.openAndConnectLocked(openCtx, myGen, openReq)
		openCancel()
		if err != nil {
			if ctx.Err() != nil || !l.isCoordGenCurrent(myGen) {
				return true
			}
			errText := redactSafeText(err.Error())
			l.mu.Lock()
			l.unavailableKey = attemptKey
			l.mu.Unlock()
			l.publishSnapshot(func(s *GoalL3MCPContext) {
				s.Status = GoalL3MCPUnavailable
				s.DemandReasons = demand.demandReasons
				s.ActiveGrants = demand.activeGrants
				s.RunID = demand.runID
				s.StepID = demand.stepID
				s.ProposalEligible = false
				s.LastError = errText
				s.Gaps = []interactionmcp.DiscoveryGap{{
					Code:    "mcp_unavailable",
					Summary: "当前环境缺少可用 teda-mcp 或受控桥接未就绪：" + errText,
				}}
				s.LastSyncAt = l.manager.now()
				s.SyncCount++
			})
			return false
		}
		curSess = sess
		curCli = cli
		l.mu.Lock()
		l.unavailableKey = ""
		l.mu.Unlock()

		// 新建或升级会话后，立即实际执行 ListTools + teda_interaction_discover + 只读套件上下文消费。
		if err := l.consumeDiscoveryAndSuiteContextLocked(ctx, curSess, curCli, demand); err != nil {
			if ctx.Err() != nil || !l.isCoordGenCurrent(myGen) {
				return true
			}
			l.publishSnapshot(func(s *GoalL3MCPContext) {
				s.LastError = safeText(err.Error())
				s.LastSyncAt = l.manager.now()
				s.SyncCount++
			})
			return false
		}
	}

	// 4. 若后台存在尚未消费或状态更新的目标执行回执，经真实 MCP teda_interaction_receipt 消费脱敏回执。
	if len(demand.receiptIDs) > 0 && curSess != nil && !curSess.Closed() && curCli != nil && curSess.Snapshot().AllowReceipt {
		for _, rid := range demand.receiptIDs {
			if ctx.Err() != nil || !l.isCoordGenCurrent(myGen) {
				return true
			}
			callCtx, callCancel := context.WithTimeout(ctx, l3MCPCallTimeout)
			_, rErr := l.consumeSingleReceiptLocked(callCtx, curSess, curCli, rid)
			callCancel()
			if rErr != nil && ctx.Err() == nil {
				l.publishSnapshot(func(s *GoalL3MCPContext) {
					s.LastError = safeText(rErr.Error())
				})
			}
		}
	}

	// 更新本轮最新授权与同步计数（保持原会话与 MCP 客户端持续存活服务当前目标）。
	l.publishSnapshot(func(s *GoalL3MCPContext) {
		if curSess != nil && !curSess.Closed() {
			snap := curSess.Snapshot()
			s.Status = GoalL3MCPActive
			s.Purpose = snap.Purpose
			s.Transport = snap.Transport
			s.LeaseID = snap.LeaseID
			s.RunID = snap.RunID
			s.StepID = snap.StepID
			s.BoundGrantID = curSess.boundGrantID
			s.ProposalEligible = snap.AllowPropose
			s.ReceiptEligible = snap.AllowReceipt
		}
		s.DemandReasons = demand.demandReasons
		s.ActiveGrants = demand.activeGrants
		s.LastSyncAt = l.manager.now()
		s.SyncCount++
	})
	return false
}

func (l *goalInteractionMCPL3) terminateSessionAndCloseContext(reason, errText string) {
	l.mu.Lock()
	sess := l.liveSession
	l.mu.Unlock()

	if sess != nil && !sess.Closed() {
		tCtx, cancel := context.WithTimeout(context.Background(), interactionTeardownTimeout)
		_ = sess.CloseWithReason(tCtx, reason)
		cancel()
	}
	l.closeMCPClientForSession(sess)

	l.publishSnapshot(func(s *GoalL3MCPContext) {
		s.Status = GoalL3MCPClosed
		s.CloseReason = reason
		s.ProposalEligible = false
		s.BoundGrantID = ""
		s.LeaseID = ""
		if errText != "" {
			s.LastError = errText
		}
		s.LastSyncAt = l.manager.now()
		s.SyncCount++
	})
}

func (l *goalInteractionMCPL3) openAndConnectLocked(
	ctx context.Context,
	myGen uint64,
	req GoalInteractionMCPRequest,
) (*GoalInteractionMCPSession, *mcp.ClientSession, error) {
	sess, err := l.manager.openInteractionMCPInternal(ctx, req, true, myGen)
	if err != nil {
		return nil, nil, err
	}
	cli, err := connectMCPClientForSession(ctx, sess)
	if err != nil {
		_ = sess.CloseWithReason(context.Background(), "mcp_connect_failed")
		return nil, nil, err
	}
	if !l.isCoordGenCurrent(myGen) {
		_ = sess.CloseWithReason(context.Background(), "superseded")
		_ = cli.Close()
		return nil, nil, errors.New("目标已切换或宿主已接管，取消建立旧 L3 MCP 客户端")
	}

	l.mu.Lock()
	oldCli := l.liveMCPClient
	l.liveSession = sess
	l.liveMCPClient = cli
	l.revokedHold = false
	l.mu.Unlock()
	if oldCli != nil && oldCli != cli {
		_ = oldCli.Close()
	}
	return sess, cli, nil
}

func connectMCPClientForSession(ctx context.Context, sess *GoalInteractionMCPSession) (*mcp.ClientSession, error) {
	if sess == nil || sess.Closed() {
		return nil, errors.New("受控动作 MCP 会话未初始化或已关闭")
	}
	snap := sess.Snapshot()
	client := mcp.NewClient(&mcp.Implementation{Name: "teda-l3-host", Version: version}, nil)

	if snap.Transport == backendlaunch.InteractionMCPTransportHTTP {
		tr, err := sess.HTTPTransport(l3MCPCallTimeout)
		if err != nil {
			return nil, fmt.Errorf("构造受控动作 MCP HTTP 传输失败：%s", redactSafeText(err.Error()))
		}
		cliSess, err := client.Connect(ctx, tr, nil)
		if err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				return nil, errors.New("连接受控动作 teda-mcp HTTP 失败：子进程未完成 MCP 初始化即退出（请核实目标绑定与受控动作桥接条件）")
			}
			return nil, fmt.Errorf("连接受控动作 teda-mcp HTTP 失败：%s", redactSafeText(err.Error()))
		}
		return cliSess, nil
	}

	tr, err := sess.StdioTransport()
	if err != nil {
		return nil, fmt.Errorf("构造受控动作 MCP stdio 传输失败：%s", redactSafeText(err.Error()))
	}
	cliSess, err := client.Connect(ctx, tr, nil)
	if err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return nil, errors.New("连接受控动作 teda-mcp stdio 失败：子进程未完成 MCP 初始化即退出（请核实目标绑定与受控动作桥接条件）")
		}
		return nil, fmt.Errorf("连接受控动作 teda-mcp stdio 失败：%s", redactSafeText(err.Error()))
	}
	return cliSess, nil
}

func (l *goalInteractionMCPL3) consumeDiscoveryAndSuiteContextLocked(
	ctx context.Context,
	sess *GoalInteractionMCPSession,
	cli *mcp.ClientSession,
	demand l3StageDemand,
) error {
	snap := sess.Snapshot()

	callCtx, cancel := context.WithTimeout(ctx, l3MCPCallTimeout)
	defer cancel()

	// 1. 真实 MCP ListTools：获取当前受限目标通道注册的全部工具清单。
	listed, err := cli.ListTools(callCtx, &mcp.ListToolsParams{})
	if err != nil {
		return fmt.Errorf("调用 MCP ListTools 失败：%w", err)
	}
	tools := make([]GoalL3MCPToolInfo, 0, len(listed.Tools))
	toolSet := make(map[string]bool, len(listed.Tools))
	for _, t := range listed.Tools {
		if t == nil {
			continue
		}
		ro := t.Annotations != nil && t.Annotations.ReadOnlyHint
		tools = append(tools, GoalL3MCPToolInfo{
			Name:        t.Name,
			Title:       t.Title,
			Description: t.Description,
			ReadOnly:    ro,
		})
		toolSet[t.Name] = true
	}
	sort.Slice(tools, func(i, j int) bool { return tools[i].Name < tools[j].Name })

	if !toolSet[interactionmcp.ToolDiscover] {
		return errors.New("teda-mcp 未暴露受控动作发现工具 " + interactionmcp.ToolDiscover)
	}

	// 2. 真实 MCP CallTool(teda_interaction_discover)：核验并消费受控动作协议、驱动状态与缺口。
	disc, err := callMCPDiscover(callCtx, cli, interactionmcp.DiscoverInput{})
	if err != nil {
		return err
	}
	if err := verifyDiscoverMatchesSession(disc, snap); err != nil {
		return err
	}

	// 3. 同一目标绑定 MCP 会话下消费只读套件流程/规则上下文（不修改工程、不自动审批）。
	var suiteCtx *GoalL3SuiteContext
	if toolSet[suitemcp.ToolCodingWorkflow] && snap.SuiteID == uiprotocol.SuiteCodingID {
		if sc, sErr := callMCPCodingWorkflowContext(callCtx, cli, snap, l.manager.now()); sErr == nil {
			suiteCtx = &sc
		}
	} else if toolSet[suitemcp.ToolPresalesRules] && snap.SuiteID == uiprotocol.SuiteCustomerServiceID {
		if sc, sErr := callMCPPresalesRulesContext(callCtx, cli, snap, l.manager.now()); sErr == nil {
			suiteCtx = &sc
		}
	}

	l.publishSnapshot(func(s *GoalL3MCPContext) {
		s.Status = GoalL3MCPActive
		s.BackendInstanceID = snap.BackendInstanceID
		s.WorkspaceID = snap.WorkspaceID
		s.GoalID = snap.GoalID
		s.GoalRevision = snap.GoalRevision
		s.SuiteID = snap.SuiteID
		s.SuiteRevision = snap.SuiteRevision
		s.TaskID = sess.taskID
		s.RunID = snap.RunID
		s.StepID = snap.StepID
		s.Purpose = snap.Purpose
		s.Transport = snap.Transport
		s.LeaseID = snap.LeaseID
		s.BoundGrantID = sess.boundGrantID
		s.ProposalEligible = disc.ProposalEligible && snap.AllowPropose
		s.ReceiptEligible = disc.ReceiptEligible && snap.AllowReceipt
		s.RequiresUserConfirm = disc.RequiresUserConfirm
		s.DiscoveredTools = tools
		discCopy := disc
		s.Discovery = &discCopy
		if suiteCtx != nil {
			scCopy := *suiteCtx
			s.SuiteContext = &scCopy
			s.SuiteContextCalls++
		}
		s.Gaps = slices.Clone(disc.Gaps)
		if len(demand.demandReasons) > 0 {
			s.DemandReasons = slices.Clone(demand.demandReasons)
		}
		if len(demand.activeGrants) > 0 {
			s.ActiveGrants = demand.activeGrants
		}
		s.LastError = ""
		s.CloseReason = ""
		s.DiscoveryCalls++
		s.LastSyncAt = l.manager.now()
	})
	return nil
}

func (l *goalInteractionMCPL3) consumeSingleReceiptLocked(
	ctx context.Context,
	sess *GoalInteractionMCPSession,
	cli *mcp.ClientSession,
	receiptID string,
) (GoalL3ReceiptEvidence, error) {
	rid := strings.TrimSpace(receiptID)
	if rid == "" {
		return GoalL3ReceiptEvidence{}, errors.New("回执编号 receipt_id 不能为空")
	}
	snap := sess.Snapshot()
	res, err := cli.CallTool(ctx, &mcp.CallToolParams{
		Name:      interactionmcp.ToolReceipt,
		Arguments: interactionmcp.ReceiptInput{ReceiptID: rid},
	})
	if err != nil {
		return GoalL3ReceiptEvidence{}, fmt.Errorf("通过 MCP 查询脱敏回执失败：%w", err)
	}
	if res == nil || res.IsError {
		return GoalL3ReceiptEvidence{}, fmt.Errorf("MCP 查询回执返回错误：%s", extractMCPToolErrorText(res))
	}
	var out interactionmcp.ReceiptOutput
	if err := decodeMCPToolTextJSON(res, &out); err != nil {
		return GoalL3ReceiptEvidence{}, fmt.Errorf("解析 MCP 回执失败：%w", err)
	}
	if strings.TrimSpace(out.GoalID) != snap.GoalID {
		return GoalL3ReceiptEvidence{}, errors.New("安全拦截：MCP 回执所属目标与当前绑定目标不一致")
	}
	if !out.Redacted {
		return GoalL3ReceiptEvidence{}, errors.New("安全拦截：MCP 回执未标记为已脱敏视图")
	}

	ev := GoalL3ReceiptEvidence{
		ReceiptID:        out.ReceiptID,
		ProposalID:       out.ProposalID,
		GoalID:           out.GoalID,
		GoalRevision:     out.GoalRevision,
		RunID:            out.RunID,
		StepID:           out.StepID,
		DriverID:         out.DriverID,
		DriverVersion:    out.DriverVersion,
		Action:           out.Action,
		Status:           out.Status,
		EffectStatus:     out.EffectStatus,
		StopState:        out.StopState,
		StopReason:       out.StopReason,
		NeedsReconcile:   out.NeedsReconcile,
		RollbackPromised: out.RollbackPromised,
		Summary:          out.Summary,
		ErrorCode:        out.ErrorCode,
		EvidenceIDs:      slices.Clone(out.EvidenceIDs),
		Assertions:       slices.Clone(out.Assertions),
		Redacted:         out.Redacted,
		ConsumedAt:       l.manager.now(),
	}

	l.publishSnapshot(func(s *GoalL3MCPContext) {
		if s.ConsumedReceipts == nil {
			s.ConsumedReceipts = make(map[string]GoalL3ReceiptEvidence)
		}
		s.ConsumedReceipts[ev.ReceiptID] = ev
		s.ReceiptCalls++
		s.LastSyncAt = ev.ConsumedAt
	})
	return ev, nil
}

// --- 阶段需求评估与显式 L3 消费操作 ---

func assessGoalStageDemand(
	binding *startedGoalBinding,
	goal uiprotocol.BoardGoal,
	task *uiprotocol.TaskDetailOut,
	iget uiprotocol.InteractionGetOut,
	consumedReceipts map[string]GoalL3ReceiptEvidence,
	revokedGrants map[string]struct{},
	now time.Time,
) l3StageDemand {
	out := l3StageDemand{
		goal:   goal,
		runID:  binding.runID,
		stepID: binding.stepID,
	}

	// 从实时任务/目标补充最新 runID 与 stepID。
	if task != nil {
		if len(task.Runs) > 0 {
			if rid := strings.TrimSpace(task.Runs[len(task.Runs)-1].Run); rid != "" {
				out.runID = rid
			}
		}
		if task.CodingSOP != nil {
			for _, node := range task.CodingSOP.Nodes {
				if isActiveCodingSOPNodeStatus(node.Status) && strings.TrimSpace(node.ID) != "" {
					out.stepID = strings.TrimSpace(node.ID)
					break
				}
			}
			if out.stepID == "" && strings.TrimSpace(task.CodingSOP.NextNodeID) != "" {
				out.stepID = strings.TrimSpace(task.CodingSOP.NextNodeID)
			}
		}
		if out.stepID == "" && strings.TrimSpace(task.Stage) != "" && !isTerminalTaskStage(task.Stage) {
			out.stepID = "stage:" + strings.TrimSpace(task.Stage)
		}
	} else if out.runID == "" {
		for i := len(goal.Runs) - 1; i >= 0; i-- {
			r := goal.Runs[i]
			if r.FinishedAt != nil || isTerminalOrPausedRunStatus(r.Status) {
				continue
			}
			if rid := strings.TrimSpace(r.RunID); rid != "" {
				out.runID = rid
				if out.stepID == "" {
					out.stepID = strings.TrimSpace(r.InvocationID)
				}
				break
			}
		}
	}

	enabledDrivers := make(map[string]bool, len(iget.Drivers))
	for _, d := range iget.Drivers {
		enabledDrivers[strings.TrimSpace(d.ID)] = d.Enabled
	}

	// 1. 收集当前目标实时有效的人工 Grant。
	var chosenGrant *uiprotocol.InteractionGrant
	for i := range iget.Grants {
		g := iget.Grants[i]
		if g.Status == "revoked" || g.RevokedAt != nil {
			out.revokedGrantSeen = true
			continue
		}
		if g.GoalID != goal.ID || g.GoalRevision != goal.Revision || g.Status != "active" || len(g.Scopes) == 0 {
			continue
		}
		if !g.ExpiresAt.IsZero() && !now.Before(g.ExpiresAt) {
			continue
		}
		drvID := strings.TrimSpace(g.DriverID)
		if !enabledDrivers[drvID] {
			continue
		}
		out.activeGrants = append(out.activeGrants, GoalL3GrantSummary{
			GrantID:   g.GrantID,
			DriverID:  drvID,
			Scopes:    slices.Clone(g.Scopes),
			ExpiresAt: g.ExpiresAt,
		})
		if _, wasRevoked := revokedGrants[g.GrantID]; !wasRevoked {
			gCopy := g
			chosenGrant = &gCopy
		}
	}

	// 2. 检查是否有需要消费或状态变化的目标执行回执。
	for _, r := range iget.Receipts {
		rid := strings.TrimSpace(r.ReceiptID)
		if rid == "" {
			continue
		}
		prev, ok := consumedReceipts[rid]
		if !ok || string(prev.Status) != strings.TrimSpace(r.Status) {
			out.receiptIDs = append(out.receiptIDs, rid)
		}
	}

	// 3. 优先级：有效人工授权（Propose）> 待消费执行回执（Receipt）> 阶段工具发现（Discover）。
	if chosenGrant != nil && out.runID != "" && out.stepID != "" {
		out.hasDemand = true
		out.purpose = backendlaunch.InteractionMCPPurposePropose
		out.boundGrantID = chosenGrant.GrantID
		out.allowedDrivers = []string{strings.TrimSpace(chosenGrant.DriverID)}
		out.proposalAuth = &GoalInteractionProposalAuth{
			Kind:      backendlaunch.InteractionAuthGrant,
			GrantID:   chosenGrant.GrantID,
			Reason:    "宿主 L3 检测到当前目标存在用户已确认的有效受控动作范围授权",
			ExpiresAt: chosenGrant.ExpiresAt,
		}
		out.demandReasons = append(out.demandReasons, "active_interaction_grant")
		if len(out.receiptIDs) > 0 {
			out.demandReasons = append(out.demandReasons, "goal_interaction_receipts")
		}
		return out
	}

	if len(out.receiptIDs) > 0 {
		out.hasDemand = true
		out.purpose = backendlaunch.InteractionMCPPurposeReceipt
		out.demandReasons = append(out.demandReasons, "goal_interaction_receipts")
		return out
	}

	if len(iget.Drivers) > 0 {
		out.demandReasons = append(out.demandReasons, "registered_interaction_drivers")
	}
	if len(iget.Proposals) > 0 {
		out.demandReasons = append(out.demandReasons, "goal_interaction_proposals")
	}
	if goalNeedsInteractiveToolDiscovery(binding.stageHint, goal) {
		out.demandReasons = append(out.demandReasons, "goal_stage_requires_interaction_discovery")
	}
	if len(out.demandReasons) > 0 {
		out.hasDemand = true
		out.purpose = backendlaunch.InteractionMCPPurposeDiscover
	}
	return out
}

var interactiveGoalDemandTerms = []string{
	"浏览器", "网页", "页面", "界面", "桌面", "窗口", "按钮", "点击", "输入", "截图",
	"交互", "商品卡", "草稿窗口", "受控工具", "受控动作",
	"browser", "desktop", "window", "webpage", "screenshot", "interaction", "mcp",
}

func goalNeedsInteractiveToolDiscovery(hint GoalL3StageHint, goal uiprotocol.BoardGoal) bool {
	parts := make([]string, 0, 4+len(hint.Constraints)+len(hint.Acceptance)+len(goal.Constraints)+len(goal.Acceptance))
	parts = append(parts, hint.Title, hint.Objective, goal.Title, goal.Objective)
	parts = append(parts, hint.Constraints...)
	parts = append(parts, hint.Acceptance...)
	parts = append(parts, goal.Constraints...)
	parts = append(parts, goal.Acceptance...)
	joined := strings.ToLower(strings.Join(parts, "\n"))
	for _, term := range interactiveGoalDemandTerms {
		if strings.Contains(joined, term) {
			return true
		}
	}
	return false
}

// selectToolFromContext 基于已真实发现的 MCP 工具与驱动视图执行确定性 L3 工具选择（确认前零执行）。
func selectToolFromContext(ctx GoalL3MCPContext, req GoalL3ToolSelectionRequest) GoalL3ToolSelectionResult {
	res := GoalL3ToolSelectionResult{
		Action:              req.Action,
		RequiresUserConfirm: true,
	}
	if strings.TrimSpace(string(req.Action)) == "" {
		res.Reason = "缺少动作类型 action，无法执行 L3 工具选择"
		return res
	}
	switch ctx.Status {
	case GoalL3MCPIdle:
		res.Reason = "当前处于普通对话或尚未启动持久目标，未加载受控动作 MCP"
		res.BlockingGaps = []interactionmcp.DiscoveryGap{{Code: "no_active_goal", Summary: res.Reason}}
		return res
	case GoalL3MCPUnavailable:
		res.Reason = "当前环境缺少可用 teda-mcp 或受控桥接未就绪"
		res.BlockingGaps = slices.Clone(ctx.Gaps)
		if len(res.BlockingGaps) == 0 {
			res.BlockingGaps = []interactionmcp.DiscoveryGap{{Code: "mcp_unavailable", Summary: res.Reason}}
		}
		return res
	case GoalL3MCPRevoked:
		res.Reason = "当前目标的受控动作授权已撤回或驱动已停用，需重新确认授权"
		res.BlockingGaps = []interactionmcp.DiscoveryGap{{Code: "authorization_revoked", Summary: res.Reason}}
		return res
	case GoalL3MCPClosed:
		res.Reason = "当前目标的受控动作 MCP 会话已随目标结束/切换/断开而回收"
		res.BlockingGaps = []interactionmcp.DiscoveryGap{{Code: "session_closed", Summary: res.Reason}}
		return res
	}
	if ctx.Discovery == nil {
		res.Reason = "尚未完成 MCP 受控动作发现，请先等待或执行只读发现"
		res.BlockingGaps = []interactionmcp.DiscoveryGap{{Code: "discovery_pending", Summary: res.Reason}}
		return res
	}

	// 1. 校验动作位于 MCP 返回的封闭动作清单内。
	var spec *interactionmcp.ActionSpec
	for i := range ctx.Discovery.AllowedActions {
		if ctx.Discovery.AllowedActions[i].Action == req.Action {
			cp := ctx.Discovery.AllowedActions[i]
			spec = &cp
			break
		}
	}
	if spec == nil {
		res.Reason = fmt.Sprintf("动作 %q 不在 MCP 封闭动作清单内，已拒绝", safeText(string(req.Action)))
		res.BlockingGaps = []interactionmcp.DiscoveryGap{{Code: "action_not_allowed", Summary: res.Reason}}
		return res
	}
	res.RequiredScope = spec.RequiredScope
	res.SideEffectLevel = spec.SideEffectLevel

	hasProposeTool := slices.ContainsFunc(ctx.DiscoveredTools, func(t GoalL3MCPToolInfo) bool {
		return t.Name == interactionmcp.ToolPropose
	})
	if !hasProposeTool {
		res.Reason = "当前 MCP 工具清单未暴露受控提案工具 " + interactionmcp.ToolPropose
		res.BlockingGaps = []interactionmcp.DiscoveryGap{{Code: "tool_missing", Summary: res.Reason}}
		return res
	}

	// 2. 在 MCP 发现的实时驱动视图中筛选匹配且就绪的驱动。
	wantID := strings.TrimSpace(req.DriverID)
	wantKind := req.DriverKind
	var matched *interactionmcp.DriverView
	for i := range ctx.Discovery.Drivers {
		d := ctx.Discovery.Drivers[i]
		if wantID != "" && d.ID != wantID {
			continue
		}
		if wantKind != "" && d.Kind != wantKind {
			continue
		}
		if !d.Ready || !d.Enabled || !d.Available {
			continue
		}
		if !slices.Contains(d.Actions, req.Action) || !slices.Contains(d.Scopes, spec.RequiredScope) {
			continue
		}
		cp := d
		matched = &cp
		break
	}
	if matched == nil {
		res.BlockingGaps = slices.Clone(ctx.Gaps)
		if ctx.Discovery.TotalDrivers == 0 {
			res.Reason = "当前未安装任何受控动作驱动（仅可查看协议说明与缺口）"
		} else {
			res.Reason = fmt.Sprintf("未在已发现的就绪驱动中找到支持动作 %s 的候选驱动", safeText(string(req.Action)))
		}
		return res
	}

	res.Selected = true
	res.MCPToolName = interactionmcp.ToolPropose
	res.DriverID = matched.ID
	res.DriverKind = matched.Kind
	res.DriverVersion = matched.Version
	res.BoundGrantID = ctx.BoundGrantID

	// 3. 检查是否已获得人工授权并具备实时提案资格（即使可提案，确认前仍零执行）。
	if ctx.ProposalEligible {
		if ctx.BoundGrantID != "" {
			for _, g := range ctx.ActiveGrants {
				if g.GrantID == ctx.BoundGrantID && g.DriverID == matched.ID && slices.Contains(g.Scopes, string(spec.RequiredScope)) {
					res.CanProposeNow = true
					break
				}
			}
			if !res.CanProposeNow {
				res.BlockingGaps = append(res.BlockingGaps, interactionmcp.DiscoveryGap{
					Code:    "scope_not_granted",
					Summary: fmt.Sprintf("当前有效授权未包含驱动 %s 所需的 %s 作用域，需人工补充授权", safeText(matched.ID), safeText(string(spec.RequiredScope))),
				})
				res.Reason = "驱动已就绪，但尚缺对应作用域授权；需人工确认授权后再提案"
				return res
			}
		} else {
			res.CanProposeNow = true
		}
		res.Reason = fmt.Sprintf("已通过 MCP 选定驱动 %s v%s 执行动作 %s 的结构化提案（待人工单次批准后方可执行）",
			safeText(matched.ID), safeText(matched.Version), safeText(string(req.Action)))
		return res
	}

	res.CanProposeNow = false
	res.BlockingGaps = append(res.BlockingGaps, interactionmcp.DiscoveryGap{
		Code:    "proposal_not_authorized",
		Summary: "当前通道为只读发现模式，需用户授予目标受控动作范围权限后方可提交待审提案",
	})
	res.Reason = fmt.Sprintf("已通过 MCP 发现就绪驱动 %s v%s，当前仅开放只读发现，等待人工授权后方可提案",
		safeText(matched.ID), safeText(matched.Version))
	return res
}

func (l *goalInteractionMCPL3) discoverViaMCP(ctx context.Context, req GoalL3DiscoverRequest) (GoalL3MCPContext, error) {
	if l == nil || l.manager == nil {
		return GoalL3MCPContext{}, errors.New("宿主 L3 MCP 消费器未初始化")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return GoalL3MCPContext{}, err
	}

	l.callMu.Lock()
	defer l.callMu.Unlock()

	l.mu.Lock()
	myGen := l.coordGen.Load()
	curSess := l.liveSession
	curCli := l.liveMCPClient
	l.mu.Unlock()

	targetGoalID := strings.TrimSpace(req.GoalID)
	targetGoalRev := req.ExpectedGoalRevision
	if targetGoalID == "" {
		l.manager.mu.Lock()
		if l.manager.activeStarted != nil {
			targetGoalID = l.manager.activeStarted.goalID
			if targetGoalRev == 0 {
				targetGoalRev = l.manager.activeStarted.goalRevision
			}
		}
		l.manager.mu.Unlock()
	}

	purpose := backendlaunch.InteractionMCPPurposeDiscover
	if req.ProposalAuth != nil {
		purpose = backendlaunch.InteractionMCPPurposePropose
	}

	reuse := false
	if curSess != nil && !curSess.Closed() && curCli != nil {
		snap := curSess.Snapshot()
		sameGoal := (targetGoalID == "" || snap.GoalID == targetGoalID) &&
			(req.ExpectedGoalRevision == 0 || snap.GoalRevision == req.ExpectedGoalRevision)
		sameTransport := req.Transport == "" || snap.Transport == req.Transport
		driversOK := len(req.AllowedDrivers) == 0
		if !driversOK {
			driversOK = len(snap.AllowedDrivers) == 0
			if !driversOK {
				driversOK = true
				for _, d := range req.AllowedDrivers {
					if !slices.Contains(snap.AllowedDrivers, strings.TrimSpace(d)) {
						driversOK = false
						break
					}
				}
			}
		}
		purposeOK := true
		if purpose == backendlaunch.InteractionMCPPurposePropose {
			sameAuth := req.ProposalAuth.Kind != backendlaunch.InteractionAuthGrant ||
				curSess.boundGrantID == strings.TrimSpace(req.ProposalAuth.GrantID)
			purposeOK = snap.AllowPropose && sameAuth
		}
		if sameGoal && sameTransport && driversOK && purposeOK {
			reuse = true
		}
	}

	if !reuse {
		sess, cli, err := l.openAndConnectLocked(ctx, myGen, GoalInteractionMCPRequest{
			GoalID:               targetGoalID,
			ExpectedGoalRevision: req.ExpectedGoalRevision,
			RunID:                strings.TrimSpace(req.RunID),
			StepID:               strings.TrimSpace(req.StepID),
			Purpose:              purpose,
			ProposalAuth:         req.ProposalAuth,
			Transport:            req.Transport,
			AllowedDrivers:       req.AllowedDrivers,
		})
		if err != nil {
			l.publishUnavailableLocked(targetGoalID, targetGoalRev, err)
			return l.snapshot(), err
		}
		curSess = sess
		curCli = cli
	}

	activeGrants := l.fetchLiveActiveGrants(ctx, curSess)
	curSnap := l.snapshot()
	needFullConsume := !reuse || curSnap.Discovery == nil || len(curSnap.DiscoveredTools) == 0 ||
		(strings.TrimSpace(req.DriverKind) == "" && strings.TrimSpace(req.DriverID) == "")
	if needFullConsume {
		if err := l.consumeDiscoveryAndSuiteContextLocked(ctx, curSess, curCli, l3StageDemand{
			demandReasons: []string{"explicit_l3_discover"},
			activeGrants:  activeGrants,
		}); err != nil {
			l.publishUnavailableLocked(targetGoalID, targetGoalRev, err)
			return l.snapshot(), err
		}
		if strings.TrimSpace(req.DriverKind) == "" && strings.TrimSpace(req.DriverID) == "" {
			return l.snapshot(), nil
		}
	}

	callCtx, cancel := context.WithTimeout(ctx, l3MCPCallTimeout)
	defer cancel()
	disc, err := callMCPDiscover(callCtx, curCli, interactionmcp.DiscoverInput{
		DriverKind: strings.TrimSpace(req.DriverKind),
		DriverID:   strings.TrimSpace(req.DriverID),
	})
	if err != nil {
		l.publishUnavailableLocked(targetGoalID, targetGoalRev, err)
		return l.snapshot(), err
	}
	if err := verifyDiscoverMatchesSession(disc, curSess.Snapshot()); err != nil {
		return l.snapshot(), err
	}
	snap := l.publishSnapshot(func(s *GoalL3MCPContext) {
		discCopy := disc
		s.Discovery = &discCopy
		s.Gaps = slices.Clone(disc.Gaps)
		if len(activeGrants) > 0 {
			s.ActiveGrants = activeGrants
		}
		s.DiscoveryCalls++
		s.LastSyncAt = l.manager.now()
	})
	return snap, nil
}

func (l *goalInteractionMCPL3) publishUnavailableLocked(goalID string, goalRev uint64, err error) {
	if err == nil {
		return
	}
	errText := redactSafeText(err.Error())
	l.publishSnapshot(func(s *GoalL3MCPContext) {
		s.Status = GoalL3MCPUnavailable
		if strings.TrimSpace(goalID) != "" {
			s.GoalID = strings.TrimSpace(goalID)
		}
		if goalRev > 0 {
			s.GoalRevision = goalRev
		}
		s.ProposalEligible = false
		s.LastError = errText
		s.Gaps = []interactionmcp.DiscoveryGap{{
			Code:    "mcp_unavailable",
			Summary: "受控动作 MCP 通道不可用：" + errText,
		}}
		s.LastSyncAt = l.manager.now()
		s.SyncCount++
	})
}

func (l *goalInteractionMCPL3) fetchLiveActiveGrants(ctx context.Context, sess *GoalInteractionMCPSession) []GoalL3GrantSummary {
	if l == nil || l.manager == nil || sess == nil {
		return nil
	}
	snap := sess.Snapshot()
	if snap.GoalID == "" || snap.GoalRevision == 0 {
		return nil
	}
	l.manager.mu.Lock()
	started := l.manager.activeStarted
	baseClient := l.manager.baseClient
	l.manager.mu.Unlock()
	cli := baseClient
	if started != nil && started.client != nil && (started.goalID == "" || started.goalID == snap.GoalID) {
		cli = started.client
	}
	if cli == nil {
		return nil
	}
	qCtx, cancel := context.WithTimeout(ctx, l3MCPBackendQueryTimeout)
	defer cancel()
	iget, err := cli.InteractionGet(qCtx, uiprotocol.InteractionGetArgs{
		ExpectedWorkspaceID:  snap.WorkspaceID,
		GoalID:               snap.GoalID,
		ExpectedGoalRevision: snap.GoalRevision,
	})
	if err != nil {
		return nil
	}
	enabledDrivers := make(map[string]bool, len(iget.Drivers))
	for _, d := range iget.Drivers {
		enabledDrivers[strings.TrimSpace(d.ID)] = d.Enabled
	}
	now := l.manager.now()
	out := make([]GoalL3GrantSummary, 0, len(iget.Grants))
	for _, g := range iget.Grants {
		if g.Status != "active" || g.RevokedAt != nil || g.GoalID != snap.GoalID || g.GoalRevision != snap.GoalRevision || len(g.Scopes) == 0 {
			continue
		}
		if !g.ExpiresAt.IsZero() && !now.Before(g.ExpiresAt) {
			continue
		}
		drvID := strings.TrimSpace(g.DriverID)
		if len(enabledDrivers) > 0 && !enabledDrivers[drvID] {
			continue
		}
		out = append(out, GoalL3GrantSummary{
			GrantID:   g.GrantID,
			DriverID:  drvID,
			Scopes:    slices.Clone(g.Scopes),
			ExpiresAt: g.ExpiresAt,
		})
	}
	return out
}

func (l *goalInteractionMCPL3) proposeViaMCP(ctx context.Context, req GoalL3ProposeRequest) (interactionmcp.ProposeOutput, error) {
	if l == nil || l.manager == nil {
		return interactionmcp.ProposeOutput{}, errors.New("宿主 L3 MCP 消费器未初始化")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return interactionmcp.ProposeOutput{}, err
	}
	drvID := strings.TrimSpace(req.Input.DriverID)
	if drvID == "" {
		return interactionmcp.ProposeOutput{}, errors.New("提交受控动作提案必须指定已发现的 driver_id")
	}

	l.callMu.Lock()
	defer l.callMu.Unlock()

	l.mu.Lock()
	myGen := l.coordGen.Load()
	curSess := l.liveSession
	curCli := l.liveMCPClient
	l.mu.Unlock()

	targetGoalID := strings.TrimSpace(req.GoalID)
	if targetGoalID == "" {
		l.manager.mu.Lock()
		if l.manager.activeStarted != nil {
			targetGoalID = l.manager.activeStarted.goalID
		}
		l.manager.mu.Unlock()
	}

	canReuseLive := false
	if curSess != nil && !curSess.Closed() && curCli != nil {
		snap := curSess.Snapshot()
		sameGoal := (targetGoalID == "" || snap.GoalID == targetGoalID) &&
			(req.ExpectedGoalRevision == 0 || snap.GoalRevision == req.ExpectedGoalRevision)
		sameTransport := req.Transport == "" || snap.Transport == req.Transport
		driverCovered := len(snap.AllowedDrivers) == 0 || slices.Contains(snap.AllowedDrivers, drvID)
		sameAuth := req.ProposalAuth == nil ||
			(req.ProposalAuth.Kind == backendlaunch.InteractionAuthGrant && curSess.boundGrantID == strings.TrimSpace(req.ProposalAuth.GrantID))
		if snap.AllowPropose && sameGoal && sameTransport && driverCovered && sameAuth {
			canReuseLive = true
		}
	}

	if !canReuseLive {
		if req.ProposalAuth == nil {
			return interactionmcp.ProposeOutput{}, errors.New("当前受控动作 MCP 会话未获得提案授权：须先由用户确认授予范围权限或提供受信授权证明，确认前零执行")
		}
		sess, cli, err := l.openAndConnectLocked(ctx, myGen, GoalInteractionMCPRequest{
			GoalID:               targetGoalID,
			ExpectedGoalRevision: req.ExpectedGoalRevision,
			RunID:                strings.TrimSpace(req.RunID),
			StepID:               strings.TrimSpace(req.StepID),
			Purpose:              backendlaunch.InteractionMCPPurposePropose,
			ProposalAuth:         req.ProposalAuth,
			AllowedDrivers:       []string{drvID},
			Transport:            req.Transport,
		})
		if err != nil {
			l.publishUnavailableLocked(targetGoalID, req.ExpectedGoalRevision, err)
			return interactionmcp.ProposeOutput{}, err
		}
		curSess = sess
		curCli = cli
		if err := l.consumeDiscoveryAndSuiteContextLocked(ctx, curSess, curCli, l3StageDemand{
			demandReasons: []string{"authorized_l3_propose"},
			activeGrants:  l.fetchLiveActiveGrants(ctx, curSess),
		}); err != nil {
			l.publishUnavailableLocked(targetGoalID, req.ExpectedGoalRevision, err)
			return interactionmcp.ProposeOutput{}, err
		}
	}

	callCtx, cancel := context.WithTimeout(ctx, l3MCPCallTimeout)
	defer cancel()
	res, err := curCli.CallTool(callCtx, &mcp.CallToolParams{
		Name:      interactionmcp.ToolPropose,
		Arguments: req.Input,
	})
	if err != nil {
		return interactionmcp.ProposeOutput{}, fmt.Errorf("经真实 MCP 提交受控动作提案失败：%w", err)
	}
	if res == nil || res.IsError {
		return interactionmcp.ProposeOutput{}, fmt.Errorf("受控动作提案被 MCP 拒绝：%s", extractMCPToolErrorText(res))
	}
	var out interactionmcp.ProposeOutput
	if err := decodeMCPToolTextJSON(res, &out); err != nil {
		return interactionmcp.ProposeOutput{}, fmt.Errorf("解析 MCP 提案回执失败：%w", err)
	}
	snap := curSess.Snapshot()
	if strings.TrimSpace(out.GoalID) != snap.GoalID {
		return interactionmcp.ProposeOutput{}, errors.New("安全拦截：MCP 提案返回的目标标识与当前绑定目标不一致")
	}
	if !out.RequiresUserConfirm || out.DriverInvoked {
		return interactionmcp.ProposeOutput{}, errors.New("安全拦截：受控动作提案必须保持待人工确认且确认前零驱动调用")
	}

	l.publishSnapshot(func(s *GoalL3MCPContext) {
		s.ProposalCalls++
		s.LastSyncAt = l.manager.now()
	})
	return out, nil
}

func (l *goalInteractionMCPL3) consumeReceiptViaMCP(ctx context.Context, receiptID string) (GoalL3ReceiptEvidence, error) {
	if l == nil || l.manager == nil {
		return GoalL3ReceiptEvidence{}, errors.New("宿主 L3 MCP 消费器未初始化")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return GoalL3ReceiptEvidence{}, err
	}
	rid := strings.TrimSpace(receiptID)
	if rid == "" {
		return GoalL3ReceiptEvidence{}, errors.New("回执编号 receipt_id 不能为空")
	}

	l.callMu.Lock()
	defer l.callMu.Unlock()

	l.mu.Lock()
	myGen := l.coordGen.Load()
	curSess := l.liveSession
	curCli := l.liveMCPClient
	l.mu.Unlock()

	if curSess == nil || curSess.Closed() || curCli == nil || !curSess.Snapshot().AllowReceipt {
		l.manager.mu.Lock()
		transport := l.manager.opts.Transport
		l.manager.mu.Unlock()
		sess, cli, err := l.openAndConnectLocked(ctx, myGen, GoalInteractionMCPRequest{
			Purpose:   backendlaunch.InteractionMCPPurposeReceipt,
			Transport: transport,
		})
		if err != nil {
			return GoalL3ReceiptEvidence{}, err
		}
		curSess = sess
		curCli = cli
		if err := l.consumeDiscoveryAndSuiteContextLocked(ctx, curSess, curCli, l3StageDemand{
			demandReasons: []string{"goal_interaction_receipts"},
		}); err != nil {
			return GoalL3ReceiptEvidence{}, err
		}
	}

	callCtx, cancel := context.WithTimeout(ctx, l3MCPCallTimeout)
	defer cancel()
	return l.consumeSingleReceiptLocked(callCtx, curSess, curCli, rid)
}

// --- MCP 协议调用与解码辅助函数 ---

func callMCPDiscover(ctx context.Context, cli *mcp.ClientSession, input interactionmcp.DiscoverInput) (interactionmcp.DiscoverOutput, error) {
	res, err := cli.CallTool(ctx, &mcp.CallToolParams{
		Name:      interactionmcp.ToolDiscover,
		Arguments: input,
	})
	if err != nil {
		return interactionmcp.DiscoverOutput{}, fmt.Errorf("调用 MCP %s 失败：%w", interactionmcp.ToolDiscover, err)
	}
	if res == nil || res.IsError {
		return interactionmcp.DiscoverOutput{}, fmt.Errorf("MCP %s 返回错误：%s", interactionmcp.ToolDiscover, extractMCPToolErrorText(res))
	}
	var out interactionmcp.DiscoverOutput
	if err := decodeMCPToolTextJSON(res, &out); err != nil {
		return interactionmcp.DiscoverOutput{}, fmt.Errorf("解析 MCP %s 输出失败：%w", interactionmcp.ToolDiscover, err)
	}
	return out, nil
}

func verifyDiscoverMatchesSession(disc interactionmcp.DiscoverOutput, snap backendlaunch.InteractionMCPMetadata) error {
	if strings.TrimSpace(disc.GoalID) != snap.GoalID {
		return errors.New("安全拦截：MCP 发现结果的目标标识与当前绑定目标不一致")
	}
	if wantRev := strconv.FormatUint(snap.GoalRevision, 10); strings.TrimSpace(disc.GoalRevision) != "" && strings.TrimSpace(disc.GoalRevision) != wantRev {
		return errors.New("安全拦截：MCP 发现结果的目标修订与当前绑定修订不一致")
	}
	if !disc.RequiresUserConfirm {
		return errors.New("安全拦截：MCP 发现结果未声明人工确认边界")
	}
	if disc.CallerRole != interaction.CallerTool {
		return errors.New("安全拦截：MCP 发现结果调用方角色非 tool")
	}
	return nil
}

func callMCPCodingWorkflowContext(
	ctx context.Context,
	cli *mcp.ClientSession,
	snap backendlaunch.InteractionMCPMetadata,
	now time.Time,
) (GoalL3SuiteContext, error) {
	res, err := cli.CallTool(ctx, &mcp.CallToolParams{
		Name:      suitemcp.ToolCodingWorkflow,
		Arguments: map[string]any{"phase": "all"},
	})
	if err != nil || res == nil || res.IsError {
		return GoalL3SuiteContext{}, errors.New("读取编码套件只读流程上下文失败")
	}
	var raw struct {
		GoalID         string `json:"goal_id"`
		GoalRevision   uint64 `json:"goal_revision"`
		SuiteID        string `json:"suite_id"`
		SuiteRevision  string `json:"suite_revision"`
		ArtifactType   string `json:"artifact_type"`
		ManifestDigest string `json:"manifest_digest"`
		ReadOnly       bool   `json:"read_only"`
		AutoApprove    bool   `json:"auto_approve"`
		ExecuteGraph   *struct {
			SOPID     string `json:"sop_id"`
			StepCount int    `json:"step_count"`
		} `json:"execute_graph"`
		VerifyGraph *struct {
			SOPID     string `json:"sop_id"`
			StepCount int    `json:"step_count"`
		} `json:"verify_graph"`
	}
	if err := decodeMCPToolTextJSON(res, &raw); err != nil {
		return GoalL3SuiteContext{}, err
	}
	if raw.GoalID != snap.GoalID || raw.GoalRevision != snap.GoalRevision || !raw.ReadOnly || raw.AutoApprove {
		return GoalL3SuiteContext{}, errors.New("编码套件只读上下文绑定核验未通过")
	}
	execSteps, verifySteps := 0, 0
	if raw.ExecuteGraph != nil {
		execSteps = raw.ExecuteGraph.StepCount
	}
	if raw.VerifyGraph != nil {
		verifySteps = raw.VerifyGraph.StepCount
	}
	return GoalL3SuiteContext{
		ToolName:       suitemcp.ToolCodingWorkflow,
		SuiteID:        raw.SuiteID,
		SuiteRevision:  raw.SuiteRevision,
		GoalID:         raw.GoalID,
		GoalRevision:   raw.GoalRevision,
		ArtifactType:   raw.ArtifactType,
		ManifestDigest: raw.ManifestDigest,
		ExecuteSteps:   execSteps,
		VerifySteps:    verifySteps,
		Summary:        fmt.Sprintf("编码只读图：执行节点 %d、验收节点 %d，产物 %s（非自动审批）", execSteps, verifySteps, safeText(raw.ArtifactType)),
		FetchedAt:      now,
	}, nil
}

func callMCPPresalesRulesContext(
	ctx context.Context,
	cli *mcp.ClientSession,
	snap backendlaunch.InteractionMCPMetadata,
	now time.Time,
) (GoalL3SuiteContext, error) {
	res, err := cli.CallTool(ctx, &mcp.CallToolParams{
		Name:      suitemcp.ToolPresalesRules,
		Arguments: map[string]any{},
	})
	if err != nil || res == nil || res.IsError {
		return GoalL3SuiteContext{}, errors.New("读取售前客服套件只读规则上下文失败")
	}
	var raw struct {
		GoalID         string `json:"goal_id"`
		GoalRevision   uint64 `json:"goal_revision"`
		SuiteID        string `json:"suite_id"`
		SuiteRevision  string `json:"suite_revision"`
		ArtifactType   string `json:"artifact_type"`
		ManifestDigest string `json:"manifest_digest"`
		ReadOnly       bool   `json:"read_only"`
	}
	if err := decodeMCPToolTextJSON(res, &raw); err != nil {
		return GoalL3SuiteContext{}, err
	}
	if raw.GoalID != snap.GoalID || raw.GoalRevision != snap.GoalRevision || !raw.ReadOnly {
		return GoalL3SuiteContext{}, errors.New("售前客服套件只读上下文绑定核验未通过")
	}
	return GoalL3SuiteContext{
		ToolName:       suitemcp.ToolPresalesRules,
		SuiteID:        raw.SuiteID,
		SuiteRevision:  raw.SuiteRevision,
		GoalID:         raw.GoalID,
		GoalRevision:   raw.GoalRevision,
		ArtifactType:   raw.ArtifactType,
		ManifestDigest: raw.ManifestDigest,
		Summary:        fmt.Sprintf("售前客服只读规则（产物 %s，禁发禁下单）", safeText(raw.ArtifactType)),
		FetchedAt:      now,
	}, nil
}

func decodeMCPToolTextJSON(res *mcp.CallToolResult, dst any) error {
	if res == nil || len(res.Content) == 0 {
		return errors.New("MCP 工具返回空内容")
	}
	tc, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		return fmt.Errorf("MCP 工具返回了非文本内容 %T", res.Content[0])
	}
	if err := json.Unmarshal([]byte(tc.Text), dst); err != nil {
		return err
	}
	return nil
}

func redactSafeText(s string) string {
	return session.SafeText(session.Redact(s))
}

func extractMCPToolErrorText(res *mcp.CallToolResult) string {
	if res == nil || len(res.Content) == 0 {
		return "未知错误"
	}
	if tc, ok := res.Content[0].(*mcp.TextContent); ok {
		return redactSafeText(strings.TrimSpace(tc.Text))
	}
	return "MCP 返回非文本错误"
}
