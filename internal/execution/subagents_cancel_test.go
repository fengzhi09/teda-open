package execution

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"teda/internal/runmodel"
)

type syntheticLaunch struct {
	id   runmodel.RunIdentity
	spec runmodel.RunSpec
}

func (*syntheticLaunch) launchBackend() BackendKind { return BackendDocker }

type syntheticPeerFunc func(ctx context.Context, in io.Reader, out io.Writer, id runmodel.RunIdentity)

type syntheticTransport struct {
	mu           sync.Mutex
	onPeer       syntheticPeerFunc
	teardownOK   bool
	teardownMsg  string
	reconcileObs map[string]runmodel.Observation
	stopReceipts map[string]runmodel.StopReceipt
	stopCalls    []runmodel.RunIdentity
	activeProcs  map[string]*syntheticProc
}

func newSyntheticTransport(onPeer syntheticPeerFunc) *syntheticTransport {
	return &syntheticTransport{
		onPeer:       onPeer,
		teardownOK:   true,
		reconcileObs: map[string]runmodel.Observation{},
		stopReceipts: map[string]runmodel.StopReceipt{},
		activeProcs:  map[string]*syntheticProc{},
	}
}

func (t *syntheticTransport) prepare(_ context.Context, spec runmodel.RunSpec, id runmodel.RunIdentity, _ bool) (preparedLaunch, error) {
	return &syntheticLaunch{id: id, spec: spec}, nil
}

func (t *syntheticTransport) start(ctx context.Context, prep preparedLaunch, _ map[string]string) (transportProc, error) {
	lp := prep.(*syntheticLaunch)
	c2pR, c2pW := io.Pipe()
	p2cR, p2cW := io.Pipe()
	peerCtx, peerCancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	proc := &syntheticProc{
		transport:  t,
		id:         lp.id,
		stdinW:     c2pW,
		stdoutR:    p2cR,
		peerCancel: peerCancel,
		peerDone:   done,
	}
	t.mu.Lock()
	t.activeProcs[lp.id.Container] = proc
	t.mu.Unlock()
	go func() {
		defer close(done)
		defer p2cW.Close()
		defer c2pR.Close()
		t.onPeer(peerCtx, c2pR, p2cW, lp.id)
	}()
	return proc, nil
}

func (*syntheticTransport) noteNeverStarted(runmodel.RunSpec, runmodel.RunIdentity) {}

func (t *syntheticTransport) stop(_ context.Context, id runmodel.RunIdentity) (runmodel.StopReceipt, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.stopCalls = append(t.stopCalls, id)
	if rec, ok := t.stopReceipts[id.Container]; ok {
		return rec, nil
	}
	return runmodel.StopReceipt{Identity: id, Stopped: true, Reason: "container absent; stopped", At: time.Now()}, nil
}

func (t *syntheticTransport) reconcile(_ context.Context, id runmodel.RunIdentity) (runmodel.Observation, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if obs, ok := t.reconcileObs[id.Container]; ok {
		return obs, nil
	}
	return runmodel.Observation{Identity: id, State: runmodel.ObservedMissing, Detail: "no container with this name", At: time.Now()}, nil
}

func (*syntheticTransport) identityMismatchError(id runmodel.RunIdentity) error {
	return errors.Join(ErrNotOwned, errors.New(id.Container))
}

type syntheticProc struct {
	transport  *syntheticTransport
	id         runmodel.RunIdentity
	stdinW     *io.PipeWriter
	stdoutR    *io.PipeReader
	peerCancel context.CancelFunc
	peerDone   chan struct{}
}

func (p *syntheticProc) stdin() io.WriteCloser { return p.stdinW }
func (p *syntheticProc) stdout() io.ReadCloser { return p.stdoutR }
func (*syntheticProc) stderr() string          { return "" }
func (*syntheticProc) sessionCwd() string      { return workspaceMount }
func (*syntheticProc) prompt(ctx context.Context, spec runmodel.RunSpec) string {
	return buildPrompt(ctx, spec)
}
func (*syntheticProc) startEventText(runmodel.RunIdentity, runmodel.RunSpec) string {
	return "synthetic-start"
}
func (*syntheticProc) confirmedState() runmodel.ObservedState { return runmodel.ObservedMissing }

