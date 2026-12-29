package verification

import (
	"bytes"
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
	"regexp"
	"sort"
	"strings"
	"time"

	"teda/internal/patchtext"
	"teda/internal/runmodel"
)

var (
	// ErrScopeExceeded 表示补丁或独立副本变更路径超出验收档位允许范围（AllowedPaths）或试图逃逸目标工程。
	ErrScopeExceeded = errors.New("verification: changed paths exceed AllowedPaths")
)

var applyIDPattern = regexp.MustCompile(`^apply-[a-z0-9][a-z0-9-]{0,47}$`)

// DeliveryApplyRequest 描述在独立副本上应用冻结补丁、复测并产出报告的受信入参。
// 所有路径均来自受信运行时状态，绝不接受网页或客户端传入的任意路径。
type DeliveryApplyRequest struct {
	Spec                   runmodel.RunSpec
	Candidate              runmodel.Candidate
	OriginalSourceRoot     string // 原始工程路径（只读核验基线漂移与确认零写回，绝不写入）
	ExpectedPatchDigest    string
	ExpectedVerifierDigest string
	ApplyID                string // 可选：为空时按 task|run|cand|patch_digest 确定性派生
	ReuseFrozenCopy        bool   // 为 true 时允许安全复用已封存且逐字节校验通过的同次独立副本
}

// DeliveryCheckResult 记录独立副本复测中的单项检查结果。
type DeliveryCheckResult struct {
	Name      string   `json:"name"`
	Argv      []string `json:"argv"`
	ExitCode  int      `json:"exit_code"`
	OK        bool     `json:"ok"`
	Stdout    string   `json:"stdout,omitempty"`
	Stderr    string   `json:"stderr,omitempty"`
	Reason    string   `json:"reason,omitempty"`
	Truncated bool     `json:"truncated,omitempty"`
	Skipped   string   `json:"skipped,omitempty"`
}

// DeliveryApplyResult 是独立副本应用与复测的完整绑定报告，不含宿主路径。
type DeliveryApplyResult struct {
	ApplyID          string                `json:"apply_id"`
	TaskID           runmodel.TaskID       `json:"task_id"`
	Run              runmodel.RunID        `json:"run"`
	Candidate        runmodel.ArtifactID   `json:"candidate"`
	Baseline         runmodel.ArtifactID   `json:"baseline"`
	BaselineDigest   string                `json:"baseline_digest"`
	TreeDigest       string                `json:"tree_digest"`
	AppliedDigest    string                `json:"applied_digest"`
	PatchDigest      string                `json:"patch_digest"`
	VerifierDigest   string                `json:"verifier_digest"`
	ChecksDigest     string                `json:"checks_digest,omitempty"`
	ChangedPaths     []string              `json:"changed_paths"`
	ScopeOK          bool                  `json:"scope_ok"`
	ReusedFrozenCopy bool                  `json:"reused_frozen_copy"`
	SourceUntouched  bool                  `json:"source_untouched"`
	Checks           []DeliveryCheckResult `json:"checks"`
	Verdict          runmodel.Verdict      `json:"verdict"`
	Reason           string                `json:"reason,omitempty"`
	ReportDigest     string                `json:"report_digest"`
	At               time.Time             `json:"at"`
}

// DeliveryApplier 执行候选补丁在独立副本上的应用、复测与报告产出。*Store 默认实现它。
type DeliveryApplier interface {
	ApplyAndRetest(ctx context.Context, req DeliveryApplyRequest) (DeliveryApplyResult, error)
}

type isolatedCopyPrep struct {
	applyID          string
	runDir           string
	sourceDir        string
	candDir          string
	deliveryDir      string
	appliedDir       string
	baseManifest     Manifest
	candManifest     Manifest
	appliedManifest  Manifest
	origSourceBefore *Manifest
	changed          []string
	reused           bool
}

func deriveDeliveryApplyID(spec runmodel.RunSpec, cand runmodel.Candidate) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s|%s|%s|%s", spec.Task, spec.Run, cand.ID, cand.PatchDigest)
	return "apply-" + hex.EncodeToString(h.Sum(nil))[:16]
}

