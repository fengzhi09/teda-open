package main

// 默认对话/目标入口的受控动作 MCP 受信宿主能力（B14 T58）。
//
// 本文件为宿主内受信调用方（如套件工具执行器、目标运行协调器）提供受控动作 MCP 的
// 受信构造与生命周期监督能力，并直接接入 goalEntryHost 实际目标流程（Start、切换、退出、
// 父进程信号）。
//
// 安全边界：
//   - 不发明用户必须敲的新 CLI 命令，不改动默认顾问 prompt；
//   - 绝不向模型、MCP 工具或浏览器暴露授权（grant/approve）或租约签发接口；
//   - 启动前向真实后台核验 workspace/instance、持久 goal/revision、真实 run/step 与目的授权；
//   - 默认目的严格为只读发现（AllowPropose=false），提案能力必须附带经核验的受信授权
//     （实时有效 Grant 或本宿主已确认启动记录），且提案绝不自动批准或自动执行；
//   - 退出、父进程信号、目标结束、暂停、撤权、驱动停用、连接异常、实例变化、目标切换与启动失败
//     均立即停止本会话特定子进程、撤销服务端租约并删除私有临时凭据；重启不可恢复旧授权。

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"teda/internal/backendlaunch"
	"teda/internal/interactionbridge"
	"teda/internal/interactionmcp"
	"teda/internal/resourceapi"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

const (
	defaultInteractionMonitorInterval = 1 * time.Second
	interactionMonitorCallTimeout     = 5 * time.Second
	interactionTeardownTimeout        = 5 * time.Second
)

// GoalInteractionMCPHost 是面向宿主内受信工具调用方的受控动作 MCP 受信构造与监督接口。
// 后续套件执行器或运行协调器可通过本接口按需为当前活动持久目标构造受信 teda-mcp 通道；
// 本接口绝不暴露给模型或 MCP 工具，也不提供申请后台授权或自动批准的方法。
type GoalInteractionMCPHost interface {
	OpenInteractionMCP(ctx context.Context, req GoalInteractionMCPRequest) (*GoalInteractionMCPSession, error)
	ActiveInteractionMCP() *GoalInteractionMCPSession
	RevokeInteractionMCP(ctx context.Context, reason string) error
	RevokeGoalInteractionMCP(ctx context.Context, goalID, reason string) error
}

// GoalInteractionMCPOptions 配置受信受控动作 MCP 宿主的运行与隔离参数（供宿主装配与隔离测试使用）。
type GoalInteractionMCPOptions struct {
	// NativeConnectionPath 可选显式 0600 原生后台 connection.json 路径；
	// 为空时优先使用启动句柄中的 connection.json 或按当前可信启动目录解析受管共享后台的 0600 connection.json 并严格核对实例标识。
	NativeConnectionPath string
	// NativeBackendURL 与 NativeBackendToken 是可选显式回环后台连接凭据（用于 --backend URL / TEDA_BACKEND_URL 场景）；
	// NativeBackendInstanceID 将该显式连接绑定到最初握手固定的实例，避免跨实例误用。凭据绝不落盘、不进子进程环境、不进日志。
	NativeBackendURL        string
	NativeBackendToken      string
	NativeBackendInstanceID string
	// NativeClient 是受信当前进程已固定实例的私有回环后台客户端（用于默认自动启动的私有 teda-backend）；
	// 仅在宿主内存经 uiclient.Client.PostNativeBridgeJSON 签发与撤销窄桥接租约，原生令牌绝不透出、不复制、不落盘。
	NativeClient *uiclient.Client
	// RequireMCP 为 true 时（默认生产入口），确需调用的受控动作提案必须经真实 teda-mcp 完成发现、作用域核验与提案提交；
	// teda-mcp 缺失、不可用或拒绝时必须显式返回原因，绝不回退直调 ui.interaction.propose。
	RequireMCP bool
	// StateDir 可选显式目标簿与 builtins 状态根目录；为空时沿用与后台一致的默认路径。
	StateDir string
	// Binary 可选显式绝对路径的 teda-mcp；为空时检查 TEDA_MCP_BINARY 或同级 teda-mcp。
	Binary string
	// TempRoot 可选私有 0700 临时桥接目录父路径；为空时使用系统临时目录。
	TempRoot string
	// ExpectedWorkspaceID 可选显式固定工作空间标识（多工程配置场景下与后台对齐）。
	ExpectedWorkspaceID string
	// Transport 可选 L3 默认传输模式；为空时默认受信 stdio。
	Transport backendlaunch.InteractionMCPTransport
	// PollInterval 控制后台目标/授权状态看护轮询间隔；<=0 时取默认值 1s。
	PollInterval time.Duration
	// ReadyTimeout / StopTimeout / RevokeTimeout 为 0 时沿用 backendlaunch 默认值。
	ReadyTimeout  time.Duration
	StopTimeout   time.Duration
	RevokeTimeout time.Duration
	// OnL3ContextUpdated 可选：当宿主 L3 受控工具上下文刷新或回收时通知上层（只含脱敏快照）。
	OnL3ContextUpdated func(GoalL3MCPContext)
	// Now 可选时钟注入，默认 time.Now。
	Now func() time.Time
}

// Format 确保格式化输出绝不泄漏显式后台原生凭据。
func (o GoalInteractionMCPOptions) Format(f fmt.State, _ rune) {
	fmt.Fprintf(f, "GoalInteractionMCPOptions{HasConnFile:%t HasExplicitURL:%t HasNativeClient:%t RequireMCP:%t BoundInst:%s StateDir:%t Transport:%s}",
		strings.TrimSpace(o.NativeConnectionPath) != "",
		strings.TrimSpace(o.NativeBackendURL) != "",
		o.NativeClient != nil,
		o.RequireMCP,
		strings.TrimSpace(o.NativeBackendInstanceID),
		strings.TrimSpace(o.StateDir) != "",
		o.Transport)
}

// GoString 确保 %#v 绝不泄漏显式后台原生凭据。
func (o GoalInteractionMCPOptions) GoString() string { return fmt.Sprintf("%v", o) }

// GoalInteractionProposalAuth 描述授予受控动作提案能力（AllowPropose=true）的受信授权凭据。
// 仅限宿主内受信代码构造；仅授予提交待审提案预览的资格，绝不授予自动批准或执行权限。
type GoalInteractionProposalAuth struct {
	// Kind 必须为 backendlaunch.InteractionAuthGrant 或 backendlaunch.InteractionAuthUserGoalConfirm。
	Kind backendlaunch.InteractionProposalAuthKind
	// GrantID 当 Kind=="grant" 时必填，必须匹配后台实时生效的 ui.interaction.grant；
	// 当 Kind=="user_goal_confirm" 时可选，填写后同样纳入实时撤权看护。
	GrantID string
	// CommandID 当 Kind=="user_goal_confirm" 时必填，必须匹配本宿主已核验的真实目标确认启动记录。
	CommandID string
	// Reason 可选脱敏审计说明（不含凭据）。
	Reason string
	// ExpiresAt 可选授权有效期上限。
	ExpiresAt time.Time
}

// GoalInteractionMCPRequest 描述为已授权真实持久目标按需构造受信 teda-mcp 通道的请求。
type GoalInteractionMCPRequest struct {
	// GoalID 可选：为空时默认绑定本宿主最近一次确认启动的活动持久目标；
	// 非空时实时向后台核验该持久目标；若与当前活跃会话目标不同则自动切换并清理旧会话。
	GoalID               string
	ExpectedGoalRevision uint64

	// RunID / StepID 可选：为空时从后台实时任务/目标自动绑定真实活动 run/step；
	// 非空时严格核验其属于当前活动目标的真实运行与步骤，拒绝伪造或跨目标借用。
	RunID        string
	StepID       string
	InvocationID string
	ClientID     string

	// Purpose 默认只读发现（backendlaunch.InteractionMCPPurposeDiscover）；
	// 申请提案能力（backendlaunch.InteractionMCPPurposePropose）必须附带有效的 ProposalAuth。
	Purpose      backendlaunch.InteractionMCPPurpose
	ProposalAuth *GoalInteractionProposalAuth

	// Transport 默认受信 stdio 为主；支持已有 HTTP 与双通道组合，不开放第二协议。
	Transport      backendlaunch.InteractionMCPTransport
	AllowedDrivers []string
	TTL            time.Duration

	StoreID string
	BrandID string
	TeamID  string
}

// GoalInteractionMCPSession 封装一次已启动并处于实时后台看护下的受信 teda-mcp 会话。
type GoalInteractionMCPSession struct {
	session       *backendlaunch.InteractionMCPSession
	taskID        string
	boundGrantID  string
	cancelMonitor context.CancelFunc
	monitorDone   chan struct{}
}

// Format 确保格式化输出绝不泄漏任何凭据。
func (s *GoalInteractionMCPSession) Format(f fmt.State, _ rune) {
	if s == nil || s.session == nil {
		fmt.Fprint(f, "GoalInteractionMCPSession{<nil>}")
		return
	}
	fmt.Fprintf(f, "GoalInteractionMCPSession{%v TaskID:%s BoundGrantID:%s}", s.session.Snapshot(), s.taskID, s.boundGrantID)
}

// GoString 确保 %#v 绝不泄漏任何凭据。
func (s *GoalInteractionMCPSession) GoString() string { return fmt.Sprintf("%v", s) }

// Snapshot 返回脱敏后的会话绑定元数据（不含任何凭据）。
func (s *GoalInteractionMCPSession) Snapshot() backendlaunch.InteractionMCPMetadata {
	if s == nil || s.session == nil {
		return backendlaunch.InteractionMCPMetadata{Closed: true}
	}
	return s.session.Snapshot()
}

// CommandSpecs 返回所有子进程的脱敏命令行（不含凭据）。
func (s *GoalInteractionMCPSession) CommandSpecs() []backendlaunch.InteractionMCPCommandSpec {
	if s == nil || s.session == nil {
		return nil
	}
	return s.session.CommandSpecs()
}

// StdioPipes 返回受信 teda-mcp stdio 子进程的 stdout/stdin 管道。
func (s *GoalInteractionMCPSession) StdioPipes() (io.ReadCloser, io.WriteCloser, error) {
	if s == nil || s.session == nil {
		return nil, nil, errors.New("受控动作 MCP 会话未初始化")
	}
	return s.session.StdioPipes()
}

