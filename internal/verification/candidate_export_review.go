package verification

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

const candidateExportMaxTemplateBytes = 512 << 20

// CandidateExportToolchainFacts 是只读核实的固定工具链身份与模板事实摘要，不含宿主路径。
type CandidateExportToolchainFacts struct {
	ToolchainDigest string
	TemplateDigest  string
}

// ParseCandidateExportPresetForReview 复用真实导出解析器核对当前平台预设结构，不返回选项或路径。
func ParseCandidateExportPresetForReview(platform string, raw []byte) error {
	switch platform {
	case "android":
		_, err := parseAndroidExportPreset(raw, "")
		return err
	case "web":
		_, err := parseWebExportPreset(raw, "")
		return err
	}
	return exportErr("preset", "preset_platform", 0)
}

// verifyPresetBytesDigest 在导出解析前核对沿用基线的只读预设字节仍对应已批准的冻结摘要。
func verifyPresetBytesDigest(raw []byte, want string) error {
	if want == "" {
		return nil
	}
	if !IsSHA256Hex(want) {
		return exportErr("preset", "preset_digest", 0)
	}
	sum := sha256.Sum256(raw)
	if hex.EncodeToString(sum[:]) != want {
		return exportErr("preset", "preset_changed", 0)
	}
	return nil
}

func candidateExportRegularFileDigest(path string, max int64) (string, error) {
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() || fi.Mode()&os.ModeSymlink != 0 || fi.Size() <= 0 || fi.Size() > max {
		return "", exportErr("toolchain", "template_invalid", 0)
	}
	f, err := os.Open(path)
	if err != nil {
		return "", exportErr("toolchain", "template_invalid", 0)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || !os.SameFile(fi, st) || st.Size() != fi.Size() {
		return "", exportErr("toolchain", "template_invalid", 0)
	}
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, fi.Size()+1))
	if err != nil || n != fi.Size() {
		return "", exportErr("toolchain", "template_invalid", 0)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// ProbeCandidateExportToolchain 只读核对管理员登记的私有固定工具链根与同版模板真实非空普通文件。
// 不启动工具或容器；无法证明的路径、缺模板或镜像内事实一律返回错误，不泄露宿主路径。
func (s *Store) ProbeCandidateExportToolchain(platform, root, workspaceRoot string) (CandidateExportToolchainFacts, error) {
	var zero CandidateExportToolchainFacts
	bad := func(code string) (CandidateExportToolchainFacts, error) {
		return zero, exportErr("toolchain", code, 0)
	}
	if s == nil {
		return bad("toolchain_unavailable")
	}
	if root == "" || !filepath.IsAbs(root) || root == "/" || filepath.Clean(root) != root {
		return bad("toolchain_unregistered")
	}
	var templates []string
	switch platform {
	case "android":
		if _, err := s.candidateExportToolchain(root); err != nil {
			return bad("toolchain_invalid")
		}
		if workspaceRoot != "" && (within(workspaceRoot, root) || within(root, workspaceRoot)) {
			return bad("toolchain_overlap")
		}
		if fi, err := os.Lstat(filepath.Join(root, "templates", "4.8.stable")); err != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
			return bad("template_invalid")
		}
		templates = []string{"4.8.stable/android_debug.apk"}
	case "web":
		if _, err := s.candidateExportWebToolchain(root, workspaceRoot); err != nil {
			return bad("toolchain_invalid")
		}
		templates = []string{"4.8.stable/web_debug.zip", "4.8.stable/web_nothreads_debug.zip"}
	default:
		return bad("toolchain_platform")
	}
	godotPath := filepath.Join(root, "bin", "godot")
	gfi, err := os.Lstat(godotPath)
	if err != nil || !gfi.Mode().IsRegular() || gfi.Mode()&os.ModeSymlink != 0 || gfi.Size() <= 0 {
		return bad("toolchain_invalid")
	}
	th := sha256.New()
	fmt.Fprintf(th, "%s\x00%s\x00%d\x00%d", root, platform, gfi.Size(), gfi.ModTime().UnixNano())
	tmpl := sha256.New()
	for _, rel := range templates {
		digest, err := candidateExportRegularFileDigest(filepath.Join(root, "templates", filepath.FromSlash(rel)), candidateExportMaxTemplateBytes)
		if err != nil {
			return bad("template_missing")
		}
		fmt.Fprintf(tmpl, "%s=%s\n", rel, digest)
	}
	return CandidateExportToolchainFacts{
		ToolchainDigest: hex.EncodeToString(th.Sum(nil)),
		TemplateDigest:  hex.EncodeToString(tmpl.Sum(nil)),
	}, nil
}
