package taskruntime

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"teda/internal/codingsop"
	"teda/internal/patchtext"
	"teda/internal/runmodel"
	"teda/internal/verification"
)

const (
	sopStockBaseline = "function stockStatus(availableStock) {\n  return 'ok';\n}\nmodule.exports = { stockStatus };\n"
	sopStockFixed    = "function stockStatus(availableStock) {\n  if (availableStock < 5) {\n    return 'low';\n  }\n  return 'ok';\n}\nmodule.exports = { stockStatus };\n"
	sopStockPartial  = "function stockStatus(availableStock) {\n  // paused work in progress\n  return 'ok';\n}\nmodule.exports = { stockStatus };\n"
	sopStockBugEq4   = "function stockStatus(availableStock) {\n  if (availableStock === 4) {\n    return 'low';\n  }\n  return 'ok';\n}\nmodule.exports = { stockStatus };\n"

	sopValidPlanJSON = `{
  "prompt_version": "coding.plan@1",
  "summary": "Return low when availableStock < 5 in stock.js",
  "target_files": ["stock.js"],
  "steps": [
    {
      "id": "s1",
      "summary": "Update stockStatus threshold check in stock.js",
      "target_files": ["stock.js"],
      "verification": "Run isolated stock threshold checks"
    }
  ],
  "risks": ["Boundary check for 4 vs 5"],
  "public_api_changes": []
}`

	sopTamperedPlanJSON = `{
  "prompt_version": "coding.plan@1",
  "summary": "Attempt to edit unauthorized README.md",
  "target_files": ["stock.js", "README.md"],
  "steps": [
    {
      "id": "s1",
      "summary": "Edit stock.js and README.md",
      "target_files": ["stock.js", "README.md"],
      "verification": "Run checks"
    }
  ]
}`
)

// realStoreVerifier 复用真实的 verification.Store 做 Prepare/Freeze/Checkpoint，
// Check 仅在测试内读取已冻结的不可变 candidate/stock.js（不在主机执行不可信脚本），以在无 Docker 环境测试真实存储契约。
type realStoreVerifier struct {
	store          *verification.Store
	root           string
	mu             sync.Mutex
	freezeCalls    int
	checkCalls     int
	overrideFreeze func(spec runmodel.RunSpec, cand runmodel.Candidate) (runmodel.Candidate, error)
	overrideRes    func(spec runmodel.RunSpec, cand runmodel.Candidate, content string) (runmodel.VerificationResult, error)
}

func newRealStoreVerifier(t *testing.T) *realStoreVerifier {
	t.Helper()
	vroot := filepath.Join(t.TempDir(), "verify-store")
	if err := os.MkdirAll(vroot, 0o700); err != nil {
		t.Fatalf("mkdir verify root: %v", err)
	}
	st, err := verification.New(verification.Config{Root: vroot})
	if err != nil {
		t.Fatalf("verification.New: %v", err)
	}
	return &realStoreVerifier{store: st, root: vroot}
}

func (v *realStoreVerifier) Prepare(ctx context.Context, spec runmodel.RunSpec) (runmodel.Preparation, error) {
	return v.store.Prepare(ctx, spec)
}

func (v *realStoreVerifier) Freeze(ctx context.Context, spec runmodel.RunSpec) (runmodel.Candidate, error) {
	v.mu.Lock()
	v.freezeCalls++
	fn := v.overrideFreeze
	v.mu.Unlock()
	cand, err := v.store.Freeze(ctx, spec)
	if err != nil || fn == nil {
		return cand, err
	}
	return fn(spec, cand)
}

func (v *realStoreVerifier) Checkpoint(ctx context.Context, spec runmodel.RunSpec) (runmodel.Checkpoint, error) {
	return v.store.Checkpoint(ctx, spec)
}

