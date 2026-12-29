package backend

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"teda/internal/builtins"
	"teda/internal/goalbook"
	"teda/internal/presales"
	"teda/internal/resource"
	"teda/internal/uiprotocol"
)

func TestPresalesFormalStockRefresh(t *testing.T) {
	for _, tc := range []struct {
		name  string
		want  presales.Status
		reads int
	}{
		{"W13", presales.StatusDraft, 3},
		{"只白", presales.StatusNeedsEvidence, 2},
		{"库存不变只换修订", presales.StatusNeedsEvidence, 2},
		{"显式固定修订", presales.StatusNeedsEvidence, 2},
		{"预览摘要不符", presales.StatusNeedsEvidence, 1},
		{"价格上涨", presales.StatusNeedsEvidence, 2},
		{"首选库存未知", presales.StatusNeedsEvidence, 2},
		{"已发布资产遭篡改", presales.StatusNeedsEvidence, 2},
		{"另一平台同款", presales.StatusNeedsEvidence, 2},
		{"再次换版", presales.StatusNeedsEvidence, 3},
		{"再次查询前撤权", presales.StatusNeedsEvidence, 3},
		{"最后一次查询后取消", presales.StatusNeedsEvidence, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runFormalStockRefresh(t, tc.name, tc.want, tc.reads)
		})
	}
}

