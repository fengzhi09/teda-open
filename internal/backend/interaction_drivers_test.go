package backend

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"teda/internal/goalbook"
	"teda/internal/interaction"
	"teda/internal/interaction/desktop"
	"teda/internal/sessioncatalog"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

func newBuiltinDriverHarness(t *testing.T, wsDir, stateDir, workspaceID string, builtin *BuiltinInteractionDriversConfig, allowFiles []string, mode string, legacyProbes []LegacyWorkspaceProbe) *interactionHarness {
	t.Helper()
	if wsDir == "" {
		wsDir = filepath.Join(t.TempDir(), "ws")
		if err := os.MkdirAll(wsDir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if stateDir == "" {
		stateDir = t.TempDir()
	}
	budgetPath := filepath.Join(t.TempDir(), "budget.json")
	clock := newWebTestClock(time.Date(2026, 12, 14, 15, 0, 0, 0, time.UTC))

	cfg := Config{
		Workspace:             wsDir,
		WorkspaceID:           workspaceID,
		WorkspaceMode:         mode,
		LegacyWorkspaceProbes: legacyProbes,
		AllowFiles:            allowFiles,
		Token:                 interactionTestToken,
		StateDir:              stateDir,
		BudgetSettingsPath:    budgetPath,
		Providers:             []sessioncatalog.Provider{webStubProvider{}},
		Logger:                slog.New(slog.NewTextHandler(io.Discard, nil)),
		BoardOptions:          []goalbook.Option{goalbook.WithClock(clock.Now)},
	}
	if builtin != nil {
		cfg.Interaction = &InteractionConfig{
			BuiltinDrivers:       builtin,
			DefaultActionTimeout: 20 * time.Second,
			MaxActionTimeout:     45 * time.Second,
			Now:                  clock.Now,
		}
	}

	svc, err := New(cfg)
	if err != nil {
		t.Fatalf("backend.New: %v", err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		svc.Close()
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()
	// 仅在未显式指定自定义监听地址（如测试非回环不可信主机）时绑定真实回环端口。
	if builtin == nil || strings.TrimSpace(builtin.ListenAddress) == "" {
		svc.SetInteractionSelfAddress(addr)
	}
	webOpts := defaultWebRuntimeOptions()
	webOpts.now = clock.Now

	srv := &http.Server{
		Handler:           svc.newHandler(HandlerOptions{Address: addr}, webOpts),
		ReadHeaderTimeout: ReadTimeout,
		ReadTimeout:       ReadTimeout,
	}
	go func() { _ = srv.Serve(ln) }()

	origin := "http://" + addr
	tui, err := uiclient.New(uiclient.Config{
		URL:        origin,
		Token:      interactionTestToken,
		InstanceID: svc.InstanceID(),
	})
	if err != nil {
		_ = srv.Close()
		svc.Close()
		t.Fatalf("uiclient.New: %v", err)
	}
	h := &interactionHarness{
		t:        t,
		wsDir:    wsDir,
		stateDir: stateDir,
		budget:   budgetPath,
		svc:      svc,
		srv:      srv,
		addr:     addr,
		origin:   origin,
		tui:      tui,
		httpCli:  &http.Client{Timeout: 25 * time.Second},
		clock:    clock,
	}
	h.pairWeb()
	t.Cleanup(h.close)
	return h
}

func waitReceiptTerminal(t *testing.T, cli *uiclient.Client, goalID, proposalID string, timeout time.Duration) uiprotocol.InteractionReceipt {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		out, err := cli.InteractionGet(context.Background(), uiprotocol.InteractionGetArgs{
			GoalID:     goalID,
			ProposalID: proposalID,
		})
		if err != nil {
			t.Fatalf("InteractionGet(%s): %v", proposalID, err)
		}
		if len(out.Receipts) > 0 {
			r := out.Receipts[0]
			if r.Status != string(interaction.ReceiptRunning) {
				return r
			}
		}
		time.Sleep(30 * time.Millisecond)
	}
	out, _ := cli.InteractionGet(context.Background(), uiprotocol.InteractionGetArgs{
		GoalID:     goalID,
		ProposalID: proposalID,
	})
	t.Fatalf("等待提案 %s 终态回执超时，当前状态：proposals=%+v receipts=%+v", proposalID, out.Proposals, out.Receipts)
	return uiprotocol.InteractionReceipt{}
}

// synthDesktopTestBackend 是用于跨平台确定性验证桌面协议、BindWindow/RevokeBinding 与重启不可恢复的受控后端。
type synthDesktopTestBackend struct {
	mu       sync.Mutex
	snap     desktop.WindowSnapshot
	closed   atomic.Bool
	inputs   []string
	clicks   int
	abortCnt atomic.Int32
}

func (b *synthDesktopTestBackend) Probe(_ context.Context) (desktop.SessionInfo, error) {
	return desktop.SessionInfo{Available: true, SessionType: "x11", Display: ":99", ATSPIAvailable: true}, nil
}

func (b *synthDesktopTestBackend) InspectWindow(_ context.Context, req desktop.InspectWindowRequest) (desktop.WindowSnapshot, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if req.WindowID != b.snap.WindowID {
		return desktop.WindowSnapshot{Exists: false, WindowID: req.WindowID}, nil
	}
	cp := b.snap
	cp.Controls = append([]desktop.ControlSnapshot(nil), b.snap.Controls...)
	return cp, nil
}

func (b *synthDesktopTestBackend) CaptureWindow(_ context.Context, _ desktop.CaptureWindowRequest) (desktop.CapturedImage, error) {
	return desktop.CapturedImage{
		MediaType: "image/png",
		PNG:       []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 'T', 'E', 'D', 'A'},
		Width:     200,
		Height:    120,
	}, nil
}

func (b *synthDesktopTestBackend) FocusWindow(_ context.Context, _ desktop.FocusWindowRequest) (desktop.WindowSnapshot, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.snap.Focused = true
	return b.snap, nil
}

func (b *synthDesktopTestBackend) ClickControl(_ context.Context, req desktop.ClickControlRequest) (desktop.BackendActionResult, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.clicks++
	return desktop.BackendActionResult{Applied: true, Method: "atspi-action", Detail: "clicked " + req.ControlID}, nil
}

func (b *synthDesktopTestBackend) InputText(_ context.Context, req desktop.InputTextRequest) (desktop.BackendActionResult, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for i := range b.snap.Controls {
		if b.snap.Controls[i].ControlID == req.ControlID {
			if req.ClearFirst {
				b.snap.Controls[i].Text = req.Text
			} else {
				b.snap.Controls[i].Text += req.Text
			}
			b.inputs = append(b.inputs, req.Text)
			return desktop.BackendActionResult{Applied: true, Method: "atspi-editable", ReadBack: b.snap.Controls[i].Text}, nil
		}
	}
	return desktop.BackendActionResult{NotApplied: true}, interaction.ErrContextDrifted
}

func (b *synthDesktopTestBackend) AbortInFlight() error {
	b.abortCnt.Add(1)
	return nil
}

func (b *synthDesktopTestBackend) Close() error {
	b.closed.Store(true)
	return nil
}
