package tui

import (
	"fmt"
	"net"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"teda/internal/uiprotocol"
)

const (
	interactionMaxGrantTTLSeconds = 86400 // 与引擎 maxGrantTTL (24h) 一致
	interactionMaxInputTextBytes  = 4096  // 与引擎 maxInputTextBytes 一致
	interactionMaxURLBytes        = 2048  // 与引擎 maxURLBytes 一致
	interactionMaxIDLen           = 160   // 与引擎 validateRequiredID 一致

	interactionCredentialHint = "如需提供凭据，请前往目标待答中的「凭据」专用入口，或在目标页面/应用内人工完成。"
)

var (
	interactionSensitiveQueryKeys = map[string]struct{}{
		"password":      {},
		"passwd":        {},
		"pwd":           {},
		"secret":        {},
		"token":         {},
		"access_token":  {},
		"refresh_token": {},
		"id_token":      {},
		"api_key":       {},
		"apikey":        {},
		"auth":          {},
		"authorization": {},
		"session":       {},
		"session_id":    {},
		"sid":           {},
		"cookie":        {},
		"credential":    {},
		"credentials":   {},
		"private_key":   {},
		"client_secret": {},
	}

	reInteractionBearerOrBasic = regexp.MustCompile(`(?i)\b(bearer|basic)\s+[A-Za-z0-9._~+/=-]{6,}`)
	reInteractionAuthHeader    = regexp.MustCompile(`(?i)\bauthorization\s*[:=]\s*[^\s,;]+`)
	reInteractionKeyValueCred  = regexp.MustCompile(`(?i)\b(password|passwd|pwd|passphrase|secret|token|access_token|refresh_token|id_token|auth_token|api_key|apikey|client_secret|private_key|cookie|session_id)\s*[:=]\s*[^\s&;,]+`)
	reInteractionZHKeyValCred  = regexp.MustCompile(`(密码|口令|密钥|私钥|令牌|凭据)\s*[:=：]\s*\S+`)
	reInteractionKnownSecret   = regexp.MustCompile(`\b(sk-[A-Za-z0-9_-]{8,}|gh[pousr]_[A-Za-z0-9]{12,}|github_pat_[A-Za-z0-9_]{16,}|xox[baprs]-[A-Za-z0-9-]{10,}|AKIA[0-9A-Z]{16}|AIza[0-9A-Za-z_-]{20,}|eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,})\b`)
	reInteractionPEMBlock      = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]+-----`)
	reInteractionURLWithUser   = regexp.MustCompile(`(?i)\bhttps?://[^/\s@]+@`)
	reInteractionInlineURL     = regexp.MustCompile(`(?i)\bhttps?://[^\s"'<>]+`)

	interactionSensitiveControlRoles = map[string]struct{}{
		"password":      {},
		"password-text": {},
		"secret":        {},
		"passphrase":    {},
		"credential":    {},
		"otp":           {},
		"pin":           {},
		"terminal":      {},
	}

	interactionSensitiveControlKeywords = []string{
		"password", "passwd", "passphrase", "secret", "credential",
		"apikey", "api_key", "api-key",
		"access_token", "access-token", "auth_token", "auth-token",
		"private_key", "private-key", "pincode", "pin_code", "pin-code",
		"totp", "cvv",
		"密码", "口令", "私钥", "密钥", "凭据", "令牌", "动态码", "验证码",
	}

	interactionUnsafeLocatorTokens = []string{
		"\x00", "\n", "\r",
		"javascript:", "vbscript:", "data:",
		"=>", "function(", "eval(", "document.", "window.", "constructor",
	}

	interactionDeniedApps = map[string]string{
		"keepass":       "密码管理器",
		"keepassxc":     "密码管理器",
		"bitwarden":     "密码管理器",
		"1password":     "密码管理器",
		"seahorse":      "密钥管理器",
		"gnome-keyring": "密钥管理器",
		"kwallet":       "密钥管理器",
		"pinentry":      "密钥认证弹窗",
		"pinentry-gtk":  "密钥认证弹窗",
		"pinentry-qt":   "密钥认证弹窗",
		"ssh-askpass":   "SSH 密钥弹窗",
		"gcr-prompter":  "密钥认证弹窗",
		"polkit":        "系统认证弹窗",
		"polkit-gnome":  "系统认证弹窗",
		"pkexec":        "提权程序",
		"sudo":          "提权程序",
	}

	interactionSensitiveTitleKeywords = []string{
		"authenticate", "authentication required", "unlock keyring", "enter password",
		"ssh-askpass", "pinentry", "keepass", "1password", "bitwarden",
		"身份验证", "解锁密钥环", "输入密码",
	}
)

func isInteractionSensitiveQueryKey(k string) bool {
	lk := strings.ToLower(strings.TrimSpace(k))
	if lk == "" {
		return false
	}
	if _, ok := interactionSensitiveQueryKeys[lk]; ok {
		return true
	}
	for key := range interactionSensitiveQueryKeys {
		if strings.Contains(lk, key) {
			return true
		}
	}
	return false
}

func containsInteractionCredential(raw string) bool {
	if strings.TrimSpace(raw) == "" {
		return false
	}
	if reInteractionBearerOrBasic.MatchString(raw) ||
		reInteractionAuthHeader.MatchString(raw) ||
		reInteractionKeyValueCred.MatchString(raw) ||
		reInteractionZHKeyValCred.MatchString(raw) ||
		reInteractionKnownSecret.MatchString(raw) ||
		reInteractionPEMBlock.MatchString(raw) ||
		reInteractionURLWithUser.MatchString(raw) {
		return true
	}
	for _, candidate := range reInteractionInlineURL.FindAllString(raw, -1) {
		u, err := url.Parse(candidate)
		if err != nil {
			continue
		}
		if u.User != nil {
			return true
		}
		for k, vals := range u.Query() {
			if isInteractionSensitiveQueryKey(k) {
				return true
			}
			for _, v := range vals {
				if reInteractionBearerOrBasic.MatchString(v) ||
					reInteractionKnownSecret.MatchString(v) ||
					reInteractionPEMBlock.MatchString(v) {
					return true
				}
			}
		}
	}
	return false
}

func isSensitiveInteractionControl(c uiprotocol.InteractionControlRef) (bool, string) {
	if c.Sensitive {
		return true, "控件带有敏感标记(sensitive=true)"
	}
	role := strings.ToLower(strings.TrimSpace(c.Role))
	role = strings.ReplaceAll(role, "_", "-")
	if _, bad := interactionSensitiveControlRoles[role]; bad {
		return true, fmt.Sprintf("控件角色 %q 属于敏感/密码类控件", c.Role)
	}
	for _, field := range []struct {
		name string
		val  string
	}{
		{"控件标签(Label)", c.Label},
		{"控件编号(ControlID)", c.ControlID},
		{"控件定位器(Locator)", c.Locator},
	} {
		lv := strings.ToLower(strings.TrimSpace(field.val))
		if lv == "" {
			continue
		}
		for _, kw := range interactionSensitiveControlKeywords {
			if strings.Contains(lv, kw) {
				return true, fmt.Sprintf("%s命中敏感控件关键字 %q", field.name, kw)
			}
		}
	}
	return false, ""
}

func isUnsafeInteractionLocator(locator string) bool {
	if strings.TrimSpace(locator) == "" {
		return false
	}
	ll := strings.ToLower(locator)
	for _, tok := range interactionUnsafeLocatorTokens {
		if strings.Contains(ll, tok) {
			return true
		}
	}
	return false
}

func isSensitiveWindowAppOrTitle(appID, title string) (bool, string) {
	la := strings.ToLower(strings.TrimSpace(appID))
	if la != "" {
		if desc, denied := interactionDeniedApps[la]; denied {
			return true, fmt.Sprintf("目标应用 %q 属于受禁%s", appID, desc)
		}
		for token, desc := range interactionDeniedApps {
			if strings.HasPrefix(la, token+"-") || strings.HasSuffix(la, "."+token) || strings.Contains(la, "."+token+".") {
				return true, fmt.Sprintf("目标应用 %q 属于受禁%s", appID, desc)
			}
		}
	}
	lt := strings.ToLower(strings.TrimSpace(title))
	if lt != "" {
		for _, kw := range interactionSensitiveTitleKeywords {
			if strings.Contains(lt, kw) {
				return true, fmt.Sprintf("窗口标题命中认证/敏感关键字 %q", kw)
			}
		}
	}
	return false, ""
}

