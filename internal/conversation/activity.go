package conversation

import (
	"strings"
	"time"

	"github.com/caelis-labs/acp-go-sdk"
)

// ActivityPhase 描述当前在途轮次的真实可观测阶段；工具执行与等待模型严格区分，不凭进程存活伪造推进。
const (
	ActivityPhaseStarting       = "starting"
	ActivityPhaseWaitingModel   = "waiting_model"
	ActivityPhaseThinking       = "thinking"
	ActivityPhaseReceivingModel = "receiving_model"
	ActivityPhaseRunningTool    = "running_tool"
	ActivityPhaseCancelling     = "cancelling"
)

// ActivityOp 描述受限工作循环中宿主执行的受限工具操作。
const (
	ActivityOpList  = "list"
	ActivityOpRead  = "read"
	ActivityOpWrite = "write"
)

// ActivityOutcome 描述最近一次结构化步骤动作的真实结果。
const (
	ActivityOutcomeOK            = "ok"
	ActivityOutcomeRejected      = "rejected"
	ActivityOutcomeInvalidOutput = "invalid_output"
)

const (
	maxAgentNameBytes      = 48
	maxActivityTargetBytes = 80
)

// ActivityAction 是受限工作循环里最近一次可验证动作的结构化记录；只含枚举操作与相对路径，
// 绝不含文件正文、原始 JSON 协议、思维链或宿主路径。
type ActivityAction struct {
	Step    int    `json:"step,omitempty"`
	Op      string `json:"op,omitempty"`
	Target  string `json:"target,omitempty"`
	Outcome string `json:"outcome,omitempty"`
}

// Activity 是当前在途轮次（普通对话或受限执行步骤）的实时可观测状态；
// 终态（idle/cancelled/failed/closed）快照中必须为 nil，避免残留旧进度。
type Activity struct {
	Phase            string          `json:"phase"`
	AgentRef         string          `json:"agent_ref,omitempty"`
	AgentName        string          `json:"agent_name,omitempty"`
	Step             int             `json:"step,omitempty"`
	MaxSteps         int             `json:"max_steps,omitempty"`
	ElapsedMS        int64           `json:"elapsed_ms"`
	SinceLastEventMS *int64          `json:"since_last_event_ms,omitempty"`
	ResponseBytes    int             `json:"response_bytes"`
	ThinkingBytes    int             `json:"thinking_bytes,omitempty"`
	ToolOp           string          `json:"tool_op,omitempty"`
	ToolTarget       string          `json:"tool_target,omitempty"`
	LastAction       *ActivityAction `json:"last_action,omitempty"`
}

// turnActivity 持有当前在途轮次的内部实时状态，仅在 c.mu 下读写。
type turnActivity struct {
	active        bool
	phase         string
	step          int
	maxSteps      int
	startedAt     time.Time
	lastEventAt   time.Time
	responseBytes int
	thinkingBytes int
	toolOp        string
	toolTarget    string
	lastAction    *ActivityAction
}

func (c *Conversation) nowTime() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

func (c *Conversation) effectiveAgentNameLocked() string {
	if c.agentName != "" {
		return c.agentName
	}
	return c.agent
}

// startActivityLocked 在每轮受理时重置为全新的 starting 状态，彻底清除上一轮的任何进度残留。
func (c *Conversation) startActivityLocked() {
	c.lastUsage = nil
	c.activity = turnActivity{
		active:    true,
		phase:     ActivityPhaseStarting,
		startedAt: c.nowTime(),
	}
}

// setActivityWaitingModelLocked 标记已进入等待模型响应阶段（普通对话 step/maxSteps 为 0，受限步骤为 1..N）。
// 每次发起新的 ACP Prompt 都将当前步已接收回复字节清零，保留上一已完成步骤的结构化 lastAction 与 lastEventAt。
func (c *Conversation) setActivityWaitingModelLocked(step, maxSteps int) {
	if !c.activity.active {
		c.activity = turnActivity{active: true, startedAt: c.nowTime()}
	}
	c.activity.step = step
	c.activity.maxSteps = maxSteps
	c.activity.responseBytes = 0
	c.activity.thinkingBytes = 0
	c.activity.toolOp = ""
	c.activity.toolTarget = ""
	if c.cancelAsked {
		c.activity.phase = ActivityPhaseCancelling
		return
	}
	c.activity.phase = ActivityPhaseWaitingModel
}

