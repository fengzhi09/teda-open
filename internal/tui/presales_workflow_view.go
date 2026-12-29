package tui

import (
	"fmt"
	"strings"
	"time"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"

	"teda/internal/uiprotocol"
)

const pwHelpText = "客服售前草稿工作台使用说明\n" +
	"  一、查看与确认任务：\n" +
	"    1. 无论是否已建议题或目标，均可在主对话或看板按 F8 进入（看板按 s 管理单店客服资料）；从主对话进入会预填草稿且不丢失原草稿\n" +
	"    2. 表单顶部“目标归属”可按 ← → / 空格 切换：新建议题并新建目标 / 已有议题下新建目标 / 已有客服目标\n" +
	"    3. 进入和按 Ctrl+P / Ctrl+R 均只执行只读预览，不查商品、不创建对象；\n" +
	"       正式单店资料不可用时严格阻断，禁止用演示资料替换真实门店\n" +
	"    4. 按 Enter 核对店铺、团队、目录有效状态、范围、用量与验收条件后，在确认页按 y / Enter 确认执行\n\n" +
	"  二、就地答复与 300 / 300.01 严格边界：\n" +
	"    缺少单件预算、款数或场合时自动进入原目标待答区，按 ↑↓/空格/Tab 填写并 Enter 提交，\n" +
	"    系统在同一原目标原地续跑，不另建目标、不丢主对话普通草稿。\n" +
	"    300 元与 300.01 元按整数分严格判定，缺货与无匹配绝不凑数。\n\n" +
	"  三、人工复核、自动核实、评分与原目标重开：\n" +
	"    - 对客草稿与内部来源依据严格分栏展示；所有草稿均禁止自动外发、代下单、收款或售后\n" +
	"    - 工作台可见期间自动只读跟随跨端看板修订与店铺授权变化（也可按 v / Ctrl+V 手动实时复核）；\n" +
	"      变价、缺货、过期、换店、撤权或后台重启后立即撤回旧稿，隐藏正文与举证，禁止沿用或评分，绝不代答不重派\n" +
	"    - 评分仅评价草稿帮助度（1–5 分或 Ctrl+K 跳过），不评价客服人员，绝不触发发送或重跑\n" +
	"    - 按 r 可在同一原目标重开并修改顾客条件，完整保留原目标 ID 与全部历史交付、依据和评分\n" +
	"    - 按 Ctrl+R 始终为只读刷新，绝不重派原命令；跨端竞争旧答复安全拒绝并保留输入、焦点与滚动位置"

// isLegacyPresalesInternalNote 识别后端可能残余的历史内部开发提示（如 T62 待接入项），避免外显给用户。
func isLegacyPresalesInternalNote(text string) bool {
	s := strings.TrimSpace(SafeText(text))
	if s == "" {
		return false
	}
	return strings.Contains(s, "T62 待接入") ||
		strings.Contains(s, "T62待接入") ||
		strings.Contains(s, "OpenAuthorizedPresalesDeps") ||
		strings.Contains(s, "当前旧版 suiterun 仅直通") ||
		isLegacyPresalesUnsupportedGap(s)
}

var presalesInternalTextReplacer = strings.NewReplacer(
	"（Sent=false）", "",
	"(Sent=false)", "",
	" Sent=false", "",
	"Sent=false", "未外发",
	"（B16 T62）", "",
	"(B16 T62)", "",
	"（T62）", "",
	"(T62)", "",
	"（T61）", "",
	"(T61)", "",
	"（T61 正式单店资料可随时导入替换）", "（可随时导入并发布正式单店资料替换）",
	"ui.presales.preflight/publish", "单店资料预检并发布",
	"ui.presales.preflight", "单店资料预检",
	"ui.presales.publish", "单店资料发布",
	"ui.presales.select", "单店资料切换",
	"ui.presales.revoke", "单店资料撤权",
	"ui.presales.status", "单店资料状态核验",
	"ui.presales.current", "单店资料实时核验",
	"ui.goals.start", "确认执行",
	"ui.goals.preview", "只读预览",
	"ui.board.apply", "看板操作",
	"ui.board.get", "看板刷新",
	"continue_presales=true", "原地续跑",
	"continue_presales", "原地续跑",
	"ask_user", "就地问答",
	"start_work", "看板发起",
	"reopen_goal", "原目标重开",
	"verify_delivery", "实时核实",
	"answer_question", "回答待答问题",
	"使用新的 command_id ", "",
	"使用新的 command_id", "",
	"command_id", "操作编号",
)

// sanitizePresalesDisplayText 清理面向终端用户的文案，去除 Sent=false、ask_user、内部 RPC/工单号等开发术语，
// 同时完整保留真实业务状态、店铺名、修订号与冲突事实。
func sanitizePresalesDisplayText(raw string) string {
	s := SafeText(raw)
	if strings.TrimSpace(s) == "" {
		return ""
	}
	out := presalesInternalTextReplacer.Replace(s)
	// 把后端预览备注里可能夹带的英文必要条件名（如 “尚缺必要顾客条件（budget、limit、occasion）”）替换为自然中文。
	if strings.Contains(out, "尚缺必要顾客条件（") {
		out = strings.NewReplacer(
			"（budget", "（单件预算",
			"、budget", "、单件预算",
			"（currency", "（币种",
			"、currency", "、币种",
			"（limit", "（推荐款数",
			"、limit", "、推荐款数",
			"（occasion", "（使用场合",
			"、occasion", "、使用场合",
		).Replace(out)
	}
	return strings.TrimSpace(out)
}

func (m *model) presalesWorkflowHeader() string {
	pw := &m.presalesWF
	s := pw.boardSummary
	storeTag := pwStoreHeaderTag(pw)
	head := fmt.Sprintf("TEDA 售前草稿 · %s · 持有%d套/成功%d次（%s）", storeTag, s.HeldSuites, s.SuccessfulCalls, suiteUsageLabel(s.SuiteUsageSource))
	if m.wide() {
		head = fmt.Sprintf("TEDA 售前草稿工作台 · %s · 持有 %d 套 / 成功 %d 次（%s）",
			storeTag, s.HeldSuites, s.SuccessfulCalls, suiteUsageLabel(s.SuiteUsageSource))
	}
	if pw.goalID != "" && (pw.screen == pwScreenActive || pw.screen == pwScreenReopen || pw.screen == pwScreenReopenConfirm) {
		rev := uint64(0)
		if pw.goal != nil {
			rev = pw.goal.Revision
		}
		head += fmt.Sprintf(" · %s(r%d)", clip(SafeText(pw.goalID), 18), rev)
	}
	switch {
	case pw.backendChanged:
		return head + " · 实例已变"
	case pw.starting || pw.applying:
		return head + " · 提交中"
	case pw.verifying:
		return head + " · 实时核实中"
	case pw.previewLoading || pw.boardLoading:
		return head + " · 核验中"
	}
	return head
}

func pwStoreHeaderTag(pw *presalesWorkflowState) string {
	mat := pwCurrentMaterials(pw)
	if mat == nil {
		return "单店待核实"
	}
	if mat.FormalImported && !mat.Synthetic {
		tag := "正式 " + firstNonEmpty(SafeText(mat.Store), "单店")
		if mat.Team != "" {
			tag += "/" + SafeText(mat.Team)
		}
		if mat.Revision != "" {
			tag += " v" + SafeText(mat.Revision)
		}
		return tag
	}
	if mat.Synthetic {
		return "显式演示(非实店)"
	}
	return "正式资料不可用"
}

func pwCurrentMaterials(pw *presalesWorkflowState) *uiprotocol.GoalsStartMaterialsOut {
	if pw.lastPresales != nil && (pw.lastPresales.Materials.Kind != "" || pw.lastPresales.Materials.Store != "") {
		cp := pw.lastPresales.Materials
		return &cp
	}
	if pw.preview != nil && pw.preview.PresalesMaterials != nil {
		cp := *pw.preview.PresalesMaterials
		return &cp
	}
	return nil
}

func (m *model) presalesWorkflowFooter() string {
	pw := &m.presalesWF
	switch pw.screen {
	case pwScreenHelp:
		return "↑↓/PgUp/PgDn 滚动  Esc/F1/Enter 返回"
	case pwScreenConfirm:
		if pw.starting {
			return "正在发起客服售前草稿目标，请等待后台回执（不重复派发）"
		}
		if pw.pendingConfirm != nil {
			if m.wide() {
				return "已保留本次确认，等待只读核验且一致后仅发起一次  n/Esc 取消本次确认"
			}
			return "已保留确认等待核验（不重复发起）  n/Esc 取消"
		}
		if pw.previewLoading {
			if m.wide() {
				return "只读预览刷新中  y/Enter 保留本次确认，核验一致后仅发起一次  n/Esc 返回"
			}
			return "预览刷新中  y/Enter 保留确认  n/Esc 返回"
		}
		if m.wide() {
			return "y/Enter 确认执行  n/Esc 返回修改  ↑↓/PgUp/PgDn 滚动  Ctrl+R 只读刷新"
		}
		return "y/Enter 确认执行  n/Esc 返回  ↑↓ 滚  Ctrl+R 刷"
	case pwScreenReopen:
		if m.wide() {
			return "Tab/↑↓ 切字段  ←→/空格 切开关  Enter 预览重开确认  Esc 返回目标"
		}
		return "Tab/↑↓ 切字段  空格 开关  Enter 确认  Esc 返回"
	case pwScreenReopenConfirm:
		if pw.applying {
			return "正在提交原目标重开，请等待后台回执（不重复派发）"
		}
		return "y/Enter 确认原目标重开  n/Esc 返回修改  ↑↓ 滚"
	case pwScreenActive:
		if pw.qa.active() && pw.qaFocused {
			switch pw.qa.question.Kind {
			case "multi":
				if m.wide() {
					return "↑↓ 选项  空格 勾选  Tab 自定义  Enter 原地续跑  PgUp/PgDn 滚交付  F7 切详情  Ctrl+X 取消  Ctrl+R 刷"
				}
				return "↑↓ 空格勾 Enter续跑 PgUp/Dn滚 F7详情 Ctrl+X消 Ctrl+R刷"
			case "score":
				if m.wide() {
					return "Tab 切评语  Enter 记录评分(不外发)  Ctrl+K 跳过  PgUp/PgDn 滚交付  F7 切详情  Ctrl+V 复核  Esc 收起"
				}
				return "Tab评语 Enter评分 Ctrl+K跳 PgUp/Dn滚 F7详 Ctrl+V核 Esc收"
			case "text":
				if m.wide() {
					return "Enter 原地续跑  PgUp/PgDn 滚交付  F7 切详情  Ctrl+X 取消  Ctrl+R 只读刷新  Esc 收起"
				}
				return "Enter续跑 PgUp/Dn滚 F7详情 Ctrl+X消 Ctrl+R刷 Esc收"
			default:
				if m.wide() {
					return "↑↓ 选项  Tab 自填  Enter 原地续跑  PgUp/PgDn 滚交付  F7 切详情  Ctrl+X 取消  Ctrl+R 刷  Esc 收起"
				}
				return "↑↓ Tab自填 Enter续跑 PgUp/Dn滚 F7详 Ctrl+X消 Ctrl+R刷"
			}
		}
		if m.wide() {
			return "↑↓/PgUp/PgDn 滚动  v 实时复核  r 原目标重开  w 发起新版  a/F7 回待答  n 新建  Ctrl+R 只读刷  F1 帮  Esc 返回"
		}
		return "↑↓滚 v复核 r重开 w新版 a待答 n建 Ctrl+R刷 F1帮 Esc返"
	default:
		if m.wide() {
			return "Tab/↑↓ 切字段  ←→/空格 切归属与追问  Ctrl+P 预览  Enter 确认任务  F6 切预览窗  Ctrl+R 刷  F1 帮  Esc 返回"
		}
		return "Tab/↑↓字段 ←→/空切 Ctrl+P预 Enter确认 F6窗 Ctrl+R刷 Esc返"
	}
}

