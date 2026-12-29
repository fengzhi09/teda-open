package tui

import (
	"testing"

	tea "charm.land/bubbletea/v2"

	"teda/internal/uiprotocol"
)

// TestGoalAddOnPendingApprovalGoalOpensSteer 覆盖待批（等待审批）目标：同样不得通过改原正文让审批失去依据。
func TestGoalAddOnPendingApprovalGoalOpensSteer(t *testing.T) {
	bcf := newBoardCodingFake()
	cf := &chatFake{stage: "responding"}
	routes := bcf.routes(cf)
	client, fb := newBackend(t, routes)
	m := newChatModel(client, boardCodingCaps(bcf.boardFake, true))
	m.width, m.height = 120, 42
	bcf.goals[0].CurrentTask = &uiprotocol.BoardTaskRef{
		TaskID: "task-wait-1", Stage: "waiting_permission", Status: "pending_approval",
		StatusLabel:     "待批准",
		PendingApproval: &uiprotocol.BoardTaskApprovalRef{PermissionRef: "perm-1"},
	}

	pressBoardOrTask(t, m, tea.KeyPressMsg{Code: tea.KeyF2})
	pressBoardOrTask(t, m, tea.KeyPressMsg{Code: tea.KeyDown})
	pressBoardOrTask(t, m, tea.KeyPressMsg{Code: tea.KeyEsc})
	m.chat.input.SetValue("G/add 补充待批要求")
	pressBoardOrTask(t, m, tea.KeyPressMsg{Code: tea.KeyEnter})

	if !m.steer.open || m.steer.binding.taskID != "task-wait-1" || m.steer.addition.Value() != "补充待批要求" {
		t.Fatalf("待批目标应打开运行中调整并预填追加内容，实际 open=%v binding=%+v addition=%q",
			m.steer.open, m.steer.binding, m.steer.addition.Value())
	}
	if fb.count(uiprotocol.FuncBoardApply) != 0 {
		t.Fatalf("待批目标不得直接改写目标正文，实际 apply=%d", fb.count(uiprotocol.FuncBoardApply))
	}
}
