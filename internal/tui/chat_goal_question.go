package tui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"teda/internal/uiprotocol"
)

// goalBoardPollInterval 是原对话自动只读轮询正式目标看板状态（ui.board.get）的间隔；作为变量仅便于测试缩短等待。
var goalBoardPollInterval = time.Second

// ChatGoalQuestionBinding 是给后续客服/业务目标单元接入当前对话正式目标待答机制的最小绑定接口。
// 调用方把 ui.goals.start 回执（及所在后台 client/caps）交给 BindChatGoalQuestionFromStartReceipt，
// 即可在同一终端对话内复用五题型待答控件、身份修订校验、一次消费与核对刷新，不另建平行系统。
type ChatGoalQuestionBinding struct {
	Client       caller
	Caps         uiprotocol.CapabilitiesOut
	Result       uiprotocol.GoalsStartOut
	Goal         *uiprotocol.BoardGoal
	AutoResume   bool
	OnGoalSynced func(out uiprotocol.BoardOut, goal uiprotocol.BoardGoal, action string)
}

// ChatGoalQuestionStatus 描述当前对话已绑定正式目标待答的只读状态摘要，供视图或后续单元查询。
type ChatGoalQuestionStatus struct {
	Active           bool
	GoalID           string
	GoalRevision     uint64
	QuestionID       string
	QuestionRevision uint64
	Kind             string
	Focused          bool
	Submitting       bool
	Uncertain        bool
	Resuming         bool
	BackendChanged   bool
}

type chatGoalBoardSyncMsg struct {
	runGen     int
	pollGen    int
	convGen    int
	convRef    string
	goalID     string
	instanceID string
	manual     bool
	tick       bool
	out        uiprotocol.BoardOut
	err        error
}

type chatGoalQuestionApplyMsg struct {
	gen              int
	ctx              chatQuestionContext
	questionID       string
	questionRev      uint64
	questionKind     string
	cmdID            string
	action           string
	cancel           bool
	isSecret         bool
	continuePresales bool
	skipped          bool
	scoreValue       *float64
	out              uiprotocol.BoardOut
	err              error
}

type chatGoalQuestionResumeMsg struct {
	gen   int
	ctx   chatQuestionContext
	cmdID string
	out   uiprotocol.BoardOut
	err   error
}

func cloneBoardGoal(src *uiprotocol.BoardGoal) *uiprotocol.BoardGoal {
	if src == nil {
		return nil
	}
	cp := *src
	if src.Suite != nil {
		s := *src.Suite
		if src.Suite.Dimensions != nil {
			d := *src.Suite.Dimensions
			s.Dimensions = &d
		}
		cp.Suite = &s
	}
	cp.Constraints = append([]string(nil), src.Constraints...)
	cp.Acceptance = append([]string(nil), src.Acceptance...)
	cp.Notes = append([]string(nil), src.Notes...)
	if src.PendingQuestion != nil {
		pq := cloneBoardQuestion(src.PendingQuestion)
		cp.PendingQuestion = &pq
	}
	if src.CurrentTask != nil {
		ct := *src.CurrentTask
		if src.CurrentTask.PendingApproval != nil {
			pa := *src.CurrentTask.PendingApproval
			ct.PendingApproval = &pa
		}
		if src.CurrentTask.UpdatedAt != nil {
			t := *src.CurrentTask.UpdatedAt
			ct.UpdatedAt = &t
		}
		cp.CurrentTask = &ct
	}
	cp.PresalesDemand = clonePresalesDemandPtr(src.PresalesDemand)
	if src.PresalesCheck != nil {
		pc := *src.PresalesCheck
		pc.Conflicts = append([]uiprotocol.PresalesConflictOut(nil), src.PresalesCheck.Conflicts...)
		cp.PresalesCheck = &pc
	}
	if len(src.Deliveries) > 0 {
		cp.Deliveries = make([]uiprotocol.BoardDelivery, len(src.Deliveries))
		for i, d := range src.Deliveries {
			dCp := d
			dCp.Evidence = append([]uiprotocol.BoardEvidenceItem(nil), d.Evidence...)
			dCp.PendingChecks = append([]string(nil), d.PendingChecks...)
			dCp.Conflicts = append([]string(nil), d.Conflicts...)
			cp.Deliveries[i] = dCp
		}
	}
	if len(src.Scores) > 0 {
		cp.Scores = make([]uiprotocol.BoardScore, len(src.Scores))
		for i, s := range src.Scores {
			sCp := s
			if s.Value != nil {
				v := *s.Value
				sCp.Value = &v
			}
			cp.Scores[i] = sCp
		}
	}
	cp.Runs = append([]uiprotocol.BoardRun(nil), src.Runs...)
	return &cp
}

func cloneBoardDeliveryPtr(src *uiprotocol.BoardDelivery) *uiprotocol.BoardDelivery {
	if src == nil {
		return nil
	}
	cp := *src
	cp.Evidence = append([]uiprotocol.BoardEvidenceItem(nil), src.Evidence...)
	cp.PendingChecks = append([]string(nil), src.PendingChecks...)
	cp.Conflicts = append([]string(nil), src.Conflicts...)
	return &cp
}

func clonePresalesDemandPtr(src *uiprotocol.PresalesDemandOut) *uiprotocol.PresalesDemandOut {
	if src == nil {
		return nil
	}
	cp := *src
	if src.Fit != nil {
		fit := *src.Fit
		fit.Styles = slices.Clone(fit.Styles)
		fit.FallbackColors = slices.Clone(fit.FallbackColors)
		cp.Fit = &fit
	}
	if src.BudgetFen != nil {
		v := *src.BudgetFen
		cp.BudgetFen = &v
	}
	cp.Preferences = append([]string(nil), src.Preferences...)
	cp.Constraints = append([]string(nil), src.Constraints...)
	cp.Missing = append([]string(nil), src.Missing...)
	return &cp
}

func cloneGoalsStartPresalesPtr(src *uiprotocol.GoalsStartPresalesOut) *uiprotocol.GoalsStartPresalesOut {
	if src == nil {
		return nil
	}
	cp := *src
	cp.Demand = clonePresalesDemandPtr(src.Demand)
	if src.DeliveryCheck != nil {
		dc := *src.DeliveryCheck
		dc.Conflicts = append([]uiprotocol.PresalesConflictOut(nil), src.DeliveryCheck.Conflicts...)
		cp.DeliveryCheck = &dc
	}
	cp.Conflicts = append([]uiprotocol.PresalesConflictOut(nil), src.Conflicts...)
	cp.Materials.Gaps = append([]string(nil), src.Materials.Gaps...)
	if src.PendingQuestion != nil {
		pq := cloneBoardQuestion(src.PendingQuestion)
		cp.PendingQuestion = &pq
	}
	cp.Delivery = cloneBoardDeliveryPtr(src.Delivery)
	cp.Evidence = append([]uiprotocol.BoardEvidenceItem(nil), src.Evidence...)
	cp.PendingChecks = append([]string(nil), src.PendingChecks...)
	cp.Gaps = append([]string(nil), src.Gaps...)
	cp.NextActions = append([]string(nil), src.NextActions...)
	return &cp
}

func goalSuiteID(g uiprotocol.BoardGoal) string {
	if g.Suite == nil {
		return ""
	}
	return strings.TrimSpace(g.Suite.SuiteID)
}

func fingerprintBoardPresalesDemand(d *uiprotocol.PresalesDemandOut) string {
	if d == nil {
		return ""
	}
	type canonical struct {
		Fit            *uiprotocol.PresalesFitDemand `json:"fit,omitempty"`
		Operation      string                        `json:"operation,omitempty"`
		RequestedStore string                        `json:"requested_store,omitempty"`
		Currency       string                        `json:"currency,omitempty"`
		BudgetFen      *int64                        `json:"budget_fen,omitempty"`
		Limit          int                           `json:"limit,omitempty"`
		Occasion       string                        `json:"occasion,omitempty"`
		Preferences    []string                      `json:"preferences,omitempty"`
		Constraints    []string                      `json:"constraints,omitempty"`
		Missing        []string                      `json:"missing,omitempty"`
	}
	raw, err := json.Marshal(canonical{
		Fit:            d.Fit,
		Operation:      strings.TrimSpace(d.Operation),
		RequestedStore: strings.TrimSpace(d.RequestedStore),
		Currency:       strings.TrimSpace(d.Currency),
		BudgetFen:      d.BudgetFen,
		Limit:          d.Limit,
		Occasion:       strings.TrimSpace(d.Occasion),
		Preferences:    d.Preferences,
		Constraints:    d.Constraints,
		Missing:        d.Missing,
	})
	if err != nil {
		return ""
	}
	return string(raw)
}

