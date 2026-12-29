package verification

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"teda/internal/patchtext"
	"teda/internal/runmodel"
)

func TestReadBoundArtifactMultiPageAndTamperRejection(t *testing.T) {
	s := k5Store(t)
	s.cfg.Docker = fakeDocker(t)

	src := t.TempDir()
	// 构造超过 64KiB 的文本补丁，覆盖跨页读取与分页中途篡改拦截。
	bigBefore := strings.Repeat("old-line-0123456789abcdef0123456789abcdef\n", 2000)
	bigAfter := strings.Repeat("new-line-0123456789abcdef0123456789abcdef\n", 2000)
	if err := os.WriteFile(filepath.Join(src, "stock.js"), []byte(bigBefore), 0o600); err != nil {
		t.Fatal(err)
	}
	checks := k5Checks(t, map[string]string{"check.js": "console.log(JSON.stringify({ok:true}));\n"})
	spec := newOfflinePatchSpec(t, src, checks, "r-a123456789abcdef", []string{"stock.js"})

	ctx := context.Background()
	prep, err := s.Prepare(ctx, spec)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	spec.Baseline, spec.Spec.Workspace.Root = prep.Baseline, prep.Workspace
	if err := os.WriteFile(filepath.Join(prep.Workspace, "stock.js"), []byte(bigAfter), 0o600); err != nil {
		t.Fatal(err)
	}
	cand, err := s.Freeze(ctx, spec)
	if err != nil {
		t.Fatalf("Freeze: %v", err)
	}
	res, err := s.Check(ctx, spec, cand)
	if err != nil || res.Verdict != runmodel.VerdictVerified {
		t.Fatalf("Check = %+v, err = %v", res, err)
	}

	patchBinding := ArtifactBinding{
		TaskID:         string(spec.Task),
		Ref:            "patch/" + string(cand.ID),
		Kind:           "patch",
		CandidateID:    cand.ID,
		Run:            cand.Run,
		Baseline:       cand.Baseline,
		BaselineDigest: cand.BaselineDigest,
		TreeDigest:     cand.TreeDigest,
		PatchDigest:    cand.PatchDigest,
	}

	// 1. 多页补丁逐页核对并通过，拼接后摘要与 cand.PatchDigest 一致。
	var fullPatch bytes.Buffer
	var offset uint64
	pages := 0
	for {
		vp, err := s.ReadBoundArtifact(ctx, patchBinding, offset)
		if err != nil {
			t.Fatalf("ReadBoundArtifact patch page %d (offset=%d): %v", pages, offset, err)
		}
		if vp.PatchDigest != cand.PatchDigest || vp.ContentDigest != cand.PatchDigest || vp.Run != cand.Run || vp.CandidateID != cand.ID {
			t.Fatalf("confirmed binding mismatch: %+v", vp)
		}
		fullPatch.Write(vp.Page.Data)
		pages++
		if vp.Page.EOF {
			break
		}
		offset = vp.Page.Next
	}
	if pages < 2 {
		t.Fatalf("expected multi-page patch (>64KiB), got %d page(s)", pages)
	}
	if got := patchtext.Digest(fullPatch.Bytes()); got != cand.PatchDigest {
		t.Fatalf("reassembled patch digest = %s, want %s", got, cand.PatchDigest)
	}

	// 2. 偏移超出 EOF 仍返回合法空页，且同样核对内容。
	eofPage, err := s.ReadBoundArtifact(ctx, patchBinding, uint64(fullPatch.Len())+1024)
	if err != nil || !eofPage.Page.EOF || len(eofPage.Page.Data) != 0 {
		t.Fatalf("EOF offset page = %+v, err = %v", eofPage, err)
	}

	// 3. 报告正常核对通过并返回 verdict 与绑定摘要。
	reportBinding := ArtifactBinding{
		TaskID:         string(spec.Task),
		Ref:            res.Report,
		Kind:           "report",
		CandidateID:    cand.ID,
		Run:            cand.Run,
		Baseline:       cand.Baseline,
		BaselineDigest: cand.BaselineDigest,
		TreeDigest:     cand.TreeDigest,
		PatchDigest:    cand.PatchDigest,
		VerifierDigest: res.VerifierDigest,
	}
	repPage, err := s.ReadBoundArtifact(ctx, reportBinding, 0)
	if err != nil {
		t.Fatalf("ReadBoundArtifact report: %v", err)
	}
	if repPage.ReportVerdict != runmodel.VerdictVerified || repPage.VerifierDigest != res.VerifierDigest || repPage.PatchDigest != cand.PatchDigest ||
		!IsSHA256Hex(res.ReportDigest) || repPage.ContentDigest != res.ReportDigest {
		t.Fatalf("unexpected report binding: %+v", repPage)
	}

	// 4. 错绑检查：错误的 run / patch_digest / verifier_digest / candidate_id 一律拒绝。
	badRun := patchBinding
	badRun.Run = "r-ffffffffffffffff"
	if _, err := s.ReadBoundArtifact(ctx, badRun, 0); !errors.Is(err, ErrTampered) {
		t.Fatalf("wrong run must fail with ErrTampered, got %v", err)
	}
	badDigest := patchBinding
	badDigest.PatchDigest = strings.Repeat("0", 64)
	if _, err := s.ReadBoundArtifact(ctx, badDigest, 0); !errors.Is(err, ErrTampered) {
		t.Fatalf("wrong patch_digest must fail with ErrTampered, got %v", err)
	}
	badVer := reportBinding
	badVer.VerifierDigest = strings.Repeat("1", 64)
	if _, err := s.ReadBoundArtifact(ctx, badVer, 0); !errors.Is(err, ErrTampered) {
		t.Fatalf("wrong verifier_digest must fail with ErrTampered, got %v", err)
	}
	badRef := patchBinding
	badRef.Ref = "patch/cand-" + strings.Repeat("a", 32)
	if _, err := s.ReadBoundArtifact(ctx, badRef, 0); !errors.Is(err, ErrTampered) {
		t.Fatalf("mismatched ref candidate must fail with ErrTampered, got %v", err)
	}

	// 5. 分页中途替换磁盘补丁文件：读取第 2 页时立即拦截！
	artDir := filepath.Join(s.cfg.Root, "tasks", string(spec.Task), "artifacts")
	patchPath := filepath.Join(artDir, "patch-"+string(cand.ID)+".txt")
	tamperedPatch := append([]byte(nil), fullPatch.Bytes()...)
	tamperedPatch[0] ^= 0x01
	if err := os.WriteFile(patchPath, tamperedPatch, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReadBoundArtifact(ctx, patchBinding, ArtifactPageSize); !errors.Is(err, ErrTampered) {
		t.Fatalf("tampered patch on page 2 must fail with ErrTampered, got %v", err)
	}
	// 超出 EOF 偏移也必须拒绝已篡改文件。
	if _, err := s.ReadBoundArtifact(ctx, patchBinding, uint64(len(tamperedPatch))+10); !errors.Is(err, ErrTampered) {
		t.Fatalf("tampered patch past EOF must fail with ErrTampered, got %v", err)
	}

	// 6. 替换报告内容为旧 run / 错 patch_digest / 伪造 JSON -> 一律拒绝。
	reportPath := filepath.Join(artDir, "report-"+string(cand.ID)+".json")
	if err := os.Chmod(reportPath, 0o600); err != nil {
		t.Fatal(err)
	}
	var repObj map[string]any
	if err := json.Unmarshal(repPage.Page.Data, &repObj); err != nil {
		t.Fatal(err)
	}
	repObj["run"] = "r-0000000000000000"
	badRepBytes, _ := json.Marshal(repObj)
	if err := os.WriteFile(reportPath, badRepBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReadBoundArtifact(ctx, reportBinding, 0); !errors.Is(err, ErrTampered) {
		t.Fatalf("report with swapped run must fail with ErrTampered, got %v", err)
	}

	// 7. 符号链接替换产物文件 -> 拒绝。
	if err := os.Remove(patchPath); err != nil {
		t.Fatal(err)
	}
	decoy := filepath.Join(t.TempDir(), "decoy.txt")
	if err := os.WriteFile(decoy, fullPatch.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(decoy, patchPath); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReadBoundArtifact(ctx, patchBinding, 0); !errors.Is(err, ErrTampered) {
		t.Fatalf("symlink artifact must fail with ErrTampered, got %v", err)
	}

	// 8. 伪造文件缺失 candidate manifest -> 拒绝。
	_ = os.Remove(patchPath)
	if err := os.WriteFile(patchPath, fullPatch.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	manifestPath := filepath.Join(artDir, "candidate-"+string(cand.ID)+".manifest.json")
	if err := os.Chmod(manifestPath, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(manifestPath); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReadBoundArtifact(ctx, patchBinding, 0); !errors.Is(err, ErrTampered) {
		t.Fatalf("missing candidate manifest must fail with ErrTampered, got %v", err)
	}
}
