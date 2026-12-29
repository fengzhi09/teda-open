package verification

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"teda/internal/runmodel"
)

// fakeDocker 把每次调用的 argv 按子命令写到捕获文件，并输出默认成功合同；不接触任何 Docker daemon。
func fakeDocker(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell fake requires /bin/sh")
	}
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}
	t.Setenv("TEDA_FAKE_DOCKER_CAPTURE", filepath.Join(t.TempDir(), "argv"))
	script := filepath.Join(t.TempDir(), "docker.sh")
	body := "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$TEDA_FAKE_DOCKER_CAPTURE.$1\"\necho '{\"ok\":true}'\nexit 0\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return script
}

func capturedRun(t *testing.T) []string {
	t.Helper()
	raw, err := os.ReadFile(os.Getenv("TEDA_FAKE_DOCKER_CAPTURE") + ".run")
	if err != nil {
		t.Fatalf("docker run was not invoked: %v", err)
	}
	lines := strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
	return lines
}

func checkSpec(t *testing.T, image string, argv []string, checks string, exitOnly bool) runmodel.RunSpec {
	t.Helper()
	source, _ := filepath.Abs(filepath.Join("..", "..", "testdata", "l2-stock", "source"))
	runtimeImage := image
	if runtimeImage == "" {
		runtimeImage = nodeImage
	}
	profile := runmodel.VerifierProfile{Ref: "v", Image: image, Argv: argv, ReadRoot: checks, AllowedPaths: []string{"evil.js"}, ExitOnly: exitOnly}
	profile.Digest, _ = ProfileDigest(profile, runtimeImage)
	return runmodel.RunSpec{Task: "t-0123456789abcdef", Run: "r-0123456789abcdef", Attempt: 1, Command: "c", GrantEpoch: 1,
		Spec: runmodel.TaskSpec{Goal: "g", GoalMode: runmodel.GoalHost, Workspace: runmodel.WorkspaceGrant{Root: source},
			Runtime:      runmodel.RuntimeProfile{Ref: "node", Image: runtimeImage, Argv: []string{"node"}, Digest: "rt"},
			Verification: profile}}
}

