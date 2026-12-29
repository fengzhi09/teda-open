package tui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"

	"teda/internal/uiprotocol"
)

const (
	// goalPlanTimeout 覆盖主机只读预览调用的有界期限。
	goalPlanTimeout = 30 * time.Second
	// goalStartTimeout 覆盖主机准备执行服务与调用 ui.goals.start 的有界期限。
	goalStartTimeout = 90 * time.Second
	// goalRespondTimeout 覆盖权限答复的有界期限。
	goalRespondTimeout = 30 * time.Second
)

// goalTaskPollInterval 是原对话持续轮询 ui.tasks.get 的间隔；作为变量仅便于测试缩短等待。
var goalTaskPollInterval = time.Second

// goalConfirmPhrases 沿用仓库已批准的肯定确认词表（仅严格整句匹配，不截取否定、引述或夹字）。
var goalConfirmPhrases = map[string]struct{}{
	"按方案开始":   {},
	"按这个方案开始": {},
	"按此方案开始":  {},
	"开始":      {},
	"开始吧":     {},
	"开工":      {},
	"开工吧":     {},
	"确认":      {},
	"确认开始":    {},
	"确认开工":    {},
	"确认执行":    {},
	"同意":      {},
	"同意，开始":   {},
	"同意，开始吧":  {},
	"同意,开始":   {},
	"同意,开始吧":  {},
	"执行":      {},
	"执行吧":     {},
	"全部授权":    {},
	"授权执行":    {},
	"授权你执行":   {},
	"可以，开始":   {},
	"可以，开始吧":  {},
	"可以,开始":   {},
	"可以,开始吧":  {},
	"好的，开始":   {},
	"好的，开始吧":  {},
	"好的,开始":   {},
	"好的,开始吧":  {},
	"好，开始":    {},
	"好，开始吧":   {},
	"好,开始":    {},
	"好,开始吧":   {},
	"行，开始":    {},
	"行，开始吧":   {},
	"行,开始":    {},
	"行,开始吧":   {},
}

// isGoalConfirmationPhrase 严格判定整句是否为仓库已批准的明确肯定确认词。
// 拒绝多行、疑问、引述、否定与前后夹字；仅允许首尾空白与末尾肯定标点。
func isGoalConfirmationPhrase(text string) bool {
	if strings.ContainsAny(text, "\r\n?？\"'“”‘’「」『』`") {
		return false
	}
	s := strings.TrimSpace(text)
	if s == "" {
		return false
	}
	for len(s) > 0 {
		r, size := utf8.DecodeLastRuneInString(s)
		switch r {
		case '。', '！', '!', '.', '~', '～':
			s = strings.TrimSpace(s[:len(s)-size])
		default:
			goto doneTrim
		}
	}
doneTrim:
	s = strings.ReplaceAll(s, "， ", "，")
	s = strings.ReplaceAll(s, ", ", ",")
	_, ok := goalConfirmPhrases[s]
	return ok
}

type goalStartPhase int

const (
	goalStartNone goalStartPhase = iota
	goalStartRunning
	goalStartUncertain
	goalStartFailed
)

type chatGoalPermModal struct {
	runGen    int
	taskID    string
	revision  uint64
	perm      uiprotocol.TaskPermissionOut
	idx       int // 0: allow_once, 1: reject
	scroll    int // 弹窗正文独立滚动偏移（从顶部起算）；底部操作提示固定不随正文滚动
	pending   bool
	uncertain bool
	cmdID     string
	optionID  string
	errMsg    string
}

type chatGoalRun struct {
	runGen            int
	convGen           int
	convRef           string
	offerID           string
	commandID         string
	client            caller
	caps              uiprotocol.CapabilitiesOut
	result            uiprotocol.GoalsStartOut
	task              *uiprotocol.TaskDetailOut
	boardGoal            *uiprotocol.BoardGoal
	boardGoalRev         uint64
	boardPolling         bool
	boardPollArmed       bool
	boardPollUnsupported bool
	boardPollGen         int
	boardPollCancel      context.CancelFunc
	boardPollErr         string
	boundSpecRev         uint64
	boundSuiteID         string
	boundDemandFP        string
	autoResumeWork       bool
	onGoalSynced      func(out uiprotocol.BoardOut, goal uiprotocol.BoardGoal, action string)
	polling           bool
	pollGen           int
	pollCancel        context.CancelFunc
	pollErr           string
	backendChanged    bool
	respGen           int
	respCancel        context.CancelFunc
	ctrlGen           int
	ctrlCancel        context.CancelFunc
	displayedApproval *chatGoalApprovalBinding
}

func (r *chatGoalRun) taskID() string {
	if r == nil {
		return ""
	}
	if r.task != nil && r.task.TaskID != "" {
		return r.task.TaskID
	}
	return r.result.TaskID
}

func (r *chatGoalRun) stage() string {
	if r == nil || r.task == nil {
		return ""
	}
	return r.task.Stage
}

func (r *chatGoalRun) workspaceID() string {
	if r == nil {
		return ""
	}
	return resolveWorkspaceID(r.caps, r.result.Workspace)
}

type chatGoalState struct {
	offer          *uiprotocol.ChatGoalOffer
	offerConvGen   int
	offerConvRef   string
	planLoading    bool
	planGen        int
	planCancel     context.CancelFunc
	plan           *GoalPlan
	planErr        string
	planErrOfferID string
	planStopped    bool

	startPhase       goalStartPhase
	startGen         int
	startCancel      context.CancelFunc
	startPlan        *GoalPlan
	startOfferID     string
	startCmdID       string
	startConvGen     int
	startConvRef     string
	startErr         string
	startWaitStopped bool

	consumedOffers map[string]bool

	run         *chatGoalRun
	nextRunID   int
	permModal   *chatGoalPermModal
	permRespond *chatGoalPermRespond
	control     *chatGoalControlState

	draftPasted                bool
	draftFromQueue             bool
	approvalDraftBeforePresent bool
	approvalStaleDraft         string
	approvalWaitNotice         string
	approvalBlockNotice        string
	choice                     chatGoalChoiceState
	// resourcesExpanded 控制“资源与能力建议”详情的本地展开/折叠；
	// 只影响本地视图，不写配置、不授权、不发模型，且新方案到达后自动回到折叠态。
	resourcesExpanded bool
}

type goalPlanMsg struct {
	gen          int
	convGen      int
	convRef      string
	offerID      string
	plan         GoalPlan
	err          error
	choiceApply  bool
	choiceTarget string
}

type goalStartMsg struct {
	gen       int
	convGen   int
	convRef   string
	offerID   string
	commandID string
	started   GoalStarted
	err       error
}

type goalTaskPollMsg struct {
	runGen     int
	pollGen    int
	convGen    int
	taskID     string
	instanceID string
	out        uiprotocol.TaskDetailOut
	err        error
}

type goalPermRespondMsg struct {
	runGen     int
	respGen    int
	convGen    int
	taskID     string
	commandID  string
	optionID   string
	instanceID string
	out        uiprotocol.TaskDetailOut
	err        error
}

func (g *chatGoalState) isOfferConsumed(offerID string) bool {
	return offerID != "" && g.consumedOffers != nil && g.consumedOffers[offerID]
}

func (g *chatGoalState) markOfferConsumed(offerID string) {
	if offerID == "" {
		return
	}
	if g.consumedOffers == nil {
		g.consumedOffers = map[string]bool{}
	}
	g.consumedOffers[offerID] = true
}

func (g *chatGoalState) clearDraftOrigin() {
	g.draftPasted = false
	g.draftFromQueue = false
	g.approvalDraftBeforePresent = false
	g.approvalStaleDraft = ""
	g.approvalBlockNotice = ""
	g.clearChoiceDraftOrigin()
}

