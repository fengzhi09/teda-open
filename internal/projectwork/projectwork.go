// Package projectwork 提供受限的本地工程文件工具。
//
// 仅支持列出目录、读取文本和全文写入三类操作，所有访问都被限制在
// 构造时传入的 os.Root 内。根句柄由调用方拥有，本包不会关闭它。
package projectwork

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"go/parser"
	"go/scanner"
	"go/token"
	"io"
	"io/fs"
	"os"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"
)

const (
	maxFileSize    = 64 << 10
	maxDirEntries  = 100
	maxScanEntries = 1000
	maxPathLen     = 512
	maxSegLen      = 255
)

var (
	credentialParts = []string{
		"credential", "secret", "password", "passwd", "token",
		"privatekey", "private_key", "apikey", "api_key",
		"accesskey", "access_key", "id_rsa", "id_dsa", "id_ecdsa", "id_ed25519",
	}
	credentialSuffixes = []string{".pem", ".key", ".p12", ".pfx", ".jks", ".keystore", ".kdbx", ".env"}
	credentialExact    = map[string]bool{
		".netrc": true, ".npmrc": true, "authorized_keys": true,
		"known_hosts": true, ".git-credentials": true, ".htpasswd": true,
		"netrc": true, "npmrc": true, "env": true,
	}
	cacheNames = map[string]bool{
		"node_modules": true, "__pycache__": true, "site-packages": true,
		"vendor": true, ".cache": true, ".pnpm-store": true, ".yarn": true,
		".npm": true, ".gradle": true, ".m2": true, ".cargo": true,
		".rustup": true, ".venv": true, "venv": true, ".tox": true,
		".pytest_cache": true, ".mypy_cache": true, ".ruff_cache": true,
		"dist-packages": true, "bower_components": true, ".next": true,
		".nuxt": true, ".turbo": true, ".parcel-cache": true,
	}
)

// Action 是一次工具调用的参数。
type Action struct {
	Op      string `json:"op"`
	Path    string `json:"path,omitempty"`
	Content string `json:"content,omitempty"`
}

// Tools 是绑定到单个工程根目录的受限文件工具。
// 同一个 Tools 的 Apply 应串行调用。
type Tools struct {
	mu      sync.Mutex
	root    *os.Root
	digests map[string]string
}

// New 创建工具。root 由调用方借用，Tools 不会关闭它。
func New(root *os.Root) *Tools {
	return &Tools{
		root:    root,
		digests: make(map[string]string),
	}
}

// Apply 执行一次操作，返回给模型看的回执。
func (t *Tools) Apply(ctx context.Context, a Action) (receipt string, err error) {
	if t == nil || t.root == nil {
		return "", errors.New("工程根目录不可用")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", errors.New("操作已取消")
	}
	t.mu.Lock()
	defer t.mu.Unlock()

	switch a.Op {
	case "list":
		return t.list(ctx, a.Path)
	case "read":
		return t.read(ctx, a.Path)
	case "write":
		return t.write(ctx, a.Path, a.Content)
	default:
		return "", errors.New("不支持的操作，仅支持 list、read、write")
	}
}

