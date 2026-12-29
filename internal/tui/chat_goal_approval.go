package tui

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"

	"teda/internal/uiprotocol"
)

// goalApprovalKind 区分独立编程计划审批与通用工具/敏感操作审批。
type goalApprovalKind int

const (
	goalApprovalNone goalApprovalKind = iota
	goalApprovalCodingPlan
	goalApprovalTool
)

// GoalApprovalPrompt 描述当前原对话已展示待审批项的只读提示，供后续进度视图直接接入。
type GoalApprovalPrompt struct {
	Active        bool
	Kind          string // "coding_plan" 或 "tool"
	StageLabel    string
	InstanceID    string
	GoalID        string
	GoalRevision  uint64
	TaskID        string
	TaskRevision  uint64
	RunID         string
	GrantEpoch    uint64
	PermissionRef string
	ScopeSummary  string
	AllowPhrase   string
	RejectPhrase  string
	Hint          string
	PendingSubmit bool
	Uncertain     bool
	CommandID     string
}

// chatGoalApprovalBinding 冻结已向用户展示的待审批项完整身份，防止跨实例/目标/任务/修订/权限号误授权。
type chatGoalApprovalBinding struct {
	convGen       int
	convRef       string
	runGen        int
	instanceID    string
	goalID        string
	goalRevision  uint64
	taskID        string
	taskRevision  uint64
	stage         string
	runID         string
	grantEpoch    uint64
	permissionRef string
	kind          goalApprovalKind
	scopeSummary  string
	perm          uiprotocol.TaskPermissionOut
}

// chatGoalPermRespond 保存自然语言审批与 Ctrl+P 审批共用的提交、防重与同命令核对状态。
type chatGoalPermRespond struct {
	binding     chatGoalApprovalBinding
	args        uiprotocol.TasksRespondArgs
	cmdID       string
	optionID    string
	pending     bool
	uncertain   bool
	waitStopped bool
	errMsg      string
}

func cloneTaskPermission(src uiprotocol.TaskPermissionOut) uiprotocol.TaskPermissionOut {
	cp := src
	cp.Argv = append([]string(nil), src.Argv...)
	cp.Options = append([]string(nil), src.Options...)
	return cp
}

// classifyGoalApproval 根据真实后端权限请求特征区分编程计划审批与通用工具审批。
func classifyGoalApproval(perm uiprotocol.TaskPermissionOut) goalApprovalKind {
	ref := strings.TrimSpace(perm.PermissionRef)
	if ref == "" {
		return goalApprovalNone
	}
	if strings.HasPrefix(ref, "codingsop-approve-") {
		return goalApprovalCodingPlan
	}
	if len(perm.Argv) > 0 && strings.TrimSpace(perm.Argv[0]) == "codingsop.approve" {
		return goalApprovalCodingPlan
	}
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(perm.Purpose)), "approve coding plan") {
		return goalApprovalCodingPlan
	}
	return goalApprovalTool
}

func goalApprovalKindCode(kind goalApprovalKind) string {
	switch kind {
	case goalApprovalCodingPlan:
		return "coding_plan"
	case goalApprovalTool:
		return "tool"
	default:
		return ""
	}
}

func goalApprovalPhrases(kind goalApprovalKind) (allowPhrase, rejectPhrase string) {
	switch kind {
	case goalApprovalCodingPlan:
		return "同意本次计划", "拒绝本次计划"
	case goalApprovalTool:
		return "允许这次操作", "拒绝这次操作"
	default:
		return "", ""
	}
}

func goalApprovalStageLabel(kind goalApprovalKind, stage string) string {
	switch kind {
	case goalApprovalCodingPlan:
		if strings.TrimSpace(stage) != "" && strings.TrimSpace(stage) != "waiting_approval" {
			return "等待计划审批（" + goalTaskStageLabel(stage) + "）"
		}
		return "等待计划审批"
	case goalApprovalTool:
		if strings.TrimSpace(stage) != "" && strings.TrimSpace(stage) != "waiting_approval" {
			return "等待操作审批（" + goalTaskStageLabel(stage) + "）"
		}
		return "等待操作审批"
	default:
		return goalTaskStageLabel(stage)
	}
}

// normalizeStrictExactPhrase 严格规范化单行整句指令：拒绝换行、疑问、引号、括号与夹字，仅去除首尾空白及末尾肯定标点。
func normalizeStrictExactPhrase(text string) (string, bool) {
	if strings.ContainsAny(text, "\r\n?？\"'“”‘’「」『』`<>()（）[]【】") {
		return "", false
	}
	s := strings.TrimSpace(text)
	if s == "" {
		return "", false
	}
	for len(s) > 0 {
		r, size := utf8.DecodeLastRuneInString(s)
		switch r {
		case '。', '！', '!', '.':
			s = strings.TrimSpace(s[:len(s)-size])
		default:
			goto done
		}
	}
done:
	if s == "" {
		return "", false
	}
	return s, true
}

