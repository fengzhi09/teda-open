package tui

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"

	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

func presalesPublishedKey(store, team string) string {
	return "pub:" + strings.TrimSpace(store) + "|" + strings.TrimSpace(team)
}

func presalesCandidateKey(rootRef, subDir string) string {
	return "cand:" + strings.TrimSpace(rootRef) + "|" + strings.TrimSpace(subDir)
}

func presalesRootKey(rootRef string) string {
	return "root:" + strings.TrimSpace(rootRef)
}

func presalesModeLabel(mode string) string {
	switch strings.TrimSpace(mode) {
	case uiprotocol.PresalesModeFormal:
		return "正式单店资料"
	case uiprotocol.PresalesModeDemo:
		return "合成演示资料（非真实店铺）"
	case uiprotocol.PresalesModeNone, "":
		return "未配置（默认不回退演示）"
	default:
		return SafeText(mode)
	}
}

func presalesProblemLabel(code string) string {
	switch strings.TrimSpace(code) {
	case uiprotocol.PresalesProblemNotConfigured:
		return "尚未配置"
	case uiprotocol.PresalesProblemRevoked:
		return "已撤权或停用"
	case uiprotocol.PresalesProblemExpired:
		return "已过期"
	case uiprotocol.PresalesProblemCorrupted:
		return "文件缺失或损坏"
	case uiprotocol.PresalesProblemUnavailable:
		return "暂不可用"
	case "":
		return ""
	default:
		return SafeText(code)
	}
}

func presalesRootKindLabel(kind string) string {
	switch strings.TrimSpace(kind) {
	case uiprotocol.PresalesRootKindConfigured:
		return "宿主授权目录"
	case uiprotocol.PresalesRootKindProject:
		return "受管工程"
	case uiprotocol.PresalesRootKindProjectRead:
		return "工程只读目录"
	case uiprotocol.PresalesRootKindWorkspace:
		return "当前工作空间"
	case uiprotocol.PresalesRootKindReadRoot:
		return "授权只读目录"
	default:
		return SafeText(firstNonEmpty(kind, "受控目录"))
	}
}

func formatPresalesTime(t time.Time) string {
	if t.IsZero() {
		return "未知"
	}
	return t.Local().Format("2006-01-02 15:04:05")
}

func isPresalesCapabilityGapErr(err error) bool {
	code, _, ok := uiErrCode(err)
	if !ok {
		return false
	}
	switch code {
	case uiprotocol.CodeUnknownFunction, uiprotocol.CodeVersionUnsupported, uiprotocol.CodeCapabilityUnavailable:
		return true
	default:
		return false
	}
}

func isPresalesUnknownReceiptErr(err error) bool {
	if err == nil || backendChanged(err) {
		return false
	}
	code, _, ok := uiErrCode(err)
	if !ok {
		return true
	}
	switch code {
	case uiclient.CodeTransport, uiclient.CodeTimeout, uiclient.CodeCanceled,
		uiclient.CodeProtocol, uiclient.CodeHTTP, uiprotocol.CodeInternal:
		return true
	default:
		return false
	}
}

func shouldRefreshPresalesAfterErr(err error) bool {
	code, _, ok := uiErrCode(err)
	if !ok {
		return false
	}
	switch code {
	case uiprotocol.CodeRevisionMismatch, uiprotocol.CodeAccessDenied, uiprotocol.CodeConflict,
		uiprotocol.CodeInvalidState, uiprotocol.CodeDependencyUnavailable, uiprotocol.CodeNotFound:
		return true
	default:
		return false
	}
}

func formatPresalesError(action string, err error) string {
	if err == nil {
		return ""
	}
	code, _, ok := uiErrCode(err)
	if !ok {
		return SafeText(action) + "失败：" + SafeText(err.Error())
	}
	switch code {
	case uiprotocol.CodeVersionUnsupported:
		return SafeText(action) + "失败：当前后台视图修订不支持单店客服资料管理（需修订 2 及以上）。"
	case uiprotocol.CodeUnknownFunction, uiprotocol.CodeCapabilityUnavailable:
		return SafeText(action) + "失败：当前后台未开放该单店客服资料接口，请连接支持单店资料管理的受信后台。"
	case uiprotocol.CodeAccessDenied:
		return SafeText(action) + "被拒绝：可能处于只读模式、目录越界、主体验证不符、店铺/团队/品牌不匹配，或该资料已在远端撤权。"
	case uiprotocol.CodeRevisionMismatch:
		return SafeText(action) + "失败：生效版本或内容摘要已在远端变化，请刷新后核对最新版本再确认。"
	case uiprotocol.CodeConflict:
		return SafeText(action) + "失败：版本摘要冲突、预检后目录已变更，或命令标识冲突，请重新预检并递增版本。"
	case uiprotocol.CodeInvalidState:
		return SafeText(action) + "失败：当前状态不允许该操作（例如资料已过期或后台已关闭），不会回退演示资料。"
	case uiprotocol.CodeNotFound:
		return SafeText(action) + "未找到：当前未绑定有效正式单店资料，或所选受控子目录不存在（不会回退演示）。"
	case uiprotocol.CodeDependencyUnavailable:
		return SafeText(action) + "失败：单店资料不可用、文件缺失或完整性校验未通过（不会回退演示）。"
	case uiprotocol.CodeBudgetExceeded:
		return SafeText(action) + "失败：单店资料文件体积或条目数超出允许上限。"
	case uiprotocol.CodeInvalidArgument:
		return SafeText(action) + "失败：参数或资料格式校验未通过（请检查店铺、团队、品牌、版本及 store.json 必填字段）。"
	case uiprotocol.CodeConsentRequired:
		return SafeText(action) + "未执行：缺少用户显式确认。"
	default:
		return SafeText(action) + "失败：" + SafeText(err.Error())
	}
}

// presalesIdentityLabel 把后台签发的内部主体标识转换为可读状态，界面不展示 local-user:ws-* 等内部身份。
func presalesIdentityLabel(subject string) string {
	if strings.TrimSpace(subject) == "" {
		return "尚未绑定（按 r 刷新后由受信后台自动绑定，无需手填）"
	}
	return "受信后台已自动绑定当前工作区主体（无需手填，不在界面显示）"
}

// presalesYesNo 将布尔状态转换为可读中文，避免界面出现 true/false。
func presalesYesNo(v bool, yes, no string) string {
	if v {
		return yes
	}
	return no
}

// presalesVersionStateLabel 把版本的启用/过期状态转换为可读结论。
func presalesVersionStateLabel(v uiprotocol.PresalesStoreVersionOut) string {
	switch {
	case v.Expired:
		return "已过期（停止使用）"
	case !v.Active:
		return "未启用或已撤权"
	default:
		return "有效生效"
	}
}

