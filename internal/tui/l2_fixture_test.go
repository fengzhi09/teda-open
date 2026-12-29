package tui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"teda/internal/runmodel"
	"teda/internal/sessioncatalog"
	"teda/internal/verification"
)

const fixtureSource = "// 合成夹具：原始版本在任何库存下都原样输出。\nfunction stockMessage(stock) {\n  return \"库存: \" + stock;\n}\n" +
	"if (require.main === module) {\n  const n = parseInt(process.argv[2] || \"5\", 10);\n  process.stdout.write(stockMessage(n) + \"\\n\");\n}\nmodule.exports = { stockMessage };\n"

const fixtureFixed = "function stockMessage(stock) {\n  if (stock === 4) {\n    return \"库存紧张\";\n  }\n  return \"库存: \" + stock;\n}\n" +
	"if (require.main === module) {\n  const n = parseInt(process.argv[2] || \"5\", 10);\n  process.stdout.write(stockMessage(n) + \"\\n\");\n}\nmodule.exports = { stockMessage };\n"

// fixtureRun 是一次 Execute 的真实寿命；Stop 只在它真正返回后才确认停止。
type fixtureRun struct {
	cancel context.CancelFunc
	done   chan struct{}
}

// fakeExecutor 按 goal 里的关键词选择脚本，不调用模型、凭据或容器。
//
//	含 REJECT：先请求权限，被拒后不写文件并等待取消。
//	含 SURVIVE：启动后一直运行，直到取消；用于验证界面退出后后台继续。
//	其它：请求权限，允许后写入部分代码并等待暂停；从检查点继续的新 run 完成并交独立验收。
type fakeExecutor struct {
	mu        sync.Mutex
	runs      map[runmodel.RunID]*fixtureRun
	baselines map[runmodel.RunID]runmodel.ArtifactID
	resumed   []string
	stops     atomic.Int32
}

func (f *fakeExecutor) Execute(ctx context.Context, spec runmodel.RunSpec, obs runmodel.Observer) (runmodel.ExecutionOutcome, error) {
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	f.mu.Lock()
	f.runs[spec.Run] = &fixtureRun{cancel: cancel, done: done}
	f.baselines[spec.Run] = spec.Baseline
	f.mu.Unlock()
	defer func() { close(done) }()
	out := runmodel.ExecutionOutcome{Identity: runmodel.RunIdentity{Task: spec.Task, Run: spec.Run, GrantEpoch: spec.GrantEpoch,
		Container: "fixture-" + string(spec.Run)}, Status: runmodel.StatusClaimedComplete, EndReason: "end_turn"}
	stopped := func(reason string) runmodel.ExecutionOutcome {
		out.Status, out.EndReason = runmodel.StatusStopped, reason
		return out
	}
	if err := obs.Emit(runmodel.ProgressEvent{Run: spec.Run, Kind: runmodel.EventRunStarted, Text: "fixture executor started (no model, no container)"}); err != nil {
		return stopped("observer rejected"), nil
	}
	if spec.Checkpoint.ID != "" {
		if err := f.resumedRun(ctx, spec, obs); err != nil {
			out.Status, out.EndReason = runmodel.StatusFailed, "checkpoint content not restored"
			return out, nil
		}
		return out, nil
	}
	goal := strings.ToUpper(spec.Spec.Goal)
	if strings.Contains(goal, "SURVIVE") {
		_ = obs.Emit(runmodel.ProgressEvent{Run: spec.Run, Kind: runmodel.EventAssistantText, Text: "fixture: running until canceled"})
		<-runCtx.Done()
		return stopped("stop"), nil
	}
	decision, err := obs.Permission(runCtx, runmodel.PermissionRequest{Run: spec.Run, GrantEpoch: spec.GrantEpoch,
		Command: runmodel.CommandID("perm-" + string(spec.Run)), Argv: []string{"write", "stock.js"}, Purpose: "写入私有副本 stock.js"})
	if err != nil || !decision.Allow || !decision.Matches(runmodel.PermissionRequest{Run: spec.Run, GrantEpoch: spec.GrantEpoch, Command: runmodel.CommandID("perm-" + string(spec.Run))}) {
		_ = obs.Emit(runmodel.ProgressEvent{Run: spec.Run, Kind: runmodel.EventAssistantText, Text: "fixture: permission rejected, no file written, waiting for cancel"})
		<-runCtx.Done()
		return stopped("permission"), nil
	}
	if err := os.WriteFile(filepath.Join(spec.Spec.Workspace.Root, "stock.js"), []byte(fixtureFixed), 0o600); err != nil {
		return stopped("write failed"), nil
	}
	if err := obs.Emit(runmodel.ProgressEvent{Run: spec.Run, Kind: runmodel.EventCommandFinished, Command: decision.Command, ExitCode: 0,
		Text: "fixture: wrote partial stock.js into private copy"}); err != nil {
		return stopped("observer rejected"), nil
	}
	<-runCtx.Done()
	return stopped("stop"), nil
}