func (m *model) presalesWorkflowStatus() string {
	pw := &m.presalesWF
	if pw.backendChanged {
		return sanitizePresalesDisplayText(firstNonEmpty(pw.notice, "后台实例已变化，旧草稿不可沿用且已禁止沿旧实例提交；原输入与绑定已保留。"))
	}
	if pw.uncertainCmdID != "" {
		return sanitizePresalesDisplayText(firstNonEmpty(pw.notice, fmt.Sprintf("%s结果待核对（操作 %s），按 Ctrl+R 只读核对，不会重派。", pw.uncertainAction, pw.uncertainCmdID)))
	}
	if pw.notice != "" {
		return sanitizePresalesDisplayText(pw.notice)
	}
	if draft := strings.TrimSpace(m.chat.input.Value()); draft != "" && pw.returnMode == modeChat {
		return "主对话普通草稿已完整保留（不因售前表单或问答丢失）；禁止自动外发。"
	}
	return "仅推荐本店已授权在售有货款，草稿与来源依据分开，人工复核后自行决定，禁止自动外发。"
}

func (m *model) presalesWorkflowBodyView() string {
	body, _ := m.renderPresalesWorkflowBody()
	return body
}

func (m *model) presalesWorkflowCursor() *tea.Cursor {
	_, cur := m.renderPresalesWorkflowBody()
	return cur
}

func (m *model) renderPresalesWorkflowBody() (string, *tea.Cursor) {
	pw := &m.presalesWF
	h := m.listHeight()
	switch pw.screen {
	case pwScreenHelp:
		wrapped := wrap(SafeText(pwHelpText), max(m.width-2, 12))
		pw.activeScroll = clampInt(pw.activeScroll, 0, max(len(wrapped)-h, 0))
		return fitLines(slicePaddedLines(wrapped, pw.activeScroll, h, m.width, " "), h, m.width), nil
	case pwScreenConfirm:
		return m.renderPWConfirmView(h), nil
	case pwScreenReopen:
		return m.renderPWReopenForm(h)
	case pwScreenReopenConfirm:
		return m.renderPWReopenConfirmView(h), nil
	case pwScreenActive:
		return m.renderPWActiveView(h)
	default:
		return m.renderPWFormView(h)
	}
}

func (m *model) renderPWFormView(height int) (string, *tea.Cursor) {
	pw := &m.presalesWF
	if m.wide() {
		leftW := max(m.width*52/100, 44)
		rightW := max(m.width-leftW-3, 28)
		leftLines, cursor := m.buildPWFormLines(leftW, height)
		rightLines := m.buildPWPreviewPaneLines(rightW, height)
		return joinColumns(fitLines(leftLines, height, leftW), fitLines(rightLines, height, rightW), leftW, rightW, height), cursor
	}
	if pw.pane == pwPaneSecondary {
		rightLines := m.buildPWPreviewPaneLines(m.width, height)
		return fitLines(rightLines, height, m.width), nil
	}
	// 窄屏表单：顶部留 2 行单店状态摘要，确保窄屏立即可见店铺/目录有效状态与表单输入。
	topSummary := m.pwCompactTopBanner(m.width)
	formH := max(height-len(topSummary), 4)
	formLines, cursor := m.buildPWFormLinesAt(m.width, formH, len(topSummary))
	all := append(topSummary, formLines...)
	return fitLines(all, height, m.width), cursor
}

func (m *model) pwCompactTopBanner(width int) []string {
	pw := &m.presalesWF
	mat := pwCurrentMaterials(pw)
	line1 := "【售前草稿条件表单】只读预览不创建 · 按 F6 看完整店铺/范围/用量/验收"
	line2 := "单店状态：正在只读核实单店资料与缺项…"
	if mat != nil {
		if mat.FormalImported && !mat.Synthetic {
			line2 = fmt.Sprintf("正式单店：%s · 团队 %s · 有效 v%s · 持有%d套/成功%d次（禁止外发）",
				firstNonEmpty(SafeText(mat.Store), "-"), firstNonEmpty(SafeText(mat.Team), "-"),
				firstNonEmpty(SafeText(mat.Revision), "-"), pw.boardSummary.HeldSuites, pw.boardSummary.SuccessfulCalls)
		} else if mat.Synthetic {
			line2 = "【显式演示模式·非正式单店】仅演练，禁止冒充实店 · 禁止外发"
		} else {
			line2 = "【正式单店资料不可用】禁止用演示替换真实门店 · 发起已阻断"
		}
	} else if pw.previewErr != "" {
		line2 = "预览未通过：" + clip(pw.previewErr, max(width-12, 10))
	}
	return []string{pad(line1, width), pad(line2, width)}
}

func (m *model) buildPWFormLines(width, height int) ([]string, *tea.Cursor) {
	return m.buildPWFormLinesAt(width, height, 0)
}

func (m *model) buildPWFormLinesAt(width, height, yOffset int) ([]string, *tea.Cursor) {
	pw := &m.presalesWF
	head := pad("条件录入（Enter 确认任务 · Tab/↑↓ 切项 · Esc 取消）", width)
	bodyH := max(height-1, 1)

	pw.formScroll = visibleOffset(pw.formScroll, pw.fieldIdx, pw.fieldIdx, bodyH, len(pw.fields))
	lines := make([]string, 0, height)
	lines = append(lines, head)

	var cursor *tea.Cursor
	for i := pw.formScroll; i < len(pw.fields) && len(lines) < height; i++ {
		f := &pw.fields[i]
		mark := selectMark(i == pw.fieldIdx && pw.pane == pwPanePrimary)
		rowY := yOffset + len(lines)
		switch i {
		case pwFieldTarget:
			val := pw.currentTarget().label
			txt := fmt.Sprintf("%s%s：%s  [←→/空格切换]", mark, f.label, val)
			lines = append(lines, pad(txt, width))
		case pwFieldLanguage:
			lines = append(lines, pad(mark+pwLanguageChoice(pw.interpretObjective), width))
		case pwFieldAskOptions:
			askLabels := [4]string{
				"仅缺必要项时追问",
				"补追问排序偏好（多选）",
				"补追问硬性条件（文本）",
				"补追问偏好与硬性条件",
			}
			txt := fmt.Sprintf("%s%s：%s  [←→/空格切换]", mark, f.label, askLabels[clampInt(pw.askMode, 0, 3)])
			lines = append(lines, pad(txt, width))
		default:
			if !pw.formFieldEditable(i) {
				roVal := emptyDash(f.input.Value())
				if i == pwFieldTopicTitle {
					roVal = "（沿用已选议题/目标）"
				}
				lines = append(lines, pad(fmt.Sprintf("%s%s[只读]：%s", mark, f.label, roVal), width))
				continue
			}
			line, cur := renderBoardInputLine(mark+f.label+"：", &f.input, width, rowY, yOffset+height)
			lines = append(lines, line)
			if i == pw.fieldIdx && pw.pane == pwPanePrimary && cur != nil {
				cursor = cur
			}
		}
	}
	return lines, cursor
}

func (m *model) buildPWPreviewPaneLines(width, height int) []string {
	pw := &m.presalesWF
	title := "只读预览 · 店铺/目录/范围/用量/验收（F6 滚）"
	if pw.pane == pwPaneSecondary {
		title = "只读预览（↑↓/PgUp/PgDn 滚动 · F6 回表单）"
	}
	content := m.pwPreviewDetailLines(max(width-2, 12))
	avail := max(height-1, 1)
	pw.previewScroll = clampInt(pw.previewScroll, 0, max(len(content)-avail, 0))
	out := append([]string{pad(title, width)}, slicePaddedLines(content, pw.previewScroll, avail, width, " ")...)
	return out
}