func (m *model) chatGoalBlocksQueue() bool {
	g := &m.chat.goal
	return g.offer != nil || g.planLoading || g.choice.saving ||
		g.startPhase == goalStartRunning || g.startPhase == goalStartUncertain ||
		g.permModal != nil || m.hasActiveGoalPendingApproval() || m.hasActiveGoalPendingReview() ||
		(g.permRespond != nil && (g.permRespond.pending || g.permRespond.uncertain)) ||
		(g.control != nil && (g.control.pending || g.control.uncertain)) ||
		m.taskSteerBlocksQueue() || m.taskReviewBlocksQueue()
}

func (m *model) cancelChatGoals() {
	g := &m.chat.goal
	cancelSlot(&g.planCancel)
	g.planGen++
	g.planLoading = false
	m.cancelGoalChoice()
	cancelSlot(&g.startCancel)
	g.startGen++
	m.stopGoalRun()
	m.cancelChatAction()
}

func (m *model) resetChatGoals() {
	m.cancelChatGoals()
	g := &m.chat.goal
	nextID := g.nextRunID
	planGen := g.planGen
	startGen := g.startGen
	choiceGen := g.choice.gen
	*g = chatGoalState{
		planGen:   planGen,
		startGen:  startGen,
		nextRunID: nextID,
		choice:    chatGoalChoiceState{gen: choiceGen},
	}
}

func (m *model) clearPendingGoalOffer() {
	g := &m.chat.goal
	cancelSlot(&g.planCancel)
	g.planGen++
	m.clearPendingGoalChoice()
	g.offer = nil
	g.offerConvGen = 0
	g.offerConvRef = ""
	g.planLoading = false
	g.plan = nil
	g.planErr = ""
	g.planErrOfferID = ""
	g.planStopped = false
	// 新提议到达后资源建议详情回到折叠态，避免沿用上一份方案的展开状态造成误读。
	g.resourcesExpanded = false
	if g.startPhase == goalStartFailed {
		g.startPhase = goalStartNone
		g.startPlan = nil
		g.startOfferID = ""
		g.startCmdID = ""
		g.startErr = ""
	}
}

func (m *model) stopGoalRun() {
	g := &m.chat.goal
	if g.run != nil {
		cancelSlot(&g.run.pollCancel)
		g.run.pollGen++
		g.run.polling = false
		cancelSlot(&g.run.boardPollCancel)
		g.run.boardPollGen++
		g.run.boardPolling = false
		g.run.boardPollArmed = false
		cancelSlot(&g.run.respCancel)
		g.run.respGen++
		cancelSlot(&g.run.ctrlCancel)
		g.run.ctrlGen++
		g.run.displayedApproval = nil
		g.run = nil
	}
	g.permModal = nil
	g.permRespond = nil
	g.control = nil
	g.approvalDraftBeforePresent = false
	g.approvalStaleDraft = ""
	g.approvalWaitNotice = ""
	g.approvalBlockNotice = ""
	m.resetTaskSteer(taskSteerOriginChat)
	m.resetTaskSteerReview(taskSteerOriginChat)
	if m.chat.question.source == chatQuestionSourceGoal {
		m.resetChatQuestion()
	}
}

func cloneGoalOffer(src *uiprotocol.ChatGoalOffer) *uiprotocol.ChatGoalOffer {
	if src == nil {
		return nil
	}
	cp := *src
	cp.Draft.Constraints = append([]string(nil), src.Draft.Constraints...)
	cp.Draft.Acceptance = append([]string(nil), src.Draft.Acceptance...)
	cp.Steps = append([]string(nil), src.Steps...)
	if len(src.Assertions) > 0 {
		cp.Assertions = make([]uiprotocol.ChatGoalAssertion, len(src.Assertions))
		for i, a := range src.Assertions {
			cpA := a
			cpA.JSONPath = append([]string(nil), a.JSONPath...)
			if a.Value != nil {
				cpA.Value = append(json.RawMessage(nil), a.Value...)
			}
			cp.Assertions[i] = cpA
		}
	}
	return &cp
}

func cloneGoalPlan(src GoalPlan) GoalPlan {
	cp := src
	if cloned := cloneGoalOffer(&src.Offer); cloned != nil {
		cp.Offer = *cloned
	}
	cp.Summary = append([]string(nil), src.Summary...)
	cp.Gaps = append([]string(nil), src.Gaps...)
	cp.ExecutionChoice = cloneGoalExecutionChoice(src.ExecutionChoice)
	cp.StartArgs.Draft.Constraints = append([]string(nil), src.StartArgs.Draft.Constraints...)
	cp.StartArgs.Draft.Acceptance = append([]string(nil), src.StartArgs.Draft.Acceptance...)
	cp.StartArgs.ReadRefs = append([]string(nil), src.StartArgs.ReadRefs...)
	if src.StartArgs.Dimensions != nil {
		d := *src.StartArgs.Dimensions
		cp.StartArgs.Dimensions = &d
	}
	cp.Preview.Draft.Constraints = append([]string(nil), src.Preview.Draft.Constraints...)
	cp.Preview.Draft.Acceptance = append([]string(nil), src.Preview.Draft.Acceptance...)
	cp.Preview.Notes = append([]string(nil), src.Preview.Notes...)
	if src.Preview.Dimensions != nil {
		d := *src.Preview.Dimensions
		cp.Preview.Dimensions = &d
	}
	if src.Preview.Workspace != nil {
		w := *src.Preview.Workspace
		w.LegacyCandidates = append([]uiprotocol.LegacyWorkspaceRecord(nil), w.LegacyCandidates...)
		cp.Preview.Workspace = &w
	}
	if src.Preview.Scope != nil {
		scope := *src.Preview.Scope
		cp.Preview.Scope = &scope
	}
	if src.Preview.Suggestion != nil {
		s := *src.Preview.Suggestion
		s.ChannelNotes = append([]string(nil), s.ChannelNotes...)
		if len(src.Preview.Suggestion.Candidates) > 0 {
			s.Candidates = make([]uiprotocol.SuiteCandidate, len(src.Preview.Suggestion.Candidates))
			for i, cand := range src.Preview.Suggestion.Candidates {
				cCp := cand
				cCp.Sources = append([]string(nil), cand.Sources...)
				s.Candidates[i] = cCp
			}
		}
		s.Resources = cloneResourceSuggestions(src.Preview.Suggestion.Resources)
		cp.Preview.Suggestion = &s
	}
	if len(src.Preview.ManualOptions) > 0 {
		cp.Preview.ManualOptions = make([]uiprotocol.GoalsPreviewManualOption, len(src.Preview.ManualOptions))
		for i, opt := range src.Preview.ManualOptions {
			cpOpt := opt
			cpOpt.Required = append([]string(nil), opt.Required...)
			cpOpt.Effects = append([]string(nil), opt.Effects...)
			cpOpt.Agents = append([]string(nil), opt.Agents...)
			cp.Preview.ManualOptions[i] = cpOpt
		}
	}
	if src.Preview.Execution != nil {
		ex := *src.Preview.Execution
		ex.Profiles = append([]uiprotocol.TaskProfileOut(nil), ex.Profiles...)
		ex.Workspaces = append([]uiprotocol.TaskWorkspaceOut(nil), ex.Workspaces...)
		ex.Verifiers = append([]uiprotocol.TaskVerifierOut(nil), ex.Verifiers...)
		ex.Combinations = append([]uiprotocol.TaskCombinationOut(nil), ex.Combinations...)
		ex.Gaps = append([]string(nil), ex.Gaps...)
		cp.Preview.Execution = &ex
	}
	// 资源与能力建议是后台只读召回快照：深拷贝后仅用于展示，避免被界面或后续流程改写。
	cp.Preview.Resources = cloneResourceSuggestions(src.Preview.Resources)
	return cp
}

