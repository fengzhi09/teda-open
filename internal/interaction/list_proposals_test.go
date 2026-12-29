package interaction

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"testing"
	"time"
)

type listProposalsStubDriver struct {
	desc DriverDescriptor
}

func (d *listProposalsStubDriver) Descriptor() DriverDescriptor { return d.desc }
func (d *listProposalsStubDriver) Observe(context.Context, ObserveRequest) (ObserveResult, error) {
	return ObserveResult{TargetMatched: true, ControlMatched: true, Focused: true}, nil
}
func (d *listProposalsStubDriver) Execute(context.Context, ExecuteRequest) (ExecuteResult, error) {
	return ExecuteResult{Applied: true}, nil
}
func (d *listProposalsStubDriver) Verify(context.Context, VerifyRequest) (VerifyResult, error) {
	return VerifyResult{Verified: true, AppliedObserved: true}, nil
}
func (d *listProposalsStubDriver) Cancel(context.Context, CancelRequest) (CancelResult, error) {
	return CancelResult{Acknowledged: true, Stopped: true}, nil
}

func TestListProposalsFilterExpiryAndIsolation(t *testing.T) {
	var mu sync.Mutex
	now := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		defer mu.Unlock()
		now = now.Add(d)
	}

	eng, err := Open(Config{
		RootDir: t.TempDir(),
		Now:     clock,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = eng.Close() }()

	drv := &listProposalsStubDriver{
		desc: DriverDescriptor{
			ID:         "drv-synth",
			Kind:       DriverSynthetic,
			Version:    "1.0.0",
			InstanceID: "inst-1",
			Title:      "合成驱动",
			Actions:    []ActionKind{ActionRead, ActionClick, ActionInput, ActionVerify},
			Scopes:     []Scope{ScopeObserve, ScopeInteract},
		},
	}
	if err := eng.RegisterDriver(drv); err != nil {
		t.Fatalf("RegisterDriver: %v", err)
	}

	ctx := context.Background()
	user := Caller{Role: CallerUser, Subject: "user-1", ClientID: "tui"}
	tool := Caller{Role: CallerTool, Subject: "user-1", ClientID: "mcp-stdio"}

	propose := func(goalID, stepID string, action ActionKind, text string, ttl time.Duration) Proposal {
		t.Helper()
		params := ActionParams{}
		ctrl := ControlRef{ControlID: "ctrl-1", Role: "textbox", Locator: "#msg", Label: "留言框"}
		if action == ActionInput {
			params.Text = text
		} else {
			ctrl = ControlRef{ControlID: "btn-1", Role: "button", Locator: "#ok", Label: "确定"}
		}
		p, err := eng.Propose(ctx, ProposeRequest{
			Caller:        tool,
			GoalID:        goalID,
			GoalRevision:  "1",
			Subject:       "user-1",
			ProjectID:     "ws-1",
			RunID:         "run-1",
			StepID:        stepID,
			DriverID:      "drv-synth",
			DriverVersion: "1.0.0",
			Target:        TargetRef{Kind: TargetSite, SiteOrigin: "https://example.test", URL: "https://example.test/form"},
			Control:       ctrl,
			Action:        action,
			Params:        params,
			Expected:      ExpectedOutcome{Summary: "预期更新界面"},
			TTL:           ttl,
		})
		if err != nil {
			t.Fatalf("Propose(%s, %s): %v", goalID, stepID, err)
		}
		return p
	}

	// Goal A: 短 TTL 输入提案（含明文，验证公开列表不含明文且过期后自动清除）
	pShort := propose("goal-a", "step-1", ActionInput, "你好世界", 2*time.Minute)
	advance(1 * time.Second)
	// Goal A: 较长 TTL 点击提案，稍后被拒绝
	pRejected := propose("goal-a", "step-2", ActionClick, "", 10*time.Minute)
	advance(1 * time.Second)
	// Goal A: 较长 TTL 保持待决
	pPending := propose("goal-a", "step-3", ActionClick, "", 10*time.Minute)
	// Goal B: 另一目标的提案，用于验证目标隔离
	_ = propose("goal-b", "step-b1", ActionClick, "", 10*time.Minute)

	if _, err := eng.Reject(ctx, RejectRequest{
		Caller:     user,
		GoalID:     "goal-a",
		ProposalID: pRejected.ProposalID,
		Reason:     "不需要点击",
	}); err != nil {
		t.Fatalf("Reject: %v", err)
	}

	// 1. 全量查询 goal-a：按创建时间倒序，且不含 goal-b，也不含输入明文。
	allA, err := eng.ListProposals(ctx, user, ListProposalsFilter{GoalID: "goal-a"})
	if err != nil {
		t.Fatalf("ListProposals(all): %v", err)
	}
	if len(allA) != 3 {
		t.Fatalf("goal-a 应返回 3 条提案，实际 %d", len(allA))
	}
	if allA[0].ProposalID != pPending.ProposalID || allA[1].ProposalID != pRejected.ProposalID || allA[2].ProposalID != pShort.ProposalID {
		t.Fatalf("排序应按创建时间倒序：got=%q,%q,%q", allA[0].ProposalID, allA[1].ProposalID, allA[2].ProposalID)
	}
	for _, p := range allA {
		if p.GoalID != "goal-a" {
			t.Fatalf("跨目标泄漏：%s", p.GoalID)
		}
		if p.NormalizedParams.Text != "" {
			t.Fatalf("提案列表不得暴露输入明文：%q", p.NormalizedParams.Text)
		}
	}

	// 2. 筛选待决提案 + limit 限制。
	pendings, err := eng.ListProposals(ctx, user, ListProposalsFilter{
		GoalID:   "goal-a",
		Statuses: []ProposalStatus{ProposalPending},
		Limit:    1,
	})
	if err != nil {
		t.Fatalf("ListProposals(pending limit 1): %v", err)
	}
	if len(pendings) != 1 || pendings[0].ProposalID != pPending.ProposalID {
		t.Fatalf("limit=1 待决查询异常：%+v", pendings)
	}

	// 3. 推进时钟越过 pShort 有效期，验证自动转为 expired 且数据库中 input_text 已清空。
	advance(3 * time.Minute)
	pendingsAfter, err := eng.ListProposals(ctx, user, ListProposalsFilter{
		GoalID:   "goal-a",
		Statuses: []ProposalStatus{ProposalPending},
	})
	if err != nil {
		t.Fatalf("ListProposals(pending after expiry): %v", err)
	}
	if len(pendingsAfter) != 1 || pendingsAfter[0].ProposalID != pPending.ProposalID {
		t.Fatalf("过期提案不应再出现在待决列表：%+v", pendingsAfter)
	}

	expiredList, err := eng.ListProposals(ctx, user, ListProposalsFilter{
		GoalID:   "goal-a",
		Statuses: []ProposalStatus{ProposalExpired},
	})
	if err != nil {
		t.Fatalf("ListProposals(expired): %v", err)
	}
	if len(expiredList) != 1 || expiredList[0].ProposalID != pShort.ProposalID || expiredList[0].Status != ProposalExpired {
		t.Fatalf("过期提案应出现在 expired 筛选中：%+v", expiredList)
	}
	// 验证 SQLite 中受保护输入文本已清理。
	var storedInput string
	if err := eng.store.withRead(func(db *sql.DB) error {
		return db.QueryRow(`SELECT input_text FROM proposals WHERE proposal_id = ?`, pShort.ProposalID).Scan(&storedInput)
	}); err != nil {
		t.Fatalf("query input_text: %v", err)
	}
	if storedInput != "" {
		t.Fatalf("过期提案落盘输入明文应已清空，实际 %q", storedInput)
	}

	// 4. 非法参数拒绝。
	if _, err := eng.ListProposals(ctx, Caller{}, ListProposalsFilter{GoalID: "goal-a"}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("无效 caller 应报 ErrInvalidInput，实际 %v", err)
	}
	if _, err := eng.ListProposals(ctx, user, ListProposalsFilter{GoalID: ""}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("空 goal_id 应报 ErrInvalidInput，实际 %v", err)
	}
	if _, err := eng.ListProposals(ctx, user, ListProposalsFilter{GoalID: "goal-a", Statuses: []ProposalStatus{"bogus"}}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("未知状态应报 ErrInvalidInput，实际 %v", err)
	}
}
