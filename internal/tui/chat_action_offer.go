package tui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

const (
	chatActionOpTimeout = 30 * time.Second
)

type chatActionPhase int

const (
	chatActionIdle chatActionPhase = iota
	chatActionCreatingGoal
	chatActionGoalUncertain
	chatActionProposing
	chatActionProposeUncertain
	chatActionReconciling
	chatActionResolvingService
)

type chatActionState struct {
	offer           *uiprotocol.ChatActionOffer
	offerConvGen    int
	offerConvRef    string
	offerInstanceID string

	selectedGoalID    string
	selectedGoalTitle string
	selectedGoalRev   uint64

	displayedKey       string
	draftBeforePresent bool
	staleDraft         string

	consumed map[string]bool

	// 正式服务实例绑定（由 ActionOfferHost 解析；独立于 chatGoalRun.client，避免耦合）。
	serviceClient  caller
	serviceCaps    uiprotocol.CapabilitiesOut
	backendChanged bool

	phase          chatActionPhase
	opGen          int
	opCancel       context.CancelFunc
	opCmdID        string
	opOfferID      string
	opOfferRev     string
	opGoalID       string
	opGoalRev      uint64
	opGoalTitle    string
	opRunID        string
	opStepID       string
	opDriverID     string
	opAction       string
	opParamsDigest string
	opErr          string

	pendingOpen *interactionActionPrefill

	lastProposal            *uiprotocol.InteractionProposal
	lastProposalGoalID      string
	lastProposalGoalTitle   string
	lastProposalGoalRev     uint64
	lastProposalWorkspaceID string
	lastProposalInstanceID  string
	lastReceipt             *uiprotocol.InteractionReceipt

	mcpRefreshGen    int
	mcpRefreshCancel context.CancelFunc
	mcpRefreshKey    string
}

type chatActionMCPRefreshResult struct {
	gen     int
	convGen int
	convRef string
	key     string
	brief   ActionOfferMCPBrief
	err     error
}

type chatActionGoalCreateResult struct {
	gen     int
	convGen int
	convRef string
	offerID string
	cmdID   string
	created ActionOfferGoalCreated
	err     error
}

type chatActionProposeResult struct {
	gen       int
	convGen   int
	convRef   string
	offerID   string
	offerRev  string
	cmdID     string
	result    ActionOfferProposalResult
	liveOffer *uiprotocol.ChatActionOffer
	err       error
}

type chatActionReconcileResult struct {
	gen          int
	convGen      int
	convRef      string
	kind         string // "goal" 或 "propose"
	cmdID        string
	foundGoal    *uiprotocol.BoardGoal
	foundProp    *uiprotocol.InteractionProposal
	foundReceipt *uiprotocol.InteractionReceipt
	chatOut      *uiprotocol.ChatOut
	client       caller
	caps         uiprotocol.CapabilitiesOut
	err          error
}

type chatActionServiceResult struct {
	gen     int
	convGen int
	convRef string
	binding ActionOfferServiceBinding
	prefill *interactionActionPrefill
	goalID  string
	goalRev uint64
	title   string
	err     error
}

func cloneChatActionOffer(src *uiprotocol.ChatActionOffer) *uiprotocol.ChatActionOffer {
	if src == nil {
		return nil
	}
	cp := *src
	if src.Params.Region != nil {
		r := *src.Params.Region
		cp.Params.Region = &r
	}
	if len(src.Expected.Assertions) > 0 {
		cp.Expected.Assertions = append([]uiprotocol.InteractionOutcomeAssertion(nil), src.Expected.Assertions...)
	}
	if len(src.Preconditions) > 0 {
		cp.Preconditions = append([]uiprotocol.ChatActionPrecondition(nil), src.Preconditions...)
	}
	if src.GrantHint != nil {
		gh := *src.GrantHint
		if len(src.GrantHint.AllowedTargets) > 0 {
			gh.AllowedTargets = append([]uiprotocol.InteractionTargetScopeRule(nil), src.GrantHint.AllowedTargets...)
		}
		cp.GrantHint = &gh
	}
	if len(src.GoalCandidates) > 0 {
		cp.GoalCandidates = append([]uiprotocol.ChatActionGoalCandidate(nil), src.GoalCandidates...)
	}
	if src.GoalDraft != nil {
		gd := *src.GoalDraft
		gd.Draft.Constraints = append([]string(nil), src.GoalDraft.Draft.Constraints...)
		gd.Draft.Acceptance = append([]string(nil), src.GoalDraft.Draft.Acceptance...)
		cp.GoalDraft = &gd
	}
	return &cp
}

func actionOfferKey(offerID, _ string) string {
	return strings.TrimSpace(offerID)
}

func actionOfferDisplayKey(o *uiprotocol.ChatActionOffer) string {
	if o == nil {
		return ""
	}
	return strings.TrimSpace(o.OfferID) + "|" + strings.TrimSpace(o.OfferRevision) + "|" + strings.TrimSpace(o.Readiness)
}

func (a *chatActionState) isConsumed(offerID, offerRev string) bool {
	key := actionOfferKey(offerID, offerRev)
	if key == "" || a.consumed == nil {
		return false
	}
	return a.consumed[key]
}

func (a *chatActionState) markConsumed(offerID, offerRev string) {
	key := actionOfferKey(offerID, offerRev)
	if key == "" {
		return
	}
	if a.consumed == nil {
		a.consumed = map[string]bool{}
	}
	a.consumed[key] = true
}

func (a *chatActionState) clearDraftOrigin() {
	a.draftBeforePresent = false
	a.staleDraft = ""
}

// ActionOfferMCPBrief 描述宿主 L3 受控动作 MCP 的脱敏发现清单、状态、允许作用域与回执摘要。
type ActionOfferMCPBrief struct {
	Status       string
	Brief        string
	CanPropose   bool
	ToolCount    int
	GapCount     int
	ReceiptCount int
}

// ActionOfferMCPHost 为可选宿主能力，向 TUI 暴露当前目标（或无目标只读）的 MCP 发现摘要与按需只读刷新。
type ActionOfferMCPHost interface {
	CurrentActionMCPBrief() ActionOfferMCPBrief
	RefreshActionMCPContext(ctx context.Context, goalID string, goalRevision uint64) (ActionOfferMCPBrief, error)
}

func (m *model) actionOfferHost() ActionOfferHost {
	if m == nil || m.chat.goalHost == nil {
		return nil
	}
	if h, ok := m.chat.goalHost.(ActionOfferHost); ok {
		return h
	}
	return nil
}

func (m *model) actionOfferMCPHost() ActionOfferMCPHost {
	if m == nil || m.chat.goalHost == nil {
		return nil
	}
	if h, ok := m.chat.goalHost.(ActionOfferMCPHost); ok {
		return h
	}
	return nil
}

func (m *model) cancelChatAction() {
	cancelSlot(&m.chat.action.opCancel)
	m.chat.action.opGen++
	cancelSlot(&m.chat.action.mcpRefreshCancel)
	m.chat.action.mcpRefreshGen++
}

func (m *model) resetChatAction() {
	m.cancelChatAction()
	m.chat.action = chatActionState{
		opGen:         m.chat.action.opGen,
		mcpRefreshGen: m.chat.action.mcpRefreshGen,
	}
}

func (m *model) launchChatActionMCPRefresh(goalID string, goalRev uint64, force bool) tea.Cmd {
	mcpHost := m.actionOfferMCPHost()
	gid := strings.TrimSpace(goalID)
	if mcpHost == nil || gid == "" {
		return nil
	}
	c := &m.chat
	a := &c.action
	key := gid + "@" + strconv.FormatUint(goalRev, 10)
	if a.offer != nil && strings.TrimSpace(a.offer.OfferRevision) != "" {
		key += "|" + strings.TrimSpace(a.offer.OfferRevision)
	}
	if !force && a.mcpRefreshKey == key {
		return nil
	}
	cancelSlot(&a.mcpRefreshCancel)
	a.mcpRefreshGen++
	gen := a.mcpRefreshGen
	a.mcpRefreshKey = key
	convGen, convRef := c.convGen, c.ref

	ctx, cancel := context.WithTimeout(context.Background(), chatActionOpTimeout)
	a.mcpRefreshCancel = cancel
	return func() tea.Msg {
		defer cancel()
		brief, err := mcpHost.RefreshActionMCPContext(ctx, gid, goalRev)
		return chatMsg{
			gen:  gen,
			kind: "action",
			action: chatActionMCPRefreshResult{
				gen:     gen,
				convGen: convGen,
				convRef: convRef,
				key:     key,
				brief:   brief,
				err:     err,
			},
		}
	}
}

func (m *model) chatActionGoalIDParam() string {
	return strings.TrimSpace(m.chat.action.selectedGoalID)
}

func (m *model) chatActionBlocksQueue() bool {
	a := &m.chat.action
	if a.phase != chatActionIdle {
		return true
	}
	if a.offer != nil {
		switch a.offer.Readiness {
		case uiprotocol.ChatActionOfferReady,
			uiprotocol.ChatActionOfferNeedsGoal,
			uiprotocol.ChatActionOfferNeedsGoalSelect,
			uiprotocol.ChatActionOfferNeedsGrant:
			return true
		}
	}
	if a.lastProposal != nil && a.lastProposal.Status == "pending" {
		return true
	}
	return false
}

