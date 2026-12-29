package tui

import (
	"encoding/json"
	"fmt"
	"path"
	"slices"
	"strings"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"

	"teda/internal/uiprotocol"
)

const (
	steerAssertFileContains    = "file_contains"
	steerAssertFileNotContains = "file_not_contains"
	steerAssertJSONEquals      = "json_equals"
	steerAssertFileRefs        = "file_refs"

	steerAssertionMaxCount     = 256
	steerAssertionMaxPathBytes = 512
	steerAssertionMaxNameBytes = 128
	steerAssertionMaxTextBytes = 4096
	steerAssertionMaxJSONBytes = 16 << 10
)

type steerAssertionKindMeta struct {
	kind  string
	label string
	desc  string
}

var steerAssertionKinds = []steerAssertionKindMeta{
	{steerAssertFileContains, "文件包含文本", "检查候选内相对路径文件包含指定文本"},
	{steerAssertFileNotContains, "文件不包含文本", "检查候选内相对路径文件不含指定文本"},
	{steerAssertJSONEquals, "JSON 字段匹配", "检查候选内 JSON 文件指定路径等于期望 JSON 值"},
	{steerAssertFileRefs, "JSON 引用文件存在", "检查候选内 JSON 文件指定路径引用的相对文件存在"},
}

func steerAssertionKindIndex(kind string) int {
	for i, k := range steerAssertionKinds {
		if k.kind == strings.TrimSpace(kind) {
			return i
		}
	}
	return 0
}

func steerAssertionKindLabel(kind string) string {
	switch strings.TrimSpace(kind) {
	case steerAssertFileContains:
		return "文件包含文本"
	case steerAssertFileNotContains:
		return "文件不包含文本"
	case steerAssertJSONEquals:
		return "JSON 字段匹配"
	case steerAssertFileRefs:
		return "JSON 引用文件存在"
	default:
		return SafeText(kind)
	}
}

func cloneTaskSteerAssertions(src []uiprotocol.TaskSteerAssertion) []uiprotocol.TaskSteerAssertion {
	if len(src) == 0 {
		return nil
	}
	out := make([]uiprotocol.TaskSteerAssertion, len(src))
	for i, a := range src {
		out[i] = uiprotocol.TaskSteerAssertion{
			Kind:     a.Kind,
			Name:     a.Name,
			Path:     a.Path,
			Text:     a.Text,
			JSONPath: append([]string(nil), a.JSONPath...),
			Value:    append(json.RawMessage(nil), a.Value...),
		}
	}
	return out
}

func cloneTaskSteerUnverifiedItems(src []uiprotocol.TaskSteerUnverifiedItemOut) []uiprotocol.TaskSteerUnverifiedItemOut {
	if len(src) == 0 {
		return nil
	}
	return append([]uiprotocol.TaskSteerUnverifiedItemOut(nil), src...)
}

func cloneTaskSteerAssertionChecks(src []uiprotocol.TaskSteerAssertionCheckOut) []uiprotocol.TaskSteerAssertionCheckOut {
	if len(src) == 0 {
		return nil
	}
	return append([]uiprotocol.TaskSteerAssertionCheckOut(nil), src...)
}

func cloneTaskSteerReview(src *uiprotocol.TaskSteerReviewOut) *uiprotocol.TaskSteerReviewOut {
	if src == nil {
		return nil
	}
	cp := *src
	cp.UnverifiedItems = cloneTaskSteerUnverifiedItems(src.UnverifiedItems)
	cp.AddedAssertions = cloneTaskSteerAssertions(src.AddedAssertions)
	cp.AssertionChecks = cloneTaskSteerAssertionChecks(src.AssertionChecks)
	return &cp
}

func cloneTaskSteerAcceptance(src uiprotocol.TaskSteerAcceptanceOut) uiprotocol.TaskSteerAcceptanceOut {
	cp := src
	cp.Assertions = cloneTaskSteerAssertions(src.Assertions)
	cp.PendingSteerIDs = append([]string(nil), src.PendingSteerIDs...)
	cp.UnverifiedItems = cloneTaskSteerUnverifiedItems(src.UnverifiedItems)
	cp.Review = cloneTaskSteerReview(src.Review)
	return cp
}

func cloneTaskSteerAcceptancePtr(src *uiprotocol.TaskSteerAcceptanceOut) *uiprotocol.TaskSteerAcceptanceOut {
	if src == nil {
		return nil
	}
	cp := cloneTaskSteerAcceptance(*src)
	return &cp
}

