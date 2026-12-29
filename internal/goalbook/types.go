// Package goalbook 提供议题（Topic）、目标（Goal）、单一当前待答问题（ask_user 五类输入）、
// 交付物版本与来源、评分、L2 任务关联及独立人工审批的可复用本地领域存储。
package goalbook

import (
	"context"
	"errors"
	"time"

	"teda/internal/goalcheck"
	"teda/internal/resource"
)

// SchemaVersion 是本地状态文件版本；版本不符一律拒绝加载，不静默清空。
const SchemaVersion = 1

var (
	ErrInvalidInput            = errors.New("goalbook: invalid input")
	ErrNotFound                = errors.New("goalbook: not found")
	ErrConflict                = errors.New("goalbook: revision conflict")
	ErrIdempotencyMismatch     = errors.New("goalbook: command id reused with different payload")
	ErrQuestionPending         = errors.New("goalbook: goal already has a pending question")
	ErrAlreadyAnswered         = errors.New("goalbook: question already resolved")
	ErrQuestionExpired         = errors.New("goalbook: question expired")
	ErrStaleQuestion           = errors.New("goalbook: question bound to stale revision")
	ErrCrossGoal               = errors.New("goalbook: question does not belong to target goal")
	ErrGoalPaused              = errors.New("goalbook: goal is paused")
	ErrGoalTrashed             = errors.New("goalbook: goal is in trash")
	ErrGoalBusy                = errors.New("goalbook: goal has unresolved work")
	ErrGoalCanceled            = errors.New("goalbook: goal is canceled")
	ErrUntrustedSecret         = errors.New("goalbook: secret input requires trusted host caller")
	ErrUnknownSecretSink       = errors.New("goalbook: secret sink is not registered")
	ErrSecretUnavailable       = errors.New("goalbook: secret sink unavailable")
	ErrSecretRejected          = errors.New("goalbook: secret delivery explicitly rejected")
	ErrSecretDeliveryUncertain = errors.New("goalbook: secret delivery outcome uncertain")
	ErrApprovalClosed          = errors.New("goalbook: approval already decided or invalid")
	ErrCorrupt                 = errors.New("goalbook: state file corrupt or incompatible")
	ErrClosed                  = errors.New("goalbook: store is closed")
)

type GoalStatus string

const (
	GoalDraft     GoalStatus = "draft"
	GoalActive    GoalStatus = "active"
	GoalPaused    GoalStatus = "paused"
	GoalCompleted GoalStatus = "completed"
	GoalCanceled  GoalStatus = "canceled"
)

func (s GoalStatus) Known() bool {
	return s == GoalDraft || s == GoalActive || s == GoalPaused || s == GoalCompleted || s == GoalCanceled
}

type QuestionKind string

const (
	QuestionSingle QuestionKind = "single"
	QuestionMulti  QuestionKind = "multi"
	QuestionText   QuestionKind = "text"
	QuestionScore  QuestionKind = "score"
	QuestionSecret QuestionKind = "secret"
)

func (k QuestionKind) Known() bool {
	return k == QuestionSingle || k == QuestionMulti || k == QuestionText || k == QuestionScore || k == QuestionSecret
}

type QuestionStatus string

const (
	QuestionPending    QuestionStatus = "pending"
	QuestionAnswered   QuestionStatus = "answered"
	QuestionCanceled   QuestionStatus = "canceled"
	QuestionExpired    QuestionStatus = "expired"
	QuestionSuperseded QuestionStatus = "superseded"
)

type SecretKind string

const (
	SecretPasswd  SecretKind = "passwd"
	SecretAuthKey SecretKind = "auth-key"
)

// SecretOutcome 是持久化与普通 DTO 可见的脱敏凭据结果，绝不含原值。
type SecretOutcome string

const (
	SecretProvided    SecretOutcome = "provided"
	SecretCanceled    SecretOutcome = "canceled"
	SecretUnavailable SecretOutcome = "unavailable"
	SecretUncertain   SecretOutcome = "uncertain"
)

