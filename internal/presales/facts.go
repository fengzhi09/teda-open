package presales

import (
	"slices"
	"strings"
)

type verified struct {
	snap      Snapshot
	teamRule  string
	rows      []Item
	excl      []Exclusion
	gaps      []Gap
	conflicts []Conflict
}

type ruleCheck[T comparable] struct {
	hit  bool
	code T
}

func firstHit[T comparable](checks []ruleCheck[T]) T {
	for _, c := range checks {
		if c.hit {
			return c.code
		}
	}
	var zero T
	return zero
}

func (p Product) exclusion(reason string) Exclusion {
	return Exclusion{SKU: p.SKU, Receipt: p.Receipt, Store: p.Store, Name: p.Name, Reason: reason}
}

// verifyFacts 对应 evidence.md：先剔除跨店与下架款，再逐款核实关键事实与品牌指南，
// 缺证或指南品牌不符时记录缺口并停止，绝不把缺证说成无货。
func verifyFacts(req Request, snap Snapshot) *verified {
	v := &verified{snap: snap, teamRule: strings.TrimSpace(snap.TeamRule)}
	guides := make(map[string]Guide, len(snap.Guides))
	for _, g := range snap.Guides {
		guides[g.ID] = g
	}
	if v.teamRule == "" {
		v.gaps = append(v.gaps, Gap{Reason: ReasonTeamRuleMissing})
	}
	addGap := func(p Product, reason Reason) {
		v.gaps = append(v.gaps, Gap{SKU: p.SKU, Receipt: p.Receipt, Reason: reason})
	}
	seen := make(map[string]Product)
	for _, p := range snap.Products {
		switch {
		case p.Store != req.Store:
			v.excl = append(v.excl, p.exclusion(ExclOtherStore))
			v.conflicts = append(v.conflicts, Conflict{
				Kind:    ExclOtherStore,
				SKU:     p.SKU,
				Receipt: p.Receipt,
				Detail:  "排除非授权店铺 " + p.Store + " 商品行",
			})
		case !p.OnSale:
			v.excl = append(v.excl, p.exclusion(ExclNotOnSale))
		case strings.TrimSpace(p.SKU) == "" || strings.TrimSpace(p.Receipt) == "" || strings.TrimSpace(p.Name) == "":
			addGap(p, ReasonMissingIdentity)
		default:
			if prev, dup := seen[p.SKU]; dup {
				if diff := diffProduct(prev, p, false); diff != "" {
					addGap(p, ReasonDuplicateConflict)
					v.conflicts = append(v.conflicts, Conflict{
						Kind:    string(ReasonDuplicateConflict),
						SKU:     p.SKU,
						Receipt: p.Receipt,
						Detail:  "同款号出现冲突字段：" + diff,
					})
				}
				continue // 同款多张图片且事实一致时只计一次
			}
			seen[p.SKU] = p
			if reason := factGap(p, guides); reason != "" && !(req.Fit != nil && req.Fit.namedStockQuery()) {
				addGap(p, reason)
				if reason == ReasonGuideMismatch {
					v.conflicts = append(v.conflicts, Conflict{
						Kind:    string(ReasonGuideMismatch),
						SKU:     p.SKU,
						Receipt: p.Receipt,
						Detail:  "商品品牌 " + p.Brand + " 与指南 " + p.Guide + " 品牌不符",
					})
				}
				continue
			}
			v.rows = append(v.rows, Item{Product: p, Guide: guides[p.Guide]})
		}
	}
	return v
}

func factGap(p Product, guides map[string]Guide) Reason {
	g, ok := guides[p.Guide]
	return firstHit([]ruleCheck[Reason]{
		{p.PriceFen == nil, ReasonMissingPrice},
		{p.PriceFen != nil && *p.PriceFen < 0, ReasonInvalidPrice},
		{strings.TrimSpace(p.Currency) == "", ReasonMissingCurrency},
		{p.Stock == nil, ReasonMissingStock},
		{p.Stock != nil && *p.Stock < 0, ReasonInvalidStock},
		{strings.TrimSpace(p.Brand) == "", ReasonMissingBrand},
		{strings.TrimSpace(p.Guide) == "" || !ok || strings.TrimSpace(g.Text) == "", ReasonGuideMissing},
		{g.Brand != p.Brand, ReasonGuideMismatch},
	})
}

