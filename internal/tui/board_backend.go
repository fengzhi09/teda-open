package tui

import (
	"fmt"
	"strings"

	"teda/internal/uiprotocol"
)

// boardBackendBinding 保存正式目标工作面（F2 看板、工具终端、任务执行、预算设置等）
// 显式绑定的受管后台连接与身份快照。
// 与原顾问对话客户端 m.client / m.caps 严格分离：
//   - 原顾问对话（ui.chat.*、待发队列、会话历史与草稿）继续走 m.client / m.caps；
//   - 一旦工程已绑定受管实例 B，看板与工具等操作固定走 B，绝不回退到共享磁盘的初始预览实例 A。
type boardBackendBinding struct {
	client      caller
	caps        uiprotocol.CapabilitiesOut
	instanceID  string
	workspaceID string
	gen         int
}

func resolveClientInstanceID(c caller, caps uiprotocol.CapabilitiesOut) string {
	if id := strings.TrimSpace(caps.InstanceID); id != "" {
		return id
	}
	if c != nil {
		if getter, ok := c.(interface{ InstanceID() string }); ok {
			if id := strings.TrimSpace(getter.InstanceID()); id != "" {
				return id
			}
		}
	}
	return ""
}

func resolveWorkspaceID(caps uiprotocol.CapabilitiesOut, ws *uiprotocol.WorkspaceIdentityOut) string {
	if ws != nil {
		if id := strings.TrimSpace(ws.WorkspaceID); id != "" {
			return id
		}
	}
	if caps.Workspace != nil {
		if id := strings.TrimSpace(caps.Workspace.WorkspaceID); id != "" {
			return id
		}
	}
	return ""
}

func cloneWorkspaceIdentity(ws *uiprotocol.WorkspaceIdentityOut) *uiprotocol.WorkspaceIdentityOut {
	if ws == nil {
		return nil
	}
	cp := *ws
	return &cp
}

func mergeCapabilitiesWorkspace(caps uiprotocol.CapabilitiesOut, ws *uiprotocol.WorkspaceIdentityOut) uiprotocol.CapabilitiesOut {
	if caps.Workspace == nil && ws != nil {
		caps.Workspace = cloneWorkspaceIdentity(ws)
	}
	if caps.WorkspaceLabel == "" && caps.Workspace != nil && strings.TrimSpace(caps.Workspace.Label) != "" {
		caps.WorkspaceLabel = strings.TrimSpace(caps.Workspace.Label)
	}
	return caps
}

// boardBackend 返回当前正式目标工作面应使用的后台客户端、能力快照、预期实例、预期工作区与绑定代次。
// 读操作纯函数，无副作用，供所有看板/工具/任务/预算访问器复用。
func (m *model) boardBackend() (client caller, caps uiprotocol.CapabilitiesOut, instanceID, workspaceID string, gen int) {
	if m.boardBackendState.client != nil {
		b := m.boardBackendState
		return b.client, b.caps, b.instanceID, b.workspaceID, b.gen
	}
	if run := m.chat.goal.run; run != nil && run.client != nil {
		runCaps := mergeCapabilitiesWorkspace(run.caps, run.result.Workspace)
		instID := resolveClientInstanceID(run.client, runCaps)
		if instID == "" {
			instID = strings.TrimSpace(run.result.InstanceID)
		}
		wsID := resolveWorkspaceID(runCaps, run.result.Workspace)
		return run.client, runCaps, instID, wsID, m.boardBackendState.gen
	}
	instID := resolveClientInstanceID(m.client, m.caps)
	wsID := resolveWorkspaceID(m.caps, nil)
	return m.client, m.caps, instID, wsID, m.boardBackendState.gen
}

func (m *model) boardClient() caller {
	c, _, _, _, _ := m.boardBackend()
	return c
}

func (m *model) boardCaps() uiprotocol.CapabilitiesOut {
	_, caps, _, _, _ := m.boardBackend()
	return caps
}