// SecretDeliveryState 描述一次性凭据的持久化脱敏交付状态，绝不含明文。
type SecretDeliveryState string

const (
	SecretDeliveryPending   SecretDeliveryState = ""
	SecretDeliveryUncertain SecretDeliveryState = "uncertain"
	SecretDeliveryDelivered SecretDeliveryState = "delivered"
)

// SecretDeliveryRecord 在首次向接收管道发送凭据前即持久化落盘，防止进程在交付与记账之间退出后重复派发。
type SecretDeliveryRecord struct {
	State       SecretDeliveryState `json:"state"`
	DeliveryID  string              `json:"delivery_id"`
	AttemptedAt time.Time           `json:"attempted_at"`
	Reason      string              `json:"reason,omitempty"`
}

type RaterKind string

const (
	RaterUser            RaterKind = "user"
	RaterCustomerService RaterKind = "customer_service"
	RaterModel           RaterKind = "model"
	RaterVerifier        RaterKind = "verifier"
)

type DeliveryStatus string

const (
	DeliveryDraft      DeliveryStatus = "draft"
	DeliveryReady      DeliveryStatus = "ready"
	DeliverySuperseded DeliveryStatus = "superseded"
	DeliveryWithdrawn  DeliveryStatus = "withdrawn"
)

const (
	DeliveryAccepted        = "accepted"
	DeliveryReturned        = "returned"
	DeliveryReviewOperation = "review_delivery"
)

// DeliveryCriterionReview 保留用户决定时对该分项的独立证据核验结果。
type DeliveryCriterionReview struct {
	ObservedAt        *time.Time                  `json:"observed_at,omitempty"`
	ExpiresAt         *time.Time                  `json:"expires_at,omitempty"`
	Check             goalcheck.RequiredCheck     `json:"check"`
	Status            string                      `json:"status"`
	Reason            string                      `json:"reason,omitempty"`
	Binding           *goalcheck.CriterionBinding `json:"binding,omitempty"`
	ObservationDigest string                      `json:"observation_digest,omitempty"`
	ObservationRef    string                      `json:"observation_ref,omitempty"`
	ReceiptDigest     string                      `json:"receipt_digest,omitempty"`
}

// DeliveryReview 保留针对一个交付版本的用户决定，以及作决定时核对的验收条件。
type DeliveryReview struct {
	Decision        string    `json:"decision"`
	Reason          string    `json:"reason,omitempty"`
	ReviewDigest    string    `json:"review_digest"`
	Acceptance      []string  `json:"acceptance,omitempty"`
	CheckedCriteria []int     `json:"checked_criteria,omitempty"`
	ReviewedAt      time.Time `json:"reviewed_at"`

	Criteria []DeliveryCriterionReview `json:"criteria,omitempty"`
}

type ApprovalDecision string

const (
	ApprovalPending  ApprovalDecision = "pending"
	ApprovalApproved ApprovalDecision = "approved"
	ApprovalRejected ApprovalDecision = "rejected"
	ApprovalCanceled ApprovalDecision = "canceled"
	ApprovalExpired  ApprovalDecision = "expired"
)

// CommandMeta 是所有写命令共用的幂等键与乐观锁修订字段。
type CommandMeta struct {
	CommandID        string `json:"command_id,omitempty"`
	ExpectedRevision uint64 `json:"expected_revision,omitempty"`
}

