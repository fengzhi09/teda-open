package conversation

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestCancelFixtureProcess 让测试二进制充当可取消的 ACP Agent，经真实 stdin/stdout JSON 回应真实 SDK；不调用任何模型。
// prompt 最后一行决定行为：HOLD 回一条部分回答后停在本轮，直到收到 session/cancel 才以 cancelled 结束；
// STUBBORN 同样停在本轮但无视取消；LATE 回一条部分回答后仍以 end_turn 完整结束；其它文本正常回答。
// 进程事件逐行写入 FAKE_LOG：start、prompt <最后一行>、cancel、cancel-ignored、cancel-idle。
func TestCancelFixtureProcess(t *testing.T) {
	helper := false
	for i, a := range os.Args {
		if a == "--" && i+1 < len(os.Args) {
			helper = true
		}
	}
	if !helper {
		return
	}
	logPath := os.Getenv("FAKE_LOG")
	logf := func(event string) {
		if logPath == "" {
			return
		}
		f, err := os.OpenFile(logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			return
		}
		_, _ = f.WriteString(event + "\n")
		_ = f.Close()
	}
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(make([]byte, 1<<20), 1<<20)
	var mu sync.Mutex
	reply := func(v any) {
		mu.Lock()
		defer mu.Unlock()
		_ = json.NewEncoder(os.Stdout).Encode(v)
	}
	session := fmt.Sprintf("cancel-session-%d", os.Getpid()) // 每个进程一个；跨轮相同才证明复用了同一进程与 session
	prompts, stubborn := 0, false
	var pending any
	chunk := func(text string) {
		reply(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": session,
			"update": map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": text}}}})
	}
	logf("start")
	for in.Scan() {
		var m map[string]any
		if json.Unmarshal(in.Bytes(), &m) != nil {
			continue
		}
		id := m["id"]
		switch m["method"] {
		case "initialize":
			reply(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"protocolVersion": 1, "agentCapabilities": map[string]any{}}})
		case "session/new":
			reply(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"sessionId": session}})
		case "session/cancel":
			if stubborn {
				logf("cancel-ignored")
				continue
			}
			if pending == nil {
				logf("cancel-idle")
				continue
			}
			logf("cancel")
			reply(map[string]any{"jsonrpc": "2.0", "id": pending, "result": map[string]any{"stopReason": "cancelled"}})
			pending = nil
		case "session/prompt":
			prompts++
			text := retryPromptText(m)
			last := text
			if i := strings.LastIndexByte(text, '\n'); i >= 0 {
				last = text[i+1:]
			}
			logf("prompt " + last)
			switch last {
			case "HOLD", "STUBBORN":
				chunk(fmt.Sprintf("partial sid=%s n=%d", session, prompts))
				pending, stubborn = id, last == "STUBBORN"
			case "LATE":
				chunk(fmt.Sprintf("partial sid=%s n=%d", session, prompts))
				time.Sleep(600 * time.Millisecond)
				chunk(" ok")
				reply(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"stopReason": "end_turn"}})
			default:
				chunk(fmt.Sprintf("sid=%s n=%d first=%t raw=%t", session, prompts, strings.HasPrefix(text, systemContext), !strings.Contains(text, "\n")))
				chunk(" ok")
				reply(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"stopReason": "end_turn"}})
			}
		}
	}
	os.Exit(0)
}

// cancelOwner 启动可取消的离线 Agent 夹具，并把等待确认的时限缩短；返回记录 Agent 进程事件的日志路径。
func cancelOwner(t *testing.T) (*Owner, string) {
	t.Helper()
	oldClose, oldAck := closeTimeout, cancelAckTimeout
	closeTimeout = 3 * time.Second
	cancelAckTimeout = 600 * time.Millisecond
	t.Cleanup(func() {
		closeTimeout, cancelAckTimeout = oldClose, oldAck
	})
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(t.TempDir(), "cancel.log")
	o := NewOwner(context.Background())
	o.executable = func(Agent) (launch, error) {
		return launch{program: exe, args: []string{"-test.run=^TestCancelFixtureProcess$", "--", "cancel"}, env: []string{"FAKE_LOG=" + log}}, nil
	}
	t.Cleanup(o.Close)
	return o, log
}