func cloneTaskDetail(src *uiprotocol.TaskDetailOut) *uiprotocol.TaskDetailOut {
	if src == nil {
		return nil
	}
	cp := *src
	cp.Runs = append([]uiprotocol.TaskRunOut(nil), src.Runs...)
	if len(src.Pending) > 0 {
		cp.Pending = make([]uiprotocol.TaskPermissionOut, len(src.Pending))
		for i, p := range src.Pending {
			pCp := p
			pCp.Argv = append([]string(nil), p.Argv...)
			pCp.Options = append([]string(nil), p.Options...)
			cp.Pending[i] = pCp
		}
	}
	cp.Artifacts = append([]uiprotocol.TaskArtifactOut(nil), src.Artifacts...)
	if src.Verification != nil {
		v := *src.Verification
		if src.Verification.MachinePassed != nil {
			mp := *src.Verification.MachinePassed
			v.MachinePassed = &mp
		}
		cp.Verification = &v
	}
	if src.CodingSOP != nil {
		s := *src.CodingSOP
		s.ChangedPaths = append([]string(nil), s.ChangedPaths...)
		s.Nodes = append([]uiprotocol.TaskCodingSOPNodeOut(nil), s.Nodes...)
		if len(s.Checks) > 0 {
			s.Checks = make([]uiprotocol.TaskCodingSOPCheckOut, len(src.CodingSOP.Checks))
			for i, chk := range src.CodingSOP.Checks {
				chkCp := chk
				chkCp.Findings = append([]string(nil), chk.Findings...)
				s.Checks[i] = chkCp
			}
		}
		cp.CodingSOP = &s
	}
	if src.Failure != nil {
		f := *src.Failure
		cp.Failure = &f
	}
	if src.Checkpoint != nil {
		ck := *src.Checkpoint
		cp.Checkpoint = &ck
	}
	if src.Steer != nil {
		cp.Steer = cloneTaskSteerState(src.Steer)
	}
	return &cp
}

// syncGoalOfferFromSnapshot 根据后台 ChatOut 快照同步正式提议状态，必要时自动发起只读 Plan。
// 返回值：是否有活跃正式提议接管了本轮空闲提示，以及需要调度的异步命令。
func (m *model) syncGoalOfferFromSnapshot(out uiprotocol.ChatOut) (bool, tea.Cmd) {
	c := &m.chat
	g := &c.goal
	if out.Stage != "idle" || out.GoalOffer == nil || strings.TrimSpace(out.GoalOffer.OfferID) == "" {
		m.clearPendingGoalOffer()
		if out.Stage == "idle" && out.Error == "" && c.workOfferID == "" && len(c.queue.items) == 0 {
			if idleNotice := firstNonEmpty(m.goalApprovalIdleNotice(), m.goalControlIdleNotice()); idleNotice != "" {
				c.notice = idleNotice
			}
		}
		return false, nil
	}
	offerID := strings.TrimSpace(out.GoalOffer.OfferID)
	if c.goalHost != nil {
		// 正式目标提议主线严禁回退到 workTurn。
		c.workOfferID = ""
	}
	if g.isOfferConsumed(offerID) {
		return false, nil
	}
	if g.offer != nil && g.offer.OfferID == offerID && g.offerConvGen == c.convGen && g.offerConvRef == c.ref {
		if g.choice.saving {
			return true, nil
		}
		if g.planLoading {
			c.notice = "顾问已给出正式目标提议，正在调用主机只读核实方案…（可继续输入补充，Esc 停止等待）"
			return true, nil
		}
		if g.plan != nil && g.plan.Offer.OfferID == offerID {
			if !g.plan.Ready && c.goalHost != nil {
				return true, m.startGoalPlan(*g.offer)
			}
			c.notice = m.goalPlanNotice(g.plan)
			return true, nil
		}
		if (g.planErr != "" || g.planStopped) && c.goalHost != nil {
			return true, m.startGoalPlan(*g.offer)
		}
		return true, nil
	}

	m.clearPendingGoalOffer()
	g.offer = cloneGoalOffer(out.GoalOffer)
	g.offerConvGen = c.convGen
	g.offerConvRef = c.ref
	if c.goalHost == nil {
		c.notice = "顾问已给出正式目标提议，但当前界面未接入目标宿主（GoalHost），暂无法预览或启动。"
		return true, nil
	}
	return true, m.startGoalPlan(*g.offer)
}

func (m *model) startGoalPlan(offer uiprotocol.ChatGoalOffer) tea.Cmd {
	c := &m.chat
	g := &c.goal
	host := c.goalHost
	if host == nil || strings.TrimSpace(offer.OfferID) == "" {
		return nil
	}
	cancelSlot(&g.planCancel)
	g.planGen++
	gen := g.planGen
	convGen, convRef := c.convGen, c.ref
	offerCopy := *cloneGoalOffer(&offer)
	g.planLoading = true
	g.planErr = ""
	g.planErrOfferID = ""
	g.planStopped = false
	ctx, cancel := context.WithTimeout(context.Background(), goalPlanTimeout)
	g.planCancel = cancel
	c.notice = "顾问已给出正式目标提议，正在调用主机只读核实方案、套件、工程与验收配置…（可继续输入，Esc 停止等待）"
	return func() tea.Msg {
		defer cancel()
		plan, err := host.Plan(ctx, offerCopy)
		return goalPlanMsg{
			gen:     gen,
			convGen: convGen,
			convRef: convRef,
			offerID: offerCopy.OfferID,
			plan:    plan,
			err:     err,
		}
	}
}

func (m *model) applyGoalPlanMsg(msg goalPlanMsg) (tea.Model, tea.Cmd) {
	if msg.choiceApply {
		return m.applyGoalChoiceMsg(msg)
	}
	c := &m.chat
	g := &c.goal
	if msg.gen != g.planGen || msg.convGen != c.convGen || msg.convRef != c.ref {
		return m, nil
	}
	if g.offer == nil || msg.offerID != g.offer.OfferID || g.isOfferConsumed(msg.offerID) {
		return m, nil
	}
	g.planLoading = false
	g.planCancel = nil
	if msg.err != nil {
		g.plan = nil
		g.planErr = SafeText(msg.err.Error())
		g.planErrOfferID = msg.offerID
		m.syncGoalChoiceDraftOrigin(nil, nil)
		c.notice = "主机核实方案失败：" + g.planErr + "；未启动任何目标，可按 Ctrl+R 重新核实或继续输入修订需求。"
		return m, nil
	}
	prevPlan := g.plan
	plan := cloneGoalPlan(msg.plan)
	if plan.Offer.OfferID == "" {
		plan.Offer = *cloneGoalOffer(g.offer)
	}
	if plan.Offer.OfferID != g.offer.OfferID {
		return m, nil
	}
	g.plan = &plan
	g.planErr = ""
	g.planErrOfferID = ""
	g.planStopped = false
	m.syncGoalChoiceDraftOrigin(prevPlan, g.plan)
	c.notice = m.goalPlanNotice(g.plan)
	return m, nil
}

func (m *model) goalPlanNotice(plan *GoalPlan) string {
	if plan == nil {
		return ""
	}
	if isPresalesGoalPlan(plan) {
		if plan.Ready {
			return "客服售前任务已核实。核对后请手动发送“确认执行”，或按 F8 调整顾客条件（禁止自动外发）。"
		}
		if _, legacyOnly := presalesGoalPlanGaps(plan); legacyOnly {
			return "已识别为客服售前草稿方案：按 F8 打开售前草稿工作台核对单店资料与顾客条件，再确认执行（主对话草稿已保留）。"
		}
		return "主机已核实客服售前方案，但存在单店资料或授权缺口，禁止用演示替换真实门店；可按 F8 核对或按 F2→s 管理单店资料。"
	}
	if !plan.Ready {
		if choiceNotice := goalChoicePlanNotice(plan); choiceNotice != "" {
			return choiceNotice
		}
		return "主机已核实方案，但存在配置或授权缺口，暂不可启动；可直接在原对话继续补充修订，或按 Ctrl+R 重新核实。"
	}
	if len(m.chat.queue.items) > 0 {
		return "任务已核实。核对后请手动发送“确认执行”。待发队列已暂停，按 F6 查看。"
	}
	return "任务已核实。核对后请手动发送“确认执行”，也可以继续补充或修改需求。"
}

