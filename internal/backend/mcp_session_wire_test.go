package backend

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/caelis-labs/acp-go-sdk"

	"teda/internal/conversation"
	"teda/internal/execution"
	"teda/internal/interaction"
	"teda/internal/interactionbridge"
	"teda/internal/sessioncatalog"
	"teda/internal/uiprotocol"
)

func newWireTestHarness(t *testing.T, wsID string) *interactionHarness {
	t.Helper()
	wsDir := t.TempDir()
	stateDir := t.TempDir()
	if wsID == "" {
		wsID = "ws-wire-" + randomHex(4)
	}
	drv := newSynthBrowserDriver("synth-browser", "1.0.0", "inst-"+wsID)
	return newInteractionHarness(t, wsDir, stateDir, wsID, drv)
}

func lastMCPSessionWireAudit(t *testing.T, s *Service) MCPSessionWireAudit {
	t.Helper()
	list := s.mcpSessionWireAuditSnapshot()
	if len(list) == 0 {
		t.Fatal("expected at least one MCP session wire audit record")
	}
	return list[len(list)-1]
}

func itemReasonFor(a MCPSessionWireAudit, name string) string {
	for _, it := range a.Items {
		if it.Name == name {
			return it.Reason
		}
	}
	return ""
}

func TestMCPSessionWireDefaultEmptyAndCandidateIsolation(t *testing.T) {
	ctx := context.Background()
	h := newWireTestHarness(t, "ws-wire-main")
	wsID := h.svc.boardWorkspaceID()

	// 1. 默认无任何外部 MCP 候选/授权时返回非 nil 空切片。
	got := h.svc.resolveAuthorizedMCPServers(ctx, wsID, "")
	if got == nil || len(got) != 0 {
		t.Fatalf("default resolver must return non-nil empty slice, got %#v", got)
	}
	// 候选存在但无任何授权时同样为空。
	goodStdio := MCPSessionServerSpec{Name: "ep-stdio", WorkspaceID: wsID, Command: "/usr/local/bin/teda-mcp", Args: []string{"stdio"}}
	goodHTTP := MCPSessionServerSpec{Name: "ep-http", WorkspaceID: wsID, URL: "http://127.0.0.1:28080/mcp"}
	crossWS := MCPSessionServerSpec{Name: "ep-cross-ws", WorkspaceID: "ws-other-space", Command: "/bin/other-mcp"}
	goalBound := MCPSessionServerSpec{Name: "ep-goal-bound", WorkspaceID: wsID, GoalID: "g-bound", Command: "/bin/goal-mcp"}

	h.svc.SetMCPSessionServers([]MCPSessionServerSpec{goodStdio, goodHTTP, crossWS, goalBound})
	// 修改传入切片不得污染内部快照。
	goodStdio.Args[0] = "mutated"
	if got := h.svc.resolveAuthorizedMCPServers(ctx, wsID, ""); got == nil || len(got) != 0 {
		t.Fatalf("unauthorized candidates must not be injected, got %+v", got)
	}
	a := lastMCPSessionWireAudit(t, h.svc)
	if itemReasonFor(a, "ep-stdio") != mcpSessionReasonUnauthorized || itemReasonFor(a, "ep-cross-ws") != mcpSessionReasonWorkspaceMismatch {
		t.Fatalf("unexpected audit reasons: %+v", a.Items)
	}

	// 2. 跨工作区请求整体拒绝，即使本工作区有授权也不返回。
	appID, err := h.svc.ApproveMCPSessionServer(MCPSessionApprovalRequest{EndpointName: "ep-stdio", WorkspaceID: wsID})
	if err != nil {
		t.Fatalf("ApproveMCPSessionServer: %v", err)
	}
	got = h.svc.resolveAuthorizedMCPServers(ctx, wsID, "")
	if len(got) != 1 || got[0].Stdio == nil || got[0].Stdio.Name != "ep-stdio" || got[0].Stdio.Args[0] != "stdio" {
		t.Fatalf("authorized stdio candidate missing or polluted: %+v", got)
	}
	for _, badWS := range []string{"", "ws-other-space", "ws-wire-other"} {
		bad := h.svc.resolveAuthorizedMCPServers(ctx, badWS, "")
		if bad == nil || len(bad) != 0 {
			t.Fatalf("cross-workspace request ws=%q must return empty, got %+v", badWS, bad)
		}
	}
	if a := lastMCPSessionWireAudit(t, h.svc); a.Outcome != mcpSessionReasonWorkspaceMismatch {
		t.Fatalf("expected workspace_mismatch audit outcome, got %s", a.Outcome)
	}

	// 3. 跨工作区候选即使请求本工作区授权也被拒绝签发。
	if _, err := h.svc.ApproveMCPSessionServer(MCPSessionApprovalRequest{EndpointName: "ep-cross-ws", WorkspaceID: wsID}); err == nil {
		t.Fatal("approval for cross-workspace endpoint must be rejected")
	}
	g1, _ := h.createGoal("目标一")
	if _, err := h.svc.ApproveMCPSessionServer(MCPSessionApprovalRequest{EndpointName: "ep-goal-bound", WorkspaceID: wsID, GoalID: g1}); err == nil {
		t.Fatal("approval goal mismatch with endpoint binding must fail")
	}

	// 非钉死候选由真实桥接租约授权时，跨工作区 WorkspaceID 候选仍被排除。
	if _, err := h.svc.IssueInteractionMCPBridgeLease(ctx, interactionbridge.IssueLeaseRequest{
		ExpectedBackendInstanceID: h.svc.InstanceID(), WorkspaceID: wsID, GoalID: g1, TTLSeconds: 300,
	}); err != nil {
		t.Fatalf("IssueInteractionMCPBridgeLease: %v", err)
	}
	gotGoal := h.svc.resolveAuthorizedMCPServers(ctx, wsID, g1)
	for _, s := range gotGoal {
		if s.Stdio != nil && s.Stdio.Name == "ep-cross-ws" {
			t.Fatalf("cross-workspace spec leaked into goal session: %+v", gotGoal)
		}
	}
	// 目标绑定候选（绑定 g-bound）在 g1 会话中同样不注入。
	for _, s := range gotGoal {
		if s.Stdio != nil && s.Stdio.Name == "ep-goal-bound" {
			t.Fatalf("goal-bound spec leaked into other goal: %+v", gotGoal)
		}
	}
	_ = appID
}

