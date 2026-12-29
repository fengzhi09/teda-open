package conversation

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func retryPromptText(m map[string]any) string {
	params, _ := m["params"].(map[string]any)
	blocks, _ := params["prompt"].([]any)
	var b strings.Builder
	for _, raw := range blocks {
		if block, ok := raw.(map[string]any); ok {
			if text, ok := block["text"].(string); ok {
				b.WriteString(text)
			}
		}
	}
	return b.String()
}

// retryOwner 按启动次序返回 modes 里的模式，用完后沿用最后一个。
func retryOwner(t *testing.T, modes ...string) *Owner {
	t.Helper()
	oldClose := closeTimeout
	closeTimeout = 3 * time.Second
	t.Cleanup(func() { closeTimeout = oldClose })
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	var starts atomic.Int32
	o := NewOwner(context.Background())
	o.executable = func(Agent) (launch, error) {
		n := int(starts.Add(1))
		if n > len(modes) {
			n = len(modes)
		}
		return launch{program: exe, args: []string{"-test.run=^TestRetryFixtureProcess$", "--", modes[n-1]}}, nil
	}
	t.Cleanup(o.Close)
	return o
}

func retryWait(t *testing.T, o *Owner, ref, stage string) Snapshot {
	t.Helper()
	for deadline := time.Now().Add(8 * time.Second); time.Now().Before(deadline); {
		if s, err := o.Get(ref); err == nil && s.Stage == stage {
			return s
		}
		time.Sleep(2 * time.Millisecond)
	}
	s, _ := o.Get(ref)
	t.Fatalf("stage=%s, want %s: %+v", s.Stage, stage, s)
	return s
}

// retryText 拼接快照里该类记录的全部文本，并返回条数。
func retryText(s Snapshot, kind string) (text string, n int) {
	for _, e := range s.Entries {
		if e.Kind == kind {
			text += e.Text
			n++
		}
	}
	return text, n
}

// retryLast 取快照里最后一条该类记录。断线前已输出的部分回答留在历史里，重连后只核对新的这一条。
func retryLast(s Snapshot, kind string) string {
	last := ""
	for _, e := range s.Entries {
		if e.Kind == kind {
			last = e.Text
		}
	}
	return last
}

// retryEcho 解析夹具回显的 "sid=<id> n=<k> ctx=<b> text=<prompt>"。ctx 必须与完整首轮上下文前缀
// （固定上下文加两个换行）严格一致，返回会话标识、Agent 进程内的 prompt 序号和去掉上下文后的用户原文。
func retryEcho(t *testing.T, answer string) (sid, n string, ctx bool, raw string) {
	t.Helper()
	head, tail, ok := strings.Cut(answer, "text=")
	if !ok {
		t.Fatalf("assistant text is not a fixture echo: %q", answer)
	}
	f := strings.Fields(head)
	if len(f) != 3 {
		t.Fatalf("malformed echo header: %q", head)
	}
	sid, n = f[0], f[1]
	ctx = f[2] == "ctx=true"
	raw, prefixed := strings.CutPrefix(tail, systemContext+"\n\n")
	if ctx != prefixed {
		t.Fatalf("ctx=%t but the full first-turn context prefix is present=%t: %q", ctx, prefixed, tail)
	}
	return sid, n, ctx, raw
}

func TestConcurrentSendReceiptAndClose(t *testing.T) {
	o := retryOwner(t, "ok")
	var wg sync.WaitGroup
	results := make([]Snapshot, 8)
	errs := make([]error, len(results))
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i], errs[i] = o.Send("mcode", "", "same", "HELLO")
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil || results[i].ConversationRef != results[0].ConversationRef || results[i].LastCommandID != "same" {
			t.Fatalf("duplicate command_id must converge on one receipt: %d %+v %v", i, results[i], err)
		}
	}
	done := retryWait(t, o, results[0].ConversationRef, StageIdle)
	if answer, n := retryText(done, "assistant"); n != 1 || !strings.Contains(answer, "n=1 ") {
		t.Fatalf("duplicate submits must produce exactly one prompt: %q", answer)
	}
	if users, n := retryText(done, "user"); n != 1 || users != "HELLO" {
		t.Fatalf("duplicate submits must leave one user entry: %q", users)
	}

	for i := 0; i < 8; i++ {
		o := retryOwner(t, "nodial", "ok")
		s, err := o.Send("mcode", "", "a", "ONE")
		if err != nil {
			t.Fatal(err)
		}
		retryWait(t, o, s.ConversationRef, StageFailed)
		var wg sync.WaitGroup
		wg.Add(3)
		go func() { defer wg.Done(); _, _ = o.Send("mcode", s.ConversationRef, "b", "TWO") }()
		go func() { defer wg.Done(); _ = o.CloseConversation(s.ConversationRef) }()
		go func() {
			defer wg.Done()
			for k := 0; k < 50; k++ {
				_, _ = o.Get(s.ConversationRef)
			}
		}()
		wg.Wait()
	}
}

func TestRetryFixtureProcess(t *testing.T) {
	mode, helper := "", false
	for i, a := range os.Args {
		if a == "--" && i+1 < len(os.Args) {
			mode, helper = os.Args[i+1], true
		}
	}
	if !helper {
		return
	}
	if mode == "nodial" {
		os.Exit(1)
	}
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(make([]byte, 1<<20), 1<<20)
	var mu sync.Mutex
	reply := func(v any) {
		mu.Lock()
		_ = json.NewEncoder(os.Stdout).Encode(v)
		mu.Unlock()
	}
	permission := func(current string) []any {
		return []any{map[string]any{"id": "permissionMode", "name": "Permission mode", "type": "select", "currentValue": current,
			"options": []any{map[string]any{"value": "default", "name": "Default"}, map[string]any{"value": "plan", "name": "Plan"}}}}
	}
	session := fmt.Sprintf("retry-session-%d", os.Getpid())
	prompts := 0
	for in.Scan() {
		var m map[string]any
		if json.Unmarshal(in.Bytes(), &m) != nil {
			continue
		}
		id, method := m["id"], m["method"]
		switch method {
		case "initialize":
			reply(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"protocolVersion": 1, "agentCapabilities": map[string]any{}}})
		case "session/new":
			options := []any{}
			if mode == "planlie" || mode == "plan" {
				options = permission("default")
			}
			reply(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"sessionId": session, "configOptions": options}})
		case "session/set_config_option":
			current := "plan"
			if mode == "planlie" {
				current = "default"
			}
			reply(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"configOptions": permission(current)}})
		case "session/prompt":
			prompts++
			text := retryPromptText(m)
			reply(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": session,
				"update": map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text",
					"text": fmt.Sprintf("sid=%s n=%d ctx=%t text=%s", session, prompts, strings.HasPrefix(text, "你是 TEDA"), text)}}}})
			if mode == "dropturn" || mode == "dropsecond" && prompts == 2 {
				os.Exit(0)
			}
			reply(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"stopReason": "end_turn"}})
		}
	}
	os.Exit(0)
}
