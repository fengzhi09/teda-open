package backend

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"teda/internal/builtins"
	"teda/internal/goalbook"
	"teda/internal/presales"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

type t62ProductSpec struct {
	Style    string
	Color    string
	Size     string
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

type t62GuideSpec struct {
	Style    string
	FitBands map[string]presales.FitBand
	ID       string
	Brand    string
	Revision string
	Text     string
}

type t62StoreSpec struct {
	Platform    string
	Store       string
	Team        string
	Brands      []string
	Revision    int
	Source      string
	Currency    string
	CollectedAt time.Time
	ExpiresAt   time.Time
	TeamRule    string
	Guides      []t62GuideSpec
	Products    []t62ProductSpec
}

func t62Int64(v int64) *int64 { return &v }
func t62Int(v int) *int       { return &v }

func writeT62StoreDir(t *testing.T, dir string, spec t62StoreSpec) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	if spec.Currency == "" {
		spec.Currency = "CNY"
	}
	if spec.Source == "" {
		spec.Source = fmt.Sprintf("pos-%s-v%d", spec.Store, spec.Revision)
	}
	guidesIndex := make([]map[string]any, 0, len(spec.Guides))
	var guidesMD strings.Builder
	guidesMD.WriteString("# 品牌指南\n\n")
	for _, gd := range spec.Guides {
		row := map[string]any{
			"id":       gd.ID,
			"brand":    gd.Brand,
			"revision": gd.Revision,
			"section":  gd.ID,
		}
		if gd.Style != "" {
			row["style"], row["fit_bands"] = gd.Style, gd.FitBands
		}
		guidesIndex = append(guidesIndex, row)
		fmt.Fprintf(&guidesMD, "## %s\n%s\n\n", gd.ID, gd.Text)
	}
	productsJSON := make([]map[string]any, 0, len(spec.Products))
	for _, p := range spec.Products {
		cur := p.Currency
		if cur == "" {
			cur = spec.Currency
		}
		item := map[string]any{
			"receipt":      p.Receipt,
			"store":        spec.Store,
			"sku":          p.SKU,
			"name":         p.Name,
			"brand":        p.Brand,
			"guide":        p.Guide,
			"tags":         p.Tags,
			"on_sale":      p.OnSale,
			"currency":     cur,
			"source":       spec.Source,
			"collected_at": spec.CollectedAt.UTC().Format(time.RFC3339),
		}
		if p.Style != "" {
			item["style"], item["color"], item["size"] = p.Style, p.Color, p.Size
			item["stock"] = p.Stock
		}
		if p.PriceFen != nil {
			item["price_fen"] = *p.PriceFen
		}
		if p.Stock != nil {
			item["stock"] = *p.Stock
		}
		productsJSON = append(productsJSON, item)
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
	if spec.Platform != "" {
		catalog["platform"] = spec.Platform
	}
	raw, err := json.MarshalIndent(catalog, "", "  ")
	if err != nil {
		t.Fatalf("marshal store.json: %v", err)
	}
	files := map[string][]byte{
		"store.json":   raw,
		"team-rule.md": []byte(spec.TeamRule),
		"guides.md":    []byte(guidesMD.String()),
		"evidence.md":  []byte(fmt.Sprintf("# 采集说明\n\n店铺 %s 团队 %s 修订 %d。\n", spec.Store, spec.Team, spec.Revision)),
	}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
}

func publishT62Store(t *testing.T, svc *Service, wsDir, storeDir string, spec t62StoreSpec, activate bool) *presales.StoreVersion {
	t.Helper()
	ctx := context.Background()
	writeT62StoreDir(t, storeDir, spec)
	cat, err := builtins.Open(ctx, svc.boardBuiltinsResourceDir(), svc.boardWorkspaceID())
	if err != nil {
		t.Fatalf("builtins.Open: %v", err)
	}
	defer func() { _ = cat.Close() }()
	storeSvc, err := svc.openPresalesLocalStoreService(cat.Service(), []string{wsDir})
	if err != nil {
		t.Fatalf("openPresalesLocalStoreService: %v", err)
	}
	req := presales.StorePreflightRequest{
		Dir:      storeDir,
		Subject:  svc.presalesSubject(),
		Store:    spec.Store,
		Team:     spec.Team,
		Brands:   spec.Brands,
		Revision: spec.Revision,
	}
	pf, err := storeSvc.Preflight(ctx, req)
	if err != nil {
		t.Fatalf("Preflight %s@v%d: %v", spec.Store, spec.Revision, err)
	}
	ver, err := storeSvc.Publish(ctx, presales.StorePublishRequest{
		StorePreflightRequest: req,
		SourceDigest:          pf.SourceDigest,
		PreflightDigest:       pf.PreflightDigest,
	})
	if err != nil {
		t.Fatalf("Publish %s@v%d: %v", spec.Store, spec.Revision, err)
	}
	if activate {
		if _, prob := svc.updatePresalesState(func(st *presalesStateFile) *uiprotocol.Problem {
			st.Mode = uiprotocol.PresalesModeFormal
			st.ActiveStore = ver.Store
			st.ActiveTeam = ver.Team
			st.KnownScopes = addKnownPresalesScope(st.KnownScopes, ver.Store, ver.Team)
			st.UpdatedAt = svc.presalesNow().UTC()
			return nil
		}); prob != nil {
			t.Fatalf("updatePresalesState: %+v", prob)
		}
	}
	return ver
}

func t62CatalogS1Spring(now time.Time, rev int) t62StoreSpec {
	return t62StoreSpec{
		Store:       "S1",
		Team:        "T1",
		Brands:      []string{"素雅甲"},
		Revision:    rev,
		Currency:    "CNY",
		CollectedAt: now.Add(-10 * time.Minute),
		ExpiresAt:   now.Add(2 * time.Hour),
		TeamRule:    "# 团队话术\n\n仅推荐本店在售有货款，严格遵守预算上限，绝不凑数，不承诺发货与合身。\n",
		Guides: []t62GuideSpec{
			{ID: "G1", Brand: "素雅甲", Revision: fmt.Sprintf("%d", rev), Text: "雾霾蓝直筒裙可配米白色针织开衫。"},
			{ID: "G2", Brand: "素雅甲", Revision: fmt.Sprintf("%d", rev), Text: "柔粉碎花连衣裙可配浅卡其短外套。"},
			{ID: "G3", Brand: "素雅甲", Revision: fmt.Sprintf("%d", rev), Text: "酒红真丝礼裙可配珍珠耳饰。"},
		},
		Products: []t62ProductSpec{
			{
				Receipt: fmt.Sprintf("S1-V%d-01", rev), SKU: "S1-C01", Name: "雾霾蓝纯色通勤直筒裙", Brand: "素雅甲", Guide: "G1",
				Tags: []string{"通勤", "纯色", "有口袋"}, OnSale: true, PriceFen: t62Int64(30000), Stock: t62Int(4),
			},
			{
				Receipt: fmt.Sprintf("S1-V%d-02", rev), SKU: "S1-C02", Name: "米杏色通勤百褶裙", Brand: "素雅甲", Guide: "G1",
				Tags: []string{"通勤", "有口袋"}, OnSale: true, PriceFen: t62Int64(30001), Stock: t62Int(3),
			},
			{
				Receipt: fmt.Sprintf("S1-V%d-03", rev), SKU: "S1-C03", Name: "柔粉碎花约会连衣裙", Brand: "素雅甲", Guide: "G2",
				Tags: []string{"约会", "碎花", "长袖"}, OnSale: true, PriceFen: t62Int64(26800), Stock: t62Int(2),
			},
			{
				Receipt: fmt.Sprintf("S1-V%d-04", rev), SKU: "S1-C04", Name: "酒红真丝宴会礼裙", Brand: "素雅甲", Guide: "G3",
				Tags: []string{"宴会", "纯色"}, OnSale: true, PriceFen: t62Int64(49800), Stock: t62Int(0),
			},
		},
	}
}

func t62CatalogS2(now time.Time, rev int) t62StoreSpec {
	return t62StoreSpec{
		Store:       "S2",
		Team:        "T2",
		Brands:      []string{"明朗乙"},
		Revision:    rev,
		Currency:    "CNY",
		CollectedAt: now.Add(-5 * time.Minute),
		ExpiresAt:   now.Add(2 * time.Hour),
		TeamRule:    "# S2 话术\n\n仅推荐 S2 本店现货，绝不跨店调货。\n",
		Guides: []t62GuideSpec{
			{ID: "G1", Brand: "明朗乙", Revision: fmt.Sprintf("%d", rev), Text: "浅蓝衬衫裙可配白色乐福鞋。"},
		},
		Products: []t62ProductSpec{
			{
				Receipt: fmt.Sprintf("S2-V%d-01", rev), SKU: "S2-B01", Name: "浅蓝纯色通勤衬衫裙", Brand: "明朗乙", Guide: "G1",
				Tags: []string{"通勤", "纯色"}, OnSale: true, PriceFen: t62Int64(24900), Stock: t62Int(6),
			},
		},
	}
}

// TestPresalesT63BoardGetReadOnlyDriftHidesWithoutWithdraw 覆盖变价后真实 ui.board.get：
// 只读复核必须立即隐藏失效草稿，但绝不主动撤回或改写交付历史；显式业务复核仍保持持久撤回语义与幂等。
func TestPresalesT63BoardGetReadOnlyDriftHidesWithoutWithdraw(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 22, 0, 0, 0, time.UTC)
	clk := newPresalesTestClock(now)

	wsDir := t.TempDir()
	stateDir := t.TempDir()
	srv := startPresalesDualServer(t, Config{
		Workspace:   wsDir,
		WorkspaceID: "ws-t63-board-ro-drift",
		StateDir:    stateDir,
		Presales:    &PresalesConfig{Now: clk.Now},
	})
	publishT62Store(t, srv.svc, wsDir, filepath.Join(wsDir, "stores", "s1-v1"), t62CatalogS1Spring(now, 1), true)
	st, prob := srv.svc.openBoardStore()
	if prob != nil {
		t.Fatalf("openBoardStore: %+v", prob)
	}
	startOut, err := srv.cli.GoalsStart(ctx, uiprotocol.GoalsStartArgs{
		Confirmed:     true,
		TopicTitle:    "T63 看板只读变价失效",
		Draft:         uiprotocol.GoalStartDraft{Title: "S1 通勤裙", Objective: "S1 店推荐通勤裙"},
		SuiteID:       uiprotocol.SuiteCustomerServiceID,
		SuiteRevision: uiprotocol.SuiteCustomerServiceRev,
		Presales:      &uiprotocol.PresalesDemandArgs{BudgetText: "300", Currency: "CNY", Limit: 1, Occasion: "通勤"},
	})
	if err != nil || startOut.Presales == nil || startOut.Presales.Delivery == nil {
		t.Fatalf("GoalsStart v1: out=%+v err=%v", startOut, err)
	}
	goalID := startOut.GoalID
	g, err := st.GetGoal(goalID)
	if err != nil || len(g.Deliveries) == 0 {
		t.Fatalf("GetGoal v1: err=%v goal=%+v", err, g)
	}
	dlv := g.Deliveries[len(g.Deliveries)-1]
	revBeforeDrift := g.Revision

	// 发布同店涨价版本，制造真实资料漂移。
	v2Spec := t62CatalogS1Spring(now, 2)
	v2Spec.Products[0].PriceFen = t62Int64(32900)
	publishT62Store(t, srv.svc, wsDir, filepath.Join(wsDir, "stores", "s1-v2-up"), v2Spec, true)

	board1, err := srv.cli.BoardGet(ctx, uiprotocol.BoardGetArgs{GoalID: goalID})
	if err != nil {
		t.Fatalf("BoardGet after drift: %v", err)
	}
	bg1 := findBoardGoal(t, board1.Goals, goalID)
	if len(bg1.Deliveries) != 1 || bg1.Deliveries[0].Status != string(goalbook.DeliveryReady) {
		t.Fatalf("只读看板读取不得主动撤回变价草稿: %+v", bg1.Deliveries)
	}
	chk := bg1.PresalesCheck
	if chk == nil || chk.Valid || chk.DeliveryID != dlv.ID || chk.Reason == "" {
		t.Fatalf("变价后只读复核必须返回失效结果: %+v", chk)
	}
	if bg1.Deliveries[0].Draft != "" || bg1.Deliveries[0].EvidenceCount != 0 || len(bg1.Deliveries[0].Evidence) != 0 {
		t.Fatalf("变价失效草稿正文与逐款依据必须立即隐藏: %+v", bg1.Deliveries[0])
	}
	if bg1.Deliveries[0].SourceNote != dlv.SourceNote || bg1.Deliveries[0].WithdrawnReason != "" {
		t.Fatalf("只读复核不得改写可信来源或伪造撤回原因: %+v", bg1.Deliveries[0])
	}
	gAfterRO, _ := st.GetGoal(goalID)
	if gAfterRO.Revision != revBeforeDrift || gAfterRO.Deliveries[0].Status != goalbook.DeliveryReady ||
		gAfterRO.Deliveries[0].SourceNote != dlv.SourceNote || gAfterRO.Deliveries[0].WithdrawnReason != "" {
		t.Fatalf("只读复核绝不得改写原交付历史: rev=%d/%d dlv=%+v", gAfterRO.Revision, revBeforeDrift, gAfterRO.Deliveries[0])
	}
	board2, err := srv.cli.BoardGet(ctx, uiprotocol.BoardGetArgs{GoalID: goalID})
	if err != nil {
		t.Fatalf("BoardGet repeat: %v", err)
	}
	if bg2 := findBoardGoal(t, board2.Goals, goalID); bg2.Revision != revBeforeDrift || bg2.Deliveries[0].Status != string(goalbook.DeliveryReady) {
		t.Fatalf("重复只读读取不得改写交付状态或修订: rev=%d/%d dlv=%+v", bg2.Revision, revBeforeDrift, bg2.Deliveries[0])
	}

	// 显式业务复核仍必须持久撤回失效草稿，且同 command_id 重放幂等。
	const activeVerifyCmd = "cmd-t63-board-active-verify-drift"
	out1, err := srv.cli.PresalesVerifyDelivery(ctx, uiprotocol.BoardApplyArgs{CommandID: activeVerifyCmd, GoalID: goalID})
	if err != nil || out1.DeliveryCheck == nil || out1.DeliveryCheck.Valid || !out1.DeliveryCheck.Withdrawn {
		t.Fatalf("显式业务复核必须持久撤回失效草稿: out=%+v err=%v", out1, err)
	}
	gAfterActive, _ := st.GetGoal(goalID)
	if gAfterActive.Revision != revBeforeDrift+1 || gAfterActive.Deliveries[0].Status != goalbook.DeliveryWithdrawn ||
		gAfterActive.Deliveries[0].SourceNote != dlv.SourceNote || gAfterActive.Deliveries[0].WithdrawnReason == "" {
		t.Fatalf("业务撤回后修订应+1、保留来源并记录独立撤回原因: rev=%d/%d dlv=%+v", gAfterActive.Revision, revBeforeDrift+1, gAfterActive.Deliveries[0])
	}
	out2, err := srv.cli.PresalesVerifyDelivery(ctx, uiprotocol.BoardApplyArgs{CommandID: activeVerifyCmd, GoalID: goalID})
	if err != nil || out2.DeliveryCheck == nil || out2.DeliveryCheck.Valid || !out2.DeliveryCheck.Withdrawn ||
		out2.DeliveryCheck.Revision != gAfterActive.Revision {
		t.Fatalf("重复业务复核必须幂等且不再递增修订: out=%+v err=%v", out2, err)
	}
}

var _ = (*uiclient.Client)(nil)