// syncActionOfferFromSnapshot 根据后台 ChatOut 快照同步受控动作提议状态。
// 绝不自动建目标、绝不自动授权、绝不自动提交提案或批准；仅只读投影、按需刷新 MCP 只读发现视图与展示提示。
func (m *model) syncActionOfferFromSnapshot(out uiprotocol.ChatOut) (bool, tea.Cmd) {
	c := &m.chat
	a := &c.action
	if out.Stage != "idle" || out.ActionOffer == nil || strings.TrimSpace(out.ActionOffer.OfferID) == "" {
		if a.offer != nil {
			a.offer = nil
			a.displayedKey = ""
			a.clearDraftOrigin()
		}
		return false, nil
	}

	next := cloneChatActionOffer(out.ActionOffer)
	if strings.TrimSpace(next.ConversationRef) == "" {
		next.ConversationRef = c.ref
	}
	if strings.TrimSpace(next.AgentRef) == "" {
		next.AgentRef = c.agentRef
	}

	newKey := actionOfferDisplayKey(next)
	changed := newKey != a.displayedKey || a.offerConvGen != c.convGen || a.offerConvRef != c.ref
	a.offer = next
	a.offerConvGen = c.convGen
	a.offerConvRef = c.ref
	a.offerInstanceID = firstNonEmpty(strings.TrimSpace(next.BackendInstanceID), strings.TrimSpace(out.InstanceID), strings.TrimSpace(m.caps.InstanceID))

	if strings.TrimSpace(next.GoalID) != "" {
		a.selectedGoalID = strings.TrimSpace(next.GoalID)
		a.selectedGoalRev = next.GoalRevision
		for _, cand := range next.GoalCandidates {
			if cand.GoalID == a.selectedGoalID {
				a.selectedGoalTitle = cand.Title
				break
			}
		}
	}

	if changed {
		a.displayedKey = newKey
		a.opErr = ""
		if curDraft := c.input.Value(); strings.TrimSpace(curDraft) != "" {
			a.draftBeforePresent = true
			a.staleDraft = curDraft
		} else {
			a.clearDraftOrigin()
		}
	}

	// 若之前对该提议记录了最后提案但后台状态已变为 stale，提示用户以最新核验为准；
	// 同一修订提议刚刚提交失败（opErr 非空）时保留显式失败原因，避免被后续只读轮询覆盖。
	if a.phase == chatActionIdle {
		if !changed && a.opErr != "" {
			c.notice = "提交动作提案未通过（未创建提案）：" + a.opErr
		} else {
			c.notice = m.chatActionOfferNotice(next)
		}
	}
	var mcpCmd tea.Cmd
	if strings.TrimSpace(next.GoalID) != "" {
		mcpCmd = m.launchChatActionMCPRefresh(next.GoalID, next.GoalRevision, false)
	}
	return true, mcpCmd
}

func (m *model) chatActionOfferNotice(o *uiprotocol.ChatActionOffer) string {
	if o == nil {
		return ""
	}
	switch o.Readiness {
	case uiprotocol.ChatActionOfferReady:
		if m.chat.action.isConsumed(o.OfferID, o.OfferRevision) && m.chat.action.lastProposal != nil {
			if m.chat.action.lastProposal.Status == "pending" {
				return fmt.Sprintf("动作提案 %s 已提交（待单次审批，未自动执行）；直接回复“打开动作审批”进行核查批准或拒绝。",
					SafeText(m.chat.action.lastProposal.ProposalID))
			}
			return fmt.Sprintf("动作提案 %s 当前状态：%s；可回复“查看动作证据”或“打开工具终端”核查结果。",
				SafeText(m.chat.action.lastProposal.ProposalID), actionProposalStatusLabel(m.chat.action.lastProposal.Status))
		}
		if len(m.chat.queue.items) > 0 {
			return "受控动作已就绪：核对上方动作、对象、权限与预期后直接回复“提交动作提案”（仅提交待审，不自动批准）；待发队列已暂停（F6 查看）。"
		}
		return "受控动作已就绪：核对上方动作、对象、权限与预期后直接回复“提交动作提案”（仅提交待审，不自动批准）；也可继续输入修改需求。"
	case uiprotocol.ChatActionOfferNeedsGoal:
		return "当前空工程尚无活动目标：确认上方目标草稿后直接回复“建立持久目标”（无需绑定编程或客服套件，也无需额外配置）。"
	case uiprotocol.ChatActionOfferNeedsGoalSelect:
		return fmt.Sprintf("检测到 %d 个活动目标：请直接回复“选择目标 1”等编号选定目标（严禁跨目标借用授权）。", len(o.GoalCandidates))
	case uiprotocol.ChatActionOfferNeedsGrant:
		return "当前目标缺少对应范围授权：直接回复“打开工具授权”按首屏预填授予最小权限（未自动授权），或回复“打开工具终端”管理权限。"
	case uiprotocol.ChatActionOfferNeedsClarification:
		return "目标存在歧义（绝不猜测窗口）：请直接输入自然语言澄清具体窗口或对象，或回复“打开工具终端”核对受信窗口绑定。"
	case uiprotocol.ChatActionOfferDriverUnavailable:
		return "受控动作驱动当前不可用：无法提交提案；可回复“打开工具终端”核查驱动状态，或修复后按 Ctrl+R 重新核验。"
	case uiprotocol.ChatActionOfferBlocked:
		return "受控动作已被安全策略或只读模式阻止：" + humanizeActionOfferText(firstNonEmpty(o.BlockReason, "不符合安全边界"))
	case uiprotocol.ChatActionOfferStale:
		return "受控动作提议已失效（目标修订、驱动或授权已变化）：请按 Ctrl+R 核实最新状态或重新描述需求。"
	default:
		return "已收到受控动作提议，请核对上方状态与核验条件。"
	}
}

type chatActionCommandKind int

const (
	chatActionCmdNone chatActionCommandKind = iota
	chatActionCmdPropose
	chatActionCmdCreateGoal
	chatActionCmdSelectGoal
	chatActionCmdOpenGrant
	chatActionCmdOpenGrants
	chatActionCmdOpenReview
	chatActionCmdOpenEvidence
	chatActionCmdOpenTools
	chatActionCmdBulkAuthBlocked
)

func parseChatActionCommand(text string) (chatActionCommandKind, int) {
	norm, ok := normalizeStrictExactPhrase(text)
	if !ok {
		return chatActionCmdNone, 0
	}
	switch norm {
	case "提交动作提案", "确认动作提案", "提交提案", "确认提交提案", "确认提交动作提案", "提交这个动作":
		return chatActionCmdPropose, 0
	case "建立持久目标", "确认建立目标", "建立目标", "创建持久目标", "创建目标":
		return chatActionCmdCreateGoal, 0
	case "打开工具授权", "去授权", "打开授权", "授予范围权限", "配置工具授权":
		return chatActionCmdOpenGrant, 0
	case "管理工具有效授权", "撤销工具授权", "查看工具权限", "管理授权", "撤销授权":
		return chatActionCmdOpenGrants, 0
	case "打开动作审批", "核查动作提案", "去审批动作", "审批动作", "审批提案":
		return chatActionCmdOpenReview, 0
	case "查看动作证据", "查看证据", "看动作证据":
		return chatActionCmdOpenEvidence, 0
	case "打开工具终端", "打开受控工具", "核对动作结果", "核对动作回执":
		return chatActionCmdOpenTools, 0
	case "全部授权", "自动批准", "直接执行", "跳过审批":
		return chatActionCmdBulkAuthBlocked, 0
	}
	for _, prefix := range []string{"选择目标", "目标选", "选目标", "目标"} {
		if strings.HasPrefix(norm, prefix) {
			rest := strings.TrimSpace(strings.TrimPrefix(norm, prefix))
			if rest == "" {
				continue
			}
			n, err := strconv.Atoi(rest)
			if err == nil && n > 0 {
				return chatActionCmdSelectGoal, n
			}
		}
	}
	return chatActionCmdNone, 0
}

