package suiterun

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"teda/internal/builtins"
	"teda/internal/goalbook"
	"teda/internal/presales"
	"teda/internal/uiprotocol"
)

type testStoreProductSpec struct {
	Receipt  string
	SKU      string
	Name     string
	Brand    string
	Guide    string
	Tags     []string
	OnSale   bool
	Currency string
	PriceFen *int64
	Stock    *int
}

type testStoreGuideSpec struct {
	ID       string
	Brand    string
	Revision string
	SKUs     []string
	Tags     []string
	Text     string
}

type testStoreDirSpec struct {
	Store       string
	Team        string
	Brands      []string
	Revision    int
	Source      string
	Currency    string
	CollectedAt time.Time
	ExpiresAt   time.Time
	TeamRule    string
	Guides      []testStoreGuideSpec
	Products    []testStoreProductSpec
}

type presalesWorkflowHarness struct {
	t           *testing.T
	ctx         context.Context
	now         time.Time
	trustedRoot string
	cat         *builtins.Catalog
	storeSvc    *presales.LocalStoreService
	gb          *goalbook.Store
	wf          PresalesWorkflow
}

func newPresalesWorkflowHarness(t *testing.T) *presalesWorkflowHarness {
	t.Helper()
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 14, 0, 0, 0, time.FixedZone("CST", 8*3600))
	h := &presalesWorkflowHarness{
		t:           t,
		ctx:         ctx,
		now:         now,
		trustedRoot: t.TempDir(),
		wf:          NewPresalesService(),
	}
	resRoot := t.TempDir()
	cat, err := builtins.Open(ctx, resRoot, "ws-t62-presales")
	if err != nil {
		t.Fatalf("builtins.Open: %v", err)
	}
	h.cat = cat
	t.Cleanup(func() { _ = cat.Close() })

	storeSvc, err := presales.OpenLocalStoreService(presales.LocalStoreConfig{
		Service:      cat.Service(),
		WorkspaceID:  cat.Caller().WorkspaceID,
		TrustedRoots: []string{h.trustedRoot},
		Now:          h.clockNow,
	})
	if err != nil {
		t.Fatalf("OpenLocalStoreService: %v", err)
	}
	h.storeSvc = storeSvc
	t.Cleanup(func() { _ = storeSvc.Close() })

	gb, err := goalbook.Open(t.TempDir(), goalbook.WithClock(h.clockNow))
	if err != nil {
		t.Fatalf("goalbook.Open: %v", err)
	}
	h.gb = gb
	t.Cleanup(func() { _ = gb.Close() })

	if _, _, err := gb.CreateTopic(goalbook.CreateTopicInput{
		CommandID: "init-topic",
		ID:        "topic-presales",
		Title:     "T62 客服实店自测",
	}); err != nil {
		t.Fatalf("CreateTopic: %v", err)
	}
	return h
}

func (h *presalesWorkflowHarness) clockNow() time.Time { return h.now }

func (h *presalesWorkflowHarness) createGoal(id, title, objective string) goalbook.Goal {
	h.t.Helper()
	g, _, err := h.gb.CreateGoal(goalbook.CreateGoalInput{
		CommandID: "create-" + id,
		ID:        id,
		TopicID:   "topic-presales",
		Title:     title,
		Objective: objective,
		Suite: &goalbook.SuiteBinding{
			SuiteID:       uiprotocol.SuiteCustomerServiceID,
			SuiteRevision: uiprotocol.SuiteCustomerServiceRev,
		},
	})
	if err != nil {
		h.t.Fatalf("CreateGoal %s: %v", id, err)
	}
	return g
}

