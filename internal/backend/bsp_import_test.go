package backend

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"teda/internal/goalbook"
	"teda/internal/uiprotocol"
	"testing"
)

// 从受权工程网页提交同一技能的两种归属，再核对源变更、停用和移除不能污染另一个职业。
func TestBSPImportScopedRoles(t *testing.T) {
	cfg := professionConfig(t, "http://127.0.0.1:1/v1")
	f := newProfessionFixture(t, cfg)
	call := func(args map[string]any, status int) uiprotocol.BSPImportOut {
		t.Helper()
		fun := uiprotocol.FuncBSPImportRead
		if args["action"] != nil {
			fun = uiprotocol.FuncBSPImportApply
		}
		bound := map[string]any{"expected_workspace_id": f.svc.boardWorkspaceID(), "expected_backend_instance_id": f.session.InstanceID}
		for k, v := range args {
			bound[k] = v
		}
		var result uiprotocol.BSPImportOut
		if status == 200 {
			f.call(fun, bound, status, &result)
		} else {
			f.call(fun, bound, status, nil)
		}
		return result
	}
	call(map[string]any{"expected_workspace_id": "wrong", "scan": true, "local": true}, 403)
	skill := uiprotocol.BSPImportFile{Name: "SKILL.md", Text: "---\nname: checks\nprofession: qa\n---\n核实库存结果"}
	mcp := uiprotocol.BSPImportFile{Name: "mcp.json", Text: `{"mcpServers":{"reports":{"command":"ignored","env":{"API_TOKEN":"not_for_display"}},"extra":{"command":"never"}}}`}
	files := []uiprotocol.BSPImportFile{skill, mcp}
	preview := call(map[string]any{"scan": true, "files": files}, 200)
	if len(preview.Items) != 3 || len(preview.Installed) != 0 || preview.Items[0].Profession != "qa" {
		t.Fatal(preview)
	}
	selectItem := func(x uiprotocol.BSPImportItem, role string) uiprotocol.BSPImportSelection {
		return uiprotocol.BSPImportSelection{ID: x.ID, SHA256: x.SHA256, SuiteID: "teda/coding", Profession: role}
	}
	choices := []uiprotocol.BSPImportSelection{selectItem(preview.Items[0], "qa"), selectItem(preview.Items[0], "developer"), selectItem(preview.Items[2], "qa")}
	req := map[string]any{"files": files, "action": "import", "selections": choices, "confirmed": true, "expected_revision": preview.Revision, "command_id": "a1"}
	files[0].Text += " changed"
	call(req, 409)
	files[0] = skill
	saved := call(req, 200)
	if len(saved.Installed) != 3 || saved.Receipt == nil || saved.Receipt.Count != 3 {
		t.Fatal(saved)
	}
	req["command_id"] = "a2"
	call(req, 409)
	dir, _ := f.svc.professionDirectory(false)
	raw, err := os.ReadFile(filepath.Join(dir, "catalog.json"))
	if err != nil || strings.Contains(string(raw), "not_for_display") || strings.Contains(string(raw), "ignored") {
		t.Fatal("secret retained or no catalog")
	}
	var roleID, deleteID string
	for _, x := range saved.Installed {
		if x.Kind == "skill" && x.Profession == "qa" {
			roleID, deleteID = x.PackageID, x.ID
		}
	}
	_, goal := newChatProposalGoal(t, f.svc, &goalbook.SuiteBinding{SuiteID: "teda/coding", SuiteRevision: "1"})
	_, other := newChatProposalGoal(t, f.svc, &goalbook.SuiteBinding{SuiteID: "teda/customer-service", SuiteRevision: "1"})
	roles := f.roles(goal.ID, nil, 200)
	if roleID == "" || len(roles.Versions) != 4 {
		t.Fatal(roles)
	}
	activation := map[string]any{"command_id": "a3", "action": "activate", "expected_revision": roles.Revision, "confirmed": true, "package_id": roleID, "sha256": professionSHA(skill.Text)}
	f.roles(other.ID, activation, 403)
	active := f.roles(goal.ID, activation, 200)
	remove := map[string]any{"command_id": "a4", "action": "remove", "remove_ids": []string{deleteID}, "expected_revision": active.Revision, "confirmed": true}
	call(remove, 409)
	activation["action"], activation["command_id"], activation["expected_revision"] = "disable", "a5", active.Revision
	off := f.roles(goal.ID, activation, 200)
	remove["expected_revision"] = off.Revision
	call(remove, 200)
	after := call(nil, 200)
	if len(after.Installed) != 2 || len(f.roles(goal.ID, nil, 200).Versions) != 3 {
		t.Fatal(after)
	}
	// 已上传的同名 MCP 换成本机配置，不持久化环境变量值。源变化后引用立即失效。
	path := filepath.Join(t.TempDir(), "mcp.json")
	t.Setenv("TEDA_MCP_CONFIGS", path)
	t.Setenv("TEDA_SKILL_ROOTS", t.TempDir())
	if err := os.WriteFile(path, []byte(mcp.Text), 0600); err != nil {
		t.Fatal(err)
	}
	scan := call(map[string]any{"scan": true, "local": true}, 200)
	binding := selectItem(scan.Items[1], "qa")
	binding.Replace = true
	call(map[string]any{"action": "import", "local": true, "command_id": "a6", "confirmed": true, "expected_revision": after.Revision, "selections": []uiprotocol.BSPImportSelection{binding}}, 200)
	if err := os.WriteFile(path, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(call(nil, 200))
	if !strings.Contains(string(b), `"stale":true`) || strings.Contains(string(b), "not_for_display") {
		t.Fatal("未显示失效或返回敏感值")
	}
}
