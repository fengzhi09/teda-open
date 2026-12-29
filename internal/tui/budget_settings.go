package tui

import (
	"context"
	"strconv"
	"strings"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"

	"teda/internal/uiprotocol"
)

// budgetFooterHint 在 80 列内完整可见。
const budgetFooterHint = "Tab/↓ 下一项  ↑ 上一项  空格 切换  Ctrl+S 保存  Esc 返回不保存  Ctrl+C 退出"

// budgetIntro 说明预算提醒为什么存在、按什么估算，以及小额免提醒的权限边界。
var budgetIntro = []string{
	"预算金额只按你填写的公开参考单价估算，与套餐、折扣和真实账单无关，不会扣款。",
	"开启提醒后，每轮对话发送前显示参考金额；价格未知时显示未知，并由你本次确认。",
	"小额免提醒只跳过金额提醒，不授予任何工具权限；这里没有每日或资金硬上限。",
}

type budgetFieldKind int

const (
	budgetFieldToggle budgetFieldKind = iota
	budgetFieldChoice
	budgetFieldText
	budgetFieldSave
)

type budgetFieldDef struct {
	label string
	kind  budgetFieldKind
	hint  string
}

// 字段序号即 Tab 顺序，最后一项是保存。
const (
	budgetFieldEnabled = iota
	budgetFieldAutoSmall
	budgetFieldCurrency
	budgetFieldModel
	budgetFieldInputRate
	budgetFieldOutputRate
	budgetFieldOutputTokens
	budgetFieldLimit
	budgetFieldSaveAt
)

// budgetTextInputs 把文本字段序号对应到 budgetState.inputs 的下标。
var budgetTextInputs = map[int]int{
	budgetFieldModel: 0, budgetFieldInputRate: 1, budgetFieldOutputRate: 2,
	budgetFieldOutputTokens: 3, budgetFieldLimit: 4,
}

const budgetTextInputsCount = 5

// budgetFields 是设置页的字段表；提示只在字段获得焦点时显示。
var budgetFields = []budgetFieldDef{
	{label: "预算提醒", kind: budgetFieldToggle, hint: "开启后每轮对话发送前显示参考估算金额；关闭则不估算、不提醒。"},
	{label: "小额免提醒", kind: budgetFieldToggle, hint: "单轮估算不超过免提醒金额时直接发送；只跳过金额提醒，不授予任何工具权限。"},
	{label: "币种", kind: budgetFieldChoice, hint: "USD 或 CNY。"},
	{label: "参考模型", kind: budgetFieldText, hint: "你手动填写的参考模型名，只用于估算，不切换实际使用的模型。"},
	{label: "输入单价", kind: budgetFieldText, hint: "每百万 Token 的金额，最多 6 位小数；0 或留空表示未知。"},
	{label: "输出单价", kind: budgetFieldText, hint: "每百万 Token 的金额，最多 6 位小数；0 或留空表示未知。"},
	{label: "预估输出 Token", kind: budgetFieldText, hint: "参考输出长度，留空按 1024。"},
	{label: "单轮免提醒金额", kind: budgetFieldText, hint: "单轮估算不超过它时免提醒；0 表示不免提醒。"},
	{label: "保存并返回", kind: budgetFieldSave, hint: "Enter 或 Ctrl+S 保存；Esc 返回且不保存。"},
}

// budgetState 是全局预算设置页的状态，另存一份只为弹窗显示而读取的当前设置。
// 设置只在 loaded 之后才能编辑和保存：读取失败时表单里可能是默认值，写回会覆盖用户已有的设置。
type budgetState struct {
	inputs      [budgetTextInputsCount]textinput.Model
	field       int
	enabled     bool
	autoSmall   bool
	currencies  []string
	currencyIdx int
	saved       uiprotocol.BudgetSettings
	loaded      bool
	loading     bool
	saving      bool
	notice      string
	scroll      int
	cancel      context.CancelFunc
	gen         int

	quote        *uiprotocol.BudgetSettings
	quoteFor     string
	quoteLoading bool
	quoteCancel  context.CancelFunc
	quoteGen     int
}

type budgetMsg struct {
	gen          int
	boundGen     int
	expectedInst string
	kind         string // get 或 set
	out          uiprotocol.BudgetOut
	err          error
}

