package main

import (
	"encoding/json"
	"strings"
	"testing"

	"teda/internal/backendlaunch"
	"teda/internal/uiprotocol"
)

// TestConvertOfferAssertionsJSExportEquals 核对顾问提议中的命名导出行为断言被完整转换：
// 路径、导出名、入参与预期都进入验收断言，数值字面量不因规范化而失真。
func TestConvertOfferAssertionsJSExportEquals(t *testing.T) {
	in := []uiprotocol.ChatGoalAssertion{{
		Kind:  uiprotocol.ChatGoalAssertionJSExportEquals,
		Name:  "低库存边界",
		Path:  "product.js",
		Text:  "label",
		Value: json.RawMessage(`{ "args": [4], "expected": "库存紧张" }`),
	}}
	out, norm, err := convertOfferAssertions(in)
	if err != nil {
		t.Fatalf("合法 js_export_equals 应通过转换：%v", err)
	}
	if len(out) != 1 || len(norm) != 1 {
		t.Fatalf("转换数量不符：%d/%d", len(out), len(norm))
	}
	got := out[0]
	if got.Kind != backendlaunch.AssertJSExportEquals || got.Path != "product.js" || got.Text != "label" ||
		len(got.JSONPath) != 0 || got.JSONPath != nil {
		t.Fatalf("js_export_equals 字段不符：%+v", got)
	}
	if string(got.Value) != `{"args":[4],"expected":"库存紧张"}` {
		t.Fatalf("value 规范化不符：%s", got.Value)
	}
	if string(norm[0].Value) != string(got.Value) || norm[0].Text != "label" || norm[0].JSONPath != nil {
		t.Fatalf("回写提议未保留完整断言：%+v", norm[0])
	}

	// 数值按原文保留，避免经 float64 失真：1.2300 是 float64 可唯一表示的最短同值写法，
	// 9007199254740991 是 JS 可精确表示的最大连续安全整数，两者都必须原样保留。
	numeric, _, err := convertOfferAssertions([]uiprotocol.ChatGoalAssertion{{
		Kind: uiprotocol.ChatGoalAssertionJSExportEquals, Name: "数值边界", Path: "calc.js", Text: "label",
		Value: json.RawMessage(`{"args":[1.2300],"expected":9007199254740991}`),
	}})
	if err != nil {
		t.Fatalf("数值边界应通过：%v", err)
	}
	if !strings.Contains(string(numeric[0].Value), `1.2300`) || !strings.Contains(string(numeric[0].Value), `9007199254740991`) {
		t.Fatalf("数值字面量失真：%s", numeric[0].Value)
	}
}

// TestConvertOfferAssertionsJSExportEqualsRejectsUnrepresentableNumber 核对 JS 无法唯一表示的数字字面量
// 在转换期即被拒绝：9007199254740993 会与 9007199254740992 在执行比较前碰撞，不能进入验收断言。
func TestConvertOfferAssertionsJSExportEqualsRejectsUnrepresentableNumber(t *testing.T) {
	if _, _, err := convertOfferAssertions([]uiprotocol.ChatGoalAssertion{{
		Kind: uiprotocol.ChatGoalAssertionJSExportEquals, Name: "不可表示数值", Path: "calc.js", Text: "label",
		Value: json.RawMessage(`{"args":[1],"expected":9007199254740993}`),
	}}); err == nil {
		t.Fatal("JS 无法唯一表示的 9007199254740993 必须被拒绝")
	}
}

// TestConvertOfferAssertionsJSExportEqualsRejectsOutOfContract 核对 js_export_equals 复用严格校验，
// 显式 json_path、多余 value 键、表达式导出名与越界路径均被拒绝。
func TestConvertOfferAssertionsJSExportEqualsRejectsOutOfContract(t *testing.T) {
	cases := []struct {
		name string
		in   uiprotocol.ChatGoalAssertion
	}{
		{"显式空json_path", uiprotocol.ChatGoalAssertion{Kind: uiprotocol.ChatGoalAssertionJSExportEquals, Name: "n", Path: "product.js", Text: "label", JSONPath: []string{}, Value: json.RawMessage(`{"args":[1],"expected":"x"}`)}},
		{"非空json_path", uiprotocol.ChatGoalAssertion{Kind: uiprotocol.ChatGoalAssertionJSExportEquals, Name: "n", Path: "product.js", Text: "label", JSONPath: []string{"x"}, Value: json.RawMessage(`{"args":[1],"expected":"x"}`)}},
		{"表达式导出名", uiprotocol.ChatGoalAssertion{Kind: uiprotocol.ChatGoalAssertionJSExportEquals, Name: "n", Path: "product.js", Text: "label(stock)", Value: json.RawMessage(`{"args":[1],"expected":"x"}`)}},
		{"多余value键", uiprotocol.ChatGoalAssertion{Kind: uiprotocol.ChatGoalAssertionJSExportEquals, Name: "n", Path: "product.js", Text: "label", Value: json.RawMessage(`{"args":[1],"expected":"x","extra":1}`)}},
		{"越界路径", uiprotocol.ChatGoalAssertion{Kind: uiprotocol.ChatGoalAssertionJSExportEquals, Name: "n", Path: "../product.js", Text: "label", Value: json.RawMessage(`{"args":[1],"expected":"x"}`)}},
		{"缺value", uiprotocol.ChatGoalAssertion{Kind: uiprotocol.ChatGoalAssertionJSExportEquals, Name: "n", Path: "product.js", Text: "label"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := convertOfferAssertions([]uiprotocol.ChatGoalAssertion{tc.in}); err == nil {
				t.Fatalf("应拒绝 %s", tc.name)
			}
		})
	}
}

