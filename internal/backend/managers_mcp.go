package backend

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"teda/internal/conversation"
	"teda/internal/goalbook"
	"teda/internal/runmodel"
	"teda/internal/taskruntime"
	"teda/internal/uiprotocol"
)

const (
	managerTaskScanLimit = 80
	managerL2Limit       = 24
	managerL2ToolLimit   = 64
	managerL2ToolBytes   = 160 << 10
)

func (s *Service) mcpInventory(ctx context.Context, workspaceID string) uiprotocol.MCPInventory {
	out := uiprotocol.MCPInventory{Agents: []uiprotocol.MCPAgent{}, Services: []uiprotocol.MCPService{}}
	if s.chat != nil {
		for _, observed := range s.chat.AdviserInstances(managerChatScope(ctx)) {
			agent := managerAdviser(observed)
			if observed.GoalID != "" {
				if goal, err := goalbook.ReadWorkspaceGoal(s.boardStateBaseDir(), workspaceID, observed.GoalID, s.cfg.BoardOptions...); err == nil {
					agent.GoalID = goal.ID
				}
			}
			out.Agents = append(out.Agents, agent)
		}
	}
	services, err := managerMCPCatalog(ctx)
	if err != nil {
		out.Note = "系统工具目录暂不可用。"
	} else {
		out.Services = append(out.Services, services...)
	}
	s.appendManagerL2(ctx, workspaceID, &out)
	return out
}

func managerAdviser(observed conversation.AdviserInstance) uiprotocol.MCPAgent {
	agent := uiprotocol.MCPAgent{
		ID: observed.ID, Layer: "L3", AgentRef: observed.AgentRef, Name: "工程顾问",
		State: observed.Stage, MCPState: uiprotocol.MCPAgentUnknown, Tools: []uiprotocol.MCPGrant{},
		Evidence: "当前网页会话的顾问状态来自后台对话内核。",
	}
	if observed.AgentRef == conversation.AgentRefL3Model {
		agent.Name = "独立 L3 推理模型"
		agent.Evidence = "后台直接调用推理模型，当前入口没有 MCP 网关。"
		if observed.Stage == conversation.StageIdle {
			agent.Evidence = "后台已装配独立推理客户端，当前网页没有该模型的在途请求。"
		}
	}
	if !observed.UpdatedAt.IsZero() {
		agent.UpdatedAt = stamp(observed.UpdatedAt)
	}
	if observed.ManagedMCPAbsent {
		agent.MCPState = uiprotocol.MCPAgentNone
	}
	return agent
}

func (s *Service) appendManagerL2(ctx context.Context, workspaceID string, out *uiprotocol.MCPInventory) {
	if s.tasks == nil || s.tasks.cfg.Runtime == nil || s.cfg.WorkspaceMode == WorkspaceModeLegacyMultiProject {
		return
	}
	workspace := s.tasks.workspaceForRoot(s.cfg.Workspace)
	if workspace == nil || !s.tasks.workspaceAliasCurrent(workspace) {
		return
	}
	runtime := s.tasks.cfg.Runtime
	ids, err := managerTaskIDs(ctx, runtime, workspace.Root)
	if err != nil {
		out.Note = strings.TrimSpace(out.Note + " 执行器状态暂不可用。")
		return
	}
	out.Note = strings.TrimSpace(out.Note + " 历史部分显示近期运行。")
	count := 0
	for _, id := range ids {
		if ctx.Err() != nil {
			return
		}
		view, err := runtime.Get(ctx, id)
		if err != nil || !s.managerTaskRoot(view, workspace) {
			continue
		}
		goalID, current, owned := s.managerTaskGoal(view, workspaceID)
		if !owned {
			continue
		}
		run := view.ActiveRun
		if run == nil {
			run = view.LastRun
		}
		if run == nil || run.Run == "" {
			continue
		}
		if count == managerL2Limit {
			out.Truncated = true
			break
		}
		count++
		id := shortHash("l2-", s.instanceID+"\x00"+workspaceID+"\x00"+view.ID+"\x00"+string(run.Run), 16)
		agent := uiprotocol.MCPAgent{
			ID: id, Layer: "L2", Name: "原生执行器", State: string(view.Stage),
			MCPState: uiprotocol.MCPAgentInactive, Evidence: "任务运行记录仍可查看，本次没有有效的工具清单。",
			Tools: []uiprotocol.MCPGrant{}, GoalID: goalID, TaskID: view.ID, RunID: string(run.Run), UpdatedAt: stamp(view.UpdatedAt),
		}
		if current && managerTaskCanProbe(view) && !s.observeManagerL2(ctx, workspaceID, workspace, view, &agent, out) {
			continue
		}
		out.Agents = append(out.Agents, agent)
	}
}

