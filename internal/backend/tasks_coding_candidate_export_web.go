package backend

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"teda/internal/uiprotocol"
	"teda/internal/verification"
)

const candidateWebExportFailureFile = "web-export-error.json"

type candidateWebExporter interface {
	ExportCandidateWeb(context.Context, verification.CandidateExportRequest) (verification.CandidateExportResult, error)
}

func (s *Service) candidateWebExporter() candidateWebExporter {
	if s == nil || s.tasks == nil {
		return nil
	}
	for _, v := range []any{s.tasks.cfg.Artifacts, s.tasks.cfg.PreviewReader, s.tasks.cfg.DeliveryApplier} {
		if e, ok := v.(candidateWebExporter); ok && e != nil {
			return e
		}
	}
	return nil
}

func webArtifactOut(meta candidateArtifactMeta) *uiprotocol.TaskCandidateArtifactOut {
	v := candidateArtifactOut(meta)
	return &v
}

func candidateWebExportStepsOK(steps []verification.CandidateExportStep) bool {
	if len(steps) == 0 || len(steps) > 32 {
		return false
	}
	exported := false
	for _, st := range steps {
		if st.ExitCode != 0 {
			return false
		}
		if st.Step == "export" {
			exported = true
		}
	}
	return exported
}

func candidateExportErrToken(err error) (string, string) {
	step, code := "export", "export_failed"
	var ce *verification.CandidateExportError
	if errors.As(err, &ce) {
		step, code = sanitizeExportToken(ce.Step), sanitizeExportToken(ce.Code)
	}
	if step == "" || code == "" {
		step, code = "export", "export_failed"
	}
	return step, code
}

