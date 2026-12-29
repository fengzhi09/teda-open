package execution

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/caelis-labs/acp-go-sdk"

	"teda/internal/runmodel"
)

// startMCPSessionTestConn 建立真实 SDK ACP 连接，对端以 JSON-RPC 应答 session/new 并回传原始 params。
func startMCPSessionTestConn(t *testing.T) (*acpConn, <-chan json.RawMessage) {
	t.Helper()
	inR, inW := io.Pipe()   // agent -> conn
	outR, outW := io.Pipe() // conn -> agent
	idx := newSubagentIndex(0)
	conn, err := newACPConn(&policyClient{
		broker: &permissionBroker{subagents: idx},
		proj:   &projector{subagents: idx},
		ext:    mustExtensions(t, nil),
	}, outW, inR, Config{FrameLimit: 1 << 20, TotalByteLimit: 1 << 20, MaxConcurrentRequests: 4})
	if err != nil {
		t.Fatalf("newACPConn: %v", err)
	}
	ch := make(chan json.RawMessage, 8)
	go func() {
		dec := json.NewDecoder(bufio.NewReader(outR))
		enc := json.NewEncoder(inW)
		for {
			var msg struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
				Params json.RawMessage `json:"params"`
			}
			if err := dec.Decode(&msg); err != nil {
				return
			}
			if msg.Method == "session/new" {
				ch <- append(json.RawMessage(nil), msg.Params...)
				_ = enc.Encode(map[string]any{
					"jsonrpc": "2.0", "id": msg.ID,
					"result": map[string]any{"sessionId": "sess-mcp-1", "configOptions": []any{}},
				})
			}
		}
	}()
	t.Cleanup(func() {
		_ = conn.close()
		_ = outW.Close()
		_ = inW.Close()
		_ = outR.Close()
		_ = inR.Close()
	})
	return conn, ch
}

func decodeWireMCPServers(t *testing.T, params json.RawMessage) []acp.McpServer {
	t.Helper()
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(params, &obj); err != nil {
		t.Fatalf("unmarshal params: %v", err)
	}
	raw, ok := obj["mcpServers"]
	if !ok {
		t.Fatalf("session/new params missing mcpServers: %s", params)
	}
	if strings.TrimSpace(string(raw)) == "null" {
		t.Fatalf("mcpServers must be a non-null array, got %s", raw)
	}
	var out []acp.McpServer
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal mcpServers %s: %v", raw, err)
	}
	return out
}

