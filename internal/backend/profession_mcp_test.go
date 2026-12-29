//go:build unix

package backend

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"teda/internal/goalbook"
	"teda/internal/hotmcp"
	"teda/internal/uiprotocol"
)

// 由同一个宿主声明生成两个职业，验证网页不能把一个目标的决定套给新目标、新角色或变更后的版本。
// 读清单、确认和撤销期间不得连接模型或工具。
func TestMCPGoalApprovalScope(t *testing.T) {
	var requests atomic.Int32
	endpoint := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requests.Add(1) }))
	defer endpoint.Close()
	f := newProfessionFixture(t, professionConfig(t, endpoint.URL+"/v1"))
	id := f.svc.boardWorkspaceID()
	if _, err := f.svc.loadLiveSuites(t.Context()); err != nil {
		t.Fatal(err)
	}
	suite := &goalbook.SuiteBinding{SuiteID: uiprotocol.SuiteCodingID, SuiteRevision: uiprotocol.SuiteCodingRevision}
	_, g := newChatProposalGoal(t, f.svc, suite)
	_, other := newChatProposalGoal(t, f.svc, suite)
	_, blank := newChatProposalGoal(t, f.svc, nil)
	d := t.TempDir()
	if err := os.Chmod(d, 0700); err != nil {
		t.Fatal(err)
	}
	source, policy := filepath.Join(d, "mcp.json"), filepath.Join(d, "policy.json")
	t.Setenv("TEDA_MCP_CONFIGS", source)
	t.Setenv("TEDA_MCP_POLICY", policy)
	t.Setenv("TEDA_SKILL_ROOTS", t.TempDir())
	write := func(file string, object any) {
		t.Helper()
		data, err := json.Marshal(object)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(source, map[string]any{"mcpServers": map[string]any{"reader": map[string]string{"url": endpoint.URL}}})
	var scan, installed uiprotocol.BSPImportOut
	f.call(uiprotocol.FuncBSPImportRead, map[string]any{"expected_workspace_id": id, "expected_backend_instance_id": f.session.InstanceID, "scan": true, "local": true}, 200, &scan)
	if len(scan.Items) != 1 {
		t.Fatal("读取宿主声明失败")
	}
	x := scan.Items[0]
	developer := uiprotocol.BSPImportSelection{SuiteID: suite.SuiteID, Profession: "developer", ID: x.ID, SHA256: x.SHA256}
	qa := developer
	qa.Profession = "qa"
	f.call(uiprotocol.FuncBSPImportApply, map[string]any{"expected_workspace_id": id, "expected_backend_instance_id": f.session.InstanceID, "action": "import", "local": true, "command_id": "add", "confirmed": true, "expected_revision": scan.Revision, "selections": []uiprotocol.BSPImportSelection{developer, qa}}, 200, &installed)
	type state struct {
		item     uiprotocol.ProfessionMCP
		revision uint64
	}
	expect := func(goal, role, want string) state {
		t.Helper()
		read := f.roles(goal, nil, 200)
		for _, v := range read.MCP {
			if v.Profession != role {
				continue
			}
			if v.Status != want || (v.Binding == "") != (want == "unavailable") {
				t.Fatalf("希望 %s，实际 %+v", want, v)
			}
			return state{v, read.Revision}
		}
		t.Fatal("缺少目标授权投影")
		return state{}
	}
	set := func(g, action, id string, s state, want int) {
		t.Helper()
		f.roles(g, map[string]any{"action": action, "expected_revision": s.revision, "confirmed": true, "command_id": id, "mcp_id": s.item.ID, "mcp_binding": s.item.Binding}, want)
	}
	rule := hotmcp.Rule{WorkspaceID: id, GoalID: g.ID, SuiteID: suite.SuiteID, Profession: "developer", SourceFile: source, SourceSHA256: x.SHA256, Server: x.Name, Implementation: "reader", Version: "1", Tool: "inspect", Description: "只读检查构建版本", Input: json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`), ReadOnly: true, ExpiresAt: time.Now().Add(time.Hour)}
	expect(g.ID, "developer", "unavailable")
	write(policy, []hotmcp.Rule{rule})
	trusted := expect(g.ID, "developer", "auto")
	expect(g.ID, "qa", "unavailable")
	expect(other.ID, "developer", "unavailable")
	rule.GoalID = "*"
	write(policy, []hotmcp.Rule{rule})
	expect(blank.ID, "developer", "unavailable")
	first := expect(g.ID, "developer", "confirm")
	set(g.ID, "allow_mcp", "stale", trusted, 409)
	set(other.ID, "allow_mcp", "cross", first, 409)
	set(g.ID, "allow_mcp", "approve", first, 200)
	expect(other.ID, "developer", "confirm")
	set(g.ID, "revoke_mcp", "stop", expect(g.ID, "developer", "auto"), 200)
	paused := expect(g.ID, "developer", "paused")
	set(g.ID, "allow_mcp", "recover", paused, 200)
	active := expect(g.ID, "developer", "auto")
	if first.item.Binding == active.item.Binding {
		t.Fatal("重新授权复活旧的在途请求")
	}
	v := f.roles(g.ID, nil, 200).Versions[1]
	f.roles(g.ID, map[string]any{"action": "activate", "command_id": "review", "expected_revision": active.revision, "package_id": v.PackageID, "sha256": v.SHA256, "confirmed": true}, 200)
	expect(g.ID, "developer", "unavailable")
	rule.GoalID = other.ID
	review := rule
	review.Profession = "qa"
	write(policy, []hotmcp.Rule{rule, review})
	expect(other.ID, "qa", "confirm")
	set(other.ID, "allow_mcp", "choose", expect(other.ID, "developer", "confirm"), 200)
	expect(other.ID, "developer", "auto")
	expect(other.ID, "qa", "unavailable")
	write(source, map[string]any{})
	expect(other.ID, "developer", "unavailable")
	if requests.Load() != 0 {
		t.Fatal("查看、确认或撤销发生了工具连接")
	}
}

// 对照完整数字和标识，防止把真实调用包装成伪造的订单数、回执编号和版本号。
func TestMCPAnswerEvidence(t *testing.T) {
	const raw = "核验编号 A23F，版本 v3.11.2，剩余 321"
	const valid = "版本 v3.11.2，编号 A23F。"
	if verifiedMCPAnswer(raw, valid) != valid {
		t.Fatal("拒绝了真实回执值")
	}
	for _, s := range []string{"编号 A23E", "版本 v3.11", "剩余 32", "剩余 -321"} {
		if verifiedMCPAnswer(raw, s) != "只读回执原文 · "+raw {
			t.Fatal("未纠偏", s)
		}
	}
	if verifiedMCPAnswer("凭据 token=bad", "编号 28") != "" || verifiedMCPAnswer(raw, "依据 · 不存在的工具") != "" {
		t.Fatal("模型或回执越过纯文本边界")
	}
}