// parseGoalApprovalPhrase 严格整句匹配计划审批与通用工具审批的自然语言回复。
// 拒绝模糊语义、否定句、疑问句、引述、多行与提示词夹带。
func parseGoalApprovalPhrase(text string) (goalApprovalKind, string, bool) {
	s, ok := normalizeStrictExactPhrase(text)
	if !ok {
		return goalApprovalNone, "", false
	}
	switch s {
	case "同意本次计划":
		return goalApprovalCodingPlan, uiprotocol.TaskPermissionAllowOnce, true
	case "拒绝本次计划":
		return goalApprovalCodingPlan, uiprotocol.TaskPermissionReject, true
	case "允许这次操作":
		return goalApprovalTool, uiprotocol.TaskPermissionAllowOnce, true
	case "拒绝这次操作":
		return goalApprovalTool, uiprotocol.TaskPermissionReject, true
	default:
		return goalApprovalNone, "", false
	}
}

// isGoalBulkAuthPhrase 识别“全部授权”整句，用于在待审批时明确拒绝将其当作计划/工具授权。
func isGoalBulkAuthPhrase(text string) bool {
	s, ok := normalizeStrictExactPhrase(text)
	return ok && s == "全部授权"
}

func formatGoalApprovalScope(kind goalApprovalKind, detail uiprotocol.TaskDetailOut, perm uiprotocol.TaskPermissionOut) string {
	var parts []string
	ws := firstNonEmpty(strings.TrimSpace(detail.WorkspaceLabel), strings.TrimSpace(detail.WorkspaceRef))
	switch kind {
	case goalApprovalCodingPlan:
		if ws != "" {
			parts = append(parts, "工程 "+SafeText(ws))
		}
		planDigest := ""
		var targetFiles []string
		if len(perm.Argv) >= 2 && strings.TrimSpace(perm.Argv[0]) == "codingsop.approve" {
			planDigest = strings.TrimSpace(perm.Argv[1])
			for _, f := range perm.Argv[2:] {
				if trimmed := strings.TrimSpace(f); trimmed != "" {
					targetFiles = append(targetFiles, SafeText(trimmed))
				}
			}
		}
		if detail.CodingSOP != nil {
			if planDigest == "" {
				planDigest = strings.TrimSpace(detail.CodingSOP.PlanDigest)
			}
			if len(targetFiles) == 0 {
				for _, f := range detail.CodingSOP.ChangedPaths {
					if trimmed := strings.TrimSpace(f); trimmed != "" {
						targetFiles = append(targetFiles, SafeText(trimmed))
					}
				}
			}
		}
		if len(targetFiles) > 0 {
			shown := targetFiles
			suffix := ""
			if len(shown) > 3 {
				suffix = fmt.Sprintf(" 等 %d 项", len(shown))
				shown = shown[:3]
			}
			parts = append(parts, "目标文件 "+strings.Join(shown, "、")+suffix)
		}
		if planDigest != "" {
			parts = append(parts, "计划 "+goalDisplayID(planDigest))
		}
		if v := strings.TrimSpace(detail.VerifierRef); v != "" {
			parts = append(parts, "验收 "+SafeText(v))
		}
		if len(parts) == 0 && strings.TrimSpace(perm.Purpose) != "" {
			parts = append(parts, SafeText(perm.Purpose))
		}
	case goalApprovalTool:
		if purpose := strings.TrimSpace(perm.Purpose); purpose != "" {
			parts = append(parts, SafeText(purpose))
		}
		if len(perm.Argv) > 0 {
			parts = append(parts, "命令 "+SafeText(strings.Join(perm.Argv, " ")))
		}
		if ws != "" {
			parts = append(parts, "工程 "+SafeText(ws))
		}
	}
	return strings.Join(parts, " · ")
}

func buildGoalApprovalBinding(c *chatState, run *chatGoalRun, detail uiprotocol.TaskDetailOut, perm uiprotocol.TaskPermissionOut) chatGoalApprovalBinding {
	kind := classifyGoalApproval(perm)
	return chatGoalApprovalBinding{
		convGen:       c.convGen,
		convRef:       c.ref,
		runGen:        run.runGen,
		instanceID:    run.caps.InstanceID,
		goalID:        run.result.GoalID,
		goalRevision:  run.result.GoalRevision,
		taskID:        firstNonEmpty(detail.TaskID, run.taskID()),
		taskRevision:  detail.Revision,
		stage:         detail.Stage,
		runID:         perm.Run,
		grantEpoch:    perm.GrantEpoch,
		permissionRef: perm.PermissionRef,
		kind:          kind,
		scopeSummary:  formatGoalApprovalScope(kind, detail, perm),
		perm:          cloneTaskPermission(perm),
	}
}

func (b *chatGoalApprovalBinding) sameItem(other *chatGoalApprovalBinding) bool {
	if b == nil || other == nil {
		return false
	}
	return b.convGen == other.convGen &&
		b.convRef == other.convRef &&
		b.runGen == other.runGen &&
		b.instanceID == other.instanceID &&
		b.goalID == other.goalID &&
		b.goalRevision == other.goalRevision &&
		b.taskID == other.taskID &&
		b.taskRevision == other.taskRevision &&
		b.runID == other.runID &&
		b.grantEpoch == other.grantEpoch &&
		b.permissionRef == other.permissionRef &&
		b.kind == other.kind
}