// shouldContinuePresalesAnswer 严格核实当前待答是否属于可原子原地续跑的客服套件澄清题：
// 仅限已绑定女装售前客服套件且处于活跃状态目标的 single/multi/text 澄清题；
// 评分题、凭据题、取消操作及非售前目标绝不触发 continue_presales。
func shouldContinuePresalesAnswer(run *chatGoalRun, q uiprotocol.BoardQuestion) bool {
	if run == nil || run.client == nil || run.backendChanged {
		return false
	}
	suiteID := ""
	if run.boardGoal != nil {
		if isGoalClosedOrPausedStatus(run.boardGoal.Status) {
			return false
		}
		suiteID = goalSuiteID(*run.boardGoal)
	} else {
		suiteID = strings.TrimSpace(run.result.SuiteID)
	}
	if suiteID != uiprotocol.SuiteCustomerServiceID {
		return false
	}
	if q.Score != nil || q.Secret != nil {
		return false
	}
	if status := strings.ToLower(strings.TrimSpace(q.Status)); status != "" && status != "pending" {
		return false
	}
	if qGoalID := strings.TrimSpace(q.GoalID); qGoalID != "" && run.goalID() != "" && qGoalID != run.goalID() {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(q.Kind)) {
	case "single", "multi", "text":
		return true
	default:
		return false
	}
}

func boardGoalFromStartReceipt(res uiprotocol.GoalsStartOut) uiprotocol.BoardGoal {
	g := uiprotocol.BoardGoal{
		ID:           strings.TrimSpace(res.GoalID),
		TopicID:      strings.TrimSpace(res.TopicID),
		Revision:     res.GoalRevision,
		SpecRevision: res.GoalSpecRevision,
		Status:       "active",
		StatusLabel:  "进行中",
	}
	if strings.TrimSpace(res.SuiteID) != "" {
		g.Suite = &uiprotocol.BoardSuiteBinding{
			SuiteID:       strings.TrimSpace(res.SuiteID),
			SuiteRevision: strings.TrimSpace(res.SuiteRevision),
		}
	}
	if res.Presales != nil {
		g.PresalesDemand = clonePresalesDemandPtr(res.Presales.Demand)
		if res.Presales.DeliveryCheck != nil {
			pc := *res.Presales.DeliveryCheck
			pc.Conflicts = append([]uiprotocol.PresalesConflictOut(nil), res.Presales.DeliveryCheck.Conflicts...)
			g.PresalesCheck = &pc
		}
		if res.Presales.PendingQuestion != nil {
			pq := cloneBoardQuestion(res.Presales.PendingQuestion)
			if pq.GoalID == "" {
				pq.GoalID = g.ID
			}
			if pq.GoalRevision == 0 {
				pq.GoalRevision = g.Revision
			}
			g.PendingQuestion = &pq
		}
		if res.Presales.Delivery != nil {
			d := *cloneBoardDeliveryPtr(res.Presales.Delivery)
			if len(d.Evidence) == 0 && len(res.Presales.Evidence) > 0 {
				d.Evidence = append([]uiprotocol.BoardEvidenceItem(nil), res.Presales.Evidence...)
				if d.EvidenceCount == 0 {
					d.EvidenceCount = len(d.Evidence)
				}
			}
			if len(d.PendingChecks) == 0 && len(res.Presales.PendingChecks) > 0 {
				d.PendingChecks = append([]string(nil), res.Presales.PendingChecks...)
			}
			g.Deliveries = []uiprotocol.BoardDelivery{d}
		}
	}
	return g
}

func (r *chatGoalRun) goalID() string {
	if r == nil {
		return ""
	}
	if r.boardGoal != nil && strings.TrimSpace(r.boardGoal.ID) != "" {
		return strings.TrimSpace(r.boardGoal.ID)
	}
	return strings.TrimSpace(r.result.GoalID)
}

func (r *chatGoalRun) goalRevision() uint64 {
	if r == nil {
		return 0
	}
	rev := r.result.GoalRevision
	if r.boardGoalRev > rev {
		rev = r.boardGoalRev
	}
	if r.boardGoal != nil && r.boardGoal.Revision > rev {
		rev = r.boardGoal.Revision
	}
	return rev
}

func (r *chatGoalRun) canBoardSync() bool {
	if r == nil || r.client == nil || r.goalID() == "" || r.backendChanged {
		return false
	}
	return r.caps.Board.Available || r.result.Presales != nil || r.boardGoal != nil || r.autoResumeWork
}

func (m *model) currentChatGoalID() string {
	c := &m.chat
	run := c.goal.run
	if run == nil || run.convGen != c.convGen || run.convRef != c.ref {
		return ""
	}
	return run.goalID()
}

func (m *model) currentChatGoalInstanceID() string {
	c := &m.chat
	run := c.goal.run
	if run == nil || run.convGen != c.convGen || run.convRef != c.ref {
		return ""
	}
	return run.caps.InstanceID
}

func (m *model) currentChatGoalRevision() uint64 {
	c := &m.chat
	run := c.goal.run
	if run == nil || run.convGen != c.convGen || run.convRef != c.ref {
		return 0
	}
	return run.goalRevision()
}

// ChatGoalQuestionStatus 返回当前对话已绑定正式目标待答的只读状态摘要。
func (m *model) ChatGoalQuestionStatus() ChatGoalQuestionStatus {
	m.syncChatQuestionContext()
	q := &m.chat.question
	run := m.chat.goal.run
	st := ChatGoalQuestionStatus{
		GoalID:         m.currentChatGoalID(),
		GoalRevision:   m.currentChatGoalRevision(),
		Resuming:       q.resuming,
		BackendChanged: run != nil && run.backendChanged,
	}
	if q.source != chatQuestionSourceGoal {
		return st
	}
	st.Active = q.active()
	st.QuestionID = q.question.ID
	st.QuestionRevision = q.question.QuestionRevision
	st.Kind = q.question.Kind
	st.Focused = q.focused
	st.Submitting = q.submitting
	st.Uncertain = q.uncertain
	return st
}

// BindChatGoalQuestionFromStartReceipt 将正式目标提交回执（含客服 ui.goals.start 回执）绑定到当前对话待答机制。
// 同目标同实例时原地更新修订与待答，绝不另开新目标；切换目标或实例时自动作废旧待答、清零凭据并暂停跨目标队列。
func (m *model) BindChatGoalQuestionFromStartReceipt(binding ChatGoalQuestionBinding) tea.Cmd {
	c := &m.chat
	g := &c.goal
	goalID := strings.TrimSpace(binding.Result.GoalID)
	if goalID == "" && binding.Goal != nil {
		goalID = strings.TrimSpace(binding.Goal.ID)
	}
	if goalID == "" {
		return nil
	}

	runClient := binding.Client
	runCaps := mergeCapabilitiesWorkspace(binding.Caps, binding.Result.Workspace)
	if runClient == nil {
		if g.run != nil && g.run.client != nil && g.run.goalID() == goalID && g.run.convGen == c.convGen && g.run.convRef == c.ref {
			runClient = g.run.client
			if runCaps.InstanceID == "" {
				runCaps = mergeCapabilitiesWorkspace(g.run.caps, binding.Result.Workspace)
			}
		} else {
			runClient = m.boardClient()
			if runCaps.InstanceID == "" && !runCaps.Board.Available {
				runCaps = mergeCapabilitiesWorkspace(m.boardCaps(), binding.Result.Workspace)
			}
		}
	}
	if runCaps.InstanceID == "" {
		if cGetter, ok := runClient.(interface{ InstanceID() string }); ok {
			runCaps.InstanceID = cGetter.InstanceID()
		}
	}
	if runCaps.InstanceID == "" && binding.Result.InstanceID != "" {
		runCaps.InstanceID = binding.Result.InstanceID
	}

	m.bindBoardBackend(runClient, runCaps, binding.Result.Workspace)

	autoResume := binding.AutoResume || strings.TrimSpace(binding.Result.SuiteID) == uiprotocol.SuiteCustomerServiceID
	sameRun := g.run != nil &&
		g.run.convGen == c.convGen && g.run.convRef == c.ref &&
		g.run.goalID() == goalID &&
		!g.run.backendChanged &&
		(g.run.caps.InstanceID == "" || runCaps.InstanceID == "" || g.run.caps.InstanceID == runCaps.InstanceID) &&
		(g.run.workspaceID() == "" || resolveWorkspaceID(runCaps, binding.Result.Workspace) == "" || g.run.workspaceID() == resolveWorkspaceID(runCaps, binding.Result.Workspace))

	var run *chatGoalRun
	if sameRun {
		run = g.run
		run.client = runClient
		if runCaps.InstanceID != "" || runCaps.Board.Available {
			run.caps = runCaps
		}
		if binding.Result.GoalID != "" {
			run.result = binding.Result
		}
		if binding.Result.GoalRevision > run.boardGoalRev {
			run.boardGoalRev = binding.Result.GoalRevision
		}
		run.autoResumeWork = autoResume
		if binding.OnGoalSynced != nil {
			run.onGoalSynced = binding.OnGoalSynced
		}
	} else {
		prevGoalID := m.currentChatGoalID()
		m.stopGoalRun()
		g.nextRunID++
		res := binding.Result
		if res.GoalID == "" {
			res.GoalID = goalID
		}
		run = &chatGoalRun{
			runGen:         g.nextRunID,
			convGen:        c.convGen,
			convRef:        c.ref,
			commandID:      res.CommandID,
			client:         runClient,
			caps:           runCaps,
			result:         res,
			task:           cloneTaskDetail(res.Task),
			boardGoalRev:   res.GoalRevision,
			autoResumeWork: autoResume,
			onGoalSynced:   binding.OnGoalSynced,
		}
		g.run = run
		if prevGoalID != "" && prevGoalID != goalID && len(c.queue.items) > 0 {
			c.queue.pause("当前绑定目标已切换，待发队列已暂停（不会跨目标发送）；按 F6 处理。")
		}
		// 目标已切换：立即按归属上下文清理旧待答、清零敏感输入并暂停跨目标待发队列。
		m.syncChatQuestionContext()
	}

	var initialGoal uiprotocol.BoardGoal
	if binding.Goal != nil {
		initialGoal = *cloneBoardGoal(binding.Goal)
	} else {
		initialGoal = boardGoalFromStartReceipt(run.result)
	}
	if initialGoal.ID == "" {
		initialGoal.ID = goalID
	}
	if initialGoal.Revision == 0 {
		initialGoal.Revision = run.goalRevision()
	}
	m.syncGoalQuestionFromBoardGoal(run, initialGoal, "start_receipt")

	// 若尚未拿到完整 BoardGoal 投影或看板可用，则做一次只读 ui.board.get 核对最新修订与交付物参考；
	// 若已持有投影则按需挂起自动只读轮询以跟进跨端变更。
	if binding.Goal == nil && run.canBoardSync() {
		return m.startGoalBoardSync(run, false)
	}
	if m.shouldAutoPollGoalBoard(run) {
		return m.scheduleGoalBoardPoll(run)
	}
	return nil
}

