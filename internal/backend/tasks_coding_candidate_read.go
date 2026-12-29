package backend

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"teda/internal/taskruntime"
	"teda/internal/uiprotocol"
	"teda/internal/verification"
)

const (
	codingCandidateMaxAPKBytes     = 256 << 20
	codingCandidateReceiptMaxBytes = 64 << 10
	codingCandidateMaxFiles        = verification.PreviewMaxFilesCap
	codingCandidateMaxZIPEntries   = 20000
	codingCandidateMaxZIPUnpacked  = 2 << 30
)

const (
	candidateExportProducer    = "teda-native-android-export-v1"
	candidateWebExportProducer = "teda-native-web-export-v1"
	candidateEvidenceMaxBytes  = 2 << 20
)

var (
	candidateAPKNamePattern      = regexp.MustCompile("^[A-Za-z0-9][A-Za-z0-9._-]{0,120}\\.apk$")
	candidateZIPNamePattern      = regexp.MustCompile("^[A-Za-z0-9][A-Za-z0-9._-]{0,120}\\.zip$")
	candidateEvidenceNamePattern = regexp.MustCompile("^evidence-[0-9a-f]{64}\\.json$")
)

const (
	codingCandidateMaxWebBytes    = 256 << 20
	codingCandidateMaxWebUnpacked = 512 << 20
	codingCandidateMaxWebEntries  = 4096
)

var candidateWebAllowedExt = map[string]bool{
	".html": true, ".htm": true, ".js": true, ".mjs": true, ".wasm": true, ".pck": true,
	".css": true, ".json": true, ".png": true, ".jpg": true, ".jpeg": true, ".webp": true,
	".svg": true, ".ico": true, ".gif": true, ".ogg": true, ".mp3": true, ".wav": true,
	".mp4": true, ".webm": true, ".ttf": true, ".woff": true, ".woff2": true, ".atlas": true, ".bin": true,
}

var candidateWebMediaExt = map[string]bool{
	".pck": true, ".png": true, ".jpg": true, ".jpeg": true, ".webp": true, ".svg": true,
	".ogg": true, ".mp3": true, ".wav": true, ".mp4": true, ".webm": true, ".ttf": true, ".woff": true, ".woff2": true,
}

type candidateWebManifest struct {
	Schema                   int     `json:"schema"`
	TaskID                   string  `json:"task_id"`
	Run                      string  `json:"run"`
	CandidateID              string  `json:"candidate_id"`
	Baseline                 string  `json:"baseline"`
	BaselineDigest           string  `json:"baseline_digest"`
	TreeDigest               string  `json:"tree_digest"`
	PatchDigest              string  `json:"patch_digest"`
	PackageName              string  `json:"package_name"`
	PackageSHA256            string  `json:"package_sha256"`
	PackageSize              int64   `json:"package_size"`
	GodotVersion             string  `json:"godot_version"`
	Toolchain                string  `json:"toolchain,omitempty"`
	Preset                   string  `json:"preset,omitempty"`
	ReportRef                string  `json:"report_ref,omitempty"`
	BuiltAt                  string  `json:"built_at"`
	Producer                 string  `json:"producer,omitempty"`
	FrozenGrantEpoch         *uint64 `json:"frozen_grant_epoch,omitempty"`
	GoalID                   string  `json:"goal_id,omitempty"`
	GoalRevision             string  `json:"goal_revision,omitempty"`
	RegisteredVerifierDigest string  `json:"registered_verifier_digest,omitempty"`
	EffectiveVerifierDigest  string  `json:"effective_verifier_digest,omitempty"`
	SnapshotDigest           string  `json:"snapshot_digest,omitempty"`
	ArtifactScopeDigest      string  `json:"artifact_scope_digest,omitempty"`
}

type CodingCandidateWebStream struct {
	File    *os.File
	Meta    candidateArtifactMeta
	Binding CodingCandidateReadBinding
}

// CodingCandidateReadBinding 是只读候选取件返回给受信入口的可复核版本证据，不含任何宿主路径。
type CodingCandidateReadBinding struct {
	TaskID         string `json:"task_id"`
	Run            string `json:"run"`
	CandidateID    string `json:"candidate_id"`
	WorkspaceRef   string `json:"workspace_ref"`
	GoalID         string `json:"goal_id"`
	TreeDigest     string `json:"tree_digest"`
	PatchDigest    string `json:"patch_digest"`
	VerifierDigest string `json:"verifier_digest,omitempty"`
	SnapshotDigest string `json:"snapshot_digest,omitempty"`
	FileCount      int    `json:"file_count,omitempty"`
	TotalBytes     int64  `json:"total_bytes,omitempty"`
}

type candidateArtifactMeta struct {
	FileName       string
	SHA256         string
	Size           int64
	ManifestDigest string
	BuiltAt        string
	GodotVersion   string
	Toolchain      string
	Preset         string
	ReportRef      string
	Producer       string
}

// CodingCandidateAPKStream 是私有收据目录中独立 APK 的只读流与已校验证据。
type CodingCandidateAPKStream struct {
	File    *os.File
	Meta    candidateArtifactMeta
	Binding CodingCandidateReadBinding
}

type candidateReceiptManifest struct {
	Schema                   int     `json:"schema"`
	TaskID                   string  `json:"task_id"`
	Run                      string  `json:"run"`
	CandidateID              string  `json:"candidate_id"`
	Baseline                 string  `json:"baseline"`
	BaselineDigest           string  `json:"baseline_digest"`
	TreeDigest               string  `json:"tree_digest"`
	PatchDigest              string  `json:"patch_digest"`
	APKName                  string  `json:"apk_name"`
	APKSHA256                string  `json:"apk_sha256"`
	APKSize                  int64   `json:"apk_size"`
	GodotVersion             string  `json:"godot_version"`
	Toolchain                string  `json:"toolchain,omitempty"`
	Preset                   string  `json:"preset,omitempty"`
	ReportRef                string  `json:"report_ref,omitempty"`
	BuiltAt                  string  `json:"built_at"`
	Producer                 string  `json:"producer,omitempty"`
	FrozenGrantEpoch         *uint64 `json:"frozen_grant_epoch,omitempty"`
	GoalID                   string  `json:"goal_id,omitempty"`
	GoalRevision             string  `json:"goal_revision,omitempty"`
	RegisteredVerifierDigest string  `json:"registered_verifier_digest,omitempty"`
	EffectiveVerifierDigest  string  `json:"effective_verifier_digest,omitempty"`
	SnapshotDigest           string  `json:"snapshot_digest,omitempty"`
	ArtifactScopeDigest      string  `json:"artifact_scope_digest,omitempty"`
}

