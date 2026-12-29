package backend

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"

	"teda/internal/taskruntime"
	"teda/internal/uiprotocol"
)

// problem 构造稳定错误体；消息里不出现路径、凭据与底层错误文本。
func problem(code, message string, retryable bool) *uiprotocol.Problem {
	return &uiprotocol.Problem{Code: code, Message: message, Retryable: retryable}
}

// mapError 把内部错误折叠成稳定错误码；取消与超时单独识别。
func mapError(ctx context.Context, err error, fallback string) *uiprotocol.Problem {
	switch {
	case errors.Is(err, context.Canceled), ctx.Err() != nil && errors.Is(ctx.Err(), context.Canceled):
		return problem(uiprotocol.CodeCanceled, "请求已取消。", true)
	case errors.Is(err, context.DeadlineExceeded), ctx.Err() != nil && errors.Is(ctx.Err(), context.DeadlineExceeded):
		return problem(uiprotocol.CodeTimeout, "请求已超过操作截止时间。", true)
	default:
		return problem(uiprotocol.CodeDependencyUnavailable, fallback, true)
	}
}

// guardInstance 在任何模型或写副作用前拒绝来自旧后台实例的请求；聊天与任务共用这一条核对。
// 只验证响应来不及：那时目标已经交给新实例。
func guardInstance(instanceID, expected string) *uiprotocol.Problem {
	if expected == "" || expected != instanceID {
		return problem(uiprotocol.CodeBackendChanged, "请求所属的后台实例已不在服务，未执行任何操作，请刷新后重新确认。", false)
	}
	return nil
}

type errorProblemRow struct {
	err   error
	code  string
	text  string
	retry bool
}

func matchErrorProblem(err error, table []errorProblemRow, fallbackCode, fallbackText string, fallbackRetry bool) *uiprotocol.Problem {
	for _, row := range table {
		if errors.Is(err, row.err) {
			return problem(row.code, row.text, row.retry)
		}
	}
	return problem(fallbackCode, fallbackText, fallbackRetry)
}

type routeHandler func(ctx context.Context, s *Service, raw []byte, base baseArgsView) (any, *uiprotocol.Problem)

// typedRoute 把强类型处理函数包装为统一路由项，严格解码入参并在成功时封装公共响应字段。
func typedRoute[A, V any](fn func(*Service, context.Context, A) (V, *uiprotocol.Problem)) routeHandler {
	return func(ctx context.Context, s *Service, raw []byte, base baseArgsView) (any, *uiprotocol.Problem) {
		var args A
		if prob := decodeArgs(raw, &args); prob != nil {
			return nil, prob
		}
		value, prob := fn(s, ctx, args)
		if prob != nil {
			return nil, prob
		}
		return withBase(value, base, s.instanceID), nil
	}
}

func taskCmdRoute[A any](build func(A) taskCommandCall) routeHandler {
	return typedRoute(func(s *Service, ctx context.Context, args A) (uiprotocol.TaskDetailOut, *uiprotocol.Problem) {
		return s.execTaskCommand(ctx, build(args))
	})
}

func boardRoute(funcName string) routeHandler {
	return func(ctx context.Context, s *Service, raw []byte, base baseArgsView) (any, *uiprotocol.Problem) {
		return s.dispatchBoard(ctx, funcName, raw, base)
	}
}