type Topic struct {
	ID        string    `json:"id"`
	Revision  uint64    `json:"revision"`
	Title     string    `json:"title"`
	Summary   string    `json:"summary,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// Dimensions 持久保留用户显式确认的目标维度纠正（交付物、意图、阶段与对象）。
type Dimensions struct {
	Deliverable  string `json:"deliverable,omitempty"`
	Intent       string `json:"intent,omitempty"`
	Stage        string `json:"stage,omitempty"`
	DomainObject string `json:"domain_object,omitempty"`
}

func (d Dimensions) IsEmpty() bool {
	return d.Deliverable == "" && d.Intent == "" && d.Stage == "" && d.DomainObject == ""
}

// SuiteBinding 持久保留目标关联套件的标识、修订、摘要、已确认维度纠正与服务端生成的选用依据。
type SuiteBinding struct {
	SuiteID         string      `json:"suite_id"`
	SuiteRevision   string      `json:"suite_revision"`
	Digest          string      `json:"digest,omitempty"`
	Name            string      `json:"name,omitempty"`
	Dimensions      *Dimensions `json:"dimensions,omitempty"`
	SelectionReason string      `json:"selection_reason,omitempty"`
	GoalRevision    uint64      `json:"goal_revision,omitempty"`
}

type ResourceRef struct {
	Kind     string `json:"kind"`
	ID       string `json:"id"`
	Revision string `json:"revision,omitempty"`
	Digest   string `json:"digest,omitempty"`
	Label    string `json:"label,omitempty"`
	Source   string `json:"source,omitempty"`
	Scope    string `json:"scope,omitempty"`
}

type NoteEntry struct {
	Text      string    `json:"text"`
	Author    string    `json:"author,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

// TaskLink 关联外部 L2 task 标识，支持按 task_id 反查所属目标。
type TaskLink struct {
	TaskID        string    `json:"task_id"`
	InvocationID  string    `json:"invocation_id,omitempty"`
	Agent         string    `json:"agent,omitempty"`
	GoalRevision  uint64    `json:"goal_revision"`
	SpecRevision  uint64    `json:"spec_revision,omitempty"`
	SuiteID       string    `json:"suite_id,omitempty"`
	SuiteRevision string    `json:"suite_revision,omitempty"`
	LinkedAt      time.Time `json:"linked_at"`
}

type RunRecord struct {
	RunID         string               `json:"run_id"`
	TaskID        string               `json:"task_id,omitempty"`
	InvocationID  string               `json:"invocation_id,omitempty"`
	Agent         string               `json:"agent,omitempty"`
	Kind          string               `json:"kind,omitempty"`
	Status        string               `json:"status"`
	GoalRevision  uint64               `json:"goal_revision"`
	SpecRevision  uint64               `json:"spec_revision,omitempty"`
	SuiteID       string               `json:"suite_id,omitempty"`
	SuiteRevision string               `json:"suite_revision,omitempty"`
	Summary       string               `json:"summary,omitempty"`
	OutcomeStatus string               `json:"outcome_status,omitempty"`
	OutcomeError  string               `json:"outcome_error,omitempty"`
	ContextDigest string               `json:"context_digest,omitempty"`
	StartedAt     time.Time            `json:"started_at"`
	FinishedAt    *time.Time           `json:"finished_at,omitempty"`
	SuiteTarget   resource.SuiteTarget `json:"suite_target,omitzero"`
}

type EvidenceItem struct {
	Source   string `json:"source"`
	RefID    string `json:"ref_id,omitempty"`
	Revision string `json:"revision,omitempty"`
	Snippet  string `json:"snippet,omitempty"`
	Verified bool   `json:"verified"`
	Note     string `json:"note,omitempty"`
}

type ArtifactRef struct {
	Kind    string `json:"kind"`
	Path    string `json:"path,omitempty"`
	Digest  string `json:"digest,omitempty"`
	Summary string `json:"summary,omitempty"`
}

// Delivery 表示版本化交付物（编码补丁/报告或客服草稿/依据），旧版本与来源始终保留。
type Delivery struct {
	ID              string               `json:"id"`
	Version         int                  `json:"version"`
	Kind            string               `json:"kind"`
	Status          DeliveryStatus       `json:"status"`
	GoalRevision    uint64               `json:"goal_revision"`
	RunID           string               `json:"run_id,omitempty"`
	TaskID          string               `json:"task_id,omitempty"`
	InvocationID    string               `json:"invocation_id,omitempty"`
	SuiteID         string               `json:"suite_id,omitempty"`
	SuiteRevision   string               `json:"suite_revision,omitempty"`
	SourceRevision  string               `json:"source_revision,omitempty"`
	SourceDigest    string               `json:"source_digest,omitempty"`
	Summary         string               `json:"summary,omitempty"`
	Draft           string               `json:"draft,omitempty"`
	Evidence        []EvidenceItem       `json:"evidence,omitempty"`
	PendingChecks   []string             `json:"pending_checks,omitempty"`
	Conflicts       []string             `json:"conflicts,omitempty"`
	Artifacts       []ArtifactRef        `json:"artifacts,omitempty"`
	SourceNote      string               `json:"source_note,omitempty"`
	WithdrawnReason string               `json:"withdrawn_reason,omitempty"`
	Review          *DeliveryReview      `json:"review,omitempty"`
	CreatedAt       time.Time            `json:"created_at"`
	UpdatedAt       time.Time            `json:"updated_at"`
	SuiteTarget     resource.SuiteTarget `json:"suite_target,omitzero"`

	InteractiveResource resource.InteractivePageBinding `json:"interactive_resource,omitzero"`

	RequiredChecks          []goalcheck.RequiredCheck `json:"required_checks,omitempty"`
	EvidencePolicyDigest    string                    `json:"evidence_policy_digest,omitempty"`
	EvidenceVerifierDigests map[string]string         `json:"evidence_verifier_digests,omitempty"`
}

// ScoreRecord 按产物版本记录评分；Value 为指针以严格区分 0 分与跳过/未填写。
type ScoreRecord struct {
	ID              string    `json:"id"`
	GoalID          string    `json:"goal_id"`
	GoalRevision    uint64    `json:"goal_revision"`
	DeliveryID      string    `json:"delivery_id,omitempty"`
	DeliveryVersion int       `json:"delivery_version,omitempty"`
	QuestionID      string    `json:"question_id,omitempty"`
	RaterKind       RaterKind `json:"rater_kind"`
	RaterID         string    `json:"rater_id,omitempty"`
	Skipped         bool      `json:"skipped"`
	Value           *float64  `json:"value,omitempty"`
	Min             float64   `json:"min,omitempty"`
	Max             float64   `json:"max,omitempty"`
	Step            float64   `json:"step,omitempty"`
	Comment         string    `json:"comment,omitempty"`
	RecordedAt      time.Time `json:"recorded_at"`
}

type QuestionOption struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
	Exclusive   bool   `json:"exclusive,omitempty"`
}

