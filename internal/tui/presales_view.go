package tui

import (
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"

	"teda/internal/uiprotocol"
)

func (m *model) presalesHeader() string {
	ps := &m.board.presales
	ws := firstNonEmpty(
		SafeText(ps.status.Workspace.Label),
		SafeText(m.board.data.WorkspaceLabel),
		SafeText(m.boardCaps().WorkspaceLabel),
		"当前工作区",
	)
	modeBadge := "待同步"
	switch {
	case ps.capabilityGap != "":
		modeBadge = "能力缺项"
	case ps.loaded:
		modeBadge = presalesStatusShortSummary(ps.status)
	case m.boardCaps().Presales != nil:
		modeBadge = presalesModeLabel(m.boardCaps().Presales.Mode)
	}
	head := fmt.Sprintf("TEDA 单店客服资料 · %s", modeBadge)
	if m.wide() {
		head = fmt.Sprintf("TEDA 单店客服资料管理 · %s · %s", ws, modeBadge)
	}
	switch {
	case ps.busy:
		return head + " · " + firstNonEmpty(ps.busyAction, "提交中")
	case ps.preflighting:
		return head + " · 预检中"
	case ps.currentLoading:
		return head + " · 核验中"
	case ps.loading:
		return head + " · 刷新中"
	default:
		return head
	}
}

func (m *model) presalesFooter() string {
	ps := &m.board.presales
	wide := m.wide()
	switch ps.sub {
	case presalesSubPreflightForm:
		if ps.preflighting {
			return "正在执行只读预检，请等待后台返回报告…"
		}
		if wide {
			return "Tab/↑↓ 切项  Ctrl+D 切换授权根目录  Ctrl+B 复用已发布店铺  Enter 只读预检  Esc 取消表单"
		}
		return "Tab/↑↓切项 Ctrl+D换根 Ctrl+B复用店铺 Enter预检 Esc取消"
	case presalesSubPreflightPreview:
		if wide {
			return "↑↓/PgUp/PgDn 滚动报告  p / Enter 进入发布确认  e 返回改参数  r 重新预检  h 帮助  Esc 返回(不发布)"
		}
		return "↑↓滚 p/Enter去发布确认 e改表单 r重检 Esc返回(不发布)"
	case presalesSubConfirm:
		if ps.busy {
			return "正在等待后台回执，请勿连按或重复提交…"
		}
		if ps.confirm != nil && ps.confirm.kind == presalesConfirmSelectDemo {
			if wide {
				return "Space 勾选已知晓非真实店铺  y / Enter 双重确认启用演示  ↑↓ 滚动  n / Esc 取消"
			}
			return "Space勾选已知晓非真实店铺 y/Enter确认 n/Esc取消"
		}
		if ps.confirm != nil && ps.confirm.kind == presalesConfirmRevoke {
			if wide {
				return "w 切换撤权范围(仅团队/整店)  y / Enter 确认撤权  ↑↓ 滚动  n / Esc 取消"
			}
			return "↑↓滚 w切范围(团队/整店) y/Enter确认撤权 n/Esc取消"
		}
		if wide {
			return "↑↓/PgUp/PgDn 滚动  y / Enter 确认提交  n / Esc 取消不提交"
		}
		return "↑↓滚 y/Enter确认提交 n/Esc取消"
	default:
		if ps.unknownOp != nil {
			if wide {
				return "【待核对】r/Ctrl+R 只读核对状态  k 按原命令幂等复核  K 清除提示  Tab 切栏  ↑↓ 移动/滚动  Esc 返回"
			}
			return "待核对: r只读核对 k原命令复核 K清除提示 Tab切栏 ↑↓滚 Esc返"
		}
		if ps.loaded && !ps.status.Writable {
			if wide {
				return "【只读模式】↑↓ 选/滚  Tab 切栏  c 实时核验现选  r/Ctrl+R 刷新  h/F1 帮助  Esc 返回看板"
			}
			return "只读: ↑↓选 Tab切栏 c核验 r刷新 h帮 Esc返回"
		}
		if wide {
			return "↑↓ 选/滚  Tab 切栏  Enter 操作  p 预检  u 切换  c 核验现选  x 撤权  d 演示  0 清空  r 刷新  h 帮助  Esc 返回"
		}
		return "↑↓选 Tab切栏 Enter操作 p预检 u切换 c核验 x撤权 d演示 0清 r刷 h帮 Esc返"
	}
}

