package backend

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"teda/internal/governance"
	"teda/internal/l3model"
	"teda/internal/roleprompt"
	"teda/internal/runmodel"
	"teda/internal/taskruntime"
	"teda/internal/uiprotocol"
	"teda/internal/verification"
)

type deviationWatch struct {
	t      *testing.T
	dir    string
	store  governance.Store
	reader governance.Reader
	cfg    governance.WatchConfig
	model  governance.Model
}

func newDeviationWatch(t *testing.T, b *codingTaskBackend, counterexample string, wrongRef bool) *deviationWatch {
	t.Helper()
	prompts, err := filepath.Abs("../../runtime/prompts")
	if err != nil {
		t.Fatal(err)
	}
	modelServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct{ Messages []l3model.Message }
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil || len(request.Messages) != 2 {
			t.Error("invalid isolated model request")
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		system, payload := request.Messages[0].Content, request.Messages[1].Content
		if strings.Contains(payload, "PRIVATE-") || strings.Contains(payload, b.svc.boardWorkspaceID()) || strings.Contains(payload, "fixture-key") {
			t.Error("governance model received private source data")
		}
		var input struct {
			Evidence []governance.Evidence
			Reports  []governance.Assessment
		}
		if err := json.Unmarshal([]byte(payload), &input); err != nil || len(input.Evidence) != 2 || !input.Evidence[1].Control {
			t.Errorf("missing positive control in authorized evidence: %v", err)
			http.Error(w, "invalid evidence", http.StatusBadRequest)
			return
		}
		e := input.Evidence[0]
		reply := map[string]any{"status": "ok", "summary": "核对同一工程的失败运行与通过对照", "evidence": []string{e.Ref, input.Evidence[1].Ref}}
		title, _, _ := strings.Cut(system, "\n")
		switch strings.TrimSpace(title) {
		case "# L3 诊断":
			if e.ObservedDeviation == nil {
				reply = map[string]any{"status": "unknown", "summary": "缺少直接证据"}
				break
			}
			deviation := governance.Deviation{Task: e.Ref, Step: e.ObservedDeviation.Step, Counterexample: counterexample}
			if wrongRef {
				deviation.Step, deviation.EventSeq = "", e.Events[0].Seq
			}
			reply["first_deviation"] = deviation
		case "# L3 改进顾问":
			if len(input.Reports) != 3 || input.Reports[2].Deviation == nil {
				t.Error("advisor did not receive the accepted diagnosis")
			}
			reply["scope"] = "限定为本工程同版受信入口"
			reply["risk"] = "修订可能影响现有通过样本"
			reply["validation"] = counterexample
			reply["rollback"] = "恢复原登记，按相同对照复验"
		case "# L5 异步治理", "# L4 路由与跨域编排":
		default:
			t.Errorf("unexpected governance model role: %s", system)
		}
		raw, err := json.Marshal(reply)
		if err != nil {
			t.Error(err)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{
			"message": map[string]string{"content": string(raw)}, "finish_reason": "stop",
		}}})
	}))
	t.Cleanup(modelServer.Close)
	dir := filepath.Join(t.TempDir(), "watch")
	store, err := governance.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	m := governance.Model{Config: l3model.ModelConfig{BaseURL: modelServer.URL, Model: "e02-isolated", APIKey: "fixture-key"}}
	ws := b.svc.boardWorkspaceID()
	watch := &deviationWatch{t: t, dir: dir, store: store, model: m, reader: governance.Reader{Client: b.cli, Workspace: ws, Instance: b.svc.InstanceID()},
		cfg: governance.WatchConfig{
			WatchScope: governance.WatchScope{Workspace: ws, Project: "ws-main", Target: roleprompt.CodingExecute, PromptDir: prompts, Model: m.Binding()},
			MaxCalls:   4, BatchSize: 2, BatchWait: time.Minute, Timeout: 5 * time.Second,
		}}
	if err := watch.cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	if status := watch.poll(); len(status.Tasks) != 0 || status.ModelCalls != 0 {
		t.Fatalf("watch observed historical completions: %+v", status)
	}
	return watch
}

func (w *deviationWatch) poll() *governance.WatchStatus {
	w.t.Helper()
	status, err := w.store.Poll(w.t.Context(), w.reader, w.cfg, w.model, nil)
	if err != nil {
		w.t.Fatal(err)
	}
	return status
}

