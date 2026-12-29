package backend

import (
	"context"
	"slices"
	"strconv"

	"teda/internal/goalbook"
	"teda/internal/resource"
	"teda/internal/taskruntime"
)

func (r *boardActivityReader) linkedHistoricalReports(ctx context.Context, g goalbook.Goal, current boardActivityRun) []activityEvidence {
	var rows []activityEvidence
	seen := map[string]bool{current.link.TaskID: true}
	for _, link := range slices.Backward(g.TaskLinks) {
		if seen[link.TaskID] || link.SuiteID != codingSuiteID || link.SuiteRevision != codingSuiteRevision ||
			link.InvocationID == "" || link.SpecRevision == 0 || link.SpecRevision > g.SpecRevision ||
			link.GoalRevision == 0 || link.GoalRevision > g.Revision {
			continue
		}
		seen[link.TaskID] = true
		rows = append(rows, r.linkedHistoricalReport(ctx, g, link)...)
	}
	return rows
}

func (r *boardActivityReader) linkedHistoricalReport(ctx context.Context, g goalbook.Goal, link goalbook.TaskLink) []activityEvidence {
	version := formatCodingGoalRevision(link.GoalRevision, link.SpecRevision)
	base := activityRow("L3", "historical_verification", "历史独立验收", "missing", "goalbook.task_link", version)
	base.SpecRevision, base.Historical = link.SpecRevision, true
	if status := r.suiteStatus(ctx, link.SuiteID, link.SuiteRevision, resource.SuiteTarget{}); status != "available" {
		base.Status, base.Summary = status, "当前套件授权或登记无法核对历史报告。"
		return []activityEvidence{base}
	}
	runtime := r.runtime()
	if runtime == nil {
		base.Summary = "当前后台没有原任务的运行记录。"
		return []activityEvidence{base}
	}
	view, err := runtime.Get(ctx, link.TaskID)
	if err != nil || !r.historicalTaskMatches(g, link, view) {
		base.Summary = "目标、规格与历史运行的绑定无法核对。"
		return []activityEvidence{base}
	}
	if status := r.suiteStatus(ctx, link.SuiteID, link.SuiteRevision, view.CodingSuiteTarget); status != "available" {
		base.Status, base.Summary = status, "旧运行的套件授权或登记无法核对。"
		return []activityEvidence{base}
	}
	native := view.LastRun
	if native.GrantEpoch != view.GrantEpoch {
		base.Status, base.Summary = "access_denied", "旧运行的授权代次已变化。"
		return []activityEvidence{base}
	}
	base.TaskID, base.RunID, base.Version = view.ID, string(native.Run), strconv.FormatUint(view.Revision, 10)
	rows := r.taskVerificationRows(ctx, view, native, activityTaskReview(view, native), base, base.Label)
	rows = append(rows, r.priorEvidence(ctx, g, view)...)
	if !r.runBindingStillCurrent(ctx, boardActivityRun{link: link, view: view, run: native}) {
		base.TaskID, base.RunID, base.Version = "", "", version
		base.Summary = "读取期间历史运行状态或授权发生变化。"
		return []activityEvidence{base}
	}
	return rows
}

func (r *boardActivityReader) historicalTaskMatches(g goalbook.Goal, link goalbook.TaskLink, view taskruntime.TaskView) bool {
	if !isCodingTaskView(view) || !r.taskInProject(view) || view.ActiveRun != nil ||
		view.LastRun == nil || !view.Stage.Terminal() || !taskRunIDPattern.MatchString(string(view.LastRun.Run)) {
		return false
	}
	_, spec, bound := parseCodingGoalRevision(codingTaskGoalRevision(view))
	boundGoal := goalbook.Goal{ID: g.ID, Revision: g.Revision, SpecRevision: link.SpecRevision}
	if !bound || spec != link.SpecRevision || !activityTaskMatches(boundGoal, link, view) {
		return false
	}
	if spec == g.SpecRevision {
		return true
	}
	// A settled goalbook receipt proves that this earlier specification was
	// executed on the same goal before it was revised.
	record, found := findGoalRun(g, codingGoalRunID(view))
	return found && record.Kind == "coding_sop" && record.FinishedAt != nil &&
		record.SpecRevision == spec && record.GoalRevision <= g.Revision &&
		record.SuiteTarget == view.CodingSuiteTarget && activityRecordMatches(link, record)
}
