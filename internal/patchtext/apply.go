package patchtext

import (
	"bytes"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

var (
	// ErrInvalidPatch 表示补丁文本格式损坏、包含不支持的扩展头或结构非法。
	ErrInvalidPatch = errors.New("patchtext: invalid patch format")
	// ErrBinaryPatch 表示补丁包含二进制差异，文本补丁应用器拒绝伪造或跳过。
	ErrBinaryPatch = errors.New("patchtext: binary patch unsupported")
	// ErrPatchPathEscape 表示补丁目标路径试图逃逸目标工程、含绝对路径、反斜杠或 .git 元数据。
	ErrPatchPathEscape = errors.New("patchtext: unsafe or escaping patch path")
	// ErrPatchApplyConflict 表示基线内容或权限与补丁上下文不匹配，拒绝模糊应用。
	ErrPatchApplyConflict = errors.New("patchtext: patch does not match baseline")
)

const noNewlineMarker = `\ No newline at end of file`

// HunkLine 是 unified diff hunk 中的单行记录。
type HunkLine struct {
	Kind      byte   // ' ', '-', '+'
	Text      string // 含尾部 '\n'（除非 NoNewline 为 true）
	NoNewline bool
}

// Hunk 是单个 unified diff 块。
type Hunk struct {
	OldStart int
	OldCount int
	NewStart int
	NewCount int
	Lines    []HunkLine
}

// FilePatch 描述单个文件的严格解析后补丁操作。
type FilePatch struct {
	Path        string
	IsAdd       bool
	IsDelete    bool
	ModeChanged bool
	OldMode     uint32
	NewMode     uint32
	Hunks       []Hunk
}

// ValidateRelPath 校验补丁路径是否为安全的工程内部 POSIX 相对路径。
// 拒绝空路径、NUL、反斜杠、前导/尾部斜杠、.、.. 及任何 .git 元数据段。
func ValidateRelPath(rel string) error {
	if rel == "" || strings.HasPrefix(rel, "/") || strings.HasSuffix(rel, "/") {
		return fmt.Errorf("%w: %q", ErrPatchPathEscape, rel)
	}
	if strings.IndexByte(rel, 0) >= 0 || strings.IndexByte(rel, '\\') >= 0 {
		return fmt.Errorf("%w: %q", ErrPatchPathEscape, rel)
	}
	parts := strings.Split(rel, "/")
	for _, seg := range parts {
		if seg == "" || seg == "." || seg == ".." || strings.EqualFold(seg, ".git") {
			return fmt.Errorf("%w: %q", ErrPatchPathEscape, rel)
		}
	}
	return nil
}

// Parse 严格解析 Git unified diff 文本，拒绝二进制补丁、越界路径、重复目标与畸形 hunk。
func Parse(patch []byte) ([]FilePatch, error) {
	if len(patch) == 0 {
		return nil, nil
	}
	rawLines := splitPatchLines(patch)
	var (
		out  []FilePatch
		seen = make(map[string]struct{})
		i    = 0
	)
	for i < len(rawLines) {
		line := trimLineLF(rawLines[i])
		if !strings.HasPrefix(line, "diff --git ") {
			return nil, fmt.Errorf("%w: expected diff --git header at line %d", ErrInvalidPatch, i+1)
		}
		rel, err := parseDiffGitHeader(line[len("diff --git "):])
		if err != nil {
			return nil, err
		}
		if _, dup := seen[rel]; dup {
			return nil, fmt.Errorf("%w: duplicate patch entry for %q", ErrInvalidPatch, rel)
		}
		seen[rel] = struct{}{}
		i++

		fp := FilePatch{Path: rel}
		var (
			sawOldMode  bool
			sawNewMode  bool
			sawMinusHdr bool
		)
		for i < len(rawLines) {
			hdr := trimLineLF(rawLines[i])
			if strings.HasPrefix(hdr, "diff --git ") {
				break
			}
			switch {
			case strings.HasPrefix(hdr, "new file mode "):
				if fp.IsAdd || fp.IsDelete || sawOldMode || sawNewMode {
					return nil, fmt.Errorf("%w: conflicting mode header for %q", ErrInvalidPatch, rel)
				}
				m, err := parseGitMode(hdr[len("new file mode "):])
				if err != nil {
					return nil, err
				}
				fp.IsAdd = true
				fp.NewMode = m
				i++
			case strings.HasPrefix(hdr, "deleted file mode "):
				if fp.IsAdd || fp.IsDelete || sawOldMode || sawNewMode {
					return nil, fmt.Errorf("%w: conflicting mode header for %q", ErrInvalidPatch, rel)
				}
				m, err := parseGitMode(hdr[len("deleted file mode "):])
				if err != nil {
					return nil, err
				}
				fp.IsDelete = true
				fp.OldMode = m
				i++
			case strings.HasPrefix(hdr, "old mode "):
				if fp.IsAdd || fp.IsDelete || sawOldMode {
					return nil, fmt.Errorf("%w: conflicting old mode header for %q", ErrInvalidPatch, rel)
				}
				m, err := parseGitMode(hdr[len("old mode "):])
				if err != nil {
					return nil, err
				}
				fp.OldMode = m
				sawOldMode = true
				i++
			case strings.HasPrefix(hdr, "new mode "):
				if fp.IsAdd || fp.IsDelete || sawNewMode {
					return nil, fmt.Errorf("%w: conflicting new mode header for %q", ErrInvalidPatch, rel)
				}
				m, err := parseGitMode(hdr[len("new mode "):])
				if err != nil {
					return nil, err
				}
				fp.NewMode = m
				sawNewMode = true
				i++
			case strings.HasPrefix(hdr, "Binary files "), hdr == "GIT binary patch":
				return nil, fmt.Errorf("%w: %s", ErrBinaryPatch, rel)
			case strings.HasPrefix(hdr, "--- "):
				sawMinusHdr = true
				oldToken, err := parseSinglePathToken(hdr[len("--- "):])
				if err != nil {
					return nil, err
				}
				i++
				if i >= len(rawLines) {
					return nil, fmt.Errorf("%w: missing +++ header for %q", ErrInvalidPatch, rel)
				}
				plusHdr := trimLineLF(rawLines[i])
				if !strings.HasPrefix(plusHdr, "+++ ") {
					return nil, fmt.Errorf("%w: expected +++ header for %q", ErrInvalidPatch, rel)
				}
				newToken, err := parseSinglePathToken(plusHdr[len("+++ "):])
				if err != nil {
					return nil, err
				}
				i++
				if err := validateMinusPlusPaths(fp, oldToken, newToken); err != nil {
					return nil, err
				}
				// 解析一个或多个 @@ hunk。
				for i < len(rawLines) {
					nextLine := trimLineLF(rawLines[i])
					if strings.HasPrefix(nextLine, "diff --git ") {
						break
					}
					if !strings.HasPrefix(nextLine, "@@ ") {
						return nil, fmt.Errorf("%w: expected @@ hunk header for %q at line %d", ErrInvalidPatch, rel, i+1)
					}
					hunk, nextIdx, err := parseHunk(rawLines, i)
					if err != nil {
						return nil, err
					}
					fp.Hunks = append(fp.Hunks, hunk)
					i = nextIdx
				}
				if len(fp.Hunks) == 0 {
					return nil, fmt.Errorf("%w: missing hunks after ---/+++ for %q", ErrInvalidPatch, rel)
				}
				goto doneFile
			default:
				return nil, fmt.Errorf("%w: unsupported header %q for %q", ErrInvalidPatch, hdr, rel)
			}
		}
	doneFile:
		if sawOldMode != sawNewMode {
			return nil, fmt.Errorf("%w: incomplete mode change header for %q", ErrInvalidPatch, rel)
		}
		if sawOldMode && sawNewMode {
			if fp.OldMode == fp.NewMode {
				return nil, fmt.Errorf("%w: no-op mode change for %q", ErrInvalidPatch, rel)
			}
			fp.ModeChanged = true
		}
		if !sawMinusHdr && !fp.IsAdd && !fp.IsDelete && !fp.ModeChanged {
			return nil, fmt.Errorf("%w: file patch for %q has neither hunks nor add/delete/mode change", ErrInvalidPatch, rel)
		}
		out = append(out, fp)
	}
	return out, nil
}

// ApplyFiles 在内存文件快照映射上严格按零容错规则应用统一补丁文本，不触碰宿主文件系统。
// 返回应用后的新文件映射（不修改入参 base）及按字典序排序的变更路径列表。
func ApplyFiles(base map[string]File, patch []byte) (map[string]File, []string, error) {
	patches, err := Parse(patch)
	if err != nil {
		return nil, nil, err
	}
	result := make(map[string]File, len(base))
	for k, v := range base {
		cp := File{Mode: v.Mode, Binary: v.Binary}
		if v.Data != nil {
			cp.Data = append([]byte(nil), v.Data...)
		}
		result[k] = cp
	}
	changed := make([]string, 0, len(patches))
	for _, fp := range patches {
		if err := applyFilePatch(result, fp); err != nil {
			return nil, nil, err
		}
		changed = append(changed, fp.Path)
	}
	sort.Strings(changed)
	return result, changed, nil
}

func applyFilePatch(files map[string]File, fp FilePatch) error {
	switch {
	case fp.IsAdd:
		if _, exists := files[fp.Path]; exists {
			return fmt.Errorf("%w: cannot add existing file %q", ErrPatchApplyConflict, fp.Path)
		}
		var data []byte
		if len(fp.Hunks) > 0 {
			applied, err := applyHunks(nil, fp.Hunks, fp.Path)
			if err != nil {
				return err
			}
			data = applied
		} else {
			data = []byte{}
		}
		mode := uint32(0o644)
		if fp.NewMode == gitModeExec {
			mode = 0o755
		}
		files[fp.Path] = File{Data: data, Mode: mode}
		return nil

	case fp.IsDelete:
		orig, exists := files[fp.Path]
		if !exists {
			return fmt.Errorf("%w: cannot delete missing file %q", ErrPatchApplyConflict, fp.Path)
		}
		if orig.Binary || IsBinaryBytes(orig.Data) {
			return fmt.Errorf("%w: cannot apply text delete to binary file %q", ErrBinaryPatch, fp.Path)
		}
		if fp.OldMode != 0 && orig.Mode != 0 && gitFileMode(orig.Mode) != fp.OldMode {
			return fmt.Errorf("%w: mode mismatch deleting %q", ErrPatchApplyConflict, fp.Path)
		}
		if len(fp.Hunks) == 0 {
			if len(orig.Data) != 0 {
				return fmt.Errorf("%w: non-empty file %q deleted without hunks", ErrPatchApplyConflict, fp.Path)
			}
		} else {
			after, err := applyHunks(splitLinesKeepNewline(orig.Data), fp.Hunks, fp.Path)
			if err != nil {
				return err
			}
			if len(after) != 0 {
				return fmt.Errorf("%w: delete patch left residual content for %q", ErrPatchApplyConflict, fp.Path)
			}
		}
		delete(files, fp.Path)
		return nil

	default:
		orig, exists := files[fp.Path]
		if !exists {
			return fmt.Errorf("%w: cannot modify missing file %q", ErrPatchApplyConflict, fp.Path)
		}
		nextMode := orig.Mode
		if fp.ModeChanged {
			if orig.Mode != 0 && gitFileMode(orig.Mode) != fp.OldMode {
				return fmt.Errorf("%w: old mode mismatch for %q", ErrPatchApplyConflict, fp.Path)
			}
			if fp.NewMode == gitModeExec {
				nextMode = promoteExecMode(orig.Mode)
			} else {
				nextMode = demoteExecMode(orig.Mode)
			}
		}
		nextData := orig.Data
		if len(fp.Hunks) > 0 {
			if orig.Binary || IsBinaryBytes(orig.Data) {
				return fmt.Errorf("%w: cannot apply text hunks to binary file %q", ErrBinaryPatch, fp.Path)
			}
			applied, err := applyHunks(splitLinesKeepNewline(orig.Data), fp.Hunks, fp.Path)
			if err != nil {
				return err
			}
			nextData = applied
		}
		files[fp.Path] = File{Data: nextData, Mode: nextMode, Binary: orig.Binary}
		return nil
	}
}

func promoteExecMode(mode uint32) uint32 {
	if mode == 0 {
		return 0o755
	}
	m := mode & 0o777
	m |= 0o100
	if m&0o040 != 0 {
		m |= 0o010
	}
	if m&0o004 != 0 {
		m |= 0o001
	}
	return m
}

func demoteExecMode(mode uint32) uint32 {
	if mode == 0 {
		return 0o644
	}
	return (mode & 0o777) &^ 0o111
}

func applyHunks(oldLines []string, hunks []Hunk, rel string) ([]byte, error) {
	var (
		out    []string
		cursor int
	)
	for idx, h := range hunks {
		var start int
		if h.OldCount == 0 {
			// OldCount==0 表示在 OldStart 行之后插入（空文件插入时 OldStart==0 -> start=0）。
			start = h.OldStart
		} else {
			if h.OldStart < 1 {
				return nil, fmt.Errorf("%w: invalid hunk start %d for %q", ErrInvalidPatch, h.OldStart, rel)
			}
			start = h.OldStart - 1
		}
		if start < cursor || start > len(oldLines) || start+h.OldCount > len(oldLines) {
			return nil, fmt.Errorf("%w: hunk %d range out of bounds for %q", ErrPatchApplyConflict, idx+1, rel)
		}
		out = append(out, oldLines[cursor:start]...)
		pos := start
		for _, hl := range h.Lines {
			switch hl.Kind {
			case ' ':
				if pos >= len(oldLines) || oldLines[pos] != hl.Text {
					return nil, fmt.Errorf("%w: context line mismatch in %q at line %d", ErrPatchApplyConflict, rel, pos+1)
				}
				out = append(out, oldLines[pos])
				pos++
			case '-':
				if pos >= len(oldLines) || oldLines[pos] != hl.Text {
					return nil, fmt.Errorf("%w: deleted line mismatch in %q at line %d", ErrPatchApplyConflict, rel, pos+1)
				}
				pos++
			case '+':
				out = append(out, hl.Text)
			default:
				return nil, fmt.Errorf("%w: invalid hunk line kind %q", ErrInvalidPatch, hl.Kind)
			}
		}
		if pos != start+h.OldCount {
			return nil, fmt.Errorf("%w: hunk %d consumed %d lines, expected %d for %q", ErrPatchApplyConflict, idx+1, pos-start, h.OldCount, rel)
		}
		cursor = pos
	}
	out = append(out, oldLines[cursor:]...)
	var buf bytes.Buffer
	for _, l := range out {
		buf.WriteString(l)
	}
	if buf.Len() == 0 {
		return []byte{}, nil
	}
	return buf.Bytes(), nil
}

func splitPatchLines(b []byte) []string {
	lines := strings.SplitAfter(string(b), "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

func trimLineLF(s string) string {
	return strings.TrimSuffix(s, "\n")
}

func parseDiffGitHeader(rest string) (string, error) {
	oldTok, after, err := readPathToken(rest)
	if err != nil {
		return "", err
	}
	if !strings.HasPrefix(after, " ") {
		return "", fmt.Errorf("%w: malformed diff --git header", ErrInvalidPatch)
	}
	newTok, rem, err := readPathToken(after[1:])
	if err != nil {
		return "", err
	}
	if rem != "" {
		return "", fmt.Errorf("%w: unexpected trailing tokens in diff --git header", ErrInvalidPatch)
	}
	if !strings.HasPrefix(oldTok, "a/") || !strings.HasPrefix(newTok, "b/") {
		return "", fmt.Errorf("%w: diff --git paths must use a/ and b/ prefixes", ErrPatchPathEscape)
	}
	oldRel := oldTok[2:]
	newRel := newTok[2:]
	if oldRel != newRel {
		return "", fmt.Errorf("%w: rename paths %q -> %q unsupported", ErrInvalidPatch, oldRel, newRel)
	}
	if err := ValidateRelPath(oldRel); err != nil {
		return "", err
	}
	return oldRel, nil
}

func parseSinglePathToken(rest string) (string, error) {
	tok, rem, err := readPathToken(rest)
	if err != nil {
		return "", err
	}
	if rem != "" {
		return "", fmt.Errorf("%w: trailing content in path header", ErrInvalidPatch)
	}
	return tok, nil
}

// readPathToken 解析单个未加引号路径或 Git C-style 双引号路径，返回解码后的路径与剩余片段。
func readPathToken(s string) (string, string, error) {
	if s == "" {
		return "", "", fmt.Errorf("%w: empty path token", ErrInvalidPatch)
	}
	if s[0] != '"' {
		if idx := strings.IndexByte(s, ' '); idx >= 0 {
			return s[:idx], s[idx:], nil
		}
		return s, "", nil
	}
	var out bytes.Buffer
	for i := 1; i < len(s); i++ {
		c := s[i]
		if c == '"' {
			return out.String(), s[i+1:], nil
		}
		if c != '\\' {
			out.WriteByte(c)
			continue
		}
		i++
		if i >= len(s) {
			return "", "", fmt.Errorf("%w: unterminated escape in quoted path", ErrInvalidPatch)
		}
		switch s[i] {
		case '"', '\\':
			out.WriteByte(s[i])
		case 'a':
			out.WriteByte('\a')
		case 'b':
			out.WriteByte('\b')
		case 't':
			out.WriteByte('\t')
		case 'n':
			out.WriteByte('\n')
		case 'v':
			out.WriteByte('\v')
		case 'f':
			out.WriteByte('\f')
		case 'r':
			out.WriteByte('\r')
		default:
			if i+2 >= len(s) || !isOctalDigit(s[i]) || !isOctalDigit(s[i+1]) || !isOctalDigit(s[i+2]) {
				return "", "", fmt.Errorf("%w: invalid escape in quoted path", ErrInvalidPatch)
			}
			v, err := strconv.ParseUint(s[i:i+3], 8, 8)
			if err != nil {
				return "", "", fmt.Errorf("%w: invalid octal escape in quoted path", ErrInvalidPatch)
			}
			out.WriteByte(byte(v))
			i += 2
		}
	}
	return "", "", fmt.Errorf("%w: unterminated quoted path", ErrInvalidPatch)
}

func isOctalDigit(b byte) bool {
	return b >= '0' && b <= '7'
}

func parseGitMode(s string) (uint32, error) {
	if len(s) != 6 {
		return 0, fmt.Errorf("%w: invalid mode %q", ErrInvalidPatch, s)
	}
	v, err := strconv.ParseUint(s, 8, 32)
	if err != nil {
		return 0, fmt.Errorf("%w: invalid mode %q", ErrInvalidPatch, s)
	}
	mode := uint32(v)
	if mode != gitModeRegular && mode != gitModeExec {
		return 0, fmt.Errorf("%w: unsupported git mode %06o", ErrInvalidPatch, mode)
	}
	return mode, nil
}

func validateMinusPlusPaths(fp FilePatch, oldTok, newTok string) error {
	wantOld := "a/" + fp.Path
	wantNew := "b/" + fp.Path
	if fp.IsAdd {
		wantOld = "/dev/null"
	}
	if fp.IsDelete {
		wantNew = "/dev/null"
	}
	if oldTok != wantOld || newTok != wantNew {
		return fmt.Errorf("%w: ---/+++ paths (%q, %q) do not match header %q", ErrPatchPathEscape, oldTok, newTok, fp.Path)
	}
	return nil
}

func parseHunk(rawLines []string, startIdx int) (Hunk, int, error) {
	hdr := trimLineLF(rawLines[startIdx])
	oldStart, oldCount, newStart, newCount, err := parseHunkHeader(hdr)
	if err != nil {
		return Hunk{}, startIdx, err
	}
	h := Hunk{
		OldStart: oldStart,
		OldCount: oldCount,
		NewStart: newStart,
		NewCount: newCount,
	}
	i := startIdx + 1
	oldSeen, newSeen := 0, 0
	for oldSeen < oldCount || newSeen < newCount {
		if i >= len(rawLines) {
			return Hunk{}, i, fmt.Errorf("%w: truncated hunk", ErrInvalidPatch)
		}
		raw := rawLines[i]
		if len(raw) == 0 {
			return Hunk{}, i, fmt.Errorf("%w: empty hunk line", ErrInvalidPatch)
		}
		kind := raw[0]
		if kind != ' ' && kind != '-' && kind != '+' {
			return Hunk{}, i, fmt.Errorf("%w: unexpected hunk line prefix %q at line %d", ErrInvalidPatch, kind, i+1)
		}
		text := raw[1:]
		noNL := false
		if i+1 < len(rawLines) && trimLineLF(rawLines[i+1]) == noNewlineMarker {
			if !strings.HasSuffix(text, "\n") {
				return Hunk{}, i + 1, fmt.Errorf("%w: misplaced no-newline marker", ErrInvalidPatch)
			}
			text = strings.TrimSuffix(text, "\n")
			noNL = true
			i++
		}
		h.Lines = append(h.Lines, HunkLine{Kind: kind, Text: text, NoNewline: noNL})
		switch kind {
		case ' ':
			oldSeen++
			newSeen++
		case '-':
			oldSeen++
		case '+':
			newSeen++
		}
		i++
	}
	if oldSeen != oldCount || newSeen != newCount {
		return Hunk{}, i, fmt.Errorf("%w: hunk line counts mismatch", ErrInvalidPatch)
	}
	return h, i, nil
}

func parseHunkHeader(hdr string) (oldStart, oldCount, newStart, newCount int, err error) {
	if !strings.HasPrefix(hdr, "@@ -") {
		return 0, 0, 0, 0, fmt.Errorf("%w: malformed hunk header %q", ErrInvalidPatch, hdr)
	}
	rest := hdr[len("@@ -"):]
	end := strings.Index(rest, " @@")
	if end < 0 {
		return 0, 0, 0, 0, fmt.Errorf("%w: missing closing @@ in hunk header %q", ErrInvalidPatch, hdr)
	}
	spec := rest[:end]
	parts := strings.Split(spec, " +")
	if len(parts) != 2 {
		return 0, 0, 0, 0, fmt.Errorf("%w: malformed hunk range %q", ErrInvalidPatch, hdr)
	}
	oldStart, oldCount, err = parseHunkRange(parts[0])
	if err != nil {
		return 0, 0, 0, 0, err
	}
	newStart, newCount, err = parseHunkRange(parts[1])
	if err != nil {
		return 0, 0, 0, 0, err
	}
	return oldStart, oldCount, newStart, newCount, nil
}

func parseHunkRange(s string) (start, count int, err error) {
	if idx := strings.IndexByte(s, ','); idx >= 0 {
		a, err := strconv.Atoi(s[:idx])
		if err != nil || a < 0 {
			return 0, 0, fmt.Errorf("%w: invalid hunk start %q", ErrInvalidPatch, s)
		}
		b, err := strconv.Atoi(s[idx+1:])
		if err != nil || b < 0 {
			return 0, 0, fmt.Errorf("%w: invalid hunk count %q", ErrInvalidPatch, s)
		}
		return a, b, nil
	}
	a, err := strconv.Atoi(s)
	if err != nil || a < 0 {
		return 0, 0, fmt.Errorf("%w: invalid hunk start %q", ErrInvalidPatch, s)
	}
	return a, 1, nil
}