func (m *model) presalesStatusLine() string {
	ps := &m.board.presales
	if ps.backendChanged {
		return "后台实例已变化，未采纳过期响应；请退出后重新连接目标后台。"
	}
	if ps.busy {
		return firstNonEmpty(SafeText(ps.notice), "正在等待后台回执，不会重复发送…")
	}
	if ps.notice != "" {
		return SafeText(ps.notice)
	}
	if ps.unknownOp != nil {
		return fmt.Sprintf("待核对命令 %s（结果未知，不自动重发）：r/Ctrl+R 核对，k 原命令复核，K 清除提示。", SafeText(ps.unknownOp.commandID))
	}
	if ps.lastReceipt != "" {
		return "最近回执：" + SafeText(ps.lastReceipt)
	}
	return "按 ↑↓ 浏览已发布店铺与授权目录候选，p 预检导入，u 切换正式店铺，c 核验现选，x 撤权，d 显式演示。"
}

func (m *model) renderBoardPresales() (string, *tea.Cursor) {
	ps := &m.board.presales
	switch ps.sub {
	case presalesSubPreflightForm:
		return m.renderPresalesForm()
	case presalesSubPreflightPreview:
		return m.renderPresalesPreview(), nil
	case presalesSubConfirm:
		return m.renderPresalesConfirm(), nil
	default:
		return m.renderPresalesMain(), nil
	}
}

func (m *model) renderPresalesMain() string {
	h, w := m.listHeight(), m.width
	if m.wide() {
		leftW := max(w*46/100, 36)
		rightW := max(w-leftW-3, 24)
		return joinColumns(m.presalesListPane(leftW, h), m.presalesDetailPane(rightW, h), leftW, rightW, h)
	}
	if m.board.presales.focus == presalesPaneDetail {
		return m.presalesDetailPane(w, h)
	}
	return m.presalesListPane(w, h)
}

type presalesVisualRow struct {
	owner int // -1 表示分组标题/空提示，>=0 对应 ps.rows 下标
	text  string
}

func (m *model) buildPresalesVisualRows() []presalesVisualRow {
	ps := &m.board.presales
	var out []presalesVisualRow

	var overviewIdx []int
	var pubIdx []int
	var dirIdx []int
	for i, r := range ps.rows {
		switch r.kind {
		case presalesRowOverview:
			overviewIdx = append(overviewIdx, i)
		case presalesRowPublished:
			pubIdx = append(pubIdx, i)
		default:
			dirIdx = append(dirIdx, i)
		}
	}

	out = append(out, presalesVisualRow{owner: -1, text: "── 当前状态与现选 ──"})
	for _, idx := range overviewIdx {
		out = append(out, presalesVisualRow{owner: idx, text: selectMark(idx == ps.cursor) + ps.rows[idx].label})
	}

	out = append(out, presalesVisualRow{owner: -1, text: fmt.Sprintf("── 已发布正式单店（%d）──", len(pubIdx))})
	if len(pubIdx) == 0 {
		msg := "  （暂无已发布正式单店）"
		if ps.loading && !ps.loaded {
			msg = "  （正在查询…）"
		}
		out = append(out, presalesVisualRow{owner: -1, text: msg})
	} else {
		for _, idx := range pubIdx {
			out = append(out, presalesVisualRow{owner: idx, text: selectMark(idx == ps.cursor) + ps.rows[idx].label})
		}
	}

	out = append(out, presalesVisualRow{owner: -1, text: fmt.Sprintf("── 已授权目录候选（根目录 %d）──", len(ps.status.Roots))})
	if len(dirIdx) == 0 {
		msg := "  （暂无已授权受控根目录）"
		if ps.capabilityGap != "" {
			msg = "  （当前后台未开放目录列表）"
		}
		out = append(out, presalesVisualRow{owner: -1, text: msg})
	} else {
		for _, idx := range dirIdx {
			out = append(out, presalesVisualRow{owner: idx, text: selectMark(idx == ps.cursor) + ps.rows[idx].label})
		}
	}
	return out
}

