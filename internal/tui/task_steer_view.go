package tui

import (
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"

	"teda/internal/uiprotocol"
)

func humanizeSteerBlockedReason(raw string) string {
	s := strings.TrimSpace(SafeText(raw))
	if s == "" {
		return ""
	}
	lower := strings.ToLower(s)
	switch {
	case strings.Contains(lower, "at least one") && (strings.Contains(lower, "addition") || strings.Contains(lower, "profile")):
		return "请先输入补充要求，或选择一个与当前不同的兼容模型档位"
	case strings.Contains(lower, "replan_dispatch is only for coding_sop"):
		return "仅编程套件任务支持直接重规划派发；普通暂停任务请直接恢复继续"
	case strings.Contains(lower, "replan_dispatch requires paused"):
		return "立即重规划派发仅在任务已暂停时可用；运行中调整会在下一个安全点生效"
	case strings.Contains(lower, "cannot pass inline changes"):
		return "直接派发已有待生效调整时不可同时修改内容；请先切回编辑模式保存修改"
	case strings.Contains(lower, "already has pending steer"):
		return "当前任务已有待生效调整；请修改或撤回该待生效调整"
	case strings.Contains(lower, "another run is active"):
		return "后台仍有其他活跃运行，暂不可立即派发新运行"
	}
	// 去除任何内部协议字段名，避免向用户暴露内部协议标识。
	repl := strings.NewReplacer(
		"ui.tasks.steer.preview", "只读差异预览",
		"ui.tasks.steer.confirm", "确认运行中调整",
		"ui.tasks.steer.edit", "修改待生效调整",
		"ui.tasks.steer.cancel", "撤回待生效调整",
		"ui.tasks.steer.review", "冻结候选验收复核",
		"replan_dispatch", "重规划新运行派发",
		"safe_point", "安全点生效",
		"coding_sop", "编程套件",
		"preview_digest", "预览校验",
		"review_digest", "复核校验",
		"permission_ref", "复核权限号",
		"config_revision", "配置版本",
		"steer_id", "调整编号",
		"profile_ref", "模型档位",
		"pending_review", "待人工复核",
	)
	return repl.Replace(s)
}

func taskSteerPriorityLabel(p string) string {
	switch strings.TrimSpace(p) {
	case uiprotocol.TaskSteerPriorityReconcile:
		return "停止结果待核对（需先核对原任务）"
	case uiprotocol.TaskSteerPriorityStopPending:
		return "正在停止当前任务（停止优先）"
	case uiprotocol.TaskSteerPriorityPausePending:
		return "正在暂停当前任务（暂停优先）"
	default:
		return ""
	}
}

func taskSteerTimingLabel(timing string) string {
	switch strings.TrimSpace(timing) {
	case uiprotocol.TaskSteerTimingNextSafePoint:
		return "下一个安全点生效（不中断当前步骤）"
	case uiprotocol.TaskSteerTimingOnResume:
		return "任务恢复继续时生效"
	case uiprotocol.TaskSteerTimingImmediate:
		return "确认后立即作为新运行重规划派发（非检查点恢复）"
	case uiprotocol.TaskSteerTimingBlocked:
		return "当前阶段暂不可生效"
	default:
		return "按后台安全点生效"
	}
}

func taskSteerDispatchLabel(kind string, treatedAsResume bool) string {
	switch strings.TrimSpace(kind) {
	case uiprotocol.TaskSteerDispatchContinueFromCheckpoint:
		return "从保留检查点继续新运行"
	case uiprotocol.TaskSteerDispatchSafePointHandoff:
		return "安全点冻结检查点后交接给新运行"
	case uiprotocol.TaskSteerDispatchReplanNewRun:
		return "作为新运行重新规划（不是从检查点恢复）"
	default:
		if treatedAsResume {
			return "从保留检查点继续"
		}
		return "新建运行推进"
	}
}

func taskSteerReplanNodeLabel(node string) string {
	switch strings.TrimSpace(node) {
	case "plan":
		return "重新规划"
	case "approve":
		return "重新审批"
	case "implement":
		return "实施改动"
	case "freeze":
		return "冻结补丁"
	case "verify":
		return "独立验收"
	default:
		return SafeText(node)
	}
}

func taskSteerWriteKindLabel(kind taskSteerWriteKind, applyMode string) string {
	switch kind {
	case steerWriteEdit:
		return "修改待生效调整"
	case steerWriteCancel:
		return "撤回待生效调整"
	default:
		if applyMode == uiprotocol.TaskSteerApplyReplanDispatch {
			return "重规划新运行派发"
		}
		return "运行中调整"
	}
}

