package tui

import (
	"fmt"
	"strconv"
	"strings"

	"teda/internal/uiprotocol"
)

var taskScreenTitles = map[taskScreen]string{
	taskScreenHome:       "列表与状态",
	taskScreenConfirm:    "确认发送",
	taskScreenDetail:     "详情",
	taskScreenPermission: "权限答复",
	taskScreenArtifact:   "冻结产物",
}

// taskHeader 是目标面板顶部栏：明确展示“目标”而非独立工作模式，统一入口内注明 Esc 返回。
func (m *model) taskHeader() string {
	sub := taskScreenTitles[m.tasks.screen]
	if m.tasks.screen == taskScreenForm {
		sub = "新建表单"
		if m.tasks.action == actionUpdate {
			sub = "编辑表单"
		}
	}
	parts := []string{"TEDA 目标", sub}
	if m.tasks.taskID != "" {
		parts = append(parts, SafeText(m.tasks.taskID))
	}
	if m.tasks.returnToBoard {
		parts = append(parts, "Esc 返回看板")
	} else if m.tasks.unified {
		parts = append(parts, "Esc 返回输入")
	}
	return strings.Join(parts, " · ")
}

// taskHomeView 是目标面板总览：新建入口、最近目标列表与当前阶段概览一眼可见。
func (m *model) taskHomeView() string {
	height := m.listHeight()
	lines := padLines([]string{
		"目标面板 · 新建 / 列表 / 当前执行 · " + SafeText(m.boardCaps().WorkspaceLabel),
		m.taskCapabilityLine(),
		"新建：N@task 目标文本 或 G/add 目标文本 → Enter 打开表单",
		m.taskInputLine(),
		m.taskStageLine(),
	}, m.width)
	lines = append(lines, m.taskNoticeLines()...)
	if m.tasks.listQuery != "" {
		lines = append(lines, pad("列表过滤："+SafeText(m.tasks.listQuery), m.width))
	}
	header := "最近目标："
	if m.tasks.selecting {
		header = "匹配目标：↑↓ 选择 · Enter 只记录引用，不打开也不执行 · Esc 取消"
	}
	lines = append(lines, pad(header, m.width))
	rows := max(height-len(lines)-1, 1)
	if len(m.tasks.list) == 0 {
		lines = append(lines, pad("  （没有持久目标）", m.width))
	} else {
		offset := clampInt(m.tasks.listCursor-rows+1, 0, max(len(m.tasks.list)-rows, 0))
		for i := offset; i < len(m.tasks.list) && i < offset+rows; i++ {
			lines = append(lines, pad(m.taskSummaryLine(i), m.width))
		}
	}
	return fitLines(lines, height, m.width)
}

// taskCapabilityLine 如实说明后台是否提供执行能力；不可用时给出原因。
func (m *model) taskCapabilityLine() string {
	caps := m.boardCaps().Tasks
	if !caps.ExecutionAvailable {
		return "执行不可用：" + SafeText(firstNonEmpty(caps.Reason, "后台没有提供任务执行能力"))
	}
	parts := []string{"执行可用"}
	if caps.Mode != "" {
		parts = append(parts, "模式 "+SafeText(caps.Mode))
	}
	if caps.NativeGoal {
		parts = append(parts, "原生 Goal")
	}
	if caps.CheckpointPause {
		parts = append(parts, "可暂停")
	}
	return strings.Join(parts, " · ")
}

func (m *model) taskInputLine() string { return "> " + m.tasks.input.View() }

func (m *model) taskStageLine() string {
	if m.tasks.taskID == "" {
		return "当前阶段：尚未打开目标"
	}
	return fmt.Sprintf("当前阶段：%s · 修订 %d · %s", SafeText(m.tasks.stage), m.tasks.revision, SafeText(m.tasks.taskID))
}

// taskNoticeLines 是主页与详情页都显示的命令提示：待核对的命令，以及因实例变化退役的命令。
func (m *model) taskNoticeLines() []string {
	var lines []string
	if m.tasks.backendChanged {
		lines = append(lines, padLines(wrap(backendChangedNotice, m.width), m.width)...)
	}
	for _, s := range []string{m.taskPendingLine(), m.taskRetiredLine()} {
		if s != "" {
			lines = append(lines, pad(s, m.width))
		}
	}
	return lines
}

// taskPendingLine 说明尚未归属的命令：同一编号、同一份参数，Ctrl+S 回到核对页。
func (m *model) taskPendingLine() string {
	p := m.tasks.pending
	if !p.busy() {
		return ""
	}
	state := "正在提交，等待后台确认"
	if p.phase == commandUncertain {
		state = "结果待确认，后台可能已执行，未自动重发"
	}
	return fmt.Sprintf("Ctrl+S 核对上一条命令 · 待核对：%s · 任务 %s · 命令 %s · %s",
		taskActionLabel(p.action), p.taskID, p.commandID, state)
}

// taskRetiredLine 说明因后台实例变化而退役的命令；它没有被重发，结果未知。
func (m *model) taskRetiredLine() string {
	r := m.tasks.retired
	if r == nil {
		return ""
	}
	// 固定实例客户端不采纳异实例响应，界面不知道新实例标识，所以只说明原冻结实例。
	instances := "原冻结实例 " + r.instance + "，新实例未知"
	if m.tasks.retiredInstance != "" {
		instances = r.instance + " → " + m.tasks.retiredInstance
	}
	return fmt.Sprintf("后台实例已变化：%s · %s 命令 %s（任务 %s）未重发，结果未知，请在任务历史核对",
		instances, taskActionLabel(r.action), r.commandID, r.taskID)
}

func (m *model) taskSummaryLine(index int) string {
	summary := m.tasks.list[index]
	return fmt.Sprintf("%s%s · %s · %s", selectMark(index == m.tasks.listCursor),
		SafeText(summary.TaskID), SafeText(summary.Stage), SafeText(firstNonEmpty(summary.Goal, "（无目标）")))
}

