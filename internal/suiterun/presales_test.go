package suiterun

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"teda/internal/goalbook"
	"teda/internal/presales"
	"teda/internal/uiprotocol"
)

type presalesCasesFixture struct {
	Synthetic       bool `json:"synthetic"`
	CustomerService struct {
		Request struct {
			Store      string `json:"store"`
			Team       string `json:"team"`
			Currency   string `json:"currency"`
			BudgetFen  *int64 `json:"budget_fen"`
			Limit      int    `json:"limit"`
			Occasion   string `json:"occasion"`
			Preference string `json:"preference"`
		} `json:"request"`
		Source struct {
			Snapshot string `json:"snapshot"`
			AsOf     string `json:"as_of"`
		} `json:"source"`
		Guides map[string]struct {
			Brand string `json:"brand"`
			Text  string `json:"text"`
		} `json:"guides"`
		Teams map[string]string `json:"teams"`
		Rows  []struct {
			Receipt  string   `json:"receipt"`
			Store    string   `json:"store"`
			SKU      string   `json:"sku"`
			Name     string   `json:"name"`
			Brand    string   `json:"brand"`
			Guide    string   `json:"guide"`
			Tags     []string `json:"tags"`
			OnSale   bool     `json:"on_sale"`
			Currency string   `json:"currency"`
			PriceFen *int64   `json:"price_fen"`
			Stock    *int     `json:"stock"`
		} `json:"rows"`
		Checks []struct {
			ID        string                     `json:"id"`
			BudgetFen json.RawMessage            `json:"budget_fen"`
			Operation string                     `json:"operation"`
			PatchA1   map[string]json.RawMessage `json:"patch_A1"`
			Expected  presales.Status            `json:"expected"`
			Receipts  []string                   `json:"receipts"`
		} `json:"checks"`
	} `json:"customer_service"`
}

func presalesInt64(value int64) *int64 { return &value }

