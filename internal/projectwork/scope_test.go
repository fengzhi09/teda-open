package projectwork

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func scopeTools(t *testing.T) (*Tools, string) {
	t.Helper()
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatalf("打开工程根目录失败: %v", err)
	}
	t.Cleanup(func() { _ = root.Close() })
	return New(root), dir
}

func scopeApply(t *testing.T, tools *Tools, a Action) string {
	t.Helper()
	receipt, err := tools.Apply(context.Background(), a)
	if err != nil {
		t.Fatalf("%s %s 失败: %v", a.Op, a.Path, err)
	}
	return receipt
}

func scopeWriteFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatalf("写入测试文件失败: %v", err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatalf("设置测试文件权限失败: %v", err)
	}
}

func TestWriteNewFilePrivate(t *testing.T) {
	tools, dir := scopeTools(t)
	scopeApply(t, tools, Action{Op: "write", Path: "notes.txt", Content: "hello"})
	fi, err := os.Stat(filepath.Join(dir, "notes.txt"))
	if err != nil {
		t.Fatalf("查看新文件失败: %v", err)
	}
	if got := fi.Mode().Perm(); got != 0o600 {
		t.Fatalf("新文件权限 = %o，期望 600", got)
	}
}

func TestWriteDoesNotWidenPermissions(t *testing.T) {
	tools, dir := scopeTools(t)
	target := filepath.Join(dir, "private.txt")
	scopeWriteFile(t, target, "old\n", 0o600)
	scopeApply(t, tools, Action{Op: "read", Path: "private.txt"})
	scopeApply(t, tools, Action{Op: "write", Path: "private.txt", Content: "new\n"})
	fi, err := os.Stat(target)
	if err != nil {
		t.Fatalf("查看更新后文件失败: %v", err)
	}
	if got := fi.Mode().Perm(); got != 0o600 {
		t.Fatalf("更新后权限 = %o，期望保持 600 不变宽", got)
	}
}

func TestWriteRejectsReadThenDelete(t *testing.T) {
	tools, dir := scopeTools(t)
	target := filepath.Join(dir, "gone.txt")
	scopeWriteFile(t, target, "bye\n", 0o600)
	scopeApply(t, tools, Action{Op: "read", Path: "gone.txt"})
	if err := os.Remove(target); err != nil {
		t.Fatalf("删除测试文件失败: %v", err)
	}
	if _, err := tools.Apply(context.Background(), Action{Op: "write", Path: "gone.txt", Content: "rebuild\n"}); err == nil {
		t.Fatal("读取后被删除的文件再次写入应被拒绝")
	}
	if _, err := os.Lstat(target); !os.IsNotExist(err) {
		t.Fatalf("被删除的文件不应被重建，Lstat err = %v", err)
	}
}

func TestListScopeFiltersForbiddenNames(t *testing.T) {
	tools, dir := scopeTools(t)
	if err := os.Mkdir(filepath.Join(dir, "node_modules"), 0o755); err != nil {
		t.Fatalf("创建目录失败: %v", err)
	}
	for _, name := range []string{"credentials.json", "secret.txt", "deploy.pem", "notes.md"} {
		scopeWriteFile(t, filepath.Join(dir, name), "x\n", 0o600)
	}
	receipt := scopeApply(t, tools, Action{Op: "list", Path: "."})
	for _, name := range []string{"credentials.json", "secret.txt", "deploy.pem", "node_modules"} {
		if strings.Contains(receipt, name) {
			t.Fatalf("list 回执泄漏禁用名称 %q:\n%s", name, receipt)
		}
	}
	if !strings.Contains(receipt, "notes.md") {
		t.Fatalf("list 回执缺少正常条目 notes.md:\n%s", receipt)
	}
}
