package roleprompt

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func roleMarkdown(role string) string {
	return "# " + role + "\n\n## 优化方向\n\n- " + role + " 保持简洁\n\n## 检测重点\n\n- " + role + " 覆盖边界"
}

func writeRoleMarkdown(t *testing.T, dir, role, text string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, role+".md"), []byte(text), 0o644); err != nil {
		t.Fatalf("写入角色模板失败: %v", err)
	}
}

func newPromptDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, role := range activeRoles {
		writeRoleMarkdown(t, dir, role, roleMarkdown(role))
	}
	return dir
}

func expectedGuide(role, builtIn string) string {
	return roleMarkdown(role) + "\n\n" + builtIn
}

func resetActiveGuides(t *testing.T) {
	t.Helper()
	t.Cleanup(func() {
		_ = Configure("")
	})
}

func TestWithGuideKeepsPercent(t *testing.T) {
	resetActiveGuides(t)
	dir := newPromptDir(t)
	guide := "# 百分号\n\n## 优化方向\n\n- 保留 100% 与 %s\n\n## 检测重点\n\n- 原样 %d"
	writeRoleMarkdown(t, dir, "chat", guide)
	if err := Configure(dir); err != nil {
		t.Fatal(err)
	}
	builtIn := "内置 50% %v"
	want := guide + "\n\n" + builtIn
	if got := WithGuide("chat", builtIn); got != want {
		t.Fatalf("百分号应原样保留，得到 %q", got)
	}
}

func TestConfigureFreezesAndIsolatesRoleUpdates(t *testing.T) {
	resetActiveGuides(t)
	dir := newPromptDir(t)
	if err := Configure(dir); err != nil {
		t.Fatal(err)
	}
	builtIn := "内置"
	beforeDiagnostic := WithGuide("diagnostic", builtIn)

	updatedChat := "# 新稿\n\n## 优化方向\n\n- 新方向\n\n## 检测重点\n\n- 新重点"
	writeRoleMarkdown(t, dir, "chat", updatedChat)
	if got := WithGuide("chat", builtIn); got != expectedGuide("chat", builtIn) {
		t.Fatalf("重载前应保持旧快照，得到 %q", got)
	}
	if err := Configure(dir); err != nil {
		t.Fatal(err)
	}
	if got := WithGuide("chat", builtIn); got != updatedChat+"\n\n"+builtIn {
		t.Fatalf("重载后应使用新模板，得到 %q", got)
	}
	if got := WithGuide("diagnostic", builtIn); got != beforeDiagnostic {
		t.Fatalf("单角色更新不应影响其他角色，得到 %q", got)
	}
}

func TestConfigureRejectsBadDraftAndKeepsSnapshot(t *testing.T) {
	resetActiveGuides(t)
	dir := newPromptDir(t)
	if err := Configure(dir); err != nil {
		t.Fatal(err)
	}
	builtIn := "内置"
	beforeChat := WithGuide("chat", builtIn)
	beforeDraft := WithGuide("draft-question", builtIn)

	writeRoleMarkdown(t, dir, "chat", "# 新稿\n\n## 优化方向\n\n- 新方向\n\n## 检测重点\n\n- 新重点")
	writeRoleMarkdown(t, dir, "draft-question", "# 坏稿\n\n## 优化方向\n\n- 缺少检测重点")

	err := Configure(dir)
	if err == nil {
		t.Fatal("坏稿应导致配置失败")
	}
	if !strings.Contains(err.Error(), "draft-question") {
		t.Fatalf("错误应指明角色，得到 %v", err)
	}
	if strings.Contains(err.Error(), dir) {
		t.Fatalf("错误不应包含绝对路径，得到 %v", err)
	}
	if got := WithGuide("chat", builtIn); got != beforeChat {
		t.Fatalf("失败后不应发布新快照，得到 %q", got)
	}
	if got := WithGuide("draft-question", builtIn); got != beforeDraft {
		t.Fatalf("失败后坏角色也应保持旧快照，得到 %q", got)
	}
}

func TestConfigureRejectsUnsafeDirs(t *testing.T) {
	resetActiveGuides(t)
	if err := Configure("prompts"); err == nil {
		t.Fatal("相对路径应被拒绝")
	}
	realDir := newPromptDir(t)
	linkDir := filepath.Join(t.TempDir(), "prompts-link")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Fatal(err)
	}
	err := Configure(linkDir)
	if err == nil {
		t.Fatal("符号链接目录应被拒绝")
	}
	if strings.Contains(err.Error(), linkDir) || strings.Contains(err.Error(), realDir) {
		t.Fatalf("错误不应包含绝对路径，得到 %v", err)
	}
}

func TestConfigureOptionalRoles(t *testing.T) {
	for _, role := range []string{PresalesLanguage, DataDisplay} {
		t.Run(role, func(t *testing.T) {
			testConfigureOptionalRole(t, role)
		})
	}
}

func testConfigureOptionalRole(t *testing.T, role string) {
	t.Helper()
	resetActiveGuides(t)
	dir := newPromptDir(t)
	const builtIn = "固定结构和权限"
	for _, name := range []string{role + ".txt", role + ".yaml", "unregistered.md"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(roleMarkdown("额外模板")), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := Configure(dir); err != nil {
		t.Fatal(err)
	}
	if got := WithGuide(role, builtIn); got != builtIn {
		t.Fatalf("六份旧配置或额外材料改变了默认行为: %q", got)
	}
	writeRoleMarkdown(t, dir, role, roleMarkdown(role))
	if err := Configure(dir); err != nil {
		t.Fatal(err)
	}
	want := expectedGuide(role, builtIn)
	writeRoleMarkdown(t, dir, role, "缺少固定标题")
	if got := WithGuide(role, builtIn); got != want {
		t.Fatal("磁盘改稿提前启用")
	}
	if err := Configure(dir); err == nil {
		t.Fatal("错误的可选模板必须阻止发布坏快照")
	}
	path := filepath.Join(dir, role+".md")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("absent.md", path); err != nil {
		t.Fatal(err)
	}
	if err := Configure(dir); err == nil {
		t.Fatal("可选模板的悬空软链必须明确拒绝")
	}
	if got := WithGuide(role, builtIn); got != want {
		t.Fatal("无效配置替换了先前快照")
	}
}
