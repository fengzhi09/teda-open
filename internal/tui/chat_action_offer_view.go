package tui

import (
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"unicode"

	"teda/internal/uiprotocol"
)

var (
	reActionSensitiveKV      = regexp.MustCompile(`(?i)\b(password|passwd|pwd|secret|token|access_token|refresh_token|id_token|api_key|apikey|client_secret|private_key|cookie|session_id|sid|authorization)\s*[:=]\s*[^\s&;,，；）)\]]+`)
	reActionBearer           = regexp.MustCompile(`(?i)\b(bearer|basic)\s+[A-Za-z0-9._~+/=-]{6,}`)
	reActionKnownSecret      = regexp.MustCompile(`\b(sk-[A-Za-z0-9_-]{8,}|ghp_[A-Za-z0-9]{12,}|gho_[A-Za-z0-9]{12,}|xox[baprs]-[A-Za-z0-9-]{10,}|AKIA[0-9A-Z]{16})\b`)
	reActionCorruptURLEncode = regexp.MustCompile(`(?i)https?://[^\s]*(?:%29%EF%BC%|%EF%BC%[89A-F][0-9A-F]|%E[4-9A-F]%[89AB][0-9A-F]%[89AB][0-9A-F])`)
	actionSensitiveQueryKeys = map[string]struct{}{
		"password": {}, "passwd": {}, "pwd": {}, "secret": {},
		"token": {}, "access_token": {}, "refresh_token": {}, "id_token": {},
		"api_key": {}, "apikey": {}, "auth": {}, "authorization": {},
		"session": {}, "session_id": {}, "sid": {}, "cookie": {},
		"credential": {}, "credentials": {}, "private_key": {}, "client_secret": {},
	}
)

func actionProposalStatusLabel(status string) string {
	switch strings.TrimSpace(status) {
	case "pending":
		return "待审批"
	case "approved":
		return "已批准"
	case "rejected":
		return "已拒绝（未执行）"
	case "executed":
		return "已执行"
	case "expired":
		return "已过期"
	case "stopped":
		return "已停止"
	case "failed":
		return "执行失败"
	case "unknown", "reconcile_required":
		return "结果待核对"
	default:
		return SafeText(firstNonEmpty(status, "未知状态"))
	}
}

func actionEffectStatusLabel(status string) string {
	switch strings.TrimSpace(status) {
	case "succeeded":
		return "已成功"
	case "failed":
		return "执行失败"
	case "unknown", "uncertain":
		return "结果待核对"
	case "cancelled", "stopped":
		return "已停止"
	case "no_op":
		return "无变化"
	default:
		return SafeText(firstNonEmpty(status, "已记录"))
	}
}

func actionGoalStatusLabel(status string) string {
	switch strings.TrimSpace(status) {
	case "active":
		return "进行中"
	case "paused":
		return "已暂停"
	case "completed":
		return "已完成"
	case "cancelled":
		return "已取消"
	default:
		return SafeText(firstNonEmpty(status, "未知"))
	}
}

func sanitizeActionDisplayURL(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return "[已脱敏目标地址]"
		}
	}
	u, err := url.Parse(s)
	if err != nil || u == nil || u.Host == "" {
		return "[已脱敏目标地址]"
	}
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	if scheme != "http" && scheme != "https" {
		return "[已屏蔽非安全地址]"
	}
	u.Scheme = scheme
	u.User = nil
	u.Fragment = ""
	u.RawFragment = ""
	if u.RawQuery != "" {
		q := u.Query()
		keys := make([]string, 0, len(q))
		for k := range q {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			if _, sensitive := actionSensitiveQueryKeys[strings.ToLower(strings.TrimSpace(k))]; sensitive {
				parts = append(parts, url.QueryEscape(k)+"=REDACTED")
				continue
			}
			for _, v := range q[k] {
				if reActionKnownSecret.MatchString(v) {
					parts = append(parts, url.QueryEscape(k)+"=REDACTED")
				} else {
					parts = append(parts, url.QueryEscape(k)+"="+url.QueryEscape(v))
				}
			}
		}
		u.RawQuery = strings.Join(parts, "&")
	}
	return u.String()
}