func newBudgetState() budgetState {
	b := budgetState{currencies: []string{"USD", "CNY"}}
	placeholders := [budgetTextInputsCount]string{"留空表示未设参考模型", "0 或留空表示未知", "0 或留空表示未知", "留空按 1024", "0 表示不免提醒"}
	limits := [budgetTextInputsCount]int{120, 32, 32, 12, 32}
	for i := range b.inputs {
		b.inputs[i] = textinput.New()
		b.inputs[i].Placeholder, b.inputs[i].CharLimit = placeholders[i], limits[i]
		b.inputs[i].SetVirtualCursor(false) // 与对话输入一致：用终端真实光标，输入法候选窗跟随输入位置
	}
	return b
}

func (m *model) cancelBudget()      { cancelSlot(&m.budget.cancel) }
func (m *model) cancelBudgetQuote() { cancelSlot(&m.budget.quoteCancel) }

// openBudgetSettings 从主对话打开全局预算设置：不发送、不改草稿，读到当前设置后才允许编辑。
func (m *model) openBudgetSettings() tea.Cmd {
	m.syncBoardBackendFromActiveRun()
	b := &m.budget
	m.closeChatMenu("")
	m.chat.question.clearSensitive()
	m.chat.question.blurInputs()
	m.chat.input.Blur()
	m.mode, m.err = modeBudget, nil
	m.taskBudget.prefs.active = false
	b.field, b.scroll, b.notice = budgetFieldEnabled, 0, ""
	m.focusBudgetField()
	return m.loadBudgetSettings()
}

func (m *model) loadBudgetSettings() tea.Cmd {
	b := &m.budget
	if b.saving {
		b.notice = "正在保存预算设置，请稍候。"
		return nil
	}
	client, _, expectedInst, _, boundGen := m.boardBackend()
	b.loaded, b.loading, b.notice = false, true, ""
	m.focusBudgetField()
	return startSlotRPC(&b.cancel, &b.gen, callTimeout, client, uiprotocol.FuncBudgetGet,
		uiprotocol.BudgetGetArgs{}, func(gen int, out uiprotocol.BudgetOut, err error) tea.Msg {
			return budgetMsg{gen: gen, boundGen: boundGen, expectedInst: expectedInst, kind: "get", out: out, err: err}
		})
}

func (m *model) applyBudgetMsg(msg budgetMsg) (tea.Model, tea.Cmd) {
	b := &m.budget
	if msg.gen != b.gen || msg.boundGen != m.boardBackendGen() {
		return m, nil
	}
	b.loading, b.saving = false, false
	if msg.err != nil {
		if msg.kind == "set" {
			b.notice = "保存预算设置未完成：" + SafeText(msg.err.Error()) + "；修改仍在表单里，可重试，或按 Ctrl+R 重新读取。"
		} else {
			b.notice = "读取预算设置失败：" + SafeText(msg.err.Error()) + "；按 Ctrl+R 重试，Esc 返回对话。未读到前不能保存。"
		}
		m.focusBudgetField()
		return m, nil
	}
	if reason, bad := validateBackendIdentity(msg.expectedInst, msg.out.InstanceID, "", nil); bad {
		b.notice = reason
		m.focusBudgetField()
		return m, nil
	}
	b.applySettings(msg.out.Settings)
	if msg.kind != "set" {
		m.focusBudgetField()
		return m, nil
	}
	// 设置已变化：等待中的报价按旧策略得出，作废后由用户重新按 Enter 报价。
	rev := strconv.FormatUint(b.saved.Revision, 10)
	notice := "预算设置已保存（修订 " + rev + "），对话与草稿已保留。"
	if m.chat.approval != nil {
		m.declineChatBudget("")
		notice = "预算设置已保存（修订 " + rev + "），草稿已保留；本轮需重新按 Enter 获取参考金额。"
	}
	m.closeBudgetSettings(notice)
	return m, textinput.Blink
}

// closeBudgetSettings 回到对话：丢弃未保存的修改，保留草稿与当前对话；迟到的读取结果不再采纳。
func (m *model) closeBudgetSettings(notice string) {
	b := &m.budget
	m.cancelBudget()
	b.gen++
	b.loading, b.notice = false, ""
	for i := range b.inputs {
		b.inputs[i].Blur()
	}
	m.mode, m.err = modeChat, nil
	if m.chatQuestionFocused() {
		m.chat.input.Blur()
		m.focusChatQuestionInnerInput()
	} else {
		m.chat.input.Focus()
	}
	m.chat.notice = notice
}

