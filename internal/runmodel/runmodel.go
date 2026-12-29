// Package runmodel 定义 TEDA 委托现成 L2（Codex、Pi、mcode）执行编码任务时的纯值类型与统一接口。
//
// 本包只描述数据形状与边界契约：不含执行、存储、协议适配或空实现，不导入 backend 与 UI 包，
// 也不作为网络 DTO 输出。taskruntime 负责持久化与任务状态推进，execution 实现 Executor，
// verification 实现 Verifier。
package runmodel

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"teda/internal/goalcheck"
	"teda/internal/resource"
)

// ErrInvalid 表示值未通过边界校验。
var ErrInvalid = errors.New("runmodel: invalid value")

// TaskID 标识一个用户任务。重试保留 TaskID 并创建新的 RunID。
type TaskID string

// RunID 标识任务的一次执行尝试。
type RunID string

// CommandID 标识一次用户副作用（提交、重试、取消、暂停、继续、授权回复）。授权与 CommandID 固定关联，
// 同一 CommandID 与相同参数只产生一个结果，不得跨 run 复用。
type CommandID string

// ArtifactID 标识按内容摘要固定的产物（基线、候选、报告）。
type ArtifactID string

// GoalMode 表示目标由谁推进。
type GoalMode string

const (
	// GoalHost 表示 TEDA 记录明确目标并做有界 ACP 委托，不要求 Agent 支持持续原生 Goal。
	GoalHost GoalMode = "host"
	// GoalNativeRequired 表示派发前必须协商并通过档位生命周期验收，缺任一步即拒绝。
	GoalNativeRequired GoalMode = "native_required"
)

// Known 报告值是否属于封闭集合。
func (m GoalMode) Known() bool { return oneOf(m, GoalHost, GoalNativeRequired) }

// TaskSpec 是用户提交并经后台校验的任务定义。修订产生新版本，不静默修改已派发的运行。
type TaskSpec struct {
	Goal     string
	GoalMode GoalMode
	// Deadline 为可选的显式任务期限；0 表示不设整项任务默认时限，负数非法。
	Deadline time.Duration
	// GoalID 是可选的目标归属标识：同一目标下的多个 Task 共享它，供任务级累计汇总。
	// 为空时运行时以 TaskID 作为该任务自身的目标标识，不推断文本相同即同一目标。
	GoalID       string
	Runtime      RuntimeProfile
	Workspace    WorkspaceGrant
	Verification VerifierProfile
	// CodingSOP 为可选 opt-in 配置：非 nil 且 Enabled 为 true 时，由 taskruntime 通过 codingsop DAG
	// 驱动真实 L2 执行与行为/范围/规范三项独立验收；为空或未启用时保持原有路径不变。
	CodingSOP *CodingSOPSpec `json:"coding_sop,omitempty"`
	// Budget 为可选的任务级 opt-in 参考费用与时间提醒策略；为 nil 或 Enabled 为 false 时不施加额外限制。
	Budget *BudgetPolicy `json:"budget,omitempty"`
	// SteerAcceptance 记录长任务补充要求绑定的声明式验收断言与待核验状态；无补充需求时为 nil。
	SteerAcceptance *SteerAcceptanceSpec `json:"steer_acceptance,omitempty"`
}

// CodingSOPSpec 是编码套件 DAG 模式的显式 opt-in 配置，由后台从目标与受信登记构造。
type PlanningAnswerRef struct {
	QuestionID       string `json:"question_id"`
	QuestionRevision uint64 `json:"question_revision"`
	PlanDigest       string `json:"plan_digest"`
}

type CodingSOPSpec struct {
	PlanningAnswer       PlanningAnswerRef `json:"planning_answer,omitzero"`
	EvidencePolicyDigest string            `json:"evidence_policy_digest,omitempty"`

	Enabled      bool                   `json:"enabled"`
	InvocationID string                 `json:"invocation_id,omitempty"`
	SuiteTarget  resource.SuiteTarget   `json:"suite_target,omitzero"`
	ReleaseRef   string                 `json:"release_ref,omitempty"`
	GoalID       string                 `json:"goal_id,omitempty"`
	GoalRevision string                 `json:"goal_revision,omitempty"`
	Title        string                 `json:"title,omitempty"`
	Exclusions   []string               `json:"exclusions,omitempty"`
	AllowedPaths []string               `json:"allowed_paths,omitempty"`
	AnswerRefs   []string               `json:"answer_refs,omitempty"`
	Rules        []CodingRule           `json:"rules,omitempty"`
	PlanJSON     string                 `json:"plan_json,omitempty"`
	Approval     *CodingApprovalBinding `json:"approval,omitempty"`
	ReviewedPlan *ReviewedCodingPlan    `json:"reviewed_plan,omitempty"`
}

