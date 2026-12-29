package backend

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"slices"
	"strings"

	"teda/internal/goalcheck"
	"teda/internal/uiprotocol"
	"teda/internal/verification"
)

const reviewArtifactPresetMax = 256 << 10

// readReviewArtifactPreset 用 os.OpenRoot 管辖已登记工程根，确认固定根文件为同一普通非链接文件后
// 有界读取实际字节并返回摘要；任何无法核实的竞态、越界或超限均返回缺项原因。
func (s *Service) readReviewArtifactPreset(root string) ([]byte, string, string) {
	if root == "" {
		return nil, "", "无法定位已登记的同一工程根目录"
	}
	rootFS, err := os.OpenRoot(root)
	if err != nil {
		return nil, "", "无法安全打开已登记工程根目录"
	}
	defer rootFS.Close()
	fi, err := rootFS.Lstat(reviewArtifactPresetFile)
	if errors.Is(err, os.ErrNotExist) {
		return nil, "", "原工程基线缺少 export_presets.cfg"
	}
	if err != nil || !fi.Mode().IsRegular() || fi.Mode()&os.ModeSymlink != 0 {
		return nil, "", "export_presets.cfg 不是可安全读取的普通文件"
	}
	if fi.Size() <= 0 || fi.Size() > reviewArtifactPresetMax {
		return nil, "", "export_presets.cfg 大小超出只读核对上限"
	}
	f, err := rootFS.Open(reviewArtifactPresetFile)
	if err != nil {
		return nil, "", "export_presets.cfg 读取失败"
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || !os.SameFile(fi, st) || st.Size() != fi.Size() {
		return nil, "", "export_presets.cfg 在读取期间发生变化，无法核实"
	}
	raw, err := io.ReadAll(io.LimitReader(f, reviewArtifactPresetMax+1))
	if err != nil || len(raw) == 0 || len(raw) > reviewArtifactPresetMax || int64(len(raw)) != fi.Size() {
		return nil, "", "export_presets.cfg 实际字节超出安全上限或读取不完整"
	}
	sum := sha256.Sum256(raw)
	return raw, hex.EncodeToString(sum[:]), ""
}

func (s *Service) reviewProjectGodotProblem(root string) string {
	if root == "" {
		return "无法安全定位同工程根目录以核对 project.godot"
	}
	rootFS, err := os.OpenRoot(root)
	if err != nil {
		return "无法安全打开同工程根目录以核对 project.godot"
	}
	defer rootFS.Close()
	fi, err := rootFS.Lstat("project.godot")
	if errors.Is(err, os.ErrNotExist) {
		return "原工程基线缺少 project.godot 且未列入拟写路径"
	}
	if err != nil || !fi.Mode().IsRegular() || fi.Mode()&os.ModeSymlink != 0 || fi.Size() <= 0 || fi.Size() > 1<<20 {
		return "project.godot 不是可安全核实的非空普通文件"
	}
	f, err := rootFS.Open("project.godot")
	if err != nil {
		return "project.godot 无法只读核实"
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !os.SameFile(fi, st) || st.Size() != fi.Size() {
		return "project.godot 在核对期间发生变化"
	}
	buf, err := io.ReadAll(io.LimitReader(f, fi.Size()+1))
	if err != nil || int64(len(buf)) != fi.Size() || len(buf) == 0 {
		return "project.godot 实际字节无法完整核实"
	}
	return ""
}

func reviewArtifactLabel(platform string) string {
	if platform == uiprotocol.CandidateExportPlatformAndroid {
		return "Android 调试 APK"
	}
	return "Godot 网页完整包（ZIP）"
}

func reviewArtifactPlatformProblem(platform string, raw []byte) string {
	if err := verification.ParseCandidateExportPresetForReview(platform, raw); err != nil {
		return "现行 export_presets.cfg 未通过 " + platform + " 平台导出解析器复核"
	}
	return ""
}

func reviewArtifactFactsDigest(arts []uiprotocol.GoalReviewArtifactOut) string {
	if len(arts) == 0 {
		return ""
	}
	return goalReviewHash(arts)
}

// reviewGoalArtifacts 生成逐端只读事实：基线输入实际字节摘要、结构解析、同工程受信工具链登记与
// 逐端固定模板文件事实。任一不能证明即为缺项；缺 Web 不影响 Android 的独立状态。
func (s *Service) reviewGoalArtifacts(root string, platforms []string, targetFiles []string, workspaceRef string) ([]uiprotocol.GoalReviewArtifactOut, string) {
	var out []uiprotocol.GoalReviewArtifactOut
	presetInWrite := slices.Contains(targetFiles, reviewArtifactPresetFile)
	var raw []byte
	var presetDigest, presetProblem string
	presetRead := false
	readPreset := func() {
		if presetRead {
			return
		}
		presetRead = true
		raw, presetDigest, presetProblem = s.readReviewArtifactPreset(root)
	}
	var registered *TaskWorkspace
	for _, ws := range s.tasks.workspaces {
		if (workspaceRef == "" || ws.Ref == workspaceRef) && cleanRealPath(ws.Root) == root && s.tasks.workspaceAliasCurrent(ws) {
			registered = ws
			break
		}
	}
	prober := s.candidateToolchainProber()
	baselineDigest := ""
	for _, platform := range platforms {
		item := uiprotocol.GoalReviewArtifactOut{
			Platform: platform, Label: reviewArtifactLabel(platform),
			Responsibility: "由受信本机独立验收方按已登记固定工具链在冻结候选上构建；网页只读状态与取件，不能构建。",
			Status:         "missing",
		}
		if presetInWrite {
			item.Status, item.InputBasis = "pending_freeze", "write_set_pending"
			item.Detail = "export_presets.cfg 已列入拟写文件，配置结构与字节待冻结核对。"
		} else {
			readPreset()
			if presetProblem != "" {
				item.InputBasis, item.Detail = "baseline_invalid", presetProblem
			} else if p := reviewArtifactPlatformProblem(platform, raw); p != "" {
				item.InputBasis, item.Detail = "baseline_invalid", p
			} else {
				item.InputBasis, item.PresetDigest = "baseline", presetDigest
				baselineDigest = presetDigest
			}
		}
		if item.InputBasis == "baseline_invalid" {
			out = append(out, item)
			continue
		}
		missing := ""
		if !slices.Contains(targetFiles, "project.godot") {
			if p := s.reviewProjectGodotProblem(root); p != "" {
				missing = p
			}
		}
		if registered == nil {
			missing = "当前工程未登记可用的执行工作区，无法核实独立构建责任方。"
		} else if registered.CandidateExport == nil {
			missing = "当前工程未登记候选导出受信配置；需管理员前置登记后才能承诺该平台实物。"
		} else if x := registered.CandidateExport; x.VerifierRef == "" || !slices.Contains(registered.VerifierRefs, x.VerifierRef) ||
			!verification.IsSHA256Hex(x.VerifierDigest) || strings.TrimSpace(x.Image) == "" {
			missing = "候选导出受信绑定不完整，无法核实独立验收方。"
		} else if v := s.tasks.verifiers[x.VerifierRef]; v == nil || verifierRegisteredDigest(v.Profile) != x.VerifierDigest {
			missing = "候选导出登记的独立验收器与当前登记摘要不符。"
		} else if prober == nil {
			missing = "后台未提供可只读核实的固定工具链检查。"
		} else if f, err := prober.ProbeCandidateExportToolchain(platform, x.ToolchainRoot, root); err != nil {
			missing = "已登记的私有固定工具链或同版模板未能核实（" + err.Error() + "）；镜像内事实无法静态证明。"
		} else {
			item.ToolchainIdentity, item.TemplateDigest = f.ToolchainDigest, f.TemplateDigest
		}
		if missing != "" {
			item.Status = "missing"
			if item.Detail == "" {
				item.Detail = missing
			} else {
				item.Detail += " " + missing
			}
		} else if item.Status == "pending_freeze" {
			item.Detail += " 固定模板元数据已核实，可安排独立构建；真实执行未验证，冻结并重验后由独立验收方构建。"
		} else {
			item.Status = "ready_to_build"
			item.Detail = "基线字节与平台结构已复核；固定模板元数据已核实，可安排独立构建，真实执行未验证。冻结后由独立验收方构建，当前尚未构建。"
		}
		out = append(out, item)
	}
	return out, baselineDigest
}

func reviewArtifactMissingReason(arts []uiprotocol.GoalReviewArtifactOut) string {
	var parts []string
	for _, a := range arts {
		if a.Status == "missing" {
			parts = append(parts, a.Platform+"："+a.Detail)
		}
	}
	return strings.Join(parts, "；")
}

// checkReviewedGoalArtifactScope 在确认前重算当前工程逐端事实，核对工具链登记、模板事实、基线预设字节
// 与本次实际绑定验收器（req.verifierRef / req.verification）一致；冷态空 proof 验收器不阻断。
func (s *Service) checkReviewedGoalArtifactScope(ctx context.Context, proof goalReviewProof, root string, req *preparedGoalStart, targetFiles []string, precomputed []uiprotocol.GoalReviewArtifactOut, prebaseline string) *uiprotocol.Problem {
	_ = ctx
	if !proof.ArtifactPlatformsSet || len(proof.ArtifactPlatforms) == 0 {
		return nil
	}
	var ws *TaskWorkspace
	for _, w := range s.tasks.workspaces {
		if (req.workspaceRef == "" || w.Ref == req.workspaceRef) && cleanRealPath(w.Root) == root && s.tasks.workspaceAliasCurrent(w) {
			ws = w
			break
		}
	}
	if ws == nil || ws.CandidateExport == nil {
		return problem(uiprotocol.CodeRegistrationChanged, "已批准的平台实物范围缺少现行受信导出登记，请重新核对方案或改审源码范围。", false)
	}
	x := ws.CandidateExport
	if x.VerifierRef == "" || !slices.Contains(ws.VerifierRefs, x.VerifierRef) ||
		!verification.IsSHA256Hex(x.VerifierDigest) || strings.TrimSpace(x.Image) == "" {
		return problem(uiprotocol.CodeRegistrationChanged, "已批准的平台实物范围与现行验收器或受信导出登记不符，请重新核对。", false)
	}
	if req == nil || req.verifierRef != x.VerifierRef || req.verification.Ref != x.VerifierRef ||
		verifierRegisteredDigest(req.verification) != x.VerifierDigest {
		return problem(uiprotocol.CodeRegistrationChanged, "本次实际绑定的独立验收器与已批准平台范围的受信导出登记不符，请重新核对。", false)
	}
	if proof.VerifierRef != "" && proof.VerifierRef != x.VerifierRef {
		return problem(uiprotocol.CodeRegistrationChanged, "已审阅方案的验收器引用与现行受信导出登记不符，请重新核对。", false)
	}
	if proof.VerifierDigest != "" && req.verification.Digest != "" && proof.VerifierDigest != req.verification.Digest {
		return problem(uiprotocol.CodeRegistrationChanged, "已审阅方案的有效验收器摘要与本次绑定不一致，请重新核对。", false)
	}
	v := s.tasks.verifiers[x.VerifierRef]
	if v == nil || verifierRegisteredDigest(v.Profile) != x.VerifierDigest {
		return problem(uiprotocol.CodeRegistrationChanged, "已批准的平台实物范围对应验收器登记摘要已变化，请重新核对。", false)
	}
	arts, baseline := precomputed, prebaseline
	if arts == nil {
		arts, baseline = s.reviewGoalArtifacts(root, proof.ArtifactPlatforms, targetFiles, req.workspaceRef)
	}
	if reason := reviewArtifactMissingReason(arts); reason != "" {
		return problem(uiprotocol.CodeRegistrationChanged, "已批准的平台实物当前无法核实："+reason, false)
	}
	if proof.ArtifactFactsDigest == "" || reviewArtifactFactsDigest(arts) != proof.ArtifactFactsDigest ||
		proof.BaselinePresetDigest != baseline {
		return problem(uiprotocol.CodeRegistrationChanged, "工具链登记身份、模板事实或基线预设字节与已批准范围不一致，旧批准不能沿用到当前事实，请重新核对。", false)
	}
	return nil
}

func artifactPlatformDigests(arts []uiprotocol.GoalReviewArtifactOut, toolchain bool) map[string]string {
	out := map[string]string{}
	for _, a := range arts {
		v := a.TemplateDigest
		if toolchain {
			v = a.ToolchainIdentity
		}
		if v != "" {
			out[a.Platform] = v
		}
	}
	return out
}

func reviewedGoalArtifactTargetFiles(assertions []goalcheck.Assertion) []string {
	return goalcheck.AssertionPaths(assertions)
}