// ApplyAndRetest 复用现有基线、冻结候选与固定验收器，在私有独立副本中应用补丁并独立复测与生成报告。
// 绝不写回原工程；原工程变更、冻结候选/补丁篡改、二进制补丁、越界修改或测试树漂移一律拒绝。
func (s *Store) ApplyAndRetest(ctx context.Context, req DeliveryApplyRequest) (DeliveryApplyResult, error) {
	prep, err := s.prepareIsolatedAppliedCopy(ctx, req)
	if err != nil {
		return DeliveryApplyResult{}, err
	}

	profile := req.Spec.Spec.Verification
	image := profile.Image
	if image == "" {
		image = req.Spec.Spec.Runtime.Image
	}

	checksDir := ""
	checksDigest := ""
	if profile.ReadRoot != "" {
		checksDir = filepath.Join(prep.deliveryDir, "checks")
		if err := os.RemoveAll(checksDir); err != nil {
			return DeliveryApplyResult{}, err
		}
		m, err := s.cloneTree(ctx, profile.ReadRoot, checksDir, false)
		if err != nil {
			return DeliveryApplyResult{}, fmt.Errorf("freeze delivery test tree: %w", err)
		}
		checksDigest = m.Digest()
	}

	frozenProfile := profile
	frozenProfile.ReadRoot = checksDir
	// 目标断言绑定档位：先核对冻结后的原登记摘要，再重算绑定摘要；独立副本复测与 Check 使用同一 Spec 与脚本数据。
	registeredProfile, err := registeredVerifierProfile(frozenProfile)
	if err != nil {
		return DeliveryApplyResult{}, fmt.Errorf("verifier profile registration: %w", err)
	}
	registeredDigest, err := ProfileDigestWithBudget(registeredProfile, image, s.cfg.TreeBudget())
	if err != nil {
		return DeliveryApplyResult{}, fmt.Errorf("verifier profile digest over delivery test tree: %w", err)
	}
	verifierDigest := registeredDigest
	bindingErr := error(nil)
	if len(profile.GoalAssertions) > 0 {
		if profile.RegisteredDigest == "" || profile.RegisteredDigest != registeredDigest {
			bindingErr = fmt.Errorf("verifier profile registration digest mismatch (actual %s, registered %s)", registeredDigest, profile.RegisteredDigest)
		} else {
			verifierDigest, bindingErr = boundGoalVerifierDigest(registeredDigest, profile)
			if bindingErr != nil {
				bindingErr = fmt.Errorf("verifier goal assertion digest: %w", bindingErr)
			}
		}
	}

	res := DeliveryApplyResult{
		ApplyID:          prep.applyID,
		TaskID:           req.Spec.Task,
		Run:              req.Spec.Run,
		Candidate:        req.Candidate.ID,
		Baseline:         req.Candidate.Baseline,
		BaselineDigest:   req.Candidate.BaselineDigest,
		TreeDigest:       req.Candidate.TreeDigest,
		AppliedDigest:    prep.appliedManifest.Digest(),
		PatchDigest:      req.Candidate.PatchDigest,
		VerifierDigest:   verifierDigest,
		ChecksDigest:     checksDigest,
		ChangedPaths:     append([]string(nil), prep.changed...),
		ScopeOK:          true,
		ReusedFrozenCopy: prep.reused,
		SourceUntouched:  true,
		Checks:           []DeliveryCheckResult{},
		At:               time.Now().UTC(),
	}

	finalize := func() (DeliveryApplyResult, error) {
		if prep.origSourceBefore != nil {
			origAfter, err := s.buildManifest(req.OriginalSourceRoot)
			if err != nil || origAfter.ContentDigest() != prep.origSourceBefore.ContentDigest() {
				res.SourceUntouched = false
				res.Verdict = runmodel.VerdictInconclusive
				res.Reason = "original source project changed during delivery retest"
			}
		}
		raw, err := json.MarshalIndent(res, "", "  ")
		if err != nil {
			return DeliveryApplyResult{}, err
		}
		res.ReportDigest = hex.EncodeToString(sha256Sum(raw))
		rawWithDigest, err := json.MarshalIndent(res, "", "  ")
		if err != nil {
			return DeliveryApplyResult{}, err
		}
		repPath := filepath.Join(prep.deliveryDir, "delivery-report.json")
		_ = os.Chmod(repPath, 0o600)
		if err := os.WriteFile(repPath, rawWithDigest, 0o600); err != nil {
			return DeliveryApplyResult{}, err
		}
		_ = os.Chmod(repPath, 0o400)
		return res, nil
	}

	if bindingErr != nil {
		res.VerifierDigest = registeredDigest
		res.Verdict = runmodel.VerdictInconclusive
		res.Reason = bindingErr.Error()
		return finalize()
	}
	if profile.Digest != "" && profile.Digest != verifierDigest {
		res.Verdict = runmodel.VerdictInconclusive
		res.Reason = fmt.Sprintf("verifier harness digest differs from registered profile (actual %s, registered %s)", verifierDigest, profile.Digest)
		return finalize()
	}
	if req.ExpectedVerifierDigest != "" && req.ExpectedVerifierDigest != verifierDigest {
		res.Verdict = runmodel.VerdictInconclusive
		res.Reason = fmt.Sprintf("verifier harness digest differs from expected binding (actual %s, expected %s)", verifierDigest, req.ExpectedVerifierDigest)
		return finalize()
	}

	baseArgv, err := NormalizeCheckArgv(profile.Argv, checksDir)
	if err != nil {
		return DeliveryApplyResult{}, fmt.Errorf("%w: verifier argv: %v", ErrInvalid, err)
	}

	// 独立副本复测使用与 Check 相同的固定脚本数据；只写入本次 delivery 私有目录。
	goalChecksDir, goalChecksDigest := "", ""
	if len(profile.GoalAssertions) > 0 {
		goalChecksDir, goalChecksDigest, err = s.writeGoalChecks(prep.deliveryDir, profile.GoalAssertions)
		if err != nil {
			return DeliveryApplyResult{}, fmt.Errorf("materialize goal assertions: %w", err)
		}
	}
	switch {
	case goalChecksDigest != "" && profile.ManagedAssertions:
		res.ChecksDigest = goalChecksDigest
	case goalChecksDigest != "":
		res.ChecksDigest = combinedChecksDigest(checksDigest, goalChecksDigest)
	default:
		res.ChecksDigest = checksDigest
	}

	tampered := func() bool {
		if _, tree2, patch2, err := s.verifyCandidate(req.Spec, req.Candidate, prep.runDir, prep.candDir); err != nil ||
			tree2.Digest() != prep.candManifest.Digest() || patch2 != req.Candidate.PatchDigest {
			res.Verdict = runmodel.VerdictInconclusive
			res.Reason = "candidate, patch or baseline changed while delivery checks were running"
			return true
		}
		if afterApplied, err := s.buildManifest(prep.appliedDir); err != nil || afterApplied.ContentDigest() != prep.appliedManifest.ContentDigest() {
			res.Verdict = runmodel.VerdictInconclusive
			res.Reason = "applied independent copy changed while delivery checks were running"
			return true
		}
		if checksDir != "" {
			if afterChecks, err := s.buildManifest(checksDir); err != nil || afterChecks.Digest() != checksDigest {
				res.Verdict = runmodel.VerdictInconclusive
				res.Reason = "frozen test tree changed while delivery checks were running"
				return true
			}
		}
		if goalChecksDir != "" {
			if afterGoal, err := s.buildManifest(goalChecksDir); err != nil || afterGoal.Digest() != goalChecksDigest {
				res.Verdict = runmodel.VerdictInconclusive
				res.Reason = "goal assertion test tree changed while delivery checks were running"
				return true
			}
		}
		if prep.origSourceBefore != nil {
			if origAfter, err := s.buildManifest(req.OriginalSourceRoot); err != nil || origAfter.ContentDigest() != prep.origSourceBefore.ContentDigest() {
				res.SourceUntouched = false
				res.Verdict = runmodel.VerdictInconclusive
				res.Reason = "original source project changed while delivery checks were running"
				return true
			}
		}
		return false
	}

	// 与 Check 相同：自动登记只跑本次目标断言；自定义验收器先跑原有检查，再并列执行固定断言。
	type plannedDeliveryCheck struct {
		name      string
		argv      []string
		checksDir string
		exitOnly  bool
	}
	var plans []plannedDeliveryCheck
	if len(profile.GoalAssertions) > 0 && profile.ManagedAssertions {
		plans = append(plans, plannedDeliveryCheck{name: goalCheckName, argv: goalCheckArgv(), checksDir: goalChecksDir})
	} else {
		checks := profile.Checks
		if len(checks) == 0 {
			checks = []runmodel.VerifierCheck{{Name: "default"}}
		}
		for i, c := range checks {
			argv := append(append([]string(nil), baseArgv...), c.Args...)
			name := c.Name
			if name == "" {
				name = fmt.Sprintf("check-%d", i)
			}
			plans = append(plans, plannedDeliveryCheck{name: name, argv: argv, checksDir: checksDir, exitOnly: profile.ExitOnly})
		}
		if goalChecksDir != "" {
			plans = append(plans, plannedDeliveryCheck{name: goalCheckName, argv: goalCheckArgv(), checksDir: goalChecksDir})
		}
	}
	for _, plan := range plans {
		cr := s.runCheck(ctx, req.Spec, plan.name, image, plan.argv, prep.appliedDir, plan.checksDir, plan.exitOnly)
		res.Checks = append(res.Checks, toDeliveryCheckResult(cr))
		if cr.Skipped != "" {
			res.Verdict = runmodel.VerdictInconclusive
			res.Reason = cr.Skipped
			return finalize()
		}
		if cr.ExitCode == 0 && cr.Truncated {
			res.Verdict = runmodel.VerdictInconclusive
			res.Reason = fmt.Sprintf("check %s output truncated; result cannot be judged", cr.Name)
			return finalize()
		}
		if !cr.OK {
			res.Verdict = runmodel.VerdictRejected
			res.Reason = fmt.Sprintf("check %s failed (exit %d): %s", cr.Name, cr.ExitCode, cr.Reason)
			_ = tampered()
			return finalize()
		}
	}
	if len(res.Checks) == 0 {
		res.Verdict = runmodel.VerdictInconclusive
		res.Reason = "no checks ran"
		return finalize()
	}

	if sa := req.Spec.Spec.SteerAcceptance; sa != nil {
		steerChecks, failReason, err := evaluateSteerAssertions(prep.appliedDir, s.cfg.MaxFileBytes, sa)
		if err != nil {
			res.Verdict = runmodel.VerdictInconclusive
			res.Reason = fmt.Sprintf("steer acceptance spec invalid or tampered: %v", err)
			return finalize()
		}
		for _, sc := range steerChecks {
			res.Checks = append(res.Checks, toDeliveryCheckResult(sc))
		}
		if failReason != "" {
			res.Verdict = runmodel.VerdictRejected
			res.Reason = failReason
			_ = tampered()
			return finalize()
		}
		if sa.Status == runmodel.SteerAcceptancePendingVerification || len(sa.PendingSteerIDs) > 0 {
			if tampered() {
				return finalize()
			}
			res.Verdict = runmodel.VerdictInconclusive
			res.Reason = "补充要求暂缺可机器核验断言，旧验收通过不代表全目标已核验，需补验或显式用户复核"
			return finalize()
		}
	}

	if tampered() {
		return finalize()
	}
	res.Verdict = runmodel.VerdictVerified
	return finalize()
}

