package l2config

import (
	"os"
	"path/filepath"
	"testing"
)

func writeSyntheticHomeFile(t *testing.T, home, rel, body string) {
	t.Helper()
	full := filepath.Join(home, rel)
	if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}
