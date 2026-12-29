package conversation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/caelis-labs/acp-go-sdk"

	"teda/internal/boxlite"
	"teda/internal/l3model"
	"teda/internal/roleprompt"
)

const boxLiteAdviserBackend = "boxlite"

type BoxLiteAdviser struct {
	Agent         string
	Model         string
	ScopeRevision string
	Run           func(context.Context, boxlite.Turn) (boxlite.Report, error)
	Forward       boxlite.Forward
	CheckNoGuest  func(context.Context) (bool, error)
}

func (a BoxLiteAdviser) ready() bool {
	return a.Agent != "" && a.Model != "" && a.Run != nil && a.Forward != nil
}

func (o *Owner) configuredBoxLiteAdviser(ref string) (BoxLiteAdviser, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	a, ok := o.sandboxCfg.BoxLiteAgents[ref]
	return a, o.sandboxCfg.EffectiveMode() != AdviserSandboxModeOff && ok
}

func (o *Owner) turnBoxLiteAdviser(c *Conversation, req turnReq, adviser BoxLiteAdviser) {
	if !adviser.ready() || modelMismatch(o.pinnedModelFor(c.agent), adviser.Model) {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.stage != StageClosed {
			c.failLocked("该顾问的独立 BoxLite 模型登记不可用或与固定模型不一致。")
		}
		return
	}
	id, err := newRef()
	if err != nil {
		c.mu.Lock()
		c.failLocked("无法建立顾问隔离运行标识。")
		c.mu.Unlock()
		return
	}
	sys := o.buildL3SystemPrompt(req)
	if !o.adviser {
		sys = roleprompt.WithGuide("chat", sys)
	}
	userText := req.text
	if req.cancelNote != "" {
		userText = "[宿主说明：" + req.cancelNote + "]\n\n" + userText
	}

	c.mu.Lock()
	if c.stage == StageClosed {
		c.mu.Unlock()
		return
	}
	if c.cancelFiredLocked() {
		c.cancelLocked(cancelBeforeSendMsg)
		c.mu.Unlock()
		return
	}
	if c.boxLiteGoal != req.goalID {
		c.boxLiteGoal, c.l3History = req.goalID, nil
	}
	if c.boxLiteStopUnconfirmedLocked() {
		c.failLocked("上轮顾问来宾的回收未确认，本会话未开始新的执行。")
		c.mu.Unlock()
		return
	}
	userVisible := ""
	for i := len(c.entries) - 1; i >= 0; i-- {
		if c.entries[i].Kind == "user" {
			userVisible = c.entries[i].Text
			break
		}
	}
	if req.goalTurn != nil {
		userText = req.goalTurn.Context + "\n\n[当前用户输入]\n" + userText
	}
	prompt := boxLiteAdviserPrompt(sys, c.l3History, userText)
	visibleStart := len(c.entries)
	sig := c.turnCancel
	c.agentName = adviser.Model
	c.rootID = ""
	c.turnBytes, c.turnText, c.over, c.assistantOpen = 0, 0, false, false
	c.turnToolWarned, c.turnPermWarned = false, false
	c.turnAssistant.Reset()
	c.mcodeHold = ""
	c.resetOfferStateLocked()
	c.adviserAskAllowed = req.supportsDraftQuestion
	c.actionTurnCtx = cloneAdviserActionContext(req.actionContext)
	boundary := boxLiteAdviserBoundary(false)
	c.boundary = &boundary
	c.lastProc = &ProcessRecord{
		Handle: id, ConversationRef: c.ref, AgentRef: c.agent, Backend: boxLiteAdviserBackend,
		State: ProcessStateRunning, StartedAt: time.Now(), Boundary: boundary,
	}
	c.stage = StageResponding
	c.setActivityWaitingModelLocked(0, 0)
	c.mu.Unlock()

	ctx, cancel := o.withTurnTimeout(c.ctx)
	defer cancel()
	if sig != nil {
		go func() {
			select {
			case <-sig.done:
				c.mu.Lock()
				if c.lastProc != nil && c.lastProc.Handle == id && c.lastProc.State == ProcessStateRunning {
					c.lastProc.State = ProcessStateStopping
				}
				c.mu.Unlock()
				cancel()
			case <-ctx.Done():
			}
		}()
	}
	timeout := o.effectiveTurnTimeout()
	if timeout <= 0 || timeout > time.Hour {
		timeout = time.Hour
	}
	if timeout < time.Second {
		timeout = time.Second
	}
	forward := adviser.Forward
	if req.goalContext != nil {
		forward = func(ctx context.Context, call boxlite.Call) (boxlite.Reply, error) {
			if !req.goalContext.Admit(ctx) {
				return boxlite.Reply{}, errors.New("目标或授权已变化")
			}
			return adviser.Forward(ctx, call)
		}
	}
	report, err := adviser.Run(ctx, boxlite.Turn{
		Name: id, Agent: adviser.Agent, Prompt: prompt, Timeout: timeout, Forward: forward,
		OnEvent: func(raw json.RawMessage) {
			c.projectBoxLiteAdviserEvent(raw)
			c.mu.Lock()
			over := c.over
			c.mu.Unlock()
			if over {
				cancel()
			}
		},
	})

	c.mu.Lock()
	defer c.mu.Unlock()
	c.rootID = ""
	verified := report.InstanceID != "" && report.FileBoundary && report.RelayReady
	boundary = boxLiteAdviserBoundary(verified)
	c.boundary = &boundary
	c.lastProc.Boundary = boundary
	c.lastProc.GuestBootID = report.BootID
	c.lastProc.ModelCalls = report.ModelCalls
	c.lastProc.EndedAt = time.Now()
	c.lastProc.StopConfirmed = report.Removed || report.NotDispatched
	switch {
	case report.Removed:
		c.lastProc.State = ProcessStateTerminated
		c.lastProc.Detail = "BoxLite 已回收本轮顾问来宾"
	case report.NotDispatched:
		c.lastProc.State = ProcessStateTerminated
		c.lastProc.Detail = "BoxLite 已核实本轮未派发来宾"
	default:
		c.lastProc.State = ProcessStateStopUnconfirmed
		c.lastProc.Detail = boxLiteStopUnconfirmedDetail(id)
	}
	if c.stage == StageClosed {
		return
	}
	c.queueBoundaryDetailLocked(boundary, "")
	switch {
	case report.NotDispatched && sig != nil && sig.fired():
		c.cancelLocked(cancelBeforeSendMsg)
	case report.NotDispatched:
		c.failLocked("BoxLite 未派发本轮顾问来宾。请检查受信运行登记后重试。")
	case !report.Removed:
		c.failLocked(c.lastProc.Detail + "。刷新对话可重新核对回收状态。")
	case c.over:
		c.failLocked("本轮回复超过上限，顾问来宾已回收。")
	case sig != nil && sig.fired() && err != nil:
		c.cancelLocked("已取消本轮，BoxLite 已核实来宾回收。")
	case err != nil && ctx.Err() == context.DeadlineExceeded:
		c.failLocked("本轮超过时间上限，BoxLite 已核实来宾回收。")
	case !verified:
		c.failLocked("BoxLite 未建立完整的顾问隔离与模型通道，来宾已回收。")
	case err != nil || report.StopReason != "end_turn":
		c.failLocked("BoxLite 顾问本轮未获得完整回答，原输入已保留。")
	case c.turnText == 0:
		c.failLocked("BoxLite 顾问未返回文字回答。")
	default:
		if sig != nil && sig.fired() {
			c.resetOfferStateLocked()
			c.flushMcodeHoldLocked()
			c.flushPendingDetailsLocked()
			c.appendLocked("status", cancelTooLateMsg, false)
		} else if c.adviserMode() {
			c.finishAdviserTurnLocked(ctx, req)
		} else {
			c.flushMcodeHoldLocked()
			c.flushPendingDetailsLocked()
		}
		c.assistantOpen = false
		var visible strings.Builder
		for _, entry := range c.entries[visibleStart:] {
			if entry.Kind == "assistant" {
				visible.WriteString(entry.Text)
			}
		}
		c.l3History = boxLiteAdviserHistory(append(c.l3History,
			l3model.Message{Role: "user", Content: userVisible},
			l3model.Message{Role: "assistant", Content: visible.String()},
		))
		c.clearActivityLocked()
		c.stage = StageIdle
	}
}

