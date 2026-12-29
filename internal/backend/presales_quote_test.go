package backend

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"teda/internal/builtins"
	"teda/internal/goalbook"
	"teda/internal/presales"
	"teda/internal/resource"
	"teda/internal/uiprotocol"
)

func TestPresalesQuoteWebReadsOnePinnedProduct(t *testing.T) {
	now := time.Date(2026, 12, 17, 3, 0, 0, 0, time.UTC)
	clock := newPresalesTestClock(now)
	ws, stateDir := t.TempDir(), t.TempDir()
	cfg := Config{Workspace: ws, WorkspaceID: "ws-quote", StateDir: stateDir, Presales: &PresalesConfig{Now: clock.Now}, SuiteBilling: newBillingForTest(t, stateDir)}
	srv := startPresalesDualServer(t, cfg)
	spec := t62CatalogS1Spring(now, 1)
	spec.Platform, spec.Store = "P", "P~A"
	spec.Products[1].PriceFen = t62Int64(41234)
	spec.Brands = append(spec.Brands, "明朗乙")
	spec.Products[2].Brand, spec.Guides[1].Brand = "明朗乙", "明朗乙"
	publishT62Store(t, srv.svc, ws, filepath.Join(ws, "v1"), spec, true)
	grantSuiteForTest(t, srv.svc, presalesBillableEntry.SuiteKey)
	cat := openBSPTestCatalog(t, srv.svc)
	team := resource.Caller{Role: resource.RoleAdmin, WorkspaceID: cfg.WorkspaceID, StoreID: spec.Store, TeamID: spec.Team}
	dispatch := newSuiteDispatcherForTest(t, cat.Service(), stateDir)
	installation := installTestSuiteTrial(t, dispatch, team, presalesBillableEntry, builtins.SourceBuiltin)
	start, err := srv.cli.GoalsStart(t.Context(), uiprotocol.GoalsStartArgs{
		Confirmed: true, TopicTitle: "客服报价", SuiteID: uiprotocol.SuiteCustomerServiceID,
		SuiteRevision: uiprotocol.SuiteCustomerServiceRev,
		Draft:         uiprotocol.GoalStartDraft{Title: "顾客想看通勤裙", Objective: "按预算推荐本店通勤裙"},
		Presales:      &uiprotocol.PresalesDemandArgs{BudgetText: "500", Currency: "CNY", Limit: 2, Occasion: "通勤"},
	})
	if err != nil || start.Presales == nil || start.Presales.Delivery == nil {
		t.Fatalf("客服业务未生成草稿: %+v, %v", start, err)
	}
	g, err := goalbook.ReadWorkspaceGoal(srv.svc.boardStateBaseDir(), cfg.WorkspaceID, start.GoalID)
	if err != nil || len(g.Deliveries) != 1 {
		t.Fatalf("草稿未落盘: %+v, %v", g.Deliveries, err)
	}
	d := g.Deliveries[0]
	if d.SuiteTarget.Pin.InstallationID != installation || d.SuiteTarget.Scope.BrandID != "" {
		t.Fatalf("多品牌目录应绑定团队级试行安装: %+v", d.SuiteTarget)
	}
	board, _ := callPresalesWebOK[uiprotocol.BoardOut](t, srv, uiprotocol.FuncBoardGet, uiprotocol.BoardGetArgs{GoalID: g.ID})
	projected := findBoardGoal(t, board.Goals, g.ID).Deliveries[0]
	if projected.Draft == "" || projected.InteractiveResource == nil || len(projected.QuoteItems) != 2 || projected.QuoteItems[1].SKU != spec.Products[1].SKU {
		t.Fatalf("现有草稿缺少可选商品: %+v", projected)
	}
	args := uiprotocol.PresalesQuoteArgs{
		ExpectedBackendInstanceID: srv.svc.instanceID, GoalID: g.ID,
		GoalRevision: g.Revision, DeliveryID: d.ID, SKU: projected.QuoteItems[1].SKU,
	}
	pageArgs := uiprotocol.InteractiveResourceArgs{PresalesQuoteArgs: args, Resource: *projected.InteractiveResource}
	page, _ := callPresalesWebOK[uiprotocol.InteractiveResourceOut](t, srv, uiprotocol.FuncInteractiveResource, pageArgs)
	if page.Resource != pageArgs.Resource || uiprotocol.InteractiveResourceRef(d.InteractiveResource) != page.Resource ||
		page.PageSHA256 != page.Resource.PageSHA256 || page.PageSHA256 == page.Resource.SHA256 || page.Title != "单店商品报价" || page.Quote.Price != "412.34 元" {
		t.Fatalf("页面未返回固定来源和动态报价: %+v", page)
	}
	pageError := func(req any, code string) {
		t.Helper()
		_, out, raw := callPresalesWebErr(t, srv, uiprotocol.FuncInteractiveResource, req)
		if out.Error.Code != code || strings.Contains(string(raw), "412.34") || strings.Contains(string(raw), stateDir) {
			t.Fatalf("交互资源应拒绝读取并返回 %s: %s", code, raw)
		}
	}
	mismatch := pageArgs
	mismatch.Resource.PageSHA256 = pageArgs.Resource.SHA256
	pageError(mismatch, uiprotocol.CodeConflict)
	admin := resource.Caller{Role: resource.RoleAdmin, WorkspaceID: cfg.WorkspaceID}
	for _, fixture := range []struct {
		name, path, body, code string
	}{
		{"alternate", "quote.json", `{"version":1,"title":"另一版本页面","read":"presales.quote"}`, ""},
		{"invalid", "quote.json", `{"version":1,"title":"只能读取","read":"presales.quote","url":"https://example.invalid"}`, uiprotocol.CodeInvalidArgument},
		{"action", "quote.json", `{"version":1,"title":"权限测试","read":"interaction.approve"}`, uiprotocol.CodeInvalidArgument},
		{"html", "quote.html", `<p>静态证据</p><script>fetch('/blocked')</script>`, uiprotocol.CodeConflict},
	} {
		files := fstest.MapFS{
			"resource.yaml": {Data: []byte("id: " + fixture.name + "\nrevision: 1\npage: " + fixture.path + "\n")},
			fixture.path:    {Data: []byte(fixture.body)},
		}
		receipt, err := cat.Service().ImportFromFS(t.Context(), admin, resource.ImportRequest{Source: "test-package"}, files, ".")
		if err != nil {
			t.Fatal(err)
		}
		req := pageArgs
		req.Resource = uiprotocol.InteractiveResourceRef{Source: "test-package", PackageID: fixture.name, Revision: 1, SHA256: receipt.ManifestDigest}
		pageError(req, uiprotocol.CodeAccessDenied)
		if _, err = cat.Service().GrantAccess(t.Context(), admin, resource.GrantRequest{
			WorkspaceID: cfg.WorkspaceID, StoreID: spec.Store, TeamID: spec.Team,
			Source: req.Resource.Source, PackageID: fixture.name,
		}); err != nil {
			t.Fatal(err)
		}
		if fixture.code != "" {
			pageError(req, fixture.code)
		} else {
			alternate, _ := callPresalesWebOK[uiprotocol.InteractiveResourceOut](t, srv, uiprotocol.FuncInteractiveResource, req)
			if alternate.Title != "另一版本页面" || alternate.Resource.PackageID != fixture.name || alternate.Quote.Price != page.Quote.Price {
				t.Fatalf("通用入口没有使用获准包的页面: %+v", alternate)
			}
		}
		if fixture.code == "" {
			if _, err := cat.Service().RevokeAccess(t.Context(), admin, resource.GrantRequest{
				WorkspaceID: cfg.WorkspaceID, StoreID: spec.Store, TeamID: spec.Team,
				Source: req.Resource.Source, PackageID: fixture.name,
			}); err != nil {
				t.Fatal(err)
			}
			pageError(req, uiprotocol.CodeAccessDenied)
		}
		if fixture.path == "quote.html" {
			ref := resource.Ref{Source: "test-package", PackageID: fixture.name, Revision: 1}
			scoped := resource.Caller{Role: resource.RoleReader, WorkspaceID: cfg.WorkspaceID, StoreID: spec.Store, TeamID: spec.Team}
			static, err := cat.Service().Fetch(t.Context(), scoped, resource.FetchRequest{Ref: ref})
			if err != nil || !static.StaticOnly || !strings.Contains(string(static.Content), "静态证据") ||
				strings.Contains(string(static.Content), "fetch") {
				t.Fatalf("静态抓取必须只返回 HTML 正文: %+v, %v", static, err)
			}
		}
	}
	badPage := pageArgs
	badPage.Resource.SHA256 = strings.Repeat("0", 64)
	pageError(badPage, uiprotocol.CodeConflict)
	badPage = pageArgs
	badPage.Resource.PackageID = "../quote"
	pageError(badPage, uiprotocol.CodeDependencyUnavailable)
	pageError(map[string]any{
		"expected_backend_instance_id": args.ExpectedBackendInstanceID, "goal_id": args.GoalID,
		"goal_revision": args.GoalRevision, "delivery_id": args.DeliveryID, "sku": args.SKU,
		"resource": map[string]any{"source": "builtin", "package_id": "page", "revision": 1, "sha256": "hash", "rel_path": "../../secret"},
	}, uiprotocol.CodeInvalidArgument)

	expectError := func(args any, code string) {
		t.Helper()
		_, out, raw := callPresalesWebErr(t, srv, uiprotocol.FuncPresalesQuote, args)
		if out.Error.Code != code || strings.Contains(string(raw), "412.34") || strings.Contains(string(raw), stateDir) {
			t.Fatalf("错误响应应为 %s 且无报价或宿主路径: %s", code, raw)
		}
		if given, ok := args.(uiprotocol.PresalesQuoteArgs); ok {
			req := pageArgs
			req.PresalesQuoteArgs = given
			pageError(req, code)
		}
	}

	for range 2 {
		quote, raw := callPresalesWebOK[uiprotocol.PresalesQuoteOut](t, srv, uiprotocol.FuncPresalesQuote, args)
		if quote.Price != "412.34 元" || quote.SKU != args.SKU || quote.GoalID != g.ID || quote.DeliveryID != d.ID ||
			quote.WorkspaceID != cfg.WorkspaceID || quote.Revision != 1 || quote.Source != "pos-P~A-v1" ||
			quote.Store != spec.Store || quote.Team != spec.Team || !quote.CollectedAt.Equal(spec.CollectedAt) ||
			!quote.ExpiresAt.Equal(spec.ExpiresAt) || !quote.CheckedAt.Equal(now) || strings.Contains(string(raw), spec.Products[0].SKU) {
			t.Fatalf("没有返回选定商品和完整的有效范围: %s", raw)
		}
	}
	wrong := args
	wrong.SKU = spec.Products[2].SKU
	expectError(wrong, uiprotocol.CodeAccessDenied)

	duplicate := spec
	duplicate.Products = append([]t62ProductSpec(nil), spec.Products...)
	duplicate.Products[2].SKU = args.SKU
	dupPath := filepath.Join(ws, "duplicate-sku")
	writeT62StoreDir(t, dupPath, duplicate)
	store, err := srv.svc.openPresalesLocalStoreService(cat.Service(), []string{ws})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Preflight(t.Context(), presales.StorePreflightRequest{
		Dir: dupPath, Subject: srv.svc.presalesSubject(), Store: duplicate.Store, Team: duplicate.Team,
		Brands: duplicate.Brands, Revision: duplicate.Revision,
	}); !errors.Is(err, presales.ErrStoreInvalid) || !strings.Contains(err.Error(), "重复商品 "+args.SKU) {
		t.Fatalf("同一店铺不能用其他品牌的同 SKU 替代草稿商品: %v", err)
	}
	wrong = args
	wrong.GoalRevision++
	expectError(wrong, uiprotocol.CodeRevisionMismatch)
	wrong = args
	wrong.DeliveryID = "other-target-delivery"
	expectError(wrong, uiprotocol.CodeAccessDenied)
	wrong = args
	wrong.ExpectedBackendInstanceID = "old-instance"
	expectError(wrong, uiprotocol.CodeBackendChanged)
	expectError(map[string]any{
		"expected_backend_instance_id": args.ExpectedBackendInstanceID, "goal_id": args.GoalID,
		"goal_revision": args.GoalRevision, "delivery_id": args.DeliveryID, "sku": args.SKU,
		"url": "https://example.invalid/resource",
	}, uiprotocol.CodeInvalidArgument)

	otherWS := startPresalesDualServer(t, Config{Workspace: t.TempDir(), WorkspaceID: "ws-quote-other", StateDir: stateDir})
	wrong = args
	wrong.ExpectedBackendInstanceID = otherWS.svc.instanceID
	_, out, _ := callPresalesWebErr(t, otherWS, uiprotocol.FuncPresalesQuote, wrong)
	if out.Error.Code != uiprotocol.CodeNotFound {
		t.Fatalf("另一个工作区不可见原目标: %+v", out)
	}

	packages := filepath.Join(srv.svc.boardBuiltinsResourceDir(), "packages", presales.StoreSource)
	if err := os.Rename(packages, packages+".offline"); err != nil {
		t.Fatal(err)
	}
	_, offline, raw := callPresalesWebErr(t, srv, uiprotocol.FuncPresalesQuote, args)
	pageError(pageArgs, uiprotocol.CodeDependencyUnavailable)
	if err := os.Rename(packages+".offline", packages); err != nil {
		t.Fatal(err)
	}
	if offline.Error.Code != uiprotocol.CodeDependencyUnavailable || strings.Contains(string(raw), "412.34") {
		t.Fatalf("资料离线必须阻止报价: %s", raw)
	}

	clock.Advance(spec.ExpiresAt.Sub(now))
	expectError(args, uiprotocol.CodeSnapshotExpired)
	clock.Advance(now.Sub(spec.ExpiresAt))
	for _, scope := range []struct{ platform, store string }{{"P", "P~B"}, {"Q", "Q~A"}} {
		other := spec
		other.Platform, other.Store = scope.platform, scope.store
		publishT62Store(t, srv.svc, ws, filepath.Join(ws, scope.store), other, true)
		expectError(args, uiprotocol.CodeAccessDenied)
	}
	next := t62CatalogS1Spring(now, 2)
	next.Platform, next.Store = spec.Platform, spec.Store
	publishT62Store(t, srv.svc, ws, filepath.Join(ws, "v2"), next, true)
	expectError(args, uiprotocol.CodeConflict)

	_, err = cat.Service().RevokeAccess(t.Context(), resource.Caller{Role: resource.RoleAdmin}, resource.GrantRequest{
		WorkspaceID: cfg.WorkspaceID, Source: presales.StoreSource, PackageID: presales.StorePackageID(spec.Store), StoreID: spec.Store, TeamID: spec.Team,
	})
	if err != nil {
		t.Fatal(err)
	}
	expectError(args, uiprotocol.CodeAccessDenied)

	before, err := goalbook.ReadWorkspaceGoal(srv.svc.boardStateBaseDir(), cfg.WorkspaceID, g.ID)
	if err != nil || !reflect.DeepEqual(before, g) {
		t.Fatalf("报价读取改变了目标、草稿或运行: before=%+v after=%+v err=%v", g, before, err)
	}
}

