package goalcheck

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"
)

// legacyDev5Fixture 是 dev.5（8075579）固定 check.js 模板的测试夹具，只用于验证旧版资料身份识别；
// 测试从不执行它，生产代码只保留其 SHA-256。
func legacyDev5Fixture(t *testing.T) []byte {
	t.Helper()
	data, err := os.ReadFile("testdata/legacy_dev5_check.js")
	if err != nil {
		t.Fatalf("读取 dev.5 测试夹具失败: %v", err)
	}
	return data
}

// legacyDev5Spec 按 dev.5 的 prepareCheckSpec 规则生成 SPEC：名称去空白，value 经 any 规范化。
func legacyDev5Spec(t *testing.T, assertions []Assertion) string {
	t.Helper()
	normalized := append([]Assertion(nil), assertions...)
	for i := range normalized {
		normalized[i].Name = strings.TrimSpace(normalized[i].Name)
		if len(normalized[i].Value) > 0 {
			var v any
			if err := json.Unmarshal(normalized[i].Value, &v); err != nil {
				t.Fatalf("旧版 value 不是合法 JSON: %v", err)
			}
			canonical, err := json.Marshal(v)
			if err != nil {
				t.Fatalf("旧版 value 规范化失败: %v", err)
			}
			normalized[i].Value = canonical
		}
	}
	raw, err := json.Marshal(struct {
		Assertions []Assertion `json:"assertions"`
	}{normalized})
	if err != nil {
		t.Fatalf("旧版 SPEC 生成失败: %v", err)
	}
	spec := string(raw)
	spec = strings.ReplaceAll(spec, "\u2028", "\\u2028")
	spec = strings.ReplaceAll(spec, "\u2029", "\\u2029")
	return spec
}

// legacyDev5Check 生成与 dev.5 写盘结果逐字节一致的 check.js。
func legacyDev5Check(t *testing.T, assertions []Assertion) []byte {
	t.Helper()
	script := strings.Replace(string(legacyDev5Fixture(t)), "/*SPEC*/ null", legacyDev5Spec(t, assertions), 1)
	if strings.Contains(script, "/*SPEC*/") {
		t.Fatal("生成的旧版 check.js 仍含 SPEC 占位符")
	}
	return []byte(script)
}

func TestLegacyDev5FixtureMatchesVerifiedTemplateDigest(t *testing.T) {
	data := legacyDev5Fixture(t)
	if !strings.Contains(string(data), "/*SPEC*/ null") {
		t.Fatal("测试夹具缺少旧版占位行")
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != LegacyCheckScriptSHA256 {
		t.Fatalf("dev.5 测试夹具摘要不符: %s", hex.EncodeToString(sum[:]))
	}
	spec, ok := IdentifyLegacyCheckFile(legacyDev5Check(t, []Assertion{{Kind: KindFileContains, Path: "README.md", Text: "ok"}}))
	if !ok {
		t.Fatal("dev.5 单文件固定资料应被辨认")
	}
	if spec != legacyDev5Spec(t, []Assertion{{Kind: KindFileContains, Path: "README.md", Text: "ok"}}) {
		t.Fatalf("辨认出的 SPEC 与生成值不一致: %q", spec)
	}
}

func TestIdentifyLegacyCheckFileParsesHistoricalAssertions(t *testing.T) {
	assertions := []Assertion{
		{Kind: KindFileContains, Name: "  说明包含  ", Path: "README.md", Text: "库存提示"},
		{Kind: KindJSONEquals, Path: "package.json", JSONPath: []string{"name"}, Value: json.RawMessage(`"demo"`)},
	}
	spec, ok := IdentifyLegacyCheckFile(legacyDev5Check(t, assertions))
	if !ok {
		t.Fatal("dev.5 固定资料应被辨认")
	}
	parsed, err := ParseLegacySpec(spec)
	if err != nil {
		t.Fatalf("解析旧版 SPEC 失败: %v", err)
	}
	if len(parsed) != 2 || parsed[0].Kind != KindFileContains || parsed[0].Name != "说明包含" ||
		parsed[1].Kind != KindJSONEquals || string(parsed[1].Value) != `"demo"` {
		t.Fatalf("旧版断言解析结果不符: %+v", parsed)
	}
	if got, want := AssertionPaths(parsed), []string{"README.md", "package.json"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("允许路径不符: got %v want %v", got, want)
	}
}

func TestIdentifyLegacyCheckFileRejectsTampering(t *testing.T) {
	valid := legacyDev5Check(t, []Assertion{{Kind: KindFileContains, Path: "README.md", Text: "ok"}})
	canonical := legacyDev5Spec(t, []Assertion{{Kind: KindFileContains, Path: "README.md", Text: "ok"}})

	cases := map[string][]byte{
		"脚本被追加":         append(append([]byte(nil), valid...), []byte("// changed\n")...),
		"脚本正文被改动":       []byte(strings.Replace(string(valid), "require('fs')", "require('fs ')", 1)),
		"占位行被保留":        []byte(strings.Replace(string(valid), "const SPEC = "+canonical, "const SPEC = /*SPEC*/ null;", 1)),
		"没有 SPEC 行":     []byte(strings.Replace(string(valid), "const SPEC = "+canonical+";", "const OTHER = 1;", 1)),
		"出现第二条 SPEC 行":  []byte(strings.Replace(string(valid), "const SPEC = "+canonical+";", "const SPEC = "+canonical+";\nconst SPEC = "+canonical+";", 1)),
		"SPEC 非规范 JSON": []byte(strings.Replace(string(valid), "const SPEC = "+canonical, "const SPEC = "+strings.Replace(canonical, "{", "{ ", 1), 1)),
		"SPEC 含未知字段":    []byte(strings.Replace(string(valid), "const SPEC = "+canonical, "const SPEC = "+strings.Replace(canonical, "}", `,"extra":1}`, 1), 1)),
		"SPEC 含尾随数据":    []byte(strings.Replace(string(valid), "const SPEC = "+canonical, "const SPEC = "+canonical+" {}", 1)),
		"SPEC 没有断言":     []byte(strings.Replace(string(valid), "const SPEC = "+canonical, `const SPEC = {"assertions":[]}`, 1)),
		"SPEC 类型超出旧版支持": legacyDev5Check(t, []Assertion{{Kind: KindJSExportEquals, Path: "src/a.js", Text: "fn", Value: json.RawMessage(`{"args":[],"expected":1}`)}}),
		"文件超过长度上限":      make([]byte, MaxManagedCheckBytes+1),
		"空文件":           {},
		"只有占位没有数据":      legacyDev5Fixture(t),
	}
	for name, check := range cases {
		if _, ok := IdentifyLegacyCheckFile(check); ok {
			t.Errorf("%s: 不得辨认", name)
		}
	}
}

func TestParseManagedSpecRejectsUnknownAndTrailingData(t *testing.T) {
	if _, err := ParseManagedSpec(`{"assertions":[{"kind":"file_contains","path":"a.js","text":"x"}],"extra":1}`); err == nil {
		t.Fatal("未知字段必须拒绝")
	}
	if _, err := ParseManagedSpec(`{"assertions":[{"kind":"file_contains","path":"a.js","text":"x"}]} {}`); err == nil {
		t.Fatal("尾随数据必须拒绝")
	}
	if _, err := ParseManagedSpec(`{"assertions":[{"kind":"file_contains","path":"../a.js","text":"x"}]}`); err == nil {
		t.Fatal("非法路径必须拒绝")
	}
}
