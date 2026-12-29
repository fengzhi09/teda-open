package goalbook

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSuiteDimensionsPersistenceIsolationCompatAndReset(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "ws")
	s := openStore(t, dir)
	top := mustTopic(t, s, "top-dim", "维度持久化测试")
	gA := mustGoal(t, s, "goal-a", top.ID, "目标 A")
	gB := mustGoal(t, s, "goal-b", top.ID, "目标 B")

	// 1. 仅给目标 A 写入已确认维度与服务端理由，自动补入生效目标修订。
	dimsA := &Dimensions{
		Deliverable:  "reviewable_reply",
		Intent:       "pick_style",
		Stage:        "presales",
		DomainObject: "skirt",
	}
	updatedA, recA, err := s.UpdateGoal(UpdateGoalInput{
		CommandMeta: CommandMeta{CommandID: "sel-a-1", ExpectedRevision: gA.Revision},
		GoalID:      gA.ID,
		Suite: &SuiteBinding{
			SuiteID:         "teda/customer-service",
			SuiteRevision:   "2",
			Name:            "女装售前客服套件",
			Dimensions:      dimsA,
			SelectionReason: "人工确认选用 女装售前客服套件（teda/customer-service，修订 2），来源：用户手选确认，已确认维度：stage=presales、domain_object=skirt",
		},
	})
	if err != nil {
		t.Fatalf("select suite A: %v", err)
	}
	if updatedA.Suite == nil || updatedA.Suite.Dimensions == nil || *updatedA.Suite.Dimensions != *dimsA {
		t.Fatalf("目标 A 已确认维度保存异常：%+v", updatedA.Suite)
	}
	if updatedA.Suite.GoalRevision != updatedA.Revision || !strings.Contains(updatedA.Suite.SelectionReason, "目标修订 2") {
		t.Fatalf("目标 A 绑定修订与选用依据异常：rev=%d suite=%+v", updatedA.Revision, updatedA.Suite)
	}

	// 同 command_id 幂等重放不重复推进修订；改维度重用同 command_id 报 ErrIdempotencyMismatch。
	_, recReplay, err := s.UpdateGoal(UpdateGoalInput{
		CommandMeta: CommandMeta{CommandID: "sel-a-1", ExpectedRevision: gA.Revision},
		GoalID:      gA.ID,
		Suite: &SuiteBinding{
			SuiteID:         "teda/customer-service",
			SuiteRevision:   "2",
			Name:            "女装售前客服套件",
			Dimensions:      dimsA,
			SelectionReason: "人工确认选用 女装售前客服套件（teda/customer-service，修订 2），来源：用户手选确认，已确认维度：stage=presales、domain_object=skirt",
		},
	})
	if err != nil || !recReplay.Replayed || recReplay.Revision != recA.Revision {
		t.Fatalf("幂等重放异常：rec=%+v err=%v", recReplay, err)
	}
	if _, _, err := s.UpdateGoal(UpdateGoalInput{
		CommandMeta: CommandMeta{CommandID: "sel-a-1", ExpectedRevision: gA.Revision},
		GoalID:      gA.ID,
		Suite: &SuiteBinding{
			SuiteID:       "teda/customer-service",
			SuiteRevision: "2",
			Dimensions:    &Dimensions{Stage: "aftersales"},
		},
	}); !errors.Is(err, ErrIdempotencyMismatch) {
		t.Fatalf("同 command_id 更改维度应报 ErrIdempotencyMismatch，实际：%v", err)
	}

	// 2. 目标 B 独立不受目标 A 影响。
	gotB, err := s.GetGoal(gB.ID)
	if err != nil {
		t.Fatalf("get goal B: %v", err)
	}
	if gotB.Suite != nil {
		t.Fatalf("目标 B 不应受目标 A 维度绑定影响：%+v", gotB.Suite)
	}

	// 3. 修改预算/目标正文/备注不清空已确认维度。
	newObj := "预算调整为 500 元"
	afterBudget, _, err := s.UpdateGoal(UpdateGoalInput{
		CommandMeta:       CommandMeta{CommandID: "upd-budget-a", ExpectedRevision: updatedA.Revision},
		GoalID:            gA.ID,
		Objective:         &newObj,
		AppendConstraints: []string{"预算 500"},
		AppendNote:        "修改预算",
	})
	if err != nil {
		t.Fatalf("update budget A: %v", err)
	}
	if afterBudget.Suite == nil || afterBudget.Suite.Dimensions == nil || *afterBudget.Suite.Dimensions != *dimsA {
		t.Fatalf("修改预算后不应清空已确认维度：%+v", afterBudget.Suite)
	}
	if !strings.Contains(afterBudget.Suite.SelectionReason, "目标修订 2") {
		t.Fatalf("修改预算后不应篡改原绑定依据与修订：%+v", afterBudget.Suite)
	}

	// 4. 关闭并重启后完整恢复。
	if err := s.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	s2 := openStore(t, dir)
	reloadedA, err := s2.GetGoal(gA.ID)
	if err != nil {
		t.Fatalf("reload goal A: %v", err)
	}
	if reloadedA.Suite == nil || reloadedA.Suite.Dimensions == nil || *reloadedA.Suite.Dimensions != *dimsA {
		t.Fatalf("重启后已确认维度丢失：%+v", reloadedA.Suite)
	}
	if reloadedA.Suite.SelectionReason != afterBudget.Suite.SelectionReason {
		t.Fatalf("重启后选用依据丢失：got=%q want=%q", reloadedA.Suite.SelectionReason, afterBudget.Suite.SelectionReason)
	}

	// 5. 手选不传维度或传空结构体时重置持久化维度为 nil。
	resetA, _, err := s2.UpdateGoal(UpdateGoalInput{
		CommandMeta: CommandMeta{CommandID: "reset-a", ExpectedRevision: reloadedA.Revision},
		GoalID:      gA.ID,
		Suite: &SuiteBinding{
			SuiteID:         "teda/coding",
			SuiteRevision:   "1",
			Name:            "预置编码套件",
			Dimensions:      &Dimensions{},
			SelectionReason: "人工确认选用 预置编码套件（teda/coding，修订 1），来源：用户手选确认，已确认维度：无（手选默认/已重置）",
		},
	})
	if err != nil {
		t.Fatalf("reset suite A: %v", err)
	}
	if resetA.Suite == nil || resetA.Suite.Dimensions != nil {
		t.Fatalf("空维度手选后应重置为 nil：%+v", resetA.Suite)
	}
	if !strings.Contains(resetA.Suite.SelectionReason, "目标修订 4") {
		t.Fatalf("重选后应更新目标修订：%+v", resetA.Suite)
	}
}