func steerProfileDisplayName(p uiprotocol.TaskSteerProfileSummary) string {
	seen := map[string]bool{}
	parts := make([]string, 0, 4)
	for _, raw := range []string{p.ProfileLabel, p.Agent, p.Model, p.ModelRef} {
		for _, seg := range strings.Split(SafeText(raw), "·") {
			if s := lineText(seg); s != "" && !seen[s] {
				seen[s] = true
				parts = append(parts, s)
			}
		}
	}
	if len(parts) == 0 {
		return firstNonEmpty(lineText(p.ProfileRef), "当前默认档位")
	}
	return strings.Join(parts, " · ")
}

func steerProfileNetworkText(p uiprotocol.TaskSteerProfileSummary) string {
	if !p.Network {
		return "无外网"
	}
	if dest := lineText(p.Destination); dest != "" {
		return "外发 " + dest
	}
	if mode := lineText(p.NetworkMode); mode != "" {
		return "网络 " + mode
	}
	return "允许外网"
}

func (m *model) taskSteerHeader() string {
	s := &m.steer
	stepTitle := "编辑与预览"
	switch s.step {
	case taskSteerStepConfirm:
		stepTitle = "确认生效"
	case taskSteerStepCancelConfirm:
		stepTitle = "确认撤回"
	case taskSteerStepUncertain:
		stepTitle = "结果待核对"
	}
	parts := []string{"TEDA 运行中调整", stepTitle}
	if s.binding.taskID != "" {
		parts = append(parts, goalDisplayID(s.binding.taskID))
	}
	if s.binding.stage != "" {
		parts = append(parts, goalTaskStageLabel(s.binding.stage))
	}
	if s.binding.revision > 0 {
		parts = append(parts, fmt.Sprintf("r%d", s.binding.revision))
	}
	return strings.Join(parts, " · ")
}

func (m *model) taskSteerFooter() string {
	s := &m.steer
	switch s.step {
	case taskSteerStepConfirm:
		if s.submitting {
			return "正在提交调整…  Esc 仅停止本机等待（不代表已撤销）  Ctrl+C 退出"
		}
		return "Y 确认提交  N / Esc 返回修改  ↑↓/PgUp/PgDn 滚动详情  Ctrl+C 退出"
	case taskSteerStepCancelConfirm:
		if s.submitting {
			return "正在撤回待生效调整…  Esc 仅停止本机等待  Ctrl+C 退出"
		}
		return "Y 确认撤回  N / Esc 返回  Ctrl+C 退出"
	case taskSteerStepUncertain:
		return "Ctrl+R 只读核对原任务（不重发）  ↑↓/PgUp/PgDn 滚动  Esc 暂收起  Ctrl+C 退出"
	default:
		if s.assertions.editing {
			return "Tab/↑↓ 切项  ←/→ 切类型  Enter 保存断言  Esc 取消编辑  Ctrl+C 退出"
		}
		parts := []string{"Tab 切字段", "Ctrl+A 断言", "Enter 预览/确认", "Ctrl+R 刷新"}
		if s.preview != nil && s.preview.CurrentPending != nil && s.preview.CanCancel {
			parts = append(parts, "Ctrl+X 撤回待生效")
		}
		if m.canToggleSteerApplyMode() {
			parts = append(parts, "Ctrl+D 切重规划派发")
		}
		if s.binding.origin == taskSteerOriginChat && s.binding.chatQueueCandidate {
			parts = append(parts, "Ctrl+Q 改发顾问(下轮咨询)")
		}
		parts = append(parts, "Esc 返回留稿")
		return strings.Join(parts, "  ")
	}
}

func (m *model) taskSteerStatus() string {
	s := &m.steer
	if s.notice != "" {
		return SafeText(s.notice)
	}
	if s.previewLoading {
		return "正在获取只读差异预览与可选模型档位…"
	}
	if s.previewErr != "" {
		return "预览失败：" + SafeText(s.previewErr)
	}
	return "运行中调整先只读预览差异、生效点与参考费用影响，确认后才生效。"
}

// taskSteerCursor 在编辑步且焦点位于补充要求输入框时返回终端光标位置。
func (m *model) taskSteerCursor() *tea.Cursor {
	s := &m.steer
	if !s.open || s.step != taskSteerStepEdit || s.focus != steerFocusAddition || !s.addition.Focused() {
		return nil
	}
	cur := s.addition.Cursor()
	if cur == nil {
		return nil
	}
	// 输入框位于正文区第 3 行（header 1 行 + 标题行 + 任务身份行 + “补充要求”标签行）。
	cur.Position.X += 2
	cur.Position.Y += 4
	return cur
}