// handleChatGoalSubmit 拦截与正式目标提议相关的自然语言提交。
// 返回 handled=true 表示本轮已被目标流程处理（触发 Start 或拦截误触发）；
// 返回 handled=false 表示应作为普通对话发送给顾问（例如继续补充或修订需求）。
func (m *model) handleChatGoalSubmit(text string) (bool, tea.Cmd) {
	c := &m.chat
	g := &c.goal
	if handled, cmd := m.handleChatGoalControlSubmit(text); handled {
		return true, cmd
	}
	if handled, cmd := m.handleChatGoalApprovalSubmit(text); handled {
		return true, cmd
	}
	if handled, cmd := m.handleChatGoalChoiceSubmit(text); handled {
		return true, cmd
	}
	if handled, cmd := m.handleChatTaskSteerReviewSubmit(text); handled {
		return true, cmd
	}
	if handled, cmd := m.handleChatGoalResourceSubmit(text); handled {
		return true, cmd
	}
	if handled, cmd := m.handleChatTaskSteerSubmit(text); handled {
		return true, cmd
	}
	isConfirm := isGoalConfirmationPhrase(text)

	if g.startPhase == goalStartRunning {
		if isConfirm {
			c.notice = fmt.Sprintf("持久目标启动正在处理中（命令 %s），未重复提交；按 Esc 仅停止本机等待。", SafeText(g.startCmdID))
			return true, nil
		}
		// 处理中允许继续输入补充提问；为避免与启动状态竞争，按普通消息发给顾问（不带 WorkOfferID）。
		return false, nil
	}
	if g.startPhase == goalStartUncertain {
		if isConfirm {
			c.notice = fmt.Sprintf("上次启动命令（%s）结果未确认（后台可能已提交），未重复提交；请按 Ctrl+R 按同一命令编号核对。", SafeText(g.startCmdID))
			return true, nil
		}
		return false, nil
	}

	if g.offer == nil || c.stage != "idle" || c.goalHost == nil {
		return false, nil
	}

	if !isConfirm {
		// 非明确确认句（包括否定、引述、疑问或修订补充）一律交回顾问继续修订，且不走 workTurn。
		m.clearPendingGoalOffer()
		return false, nil
	}

	// 以下均为整句匹配到已批准确认词的情形：逐项核验审阅状态与输入来源。
	if g.draftPasted {
		c.notice = "任务仍在等待手动确认。请清空粘贴的内容，手动输入“确认执行”并发送。"
		return true, nil
	}
	if g.draftFromQueue {
		c.notice = "任务仍在等待手动确认。请清空取自待发队列的内容，手动输入“确认执行”并发送。"
		return true, nil
	}
	if g.planLoading {
		c.notice = "正在核实方案，尚未完成展示；请等待主机核实结果展示后再确认，未启动目标。"
		return true, nil
	}
	if g.plan == nil || g.plan.Offer.OfferID != g.offer.OfferID {
		if g.planErr != "" {
			c.notice = "方案核实失败（" + g.planErr + "），暂不可确认启动；请按 Ctrl+R 重新核实，或继续输入修订需求。"
		} else {
			c.notice = "方案尚未完成核实展示，暂不可确认启动；请按 Ctrl+R 核实方案后再确认。"
		}
		return true, nil
	}
	if !g.plan.Ready {
		if isPresalesGoalPlan(g.plan) {
			if _, legacyOnly := presalesGoalPlanGaps(g.plan); legacyOnly {
				c.notice = "请按 F8 打开【客服售前草稿工作台】核对单店资料与顾客条件，再确认执行（已自动带入当前需求，不丢普通草稿）。"
				return true, nil
			}
			c.notice = "当前客服售前方案存在单店资料或授权缺口（禁止用演示替换真实门店），暂不可发起；请按 F2→s 管理单店资料或按 F8 核对。"
			return true, nil
		}
		c.notice = "当前方案存在未解决缺口，尚不可启动；请先在原对话继续补充或修订需求，或补齐配置后按 Ctrl+R 重新核实。"
		return true, nil
	}
	if c.pending != nil || c.polling || c.chatCancelling() {
		c.notice = "正在同步当前对话状态，请稍候再确认启动。"
		return true, nil
	}
	if g.isOfferConsumed(g.offer.OfferID) {
		c.notice = "该正式目标提议已提交，未重复启动。"
		return true, nil
	}

	cmdID := newCommandID()
	if cmdID == "" {
		c.notice = "无法生成运行命令编号，未启动目标；请稍后重试。"
		return true, nil
	}

	planCopy := cloneGoalPlan(*g.plan)
	offerID := g.offer.OfferID
	g.markOfferConsumed(offerID)
	m.clearPendingGoalOffer()
	c.input.SetValue("")
	g.clearDraftOrigin()
	m.closeChatMenu("")
	if len(c.queue.items) > 0 {
		c.queue.pause("已确认启动持久目标，待发队列已暂停；按 F6 查看或恢复。")
	}
	return true, m.launchGoalStart(planCopy, offerID, cmdID, false)
}

func (m *model) launchGoalStart(plan GoalPlan, offerID, cmdID string, reconcile bool) tea.Cmd {
	c := &m.chat
	g := &c.goal
	host := c.goalHost
	if host == nil || cmdID == "" {
		return nil
	}
	cancelSlot(&g.startCancel)
	g.startGen++
	gen := g.startGen
	convGen, convRef := c.convGen, c.ref
	planCopy := cloneGoalPlan(plan)
	g.startPhase = goalStartRunning
	g.startPlan = &planCopy
	g.startOfferID = offerID
	g.startCmdID = cmdID
	g.startConvGen = convGen
	g.startConvRef = convRef
	g.startErr = ""
	g.startWaitStopped = false
	c.scroll = 0
	if reconcile {
		c.notice = fmt.Sprintf("正在按原命令编号核对持久目标启动结果（命令 %s）… 可继续输入，Esc 仅停止本机等待。", SafeText(cmdID))
	} else {
		c.notice = fmt.Sprintf("已收到明确确认，正在准备并启动持久目标（命令 %s，仅覆盖本次已展示范围）… 可继续输入，Esc 仅停止本机等待。", SafeText(cmdID))
	}
	ctx, cancel := context.WithTimeout(context.Background(), goalStartTimeout)
	g.startCancel = cancel
	return func() tea.Msg {
		defer cancel()
		started, err := host.Start(ctx, planCopy, cmdID)
		return goalStartMsg{
			gen:       gen,
			convGen:   convGen,
			convRef:   convRef,
			offerID:   offerID,
			commandID: cmdID,
			started:   started,
			err:       err,
		}
	}
}

func isDefinitiveGoalStartRejection(err error) bool {
	code, _, ok := uiErrCode(err)
	if !ok {
		return false
	}
	switch code {
	case uiprotocol.CodeInvalidArgument,
		uiprotocol.CodeConsentRequired, uiprotocol.CodePlanMismatch, uiprotocol.CodePlanStale,
		uiprotocol.CodeAccessDenied, uiprotocol.CodeUnauthenticated,
		uiprotocol.CodeNotFound, uiprotocol.CodeInvalidState, uiprotocol.CodeCapabilityUnavailable:
		return true
	}
	return false
}

