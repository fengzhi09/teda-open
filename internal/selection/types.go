package selection

import (
	"context"
	"errors"
	"time"

	"teda/internal/decision"
	"teda/internal/recall"
)

// 领域哨兵错误，便于调用方区分参数错误、人工纠偏非法和决策不可用。
var (
	ErrInvalidRequest        = errors.New("selection: 选用请求参数无效")
	ErrManualOverrideInvalid = errors.New("selection: 人工纠偏目标无效或未获授权")
	ErrModelMissing          = errors.New("selection: 本机决策模型未配置或不可用")
	// ErrStagedConflict 表示分步选用的第二步与第一步已锁定的能力、修订或入口归属冲突，调用方需重新选择。
	ErrStagedConflict = errors.New("selection: 分步选用阶段冲突，需要重新选择")
)

// SuiteKind 是能力阶段唯一允许定案的入口类型，第二阶段按它收窄归属。
const SuiteKind = "suite"

type (
	Outcome        string
	SelectionMode  string
	ProposalStatus string
)

const (
	OutcomeSelected       Outcome = "selected"
	OutcomeListCandidates Outcome = "list_candidates"
	OutcomeClarify        Outcome = "clarify"
	OutcomeManualChoice   Outcome = "manual_choice"
	OutcomeDenied         Outcome = "denied"
	OutcomeUnavailable    Outcome = "unavailable"
	OutcomeStale          Outcome = "stale"

	ModeSingle SelectionMode = "single"
	ModeList   SelectionMode = "list"

	ProposalProposed    ProposalStatus = "proposed"
	ProposalAccepted    ProposalStatus = "accepted"
	ProposalRejected    ProposalStatus = "rejected"
	ProposalQuarantined ProposalStatus = "quarantined"

	// 决策采纳层级：0 为显式固定路径，1-5 对应协议 3.4 五级优先级。
	TierExplicit         = 0
	TierDimension        = 1
	TierDomainRecall     = 2
	TierIndustryDecision = 3
	TierBM25             = 4
	TierGeneralDecision  = 5

	AbstainKey    = "__abstain__"
	UnknownTagKey = "__unknown__"

	valenModelID = "Valen-Team/Valen-Decision-1.5-0.8B@dc9d3924ae3f129264b89ee6ce18ec30c8defb73"

	defaultDomainRecallMinScore  = 0.60
	defaultDomainRecallMinMargin = 0.15
	defaultBM25MinScore          = 0.80
	defaultBM25MinLeadRatio      = 1.50
	defaultChoiceMinProb         = 0.50
	defaultChoiceMinMargin       = 0.10
	defaultChoiceAbstainMax      = 0.40
	defaultTagSuggestMinProb     = 0.50
)

// Proposer 抽象本机决策引擎，*decision.Engine 直接满足该接口。
type Proposer interface {
	Propose(ctx context.Context, in decision.Input) (decision.Result, error)
}

var _ Proposer = (*decision.Engine)(nil)

// IndustryModel 描述确有安装的行业微调决策模型 及其身份证明；通用版不得冒充此层级。
type IndustryModel struct {
	Installed bool
	ModelID   string
	Industry  string
	Revision  string
	Synthetic bool
	Proposer  Proposer
}

// Options 配置 Selector 行为与各层判定阈值。
type Options struct {
	Industry           *IndustryModel
	General            Proposer
	CheckRevision      recall.RevisionChecker
	Now                func() time.Time
	DomainMinScore     float64
	DomainMinMargin    float64
	BM25MinScore       float64
	BM25MinLeadRatio   float64
	ChoiceMinProb      float64
	ChoiceMinMargin    float64
	ChoiceAbstainLimit float64
	TagSuggestMinProb  float64
}

// Request 描述一次对授权快照内入口的选用请求。
type Request struct {
	RequestID       string
	Stage           string
	Mode            SelectionMode
	Snapshot        recall.Snapshot
	Query           recall.Query
	StateSummary    string
	ManualEntryID   string
	FixedEntryID    string
	MissingRequired []string
	KindFilter      []string
	RequireIndustry string
}