// taskFormView 是编码目标表单。档位、工程、只读参考、验收器与 Goal 模式都由后台提供。
func (m *model) taskFormView() string {
	title := "新建任务 · Tab/Enter 切字段 · ↑↓ 选后台项 · 末项(deadline) Enter 进确认页"
	if m.tasks.action == actionUpdate {
		title = "编辑目标表单 · Tab/Enter 切字段 · 末项(deadline) Enter 进确认页"
	} else if b := m.tasks.boardBinding; b != nil {
		title = fmt.Sprintf("编码目标表单 · 绑定 %s（r%d）· Tab/Enter 切字段 · ↑↓ 选后台项 · 末项 Enter 进确认页", SafeText(b.goalID), b.goalRevision)
	}
	mark := func(f int) string { return selectMark(m.tasks.field == f) }
	height := m.listHeight()
	lines := []string{pad(title, m.width)}
	if b := m.tasks.boardBinding; b != nil {
		// 给其余固定表单行留出可见空间，长目标折行展示，避免常规高度下被单行截断。
		lines = append(lines, formatTaskLabeledLines(mark(fieldGoal)+"目标（只读，编辑请 Esc 回看板按 e）：", b.goalText, m.width, max(height-10, 2))...)
	} else {
		lines = append(lines, pad(mark(fieldGoal)+"目标："+m.tasks.goal.View(), m.width))
	}
	if c := m.tasks.appendConflict; c != nil {
		lines = append(lines, pad(fmt.Sprintf("  修订冲突：同一目标 %s 原 r%d → 最新 r%d（未自动合并，不改投其他目标或新建）",
			SafeText(c.goalID), c.oldRevision, c.newRevision), m.width))
		switch {
		case c.loading:
			lines = append(lines, pad("  正在重新加载同实例同目标的最新修订…", m.width))
		case c.loadErr != "":
			lines = append(lines, formatTaskLabeledLines("  无法核对：", c.loadErr, m.width, 2)...)
		case c.busyReason != "":
			lines = append(lines, formatTaskLabeledLines("  关联任务：", c.busyReason+"；按 Enter 打开运行中调整，Esc 取消并保留追加内容", m.width, 2)...)
		default:
			lines = append(lines, formatTaskLabeledLines("  原目标正文（旧）：", c.oldText, m.width, 2)...)
			lines = append(lines, formatTaskLabeledLines("  最新目标正文（新）：", c.newText, m.width, 3)...)
			lines = append(lines, formatTaskLabeledLines("  将追加（未自动合并）：", c.addition, m.width, 2)...)
			lines = append(lines, formatTaskLabeledLines("  追加后目标正文（待确认）：", strings.TrimSpace(c.newText+"\n"+c.addition), m.width, 3)...)
		}
	}
	if m.tasks.projectEntry {
		lines = append(lines, pad(mark(fieldGoalOwner)+"目标归属："+m.taskGoalOwnerLine(), m.width))
		if m.tasks.appendEntry && m.tasks.boardBinding != nil {
			lines = append(lines, formatTaskLabeledLines("  将追加：", m.tasks.draftGoal, m.width, 2)...)
		}
	}
	lines = append(lines,
		pad(mark(fieldProfile)+"档位："+m.taskProfileLine(), m.width),
		pad(mark(fieldWorkspace)+"可写工程："+m.taskWorkspaceLine(), m.width),
		pad(mark(fieldReadRefs)+"只读参考："+m.taskReadRefsLine(), m.width),
	)
	lines = append(lines, formatTaskLabeledLines(mark(fieldVerifier)+"固定验收器：", m.taskVerifierLine(), m.width, 2)...)
	lines = append(lines,
		pad(mark(fieldGoalMode)+"Goal 模式："+m.taskGoalModeLine(), m.width),
		pad(mark(fieldDeadline)+"deadline 秒："+m.tasks.deadline.View(), m.width),
	)
	if limit := m.tasks.options.Capabilities.MaxDeadlineSeconds; limit > 0 {
		lines = append(lines, formatTaskLabeledLines("  时限说明：", fmt.Sprintf("每次执行的期限（续跑/重派重新计时）；留空或 0 不设期限；后台显式上限 %d 秒仅限制输入值", limit), m.width, 2)...)
	} else {
		lines = append(lines, formatTaskLabeledLines("  时限说明：", "每次执行的期限（续跑/重派重新计时）；留空或 0 不设期限；当前无后台上限", m.width, 2)...)
	}
	lines = append(lines, formatTaskLabeledLines("  执行副本说明：", "模型只写执行副本，冻结补丁不会自动应用到原工程", m.width, 2)...)
	if ready, reason := m.formReady(); !ready {
		lines = append(lines, formatTaskLabeledLines("  未就绪：", reason, m.width, 2)...)
	}
	return fitLines(lines, height, m.width)
}

// formatTaskProfile 把档位的 Label、Model、ModelRef 去重拼接，避免相同模型名在界面上重复出现。
func formatTaskProfile(profile uiprotocol.TaskProfileOut) string {
	seen := map[string]bool{}
	parts := make([]string, 0, 4)
	for _, raw := range []string{profile.Label, profile.Model, profile.ModelRef} {
		for _, seg := range strings.Split(SafeText(raw), "·") {
			if s := lineText(seg); s != "" && !seen[s] {
				seen[s] = true
				parts = append(parts, s)
			}
		}
	}
	if len(parts) == 0 {
		return lineText(profile.Ref)
	}
	return strings.Join(parts, " · ")
}

// formatTaskLabeledLines 将带标签的字段按宽度折行，续行缩进，最多占 maxLines 行且不含内嵌换行。
func formatTaskLabeledLines(label, value string, width, maxLines int) []string {
	if width <= 0 {
		return nil
	}
	maxLines = max(maxLines, 1)
	cleaned := lineText(value)
	if cleaned == "" {
		return []string{pad(label, width)}
	}
	out := wrapPrefixed(label, "    ", cleaned, width)
	if len(out) > maxLines {
		out = out[:maxLines]
		out[maxLines-1] = clip(out[maxLines-1], max(width-1, 1))
		if !strings.HasSuffix(out[maxLines-1], "…") {
			out[maxLines-1] = clip(out[maxLines-1]+"…", width)
		}
	}
	return padLines(out, width)
}

func (m *model) taskProfileLine() string {
	return formatSelectedOption(m.tasks.options.Profiles, m.tasks.profileIdx, "（后台没有登记档位）", func(p uiprotocol.TaskProfileOut) string {
		text := formatTaskProfile(p)
		if !p.Available {
			text += " · 不可用：" + lineText(p.UnavailableReason)
		}
		return text
	})
}

