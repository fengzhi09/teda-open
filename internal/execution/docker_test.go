package execution

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"teda/internal/runmodel"
)

const nodeImage = "node@sha256:115c0283a4266dd3efe6c0cd3841738842d8fd66fb8b4fd2eebbaee2ff7d27b8"

const fixtureSecret = "sk-fixture-secret-9f1c2d3e4b5a"

type recordingObserver struct {
	mu         sync.Mutex
	events     []runmodel.ProgressEvent
	decision   runmodel.PermissionDecision
	decideHook func(runmodel.PermissionRequest) runmodel.PermissionDecision
	permErr    error
}

func (o *recordingObserver) Emit(ev runmodel.ProgressEvent) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.events = append(o.events, ev)
	return nil
}

func (o *recordingObserver) Permission(ctx context.Context, req runmodel.PermissionRequest) (runmodel.PermissionDecision, error) {
	if o.permErr != nil {
		return runmodel.PermissionDecision{}, o.permErr
	}
	if o.decideHook != nil {
		return o.decideHook(req), nil
	}
	o.mu.Lock()
	dec := o.decision
	o.mu.Unlock()
	if dec.Command == "" {
		dec = runmodel.PermissionDecision{Run: req.Run, GrantEpoch: req.GrantEpoch, Command: req.Command, Allow: true}
	}
	return dec, nil
}

func (o *recordingObserver) text(kind runmodel.EventKind) string {
	o.mu.Lock()
	defer o.mu.Unlock()
	var b strings.Builder
	for _, ev := range o.events {
		if ev.Kind == kind {
			b.WriteString(ev.Text + "\n")
		}
	}
	return b.String()
}

func (o *recordingObserver) count(kind runmodel.EventKind) int {
	o.mu.Lock()
	defer o.mu.Unlock()
	n := 0
	for _, ev := range o.events {
		if ev.Kind == kind {
			n++
		}
	}
	return n
}

func requireDocker(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker binary not available")
	}
	out, err := exec.Command("docker", "image", "inspect", nodeImage, "--format", "{{.Id}}").CombinedOutput()
	if err != nil {
		t.Skipf("pinned image unavailable: %v %s", err, out)
	}
}

var runCounter int64

var unsafeName = regexp.MustCompile(`[^A-Za-z0-9_-]`)

func testRunID(t *testing.T) runmodel.RunID {
	runCounter++
	name := unsafeName.ReplaceAllString(t.Name(), "_")
	if len(name) > 24 {
		name = name[len(name)-24:]
	}
	return runmodel.RunID(fmt.Sprintf("t%d-%s-%d", os.Getpid()%1000, name, runCounter))
}

// chmodFixture 显式设置测试夹具的权限位。os.MkdirAll/os.WriteFile 的模式位会受进程
// umask 影响（例如 umask 0077 下 0644/0755 会退化为 0600/0700），而容器以独立 uid
// 运行；这里只放宽本测试创建、读入的非敏感夹具目录与文件，外层 t.TempDir() 保持私有。
func chmodFixture(t *testing.T, mode os.FileMode, paths ...string) {
	t.Helper()
	for _, p := range paths {
		if err := os.Chmod(p, mode); err != nil {
			t.Fatalf("chmod %s: %v", p, err)
		}
	}
}

