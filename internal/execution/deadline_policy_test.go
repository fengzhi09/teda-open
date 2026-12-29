package execution

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"testing"
	"time"

	"teda/internal/runmodel"
)

type memPrepared struct{}

func (memPrepared) launchBackend() BackendKind { return BackendDocker }

type memTransportProc struct {
	inW      *io.PipeWriter
	outR     *io.PipeReader
	cwd      string
	done     chan struct{}
	canceled chan struct{}
	mu       sync.Mutex
	closed   bool
}

func (p *memTransportProc) stdin() io.WriteCloser                               { return p.inW }
func (p *memTransportProc) stdout() io.ReadCloser                               { return p.outR }
func (p *memTransportProc) stderr() string                                      { return "" }
func (p *memTransportProc) sessionCwd() string                                  { return p.cwd }
func (p *memTransportProc) prompt(_ context.Context, s runmodel.RunSpec) string { return s.Spec.Goal }
func (p *memTransportProc) startEventText(id runmodel.RunIdentity, _ runmodel.RunSpec) string {
	return "mem started " + id.Container
}
func (*memTransportProc) confirmedState() runmodel.ObservedState { return runmodel.ObservedMissing }
func (p *memTransportProc) teardown(_ context.Context, _ runmodel.RunIdentity, _ *acpConn, grace time.Duration, canceled bool) (int, bool, string) {
	if canceled {
		p.mu.Lock()
		if !p.closed {
			p.closed = true
			close(p.canceled)
		}
		p.mu.Unlock()
	}
	_ = p.inW.Close()
	select {
	case <-p.done:
	case <-time.After(grace):
		return 1, false, "mem teardown timeout"
	}
	if canceled {
		return 130, true, "canceled"
	}
	return 0, true, "exited"
}

type memACPTransport struct {
	mu            sync.Mutex
	hangPrompt    bool
	seenCtxHasDL  bool
	seenCtxDL     time.Time
	seenSpecDL    time.Duration
	sawCancelNote bool
	startCalls    int
}

func (m *memACPTransport) prepare(ctx context.Context, spec runmodel.RunSpec, _ runmodel.RunIdentity, _ bool) (preparedLaunch, error) {
	m.mu.Lock()
	m.seenCtxDL, m.seenCtxHasDL = ctx.Deadline()
	m.seenSpecDL = spec.Spec.Deadline
	m.mu.Unlock()
	return memPrepared{}, nil
}

func (m *memACPTransport) start(_ context.Context, _ preparedLaunch, _ map[string]string) (transportProc, error) {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	proc := &memTransportProc{
		inW:      inW,
		outR:     outR,
		cwd:      "/workspace",
		done:     make(chan struct{}),
		canceled: make(chan struct{}),
	}
	m.mu.Lock()
	m.startCalls++
	hang := m.hangPrompt
	m.mu.Unlock()

	go func() {
		var wg sync.WaitGroup
		defer func() {
			wg.Wait()
			_ = outW.Close()
			_ = inR.Close()
			close(proc.done)
		}()
		var writeMu sync.Mutex
		writeMsg := func(v any) {
			b, _ := json.Marshal(v)
			writeMu.Lock()
			_, _ = fmt.Fprintf(outW, "%s\n", b)
			writeMu.Unlock()
		}
		sc := bufio.NewScanner(inR)
		for sc.Scan() {
			var req struct {
				ID     any    `json:"id"`
				Method string `json:"method"`
			}
			if err := json.Unmarshal(sc.Bytes(), &req); err != nil {
				continue
			}
			switch req.Method {
			case "initialize":
				writeMsg(map[string]any{
					"jsonrpc": "2.0", "id": req.ID,
					"result": map[string]any{
						"protocolVersion": 1,
						"agentInfo":       map[string]any{"name": "mem-acp", "version": "1.0"},
					},
				})
			case "session/new":
				writeMsg(map[string]any{
					"jsonrpc": "2.0", "id": req.ID,
					"result": map[string]any{"sessionId": "sess-mem-1"},
				})
			case "session/cancel":
				m.mu.Lock()
				m.sawCancelNote = true
				m.mu.Unlock()
				proc.mu.Lock()
				if !proc.closed {
					proc.closed = true
					close(proc.canceled)
				}
				proc.mu.Unlock()
				return
			case "session/prompt":
				if hang {
					promptID := req.ID
					wg.Add(1)
					go func() {
						defer wg.Done()
						select {
						case <-proc.canceled:
							writeMsg(map[string]any{
								"jsonrpc": "2.0", "id": promptID,
								"result": map[string]any{"stopReason": "cancelled"},
							})
						case <-time.After(10 * time.Second):
						}
					}()
					continue
				}
				writeMsg(map[string]any{
					"jsonrpc": "2.0", "id": req.ID,
					"result": map[string]any{"stopReason": "end_turn"},
				})
				return
			}
		}
	}()
	return proc, nil
}

