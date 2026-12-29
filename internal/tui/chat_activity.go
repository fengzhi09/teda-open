package tui

import (
	"fmt"
	"strings"

	"teda/internal/uiprotocol"
)

const (
	chatActivityMaxTargetCols = 22
	chatActivityMaxAgentCols  = 18
)

func cloneChatActivity(src *uiprotocol.ChatActivity) *uiprotocol.ChatActivity {
	if src == nil {
		return nil
	}
	cp := *src
	if src.SinceLastEventMS != nil {
		v := *src.SinceLastEventMS
		cp.SinceLastEventMS = &v
	}
	if src.LastAction != nil {
		act := *src.LastAction
		cp.LastAction = &act
	}
	return &cp
}

func (m *model) chatBoundAgentRef() string {
	if m.chat.agentRef != "" {
		return m.chat.agentRef
	}
	if agent, ok := m.chat.currentAgent(); ok {
		return agent.Ref
	}
	return ""
}

// chatActivityVisible 仅在后台处于 starting/responding 且提供了结构化活动快照、且未打开模态页时显示就地活动栏。
func (m *model) chatActivityVisible() bool {
	c := &m.chat
	if c.activity == nil {
		return false
	}
	if c.stage != "starting" && c.stage != "responding" {
		return false
	}
	return !c.help && c.approval == nil && c.goal.permModal == nil && !c.queue.open
}

// chatActivityLines 生成固定就地刷新的活动条（最多 2 行），位于正文下方、输入编辑框上方；
// 不追加转录条目、不截断正文、不压住编辑框，也不依赖匹配中文正文或伪造百分比。
func (m *model) chatActivityLines(width, avail int) []string {
	if !m.chatActivityVisible() {
		return m.chatGoalActivityLines(width, avail)
	}
	if avail <= 1 || width <= 0 {
		return nil
	}
	act := m.chat.activity
	cancelling := m.chat.cancelPendingNotice || act.Phase == uiprotocol.ChatActivityCancelling
	primary := chatActivityPrimary(act, cancelling)
	meta := chatActivityMeta(act, m.chatBoundAgentRef(), cancelling, width)
	if avail <= 3 {
		// 紧凑终端只留一行，把余下高度还给正文；放不下时优先保留耗时与 Esc 停止。
		return []string{chatActivityCompactLine(primary, meta, act, cancelling, width)}
	}
	return []string{clip(primary, width), clip(meta, width)}
}

func chatActivityCompactLine(primary, meta string, act *uiprotocol.ChatActivity, cancelling bool, width int) string {
	full := primary + " · " + meta
	if width <= 0 || lipWidth(full) <= width {
		return full
	}
	tail := "Esc 停止"
	if cancelling {
		tail = "等待确认"
	}
	tailLine := " · 已耗时 " + formatActivityDuration(act.ElapsedMS) + " · " + tail
	if short := primary + tailLine; lipWidth(short) <= width {
		return short
	}
	// 主行过长时裁主行而不是裁掉尾部的耗时与 Esc 停止。
	return clip(clip(primary, max(width-lipWidth(tailLine), 1))+tailLine, width)
}

// chatActivityDedupedStatus 在活动块真实显示（含耗时与 Esc 停止）、且底栏没有其他状态（队列摘要、
// 停止确认、输出块提示、错误）时，用不重复的实用提示替换底栏重复的活动状态；其余情况返回 false。
func (m *model) chatActivityDedupedStatus() (string, bool) {
	c := &m.chat
	act := c.activity
	if act == nil || c.cancelPendingNotice || act.Phase == uiprotocol.ChatActivityCancelling {
		return "", false
	}
	if c.notice != chatActivityStatusNotice(act, c.cancelPendingNotice) || !m.chatActivityVisible() {
		return "", false
	}
	lines := m.chatActivityLines(max(m.width-2, 10), m.chatActivityAvail())
	if len(lines) == 0 {
		return "", false
	}
	shown := strings.Join(lines, " ")
	if !strings.Contains(shown, "Esc 停止") || !strings.Contains(shown, formatActivityDuration(act.ElapsedMS)) {
		return "", false
	}
	return "回复中可继续编辑草稿；PgUp/PgDn 翻看对话记录，F3/F5 选块折叠。", true
}

func chatActivityStepPrefix(act *uiprotocol.ChatActivity, sep string) string {
	if act == nil || act.Step <= 0 {
		return ""
	}
	if act.MaxSteps > 0 {
		return fmt.Sprintf("步骤 %d/%d%s", act.Step, act.MaxSteps, sep)
	}
	return fmt.Sprintf("步骤 %d%s", act.Step, sep)
}