func (m *model) presalesListPane(width, height int) string {
	ps := &m.board.presales
	head := "单店资料列表（↑↓ 选择 · Tab 切详情）"
	if ps.focus == presalesPaneDetail {
		head = "单店资料列表（Tab 切回选择）"
	}
	vrows := m.buildPresalesVisualRows()
	avail := max(height-1, 1)

	selRow := -1
	for i, vr := range vrows {
		if vr.owner == ps.cursor {
			selRow = i
			break
		}
	}
	ps.listOffset = visibleOffset(ps.listOffset, selRow, selRow, avail, len(vrows))

	lines := make([]string, 0, height)
	lines = append(lines, pad(head, width))
	for i := ps.listOffset; i < len(vrows) && len(lines) < height; i++ {
		lines = append(lines, pad(vrows[i].text, width))
	}
	return fitLines(lines, height, width)
}

func (m *model) presalesDetailPane(width, height int) string {
	ps := &m.board.presales
	head := "详情与核验（Tab 切到滚动）"
	if ps.focus == presalesPaneDetail {
		if m.wide() {
			head = "详情与核验（↑↓/PgUp/PgDn 滚动 · Tab 回列表）"
		} else {
			head = "详情与核验（↑↓ 滚动 · Tab/Esc 回列表）"
		}
	}
	lines := m.presalesDetailLines(max(width-2, 10))
	avail := max(height-1, 1)
	ps.detailY = clampInt(ps.detailY, 0, max(len(lines)-avail, 0))
	out := append([]string{pad(head, width)}, slicePaddedLines(lines, ps.detailY, avail, width, " ")...)
	return fitLines(out, height, width)
}

func (m *model) presalesDetailLines(width int) []string {
	ps := &m.board.presales
	var b strings.Builder

	if ps.backendChanged {
		b.WriteString("【后台实例已变化】当前连接与原绑定实例或工作区不一致，已停止提交；请退出后重新连接目标后台。\n\n")
	}
	if op := ps.unknownOp; op != nil {
		fmt.Fprintf(&b, "【待核对 · 回执丢失/超时（绝不自动重发）】\n  原命令：%s\n  原操作：%s\n",
			SafeText(op.commandID), SafeText(op.summary))
		if op.observedHint != "" {
			fmt.Fprintf(&b, "  只读核对结果：%s\n", SafeText(op.observedHint))
		}
		b.WriteString("  处理方式：按 r/Ctrl+R 只读核对状态；按 k 用原命令幂等复核；确认后按 K 清除提示。\n\n")
	}
	if ps.capabilityGap != "" {
		fmt.Fprintf(&b, "【能力缺项说明】\n  %s\n", SafeText(ps.capabilityGap))
		if caps := m.boardCaps(); caps.Presales != nil {
			fmt.Fprintf(&b, "  能力摘要：模式=%s · 状态=%s · 写权限=%s · 已授权根目录 %d 个\n",
				presalesModeLabel(caps.Presales.Mode), presalesYesNo(caps.Presales.Available, "可用", "不可用"),
				presalesYesNo(caps.Presales.Writable, "可写", "只读"), caps.Presales.RootCount)
			if caps.Presales.Reason != "" {
				fmt.Fprintf(&b, "  说明：%s\n", SafeText(caps.Presales.Reason))
			}
		}
		b.WriteString("  可按 r/Ctrl+R 重新探测，或按 Esc 返回看板。\n\n")
	}
	if ps.errText != "" && ps.capabilityGap == "" {
		fmt.Fprintf(&b, "【最近错误】\n  %s\n\n", SafeText(ps.errText))
	}

	row, hasRow := m.selectedPresalesRow()
	switch {
	case !hasRow || row.kind == presalesRowOverview:
		m.writePresalesOverviewDetail(&b)
	case row.kind == presalesRowPublished:
		if v, ok := atVal(ps.status.PublishedStores, row.publishedIdx); ok {
			m.writePresalesPublishedDetail(&b, v)
		} else {
			m.writePresalesOverviewDetail(&b)
		}
	case row.kind == presalesRowCandidate:
		if root, okR := atVal(ps.status.Roots, row.rootIdx); okR {
			if cand, okC := atVal(root.Candidates, row.candIdx); okC {
				m.writePresalesCandidateDetail(&b, root, &cand)
			} else {
				m.writePresalesCandidateDetail(&b, root, nil)
			}
		}
	case row.kind == presalesRowRootCustom:
		if root, okR := atVal(ps.status.Roots, row.rootIdx); okR {
			m.writePresalesCandidateDetail(&b, root, nil)
		}
	}

	return wrap(strings.TrimRight(b.String(), "\n"), width)
}

