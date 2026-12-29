package execution

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/caelis-labs/acp-go-sdk"

	"teda/internal/runmodel"
)

// 观察上限。映射、消息 upsert 与保留正文都有界，额度耗尽时拒绝并只投射一次可诊断事件；
// 通知文本总量另受 projector 的 NotificationTextLimit 预算约束。
const (
	defaultMaxObservedSubagents    = 64
	maxObservedMessagesPerSubagent = 32
	maxObservedMessageBytes        = 2048
	maxObservedIDLen               = 128
	maxObservedTitleLen            = 160
	maxObservedDepth               = 64
	// root 发布前的通知缓冲上限：帧数与字节都有界，超出后丢弃并只记录一次 limit。
	maxPendingFrames = 64
	maxPendingBytes  = 256 << 10
)

// 本索引处理的标准 sessionUpdate 判别值。SDK 的 union 是封闭的：其余标准变体只落回根会话的
// 通用投射或不投射，未知变体在 SDK 解码时即被丢弃，不会到达这里。
const (
	updateAgentMessageChunk   = "agent_message_chunk"
	updateUsageUpdate         = "usage_update"
	updateToolCall            = "tool_call"
	updateToolCallUpdate      = "tool_call_update"
	updateSubagentUpdate      = "subagent_update"
	updateSessionMessage      = "session_message"
	updateSessionMessageChunk = "session_message_chunk"
)

// patch 是省略/null/值三态字段的领域视图：状态与值直接取自 SDK 的 NullableFieldState getter，
// 不再对同一条 update 做二次 JSON 解码。
type patch[T any] struct {
	state acp.NullableFieldState
	value T
}

func (p patch[T]) present() bool { return p.state != acp.NullableFieldAbsent }

func absentPatch[T any]() patch[T] { return patch[T]{state: acp.NullableFieldAbsent} }

func nullPatch[T any]() patch[T] { return patch[T]{state: acp.NullableFieldNull} }

func valuePatch[T any](v T) patch[T] { return patch[T]{state: acp.NullableFieldValue, value: v} }

// stringPatch 把 SDK 的“字符串型指针字段 + State getter”转成领域三态值；值按 maxObservedIDLen 截断。
func stringPatch(state acp.NullableFieldState, v *string) patch[string] {
	switch state {
	case acp.NullableFieldNull:
		return nullPatch[string]()
	case acp.NullableFieldValue:
		if v == nil {
			return nullPatch[string]()
		}
		return valuePatch(truncate(*v, maxObservedIDLen))
	}
	return absentPatch[string]()
}

// pendingFrame 是 root 尚未发布时暂存的一条 session/update 视图。
type pendingFrame struct {
	outer string
	upd   *updateFrame
}

type pendingResult struct {
	text         string
	emit         bool
	subagent     *runmodel.SubagentState
	childTool    *updateFrame
	childUsage   *updateFrame
	childSession string
	// root 非空表示这是已发布 root 自身的帧，由 projector 按根会话契约投射。
	root *updateFrame
}

type observeResult struct {
	text         string
	emit         bool
	handled      bool
	subagent     *runmodel.SubagentState
	childTool    *updateFrame
	childUsage   *updateFrame
	childSession string
}

type scope int

const (
	scopeRoot scope = iota
	scopeChild
	scopeForeign
)

type indexPhase int

const (
	phasePending indexPhase = iota
	phaseOpen
	phaseCanceling
	phaseFinished
)

// stateSnapshot 是 subagent_update 的 state 字段值：state 取变体判别值，stop 取 idle 变体的 stopReason。
type stateSnapshot struct{ state, stop string }

// updateFrame 是一条 session/update 投射到 TEDA 领域的观察视图，只保留归属判断与有界消息需要的字段。
// 它由 SDK 变体指针与三态 getter 构造，不保留原始 JSON，也不重新定义标准 schema。
type updateFrame struct {
	SessionUpdate string
	SessionID     string
	Title         patch[string]
	State         patch[stateSnapshot]
	// Cancel 只在 capabilities 字段出现（null 或值）时有效，值表示 capabilities.cancel 非 null。
	Cancel     patch[bool]
	MessageID  string
	Sender     patch[string]
	Recipient  patch[string]
	Content    patch[string]
	ToolCallID string
	Kind       string
	Status     string
	toolTitle  string
	toolStart  [sha256.Size]byte
	usageUsed  *int64
	usageSize  *int64
}

