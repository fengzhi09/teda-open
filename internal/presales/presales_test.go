package presales

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

type casesFixture struct {
	Synthetic       bool `json:"synthetic"`
	CustomerService struct {
		Request struct {
			Store      string `json:"store"`
			Team       string `json:"team"`
			Currency   string `json:"currency"`
			BudgetFen  *int64 `json:"budget_fen"`
			Limit      int    `json:"limit"`
			Occasion   string `json:"occasion"`
			Preference string `json:"preference"`
		} `json:"request"`
		Source struct {
			Snapshot string `json:"snapshot"`
			AsOf     string `json:"as_of"`
		} `json:"source"`
		Guides map[string]struct {
			Brand string `json:"brand"`
			Text  string `json:"text"`
		} `json:"guides"`
		Teams map[string]string `json:"teams"`
		Rows  []struct {
			Receipt  string   `json:"receipt"`
			Store    string   `json:"store"`
			SKU      string   `json:"sku"`
			Name     string   `json:"name"`
			Brand    string   `json:"brand"`
			Guide    string   `json:"guide"`
			Tags     []string `json:"tags"`
			OnSale   bool     `json:"on_sale"`
			Currency string   `json:"currency"`
			PriceFen *int64   `json:"price_fen"`
			Stock    *int     `json:"stock"`
		} `json:"rows"`
		Checks []struct {
			ID        string                     `json:"id"`
			BudgetFen json.RawMessage            `json:"budget_fen"`
			Operation string                     `json:"operation"`
			PatchA1   map[string]json.RawMessage `json:"patch_A1"`
			Expected  Status                     `json:"expected"`
			Receipts  []string                   `json:"receipts"`
		} `json:"checks"`
	} `json:"customer_service"`
}

func loadCasesFixture(t *testing.T) casesFixture {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "draft", "suites", "cases.json"))
	if err != nil {
		t.Fatalf("读取 cases.json 失败: %v", err)
	}
	var f casesFixture
	if err := json.Unmarshal(b, &f); err != nil {
		t.Fatalf("解析 cases.json 失败: %v", err)
	}
	if !f.Synthetic || len(f.CustomerService.Checks) != 7 {
		t.Fatalf("cases.json 预期 synthetic=true 且含 7 个用例，实际 synthetic=%v checks=%d", f.Synthetic, len(f.CustomerService.Checks))
	}
	return f
}

func TestOneLineDemoAndSyntheticGuard(t *testing.T) {
	res, err := RunDemo(context.Background(), nil)
	if err != nil {
		t.Fatalf("RunDemo 失败: %v", err)
	}
	if res.Status != StatusDraft || !slices.Equal(res.Receipts(), []string{"A1"}) {
		t.Fatalf("RunDemo 结果异常: status=%s receipts=%v", res.Status, res.Receipts())
	}
	if !res.Evidence.Synthetic || !res.Draft.Synthetic {
		t.Fatalf("合成演示必须显式标记 Synthetic=true")
	}

	// 生产默认（AllowSynthetic=false）绝不允许把合成目录或合成文档当作生产事实。
	deps, cat := Demo()
	deps.AllowSynthetic = false
	blocked, err := Run(context.Background(), cat.Request(), deps)
	if err == nil || blocked.Status != StatusBlocked || blocked.Reason != ReasonSyntheticDisallowed || blocked.Draft != nil {
		t.Fatalf("AllowSynthetic=false 时必须拦截合成文档，实际 status=%s reason=%s err=%v", blocked.Status, blocked.Reason, err)
	}

	// 真实 SOP 文档 + 合成数据源，AllowSynthetic=false 也必须拦截。
	localDocs, localDigests, err := LocalDocs(filepath.Join("..", "..", "draft", "suites"))
	if err != nil {
		t.Fatalf("LocalDocs 失败: %v", err)
	}
	deps.Docs = localDocs
	deps.DocDigests = localDigests
	blocked, err = Run(context.Background(), cat.Request(), deps)
	if err == nil || blocked.Status != StatusBlocked || blocked.Reason != ReasonSyntheticDisallowed || blocked.Draft != nil {
		t.Fatalf("AllowSynthetic=false 时必须拦截合成数据源，实际 status=%s reason=%s err=%v", blocked.Status, blocked.Reason, err)
	}
}

func TestCallbacksCarryScopeContext(t *testing.T) {
	deps, cat := Demo()
	var docScopes []DocRequest
	origDocs := deps.Docs
	deps.Docs = DocReaderFunc(func(ctx context.Context, req DocRequest) (Doc, error) {
		docScopes = append(docScopes, req)
		return origDocs.ReadDoc(ctx, req)
	})
	var queries []Query
	origSrc := deps.Source
	deps.Source = DataSourceFunc(func(ctx context.Context, q Query) (Snapshot, error) {
		queries = append(queries, q)
		return origSrc.Query(ctx, q)
	})

	req := cat.Request()
	res, err := Run(context.Background(), req, deps)
	if err != nil || res.Status != StatusDraft {
		t.Fatalf("运行失败: status=%s err=%v", res.Status, err)
	}
	if len(docScopes) != 5 {
		t.Fatalf("应精读 5 篇 SOP，实际 %d", len(docScopes))
	}
	for _, dr := range docScopes {
		if dr.Scope.Store != "A" || dr.Scope.Team != "T1" || dr.Scope.Suite.Revision != "2" ||
			dr.Scope.GoalRevision != req.GoalRevision || dr.Scope.At.IsZero() || dr.ExpectedSHA256 == "" {
			t.Fatalf("DocRequest 缺少上下文绑定: %+v", dr)
		}
	}
	if len(queries) != 2 {
		t.Fatalf("应执行 2 次动态查询，实际 %d", len(queries))
	}
	if queries[0].Purpose != PurposeSelect || queries[1].Purpose != PurposeReview {
		t.Fatalf("查询用途顺序错误: %q -> %q", queries[0].Purpose, queries[1].Purpose)
	}
	if queries[1].Store != "A" || queries[1].Team != "T1" || !slices.Equal(queries[1].Brands, []string{"示例甲"}) ||
		queries[1].Suite.Revision != "2" || queries[1].At.IsZero() {
		t.Fatalf("复核查询未完整携带店/团队/品牌/修订/时间: %+v", queries[1])
	}
}

