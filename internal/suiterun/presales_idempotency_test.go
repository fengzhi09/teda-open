package suiterun

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"teda/internal/goalbook"
	"teda/internal/presales"
	"teda/internal/uiprotocol"
)

func TestPresalesCommandReplayVsBusinessRetryWithSameInvocationID(t *testing.T) {
	store, goal := newPresalesTestGoal(t, presalesInt64(30000))
	deps, catalog := presales.Demo()
	origSource := deps.Source
	failSource := true
	deps.Source = presales.DataSourceFunc(func(ctx context.Context, q presales.Query) (presales.Snapshot, error) {
		snap, err := origSource.Query(ctx, q)
		if failSource {
			snap.Store = "B"
		}
		return snap, err
	})

	// 1. 首次因跨店失败：记录 failed 运行、0 交付、0 成功用量。
	first, firstErr := RunPresales(context.Background(), store, goal, "cmd-biz-1", presalesProvider(deps))
	if firstErr == nil || first.InvocationID != "presales:cmd-biz-1" {
		t.Fatalf("首次跨店应失败并返回原 InvocationID: outcome=%+v err=%v", first, firstErr)
	}
	queriesAfterFirst := catalog.Queries()

	// 2. 修复数据源后，复用同一 command_id（命令重放）：必须复用既有 failed 终态，不查货、不建交付、不改终态。
	failSource = false
	replayed, replayErr := RunPresales(context.Background(), store, goal, "cmd-biz-1", presalesProvider(deps))
	if replayErr == nil || !replayed.Replayed || replayed.RunID != first.RunID {
		t.Fatalf("同 command_id 必须复用原失败终态: outcome=%+v err=%v", replayed, replayErr)
	}
	if catalog.Queries() != queriesAfterFirst {
		t.Fatalf("失败命令重放不得重新查货: %d -> %d", queriesAfterFirst, catalog.Queries())
	}
	stored, _ := store.GetGoal(goal.ID)
	if len(stored.Runs) != 1 || stored.Runs[0].Status != "failed" || len(stored.Deliveries) != 0 {
		t.Fatalf("失败命令重放不得产生成功交付或改写终态: runs=%+v deliveries=%+v", stored.Runs, stored.Deliveries)
	}
	if usage := ComputeUsage([]goalbook.Goal{stored}, nil); usage.SuccessfulCalls != 0 {
		t.Fatalf("失败重放用量必须为 0: %+v", usage)
	}

	// 3. 独立新尝试：使用新 command_id 显式绑定原 InvocationID -> 成功交付，原失败 run 保留，新 run 成功，用量计 1。
	fresh, _ := store.GetGoal(goal.ID)
	retry1, err := RunPresalesWithOptions(
		context.Background(), store, fresh, "cmd-biz-1-attempt-2",
		PresalesOptions{InvocationID: first.InvocationID}, presalesProvider(deps),
	)
	if err != nil || retry1.Status != presales.StatusDraft || retry1.Replayed || retry1.InvocationID != first.InvocationID {
		t.Fatalf("同业务新尝试应成功交付: outcome=%+v err=%v", retry1, err)
	}
	stored, _ = store.GetGoal(goal.ID)
	if len(stored.Runs) != 2 || stored.Runs[0].Status != "failed" || stored.Runs[1].Status != "succeeded" {
		t.Fatalf("原失败运行应保持不可变且新尝试为 succeeded: %+v", stored.Runs)
	}
	if len(stored.Deliveries) != 1 || stored.Deliveries[0].Status != goalbook.DeliveryReady || stored.Deliveries[0].RunID != retry1.RunID {
		t.Fatalf("交付物应绑定新成功运行: %+v", stored.Deliveries)
	}
	if usage := ComputeUsage([]goalbook.Goal{stored}, nil); usage.SuccessfulCalls != 1 {
		t.Fatalf("同业务首次成功后用量应为 1: %+v", usage)
	}

	// 4. 同业务再次用第三个新 command_id 绑定原 InvocationID：复用既有成功终态，不再查货/建交付，成功只计 1。
	queriesAfterRetry1 := catalog.Queries()
	fresh2, _ := store.GetGoal(goal.ID)
	retry2, err := RunPresalesWithOptions(
		context.Background(), store, fresh2, "cmd-biz-1-attempt-3",
		PresalesOptions{InvocationID: first.InvocationID}, presalesProvider(deps),
	)
	if err != nil || !retry2.Replayed || retry2.Status != presales.StatusDraft || retry2.ResultID != retry1.ResultID {
		t.Fatalf("已成功业务的重复尝试应复用原成功终态: outcome=%+v err=%v", retry2, err)
	}
	if catalog.Queries() != queriesAfterRetry1 {
		t.Fatalf("已成功业务的重复尝试不得再查货: %d -> %d", queriesAfterRetry1, catalog.Queries())
	}
	stored, _ = store.GetGoal(goal.ID)
	if len(stored.Runs) != 2 || len(stored.Deliveries) != 1 {
		t.Fatalf("已成功业务重复尝试不得新增运行或交付: runs=%d deliveries=%d", len(stored.Runs), len(stored.Deliveries))
	}
	if usage := ComputeUsage([]goalbook.Goal{stored}, nil); usage.SuccessfulCalls != 1 {
		t.Fatalf("同业务重复尝试成功必须只计 1: %+v", usage)
	}
}

