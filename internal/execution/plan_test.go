package execution

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"teda/internal/runmodel"
	"testing"
	"time"
)

func handleFakePlanPrompt(
	dir, mode string,
	promptID any,
	send func(any),
	reply func(any, any),
	note func(map[string]any),
	waitResp func(int) map[string]any,
) {
	switch mode {
	case "plan_full":
		// 1. 尝试请求权限（含 reject_once 选项与无 reject 选项两种），必须全部被拒。
		send(map[string]any{
			"jsonrpc": "2.0", "id": 901, "method": "session/request_permission",
			"params": map[string]any{
				"sessionId": "plan-sess-1",
				"options": []map[string]any{
					{"optionId": "yes", "name": "Allow", "kind": "allow_once"},
					{"optionId": "no", "name": "Reject", "kind": "reject_once"},
				},
				"toolCall": map[string]any{"toolCallId": "call-1", "kind": "execute", "title": "run sh"},
			},
		})
		r1 := waitResp(901)
		send(map[string]any{
			"jsonrpc": "2.0", "id": 902, "method": "session/request_permission",
			"params": map[string]any{
				"sessionId": "plan-sess-1",
				"options":   []map[string]any{{"optionId": "yes", "name": "Allow", "kind": "allow_once"}},
				"toolCall":  map[string]any{"toolCallId": "call-2", "kind": "execute", "title": "write file"},
			},
		})
		r2 := waitResp(902)
		// 2. 尝试调用扩展方法与 fs/terminal，必须全部拒绝。
		send(map[string]any{"jsonrpc": "2.0", "id": 903, "method": "_teda/ping", "params": map[string]any{"sessionId": "plan-sess-1"}})
		r3 := waitResp(903)
		send(map[string]any{"jsonrpc": "2.0", "id": 904, "method": "fs/write_text_file", "params": map[string]any{"sessionId": "plan-sess-1", "path": "/workspace/x", "content": "x"}})
		r4 := waitResp(904)
		send(map[string]any{"jsonrpc": "2.0", "id": 905, "method": "terminal/create", "params": map[string]any{"sessionId": "plan-sess-1", "command": "id"}})
		r5 := waitResp(905)
		probe, _ := json.Marshal(map[string]any{"perm_with_reject": r1, "perm_allow_only": r2, "ext": r3, "fs": r4, "term": r5})
		_ = os.WriteFile(filepath.Join(dir, "probes.json"), probe, 0o600)

		// 3. 混杂 thought 与 tool 通知，正文分多片输出纯 JSON。
		note(map[string]any{"sessionUpdate": "agent_thought_chunk", "content": map[string]any{"type": "text", "text": "PRIVATE THOUGHT"}})
		note(map[string]any{"sessionUpdate": "tool_call", "toolCallId": "call-1", "kind": "execute", "title": "ignored tool", "status": "pending"})
		chunks := []string{
			`{"prompt_version":"coding.plan@1",`,
			`"summary":"Update stock threshold",`,
			`"target_files":["stock.js"],`,
			`"steps":[{"id":"s1","summary":"Edit stock.js","target_files":["stock.js"],"verification":"Run tests"}]}`,
		}
		for _, c := range chunks {
			note(map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": c}})
		}
		note(map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "call-1", "status": "completed"})
		reply(promptID, map[string]any{"stopReason": "end_turn"})

	case "normal_exec":
		send(map[string]any{
			"jsonrpc": "2.0", "id": 910, "method": "session/request_permission",
			"params": map[string]any{
				"sessionId": "plan-sess-1",
				"options": []map[string]any{
					{"optionId": "yes", "name": "Allow", "kind": "allow_once"},
					{"optionId": "no", "name": "Reject", "kind": "reject_once"},
				},
				"toolCall": map[string]any{"toolCallId": "call-exec", "kind": "execute", "title": "run test"},
			},
		})
		r := waitResp(910)
		probe, _ := json.Marshal(r)
		_ = os.WriteFile(filepath.Join(dir, "normal_perm.json"), probe, 0o600)
		note(map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": "done"}})
		reply(promptID, map[string]any{"stopReason": "end_turn"})

	case "max_tokens":
		note(map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": `{"partial":`}})
		reply(promptID, map[string]any{"stopReason": "max_tokens"})

	case "cancelled":
		reply(promptID, map[string]any{"stopReason": "cancelled"})

	case "oversized_text":
		note(map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": strings.Repeat("a", 500)}})
		reply(promptID, map[string]any{"stopReason": "end_turn"})

	case "sticky_cleanup":
		note(map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": `{"ok":true}`}})
		reply(promptID, map[string]any{"stopReason": "end_turn"})
	}
}

func makeFakeDockerPlanWrapper(t *testing.T, stateDir, mode string) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	wrapper := filepath.Join(t.TempDir(), "fake-docker")
	script := fmt.Sprintf(`#!/bin/sh
STATE_DIR=%q
MODE=%q
printf '%%s\n' "$*" >> "$STATE_DIR/docker_calls.log"
if [ "$1" = "container" ] && [ "$2" = "inspect" ]; then
  F="$STATE_DIR/container_$3.json"
  if [ ! -f "$F" ]; then
    echo "Error: No such object: $3" >&2
    exit 1
  fi
  cat "$F"
  exit 0
fi
if [ "$1" = "rm" ] && [ "$2" = "-f" ]; then
  if [ "$MODE" != "sticky_cleanup" ]; then
    rm -f "$STATE_DIR/container_$3.json"
  fi
  exit 0
fi
export TEDA_FAKE_DOCKER_PLAN=1
export TEDA_FAKE_DOCKER_DIR="$STATE_DIR"
export TEDA_FAKE_DOCKER_MODE="$MODE"
exec %q -test.run=^TestHelperFakeDockerPlan$ -- "$@"
`, stateDir, mode, exe)
	if err := os.WriteFile(wrapper, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake docker wrapper: %v", err)
	}
	return wrapper
}

func planRunSpec(ws string, ro []string) runmodel.RunSpec {
	return runmodel.RunSpec{
		Task: "task-plan", Run: "r-plan-1", Attempt: 1, Command: "cmd-plan", GrantEpoch: 1, Baseline: "base-1",
		Spec: runmodel.TaskSpec{
			Goal:     "Update stock.js",
			GoalMode: runmodel.GoalHost,
			Deadline: 30 * time.Second,
			Runtime: runmodel.RuntimeProfile{
				Ref: "l2-acp", Digest: "sha256:rt", Image: nodeImage, Argv: []string{"fake-agent", "acp"}, Model: "glm-test",
			},
			Workspace: runmodel.WorkspaceGrant{Root: ws, ReadOnly: ro},
			Verification: runmodel.VerifierProfile{
				Ref: "v1", Digest: "vd1", Argv: []string{"true"}, AllowedPaths: []string{"stock.js"},
			},
		},
	}
}

func TestExecutePlanRejectsInvalidInputsAndNonEmptyWorkspace(t *testing.T) {
	stateDir := t.TempDir()
	dockerBin := makeFakeDockerPlanWrapper(t, stateDir, "plan_full")
	ex, err := New(Config{DockerBinary: dockerBin, FrameLimit: 1024})
	if err != nil {
		t.Fatal(err)
	}

	emptyDir := t.TempDir()
	nonEmptyDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(nonEmptyDir, "secret.txt"), []byte("nope"), 0o600); err != nil {
		t.Fatal(err)
	}
	roDir := t.TempDir()
	obs := &recordingObserver{}

	cases := []struct {
		name      string
		spec      runmodel.RunSpec
		sys, user string
	}{
		{"empty system", planRunSpec(emptyDir, nil), " ", "user"},
		{"empty user", planRunSpec(emptyDir, nil), "sys", ""},
		{"readonly mount forbidden", planRunSpec(emptyDir, []string{roDir}), "sys", "user"},
		{"non-empty workspace forbidden", planRunSpec(nonEmptyDir, nil), "sys", "user"},
		{"prompt exceeds frame limit", planRunSpec(emptyDir, nil), "sys", strings.Repeat("x", 1100)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ex.ExecutePlan(context.Background(), tc.spec, tc.sys, tc.user, obs); !errors.Is(err, runmodel.ErrInvalid) {
				t.Fatalf("ExecutePlan err = %v, want ErrInvalid", err)
			}
		})
	}
	if _, err := os.Stat(filepath.Join(stateDir, "docker_calls.log")); !os.IsNotExist(err) {
		t.Fatalf("docker must not be invoked on invalid ExecutePlan inputs")
	}
}

type failingEmitObserver struct {
	limit int
	seen  int
}

func (o *failingEmitObserver) Emit(ev runmodel.ProgressEvent) error {
	if ev.Kind != runmodel.EventAssistantText {
		return nil
	}
	o.seen += len(ev.Text)
	if o.seen > o.limit {
		return errors.New("observer output budget exceeded")
	}
	return nil
}

func (o *failingEmitObserver) Permission(context.Context, runmodel.PermissionRequest) (runmodel.PermissionDecision, error) {
	return runmodel.PermissionDecision{Allow: false}, nil
}

func TestExecutePlanRejectsNonEndTurnBudgetAndUnconfirmedCleanup(t *testing.T) {
	t.Run("max_tokens rejected as failed", func(t *testing.T) {
		ex, _ := New(Config{DockerBinary: makeFakeDockerPlanWrapper(t, t.TempDir(), "max_tokens")})
		out, err := ex.ExecutePlan(context.Background(), planRunSpec(t.TempDir(), nil), "sys", "user", &recordingObserver{})
		if err != nil || out.Status != runmodel.StatusFailed || out.EndReason != "max_tokens" {
			t.Fatalf("got %+v, %v; want failed/max_tokens", out, err)
		}
	})

	t.Run("cancelled rejected as stopped", func(t *testing.T) {
		ex, _ := New(Config{DockerBinary: makeFakeDockerPlanWrapper(t, t.TempDir(), "cancelled")})
		out, err := ex.ExecutePlan(context.Background(), planRunSpec(t.TempDir(), nil), "sys", "user", &recordingObserver{})
		if err != nil || out.Status != runmodel.StatusStopped || out.EndReason != "cancelled" {
			t.Fatalf("got %+v, %v; want stopped/cancelled", out, err)
		}
	})

	t.Run("strict notification budget aborts instead of truncating", func(t *testing.T) {
		ex, _ := New(Config{
			DockerBinary:          makeFakeDockerPlanWrapper(t, t.TempDir(), "oversized_text"),
			NotificationTextLimit: 64,
		})
		obs := &recordingObserver{}
		out, err := ex.ExecutePlan(context.Background(), planRunSpec(t.TempDir(), nil), "sys", "user", obs)
		if err != nil || out.Status != runmodel.StatusStopped {
			t.Fatalf("got %+v, %v; want stopped", out, err)
		}
		if strings.Contains(obs.text(runmodel.EventAssistantText), "notification text limit reached") {
			t.Fatal("plan mode must not inject truncation placeholder into EventAssistantText")
		}
	})

	t.Run("observer Emit error prevents end_turn success", func(t *testing.T) {
		ex, _ := New(Config{DockerBinary: makeFakeDockerPlanWrapper(t, t.TempDir(), "oversized_text")})
		out, err := ex.ExecutePlan(context.Background(), planRunSpec(t.TempDir(), nil), "sys", "user", &failingEmitObserver{limit: 32})
		if err != nil || out.Status != runmodel.StatusStopped {
			t.Fatalf("got %+v, %v; want stopped when observer rejects Emit", out, err)
		}
	})

	t.Run("unconfirmed cleanup returns ErrCleanupUnconfirmed", func(t *testing.T) {
		ex, _ := New(Config{DockerBinary: makeFakeDockerPlanWrapper(t, t.TempDir(), "sticky_cleanup")})
		out, err := ex.ExecutePlan(context.Background(), planRunSpec(t.TempDir(), nil), "sys", "user", &recordingObserver{})
		if !errors.Is(err, ErrCleanupUnconfirmed) || out.Status != runmodel.StatusFailed {
			t.Fatalf("got %+v, %v; want ErrCleanupUnconfirmed/failed", out, err)
		}
	})
}

func TestHelperFakeDockerPlan(t *testing.T) {
	if os.Getenv("TEDA_FAKE_DOCKER_PLAN") != "1" {
		return
	}
	dir := os.Getenv("TEDA_FAKE_DOCKER_DIR")
	mode := os.Getenv("TEDA_FAKE_DOCKER_MODE")
	args := helperDockerArgs(os.Args)
	appendLine(filepath.Join(dir, "docker_calls.log"), strings.Join(args, "\t"))

	if len(args) >= 3 && args[0] == "container" && args[1] == "inspect" {
		name := args[2]
		stateFile := filepath.Join(dir, "container_"+name+".json")
		data, err := os.ReadFile(stateFile)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error: No such object: %s\n", name)
			os.Exit(1)
		}
		os.Stdout.Write(data)
		os.Exit(0)
	}
	if len(args) >= 3 && args[0] == "rm" && args[1] == "-f" {
		name := args[2]
		if mode == "sticky_cleanup" {
			os.Exit(0)
		}
		_ = os.Remove(filepath.Join(dir, "container_"+name+".json"))
		os.Exit(0)
	}
	if len(args) >= 1 && args[0] == "run" {
		name, labels := parseDockerRunMeta(args)
		stateBytes, _ := json.Marshal([]map[string]any{{
			"Name":   "/" + name,
			"Config": map[string]any{"Labels": labels},
			"State":  map[string]any{"Status": "running", "Running": true, "ExitCode": 0},
		}})
		stateFile := filepath.Join(dir, "container_"+name+".json")
		_ = os.WriteFile(stateFile, stateBytes, 0o600)
		runFakeACPPeer(dir, mode)
		if mode != "sticky_cleanup" {
			exitedBytes, _ := json.Marshal([]map[string]any{{
				"Name":   "/" + name,
				"Config": map[string]any{"Labels": labels},
				"State":  map[string]any{"Status": "exited", "Running": false, "ExitCode": 0},
			}})
			_ = os.WriteFile(stateFile, exitedBytes, 0o600)
		}
		os.Exit(0)
	}
	os.Exit(0)
}

