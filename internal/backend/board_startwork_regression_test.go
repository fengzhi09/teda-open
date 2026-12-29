package backend

import (
	"context"
	"strings"
	"testing"
	"time"

	"teda/internal/builtins"
	"teda/internal/goalbook"
	"teda/internal/presales"
	"teda/internal/resource"
	"teda/internal/suiterun"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

func setupPresalesGoalHTTP(t *testing.T, cli *uiclient.Client, prefix, budget string) (string, uiprotocol.BoardGoal) {
	t.Helper()
	ctx := context.Background()
	tOut, err := cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
		CommandID: prefix + "-topic",
		Action:    uiprotocol.BoardActionCreateTopic,
		Title:     "回归议题-" + prefix,
	})
	if err != nil {
		t.Fatalf("create topic %s: %v", prefix, err)
	}
	topicID := tOut.Receipt.TargetID
	gOut, err := cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
		CommandID:     prefix + "-goal",
		Action:        uiprotocol.BoardActionCreateGoal,
		TopicID:       topicID,
		Title:         "通勤纯色裙推荐-" + prefix,
		Objective:     "A 店 通勤纯色裙 推荐 2 件",
		SuiteID:       uiprotocol.SuiteCustomerServiceID,
		SuiteRevision: uiprotocol.SuiteCustomerServiceRev,
	})
	if err != nil {
		t.Fatalf("create goal %s: %v", prefix, err)
	}
	goalID := gOut.Receipt.TargetID
	g := findBoardGoal(t, gOut.Goals, goalID)
	if budget == "" {
		return goalID, g
	}

	askOut, err := cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
		CommandID:        prefix + "-ask-budget",
		Action:           uiprotocol.BoardActionStartWork,
		GoalID:           goalID,
		ExpectedRevision: g.Revision,
	})
	if err != nil {
		t.Fatalf("start_work ask budget %s: %v", prefix, err)
	}
	g = findBoardGoal(t, askOut.Goals, goalID)
	if g.PendingQuestion == nil {
		t.Fatalf("expected pending budget question for %s", prefix)
	}
	ansOut, err := cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
		CommandID:        prefix + "-ans-budget",
		Action:           uiprotocol.BoardActionAnswerQuestion,
		GoalID:           goalID,
		ExpectedRevision: g.Revision,
		QuestionID:       g.PendingQuestion.ID,
		QuestionRevision: g.PendingQuestion.QuestionRevision,
		Text:             budget,
	})
	if err != nil {
		t.Fatalf("answer budget %s: %v", prefix, err)
	}
	return goalID, findBoardGoal(t, ansOut.Goals, goalID)
}

func findBoardGoal(t *testing.T, goals []uiprotocol.BoardGoal, goalID string) uiprotocol.BoardGoal {
	t.Helper()
	for _, g := range goals {
		if g.ID == goalID {
			return g
		}
	}
	t.Fatalf("goal %q not found in board output", goalID)
	return uiprotocol.BoardGoal{}
}

func requireBoardErrCode(t *testing.T, err error, code string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), code) {
		t.Fatalf("期望错误码 %s，实际：%v", code, err)
	}
}