func (h *presalesWorkflowHarness) publishDir(subDir string, spec testStoreDirSpec) *presales.StoreVersion {
	h.t.Helper()
	dir := filepath.Join(h.trustedRoot, subDir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		h.t.Fatalf("mkdir %s: %v", dir, err)
	}
	if spec.Currency == "" {
		spec.Currency = "CNY"
	}
	if spec.CollectedAt.IsZero() {
		spec.CollectedAt = h.now.Add(-15 * time.Minute)
	}
	if spec.ExpiresAt.IsZero() {
		spec.ExpiresAt = h.now.Add(2 * time.Hour)
	}
	if spec.Source == "" {
		spec.Source = fmt.Sprintf("local-pos-%s-v%d", spec.Store, spec.Revision)
	}
	guidesIndex := make([]map[string]any, 0, len(spec.Guides))
	var guidesMD strings.Builder
	guidesMD.WriteString("# 品牌指南\n\n")
	for _, gd := range spec.Guides {
		entry := map[string]any{
			"id":       gd.ID,
			"brand":    gd.Brand,
			"revision": gd.Revision,
			"section":  gd.ID,
		}
		if len(gd.SKUs) > 0 {
			entry["skus"] = gd.SKUs
		}
		if len(gd.Tags) > 0 {
			entry["tags"] = gd.Tags
		}
		guidesIndex = append(guidesIndex, entry)
		fmt.Fprintf(&guidesMD, "## %s\n%s\n\n", gd.ID, gd.Text)
	}
	productsJSON := make([]map[string]any, 0, len(spec.Products))
	for _, p := range spec.Products {
		cur := p.Currency
		if cur == "" {
			cur = spec.Currency
		}
		productsJSON = append(productsJSON, map[string]any{
			"receipt":      p.Receipt,
			"store":        spec.Store,
			"sku":          p.SKU,
			"name":         p.Name,
			"brand":        p.Brand,
			"guide":        p.Guide,
			"tags":         p.Tags,
			"on_sale":      p.OnSale,
			"currency":     cur,
			"price_fen":    p.PriceFen,
			"stock":        p.Stock,
			"source":       spec.Source,
			"collected_at": spec.CollectedAt.UTC().Format(time.RFC3339),
		})
	}
	catalog := map[string]any{
		"schema":       presales.StoreSchema,
		"store":        spec.Store,
		"revision":     spec.Revision,
		"source":       spec.Source,
		"collected_at": spec.CollectedAt.UTC().Format(time.RFC3339),
		"expires_at":   spec.ExpiresAt.UTC().Format(time.RFC3339),
		"currency":     spec.Currency,
		"team":         spec.Team,
		"brands":       spec.Brands,
		"guides":       guidesIndex,
		"products":     productsJSON,
	}
	raw, err := json.MarshalIndent(catalog, "", "  ")
	if err != nil {
		h.t.Fatalf("marshal store.json: %v", err)
	}
	files := map[string][]byte{
		"store.json":   raw,
		"team-rule.md": []byte(spec.TeamRule),
		"guides.md":    []byte(guidesMD.String()),
		"evidence.md":  []byte(fmt.Sprintf("# 采集说明\n\n店铺 %s 修订 %d。\n", spec.Store, spec.Revision)),
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), body, 0o644); err != nil {
			h.t.Fatalf("write %s: %v", name, err)
		}
	}
	pfReq := presales.StorePreflightRequest{
		Dir:      dir,
		Subject:  "host:t62-test",
		Store:    spec.Store,
		Team:     spec.Team,
		Brands:   spec.Brands,
		Revision: spec.Revision,
	}
	pf, err := h.storeSvc.Preflight(h.ctx, pfReq)
	if err != nil {
		h.t.Fatalf("Preflight %s@%d: %v", spec.Store, spec.Revision, err)
	}
	ver, err := h.storeSvc.Publish(h.ctx, presales.StorePublishRequest{
		StorePreflightRequest: pfReq,
		SourceDigest:          pf.SourceDigest,
		PreflightDigest:       pf.PreflightDigest,
	})
	if err != nil {
		h.t.Fatalf("Publish %s@%d: %v", spec.Store, spec.Revision, err)
	}
	return ver
}

func (h *presalesWorkflowHarness) providerFor(store, team string, interp presales.DemandInterpreter) PresalesDepsProvider {
	return func(ctx context.Context) (presales.Deps, func() error, error) {
		ds, err := h.storeSvc.DataSource(ctx, store, team)
		if err != nil {
			return presales.Deps{}, nil, err
		}
		deps, err := h.cat.PresalesWithOptions(ctx, builtins.PresalesOptions{
			StoreID: store,
			TeamID:  team,
			Source:  ds,
			Now:     h.clockNow,
		})
		if err != nil {
			return presales.Deps{}, nil, err
		}
		deps.DemandInterpreter = interp
		return deps, nil, nil
	}
}

func intPtr(v int) *int { return &v }

// catalogS1Spring 是虚构同店 S1 的第一组目录（春夏系列，rev=1）：
// 含 300/300.01 元预算边界、通勤/约会/宴会三种场合及宴会零库存款。
func catalogS1Spring(rev int) testStoreDirSpec {
	return testStoreDirSpec{
		Store:    "S1",
		Team:     "T1",
		Brands:   []string{"素雅甲"},
		Revision: rev,
		TeamRule: "# 客服组话术\n\n仅推荐本店在售有货款，预算含上限，不凑数，不承诺发货与合身。\n",
		Guides: []testStoreGuideSpec{
			{ID: "G1", Brand: "素雅甲", Revision: fmt.Sprintf("%d", rev), Text: "雾霾蓝直筒裙可配米白色针织开衫。"},
			{ID: "G2", Brand: "素雅甲", Revision: fmt.Sprintf("%d", rev), Text: "柔粉碎花连衣裙可配浅卡其短外套。"},
			{ID: "G3", Brand: "素雅甲", Revision: fmt.Sprintf("%d", rev), Text: "酒红真丝礼裙可配珍珠耳饰。"},
		},
		Products: []testStoreProductSpec{
			{
				Receipt: fmt.Sprintf("S1-V%d-01", rev), SKU: "S1-C01", Name: "雾霾蓝纯色通勤直筒裙", Brand: "素雅甲", Guide: "G1",
				Tags: []string{"通勤", "纯色", "有口袋"}, OnSale: true, PriceFen: presalesInt64(30000), Stock: intPtr(4),
			},
			{
				Receipt: fmt.Sprintf("S1-V%d-02", rev), SKU: "S1-C02", Name: "米杏色通勤百褶裙", Brand: "素雅甲", Guide: "G1",
				Tags: []string{"通勤", "有口袋"}, OnSale: true, PriceFen: presalesInt64(30001), Stock: intPtr(3),
			},
			{
				Receipt: fmt.Sprintf("S1-V%d-03", rev), SKU: "S1-C03", Name: "柔粉碎花约会连衣裙", Brand: "素雅甲", Guide: "G2",
				Tags: []string{"约会", "碎花", "长袖"}, OnSale: true, PriceFen: presalesInt64(26800), Stock: intPtr(2),
			},
			{
				Receipt: fmt.Sprintf("S1-V%d-04", rev), SKU: "S1-C04", Name: "酒红真丝宴会礼裙", Brand: "素雅甲", Guide: "G3",
				Tags: []string{"宴会", "纯色"}, OnSale: true, PriceFen: presalesInt64(49800), Stock: intPtr(0),
			},
		},
	}
}

