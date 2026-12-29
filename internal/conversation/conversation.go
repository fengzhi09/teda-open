// Package conversation 持有独立于 Task 的基础 Agent 对话。每个 Conversation 拥有一个 ACP 进程与
// session，由 Owner 根上下文派生的单 goroutine 串行处理 turn；请求上下文不控制模型调用。
package conversation

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"teda/internal/roleprompt"
	"time"

	"github.com/caelis-labs/acp-go-sdk"
	"teda/internal/goalbook"
	"teda/internal/l3model"
	"teda/internal/uiprotocol"
)

// Stage 是会话生命周期；同一会话同时只有一个在途 prompt，closed 是终态。
// cancelled 表示本轮被用户中断且基础 Agent 已确认停止：转录保留，同一会话可直接开始下一轮。
const (
	StageStarting    = "starting"
	StageResponding  = "responding"
	StageIdle        = "idle"
	StageCancelled   = "cancelled"
	StageFailed      = "failed"
	StageClosed      = "closed"
	CommandIDMaxLen  = 64
	TextMaxBytes     = 8192
	MaxEntries       = 400
	MaxTextBytes     = 256 * 1024
	MaxConversations = 16
	// MaxTurnBytes 限制单轮内 session/update 的投射文本与每条更新的固定开销，不是 wire 字节；
	// 超出即失败而不是丢块后谎称空闲。真实输入流总量由 MaxStreamBytes 保护。
	MaxTurnBytes = 64 * 1024
	// MaxReceipts 限制空 conversation_ref 时按 command_id 找回首发的内存索引。
	MaxReceipts = 256

	reserveBytes   = 1024
	updateOverhead = 96
)

// 时限与关闭上限；聊天单轮默认不设隐式硬截断（0 表示由上下文与主动取消控制），
// 仅保留协议握手、取消回执与进程回收的有界上限。
var (
	initTimeout  = 30 * time.Second
	turnTimeout  time.Duration
	joinTimeout  = 3 * time.Second
	closeTimeout = 8 * time.Second
	// cancelAckTimeout 是发出 session/cancel 后等待本轮返回的上限；超时按停止未确认处理并断开该 peer。
	cancelAckTimeout = 6 * time.Second
)

// Entry 是有界转录中的一条记录。
type Entry struct {
	CreatedAt string `json:"created_at,omitempty"` // 首次写入时的 UTC 时间。旧记录未知时省略。
	Seq       int    `json:"seq"`
	Kind      string `json:"kind"` // user | assistant | status | error | detail
	Text      string `json:"text"`
	// Detail 是独立于正文的中文详情块；仅在当前视图投影，旧视图按状态摘要兼容。
	Detail         *EntryDetail `json:"detail,omitempty"`
	PlanningAction string       `json:"planning_action,omitempty"`
}

// EntryDetailKind 是独立详情块的类型。
const (
	EntryDetailBoundary  = "boundary"
	EntryDetailModel     = "model"
	EntryDetailReasoning = "reasoning"
)

// EntryDetail 是正文之外可按需展开的中文事实详情：真实权限/隔离边界，或模型正文提及的换模。
// Summary 必须独立可读并保留敏感差异；Body 提供完整核对信息。
type EntryDetail struct {
	Kind           string          `json:"kind"`
	Level          string          `json:"level,omitempty"` // info | warning | danger
	Title          string          `json:"title"`
	Summary        string          `json:"summary"`
	Body           string          `json:"body"`
	RequestedModel string          `json:"requested_model,omitempty"`
	ServedModel    string          `json:"served_model,omitempty"`
	Boundary       *BoundaryStatus `json:"boundary,omitempty"`
}

// Agent 是后台登记的固定启动方式；界面只能引用 Ref，不能传路径或 argv。
type Agent struct {
	Ref     string
	Label   string
	Program string
	Args    []string
}

// Agents 返回受信启动登记，不自动下载或更换模型。
func Agents() []Agent {
	return []Agent{
		{Ref: "mcode", Label: "mcode", Program: "mcode", Args: []string{"acp"}},
		{Ref: codexRef, Label: "Codex（只读模式）", Program: "codex-acp"},
	}
}

// AgentStatus 是公开给界面的可用状态，不含凭据或宿主路径。
type AgentStatus struct {
	Ref               string          `json:"ref"`
	Label             string          `json:"label"`
	Available         bool            `json:"available"`
	UnavailableReason string          `json:"unavailable_reason,omitempty"`
	DefaultModel      string          `json:"default_model"`
	Boundary          *BoundaryStatus `json:"boundary,omitempty"`
}

// Statuses 报告登记 Agent 是否存在；模型不在此探测。
func Statuses() []AgentStatus {
	out := make([]AgentStatus, 0, 2)
	for _, a := range Agents() {
		b := staticAgentBoundary(a.Ref, false)
		st := AgentStatus{Ref: a.Ref, Label: a.Label, Boundary: &b}
		self, _ := os.Executable() // 失败时只禁用随附适配器分支
		if _, reason := resolve(a, self); reason != "" {
			st.UnavailableReason = reason
		} else {
			st.Available = true
		}
		out = append(out, st)
	}
	return out
}

// 稳定错误；文本不含进程输出、密钥或宿主路径。
var (
	ErrNotFound = errors.New("conversation: 未找到该会话")
	ErrClosed   = errors.New("conversation: 会话已关闭")
	ErrBusy     = errors.New("conversation: 会话正在回复，请等待或关闭")
	ErrConflict = errors.New("conversation: 同一 command_id 或会话与既有内容不一致")
	ErrAgent    = errors.New("conversation: 基础 Agent 不可用")
	ErrLimit    = errors.New("conversation: 对话数或文本超过上限，请开始新对话")
	ErrFailed   = errors.New("conversation: 本轮未能完成")
	ErrCanceled = errors.New("conversation: 本轮已取消")
	// ErrStale 表示要取消的轮次已结束或不是当前在途轮次；此时没有发出任何取消。
	ErrStale     = errors.New("conversation: 该轮已结束或不是当前在途轮次，未发送取消")
	ErrNoAgent   = errors.New("conversation: 会话尚未绑定基础 Agent")
	ErrNotAdvert = errors.New("conversation: Agent 未能进入 plan 模式")
	ErrNoRef     = errors.New("conversation: 无法生成会话引用，请重试")
	ErrOffer     = errors.New("conversation: 聊天入口已移除旧开工确认，请通过正式目标提议核对并启动")
)

// errPlan 表示 Agent 公开了 permissionMode=plan 但拒绝切换；此时不回落到更高权限的默认模式。
var errPlan = errors.New("conversation: plan mode rejected")

// Owner 由后台 Service 持有；它的 ctx 决定全部 Agent 子进程寿命。
type Owner struct {
	ctx    context.Context
	cancel context.CancelFunc
	// executable 一次给出受信 Agent 的程序、参数与附加环境；测试替换为离线夹具。
	executable func(Agent) (launch, error)
	// adviser 启用正式顾问提议模式；只在任何对话开始前由 EnableGoalAdviser 设置，之后只读。
	adviser      bool
	adviserLabel string
	// l3Config / l3Client 持有可选的独立 L3 模型或固定顾问模型配置。
	l3Config l3model.Config
	l3Client *l3model.Client
	// sandboxCfg 持有可选的可信 BoxLite 操作系统沙箱配置；零值表示未启用 BoxLite 沙箱。
	sandboxCfg AdviserSandboxConfig
	// procGuardHelper 持有可选的受管进程树看护 helper 配置（支持拥有者 SIGKILL 后清扫包装孙进程）。
	procGuardHelper    ProcGuardHelperConfig
	procGuardHelperSet bool
	// procs 维护本 Owner 启动的全部顾问/基础 Agent 进程所有权与停止确认清单。
	procs *processRegistry
	// wrapPeerProcess 仅供同包测试注入不可中断/迟退进程模拟，生产始终为 nil。
	wrapPeerProcess func(peerProcess) peerProcess
	// turnTimeout 是可选的聊天单轮显式时限，统一作用于独立模型与 ACP；<=0 表示不设默认硬截断。
	turnTimeout time.Duration
	// mcpResolver 是可选的动态 MCP 服务解析回调，在每次新建原生 ACP session 前实时调用（mu 下读写）。
	mcpResolver func(ctx context.Context, workspaceID, goalID string) []acp.McpServer
	// workspaceID 是本 Owner 所属固定工作区标识，仅随解析回调透传，用于跨工作区隔离核验。
	workspaceID string

	mu              sync.Mutex
	convs           map[string]*Conversation
	recent          map[string]string // agent\x00commandID -> conversation ref
	order           []string
	closed          bool
	lastCloseReport CloseReport
	wg              sync.WaitGroup
}

// NewOwner 用后台根上下文创建。ctx 结束时各会话 goroutine 自行清理；Close 负责有界 join。
func NewOwner(ctx context.Context) *Owner {
	octx, cancel := context.WithCancel(ctx)
	return &Owner{
		ctx:    octx,
		cancel: cancel,
		procs:  newProcessRegistry(),
		convs:  map[string]*Conversation{},
		recent: map[string]string{},
		executable: func(a Agent) (launch, error) {
			self, _ := os.Executable()
			l, reason := resolve(a, self)
			if reason != "" {
				return launch{}, ErrAgent
			}
			return l, nil
		},
	}
}

// SetTurnTimeout 显式设置聊天单轮时限，统一作用于独立推理模型与 ACP 基础 Agent；
// <=0 表示不设默认硬截断，仅由上下文与主动取消控制。
func (o *Owner) SetTurnTimeout(d time.Duration) {
	if d < 0 {
		d = 0
	}
	o.mu.Lock()
	o.turnTimeout = d
	o.mu.Unlock()
}

// SetMCPServerResolver 设置动态 MCP 服务解析回调：每次创建原生 ACP session 前实时调用，
// 由回调按当前有效授权返回列表（撤权后新会话立即得到空列表）；传 nil 表示不注入任何 MCP 服务。
func (o *Owner) SetMCPServerResolver(fn func(ctx context.Context, workspaceID, goalID string) []acp.McpServer) {
	if o == nil {
		return
	}
	o.mu.Lock()
	o.mcpResolver = fn
	o.mu.Unlock()
}

// SetWorkspaceID 设置当前 Owner 的工作区标识，供 SetMCPServerResolver 回调核对工作区边界。
func (o *Owner) SetWorkspaceID(id string) {
	if o == nil {
		return
	}
	o.mu.Lock()
	o.workspaceID = strings.TrimSpace(id)
	o.mu.Unlock()
}

// TurnTimeout 返回当前显式配置的聊天单轮时限；0 表示未设硬截断。
func (o *Owner) TurnTimeout() time.Duration {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.turnTimeout
}

func (o *Owner) effectiveTurnTimeout() time.Duration {
	o.mu.Lock()
	d := o.turnTimeout
	o.mu.Unlock()
	if d > 0 {
		return d
	}
	if turnTimeout > 0 {
		return turnTimeout
	}
	return 0
}

func (o *Owner) withTurnTimeout(parent context.Context) (context.Context, context.CancelFunc) {
	if d := o.effectiveTurnTimeout(); d > 0 {
		return context.WithTimeout(parent, d)
	}
	return context.WithCancel(parent)
}