func (m *model) applyGoalStartMsg(msg goalStartMsg) (tea.Model, tea.Cmd) {
	c := &m.chat
	g := &c.goal
	if msg.convGen != c.convGen || msg.convRef != c.ref {
		return m, nil
	}
	if g.startPhase == goalStartNone || msg.commandID != g.startCmdID || msg.offerID != g.startOfferID {
		return m, nil
	}
	if msg.gen != g.startGen {
		// 仅当用户刚按 Esc 停止本机等待、且后台实际已返回真实成功结果时，才采纳该真实回执。
		if !(g.startWaitStopped && g.startPhase == goalStartUncertain && msg.err == nil && msg.started.Result.GoalID != "") {
			return m, nil
		}
	}
	g.startCancel = nil
	if msg.err != nil {
		if errors.Is(msg.err, context.Canceled) && g.startWaitStopped {
			return m, nil
		}
		errText := SafeText(msg.err.Error())
		g.startErr = errText
		if len(c.queue.items) > 0 {
			c.queue.pause("持久目标启动未确认，待发队列已暂停；按 F6 查看或恢复。")
		}
		if isDefinitiveGoalStartRejection(msg.err) {
			g.startPhase = goalStartFailed
			c.notice = fmt.Sprintf("持久目标启动被后台拒绝（命令 %s，未自动重发、未放回输入）：%s；可在原对话继续修订需求。", SafeText(msg.commandID), errText)
			return m, nil
		}
		g.startPhase = goalStartUncertain
		c.notice = fmt.Sprintf("持久目标启动连接中断或结果未确认（命令 %s，后台可能已提交，未自动重发）：%s；请按 Ctrl+R 按同一命令编号核对。", SafeText(msg.commandID), errText)
		return m, nil
	}

	g.startPhase = goalStartNone
	g.startPlan = nil
	g.startErr = ""
	g.startWaitStopped = false
	g.markOfferConsumed(msg.offerID)

	// 严格隔离原顾问对话客户端与目标执行服务客户端，不覆盖 m.client / m.caps / m.chat.owned；
	// 同时把正式目标工作面（F2 看板、工具终端、任务执行、预算设置等）显式绑定到该受管实例，
	// 防止后续 F2 / 工具终端误向共享磁盘的初始预览实例 A 发请求。
	runClient := caller(m.client)
	runCaps := m.caps
	if msg.started.Client != nil {
		runClient = msg.started.Client
		runCaps = mergeCapabilitiesWorkspace(msg.started.Caps, msg.started.Result.Workspace)
		if runCaps.InstanceID == "" {
			runCaps.InstanceID = msg.started.Client.InstanceID()
		}
		if runCaps.InstanceID == "" {
			runCaps.InstanceID = strings.TrimSpace(msg.started.Result.InstanceID)
		}
	} else if msg.started.Caps.InstanceID != "" {
		runCaps = mergeCapabilitiesWorkspace(msg.started.Caps, msg.started.Result.Workspace)
	} else if msg.started.Result.Workspace != nil {
		runCaps = mergeCapabilitiesWorkspace(runCaps, msg.started.Result.Workspace)
	}

	m.bindBoardBackend(runClient, runCaps, msg.started.Result.Workspace)

	m.stopGoalRun()
	g.nextRunID++
	run := &chatGoalRun{
		runGen:    g.nextRunID,
		convGen:   c.convGen,
		convRef:   c.ref,
		offerID:   msg.offerID,
		commandID: firstNonEmpty(msg.started.Result.CommandID, msg.commandID),
		client:    runClient,
		caps:      runCaps,
		result:    msg.started.Result,
		task:      cloneTaskDetail(msg.started.Result.Task),
	}
	g.run = run
	m.syncChatQuestionContext()
	c.scroll = 0
	c.notice = formatGoalStartedNotice(run)
	if run.task != nil {
		if _, hasApproval := m.syncGoalApprovalFromTask(run, *run.task); hasApproval && run.displayedApproval != nil && m.goalApprovalActionAvailable(run, run.displayedApproval) {
			m.setGoalApprovalWaitNotice(*run.displayedApproval, false)
		}
	}

	var cmds []tea.Cmd
	if cmd := m.bindGoalQuestionAfterStart(run); cmd != nil {
		cmds = append(cmds, cmd)
	}
	if run.taskID() != "" && !isGoalTaskTerminal(run.stage()) && run.stage() != "paused" {
		if cmd := m.startGoalTaskPoll(run, goalTaskPollInterval); cmd != nil {
			cmds = append(cmds, cmd)
		}
	}
	return m, tea.Batch(cmds...)
}

func formatGoalStartedNotice(run *chatGoalRun) string {
	if run == nil {
		return ""
	}
	parts := []string{}
	if run.result.TopicID != "" {
		parts = append(parts, "议题 "+SafeText(run.result.TopicID))
	}
	if run.result.GoalID != "" {
		parts = append(parts, fmt.Sprintf("目标 %s(r%d)", SafeText(run.result.GoalID), run.result.GoalRevision))
	}
	if tid := run.taskID(); tid != "" {
		parts = append(parts, "任务 "+SafeText(tid))
	}
	prefix := "已启动持久目标"
	if run.result.Replayed {
		prefix = "已核对命中既有持久目标（幂等重放）"
	}
	tail := "原顾问对话已保留"
	if run.taskID() != "" && !isGoalTaskTerminal(run.stage()) {
		tail += "，正在原对话持续轮询 ui.tasks.get"
	}
	if len(parts) == 0 {
		return prefix + "；" + tail + "。"
	}
	return prefix + "：" + strings.Join(parts, " · ") + "；" + tail + "。"
}

func isGoalTaskTerminal(stage string) bool {
	switch strings.TrimSpace(stage) {
	case "succeeded", "failed", "verification_failed", "canceled", "cancelled":
		return true
	}
	return false
}

func (m *model) startGoalTaskPoll(run *chatGoalRun, delay time.Duration) tea.Cmd {
	if run == nil || run.client == nil || run.taskID() == "" || run.polling {
		return nil
	}
	cancelSlot(&run.pollCancel)
	run.pollGen++
	run.polling = true
	runGen, pollGen, convGen := run.runGen, run.pollGen, run.convGen
	taskID, instanceID, client := run.taskID(), run.caps.InstanceID, run.client
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	run.pollCancel = cancel
	return func() tea.Msg {
		defer cancel()
		if delay > 0 {
			select {
			case <-time.After(delay):
			case <-ctx.Done():
				return nil
			}
		}
		var out uiprotocol.TaskDetailOut
		err := client.Call(ctx, uiprotocol.FuncTasksGet, uiprotocol.TasksGetArgs{TaskID: taskID}, &out)
		return goalTaskPollMsg{
			runGen:     runGen,
			pollGen:    pollGen,
			convGen:    convGen,
			taskID:     taskID,
			instanceID: instanceID,
			out:        out,
			err:        err,
		}
	}
}