func runFormalStockRefresh(t *testing.T, scenario string, want presales.Status, expectedReads int) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	now := time.Date(2026, 12, 14, 20, 0, 0, 0, time.UTC)
	ws, stateDir := t.TempDir(), t.TempDir()
	billing := newBillingForTest(t, stateDir)
	srv := startPresalesDualServer(t, Config{
		Workspace: ws, WorkspaceID: "ws-fit-refresh", StateDir: stateDir, SuiteBilling: billing,
		Presales: &PresalesConfig{Now: func() time.Time { return now }},
	})
	spec := t62CatalogS1Spring(now, 1)
	spec.Platform, spec.Store = "P", "P~A"
	brand := spec.Brands[0]
	spec.Guides = []t62GuideSpec{{
		Style: "D17", ID: "FIT17-v1", Brand: brand, Revision: "1", Text: "按本款尺码表核对净体围。",
		FitBands: map[string]presales.FitBand{"M": {Chest: []int{86, 90}, Waist: []int{70, 74}}},
	}}
	spec.Products = []t62ProductSpec{
		{Receipt: "white-before", SKU: "D17-white-M", Color: "白", Style: "D17", Size: "M", Name: "云影连衣裙", Brand: brand, Guide: "FIT17-v1", PriceFen: t62Int64(29900), Stock: t62Int(1), OnSale: true},
		{Receipt: "red-before", SKU: "D17-red-M", Color: "红", Style: "D17", Size: "M", Name: "云影连衣裙", Brand: brand, Guide: "FIT17-v1", PriceFen: t62Int64(29900), Stock: t62Int(3), OnSale: true},
	}
	publishT62Store(t, srv.svc, ws, filepath.Join(ws, "v1"), spec, true)
	grantSuiteForTest(t, srv.svc, presalesBillableEntry.SuiteKey)
	cat := openBSPTestCatalog(t, srv.svc)
	dispatch := newSuiteDispatcherForTest(t, cat.Service(), stateDir)
	team := resource.Caller{Role: resource.RoleAdmin, WorkspaceID: srv.svc.boardWorkspaceID(), StoreID: spec.Store, TeamID: spec.Team}
	installTestSuiteTrial(t, dispatch, team, presalesBillableEntry, builtins.SourceBuiltin)

	topic, err := srv.cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
		CommandID: "refresh-topic", Action: uiprotocol.BoardActionCreateTopic, Title: "女装售前咨询",
	})
	if err != nil || len(topic.Topics) != 1 {
		t.Fatalf("创建议题: %+v %v", topic, err)
	}
	board, err := srv.cli.BoardApply(ctx, uiprotocol.BoardApplyArgs{
		CommandID: "refresh-goal", Action: uiprotocol.BoardActionCreateGoal, TopicID: topic.Topics[0].ID,
		Title: "D17 白色优先", Objective: "核实本店 D17 尺码与库存",
		SuiteID: uiprotocol.SuiteCustomerServiceID, SuiteRevision: uiprotocol.SuiteCustomerServiceRev,
	})
	if err != nil || len(board.Goals) != 1 {
		t.Fatalf("创建目标: %+v %v", board, err)
	}
	st, prob := srv.svc.openBoardStore()
	if prob != nil {
		t.Fatal(prob)
	}
	goal, err := st.GetGoal(board.Goals[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	business, prob := srv.svc.openPresalesBusinessContext(ctx, goal.ID, nil)
	if prob != nil {
		t.Fatal(prob)
	}
	defer business.cat.Close()

	fit := &presales.FitDemand{Styles: []string{"D17"}, PrimaryColor: "白", FallbackColors: []string{"红"}, ChestCM: 88, WaistCM: 72, Quantity: 1}
	if scenario == "只白" {
		fit.FallbackColors = nil
	}
	var pin, digest string
	switch scenario {
	case "W13":
		pin, digest = "1", business.material.SourceDigest
	case "显式固定修订":
		pin = "1"
	case "预览摘要不符":
		pin, digest = "1", strings.Repeat("f", 64)
	}
	demand := &presales.CustomerDemand{Fit: fit, BudgetFen: t62Int64(30000), Currency: "CNY", Limit: 1}
	opts, _ := buildPresalesRunOptions(business.material, business.deps, demand, pin, digest, false, false)
	srv.svc.preparePresalesBilling(&opts, goal.ID, business)

	next := spec
	next.Revision = 2
	next.Products = slices.Clone(spec.Products)
	next.Products[0].Stock, next.Products[0].Receipt = t62Int(0), "white-after"
	next.Products[1].Receipt = "red-after"
	reads := 0
	deps := business.deps
	source := deps.Source
	deps.Source = presales.DataSourceFunc(func(qctx context.Context, q presales.Query) (presales.Snapshot, error) {
		reads++
		if reads == 2 {
			switch scenario {
			case "库存不变只换修订":
				next.Products[0].Stock = spec.Products[0].Stock
			case "首选库存未知":
				next.Products[0].Stock = nil
			case "价格上涨":
				next.Products[1].PriceFen = t62Int64(29999)
			case "另一平台同款":
				next.Platform, next.Store = "Q", "Q~A"
			}
			publishT62Store(t, srv.svc, ws, filepath.Join(ws, "v2"), next, true)
			switch scenario {
			case "已发布资产遭篡改":
				path := filepath.Join(srv.svc.boardBuiltinsResourceDir(), "packages", presales.StoreSource, presales.StorePackageID(spec.Store), "2", "assets", "store.json")
				if err := os.WriteFile(path, []byte(`{"forged":true}`), 0o600); err != nil {
					t.Fatal(err)
				}
			case "另一平台同款":
				q.Store = next.Store
			}
		}
		if reads == 3 {
			switch scenario {
			case "再次换版":
				next.Revision = 3
				next.Products[1].Stock = t62Int(0)
				publishT62Store(t, srv.svc, ws, filepath.Join(ws, "v3"), next, true)
			case "再次查询前撤权":
				local, err := srv.svc.openPresalesLocalStoreService(cat.Service(), nil)
				if err != nil {
					t.Fatal(err)
				}
				if err := local.Revoke(qctx, spec.Store, spec.Team); err != nil {
					t.Fatal(err)
				}
			}
		}
		snap, err := source.Query(qctx, q)
		if reads == 3 && scenario == "最后一次查询后取消" {
			cancel()
		}
		return snap, err
	})
	load := func(context.Context) (presales.Deps, func() error, error) { return deps, nil, nil }
	out, err := presalesWorkflow.Execute(ctx, st, goal, "refresh-run", opts, load)
	if err != nil || out.Status != want || reads != expectedReads {
		t.Fatalf("运行结果: status=%s，查货=%d，out=%+v，err=%v", out.Status, reads, out, err)
	}
	current, err := st.GetGoal(goal.ID)
	if err != nil || current.SpecRevision != goal.SpecRevision || len(current.Runs) != 1 {
		t.Fatalf("运行或冻结需求异常: %+v %v", current, err)
	}
	if want != presales.StatusDraft {
		if len(current.Deliveries) != 0 {
			t.Fatalf("不应交付旧候选或未经批准的替代款: %+v", current.Deliveries)
		}
		return
	}
	if !strings.Contains(out.Summary, "已撤回售罄的首选推荐") || len(out.FitQueries) != 3 || out.FitQueries[0].Revision != "1" ||
		out.FitQueries[1].Revision != "2" || out.FitQueries[2].Revision != "2" ||
		out.FitQueries[0].SourceDigest == out.FitQueries[1].SourceDigest ||
		out.FitQueries[1].SourceDigest != out.FitQueries[2].SourceDigest {
		t.Fatalf("三次查证应保留各自发布依据: %+v", out.FitQueries)
	}
	delivery := current.Deliveries[0]
	if !strings.Contains(delivery.Draft, "红色 M 码") || !strings.Contains(delivery.Draft, "299") ||
		!slices.ContainsFunc(delivery.Evidence, func(e goalbook.EvidenceItem) bool {
			return e.RefID == "white-before" && e.Revision == "1" && strings.Contains(e.Note, "撤回原候选")
		}) {
		t.Fatalf("应撤回旧白 M 回执后交付红 M: %+v", delivery)
	}
	check, prob := srv.svc.verifyPresalesGoalDelivery(ctx, st, goal.ID, delivery.ID, "refresh-verify", 0, true)
	if prob != nil || check == nil || !check.Valid {
		t.Fatalf("正式交付复核未通过: %+v %v", check, prob)
	}
	if prob := srv.svc.reconcilePresalesCall(ctx, st, goal.ID, out, check); prob != nil {
		t.Fatal(prob)
	}
	current, err = st.GetGoal(goal.ID)
	if err != nil {
		t.Fatal(err)
	}
	quoted, _ := callPresalesWebOK[uiprotocol.PresalesQuoteOut](t, srv, uiprotocol.FuncPresalesQuote, uiprotocol.PresalesQuoteArgs{
		ExpectedBackendInstanceID: srv.svc.InstanceID(), GoalID: goal.ID, GoalRevision: current.Revision,
		DeliveryID: delivery.ID, SKU: "D17-red-M",
	})
	if quoted.Revision != 2 || quoted.Store != "P~A" || quoted.Price != "299 元" {
		t.Fatalf("正式报价入口应只返回新修订的本店红 M: %+v", quoted)
	}
	replayed, err := presalesWorkflow.Execute(ctx, st, goal, "refresh-run", opts, load)
	if err != nil || !replayed.Replayed || reads != 3 || len(replayed.FitQueries) != 3 {
		t.Fatalf("重放应复用原三次查证与运行: %+v %v", replayed, err)
	}
	preview, err := billing.Preview(ctx, srv.svc.boardWorkspaceID())
	if err != nil || preview.Successful != 1 || len(preview.Calls) != 1 || preview.Calls[0].Price.CallMinor != 8 {
		t.Fatalf("只计量原业务调用及原价格: %+v %v", preview, err)
	}
}