// inspectProposalSensitivity 按真实协议字段评估提案的敏感状态。
func inspectProposalSensitivity(p uiprotocol.InteractionProposal) (bool, string) {
	if p.NormalizedParams.Sensitive {
		return true, "动作参数含敏感标记(params.sensitive=true)"
	}
	if p.NormalizedParams.FullScreen {
		return true, "动作参数请求全屏读取/截图(full_screen=true)"
	}
	if sens, reason := isSensitiveInteractionControl(p.Control); sens {
		return true, reason
	}
	if p.Target.Kind == uiprotocol.InteractionTargetWindow {
		if sens, reason := isSensitiveWindowAppOrTitle(p.Target.AppID, p.Target.WindowTitle); sens {
			return true, reason
		}
	}
	return false, ""
}

func validateInteractionID(raw, name string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", fmt.Errorf("%s 不能为空", name)
	}
	if len(s) > interactionMaxIDLen {
		return "", fmt.Errorf("%s 过长（上限 %d 字节）", name, interactionMaxIDLen)
	}
	if s == "*" || strings.Contains(s, "*") {
		return "", fmt.Errorf("%s 禁止使用通配符 *", name)
	}
	if s == "." || s == ".." || strings.Contains(s, "..") {
		return "", fmt.Errorf("%s 含非法路径段", name)
	}
	for _, r := range s {
		if unicode.IsControl(r) || unicode.IsSpace(r) || r == '/' || r == '\\' {
			return "", fmt.Errorf("%s 含非法空白或路径字符", name)
		}
	}
	return s, nil
}

func validateInteractionWindowID(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", fmt.Errorf("窗口编号 (WindowID) 不能为空，禁止使用模糊窗口标题代替窗口身份")
	}
	if s == "*" || strings.Contains(s, "*") {
		return "", fmt.Errorf("窗口编号 (WindowID) 禁止使用通配符 *")
	}
	if len(s) > interactionMaxIDLen {
		return "", fmt.Errorf("窗口编号 (WindowID) 过长")
	}
	if s == "." || s == ".." || strings.Contains(s, "..") {
		return "", fmt.Errorf("窗口编号 (WindowID) 含非法路径段")
	}
	for _, r := range s {
		isASCIIID := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') ||
			r == '-' || r == '_' || r == '.' || r == ':'
		if !isASCIIID {
			return "", fmt.Errorf("窗口编号 (WindowID) 仅允许精确 ASCII 窗口标识（如 0x1a2b 或 win-1），禁止用模糊窗口标题代替窗口身份")
		}
	}
	return s, nil
}

func normalizeInteractionHost(scheme, hostport string) string {
	hostport = strings.TrimSpace(hostport)
	if hostport == "" {
		return ""
	}
	h, p, err := net.SplitHostPort(hostport)
	if err != nil {
		return strings.ToLower(hostport)
	}
	h = strings.ToLower(strings.TrimSpace(h))
	if h == "" {
		return ""
	}
	if (scheme == "http" && p == "80") || (scheme == "https" && p == "443") {
		if strings.Contains(h, ":") {
			return "[" + h + "]"
		}
		return h
	}
	return net.JoinHostPort(h, p)
}

// validateAndNormalizeInteractionURL 与引擎 sanitize.go:validateAndNormalizeURL 保持一致。
func validateAndNormalizeInteractionURL(raw string) (origin, normURL string, sensitive bool, err error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", "", false, fmt.Errorf("URL 不能为空")
	}
	if len(raw) > interactionMaxURLBytes {
		return "", "", false, fmt.Errorf("URL 过长（上限 %d 字节）", interactionMaxURLBytes)
	}
	if strings.Contains(raw, "*") {
		return "", "", false, fmt.Errorf("URL 禁止包含通配符 *")
	}
	u, parseErr := url.Parse(raw)
	if parseErr != nil {
		return "", "", false, fmt.Errorf("URL 格式非法")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", "", false, fmt.Errorf("仅允许 http:// 或 https:// 地址，拒绝 %q", u.Scheme)
	}
	if u.User != nil {
		return "", "", true, fmt.Errorf("URL 禁止携带认证凭据(userinfo)")
	}
	if strings.TrimSpace(u.Host) == "" || strings.TrimSpace(u.Hostname()) == "" {
		return "", "", false, fmt.Errorf("URL 缺少主机名")
	}
	for k, vals := range u.Query() {
		if isInteractionSensitiveQueryKey(k) {
			return "", "", true, fmt.Errorf("URL 查询参数 %q 疑似携带凭据或令牌", k)
		}
		for _, v := range vals {
			if containsInteractionCredential(v) {
				return "", "", true, fmt.Errorf("URL 查询值疑似携带凭据或密钥")
			}
		}
	}
	if u.Fragment != "" && containsInteractionCredential(u.Fragment) {
		return "", "", true, fmt.Errorf("URL 片段疑似携带凭据或密钥")
	}
	host := normalizeInteractionHost(scheme, u.Host)
	if host == "" {
		return "", "", false, fmt.Errorf("URL 主机名非法")
	}
	rawPath := u.EscapedPath()
	if strings.Contains(rawPath, "..") || strings.Contains(u.Path, "..") {
		return "", "", false, fmt.Errorf("URL 路径禁止包含上级目录段 ..")
	}
	cleanPath := u.Path
	if cleanPath == "" {
		cleanPath = "/"
	} else {
		cleanPath = path.Clean(cleanPath)
		if !strings.HasPrefix(cleanPath, "/") {
			cleanPath = "/" + cleanPath
		}
	}
	origin = scheme + "://" + host
	norm := &url.URL{
		Scheme:   scheme,
		Host:     host,
		Path:     cleanPath,
		RawQuery: u.RawQuery,
	}
	return origin, norm.String(), false, nil
}

func validateAndNormalizeInteractionOrigin(raw string) (origin string, sensitive bool, err error) {
	origin, normURL, sensitive, err := validateAndNormalizeInteractionURL(raw)
	if err != nil {
		return "", sensitive, err
	}
	u, parseErr := url.Parse(normURL)
	if parseErr != nil {
		return "", false, fmt.Errorf("站点来源解析失败")
	}
	if (u.Path != "" && u.Path != "/") || u.RawQuery != "" {
		return "", false, fmt.Errorf("站点来源 (SiteOrigin) 不得包含路径或查询参数，请仅填写如 https://example.test")
	}
	return origin, false, nil
}

func validateInteractionPathPrefix(raw string) (string, bool, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", false, nil
	}
	if containsInteractionCredential(s) {
		return "", true, fmt.Errorf("路径前缀疑似包含凭据或密钥")
	}
	if !strings.HasPrefix(s, "/") || strings.Contains(s, "..") {
		return "", false, fmt.Errorf("路径前缀 (PathPrefix) 必须以 / 开头且不得包含 ..")
	}
	return path.Clean(s), false, nil
}

func interactionRequiredScope(action string) (string, bool) {
	switch action {
	case uiprotocol.InteractionActionRead, uiprotocol.InteractionActionVerify:
		return uiprotocol.InteractionScopeObserve, true
	case uiprotocol.InteractionActionScreenshot:
		return uiprotocol.InteractionScopeScreenshot, true
	case uiprotocol.InteractionActionClick, uiprotocol.InteractionActionInput, uiprotocol.InteractionActionNavigate:
		return uiprotocol.InteractionScopeInteract, true
	default:
		return "", false
	}
}

func interactionScopeLabel(scope string) string {
	switch scope {
	case uiprotocol.InteractionScopeObserve:
		return "只读观察"
	case uiprotocol.InteractionScopeScreenshot:
		return "局部截图"
	case uiprotocol.InteractionScopeInteract:
		return "控件交互"
	default:
		return scope
	}
}

func interactionSideEffectLabel(level string) string {
	switch level {
	case "read_only":
		return "read_only（只读无写入）"
	case "state_change":
		return "state_change（可能改变外部状态）"
	case "":
		return "-"
	default:
		return level
	}
}

func interactionActionAllowedForTarget(action, targetKind string) bool {
	if action == uiprotocol.InteractionActionNavigate && targetKind != uiprotocol.InteractionTargetSite {
		return false
	}
	return true
}

func interactionDriverTargetKinds(driverKind string) []string {
	switch strings.ToLower(strings.TrimSpace(driverKind)) {
	case "browser":
		return []string{uiprotocol.InteractionTargetSite}
	case "desktop":
		return []string{uiprotocol.InteractionTargetWindow}
	default:
		return []string{uiprotocol.InteractionTargetSite, uiprotocol.InteractionTargetWindow}
	}
}

func interactionActionNeedsControl(action string) bool {
	return action == uiprotocol.InteractionActionClick || action == uiprotocol.InteractionActionInput
}

func interactionActionSupportsControl(action string) bool {
	switch action {
	case uiprotocol.InteractionActionClick, uiprotocol.InteractionActionInput,
		uiprotocol.InteractionActionRead, uiprotocol.InteractionActionVerify:
		return true
	default:
		return false
	}
}

