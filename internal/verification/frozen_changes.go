package verification

import (
	"context"
	"path/filepath"
	"unicode/utf8"

	"teda/internal/patchtext"
	"teda/internal/runmodel"
)

// FrozenChanges 仅含同一冻结补丁内、授权写集中的文本文件。新增或删除时对应一侧不存在。
type FrozenChanges struct {
	Baseline      Manifest
	Patch         []byte
	Paths         []string
	Before, After map[string]patchtext.File
}

// ReadFrozenChanges 核对冻结候选、基线及补丁，不以现有工程或可编辑工作副本代替原件。
// 每份工件整体返回，超过界限就拒绝，不允许只提交部分文件。
func (s *Store) ReadFrozenChanges(ctx context.Context, spec runmodel.RunSpec, cand runmodel.Candidate) (FrozenChanges, error) {
	var empty FrozenChanges
	if !cand.BelongsTo(spec) || !candPattern.MatchString(string(cand.ID)) || !IsSHA256Hex(cand.BaselineDigest) ||
		string(spec.Baseline) != "base-"+cand.BaselineDigest[:32] {
		return empty, ErrTampered
	}
	dir, err := s.runDir(spec.Task, spec.Run)
	if err != nil {
		return empty, err
	}
	source, candidate := filepath.Join(dir, "source"), filepath.Join(dir, "candidate")
	before, err := s.buildManifest(source)
	if err != nil || before.Digest() != cand.BaselineDigest {
		return empty, ErrTampered
	}
	base, after, _, err := s.verifyCandidate(spec, cand, dir, candidate)
	if err != nil {
		return empty, err
	}
	raw, err := s.readFullVerifiedPatch(ctx, spec, cand)
	if err != nil {
		return empty, err
	}
	paths := changedPaths(base, after)
	if len(paths) == 0 || len(paths) > 100 || len(raw) > 1<<20 || !utf8.Valid(raw) {
		return empty, ErrUnsupported
	}
	selected := make(map[string]bool, len(paths))
	for _, path := range paths {
		if !allowed(path, spec.Spec.Verification.AllowedPaths) || !utf8.ValidString(path) || patchtext.ValidateRelPath(path) != nil {
			return empty, ErrScopeExceeded
		}
		selected[path] = true
	}
	read := func(root string, manifest Manifest) (map[string]patchtext.File, error) {
		var subset Manifest
		var size int64
		for _, entry := range manifest.Files {
			if selected[entry.Path] {
				subset.Files = append(subset.Files, entry)
				size += entry.Size
			}
		}
		if size > 1<<20 {
			return nil, ErrUnsupported
		}
		files, err := s.loadTreeFiles(ctx, root, subset)
		if err != nil {
			return nil, err
		}
		for _, file := range files {
			if file.Binary || !utf8.Valid(file.Data) {
				return nil, ErrUnsupported
			}
		}
		return files, nil
	}
	oldFiles, err := read(source, base)
	if err != nil {
		return empty, err
	}
	newFiles, err := read(candidate, after)
	if err != nil {
		return empty, err
	}
	return FrozenChanges{Baseline: base, Patch: raw, Paths: paths, Before: oldFiles, After: newFiles}, nil
}