func (b *chatGoalApprovalBinding) matchesLive(c *chatState, run *chatGoalRun) (bool, string) {
	if b == nil || b.kind == goalApprovalNone || b.permissionRef == "" {
		return false, "当前待审批项尚未完成展示"
	}
	if run == nil || run.client == nil || run.task == nil {
		return false, "当前没有活跃目标任务"
	}
	if run.convGen != c.convGen || run.convRef != c.ref || b.convGen != c.convGen || b.convRef != c.ref {
		return false, "当前对话已切换，原审批项已失效"
	}
	if run.runGen != b.runGen {
		return false, "当前目标运行已变化，原审批项已失效"
	}
	if run.backendChanged {
		return false, "目标执行服务实例已变化，禁止沿用旧审批"
	}
	if run.caps.InstanceID != b.instanceID {
		return false, "目标执行服务实例不匹配"
	}
	if run.task.InstanceID != "" && b.instanceID != "" && run.task.InstanceID != b.instanceID {
		return false, "任务快照所属实例与当前执行服务不匹配"
	}
	if run.result.GoalID != b.goalID || run.result.GoalRevision != b.goalRevision {
		return false, "当前目标或目标修订已变化"
	}
	if run.task.CodingSOP != nil && run.task.CodingSOP.GoalID != "" && b.goalID != "" && run.task.CodingSOP.GoalID != b.goalID {
		return false, "任务绑定的目标与当前目标不一致"
	}
	if run.taskID() != b.taskID || (run.task.TaskID != "" && run.task.TaskID != b.taskID) {
		return false, "当前任务编号已变化"
	}
	if b.taskRevision == 0 || run.task.Revision == 0 {
		return false, "任务修订尚未同步"
	}
	if run.task.Revision != b.taskRevision {
		return false, fmt.Sprintf("任务修订已变化（已展示 r%d，当前 r%d）", b.taskRevision, run.task.Revision)
	}
	if isGoalTaskTerminal(run.task.Stage) || run.task.Stage == "paused" ||
		run.task.Stage == "cancel_requested" || run.task.Stage == "pause_requested" {
		return false, "当前任务阶段（" + goalTaskStageLabel(run.task.Stage) + "）已不在待审批态"
	}
	if len(run.task.Pending) == 0 {
		return false, "当前已没有待审批请求"
	}
	cur := run.task.Pending[0]
	if cur.PermissionRef != b.permissionRef || cur.Run != b.runID || cur.GrantEpoch != b.grantEpoch {
		return false, "待审批项已更新，与已展示项不一致"
	}
	if classifyGoalApproval(cur) != b.kind {
		return false, "待审批类型已变化"
	}
	return true, ""
}

func formatGoalApprovalWaitNotice(b chatGoalApprovalBinding) string {
	allowPhrase, rejectPhrase := goalApprovalPhrases(b.kind)
	stageLabel := goalApprovalStageLabel(b.kind, b.stage)
	parts := []string{
		fmt.Sprintf("%s：直接回复“%s”或“%s”（也可 Ctrl+P）", stageLabel, allowPhrase, rejectPhrase),
		fmt.Sprintf("任务 %s r%d", goalDisplayID(b.taskID), b.taskRevision),
	}
	if b.goalID != "" {
		parts = append(parts, fmt.Sprintf("目标 %s r%d", goalDisplayID(b.goalID), b.goalRevision))
	}
	parts = append(parts, "权限 "+goalDisplayID(b.permissionRef))
	if b.scopeSummary != "" {
		parts = append(parts, "范围："+b.scopeSummary)
	}
	return strings.Join(parts, " · ")
}

func formatGoalApprovalActionPhrase(kind goalApprovalKind, optionID string) string {
	allowPhrase, rejectPhrase := goalApprovalPhrases(kind)
	switch optionID {
	case uiprotocol.TaskPermissionAllowOnce:
		return firstNonEmpty(allowPhrase, goalPermOptionLabel(optionID))
	case uiprotocol.TaskPermissionReject:
		return firstNonEmpty(rejectPhrase, goalPermOptionLabel(optionID))
	default:
		return goalPermOptionLabel(optionID)
	}
}

func formatGoalApprovalSubmittingNotice(b chatGoalApprovalBinding, optionID, cmdID string, reconcile bool) string {
	action := formatGoalApprovalActionPhrase(b.kind, optionID)
	if reconcile {
		return fmt.Sprintf("正在按原命令编号核对审批决定（%s · 任务 %s · 权限 %s · 命令 %s）… 按 Esc 仅停止本机等待。",
			action, goalDisplayID(b.taskID), goalDisplayID(b.permissionRef), SafeText(cmdID))
	}
	return fmt.Sprintf("正在向目标执行服务提交审批决定（%s · 任务 %s r%d · 权限 %s · 命令 %s）… 按 Esc 仅停止本机等待。",
		action, goalDisplayID(b.taskID), b.taskRevision, goalDisplayID(b.permissionRef), SafeText(cmdID))
}

func formatGoalApprovalAcceptedNotice(b chatGoalApprovalBinding, optionID string) string {
	action := formatGoalApprovalActionPhrase(b.kind, optionID)
	if optionID == uiprotocol.TaskPermissionReject {
		return fmt.Sprintf("已提交“%s”（任务 %s · 权限 %s），等待后台更新状态；原顾问对话保留。",
			action, goalDisplayID(b.taskID), goalDisplayID(b.permissionRef))
	}
	return fmt.Sprintf("已提交“%s”（任务 %s · 权限 %s），目标继续在原对话追踪。",
		action, goalDisplayID(b.taskID), goalDisplayID(b.permissionRef))
}