func (w *deviationWatch) check(incident, control uiprotocol.TaskDetailOut, kind, step string, accepted bool) {
	w.t.Helper()
	status := w.poll()
	if len(status.Batches) != 1 {
		w.t.Fatalf("watch did not group the incident and control: %+v", status)
	}
	for id := range status.Batches {
		job, err := w.store.Read(id)
		if err != nil {
			w.t.Fatal(err)
		}
		if len(job.Sources) != 2 || job.Sources[0].TaskID != incident.TaskID || job.Sources[0].Run != incident.Runs[0].Run ||
			job.Sources[1].TaskID != control.TaskID || job.Sources[1].Run != control.Runs[0].Run {
			w.t.Fatalf("diagnosis references different run receipts: %+v", job.Sources)
		}
		if job.Approval != nil || job.Proposal != "" || job.Candidate != "" {
			w.t.Fatalf("observation unexpectedly armed or executed a proposal: %+v", job.Public())
		}
		if len(job.Evidence) != 2 || job.Evidence[0].ObservedDeviation == nil || job.Evidence[1].ObservedDeviation != nil {
			w.t.Fatalf("watch could not separate the changed input and control: %+v", job.Evidence)
		}
		observation := job.Evidence[0].ObservedDeviation
		ix := slices.IndexFunc(job.Evidence[0].Steps, func(s governance.Step) bool { return s.Ref == observation.Step })
		if observation.Kind != kind || ix < 0 || job.Evidence[0].Steps[ix].Stage != step {
			w.t.Fatalf("first observed deviation was %v with steps %v, want %s/%s", observation, job.Evidence[0].Steps, kind, step)
		}
		if !accepted {
			if job.State != governance.Unknown || len(job.Reports) != 2 {
				w.t.Fatalf("model's unrelated event attribution was accepted: %+v", job.Public())
			}
			return
		}
		if job.State != governance.Observed || len(job.Reports) != 4 || status.ModelCalls != 4 {
			w.t.Fatalf("diagnostic and advisory reports missing: %+v", job.Public())
		}
		roles := []string{"l5", "l4-route", "l3-debug", "l3-adviser"}
		for i, report := range job.Reports {
			if report.Role != roles[i] {
				w.t.Fatalf("unexpected role sequence: %+v", job.Reports)
			}
		}
		debug, adviser := job.Reports[2], job.Reports[3]
		if debug.Deviation == nil || debug.Deviation.Kind != kind || debug.Deviation.Step != observation.Step ||
			debug.Deviation.Responsibility != observation.Responsibility || debug.Deviation.Counterexample == "" ||
			adviser.Scope == "" || adviser.Risk == "" || adviser.Validation == "" || adviser.Rollback == "" {
			w.t.Fatalf("diagnosis and scoped advice lost required evidence: %+v", job.Reports)
		}
	}
}

type staleGrantExecutor struct {
	*syntheticCodingExecutor
}

func (e staleGrantExecutor) Execute(ctx context.Context, spec runmodel.RunSpec, obs runmodel.Observer) (runmodel.ExecutionOutcome, error) {
	result, err := e.syntheticCodingExecutor.Execute(ctx, spec, obs)
	if strings.Contains(spec.Spec.Goal, "PRIVATE-old-grant") {
		result.Identity.GrantEpoch--
	}
	return result, err
}

func submitDeviationTask(t *testing.T, b *codingTaskBackend, title string, want taskruntime.Stage) uiprotocol.TaskDetailOut {
	t.Helper()
	_, g := createCodingBoardGoal(t, b.svc, title, title+" 修复库存边界")
	id := submitBoundCoding(t, b.cli, b.svc, g, "submit-"+title)
	approveCodingPermission(t, b.cli, b.svc, id, "approve-"+title, waitOpenCodingPermission(t, b.svc, id))
	return waitCodingTaskState(t, b.cli, id, func(d uiprotocol.TaskDetailOut) bool { return d.Stage == string(want) })
}

func TestT147ExecutionReceiptAndSkippedCheckFirstDeviation(t *testing.T) {
	for _, name := range []string{"old-grant", "skipped-check"} {
		t.Run(name, func(t *testing.T) {
			env := newCodingTaskEnv(t, watchTestExecute)
			env.cfg.WorkspaceID = "e02-" + name
			env.cfg.Tasks.Workspaces[0].VerifierRefs = []string{"v-coding"}
			configureWatchVerifier(t, env)
			var executor runmodel.Executor = env.exec
			var verifier runmodel.Verifier = env.verify
			var flag string
			kind, step, counterexample := "execution_identity_mismatch", "implement", "只恢复当前授权代次，比较冻结前的执行回执"
			if name == "old-grant" {
				executor = staleGrantExecutor{env.exec}
			} else {
				kind, step, counterexample = "required_check_skipped", "behavior", "恢复受信检查入口，对同一类型候选重复检查"
				flag = filepath.Join(t.TempDir(), "skip")
				shell := makeBackendDeliveryFakeDocker(t, "main.go", "n < 5", "", "", "")
				wrapper := filepath.Join(t.TempDir(), "check")
				// The synthetic runner faults only for the fixed candidate, so the baseline still supplies a real red check.
				code := "#!/bin/sh\nfor arg in \"$@\"; do\n case \"$arg\" in *:/candidate:ro) candidate=${arg%:/candidate:ro};; esac\ndone\n" +
					"if [ -f '" + flag + "' ] && [ -n \"$candidate\" ] && grep -F -q 'n < 5' \"$candidate/main.go\"; then exit 125; fi\nexec '" + shell + "' \"$@\"\n"
				if err := os.WriteFile(wrapper, []byte(code), 0o700); err != nil {
					t.Fatal(err)
				}
				store, err := verification.New(verification.Config{Root: env.verify.root, Docker: wrapper})
				if err != nil {
					t.Fatal(err)
				}
				verifier = store
			}
			b := env.startWithTaskAdapters(t, env.rtDir, executor, verifier)
			watch := newDeviationWatch(t, b, counterexample, false)
			var spoof *deviationWatch
			if name == "old-grant" {
				spoof = newDeviationWatch(t, b, counterexample, true)
			}
			control := submitDeviationTask(t, b, "PRIVATE-matching", taskruntime.StageSucceeded)
			if flag != "" {
				if err := os.WriteFile(flag, []byte{1}, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			incident := submitDeviationTask(t, b, "PRIVATE-"+name, taskruntime.StageFailed)
			watch.check(incident, control, kind, step, true)
			if spoof != nil {
				spoof.check(incident, control, kind, step, false)
			}
		})
	}
}
