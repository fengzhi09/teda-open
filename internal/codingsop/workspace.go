package codingsop

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"teda/internal/patchtext"
)

var (
	ErrInvalidPath      = errors.New("codingsop: invalid relative path")
	ErrUnauthorizedPath = errors.New("codingsop: path outside allowed scope")
)

// NormalizeRelPath 严格校验规范化相对路径，拒绝控制字符、首尾空白、反斜杠、绝对路径、路径逃逸及非规范形式。
func NormalizeRelPath(p string) (string, error) {
	if p == "" || strings.TrimSpace(p) != p {
		return "", fmt.Errorf("%w: empty or padded path %q", ErrInvalidPath, p)
	}
	if strings.ContainsFunc(p, unicode.IsControl) {
		return "", fmt.Errorf("%w: control character in %q", ErrInvalidPath, p)
	}
	if strings.ContainsRune(p, '\\') || strings.HasPrefix(p, "/") {
		return "", fmt.Errorf("%w: %q", ErrInvalidPath, p)
	}
	cleaned := path.Clean(p)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", fmt.Errorf("%w: escaping path %q", ErrInvalidPath, p)
	}
	if cleaned != p {
		return "", fmt.Errorf("%w: non-canonical path %q", ErrInvalidPath, p)
	}
	return cleaned, nil
}

func normalizePathSet(paths []string, requireNonEmpty bool) ([]string, error) {
	if requireNonEmpty && len(paths) == 0 {
		return nil, fmt.Errorf("%w: paths must not be empty", ErrInvalidPath)
	}
	seen := make(map[string]struct{}, len(paths))
	out := make([]string, 0, len(paths))
	for _, raw := range paths {
		norm, err := NormalizeRelPath(raw)
		if err != nil {
			return nil, err
		}
		if _, dup := seen[norm]; dup {
			return nil, fmt.Errorf("%w: duplicate path %q", ErrInvalidPath, norm)
		}
		seen[norm] = struct{}{}
		out = append(out, norm)
	}
	slices.Sort(out)
	return out, nil
}

// ValidateAllowedPaths 校验 paths 均为无重名的规范相对路径，且全部落入 allowed 集合内。
func ValidateAllowedPaths(paths, allowed []string) error {
	allowedNorm, err := normalizePathSet(allowed, true)
	if err != nil {
		return err
	}
	pathsNorm, err := normalizePathSet(paths, false)
	if err != nil {
		return err
	}
	var unauthorized []string
	for _, norm := range pathsNorm {
		if _, ok := slices.BinarySearch(allowedNorm, norm); !ok {
			unauthorized = append(unauthorized, norm)
		}
	}
	if len(unauthorized) > 0 {
		return fmt.Errorf("%w: %s", ErrUnauthorizedPath, strings.Join(unauthorized, ", "))
	}
	return nil
}

// CloneFiles 校验所有路径键并返回文件映射的独立拷贝，防止跨回调篡改与重名覆盖。
func CloneFiles(files map[string]string) (map[string]string, error) {
	out := make(map[string]string, len(files))
	for k, v := range files {
		norm, err := NormalizeRelPath(k)
		if err != nil {
			return nil, err
		}
		if _, dup := out[norm]; dup {
			return nil, fmt.Errorf("%w: duplicate normalized path %q", ErrInvalidPath, norm)
		}
		out[norm] = v
	}
	return out, nil
}

func snapshotDigest(files map[string]string) (string, error) {
	normFiles, err := CloneFiles(files)
	if err != nil {
		return "", err
	}
	return snapshotDigestNorm(normFiles), nil
}

func snapshotDigestNorm(normFiles map[string]string) string {
	h := sha256.New()
	for _, k := range sortedKeys(normFiles) {
		content := normFiles[k]
		fmt.Fprintf(h, "%s|%d|%s\n", k, len(content), sha256Hex(content))
	}
	return hex.EncodeToString(h.Sum(nil))
}

func sortedKeys(m map[string]string) []string {
	return slices.Sorted(maps.Keys(m))
}

// BuildBaselineSnapshot 基于输入文件构造带摘要与文件概览的只读基线快照。
func BuildBaselineSnapshot(workspaceRef string, files map[string]string) (BaselineSnapshot, error) {
	if strings.TrimSpace(workspaceRef) == "" {
		return BaselineSnapshot{}, fmt.Errorf("%w: workspace_ref is required", ErrInvalidPath)
	}
	normFiles, err := CloneFiles(files)
	if err != nil {
		return BaselineSnapshot{}, err
	}
	keys := sortedKeys(normFiles)
	summaries := make([]FileSummary, 0, len(keys))
	for _, k := range keys {
		content := normFiles[k]
		summaries = append(summaries, FileSummary{
			Path:    k,
			SHA256:  sha256Hex(content),
			Bytes:   len(content),
			Excerpt: truncateExcerpt(content, 400),
		})
	}
	return BaselineSnapshot{
		WorkspaceRef: workspaceRef,
		Digest:       snapshotDigestNorm(normFiles),
		Files:        normFiles,
		Summaries:    summaries,
	}, nil
}

// MaterializeIsolatedTemp 将校验后的文件写入独立临时目录（0700/0600），返回目录路径与清理函数。
func MaterializeIsolatedTemp(prefix string, files map[string]string) (dir string, cleanup func(), retErr error) {
	normFiles, err := CloneFiles(files)
	if err != nil {
		return "", nil, err
	}
	dir, err = os.MkdirTemp("", fallbackStr(prefix, "teda-coding-iso-*"))
	if err != nil {
		return "", nil, fmt.Errorf("create isolated temp dir: %w", err)
	}
	cleanup = func() { _ = os.RemoveAll(dir) }
	defer func() {
		if retErr != nil {
			cleanup()
			dir, cleanup = "", nil
		}
	}()
	if err := os.Chmod(dir, 0o700); err != nil {
		return "", nil, fmt.Errorf("chmod isolated temp dir: %w", err)
	}
	for rel, content := range normFiles {
		target := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			return "", nil, fmt.Errorf("mkdir %s: %w", rel, err)
		}
		if err := os.WriteFile(target, []byte(content), 0o600); err != nil {
			return "", nil, fmt.Errorf("write %s: %w", rel, err)
		}
	}
	return dir, cleanup, nil
}

func cloneFilePair(base, cand map[string]string) (map[string]string, map[string]string, error) {
	bNorm, err := CloneFiles(base)
	if err != nil {
		return nil, nil, err
	}
	cNorm, err := CloneFiles(cand)
	if err != nil {
		return nil, nil, err
	}
	return bNorm, cNorm, nil
}

func changedPaths(base, cand map[string]string) ([]string, error) {
	bNorm, cNorm, err := cloneFilePair(base, cand)
	if err != nil {
		return nil, err
	}
	return patchtext.ChangedPaths(bNorm, cNorm), nil
}

func buildUnifiedPatch(base, cand map[string]string) (string, []string, error) {
	bNorm, cNorm, err := cloneFilePair(base, cand)
	if err != nil {
		return "", nil, err
	}
	patch, changed := patchtext.DiffFiles(bNorm, cNorm)
	return patch, changed, nil
}

func truncateExcerpt(s string, maxRunes int) string {
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes]) + "..."
}
