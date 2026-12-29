package backend

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"teda/internal/runmodel"
	"teda/internal/taskruntime"
	"teda/internal/verification"
)

func writeDeliveryTree(t *testing.T, dir string, n, size int) {
	t.Helper()
	for i := 0; i < n; i++ {
		p := filepath.Join(dir, "f"+strconv.Itoa(i)+".txt")
		if err := os.WriteFile(p, make([]byte, size), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// deliveryTreeDigest 按生产清单规则（相对路径、mode、大小、内容摘要）计算基线摘要。
func deliveryTreeDigest(t *testing.T, root string) string {
	t.Helper()
	abs, err := filepath.Abs(root)
	if err != nil {
		t.Fatal(err)
	}
	var m verification.Manifest
	err = filepath.WalkDir(abs, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == abs || d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(abs, p)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(data)
		m.Files = append(m.Files, verification.FileEntry{
			Path: filepath.ToSlash(rel), Mode: uint32(info.Mode().Perm()), Size: int64(len(data)), SHA256: hex.EncodeToString(sum[:]),
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Slice(m.Files, func(i, j int) bool { return m.Files[i].Path < m.Files[j].Path })
	return m.Digest()
}

func TestDeliveryBaselineRaisedBudgetAcceptsLargeTree(t *testing.T) {
	dir := t.TempDir()
	writeDeliveryTree(t, dir, 2100, 1)
	budget := runmodel.TreeBudget{MaxFiles: 2500, MaxFileBytes: 8 << 20, MaxTotalBytes: 128 << 20}
	if err := verifySourceMatchesBaselineBudget(context.Background(), dir, deliveryTreeDigest(t, dir), budget); err != nil {
		t.Fatalf("2100 files must recheck with raised budget, got %v", err)
	}
}

func TestDeliveryBaselineSmallBudgetIsNotSourceChange(t *testing.T) {
	dir := t.TempDir()
	writeDeliveryTree(t, dir, 6, 1)
	err := verifySourceMatchesBaselineBudget(context.Background(), dir, deliveryTreeDigest(t, dir), runmodel.TreeBudget{MaxFiles: 5})
	if err == nil {
		t.Fatal("small budget must refuse the tree")
	}
	if !errors.Is(err, runmodel.ErrTreeBudgetExceeded) {
		t.Fatalf("small budget must return a budget error, got %v", err)
	}
	if errors.Is(err, verification.ErrSourceChanged) {
		t.Fatalf("budget shortage must not be reported as source change, got %v", err)
	}
	if !strings.Contains(err.Error(), runmodel.CopyMaxFilesKey) {
		t.Fatalf("budget error must name the config key, got %v", err)
	}
}

func TestDeliveryBaselineRealSourceChangeStillRejected(t *testing.T) {
	dir := t.TempDir()
	writeDeliveryTree(t, dir, 3, 4)
	baseline := deliveryTreeDigest(t, dir)
	if err := os.WriteFile(filepath.Join(dir, "f1.txt"), []byte("changed content"), 0o600); err != nil {
		t.Fatal(err)
	}
	budget := runmodel.TreeBudget{MaxFiles: 2500, MaxFileBytes: 8 << 20, MaxTotalBytes: 128 << 20}
	err := verifySourceMatchesBaselineBudget(context.Background(), dir, baseline, budget)
	if !errors.Is(err, verification.ErrSourceChanged) {
		t.Fatalf("real source change must be rejected, got %v", err)
	}
	if errors.Is(err, runmodel.ErrTreeBudgetExceeded) {
		t.Fatalf("real source change must not be reported as budget shortage, got %v", err)
	}
}

func TestDeliveryVerifierTreeRaisedBudget(t *testing.T) {
	dir := t.TempDir()
	writeDeliveryTree(t, dir, 2100, 1)
	profile := runmodel.VerifierProfile{ReadRoot: dir}
	budget := runmodel.TreeBudget{MaxFiles: 2500, MaxFileBytes: 8 << 20, MaxTotalBytes: 128 << 20}
	digest, err := verification.ProfileDigestWithBudget(profile, "img", budget)
	if err != nil {
		t.Fatalf("2100-file test tree must hash with raised budget, got %v", err)
	}
	dc := taskruntime.DeliveryContext{Spec: runmodel.RunSpec{Spec: runmodel.TaskSpec{Verification: profile, Runtime: runmodel.RuntimeProfile{Image: "img"}}}}
	if err := verifyVerifierTreeMatchesBudget(dc, digest, budget); err != nil {
		t.Fatalf("verifier tree must match with raised budget, got %v", err)
	}
	err = verifyVerifierTreeMatchesBudget(dc, digest, runmodel.TreeBudget{})
	if !errors.Is(err, runmodel.ErrTreeBudgetExceeded) {
		t.Fatalf("default budget must refuse the large test tree as a budget error, got %v", err)
	}
	if errors.Is(err, verification.ErrSourceChanged) || errors.Is(err, verification.ErrTampered) {
		t.Fatalf("budget shortage must not be reported as tampering or source change, got %v", err)
	}

	// 登记摘要路径同样必须区分预算不足与篡改。
	registered := profile
	registered.RegisteredDigest = digest
	rdc := taskruntime.DeliveryContext{Spec: runmodel.RunSpec{Spec: runmodel.TaskSpec{
		Verification: registered, Runtime: runmodel.RuntimeProfile{Image: "img"},
	}}}
	err = verifyVerifierTreeMatchesBudget(rdc, "", runmodel.TreeBudget{})
	if !errors.Is(err, runmodel.ErrTreeBudgetExceeded) || errors.Is(err, verification.ErrTampered) {
		t.Fatalf("registered digest path must report budget shortage, got %v", err)
	}
}
