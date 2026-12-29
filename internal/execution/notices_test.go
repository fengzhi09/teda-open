package execution

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"teda/internal/runmodel"
	"testing"
	"time"
)

func TestExecutePlanAdvertisesNoticesAndIsolatesWarningFromJSON(t *testing.T) {
	stateDir := t.TempDir()
	dockerBin := makeFakeDockerNoticeWrapper(t, stateDir)
	ex, err := New(Config{DockerBinary: dockerBin})
	if err != nil {
		t.Fatal(err)
	}

	obs := &noticeTestObserver{}
	spec := runmodel.RunSpec{
		Task: "task-notice", Run: "r-notice-1", Attempt: 1, Command: "cmd-notice", GrantEpoch: 1, Baseline: "base-1",
		Spec: runmodel.TaskSpec{
			Goal:     "Update stock.js",
			GoalMode: runmodel.GoalHost,
			Deadline: 30 * time.Second,
			Runtime: runmodel.RuntimeProfile{
				Ref: "l2-acp", Digest: "sha256:rt", Image: "node@sha256:0000000000000000000000000000000000000000000000000000000000000000", Argv: []string{"fake-codex", "acp"}, Model: "codex-test",
			},
			Workspace: runmodel.WorkspaceGrant{Root: t.TempDir()},
			Verification: runmodel.VerifierProfile{
				Ref: "v1", Digest: "vd1", Argv: []string{"true"}, AllowedPaths: []string{"stock.js"},
			},
		},
	}

	out, err := ex.ExecutePlan(context.Background(), spec, "PLAN_SYSTEM coding.plan@1", `{"goal":"stock"}`, obs)
	if err != nil {
		t.Fatalf("ExecutePlan 返回错误: %v (outcome=%+v)", err, out)
	}
	if out.Status != runmodel.StatusClaimedComplete || out.EndReason != "end_turn" {
		t.Fatalf("ExecutePlan outcome = %+v，期望 claimed_complete/end_turn", out)
	}
	if strings.Contains(out.Detail, "sdk_warnings=") {
		t.Fatalf("notice 通知应被 SDK 正常解码，不应产生 sdk_warnings: %s", out.Detail)
	}

	initRaw, err := os.ReadFile(filepath.Join(stateDir, "initialize.json"))
	if err != nil {
		t.Fatalf("读取 initialize.json 失败: %v", err)
	}
	var initParams map[string]any
	if err := json.Unmarshal(initRaw, &initParams); err != nil {
		t.Fatalf("解析 initialize.json 失败: %v", err)
	}
	caps, _ := initParams["clientCapabilities"].(map[string]any)
	assertNoticeCapability(t, caps)
	if _, hasSubagents := caps["subagents"]; hasSubagents {
		t.Fatalf("规划握手不应声明 subagents: %s", initRaw)
	}

	var assistant strings.Builder
	for _, ev := range obs.snapshot() {
		if ev.Kind == runmodel.EventAssistantText {
			assistant.WriteString(ev.Text)
		}
		if ev.Kind == runmodel.EventNativeSubagent && strings.Contains(ev.Text, "Warning") {
			t.Fatalf("根会话 warning notice 不应被投射为子代理事件: %+v", ev)
		}
	}

	const wantJSON = `{"prompt_version":"coding.plan@1","summary":"Update stock threshold","target_files":["stock.js"],"steps":[{"id":"s1","summary":"Edit stock.js","target_files":["stock.js"],"verification":"Run tests"}]}`
	got := assistant.String()
	if got != wantJSON {
		t.Fatalf("EventAssistantText 拼接结果被污染:\ngot:  %q\nwant: %q", got, wantJSON)
	}
	// 严格 JSON 解析：不得依赖截取或跳过前缀。
	var decoded struct {
		PromptVersion string   `json:"prompt_version"`
		Summary       string   `json:"summary"`
		TargetFiles   []string `json:"target_files"`
	}
	if err := json.Unmarshal([]byte(got), &decoded); err != nil {
		t.Fatalf("严格 JSON 解析失败: %v (raw=%q)", err, got)
	}
	if decoded.PromptVersion != "coding.plan@1" || len(decoded.TargetFiles) != 1 || decoded.TargetFiles[0] != "stock.js" {
		t.Fatalf("解码后的规划内容异常: %+v", decoded)
	}
}

