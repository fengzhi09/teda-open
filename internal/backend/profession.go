package backend

import (
	"context"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"teda/internal/goalbook"
	"teda/internal/l3model"
	"teda/internal/uiprotocol"
)

// A role never follows an adviser switch to a remote provider. Model calls retain
// their credentials inside the conversation owner.
func (s *Service) professionModel() (l3model.ModelConfig, bool) {
	cfg := s.chat.L3Config()
	u, err := url.Parse(cfg.Model.BaseURL)
	if err != nil || cfg.Mode != l3model.ModeIndependent || u.Scheme != "http" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" ||
		(u.Hostname() != "127.0.0.1" && u.Hostname() != "::1") {
		return l3model.ModelConfig{}, false
	}
	port, err := strconv.Atoi(u.Port())
	return cfg.Model, err == nil && port > 0 && port <= 65535
}

func professionModelID(m l3model.ModelConfig) string {
	return professionSHA(m.Model + "\x00" + m.BaseURL)
}

func professionRoute(write bool) routeHandler {
	fields := []string{"api_version", "request_id", "expected_backend_instance_id", "expected_workspace_id", "goal_id", "package_id", "sha256"}
	if write {
		fields = append(fields, "command_id", "action", "expected_revision", "confirmed", "name", "text", "source", "suite", "cases", "run_id", "mcp_id", "mcp_binding")
	}
	return func(ctx context.Context, s *Service, raw []byte, base baseArgsView) (any, *uiprotocol.Problem) {
		var a uiprotocol.ProfessionArgs
		if !validRequestKeys(raw, fields) || decodeArgs(raw, &a) != nil {
			return nil, taskInvalid("职业包请求字段无效或重复。")
		}
		b, ok := ctx.Value(webProjectReadBindingKey{}).(webProjectReadBinding)
		if !ok || clientChannelOf(ctx) != "web" || len(s.cfg.AllowFiles) > 0 || b.workspaceID != s.boardWorkspaceID() ||
			a.ExpectedWorkspaceID == "" || b.workspaceID != a.ExpectedWorkspaceID || b.instanceID != s.instanceID || !b.active() {
			return nil, problem(uiprotocol.CodeAccessDenied, "请在已授权的工程网页内管理职业包。", false)
		}
		if a.ExpectedBackendInstanceID == "" || a.ExpectedBackendInstanceID != s.instanceID {
			return nil, problem(uiprotocol.CodeBackendChanged, "后台已切换，请重新打开职业包。", false)
		}
		if a.GoalID == "" || strings.TrimSpace(a.GoalID) != a.GoalID || validateChatGoalIDArg(a.GoalID) != nil {
			return nil, taskInvalid("请选择当前工程的目标。")
		}
		if write && (!a.Confirmed || !validGoalTurnCommandID(a.CommandID) || a.Action == "") {
			return nil, taskInvalid("请先核对并明确确认本次职业包操作。")
		}
		if prob := s.guardBoardWritable(); prob != nil {
			return nil, prob
		}
		if p := s.guardGoalNotTrashed(a.GoalID); p != nil {
			return nil, p
		}
		g, err := goalbook.ReadWorkspaceGoal(s.boardStateBaseDir(), b.workspaceID, a.GoalID, s.cfg.BoardOptions...)
		if err != nil {
			return nil, boardProblem(err)
		}
		if a.Action == "activate" && g.Status != goalbook.GoalActive && g.Status != goalbook.GoalDraft {
			return nil, problem(uiprotocol.CodeInvalidState, "仅可为当前可用目标启用职业包。", false)
		}
		out, p := s.professions(ctx, b, a)
		if p != nil {
			return nil, p
		}
		if !b.active() {
			return nil, problem(uiprotocol.CodeBackendChanged, "工程网页会话已变化。", false)
		}
		return withBase(out, base, s.instanceID), nil
	}
}