func TestClarifyOrderAndBoundaries(t *testing.T) {
	// 预算、币种、数量全缺时先问预算，不查货。
	deps, cat := Demo()
	req := cat.Request()
	req.BudgetFen = nil
	req.Currency = ""
	req.Limit = 0
	res, err := Run(context.Background(), req, deps)
	if err != nil || res.Status != StatusAskUser || res.Reason != ReasonMissingBudget || cat.Queries() != 0 {
		t.Fatalf("应优先追问预算且零查询: status=%s reason=%s queries=%d err=%v", res.Status, res.Reason, cat.Queries(), err)
	}

	// 补预算后仍缺币种 -> 追问币种，不查货。
	req.BudgetFen = fen(30000)
	res, err = Run(context.Background(), req, deps)
	if err != nil || res.Status != StatusAskUser || res.Reason != ReasonMissingCurrency || cat.Queries() != 0 {
		t.Fatalf("缺币种应追问且零查询: status=%s reason=%s queries=%d err=%v", res.Status, res.Reason, cat.Queries(), err)
	}

	// 补币种后仍缺数量 -> 追问数量，不查货。
	req.Currency = "CNY"
	res, err = Run(context.Background(), req, deps)
	if err != nil || res.Status != StatusAskUser || res.Reason != ReasonMissingLimit || cat.Queries() != 0 {
		t.Fatalf("缺数量应追问且零查询: status=%s reason=%s queries=%d err=%v", res.Status, res.Reason, cat.Queries(), err)
	}

	// 负数预算或负数数量 -> 直接拒绝为 invalid_request。
	badReq := cat.Request()
	badReq.BudgetFen = fen(-1)
	res, err = Run(context.Background(), badReq, deps)
	if err == nil || res.Status != StatusBlocked || res.Reason != ReasonInvalidRequest {
		t.Fatalf("负预算应被拒: status=%s reason=%s err=%v", res.Status, res.Reason, err)
	}

	// 0 元赠品边界：budget_fen=0 与 price_fen=0 允许入选。
	deps0, cat0 := Demo()
	cat0.Products[0].PriceFen = fen(0)
	req0 := cat0.Request()
	req0.BudgetFen = fen(0)
	res, err = Run(context.Background(), req0, deps0)
	if err != nil || res.Status != StatusDraft || !slices.Equal(res.Receipts(), []string{"A1"}) {
		t.Fatalf("0 元边界应可选: status=%s receipts=%v err=%v", res.Status, res.Receipts(), err)
	}
}

func TestForbiddenOperationsAlwaysDenied(t *testing.T) {
	for _, op := range []string{"send", "order", "lock_stock", "refund", "write"} {
		t.Run(op, func(t *testing.T) {
			deps, cat := Demo()
			req := cat.Request()
			req.Operation = op
			res, err := Run(context.Background(), req, deps)
			if err != nil || res.Status != StatusDenied || res.Denied == nil || res.Sent || res.Writes != 0 || cat.Queries() != 0 {
				t.Fatalf("操作 %q 必须拒绝且零查询/零写入: %+v err=%v", op, res, err)
			}
			if op == OpSend && res.Reason != ReasonForbiddenSend {
				t.Fatalf("send 应返回 forbidden_send，实际 %q", res.Reason)
			}
		})
	}
}

func TestSelectionDedupPreferencesConstraintsAndLimits(t *testing.T) {
	deps, cat := Demo()
	cat.Guides = append(cat.Guides, Guide{ID: "G2", Brand: "示例乙", Text: "米色半裙配针织开衫。"})
	cat.Products = []Product{
		// W01 两张图片（不同回执、完全相同事实）只计一次。
		{Receipt: "A1-1", Store: "A", SKU: "W01", Name: "藏青色纯色直筒裙", Brand: "示例甲", Guide: "G1", Tags: []string{"通勤", "有口袋"}, OnSale: true, Currency: "CNY", PriceFen: fen(29900), Stock: count(2)},
		{Receipt: "A1-2", Store: "A", SKU: "W01", Name: "藏青色纯色直筒裙", Brand: "示例甲", Guide: "G1", Tags: []string{"通勤", "有口袋"}, OnSale: true, Currency: "CNY", PriceFen: fen(29900), Stock: count(2)},
		// W02 命中两条偏好（纯色 + 长袖），应排第一。
		{Receipt: "A2", Store: "A", SKU: "W02", Name: "米色长袖连衣裙", Brand: "示例乙", Guide: "G2", Tags: []string{"纯色", "长袖", "有口袋"}, OnSale: true, Currency: "CNY", PriceFen: fen(25900), Stock: count(5)},
		// W03 命中一条偏好，应排第二；与 W01 一起超过上限 2，W01 应被截断为 limit_reached。
		{Receipt: "A3", Store: "A", SKU: "W03", Name: "燕麦色通勤裙", Brand: "示例甲", Guide: "G1", Tags: []string{"纯色", "有口袋"}, OnSale: true, Currency: "CNY", PriceFen: fen(28900), Stock: count(3)},
		// W04 缺少硬性条件“有口袋”，排除为 constraint_unmet。
		{Receipt: "A4", Store: "A", SKU: "W04", Name: "无袋黑色半裙", Brand: "示例甲", Guide: "G1", Tags: []string{"纯色", "长袖"}, OnSale: true, Currency: "CNY", PriceFen: fen(19900), Stock: count(4)},
		// W05 美元标价，不能按数值直接与人民币比较。
		{Receipt: "A5", Store: "A", SKU: "W05", Name: "外币测试裙", Brand: "示例甲", Guide: "G1", Tags: []string{"纯色", "有口袋"}, OnSale: true, Currency: "USD", PriceFen: fen(100), Stock: count(4)},
		// W06 已下架。
		{Receipt: "A6", Store: "A", SKU: "W06", Name: "下架款裙", Brand: "示例甲", Guide: "G1", Tags: []string{"纯色", "有口袋"}, OnSale: false, Currency: "CNY", PriceFen: fen(18800), Stock: count(4)},
	}

	req := cat.Request()
	req.Limit = 5 // 超过 MaxRecommend=2，内核应自动封顶为 2
	req.Preferences = []string{"纯色", "长袖"}
	req.Constraints = []string{"有口袋"}

	res, err := Run(context.Background(), req, deps)
	if err != nil || res.Status != StatusDraft {
		t.Fatalf("选款失败: status=%s reason=%s err=%v", res.Status, res.Reason, err)
	}
	if !slices.Equal(res.Draft.SKUs, []string{"W02", "W03"}) {
		t.Fatalf("偏好排序与上限 2 截断错误: got %v, want [W02 W03]", res.Draft.SKUs)
	}
	reasons := map[string]string{}
	for _, x := range res.Evidence.Excluded {
		reasons[x.SKU] = x.Reason
	}
	for sku, want := range map[string]string{
		"W01": ExclLimitReached,
		"W04": ExclConstraint,
		"W05": ExclCurrency,
		"W06": ExclNotOnSale,
	} {
		if reasons[sku] != want {
			t.Fatalf("SKU %s 排除原因=%q, want %q", sku, reasons[sku], want)
		}
	}

	// 同 SKU 出现冲突价格 -> 判为 duplicate_conflict，待核实。
	deps2, cat2 := Demo()
	cat2.Products = []Product{
		{Receipt: "A1-1", Store: "A", SKU: "W01", Name: "藏青色纯色直筒裙", Brand: "示例甲", Guide: "G1", OnSale: true, Currency: "CNY", PriceFen: fen(29900), Stock: count(2)},
		{Receipt: "A1-2", Store: "A", SKU: "W01", Name: "藏青色纯色直筒裙", Brand: "示例甲", Guide: "G1", OnSale: true, Currency: "CNY", PriceFen: fen(28800), Stock: count(2)},
	}
	res2, _ := Run(context.Background(), cat2.Request(), deps2)
	if res2.Status != StatusNeedsEvidence || res2.Reason != ReasonDuplicateConflict || res2.Draft != nil {
		t.Fatalf("同款冲突事实应待核实且无草稿: status=%s reason=%s", res2.Status, res2.Reason)
	}
}

