package backend

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"teda/internal/builtins"
	"teda/internal/codingsop"
	"teda/internal/goalbook"
	"teda/internal/resource"
	"teda/internal/runmodel"
	"teda/internal/taskruntime"
	"teda/internal/uiprotocol"
)

const (
	codingSuiteID          = "teda/coding"
	codingSuiteRevision    = "1"
	codingSuiteRevisionInt = 1
	codingReleaseRef       = "teda/coding@1"
)

var codingRequiredChecks = [...]string{"behavior", "spec", "standards"}

// testBeforeCodingLink 仅用于包内测试注入 submitWithSpec 与 LinkTask 之间的并发目标修改。
var (
	testBeforeCodingLinkMu sync.RWMutex
	testBeforeCodingLink   func(goalID, taskID string)
)

func setTestBeforeCodingLink(fn func(goalID, taskID string)) {
	testBeforeCodingLinkMu.Lock()
	testBeforeCodingLink = fn
	testBeforeCodingLinkMu.Unlock()
}

func runTestBeforeCodingLink(goalID, taskID string) {
	testBeforeCodingLinkMu.RLock()
	fn := testBeforeCodingLink
	testBeforeCodingLinkMu.RUnlock()
	if fn != nil {
		fn(goalID, taskID)
	}
}

type codingGoalLockEntry struct {
	slot chan struct{}
	refs int
}

var codingGoalLocks = struct {
	mu      sync.Mutex
	entries map[string]*codingGoalLockEntry
}{
	entries: make(map[string]*codingGoalLockEntry),
}

// lockCodingGoal 串行化同一工作区同一目标的编码绑定与结果同步，避免并发写冲突。
func lockCodingGoal(key string) func() {
	unlock, _ := lockCodingGoalContext(context.Background(), key)
	return unlock
}

func lockCodingGoalContext(ctx context.Context, key string) (func(), error) {
	codingGoalLocks.mu.Lock()
	entry := codingGoalLocks.entries[key]
	if entry == nil {
		entry = &codingGoalLockEntry{slot: make(chan struct{}, 1)}
		codingGoalLocks.entries[key] = entry
	}
	entry.refs++
	codingGoalLocks.mu.Unlock()

	releaseRef := func() {
		codingGoalLocks.mu.Lock()
		entry.refs--
		if entry.refs == 0 {
			delete(codingGoalLocks.entries, key)
		}
		codingGoalLocks.mu.Unlock()
	}
	select {
	case entry.slot <- struct{}{}:
		return func() {
			<-entry.slot
			releaseRef()
		}, nil
	case <-ctx.Done():
		releaseRef()
		return nil, ctx.Err()
	}
}

type codingBoardBinding struct {
	store    *goalbook.Store
	goal     goalbook.Goal
	spec     *runmodel.CodingSOPSpec
	replayed bool
	prevTask string
}

// projectTaskDetailArtifactsForView 在旧响应视图下省略修订 2 新增的产物绑定字段，避免破坏修订 1 严格解码。
func projectTaskDetailArtifactsForView(ctx context.Context, out uiprotocol.TaskDetailOut) uiprotocol.TaskDetailOut {
	if responseViewOf(ctx) != viewLegacy || len(out.Artifacts) == 0 {
		return out
	}
	arts := make([]uiprotocol.TaskArtifactOut, len(out.Artifacts))
	copy(arts, out.Artifacts)
	for i := range arts {
		arts[i].CandidateID = ""
		arts[i].Run = ""
		arts[i].Baseline = ""
		arts[i].VerifierDigest = ""
		arts[i].SnapshotDigest = ""
	}
	out.Artifacts = arts
	return out
}

// submitTask 处理 ui.tasks.submit：未绑定目标板时保持原行为；绑定 F2 编码套件目标时执行严格核验与关联。
// 无论普通入口、Board 入口还是旧客户端，后端均严格校验工程与验收器的绑定关系，不允许绕过。
func (s *Service) submitTask(ctx context.Context, args uiprotocol.TasksSubmitArgs) (uiprotocol.TaskDetailOut, *uiprotocol.Problem) {
	return s.submitTaskWithOptions(ctx, args, taskSubmitOptions{})
}

// submitTaskWithOptions 是 ui.tasks.submit 与 ui.goals.start 共用的严格提交入口。
// 目标断言只能经内部 opts 传入，HTTP/MCP 入参无法构造；绑定档位只进入本次任务规格。
func (s *Service) submitTaskWithOptions(ctx context.Context, args uiprotocol.TasksSubmitArgs, opts taskSubmitOptions) (uiprotocol.TaskDetailOut, *uiprotocol.Problem) {
	var out uiprotocol.TaskDetailOut
	t := s.tasks
	if prob := t.require(); prob != nil {
		return out, prob
	}
	if prob := guardInstance(t.instanceID, args.ExpectedBackendInstanceID); prob != nil {
		return out, prob
	}
	if responseViewOf(ctx) == viewLegacy && strings.TrimSpace(args.ExpectedConfigRevision) != "" {
		return out, taskInvalid("expected_config_revision 需要 " + uiprotocol.UIRevisionHeader + ": " + uiprotocol.UIRevisionCurrent + "。")
	}
	if responseViewOf(ctx) == viewLegacy && args.BudgetPolicy != nil {
		return out, taskInvalid("budget_policy 需要 " + uiprotocol.UIRevisionHeader + ": " + uiprotocol.UIRevisionCurrent + "。")
	}
	budgetPolicy, prob := s.resolveStartBudgetPolicy(ctx, args.BudgetPolicy)
	if prob != nil {
		return out, prob
	}
	boardGoalID := strings.TrimSpace(args.BoardGoalID)
	if boardGoalID == "" && args.BoardGoalRevision == 0 {
		view, _, prob := t.submitWithSpec(ctx, args, nil, budgetPolicy)
		if prob != nil {
			return out, prob
		}
		s.syncTaskBudgetTracking(view)
		return projectTaskDetailArtifactsForView(ctx, s.enrichTaskDetail(ctx, view, false)), nil
	}
	if boardGoalID == "" || args.BoardGoalRevision == 0 {
		return out, taskInvalid("board_goal_id 与 board_goal_revision 必须同时提供。")
	}
	if prob := s.guardBoardWritable(); prob != nil {
		return out, prob
	}
	ws, ver, _, prob := t.validateSelection(args)
	if prob != nil {
		return out, prob
	}

	unlock := lockCodingGoal(s.boardWorkspaceID() + ":" + boardGoalID)
	defer unlock()

	// 目标断言绑定必须仍对应当前登记档位；绑定结果只用于本次任务的验收与编码计划允许范围，
	// 不覆盖全局验收器，也不扩大其他任务或用户的登记范围。
	verificationProfile := ver.Profile
	if opts.verification != nil {
		bound := *opts.verification
		if len(bound.GoalAssertions) > 0 &&
			(bound.RegisteredDigest == "" || bound.RegisteredDigest != verifierRegisteredDigest(ver.Profile)) {
			return out, problem(uiprotocol.CodeRegistrationChanged, "验收档位登记已变化，不能按原绑定提交目标断言，请刷新后重新确认。", false)
		}
		verificationProfile = bound
	}

	binding, prob := s.prepareCodingBoardSubmit(ctx, args, boardGoalID, ws, verificationProfile, opts.confirmedPlanDigest)
	if prob != nil {
		return out, prob
	}
	view, profile, prob := t.submitWithSpecOptions(ctx, args, binding.spec, budgetPolicy, taskSubmitOptions{
		verification: opts.verification,
		reviewedGoal: opts.reviewedGoal,
		replayOnly:   binding.replayed,
		beforeSubmit: func() *uiprotocol.Problem {
			return s.admitCodingCall(ctx, args, binding)
		},
		submitUncertain: func() { s.noteCodingSubmitUncertain(ctx, binding, args.CommandID) },
	})
	if prob != nil {
		return out, prob
	}
	if view.CodingSOP != nil && view.CodingSOP.GoalID != "" && view.CodingSOP.GoalID != binding.goal.ID {
		return out, problem(uiprotocol.CodeConflict, "同一 command_id 已绑定到其他目标，拒绝跨目标重绑。", false)
	}
	if binding.replayed {
		if binding.prevTask != view.ID {
			return out, problem(uiprotocol.CodeConflict, "原启动回执的任务身份不一致。", false)
		}
		return projectTaskDetailArtifactsForView(ctx, s.enrichTaskDetail(ctx, view, false)), nil
	}
	runTestBeforeCodingLink(binding.goal.ID, view.ID)
	if prob := linkCodingBoardTask(binding.store, binding.goal, args.BoardGoalRevision, args.CommandID, view.ID, profile.Agent, binding.spec.InvocationID); prob != nil {
		s.abortUnlinkedCodingTask(ctx, args.CommandID, view)
		return out, prob
	}
	s.syncTaskBudgetTracking(view)
	return projectTaskDetailArtifactsForView(ctx, s.enrichTaskDetail(ctx, view, false)), nil
}