var funcRoutes = map[string]routeHandler{
	uiprotocol.FuncBSPImportRead:           bspImportRoute(false),
	uiprotocol.FuncBSPImportApply:          bspImportRoute(true),
	uiprotocol.FuncCodingPRRead:            codingPRRoute(false),
	uiprotocol.FuncCodingPRApply:           codingPRRoute(true),
	uiprotocol.FuncPresalesSimulate:        simulatePresalesRoute,
	uiprotocol.FuncProfessionsRead:         professionRoute(false),
	uiprotocol.FuncProfessionsApply:        professionRoute(true),
	uiprotocol.FuncGoalConversationSend:    goalConversationRoute(uiprotocol.FuncGoalConversationSend, (*Service).goalConversationSend),
	uiprotocol.FuncGoalConversationGet:     goalConversationRoute(uiprotocol.FuncGoalConversationGet, (*Service).goalConversationGet),
	uiprotocol.FuncGovernanceOpportunities: typedRoute((*Service).governanceOpportunities),
	uiprotocol.FuncGovernanceSelect:        typedRoute((*Service).governanceSelect),
	uiprotocol.FuncObservationList:         typedRoute((*Service).observationList),
	uiprotocol.FuncSuiteBillingGet:         typedRoute((*Service).suiteBillingGet),
	uiprotocol.FuncCollabGet:               typedRoute((*Service).collabGet),
	uiprotocol.FuncCollabReview:            typedRoute((*Service).collabReview),
	uiprotocol.FuncCollabDispatch:          typedRoute((*Service).collabDispatch),
	uiprotocol.FuncCollabLocalView:         typedRoute((*Service).collabLocalView),
	uiprotocol.FuncCollabMeet:              typedRoute((*Service).collabMeet),
	uiprotocol.FuncCapabilitiesGet: typedRoute(func(s *Service, ctx context.Context, _ uiprotocol.CapabilitiesArgs) (uiprotocol.CapabilitiesOut, *uiprotocol.Problem) {
		return s.capabilities(clientChannelOf(ctx) == "web"), nil
	}),
	uiprotocol.FuncSourcesList:     typedRoute((*Service).listSources),
	uiprotocol.FuncSessionTimeline: typedRoute((*Service).timeline),
	uiprotocol.FuncSessionEvidence: typedRoute((*Service).evidence),
	uiprotocol.FuncContentView:     typedRoute((*Service).viewContent),
	uiprotocol.FuncDiagnosisLocal:  typedRoute((*Service).diagnose),
	uiprotocol.FuncDiagnosisPrepare: typedRoute(func(s *Service, ctx context.Context, a uiprotocol.DiagnosisPrepareArgs) (uiprotocol.DiagnosisPrepareOut, *uiprotocol.Problem) {
		return s.semantic.Prepare(ctx, a)
	}),
	uiprotocol.FuncDiagnosisSubmit: typedRoute(func(s *Service, ctx context.Context, a uiprotocol.DiagnosisSubmitArgs) (uiprotocol.DiagnosisSubmitOut, *uiprotocol.Problem) {
		return s.semantic.Submit(ctx, a)
	}),
	uiprotocol.FuncKnowledgeSearch: typedRoute(func(s *Service, ctx context.Context, a uiprotocol.KnowledgeSearchArgs) (uiprotocol.KnowledgeSearchOut, *uiprotocol.Problem) {
		return s.knowledge.Search(ctx, a)
	}),
	uiprotocol.FuncKnowledgeFetch: typedRoute(func(s *Service, ctx context.Context, a uiprotocol.KnowledgeFetchArgs) (uiprotocol.KnowledgeFetchOut, *uiprotocol.Problem) {
		return s.knowledge.Fetch(ctx, a)
	}),
	uiprotocol.FuncSessionRelease:       typedRoute((*Service).release),
	uiprotocol.FuncChatSend:             typedRoute((*Service).chatSend),
	uiprotocol.FuncChatGet:              typedRoute((*Service).chatGet),
	uiprotocol.FuncChatCancel:           typedRoute((*Service).chatCancelTurn),
	uiprotocol.FuncChatClose:            typedRoute((*Service).chatClose),
	uiprotocol.FuncBudgetGet:            typedRoute((*Service).budgetGet),
	uiprotocol.FuncBudgetSet:            typedRoute((*Service).budgetSet),
	uiprotocol.FuncGoalsRoute:           typedRoute((*Service).goalsRoute),
	uiprotocol.FuncGoalsRouteState:      typedRoute((*Service).goalsRouteState),
	uiprotocol.FuncL4Overview:           l4OverviewRoute,
	uiprotocol.FuncDecisionPropose:      typedRoute((*Service).decisionPropose),
	uiprotocol.FuncBoardGet:             boardRoute(uiprotocol.FuncBoardGet),
	uiprotocol.FuncBoardActivity:        typedRoute((*Service).boardActivity),
	uiprotocol.FuncBoardApply:           boardRoute(uiprotocol.FuncBoardApply),
	uiprotocol.FuncGoalsStart:           typedRoute((*Service).goalsStart),
	uiprotocol.FuncGoalsPlanResume:      typedRoute((*Service).resumeGoalPlanning),
	uiprotocol.FuncGoalsPreview:         typedRoute((*Service).goalsPreview),
	uiprotocol.FuncInteractionGet:       typedRoute((*Service).interactionGet),
	uiprotocol.FuncInteractionGrant:     typedRoute((*Service).interactionGrant),
	uiprotocol.FuncInteractionRevoke:    typedRoute((*Service).interactionRevoke),
	uiprotocol.FuncInteractionPropose:   typedRoute((*Service).interactionPropose),
	uiprotocol.FuncInteractionApprove:   typedRoute((*Service).interactionApprove),
	uiprotocol.FuncInteractionReject:    typedRoute((*Service).interactionReject),
	uiprotocol.FuncInteractionStop:      typedRoute((*Service).interactionStop),
	uiprotocol.FuncInteractionReconcile: typedRoute((*Service).interactionReconcile),
	uiprotocol.FuncInteractionEvidence:  typedRoute((*Service).interactionEvidence),
	uiprotocol.FuncPresalesStatus:       typedRoute((*Service).presalesStatus),
	uiprotocol.FuncPresalesCurrent:      typedRoute((*Service).presalesCurrent),
	uiprotocol.FuncInteractiveResource:  typedRoute((*Service).interactiveResource),
	uiprotocol.FuncDataDisplayRead:      dataDisplayReadRoute,
	uiprotocol.FuncManagersRead:         managersReadRoute,
	uiprotocol.FuncPresalesQuote:        typedRoute((*Service).presalesQuote),
	uiprotocol.FuncPresalesReplyRead:    typedRoute((*Service).presalesReplyRead),
	uiprotocol.FuncPresalesStartRead:    typedRoute((*Service).presalesStartRead),
	uiprotocol.FuncPresalesPreflight:    typedRoute((*Service).presalesPreflight),
	uiprotocol.FuncPresalesPublish:      typedRoute((*Service).presalesPublish),
	uiprotocol.FuncPresalesRevoke:       typedRoute((*Service).presalesRevoke),
	uiprotocol.FuncPresalesSelect:       typedRoute((*Service).presalesSelect),
	uiprotocol.FuncTaskBudgetPrefsGet:   typedRoute((*Service).taskBudgetPrefsGet),
	uiprotocol.FuncTaskBudgetPrefsSet:   typedRoute((*Service).taskBudgetPrefsSet),
	uiprotocol.FuncTaskBudgetGet:        typedRoute((*Service).taskBudgetGet),
	uiprotocol.FuncTaskBudgetCheck:      typedRoute((*Service).taskBudgetCheck),
	uiprotocol.FuncTaskBudgetPolicy:     typedRoute((*Service).taskBudgetPolicy),
	uiprotocol.FuncTaskBudgetResolve:    typedRoute((*Service).taskBudgetResolve),
	uiprotocol.FuncTasksOptions: typedRoute(func(s *Service, ctx context.Context, a uiprotocol.TasksOptionsArgs) (uiprotocol.TasksOptionsOut, *uiprotocol.Problem) {
		if responseViewOf(ctx) == viewLegacy && strings.TrimSpace(a.WorkspaceRef) != "" {
			return uiprotocol.TasksOptionsOut{}, taskInvalid("workspace_ref 筛选需要 " + uiprotocol.UIRevisionHeader + ": " + uiprotocol.UIRevisionCurrent + "。")
		}
		return s.tasks.options(a, s.workspaceIdentity())
	}),
	uiprotocol.FuncTasksSubmit: typedRoute((*Service).submitTask),
	uiprotocol.FuncTasksList: typedRoute(func(s *Service, ctx context.Context, a uiprotocol.TasksListArgs) (uiprotocol.TasksListOut, *uiprotocol.Problem) {
		return s.tasks.list(ctx, a)
	}),
	uiprotocol.FuncTasksGet: typedRoute((*Service).getTask),
	uiprotocol.FuncTasksEvents: typedRoute(func(s *Service, ctx context.Context, a uiprotocol.TasksEventsArgs) (uiprotocol.TasksEventsOut, *uiprotocol.Problem) {
		return s.tasks.events(ctx, a)
	}),
	uiprotocol.FuncTasksRespond: typedRoute((*Service).respondTask),
	uiprotocol.FuncTasksCancel: taskCmdRoute(func(a uiprotocol.TasksCancelArgs) taskCommandCall {
		return taskCommandCall{taskCommandInput{a.CommandID, a.TaskID, a.ExpectedRevision, a.ExpectedBackendInstanceID}, "", taskCommandOpts{instanceExempt: true}, (*taskruntime.Runtime).Cancel}
	}),
	uiprotocol.FuncTasksRetry: typedRoute((*Service).retryTask),
	uiprotocol.FuncTasksUpdate: taskCmdRoute(func(a uiprotocol.TasksUpdateArgs) taskCommandCall {
		g := strings.TrimSpace(a.Goal)
		return taskCommandCall{taskCommandInput{a.CommandID, a.TaskID, a.ExpectedRevision, a.ExpectedBackendInstanceID}, g, taskCommandOpts{emptyTextMsg: "goal 不能为空。", forbidBoundGoalEdit: true}, goalEdit((*taskruntime.Runtime).Update, g)}
	}),
	uiprotocol.FuncTasksAppend: taskCmdRoute(func(a uiprotocol.TasksAppendArgs) taskCommandCall {
		g := strings.TrimSpace(a.Addition)
		return taskCommandCall{taskCommandInput{a.CommandID, a.TaskID, a.ExpectedRevision, a.ExpectedBackendInstanceID}, g, taskCommandOpts{emptyTextMsg: "addition 不能为空。", forbidBoundGoalEdit: true}, goalEdit((*taskruntime.Runtime).AppendGoal, g)}
	}),
	uiprotocol.FuncTasksReconcile: typedRoute(func(s *Service, ctx context.Context, a uiprotocol.TasksReconcileArgs) (uiprotocol.TaskDetailOut, *uiprotocol.Problem) {
		return s.reconcileTask(ctx, a.TaskID)
	}),
	uiprotocol.FuncTasksPause: taskCmdRoute(func(a uiprotocol.TasksPauseArgs) taskCommandCall {
		return taskCommandCall{taskCommandInput{a.CommandID, a.TaskID, a.ExpectedRevision, a.ExpectedBackendInstanceID}, "", taskCommandOpts{}, (*taskruntime.Runtime).Pause}
	}),
	uiprotocol.FuncTasksResume: taskCmdRoute(func(a uiprotocol.TasksResumeArgs) taskCommandCall {
		return taskCommandCall{taskCommandInput{a.CommandID, a.TaskID, a.ExpectedRevision, a.ExpectedBackendInstanceID}, "", taskCommandOpts{checkRegistration: true, checkBoundGoal: true}, (*taskruntime.Runtime).Resume}
	}),
	uiprotocol.FuncTasksSteerPreview:        typedRoute((*Service).tasksSteerPreview),
	uiprotocol.FuncTasksSteerConfirm:        typedRoute((*Service).tasksSteerConfirm),
	uiprotocol.FuncTasksSteerEdit:           typedRoute((*Service).tasksSteerEdit),
	uiprotocol.FuncTasksSteerCancel:         typedRoute((*Service).tasksSteerCancel),
	uiprotocol.FuncTasksSteerReview:         typedRoute((*Service).tasksSteerReview),
	uiprotocol.FuncTasksDeliveryRetest:      typedRoute((*Service).VerifyCodingDelivery),
	uiprotocol.FuncTasksDeliveryPreviewList: typedRoute((*Service).ListCodingDeliveryPreview),
	uiprotocol.FuncTasksDeliveryPreviewRead: typedRoute((*Service).ReadCodingDeliveryPreview),
	uiprotocol.FuncTasksCandidateDelivery:   typedRoute((*Service).GetCodingCandidateDelivery),
	uiprotocol.FuncTasksCandidateExport:     typedRoute((*Service).ExportCodingCandidateAndroid),
	uiprotocol.FuncArtifactsGet: typedRoute(func(s *Service, ctx context.Context, a uiprotocol.ArtifactsGetArgs) (uiprotocol.ArtifactsGetOut, *uiprotocol.Problem) {
		return s.tasks.artifact(ctx, a)
	}),
	uiprotocol.FuncExperienceList:      typedRoute((*Service).experienceList),
	uiprotocol.FuncExperienceExtract:   typedRoute((*Service).experienceExtract),
	uiprotocol.FuncExperienceAuthorize: typedRoute((*Service).experienceAuthorize),
	uiprotocol.FuncExperienceRevoke:    typedRoute((*Service).experienceRevoke),
}