func clonePresalesInt64(value *int64) *int64 {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

func newPresalesTestGoal(t *testing.T, budget *int64) (*goalbook.Store, goalbook.Goal) {
	t.Helper()
	store, err := goalbook.Open(t.TempDir())
	if err != nil {
		t.Fatalf("打开测试 Goalbook: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	_, _, err = store.CreateTopic(goalbook.CreateTopicInput{
		CommandID: "topic",
		ID:        "topic",
		Title:     "合成客服回归",
	})
	if err != nil {
		t.Fatalf("创建测试议题: %v", err)
	}
	goal, _, err := store.CreateGoal(goalbook.CreateGoalInput{
		CommandID: "goal",
		TopicID:   "topic",
		Title:     "通勤纯色裙推荐",
		Objective: "A 店 通勤纯色裙 推荐 2 件",
		Suite: &goalbook.SuiteBinding{
			SuiteID: uiprotocol.SuiteCustomerServiceID, SuiteRevision: uiprotocol.SuiteCustomerServiceRev,
		},
	})
	if err != nil {
		t.Fatalf("创建测试目标: %v", err)
	}
	if budget == nil {
		return store, goal
	}
	asked, _, err := store.Ask(goalbook.AskInput{
		CommandMeta: goalbook.CommandMeta{CommandID: "budget-question"},
		GoalID:      goal.ID,
		TrustedHost: true,
		QuestionSpec: goalbook.QuestionSpec{
			Subject: PresalesBudgetSubject, Kind: goalbook.QuestionText, Prompt: "请输入合成测试预算", MinLength: 1, MaxLength: 32,
		},
	})
	if err != nil {
		t.Fatalf("登记合成预算问题: %v", err)
	}
	goal, _, err = store.Answer(context.Background(), goalbook.AnswerInput{
		CommandMeta:      goalbook.CommandMeta{CommandID: "budget-answer"},
		GoalID:           goal.ID,
		QuestionID:       asked.PendingQuestion.ID,
		QuestionRevision: asked.PendingQuestion.QuestionRevision,
		Text:             FormatYuanFen(*budget),
	})
	if err != nil {
		t.Fatalf("回答合成预算: %v", err)
	}
	return store, goal
}

func presalesProvider(deps presales.Deps) PresalesDepsProvider {
	return func(context.Context) (presales.Deps, func() error, error) {
		return deps, func() error { return nil }, nil
	}
}

func TestPresalesFactChangesWithdrawPersistedDraftAndRecheck(t *testing.T) {
	t.Run("price_drop_redrafts_and_supersedes_old_delivery", func(t *testing.T) {
		deps, catalog := presales.Demo()
		store, goal := newPresalesTestGoal(t, presalesInt64(30000))
		first, err := RunPresales(context.Background(), store, goal, "first", presalesProvider(deps))
		if err != nil || first.Status != presales.StatusDraft {
			t.Fatalf("生成初始草稿: outcome=%+v err=%v", first, err)
		}
		goal, err = store.GetGoal(goal.ID)
		if err != nil {
			t.Fatalf("读取初始目标: %v", err)
		}
		goal, _, err = store.Answer(context.Background(), goalbook.AnswerInput{
			CommandMeta: goalbook.CommandMeta{CommandID: "skip-score"}, GoalID: goal.ID,
			QuestionID: goal.PendingQuestion.ID, QuestionRevision: goal.PendingQuestion.QuestionRevision, Skipped: true,
		})
		if err != nil {
			t.Fatalf("跳过初始评分: %v", err)
		}
		catalog.BeforeQuery = func(query int) {
			if query == 4 {
				catalog.Products[0].PriceFen = presalesInt64(28000)
			}
		}
		second, err := RunPresales(context.Background(), store, goal, "second", presalesProvider(deps))
		if err != nil || second.Status != presales.StatusDraft {
			t.Fatalf("变价复核重拟失败: outcome=%+v err=%v", second, err)
		}
		stored, err := store.GetGoal(goal.ID)
		if err != nil {
			t.Fatalf("读取变价后目标: %v", err)
		}
		if len(stored.Deliveries) != 2 || stored.Deliveries[0].Status != goalbook.DeliverySuperseded || stored.Deliveries[1].Status != goalbook.DeliveryReady {
			t.Fatalf("旧稿应标记被替代且新稿待复核: %+v", stored.Deliveries)
		}
		if !strings.Contains(stored.Deliveries[1].Draft, "280 元") || strings.Contains(stored.Deliveries[1].Draft, "300 元") {
			t.Fatalf("新稿必须使用复核后的价格: %q", stored.Deliveries[1].Draft)
		}
		if catalog.Queries() != 5 {
			t.Fatalf("第二次执行应重新选款并复核三次取证，实际总查询=%d", catalog.Queries())
		}
		if usage := ComputeUsage([]goalbook.Goal{stored}, nil); usage.SuccessfulCalls != 2 {
			t.Fatalf("两次成功业务请求应计两次，实际 %+v", usage)
		}
	})

	t.Run("over_budget_withdraws_old_draft_and_recovery_rechecks", func(t *testing.T) {
		deps, catalog := presales.Demo()
		store, goal := newPresalesTestGoal(t, presalesInt64(30000))
		if _, err := RunPresales(context.Background(), store, goal, "first", presalesProvider(deps)); err != nil {
			t.Fatalf("生成初始草稿: %v", err)
		}
		goal, err := store.GetGoal(goal.ID)
		if err != nil {
			t.Fatalf("读取初始草稿目标: %v", err)
		}
		goal, _, err = store.Answer(context.Background(), goalbook.AnswerInput{
			CommandMeta: goalbook.CommandMeta{CommandID: "skip-score"}, GoalID: goal.ID,
			QuestionID: goal.PendingQuestion.ID, QuestionRevision: goal.PendingQuestion.QuestionRevision, Skipped: true,
		})
		if err != nil {
			t.Fatalf("跳过初始评分: %v", err)
		}
		catalog.BeforeQuery = func(query int) {
			if query == 3 {
				catalog.Products[0].PriceFen = presalesInt64(30001)
			}
		}
		changed, err := RunPresales(context.Background(), store, goal, "price-changed", presalesProvider(deps))
		if err != nil || changed.Status != presales.StatusNoMatch {
			t.Fatalf("涨价超预算应返回无匹配: outcome=%+v err=%v", changed, err)
		}
		stored, err := store.GetGoal(goal.ID)
		if err != nil {
			t.Fatalf("读取涨价后目标: %v", err)
		}
		if len(stored.Deliveries) != 1 || stored.Deliveries[0].Status != goalbook.DeliveryWithdrawn {
			t.Fatalf("变价无匹配时旧稿必须撤回，不得继续 ready: %+v", stored.Deliveries)
		}
		if usage := ComputeUsage([]goalbook.Goal{stored}, nil); usage.SuccessfulCalls != 1 {
			t.Fatalf("变价失败不得新增成功用量: %+v", usage)
		}

		catalog.Products[0].PriceFen = presalesInt64(30000)
		catalog.BeforeQuery = nil
		recovered, err := RunPresales(context.Background(), store, stored, "recovered", presalesProvider(deps))
		if err != nil || recovered.Status != presales.StatusDraft {
			t.Fatalf("价格恢复后应重新取证交付: outcome=%+v err=%v", recovered, err)
		}
		stored, err = store.GetGoal(goal.ID)
		if err != nil {
			t.Fatalf("读取恢复后目标: %v", err)
		}
		if len(stored.Deliveries) != 2 || stored.Deliveries[0].Status != goalbook.DeliveryWithdrawn || stored.Deliveries[1].Status != goalbook.DeliveryReady {
			t.Fatalf("恢复后应保留撤回历史并仅交付新稿: %+v", stored.Deliveries)
		}
		if usage := ComputeUsage([]goalbook.Goal{stored}, nil); usage.SuccessfulCalls != 2 {
			t.Fatalf("仅初始与恢复成功应计量，实际 %+v", usage)
		}
	})
}

func TestPresalesRejectsCrossStoreSourceAndRecordsFailedRun(t *testing.T) {
	deps, _ := presales.Demo()
	originalSource := deps.Source
	deps.Source = presales.DataSourceFunc(func(ctx context.Context, query presales.Query) (presales.Snapshot, error) {
		snapshot, err := originalSource.Query(ctx, query)
		snapshot.Store = "B"
		return snapshot, err
	})
	store, goal := newPresalesTestGoal(t, presalesInt64(30000))
	outcome, err := RunPresales(context.Background(), store, goal, "cross-store", presalesProvider(deps))
	if err == nil || outcome.Denied || outcome.Status == presales.StatusDraft {
		t.Fatalf("跨店数据源必须阻断执行，实际 outcome=%+v err=%v", outcome, err)
	}
	stored, goalErr := store.GetGoal(goal.ID)
	if goalErr != nil {
		t.Fatalf("读取跨店拒绝后目标: %v", goalErr)
	}
	if len(stored.Deliveries) != 0 || len(stored.Runs) != 1 || stored.Runs[0].Status != "failed" {
		t.Fatalf("跨店响应不得交付且运行应失败: deliveries=%+v runs=%+v", stored.Deliveries, stored.Runs)
	}
	if usage := ComputeUsage([]goalbook.Goal{stored}, nil); usage.SuccessfulCalls != 0 {
		t.Fatalf("跨店拒绝不得计成功用量: %+v", usage)
	}
}

func TestPresalesScoreRecordsCustomerServiceFeedback(t *testing.T) {
	for _, skip := range []bool{false, true} {
		name := "five_points"
		if skip {
			name = "skip"
		}
		t.Run(name, func(t *testing.T) {
			deps, _ := presales.Demo()
			store, goal := newPresalesTestGoal(t, presalesInt64(30000))
			if _, err := RunPresales(context.Background(), store, goal, "run", presalesProvider(deps)); err != nil {
				t.Fatalf("生成待评分草稿: %v", err)
			}
			goal, err := store.GetGoal(goal.ID)
			if err != nil || goal.PendingQuestion == nil {
				t.Fatalf("读取评分题: goal=%+v err=%v", goal, err)
			}
			var score *float64
			if !skip {
				value := 5.0
				score = &value
			}
			scored, _, err := store.Answer(context.Background(), goalbook.AnswerInput{
				CommandMeta: goalbook.CommandMeta{CommandID: "score"}, GoalID: goal.ID,
				QuestionID: goal.PendingQuestion.ID, QuestionRevision: goal.PendingQuestion.QuestionRevision,
				Skipped: skip, ScoreValue: score, ScoreComment: "合成反馈",
			})
			if err != nil {
				t.Fatalf("记录客服评分反馈: %v", err)
			}
			if len(scored.Scores) != 1 || scored.Scores[0].RaterKind != goalbook.RaterCustomerService || scored.Scores[0].DeliveryID != scored.Deliveries[0].ID || scored.Scores[0].DeliveryVersion != scored.Deliveries[0].Version {
				t.Fatalf("评分必须绑定交付版本和客服身份: %+v", scored.Scores)
			}
			if scored.Scores[0].Skipped != skip || (score == nil) != (scored.Scores[0].Value == nil) {
				t.Fatalf("评分与跳过状态错误: %+v", scored.Scores[0])
			}
		})
	}
}