func managerTaskIDs(ctx context.Context, runtime *taskruntime.Runtime, root string) ([]string, error) {
	current, err := runtime.LifecycleSnapshot(root)
	if err != nil {
		return nil, err
	}
	recent, err := runtime.List(ctx, managerTaskScanLimit)
	if err != nil {
		return nil, err
	}
	slices.SortStableFunc(current.Tasks, func(a, b taskruntime.LifecycleEvent) int { return b.At.Compare(a.At) })
	ids := make([]string, 0, len(current.Tasks)+len(recent))
	var pausedOrSettling []string
	seen := make(map[string]bool, len(current.Tasks))
	for _, task := range current.Tasks {
		seen[task.TaskID] = true
		if managerExecutableStage(task.Phase) {
			ids = append(ids, task.TaskID)
		} else {
			pausedOrSettling = append(pausedOrSettling, task.TaskID)
		}
	}
	ids = append(ids, pausedOrSettling...)
	for _, task := range recent {
		if !seen[task.ID] {
			ids = append(ids, task.ID)
		}
	}
	return ids, nil
}

func (s *Service) managerTaskRoot(view taskruntime.TaskView, workspace *TaskWorkspace) bool {
	root := filepath.Clean(workspace.Root)
	source := filepath.Clean(view.SourceRoot)
	if source != root {
		alias, ok := s.tasks.workspaceAliases[workspace.Ref]
		if !ok || source != filepath.Clean(alias.path) {
			return false
		}
	}
	return cleanRealPath(view.SourceRoot) == root && cleanRealPath(s.cfg.Workspace) == root &&
		s.tasks.workspaceAliasCurrent(workspace)
}

func (s *Service) managerTaskGoal(view taskruntime.TaskView, workspaceID string) (goalID string, current, owned bool) {
	goalID = codingTaskGoalID(view)
	if goalID == "" {
		if view.GoalID == "" || view.GoalID == view.ID {
			return "", true, true
		}
		goalID = view.GoalID
	}
	// The workspace directory itself must not be an alias for another goalbook.
	info, err := os.Lstat(filepath.Join(s.boardStateBaseDir(), workspaceID))
	if err != nil || !info.IsDir() {
		return "", false, false
	}
	goal, err := goalbook.ReadWorkspaceGoal(s.boardStateBaseDir(), workspaceID, goalID, s.cfg.BoardOptions...)
	if err != nil || !slices.ContainsFunc(goal.TaskLinks, func(link goalbook.TaskLink) bool { return link.TaskID == view.ID }) {
		return "", false, false
	}
	current = goal.Status == goalbook.GoalActive
	if isCodingTaskView(view) {
		link, _ := goal.LatestTaskLink(codingSuiteID)
		current = current && isCodingSuiteBound(goal) && codingGoalLinkMatches(goal, view) &&
			(link.InvocationID == "" || link.InvocationID == view.CodingInvocationID)
	}
	return goal.ID, current, true
}

func managerExecutableStage(stage taskruntime.Stage) bool {
	return stage == taskruntime.StageStarting || stage == taskruntime.StageRunning
}

func managerTaskCanProbe(view taskruntime.TaskView) bool {
	return managerExecutableStage(view.Stage) &&
		view.ActiveRun != nil && view.ActiveRun.Run != "" && view.GrantEpoch != 0 && view.ActiveRun.GrantEpoch == view.GrantEpoch
}