func (m *model) pwPreviewDetailLines(width int) []string {
	pw := &m.presalesWF
	var b strings.Builder

	b.WriteString("【单店资料与目录有效状态】\n")
	mat := pwCurrentMaterials(pw)
	switch {
	case pw.previewLoading:
		b.WriteString("  正在只读核实单店授权资料、版本、时效与缺口（零查货、不创建）…\n")
	case pw.previewErr != "":
		fmt.Fprintf(&b, "  只读预览失败：%s\n", pw.previewErr)
	case mat != nil:
		pwWriteMaterialsSummary(&b, *mat, "  ")
	default:
		b.WriteString("  尚未获取单店资料状态，按 Ctrl+P 或 Ctrl+R 实时核实。\n")
	}

	b.WriteString("\n【顾客条件与缺失项】\n")
	inheritedCur := pwInheritedCurrency(pw, pw.goal)
	if pw.preview != nil && pw.preview.PresalesDemand != nil {
		pwWriteDemandSummaryWithContext(&b, pw.preview.PresalesDemand, "  ", inheritedCur, pw.goal)
	} else {
		curText := emptyDash(pw.fieldVal(pwFieldCurrency))
		if pw.fieldVal(pwFieldCurrency) == "" && inheritedCur != "" {
			curText = SafeText(inheritedCur) + "（沿用店铺默认）"
		}
		fmt.Fprintf(&b, "  预算：%s · 币种：%s · 款数：%s · 场合：%s\n",
			emptyDash(pw.fieldVal(pwFieldBudget)),
			curText,
			emptyDash(pw.fieldVal(pwFieldLimit)),
			emptyDash(pw.fieldVal(pwFieldOccasion)))
		if pw.previewDirty {
			b.WriteString("  （条件已修改，按 Ctrl+P 刷新预览，或按 Enter 核实后进确认页）\n")
		}
	}

	b.WriteString("\n【授权范围与安全限制】\n")
	storeScope := "当前已授权单店"
	if mat != nil && mat.FormalImported && mat.Store != "" {
		storeScope = fmt.Sprintf("仅限店铺 %s（团队 %s）现货资料", SafeText(mat.Store), firstNonEmpty(SafeText(mat.Team), "-"))
	}
	fmt.Fprintf(&b, "  - 店铺范围：%s；严禁跨店查询或借用其他店铺信息\n", storeScope)
	b.WriteString("  - 交付限制：仅生成带来源依据的待人工复核草稿，最多推荐 2 款且不凑数\n")
	b.WriteString("  - 严禁动作：禁止自动外发消息、代下单、锁库存、收款或处理售后\n")
	b.WriteString("  - 真实性红线：正式单店资料不可用时严格阻断，禁止用演示资料替换真实\n")

	b.WriteString("\n【用量与执行边界】\n")
	fmt.Fprintf(&b, "  - 本地统计：持有 %d 套 / 成功 %d 次（仅本地计数，不扣费）\n",
		pw.boardSummary.HeldSuites, pw.boardSummary.SuccessfulCalls)
	b.WriteString("  - 当前操作：只读预览（0 次查货、0 次写入），仅在确认执行后才创建目标\n")

	b.WriteString("\n【验收条件】\n")
	acc := splitBoardList(pw.fieldVal(pwFieldAcceptance))
	if len(acc) == 0 {
		acc = []string{defaultPresalesAcceptance}
	}
	for _, a := range acc {
		fmt.Fprintf(&b, "  - %s\n", SafeText(a))
	}
	b.WriteString("  - 严格判定 300 元与 300.01 元整数分边界；阅读交付前实时核实价格/库存/修订/时效/授权\n")

	if pw.preview != nil && len(pw.preview.Notes) > 0 {
		var cleanNotes []string
		for _, n := range pw.preview.Notes {
			if isLegacyPresalesInternalNote(n) {
				continue
			}
			if cleaned := sanitizePresalesDisplayText(n); cleaned != "" {
				cleanNotes = append(cleanNotes, cleaned)
			}
		}
		if len(cleanNotes) > 0 {
			b.WriteString("\n【后台只读核验提示】\n")
			for _, n := range cleanNotes {
				fmt.Fprintf(&b, "  * %s\n", n)
			}
		}
	}
	return wrap(strings.TrimRight(b.String(), "\n"), width)
}

func pwWriteMaterialsSummary(b *strings.Builder, mat uiprotocol.GoalsStartMaterialsOut, indent string) {
	store := firstNonEmpty(SafeText(mat.Store), "未配置")
	team := firstNonEmpty(SafeText(mat.Team), "未配置")
	fmt.Fprintf(b, "%s店铺：%s · 团队：%s", indent, store, team)
	if len(mat.Brands) > 0 {
		fmt.Fprintf(b, " · 品牌：%s", SafeText(strings.Join(mat.Brands, "、")))
	}
	b.WriteString("\n")
	switch {
	case mat.FormalImported && !mat.Synthetic:
		fmt.Fprintf(b, "%s目录状态：正式单店资料有效（修订 v%s · 摘要 %s · 币种 %s）\n",
			indent, firstNonEmpty(SafeText(mat.Revision), "-"),
			firstNonEmpty(SafeText(shortDigest(mat.SourceDigest)), "-"),
			firstNonEmpty(SafeText(mat.Currency), "CNY"))
		if mat.Source != "" {
			fmt.Fprintf(b, "%s资料来源：%s\n", indent, SafeText(mat.Source))
		}
		if mat.CollectedAt != "" || mat.ExpiresAt != "" {
			fmt.Fprintf(b, "%s时效窗口：%s ～ %s\n", indent, emptyDash(mat.CollectedAt), emptyDash(mat.ExpiresAt))
		}
	case mat.Synthetic:
		fmt.Fprintf(b, "%s目录状态：【显式合成演示模式·非正式单店】（%s · 绝不冒充真实门店）\n",
			indent, firstNonEmpty(sanitizePresalesDisplayText(mat.KindLabel), "演示"))
	default:
		fmt.Fprintf(b, "%s目录状态：【不可用 · 禁止用演示替换真实门店】（%s）\n",
			indent, firstNonEmpty(sanitizePresalesDisplayText(mat.KindLabel), "未配置或已失效"))
	}
	var notices []string
	for _, g := range mat.Gaps {
		if isLegacyPresalesInternalNote(g) {
			continue
		}
		if cleaned := sanitizePresalesDisplayText(g); cleaned != "" {
			if isPresalesPolicyNotice(cleaned) {
				notices = appendUniqueText(notices, cleaned)
				continue
			}
			fmt.Fprintf(b, "%s  ! 缺口：%s\n", indent, cleaned)
		}
	}
	for _, n := range notices {
		fmt.Fprintf(b, "%s  说明/限制：%s\n", indent, n)
	}
}

// isPresalesPolicyNotice 识别正式单店或演示模式的告知与禁止自动外发限制，
// 这类条目应单列为“说明/限制”，绝不作为阻塞性的“! 缺口”展示。
func isPresalesPolicyNotice(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" {
		return false
	}
	return strings.Contains(s, "正式单店资料已接入，草稿仍需人工审核") ||
		strings.Contains(s, "系统不会发送消息、建单或收款")
}

func pwMaterialsDefaultCurrency(mat *uiprotocol.GoalsStartMaterialsOut) string {
	if mat == nil {
		return ""
	}
	if cur := strings.TrimSpace(mat.Currency); cur != "" {
		return cur
	}
	if mat.FormalImported || mat.Synthetic {
		return "CNY"
	}
	return ""
}

func pwInheritedCurrency(pw *presalesWorkflowState, g *uiprotocol.BoardGoal) string {
	if g != nil && g.PresalesDemand != nil {
		if cur := strings.TrimSpace(g.PresalesDemand.Currency); cur != "" {
			return cur
		}
	}
	if pw != nil {
		if pw.lastPresales != nil {
			if pw.lastPresales.Demand != nil && strings.TrimSpace(pw.lastPresales.Demand.Currency) != "" {
				return strings.TrimSpace(pw.lastPresales.Demand.Currency)
			}
			if cur := pwMaterialsDefaultCurrency(&pw.lastPresales.Materials); cur != "" {
				return cur
			}
		}
		if pw.preview != nil {
			if pw.preview.PresalesDemand != nil && strings.TrimSpace(pw.preview.PresalesDemand.Currency) != "" {
				return strings.TrimSpace(pw.preview.PresalesDemand.Currency)
			}
			if cur := pwMaterialsDefaultCurrency(pw.preview.PresalesMaterials); cur != "" {
				return cur
			}
		}
	}
	return ""
}

func pwGoalHasCurrencyQuestion(g *uiprotocol.BoardGoal) bool {
	if g == nil || g.PendingQuestion == nil {
		return false
	}
	p := strings.ToLower(strings.TrimSpace(g.PendingQuestion.Prompt + " " + g.PendingQuestion.Purpose))
	return strings.Contains(p, "币种") || strings.Contains(p, "currency")
}

// pwEffectiveDemandMissing 结合单店默认继承币种计算真实缺失项：
// 若币种输入框留空但已从授权单店继承币种（如 CNY），不再误报“尚缺必要条件：币种”。
func pwEffectiveDemandMissing(d *uiprotocol.PresalesDemandOut, inheritedCurrency string, g *uiprotocol.BoardGoal) (missingLabels []string, effectiveCurrency string, currencyInherited bool) {
	if d == nil {
		return nil, "", false
	}
	effectiveCurrency = strings.TrimSpace(d.Currency)
	if effectiveCurrency == "" {
		if ic := strings.TrimSpace(inheritedCurrency); ic != "" {
			effectiveCurrency = ic
			currencyInherited = true
		} else if g != nil && !pwGoalHasCurrencyQuestion(g) && (len(g.Deliveries) > 0 || len(g.Runs) > 0) {
			currencyInherited = true
		}
	}
	currencyResolved := effectiveCurrency != "" || currencyInherited
	for _, f := range d.Missing {
		key := strings.ToLower(strings.TrimSpace(f))
		if key == "" {
			continue
		}
		if key == "currency" && currencyResolved {
			continue
		}
		missingLabels = append(missingLabels, pwMissingFieldLabel(f))
	}
	return missingLabels, effectiveCurrency, currencyInherited
}

func pwWriteDemandSummary(b *strings.Builder, d *uiprotocol.PresalesDemandOut, indent string) {
	pwWriteDemandSummaryWithContext(b, d, indent, "", nil)
}

