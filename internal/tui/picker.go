package tui

import (
	"context"
	"fmt"
	"strings"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"

	"teda/internal/uiprotocol"
)

type catalogMsg struct {
	gen int
	out uiprotocol.SourcesListOut
	err error
}

// pickerState 是会话选择器：条目全部来自后台 ui.sources.list，source_ref 只能原样回传。
type pickerState struct {
	input         textinput.Model
	entries       []uiprotocol.SourceItem
	visible       []int
	cursor        int
	offset        int
	source        int
	sources       []string
	gen           int
	loading       bool
	loaded        bool
	providers     []uiprotocol.ProviderStatus
	partial       bool
	partialReason string
	selected      string
	cancel        context.CancelFunc
	selector      selectorState
}

func newPickerState() pickerState {
	input := textinput.New()
	input.Placeholder = "输入文字筛选标题或提供方"
	return pickerState{input: input}
}

func (p *pickerState) cancelLoad() { cancelSlot(&p.cancel) }

// startCatalog 异步列举会话来源；工作目录、提供方初始化与预算都归后台。
func (m *model) startCatalog(query string) tea.Cmd {
	m.picker.cancelLoad()
	m.picker.gen++
	gen := m.picker.gen
	m.picker.loading, m.picker.loaded = true, false
	m.status = "正在读取后台登记的会话来源"
	args := uiprotocol.SourcesListArgs{Resource: uiprotocol.ResourceSession, Query: query, Limit: pageLimit}
	client := m.client
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	m.picker.cancel = cancel
	return func() tea.Msg {
		defer cancel()
		out, err := listSourcePages(ctx, client, args)
		return catalogMsg{gen: gen, out: out, err: err}
	}
}

func (m *model) applyCatalog(msg catalogMsg) {
	if msg.gen != m.picker.gen {
		return
	}
	m.picker.loading, m.picker.loaded = false, true
	if msg.err != nil {
		m.picker.entries, m.picker.providers = nil, nil
		m.refilterPicker()
		m.status, m.err = "会话来源读取失败", msg.err
		return
	}
	m.err = nil
	m.picker.entries, m.picker.providers = msg.out.Items, msg.out.Providers
	m.picker.partial, m.picker.partialReason = msg.out.Partial, msg.out.PartialReason
	m.picker.sources = sourceNames(msg.out.Items)
	m.picker.source = clampInt(m.picker.source, 0, len(m.picker.sources)-1)
	m.refilterPicker()
	m.status = m.pickerSummary()
}

func sourceNames(items []uiprotocol.SourceItem) []string {
	names := []string{"全部"}
	seen := map[string]bool{}
	for _, item := range items {
		if item.Provider != "" && !seen[item.Provider] {
			seen[item.Provider] = true
			names = append(names, item.Provider)
		}
	}
	return names
}

func (m *model) pickerSummary() string {
	parts := make([]string, 0, len(m.picker.providers))
	for _, status := range m.picker.providers {
		label := "可用"
		if status.Status != "" && status.Status != "ok" {
			label = SafeText(status.Status)
		}
		parts = append(parts, status.Provider+" "+label)
		if status.Partial {
			parts = append(parts, status.Provider+" 结果可能不全")
		}
	}
	if m.picker.partial && m.picker.partialReason != "" {
		parts = append(parts, "partial："+SafeText(m.picker.partialReason))
	}
	if len(parts) == 0 {
		return "没有可用来源"
	}
	return "已加载：" + strings.Join(parts, "，")
}

func (p *pickerState) sourceMatches(provider string) bool {
	return p.source <= 0 || p.source >= len(p.sources) || p.sources[p.source] == provider
}

func (p *pickerState) sourceLabel() string {
	if p.source <= 0 || p.source >= len(p.sources) {
		return "全部"
	}
	return SafeText(p.sources[p.source])
}

func (m *model) refilterPicker() {
	needle := strings.ToLower(strings.TrimSpace(m.picker.input.Value()))
	visible := make([]int, 0, len(m.picker.entries))
	for i, entry := range m.picker.entries {
		if m.picker.sourceMatches(entry.Provider) && matchesNeedle(needle, entry.Title, entry.NativeID, entry.Provider) {
			visible = append(visible, i)
		}
	}
	m.picker.visible = visible
	if idx := m.pickerIndexOf(m.picker.selected); idx >= 0 {
		m.picker.cursor = idx
	} else {
		m.picker.cursor = clampInt(m.picker.cursor, 0, len(visible)-1)
		m.picker.selected = ""
		if len(visible) > 0 {
			m.picker.selected = m.picker.entries[visible[m.picker.cursor]].SourceRef
		}
	}
	m.ensurePickerVisible()
}

func (m *model) pickerIndexOf(sourceRef string) int {
	if sourceRef == "" {
		return -1
	}
	for i, index := range m.picker.visible {
		if m.picker.entries[index].SourceRef == sourceRef {
			return i
		}
	}
	return -1
}

func (m *model) currentPickerEntry() (uiprotocol.SourceItem, bool) {
	idx, ok := atVal(m.picker.visible, m.picker.cursor)
	if !ok {
		return uiprotocol.SourceItem{}, false
	}
	return m.picker.entries[idx], true
}

func (m *model) movePicker(delta int) {
	if len(m.picker.visible) == 0 {
		return
	}
	m.picker.cursor = clampInt(m.picker.cursor+delta, 0, len(m.picker.visible)-1)
	m.picker.selected = m.picker.entries[m.picker.visible[m.picker.cursor]].SourceRef
	m.ensurePickerVisible()
}

