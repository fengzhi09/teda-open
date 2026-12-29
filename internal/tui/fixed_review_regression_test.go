package tui

import (
	tea "charm.land/bubbletea/v2"
	"context"
	"strings"
	"teda/internal/uiprotocol"
	"testing"
)

type gatedOpenCaller struct {
	inner  caller
	got    chan struct{}
	resume chan struct{}
}

func (c gatedOpenCaller) Call(ctx context.Context, name string, args, out any) error {
	err := c.inner.Call(ctx, name, args, out)
	if name == uiprotocol.FuncSessionOpen && err == nil {
		close(c.got)
		<-c.resume
	}
	return err
}
func TestFixedReviewConfirmNewlineDoesNotBypassBudget(t *testing.T) {
	routes := semanticRoutes(t, "snap-1", nil)
	orig := routes[uiprotocol.FuncDiagnosisPrepare]
	routes[uiprotocol.FuncDiagnosisPrepare] = func(args map[string]any, base uiprotocol.Base) any {
		out := orig(args, base).(uiprotocol.DiagnosisPrepareOut)
		for i := range out.DisplayedRefs {
			out.DisplayedRefs[i].CallID = "source-call\nextra-source-line"
		}
		return out
	}
	client, fb := newBackend(t, routes)
	m := newModel(client, "src-1", baseCaps())
	drain(t, m, m.Init())
	m.Update(tea.WindowSizeMsg{Width: 120, Height: 17})
	drain(t, m, m.startPrepare(0))
	physical := strings.Count(m.confirmView(), "\n") + 1
	permitted := m.confirmFullyVisible()
	drain(t, m, press(m, key("y")))
	if permitted && physical > m.listHeight() {
		t.Fatalf("physical lines=%d budget=%d permitted=%v actual submits=%d", physical, m.listHeight(), permitted, fb.count(uiprotocol.FuncDiagnosisSubmit))
	}
}