func (m *model) writePresalesOverviewDetail(b *strings.Builder) {
	ps := &m.board.presales
	if !ps.loaded {
		if ps.loading {
			b.WriteString("正在向受信后台同步当前工作空间的单店客服资料状态…\n")
		} else if ps.capabilityGap == "" {
			b.WriteString("尚未同步单店客服资料状态，请按 r/Ctrl+R 刷新。\n")
		}
		return
	}
	st := ps.status
	switch {
	case st.Mode == uiprotocol.PresalesModeFormal && st.Available && st.FormalImported && !st.Synthetic:
		b.WriteString("【正式单店资料 · 生效中】\n")
		b.WriteString("  性质：已正式导入的真实单店资料（绝非合成演示；仅生成待人工审核草稿，不自动发送消息、不建单）。\n")
	case st.Mode == uiprotocol.PresalesModeDemo || st.Synthetic:
		b.WriteString("【合成演示资料 · 非真实店铺（仅演练）】\n")
		b.WriteString("  警告：当前使用本机合成演示数据，绝非真实店铺商品、价格或库存，仅用于演练，不自动发送消息。\n")
	case st.Mode == uiprotocol.PresalesModeFormal && !st.Available:
		fmt.Fprintf(b, "【正式单店资料 · 不可用（%s）】\n", firstNonEmpty(presalesProblemLabel(st.ProblemCode), "已失效"))
		b.WriteString("  保护：当前正式资料不可用，已停止使用，绝不自动回退到合成演示资料。\n")
	default:
		b.WriteString("【未配置资料 · 默认不回退演示】\n")
		b.WriteString("  说明：请选中下方“已授权目录候选”按 Enter/p 预检并发布正式单店资料，或按 d 经双重确认启用演练演示。\n")
	}

	wsLabel := firstNonEmpty(SafeText(st.Workspace.Label), SafeText(st.Workspace.WorkspaceID), "当前工作区")
	writeTag := "可写（可预检/发布/切换/撤权）"
	if !st.Writable {
		writeTag = "只读模式（仅查看状态与核验现选，禁止导入或变更）"
	}
	suiteTag := "已授权"
	if !st.SuiteAuthorized {
		suiteTag = "未授权或已停用"
	}
	fmt.Fprintf(b, "工作区：%s\n操作身份：%s\n写权限：%s\n客服套件：%s\n",
		wsLabel, presalesIdentityLabel(st.Subject), writeTag, suiteTag)

	if st.ActiveStore != "" || st.ActiveTeam != "" {
		fmt.Fprintf(b, "活动绑定：店铺 %s · 团队 %s\n", SafeText(emptyDash(st.ActiveStore)), SafeText(emptyDash(st.ActiveTeam)))
	}
	if st.Current != nil {
		b.WriteString("\n【当前生效版本】\n")
		writePresalesVersionFields(b, *st.Current, "  ")
	}
	if st.Materials.KindLabel != "" || st.Materials.Source != "" || len(st.Materials.Gaps) > 0 {
		b.WriteString("\n【资料摘要】\n")
		fmt.Fprintf(b, "  来源类型：%s（%s）\n",
			SafeText(firstNonEmpty(st.Materials.KindLabel, st.Materials.Kind)), presalesMaterialsNature(st.Materials))
		if st.Materials.Source != "" || st.Materials.Revision != "" {
			fmt.Fprintf(b, "  资料来源：%s · 修订：%s\n", SafeText(emptyDash(st.Materials.Source)), SafeText(emptyDash(st.Materials.Revision)))
		}
		writeBulletList(b, "  资料缺口", st.Materials.Gaps)
	}
	if st.ProblemReason != "" {
		fmt.Fprintf(b, "\n【问题说明（%s）】\n  %s\n", firstNonEmpty(presalesProblemLabel(st.ProblemCode), "异常"), SafeText(st.ProblemReason))
	}
	if len(st.Unresolved) > 0 {
		b.WriteString("\n")
		writeBulletList(b, "【待处理项】", st.Unresolved)
	}
	if ps.currentLoading {
		b.WriteString("\n【现选实时核验】正在向后台请求 ui.presales.current…\n")
	} else if ps.currentErr != "" {
		fmt.Fprintf(b, "\n【现选实时核验失败】\n  %s\n", SafeText(ps.currentErr))
	} else if ps.currentDetail != nil {
		b.WriteString("\n【最近实时核验（ui.presales.current）】\n")
		writePresalesVersionFields(b, ps.currentDetail.Version, "  ")
	}
	if ps.lastReceipt != "" {
		fmt.Fprintf(b, "\n最近回执：%s\n", SafeText(ps.lastReceipt))
	}
	if ps.preflightOut != nil {
		rep := ps.preflightOut.Preflight
		fmt.Fprintf(b, "\n上次预检快照：%s/%s v%d（商品 %d · 指南 %d）\n",
			SafeText(rep.Store), SafeText(rep.Team), rep.Revision, rep.ProductCount, rep.GuideCount)
	}
}