func pwWriteDemandSummaryWithContext(b *strings.Builder, d *uiprotocol.PresalesDemandOut, indent, inheritedCurrency string, g *uiprotocol.BoardGoal) {
	if d == nil {
		fmt.Fprintf(b, "%s（尚未录入结构化顾客条件）\n", indent)
		return
	}
	missingLabels, effectiveCurrency, currencyInherited := pwEffectiveDemandMissing(d, inheritedCurrency, g)
	if d.Fit != nil {
		for _, line := range pwFitSummary(d.Fit) {
			fmt.Fprintf(b, "%s%s\n", indent, SafeText(line))
		}
	}
	if d.Fit == nil {
		budgetStr := "（未提供，将首轮澄清）"
		if d.BudgetFen != nil && *d.BudgetFen > 0 {
			budgetStr = formatFenYuan(*d.BudgetFen, effectiveCurrency)
		}
		currencyLabel := "店铺默认"
		switch {
		case effectiveCurrency != "" && currencyInherited:
			currencyLabel = SafeText(effectiveCurrency) + "（沿用店铺默认）"
		case effectiveCurrency != "":
			currencyLabel = SafeText(effectiveCurrency)
		}
		fmt.Fprintf(b, "%s单件预算：%s · 币种：%s · 款数：%s · 场合：%s\n",
			indent, budgetStr, currencyLabel,
			formatLimitLabel(d.Limit), firstNonEmpty(SafeText(d.Occasion), "（待澄清）"))
	} else {
		if d.BudgetFen != nil && *d.BudgetFen > 0 {
			fmt.Fprintf(b, "%s单件预算：%s\n", indent, formatFenYuan(*d.BudgetFen, effectiveCurrency))
		}
		if effectiveCurrency != "" {
			fmt.Fprintf(b, "%s币种：%s\n", indent, SafeText(effectiveCurrency))
		}
		if d.Limit > 0 {
			fmt.Fprintf(b, "%s推荐款数：%s\n", indent, formatLimitLabel(d.Limit))
		}
		if d.Occasion != "" {
			fmt.Fprintf(b, "%s场合：%s\n", indent, SafeText(d.Occasion))
		}
	}
	if len(d.Preferences) > 0 {
		fmt.Fprintf(b, "%s排序偏好：%s\n", indent, SafeText(strings.Join(d.Preferences, "、")))
	}
	if len(d.Constraints) > 0 {
		fmt.Fprintf(b, "%s硬性条件：%s\n", indent, SafeText(strings.Join(d.Constraints, "、")))
	}
	if d.RequestedStore != "" {
		fmt.Fprintf(b, "%s顾客提及店铺：%s\n", indent, SafeText(d.RequestedStore))
	}
	if len(missingLabels) > 0 {
		fmt.Fprintf(b, "%s尚缺必要条件：%s（发起后先就地问答澄清，确认前不查商品）\n", indent, strings.Join(missingLabels, "、"))
	} else {
		fmt.Fprintf(b, "%s必要条件齐备：无缺项不拦，发起后直接按授权单店资料取证并起草\n", indent)
	}
}

func (m *model) renderPWConfirmView(height int) string {
	pw := &m.presalesWF
	w := m.width
	var b strings.Builder

	if pw.startTarget.kind == pwTargetExistingGoal {
		fmt.Fprintf(&b, "目标归属：%s\n", pw.startTarget.label)
	} else if pw.startTarget.kind == pwTargetExistingTopic {
		fmt.Fprintf(&b, "目标归属：%s（在已有议题下新建目标）\n", pw.startTarget.label)
	} else {
		fmt.Fprintf(&b, "目标归属：新建议题「%s」并新建目标\n", SafeText(pw.fieldVal(pwFieldTopicTitle)))
	}
	fmt.Fprintf(&b, "目标标题：%s\n", SafeText(pw.startDraft.Title))
	fmt.Fprintf(&b, "顾客原话：%s\n", SafeText(pw.startDraft.Objective))
	if pw.startDemand != nil && pw.startDemand.InterpretObjective != nil && *pw.startDemand.InterpretObjective {
		fmt.Fprintln(&b, pwLanguageScope)
	}
	fmt.Fprintf(&b, "套件与修订：女装售前客服套件（%s v%s）\n\n", uiprotocol.SuiteCustomerServiceID, uiprotocol.SuiteCustomerServiceRev)

	b.WriteString("【店铺、团队与目录有效状态】\n")
	if mat := pwCurrentMaterials(pw); mat != nil {
		pwWriteMaterialsSummary(&b, *mat, "  ")
	} else {
		b.WriteString("  尚未取得单店资料状态，按 Ctrl+R 核实。\n")
	}

	b.WriteString("\n【本次发起顾客条件】\n")
	inheritedCur := pwInheritedCurrency(pw, pw.goal)
	if pw.preview != nil && pw.preview.PresalesDemand != nil {
		pwWriteDemandSummaryWithContext(&b, pw.preview.PresalesDemand, "  ", inheritedCur, pw.goal)
	} else if pw.startDemand != nil {
		curLabel := emptyDash(pw.startDemand.Currency)
		if pw.startDemand.Currency == "" && inheritedCur != "" {
			curLabel = SafeText(inheritedCur) + "（沿用店铺默认）"
		}
		fmt.Fprintf(&b, "  预算：%s · 币种：%s · 款数：%s · 场合：%s\n",
			emptyDash(pw.startDemand.BudgetText), curLabel,
			formatLimitLabel(pw.startDemand.Limit), emptyDash(pw.startDemand.Occasion))
		if len(pw.startDemand.Preferences) > 0 {
			fmt.Fprintf(&b, "  排序偏好：%s\n", SafeText(strings.Join(pw.startDemand.Preferences, "、")))
		}
		if len(pw.startDemand.Constraints) > 0 {
			fmt.Fprintf(&b, "  硬性条件：%s\n", SafeText(strings.Join(pw.startDemand.Constraints, "、")))
		}
		if pw.startDemand.RequestedStore != "" {
			fmt.Fprintf(&b, "  指定店铺：%s\n", SafeText(pw.startDemand.RequestedStore))
		}
	}

	b.WriteString("\n【范围限制、用量与验收条件】\n")
	b.WriteString("  - 范围：仅查当前已授权单店在售有货商品；严禁跨店借用他店信息；禁止自动外发、代下单、收款与售后\n")
	fmt.Fprintf(&b, "  - 用量：本地统计 持有 %d 套 / 成功 %d 次（不扣费）；本次确认仅用于当前任务，绝不自动重派\n",
		pw.boardSummary.HeldSuites, pw.boardSummary.SuccessfulCalls)
	acc := pw.startDraft.Acceptance
	if len(acc) == 0 {
		acc = []string{defaultPresalesAcceptance}
	}
	fmt.Fprintf(&b, "  - 验收：%s\n", SafeText(strings.Join(acc, "；")))
	if pw.preview != nil && len(pw.preview.Notes) > 0 {
		var cleanNotes []string
		for _, n := range pw.preview.Notes {
			if isLegacyPresalesInternalNote(n) {
				continue
			}
			if cleaned := sanitizePresalesDisplayText(n); cleaned != "" {
				cleanNotes = append(cleanNotes, cleaned)
			}
		}
		if len(cleanNotes) > 0 {
			b.WriteString("\n【核验备注】\n")
			for _, n := range cleanNotes {
				fmt.Fprintf(&b, "  * %s\n", n)
			}
		}
	}

	blocked, blockReason := pw.materialsStartBlocked()
	waitingConfirm := pw.pendingConfirm != nil
	waitingPreview := pw.previewLoading && !waitingConfirm
	switch {
	case waitingConfirm:
		b.WriteString("\n【等待核验】已保留本次明确确认（仅绑定当前已见的方案/门店/版本/目标/预算/权限）：只读预览刷新中；核验通过且内容完全一致后才会发起一次，任何变化或失败都会丢弃并要求重新确认。\n")
	case waitingPreview:
		b.WriteString("\n【等待】只读预览刷新中，暂不发起；此时按 y/Enter 会保留这一次确认，待核验一致后仅发起一次。\n")
	case blocked:
		fmt.Fprintf(&b, "\n【阻断】%s\n", blockReason)
	}

	body := wrap(strings.TrimRight(b.String(), "\n"), max(w-4, 10))
	avail := max(height-4, 1)
	pw.startConfirmY = clampInt(pw.startConfirmY, 0, max(len(body)-avail, 0))
	prompt := "  按 y 或 Enter 确认执行 · 按 n 或 Esc 返回修改"
	switch {
	case pw.starting:
		prompt = "  正在向后台发起，请等待回执（不重复派发）…"
	case waitingConfirm:
		prompt = "  已保留本次确认，正在等待只读核验（不会重复发起）· n/Esc 取消本次确认"
	case waitingPreview:
		prompt = "  只读预览刷新中 · y/Enter 保留本次确认 · n/Esc 返回修改"
	case blocked:
		prompt = "  正式资料不可用（禁止用演示替换真实）· 请按 Esc 返回或 Ctrl+R 重核"
	}
	lines := []string{pad("【确认任务 · 客服售前草稿】", w), ""}
	lines = append(lines, slicePaddedLines(body, pw.startConfirmY, avail, w, "  ")...)
	lines = append(lines, "", pad(prompt, w))
	return fitLines(lines, height, w)
}

func (m *model) renderPWActiveView(height int) (string, *tea.Cursor) {
	pw := &m.presalesWF
	hasQA := pw.qa.active() && pw.qaFocused

	if hasQA && m.wide() {
		leftW := max(m.width*46/100, 38)
		rightW := max(m.width-leftW-3, 28)
		leftLines, cursor := m.buildPWActiveQALines(leftW, height, 0)
		rightLines := m.buildPWActiveDeliveryPane(rightW, height)
		return joinColumns(fitLines(leftLines, height, leftW), fitLines(rightLines, height, rightW), leftW, rightW, height), cursor
	}
	if hasQA {
		// 窄屏上下分栏：上方待答控件（保证焦点行可见），下方实时核实交付与依据参考（PgUp/PgDn 滚动，F7 可全屏切详情）。
		topH := max(height*58/100, 8)
		if topH > height-3 {
			topH = max(height-3, 4)
		}
		botH := max(height-topH-1, 2)
		topLines, cursor := m.buildPWActiveQALines(m.width, topH, 0)
		botLines := m.buildPWActiveDeliveryPane(m.width, botH)
		all := append(strings.Split(fitLines(topLines, topH, m.width), "\n"), pad(strings.Repeat("─", m.width), m.width))
		all = append(all, strings.Split(fitLines(botLines, botH, m.width), "\n")...)
		return fitLines(all, height, m.width), cursor
	}
	return fitLines(m.buildPWActiveDeliveryPane(m.width, height), height, m.width), nil
}

