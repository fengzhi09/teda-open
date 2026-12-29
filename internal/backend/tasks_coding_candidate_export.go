package backend

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"teda/internal/taskruntime"
	"teda/internal/uiprotocol"
	"teda/internal/verification"
)

type candidateExporter interface {
	ExportCandidateAndroid(context.Context, verification.CandidateExportRequest) (verification.CandidateExportResult, error)
}

var candidateExportAttempts = struct {
	sync.Mutex
	active map[string]bool
}{active: map[string]bool{}}

type candidateExportFailure struct {
	Schema         int    `json:"schema"`
	TaskID         string `json:"task_id"`
	Run            string `json:"run"`
	CandidateID    string `json:"candidate_id"`
	Baseline       string `json:"baseline"`
	BaselineDigest string `json:"baseline_digest"`
	TreeDigest     string `json:"tree_digest"`
	PatchDigest    string `json:"patch_digest"`
	VerifierDigest string `json:"verifier_digest"`
	GrantEpoch     uint64 `json:"grant_epoch"`
	Step           string `json:"step"`
	Code           string `json:"code"`
	At             string `json:"at"`
}

func candidateExportRequestFrom(args uiprotocol.TaskCandidateDeliveryArgs) CodingDeliveryPreviewFSRequest {
	return CodingDeliveryPreviewFSRequest{
		ExpectedBackendInstanceID: args.ExpectedBackendInstanceID,
		TaskID:                    args.TaskID,
		ExpectedRun:               args.ExpectedRun,
		ExpectedCandidateID:       args.ExpectedCandidateID,
		ExpectedPatchDigest:       args.ExpectedPatchDigest,
		ExpectedVerifierDigest:    args.ExpectedVerifierDigest,
		ExpectedWorkspaceRef:      args.ExpectedWorkspaceRef,
		ExpectedGoalID:            args.ExpectedGoalID,
	}
}

func (s *Service) candidateExporter() candidateExporter {
	if s == nil || s.tasks == nil {
		return nil
	}
	for _, v := range []any{s.tasks.cfg.Artifacts, s.tasks.cfg.PreviewReader, s.tasks.cfg.DeliveryApplier} {
		if e, ok := v.(candidateExporter); ok && e != nil {
			return e
		}
	}
	return nil
}

func candidateExportBindingMatches(a, b validatedDeliveryGuard) bool {
	ad, bd := a.dc, b.dc
	return ad.TaskID == bd.TaskID && ad.Revision == bd.Revision && ad.GrantEpoch == bd.GrantEpoch &&
		ad.Stage == bd.Stage && ad.CodingGoalID == bd.CodingGoalID && ad.CodingGoalRevision == bd.CodingGoalRevision &&
		ad.SourceRoot == bd.SourceRoot && ad.TaskDir == bd.TaskDir &&
		reflect.DeepEqual(ad.Spec, bd.Spec) && reflect.DeepEqual(ad.Candidate, bd.Candidate) &&
		ad.CandidateContentDigest == bd.CandidateContentDigest && a.verifierDigest == b.verifierDigest &&
		a.snapshotDigest == b.snapshotDigest && a.workspace.Ref == b.workspace.Ref && a.workspace.Root == b.workspace.Root
}

// candidateExportApprovedPlatforms 从受信运行规格中读取已批准平台集合。
// set=false 表示历史运行缺少新版字段，保持既有原生授权路径；set=true 且空集合拒绝一切平台导出。
func candidateExportApprovedPlatforms(dc taskruntime.DeliveryContext) ([]string, bool) {
	if dc.Spec.Spec.CodingSOP == nil || dc.Spec.Spec.CodingSOP.ReviewedPlan == nil {
		return nil, false
	}
	plan := dc.Spec.Spec.CodingSOP.ReviewedPlan
	return plan.ArtifactPlatforms, plan.ArtifactPlatformsSet
}

// reviewArtifactPresetFile 是 Godot 工程固定根导出预设文件名，供审批核对与原生导出共同使用。
const reviewArtifactPresetFile = "export_presets.cfg"

// candidateToolchainProber 由受信验证存储实现，用于原生导出与审批只读核实固定工具链/模板事实。
type candidateToolchainProber interface {
	ProbeCandidateExportToolchain(platform, root, workspaceRoot string) (verification.CandidateExportToolchainFacts, error)
}