func (m *model) saveBudgetSettings() tea.Cmd {
	b := &m.budget
	switch {
	case b.saving || b.loading:
		b.notice = "正在处理预算设置，请稍候。"
		return nil
	case !b.loaded:
		b.notice = "尚未读到当前预算设置，不能保存；按 Ctrl+R 重试，Esc 返回对话。"
		return nil
	}
	settings, problem := b.settings()
	if problem != "" {
		b.notice = problem
		return nil
	}
	client, _, expectedInst, _, boundGen := m.boardBackend()
	b.saving, b.notice = true, ""
	m.focusBudgetField()
	return startSlotRPC(&b.cancel, &b.gen, callTimeout, client, uiprotocol.FuncBudgetSet,
		uiprotocol.BudgetSetArgs{ExpectedBackendInstanceID: expectedInst, Settings: settings},
		func(gen int, out uiprotocol.BudgetOut, err error) tea.Msg {
			return budgetMsg{gen: gen, boundGen: boundGen, expectedInst: expectedInst, kind: "set", out: out, err: err}
		})
}

// settings 把表单换算成协议设置；任何一项不合法都返回原因且不保存。
func (b *budgetState) settings() (uiprotocol.BudgetSettings, string) {
	s := uiprotocol.BudgetSettings{Enabled: b.enabled, AutoSmall: b.autoSmall, Currency: b.currencies[b.currencyIdx],
		Model: lineText(b.inputs[budgetTextInputs[budgetFieldModel]].Value()), Revision: b.saved.Revision}
	for _, f := range []struct {
		field, input int
		label        string
		target       *int64
	}{
		{budgetFieldInputRate, budgetTextInputs[budgetFieldInputRate], "输入单价", &s.InputRate},
		{budgetFieldOutputRate, budgetTextInputs[budgetFieldOutputRate], "输出单价", &s.OutputRate},
		{budgetFieldLimit, budgetTextInputs[budgetFieldLimit], "单轮免提醒金额", &s.Limit},
	} {
		value, ok := parseBudgetAmount(b.inputs[f.input].Value())
		if !ok {
			return s, f.label + "应是最多 6 位小数的非负金额，未保存。"
		}
		*f.target = value
	}
	text := strings.TrimSpace(b.inputs[budgetTextInputs[budgetFieldOutputTokens]].Value())
	tokens := budgetDefaultOutputTokens
	if text != "" {
		var err error
		if tokens, err = strconv.Atoi(text); err != nil || tokens < 0 || tokens > budgetMaxTokens {
			return s, "预估输出 Token 应是 0 到 1000000000 之间的整数，未保存。"
		}
	}
	s.OutputTokens = tokens
	return s, ""
}

// applySettings 用后台返回的设置覆盖表单，并记为已保存的基线。
func (b *budgetState) applySettings(s uiprotocol.BudgetSettings) {
	b.enabled, b.autoSmall = s.Enabled, s.AutoSmall
	b.currencies, b.currencyIdx = budgetCurrencyChoices(s.Currency)
	tokens := s.OutputTokens
	if tokens <= 0 {
		tokens = budgetDefaultOutputTokens
	}
	values := [budgetTextInputsCount]string{
		s.Model, budgetAmountText(s.InputRate), budgetAmountText(s.OutputRate), strconv.Itoa(tokens), budgetAmountText(s.Limit),
	}
	for i, value := range values {
		b.inputs[i].SetValue(SafeText(value))
		b.inputs[i].CursorEnd()
	}
	b.saved, b.loaded, b.notice = s, true, ""
}

// budgetAmountText 是表单里的金额写法；0 表示未填，显示为空。
func budgetAmountText(micro int64) string {
	if micro <= 0 {
		return ""
	}
	return formatBudgetAmount(micro)
}

// budgetCurrencyChoices 返回可选币种及当前选中项；后台给出未登记的币种时原样保留，不静默改写。
func budgetCurrencyChoices(current string) ([]string, int) {
	choices := []string{"USD", "CNY"}
	for i, choice := range choices {
		if choice == current {
			return choices, i
		}
	}
	if current = SafeText(current); lineText(current) != "" && !strings.ContainsAny(current, "\n\t") {
		return append(choices, current), len(choices)
	}
	return choices, 0
}

// dirty 报告表单是否有未保存的修改；无法换算的输入一律视为已修改。
func (b *budgetState) dirty() bool {
	current, problem := b.settings()
	return problem != "" || current != b.saved
}

