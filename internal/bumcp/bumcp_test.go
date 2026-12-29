package bumcp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestBUMCPLocalhostAllowlistAndURLRejection(t *testing.T) {
	ctx := context.Background()
	fake := &FakeDriver{SnapText: "首页快照 已就绪"}
	srv, err := NewServer(Config{BotRole: RoleVerifier, Driver: fake, ScreenshotDir: t.TempDir()})
	if err != nil {
		t.Fatalf("NewServer default loopback allowlist: %v", err)
	}
	for _, good := range []string{
		"http://127.0.0.1:18766/web/",
		"http://localhost:3000/play?x=1",
		"http://127.0.0.1/",
	} {
		if _, err := srv.OpenURL(ctx, OpenURLInput{URL: good}); err != nil {
			t.Fatalf("localhost allowlist must pass %q: %v", good, err)
		}
	}

	// 显式端口钉死校验：仅放行指定端口。
	pinned, err := NewServer(Config{
		BotRole:        RoleObserver,
		AllowedOrigins: []string{"http://127.0.0.1:18766"},
		Driver:         &FakeDriver{},
		ScreenshotDir:  t.TempDir(),
	})
	if err != nil {
		t.Fatalf("NewServer pinned origin: %v", err)
	}
	if _, err := pinned.OpenURL(ctx, OpenURLInput{URL: "http://127.0.0.1:18766/play"}); err != nil {
		t.Fatalf("pinned port should pass: %v", err)
	}
	if _, err := pinned.OpenURL(ctx, OpenURLInput{URL: "http://127.0.0.1:9999/play"}); !errors.Is(err, ErrOriginDenied) {
		t.Fatalf("other port must be denied when port pinned, got %v", err)
	}

	badURLs := []string{
		"file:///etc/passwd",
		"ftp://127.0.0.1/file",
		"http://example.com/",
		"https://external.invalid/play",
		"http://127.0.0.1.evil.example/",
		"http://169.254.169.254/latest/meta-data",
		"http://metadata.google.internal/computeMetadata/v1/",
		"http://100.100.100.200/latest/meta-data",
		"http://0.0.0.0/",
		"http://user:secret@127.0.0.1:8080/",
		"http://127.0.0.1:18766@evil.example/",
	}
	// 即使宿主误把元数据 IP 配进白名单，配置层也必须拒绝。
	if _, err := NewServer(Config{
		BotRole:        RoleVerifier,
		AllowedOrigins: []string{"http://169.254.169.254"},
	}); !errors.Is(err, ErrOriginDenied) {
		t.Fatalf("metadata IP must be rejected even in explicit allowlist, got %v", err)
	}

	fakeBefore := len(fake.CallLog())
	for _, bad := range badURLs {
		_, err := srv.OpenURL(ctx, OpenURLInput{URL: bad})
		if !errors.Is(err, ErrOriginDenied) {
			t.Fatalf("url %q must be rejected with ErrOriginDenied, got %v", bad, err)
		}
	}
	// metadata.google.internal 非白名单域名同样被白名单拒绝。
	if got := len(fake.CallLog()); got != fakeBefore {
		t.Fatalf("rejected URLs must not touch driver, calls before=%d after=%d", fakeBefore, got)
	}

	// Receipt 只记录脱敏 Origin，不泄漏查询参数或凭据。
	_, err = srv.OpenURL(ctx, OpenURLInput{URL: "http://127.0.0.1:18766/cart?token=topsecret"})
	if err != nil {
		t.Fatalf("open with query: %v", err)
	}
	last := srv.Receipts()[len(srv.Receipts())-1]
	raw, _ := json.Marshal(last)
	if strings.Contains(string(raw), "topsecret") || last.Origin != "http://127.0.0.1:18766" {
		t.Fatalf("receipt must redact query secrets and keep origin only: %s", raw)
	}
}