// presalesMaterialsNature 说明资料来源性质，正式导入与合成演示明确区分。
func presalesMaterialsNature(m uiprotocol.GoalsStartMaterialsOut) string {
	switch {
	case m.Synthetic:
		return "合成演示，非真实店铺"
	case m.FormalImported:
		return "正式导入的真实单店资料"
	default:
		return "未导入"
	}
}

func presalesStatusShortSummary(st uiprotocol.PresalesStatusOut) string {
	roTag := ""
	if !st.Writable {
		roTag = " [只读]"
	}
	switch {
	case st.Mode == uiprotocol.PresalesModeFormal && st.Available && st.FormalImported && !st.Synthetic && st.Current != nil:
		return fmt.Sprintf("正式生效 %s/%s v%d（摘要 %s）%s",
			SafeText(st.Current.Store), SafeText(st.Current.Team), st.Current.Revision,
			SafeText(shortDigest(st.Current.SourceDigest)), roTag)
	case st.Mode == uiprotocol.PresalesModeDemo || st.Synthetic:
		return "合成演示资料（非真实店铺，仅演练）" + roTag
	case st.Mode == uiprotocol.PresalesModeFormal && !st.Available:
		prob := firstNonEmpty(presalesProblemLabel(st.ProblemCode), "不可用")
		scope := strings.Trim(strings.Join([]string{SafeText(st.ActiveStore), SafeText(st.ActiveTeam)}, "/"), "/")
		if scope != "" {
			return fmt.Sprintf("正式资料不可用（%s · %s · 不回退演示）%s", scope, prob, roTag)
		}
		return fmt.Sprintf("正式资料不可用（%s · 不回退演示）%s", prob, roTag)
	default:
		return "未配置资料（默认不回退演示）" + roTag
	}
}

func describePresalesStatusChange(prevLoaded bool, prev, cur uiprotocol.PresalesStatusOut) string {
	if !prevLoaded {
		return ""
	}
	prevRev, prevDigest := 0, ""
	if prev.Current != nil {
		prevRev, prevDigest = prev.Current.Revision, prev.Current.SourceDigest
	}
	curRev, curDigest := 0, ""
	if cur.Current != nil {
		curRev, curDigest = cur.Current.Revision, cur.Current.SourceDigest
	}
	if prev.Available && !cur.Available && cur.Mode == uiprotocol.PresalesModeFormal {
		prob := firstNonEmpty(presalesProblemLabel(cur.ProblemCode), "不可用")
		return fmt.Sprintf("检测到远端变更：原生效正式资料已不可用（%s），不会回退演示资料。", prob)
	}
	if prev.Mode != cur.Mode {
		return "检测到远端模式变更：" + presalesStatusShortSummary(cur)
	}
	if prev.ActiveStore != cur.ActiveStore || prev.ActiveTeam != cur.ActiveTeam ||
		prevRev != curRev || prevDigest != curDigest {
		return "检测到远端版本或修订已更新：" + presalesStatusShortSummary(cur)
	}
	if len(prev.PublishedStores) != len(cur.PublishedStores) {
		return fmt.Sprintf("检测到远端已发布店铺清单已更新（现 %d 项）：%s", len(cur.PublishedStores), presalesStatusShortSummary(cur))
	}
	for i := range cur.PublishedStores {
		a, b := prev.PublishedStores[i], cur.PublishedStores[i]
		if a.Store != b.Store || a.Team != b.Team || a.Revision != b.Revision || a.SourceDigest != b.SourceDigest || a.Active != b.Active || a.Expired != b.Expired {
			return fmt.Sprintf("检测到远端店铺修订已更新：%s/%s v%d", SafeText(b.Store), SafeText(b.Team), b.Revision)
		}
	}
	return ""
}

func presalesStatusMatchesVersion(st uiprotocol.PresalesStatusOut, v uiprotocol.PresalesStoreVersionOut) bool {
	if st.Current != nil && st.Current.Store == v.Store && st.Current.Team == v.Team {
		return st.Current.Revision == v.Revision && st.Current.SourceDigest == v.SourceDigest &&
			st.Current.Active == v.Active && st.Current.Expired == v.Expired
	}
	matched, ok := findVal(st.PublishedStores, func(it uiprotocol.PresalesStoreVersionOut) bool {
		return it.Store == v.Store && it.Team == v.Team
	})
	return ok && matched.Revision == v.Revision && matched.SourceDigest == v.SourceDigest &&
		matched.Active == v.Active && matched.Expired == v.Expired
}

func presalesPreservedActiveHint(ps *presalesState) string {
	if !ps.loaded {
		return ""
	}
	st := ps.status
	switch {
	case st.Mode == uiprotocol.PresalesModeFormal && st.Available && st.Current != nil && !st.Synthetic:
		return fmt.Sprintf("已保留原生效版本 %s/%s v%d", SafeText(st.Current.Store), SafeText(st.Current.Team), st.Current.Revision)
	case st.Mode == uiprotocol.PresalesModeDemo || st.Synthetic:
		return "已保留原演示模式选择"
	case st.Mode == uiprotocol.PresalesModeNone:
		return "已保持原未配置状态"
	default:
		return ""
	}
}