// resumedRun 核对内核交来的检查点确实恢复了原基线与部分文件。
func (f *fakeExecutor) resumedRun(ctx context.Context, spec runmodel.RunSpec, obs runmodel.Observer) error {
	f.mu.Lock()
	original := f.baselines[runmodel.RunID(spec.Checkpoint.Run)]
	f.mu.Unlock()
	body, err := os.ReadFile(filepath.Join(spec.Spec.Workspace.Root, "stock.js"))
	if err != nil || string(body) != fixtureFixed {
		return fmt.Errorf("checkpoint did not restore partial file: %v", err)
	}
	if original != "" && original != spec.Baseline {
		return fmt.Errorf("baseline %s differs from original %s", spec.Baseline, original)
	}
	note := fmt.Sprintf("fixture: resumed from checkpoint %s with baseline %s; partial file restored", spec.Checkpoint.ID, spec.Baseline)
	f.mu.Lock()
	f.resumed = append(f.resumed, note)
	f.mu.Unlock()
	return obs.Emit(runmodel.ProgressEvent{Run: spec.Run, Kind: runmodel.EventAssistantText, Text: note})
}

func (f *fakeExecutor) Stop(ctx context.Context, id runmodel.RunIdentity) (runmodel.StopReceipt, error) {
	f.stops.Add(1)
	f.mu.Lock()
	run := f.runs[id.Run]
	f.mu.Unlock()
	receipt := runmodel.StopReceipt{Identity: id, At: time.Now()}
	if run == nil {
		receipt.Reason = "no such run in fixture"
		return receipt, nil
	}
	run.cancel()
	select {
	case <-run.done:
		receipt.Stopped = true
	case <-ctx.Done():
		receipt.Reason = "fixture executor did not return before stop deadline"
	}
	return receipt, nil
}

func (f *fakeExecutor) Reconcile(_ context.Context, id runmodel.RunIdentity) (runmodel.Observation, error) {
	f.mu.Lock()
	run := f.runs[id.Run]
	f.mu.Unlock()
	if run != nil {
		select {
		case <-run.done:
			return runmodel.Observation{Identity: id, State: runmodel.ObservedTerminated}, nil
		default:
			return runmodel.Observation{Identity: id, State: runmodel.ObservedRunning}, nil
		}
	}
	return runmodel.Observation{Identity: id, State: runmodel.ObservedMissing}, nil
}

// fixedCheck 是 fixture 的独立固定验收：冻结用真 Store，四项库存检查在宿主以 node 运行候选，
// 不使用 Docker，也不读取 L2 的自报结果。node 不可用时给 inconclusive，不当通过。
type fixedCheck struct {
	store *verification.Store
	root  string
}

func (c fixedCheck) Freeze(ctx context.Context, spec runmodel.RunSpec) (runmodel.Candidate, error) {
	return c.store.Freeze(ctx, spec)
}

func (c fixedCheck) Checkpoint(ctx context.Context, spec runmodel.RunSpec) (runmodel.Checkpoint, error) {
	return c.store.Checkpoint(ctx, spec)
}