func (m *model) taskWorkspaceLine() string {
	return formatSelectedOption(m.tasks.options.Workspaces, m.tasks.workspaceIdx, "（后台没有登记可写工程）",
		func(w uiprotocol.TaskWorkspaceOut) string { return w.Label })
}

func (m *model) taskReadRefsLine() string {
	refs := m.currentReadRefs()
	if len(refs) == 0 {
		return "（该工程没有只读参考）"
	}
	parts := make([]string, 0, len(refs))
	for i, ref := range refs {
		mark := "[ ]"
		if m.tasks.readRefs[ref.Ref] {
			mark = "[x]"
		}
		if i == m.tasks.readCursor {
			mark = "<" + mark + ">"
		}
		parts = append(parts, mark+" "+ref.Label)
	}
	return strings.Join(parts, " · ")
}

func (m *model) taskVerifierLine() string {
	return formatSelectedOption(m.tasks.options.Verifiers, m.tasks.verifierIdx, "（后台没有登记验收器）",
		func(v uiprotocol.TaskVerifierOut) string { return v.Label })
}

func (m *model) taskGoalModeLine() string {
	return formatSelectedOption(m.goalModes(), m.tasks.goalModeIdx, "（后台没有提供 Goal 模式）", func(mode string) string {
		if mode == uiprotocol.TaskGoalHost {
			return mode + "（宿主托管，模型不自己决定何时完成）"
		}
		return mode
	})
}

// taskConfirmView 是提交前的确认页。全部内容可见后 Enter 才提交；发送之后同一页变为
// 提交中或结果待确认，不再提供第二次提交。
func (m *model) taskConfirmView() string {
	height := m.listHeight()
	lines := m.taskConfirmLines()
	switch m.tasks.pending.phase {
	case commandSubmitting:
		lines[0] = "正在提交：以下内容已发送到后台，等待确认"
	case commandUncertain:
		lines[0] = "提交结果待确认：以下内容可能已被后台执行，未自动重发"
	}
	if m.isPlanningConfirmation() && len(lines) > m.planConfirmPage() {
		top := clampInt(m.tasks.planConfirmTop, 0, max(len(lines)-m.planConfirmPage(), 0))
		end := min(top+m.planConfirmPage(), len(lines))
		page := append([]string(nil), lines[top:end]...)
		page = append(page, fmt.Sprintf("第 %d–%d 行，共 %d 行 · ↑↓ / PgUp / PgDn 查看", top+1, end, len(lines)))
		if end == len(lines) {
			page = append(page, m.taskConfirmPrompt())
		}
		return fitLines(padLines(page, m.width), height, m.width)
	}
	if len(lines)+2 > height {
		if keep := max(height-1, 0); len(lines) > keep {
			lines = lines[:keep]
		}
		lines = append(lines, "窗口过小，无法完整显示待发送内容；请放大终端后再确认")
	} else {
		lines = append(lines, m.taskConfirmPrompt())
	}
	return fitLines(padLines(lines, m.width), height, m.width)
}

// wrapConfirmLines 按当前终端宽度折行确认内容，确保长目标和约束完整展示，且可见性判断与真实行数一致。
func wrapConfirmLines(raw []string, width int) []string {
	if width <= 0 {
		width = 80
	}
	out := make([]string, 0, len(raw))
	contW := max(width-lipWidth("  "), 8)
	for _, entry := range raw {
		text := strings.ReplaceAll(strings.ReplaceAll(SafeText(entry), "\r", ""), "\t", "  ")
		for pi, para := range strings.Split(text, "\n") {
			if pi == 0 {
				out = append(out, wrapPrefixed("", "  ", para, max(width, 10))...)
				continue
			}
			for _, sub := range wrap(para, contW) {
				out = append(out, "  "+sub)
			}
		}
	}
	return out
}

// taskConfirmLines 是确认页要展示的全部待发送内容（已按终端宽度折行）。
func (m *model) taskConfirmLines() []string {
	title := "确认提交"
	if m.tasks.pending.action == actionSubmit || m.tasks.pending.action == actionStartGoal {
		title = "确认任务"
	}
	lines := []string{title}
	if p := m.tasks.pending; p.commandID != "" {
		lines = append(lines, fmt.Sprintf("命令编号 %s · 绑定后台实例 %s · 已发送 %d 次",
			p.commandID, p.instance, p.attempts))
	}
	// 确认页展示的是命令槽里冻结的内容，不随之后的表单编辑或任务切换变化。
	action, taskID, goal, addition := inspectFrozenArgs(
		m.tasks.pending.args, m.tasks.action, m.tasks.taskID, m.tasks.goal.Value(), m.tasks.addition)
	if action == actionStartGoal {
		lines = append(lines, m.taskStartGoalConfirmLines()...)
	} else if action == actionAppendBoardGoal {
		lines = append(lines, m.taskAppendBoardGoalConfirmLines()...)
	} else if action == actionSubmit {
		lines = append(lines, m.taskSubmitConfirmLines()...)
	} else if spec, ok := taskActionSpecs[action]; ok && spec.confirmPrefix != "" {
		lines = append(lines, spec.confirmPrefix+taskID)
		if spec.confirmDetail != "" {
			lines = append(lines, spec.confirmDetail)
		}
		if action == actionUpdate {
			lines = append(lines, "新目标："+SafeText(goal))
		} else if action == actionAppend {
			lines = append(lines, "追加内容："+SafeText(addition))
		}
	}
	return wrapConfirmLines(lines, m.width)
}

