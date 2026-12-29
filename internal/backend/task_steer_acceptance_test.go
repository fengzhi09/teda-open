package backend

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"teda/internal/codingsop"
	"teda/internal/goalbook"
	"teda/internal/runmodel"
	"teda/internal/taskruntime"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

type f043CodingHarness struct {
	t          *testing.T
	env        *codingTaskEnv
	rt         *taskruntime.Runtime
	svc        *Service
	ts         *httptest.Server
	cli        *uiclient.Client
	implCalls  atomic.Int32
	clockMu    sync.Mutex
	curTime    time.Time
	reviewTTL  time.Duration
	verifier   runmodel.Verifier
	boardStore *goalbook.Store
	goal       goalbook.Goal
}

func newF043CodingHarness(t *testing.T, mainContent string, reviewTTL time.Duration) *f043CodingHarness {
	t.Helper()
	h := &f043CodingHarness{
		t:         t,
		curTime:   time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC),
		reviewTTL: reviewTTL,
	}
	h.env = newCodingTaskEnv(t, func(_ context.Context, spec runmodel.RunSpec, _ runmodel.Observer) error {
		h.implCalls.Add(1)
		return os.WriteFile(filepath.Join(spec.Spec.Workspace.Root, "main.go"), []byte(mainContent), 0o600)
	})
	h.env.cfg.Tasks.Profiles = append(h.env.cfg.Tasks.Profiles, TaskProfile{
		Ref: "p-coding-pro", Label: "编码强化档位", Agent: "pi", Model: "synthetic-pro",
		Available: true,
		Runtime:   runmodel.RuntimeProfile{Ref: "p-coding-pro", Digest: "prof-dig-pro", Image: "img@sha256:1111", Argv: []string{"fake-pro"}, Model: "synthetic-pro"},
	})
	h.start()
	t.Cleanup(h.stop)
	return h
}

func (h *f043CodingHarness) now() time.Time {
	h.clockMu.Lock()
	defer h.clockMu.Unlock()
	return h.curTime
}

func (h *f043CodingHarness) setNow(ts time.Time) {
	h.clockMu.Lock()
	h.curTime = ts
	h.clockMu.Unlock()
}

func (h *f043CodingHarness) start() {
	h.t.Helper()
	h.stop()
	verifier := h.verifier
	if verifier == nil {
		verifier = h.env.verify
	}
	rt, err := taskruntime.New(taskruntime.Config{
		Dir:       h.env.rtDir,
		Executor:  h.env.exec,
		Preparer:  h.env.verify,
		Verifier:  verifier,
		ReviewTTL: h.reviewTTL,
		Now:       h.now,
		CodingSOP: &taskruntime.CodingSOPConfig{
			PlanModel: func(_ context.Context, _ codingsop.RenderedPrompt) (string, error) {
				b, _ := json.Marshal(codingsop.PlanResponse{
					PromptVersion: codingsop.PlanPromptID,
					Summary:       "修复 main.go 库存逻辑",
					TargetFiles:   []string{"main.go"},
					Steps:         []codingsop.PlanStep{{ID: "s1", Summary: "更新 main.go", TargetFiles: []string{"main.go"}, Verification: "go test ./..."}},
				})
				return string(b), nil
			},
		},
	})
	if err != nil {
		h.t.Fatalf("taskruntime.New: %v", err)
	}
	tasks := *h.env.cfg.Tasks
	tasks.Runtime = rt
	cfg := h.env.cfg
	cfg.Tasks = &tasks
	svc, err := New(cfg)
	if err != nil {
		_ = rt.Close(context.Background())
		h.t.Fatalf("backend.New: %v", err)
	}
	ts := httptest.NewServer(svc.Handler(HandlerOptions{}))
	cli, err := uiclient.New(uiclient.Config{URL: ts.URL, Token: "token-0123456789", InstanceID: svc.InstanceID()})
	if err != nil {
		ts.Close()
		svc.Close()
		_ = rt.Close(context.Background())
		h.t.Fatalf("uiclient.New: %v", err)
	}
	h.rt, h.svc, h.ts, h.cli = rt, svc, ts, cli
}

func (h *f043CodingHarness) stop() {
	if h.ts != nil {
		h.ts.Close()
		h.ts = nil
	}
	if h.svc != nil {
		h.svc.Close()
		h.svc = nil
	}
	if h.rt != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = h.rt.Close(ctx)
		h.rt = nil
	}
}

