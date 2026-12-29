package backend

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"teda/internal/codingsop"
	"teda/internal/goalbook"
	"teda/internal/runmodel"
	"teda/internal/taskruntime"
	"teda/internal/uiprotocol"
	"teda/internal/verification"
)

type activityEvidence = uiprotocol.BoardActivityEvidence

func activityRow(layer, kind, label, status, source, version string) activityEvidence {
	return activityEvidence{Layer: layer, Kind: kind, Label: label, Status: status, Source: source, Version: version}
}

func (r *boardActivityReader) evidence(ctx context.Context, goal goalbook.Goal, run boardActivityRun) []activityEvidence {
	spec := strconv.FormatUint(goal.SpecRevision, 10)
	goalRow := activityRow("L4", "goal", "目标定义", string(goal.Status), "goalbook.goal", spec)
	goalRow.SpecRevision = goal.SpecRevision
	goalRow.Summary = fmt.Sprintf("已记录 %d 条验收标准、%d 项独立验收要求。", len(goal.Acceptance), len(goal.RequiredChecks))
	out := []activityEvidence{goalRow}
	out = append(out, r.userEvidence(ctx, goal)...)
	current := r.runEvidence(ctx, goal, run)
	out = append(out, current...)
	out = append(out, r.linkedHistoricalReports(ctx, goal, run)...)
	out = append(out, r.recordedEvidence(ctx, goal, run)...)
	slices.SortStableFunc(out, func(a, b activityEvidence) int { return strings.Compare(b.Layer, a.Layer) })
	return out
}

func (r *boardActivityReader) userEvidence(ctx context.Context, g goalbook.Goal) []activityEvidence {
	var out []activityEvidence
	for _, q := range g.QuestionHistory {
		if q.GoalID != g.ID || q.TopicID != g.TopicID || q.SpecRevision == 0 || q.SpecRevision > g.SpecRevision ||
			q.Kind == goalbook.QuestionSecret || q.Secret != nil || q.SecretDelivery != nil ||
			q.Status != goalbook.QuestionAnswered || q.Answer == nil || q.Answer.Canceled || q.Answer.Skipped ||
			q.Answer.SecretRef != "" || q.Answer.SecretOutcome != "" || !r.questionReadable(ctx, g, q) {
			continue
		}
		row := activityRow("L4", "user_choice", "用户答复", "answered", "goalbook.question", strconv.FormatUint(q.QuestionRevision, 10))
		row.SpecRevision = q.SpecRevision
		row.Ref = q.ID
		var choices []string
		for _, opt := range q.Options {
			if slices.Contains(q.Answer.SelectedIDs, opt.ID) {
				choices = append(choices, opt.Label)
			}
		}
		row.Summary = historyText(strings.Join(choices, "；"), 512)
		out = append(out, row)
	}
	for _, history := range g.RequiredCheckHistory {
		if history.SpecRevision == 0 || history.SpecRevision >= g.SpecRevision {
			continue
		}
		row := activityRow("L4", "goal_revision", "历史目标规格", "historical", "goalbook.required_check_history", strconv.FormatUint(history.SpecRevision, 10))
		row.SpecRevision = history.SpecRevision
		row.Summary = historyText(strings.Join(history.Acceptance, "；"), 512)
		out = append(out, row)
	}
	return out
}

