package recall

import (
	"context"
	"errors"
	"maps"
	"slices"
	"time"
)

// 领域哨兵错误，供下游按 errors.Is 区分非法输入、权限拒绝、冲突、版本过期、取消与故障。
var (
	ErrInvalidQuery           = errors.New("recall: 查询参数无效")
	ErrAccessDenied           = errors.New("recall: 权限拒绝或超出已获准范围")
	ErrSourceUnavailable      = errors.New("recall: 检索通道不可用")
	ErrModelUnavailable       = errors.New("recall: 语义模型未安装或不可用")
	ErrSnapshotStale          = errors.New("recall: 快照或授权修订已变化，结果已丢弃")
	ErrCancelled              = errors.New("recall: 检索已取消或超时")
	ErrTaxonomyInvalid        = errors.New("recall: 维度词表无效")
	ErrTaxonomyCycle          = errors.New("recall: 维度词表存在父子环")
	ErrTaxonomyCrossDimension = errors.New("recall: 维度词表存在跨维度父子边")
	ErrUnknownDimension       = errors.New("recall: 维度未在词表中定义")
	ErrUnknownTagValue        = errors.New("recall: 标签值未在词表中定义")
	ErrRevisionConflict       = errors.New("recall: 修订号冲突")
	ErrInvalidCorrection      = errors.New("recall: 标签更正参数无效")
	ErrHardExcluded           = errors.New("recall: 目标入口命中硬性排除条件")
)

type (
	Perspective  string
	W5H          string
	TagOrigin    string
	ResultStatus string
	SourceKind   string
	ChannelState string
)

const (
	PerspectiveUser  Perspective = "user"
	PerspectiveScene Perspective = "scene"

	W5HWho          W5H = "who"
	W5HWhat         W5H = "what"
	W5HWhy          W5H = "why"
	W5HWhen         W5H = "when"
	W5HWhere        W5H = "where"
	W5HHow          W5H = "how"
	W5HHowMuch      W5H = "how_much"
	W5HHowToMeasure W5H = "how_to_measure"

	DimensionTree   = "tree"
	DimensionScalar = "scalar"

	OriginFact     TagOrigin = "fact"
	OriginInferred TagOrigin = "inferred"
	OriginManual   TagOrigin = "manual"

	EntryActive = "active"

	StatusOK            ResultStatus = "ok"
	StatusDegraded      ResultStatus = "degraded"
	StatusEmptyNoMatch  ResultStatus = "empty_no_match"
	StatusAccessDenied  ResultStatus = "access_denied"
	StatusUnavailable   ResultStatus = "unavailable"
	StatusSnapshotStale ResultStatus = "snapshot_stale"
	StatusCancelled     ResultStatus = "cancelled"
	StatusInvalidQuery  ResultStatus = "invalid_query"

	SourceTree            SourceKind = "dimension_tree"
	SourceSemanticDomain  SourceKind = "semantic_domain_finetuned"
	SourceBM25            SourceKind = "bm25"
	SourceSemanticGeneral SourceKind = "semantic_general_q8"

	// Q3 采纳优先级（1=维度标签, 2=专业微调召回, 4=BM25；通用 Q8 仅候选发现；决策模型 3/5 级不做检索）。
	PriorityDimensionTag       = 1
	PriorityDomainRecallModel  = 2
	PriorityBM25               = 4
	PriorityGeneralQ8Candidate = 4

	MatchLevelExact           = "exact"
	MatchLevelGeneralAncestor = "general_ancestor"

	SemanticModelGeneral     = "general_q8"
	SemanticModelDomainTuned = "domain_finetuned"

	ChannelOK            ChannelState = "ok"
	ChannelSkipped       ChannelState = "skipped"
	ChannelNotConfigured ChannelState = "not_configured"
	ChannelModelMissing  ChannelState = "model_missing"
	ChannelTimeout       ChannelState = "timeout"
	ChannelError         ChannelState = "error"
)

type SnapshotRevision struct {
	CatalogRevision  string `json:"catalog_revision"`
	AuthRevision     string `json:"auth_revision"`
	TaxonomyRevision string `json:"taxonomy_revision"`
	TagRevision      int    `json:"tag_revision,omitempty"`
}

// Grant 声明下游显式授予的最小权限范围，默认零权限、不自动授予权限。
type Grant struct {
	SubjectID            string            `json:"subject_id,omitempty"`
	AllowedPurposes      []string          `json:"allowed_purposes"`
	Scope                map[string]string `json:"scope,omitempty"`
	AllowedEntryIDs      []string          `json:"allowed_entry_ids,omitempty"`
	TrustSnapshotEntries bool              `json:"trust_snapshot_entries,omitempty"`
	Revoked              bool              `json:"revoked,omitempty"`
}

type DimensionCondition struct {
	Values           []string `json:"values"`
	CoverDescendants bool     `json:"cover_descendants,omitempty"`
}

// ApplicabilityRule 是条目的单条适用规则：跨维度 AND，同维度 Values 内 OR。
type ApplicabilityRule struct {
	ID         string                        `json:"id"`
	Conditions map[string]DimensionCondition `json:"conditions,omitempty"`
	Excludes   map[string][]string           `json:"excludes,omitempty"`
}

type Entry struct {
	ID              string              `json:"id"`
	Kind            string              `json:"kind"`
	Revision        string              `json:"revision"`
	Title           string              `json:"title"`
	Keywords        []string            `json:"keywords,omitempty"`
	Text            string              `json:"text,omitempty"`
	Scope           map[string]string   `json:"scope,omitempty"`
	AllowedPurposes []string            `json:"allowed_purposes,omitempty"`
	AllowedSubjects []string            `json:"allowed_subjects,omitempty"`
	Status          string              `json:"status,omitempty"`
	ValidFrom       *time.Time          `json:"valid_from,omitempty"`
	ValidUntil      *time.Time          `json:"valid_until,omitempty"`
	ConflictKey     string              `json:"conflict_key,omitempty"`
	Rules           []ApplicabilityRule `json:"rules,omitempty"`
}

