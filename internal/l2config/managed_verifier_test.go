package l2config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"teda/internal/goalcheck"
)

// writeLegacyManagedCheck 写入 dev.5 旧版自动登记资料：目录内恰好一个 check.js，使用历史固定模板。
func writeLegacyManagedCheck(t *testing.T, dir string, assertions []goalcheck.Assertion) {
	t.Helper()
	tpl, err := os.ReadFile(filepath.Join("..", "goalcheck", "testdata", "legacy_dev5_check.js"))
	if err != nil {
		t.Fatalf("读取 dev.5 测试夹具失败: %v", err)
	}
	spec, err := goalcheck.Spec(assertions)
	if err != nil {
		t.Fatalf("生成旧版 SPEC 失败: %v", err)
	}
	script := strings.Replace(string(tpl), "/*SPEC*/ null", spec, 1)
	if strings.Contains(script, "/*SPEC*/") {
		t.Fatal("旧版 check.js 仍含 SPEC 占位符")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, goalcheck.CheckFile), []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
}
