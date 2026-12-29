package sessioncatalog

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func writeSkill(t *testing.T, dir, frontmatter string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, SkillFileName), []byte(frontmatter), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestListSkillsSurvivesSymlinkLoop(t *testing.T) {
	root := t.TempDir()
	writeSkill(t, filepath.Join(root, "a"), "---\nname: a\n---\n")
	if err := os.Symlink(root, filepath.Join(root, "a", "loop")); err != nil {
		t.Skip("当前环境不支持符号链接")
	}
	result, err := ListSkills(context.Background(), []string{root})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Entries) != 1 {
		t.Fatalf("符号链接循环不应重复列举，实际 %d 条", len(result.Entries))
	}
}

func TestListSkillsIgnoresMissingRoot(t *testing.T) {
	result, err := ListSkills(context.Background(), []string{filepath.Join(t.TempDir(), "nope")})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Entries) != 0 {
		t.Fatalf("缺失根目录不应产生条目，实际 %d", len(result.Entries))
	}
}