func presalesUnknownObservedHint(st uiprotocol.PresalesStatusOut, op presalesPendingOp) string {
	switch op.action {
	case "publish":
		if op.publishArgs == nil {
			return ""
		}
		a := op.publishArgs
		if matched, ok := findVal(st.PublishedStores, func(v uiprotocol.PresalesStoreVersionOut) bool {
			return v.Store == a.Store && v.Team == a.Team && v.Revision == a.Revision && v.SourceDigest == a.SourceDigest
		}); ok && matched.Active {
			return fmt.Sprintf("最新只读核对显示 %s/%s v%d 已入库生效；可按 k 补取原命令幂等回执，或按 K 清除待核对提示。", SafeText(a.Store), SafeText(a.Team), a.Revision)
		}
	case "select":
		if op.selectArgs == nil {
			return ""
		}
		a := op.selectArgs
		switch a.Mode {
		case uiprotocol.PresalesModeFormal:
			if st.Mode == uiprotocol.PresalesModeFormal && st.Current != nil &&
				st.Current.Store == a.Store && st.Current.Team == a.Team &&
				st.Current.Revision == a.ExpectedRevision && st.Current.SourceDigest == a.ExpectedSourceDigest {
				return fmt.Sprintf("最新只读核对显示当前已切换为 %s/%s v%d；可按 k 补取回执或按 K 清除提示。", SafeText(a.Store), SafeText(a.Team), a.ExpectedRevision)
			}
		case uiprotocol.PresalesModeDemo:
			if st.Mode == uiprotocol.PresalesModeDemo && st.Synthetic {
				return "最新只读核对显示当前已处于合成演示模式；可按 k 补取回执或按 K 清除提示。"
			}
		case uiprotocol.PresalesModeNone:
			if st.Mode == uiprotocol.PresalesModeNone {
				return "最新只读核对显示当前选择已清空；可按 k 补取回执或按 K 清除提示。"
			}
		}
	case "revoke":
		if op.revokeArgs == nil {
			return ""
		}
		a := op.revokeArgs
		_, stillExists := findVal(st.PublishedStores, func(v uiprotocol.PresalesStoreVersionOut) bool {
			return v.Store == a.Store && v.Team == a.Team && v.Revision == a.ExpectedRevision && v.SourceDigest == a.ExpectedSourceDigest
		})
		if !stillExists {
			return fmt.Sprintf("最新只读核对显示 %s/%s v%d 已不在可用列表（可能已撤权）；可按 k 补取回执或按 K 清除提示。", SafeText(a.Store), SafeText(a.Team), a.ExpectedRevision)
		}
	}
	return ""
}

// rebuildPresalesRows 按“总览 → 已发布正式单店 → 已授权目录候选”构建稳定列表，并尽量保持原选中项。
func (m *model) rebuildPresalesRows() {
	ps := &m.board.presales
	rows := make([]presalesRow, 0, 1+len(ps.status.PublishedStores)+len(ps.status.Roots)*2)

	overviewLabel := "[状态] "
	switch {
	case ps.capabilityGap != "":
		overviewLabel += "能力缺项（点此看说明）"
	case !ps.loaded:
		overviewLabel += "待同步"
	default:
		overviewLabel += presalesStatusShortSummary(ps.status)
	}
	rows = append(rows, presalesRow{
		kind:         presalesRowOverview,
		key:          "overview",
		publishedIdx: -1,
		rootIdx:      -1,
		candIdx:      -1,
		label:        overviewLabel,
	})

	for i, v := range ps.status.PublishedStores {
		tag := "可切换"
		switch {
		case v.Expired:
			tag = "已过期"
		case !v.Active:
			tag = "已停用"
		case ps.status.Mode == uiprotocol.PresalesModeFormal && ps.status.Available &&
			ps.status.ActiveStore == v.Store && ps.status.ActiveTeam == v.Team:
			tag = "生效中"
		}
		prefix := "  "
		if tag == "生效中" {
			prefix = "★ "
		}
		rows = append(rows, presalesRow{
			kind:         presalesRowPublished,
			key:          presalesPublishedKey(v.Store, v.Team),
			publishedIdx: i,
			rootIdx:      -1,
			candIdx:      -1,
			label:        fmt.Sprintf("%s[正式] %s/%s v%d [%s]", prefix, SafeText(v.Store), SafeText(v.Team), v.Revision, tag),
		})
	}

	for ri, root := range ps.status.Roots {
		rootLabel := SafeText(firstNonEmpty(root.Label, root.RootRef))
		for ci, cand := range root.Candidates {
			badge := ""
			if cand.HasCatalog {
				badge = " [含store.json]"
			}
			rows = append(rows, presalesRow{
				kind:         presalesRowCandidate,
				key:          presalesCandidateKey(root.RootRef, cand.SubDir),
				publishedIdx: -1,
				rootIdx:      ri,
				candIdx:      ci,
				label:        fmt.Sprintf("[目录] %s / %s%s", rootLabel, SafeText(cand.SubDir), badge),
			})
		}
		rows = append(rows, presalesRow{
			kind:         presalesRowRootCustom,
			key:          presalesRootKey(root.RootRef),
			publishedIdx: -1,
			rootIdx:      ri,
			candIdx:      -1,
			label:        fmt.Sprintf("[根目录] %s（%s · 自定义子目录）", rootLabel, presalesRootKindLabel(root.Kind)),
		})
	}

	ps.rows = rows
	if len(rows) == 0 {
		ps.cursor, ps.listOffset, ps.selectedKey = 0, 0, ""
		return
	}
	if ps.selectedKey != "" {
		if idx := slices.IndexFunc(rows, func(r presalesRow) bool { return r.key == ps.selectedKey }); idx >= 0 {
			ps.cursor = idx
			return
		}
	}
	ps.cursor = clampInt(ps.cursor, 0, len(rows)-1)
	ps.selectedKey = rows[ps.cursor].key
}

func (m *model) selectedPresalesRow() (presalesRow, bool) {
	return atVal(m.board.presales.rows, m.board.presales.cursor)
}

func (m *model) setPresalesCursor(idx int) {
	ps := &m.board.presales
	if len(ps.rows) == 0 {
		ps.cursor, ps.selectedKey, ps.detailY = 0, "", 0
		return
	}
	ps.cursor = clampInt(idx, 0, len(ps.rows)-1)
	ps.selectedKey = ps.rows[ps.cursor].key
	ps.detailY = 0
}

func (m *model) scrollPresalesY(y *int, key string) bool {
	page := max(m.listHeight()-3, 1)
	switch key {
	case "up", "k":
		*y = max(*y-1, 0)
	case "down", "j":
		*y++
	case "pgup":
		*y = max(*y-page, 0)
	case "pgdown":
		*y += page
	default:
		return false
	}
	return true
}

func (m *model) closeBoardPresales() tea.Cmd {
	ps := &m.board.presales
	m.blurPresalesInputs()
	cancelSlot(&ps.loadCancel)
	cancelSlot(&ps.currentCancel)
	ps.loadGen++
	ps.currentGen++
	ps.loading = false
	ps.currentLoading = false
	ps.confirm = nil
	ps.sub = presalesSubMain
	if ps.returnToChat {
		ps.returnToChat = false
		return m.returnFromBoardToChat("已返回对话界面，原草稿已保留。")
	}
	back := ps.backTo
	if back != boardScreenDetail {
		back = boardScreenMain
	}
	m.board.screen = back
	m.board.notice = "已返回看板。"
	return nil
}

func (m *model) handlePresalesKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	ps := &m.board.presales
	key := msg.String()
	if key == "ctrl+c" {
		return m, m.quit()
	}
	switch ps.sub {
	case presalesSubPreflightForm:
		return m.handlePresalesFormKey(msg)
	case presalesSubPreflightPreview:
		return m.handlePresalesPreviewKey(key)
	case presalesSubConfirm:
		return m.handlePresalesConfirmKey(key)
	default:
		return m.handlePresalesMainKey(key)
	}
}

