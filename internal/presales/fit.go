package presales

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"unicode"
)

// FitDemand contains measurements and color choices explicitly confirmed by the customer.
type FitDemand struct {
	Styles            []string `json:"styles,omitempty"`
	ChestCM           int      `json:"chest_cm,omitempty"`
	WaistCM           int      `json:"waist_cm,omitempty"`
	PrimaryColor      string   `json:"primary_color,omitempty"`
	FallbackColors    []string `json:"fallback_colors,omitempty"`
	Quantity          int      `json:"quantity,omitempty"`            // 顾客总购买件数。
	EachStyleQuantity int      `json:"each_style_quantity,omitempty"` // 顾客明确确认的每款相同件数。
	AskedSize         string   `json:"asked_size,omitempty"`
	ReadOnlyStock     bool     `json:"read_only_stock,omitempty"`    // 本轮只询问已列款色尺码的库存状态，不是采购。
	CompareSizes      bool     `json:"compare_sizes,omitempty"`      // 本轮只比较已列各款尺码，不是采购。
	AvailabilityFirst bool     `json:"availability_first,omitempty"` // 仅服务端排版：明确回指且无增量时优先报告已授权备选的有货事实。
}

type FitBand struct {
	Chest []int `json:"chest"`
	Waist []int `json:"waist"`
}

func (f *FitDemand) clone() *FitDemand {
	if f == nil {
		return nil
	}
	out := *f
	out.Styles = slices.Clone(f.Styles)
	out.FallbackColors = slices.Clone(f.FallbackColors)
	return &out
}

func validFitLabel(s string) bool {
	return s != "" && len([]rune(s)) <= 32 && strings.IndexFunc(s, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsNumber(r) && r != '-' && r != '_'
	}) < 0
}

func (f *FitDemand) validate() error {
	if f == nil {
		return nil
	}
	if f.ChestCM < 0 || f.ChestCM > 300 || f.WaistCM < 0 || f.WaistCM > 300 ||
		f.Quantity < 0 || f.Quantity > 100 || f.EachStyleQuantity < 0 || f.EachStyleQuantity > 100 || len(f.Styles) > MaxRecommend || len(f.FallbackColors) > 4 {
		return fmt.Errorf("款号、净体围或购买件数超出范围")
	}
	if total := len(f.Styles) * f.EachStyleQuantity; total > 100 || (total > 0 && f.Quantity > 0 && total != f.Quantity) {
		return fmt.Errorf("购买总件数与已确认的每款件数不一致，或总量超过 100 件")
	}
	if (f.ReadOnlyStock || f.CompareSizes) && (f.Quantity != 0 || f.EachStyleQuantity != 0) {
		return fmt.Errorf("只读库存或尺码比较咨询不包含购买件数")
	}
	if f.ReadOnlyStock && f.CompareSizes {
		return fmt.Errorf("只读库存与尺码比较意图不能同时成立")
	}
	colors := slices.Clone(f.FallbackColors)
	if f.PrimaryColor != "" {
		colors = append(colors, f.PrimaryColor)
	}
	if f.AskedSize != "" && !validFitLabel(f.AskedSize) {
		return fmt.Errorf("询问的尺码格式不正确")
	}
	for _, labels := range [][]string{f.Styles, colors} {
		seen := map[string]bool{}
		for _, label := range labels {
			if !validFitLabel(label) || seen[label] {
				return fmt.Errorf("款号或颜色格式不正确或重复")
			}
			seen[label] = true
		}
	}
	return nil
}

func (f *FitDemand) Missing() []string {
	if f == nil {
		return nil
	}
	var missing []string
	for _, field := range []struct {
		name string
		miss bool
	}{
		{"styles", len(f.Styles) == 0}, {"chest_cm", !f.namedStockQuery() && f.ChestCM == 0}, {"waist_cm", !f.namedStockQuery() && f.WaistCM == 0},
		{"primary_color", f.PrimaryColor == ""},
		{"fit_each_quantity", !f.ReadOnlyStock && !f.CompareSizes && len(f.Styles) > 1 && f.EachStyleQuantity == 0},
		{"fit_quantity", !f.ReadOnlyStock && !f.CompareSizes && len(f.Styles) <= 1 && f.Quantity == 0 && f.EachStyleQuantity == 0},
	} {
		if field.miss {
			missing = append(missing, field.name)
		}
	}
	return missing
}