func helperDockerArgs(argv []string) []string {
	for i, a := range argv {
		if a == "--" {
			return argv[i+1:]
		}
	}
	return nil
}

func parseDockerRunMeta(args []string) (string, map[string]string) {
	labels := map[string]string{}
	var name string
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--name":
			if i+1 < len(args) {
				name = args[i+1]
				i++
			}
		case "--label":
			if i+1 < len(args) {
				k, v, ok := strings.Cut(args[i+1], "=")
				if ok {
					labels[k] = v
				}
				i++
			}
		}
	}
	return name, labels
}

func appendLine(path, line string) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.WriteString(line + "\n")
}

func runFakeACPPeer(dir, mode string) {
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(make([]byte, 0, 64<<10), 2<<20)
	out := bufio.NewWriter(os.Stdout)
	send := func(v any) {
		b, _ := json.Marshal(v)
		_, _ = out.Write(b)
		_ = out.WriteByte('\n')
		_ = out.Flush()
	}
	reply := func(id any, res any) {
		send(map[string]any{"jsonrpc": "2.0", "id": id, "result": res})
	}
	note := func(update map[string]any) {
		send(map[string]any{
			"jsonrpc": "2.0",
			"method":  "session/update",
			"params":  map[string]any{"sessionId": "plan-sess-1", "update": update},
		})
	}
	readMsg := func() (map[string]any, bool) {
		for in.Scan() {
			line := strings.TrimSpace(in.Text())
			if line == "" {
				continue
			}
			var m map[string]any
			if json.Unmarshal([]byte(line), &m) == nil {
				return m, true
			}
		}
		return nil, false
	}
	waitResp := func(wantID int) map[string]any {
		for {
			m, ok := readMsg()
			if !ok {
				return nil
			}
			if id, ok := m["id"].(float64); ok && int(id) == wantID {
				return m
			}
		}
	}

	configOptions := []map[string]any{{
		"id": "model", "name": "Model", "category": "model", "type": "select", "currentValue": "glm-test",
		"options": []map[string]any{{"value": "glm-test", "name": "GLM Test"}},
	}}

	for {
		req, ok := readMsg()
		if !ok {
			return
		}
		id, hasID := req["id"]
		if !hasID {
			continue
		}
		method, _ := req["method"].(string)
		switch method {
		case "initialize":
			b, _ := json.Marshal(req["params"])
			_ = os.WriteFile(filepath.Join(dir, "initialize.json"), b, 0o600)
			reply(id, map[string]any{
				"protocolVersion":   1,
				"agentCapabilities": map[string]any{"loadSession": false},
				"agentInfo":         map[string]any{"name": "fake-acp", "version": "1.0"},
			})
		case "session/new":
			b, _ := json.Marshal(req["params"])
			_ = os.WriteFile(filepath.Join(dir, "session_new.json"), b, 0o600)
			reply(id, map[string]any{
				"sessionId":     "plan-sess-1",
				"modes":         map[string]any{"currentModeId": "default", "availableModes": []map[string]any{{"id": "default", "name": "Default"}}},
				"configOptions": configOptions,
			})
		case "session/set_config_option":
			b, _ := json.Marshal(req["params"])
			_ = os.WriteFile(filepath.Join(dir, "set_config.json"), b, 0o600)
			reply(id, map[string]any{"configOptions": configOptions})
		case "session/prompt":
			b, _ := json.Marshal(req["params"])
			_ = os.WriteFile(filepath.Join(dir, "prompt.json"), b, 0o600)
			handleFakePlanPrompt(dir, mode, id, send, reply, note, waitResp)
		default:
			send(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": -32601, "message": "Method not found"}})
		}
	}
}
