package sessioncatalog

import (
	"bufio"
	"context"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// Skill 元数据目录的预算上限：只读 SKILL.md 元数据，不加载也不执行技能。
const (
	// MaxSkillEntries 是一次列举最多保留的条目数。
	MaxSkillEntries = 500
	// MaxSkillDepth 是从根目录起算的最大目录层数。
	MaxSkillDepth = 6
	// MaxSkillRoots 是最多处理的根目录数。
	MaxSkillRoots = 16
	// MaxSkillFileBytes 是读取单个 SKILL.md 的上限。
	MaxSkillFileBytes = 64 << 10
	// SkillFileName 是技能元数据文件名。
	SkillFileName = "SKILL.md"
)

// SkillEntry 是一个技能的只读元数据。Path 是 SKILL.md 的稳定路径，Dir 是其所在目录。
type SkillEntry struct {
	Name string
	Path string
	Dir  string
	Root string
}

// SkillResult 是一次有界列举的结果；Truncated 表示可能不全，Partial 给出缺口原因。
type SkillResult struct {
	Entries   []SkillEntry
	Truncated bool
	Partial   string
}

// DefaultSkillRoots 返回默认根目录：项目 .agents/skills、HOME/.agents/skills、HOME/.codex/skills。
// 不扫家目录，也不扫整个插件缓存目录。
func DefaultSkillRoots() []string {
	roots := []string{}
	if cwd, err := os.Getwd(); err == nil {
		roots = append(roots, filepath.Join(cwd, ".agents", "skills"))
	}
	if home, err := os.UserHomeDir(); err == nil {
		roots = append(roots, filepath.Join(home, ".agents", "skills"), filepath.Join(home, ".codex", "skills"))
	}
	return roots
}

// SkillRootsFromEnv 读取显式配置的 TEDA_SKILL_ROOTS；未设置时返回默认根目录。
func SkillRootsFromEnv() []string {
	raw := strings.TrimSpace(os.Getenv("TEDA_SKILL_ROOTS"))
	if raw == "" {
		return DefaultSkillRoots()
	}
	roots := []string{}
	for _, part := range strings.Split(raw, string(os.PathListSeparator)) {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			roots = append(roots, trimmed)
		}
	}
	return roots
}

// ListSkills 在给定根目录下做有界只读列举：符号链接受控解析，已访问的真实目录不会重复进入，
// 因此不会无限递归。只读取 SKILL.md 的 frontmatter 名称，不执行任何技能指令。
func ListSkills(ctx context.Context, roots []string) (SkillResult, error) {
	result := SkillResult{}
	visited := map[string]bool{}
	seen := map[string]bool{}
	if len(roots) > MaxSkillRoots {
		roots = roots[:MaxSkillRoots]
		result.Truncated = true
		result.Partial = "根目录超过预算 " + strconv.Itoa(MaxSkillRoots) + " 个，多余的未读取"
	}
	mark := func(reason string) {
		result.Truncated = true
		if result.Partial == "" {
			result.Partial = reason
		}
	}
	for _, root := range roots {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		abs, err := filepath.Abs(root)
		if err != nil {
			mark("根目录 " + root + " 无法解析，结果可能不全")
			continue
		}
		info, err := os.Stat(abs)
		if err != nil || !info.IsDir() {
			continue
		}
		stack := []string{abs}
		for len(stack) > 0 {
			if err := ctx.Err(); err != nil {
				return result, err
			}
			dir := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			real, err := filepath.EvalSymlinks(dir)
			if err != nil {
				mark("目录 " + dir + " 无法解析符号链接，结果可能不全")
				continue
			}
			if visited[real] {
				continue
			}
			visited[real] = true
			depth := depthOf(abs, dir)
			items, err := os.ReadDir(dir)
			if err != nil {
				mark("目录 " + dir + " 无法读取，结果可能不全")
				continue
			}
			for _, item := range items {
				name := item.Name()
				full := filepath.Join(dir, name)
				if name == SkillFileName {
					entry := skillEntry(full, dir, abs)
					if seen[entry.Path] {
						continue
					}
					seen[entry.Path] = true
					result.Entries = append(result.Entries, entry)
					if len(result.Entries) >= MaxSkillEntries {
						mark("达到条目预算 " + strconv.Itoa(MaxSkillEntries) + " 条，结果可能不全")
						stack = nil
						break
					}
					continue
				}
				if item.Type()&os.ModeSymlink != 0 {
					info, statErr := os.Stat(full)
					if statErr != nil || !info.IsDir() {
						continue
					}
				} else if !item.IsDir() {
					continue
				}
				if depth+1 > MaxSkillDepth {
					mark("超过深度预算 " + strconv.Itoa(MaxSkillDepth) + " 层的目录未进入，结果可能不全")
					continue
				}
				stack = append(stack, full)
			}
		}
	}
	sort.Slice(result.Entries, func(i, j int) bool {
		if result.Entries[i].Name != result.Entries[j].Name {
			return result.Entries[i].Name < result.Entries[j].Name
		}
		return result.Entries[i].Path < result.Entries[j].Path
	})
	return result, nil
}

// skillEntry 读取 frontmatter 的 name；缺失时使用目录 basename。Path 保持稳定，不做规范化改写。
func skillEntry(path, dir, root string) SkillEntry {
	return SkillEntry{
		Name: sanitize(skillName(path, filepath.Base(dir)), MaxTitleRunes),
		Path: path,
		Dir:  dir,
		Root: root,
	}
}

func skillName(path, fallback string) string {
	handle, err := os.Open(path)
	if err != nil {
		return fallback
	}
	defer handle.Close()
	reader := bufio.NewReaderSize(handle, 4096)
	first, err := reader.ReadString('\n')
	if err != nil && first == "" {
		return fallback
	}
	if strings.TrimRight(first, "\r\n") != "---" {
		return fallback
	}
	read := len(first)
	for read < MaxSkillFileBytes {
		line, err := reader.ReadString('\n')
		read += len(line)
		trimmed := strings.TrimRight(line, "\r\n")
		if trimmed == "---" {
			break
		}
		if err != nil {
			break
		}
		key, value, ok := strings.Cut(trimmed, ":")
		if !ok || strings.TrimSpace(key) != "name" {
			continue
		}
		value = strings.TrimSpace(value)
		value = strings.Trim(value, "\"'")
		if value != "" {
			return value
		}
	}
	return fallback
}

var errSkillRoot = errors.New("技能根目录不可用")
