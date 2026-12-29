package desktop

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"teda/internal/interaction"
)

// NormalizeWindowID 将原生 X11 窗口 ID 规范化为小写十六进制字符串（如 "0x400003"）。
// 拒绝空值、0 或非数字注入内容。
func NormalizeWindowID(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", fmt.Errorf("%w: 缺少原生窗口标识 WindowID", interaction.ErrInvalidInput)
	}
	var id uint64
	var err error
	if strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X") {
		id, err = strconv.ParseUint(s[2:], 16, 64)
	} else {
		id, err = strconv.ParseUint(s, 10, 64)
	}
	if err != nil || id == 0 {
		return "", fmt.Errorf("%w: 非法原生窗口标识 %q", interaction.ErrInvalidInput, raw)
	}
	return fmt.Sprintf("0x%x", id), nil
}

// NormalizeRole 将 AT-SPI 控件角色名归一化为小写连字符形式。
func NormalizeRole(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = strings.ReplaceAll(s, "_", "-")
	s = strings.ReplaceAll(s, " ", "-")
	for strings.Contains(s, "--") {
		s = strings.ReplaceAll(s, "--", "-")
	}
	return s
}

var (
	forbiddenRoles = map[string]string{
		"":                 "控件角色不明",
		"unknown":          "未知控件角色",
		"invalid":          "无效控件角色",
		"redundant-object": "不可识别控件角色",
		"password-text":    "密码输入框",
		"terminal":         "终端控件",
	}

	safeInputRoles = map[string]bool{
		"text":          true,
		"entry":         true,
		"document-text": true,
		"paragraph":     true,
	}

	safeClickRoles = map[string]bool{
		"push-button":   true,
		"toggle-button": true,
		"check-box":     true,
		"radio-button":  true,
		"menu-item":     true,
		"page-tab":      true,
		"link":          true,
		"text":          true,
		"entry":         true,
	}

	safeReadRoles = map[string]bool{
		"text":          true,
		"entry":         true,
		"document-text": true,
		"paragraph":     true,
		"label":         true,
		"static":        true,
		"heading":       true,
		"push-button":   true,
		"toggle-button": true,
		"check-box":     true,
		"radio-button":  true,
		"status-bar":    true,
		"menu-item":     true,
		"page-tab":      true,
		"link":          true,
		"spin-button":   true,
		"combo-box":     true,
		"list-item":     true,
		"table-cell":    true,
		"frame":         true,
		"dialog":        true,
		"window":        true,
	}

	deniedAppExactTokens = map[string]string{
		"gnome-terminal":        "终端应用",
		"gnome-terminal-server": "终端应用",
		"xterm":                 "终端应用",
		"uxterm":                "终端应用",
		"rxvt":                  "终端应用",
		"urxvt":                 "终端应用",
		"kitty":                 "终端应用",
		"alacritty":             "终端应用",
		"konsole":               "终端应用",
		"xfce4-terminal":        "终端应用",
		"tilix":                 "终端应用",
		"terminator":            "终端应用",
		"wezterm":               "终端应用",
		"wezterm-gui":           "终端应用",
		"foot":                  "终端应用",
		"lxterminal":            "终端应用",
		"mate-terminal":         "终端应用",
		"qterminal":             "终端应用",
		"guake":                 "终端应用",
		"yakuake":               "终端应用",
		"st":                    "终端应用",
		"tmux":                  "终端会话",
		"screen":                "终端会话",
		"bash":                  "Shell 进程",
		"zsh":                   "Shell 进程",
		"fish":                  "Shell 进程",
		"sh":                    "Shell 进程",
		"dash":                  "Shell 进程",
		"login":                 "系统登录程序",
		"sshd":                  "SSH 服务",
		"ssh":                   "SSH 客户端",
		"sudo":                  "提权程序",
		"pkexec":                "提权程序",
		"polkit":                "系统认证弹窗",
		"polkit-gnome":          "系统认证弹窗",
		"gcr-prompter":          "密钥认证弹窗",
		"ssh-askpass":           "SSH 密钥弹窗",
		"pinentry":              "密钥认证弹窗",
		"pinentry-gtk-2":        "密钥认证弹窗",
		"pinentry-gnome3":       "密钥认证弹窗",
		"pinentry-qt":           "密钥认证弹窗",
		"keepass":               "密码管理器",
		"keepassxc":             "密码管理器",
		"bitwarden":             "密码管理器",
		"1password":             "密码管理器",
		"seahorse":              "密钥管理器",
		"gnome-keyring":         "密钥管理器",
		"kwallet":               "密钥管理器",
	}

	sensitiveControlKeywords = []string{
		"password", "passwd", "passphrase", "secret", "apikey", "api_key", "api-key",
		"access_token", "access-token", "auth_token", "auth-token", "private_key", "private-key",
		"credential", "pincode", "pin_code", "pin-code", "totp", "otp", "cvv",
		"密码", "口令", "密钥", "私钥", "凭据", "令牌", "动态码", "验证码",
	}

	sensitiveTitleKeywords = []string{
		"authenticate", "authentication required", "unlock keyring", "enter password",
		"ssh-askpass", "pinentry", "keepass", "1password", "bitwarden",
		"身份验证", "解锁密钥环", "输入密码",
	}

	credentialPrefixes = []string{
		"-----begin ",
		"sk-",
		"ghp_",
		"gho_",
		"ghu_",
		"github_pat_",
		"akia",
		"xoxb-",
		"xoxp-",
		"aiza",
		"bearer ",
	}

	credentialAssignments = []string{
		"password=", "password:", "passwd=", "passwd:", "passphrase=",
		"secret=", "secret:", "api_key=", "api-key=", "apikey=",
		"access_token=", "private_key=", "authorization:",
		"密码=", "密码:", "口令=", "密钥=",
	}

	clipboardKeywords = []string{
		"clipboard", "primary", "selection", "cut_buffer", "cut-buffer", "xclip", "xsel",
	}
)

