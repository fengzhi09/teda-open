package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"

	"teda/internal/backendlaunch"
	"teda/internal/l2config"
	"teda/internal/tui"
	"teda/internal/uiclient"
	"teda/internal/uiprotocol"
)

// goalEntryHost 是 cmd/teda 面向 tui.GoalHost 的薄适配器：
//   - 按受信 ChatGoalOffer.AgentRef 按需建立、复用并统一 Close 底层 *goalHost，绝不固定选第一个 mcode；
//   - Plan 与首次 Start 前通过原对话客户端 ui.chat.get 读回当前提议，核实实例、原会话、Agent、OfferID、CommandID 与完整提议未过期未篡改；
//   - 对已登记的未知提交（同一 command_id），直接复用原宿主原命令核对恢复，不因原对话进入下一次咨询而丢弃已提交任务，也不重复建任务。
type goalEntryHost struct {
	client *uiclient.Client
	caps   uiprotocol.CapabilitiesOut
	root   string

	// hostFactory 默认指向 newGoalHost，测试可替换为注入受管准备/连接桩的工厂。
	hostFactory func(client *uiclient.Client, caps uiprotocol.CapabilitiesOut, root, profile string) *goalHost
	// connectManaged 默认指向 backendlaunch.ConnectManaged，供受控动作桥接优先连接正式受管实例；测试可替换。
	connectManaged func(context.Context, backendlaunch.ManagedConnectOptions) (*backendlaunch.ManagedHandle, error)

	interactionMCP *goalInteractionMCPManager

	mu             sync.Mutex
	l2Agent        string
	l2Source       string
	l2Project      string
	l2Notice       string
	hosts          map[string]*goalHost
	plans          map[string]goalEntryPlanRecord
	latestPlans    map[string]string
	commands       map[string]goalEntryCommandRecord
	actionManaged  *backendlaunch.ManagedHandle
	actionGoalCmds map[string]actionGoalCommandRecord
	actionPropCmds map[string]actionProposeCommandRecord

	// 按工程记住的 L2 执行器选择持久化钩子；默认 nil（测试/库使用保持零持久化副作用），
	// 仅正式对话入口 runChatWithGoals 启用。只保存执行器名称与来源，绝不保存授权或令牌。
	saveExecChoice  func(root, agent, source string) (l2config.ExecutionAgentChoice, error)
	clearExecChoice func(root string) error
	loadExecChoice  func(root string) (l2config.ExecutionAgentChoice, bool, error)
	recommendL2     bool
}

type goalEntryPlanRecord struct {
	agentRef    string
	execProfile string
	execBound   bool
	root        string
	convRef     string
	offerID     string
	commandID   string
	host        *goalHost
}

type goalEntryCommandRecord struct {
	planDigest  string
	agentRef    string
	execProfile string
	execBound   bool
	root        string
	convRef     string
	offerID     string
	commandID   string
	host        *goalHost
}

var (
	_ tui.GoalHost                  = (*goalEntryHost)(nil)
	_ tui.GoalExecutionChooser      = (*goalEntryHost)(nil)
	_ tui.GoalExecutionAgentChooser = (*goalEntryHost)(nil)
	_ tui.ActionOfferHost           = (*goalEntryHost)(nil)
	_ GoalInteractionMCPHost        = (*goalEntryHost)(nil)
)

// newGoalEntryHost 构造默认对话入口的目标宿主适配器。
// root 必须是启动时可信 os.Getwd()，绝不取自模型输出或外部覆写。
func newGoalEntryHost(client *uiclient.Client, caps uiprotocol.CapabilitiesOut, root string) *goalEntryHost {
	cleanRoot := strings.TrimSpace(root)
	return &goalEntryHost{
		client:         client,
		caps:           caps,
		root:           cleanRoot,
		hostFactory:    newGoalHost,
		connectManaged: backendlaunch.ConnectManaged,
		interactionMCP: newGoalInteractionMCPManager(client, caps, cleanRoot),
		hosts:          make(map[string]*goalHost),
		plans:          make(map[string]goalEntryPlanRecord),
		latestPlans:    make(map[string]string),
		commands:       make(map[string]goalEntryCommandRecord),
		actionGoalCmds: make(map[string]actionGoalCommandRecord),
		actionPropCmds: make(map[string]actionProposeCommandRecord),
	}
}