func (m *model) handlePresalesPaste(msg tea.PasteMsg) tea.Cmd {
	ps := &m.board.presales
	if ps.sub != presalesSubPreflightForm {
		return nil
	}
	if ps.formIdx >= 0 && ps.formIdx < len(ps.formFields) {
		var cmd tea.Cmd
		ps.formFields[ps.formIdx].input, cmd = ps.formFields[ps.formIdx].input.Update(msg)
		return cmd
	}
	return nil
}

func (m *model) handlePresalesMainKey(key string) (tea.Model, tea.Cmd) {
	ps := &m.board.presales
	switch key {
	case "h", "f1":
		m.openBoardHelp(boardScreenPresales)
		return m, nil
	case "esc":
		if !m.wide() && ps.focus == presalesPaneDetail {
			ps.focus = presalesPaneList
			return m, nil
		}
		return m, m.closeBoardPresales()
	case "tab":
		ps.focus = 1 - ps.focus
		return m, nil
	case "r", "ctrl+r":
		return m, m.startPresalesStatus("正在刷新单店客服资料状态…", false)
	case "up", "k", "down", "j", "pgup", "pgdown":
		// 存在待核对操作时 k 专用于“按原命令幂等复核”，避免误把向上滚动当成复核或反之。
		if key == "k" && ps.unknownOp != nil {
			return m, m.reconcilePresalesUnknownOp()
		}
		if ps.focus == presalesPaneDetail {
			m.scrollPresalesY(&ps.detailY, key)
			return m, nil
		}
		if len(ps.rows) > 0 {
			page := max(m.listHeight()-3, 1)
			step := map[string]int{"up": -1, "k": -1, "down": 1, "j": 1, "pgup": -page, "pgdown": page}[key]
			m.setPresalesCursor(ps.cursor + step)
		}
		return m, nil
	case "K":
		if ps.unknownOp != nil {
			id := ps.unknownOp.commandID
			ps.unknownOp = nil
			ps.notice = fmt.Sprintf("已清除本地待核对提示（命令 %s 未重发）；如需核实请按 r/Ctrl+R 只读刷新。", SafeText(id))
		}
		return m, nil
	case "c":
		if ps.capabilityGap != "" {
			ps.notice = ps.capabilityGap
			return m, nil
		}
		if row, ok := m.selectedPresalesRow(); ok && row.kind == presalesRowPublished {
			if v, okV := atVal(ps.status.PublishedStores, row.publishedIdx); okV {
				return m, m.startPresalesCurrent(v.Store, v.Team)
			}
		}
		return m, m.startPresalesCurrent("", "")
	case "p":
		return m, m.openPresalesPreflightForm()
	case "u":
		m.preparePresalesSelectFormalConfirm()
		return m, nil
	case "d":
		m.preparePresalesSelectDemoConfirm()
		return m, nil
	case "0":
		m.preparePresalesSelectNoneConfirm()
		return m, nil
	case "x":
		m.preparePresalesRevokeConfirm()
		return m, nil
	case "enter":
		row, ok := m.selectedPresalesRow()
		if !ok {
			return m, nil
		}
		switch row.kind {
		case presalesRowOverview:
			if ps.capabilityGap != "" {
				ps.focus = presalesPaneDetail
				return m, nil
			}
			return m, m.startPresalesCurrent("", "")
		case presalesRowPublished:
			m.preparePresalesSelectFormalConfirm()
			return m, nil
		case presalesRowCandidate, presalesRowRootCustom:
			return m, m.openPresalesPreflightForm()
		}
	}
	return m, nil
}

func (m *model) requirePresalesWritable(action string) bool {
	ps := &m.board.presales
	if ps.backendChanged {
		ps.notice = "后台实例已变化，禁止继续提交变更；请退出后重新连接目标后台。"
		return false
	}
	if ps.capabilityGap != "" {
		ps.notice = ps.capabilityGap
		return false
	}
	if !ps.loaded {
		ps.notice = "尚未同步单店客服资料状态，请先按 r/Ctrl+R 刷新后再" + action + "。"
		return false
	}
	if ps.busy || ps.preflighting {
		ps.notice = "已有单店资料请求正在等待回执，请勿连按或重复提交。"
		return false
	}
	if ps.unknownOp != nil {
		ps.notice = fmt.Sprintf("存在结果未知的待核对命令 %s，已禁止新发写操作；请先按 r/Ctrl+R 核对状态，或按 k 以原命令复核，确认后再按 K 清除提示。",
			SafeText(ps.unknownOp.commandID))
		return false
	}
	if !ps.status.Writable {
		ps.notice = "当前工作空间为只读模式，不能执行" + action + "（仅支持查看状态与实时核验现选）。"
		return false
	}
	if strings.TrimSpace(m.presalesWorkspaceID()) == "" || m.presalesSubject() == "" {
		ps.notice = "缺少后台签发的工作区或主体身份，请先按 r/Ctrl+R 刷新后再" + action + "。"
		return false
	}
	return true
}