// namedStockQuery 表示顾客点名款式、颜色与尺码，只核实该精确 SKU 的库存状态。
func (f *FitDemand) namedStockQuery() bool {
	return f != nil && f.ReadOnlyStock && f.AskedSize != ""
}

func fitQuestion(f *FitDemand) *Question {
	if f == nil {
		return nil
	}
	if len(f.Styles) > 0 && !f.namedStockQuery() {
		if f.ChestCM == 0 && f.WaistCM == 0 {
			return &Question{
				ID: "measurements", Kind: "text",
				Prompt:  "请填写顾客刚确认的净胸围和净腰围（厘米，只填整数，两项用逗号分隔，例如 88,72）。",
				Purpose: "条件确认前不查询商品",
			}
		}
		if f.ChestCM == 0 {
			return &Question{
				ID: "chest_cm", Kind: "text",
				Prompt:  "请填写顾客刚确认的净胸围（厘米，只填整数）。",
				Purpose: "条件确认前不查询商品",
			}
		}
		if f.WaistCM == 0 {
			return &Question{
				ID: "waist_cm", Kind: "text",
				Prompt:  "请填写顾客刚确认的净腰围（厘米，只填整数）。",
				Purpose: "条件确认前不查询商品",
			}
		}
	}
	missing := f.Missing()
	if len(missing) == 0 {
		return nil
	}
	prompt := map[string]string{
		"styles":            "请确认本次要查询的款号。多款用逗号分隔。",
		"chest_cm":          "请填写顾客刚确认的净胸围（厘米，只填整数）。",
		"waist_cm":          "请填写顾客刚确认的净腰围（厘米，只填整数）。",
		"primary_color":     "请确认顾客首选颜色。",
		"fit_quantity":      "请确认顾客要购买几件（只填整数）。",
		"fit_each_quantity": "若顾客确认每款购买相同件数，请输入每款件数；若各款件数不同，请按款分别核实；若只比较尺码，请暂缓可售推荐。",
	}
	return &Question{ID: missing[0], Kind: "text", Prompt: prompt[missing[0]], Purpose: "条件确认前不查询商品"}
}

// FitObservation is a scoped statement about one style/color/size at query time.
type FitObservation struct {
	Style         string   `json:"style"`
	Color         string   `json:"color,omitempty"`
	Size          string   `json:"size,omitempty"`
	SKU           string   `json:"sku,omitempty"`
	Receipt       string   `json:"receipt,omitempty"`
	Guide         string   `json:"guide,omitempty"`
	GuideRevision string   `json:"guide_revision,omitempty"`
	Band          *FitBand `json:"band,omitempty"`
	State         string   `json:"state"`
}

func (o FitObservation) label() string {
	return fmt.Sprintf("%s %s色 %s 码", o.Style, strings.TrimSuffix(o.Color, "色"), o.Size)
}

func validFitBands(bands map[string]FitBand) bool {
	if len(bands) == 0 || len(bands) > 32 {
		return false
	}
	for size, band := range bands {
		if !validFitLabel(size) || !validMeasurementRange(band.Chest) || !validMeasurementRange(band.Waist) {
			return false
		}
	}
	return true
}

func validMeasurementRange(r []int) bool {
	return len(r) == 2 && r[0] > 0 && r[0] <= r[1] && r[1] <= 300
}

func fittedSize(bands map[string]FitBand, chest, waist int) string {
	var result string
	for size, band := range bands {
		if chest < band.Chest[0] || chest > band.Chest[1] || waist < band.Waist[0] || waist > band.Waist[1] {
			continue
		}
		if result != "" {
			return ""
		}
		result = size
	}
	return result
}