// Dispatch 按 func_name 路由并完成版本、授权与合同校验。返回值为已序列化的成功输出或稳定错误。
// 函数名只认 uiprotocol.SupportedFunctions 这一份登记表，未登记的名字在解码任何入参前拒绝。
func (s *Service) Dispatch(ctx context.Context, req uiprotocol.Request) (json.RawMessage, *uiprotocol.Problem, string) {
	if err := ctx.Err(); err != nil {
		return nil, mapError(ctx, err, "请求已取消。"), ""
	}
	if !slices.Contains(uiprotocol.SupportedFunctions, req.FuncName) {
		return nil, problem(uiprotocol.CodeUnknownFunction, "未知 func_name。", false), ""
	}

	base, prob := decodeBase(req.FuncArgs)
	if prob != nil {
		return nil, prob, ""
	}
	if base.Version() != uiprotocol.APIVersion {
		return nil, problem(uiprotocol.CodeVersionUnsupported, "不支持的 api_version。", false), base.ID()
	}
	view := responseViewOf(ctx)
	if view == viewLegacy && (currentRevisionFunction(req.FuncName) || uiprotocol.IsTaskDeliveryFunction(req.FuncName)) {
		return nil, problem(uiprotocol.CodeVersionUnsupported, "该函数需要 "+uiprotocol.UIRevisionHeader+": "+uiprotocol.UIRevisionCurrent+"。", false), base.ID()
	}

	if isRemovalRequest(req) {
		if !s.removalMu.TryLock() {
			return nil, problem(uiprotocol.CodeBusy, "工程仍有请求在处理，请等当前操作结束后重试。", true), base.ID()
		}
		defer s.removalMu.Unlock()
	} else {
		s.removalMu.RLock()
		defer s.removalMu.RUnlock()
	}

	var out any
	createdSnapshotRef := ""
	if req.FuncName == uiprotocol.FuncSessionOpen {
		var args uiprotocol.SessionOpenArgs
		if prob = decodeArgs(req.FuncArgs, &args); prob == nil {
			var value uiprotocol.SessionOpenOut
			if value, prob = s.openSnapshot(ctx, args); prob == nil {
				createdSnapshotRef = value.SnapshotRef
				out = withBase(value, base, s.instanceID)
			}
		}
	} else if handler, ok := funcRoutes[req.FuncName]; ok {
		out, prob = handler(ctx, s, req.FuncArgs, base)
		if prob == nil {
			out = projectResponse(out, view)
		}
	} else {
		prob = problem(uiprotocol.CodeUnknownFunction, "未知 func_name。", false)
	}
	if prob != nil {
		return nil, prob, base.ID()
	}

	raw, err := json.Marshal(out)
	if err != nil {
		return nil, problem(uiprotocol.CodeInternal, "结果序列化失败。", false), base.ID()
	}
	if err := ctx.Err(); err != nil {
		if createdSnapshotRef != "" {
			s.release(context.Background(), uiprotocol.SessionReleaseArgs{SnapshotRef: createdSnapshotRef})
		}
		return nil, mapError(ctx, err, "请求已取消。"), base.ID()
	}
	if len(raw) > 1<<20 {
		return nil, problem(uiprotocol.CodeBudgetExceeded, "结果超过 1MiB 输出预算。", false), base.ID()
	}
	return raw, nil, base.ID()
}

