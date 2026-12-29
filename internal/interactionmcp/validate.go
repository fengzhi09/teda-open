package interactionmcp

import (
	"errors"
	"net"
	"net/url"
	"path"
	"regexp"
	"strings"
	"time"
	"unicode"

	"teda/internal/interaction"
	"teda/internal/resourceapi"
)

const (
	maxIDBytes        = 160
	maxInputTextBytes = 4096
	maxURLBytes       = 2048
	maxAssertions     = 32
)

var (
	sensitiveQueryKeys = []string{
		"password", "passwd", "pwd", "secret", "token", "access_token",
		"refresh_token", "id_token", "api_key", "apikey", "auth",
		"authorization", "session", "session_id", "sid", "cookie",
		"credential", "credentials", "private_key", "client_secret",
	}

	sensitiveControlRoles = map[string]struct{}{
		"password": {}, "secret": {}, "passphrase": {},
		"credential": {}, "otp": {}, "pin": {},
	}

	sensitiveControlKeywords = []string{
		"password", "passwd", "passphrase", "credential", "private_key",
		"secret_key", "api_key", "apikey", "token", "secret",
		"密码", "口令", "私钥", "密钥",
	}

	scriptLikeIndicators = []string{
		"javascript:", "vbscript:", "data:text/html", "<script", "eval(", "function(",
	}

	reBearerOrBasic = regexp.MustCompile(`(?i)\b(bearer|basic)\s+[A-Za-z0-9._~+/=-]{6,}`)
	reAuthHeader    = regexp.MustCompile(`(?i)\bauthorization\s*[:=]\s*[^\s,;]+`)
	reKeyValueCred  = regexp.MustCompile(`(?i)\b(password|passwd|secret|token|access_token|refresh_token|api_key|apikey|client_secret|private_key|cookie|session_id)\s*[:=]\s*[^\s&;,]+`)
	reKnownSecret   = regexp.MustCompile(`\b(sk-[A-Za-z0-9_-]{8,}|ghp_[A-Za-z0-9]{12,}|gho_[A-Za-z0-9]{12,}|xox[baprs]-[A-Za-z0-9-]{10,}|AKIA[0-9A-Z]{16})\b`)
	rePEMBlock      = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]+-----`)
	reURLWithUser   = regexp.MustCompile(`(?i)\bhttps?://[^/\s@]+@`)
)

func validateID(raw, name string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", resourceapi.NewProblem("InvalidQuery", name+" 不能为空。")
	}
	if len(s) > maxIDBytes {
		return "", resourceapi.NewProblem("InvalidQuery", name+" 长度超出上限。")
	}
	if s == "." || s == ".." || strings.Contains(s, "..") {
		return "", resourceapi.NewProblem("InvalidQuery", name+" 包含非法路径段。")
	}
	for _, r := range s {
		if unicode.IsControl(r) || r == '/' || r == '\\' {
			return "", resourceapi.NewProblem("InvalidQuery", name+" 包含非法字符。")
		}
	}
	if containsCredential(s) {
		return "", resourceapi.NewProblem("AccessDenied", name+" 疑似携带凭据，已拦截。")
	}
	return s, nil
}

func validateOptionalID(raw, name string) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return "", nil
	}
	return validateID(raw, name)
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

func containsScriptLike(s string) bool {
	low := strings.ToLower(strings.TrimSpace(s))
	if low == "" {
		return false
	}
	for _, ind := range scriptLikeIndicators {
		if strings.Contains(low, ind) {
			return true
		}
	}
	return false
}

func isSensitiveQueryKey(k string) bool {
	lk := strings.ToLower(strings.TrimSpace(k))
	for _, key := range sensitiveQueryKeys {
		if lk == key || strings.Contains(lk, key) {
			return true
		}
	}
	return false
}

