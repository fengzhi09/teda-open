package patchtext

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

const liveM1PatchDigest = "f56ae97d3916d20bb3e46bc7fdad80deb92052d2e712f1a5fb629e12646136f6"

func TestDiffFilesMatchesLiveM1Evidence(t *testing.T) {
	base := map[string]string{
		"stock.js":  "module.exports = (n) => \"ok\";\n",
		"readme.md": "# demo\n",
	}
	cand := map[string]string{
		"stock.js":  "module.exports = (n) => (n < 5 ? \"low\" : \"ok\");\n",
		"readme.md": "# demo\n",
	}

	got, changed := DiffFiles(base, cand)
	if !reflect.DeepEqual(changed, []string{"stock.js"}) {
		t.Fatalf("changed = %v, want [stock.js]", changed)
	}
	if digest := Digest([]byte(got)); digest != liveM1PatchDigest {
		t.Fatalf("patch digest = %s, want %s\npatch:\n%s", digest, liveM1PatchDigest, got)
	}

	evidencePath := filepath.Join("..", "..", ".planning", ".tickets", "batch4", "verification", "live-m1", "change.patch")
	if raw, err := os.ReadFile(evidencePath); err == nil {
		if got != string(raw) {
			t.Fatalf("patch bytes differ from live-m1 evidence:\ngot:\n%q\nwant:\n%q", got, string(raw))
		}
	}
}

