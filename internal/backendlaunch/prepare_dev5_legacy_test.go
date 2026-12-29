package backendlaunch

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"teda/internal/goalcheck"
	"teda/internal/l2config"
)

// registerDev5ManagedFixture 模拟 dev.5（8075579）首次开工留下的自动登记：受管检查目录内恰好一个
// 历史 check.js，配置里没有 managed_assertions 标记。它只用于验证升级后的首次开工能辨认旧资料，
// 不执行旧脚本，也不改写用户工程。
func registerDev5ManagedFixture(t *testing.T, f *managedFixture, assertions []AcceptanceAssertion) string {
	t.Helper()
	tpl, err := os.ReadFile(filepath.Join("..", "goalcheck", "testdata", "legacy_dev5_check.js"))
	if err != nil {
		t.Fatalf("读取 dev.5 测试夹具失败: %v", err)
	}
	spec, err := goalcheck.Spec(assertions)
	if err != nil {
		t.Fatalf("生成 dev.5 SPEC 失败: %v", err)
	}
	script := strings.Replace(string(tpl), "/*SPEC*/ null", spec, 1)
	if strings.Contains(script, "/*SPEC*/") {
		t.Fatal("dev.5 check.js 仍含 SPEC 占位符")
	}
	checks := l2config.ManagedChecksDir(f.paths.Dir)
	if err := os.MkdirAll(checks, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(checks, goalcheck.CheckFile), []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := EnsureManagedDir(f.paths); err != nil {
		t.Fatalf("EnsureManagedDir: %v", err)
	}
	if _, err := l2config.Init(l2config.InitOptions{Isolation: l2config.IsolationDocker, Base: f.paths.Dir, Workspaces: []string{f.root}, Checks: checks,
		Allow: AssertionPaths(assertions), Profiles: []string{"mcode"}}); err != nil {
		t.Fatalf("登记 dev.5 受管配置失败: %v", err)
	}
	return checks
}
