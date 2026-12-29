package tui

import (
	"fmt"
	"slices"
	"strings"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"

	"teda/internal/uiprotocol"
)

const boardHelpText = "议题与目标看板使用说明（顶部“持有 N 套 / 成功 N 次”仅本地统计，不扣费）\n" +
	"  一、选用预置套件步骤：\n" +
	"    1. 按 t 新建议题、按 g 新建目标（或 ↑↓ 选中已有目标）\n" +
	"    2. 按 u 打开预置套件列表直接手选，或按 r 请求套件建议（支持按目标标题查询或 d/i/s/o 手工纠正交付物/意图/阶段/商品类目，0 重置后补查）\n" +
	"    3. ↑↓ 选择编码（teda/coding v1）或售前客服（teda/customer-service v2），按 Enter 进入确认页核对版本、交付物、已确认维度与实际副作用，按 y/Enter 确认绑定（仅绑定目标，不自动执行；Esc 不改已确认数据）\n\n" +
	"  二、客服工作路径（按 s 核对正式单店资料或显式选用合成演示；草稿待人工复核，不外发、不建单）：\n" +
	"    选中客服目标 → 按 w 确认执行（后台按当前授权重新核对资料） → 缺预算时按 a 输入预算，再按 w 确认 → 按 Enter 查看草稿与来源 → 按 a 评分（Ctrl+K 跳过）\n\n" +
	"  三、编码目标试用路径（需连接共享工程后台 teda --backend-config PATH）：\n" +
	"    选中绑定 teda/coding v1 的目标 → 按 w 进入档位/工程/验收器表单与确认页（目标文本只读，修改请 Esc 回看板按 e）→ 确认执行后查看实时事件，Ctrl+P 人工审批，Ctrl+O 查看冻结产物；回看板后可按 v 随时回看关联任务\n\n" +
	"  主视图与详情快捷键：\n" +
	"    ↑↓ / j k     选择议题或目标（详情区聚焦或全屏时滚动）\n" +
	"    Tab          切换列表/详情焦点（窄屏切换视图）\n" +
	"    Enter        打开选中目标全屏详情、交付物草稿与来源\n" +
	"    F10          打开工程运行摘要，选目标后查看分层证据\n" +
	"    t / g / e    新建议题 / 新建目标 / 编辑当前选中项\n" +
	"    + / m        给当前选中目标追加备注、约束或验收标准\n" +
	"    u            为当前选中目标直接选用预置套件（仅绑定，不自动执行）\n" +
	"    r            为当前选中目标请求套件建议（可在建议页按 d/i/s/o 纠正交付物/意图/阶段/类目、0 重置后按 r 补查，确认后保存）\n" +
	"    Tab(建议页)  展开或折叠套件建议附带的【资源与能力建议】（知识、核验经验、工具的来源/版本/适用范围/标签依据/可用性与缺项）；未配置时如实显示未检索，不安装、不授权、不外发\n" +
	"    d            查看当前已绑定套件目标的受控资料目录与章节正文（支持搜索过滤，只读，不发模型）\n" +
	"    s            打开【单店客服资料管理】（空工程亦可用：查看状态/现选、浏览授权目录候选、只读预检并预览商品/团队/品牌/价格/库存/来源/异常、发布/切换/撤销，严格区分正式与合成演示）\n" +
	"    w            确认执行（客服生成草稿或追问，编码进入任务表单）\n" +
	"    a            打开当前选中目标的待答问题（支持单选/多选/文本/遮蔽凭据/评分）\n" +
	"    v            打开当前目标关联的编码任务详情（事件 / Ctrl+P 审批 / Ctrl+O 产物）\n" +
	"    b            打开【受控工具终端】（查看驱动、管理授权、发起普通独立动作或交付核验提案、单次审批与私有证据）\n" +
	"    i            核对编码交付的独立证据、接受或退回\n" +
	"    y            直接从当前目标交付进入【交付核验】（编程独立副本商品卡预览填4/5与回读；客服获准单店草稿填入练习窗口，严禁发送）\n" +
	"    F8           打开【客服售前草稿工作台】（已建主题或未建目标均可进，预填条件、查看详情、确认执行、就地答复与复核重开）\n" +
	"    f / o        对当前客服目标实时复核交付草稿（变价/缺货/过期/换店/撤权立即撤稿） / 原目标重开修改条件\n" +
	"    p / x        暂停或恢复 / 取消当前选中目标（均需确认）\n" +
	"    Ctrl+R / c   刷新看板（保持当前选中目标） / 切换是否显示已关闭目标\n" +
	"    h / F1       显示或关闭本帮助\n" +
	"    Esc          关闭全屏页回主视图，或在主视图返回对话（保留草稿，不取消目标）\n" +
	"    Ctrl+C       退出 TEDA"

type boardFooterPair struct{ wide, narrow string }

var boardScreenFooters = map[boardScreen]boardFooterPair{
	boardScreenGoalConversation: {
		wide:   "Enter 发  F2 顾问  F3/F4 轮次  PgUp/PgDn 滚动  Ctrl+Space 选回执  F5 默认  F6 清空  F7 后续  F8 核对  F9/F10 确认/取消费用  Esc 返回",
		narrow: "Enter发 F2顾问 F3/F4轮 ^Space选 F5默认 F6清 F7翻 F8查 F9/F10费 Esc退",
	},
	boardScreenActivity: {
		wide:   "↑↓/PgUp/PgDn 移动或滚动  Enter 查看目标  n 读取下一页  Ctrl+R 重新读取  Esc 返回",
		narrow: "↑↓ 移动 Enter 详情 n 下页 Ctrl+R 刷新 Esc 返回",
	},
	boardScreenMain: {
		wide:   "↑↓ 选目标  Enter 详情  F10 摘要  t 议题  g 目标  u 套件  r 建议  d 资料  b 工具  i 复核决定  y 核验交付  s 店铺资料  F8 售前  w 启动  F11 原目标对话  a 答复  v 任务  e 改  + 追  p 停/续  x 取消  Ctrl+R 刷  h 帮  Esc 对话",
		narrow: "↑↓ Enter详 t议 g目 u套 r荐 d资 b 工具 y核验 s 店铺 F8售前 w启 a答 v任 h帮 Esc退",
	},
	boardScreenDetail: {
		wide:   "↑↓/PgUp/PgDn 滚动  F10 摘要  F9 账单  d 资料  b 工具  i 复核决定  y 核验交付  s 店铺资料  F8 售前  f 复核  o 重开  w 启动  F11 原目标对话  a 答复  v 任务  u 套件  r 建议  e 改  + 追  p 停/续  x 取消  Ctrl+R 刷  h 帮  Esc 返回",
		narrow: "↑↓滚 d资 b 工具 y核验 s 店铺 F8售前 f复 o开 w启 a答 v任 u套 r荐 e改 h帮 Esc返",
	},
	boardScreenSuite: {
		wide:   "↑↓ 选套件  Enter 确认(不执行)  d 交付物  i 意图  s 阶段  o 类目  0 重置  r 补查  Tab 资源详情  Esc 返回",
		narrow: "↑↓ 选 Enter 确认 d交付 i意图 s阶段 o类目 0重置 r查 Tab资源 Esc返",
	},
	boardScreenForm: {
		wide:   "Tab/↑↓ 切字段  Enter 预览确认  Esc 取消表单返回看板",
		narrow: "Tab/↑↓ 切字段  Enter 预览确认  Esc 取消表单返回看板",
	},
	boardScreenHelp: {
		wide:   "↑↓/PgUp/PgDn 滚动  Esc / h / F1 / Enter 关闭帮助",
		narrow: "↑↓/PgUp/PgDn 滚动  Esc / h / F1 / Enter 关闭帮助",
	},
}