// validateSteerAssertionRelPath 按与后端一致的安全边界校验候选内相对路径：
// 拒绝空路径、绝对路径、反斜杠、.. 逃逸与非规范路径。
func validateSteerAssertionRelPath(raw string) (string, error) {
	p := strings.TrimSpace(raw)
	if p == "" || len(p) > steerAssertionMaxPathBytes {
		return "", fmt.Errorf("相对路径不能为空且不超过 %d 字节", steerAssertionMaxPathBytes)
	}
	if strings.ContainsAny(p, "\x00\\") {
		return "", fmt.Errorf("路径不能包含反斜杠或非法控制字符")
	}
	if strings.HasPrefix(p, "/") {
		return "", fmt.Errorf("路径必须为候选目录内的相对路径，不能以 / 开头")
	}
	clean := path.Clean(p)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "/") || clean != p {
		return "", fmt.Errorf("路径必须为规范相对路径（不能包含 .. 或多余斜杠）")
	}
	for _, seg := range strings.Split(clean, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", fmt.Errorf("路径包含非法目录段")
		}
	}
	return clean, nil
}

// parseSteerJSONPath 解析点分或 JSON 数组形式的 JSON 路径，如 "server.port" 或 `["a.b","c"]`。
func parseSteerJSONPath(raw string) ([]string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, fmt.Errorf("JSON 路径不能为空（示例：version 或 server.port）")
	}
	var segs []string
	if strings.HasPrefix(s, "[") {
		if err := json.Unmarshal([]byte(s), &segs); err != nil {
			return nil, fmt.Errorf("JSON 路径数组格式无效：%v", err)
		}
	} else {
		for _, part := range strings.Split(s, ".") {
			part = strings.TrimSpace(part)
			if part == "" {
				return nil, fmt.Errorf("JSON 路径包含空段（示例：version 或 server.port）")
			}
			segs = append(segs, part)
		}
	}
	if len(segs) == 0 {
		return nil, fmt.Errorf("JSON 路径不能为空")
	}
	for _, key := range segs {
		if strings.ContainsAny(key, "\x00\\") {
			return nil, fmt.Errorf("JSON 路径包含非法字符")
		}
	}
	return segs, nil
}

func formatSteerJSONPath(segs []string) string {
	if len(segs) == 0 {
		return ""
	}
	for _, s := range segs {
		if strings.Contains(s, ".") || strings.TrimSpace(s) != s || s == "" {
			if raw, err := json.Marshal(segs); err == nil {
				return string(raw)
			}
			break
		}
	}
	return strings.Join(segs, ".")
}

// validateSteerAssertion 校验并规范化单条纯数据声明式验收断言（绝不允许脚本或命令）。
func validateSteerAssertion(a uiprotocol.TaskSteerAssertion) (uiprotocol.TaskSteerAssertion, error) {
	relPath, err := validateSteerAssertionRelPath(a.Path)
	if err != nil {
		return uiprotocol.TaskSteerAssertion{}, err
	}
	name := strings.TrimSpace(a.Name)
	if len(name) > steerAssertionMaxNameBytes {
		return uiprotocol.TaskSteerAssertion{}, fmt.Errorf("断言名称不能超过 %d 字节", steerAssertionMaxNameBytes)
	}
	out := uiprotocol.TaskSteerAssertion{
		Kind: strings.TrimSpace(a.Kind),
		Name: name,
		Path: relPath,
	}
	switch out.Kind {
	case steerAssertFileContains, steerAssertFileNotContains:
		if a.Text == "" || len(a.Text) > steerAssertionMaxTextBytes {
			return uiprotocol.TaskSteerAssertion{}, fmt.Errorf("期望匹配文本不能为空且不超过 %d 字节", steerAssertionMaxTextBytes)
		}
		out.Text = a.Text
	case steerAssertJSONEquals:
		if len(a.JSONPath) == 0 {
			return uiprotocol.TaskSteerAssertion{}, fmt.Errorf("JSON 字段匹配需要填写 JSON 路径")
		}
		for _, k := range a.JSONPath {
			if strings.ContainsAny(k, "\x00\\") {
				return uiprotocol.TaskSteerAssertion{}, fmt.Errorf("JSON 路径包含非法字符")
			}
		}
		rawVal := strings.TrimSpace(string(a.Value))
		if rawVal == "" || len(rawVal) > steerAssertionMaxJSONBytes || !json.Valid([]byte(rawVal)) {
			return uiprotocol.TaskSteerAssertion{}, fmt.Errorf("期望值必须为合法 JSON（例如 \"v2\"、true、42）")
		}
		var v any
		if err := json.Unmarshal([]byte(rawVal), &v); err != nil {
			return uiprotocol.TaskSteerAssertion{}, fmt.Errorf("期望值不是合法 JSON：%v", err)
		}
		canonical, err := json.Marshal(v)
		if err != nil {
			return uiprotocol.TaskSteerAssertion{}, fmt.Errorf("序列化 JSON 期望值失败：%v", err)
		}
		out.JSONPath = slices.Clone(a.JSONPath)
		out.Value = canonical
	case steerAssertFileRefs:
		if len(a.JSONPath) == 0 {
			return uiprotocol.TaskSteerAssertion{}, fmt.Errorf("JSON 引用文件存在需要填写 JSON 路径")
		}
		for _, k := range a.JSONPath {
			if strings.ContainsAny(k, "\x00\\") {
				return uiprotocol.TaskSteerAssertion{}, fmt.Errorf("JSON 路径包含非法字符")
			}
		}
		out.JSONPath = slices.Clone(a.JSONPath)
	default:
		return uiprotocol.TaskSteerAssertion{}, fmt.Errorf("仅支持纯数据声明式断言（文件包含/不包含、JSON 字段匹配、JSON 引用文件存在），不支持命令或脚本")
	}
	return out, nil
}