func (m *model) openPresalesPreflightForm() tea.Cmd {
	ps := &m.board.presales
	if !m.requirePresalesWritable("预检导入") {
		return nil
	}
	if len(ps.status.Roots) == 0 {
		ps.notice = "当前工作空间尚未登记已授权单店资料根目录，暂无可预检目录；请在受管工程或宿主配置受控目录后按 r/Ctrl+R 刷新。"
		return nil
	}

	rootIdx := 0
	subDir := "."
	storeVal, teamVal, brandsVal, revVal := "", "", "", ""
	focusIdx := 0

	if row, ok := m.selectedPresalesRow(); ok {
		switch row.kind {
		case presalesRowCandidate:
			rootIdx = clampInt(row.rootIdx, 0, len(ps.status.Roots)-1)
			if cand, okC := atVal(ps.status.Roots[rootIdx].Candidates, row.candIdx); okC {
				subDir = cand.SubDir
				focusIdx = 1 // 子目录已选好，焦点直接落在店铺标识
			}
		case presalesRowRootCustom:
			rootIdx = clampInt(row.rootIdx, 0, len(ps.status.Roots)-1)
			subDir = "."
			focusIdx = 0
		case presalesRowPublished:
			if v, okV := atVal(ps.status.PublishedStores, row.publishedIdx); okV {
				storeVal = v.Store
				teamVal = v.Team
				brandsVal = strings.Join(v.Brands, "，")
			}
			// 自动优先选含候选目录的受控根，减少手工填写
			for ri, r := range ps.status.Roots {
				if len(r.Candidates) > 0 {
					rootIdx = ri
					subDir = r.Candidates[0].SubDir
					break
				}
			}
			focusIdx = 0
		default:
			for ri, r := range ps.status.Roots {
				if len(r.Candidates) > 0 {
					rootIdx = ri
					subDir = r.Candidates[0].SubDir
					focusIdx = 1
					break
				}
			}
		}
	}

	root := ps.status.Roots[rootIdx]
	ps.formRootIdx = rootIdx
	ps.formRootRef = root.RootRef
	ps.formRootLabel = firstNonEmpty(root.Label, root.RootRef)
	ps.formRootKind = root.Kind
	ps.formPublishedCycle = 0
	ps.formScrollY = 0
	ps.errText = ""

	specs := []struct {
		key         presalesFormFieldKey
		label       string
		placeholder string
		value       string
		limit       int
	}{
		{presalesFieldSubDir, "相对子目录", "必填：受控根目录内相对路径（如 stores/shop-a-v1 或 .）", subDir, 256},
		{presalesFieldStore, "店铺标识", "必填：例如 A 或 shop-a（Ctrl+B 可复用已发布店铺）", storeVal, 64},
		{presalesFieldTeam, "团队标识", "必填：例如 T1（不含空格与路径分隔符）", teamVal, 128},
		{presalesFieldBrands, "绑定品牌", "必填：至少一个，多项用中文或英文逗号分隔", brandsVal, 240},
		{presalesFieldRevision, "预期版本", "可选正整数：留空则由后台按 store.json 自动读取", revVal, 16},
	}
	fields := make([]presalesFormField, len(specs))
	for i, sp := range specs {
		in := newBoardInput(sp.placeholder, sp.limit)
		if sp.value != "" {
			in.SetValue(sp.value)
		}
		fields[i] = presalesFormField{key: sp.key, label: sp.label, input: in}
	}
	ps.formFields = fields
	ps.formIdx = clampInt(focusIdx, 0, len(fields)-1)
	ps.formFields[ps.formIdx].input.Focus()
	ps.formFields[ps.formIdx].input.CursorEnd()
	ps.sub = presalesSubPreflightForm
	ps.notice = "填写或核对单店资料预检信息（不填内部 ID；只读预检不改生效资料）：Enter 预检，Ctrl+D 换授权根目录，Ctrl+B 复用已发布店铺，Esc 取消。"
	return textinput.Blink
}

func (m *model) cyclePresalesFormRoot() {
	ps := &m.board.presales
	if len(ps.status.Roots) <= 1 {
		ps.notice = "当前仅有一个已授权受控根目录。"
		return
	}
	ps.formRootIdx = (ps.formRootIdx + 1) % len(ps.status.Roots)
	root := ps.status.Roots[ps.formRootIdx]
	ps.formRootRef = root.RootRef
	ps.formRootLabel = firstNonEmpty(root.Label, root.RootRef)
	ps.formRootKind = root.Kind
	if len(root.Candidates) > 0 {
		ps.setFormFieldVal(presalesFieldSubDir, root.Candidates[0].SubDir)
	}
	ps.notice = fmt.Sprintf("已切换授权根目录：%s（%s）", SafeText(ps.formRootLabel), presalesRootKindLabel(ps.formRootKind))
}

func (m *model) fillPresalesFormFromPublished() {
	ps := &m.board.presales
	if len(ps.status.PublishedStores) == 0 {
		ps.notice = "当前尚无已发布正式单店可复用。"
		return
	}
	idx := ps.formPublishedCycle % len(ps.status.PublishedStores)
	v := ps.status.PublishedStores[idx]
	ps.formPublishedCycle = (idx + 1) % len(ps.status.PublishedStores)
	ps.setFormFieldVal(presalesFieldStore, v.Store)
	ps.setFormFieldVal(presalesFieldTeam, v.Team)
	ps.setFormFieldVal(presalesFieldBrands, strings.Join(v.Brands, "，"))
	ps.setFormFieldVal(presalesFieldRevision, "")
	ps.notice = fmt.Sprintf("已复用已发布店铺 %s/%s（当前 v%d，版本留空按 store.json 自动读取）。", SafeText(v.Store), SafeText(v.Team), v.Revision)
}

func (ps *presalesState) formFieldVal(key presalesFormFieldKey) string {
	for i := range ps.formFields {
		if ps.formFields[i].key == key {
			return strings.TrimSpace(ps.formFields[i].input.Value())
		}
	}
	return ""
}

func (ps *presalesState) setFormFieldVal(key presalesFormFieldKey, val string) {
	for i := range ps.formFields {
		if ps.formFields[i].key == key {
			ps.formFields[i].input.SetValue(val)
			ps.formFields[i].input.CursorEnd()
			return
		}
	}
}

func (m *model) handlePresalesFormKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	ps := &m.board.presales
	key := msg.String()
	switch key {
	case "esc":
		m.blurPresalesInputs()
		ps.sub = presalesSubMain
		ps.notice = "已取消预检表单，未发起任何读取或修改。"
		return m, nil
	case "ctrl+d":
		m.cyclePresalesFormRoot()
		return m, nil
	case "ctrl+b":
		m.fillPresalesFormFromPublished()
		return m, nil
	case "tab", "down", "shift+tab", "up":
		if len(ps.formFields) > 1 {
			ps.formFields[ps.formIdx].input.Blur()
			ps.formIdx = (ps.formIdx + stepDir(key == "shift+tab" || key == "up") + len(ps.formFields)) % len(ps.formFields)
			ps.formFields[ps.formIdx].input.Focus()
			ps.formFields[ps.formIdx].input.CursorEnd()
		}
		return m, textinput.Blink
	case "enter":
		return m, m.submitPresalesPreflightForm()
	}
	if ps.formIdx >= 0 && ps.formIdx < len(ps.formFields) {
		var cmd tea.Cmd
		ps.formFields[ps.formIdx].input, cmd = ps.formFields[ps.formIdx].input.Update(msg)
		return m, cmd
	}
	return m, nil
}

