package tui

import (
	"fmt"
	"regexp"
	"strings"

	"teda/internal/uiprotocol"
)

var (
	usageSecretTokenRe = regexp.MustCompile(`(?i)\b(sk-[a-z0-9_\-]{6,}|gh[pousr]_[a-z0-9]{6,}|github_pat_[a-z0-9_]{6,}|glpat-[a-z0-9_\-]{6,}|akia[0-9a-z]{8,}|xox[baprs]-[a-z0-9\-]{6,})\b`)
	usageAuthHeaderRe  = regexp.MustCompile(`(?i)\b(bearer|basic)\s+[a-z0-9._\-+/=]{4,}`)
	usageKeyValueRe    = regexp.MustCompile(`(?i)\b(api[_-]?key|access[_-]?token|refresh[_-]?token|auth[_-]?token|token|secret|password|passwd|private[_-]?key|authorization)\s*[:=]\s*[^\s,;，；]+`)
	usageURLCredsRe    = regexp.MustCompile(`(?i)https?://[^\s/]+:[^\s/@]+@[^\s]+`)
	usageUnixPathRe    = regexp.MustCompile(`(?:/(?:Users|home|root|etc|var|tmp|private|opt)/[^\s,;，；)）]+)`)
	usageWinPathRe     = regexp.MustCompile(`(?i)\b[a-z]:\\[^\s,;，；)）]+`)
)

// goalUsageDisplayLines 简短展示 TaskDetailOut.Usage：
// 区分本任务与目标累计、分币种列示（不换汇）、显式标注数据不全与非账单参考口径、
// 区分真实/请求/计价参照模型，不制造零值或未知数字，并排除敏感信息与路径。
// 若 u == nil，返回 nil，不影响任务展示。
func goalUsageDisplayLines(u *uiprotocol.TaskUsageOut) []string {
	if u == nil {
		return nil
	}

	taskIncomplete := usageTaskIncomplete(u)
	hasCurrencies := len(u.ByCurrency) > 0
	hasGoal := u.Goal != nil && (u.Goal.Status != uiprotocol.TaskUsageStatusEmpty || len(u.Goal.ByCurrency) > 0 || u.Goal.TaskCount > 0)
	modelText := formatUsageModels(u.Attempts)
	ctxText := formatUsageContext(u.Context)

	// 完全空记录：简短提示无记录，不制造任何数字。
	if u.Status == uiprotocol.TaskUsageStatusEmpty && !hasCurrencies && !hasGoal && modelText == "" && ctxText == "" {
		return []string{"参考用量（非账单）：尚无用量记录"}
	}

	header := "参考用量（非账单"
	if taskIncomplete {
		header += " · 数据不全"
	}
	header += "）："

	var mainParts []string

	// 1. 本任务累计
	taskSummary := formatUsageBucketSummary(u.ByCurrency, u.Status, u.UnknownPhases, u.AttemptsOmitted, u.UnknownReasons, "本任务")
	if taskSummary != "" {
		mainParts = append(mainParts, taskSummary)
	}

	// 2. 目标累计：单任务且与本任务一致时同行合并；多任务或有差异时单列一行，保持主视图精简清晰。
	var goalLine string
	if u.Goal != nil {
		g := u.Goal
		if g.TaskCount == 1 && g.TasksOmitted == 0 && !usageGoalDiffersFromTask(u, g) {
			mainParts = append(mainParts, "目标累计（1 任务，同本任务）")
		} else {
			goalLine = formatUsageGoalLine(g)
		}
	}

	// 3. 模型三口径（真实 / 请求 / 计价参照）
	if modelText != "" {
		mainParts = append(mainParts, modelText)
	}

	// 4. 非计费上下文窗口占用（绝不计入消耗或参考金额）
	if ctxText != "" {
		mainParts = append(mainParts, ctxText)
	}

	if len(mainParts) == 0 {
		mainParts = append(mainParts, "本任务用量与参考金额未知")
	}

	lines := []string{header + strings.Join(mainParts, " · ")}
	if goalLine != "" {
		lines = append(lines, goalLine)
	}
	return lines
}

