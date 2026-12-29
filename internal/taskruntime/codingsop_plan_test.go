package taskruntime

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"teda/internal/execution"
	"teda/internal/runmodel"
	"testing"
	"time"
)

// 编译期验证真实 Docker execution.Executor 显式实现 taskruntime 的规划扩展接口。
var _ codingPlanExecutor = (*execution.Executor)(nil)

func makeFakeDockerSOPWrapper(t *testing.T, stateDir string) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	wrapper := filepath.Join(t.TempDir(), "fake-docker-sop")
	script := fmt.Sprintf(`#!/bin/sh
STATE_DIR=%q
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
  rm -f "$STATE_DIR/container_$3.json"
  exit 0
fi
export TEDA_FAKE_DOCKER_SOP=1
export TEDA_FAKE_DOCKER_SOP_DIR="$STATE_DIR"
exec %q -test.run=^TestHelperFakeDockerSOP$ -- "$@"
`, stateDir, exe)
	if err := os.WriteFile(wrapper, []byte(script), 0o755); err != nil {
		t.Fatalf("write wrapper: %v", err)
	}
	return wrapper
}

func TestCodingSOP_PlanViaRealExecutionExecutorEndToEnd(t *testing.T) {
	sourceDir, roDir, checksDir := setupSyntheticRepo(t, sopStockBaseline)
	ver := newRealStoreVerifier(t)
	dockerState := t.TempDir()
	ex, err := execution.New(execution.Config{
		DockerBinary: makeFakeDockerSOPWrapper(t, dockerState),
	})
	if err != nil {
		t.Fatalf("execution.New: %v", err)
	}

	// 不注入 hostCfg.PlanModel，也不填 PlanJSON，复现看板后台组装的真实 CodingSOPSpec。
	rt := newCodingTestRuntime(t, ex, ver, nil, 5*time.Second)
	spec := codingSOPTaskSpec(sourceDir, roDir, checksDir, &runmodel.CodingSOPSpec{
		Enabled:      true,
		GoalID:       "goal-e2e-plan",
		GoalRevision: "goal-e2e-plan-r1",
		AllowedPaths: []string{"stock.js"},
		Rules:        []runmodel.CodingRule{{ID: "r1", Source: "repo", Text: "只改 stock.js"}},
	})
	submitted, err := rt.Submit(context.Background(), "cmd-real-plan-e2e", spec)
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}

	// 等待人工审批（此时规划已结束，且规划容器与临时目录已清理，实施容器尚未启动）。
	view, perm := waitPendingPermission(t, rt, submitted.ID)
	if !strings.HasPrefix(perm.Ref, "codingsop-approve-") {
		t.Fatalf("expected approval permission ref, got %q (all pending=%+v)", perm.Ref, view.Pending)
	}
	if len(view.Pending) != 1 {
		t.Fatalf("planning permission denial must not enqueue pending permissions; got %+v", view.Pending)
	}

	// 验证规划阶段：空临时工作目录、无 /input、规划容器已清除、临时目录已删除、纯规划 prompt、权限已拒绝。
	var planMeta struct {
		Container    string `json:"container"`
		WorkspaceSrc string `json:"workspace_src"`
		WSEmpty      bool   `json:"ws_empty"`
		HasInput     bool   `json:"has_input"`
	}
	metaRaw, err := os.ReadFile(filepath.Join(dockerState, "run_1_meta.json"))
	if err != nil {
		t.Fatalf("read run_1_meta.json: %v", err)
	}
	if err := json.Unmarshal(metaRaw, &planMeta); err != nil {
		t.Fatal(err)
	}
	if !planMeta.WSEmpty || planMeta.HasInput {
		t.Fatalf("plan must use empty workspace without /input mounts: %+v", planMeta)
	}
	if planMeta.WorkspaceSrc == sourceDir || strings.Contains(planMeta.WorkspaceSrc, ver.root) {
		t.Fatalf("plan mounted real project or task workspace: %s", planMeta.WorkspaceSrc)
	}
	if _, err := os.Stat(planMeta.WorkspaceSrc); !os.IsNotExist(err) {
		t.Fatalf("empty plan temp dir must be cleaned up before approval: %s", planMeta.WorkspaceSrc)
	}
	if _, err := os.Stat(filepath.Join(dockerState, "container_"+planMeta.Container+".json")); !os.IsNotExist(err) {
		t.Fatalf("plan container must be removed before approval/implement")
	}
	planPromptRaw, _ := os.ReadFile(filepath.Join(dockerState, "run_1_prompt.json"))
	if !strings.Contains(string(planPromptRaw), "coding.plan@1") || !strings.Contains(string(planPromptRaw), "coding-rules.md") {
		t.Fatalf("plan prompt missing rendered system/user: %s", planPromptRaw)
	}
	if strings.Contains(string(planPromptRaw), "Write only inside /workspace") {
		t.Fatalf("plan prompt must not contain coding buildPrompt instructions: %s", planPromptRaw)
	}
	permAnsRaw, _ := os.ReadFile(filepath.Join(dockerState, "plan_perm_answer.json"))
	if !strings.Contains(string(permAnsRaw), `"optionId":"no"`) {
		t.Fatalf("plan permission request was not rejected: %s", permAnsRaw)
	}

	// 原审批流程通过后才进入实施与三项独立验收。
	if _, err := rt.Respond(context.Background(), "cmd-real-plan-approve", submitted.ID, view.Revision, runmodel.PermissionDecision{
		Run:        perm.Run,
		GrantEpoch: perm.GrantEpoch,
		Command:    runmodel.CommandID(perm.Ref),
		Allow:      true,
	}); err != nil {
		t.Fatalf("Respond approve: %v", err)
	}
	done := waitStageNotActive(t, rt, submitted.ID)
	if done.Stage != StageSucceeded {
		t.Fatalf("want succeeded, got %s (failure=%+v sop=%+v)", done.Stage, done.Failure, done.CodingSOP)
	}
	if done.CodingSOP == nil || !done.CodingSOP.Deliverable || len(done.CodingSOP.Nodes) != 13 {
		t.Fatalf("unexpected CodingSOP summary: %+v", done.CodingSOP)
	}
	// 确认只发生了 1 次规划 + 1 次实施，规划成功后未再调用规划模型。
	runCountRaw, _ := os.ReadFile(filepath.Join(dockerState, "run_count"))
	lines := strings.Split(strings.TrimSpace(string(runCountRaw)), "\n")
	if len(lines) != 2 {
		t.Fatalf("want exactly 2 container runs (1 plan + 1 implement), got %d:\n%s", len(lines), runCountRaw)
	}
	implPromptRaw, _ := os.ReadFile(filepath.Join(dockerState, "run_2_prompt.json"))
	if !strings.Contains(string(implPromptRaw), "Write only inside /workspace") || !strings.Contains(string(implPromptRaw), "[TEDA Coding SOP Approved Context]") {
		t.Fatalf("implement prompt missing coding instructions/approved context: %s", implPromptRaw)
	}
	origStock, _ := os.ReadFile(filepath.Join(sourceDir, "stock.js"))
	if string(origStock) != sopStockBaseline {
		t.Fatalf("source repo mutated: %q", string(origStock))
	}
}