var boardQAFooters = map[string]string{
	"single": "↑↓ 选项  Enter 提交答复  PgUp/PgDn 滚交付  Ctrl+X 取消问题  Esc 暂存返回",
	"multi":  "↑↓ 移动  空格 勾选  Tab 自定义  Enter 提交  PgUp/PgDn 滚交付  Ctrl+X 取消问题  Esc 返回",
	"secret": "遮蔽输入  Enter 提交凭据  Ctrl+X 取消输入  Esc 返回并清空草稿",
	"text":   "Enter 提交答复  PgUp/PgDn 滚交付  Ctrl+X 取消问题  Esc 暂存返回",
}

func (m *model) boardHeader() string {
	if m.board.screen == boardScreenActivity {
		return "运行摘要 · " + firstNonEmpty(SafeText(m.boardCaps().WorkspaceLabel), SafeText(m.boardWorkspaceID()))
	}
	// 从主对话直接进入受控工具/授权/审批界面且看板快照尚未加载时，
	// 使用受控工具顶栏，避免把未加载快照显示为“议题0 目标0”，也不触发额外看板请求。
	if head, ok := m.chatActionBoardHeader(); ok {
		return head
	}
	if m.board.screen == boardScreenPresales {
		return m.presalesHeader()
	}
	b, s := &m.board, m.board.data.Summary
	ws := firstNonEmpty(SafeText(b.data.WorkspaceLabel), SafeText(m.boardCaps().WorkspaceLabel), "当前工作区")
	head := fmt.Sprintf("TEDA 看板 · 持有 %d 套 / 成功 %d 次（%s）· 议题%d 目标%d 待答%d",
		s.HeldSuites, s.SuccessfulCalls, suiteUsageLabel(s.SuiteUsageSource), s.TopicCount, s.GoalCount, s.PendingQuestionCount)
	if m.wide() {
		head = fmt.Sprintf("TEDA 看板 · %s · 持有 %d 套 / 成功 %d 次（%s）· 议题%d 目标%d(进行%d) 待答%d 交付%d",
			ws, s.HeldSuites, s.SuccessfulCalls, suiteUsageLabel(s.SuiteUsageSource), s.TopicCount, s.GoalCount, s.ActiveGoalCount, s.PendingQuestionCount, s.DeliveryCount)
	}
	if b.applying {
		return head + " · 提交中"
	}
	if b.loading || b.suggest.loading || b.docs.loading || b.docs.readLoading {
		return head + " · 查询中"
	}
	return head
}

func (m *model) boardFooter() string {
	if m.board.screen == boardScreenDetail && m.boardBillingOpen() {
		return "[ ] 选业务调用  Ctrl+R 核对  ↑↓/PgUp/PgDn 滚动  Esc 返回"
	}

	switch m.board.screen {
	case boardScreenDocs:
		return m.boardDocsFooter()
	case boardScreenInteraction:
		return m.interactionFooter()
	case boardScreenPresales:
		return m.presalesFooter()
	case boardScreenConfirm:
		if m.board.applying {
			return "正在提交，请等待后台回执（不会重复发送）"
		}
		return "y / Enter 确认提交  n / Esc 取消不提交"
	case boardScreenQuestion:
		if isSecretDeliveryUncertain(m.board.qa.question) {
			return "交付未确认(禁止重发)  Ctrl+R 只读刷新核对  Ctrl+X 安全结束本题  Esc 返回看板"
		}
		if m.board.qa.question.Kind == "score" {
			if m.board.qa.question.Score != nil && m.board.qa.question.Score.AllowSkip {
				return "Tab 切评语  Enter 提交评分  Ctrl+K 跳过评分  PgUp/PgDn 滚交付  Ctrl+X 取消问题  Esc 返回"
			}
			return "Tab 切评语  Enter 提交评分  PgUp/PgDn 滚交付  Ctrl+X 取消问题  Esc 返回"
		}
		return firstNonEmpty(boardQAFooters[m.board.qa.question.Kind], boardQAFooters["text"])
	default:
		pair, ok := boardScreenFooters[m.board.screen]
		if !ok {
			pair = boardScreenFooters[boardScreenMain]
		}
		if m.wide() {
			return pair.wide
		}
		return pair.narrow
	}
}

func (m *model) boardStatus() string {
	b := &m.board
	if b.screen == boardScreenActivity {
		if b.activity.loading {
			return "正在读取运行摘要…"
		}
		if b.activity.notice != "" {
			return b.activity.notice
		}
		if (b.activity.goalID != "" && b.activity.detailNext != "") || (b.activity.goalID == "" && b.activity.listNext != "") {
			return "按 n 读取下一页。"
		}
		return ""
	}
	if b.screen == boardScreenInteraction {
		return m.interactionStatusLine()
	}
	if b.screen == boardScreenPresales {
		return m.presalesStatusLine()
	}
	if b.backendChanged {
		return "后台实例已变化，原命令未重发；请退出后重新连接目标后台。"
	}
	if b.notice != "" {
		return SafeText(b.notice)
	}
	if b.lastReceipt != "" {
		return "最近回执：" + b.lastReceipt
	}
	if b.chatDraft != "" {
		return "已带入对话草稿（按 g 新建目标时自动预填）；Esc 退回对话保留原草稿。"
	}
	return "按 t 新建议题、g 新建目标、s 管理单店资料、u 选套件、r 查建议、d 看资料、w 确认执行、a 答复待答、h 查看帮助。"
}

func (m *model) boardBodyView() string {
	switch m.board.screen {
	case boardScreenActivity:
		return m.boardActivityBody()
	case boardScreenGoalConversation:
		body, _ := m.renderBoardGoalConversation()
		return body
	case boardScreenHelp:
		return m.boardScrollView(wrap(SafeText(boardHelpText), max(m.width-2, 12)))
	case boardScreenDetail:
		return m.boardDetailFullView()
	case boardScreenSuite:
		return m.boardSuiteView()
	case boardScreenDocs:
		body, _ := m.renderBoardDocs()
		return body
	case boardScreenForm:
		body, _ := m.renderBoardForm()
		return body
	case boardScreenConfirm:
		return m.boardConfirmView()
	case boardScreenDeliveryReview:
		return m.renderBoardDeliveryReview()
	case boardScreenRequiredChecks:
		return m.renderBoardRequiredChecks()
	case boardScreenQuestion:
		body, _ := m.renderBoardQA()
		return body
	case boardScreenInteraction:
		body, _ := m.renderBoardInteraction()
		return body
	case boardScreenPresales:
		body, _ := m.renderBoardPresales()
		return body
	default:
		return m.boardMainView()
	}
}