func normalizeHost(scheme, hostport string) string {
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

func validateHTTPURL(raw string, originOnly bool) (string, string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", "", resourceapi.NewProblem("InvalidQuery", "地址不能为空。")
	}
	if len(s) > maxURLBytes {
		return "", "", resourceapi.NewProblem("InvalidQuery", "地址长度超出上限。")
	}
	if containsScriptLike(s) {
		return "", "", resourceapi.NewProblem("AccessDenied", "禁止传入脚本协议或脚本片段。")
	}
	if containsCredential(s) {
		return "", "", resourceapi.NewProblem("AccessDenied", "地址疑似包含凭据或密钥，已拦截。")
	}
	u, err := url.Parse(s)
	if err != nil {
		return "", "", resourceapi.NewProblem("InvalidQuery", "地址格式非法。")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", "", resourceapi.NewProblem("AccessDenied", "仅允许 http 或 https 站点地址。")
	}
	if u.User != nil {
		return "", "", resourceapi.NewProblem("AccessDenied", "地址禁止携带账号或凭据。")
	}
	if u.Fragment != "" && (containsCredential(u.Fragment) || containsScriptLike(u.Fragment)) {
		return "", "", resourceapi.NewProblem("AccessDenied", "地址片段疑似包含凭据或脚本，已拦截。")
	}
	host := normalizeHost(scheme, u.Host)
	if host == "" {
		return "", "", resourceapi.NewProblem("InvalidQuery", "地址缺少合法主机名。")
	}
	for k, vals := range u.Query() {
		if isSensitiveQueryKey(k) {
			return "", "", resourceapi.NewProblem("AccessDenied", "地址查询参数疑似包含凭据或密钥，已拦截。")
		}
		for _, v := range vals {
			if containsCredential(v) {
				return "", "", resourceapi.NewProblem("AccessDenied", "地址查询值疑似包含凭据或密钥，已拦截。")
			}
		}
	}
	if strings.Contains(u.EscapedPath(), "..") || strings.Contains(u.Path, "..") {
		return "", "", resourceapi.NewProblem("InvalidQuery", "地址路径禁止包含上级目录段。")
	}
	cleanPath := "/"
	if u.Path != "" {
		cleanPath = path.Clean(u.Path)
		if !strings.HasPrefix(cleanPath, "/") {
			cleanPath = "/" + cleanPath
		}
	}
	if originOnly && ((cleanPath != "/" && cleanPath != "") || u.RawQuery != "" || u.Fragment != "") {
		return "", "", resourceapi.NewProblem("InvalidQuery", "site_origin 不得包含路径、查询参数或片段。")
	}
	origin := scheme + "://" + host
	norm := (&url.URL{
		Scheme:   scheme,
		Host:     host,
		Path:     cleanPath,
		RawQuery: u.RawQuery,
	}).String()
	return origin, norm, nil
}