// catalogS1Autumn 是虚构同店 S1 的第二组目录（秋冬换季系列，rev=2）：
// 完全不同的款式、价格、库存与品牌指南修订，用于验证可替换单店目录。
func catalogS1Autumn(rev int) testStoreDirSpec {
	return testStoreDirSpec{
		Store:    "S1",
		Team:     "T1",
		Brands:   []string{"素雅甲"},
		Revision: rev,
		TeamRule: "# 客服组话术\n\n秋冬款仅推本店现货，价格以当前修订为准，不锁库不代下单。\n",
		Guides: []testStoreGuideSpec{
			{ID: "G1", Brand: "素雅甲", Revision: fmt.Sprintf("%d", rev), Text: "焦糖色羊毛半裙可配燕麦色高领针织衫。"},
			{ID: "G2", Brand: "素雅甲", Revision: fmt.Sprintf("%d", rev), Text: "香槟金约会针织裙可配深棕大衣。"},
			{ID: "G3", Brand: "素雅甲", Revision: fmt.Sprintf("%d", rev), Text: "墨绿丝绒宴会裙可配黑色披肩。"},
		},
		Products: []testStoreProductSpec{
			{
				Receipt: fmt.Sprintf("S1-V%d-A1", rev), SKU: "S1-A01", Name: "焦糖色羊毛通勤半裙", Brand: "素雅甲", Guide: "G1",
				Tags: []string{"通勤", "纯色", "有口袋"}, OnSale: true, PriceFen: presalesInt64(28900), Stock: intPtr(5),
			},
			{
				Receipt: fmt.Sprintf("S1-V%d-A2", rev), SKU: "S1-A02", Name: "香槟金约会针织裙", Brand: "素雅甲", Guide: "G2",
				Tags: []string{"约会", "纯色", "长袖"}, OnSale: true, PriceFen: presalesInt64(29900), Stock: intPtr(2),
			},
			{
				Receipt: fmt.Sprintf("S1-V%d-A3", rev), SKU: "S1-A03", Name: "墨绿丝绒宴会裙", Brand: "素雅甲", Guide: "G3",
				Tags: []string{"宴会", "纯色"}, OnSale: true, PriceFen: presalesInt64(48000), Stock: intPtr(2),
			},
		},
	}
}

func catalogS2Store(rev int) testStoreDirSpec {
	return testStoreDirSpec{
		Store:    "S2",
		Team:     "T2",
		Brands:   []string{"明朗乙"},
		Revision: rev,
		TeamRule: "# S2 团队话术\n\n仅推荐 S2 店现货，绝不跨店调货。\n",
		Guides: []testStoreGuideSpec{
			{ID: "G1", Brand: "明朗乙", Revision: fmt.Sprintf("%d", rev), Text: "浅蓝衬衫裙可配白色乐福鞋。"},
		},
		Products: []testStoreProductSpec{
			{
				Receipt: fmt.Sprintf("S2-V%d-01", rev), SKU: "S2-B01", Name: "浅蓝纯色通勤衬衫裙", Brand: "明朗乙", Guide: "G1",
				Tags: []string{"通勤", "纯色"}, OnSale: true, PriceFen: presalesInt64(24900), Stock: intPtr(6),
			},
		},
	}
}