func (m *memACPTransport) noteNeverStarted(runmodel.RunSpec, runmodel.RunIdentity) {}
func (m *memACPTransport) stop(_ context.Context, id runmodel.RunIdentity) (runmodel.StopReceipt, error) {
	return runmodel.StopReceipt{Identity: id, Stopped: true, At: time.Now()}, nil
}
func (m *memACPTransport) reconcile(_ context.Context, id runmodel.RunIdentity) (runmodel.Observation, error) {
	return runmodel.Observation{Identity: id, State: runmodel.ObservedTerminated, At: time.Now()}, nil
}
func (m *memACPTransport) identityMismatchError(id runmodel.RunIdentity) error {
	return fmt.Errorf("mismatch %s", id.Run)
}

type noopObserver struct{}

func (noopObserver) Emit(runmodel.ProgressEvent) error { return nil }
func (noopObserver) Permission(_ context.Context, req runmodel.PermissionRequest) (runmodel.PermissionDecision, error) {
	return runmodel.PermissionDecision{Run: req.Run, GrantEpoch: req.GrantEpoch, Command: req.Command, Allow: false}, nil
}

func newMemExecutor(t *testing.T, tr *memACPTransport) (*Executor, runmodel.RunSpec) {
	t.Helper()
	ws := t.TempDir()
	if err := os.WriteFile(ws+"/a.txt", []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	ex, err := New(Config{
		PermissionTimeout: 2 * time.Second,
		HandshakeTimeout:  5 * time.Second,
		CommandTimeout:    5 * time.Second,
		StopTimeout:       2 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	ex.transport = tr
	spec := runmodel.RunSpec{
		Task: "t-dl", Run: "r-dl-1", Attempt: 1, Command: "cmd-dl", GrantEpoch: 1, Baseline: "base-1",
		Spec: runmodel.TaskSpec{
			Goal:      "verify execution deadline policy",
			GoalMode:  runmodel.GoalHost,
			Workspace: runmodel.WorkspaceGrant{Root: ws},
			Runtime: runmodel.RuntimeProfile{
				Ref: "p-mem", Image: "mem@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
				Argv: []string{"mem"}, Model: "",
			},
			Verification: runmodel.VerifierProfile{Ref: "v-mem", Argv: []string{"true"}},
		},
	}
	return ex, spec
}

func TestExecutorDeadlineZeroHasNoImplicitDeadlineAndDoesNotExpire(t *testing.T) {
	tr := &memACPTransport{}
	ex, spec := newMemExecutor(t, tr)
	spec.Spec.Deadline = 0

	out, err := ex.Execute(context.Background(), spec, noopObserver{})
	if err != nil {
		t.Fatalf("Execute(Deadline=0) err = %v, out = %+v", err, out)
	}
	if out.Status != runmodel.StatusClaimedComplete {
		t.Fatalf("want claimed_complete, got %+v", out)
	}
	if tr.seenSpecDL != 0 || tr.seenCtxHasDL {
		t.Fatalf("Deadline=0 不得给执行上下文附加默认 deadline：specDL=%s hasDL=%v dl=%v", tr.seenSpecDL, tr.seenCtxHasDL, tr.seenCtxDL)
	}
}

func TestExecutorRejectsNegativeDeadlineBeforeLaunch(t *testing.T) {
	tr := &memACPTransport{}
	ex, spec := newMemExecutor(t, tr)
	spec.Spec.Deadline = -time.Second

	_, err := ex.Execute(context.Background(), spec, noopObserver{})
	if !errors.Is(err, runmodel.ErrInvalid) {
		t.Fatalf("负数 Deadline 必须被拒绝返回 ErrInvalid，got=%v", err)
	}
	if tr.startCalls != 0 {
		t.Fatalf("非法负数 Deadline 不得启动底层执行：startCalls=%d", tr.startCalls)
	}
}