func (s *Service) observeManagerL2(ctx context.Context, workspaceID string, workspace *TaskWorkspace, view taskruntime.TaskView, agent *uiprotocol.MCPAgent, out *uiprotocol.MCPInventory) bool {
	agent.MCPState = uiprotocol.MCPAgentUnknown
	agent.Evidence = "任务正在推进，尚未核实原生会话与 MCP 网关。"
	probe := s.tasks.cfg.ProbeL2MCP
	if probe == nil || s.tasks.guardRegistration(view.ID) != nil {
		return true
	}
	if binding, ok := ctx.Value(webProjectReadBindingKey{}).(webProjectReadBinding); ok && !binding.active() {
		return false
	}
	query := runmodel.L2MCPQuery{Task: runmodel.TaskID(view.ID), Run: view.ActiveRun.Run, WorkspaceID: workspaceID, GrantEpoch: view.GrantEpoch}
	observed := probe(ctx, query)
	latest, err := s.tasks.cfg.Runtime.Get(ctx, view.ID)
	if err != nil || !s.managerTaskRoot(latest, workspace) || ctx.Err() != nil {
		return false
	}
	_, current, owned := s.managerTaskGoal(latest, workspaceID)
	if !owned {
		return false
	}
	if !current || !managerTaskCanProbe(latest) || latest.ActiveRun.Run != query.Run || latest.GrantEpoch != query.GrantEpoch {
		agent.MCPState = uiprotocol.MCPAgentInactive
		agent.Evidence = "查询期间运行或授权已变更。"
		if latest.ActiveRun == nil || latest.ActiveRun.Run == query.Run {
			agent.State, agent.UpdatedAt = string(latest.Stage), stamp(latest.UpdatedAt)
		}
		return true
	}
	agent.State, agent.UpdatedAt = string(latest.Stage), stamp(latest.UpdatedAt)
	if observed.NativeSessionObserved {
		agent.Evidence = "执行器已观察到本次原生会话。"
	}
	switch observed.State {
	case runmodel.L2MCPNoGateway:
		agent.MCPState = uiprotocol.MCPAgentNone
		agent.Evidence = "本次原生执行没有受管 MCP 网关。"
	case runmodel.L2MCPInactive:
		agent.MCPState = uiprotocol.MCPAgentInactive
		agent.Evidence = "工具清单对应的运行已结束或授权已失效。"
	case runmodel.L2MCPUnavailable:
		agent.MCPState = uiprotocol.MCPAgentUnavailable
		agent.Evidence = "本次运行的 MCP 网关暂未返回可核实的工具清单。"
	case runmodel.L2MCPAvailable:
		agent.MCPState = uiprotocol.MCPAgentVerified
		if observed.NativeSessionObserved {
			agent.Evidence = "执行器已观察到本次原生会话，并核实了网关工具清单。"
		} else {
			agent.Evidence = "已核实本次网关的工具清单，原生会话仍待确认。"
		}
		serviceID := shortHash("l2-mcp-", fmt.Sprintf("%s:%d", agent.ID, query.GrantEpoch), 16)
		service, truncated := managerL2Service(serviceID, observed.Tools)
		out.Truncated = out.Truncated || truncated
		out.Services = append(out.Services, service)
		for _, tool := range service.Tools {
			agent.Tools = append(agent.Tools, uiprotocol.MCPGrant{ServiceID: serviceID, Name: tool.Name})
		}
	}
	return true
}

func managerL2Service(id string, advertised []runmodel.MCPToolDescription) (uiprotocol.MCPService, bool) {
	service := uiprotocol.MCPService{
		ID: id, Name: "L2 运行资源网关", Source: "当前运行以本次授权实时查询的 MCP 网关。", Tools: []uiprotocol.MCPTool{},
	}
	counts := make(map[string]int, len(advertised))
	for _, tool := range advertised {
		counts[tool.Name]++
	}
	truncated, size := false, 0
	for _, tool := range advertised {
		if tool.Name == "" || counts[tool.Name] != 1 || len(tool.Name) > 128 || sensitiveID(tool.Name) {
			truncated = true
			continue
		}
		input, output := managerToolSchema(tool.InputSchema), managerToolSchema(tool.OutputSchema)
		title, description := historyText(tool.Title, 256), historyText(tool.Description, 2048)
		size += len(tool.Name) + len(title) + len(description) + len(input) + len(output)
		if len(service.Tools) >= managerL2ToolLimit || size > managerL2ToolBytes {
			truncated = true
			break
		}
		service.Tools = append(service.Tools, uiprotocol.MCPTool{
			Name: tool.Name, Title: title, Description: description, ReadOnly: tool.ReadOnly,
			InputSchema: input, OutputSchema: output,
		})
	}
	return service, truncated
}

func managerToolSchema(raw json.RawMessage) json.RawMessage {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '{' || !json.Valid(raw) {
		return nil
	}
	return raw
}