func TestMCPSessionWireApprovalRevokeExpiryAndGoalScope(t *testing.T) {
	ctx := context.Background()
	h := newWireTestHarness(t, "ws-wire-scope")
	wsID := h.svc.boardWorkspaceID()
	g1, _ := h.createGoal("作用域目标一")
	g2, _ := h.createGoal("作用域目标二")

	h.svc.SetMCPSessionServers([]MCPSessionServerSpec{
		{Name: "ep-scope", WorkspaceID: wsID, Command: "/opt/teda/teda-mcp"},
	})

	// 工作区级授权覆盖普通无目标对话与本工作区各目标；撤销后新会话立即排除。
	wsApp, err := h.svc.ApproveMCPSessionServer(MCPSessionApprovalRequest{EndpointName: "ep-scope", WorkspaceID: wsID, TTL: 5 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	if len(h.svc.resolveAuthorizedMCPServers(ctx, wsID, "")) != 1 || len(h.svc.resolveAuthorizedMCPServers(ctx, wsID, g1)) != 1 {
		t.Fatal("workspace-level approval should cover workspace chat and goals")
	}
	if !h.svc.RevokeMCPSessionServer(wsApp) || h.svc.RevokeMCPSessionServer(wsApp) {
		t.Fatal("RevokeMCPSessionServer must succeed once and be idempotent-false afterwards")
	}
	if got := h.svc.resolveAuthorizedMCPServers(ctx, wsID, g1); got == nil || len(got) != 0 {
		t.Fatalf("revoked approval still injected: %+v", got)
	}
	if a := lastMCPSessionWireAudit(t, h.svc); itemReasonFor(a, "ep-scope") != mcpSessionReasonRevoked {
		t.Fatalf("expected revoked reason in audit, got %+v", a.Items)
	}

	// 目标级授权只覆盖该目标，绝不泄漏到无目标对话或其他目标。
	gApp, err := h.svc.ApproveMCPSessionServer(MCPSessionApprovalRequest{EndpointName: "ep-scope", WorkspaceID: wsID, GoalID: g1})
	if err != nil {
		t.Fatal(err)
	}
	if len(h.svc.resolveAuthorizedMCPServers(ctx, wsID, g1)) != 1 {
		t.Fatal("goal approval should authorize its own goal")
	}
	if got := h.svc.resolveAuthorizedMCPServers(ctx, wsID, ""); len(got) != 0 {
		t.Fatalf("goal-bound approval leaked into unscoped chat: %+v", got)
	}
	if got := h.svc.resolveAuthorizedMCPServers(ctx, wsID, g2); len(got) != 0 {
		t.Fatalf("goal-bound approval leaked into another goal: %+v", got)
	}
	if n := h.svc.RevokeMCPSessionServerGoal(g1); n != 1 {
		t.Fatalf("RevokeMCPSessionServerGoal revoked %d, want 1", n)
	}
	if got := h.svc.resolveAuthorizedMCPServers(ctx, wsID, g1); len(got) != 0 {
		t.Fatalf("goal revocation did not take effect immediately: %+v", got)
	}
	_ = gApp

	// 过期授权自动排除并给出 expired 审计原因。
	expApp, err := h.svc.ApproveMCPSessionServer(MCPSessionApprovalRequest{EndpointName: "ep-scope", WorkspaceID: wsID, GoalID: g2, TTL: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	_ = expApp
	if len(h.svc.resolveAuthorizedMCPServers(ctx, wsID, g2)) != 1 {
		t.Fatal("fresh approval before expiry must be active")
	}
	h.clock.Advance(2 * time.Minute)
	if got := h.svc.resolveAuthorizedMCPServers(ctx, wsID, g2); len(got) != 0 {
		t.Fatalf("expired approval still injected: %+v", got)
	}
	if a := lastMCPSessionWireAudit(t, h.svc); itemReasonFor(a, "ep-scope") != mcpSessionReasonExpired {
		t.Fatalf("expected expired reason in audit, got %+v", a.Items)
	}
}

func TestMCPSessionWireRealLeaseAndGrantRevocation(t *testing.T) {
	ctx := context.Background()
	h := newWireTestHarness(t, "ws-wire-lease")
	wsID := h.svc.boardWorkspaceID()
	goalID, goalRev := h.createGoal("真实租约与授权目标")

	h.svc.SetMCPSessionServers([]MCPSessionServerSpec{
		{Name: "lease-http", URL: "http://127.0.0.1:28100/mcp"},
	})

	// A. 复用 interaction_mcp.go 的桥接租约授权表：签发即授权、撤租约即排除。
	lease, err := h.svc.IssueInteractionMCPBridgeLease(ctx, interactionbridge.IssueLeaseRequest{
		ExpectedBackendInstanceID: h.svc.InstanceID(), WorkspaceID: wsID, GoalID: goalID, GoalRevision: goalRev, TTLSeconds: 300,
	})
	if err != nil {
		t.Fatalf("IssueInteractionMCPBridgeLease: %v", err)
	}
	got := h.svc.resolveAuthorizedMCPServers(ctx, wsID, goalID)
	if len(got) != 1 || got[0].Http == nil || got[0].Http.Url != "http://127.0.0.1:28100/mcp" {
		t.Fatalf("expected HTTP MCP server authorized by real bridge lease, got %+v", got)
	}
	// 钉死该租约的候选在租约撤销后不得再被注入。
	h.svc.SetMCPSessionServers([]MCPSessionServerSpec{
		{Name: "lease-http", LeaseID: lease.LeaseID, URL: "http://127.0.0.1:28100/mcp"},
	})
	if len(h.svc.resolveAuthorizedMCPServers(ctx, wsID, goalID)) != 1 {
		t.Fatal("pinned lease candidate should be authorized while lease live")
	}
	if !h.svc.RevokeInteractionMCPBridgeLease(lease.LeaseID) {
		t.Fatal("RevokeInteractionMCPBridgeLease failed")
	}
	if got := h.svc.resolveAuthorizedMCPServers(ctx, wsID, goalID); len(got) != 0 {
		t.Fatalf("revoked bridge lease still authorized MCP injection: %+v", got)
	}
	if a := lastMCPSessionWireAudit(t, h.svc); itemReasonFor(a, "lease-http") != mcpSessionReasonRevoked {
		t.Fatalf("expected revoked reason after lease revoke, got %+v", a.Items)
	}

	// B. 目标级租约撤销 RevokeInteractionMCPBridgeGoal 同样立即排除未钉死候选。
	h.svc.SetMCPSessionServers([]MCPSessionServerSpec{
		{Name: "lease-http", URL: "http://127.0.0.1:28100/mcp"},
	})
	if _, err := h.svc.IssueInteractionMCPBridgeLease(ctx, interactionbridge.IssueLeaseRequest{
		ExpectedBackendInstanceID: h.svc.InstanceID(), WorkspaceID: wsID, GoalID: goalID, GoalRevision: goalRev, TTLSeconds: 300,
	}); err != nil {
		t.Fatal(err)
	}
	if len(h.svc.resolveAuthorizedMCPServers(ctx, wsID, goalID)) != 1 {
		t.Fatal("new lease should authorize unpinned candidate")
	}
	h.svc.RevokeInteractionMCPBridgeGoal(goalID)
	if got := h.svc.resolveAuthorizedMCPServers(ctx, wsID, goalID); len(got) != 0 {
		t.Fatalf("RevokeInteractionMCPBridgeGoal did not exclude candidate: %+v", got)
	}

	// C. 动作引擎真实 Grant：签发活跃 Grant 授权，eng.RevokeGrant 后立即排除。
	eng, prob := h.svc.openInteractionEngine()
	if prob != nil {
		t.Fatalf("openInteractionEngine: %+v", prob)
	}
	caller := h.svc.userInteractionCaller(ctx)
	grant, err := eng.GrantScope(ctx, interaction.GrantRequest{
		Caller: caller, GoalID: goalID, GoalRevision: strconv.FormatUint(goalRev, 10),
		ProjectID: wsID, Subject: h.svc.interactionSubject(), DriverID: "synth-browser", DriverVersion: "1.0.0",
		Scopes:         []interaction.Scope{interaction.ScopeObserve},
		AllowedTargets: []interaction.TargetScopeRule{{Kind: interaction.TargetKind("site"), SiteOrigin: "https://example.test"}},
		TTL:            10 * time.Minute,
	})
	if err != nil {
		t.Fatalf("GrantScope: %v", err)
	}
	h.svc.SetMCPSessionServers([]MCPSessionServerSpec{
		{Name: "grant-http", GrantID: grant.GrantID, URL: "http://127.0.0.1:28101/mcp"},
	})
	if got := h.svc.resolveAuthorizedMCPServers(ctx, wsID, goalID); len(got) != 1 || got[0].Http == nil {
		t.Fatalf("active engine grant should authorize pinned endpoint, got %+v", got)
	}
	if _, err := eng.RevokeGrant(ctx, interaction.RevokeGrantRequest{Caller: caller, GoalID: goalID, GrantID: grant.GrantID, Reason: "test revoke"}); err != nil {
		t.Fatalf("RevokeGrant: %v", err)
	}
	if got := h.svc.resolveAuthorizedMCPServers(ctx, wsID, goalID); len(got) != 0 {
		t.Fatalf("revoked engine grant still authorized injection: %+v", got)
	}
	if a := lastMCPSessionWireAudit(t, h.svc); itemReasonFor(a, "grant-http") != mcpSessionReasonRevoked {
		t.Fatalf("expected revoked reason for revoked grant, got %+v", a.Items)
	}
}

func TestMCPSessionWireCrossWorkspaceAndNonActiveGoalDenied(t *testing.T) {
	ctx := context.Background()
	hA := newWireTestHarness(t, "ws-wire-A")
	hB := newWireTestHarness(t, "ws-wire-B")
	wsA, wsB := hA.svc.boardWorkspaceID(), hB.svc.boardWorkspaceID()
	gA, _ := hA.createGoal("A 工作区目标")
	gB, revB := hB.createGoal("B 工作区目标")

	hA.svc.SetMCPSessionServers([]MCPSessionServerSpec{{Name: "only-A", WorkspaceID: wsA, Command: "/opt/teda/a-mcp"}})
	if _, err := hA.svc.ApproveMCPSessionServer(MCPSessionApprovalRequest{EndpointName: "only-A", WorkspaceID: wsA, GoalID: gA}); err != nil {
		t.Fatal(err)
	}
	if len(hA.svc.resolveAuthorizedMCPServers(ctx, wsA, gA)) != 1 {
		t.Fatal("workspace A should get its own authorized MCP server")
	}

	// B 不得通过任何 workspaceID/goalID 组合拿到 A 的 MCP 服务。
	for _, pair := range [][2]string{{wsA, gA}, {wsB, gA}, {wsA, gB}, {wsB, gB}} {
		if got := hB.svc.resolveAuthorizedMCPServers(ctx, pair[0], pair[1]); got == nil || len(got) != 0 {
			t.Fatalf("workspace B cross-boundary leak for (%v): %+v", pair, got)
		}
	}
	// A 侧传入 B 的目标 ID（即使 workspaceID 写成本工作区 A）也必须因目标不属于 A 而拒绝。
	if got := hA.svc.resolveAuthorizedMCPServers(ctx, wsA, gB); got == nil || len(got) != 0 {
		t.Fatalf("foreign goal id from workspace B leaked A's MCP server: %+v", got)
	}
	if a := lastMCPSessionWireAudit(t, hA.svc); itemReasonFor(a, "only-A") != mcpSessionReasonGoalNotFound {
		t.Fatalf("expected goal_not_found for foreign goal id, got %+v", a.Items)
	}

	// 非活跃目标（暂停后）不得注入，即使原授权记录仍在有效期内。
	if _, err := hA.tui.BoardApply(ctx, uiprotocol.BoardApplyArgs{
		CommandID: "cmd-pause-" + randomHex(4), Action: uiprotocol.BoardActionPauseGoal, GoalID: gA, Reason: "测试暂停撤权边界",
	}); err != nil {
		t.Fatalf("pause goal: %v", err)
	}
	if got := hA.svc.resolveAuthorizedMCPServers(ctx, wsA, gA); got == nil || len(got) != 0 {
		t.Fatalf("paused goal must not receive MCP servers: %+v", got)
	}
	if a := lastMCPSessionWireAudit(t, hA.svc); itemReasonFor(a, "only-A") != mcpSessionReasonGoalNotActive {
		t.Fatalf("expected goal_not_active for paused goal, got %+v", a.Items)
	}
	_ = revB
}

func TestMCPSessionWireAuditAndEndpointNeverLeakSecrets(t *testing.T) {
	ctx := context.Background()
	h := newWireTestHarness(t, "ws-wire-audit")
	wsID := h.svc.boardWorkspaceID()
	nativeToken := h.svc.cfg.Token

	secretPath := "/very/private/unauthorized/path/teda-mcp"
	secretArg := "--private-secret-argument-xyz"
	secretEnvVal := "env-secret-value-xyz-999"
	secretHeaderVal := "header-secret-value-abc-888"

	// 直接通过 SetMCPSessionServers 绕过注册校验塞入危险配置时，resolve 阶段仍拦截。
	specsInput := []MCPSessionServerSpec{
		{Name: "native-env-leak", Command: "/bin/teda-mcp", Env: []acp.EnvVariable{{Name: "TEDA_BACKEND_TOKEN", Value: nativeToken}}},
		{Name: "native-arg-leak", Command: "/bin/teda-mcp", Args: []string{nativeToken}},
		{Name: "native-header-leak", URL: "http://127.0.0.1:28200/mcp", Headers: []acp.HttpHeader{{Name: "Authorization", Value: "Bearer " + nativeToken}}},
		{Name: "native-url-leak", URL: "http://user:pass@127.0.0.1:28201/mcp"},
		{Name: "non-loopback-http", URL: "http://8.8.8.8/mcp"},
		{Name: "safe-stdio", Command: secretPath, Args: []string{secretArg}, Env: []acp.EnvVariable{{Name: "MCP_LOCALE", Value: secretEnvVal}}},
		{Name: "safe-http", URL: "http://127.0.0.1:28202/mcp", Headers: []acp.HttpHeader{{Name: "X-Custom-Tag", Value: secretHeaderVal}}},
	}
	h.svc.SetMCPSessionServers(specsInput)
	for _, name := range []string{"native-env-leak", "native-arg-leak", "native-header-leak", "safe-stdio", "safe-http"} {
		// 先尝试为所有候选授权；safe-* 会成功，native-* 在 resolve 时仍因安全校验拒绝。
		_, _ = h.svc.ApproveMCPSessionServer(MCPSessionApprovalRequest{EndpointName: name, WorkspaceID: wsID})
	}
	got := h.svc.resolveAuthorizedMCPServers(ctx, wsID, "")
	if len(got) != 2 {
		t.Fatalf("expected only 2 safe servers to pass defense-in-depth, got %+v", got)
	}
	a := lastMCPSessionWireAudit(t, h.svc)
	for _, name := range []string{"native-env-leak", "native-arg-leak", "native-header-leak", "native-url-leak", "non-loopback-http"} {
		if itemReasonFor(a, name) != mcpSessionReasonInvalidEndpoint {
			t.Fatalf("%s expected invalid_endpoint, got %s", name, itemReasonFor(a, name))
		}
	}

	rawAudit, _ := json.Marshal(h.svc.mcpSessionWireAuditSnapshot())
	for _, secret := range []string{nativeToken, secretPath, secretArg, secretEnvVal, secretHeaderVal} {
		if strings.Contains(string(rawAudit), secret) {
			t.Fatalf("audit leaked sensitive content %q: %s", secret, rawAudit)
		}
	}
	safeSpec := specsInput[5]
	formatted := fmt.Sprintf("%+v %#v %v", safeSpec, safeSpec, safeSpec)
	for _, secret := range []string{secretPath, secretArg, secretEnvVal} {
		if strings.Contains(formatted, secret) {
			t.Fatalf("Format leaked %q: %s", secret, formatted)
		}
	}
}

const fakeMCodeSource = `package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"sync"
)

func main() {
	logPath := os.Getenv("CONV_FAKE_LOG_FILE")
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	var mu sync.Mutex
	enc := json.NewEncoder(os.Stdout)
	reply := func(v any) { mu.Lock(); _ = enc.Encode(v); mu.Unlock() }
	opts := func(cur string) []any {
		return []any{map[string]any{
			"id": "permissionMode", "name": "Permission mode", "type": "select", "currentValue": cur,
			"options": []any{map[string]any{"value": "plan", "name": "Plan"}, map[string]any{"value": "default", "name": "Default"}},
		}}
	}
	for sc.Scan() {
		var m map[string]any
		if json.Unmarshal(sc.Bytes(), &m) != nil { continue }
		method, _ := m["method"].(string)
		if method == "" { continue }
		id := m["id"]
		switch method {
		case "initialize":
			reply(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"protocolVersion": 1, "agentCapabilities": map[string]any{}}})
		case "session/new":
			if logPath != "" {
				b, _ := json.Marshal(m["params"])
				if f, err := os.OpenFile(logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
					_, _ = f.Write(append(b, '\n'))
					_ = f.Close()
				}
			}
			reply(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"sessionId": fmt.Sprintf("fake-mcode-%d", os.Getpid()), "configOptions": opts("plan")}})
		case "session/set_config_option":
			reply(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"configOptions": opts("plan")}})
		case "session/prompt":
			reply(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": fmt.Sprintf("fake-mcode-%d", os.Getpid()), "update": map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": "ok"}}}})
			reply(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"stopReason": "end_turn"}})
		}
	}
}
`

func TestMCPSessionWireWiredIntoServiceChatAndExecution(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping go build fixture in -short mode")
	}
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Skipf("go toolchain not found: %v", err)
	}
	binDir := t.TempDir()
	src := filepath.Join(binDir, "fake_mcode_main.go")
	if err := os.WriteFile(src, []byte(fakeMCodeSource), 0o600); err != nil {
		t.Fatal(err)
	}
	mcodeBin := filepath.Join(binDir, "mcode")
	build := exec.Command(goBin, "build", "-o", mcodeBin, src)
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build fake mcode failed: %v\n%s", err, out)
	}

	logPath := filepath.Join(t.TempDir(), "service-chat-sessions.jsonl")
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CONV_FAKE_LOG_FILE", logPath)

	wsDir := t.TempDir()
	svc, err := New(Config{
		Workspace:          wsDir,
		WorkspaceID:        "ws-wire-e2e",
		Token:              "token-wire-e2e-123456",
		StateDir:           t.TempDir(),
		BudgetSettingsPath: filepath.Join(t.TempDir(), "budget.json"),
		Providers:          []sessioncatalog.Provider{webStubProvider{}},
		Logger:             slog.New(slog.NewTextHandler(io.Discard, nil)),
		MCPSessionServers: []MCPSessionServerSpec{
			{Name: "wired-http", URL: "http://127.0.0.1:28300/mcp"},
		},
	})
	if err != nil {
		t.Fatalf("backend.New: %v", err)
	}
	defer svc.Close()
	ctx := context.Background()
	wsID := svc.boardWorkspaceID()

	// 默认未授权：execution 桥接和 conversation 都返回空。
	if got := execution.ResolveWorkspaceMCPServers(ctx, wsID, ""); got == nil || len(got) != 0 {
		t.Fatalf("default execution workspace resolver must be non-nil empty, got %+v", got)
	}

	appID, err := svc.ApproveMCPSessionServer(MCPSessionApprovalRequest{EndpointName: "wired-http", WorkspaceID: wsID})
	if err != nil {
		t.Fatal(err)
	}
	// execution 工作区桥接已接入。
	if got := execution.ResolveWorkspaceMCPServers(ctx, wsID, ""); len(got) != 1 || got[0].Http == nil {
		t.Fatalf("execution bridge did not resolve authorized server: %+v", got)
	}

	// L3 Service.chat 真实拉起 mcode 子进程并完成 ACP session/new。
	snap, err := svc.chat.SendWithOptions("mcode", "", "cmd-wire-e2e-1", "第一条", conversation.SendOptions{})
	if err != nil {
		t.Fatalf("chat SendWithOptions 1: %v", err)
	}
	waitServiceChatIdle(t, svc.chat, snap.ConversationRef)
	lines := readServiceChatSessionNew(t, logPath, 1)
	if !strings.Contains(lines[0], "wired-http") {
		t.Fatalf("Service.chat session/new did not carry authorized MCP server: %s", lines[0])
	}

	// 撤权后：execution 桥接和新开 L3 原生会话都立即不再注入。
	if !svc.RevokeMCPSessionServer(appID) {
		t.Fatal("revoke failed")
	}
	if got := execution.ResolveWorkspaceMCPServers(ctx, wsID, ""); got == nil || len(got) != 0 {
		t.Fatalf("execution bridge still returns revoked server: %+v", got)
	}
	snap2, err := svc.chat.SendWithOptions("mcode", "", "cmd-wire-e2e-2", "第二条", conversation.SendOptions{})
	if err != nil {
		t.Fatalf("chat SendWithOptions 2: %v", err)
	}
	waitServiceChatIdle(t, svc.chat, snap2.ConversationRef)
	lines = readServiceChatSessionNew(t, logPath, 2)
	var secondObj map[string]json.RawMessage
	if err := json.Unmarshal([]byte(lines[1]), &secondObj); err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(secondObj["mcpServers"])) != "[]" {
		t.Fatalf("revoked L3 session got non-empty mcpServers: %s", lines[1])
	}

	// Close 后 execution 桥接注销，不再解析旧授权。
	svc.closeMCPSessionWire()
	if got := execution.ResolveWorkspaceMCPServers(ctx, wsID, ""); got == nil || len(got) != 0 {
		t.Fatalf("after closeMCPSessionWire, execution registry still has resolver: %+v", got)
	}
}