func (s *Service) professions(ctx context.Context, b webProjectReadBinding, a uiprotocol.ProfessionArgs) (uiprotocol.ProfessionOut, *uiprotocol.Problem) {
	var out uiprotocol.ProfessionOut
	write := a.Action != ""
	dir, err := s.professionDirectory(write)
	if err != nil {
		return out, professionStoreProblem()
	}
	if write {
		lock, p := lockProfessionCatalog(ctx, dir)
		if p != nil {
			return out, p
		}
		defer lock.Close()
	}
	c, err := readProfessionCatalog(dir)
	if err != nil {
		return out, professionStoreProblem()
	}
	if !b.active() || ctx.Err() != nil {
		return out, problem(uiprotocol.CodeBackendChanged, "工程网页会话已变化。", false)
	}
	if write && c.Revision != a.ExpectedRevision {
		return out, problem(uiprotocol.CodeRevisionMismatch, "职业包或绑定已变更，请刷新后核对。", false)
	}
	model, available := s.professionModel()
	if available {
		out.Model = model.Model
	}
	if (a.Action == "activate" || a.Action == "evaluate") && !available {
		return out, problem(uiprotocol.CodeCapabilityUnavailable, "请先配置独立本机 L3 回环模型，再启用或评测职业包。", false)
	}
	var selected uiprotocol.ProfessionVersion
	var text string
	mcpDecision := a.Action == "allow_mcp" || a.Action == "revoke_mcp"
	if mcpDecision && (a.PackageID != "" || a.SHA256 != "" || a.MCPID == "" || a.MCPBinding == "") ||
		!mcpDecision && (a.MCPID != "" || a.MCPBinding != "") {
		return out, taskInvalid("请核对当前目标的工具和授权范围。")
	}
	if a.SHA256 != "" || a.Action == "activate" || a.Action == "disable" || a.Action == "evaluate" {
		v := c.find(a.PackageID, a.SHA256)
		if v == nil || (write && a.PackageID == "") {
			return out, taskInvalid("请重新选择同一职业包及其确切版本。")
		}
		selected = *v
		if a.Action != "disable" && strings.HasPrefix(v.PackageID, "bsp-") {
			if _, ok := c.importRole(*v); !ok {
				return out, taskInvalid("该批技能已移除或已更新，请刷新职业包。")
			}
			if a.Action == "activate" && !s.matchesImportScope(c, a.GoalID, *v) {
				return out, problem(uiprotocol.CodeAccessDenied, "请先为目标选择与导入指引相同的业务套件，再启用此职业包。", false)
			}
		}
		if a.Action != "disable" {
			text, err = readProfessionText(dir, *v)
			if err != nil {
				return out, professionStoreProblem()
			}
		}
	}
	if a.Action == "" {
		out.Text = text
	}
	if a.Action != "import" && (a.Text != "" || a.Name != "" || a.Source != "") ||
		a.Action != "evaluate" && (a.Suite != "" || a.Cases != nil) || a.Action != "cancel" && a.RunID != "" {
		return out, taskInvalid("职业包操作与输入参数不匹配。")
	}
	switch a.Action {
	case "", "evaluate", "cancel":
	case "allow_mcp", "revoke_mcp":
		if p := s.decideMCP(ctx, b, a, dir, &c); p != nil {
			return out, p
		}
	case "import", "activate", "disable":
		if prob := c.apply(dir, a, selected, model); prob != nil {
			return out, prob
		}
	default:
		return out, taskInvalid("未登记的职业包操作。")
	}
	goalDir := filepath.Join(dir, professionSHA(a.GoalID))
	if err := privateProfessionDir(goalDir, a.Action == "evaluate"); err != nil {
		return out, professionStoreProblem()
	}
	evals, p := s.professionEvaluations(ctx, goalDir, a, selected, text)
	if p != nil {
		return out, p
	}
	if a.Action == "import" {
		for _, v := range c.Versions {
			if v.SHA256 == professionSHA(a.Text) && strings.EqualFold(v.Name, a.Name) {
				out.Imported = &v
				break
			}
		}
	}
	out.Evaluations = evals
	for _, set := range s.roleTools(ctx, c, a.GoalID) {
		out.MCP = append(out.MCP, set.view)
	}
	out.WorkspaceID = b.workspaceID
	out.GoalID = a.GoalID
	out.Revision = c.Revision
	for _, v := range c.Versions {
		if _, ok := c.importRole(v); ok || !strings.HasPrefix(v.PackageID, "bsp-") {
			out.Versions = append(out.Versions, v)
		}
	}
	if active, ok := c.Bindings[a.GoalID]; ok {
		out.Active = &active.Version
		if !s.matchesImportScope(c, a.GoalID, active.Version) {
			out.BindingError = "目标套件已变化，请停用该组指引后重新选择。"
		}
		if !available || active.Model != professionModelID(model) {
			out.BindingError = "本机模型已变化，旧绑定已暂停。请停用后重新核对。"
		}
	}
	if last, ok := c.LastUsed[a.GoalID]; ok {
		out.LastUsed = &last
	}
	return out, nil
}