func modelMismatch(pinned, registered string) bool {
	return pinned != "" && pinned != registered
}

func (c *Conversation) projectBoxLiteAdviserEvent(raw json.RawMessage) {
	var frame struct {
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
		Result struct {
			SessionID string `json:"sessionId"`
		} `json:"result"`
	}
	if json.Unmarshal(raw, &frame) != nil {
		return
	}
	if frame.Result.SessionID != "" {
		c.mu.Lock()
		if c.rootID == "" && c.stage == StageResponding {
			c.rootID = frame.Result.SessionID
		}
		c.mu.Unlock()
	}
	if frame.Method != "session/update" {
		return
	}
	var update acp.SessionNotification
	if json.Unmarshal(frame.Params, &update) == nil {
		_ = c.handleSessionUpdate(nil, update, 0)
	}
}

func boxLiteAdviserPrompt(system string, history []l3model.Message, current string) string {
	base := system + "\n\n[宿主边界：当前轮在空白来宾运行，只能使用登记的顾问模型。]"
	if len(history) == 0 {
		return base + "\n\n" + current
	}
	for len(history) > 0 {
		data, _ := json.Marshal(history)
		if len(data) <= 24<<10 {
			return fmt.Sprintf("%s\n\n[此前可见对话，仅作参考]\n%s\n\n[当前用户输入]\n%s", base, data, current)
		}
		history = history[2:]
	}
	return base + "\n\n" + current
}