// --- 授权匹配评估（供审批核查弹窗清晰展示影响与授权状态） ---

type interactionGrantMatch struct {
	matched bool
	grant   *uiprotocol.InteractionGrant
	reason  string
}

func interactionPathMatchesPrefix(targetPath, prefix string) bool {
	if prefix == "" || prefix == "/" {
		return true
	}
	if targetPath == prefix {
		return true
	}
	return strings.HasPrefix(targetPath, prefix+"/")
}

func interactionURLMatchesRule(rawURL string, rule uiprotocol.InteractionTargetScopeRule) bool {
	origin, normURL, _, err := validateAndNormalizeInteractionURL(rawURL)
	if err != nil {
		return false
	}
	ruleOrigin, _, err := validateAndNormalizeInteractionOrigin(rule.SiteOrigin)
	if err != nil || origin != ruleOrigin {
		return false
	}
	if rule.PathPrefix == "" || rule.PathPrefix == "/" {
		return true
	}
	u, err := url.Parse(normURL)
	if err != nil {
		return false
	}
	return interactionPathMatchesPrefix(u.Path, rule.PathPrefix)
}

func interactionTargetMatchesRule(
	target uiprotocol.InteractionTargetRef,
	action string,
	params uiprotocol.InteractionActionParams,
	rule uiprotocol.InteractionTargetScopeRule,
) bool {
	if target.Kind != rule.Kind {
		return false
	}
	switch target.Kind {
	case uiprotocol.InteractionTargetSite:
		ruleOrigin, _, err := validateAndNormalizeInteractionOrigin(rule.SiteOrigin)
		if err != nil {
			return false
		}
		targetOrigin := target.SiteOrigin
		if targetOrigin != "" {
			if norm, _, oerr := validateAndNormalizeInteractionOrigin(targetOrigin); oerr == nil {
				targetOrigin = norm
			}
		} else if target.URL != "" {
			if norm, _, _, uerr := validateAndNormalizeInteractionURL(target.URL); uerr == nil {
				targetOrigin = norm
			}
		}
		if targetOrigin != ruleOrigin {
			return false
		}
		if target.URL != "" && !interactionURLMatchesRule(target.URL, rule) {
			return false
		}
		if action == uiprotocol.InteractionActionNavigate {
			if params.URL == "" || !interactionURLMatchesRule(params.URL, rule) {
				return false
			}
		}
		return true
	case uiprotocol.InteractionTargetWindow:
		if target.AppID != rule.AppID {
			return false
		}
		if rule.ProcessID > 0 && target.ProcessID != rule.ProcessID {
			return false
		}
		if rule.WindowID != "" && target.WindowID != rule.WindowID {
			return false
		}
		if rule.WindowTitlePrefix != "" && !strings.HasPrefix(target.WindowTitle, rule.WindowTitlePrefix) {
			return false
		}
		return true
	default:
		return false
	}
}

// interactionGrantEval 描述单一授权在当前目标上下文与时间下的实时生效判定。
type interactionGrantEval struct {
	effective bool
	bucket    string // "active" | "revoked" | "expired" | "disabled" | "pending_verify" | "stale_revision" | "goal_inactive" | "goal_mismatch" | "inactive"
	label     string
	reason    string
}

// interactionGrantEntry 将授权原始数据与实时生效判定绑定，确保列表、计数、光标与详情同源一致。
type interactionGrantEntry struct {
	grant uiprotocol.InteractionGrant
	eval  interactionGrantEval
}

// evaluateInteractionGrantEffective 按授权状态、目标归属、目标修订、驱动启用状态与当前时间重新计算授权是否生效；
// 严格白名单放行，绝不把过期、停用、撤销、旧修订或待核实算作生效授权。
func evaluateInteractionGrantEffective(
	g uiprotocol.InteractionGrant,
	goalID string,
	goalRev uint64,
	goalStatus string,
	drivers []uiprotocol.InteractionDriverStatus,
	pendingRevokeGrantID string,
	now time.Time,
) interactionGrantEval {
	if goalID != "" && g.GoalID != "" && g.GoalID != goalID {
		return interactionGrantEval{
			effective: false,
			bucket:    "goal_mismatch",
			label:     "异目标",
			reason:    fmt.Sprintf("该授权归属目标 %s，与当前目标 %s 不一致，不计入当前有效授权。", SafeText(g.GoalID), SafeText(goalID)),
		}
	}
	status := strings.ToLower(strings.TrimSpace(g.Status))
	if status == "revoked" || (g.RevokedAt != nil && !g.RevokedAt.IsZero()) {
		reason := "该授权已撤销，不计入有效授权，不可执行。"
		if g.RevokedAt != nil && !g.RevokedAt.IsZero() {
			reason = fmt.Sprintf("该授权已于 %s 撤销，不计入有效授权，不可执行。", formatInteractionTime(*g.RevokedAt))
		}
		if strings.TrimSpace(g.RevokedReason) != "" {
			reason += " 原因：" + SafeText(g.RevokedReason)
		}
		return interactionGrantEval{
			effective: false,
			bucket:    "revoked",
			label:     "已撤销",
			reason:    reason,
		}
	}
	if pendingRevokeGrantID != "" && g.GrantID == pendingRevokeGrantID {
		return interactionGrantEval{
			effective: false,
			bucket:    "pending_verify",
			label:     "撤权待核实",
			reason:    "该授权上次撤权请求失联结果不明，在只读核实完成前不计入有效授权（绝不自动重发）。",
		}
	}
	switch status {
	case "disabled", "suspended", "paused", "inactive":
		return interactionGrantEval{
			effective: false,
			bucket:    "disabled",
			label:     "已停用",
			reason:    fmt.Sprintf("该授权处于停用/非活动状态（%s），不计入有效授权。", SafeText(g.Status)),
		}
	case "canceled", "cancelled":
		return interactionGrantEval{
			effective: false,
			bucket:    "disabled",
			label:     "已取消",
			reason:    "该授权已取消，不计入有效授权。",
		}
	case "", "pending", "pending_verify", "pending_verification", "unverified", "verifying", "unknown":
		raw := firstNonEmpty(strings.TrimSpace(g.Status), "空")
		return interactionGrantEval{
			effective: false,
			bucket:    "pending_verify",
			label:     "待核实",
			reason:    fmt.Sprintf("该授权状态为「%s」（待核实），在确认生效前不计入有效授权。", SafeText(raw)),
		}
	case "expired":
		return interactionGrantEval{
			effective: false,
			bucket:    "expired",
			label:     "已过期",
			reason:    fmt.Sprintf("该授权已过期（到期:%s），不计入有效授权。", formatInteractionTime(g.ExpiresAt)),
		}
	}
	if g.ExpiresAt.IsZero() {
		return interactionGrantEval{
			effective: false,
			bucket:    "pending_verify",
			label:     "待核实",
			reason:    "该授权缺少明确到期时间，视为待核实，不计入有效授权。",
		}
	}
	if !now.Before(g.ExpiresAt) {
		return interactionGrantEval{
			effective: false,
			bucket:    "expired",
			label:     "已过期",
			reason:    fmt.Sprintf("当前时间已超过有效期（到期:%s），已自动归入历史且不计入有效授权。", formatInteractionTime(g.ExpiresAt)),
		}
	}
	if status != "active" {
		return interactionGrantEval{
			effective: false,
			bucket:    "inactive",
			label:     "未生效",
			reason:    fmt.Sprintf("该授权状态为 %s（非 active），不计入有效授权。", SafeText(g.Status)),
		}
	}
	if gs := strings.ToLower(strings.TrimSpace(goalStatus)); gs != "" && gs != "active" {
		return interactionGrantEval{
			effective: false,
			bucket:    "goal_inactive",
			label:     "目标非活动",
			reason:    fmt.Sprintf("当前目标状态为 %s，历史授权不再生效。", SafeText(goalStatus)),
		}
	}
	if goalRev > 0 {
		if g.GoalRevision == 0 {
			return interactionGrantEval{
				effective: false,
				bucket:    "pending_verify",
				label:     "待核实",
				reason:    fmt.Sprintf("该授权缺少目标修订绑定（当前目标 r%d），待核实，不计入有效授权。", goalRev),
			}
		}
		if g.GoalRevision != goalRev {
			return interactionGrantEval{
				effective: false,
				bucket:    "stale_revision",
				label:     fmt.Sprintf("旧修订r%d", g.GoalRevision),
				reason:    fmt.Sprintf("该授权绑定于旧目标修订 r%d（当前目标 r%d），已失效，需按最新修订重新授权。", g.GoalRevision, goalRev),
			}
		}
	}
	for _, d := range drivers {
		if d.ID != g.DriverID {
			continue
		}
		if !d.Enabled {
			return interactionGrantEval{
				effective: false,
				bucket:    "disabled",
				label:     "驱动已停用",
				reason:    fmt.Sprintf("对应驱动 %s 当前已停用，该授权暂不生效。", SafeText(g.DriverID)),
			}
		}
		if g.DriverVersion != "" && d.Version != "" && g.DriverVersion != d.Version {
			return interactionGrantEval{
				effective: false,
				bucket:    "stale_revision",
				label:     "驱动版本变更",
				reason:    fmt.Sprintf("授权绑定驱动版本 v%s 与当前驱动版本 v%s 不一致，不再生效。", SafeText(g.DriverVersion), SafeText(d.Version)),
			}
		}
		break
	}
	return interactionGrantEval{
		effective: true,
		bucket:    "active",
		label:     "有效",
		reason:    fmt.Sprintf("当前生效（目标修订 r%d，到期:%s）。", g.GoalRevision, formatInteractionTime(g.ExpiresAt)),
	}
}