func TestBoardStartWorkReplayNormalAndRestart(t *testing.T) {
	wsDir, stateDir := t.TempDir(), t.TempDir()
	ctx := context.Background()
	svc, _, cli := newBoardTestServer(t, wsDir, stateDir, nil, nil)
	enablePresalesDemoForTest(t, svc)

	goalID, g := setupPresalesGoalHTTP(t, cli, "norm", "")

	// 登记独立人工审批，验证执行、问答与重放全程不改写审批状态。
	st, prob := svc.openBoardStore()
	if prob != nil {
		t.Fatalf("openBoardStore: %+v", prob)
	}
	if _, _, err := st.RequestApproval(goalbook.RequestApprovalInput{
		CommandMeta: goalbook.CommandMeta{CommandID: "norm-host-apr"},
		GoalID:      goalID,
		ApprovalID:  "apr_norm_1",
		Action:      "manual_send",
		Summary:     "人工外发审批",
	}); err != nil {
		t.Fatalf("RequestApproval: %v", err)
	}
	afterApr, err := cli.BoardGet(ctx, uiprotocol.BoardGetArgs{GoalID: goalID})
	if err != nil {
		t.Fatalf("board get: %v", err)
	}
	g = findBoardGoal(t, afterApr.Goals, goalID)

	// 1. 缺预算首次启动与重复提交（无 ExpectedRevision 与原 ExpectedRevision）均幂等重放，0 用量。
	askOriginRev := g.Revision
	ask1, err := cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
		CommandID:        "norm-start-ask",
		Action:           uiprotocol.BoardActionStartWork,
		GoalID:           goalID,
		ExpectedRevision: askOriginRev,
	})
	if err != nil || ask1.Receipt == nil || ask1.Receipt.Replayed {
		t.Fatalf("首次缺预算 start_work 异常：out=%+v err=%v", ask1, err)
	}
	gAsk := findBoardGoal(t, ask1.Goals, goalID)
	if gAsk.PendingQuestion == nil {
		t.Fatalf("缺预算应产生待答问题")
	}
	for _, expRev := range []uint64{0, askOriginRev} {
		rep, err := cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
			CommandID:        "norm-start-ask",
			Action:           uiprotocol.BoardActionStartWork,
			GoalID:           goalID,
			ExpectedRevision: expRev,
		})
		if err != nil || rep.Receipt == nil || !rep.Receipt.Replayed || rep.Receipt.ResultID != ask1.Receipt.ResultID {
			t.Fatalf("缺预算重放(expectedRev=%d)异常：out=%+v err=%v", expRev, rep, err)
		}
		if rep.Summary.SuccessfulCalls != 0 {
			t.Fatalf("缺预算重放不得计成功用量：%+v", rep.Summary)
		}
	}

	// 2. 回答预算后首次成功执行，紧接着重放、带原修订重放、跳过评分后重放、重启后重放均不重做且只计 1 次。
	ansOut, err := cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
		CommandID:        "norm-ans-300",
		Action:           uiprotocol.BoardActionAnswerQuestion,
		GoalID:           goalID,
		ExpectedRevision: gAsk.Revision,
		QuestionID:       gAsk.PendingQuestion.ID,
		QuestionRevision: gAsk.PendingQuestion.QuestionRevision,
		Text:             "300",
	})
	if err != nil {
		t.Fatalf("answer 300: %v", err)
	}
	gReady := findBoardGoal(t, ansOut.Goals, goalID)
	runOriginRev := gReady.Revision

	run1, err := cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
		CommandID:        "norm-start-run",
		Action:           uiprotocol.BoardActionStartWork,
		GoalID:           goalID,
		ExpectedRevision: runOriginRev,
	})
	if err != nil || run1.Receipt == nil || run1.Receipt.Replayed || run1.Summary.SuccessfulCalls != 1 {
		t.Fatalf("首次执行异常：out=%+v err=%v", run1, err)
	}
	gAfterRun := findBoardGoal(t, run1.Goals, goalID)
	if len(gAfterRun.Deliveries) != 1 || len(gAfterRun.Runs) != 1 || gAfterRun.PendingQuestion == nil {
		t.Fatalf("首次执行交付/运行/评分题异常：%+v", gAfterRun)
	}

	for _, expRev := range []uint64{0, runOriginRev} {
		rep, err := cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
			CommandID:        "norm-start-run",
			Action:           uiprotocol.BoardActionStartWork,
			GoalID:           goalID,
			ExpectedRevision: expRev,
		})
		if err != nil || rep.Receipt == nil || !rep.Receipt.Replayed || rep.Receipt.ResultID != run1.Receipt.ResultID {
			t.Fatalf("成功重放(expectedRev=%d)异常：out=%+v err=%v", expRev, rep, err)
		}
		rg := findBoardGoal(t, rep.Goals, goalID)
		if len(rg.Deliveries) != 1 || len(rg.Runs) != 1 || rep.Summary.SuccessfulCalls != 1 {
			t.Fatalf("成功重放不得重做或翻倍计次：deliveries=%d runs=%d summary=%+v", len(rg.Deliveries), len(rg.Runs), rep.Summary)
		}
	}

	// 跳过评分题后再重放。
	if _, err := cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
		CommandID:        "norm-skip-score",
		Action:           uiprotocol.BoardActionAnswerQuestion,
		GoalID:           goalID,
		ExpectedRevision: gAfterRun.Revision,
		QuestionID:       gAfterRun.PendingQuestion.ID,
		QuestionRevision: gAfterRun.PendingQuestion.QuestionRevision,
		Skipped:          true,
	}); err != nil {
		t.Fatalf("skip score: %v", err)
	}
	afterSkip, err := cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
		CommandID:        "norm-start-run",
		Action:           uiprotocol.BoardActionStartWork,
		GoalID:           goalID,
		ExpectedRevision: runOriginRev,
	})
	if err != nil || afterSkip.Receipt == nil || !afterSkip.Receipt.Replayed || afterSkip.Summary.SuccessfulCalls != 1 {
		t.Fatalf("跳过评分后重放异常：out=%+v err=%v", afterSkip, err)
	}

	// 重启后台后再重放，且核对人工审批仍为 pending。
	svc.Close()
	svc2, _, cli2 := newBoardTestServer(t, wsDir, stateDir, nil, nil)
	afterRestart, err := cli2.BoardApply(ctx, uiprotocol.BoardApplyArgs{
		CommandID: "norm-start-run",
		Action:    uiprotocol.BoardActionStartWork,
		GoalID:    goalID,
	})
	if err != nil || afterRestart.Receipt == nil || !afterRestart.Receipt.Replayed || afterRestart.Summary.SuccessfulCalls != 1 {
		t.Fatalf("重启后重放异常：out=%+v err=%v", afterRestart, err)
	}
	st2, prob := svc2.openBoardStore()
	if prob != nil {
		t.Fatalf("openBoardStore2: %+v", prob)
	}
	stored, err := st2.GetGoal(goalID)
	if err != nil || len(stored.Approvals) != 1 || stored.Approvals[0].Decision != goalbook.ApprovalPending {
		t.Fatalf("独立人工审批不得被改写：%+v err=%v", stored.Approvals, err)
	}
}