func usageTaskIncomplete(u *uiprotocol.TaskUsageOut) bool {
	if u == nil {
		return false
	}
	if u.Status == uiprotocol.TaskUsageStatusPartial || u.Status == uiprotocol.TaskUsageStatusUnknown {
		return true
	}
	if u.UnknownPhases > 0 || u.AttemptsOmitted > 0 {
		return true
	}
	return usageAnyCurrencyIncomplete(u.ByCurrency)
}

func usageGoalIncomplete(g *uiprotocol.TaskGoalUsageOut) bool {
	if g == nil {
		return false
	}
	if g.Status == uiprotocol.TaskUsageStatusPartial || g.Status == uiprotocol.TaskUsageStatusUnknown {
		return true
	}
	if g.UnknownPhases > 0 || g.TasksOmitted > 0 {
		return true
	}
	return usageAnyCurrencyIncomplete(g.ByCurrency)
}

func usageAnyCurrencyIncomplete(items []uiprotocol.TaskUsageCurrencyOut) bool {
	for _, c := range items {
		if !c.Complete || c.UnknownAttempts > 0 || c.KnownAttempts == 0 {
			return true
		}
	}
	return false
}

func formatUsageBucketSummary(
	currencies []uiprotocol.TaskUsageCurrencyOut,
	status string,
	unknownPhases int,
	omitted int,
	reasons []string,
	prefix string,
) string {
	var curParts []string
	anyKnown := false
	for _, c := range currencies {
		part, known := formatUsageCurrencyEntry(c)
		if part != "" {
			curParts = append(curParts, part)
		}
		if known {
			anyKnown = true
		}
	}

	var gapNotes []string
	if unknownPhases > 0 {
		gapNotes = append(gapNotes, fmt.Sprintf("缺 %d 阶段", unknownPhases))
	}
	if omitted > 0 {
		gapNotes = append(gapNotes, fmt.Sprintf("另有 %d 项未展开", omitted))
	}
	if reason := firstSanitizedUsageReason(reasons, currencies); reason != "" && (!anyKnown || status == uiprotocol.TaskUsageStatusUnknown) {
		gapNotes = append(gapNotes, reason)
	}

	if len(curParts) > 0 && anyKnown {
		text := prefix + " " + strings.Join(curParts, "；")
		if len(gapNotes) > 0 {
			text += "（仅含已知部分：" + strings.Join(gapNotes, "，") + "）"
		}
		return text
	}

	if status == uiprotocol.TaskUsageStatusEmpty && len(curParts) == 0 {
		return prefix + "尚无用量记录"
	}

	// 全部未知或无任何已知金额：绝不造零，明确写出未知及原因。
	text := prefix + "用量与参考金额未知"
	if len(curParts) > 0 {
		text = prefix + " " + strings.Join(curParts, "；")
	}
	if len(gapNotes) > 0 {
		text += "（" + strings.Join(gapNotes, "；") + "）"
	}
	return text
}

func formatUsageGoalLine(g *uiprotocol.TaskGoalUsageOut) string {
	if g == nil {
		return ""
	}
	incomplete := usageGoalIncomplete(g)
	var meta []string
	if g.TaskCount > 0 {
		meta = append(meta, fmt.Sprintf("%d 任务", g.TaskCount))
	}
	if g.TasksOmitted > 0 {
		meta = append(meta, fmt.Sprintf("另有 %d 项未计", g.TasksOmitted))
	}
	if incomplete {
		meta = append(meta, "数据不全")
	}
	header := "目标累计"
	if len(meta) > 0 {
		header += "（" + strings.Join(meta, " · ") + "）"
	}
	header += "："

	body := formatUsageBucketSummary(g.ByCurrency, g.Status, g.UnknownPhases, 0, g.UnknownReasons, "")
	return header + strings.TrimSpace(body)
}

func formatUsageCurrencyEntry(c uiprotocol.TaskUsageCurrencyOut) (text string, known bool) {
	cur := sanitizeUsageCurrency(c.Currency)
	money, ok := formatUsageCurrencyAmount(c, cur)
	if !ok {
		if cur != "" {
			return cur + " 参考金额未知", false
		}
		return "参考金额未知", false
	}

	var details []string
	if tok := formatUsageCurrencyTokens(c); tok != "" {
		details = append(details, tok)
	}
	if !c.Complete || c.UnknownAttempts > 0 {
		details = append(details, "含未知缺口")
	}
	if len(details) > 0 {
		return money + "（" + strings.Join(details, "，") + "）", true
	}
	return money, true
}

