package patchtext

import (
	"bytes"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"testing"
)

type treeFileSpec struct {
	Data []byte
	Mode fs.FileMode
}

func writeSynthTree(t *testing.T, root string, files map[string]treeFileSpec) {
	t.Helper()
	for rel, spec := range files {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		mode := spec.Mode
		if mode == 0 {
			mode = 0o600
		}
		if err := os.WriteFile(p, spec.Data, mode); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
		if err := os.Chmod(p, mode); err != nil {
			t.Fatalf("chmod %s: %v", rel, err)
		}
	}
}

func collectWorkTree(t *testing.T, root string) map[string]treeFileSpec {
	t.Helper()
	got := make(map[string]treeFileSpec)
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == root {
			return nil
		}
		if d.IsDir() && d.Name() == ".git" {
			return filepath.SkipDir
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		got[filepath.ToSlash(rel)] = treeFileSpec{
			Data: data,
			Mode: info.Mode().Perm(),
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	return got
}

func assertNoDevNull(t *testing.T, root string) {
	t.Helper()
	for _, rel := range []string{"dev/null", "dev"} {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if _, err := os.Lstat(p); !os.IsNotExist(err) {
			t.Fatalf("git apply polluted work tree with %s (lstat err=%v)", rel, err)
		}
	}
}

func runRealGitApply(t *testing.T, base map[string]treeFileSpec, patch string, initGit bool, extraArgs ...string) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Fatalf("git binary required for real git apply regression: %v", err)
	}
	work := t.TempDir()
	writeSynthTree(t, work, base)
	if initGit {
		if out, err := exec.Command("git", "init", "-q", work).CombinedOutput(); err != nil {
			t.Fatalf("git init: %v\n%s", err, out)
		}
	}
	patchFile := filepath.Join(t.TempDir(), "change.patch")
	if err := os.WriteFile(patchFile, []byte(patch), 0o600); err != nil {
		t.Fatalf("write patch: %v", err)
	}

	checkArgs := append([]string{"apply", "--check"}, extraArgs...)
	checkArgs = append(checkArgs, patchFile)
	check := exec.Command("git", checkArgs...)
	check.Dir = work
	if out, err := check.CombinedOutput(); err != nil {
		t.Fatalf("git %v failed: %v\n%s\npatch:\n%s", checkArgs, err, out, patch)
	}

	applyArgs := append([]string{"apply"}, extraArgs...)
	applyArgs = append(applyArgs, patchFile)
	apply := exec.Command("git", applyArgs...)
	apply.Dir = work
	if out, err := apply.CombinedOutput(); err != nil {
		t.Fatalf("git %v failed: %v\n%s\npatch:\n%s", applyArgs, err, out, patch)
	}
	return work
}

func stringMapToTree(m map[string]string) map[string]treeFileSpec {
	out := make(map[string]treeFileSpec, len(m))
	for k, v := range m {
		out[k] = treeFileSpec{Data: []byte(v), Mode: 0o600}
	}
	return out
}

func assertTreeMatches(t *testing.T, work string, want map[string]treeFileSpec, deleted []string, checkExec bool) {
	t.Helper()
	assertNoDevNull(t, work)
	for _, rel := range deleted {
		p := filepath.Join(work, filepath.FromSlash(rel))
		if _, err := os.Lstat(p); !os.IsNotExist(err) {
			t.Fatalf("deleted path %q still exists (lstat err=%v)", rel, err)
		}
	}
	got := collectWorkTree(t, work)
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
		t.Fatalf("file tree mismatch:\ngot:  %v\nwant: %v", gotKeys, wantKeys)
	}
	for rel, w := range want {
		g := got[rel]
		if !bytes.Equal(g.Data, w.Data) {
			t.Fatalf("file %q bytes mismatch:\ngot:  %q\nwant: %q", rel, g.Data, w.Data)
		}
		if checkExec {
			wantExec := w.Mode&0o100 != 0
			gotExec := g.Mode&0o100 != 0
			if gotExec != wantExec {
				t.Fatalf("file %q exec bit mismatch: got mode %04o (exec=%t), want exec=%t", rel, g.Mode, gotExec, wantExec)
			}
		}
	}
}

