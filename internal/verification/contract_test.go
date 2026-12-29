package verification

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"teda/internal/runmodel"
)

func TestJudgeSuccessStrictContract(t *testing.T) {
	cases := []struct {
		name   string
		exit   int
		stdout string
		trunc  bool
		ok     bool
	}{
		{"json true", 0, `{"ok":true}`, false, true},
		{"json true with noise", 0, "running...\n" + `{"ok":true,"check":"x"}` + "\n", false, true},
		{"substring only", 0, `stdout said "ok":true`, false, false},
		{"string true", 0, `{"ok":"true"}`, false, false},
		{"missing ok", 0, `{"pass":true}`, false, false},
		{"ok false", 0, `{"ok":false}`, false, false},
		{"two objects", 0, "{\"ok\":true}\n{\"ok\":true}\n", false, false},
		{"malformed", 0, `{"ok":true`, false, false},
		{"truncated", 0, `{"ok":true}`, true, false},
		{"exit nonzero", 1, `{"ok":true}`, false, false},
		{"exit only", 0, "ok  \tpkg\t0.1s", false, false},
	}
	for _, c := range cases {
		ok, reason := judgeSuccess(c.exit, c.stdout, c.trunc)
		if ok != c.ok {
			t.Errorf("%s: ok=%v want %v (%s)", c.name, ok, c.ok, reason)
		}
	}
}