func (r *boardActivityReader) runEvidence(ctx context.Context, goal goalbook.Goal, run boardActivityRun) []activityEvidence {
	if run.run == nil {
		status := run.status
		if status == "" {
			status = "missing"
		}
		row := activityRow("L3", "independent_verification", "独立验收证据", "missing", "goalbook", strconv.FormatUint(goal.Revision, 10))
		if status == "access_denied" {
			row.Status = status
			row.Summary = "当前工程的套件或运行授权不可用。"
		} else {
			row.Summary = "暂无可以核对本次候选的独立验收报告。"
		}
		return []activityEvidence{row}
	}
	view, native := run.view, run.run
	base := activityEvidence{TaskID: view.ID, RunID: string(native.Run), SpecRevision: goal.SpecRevision, Version: run.version(),
		DelegationID: activityDispatch(view.ID, native.Run, native.Dispatch)}
	execution := base
	execution.Layer, execution.Kind, execution.Label, execution.Status, execution.Source = "L2", "execution", "本次执行", run.status, "taskruntime.run"
	if label, ok := boardActivityStages[run.status]; ok {
		execution.Summary = label[0]
	}
	review := activityTaskReview(view, native)
	reviewSource := activityTaskReviewSource(view)
	if reviewSource != "" {
		execution.Status, execution.Summary = "missing", "任务复核证据无法核对。"
		if review != nil {
			execution.Status, execution.Summary = string(reviewSource), activityHumanReviewLabels[reviewSource][0]
		}
	}
	out := []activityEvidence{execution}
	if execution.DelegationID != "" && native.DispatchStatus != "" {
		dispatch := base
		dispatch.Layer, dispatch.Kind, dispatch.Label, dispatch.Status, dispatch.Source = "L2", "delegation", "委托回执", string(native.DispatchStatus), "taskruntime.dispatch"
		out = append(out, dispatch)
	}
	snapshot := activityCandidateSnapshot(view)
	{
		var projected []activityEvidence
		if sop := view.CodingSOP; sop != nil && view.GrantEpoch != 0 && view.GrantEpoch == native.GrantEpoch {
			projected = activitySOPRows(base, sop, view.Candidate, snapshot, reviewSource != "", review != nil)
			out = append(out, projected...)
		}
		if len(out) > 0 &&
			view.Stage.Terminal() &&
			view.ActiveRun == nil &&
			view.LastRun != nil &&
			view.LastRun.Run == native.Run &&
			view.GrantEpoch != 0 &&
			view.GrantEpoch == native.GrantEpoch &&
			string(run.status) == string(view.Stage) &&
			snapshot != "" &&
			view.Candidate != nil &&
			view.Candidate.Task == runmodel.TaskID(view.ID) &&
			view.Candidate.Run == native.Run &&
			(reviewSource == "" || review != nil) {
			var selfTestRows []activityEvidence
			for _, row := range projected {
				if row.Layer == "L2" && row.Source == `taskruntime.sop` && row.Kind == `self_test` &&
					(row.Status == "passed" || row.Status == "failed") {
					selfTestRows = append(selfTestRows, row)
				}
			}
			if len(selfTestRows) == 1 {
				if summary := selfTestRows[0].Summary; summary != "" {
					if existing := out[0].Summary; existing != "" &&
						!strings.HasSuffix(existing, "。") &&
						!strings.HasSuffix(existing, ".") &&
						!strings.HasSuffix(existing, "!") &&
						!strings.HasSuffix(existing, "！") &&
						!strings.HasSuffix(existing, "?") &&
						!strings.HasSuffix(existing, "？") {
						hasNonASCII := false
						for _, r := range existing {
							if r > 127 {
								hasNonASCII = true
								break
							}
						}
						if hasNonASCII {
							out[0].Summary += "。"
						} else {
							out[0].Summary += "."
						}
					}
					out[0].Summary += summary
				}
			}
		}
	}
	verifiedRows := r.taskVerificationRows(ctx, view, native, review, base, "本次独立验收")
	out = append(out, verifiedRows...)
	out = append(out, r.priorEvidence(ctx, goal, view)...)
	if native.GrantEpoch != view.GrantEpoch {
		row := base
		row.Layer, row.Kind, row.Label, row.Status, row.Source = "L1", "action_record", "工具动作记录", "access_denied", "taskruntime.events"
		row.Summary = "运行的授权代次已变化。"
		out = append(out, row)
	}
	return out
}

func activityCandidateSnapshot(view taskruntime.TaskView) string {
	if sop := view.CodingSOP; sop != nil && verification.IsSHA256Hex(sop.SnapshotDigest) &&
		view.Candidate != nil && sop.PatchDigest == view.Candidate.PatchDigest {
		return sop.SnapshotDigest
	}
	return ""
}