// StagedRequest 描述“先按交付物选能力，再按步骤选入口”的两阶段请求。
type StagedRequest struct {
	Capability Request
	Step       Request
	// ScopeKey 默认为 "suite"，用于把第一阶段锁定的能力/套件收窄到第二阶段查询范围。
	ScopeKey string
}

// DecisionProposal 记录模型在有限候选上的完整分布与校验结果，默认未做业务校准。
type DecisionProposal struct {
	RequestID         string             `json:"request_id,omitempty"`
	DecisionType      string             `json:"decision_type"`
	Tier              int                `json:"tier"`
	Provider          string             `json:"provider,omitempty"`
	ModelID           string             `json:"model_id,omitempty"`
	Synthetic         bool               `json:"synthetic,omitempty"`
	CandidateSet      []string           `json:"candidate_set"`
	Distribution      map[string]float64 `json:"distribution,omitempty"`
	Selected          string             `json:"selected,omitempty"`
	Abstained         bool               `json:"abstained,omitempty"`
	Confidence        *float64           `json:"confidence"`
	ConfidenceSource  string             `json:"confidence_source"`
	CalibrationStatus string             `json:"calibration_status"`
	Status            ProposalStatus     `json:"status"`
	Latency           time.Duration      `json:"latency"`
	Reason            string             `json:"reason"`
	CreatedAt         time.Time          `json:"created_at"`
}

// TraceStep 记录每一级来源的检查、采用、跳过或拒绝依据，便于向用户展示和排查。
type TraceStep struct {
	Tier         int           `json:"tier"`
	Source       string        `json:"source"`
	Action       string        `json:"action"` // adopted | narrowed | skipped | rejected | blocked | failed
	ModelID      string        `json:"model_id,omitempty"`
	CandidateIDs []string      `json:"candidate_ids,omitempty"`
	Latency      time.Duration `json:"latency,omitempty"`
	Reason       string        `json:"reason"`
}

// CallStats 汇总各通道的调用次数与耗时。决策字段按层计数，具体模型见提案。
type CallStats struct {
	RecallCalls           int           `json:"recall_calls"`
	SemanticCalls         int           `json:"semantic_calls"`
	BM25Calls             int           `json:"bm25_calls"`
	IndustryDecisionCalls int           `json:"industry_decision_calls"`
	GeneralDecisionCalls  int           `json:"general_decision_calls"`
	IndustryDecisionTime  time.Duration `json:"industry_decision_time,omitempty"`
	GeneralDecisionTime   time.Duration `json:"general_decision_time,omitempty"`
	TotalDuration         time.Duration `json:"total_duration"`
	BlockedUnauthorized   int           `json:"blocked_unauthorized"`
	GeneralUsedAsFallback bool          `json:"general_used_as_fallback"`
}

// SelectedEntry 是通过校验并固定版本的最终选用入口（只做选用，不触发执行或授权）。
type SelectedEntry struct {
	EntryID  string               `json:"entry_id"`
	Kind     string               `json:"kind"`
	Revision string               `json:"revision"`
	Title    string               `json:"title"`
	Scope    map[string]string    `json:"scope,omitempty"`
	Sources  []recall.MatchSource `json:"sources,omitempty"`
}

// ManualOverride 记录人工弃用原建议并显式纠正的审计信息。
type ManualOverride struct {
	Actor             string            `json:"actor"`
	Reason            string            `json:"reason"`
	PreviousOutcome   Outcome           `json:"previous_outcome"`
	PreviousEntryID   string            `json:"previous_entry_id,omitempty"`
	OverriddenEntryID string            `json:"overridden_entry_id"`
	OverriddenRev     string            `json:"overridden_revision"`
	At                time.Time         `json:"at"`
	DiscardedProposal *DecisionProposal `json:"discarded_proposal,omitempty"`
}