func inspectFit(req Request, snap Snapshot) ([]Product, []FitObservation, []Gap, string) {
	var candidates []Product
	var observations []FitObservation
	var gaps []Gap
	var proofGuides []Guide
	if req.Fit != nil && req.Fit.namedStockQuery() {
		for _, style := range req.Fit.Styles {
			p, state := inspectNamedStockSKU(req, snap.Products, style, req.Fit.PrimaryColor, req.Fit.AskedSize)
			obs := FitObservation{Style: style, Color: req.Fit.PrimaryColor, Size: req.Fit.AskedSize, SKU: p.SKU, Receipt: p.Receipt, State: state}
			observations = append(observations, obs)
			switch state {
			case "in_stock":
				candidates = append(candidates, p)
			case "stock_unknown":
				gaps = append(gaps, Gap{SKU: p.SKU, Receipt: p.Receipt, Reason: ReasonMissingStock})
			}
		}
		proof, _ := json.Marshal(struct {
			Observations []FitObservation
			Guides       []Guide
		}{observations, proofGuides})
		return candidates, observations, gaps, sha256Hex(string(proof))
	}
	for _, style := range req.Fit.Styles {
		obs := FitObservation{Style: style}
		var guides []Guide
		for _, guide := range snap.Guides {
			if guide.Style == style && (len(req.Brands) == 0 || slices.Contains(req.Brands, guide.Brand)) {
				guides = append(guides, guide)
			}
		}
		if len(guides) != 1 || !validFitBands(guides[0].FitBands) {
			obs.State = string(ReasonGuideMissing)
			observations = append(observations, obs)
			gaps = append(gaps, Gap{SKU: style, Reason: ReasonGuideMissing})
			continue
		}
		guide := guides[0]
		proofGuides = append(proofGuides, guide)
		obs.Guide, obs.GuideRevision = guide.ID, guide.Revision
		obs.Size = fittedSize(guide.FitBands, req.Fit.ChestCM, req.Fit.WaistCM)
		if obs.Size == "" {
			obs.State = string(ReasonFitUnresolved)
			observations = append(observations, obs)
			gaps = append(gaps, Gap{SKU: style, Reason: ReasonFitUnresolved})
			continue
		}
		band := guide.FitBands[obs.Size]
		obs.Band = &band
		for _, color := range append([]string{req.Fit.PrimaryColor}, req.Fit.FallbackColors...) {
			obs.Color = color
			p, state, gap := inspectFitSKU(req, snap.Products, guide, obs)
			obs.SKU, obs.Receipt, obs.State = p.SKU, p.Receipt, state
			observations = append(observations, obs)
			if gap != "" {
				gaps = append(gaps, Gap{SKU: style, Receipt: p.Receipt, Reason: gap})
				break
			}
			if state == ExclOutOfStock && p.Stock != nil && *p.Stock == 0 {
				if color == req.Fit.PrimaryColor {
					observations = append(observations, wrongSizesInStock(snap.Products, guide, p)...)
				}
				continue
			}
			if state == "in_stock" {
				candidates = append(candidates, p)
			}
			break
		}
	}
	proof, _ := json.Marshal(struct {
		Observations []FitObservation
		Guides       []Guide
	}{observations, proofGuides})
	return candidates, observations, gaps, sha256Hex(string(proof))
}

func wrongSizesInStock(products []Product, guide Guide, matched Product) []FitObservation {
	var alternatives []FitObservation
	for _, p := range products {
		if p.Store != matched.Store || p.Style != matched.Style || p.Color != matched.Color || p.Size == matched.Size ||
			p.Brand != matched.Brand || p.Guide != matched.Guide || !p.OnSale || p.Stock == nil || *p.Stock <= 0 ||
			p.Receipt == "" || p.SKU == "" {
			continue
		}
		if _, ok := guide.FitBands[p.Size]; ok {
			alternatives = append(alternatives, FitObservation{
				Style: p.Style, Color: p.Color, Size: p.Size, SKU: p.SKU, Receipt: p.Receipt,
				Guide: guide.ID, GuideRevision: guide.Revision, State: "wrong_size_in_stock",
			})
		}
	}
	slices.SortFunc(alternatives, func(a, b FitObservation) int { return strings.Compare(a.SKU, b.SKU) })
	return alternatives
}