func activitySOPRows(base activityEvidence, sop *taskruntime.CodingSOPSummary, cand *runmodel.Candidate, snapshot string, humanDecision, reviewBound bool) []activityEvidence {
	var out []activityEvidence
	for _, n := range sop.Nodes {
		node, ok := boardActivityNodes[n.ID]
		if !ok || node.layer != "L2" {
			continue
		}
		row := base
		row.Layer, row.Kind, row.Label, row.Status, row.Source = "L2", "step", node.label, string(n.Status), "taskruntime.sop"
		if n.ID == "implement" {
			switch n.Result {
			case "self_test_passed=true":
				row.Kind, row.Status = "self_test", "passed"
				row.Label = "结构检查"
				row.Summary = "结构检查通过：已核对获准变更路径与文本补丁复演；功能自测未核实。"
			case "self_test_passed=false":
				row.Kind, row.Status = "self_test", "failed"
				row.Label = "结构检查"
				row.Summary = "结构检查失败；功能自测未核实。"
			default:
				row.Label = "实施"
				row.Summary = "实施结果缺失或未识别；功能自测未核实。"
			}
		}
		if n.ID == "plan" || n.ID == "implement" {
			phase := "plan"
			if n.ID == "implement" {
				phase = "execute"
			}
			if expected := string(runmodel.DispatchFor(runmodel.TaskID(base.TaskID), runmodel.RunID(base.RunID), phase)); expected != row.DelegationID {
				row.DelegationID = ""
			}
		}
		out = append(out, row)
	}
	if cand == nil || cand.Task != runmodel.TaskID(base.TaskID) || string(cand.Run) != base.RunID || snapshot == "" {
		return out
	}
	for _, kind := range codingRequiredChecks {
		row := base
		row.Layer, row.Kind, row.Label, row.Status, row.Source = "L3", "sop_check", boardActivityNodes[kind].label, "missing", "taskruntime.sop_report"
		row.CandidateID, row.PatchDigest, row.SnapshotDigest = string(cand.ID), cand.PatchDigest, snapshot
		if kind == "behavior" && humanDecision {
			row.Label, row.Summary = "既有独立行为验收", "任务复核已更新行为验收记录，原机器结论需单独核对。"
			if reviewBound {
				row.Status, row.Source, row.Summary = "pass", "taskruntime.acceptance_review", "运行时记录既有行为验收通过。"
			}
		} else if check := sop.Checks[kind]; check != nil && check.CheckKind == kind &&
			check.SnapshotDigest == snapshot && check.PatchDigest == cand.PatchDigest {
			row.Status = string(check.Status)
			if check.Status == codingsop.CheckStatusHumanApproved {
				row.Status = "missing"
				row.Summary = "该项有人工复核记录，独立机器证据仍缺失。"
			}
		}
		out = append(out, row)
	}
	return out
}

func (r *boardActivityReader) priorEvidence(ctx context.Context, g goalbook.Goal, view taskruntime.TaskView) []activityEvidence {
	if view.Steer == nil {
		return nil
	}
	var out []activityEvidence
	for _, prior := range view.Steer.PriorEvidence {
		goalRevision, specRevision, bound := parseCodingGoalRevision(prior.GoalRevision)
		if !bound || goalRevision > g.Revision || specRevision == 0 || specRevision > g.SpecRevision ||
			!taskRunIDPattern.MatchString(string(prior.Run)) || !prior.Stage.Terminal() || prior.Attempt < 1 {
			continue
		}
		base := activityRow("L2", "historical_run", "历史运行", string(prior.Stage), "taskruntime.prior_run", strconv.FormatUint(prior.Revision, 10))
		base.TaskID, base.RunID, base.SpecRevision, base.Historical = view.ID, string(prior.Run), specRevision, true
		reviewSource, original := activityArchivedReview(view, prior)
		if reviewSource != "" {
			base.Status, base.Summary = string(reviewSource), activityHumanReviewLabels[reviewSource][0]
		} else if original != "" {
			base.Status, base.Summary = "inconclusive", "旧运行复核决定的来源无法核对。"
		}
		out = append(out, base)
		if prior.GrantEpoch != view.GrantEpoch {
			base.Layer, base.Kind, base.Status, base.Label = "L3", "historical_verification", "access_denied", "历史独立验收"
			out = append(out, base)
			continue
		}
		native := taskruntime.RunView{Run: prior.Run, GrantEpoch: prior.GrantEpoch, VerifierDigest: prior.VerifierDigest,
			RegisteredVerifierDigest: prior.RegisteredVerifierDigest}
		result := prior.Verification
		if original != "" {
			machine := *result
			machine.Verdict = original
			result = &machine
		}
		out = append(out, r.reportRows(ctx, view, &native, prior.Candidate, result, prior.SnapshotDigest, base, "历史独立验收", prior.IsCodingRetry(), original != "")...)
		if reviewSource != "" {
			out = append(out, activityHumanReviewRows(base, reviewSource, prior.Candidate, prior.SnapshotDigest)...)
		}
	}
	return out
}