// getTask 处理 ui.tasks.get，并在编码套件 DAG 进入终态后幂等同步运行记录与可追溯交付到 goalbook。
// 仅在当前视图修订且任务属于当前授权工作区时附带兼容可选的参考用量与任务预算投影。
func (s *Service) getTask(ctx context.Context, args uiprotocol.TasksGetArgs) (uiprotocol.TaskDetailOut, *uiprotocol.Problem) {
	var out uiprotocol.TaskDetailOut
	t := s.tasks
	if prob := t.require(); prob != nil {
		return out, prob
	}
	if args.VerifyReport && responseViewOf(ctx) == viewLegacy {
		return out, taskInvalid("verify_report 需要 " + uiprotocol.UIRevisionHeader + ": " + uiprotocol.UIRevisionCurrent + "。")
	}
	view, prob := t.loadTask(ctx, args.TaskID)
	if prob != nil {
		return out, prob
	}
	s.syncCodingTaskToBoard(view)
	out = s.enrichTaskDetail(ctx, view, true)
	if args.VerifyReport && out.Verification != nil {
		out.Verification.ReportDigestMatched = s.currentCodingReportDigestMatches(ctx, view)
	}
	return s.enrichTaskDetailC1(ctx, projectTaskDetailArtifactsForView(ctx, out)), nil
}

func (s *Service) currentCodingReportDigestMatches(ctx context.Context, view taskruntime.TaskView) bool {
	run := view.LastRun
	if !view.Stage.Terminal() || view.ActiveRun != nil || run == nil || run.GrantEpoch == 0 || run.GrantEpoch != view.GrantEpoch ||
		view.Candidate == nil || view.Candidate.Run != run.Run || !s.codingTaskBelongsToGoal(view, view.CodingGoalID) ||
		s.checkCodingSuiteAccess(ctx) != nil || s.recheckCodingBusinessSuite(ctx, view.CodingSuiteTarget) != nil {
		return false
	}
	return s.readOptimizationReport(ctx, view, run, *view.Candidate, view.Verification) &&
		s.optimizationTaskCurrent(ctx, view)
}

// respondTask 处理 ui.tasks.respond：对绑定目标板的编码任务放行审批前实时核验目标状态与规格修订，
// 目标已修订、取消、撤权或有待答问题时拒绝放行并关闭该等待审批的运行。
func (s *Service) respondTask(ctx context.Context, args uiprotocol.TasksRespondArgs) (uiprotocol.TaskDetailOut, *uiprotocol.Problem) {
	var out uiprotocol.TaskDetailOut
	t := s.tasks
	if prob := t.require(); prob != nil {
		return out, prob
	}
	if prob := t.validateRespond(args); prob != nil {
		return out, prob
	}

	view, err := t.cfg.Runtime.Get(ctx, args.TaskID)
	if err == nil && view.Stage == taskruntime.StagePendingReview {
		if !s.taskBelongsToWorkspace(view) {
			return out, problem(uiprotocol.CodeAccessDenied, "任务不属于当前授权工作区，拒绝审批该待复核候选。", false)
		}
		if args.OptionID == uiprotocol.TaskPermissionAllowOnce {
			if prob := s.tasks.guardRegistration(args.TaskID); prob != nil {
				return out, prob
			}
		}
	}
	var unlockGoal func()
	if err == nil && codingTaskGoalID(view) != "" && args.OptionID == uiprotocol.TaskPermissionAllowOnce {
		unlockGoal = lockCodingGoal(s.boardWorkspaceID() + ":" + codingTaskGoalID(view))
		if prob := s.validateBoundCodingGoalActive(ctx, view); prob != nil {
			s.closeStaleCodingApproval(ctx, args, view)
			unlockGoal()
			return out, prob
		}
	}
	updated, prob := t.respondView(ctx, args)
	if unlockGoal != nil {
		unlockGoal()
	}
	if prob != nil {
		return out, prob
	}
	s.syncTaskBudgetTracking(updated)
	if updated.Stage.Terminal() {
		s.syncCodingTaskToBoard(updated)
	}
	return projectTaskDetailArtifactsForView(ctx, s.enrichTaskDetail(ctx, updated, false)), nil
}

// execTaskCommand 处理任务控制命令：取消与暂停始终直通；绑定目标板的编码任务禁止绕过目标板改目标，
// 且重试/恢复前必须实时核验目标板状态与套件授权。
func (s *Service) execTaskCommand(ctx context.Context, c taskCommandCall) (uiprotocol.TaskDetailOut, *uiprotocol.Problem) {
	t := s.tasks
	if prob := t.require(); prob != nil {
		return uiprotocol.TaskDetailOut{}, prob
	}
	if (c.opts.forbidBoundGoalEdit || c.opts.checkBoundGoal) && taskIDPattern.MatchString(c.in.taskID) {
		if view, err := t.cfg.Runtime.Get(ctx, c.in.taskID); err == nil {
			if prob := s.guardGoalNotTrashed(view.GoalID); prob != nil {
				return uiprotocol.TaskDetailOut{}, prob
			}
			if goalID := codingTaskGoalID(view); goalID != "" {
				if c.opts.forbidBoundGoalEdit {
					return uiprotocol.TaskDetailOut{}, problem(uiprotocol.CodeInvalidState, "绑定目标板的编码任务请在目标板修订目标后重新提交。", false)
				}
				unlock := lockCodingGoal(s.boardWorkspaceID() + ":" + goalID)
				defer unlock()
				if prob := s.validateBoundCodingGoalActive(ctx, view); prob != nil {
					return uiprotocol.TaskDetailOut{}, prob
				}
			}
		}
	}
	updated, prob := t.runTaskCommandView(ctx, c.in, c.text, c.opts, c.run)
	if prob != nil {
		return uiprotocol.TaskDetailOut{}, prob
	}
	s.syncTaskBudgetTracking(updated)
	return projectTaskDetailArtifactsForView(ctx, s.enrichTaskDetail(ctx, updated, false)), nil
}

// reconcileTask 处理 ui.tasks.reconcile，并同步更新后台预算追踪与当前视图投影。
func (s *Service) reconcileTask(ctx context.Context, taskID string) (uiprotocol.TaskDetailOut, *uiprotocol.Problem) {
	updated, prob := s.tasks.reconcileView(ctx, taskID)
	if prob != nil {
		return uiprotocol.TaskDetailOut{}, prob
	}
	s.syncTaskBudgetTracking(updated)
	if updated.Stage.Terminal() {
		s.syncCodingTaskToBoard(updated)
	}
	return projectTaskDetailArtifactsForView(ctx, s.enrichTaskDetail(ctx, updated, false)), nil
}

func isBoundCodingTask(view taskruntime.TaskView) bool {
	return view.CodingSOP != nil && strings.TrimSpace(view.CodingSOP.GoalID) != ""
}

// codingTaskGoalID 返回编码任务绑定的目标 ID。重试或回退重开时运行时会清空 CodingSOP 摘要，
// 但任务规格里的 CodingGoalID 仍保留，必须以它判定归属，避免把重开的运行中任务当成无主任务放行。
func codingTaskGoalID(view taskruntime.TaskView) string {
	if id := strings.TrimSpace(view.CodingGoalID); id != "" {
		return id
	}
	if view.CodingSOP != nil {
		return strings.TrimSpace(view.CodingSOP.GoalID)
	}
	return ""
}

// codingTaskGoalRevision 返回编码任务绑定的目标修订；摘要被清空时回退到任务规格中的值。
func codingTaskGoalRevision(view taskruntime.TaskView) string {
	if view.CodingSOP != nil {
		return strings.TrimSpace(view.CodingSOP.GoalRevision)
	}
	return strings.TrimSpace(view.CodingGoalRevision)
}

// isCodingTaskView 报告任务是否按编码套件 DAG 执行。CodingSOP 摘要会在重试开始时清空，
// 因此不能只用摘要判断任务类型。
func isCodingTaskView(view taskruntime.TaskView) bool {
	return view.IsCodingSOP || view.CodingSOP != nil
}