// parseSteerInlineAssertions 从“补充要求 …”正文中提取显式声明式验收断言子句（支持多行或以分号/竖线分隔的“断言：…”/“验收断言：…”）。
// 若正文不含显式“断言：”子句，原样返回正文与空断言列表，完全保留未提供断言的用法。
func parseSteerInlineAssertions(raw string) (string, []uiprotocol.TaskSteerAssertion, string) {
	normalized := strings.ReplaceAll(raw, "\r\n", "\n")
	rawLines := strings.Split(normalized, "\n")

	var goalLines []string
	var assertions []uiprotocol.TaskSteerAssertion
	for _, line := range rawLines {
		segs := splitInlineAssertionLine(line)
		var kept []string
		for _, seg := range segs {
			clause, isAssert := stripAssertionClausePrefix(seg)
			if !isAssert {
				if strings.TrimSpace(seg) != "" {
					kept = append(kept, strings.TrimSpace(seg))
				}
				continue
			}
			a, err := parseOneInlineAssertionClause(clause)
			if err != nil {
				return strings.TrimSpace(strings.Join(append(goalLines, kept...), "\n")), assertions,
					fmt.Sprintf("声明式断言格式无效（%v）；示例：断言：包含 README.md /healthz", err)
			}
			if len(assertions) >= steerAssertionMaxCount {
				return strings.TrimSpace(strings.Join(append(goalLines, kept...), "\n")), assertions,
					fmt.Sprintf("声明式断言数量不能超过 %d 条", steerAssertionMaxCount)
			}
			assertions = append(assertions, a)
		}
		if len(kept) > 0 {
			goalLines = append(goalLines, strings.Join(kept, "；"))
		}
	}
	if len(assertions) == 0 {
		return strings.TrimSpace(raw), nil, ""
	}
	return strings.TrimSpace(strings.Join(goalLines, "\n")), assertions, ""
}

func splitInlineAssertionLine(line string) []string {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return nil
	}
	if _, ok := stripAssertionClausePrefix(trimmed); ok {
		// 整行以“断言：”开头时，检查内部是否还有分号/竖线分隔的多条“断言：”
		return splitAtAssertionDelimiters(trimmed)
	}
	return splitAtAssertionDelimiters(trimmed)
}

func splitAtAssertionDelimiters(s string) []string {
	var out []string
	start := 0
	for i := 0; i < len(s); {
		var sepLen int
		switch {
		case strings.HasPrefix(s[i:], "；"):
			sepLen = len("；")
		case strings.HasPrefix(s[i:], "\u3000"):
			sepLen = len("\u3000")
		case s[i] == ';' || s[i] == '|' || s[i] == ' ' || s[i] == '\t':
			sepLen = 1
		}
		if sepLen > 0 {
			rest := strings.TrimSpace(s[i+sepLen:])
			if _, isAssert := stripAssertionClausePrefix(rest); isAssert {
				out = append(out, strings.TrimSpace(s[start:i]))
				start = i + sepLen
				i += sepLen
				continue
			}
		}
		i++
	}
	out = append(out, strings.TrimSpace(s[start:]))
	return out
}

func stripAssertionClausePrefix(s string) (string, bool) {
	t := strings.TrimSpace(s)
	for _, prefix := range []string{"验收断言：", "验收断言:", "断言：", "断言:"} {
		if strings.HasPrefix(t, prefix) {
			return strings.TrimSpace(t[len(prefix):]), true
		}
	}
	return t, false
}

