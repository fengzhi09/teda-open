// Package patchtext 提供统一的文本补丁生成逻辑，供 codingsop 与 verification 共享，
// 确保同一组基线与候选文件在所有环节产出逐字节一致的 unified diff 与摘要。
package patchtext

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
)

const (
	contextLines = 3
	// BinaryProbeSize 为二进制探测读取的前缀字节上限，两侧判定保持同一边界。
	BinaryProbeSize = 8192

	gitModeRegular uint32 = 0o100644
	gitModeExec    uint32 = 0o100755
)

// File 描述单侧文件快照。
type File struct {
	Data   []byte
	Mode   uint32
	Binary bool
}

// Entry 描述单个路径的基线与候选对比输入。
type Entry struct {
	Path        string
	HasOld      bool
	Old         File
	HasNew      bool
	New         File
	CheckMode   bool // 为 true 时在两侧均存在且规范化 Git 模式不同时输出 old mode / new mode
	ContentSame bool // 调用方已确认两侧内容一致时置为 true，避免重复读取文件内容
}

// IsBinaryBytes 判断字节前缀（最多 BinaryProbeSize 字节）是否包含 NUL 字节。
func IsBinaryBytes(b []byte) bool {
	if len(b) > BinaryProbeSize {
		b = b[:BinaryProbeSize]
	}
	return bytes.IndexByte(b, 0) >= 0
}

// Digest 返回补丁字节的十六进制 SHA-256 摘要。
func Digest(patch []byte) string {
	sum := sha256.Sum256(patch)
	return hex.EncodeToString(sum[:])
}

// ChangedPaths 返回两个文件内容映射之间有增、删、改的路径，按字典序排序。
func ChangedPaths(base, cand map[string]string) []string {
	seen := make(map[string]struct{}, len(base)+len(cand))
	for k := range base {
		seen[k] = struct{}{}
	}
	for k := range cand {
		seen[k] = struct{}{}
	}
	var changed []string
	for k := range seen {
		bv, bok := base[k]
		cv, cok := cand[k]
		if bok != cok || bv != cv {
			changed = append(changed, k)
		}
	}
	sort.Strings(changed)
	return changed
}

// DiffFiles 基于已规范化的路径->内容映射生成带 diff --git 头的统一补丁文本与排序后的变更路径列表。
func DiffFiles(base, cand map[string]string) (string, []string) {
	changed := ChangedPaths(base, cand)
	var out bytes.Buffer
	for _, p := range changed {
		oldText, hadOld := base[p]
		newText, hadNew := cand[p]
		WriteEntry(&out, Entry{
			Path:   p,
			HasOld: hadOld,
			Old:    File{Data: []byte(oldText)},
			HasNew: hadNew,
			New:    File{Data: []byte(newText)},
		})
	}
	return out.String(), changed
}

// gitFileMode 将文件权限保守归一到 Git 普通文件模式（100644 / 100755）。
// 仅在属主可执行位（0100）置位时视为可执行，忽略特殊位与组/其他位；未提供 mode（0）时保守按 100644 处理。
func gitFileMode(mode uint32) uint32 {
	if mode&0o100 != 0 {
		return gitModeExec
	}
	return gitModeRegular
}

// needsGitQuote 判断路径是否包含空白、引号、反斜杠或控制字符，需要按 Git C-style 双引号格式输出。
// 普通无空白路径保持原样不加引号，以保留既有修改类补丁的逐字节摘要。
func needsGitQuote(rel string) bool {
	for i := 0; i < len(rel); i++ {
		b := rel[i]
		if b <= ' ' || b == '"' || b == '\\' || b == 0x7f {
			return true
		}
	}
	return false
}

// formatDiffPath 格式化 diff --git / --- / +++ 头中的路径（带 a/ 或 b/ 前缀）。
func formatDiffPath(prefix, rel string) string {
	full := prefix + rel
	if !needsGitQuote(rel) {
		return full
	}
	var sb strings.Builder
	sb.Grow(len(full) + 4)
	sb.WriteByte('"')
	for i := 0; i < len(full); i++ {
		b := full[i]
		switch b {
		case '"', '\\':
			sb.WriteByte('\\')
			sb.WriteByte(b)
		case '\a':
			sb.WriteString(`\a`)
		case '\b':
			sb.WriteString(`\b`)
		case '\t':
			sb.WriteString(`\t`)
		case '\n':
			sb.WriteString(`\n`)
		case '\v':
			sb.WriteString(`\v`)
		case '\f':
			sb.WriteString(`\f`)
		case '\r':
			sb.WriteString(`\r`)
		default:
			if b < 0x20 || b == 0x7f {
				fmt.Fprintf(&sb, "\\%03o", b)
			} else {
				sb.WriteByte(b)
			}
		}
	}
	sb.WriteByte('"')
	return sb.String()
}

