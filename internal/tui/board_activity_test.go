package tui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"teda/internal/uiprotocol"
)

func TestBoardActivityTUIRejectsLateReceiptAfterBackendSwitch(t *testing.T) {
	const fn = uiprotocol.FuncBoardActivity
	client, _ := newBackend(t, map[string]route{fn: func(_ map[string]any, base uiprotocol.Base) any {
		return uiprotocol.BoardActivityOut{Base: base, WorkspaceID: "old-project",
			Goals: []uiprotocol.BoardActivityGoal{{GoalID: "old-goal", Title: "old evidence"}}}
	}})
	other, _ := newBackend(t, nil)
	caps := func(id string) uiprotocol.CapabilitiesOut {
		return uiprotocol.CapabilitiesOut{Base: uiprotocol.Base{InstanceID: "test-instance"},
			Workspace: &uiprotocol.WorkspaceIdentityOut{WorkspaceID: id}, Functions: []string{fn}}
	}
	m := newChatModel(client, caps("old-project"))
	m.width, m.height = 100, 28
	_, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyF10})
	if cmd == nil {
		t.Fatal("summary did not request the old project")
	}
	reply := cmd()
	m.bindBoardBackend(other, caps("new-project"), nil)
	_, _ = m.Update(reply)
	if len(m.board.activity.goals) > 0 || strings.Contains(m.view(), "old evidence") ||
		!strings.Contains(m.view(), "工程后台已变更") {
		t.Fatalf("late response exposed old workspace data: %s", m.view())
	}
}