// TestPresalesWorkflowPriceChangeVersionDriftExpirationAndVerify 覆盖：
// 1. 正常交付后 VerifyDelivery 返回 Valid=true；
// 2. 发布同店变价/新修订后 VerifyDelivery 检测变价与版本漂移并自动撤回旧草稿（保留旧修订历史）；
// 3. 固定预期修订漂移返回 needs_evidence(revision_drifted)；
// 4. 资料过期后执行与 VerifyDelivery 均回到核实(source_expired)并撤回旧稿，绝不回退演示。
func TestPresalesWorkflowPriceChangeVersionDriftExpirationAndVerify(t *testing.T) {
	h := newPresalesWorkflowHarness(t)
	h.publishDir("s1-v1", catalogS1Spring(1))

	scope := presales.AuthorizedScope{Store: "S1", Team: "T1", Brands: []string{"素雅甲"}, DefaultCurrency: "CNY"}
	provider := h.providerFor("S1", "T1", nil)
	g := h.createGoal("goal-price", "变价与版本漂移复核", "通勤裙 300 元内")

	out1, err := h.wf.Execute(h.ctx, h.gb, g, "cmd-v1", PresalesOptions{
		Scope: &scope,
		Demand: &presales.CustomerDemand{
			BudgetFen: presalesInt64(30000), Currency: "CNY", Limit: 1, Occasion: "通勤", Preferences: []string{"纯色"},
		},
	}, provider)
	if err != nil || out1.Status != presales.StatusDraft || out1.SourceRevision != "1" {
		t.Fatalf("初始交付失败: out=%+v err=%v", out1, err)
	}

	// 未变更前实时复核应通过。
	chkOK, err := h.wf.VerifyDelivery(h.ctx, h.gb, PresalesVerifyDeliveryInput{
		CommandID: "verify-ok", GoalID: g.ID, DeliveryID: out1.DeliveryID, Scope: scope,
	}, provider)
	if err != nil || !chkOK.Valid || chkOK.Withdrawn || chkOK.CurrentRevision != "1" {
		t.Fatalf("未变更前复核应通过: chk=%+v err=%v", chkOK, err)
	}

	// 发布同店涨价版本 rev=2（S1-C01 从 300 涨到 329 元）。
	v2 := catalogS1Spring(2)
	v2.Products[0].PriceFen = presalesInt64(32900)
	h.publishDir("s1-v2-price-up", v2)

	// 复核旧草稿 -> 必须识别版本漂移与变价并自动撤回旧稿，保留 rev=1 历史证据。
	chkDrift, err := h.wf.VerifyDelivery(h.ctx, h.gb, PresalesVerifyDeliveryInput{
		CommandID: "verify-price-up", GoalID: g.ID, DeliveryID: out1.DeliveryID, Scope: scope,
	}, provider)
	if err != nil || chkDrift.Valid || !chkDrift.Withdrawn || len(chkDrift.Conflicts) < 2 {
		t.Fatalf("变价换版后旧稿必须自动撤回并记录修订/变价冲突: chk=%+v err=%v", chkDrift, err)
	}
	g, _ = h.gb.GetGoal(g.ID)
	if g.Deliveries[0].Status != goalbook.DeliveryWithdrawn || g.Deliveries[0].SourceRevision != "1" {
		t.Fatalf("旧稿应标记 withdrawn 且保留原资料修订 1: %+v", g.Deliveries[0])
	}

	// 固定预期修订为 "1" 再次执行 -> 回到核实(revision_drifted)。
	g, err = h.wf.Reopen(h.ctx, h.gb, PresalesReopenInput{CommandID: "reopen-drift", GoalID: g.ID, Reason: "检查版本漂移"})
	if err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	pinnedScope := scope
	pinnedScope.ExpectedRevision = "1"
	outDrift, err := h.wf.Execute(h.ctx, h.gb, g, "cmd-pinned-drift", PresalesOptions{
		Scope: &pinnedScope,
		Demand: &presales.CustomerDemand{
			BudgetFen: presalesInt64(35000), Currency: "CNY", Limit: 1, Occasion: "通勤",
		},
	}, provider)
	if err != nil || outDrift.Status != presales.StatusNeedsEvidence || outDrift.Reason != presales.ReasonRevisionDrifted {
		t.Fatalf("固定旧修订遇到新版本必须回到核实(revision_drifted): out=%+v err=%v", outDrift, err)
	}

	// 用最新修订 rev=2 且放宽预算到 350 元重新出稿，再推进时钟让资料过期 -> VerifyDelivery 自动撤回旧稿(source_expired)。
	g, _ = h.gb.GetGoal(g.ID)
	out2, err := h.wf.Execute(h.ctx, h.gb, g, "cmd-v2-fresh", PresalesOptions{
		Scope: &scope,
		Demand: &presales.CustomerDemand{
			BudgetFen: presalesInt64(35000), Currency: "CNY", Limit: 1, Occasion: "通勤",
		},
	}, provider)
	if err != nil || out2.Status != presales.StatusDraft || out2.SourceRevision != "2" {
		t.Fatalf("rev=2 新草稿失败: out=%+v err=%v", out2, err)
	}
	h.now = h.now.Add(3 * time.Hour) // 超过 2 小时有效期
	chkExp, err := h.wf.VerifyDelivery(h.ctx, h.gb, PresalesVerifyDeliveryInput{
		CommandID: "verify-expired", GoalID: g.ID, DeliveryID: out2.DeliveryID, Scope: scope,
	}, provider)
	if err != nil || chkExp.Valid || !chkExp.Withdrawn || chkExp.Reason != presales.ReasonSourceExpired {
		t.Fatalf("过期后复核必须撤回并报 source_expired: chk=%+v err=%v", chkExp, err)
	}
}

