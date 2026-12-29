package backend

import (
	"context"
	"net/http"
	"slices"

	"teda/internal/uiprotocol"
)

// responseView 是一次请求的响应视图：旧视图只含修订 1 已有的输出字段，当前视图另含目标当前任务与预算报价。
type responseView int

const (
	viewLegacy responseView = iota + 1
	viewCurrent
)

type responseViewKey struct{}

type nativeMessageTimeKey struct{}

// 只有原生 HTTP 接口需要显式协商。当前 Web 与进程内读取保留完整消息时间。
func messageTimeEnabled(ctx context.Context) bool {
	optedIn, nativeHTTP := ctx.Value(nativeMessageTimeKey{}).(bool)
	return responseViewOf(ctx) != viewLegacy && (!nativeHTTP || optedIn)
}

type clientChannelKey struct{}

func withClientChannel(ctx context.Context, channel string) context.Context {
	return context.WithValue(ctx, clientChannelKey{}, channel)
}

func clientChannelOf(ctx context.Context) string {
	if ch, ok := ctx.Value(clientChannelKey{}).(string); ok && ch != "" {
		return ch
	}
	return "native"
}

func withResponseView(ctx context.Context, view responseView) context.Context {
	return context.WithValue(ctx, responseViewKey{}, view)
}

// responseViewOf 返回请求的响应视图；上下文未携带时默认当前视图，进程内调用因此保持完整输出。
func responseViewOf(ctx context.Context) responseView {
	if view, ok := ctx.Value(responseViewKey{}).(responseView); ok {
		return view
	}
	return viewCurrent
}

// uiResponseView 把协商头解析为响应视图。缺省为旧视图，只接受单一的当前修订，其余取值一律拒绝。
func uiResponseView(h http.Header) (responseView, bool) {
	values := h.Values(uiprotocol.UIRevisionHeader)
	switch {
	case len(values) == 0, len(values) == 1 && values[0] == "":
		return viewLegacy, true
	case len(values) == 1 && values[0] == uiprotocol.UIRevisionCurrent:
		return viewCurrent, true
	}
	return viewLegacy, false
}

// currentRevisionFunction 报告函数是否只在当前视图提供。
func currentRevisionFunction(funcName string) bool {
	return funcName == uiprotocol.FuncObservationList || funcName == uiprotocol.FuncSuiteBillingGet ||
		funcName == uiprotocol.FuncGovernanceOpportunities || funcName == uiprotocol.FuncGovernanceSelect ||
		funcName == uiprotocol.FuncBudgetGet ||
		funcName == uiprotocol.FuncBudgetSet ||
		funcName == uiprotocol.FuncGoalsStart || funcName == uiprotocol.FuncGoalsRoute || funcName == uiprotocol.FuncGoalsRouteState ||
		funcName == uiprotocol.FuncGoalConversationSend ||
		funcName == uiprotocol.FuncGoalConversationGet ||
		funcName == uiprotocol.FuncGoalsPreview ||
		funcName == uiprotocol.FuncGoalsPlanResume ||
		uiprotocol.IsInteractionFunction(funcName) ||
		uiprotocol.IsPresalesFunction(funcName) ||
		funcName == uiprotocol.FuncInteractiveResource ||
		usesWebProjectReadBinding(funcName) ||
		uiprotocol.IsTaskBudgetFunction(funcName) ||
		uiprotocol.IsTaskSteerFunction(funcName)
}