// frameFromUpdate 把 SDK 已解码的 update 投射为领域视图。调用方须先丢弃 AgentThoughtChunk。
// 其余变体只记录种类，不进入归属或消息路径。
func frameFromUpdate(u *acp.SessionUpdate) *updateFrame {
	f := &updateFrame{Title: absentPatch[string](), State: absentPatch[stateSnapshot](), Cancel: absentPatch[bool](),
		Sender: absentPatch[string](), Recipient: absentPatch[string](), Content: absentPatch[string]()}
	switch {
	case u.AgentMessageChunk != nil:
		f.SessionUpdate, f.MessageID = updateAgentMessageChunk, string(deref(u.AgentMessageChunk.MessageId))
		// 非文本块按标准类型丢弃，不进入根会话正文。
		if u.AgentMessageChunk.Content.Text != nil {
			f.Content = valuePatch(u.AgentMessageChunk.Content.Text.Text)
		}
	case u.ToolCall != nil:
		f.SessionUpdate, f.ToolCallID, f.Kind = updateToolCall, string(u.ToolCall.ToolCallId), string(u.ToolCall.Kind)
		f.toolTitle = u.ToolCall.Title
		input, _ := json.Marshal([]any{f.Kind, f.toolTitle, u.ToolCall.RawInput})
		f.toolStart = sha256.Sum256(input)
		f.Status = string(u.ToolCall.Status)
	case u.ToolCallUpdate != nil:
		f.SessionUpdate, f.ToolCallID = updateToolCallUpdate, string(u.ToolCallUpdate.ToolCallId)
		f.Kind, f.Status = string(deref(u.ToolCallUpdate.Kind)), string(deref(u.ToolCallUpdate.Status))
	case u.SubagentUpdate != nil:
		s := u.SubagentUpdate
		f.SessionUpdate, f.SessionID = updateSubagentUpdate, string(s.SessionId)
		f.Title = stringPatch(s.TitleState(), s.Title)
		if s.StateState() == acp.NullableFieldValue {
			f.State = valuePatch(stateSnapshot{state: stateName(*s.State), stop: idleStopReason(s.State.Idle)})
		} else if s.StateState() == acp.NullableFieldNull {
			f.State = nullPatch[stateSnapshot]()
		}
		switch s.CapabilitiesState() {
		case acp.NullableFieldNull:
			f.Cancel = valuePatch(false)
		case acp.NullableFieldValue:
			f.Cancel = valuePatch(s.Capabilities != nil && s.Capabilities.Cancel != nil)
		}
	case u.SessionMessage != nil:
		m := u.SessionMessage
		f.SessionUpdate, f.MessageID = updateSessionMessage, string(m.MessageId)
		f.Sender = sessionPatch(m.SenderSessionIdState(), m.SenderSessionId)
		f.Recipient = sessionPatch(m.RecipientSessionIdState(), m.RecipientSessionId)
		if m.ContentState() != acp.NullableFieldAbsent {
			f.Content = valuePatch(blocksText(m.Content))
		}
	case u.SessionMessageChunk != nil:
		c := u.SessionMessageChunk
		f.SessionUpdate, f.MessageID = updateSessionMessageChunk, string(c.MessageId)
		f.Content = valuePatch(blockPlaceholder(c.Content))
	case u.UsageUpdate != nil:
		f.SessionUpdate = updateUsageUpdate
		// ACP usage_update 只报告上下文窗口占用与窗口上限，不是本次调用的输入/输出消耗。
		const maxInt64 = uint64(1<<63 - 1)
		if u.UsageUpdate.Used <= maxInt64 {
			v := int64(u.UsageUpdate.Used)
			f.usageUsed = &v
		}
		if u.UsageUpdate.Size <= maxInt64 {
			v := int64(u.UsageUpdate.Size)
			f.usageSize = &v
		}
	default:
		f.SessionUpdate = "other"
	}
	return f
}

// size 是这条视图实际保留的正文字节数，用于发布前缓冲的预算。
func (f *updateFrame) size() int {
	n := len(f.SessionUpdate) + len(f.SessionID) + len(f.MessageID) + len(f.ToolCallID) + len(f.Kind) + len(f.Status) + len(f.toolTitle)
	n += len(f.Title.value) + len(f.State.value.state) + len(f.State.value.stop) + len(f.Sender.value) + len(f.Recipient.value) + len(f.Content.value)
	return n
}

// deref 取可选字符串型枚举的值；省略与 null 都视为空。
func deref[T ~string](p *T) (v T) {
	if p != nil {
		return *p
	}
	return v
}

// stateName 取 state 变体的判别值；自定义状态在 SDK 中是不透明 JSON，只记为 other，不反解。
func stateName(st acp.StateUpdate) string {
	switch {
	case st.Running != nil:
		return st.Running.State
	case st.Idle != nil:
		return st.Idle.State
	case st.RequiresAction != nil:
		return st.RequiresAction.State
	case st.Unknown != nil:
		return st.Unknown.State
	}
	return "other"
}

func lifecycleFromState(state string) runmodel.SubagentLifecycle {
	switch state {
	case "", string(runmodel.SubagentStateUnset):
		return runmodel.SubagentStateUnset
	case string(runmodel.SubagentStateRunning):
		return runmodel.SubagentStateRunning
	case string(runmodel.SubagentStateIdle):
		return runmodel.SubagentStateIdle
	case string(runmodel.SubagentStateRequiresAction):
		return runmodel.SubagentStateRequiresAction
	case string(runmodel.SubagentStateUnknown):
		return runmodel.SubagentStateUnknown
	default:
		return runmodel.SubagentStateOther
	}
}

// sessionPatch 是会话 ID 版本的 stringPatch。
func sessionPatch(state acp.NullableFieldState, v *acp.SessionId) patch[string] {
	if v == nil {
		return stringPatch(state, nil)
	}
	id := string(*v)
	return stringPatch(state, &id)
}

