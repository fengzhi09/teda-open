package l2config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"teda/internal/goalcheck"
)

// ManagedChecksDirName 是系统自动验收资料在应用私有目录下的固定子目录名。
const ManagedChecksDirName = "project"

// managedVerifierLabelPrefix 是系统自动登记固定验收器时写入的标签前缀。
const managedVerifierLabelPrefix = "工程固定验收："

// ManagedChecksDir 返回应用私有目录下系统自动验收资料的固定位置：base/checks/project。
func ManagedChecksDir(base string) string {
	return filepath.Join(base, "checks", ManagedChecksDirName)
}

// IsManagedAssertionVerifier 严格辨认一条已登记验收器是否为系统自动生成的固定断言验收器。
// 证据缺一不可：
//  1. ReadRoot 必须恰好是应用私有目录下的 checks/project（受管路径），argv 必须是固定 node /checks/check.js，
//     且没有附加 Checks、不是 exit-only；
//  2. 目录必须恰好是 check.js 一个普通文件（dev.5 旧版自动登记），或 check.js 与 export-loader.cjs
//     两个普通文件（当前版本自动登记）；目录本身不能是符号链接，文件也不能是符号链接；
//  3. 固定资料必须通过 goalcheck 的严格身份辨认：旧版单文件按历史模板 SHA-256 与规范化 SPEC 还原辨认，
//     新版双文件按固定模板与固定加载器逐字节辨认；
//  4. 登记特征必须与自动登记完全一致：ref、标签、工作空间绑定与 AllowedPaths 都不得被手工改动；
//     AllowedPaths 必须恰好等于固定资料中的断言路径，手工缩小或扩大都按自定义检查处理。
//
// 任一证据缺失都返回 false：绝不把自定义检查猜测为自动资料，也不因配置里写了 managed_assertions
// 就扩大授权。旧版私有自动登记没有标记字段，只能凭上述证据辨认。
func (c *Config) IsManagedAssertionVerifier(v VerifierConfig) bool {
	if c == nil || strings.TrimSpace(c.base) == "" {
		return false
	}
	root := filepath.Clean(v.ReadRoot)
	if root != filepath.Clean(ManagedChecksDir(c.base)) {
		return false
	}
	if v.Ref != ProjectVerifierRef || v.Label != managedVerifierLabelPrefix+filepath.Base(root) {
		return false
	}
	if strings.TrimSpace(v.WorkspaceRef) == "" || len(v.WorkspaceRefs) != 0 {
		return false
	}
	// 系统自动登记只使用固定 argv，且不附加 Checks、不以 exit-only 判定；任何偏离都按自定义检查处理。
	if !slices.Equal(v.Argv, fixedCheckArgv()) || v.ExitOnly || len(v.Checks) != 0 {
		return false
	}
	files, err := readManagedCheckFiles(root)
	if err != nil {
		return false
	}
	spec, ok := goalcheck.IdentifyManagedFiles(files)
	if !ok {
		return false
	}
	assertions, err := goalcheck.ParseManagedSpec(spec)
	if err != nil || len(assertions) == 0 {
		return false
	}
	// 原允许路径必须与固定资料中的断言路径完全一致：手工缩小会被忽略、手工扩大都会把该验收器
	// 降级为自定义约束，绝不替换或放大授权范围。
	return samePathSet(v.AllowedPaths, goalcheck.AssertionPaths(assertions))
}

// ManagedAssertionVerifier 返回本次登记中唯一绑定到工程且身份核验通过的系统自动验收器引用。
// 没有或存在多个时返回空字符串，调用方必须按缺项或歧义处理，不得自动选用第一个。
func (c *Config) ManagedAssertionVerifier(refs []string) string {
	if c == nil {
		return ""
	}
	found := ""
	for _, v := range c.Verifiers {
		if !slices.Contains(refs, v.Ref) || !c.IsManagedAssertionVerifier(v) {
			continue
		}
		if found != "" && found != v.Ref {
			return ""
		}
		found = v.Ref
	}
	return found
}

// samePathSet 比较两组允许路径是否为同一集合（顺序无关，重复视为不相等）。
func samePathSet(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	a := append([]string(nil), got...)
	b := append([]string(nil), want...)
	sort.Strings(a)
	sort.Strings(b)
	return slices.Equal(a, b)
}

// readManagedCheckFiles 读取受管验收目录中的固定文件。目录必须恰好包含 check.js（dev.5 旧版）
// 或 check.js 与 export-loader.cjs（当前版本），且全部是本用户可读的普通文件、不是符号链接。
func readManagedCheckFiles(dir string) (map[string][]byte, error) {
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, errors.New("受管验收目录必须是真实目录，不能是符号链接")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	if len(entries) != 1 && len(entries) != 2 {
		return nil, fmt.Errorf("受管验收目录必须恰好包含 %s（可另含 %s）", goalcheck.CheckFile, goalcheck.ExportLoaderFile)
	}
	files := make(map[string][]byte, len(entries))
	for _, entry := range entries {
		if entry.Name() != goalcheck.CheckFile && entry.Name() != goalcheck.ExportLoaderFile {
			return nil, fmt.Errorf("受管验收目录含未知文件 %q", entry.Name())
		}
		if !entry.Type().IsRegular() {
			return nil, errors.New("受管验收目录含非普通文件")
		}
		target := filepath.Join(dir, entry.Name())
		fi, err := os.Lstat(target)
		if err != nil {
			return nil, err
		}
		if !fi.Mode().IsRegular() || fi.Mode()&os.ModeSymlink != 0 {
			return nil, errors.New("受管验收文件必须是普通文件，不能是符号链接")
		}
		if fi.Size() > goalcheck.MaxManagedCheckBytes {
			return nil, errors.New("受管验收文件过大")
		}
		data, err := os.ReadFile(target)
		if err != nil {
			return nil, err
		}
		if len(data) > goalcheck.MaxManagedCheckBytes {
			return nil, errors.New("受管验收文件过大")
		}
		files[entry.Name()] = data
	}
	if _, ok := files[goalcheck.CheckFile]; !ok {
		return nil, errors.New("受管验收目录缺少固定脚本")
	}
	return files, nil
}