func validateTargetInput(in TargetInput) (interaction.TargetRef, error) {
	if !in.Kind.Known() {
		return interaction.TargetRef{}, resourceapi.NewProblem("InvalidQuery", "target.kind 仅支持 site 或 window。")
	}
	ctxID, err := validateOptionalID(in.ContextID, "target.context_id")
	if err != nil {
		return interaction.TargetRef{}, err
	}
	out := interaction.TargetRef{
		Kind:      in.Kind,
		ContextID: ctxID,
	}
	if in.ObservationRef != nil {
		obsID, err := validateOptionalID(in.ObservationRef.ObservationID, "target.observation_ref.observation_id")
		if err != nil {
			return interaction.TargetRef{}, err
		}
		obsRev, err := validateOptionalID(in.ObservationRef.Revision, "target.observation_ref.revision")
		if err != nil {
			return interaction.TargetRef{}, err
		}
		obsDigest, err := validateOptionalID(in.ObservationRef.Digest, "target.observation_ref.digest")
		if err != nil {
			return interaction.TargetRef{}, err
		}
		out.ObservationRef = interaction.ObservationRef{
			ObservationID: obsID,
			Revision:      obsRev,
			Digest:        obsDigest,
		}
	}

	switch in.Kind {
	case interaction.TargetSite:
		if strings.TrimSpace(in.AppID) != "" || strings.TrimSpace(in.WindowID) != "" ||
			in.ProcessID != 0 || strings.TrimSpace(in.WindowTitle) != "" {
			return interaction.TargetRef{}, resourceapi.NewProblem("InvalidQuery", "站点目标不允许混入窗口字段。")
		}
		if strings.TrimSpace(in.URL) == "" && strings.TrimSpace(in.SiteOrigin) == "" {
			return interaction.TargetRef{}, resourceapi.NewProblem("InvalidQuery", "站点目标必须提供 site_origin 或 url。")
		}
		if strings.TrimSpace(in.URL) != "" {
			origin, normURL, err := validateHTTPURL(in.URL, false)
			if err != nil {
				return interaction.TargetRef{}, err
			}
			out.SiteOrigin = origin
			out.URL = normURL
		}
		if strings.TrimSpace(in.SiteOrigin) != "" {
			origin, _, err := validateHTTPURL(in.SiteOrigin, true)
			if err != nil {
				return interaction.TargetRef{}, err
			}
			if out.SiteOrigin != "" && out.SiteOrigin != origin {
				return interaction.TargetRef{}, resourceapi.NewProblem("InvalidQuery", "target.site_origin 与 target.url 来源不一致。")
			}
			out.SiteOrigin = origin
		}
		if out.URL == "" {
			out.URL = out.SiteOrigin + "/"
		}
	case interaction.TargetWindow:
		if strings.TrimSpace(in.SiteOrigin) != "" || strings.TrimSpace(in.URL) != "" {
			return interaction.TargetRef{}, resourceapi.NewProblem("InvalidQuery", "窗口目标不允许混入站点字段。")
		}
		appID, err := validateID(in.AppID, "target.app_id")
		if err != nil {
			return interaction.TargetRef{}, err
		}
		windowID, err := validateID(in.WindowID, "target.window_id")
		if err != nil {
			return interaction.TargetRef{}, err
		}
		if appID == "*" || windowID == "*" {
			return interaction.TargetRef{}, resourceapi.NewProblem("InvalidQuery", "窗口目标禁止使用通配符。")
		}
		if in.ProcessID < 0 {
			return interaction.TargetRef{}, resourceapi.NewProblem("InvalidQuery", "target.process_id 不能为负数。")
		}
		if containsCredential(in.WindowTitle) {
			return interaction.TargetRef{}, resourceapi.NewProblem("AccessDenied", "target.window_title 疑似包含凭据，已拦截。")
		}
		out.AppID = appID
		out.WindowID = windowID
		out.ProcessID = in.ProcessID
		out.WindowTitle = interaction.SanitizeSummary(in.WindowTitle)
	}
	return out, nil
}

func validateControlInput(in *ControlInput) (interaction.ControlRef, error) {
	if in == nil {
		return interaction.ControlRef{}, nil
	}
	ctrlID, err := validateOptionalID(in.ControlID, "control.control_id")
	if err != nil {
		return interaction.ControlRef{}, err
	}
	role := strings.TrimSpace(in.Role)
	locator := strings.TrimSpace(in.Locator)
	label := strings.TrimSpace(in.Label)

	if _, bad := sensitiveControlRoles[strings.ToLower(role)]; bad {
		return interaction.ControlRef{}, resourceapi.NewProblem("AccessDenied", "禁止操作密码、口令或敏感控件。")
	}
	for _, field := range []string{ctrlID, role, locator, label} {
		if containsCredential(field) {
			return interaction.ControlRef{}, resourceapi.NewProblem("AccessDenied", "控件字段疑似包含凭据，已拦截。")
		}
		if containsScriptLike(field) {
			return interaction.ControlRef{}, resourceapi.NewProblem("AccessDenied", "控件定位或描述禁止包含任意脚本。")
		}
		low := strings.ToLower(field)
		for _, kw := range sensitiveControlKeywords {
			if strings.Contains(low, kw) {
				return interaction.ControlRef{}, resourceapi.NewProblem("AccessDenied", "禁止操作密码框、口令框或敏感控件。")
			}
		}
	}
	return interaction.ControlRef{
		ControlID: ctrlID,
		Role:      interaction.SanitizeSummary(role),
		Locator:   interaction.SanitizeSummary(locator),
		Label:     interaction.SanitizeSummary(label),
		Sensitive: false,
	}, nil
}