// ExportCodingCandidateWeb 是本机原生受信入口触发的固定 Web 候选导出，与 Android 收据和失败记录分开。
func (s *Service) ExportCodingCandidateWeb(ctx context.Context, args uiprotocol.TaskCandidateExportArgs) (uiprotocol.TaskCandidateExportOut, *uiprotocol.Problem) {
	var out uiprotocol.TaskCandidateExportOut
	if clientChannelOf(ctx) != "native" {
		return out, problem(uiprotocol.CodeAccessDenied, "候选导出只对本机原生受信入口开放。", false)
	}
	if strings.TrimSpace(args.ExpectedVerifierDigest) == "" {
		return out, problem(uiprotocol.CodeInvalidArgument, "候选导出必须显式提供 expected_verifier_digest。", false)
	}
	req := candidateExportRequestFrom(args.TaskCandidateDeliveryArgs)
	guard, prob := s.validateCandidateReadGuard(ctx, req)
	if prob != nil {
		return out, prob
	}
	if prob := s.openCandidateReadFS(ctx, guard); prob != nil {
		return out, prob
	}
	if prob := candidateExportPlatformApproved(guard, uiprotocol.CandidateExportPlatformWeb); prob != nil {
		return out, prob
	}
	if prob := candidateExportPresetCoverage(guard); prob != nil {
		return out, prob
	}
	if prob := s.verifyCandidateExportArtifactFacts(guard, uiprotocol.CandidateExportPlatformWeb); prob != nil {
		return out, prob
	}
	x, prob := candidateExportConfigForPlatform(guard, s.tasks, "网页")
	if prob != nil {
		return out, prob
	}
	if len(guard.verifierDigest) == 0 {
		return out, problem(uiprotocol.CodeRevisionMismatch, "候选导出要求完整验收器摘要绑定。", false)
	}
	exporter := s.candidateWebExporter()
	if exporter == nil {
		return out, taskUnavailable("后台未配置固定 Web 候选导出引擎。")
	}
	out.Binding = guard.deliveryBindingOut()
	out.Platform = uiprotocol.CandidateExportPlatformWeb
	if stream, found, prob := s.loadCandidateWebReceipt(guard, false); prob != nil {
		if stream.File != nil {
			_ = stream.File.Close()
		}
		return out, prob
	} else if found {
		if stream.File != nil {
			_ = stream.File.Close()
		}
		if stream.Meta.Producer != candidateWebExportProducer {
			return out, problem(uiprotocol.CodeConflict, "已存在未带受信导出证明的旧版独立网页 ZIP 收据，不能作为新建导出结果复用，且未覆盖该收据。", false)
		}
		out.Web = webArtifactOut(stream.Meta)
		out.Status, out.Reused = "built_waiting_review", true
		return out, nil
	}
	if fail, ok := s.loadCandidateExportFailureFile(guard, candidateWebExportFailureFile); ok && !args.RetryFailed {
		out.Status = "export_failed"
		out.Web = &uiprotocol.TaskCandidateArtifactOut{
			Status: "export_failed", StatusLabel: "独立网页 ZIP 导出失败",
			Detail: "上次导出在步骤 " + fail.Step + " 失败（" + fail.Code + "）；确认后可显式重试。",
		}
		return out, nil
	}
	key := s.instanceID + "|" + guard.dc.TaskID + "|" + string(guard.dc.Candidate.Run) + "|" +
		string(guard.dc.Candidate.ID) + "|" + guard.dc.Candidate.PatchDigest + "|web"
	candidateExportAttempts.Lock()
	if candidateExportAttempts.active[key] {
		candidateExportAttempts.Unlock()
		return out, problem(uiprotocol.CodeConflict, "当前候选已有进行中的网页导出尝试。", false)
	}
	candidateExportAttempts.active[key] = true
	candidateExportAttempts.Unlock()
	defer func() {
		candidateExportAttempts.Lock()
		delete(candidateExportAttempts.active, key)
		candidateExportAttempts.Unlock()
	}()
	if prob := s.revalidateCandidateExport(ctx, req, guard, x, uiprotocol.CandidateExportPlatformWeb); prob != nil {
		return out, prob
	}
	res, err := exporter.ExportCandidateWeb(ctx, verification.CandidateExportRequest{
		Spec: guard.dc.Spec, Candidate: guard.dc.Candidate, Image: x.Image, ToolchainRoot: x.ToolchainRoot,
		ExpectedPresetDigest: candidateExportExpectedPresetDigest(guard),
	})
	if res.Cleanup != nil {
		defer func() { _ = res.Cleanup() }()
	}
	if err != nil {
		if ctx.Err() != nil {
			return out, deliveryProblem(ctx, ctx.Err())
		}
		if prob := s.revalidateCandidateExport(ctx, req, guard, x, uiprotocol.CandidateExportPlatformWeb); prob != nil {
			return out, prob
		}
		dir, dirErr := ensureCandidateReceiptDir(guard.dc)
		if dirErr != nil {
			return out, deliveryProblem(ctx, dirErr)
		}
		writeCandidateExportFailureFile(dir, guard, err, candidateWebExportFailureFile)
		step, code := candidateExportErrToken(err)
		out.Status = "export_failed"
		out.Web = &uiprotocol.TaskCandidateArtifactOut{
			Status: "export_failed", StatusLabel: "独立网页 ZIP 导出失败",
			Detail: "固定网页导出步骤 " + step + " 失败（" + code + "）。",
		}
		return out, nil
	}
	failResult := func(statusLabel, step, code string) (uiprotocol.TaskCandidateExportOut, *uiprotocol.Problem) {
		if prob := s.revalidateCandidateExport(ctx, req, guard, x, uiprotocol.CandidateExportPlatformWeb); prob != nil {
			return out, prob
		}
		dir, dirErr := ensureCandidateReceiptDir(guard.dc)
		if dirErr != nil {
			return out, deliveryProblem(ctx, dirErr)
		}
		writeCandidateExportFailureFile(dir, guard, &verification.CandidateExportError{Step: step, Code: code}, candidateWebExportFailureFile)
		out.Status = "export_failed"
		out.Web = &uiprotocol.TaskCandidateArtifactOut{Status: "export_failed", StatusLabel: statusLabel}
		return out, nil
	}
	if !verification.IsSHA256Hex(res.SHA256) || res.Size <= 0 || res.Size > codingCandidateMaxWebBytes ||
		res.PackagePath == "" || res.EvidencePath == "" || !validateReceiptText(res.GodotVersion, 120) ||
		!validateExportPresetName(res.Preset) {
		return failResult("独立网页 ZIP 导出结果校验未通过", "output", "output_invalid")
	}
	if !candidateWebExportStepsOK(res.Steps) {
		return failResult("独立网页 ZIP 输出步骤校验未通过", "export", "nonzero_exit")
	}
	dir, err := ensureCandidateReceiptDir(guard.dc)
	if err != nil {
		return out, deliveryProblem(ctx, err)
	}
	stage, err := os.MkdirTemp(dir, ".web-export-stage-")
	if err != nil {
		return out, deliveryProblem(ctx, err)
	}
	defer func() { _ = os.RemoveAll(stage) }()
	_ = os.Chmod(stage, 0o700)
	zipName := "export-" + res.SHA256 + ".zip"
	if !candidateZIPNamePattern.MatchString(zipName) {
		return out, problem(uiprotocol.CodeInvalidArgument, "导出产物标识不合法。", false)
	}
	stagedZip := filepath.Join(stage, "package")
	if sum, n, err := copyPrivateFile(res.PackagePath, stagedZip, res.Size); err != nil || sum != res.SHA256 || n != res.Size || n > codingCandidateMaxWebBytes {
		return failResult("独立网页 ZIP 暂存校验未通过", "output", "output_unreadable")
	}
	zf, err := os.Open(stagedZip)
	if err != nil {
		return out, deliveryProblem(ctx, err)
	}
	zipErr := validateWebZip(zf, res.Size)
	_ = zf.Close()
	if zipErr != nil {
		return failResult("独立网页 ZIP 结构校验未通过", "output", "output_invalid")
	}
	stagedEv := filepath.Join(stage, "evidence")
	evSum, _, err := copyPrivateFile(res.EvidencePath, stagedEv, 2<<20)
	if err != nil || !verification.IsSHA256Hex(evSum) {
		return out, deliveryProblem(ctx, verification.ErrTampered)
	}
	evName := "evidence-" + evSum + ".json"
	builtAt := time.Now().UTC().Format(time.RFC3339)
	epoch := guard.dc.GrantEpoch
	manifest := candidateWebManifest{
		Schema: 1, TaskID: guard.dc.TaskID, Run: string(guard.dc.Candidate.Run),
		CandidateID: string(guard.dc.Candidate.ID), Baseline: string(guard.dc.Candidate.Baseline),
		BaselineDigest: guard.dc.Candidate.BaselineDigest, TreeDigest: guard.dc.Candidate.TreeDigest,
		PatchDigest: guard.dc.Candidate.PatchDigest, PackageName: zipName, PackageSHA256: res.SHA256, PackageSize: res.Size,
		GodotVersion: res.GodotVersion, Toolchain: "web-export-fixed", Preset: res.Preset,
		ReportRef: evName, BuiltAt: builtAt,
		Producer: candidateWebExportProducer, FrozenGrantEpoch: &epoch,
		GoalID: guard.dc.CodingGoalID, GoalRevision: guard.dc.CodingGoalRevision,
		RegisteredVerifierDigest: x.VerifierDigest, EffectiveVerifierDigest: guard.verifierDigest,
		SnapshotDigest: guard.snapshotDigest, ArtifactScopeDigest: candidateArtifactScopeDigest(guard),
	}
	raw, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil || len(raw) > codingCandidateReceiptMaxBytes {
		return out, problem(uiprotocol.CodeInvalidArgument, "导出收据清单无法序列化。", false)
	}
	tmpName := filepath.Join(stage, "web-manifest.json")
	mf, err := os.OpenFile(tmpName, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return out, deliveryProblem(ctx, err)
	}
	_, werr := mf.Write(raw)
	serr := mf.Sync()
	cerr := mf.Close()
	if werr != nil || serr != nil || cerr != nil {
		return out, problem(uiprotocol.CodeInvalidState, "导出收据清单写入失败。", true)
	}
	created := make([]string, 0, 2)
	rollback := func() {
		for i := len(created) - 1; i >= 0; i-- {
			_ = os.Remove(created[i])
		}
	}
	evFinal := filepath.Join(dir, evName)
	if wasCreated, err := publishImmutable(stagedEv, evFinal); err != nil {
		rollback()
		return out, deliveryProblem(ctx, err)
	} else if wasCreated {
		created = append(created, evFinal)
	}
	zipFinal := filepath.Join(dir, zipName)
	if wasCreated, err := publishImmutable(stagedZip, zipFinal); err != nil {
		rollback()
		return out, deliveryProblem(ctx, err)
	} else if wasCreated {
		created = append(created, zipFinal)
	}
	if prob := s.revalidateCandidateExport(ctx, req, guard, x, uiprotocol.CandidateExportPlatformWeb); prob != nil {
		rollback()
		return out, prob
	}
	if err := os.Link(tmpName, filepath.Join(dir, "web-manifest.json")); err != nil {
		rollback()
		if errors.Is(err, fs.ErrExist) {
			return out, problem(uiprotocol.CodeConflict, "已存在独立网页 ZIP 收据清单，拒绝覆盖。", false)
		}
		return out, deliveryProblem(ctx, err)
	}
	stream, found, prob := s.loadCandidateWebReceipt(guard, true)
	if prob != nil {
		_ = os.Remove(filepath.Join(dir, "web-manifest.json"))
		rollback()
		return out, prob
	}
	if !found {
		_ = os.Remove(filepath.Join(dir, "web-manifest.json"))
		rollback()
		return out, problem(uiprotocol.CodeEvidenceUnavailable, "网页导出清单发布后未能通过复核。", false)
	}
	out.Web = webArtifactOut(stream.Meta)
	out.Status = "built_waiting_review"
	return out, nil
}

func (s *Service) candidateWebStatus(guard validatedDeliveryGuard) uiprotocol.TaskCandidateArtifactOut {
	stream, found, prob := s.loadCandidateWebReceipt(guard, true)
	if prob != nil {
		return uiprotocol.TaskCandidateArtifactOut{Status: "invalid", StatusLabel: "独立网页 ZIP 收据校验未通过", Detail: prob.Message}
	}
	if found {
		return candidateArtifactOut(stream.Meta)
	}
	if fail, ok := s.loadCandidateExportFailureFile(guard, candidateWebExportFailureFile); ok {
		return uiprotocol.TaskCandidateArtifactOut{
			Status: "export_failed", StatusLabel: "独立网页 ZIP 导出失败",
			Detail: "固定网页导出步骤 " + fail.Step + " 失败（" + fail.Code + "）。",
		}
	}
	return uiprotocol.TaskCandidateArtifactOut{
		Status: "missing", StatusLabel: "尚无独立网页 ZIP 构建产物",
		Detail: "冻结候选未包含独立网页 ZIP；产物必须由受信验收员在冻结后导出到私有收据目录。",
	}
}
