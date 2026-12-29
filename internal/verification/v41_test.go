package verification

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"teda/internal/runmodel"
)

// preparedWithChecks 完成 Prepare 与 Freeze，并把摘要已登记的 spec 和候选交给测试。
func preparedWithChecks(t *testing.T, checks string) (context.Context, runmodel.RunSpec, runmodel.Candidate, *Store) {
	t.Helper()
	s := k5Store(t)
	s.cfg.Docker = fakeDocker(t)
	spec := checkSpec(t, nodeImage, []string{"node", "/checks/check.js"}, checks, true)
	prep, err := s.Prepare(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	spec.Baseline, spec.Spec.Workspace.Root = prep.Baseline, prep.Workspace
	cand, err := s.Freeze(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	if spec.Spec.Verification.Digest == "" {
		t.Fatal("precondition: registered verifier digest must be non-empty")
	}
	return context.Background(), spec, cand, s
}

// TestV41KnownDigestDriftKeepsActualDigest：冻结副本的摘要已知且与登记不同时，结果带真实摘要和两者对照，
// 结论仍是 inconclusive，且不运行测试。
func TestV41KnownDigestDriftKeepsActualDigest(t *testing.T) {
	live := k5Checks(t, map[string]string{"check.js": "process.exit(0);\n"})
	ctx, spec, cand, s := preparedWithChecks(t, live)
	registered := spec.Spec.Verification.Digest
	if err := os.WriteFile(filepath.Join(live, "added.js"), []byte("process.exit(0);\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	res, err := s.Check(ctx, spec, cand)
	if err != nil || res.Verdict != runmodel.VerdictInconclusive || !res.BelongsTo(cand) {
		t.Fatalf("drifted test tree: %+v, %v", res, err)
	}
	if res.VerifierDigest == "" || res.VerifierDigest == registered {
		t.Fatalf("actual frozen digest must be kept and differ from registered: %q vs %q", res.VerifierDigest, registered)
	}
	if !strings.Contains(res.Reason, "differs from registered profile") || !strings.Contains(res.Reason, res.VerifierDigest) || !strings.Contains(res.Reason, registered) {
		t.Fatalf("reason must carry actual and registered digests: %q", res.Reason)
	}
	if _, statErr := os.Stat(os.Getenv("TEDA_FAKE_DOCKER_CAPTURE") + ".run"); !os.IsNotExist(statErr) {
		t.Fatal("a test tree that differs from the registered profile must not run")
	}
}

// TestV41UnknownDigestFreezeFailureIsError：冻结失败时摘要未知，必须返回带根因的显式 error，
// 不能返回摘要为空或冒充登记摘要的 inconclusive 结果。
func TestV41UnknownDigestFreezeFailureIsError(t *testing.T) {
	live := k5Checks(t, map[string]string{"check.js": "process.exit(0);\n"})
	ctx, spec, cand, s := preparedWithChecks(t, live)
	if err := os.Chmod(live, 0o000); err != nil {
		t.Skipf("cannot make test tree unreadable: %v", err)
	}
	t.Cleanup(func() { os.Chmod(live, 0o755) })
	res, err := s.Check(ctx, spec, cand)
	if err == nil {
		t.Fatalf("freeze failure must return an explicit error, got %+v", res)
	}
	if !strings.HasPrefix(err.Error(), "freeze test tree:") {
		t.Fatalf("error must name the freeze failure: %v", err)
	}
	if res.VerifierDigest != "" || res.Verdict != "" || strings.Contains(err.Error(), spec.Spec.Verification.Digest) {
		t.Fatalf("unknown digest must not be filled or guessed: %+v, %v", res, err)
	}
	if _, statErr := os.Stat(os.Getenv("TEDA_FAKE_DOCKER_CAPTURE") + ".run"); !os.IsNotExist(statErr) {
		t.Fatal("nothing may run when the test tree could not be frozen")
	}
}
