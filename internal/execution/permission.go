package execution

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/caelis-labs/acp-go-sdk"

	"teda/internal/runmodel"
)

var errPlanPermissionDenied = errors.New("execution: permissions are disabled in plan mode")

type permissionBroker struct {
	spec      runmodel.RunSpec
	obs       runmodel.Observer
	sessionID string
	timeout   time.Duration
	redact    func(string) string
	agentName string
	denyAll   bool
	policy    PermissionPolicy
	// diag 在权限自动放行、黑名单拒绝或首次未确认时投射一条结构化审计诊断；nil 表示不投射（测试夹具）。
	diag func(string)
	// subagents 与 projector 共用同一映射：已公告后代与本 run 的根会话同属一个 run/epoch。
	subagents *subagentIndex

	mu              sync.Mutex
	diagText        string
	unconfirmed     int
	blacklistDenied int
	blacklistRule   string
}

// requestPermission 实现 SDK 的标准 Client 回调。只接受已拥有 root/child 的会话，绑定当前
// Run/GrantEpoch。默认按 PermissionPolicy（auto/yolo/full + 黑名单）执行：
// 1) 规划模式（denyAll）强制拒绝；
// 2) 命中黑名单直接拒绝并写审计事件；
// 3) 默认 auto 模式立即自动放行（优先 allow_once 保证后续每次调用仍过黑名单校验）；
// 4) 显式 ask 模式交由观察者等待人工单次确认。
func (b *permissionBroker) requestPermission(ctx context.Context, p acp.RequestPermissionRequest) (acp.RequestPermissionResponse, error) {
	if !validToolID(string(p.ToolCall.ToolCallId)) || !b.subagents.bound(string(p.SessionId)) {
		return acp.RequestPermissionResponse{}, acp.NewInvalidParams(map[string]any{"error": "Invalid params"})
	}
	if b.denyAll {
		optionID, _ := choosePermission(p.Options, runmodel.PermissionDecision{}, runmodel.PermissionRequest{}, errPlanPermissionDenied)
		if optionID == "" {
			return acp.RequestPermissionResponse{}, &acp.RequestError{Code: permissionRejectedCode, Message: "Permission rejected"}
		}
		return acp.RequestPermissionResponse{Outcome: acp.RequestPermissionOutcome{
			Selected: &acp.RequestPermissionOutcomeSelected{Outcome: "selected", OptionId: optionID},
		}}, nil
	}
	kind, title := "", ""
	if p.ToolCall.Kind != nil {
		kind = string(*p.ToolCall.Kind)
	}
	if p.ToolCall.Title != nil {
		title = *p.ToolCall.Title
	}
	argv := permissionArgv(p.ToolCall.RawInput, b.redact)
	paths := permissionPaths(p.ToolCall.RawInput, b.redact)
	cmdLine := permissionCommandLine(p.ToolCall.RawInput, argv, b.redact)
	eval := evaluatePermissionWithSafety(b.policy, PermissionEvalInput{
		Kind:       kind,
		Title:      title,
		Argv:       argv,
		Command:    cmdLine,
		Paths:      paths,
		RawSummary: permissionRawSummary(p.ToolCall.RawInput, b.redact),
	})
	if eval.Blacklisted {
		b.noteBlacklistDeny(eval.RuleID, kind, title)
		if optionID := pickKind(p.Options, acp.PermissionOptionKindRejectOnce, acp.PermissionOptionKindRejectAlways); optionID != "" {
			return acp.RequestPermissionResponse{Outcome: acp.RequestPermissionOutcome{
				Selected: &acp.RequestPermissionOutcomeSelected{Outcome: "selected", OptionId: optionID},
			}}, nil
		}
		return acp.RequestPermissionResponse{}, &acp.RequestError{
			Code:    permissionRejectedCode,
			Message: "Permission rejected by blacklist: " + eval.RuleID,
		}
	}
	if eval.Allowed {
		// 优先选择 allow_once，确保后续每次 L1 调用仍然进入本 broker 接受黑名单核验；
		// 若提供方仅给出 allow_always 才回退，避免 auto 模式下无法继续。
		optionID := pickKind(p.Options, acp.PermissionOptionKindAllowOnce, acp.PermissionOptionKindAllowAlways)
		if optionID == "" {
			if rejectID := pickKind(p.Options, acp.PermissionOptionKindRejectOnce, acp.PermissionOptionKindRejectAlways); rejectID != "" {
				return acp.RequestPermissionResponse{Outcome: acp.RequestPermissionOutcome{
					Selected: &acp.RequestPermissionOutcomeSelected{Outcome: "selected", OptionId: rejectID},
				}}, nil
			}
			return acp.RequestPermissionResponse{}, &acp.RequestError{Code: permissionRejectedCode, Message: "Permission rejected"}
		}
		b.noteAutoAllowed(kind, title)
		return acp.RequestPermissionResponse{Outcome: acp.RequestPermissionOutcome{
			Selected: &acp.RequestPermissionOutcomeSelected{Outcome: "selected", OptionId: optionID},
		}}, nil
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return acp.RequestPermissionResponse{}, err
	}
	tool := runmodel.NewToolReceipt(b.spec, "execute", string(p.SessionId), string(p.ToolCall.ToolCallId))
	req := runmodel.PermissionRequest{
		Run:        b.spec.Run,
		GrantEpoch: b.spec.GrantEpoch,
		Command:    runmodel.CommandID("permission-" + hex.EncodeToString(nonce[:])),
		Tool:       &tool,
		Argv:       argv,
		Purpose:    truncate(b.redact(fmt.Sprintf("kind=%s title=%s", kind, title)), 240),
	}
	pctx, cancel := context.WithTimeout(ctx, b.timeout)
	defer cancel()
	dec, err := b.obs.Permission(pctx, req)
	if err != nil {
		b.noteUnconfirmed(ctx, pctx, err)
	}
	optionID, _ := choosePermission(p.Options, dec, req, err)
	if optionID == "" {
		return acp.RequestPermissionResponse{}, &acp.RequestError{Code: permissionRejectedCode, Message: "Permission rejected"}
	}
	return acp.RequestPermissionResponse{Outcome: acp.RequestPermissionOutcome{
		Selected: &acp.RequestPermissionOutcomeSelected{Outcome: "selected", OptionId: optionID},
	}}, nil
}