// codingTaskBelongsToGoal 判定任务视图是否明确属于指定目标，并同时核对当前工作区。
// 看板投影与终态写回都必须通过它，避免把其他目标的任务阶段或结果投影到当前目标。
func (s *Service) codingTaskBelongsToGoal(view taskruntime.TaskView, goalID string) bool {
	goalID = strings.TrimSpace(goalID)
	if goalID == "" || !isCodingTaskView(view) || codingTaskGoalID(view) != goalID {
		return false
	}
	return s.taskBelongsToWorkspace(view)
}

// codingTaskOwnedByGoal 判定任务是否明确绑定到指定目标，不依赖工作区登记。
// 目标 ID 已匹配时，即使工作区登记暂时不可用，运行中的任务也仍属于该目标，不能当作不存在。
func codingTaskOwnedByGoal(view taskruntime.TaskView, goalID string) bool {
	goalID = strings.TrimSpace(goalID)
	return goalID != "" && isCodingTaskView(view) && codingTaskGoalID(view) == goalID
}

func isCodingSuiteBound(g goalbook.Goal) bool {
	return g.Suite != nil && g.Suite.SuiteID == codingSuiteID && g.Suite.SuiteRevision == codingSuiteRevision
}

func newCodingSOPSpec(g goalbook.Goal, goalRev, invocationID string, verification runmodel.VerifierProfile) *runmodel.CodingSOPSpec {
	return &runmodel.CodingSOPSpec{
		Enabled:      true,
		InvocationID: invocationID,
		ReleaseRef:   codingReleaseRef,
		GoalID:       g.ID,
		GoalRevision: goalRev,
		Title:        strings.TrimSpace(g.Title),
		AllowedPaths: append([]string(nil), verification.AllowedPaths...),
	}
}

func (s *Service) prepareCodingBoardSubmit(
	ctx context.Context,
	args uiprotocol.TasksSubmitArgs,
	boardGoalID string,
	ws *TaskWorkspace,
	verification runmodel.VerifierProfile,
	confirmedPlanDigest string,
) (*codingBoardBinding, *uiprotocol.Problem) {
	st, prob := s.openBoardStore()
	if prob != nil {
		return nil, prob
	}
	g, err := st.GetGoal(boardGoalID)
	if err != nil {
		return nil, boardProblem(err)
	}
	goalRev := formatCodingGoalRevision(args.BoardGoalRevision, g.SpecRevision)
	if rec, recErr := st.GetReceipt("coding-link:" + args.CommandID); recErr == nil {
		if rec.Operation != "link_task" || rec.TargetID != g.ID {
			return nil, problem(uiprotocol.CodeConflict, "同一 command_id 已绑定到其他目标，拒绝跨目标重绑。", false)
		}
		prev, err := s.tasks.cfg.Runtime.Get(ctx, rec.ResultID)
		if err != nil || codingTaskGoalID(prev) != g.ID {
			return nil, problem(uiprotocol.CodeConflict, "原启动回执的编码任务无法核对，请按原回执恢复。", false)
		}
		if prior := codingTaskGoalRevision(prev); prior != "" {
			goalRev = prior
		}
		if prob := s.recheckCodingBusinessSuite(ctx, prev.CodingSuiteTarget); prob != nil {
			return nil, prob
		}
		spec := newCodingSOPSpec(g, goalRev, prev.CodingInvocationID, verification)
		spec.SuiteTarget = prev.CodingSuiteTarget
		spec.EvidencePolicyDigest = prev.CodingEvidencePolicyDigest
		spec.PlanningAnswer = prev.PlanningAnswer
		return &codingBoardBinding{store: st, goal: g, spec: spec, replayed: true, prevTask: rec.ResultID}, nil
	}
	if g.Revision != args.BoardGoalRevision {
		return nil, problem(uiprotocol.CodeRevisionMismatch, "目标修订已变化，请刷新目标板后重新确认。", false)
	}
	if g.Status != goalbook.GoalActive {
		return nil, problem(uiprotocol.CodeInvalidState, "当前目标状态不允许启动编码任务。", false)
	}
	if g.PendingQuestion != nil {
		return nil, problem(uiprotocol.CodeInvalidState, "目标存在待答复问题，请先答复后再启动编码任务。", false)
	}
	if !isCodingSuiteBound(g) {
		return nil, problem(uiprotocol.CodeInvalidState, "目标未绑定 teda/coding 修订 1，不能走编码套件流程。", false)
	}
	expectedGoal := codingGoalText(g)
	if expectedGoal == "" {
		return nil, taskInvalid("目标正文与标题均为空，无法启动编码任务。")
	}
	if strings.TrimSpace(args.Goal) != expectedGoal {
		return nil, taskInvalid("提交的目标文本与目标板当前内容不一致，请重新确认。")
	}
	if prob := s.verifyCodingSuiteAuthorized(ctx); prob != nil {
		return nil, prob
	}
	evidencePolicy, prob := requiredEvidencePolicy(ws, verification.Ref, g.RequiredChecks)
	if prob != nil {
		return nil, prob
	}
	planningAnswer, prob := s.confirmGoalPlanningInput(ctx, g, confirmedPlanDigest)
	if prob != nil {
		return nil, prob
	}

	selected, prob := s.resolveCodingBusinessSuite(ctx, resource.SuiteTarget{})
	if prob != nil {
		return nil, prob
	}
	spec := newCodingSOPSpec(g, goalRev, "coding:"+args.CommandID, verification)
	spec.SuiteTarget = selected
	spec.EvidencePolicyDigest = evidencePolicy
	spec.PlanningAnswer = planningAnswer
	return &codingBoardBinding{store: st, goal: g, spec: spec}, nil
}

// validateBoundCodingGoalActive 核验已绑定目标板的编码任务仍可继续执行（未取消、未修订、无待答、未撤权、未被取代）。
func (s *Service) validateBoundCodingGoalActive(ctx context.Context, view taskruntime.TaskView) *uiprotocol.Problem {
	if !s.registeredRecoveryInputs(view) {
		return problem(uiprotocol.CodeRegistrationChanged, "任务的只读参考已变更或撤权，请按当前授权重新提交。", false)
	}
	st, prob := s.openBoardStore()
	if prob != nil {
		return prob
	}
	g, err := st.GetGoal(codingTaskGoalID(view))
	if err != nil {
		return boardProblem(err)
	}
	if g.Status != goalbook.GoalActive {
		return problem(uiprotocol.CodeInvalidState, "目标状态已变更或已取消，旧编码审批已失效。", false)
	}
	if g.PendingQuestion != nil {
		return problem(uiprotocol.CodeInvalidState, "目标存在待答复问题，旧编码审批已失效。", false)
	}
	if !isCodingSuiteBound(g) {
		return problem(uiprotocol.CodeInvalidState, "目标已变更绑定套件，旧编码审批已失效。", false)
	}
	if strings.TrimSpace(codingGoalText(g)) != strings.TrimSpace(view.Goal) {
		return problem(uiprotocol.CodeRevisionMismatch, "目标内容已修订，旧编码审批已失效，请重新确认提交。", false)
	}
	if !codingGoalLinkMatches(g, view) {
		return problem(uiprotocol.CodeRevisionMismatch, "目标修订或关联任务已变更，旧编码审批已失效。", false)
	}
	policy, prob := requiredEvidencePolicy(s.tasks.workspaceForRoot(view.SourceRoot), view.VerifierRef, g.RequiredChecks)
	if prob != nil || policy != view.CodingEvidencePolicyDigest {
		return problem(uiprotocol.CodeRegistrationChanged, "独立验收范围或验收器登记已变化，请重新确认目标执行。", false)
	}
	if prob := s.verifyCodingSuiteAuthorized(ctx); prob != nil {
		return prob
	}
	if prob := s.recheckCodingBusinessSuite(ctx, view.CodingSuiteTarget); prob != nil {
		return prob
	}
	if view.PlanningAnswer.QuestionID != "" {
		if _, err := s.resolveCodingPlanningAnswer(ctx, g, view.PlanningAnswer, view.ID, view.CodingInvocationID); err != nil {
			return problem(uiprotocol.CodeAccessDenied, "本次规划答复已失效，无法继续编码任务。", false)
		}
	}
	return s.checkCodingCallContinuation(ctx, view.CodingInvocationID)
}