func (m *model) writePresalesPublishedDetail(b *strings.Builder, v uiprotocol.PresalesStoreVersionOut) {
	ps := &m.board.presales
	isActive := ps.status.Mode == uiprotocol.PresalesModeFormal && ps.status.Available &&
		ps.status.ActiveStore == v.Store && ps.status.ActiveTeam == v.Team
	badge := "已发布正式单店（可切换）"
	switch {
	case v.Expired:
		badge = "已过期（禁止切换，须重新发布新版本）"
	case !v.Active:
		badge = "已停用或已撤权（不可用）"
	case isActive:
		badge = "当前活动生效中（正式单店资料）"
	}
	fmt.Fprintf(b, "【%s】\n", badge)
	writePresalesVersionFields(b, v, "  ")

	if ps.currentDetail != nil && ps.currentDetail.Version.Store == v.Store && ps.currentDetail.Version.Team == v.Team {
		cv := ps.currentDetail.Version
		fmt.Fprintf(b, "\n【实时重检已核对（ui.presales.current）】\n  版本 v%d · 摘要 %s · 状态：%s\n",
			cv.Revision, SafeText(shortDigest(cv.SourceDigest)), presalesVersionStateLabel(cv))
	} else if ps.currentErr != "" {
		fmt.Fprintf(b, "\n【实时核验错误】\n  %s\n", SafeText(ps.currentErr))
	}

	b.WriteString("\n【可用操作】\n")
	if !ps.status.Writable {
		b.WriteString("  - c：实时重检该店铺版本（只读模式禁止切换、发布与撤权）\n")
		return
	}
	b.WriteString("  - Enter / u：确认切换本工作空间使用该正式店铺版本\n")
	b.WriteString("  - c：调用 ui.presales.current 实时重检该店铺版本\n")
	b.WriteString("  - x：撤销该店铺/团队（或整店）资料授权（需确认）\n")
	b.WriteString("  - p：复用此店铺/团队/品牌信息预检新版本目录\n")
}