func validateParamsInput(
	action interaction.ActionKind,
	target interaction.TargetRef,
	ctrl interaction.ControlRef,
	in *ParamsInput,
) (interaction.ActionParams, error) {
	var p ParamsInput
	if in != nil {
		p = *in
	}
	if p.MaxBytes < 0 {
		return interaction.ActionParams{}, resourceapi.NewProblem("InvalidQuery", "params.max_bytes 不能为负数。")
	}
	if p.TimeoutMS < 0 {
		return interaction.ActionParams{}, resourceapi.NewProblem("InvalidQuery", "params.timeout_ms 不能为负数。")
	}
	if p.Region != nil {
		if p.Region.X < 0 || p.Region.Y < 0 || p.Region.Width <= 0 || p.Region.Height <= 0 {
			return interaction.ActionParams{}, resourceapi.NewProblem("InvalidQuery", "params.region 坐标或尺寸非法。")
		}
	}
	attr := strings.TrimSpace(p.Attribute)
	if containsCredential(attr) || containsScriptLike(attr) {
		return interaction.ActionParams{}, resourceapi.NewProblem("AccessDenied", "params.attribute 含非法脚本或敏感特征。")
	}

	out := interaction.ActionParams{
		Attribute:  attr,
		MaxBytes:   p.MaxBytes,
		TimeoutMS:  p.TimeoutMS,
		Sensitive:  false,
		FullScreen: false,
	}
	if p.Region != nil {
		out.Region = &interaction.Region{
			X:      p.Region.X,
			Y:      p.Region.Y,
			Width:  p.Region.Width,
			Height: p.Region.Height,
		}
	}

	switch action {
	case interaction.ActionInput:
		if ctrl.ControlID == "" {
			return interaction.ActionParams{}, resourceapi.NewProblem("InvalidQuery", "输入动作必须绑定明确控件 control.control_id，禁止全局盲打。")
		}
		if strings.TrimSpace(p.URL) != "" {
			return interaction.ActionParams{}, resourceapi.NewProblem("InvalidQuery", "输入动作不允许指定 params.url。")
		}
		if p.Text == "" {
			return interaction.ActionParams{}, resourceapi.NewProblem("InvalidQuery", "输入动作必须提供非空 params.text。")
		}
		if len(p.Text) > maxInputTextBytes {
			return interaction.ActionParams{}, resourceapi.NewProblem("InvalidQuery", "输入文本长度超出安全上限。")
		}
		if containsCredential(p.Text) {
			return interaction.ActionParams{}, resourceapi.NewProblem("AccessDenied", "输入文本疑似包含凭据或密钥，已拦截。")
		}
		out.Text = p.Text
		out.ClearFirst = p.ClearFirst
	case interaction.ActionClick:
		if ctrl.ControlID == "" {
			return interaction.ActionParams{}, resourceapi.NewProblem("InvalidQuery", "点击动作必须绑定明确控件 control.control_id。")
		}
		if p.Text != "" || strings.TrimSpace(p.URL) != "" {
			return interaction.ActionParams{}, resourceapi.NewProblem("InvalidQuery", "点击动作不允许携带 text 或 url 参数。")
		}
	case interaction.ActionNavigate:
		if target.Kind != interaction.TargetSite {
			return interaction.ActionParams{}, resourceapi.NewProblem("InvalidQuery", "导航动作仅适用于站点目标。")
		}
		if p.Text != "" {
			return interaction.ActionParams{}, resourceapi.NewProblem("InvalidQuery", "导航动作不允许携带 text 参数。")
		}
		_, normURL, err := validateHTTPURL(p.URL, false)
		if err != nil {
			return interaction.ActionParams{}, err
		}
		out.URL = normURL
	case interaction.ActionScreenshot, interaction.ActionRead, interaction.ActionVerify:
		if p.Text != "" || strings.TrimSpace(p.URL) != "" {
			return interaction.ActionParams{}, resourceapi.NewProblem("InvalidQuery", "只读或截图动作不允许携带 text 或 url 参数。")
		}
	default:
		return interaction.ActionParams{}, resourceapi.NewProblem("InvalidQuery", "不支持的受控动作类型。")
	}
	return out, nil
}