type candidateReceiptCacheEntry struct {
	info fs.FileInfo
	meta candidateArtifactMeta
}

func candidateCacheKey(dir, manifestDigest, name string) string {
	return dir + "|" + manifestDigest + "|" + name
}

func (g validatedDeliveryGuard) readBinding() CodingCandidateReadBinding {
	return CodingCandidateReadBinding{
		TaskID:         g.dc.TaskID,
		Run:            string(g.dc.Candidate.Run),
		CandidateID:    string(g.dc.Candidate.ID),
		WorkspaceRef:   g.workspace.Ref,
		GoalID:         g.dc.CodingGoalID,
		TreeDigest:     g.dc.Candidate.TreeDigest,
		PatchDigest:    g.dc.Candidate.PatchDigest,
		VerifierDigest: g.verifierDigest,
		SnapshotDigest: g.snapshotDigest,
	}
}

func (g validatedDeliveryGuard) deliveryBindingOut() uiprotocol.TaskDeliveryBindingOut {
	return uiprotocol.TaskDeliveryBindingOut{
		TaskID:         g.dc.TaskID,
		Run:            string(g.dc.Candidate.Run),
		CandidateID:    string(g.dc.Candidate.ID),
		WorkspaceRef:   g.workspace.Ref,
		GoalID:         g.dc.CodingGoalID,
		GoalRevision:   g.dc.CodingGoalRevision,
		Baseline:       string(g.dc.Candidate.Baseline),
		BaselineDigest: g.dc.Candidate.BaselineDigest,
		TreeDigest:     g.dc.Candidate.TreeDigest,
		PatchDigest:    g.dc.Candidate.PatchDigest,
		VerifierDigest: g.verifierDigest,
		SnapshotDigest: g.snapshotDigest,
		ReadOnly:       true,
	}
}

func candidateReadGuardInput(req CodingDeliveryPreviewFSRequest) deliveryGuardInput {
	return deliveryGuardInput{
		expectedBackendInstanceID: req.ExpectedBackendInstanceID,
		taskID:                    req.TaskID,
		expectedRun:               req.ExpectedRun,
		expectedCandidateID:       req.ExpectedCandidateID,
		expectedPatchDigest:       req.ExpectedPatchDigest,
		expectedVerifierDigest:    req.ExpectedVerifierDigest,
		expectedWorkspaceRef:      req.ExpectedWorkspaceRef,
		expectedGoalID:            req.ExpectedGoalID,
	}
}

func (s *Service) validateCandidateReadGuard(ctx context.Context, req CodingDeliveryPreviewFSRequest) (validatedDeliveryGuard, *uiprotocol.Problem) {
	if strings.TrimSpace(req.ApplyID) != "" {
		return validatedDeliveryGuard{}, taskInvalid("候选取件不接受 apply_id。")
	}
	if strings.TrimSpace(req.ExpectedBackendInstanceID) == "" || strings.TrimSpace(req.ExpectedWorkspaceRef) == "" ||
		strings.TrimSpace(req.ExpectedGoalID) == "" || strings.TrimSpace(req.ExpectedCandidateID) == "" ||
		strings.TrimSpace(req.ExpectedRun) == "" || strings.TrimSpace(req.ExpectedPatchDigest) == "" {
		return validatedDeliveryGuard{}, taskInvalid("候选取件必须显式绑定后台实例、工程引用、目标、运行、候选与补丁摘要。")
	}
	return s.validateDeliveryGuardMode(ctx, candidateReadGuardInput(req), true)
}

func (s *Service) openCandidateReadFS(ctx context.Context, guard validatedDeliveryGuard) *uiprotocol.Problem {
	reader := s.tasks.previewReader()
	if reader == nil {
		return taskUnavailable("后台未配置冻结候选只读核验能力。")
	}
	pfs, err := reader.OpenPreviewFS(ctx, verification.PreviewRequest{
		Spec:                   guard.dc.Spec,
		Candidate:              guard.dc.Candidate,
		ExpectedPatchDigest:    guard.dc.Candidate.PatchDigest,
		ExpectedVerifierDigest: guard.verifierDigest,
		MaxFiles:               codingCandidateMaxFiles,
	})
	if err != nil {
		return deliveryProblem(ctx, err)
	}
	got := pfs.Binding()
	if got.TaskID != guard.dc.Spec.Task || got.Run != guard.dc.Candidate.Run || got.CandidateID != guard.dc.Candidate.ID ||
		got.TreeDigest != guard.dc.Candidate.TreeDigest || got.PatchDigest != guard.dc.Candidate.PatchDigest {
		return problem(uiprotocol.CodeEvidenceUnavailable, "冻结候选绑定与任务当前运行不一致，已拒绝取件。", false)
	}
	return nil
}

func (t *taskService) candidateArchiveWriter() verification.CandidateArchiveWriter {
	if t == nil {
		return nil
	}
	for _, v := range []any{t.cfg.PreviewReader, t.cfg.Artifacts} {
		if w, ok := v.(verification.CandidateArchiveWriter); ok && w != nil {
			return w
		}
	}
	return nil
}