func (c *professionCatalog) apply(dir string, a uiprotocol.ProfessionArgs, selected uiprotocol.ProfessionVersion, model l3model.ModelConfig) *uiprotocol.Problem {
	if _, used := c.Commands[a.CommandID]; used {
		return problem(uiprotocol.CodeConflict, "该操作编号已使用，请刷新职业包。", false)
	}
	switch a.Action {
	case "import":
		if strings.HasPrefix(a.PackageID, "bsp-") {
			return taskInvalid("请通过 BSP 管理器更新导入的技能。")
		}
		if a.SHA256 != "" || !validProfessionName(a.Name) || !validProfessionName(a.Source) || len(a.Source) > 120 || !strings.EqualFold(filepath.Ext(a.Source), ".md") || !validProfessionText(a.Text) {
			return taskInvalid("请选择 UTF-8 Markdown 文件，检查文件名、岗位名称及正文。正文不能空白、含控制字符或凭据，最多 32 KiB。")
		}
		id := a.PackageID
		next := uint64(1)
		for _, v := range c.Versions {
			if v.PackageID == id {
				if v.Name != a.Name {
					return taskInvalid("更新版本须保持原职业包名称。")
				}
				next = max(next, v.Version+1)
			} else if strings.EqualFold(v.Name, a.Name) {
				if v.SHA256 == professionSHA(a.Text) {
					return nil
				}
				return problem(uiprotocol.CodeConflict, "已有同名职业包，请打开该包导入新版本。", false)
			}
		}
		if id != "" && next == 1 {
			return taskInvalid("未找到要更新的职业包。")
		}
		if id == "" {
			id = "role-" + professionSHA(a.Name)[:24]
		}
		if c.find(id, professionSHA(a.Text)) != nil {
			return nil
		}
		if len(c.Versions) >= maxProfessionVersions {
			return problem(uiprotocol.CodeBudgetExceeded, "职业包版本数量已达上限。", false)
		}
		if err := storeProfessionText(dir, a.Text); err != nil {
			return professionStoreProblem()
		}
		c.Versions = append(c.Versions, uiprotocol.ProfessionVersion{PackageID: id, Name: a.Name, Version: next, SHA256: professionSHA(a.Text), Source: a.Source, CreatedAt: time.Now().UTC().Format(time.RFC3339)})
	case "activate":
		c.Bindings[a.GoalID] = professionBinding{Version: selected, Model: professionModelID(model), Generation: c.Revision + 1}
	case "disable":
		if c.Bindings[a.GoalID].Version != selected {
			return problem(uiprotocol.CodeConflict, "请核对当前目标实际绑定的版本。", false)
		}
		delete(c.Bindings, a.GoalID)
	}
	c.Revision++
	c.Commands[a.CommandID] = a.Action
	return writeProfessionCatalog(dir, *c)
}