// decodeBase 只读取公共字段，用于在完整解码前识别版本与 request_id。
func decodeBase(raw json.RawMessage) (baseArgsView, *uiprotocol.Problem) {
	var view baseArgsView
	// 这里只窥取公共字段，完整字段校验交给各函数的严格解码。
	dec := json.NewDecoder(bytes.NewReader(raw))
	if err := dec.Decode(&view); err != nil {
		return view, problem(uiprotocol.CodeInvalidArgument, "func_args 不是合法的 JSON 对象。", false)
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return view, problem(uiprotocol.CodeInvalidArgument, "func_args 之后还有多余内容。", false)
	}
	if view.RequestID == "" || len(view.RequestID) > 64 {
		return view, problem(uiprotocol.CodeInvalidArgument, "request_id 必须为 1 到 64 字节的字符串。", false)
	}
	return view, nil
}

type baseArgsView struct {
	APIVersion string `json:"api_version"`
	RequestID  string `json:"request_id"`
}

func (b baseArgsView) Version() string { return b.APIVersion }
func (b baseArgsView) ID() string      { return b.RequestID }

func decodeArgs(raw json.RawMessage, dst any) *uiprotocol.Problem {
	if err := uiprotocol.DecodeStrict(raw, dst); err != nil {
		return problem(uiprotocol.CodeInvalidArgument, "func_args 与该函数的入参合同不符。", false)
	}
	return nil
}