// WriteCodingCandidateSource 通过受保护任务入口流式取回有界完整冻结源码 ZIP。
func (s *Service) WriteCodingCandidateSource(ctx context.Context, req CodingDeliveryPreviewFSRequest, w io.Writer, onBinding func(CodingCandidateReadBinding) error) *uiprotocol.Problem {
	guard, prob := s.validateCandidateReadGuard(ctx, req)
	if prob != nil {
		return prob
	}
	writer := s.tasks.candidateArchiveWriter()
	if writer == nil {
		return taskUnavailable("后台未配置冻结候选源码取件能力。")
	}
	binding := guard.readBinding()
	err := writer.WriteCandidateArchive(ctx, verification.PreviewRequest{
		Spec:                   guard.dc.Spec,
		Candidate:              guard.dc.Candidate,
		ExpectedPatchDigest:    guard.dc.Candidate.PatchDigest,
		ExpectedVerifierDigest: guard.verifierDigest,
	}, func(ab verification.CandidateArchiveBinding) error {
		if ab.TaskID != binding.TaskID || ab.Run != binding.Run || ab.CandidateID != binding.CandidateID ||
			ab.TreeDigest != binding.TreeDigest || ab.PatchDigest != binding.PatchDigest {
			return verification.ErrTampered
		}
		binding.FileCount, binding.TotalBytes = ab.FileCount, ab.TotalBytes
		if onBinding != nil {
			return onBinding(binding)
		}
		return nil
	}, w)
	if err != nil {
		return deliveryProblem(ctx, err)
	}
	return nil
}

func candidateReceiptDir(dc taskruntime.DeliveryContext) (string, error) {
	root := strings.TrimSpace(dc.TaskDir)
	if root == "" {
		return "", fmt.Errorf("%w: task private dir missing", verification.ErrTampered)
	}
	if fi, err := os.Lstat(root); err != nil {
		return "", err
	} else if !fi.IsDir() || fi.Mode()&fs.ModeSymlink != 0 {
		return "", fmt.Errorf("%w: task private dir is not a real directory", verification.ErrTampered)
	}
	dir := filepath.Join(root, "delivery-receipts", string(dc.Candidate.Run), string(dc.Candidate.ID))
	rel, err := filepath.Rel(root, dir)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%w: receipt path escapes task dir", verification.ErrInvalid)
	}
	cur := root
	for _, seg := range strings.Split(rel, string(filepath.Separator)) {
		cur = filepath.Join(cur, seg)
		fi, err := os.Lstat(cur)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return "", fs.ErrNotExist
			}
			return "", err
		}
		if !fi.IsDir() || fi.Mode()&fs.ModeSymlink != 0 {
			return "", fmt.Errorf("%w: receipt dir is not a real directory", verification.ErrTampered)
		}
	}
	return dir, nil
}

func openCandidateReceiptFile(dir, name string) (*os.File, os.FileInfo, error) {
	if name == "" || path.Base(name) != name || strings.ContainsAny(name, "/\\\x00") {
		return nil, nil, fmt.Errorf("%w: invalid receipt file name", verification.ErrInvalid)
	}
	p := filepath.Join(dir, name)
	rel, err := filepath.Rel(dir, p)
	if err != nil || rel != name {
		return nil, nil, fmt.Errorf("%w: receipt file escapes dir", verification.ErrInvalid)
	}
	lfi, err := os.Lstat(p)
	if err != nil {
		return nil, nil, err
	}
	if !lfi.Mode().IsRegular() || lfi.Mode()&fs.ModeSymlink != 0 {
		return nil, nil, fmt.Errorf("%w: receipt file is not a regular file", verification.ErrTampered)
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, nil, err
	}
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() || !os.SameFile(lfi, fi) {
		_ = f.Close()
		return nil, nil, fmt.Errorf("%w: receipt file changed while opening", verification.ErrTampered)
	}
	return f, fi, nil
}

func validateReceiptText(value string, max int) bool {
	if value != strings.TrimSpace(value) || value == "" || len(value) > max || strings.ContainsAny(value, "\r\n\x00") {
		return false
	}
	return true
}

func validateCandidateBindingManifest(manifest candidateReceiptManifest, guard validatedDeliveryGuard) *uiprotocol.Problem {
	if manifest.Schema != 1 || manifest.TaskID != guard.dc.TaskID || manifest.Run != string(guard.dc.Candidate.Run) ||
		manifest.CandidateID != string(guard.dc.Candidate.ID) || manifest.Baseline != string(guard.dc.Candidate.Baseline) ||
		manifest.BaselineDigest != guard.dc.Candidate.BaselineDigest || manifest.TreeDigest != guard.dc.Candidate.TreeDigest ||
		manifest.PatchDigest != guard.dc.Candidate.PatchDigest {
		return problem(uiprotocol.CodeEvidenceUnavailable, "独立构建收据与当前任务运行/候选/树摘要不符，已拒绝。", false)
	}
	return nil
}

func candidateProducedProofPresent(m candidateReceiptManifest) bool {
	return candidateProducedProofFields(m.Producer, m.FrozenGrantEpoch, m.GoalID, m.GoalRevision,
		m.RegisteredVerifierDigest, m.EffectiveVerifierDigest, m.SnapshotDigest)
}

func candidateWebProducedProofPresent(m candidateWebManifest) bool {
	return candidateProducedProofFields(m.Producer, m.FrozenGrantEpoch, m.GoalID, m.GoalRevision,
		m.RegisteredVerifierDigest, m.EffectiveVerifierDigest, m.SnapshotDigest)
}

func candidateProducedProofFields(producer string, epoch *uint64, goalID, goalRevision, registered, effective, snapshot string) bool {
	return producer != "" || epoch != nil || goalID != "" || goalRevision != "" ||
		registered != "" || effective != "" || snapshot != ""
}

