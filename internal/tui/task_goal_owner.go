package tui

import (
	"fmt"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"
	"teda/internal/uiprotocol"
)

// taskGoalOwnerNew 表示任务表单选择“新建目标”，不绑定当前工程已有目标。
const taskGoalOwnerNew = -1

// boardAppendConflict 记录 G/add 追加在看板修订冲突后的恢复上下文。
// 只锁定同一实例的同一目标：不自动合并追加内容，也不改投其他目标或新建目标；
// 原确认命令已经退役，用户核对最新修订后必须明确重新确认才会再发一次。
type boardAppendConflict struct {
	goalID      string
	oldRevision uint64
	oldText     string
	newRevision uint64
	newText     string
	addition    string
	busyReason  string
	loading     bool
	loadErr     string
}

// taskGoalOwner 是当前工程看板里可被任务表单显式绑定并启动的编码套件目标。
type taskGoalOwner struct {
	goalID   string
	revision uint64
	title    string
	text     string
}

// codingGoalOwners 从当前工程看板数据里挑出可启动的编码套件目标。
// 只按目标编号去重，不按标题合并，也不回退到第一个目标。
func codingGoalOwners(goals []uiprotocol.BoardGoal) []taskGoalOwner {
	owners := make([]taskGoalOwner, 0, len(goals))
	seen := make(map[string]bool, len(goals))
	for _, g := range goals {
		id := strings.TrimSpace(g.ID)
		if id == "" || seen[id] || !isCodingSuiteBinding(g.Suite) {
			continue
		}
		if g.Status != "active" {
			continue
		}
		seen[id] = true
		owners = append(owners, taskGoalOwner{
			goalID:   id,
			revision: g.Revision,
			title:    strings.TrimSpace(g.Title),
			text:     firstNonEmpty(strings.TrimSpace(g.Objective), strings.TrimSpace(g.Title)),
		})
	}
	return owners
}

// defaultTaskGoalOwnerIdx 只把看板当前明确选中的编码目标作为默认归属；
// 其余情况默认新建，避免按标题或“唯一目标”静默合并。
func defaultTaskGoalOwnerIdx(owners []taskGoalOwner, preferID string) int {
	preferID = strings.TrimSpace(preferID)
	if preferID == "" {
		return taskGoalOwnerNew
	}
	for i := range owners {
		if owners[i].goalID == preferID {
			return i
		}
	}
	return taskGoalOwnerNew
}

// beginAppendConflict 在追加被后台以修订/状态冲突拒绝后启动恢复：
// 保留追加内容，回到原表单并重新加载同实例同目标的最新修订；原命令已退役，不会重放。
func (m *model) beginAppendConflict(goalID string, oldRevision uint64, oldText, addition string) tea.Cmd {
	goalID = strings.TrimSpace(goalID)
	m.tasks.appendConflict = &boardAppendConflict{
		goalID: goalID, oldRevision: oldRevision, oldText: oldText,
		addition: addition, loading: true,
	}
	if !m.tasks.projectEntry {
		// 任务详情入口的追加冲突同样回到带归属的原表单，只锁定同一目标。
		m.tasks.projectEntry, m.tasks.appendEntry = true, true
		m.tasks.goalOwners = codingGoalOwners(m.board.data.Goals)
		m.tasks.goalOwnerIdx = defaultTaskGoalOwnerIdx(m.tasks.goalOwners, goalID)
		m.tasks.draftGoal = addition
		m.applyTaskGoalOwner()
	}
	m.tasks.screen = taskScreenForm
	m.tasks.field = fieldProfile
	m.focusTaskField()
	m.status = fmt.Sprintf("目标 %s 状态或修订已变化（原 r%d）；追加内容已保留，正在重新加载同一目标的最新修订，未自动合并，也不会切换目标或新建。",
		SafeText(goalID), oldRevision)
	return m.startBoardGet(uiprotocol.BoardGetArgs{IncludeClosed: m.board.includeClosed}, false, 0)
}

