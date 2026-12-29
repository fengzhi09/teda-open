package interaction

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// evidenceVault 按目标哈希隔离私有证据正文文件（0700 目录 / 0600 文件），
// 对外引用绝不暴露磁盘路径，读取时强制验证路径边界与 SHA-256 完整性。
type evidenceVault struct {
	baseDir string
}

func newEvidenceVault(rootDir string) (*evidenceVault, error) {
	baseDir := filepath.Join(rootDir, "evidence")
	if err := os.MkdirAll(baseDir, 0o700); err != nil {
		return nil, fmt.Errorf("创建私有证据目录失败: %w", err)
	}
	absBase, err := filepath.Abs(baseDir)
	if err != nil {
		return nil, err
	}
	return &evidenceVault{baseDir: absBase}, nil
}

func (v *evidenceVault) save(goalID, evidenceID string, data []byte) (relPath, digest string, size int64, err error) {
	if err := validateRequiredID(goalID, "goal_id"); err != nil {
		return "", "", 0, err
	}
	if err := validateRequiredID(evidenceID, "evidence_id"); err != nil {
		return "", "", 0, err
	}
	goalBucket := sha256Hex([]byte(goalID))[:24]
	goalDir := filepath.Join(v.baseDir, goalBucket)
	if err := os.MkdirAll(goalDir, 0o700); err != nil {
		return "", "", 0, fmt.Errorf("创建目标私有证据子目录失败: %w", err)
	}
	rel := filepath.Join(goalBucket, evidenceID+".bin")
	fullPath, err := v.resolveSafePath(rel)
	if err != nil {
		return "", "", 0, err
	}

	tmp, err := os.CreateTemp(goalDir, ".ev-*.tmp")
	if err != nil {
		return "", "", 0, fmt.Errorf("创建证据临时文件失败: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return "", "", 0, fmt.Errorf("设置证据文件权限失败: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return "", "", 0, fmt.Errorf("写入私有证据失败: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return "", "", 0, fmt.Errorf("同步私有证据失败: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return "", "", 0, fmt.Errorf("关闭私有证据临时文件失败: %w", err)
	}
	if err := os.Rename(tmpPath, fullPath); err != nil {
		return "", "", 0, fmt.Errorf("落盘私有证据失败: %w", err)
	}
	cleanup = false
	return rel, sha256Hex(data), int64(len(data)), nil
}

func (v *evidenceVault) read(relPath, expectedSHA string) ([]byte, error) {
	fullPath, err := v.resolveSafePath(relPath)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(fullPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("%w: 私有证据文件缺失", ErrNotFound)
		}
		return nil, fmt.Errorf("读取私有证据失败: %w", err)
	}
	if expectedSHA != "" && sha256Hex(data) != expectedSHA {
		return nil, fmt.Errorf("%w: 私有证据完整性校验失败", ErrForbidden)
	}
	return data, nil
}

func (v *evidenceVault) resolveSafePath(relPath string) (string, error) {
	if strings.TrimSpace(relPath) == "" || filepath.IsAbs(relPath) {
		return "", fmt.Errorf("%w: 非法证据相对路径", ErrForbidden)
	}
	cleaned := filepath.Clean(relPath)
	if strings.HasPrefix(cleaned, "..") {
		return "", fmt.Errorf("%w: 证据路径越界", ErrForbidden)
	}
	fullPath := filepath.Join(v.baseDir, cleaned)
	absPath, err := filepath.Abs(fullPath)
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(v.baseDir, absPath)
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
		return "", fmt.Errorf("%w: 证据路径逃逸目录边界", ErrForbidden)
	}
	return absPath, nil
}