func TestBUMCPBotRoleGateAndReadOnlyIsolation(t *testing.T) {
	ctx := context.Background()
	for _, badRole := range []string{RoleL4Router, RoleL3Adviser, "", "developer"} {
		srv, err := NewServer(Config{BotRole: badRole, Driver: &FakeDriver{}})
		if srv != nil || !errors.Is(err, ErrRoleDenied) {
			t.Fatalf("registration with role %q must return nil and ErrRoleDenied, got srv=%v err=%v", badRole, srv, err)
		}
	}

	// 调用时角色门控复核：即便内部状态被篡改为 l4_router/l3_adviser 也拒绝且不触达 Driver。
	for _, forged := range []string{RoleL4Router, RoleL3Adviser} {
		fake := &FakeDriver{}
		s := &Server{role: forged, driver: fake, timeout: time.Second}
		if _, err := s.OpenURL(ctx, OpenURLInput{URL: "http://127.0.0.1:18766/"}); !errors.Is(err, ErrRoleDenied) {
			t.Fatalf("call-time role check for %s must return ErrRoleDenied, got %v", forged, err)
		}
		if _, err := s.Click(ctx, ClickInput{Selector: "#btn"}); !errors.Is(err, ErrRoleDenied) {
			t.Fatalf("call-time click check for %s must return ErrRoleDenied, got %v", forged, err)
		}
		if len(fake.CallLog()) != 0 {
			t.Fatalf("forged role %s must not reach driver, got %v", forged, fake.CallLog())
		}
	}

	// verifier 拥有完整受控交互能力。
	vFake := &FakeDriver{SnapText: "OK"}
	verifier, err := NewServer(Config{BotRole: RoleVerifier, Driver: vFake, ScreenshotDir: t.TempDir()})
	if err != nil {
		t.Fatalf("NewServer verifier: %v", err)
	}
	if _, err := verifier.OpenURL(ctx, OpenURLInput{URL: "http://127.0.0.1:18766/game"}); err != nil {
		t.Fatalf("verifier open: %v", err)
	}
	if out, err := verifier.Click(ctx, ClickInput{Selector: "#start"}); err != nil || !out.OK {
		t.Fatalf("verifier click should pass: out=%+v err=%v", out, err)
	}
	if _, err := verifier.Type(ctx, TypeInput{Selector: "#name", Text: "player"}); err != nil {
		t.Fatalf("verifier type should pass: %v", err)
	}
	vLog := strings.Join(vFake.CallLog(), ",")
	if !strings.Contains(vLog, "click:#start") || !strings.Contains(vLog, "type:#name") {
		t.Fatalf("verifier actions missing from driver log: %s", vLog)
	}

	// presales 与 observer 只读：读类工具放行，点击/输入拒绝且不触达 Driver。
	for _, role := range []string{RolePresales, RoleObserver} {
		fake := &FakeDriver{SnapText: "商品列表"}
		srv, err := NewServer(Config{BotRole: role, Driver: fake, ScreenshotDir: t.TempDir()})
		if err != nil {
			t.Fatalf("NewServer %s: %v", role, err)
		}
		if _, err := srv.OpenURL(ctx, OpenURLInput{URL: "http://localhost:8080/shop"}); err != nil {
			t.Fatalf("%s read open should pass: %v", role, err)
		}
		if _, err := srv.Snapshot(ctx, SnapshotInput{}); err != nil {
			t.Fatalf("%s snapshot should pass: %v", role, err)
		}
		if _, err := srv.ConsoleErrors(ctx, ConsoleErrorsInput{}); err != nil {
			t.Fatalf("%s console_errors should pass: %v", role, err)
		}
		shot, err := srv.Screenshot(ctx, ScreenshotInput{Name: "../escape.png"})
		if err != nil {
			t.Fatalf("%s screenshot should pass: %v", role, err)
		}
		if !strings.HasPrefix(shot.ScreenshotPath, srv.shotDir+string(os.PathSeparator)) {
			t.Fatalf("screenshot must stay inside controlled dir, got %s", shot.ScreenshotPath)
		}
		for _, action := range []func() error{
			func() error { _, err := srv.Click(ctx, ClickInput{Selector: "#submit-order"}); return err },
			func() error { _, err := srv.Type(ctx, TypeInput{Selector: "#qty", Text: "10"}); return err },
		} {
			err := action()
			if err == nil || !errors.Is(err, ErrActionDenied) || !errors.Is(err, ErrRoleDenied) {
				t.Fatalf("%s interactive action must be denied, got %v", role, err)
			}
		}
		joined := strings.Join(fake.CallLog(), ",")
		if strings.Contains(joined, "click:") || strings.Contains(joined, "type:") {
			t.Fatalf("%s must never trigger click/type on driver: %s", role, joined)
		}
	}

	// 真实 MCP 协议层验证：presales 的 bu_click 返回 IsError，工具列表仅含 6 个受控工具。
	pFake := &FakeDriver{}
	presalesSrv, err := NewServer(Config{BotRole: RolePresales, Driver: pFake, ScreenshotDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	mcpCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	st, ct := mcp.NewInMemoryTransports()
	serverDone := make(chan error, 1)
	go func() { serverDone <- presalesSrv.MCPServer().Run(mcpCtx, st) }()
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0.1"}, nil)
	cs, err := client.Connect(mcpCtx, ct, nil)
	if err != nil {
		t.Fatalf("mcp client connect: %v", err)
	}
	defer func() {
		_ = cs.Close()
		cancel()
		<-serverDone
	}()

	list, err := cs.ListTools(mcpCtx, &mcp.ListToolsParams{})
	if err != nil || len(list.Tools) != 6 {
		t.Fatalf("expected 6 bu tools, got tools=%d err=%v", len(list.Tools), err)
	}
	res, err := cs.CallTool(mcpCtx, &mcp.CallToolParams{
		Name:      ToolClick,
		Arguments: map[string]any{"selector": "#pay"},
	})
	if err != nil || !res.IsError {
		t.Fatalf("MCP presales bu_click must return IsError=true, res=%v err=%v", res, err)
	}
	res, err = cs.CallTool(mcpCtx, &mcp.CallToolParams{
		Name:      ToolOpenURL,
		Arguments: map[string]any{"url": "http://127.0.0.1:18766/shop"},
	})
	if err != nil || res.IsError {
		t.Fatalf("MCP presales bu_open_url should succeed, res=%v err=%v", res, err)
	}
	for _, entry := range pFake.CallLog() {
		if entry == "click:#pay" {
			t.Fatal("MCP presales bu_click reached driver")
		}
	}
}

func TestBUMCPRunLeanSmokeGate(t *testing.T) {
	ctx := context.Background()
	srvStatus := http.StatusOK
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(srvStatus)
		_, _ = w.Write([]byte("<html>game ready</html>"))
	}))
	defer httpSrv.Close()

	// 1. 全绿两步：Step 1 断言通过后进入 Step 2 采集截图与最终回执。
	fake := &FakeDriver{
		SnapText:    "Game Title\n[button] Start\n游戏已就绪",
		Selectors:   map[string]bool{"#start-btn": true},
		ConsoleList: nil,
	}
	srv, err := NewServer(Config{BotRole: RoleVerifier, Driver: fake, ScreenshotDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	good, err := RunLeanSmokeGate(ctx, srv, SmokeGateOptions{
		URL:               httpSrv.URL + "/play",
		RequiredSelectors: []string{"#start-btn"},
		RequiredTexts:     []string{"游戏已就绪"},
		ScreenshotName:    "final.png",
	})
	if err != nil || !good.Passed || good.FailedStep != 0 {
		t.Fatalf("expected smoke gate pass, got res=%+v err=%v", good, err)
	}
	if good.Step2Receipt == nil || !good.Step2Receipt.OK || good.ScreenshotPath == "" {
		t.Fatalf("step2 must capture visual receipt, got %+v", good)
	}
	if _, err := os.Stat(good.ScreenshotPath); err != nil {
		t.Fatalf("step2 screenshot must exist on disk: %v", err)
	}
	openCount := 0
	for _, c := range fake.CallLog() {
		if c == "open" {
			openCount++
		}
	}
	if openCount != 1 {
		t.Fatalf("lean smoke must open URL exactly once, got %d", openCount)
	}

	// 2. Step 1 控制台报错立即失败：0 额外步骤、绝不截图、绝不进 Step 2。
	fakeErr := &FakeDriver{
		SnapText:    "should not be read",
		Selectors:   map[string]bool{"#start-btn": true},
		ConsoleList: []string{"Uncaught TypeError: Cannot read properties of undefined"},
	}
	srvErr, err := NewServer(Config{BotRole: RoleVerifier, Driver: fakeErr, ScreenshotDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	bad, err := srvErr.RunLeanSmokeGate(ctx, SmokeGateOptions{
		URL:               httpSrv.URL + "/play",
		RequiredSelectors: []string{"#start-btn"},
		RequiredTexts:     []string{"never-read"},
	})
	if err != nil {
		t.Fatalf("console assertion failure is a gate failure, not transport error: %v", err)
	}
	if bad.Passed || bad.FailedStep != 1 || bad.Step2Receipt != nil || bad.ScreenshotPath != "" {
		t.Fatalf("console errors must fail at step 1 with nil step2 receipt: %+v", bad)
	}
	wantCalls := []string{"open", "console_errors"}
	gotCalls := fakeErr.CallLog()
	if strings.Join(gotCalls, "|") != strings.Join(wantCalls, "|") {
		t.Fatalf("expected fail-fast driver calls %v, got %v", wantCalls, gotCalls)
	}

	// 3. HTTP 非 200：Step 1 首项硬断言即短路，0 次浏览器调用。
	srvStatus = http.StatusInternalServerError
	fakeHTTP := &FakeDriver{}
	srvHTTP, _ := NewServer(Config{BotRole: RolePresales, Driver: fakeHTTP, ScreenshotDir: t.TempDir()})
	non200, err := srvHTTP.RunLeanSmokeGate(ctx, SmokeGateOptions{URL: httpSrv.URL + "/play"})
	if err != nil || non200.Passed || non200.FailedStep != 1 || len(fakeHTTP.CallLog()) != 0 {
		t.Fatalf("HTTP 500 must fail Step 1 before browser actions: res=%+v calls=%v err=%v", non200, fakeHTTP.CallLog(), err)
	}
}
