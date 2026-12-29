package backend

import (
	"regexp"
	"strings"

	"teda/internal/presales"
)

const presalesMoneyUnit = `(?:元|块|CNY|RMB|USD|HKD|EUR|人民币|美元|港币|欧元)`
const presalesMoneyPrefix = `(?:[￥¥$€]|CNY|RMB|USD|HKD|EUR|人民币|美元|港币|欧元)`
const presalesMoneyNumber = `[0-9]+(?:\.[0-9]{1,2})?`
const presalesExplicitMoney = `(?:` + presalesMoneyPrefix + `\s*` + presalesMoneyNumber + `(?:\s*` + presalesMoneyUnit + `)?|` + presalesMoneyNumber + `\s*` + presalesMoneyUnit + `)`

var (
	presalesSourceMoney = regexp.MustCompile(`(?i)` + presalesExplicitMoney)
	// An entire final sentence, with an optional prohibition against exceeding the cap.
	presalesFinalBudget       = regexp.MustCompile(`(?i)^(?:(?:我(?:的)?|本人|本次|这次|(?:我们)?公司|本单位|单位|企业)的?\s*)?(?:报销上限|预算上限|预算最多|预算不超过|预算不高于|单价上限|单件预算|每件预算|不超过|不高于|最多|上限)\s*(?:为|是)?\s*` + presalesExplicitMoney + `(?:\s*[，,]\s*(?:(?:超(?:过)?(?:一|1)(?:分|分钱)|超(?:出|过)上限)(?:都|也)?不能(?:买|要)|超(?:出|过)(?:以上)?(?:预算|上限)不(?:买|要)))?$`)
	presalesBudgetContextRisk = regexp.MustCompile(`假设|假如|如果|要是|若是|倘若|举例|听说|据说|历史|此前|之前|以往|旧预算|去年|上次|预算待定|尚未确定|未确定|不确定|还没定|作废|取消|口误|说错|写错|改口|不适用|不是|并非|没这个|他人|别人|同事|朋友|另一位|(?:她|他|你)的|别店|其他店|别的店|他店|隔壁店`)
)

// bindPresalesInitialBudget checks the first-turn words after the existing evidence
// validators have established style and quantity. Continuations use their own binding.
func bindPresalesInitialBudget(in presales.DemandInput, evidence map[string]string, demand *presales.CustomerDemand) {
	words := in.CustomerWords
	sentences := strings.FieldsFunc(words, func(r rune) bool { return strings.ContainsRune("。！？；;!?\n", r) })
	if demand.BudgetFen != nil {
		fen, currency, ambiguous, ok := extractExplicitUnitBudgetCap(words, in.CurrencyHint)
		conflict := ambiguous || presalesBudgetDenyRe.MatchString(words)
		currencyMissing := !presalesSourceMoney.MatchString(evidence["budget_fen"])
		if ok {
			conflict = conflict || fen != *demand.BudgetFen || currency != demand.Currency
		}
		for _, sentence := range sentences {
			if (strings.Contains(sentence, evidence["budget_fen"]) || presalesCarryBudgetTopic.MatchString(sentence)) &&
				presalesBudgetContextRisk.MatchString(sentence) {
				conflict = true
			}
		}
		if conflict || currencyMissing {
			demand.BudgetFen, demand.Currency = nil, ""
		}
		return
	}
	fit := demand.Fit
	if len(sentences) == 0 || len(fit.Styles) != 1 || demand.Limit != 1 || fit.Quantity != 1 ||
		!presalesCountInQuote(words, 1, "件条") || presalesBudgetContextRisk.MatchString(words) ||
		presalesIndependentScope.MatchString(words) || len(presalesSourceMoney.FindAllString(words, 2)) != 1 ||
		!presalesFinalBudget.MatchString(strings.TrimSpace(sentences[len(sentences)-1])) {
		return
	}
	for _, token := range presalesASCIIWordToken.FindAllString(words, -1) {
		if presalesStyleReference.MatchString(token) && !strings.EqualFold(token, fit.Styles[0]) {
			return
		}
	}
	if fen, currency, _, ok := extractExplicitUnitBudgetCap(words, ""); ok {
		demand.BudgetFen, demand.Currency = &fen, currency
	}
}
