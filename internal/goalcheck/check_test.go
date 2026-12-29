package goalcheck

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func checkAssertions() []Assertion {
	return []Assertion{
		{Kind: KindFileContains, Path: "README.md", Text: "ALPHA"},
		{Kind: KindFileNotContains, Path: "README.md", Text: "BETA"},
		{Kind: KindJSONEquals, Path: "package.json", JSONPath: []string{"name"}, Value: json.RawMessage(`"demo"`)},
		{Kind: KindFileRefs, Path: "refs.json", JSONPath: []string{"files"}},
	}
}

func TestValidateAssertionsAcceptsFixedData(t *testing.T) {
	if err := ValidateAssertions(checkAssertions()); err != nil {
		t.Fatalf("合法断言被拒绝: %v", err)
	}
	if err := ValidateAssertions(nil); err != nil {
		t.Fatalf("空断言应合法: %v", err)
	}
}

func TestValidateAssertionsRejectsNonData(t *testing.T) {
	cases := []struct {
		name string
		a    Assertion
		want string
	}{
		{"empty_kind", Assertion{Path: "a.txt"}, "类型"},
		{"unknown_kind", Assertion{Kind: "shell", Path: "a.txt"}, "类型"},
		{"absolute_path", Assertion{Kind: KindFileContains, Path: "/etc/passwd", Text: "x"}, "路径"},
		{"dotdot_path", Assertion{Kind: KindFileContains, Path: "../a.txt", Text: "x"}, "路径"},
		{"backslash_path", Assertion{Kind: KindFileContains, Path: "a\\b.txt", Text: "x"}, "路径"},
		{"empty_text", Assertion{Kind: KindFileContains, Path: "a.txt"}, "文本"},
		{"json_missing_value", Assertion{Kind: KindJSONEquals, Path: "a.json", JSONPath: []string{"k"}}, "value"},
		{"json_path_backslash", Assertion{Kind: KindJSONEquals, Path: "a.json", JSONPath: []string{"a\\b"}, Value: json.RawMessage(`1`)}, "json_path"},
		{"refs_missing_path", Assertion{Kind: KindFileRefs, Path: "a.json"}, "json_path"},
		{"export_with_json_path", Assertion{Kind: KindJSExportEquals, Path: "a.js", Text: "f", JSONPath: []string{"k"}, Value: json.RawMessage(`{"args":[],"expected":0}`)}, "json_path"},
		{"export_bad_module", Assertion{Kind: KindJSExportEquals, Path: "a.txt", Text: "f", Value: json.RawMessage(`{"args":[],"expected":0}`)}, "模块"},
		{"export_bad_value", Assertion{Kind: KindJSExportEquals, Path: "a.js", Text: "f", Value: json.RawMessage(`{"args":[],"expected":9007199254740993}`)}, "最短十进制"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateAssertions([]Assertion{tc.a})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("预期拒绝并包含 %q，实际 err=%v", tc.want, err)
			}
		})
	}
}

func TestValidateAssertionsRejectsOversizedSetsAndNames(t *testing.T) {
	tooMany := make([]Assertion, 257)
	for i := range tooMany {
		tooMany[i] = Assertion{Kind: KindFileContains, Path: "a.txt", Text: "x"}
	}
	if err := ValidateAssertions(tooMany); err == nil || !strings.Contains(err.Error(), "数量过多") {
		t.Fatalf("超量断言未被拒绝: %v", err)
	}
	long := Assertion{Kind: KindFileContains, Name: strings.Repeat("n", 129), Path: "a.txt", Text: "x"}
	if err := ValidateAssertions([]Assertion{long}); err == nil || !strings.Contains(err.Error(), "名称过长") {
		t.Fatalf("超长名称未被拒绝: %v", err)
	}
	longText := Assertion{Kind: KindFileContains, Path: "a.txt", Text: strings.Repeat("x", 4097)}
	if err := ValidateAssertions([]Assertion{longText}); err == nil || !strings.Contains(err.Error(), "文本") {
		t.Fatalf("超长文本未被拒绝: %v", err)
	}
}

func TestAssertionPathsDedupesAndSorts(t *testing.T) {
	got := AssertionPaths([]Assertion{
		{Path: "b.txt"}, {Path: "a.txt"}, {Path: "b.txt"}, {Path: "c/d.txt"},
	})
	if strings.Join(got, ",") != "a.txt,b.txt,c/d.txt" {
		t.Fatalf("AssertionPaths = %v", got)
	}
	if paths := AssertionPaths(nil); len(paths) != 0 {
		t.Fatalf("空断言应无路径: %v", paths)
	}
}