func TestGitApplyAddDeleteEmptySpacesAndNoEOF(t *testing.T) {
	cases := []struct {
		name    string
		base    map[string]string
		cand    map[string]string
		deleted []string
	}{
		{
			name: "add_single_file_with_and_without_eof_newline",
			base: map[string]string{},
			cand: map[string]string{
				"add.txt":    "new1\nnew2\n",
				"no_eol.txt": "single-line-no-eol",
			},
		},
		{
			name: "delete_single_file_no_stray_dev_null",
			base: map[string]string{
				"del.txt":        "x\ny\n",
				"del_no_eol.txt": "gone-no-eol",
			},
			cand:    map[string]string{},
			deleted: []string{"del.txt", "del_no_eol.txt"},
		},
		{
			name: "empty_files_add_delete_fill_clear",
			base: map[string]string{
				"del_empty.txt": "",
				"fill.txt":      "",
				"clear.txt":     "line1\nline2\n",
				"clear_noe.txt": "only-no-eol",
				"keep.txt":      "stay\n",
			},
			cand: map[string]string{
				"add_empty.txt": "",
				"fill.txt":      "filled-no-eol",
				"clear.txt":     "",
				"clear_noe.txt": "",
				"keep.txt":      "stay\n",
			},
			deleted: []string{"del_empty.txt"},
		},
		{
			name: "nested_dirs_spaces_quotes_and_confusing_paths",
			base: map[string]string{
				"dir with space/keep file.txt":    "unchanged\n",
				"dir with space/modify me.txt":    "old line\nno eol tail",
				"dir with space/remove me.txt":    "remove-content\n",
				"dir with space/empty remove.txt": "",
				"foo b/bar baz.txt":               "before\n",
				`dir with space/quote "name".txt`: "q1\n",
				"中文 目录/待删 文件.txt":                 "再见",
			},
			cand: map[string]string{
				"dir with space/keep file.txt":        "unchanged\n",
				"dir with space/modify me.txt":        "new line\nno eol tail\n",
				"dir with space/sub dir/added.txt":    "hello\r\nworld",
				"dir with space/sub dir/empty add.md": "",
				"foo b/bar baz.txt":                   "after\n",
				`dir with space/quote "name".txt`:     "q2",
				"中文 目录/新建 子目录/说明 文件.txt":              "第一行\n第二行",
			},
			deleted: []string{
				"dir with space/remove me.txt",
				"dir with space/empty remove.txt",
				"中文 目录/待删 文件.txt",
			},
		},
		{
			name: "crlf_and_mixed_modify_add_delete",
			base: map[string]string{
				"crlf.txt":  "a\r\nb\r\nc\r\n",
				"tail.txt":  "head\ntail",
				"gone/a.js": "console.log(1);\n",
				"stock.js":  "module.exports = (n) => \"ok\";\n",
			},
			cand: map[string]string{
				"crlf.txt":    "a\r\nB\r\nc\r\n",
				"tail.txt":    "head\nTAIL",
				"added/b.js":  "console.log(2);",
				"added/empty": "",
				"stock.js":    "module.exports = (n) => (n < 5 ? \"low\" : \"ok\");\n",
			},
			deleted: []string{"gone/a.js"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			patch, _ := DiffFiles(tc.base, tc.cand)
			baseTree := stringMapToTree(tc.base)
			wantTree := stringMapToTree(tc.cand)

			// 分别覆盖 git 仓库（-p1 与默认）以及无 .git 目录，验证真实 git apply 均能消费。
			workGitP1 := runRealGitApply(t, baseTree, patch, true, "-p1")
			assertTreeMatches(t, workGitP1, wantTree, tc.deleted, false)

			workGitDefault := runRealGitApply(t, baseTree, patch, true)
			assertTreeMatches(t, workGitDefault, wantTree, tc.deleted, false)

			workNoGit := runRealGitApply(t, baseTree, patch, false, "-p1")
			assertTreeMatches(t, workNoGit, wantTree, tc.deleted, false)
		})
	}
}