// TestPresalesWorkflowRevokeCrossStoreCrossGoalAndInterpreter 覆盖：
// 1. 单店撤权后 S1 执行与旧稿复核立即被拒/撤回，S2 不受影响；
// 2. 跨店与售后意图（显式或模型语义输出）零查货直接拒绝；
// 3. 串目标防护（跨目标答题返回 ErrCrossGoal，跨目标复用 InvocationID 返回 ErrIdempotencyMismatch）；
// 4. 模型语义解释器合法输出生效，非法越界输出被类型约束直接拦截。
func TestPresalesWorkflowRevokeCrossStoreCrossGoalAndInterpreter(t *testing.T) {
	h := newPresalesWorkflowHarness(t)
	h.publishDir("s1-v1", catalogS1Spring(1))
	h.publishDir("s2-v1", catalogS2Store(1))

	scopeS1 := &presales.AuthorizedScope{Store: "S1", Team: "T1", Brands: []string{"素雅甲"}, DefaultCurrency: "CNY"}
	scopeS2 := &presales.AuthorizedScope{Store: "S2", Team: "T2", Brands: []string{"明朗乙"}, DefaultCurrency: "CNY"}
	provS1 := h.providerFor("S1", "T1", nil)
	provS2 := h.providerFor("S2", "T2", nil)

	// 1. 模型语义解释器：合法结构化语义结果生效，内部依据保留需求解释。
	validInterp := func(_ context.Context, _ presales.DemandInput) (presales.CustomerDemand, error) {
		return presales.CustomerDemand{
			Operation:   presales.OpRecommend,
			Currency:    "CNY",
			BudgetFen:   presalesInt64(28000),
			Limit:       1,
			Occasion:    "约会",
			Preferences: []string{"碎花"},
			Explanation: "顾客希望挑选 280 元以内的约会碎花款，优先长袖或碎花。",
		}, nil
	}
	gInterp := h.createGoal("goal-interp", "模型语义解释", "想买一条周末约会穿的碎花裙，大概两百八以内")
	outInterp, err := h.wf.Execute(h.ctx, h.gb, gInterp, "cmd-interp-ok", PresalesOptions{Scope: scopeS1}, h.providerFor("S1", "T1", validInterp))
	if err != nil || outInterp.Status != presales.StatusDraft {
		t.Fatalf("合法模型语义解释应顺利交付: out=%+v err=%v", outInterp, err)
	}
	gInterp, _ = h.gb.GetGoal(gInterp.ID)
	hasExpl := slices.ContainsFunc(gInterp.Deliveries[0].Evidence, func(e goalbook.EvidenceItem) bool {
		return strings.Contains(e.Snippet, "需求解释：") && strings.Contains(e.Snippet, "280 元以内")
	})
	if !hasExpl || !strings.Contains(gInterp.Deliveries[0].Draft, "柔粉碎花约会连衣裙") {
		t.Fatalf("交付应含经校验需求解释与对应约会款: dlv=%+v", gInterp.Deliveries[0])
	}

	// 模型返回含交易承诺的非法需求解释 -> 被类型约束拦截(demand_invalid)，不查货不交付。
	badInterp := func(_ context.Context, _ presales.DemandInput) (presales.CustomerDemand, error) {
		return presales.CustomerDemand{
			Operation:   presales.OpRecommend,
			BudgetFen:   presalesInt64(30000),
			Limit:       1,
			Occasion:    "通勤",
			Explanation: "直接帮顾客下单并承诺次日达",
		}, nil
	}
	gBad := h.createGoal("goal-bad-interp", "非法模型解释", "帮我下单")
	if outBad, err := h.wf.Execute(h.ctx, h.gb, gBad, "cmd-interp-bad", PresalesOptions{Scope: scopeS1}, h.providerFor("S1", "T1", badInterp)); err == nil || outBad.Reason != presales.ReasonDemandInvalid {
		t.Fatalf("含交易承诺的模型解释必须拦截: out=%+v err=%v", outBad, err)
	}

	// 2. 跨店与售后拒绝（零查货，不交付，不计成功调用）。
	gCross := h.createGoal("goal-cross-store", "跨店请求", "看看 S2 店有什么裙子")
	outCross, err := h.wf.Execute(h.ctx, h.gb, gCross, "cmd-cross-store", PresalesOptions{
		Scope: scopeS1,
		Demand: &presales.CustomerDemand{
			Operation: presales.OpRecommend, RequestedStore: "S2",
			BudgetFen: presalesInt64(30000), Currency: "CNY", Limit: 1, Occasion: "通勤",
		},
	}, provS1)
	if err != nil || !outCross.Denied || outCross.Status != presales.StatusDenied || outCross.Reason != presales.ReasonCrossStoreDenied {
		t.Fatalf("跨店请求必须安全拒绝: out=%+v err=%v", outCross, err)
	}
	gAfter := h.createGoal("goal-after-sales", "售后请求", "帮我办理退货退款")
	outAfter, err := h.wf.Execute(h.ctx, h.gb, gAfter, "cmd-after-sales", PresalesOptions{
		Scope:  scopeS1,
		Demand: &presales.CustomerDemand{Operation: presales.OpAfterSales},
	}, provS1)
	if err != nil || !outAfter.Denied || outAfter.Status != presales.StatusDenied || outAfter.Reason != presales.ReasonForbiddenAfterSales {
		t.Fatalf("售后请求必须安全拒绝: out=%+v err=%v", outAfter, err)
	}

	// 3. 串目标防护：G1 的问题不能在 G2 回答；G1 的 InvocationID 不能在 G2 复用。
	g1 := h.createGoal("goal-iso-1", "目标一", "挑选通勤裙")
	g2 := h.createGoal("goal-iso-2", "目标二", "挑选约会裙")
	askG1, err := h.wf.Execute(h.ctx, h.gb, g1, "cmd-g1-ask", PresalesOptions{
		Scope: scopeS1, Demand: &presales.CustomerDemand{Currency: "CNY", Limit: 1, Occasion: "通勤"},
	}, provS1)
	if err != nil || askG1.Status != presales.StatusAskUser {
		t.Fatalf("G1 提问失败: out=%+v err=%v", askG1, err)
	}
	g1, _ = h.gb.GetGoal(g1.ID)
	if _, _, err := h.wf.AnswerAndContinue(h.ctx, h.gb, PresalesAnswerInput{
		CommandID: "cmd-cross-goal-ans", GoalID: g2.ID, QuestionID: g1.PendingQuestion.ID,
		SelectedIDs: []string{"30000"},
	}, "cmd-never", PresalesOptions{Scope: scopeS1}, provS1); !errors.Is(err, goalbook.ErrCrossGoal) {
		t.Fatalf("跨目标回答问题必须返回 ErrCrossGoal，实际 %v", err)
	}
	// 用同一 InvocationID 先在 G2 执行成功，再试图用于另一目标 -> ErrIdempotencyMismatch。
	sharedInv := "inv-bound-to-g2"
	if outG2, err := h.wf.Execute(h.ctx, h.gb, g2, "cmd-g2-run", PresalesOptions{
		InvocationID: sharedInv, Scope: scopeS1,
		Demand: &presales.CustomerDemand{BudgetFen: presalesInt64(30000), Currency: "CNY", Limit: 1, Occasion: "约会"},
	}, provS1); err != nil || outG2.Status != presales.StatusDraft {
		t.Fatalf("G2 执行失败: out=%+v err=%v", outG2, err)
	}
	g3 := h.createGoal("goal-iso-3", "目标三", "尝试复用他人调用号")
	if _, err := h.wf.Execute(h.ctx, h.gb, g3, "cmd-g3-steal-inv", PresalesOptions{
		InvocationID: sharedInv, Scope: scopeS1,
		Demand: &presales.CustomerDemand{BudgetFen: presalesInt64(30000), Currency: "CNY", Limit: 1, Occasion: "通勤"},
	}, provS1); !errors.Is(err, goalbook.ErrIdempotencyMismatch) {
		t.Fatalf("跨目标复用 InvocationID 必须返回 ErrIdempotencyMismatch，实际 %v", err)
	}

	// 4. 撤销 S1 单店资料授权：S1 旧草稿 VerifyDelivery 自动撤回、S1 新执行阻断，但 S2 正常交付！
	if err := h.storeSvc.Revoke(h.ctx, "S1", "T1"); err != nil {
		t.Fatalf("Revoke S1: %v", err)
	}
	chkRevoked, err := h.wf.VerifyDelivery(h.ctx, h.gb, PresalesVerifyDeliveryInput{
		CommandID: "verify-s1-revoked", GoalID: gInterp.ID, DeliveryID: outInterp.DeliveryID, Scope: *scopeS1,
	}, provS1)
	if err != nil || chkRevoked.Valid || !chkRevoked.Withdrawn || chkRevoked.Reason != presales.ReasonAccessDenied {
		t.Fatalf("S1 撤权后旧草稿复核必须撤回并报 access_denied: chk=%+v err=%v", chkRevoked, err)
	}
	gS1New := h.createGoal("goal-s1-after-revoke", "撤权后 S1", "挑选通勤裙")
	if outRev, err := h.wf.Execute(h.ctx, h.gb, gS1New, "cmd-s1-revoked", PresalesOptions{
		Scope:  scopeS1,
		Demand: &presales.CustomerDemand{BudgetFen: presalesInt64(30000), Currency: "CNY", Limit: 1, Occasion: "通勤"},
	}, provS1); err == nil && outRev.Status == presales.StatusDraft {
		t.Fatalf("S1 撤权后绝不得再交付草稿: out=%+v err=%v", outRev, err)
	}

	// S2 店铺不受 S1 撤权影响，正常运行并交付。
	gS2 := h.createGoal("goal-s2-ok", "S2 正常接待", "S2 店通勤裙")
	outS2, err := h.wf.Execute(h.ctx, h.gb, gS2, "cmd-s2-ok", PresalesOptions{
		Scope:  scopeS2,
		Demand: &presales.CustomerDemand{BudgetFen: presalesInt64(30000), Currency: "CNY", Limit: 1, Occasion: "通勤"},
	}, provS2)
	if err != nil || outS2.Status != presales.StatusDraft || outS2.Synthetic {
		t.Fatalf("S1 撤权不得影响 S2 正常交付: out=%+v err=%v", outS2, err)
	}
	gS2, _ = h.gb.GetGoal(gS2.ID)
	if !strings.Contains(gS2.Deliveries[0].Draft, "浅蓝纯色通勤衬衫裙") || !strings.Contains(gS2.Deliveries[0].Draft, "249 元") {
		t.Fatalf("S2 草稿应仅包含 S2 店铺商品: %q", gS2.Deliveries[0].Draft)
	}
}

