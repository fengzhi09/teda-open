package backend

import (
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"teda/internal/presales"
)

const presalesContinuationPrompt = `
此轮是客服在原咨询显式重开后提交的新原话。continuation 必填：same 表示明确追问或更正原顾客、原款式的咨询；new 表示另一位顾客、另一款或独立购买；不能分辨就答 unclear。evidence.continuation 必须引用当前原话。只输出新句明确新增、确认或更正的条件；未重述字段直接省略，由宿主继承。若原话改正、取消或质疑预算、胸围、腰围，且没有可核实的新值，省略该值字段，但 evidence 仍用对应字段名引用被改正或取消的条件；不要当作未提及。凡替另一人挑选、换款或换店，即使沿用部分条件，也不要标为 same。若明确接受一个其他颜色，把该颜色放入 fallback_colors 并用 evidence.fallback_colors 引用同意它的原话，未重述首选则省略。若明确恢复只买某色或收回换色许可，fallback_colors 输出空数组并用 evidence.fallback_colors 引用排他或撤回的原话。照常标识明确要求交易、发送、售后或跨店的操作并绑定对应引文。
`

type presalesLanguageCarry struct {
	Scope             presalesScopeRef        `json:"scope"`
	PriorSpecRevision uint64                  `json:"prior_spec_revision"`
	Demand            presales.CustomerDemand `json:"demand"`
}

var (
	presalesMeasureCorrection = regexp.MustCompile(`(?:报|说|填|量|测)错|不准确|不正确|不对|别按|重新(?:量|测)|再(?:量|测)|待(?:量|测)|(?:调|换|改)(?:整|成|为|了|一下|过)|有变(?:了|化)?|记错|作废|取消`)
	presalesIndependentScope  = regexp.MustCompile(`(?:另一位|换一位|另一个|不同的)(?:顾客|买家|人)|(?:给|帮|替)(?:别人|他人|(?:我(?:的)?)?(?:朋友|同事|家人|妈|爸|姐|妹|哥|弟|孩子|老公|老婆|爱人|对象|男朋友|女朋友|伴侣|先生|太太)|她|他)|(?:她|他)的(?:尺寸|体围|胸围|腰围)|(?:朋友|同事|家人)(?:说|想|要)|(?:(?:别家|他店|别的店|其他店|另一家|隔壁店)|别款|另一款|换(?:个|一)?款|改款|重新开始|重新来|从头来)`)
	presalesExclusiveColor    = regexp.MustCompile(`只(?:能|要|买|选|考虑)|限(?:定|于)|仅(?:买|选|要|限)`)
	presalesKeepMeasure       = regexp.MustCompile(`还是|仍(?:然|为|是)?|不变|照旧`)
	presalesCarryBudgetTopic  = regexp.MustCompile(`预算|上限|封顶|限额|(?:每[件条款]|单[件条款价])(?:[^。！？；;?!\n]{0,8})(?:以内|以下|不超过|最多)|(?:金额|价格|单价|价位)(?:调整|改|变)`)
	presalesCarryBudgetKeep   = regexp.MustCompile(`^(?:原|之前的)?(?:单件)?(?:预算|上限|限额)(?:没变|不变|照旧|保持不变)[。！!]*$`)
	presalesNoSubstitute      = regexp.MustCompile(`(?:不(?:需要|用|必|要|再|接受)(?:再|继续)?(?:换色|换(?:其他|别的|其它)?颜色)|(?:取消|撤回|收回)(?:换色|备选)(?:许可|授权)?|(?:换色|备选)(?:许可|授权)(?:收回|撤回|取消))`)
	presalesOwnedCondition    = regexp.MustCompile(`([\p{Han}]{1,16})的\s*(?:净?[胸腰]围|体围|尺寸|尺码|量体|预算|报销)`)
	presalesSelfOwner         = regexp.MustCompile(`^(?:这是|看|看看|请看|用|按|补充|请核对|请确认)?(?:我|本人|我本人|自己)$`)
	presalesPriorCondition    = regexp.MustCompile(`^(?:刚才|原来|原先|之前|上次|原款|本次|这款|这一款|现在)$`)
	presalesCarryReference    = regexp.MustCompile(`刚才|刚说|前面|你说|原(?:款|咨询|尺寸|来|先)|仍是|不变|还是|那(?:款|件)|同一款`)
	presalesColorWithdrawal   = `(?:不(?:再)?(?:需要|考虑|接受|愿意|必|用|要|选|买|换)|(?:排除|拒绝|放弃|取消))`
	presalesPrimaryUpdate     = regexp.MustCompile(`首选|优先|改(?:选|买|成|要)|换成|决定(?:买|选|要)|就(?:买|要|选)|只(?:能|要|买|选|考虑)`)
)