// legacyBoardOut 是 ui.board.get 与 ui.board.apply 的旧视图：去掉目标当前任务、工作空间与客服扩展信息，
// 以及交付物上修订 2 新增的 task_id、run_id、source_revision、source_digest 与 conflicts；runs 内的同名字段修订 1 已有，保持原样。只改 DTO 副本，不触及持久化数据。
func legacyBoardOut(out uiprotocol.BoardOut) uiprotocol.BoardOut {
	out.Workspace = nil
	out.Presales = nil
	out.DeliveryCheck = nil
	goals := make([]uiprotocol.BoardGoal, len(out.Goals))
	for i, goal := range out.Goals {
		goal.CurrentTask = nil
		goal.PlanQuestion = nil
		goal.PresalesDemand = nil
		goal.PresalesCheck = nil
		if len(goal.Deliveries) > 0 {
			deliveries := make([]uiprotocol.BoardDelivery, len(goal.Deliveries))
			copy(deliveries, goal.Deliveries)
			for j := range deliveries {
				deliveries[j].TaskID, deliveries[j].RunID = "", ""
				deliveries[j].SourceRevision, deliveries[j].SourceDigest = "", ""
				deliveries[j].QuoteItems, deliveries[j].InteractiveResource = nil, nil
				deliveries[j].Conflicts = nil
			}
			goal.Deliveries = deliveries
		}
		goals[i] = goal
	}
	out.Goals = goals
	return out
}

// legacyCapabilitiesOut 是 ui.capabilities.get 的旧视图：隐藏修订 2 新增的 workspace、受控动作、客服资料与受信凭据宿主扩展对象。
func legacyCapabilitiesOut(out uiprotocol.CapabilitiesOut) uiprotocol.CapabilitiesOut {
	out.BSPWorkbenches = nil
	out.Chat.GoalConversation = nil
	out.Functions = slices.DeleteFunc(slices.Clone(out.Functions), isGoalConversationFunction)
	out.Workspace = nil
	out.Interaction = nil
	out.Presales = nil
	out.Board.TrustedSecretHost = nil
	return out
}

// legacyTasksOptionsOut 是 ui.tasks.options 的旧视图：隐藏修订 2 新增的配置修订、合法组合、绑定列表与工作空间身份。
func legacyTasksOptionsOut(out uiprotocol.TasksOptionsOut) uiprotocol.TasksOptionsOut {
	out.ConfigRevision = ""
	out.SelectedWorkspaceRef = ""
	out.Combinations = nil
	out.Workspace = nil
	if len(out.Workspaces) > 0 {
		ws := make([]uiprotocol.TaskWorkspaceOut, len(out.Workspaces))
		copy(ws, out.Workspaces)
		for i := range ws {
			ws[i].VerifierRefs = nil
		}
		out.Workspaces = ws
	}
	if len(out.Verifiers) > 0 {
		vers := make([]uiprotocol.TaskVerifierOut, len(out.Verifiers))
		copy(vers, out.Verifiers)
		for i := range vers {
			vers[i].WorkspaceRefs = nil
			vers[i].Bound = false
		}
		out.Verifiers = vers
	}
	return out
}

// legacyChatOut 是 ui.chat.* 的旧视图：隐藏修订 2+ 新增的 work_offer_id、activity 与 goal_offer。
// 只改 DTO 副本，不触及对话状态。
func legacyChatOut(out uiprotocol.ChatOut) uiprotocol.ChatOut {
	out.WorkOfferID = ""
	out.Activity = nil
	out.GoalOffer = nil
	for i := range out.Entries {
		if out.Entries[i].Kind == "detail" {
			out.Entries[i].Kind = "status"
		}
		out.Entries[i].Detail = nil
	}
	return out
}

// legacyTaskCodingSOPOut 是 TaskCodingSOPOut 的旧视图：隐藏修订 2 新增的进度投影字段
// （total_steps、next_node_id、next_node_ref）。只改 DTO 副本，不修改原指针指向的共享对象。
func legacyTaskCodingSOPOut(sop *uiprotocol.TaskCodingSOPOut) *uiprotocol.TaskCodingSOPOut {
	if sop == nil {
		return nil
	}
	cp := *sop
	cp.TotalSteps = 0
	cp.NextNodeID = ""
	cp.NextNodeRef = ""
	return &cp
}