// excludeReason 按 select.md 校验硬性条件；空串表示合格。
func excludeReason(req Request, it Item) string {
	if req.Fit != nil && req.Fit.namedStockQuery() {
		return firstHit([]ruleCheck[string]{
			{it.Store != req.Store, ExclOtherStore},
			{!it.OnSale, ExclNotOnSale},
			{len(req.Brands) > 0 && !slices.Contains(req.Brands, it.Brand), ExclBrand},
			{it.Stock == nil || *it.Stock <= 0, ExclOutOfStock},
		})
	}
	return firstHit([]ruleCheck[string]{
		{it.Store != req.Store, ExclOtherStore},
		{!it.OnSale, ExclNotOnSale},
		{it.Currency != req.Currency, ExclCurrency},
		{len(req.Brands) > 0 && !slices.Contains(req.Brands, it.Brand), ExclBrand},
		{it.PriceFen == nil || req.BudgetFen == nil || *it.PriceFen > *req.BudgetFen, ExclOverBudget},
		{it.Stock == nil || *it.Stock <= 0, ExclOutOfStock},
		{req.StrictOccasion && strings.TrimSpace(req.Occasion) != "" && matchedOccasion(req, it.Product) == "", ExclOccasion},
		{!hasAllTags(it.Tags, req.Constraints), ExclConstraint},
	})
}

// selectItems 只对事实完整的款筛选、按偏好排序并应用上限，不凑数。
func selectItems(req Request, v *verified) (items []Item, excl []Exclusion) {
	for _, it := range v.rows {
		if reason := excludeReason(req, it); reason != "" {
			excl = append(excl, it.exclusion(reason))
			continue
		}
		items = append(items, it)
	}
	slices.SortStableFunc(items, func(a, b Item) int {
		return len(matchedTags(b, req.Preferences)) - len(matchedTags(a, req.Preferences))
	})
	limit := min(req.Limit, MaxRecommend)
	if req.Fit != nil && req.Fit.namedStockQuery() && limit <= 0 {
		limit = 1
	}
	if limit < len(items) {
		for _, it := range items[limit:] {
			excl = append(excl, it.exclusion(ExclLimitReached))
		}
		items = items[:limit]
	}
	for i := range items {
		app, _ := guideApplies(items[i].Product, items[i].Guide)
		items[i].Reason = itemReason(req, items[i], app)
	}
	return items, excl
}

type change struct{ sku, receipt, detail string }

// changedItems 对应 review.md：对照重新取证的回执，列出事实、标签、指南或规则已变化的入选款。
func changedItems(req Request, items, rows []Item, prevRule, curRule string) []change {
	bySKU := make(map[string]Item, len(rows))
	for _, r := range rows {
		bySKU[r.SKU] = r
	}
	var out []change
	for _, it := range items {
		cur, ok := bySKU[it.SKU]
		if !ok {
			out = append(out, change{it.SKU, it.Receipt, "商品已下架或不在本店在售名录"})
			continue
		}
		parts := collectNonEmpty([]ruleCheck[string]{
			{true, diffProduct(it.Product, cur.Product, true)},
			{!sameGuide(it.Guide, cur.Guide), "品牌指南"},
			{prevRule != curRule, "团队原则"},
		})
		if len(parts) == 0 && excludeReason(req, cur) != "" {
			parts = append(parts, "不再满足筛选条件")
		}
		if len(parts) > 0 {
			out = append(out, change{it.SKU, it.Receipt, strings.Join(parts, "、")})
		}
	}
	return out
}