// handleChatActionSubmit 拦截主对话中与受控动作（ActionOffer）相关的明确命令。
// 严禁队列/粘贴/展示前预填文本触发写操作；严禁“全部授权”自动批准或授权。
func (m *model) handleChatActionSubmit(text string) (bool, tea.Cmd) {
	c := &m.chat
	a := &c.action
	g := &c.goal

	cmdKind, goalIndex := parseChatActionCommand(text)
	hasContext := a.offer != nil || a.phase != chatActionIdle || a.lastProposal != nil || a.lastReceipt != nil
	if !hasContext {
		return false, nil
	}

	// “全部授权”等在存在受控动作提议/待审提案且无正式编程 GoalOffer 时必须被严格阻断。
	if cmdKind == chatActionCmdBulkAuthBlocked {
		if g.offer != nil {
			// 若当前存在正式编程 GoalOffer，交由 chat_goal_flow.go 处理。
			return false, nil
		}
		c.notice = "“全部授权”或跳过审批不能授予浏览器/桌面权限，也不能自动批准受控动作；请按上方指引逐项确认提案与单次审批。"
		return true, nil
	}

	if cmdKind == chatActionCmdNone {
		// 非动作命令的普通输入交回顾问继续修订或澄清，绝不误触任何授权或提案。
		return false, nil
	}

	// 在途或结果待核对时阻止任何重复提交。
	switch a.phase {
	case chatActionCreatingGoal:
		c.notice = fmt.Sprintf("正在按草稿建立持久目标（命令 %s），未重复提交；按 Esc 仅停止本机等待。", SafeText(a.opCmdID))
		return true, nil
	case chatActionGoalUncertain:
		c.notice = fmt.Sprintf("上次建立持久目标（命令 %s）结果未确认（后台可能已创建），未重复提交；请按 Ctrl+R 只读核对。", SafeText(a.opCmdID))
		return true, nil
	case chatActionProposing:
		c.notice = fmt.Sprintf("正在提交受控动作提案（命令 %s），未重复提交；按 Esc 仅停止本机等待。", SafeText(a.opCmdID))
		return true, nil
	case chatActionProposeUncertain:
		c.notice = fmt.Sprintf("上次动作提案（命令 %s）回执丢失且结果未确认，未重发；请按 Ctrl+R 只读核对。", SafeText(a.opCmdID))
		return true, nil
	case chatActionReconciling:
		c.notice = "正在只读核对受控动作最新状态，请稍候；按 Esc 仅停止本机等待。"
		return true, nil
	case chatActionResolvingService:
		c.notice = "正在核验正式服务实例，请稍候；按 Esc 仅停止本机等待。"
		return true, nil
	}

	// 所有动作命令均禁止粘贴与待发队列撤回内容触发；写操作与目标切换同时禁止展示前预填文本触发。
	if g.draftPasted {
		c.notice = "粘贴内容不能触发受控动作确认或目标操作（零副作用）；请清空输入框后直接手动输入。"
		return true, nil
	}
	if g.draftFromQueue {
		c.notice = "待发队列撤回的内容不能触发受控动作确认（零副作用）；请清空输入框后直接手动输入。"
		return true, nil
	}
	requiresFreshAfterPresent := cmdKind == chatActionCmdPropose || cmdKind == chatActionCmdCreateGoal || cmdKind == chatActionCmdSelectGoal
	if requiresFreshAfterPresent && a.draftBeforePresent && text == a.staleDraft {
		c.notice = "当前输入是在该动作提议展示前写下的（未提交）；请核对上方最新内容后清空并重新手动输入。"
		return true, nil
	}

	switch cmdKind {
	case chatActionCmdPropose:
		return true, m.handleChatActionProposeConfirm()
	case chatActionCmdCreateGoal:
		return true, m.handleChatActionCreateGoalConfirm()
	case chatActionCmdSelectGoal:
		return true, m.handleChatActionSelectGoal(goalIndex)
	case chatActionCmdOpenGrant:
		return true, m.handleChatActionOpenGrant()
	case chatActionCmdOpenGrants:
		return true, m.handleChatActionOpenGrantsSection()
	case chatActionCmdOpenReview:
		return true, m.handleChatActionOpenReview()
	case chatActionCmdOpenEvidence:
		return true, m.handleChatActionOpenEvidence()
	case chatActionCmdOpenTools:
		return true, m.handleChatActionOpenTools()
	}
	return false, nil
}

func (m *model) handleChatActionProposeConfirm() tea.Cmd {
	c := &m.chat
	a := &c.action
	if a.offer == nil || c.stage != "idle" {
		c.notice = "当前没有可提交的受控动作提议。"
		return nil
	}
	if c.pending != nil || c.polling || c.chatCancelling() {
		c.notice = "正在同步当前对话状态，请稍候再确认提交动作提案。"
		return nil
	}
	o := a.offer
	switch o.Readiness {
	case uiprotocol.ChatActionOfferNeedsGoal:
		c.notice = "当前空工程尚无活动目标，暂不可提交动作提案；请先手动回复“建立持久目标”。"
		return nil
	case uiprotocol.ChatActionOfferNeedsGoalSelect:
		c.notice = "当前存在多个活动目标，暂不可提交动作提案；请先手动回复“选择目标 1”等编号选定目标。"
		return nil
	case uiprotocol.ChatActionOfferNeedsGrant:
		c.notice = "当前目标缺少对应作用域/范围授权，暂不可提交动作提案；请先回复“打开工具授权”授予最小权限。"
		return nil
	case uiprotocol.ChatActionOfferNeedsClarification:
		c.notice = "目标窗口或驱动存在歧义（绝不猜测窗口），暂不可提交；请先输入自然语言澄清。"
		return nil
	case uiprotocol.ChatActionOfferDriverUnavailable:
		c.notice = "受控动作驱动当前不可用，无法提交动作提案；请回复“打开工具终端”检查驱动状态。"
		return nil
	case uiprotocol.ChatActionOfferBlocked:
		c.notice = "受控动作已被安全策略或只读模式阻止：" + SafeText(firstNonEmpty(o.BlockReason, "不允许执行"))
		return nil
	case uiprotocol.ChatActionOfferStale:
		c.notice = "该受控动作提议已因修订/授权/驱动变化失效，不可复用；请按 Ctrl+R 核实最新状态。"
		return nil
	}
	if !o.ReadyToPropose || o.Readiness != uiprotocol.ChatActionOfferReady {
		c.notice = "当前受控动作未满足就绪条件，未提交提案。"
		return nil
	}
	if a.isConsumed(o.OfferID, o.OfferRevision) {
		if a.lastProposal != nil && a.lastProposal.Status == "pending" {
			c.notice = fmt.Sprintf("该修订的动作提议已提交为待审提案 %s，未重复提交；请回复“打开动作审批”核查批准或拒绝。",
				SafeText(a.lastProposal.ProposalID))
		} else {
			c.notice = "该受控动作提议已提交过，未重复提交。"
		}
		return nil
	}
	cmdID := newInteractionCmdID("chatprop")
	if cmdID == "" {
		c.notice = "无法生成提案命令编号，未提交；请稍后重试。"
		return nil
	}

	offerCopy := *cloneChatActionOffer(o)
	c.input.SetValue("")
	c.goal.clearDraftOrigin()
	a.clearDraftOrigin()
	m.closeChatMenu("")
	if len(c.queue.items) > 0 {
		c.queue.pause("已确认提交受控动作提案，待发队列已暂停；按 F6 查看或恢复。")
	}
	return m.launchChatActionPropose(offerCopy, cmdID)
}