func (m *model) buildPWActiveQALines(width, height, yOffset int) ([]string, *tea.Cursor) {
	pw := &m.presalesWF
	qa := &pw.qa
	q := qa.question
	lines := make([]string, 0, 20)
	focusRow := -1

	title := fmt.Sprintf("【就地待答 · %s · 原目标 %s(r%d)】", SafeText(qaKindDisplayLabel(q)), SafeText(qa.goalID), qa.goalRev)
	scoreBlocked := q.Kind == "score" && pw.isScoreQuestionBlocked()
	if scoreBlocked {
		title = fmt.Sprintf("【评分已禁用 · 草稿已撤回 · 原目标 %s(r%d)】", SafeText(qa.goalID), qa.goalRev)
	}
	lines = append(lines, pad(title, width))
	lines = appendWrappedLines(lines, " 问题："+sanitizePresalesDisplayText(q.Prompt), width)
	if q.Purpose != "" {
		lines = appendWrappedLines(lines, " 用途："+sanitizePresalesDisplayText(q.Purpose), width)
	}
	if q.Kind == "score" {
		lines = appendWrappedLines(lines, " 说明：仅评价本草稿帮助度，不评价客服人员，绝不触发发送或重跑。", width)
		if scoreBlocked {
			lines = appendWrappedLines(lines, " 【已撤回 · 不可沿用或评分】对应草稿已撤回，旧正文与举证已隐藏，禁止提交或跳过评分；请按 Esc 收起后按 r 原目标重开。", width)
		}
	}
	lines = append(lines, pad("", width))

	type inputPlacement struct {
		row    int
		prefix string
		in     *textinput.Model
	}
	var inputs []inputPlacement

	switch q.Kind {
	case "single", "multi":
		multi := q.Kind == "multi"
		if multi {
			hint := "空格勾选/取消，Enter 原地续跑"
			if q.MinSelect > 0 || q.MaxSelect > 0 {
				hint += fmt.Sprintf("（选 %d–%d 项）", q.MinSelect, q.MaxSelect)
			}
			lines = append(lines, pad(" "+hint, width))
		}
		for i, opt := range q.Options {
			if i == qa.optCursor && qa.focus == 0 {
				focusRow = len(lines)
			}
			txt := selectMark(i == qa.optCursor && qa.focus == 0) + qaChoiceBox(multi, i == qa.optCursor, qa.selected[opt.ID]) + SafeText(opt.Label)
			if multi && opt.Exclusive {
				txt += "（互斥）"
			}
			if opt.Description != "" {
				txt += " — " + SafeText(opt.Description)
			}
			lines = append(lines, pad(txt, width))
		}
		if q.AllowCustom {
			focused := qa.optCursor == len(q.Options)
			if focused || qa.focus == 1 {
				focusRow = len(lines)
			}
			prefix := selectMark(focused || qa.focus == 1) + qaChoiceBox(multi, focused, qa.useCustom) + "自填："
			inputs = append(inputs, inputPlacement{row: len(lines), prefix: prefix, in: &qa.textInput})
			lines = append(lines, "")
		}
	case "text":
		if q.AllowEmpty {
			lines = append(lines, pad(" 允许留空直接回车跳过", width))
		}
		focusRow = len(lines)
		inputs = append(inputs, inputPlacement{row: len(lines), prefix: "> 答复：", in: &qa.textInput})
		lines = append(lines, "")
	case "score":
		for _, ln := range qaScoreSpecLines(q.Score) {
			lines = appendWrappedLines(lines, " "+ln, width)
		}
		if qa.focus == 0 {
			focusRow = len(lines)
		}
		inputs = append(inputs, inputPlacement{row: len(lines), prefix: selectMark(qa.focus == 0) + "分值：", in: &qa.scoreInput})
		lines = append(lines, "")
		if qa.focus == 1 {
			focusRow = len(lines)
		}
		inputs = append(inputs, inputPlacement{row: len(lines), prefix: selectMark(qa.focus == 1) + "评语：", in: &qa.commentInput})
		lines = append(lines, "")
	}

	if draft := strings.TrimSpace(m.chat.input.Value()); draft != "" && pw.returnMode == modeChat {
		lines = appendWrappedLines(lines, fmt.Sprintf(" （主对话普通草稿 %d 字已保留，不会被覆盖）", len([]rune(draft))), width)
	}

	// 计算滚动偏移，确保聚焦选项/输入行在短终端下始终可见且终端光标精确对齐。
	pw.qaScroll = visibleOffset(pw.qaScroll, focusRow, focusRow, height, len(lines))
	var cursor *tea.Cursor
	for _, inp := range inputs {
		visRow := inp.row - pw.qaScroll
		line, cur := renderBoardInputLine(inp.prefix, inp.in, width, yOffset+visRow, yOffset+height)
		lines[inp.row] = line
		if cur != nil && visRow >= 0 && visRow < height {
			cursor = cur
		}
	}
	out := make([]string, 0, height)
	for i := pw.qaScroll; i < len(lines) && len(out) < height; i++ {
		out = append(out, pad(lines[i], width))
	}
	return out, cursor
}

func (m *model) buildPWActiveDeliveryPane(width, height int) []string {
	pw := &m.presalesWF
	head := "交付复核 · 草稿与来源依据分离（↑↓/PgUp/PgDn 滚 · v 复核 · r 重开）"
	if pw.qa.active() && pw.qaFocused {
		head = "目标详情与交付参考（PgUp/PgDn 滚 · F7 切全屏详情 · Ctrl+V 复核）"
	}
	wrapped := wrap(m.buildPWActiveDetailText(), max(width-2, 12))
	avail := max(height-1, 1)
	pw.activeScroll = clampInt(pw.activeScroll, 0, max(len(wrapped)-avail, 0))
	out := append([]string{pad(head, width)}, slicePaddedLines(wrapped, pw.activeScroll, avail, width, " ")...)
	return out
}

func pwPresalesDraftDecisionLabel(d *uiprotocol.BoardDelivery) string {
	if d != nil && d.Review != nil && d.Review.Status == uiprotocol.BoardDeliveryReviewAccepted {
		return "客服已采纳"
	}
	return "待人工复核"
}