func parseOneInlineAssertionClause(clause string) (uiprotocol.TaskSteerAssertion, error) {
	clause = strings.TrimSpace(clause)
	if clause == "" {
		return uiprotocol.TaskSteerAssertion{}, fmt.Errorf("断言内容为空")
	}
	head, rest := splitFirstToken(clause)
	kind, ok := mapInlineAssertionKind(head)
	if !ok {
		return uiprotocol.TaskSteerAssertion{}, fmt.Errorf("不支持的断言类型 %q（仅支持 包含/不包含/json等于/引用存在）", SafeText(head))
	}
	rest = strings.TrimSpace(rest)
	if rest == "" {
		return uiprotocol.TaskSteerAssertion{}, fmt.Errorf("缺少候选内相对路径与断言内容")
	}

	// 支持显式 key=value 语法（path=... text=... json_path=... value=... name=...）
	if strings.Contains(rest, "path=") {
		return parseKeyValueAssertionClause(kind, rest)
	}

	switch kind {
	case steerAssertFileContains, steerAssertFileNotContains:
		p, text := splitFirstToken(rest)
		text = strings.TrimSpace(text)
		return validateSteerAssertion(uiprotocol.TaskSteerAssertion{
			Kind: kind,
			Path: p,
			Text: text,
		})
	case steerAssertJSONEquals:
		p, afterPath := splitFirstToken(rest)
		jpRaw, valRaw := splitFirstToken(afterPath)
		jp, err := parseSteerJSONPath(jpRaw)
		if err != nil {
			return uiprotocol.TaskSteerAssertion{}, err
		}
		return validateSteerAssertion(uiprotocol.TaskSteerAssertion{
			Kind:     kind,
			Path:     p,
			JSONPath: jp,
			Value:    json.RawMessage(strings.TrimSpace(valRaw)),
		})
	case steerAssertFileRefs:
		p, jpRaw := splitFirstToken(rest)
		jp, err := parseSteerJSONPath(jpRaw)
		if err != nil {
			return uiprotocol.TaskSteerAssertion{}, err
		}
		return validateSteerAssertion(uiprotocol.TaskSteerAssertion{
			Kind:     kind,
			Path:     p,
			JSONPath: jp,
		})
	default:
		return uiprotocol.TaskSteerAssertion{}, fmt.Errorf("不支持的断言类型")
	}
}

func parseKeyValueAssertionClause(kind, rest string) (uiprotocol.TaskSteerAssertion, error) {
	var a uiprotocol.TaskSteerAssertion
	a.Kind = kind
	fields := splitShellLikeTokens(rest)
	for _, tok := range fields {
		k, v, hasEq := strings.Cut(tok, "=")
		if !hasEq {
			return uiprotocol.TaskSteerAssertion{}, fmt.Errorf("无法解析参数 %q", SafeText(tok))
		}
		k = strings.ToLower(strings.TrimSpace(k))
		v = strings.TrimSpace(v)
		switch k {
		case "path":
			a.Path = v
		case "name":
			a.Name = v
		case "text":
			a.Text = v
		case "json_path", "jsonpath":
			jp, err := parseSteerJSONPath(v)
			if err != nil {
				return uiprotocol.TaskSteerAssertion{}, err
			}
			a.JSONPath = jp
		case "value":
			a.Value = json.RawMessage(v)
		default:
			return uiprotocol.TaskSteerAssertion{}, fmt.Errorf("不支持的断言字段 %q", SafeText(k))
		}
	}
	return validateSteerAssertion(a)
}

func mapInlineAssertionKind(tok string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(tok)) {
	case steerAssertFileContains, "包含", "文件包含", "文件包含文本":
		return steerAssertFileContains, true
	case steerAssertFileNotContains, "不包含", "不含", "文件不包含", "文件不包含文本":
		return steerAssertFileNotContains, true
	case steerAssertJSONEquals, "json等于", "json匹配", "json字段匹配":
		return steerAssertJSONEquals, true
	case steerAssertFileRefs, "引用存在", "文件引用", "json引用", "json引用文件存在":
		return steerAssertFileRefs, true
	default:
		return "", false
	}
}

func splitFirstToken(s string) (string, string) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", ""
	}
	idx := strings.IndexAny(s, " \t\u3000")
	if idx < 0 {
		return s, ""
	}
	return s[:idx], strings.TrimSpace(s[idx+1:])
}

