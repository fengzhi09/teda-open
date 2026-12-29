package verification

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// SourceClonePolicy 是受信调用方传入的源树复制过滤策略。零值保持现有克隆行为。
type SourceClonePolicy struct {
	// ExcludedFiles 是相对源树根、以 '/' 分隔的规范普通文件路径，精确匹配，不支持目录或前缀。
	ExcludedFiles []string
	// ExcludeGitMetadata 排除任意层级的 .git 目录与 worktree 的 .git 指针文件。
	ExcludeGitMetadata bool
}

type cloneFilter struct {
	excluded   map[string]struct{}
	excludeGit bool
}

func compileCloneFilter(p SourceClonePolicy) (cloneFilter, error) {
	f := cloneFilter{excludeGit: p.ExcludeGitMetadata}
	if len(p.ExcludedFiles) == 0 {
		return f, nil
	}
	f.excluded = make(map[string]struct{}, len(p.ExcludedFiles))
	for _, rel := range p.ExcludedFiles {
		if err := validateExcludedFileRel(rel); err != nil {
			return cloneFilter{}, err
		}
		if _, dup := f.excluded[rel]; dup {
			return cloneFilter{}, fmt.Errorf("%w: duplicate excluded path %q", ErrInvalid, rel)
		}
		f.excluded[rel] = struct{}{}
	}
	return f, nil
}

// ValidateSourceClonePolicy 校验受信调用方传入的源树过滤策略：路径必须为规范相对普通文件路径且不重复。
func ValidateSourceClonePolicy(p SourceClonePolicy) error {
	_, err := compileCloneFilter(p)
	return err
}

func (f cloneFilter) active() bool {
	return len(f.excluded) > 0 || f.excludeGit
}

func (f cloneFilter) isExcluded(rel string) bool {
	_, ok := f.excluded[rel]
	return ok
}

func validateExcludedFileRel(rel string) error {
	if rel == "" || path.IsAbs(rel) || strings.HasSuffix(rel, "/") ||
		strings.ContainsAny(rel, "\\\x00") || path.Clean(rel) != rel || rel == "." || rel == ".." ||
		strings.HasPrefix(rel, "../") {
		return fmt.Errorf("%w: excluded path %q is not a canonical relative path", ErrInvalid, rel)
	}
	return nil
}

// skip 在调用方已拒绝符号链接并校验路径逃逸后判断条目是否跳过；
// 活动策略下的普通文件同时拒绝硬链接，目录不可作为排除文件。
func (f cloneFilter) skip(p string, d fs.DirEntry, rel string) (bool, os.FileInfo, error) {
	if d.IsDir() {
		if f.isExcluded(rel) {
			return false, nil, fmt.Errorf("%w: excluded path %q must be a regular file", ErrInvalid, rel)
		}
		if f.excludeGit && d.Name() == ".git" {
			if err := validateGitMetadataDir(p); err != nil {
				return false, nil, err
			}
			return true, nil, nil
		}
		return false, nil, nil
	}
	if !d.Type().IsRegular() {
		return false, nil, fmt.Errorf("%w: non-regular file %s", ErrInvalid, p)
	}
	var info os.FileInfo
	if f.active() {
		var err error
		info, err = d.Info()
		if err != nil {
			return false, nil, err
		}
		if err := rejectHardlinkedFile(p, info); err != nil {
			return false, nil, err
		}
	}
	if f.excludeGit && d.Name() == ".git" {
		return true, info, nil
	}
	if f.isExcluded(rel) {
		return true, info, nil
	}
	return false, info, nil
}

// CloneSourceTree 用受信策略把 Store.Root 外的源树复制为私有副本。
// 空策略与现有 cloneTree 行为一致；活动策略拒绝目录别名、硬链接与 Git 元数据替代目录。
func (s *Store) CloneSourceTree(ctx context.Context, src, dst string, policy SourceClonePolicy) (Manifest, error) {
	return s.cloneTreeWithPolicy(ctx, src, dst, false, policy)
}

func validateProtectedSourceRoot(src string) (string, error) {
	abs, err := filepath.Abs(src)
	if err != nil {
		return "", err
	}
	clean := filepath.Clean(abs)
	fi, err := os.Lstat(clean)
	if err != nil {
		return "", err
	}
	if !fi.IsDir() || fi.Mode()&fs.ModeSymlink != 0 {
		return "", fmt.Errorf("%w: protected source root must be a real directory", ErrInvalid)
	}
	eval, err := filepath.EvalSymlinks(clean)
	if err != nil {
		return "", err
	}
	if eval != clean {
		return "", fmt.Errorf("%w: protected source root %s is reached through a symlink or directory alias", ErrInvalid, src)
	}
	for _, part := range strings.Split(filepath.ToSlash(clean), "/") {
		if part == ".git" {
			return "", fmt.Errorf("%w: protected source root is inside Git metadata", ErrInvalid)
		}
	}
	return clean, nil
}

func validateGitMetadataDir(gitDir string) error {
	for _, rel := range []string{"objects", "refs", "logs"} {
		p := filepath.Join(gitDir, filepath.FromSlash(rel))
		fi, err := os.Lstat(p)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if fi.Mode()&fs.ModeSymlink != 0 || !fi.IsDir() {
			return fmt.Errorf("%w: git metadata alias %s not allowed for protected copy", ErrInvalid, p)
		}
	}
	for _, rel := range []string{"objects/info/alternates", "objects/info/http-alternates", "commondir", "gitdir"} {
		p := filepath.Join(gitDir, filepath.FromSlash(rel))
		if _, err := os.Lstat(p); err == nil {
			return fmt.Errorf("%w: git object alternate directory %s not allowed for protected copy", ErrInvalid, p)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}