func (c fixedCheck) Check(ctx context.Context, spec runmodel.RunSpec, cand runmodel.Candidate) (runmodel.VerificationResult, error) {
	res := runmodel.VerificationResult{Candidate: cand.ID, Run: spec.Run, VerifierDigest: spec.Spec.Verification.Digest, Report: "report/" + string(cand.ID)}
	if !cand.BelongsTo(spec) {
		res.Verdict, res.Reason = runmodel.VerdictRejected, "candidate does not belong to run"
		return res, nil
	}
	candidateDir := filepath.Join(c.root, "tasks", string(spec.Task), string(spec.Run), "candidate")
	cases := [][2]any{}
	verdict, reason := runmodel.VerdictVerified, ""
	for _, n := range []int{4, 5, 1, 9} {
		cmdCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		raw, err := exec.CommandContext(cmdCtx, "node", filepath.Join(candidateDir, "stock.js"), fmt.Sprint(n)).Output()
		cancel()
		out := strings.TrimSpace(string(raw))
		observed := "error"
		if err == nil && strings.Contains(out, "库存紧张") {
			observed = "low"
		} else if err == nil && strings.Contains(out, fmt.Sprintf("库存: %d", n)) {
			observed = "ok"
		}
		want := "ok"
		if n == 4 {
			want = "low"
		}
		cases = append(cases, [2]any{n, observed})
		if observed != want {
			verdict = runmodel.VerdictRejected
		}
		if err != nil && cmdExitCode(err) < 0 {
			verdict, reason = runmodel.VerdictInconclusive, "fixture host node unavailable: "+err.Error()
		}
	}
	stdout, _ := json.Marshal(struct {
		OK    bool     `json:"ok"`
		Cases [][2]any `json:"cases"`
	}{OK: verdict == runmodel.VerdictVerified, Cases: cases})
	rep := fixtureReport{Candidate: cand.ID, Run: spec.Run, Baseline: spec.Baseline, TreeDigest: cand.TreeDigest,
		PatchDigest: cand.PatchDigest, VerifierDigest: res.VerifierDigest, Image: "fixture-no-container",
		ChangedPaths: []string{"stock.js"}, ScopeOK: true, Verdict: verdict, Reason: reason, At: time.Now().UTC(),
		Checks: []fixtureCheckResult{{Name: "default", Argv: []string{"node", "stock.js"}, ExitCode: 0,
			OK: verdict == runmodel.VerdictVerified, Stdout: string(stdout) + "\n"}}}
	raw, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		return res, err
	}
	artDir := filepath.Join(c.root, "tasks", string(spec.Task), "artifacts")
	if err := os.MkdirAll(artDir, 0o700); err != nil {
		return res, err
	}
	if err := os.WriteFile(filepath.Join(artDir, "report-"+string(cand.ID)+".json"), raw, 0o600); err != nil {
		return res, err
	}
	res.Reason = "fixture fixed check (FAKE: host node substitute, no Docker, no network isolation): " + string(stdout)
	return res, nil
}

// fixtureReport 与 verification.Store 的 report 结构逐字段相同，只为让驱动 oracle 读到真实层次。
type fixtureReport struct {
	Candidate      runmodel.ArtifactID  `json:"candidate"`
	Run            runmodel.RunID       `json:"run"`
	Baseline       runmodel.ArtifactID  `json:"baseline"`
	TreeDigest     string               `json:"tree_digest"`
	PatchDigest    string               `json:"patch_digest"`
	VerifierDigest string               `json:"verifier_digest"`
	Image          string               `json:"image"`
	ChangedPaths   []string             `json:"changed_paths"`
	ChecksDigest   string               `json:"checks_digest"`
	ScopeOK        bool                 `json:"scope_ok"`
	Checks         []fixtureCheckResult `json:"checks"`
	Verdict        runmodel.Verdict     `json:"verdict"`
	Reason         string               `json:"reason"`
	At             time.Time            `json:"at"`
}

type fixtureCheckResult struct {
	Name     string   `json:"name"`
	Argv     []string `json:"argv"`
	ExitCode int      `json:"exit_code"`
	OK       bool     `json:"ok"`
	Stdout   string   `json:"stdout"`
	Stderr   string   `json:"stderr"`
}

// cmdExitCode 报告命令是否因为找不到可执行文件而没有运行；此时返回 -1。
func cmdExitCode(err error) int {
	var exit interface{ ExitCode() int }
	if errors.As(err, &exit) {
		return exit.ExitCode()
	}
	return -1
}

// fixtureNoSources 让后台不扫描本机任何会话来源，fixture 保持封闭。
type fixtureNoSources struct{}

func (fixtureNoSources) Name() string { return "fixture-none" }
func (fixtureNoSources) Note() string { return "fixture 不提供会话来源" }
func (fixtureNoSources) List(context.Context, string) ([]sessioncatalog.Entry, error) {
	return nil, errors.New("fixture 没有会话来源")
}