// driveToPendingReview 创建绑定目标板的编码任务，在计划审批时补充无声明式断言的新要求，
// 放行重规划后的新计划，返回任务 ID（到达终态或 pending_review）。
func (h *f043CodingHarness) driveSteeredCodingTask(addition string) string {
	h.t.Helper()
	ctx := context.Background()
	st, g := createCodingBoardGoal(h.t, h.svc, "F043 复核闭环目标", "修复 main.go 库存低阈值逻辑")
	h.boardStore, h.goal = st, g

	sub := callOK[uiprotocol.TaskDetailOut](h.t, h.cli, uiprotocol.FuncTasksSubmit, uiprotocol.TasksSubmitArgs{
		ExpectedBackendInstanceID: h.svc.InstanceID(),
		CommandID:                 "f043-sub",
		Goal:                      codingGoalText(g),
		GoalMode:                  uiprotocol.TaskGoalHost,
		ProfileRef:                "p-coding",
		WorkspaceRef:              "ws-main",
		VerifierRef:               "v-coding",
		BoardGoalID:               g.ID,
		BoardGoalRevision:         g.Revision,
	})
	ap1 := waitCodingTaskState(h.t, h.cli, sub.TaskID, func(d uiprotocol.TaskDetailOut) bool {
		return len(d.Pending) == 1 && strings.HasPrefix(d.Pending[0].PermissionRef, "codingsop-approve-")
	})
	oldRun := ap1.Pending[0].Run

	pv, err := h.cli.TasksSteerPreview(ctx, uiprotocol.TasksSteerPreviewArgs{
		TaskID:           sub.TaskID,
		ExpectedRun:      oldRun,
		ExpectedRevision: ap1.Revision,
		Addition:         addition,
		ProfileRef:       "p-coding-pro",
	})
	if err != nil {
		h.t.Fatalf("TasksSteerPreview: %v", err)
	}
	if _, err := h.cli.TasksSteerConfirm(ctx, uiprotocol.TasksSteerConfirmArgs{
		CommandID:              "f043-steer-confirm",
		TaskID:                 sub.TaskID,
		ExpectedRevision:       pv.Revision,
		ExpectedWorkspaceID:    pv.WorkspaceID,
		ExpectedWorkspaceRef:   pv.WorkspaceRef,
		ExpectedGoalID:         pv.GoalID,
		ExpectedRun:            pv.ActiveRun,
		ExpectedConfigRevision: pv.ConfigRevision,
		PreviewDigest:          pv.PreviewDigest,
		Addition:               addition,
		ProfileRef:             "p-coding-pro",
	}); err != nil {
		h.t.Fatalf("TasksSteerConfirm: %v", err)
	}
	ap2 := waitCodingTaskState(h.t, h.cli, sub.TaskID, func(d uiprotocol.TaskDetailOut) bool {
		return len(d.Pending) == 1 && d.Pending[0].Run != oldRun && strings.HasPrefix(d.Pending[0].PermissionRef, "codingsop-approve-")
	})
	callOK[uiprotocol.TaskDetailOut](h.t, h.cli, uiprotocol.FuncTasksRespond, uiprotocol.TasksRespondArgs{
		ExpectedBackendInstanceID: h.svc.InstanceID(),
		CommandID:                 "f043-ap2",
		TaskID:                    sub.TaskID,
		ExpectedRevision:          ap2.Revision,
		Run:                       ap2.Pending[0].Run,
		GrantEpoch:                ap2.Pending[0].GrantEpoch,
		PermissionRef:             ap2.Pending[0].PermissionRef,
		OptionID:                  uiprotocol.TaskPermissionAllowOnce,
	})
	return sub.TaskID
}

func fetchF043BoardGoal(t *testing.T, cli *uiclient.Client, goalID string) uiprotocol.BoardGoal {
	t.Helper()
	board := callOK[uiprotocol.BoardOut](t, cli, uiprotocol.FuncBoardGet, uiprotocol.BoardGetArgs{})
	for _, g := range board.Goals {
		if g.ID == goalID {
			return g
		}
	}
	t.Fatalf("goal %s not found on board", goalID)
	return uiprotocol.BoardGoal{}
}