// CheckDeniedApp 拒绝终端、Shell、密码管理器及系统登录/认证窗口。
func CheckDeniedApp(appID, wmClass, procComm, windowTitle string) (bool, string) {
	for _, candidate := range []string{appID, wmClass, procComm} {
		if reason, denied := matchDeniedAppTokens(candidate); denied {
			return true, reason
		}
	}
	lowerTitle := strings.ToLower(strings.TrimSpace(windowTitle))
	for _, kw := range sensitiveTitleKeywords {
		if strings.Contains(lowerTitle, kw) {
			return true, fmt.Sprintf("敏感认证或凭据窗口（标题命中 %q）", kw)
		}
	}
	return false, ""
}

func matchDeniedAppTokens(raw string) (string, bool) {
	if strings.TrimSpace(raw) == "" {
		return "", false
	}
	lower := strings.ToLower(strings.TrimSpace(raw))
	if reason, ok := deniedAppExactTokens[lower]; ok {
		return fmt.Sprintf("禁止操作%s (%s)", reason, raw), true
	}
	tokens := strings.FieldsFunc(lower, func(r rune) bool {
		return r == '/' || r == ':' || r == ' ' || r == '\t' || r == ',' || r == ';' || r == '(' || r == ')'
	})
	for _, tok := range tokens {
		tok = strings.TrimSpace(tok)
		if tok == "" {
			continue
		}
		if reason, ok := deniedAppExactTokens[tok]; ok {
			return fmt.Sprintf("禁止操作%s (%s)", reason, tok), true
		}
		// 也拦截类似 org.gnome.Terminal / com.1password.1Password 的反转域名片段
		if strings.Contains(tok, ".") {
			parts := strings.Split(tok, ".")
			for _, p := range parts {
				if p == "terminal" || p == "keepass" || p == "keepassxc" || p == "1password" || p == "bitwarden" || p == "seahorse" {
					return fmt.Sprintf("禁止操作敏感/终端应用 (%s)", tok), true
				}
			}
		}
	}
	return "", false
}