// Conversation 持有一个 ACP 进程、一个 session 和串行 turn 通道，并充当 SDK 的 Client 回调。
// 锁顺序固定为 Owner.mu -> c.mu；SDK 回调只取 c.mu，持有 c.mu 时绝不调用 SDK。
type Conversation struct {
	managerScope string // Immutable after registration with the Owner.
	goalContext  *GoalConsultation
	routeScope   string
	goalScoped   bool // Access to model context remains with the originating session.
	ref          string
	agent        string
	adviser      bool
	ctx          context.Context
	cancel       context.CancelFunc
	// ch 缓存待处理的单条输入，done 在 loop 退出时关闭；两者都在 mu 下读写。
	ch   chan turnReq
	done chan struct{}

	mu       sync.Mutex
	stage    string
	lastErr  string
	entries  []Entry
	nextSeq  int
	bytes    int
	lastID   string
	receipts map[string]turnReceipt
	// goalOffer 是顾问模式当前有效的正式目标提议；新轮次、取消、失败与关闭都会清空，旧提议不可复用。
	goalOffer *GoalOffer
	// actionOffer 是顾问模式当前有效的受控动作提议；新轮次、取消、失败与关闭都会清空，旧提议不可复用。
	actionOffer   *ActionOffer
	actionTurnCtx *AdviserActionContext
	// draftID 与 draftQuestion 绑定本会话当前草稿的唯一待答问题；防滞后、重复、跨草稿与队列误答。
	draftID              string
	draftQuestionSeq     uint64
	draftQuestion        *DraftQuestion
	draftQuestionHistory map[string]draftQuestionRecord
	draftQuestionOrder   []string
	draftCancelNote      string
	// 顾问模式流式隔离：offerOpen 表示尾段已开始，其后文本只进 offerBuf；adviserHold 暂缓可能是标记前缀的末尾。
	offerOpen           bool
	adviserTailKind     adviserTailKind
	adviserAskAllowed   bool
	offerBuf            strings.Builder
	adviserHold         string
	adviserVisible      int
	boundaryDetailShown string
	boundaryDetailOnce  bool
	// pendingDetails 是等待本轮正文结束后再追加的独立中文详情（真实边界、模型正文提及的换模），
	// 避免权限日志先于用户任务与方案刷屏。
	pendingDetails []EntryDetail
	// mcodeHold 是非顾问流式路径中末尾可能是完整 mcode 换模通知的暂缓文本，绝不先入转录再删除。
	mcodeHold       string
	turnPermWarned  bool
	turnToolWarned  bool
	boundary        *BoundaryStatus
	lastProc        *ProcessRecord
	boxLiteChecking bool
	// turnCancel 是当前轮次的独立取消信号，cancelAsked 记录本轮是否已发出取消；submit 为每轮重新建立。
	turnCancel  *cancelSignal
	cancelAsked bool
	// 以下字段由 SDK 回调与 turn 写入。
	rootID         string
	agentName      string
	now            func() time.Time
	activity       turnActivity
	lastActivityAt time.Time
	active         *activePrompt
	turnBytes      int
	turnText       int
	over           bool
	assistantOpen  bool
	turnAssistant  strings.Builder
	// 独立 L3 模型会话历史与最近一轮用量。
	l3History   []l3model.Message
	boxLiteGoal string
	lastUsage   *l3model.Usage
}

func newConversation(ctx context.Context, ref, agent string, adviser bool) *Conversation {
	cctx, cancel := context.WithCancel(ctx)
	return &Conversation{ref: ref, agent: agent, adviser: adviser, ctx: cctx, cancel: cancel, ch: make(chan turnReq, 1),
		stage: StageIdle, receipts: map[string]turnReceipt{}, draftID: newDraftID(),
		draftQuestionHistory: map[string]draftQuestionRecord{}}
}

// adviserMode 报告本会话是否运行在正式顾问提议模式；会话创建后不再变化。
func (c *Conversation) adviserMode() bool { return c.adviser }

// Snapshot 是 ui.chat.send/get 返回的有界全量快照。
type Snapshot struct {
	Profession      *uiprotocol.ProfessionVersion `json:"profession,omitempty"`
	ConversationRef string                        `json:"conversation_ref"`
	AgentRef        string                        `json:"agent_ref"`
	Stage           string                        `json:"stage"`
	LastCommandID   string                        `json:"last_command_id"`
	GoalOffer       *GoalOffer                    `json:"goal_offer,omitempty"`
	ActionOffer     *ActionOffer                  `json:"action_offer,omitempty"`
	DraftQuestion   *DraftQuestion                `json:"draft_question,omitempty"`
	Entries         []Entry                       `json:"entries"`
	Error           string                        `json:"error,omitempty"`
	Activity        *Activity                     `json:"activity,omitempty"`
	Usage           *l3model.Usage                `json:"usage,omitempty"`
	Boundary        *BoundaryStatus               `json:"boundary,omitempty"`
	Process         *ProcessRecord                `json:"process,omitempty"`
	GoalContext     *GoalConsultation             `json:"-"`
	Proposing       bool                          `json:"-"`
	GoalID          string                        `json:"-"`
	managerScope    string
	goalScoped      bool
}

// VisibleInScope checks the originating scope for a conversation that has seen goal facts.
func (s Snapshot) VisibleInScope(scope string) bool {
	return !s.goalScoped || s.managerScope == scope
}

func (c *Conversation) snapshotLocked() Snapshot {
	out := Snapshot{
		ConversationRef: c.ref,
		AgentRef:        c.agent,
		Stage:           c.stage,
		LastCommandID:   c.lastID,
		GoalOffer:       cloneGoalOffer(c.goalOffer),
		ActionOffer:     cloneActionOffer(c.actionOffer),
		DraftQuestion:   cloneDraftQuestion(c.draftQuestion),
		Entries:         []Entry{},
		Activity:        c.snapshotActivityLocked(),
		Usage:           cloneUsage(c.lastUsage),
		Boundary:        cloneBoundaryStatus(c.boundary),
		Process:         cloneProcessRecord(c.lastProc),
		GoalContext:     c.goalContext,
		Proposing:       c.receipts[c.lastID].proposeGoal,
		GoalID:          c.receipts[c.lastID].goalID,
		managerScope:    c.managerScope,
		goalScoped:      c.goalScoped,
	}
	if v := c.receipts[c.lastID].profession; v != nil {
		version := *v
		out.Profession = &version
	}
	out.Entries = append(out.Entries, c.entries...)
	// 活跃或成功轮次不报告旧错误。关闭后仍可查询未确认的顾问回收。
	if c.stage == StageFailed {
		out.Error = c.lastErr
	} else if c.stage == StageClosed && c.boxLiteStopUnconfirmedLocked() {
		out.Error = boxLiteStopUnconfirmedDetail(c.lastProc.Handle)
	}
	return out
}

func (c *Conversation) appendLocked(kind, text string, join bool) {
	n := len(c.entries)
	if join && n > 0 && c.entries[n-1].Kind == kind {
		c.entries[n-1].Text += text
	} else {
		c.nextSeq++
		c.entries = append(c.entries, Entry{Seq: c.nextSeq, Kind: kind, Text: text, CreatedAt: c.nowTime().UTC().Format(time.RFC3339Nano)})
	}
	c.bytes += len(text)
}

// appendDetailLocked 追加一条独立中文详情；正文只放摘要，完整核对信息进入 Detail.Body。
func (c *Conversation) appendDetailLocked(d EntryDetail) {
	cost := len(d.Title) + len(d.Body) + len(d.RequestedModel) + len(d.ServedModel) + 256
	if c.bytes+cost > MaxTextBytes-reserveBytes || len(c.entries) >= MaxEntries-1 {
		return
	}
	c.appendLocked("detail", d.Summary, false)
	c.entries[len(c.entries)-1].Detail = &d
	c.bytes += cost
}

// queueBoundaryDetailLocked 记录真实权限/隔离边界详情；同一会话同一边界只展示一次，边界变化时展示新状态。
// 只排队不立即追加，等本轮正文结束后再落到转录，避免权限日志先于用户任务与方案刷屏。
func (c *Conversation) queueBoundaryDetailLocked(b BoundaryStatus, msg string) {
	sig := b.Level + "|" + b.OSSandboxBackend + "|" + b.CLIToolBoundary + "|" + msg
	if c.boundaryDetailOnce && c.boundaryDetailShown == sig {
		return
	}
	c.boundaryDetailOnce = true
	c.boundaryDetailShown = sig
	// 同一轮内边界状态变化时只保留最新一条，避免重复详情。
	for i := range c.pendingDetails {
		if c.pendingDetails[i].Kind == EntryDetailBoundary {
			c.pendingDetails = append(c.pendingDetails[:i], c.pendingDetails[i+1:]...)
			break
		}
	}
	prefix := ""
	if c.adviserMode() {
		prefix = adviserInitialStatus + " "
	}
	c.pendingDetails = append(c.pendingDetails, EntryDetail{
		Kind:     EntryDetailBoundary,
		Level:    boundaryDetailLevel(b),
		Title:    "权限与隔离边界",
		Summary:  prefix + boundarySummary(b),
		Body:     boundaryDetailBody(b, msg),
		Boundary: cloneBoundaryStatus(&b),
	})
}

// queueModelNoticeDetailLocked 把模型正文末尾的换模通知转成未核实中文详情；绝不把模型文本当作真实路由。
func (c *Conversation) queueModelNoticeDetailLocked(notices []mcodeNotice) {
	if len(notices) == 0 {
		return
	}
	last := notices[len(notices)-1]
	for _, existing := range c.pendingDetails {
		if existing.Kind == EntryDetailModel && existing.RequestedModel == last.Requested && existing.ServedModel == last.Served {
			return
		}
	}
	summary := "模型正文提及换模（未核实）：请求 " + last.Requested + "，实际由 " + last.Served + " 提供；TEDA 未据此切换模型或授权。"
	body := "基础 Agent 在回答末尾附带了模型替换说明：请求模型 " + last.Requested + "，实际提供方 " + last.Served + "。\n" +
		"该内容来自模型正文，不是宿主核实的真实路由；TEDA 未据此切换模型、授予权限或改变执行档位。实际模型以连接与用量回报为准。"
	if len(notices) > 1 {
		body += fmt.Sprintf("\n该通知在末尾重复出现 %d 次，已全部从正文剥离。", len(notices))
	}
	c.pendingDetails = append(c.pendingDetails, EntryDetail{
		Kind:           EntryDetailModel,
		Level:          "warning",
		Title:          "模型路由提示（未核实）",
		Summary:        summary,
		Body:           body,
		RequestedModel: last.Requested,
		ServedModel:    last.Served,
	})
}

// queueModelNoticeFromTailLocked 处理协议标记之后尾段里的完整 mcode 换模通知。
func (c *Conversation) queueModelNoticeFromTailLocked(raw string) {
	if raw == "" {
		return
	}
	if _, notices := splitTrailingMcodeNotices(strings.ReplaceAll(raw, "\r\n", "\n")); len(notices) > 0 {
		c.queueModelNoticeDetailLocked(notices)
	}
}

func (c *Conversation) flushPendingDetailsLocked() {
	if len(c.pendingDetails) == 0 {
		return
	}
	details := c.pendingDetails
	c.pendingDetails = nil
	for _, d := range details {
		c.appendDetailLocked(d)
	}
}

// flushMcodeHoldLocked 在非顾问流式路径结算暂缓的末尾文本：完整通知转为未核实详情，
// 其余（含不完整前缀）按正文原样保留。
func (c *Conversation) flushMcodeHoldLocked() {
	if c.mcodeHold == "" {
		return
	}
	hold := c.mcodeHold
	c.mcodeHold = ""
	kept, notices := splitTrailingMcodeNotices(hold)
	if len(notices) > 0 {
		c.queueModelNoticeDetailLocked(notices)
	}
	if kept == "" || c.bytes+len(kept) > MaxTextBytes-reserveBytes || len(c.entries) >= MaxEntries-1 {
		return
	}
	c.turnAssistant.WriteString(kept)
	c.appendLocked("assistant", kept, c.assistantOpen)
	c.assistantOpen = true
}