// WriteEntry 将单个变更路径写入 Git unified diff 补丁缓冲，返回该路径是否按二进制差异处理。
// 新增与删除条目输出标准 Git 扩展头（new file mode / deleted file mode），使真实 git apply 能正确
// 识别增删而不把 /dev/null 视作 dev/null 相对路径；空文件增删仅输出扩展头，不写无 hunk 的 ---/+++ 行。
// 二进制文件不伪造文本 diff，仅写入标注行；权限变更仅在 CheckMode 且规范化后的 Git 模式不同时输出。
func WriteEntry(out *bytes.Buffer, e Entry) bool {
	if e.Path == "" || (!e.HasOld && !e.HasNew) {
		return false
	}
	isAdd := !e.HasOld && e.HasNew
	isDel := e.HasOld && !e.HasNew
	oldGitMode := gitFileMode(e.Old.Mode)
	newGitMode := gitFileMode(e.New.Mode)
	modeChanged := e.CheckMode && e.HasOld && e.HasNew && oldGitMode != newGitMode
	contentSame := e.ContentSame
	if !contentSame && e.HasOld && e.HasNew && !e.Old.Binary && !e.New.Binary {
		contentSame = bytes.Equal(e.Old.Data, e.New.Data)
	}
	if e.HasOld && e.HasNew && contentSame && !modeChanged {
		return false
	}

	oldPath := formatDiffPath("a/", e.Path)
	newPath := formatDiffPath("b/", e.Path)
	fmt.Fprintf(out, "diff --git %s %s\n", oldPath, newPath)
	switch {
	case isAdd:
		fmt.Fprintf(out, "new file mode %06o\n", newGitMode)
	case isDel:
		fmt.Fprintf(out, "deleted file mode %06o\n", oldGitMode)
	case modeChanged:
		fmt.Fprintf(out, "old mode %06o\nnew mode %06o\n", oldGitMode, newGitMode)
	}
	if e.HasOld && e.HasNew && contentSame {
		return false
	}
	if (e.HasOld && (e.Old.Binary || IsBinaryBytes(e.Old.Data))) ||
		(e.HasNew && (e.New.Binary || IsBinaryBytes(e.New.Data))) {
		switch {
		case isAdd:
			fmt.Fprintf(out, "Binary files /dev/null and %s differ; see manifest (text patch unsupported)\n", newPath)
		case isDel:
			fmt.Fprintf(out, "Binary files %s and /dev/null differ; see manifest (text patch unsupported)\n", oldPath)
		default:
			fmt.Fprintf(out, "Binary files %s and %s differ; see manifest (text patch unsupported)\n", oldPath, newPath)
		}
		return true
	}

	// 空文件新增或删除没有文本 hunk，按标准 git diff 仅输出 diff --git 与 mode 扩展头。
	if (isAdd && len(e.New.Data) == 0) || (isDel && len(e.Old.Data) == 0) {
		return false
	}

	if isAdd {
		fmt.Fprintf(out, "--- /dev/null\n+++ %s\n", newPath)
	} else if isDel {
		fmt.Fprintf(out, "--- %s\n+++ /dev/null\n", oldPath)
	} else {
		fmt.Fprintf(out, "--- %s\n+++ %s\n", oldPath, newPath)
	}

	var oldLines, newLines []string
	if e.HasOld {
		oldLines = splitLinesKeepNewline(e.Old.Data)
	}
	if e.HasNew {
		newLines = splitLinesKeepNewline(e.New.Data)
	}
	writeHunk(out, oldLines, newLines)
	return false
}

func splitLinesKeepNewline(b []byte) []string {
	if len(b) == 0 {
		return nil
	}
	lines := strings.SplitAfter(string(b), "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

// writeHunk 裁剪公共前后缀并保留最多 3 行前后上下文，输出与正文行数一致的单个 unified hunk。
func writeHunk(w *bytes.Buffer, a, b []string) {
	if len(a) == 0 && len(b) == 0 {
		return
	}
	pre := 0
	for pre < len(a) && pre < len(b) && a[pre] == b[pre] {
		pre++
	}
	suf := 0
	for suf < len(a)-pre && suf < len(b)-pre && a[len(a)-1-suf] == b[len(b)-1-suf] {
		suf++
	}
	aEnd, bEnd := len(a)-suf, len(b)-suf
	if pre == aEnd && pre == bEnd {
		return
	}

	start := pre - contextLines
	if start < 0 {
		start = 0
	}
	trail := suf
	if trail > contextLines {
		trail = contextLines
	}

	aCount := (aEnd - start) + trail
	bCount := (bEnd - start) + trail
	aStart := start + 1
	if aCount == 0 {
		aStart = 0
	}
	bStart := start + 1
	if bCount == 0 {
		bStart = 0
	}
	fmt.Fprintf(w, "@@ -%d,%d +%d,%d @@\n", aStart, aCount, bStart, bCount)

	for i := start; i < pre; i++ {
		writeHunkLine(w, ' ', a[i])
	}
	for i := pre; i < aEnd; i++ {
		writeHunkLine(w, '-', a[i])
	}
	for i := pre; i < bEnd; i++ {
		writeHunkLine(w, '+', b[i])
	}
	for i := bEnd; i < bEnd+trail; i++ {
		writeHunkLine(w, ' ', b[i])
	}
}

func writeHunkLine(w *bytes.Buffer, prefix byte, line string) {
	w.WriteByte(prefix)
	w.WriteString(line)
	if !strings.HasSuffix(line, "\n") {
		w.WriteString("\n\\ No newline at end of file\n")
	}
}
