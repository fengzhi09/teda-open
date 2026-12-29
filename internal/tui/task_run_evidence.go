package tui

import (
	"fmt"

	"teda/internal/uiprotocol"
)

func taskStopUnconfirmed(detail *uiprotocol.TaskDetailOut) bool {
	return detail != nil && detail.Failure != nil && detail.Failure.Kind == "stop_unconfirmed"
}

func taskRunEvidenceLines(detail *uiprotocol.TaskDetailOut, events []uiprotocol.TaskEventOut) []string {
	var lines []string
	if detail != nil {
		for _, run := range detail.Runs {
			lines = append(lines, fmt.Sprintf("运行 %s · 授权代次 %d", lineText(run.Run), run.GrantEpoch))
			if run.Dispatch == "" {
				lines = append(lines, "  委托未记录")
			} else {
				lines = append(lines, "  委托 "+lineText(run.Dispatch)+" · "+firstNonEmpty(lineText(run.DispatchStatus), "状态未记录"))
			}
			lines = append(lines,
				taskPromptRevisionLine("coding-plan", run.CodingPrompts.Plan),
				taskPromptRevisionLine("coding-execute", run.CodingPrompts.Execute))
		}
		if len(detail.Runs) == 0 {
			lines = append(lines, "未记录运行")
		}
		if recovery := detail.RecoveryContext; recovery != nil {
			lines = append(lines, taskRecoveryEvidenceLines(recovery)...)
		}
	}
	receipts := 0
	for _, event := range events {
		if event.Dispatch == nil && event.Tool == nil {
			continue
		}
		receipts++
		lines = append(lines, fmt.Sprintf("#%d · 运行 %s · 授权代次 %d", event.Seq, firstNonEmpty(lineText(event.Run), "未记录"), event.Epoch))
		if dispatch := event.Dispatch; dispatch != nil {
			lines = append(lines, "  委托 "+lineText(dispatch.ID)+" · "+firstNonEmpty(lineText(dispatch.Status), "状态未记录"))
		}
		if tool := event.Tool; tool != nil {
			lines = append(lines,
				"  工具回执 "+firstNonEmpty(lineText(tool.Status), "状态未记录")+" · 调用 "+firstNonEmpty(lineText(tool.Call), "未记录"),
				"  委托 "+firstNonEmpty(lineText(tool.Dispatch), "未记录"),
				"  会话 "+firstNonEmpty(lineText(tool.Session), "未记录"))
		}
	}
	if receipts == 0 {
		lines = append(lines, "当前事件页未记录委托或工具回执")
	}
	return lines
}

func taskPromptRevisionLine(role string, rev uiprotocol.TaskPromptRevisionOut) string {
	if rev.Version == "" && rev.SHA256 == "" {
		return "  " + role + " · 未记录角色指引"
	}
	return "  " + role + " · 修订 " + firstNonEmpty(lineText(rev.Version), "未记录") +
		" · SHA-256 " + firstNonEmpty(lineText(rev.SHA256), "未记录")
}

func (m *model) taskRunEvidenceView() string {
	height := m.listHeight()
	header := []string{lineText(m.taskDetailHeader()), "运行、角色指引与回执 · F7 收起 · PgUp/PgDn 滚动"}
	if archived := m.taskArchivedEventsLine(); archived != "" {
		header = append(header, archived)
	}
	body := m.taskRunEvidenceRows()
	pageSize := max(height-len(header), 1)
	offset := clampInt(m.tasks.runEvidenceScroll, 0, max(len(body)-pageSize, 0))
	return fitLines(padLines(append(header, body[offset:min(offset+pageSize, len(body))]...), m.width), height, m.width)
}

func (m *model) taskRunEvidenceRows() []string {
	var rows []string
	for _, line := range taskRunEvidenceLines(m.tasks.detail, m.tasks.events) {
		rows = append(rows, wrap(line, m.width)...)
	}
	return rows
}

func taskSteerAppliedPoint(point string) string {
	switch point {
	case "before_execute":
		return "执行前"
	case "after_execute_safe_point":
		return "执行结束后"
	case "paused_resume_checkpoint":
		return "从暂停检查点恢复时"
	case "coding_sop_safe_point":
		return "编程流程安全点"
	default:
		return firstNonEmpty(lineText(point), "未记录")
	}
}

func taskRecoveryEvidenceLines(recovery *uiprotocol.TaskRecoveryContextOut) []string {
	lines := []string{
		"恢复来源 · " + taskRecoveryStatus(recovery.Status),
		"  目标 " + lineText(recovery.GoalID) + " · 修订 " + firstNonEmpty(lineText(recovery.GoalRevision), "未记录"),
		fmt.Sprintf("  原运行 %s · 当前运行 %s · 授权代次 %d", lineText(recovery.SourceRun), lineText(recovery.Run), recovery.GrantEpoch),
	}
	if recovery.Dispatch != "" {
		lines = append(lines, "  委托 "+lineText(recovery.Dispatch))
	}
	for _, entry := range recovery.Entries {
		lines = append(lines, "  "+lineText(entry.Kind)+" · "+taskRecoveryStatus(entry.Status),
			"    来源 "+lineText(entry.Source)+" · 依据 "+lineText(entry.Reason))
		if entry.Revision != "" || entry.Ref != "" {
			lines = append(lines, "    修订 "+firstNonEmpty(lineText(entry.Revision), "未记录")+" · 引用 "+firstNonEmpty(lineText(entry.Ref), "未记录"))
		}
	}
	return lines
}

func taskRecoveryStatus(status string) string {
	switch status {
	case "pending":
		return "待组装"
	case "prepared":
		return "已组装"
	case "used":
		return "执行方已回执"
	case "unavailable":
		return "无法恢复"
	case "selected":
		return "已选入"
	case "missing":
		return "缺项"
	case "retained":
		return "已保留"
	case "reference_only":
		return "仅保留引用"
	default:
		return lineText(status)
	}
}