type ScoreSpec struct {
	Min             float64           `json:"min"`
	Max             float64           `json:"max"`
	Step            float64           `json:"step"`
	AllowSkip       bool              `json:"allow_skip"`
	Labels          map[string]string `json:"labels,omitempty"`
	DeliveryID      string            `json:"delivery_id,omitempty"`
	DeliveryVersion int               `json:"delivery_version,omitempty"`
	RaterKind       RaterKind         `json:"rater_kind,omitempty"`
}

type SecretSpec struct {
	Kind            SecretKind `json:"kind"`
	SinkID          string     `json:"sink_id"`
	ReceiverService string     `json:"receiver_service"`
	Purpose         string     `json:"purpose"`
	TTLSeconds      int        `json:"ttl_seconds"`
}

// QuestionSpec 描述一次 ask_user 提问的内容与校验规则，由 Question 与 AskInput 共享。
type QuestionSpec struct {
	Subject           string           `json:"subject,omitempty"`
	RequestID         string           `json:"request_id,omitempty"`
	Kind              QuestionKind     `json:"kind"`
	Prompt            string           `json:"prompt"`
	Options           []QuestionOption `json:"options,omitempty"`
	MutuallyExclusive [][]string       `json:"mutually_exclusive,omitempty"`
	AllowCustom       bool             `json:"allow_custom,omitempty"`
	AllowEmpty        bool             `json:"allow_empty,omitempty"`
	MinSelect         int              `json:"min_select,omitempty"`
	MaxSelect         int              `json:"max_select,omitempty"`
	MinLength         int              `json:"min_length,omitempty"`
	MaxLength         int              `json:"max_length,omitempty"`
	Purpose           string           `json:"purpose,omitempty"`
	Score             *ScoreSpec       `json:"score,omitempty"`
	Secret            *SecretSpec      `json:"secret,omitempty"`
	ExpiresAt         *time.Time       `json:"expires_at,omitempty"`
}