func TestTasksSteerReviewBackendEndToEndReverifyApproveRejectAndBoardEvidence(t *testing.T) {
	ctx := context.Background()
	const addition = "售罄时返回 soldOut 灰色提示"
	const mainWithSoldOut = "package main\n\nfunc checkStock(n int) string {\n\tif n == 0 {\n\t\treturn \"soldOut\"\n\t}\n\tif n < 5 {\n\t\treturn \"low\"\n\t}\n\treturn \"ok\"\n}\n"

	t.Run("reverify_omitted_fails_without_rerun_and_complete_passes_with_machine_reverified_evidence", func(t *testing.T) {
		// 1. 漏做补充条件（仅满足旧逻辑 n < 5） -> 补断言复验必须拦下，绝不误报成功
		hFail := newF043CodingHarness(t, codingMainFixed, time.Hour)
		taskFail := hFail.driveSteeredCodingTask(addition)
		prFail := waitCodingTaskState(t, hFail.cli, taskFail, func(d uiprotocol.TaskDetailOut) bool {
			return d.Stage == string(taskruntime.StagePendingReview)
		})
		if prFail.Failure != nil || prFail.CodingSOP == nil || prFail.CodingSOP.Status != string(codingsop.StatusPendingReview) || prFail.CodingSOP.Deliverable {
			t.Fatalf("expected clean pending_review (not env_error/failed), got failure=%+v sop=%+v", prFail.Failure, prFail.CodingSOP)
		}
		if prFail.Verification == nil || prFail.Verification.Source != uiprotocol.TaskVerificationSourcePendingReview ||
			prFail.Verification.MachinePassed == nil || !*prFail.Verification.MachinePassed {
			t.Fatalf("expected verification to expose pending_human_review + machine_passed=true, got %+v", prFail.Verification)
		}
		// 看板同步暴露 pending_review 与复用的 PendingApproval
		bgPending := fetchF043BoardGoal(t, hFail.cli, hFail.goal.ID)
		if bgPending.CurrentTask == nil || bgPending.CurrentTask.Status != "pending_review" || bgPending.CurrentTask.PendingApproval == nil ||
			bgPending.CurrentTask.PendingApproval.PermissionRef != prFail.Steer.Acceptance.Review.PermissionRef {
			t.Fatalf("expected board CurrentTask pending_review with reused PendingApproval, got %+v", bgPending.CurrentTask)
		}

		revFail := prFail.Steer.Acceptance.Review
		rejected, err := hFail.cli.TasksSteerReview(ctx, uiprotocol.TasksSteerReviewArgs{
			CommandID:            "cmd-rev-omitted",
			TaskID:               taskFail,
			Action:               uiprotocol.TaskSteerReviewActionReverify,
			ExpectedRevision:     prFail.Revision,
			ExpectedWorkspaceID:  hFail.svc.workspaceIdentity().WorkspaceID,
			ExpectedWorkspaceRef: revFail.WorkspaceRef,
			ExpectedGoalID:       revFail.GoalID,
			ExpectedGoalRevision: revFail.GoalRevision,
			ExpectedRun:          revFail.Run,
			ExpectedGrantEpoch:   revFail.GrantEpoch,
			ExpectedPatchDigest:  revFail.PatchDigest,
			ExpectedCandidateID:  revFail.CandidateID,
			ExpectedSteerIDs:     []string{revFail.UnverifiedItems[0].SteerID},
			PermissionRef:        revFail.PermissionRef,
			ReviewDigest:         revFail.ReviewDigest,
			Assertions:           []uiprotocol.TaskSteerAssertion{{Kind: runmodel.AssertFileContains, Name: "售罄分支", Path: "main.go", Text: `"soldOut"`}},
		})
		if err != nil {
			t.Fatalf("TasksSteerReview reverify fail case: %v", err)
		}
		if rejected.Stage != string(taskruntime.StageVerificationFail) || rejected.CodingSOP.Deliverable || hFail.implCalls.Load() != 1 {
			t.Fatalf("omitted requirement must fail on same candidate without L2 rerun: stage=%s deliv=%v calls=%d", rejected.Stage, rejected.CodingSOP.Deliverable, hFail.implCalls.Load())
		}
		bgRejected := fetchF043BoardGoal(t, hFail.cli, hFail.goal.ID)
		if len(bgRejected.Deliveries) != 0 {
			t.Fatalf("failed reverify must not create board delivery: %+v", bgRejected.Deliveries)
		}

		// 2. 完整实现（含 soldOut）-> 同一冻结候选补断言复验通过，生成机器复验交付证据
		hPass := newF043CodingHarness(t, mainWithSoldOut, time.Hour)
		taskPass := hPass.driveSteeredCodingTask(addition)
		prPass := waitCodingTaskState(t, hPass.cli, taskPass, func(d uiprotocol.TaskDetailOut) bool {
			return d.Stage == string(taskruntime.StagePendingReview)
		})
		revPass := prPass.Steer.Acceptance.Review
		passed, err := hPass.cli.TasksSteerReview(ctx, uiprotocol.TasksSteerReviewArgs{
			CommandID:            "cmd-rev-complete",
			TaskID:               taskPass,
			Action:               uiprotocol.TaskSteerReviewActionReverify,
			ExpectedRevision:     prPass.Revision,
			ExpectedWorkspaceID:  hPass.svc.workspaceIdentity().WorkspaceID,
			ExpectedWorkspaceRef: revPass.WorkspaceRef,
			ExpectedGoalID:       revPass.GoalID,
			ExpectedGoalRevision: revPass.GoalRevision,
			ExpectedRun:          revPass.Run,
			ExpectedGrantEpoch:   revPass.GrantEpoch,
			ExpectedPatchDigest:  revPass.PatchDigest,
			ExpectedCandidateID:  revPass.CandidateID,
			PermissionRef:        revPass.PermissionRef,
			ReviewDigest:         revPass.ReviewDigest,
			Assertions:           []uiprotocol.TaskSteerAssertion{{Kind: runmodel.AssertFileContains, Name: "售罄分支", Path: "main.go", Text: `"soldOut"`}},
		})
		if err != nil {
			t.Fatalf("TasksSteerReview reverify pass case: %v", err)
		}
		if passed.Stage != string(taskruntime.StageSucceeded) || passed.Verification.Verdict != string(runmodel.VerdictVerified) ||
			passed.Verification.Source != uiprotocol.TaskVerificationSourceMachineReverified || !passed.CodingSOP.Deliverable || hPass.implCalls.Load() != 1 {
			t.Fatalf("unexpected reverify pass outcome: stage=%s ver=%+v sop=%+v calls=%d", passed.Stage, passed.Verification, passed.CodingSOP, hPass.implCalls.Load())
		}
		bgPassed := fetchF043BoardGoal(t, hPass.cli, hPass.goal.ID)
		if len(bgPassed.Deliveries) != 1 {
			t.Fatalf("expected 1 synced board delivery after reverify pass, got %+v", bgPassed.Deliveries)
		}
	})

	t.Run("reuse_tasks_respond_approve_and_reject_with_honest_human_vs_machine_markers", func(t *testing.T) {
		// 1. 通过既有任务审批接口 ui.tasks.respond 显式人工核准
		hAp := newF043CodingHarness(t, mainWithSoldOut, time.Hour)
		taskAp := hAp.driveSteeredCodingTask(addition)
		prAp := waitCodingTaskState(t, hAp.cli, taskAp, func(d uiprotocol.TaskDetailOut) bool {
			return d.Stage == string(taskruntime.StagePendingReview)
		})
		if len(prAp.Pending) != 1 {
			t.Fatalf("expected 1 open review permission in Pending, got %+v", prAp.Pending)
		}
		approved := callOK[uiprotocol.TaskDetailOut](t, hAp.cli, uiprotocol.FuncTasksRespond, uiprotocol.TasksRespondArgs{
			ExpectedBackendInstanceID: hAp.svc.InstanceID(),
			CommandID:                 "cmd-respond-ap",
			TaskID:                    taskAp,
			ExpectedRevision:          prAp.Revision,
			Run:                       prAp.Pending[0].Run,
			GrantEpoch:                prAp.Pending[0].GrantEpoch,
			PermissionRef:             prAp.Pending[0].PermissionRef,
			OptionID:                  uiprotocol.TaskPermissionAllowOnce,
		})
		if approved.Stage != string(taskruntime.StageSucceeded) || hAp.implCalls.Load() != 1 {
			t.Fatalf("expected StageSucceeded without L2 rerun, stage=%s calls=%d", approved.Stage, hAp.implCalls.Load())
		}
		if approved.Verification.Verdict != string(runmodel.VerdictInconclusive) ||
			approved.Verification.Source != uiprotocol.TaskVerificationSourceHumanApproved || !approved.Verification.HumanReviewed ||
			approved.CodingSOP.Status != string(codingsop.StatusHumanApproved) || !approved.CodingSOP.Deliverable {
			t.Fatalf("human approval must explicitly separate human review from full machine verified: ver=%+v sop=%+v", approved.Verification, approved.CodingSOP)
		}
		bgAp := fetchF043BoardGoal(t, hAp.cli, hAp.goal.ID)
		if len(bgAp.Deliveries) != 1 {
			t.Fatalf("expected 1 board delivery with human_review evidence, got %+v", bgAp.Deliveries)
		}
		hasHumanEvidence := false
		for _, ev := range bgAp.Deliveries[0].Evidence {
			if ev.Source == "human_review:steer_acceptance" && !ev.Verified {
				hasHumanEvidence = true
			}
		}
		if !hasHumanEvidence {
			t.Fatalf("board delivery must explicitly carry unverified human_review evidence, got %+v", bgAp.Deliveries[0].Evidence)
		}

		// 2. 通过既有任务审批接口 ui.tasks.respond 显式驳回
		hRej := newF043CodingHarness(t, codingMainFixed, time.Hour)
		taskRej := hRej.driveSteeredCodingTask(addition)
		prRej := waitCodingTaskState(t, hRej.cli, taskRej, func(d uiprotocol.TaskDetailOut) bool {
			return d.Stage == string(taskruntime.StagePendingReview)
		})
		rejected := callOK[uiprotocol.TaskDetailOut](t, hRej.cli, uiprotocol.FuncTasksRespond, uiprotocol.TasksRespondArgs{
			ExpectedBackendInstanceID: hRej.svc.InstanceID(),
			CommandID:                 "cmd-respond-rej",
			TaskID:                    taskRej,
			ExpectedRevision:          prRej.Revision,
			Run:                       prRej.Pending[0].Run,
			GrantEpoch:                prRej.Pending[0].GrantEpoch,
			PermissionRef:             prRej.Pending[0].PermissionRef,
			OptionID:                  uiprotocol.TaskPermissionReject,
		})
		if rejected.Stage != string(taskruntime.StageVerificationFail) || rejected.Failure == nil ||
			rejected.Failure.Kind != string(taskruntime.FailureHumanReviewRejected) || rejected.CodingSOP.Deliverable || hRej.implCalls.Load() != 1 {
			t.Fatalf("unexpected reject outcome: stage=%s failure=%+v sop=%+v calls=%d", rejected.Stage, rejected.Failure, rejected.CodingSOP, hRej.implCalls.Load())
		}
	})
}