func splitShellLikeTokens(s string) []string {
	var tokens []string
	var cur strings.Builder
	var quote byte
	inTok := false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if quote != 0 {
			if ch == '\\' && i+1 < len(s) && quote == '"' {
				cur.WriteByte(ch)
				cur.WriteByte(s[i+1])
				i++
				continue
			}
			if ch == quote {
				// 保留 value="..." 内的 JSON 引号，仅在整 token 被引号包裹时剥离
				if !strings.HasPrefix(cur.String(), "value=") {
					quote = 0
					continue
				}
				cur.WriteByte(ch)
				quote = 0
				continue
			}
			cur.WriteByte(ch)
			continue
		}
		if ch == '"' || ch == '\'' {
			inTok = true
			quote = ch
			if strings.HasPrefix(cur.String(), "value=") {
				cur.WriteByte(ch)
			}
			continue
		}
		if ch == ' ' || ch == '\t' {
			if inTok {
				tokens = append(tokens, cur.String())
				cur.Reset()
				inTok = false
			}
			continue
		}
		inTok = true
		cur.WriteByte(ch)
	}
	if inTok {
		tokens = append(tokens, cur.String())
	}
	return tokens
}

// formatSteerAssertionSummary 生成面向用户的声明式验收断言摘要（不暴露内部协议键名）。
func formatSteerAssertionSummary(a uiprotocol.TaskSteerAssertion) string {
	var parts []string
	if name := lineText(a.Name); name != "" {
		parts = append(parts, "「"+name+"」")
	}
	parts = append(parts, steerAssertionKindLabel(a.Kind))
	if p := lineText(a.Path); p != "" {
		parts = append(parts, "路径 "+p)
	}
	switch strings.TrimSpace(a.Kind) {
	case steerAssertFileContains:
		if a.Text != "" {
			parts = append(parts, "包含「"+clip(lineText(a.Text), 48)+"」")
		}
	case steerAssertFileNotContains:
		if a.Text != "" {
			parts = append(parts, "不含「"+clip(lineText(a.Text), 48)+"」")
		}
	case steerAssertJSONEquals:
		if len(a.JSONPath) > 0 {
			parts = append(parts, "字段 "+lineText(formatSteerJSONPath(a.JSONPath)))
		}
		if len(a.Value) > 0 {
			parts = append(parts, "等于 "+clip(lineText(string(a.Value)), 48))
		}
	case steerAssertFileRefs:
		if len(a.JSONPath) > 0 {
			parts = append(parts, "引用字段 "+lineText(formatSteerJSONPath(a.JSONPath)))
		}
	}
	return strings.Join(parts, " · ")
}

func steerAcceptanceStatusLabel(status string) string {
	switch strings.TrimSpace(status) {
	case uiprotocol.TaskSteerAcceptanceBound:
		return "已绑定可机器核验断言"
	case uiprotocol.TaskSteerAcceptancePendingVerification:
		return "暂缺声明式断言（旧机验通过后需补断言复验或人工复核）"
	case uiprotocol.TaskSteerAcceptanceHumanApproved:
		return "已由人工复核核准放行（非全量机器断言通过）"
	case uiprotocol.TaskSteerAcceptanceHumanRejected:
		return "已由人工复核驳回"
	case uiprotocol.TaskSteerAcceptanceNotRequired, "":
		return "无需额外补充断言"
	default:
		return SafeText(status)
	}
}

// formatSteerAcceptanceLines 以统一口径渲染预览、编辑、撤回与确认页的补充验收断言信息。
func formatSteerAcceptanceLines(acc uiprotocol.TaskSteerAcceptanceOut, goalChanged bool, width int) []string {
	var lines []string
	add := func(text string) {
		if strings.TrimSpace(text) == "" {
			return
		}
		lines = append(lines, wrap(SafeText(text), width)...)
	}
	status := strings.TrimSpace(acc.Status)
	if status == "" {
		if len(acc.Assertions) > 0 || acc.AssertionCount > 0 {
			status = uiprotocol.TaskSteerAcceptanceBound
		} else if goalChanged {
			status = uiprotocol.TaskSteerAcceptancePendingVerification
		} else {
			status = uiprotocol.TaskSteerAcceptanceNotRequired
		}
	}
	head := "验收绑定：" + steerAcceptanceStatusLabel(status)
	count := acc.AssertionCount
	if count == 0 {
		count = len(acc.Assertions)
	}
	if count > 0 {
		head += fmt.Sprintf("（共 %d 条）", count)
	}
	if d := goalDisplayID(acc.AssertionDigest); d != "" {
		head += " · 摘要 " + d
	}
	add(head)
	if summary := strings.TrimSpace(acc.Summary); summary != "" {
		add("验收说明：" + summary)
	}
	for i, a := range acc.Assertions {
		add(fmt.Sprintf("  %d) %s", i+1, formatSteerAssertionSummary(a)))
	}
	if len(acc.Assertions) == 0 && goalChanged && status == uiprotocol.TaskSteerAcceptancePendingVerification {
		add("  （未提供声明式断言：保留现有流程；后续仍可在同一冻结候选上补充断言复验或人工复核）")
	}
	return lines
}

