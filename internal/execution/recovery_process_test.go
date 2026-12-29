package execution

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"teda/internal/boxlite"
	"teda/internal/runmodel"
	"teda/internal/taskruntime"
	"testing"
	"time"
)

type recoveryProcessStack struct {
	*Executor
	runmodel.Verifier
	records  *BoxLiteConfig
	dir      string
	scenario string
	receiver string
}

func (s recoveryProcessStack) Prepare(_ context.Context, spec runmodel.RunSpec) (runmodel.Preparation, error) {
	return runmodel.Preparation{TaskDir: s.dir, Workspace: spec.Spec.Workspace.Root, Baseline: "fixture-baseline"}, nil
}

type disconnectAfterPublication struct {
	runmodel.Observer
	dir     string
	id      runmodel.TaskID
	dropEnd bool
}

func (o disconnectAfterPublication) Emit(event runmodel.ProgressEvent) error {
	if !o.dropEnd && event.Kind == runmodel.EventUsage {
		if err := o.Observer.Emit(event); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(o.dir, "received"), []byte(o.id), 0o600)
	}
	if o.dropEnd && event.Kind == runmodel.EventRunEnded && event.Dispatch != nil && event.Dispatch.Status == runmodel.DispatchReported {
		if err := os.WriteFile(filepath.Join(o.dir, "received"), []byte(o.id), 0o600); err != nil {
			return err
		}
		select {}
	}
	return o.Observer.Emit(event)
}

func (o disconnectAfterPublication) BeforeModelCall(ctx context.Context, spec runmodel.RunSpec, id uint64) error {
	gate := o.Observer.(interface {
		BeforeModelCall(context.Context, runmodel.RunSpec, uint64) error
	})
	return gate.BeforeModelCall(ctx, spec, id)
}

func (s recoveryProcessStack) Execute(ctx context.Context, spec runmodel.RunSpec, obs runmodel.Observer) (runmodel.ExecutionOutcome, error) {
	if strings.HasPrefix(s.scenario, "native-") {
		return s.Executor.Execute(ctx, spec, disconnectAfterPublication{Observer: obs, dir: s.dir, id: spec.Task, dropEnd: s.scenario == "native-closed"})
	}
	d := runmodel.DispatchFor(spec.Task, spec.Run, "execute")
	id := runmodel.RunIdentity{Task: spec.Task, Run: spec.Run, GrantEpoch: spec.GrantEpoch,
		Container: taskruntime.ContainerPrefix + string(spec.Run), Dispatch: d}
	record := boxliteRecord{Identity: id, Command: spec.Command}
	if err := s.records.create(record); err != nil {
		return runmodel.ExecutionOutcome{}, err
	}
	if err := obs.Emit(runmodel.ProgressEvent{Run: spec.Run, Kind: runmodel.EventRunStarted,
		Dispatch: &runmodel.DispatchReceipt{ID: d, Status: runmodel.DispatchAccepted}}); err != nil {
		return runmodel.ExecutionOutcome{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.receiver, strings.NewReader(string(d)))
	if err != nil {
		return runmodel.ExecutionOutcome{}, err
	}
	res, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		return runmodel.ExecutionOutcome{}, err
	}
	res.Body.Close()
	if res.StatusCode != http.StatusNoContent {
		return runmodel.ExecutionOutcome{}, fmt.Errorf("unexpected fixture receiver response: %d", res.StatusCode)
	}
	if s.scenario == "closed" {
		record.Closed, record.Published, record.DispatchStatus = true, true, runmodel.DispatchReported
		if err := s.records.save(record); err != nil {
			return runmodel.ExecutionOutcome{}, err
		}
	}
	if s.scenario == "missing" {
		if err := os.Remove(s.records.recordPath(id)); err != nil {
			return runmodel.ExecutionOutcome{}, err
		}
	}
	if err := os.WriteFile(filepath.Join(s.dir, "received"), []byte(id.Task), 0o600); err != nil {
		return runmodel.ExecutionOutcome{}, err
	}
	<-ctx.Done()
	return runmodel.ExecutionOutcome{Identity: id, Status: runmodel.StatusStopped}, ctx.Err()
}

func (s recoveryProcessStack) Stop(ctx context.Context, id runmodel.RunIdentity) (runmodel.StopReceipt, error) {
	if err := os.WriteFile(filepath.Join(s.dir, "stop-requested"), []byte(id.Run), 0o600); err != nil {
		return runmodel.StopReceipt{}, err
	}
	return s.Executor.Stop(ctx, id)
}

type recoveryProcessResult struct {
	Outcome       string
	Task          string
	Run           runmodel.RunID
	Dispatch      runmodel.DispatchID
	Status        runmodel.DispatchStatus
	Stage         taskruntime.Stage
	Failure       taskruntime.FailureKind
	Input, Output int64
}

