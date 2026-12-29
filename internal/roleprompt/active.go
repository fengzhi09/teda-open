package roleprompt

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
)

// activeRoles 是启用既有业务指引时必需的角色。
var activeRoles = []string{
	"chat", "adviser", "draft-question",
	"diagnostic", "coding-plan", "coding-execute",
}

var optionalRoles = []string{PresalesLanguage, DataDisplay}

type activeSnapshot struct {
	dir    string
	guides map[string]Snapshot
}

var activeGuides atomic.Pointer[activeSnapshot]

// Configure 一次性加载并校验全部角色模板，任一失败都不发布新快照。
func Configure(dir string) error {
	if dir == "" {
		activeGuides.Store(nil)
		return nil
	}
	dir = filepath.Clean(dir)
	if !filepath.IsAbs(dir) {
		return errors.New("roleprompt: 提示词目录必须是绝对路径")
	}
	st, err := os.Lstat(dir)
	if err != nil {
		return errors.New("roleprompt: 无法访问提示词目录")
	}
	// Lstat 不跟随链接，防止受信目录被重定向。
	if st.Mode()&os.ModeSymlink != 0 {
		return errors.New("roleprompt: 提示词目录不能是符号链接")
	}
	if !st.IsDir() {
		return errors.New("roleprompt: 提示词路径不是目录")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return errors.New("roleprompt: 无法打开提示词目录")
	}
	defer root.Close()
	guides := make(map[string]Snapshot, len(activeRoles)+len(optionalRoles))
	for _, role := range slices.Concat(activeRoles, optionalRoles) {
		snap, _, err := readFile(root, role, "模板", role+".md")
		if errors.Is(err, fs.ErrNotExist) {
			if slices.Contains(optionalRoles, role) {
				continue
			}
			return fmt.Errorf("roleprompt: 角色 %q 缺少 %s.md", role, role)
		}
		if err != nil {
			return fmt.Errorf("roleprompt: 角色 %q 模板加载失败", role)
		}
		if err := Validate(snap.Text); err != nil {
			return fmt.Errorf("roleprompt: 角色 %q 模板校验失败", role)
		}
		guides[role] = snap
	}
	activeGuides.Store(&activeSnapshot{dir: dir, guides: guides})
	return nil
}

// WithGuide 返回管理员 Markdown 加固定宿主契约；未配置时原样返回 builtIn。
func WithGuide(role, builtIn string) string {
	active := activeGuides.Load()
	if active == nil {
		return builtIn
	}
	return withGuide(active.guides[role].Text, builtIn)
}

func withGuide(text, builtIn string) string {
	guide := strings.TrimSpace(text)
	if guide == "" {
		return builtIn
	}
	return guide + "\n\n" + builtIn
}