// abortUnlinkedCodingTask 在 LinkTask 失败时立即取消刚提交的任务，防止残留无归属的活跃执行。
func (s *Service) abortUnlinkedCodingTask(ctx context.Context, commandID string, view taskruntime.TaskView) {
	rt := s.tasks.cfg.Runtime
	if rt == nil || view.ID == "" {
		return
	}
	cur := view
	for attempt := 0; attempt < 6; attempt++ {
		if cur.Stage.Terminal() || cur.Stage == taskruntime.StageCancelRequested {
			return
		}
		cancelCmd := codingInternalCmdID("clink-abort", commandID, cur.ID, attempt)
		_, err := rt.Cancel(ctx, cancelCmd, cur.ID, cur.Revision)
		if err == nil || errors.Is(err, taskruntime.ErrStage) || errors.Is(err, taskruntime.ErrNotFound) {
			return
		}
		if !errors.Is(err, taskruntime.ErrRevision) {
			return
		}
		next, getErr := rt.Get(ctx, cur.ID)
		if getErr != nil {
			return
		}
		cur = next
	}
}

// closeStaleCodingApproval 在旧审批因目标修订或取消失效时，拒绝该待答权限或取消运行，避免留下悬空执行。
func (s *Service) closeStaleCodingApproval(ctx context.Context, args uiprotocol.TasksRespondArgs, view taskruntime.TaskView) {
	rt := s.tasks.cfg.Runtime
	if rt == nil || view.ID == "" {
		return
	}
	cur := view
	for attempt := 0; attempt < 4; attempt++ {
		if cur.Stage.Terminal() || cur.Stage == taskruntime.StageCancelRequested {
			return
		}
		denyCmd := codingInternalCmdID("cperm-deny", args.CommandID, cur.ID, attempt)
		_, err := rt.Respond(ctx, denyCmd, cur.ID, cur.Revision, runmodel.PermissionDecision{
			Run:        runmodel.RunID(args.Run),
			GrantEpoch: args.GrantEpoch,
			Command:    runmodel.CommandID(args.PermissionRef),
			Allow:      false,
		})
		if err == nil {
			return
		}
		if errors.Is(err, taskruntime.ErrRevision) {
			next, getErr := rt.Get(ctx, cur.ID)
			if getErr == nil {
				cur = next
				continue
			}
		}
		break
	}
	s.abortUnlinkedCodingTask(ctx, args.CommandID, cur)
}

func codingInternalCmdID(prefix, commandID, taskID string, attempt int) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s:%s:%s:%d", prefix, commandID, taskID, attempt)))
	return prefix + "-" + hex.EncodeToString(sum[:12])
}

func formatCodingGoalRevision(rev, specRev uint64) string {
	if specRev > 0 {
		return fmt.Sprintf("r%d:s%d", rev, specRev)
	}
	return strconv.FormatUint(rev, 10)
}

func parseCodingGoalRevision(raw string) (rev uint64, specRev uint64, ok bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, 0, false
	}
	if strings.HasPrefix(raw, "r") {
		if rPart, sPart, found := strings.Cut(raw[1:], ":s"); found {
			r, err1 := strconv.ParseUint(rPart, 10, 64)
			sp, err2 := strconv.ParseUint(sPart, 10, 64)
			if err1 == nil && err2 == nil && r > 0 {
				return r, sp, true
			}
		}
	}
	r, err := strconv.ParseUint(raw, 10, 64)
	if err != nil || r == 0 {
		return 0, 0, false
	}
	return r, 0, true
}

// codingGoalText 按唯一规则确定编码任务文本：Objective 去两侧空白，若空用 Title。
func codingGoalText(g goalbook.Goal) string {
	if obj := strings.TrimSpace(g.Objective); obj != "" {
		return obj
	}
	return strings.TrimSpace(g.Title)
}

func (s *Service) verifyCodingSuiteAuthorized(ctx context.Context) *uiprotocol.Problem {
	cat, err := builtins.Open(ctx, s.boardBuiltinsResourceDir(), s.boardWorkspaceID())
	if err != nil {
		return problem(uiprotocol.CodeDependencyUnavailable, "无法打开预置套件目录以核验编码套件授权。", true)
	}
	defer func() { _ = cat.Close() }()
	return s.verifyCodingSuiteStepBinding(ctx, cat)
}

// checkCodingSuiteAccess 只读核验当前工作区对 teda/coding@1 的实时授权与启用状态，不触发阶段选择钩子。
func (s *Service) checkCodingSuiteAccess(ctx context.Context) *uiprotocol.Problem {
	cat, err := builtins.Open(ctx, s.boardBuiltinsResourceDir(), s.boardWorkspaceID())
	if err != nil {
		return problem(uiprotocol.CodeDependencyUnavailable, "无法打开预置套件目录以核验编码套件授权。", true)
	}
	defer func() { _ = cat.Close() }()
	_, prob := loadAuthorizedSuiteMeta(ctx, cat, s.boardWorkspaceID(), codingSuiteSpec)
	return prob
}

func linkCodingBoardTask(st *goalbook.Store, g goalbook.Goal, expectedRev uint64, commandID, taskID, agent, invocationID string) *uiprotocol.Problem {
	_, _, err := st.LinkTask(goalbook.LinkTaskInput{
		CommandMeta: goalbook.CommandMeta{
			CommandID:        "coding-link:" + commandID,
			ExpectedRevision: expectedRev,
		},
		GoalID:       g.ID,
		TaskID:       taskID,
		Agent:        agent,
		InvocationID: invocationID,
	})
	if err != nil {
		return boardProblem(err)
	}
	return nil
}

// initCodingBoardSync 在后台启动时注册任务终态回调，并在当前工作区已有目标簿文件时对未同步的有效关联做一次有界补查。
func (s *Service) initCodingBoardSync() {
	if s.tasks == nil || s.tasks.cfg.Runtime == nil {
		return
	}
	if s.workspaceIdentity().ReadOnly {
		return
	}
	s.tasks.cfg.Runtime.SetTerminalObserver(s.onCodingTaskTerminal)
	s.tasks.cfg.Runtime.SetCodingFeedbackHostResolver(s.resolveCodingFeedbackHost)
	statePath := filepath.Join(s.boardStateBaseDir(), s.boardWorkspaceID(), "goalbook.json")
	fi, err := os.Stat(statePath)
	if err != nil || fi.IsDir() {
		return
	}
	st, prob := s.openBoardStore()
	if prob != nil {
		return
	}
	_ = s.reconcileBoardCodingGoals(context.Background(), st, "", "", true)
}

// stopCodingBoardSync 注销运行时终态回调并等待已在执行的写回完成，避免关闭目标簿时产生竞态。
func (s *Service) stopCodingBoardSync() {
	if s.tasks != nil && s.tasks.cfg.Runtime != nil {
		s.tasks.cfg.Runtime.SetTerminalObserver(nil)
		s.tasks.cfg.Runtime.SetCodingFeedbackHostResolver(nil)
	}
	s.codingSyncMu.Lock()
	s.codingSyncClosed = true
	s.codingSyncMu.Unlock()
	s.codingSyncWg.Wait()
}

// onCodingTaskTerminal 响应运行时终态通知，在独立受管协程内把已结束的编码任务幂等写回目标簿。
func (s *Service) onCodingTaskTerminal(view taskruntime.TaskView) {
	if !isBoundCodingTask(view) || !view.Stage.Terminal() || !s.taskBelongsToWorkspace(view) {
		return
	}
	s.codingSyncMu.Lock()
	if s.codingSyncClosed {
		s.codingSyncMu.Unlock()
		return
	}
	s.codingSyncWg.Add(1)
	s.codingSyncMu.Unlock()

	go func(v taskruntime.TaskView) {
		defer s.codingSyncWg.Done()
		s.syncCodingTaskToBoard(v)
	}(view)
}

func cleanRealPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	if real, err := filepath.EvalSymlinks(p); err == nil && real != "" {
		return filepath.Clean(real)
	}
	return filepath.Clean(p)
}

func (s *Service) taskBelongsToWorkspace(view taskruntime.TaskView) bool {
	if s.tasks == nil || s.tasks.cfg.Runtime == nil {
		return false
	}
	root := strings.TrimSpace(view.SourceRoot)
	if root == "" {
		return false
	}
	return s.tasks.workspaceForRoot(root) != nil
}

// boardCodingSnapshot 缓存单次看板查询期间读取的任务视图与编码套件授权状态，避免重复 I/O。
type boardCodingSnapshot struct {
	views    map[string]taskruntime.TaskView
	authDone bool
	authProb *uiprotocol.Problem
}

func (snap *boardCodingSnapshot) ensureCodingAuth(ctx context.Context, s *Service) *uiprotocol.Problem {
	if !snap.authDone {
		snap.authProb = s.checkCodingSuiteAccess(ctx)
		snap.authDone = true
	}
	return snap.authProb
}