// resolveAppendConflict 在同实例看板刷新后锁定原目标最新修订，供用户核对新旧差异后重新确认。
func (m *model) resolveAppendConflict() {
	c := m.tasks.appendConflict
	if c == nil {
		return
	}
	c.loading = false
	c.loadErr, c.busyReason = "", ""
	g, ok := m.boardGoalByID(c.goalID)
	if !ok {
		c.loadErr = "未在同实例看板中找到原目标 " + SafeText(c.goalID) + "；不会切换到其他目标或新建，请刷新后重试或按 Esc 取消。"
		m.status = c.loadErr
		return
	}
	c.newRevision = g.Revision
	c.newText = firstNonEmpty(strings.TrimSpace(g.Objective), strings.TrimSpace(g.Title))
	if reason, blocked := boardGoalAppendBlocked(g); blocked {
		c.busyReason = reason
		m.status = fmt.Sprintf("目标 %s 关联任务%s；不能直接追加目标正文。按 Enter 打开运行中调整，追加内容已保留；Esc 取消。",
			SafeText(c.goalID), reason)
		return
	}
	m.tasks.goalOwnerIdx = defaultTaskGoalOwnerIdx(m.tasks.goalOwners, c.goalID)
	if m.tasks.goalOwnerIdx == taskGoalOwnerNew {
		c.loadErr = "原目标 " + SafeText(c.goalID) + " 已不在可绑定的编码目标中；不会切换到其他目标或新建。"
		m.status = c.loadErr
		return
	}
	m.applyTaskGoalOwner()
	m.tasks.draftGoal = c.addition
	m.status = fmt.Sprintf("已重新加载同一目标 %s 的最新修订 r%d（原 r%d）；请核对下方新旧差异，逐项确认后按 Enter 进入确认；Esc 取消并保留追加内容。",
		SafeText(c.goalID), c.newRevision, c.oldRevision)
}

// appendConflictReady 报告冲突恢复是否已拿到同实例同目标的最新修订，可以进入新的确认。
func (m *model) appendConflictReady() (string, bool) {
	c := m.tasks.appendConflict
	if c == nil {
		return "", true
	}
	if c.loading {
		return "正在重新加载同一目标的最新修订，请稍候", false
	}
	if c.loadErr != "" {
		return c.loadErr, false
	}
	if c.busyReason != "" {
		return "目标关联任务" + c.busyReason + "，不能直接追加目标正文", false
	}
	if m.tasks.boardBinding == nil || m.tasks.boardBinding.goalID != c.goalID {
		return "目标归属已变化；不会切换到其他目标或新建，请按 Esc 取消后重试", false
	}
	if c.newRevision == 0 || m.tasks.boardBinding.goalRevision != c.newRevision {
		return "最新目标修订尚未核对一致，请刷新后重试", false
	}
	return "", true
}

// appendConflictAddition 返回冲突恢复必须保留的追加内容：工程表单用 draftGoal，任务详情用 addition。
func (m *model) appendConflictAddition() string {
	if m.tasks.projectEntry {
		return strings.TrimSpace(m.tasks.draftGoal)
	}
	return strings.TrimSpace(m.tasks.addition)
}

// appendConflictBaseText 从冻结参数还原用户追加时所依据的目标正文，供新旧差异核对。
func (m *model) appendConflictBaseText(args *uiprotocol.BoardApplyArgs) string {
	if args == nil {
		return ""
	}
	if b := m.tasks.boardBinding; b != nil && b.goalID == strings.TrimSpace(args.GoalID) && strings.TrimSpace(b.goalText) != "" {
		return strings.TrimSpace(b.goalText)
	}
	base := strings.TrimSpace(args.Objective)
	if add := strings.TrimSpace(m.appendConflictAddition()); add != "" && strings.HasSuffix(base, add) {
		base = strings.TrimSpace(strings.TrimSuffix(base, add))
	}
	return base
}

// boardGoalAppendBlocked 报告目标当前关联的编码任务是否仍在运行、待批或待复核；
// 已完成（终态）任务不阻塞按原流程追加。
func boardGoalAppendBlocked(g uiprotocol.BoardGoal) (string, bool) {
	ct := g.CurrentTask
	if ct == nil {
		return "", false
	}
	// 已完成（终态）任务即使关联被标记待核对，也允许按原流程追加目标正文。
	if isGoalTaskTerminal(strings.TrimSpace(ct.Stage)) {
		return "", false
	}
	status := strings.TrimSpace(ct.Status)
	switch {
	case ct.PendingApproval != nil, status == "pending_approval":
		return "正在等待审批", true
	case status == taskStagePendingReview:
		return "正在等待人工复核", true
	case status == "needs_reconcile":
		return "状态待核对", true
	}
	if strings.TrimSpace(ct.Stage) != "" {
		return "正在运行", true
	}
	return "", false
}

