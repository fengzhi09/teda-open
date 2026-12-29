package conversation

import (
	"path"
	"regexp"
	"strings"
	"unicode/utf8"

	"teda/internal/uiprotocol"
)

const (
	// workOfferMarker 是已移除旧本地开工协议的遗留尾标，仅保留用于确定性校验拒绝非法注入。
	workOfferMarker = "【确认后开工】"
	// mcodeNoticePrefix 是 mcode 可能附加在回答末尾的模型替换通知前缀。
	mcodeNoticePrefix = "Model replacement: requested"
)

// turnReq 是 Conversation 串行通道里的一轮请求。
type turnReq struct {
	mcp                   MCPTurn
	profession            *ProfessionTurn
	planning              *GoalPlanningTurn
	proposeGoal           bool
	goalID                string
	text                  string
	supportsDraftQuestion bool
	supportsDataDisplay   bool
	cancelNote            string
	actionContext         *AdviserActionContext
	goalContext           *GoalConsultation
	goalTurn              *GoalTurn
}

// turnReceipt 记录已受理 command_id 的原始请求，用于幂等重放与冲突检测。
type turnReceipt struct {
	profession            *uiprotocol.ProfessionVersion
	planningAction        string
	planningRevision      uint64
	proposeGoal           bool
	text                  string
	supportsDraftQuestion bool
	supportsDataDisplay   bool
	answerKey             string
	goalID                string
	retestSelectionID     string
}

// mcodeNoticeTailRe 严格匹配完整的 mcode 模型替换通知并锚定到文本末尾；
// 模型名必须非空且不含空白，仅英文前缀相似、内容残缺或其后还有业务内容时均不匹配。
// 两个捕获组分别取请求模型与实际提供方，供宿主生成中文未核实详情，绝不回显英文整句。
var mcodeNoticeTailRe = regexp.MustCompile(regexp.QuoteMeta(mcodeNoticePrefix) +
	` ([^\s]+), served by ([^\s]+) \(runtime_selection: runtime_selected_different_effective_model\)\.$`)

// mcodeNoticeTailPrefixRe 匹配文本末尾可能继续长成完整通知的“真前缀”：
// 要么是 Model replacement: requested 的逐字前缀，要么是完整前缀后接模型名、served by、
// runtime_selection 等继续前缀；必须以 Model 的首字符开头，空串绝不匹配。
var mcodeNoticeTailPrefixRe = regexp.MustCompile(
	`(?:` + optionalLiteralPattern(mcodeNoticePrefix) +
		`|` + regexp.QuoteMeta(mcodeNoticePrefix) +
		`(?: [^\s]*)?` +
		`(?:` + optionalLiteralPattern(", served by ") + `)?` +
		`(?: [^\s]*)?` +
		`(?:` + optionalLiteralPattern(" (runtime_selection: runtime_selected_different_effective_model).") + `)?` +
		`)$`)

// optionalLiteralPattern 返回“首字符必需、其余逐字可选”的正则，空串绝不匹配。
func optionalLiteralPattern(lit string) string {
	if lit == "" {
		return ""
	}
	if len(lit) == 1 {
		return regexp.QuoteMeta(lit)
	}
	return regexp.QuoteMeta(lit[:1]) + "(?:" + optionalLiteralPattern(lit[1:]) + ")?"
}

// mcodeNotice 是从严格末尾通知解析出的模型替换信息；字段来自模型正文，不代表宿主真实路由。
type mcodeNotice struct {
	Requested string
	Served    string
}

// splitTrailingMcodeNotices 仅在解析副本上去除所有紧贴文本末尾的完整 mcode 模型替换通知，
// 兼容与正文紧贴、以空格或换行分隔以及分块到达；通知不完整或其后仍有业务内容时原样保留。
// 返回剥离后的正文与按出现顺序的通知；不修改原始字符串。
func splitTrailingMcodeNotices(s string) (string, []mcodeNotice) {
	var notices []mcodeNotice
	for {
		trimmed := strings.TrimRight(s, " \t\n\r\v\f")
		if trimmed == "" {
			return s, notices
		}
		loc := mcodeNoticeTailRe.FindStringSubmatchIndex(trimmed)
		if loc == nil {
			return s, notices
		}
		notices = append([]mcodeNotice{{Requested: trimmed[loc[2]:loc[3]], Served: trimmed[loc[4]:loc[5]]}}, notices...)
		s = trimmed[:loc[0]]
	}
}

// stripTrailingMcodeNotice 仅在解析副本上去除紧贴文本末尾的完整 mcode 模型替换通知。
func stripTrailingMcodeNotice(s string) string {
	kept, _ := splitTrailingMcodeNotices(s)
	return kept
}

// mcodeNoticeHoldback 返回 s 末尾必须暂缓的字节数：完整可剥离通知（含重复与尾随空白）
// 或仍可能长成完整通知的真前缀；两者都没有时返回 0。
func mcodeNoticeHoldback(s string) int {
	if s == "" {
		return 0
	}
	if kept, notices := splitTrailingMcodeNotices(s); len(notices) > 0 {
		return len(s) - len(kept)
	}
	loc := mcodeNoticeTailPrefixRe.FindStringIndex(s)
	if loc == nil {
		return 0
	}
	return len(s) - loc[0]
}

func displayRelPath(p string) string {
	p = strings.TrimSpace(strings.ReplaceAll(p, "\\", "/"))
	if p == "" {
		return "."
	}
	cleaned := path.Clean(p)
	cleaned = strings.TrimPrefix(cleaned, "./")
	if cleaned == "" {
		return "."
	}
	return cleaned
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	for maxBytes > 0 && !utf8.RuneStart(s[maxBytes]) {
		maxBytes--
	}
	return s[:maxBytes]
}
