package backend

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"

	"teda/internal/goalbook"
	"teda/internal/runmodel"
	"teda/internal/taskruntime"
	"teda/internal/uiprotocol"
)

func TestBoardActivityHistoryAcrossReviewedTasks(t *testing.T) {
	var executions atomic.Int32
	env := newManagedCodingEnv(t, func(ctx context.Context, spec runmodel.RunSpec, obs runmodel.Observer) error {
		if executions.Add(1) == 1 {
			return writeBuggyMain(ctx, spec, obs)
		}
		return writeFixedMain(ctx, spec, obs)
	})
	env.cfg.Workspace = t.TempDir()
	env.cfg.WorkspaceID = workspaceIDForPath(env.wsDir)
	env.cfg.WorkspaceMode = WorkspaceModeExplicit
	b := env.startWithTaskAdapters(t, env.rtDir, env.exec, activityReportFixture{env.verify})
	setupPreviewIsolation(t, b.svc)
	disableCodingBoardSync(b.svc)
	st, g := createUnboundReviewGoal(t, b.svc)

	start := func(command string, goal goalbook.Goal) taskruntime.TaskView {
		t.Helper()
		in := reviewedGoalPreviewArgs(b.svc, goal)
		in.Review.Assertions = []uiprotocol.ChatGoalAssertion{
			{Kind: uiprotocol.ChatGoalAssertionFileContains, Name: "完整轨迹", Path: "main.go", Text: `return "low"`},
			{Kind: uiprotocol.ChatGoalAssertionFileContains, Name: "漏点轨迹", Path: "main.go", Text: `return "ok"`},
			{Kind: uiprotocol.ChatGoalAssertionFileContains, Name: "逆向轨迹", Path: "main.go", Text: "n < 5"},
		}
		preview := callPreview(t, b.cli, in)
		requireReadyReview(t, preview)
		args := reviewedGoalStartArgs(in, preview)
		args.CommandID = command
		result := callOK[uiprotocol.GoalsStartOut](t, b.cli, uiprotocol.FuncGoalsStart, args)
		if result.GoalID != g.ID || result.TaskID == "" {
			t.Fatalf("reviewed plan did not start the original goal: %+v", result)
		}
		return waitActivityTask(t, b.rt, result.TaskID, func(v taskruntime.TaskView) bool { return v.Stage.Terminal() })
	}
	first := start("history-first", g)
	if first.Stage != taskruntime.StageVerificationFail {
		t.Fatalf("expected the initial candidate to fail: %s %+v", first.Stage, first.Failure)
	}
	b.svc.syncCodingTaskToBoard(first)
	initial := storeGoal(t, b.svc, g.ID)
	if len(initial.Runs) != 1 || initial.Runs[0].FinishedAt == nil || initial.Runs[0].TaskID != first.ID {
		t.Fatalf("original terminal receipt missing: %+v", initial.Runs)
	}
	second := start("history-second", initial)
	bound := storeGoal(t, b.svc, g.ID)
	if second.Stage != taskruntime.StageSucceeded || second.ID == first.ID || bound.SpecRevision != initial.SpecRevision ||
		len(bound.TaskLinks) != 2 || len(bound.Runs) != 1 {
		t.Fatalf("second plan should clear the first failure using a separate task on the same specification: goal=%+v stage=%s", bound, second.Stage)
	}

	args := uiprotocol.BoardActivityArgs{ExpectedBackendInstanceID: b.svc.instanceID, ExpectedWorkspaceID: b.svc.boardWorkspaceID()}
	goalFile := filepath.Join(b.svc.boardStateBaseDir(), b.svc.boardWorkspaceID(), "goalbook.json")
	before := readActivityFile(t, goalFile)
	detailArgs := activityDetailArgs(t, st, args, g.ID)
	out := readAllActivityEvidence(t, b.cli, detailArgs)
	expectActivityAssertion(t, out.Evidence, first, "failed")
	expectActivityAssertion(t, out.Evidence, second, "passed")
	for _, view := range []taskruntime.TaskView{first, second} {
		checks := make(map[string]string)
		for _, e := range out.Evidence {
			if e.TaskID == view.ID && e.CandidateID == string(view.Candidate.ID) && e.Kind == "goal_assertion" &&
				e.SpecRevision == bound.SpecRevision && e.RunID == string(view.LastRun.Run) && e.Version == view.Verification.ReportDigest &&
				e.Historical == (view.ID == first.ID) {
				checks[e.Label] = e.Status
			}
		}
		if len(checks) != 3 || checks["完整轨迹"] != "passed" || checks["漏点轨迹"] != "passed" ||
			checks["逆向轨迹"] != map[bool]string{true: "failed", false: "passed"}[view.ID == first.ID] {
			t.Fatalf("per-candidate assertion results incomplete for %s: %v", view.ID, checks)
		}
	}
	if out.Status != "delivery_unrecorded" || out.Lane != "working" || out.PendingCount != 0 ||
		slices.ContainsFunc(out.Evidence, func(e uiprotocol.BoardActivityEvidence) bool { return e.Kind == "delivery" }) {
		t.Fatalf("an unrecorded delivery appeared ready, completed, or actionable: %+v", out)
	}
	if !bytes.Equal(before, readActivityFile(t, goalFile)) || executions.Load() != 2 {
		t.Fatal("reading the new candidate reconciled the goalbook or started an execution")
	}

	noProof := "核对新增的业务范围"
	revised, _, err := st.UpdateGoal(goalbook.UpdateGoalInput{CommandMeta: goalbook.CommandMeta{ExpectedRevision: bound.Revision},
		GoalID: bound.ID, Objective: &noProof})
	if err != nil {
		t.Fatal(err)
	}
	expectActivityError(t, b.cli, detailArgs, uiprotocol.CodeRevisionMismatch)
	out = readAllActivityEvidence(t, b.cli, activityDetailArgs(t, st, args, g.ID))
	expectActivityAssertion(t, out.Evidence, first, "failed")
	if revised.SpecRevision == bound.SpecRevision ||
		slices.ContainsFunc(out.Evidence, func(e uiprotocol.BoardActivityEvidence) bool { return e.CandidateID == string(second.Candidate.ID) }) ||
		!slices.ContainsFunc(out.Evidence, func(e uiprotocol.BoardActivityEvidence) bool {
			return e.Kind == "historical_verification" && e.Status == "missing" && e.SpecRevision == bound.SpecRevision
		}) {
		t.Fatalf("a previous specification without a settled receipt was presented as verified: %+v", out.Evidence)
	}

	setCodingAccess(t, b.svc, false)
	out = readAllActivityEvidence(t, b.cli, activityDetailArgs(t, st, args, g.ID))
	if slices.ContainsFunc(out.Evidence, func(e uiprotocol.BoardActivityEvidence) bool { return e.TaskID != "" || e.CandidateID != "" }) ||
		!slices.ContainsFunc(out.Evidence, func(e uiprotocol.BoardActivityEvidence) bool {
			return e.Kind == "historical_verification" && e.Status == "access_denied"
		}) {
		t.Fatalf("revoked historical task evidence was still readable: %+v", out.Evidence)
	}
}