// StdioTransport 返回可直连官方 mcp.Client 的受信 IOTransport。
func (s *GoalInteractionMCPSession) StdioTransport() (*mcp.IOTransport, error) {
	if s == nil || s.session == nil {
		return nil, errors.New("受控动作 MCP 会话未初始化")
	}
	return s.session.StdioTransport()
}

// Readiness 返回既有 HTTP 模式的本机回环就绪信息（不含凭据）。
func (s *GoalInteractionMCPSession) Readiness() (resourceapi.Readiness, bool) {
	if s == nil || s.session == nil {
		return resourceapi.Readiness{}, false
	}
	return s.session.Readiness()
}

// HTTPClient 返回仅直连本会话回环端口、禁用代理与重定向且随关闭失效的受认证 HTTP 客户端。
func (s *GoalInteractionMCPSession) HTTPClient(timeout time.Duration) (*http.Client, error) {
	if s == nil || s.session == nil {
		return nil, errors.New("受控动作 MCP 会话未初始化")
	}
	return s.session.HTTPClient(timeout)
}

// HTTPTransport 返回对接既有 Streamable HTTP `/mcp` 的官方客户端传输。
func (s *GoalInteractionMCPSession) HTTPTransport(timeout time.Duration) (*mcp.StreamableClientTransport, error) {
	if s == nil || s.session == nil {
		return nil, errors.New("受控动作 MCP 会话未初始化")
	}
	return s.session.HTTPTransport(timeout)
}

// Done 在子进程停止、租约撤销、临时凭据删除且后台看护退出后关闭。
func (s *GoalInteractionMCPSession) Done() <-chan struct{} {
	if s == nil || s.session == nil {
		ch := make(chan struct{})
		close(ch)
		return ch
	}
	return s.session.Done()
}

// Closed 返回会话是否已关闭或正在清理。
func (s *GoalInteractionMCPSession) Closed() bool {
	if s == nil || s.session == nil {
		return true
	}
	return s.session.Closed()
}

// CloseReason 返回触发会话关闭的脱敏原因码。
func (s *GoalInteractionMCPSession) CloseReason() string {
	if s == nil || s.session == nil {
		return ""
	}
	return s.session.CloseReason()
}

// Close 立即停止本会话特定子进程、撤销服务端租约并删除私有临时凭据。
func (s *GoalInteractionMCPSession) Close(ctx context.Context) error {
	return s.CloseWithReason(ctx, "closed")
}

// CloseWithReason 以脱敏原因码关闭并回收本会话，可重复调用。
func (s *GoalInteractionMCPSession) CloseWithReason(ctx context.Context, reason string) error {
	if s == nil || s.session == nil {
		return nil
	}
	// 先以调用方精确原因码关闭底层会话并锁定 closeReason，再停止看护轮询并等待退出，
	// 防止 cancelMonitor 早于 CloseWithReason 触发竞态改写关闭原因。
	err := s.session.CloseWithReason(ctx, reason)
	if s.cancelMonitor != nil {
		s.cancelMonitor()
	}
	if s.monitorDone != nil {
		<-s.monitorDone
	}
	return err
}

// --- 宿主目标受控动作 MCP 生命周期管理器 ---

type startedGoalBinding struct {
	client              *uiclient.Client
	caps                uiprotocol.CapabilitiesOut
	workspaceID         string
	goalID              string
	goalRevision        uint64
	specRevision        uint64
	suiteID             string
	suiteRev            string
	taskID              string
	commandID           string
	runID               string
	stepID              string
	standaloneActionRun bool
	nativeConnPath      string
	stageHint           GoalL3StageHint
}

type confirmedGoalStartRecord struct {
	instanceID   string
	workspaceID  string
	goalID       string
	goalRevision uint64
	taskID       string
}

type goalInteractionMCPManager struct {
	baseClient *uiclient.Client
	baseCaps   uiprotocol.CapabilitiesOut
	root       string

	l3 *goalInteractionMCPL3

	mu              sync.Mutex
	opts            GoalInteractionMCPOptions
	closed          bool
	openGen         uint64
	activeStarted   *startedGoalBinding
	confirmedStarts map[string]confirmedGoalStartRecord
	active          *GoalInteractionMCPSession
}

var _ GoalInteractionMCPHost = (*goalInteractionMCPManager)(nil)

func newGoalInteractionMCPManager(client *uiclient.Client, caps uiprotocol.CapabilitiesOut, root string) *goalInteractionMCPManager {
	m := &goalInteractionMCPManager{
		baseClient:      client,
		baseCaps:        caps,
		root:            strings.TrimSpace(root),
		confirmedStarts: make(map[string]confirmedGoalStartRecord),
	}
	m.l3 = newGoalInteractionMCPL3(m)
	return m
}

// NewGoalInteractionMCPHost 构造独立的受信目标受控动作 MCP 宿主（供宿主外围受信协调器或隔离测试使用）。
func NewGoalInteractionMCPHost(client *uiclient.Client, caps uiprotocol.CapabilitiesOut, root string, opts GoalInteractionMCPOptions) *goalInteractionMCPManager {
	m := newGoalInteractionMCPManager(client, caps, root)
	m.Configure(opts)
	return m
}

// Configure 更新宿主运行选项（如显式 0600 connection.json 路径、状态目录、teda-mcp 路径与看护轮询间隔）。
func (m *goalInteractionMCPManager) Configure(opts GoalInteractionMCPOptions) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.opts = opts
	m.mu.Unlock()
}

func (m *goalInteractionMCPManager) now() time.Time {
	m.mu.Lock()
	fn := m.opts.Now
	m.mu.Unlock()
	if fn != nil {
		return fn()
	}
	return time.Now()
}

// RecordStartedGoal 在 goalEntryHost.Start 成功后接入真实持久目标上下文并启动非阻塞宿主 L3 MCP 协调器。
func (m *goalInteractionMCPManager) RecordStartedGoal(ctx context.Context, started goalStarted, commandID string) {
	m.RecordStartedGoalWithContext(ctx, started, commandID, "", GoalL3StageHint{})
}

// RecordStartedGoalWithContext 在 goalEntryHost.Start 成功后接入真实持久目标上下文：
//   - 记录该目标经用户确认启动的真实后台客户端、实例、工作空间、目标修订、任务、命令编号与受管连接路径；
//   - 同一目标/修订/任务的幂等重放复用已有健康 L3 协调器，避免重复新建会话或目标；
//   - 若已有受控动作 MCP 会话绑定在旧目标、旧修订、旧实例或旧工作空间上，先按精确原因关闭清理；
//   - 随后以非阻塞方式启动宿主 L3 受控动作 MCP 协调器（绝不阻塞 Start，也不在普通对话阶段加载 MCP）。
func (m *goalInteractionMCPManager) RecordStartedGoalWithContext(
	ctx context.Context,
	started goalStarted,
	commandID string,
	nativeConnPath string,
	stageHint GoalL3StageHint,
) {
	if m == nil {
		return
	}
	execClient := started.Client
	if execClient == nil {
		execClient = m.baseClient
	}
	execCaps := started.Caps
	if strings.TrimSpace(execCaps.InstanceID) == "" && execClient != nil {
		execCaps.InstanceID = execClient.InstanceID()
	}
	wsID := ""
	if started.Result.Workspace != nil && strings.TrimSpace(started.Result.Workspace.WorkspaceID) != "" {
		wsID = strings.TrimSpace(started.Result.Workspace.WorkspaceID)
	} else if execCaps.Workspace != nil && strings.TrimSpace(execCaps.Workspace.WorkspaceID) != "" {
		wsID = strings.TrimSpace(execCaps.Workspace.WorkspaceID)
	}

	runID, stepID := extractStartedRunStep(started.Result)
	standaloneActionRun := false
	if runID == "" && strings.TrimSpace(stageHint.RunID) != "" {
		runID = strings.TrimSpace(stageHint.RunID)
		standaloneActionRun = true
	}
	if stepID == "" && strings.TrimSpace(stageHint.StepID) != "" {
		stepID = strings.TrimSpace(stageHint.StepID)
	}
	binding := &startedGoalBinding{
		client:              execClient,
		caps:                execCaps,
		workspaceID:         wsID,
		goalID:              strings.TrimSpace(started.Result.GoalID),
		goalRevision:        started.Result.GoalRevision,
		specRevision:        started.Result.GoalSpecRevision,
		suiteID:             strings.TrimSpace(started.Result.SuiteID),
		suiteRev:            strings.TrimSpace(started.Result.SuiteRevision),
		taskID:              strings.TrimSpace(started.Result.TaskID),
		commandID:           strings.TrimSpace(commandID),
		runID:               runID,
		stepID:              stepID,
		standaloneActionRun: standaloneActionRun,
		nativeConnPath:      strings.TrimSpace(nativeConnPath),
		stageHint:           stageHint,
	}

	var stale *GoalInteractionMCPSession
	staleReason := ""

	m.mu.Lock()
	closed := m.closed
	if goalBindingKey(m.activeStarted) != goalBindingKey(binding) {
		m.openGen++
	}
	m.activeStarted = binding
	if cmdID := strings.TrimSpace(commandID); cmdID != "" && binding.goalID != "" && binding.goalRevision > 0 {
		m.confirmedStarts[cmdID] = confirmedGoalStartRecord{
			instanceID:   strings.TrimSpace(execCaps.InstanceID),
			workspaceID:  wsID,
			goalID:       binding.goalID,
			goalRevision: binding.goalRevision,
			taskID:       binding.taskID,
		}
	}
	if m.active != nil {
		snap := m.active.Snapshot()
		switch {
		case snap.BackendInstanceID != strings.TrimSpace(execCaps.InstanceID):
			stale, staleReason = m.active, "backend_changed"
		case wsID != "" && snap.WorkspaceID != wsID:
			stale, staleReason = m.active, "workspace_changed"
		case binding.goalID != "" && snap.GoalID != binding.goalID:
			stale, staleReason = m.active, "goal_switched"
		case binding.goalRevision > 0 && snap.GoalRevision != binding.goalRevision:
			stale, staleReason = m.active, "goal_revision_changed"
		case binding.taskID != "" && m.active.taskID != "" && m.active.taskID != binding.taskID:
			stale, staleReason = m.active, "goal_switched"
		}
		if stale != nil {
			m.active = nil
			m.openGen++
		}
	}
	m.mu.Unlock()

	if stale != nil {
		_ = stale.CloseWithReason(ctx, staleReason)
		if m.l3 != nil {
			m.l3.closeMCPClientForSession(stale)
		}
	}
	if closed || m.l3 == nil {
		return
	}
	// 同目标同修订同任务的幂等重放不重复拉起或重置已有健康 L3 协调器。
	if stale == nil && m.l3.isSameActiveGoal(binding) {
		return
	}
	m.l3.startForGoal(binding)
}

