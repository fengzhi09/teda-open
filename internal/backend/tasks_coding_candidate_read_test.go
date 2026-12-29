package backend

import (
	"archive/zip"
	"os"
	"path/filepath"
	"testing"
)

func writeTestZip(t *testing.T, entries map[string]string) (*os.File, int64) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "pkg.zip")
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	for name, body := range entries {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	fi, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	return f, fi.Size()
}

func TestValidateCandidateAPKZip(t *testing.T) {
	okZip, size := writeTestZip(t, map[string]string{"AndroidManifest.xml": "<manifest/>", "classes.dex": "dex"})
	defer okZip.Close()
	if err := validateAPKZip(okZip, size); err != nil {
		t.Fatalf("valid apk zip rejected: %v", err)
	}
	noManifest, size2 := writeTestZip(t, map[string]string{"classes.dex": "dex"})
	defer noManifest.Close()
	if err := validateAPKZip(noManifest, size2); err == nil {
		t.Fatal("zip without AndroidManifest.xml must be rejected")
	}
	arbitrary := filepath.Join(t.TempDir(), "fake.apk")
	if err := os.WriteFile(arbitrary, []byte("not a zip"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(arbitrary)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := validateAPKZip(f, int64(len("not a zip"))); err == nil {
		t.Fatal("arbitrary same-named file must be rejected")
	}
}

func TestValidateCandidateWebZip(t *testing.T) {
	okZip, size := writeTestZip(t, map[string]string{
		"index.html": "<canvas></canvas>", "index.js": "console.log(1)", "index.wasm": "wasm", "index.pck": "pck",
	})
	defer okZip.Close()
	if err := validateWebZip(okZip, size); err != nil {
		t.Fatalf("valid web zip rejected: %v", err)
	}
	for name, entries := range map[string]map[string]string{
		"missing-wasm": {"index.html": "x", "index.js": "x", "index.pck": "x"},
		"source-leak": {"index.html": "x", "index.js": "x", "index.wasm": "x", "index.pck": "x", "project.godot": "x"},
		"traversal":   {"index.html": "x", "index.js": "x", "index.wasm": "x", "index.pck": "x", "../escape.js": "x"},
	} {
		bad, n := writeTestZip(t, entries)
		if err := validateWebZip(bad, n); err == nil {
			t.Fatalf("%s must be rejected", name)
		}
		bad.Close()
	}
}
