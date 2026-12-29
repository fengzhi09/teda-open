package conversation

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeACP 让测试二进制充当 ACP Agent，经真实 stdin/stdout JSON 回应真实 SDK。不调用任何模型。
// mode: echo | slow | noanswer | flood | plan | planfail | drop | codexok | codexwrite | codexnoopt | codexnoval

// lockedWriter 串行化整行写入，通知突发时不会交错。
type lockedWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (w lockedWriter) Write(b []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.w.Write(b)
}

func newOwner(t *testing.T, mode string) *Owner {
	t.Helper()
	oldClose := closeTimeout
	closeTimeout = 5 * time.Second
	t.Cleanup(func() { closeTimeout = oldClose })
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEDA_SECRET_TOKEN", "must-not-leak")
	o := NewOwner(context.Background())
	o.executable = func(Agent) (launch, error) {
		return launch{program: exe, args: []string{"-test.run=^TestFakeACPProcess$", "--", mode}}, nil
	}
	t.Cleanup(o.Close)
	return o
}

func waitStage(t *testing.T, o *Owner, ref, stage string) Snapshot {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		snap, err := o.Get(ref)
		if err == nil && (snap.Stage == stage || snap.Stage == StageFailed || snap.Stage == StageClosed) {
			return snap
		}
		time.Sleep(10 * time.Millisecond)
	}
	snap, _ := o.Get(ref)
	t.Fatalf("stage=%s want %s: %+v", snap.Stage, stage, snap.Entries)
	return snap
}

func assistantText(s Snapshot) string {
	var b bytes.Buffer
	for _, e := range s.Entries {
		if e.Kind == "assistant" {
			b.WriteString(e.Text)
		}
	}
	return b.String()
}

// sessionOf 取回复里 Agent 自报的 session 标识；取不到返回空串。
func sessionOf(s Snapshot) string {
	text := assistantText(s)
	i := strings.Index(text, "sid=")
	if i < 0 {
		return ""
	}
	return strings.Fields(text[i:])[0]
}

func TestVisibleFailures(t *testing.T) {
	for _, tc := range []struct{ mode, want string }{
		{"noanswer", "没有给出任何文字回答"},
		{"flood", "单轮流量上限"},
		{"planfail", "切换失败"},
		{"drop", "连接"},
	} {
		o := newOwner(t, tc.mode)
		s, _ := o.Send("mcode", "", "f", "介绍一下你自己")
		got := waitStage(t, o, s.ConversationRef, StageFailed)
		if got.Stage != StageFailed || !strings.Contains(got.Error, tc.want) {
			t.Fatalf("%s: stage=%s error=%q", tc.mode, got.Stage, got.Error)
		}
		if strings.Contains(got.Error, "must-not-leak") {
			t.Fatal("secret leaked into error")
		}
	}
}

func TestPlanModeAdvertised(t *testing.T) {
	o := newOwner(t, "plan")
	s, _ := o.Send("mcode", "", "p", "你好")
	got := waitStage(t, o, s.ConversationRef, StageIdle)
	detail := findDetail(got, EntryDetailBoundary)
	if got.Stage != StageIdle || detail == nil || !strings.Contains(detail.Body, "已请求 plan 模式") {
		t.Fatalf("plan 边界详情缺失: %+v", got.Entries)
	}
}

func TestFilteredEnvAndPrivateDir(t *testing.T) {
	if env := filteredEnv(); strings.Contains(strings.Join(env, "\n"), "TEDA_") {
		t.Fatal("TEDA_* leaked to agent env")
	}
	dir, err := os.MkdirTemp("", "teda-chat-*")
	if err != nil || os.RemoveAll(dir) != nil {
		t.Fatal(err)
	}
}

// codexOwner 用离线夹具充当 codex-acp：附加环境与解析结果同形，FAKE_LOG 记录到达的 prompt。
func codexOwner(t *testing.T, mode string) (*Owner, string) {
	t.Helper()
	o := newOwner(t, mode)
	log := filepath.Join(t.TempDir(), "prompts.log")
	o.executable = func(Agent) (launch, error) {
		exe, err := os.Executable()
		if err != nil {
			return launch{}, err
		}
		return launch{program: exe, args: []string{"-test.run=^TestFakeACPProcess$", "--", mode},
			env: []string{codexModeEnv + "=" + codexReadOnly, "FAKE_LOG=" + log}}, nil
	}
	return o, log
}

