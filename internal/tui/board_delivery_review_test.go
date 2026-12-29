package tui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"teda/internal/uiprotocol"
)

func TestBoardDeliveryReviewPartialEvidenceCanReturn(t *testing.T) {
	bf := newBoardFake()
	goal := &bf.goals[0]
	goal.Objective = "检查跨设备安装行为"
	goal.Acceptance = []string{"核对原目标"}
	goal.CurrentTask = &uiprotocol.BoardTaskRef{TaskID: "task-1"}
	goal.Deliveries = []uiprotocol.BoardDelivery{{
		ID: "delivery-1", Version: 3, Kind: "coding_patch", TaskID: "task-1",
		Review: &uiprotocol.BoardDeliveryReview{
			ReviewDigest: "digest-3", Status: "blocked", CanReturn: true,
			Criteria: []uiprotocol.BoardDeliveryCriterion{
				{ID: "a", Label: "Android", Scope: "安装", Status: "passed", Evidence: &uiprotocol.BoardDeliveryReviewEvidence{ReceiptRef: "receipt-1"}},
				{ID: "b", Label: "Apple", Scope: "真机", Status: "missing", Reason: "缺少真机回执"},
				{ID: "c", Label: "鸿蒙", Scope: "构建", Status: "failed", Reason: "构建错误"},
			},
		},
	}}
	routes := bf.routes(&chatFake{stage: "responding"})
	var calls []uiprotocol.BoardApplyArgs
	routes[uiprotocol.FuncBoardApply] = func(args map[string]any, base uiprotocol.Base) any {
		req := decodeMapStrict[uiprotocol.BoardApplyArgs](t, args)
		calls = append(calls, req)
		if len(calls) == 1 {
			return &uiprotocol.Problem{Code: uiprotocol.CodeTimeout, Message: "回执暂不能读取"}
		}
		goal.Deliveries[0].Review.Status = uiprotocol.BoardDeliveryReviewReturned
		goal.Deliveries[0].Review.Reason = req.Reason
		goal.Revision++
		return bf.out(base, true, &uiprotocol.BoardReceipt{CommandID: req.CommandID, Operation: req.Action, TargetID: goal.ID, Revision: goal.Revision})
	}
	client, _ := newBackend(t, routes)
	m := newChatModel(client, boardCaps(bf))
	m.width, m.height = 120, 36
	boardPressKey(t, m, tea.KeyPressMsg{Code: tea.KeyF2})
	boardPressKey(t, m, tea.KeyPressMsg{Code: tea.KeyDown})
	boardPressKey(t, m, tea.KeyPressMsg{Code: 'i', Text: "i"})
	view := m.view()
	for _, text := range []string{"当前目标：检查跨设备安装行为", "验收标准", "Android · 通过", "Apple · 未验", "鸿蒙 · 失败", "缺少真机回执", "尚未记录核验方法或验收器", "receipt-1"} {
		if !strings.Contains(view, text) {
			t.Fatalf("复核屏缺少 %q：\n%s", text, view)
		}
	}
	boardPressKey(t, m, tea.KeyPressMsg{Code: tea.KeySpace, Text: " "})
	boardPressKey(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if m.board.screen != boardScreenDeliveryReview || len(calls) != 0 {
		t.Fatal("文字确认绕过了独立证据")
	}
	boardPressKey(t, m, tea.KeyPressMsg{Code: 'r', Text: "r"})
	boardPressKey(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if m.board.screen != boardScreenDeliveryReview || len(calls) != 0 {
		t.Fatal("空原因进入了提交")
	}
	m.board.deliveryReview.reason.SetValue("缺少真机覆盖")
	boardPressKey(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})
	boardPressKey(t, m, tea.KeyPressMsg{Code: 'y', Text: "y"})
	boardPressKey(t, m, tea.KeyPressMsg{Code: 'y', Text: "y"})
	if len(calls) != 2 || calls[0].CommandID == "" || calls[1].CommandID != calls[0].CommandID {
		t.Fatalf("不确定回执没有重用原命令：%+v", calls)
	}
	got := calls[1]
	if got.Action != uiprotocol.BoardActionReturnDelivery || got.GoalID != goal.ID || got.DeliveryVersion != 3 ||
		got.ReviewDigest != "digest-3" || got.Reason != "缺少真机覆盖" || got.ExpectedRevision != 1 {
		t.Fatalf("复核请求没有绑定原目标和交付：%+v", got)
	}
}