func evaluateInteractionGrantMatch(p uiprotocol.InteractionProposal, grants []uiprotocol.InteractionGrant) interactionGrantMatch {
	return evaluateInteractionGrantMatchWithContext(p, grants, nil, "", interactionNow())
}

func evaluateInteractionGrantMatchWithContext(
	p uiprotocol.InteractionProposal,
	grants []uiprotocol.InteractionGrant,
	drivers []uiprotocol.InteractionDriverStatus,
	pendingRevokeGrantID string,
	now time.Time,
) interactionGrantMatch {
	requirePractice := p.Delivery != nil && p.Delivery.Mode == uiprotocol.InteractionDeliveryModePresalesPractice
	var (
		seenRevoked               bool
		seenExpired               bool
		seenDisabled              bool
		seenPendingVerify         bool
		seenRevisionDrift         bool
		seenScopeDenied           bool
		seenTargetOutScope        bool
		seenPracticeWindowMissing bool
		seenDriverVerDrift        bool
	)
	for i := range grants {
		g := grants[i]
		if g.GoalID != p.GoalID || g.DriverID != p.DriverID {
			continue
		}
		if g.DriverVersion != "" && p.DriverVersion != "" && g.DriverVersion != p.DriverVersion {
			seenDriverVerDrift = true
			continue
		}
		hasScope := slices.Contains(g.Scopes, p.RequiredScope)
		matchesTarget := false
		matchesPracticeTarget := false
		for _, rule := range g.AllowedTargets {
			if interactionTargetMatchesRule(p.Target, p.Action, p.NormalizedParams, rule) {
				matchesTarget = true
				if !requirePractice || rule.PracticeWindow {
					matchesPracticeTarget = true
					break
				}
			}
		}
		ev := evaluateInteractionGrantEffective(g, p.GoalID, p.GoalRevision, "active", drivers, pendingRevokeGrantID, now)
		if !ev.effective {
			if hasScope && matchesTarget && (!requirePractice || matchesPracticeTarget) {
				switch ev.bucket {
				case "revoked":
					seenRevoked = true
				case "expired":
					seenExpired = true
				case "disabled":
					seenDisabled = true
				case "pending_verify":
					seenPendingVerify = true
				case "stale_revision":
					seenRevisionDrift = true
				default:
					seenDisabled = true
				}
			}
			continue
		}
		if !hasScope {
			seenScopeDenied = true
			continue
		}
		if !matchesTarget {
			seenTargetOutScope = true
			continue
		}
		if requirePractice && !matchesPracticeTarget {
			seenPracticeWindowMissing = true
			continue
		}
		cp := g
		reason := fmt.Sprintf("有效授权 %s（范围:%s，到期:%s）", SafeText(g.GrantID), strings.Join(g.Scopes, ","), formatInteractionTime(g.ExpiresAt))
		if requirePractice {
			reason = fmt.Sprintf("有效练习窗口授权 %s（PracticeWindow=true，范围:%s，到期:%s）", SafeText(g.GrantID), strings.Join(g.Scopes, ","), formatInteractionTime(g.ExpiresAt))
		}
		return interactionGrantMatch{
			matched: true,
			grant:   &cp,
			reason:  reason,
		}
	}
	switch {
	case seenRevoked:
		return interactionGrantMatch{reason: fmt.Sprintf("所需 %s 授权已撤销", p.RequiredScope)}
	case seenExpired:
		return interactionGrantMatch{reason: fmt.Sprintf("所需 %s 授权已过期", p.RequiredScope)}
	case seenDisabled:
		return interactionGrantMatch{reason: fmt.Sprintf("所需 %s 授权或驱动已停用", p.RequiredScope)}
	case seenPendingVerify:
		return interactionGrantMatch{reason: fmt.Sprintf("所需 %s 授权处于待核实状态，尚未生效", p.RequiredScope)}
	case seenRevisionDrift:
		return interactionGrantMatch{reason: "现有授权绑定于旧目标修订"}
	case seenPracticeWindowMissing:
		return interactionGrantMatch{reason: "目标窗口授权未标记为练习窗口 (PracticeWindow=true)，禁止填入客服草稿"}
	case seenTargetOutScope:
		return interactionGrantMatch{reason: "目标站点或窗口超出当前目标授权范围"}
	case seenScopeDenied:
		return interactionGrantMatch{reason: fmt.Sprintf("当前授权不包含独立作用域 %s", p.RequiredScope)}
	case seenDriverVerDrift:
		return interactionGrantMatch{reason: "授权绑定的驱动版本与提案不一致"}
	default:
		if requirePractice {
			return interactionGrantMatch{reason: fmt.Sprintf("缺少驱动 %s 的已标记练习窗口 (PracticeWindow=true) %s 有效授权", SafeText(p.DriverID), SafeText(p.RequiredScope))}
		}
		return interactionGrantMatch{reason: fmt.Sprintf("缺少驱动 %s 的 %s 有效授权", SafeText(p.DriverID), SafeText(p.RequiredScope))}
	}
}

func formatInteractionTime(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.Local().Format("2006-01-02 15:04:05")
}

func formatInteractionTarget(t uiprotocol.InteractionTargetRef) string {
	switch t.Kind {
	case uiprotocol.InteractionTargetSite:
		base := firstNonEmpty(t.URL, t.SiteOrigin, "未指定站点")
		if t.ContextID != "" {
			return fmt.Sprintf("%s (ctx:%s)", base, t.ContextID)
		}
		return base
	case uiprotocol.InteractionTargetWindow:
		var parts []string
		if t.AppID != "" {
			parts = append(parts, "app="+t.AppID)
		}
		if t.WindowID != "" {
			parts = append(parts, "win="+t.WindowID)
		}
		if t.ProcessID > 0 {
			parts = append(parts, fmt.Sprintf("pid=%d", t.ProcessID))
		}
		if t.ContextID != "" {
			parts = append(parts, "ctx="+t.ContextID)
		}
		if t.WindowTitle != "" {
			parts = append(parts, "「"+t.WindowTitle+"」")
		}
		if len(parts) == 0 {
			return "未指定窗口"
		}
		return strings.Join(parts, " ")
	default:
		return firstNonEmpty(t.Kind, "未知目标")
	}
}

func formatInteractionControl(c uiprotocol.InteractionControlRef) string {
	if c.ControlID == "" && c.Role == "" && c.Locator == "" && c.Label == "" {
		return "（整页/整窗）"
	}
	var parts []string
	if c.ControlID != "" {
		parts = append(parts, c.ControlID)
	}
	if c.Role != "" {
		parts = append(parts, "role="+c.Role)
	}
	if c.Locator != "" {
		parts = append(parts, "locator="+c.Locator)
	}
	if c.Label != "" {
		parts = append(parts, "label="+c.Label)
	}
	return strings.Join(parts, " | ")
}

// interactionNow 提供当前时间，仅作变量以便单测确定性验证过期时间边界。
var interactionNow = time.Now

func interactionProposalStatusLabel(status string) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "pending":
		return "待审批"
	case "approved":
		return "已批准"
	case "claimed":
		return "已领取执行中"
	case "executed":
		return "已执行"
	case "rejected":
		return "已拒绝"
	case "expired":
		return "已过期"
	case "canceled":
		return "已取消"
	case "":
		return "未知"
	default:
		return status
	}
}

func interactionReceiptStatusLabel(status string) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "running":
		return "执行中"
	case "succeeded":
		return "已成功"
	case "failed":
		return "执行失败"
	case "canceled":
		return "已取消"
	case "timed_out":
		return "执行超时"
	case "disconnected":
		return "连接中断"
	case "revoked":
		return "撤权中止"
	case "interrupted":
		return "执行中断"
	case "unknown":
		return "状态不明"
	case "":
		return "未知"
	default:
		return status
	}
}