func assertNoticeCapability(t *testing.T, caps map[string]any) {
	t.Helper()
	sess, ok := caps["session"].(map[string]any)
	if !ok || sess == nil {
		t.Fatalf("clientCapabilities 缺少 session 对象: %#v", caps)
	}
	notices, ok := sess["notices"].(map[string]any)
	if !ok || notices == nil || len(notices) != 0 {
		t.Fatalf("clientCapabilities.session.notices 应为 {}，实际=%#v", sess["notices"])
	}
}

func makeFakeDockerNoticeWrapper(t *testing.T, stateDir string) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	wrapper := filepath.Join(t.TempDir(), "fake-docker-notice")
	script := fmt.Sprintf("#!/bin/sh\nexport TEDA_FAKE_DOCKER_NOTICE=1\nexport TEDA_FAKE_DOCKER_NOTICE_DIR=%q\nexec %q -test.run=^TestHelperFakeDockerNotice$ -- \"$@\"\n",
		stateDir, exe)
	if err := os.WriteFile(wrapper, []byte(script), 0o755); err != nil {
		t.Fatalf("写假 docker 脚本失败: %v", err)
	}
	return wrapper
}

type noticeTestObserver struct {
	mu     sync.Mutex
	events []runmodel.ProgressEvent
}

func (o *noticeTestObserver) Emit(ev runmodel.ProgressEvent) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.events = append(o.events, ev)
	return nil
}

func (o *noticeTestObserver) Permission(context.Context, runmodel.PermissionRequest) (runmodel.PermissionDecision, error) {
	return runmodel.PermissionDecision{Allow: false}, nil
}

func (o *noticeTestObserver) snapshot() []runmodel.ProgressEvent {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]runmodel.ProgressEvent(nil), o.events...)
}

func TestHelperFakeDockerNotice(t *testing.T) {
	if os.Getenv("TEDA_FAKE_DOCKER_NOTICE") != "1" {
		return
	}
	dir := os.Getenv("TEDA_FAKE_DOCKER_NOTICE_DIR")
	args := noticeDockerArgs(os.Args)

	if len(args) >= 3 && args[0] == "container" && args[1] == "inspect" {
		stateFile := filepath.Join(dir, "container_"+args[2]+".json")
		data, err := os.ReadFile(stateFile)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error: No such object: %s\n", args[2])
			os.Exit(1)
		}
		_, _ = os.Stdout.Write(data)
		os.Exit(0)
	}
	if len(args) >= 3 && args[0] == "rm" && args[1] == "-f" {
		_ = os.Remove(filepath.Join(dir, "container_"+args[2]+".json"))
		os.Exit(0)
	}
	if len(args) >= 1 && args[0] == "run" {
		name, labels := noticeDockerRunMeta(args)
		stateFile := filepath.Join(dir, "container_"+name+".json")
		running, _ := json.Marshal([]map[string]any{{
			"Name":   "/" + name,
			"Config": map[string]any{"Labels": labels},
			"State":  map[string]any{"Status": "running", "Running": true, "ExitCode": 0},
		}})
		_ = os.WriteFile(stateFile, running, 0o600)
		runFakeCodexNoticePeer(dir)
		exited, _ := json.Marshal([]map[string]any{{
			"Name":   "/" + name,
			"Config": map[string]any{"Labels": labels},
			"State":  map[string]any{"Status": "exited", "Running": false, "ExitCode": 0},
		}})
		_ = os.WriteFile(stateFile, exited, 0o600)
		os.Exit(0)
	}
	os.Exit(0)
}