func (m *model) applyGoalTaskPollMsg(msg goalTaskPollMsg) (tea.Model, tea.Cmd) {
	c := &m.chat
	g := &c.goal
	run := g.run
	if run == nil || msg.runGen != run.runGen || msg.pollGen != run.pollGen ||
		msg.convGen != c.convGen || msg.taskID != run.taskID() {
		return m, nil
	}
	run.polling = false
	run.pollCancel = nil
	if msg.err != nil {
		run.pollErr = SafeText(msg.err.Error())
		if code, _, ok := uiErrCode(msg.err); ok && code == uiprotocol.CodeBackendChanged {
			run.backendChanged = true
			c.notice = "目标执行服务实例已变化，已停止轮询任务 " + SafeText(run.taskID()) + "（原顾问对话不受影响）；请核对后台状态。"
			return m, nil
		}
		if g.control != nil && g.control.uncertain {
			c.notice = fmt.Sprintf("只读核对原任务失败（%s）：%s；%s结果仍待核对，未重复执行，请稍后按 Ctrl+R 再核对。",
				SafeText(run.taskID()), run.pollErr, goalControlActionLabel(g.control.action))
			return m, nil
		}
		c.notice = "读取任务进展失败（" + SafeText(run.taskID()) + "）：" + run.pollErr + "；按 Ctrl+R 重新核对，原对话保留。"
		return m, nil
	}
	if msg.out.InstanceID != "" && run.caps.InstanceID != "" && msg.out.InstanceID != run.caps.InstanceID {
		run.pollErr = fmt.Sprintf("执行服务实例不匹配（预期 %s，收到 %s），已丢弃过期或异实例回执",
			SafeText(run.caps.InstanceID), SafeText(msg.out.InstanceID))
		c.notice = run.pollErr
		return m, nil
	}
	if msg.out.TaskID != "" && msg.out.TaskID != run.taskID() {
		return m, nil
	}
	if isLaggingGoalTaskDetail(run.task, msg.out) {
		if !isGoalTaskTerminal(run.stage()) && run.stage() != "paused" {
			return m, m.startGoalTaskPoll(run, goalTaskPollInterval)
		}
		return m, nil
	}
	run.pollErr = ""
	run.backendChanged = false
	prevStage := strings.TrimSpace(run.stage())
	prevTaskRev := uint64(0)
	if run.task != nil {
		prevTaskRev = run.task.Revision
	}
	detail := msg.out
	run.task = cloneTaskDetail(&detail)
	m.syncTaskBudgetFromDetail(&detail, detail.Base.InstanceID, "")

	controlReconciled := m.reconcileGoalControlFromPoll(run, detail)
	approvalChanged, hasApproval := m.syncGoalApprovalFromTask(run, detail)
	steerNotice, steerReconciled := m.reconcileTaskSteerFromTaskDetail(detail)
	if steerReconciled && !controlReconciled && steerNotice != "" {
		c.notice = steerNotice
		controlReconciled = true
	}
	reviewNotice, reviewSettled, _ := m.reconcileTaskReviewFromTaskDetail(detail)
	if reviewSettled && !controlReconciled && reviewNotice != "" {
		c.notice = reviewNotice
		controlReconciled = true
	}
	m.syncOpenTaskReviewFromTaskDetail(detail)

	var boardCmd tea.Cmd
	if run.caps.Board.Available && run.goalID() != "" && !run.boardPolling &&
		(strings.TrimSpace(detail.Stage) != prevStage || detail.Revision != prevTaskRev) {
		boardCmd = m.startGoalBoardSync(run, false)
	}

	if isGoalTaskTerminal(detail.Stage) {
		if !controlReconciled {
			if strings.TrimSpace(detail.Stage) == "canceled" || strings.TrimSpace(detail.Stage) == "cancelled" {
				c.notice = fmt.Sprintf("任务 %s 已停止（已取消 · 修订 r%d）；原顾问对话保留。", SafeText(run.taskID()), detail.Revision)
			} else {
				c.notice = formatGoalTaskTerminalNotice(run)
			}
		}
		return m, combineCmds(boardCmd, m.maybeDequeueChat())
	}
	if strings.TrimSpace(detail.Stage) == taskStagePendingReview {
		if !controlReconciled && prevStage != taskStagePendingReview {
			pres := DeriveTaskVerificationPresentation(&detail)
			switch {
			case pres.IsExpired:
				c.notice = fmt.Sprintf("任务 %s 人工复核审批已过期（%s，不可凭旧审批核准）：按 Ctrl+P / Ctrl+T 或回复“复核候选”补断言复验或驳回。",
					goalDisplayID(run.taskID()), pres.MachineSummary)
			case pres.MachinePassed != nil && !*pres.MachinePassed:
				c.notice = fmt.Sprintf("任务 %s 机器检查未通过（禁止人工核准转绿）：按 Ctrl+P / Ctrl+T 或回复“复核候选”核对差异或驳回。",
					goalDisplayID(run.taskID()))
			default:
				c.notice = fmt.Sprintf("任务 %s 原机器检查已通过，进入【待人工复核】（补充要求未核实，非常规执行审批）：按 Ctrl+P / Ctrl+T 或回复“复核候选”核对差异、补断言复验或人工核准/驳回。",
					goalDisplayID(run.taskID()))
			}
		}
		return m, combineCmds(m.startGoalTaskPoll(run, goalTaskPollInterval), boardCmd)
	}
	if strings.TrimSpace(detail.Stage) == "paused" {
		if !controlReconciled {
			c.notice = fmt.Sprintf("任务 %s 当前已暂停（修订 r%d）；回复“继续当前任务”可恢复，回复“停止当前任务”可取消，按 Ctrl+R 核对最新状态。",
				SafeText(run.taskID()), detail.Revision)
		}
		return m, combineCmds(boardCmd, m.maybeDequeueChat())
	}
	if strings.TrimSpace(detail.Stage) == "cancel_requested" {
		if !controlReconciled {
			c.notice = fmt.Sprintf("任务 %s 正在停止（修订 r%d），等待后台确认清理…", SafeText(run.taskID()), detail.Revision)
		}
		return m, combineCmds(m.startGoalTaskPoll(run, goalTaskPollInterval), boardCmd, m.maybeDequeueChat())
	}
	if strings.TrimSpace(detail.Stage) == "pause_requested" {
		if !controlReconciled {
			c.notice = fmt.Sprintf("任务 %s 正在暂停（修订 r%d），等待后台冻结检查点…", SafeText(run.taskID()), detail.Revision)
		}
		return m, combineCmds(m.startGoalTaskPoll(run, goalTaskPollInterval), boardCmd, m.maybeDequeueChat())
	}
	if hasApproval && run.displayedApproval != nil && g.permModal == nil &&
		m.goalApprovalActionAvailable(run, run.displayedApproval) {
		waitNotice := formatGoalApprovalWaitNotice(*run.displayedApproval)
		if controlReconciled {
			m.setGoalApprovalWaitNotice(*run.displayedApproval, true)
		} else if approvalChanged || prevStage == "paused" {
			m.setGoalApprovalWaitNotice(*run.displayedApproval, false)
		} else if g.approvalBlockNotice != "" && c.notice == g.approvalBlockNotice {
			// 保留审批阻塞/拒绝提示，后台轮询绝不覆盖原因与处理方式。
		} else if c.notice == "" || c.notice == g.approvalWaitNotice {
			g.approvalWaitNotice = waitNotice
			c.notice = waitNotice
		}
	} else if !hasApproval && !controlReconciled && g.approvalWaitNotice != "" && c.notice == g.approvalWaitNotice {
		g.approvalWaitNotice = ""
		if taskCanAcceptPendingApproval(&detail) {
			c.notice = "正在核对最新任务与审批状态；可按 Ctrl+R 立即核对。"
		} else {
			c.notice = fmt.Sprintf("任务 %s 当前阶段：%s（修订 r%d）。",
				SafeText(run.taskID()), goalTaskStageLabel(detail.Stage), detail.Revision)
		}
	} else if prevStage == "paused" && !controlReconciled {
		c.notice = fmt.Sprintf("任务 %s 已恢复运行（%s · 修订 r%d），已恢复轮询进展。",
			SafeText(run.taskID()), goalTaskStageLabel(detail.Stage), detail.Revision)
	}
	return m, combineCmds(m.startGoalTaskPoll(run, goalTaskPollInterval), boardCmd, m.maybeDequeueChat())
}

func goalTaskTerminalDetailLabel(t *uiprotocol.TaskDetailOut) string {
	if t == nil {
		return ""
	}
	label := goalTaskStageLabel(t.Stage)
	pres := DeriveTaskVerificationPresentation(t)
	if pres.HasResult && pres.HasReviewContext && pres.CompactSummary != "" {
		return label + " · " + pres.CompactSummary
	}
	return label
}

