package backend

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"teda/internal/builtins"
	"teda/internal/goalbook"
	"teda/internal/resource"
	"teda/internal/runmodel"
	"teda/internal/suitemcp"
	"teda/internal/taskruntime"
	"teda/internal/uiprotocol"
)

type boardActivityReader struct {
	service       *Service
	now           time.Time
	catalog       *resource.Service
	catalogOpened bool
	suites        map[activitySuiteBinding]string
}

type activitySuiteBinding struct {
	id, revision string
	target       resource.SuiteTarget
}

type boardActivityRun struct {
	link   goalbook.TaskLink
	view   taskruntime.TaskView
	run    *taskruntime.RunView
	record *goalbook.RunRecord
	status string
}

func newBoardActivityReader(s *Service) *boardActivityReader {
	return &boardActivityReader{service: s, now: s.interactionClockNow(), suites: map[activitySuiteBinding]string{}}
}

func (r *boardActivityReader) close() {
	if r.catalog != nil {
		_ = r.catalog.Close()
	}
}

func (r *boardActivityReader) readCatalog(ctx context.Context) *resource.Service {
	if !r.catalogOpened {
		r.catalogOpened = true
		r.catalog, _ = resource.OpenReadOnly(ctx, r.service.boardBuiltinsResourceDir())
	}
	return r.catalog
}

func (r *boardActivityReader) suiteStatus(ctx context.Context, suiteID, suiteRevision string, target resource.SuiteTarget) string {
	if suiteID == "" {
		return "available"
	}
	binding := activitySuiteBinding{id: suiteID, revision: suiteRevision, target: target}
	if status, ok := r.suites[binding]; ok {
		return status
	}
	status := r.readSuiteStatus(ctx, binding)
	r.suites[binding] = status
	return status
}

func (r *boardActivityReader) grantsStillCurrent(ctx context.Context) bool {
	for binding, status := range r.suites {
		if status == "available" && r.readSuiteStatus(ctx, binding) != status {
			return false
		}
	}
	return true
}

func (r *boardActivityReader) readSuiteStatus(ctx context.Context, binding activitySuiteBinding) string {
	target := binding.target
	pack, known := builtins.PackageID(binding.id)
	if !known {
		return "missing"
	}
	if r.readCatalog(ctx) == nil {
		return "missing"
	}
	caller := resource.Caller{Role: resource.RoleReader, WorkspaceID: r.service.boardWorkspaceID()}
	docs, err := r.catalog.Search(ctx, caller, resource.SearchRequest{Source: builtins.SourceBuiltin, PackageID: pack})
	if err != nil {
		return "missing"
	}
	if !slices.ContainsFunc(docs, func(doc resource.SearchItem) bool {
		return doc.Ref.PackageID == pack && strconv.Itoa(doc.Ref.Revision) == binding.revision
	}) {
		return "access_denied"
	}
	if target.Pin.InstallationID == "" {
		return "available"
	}
	if target.Scope.WorkspaceID != caller.WorkspaceID || target.Scope.Role != resource.RoleReader {
		return "access_denied"
	}
	handler := codingSuiteHandler
	if binding.id == uiprotocol.SuiteCustomerServiceID {
		handler = presalesSuiteHandler
	}
	if target.Pin.Version.Entry != handler.version.Entry {
		return "access_denied"
	}
	req := resource.SuiteResolveRequest{Capability: handler.version.Entry, Pin: &target.Pin, BusinessBindings: handler.grants}
	if r.service.cfg.SuiteBilling != nil {
		req.CheckEntitlement = r.service.cfg.SuiteBilling.CheckEntitlement
	}
	resolved, err := r.catalog.ResolveSuite(ctx, target.Scope, req)
	if err != nil {
		if p := suiteTargetProblem(err); p.Code == uiprotocol.CodeAccessDenied {
			return "access_denied"
		}
		return "missing"
	}
	if resolved.Pin != target.Pin || resolved.ManifestRef != target.Manifest || resolved.PackageDigest != target.PackageDigest {
		return "missing"
	}
	return "available"
}

