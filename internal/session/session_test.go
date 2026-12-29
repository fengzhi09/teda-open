package session

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func writeLog(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func jsonLines(t *testing.T, rows []map[string]any) string {
	t.Helper()
	var b strings.Builder
	for _, row := range rows {
		data, err := json.Marshal(row)
		if err != nil {
			t.Fatal(err)
		}
		b.Write(data)
		b.WriteString("\n")
	}
	return b.String()
}

func fileHash(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func hasGap(s *Snapshot, keyword string) bool {
	for _, g := range s.Gaps {
		if strings.Contains(g.Message, keyword) {
			return true
		}
	}
	return false
}

func TestOpenKeepsSourceUnchanged(t *testing.T) {
	path := writeLog(t, "ro.jsonl", jsonLines(t, []map[string]any{{"type": "session_meta", "payload": map[string]any{"id": "x"}}}))
	before := fileHash(t, path)
	if _, err := Open(path); err != nil {
		t.Fatal(err)
	}
	if after := fileHash(t, path); after != before {
		t.Fatal("只读打开不应改动源文件")
	}
}

func TestOpenRejectsFIFOQuickly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pipe.jsonl")
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Skip("当前环境不支持 FIFO")
	}
	done := make(chan error, 1)
	go func() {
		_, err := Open(path)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("FIFO 应被拒绝")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("FIFO 应在有限时间内被拒绝")
	}
}

func TestSafeTextStripsTerminalSequences(t *testing.T) {
	clean := SafeText("a\x1b[31mred\x1b[0m\x1b]0;title\x07\x1bPq;data\x1b\\b\x9bc\x07")
	for _, bad := range []string{"\x1b", "\x07", "\x9b"} {
		if strings.Contains(clean, bad) {
			t.Fatalf("控制序列未清洗：%q", clean)
		}
	}
	if !strings.Contains(clean, "red") || !strings.Contains(clean, "b") {
		t.Fatalf("普通文本应保留：%q", clean)
	}
}