// planCapableFakeExecutor 显式实现 codingPlanExecutor，用于无 Docker 行为测试。
type planCapableFakeExecutor struct {
	fakeExecutor
	planMu    sync.Mutex
	planCalls int
	onPlan    func(ctx context.Context, spec runmodel.RunSpec, sys, user string, obs runmodel.Observer) (runmodel.ExecutionOutcome, error)
}

func (f *planCapableFakeExecutor) ExecutePlan(ctx context.Context, spec runmodel.RunSpec, sys, user string, obs runmodel.Observer) (runmodel.ExecutionOutcome, error) {
	f.planMu.Lock()
	f.planCalls++
	fn := f.onPlan
	f.planMu.Unlock()
	if fn != nil {
		return fn(ctx, spec, sys, user, obs)
	}
	return runmodel.ExecutionOutcome{
		Identity:  runmodel.RunIdentity{Task: spec.Task, Run: spec.Run, GrantEpoch: spec.GrantEpoch, Container: ContainerPrefix + string(spec.Run)},
		Status:    runmodel.StatusClaimedComplete,
		EndReason: "end_turn",
	}, nil
}

func (f *planCapableFakeExecutor) planCount() int {
	f.planMu.Lock()
	defer f.planMu.Unlock()
	return f.planCalls
}