func formatUsageCurrencyAmount(c uiprotocol.TaskUsageCurrencyOut, cur string) (string, bool) {
	if c.KnownAttempts <= 0 {
		return "", false
	}
	hasNano := c.KnownNanoMicros != nil && *c.KnownNanoMicros > 0
	var micros int64
	switch {
	case hasNano && c.CeilKnownMicros != nil:
		micros = *c.CeilKnownMicros
	case c.KnownMicros != nil:
		micros = *c.KnownMicros
		if micros == 0 && hasNano {
			micros = 1
		}
	case c.CeilKnownMicros != nil:
		micros = *c.CeilKnownMicros
	default:
		return "", false
	}
	if micros < 0 {
		return "", false
	}
	formatted := budgetMoney(cur, micros)
	switch cur {
	case "CNY", "USD":
		return cur + " " + formatted, true
	default:
		return formatted, true
	}
}

func formatUsageCurrencyTokens(c uiprotocol.TaskUsageCurrencyOut) string {
	if c.KnownAttempts <= 0 {
		return ""
	}
	hasIn := c.InputTokens != nil
	hasOut := c.OutputTokens != nil
	switch {
	case hasIn && hasOut:
		return fmt.Sprintf("输入 %d / 输出 %d", *c.InputTokens, *c.OutputTokens)
	case hasIn:
		return fmt.Sprintf("输入 %d / 输出未知", *c.InputTokens)
	case hasOut:
		return fmt.Sprintf("输入未知 / 输出 %d", *c.OutputTokens)
	default:
		return ""
	}
}

func usageGoalDiffersFromTask(u *uiprotocol.TaskUsageOut, g *uiprotocol.TaskGoalUsageOut) bool {
	if u == nil || g == nil {
		return false
	}
	if u.Status != g.Status || u.UnknownPhases != g.UnknownPhases || len(u.ByCurrency) != len(g.ByCurrency) {
		return true
	}
	for i := range u.ByCurrency {
		a, b := u.ByCurrency[i], g.ByCurrency[i]
		if a.Currency != b.Currency || a.KnownAttempts != b.KnownAttempts || a.UnknownAttempts != b.UnknownAttempts || a.Complete != b.Complete {
			return true
		}
		if !sameInt64Ptr(a.KnownMicros, b.KnownMicros) || !sameInt64Ptr(a.CeilKnownMicros, b.CeilKnownMicros) ||
			!sameInt64Ptr(a.InputTokens, b.InputTokens) || !sameInt64Ptr(a.OutputTokens, b.OutputTokens) {
			return true
		}
	}
	return false
}

func sameInt64Ptr(a, b *int64) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

func formatUsageModels(attempts []uiprotocol.TaskUsageAttemptOut) string {
	if len(attempts) == 0 {
		return ""
	}
	var actuals, requesteds, pricings []string
	missingActual := false
	for _, a := range attempts {
		act := sanitizeUsageModelName(a.Model.Actual)
		req := sanitizeUsageModelName(a.Model.Requested)
		prc := sanitizeUsageModelName(a.Model.Pricing)
		if act != "" {
			actuals = appendUniqueText(actuals, act)
		} else if req != "" || prc != "" {
			missingActual = true
		}
		if req != "" {
			requesteds = appendUniqueText(requesteds, req)
		}
		if prc != "" {
			pricings = appendUniqueText(pricings, prc)
		}
	}
	if len(actuals) == 0 && len(requesteds) == 0 && len(pricings) == 0 {
		return ""
	}

	actText := joinLimitedList(actuals, 2)
	reqText := joinLimitedList(requesteds, 2)
	prcText := joinLimitedList(pricings, 2)

	var parts []string
	switch {
	case actText != "" && reqText != "" && actText == reqText:
		if prcText != "" && prcText == actText {
			parts = append(parts, "模型 "+actText+"（实跑/请求/计价参照一致）")
		} else {
			parts = append(parts, "实跑/请求 "+actText)
			if prcText != "" {
				parts = append(parts, "计价参照 "+prcText)
			}
		}
	case actText != "":
		parts = append(parts, "实跑 "+actText)
		if reqText != "" {
			parts = append(parts, "请求 "+reqText)
		}
		if prcText != "" {
			parts = append(parts, "计价参照 "+prcText)
		}
	case reqText != "":
		parts = append(parts, "请求 "+reqText+"（真实模型未知）")
		if prcText != "" {
			parts = append(parts, "计价参照 "+prcText)
		}
	default:
		parts = append(parts, "计价参照 "+prcText+"（真实模型未知）")
	}

	if missingActual && actText != "" {
		parts = append(parts, "部分真实模型未知")
	}
	return strings.Join(parts, " · ")
}

