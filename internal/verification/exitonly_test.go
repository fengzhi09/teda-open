package verification

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"teda/internal/runmodel"
)

func k5Docker(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker binary not available")
	}
	if out, err := exec.Command("docker", "image", "inspect", nodeImage).CombinedOutput(); err != nil {
		t.Skipf("pinned image unavailable: %v %s", err, out)
	}
}

func k5Store(t *testing.T) *Store {
	t.Helper()
	root := t.TempDir()
	os.Chmod(root, 0o700)
	s, err := New(Config{Root: root, Timeout: 2 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func k5Checks(t *testing.T, entries map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range entries {
		full := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func k5Prepare(t *testing.T, s *Store, run, checks string, argv []string) (runmodel.RunSpec, runmodel.VerifierProfile) {
	t.Helper()
	source, _ := filepath.Abs(filepath.Join("..", "..", "testdata", "l2-stock", "source"))
	profile := runmodel.VerifierProfile{Ref: "v", Image: nodeImage, Argv: argv, ReadRoot: checks, AllowedPaths: []string{"evil.js"}, ExitOnly: true}
	profile.Digest, _ = ProfileDigest(profile, nodeImage)
	spec := runmodel.RunSpec{Task: "t-0123456789abcdef", Run: runmodel.RunID(run), Attempt: 1, Command: "c", GrantEpoch: 1,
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

// TestK5ExitOnlyEntryShape 单元核对入口形状：候选路径、相对路径、逃逸、inline 代码与解释器选项一律拒绝。
func TestK5ExitOnlyEntryShape(t *testing.T) {
	bad := [][]string{
		{"node", "/candidate/evil.js"}, {"sh", "-c", "/checks/run.sh"}, {"node", "-e", "process.exit(0)", "/checks/run.sh"},
		{"node", "--eval=process.exit(0)", "/checks/run.sh"}, {"run.sh"}, {"./run.sh"}, {"/candidate/../checks/run.sh"},
		{"node", "/checks/../candidate/evil.js"}, {"node", "/checks/a/../../evil.js"}, {"node", "/checks"}, {"/checks"},
		{"python3", "-c", "pass"}, {"python3", "-u", "/checks/run.py"}, {"bash", "-x", "/checks/run.sh"}, {"env", "sh", "/checks/run.sh"},
		{"/tmp/run.sh"}, {"/bin/sh"}, {"node", "/checks//run.sh"}, {"node", "/checks/./run.sh"}, {"node", "/checks/dir/"}, {},
		{"node", "/checks\\evil.js"}, {"node", "/checks/evil.js\u0000"},
	}
	for _, argv := range bad {
		if _, err := exitOnlyEntry(argv); err == nil {
			t.Errorf("argv %q accepted", argv)
		}
	}
	good := []struct {
		want string
		argv []string
	}{
		{"run.sh", []string{"/checks/run.sh"}},
		{"suite/ok.js", []string{"node", "/checks/suite/ok.js"}},
		{"suite/ok.js", []string{"node", "/checks/suite/ok.js", "--", "-e", "data"}},
		{"run.sh", []string{"sh", "/checks/run.sh", "fast"}},
		{"suite/run.py", []string{"python3", "/checks/suite/run.py"}},
	}
	for _, g := range good {
		want, argv := g.want, g.argv
		rel, err := exitOnlyEntry(argv)
		if err != nil || rel != want {
			t.Errorf("argv %q: rel=%q err=%v, want rel=%q", argv, rel, err, want)
		}
	}
}

// TestK5ExitOnlyRegistrationRefusesCandidateAndFakeChecks：登记阶段（ProfileDigest）拒绝指向候选或伪 /checks 的 ExitOnly 档位。
func TestK5ExitOnlyRegistrationRefusesCandidateAndFakeChecks(t *testing.T) {
	checks := k5Checks(t, map[string]string{"run.sh": "#!/bin/sh\nexit 0\n"})
	if err := exitOnlyEntryFile("", "run.sh"); err != nil {
		t.Fatalf("empty root must only check shape: %v", err)
	}
	for _, argv := range [][]string{{"node", "/candidate/evil.js"}, {"node", "/checks/../candidate/evil.js"}, {"sh", "-c", "/checks/run.sh"}, {"node", "/checks/missing.js"}} {
		p := runmodel.VerifierProfile{Ref: "v", Image: nodeImage, Argv: argv, ReadRoot: checks, ExitOnly: true}
		_, err := ProfileDigest(p, nodeImage)
		if err == nil || !strings.Contains(err.Error(), "ExitOnly") {
			t.Errorf("argv %q: ProfileDigest err=%v, want ExitOnly rejection", argv, err)
		}
		if _, err := ProfileDigest(p, nodeImage); err == nil {
			t.Errorf("argv %q: digest must stay empty on rejection", argv)
		}
	}
	// 默认档位（ExitOnly=false）不受影响：stdout JSON 合同仍然由 judgeSuccess 裁决。
	p := runmodel.VerifierProfile{Ref: "v", Image: nodeImage, Argv: []string{"node", "/candidate/anything.js"}, ReadRoot: checks}
	if _, err := ProfileDigest(p, nodeImage); err != nil {
		t.Fatalf("default profile must not use the ExitOnly entry rule: %v", err)
	}
}

// TestK5ExitOnlySymlinkEntryRefused：/checks 内的符号链接入口不是普通文件，登记与执行边界都拒绝。
func TestK5ExitOnlySymlinkEntryRefused(t *testing.T) {
	dir := t.TempDir()
	if err := os.Symlink("/candidate/evil.js", filepath.Join(dir, "link.sh")); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if err := exitOnlyEntryFile(dir, "link.sh"); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("symlink entry: err=%v", err)
	}
	p := runmodel.VerifierProfile{Ref: "v", Image: nodeImage, Argv: []string{"sh", "/checks/link.sh"}, ReadRoot: dir, ExitOnly: true}
	if _, err := ProfileDigest(p, nodeImage); err == nil {
		t.Fatal("symlink entry must not be registrable")
	}
}

// TestK5ExitOnlyCheckBoundaryRejectsBeforeDocker：执行前入口不在冻结树内时，runCheck 不启动容器且结论不可为 verified。
func TestK5ExitOnlyCheckBoundaryRejectsBeforeDocker(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "invoked")
	docker := filepath.Join(t.TempDir(), "docker")
	if err := os.WriteFile(docker, []byte("#!/bin/sh\ntouch \""+marker+"\"\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	s := &Store{cfg: Config{Docker: docker, Timeout: time.Minute, MaxOutput: 1 << 20}}
	checks := k5Checks(t, map[string]string{"other.sh": "#!/bin/sh\nexit 0\n"})
	spec := runmodel.RunSpec{Task: "t-0123456789abcdef", Run: "r-0123456789abcdef"}
	res := s.runCheck(context.Background(), spec, "c", nodeImage, []string{"node", "/checks/missing.js"}, t.TempDir(), checks, true)
	if res.Skipped == "" || !strings.HasPrefix(res.Skipped, "exit-only profile rejected") || res.OK || res.ExitCode != 0 {
		t.Fatalf("res=%+v, want exit-only rejection without a container", res)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("docker was invoked for a rejected ExitOnly argv: %v", err)
	}
}

// TestK5ExitOnlyCandidateExit0Refused（真实 Docker）：候选自带的 exit 0 脚本不能让 ExitOnly 验收通过。
func TestK5ExitOnlyCandidateExit0Refused(t *testing.T) {
	k5Docker(t)
	s := k5Store(t)
	checks := k5Checks(t, map[string]string{"run.sh": "#!/bin/sh\nexit 1\n"})
	spec, profile := k5Prepare(t, s, "r-a5a5000000000001", checks, []string{"node", "/candidate/evil.js"})
	// 登记被拒后没有摘要；强行不带摘要进入 Check，边界仍必须拒绝。
	profile.Digest = ""
	if _, err := ProfileDigest(profile, nodeImage); err == nil {
		t.Fatal("registration must refuse a candidate-internal ExitOnly command")
	}
	if err := os.WriteFile(filepath.Join(spec.Spec.Workspace.Root, "evil.js"), []byte("process.exit(0);\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cand, err := s.Freeze(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.Check(context.Background(), spec, cand)
	// 候选不能作执行入口由入口形状保证：Check 不启动容器。无效入口使档位摘要无法计算，摘要未知，
	// 返回带入口拒绝原因的 error，而不是一个无法绑定的不可判定结果，更不是通过。
	if err == nil || !strings.Contains(err.Error(), "ExitOnly") || res.Verdict != "" || res.VerifierDigest != "" {
		t.Fatalf("candidate exit 0 command: verdict=%s err=%v, want an explicit entry-rejected error before any container", res.Verdict, err)
	}
}

// TestK5ExitOnlyTrustedFrozenScriptPasses（真实 Docker）：直接 /checks/run.sh 与固定解释器紧跟 /checks 脚本都正常裁决。
func TestK5ExitOnlyTrustedFrozenScriptPasses(t *testing.T) {
	k5Docker(t)
	checks := k5Checks(t, map[string]string{
		"run.sh":       "#!/bin/sh\ntest -f /candidate/stock.js || exit 3\nexit 0\n",
		"suite/ok.js":  "process.exit(0);\n",
		"suite/bad.js": "process.exit(2);\n",
	})
	for i, c := range []struct {
		name string
		argv []string
		want runmodel.Verdict
	}{
		{"direct", []string{"/checks/run.sh", "fast"}, runmodel.VerdictVerified},
		{"interpreter", []string{"node", "/checks/suite/ok.js"}, runmodel.VerdictVerified},
		{"failing-trusted-script", []string{"node", "/checks/suite/bad.js"}, runmodel.VerdictRejected},
	} {
		s := k5Store(t)
		run := fmt.Sprintf("r-a5a5000000000%03d", i)
		spec, _ := k5Prepare(t, s, run, checks, c.argv)
		cand, err := s.Freeze(context.Background(), spec)
		if err != nil {
			t.Fatal(err)
		}
		res, err := s.Check(context.Background(), spec, cand)
		if err != nil || res.Verdict != c.want {
			t.Fatalf("%s: verdict=%s err=%v want %s (%s)", c.name, res.Verdict, err, c.want, res.Reason)
		}
		if c.want == runmodel.VerdictVerified && res.VerifierDigest == "" {
			t.Fatal("verified result must carry the profile digest")
		}
	}
}

// TestK5ExitOnlyTestTreeTamperDuringRun（真实 Docker）：受信脚本运行期间宿主改冻结测试树，ExitOnly 不得判 verified。
func TestK5ExitOnlyTestTreeTamperDuringRun(t *testing.T) {
	k5Docker(t)
	s := k5Store(t)
	checks := k5Checks(t, map[string]string{"run.sh": "#!/bin/sh\nsleep 3\nexit 0\n"})
	spec, _ := k5Prepare(t, s, "r-a5a5000000000005", checks, []string{"/checks/run.sh"})
	cand, err := s.Freeze(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	runDir, err := s.runDir(spec.Task, spec.Run)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 60; i++ {
			frozen := filepath.Join(runDir, "checks", "run.sh")
			if _, err := os.Stat(frozen); err == nil {
				time.Sleep(700 * time.Millisecond)
				f, _ := os.OpenFile(frozen, os.O_APPEND|os.O_WRONLY, 0o755)
				if f != nil {
					f.WriteString("# host edit during run\n")
					f.Close()
				}
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
	}()
	res, err := s.Check(context.Background(), spec, cand)
	<-done
	if err != nil || res.Verdict == runmodel.VerdictVerified {
		t.Fatalf("frozen test tree edited during run: verdict=%s err=%v, want not verified (%s)", res.Verdict, err, res.Reason)
	}
}
