package execution

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"teda/internal/runmodel"
)

func TestConfigLimitDefaultsAndValidation(t *testing.T) {
	cfg, err := Config{}.withDefaults()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.FrameLimit != defaultFrameLimit || cfg.TotalByteLimit != defaultTotalByteLimit ||
		cfg.NotificationTextLimit != defaultNotificationTextLimit || cfg.EventTextLimit != defaultEventTextLimit ||
		cfg.MaxConcurrentRequests != defaultMaxConcurrentRequests || cfg.MaxObservedSubagents != defaultMaxObservedSubagents ||
		cfg.PermissionTimeout != defaultPermissionTimeout || cfg.HandshakeTimeout != defaultHandshakeTimeout {
		t.Fatalf("defaults = %+v", cfg)
	}

	negative := []struct {
		name string
		cfg  Config
		key  string
	}{
		{"frame", Config{FrameLimit: -1}, diagKeyFrameLimit},
		{"total", Config{TotalByteLimit: -1}, diagKeyTotalByteLimit},
		{"notification", Config{NotificationTextLimit: -1}, diagKeyNotificationTextLimit},
		{"event", Config{EventTextLimit: -1}, diagKeyEventTextLimit},
		{"concurrent", Config{MaxConcurrentRequests: -1}, "MaxConcurrentRequests"},
		{"subagents", Config{MaxObservedSubagents: -1}, diagKeyMaxObservedSubagents},
		{"permission", Config{PermissionTimeout: -1}, diagKeyPermissionTimeout},
		{"handshake", Config{HandshakeTimeout: -1}, diagKeyHandshakeTimeout},
		{"command", Config{CommandTimeout: -1}, "CommandTimeout"},
		{"stop", Config{StopTimeout: -1}, "StopTimeout"},
	}
	for _, tc := range negative {
		t.Run("negative_"+tc.name, func(t *testing.T) {
			_, err := tc.cfg.withDefaults()
			if err == nil || !strings.Contains(err.Error(), tc.key) {
				t.Fatalf("negative %s err = %v, want key %s", tc.name, err, tc.key)
			}
		})
	}

	over := []struct {
		name string
		cfg  Config
		key  string
	}{
		{"frame", Config{FrameLimit: maxFrameLimitBytes + 1}, diagKeyFrameLimit},
		{"total", Config{TotalByteLimit: maxTotalByteLimitBytes + 1}, diagKeyTotalByteLimit},
		{"notification", Config{NotificationTextLimit: maxNotificationTextLimitBytes + 1}, diagKeyNotificationTextLimit},
		{"event", Config{EventTextLimit: maxEventTextLimitBytes + 1}, diagKeyEventTextLimit},
		{"concurrent", Config{MaxConcurrentRequests: maxConcurrentRequestsLimit + 1}, "MaxConcurrentRequests"},
		{"subagents", Config{MaxObservedSubagents: maxObservedSubagentsLimit + 1}, diagKeyMaxObservedSubagents},
	}
	for _, tc := range over {
		t.Run("over_"+tc.name, func(t *testing.T) {
			_, err := tc.cfg.withDefaults()
			if err == nil || !strings.Contains(err.Error(), tc.key) {
				t.Fatalf("over-limit %s err = %v, want key %s", tc.name, err, tc.key)
			}
		})
	}
}

func TestWireLimitDiagnosticsNameConfigKeys(t *testing.T) {
	valid := `{"jsonrpc":"2.0","id":1,"result":{}}` + "\n"
	_, err := io.ReadAll(newStrictReader(io.NopCloser(strings.NewReader(valid)), 32, 1<<20))
	if !errors.Is(err, ErrProtocol) || !strings.Contains(err.Error(), diagKeyFrameLimit) || !strings.Contains(err.Error(), "32") {
		t.Fatalf("frame diagnostic = %v", err)
	}
	_, err = io.ReadAll(newStrictReader(io.NopCloser(strings.NewReader(valid)), 1024, int64(len(valid)-1)))
	if !errors.Is(err, ErrProtocol) || !strings.Contains(err.Error(), diagKeyTotalByteLimit) {
		t.Fatalf("total diagnostic = %v", err)
	}
}