// sanitizeActionDisplayText 清理展示文本中的敏感凭据与内联 URL，
// 提取 URL 时严格在空白、半角括号/分号或任意非 ASCII 中文字符前截断，绝不把 URL 后的中文转码成参数。
func sanitizeActionDisplayText(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	s = replaceInlineASCIIURLs(s, sanitizeActionDisplayURL)
	s = reActionBearer.ReplaceAllString(s, "$1 [REDACTED]")
	s = reActionSensitiveKV.ReplaceAllString(s, "$1=[REDACTED]")
	s = reActionKnownSecret.ReplaceAllString(s, "[REDACTED_SECRET]")
	return SafeText(s)
}

func replaceInlineASCIIURLs(s string, fn func(string) string) string {
	var b strings.Builder
	b.Grow(len(s))
	i := 0
	for i < len(s) {
		rest := s[i:]
		low := strings.ToLower(rest)
		if strings.HasPrefix(low, "http://") || strings.HasPrefix(low, "https://") {
			j := i
			for j < len(s) {
				ch := s[j]
				if ch <= 0x20 || ch >= 0x7f {
					break
				}
				switch ch {
				case ')', ']', '>', '"', '\'', ',', ';':
					goto doneURL
				}
				j++
			}
		doneURL:
			b.WriteString(fn(s[i:j]))
			i = j
			continue
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String()
}

func hasPercentEncodedURLCorruption(raw string) bool {
	return reActionCorruptURLEncode.MatchString(raw)
}

func extractSanitizedNavigateURL(paramsSummary, actionSummary, rawParamURL string) string {
	for _, src := range []string{paramsSummary, actionSummary} {
		s := strings.TrimSpace(src)
		low := strings.ToLower(s)
		if idx := strings.Index(low, "navigate(url="); idx >= 0 {
			rest := s[idx+len("navigate(url="):]
			if end := strings.IndexByte(rest, ')'); end >= 0 {
				rest = rest[:end]
			}
			if cleaned := sanitizeActionDisplayURL(rest); cleaned != "" {
				return cleaned
			}
		}
	}
	if strings.TrimSpace(rawParamURL) != "" {
		return sanitizeActionDisplayURL(rawParamURL)
	}
	return ""
}

func formatActionValidatedTarget(targetLabel string, target uiprotocol.InteractionTargetRef) string {
	if lbl := strings.TrimSpace(targetLabel); lbl != "" && !hasPercentEncodedURLCorruption(lbl) {
		return sanitizeActionDisplayText(lbl)
	}
	switch strings.TrimSpace(target.Kind) {
	case uiprotocol.InteractionTargetSite:
		if u := strings.TrimSpace(target.URL); u != "" {
			return sanitizeActionDisplayURL(u)
		}
		if o := strings.TrimSpace(target.SiteOrigin); o != "" {
			return sanitizeActionDisplayURL(o)
		}
	case uiprotocol.InteractionTargetWindow:
		if strings.TrimSpace(target.WindowID) != "" {
			return SafeText(fmt.Sprintf("窗口 %s / %s", target.AppID, target.WindowID))
		}
		return SafeText(fmt.Sprintf("应用 %s（未绑定精确窗口，绝不猜测窗口）", firstNonEmpty(target.AppID, "未指定")))
	}
	return ""
}

func formatActionParamsForDisplay(action, paramsSummary, actionSummary string, params uiprotocol.InteractionActionParams) string {
	switch strings.TrimSpace(action) {
	case uiprotocol.InteractionActionNavigate:
		if dest := extractSanitizedNavigateURL(paramsSummary, actionSummary, params.URL); dest != "" {
			return "目标地址 " + dest
		}
		return ""
	case uiprotocol.InteractionActionInput:
		// 严禁输出 Params.Text 明文，仅保留后台脱敏后的摘要。
		return sanitizeActionDisplayText(paramsSummary)
	default:
		return sanitizeActionDisplayText(paramsSummary)
	}
}

func formatActionEffectSummary(
	action string,
	target uiprotocol.InteractionTargetRef,
	preview uiprotocol.InteractionImpactPreview,
	paramsSummary string,
	rawNavigateURL string,
	expectedSummary string,
) string {
	rawSummary := strings.TrimSpace(preview.Summary)
	cleanTarget := formatActionValidatedTarget(preview.TargetLabel, target)
	cleanExpected := sanitizeActionDisplayText(expectedSummary)
	cleanControl := sanitizeActionDisplayText(preview.ControlLabel)
	act := strings.TrimSpace(action)

	if act == uiprotocol.InteractionActionNavigate || rawSummary == "" || hasPercentEncodedURLCorruption(rawSummary) {
		var actionDesc string
		switch act {
		case uiprotocol.InteractionActionNavigate:
			if dest := extractSanitizedNavigateURL(paramsSummary, preview.ActionSummary, rawNavigateURL); dest != "" {
				actionDesc = "站内跳转至 " + dest
			} else {
				actionDesc = "站内跳转"
			}
		case uiprotocol.InteractionActionRead:
			if cleanControl != "" {
				actionDesc = "只读读取控件「" + cleanControl + "」"
			} else {
				actionDesc = "只读读取内容"
			}
		case uiprotocol.InteractionActionClick:
			if cleanControl != "" {
				actionDesc = "点击控件「" + cleanControl + "」"
			} else {
				actionDesc = "点击目标控件"
			}
		case uiprotocol.InteractionActionInput:
			if inp := sanitizeActionDisplayText(preview.InputPreview); inp != "" {
				actionDesc = inp
			} else {
				actionDesc = "定向输入非敏感文本"
			}
		case uiprotocol.InteractionActionScreenshot:
			actionDesc = "截取受控画面"
		case uiprotocol.InteractionActionVerify:
			actionDesc = "核验目标状态"
		default:
			actionDesc = actionKindLabel(act)
		}
		var parts []string
		if cleanTarget != "" {
			parts = append(parts, fmt.Sprintf("将在 %s 上执行%s", cleanTarget, actionDesc))
		} else if actionDesc != "" {
			parts = append(parts, "将执行"+actionDesc)
		}
		if cleanExpected != "" {
			parts = append(parts, "预期："+cleanExpected)
		}
		if len(parts) > 0 {
			return strings.Join(parts, "；")
		}
		return "待执行核对"
	}
	return sanitizeActionDisplayText(rawSummary)
}

// humanizeActionOfferText 将后台前置条件或阻断说明中的内部协议/字段词转为自然中文，
// 保持原有安全语义不变，不要求命令行或额外 Agent。
func humanizeActionOfferText(raw string) string {
	s := sanitizeActionDisplayText(raw)
	if s == "" {
		return ""
	}
	replacer := strings.NewReplacer(
		"依据 goal_draft ", "按目标草稿",
		"依 goal_draft ", "按目标草稿",
		"依据 goal_draft", "按目标草稿",
		"依 goal_draft", "按目标草稿",
		"goal_draft", "目标草稿",
		"ui.board.apply", "目标看板服务",
		"ui.interaction.propose", "动作提案服务",
		"Topic+Goal", "议题与目标",
		"的 interact 有效授权", "的受控交互授权",
		"的 observe 有效授权", "的观测只读授权",
		"的 screenshot 有效授权", "的受控截图授权",
	)
	return replacer.Replace(s)
}

func normalizeActionTextForDedup(s string) string {
	s = strings.TrimSpace(s)
	s = strings.TrimRight(s, "。！!；;")
	s = strings.ReplaceAll(s, "需先", "请先")
	s = strings.ReplaceAll(s, " ", "")
	return s
}

// chatActionBoardHeader 为未加载看板快照时从主对话直接进入受控工具/授权/审批界面的顶栏提供精确接口：
// 隐藏未经加载的“议题0 目标0”等计数，且绝不触发额外 ui.board.get 或触碰其他工程。
// 后续单元可在 internal/tui/board_view.go 的 boardHeader() 开头接入：
//
//	if head, ok := m.chatActionBoardHeader(); ok { return head }
func (m *model) chatActionBoardHeader() (string, bool) {
	b := &m.board
	if b.screen != boardScreenInteraction || b.loaded {
		return "", false
	}
	ws := firstNonEmpty(SafeText(b.data.WorkspaceLabel), SafeText(m.boardCaps().WorkspaceLabel), "当前工作区")
	head := "TEDA 受控工具"
	if m.wide() {
		head = "TEDA 受控工具 · " + ws
	}
	if b.interaction.loading {
		head += " · 查询中"
	} else if b.interaction.busy {
		head += " · 处理中"
	}
	return head, true
}

func actionOfferReadinessLabel(readiness string) string {
	switch strings.TrimSpace(readiness) {
	case uiprotocol.ChatActionOfferReady:
		return "就绪（待确认提交提案）"
	case uiprotocol.ChatActionOfferNeedsGoal:
		return "空工程（需先建立持久目标）"
	case uiprotocol.ChatActionOfferNeedsGoalSelect:
		return "待选目标（多个活动目标）"
	case uiprotocol.ChatActionOfferNeedsGrant:
		return "缺少授权范围"
	case uiprotocol.ChatActionOfferNeedsClarification:
		return "待澄清对象（不猜测窗口）"
	case uiprotocol.ChatActionOfferDriverUnavailable:
		return "驱动不可用"
	case uiprotocol.ChatActionOfferBlocked:
		return "已阻止（安全或只读限制）"
	case uiprotocol.ChatActionOfferStale:
		return "已失效（修订或权限已变化）"
	default:
		return SafeText(firstNonEmpty(readiness, "待核验"))
	}
}

func actionKindLabel(action string) string {
	switch strings.TrimSpace(action) {
	case uiprotocol.InteractionActionRead:
		return "读取内容 (read)"
	case uiprotocol.InteractionActionScreenshot:
		return "截取画面 (screenshot)"
	case uiprotocol.InteractionActionClick:
		return "点击控件 (click)"
	case uiprotocol.InteractionActionInput:
		return "定向非敏感输入 (input)"
	case uiprotocol.InteractionActionNavigate:
		return "站内跳转 (navigate)"
	case uiprotocol.InteractionActionVerify:
		return "核验状态 (verify)"
	default:
		return SafeText(action)
	}
}

func actionScopeLabel(scope string) string {
	switch strings.TrimSpace(scope) {
	case uiprotocol.InteractionScopeObserve:
		return "观测只读 (observe)"
	case uiprotocol.InteractionScopeScreenshot:
		return "受控截图 (screenshot)"
	case uiprotocol.InteractionScopeInteract:
		return "受控交互 (interact)"
	default:
		return SafeText(scope)
	}
}

// chatActionOfferLines 生成主对话内就地展示的受控动作提议、空工程草稿、多目标选择与提案回执摘要。
// 严格遵循脱敏原则：绝不渲染 Params.Text 明文、凭据或宿主磁盘路径。
func (m *model) chatActionOfferLines(width int) []string {
	a := &m.chat.action
	if a.offer == nil && a.phase == chatActionIdle && a.lastProposal == nil && a.lastReceipt == nil {
		return nil
	}

	var lines []string
	add := func(s string) {
		if strings.TrimSpace(s) == "" {
			return
		}
		lines = append(lines, wrap(SafeText(s), width)...)
	}

	// 0. 宿主 L3 MCP 工具发现、授权作用域与脱敏回执摘要（仅脱敏只读视图，不含凭据或原始证据）
	if mcpHost := m.actionOfferMCPHost(); mcpHost != nil {
		if brief := mcpHost.CurrentActionMCPBrief(); strings.TrimSpace(brief.Brief) != "" {
			add("── 受控动作 MCP 发现与能力状态 ──")
			for _, bl := range strings.Split(brief.Brief, "\n") {
				if trimmed := strings.TrimSpace(bl); trimmed != "" {
					add(sanitizeActionDisplayText(trimmed))
				}
			}
		}
	}

	// 1. 最近已提交提案与执行回执摘要
	if a.lastProposal != nil {
		p := a.lastProposal
		add("── 受控动作提案与核查状态 ──")
		add(fmt.Sprintf("提案：%s · 状态：%s · 动作：%s",
			p.ProposalID, actionProposalStatusLabel(p.Status), actionKindLabel(p.Action)))
		if targetText := formatActionValidatedTarget(p.ImpactPreview.TargetLabel, p.Target); targetText != "" {
			add("对象：" + targetText)
		}
		if effectText := formatActionEffectSummary(p.Action, p.Target, p.ImpactPreview, p.ParamsSummary, "", p.Expected.Summary); effectText != "" {
			add("效果：" + effectText)
		}
		if a.lastReceipt != nil {
			r := a.lastReceipt
			add(fmt.Sprintf("回执：%s · 效果：%s · 摘要：%s",
				r.ReceiptID, actionEffectStatusLabel(r.EffectStatus), firstNonEmpty(sanitizeActionDisplayText(r.Summary), "已记录")))
			if r.NeedsReconcile {
				add("待核对：该动作结果尚未确认，绝不重放；回复“打开工具终端”按 c 只读核对。")
			} else if len(r.AfterEvidence) > 0 || len(r.BeforeEvidence) > 0 {
				add("证据：已采集私有证据（不含本机路径）；回复“查看动作证据”只读查看，或回复“打开工具终端”管理或撤销授权。")
			}
		} else if p.Status == "pending" {
			add("下一步：提案仅落盘为待审批，绝未自动批准或执行；直接回复“打开动作审批”进入单次核查（y 批准 / n 拒绝 / Esc 取消）。")
		} else if p.Status == "rejected" {
			add("说明：该动作提案已拒绝且未执行；如需调整请直接输入新需求，或回复“打开工具终端”查看记录。")
		} else {
			add("下一步：回复“打开工具终端”查看完整提案、回执与授权状态。")
		}
	}

	// 2. 进行中或回执待核对状态
	switch a.phase {
	case chatActionCreatingGoal:
		if len(lines) > 0 {
			lines = append(lines, "")
		}
		add(fmt.Sprintf("正在：通过当前工程正式服务建立持久议题与目标（命令 %s）…", a.opCmdID))
	case chatActionGoalUncertain:
		if len(lines) > 0 {
			lines = append(lines, "")
		}
		add(fmt.Sprintf("待核对：建立持久目标命令（%s）回执未确认（后台可能已创建），绝未自动重发；请按 Ctrl+R 只读核对。", a.opCmdID))
	case chatActionProposing:
		if len(lines) > 0 {
			lines = append(lines, "")
		}
		add(fmt.Sprintf("正在：复核修订并提交受控动作提案（命令 %s，仅创建待审提案）…", a.opCmdID))
	case chatActionProposeUncertain:
		if len(lines) > 0 {
			lines = append(lines, "")
		}
		add(fmt.Sprintf("待核对：动作提案命令（%s）回执丢失且结果未确认，绝未重发；请按 Ctrl+R 只读核对。", a.opCmdID))
	case chatActionReconciling:
		if len(lines) > 0 {
			lines = append(lines, "")
		}
		add("正在：向正式服务只读核对上次命令的真实状态（绝不重发）…")
	case chatActionResolvingService:
		if len(lines) > 0 {
			lines = append(lines, "")
		}
		add("正在：核验当前工程正式后台实例…")
	}

	// 3. 当前受控动作提议卡片
	if o := a.offer; o != nil {
		if len(lines) > 0 {
			lines = append(lines, "")
		}
		add("── 受控动作提议 · " + actionOfferReadinessLabel(o.Readiness) + " ──")
		if strings.TrimSpace(o.Requirement) != "" {
			add("需求：" + sanitizeActionDisplayText(o.Requirement))
		}

		// 动作（绝不输出 Params.Text 原文，只用脱敏摘要与已校验目标地址）
		actText := actionKindLabel(o.Action)
		if paramText := formatActionParamsForDisplay(o.Action, o.ParamsSummary, o.ImpactPreview.ActionSummary, o.Params); paramText != "" {
			actText += " · " + paramText
		}
		add("动作：" + actText)
		if strings.TrimSpace(o.ImpactPreview.InputPreview) != "" {
			add("输入摘要：" + sanitizeActionDisplayText(o.ImpactPreview.InputPreview))
		}

		// 对象
		targetText := formatActionValidatedTarget(o.ImpactPreview.TargetLabel, o.Target)
		if strings.TrimSpace(o.ImpactPreview.ControlLabel) != "" {
			targetText += " · 控件：" + sanitizeActionDisplayText(o.ImpactPreview.ControlLabel)
		}
		add("对象：" + targetText)

		// 效果与影响（安全脱敏，展示自然中文与已校验目标，绝不将中文转码为 URL 参数）
		effectText := formatActionEffectSummary(o.Action, o.Target, o.ImpactPreview, o.ParamsSummary, o.Params.URL, o.Expected.Summary)
		add("效果：" + effectText)
		if strings.TrimSpace(o.ImpactPreview.IrreversibleNote) != "" {
			add("影响说明：" + sanitizeActionDisplayText(o.ImpactPreview.IrreversibleNote))
		}

		// 权限与驱动
		permParts := []string{"所需权限：" + actionScopeLabel(o.RequiredScope)}
		if o.DriverID != "" {
			permParts = append(permParts, fmt.Sprintf("驱动：%s (%s)", o.DriverID, firstNonEmpty(o.DriverVersion, "-")))
		} else {
			permParts = append(permParts, "驱动：当前不可用")
		}
		if o.MatchedGrantID != "" {
			permParts = append(permParts, "已匹配有效授权")
		} else if o.GrantHint != nil {
			hintDesc := "尚缺授权"
			if len(o.GrantHint.AllowedTargets) > 0 {
				r := o.GrantHint.AllowedTargets[0]
				if r.Kind == uiprotocol.InteractionTargetSite && r.SiteOrigin != "" {
					hintDesc = fmt.Sprintf("需授予站点范围 %s%s", sanitizeActionDisplayURL(r.SiteOrigin), firstNonEmpty(r.PathPrefix, "/"))
				}
			} else if o.GrantHint.NeedsWindowBinding {
				hintDesc = "需从受信候选显式绑定精确原生窗口并授予范围"
			}
			permParts = append(permParts, hintDesc)
		}
		add("权限：" + strings.Join(permParts, "；"))

		// 核对条件（预期结果 + 实时前置核验项）
		expectedText := sanitizeActionDisplayText(o.Expected.Summary)
		if len(o.Expected.Assertions) > 0 {
			expectedText += fmt.Sprintf("（含 %d 项结构化核验断言）", len(o.Expected.Assertions))
		}
		if expectedText != "" {
			add("核对条件：" + expectedText)
		}
		failedPreNorms := make(map[string]bool, len(o.Preconditions))
		for _, pre := range o.Preconditions {
			mark := "✓"
			summary := humanizeActionOfferText(pre.Summary)
			if !pre.Passed {
				mark = "✗"
				failedPreNorms[normalizeActionTextForDedup(summary)] = true
			}
			add(fmt.Sprintf("  %s %s", mark, summary))
		}

		// 空工程目标起草展示（自然中文，不出现内部术语，不要求命令行/容器/额外配置）
		if o.Readiness == uiprotocol.ChatActionOfferNeedsGoal && o.GoalDraft != nil {
			gd := o.GoalDraft
			add("持久目标草稿：议题「" + sanitizeActionDisplayText(gd.TopicTitle) + "」→ 目标「" + sanitizeActionDisplayText(gd.Draft.Title) + "」（无需绑定编程或客服套件，也不需要命令行、容器或额外配置）")
		}

		// 多目标候选编号列表（零手填内部 ID）
		if o.Readiness == uiprotocol.ChatActionOfferNeedsGoalSelect && len(o.GoalCandidates) > 0 {
			add("可选活动目标（按编号选择，严禁跨目标借用授权）：")
			for i, cand := range o.GoalCandidates {
				add(fmt.Sprintf("  %d. %s（修订 r%d · %s）", i+1, sanitizeActionDisplayText(cand.Title), cand.GoalRevision, actionGoalStatusLabel(cand.Status)))
			}
		}

		if reason := humanizeActionOfferText(o.BlockReason); reason != "" && o.Readiness != uiprotocol.ChatActionOfferReady {
			if !failedPreNorms[normalizeActionTextForDedup(reason)] {
				add("说明：" + reason)
			}
		}

		add("安全边界：确认仅提交待审提案，绝不自动授权、自动批准或直接执行；队列、粘贴与历史记录不会自动生效。")

		// 分状态行动指引（直接在当前对话回复即可，不要求命令行或额外助手，避免重复提示）
		switch o.Readiness {
		case uiprotocol.ChatActionOfferReady:
			add("下一步：直接回复“提交动作提案”创建待审提案并进入单次审批；或直接输入补充说明修改需求，回复“打开工具终端”管理授权。")
		case uiprotocol.ChatActionOfferNeedsGoal:
			add("下一步：直接回复“建立持久目标”即可在当前对话创建持久议题与目标，建好后自动继续核验权限与提案。")
		case uiprotocol.ChatActionOfferNeedsGoalSelect:
			add("下一步：直接回复“选择目标 1”（按上方编号）选定目标后自动重新核验权限。")
		case uiprotocol.ChatActionOfferNeedsGrant:
			add("下一步：直接回复“打开工具授权”按首屏预填授予最小范围权限（Esc 返回后自动复核）；或回复“打开工具终端”查看与撤销授权。")
		case uiprotocol.ChatActionOfferNeedsClarification:
			add("下一步：请直接输入自然语言澄清具体对象或窗口（绝不猜窗口），或回复“打开工具终端”核对受信窗口候选。")
		case uiprotocol.ChatActionOfferDriverUnavailable:
			add("下一步：回复“打开工具终端”查看驱动状态，驱动就绪后按 Ctrl+R 重新核验。")
		case uiprotocol.ChatActionOfferBlocked:
			add("下一步：该操作不符合安全边界或当前工作区为只读状态，不可提交；请调整目标后继续对话。")
		case uiprotocol.ChatActionOfferStale:
			add("下一步：依赖修订或授权已变化，旧提议不可复用；按 Ctrl+R 核实最新状态，或直接输入新需求重新生成提议。")
		}
	}

	return lines
}
