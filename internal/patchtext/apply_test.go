package patchtext

import (
	"bytes"
	"errors"
	"reflect"
	"sort"
	"testing"
)

func TestApplyFilesParityAcrossAddDeleteEmptySpacesCRLFAndModes(t *testing.T) {
	base := map[string]File{
		"stock.js":                      {Data: []byte("module.exports = (n) => \"ok\";\n"), Mode: 0o600},
		"keep.txt":                      {Data: []byte("unchanged\n"), Mode: 0o600},
		"del.txt":                       {Data: []byte("gone-no-eol"), Mode: 0o600},
		"del empty.txt":                 {Data: nil, Mode: 0o600},
		"dir with space/old exec.sh":    {Data: []byte("#!/bin/sh\necho old\n"), Mode: 0o755},
		"dir with space/promote me.sh":  {Data: []byte("#!/bin/sh\necho run\n"), Mode: 0o600},
		"dir with space/demote me.sh":   {Data: []byte("#!/bin/sh\necho plain\n"), Mode: 0o755},
		"dir with space/crlf file.txt":  {Data: []byte("a\r\nb\r\n"), Mode: 0o600},
		"dir with space/clear me.txt":   {Data: []byte("wipe\n"), Mode: 0o600},
		"dir with space/fill me.txt":    {Data: nil, Mode: 0o600},
		"dir with space/perm_tight.txt": {Data: []byte("same\n"), Mode: 0o644},
	}
	want := map[string]File{
		"stock.js":                            {Data: []byte("module.exports = (n) => (n < 5 ? \"low\" : \"ok\");\n"), Mode: 0o600},
		"keep.txt":                            {Data: []byte("unchanged\n"), Mode: 0o600},
		"add empty.txt":                       {Data: []byte{}, Mode: 0o644},
		"nested dir/sub dir/added no eol.txt": {Data: []byte("line1\nline2-no-eol"), Mode: 0o644},
		"nested dir/sub dir/new exec.sh":      {Data: []byte("#!/bin/sh\necho new\n"), Mode: 0o755},
		"nested dir/sub dir/empty exec.sh":    {Data: []byte{}, Mode: 0o755},
		"dir with space/promote me.sh":        {Data: []byte("#!/bin/sh\necho run\n"), Mode: 0o700},
		"dir with space/demote me.sh":         {Data: []byte("#!/bin/sh\necho plain\n"), Mode: 0o644},
		"dir with space/crlf file.txt":        {Data: []byte("a\r\nB\r\n"), Mode: 0o600},
		"dir with space/clear me.txt":         {Data: []byte{}, Mode: 0o600},
		"dir with space/fill me.txt":          {Data: []byte("filled-no-eol"), Mode: 0o600},
		"dir with space/perm_tight.txt":       {Data: []byte("same\n"), Mode: 0o644},
	}

	keys := map[string]struct{}{}
	for k := range base {
		keys[k] = struct{}{}
	}
	for k := range want {
		keys[k] = struct{}{}
	}
	sorted := make([]string, 0, len(keys))
	for k := range keys {
		sorted = append(sorted, k)
	}
	sort.Strings(sorted)

	var patch bytes.Buffer
	for _, k := range sorted {
		b, bOK := base[k]
		w, wOK := want[k]
		WriteEntry(&patch, Entry{
			Path:      k,
			HasOld:    bOK,
			Old:       b,
			HasNew:    wOK,
			New:       w,
			CheckMode: true,
		})
	}

	got, changed, err := ApplyFiles(base, patch.Bytes())
	if err != nil {
		t.Fatalf("ApplyFiles failed: %v\npatch:\n%s", err, patch.String())
	}
	if len(changed) == 0 {
		t.Fatal("expected non-empty changed paths")
	}
	// base 不得被修改。
	if !bytes.Equal(base["stock.js"].Data, []byte("module.exports = (n) => \"ok\";\n")) {
		t.Fatal("base map was mutated")
	}
	gotKeys := make([]string, 0, len(got))
	for k := range got {
		gotKeys = append(gotKeys, k)
	}
	wantKeys := make([]string, 0, len(want))
	for k := range want {
		wantKeys = append(wantKeys, k)
	}
	sort.Strings(gotKeys)
	sort.Strings(wantKeys)
	if !reflect.DeepEqual(gotKeys, wantKeys) {
		t.Fatalf("keys mismatch:\ngot:  %v\nwant: %v", gotKeys, wantKeys)
	}
	for k, w := range want {
		g := got[k]
		if !bytes.Equal(g.Data, w.Data) {
			t.Fatalf("%s bytes = %q, want %q", k, g.Data, w.Data)
		}
		if (g.Mode&0o100 != 0) != (w.Mode&0o100 != 0) {
			t.Fatalf("%s exec bit mismatch: got %04o want %04o", k, g.Mode, w.Mode)
		}
	}
}