// CodingRule 是获准的工程规则/约束条目，用于规则快照与规范复核。
type CodingRule struct {
	ID     string `json:"id"`
	Source string `json:"source,omitempty"`
	Text   string `json:"text"`
}

// CodingApprovalBinding 是可选的外部预确认绑定；不提供时由运行时经 Permission 通道请求人工确认。
// 若提供，运行时必须核对其与当前运行、目标修订、授权代次、基线、计划、验收器及有效期的绑定，失配或过期一律拒绝。
type CodingApprovalBinding struct {
	GrantID        string    `json:"grant_id,omitempty"`
	RunID          RunID     `json:"run_id,omitempty"`
	GoalRevision   string    `json:"goal_revision,omitempty"`
	GrantEpoch     uint64    `json:"grant_epoch,omitempty"`
	WorkspaceRef   string    `json:"workspace_ref,omitempty"`
	BaselineDigest string    `json:"baseline_digest,omitempty"`
	PlanDigest     string    `json:"plan_digest,omitempty"`
	VerifierDigest string    `json:"verifier_digest,omitempty"`
	AllowedPaths   []string  `json:"allowed_paths,omitempty"`
	Approver       string    `json:"approver"`
	Approved       bool      `json:"approved"`
	Reason         string    `json:"reason,omitempty"`
	IssuedAt       time.Time `json:"issued_at,omitempty"`
	ExpiresAt      time.Time `json:"expires_at,omitempty"`
}

// WorkspaceGrant 是固定的工作目录授权。挂载范围与模型发送范围分别核验。
//
// 语义随所在位置变化：在已批准的 TaskSpec（用户提交、Task 记录）里，Root 是用户获准的 source root，
// ReadOnly 是获准的只读参考目录；在 Preparer.Prepare 产出的 RunSpec.Spec 里，Root 才是任务私有的
// 执行副本，映射为容器内 /workspace，ReadOnly 是其私有只读副本。准备时必须复制并重写 RunSpec 的副本，
// 不得原地修改 Task 记录保存的原 TaskSpec。
type WorkspaceGrant struct {
	Root     string
	ReadOnly []string
}

// RuntimeProfile 是受信运行档位：由后台登记，HTTP 只能按 Ref 选择，调用方不能提供镜像、argv 或环境变量。
// CredentialEnvNames 只列凭据环境变量名；凭据值由宿主注入，不得出现在本类型、事件或补丁中。
type RuntimeProfile struct {
	Ref                string
	Digest             string // 镜像、CLI 与适配器版本、固定 argv 的摘要，写入运行证据
	Image              string
	Argv               []string
	Model              string
	CredentialEnvNames []string
	Network            bool // 仅表示显式授权容器接入 Docker bridge；不代表已有域名级出站限制，不得据此声称只允许模型域名
}