// reconcileBoardCodingGoals 按当前目标集合里的有效编码任务关联做一次有界补查（无轮询），
// 把已进入终态但尚未落盘的运行和交付同步回目标簿，并返回本次只读视图快照供看板投影。
func (s *Service) reconcileBoardCodingGoals(
	ctx context.Context,
	st *goalbook.Store,
	topicFilter string,
	goalFilter string,
	includeClosed bool,
) *boardCodingSnapshot {
	return s.inspectBoardCodingGoals(ctx, st, topicFilter, goalFilter, includeClosed, true)
}

// snapshotBoardCodingGoals 仅读取目标关联的实时任务视图供投影使用，不触发 goalbook 写回。
func (s *Service) snapshotBoardCodingGoals(ctx context.Context, st *goalbook.Store) *boardCodingSnapshot {
	return s.inspectBoardCodingGoals(ctx, st, "", "", true, false)
}

func (s *Service) inspectBoardCodingGoals(
	ctx context.Context,
	st *goalbook.Store,
	topicFilter string,
	goalFilter string,
	includeClosed bool,
	syncTerminal bool,
) *boardCodingSnapshot {
	snap := &boardCodingSnapshot{views: map[string]taskruntime.TaskView{}}
	if st == nil || s.tasks == nil || s.tasks.cfg.Runtime == nil {
		return snap
	}
	goals, err := st.ListGoals(goalbook.GoalFilter{})
	if err != nil {
		return snap
	}
	rt := s.tasks.cfg.Runtime
	for _, g := range goals {
		if (topicFilter != "" && g.TopicID != topicFilter) || (goalFilter != "" && g.ID != goalFilter) {
			continue
		}
		if !includeClosed && isClosedGoalStatus(g.Status) {
			continue
		}
		if g.Status == goalbook.GoalCanceled || !isCodingSuiteBound(g) {
			continue
		}
		link, ok := g.LatestTaskLink(codingSuiteID)
		if !ok {
			continue
		}
		view, loaded := snap.views[link.TaskID]
		if !loaded {
			v, getErr := rt.Get(ctx, link.TaskID)
			if getErr != nil {
				continue
			}
			view = v
		}
		// 只有明确属于当前目标、工作区与编码套件的任务视图才允许进入快照缓存；
		// 其他目标的任务阶段不得经 snap.views 泄露到本目标的投影。
		if !s.codingTaskBelongsToGoal(view, g.ID) {
			continue
		}
		if !loaded {
			snap.views[link.TaskID] = view
		}
		if !view.Stage.Terminal() {
			_ = snap.ensureCodingAuth(ctx, s)
			continue
		}
		runID := codingGoalRunID(view)
		if codingRunSyncComplete(g, view, runID) {
			continue
		}
		authProb := snap.ensureCodingAuth(ctx, s)
		if syncTerminal && authProb == nil {
			s.syncCodingTaskToBoardWithAuth(ctx, st, view, true, authProb)
		}
	}
	return snap
}

// syncCodingTaskToBoard 把已结束的编码套件 DAG 核验状态、运行记录与可追溯交付幂等写回 goalbook。
func (s *Service) syncCodingTaskToBoard(view taskruntime.TaskView) {
	s.syncCodingTaskToBoardWithAuth(context.Background(), nil, view, false, nil)
}

func (s *Service) syncCodingTaskToBoardWithAuth(
	ctx context.Context,
	st *goalbook.Store,
	view taskruntime.TaskView,
	authChecked bool,
	authProb *uiprotocol.Problem,
) {
	if !isBoundCodingTask(view) || !view.Stage.Terminal() || !s.taskBelongsToWorkspace(view) {
		return
	}
	runID := codingGoalRunID(view)
	if view.Stage == taskruntime.StageCanceled {
		s.reconcileCodingCall(ctx, view, runID)
	}
	if st == nil {
		var prob *uiprotocol.Problem
		st, prob = s.openBoardStore()
		if prob != nil {
			return
		}
	}
	goalID := strings.TrimSpace(view.CodingSOP.GoalID)
	unlock := lockCodingGoal(s.boardWorkspaceID() + ":" + goalID)
	defer unlock()

	runStatus := codingGoalRunStatus(view)
	summary := codingRunSummary(view)
	patchDigest := codingPatchDigest(view)

	for retry := 0; retry < 3; retry++ {
		g, err := st.GetGoal(goalID)
		if err != nil || !codingGoalAcceptsSync(g, view) {
			return
		}
		if codingRunSyncComplete(g, view, runID) {
			s.reconcileCodingCall(ctx, view, runID)
			return
		}
		if !authChecked {
			authProb = s.checkCodingSuiteAccess(ctx)
			authChecked = true
		}
		if authProb != nil {
			// 未落盘的交付仍受套件授权约束。
			s.deferCodingCall(ctx, view, runID)
			return
		}
		if prob := s.recheckCodingBusinessSuite(ctx, view.CodingSuiteTarget); prob != nil {
			s.deferCodingCall(ctx, view, runID)
			return
		}
		existingRun, hasRun := findGoalRun(g, runID)
		if !hasRun {
			link, _ := g.LatestTaskLink(codingSuiteID)
			updated, _, err := st.StartRun(goalbook.StartRunInput{
				CommandMeta: goalbook.CommandMeta{
					CommandID:        "coding-run-start:" + runID,
					ExpectedRevision: g.Revision,
				},
				GoalID:       g.ID,
				InvocationID: view.CodingInvocationID,
				RunID:        runID,
				TaskID:       view.ID,
				Agent:        s.codingTaskAgent(link.Agent, view),
				Kind:         "coding_sop",
				Summary:      summary,
				SuiteTarget:  view.CodingSuiteTarget,
			})
			if err != nil {
				if errors.Is(err, goalbook.ErrConflict) {
					continue
				}
				return
			}
			g = updated
			existingRun, hasRun = findGoalRun(g, runID)
		}
		finishCmd := ""
		switch {
		case hasRun && existingRun.FinishedAt == nil:
			finishCmd = "coding-run-finish:" + runID
		case hasRun && existingRun.FinishedAt != nil && isCodingRunSucceededStatus(existingRun.Status) && existingRun.Status != "succeeded" && runStatus == "succeeded":
			// 兼容早期以 "passed" 落盘的成功记录，幂等归一为 "succeeded" 以对齐用量统计。
			finishCmd = "coding-run-norm:" + runID
		}
		if finishCmd != "" {
			updated, _, err := st.FinishRun(goalbook.FinishRunInput{
				CommandMeta: goalbook.CommandMeta{CommandID: finishCmd, ExpectedRevision: g.Revision},
				GoalID:      g.ID,
				RunID:       runID,
				Status:      runStatus,
				Summary:     summary,
			})
			if err != nil {
				if errors.Is(err, goalbook.ErrConflict) {
					continue
				}
				return
			}
			g = updated
		}
		if !codingDeliverable(view) || hasGoalDeliveryForRun(g, view.ID, runID, patchDigest) {
			s.reconcileCodingCall(ctx, view, runID)
			return
		}
		dlv := buildCodingDelivery(view, runID, summary)
		s.pinCodingDeliveryReport(ctx, view, &dlv)
		s.freezeDeliveryEvidenceVerifiers(g, view, &dlv)
		_, _, err = st.RecordDelivery(goalbook.RecordDeliveryInput{
			CommandMeta: goalbook.CommandMeta{
				CommandID:        "coding-dlv:" + runID,
				ExpectedRevision: g.Revision,
			},
			GoalID:         g.ID,
			SupersedePrior: true,
			Delivery:       dlv,
		})
		if errors.Is(err, goalbook.ErrConflict) {
			continue
		}
		if err == nil {
			s.reconcileCodingCall(ctx, view, runID)
		}
		return
	}
}

func codingRunSyncComplete(g goalbook.Goal, view taskruntime.TaskView, runID string) bool {
	existingRun, hasRun := findGoalRun(g, runID)
	if !hasRun || existingRun.FinishedAt == nil {
		return false
	}
	runStatus := codingGoalRunStatus(view)
	if isCodingRunSucceededStatus(existingRun.Status) && existingRun.Status != "succeeded" && runStatus == "succeeded" {
		return false
	}
	if codingDeliverable(view) && !hasGoalDeliveryForRun(g, view.ID, runID, codingPatchDigest(view)) {
		return false
	}
	return true
}

func codingPatchDigest(view taskruntime.TaskView) string {
	if view.Candidate != nil && strings.TrimSpace(view.Candidate.PatchDigest) != "" {
		return strings.TrimSpace(view.Candidate.PatchDigest)
	}
	if view.CodingSOP != nil {
		return strings.TrimSpace(view.CodingSOP.PatchDigest)
	}
	return ""
}