// refreshProjectGoalOwners 在看板数据变化后重建归属选项，并尽量保留用户当前选择。
func (m *model) refreshProjectGoalOwners() {
	if !m.tasks.projectEntry {
		return
	}
	// 冲突恢复期间即使还停在确认页，也要把同实例同目标的最新修订写回绑定；
	// 冻结命令不会被改写，用户仍需明确重新确认。
	if m.tasks.screen != taskScreenForm && m.tasks.appendConflict == nil {
		return
	}
	preferID := ""
	if m.tasks.goalOwnerIdx >= 0 && m.tasks.goalOwnerIdx < len(m.tasks.goalOwners) {
		preferID = m.tasks.goalOwners[m.tasks.goalOwnerIdx].goalID
	}
	m.tasks.goalOwners = codingGoalOwners(m.board.data.Goals)
	m.tasks.goalOwnerIdx = defaultTaskGoalOwnerIdx(m.tasks.goalOwners, preferID)
	m.applyTaskGoalOwner()
}

// applyTaskGoalOwner 按当前归属选择同步只读绑定与目标草稿。
func (m *model) applyTaskGoalOwner() {
	if !m.tasks.projectEntry {
		return
	}
	if m.tasks.goalOwnerIdx < 0 || m.tasks.goalOwnerIdx >= len(m.tasks.goalOwners) {
		m.tasks.goalOwnerIdx = taskGoalOwnerNew
		m.tasks.boardBinding = nil
		m.tasks.goal.SetValue(m.tasks.draftGoal)
		return
	}
	owner := m.tasks.goalOwners[m.tasks.goalOwnerIdx]
	m.tasks.boardBinding = &boardTaskBinding{
		goalID: owner.goalID, goalRevision: owner.revision,
		title: owner.title, goalText: owner.text,
	}
	m.tasks.goal.SetValue(owner.text)
}

// cycleTaskGoalOwner 在“新建目标”和当前工程已有编码目标之间切换归属。
func (m *model) cycleTaskGoalOwner(delta int) {
	if !m.tasks.projectEntry {
		return
	}
	if m.tasks.appendConflict != nil {
		// 自动恢复只锁定原目标；用户显式切换归属时安全退出冲突核对，追加内容保留为草稿。
		m.tasks.appendConflict = nil
		m.status = "已退出修订冲突核对，未发送任何内容；追加内容已保留，请核对新的目标归属后再确认。"
	}
	n := len(m.tasks.goalOwners)
	if n == 0 {
		m.tasks.goalOwnerIdx = taskGoalOwnerNew
		m.applyTaskGoalOwner()
		m.status = "当前工程没有可关联的编码目标。确认执行后将新建任务与目标。"
		return
	}
	pos := 0
	if m.tasks.goalOwnerIdx >= 0 {
		pos = m.tasks.goalOwnerIdx + 1
	}
	pos = (pos + delta + n + 1) % (n + 1)
	if pos == 0 {
		m.tasks.goalOwnerIdx = taskGoalOwnerNew
		m.applyTaskGoalOwner()
		m.status = "已选择在本工程新建任务。确认执行后将同时创建目标。"
		return
	}
	m.tasks.goalOwnerIdx = pos - 1
	m.applyTaskGoalOwner()
	owner := m.tasks.goalOwners[m.tasks.goalOwnerIdx]
	action := "按该目标当前内容启动编码任务，不追加"
	if m.tasks.appendEntry {
		action = "把 G/add 内容追加到该目标，再按新修订重新提交编码任务"
	}
	m.status = fmt.Sprintf("目标归属：已有目标 %s（r%d）；%s", SafeText(owner.goalID), owner.revision, action)
}

// taskGoalOwnerLine 返回表单里的归属摘要。
func (m *model) taskGoalOwnerLine() string {
	if m.tasks.goalOwnerIdx < 0 || m.tasks.goalOwnerIdx >= len(m.tasks.goalOwners) {
		return "新建任务（本工程）"
	}
	owner := m.tasks.goalOwners[m.tasks.goalOwnerIdx]
	intent := ""
	if m.tasks.appendEntry {
		intent = "，追加 G/add 内容"
	}
	return fmt.Sprintf("已有目标 %s（r%d%s）· %s", SafeText(owner.goalID), owner.revision, intent, SafeText(clip(owner.title, 36)))
}