// ClassifyControlSensitivity 检查控件角色、状态与标识是否属于敏感/密码/终端/不可识别控件。
func ClassifyControlSensitivity(ref interaction.ControlRef, ctrl ControlSnapshot) (sensitive bool, unknown bool, reason string) {
	role := NormalizeRole(ctrl.Role)
	if role == "" {
		role = NormalizeRole(ctrl.RawRole)
	}
	if role == "password-text" {
		return true, false, "目标控件为密码输入框（password-text）"
	}
	if role == "terminal" {
		return true, false, "目标控件为终端控件（terminal）"
	}
	if ref.Sensitive || ctrl.Sensitive {
		if ctrl.SensitiveReason != "" {
			return true, false, ctrl.SensitiveReason
		}
		return true, false, "目标控件被标记为敏感控件"
	}
	if msg, bad := forbiddenRoles[role]; bad {
		return false, true, fmt.Sprintf("目标控件角色不受支持或不明（%s: %q）", msg, ctrl.Role)
	}
	for _, field := range []string{ref.Label, ref.ControlID, ref.Locator, ctrl.Label, ctrl.Description, ctrl.ControlID, ctrl.Locator} {
		lower := strings.ToLower(strings.TrimSpace(field))
		if lower == "" {
			continue
		}
		for _, kw := range sensitiveControlKeywords {
			if strings.Contains(lower, kw) {
				return true, false, fmt.Sprintf("目标控件标识疑似敏感输入框（命中 %q）", kw)
			}
		}
	}
	return false, false, ""
}

// ValidateControlForAction 依据动作类型严格检查控件角色、可见性与能力。
func ValidateControlForAction(action interaction.ActionKind, ref interaction.ControlRef, ctrl ControlSnapshot) error {
	sensitive, unknown, reason := ClassifyControlSensitivity(ref, ctrl)
	if sensitive {
		return fmt.Errorf("%w: %s", interaction.ErrSensitiveTargetRejected, reason)
	}
	if unknown {
		return fmt.Errorf("%w: %s", interaction.ErrContextDrifted, reason)
	}

	role := NormalizeRole(ctrl.Role)
	switch action {
	case interaction.ActionInput:
		if !safeInputRoles[role] {
			return fmt.Errorf("%w: 控件角色 %q 不允许文本输入", interaction.ErrContextDrifted, role)
		}
		if !ctrl.Editable || !ctrl.SupportsEdit {
			return fmt.Errorf("%w: 目标控件不可编辑或不支持 AT-SPI EditableText", interaction.ErrContextDrifted)
		}
		if ctrl.ReadOnly {
			return fmt.Errorf("%w: 目标控件处于只读状态", interaction.ErrContextDrifted)
		}
		if !ctrl.Enabled {
			return fmt.Errorf("%w: 目标控件当前已禁用", interaction.ErrContextDrifted)
		}
		return nil

	case interaction.ActionClick:
		if !safeClickRoles[role] {
			return fmt.Errorf("%w: 控件角色 %q 不在安全点击白名单内", interaction.ErrContextDrifted, role)
		}
		if !ctrl.Enabled {
			return fmt.Errorf("%w: 目标控件当前已禁用", interaction.ErrContextDrifted)
		}
		if !ctrl.SupportsAction && role != "text" && role != "entry" {
			return fmt.Errorf("%w: 目标控件不支持受控 AT-SPI Action 定向点击", interaction.ErrContextDrifted)
		}
		return nil

	case interaction.ActionRead, interaction.ActionVerify:
		if !safeReadRoles[role] {
			return fmt.Errorf("%w: 控件角色 %q 不在安全只读白名单内", interaction.ErrContextDrifted, role)
		}
		return nil

	default:
		return fmt.Errorf("%w: 桌面驱动不支持动作 %q", interaction.ErrCapabilityUnsupported, action)
	}
}