func codingGoalAcceptsSync(g goalbook.Goal, view taskruntime.TaskView) bool {
	if (g.Status != goalbook.GoalActive && g.Status != goalbook.GoalCompleted) || !isCodingSuiteBound(g) {
		return false
	}
	if strings.TrimSpace(codingGoalText(g)) != strings.TrimSpace(view.Goal) {
		return false
	}
	return codingGoalLinkMatches(g, view)
}

func codingGoalLinkMatches(g goalbook.Goal, view taskruntime.TaskView) bool {
	latest, ok := g.LatestTaskLink(codingSuiteID)
	if !ok || latest.TaskID != view.ID {
		return false
	}
	if latest.SpecRevision > 0 && g.SpecRevision > 0 && latest.SpecRevision != g.SpecRevision {
		return false
	}
	if boundRev, boundSpecRev, ok := parseCodingGoalRevision(codingTaskGoalRevision(view)); ok {
		if boundSpecRev > 0 && g.SpecRevision != boundSpecRev {
			return false
		}
		if latest.GoalRevision < boundRev {
			return false
		}
	}
	return true
}

func codingGoalRunID(view taskruntime.TaskView) string {
	raw := view.ID
	if view.LastRun != nil && view.LastRun.Run != "" {
		raw += ":" + string(view.LastRun.Run)
	} else if view.ActiveRun != nil && view.ActiveRun.Run != "" {
		raw += ":" + string(view.ActiveRun.Run)
	}
	sum := sha256.Sum256([]byte(raw))
	return "run-coding-" + hex.EncodeToString(sum[:8])
}

func codingTaskProfileRef(view taskruntime.TaskView) string {
	if view.LastRun != nil && strings.TrimSpace(view.LastRun.ProfileRef) != "" {
		return strings.TrimSpace(view.LastRun.ProfileRef)
	}
	if view.ActiveRun != nil && strings.TrimSpace(view.ActiveRun.ProfileRef) != "" {
		return strings.TrimSpace(view.ActiveRun.ProfileRef)
	}
	return ""
}

func (s *Service) codingProfileAgent(profileRef string) (string, bool) {
	profileRef = strings.TrimSpace(profileRef)
	if profileRef == "" || s == nil || s.tasks == nil {
		return "", false
	}
	for _, p := range s.tasks.cfg.Profiles {
		if strings.TrimSpace(p.Ref) == profileRef {
			return strings.TrimSpace(p.Agent), true
		}
	}
	return "", false
}

func (s *Service) codingTaskAgent(savedAgent string, view taskruntime.TaskView) string {
	if agent := strings.TrimSpace(savedAgent); agent != "" {
		return agent
	}
	if agent, ok := s.codingProfileAgent(codingTaskProfileRef(view)); ok {
		return agent
	}
	return ""
}

func codingGoalRunStatus(view taskruntime.TaskView) string {
	if codingDeliverable(view) {
		return "succeeded"
	}
	if view.Stage == taskruntime.StageCanceled || (view.CodingSOP != nil && view.CodingSOP.Status == codingsop.StatusCanceled) {
		return "canceled"
	}
	return "failed"
}

func isCodingRunSucceededStatus(status string) bool {
	return status == "succeeded" || status == "passed"
}

func codingDeliverable(view taskruntime.TaskView) bool {
	if view.Stage != taskruntime.StageSucceeded || view.CodingSOP == nil {
		return false
	}
	if view.Candidate == nil || view.Verification == nil {
		return false
	}
	sop := view.CodingSOP
	if !sop.Deliverable || sop.AutoMerged {
		return false
	}
	if strings.TrimSpace(sop.SnapshotDigest) == "" || strings.TrimSpace(sop.PatchDigest) == "" {
		return false
	}
	// 路径 1：全量机器验收通过（含补断言机器复验通过）。
	if view.Verification.Verdict == runmodel.VerdictVerified && sop.Status == codingsop.StatusPassed {
		for _, kind := range codingRequiredChecks {
			chk := sop.Checks[kind]
			if chk == nil || chk.Status != codingsop.CheckStatusPass {
				return false
			}
			if chk.SnapshotDigest != sop.SnapshotDigest || chk.PatchDigest != sop.PatchDigest {
				return false
			}
		}
		return true
	}
	// 路径 2：既有机器验收（旧行为、范围、工程规范）全部通过，且针对同一冻结候选存在合法绑定的人工复核核准。
	if view.Verification.Verdict == runmodel.VerdictInconclusive && sop.Status == codingsop.StatusHumanApproved {
		rev := view.AcceptanceReview
		if rev == nil || rev.Status != runmodel.SteerReviewApproved || !rev.MachinePassed ||
			rev.CandidateID != view.Candidate.ID || rev.PatchDigest != view.Candidate.PatchDigest ||
			rev.SnapshotDigest != sop.SnapshotDigest {
			return false
		}
		beh := sop.Checks["behavior"]
		if beh == nil || beh.Status != codingsop.CheckStatusHumanApproved ||
			beh.SnapshotDigest != sop.SnapshotDigest || beh.PatchDigest != sop.PatchDigest {
			return false
		}
		for _, kind := range []string{"spec", "standards"} {
			chk := sop.Checks[kind]
			if chk == nil || chk.Status != codingsop.CheckStatusPass ||
				chk.SnapshotDigest != sop.SnapshotDigest || chk.PatchDigest != sop.PatchDigest {
				return false
			}
		}
		return true
	}
	return false
}

func codingRunSummary(view taskruntime.TaskView) string {
	sop := view.CodingSOP
	parts := []string{fmt.Sprintf("status=%s", sop.Status)}
	for _, kind := range codingRequiredChecks {
		if chk := sop.Checks[kind]; chk != nil {
			parts = append(parts, fmt.Sprintf("%s=%s", kind, chk.Status))
		}
	}
	if sop.PatchDigest != "" {
		parts = append(parts, "patch="+shortDigest(sop.PatchDigest))
	}
	return strings.Join(parts, " ")
}

func shortDigest(d string) string {
	if len(d) > 16 {
		return d[:16]
	}
	return d
}

func findGoalRun(g goalbook.Goal, runID string) (goalbook.RunRecord, bool) {
	for _, r := range g.Runs {
		if r.RunID == runID {
			return r, true
		}
	}
	return goalbook.RunRecord{}, false
}

func hasGoalDeliveryForRun(g goalbook.Goal, taskID, runID, patchDigest string) bool {
	patchDigest = strings.TrimSpace(patchDigest)
	for _, d := range g.Deliveries {
		if d.TaskID == taskID && d.RunID == runID {
			return true
		}
		if patchDigest != "" && d.TaskID == taskID && d.Status != goalbook.DeliveryWithdrawn {
			for _, art := range d.Artifacts {
				if art.Kind == "patch" && strings.TrimSpace(art.Digest) == patchDigest {
					return true
				}
			}
		}
	}
	return false
}

func codingDeliveryEvidence(view taskruntime.TaskView) []goalbook.EvidenceItem {
	sop := view.CodingSOP
	evidence := make([]goalbook.EvidenceItem, 0, len(codingRequiredChecks))
	for _, kind := range codingRequiredChecks {
		if chk := sop.Checks[kind]; chk != nil {
			evidence = append(evidence, goalbook.EvidenceItem{
				Source:   "coding_sop:" + kind,
				RefID:    shortDigest(chk.SnapshotDigest),
				Revision: codingSuiteRevision,
				Snippet:  sanitizePublicText(chk.Summary),
				Verified: chk.Status == codingsop.CheckStatusPass,
			})
		}
	}
	if rev := view.AcceptanceReview; rev != nil {
		switch rev.Status {
		case runmodel.SteerReviewApproved:
			evidence = append(evidence, goalbook.EvidenceItem{
				Source:   "human_review:steer_acceptance",
				RefID:    string(rev.PermissionRef),
				Revision: rev.GoalRevision,
				Snippet:  sanitizePublicText("人工复核核准（旧机器验收已通过，补充要求以人工复核为准）：" + rev.Reason),
				Verified: false,
			})
		case runmodel.SteerReviewReverified:
			evidence = append(evidence, goalbook.EvidenceItem{
				Source:   "machine_reverify:steer_assertions",
				RefID:    shortDigest(rev.AssertionDigest),
				Revision: rev.GoalRevision,
				Snippet:  sanitizePublicText(rev.MachineSummary),
				Verified: true,
			})
		}
	}
	return evidence
}

