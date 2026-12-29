package taskruntime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"teda/internal/runmodel"
)

func writeBudgetTree(t *testing.T, dir string, files, size int) {
	t.Helper()
	for i := 0; i < files; i++ {
		p := filepath.Join(dir, "f"+strconv.Itoa(i)+".txt")
		if err := os.WriteFile(p, make([]byte, size), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func raisedTreeBudget() runmodel.TreeBudget {
	return runmodel.TreeBudget{MaxFiles: 2500, MaxFileBytes: 8 << 20, MaxTotalBytes: 128 << 20}
}

func TestTreeBudgetScanRaisedFileCount(t *testing.T) {
	dir := t.TempDir()
	writeBudgetTree(t, dir, 2100, 1)
	files, err := scanWorkspaceDir(context.Background(), dir, raisedTreeBudget())
	if err != nil {
		t.Fatalf("2100 files must scan with raised budget, got %v", err)
	}
	if len(files) != 2100 {
		t.Fatalf("scanned %d files, want 2100", len(files))
	}
}

func TestTreeBudgetScanRaisedSingleFileBytes(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "big.bin"), make([]byte, (4<<20)+1), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := scanWorkspaceDir(context.Background(), dir, raisedTreeBudget()); err != nil {
		t.Fatalf("4MiB+1 file must scan with raised budget, got %v", err)
	}
}

func TestTreeBudgetCopyRaisedTotalBytes(t *testing.T) {
	src := t.TempDir()
	// 65 个 1MiB 文件：总量超过默认 64MiB，但低于调高后的 128MiB。
	writeBudgetTree(t, src, 65, 1<<20)
	dst := filepath.Join(t.TempDir(), "probe")
	if err := os.MkdirAll(dst, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := copyDirForProbe(context.Background(), src, dst, raisedTreeBudget()); err != nil {
		t.Fatalf("65MiB tree must copy with raised budget, got %v", err)
	}
	entries, err := os.ReadDir(dst)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 65 {
		t.Fatalf("copied %d files, want 65", len(entries))
	}
}

func TestTreeBudgetScanSmallFileCountReportsKey(t *testing.T) {
	dir := t.TempDir()
	writeBudgetTree(t, dir, 6, 1)
	_, err := scanWorkspaceDir(context.Background(), dir, runmodel.TreeBudget{MaxFiles: 5})
	assertBudgetError(t, err, runmodel.CopyMaxFilesKey)
}

func TestTreeBudgetScanSmallFileBytesReportsKey(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "big.txt"), make([]byte, 2048), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := scanWorkspaceDir(context.Background(), dir, runmodel.TreeBudget{MaxFileBytes: 1024})
	assertBudgetError(t, err, runmodel.CopyMaxFileBytesKey)
}

func TestTreeBudgetCopySmallTotalBytesReportsKey(t *testing.T) {
	src := t.TempDir()
	writeBudgetTree(t, src, 3, 1024)
	dst := filepath.Join(t.TempDir(), "probe")
	if err := os.MkdirAll(dst, 0o700); err != nil {
		t.Fatal(err)
	}
	err := copyDirForProbe(context.Background(), src, dst, runmodel.TreeBudget{MaxTotalBytes: 2048})
	assertBudgetError(t, err, runmodel.CopyMaxTotalBytesKey)
}

func TestTreeBudgetZeroValueKeepsExistingLimits(t *testing.T) {
	dir := t.TempDir()
	writeBudgetTree(t, dir, 2001, 1)
	_, err := scanWorkspaceDir(context.Background(), dir, runmodel.TreeBudget{})
	if !errors.Is(err, ErrLimit) || !strings.Contains(err.Error(), "copy_max_files") {
		t.Fatalf("default budget must keep the existing limit, got %v", err)
	}
}

func TestTreeBudgetNegativeRejectedByRuntime(t *testing.T) {
	if _, err := New(Config{Dir: t.TempDir(), TreeBudget: runmodel.TreeBudget{MaxFiles: -1}}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("negative tree budget must be invalid, got %v", err)
	}
}

func assertBudgetError(t *testing.T, err error, key string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected budget error for %s", key)
	}
	if !errors.Is(err, ErrLimit) || !errors.Is(err, runmodel.ErrTreeBudgetExceeded) {
		t.Fatalf("budget error must wrap ErrLimit and runmodel.ErrTreeBudgetExceeded, got %v", err)
	}
	if !strings.Contains(err.Error(), key) {
		t.Fatalf("budget error %q must name config key %s", err.Error(), key)
	}
}