func TestBoardActivityDeliveryDecisionsUseReviewedVersion(t *testing.T) {
	for _, tc := range []struct{ action, status, lane, label string }{
		{uiprotocol.BoardActionReturnDelivery, "returned", "working", "已退回"},
		{uiprotocol.BoardActionAcceptDelivery, "accepted", "done", "已签收"},
	} {
		t.Run(tc.status, func(t *testing.T) {
			fx := newBoardReviewFixture(t)
			board, _ := startBoardReviewFixture(t, fx)
			st, prob := fx.svc.openBoardStore()
			if prob != nil {
				t.Fatal(prob)
			}
			args := uiprotocol.BoardActivityArgs{ExpectedBackendInstanceID: fx.svc.instanceID, ExpectedWorkspaceID: fx.svc.boardWorkspaceID()}
			delivery := board.Deliveries[0]
			detail := activityDetailArgs(t, st, args, board.ID)
			pending := readAllActivityEvidence(t, fx.cli, detail)
			if pending.Status != "delivery_pending" || pending.Lane != "need" || pending.PendingCount != 1 ||
				pending.StatusLabel != fmt.Sprintf("交付第 %d 版待决定", delivery.Version) {
				t.Fatalf("ready delivery wasn't actionable on its own version: %+v", pending)
			}
			decision := boardReviewArgs(board, "activity-delivery-"+tc.status)
			decision.Action = tc.action
			if tc.status == "returned" {
				decision.Reason, decision.CheckedCriteria = "需要修订逆向行为", nil
			}
			out, err := fx.cli.BoardApply(t.Context(), decision)
			if err != nil || out.Receipt == nil || out.Receipt.ResultID != delivery.ID {
				t.Fatalf("decision did not reach the original delivery: %+v %v", out.Receipt, err)
			}
			expectActivityError(t, fx.cli, detail, uiprotocol.CodeRevisionMismatch)
			goalFile := filepath.Join(fx.svc.boardStateBaseDir(), fx.svc.boardWorkspaceID(), "goalbook.json")
			before := readActivityFile(t, goalFile)
			list := callOK[uiprotocol.BoardActivityOut](t, fx.cli, uiprotocol.FuncBoardActivity, args)
			if len(list.Goals) != 1 || list.Goals[0].Status != tc.status || list.Goals[0].Lane != tc.lane ||
				list.Goals[0].StatusLabel != fmt.Sprintf("交付第 %d 版%s", delivery.Version, tc.label) || list.Goals[0].PendingCount != 0 {
				t.Fatalf("goal card ignored the exact user decision: %+v", list.Goals)
			}
			current := readAllActivityEvidence(t, fx.cli, activityDetailArgs(t, st, args, board.ID))
			if current.Status != tc.status || !slices.ContainsFunc(current.Evidence, func(e uiprotocol.BoardActivityEvidence) bool {
				return e.Kind == "user_delivery_decision" && e.Status == tc.status &&
					e.Ref == delivery.ID && e.Version == fmt.Sprint(delivery.Version) && e.TaskID == delivery.TaskID && e.RunID == delivery.RunID
			}) {
				t.Fatalf("decision is missing its original delivery version: %+v", current)
			}
			if !bytes.Equal(before, readActivityFile(t, goalFile)) {
				t.Fatal("previewing a recorded decision modified the goalbook")
			}
		})
	}
}

func readActivityFile(t *testing.T, path string) []byte {
	t.Helper()
	bytes, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return bytes
}
