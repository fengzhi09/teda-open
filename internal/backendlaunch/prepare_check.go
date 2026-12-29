package backendlaunch

// 固定声明式验收脚本的权威实现已移到 internal/goalcheck（避免依赖环）；这里只保留薄适配：
// 校验、规范化与脚本内容一律调用 goalcheck，不在本包复制实现。既有调用方与安全语义保持不变。

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"teda/internal/goalcheck"
)

const (
	prepareExportLoaderFile  = goalcheck.ExportLoaderFile
	prepareCheckScriptMarker = goalcheck.SpecMarker
)

var (
	prepareCheckScript = goalcheck.CheckScript
	exportLoaderScript = goalcheck.ExportLoaderScript
)

// writePrepareCheck 在私有测试树写入固定的 check.js 与 export-loader.cjs（含本次确认的断言数据），
// 不触碰用户工程。已存在的同名文件必须是本用户私有的普通文件；符号链接或其他类型一律拒绝。
func writePrepareCheck(dir string, assertions []AcceptanceAssertion) error {
	files, err := goalcheck.Files(assertions)
	if err != nil {
		return adaptAssertionError(err)
	}
	if err := prepareCheckDir(dir); err != nil {
		return err
	}
	targets := make(map[string][]byte, len(files))
	for name, data := range files {
		target := filepath.Join(dir, name)
		if err := checkManagedScriptTarget(target); err != nil {
			return err
		}
		targets[target] = data
	}
	for target, data := range targets {
		if err := writeManagedScript(target, data); err != nil {
			return err
		}
	}
	return nil
}

func prepareCheckDir(dir string) error {
	if info, err := os.Lstat(dir); err == nil {
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm()&0o077 != 0 {
			return errors.New("受管验收测试树必须是当前用户私有的真实目录")
		}
		return nil
	} else if errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return errors.New("无法创建受管验收测试树")
		}
		return nil
	}
	return errors.New("无法检查受管验收测试树")
}

func checkManagedScriptTarget(target string) error {
	info, err := os.Lstat(target)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return errors.New("无法检查受管验收脚本")
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("受管验收脚本必须是普通文件，不能是符号链接")
	}
	if !ownedByCurrentUser(target) {
		return errors.New("受管验收脚本不属于当前用户")
	}
	return nil
}

func writeManagedScript(target string, data []byte) error {
	if err := os.WriteFile(target, data, 0o600); err != nil {
		return errors.New("无法写入受管验收脚本")
	}
	return os.Chmod(target, 0o600)
}

// prepareCheckSpecLiteral 把断言序列化为脚本内的 JSON.parse 字符串字面量；数据只作为字符串解析，
// 不作为 JS 对象字面量，也不参与表达式求值。
func prepareCheckSpecLiteral(assertions []AcceptanceAssertion) (string, error) {
	spec, err := goalcheck.SpecLiteral(assertions)
	if err != nil {
		return "", adaptAssertionError(err)
	}
	return spec, nil
}

// prepareCheckSpec 把断言序列化为脚本内的 JSON 数据；摘要与脚本共用 goalcheck 的同一规范串。
func prepareCheckSpec(assertions []AcceptanceAssertion) (string, error) {
	spec, err := goalcheck.Spec(assertions)
	if err != nil {
		return "", adaptAssertionError(err)
	}
	return spec, nil
}

// adaptAssertionError 把 goalcheck 的断言错误换成本包既有哨兵，保持原有中文文案与 errors.Is 语义。
func adaptAssertionError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, goalcheck.ErrAssertion) {
		return fmt.Errorf("%w%s", ErrPrepareAssertion, strings.TrimPrefix(err.Error(), goalcheck.ErrAssertion.Error()))
	}
	return err
}

// verifyConcurrentManagedChecks 核对并发首次登记已写入的固定验收资料：允许路径与完整固定脚本内容
// 都必须与本次确认断言生成的资料逐字节一致。路径相同但文本或 js_export_equals 期望值不同，
// 都要求用户重新预览确认，绝不沿用另一位调用者的断言，也绝不覆盖已登记文件。
func verifyConcurrentManagedChecks(readRoot string, assertions []AcceptanceAssertion) error {
	want, err := goalcheck.Files(assertions)
	if err != nil {
		return adaptAssertionError(err)
	}
	entries, err := os.ReadDir(readRoot)
	if err != nil {
		return fmt.Errorf("%w：并发登记的受管验收资料不可读，请重新预览并确认", ErrPrepareNotConfirmed)
	}
	if len(entries) != len(want) {
		return fmt.Errorf("%w：并发登记的受管验收文件集合与本次确认断言不一致，请重新预览并确认", ErrPrepareNotConfirmed)
	}
	for _, entry := range entries {
		data, ok := want[entry.Name()]
		if !ok || !entry.Type().IsRegular() {
			return fmt.Errorf("%w：并发登记的受管验收文件与本次确认断言不一致，请重新预览并确认", ErrPrepareNotConfirmed)
		}
		target := filepath.Join(readRoot, entry.Name())
		info, err := os.Lstat(target)
		if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w：并发登记的受管验收文件不是普通文件，请重新预览并确认", ErrPrepareNotConfirmed)
		}
		got, err := os.ReadFile(target)
		if err != nil {
			return fmt.Errorf("%w：并发登记的受管验收文件不可读，请重新预览并确认", ErrPrepareNotConfirmed)
		}
		if !bytes.Equal(got, data) {
			return fmt.Errorf("%w：并发登记的固定验收内容与本次确认断言不一致，请重新预览并确认", ErrPrepareNotConfirmed)
		}
	}
	return nil
}
