package goalcheck

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestValidateJSExportRejectsBadData(t *testing.T) {
	bad := []struct {
		name  string
		path  string
		text  string
		value string
		want  string
	}{
		{"空路径", "", "label", `{"args":[],"expected":0}`, "path"},
		{"非模块扩展名", "a.txt", "label", `{"args":[],"expected":0}`, "模块"},
		{"大写扩展名", "a.JS", "label", `{"args":[],"expected":0}`, "模块"},
		{"无扩展名", "a", "label", `{"args":[],"expected":0}`, "模块"},
		{"jsx 扩展名", "a.jsx", "label", `{"args":[],"expected":0}`, "模块"},
		{"大整数精度碰撞", "a.js", "label", `{"args":[],"expected":9007199254740993}`, "最短十进制"},
		{"大整数指数变体", "a.js", "label", `{"args":[],"expected":9.007199254740993e15}`, "最短十进制"},
		{"大整数进位变体", "a.js", "label", `{"args":[],"expected":9007199254740995}`, "最短十进制"},
		{"小数精度碰撞", "a.js", "label", `{"args":[],"expected":0.10000000000000001}`, "最短十进制"},
		{"args 数字碰撞", "a.js", "label", `{"args":[9007199254740993],"expected":0}`, "最短十进制"},
		{"数字溢出", "a.js", "label", `{"args":[],"expected":1e400}`, "可表示范围"},
		{"数字下溢", "a.js", "label", `{"args":[],"expected":1e-400}`, "可表示范围"},
		{"绝对路径", "/etc/passwd", "label", `{"args":[],"expected":0}`, "path"},
		{"上级路径", "../a.js", "label", `{"args":[],"expected":0}`, "path"},
		{"非规范化", "a/../b.js", "label", `{"args":[],"expected":0}`, "path"},
		{"反斜杠", `a\b.js`, "label", `{"args":[],"expected":0}`, "path"},
		{"冒号", "a:b.js", "label", `{"args":[],"expected":0}`, "path"},
		{"空段", "a//b.js", "label", `{"args":[],"expected":0}`, "path"},
		{"路径过长", strings.Repeat("a", 1025), "label", `{"args":[],"expected":0}`, "path"},
		{"空导出名", "a.js", "", `{"args":[],"expected":0}`, "text"},
		{"表达式", "a.js", "label(1)", `{"args":[],"expected":0}`, "text"},
		{"属性访问", "a.js", "a.b", `{"args":[],"expected":0}`, "text"},
		{"下标", "a.js", "a[0]", `{"args":[],"expected":0}`, "text"},
		{"原型名", "a.js", "__proto__", `{"args":[],"expected":0}`, "text"},
		{"原型名2", "a.js", "prototype", `{"args":[],"expected":0}`, "text"},
		{"构造名", "a.js", "constructor", `{"args":[],"expected":0}`, "text"},
		{"Object原型方法", "a.js", "toString", `{"args":[],"expected":0}`, "text"},
		{"访问器原型名", "a.js", "__defineGetter__", `{"args":[],"expected":0}`, "text"},
		{"数字开头", "a.js", "1a", `{"args":[],"expected":0}`, "text"},
		{"连字符", "a.js", "a-b", `{"args":[],"expected":0}`, "text"},
		{"空格", "a.js", "a b", `{"args":[],"expected":0}`, "text"},
		{"非 ASCII", "a.js", "标签", `{"args":[],"expected":0}`, "text"},
		{"导出名过长", "a.js", strings.Repeat("a", 65), `{"args":[],"expected":0}`, "text"},
		{"缺 expected", "a.js", "label", `{"args":[4]}`, "expected"},
		{"缺 args", "a.js", "label", `{"expected":4}`, "args"},
		{"多余键", "a.js", "label", `{"args":[4],"expected":4,"extra":1}`, "多余键"},
		{"重复 args", "a.js", "label", `{"args":[4],"args":[5],"expected":4}`, "重复键"},
		{"重复 expected", "a.js", "label", `{"args":[4],"expected":4,"expected":5}`, "重复键"},
		{"转义重复键", "a.js", "label", `{"args":[4],"\u0061rgs":[5],"expected":4}`, "重复键"},
		{"expected 嵌套重复键", "a.js", "label", `{"args":[],"expected":{"a":1,"a":2}}`, "重复键"},
		{"args 嵌套重复键", "a.js", "label", `{"args":[{"a":1,"a":2}],"expected":0}`, "重复键"},
		{"expected 嵌套转义重复键", "a.js", "label", `{"args":[],"expected":{"a":1,"\u0061":2}}`, "重复键"},
		{"args 嵌套转义重复键", "a.js", "label", `{"args":[{"\u0061rgs":1,"args":2}],"expected":0}`, "重复键"},
		{"expected 嵌套过深", "a.js", "label", `{"args":[],"expected":` + strings.Repeat("[", 65) + "0" + strings.Repeat("]", 65) + `}`, "嵌套过深"},
		{"不是对象", "a.js", "label", `[]`, "对象"},
		{"是数组", "a.js", "label", `[1,2]`, "对象"},
		{"是 null", "a.js", "label", `null`, "对象"},
		{"非法 JSON", "a.js", "label", `{"args":[4]`, "JSON"},
		{"尾随内容", "a.js", "label", `{"args":[],"expected":0} 1`, "多余内容"},
		{"args 为 null", "a.js", "label", `{"args":null,"expected":0}`, "数组"},
		{"args 为字符串", "a.js", "label", `{"args":"4","expected":0}`, "数组"},
		{"args 非法", "a.js", "label", `{"args":[1,],"expected":0}`, "JSON"},
		{"value 过大", "a.js", "label", `{"args":[],"expected":"` + strings.Repeat("a", maxValueBytes) + `"}`, "16KiB"},
	}
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateJSExport(tc.path, tc.text, json.RawMessage(tc.value))
			if err == nil || !errors.Is(err, ErrJSExport) {
				t.Fatalf("accepted or wrong error: %v", err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q does not mention %q", err, tc.want)
			}
		})
	}
}

func TestParseJSExportValuePreservesExpectedNumberLiteral(t *testing.T) {
	args, expected, err := parseJSExportValue(json.RawMessage(`{"args":[1,2],"expected":9007199254740992}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(args) != 2 || string(args[0]) != "1" || string(args[1]) != "2" {
		t.Fatalf("args: %q", args)
	}
	if string(expected) != "9007199254740992" {
		t.Fatalf("number literal distorted: %q", expected)
	}
}

func TestValidateJSExportRejectsJSUnsupportedNumbers(t *testing.T) {
	for _, value := range []string{
		`{"args":[],"expected":9007199254740993}`,
		`{"args":[],"expected":90071919254740995}`,
		`{"args":[],"expected":9.007199254740993e15}`,
		`{"args":[],"expected":0.10000000000000001}`,
		`{"args":[9007199254740993],"expected":0}`,
		`{"args":[],"expected":{"n":9007199254740993}}`,
	} {
		if err := ValidateJSExport("a.js", "label", json.RawMessage(value)); err == nil || !errors.Is(err, ErrJSExport) {
			t.Fatalf("precision-ambiguous number accepted: %s (%v)", value, err)
		}
	}
}