// bindGoalQuestionAfterStart 在默认对话 GoalHost.Start 成功后衔接正式目标待答：
// 客服回执立即挂载自带待答并核对；编程目标仅当后台声明 Board.Available 时只读查一次 ui.board.get。
func (m *model) bindGoalQuestionAfterStart(run *chatGoalRun) tea.Cmd {
	if run == nil || run.goalID() == "" {
		return nil
	}
	if run.result.GoalRevision > run.boardGoalRev {
		run.boardGoalRev = run.result.GoalRevision
	}
	if run.result.SuiteID == uiprotocol.SuiteCustomerServiceID || run.result.Presales != nil {
		run.autoResumeWork = run.result.SuiteID == uiprotocol.SuiteCustomerServiceID
		initial := boardGoalFromStartReceipt(run.result)
		m.syncGoalQuestionFromBoardGoal(run, initial, "start_receipt")
		if run.canBoardSync() {
			return m.startGoalBoardSync(run, false)
		}
		return nil
	}
	if run.caps.Board.Available && run.client != nil && !run.backendChanged {
		return m.startGoalBoardSync(run, false)
	}
	return nil
}

// validateGoalQuestion 严格校验正式目标待答问题：支持五种题型，拒绝跨目标归属、非法结构、缺元信息凭据与伪审批。
func validateGoalQuestion(goalID string, goalRev uint64, q *uiprotocol.BoardQuestion, now time.Time) (terminalStatus string, rejectReason string, ok bool) {
	if q == nil {
		return "", "", false
	}
	if strings.TrimSpace(goalID) == "" {
		return "", "已拒绝非法目标待答：缺少有效目标编号。", false
	}
	if qGoalID := strings.TrimSpace(q.GoalID); qGoalID != "" && qGoalID != strings.TrimSpace(goalID) {
		return "", fmt.Sprintf("已拒绝跨目标待答问题：问题归属 %s 与当前目标 %s 不一致。", SafeText(qGoalID), SafeText(goalID)), false
	}
	if status := strings.ToLower(strings.TrimSpace(q.Status)); status != "" && status != "pending" {
		return status, "", false
	}
	if q.ExpiresAt != nil && !q.ExpiresAt.IsZero() && !q.ExpiresAt.After(now) {
		return "expired", "", false
	}
	kind := strings.ToLower(strings.TrimSpace(q.Kind))
	switch kind {
	case "single", "multi", "text", "score", "secret":
	default:
		return "", fmt.Sprintf("已拒绝不支持的目标题型（%s）：仅限单选、多选、自填、评分或受信凭据，不得伪装为审批或授权。",
			SafeText(firstNonEmpty(q.Kind, "未知"))), false
	}
	if strings.TrimSpace(q.ID) == "" || q.QuestionRevision == 0 {
		return "", "已拒绝非法目标待答：缺少有效的问题编号或修订号。", false
	}
	if strings.TrimSpace(SafeText(q.Prompt)) == "" {
		return "", "已拒绝非法目标待答：缺少问题说明。", false
	}
	if q.MinLength < 0 || q.MaxLength < 0 || (q.MaxLength > 0 && q.MinLength > q.MaxLength) {
		return "", "已拒绝非法目标待答：输入长度范围无效。", false
	}
	if q.MinSelect < 0 || q.MaxSelect < 0 || (q.MaxSelect > 0 && q.MinSelect > q.MaxSelect) {
		return "", "已拒绝非法目标待答：选项数量范围无效。", false
	}
	switch kind {
	case "single", "multi":
		if len(q.Options) == 0 {
			return "", "已拒绝非法目标待答：选择题缺少候选项。", false
		}
		seen := make(map[string]struct{}, len(q.Options))
		for _, opt := range q.Options {
			id := strings.TrimSpace(opt.ID)
			if id == "" || strings.TrimSpace(SafeText(opt.Label)) == "" {
				return "", "已拒绝非法目标待答：存在空选项编号或空选项名称。", false
			}
			if _, dup := seen[id]; dup {
				return "", fmt.Sprintf("已拒绝非法目标待答：存在重复选项编号 %s。", SafeText(id)), false
			}
			seen[id] = struct{}{}
		}
		if kind == "multi" {
			maxAvail := len(q.Options)
			if q.AllowCustom {
				maxAvail++
			}
			if q.MinSelect > maxAvail {
				return "", "已拒绝非法目标待答：最少选择数超过可选项总数。", false
			}
		}
	case "score":
		if q.Score == nil {
			return "", "已拒绝非法评分问题：缺少受信量表定义。", false
		}
		if q.Score.Min > q.Score.Max || q.Score.Step < 0 {
			return "", "已拒绝非法评分问题：量表范围或步长无效。", false
		}
	case "secret":
		if q.Secret == nil ||
			strings.TrimSpace(q.Secret.Kind) == "" ||
			strings.TrimSpace(q.Secret.ReceiverService) == "" ||
			strings.TrimSpace(q.Secret.Purpose) == "" ||
			q.Secret.TTLSeconds <= 0 {
			return "", "已拒绝非法凭据提问：缺少受信接收服务、用途或有效期说明，未展示输入且未提交。", false
		}
	}
	_ = goalRev
	return "", "", true
}

func isGoalClosedOrPausedStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "paused", "canceled", "cancelled", "completed", "closed":
		return true
	default:
		return false
	}
}

func goalClosedStatusLabel(status string) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "paused":
		return "已暂停"
	case "canceled", "cancelled":
		return "已取消"
	case "completed", "closed":
		return "已完成"
	default:
		return SafeText(status)
	}
}

func (m *model) hasGoalApprovalBlockingQuestion() bool {
	g := &m.chat.goal
	return g.permModal != nil || (g.permRespond != nil && (g.permRespond.pending || g.permRespond.uncertain))
}

func (m *model) hasHighPriorityChatOverlay() bool {
	c := &m.chat
	return m.mode != modeChat || c.help || c.approval != nil || c.goal.permModal != nil || c.queue.open || m.steer.open
}