func (r *boardActivityReader) currentRun(ctx context.Context, g goalbook.Goal) boardActivityRun {
	link, ok := g.ActiveTaskLink()
	if !ok {
		if g.Status != goalbook.GoalCanceled && len(g.TaskLinks) > 0 {
			return boardActivityRun{status: "stale_binding"}
		}
		for i := len(g.Runs) - 1; i >= 0 && g.Status != goalbook.GoalCanceled; i-- {
			record := g.Runs[i]
			if record.TaskID == "" && record.SpecRevision == g.SpecRevision && r.recordReadable(ctx, g, record) {
				return boardActivityRun{record: &record, status: record.Status}
			}
		}
		return boardActivityRun{}
	}
	result := boardActivityRun{link: link, status: "missing"}
	if status := r.suiteStatus(ctx, link.SuiteID, link.SuiteRevision, resource.SuiteTarget{}); status != "available" {
		result.status = status
		return result
	}
	runtime := r.runtime()
	if runtime == nil {
		if record, ok := latestPersistedTaskRun(g, link.TaskID); ok && record.FinishedAt != nil &&
			activityRecordMatches(link, record) && (record.SpecRevision == g.SpecRevision || record.SpecRevision == 0) {
			if status := r.suiteStatus(ctx, link.SuiteID, link.SuiteRevision, record.SuiteTarget); status != "available" {
				result.status = status
			} else {
				result.record, result.status = &record, record.Status
			}
		}
		return result
	}
	view, err := runtime.Get(ctx, link.TaskID)
	if err != nil {
		return result
	}
	if !r.taskInProject(view) || !activityTaskMatches(g, link, view) {
		result.status = "stale_binding"
		return result
	}
	if status := r.suiteStatus(ctx, link.SuiteID, link.SuiteRevision, view.CodingSuiteTarget); status != "available" {
		result.status = status
		return result
	}
	run := view.ActiveRun
	if run == nil {
		run = view.LastRun
	}
	if run == nil || !taskRunIDPattern.MatchString(string(run.Run)) || run.GrantEpoch > view.GrantEpoch ||
		(view.ActiveRun != nil && run.GrantEpoch != view.GrantEpoch) {
		return result
	}
	result.run, result.view, result.status = run, view, string(view.Stage)
	if view.Failure != nil && view.Failure.Kind == taskruntime.FailureStorageError {
		result.status = string(taskruntime.StageReconciling)
	}
	return result
}

func (r *boardActivityReader) runtime() *taskruntime.Runtime {
	if r.service.tasks == nil {
		return nil
	}
	return r.service.tasks.cfg.Runtime
}

func (r *boardActivityReader) taskInProject(view taskruntime.TaskView) bool {
	tasks := r.service.tasks
	ws := tasks.workspaceForRoot(view.SourceRoot)
	root := r.service.reviewedGoalRoot()
	if ws == nil || root == "" || ws.Root != root || cleanRealPath(view.SourceRoot) != root {
		return false
	}
	// Managed instances can keep their board root separate from the project.
	// The admitted source path is the registered root or its original alias.
	source := filepath.Clean(view.SourceRoot)
	alias, registered := tasks.workspaceAliases[ws.Ref]
	return source == root || (registered && source == filepath.Clean(alias.path))
}

func activityTaskMatches(g goalbook.Goal, link goalbook.TaskLink, view taskruntime.TaskView) bool {
	if view.ID != link.TaskID || link.GoalRevision > g.Revision || (link.SpecRevision != 0 && link.SpecRevision != g.SpecRevision) {
		return false
	}
	if !isCodingTaskView(view) {
		return view.GoalID == g.ID && link.SuiteID == "" && link.SpecRevision == g.SpecRevision
	}
	rev, spec, ok := parseCodingGoalRevision(codingTaskGoalRevision(view))
	return g.ID == codingTaskGoalID(view) && (view.GoalID == "" || g.ID == view.GoalID) &&
		link.SuiteID == codingSuiteID && link.SuiteRevision == codingSuiteRevision &&
		link.InvocationID == view.CodingInvocationID && ok && rev <= link.GoalRevision &&
		(spec == g.SpecRevision || (spec == 0 && link.SpecRevision == g.SpecRevision))
}