func diffProduct(a, b Product, checkReceipt bool) string {
	return strings.Join(collectNonEmpty([]ruleCheck[string]{
		{checkReceipt && a.Receipt != b.Receipt, "回执"},
		{a.Store != b.Store, "店铺"},
		{a.OnSale != b.OnSale, "在售状态"},
		{a.Name != b.Name, "名称"},
		{a.Brand != b.Brand, "品牌"},
		{a.Guide != b.Guide, "指南编号"},
		{a.Currency != b.Currency, "币种"},
		{!eqPtr(a.PriceFen, b.PriceFen), "现价"},
		{!eqPtr(a.Stock, b.Stock), "库存"},
		{!sameTags(a.Tags, b.Tags), "属性标签"},
	}), "、")
}

func collectNonEmpty(checks []ruleCheck[string]) []string {
	var parts []string
	for _, c := range checks {
		if c.hit && c.code != "" {
			parts = append(parts, c.code)
		}
	}
	return parts
}

func eqPtr[T comparable](a, b *T) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func appendUnique(dst []string, values ...string) []string {
	for _, v := range values {
		if v = strings.TrimSpace(v); v != "" && !slices.Contains(dst, v) {
			dst = append(dst, v)
		}
	}
	return dst
}

func sameTags(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	sa, sb := slices.Clone(a), slices.Clone(b)
	slices.Sort(sa)
	slices.Sort(sb)
	return slices.Equal(sa, sb)
}

func hasAllTags(tags, required []string) bool {
	return !slices.ContainsFunc(required, func(r string) bool { return !slices.Contains(tags, r) })
}

func matchedTags(it Item, prefs []string) []string {
	var out []string
	for _, p := range prefs {
		if slices.Contains(it.Tags, p) {
			out = append(out, p)
		}
	}
	return out
}

func itemBrands(items []Item, fallback []string) []string {
	if len(items) == 0 {
		return slices.Clone(fallback)
	}
	var out []string
	for _, it := range items {
		out = appendUnique(out, it.Brand)
	}
	return out
}

func matchedOccasion(req Request, p Product) string {
	occ := strings.TrimSpace(req.Occasion)
	if occ != "" && (slices.Contains(p.Tags, occ) || strings.Contains(p.Name, occ)) {
		return occ
	}
	return ""
}

func sameGuide(a, b Guide) bool {
	return a.ID == b.ID && a.Brand == b.Brand && a.Revision == b.Revision &&
		a.Text == b.Text && sameTags(a.SKUs, b.SKUs) && sameTags(a.Tags, b.Tags)
}

var (
	guideGenericPrefixes = []string{"整体", "全系列", "全店", "本店", "所有", "本品牌", "保证", "支持"}
	guideActionTriggers  = []string{"可搭配", "宜搭配", "可配", "宜配", "可搭", "宜搭", "搭配", "适合", "适用", "建议", "推荐"}
	guideDecorators      = []string{"版型", "风格", "款式", "系列", "色", "款", "的", "类"}
)

func splitSentences(text string) []string {
	var out []string
	var cur strings.Builder
	flush := func() {
		if s := strings.TrimSpace(cur.String()); s != "" {
			out = append(out, s)
		}
		cur.Reset()
	}
	for _, r := range strings.TrimSpace(text) {
		if r == '\r' {
			continue
		}
		if r == '\n' {
			flush()
			continue
		}
		cur.WriteRune(r)
		if strings.ContainsRune("。！？!?", r) {
			flush()
		}
	}
	flush()
	return out
}

// guideSentenceApplies 以正向覆盖判断单句品牌指南是否适用于给定商品：
// 逗号不截断限定语；除明确通用句外，搭配动词前（或整句）的限定短语须全部被商品品名与标签覆盖。
func guideSentenceApplies(sent string, p Product) bool {
	s := normalizeSentence(sent)
	if s == "" {
		return false
	}
	if hasAnyPrefix(s, guideGenericPrefixes) {
		return true
	}
	best := len(s)
	for _, trig := range guideActionTriggers {
		if i := strings.Index(s, trig); i >= 0 && i < best {
			best = i
		}
	}
	if best == 0 {
		return true
	}
	feats := append([]string{p.Name}, p.Tags...)
	segs := strings.FieldsFunc(strings.TrimSpace(s[:best]), func(r rune) bool { return strings.ContainsRune("，,、 \t", r) })
	return !slices.ContainsFunc(segs, func(seg string) bool { return !coveredByFeatures(seg, feats) })
}