// TestPresalesVerifyDeliveryReadOnlyNoMutationNoFallbackAndIdempotency 覆盖：
// 1. ReadOnly=true 重复/并发复核绝不调用 WithdrawDelivery、不改写目标修订或原交付历史；
// 2. 资料变价/过期/撤权时 ReadOnly=true 准确返回 Valid=false 与失效原因，且不伪造“已撤回”；
// 3. 业务层独立执行 ReadOnly=false 主动撤回仍正常生效，且按原 CommandID+ExpectedRevision 重试幂等回放、换 CommandID 拒绝陈旧修订；
// 4. 仅有最新交付 v2 被撤回时（即使 v1 仍为 Ready），locatePresalesDelivery 绝不自动回退更早版本并准确返回失效原因。
func TestPresalesVerifyDeliveryReadOnlyNoMutationNoFallbackAndIdempotency(t *testing.T) {
	h := newPresalesWorkflowHarness(t)
	h.publishDir("s1-v1", catalogS1Spring(1))

	scope := presales.AuthorizedScope{Store: "S1", Team: "T1", Brands: []string{"素雅甲"}, DefaultCurrency: "CNY"}
	provider := h.providerFor("S1", "T1", nil)
	g := h.createGoal("goal-ro-verify", "只读复核与撤回不回退", "通勤裙 300 元内")

	out1, err := h.wf.Execute(h.ctx, h.gb, g, "cmd-ro-v1", PresalesOptions{
		Scope: &scope,
		Demand: &presales.CustomerDemand{
			BudgetFen: presalesInt64(30000), Currency: "CNY", Limit: 1, Occasion: "通勤", Preferences: []string{"纯色"},
		},
	}, provider)
	if err != nil || out1.Status != presales.StatusDraft {
		t.Fatalf("初始交付失败: out=%+v err=%v", out1, err)
	}
	beforeGoal, err := h.gb.GetGoal(g.ID)
	if err != nil {
		t.Fatalf("GetGoal before: %v", err)
	}

	// 1. 有效状态下重复与并发 ReadOnly 复核：不传 CommandID 也可执行，零状态变更。
	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			chk, err := h.wf.VerifyDelivery(h.ctx, h.gb, PresalesVerifyDeliveryInput{
				GoalID: g.ID, DeliveryID: out1.DeliveryID, Scope: scope, ReadOnly: true,
			}, provider)
			if err != nil {
				errCh <- fmt.Errorf("readonly valid err: %w", err)
				return
			}
			if !chk.Valid || chk.Withdrawn || chk.Revision != beforeGoal.Revision {
				errCh <- fmt.Errorf("readonly valid unexpected: %+v", chk)
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
	afterValidGoal, _ := h.gb.GetGoal(g.ID)
	if afterValidGoal.Revision != beforeGoal.Revision || len(afterValidGoal.Deliveries) != len(beforeGoal.Deliveries) ||
		afterValidGoal.Deliveries[0].Status != goalbook.DeliveryReady ||
		afterValidGoal.Deliveries[0].SourceNote != beforeGoal.Deliveries[0].SourceNote {
		t.Fatalf("有效状态只读复核不得改写目标或交付: before=%+v after=%+v", beforeGoal, afterValidGoal)
	}

	// 2. 发布同店涨价 rev=2：并发重复 ReadOnly=true 复核必须全部识别失效与变价冲突，且绝不落库撤回！
	v2 := catalogS1Spring(2)
	v2.Products[0].PriceFen = presalesInt64(32900)
	h.publishDir("s1-v2-up", v2)

	errCh2 := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			chk, err := h.wf.VerifyDelivery(h.ctx, h.gb, PresalesVerifyDeliveryInput{
				GoalID: g.ID, DeliveryID: out1.DeliveryID, Scope: scope, ReadOnly: true,
			}, provider)
			if err != nil {
				errCh2 <- fmt.Errorf("readonly drift err: %w", err)
				return
			}
			if chk.Valid || chk.Withdrawn || len(chk.Conflicts) < 2 || chk.Revision != beforeGoal.Revision {
				errCh2 <- fmt.Errorf("只读变价复核应拒绝且不撤回: %+v", chk)
				return
			}
			if strings.Contains(chk.Summary, "已撤回") || !strings.Contains(chk.Summary, "已失效") {
				errCh2 <- fmt.Errorf("只读复核摘要应准确说明已失效而非已撤回: %q", chk.Summary)
			}
		}()
	}
	wg.Wait()
	close(errCh2)
	for err := range errCh2 {
		t.Fatal(err)
	}
	afterDriftRO, _ := h.gb.GetGoal(g.ID)
	if afterDriftRO.Revision != beforeGoal.Revision || afterDriftRO.Deliveries[0].Status != goalbook.DeliveryReady ||
		afterDriftRO.Deliveries[0].SourceNote != beforeGoal.Deliveries[0].SourceNote {
		t.Fatalf("变价后只读复核绝不得修改原交付状态或修订: before=%+v after=%+v", beforeGoal, afterDriftRO)
	}

	// 3. 独立业务层主动复核（ReadOnly=false）并发 + 同命令重试：只撤回一次，同命令按旧修订幂等回放，新命令报冲突。
	activeCmd := "cmd-active-withdraw-v1"
	chkActive, err := h.wf.VerifyDelivery(h.ctx, h.gb, PresalesVerifyDeliveryInput{
		CommandID: activeCmd, GoalID: g.ID, DeliveryID: out1.DeliveryID, ExpectedRevision: beforeGoal.Revision, Scope: scope,
	}, provider)
	if err != nil || chkActive.Valid || !chkActive.Withdrawn || chkActive.Revision != beforeGoal.Revision+1 {
		t.Fatalf("业务主动复核应正常撤回并递增一次修订: chk=%+v err=%v", chkActive, err)
	}
	chkReplay, err := h.wf.VerifyDelivery(h.ctx, h.gb, PresalesVerifyDeliveryInput{
		CommandID: activeCmd, GoalID: g.ID, DeliveryID: out1.DeliveryID, ExpectedRevision: beforeGoal.Revision, Scope: scope,
	}, provider)
	if err != nil || chkReplay.Valid || !chkReplay.Withdrawn || chkReplay.Revision != chkActive.Revision || !strings.Contains(chkReplay.Summary, "329") {
		t.Fatalf("同命令重试应幂等回放原撤回结果并保留原因: chk=%+v err=%v", chkReplay, err)
	}
	if _, err := h.wf.VerifyDelivery(h.ctx, h.gb, PresalesVerifyDeliveryInput{
		CommandID: "cmd-other-stale-rev", GoalID: g.ID, DeliveryID: out1.DeliveryID, ExpectedRevision: beforeGoal.Revision, Scope: scope,
	}, provider); !errors.Is(err, goalbook.ErrConflict) {
		t.Fatalf("不同 command_id 携带陈旧 ExpectedRevision 应返回 ErrConflict，实际: %v", err)
	}
	afterReplay, _ := h.gb.GetGoal(g.ID)
	if afterReplay.Revision != chkActive.Revision {
		t.Fatalf("幂等回放不得再次递增修订: got=%d want=%d", afterReplay.Revision, chkActive.Revision)
	}

	// 4. 仅有最新交付 v2 被撤回时（v1 仍为 Ready），留空 DeliveryID 的复核绝不得回退到 v1！
	gNoFallback := h.createGoal("goal-no-fallback", "最新撤回不回退旧版", "通勤裙 300 元内")
	gNoFallback, _, err = h.gb.RecordDelivery(goalbook.RecordDeliveryInput{
		CommandMeta: goalbook.CommandMeta{CommandID: "cmd-nf-d1"},
		GoalID:      gNoFallback.ID,
		Delivery: goalbook.Delivery{
			ID: "dlv-nf-1", Kind: "presales_draft", Status: goalbook.DeliveryReady,
			Summary: "旧版 v1 草稿", Draft: "v1 正文", SourceRevision: "1",
		},
		SupersedePrior: false,
	})
	if err != nil {
		t.Fatalf("RecordDelivery v1: %v", err)
	}
	gNoFallback, _, err = h.gb.RecordDelivery(goalbook.RecordDeliveryInput{
		CommandMeta: goalbook.CommandMeta{CommandID: "cmd-nf-d2"},
		GoalID:      gNoFallback.ID,
		Delivery: goalbook.Delivery{
			ID: "dlv-nf-2", Kind: "presales_draft", Status: goalbook.DeliveryReady,
			Summary: "新版 v2 草稿", Draft: "v2 正文", SourceRevision: "2",
		},
		SupersedePrior: false, // 刻意保留 v1 为 Ready，专门验证撤回 v2 后绝不自动回退 v1。
	})
	if err != nil {
		t.Fatalf("RecordDelivery v2: %v", err)
	}
	const withdrawReason = "最新草稿因库存清零已撤回"
	gNoFallback, _, err = h.gb.WithdrawDelivery(goalbook.WithdrawDeliveryInput{
		CommandMeta: goalbook.CommandMeta{CommandID: "cmd-nf-withdraw-v2"},
		GoalID:      gNoFallback.ID,
		DeliveryID:  "dlv-nf-2",
		Reason:      withdrawReason,
	})
	if err != nil {
		t.Fatalf("WithdrawDelivery v2: %v", err)
	}
	for _, readOnly := range []bool{true, false} {
		chk, err := h.wf.VerifyDelivery(h.ctx, h.gb, PresalesVerifyDeliveryInput{
			CommandID: fmt.Sprintf("cmd-nf-check-%v", readOnly),
			GoalID:    gNoFallback.ID,
			Scope:     scope,
			ReadOnly:  readOnly,
		}, provider)
		if err != nil {
			t.Fatalf("readOnly=%v VerifyDelivery: %v", readOnly, err)
		}
		if chk.Valid || !chk.Withdrawn || chk.DeliveryID != "dlv-nf-2" || chk.DeliveryVersion != 2 {
			t.Fatalf("readOnly=%v 撤回最新 v2 后绝不得回退到 v1: %+v", readOnly, chk)
		}
		if !strings.Contains(chk.Summary, withdrawReason) || !strings.Contains(chk.Summary, "不自动回退更早版本") {
			t.Fatalf("readOnly=%v 摘要应准确显示撤回原因与不回退说明: %q", readOnly, chk.Summary)
		}
	}
}
