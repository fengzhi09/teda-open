package interaction

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
)

const (
	maxInputTextBytes = 4096
	maxSummaryRunes   = 320
	maxURLBytes       = 2048
)

var (
	sensitiveQueryKeys = map[string]struct{}{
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

	reBearerOrBasic = regexp.MustCompile(`(?i)\b(bearer|basic)\s+[A-Za-z0-9._~+/=-]{6,}`)
	reAuthHeader    = regexp.MustCompile(`(?i)\bauthorization\s*[:=]\s*[^\s,;]+`)
	reKeyValueCred  = regexp.MustCompile(`(?i)\b(password|passwd|secret|token|access_token|refresh_token|api_key|apikey|client_secret|private_key|cookie|session_id)\s*[:=]\s*[^\s&;,]+`)
	reKnownSecret   = regexp.MustCompile(`\b(sk-[A-Za-z0-9_-]{8,}|ghp_[A-Za-z0-9]{12,}|gho_[A-Za-z0-9]{12,}|xox[baprs]-[A-Za-z0-9-]{10,}|AKIA[0-9A-Z]{16})\b`)
	rePEMBlock      = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]+-----`)
	reURLWithUser   = regexp.MustCompile(`(?i)\bhttps?://[^/\s@]+@`)
	reInlineURL     = regexp.MustCompile(`(?i)\bhttps?://[^\s"'<>]+`)
)

func newID(prefix string) (string, error) {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("生成唯一标识失败: %w", err)
	}
	return prefix + "_" + hex.EncodeToString(b[:]), nil
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func validateRequiredID(v, name string) error {
	s := strings.TrimSpace(v)
	if s == "" {
		return fmt.Errorf("%w: %s 不能为空", ErrInvalidInput, name)
	}
	if len(s) > 160 {
		return fmt.Errorf("%w: %s 过长", ErrInvalidInput, name)
	}
	for _, r := range s {
		if unicode.IsControl(r) || r == '/' || r == '\\' {
			return fmt.Errorf("%w: %s 含非法字符", ErrInvalidInput, name)
		}
	}
	if s == "." || s == ".." || strings.Contains(s, "..") {
		return fmt.Errorf("%w: %s 含非法路径段", ErrInvalidInput, name)
	}
	return nil
}

func validateCaller(c Caller) error {
	if !c.Role.Known() {
		return fmt.Errorf("%w: 未知调用方角色 %q", ErrInvalidInput, c.Role)
	}
	if err := validateRequiredID(c.Subject, "caller.subject"); err != nil {
		return err
	}
	if c.ClientID != "" {
		if err := validateRequiredID(c.ClientID, "caller.client_id"); err != nil {
			return err
		}
	}
	return nil
}

func containsCredential(s string) bool {
	if strings.TrimSpace(s) == "" {
		return false
	}
	return reBearerOrBasic.MatchString(s) ||
		reAuthHeader.MatchString(s) ||
		reKeyValueCred.MatchString(s) ||
		reKnownSecret.MatchString(s) ||
		rePEMBlock.MatchString(s) ||
		reURLWithUser.MatchString(s)
}

// SanitizeSummary 对外部摘要、证据说明和错误文本执行凭据剥离与长度限制，
// 确保审计、公开回执、证据引用与模型视图绝不泄露凭据或控制字符。
func SanitizeSummary(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	s = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == '\t' {
			return ' '
		}
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)

	// 先清理文本中可能出现的 URL（剥离 userinfo 与敏感查询参数）。
	s = reInlineURL.ReplaceAllStringFunc(s, sanitizeInlineURL)
	s = rePEMBlock.ReplaceAllString(s, "[REDACTED_KEY]")
	s = reBearerOrBasic.ReplaceAllString(s, "$1 [REDACTED]")
	s = reAuthHeader.ReplaceAllString(s, "authorization=[REDACTED]")
	s = reKeyValueCred.ReplaceAllString(s, "$1=[REDACTED]")
	s = reKnownSecret.ReplaceAllString(s, "[REDACTED_SECRET]")
	s = reURLWithUser.ReplaceAllString(s, "https://[REDACTED]@")

	s = strings.Join(strings.Fields(s), " ")
	runes := []rune(s)
	if len(runes) > maxSummaryRunes {
		return string(runes[:maxSummaryRunes]) + "..."
	}
	return s
}

func sanitizeInlineURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "[REDACTED_URL]"
	}
	if u.User != nil {
		u.User = nil
	}
	if u.RawQuery != "" {
		q := u.Query()
		for k := range q {
			if isSensitiveQueryKey(k) {
				q.Set(k, "REDACTED")
			}
		}
		u.RawQuery = q.Encode()
	}
	u.Fragment = ""
	return u.String()
}

func isSensitiveQueryKey(k string) bool {
	lk := strings.ToLower(strings.TrimSpace(k))
	if _, ok := sensitiveQueryKeys[lk]; ok {
		return true
	}
	for key := range sensitiveQueryKeys {
		if strings.Contains(lk, key) {
			return true
		}
	}
	return false
}

