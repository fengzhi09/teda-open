package conversation

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeBin 在目录里放一个空的可执行哑文件；测试只解析，绝不执行。
func fakeBin(t *testing.T, dir, name string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// fakeBackend 建一个空的后台二进制哑文件与其同级 acp 目录，返回二进制路径与 acp 目录。
func fakeBackend(t *testing.T) (string, string) {
	t.Helper()
	dir := t.TempDir()
	self := filepath.Join(dir, "teda-backend")
	if err := os.WriteFile(self, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "acp"), 0o755); err != nil {
		t.Fatal(err)
	}
	return self, filepath.Join(dir, "acp")
}

// resolveArgs 固定外部同名变量并清空 PATH，返回登记的 codex-acp。
func resolveArgs(t *testing.T, self string) Agent {
	t.Helper()
	t.Setenv("PATH", t.TempDir())
	t.Setenv(codexModeEnv, "write")
	t.Setenv(codexPathEnv, "/tmp/injected")
	for _, a := range Agents() {
		if _, reason := resolve(a, self); reason == "" {
			t.Fatalf("%s 在空 PATH 与空随附目录下不应可用", a.Ref)
		}
	}
	return Agents()[1]
}

// TestResolvePrefersInstalledAdapter PATH 上的 codex-acp 优先，只带只读环境；mcode 保留原参数。
func TestResolvePrefersInstalledAdapter(t *testing.T) {
	self, _ := fakeBackend(t)
	codex := resolveArgs(t, self)
	dir := t.TempDir()
	installed, mcode := fakeBin(t, dir, "codex-acp"), fakeBin(t, dir, "mcode")
	t.Setenv("PATH", dir)
	if l, reason := resolve(codex, self); reason != "" || l.program != installed || len(l.args) != 0 || strings.Join(l.env, "|") != "INITIAL_AGENT_MODE=read-only" {
		t.Fatalf("PATH 适配器应优先且只带只读环境：%+v %q", l, reason)
	}
	if l, reason := resolve(Agents()[0], self); reason != "" || l.program != mcode || strings.Join(l.args, " ") != "acp" || len(l.env) != 0 {
		t.Fatalf("mcode: %+v %q", l, reason)
	}
	if env := strings.Join(filteredEnv(), "|"); strings.Contains(env, "INITIAL_AGENT_MODE") || strings.Contains(env, "CODEX_PATH") {
		t.Fatal("外部同名变量泄漏到子进程环境")
	}
}

// TestResolveIgnoresWorkingDirectory 工作目录里的同名文件不会被搜索。
func TestResolveIgnoresWorkingDirectory(t *testing.T) {
	self, _ := fakeBackend(t)
	codex := resolveArgs(t, self)
	empty, cwd := t.TempDir(), t.TempDir()
	fakeBin(t, cwd, "codex-acp")
	t.Setenv("PATH", empty)
	t.Chdir(cwd) // 结束后自动复原；哑文件就在当前目录
	if _, reason := resolve(codex, self); !strings.Contains(reason, "安装受信的 codex-acp 到 PATH") {
		t.Fatalf("从 cwd 搜索了适配器: %q", reason)
	}
}
