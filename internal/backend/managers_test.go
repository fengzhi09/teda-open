package backend

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"teda/internal/l3model"
	"teda/internal/uiprotocol"
)

func openManagersWeb(t *testing.T, svc *Service) *webTestServer {
	t.Helper()
	server := httptest.NewUnstartedServer(nil)
	addr := server.Listener.Addr().String()
	server.Config.Handler = svc.Handler(HandlerOptions{Address: addr})
	server.Start()
	t.Cleanup(server.Close)
	s := &webTestServer{t: t, svc: svc, addr: addr, origin: server.URL, client: server.Client()}
	resp, raw := s.do(http.MethodPost, "/web/open", "{}", http.Header{
		"Content-Type": {"application/json"}, "Authorization": {"Bearer " + svc.cfg.Token},
	}, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("测试网页未能开启：%d %s", resp.StatusCode, raw)
	}
	return s
}

func managerArgs(workspace, instance, view string) map[string]any {
	return map[string]any{"workspace_id": workspace, "expected_backend_instance_id": instance, "view": view}
}

func readManagerView(t *testing.T, s *webTestServer, cookie *http.Cookie, session WebSessionOut, view string) (uiprotocol.ManagersReadOut, []byte) {
	t.Helper()
	workspace := s.svc.boardWorkspaceID()
	resp, raw := s.callWebAPI(cookie, session.CSRF, uiprotocol.FuncManagersRead, managerArgs(workspace, session.InstanceID, view), nil)
	args := uiprotocol.ManagersReadArgs{APIVersion: uiprotocol.APIVersion, RequestID: "web-req-1", WorkspaceID: workspace,
		ExpectedBackendInstanceID: session.InstanceID, View: uiprotocol.ManagerView(view)}
	var out uiprotocol.ManagersReadOut
	if resp.StatusCode != http.StatusOK || !matchesManagersRead(raw, args) || json.Unmarshal(raw, &out) != nil {
		t.Fatalf("管理器响应 status=%d body=%s", resp.StatusCode, raw)
	}
	assertWebNoCacheHeaders(t, resp)
	return out, raw
}