func (v *realStoreVerifier) Check(_ context.Context, spec runmodel.RunSpec, cand runmodel.Candidate) (runmodel.VerificationResult, error) {
	v.mu.Lock()
	v.checkCalls++
	fn := v.overrideRes
	v.mu.Unlock()

	candStockPath := filepath.Join(v.root, "tasks", string(spec.Task), string(spec.Run), "candidate", "stock.js")
	raw, err := os.ReadFile(candStockPath)
	if err != nil {
		return runmodel.VerificationResult{
			Candidate:      cand.ID,
			Run:            spec.Run,
			VerifierDigest: spec.Spec.Verification.Digest,
			Verdict:        runmodel.VerdictInconclusive,
			Reason:         "read frozen candidate stock.js: " + err.Error(),
		}, nil
	}
	content := string(raw)
	if fn != nil {
		return fn(spec, cand, content)
	}
	if strings.Contains(content, "availableStock < 5") && strings.Contains(content, "'low'") {
		return runmodel.VerificationResult{
			Candidate:      cand.ID,
			Run:            spec.Run,
			VerifierDigest: spec.Spec.Verification.Digest,
			Verdict:        runmodel.VerdictVerified,
			Report:         "report/" + string(cand.ID),
		}, nil
	}
	return runmodel.VerificationResult{
		Candidate:      cand.ID,
		Run:            spec.Run,
		VerifierDigest: spec.Spec.Verification.Digest,
		Verdict:        runmodel.VerdictRejected,
		Report:         "report/" + string(cand.ID),
		Reason:         "stock threshold behavior check failed on frozen candidate",
	}, nil
}

func (v *realStoreVerifier) counts() (freezes, checks int) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.freezeCalls, v.checkCalls
}

func setupSyntheticRepo(t *testing.T, stockBody string) (sourceDir, roDir, checksDir string) {
	t.Helper()
	base := t.TempDir()
	sourceDir = filepath.Join(base, "repo")
	roDir = filepath.Join(base, "rules")
	checksDir = filepath.Join(base, "checks")
	for _, d := range []string{sourceDir, roDir, checksDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	if err := os.WriteFile(filepath.Join(sourceDir, "stock.js"), []byte(stockBody), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sourceDir, "README.md"), []byte("# Stock Demo\nOnly edit stock.js.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(roDir, "coding-rules.md"), []byte("Keep stock.js minimal and side-effect free.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(checksDir, "test-stock.js"), []byte("// synthetic check descriptor\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return sourceDir, roDir, checksDir
}

func codingSOPTaskSpec(sourceDir, roDir, checksDir string, sop *runmodel.CodingSOPSpec) runmodel.TaskSpec {
	spec := runmodel.TaskSpec{
		Goal:     "库存小于 5 返回 low，其余返回 ok，只改 stock.js",
		GoalMode: runmodel.GoalHost,
		Deadline: 30 * time.Second,
		Workspace: runmodel.WorkspaceGrant{
			Root:     sourceDir,
			ReadOnly: []string{roDir},
		},
		Runtime: runmodel.RuntimeProfile{
			Ref:    "l2-synth",
			Image:  "node@sha256:115c0283a4266dd3efe6c0cd3841738842d8fd66fb8b4fd2eebbaee2ff7d27b8",
			Argv:   []string{"node"},
			Digest: "rt-digest-1",
		},
		Verification: runmodel.VerifierProfile{
			Ref:          "verify-stock-v1",
			Digest:       "ver-digest-stock-v1",
			Argv:         []string{"node", "/checks/test-stock.js"},
			ReadRoot:     checksDir,
			AllowedPaths: []string{"stock.js"},
		},
		CodingSOP: sop,
	}
	return spec
}

func waitPendingPermission(t *testing.T, rt *Runtime, taskID string) (TaskView, PermissionView) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		v, err := rt.Get(context.Background(), taskID)
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		for _, p := range v.Pending {
			if p.Decision == nil && p.Reason == "" {
				return v, p
			}
		}
		if v.Stage.Terminal() || v.Stage == StagePaused || v.Stage == StageReconciling {
			t.Fatalf("task reached %s before pending permission appeared (failure=%+v)", v.Stage, v.Failure)
		}
		time.Sleep(10 * time.Millisecond)
	}
	v, _ := rt.Get(context.Background(), taskID)
	t.Fatalf("timed out waiting for pending permission; stage=%s failure=%+v", v.Stage, v.Failure)
	return TaskView{}, PermissionView{}
}

func waitStageNotActive(t *testing.T, rt *Runtime, taskID string) TaskView {
	t.Helper()
	return waitStageNotActiveWithin(t, rt, taskID, 5*time.Second)
}

func waitStageNotActiveWithin(t *testing.T, rt *Runtime, taskID string, timeout time.Duration) TaskView {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		v, err := rt.Get(context.Background(), taskID)
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if v.Stage.Terminal() || v.Stage == StagePaused || v.Stage == StageReconciling {
			return v
		}
		time.Sleep(10 * time.Millisecond)
	}
	v, _ := rt.Get(context.Background(), taskID)
	t.Fatalf("timed out waiting for terminal/paused/reconciling; got %s (failure=%+v)", v.Stage, v.Failure)
	return v
}