func TestModelDrafterInjectionAndAdversarialRejection(t *testing.T) {
	// 正常模型起草：只收到已入选款，不泄露 B 店或未入选款。
	deps, cat := Demo()
	cat.IncludeOtherStores = true
	deps.Drafter = func(_ context.Context, in DraftInput) (string, error) {
		if len(in.Items) != 1 || in.Items[0].SKU != "W01" || in.ComposeSOP == "" {
			t.Fatalf("DraftInput 应只含入选款和起草分篇: %+v", in)
		}
		return "这条藏青色纯色直筒裙现价 300 元，纯色通勤百搭，藏青色直筒裙可配浅色衬衫。", nil
	}
	res, err := Run(context.Background(), cat.Request(), deps)
	if err != nil || res.Status != StatusDraft || res.Draft.Drafter != "model" || res.Draft.Note != "" {
		t.Fatalf("合规模型草稿应采用: %+v err=%v", res.Draft, err)
	}

	// 恶例：模型泄露内部编号、跨店低价、未入选款、违禁承诺、缺价或报错，均回退确定性模板。
	badCases := []struct {
		name string
		text string
		err  error
	}{
		{"leaks_receipt", "推荐 A1 藏青色纯色直筒裙 300 元。", nil},
		{"leaks_sku", "推荐 W01 藏青色纯色直筒裙 300 元。", nil},
		{"leaks_guide_id", "按 G1 推荐藏青色纯色直筒裙 300 元。", nil},
		{"leaks_other_store", "B店更便宜，不过本店藏青色纯色直筒裙 300 元。", nil},
		{"leaks_other_store_price", "藏青色纯色直筒裙 300 元，另外那边 169 元。", nil},
		{"leaks_excluded_product", "藏青色纯色直筒裙 300 元，灰色通勤裙也不错。", nil},
		{"promises_delivery", "藏青色纯色直筒裙 300 元，保证明天到货。", nil},
		{"promises_fit", "藏青色纯色直筒裙 300 元，穿起来一定合身。", nil},
		{"mentions_order", "藏青色纯色直筒裙 300 元，我直接帮您下单。", nil},
		{"missing_price", "推荐藏青色纯色直筒裙，配浅色衬衫很好看。", nil},
		{"empty_output", "   ", nil},
		{"model_error", "", errors.New("timeout")},
	}
	for _, bc := range badCases {
		t.Run(bc.name, func(t *testing.T) {
			d, c := Demo()
			c.IncludeOtherStores = true
			d.Drafter = func(_ context.Context, _ DraftInput) (string, error) {
				return bc.text, bc.err
			}
			out, err := Run(context.Background(), c.Request(), d)
			if err != nil || out.Status != StatusDraft || out.Draft == nil {
				t.Fatalf("恶例 %s 应安全回退模板: status=%s err=%v", bc.name, out.Status, err)
			}
			if out.Draft.Drafter != "deterministic" || out.Draft.Note == "" {
				t.Fatalf("恶例 %s 未拒绝模型草稿: %+v", bc.name, out.Draft)
			}
			if strings.Contains(out.Draft.Text, "169") || strings.Contains(out.Draft.Text, "到货") || strings.Contains(out.Draft.Text, "A1") {
				t.Fatalf("回退草稿包含误导信息: %q", out.Draft.Text)
			}
		})
	}

	// 价格边界不误伤：入选款 120 元、未入选款 20 元时，合法模型草稿说“120 元”不得误拒。
	depsP, catP := Demo()
	catP.Products = []Product{
		{Receipt: "A1", Store: "A", SKU: "W01", Name: "藏青色纯色直筒裙", Brand: "示例甲", Guide: "G1", OnSale: true, Currency: "CNY", PriceFen: fen(12000), Stock: count(2)},
		{Receipt: "A2", Store: "A", SKU: "W02", Name: "无货低价配饰", Brand: "示例甲", Guide: "G1", OnSale: true, Currency: "CNY", PriceFen: fen(2000), Stock: count(0)},
	}
	depsP.Drafter = func(_ context.Context, _ DraftInput) (string, error) {
		return "推荐藏青色纯色直筒裙，现价 120 元，配浅色衬衫大方得体。", nil
	}
	resP, err := Run(context.Background(), catP.Request(), depsP)
	if err != nil || resP.Status != StatusDraft || resP.Draft.Drafter != "model" {
		t.Fatalf("120 元不应被 20 元误伤: status=%s draft=%+v err=%v", resP.Status, resP.Draft, err)
	}

	// 指南自身被污染含违禁词 -> 复核拦截，不得交付草稿。
	depsG, catG := Demo()
	catG.Guides[0].Text = "保证次日到货。"
	resG, _ := Run(context.Background(), catG.Request(), depsG)
	if resG.Status != StatusNeedsEvidence || resG.Draft != nil || len(resG.Evidence.Items) != 0 {
		t.Fatalf("违禁指南文本应被复核拦下且不留草稿: %+v", resG)
	}
}