// ValidateInputText 校验非敏感草稿文本，拦截凭据、密钥、超长及控制字符注入。
func ValidateInputText(text string, sensitiveFlag bool, maxBytes int) error {
	if sensitiveFlag {
		return fmt.Errorf("%w: 拒绝通过通用桌面输入通道发送敏感文本", interaction.ErrSensitiveTargetRejected)
	}
	if !utf8.ValidString(text) {
		return fmt.Errorf("%w: 输入文本包含非法 UTF-8 字节", interaction.ErrInvalidInput)
	}
	if maxBytes <= 0 {
		maxBytes = DefaultMaxTextBytes
	}
	if len(text) > maxBytes {
		return fmt.Errorf("%w: 输入文本超过最大字节上限 (%d > %d)", interaction.ErrInvalidInput, len(text), maxBytes)
	}
	for _, r := range text {
		if r < 0x20 && r != '\n' && r != '\r' && r != '\t' {
			return fmt.Errorf("%w: 拒绝包含终端/控制转义字符 (0x%02x) 的输入", interaction.ErrForbidden, r)
		}
		if r == 0x7f {
			return fmt.Errorf("%w: 拒绝包含 DEL 控制字符的输入", interaction.ErrForbidden)
		}
	}
	lower := strings.ToLower(text)
	for _, prefix := range credentialPrefixes {
		if strings.Contains(lower, prefix) {
			return fmt.Errorf("%w: 输入文本疑似包含密钥或凭据特征", interaction.ErrCredentialLeakBlocked)
		}
	}
	for _, assign := range credentialAssignments {
		if strings.Contains(lower, assign) {
			return fmt.Errorf("%w: 输入文本疑似包含密码或凭据赋值", interaction.ErrCredentialLeakBlocked)
		}
	}
	return nil
}

// ValidateReadAttribute 拦截剪贴板读取请求。
func ValidateReadAttribute(attr string) error {
	lower := strings.ToLower(strings.TrimSpace(attr))
	if lower == "" {
		return nil
	}
	for _, kw := range clipboardKeywords {
		if strings.Contains(lower, kw) {
			return fmt.Errorf("%w: 禁止读取系统剪贴板或选区内容 (%q)", interaction.ErrForbidden, attr)
		}
	}
	return nil
}

// ValidateRegionInWindow 验证局部截图区域严格落在目标窗口客户区内部。
func ValidateRegionInWindow(region *interaction.Region, winBounds interaction.Region) error {
	if winBounds.Width <= 0 || winBounds.Height <= 0 {
		return fmt.Errorf("%w: 目标窗口几何尺寸无效 (%dx%d)", interaction.ErrContextDrifted, winBounds.Width, winBounds.Height)
	}
	if region == nil {
		return nil
	}
	if region.Width <= 0 || region.Height <= 0 {
		return fmt.Errorf("%w: 局部截图区域宽高必须大于 0", interaction.ErrInvalidInput)
	}
	if region.X < 0 || region.Y < 0 {
		return fmt.Errorf("%w: 局部截图坐标不得为负数", interaction.ErrInvalidInput)
	}
	if region.X+region.Width > winBounds.Width || region.Y+region.Height > winBounds.Height {
		return fmt.Errorf("%w: 局部截图区域 (%d,%d,%dx%d) 超出目标窗口边界 (%dx%d)",
			interaction.ErrTargetOutOfScope, region.X, region.Y, region.Width, region.Height, winBounds.Width, winBounds.Height)
	}
	return nil
}