func (m *model) submitPresalesPreflightForm() tea.Cmd {
	ps := &m.board.presales
	if !m.requirePresalesWritable("只读预检") {
		return nil
	}
	subDir := ps.formFieldVal(presalesFieldSubDir)
	store := ps.formFieldVal(presalesFieldStore)
	team := ps.formFieldVal(presalesFieldTeam)
	brands := splitBoardList(ps.formFieldVal(presalesFieldBrands))
	revRaw := ps.formFieldVal(presalesFieldRevision)

	if subDir == "" {
		ps.notice = "请填写受控根目录下的相对子目录（如 stores/shop-a-v1 或 .）。"
		return nil
	}
	if strings.HasPrefix(subDir, "/") || strings.HasPrefix(subDir, "\\") ||
		strings.HasPrefix(subDir, "~") || strings.Contains(subDir, "..") || strings.Contains(subDir, "\\") {
		ps.notice = "相对子目录不合法：禁止绝对路径、主目录、反斜杠或 .. 越界跳转。"
		return nil
	}
	if store == "" {
		ps.notice = "店铺标识（store）不能为空。"
		return nil
	}
	if team == "" || strings.ContainsAny(team, " \t/\\") || strings.Contains(team, "..") {
		ps.notice = "团队标识（team）必填且不能含空格、斜杠或 ..。"
		return nil
	}
	if len(brands) == 0 {
		ps.notice = "必须至少填写一个绑定品牌（多个品牌可用逗号分隔）。"
		return nil
	}
	revision := 0
	if revRaw != "" {
		parsed, err := strconv.Atoi(revRaw)
		if err != nil || parsed <= 0 {
			ps.notice = "预期版本必须是正整数，或留空由后台按 store.json 自动读取。"
			return nil
		}
		revision = parsed
	}

	args := uiprotocol.PresalesPreflightArgs{
		ExpectedBackendInstanceID: m.boardInstanceID(),
		ExpectedWorkspaceID:       m.presalesWorkspaceID(),
		ExpectedSubject:           m.presalesSubject(),
		RootRef:                   ps.formRootRef,
		SubDir:                    subDir,
		Store:                     store,
		Team:                      team,
		Brands:                    brands,
		Revision:                  revision,
	}
	return m.startPresalesPreflight(args, ps.formRootLabel)
}

func (m *model) handlePresalesPreviewKey(key string) (tea.Model, tea.Cmd) {
	ps := &m.board.presales
	switch key {
	case "esc":
		ps.sub = presalesSubMain
		ps.notice = "已返回单店资料主视图（尚未发布，原生效资料不变）。"
		return m, nil
	case "e":
		if len(ps.formFields) > 0 {
			ps.sub = presalesSubPreflightForm
			ps.formIdx = clampInt(ps.formIdx, 0, len(ps.formFields)-1)
			ps.formFields[ps.formIdx].input.Focus()
			ps.notice = "可修改预检参数后按 Enter 重新预检，Esc 取消。"
			return m, textinput.Blink
		}
		return m, m.openPresalesPreflightForm()
	case "r", "ctrl+r":
		if ps.preflightArgs != nil {
			return m, m.startPresalesPreflight(*ps.preflightArgs, ps.preflightRootLabel)
		}
		return m, nil
	case "p", "enter":
		m.preparePresalesPublishConfirm()
		return m, nil
	case "h", "f1":
		m.openBoardHelp(boardScreenPresales)
		return m, nil
	default:
		m.scrollPresalesY(&ps.previewY, key)
		return m, nil
	}
}

func (m *model) preparePresalesPublishConfirm() {
	ps := &m.board.presales
	if !m.requirePresalesWritable("发布单店资料") {
		return
	}
	if ps.preflightOut == nil {
		ps.notice = "尚未完成预检，请先选择受控目录执行预检。"
		return
	}
	rep := ps.preflightOut.Preflight
	if rep.Expired {
		ps.notice = "预检资料已超过有效期，禁止发布；请重新采集后再预检。"
		return
	}
	if rep.Conflict {
		ps.notice = "预检发现同版本号摘要冲突，禁止发布；请递增版本号后重新预检。"
		return
	}
	if ps.preflightStale {
		ps.notice = firstNonEmpty(ps.preflightStaleReason, "预检报告已落后于远端最新修订，请按 r 重新预检后再发布。")
		return
	}
	if rep.Revision <= 0 || strings.TrimSpace(rep.SourceDigest) == "" || strings.TrimSpace(rep.PreflightDigest) == "" {
		ps.notice = "预检报告缺少版本或校验摘要，请按 r 重新预检。"
		return
	}

	args := uiprotocol.PresalesPublishArgs{
		ExpectedBackendInstanceID: m.boardInstanceID(),
		ExpectedWorkspaceID:       m.presalesWorkspaceID(),
		ExpectedSubject:           m.presalesSubject(),
		Confirmed:                 true,
		RootRef:                   ps.preflightOut.RootRef,
		SubDir:                    ps.preflightOut.SubDir,
		Store:                     rep.Store,
		Team:                      rep.Team,
		Brands:                    slices.Clone(rep.Brands),
		Revision:                  rep.Revision,
		SourceDigest:              rep.SourceDigest,
		PreflightDigest:           rep.PreflightDigest,
	}
	summary := []string{
		"资料类型：正式单店资料（绝非合成演示；仅用于待人工审核草稿，不自动外发、不建单）",
		fmt.Sprintf("工作区：%s · 操作身份：%s", SafeText(firstNonEmpty(ps.status.Workspace.Label, ps.status.Workspace.WorkspaceID)), presalesIdentityLabel(ps.status.Subject)),
		fmt.Sprintf("受控来源：%s / %s", SafeText(firstNonEmpty(ps.preflightRootLabel, ps.preflightOut.RootRef)), SafeText(ps.preflightOut.SubDir)),
		fmt.Sprintf("目标绑定：店铺 %s · 团队 %s · 品牌 %s · 版本 v%d（%s）",
			SafeText(rep.Store), SafeText(rep.Team), SafeText(strings.Join(rep.Brands, "、")), rep.Revision, SafeText(firstNonEmpty(rep.Currency, "未标币种"))),
		fmt.Sprintf("商品与话术：商品 %d 款 · 指南 %d 条 · 价格未知 %d · 库存未知 %d · 无货 %d · 下架 %d",
			rep.ProductCount, rep.GuideCount, rep.UnknownPrice, rep.UnknownStock, rep.OutOfStock, rep.OffSale),
		fmt.Sprintf("来源与时效：%s · 采集 %s · 有效期至 %s", SafeText(rep.Source), formatPresalesTime(rep.CollectedAt), formatPresalesTime(rep.ExpiresAt)),
		fmt.Sprintf("核验摘要：源摘要 %s（预检凭证由受信后台签发并绑定本次预检，不在界面显示）", SafeText(shortDigest(rep.SourceDigest))),
		"发布前当前状态：" + presalesStatusShortSummary(ps.status),
		"安全边界：发布原子切换当前生效版本；若发布失败或校验不通过，绝不改变上一有效版本。",
	}
	if len(rep.Warnings) > 0 || len(rep.DuplicateSKUs) > 0 || len(rep.MissingGuides) > 0 || len(rep.MixedCurrency) > 0 {
		summary = append(summary, fmt.Sprintf("异常提醒：重复SKU %d · 缺失指南 %d · 混币种 %d · 告警 %d（请确认已审阅预检详情）",
			len(rep.DuplicateSKUs), len(rep.MissingGuides), len(rep.MixedCurrency), len(rep.Warnings)))
	}
	ps.confirm = &presalesConfirmSpec{
		kind:        presalesConfirmPublish,
		title:       "确认发布正式单店客服资料",
		summary:     summary,
		backTo:      presalesSubPreflightPreview,
		publishArgs: &args,
	}
	ps.confirmY = 0
	ps.sub = presalesSubConfirm
	ps.notice = "请核对店铺、团队、品牌、版本与预检摘要，按 y/Enter 确认发布，Esc 取消。"
}