// SelectionResult 是单阶段选用的可展示、可审计输出。
type SelectionResult struct {
	RequestID        string                  `json:"request_id,omitempty"`
	Stage            string                  `json:"stage,omitempty"`
	Outcome          Outcome                 `json:"outcome"`
	DecidedTier      int                     `json:"decided_tier"`
	DecidedBy        string                  `json:"decided_by"`
	Selected         *SelectedEntry          `json:"selected,omitempty"`
	Candidates       []recall.Candidate      `json:"candidates,omitempty"`
	RecallStatus     recall.ResultStatus     `json:"recall_status,omitempty"`
	RecallChannels   []recall.ChannelReport  `json:"recall_channels,omitempty"`
	Conflicts        []string                `json:"conflicts,omitempty"`
	Warnings         []string                `json:"warnings,omitempty"`
	ClarifyPrompt    string                  `json:"clarify_prompt,omitempty"`
	Summary          string                  `json:"summary"`
	Trace            []TraceStep             `json:"trace"`
	Proposals        []DecisionProposal      `json:"proposals,omitempty"`
	ManualOverride   *ManualOverride         `json:"manual_override,omitempty"`
	Stats            CallStats               `json:"stats"`
	SnapshotRevision recall.SnapshotRevision `json:"snapshot_revision"`
	CheckedAt        time.Time               `json:"checked_at"`
}

// StagedResult 记录“能力选择 → 步骤入口选择”两阶段的分步结果。
type StagedResult struct {
	Capability SelectionResult  `json:"capability"`
	Step       *SelectionResult `json:"step,omitempty"`
	Summary    string           `json:"summary"`
}

// TagDimensionSpec 指定需要模型提出建议的单个词表维度及可选节点。
type TagDimensionSpec struct {
	Dimension    string
	Instructions string
	CandidateIDs []string
}

// TagSuggestionRequest 请求本机决策模型对缺失维度提出标签建议（不覆盖已有事实或人工纠错）。
type TagSuggestionRequest struct {
	RequestID  string
	State      string
	Existing   *recall.TagSet
	Dimensions []TagDimensionSpec
	ApplyToSet bool
	ProducerID string
}

// TagSuggestionResult 保存经过词表校验后的标签建议及跳过/拒绝原因。
type TagSuggestionResult struct {
	Provider     string             `json:"provider,omitempty"`
	ModelID      string             `json:"model_id,omitempty"`
	Calls        int                `json:"calls"`
	Latency      time.Duration      `json:"latency"`
	Suggestions  []recall.TagInput  `json:"suggestions,omitempty"`
	SkippedDims  map[string]string  `json:"skipped_dims,omitempty"`
	RejectedDims map[string]string  `json:"rejected_dims,omitempty"`
	Proposals    []DecisionProposal `json:"proposals,omitempty"`
	Summary      string             `json:"summary"`
}

// ScoreCriterion 定义单条有序评分量表（2-10 级）。
type ScoreCriterion struct {
	ID           string
	Instructions string
	Levels       []string
}

// ModelScoreRecord 保存模型单条评分的完整分布与期望分（与人评物理分离）。
type ModelScoreRecord struct {
	CriterionID   string             `json:"criterion_id"`
	Levels        []string           `json:"levels"`
	Distribution  map[string]float64 `json:"distribution"`
	TopLevelIndex int                `json:"top_level_index"`
	TopLevelLabel string             `json:"top_level_label"`
	ExpectedIndex float64            `json:"expected_index"`
	Proposal      DecisionProposal   `json:"proposal"`
}

// HumanReview 独立存放人工复核评分，不与模型自评混存。
type HumanReview struct {
	Reviewer   string         `json:"reviewer"`
	LevelIndex map[string]int `json:"level_index"`
	Note       string         `json:"note,omitempty"`
	ReviewedAt time.Time      `json:"reviewed_at"`
}

// ScoreRequest 请求本机决策模型按量表评分。
type ScoreRequest struct {
	RequestID string
	State     string
	Criteria  []ScoreCriterion
}

// ScoreResult 将模型评分与人评物理分离存放。
type ScoreResult struct {
	Provider    string                      `json:"provider,omitempty"`
	ModelID     string                      `json:"model_id,omitempty"`
	Calls       int                         `json:"calls"`
	Latency     time.Duration               `json:"latency"`
	ModelScores map[string]ModelScoreRecord `json:"model_scores"`
	HumanReview *HumanReview                `json:"human_review,omitempty"`
	Summary     string                      `json:"summary"`
}