func runFakeCodexNoticePeer(dir string) {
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
			"params":  map[string]any{"sessionId": "notice-sess-1", "update": update},
		})
	}

	configOptions := []map[string]any{{
		"id": "model", "name": "Model", "category": "model", "type": "select", "currentValue": "codex-test",
		"options": []map[string]any{{"value": "codex-test", "name": "Codex Test"}},
	}}
	supportsNotices := false

	for in.Scan() {
		line := strings.TrimSpace(in.Text())
		if line == "" {
			continue
		}
		var req map[string]any
		if json.Unmarshal([]byte(line), &req) != nil {
			continue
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
			supportsNotices = peerClientSupportsNotices(req["params"])
			reply(id, map[string]any{
				"protocolVersion":   1,
				"agentCapabilities": map[string]any{"loadSession": false},
				"agentInfo":         map[string]any{"name": "fake-codex-acp", "version": "1.0"},
			})
		case "session/new":
			if supportsNotices {
				// 覆盖 root 发布前到达的预缓冲 notice 路径。
				note(map[string]any{
					"sessionUpdate": "notice",
					"severity":      "warning",
					"title":         "Pre-root startup warning",
				})
			}
			reply(id, map[string]any{
				"sessionId":     "notice-sess-1",
				"modes":         map[string]any{"currentModeId": "default", "availableModes": []map[string]any{{"id": "default", "name": "Default"}}},
				"configOptions": configOptions,
			})
		case "session/set_config_option":
			reply(id, map[string]any{"configOptions": configOptions})
		case "session/prompt":
			// 复现 codex-acp.mjs 第 40299 / 41237 行语义：
			// 仅当客户端声明 clientCapabilities.session.notices 对象时发送独立 notice，
			// 否则降级为以 "Warning: " 开头的 agent_message_chunk。
			if supportsNotices {
				note(map[string]any{
					"sessionUpdate": "notice",
					"severity":      "warning",
					"title":         "Codex runtime warning without description",
				})
				note(map[string]any{
					"sessionUpdate": "notice",
					"severity":      "warning",
					"title":         "Deprecated configuration",
					"description":   "feature flag will be removed",
				})
			} else {
				note(map[string]any{
					"sessionUpdate": "agent_message_chunk",
					"content":       map[string]any{"type": "text", "text": "Warning: Codex runtime warning\n\n"},
				})
			}
			chunks := []string{
				`{"prompt_version":"coding.plan@1",`,
				`"summary":"Update stock threshold",`,
				`"target_files":["stock.js"],`,
				`"steps":[{"id":"s1","summary":"Edit stock.js","target_files":["stock.js"],"verification":"Run tests"}]}`,
			}
			for _, chunk := range chunks {
				note(map[string]any{
					"sessionUpdate": "agent_message_chunk",
					"content":       map[string]any{"type": "text", "text": chunk},
				})
			}
			if supportsNotices {
				note(map[string]any{
					"sessionUpdate": "notice",
					"severity":      "info",
					"title":         "Post-answer info notice",
				})
			}
			reply(id, map[string]any{"stopReason": "end_turn"})
		default:
			send(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": -32601, "message": "Method not found"}})
		}
	}
}

func noticeDockerArgs(argv []string) []string {
	for i, a := range argv {
		if a == "--" {
			return argv[i+1:]
		}
	}
	return nil
}

func noticeDockerRunMeta(args []string) (string, map[string]string) {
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
				if k, v, ok := strings.Cut(args[i+1], "="); ok {
					labels[k] = v
				}
				i++
			}
		}
	}
	return name, labels
}

func peerClientSupportsNotices(params any) bool {
	p, _ := params.(map[string]any)
	caps, _ := p["clientCapabilities"].(map[string]any)
	sess, _ := caps["session"].(map[string]any)
	notices, ok := sess["notices"].(map[string]any)
	return ok && notices != nil
}