// TestFormatAssertionDetailDistinguishesTextAndBehavior 核对终端确认摘要把逐字文本检查与行为检查分开，
// 并让用户在确认前看到隔离验收将调用的导出名、入参与预期，而不是只显示类型和路径。
func TestFormatAssertionDetailDistinguishesTextAndBehavior(t *testing.T) {
	textLine := formatAssertionDetail(backendlaunch.AcceptanceAssertion{
		Kind: backendlaunch.AssertFileContains, Name: "低库存提示", Path: "product.js", Text: "库存紧张",
	})
	if !strings.Contains(textLine, "文本检查") || !strings.Contains(textLine, "product.js") || !strings.Contains(textLine, `"库存紧张"`) {
		t.Fatalf("文本检查摘要不符：%s", textLine)
	}
	if strings.Contains(textLine, "行为检查") {
		t.Fatalf("文本检查不得冒充行为检查：%s", textLine)
	}

	behaviorLine := formatAssertionDetail(backendlaunch.AcceptanceAssertion{
		Kind: backendlaunch.AssertJSExportEquals, Name: "低库存边界", Path: "product.js", Text: "label",
		Value: json.RawMessage(`{"args":[4],"expected":"库存紧张"}`),
	})
	for _, want := range []string{"行为检查", "product.js", "label", "[4]", `"库存紧张"`, "预览不执行"} {
		if !strings.Contains(behaviorLine, want) {
			t.Fatalf("行为检查摘要缺少 %q：%s", want, behaviorLine)
		}
	}
	if strings.Contains(behaviorLine, "文本检查") {
		t.Fatalf("行为检查不得标成文本检查：%s", behaviorLine)
	}
}

// TestFormatAssertionSummaryLineDoesNotClaimOldVerifierCoverage 核对既有验收器路径不会把
// js_export_equals 误报为已被旧验收器覆盖；只有本次声明式准备计划存在时才表示由其执行。
func TestFormatAssertionSummaryLineDoesNotClaimOldVerifierCoverage(t *testing.T) {
	assertions := []backendlaunch.AcceptanceAssertion{{
		Kind: backendlaunch.AssertJSExportEquals, Name: "低库存边界", Path: "product.js", Text: "label",
		Value: json.RawMessage(`{"args":[4],"expected":"库存紧张"}`),
	}}
	oldVerifierLine := formatAssertionSummaryLine(assertions, nil, nil)
	if !strings.Contains(oldVerifierLine, "既有验收器是否支持 js_export_equals 未核实") {
		t.Fatalf("既有验收器路径应明确未核实行为断言覆盖：%s", oldVerifierLine)
	}
	preparedLine := formatAssertionSummaryLine(assertions, nil, &backendlaunch.PreparePlan{})
	if strings.Contains(preparedLine, "既有验收器是否支持 js_export_equals 未核实") {
		t.Fatalf("本次声明式准备计划不应误报旧验收器缺口：%s", preparedLine)
	}
	if !strings.Contains(preparedLine, "行为检查") {
		t.Fatalf("声明式准备计划仍应展示行为检查明细：%s", preparedLine)
	}
	registeredLine := formatAssertionSummaryLine(assertions, nil, &backendlaunch.PreparePlan{Registered: true})
	if !strings.Contains(registeredLine, "既有验收器是否支持 js_export_equals 未核实") {
		t.Fatalf("复用既有登记的验收器也应明确未核实行为断言覆盖：%s", registeredLine)
	}
	if !strings.Contains(registeredLine, "既有工程自定义检查继续执行") {
		t.Fatalf("复用自定义验收器时应说明既有检查继续执行且新断言另行核对：%s", registeredLine)
	}
	managedLine := formatAssertionSummaryLine(assertions, nil, &backendlaunch.PreparePlan{Registered: true, ManagedVerifier: true})
	if !strings.Contains(managedLine, "系统固定断言验收器按本目标核对") ||
		strings.Contains(managedLine, "既有工程自定义检查继续执行") {
		t.Fatalf("系统固定断言验收器路径不得误报为工程自定义检查：%s", managedLine)
	}
}