func idleStopReason(idle *acp.StateUpdateIdle) string {
	if idle == nil {
		return ""
	}
	switch {
	case idle.IdleStateUpdate.EndTurn != nil:
		return idle.IdleStateUpdate.EndTurn.StopReason
	case idle.IdleStateUpdate.MaxTokens != nil:
		return idle.IdleStateUpdate.MaxTokens.StopReason
	case idle.IdleStateUpdate.MaxTurnRequests != nil:
		return idle.IdleStateUpdate.MaxTurnRequests.StopReason
	case idle.IdleStateUpdate.Refusal != nil:
		return idle.IdleStateUpdate.Refusal.StopReason
	case idle.IdleStateUpdate.Cancelled != nil:
		return idle.IdleStateUpdate.Cancelled.StopReason
	case idle.IdleStateUpdate.Error != nil:
		return idle.IdleStateUpdate.Error.StopReason
	}
	return ""
}

// blocksText 按标准 ContentBlock 数组取正文；非文本块只留类型名作占位。
func blocksText(blocks []acp.ContentBlock) string {
	parts := make([]string, 0, len(blocks))
	for _, b := range blocks {
		parts = append(parts, blockPlaceholder(b))
	}
	return strings.Join(parts, "\n")
}

func blockPlaceholder(b acp.ContentBlock) string {
	switch {
	case b.Text != nil:
		return b.Text.Text
	case b.Image != nil:
		return "image"
	case b.Audio != nil:
		return "audio"
	case b.ResourceLink != nil:
		return "resource_link"
	case b.Resource != nil:
		return "resource"
	}
	return "unknown"
}

// subagentRunBinding 绑定单个 run 的不可变归属五元组与继承时间预算，用于核对所有子运行与取消边界。
type subagentRunBinding struct {
	goalID     string
	task       runmodel.TaskID
	run        runmodel.RunID
	grantEpoch uint64
	launchID   string
	deadlineAt *time.Time
}

func runBindingFromSpec(spec runmodel.RunSpec, launchID string, deadlineAt *time.Time) subagentRunBinding {
	goalID := spec.Spec.GoalID
	if goalID == "" && spec.Spec.CodingSOP != nil && spec.Spec.CodingSOP.GoalID != "" {
		goalID = spec.Spec.CodingSOP.GoalID
	}
	if goalID == "" && spec.Task != "" {
		goalID = string(spec.Task)
	}
	if launchID == "" && spec.Run != "" {
		launchID = containerPrefix + string(spec.Run)
	}
	var dl *time.Time
	if deadlineAt != nil && !deadlineAt.IsZero() {
		t := deadlineAt.UTC()
		dl = &t
	}
	return subagentRunBinding{
		goalID:     goalID,
		task:       spec.Task,
		run:        spec.Run,
		grantEpoch: spec.GrantEpoch,
		launchID:   launchID,
		deadlineAt: dl,
	}
}

func (b subagentRunBinding) valid() bool {
	return b.task != "" && b.run != "" && b.grantEpoch > 0 && strings.TrimSpace(b.launchID) != ""
}

func (b subagentRunBinding) matchesIdentity(id runmodel.RunIdentity) bool {
	if !b.valid() {
		return false
	}
	if id.Task == "" || id.Run == "" || id.GrantEpoch == 0 || id.Container == "" {
		return false
	}
	return b.task == id.Task && b.run == id.Run && b.grantEpoch == id.GrantEpoch && b.launchID == id.Container
}

type observedSubagent struct {
	id                string
	parent            string
	depth             int
	order             int
	title             string
	state             string
	stop              string
	cancel            bool
	signature         string
	cancelState       runmodel.SubagentCancelState
	cancelAttempts    int
	cancelRequestedAt *time.Time
	reconcileState    runmodel.SubagentReconcileState
	containerState    runmodel.ObservedState
	reconcileDetail   string
	firstSeenAt       time.Time
	updatedAt         time.Time
}

type observedMessage struct {
	sender, recipient, text string
	emitted, full           bool
}

// subagentIndex 是单个 run/连接内的 root→child 归属与受控取消索引。只在首条有效 subagent_update
// 建立归属，后续 patch 不改 parent；深层 child 的直接 parent 本身可以是 child。索引不创建第二套
// Task，不从自由文本认领，不保存 thought 正文、密钥或完整命令行。
//
// 索引有四态：
// - phasePending（root==""）：通知只缓冲，不投射、不授权；
// - phaseOpen（root!=""）：正常观察、结构化登记、投射与授权；
// - phaseCanceling：已开始受控取消，立即拒绝新授权、新公告与活动事件，仅静默吸收已请求取消后代的 idle 确认；
// - phaseFinished：封口，一律丢弃且不可恢复。
// projector 与 permissionBroker 共用这一把锁，状态迁移对两者同时生效。
type subagentIndex struct {
	mu              sync.Mutex
	binding         subagentRunBinding
	redact          func(string) string
	nowFn           func() time.Time
	root            string
	max             int
	phase           indexPhase
	cancelPlanned   bool
	nextOrder       int
	pending         []pendingFrame
	pendingBytes    int
	pendingOverflow bool
	byID            map[string]*observedSubagent
	messages        map[string]*observedMessage
	msgCount        map[string]int
	msgBytes        int
	rejected        map[string]bool
	limitNotes      map[string]bool
}

