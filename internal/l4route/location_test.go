//go:build unix

package l4route

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func openTestLocation(t *testing.T) (string, *Location) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	loc, err := OpenLocation(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(loc.Close)
	return home, loc
}

func TestLocationConfirmationAndReplay(t *testing.T) {
	home, loc := openTestLocation(t)
	digest := strings.Repeat("a", 64)
	suggested := loc.View()
	if suggested.State != "suggested" || suggested.Label != "~/TEDA-Projects" || suggested.Ref == "" {
		t.Fatalf("initial suggestion = %+v", suggested)
	}
	assertMissing(t, filepath.Join(home, defaultName))
	assertMissing(t, filepath.Join(loc.Directory(), locationFile))

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := loc.Confirm(ctx, suggested.Ref, "", "request", digest); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled confirmation = %v", err)
	}
	if err := loc.Confirm(t.Context(), "", "", "request", digest); !errors.Is(err, ErrLocationRequired) {
		t.Fatalf("confirmation without reference = %v", err)
	}
	if err := loc.Confirm(t.Context(), "older", "valid", "request", digest); !errors.Is(err, ErrLocationConflict) {
		t.Fatalf("confirmation with stale reference = %v", err)
	}
	assertMissing(t, filepath.Join(home, defaultName))
	for _, name := range []string{".", "..", ".hidden", "ending.", " nested", "nested ", "a/b", `a\b`, "a:b", "a\n", "a\u202e", strings.Repeat("工", 41)} {
		if err := loc.Confirm(t.Context(), suggested.Ref, name, "request", digest); !errors.Is(err, ErrLocationName) {
			t.Errorf("invalid folder name %q = %v", name, err)
		}
	}

	unknown := t.TempDir()
	if err := os.Symlink(unknown, filepath.Join(home, "linked")); err != nil {
		t.Fatal(err)
	}
	if err := loc.Confirm(t.Context(), suggested.Ref, "linked", "request", digest); !errors.Is(err, ErrLocationConflict) {
		t.Fatalf("linked folder confirmation = %v", err)
	}
	if err := os.Mkdir(filepath.Join(home, defaultName), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := loc.Confirm(t.Context(), suggested.Ref, "", "request", digest); !errors.Is(err, ErrLocationConflict) {
		t.Fatalf("occupied suggestion confirmation = %v", err)
	}
	assertMissing(t, filepath.Join(home, defaultName, locationMarker))
	updated := loc.View()
	if updated.Label != "~/TEDA-Projects-2" || updated.Ref == suggested.Ref {
		t.Fatalf("updated suggestion = %+v", updated)
	}
	const folder = "个人 工程"
	if err := loc.Confirm(t.Context(), updated.Ref, folder, "request", digest); err != nil {
		t.Fatal(err)
	}
	assertMissing(t, filepath.Join(home, defaultName+"-2"))
	if got := loc.View(); got.State != "saved" || got.Label != "~/"+folder {
		t.Fatalf("saved location = %+v", got)
	}
	if err := loc.Confirm(t.Context(), updated.Ref, folder, "other-request", digest); !errors.Is(err, ErrLocationConflict) {
		t.Fatalf("reused location fields with different command = %v", err)
	}
	if err := loc.Confirm(t.Context(), updated.Ref, "other-folder", "request", digest); !errors.Is(err, ErrLocationConflict) {
		t.Fatalf("replayed command with different folder = %v", err)
	}
	if err := loc.Confirm(t.Context(), "", "", "request", strings.Repeat("b", 64)); !errors.Is(err, ErrLocationConflict) {
		t.Fatalf("replayed command with different digest = %v", err)
	}
	loc.Close()
	reopened, err := OpenLocation(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if err := reopened.Confirm(t.Context(), updated.Ref, folder, "request", digest); err != nil {
		t.Fatalf("replayed initial confirmation = %v", err)
	}
	if err := reopened.Confirm(t.Context(), "", "", "other-request", digest); err != nil {
		t.Fatalf("subsequent request required confirmation = %v", err)
	}
	root, err := reopened.OpenSavedRoot()
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if !strings.HasSuffix(root.Name(), "/"+folder) {
		t.Fatalf("saved root = %q", root.Name())
	}
}

func TestLocationDoesNotAdoptReplacement(t *testing.T) {
	home, loc := openTestLocation(t)
	if err := loc.Confirm(t.Context(), loc.View().Ref, "", "request", strings.Repeat("a", 64)); err != nil {
		t.Fatal(err)
	}
	loc.Close()
	path := filepath.Join(home, defaultName)
	moved := filepath.Join(home, "moved")
	if err := os.Rename(path, moved); err != nil {
		t.Fatal(err)
	}
	marker, err := os.ReadFile(filepath.Join(moved, locationMarker))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path, locationMarker), marker, 0o600); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenLocation(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if root, err := reopened.OpenSavedRoot(); err == nil || root != nil {
		t.Fatalf("received replacement root: %v, %v", root, err)
	}
}

func TestLocationRejectsCompetingWorkbench(t *testing.T) {
	home, owner := openTestLocation(t)
	ctx, cancel := context.WithTimeout(t.Context(), 80*time.Millisecond)
	defer cancel()
	if loc, err := OpenLocation(ctx); err == nil || loc != nil {
		t.Fatalf("received a competing workbench: %v, %v", loc, err)
	}
	assertMissing(t, filepath.Join(home, defaultName))
	if err := owner.Confirm(t.Context(), owner.View().Ref, "", "request", strings.Repeat("a", 64)); err != nil {
		t.Fatal(err)
	}
}

func assertMissing(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("%s: want missing path, got %v", path, err)
	}
}