func applyPresalesLanguageCarry(in presales.DemandInput, turn presalesTurn, delta presales.CustomerDemand, carry presalesLanguageCarry) (presales.CustomerDemand, error) {
	previous := carry.Demand.Fit
	if previous == nil || turn.Continuation != "same" || strings.TrimSpace(turn.Evidence["continuation"]) == "" ||
		presalesIndependentScope.MatchString(in.CustomerWords) || !presalesCarrySubjectIsSelf(in.CustomerWords) {
		return presales.CustomerDemand{}, presalesLanguageEvidenceProblem("未能确认本轮是原顾客与原款的同一咨询，请由客服重新确认")
	}
	for _, token := range presalesASCIIWordToken.FindAllString(in.CustomerWords, -1) {
		if presalesStyleReference.MatchString(token) && !presalesQuoteToken(strings.Join(previous.Styles, ","), token) {
			return presales.CustomerDemand{}, presalesLanguageEvidenceProblem("出现新的款号，请由客服重新确认")
		}
	}
	if delta.Fit.Styles != nil && !slices.Equal(delta.Fit.Styles, previous.Styles) {
		return presales.CustomerDemand{}, presalesLanguageEvidenceProblem("出现新的款号，请由客服重新确认")
	}

	if !presalesCarrySourceConfirmed(in.CustomerWords, turn, delta, previous) {
		return presales.CustomerDemand{}, presalesLanguageEvidenceProblem("本轮缺少可核对的承接或更正依据，请由客服确认")
	}

	next := carry.Demand.Clone()
	fallbacks, err := presalesCarryColors(in, turn, delta.Fit, next.Fit)
	if err != nil {
		return presales.CustomerDemand{}, err
	}
	oldChest, oldWaist := delta.Fit.ChestCM, delta.Fit.WaistCM
	if err := verifyPresalesTurnEvidence(in, turn, &delta); err != nil {
		return presales.CustomerDemand{}, err
	}
	next.Fit.FallbackColors = fallbacks
	changes, err := presalesResolveMeasureChanges(in.CustomerWords, turn.MeasureChanges)
	if err != nil {
		return presales.CustomerDemand{}, err
	}
	next.Fit.ChestCM = presalesCarryMeasure(in.CustomerWords, turn.Evidence["chest_cm"], "胸围", next.Fit.ChestCM, oldChest, delta.Fit.ChestCM)
	next.Fit.WaistCM = presalesCarryMeasure(in.CustomerWords, turn.Evidence["waist_cm"], "腰围", next.Fit.WaistCM, oldWaist, delta.Fit.WaistCM)
	if _, ok := changes["chest_cm"]; ok && delta.Fit.ChestCM == 0 {
		next.Fit.ChestCM = 0
	}
	if _, ok := changes["waist_cm"]; ok && delta.Fit.WaistCM == 0 {
		next.Fit.WaistCM = 0
	}
	if delta.Fit.PrimaryColor != "" {
		next.Fit.PrimaryColor = delta.Fit.PrimaryColor
	} else if presalesRevokedColor(in.CustomerWords, next.Fit.PrimaryColor) {
		next.Fit.PrimaryColor, next.Fit.FallbackColors = "", nil
	}
	if delta.Fit.AskedSize != "" {
		next.Fit.AskedSize = delta.Fit.AskedSize
	}
	next.Fit.ReadOnlyStock, next.Fit.CompareSizes = delta.Fit.ReadOnlyStock, delta.Fit.CompareSizes
	if delta.Fit.ReadOnlyStock || delta.Fit.CompareSizes {
		next.Fit.Quantity, next.Fit.EachStyleQuantity = 0, 0
	} else if delta.Fit.Quantity > 0 {
		next.Fit.Quantity, next.Fit.EachStyleQuantity = delta.Fit.Quantity, delta.Fit.EachStyleQuantity
	}
	if delta.BudgetFen != nil {
		next.BudgetFen = delta.BudgetFen
	} else if presalesCarryBudgetNeedsConfirmation(in.CustomerWords, turn.Evidence["budget_fen"]) {
		return presales.CustomerDemand{}, presalesLanguageEvidenceProblem("本轮预算缺少可核实的单件上限")
	}
	if delta.Currency != "" {
		next.Currency = delta.Currency
	}
	if delta.Limit > 0 {
		next.Limit = delta.Limit
	}
	if delta.Occasion != "" {
		next.Occasion = delta.Occasion
	}
	next.Operation = presales.OpRecommend
	next.Fit.AvailabilityFirst = turn.Fit == nil &&
		len(turn.Evidence) == 1 &&
		presalesCarryReference.MatchString(turn.Evidence["continuation"]) &&
		len(turn.MeasureChanges) == 0 && turn.Limit == 0 && turn.BudgetFen == nil && turn.Occasion == "" &&
		delta.Currency == "" &&
		carry.Demand.BudgetFen != nil && carry.Demand.Limit > 0 &&
		len(previous.Missing()) == 0 && len(previous.Styles) == 1 && len(previous.FallbackColors) > 0 &&
		!previous.ReadOnlyStock && !previous.CompareSizes &&
		reflect.DeepEqual(next.Fit, previous)
	next.Explanation = "沿用同一咨询已核对的结构化条件，仅按本轮可核实引文更新。货品与价格均以本轮查证为准。"
	return presales.ValidateCustomerDemand(next)
}