// boardCursor 返回看板当前活跃文本输入框的终端真实光标位置（1-based 正文行 = Header 下方）。
func (m *model) boardCursor() *tea.Cursor {
	if m.board.screen == boardScreenGoalConversation {
		_, cur := m.renderBoardGoalConversation()
		return cur
	}
	if m.board.screen == boardScreenDocs {
		_, cur := m.renderBoardDocs()
		return cur
	}
	if m.board.screen == boardScreenForm {
		_, cur := m.renderBoardForm()
		return cur
	}
	if m.board.screen == boardScreenQuestion {
		_, cur := m.renderBoardQA()
		return cur
	}
	if m.board.screen == boardScreenInteraction {
		_, cur := m.renderBoardInteraction()
		return cur
	}
	if m.board.screen == boardScreenPresales {
		_, cur := m.renderBoardPresales()
		return cur
	}
	return nil
}

func (m *model) boardMainView() string {
	h := m.listHeight()
	if m.wide() {
		leftW := max(m.width*44/100, 34)
		rightW := max(m.width-leftW-3, 20)
		return joinColumns(m.boardListPane(leftW, h), m.boardPreviewPane(rightW, h), leftW, rightW, h)
	}
	if m.board.focus == boardPaneDetail {
		return m.boardPreviewPane(m.width, h)
	}
	return m.boardListPane(m.width, h)
}

func (m *model) boardListPane(width, height int) string {
	b := &m.board
	focusTag := "列表（↑↓ 选择）"
	if b.focus == boardPaneDetail {
		focusTag = "列表（Tab 切回）"
	}
	header := pad(focusTag+fmt.Sprintf(" · %d 项", len(b.items)), width)
	if b.pendingSuiteID != "" {
		header = pad("预选套件 "+SafeText(b.pendingSuiteID)+" · 请选目标后按 u", width)
	}
	if len(b.items) == 0 {
		msg := "（暂无议题与目标：按 t 新建议题、g 新建目标，按 s 管理单店客服资料，或按 F8 进售前草稿工作台）"
		if b.loading {
			msg = "（正在读取议题与目标…）"
		}
		return fitLines([]string{header, pad(msg, width)}, height, width)
	}
	b.offset = visibleOffset(b.offset, b.cursor, b.cursor, max(height-1, 1), len(b.items))
	lines := append(make([]string, 0, height), header)
	for i := b.offset; i < len(b.items) && len(lines) < height; i++ {
		lines = append(lines, pad(m.boardItemLine(b.items[i], i == b.cursor), width))
	}
	return fitLines(lines, height, width)
}

func (m *model) boardItemLine(it boardItem, selected bool) string {
	mark := selectMark(selected)
	if it.kind == "topic" {
		if t, ok := m.boardTopicByID(it.topicID); ok {
			return fmt.Sprintf("%s[议题] %s（%d目标）", mark, SafeText(t.Title), t.GoalCount)
		}
		return mark + "[议题] " + SafeText(it.topicID)
	}
	g, ok := m.boardGoalByID(it.goalID)
	if !ok {
		return mark + "  - " + SafeText(it.goalID)
	}
	tags := []string{SafeText(g.StatusLabel)}
	if g.Suite != nil {
		tags = append(tags, shortSuiteTag(g.Suite.SuiteID))
	}
	if g.CurrentTask != nil {
		if label := lineText(g.CurrentTask.StatusLabel); label != "" {
			tags = append(tags, "任务:"+clip(label, 12))
		}
		if g.CurrentTask.SubagentSummary != nil && g.CurrentTask.SubagentSummary.BlocksRedispatch {
			tags = append(tags, "子运行未确认")
		}
	}
	if g.PendingQuestion != nil {
		if isSecretDeliveryUncertain(*g.PendingQuestion) {
			tags = append(tags, "凭据未确认")
		} else {
			tags = append(tags, "待答:"+SafeText(g.PendingQuestion.KindLabel))
		}
	}
	if len(g.Deliveries) > 0 {
		tags = append(tags, fmt.Sprintf("交付%d", len(g.Deliveries)))
	}
	if d, ok := boardCurrentReviewDelivery(g); ok && d.Review != nil {
		switch d.Review.Status {
		case uiprotocol.BoardDeliveryReviewPending:
			tags = append(tags, "待复核")
		case uiprotocol.BoardDeliveryReviewBlocked:
			tags = append(tags, "复核受阻")
		}
	}
	return fmt.Sprintf("%s  • %s [%s]", mark, SafeText(g.Title), strings.Join(tags, "|"))
}

var shortSuiteTags = map[string]string{
	uiprotocol.SuiteCodingID:          "编码",
	uiprotocol.SuiteCustomerServiceID: "客服",
}

func shortSuiteTag(suiteID string) string { return lookupLabel(shortSuiteTags, suiteID, "") }

func (m *model) boardPreviewPane(width, height int) string {
	focusTag := "详情预览（Tab 切到滚动 · Enter 全屏详情）"
	if m.board.focus == boardPaneDetail {
		focusTag = "详情预览（↑↓ 滚动 · Tab 回列表）"
	}
	lines := m.boardSelectedDetailLines(max(width-1, 10))
	m.board.detailY = clampInt(m.board.detailY, 0, max(len(lines)-max(height-1, 1), 0))
	out := append([]string{pad(focusTag, width)}, slicePaddedLines(lines, m.board.detailY, height-1, width, " ")...)
	return fitLines(out, height, width)
}

func (m *model) boardDetailFullView() string {
	if m.boardBillingOpen() {
		return m.boardBillingView()
	}
	g, ok := m.selectedBoardGoal()
	if !ok {
		return fitLines([]string{pad("未选中具体目标，按 Esc 返回看板。", m.width)}, m.listHeight(), m.width)
	}
	return m.boardScrollView(m.boardGoalLines(g, max(m.width-2, 12)))
}

func (m *model) boardScrollView(lines []string) string {
	h := m.listHeight()
	m.board.detailY = clampInt(m.board.detailY, 0, max(len(lines)-h, 0))
	return fitLines(slicePaddedLines(lines, m.board.detailY, h, m.width, " "), h, m.width)
}