// validateAndNormalizeURL 校验 http/https URL，拒绝凭据、敏感查询参数与路径穿越，
// 返回规范化的 siteOrigin 与 URL。
func validateAndNormalizeURL(raw string) (string, string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", "", fmt.Errorf("%w: URL 不能为空", ErrInvalidInput)
	}
	if len(raw) > maxURLBytes {
		return "", "", fmt.Errorf("%w: URL 过长", ErrInvalidInput)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", "", fmt.Errorf("%w: URL 解析失败", ErrInvalidInput)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", "", fmt.Errorf("%w: 仅允许 http/https 地址，拒绝 scheme %q", ErrForbidden, u.Scheme)
	}
	if u.User != nil {
		return "", "", fmt.Errorf("%w: URL 禁止携带凭据", ErrCredentialLeakBlocked)
	}
	if strings.TrimSpace(u.Host) == "" {
		return "", "", fmt.Errorf("%w: URL 缺少主机名", ErrInvalidInput)
	}
	for k, vals := range u.Query() {
		if isSensitiveQueryKey(k) {
			return "", "", fmt.Errorf("%w: URL 查询参数 %q 疑似携带凭据", ErrCredentialLeakBlocked, k)
		}
		for _, v := range vals {
			if containsCredential(v) {
				return "", "", fmt.Errorf("%w: URL 查询值疑似携带凭据", ErrCredentialLeakBlocked)
			}
		}
	}
	host := normalizeHost(scheme, u.Host)
	if host == "" {
		return "", "", fmt.Errorf("%w: URL 主机名非法", ErrInvalidInput)
	}
	rawPath := u.EscapedPath()
	if strings.Contains(rawPath, "..") || strings.Contains(u.Path, "..") {
		return "", "", fmt.Errorf("%w: URL 路径禁止包含上级目录段", ErrInvalidInput)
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
	origin := scheme + "://" + host
	norm := &url.URL{
		Scheme:   scheme,
		Host:     host,
		Path:     cleanPath,
		RawQuery: u.RawQuery,
	}
	return origin, norm.String(), nil
}

func validateAndNormalizeOrigin(raw string) (string, error) {
	origin, normURL, err := validateAndNormalizeURL(raw)
	if err != nil {
		return "", err
	}
	u, err := url.Parse(normURL)
	if err != nil {
		return "", fmt.Errorf("%w: 站点来源解析失败", ErrInvalidInput)
	}
	if (u.Path != "" && u.Path != "/") || u.RawQuery != "" {
		return "", fmt.Errorf("%w: site_origin 不得包含路径或查询参数", ErrInvalidInput)
	}
	return origin, nil
}