func interactionEffectStatusLabel(status string) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "confirmed", "confirmed_applied":
		return "已确认生效"
	case "not_applied":
		return "未生效"
	case "unknown":
		return "效果不明"
	case "reconciled_applied":
		return "核对已生效"
	case "reconciled_not_applied":
		return "核对未生效"
	case "verification_mismatch":
		return "核验不一致"
	case "":
		return "未知"
	default:
		return status
	}
}

func interactionStopStateLabel(state string) string {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "", "none":
		return "无"
	case "stop_requested":
		return "已请求停止"
	case "stopped":
		return "已确认停止"
	default:
		return state
	}
}

func interactionReceiptNeedsReconcile(r uiprotocol.InteractionReceipt) bool {
	if r.NeedsReconcile {
		return true
	}
	ef := strings.ToLower(strings.TrimSpace(r.EffectStatus))
	if ef == "unknown" {
		return true
	}
	st := strings.ToLower(strings.TrimSpace(r.Status))
	if st == "unknown" && ef == "" {
		return true
	}
	return false
}

func interactionReceiptIsInFlight(r uiprotocol.InteractionReceipt) bool {
	st := strings.ToLower(strings.TrimSpace(r.Status))
	ss := strings.ToLower(strings.TrimSpace(r.StopState))
	return st == "running" || ss == "stop_requested"
}

func interactionReceiptIsAbnormalTerminal(r uiprotocol.InteractionReceipt) bool {
	switch strings.ToLower(strings.TrimSpace(r.Status)) {
	case "failed", "canceled", "timed_out", "disconnected", "revoked", "interrupted", "unknown":
		return true
	default:
		return false
	}
}

func interactionAwaitingStageLabel(item interactionAwaitingReceipt) string {
	if item.stage == "claimed" {
		return "已领取执行中 · 待回执"
	}
	if item.locallyDispatched {
		return "已批准已派发 · 待回执"
	}
	return "已批准 · 待回执"
}

// findInteractionReceiptForProposal 严格按 proposal_id 与目标归属匹配执行回执，
// 绝不允许同目标或同动作类型的历史旧回执抵充新提案。
func findInteractionReceiptForProposal(
	proposalID, goalID string,
	receipts []uiprotocol.InteractionReceipt,
) *uiprotocol.InteractionReceipt {
	proposalID = strings.TrimSpace(proposalID)
	if proposalID == "" {
		return nil
	}
	for i := range receipts {
		r := &receipts[i]
		if r.ProposalID != proposalID {
			continue
		}
		if goalID != "" && r.GoalID != "" && r.GoalID != goalID {
			continue
		}
		return r
	}
	return nil
}

func canApprovedProposalStillExecute(
	proposal uiprotocol.InteractionProposal,
	goalID string,
	goalRev uint64,
	goalStatus string,
	grants []uiprotocol.InteractionGrant,
	drivers []uiprotocol.InteractionDriverStatus,
	now time.Time,
) bool {
	if goalID == "" || (proposal.GoalID != "" && proposal.GoalID != goalID) {
		return false
	}
	if gs := strings.ToLower(strings.TrimSpace(goalStatus)); gs != "" && gs != "active" {
		return false
	}
	if goalRev > 0 && proposal.GoalRevision > 0 && proposal.GoalRevision != goalRev {
		return false
	}
	if !proposal.ExpiresAt.IsZero() && !now.Before(proposal.ExpiresAt) {
		return false
	}
	if len(grants) > 0 {
		if !evaluateInteractionGrantMatchWithContext(proposal, grants, drivers, "", now).matched {
			return false
		}
	}
	return true
}

func isInteractionProposalAwaitingReceipt(
	proposal uiprotocol.InteractionProposal,
	goalID string,
	goalRev uint64,
	goalStatus string,
	grants []uiprotocol.InteractionGrant,
	drivers []uiprotocol.InteractionDriverStatus,
	receipts []uiprotocol.InteractionReceipt,
	now time.Time,
) bool {
	if goalID == "" || proposal.GoalID != goalID {
		return false
	}
	st := strings.ToLower(strings.TrimSpace(proposal.Status))
	if st != "approved" && st != "claimed" {
		return false
	}
	if findInteractionReceiptForProposal(proposal.ProposalID, goalID, receipts) != nil {
		return false
	}
	if st == "claimed" {
		return true
	}
	return canApprovedProposalStillExecute(proposal, goalID, goalRev, goalStatus, grants, drivers, now)
}

func deriveInteractionAwaitingReceipts(
	goalID string,
	goalRev uint64,
	data uiprotocol.InteractionGetOut,
	hasData bool,
	dispatched map[string]interactionDispatchedApproval,
	now time.Time,
) []interactionAwaitingReceipt {
	if goalID == "" {
		return nil
	}
	effGoalRev := goalRev
	if hasData && (data.GoalID == "" || data.GoalID == goalID) && data.GoalRevision > 0 {
		effGoalRev = data.GoalRevision
	}
	effGoalStatus := ""
	var proposals []uiprotocol.InteractionProposal
	var receipts []uiprotocol.InteractionReceipt
	var grants []uiprotocol.InteractionGrant
	var drivers []uiprotocol.InteractionDriverStatus
	if hasData && (data.GoalID == "" || data.GoalID == goalID) {
		effGoalStatus = data.GoalStatus
		proposals = data.Proposals
		receipts = data.Receipts
		grants = data.Grants
		drivers = data.Drivers
	}

	serverPropIDs := make(map[string]struct{}, len(proposals))
	for _, p := range proposals {
		serverPropIDs[p.ProposalID] = struct{}{}
	}

	var out []interactionAwaitingReceipt
	seen := make(map[string]struct{})
	for _, p := range proposals {
		if !isInteractionProposalAwaitingReceipt(p, goalID, effGoalRev, effGoalStatus, grants, drivers, receipts, now) {
			continue
		}
		tr, hasTr := dispatched[p.ProposalID]
		stage := "approved"
		if strings.ToLower(strings.TrimSpace(p.Status)) == "claimed" {
			stage = "claimed"
		}
		seen[p.ProposalID] = struct{}{}
		out = append(out, interactionAwaitingReceipt{
			proposal:          p,
			locallyDispatched: hasTr && tr.dispatched,
			confirmedOnServer: true,
			stage:             stage,
		})
	}

	if len(dispatched) > 0 {
		ids := make([]string, 0, len(dispatched))
		for id := range dispatched {
			ids = append(ids, id)
		}
		slices.Sort(ids)
		for _, id := range ids {
			tr := dispatched[id]
			if tr.goalID != goalID || !tr.dispatched {
				continue
			}
			if _, ok := seen[id]; ok {
				continue
			}
			if _, onServer := serverPropIDs[id]; onServer {
				continue
			}
			if findInteractionReceiptForProposal(id, goalID, receipts) != nil {
				continue
			}
			if !canApprovedProposalStillExecute(tr.proposal, goalID, effGoalRev, effGoalStatus, grants, drivers, now) {
				continue
			}
			seen[id] = struct{}{}
			out = append(out, interactionAwaitingReceipt{
				proposal:          tr.proposal,
				locallyDispatched: true,
				confirmedOnServer: false,
				stage:             "approved",
			})
		}
	}
	return out
}

func pruneInteractionDispatchedTrackers(
	current map[string]interactionDispatchedApproval,
	goalID string,
	goalRev uint64,
	snapshot uiprotocol.InteractionGetOut,
	now time.Time,
) map[string]interactionDispatchedApproval {
	if len(current) == 0 {
		return nil
	}
	effGoalRev := goalRev
	if snapshot.GoalRevision > 0 {
		effGoalRev = snapshot.GoalRevision
	}
	propsByID := make(map[string]uiprotocol.InteractionProposal, len(snapshot.Proposals))
	for _, p := range snapshot.Proposals {
		propsByID[p.ProposalID] = p
	}
	next := make(map[string]interactionDispatchedApproval, len(current))
	for id, tr := range current {
		if tr.goalID != goalID || !tr.dispatched {
			continue
		}
		if findInteractionReceiptForProposal(id, goalID, snapshot.Receipts) != nil {
			continue
		}
		if liveProp, ok := propsByID[id]; ok {
			if !isInteractionProposalAwaitingReceipt(liveProp, goalID, effGoalRev, snapshot.GoalStatus, snapshot.Grants, snapshot.Drivers, snapshot.Receipts, now) {
				continue
			}
			tr.proposal = liveProp
			next[id] = tr
			continue
		}
		if !canApprovedProposalStillExecute(tr.proposal, goalID, effGoalRev, snapshot.GoalStatus, snapshot.Grants, snapshot.Drivers, now) {
			continue
		}
		next[id] = tr
	}
	if len(next) == 0 {
		return nil
	}
	return next
}