func boxLiteAdviserHistory(history []l3model.Message) []l3model.Message {
	total := 0
	for i := len(history) - 2; i >= 0; i -= 2 {
		total += len(history[i].Content) + len(history[i+1].Content)
		if total > 24<<10 {
			return append([]l3model.Message(nil), history[i+2:]...)
		}
	}
	return history
}

func boxLiteAdviserBoundary(verified bool) BoundaryStatus {
	boundary, _ := evaluateRuntimeBoundary(verified, boxLiteAdviserBackend, "", permOutcomeNotAdvertised)
	if verified {
		boundary.OSSandboxBackend = boxLiteAdviserBackend
		boundary.RiskSummary = "已核实 BoxLite 空白来宾。只开放登记的模型通道，ACP 额外权限请求由 acpx 拒绝。"
	} else {
		boundary.RiskSummary = "本轮顾问来宾尚未返回完整隔离证据。"
	}
	return boundary
}

func (c *Conversation) boxLiteProcessRecord() *ProcessRecord {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.lastProc == nil || c.lastProc.Backend != boxLiteAdviserBackend {
		return nil
	}
	return cloneProcessRecord(c.lastProc)
}

func (o *Owner) boxLiteProcessRecords(onlyUnconfirmed bool) []ProcessRecord {
	o.mu.Lock()
	defer o.mu.Unlock()
	var records []ProcessRecord
	for _, c := range o.convs {
		if record := c.boxLiteProcessRecord(); record != nil &&
			(!onlyUnconfirmed || record.State == ProcessStateStopUnconfirmed) {
			records = append(records, *record)
		}
	}
	return records
}

func boxLiteStopUnconfirmedDetail(id string) string {
	return "BoxLite 顾问来宾停止未确认（运行 " + id + "）"
}

func (c *Conversation) boxLiteStopUnconfirmedLocked() bool {
	return c.lastProc != nil && c.lastProc.Backend == boxLiteAdviserBackend &&
		(c.lastProc.State == ProcessStateStopUnconfirmed || (c.stage == StageClosed && !c.lastProc.StopConfirmed))
}

func (o *Owner) boxLiteSendBlockedLocked(agentRef string, except *Conversation) bool {
	if _, ok := o.sandboxCfg.BoxLiteAgents[agentRef]; !ok || o.sandboxCfg.EffectiveMode() == AdviserSandboxModeOff {
		return false
	}
	for _, c := range o.convs {
		if c == except {
			continue
		}
		c.mu.Lock()
		blocked := c.boxLiteStopUnconfirmedLocked()
		c.mu.Unlock()
		if blocked {
			return true
		}
	}
	return false
}

func (o *Owner) reconcileBoxLiteProcess(ctx context.Context, c *Conversation) {
	adviser, configured := o.configuredBoxLiteAdviser(c.agent)
	if !configured || adviser.CheckNoGuest == nil {
		return
	}
	c.mu.Lock()
	if c.lastProc == nil || c.lastProc.Backend != boxLiteAdviserBackend ||
		c.lastProc.State != ProcessStateStopUnconfirmed || c.boxLiteChecking {
		c.mu.Unlock()
		return
	}
	id := c.lastProc.Handle
	c.boxLiteChecking = true
	c.mu.Unlock()

	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	empty, err := adviser.CheckNoGuest(ctx)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.boxLiteChecking = false
	if err != nil || !empty || c.lastProc.Handle != id || c.lastProc.State != ProcessStateStopUnconfirmed {
		return
	}
	c.lastProc.State = ProcessStateTerminated
	c.lastProc.StopConfirmed = true
	c.lastProc.Detail = "BoxLite 已重新核实来宾回收（运行 " + id + "）"
	if c.stage == StageFailed {
		c.lastErr = c.lastProc.Detail + "。原输入已保留，可重新发送。"
	}
}