func newSubagentIndex(max int) *subagentIndex {
	return newSubagentIndexWithBinding(max, subagentRunBinding{}, nil)
}

func newSubagentIndexWithBinding(max int, binding subagentRunBinding, redact func(string) string) *subagentIndex {
	if max <= 0 {
		max = defaultMaxObservedSubagents
	}
	return &subagentIndex{
		binding:    binding,
		redact:     redact,
		nowFn:      time.Now,
		max:        max,
		phase:      phasePending,
		byID:       map[string]*observedSubagent{},
		messages:   map[string]*observedMessage{},
		rejected:   map[string]bool{},
		msgCount:   map[string]int{},
		limitNotes: map[string]bool{},
	}
}

// ensureBinding 在未设置运行时补充运行绑定信息（用于测试夹具等先建索引再绑 projector 的场景）。
func (x *subagentIndex) ensureBinding(spec runmodel.RunSpec, launchID string, deadlineAt *time.Time, redact func(string) string) {
	if x == nil {
		return
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	if !x.binding.valid() {
		b := runBindingFromSpec(spec, launchID, deadlineAt)
		if b.valid() {
			x.binding = b
		}
	}
	if x.redact == nil && redact != nil {
		x.redact = redact
	}
}

func (x *subagentIndex) now() time.Time {
	if x.nowFn != nil {
		return x.nowFn()
	}
	return time.Now()
}

func (x *subagentIndex) redactText(s string) string {
	if x.redact != nil {
		return x.redact(s)
	}
	return s
}

func sanitizeSubagentLabel(s string, max int) string {
	s = strings.ToValidUTF8(s, "\uFFFD")
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if unicode.IsControl(r) {
			b.WriteByte(' ')
			continue
		}
		b.WriteRune(r)
	}
	return truncate(strings.TrimSpace(b.String()), max)
}

func (x *subagentIndex) stateOfLocked(sa *observedSubagent) *runmodel.SubagentState {
	if !x.binding.valid() || x.root == "" || sa == nil {
		return nil
	}
	mode := runmodel.SubagentControlObservedOnly
	scope := runmodel.SubagentCancelScopeRunContainerOnly
	if sa.cancel {
		mode = runmodel.SubagentControlCancelable
		scope = runmodel.SubagentCancelScopeSessionAndContainer
	}
	st := runmodel.SubagentState{
		GoalID:             x.binding.goalID,
		Task:               x.binding.task,
		ParentRun:          x.binding.run,
		GrantEpoch:         x.binding.grantEpoch,
		LaunchIdentity:     x.binding.launchID,
		RootSession:        x.root,
		SessionID:          sa.id,
		ParentSessionID:    sa.parent,
		Depth:              sa.depth,
		Title:              sanitizeSubagentLabel(x.redactText(sa.title), maxObservedTitleLen),
		Lifecycle:          lifecycleFromState(sa.state),
		StopReason:         sanitizeSubagentLabel(sa.stop, 64),
		Observable:         true,
		Cancelable:         sa.cancel,
		ControlMode:        mode,
		CancelScope:        scope,
		InheritedBudgetRef: x.binding.goalID,
		CancelState:        sa.cancelState,
		CancelAttempts:     sa.cancelAttempts,
		ReconcileState:     sa.reconcileState,
		ContainerState:     sa.containerState,
		ReconcileDetail:    sanitizeSubagentLabel(x.redactText(sa.reconcileDetail), 512),
		FirstSeenAt:        sa.firstSeenAt,
		UpdatedAt:          sa.updatedAt,
	}
	if x.binding.deadlineAt != nil {
		dl := *x.binding.deadlineAt
		st.InheritedDeadlineAt = &dl
	}
	if sa.cancelRequestedAt != nil {
		ts := *sa.cancelRequestedAt
		st.CancelRequestedAt = &ts
	}
	return &st
}

// setRoot 发布 session/new 返回的真实根会话 ID，并按到达顺序回放发布前缓冲的通知。
// 回放结果交给调用方投射；空 ID 表示回退到尚未发布。进入取消或封口后不发布、不回放。
func (x *subagentIndex) setRoot(id string) []pendingResult {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.phase == phaseCanceling || x.phase == phaseFinished {
		x.pending, x.pendingBytes, x.pendingOverflow = nil, 0, false
		return nil
	}
	x.root = id
	pending, overflow := x.pending, x.pendingOverflow
	x.pending, x.pendingBytes, x.pendingOverflow = nil, 0, false
	if id == "" {
		x.phase = phasePending
		return nil
	}
	x.phase = phaseOpen
	var out []pendingResult
	for _, pf := range pending {
		out = append(out, x.replayLocked(pf))
	}
	if overflow {
		out = append(out, pendingResult{text: "event=limit kind=pre_root", emit: true})
	}
	return out
}

func (x *subagentIndex) replayLocked(pf pendingFrame) pendingResult {
	res := x.observeLocked(pf.outer, pf.upd)
	if !res.handled {
		return pendingResult{root: pf.upd}
	}
	return pendingResult{
		text:         res.text,
		emit:         res.emit,
		subagent:     res.subagent,
		childTool:    res.childTool,
		childUsage:   res.childUsage,
		childSession: res.childSession,
	}
}