func (r *boardActivityReader) reportRows(
	ctx context.Context, view taskruntime.TaskView, native *taskruntime.RunView, cand *runmodel.Candidate,
	result *runmodel.VerificationResult, snapshot string, row activityEvidence, label string, codingRetry, legacyMachineScope bool,
) []activityEvidence {
	row.Layer, row.Kind, row.Label, row.Status, row.Source = "L3", "independent_verification", label, "missing", "taskruntime.verification"
	row.DelegationID = ""
	if cand == nil || cand.Task != runmodel.TaskID(view.ID) || cand.Run != native.Run ||
		result == nil || !result.BelongsTo(*cand) || result.VerifierDigest != native.VerifierDigest || !result.Verdict.Known() {
		row.Summary = "暂无可核对的独立验收结果。"
		return []activityEvidence{row}
	}
	row.CandidateID, row.PatchDigest = string(cand.ID), cand.PatchDigest
	if verification.IsSHA256Hex(snapshot) {
		row.SnapshotDigest = snapshot
	}
	if native.GrantEpoch != view.GrantEpoch {
		row.Status, row.Summary = "access_denied", "运行的授权代次已变化。"
		return []activityEvidence{row}
	}
	if result.Verdict == runmodel.VerdictRejected {
		row.Status = "failed"
		row.Summary = "运行时记录独立验收失败，报告明细待核对。"
	} else {
		row.Summary = "缺少与本次候选同版的可核对报告。"
	}
	if !verification.IsSHA256Hex(result.ReportDigest) || result.Report == "" || !verification.IsSHA256Hex(cand.PatchDigest) {
		return []activityEvidence{row}
	}
	ws := r.service.tasks.workspaceForRoot(view.SourceRoot)
	if ws == nil || !r.service.tasks.deliveryVerifierRegistered(ws, native.RegisteredVerifierDigest, native.VerifierDigest) {
		row.Status, row.Summary = "missing", "原独立验收器登记已变化。"
		return []activityEvidence{row}
	}
	args := uiprotocol.ArtifactsGetArgs{TaskID: view.ID, Ref: result.Report, ExpectedRun: string(native.Run), ExpectedCandidateID: string(cand.ID),
		ExpectedPatchDigest: cand.PatchDigest, ExpectedVerifierDigest: result.VerifierDigest}
	purpose := artifactReadTask
	if codingRetry {
		purpose = artifactReadOptimizationReport
	}
	target, prob := resolveArtifactTargetFor(view, args, purpose)
	if prob != nil || target.binding.Kind != "report" || target.snapshot != snapshot {
		return []activityEvidence{row}
	}
	raw, verdict, ok := r.readReport(ctx, target.binding, *result, legacyMachineScope)
	if !ok {
		return []activityEvidence{row}
	}
	row.Source, row.Version = "verification.report", result.ReportDigest
	switch {
	case result.RequiredCheckSkipped || verdict == runmodel.VerdictInconclusive:
		row.Status, row.Summary = "inconclusive", "独立验收未能判定全部检查项。"
	case verdict == runmodel.VerdictVerified:
		row.Status, row.Summary = "verified", "报告覆盖已执行的独立检查。"
		if legacyMachineScope {
			row.Summary = "报告仅覆盖既有的独立检查。"
		}
	case verdict == runmodel.VerdictRejected:
		row.Status, row.Summary = "failed", "独立验收报告至少一项未通过。"
	}
	out := []activityEvidence{row}
	// Binding to the fixed host script is proved by the current run metadata. A
	// historical report keeps the verified script command and original profile digest.
	checks, err := verification.SummarizeBoundReport(raw, native.GoalAssertionCount > 0 || (native.RegisteredVerifierDigest != "" && native.RegisteredVerifierDigest != native.VerifierDigest))
	if err != nil {
		return out
	}
	for _, c := range checks {
		item := row
		item.Kind, item.Label, item.Status, item.Summary = c.Kind, historyText(c.Name, 256), c.Status, ""
		if item.Label == "" {
			item.Label = "独立检查"
		}
		if c.Kind == "goal_assertion" {
			item.Summary = "报告未记录实测值。"
		}
		out = append(out, item)
	}
	return out
}

