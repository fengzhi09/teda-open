package codingsop

import (
	"bytes"
	"context"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"testing"
	"time"
)

func TestDefaultFreezePatchAppliesWithRealGit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Fatalf("git binary required: %v", err)
	}
	baseFiles := map[string]string{
		"stock.js":                      "module.exports = (n) => \"ok\";\n",
		"dir with space/delete me.txt":  "bye-no-eol",
		"dir with space/empty gone.txt": "",
		"keep/readme.md":                "# stay\n",
	}
	candFiles := map[string]string{
		"stock.js":                        "module.exports = (n) => (n < 5 ? \"low\" : \"ok\");\n",
		"dir with space/sub dir/new.txt":  "first\nsecond-no-eol",
		"dir with space/sub dir/empty.md": "",
		"keep/readme.md":                  "# stay\n",
	}
	allowed := []string{
		"stock.js",
		"dir with space/delete me.txt",
		"dir with space/empty gone.txt",
		"dir with space/sub dir/new.txt",
		"dir with space/sub dir/empty.md",
	}
	baseSnap, err := BuildBaselineSnapshot("demo-ws", baseFiles)
	if err != nil {
		t.Fatalf("BuildBaselineSnapshot: %v", err)
	}
	now := time.Now().UTC()
	art, err := DefaultFreeze(context.Background(), FreezeRequest{
		RunID:      "run-git-apply",
		ReleaseRef: "teda/coding@1",
		Goal:       GoalBrief{GoalRevision: "1", Behavior: "add/delete/modify", AllowedPaths: allowed},
		Baseline:   baseSnap,
		Candidate:  candFiles,
		SelfTest:   SelfTestReport{Passed: true},
		Grant: ChangeGrant{
			GrantID:        "g-git-apply",
			RunID:          "run-git-apply",
			GoalRevision:   "1",
			WorkspaceRef:   "demo-ws",
			BaselineDigest: baseSnap.Digest,
			PlanDigest:     "p-git-apply",
			AllowedPaths:   allowed,
			Verifier:       VerifierRef{ID: "v", Version: "1", Trusted: true},
			Approver:       "tester",
			IssuedAt:       now.Add(-time.Minute),
			ExpiresAt:      now.Add(5 * time.Minute),
			Approved:       true,
		},
		Verifier: VerifierRef{ID: "v", Version: "1", Trusted: true},
	})
	if err != nil {
		t.Fatalf("DefaultFreeze: %v", err)
	}
	if err := art.VerifyIntegrity(); err != nil {
		t.Fatalf("VerifyIntegrity: %v", err)
	}

	work := t.TempDir()
	for rel, content := range baseFiles {
		p := filepath.Join(work, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if out, err := exec.Command("git", "init", "-q", work).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	patchFile := filepath.Join(t.TempDir(), "change.patch")
	if err := os.WriteFile(patchFile, []byte(art.Patch), 0o600); err != nil {
		t.Fatal(err)
	}

	check := exec.Command("git", "apply", "--check", "-p1", patchFile)
	check.Dir = work
	if out, err := check.CombinedOutput(); err != nil {
		t.Fatalf("git apply --check failed: %v\n%s\npatch:\n%s", err, out, art.Patch)
	}
	apply := exec.Command("git", "apply", "-p1", patchFile)
	apply.Dir = work
	if out, err := apply.CombinedOutput(); err != nil {
		t.Fatalf("git apply failed: %v\n%s\npatch:\n%s", err, out, art.Patch)
	}

	for _, absent := range []string{"dev", "dev/null", "dir with space/delete me.txt", "dir with space/empty gone.txt"} {
		if _, err := os.Lstat(filepath.Join(work, filepath.FromSlash(absent))); !os.IsNotExist(err) {
			t.Fatalf("path %q must not exist after git apply (err=%v)", absent, err)
		}
	}

	got := map[string][]byte{}
	if err := filepath.WalkDir(work, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == work {
			return nil
		}
		if d.IsDir() && d.Name() == ".git" {
			return filepath.SkipDir
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(work, p)
		if err != nil {
			return err
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		got[filepath.ToSlash(rel)] = data
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	gotKeys := make([]string, 0, len(got))
	for k := range got {
		gotKeys = append(gotKeys, k)
	}
	wantKeys := sortedKeys(candFiles)
	sort.Strings(gotKeys)
	if !reflect.DeepEqual(gotKeys, wantKeys) {
		t.Fatalf("work tree mismatch: got %v, want %v", gotKeys, wantKeys)
	}
	for rel, want := range candFiles {
		if !bytes.Equal(got[rel], []byte(want)) {
			t.Fatalf("%s bytes = %q, want %q", rel, got[rel], want)
		}
	}
}