// taskSubmitConfirmLines 是新建任务的确认内容：模型与目的地、工程、参考、网络模式、目标与验收。
func (m *model) taskSubmitConfirmLines() []string {
	// 命令发出过之后只展示冻结参数：之后的表单编辑不改变将要核对的内容。
	profile, workspace, verifier := m.selectedProfile(), m.selectedWorkspace(), m.selectedVerifier()
	refs, goal, deadline := m.selectedReadRefs(), m.tasks.goal.Value(), 0
	var boardGoalID string
	var boardGoalRev uint64
	if b := m.tasks.boardBinding; b != nil {
		boardGoalID, boardGoalRev, goal = b.goalID, b.goalRevision, b.goalText
	}
	if frozen, ok := m.tasks.pending.args.(*uiprotocol.TasksSubmitArgs); ok {
		if m.tasks.pending.attempts > 0 {
			profile, workspace, verifier = m.optionProfile(frozen.ProfileRef),
				m.optionWorkspace(frozen.WorkspaceRef), m.optionVerifier(frozen.VerifierRef)
			refs, goal, deadline = frozen.ReadRefs, frozen.Goal, frozen.DeadlineSeconds
		} else if value, err := m.deadlineSeconds(); err == nil {
			deadline = value
		}
		if frozen.BoardGoalID != "" {
			boardGoalID, boardGoalRev = frozen.BoardGoalID, frozen.BoardGoalRevision
		}
	} else if value, err := m.deadlineSeconds(); err == nil {
		deadline = value
	}
	lines := []string{}
	if boardGoalID != "" {
		lines = append(lines, fmt.Sprintf("绑定看板目标：%s（修订 r%d，修改请 Esc 回看板）", SafeText(boardGoalID), boardGoalRev))
	}
	profileText, wsText, refsText := "（尚未选择档位）", "（尚未选择）", "无"
	if profile != nil {
		profileText = formatTaskProfile(*profile)
	}
	if workspace != nil {
		wsText = SafeText(workspace.Label)
	}
	if len(refs) > 0 {
		refsText = strings.Join(refs, " · ")
	}
	lines = append(lines,
		"模型与目的地："+profileText,
		"可写工程："+wsText,
		"只读参考："+refsText,
		"网络模式："+taskNetworkModeLine(profile),
		"将要发送的目标："+SafeText(goal),
	)
	lines = append(lines, taskVerifierReviewLines(verifier)...)
	if deadline > 0 {
		lines = append(lines, fmt.Sprintf("deadline：%d 秒", deadline))
	} else {
		lines = append(lines, "deadline：未设时间上限")
	}
	return lines
}

// taskStartGoalConfirmLines 展示新建任务的归属、目标、套件与执行条件。
func (m *model) taskStartGoalConfirmLines() []string {
	args, ok := m.tasks.pending.args.(*uiprotocol.GoalsStartArgs)
	if !ok {
		return []string{"缺少执行参数"}
	}
	profile, workspace, verifier := m.optionProfile(args.ProfileRef), m.optionWorkspace(args.WorkspaceRef), m.optionVerifier(args.VerifierRef)
	profileText, wsText, refsText := "（尚未选择档位）", "（尚未选择）", "无"
	if profile != nil {
		profileText = formatTaskProfile(*profile)
	}
	if workspace != nil {
		wsText = SafeText(workspace.Label)
	}
	if len(args.ReadRefs) > 0 {
		refsText = strings.Join(args.ReadRefs, " · ")
	}
	topic := "新建议题：" + SafeText(args.TopicTitle)
	if strings.TrimSpace(args.TopicID) != "" {
		topic = "已有议题：" + SafeText(args.TopicID)
	}
	lines := []string{
		"目标归属：新建任务（当前工程）",
		topic,
		"目标标题：" + SafeText(args.Draft.Title),
		"目标正文：" + SafeText(args.Draft.Objective),
		"套件：" + SafeText(args.SuiteID) + " v" + SafeText(args.SuiteRevision),
		"模型与目的地：" + profileText,
		"可写工程：" + wsText,
		"只读参考：" + refsText,
	}
	if bound := m.tasks.boardBinding; args.GoalID != "" && bound != nil && bound.plan != nil {
		lines[0] = fmt.Sprintf("目标归属：%s r%d", SafeText(args.GoalID), args.ExpectedGoalRevision)
		lines = append(lines[:1], lines[2:]...)
		lines = append(lines, boardPlanReviewLines(bound.plan)...)
		if m.tasks.planBudgetPending != "" || args.BudgetPolicy != nil {
			lines = append(lines, boardPlanBudgetLines(args.BudgetPolicy)...)
		}
	}
	lines = append(lines, taskVerifierReviewLines(verifier)...)
	for _, check := range args.Draft.RequiredChecks {
		lines = append(lines, "必验项："+SafeText(check.Label)+" · 范围："+SafeText(check.Scope))
	}
	if args.DeadlineSeconds > 0 {
		lines = append(lines, fmt.Sprintf("deadline：%d 秒", args.DeadlineSeconds))
	} else {
		lines = append(lines, "deadline：未设时间上限")
	}
	return lines
}

func taskVerifierReviewLines(verifier *uiprotocol.TaskVerifierOut) []string {
	if verifier == nil {
		return []string{"核验方法：尚未选择验收器"}
	}
	lines := []string{
		"固定验收器：" + SafeText(firstNonEmpty(verifier.Label, verifier.Ref)),
		"验收范围：" + SafeText(strings.Join(verifier.AllowedPaths, " · ")),
	}
	if len(verifier.Checks) > 0 {
		lines = append(lines, "验收检查名称："+SafeText(strings.Join(verifier.Checks, " · ")))
	}
	return append(lines, "核验方法：尚未记录具体核验方法")
}

// taskAppendBoardGoalConfirmLines 是“追加到看板目标”的确认内容，明确修订会变化且需重新提交。
func (m *model) taskAppendBoardGoalConfirmLines() []string {
	frozen, ok := m.tasks.pending.args.(*uiprotocol.BoardApplyArgs)
	if !ok {
		return []string{"追加到看板目标：参数缺失"}
	}
	c := m.tasks.appendConflict
	if c != nil {
		combined := strings.TrimSpace(c.newText + "\n" + c.addition)
		return []string{
			fmt.Sprintf("目标归属：追加到已有看板目标 %s（原 r%d → 最新 r%d）", SafeText(frozen.GoalID), c.oldRevision, c.newRevision),
			"追加内容：" + SafeText(c.addition),
			"追加后目标正文：" + SafeText(combined),
			"说明：已按同实例同目标的最新修订重新确认；原确认未重放，未自动合并，不改投其他目标或新建。",
		}
	}
	combined := strings.TrimSpace(m.tasks.pending.appendCombined)
	if combined == "" {
		combined = strings.TrimSpace(frozen.Objective)
	}
	return []string{
		"目标归属：追加到已有看板目标 " + SafeText(frozen.GoalID) + "（修订 r" + strconv.FormatUint(frozen.ExpectedRevision, 10) + "）",
		"追加内容：" + SafeText(frozen.Objective),
		"追加后目标正文：" + SafeText(combined),
		"说明：目标修订会更新；原编码任务不自动继续，需要按新修订重新提交。",
	}
}