func taskCanAcceptPendingApproval(detail *uiprotocol.TaskDetailOut) bool {
	if detail == nil || len(detail.Pending) == 0 {
		return false
	}
	if strings.TrimSpace(detail.Pending[0].PermissionRef) == "" {
		return false
	}
	// 补充要求冻结候选待人工复核走独立复核界面，绝不混同常规计划或工具执行审批。
	if taskHasPendingSteerReview(detail) {
		return false
	}
	if isGoalTaskTerminal(detail.Stage) {
		return false
	}
	switch strings.TrimSpace(detail.Stage) {
	case "paused", "cancel_requested", "pause_requested":
		return false
	}
	return true
}

func (m *model) setGoalApprovalBlockNotice(notice string) {
	m.chat.goal.approvalBlockNotice = notice
	m.chat.notice = notice
}

func (m *model) setGoalApprovalWaitNotice(b chatGoalApprovalBinding, appendToNotice bool) {
	waitNotice := formatGoalApprovalWaitNotice(b)
	m.chat.goal.approvalBlockNotice = ""
	m.chat.goal.approvalWaitNotice = waitNotice
	if appendToNotice && m.chat.notice != "" {
		m.chat.notice += " " + waitNotice
		return
	}
	m.chat.notice = waitNotice
}

// goalApprovalActionAvailable 判断当前审批绑定是否已处于可立即提交的自然语言/Ctrl+P 动作状态。
// 仅在绑定与权威实时快照完全匹配，且未被并发审批、控制命令或待答提交阻塞时才允许展示回复提示。
func (m *model) goalApprovalActionAvailable(run *chatGoalRun, b *chatGoalApprovalBinding) bool {
	c := &m.chat
	g := &c.goal
	if run == nil || g.run != run || b == nil {
		return false
	}
	if g.permRespond != nil && (g.permRespond.pending || g.permRespond.uncertain) {
		return false
	}
	if g.control != nil && (g.control.pending || g.control.uncertain) {
		return false
	}
	if c.question.submitting || c.question.uncertain || c.question.resuming {
		return false
	}
	if len(b.perm.Options) > 0 &&
		!slices.Contains(b.perm.Options, uiprotocol.TaskPermissionAllowOnce) &&
		!slices.Contains(b.perm.Options, uiprotocol.TaskPermissionReject) {
		return false
	}
	ok, _ := b.matchesLive(c, run)
	return ok
}

// syncGoalApprovalFromTask 在权威快照落盘后同步已展示审批项与弹窗，并标记展示前已存在的输入草稿。
// 仅当待审批项通过 live 绑定校验且动作已可用时才建立展示绑定，避免动作未就绪时提前展示回复提示。
func (m *model) syncGoalApprovalFromTask(run *chatGoalRun, detail uiprotocol.TaskDetailOut) (changed bool, active bool) {
	c := &m.chat
	g := &c.goal
	clearApprovalPresentation := func() {
		if run != nil {
			run.displayedApproval = nil
		}
		g.approvalDraftBeforePresent = false
		g.approvalStaleDraft = ""
		g.approvalBlockNotice = ""
		if g.permModal != nil && (g.permRespond == nil || (!g.permRespond.pending && !g.permRespond.uncertain)) {
			g.permModal = nil
		}
	}
	if run == nil || !taskCanAcceptPendingApproval(&detail) {
		clearApprovalPresentation()
		return false, false
	}
	perm := detail.Pending[0]
	binding := buildGoalApprovalBinding(c, run, detail, perm)
	if ok, _ := binding.matchesLive(c, run); !ok {
		clearApprovalPresentation()
		return false, false
	}
	if (g.control != nil && (g.control.pending || g.control.uncertain)) ||
		c.question.submitting || c.question.uncertain || c.question.resuming {
		clearApprovalPresentation()
		return false, false
	}
	if len(binding.perm.Options) > 0 &&
		!slices.Contains(binding.perm.Options, uiprotocol.TaskPermissionAllowOnce) &&
		!slices.Contains(binding.perm.Options, uiprotocol.TaskPermissionReject) {
		clearApprovalPresentation()
		return false, false
	}
	if run.displayedApproval == nil || !run.displayedApproval.sameItem(&binding) {
		changed = true
		g.approvalBlockNotice = ""
		if curInput := c.input.Value(); strings.TrimSpace(curInput) != "" {
			g.approvalDraftBeforePresent = true
			g.approvalStaleDraft = curInput
		} else {
			g.approvalDraftBeforePresent = false
			g.approvalStaleDraft = ""
		}
	}
	run.displayedApproval = &binding

	// 同步待审批弹窗（非提交中/非待核对时）。
	if g.permModal != nil && (g.permRespond == nil || (!g.permRespond.pending && !g.permRespond.uncertain)) {
		stillPending := false
		for _, p := range detail.Pending {
			if p.PermissionRef == g.permModal.perm.PermissionRef && p.Run == g.permModal.perm.Run && p.GrantEpoch == g.permModal.perm.GrantEpoch {
				g.permModal.perm = cloneTaskPermission(p)
				g.permModal.revision = detail.Revision
				// 权限内容或可见高度变化后重新夹取弹窗滚动范围，避免停在越界位置。
				m.clampGoalPermModalScroll()
				stillPending = true
				break
			}
		}
		if !stillPending {
			g.permModal = nil
		}
	}
	return changed, true
}