func fixtureSpec(t *testing.T, run runmodel.RunID, peerCase string) (runmodel.RunSpec, string, string) {
	t.Helper()
	base := t.TempDir()
	root, ref := filepath.Join(base, "ws"), filepath.Join(base, "ref")
	for _, d := range []string{root, ref} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	chmodFixture(t, 0o755, root, ref)
	note, peer := filepath.Join(ref, "note.txt"), filepath.Join(ref, "acp_peer.mjs")
	if err := os.WriteFile(note, []byte("reference\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fixture, err := os.ReadFile(filepath.Join("testdata", "acp_peer.mjs"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(peer, fixture, 0o644); err != nil {
		t.Fatal(err)
	}
	chmodFixture(t, 0o644, note, peer)
	spec := runmodel.RunSpec{
		Task: "task-1", Run: run, Attempt: 1, Command: "cmd-1", GrantEpoch: 1, Baseline: "base-1",
		Spec: runmodel.TaskSpec{
			Goal: "write result.txt", GoalMode: runmodel.GoalHost, Deadline: 3 * time.Minute,
			Runtime: runmodel.RuntimeProfile{
				Ref: "node-fixture", Digest: "digest-1", Image: nodeImage, Model: "glm-test",
				Argv:               []string{"node", "/input/0/acp_peer.mjs", peerCase},
				CredentialEnvNames: []string{"FIXTURE_SECRET"},
			},
			Workspace:    runmodel.WorkspaceGrant{Root: root, ReadOnly: []string{ref}},
			Verification: runmodel.VerifierProfile{Ref: "v", Argv: []string{"true"}},
		},
	}
	return spec, root, ref
}

func fixtureConfig(decision runmodel.PermissionDecision) Config {
	return Config{
		PermissionTimeout: 5 * time.Second, HandshakeTimeout: 60 * time.Second, StopTimeout: 20 * time.Second,
		CredentialResolver: func(context.Context, runmodel.RuntimeProfile) (map[string]string, error) {
			return map[string]string{"FIXTURE_SECRET": fixtureSecret}, nil
		},
		Env: map[string]string{"FIXTURE_MODEL": "glm-test"},
	}
}

func assertNoContainer(t *testing.T, e *Executor, id runmodel.RunIdentity) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	obs, err := e.Reconcile(ctx, id)
	if err != nil || obs.State != runmodel.ObservedMissing {
		t.Fatalf("Reconcile after run = %+v, %v; want missing", obs, err)
	}
	out, _ := exec.Command("docker", "ps", "-a", "--filter", "name=^/"+id.Container+"$", "--format", "{{.Names}}").CombinedOutput()
	if strings.TrimSpace(string(out)) != "" {
		t.Fatalf("container residue: %s", out)
	}
}

func TestDockerPermissionAllowAndStaleDeny(t *testing.T) {
	requireDocker(t)
	for _, tc := range []struct {
		name    string
		decide  func(req runmodel.PermissionRequest) runmodel.PermissionDecision
		want    string
		allowed bool
	}{
		{"allow", nil, "permission_picked=yes", true},
		{"stale epoch", func(req runmodel.PermissionRequest) runmodel.PermissionDecision {
			return runmodel.PermissionDecision{Run: req.Run, GrantEpoch: req.GrantEpoch + 1, Command: req.Command, Allow: true}
		}, "permission_picked=no", false},
		{"deny", func(req runmodel.PermissionRequest) runmodel.PermissionDecision {
			return runmodel.PermissionDecision{Run: req.Run, GrantEpoch: req.GrantEpoch, Command: req.Command, Allow: false}
		}, "permission_picked=no", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := testRunID(t)
			spec, root, _ := fixtureSpec(t, run, "permission_"+map[bool]string{true: "allow", false: "deny"}[tc.allowed])
			cfg := fixtureConfig(runmodel.PermissionDecision{})
			cfg.PermissionPolicy = PermissionPolicy{Mode: PermissionModeAsk}
			ex, err := New(cfg)
			if err != nil {
				t.Fatal(err)
			}
			obs := &recordingObserver{decideHook: tc.decide}
			out, err := ex.Execute(context.Background(), spec, obs)
			if err != nil || out.Status != runmodel.StatusClaimedComplete {
				t.Fatalf("Execute = %+v, %v", out, err)
			}
			if text := obs.text(runmodel.EventAssistantText); !strings.Contains(text, tc.want) {
				t.Errorf("want %q in:\n%s", tc.want, text)
			}
			_, statErr := os.Stat(filepath.Join(root, "allowed.txt"))
			if tc.allowed != (statErr == nil) {
				t.Errorf("allowed.txt exists=%v, want %v", statErr == nil, tc.allowed)
			}
			if obs.count(runmodel.EventCommandStarted) != 1 || obs.count(runmodel.EventCommandFinished) != 1 {
				t.Errorf("permissioned tool events must use one command id: %d/%d", obs.count(runmodel.EventCommandStarted), obs.count(runmodel.EventCommandFinished))
			}
			assertNoContainer(t, ex, out.Identity)
		})
	}
}

