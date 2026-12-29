package uiprotocol

// FuncCollabDispatch 是 T304 真实原生 CLI 的派发预览：后台核对宿主授权与原任务来源后，只用业务状态里的事实
// 构造宿主固定能力的受控合成输入并返回摘要。预览不执行、不写账本；实际启动与对账须持绑定该预览的有效宿主批准，
// 只在本机执行并以回执作答，回执不是独立验收。
const FuncCollabDispatch = "ui.collab.dispatch"

// 本预览唯一支持的宿主固定能力及其修订，以及受控合成输入的字节格式标记；请求不能选择或指定任何一项。
const (
	CollabDispatchCapability         = "synthetic-build"
	CollabDispatchCapabilityRevision = 1
	CollabDispatchInputKind          = "teda.collab.dispatch.synthetic-input.v1"
)

// 动作严格封闭为三个取值：preview 只预览（零值亦按预览），start 实际启动，reconcile 对账。
const (
	CollabDispatchActionPreview   = "preview"
	CollabDispatchActionStart     = "start"
	CollabDispatchActionReconcile = "reconcile"
)

// 派发所需的宿主批准：required 恒为 true，bound_to 恒为 preview，即批准必须绑定本预览的输入摘要，
// 换任何事实即失效。status 只有两种取值：预览恒为 missing；start 或 reconcile 核对批准并执行成功后为 approved。
const (
	CollabDispatchApprovalBoundTo  = "preview"
	CollabDispatchApprovalMissing  = "missing"
	CollabDispatchApprovalApproved = "approved"
)

// CollabDispatchArgs 是 ui.collab.dispatch 的入参，严格封闭为三项：必填的任务标识、动作与宿主批准令牌；
// 没有能力、修订、运行、空间、代次或摘要字段。预览不带令牌；令牌只随 start 或 reconcile 传入，
// 由 CLI 从标准输入读取，不进参数、输出或日志。
type CollabDispatchArgs struct {
	baseArgs
	TaskID        string `json:"task_id"`
	Action        string `json:"action"`
	ApprovalProof string `json:"approval_proof,omitempty"`
}

// CollabDispatchFacts 是后台核对过、用来构造受控合成输入的全部事实：宿主配置中可见的绑定（工作空间、协作空间、
// 登记工程、主机、现任代次），以及业务状态中的原任务、目标、原运行和宿主固定能力。只含标识、修订与代次，
// 不含任务、目标或工程的任何内容；字段顺序固定，同一组事实必得同一摘要。
type CollabDispatchFacts struct {
	WorkspaceID        string `json:"workspace_id"`
	SpaceID            string `json:"space_id"`
	ProjectRef         string `json:"project_ref"`
	HostID             string `json:"host_id"`
	Generation         uint64 `json:"generation"`
	TaskID             string `json:"task_id"`
	TaskRevision       uint64 `json:"task_revision"`
	GoalID             string `json:"goal_id"`
	GoalRevision       uint64 `json:"goal_revision"`
	SpecRevision       uint64 `json:"spec_revision"`
	RunID              string `json:"run_id"`
	GrantEpoch         uint64 `json:"grant_epoch"`
	Capability         string `json:"capability"`
	CapabilityRevision uint64 `json:"capability_revision"`
}

// CollabDispatchInputOut 是受控合成输入的摘要：字节格式标记、SHA-256 内容摘要与字节数；输入字节与任务内容都不输出。
type CollabDispatchInputOut struct {
	Kind   string `json:"kind"`
	Digest string `json:"digest"`
	Bytes  int    `json:"bytes"`
}

// CollabDispatchApprovalOut 是实际启动所需的宿主批准：required 恒为 true，bound_to 恒为 preview，
// 即批准必须绑定本预览的输入摘要，换任何事实即失效。
type CollabDispatchApprovalOut struct {
	Required bool   `json:"required"`
	BoundTo  string `json:"bound_to"`
	Status   string `json:"status"`
}

// CollabDispatchArtifactOut 是回执所指产物的 SHA-256 摘要与字节数；产物内容不输出。
type CollabDispatchArtifactOut struct {
	Digest string `json:"digest"`
	Size   int64  `json:"size"`
}

// CollabDispatchReceiptOut 是 start 或 reconcile 成功后的派发回执，字段取自本机执行回执：独立于任务的
// dispatch_id、产物的摘要与字节数、execution_count 与时刻。回执只是本机派发的执行记录，不是对任务或目标的独立验收。
type CollabDispatchReceiptOut struct {
	DispatchID     string                    `json:"dispatch_id"`
	Artifact       CollabDispatchArtifactOut `json:"artifact"`
	ExecutionCount int                       `json:"execution_count"`
	At             string                    `json:"at"`
}

// CollabDispatchOut 是 ui.collab.dispatch 的输出。事实原样展开在顶层；expires_at 是宿主配置中现任代次的到期时间，
// 不参与合成输入。executable 恒为 false：输出本身从不构成执行许可，执行只发生在带有效宿主批准的 start 或
// reconcile 动作内。预览的 approval.status 为 missing 且没有 receipt；start 或 reconcile 核对批准并执行成功后
// approval.status 为 approved 并带 receipt。
type CollabDispatchOut struct {
	Base
	CollabDispatchFacts
	ExpiresAt  string                    `json:"expires_at"`
	Input      CollabDispatchInputOut    `json:"input"`
	Approval   CollabDispatchApprovalOut `json:"approval"`
	Executable bool                      `json:"executable"`
	Receipt    *CollabDispatchReceiptOut `json:"receipt,omitempty"`
}