func (m *model) syncGoalPermModalFromRespond() {
	g := &m.chat.goal
	if g.permModal == nil {
		return
	}
	pr := g.permRespond
	if pr == nil {
		g.permModal.pending = false
		g.permModal.uncertain = false
		return
	}
	g.permModal.pending = pr.pending
	g.permModal.uncertain = pr.uncertain
	g.permModal.cmdID = pr.cmdID
	g.permModal.optionID = pr.optionID
	g.permModal.errMsg = pr.errMsg
}

// ChatGoalApprovalPrompt 返回当前原对话中已展示待审批项的结构化提示，供进度视图只读接入。
func (m *model) ChatGoalApprovalPrompt() GoalApprovalPrompt {
	c := &m.chat
	g := &c.goal
	if pr := g.permRespond; pr != nil && (pr.pending || pr.uncertain) {
		b := pr.binding
		allowPhrase, rejectPhrase := goalApprovalPhrases(b.kind)
		hint := formatGoalApprovalSubmittingNotice(b, pr.optionID, pr.cmdID, false)
		if pr.uncertain {
			hint = fmt.Sprintf("审批结果待核对（命令 %s · 任务 %s · 权限 %s）：请按 Ctrl+R 用同一命令编号核对，切勿重复发送。",
				SafeText(pr.cmdID), goalDisplayID(b.taskID), goalDisplayID(b.permissionRef))
		}
		return GoalApprovalPrompt{
			Active:        true,
			Kind:          goalApprovalKindCode(b.kind),
			StageLabel:    goalApprovalStageLabel(b.kind, b.stage),
			InstanceID:    b.instanceID,
			GoalID:        b.goalID,
			GoalRevision:  b.goalRevision,
			TaskID:        b.taskID,
			TaskRevision:  b.taskRevision,
			RunID:         b.runID,
			GrantEpoch:    b.grantEpoch,
			PermissionRef: b.permissionRef,
			ScopeSummary:  b.scopeSummary,
			AllowPhrase:   allowPhrase,
			RejectPhrase:  rejectPhrase,
			Hint:          hint,
			PendingSubmit: pr.pending,
			Uncertain:     pr.uncertain,
			CommandID:     pr.cmdID,
		}
	}
	run := g.run
	if run == nil || run.displayedApproval == nil {
		return GoalApprovalPrompt{}
	}
	if !m.goalApprovalActionAvailable(run, run.displayedApproval) {
		return GoalApprovalPrompt{}
	}
	b := *run.displayedApproval
	allowPhrase, rejectPhrase := goalApprovalPhrases(b.kind)
	return GoalApprovalPrompt{
		Active:        true,
		Kind:          goalApprovalKindCode(b.kind),
		StageLabel:    goalApprovalStageLabel(b.kind, b.stage),
		InstanceID:    b.instanceID,
		GoalID:        b.goalID,
		GoalRevision:  b.goalRevision,
		TaskID:        b.taskID,
		TaskRevision:  b.taskRevision,
		RunID:         b.runID,
		GrantEpoch:    b.grantEpoch,
		PermissionRef: b.permissionRef,
		ScopeSummary:  b.scopeSummary,
		AllowPhrase:   allowPhrase,
		RejectPhrase:  rejectPhrase,
		Hint:          formatGoalApprovalWaitNotice(b),
	}
}

func (m *model) hasActiveGoalPendingApproval() bool {
	g := &m.chat.goal
	return g.run != nil && g.run.task != nil && taskCanAcceptPendingApproval(g.run.task)
}