func (m *model) launchChatActionPropose(offer uiprotocol.ChatActionOffer, cmdID string) tea.Cmd {
	c := &m.chat
	a := &c.action
	cancelSlot(&a.opCancel)
	a.opGen++
	gen := a.opGen
	convGen, convRef := c.convGen, c.ref
	a.phase = chatActionProposing
	a.opCmdID = cmdID
	a.opOfferID = offer.OfferID
	a.opOfferRev = offer.OfferRevision
	a.opGoalID = offer.GoalID
	a.opGoalRev = offer.GoalRevision
	a.opRunID = offer.RunID
	a.opStepID = offer.StepID
	a.opDriverID = offer.DriverID
	a.opAction = offer.Action
	a.opParamsDigest = offer.ParamsDigest
	a.opErr = ""
	c.notice = fmt.Sprintf("正在复核修订并提交受控动作提案（命令 %s，仅创建待审提案，绝不自动批准）… Esc 仅停止本机等待。", SafeText(cmdID))

	ctx, cancel := context.WithTimeout(context.Background(), chatActionOpTimeout)
	a.opCancel = cancel

	host := m.actionOfferHost()
	chatClient := m.client
	svcClient := m.resolveCachedActionClient()
	expectedInst := firstNonEmpty(strings.TrimSpace(a.serviceCaps.InstanceID), strings.TrimSpace(m.caps.InstanceID))
	if svcClient == nil {
		svcClient = m.client
	}

	return func() tea.Msg {
		defer cancel()
		if host != nil {
			res, err := host.ProposeAction(ctx, offer, cmdID)
			return chatMsg{
				gen:  gen,
				kind: "action",
				action: chatActionProposeResult{
					gen:      gen,
					convGen:  convGen,
					convRef:  convRef,
					offerID:  offer.OfferID,
					offerRev: offer.OfferRevision,
					cmdID:    cmdID,
					result:   res,
					err:      err,
				},
			}
		}

		// 无宿主桥接时的直连路径（例如单测/直接连正式后台）：同样先经 ui.chat.get 复核修订一致再提交 ui.interaction.propose。
		var liveChat uiprotocol.ChatOut
		if err := chatClient.Call(ctx, uiprotocol.FuncChatGet, uiprotocol.ChatGetArgs{
			ConversationRef:       convRef,
			SupportsDraftQuestion: true,
			GoalID:                offer.GoalID,
		}, &liveChat); err != nil {
			return chatMsg{
				gen:  gen,
				kind: "action",
				action: chatActionProposeResult{
					gen: gen, convGen: convGen, convRef: convRef,
					offerID: offer.OfferID, offerRev: offer.OfferRevision, cmdID: cmdID,
					err: fmt.Errorf("提交前核实动作提议修订失败：%w", err),
				},
			}
		}
		if expectedInst != "" && strings.TrimSpace(liveChat.InstanceID) != "" && strings.TrimSpace(liveChat.InstanceID) != expectedInst {
			return chatMsg{
				gen:  gen,
				kind: "action",
				action: chatActionProposeResult{
					gen: gen, convGen: convGen, convRef: convRef,
					offerID: offer.OfferID, offerRev: offer.OfferRevision, cmdID: cmdID,
					err: errors.New("后台实例已变化，旧动作提议不可提交，请重新核对"),
				},
			}
		}
		if liveChat.ActionOffer == nil || liveChat.ActionOffer.OfferID != offer.OfferID || liveChat.ActionOffer.CommandID != offer.CommandID {
			return chatMsg{
				gen:  gen,
				kind: "action",
				action: chatActionProposeResult{
					gen: gen, convGen: convGen, convRef: convRef,
					offerID: offer.OfferID, offerRev: offer.OfferRevision, cmdID: cmdID,
					liveOffer: cloneChatActionOffer(liveChat.ActionOffer),
					err:       errors.New("受控动作提议已过期或已被新轮次替代，未提交提案"),
				},
			}
		}
		live := *liveChat.ActionOffer
		if live.Readiness == uiprotocol.ChatActionOfferStale || live.OfferRevision != offer.OfferRevision || !live.ReadyToPropose ||
			live.Action != offer.Action || live.RequiredScope != offer.RequiredScope || live.ParamsDigest != offer.ParamsDigest {
			return chatMsg{
				gen:  gen,
				kind: "action",
				action: chatActionProposeResult{
					gen: gen, convGen: convGen, convRef: convRef,
					offerID: offer.OfferID, offerRev: offer.OfferRevision, cmdID: cmdID,
					liveOffer: cloneChatActionOffer(&live),
					err:       errors.New("目标修订、驱动、参数或授权已变化，旧动作提议已失效，请先核实最新状态"),
				},
			}
		}
		instID := firstNonEmpty(strings.TrimSpace(liveChat.InstanceID), expectedInst)
		args, ok := live.BuildInteractionProposeArgs(cmdID, instID)
		if !ok || args.ActionOffer == nil {
			return chatMsg{
				gen:  gen,
				kind: "action",
				action: chatActionProposeResult{
					gen: gen, convGen: convGen, convRef: convRef,
					offerID: offer.OfferID, offerRev: offer.OfferRevision, cmdID: cmdID,
					liveOffer: cloneChatActionOffer(&live),
					err:       errors.New("受控动作提议缺少有效的实例或目标绑定参数，无法提交动作提案"),
				},
			}
		}
		var out uiprotocol.InteractionProposeOut
		var err error
		if cDirect, ok := svcClient.(*uiclient.Client); ok {
			out, err = cDirect.InteractionPropose(ctx, args)
		} else {
			err = svcClient.Call(ctx, uiprotocol.FuncInteractionPropose, args, &out)
		}
		if err != nil {
			return chatMsg{
				gen:  gen,
				kind: "action",
				action: chatActionProposeResult{
					gen: gen, convGen: convGen, convRef: convRef,
					offerID: offer.OfferID, offerRev: offer.OfferRevision, cmdID: cmdID,
					err: err,
				},
			}
		}
		var caps uiprotocol.CapabilitiesOut
		caps.InstanceID = firstNonEmpty(strings.TrimSpace(out.InstanceID), instID)
		if wsID := strings.TrimSpace(live.WorkspaceID); wsID != "" {
			caps.Workspace = &uiprotocol.WorkspaceIdentityOut{WorkspaceID: wsID}
		}
		var typedClient *uiclient.Client
		if cDirect, ok := svcClient.(*uiclient.Client); ok {
			typedClient = cDirect
		}
		return chatMsg{
			gen:  gen,
			kind: "action",
			action: chatActionProposeResult{
				gen: gen, convGen: convGen, convRef: convRef,
				offerID: offer.OfferID, offerRev: offer.OfferRevision, cmdID: cmdID,
				result: ActionOfferProposalResult{
					Client:       typedClient,
					Caps:         caps,
					Proposal:     out.Proposal,
					GoalID:       live.GoalID,
					GoalRevision: live.GoalRevision,
					WorkspaceID:  live.WorkspaceID,
					Replayed:     out.Replayed,
				},
			},
		}
	}
}

func (m *model) handleChatActionCreateGoalConfirm() tea.Cmd {
	c := &m.chat
	a := &c.action
	if a.offer == nil || c.stage != "idle" {
		c.notice = "当前没有可建立的空工程目标草稿。"
		return nil
	}
	if c.pending != nil || c.polling || c.chatCancelling() {
		c.notice = "正在同步当前对话状态，请稍候再建立持久目标。"
		return nil
	}
	o := a.offer
	if o.Readiness != uiprotocol.ChatActionOfferNeedsGoal || o.GoalDraft == nil {
		c.notice = "当前动作提议无需新建目标或缺少目标草稿（不会强塞编程/客服套件）。"
		return nil
	}
	if o.GoalDraft.RequiresSuiteBinding {
		c.notice = "空工程受控动作目标不得要求强制绑定编程或预置演示客服套件，已拒绝。"
		return nil
	}
	cmdID := newInteractionCmdID("actgoal")
	if cmdID == "" {
		c.notice = "无法生成命令编号，未建立持久目标；请稍后重试。"
		return nil
	}
	offerCopy := *cloneChatActionOffer(o)
	c.input.SetValue("")
	c.goal.clearDraftOrigin()
	a.clearDraftOrigin()
	m.closeChatMenu("")
	if len(c.queue.items) > 0 {
		c.queue.pause("正在建立持久目标，待发队列已暂停；按 F6 查看或恢复。")
	}
	return m.launchChatActionCreateGoal(offerCopy, cmdID)
}