// syncGoalQuestionFromBoardGoal 将权威 BoardGoal 投影同步到当前对话的正式目标待答状态，
// 保证与草稿待答、审批、预算严格互斥，并正确处理跨端已答、取消、过期、修订变化与交付物参考。
func (m *model) syncGoalQuestionFromBoardGoal(run *chatGoalRun, goal uiprotocol.BoardGoal, source string) {
	c := &m.chat
	q := &c.question
	if run == nil || c.goal.run != run || run.convGen != c.convGen || run.convRef != c.ref {
		return
	}
	if goal.ID == "" || goal.ID != run.goalID() {
		return
	}
	// 拒绝滞后目标修订覆盖更新状态。
	if run.boardGoalRev > 0 && goal.Revision > 0 && goal.Revision < run.boardGoalRev {
		return
	}
	run.boardGoal = cloneBoardGoal(&goal)
	if goal.Revision > run.boardGoalRev {
		run.boardGoalRev = goal.Revision
	}
	goalRevChanged := false
	if goal.Revision > run.result.GoalRevision {
		run.result.GoalRevision = goal.Revision
		goalRevChanged = true
	}
	if goalRevChanged && run.displayedApproval != nil && run.displayedApproval.goalRevision != run.result.GoalRevision {
		// 目标修订已变化：立即作废旧审批展示绑定与旧等待提示，防止页面与底栏出现分裂或沿用旧修订授权。
		run.displayedApproval = nil
		c.goal.approvalDraftBeforePresent = false
		c.goal.approvalStaleDraft = ""
		c.goal.approvalBlockNotice = ""
		if c.goal.permModal != nil && (c.goal.permRespond == nil || (!c.goal.permRespond.pending && !c.goal.permRespond.uncertain)) {
			c.goal.permModal = nil
		}
		if c.goal.approvalWaitNotice != "" && c.notice == c.goal.approvalWaitNotice {
			c.goal.approvalWaitNotice = ""
			c.notice = fmt.Sprintf("目标修订已更新至 r%d，正在核对最新任务与审批状态…", run.result.GoalRevision)
		}
	}
	if run.result.Presales != nil {
		if goal.PresalesDemand != nil {
			run.result.Presales.Demand = clonePresalesDemandPtr(goal.PresalesDemand)
		}
		if goal.PendingQuestion != nil {
			pq := cloneBoardQuestion(goal.PendingQuestion)
			run.result.Presales.PendingQuestion = &pq
		} else {
			run.result.Presales.PendingQuestion = nil
		}
		if goal.PresalesCheck != nil {
			pc := *goal.PresalesCheck
			pc.Conflicts = append([]uiprotocol.PresalesConflictOut(nil), goal.PresalesCheck.Conflicts...)
			run.result.Presales.DeliveryCheck = &pc
			if !pc.Valid || pc.Withdrawn {
				run.result.Presales.ReviewRequired = false
			}
		}
		if len(goal.Deliveries) > 0 {
			latest := goal.Deliveries[len(goal.Deliveries)-1]
			run.result.Presales.Delivery = cloneBoardDeliveryPtr(&latest)
			if latest.Status == "withdrawn" || latest.Status == "superseded" {
				run.result.Presales.ReviewRequired = false
			} else if run.result.Presales.Status == uiprotocol.GoalsStartPresalesStatusAskUser {
				run.result.Presales.Status = uiprotocol.GoalsStartPresalesStatusDraft
				run.result.Presales.StatusLabel = "待人工审核草稿"
				run.result.Presales.ReviewRequired = true
			}
		}
	}

	// 与草稿待答严格互斥：当前存在活跃/提交中/待核对的草稿待答时，不覆盖草稿控件，待草稿结束后自动接管。
	if q.source == chatQuestionSourceDraft && (q.active() || q.submitting || q.uncertain) {
		return
	}
	// 正式目标答复提交中或恢复原步骤中，等待在途回执收敛，不由后台轮询抢占。
	if q.source == chatQuestionSourceGoal && (q.submitting || q.resuming) {
		return
	}

	// 目标本身已暂停/取消/完成：清除本地待答与敏感输入并明确提示。
	if isGoalClosedOrPausedStatus(goal.Status) {
		hadGoalQ := q.source == chatQuestionSourceGoal && (q.active() || q.uncertain || q.rejectedNote != "")
		if hadGoalQ {
			m.resetChatQuestion()
			c.notice = fmt.Sprintf("目标 %s %s（修订 r%d），原待答问题已清除；草稿已保留。",
				goalDisplayID(goal.ID), goalClosedStatusLabel(goal.Status), goal.Revision)
		}
		return
	}

	if goal.PendingQuestion == nil {
		if q.source == chatQuestionSourceGoal && (q.active() || q.uncertain || q.rejectedNote != "") {
			wasUncertain := q.uncertain
			m.resetChatQuestion()
			switch {
			case wasUncertain:
				c.notice = fmt.Sprintf("已核对：目标 %s 的原待答问题已处理完成（修订 r%d），未重复提交；草稿已保留。",
					goalDisplayID(goal.ID), goal.Revision)
			case source == "board_return":
				c.notice = fmt.Sprintf("已从看板同步：目标 %s 的待答问题已处理（修订 r%d）；草稿已保留。",
					goalDisplayID(goal.ID), goal.Revision)
			default:
				c.notice = fmt.Sprintf("已核对：目标 %s 的待答问题已由另一端回答或关闭（修订 r%d），已清除本地待答；草稿已保留。",
					goalDisplayID(goal.ID), goal.Revision)
			}
		}
		return
	}

	terminal, rejectReason, ok := validateGoalQuestion(goal.ID, goal.Revision, goal.PendingQuestion, time.Now())
	if !ok {
		if terminal != "" {
			if q.source == chatQuestionSourceGoal && (q.active() || q.uncertain || q.rejectedNote != "") {
				m.resetChatQuestion()
			}
			c.notice = draftQuestionTerminalNotice(terminal)
			return
		}
		m.resetChatQuestion()
		q.source = chatQuestionSourceGoal
		q.ctx = m.currentChatQuestionContext()
		q.rejectedNote = rejectReason
		if len(c.queue.items) > 0 {
			c.queue.pause("收到非法目标提问，待发队列已暂停；核对后按 F6 处理。")
		}
		c.notice = rejectReason
		return
	}

	q.rejectedNote = ""
	pq := goal.PendingQuestion
	curCtx := m.currentChatQuestionContext()
	if goal.Revision > 0 {
		curCtx.goalRev = goal.Revision
	} else if pq.GoalRevision > 0 {
		curCtx.goalRev = pq.GoalRevision
	}

	var matchedDelivery *uiprotocol.BoardDelivery
	if d, found := qaFindDeliveryForQuestion(goal.Deliveries, *pq); found {
		matchedDelivery = cloneBoardDeliveryPtr(&d)
	}

	suiteID := goalSuiteID(goal)
	demandFP := fingerprintBoardPresalesDemand(goal.PresalesDemand)
	sameQuestion := q.active() && q.source == chatQuestionSourceGoal &&
		q.ctx.sameOwner(curCtx) && q.ctx.goalRev == curCtx.goalRev &&
		run.boundSpecRev == goal.SpecRevision &&
		run.boundSuiteID == suiteID &&
		run.boundDemandFP == demandFP &&
		q.question.ID == pq.ID && q.question.QuestionRevision == pq.QuestionRevision

	if sameQuestion {
		q.delivery = matchedDelivery
		clonedPQ := cloneBoardQuestion(pq)
		q.question.Secret = clonedPQ.Secret
		if isSecretDeliveryUncertain(clonedPQ) {
			q.uncertain = true
			q.clearSensitive()
			q.blurInputs()
			q.lastErr = "凭据交付未确认（已禁止重发）：请先向接收方核对状态；按 Ctrl+R 只读刷新，核实后按 Ctrl+X 安全结束本题。"
			if source == "manual" {
				c.notice = "已核对：该凭据交付仍未确认，系统已持久锁定禁止重发；请先向接收方核对，核实后按 Ctrl+X 安全结束本题。"
			}
			return
		}
		if q.uncertain {
			if source != "manual" {
				// 后台自动只读轮询确认同一题同修订仍在等待，不静默解除提交锁定，等待人工核对确认。
				return
			}
			q.uncertain = false
			q.submitCmdID = ""
			q.lastErr = ""
			if q.question.Kind == "secret" {
				c.notice = "已核对：该凭据待答尚未消费；原输入已清零，如需提交请重新输入凭据后按 Enter（或 Ctrl+X 取消）。"
			} else {
				c.notice = "已核对：该待答问题仍等待回答，已保留当前选择；确认后按 Enter 提交或 Ctrl+X 取消。"
			}
			m.focusChatQuestionInnerInput()
			return
		}
		q.question.Prompt = pq.Prompt
		q.question.Purpose = pq.Purpose
		q.question.KindLabel = pq.KindLabel
		q.question.ExpiresAt = clonedPQ.ExpiresAt
		if source == "manual" {
			c.notice = fmt.Sprintf("已核对：目标 %s（r%d）当前待答仍有效；%s",
				goalDisplayID(goal.ID), curCtx.goalRev, m.chatQuestionActiveNotice())
		}
		return
	}

	wasActive := q.active() && q.source == chatQuestionSourceGoal
	prevQID := q.question.ID
	revChanged := wasActive && q.ctx.goalRev != curCtx.goalRev
	m.loadChatQuestion(chatQuestionSourceGoal, curCtx, *pq)
	run.boundSpecRev = goal.SpecRevision
	run.boundSuiteID = suiteID
	run.boundDemandFP = demandFP
	q.delivery = matchedDelivery

	// 若预算确认、审批弹窗、帮助或队列面板正在展示，或不在对话视图，绝不抢占焦点。
	if m.hasHighPriorityChatOverlay() || m.hasGoalApprovalBlockingQuestion() {
		q.focused = false
		q.clearSensitive()
		q.blurInputs()
	} else {
		m.focusChatQuestionInnerInput()
	}

	notice := m.chatQuestionActiveNotice()
	switch {
	case wasActive && prevQID != "" && prevQID != pq.ID && strings.EqualFold(strings.TrimSpace(pq.Kind), "score"):
		notice = fmt.Sprintf("原待答已关闭，目标修订已更新（r%d），已进入同目标评分待答：", curCtx.goalRev) + notice
	case wasActive && prevQID != "" && prevQID != pq.ID:
		notice = fmt.Sprintf("原待答已关闭，目标修订已更新（r%d），已进入新一轮待答：", curCtx.goalRev) + notice
	case revChanged:
		notice = fmt.Sprintf("目标修订已更新（r%d），待答问题已刷新：", curCtx.goalRev) + notice
	case wasActive:
		notice = "目标待答问题已更新：" + notice
	}
	if !m.hasHighPriorityChatOverlay() {
		c.notice = notice
	}
}

// maybeLoadPendingGoalQuestion 在草稿待答结束或清除后，检查当前绑定目标是否仍有待接管的正式目标待答。
func (m *model) maybeLoadPendingGoalQuestion() {
	c := &m.chat
	q := &c.question
	run := c.goal.run
	if q.active() || q.submitting || q.uncertain || q.resuming {
		return
	}
	if run == nil || run.boardGoal == nil || run.backendChanged || run.convGen != c.convGen || run.convRef != c.ref {
		return
	}
	if run.boardGoal.PendingQuestion != nil {
		m.syncGoalQuestionFromBoardGoal(run, *run.boardGoal, "after_draft")
	}
}