func activityRecordMatches(link goalbook.TaskLink, record goalbook.RunRecord) bool {
	return record.RunID != "" && record.TaskID == link.TaskID && record.InvocationID == link.InvocationID &&
		record.SuiteID == link.SuiteID && record.SuiteRevision == link.SuiteRevision &&
		(record.SpecRevision == link.SpecRevision || record.SpecRevision == 0 || link.SpecRevision == 0)
}

func (r *boardActivityReader) runBindingStillCurrent(ctx context.Context, run boardActivityRun) bool {
	if run.run == nil {
		return true
	}
	view, err := r.runtime().Get(ctx, run.view.ID)
	if err != nil || view.Revision != run.view.Revision || view.GrantEpoch != run.view.GrantEpoch ||
		view.CodingSuiteTarget != run.view.CodingSuiteTarget || !r.taskInProject(view) {
		return false
	}
	current := view.ActiveRun
	if current == nil {
		current = view.LastRun
	}
	return current != nil && current.Run == run.run.Run && current.GrantEpoch == run.run.GrantEpoch
}

func (r boardActivityRun) version() string {
	if r.run != nil {
		return strconv.FormatUint(r.view.Revision, 10)
	}
	if r.record != nil {
		return formatCodingGoalRevision(r.record.GoalRevision, r.record.SpecRevision)
	}
	return ""
}

func (r boardActivityRun) epoch() uint64 { return r.view.GrantEpoch }

var boardActivityStages = map[string][2]string{
	"starting":            {"准备受管运行", "等待运行开始"},
	"running":             {"受管执行中", "等待执行结果"},
	"freezing":            {"冻结本次候选", "等待候选冻结"},
	"verifying":           {"正在独立验收", "等待独立验收回执"},
	"cancel_requested":    {"停止处理中", "等待停止确认"},
	"pause_requested":     {"暂停处理中", "等待暂停确认"},
	"paused":              {"运行已暂停", "核对原运行后决定是否继续"},
	"pending_review":      {"待补充复核", "核对缺失的验收项"},
	"reconciling":         {"运行待核对", "核对原运行的最后可信状态"},
	"failed":              {"运行失败", "打开详情核对失败记录"},
	"verification_failed": {"独立验收失败", "打开详情核对失败的候选和验收项"},
	"rejected":            {"独立验收失败", "打开详情核对失败的候选和验收项"},
	"succeeded":           {"本次运行已结束", "核对交付与独立验收范围"},
	"passed":              {"本次运行已结束", "核对交付与独立验收范围"},
	"canceled":            {"运行已取消", "核对原目标及已记录的结果"},
	"missing":             {"运行证据缺失", "核对原运行或连接原受管后台"},
	"stale_binding":       {"运行关联已失效", "核对目标修订和原运行"},
	"access_denied":       {"运行证据无权查看", "核对当前工程的访问授权"},
}

func failedActivityStatus(status string) bool {
	switch status {
	case "failed", "verification_failed", "rejected", "fail", "timed_out", "blocked", "env_error", "inconclusive", "conflict", "orphaned":
		return true
	}
	return false
}