// renderTaskSteerView 渲染可滚动的运行中补充要求与调整模型覆盖视图。
func (m *model) renderTaskSteerView(width, height int) string {
	width = max(width, 24)
	height = max(height, 6)
	innerW := max(width-2, 12)
	s := &m.steer

	// 顶部固定区（编辑步显示补充要求输入框，保证随时可见且不被滚出视口）。
	var topLines []string
	if s.step == taskSteerStepEdit {
		s.addition.Resize(max(innerW-2, 8), 3)
		topLines = append(topLines, clip(m.taskSteerContextSummary(), innerW))
		if s.binding.origin == taskSteerOriginChat && s.binding.chatQueueCandidate {
			topLines = append(topLines, clip("分流提示：本界面用于【干预当前运行目标】；若仅想作下轮咨询按 Ctrl+Q 交顾问（不改目标）。", innerW))
		}
		addMark := selectMark(s.focus == steerFocusAddition)
		addLabel := addMark + "补充要求（回车先预览，确认后生效；留空则仅调整模型）："
		if s.editPending {
			addLabel = addMark + "修改待生效补充要求（留空保留仅模型调整，或 Ctrl+X 撤回待生效）："
		}
		topLines = append(topLines, clip(addLabel, innerW))
		for _, il := range strings.Split(strings.TrimSuffix(s.addition.View(), "\n"), "\n") {
			topLines = append(topLines, clip("  "+il, innerW))
		}
	}

	var bodyLines []string
	switch s.step {
	case taskSteerStepConfirm:
		bodyLines = m.taskSteerConfirmLines(innerW)
	case taskSteerStepCancelConfirm:
		bodyLines = m.taskSteerCancelConfirmLines(innerW)
	case taskSteerStepUncertain:
		bodyLines = m.taskSteerUncertainLines(innerW)
	default:
		bodyLines = m.taskSteerEditBodyLines(innerW)
	}

	availBody := max(height-len(topLines), 1)
	maxScroll := max(len(bodyLines)-availBody, 0)
	s.scroll = clampInt(s.scroll, 0, maxScroll)

	out := make([]string, 0, height)
	for _, tl := range topLines {
		out = append(out, pad(" "+tl, width))
	}
	for i := s.scroll; i < len(bodyLines) && len(out) < height; i++ {
		out = append(out, pad(" "+bodyLines[i], width))
	}
	return fitLines(out, height, width)
}

func (m *model) taskSteerContextSummary() string {
	b := m.steer.binding
	parts := []string{"关联任务 " + firstNonEmpty(goalDisplayID(b.taskID), "未知")}
	if b.goalID != "" {
		parts = append(parts, "目标 "+goalDisplayID(b.goalID))
	}
	if b.runID != "" {
		parts = append(parts, "运行 "+goalDisplayID(b.runID))
	}
	if b.stage != "" {
		parts = append(parts, "阶段 "+goalTaskStageLabel(b.stage))
	}
	if b.revision > 0 {
		parts = append(parts, fmt.Sprintf("修订 r%d", b.revision))
	}
	if b.instanceID != "" {
		parts = append(parts, "实例 "+goalDisplayID(b.instanceID))
	}
	return strings.Join(parts, " · ")
}