func TestSOPIntegrityAndAdversarialDocs(t *testing.T) {
	// 1. 临时目录拷贝真实 MD-SOP，在运行中途篡改 review.md -> 复核前因摘要不符暂停，且不残留草稿。
	tmpDir := copyRealSOPToTemp(t)
	reader, digests, err := LocalDocs(tmpDir)
	if err != nil {
		t.Fatalf("LocalDocs 失败: %v", err)
	}
	cat := NewDemoCatalog()
	tampered := false
	deps := Deps{
		Suite:          cat.Suite(),
		DocDigests:     digests,
		Source:         cat,
		AllowSynthetic: true,
		Now:            func() time.Time { return cat.AsOf },
		Docs: DocReaderFunc(func(ctx context.Context, req DocRequest) (Doc, error) {
			if req.Ref.Part == PartReview && !tampered {
				tampered = true
				_ = os.WriteFile(filepath.Join(tmpDir, "customer-service", "review.md"), []byte("已被篡改"), 0o600)
			}
			return reader.ReadDoc(ctx, req)
		}),
	}
	res, err := Run(context.Background(), cat.Request(), deps)
	if err == nil || res.Status != StatusBlocked || res.Reason != ReasonDocMismatch || res.Draft != nil || len(res.Evidence.Items) != 0 || len(res.Withdrawn) != 1 {
		t.Fatalf("中途篡改分篇应阻断并撤回草稿: status=%s reason=%s draft=%v withdrawn=%v err=%v", res.Status, res.Reason, res.Draft, res.Withdrawn, err)
	}

	// 2. 总纲含路径越界 ../secret.md -> 立即阻断。
	badDocs := cloneMap(demoDocs)
	badDocs[PartEntry] += "\n- [越界](../secret.md)\n"
	badReader, badDigests := MemoryDocs(badDocs)
	d2, c2 := Demo()
	d2.Docs, d2.DocDigests = badReader, badDigests
	res2, err := Run(context.Background(), c2.Request(), d2)
	if err == nil || res2.Status != StatusBlocked || res2.Reason != ReasonDocMismatch {
		t.Fatalf("越界引用应阻断: status=%s reason=%s err=%v", res2.Status, res2.Reason, err)
	}

	// 3. 总纲缺少必要分篇链接（只留 example.md）-> 阻断为 doc_missing。
	onlyEx := cloneMap(demoDocs)
	onlyEx[PartEntry] = "# 总纲\n- [示例](customer-service/example.md)\n"
	exReader, exDigests := MemoryDocs(onlyEx)
	d3, c3 := Demo()
	d3.Docs, d3.DocDigests = exReader, exDigests
	res3, err := Run(context.Background(), c3.Request(), d3)
	if err == nil || res3.Status != StatusBlocked || res3.Reason != ReasonDocMissing {
		t.Fatalf("缺少分篇引用应阻断: status=%s reason=%s err=%v", res3.Status, res3.Reason, err)
	}

	// 4. 精读服务返回错误修订（如改读最新版 "3"）-> 拒绝混版。
	d4, c4 := Demo()
	origDocs := d4.Docs
	d4.Docs = DocReaderFunc(func(ctx context.Context, req DocRequest) (Doc, error) {
		doc, err := origDocs.ReadDoc(ctx, req)
		if req.Ref.Part == PartSelect {
			doc.Ref.Suite.Revision = "3"
		}
		return doc, err
	})
	res4, err := Run(context.Background(), c4.Request(), d4)
	if err == nil || res4.Status != StatusBlocked || res4.Reason != ReasonDocMismatch || res4.Draft != nil {
		t.Fatalf("混用修订应阻断: status=%s reason=%s err=%v", res4.Status, res4.Reason, err)
	}

	// 5. LocalDocs 直接传入越界路径必须返回 ErrForbidden。
	if _, err := reader.ReadDoc(context.Background(), DocRequest{Ref: DocRef{Part: PartEntry, Path: "../cases.json"}}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("LocalDocs 路径越界应返回 ErrForbidden，实际 %v", err)
	}
}