func withBase[T any](value T, base baseArgsView, instanceID string) any {
	return envelope[T]{
		Base: uiprotocol.Base{
			APIVersion: uiprotocol.APIVersion,
			RequestID:  base.ID(),
			InstanceID: instanceID,
		},
		Value: value,
	}
}

// envelope 把公共字段与函数输出合并成同一个 JSON 对象。
type envelope[T any] struct {
	uiprotocol.Base
	Value T
}

func (e envelope[T]) MarshalJSON() ([]byte, error) {
	raw, err := json.Marshal(e.Value)
	if err != nil {
		return nil, err
	}
	fields := map[string]json.RawMessage{}
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	// 输出结构自带的同名字段必须以外层公共字段为准，避免重复键。
	for _, key := range []string{"api_version", "request_id", "instance_id"} {
		delete(fields, key)
	}
	head, err := json.Marshal(e.Base)
	if err != nil {
		return nil, err
	}
	if len(fields) == 0 {
		return head, nil
	}
	inner, err := json.Marshal(fields)
	if err != nil {
		return nil, err
	}
	merged := make([]byte, 0, len(head)+len(inner))
	merged = append(merged, head[:len(head)-1]...)
	merged = append(merged, ',')
	merged = append(merged, inner[1:]...)
	return merged, nil
}