func (m *model) taskSteerEditBodyLines(width int) []string {
	s := &m.steer
	var lines []string
	add := func(text string) {
		if strings.TrimSpace(text) == "" {
			return
		}
		lines = append(lines, wrap(SafeText(text), width)...)
	}

	if s.writeErr != "" {
		add("上次提交未生效：" + s.writeErr)
	}
	if s.inlineAssertErr != "" {
		add("【断言解析提示】" + s.inlineAssertErr)
	}
	if s.assertions.editing {
		lines = append(lines, s.assertions.RenderEditorLines(width)...)
	} else {
		header := fmt.Sprintf("声明式验收断言（可选，已选 %d 条；Ctrl+A/a 新增 · e 修改 · d 删除 · c 清空）：", len(s.assertions.items))
		emptyHint := "（未附声明式断言：可留空保留现有流程；补充新要求若暂缺断言，旧机验通过后将进入待人工复核）"
		lines = append(lines, s.assertions.RenderListLines(width, s.focus == steerFocusAssertions, header, emptyHint)...)
	}
	if s.previewLoading {
		add("正在读取后台只读差异预览、补充验收标准、可选模型档位与预算影响…")
	}
	if s.previewErr != "" {
		add("预览错误：" + s.previewErr)
	}
	pv := s.preview
	if pv == nil {
		if !s.previewLoading {
			add("尚未加载预览；按 Ctrl+R 重新获取，或按 Esc 返回原界面（原输入已保留）。")
		}
		return lines
	}

	if pv.PriorityAction != "" {
		add("【受控优先】" + taskSteerPriorityLabel(pv.PriorityAction) + "；当前仅可只读查看，禁止新增、修改或撤回调整。")
	} else if pv.BlockedReason != "" {
		add("【提示】" + humanizeSteerBlockedReason(pv.BlockedReason))
	}

	// 1. 可选模型与执行档位（只列后台已登记项，含兼容性与不可用原因）
	profMark := selectMark(s.focus == steerFocusProfile)
	add(profMark + "模型与执行档位（↑↓ 选择后台已登记档位，不猜测未登记模型）：")
	if len(pv.AvailableProfiles) == 0 {
		add("    （后台未返回其他可选档位，继续沿用当前档位）")
	} else {
		for i, opt := range pv.AvailableProfiles {
			cursor := "  "
			if i == s.profileIdx {
				cursor = "▸ "
			}
			tag := "[可选]"
			switch {
			case opt.Current:
				tag = "[当前]"
			case !opt.Available:
				tag = "[不可用：" + firstNonEmpty(opt.UnavailableReason, "未就绪") + "]"
			case !opt.Compatible:
				tag = "[不兼容：" + firstNonEmpty(opt.IncompatibleReason, "边界不兼容") + "]"
			}
			add(fmt.Sprintf("  %s%s %s（%s）", cursor, tag, steerProfileDisplayName(opt.TaskSteerProfileSummary), steerProfileNetworkText(opt.TaskSteerProfileSummary)))
		}
	}

	// 2. 暂停态可选生效方式（区分检查点恢复 vs 新运行重规划派发）
	if m.canToggleSteerApplyMode() {
		modeMark := selectMark(s.focus == steerFocusApplyMode)
		modeLabel := "恢复时生效（等待继续当前任务时应用）"
		if s.applyMode == uiprotocol.TaskSteerApplyReplanDispatch {
			modeLabel = "确认后立即重规划派发（作为新运行，重新走规划/审批/验收，不是检查点恢复）"
		}
		add(modeMark + "暂停态生效方式（空格/↑↓ 或 Ctrl+D 切换）：" + modeLabel)
	}

	// 3. 已有待生效调整（可修改或撤回）
	if pv.CurrentPending != nil {
		p := pv.CurrentPending
		add(fmt.Sprintf("── 当前待生效调整（编号 %s · 已改 %d 次 · 可修改或 Ctrl+X 撤回）──",
			goalDisplayID(p.SteerID), p.EditCount))
		if p.Diff.Goal.Changed {
			add("  待生效补充：" + p.Diff.Goal.Addition)
		}
		if p.Diff.Profile.Changed {
			add("  待生效模型：" + steerProfileDisplayName(p.Diff.Profile.Before) + " → " + steerProfileDisplayName(p.Diff.Profile.After))
		}
		for _, al := range formatSteerAcceptanceLines(p.Diff.Acceptance, p.Diff.Goal.Changed, max(width-2, 12)) {
			lines = append(lines, "  "+al)
		}
		add("  原定生效点：" + taskSteerTimingLabel(p.EffectiveTiming))
	}

	if s.previewDirty {
		add("（补充要求已编辑，按 Enter 或 Tab 刷新最新差异预览后再进入确认）")
	}

	// 4. 结构化差异、生效点、影响与预算预览
	lines = append(lines, formatTaskSteerPreviewDetails(pv, width, m.steerBudgetEntryAvailable(pv))...)

	if pv.LastApplied != nil {
		la := pv.LastApplied
		add(fmt.Sprintf("最近已生效调整：%s（生效于修订 r%d）", goalDisplayID(la.SteerID), la.AppliedRevision))
	}
	return lines
}

