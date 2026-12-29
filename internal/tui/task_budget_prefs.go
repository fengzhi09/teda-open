package tui

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"

	"teda/internal/uiprotocol"
)

const (
	tbPrefsFieldEnabled = iota
	tbPrefsFieldCostEnabled
	tbPrefsFieldSmallExempt
	tbPrefsFieldCurrency
	tbPrefsFieldSmallLimit
	tbPrefsFieldCallSec
	tbPrefsFieldIdleSec
	tbPrefsFieldCumMin
	tbPrefsFieldHardStop
	tbPrefsFieldSaveAt
)

const tbPrefsTextCount = 4

var tbPrefsTextInputs = map[int]int{
	tbPrefsFieldSmallLimit: 0,
	tbPrefsFieldCallSec:    1,
	tbPrefsFieldIdleSec:    2,
	tbPrefsFieldCumMin:     3,
}

var tbPrefsFields = []budgetFieldDef{
	{label: "受管任务预算提醒", kind: budgetFieldToggle, hint: "默认关闭，不施加任何步数/金额/时间限制；开启后仅在任务未显式覆盖时继承。"},
	{label: "参考费用提醒", kind: budgetFieldToggle, hint: "按公开单价估算参考费用并提醒；未知单价不当零，非扣款或真实账单。"},
	{label: "小额免提醒", kind: budgetFieldToggle, hint: "参考费用已知且不超过阈值时免提醒；仅跳过金额提醒，不授予任何权限。"},
	{label: "币种", kind: budgetFieldChoice, hint: "USD 或 CNY，分币种统计不换汇。"},
	{label: "小额免提醒金额", kind: budgetFieldText, hint: "常规小数，最多 6 位；0 或留空表示不设小额免提醒阈值。"},
	{label: "单步时长阈值(秒)", kind: budgetFieldText, hint: "单次模型/步骤调用超过该秒数触发提醒；0 或留空表示不限制。"},
	{label: "无进展时长阈值(秒)", kind: budgetFieldText, hint: "长时间无有效进展时触发提醒；0 或留空表示不限制。"},
	{label: "累计执行阈值(分钟)", kind: budgetFieldText, hint: "任务累计墙钟时长达到该分钟数时触发提醒；0 或留空表示不限制。"},
	{label: "到时硬停在途步骤", kind: budgetFieldToggle, hint: "关=到时仅提醒并由你决定；开=到时尝试停止在途步骤（仍需核对停止回执）。"},
	{label: "保存受管任务偏好", kind: budgetFieldSave, hint: "Enter 或 Ctrl+S 保存；F5 切回单轮预算；Esc 返回不保存。"},
}

type taskBudgetPrefsState struct {
	active       bool // true 表示 F4 当前处于“受管任务默认预算”页签
	inputs       [tbPrefsTextCount]textinput.Model
	field        int
	enabled      bool
	costEnabled  bool
	smallExempt  bool
	hardStop     bool
	currencies   []string
	currencyIdx  int
	saved        uiprotocol.TaskBudgetPrefs
	pricingModel string
	gaps         []string
	loaded       bool
	loading      bool
	saving       bool
	notice       string
	scroll       int
	gen          int
	boundGen     int
	cancel       context.CancelFunc
}

type taskBudgetPrefsMsg struct {
	gen          int
	boundGen     int
	expectedInst string
	kind         string // "get" or "set"
	out          uiprotocol.TaskBudgetPrefsOut
	err          error
}

func newTaskBudgetPrefsState() taskBudgetPrefsState {
	s := taskBudgetPrefsState{currencies: []string{"USD", "CNY"}}
	placeholders := [tbPrefsTextCount]string{"0 或留空表示不免提醒", "0 或留空表示不设", "0 或留空表示不设", "0 或留空表示不设"}
	limits := [tbPrefsTextCount]int{32, 12, 12, 12}
	for i := range s.inputs {
		s.inputs[i] = textinput.New()
		s.inputs[i].Placeholder = placeholders[i]
		s.inputs[i].CharLimit = limits[i]
		s.inputs[i].SetVirtualCursor(false)
	}
	return s
}

