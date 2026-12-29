package main

import (
	"testing"
	"time"

	"teda/internal/uiprotocol"
)

func TestGoalInteractionMCPLateStopPreservesNewCoordinator(t *testing.T) {
	m := newGoalInteractionMCPManager(nil, uiprotocol.CapabilitiesOut{}, "")
	l := m.l3
	done, canceled := make(chan struct{}), make(chan struct{})
	l.mu.Lock()
	l.ctxSnap.GoalID = "a"
	l.coordDone = done
	l.coordCancel = func() { close(canceled) }
	l.mu.Unlock()
	stopped := make(chan struct{})
	go func() { l.stopIfBoundToGoal("a", "goal_revoked"); close(stopped) }()
	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("stop did not cancel A")
	}
	l.mu.Lock()
	l.coordGen.Add(1)
	l.ctxSnap.GoalID = "b"
	l.ctxSnap.Status = GoalL3MCPActive
	current := &GoalInteractionMCPSession{}
	l.liveSession = current
	l.mu.Unlock()
	close(done)
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("stop deadlocked")
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.ctxSnap.GoalID != "b" || l.ctxSnap.Status != GoalL3MCPActive || l.liveSession != current {
		t.Fatal("late stop changed B")
	}
}

func TestGoalInteractionMCPStopCallbackCanReadHost(t *testing.T) {
	m := newGoalInteractionMCPManager(nil, uiprotocol.CapabilitiesOut{}, "")
	called := make(chan struct{})
	m.opts.OnL3ContextUpdated = func(s GoalL3MCPContext) {
		_ = m.l3.snapshot()
		_ = m.ActiveInteractionMCP()
		close(called)
	}
	stopped := make(chan struct{})
	go func() { m.l3.stop("goal_revoked", GoalL3MCPRevoked); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("synchronous context callback deadlocked")
	}
	select {
	case <-called:
	default:
		t.Fatal("context callback missing")
	}
}