func (m *model) taskSteerConfirmLines(width int) []string {
	s := &m.steer
	var lines []string
	add := func(text string) {
		if strings.TrimSpace(text) == "" {
			return
		}
		lines = append(lines, wrap(SafeText(text), width)...)
	}

	title := "── 确认提交运行中调整（按 Y 确认，按 N/Esc 返回修改）──"
	if s.pendingCmd != nil {
		switch s.pendingCmd.kind {
		case steerWriteEdit:
			title = "── 确认修改待生效调整（按 Y 确认，按 N/Esc 返回）──"
		case steerWriteConfirm:
			if s.preview != nil && s.preview.Timing.StagedForReplanDispatch {
				title = "── 确认仅暂存待生效调整（不会自动生效；按 Y 确认，N/Esc 返回）──"
			} else if s.pendingCmd.applyMode == uiprotocol.TaskSteerApplyReplanDispatch {
				title = "── 确认重规划新运行派发（非检查点恢复；按 Y 确认，N/Esc 返回）──"
			}
		}
	}
	if s.submitting {
		title = "── 正在提交调整，等待后台回执（Esc 仅停止本机等待，不代表已撤销）──"
	}
	add(title)
	add(m.taskSteerContextSummary())
	if s.pendingCmd != nil {
		add("核对号：" + goalDisplayID(s.pendingCmd.commandID))
	}
	if s.preview != nil {
		lines = append(lines, formatTaskSteerPreviewDetails(s.preview, width, m.steerBudgetEntryAvailable(s.preview))...)
	}
	if !s.submitting {
		switch {
		case s.preview != nil && (strings.TrimSpace(s.preview.BlockedReason) != "" || s.preview.PriorityAction != ""):
			add("当前不可提交：" + humanizeSteerBlockedReason(firstNonEmpty(s.preview.BlockedReason, taskSteerPriorityLabel(s.preview.PriorityAction), "状态不允许")) +
				"；请按 N 或 Esc 返回修改，不要重复提交。")
		case s.preview != nil && !s.preview.CanApply:
			add("当前不可提交：后台未允许本次确认；请按 N 或 Esc 返回修改，不要重复提交。")
		case s.preview != nil && s.preview.Timing.StagedForReplanDispatch:
			add("操作：按 Y 明确确认仅暂存（不会自动恢复或派发），按 N 或 Esc 返回编辑页（回车、空格与粘贴均不会自动确认）。")
		default:
			add("操作：按 Y 明确确认并生效，按 N 或 Esc 返回编辑页（回车、空格与粘贴均不会自动确认）。")
		}
	}
	return lines
}

func (m *model) taskSteerCancelConfirmLines(width int) []string {
	s := &m.steer
	var lines []string
	add := func(text string) {
		if strings.TrimSpace(text) == "" {
			return
		}
		lines = append(lines, wrap(SafeText(text), width)...)
	}

	title := "── 确认撤回待生效调整（按 Y 确认撤回，N/Esc 返回）──"
	if s.submitting {
		title = "── 正在提交撤回请求，等待后台回执（Esc 仅停止本机等待）──"
	}
	add(title)
	add(m.taskSteerContextSummary())
	if s.preview != nil && s.preview.CurrentPending != nil {
		p := s.preview.CurrentPending
		add(fmt.Sprintf("待撤回调整：%s（已修改 %d 次）", goalDisplayID(p.SteerID), p.EditCount))
		if p.Diff.Goal.Changed {
			add("原待生效补充：" + p.Diff.Goal.Addition)
		}
		if p.Diff.Profile.Changed {
			add("原待生效模型：" + steerProfileDisplayName(p.Diff.Profile.Before) + " → " + steerProfileDisplayName(p.Diff.Profile.After))
		}
		lines = append(lines, formatSteerAcceptanceLines(p.Diff.Acceptance, p.Diff.Goal.Changed, width)...)
		add("说明：仅撤回尚未生效的排队调整，不中断当前运行，不影响已生效变更与已花费用量。")
	}
	if !s.submitting {
		add("操作：按 Y 确认撤回，按 N 或 Esc 取消返回（回车与粘贴不会自动确认）。")
	}
	return lines
}

func (m *model) taskSteerUncertainLines(width int) []string {
	s := &m.steer
	var lines []string
	add := func(text string) {
		if strings.TrimSpace(text) == "" {
			return
		}
		lines = append(lines, wrap(SafeText(text), width)...)
	}

	add("── 运行中调整结果待核对（绝不自动重发或重复派发）──")
	add(m.taskSteerContextSummary())
	if s.pendingCmd != nil {
		add(fmt.Sprintf("上次操作：%s · 核对号 %s · 基线修订 r%d",
			taskSteerWriteKindLabel(s.pendingCmd.kind, s.pendingCmd.applyMode),
			goalDisplayID(s.pendingCmd.commandID), s.pendingCmd.expectedRevision))
	}
	if s.waitStopped {
		add("状态：已停止本机等待；后台可能已接收并处理该请求，不能当作已取消。")
	}
	if s.writeErr != "" {
		add("原因：" + s.writeErr)
	}
	if s.reconciling {
		add("正在只读查询原任务最新状态以核对是否已生效…")
	} else {
		add("下一步：按 Ctrl+R 只读核对原任务最新状态；核对前不会重复提交或重派。按 Esc 暂收起并保留原输入。")
	}
	return lines
}