func (m *model) focusBudgetField() {
	b := &m.budget
	for i := range b.inputs {
		b.inputs[i].Blur()
	}
	if !b.loaded || b.saving {
		return
	}
	if idx, ok := budgetTextInputs[b.field]; ok {
		b.inputs[idx].Focus()
	}
}

func (m *model) moveBudgetField(delta int) tea.Cmd {
	b := &m.budget
	b.field = (b.field + delta + len(budgetFields)) % len(budgetFields)
	m.focusBudgetField()
	return textinput.Blink
}

// handleBudgetKey 是设置页的键位分派：Tab、Enter、↑↓ 换字段，空格切换开关与币种，
// Ctrl+S 保存，Ctrl+R 重新读取，Esc 返回不保存。粘贴只能进入当前文本字段，不能触发保存。
func (m *model) handleBudgetKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	if m.taskBudget.prefs.active {
		return m.handleTaskBudgetPrefsKey(msg)
	}
	b := &m.budget
	switch key := msg.String(); key {
	case "f5":
		return m, m.toggleBudgetSettingsTab()
	case "ctrl+c":
		return m, m.quit()
	case "ctrl+s":
		return m, m.saveBudgetSettings()
	case "ctrl+r":
		return m, m.loadBudgetSettings()
	case "esc":
		if b.saving {
			b.notice = "正在保存预算设置，请稍候。"
			return m, nil
		}
		switch {
		case m.chat.approval != nil && b.loaded && b.dirty():
			m.closeBudgetSettings("Y 本次继续  N/Esc 留稿：预算设置未保存。")
		case m.chat.approval != nil:
			m.closeBudgetSettings("Y 本次继续  N/Esc 留稿：预算设置无变化。")
		case b.loaded && b.dirty():
			m.closeBudgetSettings("已离开预算设置，未保存的修改没有生效。")
		default:
			m.closeBudgetSettings("已返回对话；预算设置没有变化。")
		}
		return m, textinput.Blink
	}
	if b.saving {
		b.notice = "正在保存预算设置，请稍候。"
		return m, nil
	}
	if !b.loaded {
		b.notice = "尚未读到当前预算设置：Ctrl+R 重试，Esc 返回对话。"
		return m, nil
	}
	switch key := msg.String(); key {
	case "enter":
		if b.field == budgetFieldSaveAt {
			return m, m.saveBudgetSettings()
		}
		return m, m.moveBudgetField(1)
	case "tab", "down":
		return m, m.moveBudgetField(1)
	case "shift+tab", "up":
		return m, m.moveBudgetField(-1)
	case "space", "left", "right":
		switch b.field {
		case budgetFieldEnabled:
			if key == "space" {
				b.enabled = !b.enabled
			}
			return m, nil
		case budgetFieldAutoSmall:
			if key == "space" {
				b.autoSmall = !b.autoSmall
			}
			return m, nil
		case budgetFieldCurrency:
			b.currencyIdx = (b.currencyIdx + stepDir(key == "left") + len(b.currencies)) % len(b.currencies)
			return m, nil
		case budgetFieldSaveAt:
			return m, nil
		}
	}
	if idx, ok := budgetTextInputs[b.field]; ok {
		var cmd tea.Cmd
		b.inputs[idx], cmd = b.inputs[idx].Update(msg)
		return m, cmd
	}
	return m, nil
}

func (m *model) handleBudgetPaste(msg tea.PasteMsg) tea.Cmd {
	if m.taskBudget.prefs.active {
		return m.handleTaskBudgetPrefsPaste(msg)
	}
	b := &m.budget
	idx, ok := budgetTextInputs[b.field]
	if !ok || b.saving || !b.loaded {
		return nil
	}
	var cmd tea.Cmd
	b.inputs[idx], cmd = b.inputs[idx].Update(msg)
	return cmd
}

// startBudgetQuoteSettings 读取当前设置，只用于在确认弹窗里显示单价与缺项；读不到时弹窗照常可用。
func (m *model) startBudgetQuoteSettings(approval string) tea.Cmd {
	b := &m.budget
	b.quote, b.quoteFor, b.quoteLoading = nil, approval, true
	return startSlotRPC(&b.quoteCancel, &b.quoteGen, callTimeout, m.client, uiprotocol.FuncBudgetGet,
		uiprotocol.BudgetGetArgs{}, func(gen int, out uiprotocol.BudgetOut, err error) tea.Msg {
			return budgetQuoteMsg{gen: gen, approval: approval, out: out, err: err}
		})
}