func TestPresalesConflictContentOrSpecChangeRejectsReplay(t *testing.T) {
	deps, catalog := presales.Demo()
	store, goal := newPresalesTestGoal(t, presalesInt64(30000))

	first, err := RunPresales(context.Background(), store, goal, "cmd-auth-1", presalesProvider(deps))
	if err != nil || first.Status != presales.StatusDraft {
		t.Fatalf("首次执行应成功: outcome=%+v err=%v", first, err)
	}
	queriesAfterFirst := catalog.Queries()

	// 1. 同一 Revision 但篡改目标 Objective 内容复用旧 command_id -> 幂等冲突拒绝。
	tampered := goal
	tampered.Objective = "A 店 改过内容的推荐请求"
	if _, err := RunPresales(context.Background(), store, tampered, "cmd-auth-1", presalesProvider(deps)); !errors.Is(err, goalbook.ErrIdempotencyMismatch) {
		t.Fatalf("篡改内容复用旧 command_id 必须报 ErrIdempotencyMismatch，实际 %v", err)
	}

	// 2. 刷新修订后的快照复用旧 command_id -> 幂等冲突拒绝。
	refreshed, _ := store.GetGoal(goal.ID)
	if _, err := RunPresales(context.Background(), store, refreshed, "cmd-auth-1", presalesProvider(deps)); !errors.Is(err, goalbook.ErrIdempotencyMismatch) {
		t.Fatalf("修订变化复用旧 command_id 必须报 ErrIdempotencyMismatch，实际 %v", err)
	}

	// 3. 目标规格修订变更（UpdateGoal 使 SpecRevision++）后：
	//    (a) 拿旧快照 + 旧 command_id 必须拒绝沿旧授权重放；
	//    (b) 用新 command_id + 旧 InvocationID 也必须拒绝沿旧授权重试。
	newTitle := "规格已变更的目标"
	updated, _, err := store.UpdateGoal(goalbook.UpdateGoalInput{
		CommandMeta: goalbook.CommandMeta{CommandID: "edit-spec", ExpectedRevision: refreshed.Revision},
		GoalID:      goal.ID,
		Title:       &newTitle,
	})
	if err != nil {
		t.Fatalf("UpdateGoal: %v", err)
	}
	if _, err := RunPresales(context.Background(), store, goal, "cmd-auth-1", presalesProvider(deps)); !errors.Is(err, goalbook.ErrConflict) {
		t.Fatalf("规格变更后拿旧快照和旧 command_id 重放必须报 ErrConflict，实际 %v", err)
	}

	// 为变更后的新规格补充新预算，尝试用旧 InvocationID 执行也必须被拒。
	asked, _, err := store.Ask(goalbook.AskInput{
		CommandMeta: goalbook.CommandMeta{CommandID: "q-b2", ExpectedRevision: updated.Revision},
		GoalID:      goal.ID, TrustedHost: true,
		QuestionSpec: goalbook.QuestionSpec{Subject: PresalesBudgetSubject, Kind: goalbook.QuestionText, Prompt: "新预算", MinLength: 1, MaxLength: 32},
	})
	if err != nil {
		t.Fatalf("ask new budget: %v", err)
	}
	updatedWithBudget, _, err := store.Answer(context.Background(), goalbook.AnswerInput{
		CommandMeta: goalbook.CommandMeta{CommandID: "a-b2", ExpectedRevision: asked.Revision},
		GoalID:      goal.ID, QuestionID: asked.PendingQuestion.ID, QuestionRevision: asked.PendingQuestion.QuestionRevision, Text: "300",
	})
	if err != nil {
		t.Fatalf("answer new budget: %v", err)
	}
	if _, err := RunPresalesWithOptions(
		context.Background(), store, updatedWithBudget, "cmd-new-but-old-inv",
		PresalesOptions{InvocationID: first.InvocationID}, presalesProvider(deps),
	); !errors.Is(err, goalbook.ErrConflict) {
		t.Fatalf("规格变更后绑定旧 InvocationID 必须报 ErrConflict，实际 %v", err)
	}

	// 4. 跨目标复用旧 InvocationID 必须拒绝。
	goal2, _, err := store.CreateGoal(goalbook.CreateGoalInput{
		CommandID: "goal-other", TopicID: "topic", Title: "另一个目标", Objective: "A 店 通勤纯色裙 推荐 2 件",
		Suite: &goalbook.SuiteBinding{SuiteID: uiprotocol.SuiteCustomerServiceID, SuiteRevision: uiprotocol.SuiteCustomerServiceRev},
	})
	if err != nil {
		t.Fatalf("create goal2: %v", err)
	}
	ask2, _, err := store.Ask(goalbook.AskInput{
		CommandMeta: goalbook.CommandMeta{CommandID: "q-g2"},
		GoalID:      goal2.ID, TrustedHost: true,
		QuestionSpec: goalbook.QuestionSpec{Subject: PresalesBudgetSubject, Kind: goalbook.QuestionText, Prompt: "预算", MinLength: 1, MaxLength: 32},
	})
	if err != nil {
		t.Fatalf("ask goal2 budget: %v", err)
	}
	goal2, _, err = store.Answer(context.Background(), goalbook.AnswerInput{
		CommandMeta: goalbook.CommandMeta{CommandID: "a-g2"},
		GoalID:      goal2.ID, QuestionID: ask2.PendingQuestion.ID, QuestionRevision: ask2.PendingQuestion.QuestionRevision, Text: "300",
	})
	if err != nil {
		t.Fatalf("answer goal2 budget: %v", err)
	}
	if _, err := RunPresalesWithOptions(
		context.Background(), store, goal2, "cmd-g2-reuse-inv",
		PresalesOptions{InvocationID: first.InvocationID}, presalesProvider(deps),
	); !errors.Is(err, goalbook.ErrIdempotencyMismatch) {
		t.Fatalf("跨目标复用旧 InvocationID 必须报 ErrIdempotencyMismatch，实际 %v", err)
	}

	if catalog.Queries() != queriesAfterFirst {
		t.Fatalf("所有冲突拒绝路径均不得新增查货: %d -> %d", queriesAfterFirst, catalog.Queries())
	}
	stored1, _ := store.GetGoal(goal.ID)
	stored2, _ := store.GetGoal(goal2.ID)
	if len(stored1.Runs) != 1 || stored1.Runs[0].Status != "succeeded" || len(stored2.Runs) != 0 {
		t.Fatalf("冲突拒绝不得破坏原终态或污染另一目标: g1=%+v g2=%+v", stored1.Runs, stored2.Runs)
	}
	if usage := ComputeUsage([]goalbook.Goal{stored1, stored2}, nil); usage.SuccessfulCalls != 1 {
		t.Fatalf("冲突拒绝后成功用量应保持 1: %+v", usage)
	}
}