// holdLocked 暂存一条 root 发布前的通知。空外层会话永远不可能成为 root 或已公告后代，直接丢弃。
func (x *subagentIndex) holdLocked(outer string, upd *updateFrame) {
	if outer == "" {
		return
	}
	n := len(outer) + upd.size()
	if len(x.pending) >= maxPendingFrames || x.pendingBytes+n > maxPendingBytes {
		x.pendingOverflow = true
		return
	}
	x.pending = append(x.pending, pendingFrame{outer: outer, upd: upd})
	x.pendingBytes += n
}

// bound 报告 sessionID 是否属于本 run：根会话或已公告的后代。取消开始或封口后一律拒绝。
func (x *subagentIndex) bound(sessionID string) bool {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.phase != phaseOpen || sessionID == "" || x.root == "" {
		return false
	}
	return sessionID == x.root || x.byID[sessionID] != nil
}

// open 报告 run 是否仍在接收：root 已发布且尚未进入取消或封口。
func (x *subagentIndex) open() bool {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.phase == phaseOpen && x.root != ""
}

// rootSession 返回已发布的受控根会话 ID（未发布时为空）。
func (x *subagentIndex) rootSession() string {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.root
}

// finish 封口：之后到达的任何通知不再投射、不再建立归属、不再授权，缓冲一并清空且不再恢复接收。
func (x *subagentIndex) finish() {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.phase = phaseFinished
	x.pending, x.pendingBytes, x.pendingOverflow = nil, 0, false
}

// beginCancelForIdentity 按目标运行身份核对后进入受控取消阶段，返回应逐个发送 session/cancel 的
// 受控子会话列表（从深到浅叶优先、确定性逆序）。
//
// 严格边界：
// - 归属身份（Task/Run/GrantEpoch/Container/RootSession）不匹配时拒绝且返回 nil；
// - 已处于 idle 的子运行标为 skipped_terminated，不发取消；
// - 未声明 capabilities.cancel 或能力被清空的子运行标为 skipped_unsupported，绝不发取消；
// - 仅对同一 run 规划一次，幂等防重发；
// - 进入 phaseCanceling 后立即拒绝任何新权限、新公告与活动投射，但静默吸收已发取消子运行的 idle 确认。
func (x *subagentIndex) beginCancelForIdentity(id runmodel.RunIdentity, now time.Time) ([]string, bool) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if !x.binding.matchesIdentity(id) {
		return nil, false
	}
	if x.root == "" || (id.Session != "" && x.root != id.Session) {
		return nil, false
	}
	if x.phase != phaseFinished {
		x.phase = phaseCanceling
	}
	x.pending, x.pendingBytes, x.pendingOverflow = nil, 0, false
	if x.cancelPlanned {
		return nil, true
	}
	x.cancelPlanned = true

	list := make([]*observedSubagent, 0, len(x.byID))
	for _, sa := range x.byID {
		list = append(list, sa)
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].depth != list[j].depth {
			return list[i].depth > list[j].depth
		}
		return list[i].order > list[j].order
	})

	var targets []string
	for _, sa := range list {
		if now.IsZero() {
			now = x.now()
		}
		switch {
		case lifecycleFromState(sa.state).Terminated():
			sa.cancelState = runmodel.SubagentCancelSkippedTerminated
			sa.reconcileDetail = "停止前子运行已报告 idle，跳过发送取消"
			sa.updatedAt = now
		case !sa.cancel:
			sa.cancelState = runmodel.SubagentCancelSkippedUnsupported
			sa.reconcileDetail = "子运行仅观察或未声明 cancel 能力，不发送单独取消，由执行容器回收核对"
			sa.updatedAt = now
		default:
			targets = append(targets, sa.id)
		}
	}
	return targets, true
}

// recordCancelResult 记录对单个确认可控子运行发送 session/cancel 的结果。
func (x *subagentIndex) recordCancelResult(id runmodel.RunIdentity, sessionID string, sendErr error, now time.Time) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if !x.binding.matchesIdentity(id) || x.root == "" || (id.Session != "" && x.root != id.Session) {
		return
	}
	sa := x.byID[sessionID]
	if sa == nil || !sa.cancel {
		return
	}
	if now.IsZero() {
		now = x.now()
	}
	sa.cancelAttempts++
	sa.updatedAt = now
	if sendErr != nil {
		sa.cancelState = runmodel.SubagentCancelSendFailed
		sa.reconcileState = runmodel.SubagentReconcileUnconfirmed
		sa.reconcileDetail = sanitizeSubagentLabel("发送子会话取消通知失败: "+x.redactText(sendErr.Error()), 512)
		return
	}
	ts := now
	sa.cancelRequestedAt = &ts
	if sa.cancelState != runmodel.SubagentCancelConfirmed {
		sa.cancelState = runmodel.SubagentCancelRequested
		sa.reconcileDetail = "已发送标准 ACP session/cancel 通知，待子状态或执行容器回收确认"
	}
}