func normalizeHost(scheme, hostport string) string {
	hostport = strings.TrimSpace(hostport)
	if hostport == "" {
		return ""
	}
	h, p, err := net.SplitHostPort(hostport)
	if err != nil {
		// 不含端口的纯主机或 IPv6 字面量。
		h = strings.ToLower(strings.TrimSpace(hostport))
		if h == "" {
			return ""
		}
		return h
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

func normalizeTargetRef(t TargetRef) (TargetRef, error) {
	if !t.Kind.Known() {
		return TargetRef{}, fmt.Errorf("%w: 未知目标类型 %q", ErrInvalidInput, t.Kind)
	}
	out := TargetRef{
		Kind:           t.Kind,
		ContextID:      strings.TrimSpace(t.ContextID),
		ObservationRef: normalizeObservationRef(t.ObservationRef),
	}
	if out.ContextID != "" {
		if err := validateRequiredID(out.ContextID, "target.context_id"); err != nil {
			return TargetRef{}, err
		}
	}
	switch t.Kind {
	case TargetSite:
		if strings.TrimSpace(t.URL) == "" && strings.TrimSpace(t.SiteOrigin) == "" {
			return TargetRef{}, fmt.Errorf("%w: 站点目标必须指定 site_origin 或 url", ErrInvalidInput)
		}
		if strings.TrimSpace(t.URL) != "" {
			origin, normURL, err := validateAndNormalizeURL(t.URL)
			if err != nil {
				return TargetRef{}, err
			}
			out.URL = normURL
			out.SiteOrigin = origin
		}
		if strings.TrimSpace(t.SiteOrigin) != "" {
			origin, err := validateAndNormalizeOrigin(t.SiteOrigin)
			if err != nil {
				return TargetRef{}, err
			}
			if out.SiteOrigin != "" && out.SiteOrigin != origin {
				return TargetRef{}, fmt.Errorf("%w: target.site_origin 与 target.url 来源不一致", ErrInvalidInput)
			}
			out.SiteOrigin = origin
		}
		if out.URL == "" {
			out.URL = out.SiteOrigin + "/"
		}
	case TargetWindow:
		out.AppID = strings.TrimSpace(t.AppID)
		out.WindowID = strings.TrimSpace(t.WindowID)
		out.ProcessID = t.ProcessID
		out.WindowTitle = SanitizeSummary(t.WindowTitle)
		if out.AppID == "" || out.AppID == "*" {
			return TargetRef{}, fmt.Errorf("%w: 窗口目标必须指定明确的 app_id", ErrInvalidInput)
		}
		if out.WindowID == "" || out.WindowID == "*" {
			return TargetRef{}, fmt.Errorf("%w: 窗口目标必须指定明确的 window_id", ErrInvalidInput)
		}
		if out.ProcessID < 0 {
			return TargetRef{}, fmt.Errorf("%w: process_id 不能为负数", ErrInvalidInput)
		}
	}
	return out, nil
}

func normalizeObservationRef(ref ObservationRef) ObservationRef {
	out := ObservationRef{
		ObservationID: strings.TrimSpace(ref.ObservationID),
		Revision:      strings.TrimSpace(ref.Revision),
		Digest:        strings.TrimSpace(ref.Digest),
	}
	if !ref.ObservedAt.IsZero() {
		out.ObservedAt = ref.ObservedAt.UTC()
	}
	return out
}

func normalizeScopeRule(r TargetScopeRule) (TargetScopeRule, error) {
	if !r.Kind.Known() {
		return TargetScopeRule{}, fmt.Errorf("%w: 授权目标类型非法 %q", ErrInvalidInput, r.Kind)
	}
	switch r.Kind {
	case TargetSite:
		if r.PracticeWindow {
			return TargetScopeRule{}, fmt.Errorf("%w: practice_window 仅适用于窗口授权规则", ErrInvalidInput)
		}
		origin, err := validateAndNormalizeOrigin(r.SiteOrigin)
		if err != nil {
			return TargetScopeRule{}, fmt.Errorf("%w: 站点授权规则缺少合法 site_origin", err)
		}
		prefix := strings.TrimSpace(r.PathPrefix)
		if prefix != "" {
			if !strings.HasPrefix(prefix, "/") || strings.Contains(prefix, "..") {
				return TargetScopeRule{}, fmt.Errorf("%w: path_prefix 必须以 / 开头且不得含 ..", ErrInvalidInput)
			}
			prefix = path.Clean(prefix)
		}
		return TargetScopeRule{
			Kind:       TargetSite,
			SiteOrigin: origin,
			PathPrefix: prefix,
		}, nil
	case TargetWindow:
		appID := strings.TrimSpace(r.AppID)
		if appID == "" || appID == "*" {
			return TargetScopeRule{}, fmt.Errorf("%w: 窗口授权规则必须绑定明确的 app_id", ErrInvalidInput)
		}
		windowID := strings.TrimSpace(r.WindowID)
		if windowID == "*" {
			return TargetScopeRule{}, fmt.Errorf("%w: 禁止使用通配符 window_id", ErrInvalidInput)
		}
		if r.ProcessID < 0 {
			return TargetScopeRule{}, fmt.Errorf("%w: 授权规则 process_id 不能为负数", ErrInvalidInput)
		}
		return TargetScopeRule{
			Kind:              TargetWindow,
			AppID:             appID,
			ProcessID:         r.ProcessID,
			WindowID:          windowID,
			WindowTitlePrefix: SanitizeSummary(r.WindowTitlePrefix),
			PracticeWindow:    r.PracticeWindow,
		}, nil
	default:
		return TargetScopeRule{}, fmt.Errorf("%w: 不支持的授权目标类型", ErrInvalidInput)
	}
}

func pathMatchesPrefix(targetPath, prefix string) bool {
	if prefix == "" || prefix == "/" {
		return true
	}
	if targetPath == prefix {
		return true
	}
	return strings.HasPrefix(targetPath, prefix+"/")
}

func urlMatchesRule(rawURL string, rule TargetScopeRule) bool {
	origin, normURL, err := validateAndNormalizeURL(rawURL)
	if err != nil {
		return false
	}
	if origin != rule.SiteOrigin {
		return false
	}
	if rule.PathPrefix == "" || rule.PathPrefix == "/" {
		return true
	}
	u, err := url.Parse(normURL)
	if err != nil {
		return false
	}
	return pathMatchesPrefix(u.Path, rule.PathPrefix)
}

func targetMatchesRules(target TargetRef, action ActionKind, params ActionParams, rules []TargetScopeRule) bool {
	for _, rule := range rules {
		if targetMatchesRule(target, action, params, rule) {
			return true
		}
	}
	return false
}

func targetMatchesPracticeWindowRules(target TargetRef, action ActionKind, params ActionParams, rules []TargetScopeRule) bool {
	for _, rule := range rules {
		if rule.PracticeWindow && targetMatchesRule(target, action, params, rule) {
			return true
		}
	}
	return false
}

func targetMatchesRule(target TargetRef, action ActionKind, params ActionParams, rule TargetScopeRule) bool {
	if target.Kind != rule.Kind {
		return false
	}
	switch target.Kind {
	case TargetSite:
		if target.SiteOrigin != rule.SiteOrigin {
			return false
		}
		if target.URL != "" && !urlMatchesRule(target.URL, rule) {
			return false
		}
		if action == ActionNavigate {
			if params.URL == "" || !urlMatchesRule(params.URL, rule) {
				return false
			}
		}
		return true
	case TargetWindow:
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

func isSensitiveControl(c ControlRef) bool {
	if c.Sensitive {
		return true
	}
	role := strings.ToLower(strings.TrimSpace(c.Role))
	switch role {
	case "password", "secret", "passphrase", "credential", "otp", "pin":
		return true
	}
	label := strings.ToLower(strings.TrimSpace(c.Label))
	for _, kw := range []string{"password", "passwd", "密码", "口令", "私钥", "密钥"} {
		if strings.Contains(label, kw) {
			return true
		}
	}
	return false
}

func normalizeControlRef(c ControlRef) ControlRef {
	return ControlRef{
		ControlID: strings.TrimSpace(c.ControlID),
		Role:      strings.TrimSpace(c.Role),
		Locator:   SanitizeSummary(c.Locator),
		Label:     SanitizeSummary(c.Label),
		Sensitive: c.Sensitive,
	}
}

type normalizedActionBundle struct {
	PublicParams  ActionParams
	InputText     string
	ParamsDigest  string
	ParamsSummary string
	InputPreview  string
	ImpactPreview ImpactPreview
}

func normalizeAndValidateAction(
	action ActionKind,
	target TargetRef,
	control ControlRef,
	params ActionParams,
	expected ExpectedOutcome,
	maxTimeout time.Duration,
) (normalizedActionBundle, error) {
	if !action.Known() {
		return normalizedActionBundle{}, fmt.Errorf("%w: 不支持的动作类型 %q", ErrInvalidInput, action)
	}
	if params.FullScreen {
		return normalizedActionBundle{}, fmt.Errorf("%w: 禁止全屏截图或全屏读取", ErrSensitiveTargetRejected)
	}
	if params.Sensitive {
		return normalizedActionBundle{}, fmt.Errorf("%w: 禁止通过通用动作通道传递敏感明文", ErrSensitiveTargetRejected)
	}
	if isSensitiveControl(control) {
		return normalizedActionBundle{}, fmt.Errorf("%w: 禁止操作密码框或敏感控件", ErrSensitiveTargetRejected)
	}
	if params.Region != nil {
		if params.Region.X < 0 || params.Region.Y < 0 || params.Region.Width <= 0 || params.Region.Height <= 0 {
			return normalizedActionBundle{}, fmt.Errorf("%w: region 坐标或尺寸非法", ErrInvalidInput)
		}
	}
	if params.MaxBytes < 0 {
		return normalizedActionBundle{}, fmt.Errorf("%w: max_bytes 不能为负数", ErrInvalidInput)
	}
	if params.TimeoutMS < 0 {
		return normalizedActionBundle{}, fmt.Errorf("%w: timeout_ms 不能为负数", ErrInvalidInput)
	}
	if maxTimeout > 0 && time.Duration(params.TimeoutMS)*time.Millisecond > maxTimeout {
		return normalizedActionBundle{}, fmt.Errorf("%w: timeout_ms 超出上限 %s", ErrInvalidInput, maxTimeout)
	}

	pub := ActionParams{
		ClearFirst: params.ClearFirst,
		Attribute:  strings.TrimSpace(params.Attribute),
		MaxBytes:   params.MaxBytes,
		TimeoutMS:  params.TimeoutMS,
	}
	if params.Region != nil {
		cp := *params.Region
		pub.Region = &cp
	}

	var inputText string
	var paramsSummary string
	var inputPreview string

	switch action {
	case ActionInput:
		if control.ControlID == "" {
			return normalizedActionBundle{}, fmt.Errorf("%w: 输入动作必须绑定明确控件 control_id，禁止全局盲打", ErrInvalidInput)
		}
		if strings.TrimSpace(params.URL) != "" {
			return normalizedActionBundle{}, fmt.Errorf("%w: 输入动作不允许指定 url 参数", ErrInvalidInput)
		}
		if params.Text == "" {
			return normalizedActionBundle{}, fmt.Errorf("%w: 输入动作 text 不能为空", ErrInvalidInput)
		}
		if len(params.Text) > maxInputTextBytes {
			return normalizedActionBundle{}, fmt.Errorf("%w: 输入文本超出上限 %d 字节", ErrInvalidInput, maxInputTextBytes)
		}
		if containsCredential(params.Text) {
			return normalizedActionBundle{}, fmt.Errorf("%w: 输入文本疑似包含凭据或密钥，已拦截", ErrCredentialLeakBlocked)
		}
		inputText = params.Text
	case ActionClick:
		if control.ControlID == "" {
			return normalizedActionBundle{}, fmt.Errorf("%w: 点击动作必须绑定明确控件 control_id", ErrInvalidInput)
		}
		if params.Text != "" || strings.TrimSpace(params.URL) != "" {
			return normalizedActionBundle{}, fmt.Errorf("%w: 点击动作不允许携带 text 或 url 参数", ErrInvalidInput)
		}
		pub.ClearFirst = false
	case ActionNavigate:
		if target.Kind != TargetSite {
			return normalizedActionBundle{}, fmt.Errorf("%w: 导航动作仅适用于站点目标", ErrInvalidInput)
		}
		if params.Text != "" {
			return normalizedActionBundle{}, fmt.Errorf("%w: 导航动作不允许携带 text 参数", ErrInvalidInput)
		}
		_, normURL, err := validateAndNormalizeURL(params.URL)
		if err != nil {
			return normalizedActionBundle{}, err
		}
		pub.URL = normURL
		pub.ClearFirst = false
	case ActionScreenshot:
		if params.Text != "" || strings.TrimSpace(params.URL) != "" {
			return normalizedActionBundle{}, fmt.Errorf("%w: 截图动作不允许携带 text 或 url 参数", ErrInvalidInput)
		}
		pub.ClearFirst = false
	case ActionRead, ActionVerify:
		if params.Text != "" || strings.TrimSpace(params.URL) != "" {
			return normalizedActionBundle{}, fmt.Errorf("%w: 只读动作不允许携带 text 或 url 参数", ErrInvalidInput)
		}
		pub.ClearFirst = false
	}

	// 计算规范化参数摘要：对 ActionInput 包含真实输入文本哈希，确保改任意字符都会改变摘要。
	digestPayload := struct {
		Action     ActionKind `json:"action"`
		ControlID  string     `json:"control_id,omitempty"`
		TextHash   string     `json:"text_hash,omitempty"`
		TextLen    int        `json:"text_len,omitempty"`
		ClearFirst bool       `json:"clear_first,omitempty"`
		URL        string     `json:"url,omitempty"`
		Attribute  string     `json:"attribute,omitempty"`
		Region     *Region    `json:"region,omitempty"`
		MaxBytes   int        `json:"max_bytes,omitempty"`
		TimeoutMS  int        `json:"timeout_ms,omitempty"`
	}{
		Action:     action,
		ControlID:  control.ControlID,
		ClearFirst: pub.ClearFirst,
		URL:        pub.URL,
		Attribute:  pub.Attribute,
		Region:     pub.Region,
		MaxBytes:   pub.MaxBytes,
		TimeoutMS:  pub.TimeoutMS,
	}
	if inputText != "" {
		digestPayload.TextHash = sha256Hex([]byte(inputText))
		digestPayload.TextLen = len([]rune(inputText))
	}
	digestBytes, err := json.Marshal(digestPayload)
	if err != nil {
		return normalizedActionBundle{}, fmt.Errorf("规范化参数序列化失败: %w", err)
	}
	paramsDigest := sha256Hex(digestBytes)

	// 构造不含任何输入明文与凭据的脱敏摘要。
	switch action {
	case ActionInput:
		runeCount := len([]rune(inputText))
		paramsSummary = fmt.Sprintf("input(control=%s, chars=%d, clear=%t, digest=%s)", control.ControlID, runeCount, pub.ClearFirst, paramsDigest[:12])
		inputPreview = fmt.Sprintf("定向输入非敏感文本（%d 字符，摘要 %s）", runeCount, paramsDigest[:12])
	case ActionClick:
		paramsSummary = fmt.Sprintf("click(control=%s)", control.ControlID)
	case ActionNavigate:
		paramsSummary = fmt.Sprintf("navigate(url=%s)", SanitizeSummary(pub.URL))
	case ActionScreenshot:
		if pub.Region != nil {
			paramsSummary = fmt.Sprintf("screenshot(region=%d,%d,%dx%d)", pub.Region.X, pub.Region.Y, pub.Region.Width, pub.Region.Height)
		} else {
			paramsSummary = "screenshot(target_scope)"
		}
	case ActionRead:
		paramsSummary = fmt.Sprintf("read(control=%s, attr=%s)", control.ControlID, pub.Attribute)
	case ActionVerify:
		paramsSummary = fmt.Sprintf("verify(control=%s, assertions=%d)", control.ControlID, len(expected.Assertions))
	}

	targetLabel := formatTargetLabel(target)
	controlLabel := formatControlLabel(control)
	sideEffect := action.DefaultSideEffectLevel()
	irreversibleNote := "只读或截图操作不会改写目标状态；截图按目标私有保存且受独立权限控制。"
	if sideEffect == SideEffectStateChange {
		irreversibleNote = "外部交互动作一旦送达目标即可能产生外部副作用，引擎不承诺自动撤销已生效动作。"
	}

	preview := ImpactPreview{
		Title:            fmt.Sprintf("受控动作确认：%s", action),
		Summary:          SanitizeSummary(fmt.Sprintf("将在 %s 上执行 %s；预期：%s", targetLabel, paramsSummary, expected.Summary)),
		TargetLabel:      targetLabel,
		ControlLabel:     controlLabel,
		ActionSummary:    paramsSummary,
		InputPreview:     inputPreview,
		SideEffectLevel:  sideEffect,
		IrreversibleNote: irreversibleNote,
	}

	return normalizedActionBundle{
		PublicParams:  pub,
		InputText:     inputText,
		ParamsDigest:  paramsDigest,
		ParamsSummary: paramsSummary,
		InputPreview:  inputPreview,
		ImpactPreview: preview,
	}, nil
}

func formatTargetLabel(t TargetRef) string {
	switch t.Kind {
	case TargetSite:
		if t.URL != "" {
			return SanitizeSummary(t.URL)
		}
		return SanitizeSummary(t.SiteOrigin)
	case TargetWindow:
		if t.WindowTitle != "" {
			return SanitizeSummary(fmt.Sprintf("app=%s window=%s (%s)", t.AppID, t.WindowID, t.WindowTitle))
		}
		return SanitizeSummary(fmt.Sprintf("app=%s window=%s", t.AppID, t.WindowID))
	default:
		return "unknown"
	}
}

func formatControlLabel(c ControlRef) string {
	if c.ControlID == "" {
		return ""
	}
	if c.Label != "" {
		return SanitizeSummary(fmt.Sprintf("%s (%s/%s)", c.ControlID, c.Role, c.Label))
	}
	if c.Role != "" {
		return SanitizeSummary(fmt.Sprintf("%s (%s)", c.ControlID, c.Role))
	}
	return c.ControlID
}

func normalizeExpectedOutcome(e ExpectedOutcome) (ExpectedOutcome, error) {
	summary := SanitizeSummary(e.Summary)
	if summary == "" {
		return ExpectedOutcome{}, fmt.Errorf("%w: expected.summary 不能为空", ErrInvalidInput)
	}
	if containsCredential(e.Summary) {
		return ExpectedOutcome{}, fmt.Errorf("%w: expected.summary 疑似包含凭据", ErrCredentialLeakBlocked)
	}
	out := ExpectedOutcome{
		Summary: summary,
	}
	if len(e.Assertions) > 0 {
		out.Assertions = make([]OutcomeAssertion, 0, len(e.Assertions))
		for i, a := range e.Assertions {
			kind := strings.TrimSpace(a.Kind)
			if kind == "" {
				return ExpectedOutcome{}, fmt.Errorf("%w: expected.assertions[%d].kind 不能为空", ErrInvalidInput, i)
			}
			if containsCredential(a.ExpectedValue) {
				return ExpectedOutcome{}, fmt.Errorf("%w: expected.assertions[%d] 疑似包含凭据", ErrCredentialLeakBlocked, i)
			}
			out.Assertions = append(out.Assertions, OutcomeAssertion{
				ID:            strings.TrimSpace(a.ID),
				Kind:          kind,
				ControlID:     strings.TrimSpace(a.ControlID),
				ExpectedValue: SanitizeSummary(a.ExpectedValue),
			})
		}
	}
	return out, nil
}

func cloneDeliveryBinding(in *DeliveryBinding) *DeliveryBinding {
	if in == nil {
		return nil
	}
	cp := *in
	return &cp
}

func matchesDeliveryFilter(b *DeliveryBinding, deliveryID string, deliveryVersion int) bool {
	wantID := strings.TrimSpace(deliveryID)
	if wantID == "" && deliveryVersion <= 0 {
		return true
	}
	if b == nil {
		return false
	}
	if wantID != "" && b.DeliveryID != wantID {
		return false
	}
	if deliveryVersion > 0 && b.DeliveryVersion != deliveryVersion {
		return false
	}
	return true
}

func normalizeDeliveryBinding(in *DeliveryBinding, expectedGoalID, expectedProjectID string) (*DeliveryBinding, error) {
	if in == nil {
		return nil, nil
	}
	if !in.Mode.Known() {
		return nil, fmt.Errorf("%w: 不支持的交付核验模式 %q", ErrDeliveryInvalid, in.Mode)
	}
	if err := validateRequiredID(in.DeliveryID, "delivery.delivery_id"); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrDeliveryInvalid, err)
	}
	if in.DeliveryVersion <= 0 {
		return nil, fmt.Errorf("%w: delivery.delivery_version 必须大于 0", ErrDeliveryInvalid)
	}
	kind := strings.TrimSpace(in.DeliveryKind)
	if kind == "" {
		return nil, fmt.Errorf("%w: delivery.delivery_kind 不能为空", ErrDeliveryInvalid)
	}
	goalID := strings.TrimSpace(in.GoalID)
	if goalID == "" {
		goalID = expectedGoalID
	}
	if goalID != expectedGoalID {
		return nil, fmt.Errorf("%w: 交付绑定目标 %q 与提案目标 %q 不一致", ErrCrossGoal, goalID, expectedGoalID)
	}
	wsID := strings.TrimSpace(in.WorkspaceID)
	if wsID == "" {
		wsID = expectedProjectID
	}
	if wsID != expectedProjectID {
		return nil, fmt.Errorf("%w: 交付绑定工作区与提案工作区不一致", ErrDeliveryInvalid)
	}
	contentDigest := strings.TrimSpace(in.ContentDigest)
	if contentDigest == "" || len(contentDigest) > 128 || containsCredential(contentDigest) {
		return nil, fmt.Errorf("%w: delivery.content_digest 非法", ErrDeliveryInvalid)
	}

	out := &DeliveryBinding{
		Mode:            in.Mode,
		DeliveryID:      strings.TrimSpace(in.DeliveryID),
		DeliveryVersion: in.DeliveryVersion,
		DeliveryKind:    SanitizeSummary(kind),
		SuiteID:         SanitizeSummary(in.SuiteID),
		SuiteRevision:   SanitizeSummary(in.SuiteRevision),
		GoalID:          goalID,
		WorkspaceID:     wsID,
		TaskID:          strings.TrimSpace(in.TaskID),
		SourceRunID:     strings.TrimSpace(in.SourceRunID),
		CandidateID:     strings.TrimSpace(in.CandidateID),
		ApplyID:         strings.TrimSpace(in.ApplyID),
		ContentDigest:   contentDigest,
		PatchDigest:     strings.TrimSpace(in.PatchDigest),
		VerifierDigest:  strings.TrimSpace(in.VerifierDigest),
		PreviewDigest:   strings.TrimSpace(in.PreviewDigest),
		PreviewPath:     strings.TrimSpace(in.PreviewPath),
		SourceRevision:  strings.TrimSpace(in.SourceRevision),
		Store:           SanitizeSummary(in.Store),
		PracticeWindow:  in.PracticeWindow,
		Summary:         SanitizeSummary(in.Summary),
	}

	if strings.TrimSpace(in.PreviewURL) != "" {
		_, normURL, err := validateAndNormalizeURL(in.PreviewURL)
		if err != nil {
			return nil, fmt.Errorf("%w: delivery.preview_url 非法: %v", ErrDeliveryInvalid, err)
		}
		out.PreviewURL = normURL
	}
	if containsCredential(in.Summary) {
		return nil, fmt.Errorf("%w: delivery.summary 疑似包含凭据", ErrCredentialLeakBlocked)
	}

	switch out.Mode {
	case DeliveryModeCodingPreview:
		if out.PatchDigest == "" {
			return nil, fmt.Errorf("%w: coding_preview 必须绑定冻结补丁摘要 patch_digest", ErrDeliveryInvalid)
		}
		if out.PreviewDigest == "" {
			return nil, fmt.Errorf("%w: coding_preview 必须绑定独立副本预览摘要 preview_digest", ErrDeliveryInvalid)
		}
		if out.PreviewURL == "" {
			return nil, fmt.Errorf("%w: coding_preview 必须绑定受控预览地址 preview_url", ErrDeliveryInvalid)
		}
	case DeliveryModePresalesPractice:
		if out.Store == "" {
			return nil, fmt.Errorf("%w: presales_practice 必须绑定获准单店 store", ErrDeliveryInvalid)
		}
		out.PracticeWindow = true
	}
	return out, nil
}

func validateDeliveryActionConsistency(delivery *DeliveryBinding, action ActionKind, target TargetRef, control ControlRef, inputText string, expected ExpectedOutcome) error {
	if delivery == nil {
		return nil
	}
	switch delivery.Mode {
	case DeliveryModeCodingPreview:
		if target.Kind != TargetSite {
			return fmt.Errorf("%w: coding_preview 仅允许站点目标", ErrDeliveryInvalid)
		}
		switch action {
		case ActionRead, ActionVerify, ActionScreenshot:
		case ActionInput, ActionClick:
			if control.Sensitive {
				return fmt.Errorf("%w: 禁止操作敏感控件", ErrSensitiveTargetRejected)
			}
			if strings.TrimSpace(control.ControlID) == "" && strings.TrimSpace(control.Locator) == "" {
				return fmt.Errorf("%w: coding_preview 交互动作必须绑定明确控件", ErrInvalidInput)
			}
			if isDisallowedCodingPreviewControl(control) {
				return fmt.Errorf("%w: coding_preview 禁止点击外链或触发提交/发消息控件", ErrForbidden)
			}
		default:
			return fmt.Errorf("%w: coding_preview 仅允许只读、截图、定向输入或点击核验动作", ErrForbidden)
		}
		if delivery.PreviewURL != "" && target.URL != delivery.PreviewURL {
			return fmt.Errorf("%w: 预览目标地址必须与交付绑定的独立副本预览地址一致，禁止任意 URL 冒充", ErrTargetOutOfScope)
		}
	case DeliveryModePresalesPractice:
		if target.Kind != TargetWindow {
			return fmt.Errorf("%w: presales_practice 仅允许已绑定的练习窗口目标", ErrPracticeWindowRequired)
		}
		if action != ActionInput {
			return fmt.Errorf("%w: 客服草稿填入练习窗口仅允许定向输入动作，禁止点击发送或导航", ErrForbidden)
		}
		if isSendLikeControl(control) {
			return fmt.Errorf("%w: 拒绝将客服草稿动作绑定到发送或提交控件", ErrForbidden)
		}
		if strings.TrimSpace(inputText) == "" {
			return fmt.Errorf("%w: 缺少有效对客草稿正文", ErrDeliveryInvalid)
		}
		if sha256Hex([]byte(inputText)) != delivery.ContentDigest {
			return fmt.Errorf("%w: 输入正文摘要与绑定的客服草稿摘要不一致", ErrDeliveryTampered)
		}
		if textContainsSensitiveDraftLeak(expected.Summary, inputText) {
			return fmt.Errorf("%w: 预期结果摘要禁止携带草稿正文", ErrForbidden)
		}
		for _, a := range expected.Assertions {
			if textContainsSensitiveDraftLeak(a.ExpectedValue, inputText) {
				return fmt.Errorf("%w: 预期断言禁止携带草稿正文", ErrForbidden)
			}
		}
	}
	return nil
}

func isDisallowedCodingPreviewControl(c ControlRef) bool {
	role := strings.ToLower(strings.TrimSpace(c.Role))
	if role == "link" || role == "submit" || role == "menuitem" {
		return true
	}
	loc := strings.ToLower(strings.TrimSpace(c.Locator))
	if strings.Contains(loc, "href") || strings.HasPrefix(loc, "a[") || loc == "a" || strings.Contains(loc, " a ") || strings.Contains(loc, ">a") || strings.Contains(loc, "type=\"submit\"") || strings.Contains(loc, "type='submit'") || strings.Contains(loc, "type=submit") {
		return true
	}
	combined := strings.ToLower(strings.TrimSpace(c.ControlID + " " + c.Label + " " + c.Locator))
	for _, kw := range []string{"send", "submit", "发送", "发出", "提交", "群发", "外链", "http://", "https://"} {
		if strings.Contains(combined, kw) {
			return true
		}
	}
	return false
}

func isSendLikeControl(c ControlRef) bool {
	role := strings.ToLower(strings.TrimSpace(c.Role))
	if role == "button" || role == "push button" || role == "pushbutton" || role == "submit" || role == "menuitem" {
		return true
	}
	combined := strings.ToLower(strings.TrimSpace(c.ControlID + " " + c.Label + " " + c.Locator))
	for _, kw := range []string{"send", "submit", "发送", "发出", "提交", "群发"} {
		if strings.Contains(combined, kw) {
			return true
		}
	}
	return false
}

func textContainsSensitiveDraftLeak(haystack, secret string) bool {
	h := strings.TrimSpace(haystack)
	s := strings.TrimSpace(secret)
	if h == "" || s == "" {
		return false
	}
	if strings.Contains(h, s) {
		return true
	}
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if len([]rune(line)) >= 6 && strings.Contains(h, line) {
			return true
		}
	}
	return false
}

func redactProtectedDraftString(raw, secret string) string {
	s := strings.TrimSpace(secret)
	if raw == "" || s == "" {
		return raw
	}
	out := strings.ReplaceAll(raw, s, "[REDACTED_DRAFT]")
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if len([]rune(line)) >= 4 {
			out = strings.ReplaceAll(out, line, "[REDACTED_DRAFT]")
		}
	}
	return out
}