// --- 可复用的声明式验收断言编辑器（同时服务于“补充要求”与“冻结候选补断言复验”）---

type steerAssertionEditor struct {
	items     []uiprotocol.TaskSteerAssertion
	cursor    int
	editing   bool
	editIndex int // -1 新增；>=0 修改已有项
	field     int // 0=类型, 1=相对路径, 2=匹配文本或JSON路径, 3=期望JSON值(仅json_equals), 4=名称(可选)
	kindIdx   int
	pathInput textinput.Model
	arg1Input textinput.Model
	arg2Input textinput.Model
	nameInput textinput.Model
	errMsg    string
}

func newSteerAssertionEditor() steerAssertionEditor {
	mk := func(placeholder string, limit int) textinput.Model {
		in := textinput.New()
		in.Prompt = ""
		in.Placeholder = placeholder
		in.CharLimit = limit
		return in
	}
	return steerAssertionEditor{
		editIndex: -1,
		pathInput: mk("候选内相对路径，如 README.md 或 config/app.json", steerAssertionMaxPathBytes),
		arg1Input: mk("期望包含/不包含的文本，或 JSON 路径（如 version / server.port）", steerAssertionMaxTextBytes),
		arg2Input: mk("期望 JSON 值，如 \"2.0\"、true、8080", steerAssertionMaxJSONBytes),
		nameInput: mk("可选断言名称（留空自动命名）", steerAssertionMaxNameBytes),
	}
}

func (e *steerAssertionEditor) Items() []uiprotocol.TaskSteerAssertion {
	return cloneTaskSteerAssertions(e.items)
}

func (e *steerAssertionEditor) SetItems(items []uiprotocol.TaskSteerAssertion) {
	e.items = cloneTaskSteerAssertions(items)
	e.cursor = clampInt(e.cursor, 0, max(len(e.items)-1, 0))
	e.CloseEditor()
}

func (e *steerAssertionEditor) CloseEditor() {
	e.editing = false
	e.editIndex = -1
	e.field = 0
	e.errMsg = ""
	e.blurInputs()
}

func (e *steerAssertionEditor) blurInputs() {
	e.pathInput.Blur()
	e.arg1Input.Blur()
	e.arg2Input.Blur()
	e.nameInput.Blur()
}

func (e *steerAssertionEditor) currentKind() string {
	return steerAssertionKinds[clampInt(e.kindIdx, 0, len(steerAssertionKinds)-1)].kind
}

func (e *steerAssertionEditor) fieldOrder() []int {
	if e.currentKind() == steerAssertJSONEquals {
		return []int{0, 1, 2, 3, 4}
	}
	return []int{0, 1, 2, 4}
}

func (e *steerAssertionEditor) syncFocus() {
	e.blurInputs()
	if !e.editing {
		return
	}
	switch e.field {
	case 1:
		e.pathInput.Focus()
	case 2:
		e.arg1Input.Focus()
	case 3:
		e.arg2Input.Focus()
	case 4:
		e.nameInput.Focus()
	}
}

func (e *steerAssertionEditor) OpenAdd() {
	e.editing = true
	e.editIndex = -1
	e.kindIdx = 0
	e.field = 1 // 默认先聚焦路径，←/→ 或 Shift+Tab 可切类型
	e.errMsg = ""
	e.pathInput.SetValue("")
	e.arg1Input.SetValue("")
	e.arg2Input.SetValue("")
	e.nameInput.SetValue("")
	e.syncPlaceholders()
	e.syncFocus()
}