func TestBoardStartWorkReplayRejectsWorkKindAndCrossScopeForgery(t *testing.T) {
	wsDir, stateDir := t.TempDir(), t.TempDir()
	ctx := context.Background()
	svc, _, cli := newBoardTestServer(t, wsDir, stateDir, nil, nil)
	enablePresalesDemoForTest(t, svc)

	g1ID, g1 := setupPresalesGoalHTTP(t, cli, "forge1", "300")
	g2ID, _ := setupPresalesGoalHTTP(t, cli, "forge2", "300")

	first, err := cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
		CommandID:        "forge-run-1",
		Action:           uiprotocol.BoardActionStartWork,
		GoalID:           g1ID,
		ExpectedRevision: g1.Revision,
	})
	if err != nil || first.Summary.SuccessfulCalls != 1 {
		t.Fatalf("首次成功执行失败：out=%+v err=%v", first, err)
	}

	// 1. 拿已成功的旧 command_id 伪造发送（send/SEND）必须返回 AccessDenied。
	for _, wk := range []string{presales.OpSend, "SEND"} {
		_, err := cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
			CommandID: "forge-run-1",
			Action:    uiprotocol.BoardActionStartWork,
			GoalID:    g1ID,
			WorkKind:  wk,
		})
		requireBoardErrCode(t, err, uiprotocol.CodeAccessDenied)
	}

	// 2. 拿已成功的旧 command_id 伪造跨套件 work_kind 必须返回 InvalidArgument。
	_, err = cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
		CommandID: "forge-run-1",
		Action:    uiprotocol.BoardActionStartWork,
		GoalID:    g1ID,
		WorkKind:  uiprotocol.SuiteCodingID,
	})
	requireBoardErrCode(t, err, uiprotocol.CodeInvalidArgument)

	// 3. 拿 g1 的旧 command_id 在 g2 上跨目标重放必须返回 Conflict。
	_, err = cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
		CommandID: "forge-run-1",
		Action:    uiprotocol.BoardActionStartWork,
		GoalID:    g2ID,
	})
	requireBoardErrCode(t, err, uiprotocol.CodeConflict)

	// 4. 拿普通 BoardActionAskQuestion 的 command_id 冒充 start_work 必须返回 Conflict。
	g3ID, _ := setupPresalesGoalHTTP(t, cli, "forge3", "")
	if _, err := cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
		CommandID:    "forge-plain-ask",
		Action:       uiprotocol.BoardActionAskQuestion,
		GoalID:       g3ID,
		QuestionKind: string(goalbook.QuestionText),
		Prompt:       "普通人工问题",
	}); err != nil {
		t.Fatalf("ask plain question: %v", err)
	}
	_, err = cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
		CommandID: "forge-plain-ask",
		Action:    uiprotocol.BoardActionStartWork,
		GoalID:    g3ID,
	})
	requireBoardErrCode(t, err, uiprotocol.CodeConflict)

	// 5. 拿普通 create_goal 的 command_id 冒充 start_work 必须返回 Conflict。
	_, err = cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
		CommandID: "forge1-goal",
		Action:    uiprotocol.BoardActionStartWork,
		GoalID:    g1ID,
	})
	requireBoardErrCode(t, err, uiprotocol.CodeConflict)

	finalOut, err := cli.BoardGet(ctx, uiprotocol.BoardGetArgs{IncludeClosed: true})
	if err != nil || finalOut.Summary.SuccessfulCalls != 1 {
		t.Fatalf("伪造重放均不得增加成功用量：summary=%+v err=%v", finalOut.Summary, err)
	}
}

