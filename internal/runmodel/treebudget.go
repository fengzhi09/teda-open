package runmodel

import (
	"errors"
	"fmt"
)

// TreeBudget 是扫描、冻结、复制与独立复测共用的单棵树预算。
//
// 这些值是防失控的技术保护，不是产品配额：合法大工程通过配置 copy_max_* 提高预算，
// 小额配置同样生效并产生可定位的预算错误，绝不静默跳过超限文件。
// 零值字段在 WithDefaults 中取既有默认值，未配置的部署行为保持不变。
type TreeBudget struct {
	MaxFiles      int
	MaxFileBytes  int64
	MaxTotalBytes int64
}

// 单棵树预算默认值：与历史硬编码上限一致。
const (
	DefaultTreeMaxFiles      = 2000
	DefaultTreeMaxFileBytes  = 4 << 20
	DefaultTreeMaxTotalBytes = 64 << 20
)

// 配置键名集中声明，供预算错误给出可定位的配置出口。
const (
	CopyMaxFilesKey      = "copy_max_files"
	CopyMaxFileBytesKey  = "copy_max_file_bytes"
	CopyMaxTotalBytesKey = "copy_max_total_bytes"
)

// ErrTreeBudgetExceeded 表示树超出已配置的 copy_max_* 预算。
// 调用方必须把它与“源内容真实变化”严格区分，不得把预算不足报告成源被修改。
var ErrTreeBudgetExceeded = errors.New("runmodel: tree budget exceeded")

// WithDefaults 返回补齐零值字段后的有效预算。
func (b TreeBudget) WithDefaults() TreeBudget {
	if b.MaxFiles <= 0 {
		b.MaxFiles = DefaultTreeMaxFiles
	}
	if b.MaxFileBytes <= 0 {
		b.MaxFileBytes = DefaultTreeMaxFileBytes
	}
	if b.MaxTotalBytes <= 0 {
		b.MaxTotalBytes = DefaultTreeMaxTotalBytes
	}
	return b
}

// Validate 拒绝负预算，避免负值被当成“无限制”。
func (b TreeBudget) Validate() error {
	if b.MaxFiles < 0 || b.MaxFileBytes < 0 || b.MaxTotalBytes < 0 {
		return fmt.Errorf("%w: tree budget must not be negative (%s/%s/%s)",
			ErrInvalid, CopyMaxFilesKey, CopyMaxFileBytesKey, CopyMaxTotalBytesKey)
	}
	return nil
}

// Exceeded 返回带配置键的可定位预算错误，key 必须是 CopyMaxFilesKey 之一。
func (b TreeBudget) Exceeded(key, format string, args ...any) error {
	return fmt.Errorf("%w: %s (config key: %s)", ErrTreeBudgetExceeded, fmt.Sprintf(format, args...), key)
}