// shouldAutoPollGoalBoard 判断当前对话绑定的正式目标是否应持续只读轮询 ui.board.get：
// - 直接从主对话启动且无 task_id 的活跃目标（如售前客服套件），需持续自动同步跨端答复、草稿与评分；
// - 当前存在正式目标待答或待核对状态时，需持续自动核对跨端关闭、取消、过期或新一轮待答；
// - 在途写入期间、实例变化、接口不支持或目标已关闭/暂停时立即停止轮询。
func (m *model) shouldAutoPollGoalBoard(run *chatGoalRun) bool {
	c := &m.chat
	q := &c.question
	if run == nil || c.goal.run != run || run.convGen != c.convGen || run.convRef != c.ref {
		return false
	}
	if !run.canBoardSync() || run.boardPollUnsupported {
		return false
	}
	if q.source == chatQuestionSourceGoal && (q.submitting || q.resuming) {
		return false
	}
	if run.boardGoal != nil && isGoalClosedOrPausedStatus(run.boardGoal.Status) {
		return false
	}
	if q.source == chatQuestionSourceGoal && (q.active() || q.uncertain) {
		return true
	}
	if run.boardGoal != nil && run.boardGoal.PendingQuestion != nil {
		return true
	}
	return run.taskID() == ""
}

// scheduleGoalBoardPoll 挂起下一轮只读看板同步定时器；同目标严格串行，切换目标/提交/退出时立即取消且不泄露 goroutine。
func (m *model) scheduleGoalBoardPoll(run *chatGoalRun) tea.Cmd {
	if !m.shouldAutoPollGoalBoard(run) || run.boardPolling || run.boardPollArmed {
		return nil
	}
	cancelSlot(&run.boardPollCancel)
	run.boardPollGen++
	run.boardPollArmed = true
	runGen, pollGen, convGen, convRef := run.runGen, run.boardPollGen, run.convGen, run.convRef
	goalID, instanceID := run.goalID(), run.caps.InstanceID
	interval := goalBoardPollInterval
	if interval <= 0 {
		interval = time.Millisecond
	}
	ctx, cancel := context.WithCancel(context.Background())
	run.boardPollCancel = cancel
	return func() tea.Msg {
		timer := time.NewTimer(interval)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return nil
		case <-timer.C:
			return chatGoalBoardSyncMsg{
				runGen:     runGen,
				pollGen:    pollGen,
				convGen:    convGen,
				convRef:    convRef,
				goalID:     goalID,
				instanceID: instanceID,
				tick:       true,
			}
		}
	}
}

// startGoalBoardSync 发起只读 ui.board.get(GoalID, IncludeClosed: true) 核对当前绑定目标的最新权威状态与待答问题。
func (m *model) startGoalBoardSync(run *chatGoalRun, manual bool) tea.Cmd {
	if run == nil || run.client == nil || run.goalID() == "" {
		return nil
	}
	if run.backendChanged {
		if manual {
			m.chat.notice = "目标后台实例已变化，旧实例核对已停止；请重新连接后台后再核对。"
		}
		return nil
	}
	if run.boardPolling && !manual {
		return nil
	}
	cancelSlot(&run.boardPollCancel)
	run.boardPollGen++
	run.boardPolling = true
	run.boardPollArmed = false
	runGen, pollGen, convGen, convRef := run.runGen, run.boardPollGen, run.convGen, run.convRef
	goalID, instanceID, client := run.goalID(), run.caps.InstanceID, run.client
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	run.boardPollCancel = cancel
	args := uiprotocol.BoardGetArgs{
		GoalID:        goalID,
		IncludeClosed: true,
	}
	return func() tea.Msg {
		defer cancel()
		var out uiprotocol.BoardOut
		err := client.Call(ctx, uiprotocol.FuncBoardGet, args, &out)
		return chatGoalBoardSyncMsg{
			runGen:     runGen,
			pollGen:    pollGen,
			convGen:    convGen,
			convRef:    convRef,
			goalID:     goalID,
			instanceID: instanceID,
			manual:     manual,
			out:        out,
			err:        err,
		}
	}
}

func (m *model) applyGoalBoardSyncMsg(msg chatGoalBoardSyncMsg) (tea.Model, tea.Cmd) {
	c := &m.chat
	run := c.goal.run
	if run == nil || run.runGen != msg.runGen || run.boardPollGen != msg.pollGen ||
		msg.convGen != c.convGen || msg.convRef != c.ref || msg.goalID != run.goalID() {
		return m, nil
	}
	if msg.instanceID != "" && run.caps.InstanceID != "" && msg.instanceID != run.caps.InstanceID {
		return m, nil
	}
	if msg.tick {
		run.boardPollArmed = false
		run.boardPollCancel = nil
		if !m.shouldAutoPollGoalBoard(run) {
			return m, nil
		}
		return m, m.startGoalBoardSync(run, false)
	}
	run.boardPolling = false
	run.boardPollArmed = false
	run.boardPollCancel = nil

	if msg.err != nil {
		code, _, hasCode := uiErrCode(msg.err)
		if hasCode && code == uiprotocol.CodeBackendChanged {
			run.backendChanged = true
			c.question.clearSensitive()
			if len(c.queue.items) > 0 {
				c.queue.pause("目标后台实例已变化，待发队列已暂停；请重新连接核对。")
			}
			c.notice = "目标后台实例已变化（可能已重启），已停止沿旧实例核对或作答；请核对后台状态。"
			return m, nil
		}
		if hasCode && (code == uiprotocol.CodeUnknownFunction || code == uiprotocol.CodeCapabilityUnavailable) {
			run.boardPollUnsupported = true
			if msg.manual {
				c.notice = "目标后台未启用看板查询接口，无法核对目标待答。"
			}
			return m, nil
		}
		run.boardPollErr = SafeText(msg.err.Error())
		if msg.manual || (c.question.source == chatQuestionSourceGoal && c.question.uncertain) {
			c.notice = "只读核对目标待答失败：" + run.boardPollErr + "；未重复提交答复，请稍后按 Ctrl+R 再核对。"
		}
		return m, m.scheduleGoalBoardPoll(run)
	}

	if reason, bad := validateBackendIdentity(run.caps.InstanceID, msg.out.InstanceID, run.workspaceID(), msg.out.Workspace); bad {
		run.backendChanged = true
		c.question.clearSensitive()
		if len(c.queue.items) > 0 {
			c.queue.pause("目标后台实例或工作区不匹配，待发队列已暂停；请核对后台状态。")
		}
		c.notice = reason
		return m, nil
	}

	run.boardPollErr = ""
	goal, found := findVal(msg.out.Goals, func(g uiprotocol.BoardGoal) bool { return g.ID == msg.goalID })
	if !found {
		if c.question.source == chatQuestionSourceGoal && (c.question.active() || c.question.uncertain || c.question.rejectedNote != "") {
			m.resetChatQuestion()
			c.notice = fmt.Sprintf("已核对：目标 %s 已不存在或已归档，原待答问题已清除；草稿已保留。", goalDisplayID(msg.goalID))
		}
		return m, nil
	}

	if run.onGoalSynced != nil {
		run.onGoalSynced(msg.out, goal, "sync")
	}
	source := "sync"
	if msg.manual {
		source = "manual"
	}
	hadDisplayedApproval := run.displayedApproval != nil
	m.syncGoalQuestionFromBoardGoal(run, goal, source)

	var cmds []tea.Cmd
	if hadDisplayedApproval && run.displayedApproval == nil && run.taskID() != "" &&
		!isGoalTaskTerminal(run.stage()) && run.stage() != "paused" && !run.polling {
		if cmd := m.startGoalTaskPoll(run, 0); cmd != nil {
			cmds = append(cmds, cmd)
		}
	}
	// 核对后若原待答已由另一端关闭且当前无阻断，则核对是否可继续派发待发队列。
	if !m.hasActiveGoalPendingApproval() && !m.chatQuestionBlocksQueue() && !m.chatGoalBlocksQueue() {
		if cmd := m.maybeDequeueChat(); cmd != nil {
			cmds = append(cmds, cmd)
		}
	}
	if pollCmd := m.scheduleGoalBoardPoll(run); pollCmd != nil {
		cmds = append(cmds, pollCmd)
	}
	return m, combineCmds(cmds...)
}

// syncBoundGoalFromBoardReturn 在用户从 F2 看板按 Esc 返回对话时，将看板内可能已回答/取消/更新的同目标状态即时同步到对话。
func (m *model) syncBoundGoalFromBoardReturn() tea.Cmd {
	c := &m.chat
	run := c.goal.run
	if run == nil || run.goalID() == "" || run.convGen != c.convGen || run.convRef != c.ref || run.backendChanged {
		return nil
	}
	// 同实例且同工作区且看板已加载时先即时同步目标状态，避免短暂残留已答旧题。
	boardInst := firstNonEmpty(strings.TrimSpace(m.board.data.InstanceID), m.boardInstanceID())
	boardWS := resolveWorkspaceID(m.boardCaps(), m.board.data.Workspace)
	sameInstance := boardInst == "" || run.caps.InstanceID == "" || boardInst == run.caps.InstanceID
	sameWorkspace := boardWS == "" || run.workspaceID() == "" || boardWS == run.workspaceID()
	if m.board.loaded && !m.board.backendChanged && sameInstance && sameWorkspace {
		if g, ok := findVal(m.board.data.Goals, func(g uiprotocol.BoardGoal) bool { return g.ID == run.goalID() }); ok {
			m.syncGoalQuestionFromBoardGoal(run, g, "board_return")
		}
	}
	if run.canBoardSync() {
		return m.startGoalBoardSync(run, false)
	}
	return nil
}