func (r *boardActivityReader) summary(ctx context.Context, g goalbook.Goal, run boardActivityRun) uiprotocol.BoardActivityGoal {
	title := historyText(g.Title, chatHistoryMaxTitle)
	if title == "" {
		title = "未命名目标"
	}
	out := uiprotocol.BoardActivityGoal{
		GoalID: g.ID, Revision: g.Revision, SpecRevision: g.SpecRevision, Title: title,
		Status: string(g.Status), StatusLabel: enumLabel(goalStatusLabels, g.Status), Lane: "working",
	}
	preview := uiprotocol.TaskGoalTitle(sanitizeChatHistoryText(g.Objective))
	if preview != out.Title {
		out.ObjectivePreview = preview
	}
	delivery := r.activityDeliveryForRun(ctx, g, run)
	if g.Status == goalbook.GoalCanceled || (g.Status == goalbook.GoalCompleted && delivery == nil) {
		out.Lane = "done"
		out.Failed = failedActivityStatus(run.status)
		return out
	}
	if stage, ok := boardActivityStages[run.status]; ok {
		out.Status, out.StatusLabel, out.NextStep = run.status, stage[0], stage[1]
		out.Failed = failedActivityStatus(run.status)
	}
	review := activityTaskReview(run.view, run.run)
	reviewSource := activityTaskReviewSource(run.view)
	if reviewSource != "" {
		if review != nil {
			label := activityHumanReviewLabels[reviewSource]
			out.StatusLabel, out.NextStep = label[0], label[1]
		} else {
			out.StatusLabel, out.NextStep = "任务复核证据无法核对", "核对原任务候选与当前授权"
		}
	}
	if node, ok := run.runningNode(); ok {
		out.CurrentAction = node.label
	} else if run.run != nil && run.view.ActiveRun != nil {
		if last := run.view.LatestActivity; last != nil && last.Run == string(run.run.Run) && last.GrantEpoch == run.view.GrantEpoch {
			switch runmodel.EventKind(last.Kind) {
			case runmodel.EventCommandStarted:
				out.CurrentAction = "工具动作已开始"
			case runmodel.EventCommandFinished:
				out.CurrentAction = "工具动作已有回执"
			}
		}
	}
	pending := r.pending(ctx, g, run)
	out.PendingCount = len(pending)
	switch {
	case delivery != nil && delivery.Review != nil && delivery.Review.Decision == goalbook.DeliveryAccepted:
		out.Status, out.StatusLabel, out.Lane = "accepted", fmt.Sprintf("交付第 %d 版已签收", delivery.Version), "done"
		out.NextStep, out.PendingCount = "", 0
	case delivery != nil && delivery.Review != nil && delivery.Review.Decision == goalbook.DeliveryReturned:
		out.Status, out.StatusLabel, out.NextStep = "returned", fmt.Sprintf("交付第 %d 版已退回", delivery.Version), "查看退回决定与该版证据"
		if len(pending) > 0 {
			out.Lane, out.NextStep = "need", pending[0]
		}
	case g.Status == goalbook.GoalCompleted:
		out.Status, out.StatusLabel, out.Lane = string(g.Status), enumLabel(goalStatusLabels, g.Status), "done"
		out.NextStep, out.PendingCount = "", 0
	case len(pending) > 0:
		out.Lane, out.NextStep = "need", pending[0]
		if !out.Failed {
			out.Status, out.StatusLabel = "awaiting_user", "等待用户处理"
		}
	case delivery != nil && r.deliveryDecisionReady(g, *delivery, run):
		out.Status, out.StatusLabel = "delivery_pending", fmt.Sprintf("交付第 %d 版待决定", delivery.Version)
		out.Lane, out.NextStep, out.PendingCount = "need", "核对同版独立验收后决定接受或退回交付", 1
		if review != nil {
			out.NextStep = "任务人工复核已通过。核对同版证据后决定接受或退回交付"
		}
	case r.retryAvailable(g, run):
		out.Lane, out.NextStep = "need", "核对失败证据后确认是否重试原任务"
		if review != nil && reviewSource == runmodel.VerificationSourceHumanRejected {
			out.NextStep = "核对人工驳回及同版证据后确认是否重试原任务"
		}
	case r.canReviewDraft(ctx, g, run):
		out.Lane, out.NextStep = "need", "核对目标草稿、约束和验收标准"
	case delivery == nil && run.run != nil && codingDeliverable(run.view):
		out.Status, out.StatusLabel = "delivery_unrecorded", "交付尚未登记"
		out.NextStep = "查看本次运行和独立验收记录"
		if review != nil {
			out.StatusLabel = "任务人工复核已通过，交付尚未登记"
			out.NextStep = activityHumanReviewLabels[reviewSource][1]
		}
	case (run.run != nil && run.view.Stage.Terminal()) || (run.record != nil && run.record.FinishedAt != nil):
		out.Lane = "done"
	case run.status == "" && len(g.TaskLinks) == 0 && len(g.Runs) == 0 && g.Status == goalbook.GoalActive:
		out.Status, out.StatusLabel, out.NextStep = "not_started", "尚未启动", "查看原目标或已有方案"
	}
	return out
}