func redactProtectedDraftEvidence(p EvidencePayload, secret string) EvidencePayload {
	if strings.TrimSpace(secret) == "" {
		return p
	}
	cp := p
	cp.Summary = SanitizeSummary(redactProtectedDraftString(p.Summary, secret))
	if p.Kind == EvidenceObservation && len(p.Data) > 0 {
		redacted := redactProtectedDraftString(string(p.Data), secret)
		if redacted != string(p.Data) {
			cp.Data = []byte(redacted)
		}
	}
	return cp
}

func applyDeliveryImpactPreview(preview ImpactPreview, delivery *DeliveryBinding) ImpactPreview {
	if delivery == nil {
		return preview
	}
	digestShort := delivery.ContentDigest
	if len(digestShort) > 12 {
		digestShort = digestShort[:12]
	}
	switch delivery.Mode {
	case DeliveryModeCodingPreview:
		patchShort := delivery.PatchDigest
		if len(patchShort) > 12 {
			patchShort = patchShort[:12]
		}
		preview.Title = fmt.Sprintf("编程交付预览核验：%s v%d", delivery.DeliveryID, delivery.DeliveryVersion)
		preview.Summary = SanitizeSummary(fmt.Sprintf("只读核验交付 %s v%d（补丁 %s，预览 %s）于 %s；%s",
			delivery.DeliveryID, delivery.DeliveryVersion, patchShort, digestShort, preview.TargetLabel, preview.ActionSummary))
		preview.IrreversibleNote = "仅只读核验独立副本中的交付预览，不修改原工程、不覆盖套件验收历史、不增加套件调用次数。"
	case DeliveryModePresalesPractice:
		preview.Title = fmt.Sprintf("客服草稿填入练习窗口：%s v%d", delivery.DeliveryID, delivery.DeliveryVersion)
		preview.Summary = SanitizeSummary(fmt.Sprintf("仅将获准单店 %s 的草稿 %s v%d 对客正文（摘要 %s）填入已绑定练习窗口 %s，绝不发送",
			delivery.Store, delivery.DeliveryID, delivery.DeliveryVersion, digestShort, preview.TargetLabel))
		preview.InputPreview = fmt.Sprintf("服务端受控提取对客草稿正文（摘要 %s，仅填充不发送，证据不记录正文）", digestShort)
		preview.IrreversibleNote = "仅将确认后的对客草稿正文填入指定已绑定练习窗口，不携带内部依据、不触发发送、证据不保存正文；外部输入仍不可自动撤销。"
	}
	return preview
}

