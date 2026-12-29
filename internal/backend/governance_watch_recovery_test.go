package backend

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"teda/internal/governance"
	"teda/internal/taskruntime"
	"teda/internal/uiprotocol"
)

func testWatchBeforeDispatchRecovery(t *testing.T, binary, prompts string) {
	env := newCodingTaskEnv(t, watchTestExecute)
	env.cfg.WorkspaceID = "t147-resume"
	env.cfg.Tasks.Workspaces[0].VerifierRefs = []string{"v-coding"}
	configureWatchVerifier(t, env)
	executor := staleGrantExecutor{env.exec}
	b := env.startWithTaskAdapters(t, env.rtDir, executor, env.verify)
	watch := newDeviationWatch(t, b, "恢复当前授权代次后核对回执", false)
	control := submitDeviationTask(t, b, "PRIVATE-control", taskruntime.StageSucceeded)
	incident := submitDeviationTask(t, b, "PRIVATE-old-grant", taskruntime.StageFailed)

	root := t.TempDir()
	modelPath, connectionPath := filepath.Join(root, "model.json"), filepath.Join(root, "connection.json")
	write := func(path string, value any) {
		t.Helper()
		raw, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(modelPath, map[string]any{"mode": "independent", "model": watch.model.Config})
	connect := func(endpoint string) {
		t.Helper()
		write(connectionPath, map[string]string{"url": endpoint, "token": env.cfg.Token, "backend_instance_id": b.svc.InstanceID()})
	}
	cmd := func(name string, args ...string) *exec.Cmd {
		return exec.Command(binary, append([]string{"governance", name, "--dir", watch.dir, "--backend-config", connectionPath, "--model-config", modelPath}, args...)...)
	}
	pollArgs := []string{"--workspace", env.cfg.WorkspaceID, "--project", "ws-main", "--prompt-dir", prompts,
		"--allow-model", "--allow-cross-task", "--max-model-calls", "4", "--once"}

	readEntered := make(chan struct{}, 1)
	handler := b.svc.Handler(HandlerOptions{})
	gate := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var call struct {
			Func string `json:"func_name"`
		}
		body, err := io.ReadAll(r.Body)
		if err == nil && json.Unmarshal(body, &call) == nil && call.Func == uiprotocol.FuncTasksGet {
			readEntered <- struct{}{}
			<-r.Context().Done()
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(gate.Close)
	connect(gate.URL)
	proc := cmd("watch", pollArgs...)
	var out bytes.Buffer
	proc.Stdout, proc.Stderr = &out, &out
	if err := proc.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if proc.ProcessState == nil {
			_ = proc.Process.Kill()
			_ = proc.Wait()
		}
	})
	select {
	case <-readEntered:
	case <-time.After(8 * time.Second):
		_ = proc.Process.Kill()
		_ = proc.Wait()
		t.Fatalf("CLI did not start evidence collection: %s", out.String())
	}
	if err := proc.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = proc.Wait()
	interrupted, err := watch.store.WatchStatus()
	if err != nil || interrupted.ModelCalls != 0 || len(interrupted.Batches) != 1 {
		t.Fatalf("first model call ran or source batch was lost: %+v %v", interrupted, err)
	}
	var id string
	for id = range interrupted.Batches {
	}
	original, err := watch.store.Read(id)
	if err != nil || original.State != governance.Running || original.ObservationDispatch != "unsent" {
		t.Fatalf("interruption did not preserve the pre-dispatch marker: %+v %v", original, err)
	}

	b.stop()
	b = env.startWithTaskAdapters(t, env.rtDir, executor, env.verify)
	connect(b.ts.URL)
	if raw, err := cmd("work", "--id", id).CombinedOutput(); err == nil || !strings.Contains(string(raw), "只能由已授权的监测进程领取") {
		t.Fatalf("manual work bypassed or hid observation ownership: %v %s", err, raw)
	}
	if raw, err := cmd("watch", pollArgs...).CombinedOutput(); err != nil {
		t.Fatalf("authorized monitor did not recover original batch: %v %s", err, raw)
	}
	watch.reader.Client, watch.reader.Instance = b.cli, b.svc.InstanceID()
	watch.check(incident, control, "execution_identity_mismatch", "implement", true)
	recovered, err := watch.store.Read(id)
	if err != nil || recovered.Instance == original.Instance || recovered.WorkInstance != b.svc.InstanceID() ||
		!slices.Equal(recovered.Expected, original.Expected) || recovered.ObservationDispatch != "dispatch_possible" {
		t.Fatalf("recovered job did not bind the verified restarted backend: %+v %v", recovered, err)
	}
}