// ActiveInteractionMCP 返回当前仍活跃的受控动作 MCP 会话；未启动或已关闭返回 nil。
func (m *goalInteractionMCPManager) ActiveInteractionMCP() *GoalInteractionMCPSession {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	cur := m.active
	m.mu.Unlock()
	if cur == nil || cur.Closed() {
		return nil
	}
	return cur
}

// RevokeInteractionMCP 立即停止当前活跃的受控动作 MCP 特定子进程、撤销服务端租约并清理临时凭据。
func (m *goalInteractionMCPManager) RevokeInteractionMCP(ctx context.Context, reason string) error {
	if m == nil {
		return nil
	}
	if strings.TrimSpace(reason) == "" {
		reason = "revoked"
	}
	m.mu.Lock()
	cur := m.active
	m.active = nil
	m.activeStarted = nil
	m.openGen++
	m.mu.Unlock()
	var err error
	if cur != nil {
		err = cur.CloseWithReason(ctx, reason)
	}
	if m.l3 != nil {
		m.l3.stop(reason, GoalL3MCPRevoked)
	}
	return err
}

// RevokeGoalInteractionMCP 仅停止并撤销绑定到指定 goalID 的受控动作 MCP 会话，不影响其他目标。
func (m *goalInteractionMCPManager) RevokeGoalInteractionMCP(ctx context.Context, goalID, reason string) error {
	if m == nil {
		return nil
	}
	target := strings.TrimSpace(goalID)
	if target == "" {
		return errors.New("撤权目标标识 goal_id 不能为空")
	}
	if strings.TrimSpace(reason) == "" {
		reason = "goal_revoked"
	}
	m.mu.Lock()
	cur := m.active
	if cur != nil && cur.Snapshot().GoalID == target {
		m.active = nil
		m.openGen++
	} else {
		cur = nil
	}
	if m.activeStarted != nil && m.activeStarted.goalID == target {
		m.activeStarted = nil
		m.openGen++
	}
	m.mu.Unlock()
	var err error
	if cur != nil {
		err = cur.CloseWithReason(ctx, reason)
	}
	if m.l3 != nil {
		m.l3.stopIfBoundToGoal(target, reason)
	}
	return err
}

// Close 永久关闭管理器，停止并清理当前活跃的受控动作 MCP 会话、L3 协调器及租约。
func (m *goalInteractionMCPManager) Close(ctx context.Context, reason string) error {
	if m == nil {
		return nil
	}
	if strings.TrimSpace(reason) == "" {
		reason = "host_exit"
	}
	m.mu.Lock()
	m.closed = true
	m.openGen++
	cur := m.active
	m.active = nil
	m.mu.Unlock()
	var err error
	if cur != nil {
		err = cur.CloseWithReason(ctx, reason)
	}
	if m.l3 != nil {
		m.l3.stop(reason, GoalL3MCPClosed)
	}
	return err
}

// OpenInteractionMCP 按需核验实时后台身份、持久目标、真实 run/step 与受信用户目的，
// 切换清理旧会话后换取窄租约并拉起同级 teda-mcp，同时挂接实时看护。
func (m *goalInteractionMCPManager) OpenInteractionMCP(ctx context.Context, req GoalInteractionMCPRequest) (*GoalInteractionMCPSession, error) {
	return m.openInteractionMCPInternal(ctx, req, false, 0)
}

func (m *goalInteractionMCPManager) openInteractionMCPInternal(
	ctx context.Context,
	req GoalInteractionMCPRequest,
	fromL3 bool,
	l3Gen uint64,
) (*GoalInteractionMCPSession, error) {
	if m == nil {
		return nil, errors.New("受控动作 MCP 宿主未初始化")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, errors.New("目标宿主已关闭，拒绝启动新的受控动作 MCP 会话")
	}
	opts := m.opts
	started := m.activeStarted
	if fromL3 && (started == nil || started.goalID != strings.TrimSpace(req.GoalID) || !m.l3.isCoordGenCurrent(l3Gen)) {
		m.mu.Unlock()
		return nil, errors.New("目标宿主已切换或已撤权，取消旧 L3 受控动作 MCP 启动")
	}
	m.mu.Unlock()

	client, expectedCaps, goalID, expectedGoalRev, err := m.selectBackendAndGoal(started, req)
	if err != nil {
		return nil, err
	}

	// 1. 实时核验后台实例与工作空间身份。
	liveCaps, wsID, wsDir, err := m.verifyLiveBackendIdentity(ctx, client, expectedCaps, opts)
	if err != nil {
		return nil, err
	}

	// 2. 定位并核验原生后台连接（0600 connection.json 或显式回环后台连接），强制匹配当前实时后台实例。
	nativeConn, err := m.resolveAndVerifyNativeConnection(client, wsDir, liveCaps.InstanceID, opts, started)
	if err != nil {
		return nil, err
	}

	// 3. 实时核验目标簿中的持久活动目标、修订与套件绑定。
	goal, err := fetchVerifiedActiveGoal(ctx, client, liveCaps.InstanceID, wsID, goalID, expectedGoalRev)
	if err != nil {
		return nil, err
	}

	// 4. 解析并严格绑定当前活动目标的真实 run/step（拒绝伪造或跨目标 run/step）。
	resolvedRun, err := resolveAndVerifyGoalRunStep(ctx, client, liveCaps.InstanceID, goal, req, started)
	if err != nil {
		return nil, err
	}

	// 5. 实时核验受控动作驱动与授权状态，默认只读发现；提案能力须经受信授权校验。
	purpose := req.Purpose
	if purpose == "" {
		purpose = backendlaunch.InteractionMCPPurposeDiscover
	}
	authPlan, err := m.verifyPurposeAndAuthorization(ctx, client, liveCaps.InstanceID, wsID, goal, resolvedRun, purpose, req)
	if err != nil {
		return nil, err
	}

	// 校验全部通过后再接管会话代次：若为外部直接调用，先优雅暂停后台 L3 循环避免 openGen 竞态，
	// 而非校验失败时破坏已有健康会话。
	if !fromL3 && m.l3 != nil {
		m.l3.suspendForManualOpen(m)
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, errors.New("目标宿主已关闭，拒绝启动新的受控动作 MCP 会话")
	}
	if fromL3 && (goalBindingKey(m.activeStarted) != goalBindingKey(started) || !m.l3.isCoordGenCurrent(l3Gen)) {
		m.mu.Unlock()
		return nil, errors.New("目标宿主已切换或已由显式会话接管，取消旧 L3 受控动作 MCP 启动")
	}
	m.openGen++
	myGen := m.openGen
	prev, prevReason := m.detachActiveBeforeSwitchLocked(liveCaps.InstanceID, wsID, goal.ID, goal.Revision)
	m.mu.Unlock()

	// 6. 在启动新会话前先切换停止旧会话（含目标切换、修订变化、目的或传输替换），并随后释放旧 L3 MCP 客户端。
	if prev != nil {
		_ = prev.CloseWithReason(ctx, prevReason)
		if m.l3 != nil {
			m.l3.closeMCPClientForSession(prev)
		}
	}

	// 若期间宿主已关闭或有更新的打开请求，不再签发新租约。
	m.mu.Lock()
	if m.closed || m.openGen != myGen || (fromL3 && m.l3 != nil && !m.l3.isCoordGenCurrent(l3Gen)) {
		m.mu.Unlock()
		return nil, errors.New("目标宿主已关闭或已切换到新会话，取消启动受控动作 MCP")
	}
	m.mu.Unlock()

	// monitorCtx 仅用于停止本层实时看护轮询，不复用为 backendlaunch.LifecycleContext，
	// 避免显式 CloseWithReason/目标切换时因取消监控上下文竞态触发 parent_context_canceled。
	monitorCtx, cancelMonitor := context.WithCancel(context.Background())
	monitorDone := make(chan struct{})
	holder := &GoalInteractionMCPSession{
		taskID:        resolvedRun.taskID,
		boundGrantID:  authPlan.boundGrantID,
		cancelMonitor: cancelMonitor,
		monitorDone:   monitorDone,
	}
	suiteID, suiteRev := "", ""
	if goal.Suite != nil {
		suiteID = strings.TrimSpace(goal.Suite.SuiteID)
		suiteRev = strings.TrimSpace(goal.Suite.SuiteRevision)
	}
	launchOpts := backendlaunch.InteractionMCPOptions{
		NativeConnectionPath:      nativeConn.connPath,
		NativeBackendURL:          nativeConn.url,
		NativeBackendToken:        nativeConn.token,
		NativeClient:              nativeConn.client,
		ExpectedBackendInstanceID: liveCaps.InstanceID,
		WorkspaceDir:              wsDir,
		WorkspaceID:               wsID,
		StateDir:                  strings.TrimSpace(opts.StateDir),
		GoalID:                    goal.ID,
		GoalRevision:              goal.Revision,
		SpecRevision:              goal.SpecRevision,
		SuiteID:                   suiteID,
		SuiteRevision:             suiteRev,
		InvocationID:              strings.TrimSpace(req.InvocationID),
		RunID:                     resolvedRun.runID,
		StepID:                    resolvedRun.stepID,
		ClientID:                  strings.TrimSpace(req.ClientID),
		StoreID:                   strings.TrimSpace(req.StoreID),
		BrandID:                   strings.TrimSpace(req.BrandID),
		TeamID:                    strings.TrimSpace(req.TeamID),
		Purpose:                   purpose,
		ProposalAuth:              authPlan.proposalAuth,
		AllowedDrivers:            authPlan.allowedDrivers,
		TTL:                       authPlan.ttl,
		Transport:                 req.Transport,
		Binary:                    strings.TrimSpace(opts.Binary),
		TempRoot:                  strings.TrimSpace(opts.TempRoot),
		ReadyTimeout:              opts.ReadyTimeout,
		StopTimeout:               opts.StopTimeout,
		RevokeTimeout:             opts.RevokeTimeout,
		OnClosed: func(closeReason string) {
			cancelMonitor()
			m.mu.Lock()
			if m.active == holder {
				m.active = nil
			}
			m.mu.Unlock()
			if m.l3 != nil {
				m.l3.onSessionClosed(holder, closeReason)
			}
		},
	}

	rawSess, err := backendlaunch.LaunchInteractionMCP(ctx, launchOpts)
	if err != nil {
		cancelMonitor()
		close(monitorDone)
		return nil, err
	}
	holder.session = rawSess

	m.mu.Lock()
	if m.closed || m.openGen != myGen || (fromL3 && m.l3 != nil && !m.l3.isCoordGenCurrent(l3Gen)) {
		m.mu.Unlock()
		cancelMonitor()
		close(monitorDone)
		_ = rawSess.CloseWithReason(context.Background(), "superseded")
		return nil, errors.New("目标宿主在启动期间关闭或切换到新会话，已撤销租约并清理子进程")
	}
	if rawSess.Closed() {
		m.mu.Unlock()
		cancelMonitor()
		close(monitorDone)
		return nil, errors.New("受控动作 teda-mcp 子进程在启动后立即退出，已撤销租约并清理临时凭据")
	}
	m.active = holder
	m.mu.Unlock()

	pollInterval := opts.PollInterval
	if pollInterval <= 0 {
		pollInterval = defaultInteractionMonitorInterval
	}
	go m.monitorSession(monitorCtx, monitorDone, monitorTarget{
		client:                client,
		session:               rawSess,
		instanceID:            liveCaps.InstanceID,
		workspaceID:           wsID,
		goalID:                goal.ID,
		goalRevision:          goal.Revision,
		suiteID:               suiteID,
		suiteRevision:         suiteRev,
		taskID:                resolvedRun.taskID,
		runID:                 resolvedRun.runID,
		standaloneActionRun:   resolvedRun.standaloneActionRun,
		allowPropose:          purpose == backendlaunch.InteractionMCPPurposePropose,
		allowedDrivers:        slices.Clone(authPlan.allowedDrivers),
		boundGrantID:          authPlan.boundGrantID,
		baselineRevokedGrants: authPlan.baselineRevokedGrants,
		pollInterval:          pollInterval,
	})

	return holder, nil
}

