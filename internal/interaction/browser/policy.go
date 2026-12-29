package browser

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"strings"

	"teda/internal/interaction"
)

var (
	blockedMetadataHosts = map[string]struct{}{
		"169.254.169.254":          {},
		"metadata.google.internal": {},
		"100.100.100.200":          {},
		"metadata":                 {},
	}

	credentialQueryKeys = []string{
		"password", "passwd", "pwd", "secret", "token",
		"access_token", "refresh_token", "api_key", "apikey",
		"private_key", "client_secret", "auth_token", "session_token",
	}

	credentialPatterns = []*regexp.Regexp{
		regexp.MustCompile(`(?i)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----`),
		regexp.MustCompile(`(?i)\bBearer\s+[A-Za-z0-9._\-]{12,}`),
		regexp.MustCompile(`\bsk-[A-Za-z0-9_\-]{16,}\b`),
		regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{16,}\b`),
		regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{20,}\b`),
		regexp.MustCompile(`\bAKIA[0-9A-Z]{16}\b`),
		regexp.MustCompile(`\bxox[baprs]-[A-Za-z0-9\-]{12,}\b`),
	}

	allowedReadAttributes = map[string]struct{}{
		"text":        {},
		"textcontent": {},
		"innertext":   {},
		"value":       {},
		"aria-label":  {},
		"title":       {},
		"role":        {},
		"href":        {},
		"disabled":    {},
		"checked":     {},
		"placeholder": {},
		"class":       {},
		"id":          {},
		"name":        {},
		"type":        {},
	}

	unsafeLocatorTokens = []string{
		"\x00", "\n", "\r",
		"javascript:", "vbscript:", "data:", "internal:",
		"=>", "function(", "eval(", "document.", "window.", "constructor",
	}
)

// NormalizeOrigin 校验并规范化 http/https 来源（scheme://host[:port]）。
// 拒绝非 http/https、携带 userinfo 或疑似凭据查询参数的 URL，以及云元数据地址。
func NormalizeOrigin(raw string) (string, *url.URL, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil, fmt.Errorf("%w: URL 或站点来源不能为空", interaction.ErrInvalidInput)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", nil, fmt.Errorf("%w: 非法 URL 格式: %v", interaction.ErrInvalidInput, err)
	}
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	if scheme != "http" && scheme != "https" {
		return "", nil, fmt.Errorf("%w: 仅允许 http/https 协议，拒绝 %q", interaction.ErrTargetOutOfScope, scheme)
	}
	if u.User != nil {
		return "", nil, fmt.Errorf("%w: 拒绝在 URL 中携带认证凭据", interaction.ErrCredentialLeakBlocked)
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "" {
		return "", nil, fmt.Errorf("%w: URL 缺少主机名", interaction.ErrInvalidInput)
	}
	if _, blocked := blockedMetadataHosts[host]; blocked {
		return "", nil, fmt.Errorf("%w: 拒绝访问云元数据或敏感保留地址 %q", interaction.ErrTargetOutOfScope, host)
	}
	if err := checkURLCredentials(u); err != nil {
		return "", nil, err
	}

	port := u.Port()
	if (scheme == "http" && port == "80") || (scheme == "https" && port == "443") {
		port = ""
	}
	formattedHost := host
	if strings.Contains(host, ":") && !strings.HasPrefix(host, "[") {
		formattedHost = "[" + host + "]"
	}
	origin := scheme + "://" + formattedHost
	if port != "" {
		origin += ":" + port
	}
	return origin, u, nil
}

func checkURLCredentials(u *url.URL) error {
	if u == nil {
		return nil
	}
	for k, vals := range u.Query() {
		lk := strings.ToLower(strings.TrimSpace(k))
		for _, ck := range credentialQueryKeys {
			if lk == ck {
				return fmt.Errorf("%w: URL 查询参数包含敏感凭据键 %q", interaction.ErrCredentialLeakBlocked, k)
			}
		}
		for _, v := range vals {
			if err := CheckCredentialText(v); err != nil {
				return err
			}
		}
	}
	if u.Fragment != "" {
		if err := CheckCredentialText(u.Fragment); err != nil {
			return err
		}
	}
	return nil
}

