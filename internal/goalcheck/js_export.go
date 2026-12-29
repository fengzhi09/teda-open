// Package goalcheck 提供不依赖文件 IO 的纯 Go 校验，供验收准备、对话提议等多处复用。
package goalcheck

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"path"
	"strconv"
	"strings"
)

// ErrJSExport 表示 js_export_equals 断言不合法：只接受普通数据、干净的相对路径与单个导出名。
var ErrJSExport = errors.New("js_export_equals 断言不合法")

const (
	maxPathBytes   = 1024
	maxValueBytes  = 16 << 10
	maxExportBytes = 64
)

// ValidateJSExport 校验一条命名导出断言的全部数据字段，不做任何文件 IO。
//
// p 必须是候选内的干净相对路径：非空、无绝对路径、无空段、无 "." 或 ".." 段、无反斜杠与冒号。
// text 必须是单个 JS 标识符导出名（如 label、default），不接受表达式、属性访问或原型名。
// value 必须是只含 args 与 expected 两个键的 JSON 对象：args 为 JSON 数组，expected 为任意单个
// JSON 值（含 null）；多余键、重复键、缺项、非 JSON 与超限内容一律拒绝。数值按原文保留，避免失真。
func ValidateJSExport(p, text string, value json.RawMessage) error {
	if err := validatePath(p); err != nil {
		return fmt.Errorf("%w：%v", ErrJSExport, err)
	}
	if err := validateExportName(text); err != nil {
		return fmt.Errorf("%w：%v", ErrJSExport, err)
	}
	if _, _, err := parseJSExportValue(value); err != nil {
		return err
	}
	return nil
}

func validatePath(p string) error {
	if p == "" || len(p) > maxPathBytes {
		return errors.New("path 不能为空且不能超过 1024 字节")
	}
	if strings.HasPrefix(p, "/") || strings.ContainsAny(p, "\x00\\") || strings.ContainsRune(p, ':') {
		return errors.New("path 必须是干净的相对路径")
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return errors.New("path 不能包含空段、. 或 ..")
		}
	}
	if path.Clean(p) != p {
		return errors.New("path 必须是规范化路径")
	}
	switch path.Ext(p) {
	case ".js", ".mjs", ".cjs":
	default:
		return errors.New("path 只允许 .js、.mjs 或 .cjs 模块")
	}
	return nil
}

func validateExportName(text string) error {
	if text == "" || len(text) > maxExportBytes {
		return errors.New("text 必须是 1 到 64 字节的 JS 标识符导出名")
	}
	for i := 0; i < len(text); i++ {
		c := text[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c == '_', c == '$':
		case i > 0 && c >= '0' && c <= '9':
		default:
			return errors.New("text 只能是 JS 标识符，不接受表达式或原型名")
		}
	}
	switch text {
	case "__proto__", "prototype", "constructor", "__defineGetter__", "__defineSetter__",
		"__lookupGetter__", "__lookupSetter__", "hasOwnProperty", "isPrototypeOf",
		"propertyIsEnumerable", "toLocaleString", "toString", "valueOf":
		return errors.New("text 不能使用原型名")
	}
	return nil
}