func (m *model) pickerListHeight() int {
	return max(m.listHeight()-2-len(m.picker.providers), 1)
}

func (m *model) ensurePickerVisible() {
	m.picker.offset = visibleOffset(m.picker.offset, m.picker.cursor, m.picker.cursor, m.pickerListHeight(), len(m.picker.visible))
}

func (m *model) openPicker() tea.Cmd {
	m.cancelDiag()
	m.diagGen++
	m.plan, m.mode = nil, modePicker
	m.picker.input.Focus()
	return tea.Batch(textinput.Blink, m.startCatalog(""))
}

func (m *model) handlePickerKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	key := msg.String()
	// 来源选择页始终有文本输入焦点：刷新只用 Ctrl+R，普通字母 r 与 q 都进入输入框。
	if m.picker.selector.active && key != "ctrl+c" {
		switch key {
		case "esc":
			m.closeSelector("已关闭搜索，草稿保留；重新输入有效前缀可再打开")
			return m, nil
		case "enter":
			return m.openSelectorSelection()
		case "up", "down":
			m.moveSelectorSelection(stepDir(key == "up"))
			return m, nil
		}
	}
	switch key {
	case "ctrl+c":
		return m, m.quit()
	case "ctrl+r":
		return m, m.startCatalog("")
	case "up", "down":
		m.movePicker(stepDir(key == "up"))
		return m, nil
	case "tab":
		if len(m.picker.sources) > 0 {
			m.picker.source = (m.picker.source + 1) % len(m.picker.sources)
		}
		m.picker.selected, m.picker.cursor = "", 0
		m.invalidateSelector()
		m.refilterPicker()
		m.status = "来源筛选：" + m.picker.sourceLabel()
		return m, nil
	case "enter":
		return m.openPickerSelection()
	case "esc":
		if m.snap != nil {
			m.mode = modeTimeline
			m.picker.input.Blur()
			m.status = "已返回时间线"
			return m, nil
		}
		if strings.TrimSpace(m.picker.input.Value()) != "" {
			m.picker.input.SetValue("")
			m.refilterPicker()
			m.status = "已清空筛选"
		}
		return m, nil
	}
	var cmd tea.Cmd
	m.picker.input, cmd = m.picker.input.Update(msg)
	m.refilterPicker()
	if goal, ok := ParseGoalCommand(m.picker.input.Value()); ok {
		if m.picker.selector.active {
			m.closeSelector(goal.Note())
		} else {
			m.status = goal.Note()
		}
		return m, cmd
	}
	if _, mentionCmd := m.syncSelector(); mentionCmd != nil {
		return m, tea.Batch(cmd, mentionCmd)
	}
	return m, cmd
}

func (m *model) openPickerSelection() (tea.Model, tea.Cmd) {
	if m.picker.loading {
		m.status = "列表仍在加载，请稍候"
		return m, nil
	}
	item, ok := m.currentPickerEntry()
	if !ok {
		m.status = "没有可打开的会话"
		return m, nil
	}
	if !item.Openable || strings.TrimSpace(item.SourceRef) == "" {
		m.status = item.Provider + " 只提供元数据，不能直接打开"
		return m, nil
	}
	m.picker.gen++
	m.picker.cancelLoad()
	m.picker.selected = item.SourceRef
	m.picker.input.Blur()
	m.mode = modeTimeline
	return m, m.startOpen(item.SourceRef)
}

func (m *model) pickerEntryLine(item uiprotocol.SourceItem, selected bool) string {
	title := firstNonEmpty(item.Title, item.Label)
	line := fmt.Sprintf("%s[%s] %s", selectMark(selected), SafeText(item.Provider), SafeText(title))
	if item.Label != "" && item.Label != title {
		line += "  " + SafeText(item.Label)
	}
	if !item.Openable {
		line += "  （仅元数据）"
	}
	return line
}

func (m *model) pickerView() string {
	height := m.listHeight()
	lines := padLines([]string{
		"会话选择器 · 来源 " + m.picker.sourceLabel() + " · " + SafeText(m.caps.WorkspaceLabel),
		m.picker.input.View(),
	}, m.width)
	if m.picker.selector.active {
		lines = append(lines, pad(m.selectorHeader(), m.width))
		lines = append(lines, padLines(m.selectorBodyLines(height-len(lines)-1), m.width)...)
		return fitLines(lines, height, m.width)
	}
	for _, status := range m.picker.providers {
		text := "  " + SafeText(status.Provider) + "：" + SafeText(status.Status)
		if status.Message != "" {
			text += "（" + SafeText(status.Message) + "）"
		}
		lines = append(lines, pad(text, m.width))
	}
	switch {
	case m.picker.loading:
		lines = append(lines, pad("正在加载…", m.width))
	case len(m.picker.visible) == 0:
		if m.picker.loaded {
			lines = append(lines, pad("没有匹配的会话。可按 Ctrl+R 刷新。", m.width))
		}
	default:
		rows := m.pickerListHeight()
		offset := clampInt(m.picker.offset, 0, max(len(m.picker.visible)-rows, 0))
		for i := offset; i < len(m.picker.visible) && len(lines) < height; i++ {
			item := m.picker.entries[m.picker.visible[i]]
			lines = append(lines, pad(m.pickerEntryLine(item, i == m.picker.cursor), m.width))
		}
	}
	return fitLines(lines, height, m.width)
}