// runChatWithGoals 是默认入口和显式连接共用的正式自然语言对话入口。
// 按启动时可信 os.Getwd() 绑定当前工程根目录，启动 tui.RunChatWithGoals 并在退出或父进程信号时统一释放受管句柄与受控动作 MCP 会话。
func runChatWithGoals(client *uiclient.Client, caps uiprotocol.CapabilitiesOut) error {
	root, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("无法读取启动工作目录：%w", err)
	}
	host := newGoalEntryHost(client, caps, root)
	host.enableExecutionAgentPersistence()
	initialMCP := detectInitialInteractionMCPOptionsForClient(os.Args[1:], client, caps, root)
	initialMCP.OnL3ContextUpdated = func(GoalL3MCPContext) {}
	host.ConfigureInteractionMCP(initialMCP)
	stopSignals := host.watchInteractionMCPSignals()
	defer stopSignals()
	defer func() { _ = host.Close() }()
	return tui.RunChatWithGoals(client, caps, host)
}

// Close 统一释放本适配器按 Agent 建立的所有底层目标宿主句柄，并停止受控动作 MCP 子进程、撤销租约与清理临时凭据。
func (h *goalEntryHost) Close() error {
	if h == nil {
		return nil
	}
	var firstErr error
	if err := h.closeInteractionMCP("host_exit"); err != nil {
		firstErr = err
	}
	h.mu.Lock()
	hosts := make([]*goalHost, 0, len(h.hosts))
	for _, host := range h.hosts {
		hosts = append(hosts, host)
	}
	h.hosts = make(map[string]*goalHost)
	actionHandle := h.actionManaged
	h.actionManaged = nil
	h.mu.Unlock()

	if actionHandle != nil {
		if err := actionHandle.Release(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	for _, host := range hosts {
		if host == nil {
			continue
		}
		if err := host.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// Plan 在只读预览前先经原对话客户端 ui.chat.get 核实提议归属、未过期且未篡改，
// 再按受信 AgentRef 选择或复用底层 *goalHost 执行只读 Plan。
func (h *goalEntryHost) Plan(ctx context.Context, offer uiprotocol.ChatGoalOffer) (tui.GoalPlan, error) {
	if h == nil || h.client == nil {
		return tui.GoalPlan{}, errors.New("目标入口宿主未初始化或缺少后台客户端")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return tui.GoalPlan{}, err
	}
	if h.root == "" {
		return tui.GoalPlan{}, errors.New("缺少可信启动目录 root，无法核实当前工程")
	}

	liveOffer, err := h.verifyLiveChatOffer(ctx, offer)
	if err != nil {
		return tui.GoalPlan{}, err
	}

	host, _, err := h.getOrCreateHost(liveOffer.AgentRef)
	if err != nil {
		return tui.GoalPlan{}, err
	}
	gp, err := host.Plan(ctx, liveOffer)
	if err != nil {
		return tui.GoalPlan{}, err
	}

	plan := fromGoalPlan(gp)
	// 保留经原会话核实的受信 ConversationRef 与 AgentRef（含 L3 独立模型 l3-model），供界面展示与首次 Start 复核；
	// 不影响底层 goalHost.Start 的摘要计算与核验语义。
	plan.Offer.ConversationRef = liveOffer.ConversationRef
	plan.Offer.AgentRef = liveOffer.AgentRef

	execBound := strings.TrimSpace(h.SelectedExecutionAgent()) != "" &&
		strings.TrimSpace(h.SelectedExecutionAgent()) == gp.execProfile
	h.mu.Lock()
	h.latestPlans[goalEntryOfferKey(liveOffer.ConversationRef, liveOffer.OfferID)] = plan.PlanDigest
	h.plans[plan.PlanDigest] = goalEntryPlanRecord{
		agentRef:    liveOffer.AgentRef,
		execProfile: gp.execProfile,
		execBound:   execBound,
		root:        h.root,
		convRef:     liveOffer.ConversationRef,
		offerID:     liveOffer.OfferID,
		commandID:   liveOffer.CommandID,
		host:        host,
	}
	h.mu.Unlock()

	return plan, nil
}

// Start 在用户明确确认后启动目标：
//   - 若 commandID 已登记（未知提交恢复），直接用原宿主原命令核对，不因进入下一次咨询而丢弃已提交任务；
//   - 若为首次 Start，先核对已选 Agent 与计划对应，并经 ui.chat.get 复核当前提议未过期未篡改，再调用底层 Start。
func (h *goalEntryHost) Start(ctx context.Context, plan tui.GoalPlan, commandID string) (tui.GoalStarted, error) {
	if h == nil || h.client == nil {
		return tui.GoalStarted{}, errors.New("目标入口宿主未初始化或缺少后台客户端")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return tui.GoalStarted{}, err
	}

	cmdID := strings.TrimSpace(commandID)
	if !goalCommandIDPattern.MatchString(cmdID) {
		return tui.GoalStarted{}, errors.New("command_id 不合法：必须为 1 到 64 字节，以字母或数字开头，仅允许字母、数字、. _ : -")
	}
	digest := strings.TrimSpace(plan.PlanDigest)
	if digest == "" {
		return tui.GoalStarted{}, errors.New("确认计划缺少摘要（PlanDigest），请先执行预览")
	}

	// 未知提交恢复：同一 command_id 已登记过时，直接沿原宿主原命令核对，不重验已可能进入下一轮的 chat offer。
	h.mu.Lock()
	prevCmd, hasPrevCmd := h.commands[cmdID]
	h.mu.Unlock()
	if hasPrevCmd {
		if prevCmd.planDigest != digest {
			return tui.GoalStarted{}, errors.New("同一 command_id 已用于其他目标计划，拒绝重用；请使用新的 command_id")
		}
		if prevCmd.host == nil {
			return tui.GoalStarted{}, errors.New("原命令绑定的目标宿主不可用，无法核对恢复")
		}
		// 恢复查询前独立核对原申请身份：会话与顾问必须与登记时完全一致。
		// 摘要相同绝不足以沿另一对话或另一顾问的原宿主恢复，任一引用被替换即拒绝且不发起恢复查询。
		if err := verifyRecoveredCommandIdentity(plan, prevCmd); err != nil {
			return tui.GoalStarted{}, err
		}
		if prevCmd.root != "" && prevCmd.root != h.root {
			return tui.GoalStarted{}, errors.New("恢复请求的工程目录与原申请不一致，已拒绝跨工程恢复")
		}
		started, err := prevCmd.host.Start(ctx, toGoalPlan(plan), cmdID)
		if err != nil {
			return tui.GoalStarted{}, err
		}
		if plan.StartArgs.SuiteID == uiprotocol.SuiteCodingID {
			h.rememberConfirmedExecutionAgent(prevCmd.execProfile)
		}
		h.onGoalStartedWithHostForInteractionMCP(ctx, started, cmdID, prevCmd.host, stageHintFromGoalPlan(plan))
		return fromGoalStarted(started), nil
	}

	// 首次 Start：核对计划记录与已选 Agent 对应，并经原对话客户端 ui.chat.get 复核当前提议。
	h.mu.Lock()
	planRec, hasPlan := h.plans[digest]
	h.mu.Unlock()
	if !hasPlan || planRec.host == nil {
		return tui.GoalStarted{}, errors.New("未找到与摘要匹配的已预览计划，计划可能已被篡改或来自其他宿主，请重新预览")
	}
	if strings.TrimSpace(plan.Offer.AgentRef) != planRec.agentRef ||
		strings.TrimSpace(plan.Offer.ConversationRef) != planRec.convRef ||
		strings.TrimSpace(plan.Offer.OfferID) != planRec.offerID ||
		strings.TrimSpace(plan.Offer.CommandID) != planRec.commandID {
		return tui.GoalStarted{}, errors.New("确认计划中的会话、Agent 或提议标识与预览记录不一致，已拒绝启动")
	}
	if planRec.root != "" && planRec.root != h.root {
		return tui.GoalStarted{}, errors.New("确认计划绑定的工程目录与当前启动工程不一致，已拒绝启动")
	}
	if plan.StartArgs.SuiteID == uiprotocol.SuiteCodingID {
		curL2 := strings.TrimSpace(h.SelectedExecutionAgent())
		if planRec.execBound {
			if !isSupportedL2Agent(planRec.execProfile) {
				return tui.GoalStarted{}, errors.New("L3 独立模型不能直接作为 L2 编程执行器，请先独立选定 mcode、codex 或 pi 并重新预览")
			}
			if curL2 == "" {
				return tui.GoalStarted{}, errors.New("预览后已改回自动选择 L2 执行器，请重新预览后再确认启动")
			}
			if curL2 != planRec.execProfile {
				return tui.GoalStarted{}, errors.New("已选定的 L2 编程执行器在预览后发生变化，请重新预览后再确认启动")
			}
		} else {
			if curL2 != "" && curL2 != planRec.execProfile {
				return tui.GoalStarted{}, errors.New("预览后另行选定了不同的 L2 编程执行器，请重新预览后再确认启动")
			}
			if planRec.agentRef == uiprotocol.ChatAgentRefL3Model && !isSupportedL2Agent(planRec.execProfile) {
				return tui.GoalStarted{}, errors.New("L3 独立模型不能直接作为 L2 编程执行器，请先独立选定 mcode、codex 或 pi 并重新预览")
			}
		}
	}

	if _, err := h.verifyLiveChatOffer(ctx, plan.Offer); err != nil {
		return tui.GoalStarted{}, err
	}

	h.mu.Lock()
	if existing, ok := h.commands[cmdID]; ok {
		h.mu.Unlock()
		if existing.planDigest != digest {
			return tui.GoalStarted{}, errors.New("同一 command_id 已用于其他目标计划，拒绝重用；请使用新的 command_id")
		}
		started, err := existing.host.Start(ctx, toGoalPlan(plan), cmdID)
		if err != nil {
			return tui.GoalStarted{}, err
		}
		if plan.StartArgs.SuiteID == uiprotocol.SuiteCodingID {
			h.rememberConfirmedExecutionAgent(existing.execProfile)
		}
		h.onGoalStartedWithHostForInteractionMCP(ctx, started, cmdID, existing.host, stageHintFromGoalPlan(plan))
		return fromGoalStarted(started), nil
	}
	if latest, ok := h.latestPlans[goalEntryOfferKey(planRec.convRef, planRec.offerID)]; ok && latest != digest {
		h.mu.Unlock()
		return tui.GoalStarted{}, errors.New("该提议已有更新版本的预览，请重新确认最新方案后再启动")
	}
	h.commands[cmdID] = goalEntryCommandRecord{
		planDigest:  digest,
		agentRef:    planRec.agentRef,
		execProfile: planRec.execProfile,
		execBound:   planRec.execBound,
		root:        planRec.root,
		convRef:     planRec.convRef,
		offerID:     planRec.offerID,
		commandID:   planRec.commandID,
		host:        planRec.host,
	}
	h.mu.Unlock()

	started, err := planRec.host.Start(ctx, toGoalPlan(plan), cmdID)
	if err != nil {
		return tui.GoalStarted{}, err
	}
	if plan.StartArgs.SuiteID == uiprotocol.SuiteCodingID {
		h.rememberConfirmedExecutionAgent(planRec.execProfile)
	}
	h.onGoalStartedWithHostForInteractionMCP(ctx, started, cmdID, planRec.host, stageHintFromGoalPlan(plan))
	return fromGoalStarted(started), nil
}

func goalEntryOfferKey(convRef, offerID string) string {
	return strings.TrimSpace(convRef) + "\x00" + strings.TrimSpace(offerID)
}

// verifyRecoveredCommandIdentity 在未知提交恢复查询前，独立核对本次确认计划携带的原申请身份：
// 会话 conversation_ref、顾问 agent_ref 与提议/命令标识必须与首次登记完全一致。
// 仅摘要相同不足以恢复：任一引用被另一对话或另一顾问替换即拒绝，且不向原宿主发起任何恢复查询。
func verifyRecoveredCommandIdentity(plan tui.GoalPlan, prev goalEntryCommandRecord) error {
	if prev.convRef == "" || strings.TrimSpace(plan.Offer.ConversationRef) != prev.convRef {
		return errors.New("恢复请求的会话标识与原申请不一致，已拒绝跨会话恢复")
	}
	if prev.agentRef == "" || strings.TrimSpace(plan.Offer.AgentRef) != prev.agentRef {
		return errors.New("恢复请求的执行 Agent 与原申请不一致，已拒绝跨顾问恢复")
	}
	if strings.TrimSpace(plan.Offer.OfferID) != prev.offerID || strings.TrimSpace(plan.Offer.CommandID) != prev.commandID {
		return errors.New("恢复请求的提议或命令标识与原申请不一致，已拒绝恢复")
	}
	return nil
}

// SelectExecutionAgent 为当前工程显式选定独立的 L2 编程执行器（mcode/codex/pi）。
// 绝不接受 l3-model；不改写原对话或提议的 L3 agent_ref；正式入口会按工程原子记住该选择，供重启复用。
func (h *goalEntryHost) SelectExecutionAgent(agent string) error {
	if h == nil {
		return errors.New("目标入口宿主未初始化")
	}
	trimmed := strings.TrimSpace(agent)
	if trimmed == uiprotocol.ChatAgentRefL3Model {
		return errors.New("L3 独立推理模型（l3-model）不能作为 L2 编程执行器，请单独选定 mcode、codex 或 pi")
	}
	if !isSupportedL2Agent(trimmed) {
		return fmt.Errorf("所选 L2 编程执行器（%s）不受支持，仅支持 mcode、codex 或 pi", safeText(trimmed))
	}
	if h.saveExecChoice != nil {
		choice, err := h.saveExecChoice(h.root, trimmed, l2config.ExecutionAgentSourceUser)
		if err != nil {
			return fmt.Errorf("未能按工程记住 L2 执行器选择（未保存）：%w", err)
		}
		h.mu.Lock()
		h.l2Agent = trimmed
		h.l2Source = l2ProfileSourceSession
		h.l2Project = strings.TrimSpace(choice.Project)
		h.l2Notice = ""
		h.mu.Unlock()
		return nil
	}
	h.mu.Lock()
	h.l2Agent = trimmed
	h.l2Source = l2ProfileSourceSelected
	h.l2Project = ""
	h.l2Notice = ""
	h.mu.Unlock()
	return nil
}

// SelectedExecutionAgent 返回当前显式选定的独立 L2 编程执行器（未选定时为空串）。
func (h *goalEntryHost) SelectedExecutionAgent() string {
	if h == nil {
		return ""
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.l2Agent
}

// ExecutionAgentSource 返回当前执行器选择来源（remembered/session/confirmed/auto/error）。
func (h *goalEntryHost) ExecutionAgentSource() string {
	if h == nil {
		return ""
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.l2Source
}

// ExecutionAgentProject 返回当前记住选择的工程显示名（未记住时为空串）。
func (h *goalEntryHost) ExecutionAgentProject() string {
	if h == nil {
		return ""
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.l2Project
}

func (h *goalEntryHost) executionAgentNotice() string {
	if h == nil {
		return ""
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return strings.TrimSpace(h.l2Notice)
}

// SelectExecutionAgentAuto 改回自动选择并清除当前工程记住的明确选择；不修改 mcode/codex 配置。
func (h *goalEntryHost) SelectExecutionAgentAuto() error {
	if h == nil {
		return errors.New("目标入口宿主未初始化")
	}
	if h.clearExecChoice != nil {
		if err := h.clearExecChoice(h.root); err != nil {
			return fmt.Errorf("未能清除当前工程记住的 L2 执行器选择：%w", err)
		}
	}
	h.mu.Lock()
	h.l2Agent = ""
	h.l2Source = l2ProfileSourceAuto
	h.l2Project = ""
	h.l2Notice = ""
	h.mu.Unlock()
	return nil
}

// ClearExecutionAgent 清除当前工程记住的 L2 执行器明确选择，后续重启恢复自动推荐。
func (h *goalEntryHost) ClearExecutionAgent() error {
	return h.SelectExecutionAgentAuto()
}

// enableExecutionAgentPersistence 启用按工程记住 L2 执行器选择，并加载重启前的明确选择。
// 仅正式对话入口调用；测试和库使用保持零持久化副作用。
func (h *goalEntryHost) enableExecutionAgentPersistence() {
	if h == nil {
		return
	}
	h.saveExecChoice = func(root, agent, source string) (l2config.ExecutionAgentChoice, error) {
		return l2config.SaveExecutionAgentChoice(root, agent, source)
	}
	h.clearExecChoice = l2config.ClearExecutionAgentChoice
	h.loadExecChoice = l2config.LoadExecutionAgentChoice
	h.recommendL2 = true
	h.loadRememberedExecutionAgent()
}

func (h *goalEntryHost) loadRememberedExecutionAgent() {
	if h == nil || h.loadExecChoice == nil {
		return
	}
	choice, ok, err := h.loadExecChoice(h.root)
	h.mu.Lock()
	defer h.mu.Unlock()
	if err != nil {
		h.l2Agent = ""
		h.l2Source = l2ProfileSourceError
		h.l2Notice = "已记住的 L2 执行器选择不可读：" + safeText(err.Error())
		return
	}
	if !ok || !isSupportedL2Agent(choice.Agent) {
		h.l2Agent = ""
		h.l2Source = l2ProfileSourceAuto
		h.l2Project = ""
		h.l2Notice = ""
		return
	}
	h.l2Agent = strings.TrimSpace(choice.Agent)
	h.l2Source = l2ProfileSourceRemembered
	h.l2Project = strings.TrimSpace(choice.Project)
	h.l2Notice = ""
}

// rememberConfirmedExecutionAgent 在用户确认展示该执行器的方案后，按工程记住执行器（仅名称与来源）。
// 已有明确选择时不覆盖其来源；持久化失败不影响已启动任务。
func (h *goalEntryHost) rememberConfirmedExecutionAgent(execProfile string) {
	if h == nil || h.saveExecChoice == nil || !isSupportedL2Agent(execProfile) {
		return
	}
	h.mu.Lock()
	current := h.l2Agent
	h.mu.Unlock()
	if current != "" {
		return
	}
	choice, err := h.saveExecChoice(h.root, execProfile, l2config.ExecutionAgentSourceConfirmed)
	if err != nil {
		return
	}
	h.mu.Lock()
	if h.l2Agent == "" {
		h.l2Agent = strings.TrimSpace(execProfile)
		h.l2Source = l2ProfileSourceConfirmed
		h.l2Project = strings.TrimSpace(choice.Project)
	}
	h.mu.Unlock()
}

func (h *goalEntryHost) getOrCreateHost(agentRef string) (*goalHost, string, error) {
	var (
		execProfile string
		hostKey     string
		source      string
	)
	h.mu.Lock()
	explicit := strings.TrimSpace(h.l2Agent)
	explicitSource := strings.TrimSpace(h.l2Source)
	h.mu.Unlock()
	switch {
	case explicit != "" && isSupportedL2Agent(explicit):
		// 用户明确选择对任何顾问（含 L3 固定 Agent/默认顾问）生效，L2 与顾问严格分离。
		execProfile = explicit
		hostKey = "l2:" + explicit
		source = explicitSource
		if source == "" {
			source = l2ProfileSourceSession
		}
	case explicit != "":
		return nil, "", errors.New("已记住的 L2 执行器选择无效，请回复“执行器选 自动”清除后重新选择")
	case agentRef == uiprotocol.ChatAgentRefL3Model:
		// L3 独立模型与 L2 执行器严格分离：未明确选择时留空，由 Plan 按唯一可用档位推荐或提示选择。
		execProfile = ""
		hostKey = agentRef
		source = explicitSource
		if source == "" && h.recommendL2 {
			source = l2ProfileSourceAuto
		}
	default:
		var ok bool
		execProfile, ok = uiprotocol.ChatAgentExecutionProfile(agentRef)
		if !ok || !isSupportedL2Agent(execProfile) {
			return nil, "", fmt.Errorf("目标提议绑定的执行 Agent（%s）不受支持，已拒绝无效提议", safeText(agentRef))
		}
		hostKey = agentRef
		source = l2ProfileSourceDerived
		if explicitSource == l2ProfileSourceError {
			source = l2ProfileSourceError
		}
	}
	hostKey += ":" + source
	h.mu.Lock()
	if host, ok := h.hosts[hostKey]; ok && host != nil {
		h.mu.Unlock()
		return host, execProfile, nil
	}
	factory := h.hostFactory
	if factory == nil {
		factory = newGoalHost
	}
	h.mu.Unlock()
	host := factory(h.client, h.caps, h.root, execProfile)
	if host != nil {
		host.profileSource = source
		host.profileNotice = h.executionAgentNotice()
		host.recommendL2 = h.recommendL2
	}
	h.mu.Lock()
	if existing, ok := h.hosts[hostKey]; ok && existing != nil {
		h.mu.Unlock()
		return existing, execProfile, nil
	}
	h.hosts[hostKey] = host
	h.mu.Unlock()
	return host, execProfile, nil
}

func (h *goalEntryHost) resolveExpectedInstanceID() (string, error) {
	clientInst := strings.TrimSpace(h.client.InstanceID())
	capsInst := strings.TrimSpace(h.caps.InstanceID)
	if clientInst != "" && capsInst != "" && clientInst != capsInst {
		return "", errors.New("后台客户端与能力快照的实例标识不一致，已拒绝跨实例提议")
	}
	inst := clientInst
	if inst == "" {
		inst = capsInst
	}
	if inst == "" {
		return "", errors.New("缺少后台实例标识，无法核实目标提议")
	}
	return inst, nil
}

// verifyLiveChatOffer 通过原对话客户端 ui.chat.get 读回当前提议，
// 严格核实后台实例、原会话、Agent、OfferID、CommandID 与完整提议未过期未篡改。
func (h *goalEntryHost) verifyLiveChatOffer(ctx context.Context, offer uiprotocol.ChatGoalOffer) (uiprotocol.ChatGoalOffer, error) {
	convRef := strings.TrimSpace(offer.ConversationRef)
	agentRef := strings.TrimSpace(offer.AgentRef)
	offerID := strings.TrimSpace(offer.OfferID)
	commandID := strings.TrimSpace(offer.CommandID)

	if convRef == "" {
		return uiprotocol.ChatGoalOffer{}, errors.New("目标提议缺少受信会话标识（conversation_ref），已拒绝无效提议")
	}
	if agentRef == "" {
		return uiprotocol.ChatGoalOffer{}, errors.New("目标提议缺少受信执行 Agent 标识（agent_ref），已拒绝无效提议")
	}
	if _, ok := uiprotocol.ChatAgentExecutionProfile(agentRef); !ok && agentRef != uiprotocol.ChatAgentRefL3Model {
		return uiprotocol.ChatGoalOffer{}, fmt.Errorf("目标提议绑定的执行 Agent（%s）不受支持，已拒绝无效提议", safeText(agentRef))
	}
	if offerID == "" || commandID == "" {
		return uiprotocol.ChatGoalOffer{}, errors.New("目标提议缺少 offer_id 或 command_id，已拒绝无效提议")
	}

	expectedInst, err := h.resolveExpectedInstanceID()
	if err != nil {
		return uiprotocol.ChatGoalOffer{}, err
	}

	normOffer, _, err := normalizeAndValidateOffer(offer)
	if err != nil {
		return uiprotocol.ChatGoalOffer{}, fmt.Errorf("目标提议不合法：%w", err)
	}

	var chatOut uiprotocol.ChatOut
	if err := h.client.Call(ctx, uiprotocol.FuncChatGet, uiprotocol.ChatGetArgs{
		ConversationRef: convRef,
	}, &chatOut); err != nil {
		return uiprotocol.ChatGoalOffer{}, fmt.Errorf("通过原对话核实当前提议失败：%w", err)
	}

	if liveInst := strings.TrimSpace(h.client.InstanceID()); liveInst != "" && liveInst != expectedInst {
		return uiprotocol.ChatGoalOffer{}, errors.New("原对话后台实例已变化，已拒绝跨实例提议")
	}
	if strings.TrimSpace(chatOut.ConversationRef) != convRef {
		return uiprotocol.ChatGoalOffer{}, errors.New("原对话返回的会话标识与提议不一致，已拒绝跨会话提议")
	}
	if strings.TrimSpace(chatOut.AgentRef) != agentRef {
		return uiprotocol.ChatGoalOffer{}, errors.New("原对话绑定的执行 Agent 与提议不一致，已拒绝错配提议")
	}
	if chatOut.GoalOffer == nil {
		return uiprotocol.ChatGoalOffer{}, errors.New("当前对话中的目标提议已过期或已被新轮次替代，请重新确认最新方案")
	}

	live := *chatOut.GoalOffer
	if strings.TrimSpace(live.OfferID) != offerID || strings.TrimSpace(live.CommandID) != commandID {
		return uiprotocol.ChatGoalOffer{}, errors.New("目标提议已过期或轮次不匹配，已拒绝旧提议")
	}
	if liveConv := strings.TrimSpace(live.ConversationRef); liveConv != "" && liveConv != convRef {
		return uiprotocol.ChatGoalOffer{}, errors.New("提议内会话标识与原对话不一致，已拒绝错配提议")
	}
	if liveAgent := strings.TrimSpace(live.AgentRef); liveAgent != "" && liveAgent != agentRef {
		return uiprotocol.ChatGoalOffer{}, errors.New("提议内执行 Agent 与原对话不一致，已拒绝错配提议")
	}

	normLive, _, err := normalizeAndValidateOffer(live)
	if err != nil {
		return uiprotocol.ChatGoalOffer{}, fmt.Errorf("原对话当前提议未通过校验：%w", err)
	}
	if !equalChatGoalOffer(normLive, normOffer) {
		return uiprotocol.ChatGoalOffer{}, errors.New("目标提议内容与原对话当前快照不一致，可能已被篡改，已拒绝")
	}

	normLive.ConversationRef = convRef
	normLive.AgentRef = agentRef
	return normLive, nil
}

// ChooseExecutionModel 在人工明确选择首次 mcode 执行模型后，经原对话核实提议未过期未篡改、
// 原子落盘用户私有 execution.json，并自动重核原方案返回最新只读计划（仍需单独确认开工）。
func (h *goalEntryHost) ChooseExecutionModel(
	ctx context.Context,
	offer uiprotocol.ChatGoalOffer,
	selection tui.GoalExecutionChoiceSelection,
) (tui.GoalPlan, error) {
	return h.chooseExecutionModel(ctx, offer, selection)
}

func fromGoalPlan(gp goalPlan) tui.GoalPlan {
	return tui.GoalPlan{
		Offer:           gp.Offer,
		Preview:         gp.Preview,
		StartArgs:       gp.StartArgs,
		PlanDigest:      gp.PlanDigest,
		Summary:         gp.Summary,
		Gaps:            gp.Gaps,
		Ready:           gp.Ready,
		ExecutionChoice: fromGoalExecutionChoice(gp.ExecutionChoice),
	}
}

func toGoalPlan(tp tui.GoalPlan) goalPlan {
	return goalPlan{
		Offer:           tp.Offer,
		Preview:         tp.Preview,
		StartArgs:       tp.StartArgs,
		PlanDigest:      tp.PlanDigest,
		Summary:         tp.Summary,
		Gaps:            tp.Gaps,
		Ready:           tp.Ready,
		ExecutionChoice: toGoalExecutionChoice(tp.ExecutionChoice),
	}
}

func fromGoalStarted(gs goalStarted) tui.GoalStarted {
	return tui.GoalStarted{
		Client: gs.Client,
		Caps:   gs.Caps,
		Result: gs.Result,
	}
}

func stageHintFromGoalPlan(plan tui.GoalPlan) GoalL3StageHint {
	hint := GoalL3StageHint{
		Title:       strings.TrimSpace(plan.Offer.Draft.Title),
		Objective:   strings.TrimSpace(plan.Offer.Draft.Objective),
		Constraints: append([]string(nil), plan.Offer.Draft.Constraints...),
		Acceptance:  append([]string(nil), plan.Offer.Draft.Acceptance...),
	}
	d := plan.StartArgs.Draft
	if t := strings.TrimSpace(d.Title); t != "" {
		hint.Title = t
	}
	if o := strings.TrimSpace(d.Objective); o != "" {
		hint.Objective = o
	}
	if len(d.Constraints) > 0 {
		hint.Constraints = append([]string(nil), d.Constraints...)
	}
	if len(d.Acceptance) > 0 {
		hint.Acceptance = append([]string(nil), d.Acceptance...)
	}
	return hint
}
