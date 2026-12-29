package l2config

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func privateDir(t *testing.T, name string) string {
	t.Helper()
	d := filepath.Join(t.TempDir(), name)
	if err := os.MkdirAll(d, 0o700); err != nil {
		t.Fatal(err)
	}
	return d
}

// initHome 把档位预设指向空的 HOME 与 XDG_CONFIG_HOME：测试不读取宿主真实的供应商配置，也不依赖其存在与否。
func initHome(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
}

func initChecks(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "check.js"), []byte("process.exit(0);\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func verifierArgv(t *testing.T, res *InitResult, ref string) []string {
	t.Helper()
	cfg, err := Load(res.ConfigPath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	for _, v := range cfg.Verifiers {
		if v.Ref == ref {
			return v.Argv
		}
	}
	t.Fatalf("verifier %s not registered", ref)
	return nil
}

// TestInitProjectVerifierArgvIsFullCommand：--workspace 加 --checks 登记的工程验收器同样固定为 node 加脚本。
func TestInitProjectVerifierArgvIsFullCommand(t *testing.T) {
	initHome(t)
	res, err := Init(InitOptions{Isolation: IsolationDocker, Base: privateDir(t, "base"), Workspaces: []string{t.TempDir()}, Checks: initChecks(t), Allow: []string{"a.js"}, Profiles: []string{"mcode"}})
	if err != nil {
		t.Fatal(err)
	}
	if got := verifierArgv(t, res, ProjectVerifierRef); !reflect.DeepEqual(got, []string{"node", verifierCheckScript}) {
		t.Fatalf("project verifier argv = %q", got)
	}
}

// TestInitRejectsReadRootsWithMultipleWorkspaces：多个 --workspace 加 --read-root 无法确定归属，必须明确拒绝，
// 且在创建任何私有文件之前失败，不留下半初始化目录。
func TestInitRejectsReadRootsWithMultipleWorkspaces(t *testing.T) {
	initHome(t)
	base := filepath.Join(t.TempDir(), "base")
	_, err := Init(InitOptions{Isolation: IsolationDocker, Base: base, Workspaces: []string{t.TempDir(), t.TempDir()}, ReadRoots: []string{t.TempDir()}, Checks: initChecks(t), Allow: []string{"a.js"}, Profiles: []string{"mcode"}})
	if err == nil || !strings.Contains(err.Error(), "--read-root") || !strings.Contains(err.Error(), "config.yaml") {
		t.Fatalf("ambiguous read roots must be refused with a structured-config hint, got %v", err)
	}
	if _, statErr := os.Stat(base); !os.IsNotExist(statErr) {
		t.Fatalf("refused init must not create the private base: %v", statErr)
	}
}

func TestInitInvalidConfigRefusesBeforeWritingDemoAndAllowsInPlaceRetry(t *testing.T) {
	initHome(t)
	root := t.TempDir()
	base := filepath.Join(root, "control")
	demo := filepath.Join(root, "demo")
	notes := demo + "-notes"
	demoChecks := filepath.Join(base, "checks", "demo")

	// 配置非法（image 不是 sha256 摘要）时，必须在落任何 demo 文件前拒绝。
	if _, err := Init(InitOptions{Isolation: IsolationDocker, Base: base, Demo: demo, Image: "node:latest"}); err == nil {
		t.Fatal("invalid image must be refused")
	}
	for _, p := range []string{demo, notes, demoChecks, filepath.Join(base, configFile), filepath.Join(base, connectionFile)} {
		if _, err := os.Lstat(p); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("invalid init must not create %s (err=%v)", p, err)
		}
	}

	// 原地修正重试必须成功。
	if _, err := Init(InitOptions{Isolation: IsolationDocker, Base: base, Demo: demo}); err != nil {
		t.Fatalf("in-place retry after fixing invalid config must succeed, got: %v", err)
	}

	// 重复执行必须拒绝且不误写或清理已有文件。
	stockPath := filepath.Join(demo, "stock.js")
	origStock, err := os.ReadFile(stockPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Init(InitOptions{Isolation: IsolationDocker, Base: base, Demo: demo}); err == nil {
		t.Fatal("repeat init must be refused")
	}
	afterStock, err := os.ReadFile(stockPath)
	if err != nil || string(afterStock) != string(origStock) {
		t.Fatalf("repeat init must not modify or delete existing demo files")
	}
}