// AnswerRecord 是持久化答复 DTO；凭据题仅保存脱敏 SecretOutcome 与非敏感引用，无明文字段。
type AnswerRecord struct {
	Actor         string        `json:"actor,omitempty"`
	SelectedIDs   []string      `json:"selected_ids,omitempty"`
	UsedCustom    bool          `json:"used_custom,omitempty"`
	CustomText    string        `json:"custom_text,omitempty"`
	Text          string        `json:"text,omitempty"`
	Skipped       bool          `json:"skipped,omitempty"`
	ScoreValue    *float64      `json:"score_value,omitempty"`
	SecretOutcome SecretOutcome `json:"secret_outcome,omitempty"`
	SecretRef     string        `json:"secret_ref,omitempty"`
	Canceled      bool          `json:"canceled,omitempty"`
	AnsweredAt    time.Time     `json:"answered_at"`
}

type QuestionWait struct {
	DomainID     string `json:"domain_id"`
	DelegationID string `json:"delegation_id"`
	WaitPoint    string `json:"wait_point"`
	GrantID      string `json:"grant_id"`
}

type QuestionContinuation struct {
	QuestionWait
	InvocationID     string     `json:"invocation_id"`
	OriginalRevision uint64     `json:"original_revision"`
	SuiteID          string     `json:"suite_id"`
	SuiteRevision    string     `json:"suite_revision"`
	GrantDigest      string     `json:"grant_digest"`
	ConsumedAt       *time.Time `json:"consumed_at,omitempty"`
	ResumedAt        *time.Time `json:"resumed_at,omitempty"`
	PlanDigest       string     `json:"plan_digest,omitempty"`
}

type Question struct {
	ID               string `json:"id"`
	GoalID           string `json:"goal_id"`
	TopicID          string `json:"topic_id"`
	GoalRevision     uint64 `json:"goal_revision"`
	SpecRevision     uint64 `json:"spec_revision"`
	QuestionRevision uint64 `json:"question_revision"`
	QuestionSpec
	Continuation   *QuestionContinuation `json:"continuation,omitempty"`
	SecretDelivery *SecretDeliveryRecord `json:"secret_delivery,omitempty"`
	Status         QuestionStatus        `json:"status"`
	StatusReason   string                `json:"status_reason,omitempty"`
	Answer         *AnswerRecord         `json:"answer,omitempty"`
	CreatedAt      time.Time             `json:"created_at"`
	ResolvedAt     *time.Time            `json:"resolved_at,omitempty"`
}

// ApprovalRecord 是独立人工审批记录；回答任何问题绝不改变审批状态。
type ApprovalRecord struct {
	ID           string           `json:"id"`
	GoalID       string           `json:"goal_id"`
	GoalRevision uint64           `json:"goal_revision"`
	RequestID    string           `json:"request_id,omitempty"`
	Action       string           `json:"action"`
	Scope        string           `json:"scope,omitempty"`
	Summary      string           `json:"summary,omitempty"`
	Decision     ApprovalDecision `json:"decision"`
	DecidedBy    string           `json:"decided_by,omitempty"`
	Reason       string           `json:"reason,omitempty"`
	CreatedAt    time.Time        `json:"created_at"`
	DecidedAt    *time.Time       `json:"decided_at,omitempty"`
}

type RequiredCheckRevision struct {
	Title        string                    `json:"title,omitempty"`
	Objective    string                    `json:"objective,omitempty"`
	Constraints  []string                  `json:"constraints,omitempty"`
	Acceptance   []string                  `json:"acceptance,omitempty"`
	SpecRevision uint64                    `json:"spec_revision"`
	Checks       []goalcheck.RequiredCheck `json:"checks"`
}