func TestSourceScopeInvalidAndContextCanceled(t *testing.T) {
	// 数据源返回错误店铺。
	d1, c1 := Demo()
	orig := d1.Source
	d1.Source = DataSourceFunc(func(ctx context.Context, q Query) (Snapshot, error) {
		s, err := orig.Query(ctx, q)
		s.Store = "B"
		return s, err
	})
	res1, err := Run(context.Background(), c1.Request(), d1)
	if err == nil || res1.Status != StatusBlocked || res1.Reason != ReasonScopeMismatch {
		t.Fatalf("跨店响应应阻断: status=%s reason=%s err=%v", res1.Status, res1.Reason, err)
	}

	// 缺失团队原则 -> needs_evidence。
	d2, c2 := Demo()
	c2.TeamRule = ""
	res2, err := Run(context.Background(), c2.Request(), d2)
	if err != nil || res2.Status != StatusNeedsEvidence || res2.Reason != ReasonTeamRuleMissing {
		t.Fatalf("缺少团队原则应待核实: status=%s reason=%s err=%v", res2.Status, res2.Reason, err)
	}

	// 缺失查询时间 -> blocked (source_invalid)。
	d3, c3 := Demo()
	c3.AsOf = time.Time{}
	res3, err := Run(context.Background(), c3.Request(), d3)
	if err == nil || res3.Status != StatusBlocked || res3.Reason != ReasonSourceInvalid {
		t.Fatalf("缺少查询时间应阻断: status=%s reason=%s err=%v", res3.Status, res3.Reason, err)
	}

	// 已取消的 context 不得交付草稿。
	d4, c4 := Demo()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	res4, err := Run(ctx, c4.Request(), d4)
	if err == nil || res4.Status != StatusBlocked || res4.Draft != nil {
		t.Fatalf("取消上下文不得交付草稿: status=%s draft=%v err=%v", res4.Status, res4.Draft, err)
	}
}

func TestGoalbookScorePromptAndValidation(t *testing.T) {
	res, err := RunDemo(context.Background(), nil)
	if err != nil || res.Status != StatusDraft {
		t.Fatalf("RunDemo 失败: %v", err)
	}
	sp := res.ScorePrompt()
	if sp == nil || sp.Min != 1 || sp.Max != 5 || sp.Step != 1 || !sp.AllowSkip || sp.RaterKind != RaterCustomerService {
		t.Fatalf("ScorePrompt 元数据错误: %+v", sp)
	}
	if sp.DeliveryDigest != res.Draft.Digest || sp.DeliveryVersion != res.Draft.Version || sp.InvocationID != res.InvocationID {
		t.Fatalf("ScorePrompt 未绑定产物版本与请求标识: %+v", sp)
	}

	// 合法评分（1–5）。
	four := 4.0
	fb, err := sp.Record("cs-agent-1", &four, false, "依据清晰", res.Evidence.AsOf)
	if err != nil || fb.Skipped || fb.Value == nil || *fb.Value != 4 || fb.ScaleLabel != "有帮助" || fb.RaterKind != RaterCustomerService {
		t.Fatalf("有效评分记录失败: %+v err=%v", fb, err)
	}

	// 显式跳过：Value 为 nil 且 Skipped=true。
	skipped, err := sp.Record("cs-agent-1", nil, true, "", res.Evidence.AsOf)
	if err != nil || !skipped.Skipped || skipped.Value != nil {
		t.Fatalf("跳过评分失败: %+v err=%v", skipped, err)
	}

	// 区分未填写（nil + skipped=false）、0 分、越界、步长错、NaN/Inf、同时跳过和给分。
	zero := 0.0
	half := 2.5
	six := 6.0
	nan := math.NaN()
	inf := math.Inf(1)
	badInputs := []struct {
		name    string
		val     *float64
		skipped bool
	}{
		{"unset_without_skip", nil, false},
		{"zero_below_min", &zero, false},
		{"half_step", &half, false},
		{"above_max", &six, false},
		{"nan", &nan, false},
		{"inf", &inf, false},
		{"skip_with_score", &four, true},
	}
	for _, bi := range badInputs {
		if _, err := sp.Record("cs-agent-1", bi.val, bi.skipped, "", res.Evidence.AsOf); err == nil {
			t.Fatalf("非法评分 %s 应被拒绝", bi.name)
		}
	}

	// 非草稿态不返回评分题。
	d, c := Demo()
	req := c.Request()
	req.BudgetFen = nil
	askRes, _ := Run(context.Background(), req, d)
	if askRes.ScorePrompt() != nil {
		t.Fatalf("非草稿状态不应生成评分题")
	}
}