func validateExpectedInput(in ExpectedInput) (interaction.ExpectedOutcome, error) {
	if containsCredential(in.Summary) {
		return interaction.ExpectedOutcome{}, resourceapi.NewProblem("AccessDenied", "expected.summary 疑似包含凭据，已拦截。")
	}
	summary := interaction.SanitizeSummary(in.Summary)
	if summary == "" {
		return interaction.ExpectedOutcome{}, resourceapi.NewProblem("InvalidQuery", "expected.summary 不能为空。")
	}
	if len(in.Assertions) > maxAssertions {
		return interaction.ExpectedOutcome{}, resourceapi.NewProblem("BudgetExceeded", "expected.assertions 数量超出上限。")
	}
	out := interaction.ExpectedOutcome{Summary: summary}
	if len(in.Assertions) > 0 {
		out.Assertions = make([]interaction.OutcomeAssertion, 0, len(in.Assertions))
		for _, a := range in.Assertions {
			id, err := validateOptionalID(a.ID, "expected.assertions.id")
			if err != nil {
				return interaction.ExpectedOutcome{}, err
			}
			kind, err := validateID(a.Kind, "expected.assertions.kind")
			if err != nil {
				return interaction.ExpectedOutcome{}, err
			}
			if containsScriptLike(kind) {
				return interaction.ExpectedOutcome{}, resourceapi.NewProblem("AccessDenied", "断言类型禁止包含任意脚本。")
			}
			ctrlID, err := validateOptionalID(a.ControlID, "expected.assertions.control_id")
			if err != nil {
				return interaction.ExpectedOutcome{}, err
			}
			if containsCredential(a.ExpectedValue) {
				return interaction.ExpectedOutcome{}, resourceapi.NewProblem("AccessDenied", "expected.assertions.expected_value 疑似包含凭据，已拦截。")
			}
			out.Assertions = append(out.Assertions, interaction.OutcomeAssertion{
				ID:            id,
				Kind:          kind,
				ControlID:     ctrlID,
				ExpectedValue: interaction.SanitizeSummary(a.ExpectedValue),
			})
		}
	}
	return out, nil
}

func validateProposalTTL(ttlSeconds int, maxTTL time.Duration) (time.Duration, error) {
	if ttlSeconds < 0 {
		return 0, resourceapi.NewProblem("InvalidQuery", "ttl_seconds 不能为负数。")
	}
	if ttlSeconds == 0 {
		return 0, nil
	}
	d := time.Duration(ttlSeconds) * time.Second
	if maxTTL > 0 && d > maxTTL {
		return 0, resourceapi.NewProblem("InvalidQuery", "ttl_seconds 超出允许的提案有效期上限。")
	}
	return d, nil
}

var interactionErrMappings = []struct {
	target error
	code   string
	detail string
}{
	{interaction.ErrInvalidInput, "InvalidQuery", "请求参数无效或不符合受控动作结构约束。"},
	{interaction.ErrNotFound, "EvidenceUnavailable", "目标提案、回执或上下文记录不存在。"},
	{interaction.ErrUntrustedCaller, "AccessDenied", "当前工具调用方无权执行该受信操作。"},
	{interaction.ErrForbidden, "AccessDenied", "请求超出受控动作安全边界，已拒绝。"},
	{interaction.ErrScopeDenied, "AccessDenied", "当前目标缺少执行该动作所需的独立权限作用域。"},
	{interaction.ErrTargetOutOfScope, "AccessDenied", "目标站点或应用窗口超出当前授权范围。"},
	{interaction.ErrCrossGoal, "AccessDenied", "禁止跨目标提案、授权或回执访问。"},
	{interaction.ErrSensitiveTargetRejected, "AccessDenied", "禁止操作密码框、敏感控件、敏感明文或全屏内容。"},
	{interaction.ErrCredentialLeakBlocked, "AccessDenied", "检测到疑似凭据或密钥特征，已拦截。"},
	{interaction.ErrGrantRevoked, "AccessDenied", "关联目标授权已撤销。"},
	{interaction.ErrGrantExpired, "AccessDenied", "关联目标授权已过期。"},
	{interaction.ErrPermissionRevoked, "AccessDenied", "权限已撤销，无法继续访问。"},
	{interaction.ErrDriverUnavailable, "DependencyUnavailable", "目标驱动未登记或当前不可用。"},
	{interaction.ErrDriverDisabled, "AccessDenied", "目标驱动已停用。"},
	{interaction.ErrDriverMismatch, "RevisionConflict", "驱动版本或实例已变化，请重新发现驱动后再提交新提案。"},
	{interaction.ErrCapabilityUnsupported, "InvalidQuery", "目标驱动不支持该受控动作或权限作用域。"},
	{interaction.ErrDriverDisconnected, "DependencyUnavailable", "目标驱动连接已中断。"},
	{interaction.ErrProposalExpired, "RevisionConflict", "提案已过期。"},
	{interaction.ErrProposalRejected, "AccessDenied", "提案已被用户拒绝。"},
	{interaction.ErrProposalCanceled, "AccessDenied", "提案已取消。"},
	{interaction.ErrAlreadyDecided, "RevisionConflict", "提案已完成审批决定。"},
	{interaction.ErrApprovalBindingMismatch, "RevisionConflict", "提案展示摘要或目标修订绑定不匹配。"},
	{interaction.ErrRevisionConflict, "RevisionConflict", "目标修订已变更，旧上下文已失效。"},
	{interaction.ErrContextDrifted, "RevisionConflict", "目标对象或上下文已漂移。"},
	{interaction.ErrGoalStopped, "AccessDenied", "目标或受控动作已停止。"},
	{interaction.ErrAlreadyClaimed, "RevisionConflict", "提案已被领取，禁止重复操作。"},
	{interaction.ErrNotApproved, "AccessDenied", "提案尚未获得受信用户批准。"},
	{interaction.ErrNotReconcilable, "InvalidQuery", "当前回执状态不支持核对。"},
	{interaction.ErrClosed, "DependencyUnavailable", "受控动作引擎已关闭。"},
}