func (s *Service) candidateToolchainProber() candidateToolchainProber {
	if s == nil || s.tasks == nil {
		return nil
	}
	for _, v := range []any{s.tasks.cfg.Artifacts, s.tasks.cfg.PreviewReader, s.tasks.cfg.DeliveryApplier} {
		if p, ok := v.(candidateToolchainProber); ok && p != nil {
			return p
		}
	}
	return nil
}

// candidateArtifactScopeDigest 返回新版已签发平台范围的稳定摘要；历史运行缺少字段时返回空串。
func candidateArtifactScopeDigest(g validatedDeliveryGuard) string {
	platforms, set := candidateExportApprovedPlatforms(g.dc)
	if !set {
		return ""
	}
	plan := g.dc.Spec.Spec.CodingSOP.ReviewedPlan
	if plan == nil {
		return ""
	}
	raw, err := json.Marshal(struct {
		Set                  bool
		Platforms            []string
		ReviewRef            string
		ArtifactFactsDigest  string
		BaselinePresetDigest string
		Toolchains           map[string]string
		Templates            map[string]string
	}{true, platforms, plan.ReviewRef, plan.ArtifactFactsDigest, plan.BaselinePresetDigest,
		plan.ArtifactToolchains, plan.ArtifactTemplates})
	if err != nil {
		return ""
	}
	return shortHash("artifact-scope:", string(raw), 32)
}

// validateCandidateArtifactScope 对账收据与本次已批准范围身份（集合、ReviewRef、事实摘要及逐端能力摘要）：
// 历史运行接受旧收据，新版运行必须携带相同摘要，旧批准、另一范围或无范围回执均不得复用。
func validateCandidateArtifactScope(got string, g validatedDeliveryGuard) *uiprotocol.Problem {
	want := candidateArtifactScopeDigest(g)
	if want == "" {
		return nil
	}
	if got != want {
		return problem(uiprotocol.CodeEvidenceUnavailable, "候选收据的已批准范围身份与本次运行不一致或缺少新版范围证明，已拒绝复用。", false)
	}
	return nil
}

// candidateExportExpectedPresetDigest 返回已批准沿用基线预设的冻结字节摘要；写集待冻结配置为空。
func candidateExportExpectedPresetDigest(g validatedDeliveryGuard) string {
	if g.dc.Spec.Spec.CodingSOP == nil || g.dc.Spec.Spec.CodingSOP.ReviewedPlan == nil {
		return ""
	}
	return g.dc.Spec.Spec.CodingSOP.ReviewedPlan.BaselinePresetDigest
}

// candidateExportPresetCoverage 要求新版平台范围要么批准沿用基线预设摘要，要么把 export_presets.cfg 列入批准写集待冻结。
func candidateExportPresetCoverage(g validatedDeliveryGuard) *uiprotocol.Problem {
	platforms, set := candidateExportApprovedPlatforms(g.dc)
	if !set || len(platforms) == 0 {
		return nil
	}
	if candidateExportExpectedPresetDigest(g) != "" {
		return nil
	}
	plan := g.dc.Spec.Spec.CodingSOP.ReviewedPlan
	if plan != nil && slices.Contains(plan.AllowedPaths, reviewArtifactPresetFile) {
		return nil
	}
	return problem(uiprotocol.CodeAccessDenied, "已批准平台实物缺少已核实的基线预设字节摘要，且 export_presets.cfg 不在原批准写集内，拒绝导出。", false)
}