func TestDiffFilesRoundTripAndHunkValidity(t *testing.T) {
	manyLines := func(replaceIdx int, replacement string, trailingNL bool) string {
		lines := make([]string, 12)
		for i := range lines {
			lines[i] = fmt.Sprintf("line-%02d", i+1)
		}
		if replaceIdx >= 0 {
			lines[replaceIdx] = replacement
		}
		joined := strings.Join(lines, "\n")
		if trailingNL {
			joined += "\n"
		}
		return joined
	}

	tests := []struct {
		name        string
		base        map[string]string
		cand        map[string]string
		wantChanged []string
		wantSub     []string
		wantAbsent  []string
	}{
		{
			name:        "single_line_modify",
			base:        map[string]string{"a.txt": "old\n"},
			cand:        map[string]string{"a.txt": "new\n"},
			wantChanged: []string{"a.txt"},
			wantSub:     []string{"diff --git a/a.txt b/a.txt\n", "--- a/a.txt\n+++ b/a.txt\n", "@@ -1,1 +1,1 @@\n", "-old\n+new\n"},
		},
		{
			name:        "multiline_context_trimmed_to_3_lines",
			base:        map[string]string{"doc.txt": manyLines(-1, "", true)},
			cand:        map[string]string{"doc.txt": manyLines(5, "line-06-edited", true)},
			wantChanged: []string{"doc.txt"},
			wantSub:     []string{"@@ -3,7 +3,7 @@\n", " line-03\n line-04\n line-05\n-line-06\n+line-06-edited\n line-07\n line-08\n line-09\n"},
			wantAbsent:  []string{"line-02", "line-10"},
		},
		{
			name:        "add_new_file",
			base:        map[string]string{"keep.txt": "same\n"},
			cand:        map[string]string{"keep.txt": "same\n", "added.txt": "alpha\nbeta\n"},
			wantChanged: []string{"added.txt"},
			wantSub:     []string{"diff --git a/added.txt b/added.txt\nnew file mode 100644\n--- /dev/null\n+++ b/added.txt\n", "@@ -0,0 +1,2 @@\n", "+alpha\n+beta\n"},
		},
		{
			name:        "delete_existing_file",
			base:        map[string]string{"keep.txt": "same\n", "gone.txt": "bye\nworld\n"},
			cand:        map[string]string{"keep.txt": "same\n"},
			wantChanged: []string{"gone.txt"},
			wantSub:     []string{"diff --git a/gone.txt b/gone.txt\ndeleted file mode 100644\n--- a/gone.txt\n+++ /dev/null\n", "@@ -1,2 +0,0 @@\n", "-bye\n-world\n"},
		},
		{
			name:        "empty_to_nonempty_and_nonempty_to_empty",
			base:        map[string]string{"fill.txt": "", "clear.txt": "x\ny\n"},
			cand:        map[string]string{"fill.txt": "filled\n", "clear.txt": ""},
			wantChanged: []string{"clear.txt", "fill.txt"},
			wantSub:     []string{"@@ -1,2 +0,0 @@\n-x\n-y\n", "@@ -0,0 +1,1 @@\n+filled\n"},
		},
		{
			name:        "add_and_delete_empty_files",
			base:        map[string]string{"del_empty.txt": ""},
			cand:        map[string]string{"add_empty.txt": ""},
			wantChanged: []string{"add_empty.txt", "del_empty.txt"},
			wantSub:     []string{"diff --git a/add_empty.txt b/add_empty.txt\nnew file mode 100644\n", "diff --git a/del_empty.txt b/del_empty.txt\ndeleted file mode 100644\n"},
			wantAbsent:  []string{"@@", "--- ", "+++ "},
		},
		{
			name:        "add_missing_trailing_newline",
			base:        map[string]string{"nl.txt": "first\nlast"},
			cand:        map[string]string{"nl.txt": "first\nlast\n"},
			wantChanged: []string{"nl.txt"},
			wantSub:     []string{"@@ -1,2 +1,2 @@\n", " first\n-last\n\\ No newline at end of file\n+last\n"},
		},
		{
			name:        "remove_trailing_newline",
			base:        map[string]string{"nl.txt": "first\nlast\n"},
			cand:        map[string]string{"nl.txt": "first\nlast"},
			wantChanged: []string{"nl.txt"},
			wantSub:     []string{"@@ -1,2 +1,2 @@\n", " first\n-last\n+last\n\\ No newline at end of file\n"},
		},
		{
			name:        "both_sides_no_trailing_newline_and_preserved_tail",
			base:        map[string]string{"tail.txt": "a\nb\nc"},
			cand:        map[string]string{"tail.txt": "A\nb\nc"},
			wantChanged: []string{"tail.txt"},
			wantSub:     []string{"@@ -1,3 +1,3 @@\n-a\n+A\n b\n c\n\\ No newline at end of file\n"},
		},
		{
			name:        "no_trailing_newline_outside_3_line_context_not_marked",
			base:        map[string]string{"long.txt": manyLines(-1, "", false)},
			cand:        map[string]string{"long.txt": manyLines(0, "line-01-edit", false)},
			wantChanged: []string{"long.txt"},
			wantSub:     []string{"@@ -1,4 +1,4 @@\n-line-01\n+line-01-edit\n line-02\n line-03\n line-04\n"},
			wantAbsent:  []string{"No newline at end of file"},
		},
		{
			name:        "insert_middle_line_and_delete_middle_line",
			base:        map[string]string{"ins.txt": "1\n2\n", "del.txt": "1\n2\n3\n"},
			cand:        map[string]string{"ins.txt": "1\nX\n2\n", "del.txt": "1\n3\n"},
			wantChanged: []string{"del.txt", "ins.txt"},
			wantSub:     []string{"@@ -1,3 +1,2 @@\n 1\n-2\n 3\n", "@@ -1,2 +1,3 @@\n 1\n+X\n 2\n"},
		},
		{
			name:        "crlf_preserved",
			base:        map[string]string{"win.txt": "a\r\nb\r\n"},
			cand:        map[string]string{"win.txt": "a\r\nB\r\n"},
			wantChanged: []string{"win.txt"},
			wantSub:     []string{"@@ -1,2 +1,2 @@\n a\r\n-b\r\n+B\r\n"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			patch, changed := DiffFiles(tc.base, tc.cand)
			if !reflect.DeepEqual(changed, tc.wantChanged) {
				t.Fatalf("changed = %v, want %v", changed, tc.wantChanged)
			}
			for _, sub := range tc.wantSub {
				if !strings.Contains(patch, sub) {
					t.Errorf("patch missing %q\npatch:\n%s", sub, patch)
				}
			}
			for _, bad := range tc.wantAbsent {
				if strings.Contains(patch, bad) {
					t.Errorf("patch unexpectedly contains %q\npatch:\n%s", bad, patch)
				}
			}
			rebuilt, err := applyStrictUnifiedPatch(tc.base, patch)
			if err != nil {
				t.Fatalf("generated patch failed strict unified apply: %v\npatch:\n%s", err, patch)
			}
			if !reflect.DeepEqual(rebuilt, tc.cand) {
				t.Fatalf("applied patch result mismatch:\ngot:  %#v\nwant: %#v\npatch:\n%s", rebuilt, tc.cand, patch)
			}
		})
	}
}