// CheckCredentialText 检查文本是否命中高置信凭据/密钥特征。
func CheckCredentialText(text string) error {
	if text == "" {
		return nil
	}
	for _, pat := range credentialPatterns {
		if pat.MatchString(text) {
			return fmt.Errorf("%w: 文本命中凭据或密钥特征，已拒绝", interaction.ErrCredentialLeakBlocked)
		}
	}
	return nil
}

func isLoopbackHost(host string) bool {
	h := strings.ToLower(strings.Trim(host, "[]"))
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// ValidateTarget 校验目标站点身份、同源一致性及配置范围。
func ValidateTarget(target interaction.TargetRef, cfg Config) (origin string, normalizedURL string, err error) {
	if target.Kind != interaction.TargetSite {
		return "", "", fmt.Errorf("%w: 浏览器驱动仅支持 site 目标，收到 %q", interaction.ErrInvalidInput, target.Kind)
	}
	var originFromSite, originFromURL string
	var parsedURL *url.URL

	if strings.TrimSpace(target.SiteOrigin) != "" {
		o, _, err := NormalizeOrigin(target.SiteOrigin)
		if err != nil {
			return "", "", err
		}
		originFromSite = o
	}
	if strings.TrimSpace(target.URL) != "" {
		o, u, err := NormalizeOrigin(target.URL)
		if err != nil {
			return "", "", err
		}
		originFromURL = o
		parsedURL = u
	}

	switch {
	case originFromSite == "" && originFromURL == "":
		return "", "", fmt.Errorf("%w: 目标必须指定 site_origin 或 url", interaction.ErrInvalidInput)
	case originFromSite != "" && originFromURL != "" && originFromSite != originFromURL:
		return "", "", fmt.Errorf("%w: 目标 URL 来源 %s 与授权站点来源 %s 不一致", interaction.ErrTargetOutOfScope, originFromURL, originFromSite)
	case originFromSite != "":
		origin = originFromSite
	default:
		origin = originFromURL
	}

	if parsedURL != nil {
		normalizedURL = parsedURL.String()
	}

	if cfg.LoopbackOnly {
		_, u, err := NormalizeOrigin(origin)
		if err != nil || !isLoopbackHost(u.Hostname()) {
			return "", "", fmt.Errorf("%w: 当前配置仅允许访问本地回环测试页，拒绝 %s", interaction.ErrTargetOutOfScope, origin)
		}
	}

	if len(cfg.AllowedOrigins) > 0 {
		matched := cfg.AllowOriginFn != nil && cfg.AllowOriginFn(origin)
		for !matched && len(cfg.AllowedOrigins) > 0 {
			for _, allowed := range cfg.AllowedOrigins {
				ao, _, err := NormalizeOrigin(allowed)
				if err == nil && ao == origin {
					matched = true
					break
				}
			}
			break
		}
		if !matched {
			return "", "", fmt.Errorf("%w: 目标站点 %s 不在允许列表中", interaction.ErrTargetOutOfScope, origin)
		}
	}

	return origin, normalizedURL, nil
}

// ValidateControl 校验控件定位引用，拒绝敏感标记和疑似脚本注入定位器。
func ValidateControl(ctrl interaction.ControlRef, required bool) error {
	if ctrl.Sensitive {
		return fmt.Errorf("%w: 目标控件已标记为敏感控件，禁止操作", interaction.ErrSensitiveTargetRejected)
	}
	hasID := strings.TrimSpace(ctrl.ControlID) != ""
	hasLoc := strings.TrimSpace(ctrl.Locator) != ""
	if required && !hasID && !hasLoc {
		return fmt.Errorf("%w: 该操作必须绑定指定控件的 control_id 或 locator", interaction.ErrInvalidInput)
	}
	if len(ctrl.ControlID) > 128 {
		return fmt.Errorf("%w: control_id 过长", interaction.ErrInvalidInput)
	}
	if strings.ContainsAny(ctrl.ControlID, "\x00\r\n\"'\\") {
		return fmt.Errorf("%w: control_id 包含非法字符", interaction.ErrInvalidInput)
	}
	if hasLoc {
		if len(ctrl.Locator) > 256 {
			return fmt.Errorf("%w: locator 过长", interaction.ErrInvalidInput)
		}
		lower := strings.ToLower(ctrl.Locator)
		for _, tok := range unsafeLocatorTokens {
			if strings.Contains(lower, tok) {
				return fmt.Errorf("%w: locator 包含受禁脚本或表达式特征", interaction.ErrForbidden)
			}
		}
	}
	return nil
}

// ValidateActionParams 按动作类型校验封闭参数集合。
func ValidateActionParams(action interaction.ActionKind, params interaction.ActionParams, targetOrigin string, cfg Config) error {
	if params.Sensitive {
		return fmt.Errorf("%w: 拒绝通过通用浏览器通道传递敏感明文参数", interaction.ErrSensitiveTargetRejected)
	}
	if params.FullScreen {
		return fmt.Errorf("%w: 禁止全屏截图，仅支持受控局部截图", interaction.ErrSensitiveTargetRejected)
	}
	if err := CheckCredentialText(params.Text); err != nil {
		return err
	}

	switch action {
	case interaction.ActionInput:
		if len(params.Text) > maxAllowedInputLen {
			return fmt.Errorf("%w: 输入文本超出长度上限(%d)", interaction.ErrInvalidInput, maxAllowedInputLen)
		}
	case interaction.ActionNavigate:
		if strings.TrimSpace(params.URL) == "" {
			return fmt.Errorf("%w: navigate 动作必须提供目标 url", interaction.ErrInvalidInput)
		}
		navOrigin, _, err := NormalizeOrigin(params.URL)
		if err != nil {
			return err
		}
		if navOrigin != targetOrigin {
			return fmt.Errorf("%w: 拒绝跨来源导航（目标 %s，允许 %s）", interaction.ErrTargetOutOfScope, navOrigin, targetOrigin)
		}
	case interaction.ActionScreenshot:
		if params.Region != nil {
			r := params.Region
			if r.X < 0 || r.Y < 0 || r.Width <= 0 || r.Height <= 0 {
				return fmt.Errorf("%w: 局部截图区域坐标或尺寸非法", interaction.ErrInvalidInput)
			}
			if r.Width > cfg.ViewportWidth || r.Height > cfg.ViewportHeight ||
				r.X+r.Width > cfg.ViewportWidth || r.Y+r.Height > cfg.ViewportHeight {
				return fmt.Errorf("%w: 局部截图区域(%d,%d,%dx%d)超出受控视口(%dx%d)",
					interaction.ErrInvalidInput, r.X, r.Y, r.Width, r.Height, cfg.ViewportWidth, cfg.ViewportHeight)
			}
		}
	case interaction.ActionRead:
		if attr := strings.TrimSpace(params.Attribute); attr != "" {
			lower := strings.ToLower(attr)
			if !strings.HasPrefix(lower, "data-") {
				if _, ok := allowedReadAttributes[lower]; !ok {
					return fmt.Errorf("%w: 不允许读取受限属性 %q", interaction.ErrForbidden, attr)
				}
			}
		}
	case interaction.ActionClick, interaction.ActionVerify:
		// 无需额外字段
	default:
		return fmt.Errorf("%w: 浏览器驱动不支持动作 %q", interaction.ErrCapabilityUnsupported, action)
	}
	return nil
}

func effectiveMaxBytes(requested int) int {
	if requested <= 0 {
		return defaultMaxReadBytes
	}
	if requested > maxAllowedReadBytes {
		return maxAllowedReadBytes
	}
	return requested
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func truncateText(s string, maxLen int) string {
	s = strings.TrimSpace(s)
	if maxLen <= 0 || len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "..."
}