func TestHelperFakeDockerSOP(t *testing.T) {
	if os.Getenv("TEDA_FAKE_DOCKER_SOP") != "1" {
		return
	}
	dir := os.Getenv("TEDA_FAKE_DOCKER_SOP_DIR")
	args := sopHelperArgs(os.Args)
	if len(args) == 0 || args[0] != "run" {
		os.Exit(0)
	}
	name, labels, wsSrc, hasInput := sopParseDockerRun(args)
	countFile := filepath.Join(dir, "run_count")
	runIdx := 1
	if raw, err := os.ReadFile(countFile); err == nil {
		runIdx = len(strings.Split(strings.TrimSpace(string(raw)), "\n")) + 1
	}
	f, _ := os.OpenFile(countFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if f != nil {
		_, _ = fmt.Fprintf(f, "run-%d:%s:ws=%s:has_input=%t\n", runIdx, name, wsSrc, hasInput)
		_ = f.Close()
	}

	entries, _ := os.ReadDir(wsSrc)
	meta, _ := json.Marshal(map[string]any{
		"run_index":     runIdx,
		"container":     name,
		"workspace_src": wsSrc,
		"ws_empty":      len(entries) == 0,
		"has_input":     hasInput,
	})
	_ = os.WriteFile(filepath.Join(dir, fmt.Sprintf("run_%d_meta.json", runIdx)), meta, 0o600)

	stateFile := filepath.Join(dir, "container_"+name+".json")
	writeState := func(running bool, status string) {
		b, _ := json.Marshal([]map[string]any{{
			"Name":   "/" + name,
			"Config": map[string]any{"Labels": labels},
			"State":  map[string]any{"Status": status, "Running": running, "ExitCode": 0},
		}})
		_ = os.WriteFile(stateFile, b, 0o600)
	}
	writeState(true, "running")
	sopRunFakeACP(dir, runIdx, wsSrc)
	writeState(false, "exited")
	os.Exit(0)
}

func sopParseDockerRun(args []string) (name string, labels map[string]string, wsSrc string, hasInput bool) {
	labels = map[string]string{}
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
		case "--mount":
			if i+1 < len(args) {
				m := args[i+1]
				if strings.Contains(m, "dst=/input/") {
					hasInput = true
				}
				if strings.Contains(m, "dst=/workspace") {
					for _, part := range strings.Split(m, ",") {
						if v, ok := strings.CutPrefix(part, "src="); ok {
							wsSrc = v
						}
					}
				}
				i++
			}
		}
	}
	return name, labels, wsSrc, hasInput
}

func sopRunFakeACP(dir string, runIdx int, wsSrc string) {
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
			"params":  map[string]any{"sessionId": fmt.Sprintf("sess-%d", runIdx), "update": update},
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
			reply(id, map[string]any{
				"protocolVersion":   1,
				"agentCapabilities": map[string]any{"loadSession": false},
				"agentInfo":         map[string]any{"name": "fake-sop-acp", "version": "1.0"},
			})
		case "session/new":
			reply(id, map[string]any{
				"sessionId": fmt.Sprintf("sess-%d", runIdx),
				"modes":     map[string]any{"currentModeId": "default", "availableModes": []map[string]any{{"id": "default", "name": "Default"}}},
			})
		case "session/prompt":
			pb, _ := json.Marshal(req["params"])
			_ = os.WriteFile(filepath.Join(dir, fmt.Sprintf("run_%d_prompt.json", runIdx)), pb, 0o600)
			if runIdx == 1 {
				// 规划回合：发起一次权限请求（必须被直接拒绝），混入 thought/tool 通知，分片输出纯 JSON 计划。
				send(map[string]any{
					"jsonrpc": "2.0", "id": 701, "method": "session/request_permission",
					"params": map[string]any{
						"sessionId": fmt.Sprintf("sess-%d", runIdx),
						"options": []map[string]any{
							{"optionId": "yes", "name": "Allow", "kind": "allow_once"},
							{"optionId": "no", "name": "Reject", "kind": "reject_once"},
						},
						"toolCall": map[string]any{"toolCallId": "plan-tool-1", "kind": "execute", "title": "read workspace"},
					},
				})
				permAns := waitResp(701)
				ab, _ := json.Marshal(permAns)
				_ = os.WriteFile(filepath.Join(dir, "plan_perm_answer.json"), ab, 0o600)
				note(map[string]any{"sessionUpdate": "agent_thought_chunk", "content": map[string]any{"type": "text", "text": "INTERNAL PLAN THOUGHT"}})
				note(map[string]any{"sessionUpdate": "tool_call", "toolCallId": "plan-tool-1", "kind": "execute", "title": "ignored", "status": "pending"})
				mid := len(sopValidPlanJSON) / 2
				note(map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": sopValidPlanJSON[:mid]}})
				note(map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": sopValidPlanJSON[mid:]}})
				reply(id, map[string]any{"stopReason": "end_turn"})
			} else {
				// 实施回合：在私有执行副本写入修复后的 stock.js。
				_ = os.WriteFile(filepath.Join(wsSrc, "stock.js"), []byte(sopStockFixed), 0o600)
				note(map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": "implemented stock.js fix"}})
				reply(id, map[string]any{"stopReason": "end_turn"})
			}
		default:
			send(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": -32601, "message": "Method not found"}})
		}
	}
}

func sopHelperArgs(argv []string) []string {
	for i, a := range argv {
		if a == "--" {
			return argv[i+1:]
		}
	}
	return nil
}