// VerifierProfile 是固定的独立验收档位，在干净目录或受限验证容器中执行，不信任 L2 自报结果。
//
// 兼容新增字段：Image 为空时默认使用同 TaskSpec 的 Runtime.Image；ReadRoot 是受信独立测试树
// （宿主目录，验收时只读挂载为 /checks），不得采用 L2 修改后的测试；AllowedPaths 是相对候选根、
// 允许相对基线发生变化的路径集合，为空表示任何改动都越界；Checks 为空时只运行一次 Argv，
// 否则每个 Check 依次以 Argv+Args 运行并要求全部通过；Timeout 小于等于 0 时由实现取默认值。
// Digest 由 verification.ProfileDigest 计算，后端登记档位时填写并原样写入验证结果。
type VerifierProfile struct {
	Ref          string
	Digest       string
	Argv         []string
	Image        string
	ReadRoot     string
	AllowedPaths []string
	Checks       []VerifierCheck
	Timeout      time.Duration
	// ExitOnly 为 true 时每项检查只以 exit 0 判定，适用于 go test 等自身用退出码表达结论的固定命令。
	// 此时 argv 必须运行 /checks 下的受信测试而不是候选内的测试，否则 L2 改写候选内测试即可通过。
	// 默认 false：stdout 必须恰有一行 JSON 对象且 "ok" 为布尔 true，exit 0 本身不构成通过。
	ExitOnly bool
	// ManagedAssertions 仅由后台/宿主持有，且只在系统自动生成的登记上为真：表示本档位的断言可由
	// 本目标当次明确确认的断言替代。用户侧不得提交该标记，L2 与模型不可见。
	ManagedAssertions bool `json:"managed_assertions,omitempty"`
	// GoalAssertions 是本目标当次明确确认的非空断言条件，仅由后台登记；不影响既有 ProfileDigest。
	GoalAssertions []goalcheck.Assertion `json:"goal_assertions,omitempty"`
	// RegisteredDigest 是原登记摘要；目标断言运行沿用该摘要绑定，避免重算档位摘要改变既有验收结论。
	RegisteredDigest string `json:"registered_digest,omitempty"`
}

// VerifierCheck 是固定验收档位中的一项检查，Args 追加在 VerifierProfile.Argv 之后。
type VerifierCheck struct {
	Name string
	Args []string
}

// RunSpec 是一次运行的完整输入。重试保持 Task，并使用新的 Run、Attempt 与 Command。
type RunSpec struct {
	Task       TaskID
	Run        RunID
	Attempt    int       // 同一 TaskID 下的序号，从 1 开始
	Command    CommandID // 创建本次 run 的用户命令
	GrantEpoch uint64    // 授权代次；取消或变更后递增，旧代次的回复只作证据
	Baseline   ArtifactID
	// Checkpoint 非 ID 空时表示本次 run 从该检查点继续：Preparer 必须按自己登记的产物元数据恢复
	// 原基线与检查点工作副本，而不是信任任何路径。Baseline 仍是原工程固定副本的 ID。
	Checkpoint Checkpoint
	Spec       TaskSpec
}

// Checkpoint 是暂停时冻结的部分工作，绑定同一 Task 的可信内容摘要。ID 由产物存储按内容生成；
// 内核只持久化并回传该值，HTTP 调用方不能提供路径或改写摘要。
type Checkpoint struct {
	ID         ArtifactID `json:"id"`
	Task       TaskID     `json:"task"`
	Run        RunID      `json:"run"`
	Baseline   ArtifactID `json:"baseline"`
	TreeDigest string     `json:"tree_digest"`
}

// Checkpointer 是 Verifier 的可选扩展：在写入者停止并确认后，把当前工作副本冻结为检查点。
// 未实现时内核返回 ErrUnavailable，不伪装暂停。
type Checkpointer interface {
	Checkpoint(ctx context.Context, spec RunSpec) (Checkpoint, error)
}

// Validate 在执行边界校验 RunSpec。它不替代 backend 对登记范围的校验。
func (s RunSpec) Validate() error {
	switch {
	case s.Task == "" || s.Run == "" || s.Command == "":
		return fmt.Errorf("%w: task, run and command must be set", ErrInvalid)
	case s.Attempt < 1:
		return fmt.Errorf("%w: attempt %d must start at 1", ErrInvalid, s.Attempt)
	case s.Baseline == "":
		return fmt.Errorf("%w: baseline must be set", ErrInvalid)
	}
	return s.Spec.Validate()
}