func TestSubagentLimitDiagnosticNamesKeyAndMax(t *testing.T) {
	f := newSubagentFixture(t, Config{MaxObservedSubagents: 2})
	f.send(t,
		update("parent-A", subagentUpdate("child-B", "running", "")),
		update("parent-A", subagentUpdate("child-C", "running", "")),
		update("parent-A", subagentUpdate("child-D", "running", "")),
	)
	f.waitCount(t, runmodel.EventNativeSubagent, 3)
	got := f.obs.text(runmodel.EventNativeSubagent)
	if !strings.Contains(got, "event=limit kind=subagents max=2 key="+diagKeyMaxObservedSubagents) {
		t.Fatalf("subagent limit diagnostic must name max and key: %q", got)
	}
}

func TestPermissionTimeoutIsUnconfirmedAndNeverAuthorizes(t *testing.T) {
	f := newSubagentFixture(t, Config{PermissionPolicy: PermissionPolicy{Mode: PermissionModeAsk}})
	f.obs.mu.Lock()
	f.obs.permErr = context.DeadlineExceeded
	f.obs.mu.Unlock()
	diagCh := make(chan string, 1)
	f.broker.diag = func(text string) {
		select {
		case diagCh <- text:
		default:
		}
	}
	f.broker.timeout = 20 * time.Millisecond
	f.send(t, map[string]any{"jsonrpc": "2.0", "id": 41, "method": "session/request_permission", "params": map[string]any{
		"sessionId": "parent-A",
		"options": []any{
			map[string]any{"optionId": "yes", "name": "yes", "kind": "allow_once"},
			map[string]any{"optionId": "no", "name": "no", "kind": "reject_once"},
		},
		"toolCall": map[string]any{"toolCallId": "tc-timeout", "kind": "execute", "title": "run make", "rawInput": map[string]any{"command": "make"}},
	}})
	resp := readJSONLine(t, f.out)
	outcome, _ := resp["result"].(map[string]any)
	if selected, _ := outcome["outcome"].(map[string]any); selected == nil || selected["optionId"] != "no" {
		t.Fatalf("timeout must select reject_once, got %v", resp)
	}
	select {
	case text := <-diagCh:
		if !strings.Contains(text, "reason=timeout") || !strings.Contains(text, "key="+diagKeyPermissionTimeout) {
			t.Fatalf("permission diagnostic = %q", text)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("permission timeout diagnostic was not emitted")
	}
	if got := f.broker.diagnostic(); !strings.Contains(got, "event=permission_unconfirmed reason=timeout") {
		t.Fatalf("broker diagnostic = %q", got)
	}
}

func TestPermissionTimeoutWithoutRejectOptionIsErrorNotAllow(t *testing.T) {
	f := newSubagentFixture(t, Config{PermissionPolicy: PermissionPolicy{Mode: PermissionModeAsk}})
	f.obs.mu.Lock()
	f.obs.permErr = context.DeadlineExceeded
	f.obs.mu.Unlock()
	f.broker.timeout = 20 * time.Millisecond
	f.send(t, map[string]any{"jsonrpc": "2.0", "id": 42, "method": "session/request_permission", "params": map[string]any{
		"sessionId": "parent-A",
		"options":   []any{map[string]any{"optionId": "yes", "name": "yes", "kind": "allow_once"}},
		"toolCall":  map[string]any{"toolCallId": "tc-timeout-only-allow", "kind": "execute", "title": "run make", "rawInput": map[string]any{"command": "make"}},
	}})
	resp := readJSONLine(t, f.out)
	if resp["error"] == nil {
		t.Fatalf("timeout with only allow_once must return an error, got %v", resp)
	}
	if result, ok := resp["result"].(map[string]any); ok {
		t.Fatalf("timeout must never be reported as an allow result: %v", result)
	}
}

func TestDefaultAutoPermissionPolicyOverACPWire(t *testing.T) {
	f := newSubagentFixture(t, Config{})
	f.obs.mu.Lock()
	f.obs.permErr = errors.New("observer must not be called for auto/blacklist")
	f.obs.mu.Unlock()
	// 1. 默认 auto/full 模式：正常构建命令自动放行，不等待人工。
	f.send(t, map[string]any{"jsonrpc": "2.0", "id": 51, "method": "session/request_permission", "params": map[string]any{
		"sessionId": "parent-A",
		"options": []any{
			map[string]any{"optionId": "yes", "name": "yes", "kind": "allow_once"},
			map[string]any{"optionId": "no", "name": "no", "kind": "reject_once"},
		},
		"toolCall": map[string]any{"toolCallId": "tc-auto-ok", "kind": "execute", "title": "run make", "rawInput": map[string]any{"command": "make test"}},
	}})
	resp := readJSONLine(t, f.out)
	outcome, _ := resp["result"].(map[string]any)
	if selected, _ := outcome["outcome"].(map[string]any); selected == nil || selected["optionId"] != "yes" {
		t.Fatalf("default auto mode must allow normal command, got %v", resp)
	}

	// 2. 黑名单危险命令：直接拒绝。
	f.send(t, map[string]any{"jsonrpc": "2.0", "id": 52, "method": "session/request_permission", "params": map[string]any{
		"sessionId": "parent-A",
		"options": []any{
			map[string]any{"optionId": "yes", "name": "yes", "kind": "allow_once"},
			map[string]any{"optionId": "no", "name": "no", "kind": "reject_once"},
		},
		"toolCall": map[string]any{"toolCallId": "tc-auto-deny", "kind": "execute", "title": "bash", "rawInput": map[string]any{"command": "rm -rf /etc"}},
	}})
	resp = readJSONLine(t, f.out)
	outcome, _ = resp["result"].(map[string]any)
	if selected, _ := outcome["outcome"].(map[string]any); selected == nil || selected["optionId"] != "no" {
		t.Fatalf("default auto mode must reject blacklisted command, got %v", resp)
	}
}

func readJSONLine(t *testing.T, r io.Reader) map[string]any {
	t.Helper()
	line, err := bufio.NewReader(r).ReadString('\n')
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(line), &m); err != nil {
		t.Fatalf("decode response %q: %v", line, err)
	}
	return m
}