func TestGitApplyExecutableAndConservativeModes(t *testing.T) {
	base := map[string]treeFileSpec{
		"bin/old exec.sh":     {Data: []byte("#!/bin/sh\necho bye\n"), Mode: 0o755},
		"bin/promote.sh":      {Data: []byte("#!/bin/sh\necho run\n"), Mode: 0o600},
		"bin/demote.sh":       {Data: []byte("#!/bin/sh\necho plain\n"), Mode: 0o755},
		"bin/edit_exec.sh":    {Data: []byte("echo v1"), Mode: 0o600},
		"docs/perm_only.txt":  {Data: []byte("same\n"), Mode: 0o644},
		"docs/keep_plain.txt": {Data: []byte("keep\n"), Mode: 0o600},
	}
	entries := []Entry{
		{
			Path:   "bin/add exec.sh",
			HasNew: true,
			New:    File{Data: []byte("#!/bin/sh\necho hi\n"), Mode: 0o755},
		},
		{
			Path:   "bin/add empty exec.sh",
			HasNew: true,
			New:    File{Data: nil, Mode: 0o700},
		},
		{
			Path:   "bin/conservative_other_exec.txt",
			HasNew: true,
			New:    File{Data: []byte("no owner exec\n"), Mode: 0o641},
		},
		{
			Path:   "bin/old exec.sh",
			HasOld: true,
			Old:    File{Data: base["bin/old exec.sh"].Data, Mode: 0o755},
		},
		{
			Path:        "bin/promote.sh",
			HasOld:      true,
			Old:         File{Data: base["bin/promote.sh"].Data, Mode: 0o600},
			HasNew:      true,
			New:         File{Data: base["bin/promote.sh"].Data, Mode: 0o755},
			CheckMode:   true,
			ContentSame: true,
		},
		{
			Path:        "bin/demote.sh",
			HasOld:      true,
			Old:         File{Data: base["bin/demote.sh"].Data, Mode: 0o755},
			HasNew:      true,
			New:         File{Data: base["bin/demote.sh"].Data, Mode: 0o644},
			CheckMode:   true,
			ContentSame: true,
		},
		{
			Path:      "bin/edit_exec.sh",
			HasOld:    true,
			Old:       File{Data: base["bin/edit_exec.sh"].Data, Mode: 0o600},
			HasNew:    true,
			New:       File{Data: []byte("echo v2"), Mode: 0o700},
			CheckMode: true,
		},
		{
			Path:        "docs/perm_only.txt",
			HasOld:      true,
			Old:         File{Data: base["docs/perm_only.txt"].Data, Mode: 0o644},
			HasNew:      true,
			New:         File{Data: base["docs/perm_only.txt"].Data, Mode: 0o600},
			CheckMode:   true,
			ContentSame: true,
		},
	}

	var buf bytes.Buffer
	for _, e := range entries {
		if WriteEntry(&buf, e) {
			t.Fatalf("unexpected binary mark on %s", e.Path)
		}
	}
	patch := buf.String()

	want := map[string]treeFileSpec{
		"bin/add exec.sh":                 {Data: []byte("#!/bin/sh\necho hi\n"), Mode: 0o755},
		"bin/add empty exec.sh":           {Data: []byte{}, Mode: 0o755},
		"bin/conservative_other_exec.txt": {Data: []byte("no owner exec\n"), Mode: 0o644},
		"bin/promote.sh":                  {Data: []byte("#!/bin/sh\necho run\n"), Mode: 0o755},
		"bin/demote.sh":                   {Data: []byte("#!/bin/sh\necho plain\n"), Mode: 0o644},
		"bin/edit_exec.sh":                {Data: []byte("echo v2"), Mode: 0o755},
		"docs/perm_only.txt":              {Data: []byte("same\n"), Mode: 0o644},
		"docs/keep_plain.txt":             {Data: []byte("keep\n"), Mode: 0o600},
	}

	work := runRealGitApply(t, base, patch, true, "-p1")
	assertTreeMatches(t, work, want, []string{"bin/old exec.sh"}, true)
}

func TestGitApplyPreservesExistingModifyDigest(t *testing.T) {
	base := map[string]string{
		"stock.js":  "module.exports = (n) => \"ok\";\n",
		"readme.md": "# demo\n",
	}
	cand := map[string]string{
		"stock.js":  "module.exports = (n) => (n < 5 ? \"low\" : \"ok\");\n",
		"readme.md": "# demo\n",
	}
	patch, _ := DiffFiles(base, cand)
	if got := Digest([]byte(patch)); got != liveM1PatchDigest {
		t.Fatalf("existing modify patch digest drifted: got %s, want %s\npatch:\n%s", got, liveM1PatchDigest, patch)
	}
	work := runRealGitApply(t, stringMapToTree(base), patch, true, "-p1")
	assertTreeMatches(t, work, stringMapToTree(cand), nil, false)
}
