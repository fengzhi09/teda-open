package verification

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"

	"teda/internal/runmodel"
)

// SourceRootIdentity 是 SourceManifest 实际打开并核对过的源根身份。
// Path 是校验后不含符号链接的规范绝对路径；Info 来自打开后的根目录描述符。
type SourceRootIdentity struct {
	Path string      `json:"path"`
	Info os.FileInfo `json:"-"`
}

// Same 报告两个源根身份是否指向同一真实目录。
func (id SourceRootIdentity) Same(other SourceRootIdentity) bool {
	return id.Path == other.Path && id.Info != nil && other.Info != nil && os.SameFile(id.Info, other.Info)
}

// SourceManifest 只读生成源树清单：先复用克隆策略的精确路径过滤，再打开普通文件并做身份检查与有界读取，
// 不复制、不创建目标目录。根目录使用受信描述符打开，拒绝符号链接、硬链接、非普通节点与身份变化。
func SourceManifest(ctx context.Context, sourceRoot string, policy SourceClonePolicy, budget runmodel.TreeBudget) (Manifest, SourceRootIdentity, error) {
	if err := ctx.Err(); err != nil {
		return Manifest{}, SourceRootIdentity{}, err
	}
	filter, err := compileCloneFilter(policy)
	if err != nil {
		return Manifest{}, SourceRootIdentity{}, err
	}
	if err := budget.Validate(); err != nil {
		return Manifest{}, SourceRootIdentity{}, err
	}
	limits := budget.WithDefaults()
	canonical, err := validateProtectedSourceRoot(sourceRoot)
	if err != nil {
		return Manifest{}, SourceRootIdentity{}, err
	}
	lstat, err := os.Lstat(canonical)
	if err != nil {
		return Manifest{}, SourceRootIdentity{}, err
	}
	if !lstat.IsDir() || lstat.Mode()&fs.ModeSymlink != 0 {
		return Manifest{}, SourceRootIdentity{}, fmt.Errorf("%w: source root must be a real directory", ErrInvalid)
	}
	root, err := os.OpenRoot(canonical)
	if err != nil {
		return Manifest{}, SourceRootIdentity{}, err
	}
	defer root.Close()
	openedRoot, err := root.Stat(".")
	if err != nil {
		return Manifest{}, SourceRootIdentity{}, err
	}
	if !openedRoot.IsDir() || !os.SameFile(lstat, openedRoot) {
		return Manifest{}, SourceRootIdentity{}, fmt.Errorf("%w: source root identity changed while opening %s", ErrInvalid, canonical)
	}
	identity := SourceRootIdentity{Path: canonical, Info: openedRoot}

	var manifest Manifest
	var total int64
	var walk func(dirRel string) error
	walk = func(dirRel string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		lookup := "."
		if dirRel != "" {
			lookup = dirRel
		}
		expectedDir, err := root.Lstat(lookup)
		if err != nil {
			return err
		}
		if !expectedDir.IsDir() || expectedDir.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("%w: source directory %s is not a real directory", ErrInvalid, dirRel)
		}
		dirFile, err := openReadOnlyRegular(root, lookup)
		if err != nil {
			return err
		}
		openedDir, statErr := dirFile.Stat()
		if statErr != nil {
			_ = dirFile.Close()
			return statErr
		}
		if !openedDir.IsDir() || !os.SameFile(expectedDir, openedDir) {
			_ = dirFile.Close()
			return fmt.Errorf("%w: source directory identity changed for %s", ErrInvalid, dirRel)
		}
		entries, readErr := dirFile.ReadDir(-1)
		closeErr := dirFile.Close()
		if readErr != nil {
			return readErr
		}
		if closeErr != nil {
			return closeErr
		}
		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return err
			}
			name := entry.Name()
			if name == "" || name == "." || name == ".." || stringsContainsPathSeparator(name) {
				return fmt.Errorf("%w: invalid source entry name %q", ErrInvalid, name)
			}
			rel := name
			if dirRel != "" {
				rel = dirRel + "/" + name
			}
			if rel == "." || rel == ".." || path.Clean(rel) != rel || len(rel) >= 2 && rel[:2] == "../" {
				return fmt.Errorf("%w: source path escape %q", ErrInvalid, rel)
			}
			full := filepath.Join(canonical, filepath.FromSlash(rel))
			if entry.Type()&fs.ModeSymlink != 0 {
				return fmt.Errorf("%w: symlink %s not allowed", ErrInvalid, full)
			}
			skip, info, err := filter.skip(full, entry, rel)
			if err != nil {
				return err
			}
			if skip {
				continue
			}
			if entry.IsDir() {
				if err := walk(rel); err != nil {
					return err
				}
				continue
			}
			if !entry.Type().IsRegular() {
				return fmt.Errorf("%w: non-regular file %s", ErrInvalid, full)
			}
			if len(manifest.Files) >= limits.MaxFiles {
				return fmt.Errorf("%w: %w", ErrUnsupported,
					limits.Exceeded(runmodel.CopyMaxFilesKey, "more than %d files", limits.MaxFiles))
			}
			before := info
			if before == nil {
				before, err = root.Lstat(rel)
				if err != nil {
					return err
				}
			}
			if !before.Mode().IsRegular() || before.Mode()&fs.ModeSymlink != 0 {
				return fmt.Errorf("%w: source entry %s is not a regular file", ErrInvalid, full)
			}
			file, err := openReadOnlyRegular(root, rel)
			if err != nil {
				return err
			}
			opened, statErr := file.Stat()
			if statErr != nil {
				_ = file.Close()
				return statErr
			}
			if !opened.Mode().IsRegular() || !os.SameFile(before, opened) {
				_ = file.Close()
				return fmt.Errorf("%w: source file identity changed for %s", ErrInvalid, full)
			}
			if err := rejectHardlinkedFile(full, opened); err != nil {
				_ = file.Close()
				return err
			}
			if opened.Size() > limits.MaxFileBytes {
				_ = file.Close()
				return fmt.Errorf("%w: %w", ErrUnsupported,
					limits.Exceeded(runmodel.CopyMaxFileBytesKey, "file %s exceeds %d bytes", rel, limits.MaxFileBytes))
			}
			h := sha256.New()
			n, readErr := io.Copy(h, io.LimitReader(file, limits.MaxFileBytes+1))
			closeErr := file.Close()
			if readErr != nil {
				return readErr
			}
			if closeErr != nil {
				return closeErr
			}
			if n > limits.MaxFileBytes {
				return fmt.Errorf("%w: %w", ErrUnsupported,
					limits.Exceeded(runmodel.CopyMaxFileBytesKey, "file %s grew past %d bytes", rel, limits.MaxFileBytes))
			}
			after, err := root.Lstat(rel)
			if err != nil {
				return err
			}
			if !after.Mode().IsRegular() || !os.SameFile(opened, after) {
				return fmt.Errorf("%w: source file changed while reading %s", ErrInvalid, full)
			}
			total += n
			if total > limits.MaxTotalBytes {
				return fmt.Errorf("%w: %w", ErrUnsupported,
					limits.Exceeded(runmodel.CopyMaxTotalBytesKey, "tree exceeds %d bytes", limits.MaxTotalBytes))
			}
			manifest.Files = append(manifest.Files, FileEntry{
				Path: rel, Mode: uint32(opened.Mode().Perm()), Size: n, SHA256: hex.EncodeToString(h.Sum(nil)),
			})
		}
		return nil
	}
	if err := walk(""); err != nil {
		return Manifest{}, SourceRootIdentity{}, err
	}
	sort.Slice(manifest.Files, func(i, j int) bool { return manifest.Files[i].Path < manifest.Files[j].Path })
	return manifest, identity, nil
}

func stringsContainsPathSeparator(name string) bool {
	for i := 0; i < len(name); i++ {
		if name[i] == '/' || name[i] == '\\' {
			return true
		}
	}
	return false
}
