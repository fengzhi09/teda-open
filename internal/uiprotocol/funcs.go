// Package uiprotocol 只包含 UI 与后台之间的 JSON 数据传输对象、函数名与合同校验。
// 本包不导入任何业务内核，未来的 UI 只需要导入本包与 uiclient。
package uiprotocol

// APIVersion 是 func_args.api_version 当前唯一支持的取值。
const APIVersion = "1"

// 第一批固定函数名。命名保持三段式：资源.动作[.变体]。
const (
	FuncCapabilitiesGet  = "ui.capabilities.get"
	FuncSourcesList      = "ui.sources.list"
	FuncSessionOpen      = "ui.session.open"
	FuncSessionTimeline  = "ui.session.timeline"
	FuncSessionEvidence  = "ui.session.evidence"
	FuncContentView      = "ui.content.view"
	FuncDiagnosisLocal   = "ui.diagnosis.local"
	FuncSessionRelease   = "ui.session.release"
	FuncDiagnosisPrepare = "ui.diagnosis.prepare"
	FuncDiagnosisSubmit  = "ui.diagnosis.submit"
	FuncKnowledgeSearch  = "ui.knowledge.search"
	FuncKnowledgeFetch   = "ui.knowledge.fetch"
	FuncBudgetGet        = "ui.budget.get"
	FuncBudgetSet        = "ui.budget.set"
)

// 资源取值。
const (
	ResourceSession   = "session"
	ResourceFile      = "file"
	ResourceSkill     = "skill"
	ResourceKnowledge = "kg"
)

// 稳定错误码。
const (
	CodeInvalidArgument         = "InvalidArgument"
	CodeUnauthenticated         = "Unauthenticated"
	CodeAccessDenied            = "AccessDenied"
	CodeNotFound                = "NotFound"
	CodeVersionUnsupported      = "VersionUnsupported"
	CodeUnknownFunction         = "UnknownFunction"
	CodeBudgetExceeded          = "BudgetExceeded"
	CodeCursorStale             = "CursorStale"
	CodeSnapshotExpired         = "SnapshotExpired"
	CodeBusy                    = "Busy"
	CodeCanceled                = "Canceled"
	CodeTimeout                 = "Timeout"
	CodeDependencyUnavailable   = "DependencyUnavailable"
	CodeCapabilityUnavailable   = "CapabilityUnavailable"
	CodeEvidenceUnavailable     = "EvidenceUnavailable"
	CodeRateLimited             = "RateLimited"
	CodeSecretDeliveryUncertain = "SecretDeliveryUncertain"
	// CodeDeliveryPending 表示独立副本复测仍在后台执行、结果未知；可按相同命令重查，不会重复执行。
	CodeDeliveryPending = "DeliveryPending"
	CodeSecretRejected  = "SecretRejected"
	CodeInternal        = "Internal"
)

// SupportedResources 是本单元可列举的资源。
var SupportedResources = []string{ResourceSession, ResourceFile, ResourceSkill, ResourceKnowledge}

// SupportedFunctions 是本单元已实现的函数。
var SupportedFunctions = []string{
	FuncL4Overview,
	FuncGoalConversationSend, FuncGoalConversationGet,
	FuncCapabilitiesGet,
	FuncSourcesList,
	FuncSessionOpen,
	FuncSessionTimeline,
	FuncSessionEvidence,
	FuncContentView,
	FuncDiagnosisLocal,
	FuncSessionRelease,
	FuncDiagnosisPrepare, FuncDiagnosisSubmit, FuncKnowledgeSearch, FuncKnowledgeFetch,
	FuncTasksOptions, FuncTasksSubmit, FuncTasksList, FuncTasksGet, FuncTasksEvents,
	FuncTasksRespond, FuncTasksCancel, FuncTasksRetry, FuncTasksUpdate, FuncTasksAppend,
	FuncTasksReconcile, FuncTasksPause, FuncTasksResume, FuncArtifactsGet,
	FuncChatSend, FuncChatGet, FuncChatCancel, FuncChatClose,
	FuncBudgetGet, FuncBudgetSet,
	FuncGovernanceOpportunities,
	FuncGovernanceSelect,
	FuncObservationList,
	FuncDecisionPropose,
	FuncBoardGet, FuncBoardApply, FuncBoardActivity, FuncSuiteBillingGet,
	FuncGoalsStart,
	FuncGoalsRoute,
	FuncGoalsRouteState,
	FuncGoalsPreview, FuncGoalsPlanResume,
	FuncInteractionGet, FuncInteractionGrant, FuncInteractionRevoke,
	FuncInteractionPropose, FuncInteractionApprove, FuncInteractionReject,
	FuncInteractionStop, FuncInteractionReconcile, FuncInteractionEvidence,
	FuncPresalesStatus, FuncPresalesCurrent, FuncPresalesReplyRead, FuncPresalesStartRead, FuncPresalesQuote, FuncInteractiveResource, FuncPresalesPreflight,
	FuncBSPImportRead, FuncBSPImportApply,
	FuncDataDisplayRead, FuncManagersRead, FuncCodingPRRead, FuncCodingPRApply, FuncProfessionsRead, FuncProfessionsApply, FuncPresalesSimulate,
	FuncPresalesPublish, FuncPresalesRevoke, FuncPresalesSelect,
	FuncTaskBudgetPrefsGet, FuncTaskBudgetPrefsSet,
	FuncTaskBudgetGet, FuncTaskBudgetCheck,
	FuncTaskBudgetPolicy, FuncTaskBudgetResolve,
	FuncTasksSteerPreview, FuncTasksSteerConfirm,
	FuncTasksSteerEdit, FuncTasksSteerCancel, FuncTasksSteerReview,
	FuncTasksDeliveryRetest, FuncTasksDeliveryPreviewList, FuncTasksDeliveryPreviewRead,
	FuncTasksCandidateDelivery,
	FuncTasksCandidateExport,
	FuncCollabGet, FuncCollabLocalView, FuncCollabMeet,
	FuncCollabReview,
	FuncCollabDispatch,
}

// TaskFunctions 是 L2 任务与产物函数；后台没有任务运行时也接受调用并明确返回不可用。
var TaskFunctions = []string{
	FuncTasksOptions, FuncTasksSubmit, FuncTasksList, FuncTasksGet, FuncTasksEvents,
	FuncTasksRespond, FuncTasksCancel, FuncTasksRetry, FuncTasksUpdate, FuncTasksAppend,
	FuncTasksReconcile, FuncTasksPause, FuncTasksResume, FuncArtifactsGet,
}

// UnavailableFunctions 是已登记但本单元明确不提供能力的函数。
var UnavailableFunctions = []string{}

// IsTaskFunction 报告函数名是否属于任务与产物函数。
func IsTaskFunction(name string) bool {
	for _, item := range TaskFunctions {
		if item == name {
			return true
		}
	}
	return false
}

// 任务命令冲突类错误码。
const (
	CodeConflict         = "Conflict"
	CodeRevisionMismatch = "RevisionMismatch"
	CodeInvalidState     = "InvalidState"
	// CodeBackendChanged 表示请求来自已重启或已换实例的旧界面，未执行任何副作用。
	CodeBackendChanged = "BackendChanged"
	// CodeRegistrationChanged 表示任务固定的档位、工程或验收登记与当前后台不一致。
	CodeRegistrationChanged = "RegistrationChanged"
)
