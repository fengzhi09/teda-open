package roleprompt

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// promptBody 拼出一段带必需标题的合法正文。
func promptBody(extra string) string {
	return "# 提示词\n\n## 优化方向\n\n" + extra + "\n\n## 检测重点\n\n- 不越权\n"
}

// expectedSHA 返回 Save 所需的 expected 摘要。
func expectedSHA(role, text string) string {
	return newSnapshot(role, text).SHA256
}

func seedFile(t *testing.T, name, text string) {
	t.Helper()
	if err := os.WriteFile(name, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

func mustSave(t *testing.T, dir, role, expected, text string) Snapshot {
	t.Helper()
	snap, err := Save(context.Background(), dir, role, expected, text)
	if err != nil {
		t.Fatalf("Save(%s) 意外失败: %v", role, err)
	}
	return snap
}

func assertConflict(t *testing.T, dir, role, expected, text, why string) {
	t.Helper()
	if _, err := Save(context.Background(), dir, role, expected, text); !errors.Is(err, ErrConflict) {
		t.Errorf("%s: 应返回 ErrConflict，得到 %v", why, err)
	}
}

func TestSavePersistsMarkdown(t *testing.T) {
	dir := t.TempDir()
	text := promptBody("精简")
	snap := mustSave(t, dir, "chat", "", text)
	if want := newSnapshot("chat", text); snap != want {
		t.Fatalf("Save 返回 %+v，期望 %+v", snap, want)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "chat.md")); err != nil || string(got) != text {
		t.Fatalf("chat.md 未原样落盘: %q, %v", got, err)
	}
	if load, err := Load(dir, "chat"); err != nil || load != snap {
		t.Fatalf("Load 得到 %+v, %v，期望 %+v", load, err, snap)
	}
	if _, err := os.Stat(filepath.Join(dir, "chat.txt")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Save 不应写 .txt: %v", err)
	}
}

func TestSaveStaleExpectedConflicts(t *testing.T) {
	dir := t.TempDir()
	oldText := promptBody("旧")
	seedFile(t, filepath.Join(dir, "l5.md"), oldText)
	cur, err := Load(dir, "l5")
	if err != nil {
		t.Fatal(err)
	}

	assertConflict(t, dir, "l5", expectedSHA("l5", promptBody("别的")), promptBody("新"), "摘要过期")
	assertConflict(t, dir, "l5", "", promptBody("新"), "已有文件却声明不存在")
	assertConflict(t, dir, "adviser", cur.SHA256, promptBody("新"), "文件不存在却带摘要")

	if got, err := os.ReadFile(filepath.Join(dir, "l5.md")); err != nil || string(got) != oldText {
		t.Fatalf("冲突不应改动当前文件: %q, %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "adviser.md")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("冲突不应新建文件: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, historyDir)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("冲突不应产生历史: %v", err)
	}
}

func TestSaveConcurrentOnlyOneWins(t *testing.T) {
	dir := t.TempDir()
	seedFile(t, filepath.Join(dir, "l5.md"), promptBody("旧"))
	cur, err := Load(dir, "l5")
	if err != nil {
		t.Fatal(err)
	}

	var (
		wg     sync.WaitGroup
		mu     sync.Mutex
		winner string
		wins   int
	)
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			text := promptBody("版本" + strconv.Itoa(i))
			_, err := Save(context.Background(), dir, "l5", cur.SHA256, text)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				wins++
				winner = text
			case !errors.Is(err, ErrConflict):
				t.Errorf("并发保存应成功或冲突，得到 %v", err)
			}
		}()
	}
	wg.Wait()

	if wins != 1 {
		t.Fatalf("同一 expected 只应有一个保存成功，实际 %d 个", wins)
	}
	if got, err := Load(dir, "l5"); err != nil || got.Text != winner {
		t.Fatalf("落盘内容应等于胜出的版本: %+v, %v", got, err)
	}
	if history, err := History(dir, "l5"); err != nil || len(history) != 1 || history[0].Text != cur.Text {
		t.Fatalf("历史应只有被替换的旧正文: %+v, %v", history, err)
	}
}