func (s *Service) capabilities(web bool) uiprotocol.CapabilitiesOut {
	semantic := s.semantic.Capabilities()
	knowledge := s.knowledge.Capabilities()
	tasks := s.taskCapabilities()
	wsIdentity := s.workspaceIdentity()
	unavailable := make([]uiprotocol.UnavailableCapability, 0)
	addUnavailable := func(names []string, reason string) {
		for _, name := range names {
			unavailable = append(unavailable, uiprotocol.UnavailableCapability{FuncName: name, Reason: reason})
		}
	}
	if !semantic.ModelConfigured {
		addUnavailable([]string{uiprotocol.FuncDiagnosisPrepare, uiprotocol.FuncDiagnosisSubmit}, "未配置模型。")
	}
	if !knowledge.Configured {
		addUnavailable([]string{uiprotocol.FuncKnowledgeSearch, uiprotocol.FuncKnowledgeFetch}, "未配置知识检索。")
	}
	if !tasks.ExecutionAvailable {
		addUnavailable(uiprotocol.TaskFunctions, tasks.Reason)
		addUnavailable([]string{uiprotocol.FuncGoalsStart}, tasks.Reason)
		addUnavailable(uiprotocol.TaskBudgetRuntimeFunctions, tasks.Reason)
		addUnavailable(uiprotocol.TaskSteerFunctions, tasks.Reason)
		addUnavailable(uiprotocol.TaskDeliveryFunctions, tasks.Reason)
		addUnavailable([]string{uiprotocol.FuncTasksCandidateDelivery, uiprotocol.FuncTasksCandidateExport}, tasks.Reason)
	}
	functions := uiprotocol.SupportedFunctions
	hideSuiteBilling := s.cfg.SuiteBilling == nil || wsIdentity.ReadOnly || len(s.cfg.AllowFiles) > 0
	_, simulationReady := s.professionModel()
	hideManagers := !web || len(s.cfg.AllowFiles) != 0
	hideBoardActivity := len(s.cfg.AllowFiles) != 0 || wsIdentity.ReadOnly
	hideOptimization := !web || wsIdentity.ReadOnly || len(s.cfg.AllowFiles) != 0 || s.tasks == nil || s.tasks.cfg.Runtime == nil
	hideCandidateExport := web
	if !web || hideCandidateExport || hideSuiteBilling || hideManagers || hideOptimization || hideBoardActivity {
		functions = slices.DeleteFunc(slices.Clone(functions), func(name string) bool {
			return name == uiprotocol.FuncDataDisplayRead && !web ||
				name == uiprotocol.FuncManagersRead && hideManagers ||
				(name == uiprotocol.FuncBSPImportRead || name == uiprotocol.FuncBSPImportApply) && (hideManagers || wsIdentity.ReadOnly) ||
				(name == uiprotocol.FuncCodingPRRead || name == uiprotocol.FuncCodingPRApply) && (hideManagers || wsIdentity.ReadOnly) ||
				name == uiprotocol.FuncPresalesSimulate && (hideManagers || wsIdentity.ReadOnly || !simulationReady) ||
				(name == uiprotocol.FuncProfessionsRead || name == uiprotocol.FuncProfessionsApply) && (hideManagers || wsIdentity.ReadOnly) ||
				name == uiprotocol.FuncTasksCandidateExport && hideCandidateExport ||
				name == uiprotocol.FuncBoardActivity && hideBoardActivity ||
				name == uiprotocol.FuncSuiteBillingGet && hideSuiteBilling ||
				(name == uiprotocol.FuncGovernanceOpportunities || name == uiprotocol.FuncGovernanceSelect) && hideOptimization
		})
	}
	interactionCaps := s.interactionCapabilities()
	presalesCaps := s.presalesCapabilities()
	return uiprotocol.CapabilitiesOut{
		WorkspaceLabel: wsIdentity.Label, Workspace: &wsIdentity, Resources: uiprotocol.SupportedResources,
		Functions: functions, InitialSourceRefs: s.initialSourceRefs(),
		Unavailable: unavailable, Semantic: semantic, Knowledge: knowledge, Tasks: tasks, Chat: s.chatCapabilities(), Board: s.boardCapabilities(),
		BSPWorkbenches: bspWorkbenches(!hideManagers && !wsIdentity.ReadOnly),
		Interaction:    &interactionCaps,
		Presales:       &presalesCaps,
		Notes:          []string{"source_ref 与 snapshot_ref 只在本实例内有效，显示路径不能用于打开。"},
	}
}