// selectedCodingGoal 返回看板当前明确选中的编码套件目标；未选中或不是编码目标时不回退。
func (m *model) selectedCodingGoal() (goalID string, revision uint64, text string, ok bool) {
	if m.board.selectedKind != "goal" || strings.TrimSpace(m.board.selectedGoalID) == "" {
		return "", 0, "", false
	}
	g, found := m.boardGoalByID(m.board.selectedGoalID)
	if !found || !isCodingSuiteBinding(g.Suite) || g.Status != "active" {
		return "", 0, "", false
	}
	return g.ID, g.Revision, firstNonEmpty(strings.TrimSpace(g.Objective), strings.TrimSpace(g.Title)), true
}

// projectTopicID 只沿用看板当前明确选中目标的议题；没有明确选中时不挂到列表第一个议题，
// 由调用方新建议题，避免把新目标静默归入无关议题。
func (m *model) projectTopicID() string {
	if sel := strings.TrimSpace(m.board.selectedGoalID); sel != "" {
		if g, ok := m.boardGoalByID(sel); ok {
			if id := strings.TrimSpace(g.TopicID); id != "" {
				return id
			}
		}
	}
	return ""
}

// projectTopicTitle 在没有既有议题时用于新建议题。
func (m *model) projectTopicTitle() string {
	label := ""
	if m.tasks.options.Workspace != nil {
		label = strings.TrimSpace(m.tasks.options.Workspace.Label)
	}
	if label == "" {
		label = strings.TrimSpace(m.caps.WorkspaceLabel)
	}
	if label == "" && m.caps.Workspace != nil {
		label = strings.TrimSpace(m.caps.Workspace.Label)
	}
	return firstNonEmpty(label, "当前工程") + " 编码目标"
}

// taskGoalTitle 从目标正文提取首行作为持久目标题名，按 rune 与字节上限截断。
func taskGoalTitle(text string) string {
	return uiprotocol.TaskGoalTitle(text)
}

// hasBoundCodingGoalRef 报告当前任务是否带有看板编码目标引用（即使修订尚未解析）。
func (m *model) hasBoundCodingGoalRef() bool {
	return m.tasks.detail != nil && m.tasks.detail.CodingSOP != nil &&
		strings.TrimSpace(m.tasks.detail.CodingSOP.GoalID) != ""
}

// currentBoundCodingGoal 返回当前打开任务绑定的看板编码目标及其最新修订。
// 看板已载入时优先用看板数据，否则回退到任务详情里的目标修订。
func (m *model) currentBoundCodingGoal() (goalID string, revision uint64, text string, ok bool) {
	if m.tasks.detail == nil || m.tasks.detail.CodingSOP == nil {
		return "", 0, "", false
	}
	goalID = strings.TrimSpace(m.tasks.detail.CodingSOP.GoalID)
	if goalID == "" {
		return "", 0, "", false
	}
	taskRev, taskRevOK := parseCodingGoalRevisionRef(m.tasks.detail.CodingSOP.GoalRevision)
	if g, found := m.boardGoalByID(goalID); found {
		if taskRevOK && taskRev > g.Revision {
			// 看板快照早于任务提交：用任务侧更新的修订与正文，避免用旧正文覆盖新内容。
			return goalID, taskRev, strings.TrimSpace(m.tasks.detail.Goal), true
		}
		return goalID, g.Revision, firstNonEmpty(strings.TrimSpace(g.Objective), strings.TrimSpace(g.Title)), true
	}
	if taskRevOK {
		return goalID, taskRev, strings.TrimSpace(m.tasks.detail.Goal), true
	}
	return "", 0, "", false
}

// parseCodingGoalRevisionRef 解析 rN:sM 或 N 形式的编码目标修订引用。
func parseCodingGoalRevisionRef(raw string) (uint64, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, false
	}
	if strings.HasPrefix(raw, "r") {
		if rPart, _, found := strings.Cut(raw[1:], ":s"); found {
			rev, err := strconv.ParseUint(rPart, 10, 64)
			return rev, err == nil
		}
		rev, err := strconv.ParseUint(raw[1:], 10, 64)
		return rev, err == nil
	}
	rev, err := strconv.ParseUint(raw, 10, 64)
	return rev, err == nil
}