// Validate 校验任务定义。
func (t TaskSpec) Validate() error {
	switch {
	case strings.TrimSpace(t.Goal) == "":
		return fmt.Errorf("%w: goal must be set", ErrInvalid)
	case t.GoalID != "" && (strings.TrimSpace(t.GoalID) != t.GoalID || !validUsageLabel(t.GoalID, 128)):
		return fmt.Errorf("%w: goal id is invalid", ErrInvalid)
	case !t.GoalMode.Known():
		return fmt.Errorf("%w: unknown goal mode %q", ErrInvalid, t.GoalMode)
	case t.Deadline < 0:
		return fmt.Errorf("%w: deadline must not be negative", ErrInvalid)
	case !filepath.IsAbs(t.Workspace.Root):
		return fmt.Errorf("%w: workspace root must be absolute", ErrInvalid)
	case t.Verification.ReadRoot != "" && !filepath.IsAbs(t.Verification.ReadRoot):
		return fmt.Errorf("%w: verifier read root must be absolute", ErrInvalid)
	case t.Runtime.Image == "":
		return fmt.Errorf("%w: runtime profile must fix image and argv", ErrInvalid)
	case len(t.Runtime.Argv) == 0:
		return fmt.Errorf("%w: runtime profile must fix image and argv", ErrInvalid)
	case len(t.Verification.Argv) == 0:
		return fmt.Errorf("%w: verifier profile must fix argv", ErrInvalid)
	}
	for _, p := range t.Verification.AllowedPaths {
		if !isCleanRelPath(p) {
			return fmt.Errorf("%w: allowed path %q must be a clean relative path", ErrInvalid, p)
		}
	}
	for _, c := range t.Verification.Checks {
		if strings.TrimSpace(c.Name) == "" {
			return fmt.Errorf("%w: verifier check name must be set", ErrInvalid)
		}
	}
	for _, name := range t.Runtime.CredentialEnvNames {
		if name == "" || strings.ContainsAny(name, "= \t\r\n") {
			return fmt.Errorf("%w: credential entry %q must be an env name only", ErrInvalid, name)
		}
	}
	if t.CodingSOP != nil && t.CodingSOP.Enabled {
		if err := validateCodingSOPSpec(t.CodingSOP, t.Verification); err != nil {
			return err
		}
	}
	if t.Budget != nil {
		if err := t.Budget.Validate(); err != nil {
			return err
		}
	}
	if err := ValidateSteerAcceptanceSpec(t.SteerAcceptance); err != nil {
		return err
	}
	return nil
}

func isCleanRelPath(p string) bool {
	return p != "" && !filepath.IsAbs(p) && p == filepath.ToSlash(filepath.Clean(p)) && p != "." && p != ".." && !strings.HasPrefix(p, "../") && !strings.ContainsRune(p, '\\')
}

func pathWithinAllowed(p string, allowed []string) bool {
	for _, a := range allowed {
		if p == a || strings.HasPrefix(p, strings.TrimSuffix(a, "/")+"/") {
			return true
		}
	}
	return false
}

func validateCodingSOPSpec(sop *CodingSOPSpec, ver VerifierProfile) error {
	if strings.TrimSpace(ver.Ref) == "" || strings.TrimSpace(ver.Digest) == "" {
		return fmt.Errorf("%w: coding_sop requires verifier ref and digest", ErrInvalid)
	}
	effective := sop.AllowedPaths
	if len(effective) == 0 {
		effective = ver.AllowedPaths
	}
	if len(effective) == 0 {
		return fmt.Errorf("%w: coding_sop requires non-empty allowed_paths", ErrInvalid)
	}
	for _, p := range sop.AllowedPaths {
		if !isCleanRelPath(p) {
			return fmt.Errorf("%w: coding_sop allowed path %q must be a clean relative path", ErrInvalid, p)
		}
		if len(ver.AllowedPaths) > 0 && !pathWithinAllowed(p, ver.AllowedPaths) {
			return fmt.Errorf("%w: coding_sop allowed path %q exceeds verifier allowed_paths", ErrInvalid, p)
		}
	}
	if sop.Approval != nil {
		for _, p := range sop.Approval.AllowedPaths {
			if !isCleanRelPath(p) {
				return fmt.Errorf("%w: coding_sop approval allowed path %q must be a clean relative path", ErrInvalid, p)
			}
		}
	}
	return nil
}

// RunIdentity 是停止与对账所需的运行身份。Container 是启动前持久化的可预测容器名；
// Session 是 ACP 会话标识，仅作证据。
type RunIdentity struct {
	Task       TaskID
	Run        RunID
	GrantEpoch uint64
	Container  string
	Dispatch   DispatchID `json:",omitempty"`
	Session    string
}

// EventKind 是进度事件的封闭集合。原生子 Agent 只以 EventNativeSubagent 观察事件出现，
// TEDA 不为其建 Task，也不推断其数量与状态。
type EventKind string