func (m *model) buildPWActiveDetailText() string {
	pw := &m.presalesWF
	var b strings.Builder

	if pw.goal == nil {
		return "尚未绑定客服目标；按 n 进入表单创建或按 Ctrl+R 刷新。"
	}
	g := *pw.goal
	fmt.Fprintf(&b, "目标：%s（%s · 修订 r%d / 规格 r%d · %s）\n",
		SafeText(g.Title), SafeText(g.ID), g.Revision, g.SpecRevision, firstNonEmpty(SafeText(g.StatusLabel), SafeText(g.Status)))
	if g.Objective != "" {
		fmt.Fprintf(&b, "顾客原话：%s\n", SafeText(g.Objective))
	}
	if mat := pwCurrentMaterials(pw); mat != nil {
		pwWriteMaterialsSummary(&b, *mat, "")
	}
	fmt.Fprintf(&b, "本地用量：持有 %d 套 / 成功 %d 次（不扣费）· 未外发、禁止自动外发\n",
		pw.boardSummary.HeldSuites, pw.boardSummary.SuccessfulCalls)

	// 结构化顾客条件
	demand := g.PresalesDemand
	if demand == nil && pw.lastPresales != nil {
		demand = pw.lastPresales.Demand
	}
	if demand != nil {
		b.WriteString("\n【已确认顾客条件】\n")
		pwWriteDemandSummaryWithContext(&b, demand, "  ", pwInheritedCurrency(pw, &g), &g)
	}

	// 后台实例变化最高优先级警示
	if pw.backendChanged {
		b.WriteString("\n【后台实例已变化 · 旧页面已失效】\n")
		b.WriteString("  检测到后台已重启或切换实例，原待审草稿已撤回为不可沿用状态，旧正文与举证已隐藏，严禁沿旧实例提交或外发。\n")
		b.WriteString("  您的输入与绑定记录已保留，请退出后重新连接目标后台复核。\n")
	}

	// 最新交付物与权威实时复核结论（确保已撤回交付绝不被过期 Valid=true 缓存覆盖）
	latest := pwLatestDelivery(pw)
	dc := pwEffectiveDeliveryCheck(pw, latest)

	if dc != nil {
		b.WriteString("\n【实时交付复核状态】\n")
		if dc.Valid && !dc.Withdrawn && !pw.backendChanged {
			fmt.Fprintf(&b, "  结论：有效 · %s（草稿 v%d · 单店修订 v%s · 未外发）\n",
				pwPresalesDraftDecisionLabel(latest), dc.DeliveryVersion, firstNonEmpty(SafeText(dc.CurrentRevision), "-"))
		} else {
			fmt.Fprintf(&b, "  结论：【已撤回 · 不可沿用】（草稿 v%d · 原因：%s）\n",
				dc.DeliveryVersion, pwReasonLabel(dc.Reason))
			if dc.PriorRevision != "" || dc.CurrentRevision != "" {
				fmt.Fprintf(&b, "  修订对比：原草稿修订 v%s → 当前单店修订 v%s\n",
					emptyDash(dc.PriorRevision), emptyDash(dc.CurrentRevision))
			}
		}
		if dc.Summary != "" {
			fmt.Fprintf(&b, "  详情：%s\n", sanitizePresalesDisplayText(dc.Summary))
		}
		if len(dc.Conflicts) > 0 {
			b.WriteString("  冲突明细：\n")
			for _, cf := range dc.Conflicts {
				fmt.Fprintf(&b, "    ! [%s] %s %s：%s\n",
					pwReasonLabel(cf.Kind), SafeText(cf.SKU), SafeText(cf.Receipt), sanitizePresalesDisplayText(cf.Detail))
			}
		}
	}

	// 无匹配 / 待补资料非草稿终态
	if pw.lastPresales != nil && (pw.lastPresales.Status == uiprotocol.GoalsStartPresalesStatusNoMatch ||
		pw.lastPresales.Status == uiprotocol.GoalsStartPresalesStatusNeedsMaterials) {
		fmt.Fprintf(&b, "\n【本轮状态：%s（%s）】\n",
			SafeText(pw.lastPresales.StatusLabel), pwReasonLabel(pw.lastPresales.Reason))
		if pw.lastPresales.Summary != "" {
			fmt.Fprintf(&b, "  说明：%s\n", sanitizePresalesDisplayText(pw.lastPresales.Summary))
		}
		if pw.lastPresales.Status == uiprotocol.GoalsStartPresalesStatusNoMatch {
			b.WriteString("  原则：无合资格在售有货商品，绝不凑数、绝不借用他店商品；按 r 可原目标重开调整条件。\n")
		}
		for _, query := range pw.lastPresales.FitQueries {
			fmt.Fprintf(&b, "  单店 %s · 查询 %s · 修订 %s · %s\n",
				SafeText(pw.lastPresales.Materials.Store), SafeText(query.ID), SafeText(query.Revision), query.AsOf.Format(time.RFC3339))
			for _, item := range query.Observations {
				fmt.Fprintf(&b, "    %s %s %s · %s · 尺码表 %s %s · 回执 %s\n",
					SafeText(item.Style), SafeText(item.Color), SafeText(item.Size), pwReasonLabel(item.State),
					SafeText(item.Guide), SafeText(item.GuideRevision), SafeText(item.Receipt))
			}
		}
		for _, cf := range pw.lastPresales.Conflicts {
			fmt.Fprintf(&b, "  ! 冲突 [%s] %s：%s\n", pwReasonLabel(cf.Kind), SafeText(cf.SKU), sanitizePresalesDisplayText(cf.Detail))
		}
		var lastNotices []string
		for _, gap := range pw.lastPresales.Gaps {
			if isLegacyPresalesInternalNote(gap) {
				continue
			}
			if cleaned := sanitizePresalesDisplayText(gap); cleaned != "" {
				if isPresalesPolicyNotice(cleaned) {
					lastNotices = appendUniqueText(lastNotices, cleaned)
					continue
				}
				fmt.Fprintf(&b, "  * 缺口：%s\n", cleaned)
			}
		}
		for _, n := range lastNotices {
			fmt.Fprintf(&b, "  说明/限制：%s\n", n)
		}
	}

	// 最新交付物：对客草稿与内部来源依据严格分开展示；一旦撤回/失效，彻底隐藏旧正文与逐款举证！
	if latest != nil {
		withdrawn := pwIsDeliveryWithdrawn(latest, dc, pw.backendChanged)

		if withdrawn {
			fmt.Fprintf(&b, "\n【对客回复草稿 v%d · 已撤回，不可沿用或外发】\n", latest.Version)
			b.WriteString("  （因变价、缺货、过期、换店、撤权、条件无匹配或后台实例变化，该草稿已自动撤回，旧正文与逐款举证已隐藏，禁止沿用、评分或发送给顾客。）\n")
		} else {
			fmt.Fprintf(&b, "\n【对客回复草稿 v%d · %s · 禁止自动外发】\n", latest.Version, pwPresalesDraftDecisionLabel(latest))
			if latest.Draft != "" {
				b.WriteString(indentLines(SafeText(latest.Draft), "  ") + "\n")
			} else if latest.Summary != "" {
				fmt.Fprintf(&b, "  %s\n", sanitizePresalesDisplayText(latest.Summary))
			}
		}

		writeBoardDeliveryReview(&b, *latest, "  ")
		// 内部来源与依据区（与对客草稿明确隔离；失效/撤回时隐藏举证与待核实项，仅保留版本与修订审计信息）
		b.WriteString("\n【内部来源与依据（仅供人工复核，与对客草稿分开）】\n")
		statusText := firstNonEmpty(SafeText(latest.StatusLabel), SafeText(latest.Status))
		if withdrawn {
			statusText = "已撤回"
		}
		fmt.Fprintf(&b, "  草稿标识：%s · 版本 v%d · 状态 %s\n", SafeText(latest.ID), latest.Version, statusText)
		if latest.SourceRevision != "" || latest.SourceDigest != "" {
			fmt.Fprintf(&b, "  单店修订：v%s · 摘要 %s\n", emptyDash(latest.SourceRevision), emptyDash(shortDigest(latest.SourceDigest)))
		}
		if withdrawn {
			b.WriteString("  举证与正文：已隐藏（草稿已撤回，不可沿用或评分）\n")
		} else {
			if latest.SourceNote != "" {
				fmt.Fprintf(&b, "  来源说明：%s\n", sanitizePresalesDisplayText(latest.SourceNote))
			}
			evidence := latest.Evidence
			if len(evidence) == 0 && pw.lastPresales != nil {
				evidence = pw.lastPresales.Evidence
			}
			if len(evidence) > 0 {
				for _, ev := range evidence {
					vTag := "待核"
					if ev.Verified {
						vTag = "已核实"
					}
					head := fmt.Sprintf("  - [%s] %s", vTag, SafeText(firstNonEmpty(ev.Source, "来源")))
					if ev.RefID != "" {
						head += " #" + SafeText(ev.RefID)
					}
					if ev.Revision != "" {
						head += " (rev " + SafeText(ev.Revision) + ")"
					}
					if ev.Snippet != "" {
						head += "：" + SafeText(ev.Snippet)
					}
					if ev.Note != "" {
						head += " · " + sanitizePresalesDisplayText(ev.Note)
					}
					b.WriteString(head + "\n")
				}
			} else {
				fmt.Fprintf(&b, "  证据条目数：%d\n", latest.EvidenceCount)
			}

			// 未满足项 / 待核实项 / 冲突
			checks := latest.PendingChecks
			if len(checks) == 0 && pw.lastPresales != nil {
				checks = pw.lastPresales.PendingChecks
			}
			if len(checks) > 0 || len(latest.Conflicts) > 0 {
				b.WriteString("\n【未满足项与待人工核实项】\n")
				for _, ck := range checks {
					if cleaned := sanitizePresalesDisplayText(ck); cleaned != "" {
						fmt.Fprintf(&b, "  * %s\n", cleaned)
					}
				}
				for _, cf := range latest.Conflicts {
					if cleaned := sanitizePresalesDisplayText(cf); cleaned != "" {
						fmt.Fprintf(&b, "  ! 冲突：%s\n", cleaned)
					}
				}
			}
		}
	}

	// 评分记录（保留所有历史版本评分）
	if len(g.Scores) > 0 {
		b.WriteString("\n【评分记录（评价草稿帮助度，绝不触发发送）】\n")
		for _, sc := range g.Scores {
			val := "已跳过"
			if !sc.Skipped && sc.Value != nil {
				val = fmt.Sprintf("%g 分", *sc.Value)
			}
			line := fmt.Sprintf("  - 交付 v%d · %s · %s", sc.DeliveryVersion, SafeText(firstNonEmpty(sc.RaterLabel, sc.RaterKind)), val)
			if sc.Comment != "" {
				line += " · " + SafeText(sc.Comment)
			}
			b.WriteString(line + "\n")
		}
	}

	// 历史交付版本列表（证明修订更换与重开后历史保留旧版本修订；已撤回版本绝不泄露旧正文）
	if len(g.Deliveries) > 1 {
		b.WriteString("\n【全部历史交付版本（原目标保留旧修订）】\n")
		for i := len(g.Deliveries) - 1; i >= 0; i-- {
			d := g.Deliveries[i]
			dWithdrawn := pwIsDeliveryWithdrawn(&d, dc, pw.backendChanged)
			if dWithdrawn {
				fmt.Fprintf(&b, "  - v%d [已撤回] 单店修订 v%s · 正文与举证已隐藏，不可沿用\n",
					d.Version, emptyDash(d.SourceRevision))
				continue
			}
			fmt.Fprintf(&b, "  - v%d [%s] 单店修订 v%s · 证据 %d 条 · %s\n",
				d.Version, firstNonEmpty(SafeText(d.StatusLabel), SafeText(d.Status)),
				emptyDash(d.SourceRevision), d.EvidenceCount,
				clip(sanitizePresalesDisplayText(firstNonEmpty(d.Summary, lineText(d.Draft))), 60))
		}
	}

	if len(g.Acceptance) > 0 {
		b.WriteString("\n【目标验收条件】\n")
		for _, a := range g.Acceptance {
			fmt.Fprintf(&b, "  - %s\n", SafeText(a))
		}
	}

	return strings.TrimRight(b.String(), "\n")
}

func (m *model) renderPWReopenForm(height int) (string, *tea.Cursor) {
	pw := &m.presalesWF
	w := m.width
	head := pad("【原目标重新打开 · 保留原目标 ID 与全部历史交付、依据和评分】", w)
	sub := pad("  Tab/↑↓ 切字段 · 空格切撤回开关 · Enter 预览重开确认 · Esc 取消", w)
	if pw.backendChanged {
		sub = pad("  【后台实例已变化】已禁止沿旧实例提交；表单草稿已保留，请退出后重新连接。", w)
	} else if pw.isCurrentDeliveryWithdrawn() {
		dc := pwEffectiveDeliveryCheck(pw, pwLatestDelivery(pw))
		reasonCode, reasonText := pwWithdrawnReasonInfo(pwLatestDelivery(pw), dc)
		sub = pad(fmt.Sprintf("  【已撤回 · 不可沿用】现稿已撤回（%s），旧正文与举证已隐藏；已保留当前重开表单输入。", pwReasonDisplay(reasonCode, reasonText)), w)
	}
	bodyH := max(height-2, 1)

	pw.reopenScroll = visibleOffset(pw.reopenScroll, pw.reopenIdx, pw.reopenIdx, bodyH, len(pw.reopenFields))
	lines := []string{head, sub}
	var cursor *tea.Cursor
	for i := pw.reopenScroll; i < len(pw.reopenFields) && len(lines) < height; i++ {
		f := &pw.reopenFields[i]
		mark := selectMark(i == pw.reopenIdx)
		if i == pwReopenFieldLanguage {
			lines = append(lines, pad(mark+pwLanguageChoice(pw.reopenInterpretObjective), w))
			continue
		}
		if i == pwReopenFieldWithdraw {
			state := "否（保留当前待审稿直至新版替代）"
			if pw.reopenWithdraw {
				state = "是（立即撤回当前待审旧稿）"
			}
			lines = append(lines, pad(fmt.Sprintf("%s%s：%s  [空格切换]", mark, f.label, state), w))
			continue
		}
		line, cur := renderBoardInputLine(mark+f.label+"：", &f.input, w, len(lines), height)
		lines = append(lines, line)
		if i == pw.reopenIdx && cur != nil {
			cursor = cur
		}
	}
	return fitLines(lines, height, w), cursor
}

