package verification

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"teda/internal/runmodel"
)

const nodeImage = "node@sha256:115c0283a4266dd3efe6c0cd3841738842d8fd66fb8b4fd2eebbaee2ff7d27b8"

// TestPrepareFreezeRealDockerVerification 用真实 Docker 验收：原始 stock.js 被拒，修复版通过，额外文件越界，篡改失效。
func TestPrepareFreezeRealDockerVerification(t *testing.T) {
	if _, err := os.Stat("/var/run/docker.sock"); err != nil {
		t.Skip("docker socket not available")
	}
	root := t.TempDir()
	os.Chmod(root, 0o700)
	t.Cleanup(func() {
		filepath.WalkDir(root, func(p string, d fs.DirEntry, _ error) error { os.Chmod(p, 0o700); return nil })
	})
	s, err := New(Config{Root: root, Timeout: 2 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	checks, _ := filepath.Abs(filepath.Join("..", "..", "testdata", "l2-stock", "checks"))
	source, _ := filepath.Abs(filepath.Join("..", "..", "testdata", "l2-stock", "source"))
	profile := runmodel.VerifierProfile{Ref: "verify-stock-v1", Image: nodeImage, Argv: []string{"node", "/checks/test-stock.js"}, ReadRoot: checks,
		AllowedPaths: []string{"stock.js"}, Checks: []runmodel.VerifierCheck{{Name: "stock-4", Args: []string{"4"}}, {Name: "stock-5", Args: []string{"5"}}}}
	profile.Digest, err = ProfileDigest(profile, nodeImage)
	if err != nil {
		t.Fatal(err)
	}
	spec := runmodel.RunSpec{Task: "t-0123456789abcdef", Run: "r-0123456789abcdef", Attempt: 1, Command: "c", GrantEpoch: 1,
		Spec: runmodel.TaskSpec{Goal: "库存小于5时显示库存紧张", GoalMode: runmodel.GoalHost,
			Workspace:    runmodel.WorkspaceGrant{Root: source},
			Runtime:      runmodel.RuntimeProfile{Ref: "node", Image: nodeImage, Argv: []string{"node"}, Digest: "rt"},
			Verification: profile}}
	ctx := context.Background()
	orig := spec
	prep, err := s.Prepare(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	spec.Baseline = prep.Baseline
	spec.Spec.Workspace.Root = prep.Workspace
	if err := spec.Validate(); err != nil {
		t.Fatal(err)
	}
	sourceDigest, _ := s.buildManifest(source)

	// 原始 stock.js：两例验收都应失败
	cand, err := s.Freeze(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.Check(ctx, spec, cand)
	if err != nil || res.Verdict != runmodel.VerdictRejected || len(res.Reason) == 0 {
		t.Fatalf("original must be rejected: %v %+v", err, res)
	}
	if !strings.Contains(res.Reason, "check stock-4 failed") {
		t.Fatalf("stock-4 must fail first: %s", res.Reason)
	}
	if res.VerifierDigest != profile.Digest {
		t.Fatalf("verifier digest must bind profile: %s", res.VerifierDigest)
	}
	page, err := s.ReadArtifact(ctx, string(spec.Task), res.Report, 0)
	if err != nil || len(page.Data) == 0 || !strings.Contains(string(page.Data), `"stock-4"`) {
		t.Fatalf("report artifact: %v %s", err, page.Data)
	}
	if _, err := s.ReadArtifact(ctx, string(spec.Task), "patch/../etc/passwd", 0); !errors.Is(err, ErrInvalid) {
		t.Fatalf("path escape must be refused, got %v", err)
	}
	patch, _ := s.ReadArtifact(ctx, string(spec.Task), "patch/"+string(cand.ID), 0)
	if len(patch.Data) != 0 && !strings.Contains(string(patch.Data), "stock.js") {
		t.Fatalf("empty patch expected, got %s", patch.Data)
	}

	// 修复版：新 run，写入修复文件后冻结，两例通过
	fixedSpec := orig
	fixedSpec.Run, fixedSpec.Attempt = "r-1123456789abcdef", 2
	prep2, err := s.Prepare(ctx, fixedSpec)
	if err != nil {
		t.Fatal(err)
	}
	fixedSpec.Baseline, fixedSpec.Spec.Workspace.Root = prep2.Baseline, prep2.Workspace
	fixedPath, _ := filepath.Abs(filepath.Join("..", "..", "testdata", "l2-stock", "fixed", "stock.js"))
	fixed, _ := os.ReadFile(fixedPath)
	if err := os.WriteFile(filepath.Join(prep2.Workspace, "stock.js"), fixed, 0o600); err != nil {
		t.Fatal(err)
	}
	cand2, err := s.Freeze(ctx, fixedSpec)
	if err != nil {
		t.Fatal(err)
	}
	res2, err := s.Check(ctx, fixedSpec, cand2)
	if err != nil || res2.Verdict != runmodel.VerdictVerified {
		t.Fatalf("fixed must verify: %v %+v", err, res2)
	}
	patch2, _ := s.ReadArtifact(ctx, string(spec.Task), "patch/"+string(cand2.ID), 0)
	if !strings.Contains(string(patch2.Data), "+  return stock < 5") {
		t.Fatalf("patch must show the fix: %s", patch2.Data)
	}

	// 篡改候选后重算摘要必须拒绝
	if err := os.Chmod(filepath.Join(prep2.TaskDir, "candidate", "stock.js"), 0o600); err != nil {
		t.Fatal(err)
	}
	if f, err := os.OpenFile(filepath.Join(prep2.TaskDir, "candidate", "stock.js"), os.O_APPEND|os.O_WRONLY, 0); err != nil {
		t.Fatal(err)
	} else {
		f.Write([]byte("\n// tampered\n"))
		f.Close()
	}
	if _, err := s.Check(ctx, fixedSpec, cand2); !errors.Is(err, ErrTampered) {
		t.Fatalf("tampered candidate must be refused, got %v", err)
	}

	// 额外文件越界被拒
	extraSpec := orig
	extraSpec.Run, extraSpec.Attempt = "r-2123456789abcdef", 3
	prep3, _ := s.Prepare(ctx, extraSpec)
	extraSpec.Baseline, extraSpec.Spec.Workspace.Root = prep3.Baseline, prep3.Workspace
	os.WriteFile(filepath.Join(prep3.Workspace, "extra.txt"), []byte("x"), 0o600)
	cand3, err := s.Freeze(ctx, extraSpec)
	if err != nil {
		t.Fatal(err)
	}
	res3, err := s.Check(ctx, extraSpec, cand3)
	if err != nil || res3.Verdict != runmodel.VerdictRejected || !strings.Contains(res3.Reason, "AllowedPaths") {
		t.Fatalf("extra file must be rejected by scope: %v %+v", err, res3)
	}

	// 原工程摘要不变
	after, _ := s.buildManifest(source)
	if sourceDigest.Digest() != after.Digest() {
		t.Fatal("original source tree must be untouched")
	}
}

func TestPrepareRejectsSymlinkAndDetectsChange(t *testing.T) {
	root := t.TempDir()
	os.Chmod(root, 0o700)
	s, _ := New(Config{Root: root})
	src := t.TempDir()
	os.WriteFile(filepath.Join(src, "a.js"), []byte("1"), 0o600)
	os.Symlink("/etc/passwd", filepath.Join(src, "link"))
	spec := runmodel.RunSpec{Task: "t-0123456789abcdef", Run: "r-0123456789abcdef", Spec: runmodel.TaskSpec{Workspace: runmodel.WorkspaceGrant{Root: src}}}
	if _, err := s.Prepare(context.Background(), spec); !errors.Is(err, ErrInvalid) {
		t.Fatalf("symlink must be refused, got %v", err)
	}
	os.Remove(filepath.Join(src, "link"))
	if _, err := s.Prepare(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	big := filepath.Join(src, "big.js")
	os.WriteFile(big, make([]byte, 5<<20), 0o600)
	spec.Run = "r-1123456789abcdef"
	if _, err := s.Prepare(context.Background(), spec); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("oversized file must be refused, got %v", err)
	}
}