func buildCodingDelivery(view taskruntime.TaskView, runID, summary string) goalbook.Delivery {
	sop := view.CodingSOP
	var artifacts []goalbook.ArtifactRef
	if view.Candidate != nil {
		artifacts = append(artifacts, goalbook.ArtifactRef{
			Kind:    "patch",
			Path:    "patch/" + string(view.Candidate.ID),
			Digest:  view.Candidate.PatchDigest,
			Summary: fmt.Sprintf("changed_files=%d", len(sanitizeRelPaths(sop.ChangedPaths))),
		})
		if view.Verification != nil && view.Verification.Report != "" {
			artifacts = append(artifacts, goalbook.ArtifactRef{
				Kind:    "report",
				Path:    view.Verification.Report,
				Digest:  view.Verification.VerifierDigest,
				Summary: "independent_verification",
			})
		}
	}
	return goalbook.Delivery{
		ID:           "dlv-" + strings.TrimPrefix(runID, "run-"),
		Kind:         codingDeliveryKind,
		Status:       goalbook.DeliveryReady,
		RunID:        runID,
		InvocationID: view.CodingInvocationID,
		TaskID:       view.ID,
		Summary:      summary,
		Evidence:     codingDeliveryEvidence(view),
		Artifacts:    artifacts,
		SourceNote:   sop.ReleaseRef,
	}
}

func projectCodingSOP(v *taskruntime.CodingSOPSummary) *uiprotocol.TaskCodingSOPOut {
	if v == nil {
		return nil
	}
	out := &uiprotocol.TaskCodingSOPOut{
		ReleaseRef:     v.ReleaseRef,
		GoalID:         v.GoalID,
		GoalRevision:   v.GoalRevision,
		Status:         string(v.Status),
		Summary:        sanitizePublicText(v.Summary),
		PlanDigest:     v.PlanDigest,
		GrantID:        v.GrantID,
		SnapshotDigest: v.SnapshotDigest,
		PatchDigest:    v.PatchDigest,
		ChangedPaths:   sanitizeRelPaths(v.ChangedPaths),
		Deliverable:    v.Deliverable,
		AutoMerged:     v.AutoMerged,
	}
	for _, n := range v.Nodes {
		out.Nodes = append(out.Nodes, uiprotocol.TaskCodingSOPNodeOut{
			ID:         n.ID,
			Kind:       n.Kind,
			Ref:        n.Ref,
			Status:     string(n.Status),
			Result:     n.Result,
			Summary:    sanitizePublicText(n.Summary),
			StartedAt:  stamp(n.StartedAt),
			DurationMs: n.Duration.Milliseconds(),
		})
	}
	for _, k := range slices.Sorted(maps.Keys(v.Checks)) {
		chk := v.Checks[k]
		if chk == nil {
			continue
		}
		kind := chk.CheckKind
		if kind == "" {
			kind = k
		}
		item := uiprotocol.TaskCodingSOPCheckOut{
			Kind:           kind,
			Status:         string(chk.Status),
			SnapshotDigest: chk.SnapshotDigest,
			PatchDigest:    chk.PatchDigest,
			Summary:        sanitizePublicText(chk.Summary),
		}
		for _, f := range chk.Findings {
			if clean := sanitizePublicText(f); clean != "" {
				item.Findings = append(item.Findings, clean)
			}
		}
		out.Checks = append(out.Checks, item)
	}
	projectCodingSOPProgress(out)
	return out
}

func isKnownCodingSOPRelease(release string) bool {
	switch strings.TrimSpace(release) {
	case codingReleaseRef, codingSuiteID + "@v" + codingSuiteRevision:
		return true
	default:
		return false
	}
}

func codingSOPNodeDone(status string) bool {
	switch strings.TrimSpace(status) {
	case "done", "succeeded", "passed", "ok":
		return true
	default:
		return false
	}
}

// projectCodingSOPProgress 仅在节点轨迹与真实 codingsop.AllStepSpecs() 严格一致时投影总步数与下一就绪节点。
func projectCodingSOPProgress(out *uiprotocol.TaskCodingSOPOut) {
	if out == nil || len(out.Nodes) == 0 {
		return
	}
	release := strings.TrimSpace(out.ReleaseRef)
	knownRelease := isKnownCodingSOPRelease(release)
	if release != "" && !knownRelease {
		return
	}
	specs := codingsop.AllStepSpecs()
	if len(specs) == 0 || len(out.Nodes) > len(specs) {
		return
	}
	specByID := make(map[string]codingsop.NodeSpec, len(specs))
	for _, spec := range specs {
		specByID[spec.ID] = spec
	}
	byID := make(map[string]uiprotocol.TaskCodingSOPNodeOut, len(out.Nodes))
	for _, node := range out.Nodes {
		id := strings.TrimSpace(node.ID)
		spec, ok := specByID[id]
		if !ok {
			return
		}
		if _, dup := byID[id]; dup {
			return
		}
		ref := strings.TrimSpace(node.Ref)
		if knownRelease {
			if ref != "" && ref != spec.Ref {
				return
			}
		} else if ref != spec.Ref {
			return
		}
		byID[id] = node
	}
	out.TotalSteps = len(specs)
	for _, spec := range specs {
		if _, exists := byID[spec.ID]; exists {
			continue
		}
		ready := true
		for _, dep := range spec.DependsOn {
			depNode, ok := byID[dep]
			if !ok || !codingSOPNodeDone(depNode.Status) {
				ready = false
				break
			}
		}
		if ready {
			out.NextNodeID = spec.ID
			out.NextNodeRef = spec.Ref
			return
		}
	}
}

func sanitizeRelPaths(paths []string) []string {
	var out []string
	for _, p := range paths {
		clean := filepath.ToSlash(strings.TrimSpace(p))
		if clean == "" || strings.HasPrefix(clean, "/") || strings.Contains(clean, "..") || (len(clean) >= 2 && clean[1] == ':') {
			continue
		}
		out = append(out, clean)
	}
	return out
}

func sanitizePublicText(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 240 {
		s = s[:240]
	}
	return s
}

func sanitizeCodingText(s, sourceRoot string) string {
	s = strings.TrimSpace(s)
	if root := strings.TrimSpace(sourceRoot); root != "" {
		s = strings.ReplaceAll(s, root, "<workspace>")
		if clean := cleanRealPath(root); clean != "" && clean != root {
			s = strings.ReplaceAll(s, clean, "<workspace>")
		}
	}
	return sanitizePublicText(s)
}

func codingTaskBoardSummary(view taskruntime.TaskView) string {
	base := ""
	if view.CodingSOP != nil {
		base = codingRunSummary(view)
	}
	if view.Failure != nil && strings.TrimSpace(view.Failure.Reason) != "" {
		reason := sanitizeCodingText(view.Failure.Reason, view.SourceRoot)
		if base == "" {
			return reason
		}
		return sanitizePublicText(base + " (" + reason + ")")
	}
	return sanitizeCodingText(base, view.SourceRoot)
}

func firstOpenPermission(view taskruntime.TaskView) (taskruntime.PermissionView, bool) {
	for _, p := range view.Pending {
		if p.Decision == nil && p.Reason == "" {
			return p, true
		}
	}
	return taskruntime.PermissionView{}, false
}

func latestPersistedTaskRun(g goalbook.Goal, taskID string) (goalbook.RunRecord, bool) {
	for i := len(g.Runs) - 1; i >= 0; i-- {
		if g.Runs[i].TaskID == taskID {
			return g.Runs[i], true
		}
	}
	return goalbook.RunRecord{}, false
}

func applyPersistedRunToTaskRef(ref *uiprotocol.BoardTaskRef, r goalbook.RunRecord) {
	ref.RunID = r.RunID
	if strings.TrimSpace(ref.Agent) == "" {
		ref.Agent = strings.TrimSpace(r.Agent)
	}
	ref.Summary = sanitizePublicText(r.Summary)
	ts := r.StartedAt
	if r.FinishedAt != nil {
		ts = *r.FinishedAt
	}
	if !ts.IsZero() {
		ref.UpdatedAt = clonePtr(&ts)
	}
	switch {
	case isCodingRunSucceededStatus(r.Status):
		ref.Status, ref.StatusLabel = "succeeded", "已成功"
	case r.Status == "canceled":
		ref.Status, ref.StatusLabel = "canceled", "已取消"
	case r.Status == "failed":
		ref.Status, ref.StatusLabel = "failed", "已失败"
	default:
		ref.Status, ref.StatusLabel = "in_progress", "执行中"
	}
}