func TestFilesIsPureAndDoesNotTouchDisk(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "checks")
	files, err := Files(checkAssertions())
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 2 {
		t.Fatalf("files: %v", files)
	}
	if _, err := os.Lstat(target); !os.IsNotExist(err) {
		t.Fatalf("Files 不得创建目录: %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("Files 触碰了磁盘: %v %v", entries, err)
	}
}

func TestFilesRejectsInvalidAssertions(t *testing.T) {
	if _, err := Files([]Assertion{{Kind: "run", Path: "a.txt"}}); err == nil {
		t.Fatal("非法断言不应生成固定资料")
	}
	bad := []Assertion{{Kind: KindJSExportEquals, Path: "a.txt", Text: "f", Value: json.RawMessage(`{"args":[],"expected":0}`)}}
	if _, err := Files(bad); err == nil {
		t.Fatal("非法 js_export_equals 不应生成固定资料")
	}
}

func TestSpecCanonicalizesValuesAndKeepsNumberLiteral(t *testing.T) {
	a := []Assertion{{Kind: KindJSONEquals, Path: "a.json", JSONPath: []string{"k"}, Value: json.RawMessage(`{ "b" : 1 , "a" : 2 }`)}}
	first, err := Spec(a)
	if err != nil {
		t.Fatal(err)
	}
	second, err := Spec(a)
	if err != nil {
		t.Fatal(err)
	}
	if first != second || !strings.Contains(first, `"a":2,"b":1`) {
		t.Fatalf("SPEC 未规范化或摘要不稳定: %q", first)
	}
	num := []Assertion{{Kind: KindJSExportEquals, Path: "a.js", Text: "f", Value: json.RawMessage(`{"args":[],"expected":9007199254740992}`)}}
	spec, err := Spec(num)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(spec, "9007199254740992") {
		t.Fatalf("SPEC 丢失大整数字面量: %q", spec)
	}
}

func TestIdentifyFixedFilesRejectsTampering(t *testing.T) {
	files, err := Files(checkAssertions())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := IdentifyFixedFiles(files); !ok {
		t.Fatal("原始固定资料应被识别")
	}
	mutations := map[string]func(map[string][]byte){
		"extra_file":     func(m map[string][]byte) { m["extra.js"] = []byte("x") },
		"missing_loader": func(m map[string][]byte) { delete(m, ExportLoaderFile) },
		"missing_check":  func(m map[string][]byte) { delete(m, CheckFile) },
		"modified_loader": func(m map[string][]byte) {
			m[ExportLoaderFile] = append([]byte(nil), m[ExportLoaderFile]...)
			m[ExportLoaderFile][0] = 'X'
		},
		"marker_gone": func(m map[string][]byte) { m[CheckFile] = []byte("process.exit(0);\n") },
		"marker_twice": func(m map[string][]byte) {
			m[CheckFile] = []byte(strings.Replace(string(m[CheckFile]), "const fs", SpecMarker+"const fs", 1))
		},
		"custom_script": func(m map[string][]byte) {
			m[CheckFile] = []byte(strings.Replace(string(m[CheckFile]), "const fs = require('fs');", "const fs = require('fs'); process.exit(0);", 1))
		},
		"invalid_spec": func(m map[string][]byte) {
			m[CheckFile] = []byte(strings.Replace(string(m[CheckFile]), "file_contains", "shell", 1))
		},
	}
	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			copied := map[string][]byte{}
			for k, v := range files {
				copied[k] = append([]byte(nil), v...)
			}
			mutate(copied)
			if _, ok := IdentifyFixedFiles(copied); ok {
				t.Fatalf("被篡改的固定资料不得识别为自动资料")
			}
		})
	}
}

func TestCanonicalAssertionsCopiesInput(t *testing.T) {
	in := []Assertion{{Kind: KindFileContains, Name: "  n  ", Path: "a.txt", Text: "x"}}
	out, err := CanonicalAssertions(in)
	if err != nil {
		t.Fatal(err)
	}
	if out[0].Name != "n" || in[0].Name != "  n  " {
		t.Fatalf("规范化不得改写输入: in=%q out=%q", in[0].Name, out[0].Name)
	}
}