func (e *steerAssertionEditor) OpenEditSelected() bool {
	if len(e.items) == 0 {
		return false
	}
	idx := clampInt(e.cursor, 0, len(e.items)-1)
	a := e.items[idx]
	e.editing = true
	e.editIndex = idx
	e.kindIdx = steerAssertionKindIndex(a.Kind)
	e.field = 1
	e.errMsg = ""
	e.pathInput.SetValue(a.Path)
	switch a.Kind {
	case steerAssertFileContains, steerAssertFileNotContains:
		e.arg1Input.SetValue(a.Text)
		e.arg2Input.SetValue("")
	case steerAssertJSONEquals:
		e.arg1Input.SetValue(formatSteerJSONPath(a.JSONPath))
		e.arg2Input.SetValue(string(a.Value))
	case steerAssertFileRefs:
		e.arg1Input.SetValue(formatSteerJSONPath(a.JSONPath))
		e.arg2Input.SetValue("")
	}
	e.nameInput.SetValue(a.Name)
	e.syncPlaceholders()
	e.syncFocus()
	return true
}

func (e *steerAssertionEditor) syncPlaceholders() {
	switch e.currentKind() {
	case steerAssertFileContains:
		e.arg1Input.Placeholder = "期望文件包含的文本（非空）"
	case steerAssertFileNotContains:
		e.arg1Input.Placeholder = "期望文件不包含的文本（非空）"
	case steerAssertJSONEquals:
		e.arg1Input.Placeholder = "JSON 路径（点分，如 version 或 server.port）"
		e.arg2Input.Placeholder = "期望 JSON 值（如 \"2.0\"、true、8080）"
	case steerAssertFileRefs:
		e.arg1Input.Placeholder = "JSON 路径（指向候选内相对文件路径或路径数组）"
	}
}

func (e *steerAssertionEditor) DeleteSelected() bool {
	if len(e.items) == 0 {
		return false
	}
	idx := clampInt(e.cursor, 0, len(e.items)-1)
	e.items = append(e.items[:idx], e.items[idx+1:]...)
	e.cursor = clampInt(e.cursor, 0, max(len(e.items)-1, 0))
	return true
}

func (e *steerAssertionEditor) ClearAll() bool {
	if len(e.items) == 0 {
		return false
	}
	e.items = nil
	e.cursor = 0
	return true
}

func (e *steerAssertionEditor) MoveCursor(delta int) {
	if len(e.items) == 0 {
		e.cursor = 0
		return
	}
	e.cursor = clampInt(e.cursor+delta, 0, len(e.items)-1)
}

func (e *steerAssertionEditor) cycleField(back bool) {
	order := e.fieldOrder()
	pos := 0
	for i, f := range order {
		if f == e.field {
			pos = i
			break
		}
	}
	e.field = order[(pos+stepDir(back)+len(order))%len(order)]
	e.syncFocus()
}

func (e *steerAssertionEditor) buildCurrentAssertion() (uiprotocol.TaskSteerAssertion, error) {
	kind := e.currentKind()
	a := uiprotocol.TaskSteerAssertion{
		Kind: kind,
		Name: strings.TrimSpace(e.nameInput.Value()),
		Path: strings.TrimSpace(e.pathInput.Value()),
	}
	switch kind {
	case steerAssertFileContains, steerAssertFileNotContains:
		a.Text = e.arg1Input.Value()
	case steerAssertJSONEquals:
		jp, err := parseSteerJSONPath(e.arg1Input.Value())
		if err != nil {
			return uiprotocol.TaskSteerAssertion{}, err
		}
		a.JSONPath = jp
		a.Value = json.RawMessage(strings.TrimSpace(e.arg2Input.Value()))
	case steerAssertFileRefs:
		jp, err := parseSteerJSONPath(e.arg1Input.Value())
		if err != nil {
			return uiprotocol.TaskSteerAssertion{}, err
		}
		a.JSONPath = jp
	}
	return validateSteerAssertion(a)
}

