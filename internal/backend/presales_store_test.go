package backend

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"teda/internal/builtins"
	"teda/internal/presales"
	"teda/internal/resource"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

const presalesStoreTestToken = "presales-tok-123456"

type presalesTestClock struct {
	mu  sync.Mutex
	now time.Time
}

func newPresalesTestClock(start time.Time) *presalesTestClock {
	return &presalesTestClock{now: start.UTC()}
}

func (c *presalesTestClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *presalesTestClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// enablePresalesDemoForTest 显式为既有演示回归测试开启演示模式（生产默认关闭，绝不自动回退演示）。
func enablePresalesDemoForTest(t *testing.T, svc *Service) {
	t.Helper()
	if _, prob := svc.updatePresalesState(func(st *presalesStateFile) *uiprotocol.Problem {
		st.Mode = uiprotocol.PresalesModeDemo
		st.ActiveStore = ""
		st.ActiveTeam = ""
		st.UpdatedAt = svc.presalesNow().UTC()
		return nil
	}); prob != nil {
		t.Fatalf("enablePresalesDemoForTest: %+v", prob)
	}
}

type presalesDualHTTPServer struct {
	t      *testing.T
	svc    *Service
	cli    *uiclient.Client
	addr   string
	origin string
	http   *http.Client
	cookie string
	csrf   string
	token  string
}

func startPresalesDualServer(t *testing.T, cfg Config) *presalesDualHTTPServer {
	t.Helper()
	if cfg.Token == "" {
		cfg.Token = presalesStoreTestToken
	}
	if cfg.BudgetSettingsPath == "" {
		cfg.BudgetSettingsPath = filepath.Join(t.TempDir(), "budget.json")
	}
	svc, err := New(cfg)
	if err != nil {
		t.Fatalf("backend.New: %v", err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		svc.Close()
		t.Fatalf("net.Listen: %v", err)
	}
	addr := ln.Addr().String()
	srv := &http.Server{Handler: svc.Handler(HandlerOptions{Address: addr})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		svc.Close()
	})

	cli, err := uiclient.New(uiclient.Config{
		URL:        "http://" + addr,
		Token:      cfg.Token,
		InstanceID: svc.InstanceID(),
	})
	if err != nil {
		t.Fatalf("uiclient.New: %v", err)
	}
	out := &presalesDualHTTPServer{
		t:      t,
		svc:    svc,
		cli:    cli,
		addr:   addr,
		origin: "http://" + addr,
		http:   &http.Client{Timeout: 10 * time.Second},
		token:  cfg.Token,
	}
	out.pairWeb()
	return out
}

func (s *presalesDualHTTPServer) pairWeb() {
	s.t.Helper()
	_, err := s.cli.OpenWeb(context.Background())
	if err != nil {
		s.t.Fatalf("OpenWeb: %v", err)
	}
	req, err := http.NewRequest(http.MethodPost, s.origin+"/web/session", strings.NewReader("{}"))
	if err != nil {
		s.t.Fatalf("new pair req: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", s.origin)
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	resp, err := s.http.Do(req)
	if err != nil {
		s.t.Fatalf("pair web: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		s.t.Fatalf("pair web status=%d body=%s", resp.StatusCode, raw)
	}
	var session WebSessionOut
	if err := json.Unmarshal(raw, &session); err != nil {
		s.t.Fatalf("unmarshal web session: %v", err)
	}
	for _, c := range resp.Cookies() {
		if strings.HasPrefix(c.Name, webCookiePrefix) {
			s.cookie = c.Name + "=" + c.Value
			break
		}
	}
	if s.cookie == "" || session.CSRF == "" {
		s.t.Fatalf("pair web missing cookie or csrf")
	}
	s.csrf = session.CSRF
}

func (s *presalesDualHTTPServer) callWebRaw(funcName string, funcArgs any) (int, []byte) {
	s.t.Helper()
	rawArgs, err := json.Marshal(funcArgs)
	if err != nil {
		s.t.Fatalf("marshal web func_args: %v", err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(rawArgs, &fields); err != nil {
		s.t.Fatalf("unmarshal web fields: %v", err)
	}
	if fields == nil {
		fields = map[string]json.RawMessage{}
	}
	fields["api_version"] = json.RawMessage(`"` + uiprotocol.APIVersion + `"`)
	fields["request_id"], _ = json.Marshal("web-" + randomHex(6))
	mergedArgs, _ := json.Marshal(fields)
	payload, _ := json.Marshal(map[string]any{
		"func_name": funcName,
		"func_args": json.RawMessage(mergedArgs),
	})
	req, err := http.NewRequest(http.MethodPost, s.origin+"/web/api", bytes.NewReader(payload))
	if err != nil {
		s.t.Fatalf("new web api req: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", s.origin)
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.Header.Set("Cookie", s.cookie)
	req.Header.Set(WebCSRFHeader, s.csrf)
	req.Header.Set(uiprotocol.UIRevisionHeader, uiprotocol.UIRevisionCurrent)
	resp, err := s.http.Do(req)
	if err != nil {
		s.t.Fatalf("do web api %s: %v", funcName, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, raw
}

func callPresalesWebOK[Out any](t *testing.T, s *presalesDualHTTPServer, funcName string, funcArgs any) (Out, []byte) {
	t.Helper()
	status, raw := s.callWebRaw(funcName, funcArgs)
	if status != http.StatusOK {
		t.Fatalf("web %s status=%d body=%s", funcName, status, raw)
	}
	var out Out
	if err := uiprotocol.DecodeStrict(raw, &out); err != nil {
		t.Fatalf("DecodeStrict web %s: %v body=%s", funcName, err, raw)
	}
	return out, raw
}

func callPresalesWebErr(t *testing.T, s *presalesDualHTTPServer, funcName string, funcArgs any) (int, uiprotocol.ErrorResponse, []byte) {
	t.Helper()
	status, raw := s.callWebRaw(funcName, funcArgs)
	if status == http.StatusOK {
		t.Fatalf("web %s expected error, got 200 body=%s", funcName, raw)
	}
	var errResp uiprotocol.ErrorResponse
	if err := uiprotocol.DecodeStrict(raw, &errResp); err != nil {
		t.Fatalf("DecodeStrict web err %s: %v body=%s", funcName, err, raw)
	}
	return status, errResp, raw
}

func writePresalesStoreFixture(
	t *testing.T,
	dir, store, team, brand string,
	rev int,
	productName string,
	priceFen int64,
	stock int,
	collectedAt, expiresAt time.Time,
) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	catalog := map[string]any{
		"schema":       presales.StoreSchema,
		"store":        store,
		"revision":     rev,
		"source":       fmt.Sprintf("pos-%s-v%d", store, rev),
		"collected_at": collectedAt.UTC().Format(time.RFC3339),
		"expires_at":   expiresAt.UTC().Format(time.RFC3339),
		"currency":     "CNY",
		"team":         team,
		"brands":       []string{brand},
		"guides": []map[string]any{
			{"id": "G1", "brand": brand, "revision": fmt.Sprintf("%d", rev), "section": "G1"},
		},
		"products": []map[string]any{
			{
				"receipt":      fmt.Sprintf("%s-R%d-01", store, rev),
				"store":        store,
				"sku":          store + "-W01",
				"name":         productName,
				"brand":        brand,
				"guide":        "G1",
				"tags":         []string{"纯色", "通勤"},
				"on_sale":      true,
				"currency":     "CNY",
				"price_fen":    priceFen,
				"stock":        stock,
				"source":       fmt.Sprintf("pos-%s-v%d", store, rev),
				"collected_at": collectedAt.UTC().Format(time.RFC3339),
			},
		},
	}
	raw, err := json.MarshalIndent(catalog, "", "  ")
	if err != nil {
		t.Fatalf("marshal store.json: %v", err)
	}
	files := map[string][]byte{
		"store.json":   raw,
		"team-rule.md": []byte("# 团队话术\n\n仅推荐本店在售有货款，严格遵守预算上限，绝不凑数。\n"),
		"guides.md":    []byte("# 品牌指南\n\n## G1\n" + productName + "适合日常通勤搭配浅色上衣。\n"),
		"evidence.md":  []byte(fmt.Sprintf("# 采集说明\n\n店铺 %s 团队 %s 修订 %d。\n", store, team, rev)),
	}
	for name, b := range files {
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
}

// TestPresalesStoreDroppedReceiptRecoveryOnInterruptedWrite 覆盖底层写入完成后、落盘确认回执前中断的丢回执复核：
// 即使原源目录已被删除且后台已重启，凭原 command_id 仍能精准收口返回 Replayed=true，换参数报 Conflict。
func TestPresalesStoreDroppedReceiptRecoveryOnInterruptedWrite(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 16, 0, 0, 0, time.UTC)
	clk := newPresalesTestClock(now)

	wsDir := t.TempDir()
	stateDir := t.TempDir()
	srcDir := filepath.Join(wsDir, "stores", "drop-a")
	writePresalesStoreFixture(t, srcDir, "A", "T1", "素雅甲", 1, "丢回执复核裙", 27900, 3, now.Add(-5*time.Minute), now.Add(2*time.Hour))

	makeCfg := func() Config {
		return Config{
			Workspace:   wsDir,
			WorkspaceID: "ws-drop-receipt",
			StateDir:    stateDir,
			Presales:    &PresalesConfig{Now: clk.Now},
		}
	}
	const (
		wsID = "ws-drop-receipt"
		subj = "local-user:ws-drop-receipt"
	)

	srv1 := startPresalesDualServer(t, makeCfg())
	pf, err := srv1.cli.PresalesPreflight(ctx, uiprotocol.PresalesPreflightArgs{
		ExpectedWorkspaceID: wsID, ExpectedSubject: subj, RootRef: "workspace", SubDir: "stores/drop-a",
		Store: "A", Team: "T1", Brands: []string{"素雅甲"},
	})
	if err != nil {
		t.Fatalf("preflight: %v", err)
	}

	// 1. 发布在底层入库成功后、写回本地完成回执前注入中断。
	setTestPresalesWriteHook(&presalesWriteTestHook{
		afterPublishBeforeReceipt: func(cmdID, store, team string, rev int) error {
			return errors.New("synthetic drop after publish")
		},
	})
	t.Cleanup(func() { setTestPresalesWriteHook(nil) })

	pubArgs := uiprotocol.PresalesPublishArgs{
		CommandID: "cmd-drop-pub-1", ExpectedWorkspaceID: wsID, ExpectedSubject: subj, Confirmed: true,
		RootRef: "workspace", SubDir: "stores/drop-a", Store: "A", Team: "T1", Brands: []string{"素雅甲"},
		Revision: 1, SourceDigest: pf.Preflight.SourceDigest, PreflightDigest: pf.Preflight.PreflightDigest,
	}
	if _, err := srv1.cli.PresalesPublish(ctx, pubArgs); err == nil {
		t.Fatalf("注入中断后首次发布应返回错误")
	}

	// 模拟原源目录已删除 + 后台重启，再持同一 command_id 复核：必须精准收口且 Replayed=true！
	setTestPresalesWriteHook(nil)
	if err := os.RemoveAll(srcDir); err != nil {
		t.Fatalf("remove srcDir: %v", err)
	}
	srv2 := startPresalesDualServer(t, makeCfg())
	recoveredPub, err := srv2.cli.PresalesPublish(ctx, pubArgs)
	if err != nil || !recoveredPub.Replayed || recoveredPub.Version.Revision != 1 || recoveredPub.Version.SourceDigest != pf.Preflight.SourceDigest {
		t.Fatalf("发布丢回执重启复核失败: out=%+v err=%v", recoveredPub, err)
	}
	cur, err := srv2.cli.PresalesCurrent(ctx, uiprotocol.PresalesCurrentArgs{})
	if err != nil || cur.Version.Revision != 1 {
		t.Fatalf("复核后应激活生效版本 A v1: out=%+v err=%v", cur, err)
	}

	// 2. 撤权在底层撤权成功后、写回本地完成回执前注入中断，重启后同 command_id 复核精准收口！
	setTestPresalesWriteHook(&presalesWriteTestHook{
		afterRevokeBeforeReceipt: func(cmdID, store, team string, rev int) error {
			return errors.New("synthetic drop after revoke")
		},
	})
	revArgs := uiprotocol.PresalesRevokeArgs{
		CommandID: "cmd-drop-rev-1", ExpectedWorkspaceID: wsID, ExpectedSubject: subj, Confirmed: true,
		Store: "A", Team: "T1", ExpectedRevision: 1, ExpectedSourceDigest: pf.Preflight.SourceDigest,
	}
	if _, err := srv2.cli.PresalesRevoke(ctx, revArgs); err == nil {
		t.Fatalf("注入中断后首次撤权应返回错误")
	}
	setTestPresalesWriteHook(nil)
	srv3 := startPresalesDualServer(t, makeCfg())
	recoveredRev, err := srv3.cli.PresalesRevoke(ctx, revArgs)
	if err != nil || !recoveredRev.Replayed || !recoveredRev.Revoked || recoveredRev.RevokedRevision != 1 {
		t.Fatalf("撤权丢回执重启复核失败: out=%+v err=%v", recoveredRev, err)
	}
	// 同 command_id 换用其他动作（如拿撤权 cmdID 去 select）必须 Conflict。
	if _, err := srv3.cli.PresalesSelect(ctx, uiprotocol.PresalesSelectArgs{
		CommandID: "cmd-drop-rev-1", ExpectedWorkspaceID: wsID, ExpectedSubject: subj, Confirmed: true,
		Mode: uiprotocol.PresalesModeNone,
	}); err == nil || !strings.Contains(err.Error(), uiprotocol.CodeConflict) {
		t.Fatalf("跨动作复用 command_id 应报 Conflict，got %v", err)
	}
}

// 从真实网页 RPC 核对候选路径、预检不切店、确认与重放，以及文件不能授予套件或替换既有品牌。
func TestPresalesStoreCandidateScopeAndPublish(t *testing.T) {
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)
	ws := t.TempDir()
	dir := filepath.Join(ws, "stores", "test")
	write := func(brand string, rev int) {
		writePresalesStoreFixture(t, dir, "A", "T1", brand, rev, "通勤裙", 16800, 2, now.Add(-time.Minute), now.Add(time.Hour))
	}
	srv := startPresalesDualServer(t, Config{Workspace: ws, WorkspaceID: "ws-candidate", StateDir: t.TempDir()})
	args := uiprotocol.PresalesPreflightArgs{
		InspectCandidate: true, RootRef: "workspace", SubDir: "stores/test",
		ExpectedBackendInstanceID: srv.svc.InstanceID(), ExpectedWorkspaceID: "ws-candidate", ExpectedSubject: "local-user:ws-candidate",
	}
	check := func(args uiprotocol.PresalesPreflightArgs) {
		t.Helper()
		callPresalesWebErr(t, srv, uiprotocol.FuncPresalesPreflight, args)
	}
	check(args)
	write("BrandA", 1)
	for _, path := range []string{"..", "/tmp", "stores/../stores/test"} {
		bad := args
		bad.SubDir = path
		check(bad)
	}
	manual := args
	manual.InspectCandidate = false
	check(manual)
	manual.Store, manual.Team, manual.Brands = "A", "T1", []string{"Other"}
	check(manual)
	mixed := manual
	mixed.InspectCandidate = true
	check(mixed)

	pf, _ := callPresalesWebOK[uiprotocol.PresalesPreflightOut](t, srv, uiprotocol.FuncPresalesPreflight, args)
	if pf.Preflight.Store != "A" || pf.Preflight.Team != "T1" || len(pf.Preflight.Brands) != 1 || pf.Preflight.Brands[0] != "BrandA" || pf.Preflight.ProductCount != 1 {
		t.Fatalf("候选范围不符 %+v", pf.Preflight)
	}
	publish := uiprotocol.PresalesPublishArgs{
		ExpectedBackendInstanceID: args.ExpectedBackendInstanceID, ExpectedWorkspaceID: args.ExpectedWorkspaceID, ExpectedSubject: args.ExpectedSubject,
		CommandID: "candidate-publish", RootRef: args.RootRef, SubDir: args.SubDir,
		Store: "A", Team: "T1", Brands: []string{"BrandA"}, Revision: 1, SourceDigest: pf.Preflight.SourceDigest, PreflightDigest: pf.Preflight.PreflightDigest,
	}
	callPresalesWebErr(t, srv, uiprotocol.FuncPresalesPublish, publish)
	if st, prob := srv.svc.loadPresalesStateReadOnly(); prob != nil || st.ActiveStore != "" || len(st.Receipts) > 0 || len(st.KnownScopes) > 0 {
		t.Fatalf("预检或未确认请求改变了门店 %+v %+v", st, prob)
	}
	publish.Confirmed = true
	for _, replayed := range []bool{false, true} {
		got, _ := callPresalesWebOK[uiprotocol.PresalesPublishOut](t, srv, uiprotocol.FuncPresalesPublish, publish)
		if got.Version.Revision != 1 || got.Replayed != replayed {
			t.Fatalf("重复发布未核对原回执 %+v", got)
		}
	}
	write("Other", 2)
	check(args)
	write("BrandA", 2)
	fresh, _ := callPresalesWebOK[uiprotocol.PresalesPreflightOut](t, srv, uiprotocol.FuncPresalesPreflight, args)
	cat, err := builtins.Open(ctx, srv.svc.boardBuiltinsResourceDir(), args.ExpectedWorkspaceID)
	if err != nil {
		t.Fatal(err)
	}
	defer cat.Close()
	admin := resource.Caller{Role: resource.RoleAdmin, WorkspaceID: args.ExpectedWorkspaceID}
	if _, err := cat.Service().RevokeAccess(ctx, admin, resource.GrantRequest{WorkspaceID: args.ExpectedWorkspaceID, Source: builtins.SourceBuiltin, PackageID: builtins.PackageCustomerService}); err != nil {
		t.Fatal(err)
	}
	check(args)
	publish.CommandID = "second-publish"
	publish.Revision, publish.SourceDigest, publish.PreflightDigest = 2, fresh.Preflight.SourceDigest, fresh.Preflight.PreflightDigest
	callPresalesWebErr(t, srv, uiprotocol.FuncPresalesPublish, publish)
	if st, prob := srv.svc.loadPresalesStateReadOnly(); prob != nil || len(st.Receipts) != 1 || st.ActiveStore != "A" {
		t.Fatalf("授权失效后写入门店 %+v %+v", st, prob)
	}
}
