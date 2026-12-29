package tui

import (
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"
)

// goalResourceToggle 表示“资源与能力建议”详情的本地展开/收起指令。
type goalResourceToggle string

const (
	goalResourceToggleNone   goalResourceToggle = ""
	goalResourceToggleExpand goalResourceToggle = "expand"
	goalResourceToggleFold   goalResourceToggle = "fold"
)

// parseGoalResourceToggle 只识别整句的展开/收起指令，绝不从否定、引用或长句中截取关键词。
func parseGoalResourceToggle(text string) goalResourceToggle {
	switch strings.TrimSpace(text) {
	case "展开资源建议", "查看资源建议", "查看全部资源建议", "展开资源与能力建议", "查看建议套件与资源", "展开能力详情", "查看能力详情":
		return goalResourceToggleExpand
	case "收起资源建议", "折叠资源建议", "收起资源与能力建议", "收起能力详情", "折叠能力详情":
		return goalResourceToggleFold
	default:
		return goalResourceToggleNone
	}
}

// consumeChatLocalCommand 仅在输入框当前内容与本次 Enter 消费的本地指令完全一致时清空输入，
// 避免已执行指令残留在输入框中与下一条输入拼接或被重复提交，同时绝不擦除无关草稿。
func (m *model) consumeChatLocalCommand(text string) {
	c := &m.chat
	if c.input.Value() != text {
		return
	}
	c.input.SetValue("")
	c.goal.clearDraftOrigin()
	c.action.clearDraftOrigin()
	m.closeChatMenu("")
}

// handleChatGoalResourceSubmit 处理主对话内资源建议详情的展开/收起。
// 纯本地视图切换：不写配置、不授权、不安装、不发送任何模型请求，也不改变待确认方案；
// 仅在 Enter 消费该本地指令时清空已执行命令，绝不误伤无关草稿。
func (m *model) handleChatGoalResourceSubmit(text string) (bool, tea.Cmd) {
	toggle := parseGoalResourceToggle(text)
	if toggle == goalResourceToggleNone {
		return false, nil
	}
	c := &m.chat
	g := &c.goal
	m.consumeChatLocalCommand(text)
	if g.plan == nil {
		c.notice = "当前还没有已核实的方案，暂无资源建议可查看；可按 Ctrl+R 重新核实。"
		return true, nil
	}
	switch toggle {
	case goalResourceToggleExpand:
		if !hasGoalPlanExpandableDetail(g.plan) {
			// 如实说明：后台本次没有返回可展开的具体候选或缺口，绝不伪造“已检索”。
			g.resourcesExpanded = false
			c.notice = "本次方案未返回可展开的套件、模型或资源候选详情；确认执行时后台会重新核实，不会自动安装或授权。"
			return true, nil
		}
		g.resourcesExpanded = true
		c.notice = "已展开能力与资源候选详情：来源、版本、适用范围、标签依据与缺项仅供参考，不会自动安装、授权或外发；回复“收起资源建议”或按 F9 折叠。"
	case goalResourceToggleFold:
		g.resourcesExpanded = false
		c.notice = "已收起能力与资源候选详情（方案与目标均保留）；回复“展开资源建议”或按 F9 可重新展开。"
	}
	return true, nil
}

// toggleChatGoalResources 由 F9 触发：在展开与折叠之间切换当前方案的资源与能力候选详情。
func (m *model) toggleChatGoalResources() {
	c := &m.chat
	g := &c.goal
	if g.plan == nil {
		c.notice = "当前还没有已核实的方案，暂无资源建议可查看；可按 Ctrl+R 重新核实。"
		return
	}
	if g.resourcesExpanded {
		g.resourcesExpanded = false
		c.notice = "已收起能力与资源候选详情（方案、目标与输入均保留）。"
		return
	}
	if !hasGoalPlanExpandableDetail(g.plan) {
		g.resourcesExpanded = false
		c.notice = fmt.Sprintf("本次方案未返回可展开的套件、模型或资源候选详情；确认执行时后台会重新核实，不会自动安装或授权。")
		return
	}
	g.resourcesExpanded = true
	c.notice = "已展开能力与资源候选详情；按 F9 折叠。不会自动安装、授权或外发私有上下文。"
}
