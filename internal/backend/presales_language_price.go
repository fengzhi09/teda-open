package backend

import (
	"slices"
	"strconv"
	"strings"

	"teda/internal/presales"
)

const presalesPricePromptTail = `
本支只有显式的单件价格单位，不存在合法购买件数，不得输出 quantity。
顾客的购买意愿、询价或问能否买到不等于要求代下单，只有明确代办交易才用 order；单件价格不代表购件数。
每个已明确字段（包括款号、净胸围、净腰围）都必须分别引用，同一片段可被多个字段复用；明确穿着场合与其他字段同段也须单报 occasion，促销/否定/冲突不猜；单纯问是否缺货不属于明确只查库存，不得据此标 read_only_stock 或 fallback_colors。
只输出紧凑单行 JSON。`

func presalesPricePromptChosen(prompt string, carry *presalesLanguageCarry) bool {
	return carry == nil && strings.HasSuffix(prompt, presalesPricePromptTail)
}

func presalesPriceOccasions(in presales.DemandInput) []string {
	if len(in.AllowedOccasions) > 0 {
		return in.AllowedOccasions
	}
	return []string{"通勤", "活动", "约会", "休闲", "宴会"}
}

func readPresalesPriceTurn(in presales.DemandInput, raw string) (presales.CustomerDemand, error) {
	demand, err := readPresalesShortTurn(in, raw)
	if err != nil {
		return demand, err
	}
	if demand.Operation != presales.OpRecommend || demand.RequestedStore != "" {
		return demand, nil
	}
	occasions := presalesPriceOccasions(in)
	if demand.Occasion != "" && !slices.Contains(occasions, demand.Occasion) {
		return presales.CustomerDemand{}, presalesLanguageEvidenceProblem("请确认穿着场合")
	}
	verified := ""
	for _, seg := range presalesQuoteSegments(in.CustomerWords) {
		for _, occasion := range occasions {
			if !presalesOccasionEvidence(in.CustomerWords, seg.Text, occasion) {
				continue
			}
			if verified != "" && verified != occasion {
				return presales.CustomerDemand{}, presalesLanguageEvidenceProblem("请确认穿着场合")
			}
			verified = occasion
		}
	}
	if verified != "" && demand.Occasion != verified {
		return presales.CustomerDemand{}, presalesLanguageEvidenceProblem("请确认穿着场合")
	}
	return demand, nil
}

func presalesPriceColors(text string) []string {
	var out []string
	for _, tok := range presalesColorToken.FindAllString(text, -1) {
		r := []rune(tok)
		if len(r) == 0 {
			continue
		}
		c := string(r[0])
		if !slices.Contains(out, c) {
			out = append(out, c)
		}
	}
	return out
}

func presalesPriceCapTurn(in presales.DemandInput) (string, bool) {
	segs := presalesQuoteSegments(in.CustomerWords)
	hasPrice := false
	for _, seg := range segs {
		if !presalesCountUnitQuote.MatchString(seg.Text) {
			continue
		}
		if !presalesQuantityIsPriceUnit(in, seg.Text) || !presalesShortBudgetSegment(seg.Text, in.CurrencyHint) {
			return "", false
		}
		hasPrice = true
	}
	if !hasPrice {
		return "", false
	}
	refs := map[string][]int{}
	add := func(key string, n int) {
		for _, v := range refs[key] {
			if v == n {
				return
			}
		}
		refs[key] = append(refs[key], n)
	}
	availColors := presalesPriceColors(in.CustomerWords)
	occasions := presalesPriceOccasions(in)
	for i, seg := range segs {
		n := i + 1
		for _, tok := range presalesASCIIWordToken.FindAllString(seg.Text, -1) {
			if presalesStyleReference.MatchString(tok) {
				add("styles", n)
				break
			}
		}
		colors := presalesPriceColors(seg.Text)
		neg := presalesColorRefusal.MatchString(seg.Text) || presalesNegativeChoice.MatchString(seg.Text)
		fallbackOK := false
		for _, primary := range availColors {
			for _, fb := range colors {
				if primary != fb && presalesFallbackEvidence(in.CustomerWords, seg.Text, primary, fb) {
					fallbackOK = true
				}
			}
		}
		if fallbackOK {
			add("fallback_colors", n)
		} else if len(colors) == 1 && !neg && presalesPrimaryColorEvidence(in.CustomerWords, seg.Text, colors[0], "", nil) {
			add("primary_color", n)
		}
		for _, m := range presalesMeasureQuote.FindAllStringSubmatch(seg.Text, -1) {
			value, err := strconv.Atoi(m[2])
			if err != nil {
				continue
			}
			label := strings.TrimPrefix(m[1], "净")
			if ok, _ := presalesMeasureEvidence(in.CustomerWords, seg.Text, label, value); !ok {
				continue
			}
			if label == "胸围" {
				add("chest_cm", n)
			} else if label == "腰围" {
				add("waist_cm", n)
			}
		}
		if presalesShortBudgetSegment(seg.Text, in.CurrencyHint) {
			add("budget_fen", n)
		}
		for _, occ := range occasions {
			if presalesOccasionEvidence(in.CustomerWords, seg.Text, occ) {
				add("occasion", n)
				break
			}
		}
		if !fallbackOK && presalesShortReadOnlyStockConfirmed(in, seg.Text) {
			add("read_only_stock", n)
		}
	}
	ref := func(nums []int) string {
		var b strings.Builder
		b.WriteString(`{"type":"array","items":{"type":"integer","enum":[`)
		for j, v := range nums {
			if j > 0 {
				b.WriteByte(',')
			}
			b.WriteString(strconv.Itoa(v))
		}
		b.WriteString(`]},"minItems":1,"maxItems":1,"uniqueItems":true}`)
		return b.String()
	}
	all := make([]int, len(segs))
	for i := range all {
		all[i] = i + 1
	}
	var props []string
	for _, key := range []string{"styles", "primary_color", "fallback_colors", "budget_fen", "chest_cm", "waist_cm", "occasion", "read_only_stock", "operation", "store_target"} {
		nums := refs[key]
		if key == "operation" || key == "store_target" {
			nums = all
		}
		if len(nums) > 0 {
			props = append(props, `"`+key+`":`+ref(nums))
		}
	}
	schema := `{"type":"object","additionalProperties":false,"required":["operation","store_target","evidence_refs"],"properties":{"operation":{"type":"string","enum":["recommend","order","send","after_sales","unclear"]},"store_target":{"type":"string","enum":["local","foreign","unclear"]},"evidence_refs":{"type":"object","additionalProperties":false,"minProperties":1,"properties":{` + strings.Join(props, ",") + `}}}}`
	return schema, true
}