func (m *model) launchChatActionCreateGoal(offer uiprotocol.ChatActionOffer, cmdID string) tea.Cmd {
	c := &m.chat
	a := &c.action
	cancelSlot(&a.opCancel)
	a.opGen++
	gen := a.opGen
	convGen, convRef := c.convGen, c.ref
	a.phase = chatActionCreatingGoal
	a.opCmdID = cmdID
	a.opOfferID = offer.OfferID
	a.opOfferRev = offer.OfferRevision
	a.opGoalTitle = offer.GoalDraft.Draft.Title
	a.opErr = ""
	c.notice = fmt.Sprintf("正在经正式服务建立持久议题与目标（命令 %s，无需绑定编程或客服套件）… Esc 仅停止本机等待。", SafeText(cmdID))

	ctx, cancel := context.WithTimeout(context.Background(), chatActionOpTimeout)
	a.opCancel = cancel

	host := m.actionOfferHost()
	svcClient := m.resolveCachedActionClient()
	if svcClient == nil {
		svcClient = m.client
	}
	expectedInst := firstNonEmpty(strings.TrimSpace(a.serviceCaps.InstanceID), strings.TrimSpace(m.caps.InstanceID))
	wsID := strings.TrimSpace(offer.WorkspaceID)
	if wsID == "" && m.caps.Workspace != nil {
		wsID = strings.TrimSpace(m.caps.Workspace.WorkspaceID)
	}

	return func() tea.Msg {
		defer cancel()
		if host != nil {
			created, err := host.CreateActionGoal(ctx, offer, cmdID)
			return chatMsg{
				gen:  gen,
				kind: "action",
				action: chatActionGoalCreateResult{
					gen: gen, convGen: convGen, convRef: convRef,
					offerID: offer.OfferID, cmdID: cmdID,
					created: created, err: err,
				},
			}
		}

		// 直连路径（无宿主桥接的单测/直接连正式后台）：按 GoalDraft 经 ui.board.apply 建立持久 Topic + Goal。
		draft := offer.GoalDraft
		topicArgs := uiprotocol.BoardApplyArgs{
			Action:                    uiprotocol.BoardActionCreateTopic,
			CommandID:                 cmdID + "-t",
			Title:                     draft.TopicTitle,
			Summary:                   draft.TopicSummary,
			ExpectedBackendInstanceID: expectedInst,
		}
		var topicOut uiprotocol.BoardOut
		if err := svcClient.Call(ctx, uiprotocol.FuncBoardApply, topicArgs, &topicOut); err != nil {
			return chatMsg{
				gen:  gen,
				kind: "action",
				action: chatActionGoalCreateResult{
					gen: gen, convGen: convGen, convRef: convRef,
					offerID: offer.OfferID, cmdID: cmdID,
					err: fmt.Errorf("创建持久议题失败：%w", err),
				},
			}
		}
		topicID := ""
		if topicOut.Receipt != nil {
			topicID = strings.TrimSpace(topicOut.Receipt.TargetID)
		}
		if topicID == "" {
			for _, tp := range topicOut.Topics {
				if tp.Title == draft.TopicTitle {
					topicID = tp.ID
					break
				}
			}
		}
		if topicID == "" {
			return chatMsg{
				gen:  gen,
				kind: "action",
				action: chatActionGoalCreateResult{
					gen: gen, convGen: convGen, convRef: convRef,
					offerID: offer.OfferID, cmdID: cmdID,
					err: errors.New("创建持久议题后未返回有效议题标识"),
				},
			}
		}
		goalArgs := uiprotocol.BoardApplyArgs{
			Action:                    uiprotocol.BoardActionCreateGoal,
			CommandID:                 cmdID + "-g",
			TopicID:                   topicID,
			Title:                     draft.Draft.Title,
			Objective:                 draft.Draft.Objective,
			Constraints:               append([]string(nil), draft.Draft.Constraints...),
			Acceptance:                append([]string(nil), draft.Draft.Acceptance...),
			Note:                      draft.Draft.Note,
			ExpectedBackendInstanceID: firstNonEmpty(strings.TrimSpace(topicOut.InstanceID), expectedInst),
		}
		var goalOut uiprotocol.BoardOut
		if err := svcClient.Call(ctx, uiprotocol.FuncBoardApply, goalArgs, &goalOut); err != nil {
			return chatMsg{
				gen:  gen,
				kind: "action",
				action: chatActionGoalCreateResult{
					gen: gen, convGen: convGen, convRef: convRef,
					offerID: offer.OfferID, cmdID: cmdID,
					err: fmt.Errorf("创建持久目标失败：%w", err),
				},
			}
		}
		goalID := ""
		if goalOut.Receipt != nil {
			goalID = strings.TrimSpace(goalOut.Receipt.TargetID)
		}
		var goalRev uint64
		goalTitle := draft.Draft.Title
		for _, gItem := range goalOut.Goals {
			if (goalID != "" && gItem.ID == goalID) || (goalID == "" && gItem.TopicID == topicID && gItem.Title == draft.Draft.Title) {
				goalID = gItem.ID
				goalRev = gItem.Revision
				goalTitle = gItem.Title
				break
			}
		}
		if goalID == "" {
			return chatMsg{
				gen:  gen,
				kind: "action",
				action: chatActionGoalCreateResult{
					gen: gen, convGen: convGen, convRef: convRef,
					offerID: offer.OfferID, cmdID: cmdID,
					err: errors.New("创建持久目标后未返回有效目标标识"),
				},
			}
		}
		var caps uiprotocol.CapabilitiesOut
		caps.InstanceID = firstNonEmpty(strings.TrimSpace(goalOut.InstanceID), expectedInst)
		if goalOut.Workspace != nil {
			wsCopy := *goalOut.Workspace
			caps.Workspace = &wsCopy
		}
		var typedClient *uiclient.Client
		if cDirect, ok := svcClient.(*uiclient.Client); ok {
			typedClient = cDirect
		}
		return chatMsg{
			gen:  gen,
			kind: "action",
			action: chatActionGoalCreateResult{
				gen: gen, convGen: convGen, convRef: convRef,
				offerID: offer.OfferID, cmdID: cmdID,
				created: ActionOfferGoalCreated{
					Client:       typedClient,
					Caps:         caps,
					TopicID:      topicID,
					GoalID:       goalID,
					GoalRevision: goalRev,
					GoalTitle:    goalTitle,
					WorkspaceID:  wsID,
					Replayed:     goalOut.Receipt != nil && goalOut.Receipt.Replayed,
				},
			},
		}
	}
}

func (m *model) handleChatActionSelectGoal(index int) tea.Cmd {
	c := &m.chat
	a := &c.action
	if a.offer == nil || len(a.offer.GoalCandidates) == 0 {
		c.notice = "当前没有可供选择的多个活动目标候选。"
		return nil
	}
	if index < 1 || index > len(a.offer.GoalCandidates) {
		c.notice = fmt.Sprintf("目标编号超出范围：请输入 1 到 %d 之间的编号（例如“选择目标 1”）。", len(a.offer.GoalCandidates))
		return nil
	}
	cand := a.offer.GoalCandidates[index-1]
	nextGoalID := strings.TrimSpace(cand.GoalID)
	if a.lastProposalGoalID != "" && a.lastProposalGoalID != nextGoalID {
		// 切换目标时清空原目标的提案/回执摘要，防止跨目标混淆或误以为继承原目标权限。
		a.lastProposal = nil
		a.lastReceipt = nil
		a.lastProposalGoalID = ""
		a.lastProposalGoalTitle = ""
		a.lastProposalGoalRev = 0
	}
	a.selectedGoalID = nextGoalID
	a.selectedGoalTitle = strings.TrimSpace(cand.Title)
	a.selectedGoalRev = cand.GoalRevision
	c.input.SetValue("")
	c.goal.clearDraftOrigin()
	a.clearDraftOrigin()
	m.closeChatMenu("")
	c.notice = fmt.Sprintf("已选定目标「%s」（修订 r%d），正在向后台只读核验该目标的真实权限与前置条件（不借用其他目标授权）…",
		SafeText(cand.Title), cand.GoalRevision)
	return tea.Batch(m.startChatPollNow(), m.launchChatActionMCPRefresh(nextGoalID, cand.GoalRevision, true))
}

func (m *model) handleChatActionOpenGrantsSection() tea.Cmd {
	c := &m.chat
	goalID, goalRev, goalTitle := m.currentActionTargetGoal()
	sec := interactionSecGrants
	if goalID == "" {
		sec = interactionSecDrivers
	}
	prefill := &interactionActionPrefill{
		kind:    interactionPrefillMain,
		section: sec,
	}
	c.input.SetValue("")
	c.goal.clearDraftOrigin()
	c.action.clearDraftOrigin()
	m.closeChatMenu("")
	return m.openChatActionInteraction(prefill, goalID, goalRev, goalTitle)
}

func (m *model) handleChatActionOpenGrant() tea.Cmd {
	c := &m.chat
	a := &c.action
	goalID, goalRev, goalTitle := m.currentActionTargetGoal()
	if goalID == "" {
		if a.offer != nil && a.offer.Readiness == uiprotocol.ChatActionOfferNeedsGoal {
			c.notice = "空工程尚无活动目标，请先回复“建立持久目标”后再进行工具授权。"
			return nil
		}
		if a.offer != nil && a.offer.Readiness == uiprotocol.ChatActionOfferNeedsGoalSelect {
			c.notice = "请先回复“选择目标 1”等编号选定具体目标，再授予该目标的最小权限（严禁跨目标借用授权）。"
			return nil
		}
		c.notice = "当前尚未绑定活动目标，请先建立或选择目标后再授权。"
		return nil
	}
	prefill := &interactionActionPrefill{
		kind:    interactionPrefillGrant,
		section: interactionSecGrants,
	}
	if a.offer != nil {
		prefill.driverID = strings.TrimSpace(a.offer.DriverID)
		prefill.requiredScope = strings.TrimSpace(a.offer.RequiredScope)
		prefill.target = a.offer.Target
		if a.offer.GrantHint != nil {
			if prefill.driverID == "" {
				prefill.driverID = strings.TrimSpace(a.offer.GrantHint.DriverID)
			}
			if prefill.requiredScope == "" {
				prefill.requiredScope = strings.TrimSpace(a.offer.GrantHint.RequiredScope)
			}
			if len(a.offer.GrantHint.AllowedTargets) > 0 {
				prefill.allowedTargets = append([]uiprotocol.InteractionTargetScopeRule(nil), a.offer.GrantHint.AllowedTargets...)
			}
			prefill.needsWinBind = a.offer.GrantHint.NeedsWindowBinding
		}
	}
	c.input.SetValue("")
	c.goal.clearDraftOrigin()
	a.clearDraftOrigin()
	m.closeChatMenu("")
	return m.openChatActionInteraction(prefill, goalID, goalRev, goalTitle)
}

func (m *model) handleChatActionOpenReview() tea.Cmd {
	c := &m.chat
	a := &c.action
	goalID, goalRev, goalTitle := m.currentActionTargetGoal()
	propID := ""
	if a.lastProposal != nil {
		switch strings.TrimSpace(a.lastProposal.Status) {
		case "rejected":
			c.notice = fmt.Sprintf("动作提案 %s 已拒绝（未执行），不会再发起审批；如需重新处理请直接输入自然语言说明，或回复“打开工具终端”查看记录。",
				SafeText(a.lastProposal.ProposalID))
			return nil
		case "executed", "approved":
			c.notice = fmt.Sprintf("动作提案 %s 已完成审批（当前状态：%s）；可回复“查看动作证据”或“打开工具终端”核查结果。",
				SafeText(a.lastProposal.ProposalID), actionProposalStatusLabel(a.lastProposal.Status))
			return nil
		}
		propID = strings.TrimSpace(a.lastProposal.ProposalID)
		if a.lastProposalGoalID != "" {
			goalID = a.lastProposalGoalID
			goalRev = a.lastProposalGoalRev
			goalTitle = firstNonEmpty(a.lastProposalGoalTitle, goalTitle)
		}
	}
	if goalID == "" {
		c.notice = "当前没有绑定目标的待审动作提案。"
		return nil
	}
	prefill := &interactionActionPrefill{
		kind:       interactionPrefillReview,
		section:    interactionSecProposals,
		proposalID: propID,
	}
	c.input.SetValue("")
	c.goal.clearDraftOrigin()
	a.clearDraftOrigin()
	m.closeChatMenu("")
	return m.openChatActionInteraction(prefill, goalID, goalRev, goalTitle)
}

