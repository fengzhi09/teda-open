package tui

import (
	"context"
	"fmt"
	"strings"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"

	"teda/internal/uiprotocol"
)

// boardDocsState 保存单个已绑定套件目标的受控只读资料目录与正文视图状态。
// 客户端不自定来源与授权，仅向后台 ui.board.get(docs) 透传目标版本、查询词与后台签发的 Ref。
type boardDocsState struct {
	backTo    boardScreen
	goalID    string
	goalRev   uint64
	goalTitle string
	suiteID   string
	suiteRev  string
	suiteName string

	searchInput textinput.Model
	query       string

	items   []uiprotocol.BoardDocItem
	cursor  int
	offset  int
	loading bool
	loaded  bool
	errText string

	reading     bool
	readLoading bool
	readRef     string
	readItem    *uiprotocol.BoardDocItem
	body        string
	bodyY       int
	readErr     string

	gen    int
	cancel context.CancelFunc
}

func newBoardDocsState() boardDocsState {
	return boardDocsState{
		backTo:      boardScreenMain,
		searchInput: newBoardInput("输入关键词搜索资料（空为全部）", 256),
	}
}

func (d *boardDocsState) selectedItem() (uiprotocol.BoardDocItem, bool) {
	return atVal(d.items, d.cursor)
}

func (m *model) cancelBoardDocs() {
	d := &m.board.docs
	cancelSlot(&d.cancel)
	d.gen++
	d.loading, d.readLoading = false, false
}

// clearBoardDocs 取消在途资料请求并清空所有目录、正文与错误，防止切目标或修订变化后残留过期内容。
func (m *model) clearBoardDocs() {
	m.cancelBoardDocs()
	d := &m.board.docs
	d.searchInput.SetValue("")
	d.searchInput.Blur()
	d.goalID, d.goalRev, d.goalTitle = "", 0, ""
	d.suiteID, d.suiteRev, d.suiteName = "", "", ""
	d.query, d.items, d.cursor, d.offset = "", nil, 0, 0
	d.loaded, d.errText = false, ""
	d.reading, d.readRef, d.readItem = false, "", nil
	d.body, d.bodyY, d.readErr = "", 0, ""
}

func (m *model) closeBoardDocs() {
	back := m.board.docs.backTo
	if back != boardScreenDetail {
		back = boardScreenMain
	}
	m.clearBoardDocs()
	m.board.screen = back
	m.board.notice = "已返回看板，未修改目标状态。"
}

func (m *model) boardDocsGoalValid() (uiprotocol.BoardGoal, bool) {
	d := &m.board.docs
	g, ok := m.selectedBoardGoal()
	if !ok || d.goalID == "" || g.ID != d.goalID || g.Revision != d.goalRev {
		return uiprotocol.BoardGoal{}, false
	}
	if g.Suite == nil || g.Suite.SuiteID != d.suiteID || g.Suite.SuiteRevision != d.suiteRev {
		return uiprotocol.BoardGoal{}, false
	}
	if g.Status == "canceled" || g.Status == "completed" {
		return uiprotocol.BoardGoal{}, false
	}
	return g, true
}

func (m *model) guardBoardDocsAfterRefresh() {
	if m.board.docs.goalID == "" {
		return
	}
	if _, ok := m.boardDocsGoalValid(); ok {
		return
	}
	wasDocs := m.board.screen == boardScreenDocs
	m.clearBoardDocs()
	if wasDocs {
		m.board.screen = boardScreenMain
		m.board.notice = "目标状态、修订或套件绑定已变化，已清空原资料视图并返回看板。"
	}
}

// openBoardDocs 进入当前选中目标的受控资料目录；仅目标已绑定套件且未关闭时可用。
func (m *model) openBoardDocs(backTo boardScreen) tea.Cmd {
	g, ok := m.requireBoardGoal("按 d 查看目标资料")
	if !ok {
		return nil
	}
	if g.Status == "canceled" || g.Status == "completed" {
		m.board.notice = "已结束或已取消的目标不能查看套件资料。"
		return nil
	}
	if g.Suite == nil {
		m.board.notice = "请先按 u 为当前目标选用预置套件（或按 r 查建议），再按 d 查看目标资料。"
		return nil
	}
	if backTo != boardScreenDetail {
		backTo = boardScreenMain
	}
	m.blurBoardInputs()
	m.clearBoardDocs()
	d := &m.board.docs
	d.backTo = backTo
	d.goalID, d.goalRev, d.goalTitle = g.ID, g.Revision, g.Title
	d.suiteID, d.suiteRev = g.Suite.SuiteID, g.Suite.SuiteRevision
	d.suiteName = firstNonEmpty(g.Suite.Name, g.Suite.SuiteID)
	m.board.screen = boardScreenDocs
	d.searchInput.Focus()
	return tea.Batch(textinput.Blink, m.startBoardDocsList(""))
}

