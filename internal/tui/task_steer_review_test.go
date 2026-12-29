package tui

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"teda/internal/backend"
	"teda/internal/runmodel"
	"teda/internal/taskruntime"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
	"teda/internal/verification"
)

// --- 真实 backend.Service + taskruntime.Runtime + verification.Store 端到端集成测试 ---

type tuiRealSteerExecutor struct {
	calls atomic.Int32
	onRun func(ctx context.Context, spec runmodel.RunSpec) (runmodel.ExecutionOutcome, error)
}

func (e *tuiRealSteerExecutor) Execute(ctx context.Context, spec runmodel.RunSpec, _ runmodel.Observer) (runmodel.ExecutionOutcome, error) {
	e.calls.Add(1)
	if e.onRun != nil {
		return e.onRun(ctx, spec)
	}
	return runmodel.ExecutionOutcome{
		Identity: runmodel.RunIdentity{Task: spec.Task, Run: spec.Run, GrantEpoch: spec.GrantEpoch},
		Status:   runmodel.StatusClaimedComplete,
	}, nil
}

func (e *tuiRealSteerExecutor) Stop(_ context.Context, id runmodel.RunIdentity) (runmodel.StopReceipt, error) {
	return runmodel.StopReceipt{Identity: id, Stopped: true, At: time.Now()}, nil
}

func (e *tuiRealSteerExecutor) Reconcile(_ context.Context, id runmodel.RunIdentity) (runmodel.Observation, error) {
	return runmodel.Observation{Identity: id, State: runmodel.ObservedTerminated}, nil
}

type tuiRealSteerVerifier struct {
	store *verification.Store
	root  string
}

func (v *tuiRealSteerVerifier) Freeze(ctx context.Context, spec runmodel.RunSpec) (runmodel.Candidate, error) {
	return v.store.Freeze(ctx, spec)
}

func (v *tuiRealSteerVerifier) Checkpoint(ctx context.Context, spec runmodel.RunSpec) (runmodel.Checkpoint, error) {
	return v.store.Checkpoint(ctx, spec)
}

func (v *tuiRealSteerVerifier) Check(_ context.Context, spec runmodel.RunSpec, cand runmodel.Candidate) (runmodel.VerificationResult, error) {
	artDir := filepath.Join(v.root, "tasks", string(spec.Task), "artifacts")
	if err := os.MkdirAll(artDir, 0o700); err != nil {
		return runmodel.VerificationResult{}, err
	}
	repBytes, _ := json.Marshal(map[string]any{
		"candidate": cand.ID,
		"run":       spec.Run,
		"verdict":   runmodel.VerdictVerified,
		"reason":    "legacy behavior check ok",
	})
	if err := os.WriteFile(filepath.Join(artDir, "report-"+string(cand.ID)+".json"), repBytes, 0o600); err != nil {
		return runmodel.VerificationResult{}, err
	}
	return runmodel.VerificationResult{
		Candidate:      cand.ID,
		Run:            spec.Run,
		VerifierDigest: spec.Spec.Verification.Digest,
		Verdict:        runmodel.VerdictVerified,
		Report:         "report/" + string(cand.ID),
		Reason:         "legacy checks passed",
	}, nil
}

func startRealSteerBackendForTUI(
	t *testing.T,
	dir string,
	onRun func(ctx context.Context, spec runmodel.RunSpec) (runmodel.ExecutionOutcome, error),
) (*backend.Service, *taskruntime.Runtime, *uiclient.Client, uiprotocol.CapabilitiesOut, *tuiRealSteerExecutor, string) {
	t.Helper()
	wsDir := filepath.Join(dir, "workspace")
	checksDir := filepath.Join(dir, "checks")
	artDir := filepath.Join(dir, "artifacts")
	rtDir := filepath.Join(dir, "runtime")
	for _, d := range []string{wsDir, checksDir, artDir, rtDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(filepath.Join(wsDir, "README.md")); errors.Is(err, os.ErrNotExist) {
		if err := os.WriteFile(filepath.Join(wsDir, "README.md"), []byte("# demo\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	store, err := verification.New(verification.Config{Root: artDir})
	if err != nil {
		t.Fatal(err)
	}
	exec := &tuiRealSteerExecutor{onRun: onRun}
	ver := &tuiRealSteerVerifier{store: store, root: artDir}
	rt, err := taskruntime.New(taskruntime.Config{
		Dir:               rtDir,
		Executor:          exec,
		Preparer:          store,
		Verifier:          ver,
		PermissionTimeout: 5 * time.Minute,
		StopGrace:         5 * time.Second,
		VerifyTimeout:     30 * time.Second,
		EventBudget:       500,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Close(context.Background()) })

	verProf := runmodel.VerifierProfile{
		Ref: "ver-real", Image: "img:1", Argv: []string{"true"},
		ReadRoot: checksDir, AllowedPaths: []string{"README.md"}, Timeout: 30 * time.Second,
	}
	verProf.Digest, err = verification.ProfileDigest(verProf, "")
	if err != nil {
		t.Fatal(err)
	}
	profA := backend.TaskProfile{
		Ref: "prof-a", Label: "基础档位", Agent: "mcode", Model: "model-a", ModelRef: "model-a", Available: true,
		Runtime: runmodel.RuntimeProfile{Ref: "prof-a", Digest: strings.Repeat("a", 64), Image: "img:1", Argv: []string{"echo"}, Model: "model-a"},
	}

	svc, err := backend.New(backend.Config{
		Workspace: wsDir,
		Token:     "tok-steer-rev-123456",
		Tasks: &backend.TasksConfig{
			Runtime:         rt,
			Artifacts:       store,
			Profiles:        []backend.TaskProfile{profA},
			Workspaces:      []backend.TaskWorkspace{{Ref: "ws-real", Label: "真实隔离工程", Root: wsDir}},
			Verifiers:       []backend.TaskVerifier{{Ref: "ver-real", Label: "真实验收器", Profile: verProf}},
			CheckpointPause: true,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { svc.Close() })

	srv := httptest.NewServer(svc.Handler(backend.HandlerOptions{}))
	t.Cleanup(srv.Close)

	cli, err := uiclient.New(uiclient.Config{
		URL:        srv.URL,
		Token:      "tok-steer-rev-123456",
		InstanceID: svc.InstanceID(),
	})
	if err != nil {
		t.Fatal(err)
	}
	var caps uiprotocol.CapabilitiesOut
	if err := cli.Call(context.Background(), uiprotocol.FuncCapabilitiesGet, uiprotocol.CapabilitiesArgs{}, &caps); err != nil {
		t.Fatalf("Capabilities: %v", err)
	}
	return svc, rt, cli, caps, exec, wsDir
}