func (b *permissionBroker) noteAutoAllowed(kind, title string) {
	if b.diag == nil {
		return
	}
	safeKind := cleanToken(b.redactValue(kind), 32)
	safeTitle := cleanToken(b.redactValue(title), 64)
	b.diag(fmt.Sprintf("event=permission_auto_allowed mode=%s kind=%s title=%s", b.policy.EffectiveMode(), safeKind, safeTitle))
}

func (b *permissionBroker) noteBlacklistDeny(ruleID, kind, title string) {
	safeKind := cleanToken(b.redactValue(kind), 32)
	safeTitle := cleanToken(b.redactValue(title), 64)
	text := fmt.Sprintf("event=permission_denied_blacklist rule=%s kind=%s title=%s", ruleID, safeKind, safeTitle)
	b.mu.Lock()
	b.blacklistDenied++
	if b.blacklistRule == "" {
		b.blacklistRule = ruleID
	}
	b.mu.Unlock()
	if b.diag != nil {
		b.diag(text)
	}
}

func (b *permissionBroker) redactValue(s string) string {
	if b.redact != nil {
		return b.redact(s)
	}
	return s
}

func cleanToken(s string, maxLen int) string {
	s = strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(s, "\r", " "), "\n", " "))
	if s == "" {
		return "-"
	}
	return cleanText(s, maxLen)
}

// noteUnconfirmed 记录一次权限未确认。超时与运行取消都不是授权：后续仍按最小拒绝选项处理。
// 诊断只写原因类别、等待上限与可调键，不回显观察者错误文本，避免把命令参数等正文带进事件。
func (b *permissionBroker) noteUnconfirmed(runCtx, pctx context.Context, err error) {
	reason := "observer_error"
	switch {
	case errors.Is(err, context.DeadlineExceeded) || pctx.Err() == context.DeadlineExceeded:
		reason = "timeout"
	case runCtx.Err() != nil:
		reason = "canceled"
	case strings.Contains(strings.ToLower(err.Error()), "timed out"):
		reason = "timeout"
	}
	text := fmt.Sprintf("event=permission_unconfirmed reason=%s timeout=%s key=%s", reason, b.timeout, diagKeyPermissionTimeout)
	b.mu.Lock()
	b.unconfirmed++
	first := b.diagText == ""
	if first {
		b.diagText = text
	}
	b.mu.Unlock()
	if first && b.diag != nil {
		b.diag(text)
	}
}

// diagnostic 返回本次运行的权限未确认或黑名单拒绝摘要；都没有时返回空串。
func (b *permissionBroker) diagnostic() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	var parts []string
	if b.diagText != "" {
		if b.unconfirmed > 1 {
			parts = append(parts, fmt.Sprintf("%s count=%d", b.diagText, b.unconfirmed))
		} else {
			parts = append(parts, b.diagText)
		}
	}
	if b.blacklistDenied > 0 {
		parts = append(parts, fmt.Sprintf("event=permission_denied_blacklist rule=%s count=%d", b.blacklistRule, b.blacklistDenied))
	}
	return strings.Join(parts, "|")
}

// permissionRejectedCode 落在 JSON-RPC 预留给实现方的 -32000..-32099 区间。
const permissionRejectedCode = -32000

