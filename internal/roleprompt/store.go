package roleprompt

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"teda/internal/filelock"
)

// ErrConflict 表示 expected 与当前文件不一致，调用方应重新加载后再保存。
var ErrConflict = errors.New("roleprompt: 提示词已被其他修改更新")

// headings 是正文必须各出现一次、且其下要有内容的独立标题行。
var headings = [...]string{"## 优化方向", "## 检测重点"}

const (
	lockName   = ".roleprompt.lock"          // 每个提示词目录一把锁
	historyDir = ".history"                  // 私有历史，按角色分子目录
	timeLayout = "20060102T150405.000000000" // 固定宽度 UTC 时间戳，字典序即时间序
)

// Save 以 expected（调用方上次看到的 SHA256，空表示当时尚无文件）为前提把正文写入 <role>.md。
// 锁内比对 expected，过期返回 ErrConflict；正文未变化时不写盘也不产生历史。
// 每次替换前先把旧正文原样归档到 .history/<role>/<UTC 时间戳>.md，再用临时文件加 Rename 原子替换。
func Save(ctx context.Context, dir, role, expected, text string) (Snapshot, error) {
	root, err := openRoot(dir, role)
	if err != nil {
		return Snapshot{}, err
	}
	defer root.Close()
	if err := Validate(text); err != nil {
		return Snapshot{}, err
	}

	lock, err := filelock.AcquireExclusive(ctx, filepath.Join(dir, lockName))
	if err != nil {
		return Snapshot{}, fmt.Errorf("roleprompt: 角色 %s 无法加锁: %w", role, err)
	}
	defer lock.Close()

	cur, perm, err := readPrompt(root, role)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if expected != "" {
			return Snapshot{}, ErrConflict
		}
		perm = 0o644
	case err != nil:
		return Snapshot{}, err
	case cur.SHA256 != expected:
		return Snapshot{}, ErrConflict
	case cur.Text == text:
		return cur, nil
	default:
		if err := archive(root, role, cur.Text); err != nil {
			return Snapshot{}, err
		}
	}
	if err := replace(root, role+".md", text, perm); err != nil {
		return Snapshot{}, err
	}
	return newSnapshot(role, text), nil
}

// History 返回角色被替换的旧版本，按从新到旧排序；尚无历史时返回空列表。
func History(dir, role string) ([]Snapshot, error) {
	root, err := openRoot(dir, role)
	if err != nil {
		return nil, err
	}
	defer root.Close()

	if err := lstatDir(root, historyDir); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return []Snapshot{}, nil
		}
		return nil, err
	}

	name := path.Join(historyDir, role)
	switch err := lstatDir(root, name); {
	case errors.Is(err, fs.ErrNotExist):
		return []Snapshot{}, nil
	case err != nil:
		return nil, fmt.Errorf("roleprompt: 角色 %s 无法读取历史: %w", role, err)
	}
	f, err := root.Open(name)
	if err != nil {
		return nil, fmt.Errorf("roleprompt: 角色 %s 无法读取历史: %w", role, err)
	}
	defer f.Close()
	entries, err := f.ReadDir(-1)
	if err != nil {
		return nil, fmt.Errorf("roleprompt: 角色 %s 无法读取历史: %w", role, err)
	}

	// 文件名是固定宽度的时间戳，名称倒序即从新到旧。
	slices.SortFunc(entries, func(a, b fs.DirEntry) int { return strings.Compare(b.Name(), a.Name()) })
	list := []Snapshot{}
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".md") {
			continue
		}
		snap, _, err := readFile(root, role, "历史文件 "+entry.Name()+" ", path.Join(name, entry.Name()))
		if err != nil {
			return nil, err
		}
		list = append(list, snap)
	}
	return list, nil
}

// Validate 拒绝无法安全落盘的正文：空白、无效 UTF-8、含 NUL，
// 或必需标题未恰好出现一次，或标题下到下一个二级标题之前没有内容。
func Validate(text string) error {
	switch {
	case strings.TrimSpace(text) == "":
		return errors.New("roleprompt: 正文为空白")
	case !utf8.ValidString(text):
		return errors.New("roleprompt: 正文不是有效 UTF-8")
	case strings.IndexByte(text, 0) >= 0:
		return errors.New("roleprompt: 正文包含 NUL")
	}
	var (
		counts [len(headings)]int
		filled [len(headings)]bool
		sect   = -1 // 所在的必需标题下标，-1 表示不在任何必需标题之下
	)
	for raw := range strings.Lines(text) {
		line := strings.TrimSpace(raw)
		switch i := slices.Index(headings[:], line); {
		case i >= 0:
			sect, counts[i] = i, counts[i]+1
		case strings.HasPrefix(line, "## "):
			sect = -1
		case sect >= 0 && line != "":
			filled[sect] = true
		}
	}
	for i, heading := range headings {
		switch {
		case counts[i] != 1:
			return fmt.Errorf("roleprompt: 标题 %q 须恰好出现一次", heading)
		case !filled[i]:
			return fmt.Errorf("roleprompt: 标题 %q 下没有内容", heading)
		}
	}
	return nil
}