// verifyCandidateExportArtifactFacts 在冻结导出前后及复用旧回执时，逐端比较实际工具链与模板摘要和受审摘要；
// 单端缺模板只拒绝该端，不影响另一平台已构建附件。
func (s *Service) verifyCandidateExportArtifactFacts(guard validatedDeliveryGuard, platform string) *uiprotocol.Problem {
	platforms, set := candidateExportApprovedPlatforms(guard.dc)
	if !set || len(platforms) == 0 {
		return nil
	}
	if !slices.Contains(platforms, platform) {
		return problem(uiprotocol.CodeAccessDenied, "本次已批准方案未包含该平台产物，拒绝候选导出。", false)
	}
	plan := guard.dc.Spec.Spec.CodingSOP.ReviewedPlan
	if plan == nil || guard.workspace == nil || guard.workspace.CandidateExport == nil {
		return problem(uiprotocol.CodeRegistrationChanged, "候选导出缺少受审工具链登记事实，已拒绝。", false)
	}
	prober := s.candidateToolchainProber()
	if prober == nil {
		return problem(uiprotocol.CodeRegistrationChanged, "后台无法只读复验固定工具链与模板，已拒绝候选导出。", false)
	}
	facts, err := prober.ProbeCandidateExportToolchain(platform, guard.workspace.CandidateExport.ToolchainRoot, cleanRealPath(guard.workspace.Root))
	if err != nil {
		return problem(uiprotocol.CodeRegistrationChanged, "该平台固定工具链或模板当前无法核实，拒绝该端导出与回执复用。", false)
	}
	if plan.ArtifactToolchains[platform] == "" || plan.ArtifactTemplates[platform] == "" ||
		facts.ToolchainDigest != plan.ArtifactToolchains[platform] || facts.TemplateDigest != plan.ArtifactTemplates[platform] {
		return problem(uiprotocol.CodeRegistrationChanged, "实际工具链或模板摘要与受审批准不一致，旧批准不能用于当前工具链。", false)
	}
	return nil
}

func candidateExportPlatformApproved(g validatedDeliveryGuard, platform string) *uiprotocol.Problem {
	platforms, set := candidateExportApprovedPlatforms(g.dc)
	if !set {
		return nil
	}
	if platform == "" || !containsString(platforms, platform) {
		if len(platforms) == 0 {
			return problem(uiprotocol.CodeAccessDenied, "本次已批准方案仅交付源码，未承诺平台实物，拒绝候选导出。", false)
		}
		return problem(uiprotocol.CodeAccessDenied, "本次已批准方案未包含该平台产物，拒绝候选导出。", false)
	}
	return nil
}

func candidateExportConfigMatches(a, b *TaskCandidateExportConfig) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.VerifierRef == b.VerifierRef && a.VerifierDigest == b.VerifierDigest &&
		a.Image == b.Image && a.ToolchainRoot == b.ToolchainRoot
}

func (s *Service) revalidateCandidateExport(ctx context.Context, req CodingDeliveryPreviewFSRequest, base validatedDeliveryGuard, pinned *TaskCandidateExportConfig, platform string) *uiprotocol.Problem {
	again, prob := s.validateCandidateReadGuard(ctx, req)
	if prob != nil {
		return prob
	}
	if prob := candidateExportPlatformApproved(again, platform); prob != nil {
		return prob
	}
	if prob := s.verifyCandidateExportArtifactFacts(again, platform); prob != nil {
		return prob
	}
	if !candidateExportBindingMatches(base, again) {
		return problem(uiprotocol.CodeRevisionMismatch, "导出期间候选绑定、授权代次或运行修订已变化，已拒绝发布。", false)
	}
	config, prob := candidateExportConfigFor(again, s.tasks)
	if prob != nil {
		return prob
	}
	if !candidateExportConfigMatches(pinned, config) {
		return problem(uiprotocol.CodeRegistrationChanged, "候选导出受信配置在导出期间发生变化，已拒绝。", false)
	}
	if err := verifyVerifierTreeMatches(again.dc, again.verifierDigest); err != nil {
		return deliveryProblem(ctx, err)
	}
	if prob := s.openCandidateReadFS(ctx, again); prob != nil {
		return prob
	}
	return nil
}

func candidateExportConfigFor(guard validatedDeliveryGuard, t *taskService) (*TaskCandidateExportConfig, *uiprotocol.Problem) {
	return candidateExportConfigForPlatform(guard, t, "Android")
}

