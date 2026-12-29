package presales

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

const maxDraftBytes = 4096

type claimRule struct {
	category string
	terms    []string
}

// prohibitedClaimRules 仅保留 SOP 明确的交易、物流、合身与绝对担保底线，不再靠扩张材质/品类黑名单维护语义。
var prohibitedClaimRules = []claimRule{
	{"交易或代办动作", []string{"下单", "订单", "拍下", "付款", "支付", "结算", "锁库存", "锁单", "留货", "已发送", "售后", "退换", "退款", "退货", "换货", "开票", "调货", "改地址"}},
	{"物流或时效承诺", []string{"到货", "送达", "发货", "寄出", "次日达", "当日达", "快递", "物流", "包邮", "免邮"}},
	{"尺码或合身承诺", []string{"合身", "穿得下", "不挑身材", "尺码准", "包穿"}},
	{"绝对担保或未核实优惠", []string{"保证", "承诺", "绝对", "一定", "肯定", "更便宜", "最便宜", "最低价", "打折", "折后", "立减", "满减", "优惠券", "领券", "特价", "原价", "赠品", "返现"}},
}

var (
	mixedCodeRe       = regexp.MustCompile(`[A-Za-z]{1,6}[-_]?[0-9]{1,6}|[0-9]{1,4}[A-Za-z]{1,4}`)
	moneyRes          = []*regexp.Regexp{regexp.MustCompile(`(\d+(?:\.\d+)?)\s*(?:元|块钱|块|[A-Z]{3})`), regexp.MustCompile(`(?:¥|￥|[A-Z]{3}\s*)(\d+(?:\.\d+)?)`), regexp.MustCompile(`(?:满|立减|减|优惠|便宜|直降|抵扣|折后|券后|到手|原价|特价|只需|只要)\s*(\d+(?:\.\d+)?)`)}
	cnMoneyRe         = regexp.MustCompile(`[零一二两三四五六七八九十百千万]+[元块]`)
	unverifiedRatioRe = regexp.MustCompile(`\d+\s*%|百分百|[一二三四五六七八九半两]+折|\d+(?:\.\d+)?\s*折|[一二三四五六七八九十两半\d]+\s*(?:小时|天|日|周|个月)(?:内)?(?:发|到|送|退|换)`)
	listIndexLineRe   = regexp.MustCompile(`(?m)^[ \t]*([1-9])[\.、][ \t]*`)
	anyDigitRe        = regexp.MustCompile(`\d`)
	allowedFrameRes   = []*regexp.Regexp{
		regexp.MustCompile(`^(?:按(?:您给的|您的)?预算|在(?:您给的|您的)?预算内)(?:[，, ]*(?:目前|现在)?(?:我|本店)?(?:能|可)?(?:确认|推荐|筛选|挑选|给您留了?|为您留了?)?(?:的)?(?:有)?(?:这[一两]款|以下[^，。]{0,6}款)?)?$`),
		regexp.MustCompile(`^(?:目前|现在)?(?:我|本店)?(?:能|可)?确认的有(?:这[一两]款|以下[^，。]{0,6}款)$`),
		regexp.MustCompile(`^(?:为您|给您)?(?:推荐|挑选|筛选|留了?)(?:了)?(?:这[一两]款|以下[^，。]{0,6}款)?$`),
		regexp.MustCompile(`^可以看看(?:这[一两]款|以下[^，。]{0,6}款)?$`),
		regexp.MustCompile(`^(?:目前|现在)?(?:均)?(?:在售有货|在售|有货)(?:且?(?:价格)?(?:在预算内|符合(?:本次|您的)?预算))?$`),
		regexp.MustCompile(`^(?:价格)?(?:均)?(?:在预算内|符合(?:本次|您的)?预算)(?:且?(?:目前|现在)?(?:在售有货|有货))?$`),
	}
	// allowedResidualTokens 为宿主允许的极简过渡与连接词；剔除已核实事实后，子句残余须完全落在此集合内。
	allowedResidualTokens = []string{
		"符合您想要的", "满足", "要求", "目前在售有货", "价格在预算内", "在售有货", "在预算内",
		"目前有这款", "目前有", "本店这款", "本店", "这款", "这条", "推荐", "现价",
		"适合", "场景", "百搭", "大方得体", "的", "且", "和", "与", "、",
	}
	selfStorePrefixes  = []string{"本", "我们", "我们的", "咱们", "咱们的", "当前"}
	negatingStoreHeads = []string{"不是", "并非", "除了", "非", "除", "比", "其他", "别的", "另", "他", "外", "隔壁", "分"}
)