func formatGoalTaskTerminalNotice(run *chatGoalRun) string {
	if run == nil || run.task == nil {
		return ""
	}
	t := run.task
	tid := SafeText(run.taskID())
	label := goalTaskStageLabel(t.Stage)
	pres := DeriveTaskVerificationPresentation(t)
	failureReason := ""
	if t.Failure != nil {
		failureReason = strings.TrimSpace(t.Failure.Reason)
	}

	if pres.HasResult {
		switch pres.Category {
		case "human_approved":
			return fmt.Sprintf("任务 %s 已结束（%s · 人工核准，非全量机验；%s）；原顾问对话保留。",
				tid, label, pres.MachineSummary)
		case "machine_reverified":
			return fmt.Sprintf("任务 %s 已结束（%s · 补断言机器复验通过）；原顾问对话保留。", tid, label)
		case "human_rejected":
			origNote := ""
			if pres.MachinePassed != nil && *pres.MachinePassed {
				origNote = "；原机器检查已通过"
			}
			if reason := firstNonEmpty(failureReason, pres.Reason); reason != "" {
				return fmt.Sprintf("任务 %s 已结束（%s · 已驳回（人工复核驳回）%s）：%s；原顾问对话保留。",
					tid, label, origNote, SafeText(reason))
			}
			return fmt.Sprintf("任务 %s 已结束（%s · 已驳回（人工复核驳回）%s）；原顾问对话保留。", tid, label, origNote)
		case "reverify_failed":
			if reason := firstNonEmpty(failureReason, pres.Reason); reason != "" {
				return fmt.Sprintf("任务 %s 已结束（%s · 补断言机器复验未通过）：%s；原顾问对话保留。",
					tid, label, SafeText(reason))
			}
			return fmt.Sprintf("任务 %s 已结束（%s · 补断言机器复验未通过）；原顾问对话保留。", tid, label)
		case "expired":
			return fmt.Sprintf("任务 %s 已结束（%s · %s）；原顾问对话保留。", tid, label, pres.CompactSummary)
		}
	}

	if failureReason != "" {
		return fmt.Sprintf("任务 %s 已结束（%s）：%s；原顾问对话保留。", tid, label, SafeText(failureReason))
	}
	if pres.HasResult {
		switch pres.Category {
		case "machine_passed":
			return fmt.Sprintf("任务 %s 已结束（%s，验收：机器通过）；原顾问对话保留。", tid, label)
		case "machine_rejected":
			return fmt.Sprintf("任务 %s 已结束（%s，验收：机器未通过）；原顾问对话保留。", tid, label)
		case "superseded":
			return fmt.Sprintf("任务 %s 已结束（%s，复核：%s）；原顾问对话保留。", tid, label, pres.CompactSummary)
		default:
			if pres.CompactSummary != "" {
				return fmt.Sprintf("任务 %s 已结束（%s，验收：%s）；原顾问对话保留。", tid, label, pres.CompactSummary)
			}
		}
	}
	return fmt.Sprintf("任务 %s 已结束（%s）；原顾问对话保留。", tid, label)
}

// openChatGoalPermissionModal 在原对话内打开敏感操作审批确认页，使用目标执行服务的 Client/Caps。
func (m *model) openChatGoalPermissionModal() tea.Cmd {
	c := &m.chat
	g := &c.goal
	if c.question.submitting || c.question.uncertain || c.question.resuming {
		c.notice = "当前待答正在提交、待核对或恢复步骤，暂不可打开审批弹窗（答题不能代替审批）。"
		return nil
	}
	if g.run == nil {
		c.notice = "当前没有待审批的计划或敏感操作请求。"
		return nil
	}
	if m.review.uncertain && m.review.binding.origin == taskSteerOriginChat {
		return m.openTaskSteerReviewFromChat(false)
	}
	if g.run.task != nil && taskHasPendingSteerReview(g.run.task) {
		return m.openTaskSteerReviewFromChat(false)
	}
	if pr := g.permRespond; pr != nil && (pr.pending || pr.uncertain) {
		if c.question.focused {
			c.question.focused = false
			c.question.clearSensitive()
			c.question.blurInputs()
		}
		g.permModal = &chatGoalPermModal{
			runGen:    pr.binding.runGen,
			taskID:    pr.binding.taskID,
			revision:  pr.binding.taskRevision,
			perm:      cloneTaskPermission(pr.binding.perm),
			idx:       0,
			pending:   pr.pending,
			uncertain: pr.uncertain,
			cmdID:     pr.cmdID,
			optionID:  pr.optionID,
			errMsg:    pr.errMsg,
		}
		if pr.optionID == uiprotocol.TaskPermissionReject {
			g.permModal.idx = 1
		}
		c.help = false
		c.queue.open = false
		m.closeChatMenu("")
		if pr.pending {
			c.notice = formatGoalApprovalSubmittingNotice(pr.binding, pr.optionID, pr.cmdID, false)
		} else {
			c.notice = fmt.Sprintf("上次审批命令（%s）结果待核对，请按 Ctrl+R 按同一命令编号核对。", SafeText(pr.cmdID))
		}
		return nil
	}
	if g.run.task == nil || !taskCanAcceptPendingApproval(g.run.task) {
		c.notice = "当前没有待审批的计划或敏感操作请求。"
		return nil
	}
	if g.run.displayedApproval == nil {
		m.syncGoalApprovalFromTask(g.run, *g.run.task)
	}
	if g.run.displayedApproval == nil {
		c.notice = "当前待审批项尚未完成核对或暂不可提交；请按 Ctrl+R 核对最新任务状态。"
		return nil
	}
	if c.question.focused {
		c.question.focused = false
		c.question.clearSensitive()
		c.question.blurInputs()
	}
	perm := cloneTaskPermission(g.run.task.Pending[0])
	g.permModal = &chatGoalPermModal{
		runGen:   g.run.runGen,
		taskID:   g.run.taskID(),
		revision: g.run.task.Revision,
		perm:     perm,
		idx:      0,
	}
	m.syncGoalPermModalFromRespond()
	c.help = false
	c.queue.open = false
	m.closeChatMenu("")
	allowPhrase, rejectPhrase := goalApprovalPhrases(classifyGoalApproval(perm))
	c.notice = fmt.Sprintf("待审批确认：↑↓ 选择“允许一次”或“拒绝”，Enter 提交，Esc 返回原对话（也可直接在对话回复“%s”或“%s”）。", allowPhrase, rejectPhrase)
	return nil
}

func (m *model) handleChatGoalPermKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	c := &m.chat
	g := &c.goal
	pm := g.permModal
	if pm == nil {
		return m, nil
	}
	switch msg.String() {
	case "ctrl+c":
		return m, m.quit()
	case "esc":
		if m.stopGoalApprovalLocalWait() {
			return m, nil
		}
		g.permModal = nil
		m.restoreChatInputFocusIfIdle()
		if g.run != nil && g.run.displayedApproval != nil && m.goalApprovalActionAvailable(g.run, g.run.displayedApproval) {
			waitNotice := formatGoalApprovalWaitNotice(*g.run.displayedApproval)
			g.approvalBlockNotice = ""
			g.approvalWaitNotice = waitNotice
			c.notice = "未答复审批请求，已返回原对话；" + waitNotice
		} else {
			c.notice = "未答复权限请求；后台会继续等待（初始确认不自动授权）。"
		}
		return m, nil
	case "ctrl+r":
		if g.permRespond != nil && g.permRespond.uncertain {
			return m, m.reconcileChatGoalApprovalRespond()
		}
		if g.run != nil && !g.run.polling {
			return m, m.startGoalTaskPoll(g.run, 0)
		}
		return m, nil
	case "up", "down":
		if !pm.pending && !pm.uncertain {
			pm.idx = clampInt(pm.idx+stepDir(msg.String() == "up"), 0, 1)
		}
		return m, nil
	case "enter":
		if g.permRespond != nil && g.permRespond.pending {
			c.notice = fmt.Sprintf("权限答复正在提交中（命令 %s），请稍候；按 Esc 仅停止本机等待。", SafeText(g.permRespond.cmdID))
			return m, nil
		}
		if g.permRespond != nil && g.permRespond.uncertain {
			c.notice = fmt.Sprintf("上次权限答复命令（%s）结果未确认，请按 Ctrl+R 按同一命令编号核对，切勿重复提交。", SafeText(g.permRespond.cmdID))
			return m, nil
		}
		if g.control != nil && (g.control.pending || g.control.uncertain) {
			c.notice = fmt.Sprintf("当前任务%s请求尚未确认（命令 %s），暂不可提交审批；请等待结果或按 Ctrl+R 只读核对原任务。",
				goalControlActionLabel(g.control.action), SafeText(g.control.commandID))
			return m, nil
		}
		if c.question.submitting || c.question.uncertain || c.question.resuming {
			c.notice = "当前待答正在提交、待核对或恢复步骤，暂不可提交审批。"
			return m, nil
		}
		if g.run == nil || g.run.displayedApproval == nil {
			pm.errMsg = "待审批项尚未同步或已失效，请按 Ctrl+R 核对最新任务状态"
			c.notice = pm.errMsg
			return m, nil
		}
		binding := *g.run.displayedApproval
		if ok, reason := binding.matchesLive(c, g.run); !ok {
			pm.errMsg = SafeText(reason)
			c.notice = "待审批项已变化（" + pm.errMsg + "），未提交；请按 Ctrl+R 核对最新状态。"
			return m, nil
		}
		opt := permissionOptions()[clampInt(pm.idx, 0, 1)]
		cmdID := newCommandID()
		if cmdID == "" {
			c.notice = "无法生成权限答复命令编号，未提交；请稍后重试。"
			return m, nil
		}
		return m, m.launchChatGoalApprovalRespond(binding, opt, cmdID, nil)
	}
	// 普通字母键不构成同意或拒绝。
	return m, nil
}