func (m *model) handleChatActionOpenEvidence() tea.Cmd {
	c := &m.chat
	a := &c.action
	goalID, goalRev, goalTitle := m.currentActionTargetGoal()
	receiptID := ""
	propID := ""
	if a.lastReceipt != nil {
		receiptID = strings.TrimSpace(a.lastReceipt.ReceiptID)
		propID = strings.TrimSpace(a.lastReceipt.ProposalID)
	}
	if propID == "" && a.lastProposal != nil {
		propID = strings.TrimSpace(a.lastProposal.ProposalID)
	}
	if a.lastProposalGoalID != "" {
		goalID = a.lastProposalGoalID
		goalRev = a.lastProposalGoalRev
		goalTitle = firstNonEmpty(a.lastProposalGoalTitle, goalTitle)
	}
	if goalID == "" {
		c.notice = "当前没有可查看的受控动作证据。"
		return nil
	}
	prefill := &interactionActionPrefill{
		kind:       interactionPrefillEvidence,
		section:    interactionSecReceipts,
		receiptID:  receiptID,
		proposalID: propID,
	}
	c.input.SetValue("")
	c.goal.clearDraftOrigin()
	a.clearDraftOrigin()
	m.closeChatMenu("")
	return m.openChatActionInteraction(prefill, goalID, goalRev, goalTitle)
}

func (m *model) handleChatActionOpenTools() tea.Cmd {
	c := &m.chat
	a := &c.action
	goalID, goalRev, goalTitle := m.currentActionTargetGoal()
	sec := interactionSecProposals
	if goalID == "" {
		sec = interactionSecDrivers
	} else if a.offer != nil {
		switch a.offer.Readiness {
		case uiprotocol.ChatActionOfferDriverUnavailable:
			sec = interactionSecDrivers
		case uiprotocol.ChatActionOfferNeedsGrant:
			sec = interactionSecGrants
		}
	}
	prefill := &interactionActionPrefill{
		kind:    interactionPrefillMain,
		section: sec,
	}
	c.input.SetValue("")
	c.goal.clearDraftOrigin()
	a.clearDraftOrigin()
	m.closeChatMenu("")
	return m.openChatActionInteraction(prefill, goalID, goalRev, goalTitle)
}

func (m *model) currentActionTargetGoal() (goalID string, goalRev uint64, goalTitle string) {
	a := &m.chat.action
	if a.offer != nil && strings.TrimSpace(a.offer.GoalID) != "" {
		goalID = strings.TrimSpace(a.offer.GoalID)
		goalRev = a.offer.GoalRevision
		goalTitle = a.selectedGoalTitle
		return
	}
	if strings.TrimSpace(a.selectedGoalID) != "" {
		return strings.TrimSpace(a.selectedGoalID), a.selectedGoalRev, a.selectedGoalTitle
	}
	if strings.TrimSpace(a.lastProposalGoalID) != "" {
		return strings.TrimSpace(a.lastProposalGoalID), a.lastProposalGoalRev, a.lastProposalGoalTitle
	}
	return "", 0, ""
}

func (m *model) resolveCachedActionClient() caller {
	if m.chat.action.serviceClient != nil {
		return m.chat.action.serviceClient
	}
	return nil
}

func (m *model) bindActionFormalService(client caller, caps uiprotocol.CapabilitiesOut) {
	if client == nil {
		return
	}
	a := &m.chat.action
	a.serviceClient = client
	a.serviceCaps = caps
	a.backendChanged = false
	if client != m.client {
		m.bindBoardBackend(client, caps, caps.Workspace)
	}
}

// openChatActionInteraction 在打开复用工具终端前，如已接入 ActionOfferHost 且尚未绑定独立受管正式服务，
// 先通过宿主异步解析正式服务实例，确保有受管配置时绝不错用预览实例。
func (m *model) openChatActionInteraction(prefill *interactionActionPrefill, goalID string, goalRev uint64, goalTitle string) tea.Cmd {
	return m.openChatActionInteractionWithResolve(prefill, goalID, goalRev, goalTitle, false)
}

func (m *model) openChatActionInteractionWithResolve(prefill *interactionActionPrefill, goalID string, goalRev uint64, goalTitle string, skipResolve bool) tea.Cmd {
	c := &m.chat
	a := &c.action
	if host := m.actionOfferHost(); host != nil && !skipResolve && (a.serviceClient == nil || a.serviceClient == m.client || a.backendChanged) {
		cancelSlot(&a.opCancel)
		a.opGen++
		gen := a.opGen
		convGen, convRef := c.convGen, c.ref
		a.phase = chatActionResolvingService
		a.pendingOpen = prefill
		c.notice = "正在核验并连接当前工程正式后台实例…"
		ctx, cancel := context.WithTimeout(context.Background(), chatActionOpTimeout)
		a.opCancel = cancel
		return func() tea.Msg {
			defer cancel()
			binding, err := host.ResolveActionService(ctx)
			return chatMsg{
				gen:  gen,
				kind: "action",
				action: chatActionServiceResult{
					gen: gen, convGen: convGen, convRef: convRef,
					binding: binding, prefill: prefill,
					goalID: goalID, goalRev: goalRev, title: goalTitle,
					err: err,
				},
			}
		}
	}

	svcClient := m.resolveCachedActionClient()
	instID := strings.TrimSpace(a.serviceCaps.InstanceID)
	wsID := ""
	if a.serviceCaps.Workspace != nil {
		wsID = strings.TrimSpace(a.serviceCaps.Workspace.WorkspaceID)
	}
	if svcClient == nil {
		svcClient = m.client
		instID = firstNonEmpty(instID, strings.TrimSpace(m.caps.InstanceID))
	}
	if wsID == "" && a.offer != nil {
		wsID = strings.TrimSpace(a.offer.WorkspaceID)
	}
	if wsID == "" && m.caps.Workspace != nil {
		wsID = strings.TrimSpace(m.caps.Workspace.WorkspaceID)
	}
	return m.openInteractionFromChat(interactionChatOpenRequest{
		client:      svcClient,
		instanceID:  instID,
		workspaceID: wsID,
		goalID:      goalID,
		goalTitle:   goalTitle,
		goalRev:     goalRev,
		section:     prefill.section,
		prefill:     prefill,
	})
}