// --- T63 交付核验校验与防误报视图推导 ---

// validateInteractionRelativePreviewPath 严格校验 coding_preview 的相对预览文件路径；
// 严禁用户传入任意 URL（http/https/scheme）、绝对路径、反斜杠或 .. 冒充独立副本交付。
func validateInteractionRelativePreviewPath(raw string) (string, bool, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", false, nil
	}
	if containsInteractionCredential(s) {
		return "", true, fmt.Errorf("预览路径疑似包含凭据或密钥")
	}
	lower := strings.ToLower(s)
	if strings.Contains(s, "://") || strings.HasPrefix(s, "//") ||
		strings.HasPrefix(lower, "http:") || strings.HasPrefix(lower, "https:") ||
		strings.HasPrefix(lower, "file:") || strings.HasPrefix(lower, "javascript:") ||
		strings.HasPrefix(lower, "data:") {
		return "", false, fmt.Errorf("编程商品卡预览不接受用户 URL 冒充交付，请仅填独立副本内相对路径（如 product-card.html）或留空由服务端自动解析")
	}
	if strings.HasPrefix(s, "/") || strings.Contains(s, "\\") || strings.Contains(s, "..") {
		return "", false, fmt.Errorf("相对预览路径禁止绝对路径、反斜杠或上级目录段 ..")
	}
	if strings.ContainsAny(s, "?#") {
		return "", false, fmt.Errorf("相对预览路径禁止包含查询参数或片段")
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return "", false, fmt.Errorf("相对预览路径包含非法控制字符")
		}
	}
	clean := strings.TrimPrefix(path.Clean("/"+s), "/")
	if clean == "" || clean == "." {
		return "", false, fmt.Errorf("相对预览路径无效")
	}
	return clean, false, nil
}

// isDisallowedCodingPreviewControl 与服务端 coding_preview 控件白名单边界一致，
// 禁止在独立副本商品卡预览中点击外链或触发提交/发送控件。
func isDisallowedCodingPreviewControl(c uiprotocol.InteractionControlRef) (bool, string) {
	role := strings.ToLower(strings.TrimSpace(c.Role))
	if role == "link" || role == "submit" || role == "menuitem" {
		return true, fmt.Sprintf("商品卡预览禁止操作角色为 %q 的外链/提交控件", c.Role)
	}
	loc := strings.ToLower(strings.TrimSpace(c.Locator))
	if strings.Contains(loc, "href") || strings.HasPrefix(loc, "a[") || loc == "a" ||
		strings.Contains(loc, " a ") || strings.Contains(loc, ">a") ||
		strings.Contains(loc, "type=\"submit\"") || strings.Contains(loc, "type='submit'") || strings.Contains(loc, "type=submit") {
		return true, "商品卡预览禁止点击外链或提交表单控件"
	}
	combined := strings.ToLower(strings.TrimSpace(c.ControlID + " " + c.Label + " " + c.Locator))
	for _, kw := range []string{"send", "submit", "发送", "发出", "提交", "群发", "外链", "http://", "https://"} {
		if strings.Contains(combined, kw) {
			return true, fmt.Sprintf("商品卡预览禁止触发含 %q 的外链或发送/提交控件", kw)
		}
	}
	return false, ""
}

// isDisallowedPresalesPracticeControl 严禁客服练习窗口核验指向发送按钮或提交/外链控件。
func isDisallowedPresalesPracticeControl(c uiprotocol.InteractionControlRef) (bool, string) {
	role := strings.ToLower(strings.TrimSpace(c.Role))
	if role == "button" || role == "submit" || role == "link" || role == "menuitem" {
		return true, fmt.Sprintf("客服练习窗口仅允许填入输入框控件，禁止操作 %q 类按钮或发送控件", c.Role)
	}
	combined := strings.ToLower(strings.TrimSpace(c.ControlID + " " + c.Label + " " + c.Locator))
	for _, kw := range []string{"send", "submit", "发送", "发出", "提交", "群发", "外发", "回复并发送", "btn-send"} {
		if strings.Contains(combined, kw) {
			return true, fmt.Sprintf("客服练习窗口严禁发送或点击发送类控件（命中 %q）", kw)
		}
	}
	return false, ""
}

func interactionProposalExpired(p uiprotocol.InteractionProposal, now time.Time) bool {
	if strings.EqualFold(strings.TrimSpace(p.Status), "expired") {
		return true
	}
	return !p.ExpiresAt.IsZero() && !now.Before(p.ExpiresAt)
}

func interactionDeliveryModeLabel(mode string) string {
	switch strings.TrimSpace(mode) {
	case uiprotocol.InteractionDeliveryModeCodingPreview:
		return "编程商品卡预览"
	case uiprotocol.InteractionDeliveryModePresalesPractice:
		return "客服练习窗口填充"
	case "":
		return "未指定模式"
	default:
		return mode
	}
}

func interactionDeliveryModeShortTag(mode string) string {
	switch strings.TrimSpace(mode) {
	case uiprotocol.InteractionDeliveryModeCodingPreview:
		return "预览"
	case uiprotocol.InteractionDeliveryModePresalesPractice:
		return "练习窗"
	default:
		return "交付"
	}
}

func interactionDeliveryRawStatusLabel(status string) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "ready":
		return "就绪"
	case "withdrawn":
		return "已撤回"
	case "superseded":
		return "已被替代"
	case "draft":
		return "草稿"
	case "":
		return "未知"
	default:
		return status
	}
}

func interactionDeliveryVerifyStatusLabel(status string) string {
	switch strings.TrimSpace(status) {
	case uiprotocol.InteractionDeliveryVerifyNotVerified, "":
		return "未外部验证"
	case uiprotocol.InteractionDeliveryVerifyPendingApproval:
		return "待单次审批"
	case uiprotocol.InteractionDeliveryVerifyRunning:
		return "外部验证执行中"
	case uiprotocol.InteractionDeliveryVerifyVerified:
		return "外部动作已完成"
	case uiprotocol.InteractionDeliveryVerifyMismatch:
		return "证据不一致（已停止）"
	case uiprotocol.InteractionDeliveryVerifyFailed:
		return "外部动作失败"
	case uiprotocol.InteractionDeliveryVerifyBlocked:
		return "已拦截/取消"
	case uiprotocol.InteractionDeliveryVerifyNeedsReconcile:
		return "结果不明·待核对"
	case uiprotocol.InteractionDeliveryVerifyStale:
		return "已过时"
	default:
		return status
	}
}

func findDeliveryVerification(
	list []uiprotocol.InteractionDeliveryVerification,
	deliveryID string,
	deliveryVersion int,
) (uiprotocol.InteractionDeliveryVerification, bool) {
	deliveryID = strings.TrimSpace(deliveryID)
	for _, v := range list {
		if deliveryID != "" && v.DeliveryID != deliveryID {
			continue
		}
		if deliveryVersion > 0 && v.DeliveryVersion != deliveryVersion {
			continue
		}
		return v, true
	}
	return uiprotocol.InteractionDeliveryVerification{}, false
}

func isDeliveryVerificationMismatch(v uiprotocol.InteractionDeliveryVerification) bool {
	return v.Mismatch || v.VerificationStatus == uiprotocol.InteractionDeliveryVerifyMismatch
}

// canGrantDeliveryVerify 校验某条交付版本自身是否允许授予或核对后重新授予外部核验权限：
// 严格禁止对已撤回、非最新/旧版、非 ready 或已过时的交付授权；
// 对于仅发生外部核验不一致（mismatch）但交付本身仍为最新有效版的条目，允许用户核对后经确认显式重新授权。
func canGrantDeliveryVerify(v uiprotocol.InteractionDeliveryVerification) (bool, string) {
	if strings.TrimSpace(v.DeliveryID) == "" || v.DeliveryVersion <= 0 {
		return false, "交付缺少有效的 delivery_id 或 delivery_version，禁止核验。"
	}
	st := strings.ToLower(strings.TrimSpace(v.DeliveryStatus))
	if st == "withdrawn" {
		return false, fmt.Sprintf("交付 %s v%d 已撤回，禁止核验或重新授权。", SafeText(v.DeliveryID), v.DeliveryVersion)
	}
	if st == "superseded" || !v.IsLatest {
		return false, fmt.Sprintf("交付 %s v%d 为旧版（非最新有效版本），禁止重试或重新授权；请核验最新有效版本。", SafeText(v.DeliveryID), v.DeliveryVersion)
	}
	if st != "ready" {
		return false, fmt.Sprintf("交付 %s v%d 当前原套件状态为 %s，不可发起外部核验。", SafeText(v.DeliveryID), v.DeliveryVersion, SafeText(v.DeliveryStatus))
	}
	if v.VerificationStatus == uiprotocol.InteractionDeliveryVerifyStale {
		return false, fmt.Sprintf("交付 %s v%d 外部验证已过时，禁止重试或重新授权。", SafeText(v.DeliveryID), v.DeliveryVersion)
	}
	if !uiprotocol.IsInteractionDeliveryMode(strings.TrimSpace(v.Mode)) {
		return false, fmt.Sprintf("交付 %s v%d 不支持外部核验模式 %q。", SafeText(v.DeliveryID), v.DeliveryVersion, SafeText(v.Mode))
	}
	return true, ""
}

