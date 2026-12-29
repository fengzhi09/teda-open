package backend

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"teda/internal/builtins"
	"teda/internal/goalbook"
	"teda/internal/resource"
	"teda/internal/resourceapi"
	"teda/internal/runmodel"
	"teda/internal/suitebilling"
	"teda/internal/suitehost"
	"teda/internal/taskruntime"
	"teda/internal/uiprotocol"
)

func newBillingForTest(t *testing.T, stateDir string) *suitebilling.Store {
	t.Helper()
	store, err := suitebilling.OpenHost(t.Context(), stateDir, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func grantSuiteForTest(t *testing.T, svc *Service, key resource.SuiteKey) {
	t.Helper()
	workspace := svc.boardWorkspaceID()
	store := svc.cfg.SuiteBilling
	err := store.ConfigureFeature(t.Context(), suitebilling.FeatureGrant{
		Workspace: workspace, Feature: "builtin", Authorization: "feature-consent", PriceRevision: "feature-p1", Currency: "CNY",
	})
	if err != nil {
		t.Fatal(err)
	}
	err = store.ConfigureHolding(t.Context(), suitebilling.Holding{
		Workspace: workspace, Suite: key, Feature: "builtin", Authorization: "suite-consent", CallLimit: 1,
		Price: suitebilling.Price{Revision: "suite-p1", Currency: "CNY", CallMinor: 8},
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestPresalesFormalBillingWaitsForIndependentCheckAndReplays(t *testing.T) {
	now := time.Date(2026, 12, 14, 18, 0, 0, 0, time.UTC)
	wsDir, stateDir := t.TempDir(), t.TempDir()
	billing := newBillingForTest(t, stateDir)
	srv := startPresalesDualServer(t, Config{
		Workspace: wsDir, WorkspaceID: "ws-presales-billing", StateDir: stateDir, SuiteBilling: billing,
		Presales: &PresalesConfig{Now: func() time.Time { return now }},
	})
	publishT62Store(t, srv.svc, wsDir, filepath.Join(wsDir, "stores", "s1-v1"), t62CatalogS1Spring(now, 1), true)
	grantSuiteForTest(t, srv.svc, presalesBillableEntry.SuiteKey)
	feature := suitebilling.FeatureGrant{
		Workspace: srv.svc.boardWorkspaceID(), Feature: "builtin", Authorization: "feature-consent-original-private",
		PriceRevision: "feature-frozen", Currency: "USD", Minor: 17,
	}
	if err := billing.ConfigureFeature(t.Context(), feature); err != nil {
		t.Fatal(err)
	}
	cat := openBSPTestCatalog(t, srv.svc)
	dispatch := newSuiteDispatcherForTest(t, cat.Service(), stateDir)
	store := resource.Caller{Role: resource.RoleAdmin, WorkspaceID: srv.svc.boardWorkspaceID(), StoreID: "S1"}
	formal := installTestSuiteTrial(t, dispatch, store, presalesBillableEntry, builtins.SourceBuiltin)
	changeTestSuiteBinding(t, dispatch, store, presalesBillableEntry.Entry, resource.SuiteEnable, formal)
	team := store
	team.TeamID = "T1"
	trial := installTestSuiteTrial(t, dispatch, team, presalesBillableEntry, builtins.SourceBuiltin)
	args := uiprotocol.GoalsStartArgs{
		CommandID: "billable-presales", Confirmed: true, TopicTitle: "女装售前接待",
		Draft:   uiprotocol.GoalStartDraft{Title: "顾客选裙咨询", Objective: "顾客想看本店适合日常穿的连衣裙"},
		SuiteID: uiprotocol.SuiteCustomerServiceID, SuiteRevision: uiprotocol.SuiteCustomerServiceRev,
		Presales: &uiprotocol.PresalesDemandArgs{BudgetFen: t62Int64(30000), Limit: 2, Occasion: "通勤"},
	}
	var goalID string
	for attempt := range 2 {
		out, err := srv.cli.GoalsStart(t.Context(), args)
		if err != nil || out.Presales == nil || out.Presales.Status != uiprotocol.GoalsStartPresalesStatusDraft {
			t.Fatalf("正式售前未生成已复核草稿: %+v %v", out, err)
		}
		goalID = out.GoalID
		if attempt == 0 {
			changeTestSuiteBinding(t, dispatch, team, presalesBillableEntry.Entry, resource.SuiteStopTrial, "")
			h, err := billing.Terms(t.Context(), team.WorkspaceID, presalesBillableEntry.SuiteKey)
			if err != nil {
				t.Fatal(err)
			}
			h.Authorization, h.Price.Revision, h.Price.CallMinor = "approved-reprice", "p2", 88
			if err := billing.ConfigureHolding(t.Context(), h); err != nil {
				t.Fatal(err)
			}
			newFeature := feature
			newFeature.Authorization, newFeature.PriceRevision, newFeature.Currency, newFeature.Minor =
				"feature-consent-new-private", "feature-current", "EUR", 55
			if err := billing.ConfigureFeature(t.Context(), newFeature); err != nil {
				t.Fatal(err)
			}
		}
	}
	preview, err := billing.Preview(t.Context(), srv.svc.boardWorkspaceID())
	if err != nil || preview.HeldSuites != 1 || preview.Successful != 1 || len(preview.Calls) != 1 {
		t.Fatalf("账本应记录一套与一次独立核验成功的调用: %+v %v", preview, err)
	}
	call := preview.Calls[0]
	selection := call.Request.Selection
	if call.Evidence == "" || call.Request.Target != presalesBillableEntry || call.Price.CallMinor != 8 ||
		selection.Pin.InstallationID != trial || selection.Stage != "trial" || selection.Scope.StoreID != "S1" ||
		selection.Scope.TeamID != "T1" || selection.Execute.SHA256 == "" || selection.Verify.SHA256 == "" {
		t.Fatalf("账本未绑定原试行安装、正式店铺、执行依据、独立复核与原价格: %+v", call)
	}
	st, prob := srv.svc.openBoardStore()
	if prob != nil {
		t.Fatal(prob)
	}
	g, err := st.GetGoal(goalID)
	if err != nil || len(g.Runs) != 1 || len(g.Deliveries) != 1 ||
		g.Runs[0].SuiteTarget != selection || g.Deliveries[0].SuiteTarget != selection {
		t.Fatalf("运行、验收产物必须保留同一试行安装: %+v %v", g, err)
	}
	read := uiprotocol.SuiteBillingGetArgs{GoalID: goalID, InvocationID: call.Request.InvocationID}
	nativeOriginal := callOK[uiprotocol.SuiteBillingGetOut](t, srv.cli, uiprotocol.FuncSuiteBillingGet, read)
	if nativeOriginal.Status != string(suitebilling.Succeeded) || nativeOriginal.PriceRevision != "suite-p1" ||
		nativeOriginal.OriginalMinor != "8" || nativeOriginal.NetMinor != "8" || nativeOriginal.ReceiptID != call.ID {
		t.Fatalf("native billing view did not use original terms: %+v", nativeOriginal)
	}
	wantBasis := []uiprotocol.SuiteBillingBasisOut{
		{Kind: "feature_granted", Feature: "builtin", PriceRevision: "feature-frozen", Currency: "USD", Minor: "17"},
		{Kind: "holding_granted", Feature: "builtin", PriceRevision: "suite-p1", Currency: "CNY", Minor: "0"},
	}
	if len(nativeOriginal.Basis) != len(wantBasis) {
		t.Fatalf("native original basis = %+v", nativeOriginal.Basis)
	}
	for i, row := range nativeOriginal.Basis {
		when, err := time.Parse(time.RFC3339Nano, row.At)
		if err != nil || when.After(call.AdmittedAt) {
			t.Fatalf("historical basis timestamp %q is not from original admission: %v", row.At, err)
		}
		row.At = ""
		if row != wantBasis[i] {
			t.Fatalf("original basis[%d] = %+v, want %+v", i, row, wantBasis[i])
		}
	}
	if _, err := billing.ApplyAdjustment(t.Context(), suitebilling.AdjustmentPlan{
		Workspace: team.WorkspaceID, InvocationID: call.Request.InvocationID, ReceiptID: call.ID,
		CommandID: "billing-test-adjustment", PriceRevision: "suite-p1", Currency: "CNY",
		DeltaMinor: -3, Evidence: "dispute:reviewed", Reason: "演示更正",
	}, "test-operator"); err != nil {
		t.Fatal(err)
	}
	native := callOK[uiprotocol.SuiteBillingGetOut](t, srv.cli, uiprotocol.FuncSuiteBillingGet, read)
	code, raw := srv.callWebRaw(uiprotocol.FuncSuiteBillingGet, read)
	var web uiprotocol.SuiteBillingGetOut
	if err := json.Unmarshal(raw, &web); err != nil || code != http.StatusOK {
		t.Fatalf("web billing view returned %d: %s %v", code, raw, err)
	}
	native.Base, web.Base = uiprotocol.Base{}, uiprotocol.Base{}
	if !reflect.DeepEqual(native, web) || web.NetMinor != "5" || web.OriginalMinor != "8" ||
		web.Revision != 1 || len(web.Lines) != 3 || web.Lines[len(web.Lines)-1].Evidence != "dispute:reviewed" ||
		!reflect.DeepEqual(web.Basis, nativeOriginal.Basis) || strings.Contains(string(raw), call.Request.Authorization) ||
		strings.Contains(string(raw), call.FeatureGrant) || strings.Contains(string(raw), call.HoldingGrant) ||
		strings.Contains(string(raw), "test-operator") || strings.Contains(string(raw), "feature-current") {
		t.Fatalf("native/web booking mismatch or private projection: %+v %s", native, raw)
	}
	other := startPresalesDualServer(t, Config{
		Workspace: wsDir, WorkspaceID: "ws-other-billing", StateDir: stateDir, SuiteBilling: billing,
	})
	code, raw = other.callWebRaw(uiprotocol.FuncSuiteBillingGet, read)
	if code != http.StatusNotFound || strings.Contains(string(raw), call.ID) || strings.Contains(string(raw), "feature-frozen") {
		t.Fatalf("another workspace could view the original bill: %d %s", code, raw)
	}
	code, raw = srv.callWebRaw(uiprotocol.FuncSuiteBillingGet, uiprotocol.SuiteBillingGetArgs{
		GoalID: goalID, InvocationID: "unrelated-call",
	})
	if code != http.StatusNotFound || strings.Contains(string(raw), call.ID) || strings.Contains(string(raw), "feature-frozen") {
		t.Fatalf("an unrelated invocation could be selected: %d %s", code, raw)
	}
	board := getBoardOut(t, srv.cli)
	if board.Summary.SuccessfulCalls != 1 || board.Summary.SuiteUsageSource != "ledger_preview" {
		t.Fatalf("看板未使用账本预览: %+v", board.Summary)
	}
	h, err := billing.Terms(t.Context(), team.WorkspaceID, presalesBillableEntry.SuiteKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := billing.RevokeHolding(t.Context(), team.WorkspaceID, h.Suite, h.Authorization, "确认撤销原持有"); err != nil {
		t.Fatal(err)
	}
	h.Authorization = "new-holding-after-revoke"
	if err := billing.ConfigureHolding(t.Context(), h); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.cli.GoalsStart(t.Context(), args); err == nil || !strings.Contains(err.Error(), uiprotocol.CodeAccessDenied) {
		t.Fatalf("重新持有不应解锁旧业务草稿: %v", err)
	}
	if err := cat.Service().RevokeSuiteInstallation(t.Context(), team, trial); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.cli.GoalsStart(t.Context(), args); err == nil || !strings.Contains(err.Error(), uiprotocol.CodeAccessDenied) {
		t.Fatalf("撤销原安装后不应读取别的发布版: %v", err)
	}
	final, err := billing.Preview(t.Context(), team.WorkspaceID)
	if err != nil || final.Successful != 1 || len(final.Calls) != 1 || final.Calls[0].ID != call.ID {
		t.Fatalf("重放失败改变了原账单: %+v %v", final, err)
	}
	originalAfterRevocation := callOK[uiprotocol.SuiteBillingGetOut](t, srv.cli, uiprotocol.FuncSuiteBillingGet, read)
	if !reflect.DeepEqual(originalAfterRevocation.Basis, nativeOriginal.Basis) || originalAfterRevocation.NetMinor != "5" {
		t.Fatalf("撤销后不能把原单历史换成新的条款: %+v", originalAfterRevocation)
	}
	publishT62Store(t, srv.svc, wsDir, filepath.Join(wsDir, "stores", "s2-v1"), t62CatalogS2(now, 1), true)
	code, raw = srv.callWebRaw(uiprotocol.FuncSuiteBillingGet, read)
	if code != http.StatusNotFound || strings.Contains(string(raw), call.ID) || strings.Contains(string(raw), "feature-frozen") {
		t.Fatalf("同工作区的另一家店不应读取原账单依据: %d %s", code, raw)
	}
}

func TestCodingBillingCountsCheckpointResumeAsOneBusinessCall(t *testing.T) {
	ctx := t.Context()
	firstStarted := make(chan runmodel.RunID, 1)
	env := newCodingTaskEnv(t, func(ctx context.Context, spec runmodel.RunSpec, obs runmodel.Observer) error {
		if spec.Attempt == 1 {
			firstStarted <- spec.Run
			<-ctx.Done()
			return ctx.Err()
		}
		return writeFixedMain(ctx, spec, obs)
	})
	env.cfg.Tasks.CheckpointPause = true
	env.cfg.SuiteBilling = newBillingForTest(t, env.cfg.StateDir)
	b := env.start(t, env.rtDir)
	svc, cli := b.svc, b.cli
	grantSuiteForTest(t, svc, codingBillableEntry.SuiteKey)
	st, goal := createCodingBoardGoal(t, svc, "续跑核算", "修复库存校验")
	const submitID = "coding-resume-billing"
	sub := callOK[uiprotocol.TaskDetailOut](t, cli, uiprotocol.FuncTasksSubmit, uiprotocol.TasksSubmitArgs{
		ExpectedBackendInstanceID: svc.InstanceID(), CommandID: submitID,
		Goal: codingGoalText(goal), GoalMode: uiprotocol.TaskGoalHost, ProfileRef: "p-coding",
		WorkspaceRef: "ws-main", VerifierRef: "v-coding", BoardGoalID: goal.ID, BoardGoalRevision: goal.Revision,
	})
	approve := func(command string) string {
		t.Helper()
		waiting := waitCodingTaskState(t, cli, sub.TaskID, func(out uiprotocol.TaskDetailOut) bool { return len(out.Pending) > 0 })
		p := waiting.Pending[0]
		callOK[uiprotocol.TaskDetailOut](t, cli, uiprotocol.FuncTasksRespond, uiprotocol.TasksRespondArgs{
			ExpectedBackendInstanceID: svc.InstanceID(), CommandID: command, TaskID: sub.TaskID, ExpectedRevision: waiting.Revision,
			Run: p.Run, GrantEpoch: p.GrantEpoch, PermissionRef: p.PermissionRef, OptionID: uiprotocol.TaskPermissionAllowOnce,
		})
		return p.Run
	}
	firstRun := approve("billing-approve-first")
	select {
	case executorRun := <-firstStarted:
		if string(executorRun) != firstRun {
			t.Fatalf("execution run %q does not match approval %q", executorRun, firstRun)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("first coding execution did not start")
	}

	running := callOK[uiprotocol.TaskDetailOut](t, cli, uiprotocol.FuncTasksGet, uiprotocol.TasksGetArgs{TaskID: sub.TaskID})
	callOK[uiprotocol.TaskDetailOut](t, cli, uiprotocol.FuncTasksPause, uiprotocol.TasksPauseArgs{
		ExpectedBackendInstanceID: svc.InstanceID(), CommandID: "billing-pause", TaskID: sub.TaskID, ExpectedRevision: running.Revision,
	})
	paused := waitCodingTaskState(t, cli, sub.TaskID, func(out uiprotocol.TaskDetailOut) bool { return out.Stage == string(taskruntime.StagePaused) })
	if paused.Checkpoint == nil {
		t.Fatal("pause did not produce a checkpoint")
	}
	before, err := env.cfg.SuiteBilling.Preview(ctx, svc.boardWorkspaceID())
	if err != nil || before.Reserved != 1 || before.Successful != 0 || len(before.Calls) != 1 {
		t.Fatalf("paused first run must only reserve the business call: %+v %v", before, err)
	}
	resumed := callOK[uiprotocol.TaskDetailOut](t, cli, uiprotocol.FuncTasksResume, uiprotocol.TasksResumeArgs{
		ExpectedBackendInstanceID: svc.InstanceID(), CommandID: "billing-resume", TaskID: sub.TaskID, ExpectedRevision: paused.Revision,
	})
	if resumed.Attempts != 2 || len(resumed.Runs) == 0 || resumed.Runs[0].Run == firstRun || resumed.Runs[0].FromCheckpoint == "" {
		t.Fatalf("resume did not start a distinct run from the checkpoint: %+v", resumed)
	}
	secondRun := approve("billing-approve-resumed")
	if secondRun == firstRun || secondRun != resumed.Runs[0].Run {
		t.Fatalf("second approval run = %q, resumed = %q, first = %q", secondRun, resumed.Runs[0].Run, firstRun)
	}
	waitCodingTaskState(t, cli, sub.TaskID, func(out uiprotocol.TaskDetailOut) bool { return out.Stage == string(taskruntime.StageSucceeded) })
	for range 2 {
		if board := getBoardOut(t, cli); board.Summary.SuccessfulCalls != 1 {
			t.Fatalf("board shows %d metered business calls", board.Summary.SuccessfulCalls)
		}
	}
	after, err := env.cfg.SuiteBilling.Preview(ctx, svc.boardWorkspaceID())
	if err != nil || after.Successful != 1 || after.Reserved != 0 || len(after.Calls) != 1 ||
		after.Calls[0].ID != before.Calls[0].ID || after.Calls[0].Request.InvocationID != "coding:"+submitID {
		t.Fatalf("two runs must settle the original reservation once: %+v %v", after, err)
	}
	codingBill := callOK[uiprotocol.SuiteBillingGetOut](t, cli, uiprotocol.FuncSuiteBillingGet, uiprotocol.SuiteBillingGetArgs{
		GoalID: goal.ID, InvocationID: "coding:" + submitID,
	})
	if codingBill.NetMinor != "8" || codingBill.ReceiptID != after.Calls[0].ID || len(codingBill.Basis) != 2 ||
		codingBill.Basis[0].PriceRevision != "feature-p1" || codingBill.Basis[1].PriceRevision != "suite-p1" {
		t.Fatalf("coding billing view = %+v", codingBill)
	}
	var successfulLines int
	for _, line := range after.Lines {
		if line.Kind == string(suitebilling.Succeeded) {
			successfulLines++
		}
	}
	settled, err := st.GetGoal(goal.ID)
	if err != nil || successfulLines != 1 || len(settled.Deliveries) != 1 ||
		settled.Deliveries[0].InvocationID != after.Calls[0].Request.InvocationID {
		t.Fatalf("accepted delivery must retain the business ID: %+v %v", settled.Deliveries, err)
	}
}

func TestDefaultBillingTargetsMatchPublishedBuiltinEntries(t *testing.T) {
	ctx := t.Context()
	cat, err := builtins.Open(ctx, t.TempDir(), "workspace")
	if err != nil {
		t.Fatal(err)
	}
	defer cat.Close()
	for _, target := range []resource.SuiteVersionRef{codingBillableEntry, presalesBillableEntry} {
		detail, err := cat.Service().InspectSuite(ctx, cat.Caller(), resource.SuiteInspectRequest{Version: target, Source: builtins.SourceBuiltin})
		if err != nil || detail.Version != target {
			t.Fatalf("billing entry must be present in the BSP catalog: wanted %+v, got %+v %v", target, detail, err)
		}
	}
}

func openBSPTestCatalog(t *testing.T, svc *Service) *builtins.Catalog {
	t.Helper()
	cat, err := builtins.Open(t.Context(), svc.boardBuiltinsResourceDir(), svc.boardWorkspaceID())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cat.Close() })
	return cat
}

func newSuiteDispatcherForTest(t *testing.T, svc *resource.Service, stateDir string) *resourceapi.Dispatcher {
	t.Helper()
	t.Setenv(suitebilling.HostDirEnv, stateDir)
	dispatch, err := resourceapi.NewDispatcher(resourceapi.Config{
		Resources: svc, SuiteEntitlement: suitehost.EntitlementCheck(), SuiteTerms: suitehost.TermsLookup(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return dispatch
}

func suiteAdminForTest(caller resource.Caller) resourceapi.Binding {
	return resourceapi.Binding{SubjectID: "test-suite-admin", Caller: caller, AllowAdmin: true}
}

func requireSuiteAdminProblem(t *testing.T, err error, code string) {
	t.Helper()
	if err == nil || resourceapi.MapError(err).Code != code {
		t.Fatalf("套件管理操作应返回 %s，实际 %v", code, err)
	}
}

func installTestSuiteTrial(t *testing.T, dispatch *resourceapi.Dispatcher, caller resource.Caller, version resource.SuiteVersionRef, source string) string {
	t.Helper()
	ctx := t.Context()
	admin := suiteAdminForTest(caller)
	install := resourceapi.SuiteInstallInput{SuiteInspectInput: resourceapi.SuiteInspectInput{Version: version, Source: source}}
	preview, err := dispatch.PreflightSuite(ctx, admin, install)
	if err != nil {
		t.Fatal(err)
	}
	id := applyTestSuiteInstall(t, dispatch, admin, install, preview)
	changeTestSuiteBinding(t, dispatch, caller, version.Entry, resource.SuiteTrial, id)
	return id
}

func applyTestSuiteInstall(t *testing.T, dispatch *resourceapi.Dispatcher, admin resourceapi.Binding, install resourceapi.SuiteInstallInput, preview *resource.SuiteInstallPreview) string {
	t.Helper()
	ctx := t.Context()
	if len(preview.Change.Reasons) > 0 {
		_, err := dispatch.InstallSuite(ctx, admin, install)
		requireSuiteAdminProblem(t, err, "ConfirmationRequired")
	}
	install.Confirmation = preview.Confirmation
	installation, err := dispatch.InstallSuite(ctx, admin, install)
	if err != nil {
		t.Fatal(err)
	}
	return installation.ID
}

func changeTestSuiteBinding(t *testing.T, dispatch *resourceapi.Dispatcher, caller resource.Caller, entry string, action resource.SuiteBindingAction, id string) {
	t.Helper()
	ctx := t.Context()
	admin := suiteAdminForTest(caller)
	state, err := dispatch.SuiteBinding(ctx, admin, resourceapi.SuiteResolveInput{Capability: entry})
	if err != nil {
		t.Fatal(err)
	}
	request := resourceapi.SuiteBindInput{
		Capability: entry, InstallationID: id, Action: action,
		ExpectedRevision: state.Revision, ExpectedParentRevision: state.ParentRevision,
	}
	if action == resource.SuiteTrial {
		request.TrialUntil = time.Now().Add(time.Hour)
	}
	preview, err := dispatch.PreflightSuiteBind(ctx, admin, request)
	if err != nil {
		t.Fatal(err)
	}
	if len(preview.Change.Reasons) > 0 {
		_, err := dispatch.BindSuite(ctx, admin, request)
		requireSuiteAdminProblem(t, err, "ConfirmationRequired")
	}
	request.Confirmation = preview.Confirmation
	if _, err := dispatch.BindSuite(ctx, admin, request); err != nil {
		t.Fatal(err)
	}
}

func TestUnregisteredPresalesTrialNeverExecutesFormalFallback(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 12, 14, 18, 0, 0, 0, time.UTC)
	wsDir, stateDir := t.TempDir(), t.TempDir()
	billing := newBillingForTest(t, stateDir)
	srv := startPresalesDualServer(t, Config{
		Workspace: wsDir, WorkspaceID: "ws-provider-bound", StateDir: stateDir, SuiteBilling: billing,
		Presales: &PresalesConfig{Now: func() time.Time { return now }},
	})
	publishT62Store(t, srv.svc, wsDir, filepath.Join(wsDir, "stores", "s1-v1"), t62CatalogS1Spring(now, 1), true)
	grantSuiteForTest(t, srv.svc, presalesBillableEntry.SuiteKey)
	cat := openBSPTestCatalog(t, srv.svc)
	dispatch := newSuiteDispatcherForTest(t, cat.Service(), stateDir)
	store := resource.Caller{Role: resource.RoleAdmin, WorkspaceID: srv.svc.boardWorkspaceID(), StoreID: "S1"}
	formal := installTestSuiteTrial(t, dispatch, store, presalesBillableEntry, builtins.SourceBuiltin)
	changeTestSuiteBinding(t, dispatch, store, presalesBillableEntry.Entry, resource.SuiteEnable, formal)
	team := store
	team.TeamID = "T1"
	external := presalesBillableEntry
	external.PublisherID = "alternate"
	external.Revision = 1
	pkg := fstest.MapFS{
		"resource.yaml": &fstest.MapFile{Data: []byte("id: alternate.presales\nrevision: 1\ntitle: Alternate presales\nsuites: [suite.yaml]\n")},
		"suite.yaml": &fstest.MapFile{Data: []byte(`publisher: alternate
suite_id: customer-service
suite_revision: "1"
entry: presales.recommend_draft
requires:
  - kind: profession
    source: builtin
    package: teda.customer-service
    revision: 2
    entry: document
`)},
	}
	if _, err := cat.Service().ImportFromFS(ctx, team, resource.ImportRequest{
		Source: "alternate", PublisherID: "alternate", SuiteAccess: resource.SuiteAccessPublic,
	}, pkg, "."); err != nil {
		t.Fatal(err)
	}
	if _, err := cat.Service().GrantAccess(ctx, team, resource.GrantRequest{
		WorkspaceID: team.WorkspaceID, Source: "alternate", PackageID: "alternate.presales",
	}); err != nil {
		t.Fatal(err)
	}
	installTestSuiteTrial(t, dispatch, team, external, "alternate")
	_, err := srv.cli.GoalsStart(ctx, uiprotocol.GoalsStartArgs{
		CommandID: "unregistered-trial", Confirmed: true, TopicTitle: "女装售前",
		Draft:   uiprotocol.GoalStartDraft{Title: "顾客选裙咨询", Objective: "本店通勤连衣裙推荐"},
		SuiteID: uiprotocol.SuiteCustomerServiceID, SuiteRevision: uiprotocol.SuiteCustomerServiceRev,
		Presales: &uiprotocol.PresalesDemandArgs{BudgetFen: t62Int64(30000), Limit: 2, Occasion: "通勤"},
	})
	if err == nil || !strings.Contains(err.Error(), uiprotocol.CodeCapabilityUnavailable) {
		t.Fatalf("试行套件无登记应阻断，实际 %v", err)
	}
	view, err := billing.Preview(ctx, team.WorkspaceID)
	if err != nil || len(view.Calls) != 0 || view.Successful != 0 {
		t.Fatalf("未登记供应商的试行导致默认版本计费: %+v %v", view, err)
	}
}

func TestMissingBillingReceiptAllowsHistoricalCodingReplayOnly(t *testing.T) {
	ctx := t.Context()
	env := newCodingTaskEnv(t, writeFixedMain)
	legacy := env.start(t, env.rtDir)
	_, goal := createCodingBoardGoal(t, legacy.svc, "旧任务审计", "修复库存校验")
	args := uiprotocol.TasksSubmitArgs{
		ExpectedBackendInstanceID: legacy.svc.InstanceID(), CommandID: "legacy-unmetered-coding",
		Goal: codingGoalText(goal), GoalMode: uiprotocol.TaskGoalHost, ProfileRef: "p-coding",
		WorkspaceRef: "ws-main", VerifierRef: "v-coding", BoardGoalID: goal.ID, BoardGoalRevision: goal.Revision,
	}
	sub := callOK[uiprotocol.TaskDetailOut](t, legacy.cli, uiprotocol.FuncTasksSubmit, args)
	waiting := waitCodingTaskState(t, legacy.cli, sub.TaskID, func(out uiprotocol.TaskDetailOut) bool { return len(out.Pending) > 0 })
	p := waiting.Pending[0]
	callOK[uiprotocol.TaskDetailOut](t, legacy.cli, uiprotocol.FuncTasksRespond, uiprotocol.TasksRespondArgs{
		ExpectedBackendInstanceID: legacy.svc.InstanceID(), CommandID: "legacy-authorized", TaskID: sub.TaskID, ExpectedRevision: waiting.Revision,
		Run: p.Run, GrantEpoch: p.GrantEpoch, PermissionRef: p.PermissionRef, OptionID: uiprotocol.TaskPermissionAllowOnce,
	})
	waitCodingTaskState(t, legacy.cli, sub.TaskID, func(out uiprotocol.TaskDetailOut) bool { return out.Stage == string(taskruntime.StageSucceeded) })
	legacy.stop()

	env.cfg.SuiteBilling = newBillingForTest(t, env.cfg.StateDir)
	live := env.start(t, env.rtDir)
	grantSuiteForTest(t, live.svc, codingBillableEntry.SuiteKey)
	args.ExpectedBackendInstanceID = live.svc.InstanceID()
	history := callOK[uiprotocol.TaskDetailOut](t, live.cli, uiprotocol.FuncTasksSubmit, args)
	if history.TaskID != sub.TaskID || history.Attempts != 1 || history.Stage != string(taskruntime.StageSucceeded) {
		t.Fatalf("旧回执应仅返回原任务: %+v", history)
	}
	var unexpected uiprotocol.TaskDetailOut
	err := live.cli.Call(ctx, uiprotocol.FuncTasksRetry, uiprotocol.TasksRetryArgs{
		ExpectedBackendInstanceID: live.svc.InstanceID(), CommandID: "retry-legacy-unmetered",
		TaskID: history.TaskID, ExpectedRevision: history.Revision,
	}, &unexpected)
	if err == nil || !strings.Contains(err.Error(), uiprotocol.CodeConflict) {
		t.Fatalf("未被账本受理的旧任务不应重新派发: %+v %v", unexpected, err)
	}

	st, prob := live.svc.openBoardStore()
	if prob != nil {
		t.Fatal(prob)
	}
	latest, err := st.GetGoal(goal.ID)
	if err != nil {
		t.Fatal(err)
	}
	args.CommandID, args.BoardGoalRevision = "link-without-runtime-command", latest.Revision
	if _, _, err := st.LinkTask(goalbook.LinkTaskInput{
		CommandMeta: goalbook.CommandMeta{CommandID: "coding-link:" + args.CommandID, ExpectedRevision: latest.Revision},
		GoalID:      goal.ID, TaskID: sub.TaskID, InvocationID: "coding:legacy-unmetered-coding", Agent: "codex",
	}); err != nil {
		t.Fatal(err)
	}
	if err := live.cli.Call(ctx, uiprotocol.FuncTasksSubmit, args, &unexpected); err == nil || !strings.Contains(err.Error(), uiprotocol.CodeConflict) {
		t.Fatalf("只有目标关联收据而无运行时提交收据时应拒绝执行: %+v %v", unexpected, err)
	}
	view, err := env.cfg.SuiteBilling.Preview(ctx, live.svc.boardWorkspaceID())
	if err != nil || len(view.Calls) != 0 || view.Successful != 0 {
		t.Fatalf("查看旧任务或拒绝重跑都不能新造账单: %+v %v", view, err)
	}
	if execs, _ := env.exec.counts(); execs != 1 {
		t.Fatalf("历史重放不能再次执行，执行次数为 %d", execs)
	}
}

func TestCodingCancellationReleasesOriginalBillingReservation(t *testing.T) {
	env := newCodingTaskEnv(t, func(context.Context, runmodel.RunSpec, runmodel.Observer) error {
		return errors.New("the executor must not be needed to cancel an unapproved task")
	})
	env.cfg.SuiteBilling = newBillingForTest(t, env.cfg.StateDir)
	b := env.start(t, env.rtDir)
	grantSuiteForTest(t, b.svc, codingBillableEntry.SuiteKey)
	submission := func(command string) uiprotocol.TasksSubmitArgs {
		_, g := createCodingBoardGoal(t, b.svc, command, "修复库存校验")
		return uiprotocol.TasksSubmitArgs{
			ExpectedBackendInstanceID: b.svc.InstanceID(), CommandID: command,
			Goal: codingGoalText(g), GoalMode: uiprotocol.TaskGoalHost, ProfileRef: "p-coding",
			WorkspaceRef: "ws-main", VerifierRef: "v-coding", BoardGoalID: g.ID, BoardGoalRevision: g.Revision,
		}
	}
	bad := submission("cancel-billing-first")
	bad.DeadlineSeconds = -1
	if err := callErr(t, b.cli, uiprotocol.FuncTasksSubmit, bad); err.Code != uiprotocol.CodeInvalidArgument {
		t.Fatalf("invalid deadline should be rejected locally, got %+v", err)
	}
	preview, err := env.cfg.SuiteBilling.Preview(t.Context(), b.svc.boardWorkspaceID())
	if err != nil || len(preview.Calls) != 0 {
		t.Fatalf("local validation occupied a call: %+v %v", preview, err)
	}
	bad.DeadlineSeconds = 0
	first := callOK[uiprotocol.TaskDetailOut](t, b.cli, uiprotocol.FuncTasksSubmit, bad)
	waiting := waitCodingTaskState(t, b.cli, first.TaskID, func(out uiprotocol.TaskDetailOut) bool { return len(out.Pending) > 0 })
	cancel := uiprotocol.TasksCancelArgs{
		ExpectedBackendInstanceID: b.svc.InstanceID(), CommandID: "cancel-billing", TaskID: first.TaskID, ExpectedRevision: waiting.Revision,
	}
	for range 2 {
		callOK[uiprotocol.TaskDetailOut](t, b.cli, uiprotocol.FuncTasksCancel, cancel)
	}
	waitCodingTaskState(t, b.cli, first.TaskID, func(out uiprotocol.TaskDetailOut) bool {
		return out.Stage == string(taskruntime.StageCanceled)
	})
	detail, err := env.cfg.SuiteBilling.CallDetail(t.Context(), b.svc.boardWorkspaceID(), "coding:cancel-billing-first")
	if err != nil || detail.Original.Status != suitebilling.Canceled || detail.NetMinor != 0 || len(detail.Lines) != 2 {
		t.Fatalf("canceled ledger detail = %+v %v", detail, err)
	}
	callOK[uiprotocol.TaskDetailOut](t, b.cli, uiprotocol.FuncTasksSubmit, submission("cancel-billing-second"))
}

func TestCodingContinuationWithMissingReservationIsNotRetryable(t *testing.T) {
	ctx := t.Context()
	state := t.TempDir()
	ledger := newBillingForTest(t, state)
	svc := &Service{cfg: Config{WorkspaceID: "workspace", SuiteBilling: ledger}}
	grantSuiteForTest(t, svc, codingBillableEntry.SuiteKey)
	req := suitebilling.Request{InvocationID: "original", Target: codingBillableEntry,
		Authorization: "test-authorization", InputDigest: suitebilling.Digest([]byte("test-input"))}
	if _, created, err := svc.admitSuiteCall(ctx, req); err != nil || !created {
		t.Fatalf("initial admit = %v %v", created, err)
	}
	if p := svc.checkCodingCallContinuation(ctx, req.InvocationID); p != nil {
		t.Fatalf("continuation with proof = %+v", p)
	}

	dir, err := suitebilling.HostDirectory(state)
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(dir, "ledger.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	extra := req
	extra.InvocationID = "extra"
	for _, kind := range []string{"reserved", "holding_granted"} {
		if _, err := db.ExecContext(ctx, "DELETE FROM suite_billing_history WHERE workspace = ? AND kind = ?", svc.boardWorkspaceID(), kind); err != nil {
			t.Fatal(err)
		}
		if p := svc.checkCodingCallContinuation(ctx, req.InvocationID); p == nil || p.Code != uiprotocol.CodeAccessDenied || p.Retryable {
			t.Fatalf("continuation without %s proof = %+v", kind, p)
		}
		expected := uiprotocol.CodeBudgetExceeded
		if kind == "holding_granted" {
			expected = uiprotocol.CodeAccessDenied
		}
		_, created, err := svc.admitSuiteCall(ctx, extra)
		if p := suiteBillingProblem(err); created || p.Code != expected || p.Retryable {
			t.Fatalf("admission without %s proof = %v %+v, want %s", kind, created, p, expected)
		}
	}
}
