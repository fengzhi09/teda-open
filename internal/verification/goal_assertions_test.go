package verification

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"teda/internal/goalcheck"
	"teda/internal/runmodel"
)

// goalFakeDocker 模拟验收容器：核对 /checks 挂载的固定脚本逐字节等于 goalcheck.Files 的生成结果，
// 并按传入的单条 file_contains/file_not_contains 断言在 /candidate 上求值。它记录每次实际执行的是
// 工程既有检查（orig）还是本目标固定断言（goal），不接触任何 Docker daemon，也不运行候选代码。
func goalFakeDocker(t *testing.T, expectedChecks, file, text, kind string, mutateDuringRun bool) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell fake requires /bin/sh")
	}
	capture := filepath.Join(t.TempDir(), "goal-capture")
	t.Setenv("TEDA_GOAL_CAPTURE", capture)
	script := filepath.Join(t.TempDir(), "goal-docker.sh")
	mutateLine := ""
	if mutateDuringRun {
		mutateLine = "chmod u+w \"$checks/check.js\" && printf '\\n// mutated\\n' >> \"$checks/check.js\"\n"
	}
	body := `#!/bin/sh
if [ "$1" != "run" ]; then exit 0; fi
cand=""; checks=""; prev=""
for arg in "$@"; do
  if [ "$prev" = "-v" ]; then
    case "$arg" in
      *:/candidate:ro) cand="${arg%:/candidate:ro}" ;;
      *:/checks:ro) checks="${arg%:/checks:ro}" ;;
    esac
  fi
  prev="$arg"
done
printf '%s\t%s\n' "$cand" "$checks" >> "` + capture + `.mounts"
if grep -q 'const SPEC = JSON.parse' "$checks/check.js" 2>/dev/null; then
  printf 'goal\n' >> "` + capture + `.kinds"
  cmp -s "$checks/check.js" "` + expectedChecks + `/check.js" || { echo '{"ok":false}'; exit 1; }
  cmp -s "$checks/export-loader.cjs" "` + expectedChecks + `/export-loader.cjs" || { echo '{"ok":false}'; exit 1; }
` + mutateLine + `  if [ "` + kind + `" = "not_contains" ]; then
    if grep -F -q "` + text + `" "$cand/` + file + `"; then echo '{"ok":false}'; exit 1; fi
    echo '{"ok":true}'; exit 0
  fi
  if grep -F -q "` + text + `" "$cand/` + file + `"; then echo '{"ok":true}'; exit 0; fi
  echo '{"ok":false}'; exit 1
fi
printf 'orig\n' >> "` + capture + `.kinds"
echo '{"ok":true}'; exit 0
`
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return script
}

func goalKinds(t *testing.T) []string {
	t.Helper()
	capture := os.Getenv("TEDA_GOAL_CAPTURE")
	if capture == "" {
		t.Fatal("TEDA_GOAL_CAPTURE 未设置")
	}
	raw, err := os.ReadFile(capture + ".kinds")
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		t.Fatal(err)
	}
	trimmed := strings.TrimRight(string(raw), "\n")
	if trimmed == "" {
		return nil
	}
	return strings.Split(trimmed, "\n")
}

func resetGoalKinds(t *testing.T) {
	t.Helper()
	if err := os.Remove(os.Getenv("TEDA_GOAL_CAPTURE") + ".kinds"); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
}

func goalSource(t *testing.T, readme string) string {
	t.Helper()
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "README.md"), []byte(readme), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "package.json"), []byte("{\"name\":\"demo\",\"private\":true}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return src
}