func (m *goalInteractionMCPManager) selectBackendAndGoal(
	started *startedGoalBinding,
	req GoalInteractionMCPRequest,
) (*uiclient.Client, uiprotocol.CapabilitiesOut, string, uint64, error) {
	goalID := strings.TrimSpace(req.GoalID)
	expectedRev := req.ExpectedGoalRevision

	if goalID == "" {
		if started == nil || started.goalID == "" {
			return nil, uiprotocol.CapabilitiesOut{}, "", 0, errors.New("当前尚未绑定活动持久目标，请先启动持久目标或指定 goal_id")
		}
		goalID = started.goalID
		if expectedRev == 0 {
			expectedRev = started.goalRevision
		}
		if started.client != nil {
			return started.client, started.caps, goalID, expectedRev, nil
		}
	}

	if started != nil && started.client != nil {
		if started.goalID == goalID || (!m.baseCaps.Tasks.ExecutionAvailable && started.caps.Tasks.ExecutionAvailable) {
			return started.client, started.caps, goalID, expectedRev, nil
		}
	}
	if m.baseClient == nil {
		return nil, uiprotocol.CapabilitiesOut{}, "", 0, errors.New("缺少已连接的本机后台客户端，无法核验目标身份")
	}
	return m.baseClient, m.baseCaps, goalID, expectedRev, nil
}

func (m *goalInteractionMCPManager) verifyLiveBackendIdentity(
	ctx context.Context,
	client *uiclient.Client,
	expectedCaps uiprotocol.CapabilitiesOut,
	opts GoalInteractionMCPOptions,
) (uiprotocol.CapabilitiesOut, string, string, error) {
	var liveCaps uiprotocol.CapabilitiesOut
	if err := client.Call(ctx, uiprotocol.FuncCapabilitiesGet, nil, &liveCaps); err != nil {
		return uiprotocol.CapabilitiesOut{}, "", "", fmt.Errorf("实时核验后台实例与工作空间身份失败：%w", err)
	}
	inst := strings.TrimSpace(liveCaps.InstanceID)
	if inst == "" {
		return uiprotocol.CapabilitiesOut{}, "", "", errors.New("后台实时握手响应缺少实例标识")
	}
	if pinned := strings.TrimSpace(client.InstanceID()); pinned != "" && inst != pinned {
		return uiprotocol.CapabilitiesOut{}, "", "", errors.New("后台实时实例标识与固定连接不一致，已拒绝")
	}
	if expInst := strings.TrimSpace(expectedCaps.InstanceID); expInst != "" && inst != expInst {
		return uiprotocol.CapabilitiesOut{}, "", "", errors.New("后台实例已更换，请重新核对持久目标后再连接工具")
	}
	if liveCaps.Workspace == nil || strings.TrimSpace(liveCaps.Workspace.WorkspaceID) == "" {
		return uiprotocol.CapabilitiesOut{}, "", "", errors.New("后台未报告工作空间身份，拒绝建立受控动作桥接")
	}
	if liveCaps.Workspace.ReadOnly || liveCaps.Workspace.Status == uiprotocol.WorkspaceStatusAmbiguousLegacy {
		return uiprotocol.CapabilitiesOut{}, "", "", errors.New("当前工作空间处于只读或旧数据歧义状态，拒绝建立受控动作桥接")
	}
	wsID := strings.TrimSpace(liveCaps.Workspace.WorkspaceID)
	wsDir := ""
	if m.root != "" {
		paths, err := backendlaunch.LocateManaged(m.root)
		if err != nil {
			return uiprotocol.CapabilitiesOut{}, "", "", fmt.Errorf("无法解析可信工程启动目录：%w", err)
		}
		wsDir = paths.Root
		if expWS := strings.TrimSpace(opts.ExpectedWorkspaceID); expWS != "" {
			if wsID != expWS {
				return uiprotocol.CapabilitiesOut{}, "", "", errors.New("后台工作空间与预期显式工作空间不一致，已拒绝跨工作空间访问")
			}
		} else if wsID != paths.WorkspaceID {
			return uiprotocol.CapabilitiesOut{}, "", "", errors.New("后台工作空间与当前可信工程目录不一致，已拒绝跨工程访问")
		}
	} else if expWS := strings.TrimSpace(opts.ExpectedWorkspaceID); expWS != "" && wsID != expWS {
		return uiprotocol.CapabilitiesOut{}, "", "", errors.New("后台工作空间与预期工作空间不一致，已拒绝")
	}
	return liveCaps, wsID, wsDir, nil
}

type resolvedNativeBackendConn struct {
	connPath string
	url      string
	token    string
	client   *uiclient.Client
}

func (m *goalInteractionMCPManager) resolveAndVerifyNativeConnection(
	client *uiclient.Client,
	wsDir, expectedInstanceID string,
	opts GoalInteractionMCPOptions,
	started *startedGoalBinding,
) (resolvedNativeBackendConn, error) {
	verifyFile := func(path string) (resolvedNativeBackendConn, error) {
		nc, err := interactionbridge.ReadNativeConnectionFile(path)
		if err != nil {
			return resolvedNativeBackendConn{}, fmt.Errorf("校验 0600 本机原生 connection.json 失败：%w", err)
		}
		if nc.BackendInstanceID != expectedInstanceID {
			return resolvedNativeBackendConn{}, errors.New("本机 0600 connection.json 中的后台实例与当前连接实例不一致，拒绝跨实例换取租约")
		}
		return resolvedNativeBackendConn{connPath: path}, nil
	}
	verifyClient := func(cli *uiclient.Client, boundInst string) (resolvedNativeBackendConn, error) {
		if boundInst != "" && boundInst != expectedInstanceID {
			return resolvedNativeBackendConn{}, errors.New("私有后台实例已变化，拒绝复用旧连接凭据")
		}
		if pinned := strings.TrimSpace(cli.InstanceID()); pinned != "" && pinned != expectedInstanceID {
			return resolvedNativeBackendConn{}, errors.New("私有后台客户端固定实例与当前连接实例不一致，拒绝跨实例换取租约")
		}
		baseURL, err := cli.BaseURL()
		if err != nil {
			return resolvedNativeBackendConn{}, fmt.Errorf("校验私有回环后台地址失败：%w", err)
		}
		if _, err := interactionbridge.ValidateLoopbackURL(baseURL); err != nil {
			return resolvedNativeBackendConn{}, fmt.Errorf("校验私有回环后台地址失败：%w", err)
		}
		return resolvedNativeBackendConn{client: cli}, nil
	}

	optConnPath := strings.TrimSpace(opts.NativeConnectionPath)
	optURL := strings.TrimSpace(opts.NativeBackendURL)
	optTok := strings.TrimSpace(opts.NativeBackendToken)
	optInst := strings.TrimSpace(opts.NativeBackendInstanceID)

	// 1. 显式配置了 0600 connection.json 路径：
	//    - 若未限定实例（测试/显式宿主配置），强制独家使用并严格核验实例；
	//    - 若限定了初始实例（来自 --backend-config 或已登记受管服务），仅对原连接强制使用，新准备的受管执行服务走受管连接文件。
	if optConnPath != "" && (optInst == "" || client == m.baseClient) {
		return verifyFile(optConnPath)
	}

	// 2. 显式回环后台连接（--backend URL / TEDA_BACKEND_URL + TEDA_BACKEND_TOKEN）：
	//    仅在目标客户端为原显式连接（或未切换至受管文件）且实例未漂移时使用，绝不落盘。
	if optURL != "" && (client == m.baseClient || (started == nil || started.nativeConnPath == "")) {
		if optInst != "" && optInst != expectedInstanceID {
			return resolvedNativeBackendConn{}, errors.New("显式后台实例已变化，拒绝复用旧连接凭据")
		}
		u, err := interactionbridge.ValidateLoopbackURL(optURL)
		if err != nil {
			return resolvedNativeBackendConn{}, fmt.Errorf("校验显式回环后台地址失败：%w", err)
		}
		if optTok == "" {
			return resolvedNativeBackendConn{}, errors.New("显式后台连接缺少原生后台凭据，无法换取受控动作桥接租约")
		}
		return resolvedNativeBackendConn{
			url:   u.Scheme + "://" + u.Host,
			token: optTok,
		}, nil
	}

	// 3. 优先使用本次 Start/受管句柄绑定的 0600 connection.json（精准对应目标执行实例）。
	if started != nil && strings.TrimSpace(started.nativeConnPath) != "" {
		return verifyFile(strings.TrimSpace(started.nativeConnPath))
	}

	// 4. 默认入口私起回环后台（无已登记 config.yaml / connection.json）：
	//    复用受信当前进程已固定实例的 NativeClient 在内存中换取窄桥接租约，绝不落盘或复制令牌。
	if opts.NativeClient != nil && client == m.baseClient {
		return verifyClient(opts.NativeClient, optInst)
	}

	// 5. 按当前可信启动目录解析受管共享后台的 0600 connection.json 并严格核对实例。
	if wsDir != "" {
		paths, err := backendlaunch.LocateManaged(wsDir)
		if err == nil && strings.TrimSpace(paths.ConnectionPath) != "" {
			if _, statErr := os.Stat(paths.ConnectionPath); statErr == nil || opts.NativeClient == nil {
				return verifyFile(paths.ConnectionPath)
			}
		}
	}

	// 6. 仅当已启用受信进程内私有客户端模式且目标客户端与当前实例严格匹配时使用目标客户端。
	if opts.NativeClient != nil && client != nil {
		return verifyClient(client, "")
	}

	return resolvedNativeBackendConn{}, errors.New("未找到当前工程的 0600 本机原生 connection.json、受信私有后台客户端或显式回环后台凭据，无法换取受控动作桥接租约")
}