func newCodingTestRuntime(t *testing.T, ex runmodel.Executor, ver *realStoreVerifier, sopCfg *CodingSOPConfig, permTimeout time.Duration) *Runtime {
	t.Helper()
	if permTimeout <= 0 {
		permTimeout = 2 * time.Second
	}
	rt, err := New(Config{
		Dir:               stateDir(t),
		Executor:          ex,
		Preparer:          ver,
		Verifier:          ver,
		PermissionTimeout: permTimeout,
		StopGrace:         500 * time.Millisecond,
		VerifyTimeout:     5 * time.Second,
		CodingSOP:         sopCfg,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = rt.Close(ctx)
	})
	return rt
}

func TestCodingSOP_EndToEndWithPermissionAndRealStore(t *testing.T) {
	sourceDir, roDir, checksDir := setupSyntheticRepo(t, sopStockBaseline)
	ver := newRealStoreVerifier(t)

	var seenExecSpec runmodel.RunSpec
	ex := &fakeExecutor{
		stopOK: true,
		onExecute: func(spec runmodel.RunSpec, obs runmodel.Observer) {
			seenExecSpec = spec
			_ = obs.Emit(runmodel.ProgressEvent{Run: spec.Run, Kind: runmodel.EventAssistantText, Text: "updating stock.js in private copy", At: time.Now()})
			if err := os.WriteFile(filepath.Join(spec.Spec.Workspace.Root, "stock.js"), []byte(sopStockFixed), 0o600); err != nil {
				t.Errorf("write private stock.js: %v", err)
			}
		},
	}

	var planCalled bool
	rt := newCodingTestRuntime(t, ex, ver, &CodingSOPConfig{
		PlanModel: func(_ context.Context, p codingsop.RenderedPrompt) (string, error) {
			planCalled = true
			if p.ID != codingsop.PlanPromptID || !strings.Contains(p.User, "coding-rules.md") {
				t.Errorf("unexpected plan prompt: id=%s", p.ID)
			}
			return sopValidPlanJSON, nil
		},
	}, 3*time.Second)

	spec := codingSOPTaskSpec(sourceDir, roDir, checksDir, &runmodel.CodingSOPSpec{
		Enabled:      true,
		GoalID:       "goal-stock-1",
		GoalRevision: "goal-stock-r1",
		Exclusions:   []string{"不得修改 README.md"},
		AllowedPaths: []string{"stock.js"},
		Rules:        []runmodel.CodingRule{{ID: "r1", Source: "repo", Text: "只改 stock.js"}},
	})

	submitted, err := rt.Submit(context.Background(), "cmd-sop-e2e-1", spec)
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}

	// 1. 通过既有 Permission 确认通道收到审批请求，此时执行器尚未运行。
	view, perm := waitPendingPermission(t, rt, submitted.ID)
	if execs, _ := ex.counts(); execs != 0 {
		t.Fatalf("executor ran before approval: execs=%d", execs)
	}
	if !strings.HasPrefix(perm.Ref, "codingsop-approve-") {
		t.Fatalf("unexpected permission ref %q", perm.Ref)
	}
	if _, err := rt.Respond(context.Background(), "cmd-approve-1", submitted.ID, view.Revision, runmodel.PermissionDecision{
		Run:        perm.Run,
		GrantEpoch: perm.GrantEpoch,
		Command:    runmodel.CommandID(perm.Ref),
		Allow:      true,
	}); err != nil {
		t.Fatalf("Respond allow: %v", err)
	}

	done := waitStageNotActive(t, rt, submitted.ID)
	if done.Stage != StageSucceeded {
		t.Fatalf("want succeeded, got %s (failure=%+v, sop=%+v)", done.Stage, done.Failure, done.CodingSOP)
	}
	if !planCalled {
		t.Fatal("PlanModel was not called")
	}
	// 原始源目录绝不能被修改，且执行器收到的必须是私有副本。
	origStock, _ := os.ReadFile(filepath.Join(sourceDir, "stock.js"))
	if string(origStock) != sopStockBaseline {
		t.Fatalf("original source repo was mutated: %q", string(origStock))
	}
	if seenExecSpec.Spec.Workspace.Root == sourceDir || seenExecSpec.Spec.Workspace.Root == "" {
		t.Fatalf("executor did not receive private copy: %q", seenExecSpec.Spec.Workspace.Root)
	}
	if execs, stops := ex.counts(); execs != 1 || stops < 1 {
		t.Fatalf("want 1 execute and >=1 stop confirm, got execs=%d stops=%d", execs, stops)
	}
	if done.Candidate == nil || done.Verification == nil || done.Verification.Verdict != runmodel.VerdictVerified {
		t.Fatalf("missing bound candidate or verified result: cand=%+v ver=%+v", done.Candidate, done.Verification)
	}
	if done.CodingSOP == nil || !done.CodingSOP.Deliverable || done.CodingSOP.AutoMerged {
		t.Fatalf("unexpected CodingSOP summary: %+v", done.CodingSOP)
	}
	if done.Candidate.PatchDigest == "" || done.CodingSOP.PatchDigest != done.Candidate.PatchDigest {
		t.Fatalf("DAG patch_digest %q must equal frozen candidate patch_digest %q", done.CodingSOP.PatchDigest, done.Candidate.PatchDigest)
	}
	patchPage, err := ver.store.ReadArtifact(context.Background(), submitted.ID, "patch/"+string(done.Candidate.ID), 0)
	if err != nil {
		t.Fatalf("ReadArtifact patch: %v", err)
	}
	if gotPatchSHA := patchtext.Digest(patchPage.Data); gotPatchSHA != done.Candidate.PatchDigest {
		t.Fatalf("downloaded patch sha256 %s != candidate patch_digest %s", gotPatchSHA, done.Candidate.PatchDigest)
	}
	if len(done.CodingSOP.Nodes) != 13 {
		t.Fatalf("want 13 DAG nodes, got %d", len(done.CodingSOP.Nodes))
	}
	for _, k := range []string{"behavior", "spec", "standards"} {
		rep := done.CodingSOP.Checks[k]
		if rep == nil || rep.Status != codingsop.CheckStatusPass {
			t.Fatalf("check %s not passed: %+v", k, rep)
		}
		if rep.SnapshotDigest != done.CodingSOP.SnapshotDigest || rep.PatchDigest != done.CodingSOP.PatchDigest {
			t.Fatalf("check %s digest mismatch: rep=%+v summary=%+v", k, rep, done.CodingSOP)
		}
	}

	// 检查可见事件包含 sop_step、permission_requested、permission_resolved 和 stage_changed。
	evPage, err := rt.Events(context.Background(), submitted.ID, 0, 500)
	if err != nil {
		t.Fatalf("Events: %v", err)
	}
	sopEvents := 0
	for _, ev := range evPage.Events {
		if ev.Kind == EventSOPStep {
			sopEvents++
		}
	}
	if sopEvents != 13 {
		t.Fatalf("want 13 visible sop_step events, got %d", sopEvents)
	}
}