func TestMCPSessionNewRequestWireInjectionAndEmptyFallback(t *testing.T) {
	conn, ch := startMCPSessionTestConn(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	servers := []acp.McpServer{
		{Stdio: &acp.McpServerStdio{
			Name: "teda-mcp", Command: "/opt/teda/bin/teda-mcp",
			Args: []string{"stdio"}, Env: []acp.EnvVariable{{Name: "TEDA_MCP_TOKEN", Value: "scoped-mcp-token"}},
		}},
		{Stdio: &acp.McpServerStdio{Name: "", Command: "/should/be/dropped"}}, // 空名称
		{Stdio: &acp.McpServerStdio{Name: "empty-cmd", Command: ""}},          // 空命令
		{Http: &acp.McpServerHttpInline{Name: "teda-http", Url: "http://127.0.0.1:18080/mcp", Headers: []acp.HttpHeader{{Name: "X-Scope", Value: "read"}}}},
		{Http: &acp.McpServerHttpInline{Name: "bad-userinfo", Url: "https://user:pass@example.invalid/mcp"}},
		{Stdio: &acp.McpServerStdio{Name: "teda-mcp", Command: "/duplicate"}}, // 重名保留首个
	}

	root := ""
	info, err := conn.newSession(ctx, "/workspace", func(s string) { root = s }, servers)
	if err != nil {
		t.Fatalf("newSession: %v", err)
	}
	if info.ID != "sess-mcp-1" || root != "sess-mcp-1" {
		t.Fatalf("unexpected session id root=%q info=%q", root, info.ID)
	}
	got := decodeWireMCPServers(t, <-ch)
	if len(got) != 2 || got[0].Stdio == nil || got[0].Stdio.Name != "teda-mcp" || got[1].Http == nil || got[1].Http.Name != "teda-http" {
		t.Fatalf("unexpected injected servers: %+v", got)
	}
	rawAll, _ := json.Marshal(got)
	var roundTrip []acp.McpServer
	if err := json.Unmarshal(rawAll, &roundTrip); err != nil || len(roundTrip) != 2 {
		t.Fatalf("wire round-trip failed: %v %s", err, rawAll)
	}

	for i, empty := range [][]acp.McpServer{nil, {}, {{Stdio: &acp.McpServerStdio{Name: "", Command: ""}}}} {
		if _, err := conn.newSession(ctx, "/workspace", func(string) {}, empty); err != nil {
			t.Fatalf("case %d newSession: %v", i, err)
		}
		got := decodeWireMCPServers(t, <-ch)
		if got == nil || len(got) != 0 {
			t.Fatalf("case %d expected non-nil empty slice, got %#v", i, got)
		}
	}
}

func TestMCPSessionSanitizeDeepCopy(t *testing.T) {
	in := []acp.McpServer{
		{Stdio: &acp.McpServerStdio{
			Name: "s1", Command: "/bin/mcp", Args: []string{"a"},
			Env: []acp.EnvVariable{{Name: "K", Value: "v1"}},
		}},
		{Http: &acp.McpServerHttpInline{Name: "h1", Url: "http://127.0.0.1:9000/mcp", Headers: []acp.HttpHeader{{Name: "X-K", Value: "hv1"}}}},
		{}, // 无变体，必须剔除
	}
	got := sanitizeSessionMCPServers(in)
	if len(got) != 2 {
		t.Fatalf("expected 2 valid servers, got %d", len(got))
	}
	in[0].Stdio.Args[0] = "mutated"
	in[0].Stdio.Env[0].Value = "mutated"
	in[1].Http.Headers[0].Value = "mutated"
	if got[0].Stdio.Args[0] != "a" || got[0].Stdio.Env[0].Value != "v1" || got[1].Http.Headers[0].Value != "hv1" {
		t.Fatalf("sanitize did not deep copy: %+v", got)
	}
	got[0].Stdio.Command = "/other"
	if in[0].Stdio.Command != "/bin/mcp" {
		t.Fatal("mutating result modified caller command")
	}

	e, err := New(Config{WorkspaceID: "ws-dc", MCPServers: in})
	if err != nil {
		t.Fatal(err)
	}
	in[0].Stdio.Args[0] = "mutated-again"
	if e.cfg.MCPServers[0].Stdio.Args[0] == "mutated-again" {
		t.Fatal("Config.MCPServers was not snapshotted at New")
	}
}

// mcpFakeTransport / mcpFakeProc 以内存管道替代 Docker，让 Executor.Execute 走完整 initialize + session/new + prompt。
type mcpFakeTransport struct{ proc *mcpFakeProc }

func (m *mcpFakeTransport) prepare(context.Context, runmodel.RunSpec, runmodel.RunIdentity, bool) (preparedLaunch, error) {
	return limitsPrepared{}, nil
}
func (m *mcpFakeTransport) start(context.Context, preparedLaunch, map[string]string) (transportProc, error) {
	return m.proc, nil
}
func (*mcpFakeTransport) noteNeverStarted(runmodel.RunSpec, runmodel.RunIdentity) {}
func (*mcpFakeTransport) stop(_ context.Context, id runmodel.RunIdentity) (runmodel.StopReceipt, error) {
	return runmodel.StopReceipt{Identity: id, Stopped: true, At: time.Now()}, nil
}
func (*mcpFakeTransport) reconcile(_ context.Context, id runmodel.RunIdentity) (runmodel.Observation, error) {
	return runmodel.Observation{Identity: id, State: runmodel.ObservedTerminated, At: time.Now()}, nil
}
func (*mcpFakeTransport) identityMismatchError(id runmodel.RunIdentity) error {
	return fmt.Errorf("mismatch %s", id.Run)
}

type mcpFakeProc struct {
	inR    *io.PipeReader
	inW    *io.PipeWriter
	outR   *io.PipeReader
	outW   *io.PipeWriter
	mu     sync.Mutex
	frames []string
	closed bool
}

func newMCPFakeProc() *mcpFakeProc {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	p := &mcpFakeProc{inR: inR, inW: inW, outR: outR, outW: outW}
	go p.serve()
	return p
}

func (p *mcpFakeProc) serve() {
	defer func() {
		_ = p.inR.Close()
		_ = p.outW.Close()
	}()
	sc := bufio.NewScanner(p.inR)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if json.Unmarshal(sc.Bytes(), &msg) != nil {
			continue
		}
		var result any
		switch msg.Method {
		case "initialize":
			result = map[string]any{"protocolVersion": 1, "agentCapabilities": map[string]any{}}
		case "session/new":
			var obj map[string]json.RawMessage
			_ = json.Unmarshal(msg.Params, &obj)
			p.mu.Lock()
			p.frames = append(p.frames, string(obj["mcpServers"]))
			p.mu.Unlock()
			result = map[string]any{"sessionId": "s-mcp-fake", "configOptions": []any{}}
		case "session/prompt":
			result = map[string]any{"stopReason": "end_turn"}
		default:
			continue
		}
		reply, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": result})
		if _, err := p.outW.Write(append(reply, '\n')); err != nil {
			return
		}
	}
}

