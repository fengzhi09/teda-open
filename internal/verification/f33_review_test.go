package verification

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"teda/internal/runmodel"
)

// TestV36CandidateEntryAndInlineStayInconclusive：候选入口、inline 代码与空 argv 都不能被判通过，
// 且在启动容器之前就结束。入口形状使档位摘要无法计算时返回带拒绝原因的 error，其余为 inconclusive，都不是 verified。
func TestV36CandidateEntryAndInlineStayInconclusive(t *testing.T) {
	checks := k5Checks(t, map[string]string{"check.js": "process.exit(0);\n", "evil.js": "process.exit(0);\n"})
	for _, argv := range [][]string{
		{"/candidate/evil.js"}, {"node", "/candidate/evil.js"}, {"/checks/../candidate/evil.js"},
		{"node", "-e", "process.exit(0)"}, {"sh", "-c", "exit 0"}, {"node", "-e", "process.exit(0)", "/checks/check.js"},
		{"/checks/missing.js"}, nil,
	} {
		for _, exitOnly := range []bool{true, false} {
			res, err := runCheckThroughStore(t, nodeImage, argv, checks, exitOnly)
			text := res.Reason
			if err != nil {
				if res.Verdict != "" || res.VerifierDigest != "" {
					t.Fatalf("argv %q exitOnly=%v: an error must not carry a result: %+v, %v", argv, exitOnly, res, err)
				}
				text = err.Error()
			} else if res.Verdict != runmodel.VerdictInconclusive || res.VerifierDigest == "" {
				t.Fatalf("argv %q exitOnly=%v: must be inconclusive with the frozen digest, got %+v, %v", argv, exitOnly, res, err)
			}
			if !strings.Contains(text, "exit-only profile rejected") && !strings.Contains(text, "ExitOnly") && !strings.Contains(text, "verifier profile has no argv") {
				t.Fatalf("argv %q exitOnly=%v: reason must name the rejected entry, got %q", argv, exitOnly, text)
			}
			if _, statErr := os.Stat(os.Getenv("TEDA_FAKE_DOCKER_CAPTURE") + ".run"); !os.IsNotExist(statErr) {
				t.Fatalf("argv %q exitOnly=%v must not reach docker run", argv, exitOnly)
			}
		}
	}
}