func TestWriteEntryBinaryAndModeBoundaries(t *testing.T) {
	t.Run("mode_only_change", func(t *testing.T) {
		var buf bytes.Buffer
		isBin := WriteEntry(&buf, Entry{
			Path:        "script.sh",
			HasOld:      true,
			Old:         File{Mode: 0o600},
			HasNew:      true,
			New:         File{Mode: 0o755},
			CheckMode:   true,
			ContentSame: true,
		})
		if isBin {
			t.Fatal("mode-only change must not be marked binary")
		}
		want := "diff --git a/script.sh b/script.sh\nold mode 100644\nnew mode 100755\n"
		if buf.String() != want {
			t.Fatalf("got %q, want %q", buf.String(), want)
		}
	})

	t.Run("mode_and_content_change", func(t *testing.T) {
		var buf bytes.Buffer
		isBin := WriteEntry(&buf, Entry{
			Path:      "script.sh",
			HasOld:    true,
			Old:       File{Data: []byte("echo old\n"), Mode: 0o600},
			HasNew:    true,
			New:       File{Data: []byte("echo new\n"), Mode: 0o755},
			CheckMode: true,
		})
		if isBin {
			t.Fatal("text script must not be marked binary")
		}
		want := "diff --git a/script.sh b/script.sh\nold mode 100644\nnew mode 100755\n--- a/script.sh\n+++ b/script.sh\n@@ -1,1 +1,1 @@\n-echo old\n+echo new\n"
		if buf.String() != want {
			t.Fatalf("got %q, want %q", buf.String(), want)
		}
	})

	t.Run("conservative_mode_handling", func(t *testing.T) {
		// 仅非执行权限位变化（0644 -> 0600）在 Git 模式下同属 100644，不输出无效 mode 头。
		var buf bytes.Buffer
		WriteEntry(&buf, Entry{
			Path:        "doc.txt",
			HasOld:      true,
			Old:         File{Mode: 0o644},
			HasNew:      true,
			New:         File{Mode: 0o600},
			CheckMode:   true,
			ContentSame: true,
		})
		if buf.Len() != 0 {
			t.Fatalf("non-exec mode-only change must emit nothing, got %q", buf.String())
		}

		// 仅 other 执行位（0641）属主不可执行，保守视为 100644；setuid 特殊位（4755）剥离为 100755。
		buf.Reset()
		WriteEntry(&buf, Entry{
			Path:   "other_exec.txt",
			HasNew: true,
			New:    File{Data: []byte("x\n"), Mode: 0o641},
		})
		if !strings.Contains(buf.String(), "new file mode 100644\n") {
			t.Fatalf("0641 must normalize conservatively to 100644, got:\n%s", buf.String())
		}

		buf.Reset()
		WriteEntry(&buf, Entry{
			Path:   "suid.sh",
			HasNew: true,
			New:    File{Data: []byte("#!/bin/sh\n"), Mode: 0o4755},
		})
		if !strings.Contains(buf.String(), "new file mode 100755\n") {
			t.Fatalf("4755 must strip special bits to 100755, got:\n%s", buf.String())
		}

		buf.Reset()
		WriteEntry(&buf, Entry{
			Path:   "old_exec.sh",
			HasOld: true,
			Old:    File{Data: []byte("#!/bin/sh\n"), Mode: 0o700},
		})
		if !strings.Contains(buf.String(), "deleted file mode 100755\n") {
			t.Fatalf("0700 delete must emit deleted file mode 100755, got:\n%s", buf.String())
		}
	})

	t.Run("binary_content_change", func(t *testing.T) {
		var buf bytes.Buffer
		isBin := WriteEntry(&buf, Entry{
			Path:   "blob.bin",
			HasOld: true,
			Old:    File{Data: []byte{0x00, 0x01}},
			HasNew: true,
			New:    File{Data: []byte{0x00, 0x02}},
		})
		if !isBin {
			t.Fatal("expected binary flag true")
		}
		want := "diff --git a/blob.bin b/blob.bin\nBinary files a/blob.bin and b/blob.bin differ; see manifest (text patch unsupported)\n"
		if buf.String() != want {
			t.Fatalf("got %q, want %q", buf.String(), want)
		}
	})

	t.Run("binary_add_and_delete", func(t *testing.T) {
		var buf bytes.Buffer
		if !WriteEntry(&buf, Entry{Path: "add.bin", HasNew: true, New: File{Data: []byte{0x00, 0x01}}}) {
			t.Fatal("expected binary flag true on add")
		}
		wantAdd := "diff --git a/add.bin b/add.bin\nnew file mode 100644\nBinary files /dev/null and b/add.bin differ; see manifest (text patch unsupported)\n"
		if buf.String() != wantAdd {
			t.Fatalf("got %q, want %q", buf.String(), wantAdd)
		}
		buf.Reset()
		if !WriteEntry(&buf, Entry{Path: "del.bin", HasOld: true, Old: File{Data: []byte{0x00, 0x02}, Mode: 0o755}}) {
			t.Fatal("expected binary flag true on delete")
		}
		wantDel := "diff --git a/del.bin b/del.bin\ndeleted file mode 100755\nBinary files a/del.bin and /dev/null differ; see manifest (text patch unsupported)\n"
		if buf.String() != wantDel {
			t.Fatalf("got %q, want %q", buf.String(), wantDel)
		}
	})

	t.Run("unchanged_entry_emits_nothing", func(t *testing.T) {
		var buf bytes.Buffer
		WriteEntry(&buf, Entry{
			Path:      "same.txt",
			HasOld:    true,
			Old:       File{Data: []byte("same\n"), Mode: 0o600},
			HasNew:    true,
			New:       File{Data: []byte("same\n"), Mode: 0o600},
			CheckMode: true,
		})
		if buf.Len() != 0 {
			t.Fatalf("expected empty output for unchanged entry, got %q", buf.String())
		}
	})
}

