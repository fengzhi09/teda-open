package backend

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"teda/internal/bspimport"
	"teda/internal/goalbook"
	"teda/internal/uiprotocol"
)

// 来源 ID 仅用于主机重新定位依赖。目标子项 ID 不随更新改变，也不暴露主机路径。
type bspImportRecord struct {
	Generation uint64                   `json:"generation,omitempty"`
	SourceID   string                   `json:"source_id"`
	Item       uiprotocol.BSPImportItem `json:"item"`
}

type bspRole struct{ suite, profession string }

func (r bspRole) key() string { return r.suite + "\x00" + r.profession }
func (r bspRole) slot(kind, name string) string {
	return professionSHA(r.key() + "\x00" + kind + "\x00" + strings.ToLower(name))
}

func (c *professionCatalog) changeImports(a uiprotocol.BSPImportArgs, dir string, items []bspimport.Item, dest []bspimport.Destination) *uiprotocol.Problem {
	if _, exists := c.Commands[a.CommandID]; exists {
		return problem(uiprotocol.CodeConflict, "该确认已处理，请刷新导入清单。", false)
	}
	if a.ExpectedRevision != c.Revision {
		return problem(uiprotocol.CodeRevisionMismatch, "职业包或套件子项已更新，请刷新后再确认。", false)
	}
	roles := map[bspRole]bspimport.Destination{}
	for _, d := range dest {
		roles[bspRole{d.SuiteID, d.Profession}] = d
	}
	sources := map[string]bspimport.Item{}
	for _, item := range items {
		if item.Status == "ready" || item.Status == "conflict" {
			sources[item.ID] = item
		}
	}
	entries := map[string]bspImportRecord{}
	for _, e := range c.Imports {
		entries[e.Item.ID] = e
	}
	changed := map[bspRole]bool{}
	fresh := map[string]string{}
	for _, id := range a.RemoveIDs {
		prior, ok := entries[id]
		if !ok {
			return taskInvalid("移除项不存在或重复，请刷新清单。")
		}
		if prior.Item.Kind == "skill" {
			changed[bspRole{prior.Item.SuiteID, prior.Item.Profession}] = true
		}
		delete(entries, id)
	}
	seen := map[string]bool{}
	for _, sel := range a.Selections {
		x, ok := sources[sel.ID]
		if !ok || x.SHA256 != sel.SHA256 {
			return problem(uiprotocol.CodeRevisionMismatch, "来源已变更、不可用或重复，请重新预览。", false)
		}
		role := bspRole{sel.SuiteID, sel.Profession}
		if _, ok := roles[role]; !ok {
			return taskInvalid("请从本工程可用的套件和职业中选择目的地。")
		}
		item := importSummary(x)
		item.ID, item.SuiteID, item.Profession = role.slot(x.Kind, x.Name), sel.SuiteID, sel.Profession
		previous, exists := entries[item.ID]
		if seen[item.ID] {
			return taskInvalid("同一职业内有同名子项，请仅选一份。")
		}
		seen[item.ID] = true
		if exists && previous.Item.SHA256 == x.SHA256 && !(x.Kind == "mcp" && x.Local && x.ID != previous.SourceID) {
			return problem(uiprotocol.CodeConflict, "同一职业已导入该版本，请取消重复项。", false)
		}
		if exists != sel.Replace {
			return problem(uiprotocol.CodeConflict, "已有同名子项或原子项已变化，请核对更新范围。", false)
		}
		entries[item.ID] = bspImportRecord{Generation: c.Revision + 1, SourceID: x.ID, Item: item}
		if x.Kind == "skill" {
			if !validProfessionText(x.Text) || professionSHA(x.Text) != x.SHA256 {
				return taskInvalid("技能内容未通过核对。")
			}
			changed[role] = true
			fresh[x.SHA256] = x.Text
		}
	}
	if len(entries) > maxBSPItems {
		return problem(uiprotocol.CodeBudgetExceeded, "本工程最多保留 500 个子项，请先移除不需要的条目。", false)
	}
	// 待启用指引必须由确认过的完整内容生成。已被其他目标使用的版本不得随此次操作静默改变。
	for _, record := range c.Imports {
		e := record.Item
		if e.Kind != "skill" || !changed[bspRole{e.SuiteID, e.Profession}] {
			continue
		}
		for _, b := range c.Bindings {
			if b.Version.PackageID == e.PackageID {
				return problem(uiprotocol.CodeConflict, "该职业的导入指引正在使用，请先在相关目标的职业包中停用，再修改该组技能。", false)
			}
		}
	}
	c.Imports = nil
	for _, id := range slices.Sorted(maps.Keys(entries)) {
		c.Imports = append(c.Imports, entries[id])
	}
	for role := range changed {
		if p := c.packSkills(dir, role, roles[role], fresh); p != nil {
			return p
		}
	}
	for _, text := range fresh {
		if storeProfessionText(dir, text) != nil {
			return professionStoreProblem()
		}
	}
	c.Revision++
	c.Commands[a.CommandID] = "bsp_" + a.Action
	c.LastImport = &uiprotocol.BSPImportReceipt{CommandID: a.CommandID, Action: a.Action, Count: len(a.Selections) + len(a.RemoveIDs)}
	return nil
}