// optionProfile、optionWorkspace、optionVerifier 按冻结参数里的引用找回后台选项；找不到时返回 nil。
func (m *model) optionProfile(ref string) *uiprotocol.TaskProfileOut {
	return findPtr(m.tasks.options.Profiles, func(p uiprotocol.TaskProfileOut) bool { return p.Ref == ref })
}

func (m *model) optionWorkspace(ref string) *uiprotocol.TaskWorkspaceOut {
	return findPtr(m.tasks.options.Workspaces, func(w uiprotocol.TaskWorkspaceOut) bool { return w.Ref == ref })
}

func (m *model) optionVerifier(ref string) *uiprotocol.TaskVerifierOut {
	return findPtr(m.tasks.options.Verifiers, func(v uiprotocol.TaskVerifierOut) bool { return v.Ref == ref })
}

// taskNetworkModeLine 如实说明网络模式，不把 bridge 说成域名白名单。
func taskNetworkModeLine(profile *uiprotocol.TaskProfileOut) string {
	if profile == nil {
		return "none"
	}
	if profile.NetworkMode == "bridge" || (profile.NetworkMode == "" && profile.Network) {
		return "bridge，不是域名白名单"
	}
	if profile.NetworkMode == "" {
		return "none"
	}
	return profile.NetworkMode
}

// taskEventGroup 是展示层聚合后的事件组；m.tasks.events 始终保留原始事件供去重与证据核查。
type taskEventGroup struct {
	firstSeq uint64
	lastSeq  uint64
	count    int
	run      string
	epoch    uint64
	kind     string
	text     string
}

// mergeTaskEventsForDisplay 将同一轮（同 Run 且同 Epoch）相邻的 assistant_text 片段合并展示，
// 保留原始起止序号以便回溯原始事件，非 assistant_text 或跨轮事件不合并。
func mergeTaskEventsForDisplay(events []uiprotocol.TaskEventOut) []taskEventGroup {
	if len(events) == 0 {
		return nil
	}
	groups := make([]taskEventGroup, 0, len(events))
	for _, ev := range events {
		if ev.Kind == "assistant_text" && len(groups) > 0 {
			last := &groups[len(groups)-1]
			if last.kind == "assistant_text" && last.run == ev.Run && last.epoch == ev.Epoch {
				last.lastSeq = ev.Seq
				last.count++
				last.text += ev.Text
				continue
			}
		}
		groups = append(groups, taskEventGroup{
			firstSeq: ev.Seq, lastSeq: ev.Seq, count: 1,
			run: ev.Run, epoch: ev.Epoch, kind: ev.Kind, text: ev.Text,
		})
	}
	return groups
}

// formatTaskEventLines 将聚合后的事件渲染为严格单行切片：清洗内嵌换行、按宽折行、限制单条与总行数，
// 保证绝不撑出屏幕，同时保留原始序号范围可核查。
func formatTaskEventLines(groups []taskEventGroup, width, maxRows int) []string {
	if len(groups) == 0 || maxRows <= 0 || width <= 0 {
		return nil
	}
	perEventMax := max(min(maxRows, 4), 1)
	if len(groups) == 1 {
		perEventMax = max(min(maxRows, 6), 1)
	}
	contPrefix := "    "
	contW := max(width-lipWidth(contPrefix), 8)
	all := make([]string, 0, len(groups))
	for _, g := range groups {
		kind := lineText(g.kind)
		prefix := fmt.Sprintf("  #%d %s ", g.firstSeq, kind)
		if g.count > 1 && g.lastSeq > g.firstSeq {
			prefix = fmt.Sprintf("  #%d-%d %s ", g.firstSeq, g.lastSeq, kind)
		}
		cleaned := strings.ReplaceAll(strings.ReplaceAll(SafeText(g.text), "\r", ""), "\t", "  ")
		var paras []string
		for _, p := range strings.Split(cleaned, "\n") {
			if strings.TrimSpace(p) != "" {
				paras = append(paras, p)
			}
		}
		if len(paras) == 0 {
			all = append(all, pad(prefix, width))
			continue
		}
		itemLines := make([]string, 0, len(paras))
		for pi, p := range paras {
			if pi == 0 {
				itemLines = append(itemLines, wrapPrefixed(prefix, contPrefix, p, width)...)
				continue
			}
			for _, sub := range wrap(p, contW) {
				itemLines = append(itemLines, contPrefix+sub)
			}
		}
		if len(itemLines) > perEventMax {
			totalLines := len(itemLines)
			itemLines = itemLines[:perEventMax]
			note := fmt.Sprintf(" …（共%d行，原始#%d）", totalLines, g.firstSeq)
			if g.count > 1 && g.lastSeq > g.firstSeq {
				note = fmt.Sprintf(" …（共%d行/%d片段，原始#%d-%d）", totalLines, g.count, g.firstSeq, g.lastSeq)
			}
			head := strings.TrimSuffix(clip(itemLines[perEventMax-1], max(width-lipWidth(note), 4)), "…")
			itemLines[perEventMax-1] = head + note
		}
		for _, l := range itemLines {
			all = append(all, pad(strings.ReplaceAll(l, "\n", " "), width))
		}
	}
	if len(all) > maxRows {
		all = all[len(all)-maxRows:]
	}
	return all
}

// taskCurrentSubagents 返回后台结构化上报的当前运行子运行与汇总。
// 只读取 uiprotocol.TaskSubagentOut/TaskSubagentSummaryOut，不从事件文本、进程名或参数推断。
func taskCurrentSubagents(detail *uiprotocol.TaskDetailOut) ([]uiprotocol.TaskSubagentOut, *uiprotocol.TaskSubagentSummaryOut) {
	if detail == nil {
		return nil, nil
	}
	if len(detail.Subagents) > 0 || detail.SubagentSummary != nil {
		return detail.Subagents, detail.SubagentSummary
	}
	if n := len(detail.Runs); n > 0 {
		return detail.Runs[n-1].Subagents, detail.Runs[n-1].SubagentSummary
	}
	return nil, nil
}