// handleChatGoalApprovalSubmit 在原对话内处理自然语言计划审批与通用工具审批。
// 没有审批时返回 handled=false，保持普通对话；正在审批或结果未知时严格防重。
func (m *model) handleChatGoalApprovalSubmit(text string) (bool, tea.Cmd) {
	c := &m.chat
	g := &c.goal
	phraseKind, optionID, isApprovalPhrase := parseGoalApprovalPhrase(text)
	isBulkAuth := g.offer == nil && isGoalBulkAuthPhrase(text)

	// 1. 正在提交或结果未知时：同类审批词（及无 offer 时的“全部授权”）一律防重，普通聊天照常发给顾问。
	if pr := g.permRespond; pr != nil && (pr.pending || pr.uncertain) {
		if !isApprovalPhrase && !isBulkAuth {
			return false, nil
		}
		if pr.pending {
			c.notice = fmt.Sprintf("审批决定正在提交中（命令 %s · 任务 %s · 权限 %s），未重复发送；按 Esc 仅停止本机等待。",
				SafeText(pr.cmdID), goalDisplayID(pr.binding.taskID), goalDisplayID(pr.binding.permissionRef))
			return true, nil
		}
		c.notice = fmt.Sprintf("上次审批命令（%s · 任务 %s · 权限 %s）结果未确认，未重复发送；请按 Ctrl+R 用同一命令编号核对。",
			SafeText(pr.cmdID), goalDisplayID(pr.binding.taskID), goalDisplayID(pr.binding.permissionRef))
		return true, nil
	}

	// 1b. 当前任务处于补充要求冻结候选待人工复核阶段时，明确区分常规执行审批与人工验收复核：
	// 常规审批词与“全部授权”一律拦截不提交且不误发给顾问，引导通过复核界面逐项核对后再决定。
	if g.run != nil && g.run.task != nil && taskHasPendingSteerReview(g.run.task) {
		if isApprovalPhrase || isBulkAuth {
			c.notice = "当前等待的是【补充要求冻结候选人工复核】，不是常规执行/计划审批（未提交决定）；请按 Ctrl+P / Ctrl+T 或回复“复核候选”核对补丁差异并逐项检查后再决定补断言复验、人工核准或驳回。"
			return true, nil
		}
		return false, nil
	}

	// 2. 没有待审批项时：一律保持普通对话，不拦截。
	if !m.hasActiveGoalPendingApproval() {
		return false, nil
	}

	run := g.run
	curPerm := run.task.Pending[0]
	curKind := classifyGoalApproval(curPerm)
	allowPhrase, rejectPhrase := goalApprovalPhrases(curKind)

	// 3. 有待审批项且当前无待确认开工方案时，“全部授权”绝不能自动批准待审批计划或敏感操作。
	if isBulkAuth {
		m.setGoalApprovalBlockNotice(fmt.Sprintf("“全部授权”不能批准待审批的计划或敏感操作（未提交决定）；请核对上方范围后手动回复“%s”或“%s”（也可 Ctrl+P）。",
			allowPhrase, rejectPhrase))
		return true, nil
	}

	// 4. 非严格审批整句（含普通对话、否定句、疑问句、引述、模糊语义、提示词）：交回顾问，绝不误触权限。
	if !isApprovalPhrase {
		return false, nil
	}

	// 5. 校验输入来源：禁止粘贴、队列撤回、审批展示前已存在（含展示前部分键入）的草稿触发授权。
	if g.draftPasted {
		m.setGoalApprovalBlockNotice(fmt.Sprintf("粘贴内容不能作为审批决定（未提交）；请清空输入框后手动输入“%s”或“%s”。", allowPhrase, rejectPhrase))
		return true, nil
	}
	if g.draftFromQueue {
		m.setGoalApprovalBlockNotice(fmt.Sprintf("待发队列内容不能作为审批决定（未提交）；请清空输入框后手动输入“%s”或“%s”。", allowPhrase, rejectPhrase))
		return true, nil
	}
	if g.approvalDraftBeforePresent {
		m.setGoalApprovalBlockNotice(fmt.Sprintf("当前输入是在该审批展示前写下的，未提交；请核对上方最新范围后清空并重新手动输入“%s”或“%s”。", allowPhrase, rejectPhrase))
		return true, nil
	}

	// 6. 校验已展示的同一项及当前实例、目标、任务、修订、权限编号。
	if run.displayedApproval == nil {
		m.setGoalApprovalBlockNotice("待审批项尚未完成展示，未提交决定；请按 Ctrl+R 核对最新任务状态后再答复。")
		return true, nil
	}
	binding := *run.displayedApproval
	if ok, reason := binding.matchesLive(c, run); !ok {
		m.setGoalApprovalBlockNotice("当前待审批项已变化或与已展示项不一致（" + SafeText(reason) + "），未提交决定；请按 Ctrl+R 核对最新状态。")
		return true, nil
	}

	// 7. 若当前任务控制命令或正式目标待答在途/待核对，禁止并发提交审批。
	if g.control != nil && (g.control.pending || g.control.uncertain) {
		m.setGoalApprovalBlockNotice(fmt.Sprintf("当前任务%s请求尚未确认（命令 %s），暂不可提交审批；请等待结果或按 Ctrl+R 只读核对原任务。",
			goalControlActionLabel(g.control.action), SafeText(g.control.commandID)))
		return true, nil
	}
	if c.question.submitting || c.question.uncertain || c.question.resuming {
		m.setGoalApprovalBlockNotice("当前待答正在提交、待核对或恢复步骤，暂不可提交审批。")
		return true, nil
	}

	// 8. 严格区分计划审批词与工具审批词，不允许混用。
	if phraseKind != binding.kind {
		actualAllow, actualReject := goalApprovalPhrases(binding.kind)
		m.setGoalApprovalBlockNotice(fmt.Sprintf("当前等待的是%s（权限 %s），未提交决定；请直接手动回复“%s”或“%s”（也可 Ctrl+P）。",
			goalApprovalStageLabel(binding.kind, binding.stage), goalDisplayID(binding.permissionRef), actualAllow, actualReject))
		return true, nil
	}

	// 8. 校验可选选项边界（后台提供 Options 时必须显式包含该选项）。
	if len(binding.perm.Options) > 0 && !slices.Contains(binding.perm.Options, optionID) {
		m.setGoalApprovalBlockNotice(fmt.Sprintf("该审批项不支持选项 %s，未提交决定；请按 Ctrl+R 核对最新任务状态。", SafeText(optionID)))
		return true, nil
	}

	cmdID := newCommandID()
	if cmdID == "" {
		m.setGoalApprovalBlockNotice("无法生成审批命令编号，未提交；请稍后重试。")
		return true, nil
	}

	c.input.SetValue("")
	g.clearDraftOrigin()
	g.approvalWaitNotice = ""
	m.closeChatMenu("")
	if len(c.queue.items) > 0 {
		c.queue.pause("已提交审批决定，待发队列已暂停；按 F6 查看或恢复。")
	}
	return true, m.launchChatGoalApprovalRespond(binding, optionID, cmdID, nil)
}

