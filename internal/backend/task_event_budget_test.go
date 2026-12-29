package backend

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"teda/internal/runmodel"
	"teda/internal/taskruntime"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

type eventBurstStack struct {
	fakeStack
	mu         sync.Mutex
	burstCount int
	payloadLen int
	execCalls  atomic.Int32
	onRun      func(ctx context.Context, spec runmodel.RunSpec, obs runmodel.Observer) error
}

func (s *eventBurstStack) Execute(ctx context.Context, spec runmodel.RunSpec, obs runmodel.Observer) (runmodel.ExecutionOutcome, error) {
	s.execCalls.Add(1)
	id := runmodel.RunIdentity{Task: spec.Task, Run: spec.Run, GrantEpoch: spec.GrantEpoch, Container: "fake-" + string(spec.Run)}
	out := runmodel.ExecutionOutcome{Identity: id, Status: runmodel.StatusClaimedComplete, EndReason: "end_turn"}
	if s.onRun != nil {
		if err := s.onRun(ctx, spec, obs); err != nil {
			out.Status, out.EndReason = runmodel.StatusStopped, "observer"
			return out, nil
		}
		return out, nil
	}
	s.mu.Lock()
	count := s.burstCount
	padLen := s.payloadLen
	s.mu.Unlock()
	pad := strings.Repeat("b", padLen)
	for i := 1; i <= count; i++ {
		if err := obs.Emit(runmodel.ProgressEvent{
			Run:  spec.Run,
			Kind: runmodel.EventAssistantText,
			Text: fmt.Sprintf("ev-%05d-%s", i, pad),
		}); err != nil {
			out.Status, out.EndReason = runmodel.StatusStopped, "observer"
			return out, nil
		}
	}
	return out, nil
}

func newEventBudgetTaskServer(t *testing.T, stack *eventBurstStack, rtEventBudget, cfgEventBudget int) (*uiclient.Client, *Service, string, string) {
	t.Helper()
	root := t.TempDir()
	state := filepath.Join(root, "state")
	source := filepath.Join(root, "project")
	checks := filepath.Join(root, "checks")
	notes := filepath.Join(root, "notes")
	for _, dir := range []string{state, source, checks, notes} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	rt, err := taskruntime.New(taskruntime.Config{
		Dir:               state,
		Executor:          stack,
		Preparer:          stack,
		Verifier:          stack,
		EventBudget:       rtEventBudget,
		PermissionTimeout: 5 * time.Second,
		StopGrace:         2 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Close(context.Background()) })
	verifier := runmodel.VerifierProfile{
		Ref: "stock", Argv: []string{"node", "/checks/check.js"}, ReadRoot: checks,
		AllowedPaths: []string{"stock.js"}, Digest: "verifier-digest",
	}
	svc, err := New(Config{
		Workspace: source,
		Token:     "token-0123456789",
		Tasks: &TasksConfig{
			Runtime: rt, Artifacts: fakeArtifacts{&stack.fakeStack},
			Profiles: []TaskProfile{{
				Ref: "fake-agent", Label: "Fake", Agent: "fake", Model: "fake-model", NetworkMode: "none",
				Runtime:   runmodel.RuntimeProfile{Ref: "fake-agent", Digest: "profile-digest", Image: "a@sha256:x", Argv: []string{"true"}, Model: "fake-model"},
				Available: true,
			}},
			Workspaces: []TaskWorkspace{{
				Ref: "demo", Label: "演示工程", Root: source,
				ReadOnly: []TaskReadRoot{{Ref: "notes", Label: "说明", Path: notes}},
			}},
			Verifiers:   []TaskVerifier{{Ref: "stock", Label: "库存验收", Profile: verifier}},
			EventBudget: cfgEventBudget,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(svc.Handler(HandlerOptions{}))
	t.Cleanup(server.Close)
	t.Cleanup(svc.Close)
	client, err := uiclient.New(uiclient.Config{URL: server.URL, Token: "token-0123456789", InstanceID: svc.InstanceID()})
	if err != nil {
		t.Fatal(err)
	}
	testInstance = svc.InstanceID()
	return client, svc, state, root
}

func TestTaskEventsExposeDispatchAndToolReceipts(t *testing.T) {
	stack := &eventBurstStack{fakeStack: fakeStack{verdict: runmodel.VerdictVerified}}
	stack.onRun = func(_ context.Context, spec runmodel.RunSpec, obs runmodel.Observer) error {
		tool := runmodel.NewToolReceipt(spec, "execute", "synthetic-native-session", "synthetic-native-tool")
		if err := obs.Emit(runmodel.ProgressEvent{Run: spec.Run, Kind: runmodel.EventRunStarted,
			Dispatch: &runmodel.DispatchReceipt{ID: tool.Dispatch, Status: runmodel.DispatchAccepted}}); err != nil {
			return err
		}
		for _, status := range []runmodel.ToolStatus{runmodel.ToolStarted, runmodel.ToolCompleted} {
			event := runmodel.EventCommandStarted
			if status == runmodel.ToolCompleted {
				event = runmodel.EventCommandFinished
			}
			rec := tool
			rec.Status = status
			if err := obs.Emit(runmodel.ProgressEvent{Run: spec.Run, Kind: event, Tool: &rec}); err != nil {
				return err
			}
		}
		return obs.Emit(runmodel.ProgressEvent{Run: spec.Run, Kind: runmodel.EventRunEnded,
			Dispatch: &runmodel.DispatchReceipt{ID: tool.Dispatch, Status: runmodel.DispatchReported}})
	}
	client, _, _, _ := newEventBudgetTaskServer(t, stack, 0, 0)
	sub := callOK[uiprotocol.TaskDetailOut](t, client, uiprotocol.FuncTasksSubmit, taskSubmitArgs("receipt-command", "核对工具回执"))
	done := waitStage(t, client, sub.TaskID, "succeeded", "failed", "verification_failed")
	if done.Stage != "succeeded" || len(done.Runs) != 1 || done.Runs[0].DispatchStatus != "reported" || done.Runs[0].Command != "receipt-command" {
		t.Fatalf("task details = %+v", done)
	}
	page := callOK[uiprotocol.TasksEventsOut](t, client, uiprotocol.FuncTasksEvents, uiprotocol.TasksEventsArgs{TaskID: sub.TaskID})
	var tools []uiprotocol.TaskToolReceiptOut
	for _, event := range page.Events {
		if event.Tool != nil {
			tools = append(tools, *event.Tool)
		}
	}
	if len(tools) != 2 || tools[0].Call == "" || tools[0].Call != tools[1].Call || tools[0].Dispatch != done.Runs[0].Dispatch ||
		tools[0].Status != "started" || tools[1].Status != "completed" {
		t.Fatalf("tool receipts = %+v", tools)
	}
	encoded, err := json.Marshal(page)
	if err != nil || strings.Contains(string(encoded), "synthetic-native") || stack.execCalls.Load() != 1 {
		t.Fatalf("receipt query exposed a native ID or reexecuted the run: %v, %s", err, encoded)
	}
}