// taskRetryBlockedBySubagents 按后台 BlocksRedispatch 结论阻止重发；不自行根据文本或阶段放行。
func (m *model) taskRetryBlockedBySubagents() (bool, string) {
	detail := m.tasks.detail
	if detail == nil {
		return false, ""
	}
	subs, sum := taskCurrentSubagents(detail)
	if sum == nil || !sum.BlocksRedispatch {
		return false, ""
	}
	if sum.Unconfirmed > 0 {
		return true, fmt.Sprintf("存在 %d 个未确认子运行（共 %d 个），已阻止重发；按 Ctrl+R 只读核对执行容器回收结果，核实前不会重试。",
			sum.Unconfirmed, sum.Total)
	}
	return true, fmt.Sprintf("后台仍标记子运行停止待核对（共 %d 个），已阻止重发；按 Ctrl+R 只读核对，核实前不会重试。", max(sum.Total, len(subs)))
}

// scrollTaskSubagents 用 PgUp/PgDn 滚动详情页的子运行列表；列表为空时不拦截按键。
func (m *model) scrollTaskSubagents(key string) bool {
	subs, _ := taskCurrentSubagents(m.tasks.detail)
	if len(subs) == 0 {
		return false
	}
	step := 3
	if key == "pgup" {
		m.tasks.subagentScroll = max(m.tasks.subagentScroll-step, 0)
	} else {
		m.tasks.subagentScroll += step
	}
	return true
}

// taskArchivedEventsLine 说明事件页返回的归档范围，避免把截断记录显示成完整历史。
func (m *model) taskArchivedEventsLine() string {
	if m.tasks.archivedEvents == 0 && m.tasks.archivedBeforeSeq == 0 {
		return ""
	}
	if m.tasks.archivedBeforeSeq > 0 {
		return fmt.Sprintf("  较早 %d 条事件已归档（序号 < %d），以下仅为未归档部分，不代表完整历史。",
			m.tasks.archivedEvents, m.tasks.archivedBeforeSeq)
	}
	return fmt.Sprintf("  较早 %d 条事件已归档，以下仅为未归档部分，不代表完整历史。", m.tasks.archivedEvents)
}

func subagentLifecycleLabel(v string) string {
	switch strings.TrimSpace(v) {
	case uiprotocol.SubagentLifecycleRunning:
		return "运行中"
	case uiprotocol.SubagentLifecycleRequiresAction:
		return "待动作"
	case uiprotocol.SubagentLifecycleIdle:
		return "已空闲"
	case uiprotocol.SubagentLifecycleUnset:
		return "未确认"
	case uiprotocol.SubagentLifecycleUnknown:
		return "未知"
	case uiprotocol.SubagentLifecycleOther:
		return "其他"
	default:
		return "未上报"
	}
}

func subagentControlLabel(sa uiprotocol.TaskSubagentOut) string {
	if !sa.Observable {
		return "不可见"
	}
	if sa.Cancelable && sa.ControlMode == uiprotocol.SubagentControlCancelable {
		return "可取消"
	}
	return "仅观察/不可单独取消"
}

func subagentCancelLabel(v string) string {
	switch strings.TrimSpace(v) {
	case uiprotocol.SubagentCancelStateNotRequested:
		return "未请求"
	case uiprotocol.SubagentCancelStateSkippedUnsupported:
		return "已跳过（不支持取消）"
	case uiprotocol.SubagentCancelStateSkippedTerminated:
		return "已跳过（已终止）"
	case uiprotocol.SubagentCancelStateRequested:
		return "已请求取消（待确认）"
	case uiprotocol.SubagentCancelStateSendFailed:
		return "取消发送失败（未核实）"
	case uiprotocol.SubagentCancelStateConfirmed:
		return "已确认取消"
	default:
		return "未上报"
	}
}

func subagentReconcileLabel(v string) string {
	switch strings.TrimSpace(v) {
	case uiprotocol.SubagentReconcileStateActive:
		return "活跃（未进入停机核对）"
	case uiprotocol.SubagentReconcileStateTerminated:
		return "已核实终止"
	case uiprotocol.SubagentReconcileStateUnconfirmed:
		return "停止未核实（阻止重发）"
	default:
		return "未上报"
	}
}

func subagentContainerLabel(v string) string {
	switch strings.TrimSpace(v) {
	case "running":
		return "容器运行中"
	case "terminated":
		return "容器已终止"
	case "missing":
		return "容器记录已回收"
	case "unknown":
		return "容器状态未知"
	default:
		return "容器未上报"
	}
}

// taskSubagentRowLines 把一个子运行渲染为三行：归属/状态/控制、停止轨迹、综合核对与用量归属。
// 协议确认取消、执行容器回收和停止未核实分别展示，不合并成“已停止”。
func taskSubagentRowLines(sa uiprotocol.TaskSubagentOut, index, width int) []string {
	title := lineText(sa.Title)
	if title == "" {
		title = "子运行"
	}
	line1 := fmt.Sprintf("  %d %s · %s · %s · 停止：%s",
		index, clip(title, max(width/2, 12)), subagentLifecycleLabel(sa.Lifecycle),
		subagentControlLabel(sa), subagentCancelLabel(sa.CancelState))
	line2 := fmt.Sprintf("    归属：目标 %s · 父运行 %s · 授权轮次 %d · 深度 %d · 会话 %s",
		goalDisplayID(sa.GoalID), goalDisplayID(sa.ParentRun), sa.GrantEpoch, sa.Depth, goalDisplayID(sa.SessionID))
	usage := "用量归属：后台未提供独立预算/截止"
	if sa.InheritedBudgetRef != "" || sa.InheritedDeadlineAt != "" {
		parts := make([]string, 0, 2)
		if sa.InheritedBudgetRef != "" {
			parts = append(parts, "预算 "+goalDisplayID(sa.InheritedBudgetRef))
		}
		if sa.InheritedDeadlineAt != "" {
			parts = append(parts, "截止 "+clip(lineText(sa.InheritedDeadlineAt), 20))
		}
		usage = "用量归属：" + strings.Join(parts, " · ")
	}
	if detail := lineText(sa.ReconcileDetail); detail != "" {
		usage += " · 核对说明：" + clip(detail, max(width/2, 16))
	}
	line3 := fmt.Sprintf("    核对：%s · 容器：%s · %s", subagentReconcileLabel(sa.ReconcileState),
		subagentContainerLabel(sa.ContainerState), usage)
	return []string{pad(line1, width), pad(line2, width), pad(line3, width)}
}