func TestTasksSteerReviewBindingsExpiryRestartReplayAndMachineFailureGuard(t *testing.T) {
	ctx := context.Background()
	const addition = "补充售罄提示"
	const mainWithSoldOut = "package main\n\nfunc checkStock(n int) string {\n\tif n == 0 {\n\t\treturn \"soldOut\"\n\t}\n\tif n < 5 {\n\t\treturn \"low\"\n\t}\n\treturn \"ok\"\n}\n"

	// 1. 机器检查失败（行为失败或规范失败）绝不能进入 pending_review，也不得被手动确认掩盖
	t.Run("machine_failure_cannot_be_masked", func(t *testing.T) {
		hBad := newF043CodingHarness(t, codingMainBuggy, time.Hour)
		taskBad := hBad.driveSteeredCodingTask(addition)
		failed := waitCodingTaskState(t, hBad.cli, taskBad, func(d uiprotocol.TaskDetailOut) bool {
			return d.Stage == string(taskruntime.StageVerificationFail)
		})
		if failed.Steer != nil && failed.Steer.Acceptance != nil && failed.Steer.Acceptance.Review != nil {
			t.Fatalf("failed machine check must NOT produce pending review: %+v", failed.Steer.Acceptance.Review)
		}
		_, err := hBad.cli.TasksSteerReview(ctx, uiprotocol.TasksSteerReviewArgs{
			CommandID:        "cmd-mask-bad",
			TaskID:           taskBad,
			Action:           uiprotocol.TaskSteerReviewActionApprove,
			ExpectedRevision: failed.Revision,
			PermissionRef:    "steer-review-fake",
			ReviewDigest:     "sr-0000000000000000",
		})
		requireSteerUIErr(t, err, uiprotocol.CodeInvalidState)
	})

	// 2. 全量 6 维错绑拒绝、目标板修订失效、重启保持、旧实例拒绝、审批过期拒绝、丢回执重放与冲突、以及旧视图 v1 兼容
	t.Run("bindings_expiry_restart_replay_and_legacy_view", func(t *testing.T) {
		h := newF043CodingHarness(t, mainWithSoldOut, 30*time.Minute)
		taskID := h.driveSteeredCodingTask(addition)
		pr := waitCodingTaskState(t, h.cli, taskID, func(d uiprotocol.TaskDetailOut) bool {
			return d.Stage == string(taskruntime.StagePendingReview)
		})
		rev := pr.Steer.Acceptance.Review
		baseArgs := uiprotocol.TasksSteerReviewArgs{
			CommandID:            "cmd-base",
			TaskID:               taskID,
			Action:               uiprotocol.TaskSteerReviewActionApprove,
			ExpectedRevision:     pr.Revision,
			ExpectedWorkspaceID:  h.svc.workspaceIdentity().WorkspaceID,
			ExpectedWorkspaceRef: rev.WorkspaceRef,
			ExpectedGoalID:       rev.GoalID,
			ExpectedGoalRevision: rev.GoalRevision,
			ExpectedRun:          rev.Run,
			ExpectedGrantEpoch:   rev.GrantEpoch,
			ExpectedPatchDigest:  rev.PatchDigest,
			ExpectedCandidateID:  rev.CandidateID,
			ExpectedSteerIDs:     []string{rev.UnverifiedItems[0].SteerID},
			PermissionRef:        rev.PermissionRef,
			ReviewDigest:         rev.ReviewDigest,
		}

		// 错绑拒绝：工作区 / 目标 / 运行 / 修订 / 补丁摘要 / 补充要求摘要
		wrongAccess := []struct {
			name string
			edit func(*uiprotocol.TasksSteerReviewArgs)
		}{
			{"wrong_ws_id", func(a *uiprotocol.TasksSteerReviewArgs) { a.ExpectedWorkspaceID = "ws-foreign" }},
			{"wrong_ws_ref", func(a *uiprotocol.TasksSteerReviewArgs) { a.ExpectedWorkspaceRef = "ws-other" }},
			{"wrong_goal_id", func(a *uiprotocol.TasksSteerReviewArgs) { a.ExpectedGoalID = "goal_foreign" }},
		}
		for _, tc := range wrongAccess {
			a := baseArgs
			a.CommandID = "cmd-" + tc.name
			tc.edit(&a)
			_, err := h.cli.TasksSteerReview(ctx, a)
			requireSteerUIErr(t, err, uiprotocol.CodeAccessDenied)
		}
		wrongRev := []struct {
			name string
			edit func(*uiprotocol.TasksSteerReviewArgs)
		}{
			{"wrong_goal_rev", func(a *uiprotocol.TasksSteerReviewArgs) { a.ExpectedGoalRevision = "r99:s99" }},
			{"wrong_run", func(a *uiprotocol.TasksSteerReviewArgs) { a.ExpectedRun = "r-0000000000000000" }},
			{"wrong_epoch", func(a *uiprotocol.TasksSteerReviewArgs) { a.ExpectedGrantEpoch = rev.GrantEpoch + 5 }},
			{"wrong_patch_digest", func(a *uiprotocol.TasksSteerReviewArgs) { a.ExpectedPatchDigest = "badpatch" }},
			{"wrong_candidate_id", func(a *uiprotocol.TasksSteerReviewArgs) { a.ExpectedCandidateID = "cand-0000000000000000" }},
			{"wrong_review_digest", func(a *uiprotocol.TasksSteerReviewArgs) { a.ReviewDigest = "sr-0000000000000000" }},
			{"wrong_steer_ids", func(a *uiprotocol.TasksSteerReviewArgs) { a.ExpectedSteerIDs = []string{"st-0000000000000000"} }},
			{"wrong_perm_ref", func(a *uiprotocol.TasksSteerReviewArgs) { a.PermissionRef = "steer-review-wrong" }},
		}
		for _, tc := range wrongRev {
			a := baseArgs
			a.CommandID = "cmd-" + tc.name
			tc.edit(&a)
			_, err := h.cli.TasksSteerReview(ctx, a)
			requireSteerUIErr(t, err, uiprotocol.CodeRevisionMismatch)
		}

		// 旧视图 v1 不得暴露修订 2 的 Verification.Source/MachinePassed/Steer，并拒绝 ui.tasks.steer.review
		legacyDetail := legacyTaskDetailOut(pr)
		if legacyDetail.Steer != nil || legacyDetail.Verification.Source != "" || legacyDetail.Verification.MachinePassed != nil || legacyDetail.Verification.HumanReviewed {
			t.Fatalf("legacyTaskDetailOut leaked v2 review fields: %+v", legacyDetail.Verification)
		}

		// 重启后台与运行时：保持 pending_review 且不重跑 L2，旧实例 ID 被拒
		oldInstanceID := h.svc.InstanceID()
		h.start()
		reloaded := callOK[uiprotocol.TaskDetailOut](t, h.cli, uiprotocol.FuncTasksGet, uiprotocol.TasksGetArgs{TaskID: taskID})
		if reloaded.Stage != string(taskruntime.StagePendingReview) || h.implCalls.Load() != 1 ||
			reloaded.Steer == nil || reloaded.Steer.Acceptance == nil || reloaded.Steer.Acceptance.Review == nil ||
			reloaded.Steer.Acceptance.Review.ReviewDigest != rev.ReviewDigest {
			t.Fatalf("restart must preserve pending_review without rerunning L2: stage=%s calls=%d", reloaded.Stage, h.implCalls.Load())
		}
		staleInst := baseArgs
		staleInst.CommandID = "cmd-stale-inst"
		staleInst.ExpectedBackendInstanceID = oldInstanceID
		_, err := h.cli.TasksSteerReview(ctx, staleInst)
		requireSteerUIErr(t, err, uiprotocol.CodeBackendChanged)

		// 推进时钟至过期后：Review.Expired=true, CanApprove=false, approve 与 respond(allow_once) 均被拒
		h.setNow(h.now().Add(31 * time.Minute))
		expDetail := callOK[uiprotocol.TaskDetailOut](t, h.cli, uiprotocol.FuncTasksGet, uiprotocol.TasksGetArgs{TaskID: taskID})
		if !expDetail.Steer.Acceptance.Review.Expired || expDetail.Steer.Acceptance.Review.CanApprove || expDetail.Steer.Acceptance.Review.BlockedReason == "" {
			t.Fatalf("expected expired review projection, got %+v", expDetail.Steer.Acceptance.Review)
		}
		expReview := expDetail.Steer.Acceptance.Review
		if expReview.ExpiredReason == "" || !expReview.CanReverify || !expReview.CanReject ||
			!slices.Contains(expReview.ContinueActions, uiprotocol.TaskSteerReviewActionReverify) ||
			!slices.Contains(expReview.ContinueActions, uiprotocol.TaskSteerReviewActionReject) ||
			!slices.Contains(expReview.ContinueActions, "cancel") {
			t.Fatalf("expired review must expose verifiable reason and legal continue paths: %+v", expReview)
		}
		expArgs := baseArgs
		expArgs.CommandID = "cmd-expired-approve"
		_, err = h.cli.TasksSteerReview(ctx, expArgs)
		requireSteerUIErr(t, err, uiprotocol.CodeInvalidState)
		err = h.cli.Call(ctx, uiprotocol.FuncTasksRespond, uiprotocol.TasksRespondArgs{
			ExpectedBackendInstanceID: h.svc.InstanceID(),
			CommandID:                 "cmd-expired-respond",
			TaskID:                    taskID,
			ExpectedRevision:          reloaded.Revision,
			Run:                       rev.Run,
			GrantEpoch:                rev.GrantEpoch,
			PermissionRef:             rev.PermissionRef,
			OptionID:                  uiprotocol.TaskPermissionAllowOnce,
		}, &uiprotocol.TaskDetailOut{})
		requireSteerUIErr(t, err, uiprotocol.CodeInvalidState)

		// 回到有效期内完成核准 -> 丢回执重放（同实例 & 重启后）幂等返回、篡改参数重放报 Conflict、零重跑 L2
		h.setNow(h.now().Add(-10 * time.Minute))
		okArgs := baseArgs
		okArgs.CommandID = "cmd-review-idem-final"
		approved, err := h.cli.TasksSteerReview(ctx, okArgs)
		if err != nil {
			t.Fatalf("TasksSteerReview approve: %v", err)
		}
		if approved.Stage != string(taskruntime.StageSucceeded) || h.implCalls.Load() != 1 {
			t.Fatalf("expected succeeded with 1 L2 call, got stage=%s calls=%d", approved.Stage, h.implCalls.Load())
		}
		replayed, err := h.cli.TasksSteerReview(ctx, okArgs)
		if err != nil || replayed.Revision != approved.Revision || replayed.Stage != string(taskruntime.StageSucceeded) {
			t.Fatalf("lost-receipt replay failed: detail=%+v err=%v", replayed, err)
		}
		conflictArgs := okArgs
		conflictArgs.Action = uiprotocol.TaskSteerReviewActionReject
		_, err = h.cli.TasksSteerReview(ctx, conflictArgs)
		requireSteerUIErr(t, err, uiprotocol.CodeConflict)

		// 重启后台后再次重放同 command_id -> 依然幂等成功，绝不重跑 L2
		h.start()
		replayedAfterRestart, err := h.cli.TasksSteerReview(ctx, okArgs)
		if err != nil || replayedAfterRestart.Stage != string(taskruntime.StageSucceeded) || h.implCalls.Load() != 1 {
			t.Fatalf("restart lost-receipt replay failed: stage=%s calls=%d err=%v", replayedAfterRestart.Stage, h.implCalls.Load(), err)
		}
	})

	// 3. 目标板存在待答问题或目标内容变更时，旧待复核审批必须被拦截
	t.Run("board_goal_pending_question_blocks_stale_review_approval", func(t *testing.T) {
		h := newF043CodingHarness(t, mainWithSoldOut, time.Hour)
		taskID := h.driveSteeredCodingTask(addition)
		pr := waitCodingTaskState(t, h.cli, taskID, func(d uiprotocol.TaskDetailOut) bool {
			return d.Stage == string(taskruntime.StagePendingReview)
		})
		rev := pr.Steer.Acceptance.Review
		latest, err := h.boardStore.GetGoal(h.goal.ID)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := h.boardStore.Ask(goalbook.AskInput{
			CommandMeta:  goalbook.CommandMeta{CommandID: "q-block-review", ExpectedRevision: latest.Revision},
			GoalID:       h.goal.ID,
			QuestionSpec: goalbook.QuestionSpec{Kind: goalbook.QuestionText, Prompt: "请确认售罄文案是否需国际化？"},
		}); err != nil {
			t.Fatal(err)
		}
		_, err = h.cli.TasksSteerReview(ctx, uiprotocol.TasksSteerReviewArgs{
			CommandID:            "cmd-blocked-by-question",
			TaskID:               taskID,
			Action:               uiprotocol.TaskSteerReviewActionApprove,
			ExpectedRevision:     pr.Revision,
			ExpectedWorkspaceID:  h.svc.workspaceIdentity().WorkspaceID,
			ExpectedWorkspaceRef: rev.WorkspaceRef,
			ExpectedGoalID:       rev.GoalID,
			ExpectedGoalRevision: rev.GoalRevision,
			ExpectedRun:          rev.Run,
			ExpectedGrantEpoch:   rev.GrantEpoch,
			ExpectedPatchDigest:  rev.PatchDigest,
			ExpectedCandidateID:  rev.CandidateID,
			PermissionRef:        rev.PermissionRef,
			ReviewDigest:         rev.ReviewDigest,
		})
		requireSteerUIErr(t, err, uiprotocol.CodeInvalidState)
	})
}