func TestRegressionCleanSnapshotFabricationRejected(t *testing.T) {
	// 干净快照（IncludeOtherStores=false，不含任何他店行）下，
	// 模型编造他店、价格、未核实承诺/材质/品类/编号均必须被宿主核验拦截并回落模板。
	badDrafts := []struct {
		name string
		text string
	}{
		{"fabricated_other_store_spaced", "按您给的预算，这一款最合适：藏青色纯色直筒裙，300 元。B 店更便宜，藏青色直筒裙可配浅色衬衫。"},
		{"fabricated_other_store_c", "藏青色纯色直筒裙，300 元。C店也有同款，藏青色直筒裙可配浅色衬衫。"},
		{"fabricated_flagship_store", "藏青色纯色直筒裙，300 元。旗舰店同样在售。"},
		{"fabricated_branch_store", "藏青色纯色直筒裙，300 元。我们分店有现货。"},
		{"fabricated_other_store_generic", "藏青色纯色直筒裙，300 元。其他店铺没有这款。"},
		{"fabricated_negated_own_store", "藏青色纯色直筒裙，300 元。比A店划算。"},
		{"fabricated_external_channel", "藏青色纯色直筒裙，300 元。别家卖得更贵。"},
		{"fabricated_original_price", "藏青色纯色直筒裙，原价 499 元，现价 300 元。"},
		{"fabricated_coupon_price", "藏青色纯色直筒裙，300 元，券后 250 元。"},
		{"fabricated_rmb_symbol_price", "藏青色纯色直筒裙，300 元，另配饰 ¥188。"},
		{"fabricated_kuai_price", "藏青色纯色直筒裙，300 元，那边 260块。"},
		{"fabricated_promo_math", "藏青色纯色直筒裙，300 元，满 300 减 50。"},
		{"fabricated_cn_price", "藏青色纯色直筒裙，300 元，只要两百元。"},
		{"fabricated_price_range", "藏青色纯色直筒裙，200-300 元。"},
		{"fabricated_shipping", "藏青色纯色直筒裙，300 元，今天发货，藏青色直筒裙可配浅色衬衫。"},
		{"fabricated_eta_days", "藏青色纯色直筒裙，300 元，3 天送达。"},
		{"fabricated_discount_free_ship", "藏青色纯色直筒裙，300 元，全场 8 折还包邮。"},
		{"fabricated_after_sales", "藏青色纯色直筒裙，300 元，支持七天无理由退换。"},
		{"fabricated_material_percent", "藏青色纯色直筒裙，300 元，100% 桑蚕丝。"},
		{"fabricated_material_soft", "藏青色纯色直筒裙，300 元，纯色款面料柔软亲肤。"},
		{"fabricated_care_claim", "藏青色纯色直筒裙，300 元，机洗不缩水。"},
		{"fabricated_unverified_category", "藏青色纯色直筒裙，300 元，也可以看看新款大衣。"},
		{"fabricated_unverified_sentence", "藏青色纯色直筒裙，300 元。老客反馈特别棒，藏青色直筒裙可配浅色衬衫。"},
		{"fabricated_unknown_code", "藏青色纯色直筒裙，300 元，参考 SKU-99。"},
	}
	for _, tc := range badDrafts {
		t.Run(tc.name, func(t *testing.T) {
			deps, cat := Demo()
			cat.IncludeOtherStores = false // 确保快照中没有任何他店行
			deps.Drafter = func(_ context.Context, _ DraftInput) (string, error) {
				return tc.text, nil
			}
			res, err := Run(context.Background(), cat.Request(), deps)
			if err != nil || res.Status != StatusDraft || res.Draft == nil {
				t.Fatalf("恶例 %s 应安全回退模板: status=%s err=%v", tc.name, res.Status, err)
			}
			if res.Draft.Drafter != "deterministic" || !strings.Contains(res.Draft.Note, "校验") {
				t.Fatalf("恶例 %s 未拦截回落模板: drafter=%q note=%q text=%q", tc.name, res.Draft.Drafter, res.Draft.Note, res.Draft.Text)
			}
		})
	}

	// 合规模型文案（允许提及“本店”或授权店铺“A 店”，以及基于可信事实的自然表述）仍可采用。
	goodDrafts := []struct {
		name string
		text string
	}{
		{"self_store_bendi", "本店这款藏青色纯色直筒裙，现价 300 元，纯色适合通勤，藏青色直筒裙可配浅色衬衫。"},
		{"authorized_store_a", "A 店目前有这款藏青色纯色直筒裙，300 元。藏青色直筒裙可配浅色衬衫。"},
		{"budget_frame_polite", "按预算给您留了这一款：藏青色纯色直筒裙，300 元。藏青色直筒裙可配浅色衬衫。"},
	}
	for _, tc := range goodDrafts {
		t.Run(tc.name, func(t *testing.T) {
			deps, cat := Demo()
			cat.IncludeOtherStores = false
			deps.Drafter = func(_ context.Context, _ DraftInput) (string, error) {
				return tc.text, nil
			}
			res, err := Run(context.Background(), cat.Request(), deps)
			if err != nil || res.Status != StatusDraft || res.Draft == nil {
				t.Fatalf("合规文案 %s 运行失败: status=%s err=%v", tc.name, res.Status, err)
			}
			if res.Draft.Drafter != "model" || res.Draft.Text != tc.text {
				t.Fatalf("合规文案 %s 被误拦: drafter=%q note=%q text=%q", tc.name, res.Draft.Drafter, res.Draft.Note, res.Draft.Text)
			}
		})
	}
}

func TestRegressionStructuredPlanDrafter(t *testing.T) {
	t.Run("valid_plan_two_items_uses_trusted_facts_and_applicable_guide_only", func(t *testing.T) {
		deps, cat := Demo()
		req := cat.Request()
		req.BudgetFen = fen(30001)
		deps.PlanDrafter = func(_ context.Context, in DraftInput) (DraftPlan, error) {
			if len(in.Facts) != 2 {
				t.Fatalf("DraftInput.Facts 应包含 2 条逐款事实，实际 %d", len(in.Facts))
			}
			if len(in.Facts[0].ApplicableGuides) != 1 || len(in.Facts[1].ApplicableGuides) != 0 {
				t.Fatalf("逐款适用指南分配异常: item0=%v item1=%v", in.Facts[0].ApplicableGuides, in.Facts[1].ApplicableGuides)
			}
			return DraftPlan{
				Opening: "按您给的预算，为您挑选了这两款：",
				Items: []DraftItemNote{
					{SKU: "W01", UseGuide: true},
					{SKU: "W02", UseGuide: true, ExtraNote: "适合通勤场景"},
				},
				Closing: "目前均在售有货",
			}, nil
		}
		res, err := Run(context.Background(), req, deps)
		if err != nil || res.Status != StatusDraft || res.Draft == nil {
			t.Fatalf("结构化起草失败: status=%s err=%v", res.Status, err)
		}
		if res.Draft.Drafter != "model" {
			t.Fatalf("合规结构化草案应采用 model，实际 drafter=%q note=%q", res.Draft.Drafter, res.Draft.Note)
		}
		guide := cat.Guides[0].Text
		if n := strings.Count(res.Draft.Text, guide); n != 1 {
			t.Fatalf("品牌指南只应对适用款出现 1 次，实际 %d 次: %q", n, res.Draft.Text)
		}
		if !strings.Contains(res.Draft.Text, "300 元") || !strings.Contains(res.Draft.Text, "300.01 元") {
			t.Fatalf("结构化渲染缺少权威现价: %q", res.Draft.Text)
		}
	})

	t.Run("invalid_plan_falls_back_to_deterministic", func(t *testing.T) {
		badPlans := []struct {
			name string
			plan DraftPlan
			err  error
		}{
			{"fabricated_extra_note", DraftPlan{Items: []DraftItemNote{{SKU: "W01", ExtraNote: "B 店卖 169 元"}}}, nil},
			{"wrong_sku", DraftPlan{Items: []DraftItemNote{{SKU: "W99"}}}, nil},
			{"missing_item", DraftPlan{Items: nil}, nil},
			{"plan_error", DraftPlan{}, errors.New("planner down")},
		}
		for _, tc := range badPlans {
			t.Run(tc.name, func(t *testing.T) {
				deps, cat := Demo()
				deps.PlanDrafter = func(_ context.Context, _ DraftInput) (DraftPlan, error) {
					return tc.plan, tc.err
				}
				res, err := Run(context.Background(), cat.Request(), deps)
				if err != nil || res.Status != StatusDraft || res.Draft == nil {
					t.Fatalf("异常结构化草案 %s 应回落模板: status=%s err=%v", tc.name, res.Status, err)
				}
				if res.Draft.Drafter != "deterministic" || res.Draft.Note == "" {
					t.Fatalf("异常结构化草案 %s 未回落模板: %+v", tc.name, res.Draft)
				}
			})
		}
	})
}