func (m *model) guardGoalQuestionSubmit(allowUncertainSecretCancel bool) (*chatGoalRun, string) {
	m.syncChatQuestionContext()
	c := &m.chat
	q := &c.question
	if !q.active() || q.source != chatQuestionSourceGoal {
		return nil, "当前没有正式目标待答问题。"
	}
	if q.submitting || q.resuming || (q.uncertain && !(allowUncertainSecretCancel && isSecretDeliveryUncertain(q.question))) {
		return nil, m.chatQuestionActiveNotice()
	}
	if c.approval != nil {
		return nil, "当前正在等待预算确认，请先完成或取消预算确认后再作答。"
	}
	if m.hasGoalApprovalBlockingQuestion() {
		return nil, "当前存在进行中或待核对的审批操作，请先完成审批核对后再作答（答题不能代替审批）。"
	}
	if c.goal.control != nil && (c.goal.control.pending || c.goal.control.uncertain) {
		return nil, "当前存在进行中或待核对的任务控制请求，暂不可提交待答。"
	}
	run := c.goal.run
	if run == nil || run.convGen != c.convGen || run.convRef != c.ref || run.goalID() != q.ctx.goalID || run.runGen != q.ctx.goalRunID {
		m.resetChatQuestion()
		return nil, "当前绑定目标已切换，原待答问题已丢弃；草稿已保留。"
	}
	if run.backendChanged {
		q.clearSensitive()
		return nil, "目标后台实例已变化（可能已重启），已禁止沿旧实例提交答复；请重新连接后核对。"
	}
	if run.client == nil {
		q.clearSensitive()
		return nil, "缺少目标后台客户端连接，无法提交答复。"
	}
	if run.boardGoal != nil {
		if isGoalClosedOrPausedStatus(run.boardGoal.Status) {
			q.clearSensitive()
			return nil, fmt.Sprintf("目标 %s %s，当前不允许提交答复；请按 Ctrl+R 核对。",
				goalDisplayID(run.boardGoal.ID), goalClosedStatusLabel(run.boardGoal.Status))
		}
		if run.boardGoal.Revision > 0 && q.ctx.goalRev > 0 && run.boardGoal.Revision != q.ctx.goalRev {
			q.clearSensitive()
			return nil, fmt.Sprintf("目标修订已变化（当前 r%d，题面 r%d），已禁止沿旧修订提交；请按 Ctrl+R 核对。",
				run.boardGoal.Revision, q.ctx.goalRev)
		}
		if run.boardGoal.SpecRevision != run.boundSpecRev ||
			goalSuiteID(*run.boardGoal) != run.boundSuiteID ||
			fingerprintBoardPresalesDemand(run.boardGoal.PresalesDemand) != run.boundDemandFP {
			q.clearSensitive()
			return nil, "目标套件或已确认条件已变化，已禁止沿旧条件提交；请按 Ctrl+R 核对最新问题。"
		}
	}
	return run, ""
}

func (m *model) submitChatGoalQuestionAnswer(skipScore bool) tea.Cmd {
	c := &m.chat
	q := &c.question
	run, guardErr := m.guardGoalQuestionSubmit(false)
	if guardErr != "" {
		c.notice = guardErr
		return nil
	}
	if isSecretDeliveryUncertain(q.question) {
		q.clearSensitive()
		q.uncertain = true
		c.notice = "凭据交付未确认，已禁止再次填写或重发；请先向接收方核对，按 Ctrl+R 只读刷新，或按 Ctrl+X 安全结束本题。"
		return nil
	}
	if terminal, rejectReason, ok := validateGoalQuestion(q.ctx.goalID, q.ctx.goalRev, &q.question, time.Now()); !ok {
		q.clearSensitive()
		if terminal != "" {
			m.resetChatQuestion()
			c.notice = draftQuestionTerminalNotice(terminal)
			if run.canBoardSync() {
				return m.startGoalBoardSync(run, true)
			}
			return nil
		}
		q.lastErr = rejectReason
		c.notice = rejectReason
		return nil
	}

	var (
		args        uiprotocol.BoardApplyArgs
		focusCustom bool
		focusField  int
		errMsg      string
		isSecret    bool
		secretVal   string
	)
	switch q.question.Kind {
	case "single":
		args, focusCustom, errMsg = qaBuildSingleArgs(q.ctx.goalID, q.ctx.goalRev, q.question, q.optCursor, q.customInput.Value())
		if errMsg != "" && focusCustom {
			m.setChatQuestionCustomFocus(true)
		}
	case "multi":
		args, focusCustom, errMsg = qaBuildMultiArgs(q.ctx.goalID, q.ctx.goalRev, q.question, q.selected, q.useCustom, q.customInput.Value())
		if errMsg != "" && focusCustom {
			m.setChatQuestionCustomFocus(true)
		}
	case "text":
		args, errMsg = qaBuildTextArgs(q.ctx.goalID, q.ctx.goalRev, q.question, q.textInput.Value())
	case "score":
		args, focusField, errMsg = qaBuildScoreArgs(q.ctx.goalID, q.ctx.goalRev, q.question, q.scoreInput.Value(), q.commentInput.Value(), skipScore)
		if errMsg != "" {
			m.setChatQuestionScoreFocus(focusField)
		}
	case "secret":
		isSecret = true
		secretVal = q.secretInput.Value()
		args, errMsg = qaBuildSecretArgs(q.ctx.goalID, q.ctx.goalRev, q.question, secretVal)
		if errMsg == "" {
			// 立即清空本地输入框，绝不残留明文在模型状态或后续重试缓存中。
			q.clearSensitive()
		}
	default:
		errMsg = "不支持的待答问题类型：" + SafeText(q.question.Kind)
	}
	if errMsg != "" {
		q.lastErr = errMsg
		c.notice = errMsg
		return nil
	}

	notice := "正在向目标后台提交答复…"
	if isSecret {
		notice = "正在通过本机安全路径向目标接收方提交凭据（不写入记录或模型）…"
	} else if skipScore {
		notice = "正在提交跳过评分（不计为 0 分）…"
	} else if args.Action == uiprotocol.BoardActionAnswerQuestion && !args.Canceled && shouldContinuePresalesAnswer(run, q.question) {
		args.ContinuePresales = true
		notice = "正在向目标后台提交答复并在原客服目标继续步骤…"
	}
	return m.launchChatGoalQuestionApply(run, args, isSecret, false, secretVal, notice)
}

func (m *model) submitChatGoalQuestionCancel() tea.Cmd {
	c := &m.chat
	q := &c.question
	run, guardErr := m.guardGoalQuestionSubmit(true)
	if guardErr != "" {
		c.notice = guardErr
		return nil
	}
	q.clearSensitive()
	args, isSecret := qaBuildCancelArgs(q.ctx.goalID, q.ctx.goalRev, q.question, "用户在对话内取消待答问题")
	notice := "正在取消目标待答问题…"
	if isSecret {
		if isSecretDeliveryUncertain(q.question) {
			notice = "正在安全结束未确认的凭据提问（不会标为已交付）…"
		} else {
			notice = "正在取消凭据输入…"
		}
	}
	return m.launchChatGoalQuestionApply(run, args, isSecret, true, "", notice)
}

func (m *model) launchChatGoalQuestionApply(
	run *chatGoalRun,
	args uiprotocol.BoardApplyArgs,
	isSecret bool,
	isCancel bool,
	secretVal string,
	notice string,
) tea.Cmd {
	c := &m.chat
	q := &c.question
	cmdID := newCommandID()
	if cmdID == "" {
		c.notice = "无法生成命令编号，未提交；请稍后重试。"
		return nil
	}
	args.CommandID = cmdID
	args.ExpectedBackendInstanceID = run.caps.InstanceID

	// 提交期间暂停同目标的看板后台轮询，防止旧读竞态覆盖。
	cancelSlot(&run.boardPollCancel)
	run.boardPollGen++
	run.boardPolling = false
	run.boardPollArmed = false

	q.submitting = true
	q.uncertain = false
	q.submitCmdID = cmdID
	q.submitCancel = isCancel
	q.submitIsSecret = isSecret
	q.pendingArgs = nil
	q.budgetQuote = nil
	q.lastErr = ""
	q.clearSensitive()
	q.blurInputs()
	c.notice = notice

	ctxSnap := q.ctx
	qID, qRev, qKind := q.question.ID, q.question.QuestionRevision, q.question.Kind
	action := args.Action
	continuePresales := args.ContinuePresales
	skipped := args.Skipped
	var scoreVal *float64
	if args.ScoreValue != nil {
		v := *args.ScoreValue
		scoreVal = &v
	}
	client := run.client
	// secretVal 仅在本次 RPC 调用栈内存短暂存在，用于对异常回显错误脱敏，绝不存入模型状态。
	redactSecret := secretVal
	return startSlotRPC(&q.submitStop, &q.submitGen, callTimeout, client, uiprotocol.FuncBoardApply, args,
		func(gen int, out uiprotocol.BoardOut, err error) tea.Msg {
			if err != nil && isSecret && redactSecret != "" && strings.Contains(err.Error(), redactSecret) {
				err = errors.New(strings.ReplaceAll(err.Error(), redactSecret, "[已脱敏]"))
			}
			redactSecret = ""
			return chatGoalQuestionApplyMsg{
				gen:              gen,
				ctx:              ctxSnap,
				questionID:       qID,
				questionRev:      qRev,
				questionKind:     qKind,
				cmdID:            cmdID,
				action:           action,
				cancel:           isCancel,
				isSecret:         isSecret,
				continuePresales: continuePresales,
				skipped:          skipped,
				scoreValue:       scoreVal,
				out:              out,
				err:              err,
			}
		})
}