// archive 把被替换的正文原样存为 .history/<role>/<UTC 时间戳>.md，目录与文件都不跟随链接。
// 同名已存在时后移 1ns 重试，绝不覆盖旧版本。
func archive(root *os.Root, role, text string) error {
	for _, name := range [...]string{historyDir, path.Join(historyDir, role)} {
		if err := ensureDir(root, name); err != nil {
			return fmt.Errorf("roleprompt: 角色 %s 无法创建历史目录: %w", role, err)
		}
	}
	stamp := time.Now().UTC()
	for range 1000 {
		name := path.Join(historyDir, role, stamp.Format(timeLayout)+".md")
		switch _, err := root.Lstat(name); {
		case errors.Is(err, fs.ErrNotExist):
			return replace(root, name, text, 0o600)
		case err != nil:
			return fmt.Errorf("roleprompt: 角色 %s 无法写入历史: %w", role, err)
		}
		stamp = stamp.Add(time.Nanosecond)
	}
	return fmt.Errorf("roleprompt: 角色 %s 的历史时间戳冲突", role)
}

// replace 以“临时文件 + Rename”写入 name，读者只会看到旧文件或完整的新文件。
// 临时文件用 O_EXCL 独占创建，不覆盖也不跟随已有文件；失败时清理残留。
func replace(root *os.Root, name, text string, perm fs.FileMode) error {
	tmp := name + "." + rand.Text() + ".tmp"
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return fmt.Errorf("roleprompt: 无法创建 %s: %w", tmp, err)
	}
	_, werr := f.Write([]byte(text))
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		_ = root.Remove(tmp)
		return fmt.Errorf("roleprompt: 无法写入 %s: %w", name, werr)
	}
	if err := root.Rename(tmp, name); err != nil {
		_ = root.Remove(tmp)
		return fmt.Errorf("roleprompt: 无法替换 %s: %w", name, err)
	}
	return nil
}

// lstatDir 要求 name 是真实目录而非符号链接；不存在时原样返回该错误。
func lstatDir(root *os.Root, name string) error {
	info, err := root.Lstat(name)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%s 不是普通目录", name)
	}
	return nil
}

// ensureDir 以私有权限创建 name；已存在时必须是真实目录。
func ensureDir(root *os.Root, name string) error {
	err := root.Mkdir(name, 0o700)
	if errors.Is(err, fs.ErrExist) {
		err = lstatDir(root, name)
	}
	return err
}

// readFile 经 root 读取 name 并校验，返回快照与原文件权限位；desc 用于报错定位。
// 拒绝符号链接、非普通文件、空白、无效 UTF-8 与 NUL。
func readFile(root *os.Root, role, desc, name string) (Snapshot, fs.FileMode, error) {
	reject := func(reason string) error {
		return fmt.Errorf("roleprompt: 角色 %s 的%s%s", role, desc, reason)
	}
	info, err := root.Lstat(name)
	if err != nil {
		return Snapshot{}, 0, fmt.Errorf("roleprompt: 角色 %s 无法读取: %w", role, err)
	}
	switch mode := info.Mode(); {
	case mode.IsRegular():
	case mode&fs.ModeSymlink != 0:
		return Snapshot{}, 0, reject("是符号链接")
	default:
		return Snapshot{}, 0, reject("不是普通文件")
	}
	data, err := root.ReadFile(name)
	if err != nil {
		return Snapshot{}, 0, fmt.Errorf("roleprompt: 角色 %s 无法读取: %w", role, err)
	}
	text := string(data)
	switch {
	case !utf8.Valid(data):
		return Snapshot{}, 0, reject("不是有效 UTF-8")
	case strings.IndexByte(text, 0) >= 0:
		return Snapshot{}, 0, reject("包含 NUL")
	case strings.TrimSpace(text) == "":
		return Snapshot{}, 0, reject("内容为空白")
	}
	return newSnapshot(role, text), info.Mode().Perm(), nil
}

// checkRole 拒绝白名单之外的角色，避免把任意路径片段当作文件名。
func checkRole(role string) error {
	if !slices.Contains(roles, role) {
		return fmt.Errorf("roleprompt: 未知角色 %q，可选 %s", role, strings.Join(roles, "、"))
	}
	return nil
}

// openRoot 仅打开调用方给定的受信目录，之后所有读写都被限制在该根之内。
func openRoot(dir, role string) (*os.Root, error) {
	if err := checkRole(role); err != nil {
		return nil, err
	}
	if dir == "" {
		return nil, fmt.Errorf("roleprompt: 角色 %s 未指定目录", role)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("roleprompt: 角色 %s 无法读取: %w", role, err)
	}
	return root, nil
}

// newSnapshot 按原文字节计算摘要，是 Load 与 Save 共用的快照构造。
func newSnapshot(role, text string) Snapshot {
	sum := sha256.Sum256([]byte(text))
	return Snapshot{Role: role, Text: text, SHA256: hex.EncodeToString(sum[:])}
}