func prepared(t *testing.T, s *Store, run string, attempt int, exitOnly bool) (runmodel.RunSpec, runmodel.VerifierProfile) {
	t.Helper()
	checks, _ := filepath.Abs(filepath.Join("..", "..", "testdata", "l2-stock", "checks"))
	source, _ := filepath.Abs(filepath.Join("..", "..", "testdata", "l2-stock", "source"))
	profile := runmodel.VerifierProfile{Ref: "v", Image: nodeImage, Argv: []string{"node", "/checks/test-stock.js"}, ReadRoot: checks,
		AllowedPaths: []string{"stock.js"}, ExitOnly: exitOnly, Checks: []runmodel.VerifierCheck{{Name: "stock-4", Args: []string{"4"}}}}
	profile.Digest, _ = ProfileDigest(profile, nodeImage)
	spec := runmodel.RunSpec{Task: "t-0123456789abcdef", Run: runmodel.RunID(run), Attempt: attempt, Command: "c", GrantEpoch: 1,
		Spec: runmodel.TaskSpec{Goal: "g", GoalMode: runmodel.GoalHost, Workspace: runmodel.WorkspaceGrant{Root: source},
			Runtime:      runmodel.RuntimeProfile{Ref: "node", Image: nodeImage, Argv: []string{"node"}, Digest: "rt"},
			Verification: profile}}
	prep, err := s.Prepare(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	spec.Baseline, spec.Spec.Workspace.Root = prep.Baseline, prep.Workspace
	return spec, profile
}

// TestFreezeKeepsModeAndRejectsModeOnlyChange 验证候选保留可执行位，且只 chmod 未改内容的越界路径也被拒。
func TestFreezeKeepsModeAndRejectsModeOnlyChange(t *testing.T) {
	root := t.TempDir()
	os.Chmod(root, 0o700)
	s, _ := New(Config{Root: root})
	spec, _ := prepared(t, s, "r-0123456789abcdef", 1, false)
	if err := os.Chmod(filepath.Join(spec.Spec.Workspace.Root, "stock.js"), 0o755); err != nil {
		t.Fatal(err)
	}
	// README 不在 AllowedPaths：只改 mode、不改内容，同样必须计入范围检查。
	readme := filepath.Join(spec.Spec.Workspace.Root, "README.md")
	if _, err := os.Stat(readme); err != nil {
		os.WriteFile(readme, []byte("doc\n"), 0o644)
	}
	if err := os.Chmod(readme, 0o600); err != nil {
		t.Fatal(err)
	}
	cand, err := s.Freeze(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(filepath.Join(s.cfg.Root, "tasks", string(spec.Task), string(spec.Run), "candidate", "stock.js"))
	if err != nil || fi.Mode().Perm() != 0o755 {
		t.Fatalf("candidate must keep executable mode 0755, got %v %v", fi, err)
	}
	res, err := s.Check(context.Background(), spec, cand)
	if err != nil || res.Verdict != runmodel.VerdictRejected || !strings.Contains(res.Reason, "AllowedPaths") {
		t.Fatalf("mode-only change outside AllowedPaths must be rejected: %v %+v", err, res)
	}
	patch, _ := s.ReadArtifact(context.Background(), string(spec.Task), "patch/"+string(cand.ID), 0)
	if !strings.Contains(string(patch.Data), "old mode") {
		t.Fatalf("patch must record mode change: %s", patch.Data)
	}
}

// TestCheckpointResumeUsesStoreMetadata 验证继续时按 Store 元数据恢复原基线与检查点副本，最终补丁相对原基线。
func TestCheckpointResumeUsesStoreMetadata(t *testing.T) {
	root := t.TempDir()
	os.Chmod(root, 0o700)
	s, _ := New(Config{Root: root})
	spec, _ := prepared(t, s, "r-0123456789abcdef", 1, false)
	if err := os.WriteFile(filepath.Join(spec.Spec.Workspace.Root, "stock.js"), []byte("// paused edit\nmodule.exports = 1;\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ck, err := s.Checkpoint(context.Background(), spec)
	if err != nil || !ckptPattern.MatchString(string(ck.ID)) {
		t.Fatalf("checkpoint: %v %+v", err, ck)
	}
	resumed := spec
	resumed.Run, resumed.Attempt, resumed.Checkpoint = "r-1123456789abcdef", 2, ck
	resumed.Spec.Workspace.Root = "/nonexistent/original/never/read"
	forged := resumed
	forged.Checkpoint.TreeDigest = "forged"
	if _, err := s.Prepare(context.Background(), forged); !errors.Is(err, ErrTampered) {
		t.Fatalf("forged checkpoint digest must be refused, got %v", err)
	}
	prep, err := s.Prepare(context.Background(), resumed)
	if err != nil {
		t.Fatal(err)
	}
	if prep.Baseline != spec.Baseline {
		t.Fatalf("resumed run must keep original baseline: %s vs %s", prep.Baseline, spec.Baseline)
	}
	b, _ := os.ReadFile(filepath.Join(prep.Workspace, "stock.js"))
	if !strings.Contains(string(b), "paused edit") {
		t.Fatalf("resumed workspace must contain paused work: %q", b)
	}
	resumed.Spec.Workspace.Root = prep.Workspace
	cand, err := s.Freeze(context.Background(), resumed)
	if err != nil {
		t.Fatal(err)
	}
	patch, _ := s.ReadArtifact(context.Background(), string(spec.Task), "patch/"+string(cand.ID), 0)
	if !strings.Contains(string(patch.Data), "+// paused edit") || !strings.Contains(string(patch.Data), "--- a/stock.js") {
		t.Fatalf("final patch must be relative to the original baseline: %s", patch.Data)
	}
}

// TestPrepareReadOnlySharesLimits 验证只读参考树与源树走同一套上限与摘要核对。
func TestPrepareReadOnlySharesLimits(t *testing.T) {
	root := t.TempDir()
	os.Chmod(root, 0o700)
	s, _ := New(Config{Root: root})
	src, ro := t.TempDir(), t.TempDir()
	os.WriteFile(filepath.Join(src, "a.js"), []byte("1"), 0o600)
	os.WriteFile(filepath.Join(ro, "r.txt"), make([]byte, 5<<20), 0o600)
	spec := runmodel.RunSpec{Task: "t-0123456789abcdef", Run: "r-0123456789abcdef", Spec: runmodel.TaskSpec{Workspace: runmodel.WorkspaceGrant{Root: src, ReadOnly: []string{ro}}}}
	if _, err := s.Prepare(context.Background(), spec); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("oversized read-only tree must be refused before copying fills disk, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "tasks", string(spec.Task), string(spec.Run), "ro", "0", "r.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("no partial read-only copy may remain, got %v", err)
	}
	os.WriteFile(filepath.Join(ro, "r.txt"), []byte("ok"), 0o600)
	spec.Run = "r-1123456789abcdef"
	if _, err := s.Prepare(context.Background(), spec); err != nil {
		t.Fatalf("valid read-only tree: %v", err)
	}
}

// TestCheckDetectsTamperDuringRealDockerRun 同号检查并发运行，一组篡改，一组取消，一组正常完成。
func TestCheckDetectsTamperDuringRealDockerRun(t *testing.T) {
	k5Docker(t)
	for _, scenario := range []string{"tampered", "canceled", "verified"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			checkRealDockerOutcome(t, scenario)
		})
	}
}

func checkRealDockerOutcome(t *testing.T, scenario string) {
	t.Helper()
	s := k5Store(t)
	controlDir := t.TempDir()
	s.cfg.Docker = filepath.Join(controlDir, "docker")
	// 只观察此客户端提交的容器名称，任务号与运行号可和其他测试完全相同。
	const script = `#!/bin/sh
if [ "$1" = run ]; then
    for arg in "$@"; do
        if [ "$is_name" = yes ]; then
            printf '%s\n' "$arg" > "$0.name"
            break
        fi
        if [ "$arg" = --name ]; then is_name=yes; fi
    done
fi
exec docker "$@"
`
	if err := os.WriteFile(s.cfg.Docker, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	fixture := filepath.Join("..", "..", "testdata", "l2-stock")
	checks := k5Checks(t, map[string]string{
		"test-stock.js": string(mustRead(t, filepath.Join(fixture, "checks", "test-slow.js"))),
	})
	spec, _ := k5Prepare(t, s, "r-3123456789abcdef", checks, []string{"node", "/checks/test-stock.js"})
	spec.Spec.Verification.ExitOnly = false
	spec.Spec.Verification.AllowedPaths = []string{"stock.js"}
	spec.Spec.Verification.Checks = []runmodel.VerifierCheck{{Name: "stock-5", Args: []string{"5"}}}
	var err error
	spec.Spec.Verification.Digest, err = ProfileDigest(spec.Spec.Verification, nodeImage)
	if err != nil {
		t.Fatal(err)
	}
	fixed := mustRead(t, filepath.Join(fixture, "fixed", "stock.js"))
	if err := os.WriteFile(filepath.Join(spec.Spec.Workspace.Root, "stock.js"), fixed, 0o600); err != nil {
		t.Fatal(err)
	}
	cand, err := s.Freeze(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	type outcome struct {
		res runmodel.VerificationResult
		err error
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	done := make(chan outcome, 1)
	go func() {
		res, err := s.Check(ctx, spec, cand)
		done <- outcome{res, err}
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	container := ""
	started := false
	deadline := time.Now().Add(15 * time.Second)
	for !started && time.Now().Before(deadline) {
		select {
		case got := <-done:
			t.Fatalf("check exited before its container was observed: %v %+v", got.err, got.res)
		default:
		}
		if container == "" {
			raw, _ := os.ReadFile(s.cfg.Docker + ".name")
			container = strings.TrimSpace(string(raw))
		}
		if container != "" {
			out, err := exec.CommandContext(ctx, "docker", "ps", "--filter", "name=^/"+container+"$", "--format", "{{.Names}}").Output()
			if err != nil {
				t.Fatal(err)
			}
			started = strings.TrimSpace(string(out)) == container
		}
		if !started {
			time.Sleep(25 * time.Millisecond)
		}
	}
	if !started {
		t.Fatal("check container did not start")
	}
	wantVerdict := runmodel.VerdictVerified
	wantReason := ""
	switch scenario {
	case "tampered":
		runDir := filepath.Dir(spec.Spec.Workspace.Root)
		if err := os.WriteFile(filepath.Join(runDir, "candidate", "stock.js"), []byte("module.exports = 1;\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		wantVerdict = runmodel.VerdictInconclusive
		wantReason = "changed while checks"
	case "canceled":
		cancel()
		wantVerdict = runmodel.VerdictInconclusive
		wantReason = "context canceled"
	}
	got := <-done
	if got.err != nil || got.res.Verdict != wantVerdict || !strings.Contains(got.res.Reason, wantReason) {
		t.Fatalf("want %s (%s), got %v %+v", wantVerdict, wantReason, got.err, got.res)
	}
	listCtx, cancelList := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelList()
	out, err := exec.CommandContext(listCtx, "docker", "ps", "-a", "--filter", "name=^/"+container+"$", "--format", "{{.Names}}").Output()
	if err != nil || len(strings.TrimSpace(string(out))) != 0 {
		t.Fatalf("container left after check: %v %s", err, out)
	}
}

func mustRead(t *testing.T, p string) []byte {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