func (m *model) boardSelectedDetailLines(width int) []string {
	if g, ok := m.selectedBoardGoal(); ok {
		return m.boardGoalLines(g, width)
	}
	var b strings.Builder
	if t, ok := m.selectedBoardTopic(); ok {
		fmt.Fprintf(&b, "议题：%s（%s · 修订 %d）\n", SafeText(t.Title), SafeText(t.ID), t.Revision)
		if t.Summary != "" {
			fmt.Fprintf(&b, "简介：%s\n", SafeText(t.Summary))
		}
		fmt.Fprintf(&b, "下属目标数：%d\n\n操作提示：按 g 在该议题下新建目标，按 e 编辑议题，或按 ↑↓ 移动到具体目标后再执行套件选用、建议查询、业务启动与问答。", t.GoalCount)
	} else {
		b.WriteString("议题与目标看板\n\n当前暂无议题或目标。\n按 t 新建议题；已有议题后按 g 新建目标；按 u 选用预置套件或按 r 请求建议；按 w 确认执行。\n按 s 打开【单店客服资料管理】（即使空工程也可直接查看状态、授权目录候选、预检并发布正式单店资料或显式切换演示）。\n按 F8 打开【客服售前草稿工作台】（未建议题或目标也可直接预填条件、查看详情并确认执行）。")
		if caps := m.boardCaps(); caps.Presales != nil {
			fmt.Fprintf(&b, "\n\n单店客服资料摘要：%s（可用=%t · 可写=%t · 受控根目录 %d 个）",
				presalesModeLabel(caps.Presales.Mode), caps.Presales.Available, caps.Presales.Writable, caps.Presales.RootCount)
		}
	}
	if m.board.chatDraft != "" {
		fmt.Fprintf(&b, "\n\n已带入对话草稿：%s\n（按 g 新建目标时自动预填，Esc 退回对话仍保留原草稿）", SafeText(m.board.chatDraft))
	}
	return wrap(b.String(), width)
}

func writeBulletList(b *strings.Builder, title string, items []string) {
	if len(items) == 0 {
		return
	}
	b.WriteString(title + "：\n")
	for _, it := range items {
		fmt.Fprintf(b, "  - %s\n", SafeText(it))
	}
}