func TestPresalesPriceWithdrawReplayAndMissingBudgetReplay(t *testing.T) {
	t.Run("missing_budget_replay_and_spec_change_rejection", func(t *testing.T) {
		deps, catalog := presales.Demo()
		store, goal := newPresalesTestGoal(t, nil)

		out1, err := RunPresales(context.Background(), store, goal, "cmd-ask-1", presalesProvider(deps))
		if err != nil || out1.Status != presales.StatusAskUser || out1.Replayed {
			t.Fatalf("首次缺预算应返回 ask_user: outcome=%+v err=%v", out1, err)
		}
		out2, err := RunPresales(context.Background(), store, goal, "cmd-ask-1", presalesProvider(deps))
		if err != nil || out2.Status != presales.StatusAskUser || !out2.Replayed || out2.ResultID != out1.ResultID {
			t.Fatalf("缺预算同 command_id 重放应幂等返回: out1=%+v out2=%+v err=%v", out1, out2, err)
		}
		if catalog.Queries() != 0 {
			t.Fatalf("缺预算及其重放不得查货: %d", catalog.Queries())
		}

		// 编辑目标规格后拿旧快照重放缺预算命令应拒绝。
		cur, _ := store.GetGoal(goal.ID)
		newTitle := "改标题"
		if _, _, err := store.UpdateGoal(goalbook.UpdateGoalInput{
			CommandMeta: goalbook.CommandMeta{CommandID: "edit-ask", ExpectedRevision: cur.Revision},
			GoalID:      goal.ID, Title: &newTitle,
		}); err != nil {
			t.Fatalf("UpdateGoal: %v", err)
		}
		if _, err := RunPresales(context.Background(), store, goal, "cmd-ask-1", presalesProvider(deps)); !errors.Is(err, goalbook.ErrConflict) {
			t.Fatalf("规格变更后缺预算旧命令重放应报 ErrConflict，实际 %v", err)
		}
	})

	t.Run("price_change_withdraw_replay_preserves_withdrawn_and_usage", func(t *testing.T) {
		deps, catalog := presales.Demo()
		store, goal := newPresalesTestGoal(t, presalesInt64(30000))
		if _, err := RunPresales(context.Background(), store, goal, "cmd-p1", presalesProvider(deps)); err != nil {
			t.Fatalf("初始草稿失败: %v", err)
		}
		cur, _ := store.GetGoal(goal.ID)
		cur, _, err := store.Answer(context.Background(), goalbook.AnswerInput{
			CommandMeta: goalbook.CommandMeta{CommandID: "skip-p1"},
			GoalID:      cur.ID, QuestionID: cur.PendingQuestion.ID, QuestionRevision: cur.PendingQuestion.QuestionRevision, Skipped: true,
		})
		if err != nil {
			t.Fatalf("跳过评分: %v", err)
		}

		// 涨价超预算 -> 旧稿撤回、运行失败、用量保持 1。
		catalog.Products[0].PriceFen = presalesInt64(30001)
		out2, err := RunPresales(context.Background(), store, cur, "cmd-p2", presalesProvider(deps))
		if err != nil || out2.Status != presales.StatusNoMatch {
			t.Fatalf("涨价超预算应返回 no_match: outcome=%+v err=%v", out2, err)
		}
		qAfterP2 := catalog.Queries()

		// 恢复价格后用同 cmd-p2 重放：必须复用既有 no_match 终态，不查货、不建交付、旧稿保持 withdrawn。
		catalog.Products[0].PriceFen = presalesInt64(30000)
		replay2, err := RunPresales(context.Background(), store, cur, "cmd-p2", presalesProvider(deps))
		if err != nil || !replay2.Replayed || replay2.Status != presales.StatusNoMatch {
			t.Fatalf("no_match 同命令重放应复用既有终态: outcome=%+v err=%v", replay2, err)
		}
		if catalog.Queries() != qAfterP2 {
			t.Fatalf("no_match 重放不得再查货: %d -> %d", qAfterP2, catalog.Queries())
		}
		stored, _ := store.GetGoal(goal.ID)
		if len(stored.Deliveries) != 1 || stored.Deliveries[0].Status != goalbook.DeliveryWithdrawn {
			t.Fatalf("旧稿应保持 withdrawn 且无新交付: %+v", stored.Deliveries)
		}
		if usage := ComputeUsage([]goalbook.Goal{stored}, nil); usage.SuccessfulCalls != 1 {
			t.Fatalf("用量应保持 1: %+v", usage)
		}

		// 同业务新尝试（新 cmdID + 绑定 out2.InvocationID）在价格恢复后应成功交付，且总成功计量为 2。
		latest, _ := store.GetGoal(goal.ID)
		recOut, err := RunPresalesWithOptions(
			context.Background(), store, latest, fmt.Sprintf("%s-retry", "cmd-p2"),
			PresalesOptions{InvocationID: out2.InvocationID}, presalesProvider(deps),
		)
		if err != nil || recOut.Status != presales.StatusDraft {
			t.Fatalf("恢复价格后同业务新尝试应交付草稿: outcome=%+v err=%v", recOut, err)
		}
		stored, _ = store.GetGoal(goal.ID)
		if len(stored.Deliveries) != 2 || stored.Deliveries[0].Status != goalbook.DeliveryWithdrawn || stored.Deliveries[1].Status != goalbook.DeliveryReady {
			t.Fatalf("恢复后应保留撤回历史并交付新稿: %+v", stored.Deliveries)
		}
		if usage := ComputeUsage([]goalbook.Goal{stored}, nil); usage.SuccessfulCalls != 2 {
			t.Fatalf("初始与恢复两次业务成功应计 2: %+v", usage)
		}
	})
}
