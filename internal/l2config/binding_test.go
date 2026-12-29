package l2config

import (
	"os"
	"path/filepath"
	"testing"
)

func makeSameNameProjectDirs(t *testing.T, group, name string) (projDir, checkDir string) {
	t.Helper()
	root := filepath.Join(t.TempDir(), group)
	projDir = filepath.Join(root, name)
	checkDir = filepath.Join(root, name+"-checks")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(checkDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(checkDir, "check.js"), []byte("process.exit(0);\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return projDir, checkDir
}