func mapInteractionError(err error) error {
	if err == nil {
		return nil
	}
	var p *resourceapi.Problem
	if errors.As(err, &p) && p != nil {
		return resourceapi.MapError(p)
	}
	for _, m := range interactionErrMappings {
		if errors.Is(err, m.target) {
			return resourceapi.NewProblem(m.code, m.detail)
		}
	}
	return resourceapi.NewProblem("DependencyUnavailable", "受控动作后台处理失败或暂不可用。")
}

func sanitizeTargetRef(t interaction.TargetRef) interaction.TargetRef {
	out := t
	out.WindowTitle = interaction.SanitizeSummary(out.WindowTitle)
	if out.URL != "" {
		out.URL = interaction.SanitizeSummary(out.URL)
	}
	if out.SiteOrigin != "" {
		out.SiteOrigin = interaction.SanitizeSummary(out.SiteOrigin)
	}
	return out
}

func sanitizeControlRef(c interaction.ControlRef) interaction.ControlRef {
	return interaction.ControlRef{
		ControlID: strings.TrimSpace(c.ControlID),
		Role:      interaction.SanitizeSummary(c.Role),
		Locator:   interaction.SanitizeSummary(c.Locator),
		Label:     interaction.SanitizeSummary(c.Label),
		Sensitive: false,
	}
}