func (s *Service) applyCodingPersistedRun(ref *uiprotocol.BoardTaskRef, r goalbook.RunRecord) {
	known := strings.TrimSpace(ref.Agent) != ""
	applyPersistedRunToTaskRef(ref, r)
	if !known {
		if resolved, ok := s.codingProfileAgent(ref.Agent); ok {
			ref.Agent = resolved
		}
	}
}

func markTaskNeedsReconcile(ref *uiprotocol.BoardTaskRef, reason string) *uiprotocol.BoardTaskRef {
	ref.Status = "needs_reconcile"
	ref.StatusLabel = "待核对"
	ref.ReconcileReason = sanitizePublicText(reason)
	ref.PendingApproval = nil
	return ref
}

// projectBoardGoalTask 基于目标有效关联与单次只读任务快照生成看板目标的当前任务视图。
func (s *Service) projectBoardGoalTask(g goalbook.Goal, snap *boardCodingSnapshot) *uiprotocol.BoardTaskRef {
	if g.Status == goalbook.GoalCanceled {
		return nil
	}
	if !isCodingSuiteBound(g) {
		link, ok := g.ActiveTaskLink()
		if !ok {
			return nil
		}
		ref := &uiprotocol.BoardTaskRef{
			TaskID:        link.TaskID,
			Agent:         link.Agent,
			GoalRevision:  link.GoalRevision,
			SpecRevision:  link.SpecRevision,
			SuiteID:       link.SuiteID,
			SuiteRevision: link.SuiteRevision,
			LinkedAt:      link.LinkedAt,
		}
		if r, ok := latestPersistedTaskRun(g, link.TaskID); ok {
			applyPersistedRunToTaskRef(ref, r)
			return ref
		}
		return markTaskNeedsReconcile(ref, "存在关联任务但尚未记录运行结果，请核对。")
	}

	link, ok := g.LatestTaskLink(codingSuiteID)
	if !ok {
		return nil
	}
	ref := &uiprotocol.BoardTaskRef{
		TaskID:        link.TaskID,
		Agent:         link.Agent,
		GoalRevision:  link.GoalRevision,
		SpecRevision:  link.SpecRevision,
		SuiteID:       link.SuiteID,
		SuiteRevision: link.SuiteRevision,
		LinkedAt:      link.LinkedAt,
	}
	// 即使后续因目标修订把关联标记为待核对，也保留真实任务阶段，
	// 供终端区分“已完成任务的旧关联”与“仍在运行的任务”，避免把已完成任务误判为不可追加。
	// 但只有明确属于当前目标、工作区与编码套件的任务才能暴露阶段；快照里可能缓存着其他目标
	// 关联到同一任务 ID 的视图，错误归属不得泄露阶段，更不能被当作当前任务已结束。
	if snap != nil {
		if v, ok := snap.views[link.TaskID]; ok && s.codingTaskBelongsToGoal(v, g.ID) {
			ref.Stage = string(v.Stage)
		}
	}
	if link.SpecRevision > 0 && g.SpecRevision > 0 && link.SpecRevision != g.SpecRevision {
		return markTaskNeedsReconcile(ref, "目标规格已修订，原任务关联已失效，请重新确认提交。")
	}
	if s.tasks == nil || s.tasks.cfg.Runtime == nil {
		if r, ok := latestPersistedTaskRun(g, link.TaskID); ok && r.FinishedAt != nil {
			s.applyCodingPersistedRun(ref, r)
			return ref
		}
		return markTaskNeedsReconcile(ref, "当前后台未启用持久任务运行时，请连接原共享后台核对任务状态。")
	}
	var (
		view  taskruntime.TaskView
		found bool
	)
	if snap != nil {
		view, found = snap.views[link.TaskID]
	}
	if !found {
		if r, ok := latestPersistedTaskRun(g, link.TaskID); ok && r.FinishedAt != nil {
			s.applyCodingPersistedRun(ref, r)
			return ref
		}
		return markTaskNeedsReconcile(ref, "未在当前任务运行时中找到关联任务，请核对原后台或重新确认。")
	}
	if !s.codingTaskBelongsToGoal(view, g.ID) {
		return markTaskNeedsReconcile(ref, "关联任务与当前工作区或目标不匹配。")
	}
	if boundRev, boundSpecRev, parsed := parseCodingGoalRevision(codingTaskGoalRevision(view)); parsed {
		if (boundSpecRev > 0 && g.SpecRevision != boundSpecRev) || link.GoalRevision < boundRev {
			return markTaskNeedsReconcile(ref, "目标修订已变化，原任务关联待核对。")
		}
	}
	if strings.TrimSpace(codingGoalText(g)) != strings.TrimSpace(view.Goal) {
		return markTaskNeedsReconcile(ref, "目标内容已修订，原任务关联待核对。")
	}

	ref.RunID = codingGoalRunID(view)
	ref.Stage = string(view.Stage)
	ref.Summary = codingTaskBoardSummary(view)
	ref.SubagentSummary = currentRunSubagentSummary(view)
	if !view.UpdatedAt.IsZero() {
		ts := view.UpdatedAt
		ref.UpdatedAt = &ts
	}
	ref.Agent = s.codingTaskAgent(ref.Agent, view)

	if snap != nil && snap.authProb != nil {
		if !view.Stage.Terminal() || !codingRunSyncComplete(g, view, ref.RunID) {
			return markTaskNeedsReconcile(ref, "编码套件访问授权已撤回，当前结果未放行或未写回。")
		}
	}
	if view.Stage.Terminal() && g.Status == goalbook.GoalPaused && !codingRunSyncComplete(g, view, ref.RunID) {
		return markTaskNeedsReconcile(ref, "目标已暂停，任务终态尚未写回，请恢复目标后核对。")
	}

	if view.Stage == taskruntime.StagePendingReview {
		if g.Status != goalbook.GoalActive {
			return markTaskNeedsReconcile(ref, "目标当前非进行中状态，待人工复核操作已暂停。")
		}
		if g.PendingQuestion != nil {
			return markTaskNeedsReconcile(ref, "目标存在待答复问题，待人工复核操作已暂停。")
		}
		ref.Status = "pending_review"
		ref.StatusLabel = "待人工复核"
		if p, hasPerm := firstOpenPermission(view); hasPerm {
			ref.PendingApproval = &uiprotocol.BoardTaskApprovalRef{
				Run:           string(p.Run),
				GrantEpoch:    p.GrantEpoch,
				PermissionRef: p.Ref,
				Purpose:       sanitizePublicText(p.Purpose),
				TaskRevision:  view.Revision,
			}
		}
		return ref
	}

	if view.Stage.Active() {
		if p, hasPerm := firstOpenPermission(view); hasPerm {
			if g.Status != goalbook.GoalActive {
				return markTaskNeedsReconcile(ref, "目标当前非进行中状态，待批准操作已暂停。")
			}
			if g.PendingQuestion != nil {
				return markTaskNeedsReconcile(ref, "目标存在待答复问题，待批准操作已暂停。")
			}
			ref.Status = "pending_approval"
			ref.StatusLabel = "待批准"
			ref.PendingApproval = &uiprotocol.BoardTaskApprovalRef{
				Run:           string(p.Run),
				GrantEpoch:    p.GrantEpoch,
				PermissionRef: p.Ref,
				Purpose:       sanitizePublicText(p.Purpose),
				TaskRevision:  view.Revision,
			}
			return ref
		}
	}

	switch view.Stage {
	case taskruntime.StageReconciling:
		if ref.SubagentSummary != nil && ref.SubagentSummary.Unconfirmed > 0 {
			return markTaskNeedsReconcile(ref, fmt.Sprintf("存在 %d 个未确认子运行，正在核对所属执行容器回收状态，已阻止重发。", ref.SubagentSummary.Unconfirmed))
		}
		return markTaskNeedsReconcile(ref, "后台重启后正在核对残留运行状态。")
	case taskruntime.StagePaused:
		ref.Status, ref.StatusLabel = "paused", "已暂停"
	case taskruntime.StageSucceeded:
		if codingDeliverable(view) {
			ref.Status, ref.StatusLabel = "succeeded", "已成功"
		} else {
			ref.Status, ref.StatusLabel = "failed", "已失败"
		}
	case taskruntime.StageFailed, taskruntime.StageVerificationFail:
		ref.Status, ref.StatusLabel = "failed", "已失败"
	case taskruntime.StageCanceled:
		ref.Status, ref.StatusLabel = "canceled", "已取消"
	default:
		ref.Status, ref.StatusLabel = "in_progress", "执行中"
	}
	return ref
}