type Goal struct {
	ID              string           `json:"id"`
	TopicID         string           `json:"topic_id"`
	Revision        uint64           `json:"revision"`
	SpecRevision    uint64           `json:"spec_revision"`
	Title           string           `json:"title"`
	Objective       string           `json:"objective,omitempty"`
	Status          GoalStatus       `json:"status"`
	StatusReason    string           `json:"status_reason,omitempty"`
	Suite           *SuiteBinding    `json:"suite,omitempty"`
	Constraints     []string         `json:"constraints,omitempty"`
	Acceptance      []string         `json:"acceptance,omitempty"`
	Refs            []ResourceRef    `json:"refs,omitempty"`
	Notes           []NoteEntry      `json:"notes,omitempty"`
	TaskLinks       []TaskLink       `json:"task_links,omitempty"`
	Runs            []RunRecord      `json:"runs,omitempty"`
	Deliveries      []Delivery       `json:"deliveries,omitempty"`
	Scores          []ScoreRecord    `json:"scores,omitempty"`
	Approvals       []ApprovalRecord `json:"approvals,omitempty"`
	PendingQuestion *Question        `json:"pending_question,omitempty"`
	QuestionHistory []Question       `json:"question_history,omitempty"`
	CreatedAt       time.Time        `json:"created_at"`
	UpdatedAt       time.Time        `json:"updated_at"`

	DeletedAt *time.Time `json:"deleted_at,omitempty"`

	DraftActivationRevision uint64 `json:"draft_activation_revision,omitempty"`

	RequiredCheckHistory []RequiredCheckRevision   `json:"required_check_history,omitempty"`
	RequiredChecks       []goalcheck.RequiredCheck `json:"required_checks,omitempty"`
}

