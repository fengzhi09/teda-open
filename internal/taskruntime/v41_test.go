package taskruntime

import (
	"context"
	"strings"
	"testing"

	"teda/internal/runmodel"
)

// v41Ver 让测试指定 Check 的原样返回值。
type v41Ver struct {
	fakeVer
	res runmodel.VerificationResult
	err error
}

func (v *v41Ver) Check(ctx context.Context, spec runmodel.RunSpec, c runmodel.Candidate) (runmodel.VerificationResult, error) {
	return v.res, v.err
}

// bound 结果是绑定到刚提交的 run 与其候选的合法形状；digest 由各测试给出。
func bound(v TaskView, digest string) runmodel.VerificationResult {
	run := v.ActiveRun.Run
	return runmodel.VerificationResult{Candidate: runmodel.ArtifactID("cand-" + string(run)), Run: run, VerifierDigest: digest}
}

func runV41(t *testing.T, res func(v TaskView) runmodel.VerificationResult, err error) TaskView {
	t.Helper()
	rt := newTestRuntime(t, &fakeExecutor{stopOK: true, outcome: runmodel.ExecutionOutcome{Status: runmodel.StatusClaimedComplete}}, fakePrep{t.TempDir()}, &v41Ver{err: err}, stateDir(t))
	v, err2 := rt.Submit(context.Background(), "s1", testSpec(t.TempDir()))
	if err2 != nil {
		t.Fatal(err2)
	}
	ver := rt.ver.(*v41Ver)
	if res != nil {
		ver.res = res(v)
	}
	return waitTerminal(t, rt, v.ID)
}

// TestV41WrongDigestVerdictsStayRejected：错误摘要的 Verified / Rejected 仍被拒绝，任务不会成功，也不会进入验收失败。
func TestV41WrongDigestVerdictsStayRejected(t *testing.T) {
	for _, verdict := range []runmodel.Verdict{runmodel.VerdictVerified, runmodel.VerdictRejected} {
		final := runV41(t, func(v TaskView) runmodel.VerificationResult {
			r := bound(v, "wrong")
			r.Verdict, r.Reason = verdict, "some reason"
			return r
		}, nil)
		if final.Stage != StageFailed || final.Failure == nil || !strings.Contains(final.Failure.Reason, "result not bound") || !strings.Contains(final.Failure.Reason, "digest=wrong registered=vd: some reason") {
			t.Fatalf("%s with wrong digest must stay failed with a readable reason: %s (%+v)", verdict, final.Stage, final.Failure)
		}
	}
}

// TestV41ForeignCandidateEvidenceNotStored：跨 run/candidate 的结果仍被拒绝，证据不落盘，原因保留。
func TestV41ForeignCandidateEvidenceNotStored(t *testing.T) {
	final := runV41(t, func(v TaskView) runmodel.VerificationResult {
		r := bound(v, "vd")
		r.Candidate = "cand-other"
		r.Verdict, r.Reason = runmodel.VerdictVerified, "foreign evidence"
		return r
	}, nil)
	if final.Stage != StageFailed || final.Failure == nil || !strings.Contains(final.Failure.Reason, "result not bound: candidate=cand-other") || !strings.Contains(final.Failure.Reason, "foreign evidence") {
		t.Fatalf("foreign result must be refused with its reason: %s (%+v)", final.Stage, final.Failure)
	}
	if final.Verification != nil {
		t.Fatalf("foreign verification result must not be stored: %+v", final.Verification)
	}
}