func inspectNamedStockSKU(req Request, products []Product, style, color, size string) (Product, string) {
	var matches []Product
	for _, p := range products {
		if p.Store == req.Store && p.Style == style && p.Color == color && p.Size == size &&
			(len(req.Brands) == 0 || slices.Contains(req.Brands, p.Brand)) && p.OnSale &&
			p.SKU != "" && p.Receipt != "" {
			matches = append(matches, p)
		}
	}
	if len(matches) != 1 {
		return Product{}, "stock_unknown"
	}
	p := matches[0]
	switch {
	case p.Stock == nil || *p.Stock < 0:
		return p, "stock_unknown"
	case *p.Stock == 0:
		return p, ExclOutOfStock
	default:
		return p, "in_stock"
	}
}

func inspectFitSKU(req Request, products []Product, guide Guide, obs FitObservation) (Product, string, Reason) {
	var matches []Product
	for _, p := range products {
		if p.Store == req.Store && p.Style == obs.Style && p.Color == obs.Color && p.Size == obs.Size &&
			(len(req.Brands) == 0 || slices.Contains(req.Brands, p.Brand)) {
			matches = append(matches, p)
		}
	}
	if len(matches) != 1 || matches[0].SKU == "" || matches[0].Receipt == "" {
		return Product{}, "sku_unverified", ReasonMissingIdentity
	}
	p := matches[0]
	switch {
	case p.Guide != guide.ID || p.Brand != guide.Brand || (len(guide.SKUs) > 0 && !slices.Contains(guide.SKUs, p.SKU)) || !hasAllTags(p.Tags, guide.Tags):
		return p, string(ReasonGuideMismatch), ReasonGuideMismatch
	case !p.OnSale:
		return p, ExclNotOnSale, ReasonFitUnavailable
	case p.Stock == nil || *p.Stock < 0:
		return p, "stock_unknown", ReasonMissingStock
	case *p.Stock == 0:
		return p, ExclOutOfStock, ""
	case *p.Stock < req.Fit.quantityForStyle():
		return p, "insufficient_stock", ""
	case p.PriceFen == nil || *p.PriceFen < 0:
		return p, "price_unverified", ReasonMissingPrice
	case p.Currency != req.Currency:
		return p, ExclCurrency, ""
	case *p.PriceFen > *req.BudgetFen:
		return p, ExclOverBudget, ""
	}
	return p, "in_stock", ""
}

func askedSizeLabel(size string) string {
	if size != "" {
		return size + " 码是否适合"
	}
	return "适合的尺码"
}