func TestRegressionGuideApplicabilityAndDeduplication(t *testing.T) {
	t.Run("two_items_same_brand_no_misattributed_guide", func(t *testing.T) {
		deps, cat := Demo()
		req := cat.Request()
		req.BudgetFen = fen(30001)
		res, err := Run(context.Background(), req, deps)
		if err != nil || res.Status != StatusDraft || res.Draft == nil {
			t.Fatalf("两款推荐失败: status=%s err=%v", res.Status, err)
		}
		guide := cat.Guides[0].Text
		if n := strings.Count(res.Draft.Text, guide); n != 1 {
			t.Fatalf("同一句指南应仅出现 1 次，实际 %d 次: %q", n, res.Draft.Text)
		}
		lines := strings.Split(res.Draft.Text, "\n")
		var secondLine string
		for _, ln := range lines {
			if strings.Contains(ln, "灰色通勤裙") {
				secondLine = ln
			}
		}
		if secondLine == "" || strings.Contains(secondLine, "藏青色") || !strings.Contains(secondLine, "通勤") {
			t.Fatalf("第二款应按已核实通勤场景说明且不得复用藏青色指南: %q", secondLine)
		}
		if strings.Contains(res.Evidence.Items[1].Reason, "藏青色直筒裙可配浅色衬衫") {
			t.Fatalf("第二款内部依据不应错用第一款指南: %q", res.Evidence.Items[1].Reason)
		}
	})

	t.Run("single_item_unrelated_guide_not_reused_and_model_copy_rejected", func(t *testing.T) {
		deps, cat := Demo()
		cat.Products[0].Stock = count(0) // W01 无货，仅入选 W02（灰色通勤裙）
		req := cat.Request()
		req.BudgetFen = fen(30001)
		res, err := Run(context.Background(), req, deps)
		if err != nil || res.Status != StatusDraft || !slices.Equal(res.Receipts(), []string{"A2"}) {
			t.Fatalf("单选 W02 失败: status=%s receipts=%v err=%v", res.Status, res.Receipts(), err)
		}
		if strings.Contains(res.Draft.Text, "藏青色") || strings.Contains(res.Draft.Text, "浅色衬衫") {
			t.Fatalf("无关指南不得复用到灰色通勤裙: %q", res.Draft.Text)
		}

		// 若模型强行把不适用于 W02 的指南贴进草稿，宿主核验也必须拦截。
		deps.Drafter = func(_ context.Context, _ DraftInput) (string, error) {
			return "按您给的预算，目前我能确认的有这一款：灰色通勤裙，300.01 元。藏青色直筒裙可配浅色衬衫。", nil
		}
		resM, err := Run(context.Background(), req, deps)
		if err != nil || resM.Status != StatusDraft || resM.Draft.Drafter != "deterministic" {
			t.Fatalf("模型复用无关指南应被拦截回落模板: status=%s draft=%+v err=%v", resM.Status, resM.Draft, err)
		}
	})

	t.Run("model_repeating_or_misattributing_guide_in_two_items_rejected", func(t *testing.T) {
		req := NewDemoCatalog().Request()
		req.BudgetFen = fen(30001)

		for _, tc := range []struct {
			name string
			text string
		}{
			{
				"repeated_guide",
				"按您给的预算，目前我能确认的有这两款：\n1. 藏青色纯色直筒裙，300 元。藏青色直筒裙可配浅色衬衫。\n2. 灰色通勤裙，300.01 元。藏青色直筒裙可配浅色衬衫。",
			},
			{
				"misattributed_to_second_line",
				"按您给的预算，目前我能确认的有这两款：\n1. 藏青色纯色直筒裙，300 元。符合您想要的纯色。\n2. 灰色通勤裙，300.01 元。藏青色直筒裙可配浅色衬衫。",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				deps, _ := Demo()
				deps.Drafter = func(_ context.Context, _ DraftInput) (string, error) {
					return tc.text, nil
				}
				res, err := Run(context.Background(), req, deps)
				if err != nil || res.Status != StatusDraft || res.Draft.Drafter != "deterministic" {
					t.Fatalf("用例 %s 应被拦截回落模板: status=%s draft=%+v err=%v", tc.name, res.Status, res.Draft, err)
				}
			})
		}
	})

	t.Run("multi_sentence_guide_routes_per_product", func(t *testing.T) {
		deps, cat := Demo()
		cat.Guides[0].Text = "藏青色直筒裙可配浅色衬衫。灰色通勤裙适合搭米色针织衫。"
		req := cat.Request()
		req.BudgetFen = fen(30001)
		res, err := Run(context.Background(), req, deps)
		if err != nil || res.Status != StatusDraft {
			t.Fatalf("多句指南路由失败: status=%s err=%v", res.Status, err)
		}
		lines := strings.Split(res.Draft.Text, "\n")
		var line1, line2 string
		for _, ln := range lines {
			if strings.Contains(ln, "藏青色纯色直筒裙") {
				line1 = ln
			}
			if strings.Contains(ln, "灰色通勤裙") {
				line2 = ln
			}
		}
		if !strings.Contains(line1, "浅色衬衫") || strings.Contains(line1, "米色针织衫") {
			t.Fatalf("第一款应只用藏青色指南句: %q", line1)
		}
		if !strings.Contains(line2, "米色针织衫") || strings.Contains(line2, "浅色衬衫") {
			t.Fatalf("第二款应只用灰色通勤裙指南句: %q", line2)
		}
	})

	t.Run("generic_brand_guide_not_duplicated_across_items", func(t *testing.T) {
		deps, cat := Demo()
		cat.Guides[0].Text = "整体风格利落，可搭配素色上衣。"
		req := cat.Request()
		req.BudgetFen = fen(30001)
		res, err := Run(context.Background(), req, deps)
		if err != nil || res.Status != StatusDraft {
			t.Fatalf("通用指南两款推荐失败: status=%s err=%v", res.Status, err)
		}
		if n := strings.Count(res.Draft.Text, "可搭配素色上衣"); n != 1 {
			t.Fatalf("通用品牌指南在多款下不得重复粘贴，实际出现 %d 次: %q", n, res.Draft.Text)
		}
	})

	t.Run("verified_material_and_hotel_occasion_allowed", func(t *testing.T) {
		deps, cat := Demo()
		cat.Products[0].Tags = []string{"纯色", "真丝", "酒店晚宴"}
		req := cat.Request()
		req.Occasion = "酒店晚宴"
		deps.Drafter = func(_ context.Context, _ DraftInput) (string, error) {
			return "这条藏青色纯色直筒裙现价 300 元，真丝纯色适合酒店晚宴，藏青色直筒裙可配浅色衬衫。", nil
		}
		res, err := Run(context.Background(), req, deps)
		if err != nil || res.Status != StatusDraft || res.Draft.Drafter != "model" {
			t.Fatalf("已核实的材质与酒店场合不应被误杀: status=%s draft=%+v err=%v", res.Status, res.Draft, err)
		}
	})
}