func validateCandidateManifestProof(dir string, manifest candidateReceiptManifest, guard validatedDeliveryGuard) *uiprotocol.Problem {
	if !candidateProducedProofPresent(manifest) {
		return nil
	}
	return validateCandidateProducedProof(dir, "独立 APK 收据", candidateExportProducer, manifest.Producer,
		manifest.FrozenGrantEpoch, manifest.GoalID, manifest.GoalRevision, manifest.RegisteredVerifierDigest,
		manifest.EffectiveVerifierDigest, manifest.SnapshotDigest, manifest.ReportRef, guard)
}

func validateCandidateWebManifestProof(dir string, manifest candidateWebManifest, guard validatedDeliveryGuard) *uiprotocol.Problem {
	if !candidateWebProducedProofPresent(manifest) {
		return nil
	}
	return validateCandidateProducedProof(dir, "独立网页收据", candidateWebExportProducer, manifest.Producer,
		manifest.FrozenGrantEpoch, manifest.GoalID, manifest.GoalRevision, manifest.RegisteredVerifierDigest,
		manifest.EffectiveVerifierDigest, manifest.SnapshotDigest, manifest.ReportRef, guard)
}

func validateCandidateProducedProof(dir, kind, wantProducer, producer string, epoch *uint64, goalID, goalRevision, registered, effective, snapshot, reportRef string, guard validatedDeliveryGuard) *uiprotocol.Problem {
	reject := func(msg string) *uiprotocol.Problem {
		return problem(uiprotocol.CodeEvidenceUnavailable, msg, false)
	}
	if producer != wantProducer {
		return reject(kind + "的导出者标记不受信任，已拒绝。")
	}
	if epoch == nil || *epoch != guard.dc.GrantEpoch {
		return reject(kind + "的冻结授权代次与当前任务不符，已拒绝。")
	}
	if goalID != guard.dc.CodingGoalID || goalRevision != guard.dc.CodingGoalRevision {
		return reject(kind + "绑定的目标与当前任务不符，已拒绝。")
	}
	if !verification.IsSHA256Hex(registered) || registered != verifierRegisteredDigest(guard.dc.Spec.Spec.Verification) {
		return reject(kind + "的登记验收器摘要与当前任务不符，已拒绝。")
	}
	if !verification.IsSHA256Hex(effective) || effective != guard.verifierDigest {
		return reject(kind + "的有效验收器摘要与当前运行不符，已拒绝。")
	}
	if snapshot != guard.snapshotDigest {
		return reject(kind + "的冻结快照摘要与当前运行不符，已拒绝。")
	}
	if !candidateEvidenceNamePattern.MatchString(reportRef) {
		return reject(kind + "缺少受信私有证据引用，已拒绝。")
	}
	f, fi, err := openCandidateReceiptFile(dir, reportRef)
	if err != nil {
		return reject(kind + "引用的私有证据缺失或不可读，已拒绝。")
	}
	if fi.Size() <= 0 || fi.Size() > candidateEvidenceMaxBytes {
		_ = f.Close()
		return reject(kind + "引用的私有证据大小不合法，已拒绝。")
	}
	h := sha256.New()
	n, readErr := io.Copy(h, io.LimitReader(f, candidateEvidenceMaxBytes+1))
	closeErr := f.Close()
	want := strings.TrimSuffix(strings.TrimPrefix(reportRef, "evidence-"), ".json")
	if readErr != nil || closeErr != nil || n <= 0 || n > candidateEvidenceMaxBytes || hex.EncodeToString(h.Sum(nil)) != want {
		return reject(kind + "引用的私有证据摘要不符，已拒绝。")
	}
	return nil
}

func validateAPKZip(f *os.File, size int64) error {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	zr, err := zip.NewReader(f, size)
	if err != nil {
		return fmt.Errorf("%w: apk is not a regular zip archive", verification.ErrTampered)
	}
	if len(zr.File) == 0 || len(zr.File) > codingCandidateMaxZIPEntries {
		return fmt.Errorf("%w: apk zip entry count out of range", verification.ErrTampered)
	}
	foundManifest := false
	var total uint64
	for _, zf := range zr.File {
		if zf.Flags&1 != 0 {
			return fmt.Errorf("%w: apk zip entry encrypted", verification.ErrTampered)
		}
		name := zf.Name
		if name == "" || strings.HasPrefix(name, "/") || strings.ContainsAny(name, "\\\x00") {
			return fmt.Errorf("%w: apk zip entry name invalid", verification.ErrTampered)
		}
		for _, seg := range strings.Split(strings.TrimSuffix(name, "/"), "/") {
			if seg == "" || seg == "." || seg == ".." {
				return fmt.Errorf("%w: apk zip entry path escapes", verification.ErrTampered)
			}
		}
		total += zf.UncompressedSize64
		if total > codingCandidateMaxZIPUnpacked {
			return fmt.Errorf("%w: apk zip unpacked size exceeds limit", verification.ErrTampered)
		}
		if name != "AndroidManifest.xml" {
			continue
		}
		if zf.FileInfo().IsDir() || zf.UncompressedSize64 == 0 || zf.UncompressedSize64 > 8<<20 ||
			(zf.Method != zip.Store && zf.Method != zip.Deflate) {
			return fmt.Errorf("%w: AndroidManifest.xml entry invalid", verification.ErrTampered)
		}
		rc, err := zf.Open()
		if err != nil {
			return fmt.Errorf("%w: AndroidManifest.xml unreadable", verification.ErrTampered)
		}
		data, readErr := io.ReadAll(io.LimitReader(rc, (8<<20)+1))
		closeErr := rc.Close()
		if readErr != nil || closeErr != nil || len(data) == 0 || uint64(len(data)) != zf.UncompressedSize64 {
			return fmt.Errorf("%w: AndroidManifest.xml damaged", verification.ErrTampered)
		}
		foundManifest = true
	}
	if !foundManifest {
		return fmt.Errorf("%w: apk zip missing AndroidManifest.xml", verification.ErrTampered)
	}
	_, err = f.Seek(0, io.SeekStart)
	return err
}