func chatActivityPrimary(act *uiprotocol.ChatActivity, cancelling bool) string {
	if act == nil {
		return ""
	}
	stepPrefix := chatActivityStepPrefix(act, "｜")
	phase := act.Phase
	if cancelling {
		phase = uiprotocol.ChatActivityCancelling
	}
	lastDone := chatActivityCompletedLabel(act.LastAction)
	switch phase {
	case uiprotocol.ChatActivityCancelling:
		if lastDone != "" {
			return "[停止中] " + stepPrefix + lastDone + "，已请求停止，等待确认（停止尚未确认）"
		}
		return "[停止中] " + stepPrefix + "已请求停止，等待基础 Agent 确认（停止尚未确认）"
	case uiprotocol.ChatActivityStarting:
		if act.AgentRef == uiprotocol.ChatAgentRefL3Model {
			return "[连接中] " + stepPrefix + "正在连接 L3 独立推理模型，等待首个响应"
		}
		return "[连接中] " + stepPrefix + "正在连接基础 Agent，等待首个响应"
	case uiprotocol.ChatActivityRunningTool:
		return "[工具中] " + stepPrefix + "工具执行：" + chatActivityToolLabel(act.ToolOp, act.ToolTarget)
	case uiprotocol.ChatActivityReceivingModel:
		if act.Step > 0 {
			if lastDone != "" {
				return "[回复中] " + stepPrefix + lastDone + "，正在接收模型下一步"
			}
			return "[回复中] " + stepPrefix + "正在接收模型下一步"
		}
		return "[回复中] 正在接收模型回复"
	case uiprotocol.ChatActivityWaitingModel:
		if act.Step > 0 {
			if lastDone != "" {
				return "[等待中] " + stepPrefix + lastDone + "，等待模型下一步（等待首个响应）"
			}
			return "[等待中] " + stepPrefix + "等待模型给出下一步（等待首个响应）"
		}
		return "[等待中] 等待模型响应（等待首个响应）"
	default:
		if lastDone != "" {
			return "[进行中] " + stepPrefix + lastDone
		}
		return "[进行中] " + stepPrefix + "正在处理"
	}
}

func chatActivityMeta(act *uiprotocol.ChatActivity, fallbackAgent string, cancelling bool, width int) string {
	if act == nil {
		return ""
	}
	agent := SafeText(firstNonEmpty(act.AgentName, act.AgentRef, fallbackAgent))
	if agent != "" && lipWidth(agent) > chatActivityMaxAgentCols {
		agent = clip(agent, chatActivityMaxAgentCols)
	}
	parts := make([]string, 0, 5)
	if agent != "" {
		if act.AgentRef == uiprotocol.ChatAgentRefL3Model {
			parts = append(parts, "L3 模型 "+agent)
		} else {
			parts = append(parts, "Agent "+agent)
		}
	}
	parts = append(parts, "已耗时 "+formatActivityDuration(act.ElapsedMS))
	if act.SinceLastEventMS != nil {
		parts = append(parts, "上次事件 "+formatActivityDuration(*act.SinceLastEventMS)+" 前")
	} else {
		parts = append(parts, "等待首个响应")
	}
	if act.Phase != uiprotocol.ChatActivityRunningTool {
		parts = append(parts, "已收 "+formatActivityBytes(act.ResponseBytes))
	}
	tail := "Esc 停止"
	if cancelling || act.Phase == uiprotocol.ChatActivityCancelling {
		tail = "等待确认"
	}
	joined := strings.Join(append(parts, tail), " · ")
	if width > 0 && lipWidth(joined) > width && len(parts) > 1 {
		// 窄屏下优先保留耗时、事件状态与停止提示，避免 Esc 停止被裁掉。
		compact := strings.Join(append(parts[1:], tail), " · ")
		if lipWidth(compact) <= width {
			return compact
		}
	}
	return joined
}