func fitSummary(f *FitDemand, observations []FitObservation, items []Item) string {
	var lines, tail []string
	if f != nil && f.namedStockQuery() {
		for _, o := range observations {
			switch o.State {
			case "in_stock":
				lines = append(lines, o.label()+"目前有货。")
			case ExclOutOfStock:
				lines = append(lines, o.label()+"目前缺货。")
			default:
				lines = append(lines, o.label()+"的库存待核实。")
			}
		}
		return strings.Join(lines, "\n")
	}
	seenStyles := make(map[string]bool)
	for _, o := range observations {
		if !seenStyles[o.Style] && o.Size != "" && f.AskedSize != "" {
			if o.Size == f.AskedSize {
				lines = append(lines, fmt.Sprintf("%s 的尺码表与您询问的 %s 码一致。", o.Style, f.AskedSize))
			} else {
				lines = append(lines, fmt.Sprintf("您问到 %s 码，%s 的尺码表按您的净体围对应 %s 码。", f.AskedSize, o.Style, o.Size))
			}
			seenStyles[o.Style] = true
		}
		switch o.State {
		case string(ReasonGuideMissing):
			lines = append(lines, o.Style+" 的对应尺码表待核实，暂无法确认"+askedSizeLabel(f.AskedSize)+"。")
		case string(ReasonFitUnresolved):
			lines = append(lines, o.Style+" 的尺码表无法确定同时适合净胸围和净腰围的单一码。")
		case ExclOutOfStock:
			lines = append(lines, o.label()+"目前缺货。")
		case "wrong_size_in_stock":
			lines = append(lines, o.label()+"有货，但尺码表显示不符合您的净体围。")
		case "stock_unknown":
			lines = append(lines, o.label()+"的库存待核实。")
		case "insufficient_stock":
			lines = append(lines, o.label()+" 当前可售件数不足。")
		case ExclOverBudget:
			lines = append(lines, o.label()+" 超出每件预算。")
		case ExclCurrency, ExclNotOnSale, "sku_unverified", "price_unverified", string(ReasonGuideMismatch):
			lines = append(lines, o.label()+" 的可售条件待核实。")
		case "in_stock":
			for _, item := range items {
				if item.SKU != o.SKU {
					continue
				}
				price := formatMoney(item.Currency, *item.PriceFen)
				priority := false
				if o.Color != f.PrimaryColor && f.AvailabilityFirst && len(f.Styles) == 1 &&
					o.Style == f.Styles[0] && slices.Contains(f.FallbackColors, o.Color) && f.PrimaryColor != "" {
					priority = len(items) == 1 && slices.ContainsFunc(observations, func(other FitObservation) bool {
						return other.Style == o.Style && other.Size == o.Size && other.Color == f.PrimaryColor &&
							other.State == ExclOutOfStock
					})
				}
				switch {
				case o.Color == f.PrimaryColor:
					lines = append(lines, fmt.Sprintf("按该款尺码表，建议 %s。目前有货，单价 %s。", o.label(), price))
				case priority:
					lines = append([]string{fmt.Sprintf("%s目前有货，单价 %s。", o.label(), price)}, lines...)
					tail = append(tail, fmt.Sprintf("按该款尺码表建议 %s 码。您同意缺货时换色，所以为您核对了这个备选。", o.Size))
				default:
					lines = append(lines, fmt.Sprintf("按该款尺码表建议 %s 码。您允许缺货时换色，%s 目前有货，单价 %s。您想看看这个颜色吗？", o.Size, o.label(), price))
				}
			}
		}
	}
	lines = append(lines, tail...)
	return strings.Join(lines, "\n")
}

func (f *FitDemand) fillMissing(answer *FitDemand) {
	if len(f.Styles) == 0 {
		f.Styles = slices.Clone(answer.Styles)
	}
	if f.ChestCM == 0 {
		f.ChestCM = answer.ChestCM
	}
	if f.WaistCM == 0 {
		f.WaistCM = answer.WaistCM
	}
	if f.PrimaryColor == "" {
		f.PrimaryColor = answer.PrimaryColor
	}
	if f.Quantity == 0 {
		f.Quantity = answer.Quantity
	}
	if f.EachStyleQuantity == 0 {
		f.EachStyleQuantity = answer.EachStyleQuantity
	}
}

func (f *FitDemand) quantityForStyle() int {
	if f.EachStyleQuantity > 0 {
		return f.EachStyleQuantity
	}
	return f.Quantity
}

// CheckFitDraft checks the scoped facts and customer-facing copy against a new snapshot.
func CheckFitDraft(req Request, snap Snapshot, proof, draft string) error {
	namedStock := req.Fit != nil && req.Fit.namedStockQuery()
	if req.Fit == nil || req.Fit.validate() != nil || len(req.Fit.Missing()) > 0 || (!namedStock && (req.BudgetFen == nil || req.Limit <= 0)) {
		return fmt.Errorf("草稿缺少可复核的款式条件")
	}
	products, observations, gaps, currentProof := inspectFit(req, snap)
	if len(gaps) != 0 || proof == "" || currentProof != proof {
		return fmt.Errorf("尺码表或首选规格的库存依据已变化")
	}
	snap.Products = products
	v := verifyFacts(req, snap)
	items, _ := selectItems(req, v)
	if len(v.gaps) != 0 || len(items) == 0 || draft == "" || draft != fitSummary(req.Fit, observations, items) {
		return fmt.Errorf("草稿的尺码、颜色、库存或价格与当前资料不一致")
	}
	return nil
}