func (s *Service) cacheCandidateMeta(dir, key string, fi fs.FileInfo, meta candidateArtifactMeta) {
	s.candidateReceiptMu.Lock()
	defer s.candidateReceiptMu.Unlock()
	if s.candidateReceipts == nil {
		s.candidateReceipts = map[string]candidateReceiptCacheEntry{}
	}
	if len(s.candidateReceipts) > 128 {
		for k := range s.candidateReceipts {
			delete(s.candidateReceipts, k)
			break
		}
	}
	s.candidateReceipts[key] = candidateReceiptCacheEntry{info: fi, meta: meta}
}

func (s *Service) cachedCandidateMeta(key string, fi fs.FileInfo) (candidateArtifactMeta, bool) {
	s.candidateReceiptMu.Lock()
	defer s.candidateReceiptMu.Unlock()
	entry, ok := s.candidateReceipts[key]
	if !ok || entry.info == nil || !os.SameFile(entry.info, fi) || entry.info.Size() != fi.Size() ||
		!entry.info.ModTime().Equal(fi.ModTime()) {
		return candidateArtifactMeta{}, false
	}
	return entry.meta, true
}

// loadCandidateReceipt 读取并严格校验独立 APK 收据；useCache 仅用于只读状态查询，下载始终全量复算摘要与 ZIP。
func (s *Service) loadCandidateReceipt(guard validatedDeliveryGuard, useCache bool) (stream CodingCandidateAPKStream, found bool, prob *uiprotocol.Problem) {
	dir, err := candidateReceiptDir(guard.dc)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return CodingCandidateAPKStream{}, false, nil
		}
		return CodingCandidateAPKStream{}, false, deliveryProblem(context.Background(), err)
	}
	mf, fi, err := openCandidateReceiptFile(dir, "manifest.json")
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return CodingCandidateAPKStream{}, false, nil
		}
		return CodingCandidateAPKStream{}, false, deliveryProblem(context.Background(), err)
	}
	if fi.Size() <= 0 || fi.Size() > codingCandidateReceiptMaxBytes {
		_ = mf.Close()
		return CodingCandidateAPKStream{}, false, problem(uiprotocol.CodeEvidenceUnavailable, "独立 APK 收据清单大小不合法，已拒绝。", false)
	}
	raw, err := io.ReadAll(io.LimitReader(mf, codingCandidateReceiptMaxBytes+1))
	_ = mf.Close()
	if err != nil {
		return CodingCandidateAPKStream{}, false, deliveryProblem(context.Background(), err)
	}
	if len(raw) > codingCandidateReceiptMaxBytes {
		return CodingCandidateAPKStream{}, false, problem(uiprotocol.CodeEvidenceUnavailable, "独立 APK 收据清单超出上限，已拒绝。", false)
	}
	var manifest candidateReceiptManifest
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&manifest); err != nil {
		return CodingCandidateAPKStream{}, false, problem(uiprotocol.CodeEvidenceUnavailable, "独立 APK 收据清单格式不合法，已拒绝。", false)
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return CodingCandidateAPKStream{}, false, problem(uiprotocol.CodeEvidenceUnavailable, "独立 APK 收据清单含多余内容，已拒绝。", false)
	}
	if p := validateCandidateBindingManifest(manifest, guard); p != nil {
		return CodingCandidateAPKStream{}, false, p
	}
	if p := validateCandidateArtifactScope(manifest.ArtifactScopeDigest, guard); p != nil {
		return CodingCandidateAPKStream{}, false, p
	}
	if p := candidateExportPlatformApproved(guard, uiprotocol.CandidateExportPlatformAndroid); p != nil {
		return CodingCandidateAPKStream{}, false, p
	}
	if !candidateAPKNamePattern.MatchString(manifest.APKName) || !verification.IsSHA256Hex(manifest.APKSHA256) ||
		manifest.APKSize <= 0 || manifest.APKSize > codingCandidateMaxAPKBytes {
		return CodingCandidateAPKStream{}, false, problem(uiprotocol.CodeEvidenceUnavailable, "独立 APK 收据清单中的产物字段不合法，已拒绝。", false)
	}
	if !validateReceiptText(manifest.GodotVersion, 120) || !validateReceiptText(manifest.BuiltAt, 64) {
		return CodingCandidateAPKStream{}, false, problem(uiprotocol.CodeEvidenceUnavailable, "独立 APK 收据缺少可见的 Godot 版本或构建时间，已拒绝。", false)
	}
	if _, err := time.Parse(time.RFC3339, manifest.BuiltAt); err != nil {
		return CodingCandidateAPKStream{}, false, problem(uiprotocol.CodeEvidenceUnavailable, "独立 APK 收据构建时间格式不合法，已拒绝。", false)
	}
	if (manifest.Toolchain == "" && manifest.Preset == "" && manifest.ReportRef == "") ||
		(manifest.Toolchain != "" && !validateReceiptText(manifest.Toolchain, 256)) ||
		(manifest.Preset != "" && !validateReceiptText(manifest.Preset, 256)) ||
		(manifest.ReportRef != "" && !validateReceiptText(manifest.ReportRef, 512)) {
		return CodingCandidateAPKStream{}, false, problem(uiprotocol.CodeEvidenceUnavailable, "独立 APK 收据缺少工具链/预设依据或受信报告引用，已拒绝。", false)
	}
	if p := validateCandidateManifestProof(dir, manifest, guard); p != nil {
		return CodingCandidateAPKStream{}, false, p
	}
	af, afi, err := openCandidateReceiptFile(dir, manifest.APKName)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return CodingCandidateAPKStream{}, false, problem(uiprotocol.CodeEvidenceUnavailable, "独立 APK 收据声明的产物文件缺失，已拒绝。", false)
		}
		return CodingCandidateAPKStream{}, false, deliveryProblem(context.Background(), err)
	}
	if afi.Size() != manifest.APKSize {
		_ = af.Close()
		return CodingCandidateAPKStream{}, false, problem(uiprotocol.CodeEvidenceUnavailable, "独立 APK 大小与收据清单不符，已拒绝。", false)
	}
	mh := sha256.Sum256(raw)
	meta := candidateArtifactMeta{
		FileName: manifest.APKName, SHA256: manifest.APKSHA256, Size: manifest.APKSize,
		ManifestDigest: hex.EncodeToString(mh[:]), BuiltAt: manifest.BuiltAt,
		GodotVersion: manifest.GodotVersion, Toolchain: manifest.Toolchain, Preset: manifest.Preset, ReportRef: manifest.ReportRef,
		Producer: manifest.Producer,
	}
	key := candidateCacheKey(dir, meta.ManifestDigest, manifest.APKName)
	if useCache {
		if cached, ok := s.cachedCandidateMeta(key, afi); ok {
			_ = af.Close()
			return CodingCandidateAPKStream{Meta: cached, Binding: guard.readBinding()}, true, nil
		}
	}
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(af, manifest.APKSize+1))
	if err != nil || n != manifest.APKSize || hex.EncodeToString(h.Sum(nil)) != manifest.APKSHA256 {
		_ = af.Close()
		return CodingCandidateAPKStream{}, false, problem(uiprotocol.CodeEvidenceUnavailable, "独立 APK 摘要与收据清单不符，已拒绝。", false)
	}
	if err := validateAPKZip(af, manifest.APKSize); err != nil {
		_ = af.Close()
		return CodingCandidateAPKStream{}, false, problem(uiprotocol.CodeEvidenceUnavailable, "独立 APK 不是包含 AndroidManifest.xml 的常规 ZIP，已拒绝。", false)
	}
	s.cacheCandidateMeta(dir, key, afi, meta)
	if !useCache {
		return CodingCandidateAPKStream{File: af, Meta: meta, Binding: guard.readBinding()}, true, nil
	}
	_ = af.Close()
	return CodingCandidateAPKStream{Meta: meta, Binding: guard.readBinding()}, true, nil
}