func (m *model) applyChatGoalQuestionApplyMsg(msg chatGoalQuestionApplyMsg) (tea.Model, tea.Cmd) {
	c := &m.chat
	q := &c.question
	m.syncChatQuestionContext()
	curCtx := m.currentChatQuestionContext()
	run := c.goal.run
	if msg.gen != q.submitGen || !q.submitting ||
		run == nil || run.runGen != msg.ctx.goalRunID ||
		!msg.ctx.sameOwner(curCtx) || !q.ctx.sameOwner(msg.ctx) || msg.ctx.goalRev != q.ctx.goalRev {
		// 迟到、已切换目标或旧修订回执：严格丢弃，绝不污染当前界面。
		return m, nil
	}
	q.submitting = false
	q.submitStop = nil
	q.clearSensitive()

	if msg.err != nil {
		code, _, hasCode := uiErrCode(msg.err)
		if hasCode && code == uiprotocol.CodeBackendChanged {
			run.backendChanged = true
			q.uncertain = true
			if len(c.queue.items) > 0 {
				c.queue.pause("目标后台实例已变化，待发队列已暂停；请重新连接核对。")
			}
			q.lastErr = "目标后台实例已变化（可能已重启），未重复提交答复；请核对后台状态。"
			c.notice = q.lastErr
			return m, nil
		}
		if hasCode && code == uiprotocol.CodeSecretDeliveryUncertain {
			q.uncertain = true
			if q.question.Secret == nil {
				q.question.Secret = &uiprotocol.BoardSecretMeta{}
			}
			q.question.Secret.DeliveryState = uiprotocol.SecretDeliveryStateUncertain
			q.blurInputs()
			q.lastErr = "凭据交付回执未确认，已停止且禁止重发；请先向接收方核对状态，按 Ctrl+R 只读刷新，核实后按 Ctrl+X 安全结束本题。"
			c.notice = q.lastErr
			if len(c.queue.items) > 0 {
				c.queue.pause("凭据交付未确认，待发队列已暂停；请先向接收方核对状态。")
			}
			if run.canBoardSync() {
				return m, m.startGoalBoardSync(run, true)
			}
			return m, nil
		}
		if hasCode && code == uiprotocol.CodeSecretRejected {
			q.uncertain = false
			q.submitCmdID = ""
			q.lastErr = "受信凭据接收方明确拒绝了本次交付（未生效，未自动重发）；原输入已清零，请核对后重新输入凭据或按 Ctrl+X 取消。"
			c.notice = q.lastErr
			if len(c.queue.items) > 0 {
				c.queue.pause("凭据交付被拒绝，待发队列已暂停；处理待答后按 F6 恢复。")
			}
			m.focusChatQuestionInnerInput()
			return m, m.scheduleGoalBoardPoll(run)
		}
		if msg.isSecret && !msg.cancel && hasCode && code == uiprotocol.CodeDependencyUnavailable {
			q.uncertain = false
			q.submitCmdID = ""
			q.lastErr = "受信凭据接收管道当前不可用，本次凭据未发出（未自动重发）；请检查接收服务状态或按 Ctrl+X 取消。"
			c.notice = q.lastErr
			if len(c.queue.items) > 0 {
				c.queue.pause("凭据接收管道暂不可用，待发队列已暂停；处理待答后按 F6 恢复。")
			}
			m.focusChatQuestionInnerInput()
			return m, m.scheduleGoalBoardPoll(run)
		}
		if hasCode && code == uiprotocol.CodeInvalidArgument {
			q.uncertain = false
			q.submitCmdID = ""
			q.lastErr = "答复未通过后台校验：" + sanitizePresalesDisplayText(SafeText(msg.err.Error()))
			if q.question.Kind == "text" && run.boardGoal != nil && run.boardGoal.PresalesDemand != nil &&
				run.boardGoal.PresalesDemand.Fit != nil && shouldContinuePresalesAnswer(run, q.question) {
				q.lastErr = "请按当前问题修改答复：" + SafeText(q.question.Prompt)
			}
			if msg.isSecret {
				q.lastErr += "（原输入已清零，请重新输入凭据）"
			}
			c.notice = q.lastErr
			if len(c.queue.items) > 0 {
				c.queue.pause("答复校验未通过，待发队列已暂停；处理待答后按 F6 恢复。")
			}
			m.focusChatQuestionInnerInput()
			return m, m.scheduleGoalBoardPoll(run)
		}
		if hasCode && code == uiprotocol.CodeAccessDenied {
			// 授权撤销或禁止访问：明确拒绝，绝不重发、绝不消费普通队列、保留普通草稿，并只读核对最新看板状态。
			q.uncertain = false
			q.submitCmdID = ""
			q.lastErr = "后台已拒绝提交答复（授权可能已撤销）：" + sanitizePresalesDisplayText(SafeText(msg.err.Error())) + "；未重复提交，草稿已保留。"
			c.notice = q.lastErr
			if len(c.queue.items) > 0 {
				c.queue.pause("目标授权或权限已拒绝，待发队列已暂停；核对状态后按 F6 恢复。")
			}
			m.focusChatQuestionInnerInput()
			if run.canBoardSync() {
				return m, m.startGoalBoardSync(run, true)
			}
			return m, nil
		}
		// 冲突、修订不符、状态变化、未找到或断线/超时：绝不自动重发！
		q.uncertain = true
		if len(c.queue.items) > 0 {
			c.queue.pause("目标待答提交结果未确认，待发队列已暂停；请先核对状态，确认后按 F6 恢复。")
		}
		switch code {
		case uiprotocol.CodeConflict, uiprotocol.CodeRevisionMismatch, uiprotocol.CodeInvalidState, uiprotocol.CodeNotFound:
			q.lastErr = "该待答问题状态可能已变更、过期或已被另一端处理（" + sanitizePresalesDisplayText(SafeText(msg.err.Error())) + "）；未重复提交，正在只读核对最新状态。"
			c.notice = q.lastErr
			if run.canBoardSync() {
				return m, m.startGoalBoardSync(run, true)
			}
			return m, nil
		default:
			q.lastErr = "提交结果未确认（" + sanitizePresalesDisplayText(SafeText(msg.err.Error())) + "），已锁定禁止重发；请按 Ctrl+R 只读核对状态（草稿已保留）。"
			c.notice = q.lastErr
			return m, m.scheduleGoalBoardPoll(run)
		}
	}

	if reason, bad := validateBackendIdentity(run.caps.InstanceID, msg.out.InstanceID, run.workspaceID(), msg.out.Workspace); bad {
		run.backendChanged = true
		q.uncertain = true
		if len(c.queue.items) > 0 {
			c.queue.pause("目标后台实例或工作区不匹配，待发队列已暂停；请核对后台状态。")
		}
		q.lastErr = reason
		c.notice = q.lastErr
		return m, nil
	}

	if msg.out.Presales != nil {
		run.result.Presales = cloneGoalsStartPresalesPtr(msg.out.Presales)
	}

	updatedGoal, found := findVal(msg.out.Goals, func(g uiprotocol.BoardGoal) bool { return g.ID == msg.ctx.goalID })
	if found {
		if run.boardGoalRev == 0 || updatedGoal.Revision >= run.boardGoalRev {
			run.boardGoal = cloneBoardGoal(&updatedGoal)
			if updatedGoal.Revision > run.boardGoalRev {
				run.boardGoalRev = updatedGoal.Revision
			}
			if updatedGoal.Revision > run.result.GoalRevision {
				run.result.GoalRevision = updatedGoal.Revision
			}
		}
		if run.result.Presales != nil {
			if updatedGoal.PresalesDemand != nil {
				run.result.Presales.Demand = clonePresalesDemandPtr(updatedGoal.PresalesDemand)
			}
			if updatedGoal.PendingQuestion != nil {
				pq := cloneBoardQuestion(updatedGoal.PendingQuestion)
				run.result.Presales.PendingQuestion = &pq
			} else {
				run.result.Presales.PendingQuestion = nil
			}
			if updatedGoal.PresalesCheck != nil {
				pc := *updatedGoal.PresalesCheck
				pc.Conflicts = append([]uiprotocol.PresalesConflictOut(nil), updatedGoal.PresalesCheck.Conflicts...)
				run.result.Presales.DeliveryCheck = &pc
			}
			if len(updatedGoal.Deliveries) > 0 {
				latest := updatedGoal.Deliveries[len(updatedGoal.Deliveries)-1]
				run.result.Presales.Delivery = cloneBoardDeliveryPtr(&latest)
			}
		}
		if run.onGoalSynced != nil {
			run.onGoalSynced(msg.out, updatedGoal, msg.action)
		}
	}

	// 清除已消费的待答控件，完整保留普通草稿。
	m.resetChatQuestion()

	// 若后台紧接着挂载了下一道待答问题（如客服原地续跑生成的评分题或下一轮澄清题），立即同步展示并持续只读轮询。
	if found && updatedGoal.PendingQuestion != nil {
		m.syncGoalQuestionFromBoardGoal(run, updatedGoal, "after_answer")
		return m, m.scheduleGoalBoardPoll(run)
	}

	statusNotice := formatGoalQuestionAppliedNotice(msg, found, updatedGoal)
	if msg.continuePresales && msg.out.Presales != nil && strings.TrimSpace(msg.out.Presales.Summary) != "" {
		statusNotice = sanitizePresalesDisplayText(msg.out.Presales.Summary) + "；草稿已保留。"
	}
	c.notice = statusNotice

	// 1. 仅在未走原子 continue_presales 时保留旧接口的兼容兜底；已走原子 continue_presales 的答复绝不重复发起 start_work。
	if !msg.cancel && !msg.continuePresales && found && shouldAutoResumePresalesWork(run, updatedGoal, msg.questionKind) {
		return m, m.startGoalQuestionResumeWork(run, updatedGoal, statusNotice)
	}

	// 2. 编程/任务型正式目标：续接原任务 ui.tasks.get 轮询（绝不调用 ui.tasks.respond 代替审批，也不另开目标）。
	var cmds []tea.Cmd
	if run.taskID() != "" && !isGoalTaskTerminal(run.stage()) && run.stage() != "paused" && !run.backendChanged && !run.polling {
		if pollCmd := m.startGoalTaskPoll(run, 0); pollCmd != nil {
			cmds = append(cmds, pollCmd)
		}
	}
	if boardPollCmd := m.scheduleGoalBoardPoll(run); boardPollCmd != nil {
		cmds = append(cmds, boardPollCmd)
	}
	// 3. 核对身份与权限后处理待发队列（审批或新待答存在时绝不出队）。
	if !m.hasActiveGoalPendingApproval() && !m.chatGoalBlocksQueue() && !m.chatQuestionBlocksQueue() {
		if dqCmd := m.maybeDequeueChat(); dqCmd != nil {
			cmds = append(cmds, dqCmd)
		}
	}
	return m, tea.Batch(cmds...)
}