func (m *model) cancelTaskBudgetPrefs() {
	cancelSlot(&m.taskBudget.prefs.cancel)
}

func (m *model) toggleBudgetSettingsTab() tea.Cmd {
	p := &m.taskBudget.prefs
	p.active = !p.active
	if p.active {
		p.notice = ""
		p.scroll = 0
		if !p.loaded && !p.loading {
			return m.loadTaskBudgetPrefs()
		}
		m.focusTaskBudgetPrefsField()
		return nil
	}
	m.focusBudgetField()
	return nil
}

func (m *model) loadTaskBudgetPrefs() tea.Cmd {
	client, inst, _, boundGen := m.taskBudgetClient()
	if client == nil {
		return nil
	}
	p := &m.taskBudget.prefs
	cancelSlot(&p.cancel)
	p.gen++
	gen := p.gen
	p.boundGen = boundGen
	p.loading = true
	p.notice = "正在读取受管任务默认预算偏好……"

	ctx, cancel := context.WithTimeout(context.Background(), taskBudgetRPCTimeout)
	p.cancel = cancel

	return func() tea.Msg {
		defer cancel()
		var out uiprotocol.TaskBudgetPrefsOut
		err := client.Call(ctx, uiprotocol.FuncTaskBudgetPrefsGet, uiprotocol.TaskBudgetPrefsGetArgs{}, &out)
		return taskBudgetPrefsMsg{
			gen:          gen,
			boundGen:     boundGen,
			expectedInst: inst,
			kind:         "get",
			out:          out,
			err:          err,
		}
	}
}

func (m *model) saveTaskBudgetPrefs() tea.Cmd {
	p := &m.taskBudget.prefs
	if !p.loaded {
		p.notice = "尚未读取当前受管任务预算偏好，暂不能保存。"
		return nil
	}
	if p.saving {
		return nil
	}
	prefs, errText := p.buildPrefs()
	if errText != "" {
		p.notice = errText
		return nil
	}
	client, inst, _, boundGen := m.taskBudgetClient()
	if client == nil {
		return nil
	}
	cancelSlot(&p.cancel)
	p.gen++
	gen := p.gen
	p.boundGen = boundGen
	p.saving = true
	p.notice = "正在保存受管任务默认预算偏好……"

	ctx, cancel := context.WithTimeout(context.Background(), taskBudgetRPCTimeout)
	p.cancel = cancel

	return func() tea.Msg {
		defer cancel()
		var out uiprotocol.TaskBudgetPrefsOut
		err := client.Call(ctx, uiprotocol.FuncTaskBudgetPrefsSet, uiprotocol.TaskBudgetPrefsSetArgs{
			ExpectedBackendInstanceID: inst,
			Prefs:                     prefs,
		}, &out)
		return taskBudgetPrefsMsg{
			gen:          gen,
			boundGen:     boundGen,
			expectedInst: inst,
			kind:         "set",
			out:          out,
			err:          err,
		}
	}
}

func (m *model) applyTaskBudgetPrefsMsg(msg taskBudgetPrefsMsg) (tea.Model, tea.Cmd) {
	p := &m.taskBudget.prefs
	if msg.gen != p.gen || msg.boundGen != m.boardBackendGen() {
		return m, nil
	}
	p.loading = false
	p.saving = false
	if msg.err != nil {
		p.notice = "受管任务预算偏好操作失败：" + SafeText(msg.err.Error())
		return m, nil
	}
	if reason, bad := validateBackendIdentity(msg.expectedInst, msg.out.Base.InstanceID, "", nil); bad {
		p.notice = reason
		return m, nil
	}
	p.applyOut(msg.out)
	p.loaded = true
	if msg.kind == "set" {
		p.notice = fmt.Sprintf("已保存受管任务默认预算偏好（修订 r%d）。", msg.out.Prefs.Revision)
	} else {
		p.notice = ""
	}
	if m.mode == modeBudget && p.active {
		m.focusTaskBudgetPrefsField()
	}
	return m, nil
}