func candidateExportConfigForPlatform(guard validatedDeliveryGuard, t *taskService, label string) (*TaskCandidateExportConfig, *uiprotocol.Problem) {
	x := guard.workspace.CandidateExport
	if x == nil {
		return nil, problem(uiprotocol.CodeAccessDenied, "当前工程未显式启用原生 "+label+" 候选导出。", false)
	}
	if x.VerifierRef == "" || x.VerifierRef != guard.dc.Spec.Spec.Verification.Ref ||
		!containsString(guard.workspace.VerifierRefs, x.VerifierRef) || !verification.IsSHA256Hex(x.VerifierDigest) ||
		strings.TrimSpace(x.Image) == "" {
		return nil, problem(uiprotocol.CodeRegistrationChanged, "候选导出受信绑定不完整，已拒绝。", false)
	}
	v := t.verifiers[x.VerifierRef]
	if v == nil || verifierRegisteredDigest(v.Profile) != x.VerifierDigest ||
		verifierRegisteredDigest(guard.dc.Spec.Spec.Verification) != x.VerifierDigest {
		return nil, problem(uiprotocol.CodeRegistrationChanged, "候选导出登记验收器摘要与当前运行不符，已拒绝。", false)
	}
	return x, nil
}

func containsString(list []string, v string) bool {
	for _, s := range list {
		if s == v {
			return true
		}
	}
	return false
}

func ensureCandidateReceiptDir(dc taskruntime.DeliveryContext) (string, error) {
	root := strings.TrimSpace(dc.TaskDir)
	if root == "" {
		return "", fmt.Errorf("%w: task private dir missing", verification.ErrTampered)
	}
	if fi, err := os.Lstat(root); err != nil || !fi.IsDir() || fi.Mode()&fs.ModeSymlink != 0 {
		return "", fmt.Errorf("%w: task private dir invalid", verification.ErrTampered)
	}
	dir := filepath.Join(root, "delivery-receipts", string(dc.Candidate.Run), string(dc.Candidate.ID))
	rel, err := filepath.Rel(root, dir)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%w: receipt path escapes task dir", verification.ErrInvalid)
	}
	cur := root
	for _, seg := range strings.Split(rel, string(filepath.Separator)) {
		cur = filepath.Join(cur, seg)
		if err := os.Mkdir(cur, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
			return "", err
		}
		fi, err := os.Lstat(cur)
		if err != nil || !fi.IsDir() || fi.Mode()&fs.ModeSymlink != 0 {
			return "", fmt.Errorf("%w: receipt dir is not a real directory", verification.ErrTampered)
		}
	}
	return dir, nil
}

func writeCandidateExportFailure(dir string, g validatedDeliveryGuard, err error) {
	writeCandidateExportFailureFile(dir, g, err, "export-error.json")
}

func writeCandidateExportFailureFile(dir string, g validatedDeliveryGuard, err error, fileName string) {
	step, code := "export", "export_failed"
	var ce *verification.CandidateExportError
	if errors.As(err, &ce) {
		step, code = sanitizeExportToken(ce.Step), sanitizeExportToken(ce.Code)
	}
	if step == "" || code == "" {
		step, code = "export", "export_failed"
	}
	f := candidateExportFailure{
		Schema: 1, TaskID: g.dc.TaskID, Run: string(g.dc.Candidate.Run), CandidateID: string(g.dc.Candidate.ID),
		Baseline: string(g.dc.Candidate.Baseline), BaselineDigest: g.dc.Candidate.BaselineDigest,
		TreeDigest: g.dc.Candidate.TreeDigest, PatchDigest: g.dc.Candidate.PatchDigest,
		VerifierDigest: g.verifierDigest, GrantEpoch: g.dc.GrantEpoch, Step: step, Code: code,
		At: time.Now().UTC().Format(time.RFC3339),
	}
	raw, err := json.MarshalIndent(f, "", "  ")
	if err != nil || len(raw) > codingCandidateReceiptMaxBytes {
		return
	}
	tmp := filepath.Join(dir, "."+strings.TrimSuffix(fileName, ".json")+".tmp")
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		_ = os.Remove(tmp)
		return
	}
	if err := os.Rename(tmp, filepath.Join(dir, fileName)); err != nil {
		_ = os.Remove(tmp)
	}
}

func sanitizeExportToken(v string) string {
	if v == "" || len(v) > 64 || strings.TrimSpace(v) != v {
		return ""
	}
	for _, r := range v {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-') {
			return ""
		}
	}
	return v
}

func (s *Service) loadCandidateExportFailure(g validatedDeliveryGuard) (candidateExportFailure, bool) {
	return s.loadCandidateExportFailureFile(g, "export-error.json")
}

