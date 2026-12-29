package taskruntime

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"teda/internal/codingsop"
	"teda/internal/runmodel"
	"teda/internal/verification"
)

func makeDeliveryFakeDocker(t *testing.T, targetFile, mustContain string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell fake requires /bin/sh")
	}
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}
	script := filepath.Join(t.TempDir(), "delivery-fake-docker.sh")
	body := `#!/bin/sh
if [ "$1" != "run" ]; then
  exit 0
fi
cand_dir=""
prev=""
for arg in "$@"; do
  if [ "$prev" = "-v" ]; then
    case "$arg" in
      *:/candidate:ro)
        cand_dir="${arg%:/candidate:ro}"
        ;;
    esac
  fi
  prev="$arg"
done
if [ -n "$cand_dir" ] && [ -f "$cand_dir/` + targetFile + `" ] && grep -F -q '` + mustContain + `' "$cand_dir/` + targetFile + `"; then
  echo '{"ok":true}'
  exit 0
fi
echo '{"ok":false,"reason":"stock check failed on applied independent copy"}'
exit 1
`
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return script
}

func newDeliveryCodingStore(t *testing.T, dockerBin string) (*verification.Store, string) {
	t.Helper()
	vroot := filepath.Join(t.TempDir(), "verify-store")
	if err := os.MkdirAll(vroot, 0o700); err != nil {
		t.Fatal(err)
	}
	st, err := verification.New(verification.Config{
		Root:    vroot,
		Docker:  dockerBin,
		Timeout: 30 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	return st, vroot
}

func newDeliveryStockSpec(t *testing.T, src, checks string) runmodel.TaskSpec {
	t.Helper()
	prof := runmodel.VerifierProfile{
		Ref:          "verify-stock-delivery",
		Image:        "node@sha256:1111111111111111111111111111111111111111111111111111111111111111",
		Argv:         []string{"node", "/checks/test-stock.js"},
		ReadRoot:     checks,
		AllowedPaths: []string{"stock.js"},
		Checks: []runmodel.VerifierCheck{
			{Name: "stock-1", Args: []string{"1"}},
			{Name: "stock-4", Args: []string{"4"}},
			{Name: "stock-5", Args: []string{"5"}},
			{Name: "stock-9", Args: []string{"9"}},
		},
		Timeout: 30 * time.Second,
	}
	dig, err := verification.ProfileDigest(prof, prof.Image)
	if err != nil {
		t.Fatal(err)
	}
	prof.Digest = dig
	return runmodel.TaskSpec{
		Goal:         "库存小于 5 返回 low，其余返回 ok",
		GoalMode:     runmodel.GoalHost,
		Workspace:    runmodel.WorkspaceGrant{Root: src},
		Runtime:      runmodel.RuntimeProfile{Ref: "agent-a", Image: prof.Image, Argv: []string{"true"}, Digest: "rt-digest-a", Model: "synth-a"},
		Verification: prof,
		CodingSOP: &runmodel.CodingSOPSpec{
			Enabled:      true,
			ReleaseRef:   "teda/coding@1",
			GoalID:       "goal-stock-1",
			GoalRevision: "r1:s1",
			Title:        "库存低阈值修复",
			AllowedPaths: []string{"stock.js"},
		},
		Deadline: 30 * time.Second,
	}
}

type deliveryTestExecutor struct {
	onExecute func(ctx context.Context, spec runmodel.RunSpec, obs runmodel.Observer) error
}

func (e *deliveryTestExecutor) Execute(ctx context.Context, spec runmodel.RunSpec, obs runmodel.Observer) (runmodel.ExecutionOutcome, error) {
	id := runmodel.RunIdentity{Task: spec.Task, Run: spec.Run, GrantEpoch: spec.GrantEpoch, Container: "synth-" + string(spec.Run)}
	if e.onExecute != nil {
		if err := e.onExecute(ctx, spec, obs); err != nil {
			return runmodel.ExecutionOutcome{Identity: id, Status: runmodel.StatusFailed, EndReason: err.Error()}, nil
		}
	}
	return runmodel.ExecutionOutcome{Identity: id, Status: runmodel.StatusClaimedComplete, EndReason: "end_turn"}, nil
}

func (e *deliveryTestExecutor) Stop(_ context.Context, id runmodel.RunIdentity) (runmodel.StopReceipt, error) {
	return runmodel.StopReceipt{Identity: id, Stopped: true, At: time.Now()}, nil
}

func (e *deliveryTestExecutor) Reconcile(_ context.Context, id runmodel.RunIdentity) (runmodel.Observation, error) {
	return runmodel.Observation{Identity: id, State: runmodel.ObservedTerminated}, nil
}

func TestRuntimeVerifyDeliveryInIsolatedCopyAndGuards(t *testing.T) {
	ctx := context.Background()
	dockerBin := makeDeliveryFakeDocker(t, "stock.js", "availableStock < 5")
	store, _ := newDeliveryCodingStore(t, dockerBin)

	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "stock.js"), []byte(sopStockBaseline), 0o600); err != nil {
		t.Fatal(err)
	}
	checks := t.TempDir()
	if err := os.WriteFile(filepath.Join(checks, "test-stock.js"), []byte("// fixed stock check\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	writeFixed := true
	execStub := &deliveryTestExecutor{
		onExecute: func(_ context.Context, spec runmodel.RunSpec, _ runmodel.Observer) error {
			content := sopStockFixed
			if !writeFixed {
				content = sopStockBugEq4
			}
			return os.WriteFile(filepath.Join(spec.Spec.Workspace.Root, "stock.js"), []byte(content), 0o600)
		},
	}
	rtDir := filepath.Join(t.TempDir(), "rt")
	rt, err := New(Config{
		Dir:      rtDir,
		Executor: execStub,
		Preparer: store,
		Verifier: store,
		CodingSOP: &CodingSOPConfig{
			PlanModel: func(_ context.Context, _ codingsop.RenderedPrompt) (string, error) {
				return sopValidPlanJSON, nil
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close(ctx)

	spec := newDeliveryStockSpec(t, src, checks)

	// 1. 验收通过的任务 -> 允许在独立副本应用补丁并复测，原工程零改动，原验收结论保持不变。
	sub, err := rt.Submit(ctx, "cmd-delivery-ok", spec)
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	waitApprove, perm := waitPendingPermission(t, rt, sub.ID)
	if _, err := rt.Respond(ctx, "cmd-approve-ok", sub.ID, waitApprove.Revision, runmodel.PermissionDecision{
		Run: perm.Run, GrantEpoch: perm.GrantEpoch, Command: runmodel.CommandID(perm.Ref), Allow: true,
	}); err != nil {
		t.Fatalf("Respond: %v", err)
	}
	done := waitStage(t, rt, sub.ID, StageSucceeded)
	if done.Candidate == nil || done.LastRun == nil || done.Verification == nil {
		t.Fatalf("missing candidate/run/verification: %+v", done)
	}

	deliv, err := rt.VerifyDeliveryInIsolatedCopy(ctx, DeliveryVerifyRequest{
		TaskID:                 done.ID,
		ExpectedRun:            done.LastRun.Run,
		ExpectedCandidateID:    done.Candidate.ID,
		ExpectedPatchDigest:    done.Candidate.PatchDigest,
		ExpectedVerifierDigest: done.Verification.VerifierDigest,
	}, store)
	if err != nil {
		t.Fatalf("VerifyDeliveryInIsolatedCopy failed: %v", err)
	}
	if deliv.Verdict != runmodel.VerdictVerified || !deliv.SourceUntouched || !deliv.ScopeOK || len(deliv.Checks) != 4 {
		t.Fatalf("unexpected delivery verify result: %+v", deliv)
	}
	// 原工程未改动。
	origSrc, err := os.ReadFile(filepath.Join(src, "stock.js"))
	if err != nil || string(origSrc) != sopStockBaseline {
		t.Fatalf("original source mutated: err=%v got=%q", err, origSrc)
	}

	// 2. 错误 run / 错误 patch_digest -> 必须返回 ErrRevision 拒绝。
	if _, err := rt.VerifyDeliveryInIsolatedCopy(ctx, DeliveryVerifyRequest{
		TaskID:      done.ID,
		ExpectedRun: "r-ffffffffffffffff",
	}, store); !errors.Is(err, ErrRevision) {
		t.Fatalf("wrong run must fail with ErrRevision, got %v", err)
	}
	if _, err := rt.VerifyDeliveryInIsolatedCopy(ctx, DeliveryVerifyRequest{
		TaskID:              done.ID,
		ExpectedRun:         done.LastRun.Run,
		ExpectedPatchDigest: strings.Repeat("0", 64),
	}, store); !errors.Is(err, ErrRevision) {
		t.Fatalf("wrong patch_digest must fail with ErrRevision, got %v", err)
	}

	// 3. 验收被拒的任务（buggy 实现）-> 必须零交付，VerifyDeliveryInIsolatedCopy 返回 ErrStage 拒绝！
	writeFixed = false
	subFail, err := rt.Submit(ctx, "cmd-delivery-fail", spec)
	if err != nil {
		t.Fatalf("Submit fail case: %v", err)
	}
	waitFailApprove, permFail := waitPendingPermission(t, rt, subFail.ID)
	if _, err := rt.Respond(ctx, "cmd-approve-fail", subFail.ID, waitFailApprove.Revision, runmodel.PermissionDecision{
		Run: permFail.Run, GrantEpoch: permFail.GrantEpoch, Command: runmodel.CommandID(permFail.Ref), Allow: true,
	}); err != nil {
		t.Fatalf("Respond fail case: %v", err)
	}
	failed := waitStage(t, rt, subFail.ID, StageVerificationFail)
	if _, err := rt.VerifyDeliveryInIsolatedCopy(ctx, DeliveryVerifyRequest{
		TaskID:      failed.ID,
		ExpectedRun: failed.LastRun.Run,
	}, store); !errors.Is(err, ErrStage) {
		t.Fatalf("rejected task must be denied delivery apply with ErrStage, got %v", err)
	}
}