type draftPolicy struct {
	store              string
	occasion           string
	allowedPrices      map[int64]bool
	allowedNames       map[string]bool
	allowedFacts       []string
	applicableGuides   []string
	inapplicableGuides []string
	tokens             []string // ASCII 词边界匹配：回执、SKU、指南/团队/快照标识
	excludedNames      []string // 未入选款名
	otherStorePhrases  []string // 快照中已出现的他店标识
}

// deterministicDraft 严格基于可信事实起草：逐款只写核实后的现价、命中偏好/条件/场景与适用且不重复的品牌指南。
func deterministicDraft(req Request, items []Item) string {
	plan := DraftPlan{Items: make([]DraftItemNote, len(items))}
	for i, it := range items {
		plan.Items[i] = DraftItemNote{SKU: it.SKU, UseGuide: true}
	}
	text, _ := renderDraftPlan(req, items, plan)
	return text
}

// renderDraftPlan 由宿主根据结构化草案与逐款可信事实渲染对客文案：
// Opening/Closing 仅允许宿主框架句；ExtraNote 必须严格锚定当前单款已核实事实，不能跨款借用指南或添加无据语义。
func renderDraftPlan(req Request, items []Item, plan DraftPlan) (string, error) {
	if len(plan.Items) != len(items) {
		return "", fmt.Errorf("结构化草案款式数 %d 与入选数 %d 不一致", len(plan.Items), len(items))
	}
	bySKU := make(map[string]DraftItemNote, len(plan.Items))
	for _, n := range plan.Items {
		sku := strings.TrimSpace(n.SKU)
		if sku == "" {
			return "", fmt.Errorf("结构化草案缺少款号")
		}
		if _, dup := bySKU[sku]; dup {
			return "", fmt.Errorf("结构化草案款号“%s”重复", sku)
		}
		bySKU[sku] = n
	}

	facts := buildItemFacts(req, items)
	opening, closing := strings.TrimSpace(plan.Opening), strings.TrimSpace(plan.Closing)
	for _, frame := range []struct{ label, text string }{{"开场白", opening}, {"结语", closing}} {
		if frame.text != "" && !allClausesAllowedFrame(frame.text) {
			return "", fmt.Errorf("结构化草案%s不在允许范围内：%q", frame.label, frame.text)
		}
	}
	if opening == "" {
		opening = fmt.Sprintf("按您给的预算，目前我能确认的有这%s款：", countWord(len(facts)))
	} else if len(facts) == 1 && !hasAnySuffix(opening, []string{"：", ":", "。"}) {
		opening += "："
	}

	var b strings.Builder
	if len(facts) == 1 {
		fmt.Fprintf(&b, "%s%s，%s。", opening, facts[0].Name, facts[0].PriceText)
	} else {
		b.WriteString(opening)
	}
	for i, f := range facts {
		note, ok := bySKU[f.SKU]
		if !ok {
			return "", fmt.Errorf("结构化草案缺少入选款 %s", f.SKU)
		}
		if len(facts) > 1 {
			fmt.Fprintf(&b, "\n%d. %s，%s。", i+1, f.Name, f.PriceText)
		}
		extra := strings.TrimSpace(note.ExtraNote)
		if extra != "" {
			for _, cl := range splitClauses(extra) {
				if !clauseGroundedForFacts(cl, f, req.Store) {
					return "", fmt.Errorf("款 %s 的补充说明含无据或跨款内容“%s”", f.SKU, cl)
				}
			}
			b.WriteString(ensurePeriod(extra))
		}
		if extra == "" || note.UseGuide {
			writeFactReasons(&b, f, note.UseGuide)
		}
	}
	if closing != "" {
		b.WriteString(ensurePeriod(closing))
	}
	return b.String(), nil
}