// ControlWithinWindow 检查控件局部边界是否位于目标窗口内（若控件上报了有效几何尺寸）。
func ControlWithinWindow(ctrlBounds, winBounds interaction.Region) bool {
	if ctrlBounds.Width <= 0 || ctrlBounds.Height <= 0 {
		// 部分无障碍节点可能未上报尺寸，交由其余角色/窗口归属校验决定
		return true
	}
	if winBounds.Width <= 0 || winBounds.Height <= 0 {
		return false
	}
	// 允许 4 像素内框/描边容差，严禁越出窗口外
	const tol = 4
	return ctrlBounds.X >= -tol &&
		ctrlBounds.Y >= -tol &&
		ctrlBounds.X+ctrlBounds.Width <= winBounds.Width+tol &&
		ctrlBounds.Y+ctrlBounds.Height <= winBounds.Height+tol
}

// MatchControl 在目标窗口快照内精确唯一匹配指定控件；找不到或匹配不唯一均明确报错。
func MatchControl(ref interaction.ControlRef, controls []ControlSnapshot) (ControlSnapshot, bool, string) {
	if strings.TrimSpace(ref.ControlID) == "" && strings.TrimSpace(ref.Locator) == "" && strings.TrimSpace(ref.Label) == "" {
		return ControlSnapshot{}, false, "未指定具体控件标识（ControlID/Locator/Label 均为空）"
	}
	wantID := strings.TrimSpace(ref.ControlID)
	wantLoc := strings.TrimSpace(ref.Locator)
	wantLabel := strings.TrimSpace(ref.Label)
	wantRole := NormalizeRole(ref.Role)

	matches := make([]ControlSnapshot, 0, 2)
	for _, c := range controls {
		if wantID != "" && c.ControlID != wantID {
			continue
		}
		if wantLoc != "" && c.Locator != wantLoc {
			continue
		}
		if wantLabel != "" && c.Label != wantLabel {
			continue
		}
		if wantRole != "" && NormalizeRole(c.Role) != wantRole {
			continue
		}
		matches = append(matches, c)
	}
	if len(matches) == 0 {
		return ControlSnapshot{}, false, "目标窗口内未找到匹配的定向控件"
	}
	if len(matches) > 1 {
		return ControlSnapshot{}, false, fmt.Sprintf("目标控件匹配不唯一（命中 %d 个候选控件），拒绝模糊操作", len(matches))
	}
	return matches[0], true, ""
}

// SanitizeControlSnapshot 清除敏感控件或终端控件文本，防止任何密码/敏感内容进入证据。
func SanitizeControlSnapshot(c ControlSnapshot) ControlSnapshot {
	out := c
	out.Role = NormalizeRole(c.Role)
	if out.Role == "" {
		out.Role = NormalizeRole(c.RawRole)
	}
	sens, _, reason := ClassifyControlSensitivity(interaction.ControlRef{}, out)
	if sens {
		out.Sensitive = true
		if out.SensitiveReason == "" {
			out.SensitiveReason = reason
		}
		out.Text = ""
	}
	return out
}

// SanitizeWindowSnapshot 归一化并清理窗口快照中的全部敏感控件文本。
func SanitizeWindowSnapshot(snap WindowSnapshot) WindowSnapshot {
	out := snap
	if norm, err := NormalizeWindowID(snap.WindowID); err == nil {
		out.WindowID = norm
	}
	if len(snap.Controls) > 0 {
		out.Controls = make([]ControlSnapshot, len(snap.Controls))
		for i, c := range snap.Controls {
			out.Controls[i] = SanitizeControlSnapshot(c)
		}
	}
	return out
}