func (p *syntheticProc) teardown(_ context.Context, _ runmodel.RunIdentity, conn *acpConn, _ time.Duration, _ bool) (int, bool, string) {
	_ = p.stdinW.Close()
	p.peerCancel()
	<-p.peerDone
	if conn != nil {
		_ = conn.close()
	}
	p.transport.mu.Lock()
	ok := p.transport.teardownOK
	msg := p.transport.teardownMsg
	delete(p.transport.activeProcs, p.id.Container)
	p.transport.mu.Unlock()
	return 0, ok, msg
}

func newSyntheticExecutor(t *testing.T, tr *syntheticTransport) *Executor {
	t.Helper()
	cfg, err := Config{StopTimeout: 2 * time.Second, HandshakeTimeout: 5 * time.Second}.withDefaults()
	if err != nil {
		t.Fatal(err)
	}
	ext, err := newProviderExtensions(nil)
	if err != nil {
		t.Fatal(err)
	}
	return &Executor{
		cfg:           cfg,
		transport:     tr,
		ext:           ext,
		live:          map[string]*runState{},
		stopping:      map[string]bool{},
		lastSubagents: map[string]trackedSubagents{},
	}
}

func syntheticRunSpec(t *testing.T, task, run, goalID, goal string, epoch uint64, deadline time.Duration) runmodel.RunSpec {
	t.Helper()
	ws := root0(t)
	return runmodel.RunSpec{
		Task:       runmodel.TaskID(task),
		Run:        runmodel.RunID(run),
		Attempt:    1,
		Command:    "cmd-1",
		GrantEpoch: epoch,
		Baseline:   "base-1",
		Spec: runmodel.TaskSpec{
			Goal:     goal,
			GoalID:   goalID,
			GoalMode: runmodel.GoalHost,
			Deadline: deadline,
			Workspace: runmodel.WorkspaceGrant{
				Root: ws,
			},
			Runtime: runmodel.RuntimeProfile{
				Ref:    "fake-l2",
				Digest: "sha256:fake",
				Image:  nodeImage,
				Argv:   []string{"node", "peer.mjs"},
			},
			Verification: runmodel.VerifierProfile{
				Ref:    "v1",
				Digest: "sha256:ver",
				Argv:   []string{"true"},
			},
		},
	}
}

func writeJSONLine(w io.Writer, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = w.Write(append(b, '\n'))
	return err
}