func writeFactReasons(b *strings.Builder, f ItemFacts, allowGuide bool) {
	wrote := false
	if len(f.MatchedPrefs) > 0 {
		fmt.Fprintf(b, "符合您想要的%s。", strings.Join(f.MatchedPrefs, "、"))
		wrote = true
	}
	if allowGuide {
		for _, g := range f.ApplicableGuides {
			b.WriteString(ensurePeriod(g))
			wrote = true
		}
	}
	if wrote {
		return
	}
	switch {
	case len(f.MatchedCons) > 0 && f.MatchedOccasion != "":
		fmt.Fprintf(b, "满足%s要求，适合%s场景。", strings.Join(f.MatchedCons, "、"), f.MatchedOccasion)
	case len(f.MatchedCons) > 0:
		fmt.Fprintf(b, "满足%s要求，目前在售有货。", strings.Join(f.MatchedCons, "、"))
	case f.MatchedOccasion != "":
		fmt.Fprintf(b, "适合%s场景，目前在售有货。", f.MatchedOccasion)
	default:
		b.WriteString("目前在售有货，价格在预算内。")
	}
}

func ensurePeriod(s string) string {
	s = strings.TrimSpace(s)
	if s == "" || hasAnySuffix(s, []string{"。", "！", "？"}) {
		return s
	}
	return s + "。"
}

func countWord(n int) string {
	if n == 1 {
		return "一"
	}
	if n == 2 {
		return "两"
	}
	return strconv.Itoa(n)
}

// validateDraft 是宿主对客草稿统一核验器：基于可信事实正向残余覆盖与 SOP 底线核验，
// 拦截任何未授权店铺、未核实价格/数值、内部编号、违禁承诺、串款/重复指南以及无事实依据的子句。
func validateDraft(text string, items []Item, p draftPolicy) error {
	t := strings.TrimSpace(text)
	if t == "" || len(t) > maxDraftBytes {
		return fmt.Errorf("草稿为空或超过 %d 字节", maxDraftBytes)
	}
	for _, fn := range []func() error{
		func() error { return checkInternalTokens(t, p) },
		func() error { return checkStoreScope(t, p) },
		func() error { return checkMoneyAndNumbers(t, items, p) },
		func() error { return checkProhibitedClaims(t) },
		func() error { return checkProductsAndLines(t, items, p) },
	} {
		if err := fn(); err != nil {
			return err
		}
	}
	for _, it := range items {
		if !strings.Contains(t, it.Name) || !mentionsPriceCurrency(t, it.Currency, *it.PriceFen) {
			return fmt.Errorf("草稿未写清入选款 %s 的品名或现价 %s", it.SKU, formatMoney(it.Currency, *it.PriceFen))
		}
	}
	return nil
}

func checkInternalTokens(t string, p draftPolicy) error {
	if tok, ok := findFirst(p.tokens, func(tok string) bool { return containsASCIIToken(t, tok) }); ok {
		return fmt.Errorf("草稿含内部编号“%s”", tok)
	}
	for _, loc := range mixedCodeRe.FindAllStringIndex(t, -1) {
		s, e := loc[0], loc[1]
		if (s > 0 && isASCIIAlnum(t[s-1])) || (e < len(t) && isASCIIAlnum(t[e])) || inAllowedFacts(t[s:e], p.allowedFacts) {
			continue
		}
		return fmt.Errorf("草稿含未核实编号“%s”", t[s:e])
	}
	return nil
}

func checkStoreScope(t string, p draftPolicy) error {
	if phrase, ok := findFirst(p.otherStorePhrases, func(ph string) bool { return strings.Contains(t, ph) }); ok {
		return fmt.Errorf("草稿含他店信息“%s”", phrase)
	}
	runes := []rune(t)
	for i, r := range runes {
		if r != '店' || storeTokenInFacts(runes, i, p) {
			continue
		}
		if prefix := extractStorePrefix(runes, i); !isAllowedStorePrefix(prefix, p.store) {
			return fmt.Errorf("草稿含未授权店铺信息“%s”", strings.TrimSpace(prefix+"店"))
		}
	}
	return nil
}

func storeTokenInFacts(runes []rune, pos int, p draftPolicy) bool {
	start := max(0, pos-4)
	for _, f := range p.allowedFacts {
		if !strings.Contains(f, "店") {
			continue
		}
		for l := start; l < pos; l++ {
			if l > 0 && isASCIIAlnum(runes[l-1]) {
				continue
			}
			frag := string(runes[l : pos+1])
			if frag != "本店" && frag != "我们店" && frag != "咱们店" && strings.Contains(f, frag) {
				return true
			}
		}
	}
	return false
}