// applyChatActionMsg 处理受控动作相关的全部异步回执（经 chatMsg{kind:"action"} 路由）。
func (m *model) applyChatActionMsg(payload any) (tea.Model, tea.Cmd) {
	c := &m.chat
	a := &c.action
	switch msg := payload.(type) {
	case chatActionGoalCreateResult:
		if msg.gen != a.opGen || msg.convGen != c.convGen || msg.convRef != c.ref {
			return m, nil
		}
		a.opCancel = nil
		if msg.err != nil {
			if isChatActionUncertainErr(msg.err) {
				a.phase = chatActionGoalUncertain
				a.opErr = SafeText(msg.err.Error())
				c.notice = fmt.Sprintf("建立持久目标回执未确认（命令 %s，后台可能已创建）：%s；未自动重发，请按 Ctrl+R 只读核对。",
					SafeText(msg.cmdID), a.opErr)
				return m, nil
			}
			a.phase = chatActionIdle
			a.opErr = SafeText(msg.err.Error())
			if backendChanged(msg.err) {
				a.backendChanged = true
				a.serviceClient = nil
			}
			c.notice = "建立持久目标失败（未自动重试）：" + a.opErr
			return m, nil
		}
		a.phase = chatActionIdle
		a.opErr = ""
		if msg.created.Client != nil {
			m.bindActionFormalService(msg.created.Client, msg.created.Caps)
		}
		a.selectedGoalID = strings.TrimSpace(msg.created.GoalID)
		a.selectedGoalTitle = strings.TrimSpace(msg.created.GoalTitle)
		a.selectedGoalRev = msg.created.GoalRevision
		c.notice = fmt.Sprintf("已建立持久目标「%s」（修订 r%d），正在自动刷新动作提议与权限状态…",
			SafeText(firstNonEmpty(msg.created.GoalTitle, msg.created.GoalID)), msg.created.GoalRevision)
		return m, tea.Batch(m.startChatPollNow(), m.launchChatActionMCPRefresh(a.selectedGoalID, a.selectedGoalRev, true))

	case chatActionProposeResult:
		if msg.gen != a.opGen || msg.convGen != c.convGen || msg.convRef != c.ref {
			return m, nil
		}
		a.opCancel = nil
		if msg.liveOffer != nil {
			a.offer = cloneChatActionOffer(msg.liveOffer)
			a.displayedKey = actionOfferDisplayKey(a.offer)
		}
		if msg.err != nil {
			if isChatActionUncertainErr(msg.err) {
				a.phase = chatActionProposeUncertain
				a.opErr = SafeText(msg.err.Error())
				c.notice = fmt.Sprintf("动作提案回执丢失或超时（命令 %s，后台可能已创建待审提案）：%s；绝不自动重发，请按 Ctrl+R 只读核对。",
					SafeText(msg.cmdID), a.opErr)
				return m, nil
			}
			a.phase = chatActionIdle
			a.opErr = SafeText(msg.err.Error())
			if backendChanged(msg.err) {
				a.backendChanged = true
				a.serviceClient = nil
			}
			c.notice = "提交动作提案未通过（未创建提案）：" + a.opErr
			if msg.liveOffer == nil && c.ref != "" {
				return m, m.startChatPollNow()
			}
			return m, nil
		}
		a.phase = chatActionIdle
		a.opErr = ""
		a.markConsumed(msg.offerID, msg.offerRev)
		if msg.result.Client != nil {
			m.bindActionFormalService(msg.result.Client, msg.result.Caps)
		}
		pCopy := msg.result.Proposal
		a.lastProposal = &pCopy
		a.lastProposalGoalID = firstNonEmpty(strings.TrimSpace(msg.result.GoalID), strings.TrimSpace(pCopy.GoalID))
		a.lastProposalGoalRev = msg.result.GoalRevision
		if a.lastProposalGoalRev == 0 {
			a.lastProposalGoalRev = pCopy.GoalRevision
		}
		a.lastProposalGoalTitle = a.selectedGoalTitle
		a.lastProposalWorkspaceID = strings.TrimSpace(msg.result.WorkspaceID)
		a.lastProposalInstanceID = strings.TrimSpace(msg.result.Caps.InstanceID)
		a.lastReceipt = nil

		// 提案已真实落盘为 pending（绝不自动批准），立即复用现有工具终端核查弹窗由用户单次审批或拒绝！
		c.notice = fmt.Sprintf("已提交待审批提案 %s（状态：%s，绝未自动批准）；正在打开单次审批核查页…",
			SafeText(pCopy.ProposalID), actionProposalStatusLabel(pCopy.Status))
		prefill := &interactionActionPrefill{
			kind:       interactionPrefillReview,
			section:    interactionSecProposals,
			proposalID: pCopy.ProposalID,
		}
		return m, m.openChatActionInteractionWithResolve(prefill, a.lastProposalGoalID, a.lastProposalGoalRev, a.lastProposalGoalTitle, msg.result.Client != nil)

	case chatActionReconcileResult:
		if msg.gen != a.opGen || msg.convGen != c.convGen || msg.convRef != c.ref {
			return m, nil
		}
		a.opCancel = nil
		if msg.err != nil {
			// 核对本身失败：保持原不确定状态，绝不清除或改为盲目重发！
			if msg.kind == "goal" {
				a.phase = chatActionGoalUncertain
			} else {
				a.phase = chatActionProposeUncertain
			}
			a.opErr = SafeText(msg.err.Error())
			if backendChanged(msg.err) {
				a.backendChanged = true
				a.serviceClient = nil
			}
			c.notice = "只读核对失败（仍未重发原命令）：" + a.opErr + "；可稍后再按 Ctrl+R 核对。"
			return m, nil
		}
		if msg.client != nil {
			m.bindActionFormalService(msg.client, msg.caps)
		}
		a.phase = chatActionIdle
		a.opErr = ""
		if msg.chatOut != nil && msg.chatOut.ConversationRef == c.ref {
			m.applyChatSnapshot(*msg.chatOut)
		}
		if msg.kind == "goal" {
			if msg.foundGoal != nil {
				a.selectedGoalID = msg.foundGoal.ID
				a.selectedGoalTitle = msg.foundGoal.Title
				a.selectedGoalRev = msg.foundGoal.Revision
				c.notice = fmt.Sprintf("只读核对确认持久目标「%s」（修订 r%d）已建立，未重复创建；正在刷新动作提议…",
					SafeText(msg.foundGoal.Title), msg.foundGoal.Revision)
				return m, m.startChatPollNow()
			}
			c.notice = "只读核对未在正式服务上发现刚起草的目标；如仍需建立，请重新核对草稿后直接回复“建立持久目标”。"
			return m, nil
		}
		if msg.foundProp != nil {
			pCopy := *msg.foundProp
			a.lastProposal = &pCopy
			a.lastProposalGoalID = pCopy.GoalID
			a.lastProposalGoalRev = pCopy.GoalRevision
			a.lastProposalGoalTitle = firstNonEmpty(a.selectedGoalTitle, a.lastProposalGoalTitle)
			a.lastProposalWorkspaceID = firstNonEmpty(resolveWorkspaceID(msg.caps, nil), a.lastProposalWorkspaceID)
			a.lastProposalInstanceID = firstNonEmpty(strings.TrimSpace(msg.caps.InstanceID), a.lastProposalInstanceID)
			a.markConsumed(a.opOfferID, a.opOfferRev)
			if msg.foundReceipt != nil {
				rCopy := *msg.foundReceipt
				a.lastReceipt = &rCopy
			}
			if pCopy.Status == "rejected" {
				c.notice = fmt.Sprintf("只读核对确认提案 %s 已拒绝（未执行），未重发。", SafeText(pCopy.ProposalID))
				return m, nil
			}
			c.notice = fmt.Sprintf("只读核对确认提案 %s 已落盘（状态：%s），未重发；可回复“打开动作审批”或“查看动作证据”。",
				SafeText(pCopy.ProposalID), actionProposalStatusLabel(pCopy.Status))
			return m, nil
		}
		c.notice = "只读核对未在正式服务上发现该待审提案（已安全清理待核对状态，未自动重发）；请核实最新提议后再决定是否手动提交。"
		return m, nil

	case chatActionMCPRefreshResult:
		if msg.gen != a.mcpRefreshGen || msg.convGen != c.convGen || msg.convRef != c.ref {
			return m, nil
		}
		a.mcpRefreshCancel = nil
		// 宿主 L3 MCP 发现或真实不可用状态已更新，触发界面重绘展示“受控动作 MCP 发现与能力状态”。
		return m, nil

	case chatActionServiceResult:
		if msg.gen != a.opGen || msg.convGen != c.convGen || msg.convRef != c.ref {
			return m, nil
		}
		a.opCancel = nil
		a.phase = chatActionIdle
		a.pendingOpen = nil
		if msg.err != nil {
			a.opErr = SafeText(msg.err.Error())
			if backendChanged(msg.err) {
				a.backendChanged = true
				a.serviceClient = nil
			}
			c.notice = "无法连接当前工程正式后台实例：" + a.opErr
			return m, nil
		}
		if msg.binding.Client != nil {
			m.bindActionFormalService(msg.binding.Client, msg.binding.Caps)
		}
		wsID := ""
		if msg.binding.Caps.Workspace != nil {
			wsID = strings.TrimSpace(msg.binding.Caps.Workspace.WorkspaceID)
		}
		if wsID == "" && a.offer != nil {
			wsID = strings.TrimSpace(a.offer.WorkspaceID)
		}
		return m, m.openInteractionFromChat(interactionChatOpenRequest{
			client:      m.resolveCachedActionClient(),
			instanceID:  strings.TrimSpace(msg.binding.Caps.InstanceID),
			workspaceID: wsID,
			goalID:      msg.goalID,
			goalTitle:   msg.title,
			goalRev:     msg.goalRev,
			section:     msg.prefill.section,
			prefill:     msg.prefill,
		})
	}
	return m, nil
}

// syncChatActionFromInteraction 在现有工具终端刷新数据后，把最新提案、回执与证据摘要同步回主对话。
func (m *model) syncChatActionFromInteraction(out uiprotocol.InteractionGetOut) {
	a := &m.chat.action
	if a.lastProposal == nil {
		return
	}
	pid := strings.TrimSpace(a.lastProposal.ProposalID)
	if pid == "" {
		return
	}
	for i := range out.Proposals {
		if out.Proposals[i].ProposalID == pid {
			pCopy := out.Proposals[i]
			a.lastProposal = &pCopy
			break
		}
	}
	for i := range out.Receipts {
		if out.Receipts[i].ProposalID == pid {
			rCopy := out.Receipts[i]
			a.lastReceipt = &rCopy
			break
		}
	}
}

// returnFromInteractionToChat 从复用工具终端按 Esc 返回主对话：
// 保留原草稿与转录，并在后台只读刷新当前 ActionOffer 与最新授权/回执状态。
func (m *model) returnFromInteractionToChat() tea.Cmd {
	m.mode = modeChat
	m.board.screen = boardScreenMain
	m.chat.input.Focus()
	a := &m.chat.action
	if a.lastReceipt != nil {
		m.chat.notice = fmt.Sprintf("已返回对话（草稿保留）：最近动作回执 %s（效果：%s），正在只读刷新动作提议状态…",
			SafeText(a.lastReceipt.ReceiptID), actionEffectStatusLabel(a.lastReceipt.EffectStatus))
	} else if a.lastProposal != nil {
		m.chat.notice = fmt.Sprintf("已返回对话（草稿保留）：提案 %s 状态为%s，正在只读刷新动作提议状态…",
			SafeText(a.lastProposal.ProposalID), actionProposalStatusLabel(a.lastProposal.Status))
	} else {
		m.chat.notice = "已返回对话（草稿保留），正在只读刷新受控动作与授权状态…"
	}
	goalID, goalRev, _ := m.currentActionTargetGoal()
	return tea.Batch(m.startChatPollNow(), m.launchChatActionMCPRefresh(goalID, goalRev, true))
}