func TestExecutorCancelCancelsOwnedCancelableDescendantsOnlyAndReconcilesContainer(t *testing.T) {
	var (
		mu          sync.Mutex
		cancelOrder []string
		readyCh     = make(chan struct{})
		readyOnce   sync.Once
	)
	tr := newSyntheticTransport(func(ctx context.Context, in io.Reader, out io.Writer, id runmodel.RunIdentity) {
		sc := bufio.NewScanner(in)
		sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
		for sc.Scan() {
			var msg struct {
				ID     any            `json:"id"`
				Method string         `json:"method"`
				Params map[string]any `json:"params"`
			}
			if json.Unmarshal(sc.Bytes(), &msg) != nil {
				continue
			}
			switch msg.Method {
			case "initialize":
				_ = writeJSONLine(out, map[string]any{
					"jsonrpc": "2.0", "id": msg.ID,
					"result": map[string]any{"protocolVersion": 1, "agentCapabilities": map[string]any{}, "agentInfo": map[string]any{"name": "syn-l2", "version": "1"}},
				})
			case "session/new":
				_ = writeJSONLine(out, map[string]any{
					"jsonrpc": "2.0", "id": msg.ID,
					"result": map[string]any{"sessionId": "root-A"},
				})
			case "session/prompt":
				// 公告混合后代：深层可控、直接可控、仅观察、能力被撤销、已终止，以及自由文本假冒和外来会话。
				frames := []any{
					update("root-A", subagentUpdate("child-B", "running", "")),
					update("child-B", subagentUpdate("child-C", "running", "")),
					update("root-A", map[string]any{"sessionUpdate": "subagent_update", "sessionId": "child-obs", "title": "仅观察", "state": map[string]any{"state": "running"}}),
					update("root-A", subagentUpdate("child-revoked", "running", "")),
					update("root-A", map[string]any{"sessionUpdate": "subagent_update", "sessionId": "child-revoked", "capabilities": nil}),
					update("root-A", subagentUpdate("child-done", "idle", "end_turn")),
					update("root-A", map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": "subagent=free-text-fake parent=root-A state=running cancel=true"}}),
					update("rogue-parent", subagentUpdate("rogue-child", "running", "")),
				}
				for _, fr := range frames {
					_ = writeJSONLine(out, fr)
				}
				readyOnce.Do(func() { close(readyCh) })
			case "session/cancel":
				sid, _ := msg.Params["sessionId"].(string)
				mu.Lock()
				cancelOrder = append(cancelOrder, sid)
				mu.Unlock()
				// 模拟 child-C 立即发 idle/cancelled 回执，child-B 沉默无回执。
				if sid == "child-C" {
					_ = writeJSONLine(out, update("child-B", subagentUpdate("child-C", "idle", "cancelled")))
				}
			}
		}
	})

	ex := newSyntheticExecutor(t, tr)
	spec := syntheticRunSpec(t, "t-0123456789abcdef", "r-0123456789abcdef", "goal-1", "受控子运行取消测试", 2, 0)
	obs := &recordingObserver{}

	type execOut struct {
		out runmodel.ExecutionOutcome
		err error
	}
	resCh := make(chan execOut, 1)
	go func() {
		out, err := ex.Execute(context.Background(), spec, obs)
		resCh <- execOut{out: out, err: err}
	}()

	select {
	case <-readyCh:
	case <-time.After(5 * time.Second):
		t.Fatal("synthetic peer never announced subagents")
	}
	// 等所有 6 条合法 subagent_update + 1 条 rogue 拒绝到达观察者
	deadline := time.Now().Add(3 * time.Second)
	for obs.count(runmodel.EventNativeSubagent) < 7 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}

	id := runmodel.RunIdentity{Task: spec.Task, Run: spec.Run, GrantEpoch: spec.GrantEpoch, Container: "teda-l2-" + string(spec.Run)}
	receipt, stopErr := ex.Stop(context.Background(), id)
	if stopErr != nil || !receipt.Stopped {
		t.Fatalf("Stop = (%+v, %v), want Stopped=true", receipt, stopErr)
	}
	res := <-resCh
	if res.err != nil || res.out.Status != runmodel.StatusStopped {
		t.Fatalf("Execute = (%+v, %v), want StatusStopped", res.out, res.err)
	}

	mu.Lock()
	gotCancel := append([]string(nil), cancelOrder...)
	mu.Unlock()
	// 严格核对取消顺序：仅确认可控且未终止的后代（先深后浅 child-C -> child-B），最后 root-A；
	// 仅观察、撤销能力、已终止、自由文本伪造和外来未公告会话绝不得收到 session/cancel。
	wantCancel := []string{"child-C", "child-B", "root-A"}
	if strings.Join(gotCancel, ",") != strings.Join(wantCancel, ",") {
		t.Fatalf("session/cancel order = %v, want %v", gotCancel, wantCancel)
	}
	if len(res.out.Subagents) != 5 {
		t.Fatalf("outcome subagents = %d, want 5: %+v", len(res.out.Subagents), res.out.Subagents)
	}
	byID := map[string]runmodel.SubagentState{}
	for _, sa := range res.out.Subagents {
		if err := sa.Validate(); err != nil {
			t.Fatalf("outcome subagent invalid: %v (%+v)", err, sa)
		}
		if !sa.BelongsTo(runmodel.RunIdentity{Task: spec.Task, Run: spec.Run, GrantEpoch: spec.GrantEpoch, Container: id.Container, Session: "root-A"}, "goal-1") {
			t.Fatalf("subagent ownership mismatch: %+v", sa)
		}
		if sa.ReconcileState != runmodel.SubagentReconcileTerminated || sa.ContainerState != runmodel.ObservedMissing {
			t.Fatalf("confirmed container teardown must reconcile %s to terminated/missing, got %+v", sa.SessionID, sa)
		}
		byID[sa.SessionID] = sa
	}
	if byID["child-B"].CancelState != runmodel.SubagentCancelRequested || byID["child-B"].CancelAttempts != 1 {
		t.Fatalf("child-B without protocol ack must honestly record requested(1): %+v", byID["child-B"])
	}
	if byID["child-C"].CancelAttempts != 1 || (byID["child-C"].CancelState != runmodel.SubagentCancelRequested && byID["child-C"].CancelState != runmodel.SubagentCancelConfirmed) {
		t.Fatalf("child-C must record cancel attempt: %+v", byID["child-C"])
	}
	if byID["child-obs"].CancelState != runmodel.SubagentCancelSkippedUnsupported || byID["child-obs"].CancelAttempts != 0 {
		t.Fatalf("child-obs must stay skipped_unsupported with 0 attempts: %+v", byID["child-obs"])
	}
	if byID["child-revoked"].CancelState != runmodel.SubagentCancelSkippedUnsupported || byID["child-revoked"].CancelAttempts != 0 {
		t.Fatalf("child-revoked must stay skipped_unsupported with 0 attempts: %+v", byID["child-revoked"])
	}
	if byID["child-done"].CancelState != runmodel.SubagentCancelSkippedTerminated || byID["child-done"].CancelAttempts != 0 {
		t.Fatalf("child-done must stay skipped_terminated with 0 attempts: %+v", byID["child-done"])
	}
	if len(receipt.Subagents) != 5 {
		t.Fatalf("StopReceipt.Subagents = %d, want 5", len(receipt.Subagents))
	}
}