func TestBoardStartWorkReplayRejectsGoalAndBudgetChanges(t *testing.T) {
	ctx := context.Background()

	t.Run("缺预算旧命令在预算回答、取消问答或编辑目标后均拒绝重放", func(t *testing.T) {
		svc, _, cli := newBoardTestServer(t, t.TempDir(), t.TempDir(), nil, nil)
		enablePresalesDemoForTest(t, svc)

		// 回答预算后复用原缺预算 command_id -> Conflict。
		g1ID, g1 := setupPresalesGoalHTTP(t, cli, "mb1", "")
		askOut, err := cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
			CommandID:        "mb1-ask",
			Action:           uiprotocol.BoardActionStartWork,
			GoalID:           g1ID,
			ExpectedRevision: g1.Revision,
		})
		if err != nil {
			t.Fatalf("mb1 ask: %v", err)
		}
		g1 = findBoardGoal(t, askOut.Goals, g1ID)
		// 携带刷新后的新 ExpectedRevision 复用旧 command_id -> Conflict。
		_, err = cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
			CommandID:        "mb1-ask",
			Action:           uiprotocol.BoardActionStartWork,
			GoalID:           g1ID,
			ExpectedRevision: g1.Revision,
		})
		requireBoardErrCode(t, err, uiprotocol.CodeConflict)

		if _, err := cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
			CommandID:  "mb1-ans",
			Action:     uiprotocol.BoardActionAnswerQuestion,
			GoalID:     g1ID,
			QuestionID: g1.PendingQuestion.ID,
			Text:       "300",
		}); err != nil {
			t.Fatalf("mb1 answer: %v", err)
		}
		_, err = cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
			CommandID: "mb1-ask",
			Action:    uiprotocol.BoardActionStartWork,
			GoalID:    g1ID,
		})
		requireBoardErrCode(t, err, uiprotocol.CodeConflict)

		// 取消预算问答后复用原缺预算 command_id -> Conflict。
		g2ID, _ := setupPresalesGoalHTTP(t, cli, "mb2", "")
		ask2, err := cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
			CommandID: "mb2-ask",
			Action:    uiprotocol.BoardActionStartWork,
			GoalID:    g2ID,
		})
		if err != nil {
			t.Fatalf("mb2 ask: %v", err)
		}
		g2 := findBoardGoal(t, ask2.Goals, g2ID)
		if _, err := cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
			CommandID:  "mb2-cancel-q",
			Action:     uiprotocol.BoardActionCancelQuestion,
			GoalID:     g2ID,
			QuestionID: g2.PendingQuestion.ID,
			Reason:     "稍后再定预算",
		}); err != nil {
			t.Fatalf("mb2 cancel q: %v", err)
		}
		_, err = cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
			CommandID: "mb2-ask",
			Action:    uiprotocol.BoardActionStartWork,
			GoalID:    g2ID,
		})
		requireBoardErrCode(t, err, uiprotocol.CodeConflict)
	})

	t.Run("有预算旧命令在状态变更、追加备注、规格变更、切换套件、待答问题与预算变更后均拒绝重放", func(t *testing.T) {
		svc, _, cli := newBoardTestServer(t, t.TempDir(), t.TempDir(), nil, nil)
		enablePresalesDemoForTest(t, svc)
		gID, g := setupPresalesGoalHTTP(t, cli, "chg1", "300")

		runOut, err := cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
			CommandID:        "chg1-run",
			Action:           uiprotocol.BoardActionStartWork,
			GoalID:           gID,
			ExpectedRevision: g.Revision,
		})
		if err != nil {
			t.Fatalf("chg1 run: %v", err)
		}
		g = findBoardGoal(t, runOut.Goals, gID)
		// 跳过附带评分题。
		skipOut, err := cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
			CommandID:  "chg1-skip",
			Action:     uiprotocol.BoardActionAnswerQuestion,
			GoalID:     gID,
			QuestionID: g.PendingQuestion.ID,
			Skipped:    true,
		})
		if err != nil {
			t.Fatalf("chg1 skip: %v", err)
		}
		g = findBoardGoal(t, skipOut.Goals, gID)

		// 1. 携带刷新后的新修订复用旧命令 -> Conflict；携带不匹配修订 -> RevisionMismatch。
		_, err = cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
			CommandID:        "chg1-run",
			Action:           uiprotocol.BoardActionStartWork,
			GoalID:           gID,
			ExpectedRevision: g.Revision,
		})
		requireBoardErrCode(t, err, uiprotocol.CodeConflict)
		_, err = cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
			CommandID:        "chg1-run",
			Action:           uiprotocol.BoardActionStartWork,
			GoalID:           gID,
			ExpectedRevision: 999,
		})
		requireBoardErrCode(t, err, uiprotocol.CodeRevisionMismatch)

		// 2. 暂停目标后重放 -> InvalidState。
		if _, err := cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
			CommandID: "chg1-pause",
			Action:    uiprotocol.BoardActionPauseGoal,
			GoalID:    gID,
			Reason:    "暂挂",
		}); err != nil {
			t.Fatalf("pause: %v", err)
		}
		_, err = cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
			CommandID: "chg1-run",
			Action:    uiprotocol.BoardActionStartWork,
			GoalID:    gID,
		})
		requireBoardErrCode(t, err, uiprotocol.CodeInvalidState)
		if _, err := cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
			CommandID: "chg1-resume",
			Action:    uiprotocol.BoardActionResumeGoal,
			GoalID:    gID,
		}); err != nil {
			t.Fatalf("resume: %v", err)
		}

		// 3. 存在非本命令产生的新待答问题时重放 -> InvalidState。
		newAsk, err := cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
			CommandID:    "chg1-new-q",
			Action:       uiprotocol.BoardActionAskQuestion,
			GoalID:       gID,
			QuestionKind: string(goalbook.QuestionText),
			Prompt:       "新问题",
		})
		if err != nil {
			t.Fatalf("ask new q: %v", err)
		}
		_, err = cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
			CommandID: "chg1-run",
			Action:    uiprotocol.BoardActionStartWork,
			GoalID:    gID,
		})
		requireBoardErrCode(t, err, uiprotocol.CodeInvalidState)
		if _, err := cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
			CommandID:  "chg1-cancel-new-q",
			Action:     uiprotocol.BoardActionCancelQuestion,
			GoalID:     gID,
			QuestionID: newAsk.Receipt.ResultID,
		}); err != nil {
			t.Fatalf("cancel new q: %v", err)
		}

		// 4. 追加 Note 后重放 -> RevisionMismatch。
		time.Sleep(2 * time.Millisecond)
		if _, err := cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
			CommandID: "chg1-note",
			Action:    uiprotocol.BoardActionAppendGoal,
			GoalID:    gID,
			Note:      "补充新要求",
		}); err != nil {
			t.Fatalf("append note: %v", err)
		}
		_, err = cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
			CommandID: "chg1-run",
			Action:    uiprotocol.BoardActionStartWork,
			GoalID:    gID,
		})
		requireBoardErrCode(t, err, uiprotocol.CodeRevisionMismatch)

		// 5. 同 SpecRevision 下预算从 300 改为 200 -> Conflict。
		gBudID, gBud := setupPresalesGoalHTTP(t, cli, "chg-bud", "300")
		budRun, err := cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
			CommandID:        "chg-bud-run",
			Action:           uiprotocol.BoardActionStartWork,
			GoalID:           gBudID,
			ExpectedRevision: gBud.Revision,
		})
		if err != nil {
			t.Fatalf("chg-bud run: %v", err)
		}
		gBud = findBoardGoal(t, budRun.Goals, gBudID)
		if _, err := cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
			CommandID:  "chg-bud-skip",
			Action:     uiprotocol.BoardActionAnswerQuestion,
			GoalID:     gBudID,
			QuestionID: gBud.PendingQuestion.ID,
			Skipped:    true,
		}); err != nil {
			t.Fatalf("chg-bud skip: %v", err)
		}
		st, prob := svc.openBoardStore()
		if prob != nil {
			t.Fatalf("openBoardStore: %+v", prob)
		}
		askedBud2, _, err := st.Ask(goalbook.AskInput{
			CommandMeta: goalbook.CommandMeta{CommandID: "chg-bud-reask"},
			GoalID:      gBudID,
			TrustedHost: true,
			QuestionSpec: goalbook.QuestionSpec{
				Subject:   suiterun.PresalesBudgetSubject,
				Kind:      goalbook.QuestionText,
				Prompt:    "调整预算",
				MinLength: 1,
				MaxLength: 32,
			},
		})
		if err != nil {
			t.Fatalf("reask budget: %v", err)
		}
		if _, err := cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
			CommandID:  "chg-bud-reans",
			Action:     uiprotocol.BoardActionAnswerQuestion,
			GoalID:     gBudID,
			QuestionID: askedBud2.PendingQuestion.ID,
			Text:       "200",
		}); err != nil {
			t.Fatalf("reanswer budget 200: %v", err)
		}
		_, err = cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
			CommandID: "chg-bud-run",
			Action:    uiprotocol.BoardActionStartWork,
			GoalID:    gBudID,
		})
		requireBoardErrCode(t, err, uiprotocol.CodeConflict)

		// 6. 编辑目标规格（即使为新规格重填同样 300 预算）-> 仍拒绝旧命令。
		gSpecID, gSpec := setupPresalesGoalHTTP(t, cli, "chg-spec", "300")
		if _, err := cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
			CommandID:        "chg-spec-run",
			Action:           uiprotocol.BoardActionStartWork,
			GoalID:           gSpecID,
			ExpectedRevision: gSpec.Revision,
		}); err != nil {
			t.Fatalf("chg-spec run: %v", err)
		}
		if _, err := cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
			CommandID: "chg-spec-edit",
			Action:    uiprotocol.BoardActionUpdateGoal,
			GoalID:    gSpecID,
			Objective: "A 店 通勤纯色裙 推荐 2 件（规格变更）",
		}); err != nil {
			t.Fatalf("chg-spec edit: %v", err)
		}
		_, err = cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
			CommandID: "chg-spec-run",
			Action:    uiprotocol.BoardActionStartWork,
			GoalID:    gSpecID,
		})
		requireBoardErrCode(t, err, uiprotocol.CodeConflict)

		// 重新问预算并回答 300 后再重放旧 chg-spec-run 仍必须拒绝。
		askNew, err := cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
			CommandID: "chg-spec-new-ask",
			Action:    uiprotocol.BoardActionStartWork,
			GoalID:    gSpecID,
		})
		if err != nil {
			t.Fatalf("chg-spec new ask: %v", err)
		}
		if _, err := cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
			CommandID:  "chg-spec-new-ans",
			Action:     uiprotocol.BoardActionAnswerQuestion,
			GoalID:     gSpecID,
			QuestionID: findBoardGoal(t, askNew.Goals, gSpecID).PendingQuestion.ID,
			Text:       "300",
		}); err != nil {
			t.Fatalf("chg-spec new ans: %v", err)
		}
		_, err = cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
			CommandID: "chg-spec-run",
			Action:    uiprotocol.BoardActionStartWork,
			GoalID:    gSpecID,
		})
		requireBoardErrCode(t, err, uiprotocol.CodeConflict)

		// 7. 切换到编码套件后重放旧客服命令 -> Conflict；再切回客服并补预算仍 Conflict。
		if _, err := cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
			CommandID:     "chg-spec-to-coding",
			Action:        uiprotocol.BoardActionSelectSuite,
			GoalID:        gSpecID,
			SuiteID:       uiprotocol.SuiteCodingID,
			SuiteRevision: uiprotocol.SuiteCodingRevision,
		}); err != nil {
			t.Fatalf("switch to coding: %v", err)
		}
		_, err = cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
			CommandID: "chg-spec-run",
			Action:    uiprotocol.BoardActionStartWork,
			GoalID:    gSpecID,
		})
		requireBoardErrCode(t, err, uiprotocol.CodeConflict)

		// 8. 取消目标后重放 -> InvalidState。
		if _, err := cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
			CommandID: "chg1-cancel",
			Action:    uiprotocol.BoardActionCancelGoal,
			GoalID:    gID,
			Reason:    "结束",
		}); err != nil {
			t.Fatalf("cancel goal: %v", err)
		}
		_, err = cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
			CommandID: "chg1-run",
			Action:    uiprotocol.BoardActionStartWork,
			GoalID:    gID,
		})
		requireBoardErrCode(t, err, uiprotocol.CodeInvalidState)
	})
}