func (p *taskBudgetPrefsState) applyOut(out uiprotocol.TaskBudgetPrefsOut) {
	s := out.Prefs
	p.saved = s
	p.enabled = s.Enabled
	p.costEnabled = s.CostEnabled
	p.smallExempt = s.SmallAmountExempt
	p.hardStop = s.StopInFlightOnTimeLimit
	p.currencies, p.currencyIdx = budgetCurrencyChoices(s.Currency)
	p.pricingModel = strings.TrimSpace(out.PricingModel)
	p.gaps = append([]string(nil), out.Gaps...)

	p.inputs[0].SetValue(budgetAmountText(s.SmallAmountLimitMicros))
	if s.CallTimeoutMs > 0 {
		p.inputs[1].SetValue(strconv.FormatInt(s.CallTimeoutMs/1000, 10))
	} else {
		p.inputs[1].SetValue("")
	}
	if s.IdleTimeoutMs > 0 {
		p.inputs[2].SetValue(strconv.FormatInt(s.IdleTimeoutMs/1000, 10))
	} else {
		p.inputs[2].SetValue("")
	}
	if s.MaxCumulativeMs > 0 {
		p.inputs[3].SetValue(strconv.FormatInt(s.MaxCumulativeMs/60000, 10))
	} else {
		p.inputs[3].SetValue("")
	}
}

func parseNonNegInt64(text string) (int64, bool) {
	text = strings.TrimSpace(text)
	if text == "" {
		return 0, true
	}
	v, err := strconv.ParseInt(text, 10, 64)
	if err != nil || v < 0 {
		return 0, false
	}
	return v, true
}

func (p *taskBudgetPrefsState) buildPrefs() (uiprotocol.TaskBudgetPrefs, string) {
	smallLimit, ok := parseBudgetAmount(p.inputs[0].Value())
	if !ok {
		return uiprotocol.TaskBudgetPrefs{}, "小额免提醒金额格式无效：请填写非负小数（最多 6 位小数）。"
	}
	callSec, ok := parseNonNegInt64(p.inputs[1].Value())
	if !ok {
		return uiprotocol.TaskBudgetPrefs{}, "单步时长阈值必须是非负整数秒。"
	}
	idleSec, ok := parseNonNegInt64(p.inputs[2].Value())
	if !ok {
		return uiprotocol.TaskBudgetPrefs{}, "无进展时长阈值必须是非负整数秒。"
	}
	cumMin, ok := parseNonNegInt64(p.inputs[3].Value())
	if !ok {
		return uiprotocol.TaskBudgetPrefs{}, "累计执行时长阈值必须是非负整数分钟。"
	}
	cur := "USD"
	if p.currencyIdx >= 0 && p.currencyIdx < len(p.currencies) {
		cur = p.currencies[p.currencyIdx]
	}
	return uiprotocol.TaskBudgetPrefs{
		Enabled:                 p.enabled,
		CostEnabled:             p.costEnabled,
		SmallAmountExempt:       p.smallExempt,
		Currency:                cur,
		SmallAmountLimitMicros:  smallLimit,
		CallTimeoutMs:           callSec * 1000,
		IdleTimeoutMs:           idleSec * 1000,
		MaxCumulativeMs:         cumMin * 60000,
		StopInFlightOnTimeLimit: p.hardStop,
		Revision:                p.saved.Revision,
	}, ""
}

func (m *model) focusTaskBudgetPrefsField() {
	p := &m.taskBudget.prefs
	for i := range p.inputs {
		p.inputs[i].Blur()
	}
	if !p.loaded {
		return
	}
	if idx, ok := tbPrefsTextInputs[p.field]; ok {
		p.inputs[idx].Focus()
	}
}

func (m *model) handleTaskBudgetPrefsKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	p := &m.taskBudget.prefs
	key := msg.String()
	switch key {
	case "ctrl+c":
		m.closing = true
		m.cancelAll()
		return m, tea.Quit
	case "esc":
		m.closeBudgetSettings("已返回，未保存受管任务预算偏好修改。")
		return m, nil
	case "f5":
		return m, m.toggleBudgetSettingsTab()
	case "ctrl+s":
		return m, m.saveTaskBudgetPrefs()
	case "tab", "down":
		p.field = (p.field + 1) % len(tbPrefsFields)
		m.focusTaskBudgetPrefsField()
		return m, nil
	case "shift+tab", "up":
		p.field = (p.field - 1 + len(tbPrefsFields)) % len(tbPrefsFields)
		m.focusTaskBudgetPrefsField()
		return m, nil
	}

	if !p.loaded {
		return m, nil
	}

	def := tbPrefsFields[p.field]
	switch def.kind {
	case budgetFieldToggle:
		if key == " " || key == "space" || key == "enter" || key == "left" || key == "right" {
			switch p.field {
			case tbPrefsFieldEnabled:
				p.enabled = !p.enabled
			case tbPrefsFieldCostEnabled:
				p.costEnabled = !p.costEnabled
			case tbPrefsFieldSmallExempt:
				p.smallExempt = !p.smallExempt
			case tbPrefsFieldHardStop:
				p.hardStop = !p.hardStop
			}
			return m, nil
		}
	case budgetFieldChoice:
		if key == " " || key == "space" || key == "enter" || key == "right" || key == "left" {
			if len(p.currencies) > 0 {
				p.currencyIdx = (p.currencyIdx + 1) % len(p.currencies)
			}
			return m, nil
		}
	case budgetFieldSave:
		if key == "enter" || key == " " || key == "space" {
			return m, m.saveTaskBudgetPrefs()
		}
	case budgetFieldText:
		if idx, ok := tbPrefsTextInputs[p.field]; ok {
			var cmd tea.Cmd
			p.inputs[idx], cmd = p.inputs[idx].Update(msg)
			return m, cmd
		}
	}
	return m, nil
}

func (m *model) handleTaskBudgetPrefsPaste(msg tea.PasteMsg) tea.Cmd {
	p := &m.taskBudget.prefs
	if !p.loaded {
		return nil
	}
	if idx, ok := tbPrefsTextInputs[p.field]; ok {
		var cmd tea.Cmd
		p.inputs[idx], cmd = p.inputs[idx].Update(msg)
		return cmd
	}
	return nil
}

func (m *model) renderTaskBudgetPrefsBody() (string, *tea.Cursor) {
	p := &m.taskBudget.prefs
	w := m.width
	if w < 40 {
		w = 40
	}
	var lines []string
	lines = append(lines, "作用域：受管后台任务全局默认偏好（与 F4 单轮对话预算独立；按 F5 切换页签）")
	lines = append(lines, "说明：参考金额仅按公开单价估算，非扣款或真实账单；未知项不当零；小额免提醒不授予任何权限。")
	if p.pricingModel != "" {
		lines = append(lines, "参考计价模型："+SafeText(p.pricingModel))
	}
	if len(p.gaps) > 0 {
		lines = append(lines, "当前缺项："+SafeText(strings.Join(p.gaps, "、")))
	}
	lines = append(lines, "")

	for i, f := range tbPrefsFields {
		marker := "  "
		if i == p.field {
			marker = "> "
		}
		var val string
		switch f.kind {
		case budgetFieldToggle:
			switch i {
			case tbPrefsFieldEnabled:
				val = budgetOnOff(p.enabled)
			case tbPrefsFieldCostEnabled:
				val = budgetOnOff(p.costEnabled)
			case tbPrefsFieldSmallExempt:
				val = budgetOnOff(p.smallExempt)
			case tbPrefsFieldHardStop:
				if p.hardStop {
					val = "开（到时尝试硬停在途步骤）"
				} else {
					val = "关（到时仅提醒）"
				}
			}
		case budgetFieldChoice:
			if p.currencyIdx >= 0 && p.currencyIdx < len(p.currencies) {
				val = p.currencies[p.currencyIdx]
			}
		case budgetFieldText:
			if idx, ok := tbPrefsTextInputs[i]; ok {
				val = p.inputs[idx].View()
			}
		case budgetFieldSave:
			val = "[Enter / Ctrl+S 保存]"
		}
		lines = append(lines, fmt.Sprintf("%s%s：%s", marker, f.label, val))
		if i == p.field && f.hint != "" {
			lines = append(lines, "    "+f.hint)
		}
	}

	if p.notice != "" {
		lines = append(lines, "", "状态："+SafeText(p.notice))
	}
	return strings.Join(lines, "\n"), nil
}
