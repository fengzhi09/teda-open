package backend

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"teda/internal/taskruntime"
	"teda/internal/uiprotocol"
)

func TestBoardActivityTaskHumanReviewKeepsMachineScope(t *testing.T) {
	for _, tc := range []struct {
		name, option, source string
		rejected             bool
	}{
		{"approved", uiprotocol.TaskPermissionAllowOnce, "human_approved", false},
		{"rejected", uiprotocol.TaskPermissionReject, "human_rejected", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newF043CodingHarness(t, codingMainFixed, time.Hour)
			h.verifier = activityReportFixture{h.env.verify}
			h.start()
			taskID := h.driveSteeredCodingTask("售罄时返回 soldOut 灰色提示")
			pending := waitCodingTaskState(t, h.cli, taskID, func(d uiprotocol.TaskDetailOut) bool {
				return d.Stage == string(taskruntime.StagePendingReview)
			})
			permission := pending.Pending[0]
			result := callOK[uiprotocol.TaskDetailOut](t, h.cli, uiprotocol.FuncTasksRespond, uiprotocol.TasksRespondArgs{
				ExpectedBackendInstanceID: h.svc.InstanceID(), CommandID: "activity-review-" + tc.name,
				TaskID: taskID, ExpectedRevision: pending.Revision, Run: permission.Run, GrantEpoch: permission.GrantEpoch,
				PermissionRef: permission.PermissionRef, OptionID: tc.option,
			})
			if result.Verification == nil || string(result.Verification.Source) != tc.source ||
				result.Verification.MachinePassed == nil || !*result.Verification.MachinePassed {
				t.Fatalf("runtime did not record the human decision and prior machine pass: %+v", result.Verification)
			}
			view, err := h.rt.Get(t.Context(), taskID)
			if err != nil {
				t.Fatal(err)
			}
			args := uiprotocol.BoardActivityArgs{ExpectedBackendInstanceID: h.svc.InstanceID(), ExpectedWorkspaceID: h.svc.boardWorkspaceID()}
			read := func() uiprotocol.BoardActivityGoal {
				return readAllActivityEvidence(t, h.cli, activityDetailArgs(t, h.boardStore, args, h.goal.ID))
			}
			goal := read()
			if goal.Status == "accepted" || goal.Failed != tc.rejected ||
				goal.StatusLabel == "独立验收失败" || slices.ContainsFunc(goal.Evidence, func(e activityEvidence) bool {
				return e.Kind == "user_delivery_decision" || (e.Layer == "L3" && (e.Status == "failed" || e.Status == "fail"))
			}) {
				t.Fatalf("task review was shown as a delivery or an independent failure: %+v", goal)
			}
			for _, want := range []struct{ kind, layer, status, source string }{
				{"human_review", "L4", tc.source, "taskruntime.acceptance_review"},
				{"review_verification_gap", "L3", "missing", "taskruntime.acceptance_review"},
				{"independent_verification", "L3", "verified", "verification.report"},
			} {
				if !slices.ContainsFunc(goal.Evidence, func(e activityEvidence) bool {
					return e.Kind == want.kind && e.Layer == want.layer && e.Status == want.status && e.Source == want.source &&
						e.TaskID == taskID && e.RunID == permission.Run && e.CandidateID == string(view.Candidate.ID) &&
						e.PatchDigest == view.Candidate.PatchDigest && e.SnapshotDigest == view.CodingSOP.SnapshotDigest && !e.Historical
				}) {
					t.Fatalf("same-candidate %s missing: %+v", want.kind, goal.Evidence)
				}
			}
			// Altering the stored report cannot turn the task decision into machine proof.
			reportPath := filepath.Join(h.env.verify.root, "tasks", taskID, "artifacts", "report-"+string(view.Candidate.ID)+".json")
			raw := readActivityFile(t, reportPath)
			tampered := strings.Replace(string(raw), "hidden verifier payload", "changed", 1)
			if tampered == string(raw) {
				t.Fatal("fixture report was not changed")
			}
			if err := os.WriteFile(reportPath, []byte(tampered), 0o600); err != nil {
				t.Fatal(err)
			}
			changed := read()
			if slices.ContainsFunc(changed.Evidence, func(e activityEvidence) bool { return e.Source == "verification.report" }) ||
				!slices.ContainsFunc(changed.Evidence, func(e activityEvidence) bool { return e.Kind == "human_review" && e.Status == tc.source }) {
				t.Fatalf("changed report was accepted or task decision was lost: %+v", changed.Evidence)
			}
			if !tc.rejected {
				return
			}
			if err := os.WriteFile(reportPath, raw, 0o600); err != nil {
				t.Fatal(err)
			}
			callOK[uiprotocol.TaskDetailOut](t, h.cli, uiprotocol.FuncTasksRetry, uiprotocol.TasksRetryArgs{
				ExpectedBackendInstanceID: h.svc.InstanceID(), CommandID: "activity-after-human-rejection",
				TaskID: taskID, ExpectedRevision: view.Revision,
			})
			waitCodingTaskState(t, h.cli, taskID, func(d uiprotocol.TaskDetailOut) bool {
				return len(d.Pending) > 0 && d.Pending[0].Run != permission.Run
			})
			retried := read()
			historicalDecision, historicalReport := false, false
			for _, evidence := range retried.Evidence {
				if evidence.RunID != permission.Run || evidence.CandidateID != string(view.Candidate.ID) {
					continue
				}
				if !evidence.Historical || (evidence.Layer == "L3" && evidence.Status == "failed") {
					t.Fatalf("retry misattributed the old result: %+v", evidence)
				}
				historicalDecision = historicalDecision || (evidence.Kind == "human_review" && evidence.Status == tc.source)
				historicalReport = historicalReport || (evidence.Kind == "independent_verification" && evidence.Source == "verification.report" && evidence.Status == "verified")
			}
			if !historicalDecision || !historicalReport {
				t.Fatalf("retry lost the old human decision or machine report: %+v", retried.Evidence)
			}
		})
	}
}