// OpenCodingCandidateAPK 校验冻结候选树及私有收据目录中的独立 APK 与 manifest 后，返回只读流。
func (s *Service) OpenCodingCandidateAPK(ctx context.Context, req CodingDeliveryPreviewFSRequest) (CodingCandidateAPKStream, bool, *uiprotocol.Problem) {
	guard, prob := s.validateCandidateReadGuard(ctx, req)
	if prob != nil {
		return CodingCandidateAPKStream{}, false, prob
	}
	if prob := s.openCandidateReadFS(ctx, guard); prob != nil {
		return CodingCandidateAPKStream{}, false, prob
	}
	stream, found, prob := s.loadCandidateReceipt(guard, false)
	if prob != nil {
		return CodingCandidateAPKStream{}, false, prob
	}
	if !found {
		return CodingCandidateAPKStream{}, false, nil
	}
	return stream, true, nil
}

func candidateArtifactOut(meta candidateArtifactMeta) uiprotocol.TaskCandidateArtifactOut {
	return uiprotocol.TaskCandidateArtifactOut{
		Status: "built_waiting_review", StatusLabel: "已构建，等待独立试玩",
		FileName: meta.FileName, SHA256: meta.SHA256, Size: meta.Size,
		ManifestDigest: meta.ManifestDigest, BuiltAt: meta.BuiltAt,
		GodotVersion: meta.GodotVersion, Toolchain: meta.Toolchain, Preset: meta.Preset, ReportRef: meta.ReportRef,
	}
}

// GetCodingCandidateDelivery 返回按 task/run/candidate 定位的独立 APK 状态与构建事实；只读，不推进试玩或交付决定。
func (s *Service) GetCodingCandidateDelivery(ctx context.Context, args uiprotocol.TaskCandidateDeliveryArgs) (uiprotocol.TaskCandidateDeliveryOut, *uiprotocol.Problem) {
	var out uiprotocol.TaskCandidateDeliveryOut
	guard, prob := s.validateCandidateReadGuard(ctx, CodingDeliveryPreviewFSRequest{
		ExpectedBackendInstanceID: args.ExpectedBackendInstanceID,
		TaskID:                    args.TaskID,
		ExpectedRun:               args.ExpectedRun,
		ExpectedCandidateID:       args.ExpectedCandidateID,
		ExpectedPatchDigest:       args.ExpectedPatchDigest,
		ExpectedVerifierDigest:    args.ExpectedVerifierDigest,
		ExpectedWorkspaceRef:      args.ExpectedWorkspaceRef,
		ExpectedGoalID:            args.ExpectedGoalID,
	})
	if prob != nil {
		return out, prob
	}
	if prob := s.openCandidateReadFS(ctx, guard); prob != nil {
		return out, prob
	}
	out.Binding = guard.deliveryBindingOut()
	out.SourceAvailable = true
	out.Android = s.candidateAndroidStatus(guard)
	out.Web = s.candidateWebStatus(guard)
	return out, nil
}

func candidateArtifactStatus(kind string, load func() (candidateArtifactMeta, bool, *uiprotocol.Problem)) uiprotocol.TaskCandidateArtifactOut {
	meta, found, prob := load()
	label := "APK"
	if kind == "web" {
		label = "网页 ZIP"
	}
	switch {
	case prob != nil:
		return uiprotocol.TaskCandidateArtifactOut{Status: "invalid", StatusLabel: "独立 " + label + " 收据校验未通过", Detail: prob.Message}
	case !found:
		return uiprotocol.TaskCandidateArtifactOut{
			Status: "missing", StatusLabel: "尚无独立 " + label + " 构建产物",
			Detail: "冻结候选未包含独立 " + label + "；产物必须由受信验收员在冻结后导出到私有收据目录。",
		}
	default:
		return candidateArtifactOut(meta)
	}
}