func (m *model) writePresalesCandidateDetail(b *strings.Builder, root uiprotocol.PresalesStoreRootOut, cand *uiprotocol.PresalesStoreCandidateDir) {
	ps := &m.board.presales
	b.WriteString("【已授权受控目录候选】\n")
	fmt.Fprintf(b, "  受控根目录：%s（%s）\n", SafeText(firstNonEmpty(root.Label, root.RootRef)), presalesRootKindLabel(root.Kind))
	if cand != nil {
		fmt.Fprintf(b, "  相对子目录：%s\n", SafeText(cand.SubDir))
		if cand.HasCatalog {
			b.WriteString("  目录探测：已检测到 store.json（可执行只读预检）\n")
		} else {
			b.WriteString("  目录探测：未检测到 store.json\n")
		}
	} else {
		b.WriteString("  相对子目录：自定义（打开预检表单后填写该受控根目录内的相对子目录）\n")
		fmt.Fprintf(b, "  已发现候选数：%d\n", len(root.Candidates))
	}
	b.WriteString("\n安全说明：\n")
	b.WriteString("  - 仅展示脱敏目录标签与相对子目录，不暴露宿主机绝对路径，也不要求手填内部根目录 ID。\n")
	b.WriteString("  - 预检严格只读，绝不跟随符号链接，也绝不修改当前生效资料。\n")
	if !ps.status.Writable {
		b.WriteString("\n当前为只读模式，不能对此目录执行预检或发布。\n")
	} else {
		b.WriteString("\n按 Enter 或 p 打开预检表单（填写店铺/团队/品牌，版本可留空自动读取）。\n")
	}
}

func writePresalesVersionFields(b *strings.Builder, v uiprotocol.PresalesStoreVersionOut, indent string) {
	statusText := "有效生效"
	if v.Expired {
		statusText = "已过期（停止使用）"
	} else if !v.Active {
		statusText = "未启用或已撤权"
	}
	fmt.Fprintf(b, "%s店铺：%s · 团队：%s · 版本：v%d · 状态：%s\n",
		indent, SafeText(v.Store), SafeText(v.Team), v.Revision, statusText)
	fmt.Fprintf(b, "%s品牌：%s · 币种：%s\n",
		indent, SafeText(emptyDash(strings.Join(v.Brands, "、"))), SafeText(emptyDash(v.Currency)))
	fmt.Fprintf(b, "%s来源：%s\n", indent, SafeText(emptyDash(v.Source)))
	fmt.Fprintf(b, "%s源摘要：%s\n", indent, SafeText(emptyDash(v.SourceDigest)))
	fmt.Fprintf(b, "%s采集时间：%s · 有效期至：%s\n",
		indent, formatPresalesTime(v.CollectedAt), formatPresalesTime(v.ExpiresAt))
}

func (m *model) renderPresalesForm() (string, *tea.Cursor) {
	ps := &m.board.presales
	h, w := m.listHeight(), m.width

	header := []string{
		pad("【单店客服资料只读预检】 不修改生效资料 · 不需手填内部 ID", w),
		pad(fmt.Sprintf("受控根目录：%s（%s）· Ctrl+D 换根 · Ctrl+B 复用店铺",
			SafeText(firstNonEmpty(ps.formRootLabel, ps.formRootRef)), presalesRootKindLabel(ps.formRootKind)), w),
		pad(fmt.Sprintf("工作区：%s · 操作身份：%s",
			SafeText(firstNonEmpty(ps.status.Workspace.Label, ps.status.Workspace.WorkspaceID)),
			presalesIdentityLabel(ps.status.Subject)), w),
	}
	if ps.errText != "" {
		header = appendWrappedLines(header, "上次预检错误："+SafeText(ps.errText), w)
	}
	if maxHeader := max(h-2, 1); len(header) > maxHeader {
		header = header[:maxHeader]
	}
	if len(header) < h-2 {
		header = append(header, "")
	}

	fieldAvail := max(h-len(header)-1, 1)
	ps.formScrollY = visibleOffset(ps.formScrollY, ps.formIdx, ps.formIdx, fieldAvail, len(ps.formFields))

	lines := append(make([]string, 0, h), header...)
	var cursor *tea.Cursor
	for i := ps.formScrollY; i < len(ps.formFields) && len(lines) < h-1; i++ {
		prefix := selectMark(i == ps.formIdx) + ps.formFields[i].label + "："
		line, cur := renderBoardInputLine(prefix, &ps.formFields[i].input, w, len(lines), h)
		lines = append(lines, line)
		if i == ps.formIdx && cur != nil {
			cursor = cur
		}
	}
	hint := "提示：品牌多项用逗号分隔；版本留空则自动读取 store.json 内版本号；Enter 预检，Esc 取消。"
	if ps.preflighting {
		hint = "正在向后台执行只读预检，请稍候…"
	}
	lines = append(lines, pad(hint, w))
	return fitLines(lines, h, w), cursor
}

