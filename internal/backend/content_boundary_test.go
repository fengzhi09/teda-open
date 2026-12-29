package backend_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"teda/internal/uiprotocol"
)

func listedFile(t *testing.T, h *harness, query string) string {
	t.Helper()
	status, out := h.call(uiprotocol.FuncSourcesList, map[string]any{"resource": "file", "query": query})
	if status != 200 || len(out["items"].([]any)) != 1 {
		t.Fatalf("合成文件未列出: %v", out)
	}
	return out["items"].([]any)[0].(map[string]any)["source_ref"].(string)
}

func TestListedFileChangedToOutsideSymlinkIsRejected(t *testing.T) {
	h := newHarness(t)
	path := filepath.Join(h.ws, "visible.txt")
	if err := os.WriteFile(path, []byte("inside"), 0600); err != nil {
		t.Fatal(err)
	}
	ref := listedFile(t, h, "visible")
	outside := filepath.Join(t.TempDir(), "outside.txt")
	if err := os.WriteFile(outside, []byte("outside-synthetic-canary"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, path); err != nil {
		t.Fatal(err)
	}
	status, out := h.call(uiprotocol.FuncContentView, map[string]any{"source_ref": ref})
	if status == 200 || strings.Contains(outString(out), "outside-synthetic-canary") {
		t.Fatal("候选被替换后读到授权根外内容")
	}
}

func outString(out map[string]any) string {
	if body, ok := out["body"].(string); ok {
		return body
	}
	return ""
}

func TestContentByteProbeAtNewlineBoundary(t *testing.T) {
	h := newHarness(t)
	if err := os.WriteFile(filepath.Join(h.ws, "edge.txt"), []byte(strings.Repeat("a", 256<<10)+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	status, out := h.call(uiprotocol.FuncContentView, map[string]any{"source_ref": listedFile(t, h, "edge")})
	if status != 200 || len(outString(out)) > 256<<10 || out["partial"] != true || out["partial_reason"] == "" {
		t.Fatalf("字节边界未限制或未提示: %v", status)
	}
}

func TestContentLineLimitIsReported(t *testing.T) {
	h := newHarness(t)
	if err := os.WriteFile(filepath.Join(h.ws, "many-lines.txt"), []byte(strings.Repeat("fixture\n", 2001)), 0600); err != nil {
		t.Fatal(err)
	}
	status, out := h.call(uiprotocol.FuncContentView, map[string]any{"source_ref": listedFile(t, h, "many-lines")})
	if status != 200 || out["lines"] != float64(2000) || out["partial"] != true || out["partial_reason"] == "" {
		t.Fatalf("行数边界未限制或未提示: %v", out)
	}
}
