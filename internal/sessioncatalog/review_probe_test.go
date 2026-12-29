package sessioncatalog

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
)

func TestReviewFileScanActuallyStopsAtBudget(t *testing.T) {
	root := t.TempDir()
	for i := 0; i < 500; i++ {
		writeFile(t, filepath.Join(root, fmt.Sprintf("%03d.txt", i)))
	}
	r, e := SearchFiles(context.Background(), root, "")
	if e != nil {
		t.Fatal(e)
	}
	if r.Scanned > MaxFileEntries+1 {
		t.Fatalf("达到200条预算后仍扫描%d文件", r.Scanned)
	}
}
func TestReviewDepthTruncationVisible(t *testing.T) {
	root := t.TempDir()
	p := root
	for i := 0; i <= MaxFileDepth; i++ {
		p = filepath.Join(p, "d")
	}
	writeFile(t, filepath.Join(p, "hidden.txt"))
	r, e := SearchFiles(context.Background(), root, "")
	if e != nil {
		t.Fatal(e)
	}
	if !r.Truncated {
		t.Fatal("深度裁剪未标记不完整")
	}
}