var hunkHeaderRE = regexp.MustCompile(`^@@ -(\d+),(\d+) \+(\d+),(\d+) @@$`)

// applyStrictUnifiedPatch 严格解析 diff --git 文本补丁并验证 git 扩展头、每个 hunk 行数与上下文，
// 将补丁应用到 base 副本返回结果映射，证明输出补丁结构完整且可精确还原。
func applyStrictUnifiedPatch(base map[string]string, patch string) (map[string]string, error) {
	out := make(map[string]string, len(base))
	for k, v := range base {
		out[k] = v
	}
	if patch == "" {
		return out, nil
	}
	if !strings.HasSuffix(patch, "\n") {
		return nil, fmt.Errorf("patch must end with newline")
	}
	rawLines := strings.Split(strings.TrimSuffix(patch, "\n"), "\n")
	i := 0
	for i < len(rawLines) {
		line := rawLines[i]
		if !strings.HasPrefix(line, "diff --git ") {
			return nil, fmt.Errorf("line %d: expected diff --git header, got %q", i+1, line)
		}
		parts := strings.SplitN(strings.TrimPrefix(line, "diff --git "), " ", 2)
		if len(parts) != 2 || !strings.HasPrefix(parts[0], "a/") || !strings.HasPrefix(parts[1], "b/") {
			return nil, fmt.Errorf("line %d: malformed diff header %q", i+1, line)
		}
		p := strings.TrimPrefix(parts[0], "a/")
		if strings.TrimPrefix(parts[1], "b/") != p {
			return nil, fmt.Errorf("line %d: path mismatch %q", i+1, line)
		}
		i++

		isAdd := false
		isDel := false
		if i < len(rawLines) && strings.HasPrefix(rawLines[i], "new file mode ") {
			mode := strings.TrimPrefix(rawLines[i], "new file mode ")
			if mode != "100644" && mode != "100755" {
				return nil, fmt.Errorf("file %s: invalid new file mode %q", p, mode)
			}
			isAdd = true
			i++
		} else if i < len(rawLines) && strings.HasPrefix(rawLines[i], "deleted file mode ") {
			mode := strings.TrimPrefix(rawLines[i], "deleted file mode ")
			if mode != "100644" && mode != "100755" {
				return nil, fmt.Errorf("file %s: invalid deleted file mode %q", p, mode)
			}
			isDel = true
			i++
		}

		if isAdd {
			if _, exists := out[p]; exists {
				return nil, fmt.Errorf("file %s: add target already exists", p)
			}
		} else {
			if _, exists := out[p]; !exists {
				return nil, fmt.Errorf("file %s: base file missing", p)
			}
		}

		// 空文件增删无 ---/+++ 与 hunk 行
		if i >= len(rawLines) || strings.HasPrefix(rawLines[i], "diff --git ") {
			if isAdd {
				out[p] = ""
			} else if isDel {
				if out[p] != "" {
					return nil, fmt.Errorf("file %s: deleted empty entry on non-empty base", p)
				}
				delete(out, p)
			} else {
				return nil, fmt.Errorf("file %s: modify diff missing headers/hunk", p)
			}
			continue
		}

		if i+1 >= len(rawLines) || !strings.HasPrefix(rawLines[i], "--- ") || !strings.HasPrefix(rawLines[i+1], "+++ ") {
			return nil, fmt.Errorf("file %s: missing --- / +++ headers", p)
		}
		oldHdr := strings.TrimPrefix(rawLines[i], "--- ")
		newHdr := strings.TrimPrefix(rawLines[i+1], "+++ ")
		i += 2

		if isAdd && oldHdr != "/dev/null" {
			return nil, fmt.Errorf("file %s: add entry must have --- /dev/null, got %q", p, oldHdr)
		}
		if !isAdd && oldHdr == "/dev/null" {
			return nil, fmt.Errorf("file %s: --- /dev/null requires new file mode header", p)
		}
		if isDel && newHdr != "/dev/null" {
			return nil, fmt.Errorf("file %s: delete entry must have +++ /dev/null, got %q", p, newHdr)
		}
		if !isDel && newHdr == "/dev/null" {
			return nil, fmt.Errorf("file %s: +++ /dev/null requires deleted file mode header", p)
		}

		if i >= len(rawLines) || strings.HasPrefix(rawLines[i], "diff --git ") {
			return nil, fmt.Errorf("file %s: --- / +++ present without hunk", p)
		}

		m := hunkHeaderRE.FindStringSubmatch(rawLines[i])
		if m == nil {
			return nil, fmt.Errorf("file %s: invalid hunk header %q", p, rawLines[i])
		}
		oldStart, _ := strconv.Atoi(m[1])
		oldCount, _ := strconv.Atoi(m[2])
		newStart, _ := strconv.Atoi(m[3])
		newCount, _ := strconv.Atoi(m[4])
		i++

		var oldHunk, newHunk []string
		for i < len(rawLines) && !strings.HasPrefix(rawLines[i], "diff --git ") {
			hLine := rawLines[i]
			if len(hLine) == 0 {
				return nil, fmt.Errorf("file %s: empty hunk line without prefix", p)
			}
			op := hLine[0]
			body := hLine[1:] + "\n"
			i++
			noNL := false
			if i < len(rawLines) && rawLines[i] == `\ No newline at end of file` {
				noNL = true
				body = strings.TrimSuffix(body, "\n")
				i++
			}
			switch op {
			case ' ':
				oldHunk = append(oldHunk, body)
				newHunk = append(newHunk, body)
			case '-':
				oldHunk = append(oldHunk, body)
			case '+':
				newHunk = append(newHunk, body)
			default:
				return nil, fmt.Errorf("file %s: unexpected hunk prefix %q (noNL=%t)", p, op, noNL)
			}
		}
		if len(oldHunk) != oldCount || len(newHunk) != newCount {
			return nil, fmt.Errorf("file %s: hunk line counts mismatch: header -%d,%d +%d,%d got old=%d new=%d",
				p, oldStart, oldCount, newStart, newCount, len(oldHunk), len(newHunk))
		}

		origLines := splitLinesKeepNewline([]byte(out[p]))
		var prefixLines, suffixLines []string
		if oldCount == 0 {
			if oldStart != 0 || len(origLines) != 0 {
				return nil, fmt.Errorf("file %s: zero oldCount requires oldStart=0 and empty base, got start=%d len=%d", p, oldStart, len(origLines))
			}
		} else {
			idx := oldStart - 1
			if idx < 0 || idx+oldCount > len(origLines) {
				return nil, fmt.Errorf("file %s: hunk range [%d:%d] out of base len %d", p, idx, idx+oldCount, len(origLines))
			}
			if !reflect.DeepEqual(origLines[idx:idx+oldCount], oldHunk) {
				return nil, fmt.Errorf("file %s: base lines mismatch at hunk:\ngot:  %#v\nwant: %#v", p, origLines[idx:idx+oldCount], oldHunk)
			}
			prefixLines = origLines[:idx]
			suffixLines = origLines[idx+oldCount:]
		}
		if newCount == 0 && newStart != 0 {
			return nil, fmt.Errorf("file %s: zero newCount requires newStart=0, got %d", p, newStart)
		}
		resultLines := make([]string, 0, len(prefixLines)+len(newHunk)+len(suffixLines))
		resultLines = append(resultLines, prefixLines...)
		resultLines = append(resultLines, newHunk...)
		resultLines = append(resultLines, suffixLines...)
		if isDel {
			if len(resultLines) != 0 {
				return nil, fmt.Errorf("file %s: deleted file still has %d lines", p, len(resultLines))
			}
			delete(out, p)
		} else {
			out[p] = strings.Join(resultLines, "")
		}
	}
	return out, nil
}
