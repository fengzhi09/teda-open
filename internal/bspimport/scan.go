package bspimport

import (
	"context"
	"errors"

	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"teda/internal/sessioncatalog"
)

const (
	maxItems      = sessioncatalog.MaxSkillEntries
	maxFilesBytes = 768 << 10
)

type scanner struct {
	Result
	ctx     context.Context
	seen    map[string]bool
	visited int
	inspect func(Item, map[string]any)
}

func (s *scanner) warn(warning string) {
	if !slices.Contains(s.Warnings, warning) {
		s.Warnings = append(s.Warnings, warning)
	}
}

// Scan 由调用者显式选择本机已登记来源或直接提供文件内容，浏览器传来的名字永不参与打开文件。
func Scan(ctx context.Context, workspace string, uploads []File, local bool) (Result, error) {
	s := &scanner{Result: Result{Items: []Item{}, Warnings: []string{}}, ctx: ctx, seen: map[string]bool{}}
	if len(uploads) > maxItems {
		return Result{}, errors.New("文件过多，请分批选择。")
	}
	var total int
	for n, file := range uploads {
		total += len(file.Text)
		if total > maxFilesBytes {
			return Result{}, errors.New("文件总量超过 768 KiB，请分批选择。")
		}
		if !safeLabel(file.Name) || file.Name == "." || file.Name == ".." {
			return Result{}, errors.New("只能传入不含路径的文件名称。")
		}
		if err := ctx.Err(); err != nil {
			return Result{}, err
		}
		s.add(file, "upload:"+strconv.Itoa(n)+":"+file.Name, false)
	}
	if local {
		s.local(workspace, false)
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	s.markConflicts()
	return s.Result, nil
}

func (s *scanner) add(file File, origin string, local bool) {
	ext := strings.ToLower(filepath.Ext(file.Name))
	invalid := func() {
		s.warn("已跳过无法识别、字段不安全或格式不正确的条目，请核对来源。")
	}
	if !utf8.ValidString(file.Text) || strings.ContainsRune(file.Text, 0) {
		invalid()
		return
	}
	emit := func(i Item, ok bool) {
		if !ok {
			invalid()
			return
		}
		if len(s.Items) >= maxItems {
			s.warn("最多展示 500 项，请缩小来源范围。")
			return
		}
		i.ID = digest(origin + "\x00" + i.Kind + "\x00" + i.Name)
		if s.seen[i.ID] {
			return
		}
		s.seen[i.ID] = true
		i.Source = file.Name
		i.Local = local
		s.Items = append(s.Items, i)
	}
	switch ext {
	case ".md":
		if len(file.Text) > sessioncatalog.MaxSkillFileBytes {
			s.warn("部分技能文件超过 64 KiB，已跳过。")
			return
		}
		emit(skill(file))
	case ".json", ".toml", ".yaml", ".yml":
		group, ok := servers(file, ext)
		if !ok {
			invalid()
			return
		}
		for _, k := range slices.Sorted(maps.Keys(group)) {
			if s.ctx.Err() != nil {
				return
			}
			if len(s.Items) >= maxItems {
				s.warn("最多展示 500 项，请缩小来源范围。")
				return
			}
			item, valid := server(k, group[k])
			if local && valid && item.Status == "ready" && s.inspect != nil {
				item.ID = digest(origin + "\x00mcp\x00" + item.Name)
				s.inspect(item, group[k].(map[string]any))
			}
			emit(item, valid)
		}
	default:
		invalid()
	}
}

func (s *scanner) markConflicts() {
	// 相同内容优先保留可从本机重新定位的引用。
	slices.SortStableFunc(s.Items, func(a, b Item) int {
		if a.Local == b.Local {
			return 0
		}
		if a.Local {
			return -1
		}
		return 1
	})
	first := map[string]int{}
	for n := range s.Items {
		i := &s.Items[n]
		if i.Status == "disabled" {
			continue
		}
		name := i.Kind + "\x00" + strings.ToLower(i.Name)
		if _, ok := first[name+"\x00"+i.SHA256]; ok {
			i.Status, i.Reason = "duplicate", "同批存在相同内容，仅保留首项。"
			continue
		}
		first[name+"\x00"+i.SHA256] = n
		if prev, ok := first[name]; ok {
			i.Status, i.Reason = "conflict", "同名条目内容不同，请手动选择。"
			s.Items[prev].Status, s.Items[prev].Reason = i.Status, i.Reason
		} else {
			first[name] = n
		}
	}
}

// LocalMCP 复核已有依赖时只读取登记的 MCP 配置，不枚举技能。
func LocalMCP(ctx context.Context, workspace string) (Result, error) {
	s := &scanner{Result: Result{Items: []Item{}, Warnings: []string{}}, ctx: ctx, seen: map[string]bool{}}
	s.local(workspace, true)
	s.markConflicts()
	return s.Result, ctx.Err()
}

func (s *scanner) local(workspace string, mcpOnly bool) {
	home, _ := os.UserHomeDir()
	for _, spec := range []struct {
		key               string
		skills            bool
		project, personal []string
	}{
		{"TEDA_MCP_CONFIGS", false, []string{".mcp.json", "mcp.json"}, []string{".mcp.json", ".codex/config.toml"}},
		{"TEDA_SKILL_ROOTS", true, []string{".agents/skills"}, []string{".agents/skills", ".codex/skills"}},
	} {
		if mcpOnly && spec.skills {
			continue
		}
		if explicit, ok := os.LookupEnv(spec.key); ok {
			for n, p := range filepath.SplitList(explicit) {
				if n >= sessioncatalog.MaxSkillRoots {
					s.warn("登记来源过多，部分未读取。")
					break
				}
				if p == "" {
					continue
				}
				if !filepath.IsAbs(p) {
					s.warn("后台登记来源应使用绝对路径。")
					continue
				}
				base, rel := filepath.Dir(p), filepath.Base(p)
				if spec.skills {
					base, rel = p, "."
				}
				s.open(base, rel, spec.skills)
			}
			continue
		}
		for _, rel := range spec.project {
			s.open(workspace, filepath.FromSlash(rel), spec.skills)
		}
		for _, rel := range spec.personal {
			s.open(home, filepath.FromSlash(rel), spec.skills)
		}
	}
}

func (s *scanner) open(base, rel string, skills bool) {
	if !filepath.IsAbs(base) || s.ctx.Err() != nil {
		return
	}
	info, err := os.Lstat(base)
	if os.IsNotExist(err) {
		return
	}
	if err != nil || !info.IsDir() {
		s.warn("部分来源不是可用目录。")
		return
	}
	r, err := os.OpenRoot(base)
	if err != nil {
		s.warn("部分本机来源不可读。")
		return
	}
	defer r.Close()
	prefix := "."
	for _, name := range strings.Split(rel, string(os.PathSeparator)) {
		prefix = filepath.Join(prefix, name)
		st, e := r.Lstat(prefix)
		if os.IsNotExist(e) {
			return
		}
		if e != nil || st.Mode()&os.ModeSymlink != 0 {
			s.warn("部分本机来源不可读或含符号链接。")
			return
		}
	}
	if skills {
		s.walk(r, base, rel, 0)
	} else {
		s.read(r, base, rel, maxFilesBytes)
	}
}

// 复用目录预算，区别于元数据列表，读正文时不跟随符号链接。
func (s *scanner) walk(r *os.Root, base, rel string, depth int) {
	const maxVisited = 8192
	if s.ctx.Err() != nil {
		return
	}
	if depth > sessioncatalog.MaxSkillDepth || s.visited >= maxVisited || len(s.Items) >= maxItems {
		s.warn("扫描达到目录深度或数量限制，请缩小范围。")
		return
	}
	f, err := r.Open(rel)
	if err != nil {
		s.warn("部分本机技能目录无法读取。")
		return
	}
	entries, err := f.ReadDir(maxVisited - s.visited + 1)
	f.Close()
	if err != nil && !errors.Is(err, io.EOF) {
		s.warn("部分本机技能目录无法读取。")
		return
	}
	if len(entries) > maxVisited-s.visited {
		s.warn("目录条目过多，请缩小范围。")
		return
	}
	s.visited += len(entries)
	slices.SortFunc(entries, func(a, b os.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
	for _, entry := range entries {
		if s.ctx.Err() != nil {
			return
		}
		next := filepath.Join(rel, entry.Name())
		switch {
		case entry.Type()&os.ModeSymlink != 0:
			s.warn("扫描时跳过了符号链接。")
		case entry.IsDir():
			s.walk(r, base, next, depth+1)
		case entry.Name() == sessioncatalog.SkillFileName:
			s.read(r, base, next, sessioncatalog.MaxSkillFileBytes)
		}
	}
}

func (s *scanner) read(r *os.Root, base, rel string, maxBytes int64) {
	if len(s.Items) >= maxItems {
		s.warn("最多展示 500 项，请缩小来源范围。")
		return
	}
	name := filepath.Base(rel)
	skip := func() { s.warn("跳过了非普通文件、超限文件或不可安全读取的来源。") }
	st, err := r.Lstat(rel)
	if err != nil || !safeLabel(name) || !st.Mode().IsRegular() || st.Size() > maxBytes || !singleLink(st) {
		skip()
		return
	}
	f, err := r.Open(rel)
	if err != nil {
		skip()
		return
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(st, opened) || !singleLink(opened) {
		skip()
		return
	}
	b, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil || int64(len(b)) > maxBytes {
		skip()
		return
	}
	s.add(File{name, string(b)}, "host:"+filepath.Join(base, rel), true)
}