// deliveryMismatchReference 返回指定交付版本最新一条外部核验不一致回执的绑定编号、发生时刻与原因。
func deliveryMismatchReference(
	v uiprotocol.InteractionDeliveryVerification,
	receipts []uiprotocol.InteractionReceipt,
) (receiptID string, mismatchAt time.Time, reason string) {
	var recReason string
	for _, r := range receipts {
		if r.Delivery == nil || r.Delivery.DeliveryID != v.DeliveryID || r.Delivery.DeliveryVersion != v.DeliveryVersion {
			continue
		}
		if r.EffectStatus != "verification_mismatch" {
			continue
		}
		ts := r.StartedAt
		if r.FinishedAt != nil && !r.FinishedAt.IsZero() {
			ts = *r.FinishedAt
		}
		if mismatchAt.IsZero() || ts.After(mismatchAt) || (ts.Equal(mismatchAt) && r.ReceiptID > receiptID) {
			mismatchAt = ts
			receiptID = strings.TrimSpace(r.ReceiptID)
			recReason = strings.TrimSpace(r.ErrorMessage)
		}
	}
	if v.CheckedAt != nil && !v.CheckedAt.IsZero() {
		if mismatchAt.IsZero() || v.CheckedAt.After(mismatchAt) {
			mismatchAt = *v.CheckedAt
			if id := strings.TrimSpace(v.LatestReceiptID); id != "" {
				receiptID = id
			}
		}
	}
	if receiptID == "" {
		receiptID = strings.TrimSpace(v.LatestReceiptID)
	}
	reason = firstNonEmpty(strings.TrimSpace(v.MismatchReason), recReason, "外部验证证据与原交付预期不一致，已停止同授权后续动作。")
	return receiptID, mismatchAt, reason
}

func grantMatchesDeliveryModeAndScope(
	g uiprotocol.InteractionGrant,
	mode string,
	drivers []uiprotocol.InteractionDriverStatus,
	requiredScope string,
	driverID string,
	driverVersion string,
	target *uiprotocol.InteractionTargetRef,
) bool {
	if driverID != "" && g.DriverID != driverID {
		return false
	}
	if driverVersion != "" && g.DriverVersion != "" && g.DriverVersion != driverVersion {
		return false
	}
	driverKind := ""
	for _, d := range drivers {
		if d.ID == g.DriverID {
			driverKind = strings.ToLower(strings.TrimSpace(d.Kind))
			break
		}
	}
	switch strings.TrimSpace(mode) {
	case uiprotocol.InteractionDeliveryModeCodingPreview:
		if driverKind != "" && driverKind != "browser" {
			return false
		}
		if target != nil && target.Kind != "" && target.Kind != uiprotocol.InteractionTargetSite {
			return false
		}
		if requiredScope != "" {
			if !slices.Contains(g.Scopes, requiredScope) {
				return false
			}
		} else {
			if !slices.Contains(g.Scopes, uiprotocol.InteractionScopeObserve) &&
				!slices.Contains(g.Scopes, uiprotocol.InteractionScopeScreenshot) &&
				!slices.Contains(g.Scopes, uiprotocol.InteractionScopeInteract) {
				return false
			}
		}
		for _, rule := range g.AllowedTargets {
			if rule.Kind != uiprotocol.InteractionTargetSite {
				continue
			}
			if target != nil && target.Kind == uiprotocol.InteractionTargetSite && target.SiteOrigin != "" {
				if !interactionTargetMatchesRule(*target, "", uiprotocol.InteractionActionParams{}, rule) {
					continue
				}
			}
			return true
		}
		return false

	case uiprotocol.InteractionDeliveryModePresalesPractice:
		if driverKind != "" && driverKind != "desktop" {
			return false
		}
		if target != nil && target.Kind != "" && target.Kind != uiprotocol.InteractionTargetWindow {
			return false
		}
		if !slices.Contains(g.Scopes, uiprotocol.InteractionScopeInteract) {
			return false
		}
		if requiredScope != "" && !slices.Contains(g.Scopes, requiredScope) {
			return false
		}
		for _, rule := range g.AllowedTargets {
			if rule.Kind != uiprotocol.InteractionTargetWindow || !rule.PracticeWindow {
				continue
			}
			if target != nil && target.Kind == uiprotocol.InteractionTargetWindow && target.AppID != "" {
				if rule.AppID != target.AppID {
					continue
				}
				if rule.WindowID != "" && rule.WindowID != target.WindowID {
					continue
				}
				if rule.ProcessID > 0 && target.ProcessID > 0 && rule.ProcessID != target.ProcessID {
					continue
				}
				if rule.WindowTitlePrefix != "" && target.WindowTitle != "" && !strings.HasPrefix(target.WindowTitle, rule.WindowTitlePrefix) {
					continue
				}
			}
			return true
		}
		return false
	default:
		return false
	}
}

// findPostMismatchDeliveryGrant 检查在交付外部核验不一致之后，是否存在由用户明确签发且当前依然生效的新授权。
// 旧授权（创建时间不晚于失配时刻，或已撤销/过期/停用/旧修订）绝不会被复用或回退。
func findPostMismatchDeliveryGrant(
	v uiprotocol.InteractionDeliveryVerification,
	goalID string,
	goalRev uint64,
	goalStatus string,
	grants []uiprotocol.InteractionGrant,
	drivers []uiprotocol.InteractionDriverStatus,
	receipts []uiprotocol.InteractionReceipt,
	pendingRevokeGrantID string,
	regrants []interactionDeliveryRegrantRecord,
	requiredScope string,
	driverID string,
	driverVersion string,
	target *uiprotocol.InteractionTargetRef,
	now time.Time,
) (*uiprotocol.InteractionGrant, bool) {
	mismatchReceiptID, mismatchAt, _ := deliveryMismatchReference(v, receipts)
	var best *uiprotocol.InteractionGrant
	for i := range grants {
		g := grants[i]
		ev := evaluateInteractionGrantEffective(g, strings.TrimSpace(goalID), goalRev, goalStatus, drivers, pendingRevokeGrantID, now)
		if !ev.effective {
			continue
		}
		if !grantMatchesDeliveryModeAndScope(g, v.Mode, drivers, requiredScope, driverID, driverVersion, target) {
			continue
		}
		isPostMismatch := !mismatchAt.IsZero() && g.CreatedAt.After(mismatchAt)
		if !isPostMismatch && len(regrants) > 0 {
			for _, rec := range regrants {
				if rec.grantID != g.GrantID {
					continue
				}
				if mismatchReceiptID != "" && rec.receiptID != "" && rec.receiptID != mismatchReceiptID {
					continue
				}
				if !mismatchAt.IsZero() && !rec.mismatchAt.IsZero() && mismatchAt.After(rec.mismatchAt) {
					continue
				}
				isPostMismatch = true
				break
			}
		}
		if !isPostMismatch {
			continue
		}
		if best == nil || g.CreatedAt.After(best.CreatedAt) || (g.CreatedAt.Equal(best.CreatedAt) && g.GrantID > best.GrantID) {
			cp := g
			best = &cp
		}
	}
	return best, best != nil
}

// interactionDeliveryPresentation 描述单一交付版本的外部验证精确展示结论，
// 确保严格区分原套件交付态与外部验证态，绝不把单次读取动作成功误报成整份业务结果已通过。
type interactionDeliveryPresentation struct {
	RawStatusLabel       string
	VerifyStatusLabel    string
	Caveat               string
	ReadOnlyActionOnly   bool
	PassedAssertionCount int
	FailedAssertionCount int
	TotalAssertionCount  int
	MatchedProposals     []uiprotocol.InteractionProposal
	MatchedReceipts      []uiprotocol.InteractionReceipt
	PendingProposal      *uiprotocol.InteractionProposal
	LatestReceipt        *uiprotocol.InteractionReceipt
}

func isReadOnlyCodingAction(action string) bool {
	return action == uiprotocol.InteractionActionRead || action == uiprotocol.InteractionActionScreenshot
}