func formatUsageContext(ctx *uiprotocol.TaskUsageContextOut) string {
	if ctx == nil || ctx.ContextTokens == nil {
		return ""
	}
	if ctx.WindowTokens != nil && *ctx.WindowTokens > 0 {
		return fmt.Sprintf("窗口占用 %d/%d（不计入消耗）", *ctx.ContextTokens, *ctx.WindowTokens)
	}
	return fmt.Sprintf("窗口占用 %d（不计入消耗）", *ctx.ContextTokens)
}

func joinLimitedList(items []string, limit int) string {
	if len(items) == 0 {
		return ""
	}
	if len(items) <= limit {
		return strings.Join(items, "、")
	}
	return fmt.Sprintf("%s 等 %d 个", strings.Join(items[:limit], "、"), len(items))
}

func firstSanitizedUsageReason(topReasons []string, currencies []uiprotocol.TaskUsageCurrencyOut) string {
	for _, r := range topReasons {
		if clean := sanitizeUsageText(r); clean != "" {
			return clean
		}
	}
	for _, c := range currencies {
		for _, r := range c.Reasons {
			if clean := sanitizeUsageText(r); clean != "" {
				return clean
			}
		}
	}
	return ""
}

func sanitizeUsageCurrency(raw string) string {
	s := strings.TrimSpace(SafeText(raw))
	if s == "" || len(s) > 12 {
		return ""
	}
	for _, r := range s {
		if !((r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_') {
			return ""
		}
	}
	return strings.ToUpper(s)
}

func sanitizeUsageModelName(raw string) string {
	s := strings.TrimSpace(SafeText(raw))
	if s == "" {
		return ""
	}
	if containsUsageSensitivePattern(s) || strings.Contains(s, "://") || strings.ContainsAny(s, "\r\n\t") {
		return ""
	}
	runes := []rune(s)
	if len(runes) > 48 {
		return string(runes[:45]) + "…"
	}
	return s
}

func containsUsageSensitivePattern(s string) bool {
	lower := strings.ToLower(s)
	if strings.Contains(lower, "-----begin") ||
		usageSecretTokenRe.MatchString(s) ||
		usageAuthHeaderRe.MatchString(s) ||
		usageKeyValueRe.MatchString(s) ||
		usageURLCredsRe.MatchString(s) ||
		usageUnixPathRe.MatchString(s) ||
		usageWinPathRe.MatchString(s) {
		return true
	}
	return false
}

// sanitizeUsageText 清洗来自后台的用量说明，去除控制字符、内部接口名、凭证密钥与宿主路径。
func sanitizeUsageText(raw string) string {
	s := strings.TrimSpace(SafeText(raw))
	if s == "" {
		return ""
	}
	if strings.Contains(strings.ToLower(s), "-----begin") {
		return ""
	}
	s = usageURLCredsRe.ReplaceAllString(s, "[已隐藏]")
	s = usageAuthHeaderRe.ReplaceAllString(s, "[已隐藏]")
	s = usageKeyValueRe.ReplaceAllString(s, "[已隐藏]")
	s = usageSecretTokenRe.ReplaceAllString(s, "[已隐藏]")
	s = usageUnixPathRe.ReplaceAllString(s, "[已隐藏路径]")
	s = usageWinPathRe.ReplaceAllString(s, "[已隐藏路径]")
	s = goalNaturalGap(s)
	s = strings.TrimSpace(s)
	if s == "" || s == "[已隐藏]" || s == "[已隐藏路径]" {
		return ""
	}
	runes := []rune(s)
	if len(runes) > 48 {
		return string(runes[:45]) + "…"
	}
	return s
}
