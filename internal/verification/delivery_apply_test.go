package verification

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"teda/internal/runmodel"
)

// fakeDataInspectDocker 是纯数据校验的假 docker CLI：不执行任何被测工程代码，
// 仅解析 -v <dir>:/candidate:ro 挂载参数并用固定字面量核对已应用的只读副本内容，可选在执行中注入篡改。
func fakeDataInspectDocker(t *testing.T, targetFile, mustContain string, mutateDuringRun bool) (string, string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell fake requires /bin/sh")
	}
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}
	capture := filepath.Join(t.TempDir(), "mount.txt")
	script := filepath.Join(t.TempDir(), "fake-docker.sh")
	mutateLine := ""
	if mutateDuringRun {
		mutateLine = "printf '\\n// tamper-mid-check\\n' >> \"$cand_dir/" + targetFile + "\"\n"
	}
	body := `#!/bin/sh
if [ "$1" != "run" ]; then
  exit 0
fi
cand_dir=""
prev=""
for arg in "$@"; do
  if [ "$prev" = "-v" ]; then
    case "$arg" in
      *:/candidate:ro)
        cand_dir="${arg%:/candidate:ro}"
        ;;
    esac
  fi
  prev="$arg"
done
printf '%s\n' "$cand_dir" >> "` + capture + `"
if [ -z "$cand_dir" ] || [ ! -f "$cand_dir/` + targetFile + `" ]; then
  echo '{"ok":false,"reason":"missing mounted applied file"}'
  exit 1
fi
` + mutateLine + `if grep -F -q '` + mustContain + `' "$cand_dir/` + targetFile + `"; then
  echo '{"ok":true}'
  exit 0
fi
echo '{"ok":false,"reason":"expected logic not present in applied independent copy"}'
exit 1
`
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return script, capture
}