// startChatPollNow 立即发起一次只读 ui.chat.get（不等待 300ms 轮询间隔），用于目标切换、建目标或授权返回后立刻复核。
func (m *model) startChatPollNow() tea.Cmd {
	c := &m.chat
	if c.pending != nil || c.ref == "" {
		return nil
	}
	c.polling = true
	m.cancelChat()
	c.gen++
	gen, ref, client := c.gen, c.ref, m.client
	goalID := m.chatActionGoalIDParam()
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	c.cancel = cancel
	return func() tea.Msg {
		defer cancel()
		var out uiprotocol.ChatOut
		err := client.Call(ctx, uiprotocol.FuncChatGet,
			uiprotocol.ChatGetArgs{ConversationRef: ref, SupportsDraftQuestion: true, GoalID: goalID}, &out)
		return chatMsg{gen: gen, kind: "get", out: out, err: err}
	}
}

// handleChatActionRefresh 处理主对话 Ctrl+R：
// 当建目标或提案回执丢失（uncertain）时，仅发起只读核对（绝不重发写命令）。
func (m *model) handleChatActionRefresh() (bool, tea.Cmd) {
	c := &m.chat
	a := &c.action
	switch a.phase {
	case chatActionCreatingGoal, chatActionProposing, chatActionReconciling, chatActionResolvingService:
		c.notice = "当前受控动作操作正在处理中，请稍候；按 Esc 仅停止本机等待。"
		return true, nil
	case chatActionGoalUncertain:
		return true, m.launchChatActionReconcile("goal")
	case chatActionProposeUncertain:
		return true, m.launchChatActionReconcile("propose")
	}
	return false, nil
}

func (m *model) launchChatActionReconcile(kind string) tea.Cmd {
	c := &m.chat
	a := &c.action
	cancelSlot(&a.opCancel)
	a.opGen++
	gen := a.opGen
	convGen, convRef := c.convGen, c.ref
	cmdID := a.opCmdID
	goalID := firstNonEmpty(a.opGoalID, a.selectedGoalID)
	goalRev := a.opGoalRev
	goalTitle := a.opGoalTitle
	runID, stepID, driverID, actionKind, paramsDigest := a.opRunID, a.opStepID, a.opDriverID, a.opAction, a.opParamsDigest

	a.phase = chatActionReconciling
	c.notice = fmt.Sprintf("正在只读核对上次命令（%s）的真实后台状态（绝不自动重发）…", SafeText(cmdID))

	ctx, cancel := context.WithTimeout(context.Background(), chatActionOpTimeout)
	a.opCancel = cancel

	host := m.actionOfferHost()
	chatClient := m.client
	cachedClient := m.resolveCachedActionClient()
	cachedCaps := a.serviceCaps
	wsID := ""
	if cachedCaps.Workspace != nil {
		wsID = strings.TrimSpace(cachedCaps.Workspace.WorkspaceID)
	}
	if wsID == "" && a.offer != nil {
		wsID = strings.TrimSpace(a.offer.WorkspaceID)
	}
	if wsID == "" && m.caps.Workspace != nil {
		wsID = strings.TrimSpace(m.caps.Workspace.WorkspaceID)
	}

	return func() tea.Msg {
		defer cancel()
		svcClient := cachedClient
		svcCaps := cachedCaps
		if svcClient == nil {
			if host != nil {
				binding, err := host.ResolveActionService(ctx)
				if err != nil {
					return chatMsg{
						gen: gen, kind: "action",
						action: chatActionReconcileResult{
							gen: gen, convGen: convGen, convRef: convRef, kind: kind, cmdID: cmdID, err: err,
						},
					}
				}
				svcClient = binding.Client
				svcCaps = binding.Caps
			} else {
				svcClient = chatClient
				svcCaps = m.caps
			}
		}

		res := chatActionReconcileResult{
			gen: gen, convGen: convGen, convRef: convRef, kind: kind, cmdID: cmdID,
			client: svcClient, caps: svcCaps,
		}

		if kind == "goal" {
			var bOut uiprotocol.BoardOut
			if err := svcClient.Call(ctx, uiprotocol.FuncBoardGet, uiprotocol.BoardGetArgs{}, &bOut); err != nil {
				res.err = fmt.Errorf("只读查询看板目标失败：%w", err)
				return chatMsg{gen: gen, kind: "action", action: res}
			}
			for i := range bOut.Goals {
				gItem := bOut.Goals[i]
				if gItem.Status == "active" && (goalTitle == "" || gItem.Title == goalTitle) {
					gCopy := gItem
					res.foundGoal = &gCopy
					goalID = gItem.ID
					break
				}
			}
		} else {
			var iOut uiprotocol.InteractionGetOut
			iArgs := uiprotocol.InteractionGetArgs{
				ExpectedWorkspaceID:  wsID,
				GoalID:               goalID,
				ExpectedGoalRevision: goalRev,
				IncludeAudit:         true,
				Limit:                50,
			}
			var err error
			if cDirect, ok := svcClient.(*uiclient.Client); ok {
				iOut, err = cDirect.InteractionGet(ctx, iArgs)
			} else {
				err = svcClient.Call(ctx, uiprotocol.FuncInteractionGet, iArgs, &iOut)
			}
			if err != nil {
				res.err = fmt.Errorf("只读查询受控动作提案失败：%w", err)
				return chatMsg{gen: gen, kind: "action", action: res}
			}
			for i := range iOut.Proposals {
				p := iOut.Proposals[i]
				if p.GoalID == goalID && p.DriverID == driverID && p.Action == actionKind &&
					(runID == "" || p.RunID == runID) &&
					(stepID == "" || p.StepID == stepID) &&
					(paramsDigest == "" || p.ParamsDigest == paramsDigest) {
					pCopy := p
					res.foundProp = &pCopy
					for j := range iOut.Receipts {
						if iOut.Receipts[j].ProposalID == p.ProposalID {
							rCopy := iOut.Receipts[j]
							res.foundReceipt = &rCopy
							break
						}
					}
					break
				}
			}
		}

		if convRef != "" {
			var cOut uiprotocol.ChatOut
			if err := chatClient.Call(ctx, uiprotocol.FuncChatGet, uiprotocol.ChatGetArgs{
				ConversationRef:       convRef,
				SupportsDraftQuestion: true,
				GoalID:                goalID,
			}, &cOut); err == nil {
				res.chatOut = &cOut
			}
		}
		return chatMsg{gen: gen, kind: "action", action: res}
	}
}

// handleChatActionEsc 在等待受控动作操作时按 Esc 仅停止本机等待，绝不宣称后台已取消，也不自动重发。
func (m *model) handleChatActionEsc() (bool, tea.Cmd) {
	c := &m.chat
	a := &c.action
	switch a.phase {
	case chatActionCreatingGoal:
		cancelSlot(&a.opCancel)
		a.opGen++
		a.phase = chatActionGoalUncertain
		c.notice = fmt.Sprintf("已停止本机等待建立持久目标（命令 %s，后台可能已创建，未取消）；请按 Ctrl+R 只读核对。", SafeText(a.opCmdID))
		return true, nil
	case chatActionProposing:
		cancelSlot(&a.opCancel)
		a.opGen++
		a.phase = chatActionProposeUncertain
		c.notice = fmt.Sprintf("已停止本机等待动作提案（命令 %s，后台可能已提交待审，绝未自动批准）；请按 Ctrl+R 只读核对。", SafeText(a.opCmdID))
		return true, nil
	case chatActionReconciling:
		cancelSlot(&a.opCancel)
		a.opGen++
		if a.opGoalTitle != "" && a.opGoalID == "" {
			a.phase = chatActionGoalUncertain
		} else {
			a.phase = chatActionProposeUncertain
		}
		c.notice = "已停止本机等待只读核对（原命令未重发）；可随时再按 Ctrl+R 核对。"
		return true, nil
	case chatActionResolvingService:
		cancelSlot(&a.opCancel)
		a.opGen++
		a.phase = chatActionIdle
		a.pendingOpen = nil
		c.notice = "已停止等待连接正式后台实例。"
		return true, nil
	}
	return false, nil
}

// isChatActionUncertainErr 精确区分“回执丢失/连接中断/超时（结果不明，必须只读核对绝不重发）”
// 与“明确业务/修订/实例/本地核验拒绝（未落盘）”。
func isChatActionUncertainErr(err error) bool {
	if err == nil {
		return false
	}
	var uerr *uiclient.Error
	if errors.As(err, &uerr) {
		switch uerr.Code {
		case uiclient.CodeTransport, uiclient.CodeTimeout, uiclient.CodeCanceled, uiclient.CodeProtocol, uiclient.CodeHTTP:
			return true
		default:
			return false
		}
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr)
}