func (m *model) preparePresalesSelectFormalConfirm() {
	ps := &m.board.presales
	if !m.requirePresalesWritable("切换正式单店资料") {
		return
	}
	row, ok := m.selectedPresalesRow()
	if !ok || row.kind != presalesRowPublished {
		ps.notice = "请先按 ↑↓ 选中“已发布正式单店”列表中的具体店铺版本再切换。"
		return
	}
	v, ok := atVal(ps.status.PublishedStores, row.publishedIdx)
	if !ok {
		ps.notice = "未找到选中的已发布店铺版本，请按 r/Ctrl+R 刷新。"
		return
	}
	if v.Expired {
		ps.notice = fmt.Sprintf("店铺 %s/%s v%d 已过期，禁止切换启用；请重新采集预检并发布新版本。", SafeText(v.Store), SafeText(v.Team), v.Revision)
		return
	}
	if !v.Active {
		ps.notice = fmt.Sprintf("店铺 %s/%s v%d 已停用或已撤权，不能切换启用。", SafeText(v.Store), SafeText(v.Team), v.Revision)
		return
	}

	args := uiprotocol.PresalesSelectArgs{
		ExpectedBackendInstanceID: m.boardInstanceID(),
		ExpectedWorkspaceID:       m.presalesWorkspaceID(),
		ExpectedSubject:           m.presalesSubject(),
		Confirmed:                 true,
		Mode:                      uiprotocol.PresalesModeFormal,
		Store:                     v.Store,
		Team:                      v.Team,
		ExpectedRevision:          v.Revision,
		ExpectedSourceDigest:      v.SourceDigest,
		AllowSyntheticDemo:        false,
	}
	summary := []string{
		"目标模式：【正式单店资料】（非合成演示，仅生成待人工审核草稿，不自动外发）",
		fmt.Sprintf("工作区：%s · 操作身份：%s", SafeText(firstNonEmpty(ps.status.Workspace.Label, ps.status.Workspace.WorkspaceID)), presalesIdentityLabel(ps.status.Subject)),
		"切换前现选：" + presalesStatusShortSummary(ps.status),
		fmt.Sprintf("切换目标：店铺 %s · 团队 %s · 版本 v%d · 品牌 %s",
			SafeText(v.Store), SafeText(v.Team), v.Revision, SafeText(strings.Join(v.Brands, "、"))),
		fmt.Sprintf("来源与时效：%s · 摘要 %s · 有效期至 %s", SafeText(v.Source), SafeText(shortDigest(v.SourceDigest)), formatPresalesTime(v.ExpiresAt)),
		"保护机制：按版本与源摘要校验；若目标在远端已撤权、过期或修订漂移，切换将被拒绝并保留切换前有效版本。",
	}
	ps.confirm = &presalesConfirmSpec{
		kind:       presalesConfirmSelectFormal,
		title:      "确认切换正式单店客服资料",
		summary:    summary,
		backTo:     presalesSubMain,
		selectArgs: &args,
	}
	ps.confirmY = 0
	ps.sub = presalesSubConfirm
	ps.notice = "请核对切换目标与版本摘要，按 y/Enter 确认切换，Esc 取消。"
}

func (m *model) preparePresalesSelectDemoConfirm() {
	ps := &m.board.presales
	if !m.requirePresalesWritable("启用合成演示模式") {
		return
	}
	if !ps.status.SuiteAuthorized {
		ps.notice = "预置客服套件当前未获授权或已停用，无法启用演示模式。"
		return
	}
	args := uiprotocol.PresalesSelectArgs{
		ExpectedBackendInstanceID: m.boardInstanceID(),
		ExpectedWorkspaceID:       m.presalesWorkspaceID(),
		ExpectedSubject:           m.presalesSubject(),
		Confirmed:                 true,
		Mode:                      uiprotocol.PresalesModeDemo,
		AllowSyntheticDemo:        true,
	}
	summary := []string{
		"警告：本操作将把当前工作空间切换为【合成演示资料（非真实店铺）】。",
		"严格区分：合成演示资料仅用于离线演练，绝不代表真实店铺的商品、价格、库存或售后政策，也不会自动发送消息或建单。",
		fmt.Sprintf("工作区：%s · 操作身份：%s", SafeText(firstNonEmpty(ps.status.Workspace.Label, ps.status.Workspace.WorkspaceID)), presalesIdentityLabel(ps.status.Subject)),
		"切换前现选：" + presalesStatusShortSummary(ps.status),
		"双重确认：请先按空格勾选下方“已知晓这是合成演示资料，绝非真实店铺”，再按 y/Enter 确认。",
	}
	ps.confirm = &presalesConfirmSpec{
		kind:       presalesConfirmSelectDemo,
		title:      "双重确认：启用合成演示资料（非真实店铺）",
		summary:    summary,
		backTo:     presalesSubMain,
		demoAck:    false,
		selectArgs: &args,
	}
	ps.confirmY = 0
	ps.sub = presalesSubConfirm
	ps.notice = "启用合成演示需双重确认：先按空格勾选已知晓非真实店铺，再按 y/Enter 确认，Esc 取消。"
}

