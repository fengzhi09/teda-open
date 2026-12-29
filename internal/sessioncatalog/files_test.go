package sessioncatalog

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func writeFile(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestSearchFilesFiltersByQuery(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "alpha.jsonl"))
	writeFile(t, filepath.Join(root, "beta.txt"))
	res, err := SearchFiles(context.Background(), root, "ALPHA")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Entries) != 1 || res.Entries[0].Rel != "alpha.jsonl" {
		t.Fatalf("按 query 过滤结果不对：%+v", res.Entries)
	}
}

func TestSearchFilesRejectsRelativeRootAndCancel(t *testing.T) {
	if _, err := SearchFiles(context.Background(), "relative", ""); err == nil {
		t.Fatal("相对根目录应报错")
	}
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "a.jsonl"))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := SearchFiles(ctx, root, ""); err == nil {
		t.Fatal("已取消的 ctx 应返回错误")
	}
}

func TestSearchFilesDepthBudget(t *testing.T) {
	root := t.TempDir()
	deep := root
	for i := 0; i <= MaxFileDepth; i++ {
		deep = filepath.Join(deep, "d")
	}
	writeFile(t, filepath.Join(deep, "deep.jsonl"))
	writeFile(t, filepath.Join(root, "top.jsonl"))
	res, err := SearchFiles(context.Background(), root, "deep.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Entries) != 0 {
		t.Fatalf("超过深度预算的文件不应返回：%+v", res.Entries)
	}
}