func TestCodingSOP_DeniedAndTimedOutApprovalRefused(t *testing.T) {
	t.Run("denied via permission response", func(t *testing.T) {
		sourceDir, roDir, checksDir := setupSyntheticRepo(t, sopStockBaseline)
		ver := newRealStoreVerifier(t)
		ex := &fakeExecutor{stopOK: true}
		rt := newCodingTestRuntime(t, ex, ver, nil, 2*time.Second)

		spec := codingSOPTaskSpec(sourceDir, roDir, checksDir, &runmodel.CodingSOPSpec{
			Enabled:      true,
			GoalRevision: "goal-deny-r1",
			PlanJSON:     sopValidPlanJSON,
		})
		submitted, err := rt.Submit(context.Background(), "cmd-deny-1", spec)
		if err != nil {
			t.Fatalf("Submit: %v", err)
		}
		view, perm := waitPendingPermission(t, rt, submitted.ID)
		if _, err := rt.Respond(context.Background(), "cmd-deny-resp", submitted.ID, view.Revision, runmodel.PermissionDecision{
			Run:        perm.Run,
			GrantEpoch: perm.GrantEpoch,
			Command:    runmodel.CommandID(perm.Ref),
			Allow:      false,
		}); err != nil {
			t.Fatalf("Respond deny: %v", err)
		}
		done := waitStageNotActive(t, rt, submitted.ID)
		if done.Stage != StageFailed || done.Failure == nil || done.Failure.Kind != FailureSOPDenied {
			t.Fatalf("want failed/%s, got %s (%+v)", FailureSOPDenied, done.Stage, done.Failure)
		}
		if execs, _ := ex.counts(); execs != 0 {
			t.Fatalf("executor must not run after denial, got %d", execs)
		}
	})

	t.Run("approval timeout refused", func(t *testing.T) {
		sourceDir, roDir, checksDir := setupSyntheticRepo(t, sopStockBaseline)
		ver := newRealStoreVerifier(t)
		ex := &fakeExecutor{stopOK: true}
		rt := newCodingTestRuntime(t, ex, ver, nil, 80*time.Millisecond)

		spec := codingSOPTaskSpec(sourceDir, roDir, checksDir, &runmodel.CodingSOPSpec{
			Enabled:      true,
			GoalRevision: "goal-timeout-r1",
			PlanJSON:     sopValidPlanJSON,
		})
		submitted, err := rt.Submit(context.Background(), "cmd-perm-timeout", spec)
		if err != nil {
			t.Fatalf("Submit: %v", err)
		}
		done := waitStageNotActive(t, rt, submitted.ID)
		if done.Stage != StageFailed || done.Failure == nil || done.Failure.Kind != FailureSOPDenied {
			t.Fatalf("want failed/%s, got %s (%+v)", FailureSOPDenied, done.Stage, done.Failure)
		}
		if execs, _ := ex.counts(); execs != 0 {
			t.Fatalf("executor must not run after timeout, got %d", execs)
		}
	})
}