func (m *model) boardGoalLines(g uiprotocol.BoardGoal, width int) []string {
	var b strings.Builder
	fmt.Fprintf(&b, "目标：%s（%s · 修订 r%d / 规格 r%d）\n状态：%s", SafeText(g.Title), SafeText(g.ID), g.Revision, g.SpecRevision, SafeText(g.StatusLabel))
	if g.StatusReason != "" {
		fmt.Fprintf(&b, "（%s）", SafeText(g.StatusReason))
	}
	b.WriteString("\n")
	if len(boardConversationAgents(m.boardCaps())) > 0 {
		b.WriteString("F11 原目标对话 · 历史回执与上下文来源\n")
	}
	if g.Suite != nil {
		fmt.Fprintf(&b, "套件：%s（%s v%s · %s · 按 d 查看资料）\n", SafeText(g.Suite.Name), SafeText(g.Suite.SuiteID), SafeText(g.Suite.SuiteRevision), SafeText(g.Suite.Mode))
		if dimsText := formatBoardDims(g.Suite.Dimensions, ""); dimsText != "" {
			fmt.Fprintf(&b, "已确认维度：%s\n", dimsText)
		}
		if reason := strings.TrimSpace(g.Suite.SelectionReason); reason != "" {
			fmt.Fprintf(&b, "选用依据：%s\n", SafeText(reason))
		}
	} else {
		b.WriteString("套件：未选用（按 u 手选套件，或按 r 请求套件建议）\n")
	}
	if g.Objective != "" {
		fmt.Fprintf(&b, "目标说明：%s\n", SafeText(g.Objective))
	}
	writeBulletList(&b, "约束条件", g.Constraints)
	writeBulletList(&b, "验收标准", g.Acceptance)
	writeBulletList(&b, "备注记录", g.Notes)
	appendBoardGoalPresalesLines(&b, g)
	if g.PendingQuestion != nil {
		q := g.PendingQuestion
		if isSecretDeliveryUncertain(*q) {
			fmt.Fprintf(&b, "\n【凭据交付未确认 · 待向接收方核对 · 禁止重发 · 按 a 查看核对或结束】\n  问题：%s\n", SafeText(q.Prompt))
			if q.Secret != nil {
				line := fmt.Sprintf("  接收服务：%s（类型：%s）", SafeText(q.Secret.ReceiverService), SafeText(q.Secret.Kind))
				if q.Secret.DeliveryID != "" {
					line += " · 交付号：" + SafeText(q.Secret.DeliveryID)
				}
				b.WriteString(line + "\n")
			}
			b.WriteString("  状态：凭据已发出但未收到确认回执，系统已持久锁定同一题禁止重发（重启亦不重派）；请向接收方核对状态，按 a 可只读刷新或安全结束本题以允许另行发起。\n")
		} else {
			fmt.Fprintf(&b, "\n【待答问题 · %s · 按 a 打开答复】\n  问题：%s\n", SafeText(q.KindLabel), SafeText(q.Prompt))
			if q.Purpose != "" {
				fmt.Fprintf(&b, "  用途：%s\n", SafeText(q.Purpose))
			}
		}
	} else if isCodingSuiteBinding(g.Suite) && (m.boardPlanningAgent(m.boardCaps()) != "" || g.PlanQuestion != nil) {
		b.WriteString("\n【目标规划】按 w 开始或继续规划，按大写 W 开始新一轮。\n")
		if q := g.PlanQuestion; q != nil {
			fmt.Fprintf(&b, "  原问题 %s（r%d）：%s\n", SafeText(q.ID), q.QuestionRevision, SafeText(q.Prompt))
		}
		if turn := m.board.planTurns[boardPlanKey{m.boardBackendGen(), g.ID}]; turn != nil && turn.quote != nil {
			fmt.Fprintf(&b, "  %s\n", boardPlanQuoteNotice(turn.quote))
		}
	} else if isCodingSuiteBinding(g.Suite) {
		b.WriteString("\n【业务动作】已绑定编码套件，按 w 进入档位/工程/验收器表单与确认页（目标只读，编辑请按 e）。\n")
	} else if g.Suite != nil && g.Suite.SuiteID == uiprotocol.SuiteCustomerServiceID {
		fmt.Fprintf(&b, "\n【执行】当前无待答问题，按 w 核对并确认执行。\n  %s\n  %s\n", m.boardPresalesStartSource(), boardPresalesStartRecheck)
	} else if g.Suite != nil {
		b.WriteString("\n【执行】当前无待答问题，按 w 核对并确认执行。\n")
	} else {
		b.WriteString("\n【业务动作】尚未选用套件，请先按 u 选用预置套件或按 r 请求建议。\n")
	}
	if task := g.CurrentTask; task != nil && strings.TrimSpace(task.TaskID) != "" {
		label := lineText(task.StatusLabel)
		if label == "" {
			label = lineText(task.Status)
		}
		head := "【关联编码任务】" + clip(lineText(task.TaskID), 48)
		if label != "" {
			head += " · " + clip(label, 24)
		}
		fmt.Fprintf(&b, "%s（按 v 打开详情）\n", head)
		if strings.TrimSpace(task.Status) == taskStagePendingReview {
			b.WriteString("冻结候选待人工复核（补充要求未机验 · 非常规执行审批）：按 Ctrl+T 打开复核界面核对差异、补断言复验或人工核准/驳回（看板不自动核准）\n")
		} else if !isGoalTaskTerminal(task.Status) {
			b.WriteString("运行中调整：按 Ctrl+T 补充要求或调整模型（先只读预览差异、补充断言、生效点与预算）\n")
		}
		if sum := lineText(task.Summary); sum != "" {
			fmt.Fprintf(&b, "任务摘要：%s\n", clip(sum, 160))
		}
		if subLine := goalSubagentSummaryLine(task.SubagentSummary); subLine != "" {
			fmt.Fprintf(&b, "%s\n", clip(subLine, 200))
			if task.SubagentSummary != nil && task.SubagentSummary.BlocksRedispatch {
				b.WriteString("停止核对：存在未确认子运行，已阻止重发；按 v 打开任务详情核对，Ctrl+R 只读刷新，不会重发。\n")
			}
		}
		if task.PendingApproval != nil {
			purpose := clip(lineText(task.PendingApproval.Purpose), 120)
			if strings.TrimSpace(task.Status) == taskStagePendingReview {
				if purpose == "" {
					purpose = "补充要求冻结候选待人工复核"
				}
				fmt.Fprintf(&b, "待人工复核：%s（按 Ctrl+T 复核或按 v 查看详情，看板不自动核准）\n", purpose)
			} else {
				if purpose == "" {
					purpose = "存在待批准权限请求"
				}
				fmt.Fprintf(&b, "待批准：%s（按 v 查看后人工处理，看板不自动批准）\n", purpose)
			}
		}
		if reason := lineText(task.ReconcileReason); reason != "" {
			fmt.Fprintf(&b, "待核对：%s\n", clip(reason, 160))
		}
	} else if taskID := m.boardGoalTaskID(g); taskID != "" {
		fmt.Fprintf(&b, "【关联编码任务】%s（按 v 打开详情，查看事件、Ctrl+P 审批与 Ctrl+O 产物）\n", clip(lineText(taskID), 48))
	}
	if len(g.RequiredChecks) > 0 {
		b.WriteString("\n【必验项】\n")
		for _, check := range g.RequiredChecks {
			fmt.Fprintf(&b, "  %s · 范围：%s\n", SafeText(check.Label), SafeText(check.Scope))
		}
	}
	for _, old := range g.RequiredCheckHistory {
		fmt.Fprintf(&b, "【历史验收范围 · 规格修订 %d】\n", old.SpecRevision)
		for _, check := range old.Checks {
			fmt.Fprintf(&b, "  %s · 范围：%s\n", SafeText(check.Label), SafeText(check.Scope))
		}
		if len(old.Checks) == 0 {
			b.WriteString("  该修订无必验项。\n")
		}
	}
	if len(g.Deliveries) > 0 {
		fmt.Fprintf(&b, "\n【交付物（共 %d 版 · 按 Enter 完整查看 · 按 y 核验当前交付 · 按 b 打开工具终端）】\n", len(g.Deliveries))
		for i := len(g.Deliveries) - 1; i >= 0; i-- {
			d := g.Deliveries[i]
			idTag := ""
			if strings.TrimSpace(d.ID) != "" {
				idTag = " [" + SafeText(d.ID) + "]"
			}
			checkInvalid := presalesCheckInvalidForDelivery(g.PresalesCheck, d)
			statusLabel := firstNonEmpty(d.StatusLabel, d.Status)
			if checkInvalid {
				statusLabel = "已撤回（实时核对失效）"
			}
			fmt.Fprintf(&b, "  版本 v%d%s · %s · 原套件交付态:%s（证据 %d 条）\n",
				d.Version, idTag, SafeText(d.Kind), SafeText(statusLabel), d.EvidenceCount)
			writeDeliveryBodyWithCheck(&b, d, "  ", checkInvalid)
			writeBoardDeliveryReview(&b, d, "  ")
			if dv, ok := m.boardCachedDeliveryVerification(g.ID, d.ID, d.Version); ok {
				pres := deriveDeliveryVerificationPresentation(dv, m.board.interaction.data.Proposals, m.board.interaction.data.Receipts)
				fmt.Fprintf(&b, "  独立外部验证态：%s(%s) · 模式:%s · 证据:%d 条 · 保留原历史=%t · 套件调用增量=+%d\n",
					SafeText(pres.VerifyStatusLabel), SafeText(dv.VerificationStatus),
					interactionDeliveryModeLabel(dv.Mode), len(dv.EvidenceIDs),
					dv.PreservesSuiteHistory, dv.SuiteCallCountDelta)
				if dv.Mismatch || dv.VerificationStatus == uiprotocol.InteractionDeliveryVerifyMismatch {
					fmt.Fprintf(&b, "  ⚠ 证据不一致（已停止后续动作）：%s\n", SafeText(firstNonEmpty(dv.MismatchReason, "外部验证与原交付预期不符")))
				} else if pres.ReadOnlyActionOnly {
					b.WriteString("  ⚠ 核验边界：单次读取成功不代表整份业务结果已通过，请按 y 继续控件输入/点击/断言回读。\n")
				}
			}
			b.WriteString("\n")
		}
		latestD := g.Deliveries[len(g.Deliveries)-1]
		switch {
		case latestD.Status == "withdrawn" || latestD.Status == "superseded":
			b.WriteString("  交付核验入口：最新交付已撤回或被替代，禁止继续核验或沿用（按 y / b 可回看原交付态与外部验证历史）。\n")
		case latestD.Kind == "presales_draft":
			b.WriteString("  交付核验入口：按 y 将获准单店对客草稿填入已授权练习窗口（仅填充、不发送、不带内部依据），或按 b 打开工具终端。\n")
		default:
			b.WriteString("  交付核验入口：按 y 核验当前编程交付独立副本商品卡预览（服务端派生地址，填4/5与回读），或按 b 打开工具终端。\n")
		}
	}
	if len(g.Scores) > 0 {
		b.WriteString("\n【评分记录】\n")
		for _, sc := range g.Scores {
			val := "已跳过"
			if !sc.Skipped && sc.Value != nil {
				val = fmt.Sprintf("%g", *sc.Value)
			}
			line := fmt.Sprintf("  - %s · %s", SafeText(sc.RaterLabel), val)
			if sc.DeliveryVersion > 0 {
				line += fmt.Sprintf("（交付 v%d）", sc.DeliveryVersion)
			}
			if sc.Comment != "" {
				line += " · " + SafeText(sc.Comment)
			}
			b.WriteString(line + "\n")
		}
	}
	if len(g.Runs) > 0 {
		b.WriteString("\n【执行与复核记录】\n")
		for _, run := range g.Runs {
			if run.InvocationID != "" {
				b.WriteString("  F9 按业务调用核对套件账单\n")
				break
			}
		}
		for _, r := range g.Runs {
			line := fmt.Sprintf("  - %s [%s]", SafeText(r.RunID), SafeText(r.Status))
			if r.TaskID != "" {
				line += " 任务 " + SafeText(r.TaskID)
			}
			if r.Summary != "" {
				line += " " + SafeText(r.Summary)
			}
			b.WriteString(line + "\n")
		}
	}
	return wrap(strings.TrimRight(b.String(), "\n"), width)
}