func sanitizeProposalOutput(p interaction.Proposal) ProposeOutput {
	normParams := p.NormalizedParams
	normParams.Text = ""
	normParams.Sensitive = false
	normParams.FullScreen = false
	if normParams.URL != "" {
		normParams.URL = interaction.SanitizeSummary(normParams.URL)
	}
	if normParams.Region != nil {
		cp := *normParams.Region
		normParams.Region = &cp
	}

	preview := interaction.ImpactPreview{
		Title:            interaction.SanitizeSummary(p.ImpactPreview.Title),
		Summary:          interaction.SanitizeSummary(p.ImpactPreview.Summary),
		TargetLabel:      interaction.SanitizeSummary(p.ImpactPreview.TargetLabel),
		ControlLabel:     interaction.SanitizeSummary(p.ImpactPreview.ControlLabel),
		ActionSummary:    interaction.SanitizeSummary(p.ImpactPreview.ActionSummary),
		InputPreview:     interaction.SanitizeSummary(p.ImpactPreview.InputPreview),
		SideEffectLevel:  p.ImpactPreview.SideEffectLevel,
		IrreversibleNote: interaction.SanitizeSummary(p.ImpactPreview.IrreversibleNote),
	}

	expected := interaction.ExpectedOutcome{
		Summary: interaction.SanitizeSummary(p.Expected.Summary),
	}
	if len(p.Expected.Assertions) > 0 {
		expected.Assertions = make([]interaction.OutcomeAssertion, 0, len(p.Expected.Assertions))
		for _, a := range p.Expected.Assertions {
			expected.Assertions = append(expected.Assertions, interaction.OutcomeAssertion{
				ID:            a.ID,
				Kind:          a.Kind,
				ControlID:     a.ControlID,
				ExpectedValue: interaction.SanitizeSummary(a.ExpectedValue),
			})
		}
	}

	return ProposeOutput{
		ProposalID:          p.ProposalID,
		GoalID:              p.GoalID,
		GoalRevision:        p.GoalRevision,
		RunID:               p.RunID,
		StepID:              p.StepID,
		DriverID:            p.DriverID,
		DriverVersion:       p.DriverVersion,
		DriverInstanceID:    p.DriverInstanceID,
		Target:              sanitizeTargetRef(p.Target),
		Control:             sanitizeControlRef(p.Control),
		Action:              p.Action,
		RequiredScope:       p.RequiredScope,
		NormalizedParams:    normParams,
		ParamsDigest:        p.ParamsDigest,
		ParamsSummary:       interaction.SanitizeSummary(p.ParamsSummary),
		ImpactPreview:       preview,
		Expected:            expected,
		PresentationDigest:  p.PresentationDigest,
		Status:              p.Status,
		RequiresUserConfirm: true,
		DriverInvoked:       false,
		Notice:              "提案已冻结并等待受信用户在 TUI 或网页端确认，批准前不会调用任何驱动；确认执行后可凭回执编号查询脱敏回执。",
		CreatedAt:           p.CreatedAt,
		ExpiresAt:           p.ExpiresAt,
	}
}

func sanitizeReceiptOutput(r interaction.ModelReceipt) ReceiptOutput {
	var assertions []interaction.AssertionResult
	if len(r.Assertions) > 0 {
		assertions = make([]interaction.AssertionResult, 0, len(r.Assertions))
		for _, a := range r.Assertions {
			assertions = append(assertions, interaction.AssertionResult{
				ID:          a.ID,
				Kind:        a.Kind,
				ControlID:   a.ControlID,
				Passed:      a.Passed,
				Summary:     interaction.SanitizeSummary(a.Summary),
				ActualHash:  a.ActualHash,
				EvaluatedAt: a.EvaluatedAt,
			})
		}
	}
	var evidenceIDs []string
	if len(r.EvidenceIDs) > 0 {
		evidenceIDs = make([]string, 0, len(r.EvidenceIDs))
		for _, id := range r.EvidenceIDs {
			if clean, err := validateID(id, "evidence_id"); err == nil {
				evidenceIDs = append(evidenceIDs, clean)
			}
		}
	}
	var finishedAt *time.Time
	if r.FinishedAt != nil {
		cp := *r.FinishedAt
		finishedAt = &cp
	}

	return ReceiptOutput{
		ReceiptID:        r.ReceiptID,
		ProposalID:       r.ProposalID,
		GoalID:           r.GoalID,
		GoalRevision:     r.GoalRevision,
		RunID:            r.RunID,
		StepID:           r.StepID,
		DriverID:         r.DriverID,
		DriverVersion:    r.DriverVersion,
		Action:           r.Action,
		ParamsDigest:     r.ParamsDigest,
		ParamsSummary:    interaction.SanitizeSummary(r.ParamsSummary),
		Status:           r.Status,
		EffectStatus:     r.EffectStatus,
		StopState:        r.StopState,
		StopReason:       interaction.SanitizeSummary(r.StopReason),
		NeedsReconcile:   r.NeedsReconcile,
		RollbackPromised: r.RollbackPromised,
		Summary:          interaction.SanitizeSummary(r.Summary),
		ErrorCode:        strings.TrimSpace(r.ErrorCode),
		Assertions:       assertions,
		EvidenceIDs:      evidenceIDs,
		StartedAt:        r.StartedAt,
		FinishedAt:       finishedAt,
		Redacted:         true,
		Notice:           "此回执已脱敏，仅返回结构化状态、断言结论与证据引用编号；私有截图正文与证据原文仅限受信用户在宿主端查看。",
	}
}