func TestSaveAndHistoryRejectUnknownRole(t *testing.T) {
	dir := t.TempDir()
	for _, role := range []string{"root", "", "l5.md", "../l5"} {
		if _, err := Load(dir, role); err == nil || !strings.Contains(err.Error(), "未知角色") {
			t.Errorf("Load(%q) 应拒绝未知角色，得到 %v", role, err)
		}
		if _, err := Save(context.Background(), dir, role, "", promptBody("x")); err == nil || !strings.Contains(err.Error(), "未知角色") {
			t.Errorf("Save(%q) 应拒绝未知角色，得到 %v", role, err)
		}
		if _, err := History(dir, role); err == nil || !strings.Contains(err.Error(), "未知角色") {
			t.Errorf("History(%q) 应拒绝未知角色，得到 %v", role, err)
		}
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatalf("未知角色不应产生任何文件: %v, %v", entries, err)
	}
}

func TestSaveRefusesUnreadableCurrentFile(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "coding-plan.md"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := Save(context.Background(), dir, "coding-plan", "", promptBody("新")); err == nil || !strings.Contains(err.Error(), "不是普通文件") {
		t.Fatalf("当前文件是目录时应拒绝保存: %v", err)
	}

	name := filepath.Join(dir, "adviser.md")
	for _, text := range []string{"\xff", "a\x00b", " \n"} {
		seedFile(t, name, text)
		if _, err := Save(context.Background(), dir, "adviser", "", promptBody("新")); err == nil || errors.Is(err, ErrConflict) {
			t.Errorf("当前文件 %q 损坏时应拒绝保存，得到 %v", text, err)
		}
	}
	if got, err := os.ReadFile(name); err != nil || string(got) != " \n" {
		t.Fatalf("拒绝保存时不应改动当前文件: %q, %v", got, err)
	}
}

func TestSaveRejectsInvalidText(t *testing.T) {
	dir := t.TempDir()
	bad := []struct{ name, text string }{
		{"空白", " \n\t"},
		{"缺少检测重点", "## 优化方向\n\n内容\n"},
		{"缺少优化方向", "## 检测重点\n\n内容\n"},
		{"优化方向下无内容", "## 优化方向\n\n## 检测重点\n\n内容\n"},
		{"检测重点下无内容", "## 优化方向\n\n内容\n\n## 检测重点\n\n  \n"},
		{"优化方向重复", "## 优化方向\n\n一\n\n## 优化方向\n\n二\n\n## 检测重点\n\n三\n"},
		{"标题未独立成行", "前缀 ## 优化方向\n\n## 检测重点\n\n内容\n"},
		{"三级标题不算", "### 优化方向\n\n内容\n\n## 检测重点\n\n内容\n"},
		{"无效 UTF-8", "## 优化方向\n\n\xff\n\n## 检测重点\n\n内容\n"},
		{"含 NUL", "## 优化方向\n\n\x00\n\n## 检测重点\n\n内容\n"},
	}
	for _, tc := range bad {
		if _, err := Save(context.Background(), dir, "l5", "", tc.text); err == nil {
			t.Errorf("%s: 应被拒绝", tc.name)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "l5.md")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("被拒绝的正文不应落盘: %v", err)
	}

	good := map[string]string{
		"CRLF":     strings.ReplaceAll(promptBody("x"), "\n", "\r\n"),
		"顺序调换":     "## 检测重点\n\n内容\n\n## 优化方向\n\n内容\n",
		"夹有其他二级标题": "## 优化方向\n\n内容\n\n## 备注\n\n备注\n\n## 检测重点\n\n内容\n",
	}
	for name, text := range good {
		t.Run(name, func(t *testing.T) {
			mustSave(t, dir, "l5", "", text)
			if err := os.Remove(filepath.Join(dir, "l5.md")); err != nil {
				t.Fatal(err)
			}
		})
	}
}