// runCheckThroughStore 走真实的 Prepare → Freeze → Check，只在 docker 可执行文件处换成假 CLI。
func runCheckThroughStore(t *testing.T, image string, argv []string, checks string, exitOnly bool) (runmodel.VerificationResult, error) {
	t.Helper()
	s := k5Store(t)
	s.cfg.Docker = fakeDocker(t)
	ctx := context.Background()
	spec := checkSpec(t, image, argv, checks, exitOnly)
	prep, err := s.Prepare(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	spec.Baseline, spec.Spec.Workspace.Root = prep.Baseline, prep.Workspace
	cand, err := s.Freeze(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	return s.Check(ctx, spec, cand)
}

// TestV28VerifierEntrypointIsIndependentOfImageRef：默认镜像、显式同镜像裸 ID、新构建固定 ID 与无 entrypoint 的
// 通用 node 镜像引用，最终命令都是 node /checks/check.js，镜像之后不再出现第二个 node。
func TestV28VerifierEntrypointIsIndependentOfImageRef(t *testing.T) {
	images := []string{
		nodeImage,
		"teda-l2@sha256:a52c9840a255a9f91c0f2a4578265b5175210c94262db1b04eb5ef69496a762c",
		"sha256:a52c9840a255a9f91c0f2a4578265b5175210c94262db1b04eb5ef69496a762c",
		"teda-l2@sha256:" + strings.Repeat("b", 64),
		"node@sha256:" + strings.Repeat("c", 64),
	}
	for _, image := range images {
		res, err := runCheckThroughStore(t, image, []string{"node", "/checks/check.js"}, k5Checks(t, map[string]string{"check.js": "process.exit(0);\n"}), false)
		if err != nil || res.Verdict != runmodel.VerdictVerified {
			t.Fatalf("image %q: check = %+v, %v", image, res, err)
		}
		args := capturedRun(t)
		assertCommand(t, args, image, "node", []string{"/checks/check.js"})
	}
	// 镜像为空时沿用运行时镜像，结果相同。
	res, err := runCheckThroughStore(t, "", []string{"node", "/checks/check.js"}, k5Checks(t, map[string]string{"check.js": "process.exit(0);\n"}), false)
	if err != nil || res.Verdict != runmodel.VerdictVerified {
		t.Fatalf("empty verifier image: check = %+v, %v", res, err)
	}
	assertCommand(t, capturedRun(t), nodeImage, "node", []string{"/checks/check.js"})
}

// TestV28LegacyBareScriptArgvRunsAsNodeScript：旧版 init 的 [/checks/check.js] 被明确解释为 node 脚本并规范化，
// 不依赖镜像 entrypoint；ExitOnly 档位同样生效。
func TestV28LegacyBareScriptArgvRunsAsNodeScript(t *testing.T) {
	for _, exitOnly := range []bool{false, true} {
		image := "teda-l2@sha256:" + strings.Repeat("d", 64)
		res, err := runCheckThroughStore(t, image, []string{"/checks/check.js"}, k5Checks(t, map[string]string{"check.js": "process.exit(0);\n"}), exitOnly)
		if err != nil || res.Verdict != runmodel.VerdictVerified {
			t.Fatalf("exit_only=%v: legacy argv check = %+v, %v", exitOnly, res, err)
		}
		assertCommand(t, capturedRun(t), image, "node", []string{"/checks/check.js"})
	}
}

// TestV28InterpreterAndDirectFormsKeepTheirEntrypoint：已有的解释器加脚本、直接执行脚本形态不被改写。
func TestV28InterpreterAndDirectFormsKeepTheirEntrypoint(t *testing.T) {
	image := "teda-l2@sha256:" + strings.Repeat("e", 64)
	checks := k5Checks(t, map[string]string{"run.sh": "#!/bin/sh\nexit 0\n"})
	for _, tc := range []struct {
		argv, want []string
		entry      string
	}{
		{[]string{"sh", "/checks/run.sh", "fast"}, []string{"/checks/run.sh", "fast"}, "sh"},
		{[]string{"/checks/run.sh"}, nil, "/checks/run.sh"},
	} {
		res, err := runCheckThroughStore(t, image, tc.argv, checks, true)
		if err != nil || res.Verdict != runmodel.VerdictVerified {
			t.Fatalf("argv %q: check = %+v, %v", tc.argv, res, err)
		}
		assertCommand(t, capturedRun(t), image, tc.entry, tc.want)
	}
}

// TestV28VerifierRefusesCandidateEntryAndUnverifiableLegacy：入口落在 /candidate 的命令与无法在冻结测试树内
// 确认的旧 argv 都不会到达 docker run。候选入口由入口形状拒绝，结论是 inconclusive（不可判定），不是通过；
// 冻结树内找不到脚本的旧 argv 是档位本身无效，返回 ErrInvalid。
func TestV28VerifierRefusesCandidateEntryAndUnverifiableLegacy(t *testing.T) {
	for _, argv := range [][]string{{"/candidate/evil.js"}, {"node", "/candidate/evil.js"}, {"/checks/../candidate/evil.js"}} {
		res, err := runCheckThroughStore(t, nodeImage, argv, k5Checks(t, map[string]string{"check.js": "process.exit(0);\n"}), false)
		if err != nil || res.Verdict != runmodel.VerdictInconclusive || !strings.HasPrefix(res.Reason, "exit-only profile rejected") {
			t.Fatalf("argv %q: must be inconclusive for the candidate entry, got %+v, %v", argv, res, err)
		}
		if _, statErr := os.Stat(os.Getenv("TEDA_FAKE_DOCKER_CAPTURE") + ".run"); !os.IsNotExist(statErr) {
			t.Fatalf("argv %q must not reach docker run", argv)
		}
	}
	_, err := runCheckThroughStore(t, nodeImage, []string{"/checks/check.js"}, k5Checks(t, map[string]string{"other.js": "process.exit(0);\n"}), false)
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("legacy argv whose script is missing from the frozen tree must be refused, got %v", err)
	}
	if _, statErr := os.Stat(os.Getenv("TEDA_FAKE_DOCKER_CAPTURE") + ".run"); !os.IsNotExist(statErr) {
		t.Fatal("unnormalizable legacy argv must not reach docker run")
	}
}

func assertCommand(t *testing.T, args []string, image, entry string, want []string) {
	t.Helper()
	at := func(flag string) int {
		for i, a := range args {
			if a == flag {
				return i
			}
		}
		return -1
	}
	if i := at("--entrypoint"); i < 0 || i+1 >= len(args) || args[i+1] != entry {
		t.Fatalf("docker args %q must set --entrypoint %q", args, entry)
	}
	img := -1
	for i, a := range args {
		if a == image {
			img = i
			break
		}
	}
	if img < 0 {
		t.Fatalf("docker args %q missing image %q", args, image)
	}
	command := append([]string{entry}, args[img+1:]...)
	if !reflect.DeepEqual(command, append([]string{entry}, want...)) {
		t.Fatalf("final command = %q, want %q", command, append([]string{entry}, want...))
	}
	for _, a := range args[img+1:] {
		if strings.HasPrefix(a, "/candidate") || a == "-e" || a == "--eval" || a == "-c" {
			t.Fatalf("final command must only run the trusted /checks entry, got %q", command)
		}
	}
}