func toDeliveryCheckResult(c checkResult) DeliveryCheckResult {
	return DeliveryCheckResult{
		Name:      c.Name,
		Argv:      append([]string(nil), c.Argv...),
		ExitCode:  c.ExitCode,
		OK:        c.OK,
		Stdout:    c.Stdout,
		Stderr:    c.Stderr,
		Reason:    c.Reason,
		Truncated: c.Truncated,
		Skipped:   c.Skipped,
	}
}

func (s *Store) prepareIsolatedAppliedCopy(ctx context.Context, req DeliveryApplyRequest) (isolatedCopyPrep, error) {
	if err := ctx.Err(); err != nil {
		return isolatedCopyPrep{}, err
	}
	if !req.Candidate.BelongsTo(req.Spec) || !candPattern.MatchString(string(req.Candidate.ID)) {
		return isolatedCopyPrep{}, fmt.Errorf("%w: candidate %s does not belong to run %s", ErrTampered, req.Candidate.ID, req.Spec.Run)
	}
	if !IsSHA256Hex(req.Candidate.PatchDigest) {
		return isolatedCopyPrep{}, fmt.Errorf("%w: invalid candidate patch digest", ErrTampered)
	}
	if req.ExpectedPatchDigest != "" && req.ExpectedPatchDigest != req.Candidate.PatchDigest {
		return isolatedCopyPrep{}, fmt.Errorf("%w: expected patch digest mismatch", ErrTampered)
	}
	runDir, err := s.runDir(req.Spec.Task, req.Spec.Run)
	if err != nil {
		return isolatedCopyPrep{}, err
	}
	sourceDir := filepath.Join(runDir, "source")
	candDir := filepath.Join(runDir, "candidate")

	// 1. 核对已封存基线与候选树未被篡改。
	base, candTree, patchDigest, err := s.verifyCandidate(req.Spec, req.Candidate, runDir, candDir)
	if err != nil {
		return isolatedCopyPrep{}, err
	}
	if req.Spec.Baseline == "" || "base-"+base.Digest()[:32] != string(req.Spec.Baseline) {
		return isolatedCopyPrep{}, fmt.Errorf("%w: baseline id does not match manifest", ErrTampered)
	}
	srcManifest, err := s.buildManifest(sourceDir)
	if err != nil {
		return isolatedCopyPrep{}, fmt.Errorf("%w: frozen baseline dir invalid: %v", ErrTampered, err)
	}
	if srcManifest.ContentDigest() != base.ContentDigest() {
		return isolatedCopyPrep{}, fmt.Errorf("%w: frozen baseline copy changed after prepare", ErrTampered)
	}

	// 2. 如提供原工程根目录，以只读方式核对原工程自基线以来未变更且与私有 Store 严格隔离。
	var origBefore *Manifest
	if origRoot := strings.TrimSpace(req.OriginalSourceRoot); origRoot != "" {
		absOrig, err := filepath.Abs(origRoot)
		if err != nil {
			return isolatedCopyPrep{}, fmt.Errorf("%w: original source root: %v", ErrInvalid, err)
		}
		if within(s.cfg.Root, absOrig) || within(absOrig, s.cfg.Root) {
			return isolatedCopyPrep{}, fmt.Errorf("%w: original source root overlaps verification root", ErrInvalid)
		}
		m, err := s.buildManifest(absOrig)
		if err != nil {
			return isolatedCopyPrep{}, fmt.Errorf("%w: inspect original source: %v", ErrSourceChanged, err)
		}
		if m.ContentDigest() != base.ContentDigest() || m.Digest() != req.Candidate.BaselineDigest {
			return isolatedCopyPrep{}, fmt.Errorf("%w: original source changed after baseline freeze", ErrSourceChanged)
		}
		origBefore = &m
	}

	// 3. 从单句柄核验并读取完整冻结补丁文件，解析补丁并核查越界与二进制边界。
	patchBytes, err := s.readFullVerifiedPatch(ctx, req.Spec, req.Candidate)
	if err != nil {
		return isolatedCopyPrep{}, err
	}
	filePatches, err := patchtext.Parse(patchBytes)
	if err != nil {
		switch {
		case errors.Is(err, patchtext.ErrBinaryPatch):
			return isolatedCopyPrep{}, fmt.Errorf("%w: %v", ErrUnsupported, err)
		case errors.Is(err, patchtext.ErrPatchPathEscape):
			return isolatedCopyPrep{}, fmt.Errorf("%w: %v", ErrScopeExceeded, err)
		default:
			return isolatedCopyPrep{}, fmt.Errorf("%w: invalid frozen patch: %v", ErrTampered, err)
		}
	}
	if len(filePatches) == 0 {
		return isolatedCopyPrep{}, fmt.Errorf("%w: frozen patch has no file entries", ErrInvalid)
	}

	allowedPaths := req.Spec.Spec.Verification.AllowedPaths
	candChanged := changedPaths(base, candTree)
	if len(candChanged) == 0 {
		return isolatedCopyPrep{}, fmt.Errorf("%w: candidate has no changes", ErrInvalid)
	}
	for _, p := range candChanged {
		if !allowed(p, allowedPaths) {
			return isolatedCopyPrep{}, fmt.Errorf("%w: candidate path %q outside AllowedPaths", ErrScopeExceeded, p)
		}
	}
	for _, fp := range filePatches {
		if !allowed(fp.Path, allowedPaths) {
			return isolatedCopyPrep{}, fmt.Errorf("%w: patch path %q outside AllowedPaths", ErrScopeExceeded, fp.Path)
		}
	}

	// 4. 构造私有独立应用目录 <runDir>/delivery/<applyID>/applied，绝不触碰原工程。
	applyID := strings.TrimSpace(req.ApplyID)
	if applyID == "" {
		applyID = deriveDeliveryApplyID(req.Spec, req.Candidate)
	}
	if !applyIDPattern.MatchString(applyID) {
		return isolatedCopyPrep{}, fmt.Errorf("%w: invalid apply id %q", ErrInvalid, applyID)
	}
	deliveryDir := filepath.Join(runDir, "delivery", applyID)
	if !within(runDir, deliveryDir) {
		return isolatedCopyPrep{}, fmt.Errorf("%w: delivery dir escapes run dir", ErrInvalid)
	}
	appliedDir := filepath.Join(deliveryDir, "applied")

	if err := os.MkdirAll(deliveryDir, 0o700); err != nil {
		return isolatedCopyPrep{}, err
	}
	if fi, err := os.Lstat(deliveryDir); err != nil || !fi.IsDir() || fi.Mode()&fs.ModeSymlink != 0 {
		return isolatedCopyPrep{}, fmt.Errorf("%w: delivery dir is not a real directory", ErrTampered)
	}

	// 5. 若允许复用已封存独立副本且 appliedDir 已存在，则先严格核验其内容与补丁一致性；任何篡改直接报错。
	if req.ReuseFrozenCopy {
		if fi, err := os.Lstat(appliedDir); err == nil {
			if !fi.IsDir() || fi.Mode()&fs.ModeSymlink != 0 {
				return isolatedCopyPrep{}, fmt.Errorf("%w: sealed applied dir is not a real directory", ErrTampered)
			}
			appliedManifest, err := s.verifyAppliedDirMatches(sourceDir, appliedDir, base, candTree, patchDigest, allowedPaths)
			if err != nil {
				return isolatedCopyPrep{}, err
			}
			return isolatedCopyPrep{
				applyID:          applyID,
				runDir:           runDir,
				sourceDir:        sourceDir,
				candDir:          candDir,
				deliveryDir:      deliveryDir,
				appliedDir:       appliedDir,
				baseManifest:     base,
				candManifest:     candTree,
				appliedManifest:  appliedManifest,
				origSourceBefore: origBefore,
				changed:          candChanged,
				reused:           true,
			}, nil
		} else if !errors.Is(err, fs.ErrNotExist) {
			return isolatedCopyPrep{}, err
		}
	}

	// 6. 读取已封存基线树至内存并按零容错纯 Go 补丁引擎应用，落盘至全新独立副本。
	baseFiles, err := s.loadTreeFiles(ctx, sourceDir, base)
	if err != nil {
		return isolatedCopyPrep{}, err
	}
	appliedFiles, appliedChanged, err := patchtext.ApplyFiles(baseFiles, patchBytes)
	if err != nil {
		switch {
		case errors.Is(err, patchtext.ErrBinaryPatch):
			return isolatedCopyPrep{}, fmt.Errorf("%w: %v", ErrUnsupported, err)
		case errors.Is(err, patchtext.ErrPatchPathEscape):
			return isolatedCopyPrep{}, fmt.Errorf("%w: %v", ErrScopeExceeded, err)
		default:
			return isolatedCopyPrep{}, fmt.Errorf("%w: apply frozen patch to isolated baseline: %v", ErrTampered, err)
		}
	}
	for _, p := range appliedChanged {
		if !allowed(p, allowedPaths) {
			return isolatedCopyPrep{}, fmt.Errorf("%w: applied path %q outside AllowedPaths", ErrScopeExceeded, p)
		}
	}

	if err := s.materializeIsolatedFiles(ctx, appliedDir, appliedFiles); err != nil {
		_ = os.RemoveAll(appliedDir)
		return isolatedCopyPrep{}, err
	}
	appliedManifest, err := s.verifyAppliedDirMatches(sourceDir, appliedDir, base, candTree, patchDigest, allowedPaths)
	if err != nil {
		_ = os.RemoveAll(appliedDir)
		return isolatedCopyPrep{}, err
	}
	manifestPath := filepath.Join(deliveryDir, "applied.manifest.json")
	_ = os.Chmod(manifestPath, 0o600)
	if err := writeJSON(manifestPath, appliedManifest); err != nil {
		return isolatedCopyPrep{}, err
	}

	return isolatedCopyPrep{
		applyID:          applyID,
		runDir:           runDir,
		sourceDir:        sourceDir,
		candDir:          candDir,
		deliveryDir:      deliveryDir,
		appliedDir:       appliedDir,
		baseManifest:     base,
		candManifest:     candTree,
		appliedManifest:  appliedManifest,
		origSourceBefore: origBefore,
		changed:          appliedChanged,
		reused:           false,
	}, nil
}