func fetchVerifiedActiveGoal(
	ctx context.Context,
	client *uiclient.Client,
	expectedInstanceID string,
	expectedWorkspaceID string,
	goalID string,
	expectedGoalRev uint64,
) (uiprotocol.BoardGoal, error) {
	board, err := client.BoardGet(ctx, uiprotocol.BoardGetArgs{GoalID: goalID})
	if err != nil {
		return uiprotocol.BoardGoal{}, fmt.Errorf("查询实时持久目标失败：%w", err)
	}
	if strings.TrimSpace(board.InstanceID) != expectedInstanceID {
		return uiprotocol.BoardGoal{}, errors.New("目标看板返回的后台实例标识与当前连接不一致")
	}
	if board.Workspace == nil || strings.TrimSpace(board.Workspace.WorkspaceID) != expectedWorkspaceID {
		return uiprotocol.BoardGoal{}, errors.New("目标看板返回的工作空间与当前绑定不一致")
	}
	for _, g := range board.Goals {
		if g.ID != goalID {
			continue
		}
		if g.Status == "paused" {
			return uiprotocol.BoardGoal{}, errors.New("当前目标已暂停，拒绝建立受控动作 MCP 会话")
		}
		if g.Status != "active" {
			return uiprotocol.BoardGoal{}, errors.New("当前目标未处于活动状态（已结束或取消），拒绝建立受控动作 MCP 会话")
		}
		if g.Revision == 0 {
			return uiprotocol.BoardGoal{}, errors.New("持久目标修订号非法")
		}
		if expectedGoalRev > 0 && g.Revision != expectedGoalRev {
			return uiprotocol.BoardGoal{}, errors.New("持久目标修订已变化，旧绑定不可复用，请先重新核对最新目标")
		}
		if g.Suite != nil {
			if strings.TrimSpace(g.Suite.SuiteID) == "" {
				return uiprotocol.BoardGoal{}, errors.New("当前持久目标的套件标识非法")
			}
			if rev, convErr := strconv.Atoi(strings.TrimSpace(g.Suite.SuiteRevision)); convErr != nil || rev <= 0 {
				return uiprotocol.BoardGoal{}, errors.New("当前持久目标的套件修订号非法")
			}
		}
		return g, nil
	}
	return uiprotocol.BoardGoal{}, errors.New("当前工作空间中未找到指定的活动持久目标")
}

type resolvedGoalRunStep struct {
	taskID              string
	runID               string
	stepID              string
	standaloneActionRun bool
}

func resolveAndVerifyGoalRunStep(
	ctx context.Context,
	client *uiclient.Client,
	expectedInstanceID string,
	goal uiprotocol.BoardGoal,
	req GoalInteractionMCPRequest,
	started *startedGoalBinding,
) (resolvedGoalRunStep, error) {
	var (
		taskID                string
		activeRunIDs          []string
		activeStepIDs         []string
		hasAuthoritativeSteps bool
		runInvocations        = map[string]string{}
	)
	addRun := func(id string) {
		id = strings.TrimSpace(id)
		if id != "" && !slices.Contains(activeRunIDs, id) {
			activeRunIDs = append(activeRunIDs, id)
		}
	}
	addStep := func(id string) {
		id = strings.TrimSpace(id)
		if id != "" && !slices.Contains(activeStepIDs, id) {
			activeStepIDs = append(activeStepIDs, id)
		}
	}

	if goal.CurrentTask != nil && strings.TrimSpace(goal.CurrentTask.TaskID) != "" {
		taskID = strings.TrimSpace(goal.CurrentTask.TaskID)
		var detail uiprotocol.TaskDetailOut
		if err := client.Call(ctx, uiprotocol.FuncTasksGet, uiprotocol.TasksGetArgs{TaskID: taskID}, &detail); err != nil {
			return resolvedGoalRunStep{}, fmt.Errorf("核验目标关联任务与真实 run/step 失败：%w", err)
		}
		if strings.TrimSpace(detail.InstanceID) != expectedInstanceID {
			return resolvedGoalRunStep{}, errors.New("任务详情返回的后台实例标识与当前连接不一致")
		}
		if strings.TrimSpace(detail.Stage) == "paused" {
			return resolvedGoalRunStep{}, errors.New("当前目标关联的任务已暂停，拒绝建立受控动作 MCP 会话")
		}
		if isTerminalTaskStage(detail.Stage) {
			return resolvedGoalRunStep{}, errors.New("当前目标关联的任务已结束，拒绝建立受控动作 MCP 会话")
		}
		if detail.CodingSOP != nil && strings.TrimSpace(detail.CodingSOP.GoalID) != "" &&
			strings.TrimSpace(detail.CodingSOP.GoalID) != goal.ID {
			return resolvedGoalRunStep{}, errors.New("任务关联的编码流水线目标与当前目标不一致，已拒绝跨目标绑定")
		}
		// 优先取最新的真实任务 run，再补充目标投影中的 CurrentTask.RunID。
		for i := len(detail.Runs) - 1; i >= 0; i-- {
			addRun(detail.Runs[i].Run)
		}
		addRun(goal.CurrentTask.RunID)

		if detail.CodingSOP != nil {
			for _, node := range detail.CodingSOP.Nodes {
				if isActiveCodingSOPNodeStatus(node.Status) {
					addStep(node.ID)
					addStep(node.Ref)
				}
			}
			addStep(detail.CodingSOP.NextNodeID)
			addStep(detail.CodingSOP.NextNodeRef)
		}
		if stage := strings.TrimSpace(detail.Stage); stage != "" {
			addStep("stage:" + stage)
			addStep(stage)
		}
		if len(activeStepIDs) > 0 {
			hasAuthoritativeSteps = true
		}
	}

	for i := len(goal.Runs) - 1; i >= 0; i-- {
		r := goal.Runs[i]
		if r.FinishedAt != nil || isTerminalOrPausedRunStatus(r.Status) {
			continue
		}
		addRun(r.RunID)
		if inv := strings.TrimSpace(r.InvocationID); inv != "" && strings.TrimSpace(r.RunID) != "" {
			runInvocations[strings.TrimSpace(r.RunID)] = inv
		}
	}

	reqRun := strings.TrimSpace(req.RunID)
	reqStep := strings.TrimSpace(req.StepID)

	// 无编程任务/套件运行记录的独立受控动作目标（如空工程按 ChatActionOffer 建立的持久目标）：
	// 允许使用经后台 ChatActionOffer 核验或宿主记录的活动动作 run/step（绝不放宽已存在任务/运行时的严格校验）。
	standaloneAction := goal.CurrentTask == nil && len(goal.Runs) == 0 && len(activeRunIDs) == 0
	var (
		boundRun            string
		boundStep           string
		standaloneActionRun bool
	)
	if standaloneAction {
		if reqRun != "" {
			boundRun = reqRun
			boundStep = reqStep
			standaloneActionRun = true
		} else if started != nil && started.goalID == goal.ID && strings.TrimSpace(started.runID) != "" {
			boundRun = strings.TrimSpace(started.runID)
			boundStep = strings.TrimSpace(started.stepID)
			standaloneActionRun = true
		}
		if boundStep != "" && boundRun == "" {
			return resolvedGoalRunStep{}, errors.New("指定 step_id 时必须存在并绑定真实的活动 run_id")
		}
	} else {
		if reqRun != "" {
			if !slices.Contains(activeRunIDs, reqRun) {
				return resolvedGoalRunStep{}, errors.New("请求的 run_id 未绑定到当前活动目标的真实活动运行，拒绝伪造或跨目标绑定")
			}
			boundRun = reqRun
		} else if len(activeRunIDs) > 0 {
			boundRun = activeRunIDs[0]
		}

		if reqStep != "" {
			if boundRun == "" {
				return resolvedGoalRunStep{}, errors.New("指定 step_id 时必须存在并绑定真实的活动 run_id")
			}
			if hasAuthoritativeSteps && !slices.Contains(activeStepIDs, reqStep) {
				return resolvedGoalRunStep{}, errors.New("请求的 step_id 与当前目标真实活动步骤/阶段不一致，拒绝伪造步骤标识")
			}
			boundStep = reqStep
		} else if boundRun != "" {
			if len(activeStepIDs) > 0 {
				boundStep = activeStepIDs[0]
			} else if inv := runInvocations[boundRun]; inv != "" {
				boundStep = inv
			}
		}
	}

	return resolvedGoalRunStep{
		taskID:              taskID,
		runID:               boundRun,
		stepID:              boundStep,
		standaloneActionRun: standaloneActionRun,
	}, nil
}

type verifiedInteractionAuthPlan struct {
	proposalAuth          *backendlaunch.InteractionProposalAuthorization
	allowedDrivers        []string
	ttl                   time.Duration
	boundGrantID          string
	baselineRevokedGrants map[string]struct{}
}