// 同职业内只合并完整文档，超过单份职业包上限时分卷。所有正文按摘要去重。
// 内容先写入私有不可变文件，只有目录原子替换成功才对当前工程可见。
func (c *professionCatalog) packSkills(dir string, role bspRole, d bspimport.Destination, fresh map[string]string) *uiprotocol.Problem {
	var volume int
	var batch []*uiprotocol.BSPImportItem
	var body string
	flush := func() *uiprotocol.Problem {
		if len(batch) == 0 {
			return nil
		}
		if d.Name == "" {
			return taskInvalid("该套件已不可用，请完整移除其职业分组。")
		}
		volume++
		packageID := fmt.Sprintf("bsp-%s-%d", professionSHA(role.key())[:24], volume)
		sum := professionSHA(body)
		v := c.find(packageID, sum)
		if v == nil {
			if len(c.Versions) >= maxProfessionVersions {
				return problem(uiprotocol.CodeBudgetExceeded, "职业包版本已达上限，未导入此次选择。", false)
			}
			if !validProfessionText(body) || storeProfessionText(dir, body) != nil {
				return professionStoreProblem()
			}
			label := []rune(d.SuiteName + " · " + d.Name)
			name := strings.ReplaceAll(string(label[:min(len(label), 68)]), "/", "·")
			if volume > 1 {
				name += fmt.Sprintf(" · %d", volume)
			}
			if !validProfessionName(name) {
				return taskInvalid("职业名称无法用于本地指引，请重新选择。")
			}
			n := uint64(1)
			for _, old := range c.Versions {
				if old.PackageID == packageID {
					n = max(n, old.Version+1)
				}
			}
			c.Versions = append(c.Versions, uiprotocol.ProfessionVersion{PackageID: packageID, Name: name, Source: "SKILL.md", Version: n, SHA256: sum, CreatedAt: time.Now().UTC().Format(time.RFC3339)})
			v = &c.Versions[len(c.Versions)-1]
		}
		for _, e := range batch {
			e.PackageID, e.PackageVersion = packageID, v.Version
		}
		body, batch = "", nil
		return nil
	}
	for i := range c.Imports {
		e := &c.Imports[i].Item
		if e.Kind != "skill" || e.SuiteID != role.suite || e.Profession != role.profession {
			continue
		}
		text, ok := fresh[e.SHA256]
		if !ok {
			var err error
			text, err = readProfessionText(dir, uiprotocol.ProfessionVersion{SHA256: e.SHA256})
			if err != nil {
				return professionStoreProblem()
			}
		}
		const sep = "\n\n---\n\n"
		if len(body)+len(sep)+len(text) > maxProfessionBytes {
			if p := flush(); p != nil {
				return p
			}
		}
		if len(batch) > 0 {
			body += sep
		}
		body += text
		batch = append(batch, e)
	}
	return flush()
}

func (c *professionCatalog) importRole(v uiprotocol.ProfessionVersion) (bspRole, bool) {
	for _, e := range c.Imports {
		if e.Item.PackageID == v.PackageID && e.Item.PackageVersion == v.Version {
			return bspRole{e.Item.SuiteID, e.Item.Profession}, true
		}
	}
	return bspRole{}, false
}

func (s *Service) matchesImportScope(c professionCatalog, goalID string, v uiprotocol.ProfessionVersion) bool {
	if !strings.HasPrefix(v.PackageID, "bsp-") {
		return true
	}
	role, ok := c.importRole(v)
	if !ok {
		return false
	}
	goal, err := goalbook.ReadWorkspaceGoal(s.boardStateBaseDir(), s.boardWorkspaceID(), goalID, s.cfg.BoardOptions...)
	return err == nil && goal.Suite != nil && goal.Suite.SuiteID == role.suite
}