func boundaryDetailLevel(b BoundaryStatus) string {
	switch b.Level {
	case BoundaryUnverifiedHost:
		return "danger"
	case BoundaryProtocolReadOnly:
		return "warning"
	default:
		return "info"
	}
}

func cliBoundaryLabel(v string) string {
	switch v {
	case CLIBoundaryVerifiedReadOnly:
		return "已核实只读"
	case CLIBoundaryVerifiedPlan:
		return "已请求 plan 模式"
	case CLIBoundaryNoneNeeded:
		return "无需（独立模型）"
	default:
		return "未核实"
	}
}

func boundarySummary(b BoundaryStatus) string {
	switch {
	case b.Level == BoundaryIndependentModel:
		return "权限与隔离边界：独立 L3 模型不直接调用工具。仅当目标已授权时，TEDA 才按需执行本机 MCP 只读查询。"
	case b.OSSandboxVerified:
		backend := b.OSSandboxBackend
		if backend == "" {
			backend = "未标明后端"
		}
		return "权限与隔离边界：已核实可信操作系统沙箱（" + backend + "）；CLI 工具边界：" + cliBoundaryLabel(b.CLIToolBoundary) + "；未授原生工具权限。"
	default:
		return "权限与隔离边界：未启用操作系统沙箱；CLI 工具边界：" + cliBoundaryLabel(b.CLIToolBoundary) + "；以宿主用户运行，可能访问工程与本机配置。"
	}
}

func boundaryDetailBody(b BoundaryStatus, msg string) string {
	var sb strings.Builder
	if strings.TrimSpace(msg) != "" {
		sb.WriteString(strings.TrimSpace(msg))
		sb.WriteString("\n")
	} else if b.Level == BoundaryIndependentModel {
		return "独立 L3 模型不启动原生 CLI，也不直接读取工程文件。\n" +
			"在本机模型的目标对话中，TEDA 仅在当前目标、套件和职业符合宿主授权时，按需执行本机 MCP 只读查询。模型不能自行授权。\n" +
			"授权不代表已经调用。最近一次查询的工具、时间和结果状态可在目标的职业包中查看。"
	}
	sb.WriteString("核对项：操作系统沙箱=")
	if b.OSSandboxVerified {
		sb.WriteString("已核实")
		if b.OSSandboxBackend != "" {
			sb.WriteString("（" + b.OSSandboxBackend + "）")
		}
	} else {
		sb.WriteString("未核实")
	}
	sb.WriteString("；CLI 工具边界=" + cliBoundaryLabel(b.CLIToolBoundary))
	sb.WriteString("；协议权限请求=")
	if b.ProtocolPermRejected {
		sb.WriteString("已拒绝")
	} else {
		sb.WriteString("未拒绝")
	}
	sb.WriteString("；工作目录=")
	if b.EmptyWorkDir {
		sb.WriteString("空目录")
	} else {
		sb.WriteString("非空目录")
	}
	if b.RiskSummary != "" {
		sb.WriteString("\n风险：" + b.RiskSummary)
	}
	if b.RecommendIndependent {
		sb.WriteString("\n建议：推荐配置独立 L3 模型（l3-model）。")
	}
	return sb.String()
}

func (c *Conversation) failLocked(msg string) {
	c.assistantOpen = false
	c.flushMcodeHoldLocked()
	c.resetOfferStateLocked()
	c.flushPendingDetailsLocked()
	c.clearActivityLocked()
	c.appendLocked("error", msg, false)
	c.lastErr, c.stage = msg, StageFailed
}

// cancelLocked 把本轮结算为 cancelled：只收尾状态并追加一条可见说明，转录保留，会话与 peer 继续复用。
func (c *Conversation) cancelLocked(msg string) {
	c.assistantOpen = false
	c.flushMcodeHoldLocked()
	c.resetOfferStateLocked()
	c.flushPendingDetailsLocked()
	c.clearActivityLocked()
	c.appendLocked("status", msg, false)
	c.stage = StageCancelled
}

// cancelFiredLocked 报告当前轮的取消信号是否已发出。
func (c *Conversation) cancelFiredLocked() bool {
	return c.turnCancel != nil && c.turnCancel.fired()
}

// cancelBeforeSend 供串行 loop 在发出 prompt 前调用：本轮已取消则结算并返回 true，调用方不得派发。
func (c *Conversation) cancelBeforeSend() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.cancelFiredLocked() || c.stage == StageClosed {
		return false
	}
	c.cancelLocked(cancelBeforeSendMsg)
	return true
}

// cancelSignal 是一轮独立的取消信号：随本轮建立、随本轮作废，迟到的取消请求找不到它。
type cancelSignal struct {
	done chan struct{}
	once sync.Once
}

func newCancelSignal() *cancelSignal { return &cancelSignal{done: make(chan struct{})} }

// fire 至多生效一次。
func (s *cancelSignal) fire() { s.once.Do(func() { close(s.done) }) }

// fired 报告取消是否已发出。
func (s *cancelSignal) fired() bool {
	select {
	case <-s.done:
		return true
	default:
		return false
	}
}

// close 把会话置为 closed 终态并取消其 ctx；幂等，迟到的状态写入一律被 closed 挡住。
func (c *Conversation) close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stage = StageClosed
	c.assistantOpen = false
	c.archiveDraftQuestionLocked(goalbook.QuestionExpired)
	c.draftCancelNote = ""
	c.resetOfferStateLocked()
	c.clearActivityLocked()
	c.cancel()
}

// Send 校验并接收一条普通命令，立即返回快照；模型调用由 Owner 根上下文继续。
func (o *Owner) Send(agentRef, convRef, commandID, text string) (Snapshot, error) {
	return o.SendWithOptions(agentRef, convRef, commandID, text, SendOptions{})
}

