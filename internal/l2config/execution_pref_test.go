package l2config

import (
	"os"
	"path/filepath"
	"testing"
)

func isolatedEnv(t *testing.T) (home, xdg string) {
	t.Helper()
	home = t.TempDir()
	xdg = t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", xdg)
	return home, xdg
}

func executionPrefPathForTest(t *testing.T) string {
	t.Helper()
	cfgDir, err := os.UserConfigDir()
	if err != nil {
		t.Fatalf("os.UserConfigDir: %v", err)
	}
	return filepath.Join(cfgDir, executionPrefDirName, executionPrefFileName)
}