func (m *model) boardCachedDeliveryVerification(goalID, deliveryID string, deliveryVersion int) (uiprotocol.InteractionDeliveryVerification, bool) {
	if m.board.backendChanged {
		return uiprotocol.InteractionDeliveryVerification{}, false
	}
	it := &m.board.interaction
	if !it.hasData || it.boundGen != m.boardBackendGen() {
		return uiprotocol.InteractionDeliveryVerification{}, false
	}
	if strings.TrimSpace(it.goalID) == "" || strings.TrimSpace(it.goalID) != strings.TrimSpace(goalID) {
		return uiprotocol.InteractionDeliveryVerification{}, false
	}
	if it.data.GoalID != "" && it.data.GoalID != strings.TrimSpace(goalID) {
		return uiprotocol.InteractionDeliveryVerification{}, false
	}
	return findDeliveryVerification(it.data.DeliveryVerifications, deliveryID, deliveryVersion)
}

func writeDeliveryBody(b *strings.Builder, d uiprotocol.BoardDelivery, indent string) {
	writePresalesEnhancedDeliveryBody(b, d, indent, false)
}

func writeDeliveryBodyWithCheck(b *strings.Builder, d uiprotocol.BoardDelivery, indent string, checkInvalid bool) {
	writePresalesEnhancedDeliveryBody(b, d, indent, checkInvalid)
}

func indentLines(text, prefix string) string {
	parts := strings.Split(text, "\n")
	for i, p := range parts {
		parts[i] = prefix + p
	}
	return strings.Join(parts, "\n")
}

func appendWrappedLines(lines []string, text string, width int) []string {
	return append(lines, padLines(wrap(text, max(width-2, 10)), width)...)
}

func boardDimEditLine(s *boardSuggestState, saved *uiprotocol.BoardDimensions) string {
	parts := make([]string, len(boardDimDefs))
	for i, def := range boardDimDefs {
		opt := def.options[clampInt(s.dims[i], 0, len(def.options)-1)]
		parts[i] = fmt.Sprintf("%s=%s[%s]", def.name, opt.label, def.key)
	}
	line := "维度：" + strings.Join(parts, " · ") + " · 0重置 · r补查"
	cur, prev := s.currentDims(), boardDimsVal(saved)
	switch {
	case cur != prev:
		line += "（未保存，Enter确认落库/Esc放弃）"
	case !boardDimsEmpty(prev):
		line += "（已载入目标已确认维度）"
	}
	return line
}

func (m *model) boardSuiteView() string {
	suites, s, w := m.boardSuites(), &m.board.suggest, m.width
	lines := []string{pad("选用预置套件（仅绑定目标不执行；只读建议不落库不发聊天模型）", w)}
	var savedDims *uiprotocol.BoardDimensions
	if g, ok := m.selectedBoardGoal(); ok {
		lines = append(lines, pad(fmt.Sprintf("当前目标：%s（%s · r%d）", SafeText(g.Title), SafeText(g.ID), g.Revision), w))
		if g.Suite != nil {
			savedDims = g.Suite.Dimensions
		}
	}
	lines = appendWrappedLines(lines, boardDimEditLine(s, savedDims), w)
	var detailLines []string
	switch {
	case s.loading:
		lines = appendWrappedLines(lines, "【套件建议】正在向后台请求建议（只读查询，不落库不自动选用）…", w)
	case s.errText != "":
		lines = appendWrappedLines(lines, "【建议故障】"+s.errText+"（可按 r 补查，或直接 ↑↓ 手工选套件）", w)
	case s.missing:
		lines = appendWrappedLines(lines, "【建议提示】后台未返回套件建议；可按 r 补查，或直接 ↑↓ 手工选套件按 Enter 确认。", w)
	case s.result != nil:
		head, details := formatSuggestionSections(*s.result, w)
		lines = append(lines, head...)
		detailLines = details
	default:
		lines = appendWrappedLines(lines, "【套件建议】按 r 查建议，或按 d/i/s/o 纠正交付物/意图/阶段/类目（0 重置）后按 r 补查；也可直接 ↑↓ 手选。", w)
	}
	lines = append(lines, "")
	candSet, recID := map[string]bool{}, ""
	if s.result != nil {
		recID = s.result.Recommended
		for _, c := range s.result.Candidates {
			candSet[c.SuiteID] = true
		}
	}
	if len(suites) == 0 {
		lines = append(lines, pad("  （暂无预置套件，按 Esc 返回后按 Ctrl+R 刷新）", w))
	}
	for i, suite := range suites {
		badge := ""
		if recID != "" && suite.SuiteID == recID {
			badge = " [推荐]"
		} else if candSet[suite.SuiteID] {
			badge = " [候选]"
		}
		head := fmt.Sprintf("%s%s%s（%s v%s · %s · %s）",
			selectMark(i == m.board.suiteCursor), lineText(suite.Name), badge,
			lineText(suite.SuiteID), lineText(suite.SuiteRevision), lineText(suite.Mode), lineText(suite.StatusLabel))
		lines = append(lines, pad(head, w))
		if suite.ArtifactType != "" || len(suite.Effects) > 0 {
			meta := fmt.Sprintf("    交付：%s · 副作用：%s",
				formatSuiteArtifact(suite.ArtifactType, true), formatSuiteEffects(suite.Effects, true))
			lines = append(lines, pad(meta, w))
		} else {
			lines = appendWrappedLines(lines, "    "+SafeText(suite.Summary), w)
		}
	}
	// 候选详细依据与通道说明排在套件列表之后，保证 78×24 窄屏下 4 维控制、建议结论与全部套件始终可见。
	if len(detailLines) > 0 {
		lines = append(lines, detailLines...)
	}
	// 资源与能力建议（知识、核验经验、工具）默认只给一行状态摘要；按 Tab 展开具体候选、
	// 来源版本、适用范围、标签依据、可用性与确实缺项。未配置时如实写“未检索”，不冒充已查或具备。
	if s.result != nil {
		if summary := formatResourceSuggestSummary(s.result.Resources); summary != "" {
			if hasResourceSuggestDetail(s.result.Resources) && !s.resourcesExpanded {
				summary += "（Tab 展开详情）"
			}
			lines = appendWrappedLines(lines, summary, w)
			if s.resourcesExpanded {
				for _, ln := range formatResourceSuggestDetailLines(s.result.Resources, max(w-2, 10)) {
					lines = appendWrappedLines(lines, ln, w)
				}
			}
		}
	}
	h := m.listHeight()
	if len(lines) <= h {
		s.detailScroll = 0
		return fitLines(lines, h, w)
	}
	avail := max(h-1, 1)
	s.detailScroll = clampInt(s.detailScroll, 0, max(len(lines)-avail, 0))
	end := min(s.detailScroll+avail, len(lines))
	visible := make([]string, 0, h)
	visible = append(visible, lines[s.detailScroll:end]...)
	scrollBar := fmt.Sprintf("  [第 %d–%d/%d 行 · PgUp/PgDn 或 [/] 滚动 · Tab 展开/收起]", s.detailScroll+1, end, len(lines))
	visible = append(visible, pad(scrollBar, w))
	return fitLines(visible, h, w)
}