// TestCodexRejectsNonReadOnlyBeforePrompt 当前值不是 read-only、未公开 mode、选项缺 read-only 时失败且不发 prompt。
func TestCodexRejectsNonReadOnlyBeforePrompt(t *testing.T) {
	for _, mode := range []string{"codexwrite", "codexnoopt", "codexnoval"} {
		o, log := codexOwner(t, mode)
		s, _ := o.Send("codex-acp", "", "r", "你好")
		got := waitStage(t, o, s.ConversationRef, StageFailed)
		if err := o.CloseConversation(s.ConversationRef); err != nil {
			t.Fatalf("%s: close: %v", mode, err)
		}
		sent, _ := os.ReadFile(log)
		if got.Stage != StageFailed || !strings.Contains(got.Error, "read-only") || len(sent) != 0 {
			t.Fatalf("%s: stage=%s error=%q prompt=%q", mode, got.Stage, got.Error, sent)
		}
		for _, e := range got.Entries {
			if e.Kind == "assistant" || (e.Kind == "status" && strings.Contains(e.Text, "已核实")) {
				t.Fatalf("%s: rejected session must not report success: %+v", mode, got.Entries)
			}
		}
	}
}

func TestStatusesShowAgentWithoutGuessingDefaultModel(t *testing.T) {
	statuses := Statuses()
	want := map[string]string{"mcode": "mcode", codexRef: "Codex（只读模式）"}
	if len(statuses) != len(want) {
		t.Fatalf("Statuses() = %+v, want %d registered agents", statuses, len(want))
	}
	for _, status := range statuses {
		if label := want[status.Ref]; label == "" || status.Label != label || status.DefaultModel != "" {
			t.Errorf("Statuses() includes unexpected agent or default model: %+v", status)
		}
	}
}

