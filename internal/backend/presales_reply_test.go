package backend

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"teda/internal/builtins"
	"teda/internal/goalbook"
	"teda/internal/presales"
	"teda/internal/resource"
	"teda/internal/uiprotocol"
)

// TestPresalesReplyReadWebReadsOriginalAcrossRestartAndRevocation 用现有正式单店合成夹具验证：
// 1. 正常经 /web/api 重复读取同版原件，评分待答不阻断且返回原 draft；
// 2. 重启后只读原件成功，不创建启动回执锁、不改目标修订；
// 3. 撤权后拒绝且响应不含草稿正文。
func TestPresalesReplyReadWebReadsOriginalAcrossRestartAndRevocation(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 17, 3, 0, 0, 0, time.UTC)
	clock := newPresalesTestClock(now)
	ws, stateDir := t.TempDir(), t.TempDir()
	cfg := Config{
		Workspace: ws, WorkspaceID: "ws-reply-read", StateDir: stateDir,
		Presales: &PresalesConfig{Now: clock.Now}, SuiteBilling: newBillingForTest(t, stateDir),
	}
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
	installTestSuiteTrial(t, dispatch, team, presalesBillableEntry, builtins.SourceBuiltin)

	const commandID = "cmd-reply-read-1"
	start, err := srv.cli.GoalsStart(ctx, uiprotocol.GoalsStartArgs{
		CommandID: commandID, ExpectedBackendInstanceID: srv.svc.instanceID,
		Confirmed: true, TopicTitle: "客服答复读取", SuiteID: uiprotocol.SuiteCustomerServiceID,
		SuiteRevision: uiprotocol.SuiteCustomerServiceRev,
		Draft:         uiprotocol.GoalStartDraft{Title: "顾客想看通勤裙", Objective: "按预算推荐本店通勤裙"},
		Presales:      &uiprotocol.PresalesDemandArgs{BudgetText: "500", Currency: "CNY", Limit: 2, Occasion: "通勤"},
	})
	if err != nil || start.Presales == nil || start.Presales.Delivery == nil {
		t.Fatalf("客服业务未生成草稿: %+v, %v", start, err)
	}
	g, err := goalbook.ReadWorkspaceGoal(srv.svc.boardStateBaseDir(), cfg.WorkspaceID, start.GoalID)
	if err != nil || len(g.Deliveries) != 1 || g.PendingQuestion == nil || g.PendingQuestion.Kind != goalbook.QuestionScore {
		t.Fatalf("正式交付或待评分状态不符: goal=%+v err=%v", g, err)
	}
	d := g.Deliveries[0]
	args := uiprotocol.PresalesReplyReadArgs{
		ExpectedBackendInstanceID: srv.svc.instanceID, ExpectedWorkspaceID: cfg.WorkspaceID,
		GoalID: g.ID, GoalRevision: g.Revision, GoalSpecRevision: g.SpecRevision,
		DeliveryID: d.ID, DeliveryVersion: d.Version,
		SourceRevision: d.SourceRevision, SourceDigest: d.SourceDigest,
		CommandID: commandID,
	}
	checkReply := func(t *testing.T, s *presalesDualHTTPServer) {
		t.Helper()
		out, raw := callPresalesWebOK[uiprotocol.PresalesReplyReadOut](t, s, uiprotocol.FuncPresalesReplyRead, args)
		if out.WorkspaceID != cfg.WorkspaceID || out.CommandID != commandID || out.GoalID != g.ID ||
			out.GoalRevision != g.Revision || out.GoalSpecRevision != g.SpecRevision ||
			out.DeliveryID != d.ID || out.DeliveryVersion != d.Version ||
			out.SourceRevision != d.SourceRevision || out.SourceDigest != d.SourceDigest ||
			!out.ExpiresAt.Equal(spec.ExpiresAt) || out.Draft != d.Draft {
			t.Fatalf("答复原件读取结果不符: %s", raw)
		}
	}
	checkRejected := func(t *testing.T, s *presalesDualHTTPServer, in uiprotocol.PresalesReplyReadArgs) {
		t.Helper()
		status, errResp, raw := callPresalesWebErr(t, s, uiprotocol.FuncPresalesReplyRead, in)
		if status < http.StatusBadRequest || errResp.Error.Code == "" {
			t.Fatalf("失败响应应带 HTTP 状态与 ErrorResponse: status=%d body=%s", status, raw)
		}
		var body map[string]json.RawMessage
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Fatalf("解析失败响应失败: %v body=%s", err, raw)
		}
		if _, hasDraft := body["draft"]; hasDraft {
			t.Fatalf("失败响应不得包含 draft 字段: %s", raw)
		}
	}
	for range 2 {
		checkReply(t, srv)
	}
	wrongCommand := args
	wrongCommand.CommandID = "cmd-reply-not-original"
	checkRejected(t, srv, wrongCommand)

	lockPath := filepath.Join(stateDir, cfg.WorkspaceID, goalStartReceiptLockName)
	if err := os.Remove(lockPath); err != nil {
		t.Fatalf("移除启动回执锁以验证只读路径不重建: %v", err)
	}
	srv.svc.Close()
	srv2 := startPresalesDualServer(t, cfg)
	args.ExpectedBackendInstanceID = srv2.svc.instanceID
	args.CommandID = ""
	checkReply(t, srv2)
	after, err := goalbook.ReadWorkspaceGoal(srv2.svc.boardStateBaseDir(), cfg.WorkspaceID, start.GoalID)
	if err != nil || after.Revision != g.Revision || len(after.Deliveries) != len(g.Deliveries) || after.Deliveries[0].Status != d.Status {
		t.Fatalf("读取不得改写目标或交付: before=%+v after=%+v err=%v", g, after, err)
	}
	if _, err := os.Stat(lockPath); !os.IsNotExist(err) {
		t.Fatalf("只读原件路径不得重建回执锁: %v", err)
	}

	if _, err := cat.Service().RevokeAccess(ctx, resource.Caller{Role: resource.RoleAdmin}, resource.GrantRequest{
		WorkspaceID: cfg.WorkspaceID, Source: presales.StoreSource,
		PackageID: presales.StorePackageID(spec.Store), StoreID: spec.Store, TeamID: spec.Team,
	}); err != nil {
		t.Fatalf("撤权失败: %v", err)
	}
	checkRejected(t, srv2, args)
}