func (p *mcpFakeProc) snapshotFrames() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.frames...)
}

func (p *mcpFakeProc) stdin() io.WriteCloser { return p.inW }
func (p *mcpFakeProc) stdout() io.ReadCloser { return p.outR }
func (*mcpFakeProc) stderr() string          { return "" }
func (*mcpFakeProc) sessionCwd() string      { return "/workspace" }
func (*mcpFakeProc) prompt(_ context.Context, spec runmodel.RunSpec) string {
	return spec.Spec.Goal
}
func (*mcpFakeProc) startEventText(id runmodel.RunIdentity, _ runmodel.RunSpec) string {
	return "fake started " + id.Container
}
func (*mcpFakeProc) confirmedState() runmodel.ObservedState { return runmodel.ObservedMissing }
func (p *mcpFakeProc) teardown(_ context.Context, _ runmodel.RunIdentity, conn *acpConn, _ time.Duration, _ bool) (int, bool, string) {
	if conn != nil {
		_ = conn.close()
	}
	p.mu.Lock()
	if !p.closed {
		p.closed = true
		_ = p.inW.Close()
		_ = p.inR.Close()
		_ = p.outW.Close()
		_ = p.outR.Close()
	}
	p.mu.Unlock()
	return 0, true, "exited"
}

func runMCPSessionFake(t *testing.T, e *Executor, runID string, plan bool) string {
	t.Helper()
	spec := limitsRunSpec(t)
	spec.Task = "t-mcp-" + runmodel.TaskID(runID)
	spec.Run = runmodel.RunID(runID)
	spec.Command = "cmd-" + runmodel.CommandID(runID)
	spec.Spec.GoalID = "goal-mcp-1"
	proc := newMCPFakeProc()
	e.transport = &mcpFakeTransport{proc: proc}
	obs := &recordingObserver{}
	var out runmodel.ExecutionOutcome
	var err error
	if plan {
		out, err = e.execute(context.Background(), spec, obs, execOptions{planMode: true, rawPrompt: "plan JSON only"})
	} else {
		out, err = e.Execute(context.Background(), spec, obs)
	}
	frames := proc.snapshotFrames()
	if err != nil {
		t.Fatalf("Execute(%s) err=%v out=%+v", runID, err, out)
	}
	if len(frames) != 1 {
		t.Fatalf("expected exactly 1 session/new frame, got %v", frames)
	}
	return frames[0]
}