func (m *goalInteractionMCPManager) verifyPurposeAndAuthorization(
	ctx context.Context,
	client *uiclient.Client,
	instanceID string,
	workspaceID string,
	goal uiprotocol.BoardGoal,
	runStep resolvedGoalRunStep,
	purpose backendlaunch.InteractionMCPPurpose,
	req GoalInteractionMCPRequest,
) (verifiedInteractionAuthPlan, error) {
	iget, err := client.InteractionGet(ctx, uiprotocol.InteractionGetArgs{
		ExpectedWorkspaceID:  workspaceID,
		GoalID:               goal.ID,
		ExpectedGoalRevision: goal.Revision,
	})
	if err != nil {
		return verifiedInteractionAuthPlan{}, fmt.Errorf("核验目标受控动作驱动与授权状态失败：%w", err)
	}
	if strings.TrimSpace(iget.InstanceID) != instanceID {
		return verifiedInteractionAuthPlan{}, errors.New("受控动作查询返回的后台实例与当前连接不一致")
	}
	if iget.GoalID != goal.ID || iget.GoalRevision != goal.Revision || iget.GoalStatus != "active" {
		return verifiedInteractionAuthPlan{}, errors.New("受控动作查询显示目标状态或修订已变化，拒绝签发桥接租约")
	}

	driverByID := make(map[string]uiprotocol.InteractionDriverStatus, len(iget.Drivers))
	for _, d := range iget.Drivers {
		driverByID[strings.TrimSpace(d.ID)] = d
	}

	baselineRevoked := make(map[string]struct{})
	for _, g := range iget.Grants {
		if g.Status == "revoked" || g.RevokedAt != nil {
			baselineRevoked[g.GrantID] = struct{}{}
		}
	}

	reqDrivers := cleanUniqueDriverIDs(req.AllowedDrivers)
	now := m.now()

	switch purpose {
	case backendlaunch.InteractionMCPPurposeDiscover, backendlaunch.InteractionMCPPurposeReceipt:
		// 只读模式绝不提升提案权限；若显式指定驱动白名单，则核验驱动存在。
		return verifiedInteractionAuthPlan{
			allowedDrivers:        reqDrivers,
			ttl:                   req.TTL,
			baselineRevokedGrants: baselineRevoked,
		}, nil

	case backendlaunch.InteractionMCPPurposePropose:
		if runStep.runID == "" || runStep.stepID == "" {
			return verifiedInteractionAuthPlan{}, errors.New("授予受控动作提案能力必须绑定当前目标的真实活动 run_id 与 step_id")
		}
		if req.ProposalAuth == nil {
			return verifiedInteractionAuthPlan{}, errors.New("授予受控动作提案能力需要适当的受信授权（默认仅开放只读发现）")
		}
		pa := req.ProposalAuth
		expiresAt := pa.ExpiresAt
		if !expiresAt.IsZero() && !now.Before(expiresAt) {
			return verifiedInteractionAuthPlan{}, errors.New("受控动作提案授权已过期，拒绝签发桥接租约")
		}

		var (
			allowedDrivers []string
			boundGrantID   string
			cmdID          string
		)
		switch pa.Kind {
		case backendlaunch.InteractionAuthGrant:
			grantID := strings.TrimSpace(pa.GrantID)
			if grantID == "" {
				return verifiedInteractionAuthPlan{}, errors.New("基于 Grant 的提案授权必须明确指定有效的 grant_id")
			}
			grant, ok := findLiveActiveGrant(iget.Grants, grantID, goal.ID, goal.Revision, now)
			if !ok {
				return verifiedInteractionAuthPlan{}, errors.New("未找到与当前目标及修订匹配的有效受控动作授权（可能已撤销、过期或跨目标）")
			}
			drv, drvOK := driverByID[strings.TrimSpace(grant.DriverID)]
			if !drvOK || !drv.Enabled {
				return verifiedInteractionAuthPlan{}, errors.New("授权绑定的受控动作驱动未登记或已停用，拒绝签发提案租约")
			}
			if len(reqDrivers) > 0 && !slices.Contains(reqDrivers, grant.DriverID) {
				return verifiedInteractionAuthPlan{}, errors.New("请求的驱动白名单不包含已核验的受控动作授权驱动，拒绝越权")
			}
			allowedDrivers = []string{grant.DriverID}
			boundGrantID = grant.GrantID
			if !grant.ExpiresAt.IsZero() && (expiresAt.IsZero() || grant.ExpiresAt.Before(expiresAt)) {
				expiresAt = grant.ExpiresAt
			}

		case backendlaunch.InteractionAuthUserGoalConfirm:
			cmdID = strings.TrimSpace(pa.CommandID)
			if !goalCommandIDPattern.MatchString(cmdID) {
				return verifiedInteractionAuthPlan{}, errors.New("基于用户目标确认的提案授权缺少合法的 command_id")
			}
			if !m.hasConfirmedStart(cmdID, instanceID, workspaceID, goal.ID, goal.Revision) {
				return verifiedInteractionAuthPlan{}, errors.New("未找到与当前实例、工作空间、目标及修订匹配的用户确认启动记录，拒绝授予提案能力")
			}
			if gid := strings.TrimSpace(pa.GrantID); gid != "" {
				grant, ok := findLiveActiveGrant(iget.Grants, gid, goal.ID, goal.Revision, now)
				if !ok {
					return verifiedInteractionAuthPlan{}, errors.New("附加绑定的受控动作 Grant 无效、已撤销或已过期")
				}
				boundGrantID = grant.GrantID
				if len(reqDrivers) > 0 && !slices.Contains(reqDrivers, grant.DriverID) {
					return verifiedInteractionAuthPlan{}, errors.New("请求的驱动白名单与附加绑定的 Grant 驱动不一致")
				}
				allowedDrivers = []string{grant.DriverID}
				if !grant.ExpiresAt.IsZero() && (expiresAt.IsZero() || grant.ExpiresAt.Before(expiresAt)) {
					expiresAt = grant.ExpiresAt
				}
			} else {
				for _, dID := range reqDrivers {
					drv, drvOK := driverByID[dID]
					if !drvOK || !drv.Enabled {
						return verifiedInteractionAuthPlan{}, fmt.Errorf("请求的受控动作驱动 %q 未登记或已停用", safeText(dID))
					}
				}
				allowedDrivers = reqDrivers
			}

		default:
			return verifiedInteractionAuthPlan{}, errors.New("不支持的受控动作提案授权类型，默认仅允许只读发现")
		}

		ttl := req.TTL
		if !expiresAt.IsZero() {
			rem := expiresAt.Sub(now)
			if rem <= 0 {
				return verifiedInteractionAuthPlan{}, errors.New("受控动作授权已过期，拒绝签发桥接租约")
			}
			if ttl == 0 || rem < ttl {
				ttl = rem
			}
		}

		return verifiedInteractionAuthPlan{
			proposalAuth: &backendlaunch.InteractionProposalAuthorization{
				Kind:              pa.Kind,
				AuthorizedBy:      "teda-goal-host",
				GrantID:           boundGrantID,
				CommandID:         cmdID,
				BackendInstanceID: instanceID,
				WorkspaceID:       workspaceID,
				GoalID:            goal.ID,
				GoalRevision:      goal.Revision,
				RunID:             runStep.runID,
				StepID:            runStep.stepID,
				AuthorizedAt:      now,
				ExpiresAt:         expiresAt,
			},
			allowedDrivers:        allowedDrivers,
			ttl:                   ttl,
			boundGrantID:          boundGrantID,
			baselineRevokedGrants: baselineRevoked,
		}, nil

	default:
		return verifiedInteractionAuthPlan{}, fmt.Errorf("不支持的受控动作目的 %q", safeText(string(purpose)))
	}
}

func (m *goalInteractionMCPManager) hasConfirmedStart(cmdID, instanceID, workspaceID, goalID string, goalRevision uint64) bool {
	m.mu.Lock()
	rec, ok := m.confirmedStarts[cmdID]
	m.mu.Unlock()
	if !ok {
		return false
	}
	return rec.instanceID == instanceID &&
		rec.workspaceID == workspaceID &&
		rec.goalID == goalID &&
		rec.goalRevision == goalRevision
}

func (m *goalInteractionMCPManager) detachActiveBeforeSwitchLocked(instanceID, workspaceID, goalID string, goalRevision uint64) (*GoalInteractionMCPSession, string) {
	prev := m.active
	m.active = nil
	if prev == nil {
		return nil, ""
	}
	snap := prev.Snapshot()
	switch {
	case snap.BackendInstanceID != instanceID:
		return prev, "backend_changed"
	case snap.WorkspaceID != workspaceID:
		return prev, "workspace_changed"
	case snap.GoalID != goalID:
		return prev, "goal_switched"
	case snap.GoalRevision != goalRevision:
		return prev, "goal_revision_changed"
	default:
		return prev, "session_replaced"
	}
}

type monitorTarget struct {
	client                *uiclient.Client
	session               *backendlaunch.InteractionMCPSession
	instanceID            string
	workspaceID           string
	goalID                string
	goalRevision          uint64
	suiteID               string
	suiteRevision         string
	taskID                string
	runID                 string
	standaloneActionRun   bool
	allowPropose          bool
	allowedDrivers        []string
	boundGrantID          string
	baselineRevokedGrants map[string]struct{}
	pollInterval          time.Duration
}

func (m *goalInteractionMCPManager) monitorSession(ctx context.Context, done chan struct{}, target monitorTarget) {
	defer close(done)
	ticker := time.NewTicker(target.pollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-target.session.Done():
			return
		case <-ticker.C:
			if reason := m.checkSessionHealth(ctx, target); reason != "" {
				if ctx.Err() != nil || target.session.Closed() {
					return
				}
				_ = target.session.CloseWithReason(context.Background(), reason)
				return
			}
		}
	}
}

