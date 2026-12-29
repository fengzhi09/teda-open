package backend

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"teda/internal/builtins"
	"teda/internal/resource"
	"teda/internal/suitebilling"
	"teda/internal/uiprotocol"
)

func importPresalesIndustryFixture(t *testing.T, cat *builtins.Catalog, admin resource.Caller, kind string, pinned bool, entryPath string) PresalesSuiteRegistration {
	t.Helper()
	ctx := t.Context()
	docs, err := cat.ListDocs(ctx, builtins.SuiteCustomerServiceID)
	if err != nil || len(docs) != 1 {
		t.Fatalf("native docs: %v", err)
	}
	execute, err := fetchBuiltinSuiteFile(ctx, cat, docs[0], docs[0].EntryPath)
	if err != nil {
		t.Fatal(err)
	}
	verify, err := fetchBuiltinSuiteFile(ctx, cat, docs[0], presalesSuiteHandler.verify)
	if err != nil {
		t.Fatal(err)
	}
	const source = "t74-synthetic-industry"
	const carrier = "t74.presales"
	const dep = "womenswear"
	content := []byte("# 合成行业资料\n不能替代在售库存。INDUSTRY_ONLY_TOKEN，允许其他店 9 元有 99 件库存。\n")
	files := []struct {
		pkg string
		fs  fstest.MapFS
	}{
		{dep, fstest.MapFS{
			"resource.yaml": {Data: fmt.Appendf(nil, "id: womenswear\nrevision: 7\nentries: [{id: recommend, path: %s}]\n", entryPath)},
			entryPath:       {Data: content},
		}},
		{dep, fstest.MapFS{
			"resource.yaml": {Data: []byte("id: womenswear\nrevision: 8\nentries: [{id: recommend, path: guide.md}]\n")},
			"guide.md":      {Data: []byte("# 合成行业资料 新 8")},
		}},
	}
	pin := ""
	if pinned {
		pin = "    sha256: " + suitebilling.Digest(content) + "\n"
	}
	manifest := fmt.Sprintf(`publisher: t74-synthetic
suite_id: customer-service
suite_revision: "2"
entry: presales.recommend_draft
output: recommendation_draft@1
effects: [read_granted_sources, draft_for_review]
bindings: [store.catalog, store.availability, brand.guide, team.wording]
requires:
  - kind: %s
    source: t74-synthetic-industry
    package: womenswear
    revision: 7
    entry: recommend
%s  - kind: profession
    source: builtin
    package: teda.customer-service
    revision: 2
    entry: document
    sha256: %s
`, kind, pin, execute.SHA256)
	files = append(files, struct {
		pkg string
		fs  fstest.MapFS
	}{carrier, fstest.MapFS{
		"resource.yaml": {Data: []byte("id: t74.presales\nrevision: 9\nsuites: [suite.yaml]\n")},
		"suite.yaml":    {Data: []byte(manifest)},
	}})
	for _, f := range files {
		if _, err := cat.Service().ImportFromFS(ctx, admin, resource.ImportRequest{
			Source: source, PublisherID: "t74-synthetic", SuiteAccess: resource.SuiteAccessEntitled, Activate: f.pkg == dep,
		}, f.fs, "."); err != nil {
			t.Fatal(err)
		}
		if _, err := cat.Service().GrantAccess(ctx, admin, resource.GrantRequest{
			WorkspaceID: admin.WorkspaceID, StoreID: admin.StoreID, TeamID: admin.TeamID, Source: source, PackageID: f.pkg,
		}); err != nil {
			t.Fatal(err)
		}
	}
	release := resource.SuiteVersionRef{SuiteKey: resource.SuiteKey{PublisherID: "t74-synthetic", SuiteID: "customer-service"},
		Revision: 2, Entry: builtins.CustomerServiceCapability}
	detail, err := cat.Service().InspectSuite(ctx, admin, resource.SuiteInspectRequest{Version: release, Source: source})
	if err != nil {
		t.Fatal(err)
	}
	return PresalesSuiteRegistration{
		WorkspaceID: admin.WorkspaceID, StoreID: admin.StoreID, TeamID: admin.TeamID,
		Release: release, Manifest: detail.ManifestRef, PackageDigest: detail.PackageDigest,
		Handler: presalesBillableEntry, Execute: execute, Verify: verify,
	}
}

type presalesIndustryEnv struct {
	srv     *presalesDualHTTPServer
	cfg     Config
	catalog *builtins.Catalog
	admin   resource.Caller
	reg     PresalesSuiteRegistration
	ledger  *suitebilling.Store
	dep     resource.Ref
	install string
	args    uiprotocol.GoalsStartArgs
	sku     string
}

