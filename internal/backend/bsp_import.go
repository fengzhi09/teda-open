package backend

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	"teda/internal/bspimport"
	"teda/internal/uiprotocol"
)

const maxBSPItems = 500

func bspImportRoute(write bool) routeHandler {
	return func(ctx context.Context, s *Service, raw []byte, base baseArgsView) (any, *uiprotocol.Problem) {
		keys := []string{"api_version", "request_id", "expected_workspace_id", "expected_backend_instance_id", "local", "files"}
		if write {
			keys = append(keys, "action", "command_id", "expected_revision", "confirmed", "selections", "remove_ids")
		} else {
			keys = append(keys, "scan", "suggest", "suggest_ids")
		}
		var a uiprotocol.BSPImportArgs
		if len(raw) > 1<<20 || !validRequestKeys(raw, keys) || decodeArgs(raw, &a) != nil {
			return nil, taskInvalid("请检查导入文件及请求字段，单次请求上限 1 MiB。")
		}
		b, ok := ctx.Value(webProjectReadBindingKey{}).(webProjectReadBinding)
		if !ok || b.scope == "" || b.active == nil || !b.active() || clientChannelOf(ctx) != "web" || len(s.cfg.AllowFiles) != 0 || b.workspaceID == "" || b.workspaceID != s.boardWorkspaceID() || b.workspaceID != a.ExpectedWorkspaceID || b.instanceID != s.instanceID || b.instanceID != a.ExpectedBackendInstanceID {
			return nil, problem(uiprotocol.CodeAccessDenied, "请在当前已授权工程打开套件管理器。", false)
		}
		if p := s.guardBoardWritable(); p != nil {
			return nil, p
		}
		if write {
			if !a.Confirmed || !validGoalTurnCommandID(a.CommandID) || a.ExpectedRevision == 0 {
				return nil, taskInvalid("请先核对条目和目的地，明确确认本次操作。")
			}
			add := a.Action == "import" && len(a.Selections) > 0 && len(a.RemoveIDs) == 0 && (a.Local || len(a.Files) > 0)
			remove := a.Action == "remove" && len(a.RemoveIDs) > 0 && len(a.Selections) == 0 && !a.Local && len(a.Files) == 0
			if (!add && !remove) || len(a.Selections)+len(a.RemoveIDs) > maxBSPItems {
				return nil, taskInvalid("每批只能导入或移除 1 至 500 个子项。")
			}
		} else if !a.Scan && (a.Local || len(a.Files) > 0 || a.Suggest) {
			return nil, taskInvalid("请选择来源并明确发起预览。")
		}
		if len(a.SuggestIDs) > 24 || (a.SuggestIDs != nil && (!a.Suggest || len(a.SuggestIDs) == 0)) {
			return nil, taskInvalid("请选择 1 至 24 个需要本机推荐的来源。")
		}
		out, p := s.bspImport(ctx, b, a)
		if p != nil {
			return nil, p
		}
		if !b.active() {
			return nil, problem(uiprotocol.CodeBackendChanged, "工程会话已切换，请重新查看导入状态。", false)
		}
		return withBase(out, base, s.instanceID), nil
	}
}

// 本地扩展按工程内可见套件分组。预设和用户登记的岗位都可复用，不改动发布清单。
func importDestinations(inv uiprotocol.BSPInventory, c professionCatalog) []bspimport.Destination {
	var result []bspimport.Destination
	seen := map[[2]string]bool{}
	for _, r := range slices.Concat(inv.Presets, inv.Releases) {
		suite := r.PublisherID + "/" + r.SuiteID
		name := r.Name
		if name == "" {
			name = suite
		}
		add := func(role, label string) {
			key := [2]string{suite, role}
			if role != "" && !seen[key] {
				result = append(result, bspimport.Destination{SuiteID: suite, SuiteName: name, Profession: role, Name: label})
				seen[key] = true
			}
		}
		switch suite {
		case uiprotocol.SuiteCodingID:
			add("delivery-review", "软件交付复核")
			add("developer", "软件开发")
			add("qa", "软件测试")
		case uiprotocol.SuiteCustomerServiceID:
			add("presales", "售前接待")
			add("support", "售后支持")
			add("merchandising", "商品运营")
		default:
			if r.Profession == "" {
				add("general", "通用岗位")
			} else {
				add(r.Profession, r.Profession)
			}
		}
		for _, v := range c.Versions {
			if strings.HasPrefix(v.PackageID, "role-") {
				add(v.PackageID, v.Name)
			}
		}
	}
	return result
}