func TestParseAndApplyRejectEscapeBinaryConflictAndMalformed(t *testing.T) {
	base := map[string]File{
		"main.go": {Data: []byte("package main\n\nfunc f() int { return 1 }\n"), Mode: 0o644},
	}

	cases := []struct {
		name  string
		patch string
		want  error
	}{
		{
			name:  "path_traversal",
			patch: "diff --git a/../escape.txt b/../escape.txt\nnew file mode 100644\n",
			want:  ErrPatchPathEscape,
		},
		{
			name:  "absolute_path",
			patch: "diff --git a//etc/passwd b//etc/passwd\nnew file mode 100644\n",
			want:  ErrPatchPathEscape,
		},
		{
			name:  "dot_git_metadata",
			patch: "diff --git a/.git/config b/.git/config\nnew file mode 100644\n",
			want:  ErrPatchPathEscape,
		},
		{
			name:  "backslash_path",
			patch: "diff --git \"a/sub\\\\escape.go\" \"b/sub\\\\escape.go\"\nnew file mode 100644\n",
			want:  ErrPatchPathEscape,
		},
		{
			name:  "binary_patch",
			patch: "diff --git a/bin.dat b/bin.dat\nBinary files a/bin.dat and b/bin.dat differ; see manifest (text patch unsupported)\n",
			want:  ErrBinaryPatch,
		},
		{
			name: "context_drift_conflict",
			patch: "diff --git a/main.go b/main.go\n--- a/main.go\n+++ b/main.go\n@@ -1,3 +1,3 @@\n package main\n \n-func f() int { return 999 }\n+func f() int { return 2 }\n",
			want: ErrPatchApplyConflict,
		},
		{
			name: "add_existing_file_conflict",
			patch: "diff --git a/main.go b/main.go\nnew file mode 100644\n--- /dev/null\n+++ b/main.go\n@@ -0,0 +1,1 @@\n+x\n",
			want: ErrPatchApplyConflict,
		},
		{
			name: "duplicate_entry",
			patch: "diff --git a/a.txt b/a.txt\nnew file mode 100644\ndiff --git a/a.txt b/a.txt\nnew file mode 100644\n",
			want: ErrInvalidPatch,
		},
		{
			name: "mismatched_minus_plus",
			patch: "diff --git a/main.go b/main.go\n--- a/main.go\n+++ b/other.go\n@@ -1,1 +1,1 @@\n-package main\n+package other\n",
			want: ErrPatchPathEscape,
		},
		{
			name: "rename_unsupported",
			patch: "diff --git a/main.go b/renamed.go\n--- a/main.go\n+++ b/renamed.go\n@@ -1,1 +1,1 @@\n-package main\n+package main\n",
			want: ErrInvalidPatch,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := ApplyFiles(base, []byte(tc.patch))
			if !errors.Is(err, tc.want) {
				t.Fatalf("%s: got err=%v, want %v", tc.name, err, tc.want)
			}
		})
	}
}