// taskSubagentLines 渲染后台结构化子运行汇总与逐项核对。maxRows 限制整个区块的行数，
// 列表超出时用 PgUp/PgDn 滚动，不把整棵子运行树一次撑满详情页或主对话。
func (m *model) taskSubagentLines(width, maxRows int) []string {
	if maxRows <= 0 || width <= 0 {
		return nil
	}
	subs, sum := taskCurrentSubagents(m.tasks.detail)
	if len(subs) == 0 && sum == nil {
		if m.tasks.detail == nil {
			return nil
		}
		return []string{pad("子运行：后台未上报结构化子运行记录（不从文本推断）", width)}
	}
	lines := make([]string, 0, maxRows)
	if sum != nil {
		lines = append(lines, pad(fmt.Sprintf("子运行（后台结构化核对）：共 %d · 活跃 %d · 可取消 %d · 仅观察 %d · 已确认停止 %d · 未确认 %d",
			sum.Total, sum.Active, sum.Cancelable, sum.ObservedOnly, sum.CancelConfirmed, sum.Unconfirmed), width))
		if note := lineText(sum.ControlNote); note != "" {
			lines = append(lines, pad("控制边界："+clip(note, max(width-6, 10)), width))
		}
		if sum.BlocksRedispatch {
			lines = append(lines, pad("停止核对：存在未确认子运行，已阻止重发；Ctrl+R 只读刷新核对，不会重发。", width))
		}
	} else {
		lines = append(lines, pad("子运行：后台提供了逐项记录但未提供汇总；只展示协议字段，不推断能力。", width))
	}
	if len(lines) >= maxRows {
		return lines[:maxRows]
	}
	if len(subs) == 0 {
		return lines
	}
	bodyBudget := maxRows - len(lines)
	per := 3
	visible := max((bodyBudget-1)/per, 1)
	if len(subs) <= visible {
		visible = len(subs)
	}
	start := clampInt(m.tasks.subagentScroll, 0, max(len(subs)-visible, 0))
	m.tasks.subagentScroll = start
	for i := start; i < start+visible && i < len(subs); i++ {
		lines = append(lines, taskSubagentRowLines(subs[i], i+1, width)...)
	}
	if len(subs) > visible {
		lines = append(lines, pad(fmt.Sprintf("  [第 %d–%d/%d 个子运行 · PgUp/PgDn 滚动]", start+1, start+visible, len(subs)), width))
	}
	if len(lines) > maxRows {
		lines = lines[:maxRows]
	}
	return lines
}

// taskDetailView 是任务详情：顶部身份与阶段，正文是聚合且控行的增量事件。
func (m *model) taskDetailView() string {
	if m.tasks.runEvidenceOpen {
		return m.taskRunEvidenceView()
	}
	height := m.listHeight()
	lines := []string{pad(lineText(m.taskDetailHeader()), m.width)}
	lines = append(lines, m.taskNoticeLines()...)
	if taskStopUnconfirmed(m.tasks.detail) {
		failure := m.tasks.detail.Failure
		lines = append(lines, pad("停止未确认 · Ctrl+R 核对原任务", m.width))
		if reason := lineText(failure.Reason); reason != "" {
			lines = append(lines, pad(reason, m.width))
		}
	}
	if m.tasks.detail != nil && taskHasPendingSteerReview(m.tasks.detail) {
		rev := taskSteerReviewOf(m.tasks.detail)
		unverifiedN := 0
		patchTag := ""
		if rev != nil {
			unverifiedN = len(rev.UnverifiedItems)
			if rev.PatchDigest != "" {
				patchTag = " · 补丁 " + goalDisplayID(rev.PatchDigest)
			}
		}
		lines = append(lines, padLines([]string{
			fmt.Sprintf("待人工复核（补充要求冻结候选 · 非常规执行审批）：未核实 %d 项%s", unverifiedN, patchTag),
			"  按 Ctrl+P / Ctrl+T 或输入“复核候选”核对差异、补断言复验或逐项检查后人工核准/驳回（不新开 L2）",
		}, m.width)...)
	} else if m.tasks.detail != nil && len(m.tasks.detail.Pending) > 0 {
		perm := m.tasks.detail.Pending[0]
		lines = append(lines, padLines([]string{
			"待答复权限 · 用途：" + lineText(perm.Purpose),
			"  argv：" + lineText(strings.Join(perm.Argv, " ")),
			"  按 Ctrl+P 选择允许一次或拒绝",
		}, m.width)...)
	}
	lines = append(lines, pad(lineText(m.taskVerificationLine()), m.width))
	for _, sl := range taskDetailSteerLines(m.tasks.detail) {
		lines = append(lines, pad(lineText(sl), m.width))
	}
	// 子运行区块只占详情页的一部分；完整逐项列表在任务详情内滚动，不进入主对话。
	subagentBudget := max(min((height-len(lines))/2, 12), 3)
	lines = append(lines, m.taskSubagentLines(m.width, subagentBudget)...)
	lines = append(lines, pad("事件：", m.width))
	if archived := m.taskArchivedEventsLine(); archived != "" {
		lines = append(lines, pad(archived, m.width))
	}
	if len(m.tasks.events) == 0 {
		lines = append(lines, pad("  （暂无事件）", m.width))
	}
	if !m.tasks.native {
		lines = append(lines, pad("  本后端未提供内部子任务事件", m.width))
	}
	rows := max(height-len(lines), 1)
	lines = append(lines, formatTaskEventLines(mergeTaskEventsForDisplay(m.tasks.events), m.width, rows)...)
	return fitLines(lines, height, m.width)
}

func (m *model) taskDetailHeader() string {
	if m.tasks.detail == nil {
		return "目标 " + m.tasks.taskID + " · 正在读取"
	}
	detail := m.tasks.detail
	run := ""
	if len(detail.Runs) > 0 {
		latest := detail.Runs[0]
		for _, candidate := range detail.Runs[1:] {
			if candidate.Attempt > latest.Attempt {
				latest = candidate
			}
		}
		run = latest.Run
	}
	stage := m.tasks.stage
	if m.tasks.canceling && stage != "canceled" {
		stage = "cancel_requested"
	}
	if stage == "canceled" {
		stage = "已取消"
	}
	return fmt.Sprintf("目标 %s · run %s · 修订 %d · 阶段 %s",
		SafeText(detail.TaskID), SafeText(run), m.tasks.revision, SafeText(stage))
}

