package governance

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

func TestWatchLifecyclePoll(t *testing.T) {
	var mode atomic.Int32
	var feedbackReads, observationReads atomic.Int32
	var switched atomic.Bool
	activated := time.Now().UTC().Add(-time.Hour)
	binding := strings.Repeat("a", 64)
	serve := func(w http.ResponseWriter, req *http.Request) {
		var call uiprotocol.Request
		var args uiprotocol.ObservationListArgs
		if json.NewDecoder(req.Body).Decode(&call) != nil || json.Unmarshal(call.FuncArgs, &args) != nil {
			t.Error("invalid request")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		instance := "backend-1"
		if switched.Load() {
			instance = "backend-2"
		}
		base := uiprotocol.Base{RequestID: args.RequestID, APIVersion: uiprotocol.APIVersion, InstanceID: instance}
		w.Header().Set("Content-Type", "application/json")
		if call.FuncName == uiprotocol.FuncTasksList {
			project := binding
			if mode.Load() == 4 {
				project = strings.Repeat("b", 64)
			}
			_ = json.NewEncoder(w).Encode(uiprotocol.TasksListOut{Base: base, WorkspaceRef: "project", ProjectBinding: project})
			return
		}
		if call.FuncName != uiprotocol.FuncObservationList || args.WorkspaceID != "workspace" || args.ProjectBinding != binding ||
			args.WorkspaceRef != "project" || args.ExpectedBackendInstanceID != instance || args.Limit != lifecyclePageSize {
			t.Errorf("unexpected observation request: %+v", args)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		observationReads.Add(1)
		page := uiprotocol.ObservationListOut{Base: base, WorkspaceID: args.WorkspaceID, WorkspaceRef: args.WorkspaceRef,
			ProjectBinding: binding, Source: args.Source, Events: []uiprotocol.ObservationEvent{}}
		switch args.Source {
		case uiprotocol.ObservationTaskRuntime:
			event := uiprotocol.ObservationEvent{OccurredAt: activated.Add(time.Minute), TaskID: "t-1", State: "running", Revision: 1}
			if args.Snapshot {
				event.Action, event.WaitingApproval = "observed", true
				page.ThroughSeq, page.NextSeq, page.Events = 4, 4, append(page.Events, event)
			} else if args.Cursor == "opaque-signed-cursor" {
				if args.AfterSeq != 0 || args.ThroughSeq != nil {
					t.Error("sent numeric bounds together with the signed cursor")
				}
				event.Seq, event.Action, event.State, event.Revision = 4, "verifying", "verifying", 2
				page.ThroughSeq, page.NextSeq, page.Events = 4, 4, append(page.Events, event)
			} else if args.AfterSeq == 0 {
				old := event
				old.OccurredAt, old.Seq, old.Action = activated.Add(-time.Minute), 1, "created"
				event.Seq, event.Action = 3, "executing"
				page.ThroughSeq, page.NextSeq, page.HasMore, page.NextCursor = 4, 3, true, "opaque-signed-cursor"
				page.Events = append(page.Events, old, event)
			} else {
				if args.AfterSeq != 4 {
					t.Errorf("did not resume from persisted sequence: %+v", args)
				}
				page.ThroughSeq, page.NextSeq = 4, 4
				if m := mode.Load(); m >= 2 && m <= 3 {
					event.Seq, event.Action, event.Reason = 5, "blocked", "secret-text-must-not-persist"
					if m == 3 {
						event.Seq, event.Reason = 4, "sop_blocked"
					}
					page.ThroughSeq, page.NextSeq, page.Events = 5, 5, append(page.Events, event)
				}
			}
		case uiprotocol.ObservationGoalbook:
			if mode.Load() >= 2 {
				w.WriteHeader(http.StatusForbidden)
				_ = json.NewEncoder(w).Encode(uiprotocol.ErrorResponse{APIVersion: base.APIVersion,
					RequestID: base.RequestID, InstanceID: base.InstanceID, Error: uiprotocol.Problem{Code: uiprotocol.CodeAccessDenied}})
				return
			}
			page.ThroughSeq, page.NextSeq = 2, 2
			if args.AfterSeq == 0 {
				page.HistoryGap = true
				page.Events = append(page.Events, uiprotocol.ObservationEvent{Seq: 2, OccurredAt: activated.Add(time.Minute),
					GoalID: "g-1", Revision: 2, Action: "approval_changed", State: "active", ApprovalID: "approval-1", ApprovalDecision: "approved"})
			}
		case uiprotocol.ObservationFeedback:
			feedbackReads.Add(1)
			page.SourceBinding = strings.Repeat("c", 128)
			page.ThroughSeq, page.NextSeq = 1, 1
			if args.AfterSeq == 0 {
				page.Events = append(page.Events, uiprotocol.ObservationEvent{Seq: 1, OccurredAt: activated.Add(time.Minute),
					TaskID: "t-1", Action: "ask", State: "sent"})
			}
		}
		_ = json.NewEncoder(w).Encode(page)
	}
	server := httptest.NewServer(http.HandlerFunc(serve))
	defer server.Close()
	dir := filepath.Join(t.TempDir(), "watch")
	store, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	model := Model{}
	cfg := WatchConfig{WatchScope: WatchScope{Workspace: "workspace", Project: "project", Model: model.Binding()},
		Timeout: time.Second, MaxCalls: 2, ObserveFeedback: true}
	if err := store.saveWatch(&WatchStatus{Scope: cfg.WatchScope, ActivatedAt: activated, ScannedThrough: activated,
		Tasks: map[string]*WatchTask{}, Batches: map[string]*WatchBatch{}}); err != nil {
		t.Fatal(err)
	}
	reader := func(instance string) Reader {
		t.Helper()
		client, err := uiclient.New(uiclient.Config{URL: server.URL, Token: "fixture", InstanceID: instance})
		if err != nil {
			t.Fatal(err)
		}
		return Reader{Client: client, Workspace: cfg.Workspace, Instance: instance}
	}
	poll := func(store Store, r Reader) *WatchStatus {
		t.Helper()
		state, err := store.Poll(context.Background(), r, cfg, model, nil)
		if err != nil {
			t.Fatal(err)
		}
		if state.ModelCalls != 0 || len(state.Tasks) != 0 {
			t.Fatalf("in-flight observation reached billing/governance: %+v", state)
		}
		return state
	}
	first := poll(store, reader("backend-1"))
	task := first.Lifecycle[uiprotocol.ObservationTaskRuntime]
	goal := first.Lifecycle[uiprotocol.ObservationGoalbook]
	if task.State != "current" || task.AfterSeq != 4 || len(task.Baseline) != 1 || len(task.Recent) != 2 ||
		task.Recent[0].Seq != 3 || task.Summary["waiting"].TaskID != "t-1" || task.Summary["verification"].Seq != 4 ||
		goal.State != "incomplete" || len(goal.Recent) != 1 || goal.Summary["decision"].ApprovalDecision != "approved" || feedbackReads.Load() != 1 {
		t.Fatalf("unexpected activation state: task=%+v goal=%+v", task, goal)
	}
	switched.Store(true)
	cfg.ObserveFeedback = false
	reopened, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	restarted := reader("backend-2")
	var parallel sync.WaitGroup
	for range 2 {
		parallel.Go(func() {
			_, err := reopened.Poll(context.Background(), restarted, cfg, model, nil)
			if err != nil {
				t.Error(err)
			}
		})
	}
	parallel.Wait()
	for _, invalid := range []int32{2, 3} {
		mode.Store(invalid)
		next := poll(reopened, restarted)
		task := next.Lifecycle[uiprotocol.ObservationTaskRuntime]
		goal := next.Lifecycle[uiprotocol.ObservationGoalbook]
		feedback := next.Lifecycle[uiprotocol.ObservationFeedback]
		if task.State != "invalid_page" || task.AfterSeq != 4 || len(task.Recent) != 2 ||
			goal.State != "not_authorized" || len(goal.Recent) != 1 ||
			feedback.State != "not_authorized" || len(feedback.Recent) != 1 || feedbackReads.Load() != 1 {
			t.Fatalf("unexpected invalid/denied state (mode %d): %+v", invalid, next.Lifecycle)
		}
	}
	mode.Store(4)
	before := observationReads.Load()
	if _, err := reopened.Poll(context.Background(), restarted, cfg, model, nil); err == nil || observationReads.Load() != before {
		t.Fatal("changed project binding allowed observation")
	}
	raw, err := os.ReadFile(filepath.Join(dir, watchFile))
	if err != nil || strings.Contains(string(raw), "secret-text") || strings.Contains(string(raw), "opaque-signed-cursor") {
		t.Fatalf("unexpected private file contents: %v", err)
	}
	final, err := reopened.WatchStatus()
	if err != nil || final.Lifecycle[uiprotocol.ObservationTaskRuntime].State != "scope_unverified" ||
		len(final.Lifecycle[uiprotocol.ObservationTaskRuntime].Recent) != 2 {
		t.Fatalf("binding change lost verified history: %+v (%v)", final, err)
	}
}

func TestWatchLifecycleFixedWindowAcrossPolls(t *testing.T) {
	const high = 6
	var requests []uiprotocol.ObservationListArgs
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var call uiprotocol.Request
		var args uiprotocol.ObservationListArgs
		if json.NewDecoder(r.Body).Decode(&call) != nil || json.Unmarshal(call.FuncArgs, &args) != nil {
			t.Error("invalid request")
			return
		}
		requests = append(requests, args)
		seq := uint64(len(requests))
		page := uiprotocol.ObservationListOut{
			Base:        uiprotocol.Base{APIVersion: uiprotocol.APIVersion, InstanceID: "backend", RequestID: args.RequestID},
			WorkspaceID: "workspace", WorkspaceRef: "project", ProjectBinding: "binding", Source: args.Source,
			NextSeq: seq, ThroughSeq: high, HasMore: seq < high,
			Events: []uiprotocol.ObservationEvent{{
				Seq: seq, GoalID: "goal", Revision: seq, Action: "goal_changed", State: "active", OccurredAt: time.Now().UTC(),
			}},
		}
		if page.HasMore {
			page.NextCursor = strings.Repeat("x", int(seq))
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(page)
	}))
	defer server.Close()
	client, err := uiclient.New(uiclient.Config{URL: server.URL, Token: "fixture", InstanceID: "backend"})
	if err != nil {
		t.Fatal(err)
	}
	r := Reader{Client: client, Workspace: "workspace", Instance: "backend"}
	status := &WatchStatus{Scope: WatchScope{Project: "project"}, ProjectBinding: "binding", ActivatedAt: time.Now().Add(-time.Minute)}
	var state WatchLifecycle
	source := uiprotocol.ObservationGoalbook
	if outcome := scanLifecycle(context.Background(), r, status, source, &state); outcome != "paging" || state.AfterSeq != lifecyclePageBudget ||
		state.ThroughSeq == nil || *state.ThroughSeq != high {
		t.Fatalf("did not save an unfinished window: %s %+v", outcome, state)
	}
	raw, err := json.Marshal(&state)
	if err != nil {
		t.Fatal(err)
	}
	var resumed WatchLifecycle
	if err := json.Unmarshal(raw, &resumed); err != nil {
		t.Fatal(err)
	}
	if outcome := scanLifecycle(context.Background(), r, status, source, &resumed); outcome != "current" ||
		resumed.AfterSeq != high || resumed.ThroughSeq != nil || len(resumed.Recent) != high {
		t.Fatalf("did not finish the saved window: %s %+v", outcome, resumed)
	}
	req := requests[lifecyclePageBudget]
	if req.Cursor != "" || req.AfterSeq != lifecyclePageBudget || req.ThroughSeq == nil || *req.ThroughSeq != high {
		t.Fatalf("did not resume with the previous immutable upper bound: %+v", req)
	}
}