func countReceiptAssertions(r uiprotocol.InteractionReceipt) (passed, failed, total int) {
	for _, a := range r.Assertions {
		total++
		if a.Passed {
			passed++
		} else {
			failed++
		}
	}
	return passed, failed, total
}

func receiptIsSingleReadWithoutBusinessAssertion(r uiprotocol.InteractionReceipt) bool {
	if r.Delivery == nil || r.Delivery.Mode != uiprotocol.InteractionDeliveryModeCodingPreview {
		return false
	}
	if !isReadOnlyCodingAction(r.Action) {
		return false
	}
	passed, _, total := countReceiptAssertions(r)
	return total == 0 || passed == 0
}

func receiptIsCodingStepWithoutBusinessAssertion(r uiprotocol.InteractionReceipt) bool {
	if r.Delivery == nil || r.Delivery.Mode != uiprotocol.InteractionDeliveryModeCodingPreview {
		return false
	}
	if r.Status != "succeeded" || isReadOnlyCodingAction(r.Action) {
		return false
	}
	passed, _, total := countReceiptAssertions(r)
	return total == 0 || passed == 0
}

func deriveDeliveryVerificationPresentation(
	v uiprotocol.InteractionDeliveryVerification,
	proposals []uiprotocol.InteractionProposal,
	receipts []uiprotocol.InteractionReceipt,
) interactionDeliveryPresentation {
	pres := interactionDeliveryPresentation{
		RawStatusLabel:    interactionDeliveryRawStatusLabel(v.DeliveryStatus),
		VerifyStatusLabel: interactionDeliveryVerifyStatusLabel(v.VerificationStatus),
	}
	for i := range proposals {
		p := proposals[i]
		if p.Delivery == nil {
			continue
		}
		if p.Delivery.DeliveryID == v.DeliveryID && p.Delivery.DeliveryVersion == v.DeliveryVersion {
			pres.MatchedProposals = append(pres.MatchedProposals, p)
			if p.Status == "pending" && pres.PendingProposal == nil {
				cp := p
				pres.PendingProposal = &cp
			}
		}
	}
	hasInteractiveOrAssertedSuccess := false
	hasAnySucceededReceipt := false
	for i := range receipts {
		r := receipts[i]
		if r.Delivery == nil {
			continue
		}
		if r.Delivery.DeliveryID != v.DeliveryID || r.Delivery.DeliveryVersion != v.DeliveryVersion {
			continue
		}
		pres.MatchedReceipts = append(pres.MatchedReceipts, r)
		if pres.LatestReceipt == nil || r.StartedAt.After(pres.LatestReceipt.StartedAt) {
			cp := r
			pres.LatestReceipt = &cp
		}
		pCnt, fCnt, tCnt := countReceiptAssertions(r)
		pres.PassedAssertionCount += pCnt
		pres.FailedAssertionCount += fCnt
		pres.TotalAssertionCount += tCnt
		if r.Status == "succeeded" && (r.EffectStatus == "confirmed" || r.EffectStatus == "reconciled_applied") {
			hasAnySucceededReceipt = true
			if !isReadOnlyCodingAction(r.Action) || pCnt > 0 {
				hasInteractiveOrAssertedSuccess = true
			}
		}
	}

	switch v.VerificationStatus {
	case uiprotocol.InteractionDeliveryVerifyVerified:
		switch v.Mode {
		case uiprotocol.InteractionDeliveryModeCodingPreview:
			if pres.LatestReceipt != nil && receiptIsSingleReadWithoutBusinessAssertion(*pres.LatestReceipt) && !hasInteractiveOrAssertedSuccess {
				pres.ReadOnlyActionOnly = true
				pres.VerifyStatusLabel = "单次读取完成（不代表整份业务结果已通过）"
				pres.Caveat = "注意：目前仅完成单次只读观察/截图动作，不能等同于整份商品卡业务结果已通过；请继续通过授权控件执行填4/5、点击与断言回读核验。"
			} else if pres.PassedAssertionCount > 0 {
				pres.VerifyStatusLabel = fmt.Sprintf("外部动作核验通过（已通过 %d 项断言；独立于原套件结论）", pres.PassedAssertionCount)
				if pres.FailedAssertionCount > 0 {
					pres.Caveat = "说明：已由新授权完成新一轮实际结果断言核验通过；历史不一致回执与原套件验收历史均完整保留，未覆盖原记录。"
				} else {
					pres.Caveat = "说明：仅代表已执行的外部核验动作及断言通过，不替代或覆盖原套件验收历史；请确认全部预期场景均已核验。"
				}
			} else if hasAnySucceededReceipt {
				pres.ReadOnlyActionOnly = true
				pres.VerifyStatusLabel = "外部动作已执行（未含业务断言，不代表整份业务结果已通过）"
				pres.Caveat = "注意：已执行动作未携带或未完成结构化业务断言，不能等同于整份业务结果已通过；请使用 verify/断言回读实际结果。"
			} else {
				pres.ReadOnlyActionOnly = true
				pres.VerifyStatusLabel = "外部动作已完成（不代表整份业务结果已通过）"
				pres.Caveat = "注意：单次外部动作完成不等同于整份业务结果已通过，请核查回执断言与私有证据。"
			}
		case uiprotocol.InteractionDeliveryModePresalesPractice:
			pres.VerifyStatusLabel = "已填入练习窗口（仅填充对客草稿，未发送）"
			pres.Caveat = "说明：仅向已授权练习窗口填入了获准单店对客正文（不含内部依据、未发送、证据不记正文），原套件交付状态独立保留。"
		}
	case uiprotocol.InteractionDeliveryVerifyMismatch:
		pres.VerifyStatusLabel = "证据不一致（已停止同授权后续动作）"
		pres.Caveat = firstNonEmpty(v.MismatchReason, "外部验证证据与原交付预期不一致，已停止同授权后续动作；原套件交付历史保持不变。请核对证据后按 g 明确重新授权，再提交新断言复验。")
	case uiprotocol.InteractionDeliveryVerifyNeedsReconcile:
		pres.VerifyStatusLabel = "结果不明·待只读核对（禁止重试）"
		pres.Caveat = "动作中断或超时，结果不明；请按 c 发起只读核对，绝不自动重试或重放。"
	case uiprotocol.InteractionDeliveryVerifyFailed:
		pres.VerifyStatusLabel = "外部动作失败（工具失败不冒充套件失败）"
		pres.Caveat = "工具执行失败仅记入外部验证状态，不影响或改写原套件交付结论。"
	case uiprotocol.InteractionDeliveryVerifyBlocked:
		pres.VerifyStatusLabel = "已拦截/审批取消（未执行）"
		pres.Caveat = "提案已拒绝、取消、撤权或交付绑定失效，动作未执行且不自动重试。"
	case uiprotocol.InteractionDeliveryVerifyStale:
		pres.VerifyStatusLabel = "已过时（过期不重试）"
		pres.Caveat = "原交付已撤回或已有更新版本，旧版外部验证已过时，禁止重试。"
	case uiprotocol.InteractionDeliveryVerifyPendingApproval:
		pres.VerifyStatusLabel = "待单次审批（尚未执行）"
		pres.Caveat = "已有待审批核验提案，请按 Enter 打开核查弹窗人工批准或拒绝（Esc 取消不批准）。"
	case uiprotocol.InteractionDeliveryVerifyRunning:
		pres.VerifyStatusLabel = "外部验证执行中（自动只读同步）"
	case uiprotocol.InteractionDeliveryVerifyNotVerified, "":
		pres.VerifyStatusLabel = "未外部验证"
		pres.Caveat = "原套件交付已独立留存；未授权或未执行外部核验不影响原套件状态。"
	}
	return pres
}

func deliveryPreviewCacheKey(goalID, deliveryID string, deliveryVersion int) string {
	return fmt.Sprintf("%s|%s|v%d", strings.TrimSpace(goalID), strings.TrimSpace(deliveryID), deliveryVersion)
}

func formatDeliveryBindingSummary(b *uiprotocol.InteractionDeliveryBinding) string {
	if b == nil {
		return ""
	}
	parts := []string{
		fmt.Sprintf("%s(%s)", interactionDeliveryModeLabel(b.Mode), SafeText(b.Mode)),
		fmt.Sprintf("交付:%s v%d", SafeText(b.DeliveryID), b.DeliveryVersion),
	}
	if b.PreviewPath != "" {
		parts = append(parts, "预览:"+SafeText(b.PreviewPath))
	}
	if b.PatchDigest != "" {
		parts = append(parts, "补丁:"+shortHash(b.PatchDigest))
	}
	if b.Store != "" {
		parts = append(parts, "单店:"+SafeText(b.Store))
	}
	if b.PracticeWindow {
		parts = append(parts, "练习窗口:是")
	}
	return strings.Join(parts, " · ")
}