func (r *boardActivityReader) readReport(ctx context.Context, binding verification.ArtifactBinding, result runmodel.VerificationResult, legacyMachineScope bool) ([]byte, runmodel.Verdict, bool) {
	reader, ok := r.service.tasks.cfg.Artifacts.(verification.BoundArtifactReader)
	if !ok {
		return nil, "", false
	}
	const maxReportBytes = 512 << 10
	var all bytes.Buffer
	for offset := uint64(0); ; {
		page, err := reader.ReadBoundArtifact(ctx, binding, offset)
		if err != nil || page.Run != binding.Run || page.CandidateID != binding.CandidateID ||
			!activityReportVerdictMatches(result.Verdict, page.ReportVerdict, legacyMachineScope) || page.ContentDigest != result.ReportDigest ||
			page.TotalBytes > maxReportBytes || all.Len()+len(page.Page.Data) > maxReportBytes {
			return nil, "", false
		}
		all.Write(page.Page.Data)
		if page.Page.EOF {
			verdict, digest, err := verification.VerifyReportContent(all.Bytes(), binding)
			return all.Bytes(), verdict, err == nil && verdict == page.ReportVerdict && digest == result.ReportDigest
		}
		if page.Page.Next != uint64(all.Len()) || page.Page.Next <= offset {
			return nil, "", false
		}
		offset = page.Page.Next
	}
}

// The runtime can mark the composite result inconclusive after the machine
// has written its report, when a supplement still lacks machine assertions.
func activityReportVerdictMatches(expected, actual runmodel.Verdict, legacyMachineScope bool) bool {
	return expected == actual || (legacyMachineScope && expected == runmodel.VerdictInconclusive && actual == runmodel.VerdictVerified)
}

func (r *boardActivityReader) recordedEvidence(ctx context.Context, g goalbook.Goal, current boardActivityRun) []activityEvidence {
	var out []activityEvidence
	records := make(map[string]goalbook.RunRecord, len(g.Runs))
	for i := len(g.Runs) - 1; i >= 0; i-- {
		record := g.Runs[i]
		if !r.recordReadable(ctx, g, record) {
			continue
		}
		records[record.RunID] = record
		row := activityRow("L2", "recorded_run", "已存运行回执", record.Status, "goalbook.run", formatCodingGoalRevision(record.GoalRevision, record.SpecRevision))
		row.TaskID, row.RunID, row.SpecRevision = record.TaskID, record.RunID, record.SpecRevision
		out = append(out, row)
	}
	currentCriteria := false
	for i := len(g.Deliveries) - 1; i >= 0; i-- {
		d := g.Deliveries[i]
		record, ok := records[d.RunID]
		if !ok || !activityDeliveryMatches(g, d, record) {
			continue
		}
		row := activityRow("L4", "delivery", "交付版本", string(d.Status), "goalbook.delivery", strconv.Itoa(d.Version))
		row.Ref, row.TaskID, row.RunID, row.SpecRevision = d.ID, d.TaskID, d.RunID, record.SpecRevision
		out = append(out, row)
		if d.Review != nil {
			decision := row
			decision.Kind, decision.Label, decision.Status, decision.Source = "user_delivery_decision", "用户交付决定", d.Review.Decision, "goalbook.delivery_review"
			decision.Summary = historyText(d.Review.Reason, 512)
			out = append(out, decision)
		}
		if i == len(g.Deliveries)-1 && r.canReadCriteria(g, d, record, current) {
			currentCriteria = true
			ws := r.service.tasks.workspaceForRoot(current.view.SourceRoot)
			out = append(out, activityCriteriaRows(r.service.assessDeliveryCriteria(g, d, ws, current.view), d, record)...)
		}
		if len(d.PendingChecks) > 0 || len(d.Conflicts) > 0 {
			row.Layer, row.Kind, row.Label, row.Status = "L3", "delivery_gaps", "交付缺证", "missing"
			row.Summary = fmt.Sprintf("待查 %d 项，冲突 %d 项。", len(d.PendingChecks), len(d.Conflicts))
			out = append(out, row)
		}
	}
	if !currentCriteria {
		for _, check := range g.RequiredChecks {
			row := activityRow("L3", "required_check", historyText(check.Label, 256), "missing", "goalbook.required_checks", strconv.FormatUint(g.SpecRevision, 10))
			row.Summary, row.SpecRevision = "暂无此项同版独立验收回执。", g.SpecRevision
			out = append(out, row)
		}
	}
	return out
}

func (r *boardActivityReader) recordReadable(ctx context.Context, g goalbook.Goal, record goalbook.RunRecord) bool {
	if record.RunID == "" || record.GoalRevision == 0 || record.GoalRevision > g.Revision || record.SpecRevision > g.SpecRevision {
		return false
	}
	if record.TaskID != "" {
		found := slices.ContainsFunc(g.TaskLinks, func(link goalbook.TaskLink) bool {
			return activityRecordMatches(link, record)
		})
		if !found {
			return false
		}
		if runtime := r.runtime(); runtime != nil {
			view, err := runtime.Get(ctx, record.TaskID)
			if err != nil || !r.taskInProject(view) {
				return false
			}
			if isCodingTaskView(view) {
				if codingTaskGoalID(view) != g.ID || (view.GoalID != "" && view.GoalID != g.ID) ||
					view.CodingInvocationID != record.InvocationID || view.CodingSuiteTarget != record.SuiteTarget {
					return false
				}
			} else if view.GoalID != g.ID {
				return false
			}
		}
	}
	return r.suiteStatus(ctx, record.SuiteID, record.SuiteRevision, record.SuiteTarget) == "available"
}