func extractStorePrefix(runes []rune, pos int) string {
	if pos > 0 && runes[pos-1] == ' ' {
		if pos < 2 || !isASCIIAlnum(runes[pos-2]) {
			return ""
		}
		start := pos - 2
		for start > 0 && isASCIIAlnum(runes[start-1]) {
			start--
		}
		return string(runes[start:pos])
	}
	start := pos
	for start > 0 && pos-start < 6 && !isClauseSep(runes[start-1]) && runes[start-1] != ' ' && runes[start-1] != '\t' {
		start--
	}
	return string(runes[start:pos])
}

func isAllowedStorePrefix(prefix, allowedStore string) bool {
	trimmed := strings.TrimSpace(prefix)
	for _, self := range selfStorePrefixes {
		if head, ok := strings.CutSuffix(trimmed, self); ok {
			return !hasAnySuffix(head, negatingStoreHeads)
		}
	}
	if base := strings.TrimSuffix(strings.TrimSuffix(allowedStore, "店铺"), "店"); base != "" {
		if head, ok := strings.CutSuffix(trimmed, base); ok {
			return (head == "" || !isASCIIAlnum(head[len(head)-1])) && !hasAnySuffix(head, negatingStoreHeads)
		}
	}
	return false
}

func checkMoneyAndNumbers(t string, items []Item, p draftPolicy) error {
	buf := []byte(t)
	for _, re := range moneyRes {
		for _, m := range re.FindAllStringSubmatchIndex(t, -1) {
			fenVal, ok := parseYuanToFen(t[m[2]:m[3]])
			if !ok || !p.allowedPrices[fenVal] {
				return fmt.Errorf("草稿含未核实价格或金额“%s”", t[m[0]:m[1]])
			}
			for i := m[0]; i < m[1]; i++ {
				buf[i] = ' '
			}
		}
	}
	for _, chk := range []struct {
		re    *regexp.Regexp
		label string
	}{{cnMoneyRe, "中文金额"}, {unverifiedRatioRe, "折扣、比例或时效"}} {
		if m := chk.re.FindString(t); m != "" && !inAllowedFacts(m, p.allowedFacts) {
			return fmt.Errorf("草稿含未核实%s“%s”", chk.label, m)
		}
	}
	rem := string(buf)
	for _, f := range p.allowedFacts {
		if f != "" {
			rem = strings.ReplaceAll(rem, f, " ")
		}
	}
	rem = listIndexLineRe.ReplaceAllStringFunc(rem, func(seg string) string {
		if lead := strings.TrimLeft(seg, " \t"); len(lead) > 0 && int(lead[0]-'0') <= len(items) {
			return " "
		}
		return seg
	})
	if anyDigitRe.MatchString(rem) {
		return fmt.Errorf("草稿含未核实数值")
	}
	return nil
}

func parseYuanToFen(raw string) (int64, bool) {
	wholeStr, fracStr, hasDot := strings.Cut(raw, ".")
	whole, err := strconv.ParseInt(wholeStr, 10, 64)
	if wholeStr == "" || err != nil || whole < 0 || (hasDot && (len(fracStr) == 0 || len(fracStr) > 2)) {
		return 0, false
	}
	var frac int64
	if hasDot {
		if frac, err = strconv.ParseInt(fracStr, 10, 64); err != nil || frac < 0 {
			return 0, false
		}
		if len(fracStr) == 1 {
			frac *= 10
		}
	}
	return whole*100 + frac, true
}

// ValidateOpeningClaimLimits applies the draft's store and claim limits before any product evidence exists.
func ValidateOpeningClaimLimits(text, store string) error {
	if err := checkStoreScope(text, draftPolicy{store: store}); err != nil {
		return err
	}
	return checkProhibitedClaims(text)
}

func checkProhibitedClaims(t string) error {
	for _, rule := range prohibitedClaimRules {
		for _, w := range rule.terms {
			if strings.Contains(t, w) {
				return fmt.Errorf("草稿含不允许的承诺或交易用语“%s”（%s）", w, rule.category)
			}
		}
	}
	return nil
}