// computePresentationDigest 对提案的全部冻结绑定字段与展示预览生成确定性 SHA-256 摘要，
// 用户批准必须绑定该摘要，任何参数、目标、修订、驱动版本、交付绑定或预览变更都将使摘要失配。
func computePresentationDigest(p Proposal) (string, error) {
	if p.Delivery == nil {
		canonical := struct {
			GoalID           string          `json:"goal_id"`
			GoalRevision     string          `json:"goal_revision"`
			Subject          string          `json:"subject"`
			ProjectID        string          `json:"project_id"`
			RunID            string          `json:"run_id"`
			StepID           string          `json:"step_id"`
			DriverID         string          `json:"driver_id"`
			DriverVersion    string          `json:"driver_version"`
			DriverInstanceID string          `json:"driver_instance_id"`
			Target           TargetRef       `json:"target"`
			Control          ControlRef      `json:"control"`
			Action           ActionKind      `json:"action"`
			RequiredScope    Scope           `json:"required_scope"`
			ParamsDigest     string          `json:"params_digest"`
			ParamsSummary    string          `json:"params_summary"`
			ImpactPreview    ImpactPreview   `json:"impact_preview"`
			Expected         ExpectedOutcome `json:"expected"`
			ExpiresAt        string          `json:"expires_at"`
		}{
			GoalID:           p.GoalID,
			GoalRevision:     p.GoalRevision,
			Subject:          p.Subject,
			ProjectID:        p.ProjectID,
			RunID:            p.RunID,
			StepID:           p.StepID,
			DriverID:         p.DriverID,
			DriverVersion:    p.DriverVersion,
			DriverInstanceID: p.DriverInstanceID,
			Target:           p.Target,
			Control:          p.Control,
			Action:           p.Action,
			RequiredScope:    p.RequiredScope,
			ParamsDigest:     p.ParamsDigest,
			ParamsSummary:    p.ParamsSummary,
			ImpactPreview:    p.ImpactPreview,
			Expected:         p.Expected,
			ExpiresAt:        p.ExpiresAt.UTC().Format(time.RFC3339Nano),
		}
		b, err := json.Marshal(canonical)
		if err != nil {
			return "", fmt.Errorf("计算展示摘要失败: %w", err)
		}
		return sha256Hex(b), nil
	}

	canonical := struct {
		GoalID           string           `json:"goal_id"`
		GoalRevision     string           `json:"goal_revision"`
		Subject          string           `json:"subject"`
		ProjectID        string           `json:"project_id"`
		RunID            string           `json:"run_id"`
		StepID           string           `json:"step_id"`
		DriverID         string           `json:"driver_id"`
		DriverVersion    string           `json:"driver_version"`
		DriverInstanceID string           `json:"driver_instance_id"`
		Target           TargetRef        `json:"target"`
		Control          ControlRef       `json:"control"`
		Action           ActionKind       `json:"action"`
		RequiredScope    Scope            `json:"required_scope"`
		ParamsDigest     string           `json:"params_digest"`
		ParamsSummary    string           `json:"params_summary"`
		ImpactPreview    ImpactPreview    `json:"impact_preview"`
		Expected         ExpectedOutcome  `json:"expected"`
		Delivery         *DeliveryBinding `json:"delivery"`
		ExpiresAt        string           `json:"expires_at"`
	}{
		GoalID:           p.GoalID,
		GoalRevision:     p.GoalRevision,
		Subject:          p.Subject,
		ProjectID:        p.ProjectID,
		RunID:            p.RunID,
		StepID:           p.StepID,
		DriverID:         p.DriverID,
		DriverVersion:    p.DriverVersion,
		DriverInstanceID: p.DriverInstanceID,
		Target:           p.Target,
		Control:          p.Control,
		Action:           p.Action,
		RequiredScope:    p.RequiredScope,
		ParamsDigest:     p.ParamsDigest,
		ParamsSummary:    p.ParamsSummary,
		ImpactPreview:    p.ImpactPreview,
		Expected:         p.Expected,
		Delivery:         p.Delivery,
		ExpiresAt:        p.ExpiresAt.UTC().Format(time.RFC3339Nano),
	}
	b, err := json.Marshal(canonical)
	if err != nil {
		return "", fmt.Errorf("计算展示摘要失败: %w", err)
	}
	return sha256Hex(b), nil
}

func normalizeScopes(scopes []Scope) ([]Scope, error) {
	if len(scopes) == 0 {
		return nil, fmt.Errorf("%w: scopes 不能为空", ErrInvalidInput)
	}
	seen := make(map[Scope]struct{}, len(scopes))
	out := make([]Scope, 0, len(scopes))
	for _, s := range scopes {
		if !s.Known() {
			return nil, fmt.Errorf("%w: 未知权限作用域 %q", ErrInvalidInput, s)
		}
		if _, dup := seen[s]; dup {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	slices.Sort(out)
	return out, nil
}