func TestCrossProcessDispatchRecovery(t *testing.T) {
	for _, scenario := range []string{"closed", "incomplete", "missing", "native-closed", "native-open"} {
		t.Run(scenario, func(t *testing.T) {
			var invocations atomic.Int32
			var dispatch atomic.Value
			receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				dispatch.Store(string(b))
				invocations.Add(1)
				if strings.HasPrefix(scenario, "native-") {
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"usage":{"input_tokens":7,"output_tokens":3}}`)
				} else {
					w.WriteHeader(http.StatusNoContent)
				}
			}))
			t.Cleanup(receiver.Close)
			dir := t.TempDir()
			for _, sub := range []string{"project", "checks"} {
				if err := os.Mkdir(filepath.Join(dir, sub), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			if strings.HasPrefix(scenario, "native-") {
				if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64" {
					t.Skip("BoxLite needs a supported Linux host")
				}
				python, err := exec.LookPath("python3")
				if err != nil {
					t.Skip("fixture needs python3")
				}
				if err := os.WriteFile(filepath.Join(dir, "worker"), []byte("#!"+python+"\n"+fixtureRecoveryWorker), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "native-open" {
				if err := os.WriteFile(filepath.Join(dir, "hold-worker"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.WriteFile(filepath.Join(dir, "release-worker"), nil, 0o600) })
			}
			ctx, cancel := context.WithTimeout(t.Context(), 16*time.Second)
			defer cancel()
			type child struct {
				cmd  *exec.Cmd
				done chan error
			}
			start := func(role string) child {
				t.Helper()
				cmd := exec.CommandContext(ctx, os.Args[0], "-test.run", "^TestRecoveryProcessWorker$")
				cmd.Env = append(os.Environ(), "TEDA_RECOVERY_ROLE="+role, "TEDA_RECOVERY_DIR="+dir,
					"TEDA_RECOVERY_SCENARIO="+scenario, "TEDA_RECOVERY_RECEIVER="+receiver.URL)
				cmd.Stderr, cmd.Stdout = os.Stderr, os.Stdout
				if err := cmd.Start(); err != nil {
					t.Fatal(err)
				}
				c := child{cmd: cmd, done: make(chan error, 1)}
				go func() { c.done <- cmd.Wait() }()
				return c
			}
			read := func(name string, proc child) []byte {
				t.Helper()
				ticker := time.NewTicker(10 * time.Millisecond)
				defer ticker.Stop()
				for {
					if body, err := os.ReadFile(filepath.Join(dir, name)); err == nil {
						return body
					}
					select {
					case err := <-proc.done:
						proc.done <- err
						if body, readErr := os.ReadFile(filepath.Join(dir, name)); readErr == nil {
							return body
						}
						t.Fatalf("%s process exited early: %v", name, err)
					case <-ctx.Done():
						t.Fatalf("%s did not appear: %v", name, ctx.Err())
					case <-ticker.C:
					}
				}
			}
			owner := start("owner")
			task := string(read("received", owner))
			var worker *os.Process
			if scenario == "native-open" {
				pid, err := strconv.Atoi(string(read("worker-pid", owner)))
				if err != nil {
					t.Fatal(err)
				}
				worker, err = os.FindProcess(pid)
				if err != nil {
					t.Fatal(err)
				}
				defer worker.Release()
			}
			get := func(role string, proc child) recoveryProcessResult {
				t.Helper()
				var res recoveryProcessResult
				if err := json.Unmarshal(read(role+".json", proc), &res); err != nil {
					t.Fatal(err)
				}
				return res
			}
			before := start("before")
			if res := get("before", before); res.Outcome != "locked" {
				t.Fatalf("original live manager lost its lock: %+v", res)
			}
			if err := owner.cmd.Process.Kill(); err != nil {
				t.Fatal(err)
			}
			<-owner.done
			a, b := start("a"), start("b")
			left, right := get("a", a), get("b", b)
			manager := a
			if left.Outcome == "locked" {
				left, right = right, left
				manager = b
			}
			if left.Outcome != "read" || right.Outcome != "locked" || left.Task != task || string(left.Dispatch) != dispatch.Load() ||
				left.Run == "" || invocations.Load() != 1 {
				t.Fatalf("concurrent recovery = %+v and %+v, receiver calls=%d", left, right, invocations.Load())
			}
			if _, err := os.Stat(filepath.Join(dir, "stop-requested")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("receipt lookup called Stop instead of reading original evidence: %v", err)
			}
			if scenario == "native-open" {
				if err := worker.Signal(syscall.Signal(0)); err != nil {
					t.Fatalf("original worker did not survive owner death: %v", err)
				}
				if err := os.WriteFile(filepath.Join(dir, "release-worker"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
				_ = read("worker-late", manager)
				if _, err := os.Stat(filepath.Join(dir, "project", "evidence")); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("late worker published to the target: %v", err)
				}
				if left.Input != 7 || left.Output != 3 {
					t.Fatalf("known original model receipt lost after owner death: %+v", left)
				}
				t.Logf("command=synthetic-original-command run=%s dispatch=%s worker_pid=%d target_writes=0 model_calls=%d input_tokens=%d output_tokens=%d status=%s",
					left.Run, left.Dispatch, worker.Pid, invocations.Load(), left.Input, left.Output, left.Status)
			}
			if scenario == "native-closed" {
				body, err := os.ReadFile(filepath.Join(dir, "project", "evidence"))
				runs, runErr := os.ReadFile(filepath.Join(dir, "fixture-runs"))
				if err != nil || string(body) != "original candidate" || runErr != nil || string(runs) != "run\n" {
					t.Fatalf("native effect=%q (%v) runs=%q (%v)", body, err, runs, runErr)
				}
				if left.Input != 7 || left.Output != 3 {
					t.Fatalf("original model receipt was lost or counted twice: %+v", left)
				}
				t.Logf("input_tokens=%d output_tokens=%d", left.Input, left.Output)
				t.Logf("command=synthetic-original-command run=%s dispatch=%s target_sha256=%x writes=1 workers=1 model_calls=%d", left.Run, left.Dispatch, sha256.Sum256(body), invocations.Load())
			}
			if scenario == "closed" || scenario == "native-closed" {
				if left.Stage != taskruntime.StageFailed || left.Status != runmodel.DispatchReported || left.Failure != taskruntime.FailureInterrupted {
					t.Fatalf("closed record not recovered: %+v", left)
				}
			} else if left.Stage != taskruntime.StageReconciling || left.Failure != taskruntime.FailureStopUnconfirmed {
				t.Fatalf("writer without durable stop receipt was marked stopped: %+v", left)
			}
			if err := os.WriteFile(filepath.Join(dir, "release"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			for _, proc := range []child{a, b, before} {
				if err := <-proc.done; err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

const fixtureRecoveryWorker = `
import json
import pathlib
import sys
import os
import time

def emit(kind, **fields):
    print(json.dumps(dict(kind=kind, **fields)), flush=True)

request = json.loads(sys.stdin.readline())
candidate = pathlib.Path(request["candidate"])
project = pathlib.Path(request["workspace"]).parent
with (project / "fixture-runs").open("a") as runs:
    runs.write("run\n")
emit("allocated", instance_id="fixture")
emit("isolated", instance_id="fixture", boot_id="fixture-boot")
emit("versions", versions={"acpx": "0.26.0"})
emit("file_boundary_verified")
emit("relay_ready")
emit("acpx", event={"result": {"sessionId": "native-recovery-session"}})
emit("request", route="model-responses", id=1, method="POST")
if json.loads(sys.stdin.readline())["status"] != 200:
    sys.exit(3)
candidate.mkdir()
(candidate / "evidence").write_text("original candidate")
if (project / "hold-worker").exists():
    (project / "worker-pid").write_text(str(os.getpid()))
    deadline = time.monotonic() + 12
    while not (project / "release-worker").exists() and time.monotonic() < deadline:
        time.sleep(.01)
    (project / "worker-late").write_text("original worker reached its late result")
emit("exported")
emit("acpx", event={"result": {"stopReason": "end_turn"}})
emit("agent_exit", code=0)
emit("removed", instance_id="fixture")
`

func TestRecoveryProcessWorker(t *testing.T) {
	role := os.Getenv("TEDA_RECOVERY_ROLE")
	if role == "" {
		return
	}
	dir := os.Getenv("TEDA_RECOVERY_DIR")
	scenario := os.Getenv("TEDA_RECOVERY_SCENARIO")
	receiver := os.Getenv("TEDA_RECOVERY_RECEIVER")
	writeResult := func(res recoveryProcessResult) {
		t.Helper()
		target := filepath.Join(dir, role+".json")
		body, err := json.Marshal(res)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target+".tmp", body, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(target+".tmp", target); err != nil {
			t.Fatal(err)
		}
	}
	records := &BoxLiteConfig{Records: filepath.Join(dir, "records"), Owns: func(id runmodel.RunIdentity) bool {
		task, err := os.ReadFile(filepath.Join(dir, "received"))
		return err == nil && string(task) == string(id.Task)
	}}
	if strings.HasPrefix(scenario, "native-") {
		digest := strings.Repeat("a", 64)
		runner, err := boxlite.New(boxlite.Registration{Python: filepath.Join(dir, "worker"), SDKPath: dir, Runtime: dir, Image: dir,
			SDKSHA256: digest, IndexSHA256: digest}, filepath.Join(dir, "worker-state"))
		if err != nil {
			t.Fatal(err)
		}
		records.Runner = runner
		records.Profiles = map[string]BoxLiteProfile{"fixture": {Agent: "codex", Digest: digest,
			OpenGateway: func(_ context.Context, spec runmodel.RunSpec) (boxlite.Forward, map[string]string, error) {
				return func(ctx context.Context, call boxlite.Call) (boxlite.Reply, error) {
					if call.Route != boxlite.ModelResponses {
						return boxlite.Reply{}, errors.New("unexpected model route")
					}
					id := runmodel.DispatchFor(spec.Task, spec.Run, "execute")
					req, err := http.NewRequestWithContext(ctx, http.MethodPost, receiver, strings.NewReader(string(id)))
					if err != nil {
						return boxlite.Reply{}, err
					}
					res, err := http.DefaultClient.Do(req)
					if err != nil {
						return boxlite.Reply{}, err
					}
					defer res.Body.Close()
					body, err := io.ReadAll(res.Body)
					return boxlite.Reply{Status: res.StatusCode, Headers: map[string]string{"content-type": res.Header.Get("Content-Type")}, Body: body}, err
				}, nil, nil
			},
		}}
	}
	executor, err := New(Config{BoxLite: records, DockerBinary: filepath.Join(dir, "unused-docker")})
	if err != nil {
		t.Fatal(err)
	}
	stack := recoveryProcessStack{Executor: executor, records: records, dir: dir, scenario: scenario, receiver: receiver}
	rt, err := taskruntime.New(taskruntime.Config{Dir: filepath.Join(dir, "state"), Executor: stack, Preparer: stack, Verifier: stack})
	if errors.Is(err, taskruntime.ErrLocked) {
		writeResult(recoveryProcessResult{Outcome: "locked"})
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close(context.Background())

	spec := runmodel.TaskSpec{Goal: "synthetic recovery", GoalMode: runmodel.GoalHost,
		Workspace:    runmodel.WorkspaceGrant{Root: filepath.Join(dir, "project")},
		Runtime:      runmodel.RuntimeProfile{Image: BoxLiteImagePrefix + "fixture", Argv: []string{"fixture"}},
		Verification: runmodel.VerifierProfile{Argv: []string{"test"}, AllowedPaths: []string{"evidence"}, ReadRoot: filepath.Join(dir, "checks")}}
	if strings.HasPrefix(scenario, "native-") {
		spec.Runtime.Ref = "fixture"
		spec.Runtime.Digest = strings.Repeat("a", 64)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	view, err := rt.Submit(ctx, "synthetic-original-command", spec)
	if err != nil {
		t.Fatal(err)
	}
	if role == "owner" {
		<-ctx.Done()
		t.Fatal("owner did not get interrupted after dispatch")
	}
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		view, err = rt.Get(ctx, view.ID)
		if err != nil {
			t.Fatal(err)
		}
		if view.LastRun != nil || view.Failure != nil {
			break
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatal("recovery observation did not settle")
		}
	}
	run := view.ActiveRun
	if run == nil {
		run = view.LastRun
	}
	page, err := rt.Events(ctx, view.ID, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	var accepted int
	for _, event := range page.Events {
		if event.Dispatch != nil && event.Dispatch.ID == run.Dispatch && event.Dispatch.Status == runmodel.DispatchAccepted {
			accepted++
		}
	}
	if accepted != 1 {
		t.Fatalf("observed %d original dispatch receipts", accepted)
	}
	if view.Stage == taskruntime.StageReconciling {
		if _, err := rt.Reconcile(ctx, view.ID); !errors.Is(err, taskruntime.ErrStopUnconfirmed) {
			t.Fatalf("manual reconcile of uncertain writer = %v", err)
		}
	}
	if scenario != "closed" && scenario != "native-closed" {
		if _, err := rt.Retry(ctx, "blind-retry", view.ID, view.Revision); !errors.Is(err, taskruntime.ErrDispatchUnknown) {
			t.Fatalf("uncertain original outcome allowed retry: %v", err)
		}
	}
	result := recoveryProcessResult{Outcome: "read", Task: view.ID, Run: run.Run, Dispatch: run.Dispatch,
		Status: run.DispatchStatus, Stage: view.Stage, Failure: view.Failure.Kind}
	if strings.HasPrefix(scenario, "native-") {
		usage, err := rt.Usage(ctx, view.ID)
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range usage.Attempts {
			result.Input += a.Usage.Input.Count
			result.Output += a.Usage.Output.Count
		}
	}
	writeResult(result)
	for {
		if _, err := os.Stat(filepath.Join(dir, "release")); err == nil {
			return
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatal("manager was not released")
		}
	}
}