// TestV36TestTreeDriftBeforeCheckIsInconclusive：登记后、Check 之前测试树被改，冻结副本的摘要不等于已登记摘要，
// 结论是 inconclusive，不运行任何测试，也不采纳新内容。
func TestV36TestTreeDriftBeforeCheckIsInconclusive(t *testing.T) {
	live := k5Checks(t, map[string]string{"check.js": "process.exit(0);\n"})
	s := k5Store(t)
	s.cfg.Docker = fakeDocker(t)
	ctx := context.Background()
	spec := checkSpec(t, nodeImage, []string{"node", "/checks/check.js"}, live, true)
	prep, err := s.Prepare(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	spec.Baseline, spec.Spec.Workspace.Root = prep.Baseline, prep.Workspace
	cand, err := s.Freeze(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(live, "added.js"), []byte("process.exit(0);\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	res, err := s.Check(ctx, spec, cand)
	if err != nil || res.Verdict != runmodel.VerdictInconclusive || !strings.HasPrefix(res.Reason, "verifier harness digest differs from registered profile") || res.VerifierDigest == "" || res.VerifierDigest == spec.Spec.Verification.Digest {
		t.Fatalf("drifted test tree: %+v, %v", res, err)
	}
	if _, statErr := os.Stat(os.Getenv("TEDA_FAKE_DOCKER_CAPTURE") + ".run"); !os.IsNotExist(statErr) {
		t.Fatal("a test tree that differs from the registered profile must not run")
	}
}

// TestF33CandidateEntryRefusedByEntryShapeAlone 证明“候选不能当判定入口”由入口形状单独保证，
// 不依赖 trustedCommand 对参数的整串拒绝：入口必须落在 /checks 下，候选入口全部被拒。
func TestF33CandidateEntryRefusedByEntryShapeAlone(t *testing.T) {
	for _, argv := range [][]string{
		{"/candidate/evil.js"},
		{"node", "/candidate/evil.js"},
		{"/checks/../candidate/evil.js"},
		{"node", "-e", "inline"},
		{"node", "--eval", "inline"},
	} {
		if _, err := exitOnlyEntry(argv); err == nil {
			t.Fatalf("argv %q must be refused by the entry shape alone", argv)
		}
	}
	// 受信入口之后的参数只是脚本数据：node 的选项必须写在脚本路径之前，
	// 因此 script.js 之后的 -e 不会变成 inline 代码执行。
	if rel, err := exitOnlyEntry([]string{"node", "/checks/check.js", "-e", "inline"}); err != nil || rel != "check.js" {
		t.Fatalf("arguments after the trusted script path are script data, got rel=%q err=%v", rel, err)
	}
	// 受信入口形态仍然被接受。
	rel, err := exitOnlyEntry([]string{"node", "/checks/check.js", "/candidate/stock.js"})
	if err != nil || rel != "check.js" {
		t.Fatalf("trusted entry with a data argument must stay acceptable: rel=%q err=%v", rel, err)
	}
}

// TestF33LegacyBareArgvNormalizesToSameCommand 证明旧版裸脚本 argv 与显式完整命令规范化为同一条命令，
// 不会出现 node node，且规范化前必须先确认脚本是测试树内的普通文件。
func TestF33LegacyBareArgvNormalizesToSameCommand(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "check.js"), []byte("process.exit(0);\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	got, err := NormalizeCheckArgv([]string{"/checks/check.js"}, dir)
	if err != nil {
		t.Fatalf("legacy argv must normalize: %v", err)
	}
	if len(got) != 2 || got[0] != "node" || got[1] != "/checks/check.js" {
		t.Fatalf("legacy argv must normalize to [node /checks/check.js], got %q", got)
	}
	explicit, err := NormalizeCheckArgv([]string{"node", "/checks/check.js"}, dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(explicit) != 2 || explicit[0] != "node" || explicit[1] != "/checks/check.js" {
		t.Fatalf("explicit argv must stay unchanged, got %q", explicit)
	}
	if got[0] == "node" && got[1] == "node" {
		t.Fatal("normalization must not produce node node")
	}
	// 测试树内没有该脚本时拒绝规范化。
	if _, err := NormalizeCheckArgv([]string{"/checks/check.js"}, t.TempDir()); err == nil {
		t.Fatal("legacy argv without a trusted script in the tree must be refused")
	}
}

// TestF33FrozenTestTreeDigestMatchesSourceStamp 证明冻结副本与源测试树的内容摘要一致，
// 冻结前后 stamp 相同，验收器摘要与报告里的检查树摘要指向同一份内容。
func TestF33FrozenTestTreeDigestMatchesSourceStamp(t *testing.T) {
	s := k5Store(t)
	dir := k5Checks(t, map[string]string{"check.js": "process.exit(0);\n"})
	before, err := s.buildManifest(dir)
	if err != nil {
		t.Fatal(err)
	}
	runDir := filepath.Join(s.cfg.Root, "tasks", "t-0123456789abcdef", "r-0123456789abcdef")
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		t.Fatal(err)
	}
	frozenPath, frozenDigest, err := s.snapshotChecks(context.Background(), runDir, dir)
	if err != nil {
		t.Fatal(err)
	}
	if frozenDigest != before.Digest() {
		t.Fatalf("frozen test tree digest %s must equal source digest %s", frozenDigest, before.Digest())
	}
	after, err := s.buildManifest(frozenPath)
	if err != nil {
		t.Fatal(err)
	}
	if after.Digest() != before.Digest() {
		t.Fatalf("frozen copy digest %s must equal source digest %s", after.Digest(), before.Digest())
	}
	// 档位摘要覆盖测试树内容：内容变化必须改变摘要。
	profile := runmodel.VerifierProfile{Ref: "v", Argv: []string{"node", "/checks/check.js"}, ReadRoot: dir}
	d1, err := ProfileDigest(profile, "img")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "check.js"), []byte("process.exit(1);\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	d2, err := ProfileDigest(profile, "img")
	if err != nil {
		t.Fatal(err)
	}
	if d1 == d2 {
		t.Fatal("verifier digest must bind the test tree content")
	}
}
