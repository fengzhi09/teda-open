package conversation

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/caelis-labs/acp-go-sdk"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

type syntheticFrame struct {
	JSONRPC string          `json:"jsonrpc,omitempty"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type syntheticACPServer struct {
	conn net.Conn
	mu   sync.Mutex
	done chan struct{}
}

func (s *syntheticACPServer) send(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err = s.conn.Write(b)
	return err
}

func (s *syntheticACPServer) sendChunk(sid, text string) error {
	return s.send(map[string]any{
		"jsonrpc": "2.0",
		"method":  "session/update",
		"params": map[string]any{
			"sessionId": sid,
			"update": map[string]any{
				"sessionUpdate": "agent_message_chunk",
				"content":       map[string]any{"type": "text", "text": text},
			},
		},
	})
}

func (s *syntheticACPServer) sendPromptResult(id json.RawMessage, stopReason string) error {
	return s.send(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"result":  map[string]any{"stopReason": stopReason},
	})
}

func (s *syntheticACPServer) sendError(id json.RawMessage, code int, msg string) error {
	return s.send(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"error":   map[string]any{"code": code, "message": msg},
	})
}

func (s *syntheticACPServer) close() {
	_ = s.conn.Close()
}

func newSyntheticACPPeer(t *testing.T, c *Conversation, sid string, onFrame func(srv *syntheticACPServer, f syntheticFrame)) (*acpPeer, *syntheticACPServer) {
	t.Helper()
	clientSide, serverSide := net.Pipe()
	p := &acpPeer{c: c, sid: sid, fresh: false}
	conn, err := newPeerConnection(&peerClient{c: c, p: p}, clientSide, clientSide)
	if err != nil {
		_ = clientSide.Close()
		_ = serverSide.Close()
		t.Fatal(err)
	}
	p.conn = conn
	p.stdin = clientSide
	srv := &syntheticACPServer{conn: serverSide, done: make(chan struct{})}
	go func() {
		defer close(srv.done)
		sc := bufio.NewScanner(serverSide)
		sc.Buffer(make([]byte, 1<<20), 1<<20)
		for sc.Scan() {
			var f syntheticFrame
			if json.Unmarshal(sc.Bytes(), &f) != nil {
				continue
			}
			onFrame(srv, f)
		}
	}()
	t.Cleanup(func() {
		p.close()
		srv.close()
		<-srv.done
	})
	return p, srv
}

func withShortTimeouts(t *testing.T, turn, ack, join, cls time.Duration) {
	t.Helper()
	oldTurn, oldAck, oldJoin, oldClose := turnTimeout, cancelAckTimeout, joinTimeout, closeTimeout
	turnTimeout, cancelAckTimeout, joinTimeout, closeTimeout = turn, ack, join, cls
	t.Cleanup(func() {
		turnTimeout, cancelAckTimeout, joinTimeout, closeTimeout = oldTurn, oldAck, oldJoin, oldClose
	})
}

func waitGoroutinesSettled(t *testing.T, base int) {
	t.Helper()
	for deadline := time.Now().Add(3 * time.Second); runtime.NumGoroutine() > base+3 && time.Now().Before(deadline); {
		time.Sleep(15 * time.Millisecond)
	}
	if n := runtime.NumGoroutine(); n > base+3 {
		t.Fatalf("存在 goroutine 泄漏：base=%d now=%d", base, n)
	}
}

func TestPromptLifecycleDeadlineConfirmedStopsAndReusesPeer(t *testing.T) {
	c := newConversation(context.Background(), "chat-syn-1", "mcode", false)
	c.stage = StageResponding
	t.Cleanup(c.close)

	var (
		mu          sync.Mutex
		events      []string
		pendingID   json.RawMessage
		cancelCount int
		promptNum   int
	)
	p, _ := newSyntheticACPPeer(t, c, "syn-sid-1", func(srv *syntheticACPServer, f syntheticFrame) {
		mu.Lock()
		defer mu.Unlock()
		switch f.Method {
		case acp.AgentMethodSessionPrompt:
			promptNum++
			events = append(events, fmt.Sprintf("prompt-%d", promptNum))
			if promptNum == 1 {
				pendingID = append(json.RawMessage(nil), f.ID...)
				return
			}
			_ = srv.sendChunk("syn-sid-1", "reused-ok")
			_ = srv.sendPromptResult(f.ID, string(acp.StopReasonEndTurn))
		case acp.AgentMethodSessionCancel:
			cancelCount++
			events = append(events, "cancel")
			if pendingID != nil {
				id := pendingID
				pendingID = nil
				go func() {
					time.Sleep(15 * time.Millisecond)
					_ = srv.sendPromptResult(id, string(acp.StopReasonCancelled))
				}()
			}
		}
	})

	waitCtx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	out := p.promptWithOptions("first", promptOptions{
		waitCtx:     waitCtx,
		ackTimeout:  500 * time.Millisecond,
		joinTimeout: 300 * time.Millisecond,
	})
	if !out.timedOut || !out.cancelSent || !out.stopped() || out.aborted || out.dead {
		t.Fatalf("deadline 后对端明确确认停止应区分已停且保留 peer：%+v", out)
	}

	// 明确已停后同一 peer 仍可继续正常多轮复用。
	out2 := p.promptWithOptions("second", promptOptions{
		waitCtx:     context.Background(),
		ackTimeout:  500 * time.Millisecond,
		joinTimeout: 300 * time.Millisecond,
	})
	if !out2.completed() || out2.dead || out2.aborted {
		t.Fatalf("已确认停止的 peer 应可继续复用：%+v", out2)
	}
	c.mu.Lock()
	got := c.turnAssistant.String()
	c.mu.Unlock()
	if got != "reused-ok" {
		t.Fatalf("复用后应收到完整应答，got=%q", got)
	}

	mu.Lock()
	defer mu.Unlock()
	if cancelCount != 1 || strings.Join(events, "|") != "prompt-1|cancel|prompt-2" {
		t.Fatalf("首次取消应只发一次且按序：cancelCount=%d events=%v", cancelCount, events)
	}
}

func TestPromptLifecycleDeadlineIgnoredAbortsReapsAndDoesNotPretendStopped(t *testing.T) {
	base := runtime.NumGoroutine()
	c := newConversation(context.Background(), "chat-syn-2", "mcode", false)
	c.stage = StageResponding
	t.Cleanup(c.close)

	var cancelCount atomic.Int32
	p, _ := newSyntheticACPPeer(t, c, "syn-sid-2", func(_ *syntheticACPServer, f syntheticFrame) {
		if f.Method == acp.AgentMethodSessionCancel {
			cancelCount.Add(1)
			// 故意无视取消，不回任何 PromptResponse
		}
	})

	waitCtx, cancel := context.WithTimeout(context.Background(), 35*time.Millisecond)
	defer cancel()
	out := p.promptWithOptions("hang", promptOptions{
		waitCtx:     waitCtx,
		ackTimeout:  70 * time.Millisecond,
		joinTimeout: 200 * time.Millisecond,
	})
	if !out.timedOut || !out.cancelSent || out.stopped() || out.completed() || !out.aborted || !out.dead {
		t.Fatalf("忽略取消时不得冒充远端已停，且必须标记 aborted+dead：%+v", out)
	}
	if n := cancelCount.Load(); n != 1 {
		t.Fatalf("取消通知只应发送一次，got=%d", n)
	}
	select {
	case <-p.conn.Done():
	default:
		t.Fatal("未确认停止返回前必须已关闭原 peer 连接")
	}
	waitGoroutinesSettled(t, base)
}

func TestPromptLifecycleFirstCancelSentOnceUnderConcurrentTriggers(t *testing.T) {
	c := newConversation(context.Background(), "chat-syn-3", "mcode", false)
	c.stage = StageResponding
	t.Cleanup(c.close)

	var (
		mu          sync.Mutex
		cancelCount int
		promptSeen  = make(chan struct{})
	)
	p, _ := newSyntheticACPPeer(t, c, "syn-sid-3", func(srv *syntheticACPServer, f syntheticFrame) {
		mu.Lock()
		defer mu.Unlock()
		switch f.Method {
		case acp.AgentMethodSessionPrompt:
			close(promptSeen)
			id := append(json.RawMessage(nil), f.ID...)
			go func() {
				time.Sleep(60 * time.Millisecond)
				_ = srv.sendPromptResult(id, string(acp.StopReasonCancelled))
			}()
		case acp.AgentMethodSessionCancel:
			cancelCount++
		}
	})

	sig := newCancelSignal()
	waitCtx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	go func() {
		<-promptSeen
		sig.fire()
		sig.fire()
	}()

	out := p.promptWithOptions("both", promptOptions{
		waitCtx:     waitCtx,
		cancel:      sig,
		ackTimeout:  500 * time.Millisecond,
		joinTimeout: 200 * time.Millisecond,
	})
	if !out.cancelSent || !out.stopped() || out.dead {
		t.Fatalf("并发触发取消与超时时应仍能收到确认：%+v", out)
	}
	mu.Lock()
	gotCancels := cancelCount
	mu.Unlock()
	if gotCancels != 1 {
		t.Fatalf("重复/并发取消只应发一次 session/cancel，got=%d", gotCancels)
	}
}

func TestPromptLifecycleLateDataAndPeerSessionIsolation(t *testing.T) {
	c := newConversation(context.Background(), "chat-syn-iso", "mcode", false)
	c.stage = StageResponding
	t.Cleanup(c.close)

	// 即使两个 peer 报出完全相同的 sessionId，旧 peer 也绝不能污染新 peer 的在途请求。
	const sharedSID = "fixed-session-id"
	p1, srv1 := newSyntheticACPPeer(t, c, sharedSID, func(srv *syntheticACPServer, f syntheticFrame) {
		if f.Method == acp.AgentMethodSessionPrompt {
			_ = srv.sendChunk("wrong-session", "WRONG_SESSION_DATA")
			_ = srv.sendChunk(sharedSID, "p1-ok")
			_ = srv.sendPromptResult(f.ID, string(acp.StopReasonEndTurn))
		}
	})

	out1 := p1.promptWithOptions("one", promptOptions{waitCtx: context.Background(), ackTimeout: 200 * time.Millisecond})
	if !out1.completed() {
		t.Fatalf("p1 prompt: %+v", out1)
	}
	// 请求结束后（但 stage 仍在 responding，模拟 workTurn 步骤间隙）发送迟到 chunk，必须被丢弃。
	_ = srv1.sendChunk(sharedSID, "LATE_BETWEEN_STEPS")
	time.Sleep(25 * time.Millisecond)

	c.mu.Lock()
	got1 := c.turnAssistant.String()
	c.turnAssistant.Reset()
	c.mu.Unlock()
	if got1 != "p1-ok" {
		t.Fatalf("错误 session 或请求结束后的迟到数据不得进入输出：got=%q", got1)
	}

	// 启动新 peer p2，在 p2 请求进行中，让旧 peer p1 用相同 sessionId 发迟到数据。
	p2Started := make(chan struct{})
	releaseP2 := make(chan struct{})
	p2, _ := newSyntheticACPPeer(t, c, sharedSID, func(srv *syntheticACPServer, f syntheticFrame) {
		if f.Method == acp.AgentMethodSessionPrompt {
			_ = srv.sendChunk(sharedSID, "p2-start-")
			close(p2Started)
			<-releaseP2
			_ = srv.sendChunk(sharedSID, "p2-end")
			_ = srv.sendPromptResult(f.ID, string(acp.StopReasonEndTurn))
		}
	})

	done2 := make(chan promptOutcome, 1)
	go func() {
		done2 <- p2.promptWithOptions("two", promptOptions{waitCtx: context.Background(), ackTimeout: 200 * time.Millisecond})
	}()
	<-p2Started
	_ = srv1.sendChunk(sharedSID, "OLD_PEER_POLLUTION")
	time.Sleep(25 * time.Millisecond)
	close(releaseP2)

	out2 := <-done2
	if !out2.completed() {
		t.Fatalf("p2 prompt: %+v", out2)
	}
	c.mu.Lock()
	got2 := c.turnAssistant.String()
	c.mu.Unlock()
	if got2 != "p2-start-p2-end" {
		t.Fatalf("旧 peer 的迟到通知不得污染新 peer：got=%q", got2)
	}
}

func TestPromptLifecycleRPCErrorAfterCancelMarksPeerDead(t *testing.T) {
	c := newConversation(context.Background(), "chat-syn-err", "mcode", false)
	c.stage = StageResponding
	t.Cleanup(c.close)

	var (
		mu        sync.Mutex
		pendingID json.RawMessage
	)
	p, _ := newSyntheticACPPeer(t, c, "syn-sid-err", func(srv *syntheticACPServer, f syntheticFrame) {
		mu.Lock()
		defer mu.Unlock()
		switch f.Method {
		case acp.AgentMethodSessionPrompt:
			pendingID = append(json.RawMessage(nil), f.ID...)
		case acp.AgentMethodSessionCancel:
			if pendingID != nil {
				_ = srv.sendError(pendingID, -32000, "cancel failed")
				pendingID = nil
			}
		}
	})

	sig := newCancelSignal()
	go func() {
		time.Sleep(20 * time.Millisecond)
		sig.fire()
	}()
	out := p.promptWithOptions("err-on-cancel", promptOptions{
		waitCtx:     context.Background(),
		cancel:      sig,
		ackTimeout:  300 * time.Millisecond,
		joinTimeout: 200 * time.Millisecond,
	})
	if !out.cancelSent || out.stopped() || out.err == nil || !out.dead {
		t.Fatalf("取消后返回错误属于停止未确认，必须回收且不得复用 peer：%+v", out)
	}
	select {
	case <-p.conn.Done():
	default:
		t.Fatal("停止未确认时必须立即关闭原 peer")
	}
}

// lifecycleFixtureStep 描述受控离线 ACP 子进程夹具的单步行为。
type lifecycleFixtureStep struct {
	Mode          string `json:"mode"` // ok | hold_confirm | hold_ignore | hold_error | slow_end_turn | overflow_confirm
	Text          string `json:"text,omitempty"`
	Partial       string `json:"partial,omitempty"`
	DelayMS       int    `json:"delay_ms,omitempty"`
	LateAfterText string `json:"late_after_text,omitempty"`
	// LateDelayMS 让默认模式在应答之后延迟再发 LateAfterText；配合 BlockReaderMS 模拟“对端先应答、稍后才发旧通知，
	// 且期间不读取下一条 prompt”，使迟到通知落入下一次请求的窗口。
	LateDelayMS int `json:"late_delay_ms,omitempty"`
	// BlockReaderMS 在应答之后阻塞读取下一条 prompt 的时间。
	BlockReaderMS int      `json:"block_reader_ms,omitempty"`
	FixedSession  string   `json:"fixed_session,omitempty"`
	ExtraChunks   []string `json:"extra_chunks,omitempty"`
}

type lifecycleFixtureSpec struct {
	FixedSession string                 `json:"fixed_session,omitempty"`
	Steps        []lifecycleFixtureStep `json:"steps"`
}

func newLifecycleTestOwner(t *testing.T, specs ...lifecycleFixtureSpec) (*Owner, string) {
	t.Helper()
	dir := t.TempDir()
	specPaths := make([]string, len(specs))
	for i, sp := range specs {
		b, err := json.Marshal(sp)
		if err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(dir, fmt.Sprintf("spec-%d.json", i))
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
		specPaths[i] = p
	}
	logPath := filepath.Join(dir, "lifecycle.log")
	var starts atomic.Int32
	o := NewOwner(context.Background())
	o.executable = func(Agent) (launch, error) {
		n := int(starts.Add(1))
		if n > len(specPaths) {
			n = len(specPaths)
		}
		return launch{
			program: os.Args[0],
			args:    []string{"-test.run=^TestLifecycleFixtureProcess$", "--", "--lifecycle-fixture", specPaths[n-1]},
			env:     []string{"LIFECYCLE_LOG=" + logPath},
		}, nil
	}
	t.Cleanup(o.Close)
	return o, logPath
}

func readLifecycleLog(t *testing.T, logPath string) []string {
	t.Helper()
	b, err := os.ReadFile(logPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			out = append(out, line)
		}
	}
	return out
}

func lifecycleStartPIDs(lines []string) []int {
	var pids []int
	for _, line := range lines {
		var pid int
		var kind string
		if _, err := fmt.Sscanf(line, "%d %s", &pid, &kind); err == nil && kind == "start" {
			pids = append(pids, pid)
		}
	}
	return pids
}

// lifecyclePromptCount 统计对端实际收到的 session/prompt 次数（日志形如 "prompt n=3 ctx=false"）。
func lifecyclePromptCount(lines []string) int {
	n := 0
	for _, line := range lines {
		if strings.Contains(line, " prompt n=") {
			n++
		}
	}
	return n
}

func assertProcessExited(t *testing.T, pid int) {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); {
		proc, err := os.FindProcess(pid)
		if err != nil {
			return
		}
		if err := proc.Signal(syscall.Signal(0)); err != nil {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("旧 peer 进程 pid=%d 未在限定时间内退出并回收", pid)
}

func startBystanderProcess(t *testing.T) *exec.Cmd {
	t.Helper()
	// 启动一个与对话完全无关的子进程，核实对端回收绝不会误伤无关进程。
	cmd := exec.Command("sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Skipf("无法启动无关对比进程: %v", err)
	}
	t.Cleanup(func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		_ = cmd.Wait()
	})
	return cmd
}

func TestAdviserTurnDeadlineIgnoredReapsPeerAndReopensIsolated(t *testing.T) {
	base := runtime.NumGoroutine()
	withShortTimeouts(t, 120*time.Millisecond, 140*time.Millisecond, 500*time.Millisecond, 2*time.Second)
	sleeper := startBystanderProcess(t)

	const reusedSID = "same-session-across-restarts"
	validOffer := `{"title":"隔离验证","objective":"确认忽略取消后重开会话干净隔离"}`
	spec1 := lifecycleFixtureSpec{
		FixedSession: reusedSID,
		Steps: []lifecycleFixtureStep{
			{Mode: "ok", Text: "中文方案。\n" + goalOfferMarker + "\n```json\n" + validOffer + "\n```\n"},
			{Mode: "hold_ignore", Partial: "stuck-partial", ExtraChunks: []string{"IGNORED_LATE"}},
		},
	}
	spec2 := lifecycleFixtureSpec{
		FixedSession: reusedSID,
		Steps: []lifecycleFixtureStep{
			{Mode: "ok", Text: "fresh-peer-turn-1", LateAfterText: "LATE_BETWEEN_TURNS"},
			{Mode: "ok", Text: "fresh-peer-turn-2"},
		},
	}
	o, logPath := newLifecycleTestOwner(t, spec1, spec2)
	o.EnableGoalAdviser("f019-ignore")

	s1, _ := o.Send("mcode", "", "c1", "请整理方案")
	ref := s1.ConversationRef
	d1 := waitStage(t, o, ref, StageIdle)
	if d1.GoalOffer == nil {
		t.Fatalf("第 1 轮应产出正式 GoalOffer：%+v", d1)
	}
	if _, err := o.Send("mcode", ref, "c2", "再补充细节"); err != nil {
		t.Fatal(err)
	}
	failed := waitStage(t, o, ref, StageFailed)
	if failed.Stage != StageFailed || !strings.Contains(failed.Error, "超过时间上限") || !strings.Contains(failed.Error, "停止未确认") || !strings.Contains(failed.Error, "终止进程") {
		t.Fatalf("忽略取消必须如实报超时+停止未确认+终止进程：stage=%s err=%q", failed.Stage, failed.Error)
	}
	if strings.Contains(failed.Error, "先核对下游任务") {
		t.Fatalf("纯提案超时不得误报下游任务：%q", failed.Error)
	}
	lines := readLifecycleLog(t, logPath)
	pids := lifecycleStartPIDs(lines)
	if len(pids) != 1 {
		t.Fatalf("首次失败前应只有一个 peer PID：%v", pids)
	}
	assertProcessExited(t, pids[0])
	if err := sleeper.Process.Signal(syscall.Signal(0)); err != nil {
		t.Fatalf("回收旧 peer 绝不能误伤无关进程: %v", err)
	}

	turnTimeout = 5 * time.Second
	if _, err := o.Send("mcode", ref, "c3", "新会话第一轮"); err != nil {
		t.Fatal(err)
	}
	r3 := waitStage(t, o, ref, StageIdle)
	if r3.Stage != StageIdle || retryLast(r3, "assistant") != "fresh-peer-turn-1" {
		t.Fatalf("新 peer 第一轮应干净完成：%+v", r3)
	}
	time.Sleep(25 * time.Millisecond)
	if _, err := o.Send("mcode", ref, "c4", "新会话第二轮"); err != nil {
		t.Fatal(err)
	}
	r4 := waitStage(t, o, ref, StageIdle)
	if r4.Stage != StageIdle || retryLast(r4, "assistant") != "fresh-peer-turn-2" {
		t.Fatalf("新 peer 第二轮应复用并干净完成：%+v", r4)
	}
	full := allTranscriptText(r4)
	afterReopen := full[strings.Index(full, "user:新会话第一轮"):]
	if strings.Contains(afterReopen, "IGNORED_LATE") || strings.Contains(full, "LATE_BETWEEN_TURNS") {
		t.Fatalf("旧 peer 或轮间迟到数据不得污染后续转录：%s", afterReopen)
	}
	lines = readLifecycleLog(t, logPath)
	if allPIDs := lifecycleStartPIDs(lines); len(allPIDs) != 2 || allPIDs[0] == allPIDs[1] {
		t.Fatalf("回收旧 peer 后应拉起新 peer 且后续复用：pids=%v lines=%v", allPIDs, lines)
	}
	o.Close()
	waitGoroutinesSettled(t, base)
}

// TestPromptLifecycleResponseClosesWindowBeforeLaterChunk 核实窗口由应答本身关闭：
// 应答之后到达的同 session 通知即使在窗口仍安装、stage 仍为 responding 时也一律丢弃，不依赖任何等待。
func TestPromptLifecycleResponseClosesWindowBeforeLaterChunk(t *testing.T) {
	c := newConversation(context.Background(), "chat-syn-close", "mcode", false)
	c.stage = StageResponding
	t.Cleanup(c.close)

	p, _ := newSyntheticACPPeer(t, c, "close-sid", func(srv *syntheticACPServer, f syntheticFrame) {
		if f.Method != acp.AgentMethodSessionPrompt {
			return
		}
		_ = srv.sendChunk("close-sid", "answer")
		_ = srv.sendPromptResult(f.ID, string(acp.StopReasonEndTurn))
		_ = srv.sendChunk("close-sid", "AFTER_RESPONSE")
		_ = srv.sendChunk("close-sid", "AFTER_RESPONSE_2")
	})
	out := p.promptWithOptions("one", promptOptions{waitCtx: context.Background(), ackTimeout: time.Second})
	if !out.completed() {
		t.Fatalf("prompt: %+v", out)
	}
	c.mu.Lock()
	got := c.turnAssistant.String()
	c.active = nil
	c.mu.Unlock()
	if got != "answer" {
		t.Fatalf("应答之后到达的通知必须丢弃：got=%q", got)
	}
}

// TestAdviserTurnPollutedGoalOfferTailRejectsWithoutAutoResend 保留 F019 正式入口防回归：
// 同一会话上未知来源的迟到数据落入下一轮窗口并污染提议尾段时，确定性校验严格拒绝该提议、绝不泄漏 JSON、
// 绝不自动重发（prompt 计数精确为 2），且连接完好时后续轮次仍可正常复用。
func TestAdviserTurnPollutedGoalOfferTailRejectsWithoutAutoResend(t *testing.T) {
	withShortTimeouts(t, 5*time.Second, 300*time.Millisecond, 500*time.Millisecond, 2*time.Second)
	validOffer := `{"title":"污染测试","objective":"被迟到片段污染后必须拒绝"}`
	spec := lifecycleFixtureSpec{
		Steps: []lifecycleFixtureStep{
			{Mode: "ok", Text: "第一轮回答。", LateAfterText: "INVALID_LATE_CHUNK", LateDelayMS: 60, BlockReaderMS: 200},
			{Mode: "ok", Text: "第二轮方案正文。\n" + goalOfferMarker + "\n```json\n" + validOffer + "\n```\nINVALID_POLLUTE"},
			{Mode: "ok", Text: "reused-after-rejected-offer"},
		},
	}
	o, logPath := newLifecycleTestOwner(t, spec)
	o.EnableGoalAdviser("late-inside-adviser")
	s1, _ := o.Send("mcode", "", "c1", "第一轮")
	ref := s1.ConversationRef
	_ = waitStage(t, o, ref, StageIdle)
	if _, err := o.Send("mcode", ref, "c2", "第二轮给方案"); err != nil {
		t.Fatal(err)
	}
	d2 := waitStage(t, o, ref, StageIdle)
	if d2.GoalOffer != nil {
		t.Fatalf("被污染的提议尾段必须被确定性校验拒绝：%+v", d2.GoalOffer)
	}
	full := allTranscriptText(d2)
	if strings.Contains(full, goalOfferMarker) || strings.Contains(full, "INVALID_POLLUTE") {
		t.Fatalf("被拒绝的提议尾段不得泄漏到转录：%s", full)
	}
	lines := readLifecycleLog(t, logPath)
	if n := lifecyclePromptCount(lines); n != 2 {
		t.Fatalf("尾段被拒后不得自动重发：prompt 计数=%d lines=%v", n, lines)
	}

	if _, err := o.Send("mcode", ref, "c3", "继续普通对话"); err != nil {
		t.Fatal(err)
	}
	d3 := waitStage(t, o, ref, StageIdle)
	if d3.Stage != StageIdle || retryLast(d3, "assistant") != "reused-after-rejected-offer" {
		t.Fatalf("后续轮次应正常复用同一 peer：%+v", d3)
	}
	if pids := lifecycleStartPIDs(readLifecycleLog(t, logPath)); len(pids) != 1 {
		t.Fatalf("连接完好时应复用原 peer：pids=%v", pids)
	}
}

func TestLifecycleFixtureProcess(t *testing.T) {
	specPath, helper := "", false
	for i, a := range os.Args {
		if a == "--lifecycle-fixture" && i+1 < len(os.Args) {
			specPath, helper = os.Args[i+1], true
		}
	}
	if !helper {
		return
	}
	raw, err := os.ReadFile(specPath)
	if err != nil {
		os.Exit(2)
	}
	var spec lifecycleFixtureSpec
	if err := json.Unmarshal(raw, &spec); err != nil {
		os.Exit(3)
	}
	logPath := os.Getenv("LIFECYCLE_LOG")
	pid := os.Getpid()
	logEvent := func(ev string) {
		if logPath == "" {
			return
		}
		if f, err := os.OpenFile(logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
			_, _ = fmt.Fprintf(f, "%d %s\n", pid, ev)
			_ = f.Close()
		}
	}
	session := spec.FixedSession
	if session == "" {
		session = fmt.Sprintf("lc-sess-%d", pid)
	}

	var outMu sync.Mutex
	reply := func(v any) {
		outMu.Lock()
		defer outMu.Unlock()
		_ = json.NewEncoder(os.Stdout).Encode(v)
	}
	chunk := func(text string) {
		reply(map[string]any{
			"jsonrpc": "2.0",
			"method":  "session/update",
			"params": map[string]any{
				"sessionId": session,
				"update": map[string]any{
					"sessionUpdate": "agent_message_chunk",
					"content":       map[string]any{"type": "text", "text": text},
				},
			},
		})
	}

	var (
		mu       sync.Mutex
		cancelCh chan struct{}
		prompts  int
	)
	logEvent("start " + session)

	in := bufio.NewScanner(os.Stdin)
	in.Buffer(make([]byte, 1<<20), 1<<20)
	for in.Scan() {
		var m map[string]any
		if json.Unmarshal(in.Bytes(), &m) != nil {
			continue
		}
		method, _ := m["method"].(string)
		id := m["id"]
		switch method {
		case "initialize":
			reply(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"protocolVersion": 1, "agentCapabilities": map[string]any{}}})
		case "session/new":
			reply(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"sessionId": session}})
		case "session/cancel":
			mu.Lock()
			ch := cancelCh
			mu.Unlock()
			logEvent("cancel")
			if ch != nil {
				select {
				case ch <- struct{}{}:
				default:
				}
			}
		case "session/prompt":
			mu.Lock()
			prompts++
			pNum := prompts
			ch := make(chan struct{}, 4)
			cancelCh = ch
			mu.Unlock()
			pText := retryPromptText(m)
			hasCtx := strings.HasPrefix(pText, systemContext) || strings.Contains(pText, "默认对话入口直接服务用户")
			logEvent(fmt.Sprintf("prompt n=%d ctx=%t", pNum, hasCtx))

			var step lifecycleFixtureStep
			if pNum-1 < len(spec.Steps) {
				step = spec.Steps[pNum-1]
			} else {
				step = lifecycleFixtureStep{Mode: "ok", Text: fmt.Sprintf("pid=%d sid=%s n=%d", pid, session, pNum)}
			}
			go func(reqID any, step lifecycleFixtureStep, ch chan struct{}, pNum int) {
				if step.Partial != "" {
					chunk(step.Partial)
				}
				switch step.Mode {
				case "hold_confirm":
					<-ch
					logEvent("cancel-confirmed")
					reply(map[string]any{"jsonrpc": "2.0", "id": reqID, "result": map[string]any{"stopReason": "cancelled"}})
					if step.LateAfterText != "" {
						chunk(step.LateAfterText)
					}
				case "hold_ignore":
					<-ch
					logEvent("cancel-ignored")
					for _, extra := range step.ExtraChunks {
						chunk(extra)
						time.Sleep(10 * time.Millisecond)
					}
					select {}
				case "hold_error":
					<-ch
					logEvent("cancel-error")
					reply(map[string]any{"jsonrpc": "2.0", "id": reqID, "error": map[string]any{"code": -32000, "message": "cancel rejected"}})
				case "slow_end_turn":
					time.Sleep(time.Duration(step.DelayMS) * time.Millisecond)
					if step.Text != "" {
						chunk(step.Text)
					}
					reply(map[string]any{"jsonrpc": "2.0", "id": reqID, "result": map[string]any{"stopReason": "end_turn"}})
					if step.LateAfterText != "" {
						chunk(step.LateAfterText)
					}
				case "overflow_confirm":
					for i := 0; i < 800; i++ {
						select {
						case <-ch:
							logEvent("overflow-cancel-confirmed")
							reply(map[string]any{"jsonrpc": "2.0", "id": reqID, "result": map[string]any{"stopReason": "cancelled"}})
							return
						default:
						}
						chunk(strings.Repeat("x", 120))
						time.Sleep(time.Millisecond)
					}
					reply(map[string]any{"jsonrpc": "2.0", "id": reqID, "result": map[string]any{"stopReason": "end_turn"}})
				default:
					if step.DelayMS > 0 {
						time.Sleep(time.Duration(step.DelayMS) * time.Millisecond)
					}
					text := step.Text
					if text == "" {
						text = fmt.Sprintf("pid=%d sid=%s n=%d ctx=%t", pid, session, pNum, hasCtx)
					}
					chunk(text)
					reply(map[string]any{"jsonrpc": "2.0", "id": reqID, "result": map[string]any{"stopReason": "end_turn"}})
					if step.LateAfterText != "" {
						if step.LateDelayMS > 0 {
							time.Sleep(time.Duration(step.LateDelayMS) * time.Millisecond)
						}
						chunk(step.LateAfterText)
					}
				}
			}(id, step, ch, pNum)
			if step.BlockReaderMS > 0 {
				// 与合成对端一致：应答后先不读取下一条 prompt，让迟到的旧通知落入下一次请求的窗口。
				time.Sleep(time.Duration(step.BlockReaderMS) * time.Millisecond)
			}
		}
	}
	os.Exit(0)
}