// reconcileContainer 结合执行容器/沙箱回收核对结果更新全部已登记子运行的最终状态并返回有序快照。
// 身份不匹配时返回 nil，绝不串改其他运行的子状态。
func (x *subagentIndex) reconcileContainer(id runmodel.RunIdentity, confirmed bool, containerState runmodel.ObservedState, detail string, now time.Time) []runmodel.SubagentState {
	x.mu.Lock()
	defer x.mu.Unlock()
	if !x.binding.matchesIdentity(id) || x.root == "" || (id.Session != "" && x.root != id.Session) {
		return nil
	}
	if now.IsZero() {
		now = x.now()
	}
	cleanDetail := sanitizeSubagentLabel(x.redactText(detail), 320)
	for _, sa := range x.byID {
		sa.containerState = containerState
		sa.updatedAt = now
		if confirmed {
			sa.reconcileState = runmodel.SubagentReconcileTerminated
			switch sa.cancelState {
			case runmodel.SubagentCancelConfirmed:
				sa.reconcileDetail = "子会话已确认取消且执行容器已回收终止"
			case runmodel.SubagentCancelRequested:
				sa.reconcileDetail = "已发送子会话取消通知（无协议回执），所属执行容器已确认回收终止"
			case runmodel.SubagentCancelSendFailed:
				sa.reconcileDetail = "子会话取消通知发送失败，但所属执行容器已确认回收终止"
			case runmodel.SubagentCancelSkippedUnsupported:
				sa.reconcileDetail = "子运行仅观察/不支持单独取消，已随执行容器回收确认终止"
			case runmodel.SubagentCancelSkippedTerminated:
				sa.reconcileDetail = "子运行停止前已处于 idle，所属执行容器已确认回收"
			default:
				if lifecycleFromState(sa.state).Terminated() {
					sa.reconcileDetail = "子运行已报告 idle 且所属执行容器已确认回收"
				} else {
					sa.reconcileDetail = "运行结束前子运行未报告 idle，已由执行容器回收确认终止"
				}
			}
			continue
		}
		sa.reconcileState = runmodel.SubagentReconcileUnconfirmed
		prefix := "所属执行容器回收未确认，保留未确认状态并阻止重发"
		switch sa.cancelState {
		case runmodel.SubagentCancelSendFailed:
			prefix = "子会话取消通知发送失败且执行容器回收未确认，阻止重发"
		case runmodel.SubagentCancelRequested:
			prefix = "已发子会话取消但无回执且执行容器回收未确认，阻止重发"
		case runmodel.SubagentCancelSkippedUnsupported:
			prefix = "子运行不支持单独取消且执行容器回收未确认，阻止重发"
		case runmodel.SubagentCancelSkippedTerminated:
			prefix = "子运行上次报告 idle，但所属执行容器回收未确认，阻止重发"
		}
		if cleanDetail != "" {
			sa.reconcileDetail = sanitizeSubagentLabel(prefix+"（"+cleanDetail+"）", 512)
		} else {
			sa.reconcileDetail = prefix
		}
	}
	return x.snapshotLocked()
}

// snapshotForIdentity 在严格核对 RunIdentity 后返回全部已登记子运行的深拷贝快照。
func (x *subagentIndex) snapshotForIdentity(id runmodel.RunIdentity) []runmodel.SubagentState {
	x.mu.Lock()
	defer x.mu.Unlock()
	if !x.binding.matchesIdentity(id) || x.root == "" || (id.Session != "" && x.root != id.Session) {
		return nil
	}
	return x.snapshotLocked()
}

// snapshotUnconfirmedForIdentity 返回标记为未确认状态的子运行快照（用于 Stop 超时等停止未确认回执）。
func (x *subagentIndex) snapshotUnconfirmedForIdentity(id runmodel.RunIdentity, containerState runmodel.ObservedState, detail string, now time.Time) []runmodel.SubagentState {
	x.mu.Lock()
	defer x.mu.Unlock()
	if !x.binding.matchesIdentity(id) || x.root == "" || (id.Session != "" && x.root != id.Session) {
		return nil
	}
	if now.IsZero() {
		now = x.now()
	}
	out := x.snapshotLocked()
	cleanDetail := sanitizeSubagentLabel(x.redactText(detail), 320)
	for i := range out {
		out[i].ReconcileState = runmodel.SubagentReconcileUnconfirmed
		out[i].ContainerState = containerState
		out[i].UpdatedAt = now
		if cleanDetail != "" {
			out[i].ReconcileDetail = sanitizeSubagentLabel("停止尚未确认，阻止重发（"+cleanDetail+"）", 512)
		} else {
			out[i].ReconcileDetail = "停止尚未确认，阻止重发"
		}
	}
	return out
}

func (x *subagentIndex) snapshotLocked() []runmodel.SubagentState {
	if len(x.byID) == 0 || !x.binding.valid() || x.root == "" {
		return nil
	}
	list := make([]*observedSubagent, 0, len(x.byID))
	for _, sa := range x.byID {
		list = append(list, sa)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].order < list[j].order })
	out := make([]runmodel.SubagentState, 0, len(list))
	for _, sa := range list {
		if st := x.stateOfLocked(sa); st != nil {
			out = append(out, *st)
		}
	}
	return out
}