func TestFakeACPProcess(t *testing.T) {
	// 仅当由 executable 钩子以 "-- <mode>" 启动时才充当 Agent；TEDA_* 环境不会传到这里。
	mode, helper := "", false
	for i, a := range os.Args {
		if a == "--" && i+1 < len(os.Args) {
			mode, helper = os.Args[i+1], true
		}
	}
	if !helper {
		return
	}
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(make([]byte, 1<<20), 1<<20)
	var mu sync.Mutex
	out := lockedWriter{mu: &mu, w: os.Stdout}
	// 后台把 Agent 的工作目录设为私有空目录；目录不存在、非空或对其它用户开放都直接失败。
	if info, err := os.Stat("."); err != nil || info.Mode().Perm() != 0o700 {
		os.Exit(1)
	}
	if ents, err := os.ReadDir("."); err != nil || len(ents) != 0 {
		os.Exit(1)
	}
	var reply func(any)
	reply = func(v any) { _ = json.NewEncoder(out).Encode(v) }
	// current 是切换前后的当前值；两次响应共用同一份选项定义。
	configOptions := func(current string) []any {
		return []any{map[string]any{"id": "permissionMode", "name": "Permission mode", "type": "select", "currentValue": current,
			"options": []any{map[string]any{"value": "default", "name": "Default"}, map[string]any{"value": "plan", "name": "Plan"}}}}
	}
	prompts := 0
	session := fmt.Sprintf("fake-session-%d", os.Getpid()) // 每个进程一个；跨轮相同才证明复用了同一 session
	respond := func(m map[string]any) {
		id, method, _ := m["id"], m["method"].(string), m["params"].(map[string]any)
		switch method {
		case "initialize":
			reply(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"protocolVersion": 1, "agentCapabilities": map[string]any{}}})
		case "session/new":
			options := []any{}
			if mode == "plan" || mode == "planfail" {
				options = configOptions("default")
			}
			if mode == "noplan" {
				options = []any{map[string]any{"id": "permissionMode", "name": "Permission mode", "type": "select", "currentValue": "default",
					"options": []any{map[string]any{"value": "default", "name": "Default"}, map[string]any{"value": "auto", "name": "Auto"}}}}
			}
			// Codex 的 mode 选项：只有 codexok 的当前值与选项都是 read-only。
			if current, ok := map[string]string{"codexok": "read-only", "codexwrite": "write", "codexnoval": "read-only"}[mode]; ok {
				values := []any{map[string]any{"value": "read-only", "name": "Read only"}, map[string]any{"value": "write", "name": "Write"}}
				if mode == "codexnoval" {
					values = values[1:]
				}
				options = []any{map[string]any{"id": "mode", "name": "Mode", "type": "select", "currentValue": current, "options": values}}
			}
			reply(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"sessionId": session, "configOptions": options}})
		case "session/set_config_option":
			if mode == "planfail" {
				reply(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": -32602, "message": "plan unavailable"}})
				return
			}
			// SDK 严格解码：响应必须带完整 configOptions；切换后的当前值是 plan。
			reply(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"configOptions": configOptions("plan")}})
		case "session/prompt":
			prompts++
			if mode == "slow" {
				time.Sleep(20 * time.Second)
			}
			promptText, first := promptText(m)
			if strings.HasPrefix(mode, "codex") {
				// 记录每个到达的 prompt，并回报子进程拿到的 Codex 专用环境变量。
				if f, err := os.OpenFile(os.Getenv("FAKE_LOG"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
					_, _ = f.WriteString(promptText + "\n")
					_ = f.Close()
				}
				reply(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": session,
					"update": map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text",
						"text": fmt.Sprintf("env=%s/%s raw=%t", os.Getenv(codexModeEnv), os.Getenv(codexPathEnv), strings.HasSuffix(promptText, "介绍一下你自己") || promptText == "怎么配置")}}}})
			}
			if mode == "flood" {
				for i := 0; i < 600; i++ {
					time.Sleep(time.Millisecond) // 不触发 SDK 队列断连，让单轮流量上限自己生效
					reply(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": session,
						"update": map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": strings.Repeat("x", 100)}}}})
				}
			} else if mode == "context" {
				// context 原样回显收到的整段 prompt：测试据此核对真实 ACP 首轮文本。
				chunk := func(content string) {
					reply(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": session,
						"update": map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": content}}}})
				}
				chunk("HEAD:" + promptText + ":TAIL")
			} else if mode != "noanswer" {
				chunk := func(kind, content string) {
					reply(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": session,
						"update": map[string]any{"sessionUpdate": kind, "content": map[string]any{"type": "text", "text": content}}}})
				}
				// raw 只在原句原样到达时为真：首轮带固定上下文前缀，次轮必须与用户输入逐字相同。
				raw := strings.HasSuffix(promptText, "介绍一下你自己") || promptText == "怎么配置"
				if mode == "toolcall" {
					reply(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": session,
						"update": map[string]any{"sessionUpdate": "tool_call", "toolCallId": "tc-unauth", "title": "secret-tool /etc/passwd"}}})
				}
				chunk("agent_thought_chunk", "internal thought must not appear")
				chunk("agent_message_chunk", fmt.Sprintf("sid=%s n=%d first=%t raw=%t leaked=%t", session, prompts, first, raw, strings.Contains(promptText, "TEDA_SECRET")))
				chunk("agent_message_chunk", " ok")
			}
			if mode == "drop" {
				os.Exit(0)
			}
			reply(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"stopReason": "end_turn"}})
		}
	}
	for in.Scan() {
		var m map[string]any
		if json.Unmarshal(in.Bytes(), &m) == nil {
			respond(m)
		}
	}
	os.Exit(0)
}

func promptText(m map[string]any) (string, bool) {
	params, _ := m["params"].(map[string]any)
	blocks, _ := params["prompt"].([]any)
	if len(blocks) == 0 {
		return "", false
	}
	b, _ := blocks[0].(map[string]any)
	s, _ := b["text"].(string)
	return s, strings.HasPrefix(s, systemContext)
}

// 同一条回复持续追加内容时，显示时间必须固定在首段落入转录的瞬间。
func TestMessageCreatedAtAcrossChunks(t *testing.T) {
	now := time.Date(2026, 12, 29, 9, 1, 2, 345, time.FixedZone("UTC+8", 8*60*60))
	c := Conversation{now: func() time.Time { return now }}
	c.appendLocked("user", "你好", false)
	now = now.Add(time.Second)
	c.appendLocked("assistant", "第", false)
	first := c.snapshotLocked().Entries
	now = now.Add(time.Hour)
	c.appendLocked("assistant", "一句", true)
	next := c.snapshotLocked().Entries
	if len(next) != 2 || next[1].Text != "第一句" || first[0].CreatedAt != "2026-12-29T01:01:02.000000345Z" || first[1].CreatedAt != "2026-12-29T01:01:03.000000345Z" ||
		next[0].CreatedAt != first[0].CreatedAt || next[1].CreatedAt != first[1].CreatedAt {
		t.Fatalf("转录追加改变了时间：%+v", next)
	}
}