// parseJSExportValue 严格解析 {"args":[...],"expected":...}：用 token 扫描拒绝重复键与多余键，
// 并用 RawMessage 保留 expected 的原始数值字面量，避免经过 float64 造成精度失真。
func parseJSExportValue(value json.RawMessage) ([]json.RawMessage, json.RawMessage, error) {
	if len(value) == 0 || len(value) > maxValueBytes {
		return nil, nil, fmt.Errorf("%w：value 不能为空且不能超过 16KiB", ErrJSExport)
	}
	dec := json.NewDecoder(bytes.NewReader(value))
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return nil, nil, fmt.Errorf("%w：value 必须是只含 args 与 expected 的 JSON 对象", ErrJSExport)
	}
	var (
		argsRaw, expectedRaw json.RawMessage
		argsSet, expectedSet bool
	)
	seen := make(map[string]bool, 2)
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, nil, fmt.Errorf("%w：value 不是合法 JSON", ErrJSExport)
		}
		key, ok := keyTok.(string)
		if !ok {
			return nil, nil, fmt.Errorf("%w：value 的键必须是字符串", ErrJSExport)
		}
		if seen[key] {
			return nil, nil, fmt.Errorf("%w：value 含重复键 %q", ErrJSExport, key)
		}
		seen[key] = true
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return nil, nil, fmt.Errorf("%w：value 不是合法 JSON", ErrJSExport)
		}
		switch key {
		case "args":
			argsRaw, argsSet = raw, true
		case "expected":
			expectedRaw, expectedSet = raw, true
		default:
			return nil, nil, fmt.Errorf("%w：value 含多余键 %q", ErrJSExport, key)
		}
	}
	if tok, err := dec.Token(); err != nil || tok != json.Delim('}') {
		return nil, nil, fmt.Errorf("%w：value 不是完整的 JSON 对象", ErrJSExport)
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, nil, fmt.Errorf("%w：value 含多余内容", ErrJSExport)
	}
	if !argsSet || !expectedSet {
		return nil, nil, fmt.Errorf("%w：value 必须同时包含 args 与 expected", ErrJSExport)
	}
	argsTrim := bytes.TrimSpace(argsRaw)
	if len(argsTrim) == 0 || argsTrim[0] != '[' {
		return nil, nil, fmt.Errorf("%w：args 必须是 JSON 数组", ErrJSExport)
	}
	var args []json.RawMessage
	if err := json.Unmarshal(argsTrim, &args); err != nil {
		return nil, nil, fmt.Errorf("%w：args 不是合法 JSON 数组", ErrJSExport)
	}
	if !json.Valid(bytes.TrimSpace(expectedRaw)) {
		return nil, nil, fmt.Errorf("%w：expected 不是合法 JSON", ErrJSExport)
	}
	if err := rejectDuplicateKeys(argsRaw); err != nil {
		return nil, nil, fmt.Errorf("%w：args %v", ErrJSExport, err)
	}
	if err := rejectDuplicateKeys(expectedRaw); err != nil {
		return nil, nil, fmt.Errorf("%w：expected %v", ErrJSExport, err)
	}
	return args, expectedRaw, nil
}

// rejectDuplicateKeys 递归检查一段 JSON 值内所有对象层级的键是否重复，并校验数字字面量能否被
// JS 唯一表示；重复键与不精确数字都会让确认文本与执行语义不一致，一律拒绝。
func rejectDuplicateKeys(raw []byte) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := checkJSONValue(dec, 0); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("JSON 值后有多余内容")
	}
	return nil
}

func checkJSONValue(dec *json.Decoder, depth int) error {
	if depth > 64 {
		return errors.New("JSON 嵌套过深")
	}
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	switch tok {
	case json.Delim('{'):
		seen := make(map[string]bool)
		for dec.More() {
			keyTok, err := dec.Token()
			if err != nil {
				return err
			}
			key, ok := keyTok.(string)
			if !ok {
				return errors.New("JSON 对象键必须是字符串")
			}
			if seen[key] {
				return fmt.Errorf("JSON 对象含重复键 %q", key)
			}
			seen[key] = true
			if err := checkJSONValue(dec, depth+1); err != nil {
				return err
			}
		}
		closing, err := dec.Token()
		if err != nil {
			return err
		}
		if closing != json.Delim('}') {
			return errors.New("JSON 对象未正确结束")
		}
	case json.Delim('['):
		for dec.More() {
			if err := checkJSONValue(dec, depth+1); err != nil {
				return err
			}
		}
		closing, err := dec.Token()
		if err != nil {
			return err
		}
		if closing != json.Delim(']') {
			return errors.New("JSON 数组未正确结束")
		}
	default:
		if n, ok := tok.(json.Number); ok {
			return validateJSONNumber(n)
		}
	}
	return nil
}