// classifyLocked 只认真实 root 或已公告后代。空、外来、未公告的父一律 scopeForeign，
// 既不建立归属也不授予权限。
func (x *subagentIndex) classifyLocked(outer string) (string, string, scope) {
	switch {
	case outer != "" && outer == x.root:
		return "", "", scopeRoot
	case outer != "" && x.byID[outer] != nil:
		return outer, x.byID[outer].parent, scopeChild
	}
	return outer, "", scopeForeign
}

// observe 处理一条已投影的 session/update 视图。handled=true 表示事件已由映射决定：emit 时 text 需投射。
// root 未发布时缓冲待回放，取消期静默吸收已知后代的 idle 确认，封口后丢弃；都不会落入根会话通用投射。
func (x *subagentIndex) observe(outer string, f *updateFrame) observeResult {
	x.mu.Lock()
	defer x.mu.Unlock()
	switch x.phase {
	case phaseFinished:
		return observeResult{handled: true}
	case phaseCanceling:
		x.observeCancelAckLocked(outer, f)
		return observeResult{handled: true}
	case phasePending:
		x.holdLocked(outer, f)
		return observeResult{handled: true}
	default:
		return x.observeLocked(outer, f)
	}
}

// observeCancelAckLocked 在取消窗口内静默吸收已登记子运行的状态更新（特别是转 idle 确认），
// 绝不登记新子运行、绝不修改归属、绝不向观察者泄漏迟到文本事件。
func (x *subagentIndex) observeCancelAckLocked(outer string, f *updateFrame) {
	if f == nil || f.SessionUpdate != updateSubagentUpdate || f.SessionID == "" {
		return
	}
	sa := x.byID[f.SessionID]
	if sa == nil || sa.parent != outer || !f.State.present() {
		return
	}
	now := x.now()
	sa.state = truncate(f.State.value.state, 32)
	sa.stop = truncate(f.State.value.stop, 32)
	sa.updatedAt = now
	if lifecycleFromState(sa.state).Terminated() && sa.cancelState == runmodel.SubagentCancelRequested {
		sa.cancelState = runmodel.SubagentCancelConfirmed
		sa.reconcileDetail = "子会话已响应取消并报告 idle"
	}
}

func (x *subagentIndex) observeLocked(outer string, f *updateFrame) observeResult {
	actor, parent, sc := x.classifyLocked(outer)
	if sc == scopeForeign {
		text, emit, handled := x.rejectLocked(outer, "unannounced")
		return observeResult{text: text, emit: emit, handled: handled}
	}
	switch f.SessionUpdate {
	case updateSubagentUpdate:
		return x.announceLocked(outer, f)
	case updateSessionMessage, updateSessionMessageChunk:
		text, emit, handled := x.messageLocked(outer, parent, sc, f)
		return observeResult{text: text, emit: emit, handled: handled}
	}
	if sc == scopeRoot {
		return observeResult{}
	}
	if f.SessionUpdate == updateToolCall || f.SessionUpdate == updateToolCallUpdate {
		return observeResult{handled: true, childTool: f, childSession: actor}
	}
	if f.SessionUpdate == updateUsageUpdate {
		return observeResult{handled: true, childUsage: f, childSession: actor}
	}
	text, emit, handled := x.activityLocked(actor, parent, f)
	return observeResult{text: text, emit: emit, handled: handled}
}

func (x *subagentIndex) activityLocked(actor, parent string, f *updateFrame) (string, bool, bool) {
	head := "subagent=" + actor + " parent=" + parent
	switch f.SessionUpdate {
	case updateAgentMessageChunk:
		if !f.Content.present() {
			return "", false, true
		}
		return head + " event=agent_message text=" + f.Content.value, true, true

	}
	return "", false, true
}

func (x *subagentIndex) announceLocked(outer string, f *updateFrame) observeResult {
	if f.SessionID == "" || len(f.SessionID) > maxObservedIDLen {
		return observeResult{handled: true}
	}
	if f.SessionID == x.root || f.SessionID == outer {
		text, emit, handled := x.rejectLocked(f.SessionID, "ownership")
		return observeResult{text: text, emit: emit, handled: handled}
	}
	now := x.now()
	sa, known := x.byID[f.SessionID]
	if !known {
		if len(x.byID) >= x.max {
			text, emit, handled := x.limitLocked("subagents", "subagent="+f.SessionID)
			return observeResult{text: text, emit: emit, handled: handled}
		}
		depth := 1
		if outer != x.root {
			if p := x.byID[outer]; p != nil {
				depth = p.depth + 1
			}
		}
		if depth > maxObservedDepth {
			text, emit, handled := x.limitLocked("depth", "subagent="+f.SessionID)
			return observeResult{text: text, emit: emit, handled: handled}
		}
		x.nextOrder++
		sa = &observedSubagent{
			id:             f.SessionID,
			parent:         outer,
			depth:          depth,
			order:          x.nextOrder,
			cancelState:    runmodel.SubagentCancelNotRequested,
			reconcileState: runmodel.SubagentReconcileActive,
			firstSeenAt:    now,
			updatedAt:      now,
		}
		x.byID[f.SessionID] = sa
	} else if sa.parent != outer {
		text, emit, handled := x.rejectLocked(f.SessionID, "ownership")
		return observeResult{text: text, emit: emit, handled: handled}
	}
	if f.Title.present() {
		sa.title = truncate(f.Title.value, maxObservedTitleLen)
	}
	if f.Cancel.present() {
		sa.cancel = f.Cancel.value
	}
	if f.State.present() {
		// null 清空为未确认，不等于 idle；具体对象整体替换旧快照。
		sa.state, sa.stop = truncate(f.State.value.state, 32), truncate(f.State.value.stop, 32)
	}
	signature := sa.title + "\x00" + sa.state + "\x00" + sa.stop + "\x00" + strconv.FormatBool(sa.cancel)
	if sa.signature != "" && signature == sa.signature {
		return observeResult{handled: true}
	}
	event := "announced"
	if sa.signature != "" {
		event = "updated"
	}
	sa.signature = signature
	sa.updatedAt = now
	state := sa.state
	if state == "" {
		state = "unset"
	}
	text := "subagent=" + sa.id + " parent=" + sa.parent + " event=" + event + " title=" + sa.title +
		" state=" + state + " stop=" + sa.stop + " cancel=" + strconv.FormatBool(sa.cancel)
	return observeResult{
		text:     text,
		emit:     true,
		handled:  true,
		subagent: x.stateOfLocked(sa),
	}
}