func (t *Tools) list(ctx context.Context, p string) (string, error) {
	segs, err := splitPath(p)
	if err != nil {
		return "", err
	}
	if err := t.checkAncestors(segs, false); err != nil {
		return "", err
	}
	dir := "."
	if len(segs) > 0 {
		dir = strings.Join(segs, "/")
	}
	fi, err := t.root.Lstat(dir)
	if err != nil {
		return "", errors.New("目录不存在或不可访问")
	}
	if fi.Mode()&fs.ModeSymlink != 0 {
		return "", errors.New("目录是符号链接，已拒绝")
	}
	if !fi.IsDir() {
		return "", errors.New("目标不是目录")
	}
	f, err := t.root.Open(dir)
	if err != nil {
		return "", errors.New("无法打开目录")
	}
	defer f.Close()

	entries, err := f.ReadDir(maxScanEntries + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return "", errors.New("读取目录失败")
	}
	scanTruncated := len(entries) > maxScanEntries
	if scanTruncated {
		entries = entries[:maxScanEntries]
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	lines := make([]string, 0, len(entries))
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, ".") || e.Type()&fs.ModeSymlink != 0 {
			continue
		}
		if !utf8.ValidString(name) || hasAnyControl(name) {
			continue
		}
		lower := strings.ToLower(name)
		if isCredentialName(lower) || cacheNames[lower] {
			continue
		}
		switch {
		case e.IsDir():
			lines = append(lines, "- "+name+"/（目录）")
		case e.Type().IsRegular():
			info, err := e.Info()
			if err != nil {
				continue
			}
			lines = append(lines, fmt.Sprintf("- %s（文件，%d 字节）", name, info.Size()))
		}
	}
	truncated := scanTruncated || len(lines) > maxDirEntries
	if len(lines) > maxDirEntries {
		lines = lines[:maxDirEntries]
	}
	if err := ctx.Err(); err != nil {
		return "", errors.New("操作已取消")
	}
	if len(lines) == 0 {
		if truncated {
			return "（目录为空或无可见条目，条目较多已截断）", nil
		}
		return "（空目录）", nil
	}
	out := "目录 " + dir + "：\n" + strings.Join(lines, "\n")
	if truncated {
		out += "\n（条目较多，已截断，仅显示前 100 条）"
	}
	return out, nil
}

func (t *Tools) read(ctx context.Context, p string) (string, error) {
	segs, err := splitPath(p)
	if err != nil {
		return "", err
	}
	if len(segs) == 0 {
		return "", errors.New("read 需要指定文件路径")
	}
	if err := t.checkAncestors(segs, false); err != nil {
		return "", err
	}
	rel := strings.Join(segs, "/")
	content, err := t.readFile(rel)
	if err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", errors.New("操作已取消")
	}
	t.digests[rel] = digest(content)
	return content, nil
}