func waitServiceChatIdle(t *testing.T, o *conversation.Owner, ref string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		snap, err := o.Get(ref)
		if err == nil && snap.Stage != conversation.StageStarting && snap.Stage != conversation.StageResponding {
			if snap.Stage != conversation.StageIdle {
				t.Fatalf("Service.chat stage=%s error=%q entries=%+v", snap.Stage, snap.Error, snap.Entries)
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("Service.chat %s timed out", ref)
}

func readServiceChatSessionNew(t *testing.T, path string, n int) []string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		b, err := os.ReadFile(path)
		if err == nil {
			lines := strings.Split(strings.TrimSpace(string(b)), "\n")
			if strings.TrimSpace(string(b)) != "" && len(lines) >= n {
				return lines
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("expected %d session/new lines in %s", n, path)
	return nil
}

func TestMCPSessionWireProgressiveIndex(t *testing.T) {
	specs := []MCPSessionServerSpec{
		{Name: " stdio-ep ", Command: "/usr/local/bin/mcp", Args: []string{"--secret-arg"}, Env: []acp.EnvVariable{{Name: "TOKEN", Value: "env-secret"}}},
		{Name: "http-ep", URL: "http://127.0.0.1:18080/mcp", Headers: []acp.HttpHeader{{Name: "Authorization", Value: "header-secret"}}},
		{Name: "stdio-ep", Command: "/dup"},
		{Name: " "},
	}
	idx := BuildProgressiveMCPIndex(specs)
	if len(idx) != 2 || idx[0].Name != "stdio-ep" || idx[0].Transport != "stdio" || idx[1].Name != "http-ep" || idx[1].Transport != "http" {
		t.Fatalf("unexpected progressive index: %+v", idx)
	}
	raw, err := json.Marshal(idx)
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	for _, leak := range []string{"secret", "TOKEN", "Authorization", "18080", "/usr/local/bin", "env", "headers", "args", "schema"} {
		if strings.Contains(s, leak) {
			t.Fatalf("progressive index leaked %q: %s", leak, s)
		}
	}
	if idx[0].Summary == "" || strings.Contains(idx[0].Summary, "\n") {
		t.Fatalf("summary must be non-empty single line: %+v", idx[0])
	}
}

func TestMCPSessionWireBUMCPBotRoleIsolation(t *testing.T) {
	ctx := context.Background()
	h := newWireTestHarness(t, "ws-bu-role")
	wsID := h.svc.boardWorkspaceID()

	spec := MCPSessionServerSpec{
		Name:            "bu-mcp",
		WorkspaceID:     wsID,
		Command:         "/usr/local/bin/teda-mcp",
		Args:            []string{"bu-mcp", "--allow-origin", "http://127.0.0.1:18766"},
		AllowedBotRoles: []string{"verifier", "observer", "presales"},
	}
	h.svc.SetMCPSessionServers([]MCPSessionServerSpec{spec})
	// 深拷贝校验：调用方后续修改切片不影响内部候选。
	spec.AllowedBotRoles[0] = "mutated"
	approvalID, err := h.svc.ApproveMCPSessionServer(MCPSessionApprovalRequest{EndpointName: "bu-mcp", WorkspaceID: wsID})
	if err != nil {
		t.Fatalf("ApproveMCPSessionServer bu-mcp: %v", err)
	}

	hasBUMCP := func(servers []acp.McpServer) bool {
		for _, srv := range servers {
			if srv.Stdio != nil && srv.Stdio.Name == "bu-mcp" {
				return true
			}
		}
		return false
	}

	// 授权角色可注入。
	for _, role := range []string{"verifier", "observer", "presales"} {
		got := h.svc.ResolveAuthorizedMCPServersForRole(ctx, wsID, "", role)
		if !hasBUMCP(got) {
			t.Fatalf("role %q should receive bu-mcp, got %+v", role, got)
		}
		a := lastMCPSessionWireAudit(t, h.svc)
		if itemReasonFor(a, "bu-mcp") != mcpSessionReasonInjected {
			t.Fatalf("expected injected reason for %s, got %+v", role, a.Items)
		}
	}

	// l3_adviser / l4_router 拒绝且审计原因固定为 role_denied_bu_mcp。
	for _, role := range []string{"l3_adviser", "l4_router"} {
		got := h.svc.ResolveAuthorizedMCPServersForRole(ctx, wsID, "", role)
		if hasBUMCP(got) || len(got) != 0 {
			t.Fatalf("role %q must not receive bu-mcp, got %+v", role, got)
		}
		a := lastMCPSessionWireAudit(t, h.svc)
		if itemReasonFor(a, "bu-mcp") != mcpSessionReasonRoleDeniedBUMCP {
			t.Fatalf("role %q must record role_denied_bu_mcp, got %+v", role, a.Items)
		}
	}

	// 无 AllowedBotRoles 的 bu-mcp 默认仅允许 verifier/observer/presales；AllowedBotRoles 也可收窄其他工具。
	h.svc.SetMCPSessionServers([]MCPSessionServerSpec{
		{Name: "bu-mcp-default", WorkspaceID: wsID, Command: "/bin/bu"},
		{Name: "bu-mcp", WorkspaceID: wsID, Command: "/bin/bu"},
	})
	if got := h.svc.ResolveAuthorizedMCPServersForRole(ctx, wsID, "", "verifier"); !hasBUMCP(got) {
		t.Fatalf("default bu-mcp must be allowed for verifier when authorized: %+v", got)
	}
	if got := h.svc.ResolveAuthorizedMCPServersForRole(ctx, wsID, "", "l4_router"); len(got) != 0 {
		t.Fatalf("l4_router must not receive default bu-mcp: %+v", got)
	}

	// 既有无角色接口对 bu-mcp 默认拒绝，对普通端点行为保持不变。
	if got := h.svc.resolveAuthorizedMCPServers(ctx, wsID, ""); hasBUMCP(got) {
		t.Fatalf("legacy role-less resolver must not inject bu-mcp: %+v", got)
	}

	// 撤权后即使角色合规也不再注入。
	h.svc.SetMCPSessionServers([]MCPSessionServerSpec{spec})
	if !h.svc.RevokeMCPSessionServer(approvalID) {
		t.Fatal("expected approval revocation to succeed")
	}
	if got := h.svc.ResolveAuthorizedMCPServersForRole(ctx, wsID, "", "verifier"); hasBUMCP(got) {
		t.Fatalf("revoked bu-mcp approval must not inject for verifier: %+v", got)
	}
}
