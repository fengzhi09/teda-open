package backend

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"teda/internal/builtins"
	"teda/internal/goalbook"
	"teda/internal/resource"
	"teda/internal/uiprotocol"
)

func TestPresalesQuoteExternalRechecksRegistrationEntitlementAndNativeFiles(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 30, 0, 0, time.UTC)
	ws, stateDir := t.TempDir(), t.TempDir()
	config := Config{Workspace: ws, WorkspaceID: "ws-external-quote", StateDir: stateDir,
		SuiteBilling: newBillingForTest(t, stateDir), Presales: &PresalesConfig{Now: func() time.Time { return now }}}
	store := t62CatalogS1Spring(now, 1)
	cat, err := builtins.Open(t.Context(), filepath.Join(stateDir, "builtins-resources"), config.WorkspaceID)
	if err != nil {
		t.Fatal(err)
	}
	defer cat.Close()
	team := resource.Caller{Role: resource.RoleAdmin, WorkspaceID: config.WorkspaceID, StoreID: store.Store, TeamID: store.Team}
	registration := importPresalesDelegateForTest(t, cat, team, "external-quote", resource.SuiteAccessPublic)
	config.PresalesSuiteRegistration = &registration
	srv := startPresalesDualServer(t, config)
	grantSuiteForTest(t, srv.svc, registration.Release.SuiteKey)
	grantSuiteForTest(t, srv.svc, presalesBillableEntry.SuiteKey)
	dispatch := newSuiteDispatcherForTest(t, cat.Service(), stateDir)
	installation := installTestSuiteTrial(t, dispatch, team, registration.Release, registration.Manifest.Source)
	publishT62Store(t, srv.svc, ws, filepath.Join(ws, "store"), store, true)

	started, err := srv.cli.GoalsStart(t.Context(), uiprotocol.GoalsStartArgs{
		Confirmed: true, TopicTitle: "外来售前报价",
		SuiteID: uiprotocol.SuiteCustomerServiceID, SuiteRevision: uiprotocol.SuiteCustomerServiceRev,
		Draft:    uiprotocol.GoalStartDraft{Title: "店铺报价", Objective: "按预算推荐本店通勤裙"},
		Presales: &uiprotocol.PresalesDemandArgs{BudgetFen: t62Int64(50000), Limit: 1, Occasion: "通勤"},
	})
	if err != nil || started.Presales == nil || started.Presales.Delivery == nil {
		t.Fatalf("已登记外来套件没有产出草稿: %+v %v", started, err)
	}
	goal, err := goalbook.ReadWorkspaceGoal(srv.svc.boardStateBaseDir(), config.WorkspaceID, started.GoalID)
	if err != nil || len(goal.Deliveries) != 1 || goal.Deliveries[0].SuiteTarget.Pin.InstallationID != installation {
		t.Fatalf("没有固定外来套件交付: %+v %v", goal, err)
	}
	delivery := goal.Deliveries[0]
	args := uiprotocol.PresalesQuoteArgs{
		ExpectedBackendInstanceID: srv.svc.instanceID, GoalID: goal.ID, GoalRevision: goal.Revision,
		DeliveryID: delivery.ID, SKU: store.Products[0].SKU,
	}
	quote, _ := callPresalesWebOK[uiprotocol.PresalesQuoteOut](t, srv, uiprotocol.FuncPresalesQuote, args)
	if quote.SKU != args.SKU || quote.Store != store.Store {
		t.Fatalf("外来固定套件未读到本店指定款: %+v", quote)
	}

	expectDenied := func(t *testing.T, srv *presalesDualHTTPServer, code string) {
		t.Helper()
		req := args
		req.ExpectedBackendInstanceID = srv.svc.instanceID
		_, problem, raw := callPresalesWebErr(t, srv, uiprotocol.FuncPresalesQuote, req)
		if problem.Error.Code != code || strings.Contains(string(raw), quote.SKU) {
			t.Fatalf("报价应以 %s 拒绝，不下发商品: %s", code, raw)
		}
	}
	t.Run("撤销宿主登记", func(t *testing.T) {
		unregistered := config
		unregistered.PresalesSuiteRegistration = nil
		expectDenied(t, startPresalesDualServer(t, unregistered), uiprotocol.CodeCapabilityUnavailable)
	})
	t.Run("核对已固定验收引用", func(t *testing.T) {
		changed := registration
		changed.Verify.SHA256 = strings.Repeat("a", 64)
		configChanged := config
		configChanged.PresalesSuiteRegistration = &changed
		expectDenied(t, startPresalesDualServer(t, configChanged), uiprotocol.CodeConflict)
	})
	for _, ref := range []resource.Ref{registration.Execute, registration.Verify} {
		t.Run("核对磁盘上的"+ref.RelPath, func(t *testing.T) {
			path := filepath.Join(srv.svc.boardBuiltinsResourceDir(), "packages", ref.Source, ref.PackageID,
				strconv.Itoa(ref.Revision), filepath.FromSlash(ref.RelPath))
			original, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, append(append([]byte(nil), original...), '\n'), 0600); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := os.WriteFile(path, original, 0600); err != nil {
					t.Error(err)
				}
			})
			expectDenied(t, srv, uiprotocol.CodeConflict)
		})
	}
	t.Run("缺少账本", func(t *testing.T) {
		unbacked := &Service{cfg: Config{PresalesSuiteRegistrations: []PresalesSuiteRegistration{registration}}}
		res, err := resource.OpenReadOnly(t.Context(), srv.svc.boardBuiltinsResourceDir())
		if err != nil {
			t.Fatal(err)
		}
		defer res.Close()
		caller := cat.CallerForScope(store.Store, "", store.Team)
		if problem := unbacked.checkPresalesQuoteSuite(t.Context(), res, caller, delivery); problem == nil ||
			problem.Code != uiprotocol.CodeAccessDenied {
			t.Fatalf("外来公开套件没有账本仍须拒绝: %+v", problem)
		}
	})
	if err := config.SuiteBilling.RevokeHolding(t.Context(), config.WorkspaceID, registration.Release.SuiteKey, "suite-consent", "撤销外来套件持有"); err != nil {
		t.Fatal(err)
	}
	expectDenied(t, srv, uiprotocol.CodeAccessDenied)
}