func TestCodingSOP_StaleApprovalsRejected(t *testing.T) {
	future := time.Now().Add(10 * time.Minute)
	past := time.Now().Add(-1 * time.Minute)

	cases := []struct {
		name     string
		approval *runmodel.CodingApprovalBinding
	}{
		{
			name: "expired approval",
			approval: &runmodel.CodingApprovalBinding{
				Approved:     true,
				Approver:     "alice",
				GoalRevision: "goal-stale-r1",
				ExpiresAt:    past,
			},
		},
		{
			name: "stale goal revision",
			approval: &runmodel.CodingApprovalBinding{
				Approved:     true,
				Approver:     "alice",
				GoalRevision: "goal-stale-r0",
				ExpiresAt:    future,
			},
		},
		{
			name: "stale grant epoch",
			approval: &runmodel.CodingApprovalBinding{
				Approved:     true,
				Approver:     "alice",
				GoalRevision: "goal-stale-r1",
				GrantEpoch:   99,
				ExpiresAt:    future,
			},
		},
		{
			name: "stale run id",
			approval: &runmodel.CodingApprovalBinding{
				Approved:     true,
				Approver:     "alice",
				RunID:        "r-0000000000000001",
				GoalRevision: "goal-stale-r1",
				ExpiresAt:    future,
			},
		},
		{
			name: "stale plan digest",
			approval: &runmodel.CodingApprovalBinding{
				Approved:     true,
				Approver:     "alice",
				GoalRevision: "goal-stale-r1",
				PlanDigest:   "0000000000000000",
				ExpiresAt:    future,
			},
		},
		{
			name: "stale verifier digest",
			approval: &runmodel.CodingApprovalBinding{
				Approved:       true,
				Approver:       "alice",
				GoalRevision:   "goal-stale-r1",
				VerifierDigest: "old-verifier-digest",
				ExpiresAt:      future,
			},
		},
		{
			name: "missing expiry",
			approval: &runmodel.CodingApprovalBinding{
				Approved:     true,
				Approver:     "alice",
				GoalRevision: "goal-stale-r1",
			},
		},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sourceDir, roDir, checksDir := setupSyntheticRepo(t, sopStockBaseline)
			ver := newRealStoreVerifier(t)
			ex := &fakeExecutor{stopOK: true}
			rt := newCodingTestRuntime(t, ex, ver, nil, time.Second)

			spec := codingSOPTaskSpec(sourceDir, roDir, checksDir, &runmodel.CodingSOPSpec{
				Enabled:      true,
				GoalRevision: "goal-stale-r1",
				PlanJSON:     sopValidPlanJSON,
				Approval:     tc.approval,
			})
			submitted, err := rt.Submit(context.Background(), fmt.Sprintf("cmd-stale-%d", i), spec)
			if err != nil {
				t.Fatalf("Submit: %v", err)
			}
			done := waitStageNotActive(t, rt, submitted.ID)
			if done.Stage != StageFailed || done.Failure == nil || done.Failure.Kind != FailureSOPDenied {
				t.Fatalf("%s: want failed/%s, got %s (%+v)", tc.name, FailureSOPDenied, done.Stage, done.Failure)
			}
			if execs, _ := ex.counts(); execs != 0 {
				t.Fatalf("%s: executor must not run with stale approval, got %d", tc.name, execs)
			}
		})
	}
}