func TestApplyAndRetestStockCasesAndFreightIndependentCopy(t *testing.T) {
	t.Run("stock_1_4_5_9_apply_reuse_and_source_untouched", func(t *testing.T) {
		s := k5Store(t)
		dockerBin, capture := fakeDataInspectDocker(t, "stock.js", "n < 5", false)
		s.cfg.Docker = dockerBin

		src := t.TempDir()
		origContent := "module.exports = function stockLabel(n) { return 'ok'; };\n"
		if err := os.WriteFile(filepath.Join(src, "stock.js"), []byte(origContent), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(src, "card.html"), []byte("<div>stock card</div>\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		checks := k5Checks(t, map[string]string{"check.js": "// verifier check\n"})
		spec := newOfflinePatchSpec(t, src, checks, "r-d100000000000001", []string{"stock.js"})
		spec.Spec.Verification.Checks = []runmodel.VerifierCheck{
			{Name: "stock-1", Args: []string{"1"}},
			{Name: "stock-4", Args: []string{"4"}},
			{Name: "stock-5", Args: []string{"5"}},
			{Name: "stock-9", Args: []string{"9"}},
		}
		var err error
		spec.Spec.Verification.Digest, err = ProfileDigest(spec.Spec.Verification, spec.Spec.Verification.Image)
		if err != nil {
			t.Fatal(err)
		}

		ctx := context.Background()
		prep, err := s.Prepare(ctx, spec)
		if err != nil {
			t.Fatalf("Prepare: %v", err)
		}
		spec.Baseline, spec.Spec.Workspace.Root = prep.Baseline, prep.Workspace
		fixedContent := "module.exports = function stockLabel(n) { return n < 5 ? 'low' : 'ok'; };\n"
		if err := os.WriteFile(filepath.Join(prep.Workspace, "stock.js"), []byte(fixedContent), 0o600); err != nil {
			t.Fatal(err)
		}
		cand, err := s.Freeze(ctx, spec)
		if err != nil {
			t.Fatalf("Freeze: %v", err)
		}
		origVer, err := s.Check(ctx, spec, cand)
		if err != nil || origVer.Verdict != runmodel.VerdictVerified {
			t.Fatalf("original Check: %+v err=%v", origVer, err)
		}
		origReportPath := filepath.Join(s.cfg.Root, "tasks", string(spec.Task), "artifacts", "report-"+string(cand.ID)+".json")
		origReportBefore, err := os.ReadFile(origReportPath)
		if err != nil {
			t.Fatal(err)
		}

		// 1. 首次在独立副本应用冻结补丁并复测 1、4、5、9 四例。
		deliv, err := s.ApplyAndRetest(ctx, DeliveryApplyRequest{
			Spec:                   spec,
			Candidate:              cand,
			OriginalSourceRoot:     src,
			ExpectedPatchDigest:    cand.PatchDigest,
			ExpectedVerifierDigest: spec.Spec.Verification.Digest,
		})
		if err != nil {
			t.Fatalf("ApplyAndRetest failed: %v", err)
		}
		if deliv.Verdict != runmodel.VerdictVerified || !deliv.ScopeOK || !deliv.SourceUntouched || deliv.ReusedFrozenCopy {
			t.Fatalf("unexpected delivery result: %+v", deliv)
		}
		if len(deliv.Checks) != 4 || deliv.ReportDigest == "" || deliv.PatchDigest != cand.PatchDigest {
			t.Fatalf("expected 4 checks and bound report digest: %+v", deliv)
		}
		// 挂载的必须位于 delivery/<applyID>/applied，绝不是原工程 src。
		mountsRaw, err := os.ReadFile(capture)
		if err != nil {
			t.Fatal(err)
		}
		mounts := strings.Split(strings.TrimSpace(string(mountsRaw)), "\n")
		lastMount := mounts[len(mounts)-1]
		if !strings.Contains(lastMount, filepath.Join("delivery", deliv.ApplyID, "applied")) || strings.HasPrefix(lastMount, src) {
			t.Fatalf("delivery check must mount isolated applied dir, got %q", lastMount)
		}
		// 原工程零写入、原验收报告完整保留。
		gotSrc, err := os.ReadFile(filepath.Join(src, "stock.js"))
		if err != nil || string(gotSrc) != origContent {
			t.Fatalf("original source repo was mutated: err=%v got=%q", err, gotSrc)
		}
		origReportAfter, err := os.ReadFile(origReportPath)
		if err != nil || string(origReportAfter) != string(origReportBefore) {
			t.Fatal("original verification report must remain untouched")
		}

		// 2. 复用已封存独立副本复测：核验一致后复用并产出同样通过结果。
		reused, err := s.ApplyAndRetest(ctx, DeliveryApplyRequest{
			Spec:                   spec,
			Candidate:              cand,
			OriginalSourceRoot:     src,
			ExpectedPatchDigest:    cand.PatchDigest,
			ExpectedVerifierDigest: spec.Spec.Verification.Digest,
			ApplyID:                deliv.ApplyID,
			ReuseFrozenCopy:        true,
		})
		if err != nil {
			t.Fatalf("ApplyAndRetest reuse failed: %v", err)
		}
		if reused.Verdict != runmodel.VerdictVerified || !reused.ReusedFrozenCopy || !reused.SourceUntouched {
			t.Fatalf("expected reused verified delivery: %+v", reused)
		}

		// 3. 篡改已封存独立副本后再次复用 -> 必须报 ErrTampered 拒绝！
		sealedFile := filepath.Join(s.cfg.Root, "tasks", string(spec.Task), string(spec.Run), "delivery", deliv.ApplyID, "applied", "stock.js")
		if err := os.WriteFile(sealedFile, []byte("// tampered\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := s.ApplyAndRetest(ctx, DeliveryApplyRequest{
			Spec:               spec,
			Candidate:          cand,
			OriginalSourceRoot: src,
			ApplyID:            deliv.ApplyID,
			ReuseFrozenCopy:    true,
		}); !errors.Is(err, ErrTampered) {
			t.Fatalf("reusing tampered sealed copy must fail with ErrTampered, got %v", err)
		}
	})

	t.Run("independent_freight_project_apply_and_retest", func(t *testing.T) {
		s := k5Store(t)
		dockerBin, _ := fakeDataInspectDocker(t, "freight.js", "weight > 10", false)
		s.cfg.Docker = dockerBin

		src := t.TempDir()
		if err := os.WriteFile(filepath.Join(src, "freight.js"), []byte("module.exports = (weight) => 8;\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		checks := k5Checks(t, map[string]string{"check.js": "// freight verifier\n"})
		spec := newOfflinePatchSpec(t, src, checks, "r-d200000000000002", []string{"freight.js"})
		spec.Spec.Verification.Checks = []runmodel.VerifierCheck{{Name: "freight-tier"}}
		var err error
		spec.Spec.Verification.Digest, err = ProfileDigest(spec.Spec.Verification, spec.Spec.Verification.Image)
		if err != nil {
			t.Fatal(err)
		}

		ctx := context.Background()
		prep, err := s.Prepare(ctx, spec)
		if err != nil {
			t.Fatal(err)
		}
		spec.Baseline, spec.Spec.Workspace.Root = prep.Baseline, prep.Workspace
		if err := os.WriteFile(filepath.Join(prep.Workspace, "freight.js"), []byte("module.exports = (weight) => (weight > 10 ? 15 : 8);\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cand, err := s.Freeze(ctx, spec)
		if err != nil {
			t.Fatal(err)
		}
		deliv, err := s.ApplyAndRetest(ctx, DeliveryApplyRequest{
			Spec:               spec,
			Candidate:          cand,
			OriginalSourceRoot: src,
		})
		if err != nil || deliv.Verdict != runmodel.VerdictVerified || !deliv.SourceUntouched {
			t.Fatalf("freight ApplyAndRetest failed: res=%+v err=%v", deliv, err)
		}
		rawSrc, _ := os.ReadFile(filepath.Join(src, "freight.js"))
		if string(rawSrc) != "module.exports = (weight) => 8;\n" {
			t.Fatalf("freight original repo mutated: %q", rawSrc)
		}
	})
}

func TestApplyAndRetestRejectsDriftScopeBinaryHarnessAndMidRunTamper(t *testing.T) {
	ctx := context.Background()

	t.Run("source_changed_after_baseline_rejected", func(t *testing.T) {
		s := k5Store(t)
		dockerBin, _ := fakeDataInspectDocker(t, "stock.js", "n < 5", false)
		s.cfg.Docker = dockerBin

		src := t.TempDir()
		if err := os.WriteFile(filepath.Join(src, "stock.js"), []byte("return 'ok';\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		checks := k5Checks(t, map[string]string{"check.js": "// ok\n"})
		spec := newOfflinePatchSpec(t, src, checks, "r-d300000000000003", []string{"stock.js"})
		prep, err := s.Prepare(ctx, spec)
		if err != nil {
			t.Fatal(err)
		}
		spec.Baseline, spec.Spec.Workspace.Root = prep.Baseline, prep.Workspace
		if err := os.WriteFile(filepath.Join(prep.Workspace, "stock.js"), []byte("return n < 5 ? 'low' : 'ok';\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cand, err := s.Freeze(ctx, spec)
		if err != nil {
			t.Fatal(err)
		}
		// 原工程在冻结后被外部修改 -> 拒绝应用！
		if err := os.WriteFile(filepath.Join(src, "stock.js"), []byte("return 'external-edit';\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := s.ApplyAndRetest(ctx, DeliveryApplyRequest{
			Spec:               spec,
			Candidate:          cand,
			OriginalSourceRoot: src,
		}); !errors.Is(err, ErrSourceChanged) {
			t.Fatalf("expected ErrSourceChanged on drifted source repo, got %v", err)
		}
	})

	t.Run("out_of_scope_change_rejected", func(t *testing.T) {
		s := k5Store(t)
		dockerBin, _ := fakeDataInspectDocker(t, "stock.js", "n < 5", false)
		s.cfg.Docker = dockerBin

		src := t.TempDir()
		if err := os.WriteFile(filepath.Join(src, "stock.js"), []byte("return 'ok';\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		checks := k5Checks(t, map[string]string{"check.js": "// ok\n"})
		spec := newOfflinePatchSpec(t, src, checks, "r-d400000000000004", []string{"stock.js"})
		prep, err := s.Prepare(ctx, spec)
		if err != nil {
			t.Fatal(err)
		}
		spec.Baseline, spec.Spec.Workspace.Root = prep.Baseline, prep.Workspace
		if err := os.WriteFile(filepath.Join(prep.Workspace, "stock.js"), []byte("return n < 5 ? 'low' : 'ok';\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(prep.Workspace, "escape.txt"), []byte("outside allowed paths\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cand, err := s.Freeze(ctx, spec)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.ApplyAndRetest(ctx, DeliveryApplyRequest{
			Spec:               spec,
			Candidate:          cand,
			OriginalSourceRoot: src,
		}); !errors.Is(err, ErrScopeExceeded) {
			t.Fatalf("expected ErrScopeExceeded for out-of-scope file, got %v", err)
		}
	})

	t.Run("binary_patch_rejected", func(t *testing.T) {
		s := k5Store(t)
		dockerBin, _ := fakeDataInspectDocker(t, "blob.bin", "x", false)
		s.cfg.Docker = dockerBin

		src := t.TempDir()
		if err := os.WriteFile(filepath.Join(src, "blob.bin"), []byte{0x00, 0x01, 0x02}, 0o600); err != nil {
			t.Fatal(err)
		}
		checks := k5Checks(t, map[string]string{"check.js": "// ok\n"})
		spec := newOfflinePatchSpec(t, src, checks, "r-d500000000000005", []string{"blob.bin"})
		prep, err := s.Prepare(ctx, spec)
		if err != nil {
			t.Fatal(err)
		}
		spec.Baseline, spec.Spec.Workspace.Root = prep.Baseline, prep.Workspace
		if err := os.WriteFile(filepath.Join(prep.Workspace, "blob.bin"), []byte{0x00, 0x09, 0x08}, 0o600); err != nil {
			t.Fatal(err)
		}
		cand, err := s.Freeze(ctx, spec)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.ApplyAndRetest(ctx, DeliveryApplyRequest{
			Spec:               spec,
			Candidate:          cand,
			OriginalSourceRoot: src,
		}); !errors.Is(err, ErrUnsupported) {
			t.Fatalf("expected ErrUnsupported for binary patch, got %v", err)
		}
	})

	t.Run("harness_drift_is_inconclusive", func(t *testing.T) {
		s := k5Store(t)
		dockerBin, _ := fakeDataInspectDocker(t, "stock.js", "n < 5", false)
		s.cfg.Docker = dockerBin

		src := t.TempDir()
		if err := os.WriteFile(filepath.Join(src, "stock.js"), []byte("return 'ok';\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		checks := k5Checks(t, map[string]string{"check.js": "// v1\n"})
		spec := newOfflinePatchSpec(t, src, checks, "r-d600000000000006", []string{"stock.js"})
		prep, err := s.Prepare(ctx, spec)
		if err != nil {
			t.Fatal(err)
		}
		spec.Baseline, spec.Spec.Workspace.Root = prep.Baseline, prep.Workspace
		if err := os.WriteFile(filepath.Join(prep.Workspace, "stock.js"), []byte("return n < 5 ? 'low' : 'ok';\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cand, err := s.Freeze(ctx, spec)
		if err != nil {
			t.Fatal(err)
		}
		// 验收测试树在登记后被改 -> 不得通过，必须 inconclusive。
		if err := os.WriteFile(filepath.Join(checks, "check.js"), []byte("// mutated\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		res, err := s.ApplyAndRetest(ctx, DeliveryApplyRequest{
			Spec:               spec,
			Candidate:          cand,
			OriginalSourceRoot: src,
		})
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if res.Verdict != runmodel.VerdictInconclusive {
			t.Fatalf("drifted harness must yield inconclusive, got %+v", res)
		}
	})

	t.Run("mid_run_tamper_in_applied_copy_is_inconclusive", func(t *testing.T) {
		s := k5Store(t)
		dockerBin, _ := fakeDataInspectDocker(t, "stock.js", "n < 5", true)
		s.cfg.Docker = dockerBin

		src := t.TempDir()
		if err := os.WriteFile(filepath.Join(src, "stock.js"), []byte("return 'ok';\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		checks := k5Checks(t, map[string]string{"check.js": "// v1\n"})
		spec := newOfflinePatchSpec(t, src, checks, "r-d700000000000007", []string{"stock.js"})
		prep, err := s.Prepare(ctx, spec)
		if err != nil {
			t.Fatal(err)
		}
		spec.Baseline, spec.Spec.Workspace.Root = prep.Baseline, prep.Workspace
		if err := os.WriteFile(filepath.Join(prep.Workspace, "stock.js"), []byte("return n < 5 ? 'low' : 'ok';\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cand, err := s.Freeze(ctx, spec)
		if err != nil {
			t.Fatal(err)
		}
		res, err := s.ApplyAndRetest(ctx, DeliveryApplyRequest{
			Spec:               spec,
			Candidate:          cand,
			OriginalSourceRoot: src,
		})
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if res.Verdict != runmodel.VerdictInconclusive {
			t.Fatalf("mid-run tampered applied copy must yield inconclusive, got %+v", res)
		}
	})
}