func (t *Tools) write(ctx context.Context, p, content string) (string, error) {
	segs, err := splitPath(p)
	if err != nil {
		return "", err
	}
	if len(segs) == 0 {
		return "", errors.New("write 需要指定文件路径")
	}
	if len(content) > maxFileSize {
		return "", errors.New("内容超过 64KiB 限制")
	}
	if !utf8.ValidString(content) {
		return "", errors.New("内容不是有效的 UTF-8 文本")
	}
	if hasBadControls(content) {
		return "", errors.New("内容包含不允许的控制字符")
	}
	rel := strings.Join(segs, "/")
	if err := validateSyntax(rel, content); err != nil {
		return "", err
	}
	if err := t.checkAncestors(segs, true); err != nil {
		return "", err
	}
	if err := t.checkAncestors(segs, false); err != nil {
		return "", err
	}

	fi, statErr := t.root.Lstat(rel)
	exists := statErr == nil
	if statErr != nil && !errors.Is(statErr, fs.ErrNotExist) {
		return "", errors.New("无法确认目标文件状态")
	}
	perm := fs.FileMode(0o600)
	var cur string
	if !exists {
		if _, ok := t.digests[rel]; ok {
			return "", errors.New("文件在读取后已被删除，拒绝重建")
		}
	}
	if exists {
		if fi.Mode()&fs.ModeSymlink != 0 {
			return "", errors.New("目标文件是符号链接，已拒绝")
		}
		if !fi.Mode().IsRegular() {
			return "", errors.New("只能写入普通文件")
		}
		want, ok := t.digests[rel]
		if !ok {
			return "", errors.New("更新已有文件前必须先读取该文件")
		}
		perm = fi.Mode().Perm()
		current, err := t.readFile(rel)
		if err != nil {
			return "", err
		}
		if digest(current) != want {
			return "", errors.New("文件在读取后已发生变化，请重新读取后再更新")
		}
		cur = current
	}
	if err := ctx.Err(); err != nil {
		return "", errors.New("操作已取消")
	}

	dir := "."
	if len(segs) > 1 {
		dir = strings.Join(segs[:len(segs)-1], "/")
	}
	tmpName, err := randomTempName()
	if err != nil {
		return "", errors.New("生成临时文件名失败")
	}
	tmp := tmpName
	if dir != "." {
		tmp = dir + "/" + tmpName
	}
	f, err := t.root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", errors.New("创建临时文件失败")
	}
	committed := false
	defer func() {
		if !committed {
			_ = f.Close()
			_ = t.root.Remove(tmp)
		}
	}()
	if _, err := io.WriteString(f, content); err != nil {
		return "", errors.New("写入临时文件失败")
	}
	if exists {
		if err := f.Chmod(perm); err != nil {
			return "", errors.New("设置文件权限失败")
		}
	}
	if err := f.Sync(); err != nil {
		return "", errors.New("保存临时文件失败")
	}
	if err := f.Close(); err != nil {
		return "", errors.New("关闭临时文件失败")
	}
	if err := ctx.Err(); err != nil {
		return "", errors.New("操作已取消")
	}

	fi2, statErr2 := t.root.Lstat(rel)
	switch {
	case statErr2 == nil:
		if fi2.Mode()&fs.ModeSymlink != 0 || !fi2.Mode().IsRegular() {
			return "", errors.New("目标文件在写入期间发生变化，请重新读取后再更新")
		}
		if !exists {
			return "", errors.New("目标文件已存在，拒绝覆盖")
		}
		latest, err := t.readFile(rel)
		if err != nil {
			return "", errors.New("无法复核目标文件")
		}
		if digest(latest) != digest(cur) {
			return "", errors.New("文件在写入期间已发生变化，请重新读取后再更新")
		}
	case errors.Is(statErr2, fs.ErrNotExist):
		if exists {
			return "", errors.New("目标文件在写入期间已被删除，拒绝重建")
		}
	default:
		return "", errors.New("无法确认目标文件状态")
	}

	if exists {
		if err := t.root.Rename(tmp, rel); err != nil {
			return "", errors.New("原子替换目标文件失败")
		}
	} else {
		if err := t.root.Link(tmp, rel); err != nil {
			if errors.Is(err, fs.ErrExist) {
				return "", errors.New("目标文件已存在，拒绝覆盖")
			}
			return "", errors.New("创建目标文件失败")
		}
		_ = t.root.Remove(tmp)
	}
	committed = true
	t.syncDir(dir)

	got, err := t.readFile(rel)
	if err != nil {
		return "", errors.New("写入后回读失败")
	}
	if got != content {
		return "", errors.New("写入后回读内容不一致")
	}
	t.digests[rel] = digest(content)

	receipt := fmt.Sprintf("已写入 %s（%d 字节），已回读校验一致。", rel, len(content))
	switch strings.ToLower(extOf(rel)) {
	case ".json":
		receipt += " JSON 语法校验通过。"
	case ".go":
		receipt += " Go 语法校验通过。"
	}
	return receipt, nil
}

func (t *Tools) checkAncestors(segs []string, create bool) error {
	for i := 0; i < len(segs)-1; i++ {
		prefix := strings.Join(segs[:i+1], "/")
		fi, err := t.root.Lstat(prefix)
		switch {
		case err == nil:
			if fi.Mode()&fs.ModeSymlink != 0 {
				return errors.New("路径中包含符号链接，已拒绝")
			}
			if !fi.IsDir() {
				return errors.New("路径中的某一段不是目录")
			}
		case errors.Is(err, fs.ErrNotExist):
			if !create {
				return errors.New("目标路径不存在")
			}
			if mkErr := t.root.MkdirAll(prefix, 0o755); mkErr != nil && !errors.Is(mkErr, fs.ErrExist) {
				return errors.New("创建目录失败")
			}
		default:
			return errors.New("无法访问目标路径")
		}
	}
	return nil
}