func formatSuggestionSections(sug uiprotocol.SuiteSuggestion, width int) (head, details []string) {
	switch {
	case sug.Unavailable:
		head = appendWrappedLines(head, "【建议故障】"+firstNonEmpty(SafeText(sug.Reason), "建议通道暂不可用")+"；可按 r 补查，或直接 ↑↓ 手工选套件。", width)
	case sug.NeedsClarify || (sug.Recommended == "" && len(sug.Candidates) == 0):
		head = appendWrappedLines(head, "【无匹配澄清】"+firstNonEmpty(SafeText(sug.ClarifyPrompt), SafeText(sug.Reason), "未匹配到合适套件")+"；请按 d/i/s/o 纠正维度（0 重置）后按 r 补查，或直接 ↑↓ 手选。", width)
	default:
		text := "【套件建议】"
		if sug.Recommended != "" {
			text += "推荐 " + SafeText(sug.Recommended) + "（仍需 Enter 确认，不自动选用）"
		} else {
			text += fmt.Sprintf("共 %d 个候选（不自动选用）", len(sug.Candidates))
		}
		if sug.DecidedBy != "" {
			text += " [" + SafeText(sug.DecidedBy) + "]"
		}
		if sug.Reason != "" {
			text += " · 依据：" + SafeText(sug.Reason)
		}
		head = appendWrappedLines(head, text, width)
	}
	for _, c := range sug.Candidates {
		item := "  · 候选 " + SafeText(c.SuiteID)
		if c.MatchLevel != "" {
			item += "（" + SafeText(c.MatchLevel) + "）"
		}
		if len(c.Sources) > 0 {
			item += "[" + SafeText(strings.Join(c.Sources, "/")) + "]"
		}
		if c.Reason != "" {
			item += "：" + SafeText(c.Reason)
		}
		details = appendWrappedLines(details, item, width)
	}
	if sug.Degraded {
		details = appendWrappedLines(details, "  · 补查/降级：部分检索通道降级，结果仅供参考，可按 d/i/s/o 纠正后按 r 补查。", width)
	}
	for _, note := range sug.ChannelNotes {
		if strings.TrimSpace(note) != "" {
			details = appendWrappedLines(details, "  · 通道说明："+SafeText(note), width)
		}
	}
	return head, details
}

func (m *model) boardConfirmView() string {
	c := m.board.confirm
	if c == nil {
		return fitLines([]string{pad("无待确认操作。", m.width)}, m.listHeight(), m.width)
	}
	h, w := m.listHeight(), m.width
	prompt := "  按 y 或 Enter 确认提交 · 按 n 或 Esc 取消"
	if m.board.applying {
		prompt = "  正在向后台提交，请稍候（不会重复发送）…"
	}
	var body []string
	wrapW := max(w-4, 10)
	for _, s := range c.summary {
		body = append(body, wrap(s, wrapW)...)
	}
	avail := max(h-4, 1)
	m.board.detailY = clampInt(m.board.detailY, 0, max(len(body)-avail, 0))
	lines := []string{pad("【"+SafeText(c.title)+"】", w), ""}
	lines = append(lines, slicePaddedLines(body, m.board.detailY, avail, w, "  ")...)
	if len(body) > avail {
		prompt += " · ↑↓滚动"
	}
	lines = append(lines, "", pad(prompt, w))
	return fitLines(lines, h, w)
}

func renderBoardInputLine(prefix string, in *textinput.Model, width, rowY, height int) (string, *tea.Cursor) {
	prefixW := lipWidth(prefix)
	resizeTextInput(in, max(width-prefixW-3, 8))
	// bubbles/v2 textinput 渲染宽字符占位符时可能残留 NUL 字节，统一清理避免污染终端。
	line := pad(prefix+strings.ReplaceAll(in.View(), "\x00", ""), width)
	if !in.Focused() || rowY >= height {
		return line, nil
	}
	if c := in.Cursor(); c != nil {
		c.Position.X = clampInt(prefixW+c.Position.X, 0, max(width-1, 0))
		c.Position.Y = 1 + rowY
		return line, c
	}
	return line, nil
}

func (m *model) renderBoardForm() (string, *tea.Cursor) {
	b := &m.board
	title := firstNonEmpty(map[boardFormKind]string{
		boardFormCreateTopic: "新建议题",
		boardFormEditTopic:   "编辑议题 " + SafeText(b.formTopic),
		boardFormCreateGoal:  "在议题 " + SafeText(b.formTopic) + " 下新建目标",
		boardFormEditGoal:    "编辑目标 " + SafeText(b.formGoal),
		boardFormAppendGoal:  "追加目标内容 " + SafeText(b.formGoal),
	}[b.formKind], "看板表单")
	lines := []string{pad("【"+title+"】  Tab/↑↓ 切字段 · Enter 进入确认 · Esc 取消", m.width), ""}
	if b.formKind == boardFormCreateGoal || b.formKind == boardFormEditGoal {
		lines = append(lines, pad(fmt.Sprintf("Ctrl+K 选择必验项（已选 %d）", len(b.checkEditor.selected)), m.width))
	}
	var cursor *tea.Cursor
	for i := range b.formFields {
		line, cur := renderBoardInputLine(selectMark(i == b.formIdx)+b.formFields[i].label+"：",
			&b.formFields[i].input, m.width, len(lines), m.listHeight())
		lines = append(lines, line)
		if i == b.formIdx && cur != nil {
			cursor = cur
		}
	}
	return fitLines(lines, m.listHeight(), m.width), cursor
}

func (m *model) renderBoardQA() (string, *tea.Cursor) {
	h := m.listHeight()
	dlv, hasDlv := m.boardQADelivery()
	if hasDlv && m.wide() {
		leftW := max(m.width*48/100, 38)
		rightW := max(m.width-leftW-3, 24)
		leftLines, cursor := m.buildBoardQALines(leftW, h)
		rightLines := m.buildBoardQADeliveryLines(dlv, rightW, h)
		return joinColumns(fitLines(leftLines, h, leftW), fitLines(rightLines, h, rightW), leftW, rightW, h), cursor
	}
	if hasDlv {
		topH := max(h*58/100, 8)
		botH := max(h-topH-1, 3)
		topLines, cursor := m.buildBoardQALines(m.width, topH)
		botLines := m.buildBoardQADeliveryLines(dlv, m.width, botH)
		all := append(strings.Split(fitLines(topLines, topH, m.width), "\n"), pad(strings.Repeat("─", m.width), m.width))
		all = append(all, strings.Split(fitLines(botLines, botH, m.width), "\n")...)
		return fitLines(all, h, m.width), cursor
	}
	lines, cursor := m.buildBoardQALines(m.width, h)
	return fitLines(lines, h, m.width), cursor
}