func TestCodingSOP_UnauthorizedExtraFileRejected(t *testing.T) {
	sourceDir, roDir, checksDir := setupSyntheticRepo(t, sopStockBaseline)
	ver := newRealStoreVerifier(t)
	ex := &fakeExecutor{
		stopOK: true,
		onExecute: func(spec runmodel.RunSpec, _ runmodel.Observer) {
			_ = os.WriteFile(filepath.Join(spec.Spec.Workspace.Root, "stock.js"), []byte(sopStockFixed), 0o600)
			// 越权修改未获批准的 README.md
			_ = os.WriteFile(filepath.Join(spec.Spec.Workspace.Root, "README.md"), []byte("unauthorized edit\n"), 0o600)
		},
	}
	rt := newCodingTestRuntime(t, ex, ver, nil, time.Second)

	spec := codingSOPTaskSpec(sourceDir, roDir, checksDir, &runmodel.CodingSOPSpec{
		Enabled:      true,
		GoalRevision: "goal-extra-file-r1",
		PlanJSON:     sopValidPlanJSON,
		Approval: &runmodel.CodingApprovalBinding{
			Approved:     true,
			Approver:     "reviewer",
			GoalRevision: "goal-extra-file-r1",
			GrantEpoch:   1,
			ExpiresAt:    time.Now().Add(5 * time.Minute),
		},
	})
	submitted, err := rt.Submit(context.Background(), "cmd-extra-file", spec)
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	done := waitStageNotActive(t, rt, submitted.ID)
	if done.Stage != StageFailed || done.Failure == nil || done.Failure.Kind != FailureSOPBlocked {
		t.Fatalf("want failed/%s, got %s (%+v)", FailureSOPBlocked, done.Stage, done.Failure)
	}
	if !strings.Contains(done.Failure.Reason, "README.md") || !strings.Contains(done.Failure.Reason, "L2 结构检查失败") {
		t.Fatalf("L2 self-test must identify unauthorized README.md, got %q", done.Failure.Reason)
	}
	if freezes, checks := ver.counts(); freezes != 1 || checks != 1 || done.Candidate != nil {
		t.Fatalf("only the baseline may freeze or run independent checks after L2 failed: freezes=%d checks=%d candidate=%+v", freezes, checks, done.Candidate)
	}
	if done.CodingSOP != nil && done.CodingSOP.Deliverable {
		t.Fatal("unauthorized edit must never be deliverable")
	}
}