func (m *goalInteractionMCPManager) checkSessionHealth(parentCtx context.Context, target monitorTarget) string {
	if parentCtx.Err() != nil || target.session.Closed() {
		return ""
	}
	callCtx, cancel := context.WithTimeout(parentCtx, interactionMonitorCallTimeout)
	defer cancel()

	// 1. 核验目标状态、修订、套件绑定与运行状态。
	board, err := target.client.BoardGet(callCtx, uiprotocol.BoardGetArgs{GoalID: target.goalID})
	if err != nil {
		if parentCtx.Err() != nil || target.session.Closed() {
			return ""
		}
		if isBackendChangedErr(err) {
			return "backend_changed"
		}
		return "backend_connection_lost"
	}
	if strings.TrimSpace(board.InstanceID) != target.instanceID {
		return "backend_changed"
	}
	if board.Workspace == nil || strings.TrimSpace(board.Workspace.WorkspaceID) != target.workspaceID || board.Workspace.ReadOnly {
		return "workspace_changed"
	}
	var goal *uiprotocol.BoardGoal
	for i := range board.Goals {
		if board.Goals[i].ID == target.goalID {
			goal = &board.Goals[i]
			break
		}
	}
	if goal == nil {
		return "goal_ended"
	}
	if goal.Status == "paused" {
		return "goal_paused"
	}
	if goal.Status != "active" {
		return "goal_ended"
	}
	if goal.Revision != target.goalRevision {
		return "goal_revision_changed"
	}
	if target.suiteID != "" {
		if goal.Suite == nil ||
			strings.TrimSpace(goal.Suite.SuiteID) != target.suiteID ||
			strings.TrimSpace(goal.Suite.SuiteRevision) != target.suiteRevision {
			return "goal_suite_changed"
		}
	} else if goal.Suite != nil && strings.TrimSpace(goal.Suite.SuiteID) != "" {
		return "goal_suite_changed"
	}

	if target.taskID != "" {
		if goal.CurrentTask == nil || strings.TrimSpace(goal.CurrentTask.TaskID) != target.taskID {
			return "goal_run_ended"
		}
		if strings.TrimSpace(goal.CurrentTask.Stage) == "paused" {
			return "goal_paused"
		}
		if isTerminalTaskStage(goal.CurrentTask.Stage) {
			return "goal_run_ended"
		}
		var detail uiprotocol.TaskDetailOut
		if err := target.client.Call(callCtx, uiprotocol.FuncTasksGet, uiprotocol.TasksGetArgs{TaskID: target.taskID}, &detail); err != nil {
			if parentCtx.Err() != nil || target.session.Closed() {
				return ""
			}
			if isBackendChangedErr(err) {
				return "backend_changed"
			}
			return "backend_connection_lost"
		}
		if strings.TrimSpace(detail.InstanceID) != target.instanceID {
			return "backend_changed"
		}
		if strings.TrimSpace(detail.Stage) == "paused" {
			return "goal_paused"
		}
		if isTerminalTaskStage(detail.Stage) {
			return "goal_run_ended"
		}
	} else if target.runID != "" && !target.standaloneActionRun {
		runAlive := false
		for _, r := range goal.Runs {
			if strings.TrimSpace(r.RunID) == target.runID && r.FinishedAt == nil && !isTerminalOrPausedRunStatus(r.Status) {
				runAlive = true
				break
			}
		}
		if !runAlive {
			return "goal_run_ended"
		}
	}

	// 2. 核验受控动作目标授权、撤权与驱动可用性。
	iget, err := target.client.InteractionGet(callCtx, uiprotocol.InteractionGetArgs{
		ExpectedWorkspaceID:  target.workspaceID,
		GoalID:               target.goalID,
		ExpectedGoalRevision: target.goalRevision,
	})
	if err != nil {
		if parentCtx.Err() != nil || target.session.Closed() {
			return ""
		}
		return classifyInteractionMonitorError(callCtx, target, err)
	}
	if strings.TrimSpace(iget.InstanceID) != target.instanceID {
		return "backend_changed"
	}
	if iget.GoalStatus == "paused" {
		return "goal_paused"
	}
	if iget.GoalStatus != "active" || iget.GoalRevision != target.goalRevision {
		return "goal_ended"
	}

	now := m.now()
	if target.boundGrantID != "" {
		if _, ok := findLiveActiveGrant(iget.Grants, target.boundGrantID, target.goalID, target.goalRevision, now); !ok {
			return "grant_revoked"
		}
	}
	if target.allowPropose {
		for _, g := range iget.Grants {
			if g.Status != "revoked" && g.RevokedAt == nil {
				continue
			}
			if _, existed := target.baselineRevokedGrants[g.GrantID]; existed {
				continue
			}
			if len(target.allowedDrivers) == 0 || slices.Contains(target.allowedDrivers, strings.TrimSpace(g.DriverID)) {
				return "grant_revoked"
			}
		}
	}
	if len(target.allowedDrivers) > 0 {
		enabledMap := make(map[string]bool, len(iget.Drivers))
		for _, d := range iget.Drivers {
			enabledMap[strings.TrimSpace(d.ID)] = d.Enabled
		}
		for _, dID := range target.allowedDrivers {
			if !enabledMap[dID] {
				return "driver_disabled"
			}
		}
	}
	return ""
}

func classifyInteractionMonitorError(callCtx context.Context, target monitorTarget, err error) string {
	if isBackendChangedErr(err) {
		return "backend_changed"
	}
	if isTransportOrTimeoutErr(err) {
		return "backend_connection_lost"
	}
	var uErr *uiclient.Error
	if errors.As(err, &uErr) {
		switch uErr.Code {
		case uiprotocol.CodeRevisionMismatch, uiprotocol.CodeConflict, uiprotocol.CodeInvalidState, uiprotocol.CodeNotFound:
			if board, bErr := target.client.BoardGet(callCtx, uiprotocol.BoardGetArgs{
				GoalID:        target.goalID,
				IncludeClosed: true,
			}); bErr == nil {
				for _, g := range board.Goals {
					if g.ID != target.goalID {
						continue
					}
					if g.Status == "paused" {
						return "goal_paused"
					}
					if g.Status != "active" {
						return "goal_ended"
					}
					if g.Revision != target.goalRevision {
						return "goal_revision_changed"
					}
				}
				return "goal_ended"
			}
			return "goal_ended"
		case uiprotocol.CodeAccessDenied, uiprotocol.CodeUnauthenticated:
			return "authorization_revoked"
		}
	}
	return "backend_connection_lost"
}

// --- goalEntryHost 生产主线接入方法 ---

// ConfigureInteractionMCP 为默认目标入口宿主注入受控动作 MCP 运行参数（如显式 connection.json、状态目录与轮询间隔）。
func (h *goalEntryHost) ConfigureInteractionMCP(opts GoalInteractionMCPOptions) {
	if h == nil || h.interactionMCP == nil {
		return
	}
	h.interactionMCP.Configure(opts)
}

// OpenInteractionMCP 实现 GoalInteractionMCPHost：为当前目标入口已授权的真实持久目标按需构造受信 teda-mcp 会话。
func (h *goalEntryHost) OpenInteractionMCP(ctx context.Context, req GoalInteractionMCPRequest) (*GoalInteractionMCPSession, error) {
	if h == nil || h.interactionMCP == nil {
		return nil, errors.New("目标入口宿主未初始化受控动作 MCP 能力")
	}
	return h.interactionMCP.OpenInteractionMCP(ctx, req)
}

// ActiveInteractionMCP 实现 GoalInteractionMCPHost：返回当前活跃的受控动作 MCP 会话。
func (h *goalEntryHost) ActiveInteractionMCP() *GoalInteractionMCPSession {
	if h == nil || h.interactionMCP == nil {
		return nil
	}
	return h.interactionMCP.ActiveInteractionMCP()
}

// revokeBySignalChan 在收到父进程信号时立即关闭当前受控动作 MCP 会话与租约。
func (m *goalInteractionMCPManager) revokeBySignalChan(sigCh <-chan os.Signal) func() {
	stopCh := make(chan struct{})
	var once sync.Once
	go func() {
		select {
		case <-sigCh:
			ctx, cancel := context.WithTimeout(context.Background(), interactionTeardownTimeout)
			_ = m.Close(ctx, "parent_signal")
			cancel()
		case <-stopCh:
		}
	}()
	return func() {
		once.Do(func() { close(stopCh) })
	}
}

// RevokeInteractionMCP 实现 GoalInteractionMCPHost：立即停止并撤销当前活跃的受控动作 MCP 会话。
func (h *goalEntryHost) RevokeInteractionMCP(ctx context.Context, reason string) error {
	if h == nil || h.interactionMCP == nil {
		return nil
	}
	return h.interactionMCP.RevokeInteractionMCP(ctx, reason)
}

// RevokeGoalInteractionMCP 实现 GoalInteractionMCPHost：仅停止并撤销绑定到指定目标的受控动作 MCP 会话。
func (h *goalEntryHost) RevokeGoalInteractionMCP(ctx context.Context, goalID, reason string) error {
	if h == nil || h.interactionMCP == nil {
		return nil
	}
	return h.interactionMCP.RevokeGoalInteractionMCP(ctx, goalID, reason)
}

func (h *goalEntryHost) onGoalStartedForInteractionMCP(ctx context.Context, started goalStarted, commandID string) {
	if h == nil || h.interactionMCP == nil {
		return
	}
	h.interactionMCP.RecordStartedGoal(ctx, started, commandID)
}

func (h *goalEntryHost) onGoalStartedWithHostForInteractionMCP(
	ctx context.Context,
	started goalStarted,
	commandID string,
	execHost *goalHost,
	hint GoalL3StageHint,
) {
	if h == nil || h.interactionMCP == nil {
		return
	}
	connPath := findManagedConnectionPathForClient(execHost, started.Client)
	h.interactionMCP.RecordStartedGoalWithContext(ctx, started, commandID, connPath, hint)
}

// CurrentL3MCPContext 实现 GoalL3MCPConsumer：返回宿主 L3 当前维护的脱敏受控工具与证据上下文快照。
func (h *goalEntryHost) CurrentL3MCPContext() GoalL3MCPContext {
	if h == nil || h.interactionMCP == nil || h.interactionMCP.l3 == nil {
		return GoalL3MCPContext{Status: GoalL3MCPIdle, RequiresUserConfirm: true}
	}
	return h.interactionMCP.l3.snapshot()
}

// WaitL3MCPSync 实现 GoalL3MCPConsumer：等待当前已启动目标的宿主 L3 协调器完成至少一轮同步。
func (h *goalEntryHost) WaitL3MCPSync(ctx context.Context) (GoalL3MCPContext, error) {
	if h == nil || h.interactionMCP == nil || h.interactionMCP.l3 == nil {
		return GoalL3MCPContext{Status: GoalL3MCPIdle, RequiresUserConfirm: true}, nil
	}
	return h.interactionMCP.l3.waitSync(ctx)
}

// WaitL3MCPCondition 等待宿主 L3 上下文满足指定谓词（用于确定性上下文监听与测试）。
func (h *goalEntryHost) WaitL3MCPCondition(ctx context.Context, pred func(GoalL3MCPContext) bool) (GoalL3MCPContext, error) {
	if h == nil || h.interactionMCP == nil || h.interactionMCP.l3 == nil {
		return GoalL3MCPContext{Status: GoalL3MCPIdle, RequiresUserConfirm: true}, nil
	}
	return h.interactionMCP.l3.waitCondition(ctx, pred)
}