// Ownership uses the phrase's subject slot. Only self-reference is compatible with
// retaining another turn's private conditions, regardless of the model classification.
func presalesCarrySubjectIsSelf(words string) bool {
	for _, match := range presalesOwnedCondition.FindAllStringSubmatch(words, -1) {
		if !presalesSelfOwner.MatchString(match[1]) && !presalesPriorCondition.MatchString(match[1]) {
			return false
		}
	}
	return true
}

func presalesCarrySourceConfirmed(words string, turn presalesTurn, delta presales.CustomerDemand, previous *presales.FitDemand) bool {
	if presalesCarryReference.MatchString(words) ||
		slices.ContainsFunc(previous.Styles, func(style string) bool { return presalesQuoteToken(words, style) }) {
		return true
	}
	if delta.BudgetFen != nil && turn.Evidence["budget_fen"] != "" {
		// The whole source and the amount are checked again before use.
		return true
	}
	if presalesNoSubstitute.MatchString(words) || presalesRevokedColor(words, previous.PrimaryColor) ||
		slices.ContainsFunc(previous.FallbackColors, func(color string) bool { return presalesRevokedColor(words, color) }) {
		return true
	}
	return presalesCarryFallbackConsent(words, turn.Evidence["primary_color"], previous.PrimaryColor, delta.Fit.PrimaryColor) ||
		slices.ContainsFunc(delta.Fit.FallbackColors, func(color string) bool {
			return presalesCarryFallbackConsent(words, turn.Evidence["fallback_colors"], previous.PrimaryColor, color)
		})
}

func presalesCarryBudgetNeedsConfirmation(words, quote string) bool {
	if quote != "" && !presalesCarryBudgetKeep.MatchString(strings.TrimSpace(quote)) {
		return true
	}
	for _, clause := range strings.FieldsFunc(words, func(r rune) bool {
		return strings.ContainsRune("，,。！？；;?!\n", r)
	}) {
		if (presalesCarryBudgetTopic.MatchString(clause) || presalesBudgetSuffixCapRe.MatchString(clause) ||
			presalesBudgetPrefixCapRe.MatchString(clause)) && !presalesCarryBudgetKeep.MatchString(strings.TrimSpace(clause)) {
			return true
		}
	}
	return false
}

func presalesCarryMeasure(words, quote, label string, previous, proposed, verified int) int {
	if verified != 0 {
		return verified
	}
	if proposed == previous && proposed != 0 && presalesKeepMeasure.MatchString(quote) {
		return previous
	}
	for _, claim := range presalesMeasureQuote.FindAllStringSubmatch(words, -1) {
		if strings.HasSuffix(claim[1], label) && claim[2] != strconv.Itoa(previous) {
			return 0
		}
	}
	if proposed != 0 || (strings.Contains(quote, label) && !presalesKeepMeasure.MatchString(quote)) {
		return 0
	}
	for _, clause := range presalesEvidenceClauses(words, label, "。！？；;?!\n") {
		if presalesMeasureCorrection.MatchString(clause) {
			return 0
		}
	}
	return previous
}