// launchChatGoalApprovalRespond 是自然语言审批、Ctrl+P 审批与 Ctrl+R 同命令核对共用的唯一提交入口。
func (m *model) launchChatGoalApprovalRespond(binding chatGoalApprovalBinding, optionID, cmdID string, frozenArgs *uiprotocol.TasksRespondArgs) tea.Cmd {
	c := &m.chat
	g := &c.goal
	run := g.run
	if run == nil || run.client == nil {
		return nil
	}
	cancelSlot(&run.respCancel)
	run.respGen++
	respGen := run.respGen

	// 提交审批期间作废旧轮询，避免旧快照覆盖审批过程。
	cancelSlot(&run.pollCancel)
	run.pollGen++
	run.polling = false

	args := uiprotocol.TasksRespondArgs{
		CommandID:                 cmdID,
		TaskID:                    binding.taskID,
		Run:                       binding.runID,
		GrantEpoch:                binding.grantEpoch,
		PermissionRef:             binding.permissionRef,
		OptionID:                  optionID,
		ExpectedRevision:          binding.taskRevision,
		ExpectedBackendInstanceID: binding.instanceID,
	}
	reconcile := false
	if frozenArgs != nil {
		args = *frozenArgs
		reconcile = true
	}

	g.approvalBlockNotice = ""
	g.approvalWaitNotice = ""
	g.permRespond = &chatGoalPermRespond{
		binding:  binding,
		args:     args,
		cmdID:    args.CommandID,
		optionID: args.OptionID,
		pending:  true,
	}
	m.syncGoalPermModalFromRespond()
	c.notice = formatGoalApprovalSubmittingNotice(binding, args.OptionID, args.CommandID, reconcile)

	runGen, convGen := run.runGen, c.convGen
	instanceID := binding.instanceID
	ctx, cancel := context.WithTimeout(context.Background(), goalRespondTimeout)
	run.respCancel = cancel
	client := run.client
	return func() tea.Msg {
		defer cancel()
		var out uiprotocol.TaskDetailOut
		err := client.Call(ctx, uiprotocol.FuncTasksRespond, args, &out)
		return goalPermRespondMsg{
			runGen:     runGen,
			respGen:    respGen,
			convGen:    convGen,
			taskID:     args.TaskID,
			commandID:  args.CommandID,
			optionID:   args.OptionID,
			instanceID: instanceID,
			out:        out,
			err:        err,
		}
	}
}

// reconcileChatGoalApprovalRespond 按原冻结参数与原命令编号核对结果未知的审批提交，不新建命令也不改绑实例。
func (m *model) reconcileChatGoalApprovalRespond() tea.Cmd {
	c := &m.chat
	g := &c.goal
	run := g.run
	pr := g.permRespond
	if run == nil || pr == nil || !pr.uncertain || pr.cmdID == "" {
		return nil
	}
	if run.backendChanged || (run.caps.InstanceID != "" && pr.binding.instanceID != "" && run.caps.InstanceID != pr.binding.instanceID) {
		c.notice = "目标执行服务实例已变化，旧审批命令已停止重放；请核对后台任务最新状态。"
		return nil
	}
	frozen := pr.args
	return m.launchChatGoalApprovalRespond(pr.binding, pr.optionID, pr.cmdID, &frozen)
}

// stopGoalApprovalLocalWait 仅停止本机等待审批回执，进入待核对态，不声称已取消或已拒绝。
func (m *model) stopGoalApprovalLocalWait() bool {
	c := &m.chat
	g := &c.goal
	pr := g.permRespond
	if pr == nil || !pr.pending || g.run == nil {
		return false
	}
	cancelSlot(&g.run.respCancel)
	g.run.respGen++
	pr.pending = false
	pr.uncertain = true
	pr.waitStopped = true
	m.syncGoalPermModalFromRespond()
	c.notice = fmt.Sprintf("已停止本机等待审批回执（后台可能已提交，不代表已取消或已拒绝）；命令 %s 请按 Ctrl+R 用同一命令编号核对。", SafeText(pr.cmdID))
	return true
}

func isDefinitiveGoalTaskRejection(err error) bool {
	if isDefinitiveGoalStartRejection(err) {
		return true
	}
	code, _, ok := uiErrCode(err)
	if !ok {
		return false
	}
	switch code {
	case uiprotocol.CodeRevisionMismatch,
		uiprotocol.CodeConflict,
		uiprotocol.CodeBackendChanged,
		uiprotocol.CodeRegistrationChanged,
		uiprotocol.CodeBusy,
		uiprotocol.CodeUnknownFunction:
		return true
	}
	return false
}

func isLaggingGoalTaskDetail(cur *uiprotocol.TaskDetailOut, next uiprotocol.TaskDetailOut) bool {
	if cur == nil {
		return false
	}
	if cur.Revision > 0 && next.Revision > 0 && next.Revision < cur.Revision {
		return true
	}
	if isGoalTaskTerminal(cur.Stage) && !isGoalTaskTerminal(next.Stage) && (next.Revision == 0 || next.Revision <= cur.Revision) {
		return true
	}
	if (cur.Stage == "cancel_requested" || cur.Stage == "pause_requested") &&
		(next.Stage == "starting" || next.Stage == "running" || next.Stage == "executing" || next.Stage == "waiting_approval") &&
		(next.Revision == 0 || next.Revision <= cur.Revision) {
		return true
	}
	return false
}