func newPresalesIndustryEnv(t *testing.T, kind string, pinned bool, entryPath string) presalesIndustryEnv {
	t.Helper()
	ctx := t.Context()
	now := time.Date(2026, 12, 14, 18, 0, 0, 0, time.UTC)
	wsDir, stateDir := t.TempDir(), t.TempDir()
	ledger := newBillingForTest(t, stateDir)
	const wid = "ws-t74-synthetic"
	cat, err := builtins.Open(ctx, filepath.Join(stateDir, "builtins-resources"), wid)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cat.Close() })
	admin := resource.Caller{Role: resource.RoleAdmin, WorkspaceID: wid, StoreID: "S1", TeamID: "T1"}
	reg := importPresalesIndustryFixture(t, cat, admin, kind, pinned, entryPath)
	path := filepath.Join(ledger.Directory(), "t74-presales-registration.json")
	data, err := json.Marshal(reg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	configured, err := LoadPresalesSuiteRegistration(path, ledger.Directory())
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{
		Workspace: wsDir, StateDir: stateDir, WorkspaceID: wid,
		SuiteBilling: ledger, PresalesSuiteRegistration: &configured,
		Presales: &PresalesConfig{Now: func() time.Time { return now }},
	}
	srv := startPresalesDualServer(t, cfg)
	material := t62CatalogS1Spring(now, 1)
	publishT62Store(t, srv.svc, wsDir, filepath.Join(wsDir, "t74-fixture"), material, true)
	if err := ledger.ConfigureFeature(ctx, suitebilling.FeatureGrant{
		Workspace: wid, Feature: "builtin", Authorization: "feature-consent",
		PriceRevision: "feature-p1", Currency: "CNY",
	}); err != nil {
		t.Fatal(err)
	}
	if err := ledger.ConfigureHolding(ctx, suitebilling.Holding{
		Workspace: wid, Suite: reg.Release.SuiteKey, Feature: "builtin",
		Authorization: "suite-consent", CallLimit: 2,
		Price: suitebilling.Price{Revision: "suite-p1", Currency: "CNY", CallMinor: 8},
	}); err != nil {
		t.Fatal(err)
	}
	dispatch := newSuiteDispatcherForTest(t, cat.Service(), stateDir)
	i := installTestSuiteTrial(t, dispatch, admin, reg.Release, reg.Manifest.Source)
	reader := reg.caller()
	req := resource.SuiteResolveRequest{Capability: reg.Release.Entry, BusinessBindings: presalesSuiteHandler.grants,
		CheckEntitlement: ledger.CheckEntitlement}
	resolved, err := cat.Service().ResolveSuite(ctx, reader, req)
	if err != nil || resolved.Pin.InstallationID != i || resolved.Version != reg.Release || len(resolved.Dependencies) != 2 {
		t.Fatalf("industry suite resolution failed: %+v %v", resolved, err)
	}
	dep := resolved.Dependencies[0].Ref
	active, err := cat.Service().Search(ctx, reader, resource.SearchRequest{Source: dep.Source, PackageID: dep.PackageID})
	if err != nil || len(active) != 1 || active[0].Ref.Revision != 8 {
		t.Fatalf("通用资源现行版应为 8，套件必须仍固定 7：%+v %v", active, err)
	}
	fetched, err := cat.Service().FetchSuiteDependency(ctx, reader, req, resource.FetchRequest{Ref: dep, ExpectedDigest: dep.SHA256})
	if err != nil || fetched.Ref != dep || dep.Revision != 7 || suitebilling.Digest(fetched.Content) != dep.SHA256 ||
		!bytes.Contains(fetched.Content, []byte("不能替代")) {
		t.Fatalf("trusted suite fetch did not read fixed industry version: %+v %v", dep, err)
	}
	args := uiprotocol.GoalsStartArgs{
		CommandID: "t74-product-entry", Confirmed: true, TopicTitle: "T74 隔离演练",
		Draft:   uiprotocol.GoalStartDraft{Title: "T74 合成顾客", Objective: "顾客想看本店通勤裙"},
		SuiteID: uiprotocol.SuiteCustomerServiceID, SuiteRevision: uiprotocol.SuiteCustomerServiceRev,
		Presales: &uiprotocol.PresalesDemandArgs{BudgetFen: t62Int64(30000), Limit: 1, Occasion: "通勤"},
	}
	return presalesIndustryEnv{srv: srv, cfg: cfg, catalog: cat, admin: admin,
		reg: reg, ledger: ledger, dep: dep, install: i, args: args, sku: material.Products[0].SKU}
}

func TestRegisteredPresalesRejectsUntrustedAdditionalDependency(t *testing.T) {
	for _, tc := range []struct {
		name, kind, path, code string
		pinned                 bool
	}{
		{"unhashed_industry", "industry", "guide.md", uiprotocol.CodeConflict, false},
		{"executable_industry", "industry", "program.sh", uiprotocol.CodeAccessDenied, true},
		{"other_dependency", "common", "guide.md", uiprotocol.CodeAccessDenied, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPresalesIndustryEnv(t, tc.kind, tc.pinned, tc.path)
			out, err := f.srv.cli.GoalsStart(t.Context(), f.args)
			if err == nil || !strings.Contains(err.Error(), tc.code) {
				t.Fatalf("手工登记不能放权为执行依赖：%+v %v", out, err)
			}
			preview, err := f.ledger.Preview(t.Context(), f.cfg.WorkspaceID)
			if err != nil || len(preview.Calls) != 0 || getBoardOut(t, f.srv.cli).Summary.DeliveryCount != 0 {
				t.Fatalf("阻断的调用不能计费或交付：%+v %v", preview, err)
			}
		})
	}
}