func (s *Store) readFullVerifiedPatch(ctx context.Context, spec runmodel.RunSpec, cand runmodel.Candidate) ([]byte, error) {
	td, err := s.taskDir(string(spec.Task))
	if err != nil {
		return nil, err
	}
	artDir := filepath.Join(td, "artifacts")
	if err := s.verifyCandidateManifestFile(artDir, cand.ID, cand.TreeDigest); err != nil {
		return nil, err
	}
	f, fi, err := openVerifiedRegularFile(artDir, "patch-"+string(cand.ID)+".txt")
	if err != nil {
		return nil, err
	}
	defer f.Close()
	maxPatch := s.cfg.MaxTotalBytes
	if maxPatch < 64<<20 {
		maxPatch = 64 << 20
	}
	if fi.Size() > maxPatch {
		return nil, fmt.Errorf("%w: patch file exceeds limit", ErrTampered)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxPatch+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > maxPatch {
		return nil, fmt.Errorf("%w: patch file grew past limit", ErrTampered)
	}
	if hex.EncodeToString(sha256Sum(raw)) != cand.PatchDigest {
		return nil, fmt.Errorf("%w: patch artifact digest mismatch", ErrTampered)
	}
	return raw, nil
}

func (s *Store) loadTreeFiles(ctx context.Context, root string, manifest Manifest) (map[string]patchtext.File, error) {
	if len(manifest.Files) > s.cfg.MaxFiles {
		return nil, fmt.Errorf("%w: tree exceeds MaxFiles", ErrUnsupported)
	}
	files := make(map[string]patchtext.File, len(manifest.Files))
	var total int64
	for _, entry := range manifest.Files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := patchtext.ValidateRelPath(entry.Path); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrScopeExceeded, err)
		}
		p := filepath.Join(root, filepath.FromSlash(entry.Path))
		if !within(root, p) {
			return nil, fmt.Errorf("%w: baseline file escapes root", ErrScopeExceeded)
		}
		lfi, err := os.Lstat(p)
		if err != nil {
			return nil, err
		}
		if !lfi.Mode().IsRegular() || lfi.Mode()&fs.ModeSymlink != 0 {
			return nil, fmt.Errorf("%w: baseline entry %q is not a regular file", ErrTampered, entry.Path)
		}
		if lfi.Size() > s.cfg.MaxFileBytes {
			return nil, fmt.Errorf("%w: baseline file %q exceeds MaxFileBytes", ErrUnsupported, entry.Path)
		}
		total += lfi.Size()
		if total > s.cfg.MaxTotalBytes {
			return nil, fmt.Errorf("%w: baseline tree exceeds MaxTotalBytes", ErrUnsupported)
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return nil, err
		}
		if hex.EncodeToString(sha256Sum(data)) != entry.SHA256 {
			return nil, fmt.Errorf("%w: baseline file %q changed while reading", ErrTampered, entry.Path)
		}
		files[entry.Path] = patchtext.File{
			Data:   data,
			Mode:   entry.Mode,
			Binary: patchtext.IsBinaryBytes(data),
		}
	}
	return files, nil
}

