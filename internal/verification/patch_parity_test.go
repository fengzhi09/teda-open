package verification

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"teda/internal/runmodel"
)

func newOfflinePatchSpec(t *testing.T, srcDir, checksDir string, runID string, allowed []string) runmodel.RunSpec {
	t.Helper()
	profile := runmodel.VerifierProfile{
		Ref:          "verify-offline-patch",
		Image:        nodeImage,
		Argv:         []string{"node", "/checks/check.js"},
		ReadRoot:     checksDir,
		AllowedPaths: allowed,
	}
	digest, err := ProfileDigest(profile, nodeImage)
	if err != nil {
		t.Fatalf("ProfileDigest: %v", err)
	}
	profile.Digest = digest
	return runmodel.RunSpec{
		Task:       "t-0123456789abcdef",
		Run:        runmodel.RunID(runID),
		Attempt:    1,
		Command:    "cmd-patch-parity",
		GrantEpoch: 1,
		Spec: runmodel.TaskSpec{
			Goal:         "patch parity verification",
			GoalMode:     runmodel.GoalHost,
			Workspace:    runmodel.WorkspaceGrant{Root: srcDir},
			Runtime:      runmodel.RuntimeProfile{Ref: "node", Image: nodeImage, Argv: []string{"node"}, Digest: "rt"},
			Verification: profile,
		},
	}
}

func TestVerifyCandidateRecomputesFromRealTreeAndKeepsBinaryBoundary(t *testing.T) {
	t.Run("tampered_candidate_or_source_detected_on_recompute", func(t *testing.T) {
		s := k5Store(t)
		s.cfg.Docker = fakeDocker(t)
		src := t.TempDir()
		if err := os.WriteFile(filepath.Join(src, "stock.js"), []byte("module.exports = (n) => \"ok\";\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		checks := k5Checks(t, map[string]string{"check.js": "console.log(JSON.stringify({ok:true}));\n"})
		spec := newOfflinePatchSpec(t, src, checks, "r-2123456789abcdef", []string{"stock.js"})

		ctx := context.Background()
		prep, err := s.Prepare(ctx, spec)
		if err != nil {
			t.Fatal(err)
		}
		spec.Baseline, spec.Spec.Workspace.Root = prep.Baseline, prep.Workspace
		if err := os.WriteFile(filepath.Join(prep.Workspace, "stock.js"), []byte("module.exports = (n) => (n < 5 ? \"low\" : \"ok\");\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cand, err := s.Freeze(ctx, spec)
		if err != nil {
			t.Fatal(err)
		}
		// 即使传入错误 PatchDigest，verifyCandidate 也必须从磁盘重算并拒绝。
		forged := cand
		forged.PatchDigest = "0000000000000000000000000000000000000000000000000000000000000000"
		if _, err := s.Check(ctx, spec, forged); !errors.Is(err, ErrTampered) {
			t.Fatalf("forged PatchDigest must return ErrTampered, got %v", err)
		}
		// 直接篡改 source 树中的文件，重算补丁摘要改变，也必须返回 ErrTampered。
		if err := os.WriteFile(filepath.Join(prep.TaskDir, "source", "stock.js"), []byte("tampered\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Check(ctx, spec, cand); !errors.Is(err, ErrTampered) {
			t.Fatalf("tampered source file must return ErrTampered, got %v", err)
		}
	})

	t.Run("binary_diff_preserved_without_fake_text_patch", func(t *testing.T) {
		s := k5Store(t)
		src := t.TempDir()
		if err := os.WriteFile(filepath.Join(src, "asset.bin"), []byte{0x00, 0x01, 0x02}, 0o600); err != nil {
			t.Fatal(err)
		}
		checks := k5Checks(t, map[string]string{"check.js": "console.log(JSON.stringify({ok:true}));\n"})
		spec := newOfflinePatchSpec(t, src, checks, "r-3123456789abcdef", []string{"asset.bin"})

		ctx := context.Background()
		prep, err := s.Prepare(ctx, spec)
		if err != nil {
			t.Fatal(err)
		}
		spec.Baseline, spec.Spec.Workspace.Root = prep.Baseline, prep.Workspace
		if err := os.WriteFile(filepath.Join(prep.Workspace, "asset.bin"), []byte{0x00, 0x09, 0x08}, 0o600); err != nil {
			t.Fatal(err)
		}
		cand, err := s.Freeze(ctx, spec)
		if err != nil {
			t.Fatal(err)
		}
		page, err := s.ReadArtifact(ctx, string(spec.Task), "patch/"+string(cand.ID), 0)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(page.Data), "Binary files a/asset.bin and b/asset.bin differ") {
			t.Fatalf("binary diff marker missing: %q", string(page.Data))
		}
	})
}