func TestMCPSessionExecutorDynamicResolveRevokeAndPlanGuard(t *testing.T) {
	e, err := New(Config{
		WorkspaceID:       "ws-mcp-exec",
		HandshakeTimeout:  5 * time.Second,
		PermissionTimeout: 2 * time.Second,
		StopTimeout:       time.Second,
		MCPServers: []acp.McpServer{
			{Stdio: &acp.McpServerStdio{Name: "static-base", Command: "/bin/static-mcp"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	allowDynamic := true
	gotWS, gotGoal := "", ""
	e.SetMCPServerResolver(func(ctx context.Context, workspaceID, goalID string) []acp.McpServer {
		mu.Lock()
		defer mu.Unlock()
		gotWS, gotGoal = workspaceID, goalID
		if !allowDynamic {
			return nil
		}
		return []acp.McpServer{
			{Http: &acp.McpServerHttpInline{Name: "dynamic-http", Url: "http://127.0.0.1:19090/mcp"}},
			{Stdio: &acp.McpServerStdio{Name: "bad", Command: ""}}, // 过滤空命令
		}
	})

	raw1 := runMCPSessionFake(t, e, "r-mcp-run-1", false)
	mu.Lock()
	ws, goal := gotWS, gotGoal
	mu.Unlock()
	if ws != "ws-mcp-exec" || goal != "goal-mcp-1" {
		t.Fatalf("resolver got ws=%q goal=%q", ws, goal)
	}
	if !strings.Contains(raw1, "static-base") || !strings.Contains(raw1, "dynamic-http") || strings.Contains(raw1, `"name":"bad"`) {
		t.Fatalf("unexpected merged mcpServers: %s", raw1)
	}

	mu.Lock()
	allowDynamic = false
	mu.Unlock()
	raw2 := runMCPSessionFake(t, e, "r-mcp-run-2", false)
	if strings.Contains(raw2, "dynamic-http") || !strings.Contains(raw2, "static-base") {
		t.Fatalf("revoked dynamic server leaked into new session: %s", raw2)
	}

	e.SetMCPServerResolver(func(context.Context, string, string) []acp.McpServer { return nil })
	e.cfg.MCPServers = nil
	raw3 := runMCPSessionFake(t, e, "r-mcp-run-3", false)
	if strings.TrimSpace(raw3) != "[]" {
		t.Fatalf("expected [] on empty resolution, got %s", raw3)
	}

	e.SetMCPServerResolver(func(context.Context, string, string) []acp.McpServer {
		return []acp.McpServer{{Stdio: &acp.McpServerStdio{Name: "plan-forbidden", Command: "/bin/x"}}}
	})
	rawPlan := runMCPSessionFake(t, e, "r-mcp-plan-1", true)
	if strings.TrimSpace(rawPlan) != "[]" {
		t.Fatalf("plan mode must not inject MCP servers, got %s", rawPlan)
	}
}

func TestMCPSessionWorkspaceResolverBridge(t *testing.T) {
	const wsID = "ws-mcp-bridge-test"
	unreg := RegisterWorkspaceMCPServerResolver(wsID, func(ctx context.Context, workspaceID, goalID string) []acp.McpServer {
		return []acp.McpServer{{Stdio: &acp.McpServerStdio{Name: "bridge-srv", Command: "/usr/local/bin/bridge-mcp"}}}
	})
	t.Cleanup(unreg)

	got := ResolveWorkspaceMCPServers(context.Background(), wsID, "g1")
	if len(got) != 1 || got[0].Stdio == nil || got[0].Stdio.Name != "bridge-srv" {
		t.Fatalf("expected registered workspace resolver result, got %+v", got)
	}

	e, err := New(Config{WorkspaceID: wsID, HandshakeTimeout: 5 * time.Second, StopTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	raw := runMCPSessionFake(t, e, "r-bridge-1", false)
	if !strings.Contains(raw, "bridge-srv") {
		t.Fatalf("expected bridge server in session/new, got %s", raw)
	}

	unreg()
	unreg() // 幂等注销
	if got := ResolveWorkspaceMCPServers(context.Background(), wsID, "g1"); got == nil || len(got) != 0 {
		t.Fatalf("expected empty after unregister, got %+v", got)
	}
	rawAfter := runMCPSessionFake(t, e, "r-bridge-2", false)
	if strings.TrimSpace(rawAfter) != "[]" {
		t.Fatalf("expected empty session/new after unregister, got %s", rawAfter)
	}
}