func (s *Store) materializeIsolatedFiles(ctx context.Context, appliedDir string, files map[string]patchtext.File) error {
	if len(files) > s.cfg.MaxFiles {
		return fmt.Errorf("%w: applied tree exceeds MaxFiles", ErrUnsupported)
	}
	if err := os.RemoveAll(appliedDir); err != nil {
		return err
	}
	if err := os.MkdirAll(appliedDir, 0o700); err != nil {
		return err
	}
	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	var total int64
	for _, rel := range paths {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := patchtext.ValidateRelPath(rel); err != nil {
			return fmt.Errorf("%w: %v", ErrScopeExceeded, err)
		}
		f := files[rel]
		if int64(len(f.Data)) > s.cfg.MaxFileBytes {
			return fmt.Errorf("%w: applied file %q exceeds MaxFileBytes", ErrUnsupported, rel)
		}
		total += int64(len(f.Data))
		if total > s.cfg.MaxTotalBytes {
			return fmt.Errorf("%w: applied tree exceeds MaxTotalBytes", ErrUnsupported)
		}
		dst := filepath.Join(appliedDir, filepath.FromSlash(rel))
		if !within(appliedDir, dst) {
			return fmt.Errorf("%w: applied file %q escapes isolated dir", ErrScopeExceeded, rel)
		}
		if err := ensureNoSymlinkParents(appliedDir, filepath.Dir(dst)); err != nil {
			return err
		}
		mode := fs.FileMode(f.Mode) & 0o777
		if mode == 0 {
			mode = 0o600
		}
		mode |= 0o600 // 属主读写保留，不扩开放权限；执行位按应用结果保持
		if err := os.WriteFile(dst, f.Data, mode); err != nil {
			return err
		}
		if err := os.Chmod(dst, mode); err != nil {
			return err
		}
	}
	return nil
}