func TestWebManagersScopesIndependentL3ToCurrentSession(t *testing.T) {
	root := t.TempDir()
	modelCalls := make(chan struct{}, 2)
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		modelCalls <- struct{}{}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-req.Context().Done()
	}))
	t.Cleanup(model.Close)
	svc, err := New(Config{Workspace: root, StateDir: filepath.Join(root, "state"), Token: webTestNativeToken,
		BudgetSettingsPath: filepath.Join(root, "budget.json"), ChatGoalAdviser: true,
		L3: &l3model.Config{Mode: l3model.ModeIndependent, Model: l3model.ModelConfig{BaseURL: model.URL, Model: "test-model", APIKey: "synthetic-manager-secret"}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svc.Close)
	s := openManagersWeb(t, svc)
	owner, ownerSession, _, _ := s.session(nil)
	other, otherSession, _, _ := s.session(nil)
	before, _ := readManagerView(t, s, owner, ownerSession, "mcp")
	if len(before.MCP.Agents) != 1 || before.MCP.Agents[0].State != "idle" || before.MCP.Agents[0].MCPState != uiprotocol.MCPAgentNone {
		t.Fatalf("独立模型未处于当前页面空闲状态：%+v", before.MCP.Agents)
	}
	if len(modelCalls) != 0 {
		t.Fatal("读取管理器启动了模型请求")
	}
	const chatText = "本轮只有原网页能看到的私人消息"
	args := map[string]any{"agent_ref": uiprotocol.ChatAgentRefL3Model, "text": chatText,
		"command_id": "manager-test-chat", "expected_backend_instance_id": ownerSession.InstanceID}
	resp, raw := s.callWebAPI(owner, ownerSession.CSRF, uiprotocol.FuncChatSend, args, nil)
	var chat uiprotocol.ChatOut
	if resp.StatusCode != http.StatusOK || uiprotocol.DecodeStrict(raw, &chat) != nil || chat.ConversationRef == "" {
		t.Fatalf("测试网页未进入模型对话：%d %s", resp.StatusCode, raw)
	}
	select {
	case <-modelCalls:
	case <-time.After(5 * time.Second):
		t.Fatal("模拟模型未收到原网页请求")
	}
	mine, mineRaw := readManagerView(t, s, owner, ownerSession, "mcp")
	theirs, theirsRaw := readManagerView(t, s, other, otherSession, "mcp")
	if len(mine.MCP.Agents) != 1 || len(theirs.MCP.Agents) != 1 {
		t.Fatalf("独立模型清单异常：%+v / %+v", mine.MCP.Agents, theirs.MCP.Agents)
	}
	a, b := mine.MCP.Agents[0], theirs.MCP.Agents[0]
	if a.ID != before.MCP.Agents[0].ID || a.ID == b.ID || a.State != "responding" || b.State != "idle" ||
		a.MCPState != uiprotocol.MCPAgentNone || len(a.Tools) != 0 || len(b.Tools) != 0 {
		t.Fatalf("独立模型状态或身份隔离错误：%+v / %+v", a, b)
	}
	for _, raw := range [][]byte{mineRaw, theirsRaw} {
		for _, private := range []string{chatText, chat.ConversationRef, model.URL, "synthetic-manager-secret"} {
			if bytes.Contains(raw, []byte(private)) {
				t.Fatalf("管理器泄露对话控制信息：%s", raw)
			}
		}
	}
}

func TestWebManagersManagedBinding(t *testing.T) {
	handoff := &fakeManagedHandoff{}
	s := newWebHandoffTestServer(t, handoff)
	workspace := s.svc.boardWorkspaceID()
	target := newReadyTarget("managed-inventory", workspace)
	managed := &fakeManagedSession{target: target, expiresAt: s.clock.Now().Add(WebSessionTTL)}
	handoff.setOpenSession(managed, nil)
	handoff.setProbe(WebManagedStatus{State: WebManagedStateReady, Target: &target})
	s.open()
	cookie, session, _, _ := s.session(nil)
	switchRequest, _ := json.Marshal(map[string]string{"action": "switch", "expected_instance_id": target.InstanceID})
	resp, raw := s.webHandoffRequest(cookie, session.CSRF, string(switchRequest))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("合成受管交接失败：%s", raw)
	}
	switched := decodeHandoffOut(t, raw)
	read := func(project, instance, view string) (*http.Response, []byte) {
		return s.callWebAPI(cookie, switched.CSRF, uiprotocol.FuncManagersRead, managerArgs(project, instance, view), nil)
	}
	if resp, raw := read("other-project", target.InstanceID, "mcp"); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("转发到错配工程：%d %s", resp.StatusCode, raw)
	}
	if resp, raw := read(workspace, session.InstanceID, "mcp"); resp.StatusCode != http.StatusConflict {
		t.Fatalf("转发到上一代实例：%d %s", resp.StatusCode, raw)
	}
	if managed.callCount() != 0 {
		t.Fatal("越界读取已转发受管服务")
	}
	out := uiprotocol.ManagersReadOut{
		Base:        uiprotocol.Base{APIVersion: uiprotocol.APIVersion, RequestID: "web-req-1", InstanceID: target.InstanceID},
		WorkspaceID: workspace, ObservedAt: stamp(s.clock.Now()),
		MCP: &uiprotocol.MCPInventory{Agents: []uiprotocol.MCPAgent{}, Services: []uiprotocol.MCPService{}},
	}
	raw, _ = json.Marshal(out)
	managed.setCallResponse(http.StatusOK, raw)
	if resp, received := read(workspace, target.InstanceID, "mcp"); resp.StatusCode != http.StatusOK || !bytes.Equal(raw, received) {
		t.Fatalf("同工程同视图回执未通过：%d %s", resp.StatusCode, received)
	}
	if resp, received := read(workspace, target.InstanceID, "bsp"); resp.StatusCode != http.StatusConflict || bytes.Contains(received, []byte(`"mcp"`)) {
		t.Fatalf("受管回执越过视图边界：%d %s", resp.StatusCode, received)
	}
}