func (m *model) renderPresalesPreview() string {
	ps := &m.board.presales
	h, w := m.listHeight(), m.width
	if ps.preflightOut == nil {
		return fitLines([]string{pad("尚无预检报告，按 Esc 返回。", w)}, h, w)
	}
	out := ps.preflightOut
	rep := out.Preflight

	var b strings.Builder
	b.WriteString("【单店客服资料预检报告（只读，尚未发布，不影响当前生效资料）】\n")
	switch {
	case rep.Expired:
		b.WriteString("状态结论：禁止发布 — 资料已超过有效期，请重新采集后再预检。\n")
	case rep.Conflict:
		b.WriteString("状态结论：禁止发布 — 该店铺相同版本号已存在且内容摘要不同，请递增版本号后重新预检。\n")
	case ps.preflightStale:
		fmt.Fprintf(&b, "状态结论：预检已过期 — %s\n", SafeText(firstNonEmpty(ps.preflightStaleReason, "远端版本已更新，请按 r 重新预检。")))
	case rep.AlreadyExists:
		b.WriteString("状态结论：可确认发布 — 相同版本与摘要已入库（确认后核验并设为当前生效正式资料）。\n")
	default:
		b.WriteString("状态结论：预检通过 — 核对无误后按 p 或 Enter 进入发布确认页。\n")
	}

	b.WriteString("\n【店铺、团队、品牌与来源】\n")
	fmt.Fprintf(&b, "  资料性质：正式单店资料（绝非合成演示；仅生成待人工审核草稿，不自动发送消息）\n")
	fmt.Fprintf(&b, "  工作区：%s · 操作身份：%s\n",
		SafeText(firstNonEmpty(out.Workspace.Label, out.Workspace.WorkspaceID)), presalesIdentityLabel(out.Subject))
	fmt.Fprintf(&b, "  受控来源：%s / %s\n",
		SafeText(firstNonEmpty(ps.preflightRootLabel, out.RootRef)), SafeText(out.SubDir))
	fmt.Fprintf(&b, "  店铺：%s · 团队：%s · 版本：v%d（schema %d）\n",
		SafeText(rep.Store), SafeText(rep.Team), rep.Revision, rep.Schema)
	fmt.Fprintf(&b, "  品牌：%s · 币种：%s\n",
		SafeText(emptyDash(strings.Join(rep.Brands, "、"))), SafeText(emptyDash(rep.Currency)))
	fmt.Fprintf(&b, "  来源标识：%s · 资料大小：%d 字节\n", SafeText(emptyDash(rep.Source)), rep.Bytes)
	fmt.Fprintf(&b, "  采集时间：%s · 有效期至：%s · 时效：%s\n",
		formatPresalesTime(rep.CollectedAt), formatPresalesTime(rep.ExpiresAt), presalesYesNo(rep.Expired, "已过期", "有效"))
	fmt.Fprintf(&b, "  源摘要：%s（用于核对资料内容是否一致）\n", SafeText(rep.SourceDigest))
	fmt.Fprintf(&b, "  预检凭证：已由受信后台签发并绑定本次预检，不在界面显示\n")

	b.WriteString("\n【商品、价格与库存统计】\n")
	fmt.Fprintf(&b, "  商品数：%d 款 · 品牌/话术指南：%d 条\n", rep.ProductCount, rep.GuideCount)
	fmt.Fprintf(&b, "  价格未知：%d 款 · 库存未知：%d 款 · 零库存/无货：%d 款 · 已下架：%d 款\n",
		rep.UnknownPrice, rep.UnknownStock, rep.OutOfStock, rep.OffSale)

	b.WriteString("\n【异常与冲突检查】\n")
	fmt.Fprintf(&b, "  版本检查：%s · 同版本摘要冲突：%s · 时效：%s\n",
		presalesYesNo(rep.AlreadyExists, "相同版本与摘要已入库", "新版本"), presalesYesNo(rep.Conflict, "有", "无"),
		presalesYesNo(rep.Expired, "已过期", "有效"))
	hasAnomaly := false
	if len(rep.DuplicateSKUs) > 0 {
		hasAnomaly = true
		fmt.Fprintf(&b, "  重复 SKU（%d）：%s\n", len(rep.DuplicateSKUs), SafeText(strings.Join(rep.DuplicateSKUs, "、")))
	}
	if len(rep.MissingGuides) > 0 {
		hasAnomaly = true
		fmt.Fprintf(&b, "  缺失指南引用（%d）：%s\n", len(rep.MissingGuides), SafeText(strings.Join(rep.MissingGuides, "、")))
	}
	if len(rep.MixedCurrency) > 0 {
		hasAnomaly = true
		fmt.Fprintf(&b, "  混合币种异常（%d）：%s\n", len(rep.MixedCurrency), SafeText(strings.Join(rep.MixedCurrency, "、")))
	}
	if len(rep.Warnings) > 0 {
		hasAnomaly = true
		writeBulletList(&b, fmt.Sprintf("  异常告警（%d）", len(rep.Warnings)), rep.Warnings)
	}
	if !hasAnomaly && !rep.Expired && !rep.Conflict {
		b.WriteString("  异常检查：未发现重复 SKU、缺失指南、混币种、过期或告警。\n")
	}

	wrapped := wrap(strings.TrimRight(b.String(), "\n"), max(w-2, 10))
	avail := max(h-2, 1)
	ps.previewY = clampInt(ps.previewY, 0, max(len(wrapped)-avail, 0))

	lines := make([]string, 0, h)
	lines = append(lines, slicePaddedLines(wrapped, ps.previewY, avail, w, " ")...)
	lines = append(lines, "")
	prompt := "  p / Enter 进入发布确认 · e 修改参数 · r 重新预检 · Esc 返回（不发布）"
	if rep.Expired || rep.Conflict || ps.preflightStale {
		prompt = "  当前预检不可发布：按 e 修改参数或按 r 重新预检 · Esc 返回"
	}
	if len(wrapped) > avail {
		prompt += " · ↑↓滚动"
	}
	lines = append(lines, pad(prompt, w))
	return fitLines(lines, h, w)
}