func TestDockerRejectsClientMethodsBadFrameAndUnadvertisedModel(t *testing.T) {
	requireDocker(t)
	t.Run("unsupported client methods", func(t *testing.T) {
		run := testRunID(t)
		spec, _, _ := fixtureSpec(t, run, "unsupported")
		ex, _ := New(fixtureConfig(runmodel.PermissionDecision{}))
		obs := &recordingObserver{}
		out, err := ex.Execute(context.Background(), spec, obs)
		if err != nil || out.Status != runmodel.StatusClaimedComplete {
			t.Fatalf("Execute = %+v, %v", out, err)
		}
		if text := obs.text(runmodel.EventAssistantText); !strings.Contains(text, "fs=-32601 terminal=-32601") {
			t.Errorf("fs/terminal must be refused:\n%s", text)
		}
		assertNoContainer(t, ex, out.Identity)
	})
	t.Run("bad frame", func(t *testing.T) {
		run := testRunID(t)
		spec, _, _ := fixtureSpec(t, run, "badframe")
		ex, _ := New(fixtureConfig(runmodel.PermissionDecision{}))
		out, err := ex.Execute(context.Background(), spec, &recordingObserver{})
		if !errors.Is(err, ErrProtocol) || out.Status != runmodel.StatusFailed || out.EndReason != "error" {
			t.Fatalf("Execute = %+v, %v", out, err)
		}
		assertNoContainer(t, ex, out.Identity)
	})
	t.Run("unadvertised model", func(t *testing.T) {
		run := testRunID(t)
		spec, _, _ := fixtureSpec(t, run, "happy")
		spec.Spec.Runtime.Model = "not-advertised"
		ex, _ := New(fixtureConfig(runmodel.PermissionDecision{}))
		out, err := ex.Execute(context.Background(), spec, &recordingObserver{})
		if !errors.Is(err, ErrCapabilityUnavailable) || out.Status != runmodel.StatusFailed {
			t.Fatalf("Execute = %+v, %v", out, err)
		}
		assertNoContainer(t, ex, out.Identity)
	})
	t.Run("native goal required", func(t *testing.T) {
		run := testRunID(t)
		spec, _, _ := fixtureSpec(t, run, "happy")
		spec.Spec.GoalMode = runmodel.GoalNativeRequired
		ex, _ := New(fixtureConfig(runmodel.PermissionDecision{}))
		obs := &recordingObserver{}
		out, err := ex.Execute(context.Background(), spec, obs)
		if !errors.Is(err, ErrCapabilityUnavailable) || out.Status != runmodel.StatusFailed {
			t.Fatalf("Execute = %+v, %v", out, err)
		}
		if obs.count(runmodel.EventCommandStarted) != 0 || obs.count(runmodel.EventRunStarted) != 0 {
			t.Fatalf("native goal must fail before any container or prompt: started=%d commands=%d", obs.count(runmodel.EventRunStarted), obs.count(runmodel.EventCommandStarted))
		}
		assertNoContainer(t, ex, out.Identity)
	})
	t.Run("resolver leaks unlisted key", func(t *testing.T) {
		run := testRunID(t)
		spec, _, _ := fixtureSpec(t, run, "happy")
		cfg := fixtureConfig(runmodel.PermissionDecision{})
		cfg.CredentialResolver = func(context.Context, runmodel.RuntimeProfile) (map[string]string, error) {
			return map[string]string{"OTHER_SECRET": "x"}, nil
		}
		ex, _ := New(cfg)
		if _, err := ex.Execute(context.Background(), spec, &recordingObserver{}); !errors.Is(err, runmodel.ErrInvalid) {
			t.Fatalf("unlisted credential err = %v", err)
		}
	})
}

func TestDockerCancelStopsAndStopIsIdempotent(t *testing.T) {
	requireDocker(t)
	run := testRunID(t)
	spec, _, _ := fixtureSpec(t, run, "hang")
	cfg := fixtureConfig(runmodel.PermissionDecision{})
	cfg.StopTimeout = 15 * time.Second
	ex, _ := New(cfg)
	ctx, cancel := context.WithCancel(context.Background())
	obs := &recordingObserver{}
	done := make(chan struct{})
	var out runmodel.ExecutionOutcome
	var execErr error
	go func() {
		defer close(done)
		out, execErr = ex.Execute(ctx, spec, obs)
	}()
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) && !strings.Contains(obs.text(runmodel.EventAssistantText), "starting long work") {
		time.Sleep(100 * time.Millisecond)
	}
	if !strings.Contains(obs.text(runmodel.EventAssistantText), "starting long work") {
		t.Fatal("fixture never reported its first message")
	}
	id := runmodel.RunIdentity{Task: spec.Task, Run: spec.Run, GrantEpoch: spec.GrantEpoch, Container: "teda-l2-" + string(spec.Run)}
	receipt, err := ex.Stop(context.Background(), id)
	if err != nil || !receipt.Stopped {
		t.Fatalf("Stop = %+v, %v", receipt, err)
	}
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("Execute did not return after Stop")
	}
	cancel()
	if execErr != nil || out.Status != runmodel.StatusStopped || out.EndReason != "stop" {
		t.Fatalf("Execute after stop = %+v, %v", out, execErr)
	}
	again, err := ex.Stop(context.Background(), id)
	if err != nil || !again.Stopped {
		t.Fatalf("second Stop = %+v, %v", again, err)
	}
	assertNoContainer(t, ex, id)
}