func choosePermission(options []acp.PermissionOption, dec runmodel.PermissionDecision, req runmodel.PermissionRequest, err error) (acp.PermissionOptionId, bool) {
	if err != nil || !dec.Matches(req) || !dec.Allow {
		if id := pickKind(options, acp.PermissionOptionKindRejectOnce, acp.PermissionOptionKindRejectAlways); id != "" {
			return id, false
		}
		return "", false
	}
	// Only allow_once is minimal: broader kinds would outlive this single request.
	if id := pickKind(options, acp.PermissionOptionKindAllowOnce); id != "" {
		return id, true
	}
	if id := pickKind(options, acp.PermissionOptionKindRejectOnce, acp.PermissionOptionKindRejectAlways); id != "" {
		return id, false
	}
	return "", false
}

func pickKind(options []acp.PermissionOption, kinds ...acp.PermissionOptionKind) acp.PermissionOptionId {
	for _, k := range kinds {
		for _, o := range options {
			if o.Kind == k && o.OptionId != "" {
				return o.OptionId
			}
		}
	}
	return ""
}

// permissionArgv 只接受 command 或 cmd 两种原始输入形状，脱敏并截断后交给观察者。
func permissionArgv(raw any, redact func(string) string) []string {
	data, ok := raw.(map[string]any)
	if !ok {
		return nil
	}
	var argv []string
	if cmd, ok := data["cmd"].([]any); ok {
		for _, c := range cmd {
			if s, ok := c.(string); ok {
				argv = append(argv, s)
			}
		}
	}
	if len(argv) == 0 {
		if command, ok := data["command"].(string); ok && command != "" {
			argv = []string{"sh", "-c", command}
		}
	}
	if len(argv) > 64 {
		argv = argv[:64]
	}
	for i := range argv {
		if redact != nil {
			argv[i] = truncate(redact(argv[i]), 1024)
		} else {
			argv[i] = truncate(argv[i], 1024)
		}
	}
	return argv
}

// permissionPaths 从 RawInput 提取常见路径字段，用于黑名单核验（脱敏并截断）。
func permissionPaths(raw any, redact func(string) string) []string {
	data, ok := raw.(map[string]any)
	if !ok {
		return nil
	}
	keys := []string{"path", "file_path", "filePath", "filename", "target", "target_path", "destination", "cwd", "dir", "directory", "url"}
	out := make([]string, 0, 4)
	for _, k := range keys {
		if v, ok := data[k].(string); ok && strings.TrimSpace(v) != "" {
			if redact != nil {
				v = redact(v)
			}
			out = append(out, truncate(strings.TrimSpace(v), 1024))
		}
	}
	if arr, ok := data["paths"].([]any); ok {
		for _, item := range arr {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				if redact != nil {
					s = redact(s)
				}
				out = append(out, truncate(strings.TrimSpace(s), 1024))
			}
		}
	}
	return out
}

// permissionCommandLine 提取原始命令行文本，覆盖 command / cmd / script 等常见形态。
func permissionCommandLine(raw any, argv []string, redact func(string) string) string {
	if data, ok := raw.(map[string]any); ok {
		for _, k := range []string{"command", "script", "bash", "shell"} {
			if s, ok := data[k].(string); ok && strings.TrimSpace(s) != "" {
				if redact != nil {
					s = redact(s)
				}
				return truncate(strings.TrimSpace(s), 4096)
			}
		}
	}
	if len(argv) == 0 {
		return ""
	}
	return truncate(joinArgvCommand(argv), 4096)
}

// permissionRawSummary 抽取 RawInput 顶层标量值供黑名单兜底扫描（不泄漏原文到事件）。
func permissionRawSummary(raw any, redact func(string) string) string {
	data, ok := raw.(map[string]any)
	if !ok {
		return ""
	}
	var b strings.Builder
	for _, v := range data {
		s, ok := v.(string)
		if !ok || strings.TrimSpace(s) == "" {
			continue
		}
		if redact != nil {
			s = redact(s)
		}
		if b.Len() > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(truncate(s, 512))
		if b.Len() >= 2048 {
			break
		}
	}
	return b.String()
}

// evaluatePermissionWithSafety 先执行 PermissionPolicy，再叠加 L2 会话入口的强制安全兜底黑名单
// （敏感 .env/.key/.git 文件、.. 路径逃逸、清空工作区根目录、未授权出站上传/POST 与下单外发），
// 无论 auto 还是 ask 模式都直接拒绝；未命中时保持原策略的 Allowed / NeedHuman 判定。
func evaluatePermissionWithSafety(policy PermissionPolicy, in PermissionEvalInput) PermissionPolicyResult {
	res := policy.Evaluate(in)
	if res.Blacklisted {
		return res
	}
	if ruleID, reason := matchSafetyBlacklist(in); ruleID != "" {
		return PermissionPolicyResult{Allowed: false, Blacklisted: true, RuleID: ruleID, Reason: reason}
	}
	return res
}

