package conversation

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/caelis-labs/acp-go-sdk"
)

// TestMCPSessionConversationFixtureProcess 是一个离线 ACP 子进程夹具：把收到的每次 session/new
// params 原文追加到 MCP_CONV_SESSION_LOG（每行一条 JSON），按顾问只读/plan 协商规则应答。
func TestMCPSessionConversationFixtureProcess(t *testing.T) {
	help := false
	for _, a := range os.Args {
		if a == "--mcp-session-conv-fixture" {
			help = true
			break
		}
	}
	if !help {
		return
	}
	logPath := os.Getenv("MCP_CONV_SESSION_LOG")
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(make([]byte, 1<<20), 1<<20)
	var outMu sync.Mutex
	enc := json.NewEncoder(os.Stdout)
	reply := func(v any) {
		outMu.Lock()
		_ = enc.Encode(v)
		outMu.Unlock()
	}
	sid := fmt.Sprintf("conv-mcp-sess-%d", os.Getpid())
	planOpts := func(cur string) []any {
		return []any{map[string]any{
			"id": "permissionMode", "name": "Permission mode", "type": "select", "currentValue": cur,
			"options": []any{
				map[string]any{"value": "default", "name": "Default"},
				map[string]any{"value": "plan", "name": "Plan"},
			},
		}}
	}

	for in.Scan() {
		var m map[string]any
		if json.Unmarshal(in.Bytes(), &m) != nil {
			continue
		}
		method, _ := m["method"].(string)
		if method == "" {
			continue
		}
		id := m["id"]
		switch method {
		case "initialize":
			reply(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"protocolVersion": acp.WireProtocolVersion, "agentCapabilities": map[string]any{}}})
		case "session/new":
			if logPath != "" {
				paramsRaw, _ := json.Marshal(m["params"])
				if f, err := os.OpenFile(logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
					_, _ = f.Write(append(paramsRaw, '\n'))
					_ = f.Close()
				}
			}
			reply(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"sessionId": sid, "configOptions": planOpts("default")}})
		case "session/set_config_option":
			reply(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"configOptions": planOpts("plan")}})
		case "session/prompt":
			reply(map[string]any{
				"jsonrpc": "2.0", "method": "session/update",
				"params": map[string]any{
					"sessionId": sid,
					"update": map[string]any{
						"sessionUpdate": "agent_message_chunk",
						"content":       map[string]any{"type": "text", "text": "好的"},
					},
				},
			})
			reply(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"stopReason": "end_turn"}})
		}
	}
	os.Exit(0)
}

func newMCPSessionTestOwner(t *testing.T, logPath string) *Owner {
	t.Helper()
	o := NewOwner(context.Background())
	o.executable = func(Agent) (launch, error) {
		return launch{
			program: os.Args[0],
			args:    []string{"-test.run=^TestMCPSessionConversationFixtureProcess$", "--", "--mcp-session-conv-fixture"},
			env:     []string{"MCP_CONV_SESSION_LOG=" + logPath},
		}, nil
	}
	t.Cleanup(o.Close)
	return o
}