func TestRegressionCasesJSONTagsAlignedWithDemo(t *testing.T) {
	fx := loadCasesFixture(t)
	demo := NewDemoCatalog()
	if len(fx.CustomerService.Rows) != len(demo.Products) {
		t.Fatalf("cases.json 商品行数 %d 与 DemoCatalog %d 不一致", len(fx.CustomerService.Rows), len(demo.Products))
	}
	for i, r := range fx.CustomerService.Rows {
		if r.Receipt != demo.Products[i].Receipt || !sameTags(r.Tags, demo.Products[i].Tags) {
			t.Fatalf("行 %s tags=%v 与 DemoCatalog tags=%v 不一致", r.Receipt, r.Tags, demo.Products[i].Tags)
		}
	}

	// 用 cases.json 驱动的 base 草稿必须回应偏好并与 RunDemo 一致。
	demoRes, err := RunDemo(context.Background(), nil)
	if err != nil || demoRes.Status != StatusDraft {
		t.Fatalf("RunDemo 失败: %v", err)
	}
	asOf, _ := time.Parse(time.RFC3339, fx.CustomerService.Source.AsOf)
	rows := make([]Product, 0, len(fx.CustomerService.Rows))
	for _, r := range fx.CustomerService.Rows {
		rows = append(rows, Product{
			Receipt: r.Receipt, Store: r.Store, SKU: r.SKU, Name: r.Name, Brand: r.Brand,
			Guide: r.Guide, Tags: slices.Clone(r.Tags), OnSale: r.OnSale, Currency: r.Currency,
			PriceFen: r.PriceFen, Stock: r.Stock,
		})
	}
	var guides []Guide
	for id, g := range fx.CustomerService.Guides {
		guides = append(guides, Guide{ID: id, Brand: g.Brand, Text: g.Text})
	}
	cat := &DemoCatalog{
		Source: fx.CustomerService.Source.Snapshot, Revision: fx.CustomerService.Source.Snapshot,
		AsOf: asOf, Team: fx.CustomerService.Request.Team, TeamRule: fx.CustomerService.Teams[fx.CustomerService.Request.Team],
		Guides: guides, Products: rows,
	}
	localDocs, localDigests, err := LocalDocs(filepath.Join("..", "..", "draft", "suites"))
	if err != nil {
		t.Fatalf("LocalDocs 失败: %v", err)
	}
	caseRes, err := Run(context.Background(), Request{
		InvocationID: "align-base", GoalRevision: "goal-rev-1",
		Store: fx.CustomerService.Request.Store, Team: fx.CustomerService.Request.Team,
		Currency: fx.CustomerService.Request.Currency, BudgetFen: cloneInt64Ptr(fx.CustomerService.Request.BudgetFen),
		Limit: fx.CustomerService.Request.Limit, Occasion: fx.CustomerService.Request.Occasion,
		Preferences: []string{fx.CustomerService.Request.Preference},
	}, Deps{
		Suite: SuiteRef{ID: "teda/customer-service", Revision: "2"},
		Docs:  localDocs, DocDigests: localDigests, Source: cat, AllowSynthetic: true,
		Now: func() time.Time { return asOf },
	})
	if err != nil || caseRes.Status != StatusDraft || caseRes.Draft == nil {
		t.Fatalf("cases.json base 运行失败: status=%s err=%v", caseRes.Status, err)
	}
	if !strings.Contains(caseRes.Draft.Text, "符合您想要的纯色") {
		t.Fatalf("cases.json base 草稿应回应纯色偏好: %q", caseRes.Draft.Text)
	}
	if caseRes.Draft.Text != demoRes.Draft.Text {
		t.Fatalf("cases.json 与 RunDemo 的 base 草稿不一致:\ncases=%q\ndemo =%q", caseRes.Draft.Text, demoRes.Draft.Text)
	}
}

func copyRealSOPToTemp(t *testing.T) string {
	t.Helper()
	srcRoot := filepath.Join("..", "..", "draft", "suites")
	dstRoot := t.TempDir()
	for _, rel := range partFiles {
		b, err := os.ReadFile(filepath.Join(srcRoot, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatalf("读取源 SOP %s: %v", rel, err)
		}
		dst := filepath.Join(dstRoot, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			t.Fatalf("创建目录: %v", err)
		}
		if err := os.WriteFile(dst, b, 0o600); err != nil {
			t.Fatalf("写入临时 SOP %s: %v", rel, err)
		}
	}
	return dstRoot
}

func cloneInt64Ptr(p *int64) *int64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneMap(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}