// ComputeObservationDigest 对窗口与控件状态计算稳定 SHA-256 摘要（不含明文敏感内容）。
func ComputeObservationDigest(snap WindowSnapshot) string {
	type ctrlDigestEntry struct {
		ID        string `json:"id"`
		Role      string `json:"role"`
		Label     string `json:"label"`
		Sensitive bool   `json:"sensitive"`
		Editable  bool   `json:"editable"`
		Enabled   bool   `json:"enabled"`
		Checked   bool   `json:"checked"`
		TextHash  string `json:"text_hash,omitempty"`
	}
	clean := SanitizeWindowSnapshot(snap)
	entries := make([]ctrlDigestEntry, 0, len(clean.Controls))
	for _, c := range clean.Controls {
		var th string
		if !c.Sensitive && c.Text != "" {
			th = SHA256Hex([]byte(c.Text))
		}
		entries = append(entries, ctrlDigestEntry{
			ID:        c.ControlID,
			Role:      c.Role,
			Label:     c.Label,
			Sensitive: c.Sensitive,
			Editable:  c.Editable,
			Enabled:   c.Enabled,
			Checked:   c.Checked,
			TextHash:  th,
		})
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].ID < entries[j].ID
	})
	payload := struct {
		WindowID          string             `json:"window_id"`
		AppID             string             `json:"app_id"`
		ProcessID         int                `json:"process_id"`
		ProcessStartTicks uint64             `json:"process_start_ticks"`
		WindowTitle       string             `json:"window_title"`
		Viewable          bool               `json:"viewable"`
		Focused           bool               `json:"focused"`
		Obscured          bool               `json:"obscured"`
		Bounds            interaction.Region `json:"bounds"`
		Controls          []ctrlDigestEntry  `json:"controls"`
	}{
		WindowID:          clean.WindowID,
		AppID:             clean.AppID,
		ProcessID:         clean.ProcessID,
		ProcessStartTicks: clean.ProcessStartTicks,
		WindowTitle:       clean.WindowTitle,
		Viewable:          clean.Viewable,
		Focused:           clean.Focused,
		Obscured:          clean.Obscured,
		Bounds:            clean.Bounds,
		Controls:          entries,
	}
	raw, _ := json.Marshal(payload)
	return SHA256Hex(raw)
}

// SHA256Hex 返回字节切片的小写十六进制 SHA-256 摘要。
func SHA256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// ValidateSessionConfig 校验显式显示会话配置是否合法且受支持。
func ValidateSessionConfig(cfg SessionConfig) error {
	st := strings.ToLower(strings.TrimSpace(cfg.SessionType))
	if st == "wayland" {
		return fmt.Errorf("%w: 不支持 Wayland 显示会话，仅支持受限 X11/AT-SPI 会话", interaction.ErrDriverUnavailable)
	}
	if st != "x11" {
		return fmt.Errorf("%w: 显示会话类型不明或不受支持 (%q)，必须显式配置 x11 会话", interaction.ErrDriverUnavailable, cfg.SessionType)
	}
	if strings.TrimSpace(cfg.Display) == "" {
		return fmt.Errorf("%w: 未配置受限 X11 DISPLAY，拒绝访问默认或真实桌面", interaction.ErrDriverUnavailable)
	}
	if strings.TrimSpace(cfg.DBusAddress) == "" && strings.TrimSpace(cfg.ATSPIBusAddress) == "" {
		return fmt.Errorf("%w: 未配置独立 DBus/AT-SPI 可访问性会话地址，无法可靠识别控件角色", interaction.ErrDriverUnavailable)
	}
	return nil
}

// ValidateGrantedScopes 校验绑定授予的权限作用域集合合法且非空。
func ValidateGrantedScopes(scopes []interaction.Scope) ([]interaction.Scope, error) {
	if len(scopes) == 0 {
		return nil, fmt.Errorf("%w: 缺少明确桌面权限作用域（权限不明）", interaction.ErrScopeDenied)
	}
	seen := make(map[interaction.Scope]bool, len(scopes))
	out := make([]interaction.Scope, 0, len(scopes))
	for _, s := range scopes {
		if !s.Known() {
			return nil, fmt.Errorf("%w: 未知权限作用域 %q", interaction.ErrInvalidInput, s)
		}
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out, nil
}

func hasScope(scopes []interaction.Scope, want interaction.Scope) bool {
	for _, s := range scopes {
		if s == want {
			return true
		}
	}
	return false
}