func TestResourceQuoteOpenReadOnlyDoesNotProvisionMissingIndex(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing")
	res, err := resource.OpenReadOnly(t.Context(), path)
	if err == nil {
		res.Close()
		t.Fatal("不存在的资料库应返回错误")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("只读缺失资料库后不应创建任何目录: %v", err)
	}
}

func TestPresalesQuoteRejectsUnavailableStock(t *testing.T) {
	now := time.Now().UTC()
	for _, stock := range []*int{nil, t62Int(0)} {
		snapshot := presales.StoreSnapshot{
			Store: "S1",
			Material: presales.StoreMaterial{
				ExpiresAt: now.Add(time.Hour),
				Products: []presales.StoreProduct{{
					Product:     presales.Product{Store: "S1", SKU: "sku", OnSale: true, PriceFen: t62Int64(12000), Stock: stock},
					CollectedAt: now,
				}},
			},
		}
		out, prob := readPresalesQuote(snapshot, uiprotocol.PresalesQuoteArgs{SKU: "sku"}, "workspace", "", now)
		if prob == nil || prob.Code != uiprotocol.CodeEvidenceUnavailable || out.Price != "" {
			t.Fatalf("不可证实为有货的商品不应显示可用报价: %+v %+v", out, prob)
		}
	}
}