func (m *model) startBoardDocsList(query string) tea.Cmd {
	g, ok := m.boardDocsGoalValid()
	if !ok {
		m.clearBoardDocs()
		m.board.screen = boardScreenMain
		m.board.notice = "目标状态或修订已变化，请重新选中目标后按 d 查看资料。"
		return nil
	}
	d := &m.board.docs
	q := strings.TrimSpace(query)
	d.loading, d.readLoading, d.reading = true, false, false
	d.query, d.readRef, d.readItem, d.body, d.bodyY, d.errText, d.readErr = q, "", nil, "", 0, "", ""
	if q == "" {
		m.board.notice = fmt.Sprintf("正在读取目标 %s（r%d）的受控资料目录（只读）…", SafeText(g.ID), g.Revision)
	} else {
		m.board.notice = fmt.Sprintf("正在按「%s」过滤目标 %s（r%d）的受控资料（只读）…", lineText(q), SafeText(g.ID), g.Revision)
	}
	return m.startBoardDocsRPC(g, q, "")
}

func (m *model) startBoardDocsRead(item uiprotocol.BoardDocItem) tea.Cmd {
	g, ok := m.boardDocsGoalValid()
	if !ok {
		m.clearBoardDocs()
		m.board.screen = boardScreenMain
		m.board.notice = "目标状态或修订已变化，请重新选中目标后按 d 查看资料。"
		return nil
	}
	d := &m.board.docs
	ref := strings.TrimSpace(item.Ref)
	if ref == "" {
		d.readErr = "该资料条目缺少后台引用，无法读取正文。"
		m.board.notice = d.readErr
		return nil
	}
	d.searchInput.Blur()
	d.reading, d.readLoading, d.loading = true, true, false
	d.readRef, d.readItem, d.body, d.bodyY, d.readErr = ref, nil, "", 0, ""
	m.board.notice = fmt.Sprintf("正在按后台授权引用读取「%s」正文（只读，不修改目标状态）…", lineText(item.Title))
	return m.startBoardDocsRPC(g, "", ref)
}

func (m *model) startBoardDocsRPC(g uiprotocol.BoardGoal, query, ref string) tea.Cmd {
	d := &m.board.docs
	client, _, expectedInst, expectedWS, boundGen := m.boardBackend()
	args := uiprotocol.BoardGetArgs{
		GoalID:        g.ID,
		IncludeClosed: m.board.includeClosed,
		Docs: &uiprotocol.BoardDocsQuery{
			GoalRevision: g.Revision,
			Query:        query,
			Ref:          ref,
		},
	}
	return startSlotRPC(&d.cancel, &d.gen, callTimeout, client, uiprotocol.FuncBoardGet, args,
		func(gen int, out uiprotocol.BoardOut, err error) tea.Msg {
			return boardLoadMsg{
				gen: gen, boundGen: boundGen, expectedInst: expectedInst, expectedWS: expectedWS,
				docs: true, goalID: g.ID, goalRev: g.Revision,
				docQuery: query, docRef: ref, out: out, err: err,
			}
		})
}