// recordThinkingChunkLocked 仅记录在途模型思考流字节心跳（不存储思维链原文，也不计入 responseBytes），
// 让界面在长思考模型吐首字前如实显示“深度思考中”而不是看似卡死。
func (c *Conversation) recordThinkingChunkLocked(deltaBytes int) {
	if deltaBytes <= 0 || !c.activity.active || c.activity.phase == ActivityPhaseRunningTool {
		return
	}
	c.activity.thinkingBytes += deltaBytes
	c.activity.lastEventAt = c.nowTime()
	if !c.cancelAsked && (c.activity.phase == ActivityPhaseWaitingModel || c.activity.phase == ActivityPhaseStarting) {
		c.activity.phase = ActivityPhaseThinking
	}
}

// recordModelChunkLocked 只在收到非空 agent_message_chunk 文本时更新已收字节与最近有效事件时间；
// 思维链与空更新绝不调用本方法，防止将进程存活或空包误判为推进。
func (c *Conversation) recordModelChunkLocked(turnTextBytes int) {
	if !c.activity.active || c.activity.phase == ActivityPhaseRunningTool {
		return
	}
	c.activity.responseBytes = turnTextBytes
	c.activity.lastEventAt = c.nowTime()
	if !c.cancelAsked {
		c.activity.phase = ActivityPhaseReceivingModel
	}
}

// setActivityCancellingLocked 在用户请求取消后立即切入 cancelling 阶段，直到本轮结算为终态。
func (c *Conversation) setActivityCancellingLocked() {
	if !c.activity.active {
		return
	}
	c.activity.phase = ActivityPhaseCancelling
	c.activity.toolOp = ""
	c.activity.toolTarget = ""
}

// clearActivityLocked 在进入任何终态（idle/cancelled/failed/closed）时彻底清除活动状态。
func (c *Conversation) clearActivityLocked() {
	if c.activity.active {
		c.lastActivityAt = c.nowTime()
	}
	c.activity = turnActivity{}
}

// snapshotActivityLocked 生成只读活动快照；非 starting/responding 阶段一律返回 nil。
func (c *Conversation) snapshotActivityLocked() *Activity {
	if !c.activity.active || (c.stage != StageStarting && c.stage != StageResponding) {
		return nil
	}
	now := c.nowTime()
	elapsed := now.Sub(c.activity.startedAt).Milliseconds()
	if elapsed < 0 {
		elapsed = 0
	}
	act := &Activity{
		Phase:         c.activity.phase,
		AgentRef:      c.agent,
		AgentName:     c.effectiveAgentNameLocked(),
		Step:          c.activity.step,
		MaxSteps:      c.activity.maxSteps,
		ElapsedMS:     elapsed,
		ResponseBytes: c.activity.responseBytes,
		ThinkingBytes: c.activity.thinkingBytes,
		ToolOp:        c.activity.toolOp,
		ToolTarget:    c.activity.toolTarget,
	}
	if !c.activity.lastEventAt.IsZero() {
		since := now.Sub(c.activity.lastEventAt).Milliseconds()
		if since < 0 {
			since = 0
		}
		act.SinceLastEventMS = &since
	}
	if c.activity.lastAction != nil {
		cp := *c.activity.lastAction
		act.LastAction = &cp
	}
	return act
}

// extractAgentName 从 ACP initialize 回执提取脱敏后的实际 Agent 名；不安全或为空时返回空串，回退到 agent_ref。
func extractAgentName(info *acp.Implementation) string {
	if info == nil {
		return ""
	}
	if info.Title != nil {
		if name := sanitizeAgentName(*info.Title); name != "" {
			return name
		}
	}
	return sanitizeAgentName(info.Name)
}

func sanitizeAgentName(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" || strings.ContainsAny(s, "/\\=\r\n\t\x1b") {
		return ""
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return ""
		}
	}
	lower := strings.ToLower(s)
	if strings.Contains(lower, "bearer ") || strings.Contains(lower, "sk-") ||
		strings.Contains(lower, "token") || strings.Contains(lower, "secret") {
		return ""
	}
	if len(s) > maxAgentNameBytes {
		s = strings.TrimSpace(truncateUTF8(s, maxAgentNameBytes))
	}
	return s
}

// sanitizeActivityTarget 仅允许安全的工程内相对路径进入活动快照，拒绝绝对路径、越界路径与控制字符。
func sanitizeActivityTarget(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	for _, r := range raw {
		if r < 0x20 || r == 0x7f {
			return ""
		}
	}
	rel := displayRelPath(raw)
	if rel == "" || strings.HasPrefix(rel, "/") || rel == ".." || strings.HasPrefix(rel, "../") || strings.ContainsRune(rel, ':') {
		return ""
	}
	if len(rel) > maxActivityTargetBytes {
		rel = strings.TrimSpace(truncateUTF8(rel, maxActivityTargetBytes))
	}
	return rel
}