func TestDockerInspectConfirmsResourceLimits(t *testing.T) {
	requireDocker(t)
	run := testRunID(t)
	spec, root, _ := fixtureSpec(t, run, "happy")
	// 容器以独立 uid 运行；工作区目录对它开放写权限，模拟宿主 uid 与工作区属主一致时的可写性。
	if err := os.Chmod(root, 0o777); err != nil {
		t.Fatal(err)
	}
	cfg := fixtureConfig(runmodel.PermissionDecision{})
	cfg.MemoryBytes, cfg.CPUs, cfg.PidsLimit, cfg.UID, cfg.GID, cfg.TmpfsBytes = 512<<20, 1.5, 64, 1234, 2345, 32<<20
	ex, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	obs := &recordingObserver{}
	probe := &hostConfigProbe{obs: obs}
	out, err := ex.Execute(context.Background(), spec, probe)
	if err != nil || out.Status != runmodel.StatusClaimedComplete {
		t.Fatalf("Execute = %+v, %v", out, err)
	}
	if !probe.checked {
		t.Fatal("HostConfig was never inspected")
	}
	for _, m := range probe.mismatches {
		t.Errorf("HostConfig mismatch: %s", m)
	}
	assertNoContainer(t, ex, out.Identity)
}

// hostConfigProbe 在 run_started 到达时读取运行中容器的 HostConfig，不读取 Config.Env。
type hostConfigProbe struct {
	obs        *recordingObserver
	checked    bool
	mismatches []string
}

func (h *hostConfigProbe) Emit(ev runmodel.ProgressEvent) error {
	if ev.Kind == runmodel.EventRunStarted && !h.checked {
		h.checked = true
		// 用户属于容器 Config 而非 HostConfig；只取 User 字段，不读取 Config.Env。
		var user string
		var raw []byte
		var err error
		for i := 0; i < 200; i++ {
			host, errH := exec.Command("docker", "container", "inspect", "--format", "{{json .HostConfig}}", "teda-l2-"+string(ev.Run)).Output()
			u, errU := exec.Command("docker", "container", "inspect", "--format", "{{.Config.User}}", "teda-l2-"+string(ev.Run)).Output()
			raw, err = host, errH
			if errH == nil && errU == nil {
				user = strings.TrimSpace(string(u))
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		if err != nil {
			h.mismatches = append(h.mismatches, "inspect: "+err.Error())
		} else {
			h.mismatches = append(h.mismatches, hostConfigMismatches(raw, user)...)
		}
	}
	return h.obs.Emit(ev)
}

func (h *hostConfigProbe) Permission(ctx context.Context, req runmodel.PermissionRequest) (runmodel.PermissionDecision, error) {
	return h.obs.Permission(ctx, req)
}

func hostConfigMismatches(raw []byte, user string) []string {
	var hc struct {
		Memory         int64             `json:"Memory"`
		MemorySwap     int64             `json:"MemorySwap"`
		NanoCPUs       int64             `json:"NanoCPUs"`
		PidsLimit      int64             `json:"PidsLimit"`
		ReadonlyRootfs bool              `json:"ReadonlyRootfs"`
		CapDrop        []string          `json:"CapDrop"`
		SecurityOpt    []string          `json:"SecurityOpt"`
		Init           *bool             `json:"Init"`
		NetworkMode    string            `json:"NetworkMode"`
		Tmpfs          map[string]string `json:"Tmpfs"`
		Binds          []string          `json:"Binds"`
	}
	if err := json.Unmarshal(raw, &hc); err != nil {
		return []string{"decode: " + err.Error()}
	}
	var bad []string
	check := func(name string, ok bool) {
		if !ok {
			bad = append(bad, name)
		}
	}
	check("memory", hc.Memory == 512<<20 && hc.MemorySwap == 512<<20)
	check("cpus", hc.NanoCPUs == int64(1.5*1e9))
	check("pids", hc.PidsLimit == 64)
	check("readonly", hc.ReadonlyRootfs)
	check("capdrop", len(hc.CapDrop) == 1 && hc.CapDrop[0] == "ALL")
	check("no-new-privileges", len(hc.SecurityOpt) == 1 && strings.Contains(hc.SecurityOpt[0], "no-new-privileges"))
	check("user="+user, user == "1234:2345")
	check("init", hc.Init != nil && *hc.Init)
	check("network", hc.NetworkMode == "none")
	check("tmpfs", len(hc.Tmpfs) == 2 && strings.Contains(hc.Tmpfs["/home/teda"], "mode=1777") && strings.Contains(hc.Tmpfs["/tmp"], "mode=1777"))
	check("no binds", len(hc.Binds) == 0)
	return bad
}