// checkProductsAndLines 合并未入选款、指南适用/去重检查与逐行逐子句正向残余覆盖，确保多款不串款、单款不编造。
func checkProductsAndLines(t string, items []Item, p draftPolicy) error {
	if name, ok := findFirst(p.excludedNames, func(n string) bool { return strings.Contains(t, n) }); ok {
		return fmt.Errorf("草稿含未入选款信息“%s”", name)
	}
	for _, g := range p.inapplicableGuides {
		if norm, ok := longNorm(g); ok && strings.Contains(t, norm) {
			return fmt.Errorf("草稿复用了与入选款无关的品牌指南“%s”", norm)
		}
	}
	for _, g := range p.applicableGuides {
		if norm, ok := longNorm(g); ok && strings.Count(t, norm) > 1 {
			return fmt.Errorf("草稿重复复用同一句品牌指南“%s”", norm)
		}
	}

	for _, line := range strings.Split(t, "\n") {
		if line = strings.TrimSpace(line); line == "" {
			continue
		}
		var lineItem *Item
		if len(items) == 1 {
			lineItem = &items[0]
		} else {
			for i := range items {
				if !strings.Contains(line, items[i].Name) {
					continue
				}
				if lineItem != nil {
					return fmt.Errorf("多款草稿不得在同一行混写多个款式，避免穿搭理由串款")
				}
				lineItem = &items[i]
			}
		}
		var lineFacts ItemFacts
		if lineItem != nil {
			app, inapp := guideApplies(lineItem.Product, lineItem.Guide)
			if len(items) > 1 {
				for _, g := range inapp {
					if norm, ok := longNorm(g); ok && strings.Contains(line, norm) {
						return fmt.Errorf("草稿将不适用于款 %s 的品牌指南“%s”用于该款", lineItem.SKU, norm)
					}
				}
			}
			lineFacts = newItemFacts(*lineItem, lineItem.Tags, nil, p.occasion, app)
		}
		for _, cl := range splitClauses(line) {
			if matchesAllowedFrame(cl) {
				continue
			}
			if lineItem == nil {
				return fmt.Errorf("草稿含无归属款式的表述“%s”", cl)
			}
			if !clauseGroundedForFacts(cl, lineFacts, p.store) {
				return fmt.Errorf("草稿含无已核实依据的表述“%s”", cl)
			}
		}
	}
	return nil
}

func findFirst[T any](items []T, pred func(T) bool) (T, bool) {
	if i := slices.IndexFunc(items, pred); i >= 0 {
		return items[i], true
	}
	var zero T
	return zero, false
}

func longNorm(g string) (string, bool) {
	norm := normalizeSentence(g)
	return norm, utf8.RuneCountInString(norm) >= 4
}

func allClausesAllowedFrame(s string) bool {
	clauses := splitClauses(s)
	return len(clauses) > 0 && !slices.ContainsFunc(clauses, func(cl string) bool { return !matchesAllowedFrame(cl) })
}

func matchesAllowedFrame(s string) bool {
	norm := normalizeSentence(s)
	return slices.ContainsFunc(allowedFrameRes, func(re *regexp.Regexp) bool { return re.MatchString(norm) })
}

// clauseGroundedForFacts 对单个子句做正向残余覆盖：
// 剔除当前款的已核实字段（品名、品牌、现价、标签、场景、授权店铺、适用指南句或其>=4字子串）和允许的过渡词后，
// 不允许残留任何未核实语义。
func clauseGroundedForFacts(cl string, f ItemFacts, store string) bool {
	if matchesAllowedFrame(cl) {
		return true
	}
	rem := cl
	stripAll := func(tokens ...string) {
		for _, tok := range tokens {
			if tok != "" {
				rem = strings.ReplaceAll(rem, tok, " ")
			}
		}
	}
	stripAll(f.Name, f.Brand, f.PriceText, strings.ReplaceAll(f.PriceText, " ", ""), f.MatchedOccasion)
	if f.PriceFen%100 == 0 {
		exact := fmt.Sprintf("%d.00", f.PriceFen/100)
		stripAll(exact+" 元", exact+"元")
		if parts := strings.Fields(f.PriceText); len(parts) == 2 && validCurrency(parts[1]) {
			stripAll(exact+" "+parts[1], exact+parts[1], parts[1]+" "+exact, parts[1]+" "+strconv.FormatInt(f.PriceFen/100, 10))
		}
	} else if parts := strings.Fields(f.PriceText); len(parts) == 2 && validCurrency(parts[1]) {
		stripAll(parts[1]+" "+parts[0], parts[1]+parts[0])
	}
	if store != "" {
		stripAll(store+" 店", store+"店")
	}
	for _, g := range f.ApplicableGuides {
		if norm := normalizeSentence(g); norm != "" {
			stripAll(norm)
			rem = stripLongestShared(rem, norm, 4)
		}
	}
	stripAll(f.MatchedPrefs...)
	stripAll(f.MatchedCons...)
	stripAll(allowedResidualTokens...)
	return strings.TrimSpace(rem) == ""
}