func (t *Tools) readFile(rel string) (string, error) {
	fi, err := t.root.Lstat(rel)
	if err != nil {
		return "", errors.New("文件不存在或不可访问")
	}
	if fi.Mode()&fs.ModeSymlink != 0 {
		return "", errors.New("不允许读取符号链接")
	}
	if !fi.Mode().IsRegular() {
		return "", errors.New("只能处理普通文件")
	}
	if fi.Size() > maxFileSize {
		return "", errors.New("文件超过 64KiB 限制")
	}
	f, err := t.root.Open(rel)
	if err != nil {
		return "", errors.New("无法打开文件")
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxFileSize+1))
	if err != nil {
		return "", errors.New("读取文件失败")
	}
	if len(data) > maxFileSize {
		return "", errors.New("文件超过 64KiB 限制")
	}
	if !utf8.Valid(data) {
		return "", errors.New("文件不是有效的 UTF-8 文本")
	}
	if hasBadControls(string(data)) {
		return "", errors.New("文件包含不允许的控制字符")
	}
	return string(data), nil
}

func (t *Tools) syncDir(dir string) {
	f, err := t.root.Open(dir)
	if err != nil {
		return
	}
	defer f.Close()
	_ = f.Sync()
}

func splitPath(p string) ([]string, error) {
	if p == "" || p == "." {
		return nil, nil
	}
	if len(p) > maxPathLen {
		return nil, errors.New("路径过长")
	}
	if strings.Contains(p, "\\") {
		return nil, errors.New("路径不能包含反斜杠")
	}
	if strings.HasPrefix(p, "/") || strings.HasSuffix(p, "/") {
		return nil, errors.New("路径必须是工程内的相对路径")
	}
	for _, r := range p {
		if r < 0x20 || r == 0x7f {
			return nil, errors.New("路径包含控制字符")
		}
	}
	if strings.ContainsAny(p, "<>\"|?*:") {
		return nil, errors.New("路径包含不允许的字符")
	}
	segs := strings.Split(p, "/")
	for _, s := range segs {
		if s == "" || s == "." || s == ".." {
			return nil, errors.New("路径不合法")
		}
		if len(s) > maxSegLen {
			return nil, errors.New("路径段过长")
		}
		if strings.HasPrefix(s, ".") {
			return nil, errors.New("不允许访问隐藏文件或目录")
		}
		if s != strings.TrimSpace(s) {
			return nil, errors.New("路径段首尾不能有空格")
		}
		lower := strings.ToLower(s)
		if isCredentialName(lower) {
			return nil, errors.New("不允许访问凭据或密钥文件")
		}
		if cacheNames[lower] {
			return nil, errors.New("不允许访问依赖缓存目录")
		}
	}
	return segs, nil
}

func isCredentialName(lower string) bool {
	if credentialExact[lower] {
		return true
	}
	for _, s := range credentialParts {
		if strings.Contains(lower, s) {
			return true
		}
	}
	for _, s := range credentialSuffixes {
		if strings.HasSuffix(lower, s) {
			return true
		}
	}
	return false
}

func hasBadControls(s string) bool {
	for _, r := range s {
		if r == '\t' || r == '\n' || r == '\r' {
			continue
		}
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

func hasAnyControl(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

func digest(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func randomTempName() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "projectwork-tmp-" + hex.EncodeToString(b[:]), nil
}

func validateSyntax(name, content string) error {
	switch strings.ToLower(extOf(name)) {
	case ".json":
		var v any
		if err := json.Unmarshal([]byte(content), &v); err != nil {
			var se *json.SyntaxError
			if errors.As(err, &se) {
				return fmt.Errorf("JSON 语法错误（字节偏移 %d），请修正后重试", se.Offset)
			}
			return errors.New("JSON 语法错误，请修正后重试")
		}
	case ".go":
		fset := token.NewFileSet()
		_, err := parser.ParseFile(fset, baseName(name), content, parser.SkipObjectResolution)
		if err != nil {
			if list, ok := err.(scanner.ErrorList); ok && len(list) > 0 {
				return fmt.Errorf("Go 语法错误（第 %d 行），请修正后重试", list[0].Pos.Line)
			}
			return errors.New("Go 语法错误，请修正后重试")
		}
	}
	return nil
}

func extOf(name string) string {
	name = baseName(name)
	i := strings.LastIndexByte(name, '.')
	if i < 0 {
		return ""
	}
	return name[i:]
}

func baseName(name string) string {
	if i := strings.LastIndexByte(name, '/'); i >= 0 {
		return name[i+1:]
	}
	return name
}
