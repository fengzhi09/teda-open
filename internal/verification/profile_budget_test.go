package verification

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"teda/internal/goalcheck"
	"teda/internal/runmodel"
)

func writeProfileTree(t *testing.T, dir string, n, size int) {
	t.Helper()
	for i := 0; i < n; i++ {
		p := filepath.Join(dir, "f"+strconv.Itoa(i)+".txt")
		if err := os.WriteFile(p, make([]byte, size), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestProfileDigestWithBudgetAcceptsRaisedTree(t *testing.T) {
	dir := t.TempDir()
	writeProfileTree(t, dir, 2100, 1)
	profile := runmodel.VerifierProfile{ReadRoot: dir}
	_, err := ProfileDigest(profile, "img")
	if !errors.Is(err, runmodel.ErrTreeBudgetExceeded) || !errors.Is(err, ErrUnsupported) {
		t.Fatalf("default budget must refuse a 2100-file test tree with a budget error, got %v", err)
	}
	if !strings.Contains(err.Error(), runmodel.CopyMaxFilesKey) {
		t.Fatalf("budget error must name the config key, got %v", err)
	}
	raised := runmodel.TreeBudget{MaxFiles: 2500, MaxFileBytes: 8 << 20, MaxTotalBytes: 128 << 20}
	digest, err := ProfileDigestWithBudget(profile, "img", raised)
	if err != nil {
		t.Fatalf("raised budget must hash the test tree, got %v", err)
	}
	wider := runmodel.TreeBudget{MaxFiles: 5000, MaxFileBytes: 16 << 20, MaxTotalBytes: 256 << 20}
	other, err := ProfileDigestWithBudget(profile, "img", wider)
	if err != nil {
		t.Fatal(err)
	}
	if digest != other {
		t.Fatal("budget must only decide refusal, never change the profile digest")
	}

	// 目标断言绑定必须沿用登记时的单棵树预算：默认预算拒绝、调高后成功、树漂移仍按篡改拒绝。
	profile.Image = "img"
	registered, err := ProfileDigestWithBudget(profile, "img", raised)
	if err != nil {
		t.Fatal(err)
	}
	profile.RegisteredDigest = registered
	assertions := []goalcheck.Assertion{{Kind: goalcheck.KindFileContains, Name: "goal", Path: "README.md", Text: "ok"}}
	if _, err := BindGoalAssertions(profile, assertions); !errors.Is(err, runmodel.ErrTreeBudgetExceeded) || !errors.Is(err, ErrInvalid) {
		t.Fatalf("default budget must refuse goal assertion binding over a 2100-file test tree with a budget error, got %v", err)
	}
	bound, err := BindGoalAssertionsWithBudget(profile, assertions, raised)
	if err != nil {
		t.Fatalf("raised budget must bind goal assertions, got %v", err)
	}
	if bound.RegisteredDigest != registered {
		t.Fatalf("bound profile must keep the registered digest, got %q", bound.RegisteredDigest)
	}
	if err := os.WriteFile(filepath.Join(dir, "f0.txt"), []byte("drift"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := BindGoalAssertionsWithBudget(profile, assertions, raised); !errors.Is(err, ErrTampered) {
		t.Fatalf("drifted test tree must refuse goal assertion binding as tampered, got %v", err)
	}
}

// privateStoreRoot 创建显式 0700 的私有根目录，不依赖进程 umask 或既有测试的临时目录状态。
func privateStoreRoot(t *testing.T) string {
	t.Helper()
	root, err := os.MkdirTemp("", "teda-verif-budget-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	if err := os.Chmod(root, 0o700); err != nil {
		t.Fatal(err)
	}
	return root
}

func TestStoreTreeBudgetExposesEffectiveValues(t *testing.T) {
	root := privateStoreRoot(t)
	s, err := New(Config{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	if got := s.TreeBudget(); got.MaxFiles != 2000 || got.MaxFileBytes != 4<<20 || got.MaxTotalBytes != 64<<20 {
		t.Fatalf("default store budget = %+v, want 2000/4MiB/64MiB", got)
	}
	raised, err := New(Config{Root: privateStoreRoot(t), MaxFiles: 2500, MaxFileBytes: 8 << 20, MaxTotalBytes: 128 << 20})
	if err != nil {
		t.Fatal(err)
	}
	if got := raised.TreeBudget(); got.MaxFiles != 2500 || got.MaxFileBytes != 8<<20 || got.MaxTotalBytes != 128<<20 {
		t.Fatalf("configured store budget = %+v, want 2500/8MiB/128MiB", got)
	}
}