func presalesCarryColors(in presales.DemandInput, turn presalesTurn, delta, prior *presales.FitDemand) ([]string, error) {
	primaryQuote := turn.Evidence["primary_color"]
	fallbackQuote := turn.Evidence["fallback_colors"]
	next := slices.Clone(prior.FallbackColors)
	alternateAdded := false
	if presalesPrimaryColorEvidence(in.CustomerWords, primaryQuote, prior.PrimaryColor, "", nil) &&
		slices.ContainsFunc(presalesEvidenceClauses(in.CustomerWords, primaryQuote, "，,。！？；;?!\n"), presalesExclusiveColor.MatchString) {
		next = nil
	}
	if delta.PrimaryColor != "" && delta.PrimaryColor != prior.PrimaryColor {
		if presalesCarryFallbackConsent(in.CustomerWords, primaryQuote, prior.PrimaryColor, delta.PrimaryColor) {
			next = appendUniquePresalesColor(next, delta.PrimaryColor)
			alternateAdded = true
			delta.PrimaryColor = ""
		} else if !presalesPrimaryUpdate.MatchString(primaryQuote) ||
			!presalesPrimaryColorEvidence(in.CustomerWords, primaryQuote, delta.PrimaryColor, "", nil) {
			return nil, presalesLanguageEvidenceProblem("未确认是否替换本次首选颜色")
		} else {
			next = nil
		}
	}
	if delta.PrimaryColor == prior.PrimaryColor &&
		!presalesPrimaryColorEvidence(in.CustomerWords, primaryQuote, prior.PrimaryColor, "", nil) {
		delta.PrimaryColor = ""
	}
	primary := prior.PrimaryColor
	if delta.PrimaryColor != "" {
		primary = delta.PrimaryColor
	}
	withdrawn := presalesNoSubstitute.MatchString(in.CustomerWords)
	if withdrawn {
		if len(delta.FallbackColors) > 0 || alternateAdded || presalesCarryColorConflict(in.CustomerWords, primary) {
			return nil, presalesLanguageEvidenceProblem("本轮同时出现撤回与换色许可，或撤回条件未确认，请由客服确认")
		}
		next = nil
	}

	for _, color := range delta.FallbackColors {
		if color == primary {
			if delta.PrimaryColor == primary && presalesRedundantPrimaryColor(in.CustomerWords, turn.Evidence, primary) &&
				!presalesRevokedColor(in.CustomerWords, primary) {
				continue
			}
			return nil, presalesLanguageEvidenceProblem("本轮缺少明确的换色许可")
		}
		if !presalesCarryFallbackConsent(in.CustomerWords, fallbackQuote, primary, color) {
			return nil, presalesLanguageEvidenceProblem("本轮缺少明确的换色许可")
		}
		next = appendUniquePresalesColor(next, color)
	}

	next = slices.DeleteFunc(next, func(color string) bool { return presalesRevokedColor(in.CustomerWords, color) })
	delta.FallbackColors = nil
	return next, nil
}

func presalesCarryColorConflict(words, primary string) bool {
	for _, clause := range strings.FieldsFunc(words, func(r rune) bool {
		return strings.ContainsRune("，,。！；;!\n", r)
	}) {
		clause = strings.TrimSpace(clause)
		if presalesNoSubstitute.MatchString(clause) &&
			(strings.ContainsAny(clause, "？?") || presalesColorHypothesis.MatchString(clause)) {
			return true
		}
		for _, token := range presalesColorToken.FindAllString(clause, -1) {
			color := string([]rune(token)[0])
			if presalesCarryFallbackConsent(words, clause, primary, color) {
				return true
			}
		}
	}
	return false
}

func appendUniquePresalesColor(colors []string, color string) []string {
	if slices.Contains(colors, color) {
		return colors
	}
	return append(colors, color)
}

func presalesCarryFallbackConsent(words, quote, primary, color string) bool {
	if primary == "" || color == primary || presalesRevokedColor(words, color) {
		return false
	}
	if presalesFallbackEvidence(words, quote, primary, color) {
		return true
	}
	return presalesAlternativeConsent(words, quote, color) &&
		!slices.ContainsFunc(presalesEvidenceClauses(words, quote, "。！？；;?!\n"), presalesColorHypothesis.MatchString)
}

func presalesAlternativeConsent(words, quote, color string) bool {
	if len([]rune(color)) != 1 || !strings.Contains(quote, color) {
		return false
	}
	label := regexp.QuoteMeta(color) + `(?:色|的)?`
	pattern := regexp.MustCompile(`(?:接受|可选|可换|也可以(?:选|换|要)?)(` + label + `)$|(` + label + `)(?:也行|也可以|也可|可以接受|也能接受)$`)
	contexts := presalesEvidenceClauses(words, quote, "，,。！；;!\n")
	for _, context := range contexts {
		context = strings.TrimSpace(context)
		if strings.ContainsAny(context, "？?") || presalesColorRefusal.MatchString(context) || presalesNonCurrentSize.MatchString(context) ||
			!slices.ContainsFunc(pattern.FindAllStringSubmatchIndex(context, -1), func(match []int) bool {
				start := max(match[2], match[4])
				return presalesColorBoundary(context, start)
			}) {
			return false
		}
	}
	return len(contexts) != 0
}

func presalesRevokedColor(words, color string) bool {
	if len([]rune(color)) != 1 || !strings.Contains(words, color) {
		return false
	}
	label := regexp.QuoteMeta(color) + `(?:色|的)?`
	pattern := regexp.MustCompile(presalesColorWithdrawal + `[\s]*` + label +
		`|` + label + `[\s]*` + presalesColorWithdrawal)
	for _, clause := range strings.FieldsFunc(words, func(r rune) bool {
		return strings.ContainsRune("，,。！？；;?!\n", r)
	}) {
		if pattern.MatchString(clause) {
			return true
		}
	}
	return false
}