func TestWatchLifecycleGapRequiresEvidence(t *testing.T) {
	args := uiprotocol.ObservationListArgs{AfterSeq: 7}
	page := uiprotocol.ObservationListOut{HasMore: true, NextSeq: 10, ThroughSeq: 11}
	if validLifecycleRange(args, page) {
		t.Fatal("accepted unexplained missing events")
	}
	page.HistoryGap = true
	if !validLifecycleRange(args, page) {
		t.Fatal("could not advance beyond an explicitly reported history gap")
	}
	page.NextSeq = args.AfterSeq
	if validLifecycleRange(args, page) {
		t.Fatal("gap allowed a cursor without progress")
	}
}

func TestWatchLifecycleResynchronizesOnlyVerifiedScope(t *testing.T) {
	for _, source := range []uiprotocol.ObservationSource{uiprotocol.ObservationTaskRuntime, uiprotocol.ObservationGoalbook} {
		t.Run(string(source), func(t *testing.T) {
			now := time.Now().UTC()
			old := uiprotocol.ObservationEvent{Seq: 10, OccurredAt: now.Add(2 * time.Minute), Action: "executing",
				TaskID: "t-old", State: "running", Revision: 10}
			resetEvent := uiprotocol.ObservationEvent{Seq: 1, OccurredAt: now, Action: "executing", TaskID: "t-old",
				State: "running", Revision: 1}
			newEvent := resetEvent
			newEvent.Seq, newEvent.Revision, newEvent.OccurredAt = 3, 2, now.Add(time.Minute)
			if source == uiprotocol.ObservationGoalbook {
				old.Action, old.TaskID, old.GoalID, old.State = "run_changed", "", "goal-old", "active"
				resetEvent.Action, resetEvent.TaskID, resetEvent.GoalID, resetEvent.State = "run_changed", "", "goal-old", "active"
				newEvent.Action, newEvent.TaskID, newEvent.GoalID, newEvent.State = "run_changed", "", "goal-old", "active"
			}
			var calls atomic.Int32
			var foreign atomic.Bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
				var call uiprotocol.Request
				var args uiprotocol.ObservationListArgs
				if json.NewDecoder(request.Body).Decode(&call) != nil || json.Unmarshal(call.FuncArgs, &args) != nil {
					t.Error("invalid observation request")
					return
				}
				calls.Add(1)
				base := uiprotocol.Base{APIVersion: uiprotocol.APIVersion, InstanceID: "instance", RequestID: args.RequestID}
				w.Header().Set("Content-Type", "application/json")
				if args.AfterSeq == 10 {
					w.WriteHeader(http.StatusConflict)
					_ = json.NewEncoder(w).Encode(uiprotocol.ErrorResponse{APIVersion: base.APIVersion, RequestID: base.RequestID,
						InstanceID: base.InstanceID, Error: uiprotocol.Problem{Code: uiprotocol.CodeCursorStale}})
					return
				}
				page := uiprotocol.ObservationListOut{Base: base, Source: args.Source, WorkspaceID: "workspace",
					WorkspaceRef: "project", ProjectBinding: "binding"}
				if foreign.Load() {
					page.ProjectBinding = "foreign"
				}
				switch {
				case args.Snapshot:
					page.NextSeq, page.ThroughSeq = 2, 2
					page.Events = []uiprotocol.ObservationEvent{{OccurredAt: now, TaskID: "t-recovered",
						Action: "observed", State: "starting", Revision: 1, WaitingApproval: true}}
				case args.AfterSeq == 0:
					page.NextSeq, page.ThroughSeq, page.HasMore, page.NextCursor = 1, 2, true, "next"
					page.Events = []uiprotocol.ObservationEvent{resetEvent}
				case args.AfterSeq == 2:
					page.NextSeq, page.ThroughSeq, page.Events = 3, 3, []uiprotocol.ObservationEvent{newEvent}
				default:
					t.Errorf("unexpected resume request: %+v", args)
				}
				_ = json.NewEncoder(w).Encode(page)
			}))
			defer server.Close()
			client, err := uiclient.New(uiclient.Config{URL: server.URL, Token: "fixture", InstanceID: "instance"})
			if err != nil {
				t.Fatal(err)
			}
			r := Reader{Client: client, Workspace: "workspace", Instance: "instance"}
			status := &WatchStatus{ActivatedAt: now.Add(-2 * time.Minute), Scope: WatchScope{Project: "project"}, ProjectBinding: "binding"}
			through := uint64(11)
			state := &WatchLifecycle{AfterSeq: 10, ThroughSeq: &through, SnapshotReady: true, SnapshotThrough: 10, Recent: []uiprotocol.ObservationEvent{old}}
			summarizeLifecycle(state, old)
			foreign.Store(true)
			if outcome := scanLifecycle(context.Background(), r, status, source, state); outcome != "scope_unverified" || state.AfterSeq != 10 {
				t.Fatalf("foreign scope changed watermark: %s %+v", outcome, state)
			}
			foreign.Store(false)
			if outcome := scanLifecycle(context.Background(), r, status, source, state); outcome != "incomplete" ||
				state.AfterSeq != 2 || state.ThroughSeq != nil || !state.HistoryGap || len(state.Recent) != 1 || state.Recent[0].Seq != 10 {
				t.Fatalf("resynchronization lost evidence or replayed history: %s %+v", outcome, state)
			}
			if source == uiprotocol.ObservationTaskRuntime && (len(state.RecoveryBaseline) != 1 || state.RecoveryBaseline[0].TaskID != "t-recovered" || state.SnapshotThrough != 10 || state.RecoveryThrough != 2) {
				t.Fatalf("in-flight replacement task missing: %+v", state)
			}
			if state.Summary["execution"].Seq != 10 {
				t.Fatalf("recovery erased the prior execution summary: %+v", state)
			}
			saved, err := json.Marshal(state)
			if err != nil {
				t.Fatal(err)
			}
			state = &WatchLifecycle{}
			if err := json.Unmarshal(saved, state); err != nil {
				t.Fatal(err)
			}
			if outcome := scanLifecycle(context.Background(), r, status, source, state); outcome != "incomplete" ||
				len(state.Recent) != 2 || state.Recent[0].Seq != 10 || state.Recent[1].Seq != 3 ||
				state.Summary["execution"].Seq != 3 || calls.Load() != 5 {
				t.Fatalf("new facts did not continue from replacement watermark: %s %+v (%d requests)", outcome, state, calls.Load())
			}
		})
	}
}

func TestWatchLifecycleDistinguishesTimeoutAndScope(t *testing.T) {
	for _, tt := range []struct {
		err  error
		want string
	}{
		{context.DeadlineExceeded, "read_timeout"},
		{&uiclient.Error{Code: uiclient.CodeTimeout}, "read_timeout"},
		{&uiclient.Error{Code: uiclient.CodeTransport}, "read_failed"},
		{&uiclient.Error{Code: uiprotocol.CodeRegistrationChanged}, "scope_unverified"},
		{errWatchProjectScope, "scope_unverified"},
	} {
		if got := lifecycleCompletionFailure(tt.err); got != tt.want {
			t.Errorf("%v classified as %q, want %q", tt.err, got, tt.want)
		}
	}
}