const (
	EventRunStarted      EventKind = "run_started"
	EventRunEnded        EventKind = "run_ended"
	EventCommandStarted  EventKind = "command_started"
	EventCommandFinished EventKind = "command_finished"
	EventAssistantText   EventKind = "assistant_text"
	EventNativeSubagent  EventKind = "native_subagent"
	// EventUsage 携带一次运行的用量证据，只进入核算记录，不进入事件文本。
	EventUsage EventKind = "usage"
)

// Known 报告值是否属于封闭集合。
func (k EventKind) Known() bool {
	return oneOf(k, EventRunStarted, EventRunEnded, EventCommandStarted, EventCommandFinished, EventAssistantText, EventNativeSubagent, EventUsage)
}

// ProgressEvent 是一条已限额、已脱敏的观察记录。序号与持久化由 taskruntime 负责，Text 不得含凭据。
// 任何事件都不能把任务推进为 succeeded，verified 只来自 VerificationResult。
// Usage 仅在 Kind 为 EventUsage 时有效，由 taskruntime 写入用量核算记录。
// Subagent 仅在 Kind 为 EventNativeSubagent 且对应结构化子运行状态变更时有效，
// 必须严格绑定当前任务、父运行、授权代次、启动身份与受控会话。
type ProgressEvent struct {
	Run      RunID
	Kind     EventKind
	Command  CommandID // 仅在事件归属某次授权命令时有效
	Tool     *ToolReceipt
	Dispatch *DispatchReceipt
	ExitCode int // 仅 EventCommandFinished 有效
	Text     string
	At       time.Time
	Usage    *UsageEvidence
	Subagent *SubagentState
}

// PermissionRequest 是 L2 在固定授权之外发起的权限请求，绑定 run、授权代次与 CommandID。
type PermissionRequest struct {
	Run        RunID
	GrantEpoch uint64
	Command    CommandID
	Tool       *ToolReceipt `json:",omitempty"`
	Argv       []string     // 请求执行的确切 argv
	Purpose    string
}

// PermissionDecision 是对请求的回复。允许不能扩大固定挂载、网络或宿主能力范围。
type PermissionDecision struct {
	Run        RunID
	GrantEpoch uint64
	Command    CommandID
	Allow      bool
}

// Matches 报告决定是否严格对应请求。Executor 必须拒绝不匹配的决定，旧代次回复只能作为证据。
func (d PermissionDecision) Matches(r PermissionRequest) bool {
	return d.Run == r.Run && d.GrantEpoch == r.GrantEpoch && d.Command == r.Command
}

// Candidate 是写入者停止后冻结的候选摘要，相对 Baseline 生成补丁。停止确认前不得冻结最终候选。
type Candidate struct {
	ID             ArtifactID
	Task           TaskID
	Run            RunID
	Baseline       ArtifactID
	BaselineDigest string
	TreeDigest     string
	PatchDigest    string
}

// BelongsTo 报告候选是否由该 run 相对其基线产生。
func (c Candidate) BelongsTo(s RunSpec) bool {
	return c.Task == s.Task && c.Run == s.Run && c.Baseline == s.Baseline
}

// Verdict 是独立验收的封闭结论。L2 的 exit 0 或 end_turn 不产生 VerdictVerified。
type Verdict string

const (
	VerdictVerified     Verdict = "verified"
	VerdictRejected     Verdict = "rejected"
	VerdictInconclusive Verdict = "inconclusive" // 验收器未能运行或结果不可判定，不得当作通过
)

// Known 报告值是否属于封闭集合。
func (v Verdict) Known() bool { return oneOf(v, VerdictVerified, VerdictRejected, VerdictInconclusive) }

// VerificationResult 绑定确切候选摘要与验收器摘要。候选被篡改后不能沿用通过结论。
type VerificationResult struct {
	Candidate            ArtifactID
	Run                  RunID
	VerifierDigest       string
	Verdict              Verdict
	Report               string // 报告产物引用
	ReportDigest         string `json:",omitempty"` // 独立验收器落盘时计算的报告内容摘要
	Reason               string // 失败或不可判定的依据
	RequiredCheckSkipped bool   // 宿主报告至少一项已登记的必检项没有产生检查结果
}

// BelongsTo 报告结果是否针对该候选。
func (v VerificationResult) BelongsTo(c Candidate) bool {
	return v.Candidate == c.ID && v.Run == c.Run
}