func ensureNoSymlinkParents(root, targetDir string) error {
	rel, err := filepath.Rel(root, targetDir)
	if err != nil {
		return fmt.Errorf("%w: relative dir error: %v", ErrScopeExceeded, err)
	}
	if rel == "." {
		return nil
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("%w: target dir escapes isolated root", ErrScopeExceeded)
	}
	cur := root
	for _, seg := range strings.Split(rel, string(filepath.Separator)) {
		if seg == "" || seg == "." {
			continue
		}
		cur = filepath.Join(cur, seg)
		if fi, err := os.Lstat(cur); err == nil {
			if !fi.IsDir() || fi.Mode()&fs.ModeSymlink != 0 {
				return fmt.Errorf("%w: non-directory or symlink parent in isolated copy", ErrTampered)
			}
			continue
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if err := os.Mkdir(cur, 0o700); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) verifyAppliedDirMatches(
	sourceDir, appliedDir string,
	base, cand Manifest,
	wantPatchDigest string,
	allowedPaths []string,
) (Manifest, error) {
	applied, err := s.buildManifest(appliedDir)
	if err != nil {
		return Manifest{}, fmt.Errorf("%w: scan applied independent copy: %v", ErrTampered, err)
	}
	if err := manifestsEquivalentForPatch(applied, cand); err != nil {
		return Manifest{}, fmt.Errorf("%w: %v", ErrTampered, err)
	}
	changed := changedPaths(base, applied)
	for _, p := range changed {
		if !allowed(p, allowedPaths) {
			return Manifest{}, fmt.Errorf("%w: applied path %q outside AllowedPaths", ErrScopeExceeded, p)
		}
	}
	recomputedPatch, _, err := s.buildPatchBetween(sourceDir, appliedDir, base, applied)
	if err != nil {
		return Manifest{}, err
	}
	if hex.EncodeToString(sha256Sum(recomputedPatch)) != wantPatchDigest {
		return Manifest{}, fmt.Errorf("%w: applied copy patch digest does not match frozen candidate", ErrTampered)
	}
	return applied, nil
}

// manifestsEquivalentForPatch 核对独立副本应用后的目录树与冻结候选逐文件字节一致、长度一致且可执行位一致。
func manifestsEquivalentForPatch(applied, cand Manifest) error {
	if len(applied.Files) != len(cand.Files) {
		return fmt.Errorf("applied file count %d does not match frozen candidate %d", len(applied.Files), len(cand.Files))
	}
	for i := range applied.Files {
		a, c := applied.Files[i], cand.Files[i]
		if a.Path != c.Path || a.Size != c.Size || a.SHA256 != c.SHA256 {
			return fmt.Errorf("applied file %q diverges from frozen candidate", a.Path)
		}
		if (a.Mode&0o100 != 0) != (c.Mode&0o100 != 0) {
			return fmt.Errorf("applied file %q executable mode diverges from frozen candidate", a.Path)
		}
	}
	return nil
}

func (s *Store) buildPatchBetween(baseDir, targetDir string, base, target Manifest) ([]byte, []string, error) {
	baseIdx := make(map[string]FileEntry, len(base.Files))
	for _, f := range base.Files {
		baseIdx[f.Path] = f
	}
	targetIdx := make(map[string]FileEntry, len(target.Files))
	changed := map[string]bool{}
	for _, f := range target.Files {
		targetIdx[f.Path] = f
		if b, ok := baseIdx[f.Path]; !ok || b.SHA256 != f.SHA256 || b.Mode != f.Mode || b.Size != f.Size {
			changed[f.Path] = true
		}
	}
	for p := range baseIdx {
		if _, ok := targetIdx[p]; !ok {
			changed[p] = true
		}
	}
	paths := make([]string, 0, len(changed))
	for p := range changed {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	var out bytes.Buffer
	var binary []string
	for _, p := range paths {
		bp := filepath.Join(baseDir, filepath.FromSlash(p))
		tp := filepath.Join(targetDir, filepath.FromSlash(p))
		bEntry, bOK := baseIdx[p]
		tEntry, tOK := targetIdx[p]
		entry := patchtext.Entry{
			Path:        p,
			HasOld:      bOK,
			HasNew:      tOK,
			CheckMode:   true,
			ContentSame: bOK && tOK && bEntry.SHA256 == tEntry.SHA256 && bEntry.Size == tEntry.Size,
		}
		if bOK {
			entry.Old.Mode = bEntry.Mode
		}
		if tOK {
			entry.New.Mode = tEntry.Mode
		}
		if !entry.ContentSame {
			if bOK {
				entry.Old.Binary = isBinary(bp)
			}
			if tOK {
				entry.New.Binary = isBinary(tp)
			}
			if !entry.Old.Binary && !entry.New.Binary {
				if bOK {
					data, err := os.ReadFile(bp)
					if err != nil {
						return nil, nil, err
					}
					entry.Old.Data = data
				}
				if tOK {
					data, err := os.ReadFile(tp)
					if err != nil {
						return nil, nil, err
					}
					entry.New.Data = data
				}
			}
		}
		if patchtext.WriteEntry(&out, entry) {
			binary = append(binary, p)
		}
	}
	return out.Bytes(), binary, nil
}