func TestExecutorCancelWithUnconfirmedContainerPreservesUnconfirmedState(t *testing.T) {
	readyCh := make(chan struct{})
	tr := newSyntheticTransport(func(ctx context.Context, in io.Reader, out io.Writer, id runmodel.RunIdentity) {
		sc := bufio.NewScanner(in)
		for sc.Scan() {
			var msg struct {
				ID     any    `json:"id"`
				Method string `json:"method"`
			}
			if json.Unmarshal(sc.Bytes(), &msg) != nil {
				continue
			}
			switch msg.Method {
			case "initialize":
				_ = writeJSONLine(out, map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": map[string]any{"protocolVersion": 1, "agentCapabilities": map[string]any{}}})
			case "session/new":
				_ = writeJSONLine(out, map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": map[string]any{"sessionId": "root-u"}})
			case "session/prompt":
				_ = writeJSONLine(out, update("root-u", subagentUpdate("child-u1", "running", "")))
				_ = writeJSONLine(out, update("root-u", map[string]any{"sessionUpdate": "subagent_update", "sessionId": "child-u2", "state": map[string]any{"state": "running"}}))
				close(readyCh)
			}
		}
	})
	tr.teardownOK = false
	tr.teardownMsg = "container still present after rm -f (status=running)"
	ex := newSyntheticExecutor(t, tr)
	spec := syntheticRunSpec(t, "t-1111111111111111", "r-1111111111111111", "goal-u", "回收未确认测试", 1, 0)
	obs := &recordingObserver{}
	runCtx, runCancel := context.WithCancel(context.Background())
	defer runCancel()

	type resT struct {
		out runmodel.ExecutionOutcome
		err error
	}
	ch := make(chan resT, 1)
	go func() {
		out, err := ex.Execute(runCtx, spec, obs)
		ch <- resT{out, err}
	}()
	<-readyCh
	deadline := time.Now().Add(2 * time.Second)
	for obs.count(runmodel.EventNativeSubagent) < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	runCancel()
	res := <-ch
	if !errors.Is(res.err, ErrCleanupUnconfirmed) {
		t.Fatalf("Execute err = %v, want ErrCleanupUnconfirmed", res.err)
	}
	if len(res.out.Subagents) != 2 {
		t.Fatalf("want 2 unconfirmed subagents, got %+v", res.out.Subagents)
	}
	for _, sa := range res.out.Subagents {
		if sa.ReconcileState != runmodel.SubagentReconcileUnconfirmed || sa.ContainerState != runmodel.ObservedUnknown {
			t.Fatalf("unconfirmed teardown must preserve unconfirmed state: %+v", sa)
		}
	}

	// Reconcile 看到容器仍在运行 -> 保持 unconfirmed + ObservedRunning
	id := runmodel.RunIdentity{Task: spec.Task, Run: spec.Run, GrantEpoch: spec.GrantEpoch, Container: "teda-l2-" + string(spec.Run)}
	tr.mu.Lock()
	tr.reconcileObs[id.Container] = runmodel.Observation{Identity: id, State: runmodel.ObservedRunning, Detail: "running", At: time.Now()}
	tr.mu.Unlock()
	recObs, err := ex.Reconcile(context.Background(), id)
	if err != nil || recObs.State != runmodel.ObservedRunning || len(recObs.Subagents) != 2 {
		t.Fatalf("Reconcile running = (%+v, %v)", recObs, err)
	}
	for _, sa := range recObs.Subagents {
		if sa.ReconcileState != runmodel.SubagentReconcileUnconfirmed || sa.ContainerState != runmodel.ObservedRunning {
			t.Fatalf("running container must keep unconfirmed: %+v", sa)
		}
	}

	// Stop 确认容器最终清理 -> 收敛为 terminated
	receipt, err := ex.Stop(context.Background(), id)
	if err != nil || !receipt.Stopped || len(receipt.Subagents) != 2 {
		t.Fatalf("Stop confirm = (%+v, %v)", receipt, err)
	}
	for _, sa := range receipt.Subagents {
		if sa.ReconcileState != runmodel.SubagentReconcileTerminated {
			t.Fatalf("confirmed stop must reconcile to terminated: %+v", sa)
		}
	}
}

func TestExecutorStopRejectsWrongEpochAndSameNameTaskNeverCrossCancels(t *testing.T) {
	var (
		mu       sync.Mutex
		canceled = map[runmodel.RunID][]string{}
		readyA   = make(chan struct{})
		readyB   = make(chan struct{})
		finishB  = make(chan struct{})
	)
	tr := newSyntheticTransport(func(ctx context.Context, in io.Reader, out io.Writer, id runmodel.RunIdentity) {
		sc := bufio.NewScanner(in)
		rootSess := "root-" + string(id.Run)
		childSess := "child-" + string(id.Run)
		for sc.Scan() {
			var msg struct {
				ID     any            `json:"id"`
				Method string         `json:"method"`
				Params map[string]any `json:"params"`
			}
			if json.Unmarshal(sc.Bytes(), &msg) != nil {
				continue
			}
			switch msg.Method {
			case "initialize":
				_ = writeJSONLine(out, map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": map[string]any{"protocolVersion": 1, "agentCapabilities": map[string]any{}}})
			case "session/new":
				_ = writeJSONLine(out, map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": map[string]any{"sessionId": rootSess}})
			case "session/prompt":
				_ = writeJSONLine(out, update(rootSess, subagentUpdate(childSess, "running", "")))
				if id.Run == "r-aaaa000000000001" {
					close(readyA)
				} else {
					close(readyB)
					go func(promptID any) {
						select {
						case <-finishB:
							_ = writeJSONLine(out, update(rootSess, subagentUpdate(childSess, "idle", "end_turn")))
							_ = writeJSONLine(out, map[string]any{"jsonrpc": "2.0", "id": promptID, "result": map[string]any{"stopReason": "end_turn"}})
						case <-ctx.Done():
						}
					}(msg.ID)
				}
			case "session/cancel":
				sid, _ := msg.Params["sessionId"].(string)
				mu.Lock()
				canceled[id.Run] = append(canceled[id.Run], sid)
				mu.Unlock()
			}
		}
	})

	ex := newSyntheticExecutor(t, tr)
	// 两个完全同名目标的独立任务 A 与 B
	specA := syntheticRunSpec(t, "t-aaaa000000000001", "r-aaaa000000000001", "goal-A", "修复同一个模块", 2, 0)
	specB := syntheticRunSpec(t, "t-bbbb000000000002", "r-bbbb000000000002", "goal-B", "修复同一个模块", 1, 0)
	obsA, obsB := &recordingObserver{}, &recordingObserver{}

	doneA := make(chan runmodel.ExecutionOutcome, 1)
	doneB := make(chan runmodel.ExecutionOutcome, 1)
	go func() { out, _ := ex.Execute(context.Background(), specA, obsA); doneA <- out }()
	go func() { out, _ := ex.Execute(context.Background(), specB, obsB); doneB <- out }()

	<-readyA
	<-readyB
	for obsA.count(runmodel.EventNativeSubagent) < 1 || obsB.count(runmodel.EventNativeSubagent) < 1 {
		time.Sleep(5 * time.Millisecond)
	}

	// 1. 用旧代次（epoch=1 != 2）调用 Stop(taskA) -> 必须被拒绝且不触发任何取消
	staleA := runmodel.RunIdentity{Task: specA.Task, Run: specA.Run, GrantEpoch: 1, Container: "teda-l2-" + string(specA.Run)}
	if rec, err := ex.Stop(context.Background(), staleA); !errors.Is(err, ErrNotOwned) || rec.Stopped || len(rec.Subagents) != 0 {
		t.Fatalf("stale epoch Stop = (%+v, %v), want ErrNotOwned without touching subagents", rec, err)
	}
	// 2. 用正确身份停止 taskA -> 仅取消 taskA 的子运行，绝不触碰同名任务 taskB
	goodA := runmodel.RunIdentity{Task: specA.Task, Run: specA.Run, GrantEpoch: 2, Container: "teda-l2-" + string(specA.Run)}
	if rec, err := ex.Stop(context.Background(), goodA); err != nil || !rec.Stopped {
		t.Fatalf("good Stop(A) = (%+v, %v)", rec, err)
	}
	<-doneA

	// 释放同名任务 B 正常完成
	close(finishB)
	outB := <-doneB
	if outB.Status != runmodel.StatusClaimedComplete {
		t.Fatalf("same-name task B was disrupted by stopping A: %+v", outB)
	}
	mu.Lock()
	gotA := append([]string(nil), canceled[specA.Run]...)
	gotB := append([]string(nil), canceled[specB.Run]...)
	mu.Unlock()
	if strings.Join(gotA, ",") != "child-r-aaaa000000000001,root-r-aaaa000000000001" {
		t.Fatalf("task A cancel list = %v", gotA)
	}
	if len(gotB) != 0 {
		t.Fatalf("same-name task B must receive zero cancels, got %v", gotB)
	}
}

func TestExecutorDeadlineTimeoutInheritsBudgetAndCancelsOwnedDescendants(t *testing.T) {
	var (
		mu          sync.Mutex
		cancelOrder []string
	)
	tr := newSyntheticTransport(func(ctx context.Context, in io.Reader, out io.Writer, id runmodel.RunIdentity) {
		sc := bufio.NewScanner(in)
		for sc.Scan() {
			var msg struct {
				ID     any            `json:"id"`
				Method string         `json:"method"`
				Params map[string]any `json:"params"`
			}
			if json.Unmarshal(sc.Bytes(), &msg) != nil {
				continue
			}
			switch msg.Method {
			case "initialize":
				_ = writeJSONLine(out, map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": map[string]any{"protocolVersion": 1, "agentCapabilities": map[string]any{}}})
			case "session/new":
				_ = writeJSONLine(out, map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": map[string]any{"sessionId": "root-dl"}})
			case "session/prompt":
				_ = writeJSONLine(out, update("root-dl", subagentUpdate("child-dl", "running", "")))
			case "session/cancel":
				sid, _ := msg.Params["sessionId"].(string)
				mu.Lock()
				cancelOrder = append(cancelOrder, sid)
				mu.Unlock()
			}
		}
	})

	ex := newSyntheticExecutor(t, tr)
	spec := syntheticRunSpec(t, "t-2222222222222222", "r-2222222222222222", "goal-dl", "截止超时测试", 1, 180*time.Millisecond)
	obs := &recordingObserver{}
	out, err := ex.Execute(context.Background(), spec, obs)
	if err != nil || out.Status != runmodel.StatusStopped {
		t.Fatalf("deadline Execute = (%+v, %v), want StatusStopped", out, err)
	}
	if len(out.Subagents) != 1 {
		t.Fatalf("want 1 subagent on deadline timeout, got %+v", out.Subagents)
	}
	sa := out.Subagents[0]
	if sa.InheritedDeadlineAt == nil || sa.InheritedBudgetRef != "goal-dl" {
		t.Fatalf("subagent must inherit parent deadline and budget ref: %+v", sa)
	}
	if sa.ReconcileState != runmodel.SubagentReconcileTerminated || sa.CancelAttempts != 1 {
		t.Fatalf("deadline timeout must cancel and reconcile subagent: %+v", sa)
	}
	mu.Lock()
	got := append([]string(nil), cancelOrder...)
	mu.Unlock()
	if strings.Join(got, ",") != "child-dl,root-dl" {
		t.Fatalf("deadline cancel order = %v, want [child-dl root-dl]", got)
	}
}

func TestExecutorCancelSendFailedPreservesUnconfirmedWhenTeardownFails(t *testing.T) {
	readyCh := make(chan struct{})
	breakPipe := make(chan struct{})
	pipeBroken := make(chan struct{})
	tr := newSyntheticTransport(func(ctx context.Context, in io.Reader, out io.Writer, id runmodel.RunIdentity) {
		sc := bufio.NewScanner(in)
		for sc.Scan() {
			var msg struct {
				ID     any    `json:"id"`
				Method string `json:"method"`
			}
			if json.Unmarshal(sc.Bytes(), &msg) != nil {
				continue
			}
			switch msg.Method {
			case "initialize":
				_ = writeJSONLine(out, map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": map[string]any{"protocolVersion": 1, "agentCapabilities": map[string]any{}}})
			case "session/new":
				_ = writeJSONLine(out, map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": map[string]any{"sessionId": "root-sf"}})
			case "session/prompt":
				_ = writeJSONLine(out, update("root-sf", subagentUpdate("child-sf", "running", "")))
				close(readyCh)
				<-breakPipe
				// 仅关闭入站读端（stdin 对端断开），保持 stdout 打开直到 ctx 结束，确定性触发 session/cancel 写入失败。
				if closer, ok := in.(io.Closer); ok {
					_ = closer.Close()
				}
				close(pipeBroken)
				<-ctx.Done()
				return
			}
		}
	})
	tr.teardownOK = false
	tr.teardownMsg = "container teardown unconfirmed after pipe closed"
	ex := newSyntheticExecutor(t, tr)
	spec := syntheticRunSpec(t, "t-3333333333333333", "r-3333333333333333", "goal-sf", "发送取消失败测试", 1, 0)
	obs := &recordingObserver{}

	runCtx, runCancel := context.WithCancel(context.Background())
	defer runCancel()
	type resT struct {
		out runmodel.ExecutionOutcome
		err error
	}
	ch := make(chan resT, 1)
	go func() {
		out, err := ex.Execute(runCtx, spec, obs)
		ch <- resT{out, err}
	}()
	<-readyCh
	deadline := time.Now().Add(2 * time.Second)
	for obs.count(runmodel.EventNativeSubagent) < 1 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	close(breakPipe)
	<-pipeBroken
	runCancel()
	res := <-ch
	if !errors.Is(res.err, ErrCleanupUnconfirmed) {
		t.Fatalf("Execute err = %v, want ErrCleanupUnconfirmed", res.err)
	}
	if len(res.out.Subagents) != 1 {
		t.Fatalf("want 1 subagent, got %+v", res.out.Subagents)
	}
	sa := res.out.Subagents[0]
	if sa.ReconcileState != runmodel.SubagentReconcileUnconfirmed || sa.CancelState != runmodel.SubagentCancelSendFailed || sa.CancelAttempts != 1 {
		t.Fatalf("failed cancel + unconfirmed teardown must preserve send_failed & unconfirmed: %+v", sa)
	}
}