// cancelEvents 按发生顺序返回 Agent 进程日志里的事件行。
func cancelEvents(t *testing.T, log string) []string {
	t.Helper()
	raw, err := os.ReadFile(log)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var events []string
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			events = append(events, line)
		}
	}
	return events
}

func cancelCount(events []string, event string) int {
	n := 0
	for _, item := range events {
		if item == event {
			n++
		}
	}
	return n
}

func countStatus(s Snapshot, text string) int {
	n := 0
	for _, e := range s.Entries {
		if e.Kind == "status" && e.Text == text {
			n++
		}
	}
	return n
}

// waitAssistant 等到本轮回答里出现 want；本轮先离开 starting/responding 则直接失败。
func waitAssistant(t *testing.T, o *Owner, ref, want string) Snapshot {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
		snap, err := o.Get(ref)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(assistantText(snap), want) {
			return snap
		}
		if snap.Stage != StageStarting && snap.Stage != StageResponding {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	snap, _ := o.Get(ref)
	t.Fatalf("回答里没有 %q：stage=%s entries=%+v", want, snap.Stage, snap.Entries)
	return snap
}

// TestCancelInFlightIsConfirmedAndSessionContinues：回复中取消，基础 Agent 以 cancelled 确认；
// 转录保留，同一 ref 可继续下一轮并仍复用原进程与 session；重复取消不再发送。
func TestCancelInFlightIsConfirmedAndSessionContinues(t *testing.T) {
	o, log := cancelOwner(t)
	first, err := o.Send("mcode", "", "c1", "HOLD")
	if err != nil || first.Stage != StageStarting {
		t.Fatalf("send: %+v %v", first, err)
	}
	ref := first.ConversationRef
	waitAssistant(t, o, ref, "partial")

	accepted, err := o.Cancel(ref, "c1")
	if err != nil || accepted.Stage != StageResponding || accepted.LastCommandID != "c1" || accepted.Error != "" || countStatus(accepted, cancelRequestedMsg) != 1 {
		t.Fatalf("在途回复中的取消必须被接受且仍在 responding： %+v %v", accepted, err)
	}
	done := waitStage(t, o, ref, StageCancelled)
	if done.Stage != StageCancelled || done.Error != "" || done.LastCommandID != "c1" {
		t.Fatalf("获确认的中断应结算为 cancelled： %+v", done)
	}
	user, _ := retryText(done, "user")
	if !strings.Contains(user, "HOLD") || !strings.Contains(assistantText(done), "partial") {
		t.Fatalf("取消后转录必须保留： user=%q assistant=%q", user, assistantText(done))
	}
	if retryLast(done, "status") != cancelConfirmedMsg {
		t.Fatalf("状态说明： %+v", done.Entries)
	}

	again, err := o.Cancel(ref, "c1")
	if err != nil || again.Stage != StageCancelled || countStatus(again, cancelRequestedMsg) != 1 {
		t.Fatalf("重复取消应幂等： %+v %v", again, err)
	}

	second, err := o.Send("mcode", ref, "c2", "继续")
	if err != nil || second.Stage != StageStarting || second.LastCommandID != "c2" {
		t.Fatalf("取消后同一 ref 必须能开始下一轮： %+v %v", second, err)
	}
	idle := waitStage(t, o, ref, StageIdle)
	// 第二轮的回答必须是进程内计数 n=2，且自报的 session 与被取消的第一轮相同。
	if idle.Stage != StageIdle || idle.Error != "" || sessionOf(done) == "" ||
		!strings.HasPrefix(retryLast(idle, "assistant"), sessionOf(done)+" n=2 ") {
		t.Fatalf("下一轮应在原 session 上回答： %+v", idle)
	}
	if events := cancelEvents(t, log); strings.Join(events, "|") != "start|prompt HOLD|cancel|prompt 继续" {
		t.Fatalf("Agent 进程事件： %v", events)
	}
}

// TestCancelWhileStartingSkipsDispatch：启动期间取消，本轮不派发（Agent 收不到 prompt）；
// 已启动的进程与 session 留给下一轮复用。
func TestCancelWhileStartingSkipsDispatch(t *testing.T) {
	o, log := cancelOwner(t)
	gate, entered := make(chan struct{}), make(chan struct{})
	inner, once := o.executable, sync.Once{}
	o.executable = func(a Agent) (launch, error) {
		once.Do(func() { close(entered) })
		<-gate
		return inner(a)
	}
	first, err := o.Send("mcode", "", "c1", "HOLD")
	if err != nil || first.Stage != StageStarting {
		t.Fatalf("send: %+v %v", first, err)
	}
	ref := first.ConversationRef
	select { // loop 已通过启动前的信号检查，正停在启动 Agent 上
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("loop 未进入 Agent 启动")
	}
	accepted, err := o.Cancel(ref, "c1")
	if err != nil || accepted.Stage != StageStarting || accepted.LastCommandID != "c1" {
		t.Fatalf("starting 阶段的取消必须被接受且仍在 starting： %+v %v", accepted, err)
	}
	close(gate)

	done := waitStage(t, o, ref, StageCancelled)
	if done.Stage != StageCancelled || done.Error != "" || retryLast(done, "status") != cancelBeforeSendMsg || assistantText(done) != "" {
		t.Fatalf("启动后被取消的轮次不得派发： %+v", done)
	}
	if events := cancelEvents(t, log); strings.Join(events, "|") != "start" {
		t.Fatalf("被取消的轮次不得到达基础 Agent： %v", events)
	}

	second, err := o.Send("mcode", ref, "c2", "继续")
	if err != nil || second.Stage != StageStarting {
		t.Fatalf("next turn: %+v %v", second, err)
	}
	idle := waitStage(t, o, ref, StageIdle)
	if idle.Stage != StageIdle || !strings.Contains(assistantText(idle), "first=true") {
		t.Fatalf("下一轮应复用已启动的进程，且仍带首轮上下文： %+v", idle)
	}
	if events := cancelEvents(t, log); strings.Join(events, "|") != "start|prompt 继续" {
		t.Fatalf("Agent 进程事件： %v", events)
	}
}

// TestStaleCancelNeverTouchesNextTurn：只认当前在途轮次的 command_id；过期、未知或不存在的 id 一律拒绝，
// 不会给下一轮发取消，也不影响它正在进行的回复。
func TestStaleCancelNeverTouchesNextTurn(t *testing.T) {
	o, log := cancelOwner(t)
	first, err := o.Send("mcode", "", "c1", "HOLD")
	if err != nil {
		t.Fatal(err)
	}
	ref := first.ConversationRef
	waitAssistant(t, o, ref, "partial")
	if _, err := o.Cancel(ref, "c1"); err != nil {
		t.Fatalf("cancel c1: %v", err)
	}
	waitStage(t, o, ref, StageCancelled)

	if _, err := o.Send("mcode", ref, "c2", "HOLD"); err != nil {
		t.Fatalf("second turn: %v", err)
	}
	waitAssistant(t, o, ref, "n=2")
	for _, id := range []string{"c1", "c3", ""} {
		if _, err := o.Cancel(ref, id); !errors.Is(err, ErrStale) {
			t.Fatalf("取消 %q 应被拒绝为过期： %v", id, err)
		}
	}
	if _, err := o.Cancel("chat-missing", "c2"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("不存在的对话： %v", err)
	}
	if snap, _ := o.Get(ref); snap.Stage != StageResponding || snap.LastCommandID != "c2" || countStatus(snap, cancelRequestedMsg) != 1 {
		t.Fatalf("被拒绝的取消不得影响在途的第二轮： %+v", snap)
	}
	time.Sleep(100 * time.Millisecond) // 给误发的取消留出到达时间
	if events := cancelEvents(t, log); strings.Join(events, "|") != "start|prompt HOLD|cancel|prompt HOLD" {
		t.Fatalf("过期的取消不得到达基础 Agent： %v", events)
	}

	if _, err := o.Cancel(ref, "c2"); err != nil {
		t.Fatalf("cancel c2: %v", err)
	}
	if done := waitStage(t, o, ref, StageCancelled); done.Stage != StageCancelled || done.LastCommandID != "c2" {
		t.Fatalf("当前轮应被取消： %+v", done)
	}
	if n := cancelCount(cancelEvents(t, log), "cancel"); n != 2 {
		t.Fatalf("两轮各发一次取消，得到 %d", n)
	}

	if _, err := o.Send("mcode", ref, "c3", "继续"); err != nil {
		t.Fatalf("third turn: %v", err)
	}
	waitStage(t, o, ref, StageIdle)
	if _, err := o.Cancel(ref, "c3"); !errors.Is(err, ErrStale) {
		t.Fatalf("已结束的轮次不能再取消： %v", err)
	}
	if n := cancelCount(cancelEvents(t, log), "cancel"); n != 2 {
		t.Fatalf("已结束轮次的取消不得发出，得到 %d", n)
	}
}

// TestUnconfirmedCancelReportsHonestlyAndRecovers：基础 Agent 无视取消，限定时间后如实报告“停止未确认”，
// 断开该 peer 且不留下挂起调用；在途期间重复取消只发一次；同一对话的下一轮改用新进程继续。
func TestUnconfirmedCancelReportsHonestlyAndRecovers(t *testing.T) {
	o, log := cancelOwner(t)
	base := runtime.NumGoroutine()
	first, err := o.Send("mcode", "", "c1", "STUBBORN")
	if err != nil {
		t.Fatal(err)
	}
	ref := first.ConversationRef
	waitAssistant(t, o, ref, "partial")

	started := time.Now()
	if _, err := o.Cancel(ref, "c1"); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	again, err := o.Cancel(ref, "c1")
	if err != nil || again.Stage != StageResponding || countStatus(again, cancelRequestedMsg) != 1 {
		t.Fatalf("在途期间重复取消应幂等： %+v %v", again, err)
	}
	done := waitStage(t, o, ref, StageFailed)
	elapsed := time.Since(started)
	if done.Stage != StageFailed || !strings.Contains(done.Error, "停止未确认") || !strings.Contains(done.Error, "终止进程") {
		t.Fatalf("无视取消必须报告停止未确认： %+v", done)
	}
	if strings.Contains(done.Error, "本轮已取消") || strings.Contains(done.Stage, "cancel") {
		t.Fatalf("未确认的取消不得报告为已取消： stage=%s error=%q", done.Stage, done.Error)
	}
	if elapsed < cancelAckTimeout || elapsed > 3*time.Second {
		t.Fatalf("应在等待上限后立即返回，用时 %v", elapsed)
	}
	user, _ := retryText(done, "user")
	if !strings.Contains(user, "STUBBORN") || !strings.Contains(assistantText(done), "partial") {
		t.Fatalf("转录必须保留： user=%q assistant=%q", user, assistantText(done))
	}

	second, err := o.Send("mcode", ref, "c2", "继续")
	if err != nil || second.Stage != StageStarting {
		t.Fatalf("next turn: %+v %v", second, err)
	}
	idle := waitStage(t, o, ref, StageIdle)
	if newSid := sessionOf(Snapshot{Entries: []Entry{{Kind: "assistant", Text: retryLast(idle, "assistant")}}}); idle.Stage != StageIdle || idle.Error != "" ||
		sessionOf(done) == "" || newSid == "" || newSid == sessionOf(done) {
		t.Fatalf("下一轮应改用新进程并正常回答： %+v", idle)
	}
	events := cancelEvents(t, log)
	if cancelCount(events, "start") != 2 || cancelCount(events, "cancel-ignored") != 1 {
		t.Fatalf("Agent 进程事件： %v", events)
	}

	o.Close()
	for deadline := time.Now().Add(5 * time.Second); runtime.NumGoroutine() > base+2 && time.Now().Before(deadline); {
		time.Sleep(20 * time.Millisecond)
	}
	if n := runtime.NumGoroutine(); n > base+2 {
		t.Fatalf("断开的 peer 不得留下 goroutine： base=%d now=%d", base, n)
	}
}

// TestCancelAfterAgentFinishedKeepsAnswer：取消到达时基础 Agent 已完整结束，回答原样保留并回到 idle，
// 不谎称已中断。
func TestCancelAfterAgentFinishedKeepsAnswer(t *testing.T) {
	o, _ := cancelOwner(t)
	cancelAckTimeout = 3 * time.Second
	first, err := o.Send("mcode", "", "c1", "LATE")
	if err != nil {
		t.Fatal(err)
	}
	ref := first.ConversationRef
	waitAssistant(t, o, ref, "partial")
	if _, err := o.Cancel(ref, "c1"); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	done := waitStage(t, o, ref, StageIdle)
	if done.Stage != StageIdle || done.Error != "" || !strings.Contains(assistantText(done), "partial") ||
		!strings.HasSuffix(assistantText(done), " ok") || retryLast(done, "status") != cancelTooLateMsg {
		t.Fatalf("取消晚于本轮结束时回答必须保留： %+v", done)
	}
}