// formatTaskSteerPreviewDetails 精确展示结构化差异、边界不变声明、生效点、状态影响与预算参考影响，不暴露内部协议名。
// budgetEntry 表示当前任务已有可打开的预算提醒（Ctrl+B），用于给出真实可用的预算入口。
func formatTaskSteerPreviewDetails(pv *uiprotocol.TasksSteerPreviewOut, width int, budgetEntry bool) []string {
	if pv == nil {
		return nil
	}
	var lines []string
	add := func(text string) {
		if strings.TrimSpace(text) == "" {
			return
		}
		lines = append(lines, wrap(SafeText(text), width)...)
	}

	// 变更差异
	add("── 变更差异 ──")
	gd := pv.Diff.Goal
	if gd.Changed {
		add("原目标：" + firstNonEmpty(gd.BeforeGoal, "（空）"))
		add("本次补充：" + gd.Addition)
		add("补充后目标：" + gd.AfterGoal)
		if gd.MaxGoalBytes > 0 {
			add(fmt.Sprintf("目标长度：%d → %d 字节（上限 %d 字节）", gd.BeforeBytes, gd.AfterBytes, gd.MaxGoalBytes))
		}
	} else {
		add("目标文本：无变化（保持原目标）")
	}

	pd := pv.Diff.Profile
	if pd.Changed {
		add(fmt.Sprintf("模型与档位：%s（%s） → %s（%s）",
			steerProfileDisplayName(pd.Before), steerProfileNetworkText(pd.Before),
			steerProfileDisplayName(pd.After), steerProfileNetworkText(pd.After)))
	} else {
		add(fmt.Sprintf("模型与档位：保持当前 %s（%s）",
			steerProfileDisplayName(pd.Before), steerProfileNetworkText(pd.Before)))
	}

	var bounds []string
	if pv.Diff.ScopeUnchanged {
		ws := firstNonEmpty(pv.Diff.WorkspaceRef, "当前授权工程")
		bounds = append(bounds, "工作范围不变（"+ws+"）")
	}
	if pv.Diff.VerifierUnchanged {
		ver := firstNonEmpty(pv.Diff.VerifierRef, "当前独立验收器")
		bounds = append(bounds, "验收器不变（"+ver+"）")
	}
	if len(pv.Diff.AllowedPaths) > 0 {
		bounds = append(bounds, "允许路径："+strings.Join(pv.Diff.AllowedPaths, "、"))
	}
	if len(bounds) > 0 {
		add("不变边界：" + strings.Join(bounds, " · "))
	}

	// 补充验收标准（与确认/编辑/撤回信息保持一致）
	add("── 补充验收标准 ──")
	lines = append(lines, formatSteerAcceptanceLines(pv.Diff.Acceptance, pv.Diff.Goal.Changed, width)...)

	// 生效点与影响
	t := pv.Timing
	add("── 生效点与影响 ──")
	add("生效时机：" + taskSteerTimingLabel(t.EffectiveTiming))
	if t.SafePointSummary != "" {
		add("生效说明：" + t.SafePointSummary)
	}
	add("派发方式：" + taskSteerDispatchLabel(t.DispatchKind, t.TreatedAsResume))

	var impacts []string
	if t.RequiresReplan {
		if len(t.ReplanNodes) > 0 {
			nodes := make([]string, 0, len(t.ReplanNodes))
			for _, n := range t.ReplanNodes {
				nodes = append(nodes, taskSteerReplanNodeLabel(n))
			}
			impacts = append(impacts, "需重新规划（重走："+strings.Join(nodes, "→")+"）")
		} else {
			impacts = append(impacts, "需重新规划")
		}
	}
	if t.InvalidatesOldPlan {
		impacts = append(impacts, "旧计划将失效")
	}
	if t.InvalidatesOldApprovals || t.RequiresReapproval {
		impacts = append(impacts, "旧审批将失效并需重新审批")
	}
	if t.InvalidatesStaleContext {
		impacts = append(impacts, "过期上下文将清理")
	}
	if t.RequiresFinalVerify {
		impacts = append(impacts, "最终仍须独立验收")
	}
	if len(impacts) > 0 {
		add("变更影响：" + strings.Join(impacts, "；"))
	}

	var preserves []string
	if t.PreservesCheckpoint {
		preserves = append(preserves, "保留检查点")
	} else {
		preserves = append(preserves, "不沿用旧检查点恢复")
	}
	if t.PreservesPriorEvidence {
		preserves = append(preserves, "保留已有交付与验收证据")
	}
	if t.PreservesSpentUsage {
		preserves = append(preserves, "保留已花费用量记录")
	}
	if len(preserves) > 0 {
		add("保留策略：" + strings.Join(preserves, "；"))
	}

	// 暂存还是立即重规划：严格按后端 effective/staged 与 next_actions 说明，避免把“已确认”当成“已生效”。
	if t.StagedForReplanDispatch {
		add("生效方式：确认后仅暂存待生效调整，不会自动恢复或派发；需随后重规划派发为新运行（非检查点恢复），或修改/取消。")
		if t.FollowUpSummary != "" {
			add("后续说明：" + t.FollowUpSummary)
		}
	} else if strings.TrimSpace(t.ApplyMode) == uiprotocol.TaskSteerApplyReplanDispatch {
		add("生效方式：确认后立即作为新运行重规划派发（非检查点恢复）。")
	}
	if pv.CanDispatchAfterConfirm {
		add("确认后可继续：以重规划派发（新运行）生效。")
	}
	if next := taskSteerNextActionLabels(pv.NextActions); next != "" {
		add("后续动作：" + next)
	}

	// 预算与参考费用影响
	ci := pv.CostImpact
	add("── 预算与参考费用影响 ──")
	add("费用口径：仅作参考估算，非真实账单，不自动扣费。")
	var modelInfo []string
	if ci.CurrentModel != "" {
		modelInfo = append(modelInfo, "当前模型 "+ci.CurrentModel)
	}
	if ci.TargetModel != "" && ci.TargetModel != ci.CurrentModel {
		modelInfo = append(modelInfo, "目标模型 "+ci.TargetModel)
	}
	if ci.PricingModel != "" {
		label := "计价参照 " + ci.PricingModel
		if ci.PricingModelMismatch {
			label += "（与实际模型不同）"
		}
		modelInfo = append(modelInfo, label)
	}
	if len(modelInfo) > 0 {
		add("模型参考：" + strings.Join(modelInfo, " · "))
	}
	if ci.Pricing != nil {
		if ci.Pricing.Known && strings.TrimSpace(ci.Pricing.Currency) != "" {
			add(fmt.Sprintf("参考单价：每百万 Token 输入 %s / 输出 %s %s",
				formatBudgetAmount(ci.Pricing.InputRate),
				formatBudgetAmount(ci.Pricing.OutputRate),
				strings.TrimSpace(ci.Pricing.Currency)))
		} else {
			add("参考单价：未知（不按零估算）")
		}
	}
	if ci.Budget == nil {
		if spent := formatTaskBudgetCurrencies(ci.SpentByCurrency); spent != "" {
			add("已记录参考花费（按币种，不换汇）：" + spent)
		}
	}
	if len(ci.UnknownReasons) > 0 {
		add("价格/用量未知说明：" + strings.Join(ci.UnknownReasons, "；"))
	}
	if ci.BudgetPolicyEnabled && ci.Budget == nil {
		add("预算策略：任务预算门禁保持生效。")
	}
	for _, note := range ci.Notes {
		if strings.TrimSpace(note) != "" {
			add("提示：" + note)
		}
	}
	lines = append(lines, formatTaskSteerBudgetLines(ci.Budget, width, budgetEntry)...)

	return lines
}