func TestLegacyGoalbookJSONWithoutDimensionsLoadsCleanly(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "legacy-ws")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	legacyJSON := `{
  "schema_version": 1,
  "store_seq": 2,
  "topics": {
    "top_legacy": {
      "id": "top_legacy",
      "revision": 1,
      "title": "旧版议题",
      "created_at": "2026-12-01T00:00:00Z",
      "updated_at": "2026-12-01T00:00:00Z"
    }
  },
  "goals": {
    "goal_legacy": {
      "id": "goal_legacy",
      "topic_id": "top_legacy",
      "revision": 2,
      "spec_revision": 2,
      "title": "旧版目标",
      "status": "active",
      "suite": {
        "suite_id": "teda/coding",
        "suite_revision": "1",
        "name": "预置编码套件"
      },
      "created_at": "2026-12-01T00:00:00Z",
      "updated_at": "2026-12-01T00:00:00Z"
    }
  },
  "commands": {}
}`
	if err := os.WriteFile(filepath.Join(dir, stateFileName), []byte(legacyJSON), 0o600); err != nil {
		t.Fatalf("write legacy goalbook.json: %v", err)
	}
	s := openStore(t, dir)
	g, err := s.GetGoal("goal_legacy")
	if err != nil {
		t.Fatalf("load legacy goal: %v", err)
	}
	if g.Suite == nil || g.Suite.SuiteID != "teda/coding" || g.Suite.Dimensions != nil || g.Suite.SelectionReason != "" || g.Suite.GoalRevision != 0 {
		t.Fatalf("旧数据兼容异常：%+v", g.Suite)
	}
}