func (r *boardActivityReader) pending(ctx context.Context, g goalbook.Goal, run boardActivityRun) []string {
	var items []string
	if q := g.PendingQuestion; q != nil && q.Status == goalbook.QuestionPending &&
		q.GoalID == g.ID && q.TopicID == g.TopicID && q.SpecRevision == g.SpecRevision &&
		(q.ExpiresAt == nil || r.now.Before(*q.ExpiresAt)) && r.questionReadable(ctx, g, *q) {
		items = append(items, "回答目标的待答问题")
	}
	if g.Status != goalbook.GoalActive {
		return items
	}
	for _, approval := range g.Approvals {
		if approval.GoalID == g.ID && approval.GoalRevision > 0 && approval.GoalRevision < g.Revision &&
			approval.Decision == goalbook.ApprovalPending {
			items = append(items, "核对待批准事项")
		}
	}
	if run.run == nil || run.run.GrantEpoch != run.view.GrantEpoch {
		return items
	}
	if b := run.view.Budget; b != nil && b.PendingAlert != nil {
		a := b.PendingAlert
		if a.Run == run.run.Run && a.GrantEpoch == run.view.GrantEpoch && a.Status == taskruntime.BudgetAlertPending {
			items = append(items, "处理原运行的预算提醒")
		}
	}
	for _, p := range run.view.Pending {
		if p.Run == run.run.Run && p.GrantEpoch == run.view.GrantEpoch && p.Decision == nil && p.Reason == "" {
			items = append(items, "核对原运行的待审批权限")
		}
	}
	if run.view.Stage == taskruntime.StagePendingReview {
		items = append(items, "核对候选及缺失的独立验收")
	}
	return items
}

func (r *boardActivityReader) questionReadable(ctx context.Context, g goalbook.Goal, q goalbook.Question) bool {
	if q.Kind == goalbook.QuestionSecret || q.Secret != nil || q.SecretDelivery != nil {
		return false
	}
	c := q.Continuation
	if c == nil {
		return true
	}
	if g.Suite == nil || c.SuiteID != g.Suite.SuiteID || c.SuiteRevision != g.Suite.SuiteRevision {
		return false
	}
	catalog := r.readCatalog(ctx)
	return catalog != nil && suitemcp.VerifyPlanningGrant(ctx, catalog,
		r.service.goalPlanningBinding(g, c.QuestionWait, c.InvocationID, c.OriginalRevision), c.GrantDigest) == nil
}

func (r *boardActivityReader) activityDeliveryForRun(ctx context.Context, g goalbook.Goal, run boardActivityRun) *goalbook.Delivery {
	if len(g.Deliveries) == 0 || g.Status == goalbook.GoalCanceled {
		return nil
	}
	d := &g.Deliveries[len(g.Deliveries)-1]
	record, ok := findGoalRun(g, d.RunID)
	if !ok || record.SpecRevision != g.SpecRevision || !activityDeliveryMatches(g, *d, record) ||
		!r.recordReadable(ctx, g, record) {
		return nil
	}
	if run.record != nil && run.record.RunID == d.RunID {
		return d
	}
	if run.run == nil || run.view.ActiveRun != nil || run.view.Stage != taskruntime.StageSucceeded ||
		run.run.GrantEpoch != run.view.GrantEpoch || d.TaskID != run.view.ID ||
		d.RunID != codingGoalRunID(run.view) || (d.SourceRevision != "" && d.SourceRevision != string(run.run.Run)) {
		return nil
	}
	return d
}