func validateWebZip(f *os.File, size int64) error {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	zr, err := zip.NewReader(f, size)
	if err != nil {
		return fmt.Errorf("%w: web package is not a regular zip archive", verification.ErrTampered)
	}
	if len(zr.File) == 0 || len(zr.File) > codingCandidateMaxWebEntries {
		return fmt.Errorf("%w: web zip entry count out of range", verification.ErrTampered)
	}
	hasIndex, hasScript, hasWasm, hasAsset := false, false, false, false
	seen := map[string]bool{}
	var total uint64
	for _, zf := range zr.File {
		if zf.Flags&1 != 0 {
			return fmt.Errorf("%w: web zip entry encrypted", verification.ErrTampered)
		}
		name := zf.Name
		if name == "" || strings.HasPrefix(name, "/") || strings.ContainsAny(name, "\\\x00") {
			return fmt.Errorf("%w: web zip entry name invalid", verification.ErrTampered)
		}
		isDir := strings.HasSuffix(name, "/")
		trimmed := strings.TrimSuffix(name, "/")
		if trimmed == "" {
			return fmt.Errorf("%w: web zip entry empty", verification.ErrTampered)
		}
		for _, seg := range strings.Split(trimmed, "/") {
			if seg == "" || seg == "." || seg == ".." || strings.HasPrefix(seg, ".") {
				return fmt.Errorf("%w: web zip entry path invalid", verification.ErrTampered)
			}
		}
		if seen[trimmed] {
			return fmt.Errorf("%w: web zip duplicate entry", verification.ErrTampered)
		}
		seen[trimmed] = true
		if zf.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: web zip symlink rejected", verification.ErrTampered)
		}
		if zf.UncompressedSize64 > uint64(codingCandidateMaxWebUnpacked) {
			return fmt.Errorf("%w: web zip entry too large", verification.ErrTampered)
		}
		total += zf.UncompressedSize64
		if total > uint64(codingCandidateMaxWebUnpacked) {
			return fmt.Errorf("%w: web zip unpacked size exceeds limit", verification.ErrTampered)
		}
		if isDir {
			if !zf.FileInfo().IsDir() {
				return fmt.Errorf("%w: web zip directory entry invalid", verification.ErrTampered)
			}
			continue
		}
		if zf.FileInfo().IsDir() || (zf.Method != zip.Store && zf.Method != zip.Deflate) {
			return fmt.Errorf("%w: web zip entry invalid", verification.ErrTampered)
		}
		ext := strings.ToLower(path.Ext(trimmed))
		if !candidateWebAllowedExt[ext] {
			return fmt.Errorf("%w: web zip contains disallowed or source file", verification.ErrTampered)
		}
		if trimmed == "index.html" {
			if zf.UncompressedSize64 == 0 || zf.UncompressedSize64 > 8<<20 {
				return fmt.Errorf("%w: web index.html invalid", verification.ErrTampered)
			}
			rc, err := zf.Open()
			if err != nil {
				return fmt.Errorf("%w: web index.html unreadable", verification.ErrTampered)
			}
			n, readErr := io.Copy(io.Discard, io.LimitReader(rc, (8<<20)+1))
			closeErr := rc.Close()
			if readErr != nil || closeErr != nil || n == 0 || uint64(n) != zf.UncompressedSize64 {
				return fmt.Errorf("%w: web index.html damaged", verification.ErrTampered)
			}
			hasIndex = true
		}
		switch {
		case ext == ".js" || ext == ".mjs":
			hasScript = true
		case ext == ".wasm":
			hasWasm = true
		case candidateWebMediaExt[ext]:
			hasAsset = true
		}
	}
	if !hasIndex || !hasScript || !hasWasm || !hasAsset {
		return fmt.Errorf("%w: web zip must contain root index.html, script, wasm and asset/pck", verification.ErrTampered)
	}
	_, err = f.Seek(0, io.SeekStart)
	return err
}