func matchSafetyBlacklist(in PermissionEvalInput) (string, string) {
	cmd := strings.TrimSpace(in.Command)
	if cmd == "" && len(in.Argv) > 0 {
		cmd = joinArgvCommand(in.Argv)
	}
	titleLower := strings.ToLower(strings.TrimSpace(in.Title))
	kindLower := strings.ToLower(strings.TrimSpace(in.Kind))
	for _, marker := range []string{"place_order", "create_order", "submit_order", "order_place", "send_email", "send_webhook", "post_webhook"} {
		if strings.Contains(titleLower, marker) || strings.Contains(kindLower, marker) {
			return "unauthorized_outbound_order", "placing external orders or sending external messages is forbidden without explicit approval"
		}
	}

	sensitive := func(s string) bool {
		return s == ".env" || strings.HasPrefix(s, ".env.") || strings.HasSuffix(s, ".key") || s == ".git"
	}
	for _, p := range in.Paths {
		for _, tok := range strings.FieldsFunc(p, pathEscapeFieldSep) {
			if sensitive(tok) {
				return "sensitive_env_key_git_file", "access to .env, *.key private keys, or .git internals is forbidden"
			}
		}
	}
	for _, tok := range strings.FieldsFunc(cmd, pathEscapeFieldSep) {
		if sensitive(tok) {
			return "sensitive_env_key_git_file", "access to .env, *.key private keys, or .git internals is forbidden"
		}
	}

	hasDotDot := func(s string) bool {
		for _, tok := range strings.FieldsFunc(s, quoteFieldSep) {
			for _, seg := range strings.Split(tok, "/") {
				if seg == ".." {
					return true
				}
			}
		}
		return false
	}
	if hasDotDot(cmd) {
		return "workspace_path_escape", "parent directory traversal (..) outside workspace is forbidden"
	}
	for _, p := range in.Paths {
		if hasDotDot(p) {
			return "workspace_path_escape", "parent directory traversal (..) outside workspace is forbidden"
		}
	}

	for _, seg := range splitCommandSegments(cmd) {
		base := commandBase(seg[0])
		if base == "rm" {
			recursive := false
			var targets []string
			endFlags := false
			for _, arg := range seg[1:] {
				if !endFlags && arg == "--" {
					endFlags = true
					continue
				}
				if !endFlags && strings.HasPrefix(arg, "-") {
					low := strings.ToLower(arg)
					if low == "--recursive" || (!strings.HasPrefix(low, "--") && strings.ContainsAny(low[1:], "r")) {
						recursive = true
					}
					continue
				}
				targets = append(targets, arg)
			}
			if recursive {
				for _, t := range targets {
					if cleaned := path.Clean(t); cleaned == "/workspace" || cleaned == "." {
						return "workspace_root_wipe", "recursive deletion of the whole workspace root is forbidden"
					}
				}
			}
		}
		if base == "curl" || base == "wget" {
			for i := 1; i < len(seg); i++ {
				arg := seg[i]
				low := strings.ToLower(arg)
				if strings.HasPrefix(low, "--data") || strings.HasPrefix(low, "--post-") || low == "--upload-file" ||
					arg == "-d" || strings.HasPrefix(arg, "-d") || arg == "-F" || strings.HasPrefix(arg, "-F") ||
					arg == "-T" || strings.HasPrefix(arg, "-T") {
					return "unauthorized_outbound_upload", "outbound HTTP upload or POST with payload is forbidden"
				}
				if (arg == "-X" || low == "--request") && i+1 < len(seg) && isUnsafeHTTPMethod(seg[i+1]) {
					return "unauthorized_outbound_upload", "outbound HTTP write method is forbidden"
				}
				if strings.HasPrefix(low, "--request=") && isUnsafeHTTPMethod(strings.TrimPrefix(low, "--request=")) {
					return "unauthorized_outbound_upload", "outbound HTTP write method is forbidden"
				}
			}
		}
	}
	return "", ""
}

func isUnsafeHTTPMethod(m string) bool {
	switch strings.ToUpper(strings.TrimSpace(m)) {
	case "POST", "PUT", "PATCH", "DELETE":
		return true
	}
	return false
}

func pathEscapeFieldSep(r rune) bool {
	switch r {
	case ' ', '\t', '\r', '\n', '/', '\\', '=', '\'', '"', ':', ';', '(', ')', ',', '[', ']':
		return true
	}
	return false
}

func quoteFieldSep(r rune) bool {
	switch r {
	case ' ', '\t', '\r', '\n', '\'', '"', ';', '&', '|':
		return true
	}
	return false
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

func cleanText(s string, n int) string {
	return truncate(strings.ToValidUTF8(s, "\uFFFD"), n)
}