func (m *model) applyBoardDocs(msg boardLoadMsg) {
	d := &m.board.docs
	if msg.gen != d.gen || msg.boundGen != m.boardBackendGen() {
		return
	}
	d.loading, d.readLoading, d.cancel = false, false, nil
	// 跨页、切目标、修订变化或已退出正文时直接忽略迟到响应，避免覆盖新视图。
	if m.mode != modeBoard || m.board.screen != boardScreenDocs {
		return
	}
	if m.board.selectedKind != "goal" || m.board.selectedGoalID != msg.goalID || d.goalID != msg.goalID || d.goalRev != msg.goalRev {
		return
	}
	if msg.docRef != "" && (!d.reading || d.readRef != msg.docRef) {
		return
	}
	if msg.err != nil {
		prefix := "查询目标资料失败"
		if msg.docRef != "" {
			prefix = "读取资料正文失败"
		}
		m.handleBoardError(prefix, msg.err)
		if msg.docRef != "" {
			d.readItem, d.body, d.bodyY, d.readErr = nil, "", 0, m.board.notice
			// 除字节预算超限（允许返回目录改选具体章节）外，撤权、修订失配或状态失效均清空目录缓存。
			if code, _, ok := uiErrCode(msg.err); !ok || code != uiprotocol.CodeBudgetExceeded {
				d.items, d.cursor, d.offset, d.loaded, d.errText = nil, 0, 0, false, m.board.notice
			}
		} else {
			d.items, d.cursor, d.offset, d.loaded, d.errText = nil, 0, 0, false, m.board.notice
			d.readItem, d.body, d.bodyY, d.reading, d.readErr = nil, "", 0, false, ""
		}
		return
	}
	if reason, bad := validateBackendIdentity(msg.expectedInst, msg.out.InstanceID, msg.expectedWS, msg.out.Workspace); bad {
		m.board.backendChanged, m.board.notice = true, reason
		d.items, d.cursor, d.offset, d.loaded, d.errText = nil, 0, 0, false, reason
		d.readItem, d.body, d.bodyY, d.reading, d.readErr = nil, "", 0, false, reason
		return
	}
	m.board.backendChanged = false
	m.syncSingleBoardGoal(msg.out, msg.goalID)
	if _, ok := m.boardDocsGoalValid(); !ok {
		m.clearBoardDocs()
		m.board.screen = boardScreenMain
		m.board.notice = "目标修订或套件绑定已变化，已忽略过期资料响应；请刷新后重新查看。"
		return
	}
	if msg.out.Docs == nil {
		errMsg := "后台未返回目标资料结果。"
		m.board.notice = errMsg
		if msg.docRef != "" {
			d.readItem, d.body, d.bodyY, d.readErr = nil, "", 0, errMsg
		} else {
			d.items, d.cursor, d.offset, d.loaded, d.errText = nil, 0, 0, false, errMsg
		}
		return
	}
	if msg.docRef == "" {
		d.items = append([]uiprotocol.BoardDocItem(nil), msg.out.Docs.Items...)
		d.cursor, d.offset, d.loaded, d.errText, d.readErr = 0, 0, true, "", ""
		d.readItem, d.body, d.bodyY, d.reading = nil, "", 0, false
		switch {
		case len(d.items) == 0 && msg.docQuery != "":
			m.board.notice = fmt.Sprintf("未找到匹配「%s」的目标资料；按 Ctrl+U 清空可查看全部。", lineText(msg.docQuery))
		case len(d.items) == 0:
			m.board.notice = "当前目标套件暂无可查看的资料条目。"
		default:
			m.board.notice = fmt.Sprintf("已列出 %d 条受控资料（只读）：↑↓ 选条目，Enter 读正文，打字搜索，Esc 返回。", len(d.items))
		}
		return
	}
	if len(msg.out.Docs.Items) != 1 || msg.out.Docs.Items[0].Ref != msg.docRef {
		d.readItem, d.body, d.bodyY = nil, "", 0
		d.readErr = "后台返回的资料条目与请求引用不一致，已忽略。"
		m.board.notice = d.readErr
		return
	}
	it := msg.out.Docs.Items[0]
	d.readItem, d.body, d.bodyY, d.readErr = &it, msg.out.Docs.Body, 0, ""
	m.board.notice = fmt.Sprintf("只读正文「%s」（来源与摘要已核对，未修改目标状态）：↑↓/PgUp/PgDn 滚动，Esc 回目录。", lineText(it.Title))
}

