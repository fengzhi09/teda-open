package backend

import (
	"testing"

	"teda/internal/uiprotocol"
)

func TestExperienceReportDigestMatchPreservesRejection(t *testing.T) {
	env := newCodingTaskEnv(t, watchTestExecute)
	configureWatchVerifier(t, env)
	b := env.start(t, env.rtDir)
	_, goal := createCodingBoardGoal(t, b.svc, "经验反例", "negative 库存边界")
	task := submitBoundCoding(t, b.cli, b.svc, goal, "experience-report-rejection")
	approveCodingPermission(t, b.cli, b.svc, task, "experience-report-rejection-approve", waitOpenCodingPermission(t, b.svc, task))
	waitCodingTaskListStage(t, b.cli, task, "verification_failed")
	plain := getTask(t, b.cli, task)
	verified := callOK[uiprotocol.TaskDetailOut](t, b.cli, uiprotocol.FuncTasksGet, uiprotocol.TasksGetArgs{TaskID: task, VerifyReport: true})
	if plain.Verification == nil || plain.Verification.ReportDigestMatched ||
		verified.Verification == nil || !verified.Verification.ReportDigestMatched ||
		verified.Verification.Verdict != "rejected" || verified.Verification.MachinePassed == nil || *verified.Verification.MachinePassed {
		t.Fatalf("report integrity misrepresented the negative result: before=%+v after=%+v", plain.Verification, verified.Verification)
	}
}