func (m *model) boardInstanceID() string {
	_, _, instID, _, _ := m.boardBackend()
	return instID
}

func (m *model) boardWorkspaceID() string {
	_, _, _, wsID, _ := m.boardBackend()
	return wsID
}

func (m *model) boardBackendGen() int {
	return m.boardBackendState.gen
}

func (m *model) hasSeparateBoardBackend() bool {
	if m.boardBackendState.client == nil {
		return false
	}
	if m.boardBackendState.client != m.client {
		return true
	}
	baseInst := resolveClientInstanceID(m.client, m.caps)
	return baseInst != "" && m.boardBackendState.instanceID != "" && m.boardBackendState.instanceID != baseInst
}

// bindBoardBackend 显式绑定正式目标工作面到受管客户端与工作区实例。
// 当绑定目标切换到不同客户端、不同实例或不同工作区（含同名不同工程）时，
// 立即推进绑定代次并中止/清空旧后台的在途请求与缓存，防止旧响应污染或向错后台派发。
func (m *model) bindBoardBackend(client caller, caps uiprotocol.CapabilitiesOut, ws *uiprotocol.WorkspaceIdentityOut) bool {
	if client == nil {
		return false
	}
	mergedCaps := mergeCapabilitiesWorkspace(caps, ws)
	newInst := resolveClientInstanceID(client, mergedCaps)
	if mergedCaps.InstanceID == "" && newInst != "" {
		mergedCaps.InstanceID = newInst
	}
	newWS := resolveWorkspaceID(mergedCaps, ws)

	curClient, _, curInst, curWS, _ := m.boardBackend()
	sameClient := curClient == client
	sameInst := curInst == "" || newInst == "" || curInst == newInst
	sameWS := curWS == "" || newWS == "" || curWS == newWS

	if sameClient && sameInst && sameWS {
		if m.boardBackendState.client != nil {
			m.boardBackendState.caps = mergedCaps
			if newInst != "" {
				m.boardBackendState.instanceID = newInst
			}
			if newWS != "" {
				m.boardBackendState.workspaceID = newWS
			}
		} else {
			baseInst := resolveClientInstanceID(m.client, m.caps)
			baseWS := resolveWorkspaceID(m.caps, nil)
			if client != m.client ||
				(newInst != "" && baseInst != "" && newInst != baseInst) ||
				(newWS != "" && baseWS != "" && newWS != baseWS) {
				m.boardBackendState = boardBackendBinding{
					client:      client,
					caps:        mergedCaps,
					instanceID:  newInst,
					workspaceID: newWS,
					gen:         m.boardBackendState.gen + 1,
				}
				m.invalidateBoardBackendState()
				return true
			}
		}
		return false
	}

	m.boardBackendState = boardBackendBinding{
		client:      client,
		caps:        mergedCaps,
		instanceID:  newInst,
		workspaceID: newWS,
		gen:         m.boardBackendState.gen + 1,
	}
	m.invalidateBoardBackendState()
	return true
}

// syncBoardBackendFromActiveRun 确保当前活跃正式目标的受管后端已显式落入 boardBackendState。
func (m *model) syncBoardBackendFromActiveRun() {
	run := m.chat.goal.run
	if run == nil || run.client == nil {
		return
	}
	runCaps := mergeCapabilitiesWorkspace(run.caps, run.result.Workspace)
	if runCaps.InstanceID == "" && strings.TrimSpace(run.result.InstanceID) != "" {
		runCaps.InstanceID = strings.TrimSpace(run.result.InstanceID)
	}
	m.bindBoardBackend(run.client, runCaps, run.result.Workspace)
}