func (m *model) handleBoardDocsKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	d := &m.board.docs
	key := msg.String()
	if d.reading {
		switch key {
		case "esc":
			m.cancelBoardDocs()
			d.reading, d.readRef, d.readItem, d.body, d.bodyY, d.readErr = false, "", nil, "", 0, ""
			d.searchInput.Focus()
			m.board.notice = "已返回目标资料目录（↑↓ 选条目，Enter 读正文，Esc 返回看板）。"
			return m, textinput.Blink
		case "h", "f1":
			m.openBoardHelp(boardScreenDocs)
			return m, nil
		case "ctrl+r":
			if it, ok := d.selectedItem(); ok {
				return m, m.startBoardDocsRead(it)
			}
			return m, nil
		case "up", "k":
			d.bodyY = max(d.bodyY-1, 0)
		case "down", "j":
			d.bodyY++
		case "pgup":
			d.bodyY = max(d.bodyY-max(m.listHeight()-4, 1), 0)
		case "pgdown":
			d.bodyY += max(m.listHeight()-4, 1)
		}
		return m, nil
	}
	switch key {
	case "esc":
		m.closeBoardDocs()
		return m, nil
	case "f1":
		d.searchInput.Blur()
		m.openBoardHelp(boardScreenDocs)
		return m, nil
	case "ctrl+r":
		return m, m.startBoardDocsList(d.searchInput.Value())
	case "ctrl+u":
		if d.searchInput.Value() != "" || d.query != "" {
			d.searchInput.SetValue("")
			return m, m.startBoardDocsList("")
		}
		return m, nil
	case "up", "down", "pgup", "pgdown":
		if len(d.items) > 0 {
			page := max(m.listHeight()-6, 1)
			step := map[string]int{"up": -1, "down": 1, "pgup": -page, "pgdown": page}[key]
			d.cursor = clampInt(d.cursor+step, 0, len(d.items)-1)
			d.readErr = ""
		}
		return m, nil
	case "enter":
		if d.loading {
			m.board.notice = "资料目录仍在加载，请稍候。"
			return m, nil
		}
		it, ok := d.selectedItem()
		if !ok {
			m.board.notice = "当前没有可读取的资料条目；可修改关键词或按 Ctrl+U 查看全部。"
			return m, nil
		}
		return m, m.startBoardDocsRead(it)
	}
	prev := d.searchInput.Value()
	var cmd tea.Cmd
	d.searchInput, cmd = d.searchInput.Update(msg)
	if d.searchInput.Value() != prev {
		return m, tea.Batch(cmd, m.startBoardDocsList(d.searchInput.Value()))
	}
	return m, cmd
}

func (m *model) handleBoardDocsPaste(msg tea.PasteMsg) tea.Cmd {
	d := &m.board.docs
	if d.reading {
		return nil
	}
	prev := d.searchInput.Value()
	var cmd tea.Cmd
	d.searchInput, cmd = d.searchInput.Update(msg)
	if d.searchInput.Value() != prev {
		return tea.Batch(cmd, m.startBoardDocsList(d.searchInput.Value()))
	}
	return cmd
}

func (m *model) boardDocsFooter() string {
	if m.board.docs.reading {
		if m.wide() {
			return "↑↓/j k/PgUp/PgDn 滚动正文  Ctrl+R 重读  h/F1 帮助  Esc 返回资料目录"
		}
		return "↑↓/PgUp/PgDn 滚正文 Ctrl+R 重读 h 帮 Esc 回目录"
	}
	if m.wide() {
		return "输入关键词过滤  ↑↓/PgUp/PgDn 选条目  Enter 读正文  Ctrl+U 清空  Ctrl+R 刷新  F1 帮助  Esc 返回"
	}
	return "打字过滤 ↑↓ 选 Enter 读 Ctrl+U 清 Ctrl+R 刷 F1 帮 Esc 返回"
}

func docKindBadge(item uiprotocol.BoardDocItem) string {
	if strings.Contains(item.Ref, "|section|") || strings.Contains(item.Source, "#") {
		return "[章节]"
	}
	if strings.Contains(item.Ref, "|file|") {
		return "[文件]"
	}
	return "[资料]"
}

func (m *model) renderBoardDocs() (string, *tea.Cursor) {
	h, w := m.listHeight(), m.width
	if m.wide() {
		leftW := max(w*44/100, 36)
		rightW := max(w-leftW-3, 24)
		left, cur := m.renderBoardDocsListPane(leftW, h, false)
		right := m.renderBoardDocsRightPane(rightW, h)
		return joinColumns(left, right, leftW, rightW, h), cur
	}
	if m.board.docs.reading {
		return m.renderBoardDocsRightPane(w, h), nil
	}
	return m.renderBoardDocsListPane(w, h, true)
}

