package backend

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"teda/internal/presales"
)

func TestPresalesLanguageRejectsUngroundedFit(t *testing.T) {
	for _, tc := range []struct{ name, words, fit, evidence string }{
		{"invented-size", "红色 D17，觉得 L 码大", `"asked_size":"M"`, `"asked_size":"L 码"`},
		{"wrong-style", "D170", `"styles":["D17"]`, `"styles":"D170"`},
		{"wrong-quantity", "买一件", `"quantity":2`, `"quantity":"买一件"`},
		{"no-permission", "白色 D17，白色没货也不要红色。", `"primary_color":"白","fallback_colors":["红"]`, `"primary_color":"白色 D17","fallback_colors":"白色没货也不要红色"`},
		{"unknown-stock", "白色库存还没确认，红色也可以。", `"primary_color":"白","fallback_colors":["红"]`, `"primary_color":"白色","fallback_colors":"白色库存还没确认，红色也可以"`},
		{"missing-current-source", "只要白色", `"primary_color":"白","fallback_colors":["红"]`, `"primary_color":"只要白色","fallback_colors":"白色没货才换红色"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := `{"operation":"recommend","store_target":"local","fit":{` + tc.fit + `},"evidence":{` + tc.evidence + `}}`
			if _, err := readPresalesTurn(presales.DemandInput{CustomerWords: tc.words}, raw); err == nil {
				t.Fatal("unverified conditions reached the formal demand")
			}
		})
	}
}

func TestPresalesLanguageBudgetAndAllocationStayScoped(t *testing.T) {
	for _, tc := range []struct {
		words, quote string
		fit          presales.FitDemand
		want         bool
	}{
		{"D17买一件，预算300元", "预算300元", presales.FitDemand{Styles: []string{"D17"}, Quantity: 1}, true},
		{"D17买两件，预算300元", "预算300元", presales.FitDemand{Styles: []string{"D17"}, Quantity: 2}, false},
		{"D17和D18合计预算300元", "预算300元", presales.FitDemand{Styles: []string{"D17", "D18"}, Quantity: 2}, false},
		{"D17写的是300元", "300元", presales.FitDemand{Styles: []string{"D17"}, Quantity: 1}, false},
		{"D17买一件，总预算300元", "预算300元", presales.FitDemand{Styles: []string{"D17"}, Quantity: 1}, false},
	} {
		t.Run(tc.words, func(t *testing.T) {
			fen, currency, ok := presalesTurnBudgetEvidence(presales.DemandInput{CustomerWords: tc.words, CurrencyHint: "CNY"}, tc.quote, &tc.fit)
			if ok != tc.want || (ok && (fen != 30000 || currency != "CNY")) {
				t.Fatalf("须按已确认的单件语境核对预算分值: %d %s %v", fen, currency, ok)
			}
		})
	}
	d, err := readPresalesTurn(presales.DemandInput{CustomerWords: "D17 和 D18 各买一件"}, `{"operation":"recommend","store_target":"local","fit":{"styles":["D17","D18"]},"evidence":{"styles":"D17 和 D18","quantity":"各买一件"}}`)
	if err != nil || d.Fit == nil || d.Fit.EachStyleQuantity != 1 || d.Fit.Quantity != 2 {
		t.Fatalf("宿主须从明确逐款引文得出每款数量: %+v / %v", d, err)
	}
}

func TestPresalesLanguageOneStyleDefaultsWithoutQuantity(t *testing.T) {
	const words = "请看 D17 的尺码。"
	const raw = `{"operation":"recommend","store_target":"local","fit":{"styles":["D17"]},"evidence":{"styles":"D17"}}`
	d, err := readPresalesTurn(presales.DemandInput{CustomerWords: words}, raw)
	if err != nil || d.Fit == nil || d.Fit.Quantity != 0 || d.Limit != 1 {
		t.Fatalf("指定一款可得推荐款数，不能推断购买件数: %+v %v", d, err)
	}
}

func TestPresalesLanguageDiscardsOnlyGroundedRedundantColor(t *testing.T) {
	for _, tc := range []struct {
		name, words, primary, primaryQuote, fallbackQuote string
		fallbacks, expected                               []string
		valid                                             bool
	}{
		{name: "same evidence", words: "我选红色。", primary: "红", primaryQuote: "红色", fallbackQuote: "红色", fallbacks: []string{"红"}, valid: true},
		{name: "model invented different fallback", words: "我选红色。", primary: "红", primaryQuote: "红色", fallbackQuote: "红色", fallbacks: []string{"红", "白"}},
		{name: "missing primary", words: "我选红色。", fallbackQuote: "红色", fallbacks: []string{"红"}},
		{name: "availability only", words: "红色缺货。", primary: "红", primaryQuote: "红色", fallbackQuote: "红色", fallbacks: []string{"红"}},
		{name: "rejected", words: "红色不要了。", primary: "红", primaryQuote: "红色", fallbackQuote: "红色", fallbacks: []string{"红"}},
		{name: "hypothesis only", words: "如果价钱合适，红色可以。", primary: "红", primaryQuote: "红色可以", fallbackQuote: "红色可以", fallbacks: []string{"红"}},
		{name: "quotation invented", words: "我没有选颜色。", primary: "红", primaryQuote: "红色可以", fallbackQuote: "红色可以", fallbacks: []string{"红"}},
		{name: "question only", words: "红色可以？", primary: "红", primaryQuote: "红色可以", fallbackQuote: "红色可以", fallbacks: []string{"红"}},
		{name: "multiple unranked colors", words: "红色或白色都行。", primary: "红", primaryQuote: "红色", fallbackQuote: "红色", fallbacks: []string{"红"}},
		{name: "a second color has separate authorization", words: "我优先红色，红色没货的话白色也可以。", primary: "红", primaryQuote: "我优先红色", fallbackQuote: "红色没货的话白色也可以", fallbacks: []string{"白"}, expected: []string{"白"}, valid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(presalesTurn{Operation: "recommend", StoreTarget: "local",
				Fit:      &presales.FitDemand{PrimaryColor: tc.primary, FallbackColors: tc.fallbacks},
				Evidence: map[string]string{"primary_color": tc.primaryQuote, "fallback_colors": tc.fallbackQuote}})
			if err != nil {
				t.Fatal(err)
			}
			demand, err := readPresalesTurn(presales.DemandInput{CustomerWords: tc.words}, string(raw))
			if (err == nil) != tc.valid {
				t.Fatalf("valid=%t, received %v", tc.valid, err)
			}
			if tc.valid && (demand.Fit.PrimaryColor != tc.primary || strings.Join(demand.Fit.FallbackColors, ",") != strings.Join(tc.expected, ",")) {
				t.Fatalf("unexpected color permissions: %+v", demand.Fit)
			}
		})
	}
}

func TestPresalesLanguageDoesNotReduceCompositeColor(t *testing.T) {
	for _, tc := range []struct{ words, fit, evidence string }{
		{"我只选墨绿色，帮我看看哪种版型。", `"primary_color":"绿"`, `"primary_color":"绿色"`},
		{"要深蓝色 D17，预算不限。", `"primary_color":"蓝"`, `"primary_color":"蓝色"`},
		{"优先蓝色，如果深蓝色没有就换白色。", `"primary_color":"蓝","fallback_colors":["白"]`, `"primary_color":"优先蓝色","fallback_colors":"蓝色没有就换白色"`},
		{"要墨绿色，或者也能看看红色。", `"primary_color":"红"`, `"primary_color":"墨绿色"`},
	} {
		t.Run(tc.words, func(t *testing.T) {
			raw := `{"operation":"recommend","store_target":"local","fit":{` + tc.fit + `},"evidence":{` + tc.evidence + `}}`
			demand, err := readPresalesTurn(presales.DemandInput{CustomerWords: tc.words}, raw)
			if err == nil && (demand.Fit.PrimaryColor != "" || len(demand.Fit.FallbackColors) > 0) {
				t.Fatalf("复合色形成具体颜色条件：%+v", demand.Fit)
			}
		})
	}
	if presalesAlternativeConsent("深红色也可以", "红色也可以", "红") {
		t.Fatal("截短的复合色获得了后备色许可")
	}
}

func TestPresalesLanguageKeepsUnsupportedColorOpenForClarification(t *testing.T) {
	words := "我只选墨绿色 D17，净胸围 88 厘米、腰围 72 厘米。"
	raw := `{"operation":"recommend","store_target":"local","fit":{"styles":["D17"],"primary_color":"墨绿","chest_cm":88,"waist_cm":72},"evidence":{"styles":"D17","primary_color":"我只选墨绿色","chest_cm":"净胸围 88 厘米","waist_cm":"腰围 72 厘米"}}`
	demand, err := readPresalesTurn(presales.DemandInput{CustomerWords: words}, raw)
	if err != nil || demand.Fit == nil || demand.Fit.PrimaryColor != "" ||
		!slices.Contains(demand.Fit.Missing(), "primary_color") ||
		demand.Fit.ChestCM != 88 || demand.Fit.WaistCM != 72 {
		t.Fatalf("不支持的完整颜色应保持待确认，已核实尺寸应保留：%+v %v", demand.Fit, err)
	}
}

func TestPresalesLanguageShortReferences(t *testing.T) {
	input := func(words string) presales.DemandInput {
		return presales.DemandInput{CustomerWords: words, CurrencyHint: "CNY", AuthorizedStore: "store", AuthorizedTeam: "team"}
	}
	checkShape := func(t *testing.T, words string) {
		t.Helper()
		if !presalesShortRefsShape(words, "CNY", false, false) {
			t.Fatalf("样例不满足短结构: %q", words)
		}
	}
	raw := func(t *testing.T, refs map[string][]int) string {
		t.Helper()
		return string(mustJSON(t, presalesShortTurn{Operation: "recommend", StoreTarget: "local", EvidenceRefs: refs}))
	}
	// over 中值为 nil 表示删除该引用键。
	derive := func(base map[string][]int, over map[string][]int) map[string][]int {
		out := make(map[string][]int, len(base)+len(over))
		for k, v := range base {
			out[k] = v
		}
		for k, v := range over {
			if v == nil {
				delete(out, k)
			} else {
				out[k] = v
			}
		}
		return out
	}

	t.Run("正例覆盖净双围通勤换色预算一件", func(t *testing.T) {
		words := "款号B305。净胸围84厘米、净腰围68厘米。买一件。预算600元。通勤穿。我选黑色。缺货可换白色。"
		checkShape(t, words)
		demand, err := readPresalesShortTurn(input(words), raw(t, map[string][]int{
			"styles": {1}, "chest_cm": {2}, "waist_cm": {2}, "quantity": {3},
			"budget_fen": {4}, "occasion": {5}, "primary_color": {6}, "fallback_colors": {7},
		}))
		if err != nil {
			t.Fatalf("正例应通过: %v", err)
		}
		if demand.Fit == nil {
			t.Fatal("缺少 fit")
		}
		fit := demand.Fit
		if fit.Quantity != 1 || fit.ChestCM != 84 || fit.WaistCM != 68 {
			t.Fatalf("数量或净双围错误: %+v", fit)
		}
		if fit.PrimaryColor != "黑" || len(fit.FallbackColors) != 1 || fit.FallbackColors[0] != "白" {
			t.Fatalf("主色或授权换色错误: %+v", fit)
		}
		if demand.BudgetFen == nil || *demand.BudgetFen != 60000 || demand.Occasion != "通勤" {
			t.Fatalf("预算或场合错误: %+v %q", demand, demand.Occasion)
		}
	})

	shortWords := "款号A102。净胸围86厘米。我选黑色。"
	shortRefs := map[string][]int{"styles": {1}, "chest_cm": {2}, "primary_color": {3}}
	t.Run("首项错引拒绝", func(t *testing.T) {
		checkShape(t, shortWords)
		if _, err := readPresalesShortTurn(input(shortWords), raw(t, derive(shortRefs, map[string][]int{"styles": {2}}))); err == nil {
			t.Fatal("styles 错引应拒绝")
		}
	})
	t.Run("换色授权明确但未选不补", func(t *testing.T) {
		words := shortWords + "缺货可换白色。"
		checkShape(t, words)
		demand, err := readPresalesShortTurn(input(words), raw(t, shortRefs))
		if err != nil {
			t.Fatalf("未选替换色时应通过: %v", err)
		}
		if demand.Fit == nil || demand.Fit.PrimaryColor != "黑" || len(demand.Fit.FallbackColors) != 0 {
			t.Fatalf("未选的替换色不得补入: %+v", demand.Fit)
		}
	})
	t.Run("选替换色无许可拒绝", func(t *testing.T) {
		words := shortWords + "白色。"
		checkShape(t, words)
		if _, err := readPresalesShortTurn(input(words), raw(t, derive(shortRefs, map[string][]int{"fallback_colors": {4}}))); err == nil {
			t.Fatal("无许可替换色应拒绝")
		}
	})
	t.Run("只读库存与购买数量冲突精确拒绝", func(t *testing.T) {
		words := shortWords + "买两件。只查库存。"
		checkShape(t, words)
		_, err := readPresalesShortTurn(input(words), raw(t, derive(shortRefs, map[string][]int{"quantity": {4}, "read_only_stock": {5}})))
		if err != presalesLanguageEvidenceProblem("只读库存意图不得绑定购买件数") {
			t.Fatalf("应精确命中共存冲突: %T %v", err, err)
		}
	})
	t.Run("卖光疑问不判只读精确拒绝", func(t *testing.T) {
		words := shortWords + "卖光了吗？"
		checkShape(t, words)
		_, err := readPresalesShortTurn(input(words), raw(t, derive(shortRefs, map[string][]int{"read_only_stock": {4}})))
		if err != presalesLanguageEvidenceProblem("只读库存意图") {
			t.Fatalf("纯疑问应精确报只读库存意图: %T %v", err, err)
		}
	})

	pricePrefix := "款号C740。一件100元以内。净胸围90厘米。净腰围70厘米。"
	basePriceRefs := map[string][]int{
		"styles": {1}, "budget_fen": {2}, "chest_cm": {3}, "waist_cm": {4},
		"primary_color": {5}, "occasion": {5},
	}
	priceRefs := derive(basePriceRefs, map[string][]int{"fallback_colors": {6}})
	priceWords := pricePrefix + "参加活动我选黑色。缺货可换白色。"

	t.Run("单价schema与正向轮次", func(t *testing.T) {
		checkShape(t, priceWords)
		schema, ok := presalesPriceCapTurn(input(priceWords))
		if !ok {
			t.Fatal("应进入单价分支")
		}
		var parsed struct {
			Properties struct {
				EvidenceRefs struct {
					Properties map[string]struct {
						Items struct {
							Enum []int `json:"enum"`
						} `json:"items"`
					} `json:"properties"`
				} `json:"evidence_refs"`
			} `json:"properties"`
		}
		if err := json.Unmarshal([]byte(schema), &parsed); err != nil {
			t.Fatalf("schema 解码失败: %v", err)
		}
		props := parsed.Properties.EvidenceRefs.Properties
		if _, ok := props["quantity"]; ok {
			t.Fatal("单价 schema 不得包含 quantity")
		}
		if _, ok := props["read_only_stock"]; ok {
			t.Fatal("条件换色不得生成为只读库存")
		}
		for name, want := range priceRefs {
			if got := props[name].Items.Enum; !slices.Equal(got, want) {
				t.Fatalf("%s 候选编号应为 %v, got %v", name, want, got)
			}
		}
		demand, err := readPresalesPriceTurn(input(priceWords), raw(t, priceRefs))
		if err != nil {
			t.Fatalf("单价正例应通过: %v", err)
		}
		if demand.Fit == nil {
			t.Fatal("缺少 fit")
		}
		fit := demand.Fit
		if fit.ChestCM != 90 || fit.WaistCM != 70 || fit.Quantity != 0 || fit.ReadOnlyStock {
			t.Fatalf("胸腰、数量或只读错误: %+v", fit)
		}
		if fit.PrimaryColor != "黑" || len(fit.FallbackColors) != 1 || fit.FallbackColors[0] != "白" ||
			demand.BudgetFen == nil || *demand.BudgetFen != 10000 || demand.Occasion != "活动" {
			t.Fatalf("换色、预算或场合错误: %+v %q", demand, demand.Occasion)
		}
	})

	t.Run("真实买两件走旧分支", func(t *testing.T) {
		buyWords := pricePrefix + "我选黑色。买两件。"
		checkShape(t, buyWords)
		if _, ok := presalesPriceCapTurn(input(buyWords)); ok {
			t.Fatal("买两件应走旧分支")
		}
	})

	t.Run("价格漏引冲突与错引拒绝", func(t *testing.T) {
		wrongGirth := derive(priceRefs, map[string][]int{"chest_cm": {4}, "waist_cm": {4}})
		badOccasion := derive(basePriceRefs, map[string][]int{"occasion": {6}})
		missingOccasion := derive(priceRefs, map[string][]int{"occasion": nil})
		cases := []struct {
			name, suffix string
			refs         map[string][]int
			want         string
		}{
			{"胸腰错引", "参加活动我选黑色。缺货可换白色。", wrongGirth, ""},
			{"促销活动价误作场合", "我选黑色。促销活动价。", badOccasion, ""},
			{"否定活动误作场合", "我选黑色。不要参加活动。", badOccasion, ""},
			{"漏引场合", "参加活动我选黑色。缺货可换白色。", missingOccasion, "请确认穿着场合"},
			{"异段场合冲突", "我选黑色通勤穿。约会穿。", basePriceRefs, "请确认穿着场合"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				words := pricePrefix + tc.suffix
				checkShape(t, words)
				_, err := readPresalesPriceTurn(input(words), raw(t, tc.refs))
				if tc.want == "" {
					if err == nil {
						t.Fatal("错引或无效场合应拒绝")
					}
					return
				}
				if err != presalesLanguageEvidenceProblem(tc.want) {
					t.Fatalf("应精确拒绝: %T %v", err, err)
				}
			})
		}
	})
}