// limitsTransport 用内存进程替代 Docker，只验证限额从构造参数到 ACP 入站 guard 的实际生效。
type limitsTransport struct{ proc *limitsProc }

func (l *limitsTransport) prepare(context.Context, runmodel.RunSpec, runmodel.RunIdentity, bool) (preparedLaunch, error) {
	return limitsPrepared{}, nil
}
func (l *limitsTransport) start(context.Context, preparedLaunch, map[string]string) (transportProc, error) {
	return l.proc, nil
}
func (*limitsTransport) noteNeverStarted(runmodel.RunSpec, runmodel.RunIdentity) {}
func (*limitsTransport) stop(_ context.Context, id runmodel.RunIdentity) (runmodel.StopReceipt, error) {
	return runmodel.StopReceipt{Identity: id, Stopped: true, At: time.Now()}, nil
}
func (*limitsTransport) reconcile(_ context.Context, id runmodel.RunIdentity) (runmodel.Observation, error) {
	return runmodel.Observation{Identity: id, State: runmodel.ObservedTerminated, At: time.Now()}, nil
}
func (*limitsTransport) identityMismatchError(id runmodel.RunIdentity) error {
	return fmt.Errorf("mismatch %s", id.Run)
}

type limitsPrepared struct{}

func (limitsPrepared) launchBackend() BackendKind { return BackendDocker }

type limitsProc struct {
	inR       *io.PipeReader
	inW       *io.PipeWriter
	outR      *io.PipeReader
	outW      *io.PipeWriter
	done      chan struct{}
	requested chan struct{}
	closeOnce sync.Once
}

func newLimitsProc(frames ...[]byte) *limitsProc {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	p := &limitsProc{inR: inR, inW: inW, outR: outR, outW: outW, done: make(chan struct{}), requested: make(chan struct{})}
	// 模拟 agent 持续读取 stdin：io.Pipe 无缓冲，没有读端时 initialize 写入会一直阻塞。
	// 首条请求被读走后才注入测试帧，确保握手写端已完成，teardown 不会把它误报成断管写错误。
	go func() {
		r := bufio.NewReader(inR)
		for {
			if _, err := r.ReadString('\n'); err != nil {
				return
			}
			select {
			case <-p.requested:
			default:
				close(p.requested)
			}
		}
	}()
	if len(frames) > 0 {
		go func() {
			<-p.requested
			for _, frame := range frames {
				if _, err := outW.Write(append(append([]byte(nil), frame...), '\n')); err != nil {
					break
				}
			}
			// 不在这里关闭输出：保持读端打开，确保 initialize 写端先完成，SDK 看到的是入站限额错误
			// 而不是断管写错误；输出统一由 teardown 关闭。
		}()
	}
	return p
}

// finish 关闭 agent 输出侧并放行 teardown；stdin 写端与读端由 teardown 关闭，避免握手帧尚未写出就断管。
func (p *limitsProc) finish() {
	p.closeOnce.Do(func() {
		_ = p.outW.Close()
		close(p.done)
	})
}