func (m *model) renderBoardDocsListPane(width, height int, withPreviewStrip bool) (string, *tea.Cursor) {
	d := &m.board.docs
	head := fmt.Sprintf("目标资料 · %s v%s · %d 条（只读）", lineText(d.suiteID), lineText(d.suiteRev), len(d.items))
	lines := []string{pad(head, width)}
	searchLine, cur := renderBoardInputLine("搜索：", &d.searchInput, width, len(lines), height)
	lines = append(lines, searchLine)

	var strip []string
	if withPreviewStrip && height >= 10 && len(d.items) > 0 && !d.loading && d.errText == "" {
		if it, ok := d.selectedItem(); ok {
			strip = []string{
				pad(strings.Repeat("─", width), width),
				pad("来源："+lineText(it.Source), width),
				pad("摘要："+lineText(shortDigest(it.Digest)), width),
				pad("理由："+lineText(it.Reason), width),
			}
		}
	}
	listAvail := max(height-len(lines)-len(strip), 1)
	switch {
	case d.loading:
		lines = append(lines, pad("（正在向后台查询目标授权资料…）", width))
	case d.errText != "":
		for _, l := range wrap("错误："+lineText(d.errText), max(width-2, 8)) {
			if len(lines) >= height-len(strip) {
				break
			}
			lines = append(lines, pad(" "+l, width))
		}
	case len(d.items) == 0:
		msg := "（当前套件暂无可展示的资料）"
		if d.query != "" {
			msg = "（无匹配条目，按 Ctrl+U 查看全部）"
		}
		lines = append(lines, pad(msg, width))
	default:
		d.offset = visibleOffset(d.offset, d.cursor, d.cursor, listAvail, len(d.items))
		for i := d.offset; i < len(d.items) && len(lines) < height-len(strip); i++ {
			it := d.items[i]
			row := fmt.Sprintf("%s%s %s", selectMark(i == d.cursor), docKindBadge(it), lineText(it.Title))
			lines = append(lines, pad(row, width))
		}
	}
	if len(strip) > 0 {
		for len(lines) < height-len(strip) {
			lines = append(lines, strings.Repeat(" ", width))
		}
		lines = append(lines, strip...)
	}
	return fitLines(lines, height, width), cur
}

func (m *model) renderBoardDocsRightPane(width, height int) string {
	d := &m.board.docs
	avail := max(height-1, 1)
	wrapW := max(width-2, 8)
	if !d.reading {
		title := pad("条目出处与理由（Enter 读取受控正文）", width)
		var content []string
		switch {
		case d.errText != "":
			content = wrap("【查询失败】"+lineText(d.errText), wrapW)
		case d.loading:
			content = wrap("正在读取目标资料目录…", wrapW)
		default:
			if it, ok := d.selectedItem(); ok {
				content = docMetaLines(it, wrapW)
				content = append(content, "", "按 Enter 经后台授权接口读取正文（只读，不发聊天模型，不修改目标状态）。")
				content = wrap(strings.Join(content, "\n"), wrapW)
			} else {
				content = wrap("选中左侧资料或章节后按 Enter 读取受控正文。", wrapW)
			}
		}
		out := append([]string{title}, slicePaddedLines(content, 0, avail, width, " ")...)
		return fitLines(out, height, width)
	}

	title := pad("资料正文（只读 · ↑↓/PgUp/PgDn 滚动 · Esc 回目录）", width)
	var content []string
	switch {
	case d.readLoading:
		content = wrap("正在向后台读取受控正文，请稍候…", wrapW)
	case d.readErr != "":
		content = wrap("【读取失败】"+lineText(d.readErr)+"\n\n未展示过期正文；按 Esc 返回目录重新选择，或按 Ctrl+R 重试。", wrapW)
	case d.readItem != nil:
		content = docMetaLines(*d.readItem, wrapW)
		content = append(content, strings.Repeat("─", min(wrapW, 32)))
		bodyText := strings.ReplaceAll(SafeText(d.body), "\t", "    ")
		if strings.TrimSpace(bodyText) == "" {
			content = append(content, "（该条目正文为空）")
		} else {
			content = append(content, wrap(bodyText, wrapW)...)
		}
	default:
		content = wrap("无已加载正文，按 Esc 返回资料目录。", wrapW)
	}
	d.bodyY = clampInt(d.bodyY, 0, max(len(content)-avail, 0))
	out := append([]string{title}, slicePaddedLines(content, d.bodyY, avail, width, " ")...)
	return fitLines(out, height, width)
}