func (s *Service) bspImport(ctx context.Context, b webProjectReadBinding, a uiprotocol.BSPImportArgs) (uiprotocol.BSPImportOut, *uiprotocol.Problem) {
	var out uiprotocol.BSPImportOut
	workspace := s.cfg.Workspace
	inv, p := s.bspInventory(ctx, b.workspaceID)
	if p != nil {
		return out, p
	}
	var scanned bspimport.Result
	var err error
	if a.Scan || a.Action == "import" {
		files := make([]bspimport.File, 0, len(a.Files))
		for _, file := range a.Files {
			files = append(files, bspimport.File(file))
		}
		scanned, err = bspimport.Scan(ctx, workspace, files, a.Local)
		if err != nil {
			return out, taskInvalid("来源不可读、文件名无效或超过 768 KiB，请重新选择。")
		}
		for i := range scanned.Items {
			x := &scanned.Items[i]
			if x.Kind == "skill" && x.Status != "disabled" && !validProfessionText(x.Text) {
				x.Status, x.Reason = "disabled", "技能正文过长或含敏感内容，已阻止导入。"
			}
		}
	}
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
	dest := importDestinations(inv, c)
	model, available := s.professionModel()
	if available {
		out.Model = model.Model
	}
	if a.Scan {
		var local *bspimport.LocalModel
		if available && a.Suggest {
			local = &bspimport.LocalModel{BaseURL: model.BaseURL, Name: model.Model, CompletePinnedStructured: s.chat.CompletePinnedStructured}
		}
		if p := suggestImports(ctx, &scanned, dest, a.SuggestIDs, local); p != nil {
			return out, p
		}
	}
	if !b.active() || ctx.Err() != nil {
		return out, problem(uiprotocol.CodeBackendChanged, "工程会话已变化，请重新预览。", false)
	}
	if write {
		if p := c.changeImports(a, dir, scanned.Items, dest); p != nil {
			return out, p
		}
	}
	out.WorkspaceID, out.Revision = b.workspaceID, c.Revision
	out.Items = []uiprotocol.BSPImportItem{}
	out.Installed = []uiprotocol.BSPImportItem{}
	out.Warnings = append([]string{}, scanned.Warnings...)
	out.Destinations = []uiprotocol.BSPImportDestination{}
	for _, d := range dest {
		out.Destinations = append(out.Destinations, uiprotocol.BSPImportDestination(d))
	}
	out.Receipt = c.LastImport
	if a.Scan {
		for _, x := range scanned.Items {
			item := importSummary(x)
			item.ID, item.SuiteID, item.Profession = x.ID, x.SuiteID, x.Profession
			item.Description, item.Status, item.Reason = x.Description, x.Status, x.Reason
			out.Items = append(out.Items, item)
		}
	}
	var current map[string]string
	for _, record := range c.Imports {
		item := record.Item
		if item.Local && item.Kind == "mcp" {
			if current == nil {
				current = map[string]string{}
				local, _ := bspimport.LocalMCP(ctx, workspace)
				for _, x := range local.Items {
					if x.Status != "disabled" {
						current[x.ID] = x.SHA256
					}
				}
			}
			item.Stale = current[record.SourceID] != item.SHA256
		}
		out.Installed = append(out.Installed, item)
	}
	if raw, err := json.Marshal(out); err != nil || len(raw) > 1000<<10 {
		return out, problem(uiprotocol.CodeBudgetExceeded, "套件结果过大，请减少本批来源后再试。", false)
	}
	if write {
		if !b.active() || ctx.Err() != nil {
			return out, problem(uiprotocol.CodeBackendChanged, "工程会话已变化，操作未提交。", false)
		}
		if p := writeProfessionCatalog(dir, c); p != nil {
			return out, p
		}
	}
	return out, nil
}

func importSummary(x bspimport.Item) uiprotocol.BSPImportItem {
	return uiprotocol.BSPImportItem{SHA256: x.SHA256, Kind: x.Kind, Name: x.Name, Source: x.Source, Local: x.Local, Transport: x.Transport, EnvKeys: x.EnvKeys}
}

// Tag-only matching is local. Only the chosen batch is sent to the local model.
func suggestImports(ctx context.Context, r *bspimport.Result, dest []bspimport.Destination, ids []string, model *bspimport.LocalModel) *uiprotocol.Problem {
	if len(ids) == 0 {
		r.Warnings = append(r.Warnings, bspimport.Suggest(ctx, r.Items, dest, model)...)
		return nil
	}
	bspimport.Suggest(ctx, r.Items, dest, nil)
	pos := map[string]int{}
	for i, x := range r.Items {
		pos[x.ID] = i
	}
	batch := make([]bspimport.Item, 0, len(ids))
	for _, id := range ids {
		i, ok := pos[id]
		if !ok {
			return problem(uiprotocol.CodeRevisionMismatch, "请求归组的条目已变化或重复，请刷新。", false)
		}
		batch = append(batch, r.Items[i])
		delete(pos, id)
	}
	r.Warnings = append(r.Warnings, bspimport.Suggest(ctx, batch, dest, model)...)
	for _, item := range batch {
		for i := range r.Items {
			if r.Items[i].ID == item.ID {
				r.Items[i] = item
				break
			}
		}
	}
	return nil
}
