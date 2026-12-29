package suiterun

import (
	"context"
	"errors"
	"strings"
	"testing"

	"teda/internal/goalbook"
	"teda/internal/presales"
)

func TestErrRunOutcomeUnknownUserGuidanceAndCompat(t *testing.T) {
	msg := ErrRunOutcomeUnknown.Error()
	for _, want := range []string{"结果未知", "未自动重试", "未计入成功", "目标", "运行记录", "交付记录", "确认前禁止再次发起"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("ErrRunOutcomeUnknown 缺少面向用户的关键指引 %q: %q", want, msg)
		}
	}
	for _, forbidden := range []string{"InvocationID", "invocation_id", "command_id", "绑定原"} {
		if strings.Contains(msg, forbidden) {
			t.Fatalf("ErrRunOutcomeUnknown 不应引导看板用户手工构造请求字段 %q: %q", forbidden, msg)
		}
	}

	// 1. 崩溃遗留 running 运行重放：保持 errors.Is 兼容、不查货、不计成功、文案无手工字段引导。
	store, goal := newPresalesTestGoal(t, presalesInt64(30000))
	budgetFen, hasBudget := ExtractValidBudgetFen(goal)
	cmdID := "cmd-t20-running"
	invID := "presales:" + cmdID
	digest := presalesContextDigest(goal, invID, budgetFen, hasBudget)
	if _, _, err := store.StartRun(buildPresalesStartRun(goal, cmdID, invID, digest)); err != nil {
		t.Fatalf("StartRun: %v", err)
	}

	deps, cat := presales.Demo()
	out, err := RunPresales(context.Background(), store, goal, cmdID, presalesProvider(deps))
	if !errors.Is(err, ErrRunOutcomeUnknown) || !out.Replayed || out.Status != presales.StatusBlocked {
		t.Fatalf("running 重放应返回 ErrRunOutcomeUnknown: outcome=%+v err=%v", out, err)
	}
	if cat.Queries() != 0 {
		t.Fatalf("结果未知重放不得查货，实际 %d 次", cat.Queries())
	}
	for _, forbidden := range []string{"InvocationID", "invocation_id", "command_id"} {
		if strings.Contains(out.Summary, forbidden) || strings.Contains(err.Error(), forbidden) {
			t.Fatalf("结果未知响应不得包含手工字段引导 %q: summary=%q err=%v", forbidden, out.Summary, err)
		}
	}
	stored, err := store.GetGoal(goal.ID)
	if err != nil {
		t.Fatalf("GetGoal: %v", err)
	}
	if usage := ComputeUsage([]goalbook.Goal{stored}, nil); usage.SuccessfulCalls != 0 || len(stored.Deliveries) != 0 {
		t.Fatalf("结果未知不得交付或计成功: deliveries=%d usage=%+v", len(stored.Deliveries), usage)
	}

	// 2. 已收口 unknown 运行重放：同样保持 errors.Is(err, ErrRunOutcomeUnknown) 兼容。
	if _, _, err := store.FinishRun(goalbook.FinishRunInput{
		CommandMeta:   goalbook.CommandMeta{CommandID: cmdID + ":close", ExpectedRevision: stored.Revision},
		GoalID:        goal.ID,
		RunID:         stored.Runs[0].RunID,
		Status:        "unknown",
		Summary:       ErrRunOutcomeUnknown.Error(),
		OutcomeStatus: string(presales.StatusBlocked),
		OutcomeError:  ErrRunOutcomeUnknown.Error(),
	}); err != nil {
		t.Fatalf("FinishRun unknown: %v", err)
	}
	out2, err2 := RunPresales(context.Background(), store, goal, cmdID, presalesProvider(deps))
	if !errors.Is(err2, ErrRunOutcomeUnknown) || !out2.Replayed {
		t.Fatalf("unknown 终态重放应保持 errors.Is 兼容: outcome=%+v err=%v", out2, err2)
	}
	if cat.Queries() != 0 {
		t.Fatalf("unknown 终态重放不得查货，实际 %d 次", cat.Queries())
	}
}

func TestBudgetParsingAndReplayMismatchGuards(t *testing.T) {
	for _, bad := range []string{"1.2.3", "¥", "元", "分", "10000001", "10000000.01", "1000000001分"} {
		if got, err := ParseBudgetFen(bad); !errors.Is(err, ErrInvalidBudget) {
			t.Fatalf("ParseBudgetFen(%q) = (%d, %v), want ErrInvalidBudget", bad, got, err)
		}
	}
	if got, err := ParseBudgetFen("RMB 10000000 人民币"); err != nil || got != maxBudgetFen {
		t.Fatalf("ParseBudgetFen 上限值失败: got=%d err=%v", got, err)
	}

	// 缺预算产生的 ask_question 收据在补齐预算后不得被当作 start_run 重放。
	deps, _ := presales.Demo()
	store, goal := newPresalesTestGoal(t, nil)
	askOut, err := RunPresales(context.Background(), store, goal, "cmd-op-mismatch", presalesProvider(deps))
	if err != nil || askOut.Status != presales.StatusAskUser {
		t.Fatalf("首次缺预算应发起问答: outcome=%+v err=%v", askOut, err)
	}
	cur, _ := store.GetGoal(goal.ID)
	cur, _, err = store.Answer(context.Background(), goalbook.AnswerInput{
		CommandMeta:      goalbook.CommandMeta{CommandID: "ans-op-mismatch", ExpectedRevision: cur.Revision},
		GoalID:           cur.ID,
		QuestionID:       cur.PendingQuestion.ID,
		QuestionRevision: cur.PendingQuestion.QuestionRevision,
		Text:             "300",
	})
	if err != nil {
		t.Fatalf("Answer: %v", err)
	}
	if _, err := RunPresales(context.Background(), store, cur, "cmd-op-mismatch", presalesProvider(deps)); !errors.Is(err, goalbook.ErrIdempotencyMismatch) {
		t.Fatalf("补预算后复用旧 ask_question 命令应报 ErrIdempotencyMismatch，实际 %v", err)
	}
}
