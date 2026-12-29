package verification

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"teda/internal/patchtext"
)

// CandidateArchiveBinding 是完整冻结候选源码取件的受信绑定，不含任何宿主路径。
type CandidateArchiveBinding struct {
	TaskID         string `json:"task_id"`
	Run            string `json:"run"`
	CandidateID    string `json:"candidate_id"`
	Baseline       string `json:"baseline"`
	BaselineDigest string `json:"baseline_digest"`
	TreeDigest     string `json:"tree_digest"`
	PatchDigest    string `json:"patch_digest"`
	VerifierDigest string `json:"verifier_digest,omitempty"`
	FileCount      int    `json:"file_count"`
	TotalBytes     int64  `json:"total_bytes"`
}

// CandidateArchiveWriter 是冻结候选完整源码 ZIP 流式取件端口。
type CandidateArchiveWriter interface {
	WriteCandidateArchive(ctx context.Context, req PreviewRequest, onBinding func(CandidateArchiveBinding) error, w io.Writer) error
}

var _ CandidateArchiveWriter = (*Store)(nil)

// WriteCandidateArchive 在重算候选树、补丁与基线摘要后，按已核验清单逐文件校验并流式写出完整源码 ZIP。
// 保留二进制素材与文件权限位；不整包读入内存，不写回冻结树，不接受任何路径参数。
func (s *Store) WriteCandidateArchive(ctx context.Context, req PreviewRequest, onBinding func(CandidateArchiveBinding) error, w io.Writer) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if strings.TrimSpace(req.ApplyID) != "" {
		return fmt.Errorf("%w: source archive only serves frozen candidate", ErrInvalid)
	}
	if !req.Candidate.BelongsTo(req.Spec) || !candPattern.MatchString(string(req.Candidate.ID)) {
		return fmt.Errorf("%w: candidate %s does not belong to run %s", ErrTampered, req.Candidate.ID, req.Spec.Run)
	}
	if !IsSHA256Hex(req.Candidate.PatchDigest) {
		return fmt.Errorf("%w: invalid candidate patch digest", ErrTampered)
	}
	if req.ExpectedPatchDigest != "" && req.ExpectedPatchDigest != req.Candidate.PatchDigest {
		return fmt.Errorf("%w: expected patch digest mismatch", ErrTampered)
	}
	verDigest := strings.TrimSpace(req.Spec.Spec.Verification.Digest)
	if req.ExpectedVerifierDigest != "" && verDigest != "" && req.ExpectedVerifierDigest != verDigest {
		return fmt.Errorf("%w: expected verifier digest mismatch", ErrTampered)
	}
	runDir, err := s.runDir(req.Spec.Task, req.Spec.Run)
	if err != nil {
		return err
	}
	candDir := filepath.Join(runDir, "candidate")
	base, tree, patchDigest, err := s.verifyCandidate(req.Spec, req.Candidate, runDir, candDir)
	if err != nil {
		return err
	}
	_ = base
	allowedPaths := req.Spec.Spec.Verification.AllowedPaths
	for _, p := range changedPaths(base, tree) {
		if !allowed(p, allowedPaths) {
			return fmt.Errorf("%w: source candidate path %q outside AllowedPaths", ErrScopeExceeded, p)
		}
	}
	var total int64
	for _, f := range tree.Files {
		total += f.Size
		if total > s.cfg.MaxTotalBytes {
			return fmt.Errorf("%w: candidate archive exceeds tree budget", ErrUnsupported)
		}
	}
	binding := CandidateArchiveBinding{
		TaskID:         string(req.Spec.Task),
		Run:            string(req.Spec.Run),
		CandidateID:    string(req.Candidate.ID),
		Baseline:       string(req.Candidate.Baseline),
		BaselineDigest: req.Candidate.BaselineDigest,
		TreeDigest:     tree.Digest(),
		PatchDigest:    patchDigest,
		VerifierDigest: verDigest,
		FileCount:      len(tree.Files),
		TotalBytes:     total,
	}
	if onBinding != nil {
		if err := onBinding(binding); err != nil {
			return err
		}
	}
	files := append([]FileEntry(nil), tree.Files...)
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	zw := zip.NewWriter(w)
	for _, f := range files {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := patchtext.ValidateRelPath(f.Path); err != nil {
			return fmt.Errorf("%w: source entry %q invalid: %v", ErrScopeExceeded, f.Path, err)
		}
		full := filepath.Join(candDir, filepath.FromSlash(f.Path))
		if !within(candDir, full) {
			return fmt.Errorf("%w: source entry %q escapes candidate root", ErrScopeExceeded, f.Path)
		}
		parentRel := filepath.Dir(filepath.FromSlash(f.Path))
		parentDir := candDir
		if parentRel != "." {
			if err := ensureRealDirPathNoSymlink(candDir, filepath.Join(candDir, parentRel)); err != nil {
				return err
			}
			parentDir = filepath.Join(candDir, parentRel)
		}
		src, fi, err := openVerifiedRegularFile(parentDir, filepath.Base(filepath.FromSlash(f.Path)))
		if err != nil {
			return err
		}
		if fi.Size() != f.Size {
			_ = src.Close()
			return fmt.Errorf("%w: source file %q size changed", ErrTampered, f.Path)
		}
		hdr := &zip.FileHeader{Name: f.Path, Method: zip.Deflate}
		hdr.SetMode(os.FileMode(f.Mode))
		dst, err := zw.CreateHeader(hdr)
		if err != nil {
			_ = src.Close()
			return err
		}
		h := sha256.New()
		n, copyErr := io.Copy(io.MultiWriter(dst, h), io.LimitReader(src, f.Size+1))
		closeErr := src.Close()
		if copyErr != nil {
			return copyErr
		}
		if closeErr != nil {
			return closeErr
		}
		if n != f.Size || hex.EncodeToString(h.Sum(nil)) != f.SHA256 {
			return fmt.Errorf("%w: source file %q changed while archiving", ErrTampered, f.Path)
		}
	}
	if err := zw.Close(); err != nil {
		return err
	}
	_, after, afterPatch, err := s.verifyCandidate(req.Spec, req.Candidate, runDir, candDir)
	if err != nil {
		return err
	}
	if after.Digest() != tree.Digest() || afterPatch != patchDigest {
		return fmt.Errorf("%w: candidate tree changed while archiving", ErrTampered)
	}
	return nil
}