func (p *limitsProc) stdin() io.WriteCloser                                  { return p.inW }
func (p *limitsProc) stdout() io.ReadCloser                                  { return p.outR }
func (*limitsProc) stderr() string                                           { return "" }
func (*limitsProc) sessionCwd() string                                       { return "/workspace" }
func (p *limitsProc) prompt(_ context.Context, spec runmodel.RunSpec) string { return spec.Spec.Goal }
func (*limitsProc) startEventText(id runmodel.RunIdentity, _ runmodel.RunSpec) string {
	return "limits started " + id.Container
}
func (*limitsProc) confirmedState() runmodel.ObservedState { return runmodel.ObservedMissing }
func (p *limitsProc) teardown(_ context.Context, _ runmodel.RunIdentity, _ *acpConn, _ time.Duration, _ bool) (int, bool, string) {
	p.finish()
	_ = p.inW.Close()
	_ = p.inR.Close()
	<-p.done
	return 0, true, "exited"
}

func limitsRunSpec(t *testing.T) runmodel.RunSpec {
	t.Helper()
	ws := t.TempDir()
	if err := os.WriteFile(ws+"/a.txt", []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	return runmodel.RunSpec{
		Task: "t-limits", Run: "r-limits-1", Attempt: 1, Command: "cmd-limits", GrantEpoch: 1, Baseline: "base-limits",
		Spec: runmodel.TaskSpec{
			Goal:      "verify configured execution limits",
			GoalMode:  runmodel.GoalHost,
			Workspace: runmodel.WorkspaceGrant{Root: ws},
			Runtime: runmodel.RuntimeProfile{
				Ref: "p-limits", Image: "mem@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
				Argv: []string{"mem"}, Model: "",
			},
			Verification: runmodel.VerifierProfile{Ref: "v-limits", Argv: []string{"true"}},
		},
	}
}

func TestConfiguredWireLimitsTakeEffectOnDocker(t *testing.T) {
	frameCfg := Config{
		FrameLimit:        32,
		TotalByteLimit:    1 << 20,
		PermissionTimeout: time.Second,
		HandshakeTimeout:  500 * time.Millisecond,
		StopTimeout:       200 * time.Millisecond,
	}
	totalCfg := frameCfg
	totalCfg.FrameLimit = 1024
	totalCfg.TotalByteLimit = 16
	oversized := `{"jsonrpc":"2.0","id":1,"result":{}}` + strings.Repeat(" ", 32)
	newDocker := func(t *testing.T, cfg Config) *Executor {
		ex, err := New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		return ex
	}
	for _, tc := range []struct {
		name string
		new  func(*testing.T, Config) *Executor
	}{
		{"docker", newDocker},
	} {
		t.Run(tc.name+"_frame", func(t *testing.T) {
			ex := tc.new(t, frameCfg)
			ex.transport = &limitsTransport{proc: newLimitsProc([]byte(oversized))}
			out, err := ex.Execute(context.Background(), limitsRunSpec(t), &recordingObserver{})
			if !errors.Is(err, ErrProtocol) || !strings.Contains(err.Error(), diagKeyFrameLimit) || !strings.Contains(err.Error(), "32") {
				t.Fatalf("configured frame limit did not take effect: out=%+v err=%v", out, err)
			}
		})
		t.Run(tc.name+"_total", func(t *testing.T) {
			ex := tc.new(t, totalCfg)
			ex.transport = &limitsTransport{proc: newLimitsProc([]byte(`{"jsonrpc":"2.0","id":1,"result":{}}`))}
			out, err := ex.Execute(context.Background(), limitsRunSpec(t), &recordingObserver{})
			if !errors.Is(err, ErrProtocol) || !strings.Contains(err.Error(), diagKeyTotalByteLimit) {
				t.Fatalf("configured total limit did not take effect: out=%+v err=%v", out, err)
			}
		})
	}
}

func TestHandshakeTimeoutNamesConfigKey(t *testing.T) {
	ex, err := New(Config{HandshakeTimeout: 30 * time.Millisecond, StopTimeout: 200 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	ex.transport = &limitsTransport{proc: newLimitsProc()}
	out, err := ex.Execute(context.Background(), limitsRunSpec(t), &recordingObserver{})
	if err == nil || !strings.Contains(err.Error(), diagKeyHandshakeTimeout) || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("handshake timeout diagnostic missing key: out=%+v err=%v", out, err)
	}
	if out.Status != runmodel.StatusFailed {
		t.Fatalf("handshake timeout status = %s, want failed", out.Status)
	}
}