func (m *model) preparePresalesSelectNoneConfirm() {
	ps := &m.board.presales
	if !m.requirePresalesWritable("清空资料选择") {
		return
	}
	args := uiprotocol.PresalesSelectArgs{
		ExpectedBackendInstanceID: m.boardInstanceID(),
		ExpectedWorkspaceID:       m.presalesWorkspaceID(),
		ExpectedSubject:           m.presalesSubject(),
		Confirmed:                 true,
		Mode:                      uiprotocol.PresalesModeNone,
	}
	summary := []string{
		"动作：清空当前工作空间的活动客服资料选择，回到【未配置】状态。",
		fmt.Sprintf("工作区：%s · 操作身份：%s", SafeText(firstNonEmpty(ps.status.Workspace.Label, ps.status.Workspace.WorkspaceID)), presalesIdentityLabel(ps.status.Subject)),
		"清空前现选：" + presalesStatusShortSummary(ps.status),
		"说明：清空选择不会自动回退到演示资料，也不会删除已发布的正式单店版本（可随时重新切换或撤权）。",
	}
	ps.confirm = &presalesConfirmSpec{
		kind:       presalesConfirmSelectNone,
		title:      "确认清空当前客服资料选择",
		summary:    summary,
		backTo:     presalesSubMain,
		selectArgs: &args,
	}
	ps.confirmY = 0
	ps.sub = presalesSubConfirm
	ps.notice = "确认后将清空当前活动资料选择，按 y/Enter 确认，Esc 取消。"
}

func (m *model) preparePresalesRevokeConfirm() {
	ps := &m.board.presales
	if !m.requirePresalesWritable("撤销单店资料授权") {
		return
	}
	var target *uiprotocol.PresalesStoreVersionOut
	if row, ok := m.selectedPresalesRow(); ok && row.kind == presalesRowPublished {
		if v, okV := atVal(ps.status.PublishedStores, row.publishedIdx); okV {
			cp := v
			target = &cp
		}
	} else if ps.status.Mode == uiprotocol.PresalesModeFormal && ps.status.Current != nil {
		cp := *ps.status.Current
		target = &cp
	}
	if target == nil {
		ps.notice = "请先选中“已发布正式单店”列表中的具体店铺版本，或确保当前存在已生效的正式单店资料再执行撤权。"
		return
	}

	args := uiprotocol.PresalesRevokeArgs{
		ExpectedBackendInstanceID: m.boardInstanceID(),
		ExpectedWorkspaceID:       m.presalesWorkspaceID(),
		ExpectedSubject:           m.presalesSubject(),
		Confirmed:                 true,
		Store:                     target.Store,
		Team:                      target.Team,
		ExpectedRevision:          target.Revision,
		ExpectedSourceDigest:      target.SourceDigest,
		RevokeStoreWide:           false,
	}
	summary := []string{
		"警告：撤权立即生效，后台重启不会恢复，且绝不会自动回退到合成演示资料或其他店铺！",
		fmt.Sprintf("工作区：%s · 操作身份：%s", SafeText(firstNonEmpty(ps.status.Workspace.Label, ps.status.Workspace.WorkspaceID)), presalesIdentityLabel(ps.status.Subject)),
		fmt.Sprintf("撤权目标：店铺 %s · 团队 %s · 当前生效版本 v%d", SafeText(target.Store), SafeText(target.Team), target.Revision),
		fmt.Sprintf("源摘要：%s · 品牌：%s", SafeText(shortDigest(target.SourceDigest)), SafeText(strings.Join(target.Brands, "、"))),
		"核对约束：后台会实时核对当前版本与源摘要，若另一端已更新版本或已撤权，本次操作不会盲目执行。",
		"撤权范围：按 w 可在“仅该团队（默认）”与“整店全部团队”之间切换。",
	}
	ps.confirm = &presalesConfirmSpec{
		kind:            presalesConfirmRevoke,
		title:           "确认撤销单店客服资料授权",
		summary:         summary,
		backTo:          presalesSubMain,
		revokeStoreWide: false,
		revokeArgs:      &args,
	}
	ps.confirmY = 0
	ps.sub = presalesSubConfirm
	ps.notice = "请核对店铺、团队、版本与摘要；按 w 切换撤权范围，按 y/Enter 确认撤权，Esc 取消。"
}

func (m *model) handlePresalesConfirmKey(key string) (tea.Model, tea.Cmd) {
	ps := &m.board.presales
	c := ps.confirm
	if c == nil {
		ps.sub = presalesSubMain
		return m, nil
	}
	if ps.busy {
		if key == "esc" {
			ps.notice = "正在等待后台回执，请勿重复提交；稍候片刻或按 Ctrl+C 退出。"
		}
		return m, nil
	}
	switch key {
	case "esc", "n":
		back := c.backTo
		ps.confirm = nil
		ps.sub = back
		ps.notice = "已取消操作，未提交任何变更。"
		return m, nil
	case "space", " ":
		if c.kind == presalesConfirmSelectDemo {
			c.demoAck = !c.demoAck
			if c.demoAck {
				ps.notice = "已勾选已知晓合成演示非真实店铺，按 y/Enter 确认启用，Esc 取消。"
			} else {
				ps.notice = "已取消勾选；启用合成演示必须先按空格勾选已知晓非真实店铺。"
			}
		}
		return m, nil
	case "w":
		if c.kind == presalesConfirmRevoke && c.revokeArgs != nil {
			c.revokeStoreWide = !c.revokeStoreWide
			c.revokeArgs.RevokeStoreWide = c.revokeStoreWide
			if c.revokeStoreWide {
				ps.notice = "已切换为【整店全部团队撤权】，按 y/Enter 确认，Esc 取消。"
			} else {
				ps.notice = "已切换为【仅撤权该团队】（默认范围），按 y/Enter 确认，Esc 取消。"
			}
		}
		return m, nil
	case "y", "enter":
		if c.kind == presalesConfirmSelectDemo && !c.demoAck {
			ps.notice = "启用合成演示需要双重确认：请先按空格勾选“已知晓合成演示非真实店铺”，再按 y/Enter。"
			return m, nil
		}
		return m, m.submitPresalesConfirm()
	default:
		m.scrollPresalesY(&ps.confirmY, key)
		return m, nil
	}
}

func (m *model) submitPresalesConfirm() tea.Cmd {
	ps := &m.board.presales
	c := ps.confirm
	if c == nil {
		return nil
	}
	switch c.kind {
	case presalesConfirmPublish:
		if c.publishArgs != nil {
			return m.startPresalesPublish(*c.publishArgs, false)
		}
	case presalesConfirmSelectFormal, presalesConfirmSelectDemo, presalesConfirmSelectNone:
		if c.selectArgs != nil {
			return m.startPresalesSelect(*c.selectArgs, false)
		}
	case presalesConfirmRevoke:
		if c.revokeArgs != nil {
			return m.startPresalesRevoke(*c.revokeArgs, false)
		}
	}
	ps.confirm = nil
	ps.sub = presalesSubMain
	ps.notice = "确认信息不完整，未提交。"
	return nil
}