// stripLongestShared 从 s 中移除与 ref 共享的最长连续非空白片段（长度 >= minLen），
// 用于允许单款内引用适用指南的自然短语（如“配浅色衬衫”），但不允许跨款借用。
func stripLongestShared(s, ref string, minLen int) string {
	refs := []string{ref}
	for {
		rs := []rune(s)
		bestStart, bestLen := -1, 0
		for i := range rs {
			if rs[i] != ' ' {
				if n := longestMatchAt(rs, i, max(minLen, bestLen+1), refs, true); n > bestLen {
					bestStart, bestLen = i, n
				}
			}
		}
		if bestLen < minLen {
			return s
		}
		s = string(rs[:bestStart]) + " " + string(rs[bestStart+bestLen:])
	}
}

func splitClauses(t string) []string {
	var out []string
	for _, seg := range strings.FieldsFunc(t, isClauseSep) {
		if s := strings.TrimSpace(listIndexLineRe.ReplaceAllString(strings.TrimSpace(seg), "")); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func isClauseSep(r rune) bool { return strings.ContainsRune("\n\r。！？!?;；，,：:", r) }

func hasAnyPrefix(s string, list []string) bool {
	return slices.ContainsFunc(list, func(p string) bool { return strings.HasPrefix(s, p) })
}

func hasAnySuffix(s string, list []string) bool {
	return slices.ContainsFunc(list, func(suf string) bool { return strings.HasSuffix(s, suf) })
}

func inAllowedFacts(sub string, facts []string) bool {
	return slices.ContainsFunc(facts, func(f string) bool { return strings.Contains(f, sub) })
}

func containsBounded(text, sub string, ok func(s, e int) bool) bool {
	for off := 0; sub != "" && off < len(text); {
		i := strings.Index(text[off:], sub)
		if i < 0 {
			return false
		}
		s, e := off+i, off+i+len(sub)
		if ok(s, e) {
			return true
		}
		off = s + 1
	}
	return false
}

func containsASCIIToken(text, tok string) bool {
	return containsBounded(text, tok, func(s, e int) bool {
		return (s == 0 || !isASCIIAlnum(text[s-1])) && (e == len(text) || !isASCIIAlnum(text[e]))
	})
}

func isASCIIAlnum[T byte | rune](c T) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func mentionsPrice(text string, fen int64) bool {
	return mentionsPriceCurrency(text, "CNY", fen)
}

func mentionsPriceCurrency(text, currency string, fen int64) bool {
	exact := fmt.Sprintf("%d.%02d", fen/100, fen%100)
	cur := strings.ToUpper(strings.TrimSpace(currency))
	var forms []string
	if cur == "" || cur == "CNY" {
		forms = append(forms, exact+" 元", exact+"元")
		if fen%100 == 0 {
			w := strconv.FormatInt(fen/100, 10)
			forms = append(forms, w+" 元", w+"元")
		}
	} else {
		forms = append(forms, exact+" "+cur, exact+cur, cur+" "+exact, cur+exact)
		if fen%100 == 0 {
			w := strconv.FormatInt(fen/100, 10)
			forms = append(forms, w+" "+cur, w+cur, cur+" "+w, cur+w)
		}
	}
	return slices.ContainsFunc(forms, func(f string) bool {
		return containsBounded(text, f, func(s, _ int) bool {
			return s == 0 || ((text[s-1] < '0' || text[s-1] > '9') && text[s-1] != '.')
		})
	})
}

func draftDigest(text string, items []Item) string {
	h := sha256.New()
	fmt.Fprint(h, text)
	for _, it := range items {
		fmt.Fprintf(h, "\n%s|%s|%s|%s|%d", it.SKU, it.Receipt, it.Store, it.Currency, *it.PriceFen)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func formatMoney(currency string, fen int64) string {
	cur := strings.ToUpper(strings.TrimSpace(currency))
	if cur == "" || cur == "CNY" {
		return yuan(fen)
	}
	if fen%100 == 0 {
		return fmt.Sprintf("%d %s", fen/100, cur)
	}
	return fmt.Sprintf("%d.%02d %s", fen/100, fen%100, cur)
}

func yuan(fen int64) string {
	if fen%100 == 0 {
		return fmt.Sprintf("%d 元", fen/100)
	}
	return fmt.Sprintf("%d.%02d 元", fen/100, fen%100)
}