func (s *Service) loadCandidateExportFailureFile(g validatedDeliveryGuard, fileName string) (candidateExportFailure, bool) {
	var zero candidateExportFailure
	dir, err := candidateReceiptDir(g.dc)
	if err != nil {
		return zero, false
	}
	f, fi, err := openCandidateReceiptFile(dir, fileName)
	if err != nil || fi.Size() <= 0 || fi.Size() > codingCandidateReceiptMaxBytes {
		if f != nil {
			_ = f.Close()
		}
		return zero, false
	}
	raw, err := io.ReadAll(io.LimitReader(f, codingCandidateReceiptMaxBytes+1))
	_ = f.Close()
	if err != nil || len(raw) > codingCandidateReceiptMaxBytes {
		return zero, false
	}
	var out candidateExportFailure
	if json.Unmarshal(raw, &out) != nil || out.Schema != 1 || out.TaskID != g.dc.TaskID ||
		out.Run != string(g.dc.Candidate.Run) || out.CandidateID != string(g.dc.Candidate.ID) ||
		out.Baseline != string(g.dc.Candidate.Baseline) || out.BaselineDigest != g.dc.Candidate.BaselineDigest ||
		out.TreeDigest != g.dc.Candidate.TreeDigest || out.PatchDigest != g.dc.Candidate.PatchDigest ||
		out.VerifierDigest != g.verifierDigest || out.GrantEpoch != g.dc.GrantEpoch {
		return zero, false
	}
	if sanitizeExportToken(out.Step) == "" || sanitizeExportToken(out.Code) == "" {
		return zero, false
	}
	return out, true
}