// HandleEditorKey 处理声明式断言编辑子表单按键。
// 返回 saved=true 表示已校验并写入列表，closed=true 表示已退出子表单。
func (e *steerAssertionEditor) HandleEditorKey(msg tea.KeyPressMsg) (saved bool, closed bool, cmd tea.Cmd) {
	key := msg.String()
	switch key {
	case "esc":
		e.CloseEditor()
		return false, true, nil
	case "tab", "shift+tab":
		e.cycleField(key == "shift+tab")
		return false, false, nil
	case "up":
		if e.field == 0 {
			e.kindIdx = (e.kindIdx - 1 + len(steerAssertionKinds)) % len(steerAssertionKinds)
			e.syncPlaceholders()
			return false, false, nil
		}
		e.cycleField(true)
		return false, false, nil
	case "down":
		if e.field == 0 {
			e.kindIdx = (e.kindIdx + 1) % len(steerAssertionKinds)
			e.syncPlaceholders()
			return false, false, nil
		}
		e.cycleField(false)
		return false, false, nil
	case "left", "right":
		if e.field == 0 {
			e.kindIdx = (e.kindIdx + stepDir(key == "left") + len(steerAssertionKinds)) % len(steerAssertionKinds)
			e.syncPlaceholders()
			return false, false, nil
		}
	case "enter":
		item, err := e.buildCurrentAssertion()
		if err != nil {
			e.errMsg = err.Error()
			return false, false, nil
		}
		if e.editIndex >= 0 && e.editIndex < len(e.items) {
			e.items[e.editIndex] = item
			e.cursor = e.editIndex
		} else {
			if len(e.items) >= steerAssertionMaxCount {
				e.errMsg = fmt.Sprintf("声明式断言数量不能超过 %d 条", steerAssertionMaxCount)
				return false, false, nil
			}
			e.items = append(e.items, item)
			e.cursor = len(e.items) - 1
		}
		e.CloseEditor()
		return true, true, nil
	}
	switch e.field {
	case 1:
		e.pathInput, cmd = e.pathInput.Update(msg)
	case 2:
		e.arg1Input, cmd = e.arg1Input.Update(msg)
	case 3:
		e.arg2Input, cmd = e.arg2Input.Update(msg)
	case 4:
		e.nameInput, cmd = e.nameInput.Update(msg)
	}
	e.errMsg = ""
	return false, false, cmd
}

// HandleEditorPaste 仅向当前聚焦的断言文本输入栏粘贴，绝不自动保存或提交。
func (e *steerAssertionEditor) HandleEditorPaste(msg tea.PasteMsg) tea.Cmd {
	if !e.editing {
		return nil
	}
	var cmd tea.Cmd
	switch e.field {
	case 1:
		e.pathInput, cmd = e.pathInput.Update(msg)
	case 2:
		e.arg1Input, cmd = e.arg1Input.Update(msg)
	case 3:
		e.arg2Input, cmd = e.arg2Input.Update(msg)
	case 4:
		e.nameInput, cmd = e.nameInput.Update(msg)
	}
	e.errMsg = ""
	return cmd
}

func (e *steerAssertionEditor) RenderEditorLines(width int) []string {
	inputW := max(width-14, 12)
	resizeTextInput(&e.pathInput, inputW)
	resizeTextInput(&e.arg1Input, inputW)
	resizeTextInput(&e.arg2Input, inputW)
	resizeTextInput(&e.nameInput, inputW)

	meta := steerAssertionKinds[clampInt(e.kindIdx, 0, len(steerAssertionKinds)-1)]
	title := "── 新增声明式验收断言（纯数据，不含脚本或命令；Tab 切项，Enter 保存，Esc 取消）──"
	if e.editIndex >= 0 {
		title = fmt.Sprintf("── 修改第 %d 条声明式验收断言（Tab 切项，Enter 保存，Esc 取消）──", e.editIndex+1)
	}
	lines := []string{
		clip(SafeText(title), width),
		clip(fmt.Sprintf("%s断言类型（←/→ 切换）：%s — %s", selectMark(e.field == 0), meta.label, meta.desc), width),
		clip(fmt.Sprintf("%s相对路径：%s", selectMark(e.field == 1), e.pathInput.View()), width),
	}
	arg1Label := "匹配文本："
	if meta.kind == steerAssertJSONEquals || meta.kind == steerAssertFileRefs {
		arg1Label = "JSON路径："
	}
	lines = append(lines, clip(fmt.Sprintf("%s%s%s", selectMark(e.field == 2), arg1Label, e.arg1Input.View()), width))
	if meta.kind == steerAssertJSONEquals {
		lines = append(lines, clip(fmt.Sprintf("%s期望JSON：%s", selectMark(e.field == 3), e.arg2Input.View()), width))
	}
	lines = append(lines, clip(fmt.Sprintf("%s名称可选：%s", selectMark(e.field == 4), e.nameInput.View()), width))
	if e.errMsg != "" {
		lines = append(lines, wrap("校验未通过："+SafeText(e.errMsg), width)...)
	}
	return lines
}

func (e *steerAssertionEditor) RenderListLines(width int, focused bool, header string, emptyHint string) []string {
	var lines []string
	lines = append(lines, wrap(selectMark(focused)+SafeText(header), width)...)
	if len(e.items) == 0 {
		lines = append(lines, wrap("    "+SafeText(emptyHint), width)...)
		return lines
	}
	for i, a := range e.items {
		cur := "  "
		if i == e.cursor {
			cur = "▸ "
		}
		lines = append(lines, wrap(fmt.Sprintf("  %s%d) %s", cur, i+1, formatSteerAssertionSummary(a)), width)...)
	}
	return lines
}
