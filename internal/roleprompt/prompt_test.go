package roleprompt

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writePrompt(t *testing.T, dir, role, text string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, role+".txt"), []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestLoadFourRoles(t *testing.T) {
	dir := t.TempDir()
	for _, role := range roles {
		text := "<" + role + "> 你是 {{name}}，<>& 原样保留。\r\n"
		writePrompt(t, dir, role, text)
		got, err := Load(dir, role)
		if err != nil {
			t.Fatalf("%s: %v", role, err)
		}
		sum := sha256.Sum256([]byte(text))
		want := Snapshot{Role: role, Text: text, SHA256: hex.EncodeToString(sum[:])}
		if got != want {
			t.Errorf("%s: 得到 %+v，期望 %+v", role, got, want)
		}
	}
}

func TestLoadSHA256OfKnownContent(t *testing.T) {
	dir := t.TempDir()
	writePrompt(t, dir, "l5", "abc")
	got, err := Load(dir, "l5")
	if err != nil {
		t.Fatal(err)
	}
	const want = "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"
	if got.SHA256 != want {
		t.Errorf("sha256 得到 %s，期望 %s", got.SHA256, want)
	}
}

func TestLoadRejectsUnknownRole(t *testing.T) {
	// 目录不存在：白名单校验必须先于任何文件访问。
	missing := filepath.Join(t.TempDir(), "missing")
	for _, role := range []string{"", "L5", "l5 ", "l6", "l3", "l5.txt", "../l5", "l3-fix/../l5", ".", ".."} {
		_, err := Load(missing, role)
		if err == nil || !strings.Contains(err.Error(), "未知角色") {
			t.Errorf("角色 %q 应被拒绝为未知角色，得到 %v", role, err)
		}
	}
}

func TestLoadRejectsMissingFileAndEmptyDir(t *testing.T) {
	dir := t.TempDir()
	writePrompt(t, dir, "l5", "存在")
	if _, err := Load(dir, "l3-verify"); err == nil || !strings.Contains(err.Error(), "l3-verify") {
		t.Errorf("缺失文件应以角色报错，得到 %v", err)
	}
	if _, err := Load("", "l5"); err == nil {
		t.Error("空目录应被拒绝")
	}
}

func TestLoadRejectsCorruptFiles(t *testing.T) {
	for _, tc := range []struct{ name, text string }{
		{"空白", " \t\r\n\u3000"},
		{"无效 UTF-8", "角色提示\xff"},
		{"NUL", "角色提示\x00"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writePrompt(t, dir, "l3-fix", tc.text)
			_, err := Load(dir, "l3-fix")
			if err == nil {
				t.Fatal("损坏文件应被拒绝")
			}
			if !strings.Contains(err.Error(), "l3-fix") || strings.Contains(err.Error(), "角色提示") {
				t.Errorf("错误应给角色而非正文，得到 %v", err)
			}
		})
	}
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "l5.txt"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(dir, "l5"); err == nil {
		t.Error("目录应被拒绝")
	}
}

func TestLoadRejectsSymlink(t *testing.T) {
	dir := t.TempDir()
	writePrompt(t, dir, "other", "真实内容")
	if err := os.Symlink(filepath.Join(dir, "other.txt"), filepath.Join(dir, "l5.txt")); err != nil {
		t.Skipf("无法创建符号链接: %v", err)
	}
	_, err := Load(dir, "l5")
	if err == nil {
		t.Fatal("符号链接应被拒绝")
	}
	if strings.Contains(err.Error(), "真实内容") {
		t.Errorf("错误不应包含正文，得到 %v", err)
	}
}

func TestSnapshotJSONKeys(t *testing.T) {
	b, err := json.Marshal(Snapshot{Role: "l5", Text: "提示词", SHA256: "00"})
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"role":"l5","text":"提示词","sha256":"00"}`
	if string(b) != want {
		t.Errorf("得到 %s，期望 %s", b, want)
	}
}