// loadCandidateWebReceipt 读取并严格校验独立网页 ZIP 收据；与 Android 收据分开，互不覆盖。
func (s *Service) loadCandidateWebReceipt(guard validatedDeliveryGuard, useCache bool) (stream CodingCandidateWebStream, found bool, prob *uiprotocol.Problem) {
	dir, err := candidateReceiptDir(guard.dc)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return CodingCandidateWebStream{}, false, nil
		}
		return CodingCandidateWebStream{}, false, deliveryProblem(context.Background(), err)
	}
	mf, fi, err := openCandidateReceiptFile(dir, "web-manifest.json")
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return CodingCandidateWebStream{}, false, nil
		}
		return CodingCandidateWebStream{}, false, deliveryProblem(context.Background(), err)
	}
	if fi.Size() <= 0 || fi.Size() > codingCandidateReceiptMaxBytes {
		_ = mf.Close()
		return CodingCandidateWebStream{}, false, problem(uiprotocol.CodeEvidenceUnavailable, "独立网页收据清单大小不合法，已拒绝。", false)
	}
	raw, err := io.ReadAll(io.LimitReader(mf, codingCandidateReceiptMaxBytes+1))
	_ = mf.Close()
	if err != nil {
		return CodingCandidateWebStream{}, false, deliveryProblem(context.Background(), err)
	}
	if len(raw) > codingCandidateReceiptMaxBytes {
		return CodingCandidateWebStream{}, false, problem(uiprotocol.CodeEvidenceUnavailable, "独立网页收据清单超出上限，已拒绝。", false)
	}
	var manifest candidateWebManifest
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&manifest); err != nil {
		return CodingCandidateWebStream{}, false, problem(uiprotocol.CodeEvidenceUnavailable, "独立网页收据清单格式不合法，已拒绝。", false)
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return CodingCandidateWebStream{}, false, problem(uiprotocol.CodeEvidenceUnavailable, "独立网页收据清单含多余内容，已拒绝。", false)
	}
	if manifest.Schema != 1 || manifest.TaskID != guard.dc.TaskID || manifest.Run != string(guard.dc.Candidate.Run) ||
		manifest.CandidateID != string(guard.dc.Candidate.ID) || manifest.Baseline != string(guard.dc.Candidate.Baseline) ||
		manifest.BaselineDigest != guard.dc.Candidate.BaselineDigest || manifest.TreeDigest != guard.dc.Candidate.TreeDigest ||
		manifest.PatchDigest != guard.dc.Candidate.PatchDigest {
		return CodingCandidateWebStream{}, false, problem(uiprotocol.CodeEvidenceUnavailable, "独立网页收据与当前任务运行/候选/树摘要不符，已拒绝。", false)
	}
	if !candidateZIPNamePattern.MatchString(manifest.PackageName) || !verification.IsSHA256Hex(manifest.PackageSHA256) ||
		manifest.PackageSize <= 0 || manifest.PackageSize > codingCandidateMaxWebBytes {
		return CodingCandidateWebStream{}, false, problem(uiprotocol.CodeEvidenceUnavailable, "独立网页收据清单中的包字段不合法，已拒绝。", false)
	}
	if !validateReceiptText(manifest.GodotVersion, 120) || !validateReceiptText(manifest.BuiltAt, 64) {
		return CodingCandidateWebStream{}, false, problem(uiprotocol.CodeEvidenceUnavailable, "独立网页收据缺少可见的 Godot 版本或构建时间，已拒绝。", false)
	}
	if _, err := time.Parse(time.RFC3339, manifest.BuiltAt); err != nil {
		return CodingCandidateWebStream{}, false, problem(uiprotocol.CodeEvidenceUnavailable, "独立网页收据构建时间格式不合法，已拒绝。", false)
	}
	if (manifest.Toolchain == "" && manifest.Preset == "" && manifest.ReportRef == "") ||
		(manifest.Toolchain != "" && !validateReceiptText(manifest.Toolchain, 256)) ||
		(manifest.Preset != "" && !validateReceiptText(manifest.Preset, 256)) ||
		(manifest.ReportRef != "" && !validateReceiptText(manifest.ReportRef, 512)) {
		return CodingCandidateWebStream{}, false, problem(uiprotocol.CodeEvidenceUnavailable, "独立网页收据缺少工具链/预设依据或受信报告引用，已拒绝。", false)
	}
	if p := validateCandidateWebManifestProof(dir, manifest, guard); p != nil {
		return CodingCandidateWebStream{}, false, p
	}
	if p := validateCandidateArtifactScope(manifest.ArtifactScopeDigest, guard); p != nil {
		return CodingCandidateWebStream{}, false, p
	}
	if p := candidateExportPlatformApproved(guard, uiprotocol.CandidateExportPlatformWeb); p != nil {
		return CodingCandidateWebStream{}, false, p
	}
	af, afi, err := openCandidateReceiptFile(dir, manifest.PackageName)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return CodingCandidateWebStream{}, false, problem(uiprotocol.CodeEvidenceUnavailable, "独立网页收据声明的包文件缺失，已拒绝。", false)
		}
		return CodingCandidateWebStream{}, false, deliveryProblem(context.Background(), err)
	}
	if afi.Size() != manifest.PackageSize {
		_ = af.Close()
		return CodingCandidateWebStream{}, false, problem(uiprotocol.CodeEvidenceUnavailable, "独立网页包大小与收据清单不符，已拒绝。", false)
	}
	mh := sha256.Sum256(raw)
	meta := candidateArtifactMeta{
		FileName: manifest.PackageName, SHA256: manifest.PackageSHA256, Size: manifest.PackageSize,
		ManifestDigest: hex.EncodeToString(mh[:]), BuiltAt: manifest.BuiltAt,
		GodotVersion: manifest.GodotVersion, Toolchain: manifest.Toolchain, Preset: manifest.Preset, ReportRef: manifest.ReportRef,
		Producer: manifest.Producer,
	}
	key := candidateCacheKey(dir, "web|"+meta.ManifestDigest, manifest.PackageName)
	if useCache {
		if cached, ok := s.cachedCandidateMeta(key, afi); ok {
			_ = af.Close()
			return CodingCandidateWebStream{Meta: cached, Binding: guard.readBinding()}, true, nil
		}
	}
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(af, manifest.PackageSize+1))
	if err != nil || n != manifest.PackageSize || hex.EncodeToString(h.Sum(nil)) != manifest.PackageSHA256 {
		_ = af.Close()
		return CodingCandidateWebStream{}, false, problem(uiprotocol.CodeEvidenceUnavailable, "独立网页包摘要与收据清单不符，已拒绝。", false)
	}
	if err := validateWebZip(af, manifest.PackageSize); err != nil {
		_ = af.Close()
		return CodingCandidateWebStream{}, false, problem(uiprotocol.CodeEvidenceUnavailable, "独立网页包未通过结构/内容校验（需根 index.html、脚本、Wasm、素材且不得含源码），已拒绝。", false)
	}
	s.cacheCandidateMeta(dir, key, afi, meta)
	if !useCache {
		return CodingCandidateWebStream{File: af, Meta: meta, Binding: guard.readBinding()}, true, nil
	}
	_ = af.Close()
	return CodingCandidateWebStream{Meta: meta, Binding: guard.readBinding()}, true, nil
}

func (s *Service) OpenCodingCandidateWeb(ctx context.Context, req CodingDeliveryPreviewFSRequest) (CodingCandidateWebStream, bool, *uiprotocol.Problem) {
	guard, prob := s.validateCandidateReadGuard(ctx, req)
	if prob != nil {
		return CodingCandidateWebStream{}, false, prob
	}
	if prob := s.openCandidateReadFS(ctx, guard); prob != nil {
		return CodingCandidateWebStream{}, false, prob
	}
	stream, found, prob := s.loadCandidateWebReceipt(guard, false)
	if prob != nil || !found {
		return CodingCandidateWebStream{}, false, prob
	}
	return stream, true, nil
}

// CandidateBindingHeader 返回用于受信源码/APK 下载响应的无路径绑定头。
func CandidateBindingHeader(binding CodingCandidateReadBinding) string {
	raw, _ := json.Marshal(binding)
	return base64.RawURLEncoding.EncodeToString(raw)
}