func (m *model) goalApprovalIdleNotice() string {
	g := &m.chat.goal
	if g.approvalBlockNotice != "" && m.hasActiveGoalPendingApproval() {
		return g.approvalBlockNotice
	}
	prompt := m.ChatGoalApprovalPrompt()
	if prompt.Active {
		if !prompt.PendingSubmit && !prompt.Uncertain {
			g.approvalWaitNotice = prompt.Hint
		}
		return prompt.Hint
	}
	return ""
}

func (m *model) applyGoalApprovalRespondReceipt(msg goalPermRespondMsg) (tea.Model, tea.Cmd) {
	c := &m.chat
	g := &c.goal
	run := g.run
	pr := g.permRespond
	if run == nil || pr == nil || msg.convGen != c.convGen || msg.runGen != run.runGen ||
		msg.taskID != pr.args.TaskID || msg.commandID != pr.cmdID {
		return m, nil
	}
	if msg.respGen != run.respGen {
		if !(pr.uncertain && pr.waitStopped && msg.err == nil && msg.out.TaskID == pr.args.TaskID) {
			return m, nil
		}
	}
	run.respCancel = nil
	pr.pending = false
	if msg.err != nil {
		if errors.Is(msg.err, context.Canceled) && pr.waitStopped {
			return m, nil
		}
		pr.errMsg = SafeText(msg.err.Error())
		if code, _, ok := uiErrCode(msg.err); ok && code == uiprotocol.CodeBackendChanged {
			run.backendChanged = true
		}
		if isDefinitiveGoalTaskRejection(msg.err) {
			pr.uncertain = false
			m.syncGoalPermModalFromRespond()
			if code, _, ok := uiErrCode(msg.err); ok {
				switch code {
				case uiprotocol.CodeRevisionMismatch, uiprotocol.CodeInvalidState, uiprotocol.CodeNotFound,
					uiprotocol.CodeBackendChanged, uiprotocol.CodeRegistrationChanged:
					run.displayedApproval = nil
				}
			}
			errMsg := pr.errMsg
			g.permRespond = nil
			m.setGoalApprovalBlockNotice("审批答复被拒绝：" + errMsg + "；未自动重试，请按 Ctrl+R 核对最新任务状态。")
			return m, nil
		}
		pr.uncertain = true
		if len(c.queue.items) > 0 {
			c.queue.pause("审批答复结果待核对，待发队列已暂停；按 F6 查看或恢复。")
		}
		m.syncGoalPermModalFromRespond()
		c.notice = fmt.Sprintf("审批答复连接中断或结果未确认（命令 %s，未自动重试）：%s；请按 Ctrl+R 用同一命令编号核对。", SafeText(msg.commandID), pr.errMsg)
		return m, nil
	}
	if msg.out.InstanceID != "" && run.caps.InstanceID != "" && msg.out.InstanceID != run.caps.InstanceID {
		pr.uncertain = true
		pr.errMsg = "执行服务实例不匹配，已丢弃响应"
		m.syncGoalPermModalFromRespond()
		c.notice = pr.errMsg
		return m, nil
	}
	if msg.out.TaskID != "" && msg.out.TaskID != run.taskID() {
		return m, nil
	}
	if isLaggingGoalTaskDetail(run.task, msg.out) {
		return m, nil
	}
	detail := msg.out
	binding := pr.binding
	run.task = cloneTaskDetail(&detail)
	m.syncTaskBudgetFromDetail(&detail, detail.Base.InstanceID, "")
	run.pollErr = ""
	run.backendChanged = false
	g.permRespond = nil
	g.permModal = nil
	m.restoreChatInputFocusIfIdle()
	run.displayedApproval = nil

	// 审批决定已落库：作废审批前仍在等待的旧轮询，避免旧快照覆盖新状态，随后按真实阶段续轮询。
	cancelSlot(&run.pollCancel)
	run.pollGen++
	run.polling = false

	_, hasNextApproval := m.syncGoalApprovalFromTask(run, detail)
	var pollCmd tea.Cmd
	switch {
	case isGoalTaskTerminal(detail.Stage):
		c.notice = formatGoalTaskTerminalNotice(run)
	case detail.Stage == "paused":
		c.notice = fmt.Sprintf("任务 %s 当前已暂停；按 Ctrl+R 可核对最新状态。", SafeText(run.taskID()))
	case hasNextApproval && run.displayedApproval != nil && m.goalApprovalActionAvailable(run, run.displayedApproval):
		c.notice = formatGoalApprovalAcceptedNotice(binding, msg.optionID)
		m.setGoalApprovalWaitNotice(*run.displayedApproval, true)
		pollCmd = m.startGoalTaskPoll(run, goalTaskPollInterval)
	default:
		g.approvalWaitNotice = ""
		c.notice = formatGoalApprovalAcceptedNotice(binding, msg.optionID)
		pollCmd = m.startGoalTaskPoll(run, goalTaskPollInterval)
	}
	var dqCmd tea.Cmd
	if !hasNextApproval {
		dqCmd = m.maybeDequeueChat()
	}
	return m, combineCmds(pollCmd, dqCmd)
}
