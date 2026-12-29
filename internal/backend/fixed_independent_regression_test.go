package backend

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"teda/internal/session"
	"teda/internal/sessioncatalog"
	"teda/internal/uiprotocol"
	"testing"
)

type fixedObservedContext struct {
	context.Context
	first chan struct{}
	once  sync.Once
}

func TestFixedIndependentWorkspaceMetadata(t *testing.T) {
	ws := filepath.Join(t.TempDir(), "token=synthetic-workspace-secret")
	if err := os.Mkdir(ws, 0700); err != nil {
		t.Fatal(err)
	}
	s, err := New(Config{Workspace: ws, Token: "0123456789abcdef", Providers: []sessioncatalog.Provider{reviewProvider{}}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	out, p := reviewDispatch(s, uiprotocol.FuncCapabilitiesGet, map[string]any{})
	raw, _ := json.Marshal(out)
	t.Logf("problem=%v metadata=%s", p, raw)
	if strings.Contains(string(raw), "synthetic-workspace-secret") {
		t.Fatal("workspace_label 泄漏结构凭据")
	}
}
func (c *fixedObservedContext) Err() error {
	err := c.Context.Err()
	c.once.Do(func() { close(c.first) })
	return err
}

func TestFixedIndependentInFlightCancellation(t *testing.T) {
	for _, name := range []string{uiprotocol.FuncSessionTimeline, uiprotocol.FuncSessionEvidence, uiprotocol.FuncDiagnosisLocal} {
		t.Run(name, func(t *testing.T) {
			s := reviewService(t, reviewProvider{})
			snap := session.FromMcodeMessages(session.McodeMeta{SessionID: "a"}, []session.McodeMessage{{Role: "user", Content: "synthetic"}}, nil)
			s.snapshots["x"] = &snapshotEntry{ref: "x", snap: snap, src: &source{}}
			base, cancel := context.WithCancel(context.Background())
			defer cancel()
			ctx := &fixedObservedContext{Context: base, first: make(chan struct{})}
			args := map[string]any{"api_version": "1", "request_id": "r", "snapshot_ref": "x"}
			if name == uiprotocol.FuncSessionEvidence {
				args["line"] = 1
			}
			raw, _ := json.Marshal(args)
			s.mu.Lock()
			done := make(chan *uiprotocol.Problem, 1)
			go func() { _, p, _ := s.Dispatch(ctx, uiprotocol.Request{FuncName: name, FuncArgs: raw}); done <- p }()
			<-ctx.first
			cancel()
			s.mu.Unlock()
			p := <-done
			t.Logf("canceled=%v problem=%v", ctx.Context.Err(), p)
			if p == nil || p.Code != uiprotocol.CodeCanceled {
				t.Fatal("请求进入后取消仍返回成功或错误码不符")
			}
		})
	}
}