// coveredByFeatures 判断限定段中的所有实词字符是否都能被商品品名或标签中的 >=2 字片段完全覆盖。
func coveredByFeatures(seg string, feats []string) bool {
	if seg == "" || coveredExact(seg, feats) {
		return true
	}
	for _, dec := range guideDecorators {
		seg = strings.ReplaceAll(seg, dec, "")
	}
	return seg == "" || coveredExact(seg, feats)
}

func coveredExact(seg string, feats []string) bool {
	rs := []rune(seg)
	if len(rs) < 2 {
		return false
	}
	for i := 0; i < len(rs); {
		n := longestMatchAt(rs, i, 2, feats, false)
		if n < 2 {
			return false
		}
		i += n
	}
	return true
}

func longestMatchAt(rs []rune, i, minLen int, refs []string, noSpace bool) int {
	for l := len(rs) - i; l >= minLen; l-- {
		sub := string(rs[i : i+l])
		if noSpace && strings.ContainsRune(sub, ' ') {
			continue
		}
		if slices.ContainsFunc(refs, func(ref string) bool { return ref != "" && strings.Contains(ref, sub) }) {
			return l
		}
	}
	return 0
}

// guideApplies 先核对指南的结构化正向约束（SKUs/Tags），再按句筛选适用与不适用指南。
func guideApplies(p Product, g Guide) (applicable, inapplicable []string) {
	sents := splitSentences(g.Text)
	if (len(g.SKUs) > 0 && !slices.Contains(g.SKUs, p.SKU)) || (len(g.Tags) > 0 && !hasAllTags(p.Tags, g.Tags)) {
		return nil, sents
	}
	for _, sent := range sents {
		if guideSentenceApplies(sent, p) {
			applicable = append(applicable, sent)
		} else {
			inapplicable = append(inapplicable, sent)
		}
	}
	return applicable, inapplicable
}

func itemReason(req Request, it Item, appGuides []string) string {
	prefs := matchedTags(it, req.Preferences)
	occ := matchedOccasion(req, it.Product)
	guideText := "在售有货且在预算内（同品牌指南未覆盖本款，未复用）"
	if len(appGuides) > 0 {
		guideText = "适用品牌指南：" + strings.Join(appGuides, "")
	}
	return strings.Join(collectNonEmpty([]ruleCheck[string]{
		{len(prefs) > 0, "符合偏好：" + strings.Join(prefs, "、")},
		{len(req.Constraints) > 0 && hasAllTags(it.Tags, req.Constraints), "满足条件：" + strings.Join(req.Constraints, "、")},
		{occ != "", "适用场景：" + occ},
		{true, guideText},
	}), "；")
}

func newItemFacts(it Item, prefs, cons []string, occasion string, guides []string) ItemFacts {
	return ItemFacts{
		SKU: it.SKU, Name: it.Name, Brand: it.Brand,
		PriceFen: *it.PriceFen, PriceText: formatMoney(it.Currency, *it.PriceFen),
		MatchedPrefs: prefs, MatchedCons: cons,
		MatchedOccasion: occasion, ApplicableGuides: guides,
	}
}

func buildItemFacts(req Request, items []Item) []ItemFacts {
	out := make([]ItemFacts, len(items))
	usedGuides := make(map[string]bool)
	for i, it := range items {
		app, _ := guideApplies(it.Product, it.Guide)
		var uniqueApp []string
		for _, g := range app {
			if norm := normalizeSentence(g); !usedGuides[norm] {
				usedGuides[norm] = true
				uniqueApp = append(uniqueApp, g)
			}
		}
		var cons []string
		if len(req.Constraints) > 0 && hasAllTags(it.Tags, req.Constraints) {
			cons = slices.Clone(req.Constraints)
		}
		out[i] = newItemFacts(it, matchedTags(it, req.Preferences), cons, matchedOccasion(req, it.Product), uniqueApp)
	}
	return out
}

func normalizeSentence(s string) string {
	return strings.TrimSpace(strings.TrimRight(strings.TrimSpace(s), "。！？!?.；;"))
}