func activityDeliveryMatches(g goalbook.Goal, d goalbook.Delivery, record goalbook.RunRecord) bool {
	return d.RunID == record.RunID && d.TaskID == record.TaskID && d.InvocationID == record.InvocationID &&
		d.SuiteID == record.SuiteID && d.SuiteRevision == record.SuiteRevision && d.SuiteTarget == record.SuiteTarget &&
		d.GoalRevision >= record.GoalRevision && d.GoalRevision <= g.Revision &&
		record.FinishedAt != nil && isCodingRunSucceededStatus(record.Status)
}

func (r *boardActivityReader) deliveryDecisionReady(g goalbook.Goal, d goalbook.Delivery, run boardActivityRun) bool {
	if g.Status != goalbook.GoalActive || run.run == nil || run.status != string(taskruntime.StageSucceeded) {
		return false
	}
	snap := &boardCodingSnapshot{views: map[string]taskruntime.TaskView{run.view.ID: run.view}}
	_, _, blocked := r.service.codingDeliveryReviewTarget(g, d, snap)
	return blocked == nil
}

func (r *boardActivityReader) retryAvailable(g goalbook.Goal, run boardActivityRun) bool {
	if g.Status != goalbook.GoalActive || !failedActivityStatus(run.status) || run.run == nil ||
		run.view.ActiveRun != nil || run.view.LastRun == nil || run.run.GrantEpoch != run.view.GrantEpoch ||
		r.service.tasks == nil || len(r.service.tasks.cfg.Workspaces) != 1 {
		return false
	}
	lifecycle, err := r.runtime().LifecycleSnapshot(run.view.SourceRoot)
	return err == nil && !slices.ContainsFunc(lifecycle.Tasks, func(task taskruntime.LifecycleEvent) bool {
		return task.TaskID != run.view.ID && task.Phase.Active() && task.Phase != taskruntime.StagePaused && task.Phase != taskruntime.StagePendingReview
	})
}

func (r *boardActivityReader) canReviewDraft(ctx context.Context, g goalbook.Goal, run boardActivityRun) bool {
	if g.Status != goalbook.GoalDraft || strings.TrimSpace(g.Objective) == "" || len(g.TaskLinks) != 0 || len(g.Runs) != 0 || run.status != "" {
		return false
	}
	return g.Suite == nil || r.suiteStatus(ctx, g.Suite.SuiteID, g.Suite.SuiteRevision, resource.SuiteTarget{}) == "available"
}

type boardActivityNode struct {
	label string
	layer string
}

var boardActivityNodes = map[string]boardActivityNode{
	"brief":     {"核对目标说明", "L2"},
	"baseline":  {"检查工作区基线", "L2"},
	"rules":     {"读取已授权规则", "L2"},
	"plan":      {"编排实施步骤", "L2"},
	"approve":   {"等待变更批准", "L2"},
	"before":    {"检查改动前基线", "L2"},
	"implement": {"实施改动并自测", "L2"},
	"freeze":    {"冻结候选", "L2"},
	"bind":      {"绑定验收候选", "L3"},
	"behavior":  {"独立行为验收", "L3"},
	"spec":      {"独立目标与范围验收", "L3"},
	"standards": {"独立工程规范验收", "L3"},
	"verdict":   {"独立验收汇总", "L3"},
}

func (r boardActivityRun) runningNode() (boardActivityNode, bool) {
	if r.run != nil && r.view.CodingSOP != nil && r.view.ActiveRun != nil {
		for _, n := range r.view.CodingSOP.Nodes {
			if node, ok := boardActivityNodes[n.ID]; ok && n.Status == "running" {
				return node, true
			}
		}
	}
	return boardActivityNode{}, false
}

const (
	boardActivityFactMaxBytes   = 2048
	boardActivityFactClipNotice = "\n…（内容已截断，请打开原目标详情查看完整内容。）"
)