func goalChecksTree(t *testing.T, assertions []goalcheck.Assertion) string {
	t.Helper()
	dir := t.TempDir()
	files, err := goalcheck.Files(assertions)
	if err != nil {
		t.Fatal(err)
	}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func managedGoalProfile(t *testing.T, old []goalcheck.Assertion, allow []string) runmodel.VerifierProfile {
	t.Helper()
	profile := runmodel.VerifierProfile{Ref: "managed", Image: nodeImage, Argv: []string{"node", "/checks/check.js"},
		ReadRoot: goalChecksTree(t, old), AllowedPaths: allow, ManagedAssertions: true}
	digest, err := ProfileDigest(profile, nodeImage)
	if err != nil {
		t.Fatal(err)
	}
	profile.Digest = digest
	return profile
}

func customGoalProfile(t *testing.T, allow []string) runmodel.VerifierProfile {
	t.Helper()
	checks := t.TempDir()
	if err := os.WriteFile(filepath.Join(checks, "check.js"), []byte("console.log('{\"ok\":true}')\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	profile := runmodel.VerifierProfile{Ref: "custom", Image: nodeImage, Argv: []string{"node", "/checks/check.js"},
		ReadRoot: checks, AllowedPaths: allow}
	digest, err := ProfileDigest(profile, nodeImage)
	if err != nil {
		t.Fatal(err)
	}
	profile.Digest = digest
	return profile
}

func goalSpec(t *testing.T, s *Store, src string, profile runmodel.VerifierProfile, run, readme string) (runmodel.RunSpec, runmodel.Candidate) {
	t.Helper()
	spec := runmodel.RunSpec{Task: "t-0123456789abcdef", Run: runmodel.RunID(run), Attempt: 1, Command: "c", GrantEpoch: 1,
		Spec: runmodel.TaskSpec{Goal: "g", GoalMode: runmodel.GoalHost, Workspace: runmodel.WorkspaceGrant{Root: src},
			Runtime:      runmodel.RuntimeProfile{Ref: "node", Image: nodeImage, Argv: []string{"node"}, Digest: "rt"},
			Verification: profile}}
	prep, err := s.Prepare(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	spec.Baseline, spec.Spec.Workspace.Root = prep.Baseline, prep.Workspace
	if readme != "" {
		if err := os.WriteFile(filepath.Join(spec.Spec.Workspace.Root, "README.md"), []byte(readme), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cand, err := s.Freeze(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	return spec, cand
}

func cloneRunSpec(in runmodel.RunSpec) runmodel.RunSpec {
	out := in
	out.Spec.Verification = cloneVerifierProfile(in.Spec.Verification)
	return out
}

func TestBindGoalAssertionsBindsOriginalRegistrationAndScope(t *testing.T) {
	old := []goalcheck.Assertion{{Kind: goalcheck.KindFileContains, Path: "README.md", Text: "OLD"}}
	profile := managedGoalProfile(t, old, []string{"README.md"})
	before := cloneVerifierProfile(profile)
	assertionsA := []goalcheck.Assertion{{Kind: goalcheck.KindFileContains, Name: "a", Path: "README.md", Text: "FIRST"}}
	assertionsB := []goalcheck.Assertion{{Kind: goalcheck.KindFileContains, Name: "b", Path: "README.md", Text: "SECOND"}}

	boundA, err := BindGoalAssertions(profile, assertionsA)
	if err != nil {
		t.Fatalf("绑定目标 A 失败: %v", err)
	}
	if boundA.Digest == profile.Digest || boundA.Digest == "" {
		t.Fatalf("绑定摘要必须覆盖目标断言，不能沿用原登记摘要: %s", boundA.Digest)
	}
	if boundA.RegisteredDigest != profile.Digest {
		t.Fatalf("原登记摘要必须放入 RegisteredDigest: %q != %q", boundA.RegisteredDigest, profile.Digest)
	}
	if !reflect.DeepEqual(boundA.AllowedPaths, []string{"README.md"}) {
		t.Fatalf("自动登记的允许路径必须来自本次断言: %v", boundA.AllowedPaths)
	}
	if len(boundA.GoalAssertions) != 1 || boundA.GoalAssertions[0].Text != "FIRST" {
		t.Fatalf("目标断言未绑定: %+v", boundA.GoalAssertions)
	}
	if !reflect.DeepEqual(profile, before) {
		t.Fatal("绑定不得改写输入档位")
	}

	boundB, err := BindGoalAssertions(profile, assertionsB)
	if err != nil {
		t.Fatalf("绑定目标 B 失败: %v", err)
	}
	if boundA.Digest == boundB.Digest {
		t.Fatal("同一路径不同期望必须产生不同摘要，A/B 不得互换")
	}
	rebound, err := BindGoalAssertions(boundA, assertionsB)
	if err != nil {
		t.Fatalf("二次绑定失败: %v", err)
	}
	if rebound.RegisteredDigest != profile.Digest {
		t.Fatalf("二次绑定必须保留原登记摘要: %q", rebound.RegisteredDigest)
	}
	if rebound.Digest != boundB.Digest {
		t.Fatalf("二次绑定同一断言集合应得到同一摘要: %s != %s", rebound.Digest, boundB.Digest)
	}

	custom := customGoalProfile(t, []string{"src"})
	boundCustom, err := BindGoalAssertions(custom, assertionsA)
	if err != nil {
		t.Fatalf("自定义验收器绑定失败: %v", err)
	}
	if !reflect.DeepEqual(boundCustom.AllowedPaths, []string{"src"}) {
		t.Fatalf("自定义工程 AllowedPaths 不得被放大: %v", boundCustom.AllowedPaths)
	}

	empty, err := BindGoalAssertions(profile, nil)
	if err != nil {
		t.Fatalf("无新断言应原样返回: %v", err)
	}
	if empty.Digest != profile.Digest || empty.RegisteredDigest != "" {
		t.Fatalf("无新断言必须保持原版行为: %+v", empty)
	}

	drifted := profile
	drifted.Digest = strings.Repeat("0", 64)
	if _, err := BindGoalAssertions(drifted, assertionsA); !errors.Is(err, ErrTampered) {
		t.Fatalf("登记摘要漂移必须拒绝，得到 %v", err)
	}
	if _, err := BindGoalAssertions(profile, []goalcheck.Assertion{{Kind: goalcheck.KindFileContains, Path: "../escape", Text: "x"}}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("非法断言必须拒绝，得到 %v", err)
	}

	// 活的 ReadRoot 在登记后被改，原登记摘要必须对不上并拒绝绑定。
	mutated := managedGoalProfile(t, old, []string{"README.md"})
	if err := os.WriteFile(filepath.Join(mutated.ReadRoot, "check.js"), []byte("process.exit(0);\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := BindGoalAssertions(mutated, assertionsA); !errors.Is(err, ErrTampered) {
		t.Fatalf("测试树漂移必须拒绝，得到 %v", err)
	}

	// 固定资料缺失同样属于登记漂移，必须拒绝。
	missing := managedGoalProfile(t, old, []string{"README.md"})
	if err := os.Remove(filepath.Join(missing.ReadRoot, "check.js")); err != nil {
		t.Fatal(err)
	}
	if _, err := BindGoalAssertions(missing, assertionsA); !errors.Is(err, ErrTampered) {
		t.Fatalf("固定资料缺失必须拒绝，得到 %v", err)
	}

	// 绑定是纯参数构造：不得改写 ReadRoot 或源工程。
	s := k5Store(t)
	readRootBefore, err := s.buildManifest(profile.ReadRoot)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := BindGoalAssertions(profile, assertionsA); err != nil {
		t.Fatal(err)
	}
	readRootAfter, err := s.buildManifest(profile.ReadRoot)
	if err != nil {
		t.Fatal(err)
	}
	if readRootBefore.Digest() != readRootAfter.Digest() {
		t.Fatal("绑定不得改写原登记测试树")
	}
}

func TestCheckCustomVerifierRunsOriginalAndGoalChecks(t *testing.T) {
	src := goalSource(t, "FIRST GOAL\n")
	s := k5Store(t)
	profile := customGoalProfile(t, []string{"README.md", "src"})
	assertions := []goalcheck.Assertion{{Kind: goalcheck.KindFileContains, Name: "goal-a", Path: "README.md", Text: "FIRST"}}
	docker := goalFakeDocker(t, goalChecksTree(t, assertions), "README.md", "FIRST", "contains", false)
	s.cfg.Docker = docker

	bound, err := BindGoalAssertions(profile, assertions)
	if err != nil {
		t.Fatal(err)
	}
	spec, cand := goalSpec(t, s, src, bound, "r-2123456789abcdef", "FIRST GOAL\n")
	res, err := s.Check(context.Background(), spec, cand)
	if err != nil || res.Verdict != runmodel.VerdictVerified {
		t.Fatalf("自定义验收器与目标断言都通过时应通过: %+v err=%v", res, err)
	}
	if kinds := goalKinds(t); !reflect.DeepEqual(kinds, []string{"orig", "goal"}) {
		t.Fatalf("自定义验收器必须原有检查与固定断言都执行: %v", kinds)
	}
	if res.VerifierDigest != bound.Digest {
		t.Fatalf("回执摘要必须是绑定摘要: %s != %s", res.VerifierDigest, bound.Digest)
	}

	// 目标断言失败时，原有检查仍已执行，但结论必须是拒绝。
	resetGoalKinds(t)
	assertionsB := []goalcheck.Assertion{{Kind: goalcheck.KindFileContains, Path: "README.md", Text: "SECOND"}}
	dockerB := goalFakeDocker(t, goalChecksTree(t, assertionsB), "README.md", "SECOND", "contains", false)
	s.cfg.Docker = dockerB
	boundB, err := BindGoalAssertions(profile, assertionsB)
	if err != nil {
		t.Fatal(err)
	}
	specB, candB := goalSpec(t, s, src, boundB, "r-3123456789abcdef", "FIRST GOAL\n")
	resB, err := s.Check(context.Background(), specB, candB)
	if err != nil || resB.Verdict != runmodel.VerdictRejected {
		t.Fatalf("目标断言失败必须拒绝: %+v err=%v", resB, err)
	}
	if kinds := goalKinds(t); !reflect.DeepEqual(kinds, []string{"orig", "goal"}) {
		t.Fatalf("失败路径也必须执行原有检查与固定断言: %v", kinds)
	}
}

func TestCheckRejectsTamperedGoalBinding(t *testing.T) {
	src := goalSource(t, "FIRST GOAL\n")
	assertions := []goalcheck.Assertion{{Kind: goalcheck.KindFileContains, Path: "README.md", Text: "FIRST"}}
	old := []goalcheck.Assertion{{Kind: goalcheck.KindFileContains, Path: "README.md", Text: "OLD"}}
	profile := managedGoalProfile(t, old, []string{"README.md"})
	bound, err := BindGoalAssertions(profile, assertions)
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name   string
		mutate func(*runmodel.VerifierProfile)
	}{
		{"goal assertions tampered", func(p *runmodel.VerifierProfile) { p.GoalAssertions[0].Text = "TAMPERED" }},
		{"registered digest tampered", func(p *runmodel.VerifierProfile) { p.RegisteredDigest = strings.Repeat("a", 64) }},
		{"goal assertions missing", func(p *runmodel.VerifierProfile) { p.GoalAssertions = nil }},
		{"allowed paths widened", func(p *runmodel.VerifierProfile) { p.AllowedPaths = []string{"README.md", "other"} }},
		{"managed mode cleared", func(p *runmodel.VerifierProfile) { p.ManagedAssertions = false }},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := k5Store(t)
			docker := goalFakeDocker(t, goalChecksTree(t, assertions), "README.md", "FIRST", "contains", false)
			s.cfg.Docker = docker
			tampered := cloneVerifierProfile(bound)
			tc.mutate(&tampered)
			run := runmodel.RunID("r-" + []string{"4", "5", "6", "7", "8"}[i] + "123456789abcdef")
			spec, cand := goalSpec(t, s, src, tampered, string(run), "FIRST GOAL\n")
			res, err := s.Check(context.Background(), spec, cand)
			if err != nil {
				t.Fatalf("篡改绑定不得返回 error 以外的通过路径: %v", err)
			}
			if res.Verdict == runmodel.VerdictVerified {
				t.Fatalf("篡改的绑定不得通过: %+v", res)
			}
			if res.Verdict != runmodel.VerdictInconclusive {
				t.Fatalf("篡改或漂移只能判 inconclusive，得到 %+v", res)
			}
		})
	}

	t.Run("mounted script mutated during run", func(t *testing.T) {
		s := k5Store(t)
		docker := goalFakeDocker(t, goalChecksTree(t, assertions), "README.md", "FIRST", "contains", true)
		s.cfg.Docker = docker
		spec, cand := goalSpec(t, s, src, bound, "r-9123456789abcdef", "FIRST GOAL\n")
		res, err := s.Check(context.Background(), spec, cand)
		if err != nil {
			t.Fatal(err)
		}
		if res.Verdict != runmodel.VerdictInconclusive {
			t.Fatalf("执行期间固定脚本被改只能 inconclusive，得到 %+v", res)
		}
	})
}

func TestApplyAndRetestReplaysBoundGoalAssertions(t *testing.T) {
	src := goalSource(t, "FIRST GOAL\n")
	s := k5Store(t)
	old := []goalcheck.Assertion{{Kind: goalcheck.KindFileContains, Path: "README.md", Text: "OLD"}}
	profile := managedGoalProfile(t, old, []string{"README.md"})
	assertionsA := []goalcheck.Assertion{{Kind: goalcheck.KindFileContains, Name: "goal-a", Path: "README.md", Text: "FIRST"}}
	assertionsB := []goalcheck.Assertion{{Kind: goalcheck.KindFileContains, Name: "goal-b", Path: "README.md", Text: "SECOND"}}
	boundA, err := BindGoalAssertions(profile, assertionsA)
	if err != nil {
		t.Fatal(err)
	}
	boundB, err := BindGoalAssertions(profile, assertionsB)
	if err != nil {
		t.Fatal(err)
	}
	docker := goalFakeDocker(t, goalChecksTree(t, assertionsA), "README.md", "FIRST", "contains", false)
	s.cfg.Docker = docker

	spec, cand := goalSpec(t, s, src, boundA, "r-a123456789abcdef", "FIRST GOAL\nline\n")
	if _, err := s.Check(context.Background(), spec, cand); err != nil {
		t.Fatal(err)
	}
	deliv, err := s.ApplyAndRetest(context.Background(), DeliveryApplyRequest{
		Spec: spec, Candidate: cand, OriginalSourceRoot: src,
		ExpectedVerifierDigest: boundA.Digest, ReuseFrozenCopy: true,
	})
	if err != nil || deliv.Verdict != runmodel.VerdictVerified {
		t.Fatalf("独立副本复测目标 A 必须通过: %+v err=%v", deliv, err)
	}
	if deliv.VerifierDigest != boundA.Digest {
		t.Fatalf("独立副本回执摘要必须是绑定摘要: %s != %s", deliv.VerifierDigest, boundA.Digest)
	}
	goalDir := filepath.Join(s.cfg.Root, "tasks", string(spec.Task), string(spec.Run), "delivery", deliv.ApplyID, goalChecksDirName)
	manifest, err := s.buildManifest(goalDir)
	if err != nil {
		t.Fatal(err)
	}
	if deliv.ChecksDigest != manifest.Digest() {
		t.Fatalf("独立复测必须回放同一固定脚本数据: %s != %s", deliv.ChecksDigest, manifest.Digest())
	}

	// 同一候选换目标 B：独立副本也不得通过。
	resetGoalKinds(t)
	dockerB := goalFakeDocker(t, goalChecksTree(t, assertionsB), "README.md", "SECOND", "contains", false)
	s.cfg.Docker = dockerB
	specB := cloneRunSpec(spec)
	specB.Spec.Verification = boundB
	delivB, err := s.ApplyAndRetest(context.Background(), DeliveryApplyRequest{
		Spec: specB, Candidate: cand, OriginalSourceRoot: src,
		ExpectedVerifierDigest: boundB.Digest, ReuseFrozenCopy: true,
	})
	if err != nil || delivB.Verdict != runmodel.VerdictRejected {
		t.Fatalf("独立副本目标 B 必须被拒绝: %+v err=%v", delivB, err)
	}
	if kinds := goalKinds(t); !reflect.DeepEqual(kinds, []string{"goal"}) {
		t.Fatalf("自动登记的独立复测只能跑本次目标检查: %v", kinds)
	}
}

func TestGoalBoundDigestCoversScriptBytesAndMode(t *testing.T) {
	assertions := []goalcheck.Assertion{{Kind: goalcheck.KindFileContains, Path: "README.md", Text: "FIRST"}}
	files, err := goalcheck.Files(assertions)
	if err != nil {
		t.Fatal(err)
	}
	base := goalBindDigest("registered", assertions, []string{"README.md"}, true, false, files)
	if base == "" {
		t.Fatal("摘要不得为空")
	}
	if goalBindDigest("registered", assertions, []string{"README.md"}, true, false, files) != base {
		t.Fatal("摘要必须确定")
	}
	if goalBindDigest("other", assertions, []string{"README.md"}, true, false, files) == base {
		t.Fatal("原登记摘要必须参与绑定摘要")
	}
	if goalBindDigest("registered", assertions, []string{"README.md"}, false, false, files) == base {
		t.Fatal("执行模式必须参与绑定摘要")
	}
	if goalBindDigest("registered", assertions, []string{"README.md", "other"}, true, false, files) == base {
		t.Fatal("允许路径必须参与绑定摘要")
	}
	mutated := map[string][]byte{}
	for k, v := range files {
		mutated[k] = append([]byte(nil), v...)
	}
	mutated[goalcheck.CheckFile][0] = 'X'
	if goalBindDigest("registered", assertions, []string{"README.md"}, true, false, mutated) == base {
		t.Fatal("实际固定脚本字节必须参与绑定摘要")
	}
	other := []goalcheck.Assertion{{Kind: goalcheck.KindFileContains, Path: "README.md", Text: "SECOND"}}
	otherFiles, err := goalcheck.Files(other)
	if err != nil {
		t.Fatal(err)
	}
	if goalBindDigest("registered", other, []string{"README.md"}, true, false, otherFiles) == base {
		t.Fatal("断言期望必须参与绑定摘要")
	}
}

// legacyManagedGoalProfile 构造 dev.5 旧版自动登记档位：测试树内恰好一个历史模板 check.js，
// 原登记摘要按该单文件树计算，用于验证新旧登记在绑定、执行与交付复测中都能重现原摘要。
func legacyManagedGoalProfile(t *testing.T, old []goalcheck.Assertion, allow []string) runmodel.VerifierProfile {
	t.Helper()
	tpl, err := os.ReadFile(filepath.Join("..", "goalcheck", "testdata", "legacy_dev5_check.js"))
	if err != nil {
		t.Fatalf("读取 dev.5 测试夹具失败: %v", err)
	}
	spec, err := goalcheck.Spec(old)
	if err != nil {
		t.Fatalf("生成旧版 SPEC 失败: %v", err)
	}
	script := strings.Replace(string(tpl), "/*SPEC*/ null", spec, 1)
	if strings.Contains(script, "/*SPEC*/") {
		t.Fatal("旧版 check.js 仍含 SPEC 占位符")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, goalcheck.CheckFile), []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	profile := runmodel.VerifierProfile{Ref: "managed", Image: nodeImage, Argv: []string{"node", "/checks/check.js"},
		ReadRoot: dir, AllowedPaths: allow, ManagedAssertions: true}
	digest, err := ProfileDigest(profile, nodeImage)
	if err != nil {
		t.Fatalf("计算旧版登记摘要失败: %v", err)
	}
	profile.Digest = digest
	return profile
}

func TestGoalAssertionsAcceptDev5LegacyRegistration(t *testing.T) {
	old := []goalcheck.Assertion{{Kind: goalcheck.KindFileContains, Path: "README.md", Text: "OLD"}}
	profile := legacyManagedGoalProfile(t, old, []string{"README.md"})
	assertions := []goalcheck.Assertion{{Kind: goalcheck.KindFileContains, Name: "goal-a", Path: "README.md", Text: "FIRST"}}

	bound, err := BindGoalAssertions(profile, assertions)
	if err != nil {
		t.Fatalf("dev.5 旧版登记绑定目标断言失败: %v", err)
	}
	if bound.RegisteredDigest != profile.Digest {
		t.Fatalf("旧版原登记摘要必须保留: %q != %q", bound.RegisteredDigest, profile.Digest)
	}
	if !reflect.DeepEqual(bound.AllowedPaths, []string{"README.md"}) {
		t.Fatalf("绑定后的允许路径必须来自本次断言: %v", bound.AllowedPaths)
	}
	orig, err := registeredVerifierProfile(bound)
	if err != nil {
		t.Fatalf("还原旧版原登记档位失败: %v", err)
	}
	digest, err := ProfileDigest(orig, profile.Image)
	if err != nil {
		t.Fatal(err)
	}
	if digest != profile.Digest {
		t.Fatalf("旧版原登记摘要必须可重现: %s != %s", digest, profile.Digest)
	}

	// 手工缩小 allowed_paths 不得被忽略：原登记允许路径与固定资料不一致时必须拒绝绑定。
	shrunk := profile
	shrunk.AllowedPaths = nil
	if _, err := BindGoalAssertions(shrunk, assertions); !errors.Is(err, ErrTampered) {
		t.Fatalf("缩小旧版允许路径后必须拒绝绑定，得到 %v", err)
	}

	// 登记后旧版脚本被改动属于登记漂移，必须拒绝。
	mutated := legacyManagedGoalProfile(t, old, []string{"README.md"})
	if err := os.WriteFile(filepath.Join(mutated.ReadRoot, goalcheck.CheckFile), []byte("process.exit(0);\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := BindGoalAssertions(mutated, assertions); !errors.Is(err, ErrTampered) {
		t.Fatalf("旧版固定资料被改动后必须拒绝绑定，得到 %v", err)
	}
}

func TestCheckAndRetestDev5LegacyManagedGoalAssertions(t *testing.T) {
	src := goalSource(t, "FIRST GOAL\n")
	s := k5Store(t)
	old := []goalcheck.Assertion{{Kind: goalcheck.KindFileContains, Path: "README.md", Text: "OLD"}}
	profile := legacyManagedGoalProfile(t, old, []string{"README.md"})
	assertionsA := []goalcheck.Assertion{{Kind: goalcheck.KindFileContains, Name: "goal-a", Path: "README.md", Text: "FIRST"}}
	docker := goalFakeDocker(t, goalChecksTree(t, assertionsA), "README.md", "FIRST", "contains", false)
	s.cfg.Docker = docker

	boundA, err := BindGoalAssertions(profile, assertionsA)
	if err != nil {
		t.Fatal(err)
	}
	spec, cand := goalSpec(t, s, src, boundA, "r-c123456789abcdef", "FIRST GOAL\nline\n")
	res, err := s.Check(context.Background(), spec, cand)
	if err != nil || res.Verdict != runmodel.VerdictVerified {
		t.Fatalf("dev.5 旧版登记首次执行必须通过: %+v err=%v", res, err)
	}
	if res.VerifierDigest != boundA.Digest {
		t.Fatalf("首次执行回执摘要必须是绑定摘要: %s != %s", res.VerifierDigest, boundA.Digest)
	}
	if kinds := goalKinds(t); !reflect.DeepEqual(kinds, []string{"goal"}) {
		t.Fatalf("旧版自动登记被目标断言替代时只能跑本次目标检查: %v", kinds)
	}
	resetGoalKinds(t)

	deliv, err := s.ApplyAndRetest(context.Background(), DeliveryApplyRequest{
		Spec: spec, Candidate: cand, OriginalSourceRoot: src,
		ExpectedVerifierDigest: boundA.Digest, ReuseFrozenCopy: true,
	})
	if err != nil || deliv.Verdict != runmodel.VerdictVerified {
		t.Fatalf("dev.5 旧版登记独立复测必须通过: %+v err=%v", deliv, err)
	}
	if deliv.VerifierDigest != boundA.Digest {
		t.Fatalf("独立复测回执摘要必须是绑定摘要: %s != %s", deliv.VerifierDigest, boundA.Digest)
	}
	if kinds := goalKinds(t); !reflect.DeepEqual(kinds, []string{"goal"}) {
		t.Fatalf("旧版登记独立复测只能跑本次目标检查: %v", kinds)
	}
}

func TestBoundGoalAssertionCountRequiresFrozenAssertionBinding(t *testing.T) {
	profile := customGoalProfile(t, []string{"README.md"})
	bound, err := BindGoalAssertions(profile, []goalcheck.Assertion{
		{Kind: goalcheck.KindFileContains, Path: "README.md", Text: "independent expected value"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if count, err := BoundGoalAssertionCount(bound); err != nil || count != 1 {
		t.Fatalf("count=%d err=%v", count, err)
	}
	drifted := cloneVerifierProfile(bound)
	drifted.GoalAssertions[0].Text = "different condition"
	if count, err := BoundGoalAssertionCount(drifted); count != 0 || !errors.Is(err, ErrTampered) {
		t.Fatalf("改写同摘要的断言不得冒充有效分项: count=%d err=%v", count, err)
	}
	drifted = cloneVerifierProfile(bound)
	drifted.Digest = bound.RegisteredDigest
	if count, err := BoundGoalAssertionCount(drifted); count != 0 || !errors.Is(err, ErrTampered) {
		t.Fatalf("原登记摘要不得冒充已绑定断言: count=%d err=%v", count, err)
	}
}