func docMetaLines(it uiprotocol.BoardDocItem, wrapW int) []string {
	var b strings.Builder
	fmt.Fprintf(&b, "标题：%s %s\n", docKindBadge(it), lineText(it.Title))
	fmt.Fprintf(&b, "来源：%s\n", emptyDash(lineText(it.Source)))
	fmt.Fprintf(&b, "摘要：%s\n", emptyDash(lineText(it.Digest)))
	fmt.Fprintf(&b, "理由：%s", emptyDash(lineText(it.Reason)))
	return wrap(b.String(), wrapW)
}

var suiteArtifactLabels = map[string]string{
	"reviewable_patch@1":     "可复核补丁",
	"recommendation_draft@1": "待复核推荐草稿",
}

type suiteEffectLabel struct{ full, compact string }

var suiteEffectLabels = map[string]suiteEffectLabel{
	"read_granted_sources": {full: "读取已授权资料", compact: "读授权资料"},
	"edit_isolated_copy":   {full: "修改隔离副本", compact: "改隔离副本"},
	"test_isolated_copy":   {full: "隔离副本测试", compact: "测隔离副本"},
	"draft_for_review":     {full: "生成待复核草稿（不外发不建单）", compact: "生草稿不外发"},
}

// formatSuiteArtifact 将交付物标识转为易懂中文；非紧凑模式保留协议原始标识供核对。
func formatSuiteArtifact(artifactType string, compact bool) string {
	raw := lineText(artifactType)
	if raw == "" {
		return "未声明"
	}
	if zh, ok := suiteArtifactLabels[raw]; ok {
		if compact {
			return zh
		}
		return zh + " (" + raw + ")"
	}
	return raw
}

func formatSuiteEffectItems(effects []string, compact bool) []string {
	out := make([]string, 0, len(effects))
	for _, eff := range effects {
		raw := lineText(eff)
		if raw == "" {
			continue
		}
		if lbl, ok := suiteEffectLabels[raw]; ok {
			if compact {
				out = append(out, lbl.compact)
			} else {
				out = append(out, lbl.full+" ("+raw+")")
			}
		} else {
			out = append(out, raw)
		}
	}
	return out
}

// formatSuiteEffects 将副作用标识列表转为易懂中文，非紧凑模式逐项保留原始标识。
func formatSuiteEffects(effects []string, compact bool) string {
	items := formatSuiteEffectItems(effects, compact)
	if len(items) == 0 {
		return "未声明"
	}
	if compact {
		return strings.Join(items, "/")
	}
	return strings.Join(items, "；")
}

// suiteEffectLines 将副作用列表按项展开为易懂中文并保留原始标识，避免长行在小屏截断标识。
func suiteEffectLines(firstPrefix string, effects []string) []string {
	items := formatSuiteEffectItems(effects, false)
	if len(items) == 0 {
		return []string{firstPrefix + "未声明"}
	}
	contPrefix := strings.Repeat(" ", lipWidth(firstPrefix))
	lines := make([]string, len(items))
	for i, it := range items {
		if i == 0 {
			lines[i] = firstPrefix + it
		} else {
			lines[i] = contPrefix + it
		}
	}
	return lines
}

// suiteDetailLines 生成 V@suite 多行详情，清晰展示版本、交付物与实际副作用（保留原始标识）。
func suiteDetailLines(s uiprotocol.BoardSuiteInfo) []string {
	lines := []string{
		fmt.Sprintf("套件：%s（%s v%s · %s · %s）",
			lineText(s.Name), lineText(s.SuiteID), lineText(s.SuiteRevision), lineText(s.Mode), lineText(s.StatusLabel)),
		"交付物：" + formatSuiteArtifact(s.ArtifactType, false),
	}
	lines = append(lines, suiteEffectLines("副作用：", s.Effects)...)
	if sum := lineText(s.Summary); sum != "" {
		lines = append(lines, "简介："+sum)
	}
	return lines
}

// formatSuiteViewNotice 生成 V@suite 的状态行摘要，将边界说明前置并附带版本、交付物与副作用。
func formatSuiteViewNotice(prefix string, s uiprotocol.BoardSuiteInfo) string {
	return prefix + fmt.Sprintf("%s（%s v%s · 仅绑定不自动执行，未发送给聊天模型）· 交付物：%s · 副作用：%s",
		lineText(s.Name), lineText(s.SuiteID), lineText(s.SuiteRevision),
		formatSuiteArtifact(s.ArtifactType, false), formatSuiteEffects(s.Effects, false))
}