func (m *model) renderPWReopenConfirmView(height int) string {
	pw := &m.presalesWF
	w := m.width
	var body []string
	wrapW := max(w-4, 10)
	staleRev := pw.reopenConfirmArgs != nil && pw.goal != nil && pw.goal.Revision != pw.reopenConfirmArgs.ExpectedRevision
	bindingStale := pw.reopenConfirmArgs != nil && pw.reopenConfirmBinding != nil && pw.reopenConfirmBinding.stale(pw)
	if pw.backendChanged {
		body = append(body, wrap("【后台实例已变化 · 禁止提交】检测到后台已重启或切换实例，旧确认已失效，未重派；表单输入已保留。", wrapW)...)
	}
	if pw.isCurrentDeliveryWithdrawn() {
		dc := pwEffectiveDeliveryCheck(pw, pwLatestDelivery(pw))
		reasonCode, reasonText := pwWithdrawnReasonInfo(pwLatestDelivery(pw), dc)
		body = append(body, wrap(fmt.Sprintf("【实时同步 · 草稿已撤回】原草稿已撤回（%s），旧正文与举证已隐藏，不可沿用或评分。", pwReasonDisplay(reasonCode, reasonText)), wrapW)...)
	}
	if staleRev {
		body = append(body, wrap(fmt.Sprintf("【跨端修订已更新】本确认页基于 r%d，当前目标已更新至 r%d；禁止沿旧修订直接提交，请按 Esc 返回重开表单核对后再确认。",
			pw.reopenConfirmArgs.ExpectedRevision, pw.goal.Revision), wrapW)...)
	} else if bindingStale {
		body = append(body, wrap("【草稿状态已变化】本确认页所基于的草稿核对结果已变化，禁止沿旧确认提交；请按 Esc 返回重开表单重新核对。", wrapW)...)
	}
	for _, s := range pw.reopenConfirmLines {
		if pw.isCurrentDeliveryWithdrawn() && strings.HasPrefix(strings.TrimSpace(s), "撤回当前待审旧稿：") {
			s = "撤回当前待审旧稿：当前草稿已撤回，无需再次撤回；重开不会恢复旧稿，需按 w 重新核对并起草新版。"
		}
		body = append(body, wrap(sanitizePresalesDisplayText(s), wrapW)...)
	}
	avail := max(height-4, 1)
	pw.reopenConfirmY = clampInt(pw.reopenConfirmY, 0, max(len(body)-avail, 0))
	prompt := "  按 y 或 Enter 确认在原目标重开 · 按 n 或 Esc 返回修改"
	if pw.applying {
		prompt = "  正在提交原目标重开，请等待回执…"
	} else if pw.backendChanged {
		prompt = "  后台实例已变化（禁止提交）· 按 Esc 返回保留表单草稿"
	} else if staleRev {
		prompt = "  目标修订已变化（禁止沿旧修订提交）· 按 Esc 返回重开表单重新核对"
	} else if bindingStale {
		prompt = "  草稿状态已变化（禁止沿旧确认提交）· 按 Esc 返回重开表单重新核对"
	} else if pw.isCurrentDeliveryWithdrawn() {
		prompt = "  按 y 或 Enter 确认重开（仅更新条件，不恢复旧稿）· 按 n 或 Esc 返回修改"
	}
	lines := []string{pad("【确认重新打开原客服目标】", w), ""}
	lines = append(lines, slicePaddedLines(body, pw.reopenConfirmY, avail, w, "  ")...)
	lines = append(lines, "", pad(prompt, w))
	return fitLines(lines, height, w)
}

// --- 以下为针对已有看板交付页（board_view.go）与主对话（chat_goal_view.go）的最小渲染扩展 ---

// presalesCheckInvalidForDelivery 判断实时核对是否已判定指定客服草稿不可沿用；
// 仅匹配同一交付的核对结果生效，绝不把其他版本的失效状态误伤当前展示。
func presalesCheckInvalidForDelivery(chk *uiprotocol.PresalesDeliveryCheckOut, d uiprotocol.BoardDelivery) bool {
	if chk == nil || d.Kind != "presales_draft" {
		return false
	}
	if chk.DeliveryID != "" && chk.DeliveryID != d.ID {
		return false
	}
	return !chk.Valid || chk.Withdrawn
}

// appendBoardGoalPresalesLines 在看板详情页（boardGoalLines）补充客服顾客条件、实时交付复核状态与操作提示。
func appendBoardGoalPresalesLines(b *strings.Builder, g uiprotocol.BoardGoal) {
	if g.Suite == nil || g.Suite.SuiteID != uiprotocol.SuiteCustomerServiceID {
		return
	}
	if g.PresalesDemand != nil {
		b.WriteString("\n【顾客条件】\n")
		pwWriteDemandSummaryWithContext(b, g.PresalesDemand, "  ", "", &g)
	}
	latest := pwLatestPresalesDeliveryFromGoal(g)
	chk := pwEnrichWithdrawnCheck(g.PresalesCheck, latest)
	if chk == nil && latest != nil && (latest.Status == "withdrawn" || latest.Status == "superseded") {
		reasonCode, reasonText := pwWithdrawnReasonInfo(latest, nil)
		chk = &uiprotocol.PresalesDeliveryCheckOut{
			GoalID:          g.ID,
			DeliveryID:      latest.ID,
			DeliveryVersion: latest.Version,
			Valid:           false,
			Withdrawn:       true,
			Reason:          reasonCode,
			Summary:         sanitizePresalesDisplayText(firstNonEmpty(reasonText, "旧数据未记录撤回原因。")),
			PriorRevision:   latest.SourceRevision,
			Revision:        g.Revision,
		}
	}
	if chk != nil {
		b.WriteString("\n【交付实时核实】\n")
		if chk.Valid && !chk.Withdrawn && (latest == nil || (latest.Status != "withdrawn" && latest.Status != "superseded")) {
			fmt.Fprintf(b, "  状态：有效 · %s（v%d · 修订 v%s · 禁止自动外发）\n",
				pwPresalesDraftDecisionLabel(latest), chk.DeliveryVersion, emptyDash(chk.CurrentRevision))
		} else {
			fmt.Fprintf(b, "  状态：【已撤回 · 不可沿用】（v%d · 原因：%s）\n",
				chk.DeliveryVersion, pwReasonDisplay(chk.Reason, chk.Summary))
			if chk.Summary != "" {
				fmt.Fprintf(b, "  详情：%s\n", sanitizePresalesDisplayText(chk.Summary))
			}
			for _, cf := range chk.Conflicts {
				fmt.Fprintf(b, "  ! 冲突 [%s] %s：%s\n", pwReasonLabel(cf.Kind), SafeText(cf.SKU), sanitizePresalesDisplayText(cf.Detail))
			}
		}
	}
	b.WriteString("  售前工作台：按 F8 打开完整复核与条件面板 · 按 f 实时复核交付 · 按 i 采纳或退回草稿 · 按 o 原目标重开 · 按 s 管理单店客服资料\n")
}

// writePresalesEnhancedDeliveryBody 增强看板交付物展示：撤回草稿严禁沿用，失效时彻底隐藏正文与逐款举证，有效草稿与内部依据清晰分开。
// checkInvalid 表示实时核对已判定该交付不可沿用（即使持久化状态仍为待审），同样必须隐藏摘要、来源依据与历史原话。
func writePresalesEnhancedDeliveryBody(b *strings.Builder, d uiprotocol.BoardDelivery, indent string, checkInvalid bool) {
	withdrawn := d.Status == "withdrawn" || d.Status == "superseded" || checkInvalid
	if d.SourceRevision != "" || d.SourceDigest != "" {
		fmt.Fprintf(b, "%s单店修订：v%s · 摘要 %s\n", indent, emptyDash(d.SourceRevision), emptyDash(shortDigest(d.SourceDigest)))
	}
	if withdrawn {
		fmt.Fprintf(b, "%s【草稿已撤回 · 不可沿用或外发】（旧正文与逐款举证已隐藏，禁止沿用或评分）\n", indent)
		if len(d.Conflicts) > 0 {
			fmt.Fprintf(b, "%s冲突明细：\n", indent)
			for _, cf := range d.Conflicts {
				if cleaned := sanitizePresalesDisplayText(cf); cleaned != "" {
					fmt.Fprintf(b, "%s  ! %s\n", indent, cleaned)
				}
			}
		}
		return
	}
	if page := d.InteractiveResource; page != nil {
		fmt.Fprintf(b, "%s交互资源：%s/%s v%d · 单店只读 · 在 Web 工作台核对当前报价\n", indent,
			SafeText(page.Source), SafeText(page.PackageID), page.Revision)
	}
	if d.Summary != "" {
		fmt.Fprintf(b, "%s摘要：%s\n", indent, sanitizePresalesDisplayText(d.Summary))
	}
	if d.Draft != "" {
		fmt.Fprintf(b, "%s草稿内容（待人工复核 · 禁止自动外发）：\n%s\n", indent, indentLines(SafeText(d.Draft), indent+"  "))
	}
	if d.SourceNote != "" {
		fmt.Fprintf(b, "%s来源依据：%s\n", indent, sanitizePresalesDisplayText(d.SourceNote))
	}
	if len(d.Evidence) > 0 {
		fmt.Fprintf(b, "%s内部依据（与对客草稿分开）：\n", indent)
		for _, ev := range d.Evidence {
			head := SafeText(firstNonEmpty(ev.Source, "来源"))
			if ev.RefID != "" {
				head += " #" + SafeText(ev.RefID)
			}
			if ev.Revision != "" {
				head += " (rev " + SafeText(ev.Revision) + ")"
			}
			if ev.Snippet != "" {
				head += "：" + SafeText(ev.Snippet)
			}
			fmt.Fprintf(b, "%s  - %s\n", indent, head)
		}
	}
	if len(d.PendingChecks) > 0 {
		fmt.Fprintf(b, "%s待核实项：\n", indent)
		for _, ck := range d.PendingChecks {
			if cleaned := sanitizePresalesDisplayText(ck); cleaned != "" {
				fmt.Fprintf(b, "%s  * %s\n", indent, cleaned)
			}
		}
	}
	if len(d.Conflicts) > 0 {
		fmt.Fprintf(b, "%s冲突明细：\n", indent)
		for _, cf := range d.Conflicts {
			if cleaned := sanitizePresalesDisplayText(cf); cleaned != "" {
				fmt.Fprintf(b, "%s  ! %s\n", indent, cleaned)
			}
		}
	}
}

func isPresalesGoalPlan(plan *GoalPlan) bool {
	if plan == nil {
		return false
	}
	if plan.StartArgs.SuiteID == uiprotocol.SuiteCustomerServiceID {
		return true
	}
	return plan.StartArgs.SuiteID == "" && plan.Preview.Suggestion != nil &&
		plan.Preview.Suggestion.Recommended == uiprotocol.SuiteCustomerServiceID
}

// isLegacyPresalesUnsupportedGap 识别旧宿主遗留的“本入口暂不支持客服/独立客服单元接入”占位缺口，
// 确保终端永不向用户暴露此类过时硬编码拒词。
func isLegacyPresalesUnsupportedGap(gap string) bool {
	s := strings.TrimSpace(SafeText(gap))
	if s == "" {
		return false
	}
	return strings.Contains(s, "本入口暂不支持客服") ||
		strings.Contains(s, "暂不支持客服") ||
		strings.Contains(s, "独立客服单元接入") ||
		(strings.Contains(s, "customer-service") && strings.Contains(s, "本入口暂不可启动"))
}