// Snapshot 既是下游传入的目录快照，也是权限收窄后供树查、BM25 与语义路共用的不可变视图。
type Snapshot struct {
	ID       string           `json:"id"`
	Revision SnapshotRevision `json:"revision"`
	Grant    Grant            `json:"grant"`
	Entries  []Entry          `json:"entries"`
	byID     map[string]Entry
}

func (s Snapshot) Entry(id string) (Entry, bool) {
	e, ok := s.byID[id]
	return cloneEntry(e), ok
}

type Query struct {
	SubjectID       string            `json:"subject_id,omitempty"`
	Purpose         string            `json:"purpose"`
	Scope           map[string]string `json:"scope,omitempty"`
	Kinds           []string          `json:"kinds,omitempty"`
	Text            string            `json:"text,omitempty"`
	Instruction     string            `json:"instruction,omitempty"`
	Tags            *TagSet           `json:"tags,omitempty"`
	DisableBackfill bool              `json:"disable_backfill,omitempty"`
}

type SemanticHit struct {
	EntryID string  `json:"entry_id"`
	Score   float64 `json:"score"`
	Reason  string  `json:"reason,omitempty"`
}

type SemanticResponse struct {
	ModelID          string        `json:"model_id"`
	ModelKind        string        `json:"model_kind"`
	FineTuneDomain   string        `json:"fine_tune_domain,omitempty"`
	FineTuneRevision string        `json:"fine_tune_revision,omitempty"`
	Hits             []SemanticHit `json:"hits"`
}

type SemanticSearcher func(ctx context.Context, snap Snapshot, queryText, instruction string, limit int) (SemanticResponse, error)
type RevisionChecker func(ctx context.Context, expected SnapshotRevision) (SnapshotRevision, error)

type DimensionMatchPath struct {
	Dimension   string    `json:"dimension"`
	QueryValue  string    `json:"query_value"`
	MatchedNode string    `json:"matched_node"`
	Path        []string  `json:"path"`
	Level       string    `json:"level"`
	Origin      TagOrigin `json:"origin"`
}

type MatchSource struct {
	Kind           SourceKind           `json:"kind"`
	PriorityTier   int                  `json:"priority_tier"`
	Rank           int                  `json:"rank"`
	RuleID         string               `json:"rule_id,omitempty"`
	ModelID        string               `json:"model_id,omitempty"`
	RawScore       float64              `json:"raw_score,omitempty"`
	MatchedTerms   []string             `json:"matched_terms,omitempty"`
	DimensionPaths []DimensionMatchPath `json:"dimension_paths,omitempty"`
	Reason         string               `json:"reason,omitempty"`
}

type Candidate struct {
	EntryID       string        `json:"entry_id"`
	Kind          string        `json:"kind"`
	Revision      string        `json:"revision"`
	Title         string        `json:"title"`
	TreeMatched   bool          `json:"tree_matched"`
	Sources       []MatchSource `json:"sources"`
	InferredHints []string      `json:"inferred_hints,omitempty"`
}

type ChannelReport struct {
	Channel       string       `json:"channel"`
	State         ChannelState `json:"state"`
	Invoked       bool         `json:"invoked"`
	ReturnedCount int          `json:"returned_count"`
	FilteredCount int          `json:"filtered_count,omitempty"`
	ModelID       string       `json:"model_id,omitempty"`
	Reason        string       `json:"reason,omitempty"`
}

type RecallResult struct {
	Status              ResultStatus     `json:"status"`
	SnapshotID          string           `json:"snapshot_id"`
	Revision            SnapshotRevision `json:"revision"`
	CheckedAt           time.Time        `json:"checked_at"`
	TreeHitCount        int              `json:"tree_hit_count"`
	BackfillAddedCount  int              `json:"backfill_added_count"`
	Candidates          []Candidate      `json:"candidates"`
	Channels            []ChannelReport  `json:"channels"`
	Conflicts           []string         `json:"conflicts,omitempty"`
	Warnings            []string         `json:"warnings,omitempty"`
	NeedsClarification  bool             `json:"needs_clarification"`
	BlockedUnauthorized int              `json:"blocked_unauthorized,omitempty"`
}

func cloneEntry(e Entry) Entry {
	e.Keywords, e.Scope = slices.Clone(e.Keywords), maps.Clone(e.Scope)
	e.AllowedPurposes, e.AllowedSubjects = slices.Clone(e.AllowedPurposes), slices.Clone(e.AllowedSubjects)
	if len(e.Rules) > 0 {
		rules := make([]ApplicabilityRule, len(e.Rules))
		for i, r := range e.Rules {
			rules[i] = cloneRule(r)
		}
		e.Rules = rules
	}
	return e
}

func cloneRule(r ApplicabilityRule) ApplicabilityRule {
	if len(r.Conditions) > 0 {
		conds := make(map[string]DimensionCondition, len(r.Conditions))
		for dim, c := range r.Conditions {
			conds[dim] = DimensionCondition{Values: slices.Clone(c.Values), CoverDescendants: c.CoverDescendants}
		}
		r.Conditions = conds
	}
	if len(r.Excludes) > 0 {
		ex := make(map[string][]string, len(r.Excludes))
		for dim, vals := range r.Excludes {
			ex[dim] = slices.Clone(vals)
		}
		r.Excludes = ex
	}
	return r
}