// goalSteerInlineLines 为原对话进度卡片生成紧凑的待生效/已生效/阻塞调整行（无调整数据时返回空，保持默认卡片高度紧凑）。
func goalSteerInlineLines(t *uiprotocol.TaskDetailOut) []string {
	if t == nil || t.Steer == nil {
		return nil
	}
	st := t.Steer
	var lines []string
	if st.Pending != nil {
		p := st.Pending
		var parts []string
		if p.Diff.Goal.Changed {
			parts = append(parts, "补充「"+clip(lineText(p.Diff.Goal.Addition), 28)+"」")
		}
		if p.Diff.Profile.Changed {
			parts = append(parts, "切模型 "+steerProfileDisplayName(p.Diff.Profile.After))
		}
		if p.Diff.Acceptance.AssertionCount > 0 || len(p.Diff.Acceptance.Assertions) > 0 {
			n := p.Diff.Acceptance.AssertionCount
			if n == 0 {
				n = len(p.Diff.Acceptance.Assertions)
			}
			parts = append(parts, fmt.Sprintf("断言 %d 条", n))
		} else if p.Diff.Acceptance.Status == uiprotocol.TaskSteerAcceptancePendingVerification {
			parts = append(parts, "无断言·待核验")
		}
		summary := strings.Join(parts, " + ")
		if summary == "" {
			summary = "编号 " + goalDisplayID(p.SteerID)
		}
		actionHint := "Ctrl+T 修改/撤回"
		if st.CanDispatch {
			actionHint += "或重规划派发"
		}
		timing := taskSteerTimingLabel(p.EffectiveTiming)
		if p.StagedForReplanDispatch {
			timing = "等待显式重规划派发"
		}
		lines = append(lines, fmt.Sprintf("待生效调整（已排队）：%s（%s · %s）", summary, timing, actionHint))
	}
	if la := st.LastApplied; la != nil {
		parts := []string{goalDisplayID(la.SteerID)}
		if la.Diff.Goal.Changed {
			parts = append(parts, "已补充要求")
		}
		if la.Diff.Profile.Changed {
			parts = append(parts, "已切模型 "+steerProfileDisplayName(la.Diff.Profile.After))
		}
		if len(st.PriorEvidence) > 0 {
			parts = append(parts, fmt.Sprintf("保留证据 %d 条", len(st.PriorEvidence)))
		}
		lines = append(lines, fmt.Sprintf("已生效调整：%s · 已采纳于 %s · r%d",
			strings.Join(parts, " · "), firstNonEmpty(lineText(la.AppliedRun), "未记录运行"), la.AppliedRevision))
		point := "实际生效点：" + taskSteerAppliedPoint(la.SafePoint)
		if at := lineText(la.AppliedAt); at != "" {
			point += " · " + at
		}
		lines = append(lines, point)
	}
	if st.Acceptance != nil {
		acc := st.Acceptance
		if acc.Review != nil {
			rev := acc.Review
			if strings.TrimSpace(t.Stage) == taskStagePendingReview || rev.Status == uiprotocol.TaskSteerReviewStatusPending {
				parts := []string{fmt.Sprintf("待核实 %d 项", len(rev.UnverifiedItems))}
				if rev.GoalRevision != "" {
					parts = append(parts, "目标修订 "+rev.GoalRevision)
				}
				if rev.PatchDigest != "" {
					parts = append(parts, "补丁 "+goalDisplayID(rev.PatchDigest))
				}
				if rev.Expired || rev.Status == uiprotocol.TaskSteerReviewStatusExpired {
					parts = append(parts, "审批已过期·可补断言复验或驳回")
				} else if !rev.MachinePassed {
					parts = append(parts, "机器检查未通过·禁止人工转绿")
				} else {
					parts = append(parts, "旧机验通过·Ctrl+P/Ctrl+T 或回复“复核候选”")
				}
				lines = append(lines, "补充验收复核（非常规执行审批）："+strings.Join(parts, " · "))
			} else if rev.Status != "" {
				lines = append(lines, fmt.Sprintf("补充验收复核：%s（候选 %s · 补丁 %s）",
					taskReviewStatusLabel(rev.Status), goalDisplayID(rev.CandidateID), goalDisplayID(rev.PatchDigest)))
			}
		} else if acc.Status == uiprotocol.TaskSteerAcceptanceBound && acc.AssertionCount > 0 {
			lines = append(lines, fmt.Sprintf("补充验收断言：已绑定 %d 条声明式断言（摘要 %s）", acc.AssertionCount, goalDisplayID(acc.AssertionDigest)))
		}
	}
	return lines
}