// SelectGoalInteractionTool 实现 GoalL3MCPConsumer：基于实时 MCP 发现结果确定性选择受控工具与驱动（确认前零执行）。
func (h *goalEntryHost) SelectGoalInteractionTool(req GoalL3ToolSelectionRequest) GoalL3ToolSelectionResult {
	return selectToolFromContext(h.CurrentL3MCPContext(), req)
}

// DiscoverGoalToolsViaMCP 实现 GoalL3MCPConsumer：经真实 MCP 通道按需发现工具、驱动与缺口并刷新 L3 上下文。
func (h *goalEntryHost) DiscoverGoalToolsViaMCP(ctx context.Context, req GoalL3DiscoverRequest) (GoalL3MCPContext, error) {
	if h == nil || h.interactionMCP == nil || h.interactionMCP.l3 == nil {
		return GoalL3MCPContext{Status: GoalL3MCPIdle, RequiresUserConfirm: true}, errors.New("目标入口宿主未初始化 L3 MCP 能力")
	}
	return h.interactionMCP.l3.discoverViaMCP(ctx, req)
}

// ProposeGoalActionViaMCP 实现 GoalL3MCPConsumer：经已授权 MCP 通道提交结构化动作提案（仅待确认预览，确认前零执行）。
func (h *goalEntryHost) ProposeGoalActionViaMCP(ctx context.Context, req GoalL3ProposeRequest) (interactionmcp.ProposeOutput, error) {
	if h == nil || h.interactionMCP == nil || h.interactionMCP.l3 == nil {
		return interactionmcp.ProposeOutput{}, errors.New("目标入口宿主未初始化 L3 MCP 能力")
	}
	return h.interactionMCP.l3.proposeViaMCP(ctx, req)
}

// ConsumeGoalReceiptViaMCP 实现 GoalL3MCPConsumer：经真实 MCP 通道消费脱敏目标执行回执并写入 L3 上下文。
func (h *goalEntryHost) ConsumeGoalReceiptViaMCP(ctx context.Context, receiptID string) (GoalL3ReceiptEvidence, error) {
	if h == nil || h.interactionMCP == nil || h.interactionMCP.l3 == nil {
		return GoalL3ReceiptEvidence{}, errors.New("目标入口宿主未初始化 L3 MCP 能力")
	}
	return h.interactionMCP.l3.consumeReceiptViaMCP(ctx, receiptID)
}

// detectInitialInteractionMCPOptions 从实际入口命令行与环境解析显式后台连接参数（--backend-config 或 --backend URL + TEDA_BACKEND_TOKEN），
// 并严格绑定到初始握手实例标识。本函数仅记录受信连接参数，绝不在普通对话阶段启动 teda-mcp。
func detectInitialInteractionMCPOptions(args []string, caps uiprotocol.CapabilitiesOut) GoalInteractionMCPOptions {
	var chatArgs []string
	if len(args) > 0 {
		switch {
		case args[0] == "chat":
			chatArgs = args[1:]
		case strings.HasPrefix(args[0], "-"):
			chatArgs = args
		}
	}
	parsed, helped, err := parseChatFlags(chatArgs)
	if err != nil || helped {
		return GoalInteractionMCPOptions{}
	}
	instID := strings.TrimSpace(caps.InstanceID)
	if parsed.backendConfig != "" {
		return GoalInteractionMCPOptions{
			NativeConnectionPath:    parsed.backendConfig,
			NativeBackendInstanceID: instID,
		}
	}
	if explicit := explicitBackendURL(parsed.backendURL); explicit != "" {
		if tok := strings.TrimSpace(os.Getenv(backendlaunch.TokenEnv)); tok != "" {
			return GoalInteractionMCPOptions{
				NativeBackendURL:        explicit,
				NativeBackendToken:      tok,
				NativeBackendInstanceID: instID,
			}
		}
	}
	return GoalInteractionMCPOptions{}
}

// detectInitialInteractionMCPOptionsForClient 为真实默认入口与显式连接统一构造原生 MCP 桥接配置：
//  1. 显式 --backend-config PATH 或 --backend URL / TEDA_BACKEND_URL 优先沿用原显式配置；
//  2. 若当前工程已登记受管共享后台且其 0600 connection.json 与初始握手实例严格一致，复用该私有连接文件；
//  3. 若为裸命令 teda 在空白未登记工程私起的当前进程回环后台，直接绑定受信 NativeClient（令牌严封于 Client 内，
//     绝不落盘、绝不复制给顾问、绝不生成多余 config.yaml 或暴露到进程参数/UI）；
//  4. 所有真实入口均设置 RequireMCP=true，确保确需调用的受控动作提案必须经真实 teda-mcp 核验，缺失或拒绝时绝不走直调兜底。
func detectInitialInteractionMCPOptionsForClient(
	args []string,
	client *uiclient.Client,
	caps uiprotocol.CapabilitiesOut,
	root string,
) GoalInteractionMCPOptions {
	if explicit := detectInitialInteractionMCPOptions(args, caps); explicit.NativeConnectionPath != "" || explicit.NativeBackendURL != "" {
		explicit.RequireMCP = true
		return explicit
	}
	instID := strings.TrimSpace(caps.InstanceID)
	if instID == "" && client != nil {
		instID = strings.TrimSpace(client.InstanceID())
	}
	if cleanRoot := strings.TrimSpace(root); cleanRoot != "" && instID != "" {
		if paths, err := backendlaunch.LocateManaged(cleanRoot); err == nil && strings.TrimSpace(paths.ConnectionPath) != "" {
			if nc, rErr := interactionbridge.ReadNativeConnectionFile(paths.ConnectionPath); rErr == nil && nc.BackendInstanceID == instID {
				return GoalInteractionMCPOptions{
					NativeConnectionPath:    paths.ConnectionPath,
					NativeBackendInstanceID: instID,
					RequireMCP:              true,
				}
			}
		}
	}
	if client != nil && instID != "" {
		if pinned := strings.TrimSpace(client.InstanceID()); pinned == "" || pinned == instID {
			if baseURL, err := client.BaseURL(); err == nil {
				if _, vErr := interactionbridge.ValidateLoopbackURL(baseURL); vErr == nil {
					return GoalInteractionMCPOptions{
						NativeClient:            client,
						NativeBackendInstanceID: instID,
						RequireMCP:              true,
					}
				}
			}
		}
	}
	return GoalInteractionMCPOptions{
		RequireMCP: true,
	}
}

func findManagedConnectionPathForClient(host *goalHost, client *uiclient.Client) string {
	if host == nil || client == nil {
		return ""
	}
	host.mu.Lock()
	defer host.mu.Unlock()
	for i := len(host.managedHandles) - 1; i >= 0; i-- {
		h := host.managedHandles[i]
		if h != nil && h.Client == client {
			return strings.TrimSpace(h.Paths.ConnectionPath)
		}
	}
	return ""
}

func (h *goalEntryHost) closeInteractionMCP(reason string) error {
	if h == nil || h.interactionMCP == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), interactionTeardownTimeout)
	defer cancel()
	return h.interactionMCP.Close(ctx, reason)
}

// watchInteractionMCPSignals 为实际主对话入口注册父进程信号清理，确保收到 SIGINT/SIGTERM 时
// 立即停止受控动作 teda-mcp 子进程、撤销服务端租约并删除临时凭据。
func (h *goalEntryHost) watchInteractionMCPSignals() func() {
	if h == nil || h.interactionMCP == nil {
		return func() {}
	}
	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	stopWatcher := h.interactionMCP.revokeBySignalChan(sigCh)
	var stopOnce sync.Once
	return func() {
		stopOnce.Do(func() {
			signal.Stop(sigCh)
			stopWatcher()
		})
	}
}

// --- 辅助函数 ---

func extractStartedRunStep(res uiprotocol.GoalsStartOut) (string, string) {
	if res.Task != nil {
		var runID, stepID string
		if n := len(res.Task.Runs); n > 0 {
			runID = strings.TrimSpace(res.Task.Runs[n-1].Run)
		}
		if res.Task.CodingSOP != nil {
			for _, node := range res.Task.CodingSOP.Nodes {
				if isActiveCodingSOPNodeStatus(node.Status) && strings.TrimSpace(node.ID) != "" {
					stepID = strings.TrimSpace(node.ID)
					break
				}
			}
			if stepID == "" {
				stepID = strings.TrimSpace(res.Task.CodingSOP.NextNodeID)
			}
		}
		if stepID == "" && strings.TrimSpace(res.Task.Stage) != "" && !isTerminalTaskStage(res.Task.Stage) {
			stepID = "stage:" + strings.TrimSpace(res.Task.Stage)
		}
		return runID, stepID
	}
	if res.Presales != nil && strings.TrimSpace(res.Presales.RunID) != "" {
		return strings.TrimSpace(res.Presales.RunID), ""
	}
	return "", ""
}

func findLiveActiveGrant(grants []uiprotocol.InteractionGrant, grantID, goalID string, goalRev uint64, now time.Time) (uiprotocol.InteractionGrant, bool) {
	for _, g := range grants {
		if g.GrantID != grantID {
			continue
		}
		if g.GoalID != goalID || g.GoalRevision != goalRev {
			return uiprotocol.InteractionGrant{}, false
		}
		if g.Status != "active" || g.RevokedAt != nil {
			return uiprotocol.InteractionGrant{}, false
		}
		if !g.ExpiresAt.IsZero() && !now.Before(g.ExpiresAt) {
			return uiprotocol.InteractionGrant{}, false
		}
		if len(g.Scopes) == 0 {
			return uiprotocol.InteractionGrant{}, false
		}
		return g, true
	}
	return uiprotocol.InteractionGrant{}, false
}

func cleanUniqueDriverIDs(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	for _, raw := range in {
		id := strings.TrimSpace(raw)
		if id == "" || slices.Contains(out, id) {
			continue
		}
		out = append(out, id)
	}
	slices.Sort(out)
	return out
}

func isTerminalTaskStage(stage string) bool {
	switch strings.TrimSpace(stage) {
	case "succeeded", "failed", "verification_failed", "canceled", "cancelled", "completed", "stopped":
		return true
	}
	return false
}

func isTerminalOrPausedRunStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "completed", "succeeded", "failed", "canceled", "cancelled", "stopped", "paused", "closed":
		return true
	}
	return false
}

func isActiveCodingSOPNodeStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "running", "in_progress", "awaiting_approval", "awaiting_permission", "pending", "active":
		return true
	}
	return false
}