// TestTasksSteerReviewExpiredReverifyAndMachineReportProjection 补查独立复审 rv43z 第 2、3 项：
// 1) MachinePassed 必须从真实验收报告复核，报告为 rejected 时投影与写路径都不得放行；
// 2) 复核过期后不允许过期批准，但合法的机器复验仍可继续并收敛，不误伤有效任务。
func TestTasksSteerReviewExpiredReverifyAndMachineReportProjection(t *testing.T) {
	ctx := context.Background()
	const addition = "补充售罄提示"
	const mainWithSoldOut = "package main\n\nfunc checkStock(n int) string {\n\tif n == 0 {\n\t\treturn \"soldOut\"\n\t}\n\tif n < 5 {\n\t\treturn \"low\"\n\t}\n\treturn \"ok\"\n}\n"

	t.Run("machine_report_projection_rejects_tampered_verdict", func(t *testing.T) {
		env := newTaskSteerTestEnv(t, func(_ context.Context, spec runmodel.RunSpec, _ runmodel.Observer) (runmodel.ExecutionOutcome, error) {
			return runmodel.ExecutionOutcome{
				Identity:  runmodel.RunIdentity{Task: spec.Task, Run: spec.Run, GrantEpoch: spec.GrantEpoch},
				Status:    runmodel.StatusClaimedComplete,
				EndReason: "end_turn",
			}, nil
		})
		view := taskruntime.TaskView{
			ID:           "t-0123456789abcdef",
			Stage:        taskruntime.StagePendingReview,
			Verification: &runmodel.VerificationResult{Verdict: runmodel.VerdictRejected, Reason: "real machine failure", VerifierDigest: "sha256:ver-main"},
			AcceptanceReview: &runmodel.SteerAcceptanceReview{
				Status: runmodel.SteerReviewPending, MachinePassed: true,
				MachineVerdict: runmodel.VerdictVerified, VerifierDigest: "sha256:ver-main",
			},
		}
		out := env.svc.projectSteerReview(view, &TaskWorkspace{Ref: "ws-steer"})
		if out == nil || out.MachinePassed || out.CanApprove || out.CanReverify || out.BlockedReason == "" {
			t.Fatalf("tampered real report must disable machine_passed and human approval: %+v", out)
		}
	})

	t.Run("expired_review_allows_machine_reverify", func(t *testing.T) {
		h := newF043CodingHarness(t, mainWithSoldOut, 30*time.Minute)
		taskID := h.driveSteeredCodingTask(addition)
		pr := waitCodingTaskState(t, h.cli, taskID, func(d uiprotocol.TaskDetailOut) bool {
			return d.Stage == string(taskruntime.StagePendingReview)
		})
		rev := pr.Steer.Acceptance.Review
		h.setNow(h.now().Add(31 * time.Minute))
		expired := callOK[uiprotocol.TaskDetailOut](t, h.cli, uiprotocol.FuncTasksGet, uiprotocol.TasksGetArgs{TaskID: taskID})
		if !expired.Steer.Acceptance.Review.Expired || expired.Steer.Acceptance.Review.CanApprove || !expired.Steer.Acceptance.Review.CanReverify {
			t.Fatalf("expired review must forbid approval but allow machine reverify: %+v", expired.Steer.Acceptance.Review)
		}
		passed, err := h.cli.TasksSteerReview(ctx, uiprotocol.TasksSteerReviewArgs{
			CommandID:            "cmd-expired-reverify",
			TaskID:               taskID,
			Action:               uiprotocol.TaskSteerReviewActionReverify,
			ExpectedRevision:     pr.Revision,
			ExpectedWorkspaceID:  h.svc.workspaceIdentity().WorkspaceID,
			ExpectedWorkspaceRef: rev.WorkspaceRef,
			ExpectedGoalID:       rev.GoalID,
			ExpectedGoalRevision: rev.GoalRevision,
			ExpectedRun:          rev.Run,
			ExpectedGrantEpoch:   rev.GrantEpoch,
			ExpectedPatchDigest:  rev.PatchDigest,
			ExpectedCandidateID:  rev.CandidateID,
			PermissionRef:        rev.PermissionRef,
			ReviewDigest:         rev.ReviewDigest,
			Assertions:           []uiprotocol.TaskSteerAssertion{{Kind: runmodel.AssertFileContains, Name: "售罄分支", Path: "main.go", Text: `"soldOut"`}},
		})
		if err != nil {
			t.Fatalf("expired machine reverify must remain legal: %v", err)
		}
		if passed.Stage != string(taskruntime.StageSucceeded) ||
			passed.Verification.Source != uiprotocol.TaskVerificationSourceMachineReverified ||
			passed.Verification.Verdict != string(runmodel.VerdictVerified) || h.implCalls.Load() != 1 {
			t.Fatalf("expired reverify must converge on the same frozen candidate without L2 rerun: stage=%s ver=%+v calls=%d", passed.Stage, passed.Verification, h.implCalls.Load())
		}
	})
}