func (m *model) taskVerificationLine() string {
	if m.tasks.detail == nil {
		return "验收：尚未读取"
	}
	if m.tasks.detail.Verification == nil {
		if m.tasks.detail.Failure != nil {
			return "验收：失败 · " + SafeText(m.tasks.detail.Failure.Reason)
		}
		return "验收：尚未出结论"
	}
	v := m.tasks.detail.Verification
	out := "验收：" + SafeText(v.Verdict)
	if src := taskVerificationSourceLabel(v.Source); src != "" {
		out += " · 来源：" + src
	}
	if strings.TrimSpace(v.Reason) != "" {
		out += " · " + SafeText(v.Reason)
	}
	return out
}

// taskPermissionView 是权限答复区。用途与 argv 分开显示，只有明确选择后才提交。
func (m *model) taskPermissionView() string {
	perm := m.tasks.perm
	lines := []string{
		"权限请求 · 用途：" + SafeText(perm.Purpose),
		fmt.Sprintf("运行：%s · 授权代次 %d", SafeText(perm.Run), perm.GrantEpoch),
		"argv：",
	}
	if len(perm.Argv) == 0 {
		lines = append(lines, "  （后台没有给出 argv）")
	}
	for _, arg := range perm.Argv {
		lines = append(lines, "  "+SafeText(arg))
	}
	for i, option := range permissionOptions() {
		lines = append(lines, selectMark(i == m.tasks.permIdx)+permissionOptionLabel(option))
	}
	lines = append(lines, "↑↓ 选择   Enter 提交   Esc 稍后答复")
	return fitLines(padLines(lines, m.width), m.listHeight(), m.width)
}

var permissionLabels = map[string]string{
	uiprotocol.TaskPermissionAllowOnce: "allow_once · 只允许本次",
	uiprotocol.TaskPermissionReject:    "reject · 拒绝",
}

func permissionOptionLabel(option string) string {
	if label, ok := permissionLabels[option]; ok {
		return label
	}
	return option
}

// taskArtifactView 是冻结产物的分页查看。
func (m *model) taskArtifactView() string {
	lines := []string{"产物 " + SafeText(m.tasks.artifactRef)}
	for _, line := range wrap(SafeText(m.tasks.artifactData), max(m.width-2, 10)) {
		lines = append(lines, "  "+line)
	}
	tail := "n 下一页   p 上一页   Esc 返回详情"
	if m.tasks.artifactEOF {
		tail = "已到最后一页   Esc 返回详情"
	}
	lines = append(lines, tail)
	return fitLines(padLines(lines, m.width), m.listHeight(), m.width)
}

// taskConfirmPrompt 是确认页的提示行：发送前可提交，提交中只等待，结果待确认只做同编号核对。
func (m *model) taskConfirmPrompt() string {
	switch m.tasks.pending.phase {
	case commandSubmitting:
		return "正在提交，等待后台确认；重复的 Enter 不会再发   Esc 停止等待（后台可能继续，未撤销；Ctrl+S 可回到本页）  q 退出"
	case commandUncertain:
		return "Enter 用同一编号核对提交结果   Esc 停止等待（后台可能继续，未撤销；Ctrl+S 可回到本页）  q 退出"
	}
	switch m.tasks.pending.action {
	case actionSubmit, actionStartGoal:
		return "Enter 确认执行   Esc 取消   q 退出"
	default:
		return "Enter 提交   Esc 取消   q 退出"
	}
}

func (m *model) taskFooter() string {
	switch m.tasks.screen {
	case taskScreenForm:
		enterHint := "Enter 下一字段(末项进确认)"
		if m.tasks.field == fieldDeadline {
			enterHint = "Enter 进入确认页"
		}
		if m.tasks.returnToBoard {
			return "Tab 切字段  ↑↓ 选择  空格 勾只读  " + enterHint + "  Esc 返回看板  Ctrl+C 退出"
		}
		return "Tab 切字段  ↑↓ 选择  空格 勾选只读参考  " + enterHint + "  Esc 返回  Ctrl+C 退出"
	case taskScreenConfirm:
		return m.taskConfirmPrompt()
	case taskScreenDetail:
		back := "Esc 返回目标列表"
		if m.tasks.returnToBoard {
			back = "Esc 返回看板"
		}
		prefix := ""
		if m.tasks.pending.busy() {
			prefix = "Ctrl+S 核对上一条命令  "
		}
		return prefix + "输入框直接打字  Enter 执行输入框命令  Ctrl+T 调整  Ctrl+P 答复权限  Ctrl+R 核对  Alt+R 重试  F7 运行回执  Ctrl+O 产物  " + back + "  Ctrl+C 退出"
	case taskScreenPermission:
		return "↑↓ 选择选项  Enter 提交  Esc 稍后答复  q 退出"
	case taskScreenArtifact:
		return "n 下一页  p 上一页  Esc 返回详情  q 退出"
	}
	escHint := ""
	if m.tasks.unified {
		escHint = "  Esc 返回输入"
	}
	if m.tasks.pending.busy() {
		return "Ctrl+S 核对上一条命令  N@task 新建  L@task 列出  V@task#id 打开  G/esc 取消  Ctrl+R 刷新" + escHint + "  Ctrl+C 退出"
	}
	return "N@task 新建  L@task 列出  V@task#id 打开  U@agent#ref 选档位  G/esc 取消  Ctrl+R 刷新" + escHint + "  Ctrl+C 退出"
}

// taskBodyView 按任务子页面渲染正文。
func (m *model) taskBodyView() string {
	switch m.tasks.screen {
	case taskScreenForm:
		return m.taskFormView()
	case taskScreenConfirm:
		return m.taskConfirmView()
	case taskScreenDetail:
		return m.taskDetailView()
	case taskScreenPermission:
		return m.taskPermissionView()
	case taskScreenArtifact:
		return m.taskArtifactView()
	}
	return m.taskHomeView()
}