// ExportCodingCandidateAndroid 是本机原生受信入口唯一可触发的固定 Android 候选导出。
func (s *Service) ExportCodingCandidateAndroid(ctx context.Context, args uiprotocol.TaskCandidateExportArgs) (uiprotocol.TaskCandidateExportOut, *uiprotocol.Problem) {
	var out uiprotocol.TaskCandidateExportOut
	platform := args.Platform
	if platform == "" {
		platform = uiprotocol.CandidateExportPlatformAndroid
	}
	switch platform {
	case uiprotocol.CandidateExportPlatformAndroid, uiprotocol.CandidateExportPlatformWeb:
	default:
		return out, problem(uiprotocol.CodeInvalidArgument, "候选导出平台只支持 android 或 web。", false)
	}
	if clientChannelOf(ctx) != "native" {
		return out, problem(uiprotocol.CodeAccessDenied, "候选导出只对本机原生受信入口开放。", false)
	}
	if strings.TrimSpace(args.ExpectedVerifierDigest) == "" {
		return out, problem(uiprotocol.CodeInvalidArgument, "候选导出必须显式提供 expected_verifier_digest。", false)
	}
	if platform == uiprotocol.CandidateExportPlatformWeb {
		return s.ExportCodingCandidateWeb(ctx, args)
	}
	req := candidateExportRequestFrom(args.TaskCandidateDeliveryArgs)
	guard, prob := s.validateCandidateReadGuard(ctx, req)
	if prob != nil {
		return out, prob
	}
	if prob := s.openCandidateReadFS(ctx, guard); prob != nil {
		return out, prob
	}
	if prob := candidateExportPlatformApproved(guard, uiprotocol.CandidateExportPlatformAndroid); prob != nil {
		return out, prob
	}
	if prob := candidateExportPresetCoverage(guard); prob != nil {
		return out, prob
	}
	if prob := s.verifyCandidateExportArtifactFacts(guard, uiprotocol.CandidateExportPlatformAndroid); prob != nil {
		return out, prob
	}
	x, prob := candidateExportConfigFor(guard, s.tasks)
	if prob != nil {
		return out, prob
	}
	if strings.TrimSpace(guard.verifierDigest) == "" {
		return out, problem(uiprotocol.CodeRevisionMismatch, "候选导出要求完整验收器摘要绑定。", false)
	}
	exporter := s.candidateExporter()
	if exporter == nil {
		return out, taskUnavailable("后台未配置固定 Android 候选导出引擎。")
	}
	out.Binding = guard.deliveryBindingOut()
	out.Platform = uiprotocol.CandidateExportPlatformAndroid
	if stream, found, prob := s.loadCandidateReceipt(guard, false); prob != nil {
		if stream.File != nil {
			_ = stream.File.Close()
		}
		return out, prob
	} else if found {
		if stream.File != nil {
			_ = stream.File.Close()
		}
		if stream.Meta.Producer != candidateExportProducer {
			return out, problem(uiprotocol.CodeConflict, "已存在未带受信导出证明的旧版独立 APK 收据，不能作为新建导出结果复用，且未覆盖该收据。", false)
		}
		out.Android = candidateArtifactOut(stream.Meta)
		out.Status, out.Reused = "built_waiting_review", true
		return out, nil
	}
	if fail, ok := s.loadCandidateExportFailure(guard); ok && !args.RetryFailed {
		out.Status = "export_failed"
		out.Android = uiprotocol.TaskCandidateArtifactOut{
			Status: "export_failed", StatusLabel: "独立 APK 导出失败",
			Detail: "上次导出在步骤 " + fail.Step + " 失败（" + fail.Code + "）；确认后可显式重试。",
		}
		return out, nil
	}
	key := s.instanceID + "|" + guard.dc.TaskID + "|" + string(guard.dc.Candidate.Run) + "|" +
		string(guard.dc.Candidate.ID) + "|" + guard.dc.Candidate.PatchDigest + "|android"
	candidateExportAttempts.Lock()
	if candidateExportAttempts.active[key] {
		candidateExportAttempts.Unlock()
		return out, problem(uiprotocol.CodeConflict, "当前候选已有进行中的 Android 导出尝试。", false)
	}
	candidateExportAttempts.active[key] = true
	candidateExportAttempts.Unlock()
	defer func() {
		candidateExportAttempts.Lock()
		delete(candidateExportAttempts.active, key)
		candidateExportAttempts.Unlock()
	}()
	// 串行守卫建立后、真正构建前再次核对绑定与当前修订。
	if prob := s.revalidateCandidateExport(ctx, req, guard, x, uiprotocol.CandidateExportPlatformAndroid); prob != nil {
		return out, prob
	}
	res, err := exporter.ExportCandidateAndroid(ctx, verification.CandidateExportRequest{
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
		if prob := s.revalidateCandidateExport(ctx, req, guard, x, uiprotocol.CandidateExportPlatformAndroid); prob != nil {
			return out, prob
		}
		dir, dirErr := ensureCandidateReceiptDir(guard.dc)
		if dirErr != nil {
			return out, deliveryProblem(ctx, dirErr)
		}
		writeCandidateExportFailure(dir, guard, err)
		step, code := "export", "export_failed"
		var ce *verification.CandidateExportError
		if errors.As(err, &ce) {
			step, code = sanitizeExportToken(ce.Step), sanitizeExportToken(ce.Code)
		}
		if step == "" || code == "" {
			step, code = "export", "export_failed"
		}
		out.Status = "export_failed"
		out.Android = uiprotocol.TaskCandidateArtifactOut{
			Status: "export_failed", StatusLabel: "独立 APK 导出失败",
			Detail: "固定 Android 导出步骤 " + step + " 失败（" + code + "）。",
		}
		return out, nil
	}
	if !verification.IsSHA256Hex(res.SHA256) || res.Size <= 0 || res.Size > codingCandidateMaxAPKBytes ||
		res.APKPath == "" || res.EvidencePath == "" || !validateReceiptText(res.GodotVersion, 120) ||
		!validateExportPresetName(res.Preset) {
		out.Status = "export_failed"
		out.Android = uiprotocol.TaskCandidateArtifactOut{Status: "export_failed", StatusLabel: "独立 APK 导出结果校验未通过"}
		return out, nil
	}
	verified := false
	for _, st := range res.Steps {
		if st.Step == "verify_apk" && st.ExitCode == 0 {
			verified = true
		}
	}
	if !verified || len(res.Steps) == 0 || len(res.Steps) > 32 {
		out.Status = "export_failed"
		out.Android = uiprotocol.TaskCandidateArtifactOut{Status: "export_failed", StatusLabel: "独立 APK 签名核验未通过"}
		return out, nil
	}
	dir, err := ensureCandidateReceiptDir(guard.dc)
	if err != nil {
		return out, deliveryProblem(ctx, err)
	}
	stage, err := os.MkdirTemp(dir, ".export-stage-")
	if err != nil {
		return out, deliveryProblem(ctx, err)
	}
	defer func() { _ = os.RemoveAll(stage) }()
	_ = os.Chmod(stage, 0o700)
	apkName := "export-" + res.SHA256 + ".apk"
	if !candidateAPKNamePattern.MatchString(apkName) {
		return out, problem(uiprotocol.CodeInvalidArgument, "导出产物标识不合法。", false)
	}
	stagedAPK := filepath.Join(stage, "apk")
	if sum, n, err := copyPrivateFile(res.APKPath, stagedAPK, res.Size); err != nil || sum != res.SHA256 || n != res.Size || n > codingCandidateMaxAPKBytes {
		out.Status = "export_failed"
		out.Android = uiprotocol.TaskCandidateArtifactOut{Status: "export_failed", StatusLabel: "独立 APK 暂存校验未通过"}
		return out, nil
	}
	af, err := os.Open(stagedAPK)
	if err != nil {
		return out, deliveryProblem(ctx, err)
	}
	zipErr := validateAPKZip(af, res.Size)
	_ = af.Close()
	if zipErr != nil {
		out.Status = "export_failed"
		out.Android = uiprotocol.TaskCandidateArtifactOut{Status: "export_failed", StatusLabel: "独立 APK ZIP 结构校验未通过"}
		return out, nil
	}
	stagedEv := filepath.Join(stage, "evidence")
	evSum, _, err := copyPrivateFile(res.EvidencePath, stagedEv, 2<<20)
	if err != nil || !verification.IsSHA256Hex(evSum) {
		return out, deliveryProblem(ctx, verification.ErrTampered)
	}
	evName := "evidence-" + evSum + ".json"
	builtAt := time.Now().UTC().Format(time.RFC3339)
	epoch := guard.dc.GrantEpoch
	manifest := candidateReceiptManifest{
		Schema: 1, TaskID: guard.dc.TaskID, Run: string(guard.dc.Candidate.Run),
		CandidateID: string(guard.dc.Candidate.ID), Baseline: string(guard.dc.Candidate.Baseline),
		BaselineDigest: guard.dc.Candidate.BaselineDigest, TreeDigest: guard.dc.Candidate.TreeDigest,
		PatchDigest: guard.dc.Candidate.PatchDigest, APKName: apkName, APKSHA256: res.SHA256, APKSize: res.Size,
		GodotVersion: res.GodotVersion, Toolchain: "android-export-fixed", Preset: res.Preset,
		ReportRef: evName, BuiltAt: builtAt,
		Producer: candidateExportProducer, FrozenGrantEpoch: &epoch,
		GoalID: guard.dc.CodingGoalID, GoalRevision: guard.dc.CodingGoalRevision,
		RegisteredVerifierDigest: x.VerifierDigest, EffectiveVerifierDigest: guard.verifierDigest,
		SnapshotDigest: guard.snapshotDigest, ArtifactScopeDigest: candidateArtifactScopeDigest(guard),
	}
	raw, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil || len(raw) > codingCandidateReceiptMaxBytes {
		return out, problem(uiprotocol.CodeInvalidArgument, "导出收据清单无法序列化。", false)
	}
	tmpName := filepath.Join(stage, "manifest.json")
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
	apkFinal := filepath.Join(dir, apkName)
	if wasCreated, err := publishImmutable(stagedAPK, apkFinal); err != nil {
		rollback()
		return out, deliveryProblem(ctx, err)
	} else if wasCreated {
		created = append(created, apkFinal)
	}
	// 清单原子发布前最后复核：当前授权、原始绑定、精确配置、冻结树与验收器测试树都必须仍然一致。
	if prob := s.revalidateCandidateExport(ctx, req, guard, x, uiprotocol.CandidateExportPlatformAndroid); prob != nil {
		rollback()
		return out, prob
	}
	if err := os.Link(tmpName, filepath.Join(dir, "manifest.json")); err != nil {
		rollback()
		if errors.Is(err, fs.ErrExist) {
			return out, problem(uiprotocol.CodeConflict, "已存在独立 APK 收据清单，拒绝覆盖。", false)
		}
		return out, deliveryProblem(ctx, err)
	}
	stream, found, prob := s.loadCandidateReceipt(guard, true)
	if prob != nil {
		_ = os.Remove(filepath.Join(dir, "manifest.json"))
		rollback()
		return out, prob
	}
	if !found {
		_ = os.Remove(filepath.Join(dir, "manifest.json"))
		rollback()
		return out, problem(uiprotocol.CodeEvidenceUnavailable, "导出清单发布后未能通过复核。", false)
	}
	out.Android = candidateArtifactOut(stream.Meta)
	out.Status = "built_waiting_review"
	return out, nil
}

func validateExportPresetName(v string) bool {
	return v == "" || validateReceiptText(v, 128)
}

func copyPrivateFile(src, dst string, max int64) (string, int64, error) {
	if max <= 0 || max > codingCandidateMaxAPKBytes {
		max = codingCandidateMaxAPKBytes
	}
	fi, err := os.Lstat(src)
	if err != nil || !fi.Mode().IsRegular() || fi.Mode()&fs.ModeSymlink != 0 || fi.Size() <= 0 || fi.Size() > max {
		return "", 0, verification.ErrTampered
	}
	in, err := os.Open(src)
	if err != nil {
		return "", 0, err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", 0, err
	}
	h := sha256.New()
	n, cpErr := io.Copy(io.MultiWriter(out, h), io.LimitReader(in, max+1))
	if cpErr == nil && n > max {
		cpErr = verification.ErrTampered
	}
	if cpErr == nil {
		cpErr = out.Sync()
	}
	if closeErr := out.Close(); cpErr == nil {
		cpErr = closeErr
	}
	if cpErr != nil {
		_ = os.Remove(dst)
		return "", 0, cpErr
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

func publishImmutable(staged, final string) (bool, error) {
	if _, err := os.Lstat(final); err == nil {
		// 同名摘要产物必须逐字节一致，绝不能覆盖已发布不可变字节。
		sm, _, err := fileDigestCompare(staged, final)
		if err != nil || !sm {
			return false, verification.ErrTampered
		}
		return false, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	if err := os.Link(staged, final); err != nil {
		return false, err
	}
	return true, nil
}

func fileDigestCompare(a, b string) (bool, int64, error) {
	ha, na, err := hashPrivatePath(a)
	if err != nil {
		return false, 0, err
	}
	hb, nb, err := hashPrivatePath(b)
	if err != nil {
		return false, 0, err
	}
	return ha == hb && na == nb, na, nil
}

func hashPrivatePath(p string) (string, int64, error) {
	fi, err := os.Lstat(p)
	if err != nil || !fi.Mode().IsRegular() || fi.Mode()&fs.ModeSymlink != 0 {
		return "", 0, verification.ErrTampered
	}
	f, err := os.Open(p)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, codingCandidateMaxAPKBytes+1))
	if err != nil || n > codingCandidateMaxAPKBytes {
		return "", 0, verification.ErrTampered
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

func (s *Service) candidateAndroidStatus(guard validatedDeliveryGuard) uiprotocol.TaskCandidateArtifactOut {
	stream, found, prob := s.loadCandidateReceipt(guard, true)
	if prob != nil {
		return uiprotocol.TaskCandidateArtifactOut{Status: "invalid", StatusLabel: "独立 APK 收据校验未通过", Detail: prob.Message}
	}
	if found {
		return candidateArtifactOut(stream.Meta)
	}
	if fail, ok := s.loadCandidateExportFailure(guard); ok {
		return uiprotocol.TaskCandidateArtifactOut{
			Status: "export_failed", StatusLabel: "独立 APK 导出失败",
			Detail: "固定 Android 导出步骤 " + fail.Step + " 失败（" + fail.Code + "）。",
		}
	}
	return uiprotocol.TaskCandidateArtifactOut{
		Status: "missing", StatusLabel: "尚无独立 APK 构建产物",
		Detail: "冻结候选未包含独立 APK；产物必须由受信验收员在冻结后导出到私有收据目录。",
	}
}