func (m *model) applyBudgetQuote(msg budgetQuoteMsg) {
	b := &m.budget
	if msg.gen != b.quoteGen {
		return
	}
	b.quoteLoading = false
	if msg.err != nil {
		return
	}
	settings := msg.out.Settings
	b.quote = &settings
}

func (b *budgetState) quoteSettings(approval string) *uiprotocol.BudgetSettings {
	if b.quote == nil || b.quoteFor != approval {
		return nil
	}
	return b.quote
}

func (m *model) budgetHeader() string {
	if m.taskBudget.prefs.active {
		p := &m.taskBudget.prefs
		state := "正在读取…"
		switch {
		case p.saving:
			state = "正在保存…"
		case p.loaded:
			state = "修订 " + strconv.FormatUint(p.saved.Revision, 10)
		}
		return "预算设置 · 受管任务默认预算（F5 切单轮） · " + state
	}
	state := "正在读取…"
	switch {
	case m.budget.saving:
		state = "正在保存…"
	case m.budget.loaded:
		state = "修订 " + strconv.FormatUint(m.budget.saved.Revision, 10)
	}
	return "预算设置 · 全局参考预算 · " + state
}

func (m *model) budgetStatus() string {
	b := &m.budget
	switch {
	case b.notice != "":
		return b.notice
	case b.saving:
		return "正在保存预算设置…"
	case b.loading:
		return "正在读取预算设置…"
	}
	return "金额只是按参考单价估算的参考值，不是账单，也不会扣款。"
}

func (m *model) budgetChoiceText(field int) string {
	b := &m.budget
	switch field {
	case budgetFieldEnabled:
		return budgetOnOff(b.enabled) + "   空格 切换"
	case budgetFieldAutoSmall:
		return budgetOnOff(b.autoSmall) + "   空格 切换"
	case budgetFieldCurrency:
		return b.currencies[b.currencyIdx] + "   空格 / ← → 切换"
	}
	return ""
}

func budgetOnOff(on bool) string {
	if on {
		return "开"
	}
	return "关"
}

// renderBudgetBody 渲染设置页正文，并让获得焦点的字段保持在可见范围内；文本字段声明终端真实光标。
func (m *model) renderBudgetBody() (string, *tea.Cursor) {
	if m.taskBudget.prefs.active {
		return m.renderTaskBudgetPrefsBody()
	}
	b := &m.budget
	height, width := m.listHeight(), m.width
	type row struct {
		text  string
		input *textinput.Model
		field int
	}
	rows := []row{}
	addText := func(text string) {
		for _, line := range wrap(SafeText(text), max(width-3, 8)) {
			rows = append(rows, row{text: " " + line, field: -1})
		}
	}
	for _, para := range budgetIntro {
		addText(para)
	}
	addText("")
	focusRow := 0
	for i, def := range budgetFields {
		mark := selectMark(i == b.field)
		switch def.kind {
		case budgetFieldSave:
			rows = append(rows, row{text: mark + def.label + "（Enter 或 Ctrl+S）", field: i})
		case budgetFieldText:
			rows = append(rows, row{text: mark + def.label + "：", input: &b.inputs[budgetTextInputs[i]], field: i})
		default:
			rows = append(rows, row{text: mark + def.label + "：" + m.budgetChoiceText(i), field: i})
		}
		if i == b.field {
			focusRow = len(rows) - 1
		}
	}
	if b.loaded {
		addText("   " + budgetFields[b.field].hint)
	}
	if b.notice != "" {
		addText("")
		addText(b.notice)
	}
	b.scroll = clampInt(b.scroll, focusRow-(height-1), focusRow)
	b.scroll = clampInt(b.scroll, 0, max(len(rows)-height, 0))
	lines := make([]string, 0, height)
	var cursor *tea.Cursor
	for i := b.scroll; i < len(rows) && len(lines) < height; i++ {
		r := rows[i]
		if r.input == nil {
			lines = append(lines, pad(r.text, width))
			continue
		}
		line, cur := renderBoardInputLine(r.text, r.input, width, len(lines), height)
		lines = append(lines, line)
		if r.field == b.field && cur != nil {
			cursor = cur
		}
	}
	return fitLines(lines, height, width), cursor
}

func (m *model) budgetCursor() *tea.Cursor {
	_, cursor := m.renderBudgetBody()
	return cursor
}