func (r *boardActivityReader) facts(g goalbook.Goal, run boardActivityRun) []uiprotocol.BoardActivityFact {
	specVersion := strconv.FormatUint(g.SpecRevision, 10)
	fact := func(key, label, value, source, version string) uiprotocol.BoardActivityFact {
		limit := boardActivityFactMaxBytes
		if key == "what_goal" {
			limit = uiprotocol.TaskGoalMaxBytes
		}
		value = sanitizeChatHistoryText(value)
		if len(value) > limit {
			value = clipChatHistory(value, limit-len(boardActivityFactClipNotice)) + boardActivityFactClipNotice
		}
		if value == "" {
			value = "未记录"
		}
		return uiprotocol.BoardActivityFact{Key: key, Label: label, Value: value, Source: source, Version: version}
	}
	var checks, methods []string
	for _, check := range g.RequiredChecks {
		checks = append(checks, check.Label+"（"+check.Scope+"）")
		methods = append(methods, check.Label+" · "+check.VerifierRef)
	}
	what := slices.Concat(g.Acceptance, checks)
	how := ""
	who := ""
	if run.run != nil || run.record != nil {
		who = run.link.Agent
		if g.Suite != nil {
			how = g.Suite.SuiteID + " " + g.Suite.SuiteRevision
		}
	}
	if node, ok := run.runningNode(); ok {
		how = strings.TrimSpace(how + " · " + node.label)
	}
	usage := activityRunUsage(run)
	verifyFact := fact("how_to_measure", "独立核验办法", strings.Join(methods, "；"), "goalbook.required_checks", specVersion)
	if len(methods) == 0 && run.run != nil && run.view.VerifierRef != "" {
		method := "独立验收档位 " + run.view.VerifierRef
		if count := run.run.GoalAssertionCount; count > 0 {
			method += fmt.Sprintf("，已绑定 %d 项目标断言", count)
		}
		verifyFact = fact("how_to_measure", "独立核验办法", method, "taskruntime.verifier", run.run.VerifierDigest)
	}
	return []uiprotocol.BoardActivityFact{
		fact("what_goal", "目标", g.Objective, "goalbook.goal", specVersion),
		fact("what_standard", "验收标准", strings.Join(what, "；"), "goalbook.goal", specVersion),
		fact("who", "执行者", who, "goalbook.task_link", specVersion),
		fact("when", "目标创建时间", stamp(g.CreatedAt), "goalbook.goal", specVersion),
		fact("where", "工程", r.service.label, "workspace", r.service.boardWorkspaceID()),
		fact("why", "原因", "", "goalbook.goal", specVersion),
		fact("how", "做法", how, "taskruntime", run.version()),
		fact("how_much", "本次运行投入", usage, "taskruntime.usage", run.version()),
		verifyFact,
		fact("constraints", "约束", strings.Join(g.Constraints, "；"), "goalbook.goal", specVersion),
	}
}

func activityRunUsage(run boardActivityRun) string {
	if run.run == nil || run.view.Usage == nil {
		return ""
	}
	var attempts, unknown int
	var amounts []string
	for _, a := range run.view.Usage.Attempts {
		if a.Run != run.run.Run {
			continue
		}
		attempts++
		if a.Reference.Known {
			amounts = append(amounts, fmt.Sprintf("%s %d.%06d%06d", a.Reference.Currency, a.Reference.Micros/1_000_000,
				a.Reference.Micros%1_000_000, a.Reference.NanoMicros))
		} else {
			unknown++
		}
	}
	if attempts == 0 {
		return ""
	}
	value := fmt.Sprintf("已记录 %d 个用量阶段", attempts)
	if len(amounts) > 0 {
		value += "，参考金额 " + strings.Join(amounts, " / ")
	}
	if unknown > 0 {
		value += fmt.Sprintf("，%d 项计量未知", unknown)
	}
	return value
}

func activityDispatch(task string, run runmodel.RunID, actual runmodel.DispatchID) string {
	if actual != "" && (actual == runmodel.DispatchFor(runmodel.TaskID(task), run, "plan") ||
		actual == runmodel.DispatchFor(runmodel.TaskID(task), run, "execute")) {
		return string(actual)
	}
	return ""
}