func qaDeliveryRefText(d uiprotocol.BoardDelivery) string {
	var b strings.Builder
	fmt.Fprintf(&b, "对应交付物 v%d（%s · 证据 %d 条）\n", d.Version, SafeText(d.StatusLabel), d.EvidenceCount)
	writeDeliveryBody(&b, d, "")
	if len(d.Evidence) > 0 {
		b.WriteString("审核依据：\n")
		for _, ev := range d.Evidence {
			head := SafeText(firstNonEmpty(ev.Source, "依据"))
			if ev.RefID != "" {
				head += " " + SafeText(ev.RefID)
			}
			if ev.Snippet != "" {
				head += "：" + SafeText(ev.Snippet)
			}
			fmt.Fprintf(&b, "  - %s\n", head)
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

func qaSecretMetaLines(meta *uiprotocol.BoardSecretMeta) []string {
	if meta == nil {
		return nil
	}
	lines := []string{
		"凭据类型：" + SafeText(meta.Kind) + " · 接收服务：" + SafeText(meta.ReceiverService),
		fmt.Sprintf("凭据用途：%s · 有效期 %d 秒", SafeText(meta.Purpose), meta.TTLSeconds),
	}
	if strings.EqualFold(strings.TrimSpace(meta.DeliveryState), uiprotocol.SecretDeliveryStateUncertain) {
		statusLine := "交付状态：未确认（已禁止自动或手动重发同一题）"
		if id := strings.TrimSpace(meta.DeliveryID); id != "" {
			statusLine += " · 交付号：" + SafeText(id)
		}
		if meta.AttemptedAt != nil && !meta.AttemptedAt.IsZero() {
			statusLine += " · 发起于：" + meta.AttemptedAt.Local().Format("15:04:05")
		}
		lines = append(lines, statusLine)
	}
	return lines
}

func qaScoreSpecLines(spec *uiprotocol.BoardScoreSpec) []string {
	if spec == nil {
		return nil
	}
	step := spec.Step
	if step <= 0 {
		step = 1
	}
	info := fmt.Sprintf("量表：%g 到 %g（步长 %g）", spec.Min, spec.Max, step)
	if spec.AllowSkip {
		info += " · 可按 Ctrl+K 跳过"
	}
	out := []string{info}
	if len(spec.Labels) > 0 {
		keys := make([]string, 0, len(spec.Labels))
		for k := range spec.Labels {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, SafeText(k)+"="+SafeText(spec.Labels[k]))
		}
		out = append(out, "分档："+strings.Join(parts, " · "))
	}
	return out
}

func (m *model) buildBoardQADeliveryLines(d uiprotocol.BoardDelivery, width, height int) []string {
	wrapped := wrap(qaDeliveryRefText(d), max(width-2, 10))
	m.board.qa.refScroll = clampInt(m.board.qa.refScroll, 0, max(len(wrapped)-max(height-1, 1), 0))
	out := append([]string{pad("交付物与来源参考（PgUp/PgDn 滚动 · Esc 后可按 Enter 重看）", width)},
		slicePaddedLines(wrapped, m.board.qa.refScroll, height-1, width, " ")...)
	return out
}

func qaChoiceBox(multi, focused, checked bool) string {
	if multi {
		if checked {
			return "[x] "
		}
		return "[ ] "
	}
	if focused {
		return "(●) "
	}
	return "( ) "
}

func (m *model) buildBoardQALines(width, height int) ([]string, *tea.Cursor) {
	qa, q := &m.board.qa, m.board.qa.question
	header := fmt.Sprintf("【待答问题 · %s · 目标 %s】", SafeText(q.KindLabel), SafeText(qa.goalID))
	if isSecretDeliveryUncertain(q) {
		header = fmt.Sprintf("【凭据交付未确认 · 禁止重发 · 目标 %s】", SafeText(qa.goalID))
	}
	lines := []string{pad(header, width)}
	lines = appendWrappedLines(lines, " 问题："+SafeText(q.Prompt), width)
	if q.Purpose != "" {
		lines = appendWrappedLines(lines, " 用途："+SafeText(q.Purpose), width)
	}
	lines = append(lines, "")

	var cursor *tea.Cursor
	placeInput := func(prefix string, in *textinput.Model) {
		line, cur := renderBoardInputLine(prefix, in, width, len(lines), height)
		lines = append(lines, line)
		if cur != nil {
			cursor = cur
		}
	}

	switch q.Kind {
	case "single", "multi":
		multi := q.Kind == "multi"
		if multi {
			hint := "空格勾选/取消，Enter 提交"
			if q.MinSelect > 0 || q.MaxSelect > 0 {
				hint += fmt.Sprintf("（需选 %d–%d 项）", q.MinSelect, q.MaxSelect)
			}
			lines = append(lines, pad(" "+hint, width))
		}
		for i, opt := range q.Options {
			txt := selectMark(i == qa.optCursor) + qaChoiceBox(multi, i == qa.optCursor, qa.selected[opt.ID]) + SafeText(opt.Label)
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
			placeInput(selectMark(focused)+qaChoiceBox(multi, focused, qa.useCustom)+"自定义：", &qa.textInput)
		}
	case "text":
		if q.MinLength > 0 || q.MaxLength > 0 {
			lines = append(lines, pad(fmt.Sprintf(" 长度要求：%d–%d 字", q.MinLength, q.MaxLength), width))
		} else if q.AllowEmpty {
			lines = append(lines, pad(" 允许留空直接回车提交", width))
		}
		placeInput(" 答复：", &qa.textInput)
	case "secret":
		for _, ln := range qaSecretMetaLines(q.Secret) {
			lines = appendWrappedLines(lines, " "+ln, width)
		}
		if isSecretDeliveryUncertain(q) {
			lines = append(lines, "")
			lines = appendWrappedLines(lines, " 【结果未确认 · 已停止且禁止重发】凭据可能已送达接收方，但未收到确认回执；系统已持久锁定同一题，即使重启后台也不会再次派发。", width)
			lines = appendWrappedLines(lines, " 下一步主动作：请先向接收方核对是否已收到该凭据（本界面绝不会越权标为已交付）。", width)
			lines = appendWrappedLines(lines, " 可用操作：按 Ctrl+R 只读刷新核对最新状态；确认后按 Ctrl+X 安全结束本题（归档为未确认结束，解除阻塞以允许另行发起新提问）；按 Esc 返回看板。", width)
		} else {
			lines = append(lines, pad(" 安全说明：输入全程以 * 遮蔽，绝不回显、不写入历史或日志。", width))
			placeInput(" 凭据：", &qa.secretInput)
		}
	case "score":
		for i, ln := range qaScoreSpecLines(q.Score) {
			if i == 0 {
				lines = append(lines, pad(" "+ln, width))
			} else {
				lines = appendWrappedLines(lines, " "+ln, width)
			}
		}
		placeInput(selectMark(qa.focus == 0)+"分值：", &qa.scoreInput)
		placeInput(selectMark(qa.focus == 1)+"说明：", &qa.commentInput)
	}
	return lines, cursor
}

func suiteUsageLabel(source string) string {
	if source == "ledger_preview" {
		return "账单预览，不扣费"
	}
	return "本机估算，不扣费"
}