// ExecutionStatus 是执行结果的封闭状态。StatusClaimedComplete 只表示 L2 以 exit 0 或 end_turn
// 自报完成，不是验收通过。
type ExecutionStatus string

const (
	StatusClaimedComplete ExecutionStatus = "claimed_complete"
	StatusFailed          ExecutionStatus = "failed"
	StatusStopped         ExecutionStatus = "stopped"
)

// Known 报告值是否属于封闭集合。
func (s ExecutionStatus) Known() bool {
	return oneOf(s, StatusClaimedComplete, StatusFailed, StatusStopped)
}

// ExecutionOutcome 是一次 Execute 的结论。它刻意不含验证字段，任务是否 succeeded 只由 VerificationResult 决定。
// Subagents 携带本次运行已证实归属的原生子运行在取消与容器回收核对后的结构化状态快照。
type ExecutionOutcome struct {
	Identity  RunIdentity
	Status    ExecutionStatus
	ExitCode  int
	EndReason string // "end_turn"、"exit"、"stop"、"error" 等回合证据
	Detail    string
	Subagents []SubagentState
}

// StopReceipt 是停止回执。Stopped 为 true 才表示进程树与容器已确认结束；否则任务保持 reconciling，不得重试。
// Subagents 携带与本次运行身份严格匹配的子运行受控取消与回收核对结果。
type StopReceipt struct {
	Identity  RunIdentity
	Stopped   bool
	Reason    string
	At        time.Time
	Subagents []SubagentState
}

// ObservedState 是对账看到的封闭状态。
type ObservedState string

const (
	ObservedRunning    ObservedState = "running"
	ObservedTerminated ObservedState = "terminated"
	ObservedMissing    ObservedState = "missing" // 按容器标记找不到记录
	ObservedUnknown    ObservedState = "unknown" // 无法判定，不得据此重新派发
)

// Known 报告值是否属于封闭集合。
func (o ObservedState) Known() bool {
	return oneOf(o, ObservedRunning, ObservedTerminated, ObservedMissing, ObservedUnknown)
}

// Observation 是 Reconcile 的只读结论，不推进任务状态。
// Subagents 携带结合本次只读对账结论的子运行核对快照（如有）。
type Observation struct {
	Identity  RunIdentity
	Dispatch  *DispatchReceipt
	State     ObservedState
	ExitCode  int
	Detail    string
	At        time.Time
	Subagents []SubagentState
}

// Observer 接收进度与权限请求，由 taskruntime 实现。Emit 返回错误表示观察者拒绝或存储失败，
// Executor 应停止运行。用量证据以 EventUsage 事件提交：执行器只报告已核实的证据，
// 缺数据时提交 UsageTokenUnknown 并说明缺项，不得从模型文本或上下文窗口推断本次消耗。
type Observer interface {
	Emit(ProgressEvent) error
	Permission(ctx context.Context, req PermissionRequest) (PermissionDecision, error)
}

// Executor 按 RunSpec 在受信容器中驱动一个现成 L2。Execute 的 ctx 是后台 run 的寿命 context，
// 不是 HTTP 请求 context：调用方（taskruntime）在取消、关闭或撤权时结束它，实现必须在 ctx 结束时
// 停止本次运行并确认容器与进程树已清理，不得把 ctx 结束当作“调用方离开、运行继续”。
// Execute 返回不代表写入者已确认停止，taskruntime 仍会以 Stop 或 Reconcile 再确认；实现不得返回带验证字段的结论。
type Executor interface {
	Execute(ctx context.Context, spec RunSpec, obs Observer) (ExecutionOutcome, error)
	Stop(ctx context.Context, id RunIdentity) (StopReceipt, error)
	Reconcile(ctx context.Context, id RunIdentity) (Observation, error)
}

// Verifier 固定候选并独立验收。Freeze 只在写入者停止后调用；Check 必须拒绝不属于 spec 的候选。
type Verifier interface {
	Freeze(ctx context.Context, spec RunSpec) (Candidate, error)
	Check(ctx context.Context, spec RunSpec, cand Candidate) (VerificationResult, error)
}

func oneOf[T ~string](v T, allowed ...T) bool {
	for _, a := range allowed {
		if v == a {
			return true
		}
	}
	return false
}