// presalesGoalPlanGaps 提取客服售前方案的真实缺口（过滤旧宿主占位拒词，且不混入编程执行缺口）。
// legacyOnly=true 表示方案原本只被旧宿主占位拒词阻断，实店资料与客服套件本身无缺口，可直接按 F8 核对并发起。
func presalesGoalPlanGaps(plan *GoalPlan) (realGaps []string, legacyOnly bool) {
	if plan == nil {
		return nil, false
	}
	sawLegacy := false
	for _, gap := range plan.Gaps {
		if isLegacyPresalesUnsupportedGap(gap) {
			sawLegacy = true
			continue
		}
		if clean := goalNaturalGap(gap); clean != "" {
			realGaps = appendUniqueText(realGaps, clean)
		}
	}
	if !plan.Ready {
		if mat := plan.Preview.PresalesMaterials; mat != nil {
			for _, g := range mat.Gaps {
				if isLegacyPresalesInternalNote(g) || isPresalesPolicyNotice(g) {
					continue
				}
				if clean := sanitizePresalesDisplayText(goalNaturalGap(g)); clean != "" {
					realGaps = appendUniqueText(realGaps, clean)
				}
			}
			if !mat.FormalImported && !mat.Synthetic && len(mat.Gaps) == 0 {
				realGaps = appendUniqueText(realGaps, "正式单店资料不可用（禁止用演示替换真实门店）")
			}
		}
		for _, opt := range plan.Preview.ManualOptions {
			if opt.SuiteID != uiprotocol.SuiteCustomerServiceID {
				continue
			}
			switch opt.Status {
			case uiprotocol.GoalsPreviewNeedsAuthorization, uiprotocol.GoalsPreviewNotOffered:
				realGaps = appendUniqueText(realGaps, firstNonEmpty(sanitizePresalesDisplayText(goalNaturalGap(opt.Reason)), "客服套件未获授权或已停用"))
			case uiprotocol.GoalsPreviewNeedsConfig:
				realGaps = appendUniqueText(realGaps, firstNonEmpty(sanitizePresalesDisplayText(goalNaturalGap(opt.Reason)), "正式单店资料未配置或已失效"))
			}
		}
	}
	if len(realGaps) == 0 && sawLegacy {
		return nil, true
	}
	return realGaps, false
}

func isPresalesGoalRun(run *chatGoalRun) bool {
	if run == nil || run.task != nil {
		return false
	}
	if run.result.SuiteID == uiprotocol.SuiteCustomerServiceID || run.result.Presales != nil {
		return true
	}
	return run.boardGoal != nil && run.boardGoal.Suite != nil && run.boardGoal.Suite.SuiteID == uiprotocol.SuiteCustomerServiceID
}

// chatGoalPlanPresalesLines 在主对话就地展示客服售前方案预览：
// 店铺、团队、目录有效状态、顾客条件与缺项、范围限制、用量与验收条件，禁止演示冒充真实，
// 且永不暴露“本入口暂不支持客服”等旧占位拒词。
func (m *model) chatGoalPlanPresalesLines(plan *GoalPlan, width int) []string {
	if plan == nil {
		return nil
	}
	var lines []string
	add := func(s string) {
		if strings.TrimSpace(s) == "" {
			return
		}
		lines = append(lines, wrap(SafeText(s), width)...)
	}
	draft := goalPlanDraft(plan)
	realGaps, legacyOnly := presalesGoalPlanGaps(plan)
	switch {
	case plan.Ready:
		add("── 确认任务 · 客服售前草稿 ──")
	case legacyOnly:
		add("── 任务详情 · 客服售前草稿 ──")
	default:
		add("── 任务详情 · 暂不可执行 ──")
	}
	if draft.Title != "" {
		add("标题：" + draft.Title)
	}
	if draft.Objective != "" {
		add("需求：" + draft.Objective)
	}
	if adviser := m.goalPlanAdviserLine(plan); adviser != "" {
		add("顾问：" + adviser)
	}
	add(fmt.Sprintf("套件：女装售前客服套件（%s v%s）", uiprotocol.SuiteCustomerServiceID, uiprotocol.SuiteCustomerServiceRev))
	if mat := plan.Preview.PresalesMaterials; mat != nil {
		var mb strings.Builder
		pwWriteMaterialsSummary(&mb, *mat, "")
		for _, ln := range strings.Split(strings.TrimRight(mb.String(), "\n"), "\n") {
			add(ln)
		}
	}
	if plan.Preview.PresalesDemand != nil {
		var db strings.Builder
		pwWriteDemandSummaryWithContext(&db, plan.Preview.PresalesDemand, "", pwMaterialsDefaultCurrency(plan.Preview.PresalesMaterials), nil)
		for _, ln := range strings.Split(strings.TrimRight(db.String(), "\n"), "\n") {
			add(ln)
		}
	}
	add("范围：仅限当前已授权单店在售有货资料，严禁跨店借用他店信息；仅交付待人工复核草稿，禁止自动外发、代下单、收款或售后。")
	add(fmt.Sprintf("用量：本地统计 持有 %d 套 / 成功 %d 次（仅本地计数，不扣费）。",
		m.board.data.Summary.HeldSuites, m.board.data.Summary.SuccessfulCalls))
	if resources := formatResourceSuggestSummary(planResources(plan)); resources != "" {
		if hasGoalPlanExpandableDetail(plan) && !m.chat.goal.resourcesExpanded {
			resources += resourceSuggestExpandHint
		}
		add(resources)
	}
	if len(draft.Acceptance) > 0 {
		add("验收：" + strings.Join(draft.Acceptance, "；"))
	} else {
		add("验收：" + defaultPresalesAcceptance)
	}
	if !plan.Ready && !legacyOnly {
		if len(realGaps) == 0 {
			realGaps = []string{"请核实授权单店资料与顾客条件"}
		}
		add("缺口：" + strings.Join(realGaps, "；"))
	}
	if plan.PlanDigest != "" {
		add("核对号：" + goalDisplayID(plan.PlanDigest))
	}
	if m.chat.goal.resourcesExpanded {
		lines = append(lines, m.formatGoalPlanExpandableDetailLines(plan, width)...)
	}
	switch {
	case plan.Ready:
		add("手动发送“确认执行”以开始任务，也可按 F8 打开售前表单修改条件。")
	case legacyOnly:
		add("按 F8 核对单店资料与顾客条件，再确认执行。当前需求已填入客服售前草稿工作台。")
	default:
		add("请先按 F2 再按 s 管理授权单店资料，或按 F8 核对任务条件。")
	}
	return lines
}

// chatGoalRunPresalesLines 在主对话内就地展示已启动客服目标的进展、草稿/依据分离、实时核实状态与工作台入口。
func (m *model) chatGoalRunPresalesLines(run *chatGoalRun, width int) []string {
	if run == nil {
		return nil
	}
	var lines []string
	add := func(s string) {
		if strings.TrimSpace(s) == "" {
			return
		}
		lines = append(lines, wrap(SafeText(s), width)...)
	}
	var g uiprotocol.BoardGoal
	if run.boardGoal != nil {
		g = *run.boardGoal
	} else {
		g = boardGoalFromStartReceipt(run.result)
	}
	title := firstNonEmpty(strings.TrimSpace(g.Title), goalDisplayID(g.ID))
	add("── 客服售前目标 · " + title + " ──")
	meta := fmt.Sprintf("状态：%s · 目标 %s r%d · 禁止自动外发",
		firstNonEmpty(g.StatusLabel, g.Status, "进行中"), goalDisplayID(g.ID), run.goalRevision())
	add(meta)
	if run.result.Presales != nil && run.result.Presales.Materials.Store != "" {
		mat := run.result.Presales.Materials
		if mat.FormalImported && !mat.Synthetic {
			add(fmt.Sprintf("单店资料：正式单店 %s / 团队 %s · 修订 v%s", mat.Store, mat.Team, mat.Revision))
		} else if mat.Synthetic {
			add("单店资料：【显式演示模式·非正式单店】")
		} else {
			add("单店资料：【正式资料不可用 · 禁止用演示替换真实门店】")
		}
	}
	latest := pwLatestPresalesDeliveryFromGoal(g)
	chk := pwEnrichWithdrawnCheck(g.PresalesCheck, latest)
	if chk == nil && run.result.Presales != nil {
		chk = pwEnrichWithdrawnCheck(run.result.Presales.DeliveryCheck, latest)
	}
	withdrawn := pwIsDeliveryWithdrawn(latest, chk, run.backendChanged) || (chk != nil && (!chk.Valid || chk.Withdrawn))
	if withdrawn {
		reasonCode, reasonText := pwWithdrawnReasonInfo(latest, chk)
		summary := reasonText
		if chk != nil && strings.TrimSpace(chk.Summary) != "" {
			summary = chk.Summary
		}
		if summary != "" {
			add(fmt.Sprintf("【草稿已撤回 · 不可沿用】原因：%s · %s（旧正文与举证已隐藏）", pwReasonDisplay(reasonCode, reasonText), sanitizePresalesDisplayText(summary)))
		} else {
			add(fmt.Sprintf("【草稿已撤回 · 不可沿用】原因：%s（旧正文与举证已隐藏）", pwReasonDisplay(reasonCode, reasonText)))
		}
	} else if latest != nil {
		add(fmt.Sprintf("待人工复核草稿 v%d（单店修订 v%s · 证据 %d 条 · 未外发）：%s",
			latest.Version, emptyDash(latest.SourceRevision), latest.EvidenceCount,
			sanitizePresalesDisplayText(firstNonEmpty(latest.Summary, clip(lineText(latest.Draft), 90)))))
		if len(latest.PendingChecks) > 0 {
			cleanChecks := make([]string, 0, len(latest.PendingChecks))
			for _, ck := range latest.PendingChecks {
				if cleaned := sanitizePresalesDisplayText(ck); cleaned != "" {
					cleanChecks = append(cleanChecks, cleaned)
				}
			}
			if len(cleanChecks) > 0 {
				add("待核实项：" + strings.Join(cleanChecks, "；"))
			}
		}
	} else if run.result.Presales != nil && run.result.Presales.Summary != "" {
		add("进展：" + sanitizePresalesDisplayText(run.result.Presales.Summary))
	}
	if len(g.Scores) > 0 {
		sc := g.Scores[len(g.Scores)-1]
		val := "已跳过"
		if !sc.Skipped && sc.Value != nil {
			val = fmt.Sprintf("%g 分", *sc.Value)
		}
		add(fmt.Sprintf("最近评分：交付 v%d · %s（不触发外发）", sc.DeliveryVersion, val))
	}
	if run.boardPollErr != "" {
		add("目标核对失败：" + goalNaturalGap(run.boardPollErr) + "（按 Ctrl+R 只读核对）")
	}
	add("操作：按 F8 打开售前草稿工作台（实时复核 / 查看来源依据 / 评分 / 原目标重开），按 F7 切回待答。")
	return lines
}

func pwLanguageChoice(active bool) string {
	if active {
		return "需求录入：本机理解原话 [空格切换]"
	}
	return "需求录入：手工录入条件 [空格切换]"
}