// taskDetailSteerLines 为任务详情页生成紧凑的运行中调整与待人工复核状态及发现入口。
func taskDetailSteerLines(detail *uiprotocol.TaskDetailOut) []string {
	if detail == nil {
		return nil
	}
	if isGoalTaskTerminal(detail.Stage) {
		if detail.Steer != nil && (detail.Steer.LastApplied != nil || (detail.Steer.Acceptance != nil && detail.Steer.Acceptance.Review != nil)) {
			return goalSteerInlineLines(detail)
		}
		return nil
	}
	var lines []string
	if detail.Steer != nil {
		lines = append(lines, goalSteerInlineLines(detail)...)
		if detail.Steer.PriorityAction != "" {
			lines = append(lines, "调整状态："+taskSteerPriorityLabel(detail.Steer.PriorityAction))
			return lines
		}
	}
	if taskHasPendingSteerReview(detail) {
		lines = append(lines, "冻结候选复核：按 Ctrl+P / Ctrl+T 或输入“复核候选”核对补丁差异、补断言复验或人工核准/驳回（非常规执行审批）")
		return lines
	}
	lines = append(lines, "运行中调整：按 Ctrl+T 或输入“补充要求 …”/“调整模型 …”预览差异、补充断言、生效点与预算后确认")
	return lines
}