func (m *model) renderPresalesConfirm() string {
	ps := &m.board.presales
	c := ps.confirm
	h, w := m.listHeight(), m.width
	if c == nil {
		return fitLines([]string{pad("无待确认的单店资料操作，按 Esc 返回。", w)}, h, w)
	}

	var body []string
	wrapW := max(w-4, 10)
	for _, s := range c.summary {
		body = append(body, wrap(SafeText(s), wrapW)...)
	}
	if c.kind == presalesConfirmSelectDemo {
		mark := "[ ]"
		if c.demoAck {
			mark = "[x]"
		}
		body = append(body, "")
		body = append(body, wrap(mark+" 我已知晓这是本机合成演示资料，绝非真实店铺，仅用于演练，不自动发送消息（按空格切换）", wrapW)...)
	}
	if c.kind == presalesConfirmRevoke {
		scopeLine := "当前选择撤权范围：[仅撤销该团队授权（默认）]（按 w 切换为整店）"
		if c.revokeStoreWide {
			scopeLine = "当前选择撤权范围：[撤销整店全部团队授权]（按 w 切回仅该团队）"
		}
		body = append(body, "")
		body = append(body, wrap(scopeLine, wrapW)...)
	}

	avail := max(h-4, 1)
	ps.confirmY = clampInt(ps.confirmY, 0, max(len(body)-avail, 0))

	lines := []string{pad("【"+SafeText(c.title)+"】", w), ""}
	lines = append(lines, slicePaddedLines(body, ps.confirmY, avail, w, "  ")...)

	prompt := "  按 y 或 Enter 确认提交 · 按 n 或 Esc 取消"
	if ps.busy {
		prompt = "  正在向后台提交，请稍候（不会重复发送）…"
	} else if c.kind == presalesConfirmSelectDemo && !c.demoAck {
		prompt = "  请先按空格勾选已知晓非真实店铺 · 按 n 或 Esc 取消"
	}
	if len(body) > avail {
		prompt += " · ↑↓滚动"
	}
	lines = append(lines, "", pad(prompt, w))
	return fitLines(lines, h, w)
}