func (x *subagentIndex) messageLocked(outer, parent string, sc scope, f *updateFrame) (string, bool, bool) {
	if f.MessageID == "" || len(f.MessageID) > maxObservedIDLen {
		return "", false, true
	}
	sender, recipient := f.Sender.value, f.Recipient.value
	child := ""
	switch sc {
	case scopeChild:
		child = outer
	case scopeRoot:
		// 根会话上的消息视图只在其 sender/recipient 是已公告后代时才属于子会话观察。
		for _, c := range []string{sender, recipient} {
			if x.byID[c] != nil {
				child = c
				break
			}
		}
		parent = x.root
		if child == "" {
			return "", false, true
		}
	}
	for _, c := range []string{sender, recipient} {
		if c != "" && c != x.root && c != child && x.byID[c] == nil {
			return x.rejectLocked(c, "unannounced")
		}
	}
	key := outer + "\x00" + f.MessageID
	msg := x.messages[key]
	if msg == nil {
		if x.msgCount[child] >= maxObservedMessagesPerSubagent || len(x.messages) >= x.max*maxObservedMessagesPerSubagent || x.msgBytes >= x.max*maxObservedMessageBytes {
			return x.limitLocked("messages", "subagent="+child)
		}
		msg = &observedMessage{sender: sender, recipient: recipient}
		x.messages[key] = msg
		x.msgCount[child]++
	}
	head := "subagent=" + child + " parent=" + parent + " id=" + truncate(f.MessageID, maxObservedIDLen)
	text, hasText := f.Content.value, f.Content.present()
	if f.SessionUpdate == updateSessionMessageChunk {
		if !hasText || text == "" || msg.full {
			return "", false, true
		}
		room := maxObservedMessageBytes - len(msg.text)
		if room <= 0 || x.msgBytes >= x.max*maxObservedMessageBytes {
			msg.full = true
			return head + " event=message_dropped reason=limit", true, true
		}
		added := truncate(text, room)
		msg.text += added
		x.msgBytes += len(added)
		return head + " event=message_chunk text=" + added, true, true
	}
	before := msg.sender + "\x00" + msg.recipient + "\x00" + msg.text
	if f.Sender.present() {
		msg.sender = f.Sender.value
	}
	if f.Recipient.present() {
		msg.recipient = f.Recipient.value
	}
	if hasText {
		msg.text = truncate(text, maxObservedMessageBytes)
	}
	after := msg.sender + "\x00" + msg.recipient + "\x00" + msg.text
	if msg.emitted && before == after {
		return "", false, true
	}
	msg.emitted = true
	return head + " event=message from=" + party(msg.sender, x.root) + " to=" + party(msg.recipient, x.root) +
		" text=" + msg.text, true, true
}

func party(id, root string) string {
	switch {
	case id == "":
		return "-"
	case id == root:
		return "root"
	}
	return id
}

// rejectLocked 对同一 session 只投射一次拒绝事实，重复帧不产生空事件。
func (x *subagentIndex) rejectLocked(id, reason string) (string, bool, bool) {
	if x.rejected[id] {
		return "", false, true
	}
	if len(x.rejected) >= x.max {
		return x.limitLocked("rejected", "")
	}
	x.rejected[id] = true
	return "subagent=" + truncate(id, maxObservedIDLen) + " event=rejected reason=" + reason, true, true
}

func (x *subagentIndex) limitLocked(kind, subject string) (string, bool, bool) {
	if x.limitNotes[kind] {
		return "", false, true
	}
	x.limitNotes[kind] = true
	if subject != "" {
		subject += " "
	}
	text := subject + "event=limit kind=" + kind
	// 仅子会话观察上限对应可配置键；pre_root 缓冲与深度是固定技术保护，不提示可调键。
	if kind == "subagents" || kind == "rejected" {
		text += fmt.Sprintf(" max=%d key=%s", x.max, diagKeyMaxObservedSubagents)
	}
	return text, true, true
}