// legacyTaskDetailOut 是 ui.tasks.* 任务详情与命令回执的旧视图：隐藏修订 2 新增的 usage、budget、
// steer、subagents/subagent_summary、run.session、verification 人工复核/来源字段与 coding_sop 进度投影字段（total_steps、next_node_id、next_node_ref）。只改 DTO 副本，不修改原对象。
func legacyTaskDetailOut(out uiprotocol.TaskDetailOut) uiprotocol.TaskDetailOut {
	out.Usage = nil
	out.Budget = nil
	out.Steer = nil
	out.Subagents = nil
	out.SubagentSummary = nil
	out.LatestActivity = nil
	if len(out.Runs) > 0 {
		runs := make([]uiprotocol.TaskRunOut, len(out.Runs))
		copy(runs, out.Runs)
		for i := range runs {
			runs[i].Session = ""
			runs[i].PriorDelegationsReported = false
			runs[i].Subagents = nil
			runs[i].SubagentSummary = nil
		}
		out.Runs = runs
	}
	if out.Verification != nil {
		vCopy := *out.Verification
		vCopy.Source = ""
		vCopy.MachinePassed = nil
		vCopy.ReportDigestMatched = false
		vCopy.MachineSummary = ""
		vCopy.HumanReviewed = false
		vCopy.HumanReviewStatus = ""
		out.Verification = &vCopy
	}
	out.CodingSOP = legacyTaskCodingSOPOut(out.CodingSOP)
	return out
}

// legacyGoalsStartOut 是 ui.goals.start 输出的旧视图投影：隔离嵌套 TaskDetailOut 的修订 2 字段，
// 只改 DTO 副本，不修改原指针指向的共享对象。
func legacyGoalsStartOut(out uiprotocol.GoalsStartOut) uiprotocol.GoalsStartOut {
	if out.Task != nil {
		taskCopy := legacyTaskDetailOut(*out.Task)
		out.Task = &taskCopy
	}
	return out
}

// taskDetailForView 按请求的响应视图投影任务详情与命令回执：旧视图隐藏修订 2 新增字段，当前视图保持完整输出。
func taskDetailForView(ctx context.Context, out uiprotocol.TaskDetailOut) uiprotocol.TaskDetailOut {
	if responseViewOf(ctx) == viewLegacy {
		return legacyTaskDetailOut(out)
	}
	return out
}

// projectResponse 按请求的响应视图投影成功输出；按结构体复制，不重新解析 JSON。
func projectResponse(out any, view responseView) any {
	if view != viewLegacy {
		return out
	}
	switch v := out.(type) {
	case envelope[uiprotocol.CapabilitiesOut]:
		v.Value = legacyCapabilitiesOut(v.Value)
		return v
	case envelope[uiprotocol.TasksOptionsOut]:
		v.Value = legacyTasksOptionsOut(v.Value)
		return v
	case envelope[uiprotocol.BoardOut]:
		v.Value = legacyBoardOut(v.Value)
		return v
	case envelope[uiprotocol.ChatOut]:
		v.Value = legacyChatOut(v.Value)
		return v
	case envelope[uiprotocol.TaskDetailOut]:
		v.Value = legacyTaskDetailOut(v.Value)
		return v
	case envelope[uiprotocol.GoalsStartOut]:
		v.Value = legacyGoalsStartOut(v.Value)
		return v
	case uiprotocol.TaskDetailOut:
		return legacyTaskDetailOut(v)
	case *uiprotocol.TaskDetailOut:
		if v == nil {
			return v
		}
		cp := legacyTaskDetailOut(*v)
		return &cp
	case uiprotocol.GoalsStartOut:
		return legacyGoalsStartOut(v)
	case *uiprotocol.GoalsStartOut:
		if v == nil {
			return v
		}
		cp := legacyGoalsStartOut(*v)
		return &cp
	case uiprotocol.TaskCodingSOPOut:
		return *legacyTaskCodingSOPOut(&v)
	case *uiprotocol.TaskCodingSOPOut:
		return legacyTaskCodingSOPOut(v)
	}
	return out
}