func formatGoalQuestionAppliedNotice(msg chatGoalQuestionApplyMsg, found bool, g uiprotocol.BoardGoal) string {
	revSuffix := ""
	if found && g.Revision > 0 {
		revSuffix = fmt.Sprintf("（目标 %s r%d）", goalDisplayID(g.ID), g.Revision)
	}
	if msg.cancel {
		if msg.isSecret {
			return "已取消凭据输入" + revSuffix + "；未发送或保存任何凭据，草稿已保留。"
		}
		return "已取消目标待答问题" + revSuffix + "；草稿已保留。"
	}
	if msg.isSecret {
		return "已通过本机安全路径提交凭据" + revSuffix + "（仅返回状态，未写入记录、模型、队列或普通消息）；草稿已保留。"
	}
	if msg.questionKind == "score" {
		if msg.skipped {
			return "已跳过评分" + revSuffix + "（未计为 0 分）；草稿已保留。"
		}
		if msg.scoreValue != nil {
			return fmt.Sprintf("已提交评分（%g 分）%s；草稿已保留。", *msg.scoreValue, revSuffix)
		}
		return "已提交评分" + revSuffix + "；草稿已保留。"
	}
	return "已提交目标答复" + revSuffix + "（一次消费，不代替审批）；草稿已保留。"
}

func shouldAutoResumePresalesWork(run *chatGoalRun, g uiprotocol.BoardGoal, answeredKind string) bool {
	if run == nil || !run.autoResumeWork || run.client == nil || run.backendChanged {
		return false
	}
	kind := strings.ToLower(strings.TrimSpace(answeredKind))
	if kind == "score" || kind == "secret" {
		return false
	}
	if isGoalClosedOrPausedStatus(g.Status) || g.PendingQuestion != nil {
		return false
	}
	if g.Suite == nil || g.Suite.SuiteID != uiprotocol.SuiteCustomerServiceID {
		return false
	}
	return true
}

// startGoalQuestionResumeWork 在客服等目标答完缺省条件后，按原有业务契约对同一目标（相同 GoalID、最新修订）
// 发起 ui.board.apply(BoardActionStartWork) 恢复步骤，绝不另开新目标、绝不重发旧答复。
func (m *model) startGoalQuestionResumeWork(run *chatGoalRun, g uiprotocol.BoardGoal, prefixNotice string) tea.Cmd {
	c := &m.chat
	q := &c.question
	cmdID := newCommandID()
	if cmdID == "" {
		c.notice = prefixNotice + "（无法生成续接命令编号，请按 Ctrl+R 核对）"
		return nil
	}
	q.source = chatQuestionSourceGoal
	q.ctx = m.currentChatQuestionContext()
	q.ctx.goalRev = g.Revision
	q.resuming = true
	c.notice = prefixNotice + " 正在按原目标继续业务步骤…"

	args := uiprotocol.BoardApplyArgs{
		ExpectedBackendInstanceID: run.caps.InstanceID,
		CommandID:                 cmdID,
		Action:                    uiprotocol.BoardActionStartWork,
		GoalID:                    g.ID,
		ExpectedRevision:          g.Revision,
		WorkKind:                  g.Suite.SuiteID,
	}
	ctxSnap := q.ctx
	client := run.client
	return startSlotRPC(&q.resumeStop, &q.resumeGen, callTimeout, client, uiprotocol.FuncBoardApply, args,
		func(gen int, out uiprotocol.BoardOut, err error) tea.Msg {
			return chatGoalQuestionResumeMsg{
				gen:   gen,
				ctx:   ctxSnap,
				cmdID: cmdID,
				out:   out,
				err:   err,
			}
		})
}

func (m *model) applyChatGoalQuestionResumeMsg(msg chatGoalQuestionResumeMsg) (tea.Model, tea.Cmd) {
	c := &m.chat
	q := &c.question
	run := c.goal.run
	if !q.resuming || msg.gen != q.resumeGen ||
		run == nil || run.runGen != msg.ctx.goalRunID ||
		!msg.ctx.sameOwner(m.currentChatQuestionContext()) {
		return m, nil
	}
	q.resuming = false
	q.resumeStop = nil
	if !q.active() {
		q.source = chatQuestionSourceNone
	}

	if msg.err != nil {
		if code, _, ok := uiErrCode(msg.err); ok && code == uiprotocol.CodeBackendChanged {
			run.backendChanged = true
		}
		if len(c.queue.items) > 0 {
			c.queue.pause("答复后的恢复步骤未完成，待发队列已暂停；核对后按 F6 处理。")
		}
		c.notice = "答复已保存，但恢复原目标步骤未完成：" + SafeText(msg.err.Error()) + "；未重复提交答复，请按 Ctrl+R 只读核对。"
		return m, nil
	}
	if reason, bad := validateBackendIdentity(run.caps.InstanceID, msg.out.InstanceID, run.workspaceID(), msg.out.Workspace); bad {
		run.backendChanged = true
		c.notice = reason
		return m, nil
	}

	updatedGoal, found := findVal(msg.out.Goals, func(g uiprotocol.BoardGoal) bool { return g.ID == msg.ctx.goalID })
	if found {
		if run.onGoalSynced != nil {
			run.onGoalSynced(msg.out, updatedGoal, uiprotocol.BoardActionStartWork)
		}
		m.syncGoalQuestionFromBoardGoal(run, updatedGoal, "resume_work")
		if q.active() {
			return m, m.scheduleGoalBoardPoll(run)
		}
		if len(updatedGoal.Deliveries) > 0 {
			latest := updatedGoal.Deliveries[len(updatedGoal.Deliveries)-1]
			c.notice = fmt.Sprintf("已恢复原目标步骤：生成待人工审核草稿 v%d（目标 %s r%d，未外发）；草稿已保留。",
				latest.Version, goalDisplayID(updatedGoal.ID), updatedGoal.Revision)
		} else {
			c.notice = fmt.Sprintf("已恢复原目标步骤（目标 %s r%d）；草稿已保留。",
				goalDisplayID(updatedGoal.ID), updatedGoal.Revision)
		}
	} else {
		c.notice = "已恢复原目标步骤；草稿已保留。"
	}

	var cmds []tea.Cmd
	if pollCmd := m.scheduleGoalBoardPoll(run); pollCmd != nil {
		cmds = append(cmds, pollCmd)
	}
	if !m.hasActiveGoalPendingApproval() && !m.chatGoalBlocksQueue() && !m.chatQuestionBlocksQueue() {
		if dqCmd := m.maybeDequeueChat(); dqCmd != nil {
			cmds = append(cmds, dqCmd)
		}
	}
	return m, combineCmds(cmds...)
}