func (r *boardActivityReader) canReadCriteria(g goalbook.Goal, d goalbook.Delivery, record goalbook.RunRecord, current boardActivityRun) bool {
	if current.run == nil || current.view.Candidate == nil || current.view.CodingSOP == nil || current.view.ActiveRun != nil ||
		current.run.GrantEpoch != current.view.GrantEpoch || current.view.Candidate.Run != current.run.Run ||
		current.view.Candidate.Task != runmodel.TaskID(current.view.ID) || current.view.Candidate.PatchDigest != current.view.CodingSOP.PatchDigest ||
		d.TaskID != current.view.ID || d.RunID != codingGoalRunID(current.view) || record.SpecRevision != g.SpecRevision ||
		d.SourceRevision != string(current.run.Run) || !slices.Equal(d.RequiredChecks, g.RequiredChecks) {
		return false
	}
	binding := codingDeliveryReviewEvidence(d)
	return binding.CandidateID == string(current.view.Candidate.ID) &&
		binding.PatchDigest == current.view.Candidate.PatchDigest && binding.SnapshotDigest == current.view.CodingSOP.SnapshotDigest
}

func activityCriteriaRows(criteria []goalbook.DeliveryCriterionReview, d goalbook.Delivery, record goalbook.RunRecord) []activityEvidence {
	return mapSlice(criteria, func(c goalbook.DeliveryCriterionReview) activityEvidence {
		row := activityRow("L3", "required_check", historyText(c.Check.Label, 256), c.Status, "verification.criterion_receipt", c.ReceiptDigest)
		row.Ref, row.SpecRevision = d.ID, record.SpecRevision
		row.Summary = c.Reason
		if c.Binding != nil {
			row.TaskID, row.RunID = c.Binding.TaskID, c.Binding.RunID
			row.CandidateID, row.PatchDigest, row.SnapshotDigest = c.Binding.CandidateID, c.Binding.PatchDigest, c.Binding.SnapshotDigest
		}
		if c.ReceiptDigest == "" {
			row.Source, row.Version = "goalbook.delivery", strconv.Itoa(d.Version)
		}
		return row
	})
}

func (r *boardActivityReader) events(ctx context.Context, run boardActivityRun, seq uint64, limit int) ([]activityEvidence, uint64, bool) {
	if run.run.GrantEpoch != run.view.GrantEpoch {
		return nil, seq, false
	}
	var out []activityEvidence
	for range 4 {
		page, err := r.runtime().Events(ctx, run.view.ID, seq, 250)
		if err != nil {
			row := activityRow("L1", "action_record", "工具动作记录", "missing", "taskruntime.events", run.version())
			row.TaskID, row.RunID = run.view.ID, string(run.run.Run)
			return append(out, row), seq, false
		}
		for _, event := range page.Events {
			if len(out) == limit {
				return out, seq, true
			}
			seq = event.Seq
			if row, ok := activityToolRow(run, event); ok {
				out = append(out, row)
			}
		}
		if !page.HasMore || page.NextSeq < seq || ctx.Err() != nil {
			return out, seq, false
		}
	}
	return out, seq, true
}

func activityToolRow(run boardActivityRun, event taskruntime.EventView) (activityEvidence, bool) {
	tool := event.Tool
	taskID := runmodel.TaskID(run.view.ID)
	if tool == nil || event.Run != run.run.Run || event.Epoch != run.run.GrantEpoch ||
		(!tool.ValidFor(taskID, event.Run, "plan") && !tool.ValidFor(taskID, event.Run, "execute")) {
		return activityEvidence{}, false
	}
	row := activityRow("L1", "tool_action", "工具动作回执", string(tool.Status), "taskruntime.tool_receipt", strconv.FormatUint(event.Seq, 10))
	row.TaskID, row.RunID, row.DelegationID = string(taskID), string(event.Run), string(tool.Dispatch)
	row.Ref = string(tool.Call)
	return row, true
}