func (m *model) applyGoalPermRespondMsg(msg goalPermRespondMsg) (tea.Model, tea.Cmd) {
	return m.applyGoalApprovalRespondReceipt(msg)
}

// handleChatRefresh 处理对话界面 Ctrl+R：
// - 启动结果待核对时，复用原命令 ID 重放核对 GoalHost.Start；
// - 权限答复待核对时，复用原命令 ID 核对 ui.tasks.respond；
// - 其余情况只读刷新对话快照、未完成/缺口方案预览以及已启动任务的 ui.tasks.get。
func (m *model) handleChatRefresh() tea.Cmd {
	c := &m.chat
	g := &c.goal
	if handled, cmd := m.handleChatActionRefresh(); handled {
		return cmd
	}
	if g.startPhase == goalStartUncertain && g.startPlan != nil && g.startCmdID != "" && c.goalHost != nil {
		return m.launchGoalStart(*g.startPlan, g.startOfferID, g.startCmdID, true)
	}
	if g.startPhase == goalStartRunning {
		c.notice = fmt.Sprintf("持久目标启动正在处理中（命令 %s），请稍候；按 Esc 仅停止本机等待。", SafeText(g.startCmdID))
		return nil
	}
	if g.choice.saving {
		c.notice = fmt.Sprintf("执行模型偏好（%s）正在保存并重核方案，请稍候；按 Esc 仅停止本机等待。", SafeText(g.choice.target))
		return nil
	}
	if g.permRespond != nil && g.permRespond.pending {
		c.notice = fmt.Sprintf("审批决定正在提交中（命令 %s），请稍候；按 Esc 仅停止本机等待。", SafeText(g.permRespond.cmdID))
		return nil
	}
	if g.permRespond != nil && g.permRespond.uncertain && g.run != nil {
		return m.reconcileChatGoalApprovalRespond()
	}
	if m.review.submitting && m.review.binding.origin == taskSteerOriginChat && m.review.pendingCmd != nil {
		c.notice = fmt.Sprintf("冻结候选复核正在提交中（核对号 %s），请稍候；按 Esc 仅停止本机等待。", goalDisplayID(m.review.pendingCmd.commandID))
		return nil
	}
	if m.review.uncertain && m.review.binding.origin == taskSteerOriginChat {
		return m.startTaskReviewReconcile()
	}
	if g.control != nil && g.control.pending {
		c.notice = fmt.Sprintf("任务%s请求正在提交中（命令 %s），请稍候；按 Esc 仅停止本机等待。",
			goalControlActionLabel(g.control.action), SafeText(g.control.commandID))
		return nil
	}
	if g.control != nil && g.control.uncertain && g.run != nil && g.run.taskID() != "" {
		// 控制回执断线/待核对时只读查询原任务，绝不重复执行控制命令。
		c.notice = fmt.Sprintf("正在只读核对原任务 %s 的最新状态（不重复执行%s）…",
			SafeText(g.run.taskID()), goalControlActionLabel(g.control.action))
		if !g.run.polling {
			return m.startGoalTaskPoll(g.run, 0)
		}
		return nil
	}
	var cmds []tea.Cmd
	if cmd := m.startChatPoll(); cmd != nil {
		cmds = append(cmds, cmd)
	}
	if g.offer != nil && !g.planLoading && c.goalHost != nil {
		if cmd := m.startGoalPlan(*g.offer); cmd != nil {
			cmds = append(cmds, cmd)
		}
	}
	if g.run != nil && g.run.taskID() != "" && !g.run.polling {
		if g.approvalBlockNotice != "" && c.notice == g.approvalBlockNotice {
			g.approvalBlockNotice = ""
			c.notice = fmt.Sprintf("正在只读核对原任务 %s 的最新状态…", SafeText(g.run.taskID()))
			g.approvalWaitNotice = c.notice
		}
		if cmd := m.startGoalTaskPoll(g.run, 0); cmd != nil {
			cmds = append(cmds, cmd)
		}
	}
	if g.run != nil && g.run.canBoardSync() {
		if cmd := m.startGoalBoardSync(g.run, true); cmd != nil {
			cmds = append(cmds, cmd)
		}
	}
	return tea.Batch(cmds...)
}

// handleChatGoalEsc 在 Esc 键按优先级处理：
// 1. 已打开的审批弹窗优先关闭（其余弹窗/菜单/输出焦点已由前置 Esc 链优先处理）；
// 2. 有正在发送/回复的顾问消息时交回 handleChatEsc 优先打断该顾问消息，不误停持久任务、不切换会话；
// 3. 目标启动等待、只读方案核实、在途审批等待与在途控制等待均只停止本机等待（不声称已停止）；
// 4. 对当前有焦点的进行中持久目标发起真实 ui.tasks.cancel 停止请求，保留原对话与草稿。
func (m *model) handleChatGoalEsc() (bool, tea.Cmd) {
	c := &m.chat
	g := &c.goal
	if g.permModal != nil {
		_, cmd := m.handleChatGoalPermKey(tea.KeyPressMsg{Code: tea.KeyEsc})
		return true, cmd
	}
	if handled, cmd := m.handleChatActionEsc(); handled {
		return true, cmd
	}
	// 有正在发送/回复/取消中的顾问消息时，让 chat_cancel.go 的 handleChatEsc 优先打断该顾问消息。
	if c.pending != nil || c.cancelReq != nil || (c.ref != "" && (c.polling || c.stage == "starting" || c.stage == "responding")) {
		return false, nil
	}
	if g.startPhase == goalStartRunning {
		cancelSlot(&g.startCancel)
		g.startGen++
		g.startPhase = goalStartUncertain
		g.startWaitStopped = true
		if len(c.queue.items) > 0 {
			c.queue.pause("已停止本机等待目标启动，待发队列已暂停；按 F6 查看或恢复。")
		}
		c.notice = fmt.Sprintf("已停止本机等待（后台可能已提交，不代表目标已取消）；命令 %s 结果未确认，请按 Ctrl+R 按同一命令编号核对。", SafeText(g.startCmdID))
		return true, nil
	}
	if g.planLoading {
		cancelSlot(&g.planCancel)
		g.planGen++
		g.planLoading = false
		g.planStopped = true
		c.notice = "已停止等待方案核实（只读预览未启动任何目标）；可按 Ctrl+R 重新核实，或继续输入修订需求。"
		return true, nil
	}
	if m.stopGoalChoiceLocalWait() {
		return true, nil
	}
	if m.stopGoalApprovalLocalWait() {
		return true, nil
	}
	if m.stopGoalControlLocalWait() {
		return true, nil
	}
	if handled, cmd := m.tryLaunchGoalControl(goalControlCancel, goalControlSourceEsc); handled {
		return true, cmd
	}
	return false, nil
}