func chatActivityStatusNotice(act *uiprotocol.ChatActivity, cancelling bool) string {
	if act == nil {
		if cancelling {
			return "已发出停止请求，停止尚未确认，正在继续轮询…"
		}
		return "正在回复…"
	}
	dur := formatActivityDuration(act.ElapsedMS)
	if cancelling || act.Phase == uiprotocol.ChatActivityCancelling {
		return fmt.Sprintf("已发出停止请求，停止尚未确认，正在继续轮询…（已耗时 %s）", dur)
	}
	stepPrefix := chatActivityStepPrefix(act, "：")
	lastDone := chatActivityCompletedLabel(act.LastAction)
	switch act.Phase {
	case uiprotocol.ChatActivityStarting:
		return fmt.Sprintf("%s正在连接基础 Agent（等待首个响应，已耗时 %s，Esc 停止）", stepPrefix, dur)
	case uiprotocol.ChatActivityRunningTool:
		return fmt.Sprintf("%s工具执行中（%s，已耗时 %s，Esc 停止）", stepPrefix, chatActivityToolLabel(act.ToolOp, act.ToolTarget), dur)
	case uiprotocol.ChatActivityReceivingModel:
		bytesStr := formatActivityBytes(act.ResponseBytes)
		if act.Step > 0 {
			return fmt.Sprintf("%s正在接收模型下一步（已收 %s，已耗时 %s，Esc 停止）", stepPrefix, bytesStr, dur)
		}
		return fmt.Sprintf("正在接收模型回复（已收 %s，已耗时 %s，Esc 停止）", bytesStr, dur)
	case uiprotocol.ChatActivityWaitingModel:
		if act.Step > 0 {
			if lastDone != "" {
				return fmt.Sprintf("%s%s，等待模型下一步（已耗时 %s，Esc 停止）", stepPrefix, lastDone, dur)
			}
			return fmt.Sprintf("%s等待模型给出下一步（等待首个响应，已耗时 %s，Esc 停止）", stepPrefix, dur)
		}
		return fmt.Sprintf("等待模型首个响应（已耗时 %s，Esc 停止）", dur)
	default:
		return fmt.Sprintf("%s正在回复（已耗时 %s，Esc 停止）", stepPrefix, dur)
	}
}

func chatActivityShortTarget(target string) string {
	clean := SafeText(strings.TrimSpace(target))
	if clean == "" {
		return ""
	}
	if lipWidth(clean) > chatActivityMaxTargetCols {
		return clip(clean, chatActivityMaxTargetCols)
	}
	return clean
}

// chatActivityCompletedLabel 严格依据结构化动作枚举渲染最近一次已完成动作，绝不匹配中文转录文本。
func chatActivityCompletedLabel(a *uiprotocol.ChatActivityAction) string {
	if a == nil {
		return ""
	}
	target := chatActivityShortTarget(a.Target)
	switch a.Outcome {
	case uiprotocol.ChatActivityOutcomeInvalidOutput:
		return "上一步输出未通过协议校验"
	case uiprotocol.ChatActivityOutcomeRejected:
		suffix := ""
		if target != "" && target != "." {
			suffix = " " + target
		}
		switch a.Op {
		case uiprotocol.ChatActivityOpList:
			return "列出目录未通过校验" + suffix
		case uiprotocol.ChatActivityOpRead:
			return "读取文件未通过校验" + suffix
		case uiprotocol.ChatActivityOpWrite:
			return "写入文件未通过校验" + suffix
		default:
			return "上一步动作未通过校验"
		}
	case uiprotocol.ChatActivityOutcomeOK:
		switch a.Op {
		case uiprotocol.ChatActivityOpList:
			if target == "" || target == "." {
				return "已列出目录"
			}
			return "已列出目录 " + target
		case uiprotocol.ChatActivityOpRead:
			if target == "" {
				return "已读取文件"
			}
			return "已读取文件 " + target
		case uiprotocol.ChatActivityOpWrite:
			if target == "" {
				return "已写入并核对文件"
			}
			return "已写入并核对 " + target
		}
	}
	return ""
}

func chatActivityToolLabel(op, target string) string {
	clean := chatActivityShortTarget(target)
	switch op {
	case uiprotocol.ChatActivityOpList:
		if clean == "" || clean == "." {
			return "正在列出目录"
		}
		return "正在列出目录 " + clean
	case uiprotocol.ChatActivityOpRead:
		if clean == "" {
			return "正在读取文件"
		}
		return "正在读取文件 " + clean
	case uiprotocol.ChatActivityOpWrite:
		if clean == "" {
			return "正在写入并核对文件"
		}
		return "正在写入并核对 " + clean
	default:
		return "正在执行受限步骤"
	}
}

func formatActivityDuration(ms int64) string {
	if ms < 0 {
		ms = 0
	}
	if ms < 10_000 {
		tenths := ms / 100
		return fmt.Sprintf("%d.%ds", tenths/10, tenths%10)
	}
	sec := ms / 1000
	if sec < 60 {
		return fmt.Sprintf("%ds", sec)
	}
	return fmt.Sprintf("%dm%02ds", sec/60, sec%60)
}

func formatActivityBytes(n int) string {
	if n < 0 {
		n = 0
	}
	if n < 1024 {
		return fmt.Sprintf("%d B", n)
	}
	return fmt.Sprintf("%.1f KB", float64(n)/1024)
}