func waitMCPConvIdle(t *testing.T, o *Owner, ref string) Snapshot {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		snap, err := o.Get(ref)
		if err == nil && snap.Stage != StageStarting && snap.Stage != StageResponding {
			if snap.Stage != StageIdle {
				t.Fatalf("conversation ended in stage %s err=%q entries=%+v", snap.Stage, snap.Error, snap.Entries)
			}
			return snap
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("conversation %s did not become idle within deadline", ref)
	return Snapshot{}
}

func readSessionNewMCPServers(t *testing.T, logPath string, wantLines int) []json.RawMessage {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	var lines []string
	for time.Now().Before(deadline) {
		b, err := os.ReadFile(logPath)
		if err == nil {
			trimmed := strings.TrimSpace(string(b))
			if trimmed == "" {
				lines = nil
			} else {
				lines = strings.Split(trimmed, "\n")
			}
			if len(lines) >= wantLines {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(lines) < wantLines {
		t.Fatalf("expected at least %d session/new records in %s, got %d", wantLines, logPath, len(lines))
	}
	out := make([]json.RawMessage, 0, wantLines)
	for i := 0; i < wantLines; i++ {
		var obj map[string]json.RawMessage
		if err := json.Unmarshal([]byte(lines[i]), &obj); err != nil {
			t.Fatalf("decode params line %d: %v", i, err)
		}
		raw, ok := obj["mcpServers"]
		if !ok || strings.TrimSpace(string(raw)) == "null" {
			t.Fatalf("line %d mcpServers missing or null: %s", i, obj)
		}
		out = append(out, raw)
	}
	return out
}

func TestConversationMCPSessionDynamicResolverInjectionAndRevoke(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "sessions.jsonl")
	o := newMCPSessionTestOwner(t, logPath)
	o.SetWorkspaceID("ws-conv-l3")

	var mu sync.Mutex
	allow := true
	var scopes [][2]string
	o.SetMCPServerResolver(func(ctx context.Context, workspaceID, goalID string) []acp.McpServer {
		mu.Lock()
		defer mu.Unlock()
		scopes = append(scopes, [2]string{workspaceID, goalID})
		if !allow || workspaceID != "ws-conv-l3" {
			return nil
		}
		return []acp.McpServer{
			{Stdio: &acp.McpServerStdio{Name: "conv-teda-mcp", Command: "/opt/teda/teda-mcp", Args: []string{"stdio"}, Env: []acp.EnvVariable{{Name: "A", Value: "b"}}}},
			{Stdio: &acp.McpServerStdio{Name: "", Command: "/drop-me"}}, // 空名称过滤
		}
	})

	s1, err := o.SendWithOptions("mcode", "", "cmd-mcp-l3-1", "第一轮咨询", SendOptions{GoalID: "goal-l3-1", ManagerScope: "scope-1"})
	if err != nil {
		t.Fatalf("SendWithOptions 1: %v", err)
	}
	waitMCPConvIdle(t, o, s1.ConversationRef)

	mu.Lock()
	firstScopes := append([][2]string(nil), scopes...)
	mu.Unlock()
	if len(firstScopes) == 0 || firstScopes[0][0] != "ws-conv-l3" || firstScopes[0][1] != "goal-l3-1" {
		t.Fatalf("resolver did not receive workspaceID/goalID: %+v", firstScopes)
	}

	first := readSessionNewMCPServers(t, logPath, 1)[0]
	var got []acp.McpServer
	if err := json.Unmarshal(first, &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Stdio == nil || got[0].Stdio.Name != "conv-teda-mcp" {
		t.Fatalf("authorized MCP server did not reach session/new: %s", first)
	}

	// 撤权后新开一个原生会话：session/new 必须立即收到空数组而非旧的 MCP 列表。
	mu.Lock()
	allow = false
	mu.Unlock()
	s2, err := o.SendWithOptions("mcode", "", "cmd-mcp-l3-2", "撤权后新会话", SendOptions{GoalID: "goal-l3-1", ManagerScope: "scope-1"})
	if err != nil {
		t.Fatalf("SendWithOptions 2: %v", err)
	}
	if s2.ConversationRef == s1.ConversationRef {
		t.Fatal("expected a brand-new conversation ref")
	}
	waitMCPConvIdle(t, o, s2.ConversationRef)
	second := readSessionNewMCPServers(t, logPath, 2)[1]
	if strings.TrimSpace(string(second)) != "[]" {
		t.Fatalf("revoked session got non-empty mcpServers: %s", second)
	}
}

func TestConversationMCPSessionDefaultNoResolverEmpty(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "sessions-default.jsonl")
	o := newMCPSessionTestOwner(t, logPath)

	snap, err := o.SendWithOptions("mcode", "", "cmd-mcp-default-1", "默认未配置 MCP", SendOptions{})
	if err != nil {
		t.Fatalf("SendWithOptions: %v", err)
	}
	waitMCPConvIdle(t, o, snap.ConversationRef)
	got := readSessionNewMCPServers(t, logPath, 1)[0]
	if strings.TrimSpace(string(got)) != "[]" {
		t.Fatalf("default session/new mcpServers = %s, want []", got)
	}
}