// invalidateBoardBackendState 在正式目标后端切换时中止并清空旧后端的看板、工具、任务与预算状态，
// 绝不影响原顾问对话（m.chat）的草稿、队列与转录。
func (m *model) invalidateBoardBackendState() {
	m.cancelBoard()
	m.cancelInteraction()
	m.invalidatePresalesBackendState()
	m.invalidatePresalesWorkflowState()
	m.cancelTasks()
	m.cancelBudget()

	b := &m.board
	if b.screen == boardScreenActivity {
		b.activity.notice = "工程后台已变更。按 Ctrl+R 读取当前工程。"
	}
	b.loadGen++
	b.applyGen++
	b.loading = false
	b.applying = false
	b.loaded = false
	b.data = uiprotocol.BoardOut{}
	b.items = nil
	b.cursor = 0
	b.offset = 0
	b.detailY = 0
	b.selectedKind = ""
	b.selectedTopicID = ""
	b.selectedGoalID = ""
	b.confirm = nil
	b.retry = nil
	b.backendChanged = false
	b.lastReceipt = ""
	b.goalTasks = map[string]string{}
	b.qa.clearSensitive()
	m.clearBoardDocs()
	m.clearBoardSuggestion()

	it := &m.board.interaction
	it.loadGen++
	it.actGen++
	it.loading = false
	it.busy = false
	it.busyAction = ""
	it.hasData = false
	it.data = uiprotocol.InteractionGetOut{}
	it.instanceID = ""
	it.workspaceID = ""
	it.goalID = ""
	it.goalTitle = ""
	it.goalRev = 0
	it.cursor = 0
	it.scrollY = 0
	it.detailY = 0
	it.unknownCmdID = ""
	it.errText = ""
	it.evidenceLoading = false
	it.evidenceOut = nil
	it.evidenceErr = ""
	m.clearInteractionDrafts()

	m.tasks.gen++
	m.tasks.listGen++
	m.tasks.navGen++
	m.invalidateTaskQuery()
	m.tasks.options = uiprotocol.TasksOptionsOut{}
	m.tasks.optionsLoaded = false
	m.tasks.list = nil
	m.tasks.listReady = false
	m.tasks.listCursor = 0
	m.tasks.detail = nil
	m.tasks.events = nil
	m.tasks.nextSeq = 0
	m.tasks.revision = 0
	m.tasks.stage = ""
	m.tasks.taskID = ""
	m.tasks.pending = pendingCommand{}
	m.tasks.boardBinding = nil
	m.tasks.writeTask = ""
	m.tasks.backendChanged = false

	m.budget.gen++
	m.budget.loaded = false
	m.budget.loading = false
	m.budget.saving = false

	m.resetTaskBudgetForBackendChange()
	m.resetTaskSteer(taskSteerOriginTaskDetail)
	m.resetTaskSteer(taskSteerOriginBoard)
}

// validateBackendIdentity 校验后台响应中的实例标识与工作区身份是否与发出请求时的预期绑定一致，
// 防护后台重启换实例以及同名不同工程的跨区错响应。
func validateBackendIdentity(expectedInst, gotInst, expectedWS string, gotWS *uiprotocol.WorkspaceIdentityOut) (string, bool) {
	expInst := strings.TrimSpace(expectedInst)
	actInst := strings.TrimSpace(gotInst)
	if expInst != "" && actInst != "" && actInst != expInst {
		return fmt.Sprintf("后台实例不一致（预期 %s，收到 %s），已拒绝过期或异实例响应；请退出后重新连接目标后台。",
			SafeText(expInst), SafeText(actInst)), true
	}
	expWS := strings.TrimSpace(expectedWS)
	actWS := ""
	if gotWS != nil {
		actWS = strings.TrimSpace(gotWS.WorkspaceID)
	}
	if expWS != "" && actWS != "" && actWS != expWS {
		return fmt.Sprintf("工作区身份不一致（预期 %s，收到 %s），已拒绝跨工程响应（同名不同工程保护）。",
			SafeText(expWS), SafeText(actWS)), true
	}
	return "", false
}
