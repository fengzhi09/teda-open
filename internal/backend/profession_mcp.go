package backend

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"

	"teda/internal/goalbook"
	"teda/internal/hotmcp"
	"teda/internal/uiprotocol"
)

// 对目标/子项的显式停用保留到本人恢复。授权还须绑定精确版本和宿主策略。
// Generation 让停用后立即恢复也不会复活旧的在途请求。
type mcpRoleGrant struct {
	Pin        string `json:"pin,omitempty"`
	Generation uint64 `json:"generation"`
}

type roleToolSet struct {
	view            uiprotocol.ProfessionMCP
	scope           hotmcp.Scope
	tools           []hotmcp.Tool
	pin, receiptKey string
	grant           mcpRoleGrant
}

func mcpEntryKey(goal, id string) string { return professionSHA(goal + "\x00" + id) }

func mcpDigest(fields ...any) string {
	data, _ := json.Marshal(fields)
	return professionSHA(string(data))
}

// 只核对授权和导入清单，不连接服务。每轮新读，投影和实际准入走同一个判定。
func (s *Service) roleTools(ctx context.Context, c professionCatalog, goalID string) []roleToolSet {
	if !slices.ContainsFunc(c.Imports, func(r bspImportRecord) bool { return r.Item.Kind == "mcp" }) {
		return nil
	}
	ws := s.boardWorkspaceID()
	model, local := s.professionModel()
	g, err := goalbook.ReadWorkspaceGoal(s.boardStateBaseDir(), ws, goalID, s.cfg.BoardOptions...)
	stamp := ""
	if err == nil && g.Suite != nil {
		stamp, err = s.chatGoalSuiteStamp(ctx, g)
	}
	binding, bound := c.Bindings[goalID]
	role := binding.Version.PackageID
	if strings.HasPrefix(role, "bsp-") {
		r, ok := c.importRole(binding.Version)
		role = r.profession
		if !ok || g.Suite == nil || r.suite != g.Suite.SuiteID {
			role = ""
		}
	}
	names := map[bspRole]string{}
	for _, d := range importDestinations(uiprotocol.BSPInventory{Presets: bspPresets()}, c) {
		names[bspRole{d.SuiteID, d.Profession}] = d.Name
	}
	var sets []roleToolSet
	roles := map[string]bool{}
	chosen := ""
	for _, r := range c.Imports {
		x := r.Item
		if x.Kind != "mcp" {
			continue
		}
		key := mcpEntryKey(goalID, x.ID)
		entry := roleToolSet{grant: c.MCPGrants[key], scope: hotmcp.Scope{WorkspaceID: ws, GoalID: goalID, SuiteID: x.SuiteID, Profession: x.Profession, SourceID: r.SourceID, SHA256: x.SHA256, Name: x.Name}}
		v := &entry.view
		*v = uiprotocol.ProfessionMCP{ID: x.ID, Name: x.Name, SuiteID: x.SuiteID, Profession: x.Profession, RoleName: names[bspRole{x.SuiteID, x.Profession}], Status: "unavailable", Tools: []string{}}
		entry.receiptKey = mcpDigest(key, r.Generation)
		if last, ok := c.MCPReceipts[entry.receiptKey]; ok {
			v.Last = &last
		}
		switch {
		case !x.Local:
			v.Reason = "上传的是依赖声明，请先绑定本机配置。"
		case !local:
			v.Reason = "仅限本机独立 L3 模型。"
		case g.ID != goalID || g.Status != goalbook.GoalActive || g.DeletedAt != nil || g.PendingQuestion != nil || s.guardBoardWritable() != nil || len(s.cfg.AllowFiles) != 0:
			v.Reason = "目标当前不能使用工具。"
		case g.Suite == nil || g.Suite.SuiteID != x.SuiteID:
			v.Reason = "请先为目标选用对应的业务套件。"
		case err != nil || stamp == "" || stamp == "unavailable" || v.RoleName == "":
			v.Reason = "业务套件、版本或职业授权不可用。"
		case bound && (role != x.Profession || binding.Model != professionModelID(model)):
			v.Reason = "当前启用的职业或模型与这一授权不符。"
		default:
			entry.tools = hotmcp.Available(ctx, s.cfg.Workspace, entry.scope)
			if len(entry.tools) == 0 {
				v.Reason = "本机来源已变化，或宿主未核准该版本的只读工具。"
				break
			}
			for _, t := range entry.tools {
				v.Tools = append(v.Tools, t.Name)
			}
			entry.pin = mcpDigest(c.Scope, entry.scope, r.Generation, g.SpecRevision, g.Suite, hex.EncodeToString([]byte(stamp)), binding, professionModelID(model), entry.tools)
			v.Binding = mcpDigest(entry.pin, entry.grant.Generation, g.Revision)
			roles[x.Profession] = true
			if entry.grant.Pin == entry.pin {
				chosen = x.Profession
			}
		}
		sets = append(sets, entry)
	}
	for i := range sets {
		e := &sets[i]
		v := &e.view
		if v.Binding == "" {
			continue
		}
		switch {
		case chosen != "" && chosen != v.Profession:
			v.Binding, v.Reason = "", "请先停用本目标已授权的其他职业工具。"
		case e.grant.Generation > 0 && e.grant.Pin == "":
			v.Status, v.Reason = "paused", "本目标已停用，恢复后下轮按需生效。"
		case e.grant.Pin == e.pin:
			v.Status, v.Reason = "auto", "已确认本目标的只读范围，按需调用。"
		case e.grant.Generation > 0:
			v.Status, v.Reason = "confirm", "授权范围或版本已变化，请重新核对。"
		case len(roles) > 1 && chosen == "":
			v.Status, v.Reason = "confirm", "有多个可选职业，请为当前目标确认本项的职业。"
		case slices.ContainsFunc(e.tools, func(t hotmcp.Tool) bool { return !t.ExactGoal }):
			v.Status, v.Reason = "confirm", "宿主已限定只读工具，请为本目标确认一次。"
		default:
			v.Status, v.Reason = "auto", "宿主已为本目标和职业明确核准，按需调用。"
		}
	}
	return sets
}

func (s *Service) decideMCP(ctx context.Context, b webProjectReadBinding, a uiprotocol.ProfessionArgs, dir string, c *professionCatalog) *uiprotocol.Problem {
	if _, ok := c.Commands[a.CommandID]; ok {
		return problem(uiprotocol.CodeConflict, "操作已处理，请刷新职业包。", false)
	}
	for _, e := range s.roleTools(ctx, *c, a.GoalID) {
		v := e.view
		if v.ID != a.MCPID || v.Binding == "" || v.Binding != a.MCPBinding {
			continue
		}
		grant := mcpRoleGrant{Generation: c.Revision + 1}
		if a.Action == "allow_mcp" && (v.Status == "paused" || v.Status == "confirm") {
			grant.Pin = e.pin
		} else if a.Action != "revoke_mcp" || v.Status != "auto" {
			break
		}
		if !b.active() || ctx.Err() != nil {
			break
		}
		if c.MCPGrants == nil {
			c.MCPGrants = map[string]mcpRoleGrant{}
		}
		c.MCPGrants[mcpEntryKey(a.GoalID, v.ID)] = grant
		c.Commands[a.CommandID] = a.Action
		c.Revision++
		return writeProfessionCatalog(dir, *c)
	}
	return problem(uiprotocol.CodeConflict, "当前目标的工具授权已变化或不可用，请重新核对。", false)
}
