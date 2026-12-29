package projectwork

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func newTestTools(t *testing.T) (*Tools, *os.Root, string) {
	t.Helper()
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatalf("打开测试根目录失败: %v", err)
	}
	t.Cleanup(func() { _ = root.Close() })
	return New(root), root, dir
}

func apply(t *testing.T, tools *Tools, a Action) (string, error) {
	t.Helper()
	return tools.Apply(context.Background(), a)
}

func mustWrite(t *testing.T, tools *Tools, path, content string) string {
	t.Helper()
	receipt, err := apply(t, tools, Action{Op: "write", Path: path, Content: content})
	if err != nil {
		t.Fatalf("写入 %s 失败: %v", path, err)
	}
	return receipt
}

func readDisk(t *testing.T, dir, rel string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatalf("读取磁盘文件 %s 失败: %v", rel, err)
	}
	return string(data)
}

func TestExternalChangeRejected(t *testing.T) {
	tools, _, dir := newTestTools(t)
	target := filepath.Join(dir, "b.txt")
	if err := os.WriteFile(target, []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := apply(t, tools, Action{Op: "read", Path: "b.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte("v2"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := apply(t, tools, Action{Op: "write", Path: "b.txt", Content: "v3"})
	if err == nil || !strings.Contains(err.Error(), "已发生变化") {
		t.Fatalf("外部修改后写入应报错，实际 err=%v", err)
	}
	if got := readDisk(t, dir, "b.txt"); got != "v2" {
		t.Errorf("文件被错误覆盖: %q", got)
	}
	if _, err := apply(t, tools, Action{Op: "read", Path: "b.txt"}); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, tools, "b.txt", "v3")
	if got := readDisk(t, dir, "b.txt"); got != "v3" {
		t.Errorf("重新读取后更新失败: %q", got)
	}
}

func TestPathRejected(t *testing.T) {
	tools, _, dir := newTestTools(t)
	bad := []string{
		"../escape.txt", "a/../b.txt", "/abs.txt", "a//b.txt", "a/./b.txt",
		".env", ".env.local", ".git/config", "a/.hidden", "a\\b.txt",
		"node_modules/x.js", "vendor/github.com/x/y.go", "__pycache__/x.pyc",
		"id_rsa", "server.pem", "client.key", "secret.txt", "credentials.json",
		"a\x00b", "a\nb", "C:/x", "C:\\x", "dir/", " ", "a/ b",
	}
	for _, p := range bad {
		if _, err := apply(t, tools, Action{Op: "write", Path: p, Content: "x"}); err == nil {
			t.Errorf("写入路径 %q 应被拒绝", p)
		}
		if _, err := apply(t, tools, Action{Op: "read", Path: p}); err == nil {
			t.Errorf("读取路径 %q 应被拒绝", p)
		}
	}

	mustWrite(t, tools, "pkg/main.go", "package main\n")
	if _, err := os.Stat(filepath.Join(dir, "pkg", "main.go")); err != nil {
		t.Fatalf("合法文件未创建: %v", err)
	}
}

func TestSymlinkRejected(t *testing.T) {
	tools, _, dir := newTestTools(t)
	outsideDir := t.TempDir()
	outside := filepath.Join(outsideDir, "outside.txt")
	if err := os.WriteFile(outside, []byte("机密"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "link.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(dir, "linkdir")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "real.txt"), []byte("真实"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real.txt", filepath.Join(dir, "inner.txt")); err != nil {
		t.Fatal(err)
	}

	if _, err := apply(t, tools, Action{Op: "read", Path: "link.txt"}); err == nil {
		t.Errorf("读取指向外部的符号链接应被拒绝")
	}
	if _, err := apply(t, tools, Action{Op: "write", Path: "link.txt", Content: "x"}); err == nil {
		t.Errorf("写入符号链接应被拒绝")
	}
	if _, err := apply(t, tools, Action{Op: "read", Path: "linkdir/outside.txt"}); err == nil {
		t.Errorf("读取符号链接目录应被拒绝")
	}
	if _, err := apply(t, tools, Action{Op: "write", Path: "linkdir/new.txt", Content: "x"}); err == nil {
		t.Errorf("写入符号链接目录应被拒绝")
	}
	if _, err := apply(t, tools, Action{Op: "list", Path: "linkdir"}); err == nil {
		t.Errorf("列出符号链接目录应被拒绝")
	}
	if _, err := apply(t, tools, Action{Op: "read", Path: "inner.txt"}); err == nil {
		t.Errorf("读取工程内符号链接应被拒绝")
	}
}

func TestSizeLimit(t *testing.T) {
	tools, _, dir := newTestTools(t)
	big := strings.Repeat("a", maxFileSize+1)
	if _, err := apply(t, tools, Action{Op: "write", Path: "big.txt", Content: big}); err == nil {
		t.Errorf("超过 64KiB 的写入应被拒绝")
	}
	if err := os.WriteFile(filepath.Join(dir, "big2.txt"), []byte(big), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := apply(t, tools, Action{Op: "read", Path: "big2.txt"}); err == nil {
		t.Errorf("超过 64KiB 的文件读取应被拒绝")
	}
	mustWrite(t, tools, "exact.txt", strings.Repeat("a", maxFileSize))
}

func TestUTF8AndControls(t *testing.T) {
	tools, _, dir := newTestTools(t)
	if _, err := apply(t, tools, Action{Op: "write", Path: "bad.txt", Content: "\xff"}); err == nil {
		t.Errorf("非法 UTF-8 应被拒绝")
	}
	if _, err := apply(t, tools, Action{Op: "write", Path: "ctrl.txt", Content: "a\x00b"}); err == nil {
		t.Errorf("含 NUL 的内容应被拒绝")
	}
	mustWrite(t, tools, "ok.txt", "a\tb\nc\r\n")
	if err := os.WriteFile(filepath.Join(dir, "nul.txt"), []byte("a\x00b"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := apply(t, tools, Action{Op: "read", Path: "nul.txt"}); err == nil {
		t.Errorf("读取含 NUL 的文件应被拒绝")
	}
}

func TestCancel(t *testing.T) {
	tools, _, dir := newTestTools(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := tools.Apply(ctx, Action{Op: "write", Path: "c.txt", Content: "x"}); err == nil {
		t.Errorf("取消后写入应报错")
	}
	if _, err := os.Stat(filepath.Join(dir, "c.txt")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("取消后不应创建文件，statErr=%v", err)
	}
}

func TestUnknownOp(t *testing.T) {
	tools, _, _ := newTestTools(t)
	for _, op := range []string{"", "exec", "delete"} {
		if _, err := apply(t, tools, Action{Op: op, Path: "x"}); err == nil {
			t.Errorf("不支持的操作 %q 应报错", op)
		}
	}
}

func TestNilRoot(t *testing.T) {
	tools := New(nil)
	if _, err := tools.Apply(context.Background(), Action{Op: "list"}); err == nil {
		t.Errorf("nil 根句柄应报错")
	}
}

func TestRootNotClosed(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	tools := New(root)
	if _, err := tools.Apply(context.Background(), Action{Op: "list"}); err != nil {
		t.Fatalf("list 失败: %v", err)
	}
	f, err := root.Open(".")
	if err != nil {
		t.Fatalf("根句柄被工具关闭: %v", err)
	}
	_ = f.Close()
}

func TestEmptyFile(t *testing.T) {
	tools, _, dir := newTestTools(t)
	mustWrite(t, tools, "empty.txt", "")
	if got := readDisk(t, dir, "empty.txt"); got != "" {
		t.Errorf("空文件内容不符: %q", got)
	}
	got, err := apply(t, tools, Action{Op: "read", Path: "empty.txt"})
	if err != nil {
		t.Fatalf("read 空文件失败: %v", err)
	}
	if got != "" {
		t.Errorf("read 空文件内容不符: %q", got)
	}
}