type CommandReceipt struct {
	CommandID   string    `json:"command_id"`
	Operation   string    `json:"operation"`
	TargetID    string    `json:"target_id"`
	ResultID    string    `json:"result_id,omitempty"`
	Revision    uint64    `json:"revision"`
	RequestHash string    `json:"request_hash"`
	Replayed    bool      `json:"replayed"`
	Summary     string    `json:"summary,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
}

// SecretDelivery 仅在进程内交付给已登记 SecretSink，绝不序列化或落盘。
type SecretDelivery struct {
	DeliveryID                                      string
	GoalID, TopicID, QuestionID, RequestID, Subject string
	GoalRevision                                    uint64
	SinkID, ReceiverService, Purpose, Value         string
	Kind                                            SecretKind
	ExpiresAt                                       time.Time
}

type SecretSinkResult struct {
	RefID string
}

type SecretSink func(ctx context.Context, delivery SecretDelivery) (SecretSinkResult, error)

type CreateTopicInput struct {
	CommandID string `json:"command_id,omitempty"`
	ID        string `json:"id,omitempty"`
	Title     string `json:"title"`
	Summary   string `json:"summary,omitempty"`
}

type UpdateTopicInput struct {
	CommandMeta
	TopicID string  `json:"topic_id"`
	Title   *string `json:"title,omitempty"`
	Summary *string `json:"summary,omitempty"`
}

type CreateGoalInput struct {
	CommandID   string        `json:"command_id,omitempty"`
	ID          string        `json:"id,omitempty"`
	TopicID     string        `json:"topic_id"`
	Title       string        `json:"title"`
	Objective   string        `json:"objective,omitempty"`
	Initial     GoalStatus    `json:"initial_status,omitempty"`
	Suite       *SuiteBinding `json:"suite,omitempty"`
	Constraints []string      `json:"constraints,omitempty"`
	Acceptance  []string      `json:"acceptance,omitempty"`
	Refs        []ResourceRef `json:"refs,omitempty"`
	Note        string        `json:"note,omitempty"`
	Author      string        `json:"author,omitempty"`

	RequiredChecks []goalcheck.RequiredCheck `json:"required_checks,omitempty"`
}

type UpdateGoalInput struct {
	CommandMeta
	GoalID            string        `json:"goal_id"`
	Title             *string       `json:"title,omitempty"`
	Objective         *string       `json:"objective,omitempty"`
	Suite             *SuiteBinding `json:"suite,omitempty"`
	ClearSuite        bool          `json:"clear_suite,omitempty"`
	Constraints       []string      `json:"constraints,omitempty"`
	ReplaceConstraint bool          `json:"replace_constraints,omitempty"`
	AppendConstraints []string      `json:"append_constraints,omitempty"`
	Acceptance        []string      `json:"acceptance,omitempty"`
	ReplaceAcceptance bool          `json:"replace_acceptance,omitempty"`
	AppendAcceptance  []string      `json:"append_acceptance,omitempty"`
	AppendObjective   string        `json:"append_objective,omitempty"`
	Refs              []ResourceRef `json:"refs,omitempty"`
	ReplaceRefs       bool          `json:"replace_refs,omitempty"`
	AppendRefs        []ResourceRef `json:"append_refs,omitempty"`
	AppendNote        string        `json:"append_note,omitempty"`
	Author            string        `json:"author,omitempty"`

	RequiredChecks *[]goalcheck.RequiredCheck `json:"required_checks,omitempty"`
}

type TransitionInput struct {
	CommandMeta
	GoalID string `json:"goal_id"`
	Reason string `json:"reason,omitempty"`
}

type GoalFilter struct {
	TopicID string     `json:"topic_id,omitempty"`
	Status  GoalStatus `json:"status,omitempty"`
	SuiteID string     `json:"suite_id,omitempty"`
	TaskID  string     `json:"task_id,omitempty"`
}

type AskInput struct {
	CommandMeta
	GoalID         string                `json:"goal_id"`
	QuestionID     string                `json:"question_id,omitempty"`
	ReplacePending bool                  `json:"replace_pending,omitempty"`
	ContextDigest  string                `json:"context_digest,omitempty"`
	TrustedHost    bool                  `json:"-"` // 仅进程内受信宿主可置 true；JSON 不可伪造
	Continuation   *QuestionContinuation `json:"-"`
	QuestionSpec
}

type AnswerInput struct {
	CommandMeta
	GoalID               string   `json:"goal_id"`
	QuestionID           string   `json:"question_id"`
	ExpectedGoalRevision uint64   `json:"expected_goal_revision,omitempty"`
	QuestionRevision     uint64   `json:"question_revision,omitempty"`
	Actor                string   `json:"actor,omitempty"`
	SelectedIDs          []string `json:"selected_ids,omitempty"`
	UseCustom            bool     `json:"use_custom,omitempty"`
	CustomText           string   `json:"custom_text,omitempty"`
	Text                 string   `json:"text,omitempty"`
	Skipped              bool     `json:"skipped,omitempty"`
	ScoreValue           *float64 `json:"score_value,omitempty"`
	ScoreComment         string   `json:"score_comment,omitempty"`
	SecretValue          string   `json:"-"` // 凭据明文仅在进程内交由 SecretSink 消费
	Canceled             bool     `json:"canceled,omitempty"`
}

type CancelQuestionInput struct {
	CommandMeta
	GoalID     string `json:"goal_id"`
	QuestionID string `json:"question_id"`
	Reason     string `json:"reason,omitempty"`
}

// ResolveUncertainSecretInput 供进程内受信宿主按已核实的接收方状态安全结束未确认凭据交付。
// UI 与外部 JSON 通道无权设置 TrustedHost，严禁越权核准。
type ResolveUncertainSecretInput struct {
	CommandMeta
	GoalID      string `json:"goal_id"`
	QuestionID  string `json:"question_id"`
	DeliveryID  string `json:"delivery_id"`
	SinkID      string `json:"sink_id"`
	Received    bool   `json:"received"`
	RefID       string `json:"ref_id,omitempty"`
	Reason      string `json:"reason,omitempty"`
	TrustedHost bool   `json:"-"`
}

type LinkTaskInput struct {
	CommandMeta
	GoalID       string `json:"goal_id"`
	TaskID       string `json:"task_id"`
	InvocationID string `json:"invocation_id,omitempty"`
	Agent        string `json:"agent,omitempty"`
}

type StartRunInput struct {
	CommandMeta
	GoalID        string               `json:"goal_id"`
	RunID         string               `json:"run_id,omitempty"`
	TaskID        string               `json:"task_id,omitempty"`
	InvocationID  string               `json:"invocation_id,omitempty"`
	Agent         string               `json:"agent,omitempty"`
	Kind          string               `json:"kind,omitempty"`
	Summary       string               `json:"summary,omitempty"`
	ContextDigest string               `json:"context_digest,omitempty"`
	SuiteTarget   resource.SuiteTarget `json:"suite_target,omitzero"`
}

type FinishRunInput struct {
	CommandMeta
	GoalID         string    `json:"goal_id"`
	RunID          string    `json:"run_id"`
	Status         string    `json:"status"`
	Summary        string    `json:"summary,omitempty"`
	OutcomeStatus  string    `json:"outcome_status,omitempty"`
	OutcomeError   string    `json:"outcome_error,omitempty"`
	Delivery       *Delivery `json:"delivery,omitempty"`
	SupersedePrior bool      `json:"supersede_prior,omitempty"`
}

type RecordDeliveryInput struct {
	CommandMeta
	GoalID         string `json:"goal_id"`
	SupersedePrior bool   `json:"supersede_prior,omitempty"`
	Delivery       Delivery
}

type WithdrawDeliveryInput struct {
	CommandMeta
	GoalID     string `json:"goal_id"`
	DeliveryID string `json:"delivery_id"`
	Reason     string `json:"reason,omitempty"`
}

// ReviewDeliveryInput 绑定已核验的交付、目标修订和任务，验收项使用从零开始的索引。
type ReviewDeliveryInput struct {
	CommandMeta
	GoalID          string `json:"goal_id"`
	DeliveryID      string `json:"delivery_id"`
	DeliveryVersion int    `json:"delivery_version"`
	TaskID          string `json:"task_id"`
	Decision        string `json:"decision"`
	Reason          string `json:"reason,omitempty"`
	ReviewDigest    string `json:"review_digest"`
	CheckedCriteria []int  `json:"checked_criteria,omitempty"`

	Criteria []DeliveryCriterionReview `json:"-"`
}

type RecordScoreInput struct {
	CommandMeta
	GoalID          string    `json:"goal_id"`
	DeliveryID      string    `json:"delivery_id,omitempty"`
	DeliveryVersion int       `json:"delivery_version,omitempty"`
	RaterKind       RaterKind `json:"rater_kind"`
	RaterID         string    `json:"rater_id,omitempty"`
	Skipped         bool      `json:"skipped,omitempty"`
	Value           *float64  `json:"value,omitempty"`
	Min             float64   `json:"min,omitempty"`
	Max             float64   `json:"max,omitempty"`
	Step            float64   `json:"step,omitempty"`
	Comment         string    `json:"comment,omitempty"`
}

type RequestApprovalInput struct {
	CommandMeta
	GoalID     string `json:"goal_id"`
	ApprovalID string `json:"approval_id,omitempty"`
	RequestID  string `json:"request_id,omitempty"`
	Action     string `json:"action"`
	Scope      string `json:"scope,omitempty"`
	Summary    string `json:"summary,omitempty"`
}

type DecideApprovalInput struct {
	CommandMeta
	GoalID               string           `json:"goal_id"`
	ApprovalID           string           `json:"approval_id"`
	ExpectedGoalRevision uint64           `json:"expected_goal_revision,omitempty"`
	Decision             ApprovalDecision `json:"decision"`
	DecidedBy            string           `json:"decided_by,omitempty"`
	Reason               string           `json:"reason,omitempty"`
}

type Option func(*storeConfig)

type storeConfig struct {
	now              func() time.Time
	maxStateBytes    int64
	strictStateLimit bool
}

func WithClock(fn func() time.Time) Option {
	return func(c *storeConfig) {
		if fn != nil {
			c.now = fn
		}
	}
}

func WithMaxStateBytes(n int64) Option {
	return func(c *storeConfig) {
		if n > 0 {
			c.maxStateBytes = n
			c.strictStateLimit = true
		}
	}
}
