package session

import (
	"regexp"
	"strings"
)

// secretSuffixes 是规范化后可判定为凭据字段的键名后缀。
var secretSuffixes = []string{
	"token", "password", "passwd", "pwd", "secret", "apikey", "privatekey",
	"credential", "credentials", "authorization", "cookie", "cookies",
	"accesskey", "sessionkey",
}

var (
	// 私钥块只保留首尾标记，中间内容整体遮蔽。
	rePrivateKey = regexp.MustCompile(`(?s)(-----BEGIN [A-Z ]*PRIVATE KEY-----).*?(-----END [A-Z ]*PRIVATE KEY-----|\z)`)
	// URL 中的用户名口令。
	reURLUserinfo = regexp.MustCompile(`(?i)([a-z][a-z0-9+.-]*://)[^\s/"'@]+@`)
	// JSON 对象里的键值，值可以是字符串或其它标量。
	reJSONField = regexp.MustCompile(`"([^"\r\n]{1,64})"(\s*:\s*)("(?:[^"\\]|\\.)*"|[^,}\]\r\n]+)`)
	// 被转义引号包裹的 JSON 键值，出现在 JSON 字符串内部的嵌套 JSON 里。
	reEscapedJSONField = regexp.MustCompile(`\\"([^"\\\r\n]{1,64})\\"(\s*:\s*)(\\"(?:[^"\\]|\\.)*\\"|[^,}\]\r\n]+)`)
	// Bearer 凭据，键名可能被转义引号包裹。
	reBearer         = regexp.MustCompile(`(?i)(authorization\\?"?[ \t]*:[ \t]*\\?"?)[ \t]*Bearer[ \t]+[^\s"\\,}]+`)
	reBareAPIKey     = regexp.MustCompile(`(?i)\bsk-[a-z0-9_-]{8,}`)
	reBearerAnywhere = regexp.MustCompile(`(?i)\bBearer[ \t]+[^\s"\\,}]+`)
	// 请求头形式的键值，值可以含空格（如 Bearer），因此匹配到行尾。
	reHeaderField = regexp.MustCompile(`(?i)([A-Za-z0-9_.-]{1,64})([ \t]*:[ \t]*)([^\r\n]*)`)
	// 环境变量和命令行参数形式的键值，值是单个词或引号串。
	reAssignField = regexp.MustCompile(`(?i)([A-Za-z0-9_.-]{1,64})([ \t]*=[ \t]*)("[^"\r\n]*"?|'[^'\r\n]*'?|[^\s,;"'\r\n]+)`)
)

// Redact 对文本做结构凭据遮蔽：按键名位置遮蔽口令、令牌和私钥，不改动其它内容。
//
// 遮蔽依据是结构位置（键名、请求头、URL 用户信息、私钥块）及少数固定令牌前缀，
// 不猜测任意字符串是否为密钥，因此没有这些标记的凭据不会被识别。
func Redact(text string) string {
	if text == "" {
		return text
	}
	text = rePrivateKey.ReplaceAllString(text, "$1[已遮蔽]$2")
	text = reBareAPIKey.ReplaceAllString(text, "[已遮蔽]")
	text = reURLUserinfo.ReplaceAllString(text, "$1[已遮蔽]@")
	text = reBearer.ReplaceAllString(text, "${1}Bearer [已遮蔽]")
	text = reBearerAnywhere.ReplaceAllString(text, "Bearer [已遮蔽]")
	for _, rule := range keyedRules {
		text = rule.re.ReplaceAllStringFunc(text, func(m string) string {
			g := rule.re.FindStringSubmatch(m)
			if !isSecretKey(g[1]) {
				return m
			}
			return rule.quote + g[1] + rule.quote + g[2] + rule.mask
		})
	}
	return text
}

// keyedRules 依次是 JSON 字段、转义 JSON 字段、请求头与赋值形式；四条的捕获组一致：
// 1 键名、2 分隔符、3 值。quote 与 mask 按各自语法把键名和遮蔽占位包回去。
var keyedRules = []struct {
	re          *regexp.Regexp
	quote, mask string
}{
	{reJSONField, `"`, `"[已遮蔽]"`},
	{reEscapedJSONField, `\\"`, `\\"[已遮蔽]\\"`},
	{reHeaderField, "", "[已遮蔽]"},
	{reAssignField, "", "[已遮蔽]"},
}

// isSecretKey 判断键名是否指向凭据。
func isSecretKey(key string) bool {
	norm := normalizeKey(key)
	if norm == "" {
		return false
	}
	for _, suffix := range secretSuffixes {
		if strings.HasSuffix(norm, suffix) {
			return true
		}
	}
	return false
}

// normalizeKey 去掉大小写与分隔符差异，使 api_key、API-KEY、apiKey 得到同一结果。
func normalizeKey(key string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(key) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	return b.String()
}