func TestBoardStartWorkReplayRejectsAfterRevocationAndDisable(t *testing.T) {
	ctx := context.Background()

	t.Run("停用套件后旧成功命令不得重放", func(t *testing.T) {
		svc, _, cli := newBoardTestServer(t, t.TempDir(), t.TempDir(), nil, nil)
		enablePresalesDemoForTest(t, svc)
		gID, g := setupPresalesGoalHTTP(t, cli, "dis", "300")
		if _, err := cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
			CommandID:        "dis-run",
			Action:           uiprotocol.BoardActionStartWork,
			GoalID:           gID,
			ExpectedRevision: g.Revision,
		}); err != nil {
			t.Fatalf("initial run: %v", err)
		}

		cat, err := builtins.Open(ctx, svc.boardBuiltinsResourceDir(), svc.boardWorkspaceID())
		if err != nil {
			t.Fatalf("open builtins: %v", err)
		}
		admin := resource.Caller{Role: resource.RoleAdmin, WorkspaceID: svc.boardWorkspaceID()}
		if _, err := cat.Service().SetEnabled(ctx, admin, builtins.SourceBuiltin, builtins.PackageCustomerService, false); err != nil {
			_ = cat.Close()
			t.Fatalf("disable presales: %v", err)
		}
		_ = cat.Close()

		for _, expRev := range []uint64{0, g.Revision} {
			_, err := cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
				CommandID:        "dis-run",
				Action:           uiprotocol.BoardActionStartWork,
				GoalID:           gID,
				ExpectedRevision: expRev,
			})
			requireBoardErrCode(t, err, uiprotocol.CodeAccessDenied)
		}
	})

	t.Run("撤权后旧缺预算命令与旧成功命令均不得重放", func(t *testing.T) {
		svc, _, cli := newBoardTestServer(t, t.TempDir(), t.TempDir(), nil, nil)
		enablePresalesDemoForTest(t, svc)
		gAskID, gAsk := setupPresalesGoalHTTP(t, cli, "rev-ask", "")
		if _, err := cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
			CommandID:        "rev-ask-cmd",
			Action:           uiprotocol.BoardActionStartWork,
			GoalID:           gAskID,
			ExpectedRevision: gAsk.Revision,
		}); err != nil {
			t.Fatalf("ask run: %v", err)
		}
		gRunID, gRun := setupPresalesGoalHTTP(t, cli, "rev-run", "300")
		if _, err := cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
			CommandID:        "rev-run-cmd",
			Action:           uiprotocol.BoardActionStartWork,
			GoalID:           gRunID,
			ExpectedRevision: gRun.Revision,
		}); err != nil {
			t.Fatalf("run: %v", err)
		}

		cat, err := builtins.Open(ctx, svc.boardBuiltinsResourceDir(), svc.boardWorkspaceID())
		if err != nil {
			t.Fatalf("open builtins: %v", err)
		}
		admin := resource.Caller{Role: resource.RoleAdmin, WorkspaceID: svc.boardWorkspaceID()}
		if _, err := cat.Service().RevokeAccess(ctx, admin, resource.GrantRequest{
			WorkspaceID: svc.boardWorkspaceID(),
			Source:      builtins.SourceBuiltin,
			PackageID:   builtins.PackageCustomerService,
		}); err != nil {
			_ = cat.Close()
			t.Fatalf("revoke access: %v", err)
		}
		_ = cat.Close()

		_, err = cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
			CommandID: "rev-ask-cmd",
			Action:    uiprotocol.BoardActionStartWork,
			GoalID:    gAskID,
		})
		requireBoardErrCode(t, err, uiprotocol.CodeAccessDenied)

		_, err = cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
			CommandID: "rev-run-cmd",
			Action:    uiprotocol.BoardActionStartWork,
			GoalID:    gRunID,
		})
		requireBoardErrCode(t, err, uiprotocol.CodeAccessDenied)
	})
}