// validateJSONNumber 要求 JSON 数字字面量是 float64 最短十进制表示的同值写法。
// V8 只按 float64 比较，9007199254740993 与 9007199254740992 会在比较前碰撞；校验期拒绝这类
// 字面量，既不改动用户原文，也不让两个不同的确认值在执行时互判相等。0.1、1.25、1.0、1e21
// 等最短表示的同值写法照常接受。
func validateJSONNumber(n json.Number) error {
	s := string(n)
	if s == "" {
		return errors.New("数字字面量为空")
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return errors.New("数字超出 float64 可表示范围")
	}
	neg, digits, exp, err := decimalShape(s)
	if err != nil {
		return err
	}
	if f == 0 && digits != "0" {
		return errors.New("数字超出 float64 可表示范围")
	}
	sNeg, sDigits, sExp, err := shortestShape(f)
	if err != nil {
		return err
	}
	if neg != sNeg || digits != sDigits || exp != sExp {
		return fmt.Errorf("数字 %q 不是 float64 可唯一表示的最短十进制写法", s)
	}
	return nil
}

// decimalShape 把十进制数字字面量规范为符号、去掉首尾多余零的数字串与十进制指数。
func decimalShape(s string) (bool, string, int64, error) {
	if s == "" {
		return false, "", 0, errors.New("数字字面量为空")
	}
	neg := false
	if s[0] == '-' {
		neg, s = true, s[1:]
	}
	if s == "" {
		return false, "", 0, errors.New("数字字面量非法")
	}
	mantissa, expPart := s, ""
	if i := strings.IndexAny(s, "eE"); i >= 0 {
		mantissa, expPart = s[:i], s[i+1:]
	}
	intPart, fracPart := mantissa, ""
	if i := strings.IndexByte(mantissa, '.'); i >= 0 {
		intPart, fracPart = mantissa[:i], mantissa[i+1:]
	}
	digits := intPart + fracPart
	if digits == "" {
		return false, "", 0, errors.New("数字字面量非法")
	}
	for i := 0; i < len(digits); i++ {
		if digits[i] < '0' || digits[i] > '9' {
			return false, "", 0, errors.New("数字字面量非法")
		}
	}
	var exp int64
	if expPart != "" {
		sign := int64(1)
		switch expPart[0] {
		case '+':
			expPart = expPart[1:]
		case '-':
			sign, expPart = -1, expPart[1:]
		}
		v, err := strconv.ParseInt(expPart, 10, 64)
		if err != nil || v > 10000 || v < -10000 || expPart == "" {
			return false, "", 0, errors.New("数字指数超出范围")
		}
		exp = sign * v
	}
	exp -= int64(len(fracPart))
	digits = strings.TrimLeft(digits, "0")
	for len(digits) > 0 && digits[len(digits)-1] == '0' {
		digits = digits[:len(digits)-1]
		exp++
	}
	if digits == "" {
		digits, exp = "0", 0
	}
	if exp > 10000 || exp < -10000 {
		return false, "", 0, errors.New("数字指数超出范围")
	}
	return neg, digits, exp, nil
}

// shortestShape 返回 float64 最短十进制表示的规范形状；Go 与 V8 的最短数字串一致，
// 差别只在指数书写格式，因此比较数字串与十进制指数而不是字符串本身。
func shortestShape(f float64) (bool, string, int64, error) {
	short := strconv.FormatFloat(f, 'e', -1, 64)
	neg := strings.HasPrefix(short, "-")
	short = strings.TrimPrefix(short, "-")
	i := strings.IndexByte(short, 'e')
	if i < 0 {
		return false, "", 0, errors.New("内部数字格式错误")
	}
	mant, expStr := short[:i], short[i+1:]
	mant = strings.Replace(mant, ".", "", 1)
	exp, err := strconv.ParseInt(expStr, 10, 64)
	if err != nil {
		return false, "", 0, errors.New("内部数字格式错误")
	}
	return neg, mant, exp - int64(len(mant)-1), nil
}