// SendWithOptions 校验并接收一条普通命令或结构化草稿问题答复/取消，立即返回快照；
// 正式答复会回到同一顾问续接；取消会同步结案且不触发模型调用；同 command_id 同载荷幂等重放。
func (o *Owner) SendWithOptions(agentRef, convRef, commandID, text string, opts SendOptions) (Snapshot, error) {
	commandID, err := o.validateSendArgs(convRef, commandID, text, opts)
	if err != nil {
		return Snapshot{}, err
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed {
		return Snapshot{}, ErrClosed
	}
	c := o.convs[convRef]
	if convRef == "" {
		if ref, ok := o.recent[chatRecentKey(agentRef, commandID, opts.RouteScope)]; ok {
			c = o.convs[ref]
		}
		if c == nil {
			if opts.OfferID != "" {
				return Snapshot{}, ErrOffer
			}
			if !o.agentAcceptedLocked(agentRef) {
				return Snapshot{}, ErrAgent
			}
			if o.boxLiteSendBlockedLocked(agentRef, nil) {
				return Snapshot{}, ErrStopUnconfirmed
			}
			if len(o.convs) >= MaxConversations {
				return Snapshot{}, ErrLimit
			}
			ref, err := newRef()
			if err != nil {
				return Snapshot{}, err
			}
			c = newConversation(o.ctx, ref, agentRef, o.adviser)
			c.managerScope = opts.ManagerScope
			c.routeScope = opts.RouteScope
			o.convs[ref] = c
		}
	} else if c == nil {
		return Snapshot{}, ErrNotFound
	} else if c.agent != agentRef {
		return Snapshot{}, ErrConflict
	}
	return o.submit(c, commandID, text, opts)
}

// PreflightSend 在任何副作用或预算估算前只读核验一次 SendWithOptions：
// 返回 replay=true 表示同一 command_id 与载荷已受理可直接重放；
// 返回 budgetText 为空且 replay=false 表示本次无需调用模型（例如取消草稿问题），否则为本次估算预算的可见文本。
func (o *Owner) PreflightSend(agentRef, convRef, commandID, text string, opts SendOptions) (replay bool, budgetText string, err error) {
	commandID, err = o.validateSendArgs(convRef, commandID, text, opts)
	if err != nil {
		return false, "", err
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed {
		return false, "", ErrClosed
	}
	c := o.convs[convRef]
	if convRef == "" {
		if ref, ok := o.recent[chatRecentKey(agentRef, commandID, opts.RouteScope)]; ok {
			c = o.convs[ref]
		}
		if c == nil {
			if !o.agentAcceptedLocked(agentRef) {
				return false, "", ErrAgent
			}
			if o.boxLiteSendBlockedLocked(agentRef, nil) {
				return false, "", ErrStopUnconfirmed
			}
			if len(o.convs) >= MaxConversations {
				return false, "", ErrLimit
			}
			return false, text, nil
		}
	} else if c == nil {
		return false, "", ErrNotFound
	} else if c.agent != agentRef {
		return false, "", ErrConflict
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stage == StageClosed {
		return false, "", ErrClosed
	}
	ansKey := draftAnswerFingerprint(opts.DraftAnswer)
	goalID := strings.TrimSpace(opts.GoalID)
	if c.routeScope != opts.RouteScope || (c.adviser && (c.goalScoped || goalID != "") && c.managerScope != opts.ManagerScope) {
		return false, "", ErrNotFound
	}
	if prev, ok := c.receipts[commandID]; ok {
		if prev.text != text ||
			prev.supportsDraftQuestion != opts.SupportsDraftQuestion || prev.supportsDataDisplay != opts.SupportsDataDisplay ||
			prev.answerKey != ansKey || prev.planningAction != opts.PlanningAction || prev.retestSelectionID != opts.RetestSelectionID ||
			prev.goalID != goalID || prev.planningRevision != opts.PlanningRevision ||
			(opts.DraftAnswer == nil && prev.proposeGoal != opts.ProposeGoal) {
			return false, "", ErrConflict
		}
		return true, "", nil
	}
	if c.boxLiteStopUnconfirmedLocked() || o.boxLiteSendBlockedLocked(agentRef, c) {
		return false, "", ErrStopUnconfirmed
	}
	if c.stage == StageStarting || c.stage == StageResponding {
		return false, "", ErrBusy
	}
	if len(c.entries) >= MaxEntries-2 || len(c.receipts) >= MaxReceipts {
		return false, "", ErrLimit
	}
	if opts.DraftAnswer != nil {
		if !c.adviser {
			return false, "", ErrQuestionInvalid
		}
		dq, err := c.matchDraftQuestionLocked(opts.DraftAnswer, goalID)
		if err != nil {
			return false, "", err
		}
		if opts.DraftAnswer.Cancel {
			return false, "", nil
		}
		norm, err := validateDraftAnswer(&dq.Question, *opts.DraftAnswer)
		if err != nil {
			return false, "", err
		}
		transcriptText := formatDraftAnswerTranscript(&dq.Question, norm)
		if c.bytes+len(transcriptText)+reserveBytes > MaxTextBytes {
			return false, "", ErrLimit
		}
		return false, transcriptText, nil
	}
	if c.draftQuestion != nil {
		return false, "", ErrQuestionPending
	}
	if c.bytes+len(text)+reserveBytes > MaxTextBytes {
		return false, "", ErrLimit
	}
	return false, text, nil
}

// submit 在持有 Owner.mu 时调用：同 id 同内容返回原收据，换内容 Conflict，在途 Busy，不匹配 offerID 拒绝；
// 若存在待答草稿问题则拒绝普通消息（防队列误答），结构化答复则原子一次消费并回到同一顾问。
func (o *Owner) submit(c *Conversation, id, text string, opts SendOptions) (Snapshot, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stage == StageClosed {
		return Snapshot{}, ErrClosed
	}
	ansKey := draftAnswerFingerprint(opts.DraftAnswer)
	goalID := strings.TrimSpace(opts.GoalID)
	if c.routeScope != opts.RouteScope || (c.adviser && (c.goalScoped || goalID != "") && c.managerScope != opts.ManagerScope) {
		return Snapshot{}, ErrNotFound
	}
	if prev, ok := c.receipts[id]; ok {
		if prev.text != text ||
			prev.supportsDraftQuestion != opts.SupportsDraftQuestion || prev.supportsDataDisplay != opts.SupportsDataDisplay ||
			prev.answerKey != ansKey || prev.planningAction != opts.PlanningAction || prev.retestSelectionID != opts.RetestSelectionID ||
			prev.goalID != goalID || prev.planningRevision != opts.PlanningRevision ||
			(opts.DraftAnswer == nil && prev.proposeGoal != opts.ProposeGoal) {
			return Snapshot{}, ErrConflict
		}
		return c.snapshotLocked(), nil
	}
	if c.boxLiteStopUnconfirmedLocked() || o.boxLiteSendBlockedLocked(c.agent, c) {
		return Snapshot{}, ErrStopUnconfirmed
	}
	if c.stage == StageStarting || c.stage == StageResponding {
		return Snapshot{}, ErrBusy
	}
	if len(c.entries) >= MaxEntries-2 || len(c.receipts) >= MaxReceipts {
		return Snapshot{}, ErrLimit
	}

	if opts.DraftAnswer != nil {
		if !c.adviser {
			return Snapshot{}, ErrQuestionInvalid
		}
		dq, err := c.matchDraftQuestionLocked(opts.DraftAnswer, goalID)
		if err != nil {
			return Snapshot{}, err
		}
		proposeGoal := c.receipts[dq.SourceCommandID].proposeGoal
		qCopy := dq.Question
		if opts.DraftAnswer.Cancel {
			cancelText := fmt.Sprintf("已取消草稿澄清问题「%s」，未提交任何答复，也未启动任何目标或执行。你可以继续用自然语言补充需求。", qCopy.Prompt)
			if c.bytes+len(cancelText)+reserveBytes > MaxTextBytes {
				return Snapshot{}, ErrLimit
			}
			c.archiveDraftQuestionLocked(goalbook.QuestionCanceled)
			c.draftCancelNote = fmt.Sprintf("用户已明确取消上一轮草稿澄清问题「%s」（理由：%s），未作答也未授予任何权限。", qCopy.Prompt, qCopy.Purpose)
			c.receipts[id] = turnReceipt{supportsDraftQuestion: opts.SupportsDraftQuestion, supportsDataDisplay: opts.SupportsDataDisplay, answerKey: ansKey, goalID: goalID}
			c.lastID = id
			c.lastUsage = nil
			c.appendLocked("status", cancelText, false)
			o.rememberLocked(chatRecentKey(c.agent, id, opts.RouteScope), c.ref)
			return c.snapshotLocked(), nil
		}
		norm, err := validateDraftAnswer(&qCopy, *opts.DraftAnswer)
		if err != nil {
			return Snapshot{}, err
		}
		transcriptText := formatDraftAnswerTranscript(&qCopy, norm)
		if c.bytes+len(transcriptText)+reserveBytes > MaxTextBytes {
			return Snapshot{}, ErrLimit
		}
		modelPrompt := formatDraftAnswerPrompt(&qCopy, norm)
		c.archiveDraftQuestionLocked(goalbook.QuestionAnswered)
		c.draftCancelNote = ""
		c.resetOfferStateLocked()
		c.receipts[id] = turnReceipt{supportsDraftQuestion: opts.SupportsDraftQuestion, supportsDataDisplay: opts.SupportsDataDisplay,
			answerKey: ansKey, goalID: goalID, proposeGoal: proposeGoal}
		c.lastID = id
		c.turnCancel, c.cancelAsked = newCancelSignal(), false
		c.appendLocked("user", transcriptText, false)
		c.stage = StageStarting
		c.startActivityLocked()
		if c.done == nil {
			c.done = make(chan struct{})
			o.wg.Add(1)
			go o.loop(c)
		}
		select {
		case c.ch <- turnReq{profession: opts.Profession, goalID: goalID, text: modelPrompt, supportsDraftQuestion: true,
			proposeGoal: proposeGoal, actionContext: cloneAdviserActionContext(opts.ActionContext), goalContext: opts.GoalContext}:
			c.goalContext = opts.GoalContext
			c.goalScoped = c.goalScoped || opts.GoalContext != nil
		default:
			c.failLocked("对话通道异常，本轮未发送。")
			return Snapshot{}, ErrBusy
		}
		o.rememberLocked(chatRecentKey(c.agent, id, opts.RouteScope), c.ref)
		return c.snapshotLocked(), nil
	}

	if c.draftQuestion != nil {
		return Snapshot{}, ErrQuestionPending
	}
	if c.bytes+len(text)+reserveBytes > MaxTextBytes {
		return Snapshot{}, ErrLimit
	}
	req := turnReq{
		mcp:                   opts.MCP,
		profession:            opts.Profession,
		planning:              opts.Planning,
		proposeGoal:           opts.ProposeGoal,
		goalID:                goalID,
		text:                  text,
		supportsDraftQuestion: opts.SupportsDraftQuestion,
		supportsDataDisplay:   opts.SupportsDataDisplay && opts.PlanningRevision == 0 && opts.Planning == nil && opts.GoalTurn == nil,
		actionContext:         cloneAdviserActionContext(opts.ActionContext),
		goalContext:           opts.GoalContext,
		goalTurn:              opts.GoalTurn,
	}
	if opts.OfferID != "" {
		return Snapshot{}, ErrOffer
	}
	if c.draftCancelNote != "" {
		req.cancelNote = c.draftCancelNote
		c.draftCancelNote = ""
	}
	// 新轮次立即作废旧顾问提议：提议只属于产出它的轮次。
	c.resetOfferStateLocked()
	c.receipts[id] = turnReceipt{
		text: text, supportsDraftQuestion: opts.SupportsDraftQuestion, supportsDataDisplay: opts.SupportsDataDisplay,
		goalID: goalID, planningRevision: opts.PlanningRevision, proposeGoal: opts.ProposeGoal,
		planningAction: opts.PlanningAction, retestSelectionID: opts.RetestSelectionID,
	}
	c.lastID = id
	// 每轮换一个新信号：上一轮迟到的取消请求找不到它，也就中断不了下一轮。
	c.turnCancel, c.cancelAsked = newCancelSignal(), false
	c.appendLocked("user", text, false)
	c.entries[len(c.entries)-1].PlanningAction = opts.PlanningAction
	c.stage = StageStarting
	c.startActivityLocked()
	if c.done == nil {
		c.done = make(chan struct{})
		o.wg.Add(1)
		go o.loop(c)
	}
	select {
	case c.ch <- req:
		c.goalContext = req.goalContext
		c.goalScoped = c.goalScoped || req.goalContext != nil
	default:
		c.failLocked("对话通道异常，本轮未发送。")
		return Snapshot{}, ErrBusy
	}
	o.rememberLocked(chatRecentKey(c.agent, id, opts.RouteScope), c.ref)
	return c.snapshotLocked(), nil
}

func chatRecentKey(agent, command, routeScope string) string {
	if routeScope == "" {
		return agent + "\x00" + command
	}
	return routeScope + "\x00" + agent + "\x00" + command
}

func (o *Owner) rememberLocked(key, ref string) {
	if _, ok := o.recent[key]; !ok {
		o.order = append(o.order, key)
		if len(o.order) > MaxReceipts {
			delete(o.recent, o.order[0])
			o.order = o.order[1:]
		}
	}
	o.recent[key] = ref
}

// Cancel 请求中断 commandID 所指的当前在途轮次，不关闭对话，也不清空转录。核对通过后只发出本轮的取消信号并
// 立即返回快照：stage 保持 starting/responding，直到串行 loop 把本轮结算为 cancelled 或 failed。
// 同一 command_id 重复调用直接返回快照，不再重复取消；command_id 不是当前在途轮次时一律拒绝，
// 所以过期的取消碰不到下一轮。
func (o *Owner) Cancel(convRef, commandID string) (Snapshot, error) {
	commandID = strings.TrimSpace(commandID)
	o.mu.Lock()
	c := o.convs[convRef]
	o.mu.Unlock()
	if c == nil {
		return Snapshot{}, ErrNotFound
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case c.stage == StageClosed:
		return Snapshot{}, ErrClosed
	case c.lastID != commandID:
		return Snapshot{}, ErrStale
	case c.stage == StageCancelled:
		return c.snapshotLocked(), nil
	case c.stage != StageStarting && c.stage != StageResponding, c.turnCancel == nil:
		return Snapshot{}, ErrStale
	}
	if !c.cancelAsked {
		c.cancelAsked = true
		c.setActivityCancellingLocked()
		c.appendLocked("status", cancelRequestedMsg, false)
		c.turnCancel.fire()
	}
	return c.snapshotLocked(), nil
}

// Get 返回当前有界快照，不触发模型请求。
func (o *Owner) Get(convRef string) (Snapshot, error) {
	return o.get(nil, convRef)
}

// GetAndCheckReclamation refreshes the owned guest receipt after an uncertain stop.
func (o *Owner) GetAndCheckReclamation(ctx context.Context, convRef string) (Snapshot, error) {
	return o.get(ctx, convRef)
}

func (o *Owner) get(ctx context.Context, convRef string) (Snapshot, error) {
	o.mu.Lock()
	c := o.convs[convRef]
	o.mu.Unlock()
	if c == nil {
		return Snapshot{}, ErrNotFound
	}
	if ctx != nil {
		o.reconcileBoxLiteProcess(ctx, c)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.snapshotLocked(), nil
}

func (o *Owner) HasUnfinishedTurn(goalID string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, c := range o.convs {
		c.mu.Lock()
		busy := (goalID == "" || c.receipts[c.lastID].goalID == goalID) &&
			(c.stage == StageStarting || c.stage == StageResponding || c.boxLiteStopUnconfirmedLocked())
		c.mu.Unlock()
		if busy {
			return true
		}
	}
	return false
}

// Processes 只读返回本 Owner 登记的全部顾问/基础 Agent 进程清单（脱敏，不含凭据或命令行）。
func (o *Owner) Processes() []ProcessRecord {
	if o == nil || o.procs == nil {
		return nil
	}
	return append(o.procs.list(false), o.boxLiteProcessRecords(false)...)
}

// UnconfirmedStops 只读返回当前处于停止未确认状态的受管进程清单。
func (o *Owner) UnconfirmedStops() []ProcessRecord {
	if o == nil || o.procs == nil {
		return nil
	}
	return append(o.procs.list(true), o.boxLiteProcessRecords(true)...)
}

// ReconcileProcesses 按原受管句柄与归属身份重新核对所有未确认进程，必要时再次尝试回收原进程组/Job。
// 绝不凭进程名认领或终止外部无关进程。
func (o *Owner) ReconcileProcesses(ctx context.Context) []ProcessRecord {
	if o == nil || o.procs == nil {
		return nil
	}
	unconfirmed := o.procs.reconcile(ctx)
	o.mu.Lock()
	all := make([]*Conversation, 0, len(o.convs))
	for _, c := range o.convs {
		all = append(all, c)
	}
	o.mu.Unlock()
	for _, c := range all {
		o.reconcileBoxLiteProcess(ctx, c)
	}
	return append(unconfirmed, o.boxLiteProcessRecords(true)...)
}

// LastCloseReport 返回最近一次 Owner.Close / CloseWithReport 的停止确认总账。
func (o *Owner) LastCloseReport() CloseReport {
	if o == nil {
		return CloseReport{Confirmed: true}
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	cp := o.lastCloseReport
	if len(cp.Unconfirmed) > 0 {
		cp.Unconfirmed = append([]ProcessRecord(nil), cp.Unconfirmed...)
	}
	return cp
}

// CloseConversation 关闭一个会话：先建立 closed 与 cancel，再有界等待进程组回收并核实停止确认。
func (o *Owner) CloseConversation(ref string) error {
	o.mu.Lock()
	c := o.convs[ref]
	if c == nil {
		o.mu.Unlock()
		return ErrNotFound
	}
	_, boxLite := o.sandboxCfg.BoxLiteAgents[c.agent]
	boxLite = boxLite && o.sandboxCfg.EffectiveMode() != AdviserSandboxModeOff
	if !boxLite {
		delete(o.convs, ref)
	}
	o.mu.Unlock()
	if boxLite {
		defer func() {
			o.mu.Lock()
			defer o.mu.Unlock()
			c.mu.Lock()
			defer c.mu.Unlock()
			if !c.boxLiteStopUnconfirmedLocked() {
				delete(o.convs, ref)
			}
		}()
	}
	c.mu.Lock()
	done := c.done
	c.mu.Unlock()
	c.close()
	if done == nil {
		return nil
	}
	select {
	case <-done:
		if guest := c.boxLiteProcessRecord(); guest != nil && !guest.StopConfirmed {
			o.reconcileBoxLiteProcess(context.Background(), c)
			guest = c.boxLiteProcessRecord()
			if guest.StopConfirmed {
				return nil
			}
			return fmt.Errorf("%w: %w: %s", ErrStopUnconfirmed, ErrFailed, guest.Detail)
		}
		if o.procs != nil {
			if unconf := o.procs.unconfirmedForConv(ref); len(unconf) > 0 {
				detail := strings.TrimSpace(unconf[0].Detail)
				if detail == "" {
					detail = "进程组停止未确认"
				}
				return fmt.Errorf("%w: %w: %s", ErrStopUnconfirmed, ErrFailed, detail)
			}
		}
	case <-time.After(closeTimeout):
		if o.procs != nil {
			o.procs.markConvUnconfirmed(ref, "关闭会话等待超时，基础 Agent 进程组停止未确认")
		}
		return fmt.Errorf("%w: %w: 基础 Agent 进程回收超时", ErrStopUnconfirmed, ErrFailed)
	}
	return nil
}

// CloseWithReport 取消 Owner ctx、有界回收全部受管进程组并返回是否全部确认终止的回执；
// 超时或存在未确认停止的受管进程时绝不静默丢弃，保留未确认清单供 UI 上报与后续核对。
func (o *Owner) CloseWithReport() CloseReport {
	o.mu.Lock()
	o.closed = true
	all := make([]*Conversation, 0, len(o.convs))
	for _, c := range o.convs {
		all = append(all, c)
	}
	o.convs = map[string]*Conversation{}
	for _, c := range all {
		c.close()
	}
	o.cancel()
	o.mu.Unlock()

	joined := make(chan struct{})
	go func() { o.wg.Wait(); close(joined) }()
	timedOut := false
	select {
	case <-joined:
	case <-time.After(closeTimeout):
		timedOut = true
	}

	var unconfirmed []ProcessRecord
	if o.procs != nil {
		if timedOut {
			// 先按原归属直接强制回收仍在活跃的受管进程组，防止因 loop 卡住遗留孤儿；
			// 若仍无法确认退出，则保留在未确认清单中如实上报。
			o.procs.forceTerminateActive(procTermGrace, joinTimeout)
			o.procs.markConvUnconfirmed("", "关闭超时，基础 Agent 进程组停止未确认")
		}
		unconfirmed = o.procs.list(true)
	}
	for _, c := range all {
		if guest := c.boxLiteProcessRecord(); guest != nil && !guest.StopConfirmed {
			guest.State = ProcessStateStopUnconfirmed
			unconfirmed = append(unconfirmed, *guest)
		}
	}
	report := formatCloseReport(unconfirmed)
	o.mu.Lock()
	o.lastCloseReport = report
	o.mu.Unlock()
	return report
}

// Close 由 Service.Close 调用：取消 Owner ctx、有界回收全部会话与进程组并记录关闭核对报告。
func (o *Owner) Close() {
	_ = o.CloseWithReport()
}

func newRef() (string, error) {
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		return "", ErrNoRef
	}
	return "chat-" + hex.EncodeToString(b), nil
}

// loop 是会话唯一的进程所有者：首发时启动并常驻到 ctx 结束，也是 cmd.Wait 的唯一调用方。
// 每轮只取走一条用户输入，再按需 dial 并处理 turn；上一条输入的失败不会丢掉或改写下一条输入。
// 取消信号只在 loop 里被查看：启动前后各一次，prompt 在途期间至多发出一次 session/cancel。
func (o *Owner) loop(c *Conversation) {
	defer o.wg.Done()
	defer close(c.done)
	var p *acpPeer
	type goalModelScope struct {
		goalID, facts, scope, actions string
		professionGeneration          uint64
	}
	var previousGoalScope goalModelScope
	defer func() {
		if p != nil {
			p.close()
		}
	}()
	for {
		var req turnReq
		select {
		case <-c.ctx.Done():
			c.close()
			return
		case req = <-c.ch:
		}
		if req.goalTurn != nil {
			o.runGoalTurn(c, req)
			return
		}
		// 取到输入先看本轮信号：在 starting 阶段被取消的轮次不派发，也不为此启动进程。
		if c.cancelBeforeSend() {
			continue
		}
		var goalScope goalModelScope
		if req.goalContext != nil {
			goalScope = goalModelScope{goalID: req.goalID, facts: req.goalContext.Prompt, scope: req.goalContext.Scope, actions: formatAdviserActionContext(req.actionContext)}
		}
		if req.profession != nil {
			goalScope.professionGeneration = req.profession.Generation
		}
		if previousGoalScope != goalScope {
			// Native and independent models can retain a prior answer or goal. Start a fresh
			// model context when the host changes which goal facts the adviser may see.
			previousGoalScope = goalScope
			if p != nil {
				receipt := p.close()
				p = nil
				if !receipt.Confirmed {
					c.mu.Lock()
					if c.stage != StageClosed {
						c.failLocked("上轮顾问进程停止未确认，本轮未派发。")
					}
					c.mu.Unlock()
					continue
				}
			}
			c.mu.Lock()
			c.l3History = nil
			c.mu.Unlock()
		}
		if !c.admitGoalConsultation(req.goalContext) {
			continue
		}
		if c.agent == AgentRefL3Model {
			o.turnL3Model(c, req)
			continue
		}
		if adviser, configured := o.configuredBoxLiteAdviser(c.agent); configured {
			o.turnBoxLiteAdviser(c, req, adviser)
			continue
		}
		if p == nil {
			mcpGoalID := strings.TrimSpace(req.goalID)
			if mcpGoalID == "" && req.goalContext != nil {
				mcpGoalID = strings.TrimSpace(req.goalContext.GoalID)
			}
			peer, err := o.dial(c, mcpGoalID)
			if err != nil {
				if c.ctx.Err() == nil {
					c.mu.Lock()
					if c.stage != StageClosed {
						if c.cancelFiredLocked() {
							// 启动期间已取消：本轮不派发；启动失败留到下一轮再如实报告。
							c.cancelLocked(cancelBeforeSendMsg)
						} else {
							reason := "基础 Agent 启动或会话创建失败，请确认已安装并用原生 CLI 完成登录与模型配置。"
							if errors.Is(err, errPlan) {
								reason = "基础 Agent 公开了 plan 模式但切换失败，TEDA 不在更高权限模式下继续。请检查该 Agent 的原生配置后重试。"
							} else if errors.Is(err, errReadOnly) {
								reason = "Codex 会话未能核实 read-only 只读模式（未公开 mode 选项，或当前值不是 read-only），TEDA 不在可写模式下继续。请检查 codex 原生配置后重试。"
							} else if errors.Is(err, errSandboxRequired) {
								var sbErr sandboxRequiredError
								if errors.As(err, &sbErr) && sbErr.detail != "" {
									reason = "可信操作系统沙箱（BoxLite）不可用或启动失败（" + sbErr.detail + "），TEDA 拒绝降级到未隔离宿主进程。请检查 BoxLite 沙箱环境，或改用独立 L3 推理模型（l3-model）。"
								} else {
									reason = "可信操作系统沙箱（BoxLite）不可用或启动失败，TEDA 拒绝降级到未隔离宿主进程。请检查 BoxLite 沙箱环境，或改用独立 L3 推理模型（l3-model）。"
								}
							} else if errors.Is(err, errUnverifiedToolBoundary) {
								reason = "基础 Agent 未核实只读/禁用工具边界且未处于可信操作系统沙箱（BoxLite）内，TEDA 拒绝在未核实边界下发送请求。请启用可信 BoxLite 沙箱、使用只读模式的 Codex，或改用独立 L3 推理模型（l3-model）。"
							} else if errors.Is(err, errPinnedModel) {
								reason = "固定顾问模型核验失败（Agent 未公开该精确模型身份，或切换后返回了其他模型），TEDA 拒绝冒用或静默替换。请检查固定顾问模型配置后重试。"
							} else if c.agent == codexRef {
								reason = "Codex 对话启动或会话创建失败，未改用其他 Agent。请确认已安装 codex 并用其原生 CLI 完成登录与模型配置后重试。"
							}
							c.failLocked(reason)
						}
					}
					c.mu.Unlock()
				}
				continue
			}
			p = peer
			if !c.admitGoalConsultation(req.goalContext) {
				continue
			}
		}
		if !o.turn(c, p, req) {
			p.close()
			p = nil
			c.mu.Lock()
			c.agentName = ""
			c.mu.Unlock()
		}
	}
}

func (c *Conversation) admitGoalConsultation(goal *GoalConsultation) bool {
	if goal == nil || goal.Admit(c.ctx) {
		return true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stage != StageClosed {
		c.failLocked("目标资料或访问权限已变化，本轮未派发。请刷新后重试。")
	}
	return false
}

// turn 发送一条输入并结算本轮，返回连接是否仍可用；断连的 peer 由 loop 回收，结果未知的输入不自动重发。
// 取消只看本轮自己的信号：发出 prompt 前查一次，在途期间至多发送一次 session/cancel，再按基础 Agent 的
// 实际返回结算；迟到的取消信号或回执都碰不到下一轮。
func (o *Owner) turn(c *Conversation, p *acpPeer, req turnReq) bool {
	text := req.text
	if req.cancelNote != "" {
		text = "[宿主说明：" + req.cancelNote + " 请据此结合用户以下新输入继续对话。]\n\n" + text
	}
	// 每个 session 在首个成功回答之前都带首轮上下文：启动失败后的手动重发不丢上下文，重连后的新 session 也会再带一次。
	actPrompt := ""
	if o.adviser && !req.proposeGoal {
		actPrompt = formatAdviserActionContext(req.actionContext)
		if planPrompt := formatGoalPlanningContext(req.planning); planPrompt != "" {
			actPrompt = planPrompt
		}
	}
	var prefix []string
	if p.fresh {
		if o.adviser {
			prefix = append(prefix, roleprompt.WithGuide("adviser", o.adviserSystemContext(req.supportsDataDisplay)),
				adviserActionOfferContext(req.supportsDraftQuestion))
		} else {
			prefix = append(prefix, roleprompt.WithGuide("chat", systemContext))
		}
	}
	if o.adviser {
		if req.supportsDraftQuestion && (p.fresh || !p.askPrompted) {
			prefix = append(prefix, roleprompt.WithGuide("draft-question", adviserDraftQuestionContext()))
		} else if !p.fresh && !req.supportsDraftQuestion && p.askPrompted {
			prefix = append(prefix, "[宿主说明：当前客户端不支持结构化草稿提问，请仅用自然语言回答，不要输出"+draftQuestionMarker+"。]")
		}
		if req.goalContext != nil {
			prefix = append(prefix, req.goalContext.Prompt)
		}
		if actPrompt != "" && (p.fresh || actPrompt != p.lastActionPrompt) {
			prefix = append(prefix, actPrompt)
		}
		if req.proposeGoal {
			prefix = append(prefix, goalProposalGuide)
		}
	}
	display := acpDisplayDisabled
	if req.supportsDataDisplay {
		display = acpDisplayEnabled
	}
	if display != p.dataDisplay {
		if display == acpDisplayEnabled {
			prefix = append(prefix, dataDisplayGuide(dataDisplaySessionScope))
		} else {
			prefix = append(prefix, dataDisplayUnavailable)
		}
	}
	if len(prefix) > 0 {
		text = strings.Join(prefix, "\n\n") + "\n\n" + text
	}
	// 启动完成后、发出 prompt 前再看一次信号：此时已取消的轮次不会到达基础 Agent。
	if c.cancelBeforeSend() {
		return true
	}
	c.mu.Lock()
	sig := c.turnCancel
	c.turnBytes, c.turnText, c.over, c.assistantOpen = 0, 0, false, false
	c.turnPermWarned, c.turnToolWarned = false, false
	c.turnAssistant.Reset()
	c.mcodeHold = ""
	c.resetOfferStateLocked()
	c.adviserAskAllowed = req.supportsDraftQuestion
	c.actionTurnCtx = cloneAdviserActionContext(req.actionContext)
	if c.stage != StageClosed {
		c.stage = StageResponding
		c.setActivityWaitingModelLocked(0, 0)
	}
	c.mu.Unlock()
	ctx, cancel := o.withTurnTimeout(c.ctx)
	out := p.prompt(ctx, text, sig)
	cancel()
	if display != p.dataDisplay && !out.notDispatched {
		if out.completed() {
			p.dataDisplay = display
		} else {
			// ACP 可在本轮取消后继续使用同一 session，但取消回执不保证该轮是否进入模型历史。
			p.dataDisplay = acpDisplayUnconfirmed
		}
	}
	if c.ctx.Err() != nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stage == StageClosed {
		return !out.dead
	}
	procConfirmedNote := ""
	if out.procStopConfirmed && out.procStopDetail != "" {
		procConfirmedNote = "（" + out.procStopDetail + "）"
	}
	procUnconfirmedNote := ""
	if out.dead && !out.procStopConfirmed {
		procUnconfirmedNote = "（且基础 Agent 进程组停止未确认，可能仍有子进程存活）"
	}
	switch {
	case out.aborted && out.timedOut:
		if out.procStopConfirmed {
			c.failLocked("本轮超过时间上限，已请求基础 Agent 取消，但它未在限定时间内确认停止，已断开其连接并终止进程" + procConfirmedNote + "；" + chatStopUnconfirmed)
		} else {
			c.failLocked("本轮超过时间上限，已请求基础 Agent 取消，但它未在限定时间内确认停止，已断开连接" + procUnconfirmedNote + "；" + chatStopUnconfirmed)
		}
	case out.aborted && out.over:
		if out.procStopConfirmed {
			c.failLocked("本轮回复超过单轮流量上限，已请求基础 Agent 取消，但它未在限定时间内确认停止，已断开其连接并终止进程" + procConfirmedNote + "；" + chatStopUnconfirmed)
		} else {
			c.failLocked("本轮回复超过单轮流量上限，已请求基础 Agent 取消，但它未在限定时间内确认停止，已断开连接" + procUnconfirmedNote + "；" + chatStopUnconfirmed)
		}
	case out.aborted:
		if out.procStopConfirmed {
			c.failLocked("已请求基础 Agent 取消，但它未在限定时间内确认停止，已断开其连接并终止进程" + procConfirmedNote + "；" + chatStopUnconfirmed)
		} else {
			c.failLocked("已请求基础 Agent 取消，但它未在限定时间内确认停止，已断开连接" + procUnconfirmedNote + "；" + chatStopUnconfirmed)
		}
	case out.cancelWanted && out.notDispatched:
		c.cancelLocked(cancelBeforeSendMsg)
	case out.over && out.stopped():
		c.failLocked("本轮回复超过单轮流量上限，" + chatStopConfirmedSuffix)
	case out.over:
		if out.cancelSent {
			c.failLocked("本轮回复超过单轮流量上限，已请求基础 Agent 取消" + procUnconfirmedNote + "，但" + chatStopUnconfirmed)
		} else {
			c.failLocked("本轮回复超过单轮流量上限" + procUnconfirmedNote + "，但" + chatStopUnconfirmed)
		}
	case out.timedOut && out.stopped():
		if out.cancelWanted {
			c.cancelLocked(cancelConfirmedMsg)
		} else {
			c.failLocked("本轮超过时间上限，" + chatStopConfirmedSuffix)
		}
	case out.timedOut && out.notDispatched:
		c.failLocked("本轮超过时间上限，请求未发出。本轮仅对话/提案讨论，未派发托管任务也未执行宿主写入，不会自动重发；可按 Ctrl+R 刷新状态后再决定是否手动重发。")
	case out.timedOut && !out.completed():
		if out.connDead {
			c.failLocked("本轮超过时间上限，与基础 Agent 的连接已断开" + procUnconfirmedNote + "，输入已保留，但本轮" + chatStopUnconfirmed)
		} else {
			c.failLocked("本轮超过时间上限，已请求基础 Agent 取消" + procUnconfirmedNote + "，但" + chatStopUnconfirmed)
		}
	case out.connDead && out.err != nil:
		c.failLocked("与基础 Agent 的连接已断开" + procUnconfirmedNote + "，输入已保留，但本轮" + chatStopUnconfirmed)
	case out.err != nil && (out.cancelSent || out.cancelWanted):
		c.failLocked("已请求基础 Agent 取消，但基础 Agent 以错误结束了本轮" + procUnconfirmedNote + "，" + chatStopUnconfirmed)
	case out.err != nil:
		c.failLocked("本轮未能完成：基础 Agent 返回错误或连接中断。本轮仅对话/提案讨论，未派发托管任务也未执行宿主写入，不会自动重发；可按 Ctrl+R 刷新状态并检查原生配置后再决定是否手动重发。")
	case out.cancelWanted && out.stopped():
		c.cancelLocked(cancelConfirmedMsg)
	case out.cancelSent && !out.stopped() && !out.completed():
		c.failLocked("已请求基础 Agent 取消，但基础 Agent 以非取消状态结束了本轮（回执：" + safeStopReasonLabel(out.resp.StopReason) + "），" + chatStopUnconfirmed)
	case out.stopped():
		c.failLocked("本轮已取消（已收到对端取消回执）。本轮仅对话/提案讨论，未派发托管任务也未执行宿主写入，不会自动重发。")
	case !out.completed():
		c.failLocked("基础 Agent 提前结束了本轮（回执：" + safeStopReasonLabel(out.resp.StopReason) + "），未得到完整回答。本轮未派发托管任务也未执行宿主写入，不会自动重发。")
	case c.turnText == 0:
		c.failLocked("基础 Agent 结束了本轮，但没有给出任何文字回答。")
	default:
		if out.cancelWanted {
			c.assistantOpen = false
			c.flushMcodeHoldLocked()
			c.resetOfferStateLocked()
			c.flushPendingDetailsLocked()
			c.appendLocked("status", cancelTooLateMsg, false)
		} else if out.timedOut {
			c.assistantOpen = false
			c.flushMcodeHoldLocked()
			c.resetOfferStateLocked()
			c.flushPendingDetailsLocked()
			c.appendLocked("status", timeoutTooLateMsg, false)
		} else if o.adviser {
			// 顾问模式只结算只读提议，绝不解析旧开工标记。
			c.finishAdviserTurnLocked(c.ctx, req)
		} else {
			c.assistantOpen = false
			c.flushMcodeHoldLocked()
			c.flushPendingDetailsLocked()
		}
		c.clearActivityLocked()
		c.stage = StageIdle
		p.fresh = false
		if o.adviser {
			if req.supportsDraftQuestion {
				p.askPrompted = true
			}
			if actPrompt != "" {
				p.lastActionPrompt = actPrompt
			}
		}
	}
	return !out.dead
}

// 取消路径写进转录的可见说明；只有基础 Agent 以 stopReason=cancelled 结束本轮，才把本轮报告为 cancelled。
const (
	// cancelRequestedMsg 在取消请求被接受时追加；此后轮询仍会看到 starting/responding。
	cancelRequestedMsg = "已请求取消本轮，等待基础 Agent 确认停止。"
	// cancelBeforeSendMsg 表示本轮在到达基础 Agent 之前就已取消。
	cancelBeforeSendMsg = "本轮在发送给基础 Agent 前已取消。"
	// cancelConfirmedMsg 只在基础 Agent 以 stopReason=cancelled 结束本轮后使用。
	cancelConfirmedMsg = "本轮已取消，基础 Agent 已确认停止。"
	// cancelTooLateMsg 表示取消晚于本轮完成，完整回答已保留。
	cancelTooLateMsg = "取消请求未能中断本轮：基础 Agent 已完整结束本轮，回答已保留。"
	// timeoutTooLateMsg 表示本轮在时间上限到达时已完整结束，回答已保留。
	timeoutTooLateMsg = "本轮恰在时间上限到达时完成，回答已保留。"
)

// chatStopUnconfirmed 用于普通对话/方案讨论中 TEDA 只发出了取消或失去连接的场景：
// 如实报告对端停止未确认、本轮未派发托管任务或宿主写入、下一轮将重建会话且不自动重发，并给出可靠核实途径。
const chatStopUnconfirmed = "停止未确认（未收到对端取消回执）。本轮仅对话/提案讨论，未派发托管任务也未执行宿主写入，不会自动重发；下一轮将新建基础 Agent 会话（上下文重置）。可按 Ctrl+R 刷新对话状态，或在看板（F2）/原生 CLI 核实状态后再决定是否手动重发。"

// chatStopConfirmedSuffix 用于显式时限或流量上限触发且对端已回执 stopReason=cancelled 的场景。
const chatStopConfirmedSuffix = "基础 Agent 已确认停止本次请求（已收到对端取消回执）。本轮仅对话/提案讨论，未派发托管任务也未执行宿主写入，不会自动重发；原会话已保留，可按 Ctrl+R 刷新状态后决定是否继续。"

func safeStopReasonLabel(r acp.StopReason) string {
	switch r {
	case acp.StopReasonEndTurn:
		return "end_turn"
	case acp.StopReasonMaxTokens:
		return "max_tokens"
	case acp.StopReasonMaxTurnRequests:
		return "max_turn_requests"
	case acp.StopReasonRefusal:
		return "refusal"
	case acp.StopReasonCancelled:
		return "cancelled"
	default:
		return "unknown"
	}
}

// RequestPermission 一律拒绝：TEDA 对话不向基础 Agent 授权工具权限。
func (c *Conversation) RequestPermission(context.Context, acp.RequestPermissionRequest) (acp.RequestPermissionResponse, error) {
	if c.adviserMode() {
		c.mu.Lock()
		if c.stage == StageResponding && !c.turnPermWarned &&
			c.bytes+len(adviserPermissionDeniedWarning) <= MaxTextBytes-reserveBytes &&
			len(c.entries) < MaxEntries-1 {
			c.turnPermWarned = true
			c.assistantOpen = false
			c.appendLocked("status", adviserPermissionDeniedWarning, false)
		}
		c.mu.Unlock()
	}
	return acp.RequestPermissionResponse{}, &acp.RequestError{Code: -32000, Message: "TEDA chat does not grant tool permissions"}
}

func (c *Conversation) HandleExtensionMethod(context.Context, string, json.RawMessage) (any, error) {
	return nil, &acp.RequestError{Code: -32601, Message: "Method not found"}
}

// SessionUpdate 只收录当前在途请求对应 peer 与 session 的标准 agent_message_chunk 文本；thought 与其它更新丢弃。
// 所有更新都计入单轮流量，超限标记 over 并唤醒取消等待，由 turn 以可见失败结束。
//
// ACP 的 session/update 不携带请求 ID，宿主只能按窗口归属：窗口由 ObserveResponse 在应答解析完成时关闭，
// SDK 保证应答之后到达的通知全部在窗口关闭后才分发，因此此处一律丢弃；没有在途窗口、来自其它 peer
// 或其它 session 的数据同样丢弃。
func (c *Conversation) SessionUpdate(ctx context.Context, n acp.SessionNotification) error {
	seq, _ := readerSeqFromContext(ctx)
	return c.handleSessionUpdate(nil, n, seq)
}

// readerSeq 为 0 表示调用方没有读取线程顺序号（直接以 Conversation 作为 Client 的旧路径），此时只按窗口与 session 判断。
func (c *Conversation) handleSessionUpdate(from *acpPeer, n acp.SessionNotification, readerSeq uint64) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	// 只在 responding 收文本：idle、failed、closed 或无在途 prompt 期间到达的晚 chunk 一律丢弃。
	if c.stage != StageResponding {
		return nil
	}
	if c.active != nil {
		// 应答已到达（窗口已关闭）、来自其它 peer 或其它 session 的数据一律丢弃。
		if c.active.closed || (from != nil && c.active.peer != from) {
			return nil
		}
		if c.active.sid == "" || string(n.SessionId) != c.active.sid {
			return nil
		}
		// 读取线程在本窗口安装之前就已准入的数据不可能属于本次请求，无论通知 worker 何时分发都丢弃。
		if readerSeq != 0 && readerSeq <= c.active.admitSeq {
			return nil
		}
	} else if from != nil || c.rootID == "" || string(n.SessionId) != c.rootID {
		return nil
	}
	markOver := func() {
		c.over = true
		if c.active != nil && c.active.overSig != nil {
			c.active.overSig.fire()
		}
	}
	c.turnBytes += updateOverhead
	if c.turnBytes > MaxTurnBytes {
		markOver()
		return nil
	}
	if c.adviserMode() && (n.Update.ToolCall != nil || n.Update.ToolCallUpdate != nil) {
		if !c.turnToolWarned &&
			c.bytes+len(adviserToolCallWarning) <= MaxTextBytes-reserveBytes &&
			len(c.entries) < MaxEntries-1 {
			c.turnToolWarned = true
			c.assistantOpen = false
			c.appendLocked("status", adviserToolCallWarning, false)
		}
		return nil
	}
	chunk := n.Update.AgentMessageChunk
	if chunk == nil || chunk.Content.Text == nil {
		return nil
	}
	text := chunk.Content.Text.Text
	c.turnBytes += len(text)
	if c.turnBytes > MaxTurnBytes {
		markOver()
		return nil
	}
	c.turnText += len(text)
	if c.adviserMode() {
		// 顾问模式：正文与结构化尾段流式隔离，尾段绝不进入转录。
		if c.appendAdviserTextLocked(text) {
			markOver()
		}
		if len(text) > 0 {
			c.recordModelChunkLocked(c.turnText)
		}
		return nil
	}
	// 非顾问路径同样暂缓末尾可能是完整 mcode 换模通知的文本；通知只在解析副本剥离并转为未核实详情。
	c.mcodeHold += text
	keep := mcodeNoticeHoldback(c.mcodeHold)
	emit := c.mcodeHold[:len(c.mcodeHold)-keep]
	c.mcodeHold = c.mcodeHold[len(c.mcodeHold)-keep:]
	if emit != "" {
		if c.bytes+len(emit) > MaxTextBytes-reserveBytes || len(c.entries) >= MaxEntries-1 {
			markOver()
			return nil
		}
		c.turnAssistant.WriteString(emit)
		c.appendLocked("assistant", emit, c.assistantOpen)
		c.assistantOpen = true
	}
	if len(text) > 0 {
		c.recordModelChunkLocked(c.turnText)
	}
	return nil
}

// systemContext 是首轮固定上下文：让基础 Agent 以 TEDA 的产品身份回答，如实说明分工与边界。
const systemContext = `你是 TEDA（Tag and Experience Driven Agent，标签与经验驱动的工程助手），在 TEDA 的对话入口直接回答用户。
被问到你是谁、和别的 Agent 有什么不同时，以 TEDA 的产品视角回答，不要换成底层 Agent 的产品介绍。
分工：前台是 TEDA；模型由用户已配置的基础 Agent 提供，你不是一个独立训练的模型。未配置模型时，请用户用该基础 Agent 的原生 CLI 完成登录与配置。
TEDA 当前的范围：默认对话（就是本入口，普通自然语言直接与基础 Agent 交流）；teda inspect 只读查看与诊断既有会话；连接共享后台（teda --backend-config PATH）后，用户可在同一界面通过 G/add、N@task、L@task、U@agent 或将自然语言草稿预填为编码目标，经用户显式确认与授权后，在用户选定的工程里由固定验收器监督完成编码目标。
你不得自行调用工具、授予权限、读取本机文件、披露私有信息或改动代码。仅在本机独立 L3 的目标对话中，TEDA 宿主可按目标已有授权执行本机 MCP 只读查询。未取得本轮宿主回执时，不得声称已经查询或执行。用中文直接回答，不确定的事实如实说明。`

// acpPeer 是一个已握手的 ACP 进程与 session。
type acpPeer struct {
	owner      *Owner
	c          *Conversation
	conn       *acp.Connection
	proc       peerProcess
	stdin      io.WriteCloser
	procHandle string
	dir        string
	sid        string
	stop       context.CancelFunc
	// readerSeq 由 SDK 读取线程递增，是入站通知的线上顺序号；输入窗口记录安装时的值以识别更早到达的数据。
	readerSeq atomic.Uint64
	// fresh 表示本 session 还没有成功回答；askPrompted 表示已向本 session 注入过草稿提问协议；
	// lastActionPrompt 缓存最近一次注入的脱敏工具上下文摘要，仅在发生变化时刷新；只由 loop goroutine 读写。
	fresh                       bool
	askPrompted                 bool
	dataDisplay                 acpDataDisplay
	lastActionPrompt            string
	pinnedModel                 string
	mcpServers                  []acp.McpServer
	boundary                    BoundaryStatus
	sandboxFallbackNote         string
	requireVerifiedToolBoundary bool
	closeReceipt                StopReceipt
	abortOnce                   sync.Once
	closeOnce                   sync.Once
}

var sdkLimits = acp.ConnectionOptions{
	MaxFrameSize: 256 * 1024, MaxPendingRequests: 4, MaxHandlerConcurrency: 4, MaxQueuedRequests: 4,
	MaxQueuedNotifications: 64, MaxNotificationBytes: 256 * 1024, MaxQueuedWrites: 16, RejectBatch: true,
	// SDK 在 Logger 为 nil 时用 slog.Default，其日志会带原始处理错误；这里明确丢弃。
	Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
}

// MaxStreamBytes 是整个 Agent stdout 流的会话级上限；读满即 EOF，SDK 视为对端关闭并走断连失败。
const MaxStreamBytes = 32 << 20

const (
	unauthorized = "TEDA 未向基础 Agent 授权任何工具权限（权限请求一律拒绝）；这不是操作系统沙箱。"
	// adviserInitialStatus 是顾问模式首次连接时的简短事实提示；底层风险与隔离边界由 F1 帮助提供，真实异常仍如实提示。
	adviserInitialStatus           = "正在讨论方案，确认前不会启动工程任务。"
	adviserPermissionDeniedWarning = "警告：基础 Agent 尝试申请未授权的工具权限，TEDA 已拒绝；顾问讨论阶段不会授予工具权限（这不是操作系统沙箱）。"
	adviserToolCallWarning         = "警告：检测到基础 Agent 发起未授权的工具调用事件；TEDA 顾问讨论阶段未授予工具权限（这不是操作系统沙箱）。"
)

// dial 启动进程、握手、创建 session 并核实真实边界与模式；任一步失败都按进程组彻底回收后返回。
func (o *Owner) dial(c *Conversation, goalID string) (*acpPeer, error) {
	o.mu.Lock()
	l3Cfg := o.l3Config
	sbCfg := cloneAdviserSandboxConfig(o.sandboxCfg)
	wrapProc := o.wrapPeerProcess
	mcpResolver := o.mcpResolver
	mcpWorkspaceID := o.workspaceID
	o.mu.Unlock()
	sbMode := sbCfg.EffectiveMode()
	if sbMode == AdviserSandboxModeRequired {
		detail := sbCfg.UnavailableReason
		if detail == "" {
			detail = "顾问 BoxLite 会话尚未接入该 Agent（缺少独立登记）"
		}
		return nil, newSandboxRequiredError(detail)
	}
	var agent Agent
	for _, a := range Agents() {
		if a.Ref == c.agent {
			agent = a
		}
	}
	l, err := o.executable(agent)
	if err != nil {
		return nil, err
	}
	p := &acpPeer{owner: o, c: c, fresh: true, pinnedModel: o.pinnedModelFor(c.agent)}
	if p.dir, err = os.MkdirTemp("", "teda-chat-*"); err != nil {
		return nil, err
	}
	_ = os.Chmod(p.dir, 0o700)
	pctx, cancel := context.WithCancel(c.ctx)
	p.stop = cancel

	p.requireVerifiedToolBoundary = sbCfg.RequireVerifiedToolBoundary

	var proc peerProcess
	if sbMode == AdviserSandboxModeOptional {
		p.sandboxFallbackNote = adviserSandboxUnavailable(sbCfg.UnavailableReason)
	}

	if proc == nil {
		env := append(filterProcessEnv(os.Environ(), l3Cfg, os.Getenv), l.env...)
		helperCfg, _ := o.ProcGuardHelper()
		hostProc, hErr := startHostPeerProcessWithHelper(pctx, helperCfg, l.program, l.args, p.dir, env)
		if hErr != nil {
			p.close()
			return nil, hErr
		}
		proc = hostProc
	}
	if wrapProc != nil {
		proc = wrapProc(proc)
	}
	p.proc = proc

	osVerified, osBackend := proc.BoundaryMeta()
	initBoundary, _ := evaluateRuntimeBoundary(osVerified, osBackend, p.sandboxFallbackNote, permOutcomeNotAdvertised)
	p.boundary = initBoundary
	if o.procs != nil {
		rec := o.procs.register(c.ref, c.agent, proc, initBoundary)
		p.procHandle = rec.Handle
		c.mu.Lock()
		if c.stage != StageClosed {
			c.lastProc = cloneProcessRecord(&rec)
		}
		c.mu.Unlock()
	}

	if p.conn, err = newPeerConnection(&peerClient{c: c, p: p}, proc.Stdin(), io.LimitReader(proc.Stdout(), MaxStreamBytes)); err != nil {
		p.close()
		return nil, err
	}
	if mcpResolver != nil {
		p.mcpServers = sanitizeConversationMCPServers(mcpResolver(c.ctx, mcpWorkspaceID, strings.TrimSpace(goalID)))
	} else {
		p.mcpServers = []acp.McpServer{}
	}
	if p.sid, err = p.setup(false); err != nil {
		p.close()
		return nil, err
	}
	return p, nil
}

func (p *acpPeer) setup(workspace bool) (string, error) {
	c := p.c
	ctx, cancel := context.WithTimeout(c.ctx, initTimeout)
	defer cancel()
	init, err := acp.SendRequest[acp.InitializeResponse](p.conn, ctx, acp.AgentMethodInitialize, acp.InitializeRequest{ProtocolVersion: acp.WireProtocolVersion,
		ClientCapabilities: acp.ClientCapabilities{}})
	if err != nil || init.ProtocolVersion != acp.WireProtocolVersion {
		return "", ErrAgent
	}
	if name := extractAgentName(init.AgentInfo); name != "" {
		c.mu.Lock()
		if c.stage != StageClosed {
			c.agentName = name
		}
		c.mu.Unlock()
	}
	sess, err := acp.SendRequestWithResponseHook[acp.NewSessionResponse](p.conn, ctx, acp.AgentMethodSessionNew, acp.NewSessionRequest{Cwd: p.dir, McpServers: sanitizeConversationMCPServers(p.mcpServers)},
		func(_ context.Context, r acp.NewSessionResponse) error {
			c.mu.Lock()
			defer c.mu.Unlock()
			c.rootID = string(r.SessionId)
			return nil
		})
	if err != nil || sess.SessionId == "" {
		return "", ErrAgent
	}
	codex := c.agent == codexRef
	permOutcome := permOutcomeNotAdvertised
	if codex {
		// 只读模式必须在首发前核实；未公开、当前值或选项不符都停止，不退到可写模式。
		if !selectActive(sess.ConfigOptions, "mode", codexReadOnly) {
			return "", errReadOnly
		}
		permOutcome = permOutcomeCodexReadOnly
	}
	for _, opt := range sess.ConfigOptions {
		if codex || opt.Select == nil || opt.Select.Id != "permissionMode" {
			continue
		}
		if !hasValue(opt.Select.Options, "plan") {
			permOutcome = permOutcomeNoPlan
			break
		}
		resp, err := acp.SendRequest[acp.SetSessionConfigOptionResponse](p.conn, ctx, acp.AgentMethodSessionSetConfigOption, acp.SetSessionConfigOptionRequest{
			ValueId: &acp.SetSessionConfigOptionValueId{SessionId: acp.SessionId(sess.SessionId), ConfigId: "permissionMode", Value: "plan"},
		})
		if err != nil || !planActive(resp.ConfigOptions) {
			return "", errPlan
		}
		permOutcome = permOutcomePlan
		break
	}
	osVerified, osBackend := false, ""
	if p.proc != nil {
		osVerified, osBackend = p.proc.BoundaryMeta()
	}
	// 严格边界策略：在发送任何 prompt 之前，若既未核实可信 OS 沙箱又未核实只读/plan 工具边界，直接硬拒绝。
	if !osVerified && p.requireVerifiedToolBoundary && permOutcome != permOutcomeCodexReadOnly && permOutcome != permOutcomePlan {
		return "", errUnverifiedToolBoundary
	}
	if err := verifyAndPinModel(p, ctx, sess, p.pinnedModel); err != nil {
		return "", err
	}
	boundary, boundaryMsg := evaluateRuntimeBoundary(osVerified, osBackend, p.sandboxFallbackNote, permOutcome)
	p.boundary = boundary
	if p.owner != nil && p.owner.procs != nil {
		p.owner.procs.updateBoundary(p.procHandle, boundary)
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stage != StageClosed {
		c.boundary = cloneBoundaryStatus(&boundary)
		if c.lastProc != nil && c.lastProc.Handle == p.procHandle {
			c.lastProc.Boundary = boundary
		}
		// 真实边界不先于正文刷屏：先排队，等本轮回答结束后作为可展开的独立中文详情追加。
		_ = workspace
		c.queueBoundaryDetailLocked(boundary, boundaryMsg)
	}
	return string(sess.SessionId), nil
}

func (p *acpPeer) cancelTurn() {
	p.cancelTurnWithTimeout(2 * time.Second)
}

func (p *acpPeer) cancelTurnWithTimeout(timeout time.Duration) {
	if p.conn == nil {
		return
	}
	if timeout <= 0 || timeout > 2*time.Second {
		timeout = 2 * time.Second
	}
	parent := context.Background()
	if p.c != nil && p.c.ctx != nil {
		parent = p.c.ctx
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	_ = p.conn.SendNotification(ctx, acp.AgentMethodSessionCancel, acp.CancelNotification{SessionId: acp.SessionId(p.sid)})
}

// abort 立即断开连接并向受管进程组/Job 发送终止信号但不阻塞回收，用于让在途 Prompt 立刻返回；幂等且绝不触碰其他进程。
func (p *acpPeer) abort() {
	p.abortOnce.Do(func() {
		if p.stop != nil {
			p.stop()
		}
		if p.conn != nil {
			_ = p.conn.Close()
		}
		if p.stdin != nil {
			_ = p.stdin.Close()
		}
		if p.proc != nil {
			p.proc.SignalTerminate()
		}
	})
}

// close 按平台的受管范围核验停止，再排空 SDK 连接与私有目录，并登记回执；幂等。
func (p *acpPeer) close() StopReceipt {
	p.closeOnce.Do(func() {
		if p.owner != nil && p.owner.procs != nil && p.procHandle != "" {
			p.owner.procs.markStopping(p.procHandle)
		}
		p.abort()
		receipt := StopReceipt{Confirmed: true, Detail: "无活动子进程"}
		if p.proc != nil {
			receipt = p.proc.Terminate(procTermGrace, joinTimeout)
		}
		if p.conn != nil {
			waitLimit := joinTimeout
			if waitLimit <= 0 || waitLimit > time.Second {
				waitLimit = time.Second
			}
			ctx, cancel := context.WithTimeout(context.Background(), waitLimit)
			_ = p.conn.Wait(ctx)
			cancel()
		}
		if p.dir != "" {
			_ = os.RemoveAll(p.dir)
		}
		p.closeReceipt = receipt
		if p.owner != nil && p.owner.procs != nil && p.procHandle != "" {
			rec := p.owner.procs.markStopped(p.procHandle, receipt)
			if p.c != nil {
				p.c.mu.Lock()
				p.c.lastProc = cloneProcessRecord(&rec)
				p.c.mu.Unlock()
			}
		}
	})
	return p.closeReceipt
}

// planActive 只认 set_config_option 回执里的当前值：setter 返回成功但没有报告 plan 时，不回落到更高权限模式。
func planActive(opts []acp.SessionConfigOption) bool {
	return selectActive(opts, "permissionMode", "plan")
}

func hasValue(opts acp.SessionConfigSelectOptions, value string) bool {
	if opts.Ungrouped != nil {
		for _, o := range *opts.Ungrouped {
			if string(o.Value) == value {
				return true
			}
		}
	}
	if opts.Grouped != nil {
		for _, g := range *opts.Grouped {
			for _, o := range g.Options {
				if string(o.Value) == value {
					return true
				}
			}
		}
	}
	return false
}

// sanitizeConversationMCPServers 过滤空名称、空命令/空 URL 或变体不合法的条目，按名称去重并深拷贝，
// 始终返回非 nil 切片，避免调用方后续修改切片或嵌套字段污染已创建的 ACP 会话。
func sanitizeConversationMCPServers(in []acp.McpServer) []acp.McpServer {
	out := make([]acp.McpServer, 0, len(in))
	seen := make(map[string]bool, len(in))
	for _, srv := range in {
		var item acp.McpServer
		var name string
		switch {
		case srv.Stdio != nil && srv.Http == nil && srv.Sse == nil:
			name = strings.TrimSpace(srv.Stdio.Name)
			cmd := strings.TrimSpace(srv.Stdio.Command)
			if !validConversationMCPName(name) || cmd == "" || strings.ContainsAny(cmd, "\x00\r\n") || !validConversationMCPArgs(srv.Stdio.Args) || !validConversationMCPEnv(srv.Stdio.Env) {
				continue
			}
			item = acp.McpServer{Stdio: &acp.McpServerStdio{
				Name: name, Command: cmd,
				Args: append([]string{}, srv.Stdio.Args...),
				Env:  cloneConversationMCPEnv(srv.Stdio.Env),
				Meta: cloneConversationMCPMeta(srv.Stdio.Meta),
			}}
		case srv.Http != nil && srv.Stdio == nil && srv.Sse == nil:
			name = strings.TrimSpace(srv.Http.Name)
			rawURL := strings.TrimSpace(srv.Http.Url)
			if !validConversationMCPName(name) || !validConversationMCPURL(rawURL) || !validConversationMCPHeaders(srv.Http.Headers) {
				continue
			}
			item = acp.McpServer{Http: &acp.McpServerHttpInline{
				Name: name, Type: "http", Url: rawURL,
				Headers: cloneConversationMCPHeaders(srv.Http.Headers),
				Meta:    cloneConversationMCPMeta(srv.Http.Meta),
			}}
		case srv.Sse != nil && srv.Stdio == nil && srv.Http == nil:
			name = strings.TrimSpace(srv.Sse.Name)
			rawURL := strings.TrimSpace(srv.Sse.Url)
			if !validConversationMCPName(name) || !validConversationMCPURL(rawURL) || !validConversationMCPHeaders(srv.Sse.Headers) {
				continue
			}
			item = acp.McpServer{Sse: &acp.McpServerSseInline{
				Name: name, Type: "sse", Url: rawURL,
				Headers: cloneConversationMCPHeaders(srv.Sse.Headers),
				Meta:    cloneConversationMCPMeta(srv.Sse.Meta),
			}}
		default:
			continue
		}
		if seen[name] {
			continue
		}
		if err := item.Validate(); err != nil {
			continue
		}
		seen[name] = true
		out = append(out, item)
	}
	return out
}

func validConversationMCPName(name string) bool {
	return name != "" && len(name) <= 128 && !strings.ContainsAny(name, "\x00\r\n")
}

func validConversationMCPURL(raw string) bool {
	if raw == "" || strings.ContainsAny(raw, "\x00\r\n") {
		return false
	}
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" && u.User == nil
}

func validConversationMCPArgs(args []string) bool {
	for _, a := range args {
		if strings.ContainsRune(a, '\x00') {
			return false
		}
	}
	return true
}

func validConversationMCPEnv(env []acp.EnvVariable) bool {
	for _, e := range env {
		if e.Name == "" || strings.ContainsAny(e.Name, "=\x00\r\n") || strings.ContainsAny(e.Value, "\x00\r\n") {
			return false
		}
	}
	return true
}

func validConversationMCPHeaders(headers []acp.HttpHeader) bool {
	for _, h := range headers {
		if h.Name == "" || strings.ContainsAny(h.Name, ":\x00\r\n") || strings.ContainsAny(h.Value, "\x00\r\n") {
			return false
		}
	}
	return true
}

func cloneConversationMCPMeta(in map[string]json.RawMessage) map[string]json.RawMessage {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]json.RawMessage, len(in))
	for k, v := range in {
		out[k] = bytes.Clone(v)
	}
	return out
}

func cloneConversationMCPEnv(in []acp.EnvVariable) []acp.EnvVariable {
	out := make([]acp.EnvVariable, 0, len(in))
	for _, e := range in {
		out = append(out, acp.EnvVariable{Name: e.Name, Value: e.Value, Meta: cloneConversationMCPMeta(e.Meta)})
	}
	return out
}

func cloneConversationMCPHeaders(in []acp.HttpHeader) []acp.HttpHeader {
	out := make([]acp.HttpHeader, 0, len(in))
	for _, h := range in {
		out = append(out, acp.HttpHeader{Name: h.Name, Value: h.Value, Meta: cloneConversationMCPMeta(h.Meta)})
	}
	return out
}

// filteredEnv 剥离 TEDA_* 内部变量、独立 L3 模型自定义 APIKeyEnv、代理变量与受控模式/路径变量；
// 其余无害环境继承给 Agent，绝不默认复制宿主私有配置或敏感令牌。
func filteredEnv() []string {
	return filterProcessEnv(os.Environ(), l3model.Config{}, os.Getenv)
}
