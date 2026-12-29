// Package presales 实现女装售前推荐的业务内核：按 Markdown SOP 的总纲与分篇引用，
// 先澄清预算，再取证、选款、起草并重新取证复核，交付待客服复核的草稿与独立的内部依据。
//
// 本包纯标准库，不做 HTTP、TUI 或持久化；资料精读与动态数据经 Go 接口注入，
// 模型起草为可选注入。全程禁止发送、下单与业务写入；合成数据仅用于演示与回放，
// 默认不得当作生产事实。
package presales

import (
	"context"
	"errors"
	"math"
	"strconv"
	"strings"
	"time"
)

var (
	ErrForbidden   = errors.New("presales: 访问被拒绝或授权已撤销")
	ErrUnavailable = errors.New("presales: 资料或数据源暂不可用")
)

const (
	OpRecommend          = "recommend"
	OpSend               = "send"
	OpOrder              = "order"
	OpAfterSales         = "after_sales"
	PartEntry            = "sop"
	PartClarify          = "clarify"
	PartEvidence         = "evidence"
	PartSelect           = "select"
	PartCompose          = "compose"
	PartReview           = "review"
	PurposeSelect        = "select"
	PurposeReview        = "review"
	RaterCustomerService = "customer_service"
	MaxRecommend         = 2 // 与 select.md 一致，最多推荐两款，不得超过顾客要求的款数
)

// Status 是一次售前请求的交付状态，取值与 draft/suites/cases.json 的 expected 一致。
type Status string

const (
	StatusDraft         Status = "draft"
	StatusAskUser       Status = "ask_user"
	StatusNoMatch       Status = "no_match"
	StatusNeedsEvidence Status = "needs_evidence"
	StatusDenied        Status = "denied"
	StatusBlocked       Status = "blocked"
)

// Reason 说明状态的直接原因，供界面展示与审计。
type Reason string

const (
	ReasonInvalidRequest        Reason = "invalid_request"
	ReasonForbiddenSend         Reason = "forbidden_send"
	ReasonForbiddenOrder        Reason = "forbidden_order"
	ReasonForbiddenAfterSales   Reason = "forbidden_after_sales"
	ReasonForbiddenOp           Reason = "forbidden_operation"
	ReasonCrossStoreDenied      Reason = "cross_store_denied"
	ReasonFitUnresolved         Reason = "fit_unresolved"
	ReasonFitUnavailable        Reason = "fit_unavailable"
	ReasonMissingFit            Reason = "missing_fit"
	ReasonMissingBudget         Reason = "missing_budget"
	ReasonMissingCurrency       Reason = "missing_currency"
	ReasonMissingLimit          Reason = "missing_limit"
	ReasonMissingOccasion       Reason = "missing_occasion"
	ReasonNoEligible            Reason = "no_eligible_product"
	ReasonMissingIdentity       Reason = "missing_identity"
	ReasonMissingPrice          Reason = "missing_price"
	ReasonInvalidPrice          Reason = "invalid_price"
	ReasonMissingStock          Reason = "missing_stock"
	ReasonInvalidStock          Reason = "invalid_stock"
	ReasonMissingBrand          Reason = "missing_brand"
	ReasonGuideMissing          Reason = "guide_missing"
	ReasonGuideMismatch         Reason = "guide_mismatch"
	ReasonTeamRuleMissing       Reason = "team_rule_missing"
	ReasonDuplicateConflict     Reason = "duplicate_conflict"
	ReasonFactsChanged          Reason = "facts_changed"
	ReasonFactsUnstable         Reason = "facts_unstable"
	ReasonRevisionDrifted       Reason = "revision_drifted"
	ReasonSourceExpired         Reason = "source_expired"
	ReasonSourceRevisionMissing Reason = "source_revision_missing"
	ReasonDemandInvalid         Reason = "demand_invalid"
	ReasonCopyPolicy            Reason = "copy_policy_violation"
	ReasonDocMissing            Reason = "doc_missing"
	ReasonDocMismatch           Reason = "doc_mismatch"
	ReasonDocUnavailable        Reason = "doc_unavailable"
	ReasonAccessDenied          Reason = "access_denied"
	ReasonSourceError           Reason = "source_error"
	ReasonSourceInvalid         Reason = "source_invalid"
	ReasonScopeMismatch         Reason = "scope_mismatch"
	ReasonSyntheticDisallowed   Reason = "synthetic_disallowed"
)

// 排除原因：事实完整但不满足本次条件，不能说成无货或缺证。
const (
	ExclOtherStore   = "other_store"
	ExclNotOnSale    = "not_on_sale"
	ExclCurrency     = "currency_mismatch"
	ExclBrand        = "brand_mismatch"
	ExclOverBudget   = "over_budget"
	ExclOutOfStock   = "out_of_stock"
	ExclOccasion     = "occasion_mismatch"
	ExclConstraint   = "constraint_unmet"
	ExclLimitReached = "limit_reached"
)

// SuiteRef 固定本次目标的套件标识与修订；总纲与分篇必须同版。
type SuiteRef struct {
	ID       string `json:"id"`
	Revision string `json:"revision"`
}

// Scope 携带受控资料读取或动态查询的授权上下文：店、团队、品牌、修订与时间。
type Scope struct {
	InvocationID string    `json:"invocation_id"`
	GoalRevision string    `json:"goal_revision"`
	Suite        SuiteRef  `json:"suite"`
	Store        string    `json:"store"`
	Team         string    `json:"team"`
	Brands       []string  `json:"brands,omitempty"`
	At           time.Time `json:"at"`
}

// DocRef 指向固定修订下的总纲或由总纲目录解析出的分篇相对路径。
type DocRef struct {
	Suite SuiteRef `json:"suite"`
	Part  string   `json:"part"`
	Path  string   `json:"path,omitempty"`
}

// DocRequest 发往经授权资料精读服务，附完整 Scope 与预期摘要。
type DocRequest struct {
	Ref            DocRef `json:"ref"`
	Scope          Scope  `json:"scope"`
	ExpectedSHA256 string `json:"expected_sha256,omitempty"`
}

// Doc 是精读服务返回的 SOP 文档；内核会重新计算摘要并与登记值核对。
type Doc struct {
	Ref       DocRef `json:"ref"`
	Content   string `json:"content"`
	SHA256    string `json:"sha256,omitempty"`
	Synthetic bool   `json:"synthetic,omitempty"`
}

// DocReader 接入经授权的资料精读服务，按固定修订读取总纲与必要分篇。
type DocReader interface {
	ReadDoc(ctx context.Context, req DocRequest) (Doc, error)
}

type DocReaderFunc func(ctx context.Context, req DocRequest) (Doc, error)

func (f DocReaderFunc) ReadDoc(ctx context.Context, req DocRequest) (Doc, error) { return f(ctx, req) }

type DocUsage struct {
	Part     string `json:"part"`
	Path     string `json:"path,omitempty"`
	Revision string `json:"revision"`
	SHA256   string `json:"sha256"`
}

// Query 发往经授权动态数据源，附店、团队、品牌、修订、时间与用途。
type Query struct {
	Styles []string `json:"styles,omitempty"`
	Scope
	Currency string `json:"currency"`
	Occasion string `json:"occasion,omitempty"`
	Purpose  string `json:"purpose"` // select 或 review
}

// DataSource 接入经授权的动态数据源，查询本店实时商品、品牌指南与客服组原则。
type DataSource interface {
	Query(ctx context.Context, q Query) (Snapshot, error)
}

type DataSourceFunc func(ctx context.Context, q Query) (Snapshot, error)

func (f DataSourceFunc) Query(ctx context.Context, q Query) (Snapshot, error) { return f(ctx, q) }

// Product 是业务接口返回的一款商品事实；PriceFen/Stock 为 nil 表示未知，不能当作零。
type Product struct {
	Style    string   `json:"style,omitempty"`
	Color    string   `json:"color,omitempty"`
	Size     string   `json:"size,omitempty"`
	Receipt  string   `json:"receipt"`
	Store    string   `json:"store"`
	SKU      string   `json:"sku"`
	Name     string   `json:"name"`
	Brand    string   `json:"brand"`
	Guide    string   `json:"guide"`
	Tags     []string `json:"tags,omitempty"`
	OnSale   bool     `json:"on_sale"`
	Currency string   `json:"currency"`
	PriceFen *int64   `json:"price_fen"`
	Stock    *int     `json:"stock"`
}

type Guide struct {
	Style    string             `json:"style,omitempty"`
	FitBands map[string]FitBand `json:"fit_bands,omitempty"`
	ID       string             `json:"id"`
	Brand    string             `json:"brand"`
	Revision string             `json:"revision,omitempty"`
	SKUs     []string           `json:"skus,omitempty"` // 可选正向约束：仅适用于指定款号
	Tags     []string           `json:"tags,omitempty"` // 可选正向约束：商品须具备全部标签
	Text     string             `json:"text"`
}

// Snapshot 是动态数据源的一次回复；Synthetic=true 默认被拒绝，防止样例当作生产事实。
type Snapshot struct {
	published    bool
	Source       string     `json:"source"`
	Revision     string     `json:"revision,omitempty"`
	SourceDigest string     `json:"source_digest,omitempty"`
	Store        string     `json:"store"`
	Team         string     `json:"team"`
	AsOf         time.Time  `json:"as_of"`
	ExpiresAt    *time.Time `json:"expires_at,omitempty"`
	TeamRule     string     `json:"team_rule"`
	Products     []Product  `json:"products"`
	Guides       []Guide    `json:"guides"`
	Synthetic    bool       `json:"synthetic,omitempty"`
}

// Request 是客服转述并已确认的顾客诉求；仅允许 recommend，其余操作一律拒绝。
type Request struct {
	AllowStockRefresh      bool       `json:"-"`
	Fit                    *FitDemand `json:"fit,omitempty"`
	InvocationID           string     `json:"invocation_id"`
	GoalRevision           string     `json:"goal_revision"`
	Operation              string     `json:"operation,omitempty"`
	Store                  string     `json:"store"`
	RequestedStore         string     `json:"requested_store,omitempty"`
	Team                   string     `json:"team"`
	Brands                 []string   `json:"brands,omitempty"`
	Currency               string     `json:"currency"`
	BudgetFen              *int64     `json:"budget_fen"` // 每件预算上限（分）；nil 表示未知，先追问
	Limit                  int        `json:"limit"`      // 顾客期望推荐款数；<=0 表示未说明
	Occasion               string     `json:"occasion,omitempty"`
	RequireOccasion        bool       `json:"require_occasion,omitempty"` // 缺场合时先追问，不查货
	StrictOccasion         bool       `json:"strict_occasion,omitempty"`  // 严格按场合筛选，不匹配排除且不凑数
	CustomerWords          string     `json:"customer_words,omitempty"`
	DemandExplanation      string     `json:"demand_explanation,omitempty"`       // 经校验的顾客需求解释
	Preferences            []string   `json:"preferences,omitempty"`              // 仅用于排序
	Constraints            []string   `json:"constraints,omitempty"`              // 必须满足的条件，按 Tags 核对
	ExpectedSourceRevision string     `json:"expected_source_revision,omitempty"` // 预期资料修订；漂移时回核实
	ExpectedSourceDigest   string     `json:"expected_source_digest,omitempty"`   // 预期资料摘要；漂移时回核实
}

// ItemFacts 是宿主整理好的单款可信事实摘要，供结构化起草或模型起草参考，
// 仅含已核实的品名、现价、命中标签和适用于本款的品牌指南句。
type ItemFacts struct {
	SKU              string   `json:"sku"`
	Name             string   `json:"name"`
	Brand            string   `json:"brand"`
	PriceFen         int64    `json:"price_fen"`
	PriceText        string   `json:"price_text"`
	MatchedPrefs     []string `json:"matched_preferences,omitempty"`
	MatchedCons      []string `json:"matched_constraints,omitempty"`
	MatchedOccasion  string   `json:"matched_occasion,omitempty"`
	ApplicableGuides []string `json:"applicable_guides,omitempty"`
}

// DraftItemNote 描述结构化草案中单款的表达意图；品名与现价仍由宿主按可信事实渲染。
type DraftItemNote struct {
	SKU       string `json:"sku"`
	UseGuide  bool   `json:"use_guide,omitempty"`
	ExtraNote string `json:"extra_note,omitempty"`
}

// DraftPlan 是优先采用的结构化草案：模型只给允许的过渡句和单款补充，
// 宿主从可信事实渲染最终对客草稿，再执行统一核验。
type DraftPlan struct {
	Opening string          `json:"opening,omitempty"`
	Items   []DraftItemNote `json:"items"`
	Closing string          `json:"closing,omitempty"`
}

// DraftInput 交给可选模型起草函数，不含未入选款、内部回执或他店信息。
type DraftInput struct {
	Request    Request
	Items      []Item
	Facts      []ItemFacts
	TeamRule   string
	ComposeSOP string
}

type ModelDrafter func(ctx context.Context, in DraftInput) (string, error)
type StructuredDrafter func(ctx context.Context, in DraftInput) (DraftPlan, error)

// Deps 注入资料精读服务、动态数据源与可选模型起草/语义解释函数；有意不提供发送或写入能力。
type Deps struct {
	Suite             SuiteRef
	Docs              DocReader
	DocDigests        map[string]string
	EntryPath         string // 默认 customer-service.md
	Source            DataSource
	DemandInterpreter DemandInterpreter // 可选：模型语义解释，结果必须经宿主类型与约束校验
	PlanDrafter       StructuredDrafter // 优先：结构化草案由宿主基于可信事实渲染并核验
	Drafter           ModelDrafter      // 兼容自由文本起草，仍须通过宿主事实与结构核验
	AllowSynthetic    bool              // 默认 false，防止合成样例被当作生产事实
	Now               func() time.Time
}

type Option struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
	Exclusive   bool   `json:"exclusive,omitempty"`
}

type Question struct {
	ID          string   `json:"id"`
	Kind        string   `json:"kind"` // single / multi / text
	Prompt      string   `json:"prompt"`
	Options     []Option `json:"options,omitempty"`
	AllowCustom bool     `json:"allow_custom,omitempty"`
	AllowEmpty  bool     `json:"allow_empty,omitempty"`
	MinSelect   int      `json:"min_select,omitempty"`
	MaxSelect   int      `json:"max_select,omitempty"`
	Purpose     string   `json:"purpose,omitempty"`
}

type Conflict struct {
	Kind    string `json:"kind"`
	SKU     string `json:"sku,omitempty"`
	Receipt string `json:"receipt,omitempty"`
	Detail  string `json:"detail"`
}

type Item struct {
	Product
	Guide  Guide  `json:"guide"`
	Reason string `json:"reason"`
}

type Exclusion struct {
	SKU     string `json:"sku"`
	Receipt string `json:"receipt"`
	Store   string `json:"store,omitempty"`
	Name    string `json:"name"`
	Reason  string `json:"reason"`
}

type Gap struct {
	SKU     string `json:"sku,omitempty"`
	Receipt string `json:"receipt,omitempty"`
	Reason  Reason `json:"reason"`
}

type FitQueryEvidence struct {
	Source       string           `json:"source,omitempty"`
	SourceDigest string           `json:"source_digest,omitempty"`
	ID           string           `json:"id"`
	Purpose      string           `json:"purpose"`
	Revision     string           `json:"revision"`
	AsOf         time.Time        `json:"as_of"`
	Observations []FitObservation `json:"observations"`
}

type Evidence struct {
	StockRefresh      bool               `json:"stock_refresh,omitempty"`
	FitQueries        []FitQueryEvidence `json:"fit_queries,omitempty"`
	FitObservations   []FitObservation   `json:"fit_observations,omitempty"`
	FitProof          string             `json:"fit_proof,omitempty"`
	Source            string             `json:"source"`
	Revision          string             `json:"revision,omitempty"`
	SourceDigest      string             `json:"source_digest,omitempty"`
	Store             string             `json:"store,omitempty"`
	Team              string             `json:"team,omitempty"`
	AsOf              time.Time          `json:"as_of"`
	Synthetic         bool               `json:"synthetic,omitempty"`
	Queries           int                `json:"queries"`
	TeamRule          string             `json:"team_rule,omitempty"`
	DemandExplanation string             `json:"demand_explanation,omitempty"`
	Items             []Item             `json:"items,omitempty"`
	Excluded          []Exclusion        `json:"excluded,omitempty"`
	Gaps              []Gap              `json:"gaps,omitempty"`
	Conflicts         []Conflict         `json:"conflicts,omitempty"`
	Note              string             `json:"note,omitempty"`
}

type Draft struct {
	Text      string   `json:"text"`
	SKUs      []string `json:"skus"`
	Version   int      `json:"version"`
	Digest    string   `json:"digest"`
	Drafter   string   `json:"drafter"` // deterministic 或 model
	Synthetic bool     `json:"synthetic,omitempty"`
	Note      string   `json:"note,omitempty"`
}

type Denial struct {
	Operation string `json:"operation"`
	Code      Reason `json:"code"`
}

type Withdrawal struct {
	Source   string `json:"source,omitempty"`
	Revision string `json:"revision,omitempty"`
	SKU      string `json:"sku"`
	Receipt  string `json:"receipt"`
	Reason   Reason `json:"reason"`
	Detail   string `json:"detail,omitempty"`
}

// ScorePrompt 描述交付后可选的客服评分题，字段与 goalbook.ScoreSpec 对齐，持久化由宿主负责。
type ScorePrompt struct {
	QuestionID      string            `json:"question_id"`
	Prompt          string            `json:"prompt"`
	Min             float64           `json:"min"`
	Max             float64           `json:"max"`
	Step            float64           `json:"step"`
	AllowSkip       bool              `json:"allow_skip"`
	Labels          map[string]string `json:"labels,omitempty"`
	RaterKind       string            `json:"rater_kind"`
	InvocationID    string            `json:"invocation_id,omitempty"`
	GoalRevision    string            `json:"goal_revision,omitempty"`
	DeliveryDigest  string            `json:"delivery_digest,omitempty"`
	DeliveryVersion int               `json:"delivery_version,omitempty"`
}

// UserFeedback 是经校验的客服评分载体，显式区分跳过、0 分与非法值，供上层写入 goalbook。
type UserFeedback struct {
	QuestionID      string    `json:"question_id"`
	InvocationID    string    `json:"invocation_id"`
	GoalRevision    string    `json:"goal_revision"`
	DeliveryDigest  string    `json:"delivery_digest"`
	DeliveryVersion int       `json:"delivery_version"`
	RaterKind       string    `json:"rater_kind"`
	RaterID         string    `json:"rater_id,omitempty"`
	Skipped         bool      `json:"skipped"`
	Value           *float64  `json:"value,omitempty"`
	Min             float64   `json:"min"`
	Max             float64   `json:"max"`
	Step            float64   `json:"step"`
	ScaleLabel      string    `json:"scale_label,omitempty"`
	Comment         string    `json:"comment,omitempty"`
	RecordedAt      time.Time `json:"recorded_at"`
}

// Result 是一次请求的完整交付：草稿与内部依据分离，失败时不残留旧草稿。
type Result struct {
	Status       Status       `json:"status"`
	Reason       Reason       `json:"reason,omitempty"`
	Summary      string       `json:"summary"`
	InvocationID string       `json:"invocation_id"`
	GoalRevision string       `json:"goal_revision"`
	Suite        SuiteRef     `json:"suite"`
	Ask          *Question    `json:"ask,omitempty"`
	Draft        *Draft       `json:"draft,omitempty"`
	Evidence     *Evidence    `json:"evidence,omitempty"`
	Denied       *Denial      `json:"denied,omitempty"`
	SOP          []DocUsage   `json:"sop,omitempty"`
	Withdrawn    []Withdrawal `json:"withdrawn,omitempty"`
	Sent         bool         `json:"sent"`   // 恒为 false：无发送能力
	Writes       int          `json:"writes"` // 恒为 0：无业务写入能力
}

// Receipts 返回已复核通过并入选的商品回执；非草稿态为空。
func (r Result) Receipts() []string {
	if r.Status != StatusDraft || r.Evidence == nil {
		return nil
	}
	out := make([]string, len(r.Evidence.Items))
	for i, it := range r.Evidence.Items {
		out[i] = it.Receipt
	}
	return out
}

// ScorePrompt 在草稿交付后返回可选评分题；其余状态返回 nil。
func (r Result) ScorePrompt() *ScorePrompt {
	if r.Status != StatusDraft || r.Draft == nil {
		return nil
	}
	return &ScorePrompt{
		QuestionID: "presales_draft_helpfulness", Prompt: "这份草稿对接待有多大帮助？",
		Min: 1, Max: 5, Step: 1, AllowSkip: true,
		Labels:    map[string]string{"1": "没有帮助", "2": "帮助较小", "3": "一般", "4": "有帮助", "5": "很有帮助"},
		RaterKind: RaterCustomerService, InvocationID: r.InvocationID, GoalRevision: r.GoalRevision,
		DeliveryDigest: r.Draft.Digest, DeliveryVersion: r.Draft.Version,
	}
}

// Record 校验客服打分或跳过动作并生成可对接 goalbook 的评分记录。
// 显式区分跳过（skipped=true, value=nil）、未填写（skipped=false, value=nil）与 0/越界等无效值。
func (p ScorePrompt) Record(raterID string, value *float64, skipped bool, comment string, at time.Time) (UserFeedback, error) {
	if skipped {
		if !p.AllowSkip || value != nil {
			return UserFeedback{}, errors.New("跳过评分状态非法")
		}
	} else if value == nil {
		return UserFeedback{}, errors.New("未填写评分；若需跳过请显式设置 skipped=true")
	} else if err := p.ValidateScore(value); err != nil {
		return UserFeedback{}, err
	}
	if at.IsZero() {
		at = time.Now()
	}
	fb := UserFeedback{
		QuestionID: p.QuestionID, InvocationID: p.InvocationID, GoalRevision: p.GoalRevision,
		DeliveryDigest: p.DeliveryDigest, DeliveryVersion: p.DeliveryVersion,
		RaterKind: p.RaterKind, RaterID: strings.TrimSpace(raterID),
		Skipped: skipped, Min: p.Min, Max: p.Max, Step: p.Step,
		Comment: strings.TrimSpace(comment), RecordedAt: at,
	}
	if value != nil {
		v := *value
		fb.Value = &v
		if math.Abs(v-math.Round(v)) <= 1e-9 {
			fb.ScaleLabel = p.Labels[strconv.FormatInt(int64(math.Round(v)), 10)]
		}
	}
	return fb, nil
}

// ValidateScore 校验单个分值是否落在 [Min,Max] 且符合步长；nil 表示跳过。
func (p ScorePrompt) ValidateScore(v *float64) error {
	if v == nil {
		if !p.AllowSkip {
			return errors.New("评分不可跳过")
		}
		return nil
	}
	if math.IsNaN(*v) || math.IsInf(*v, 0) || *v < p.Min || *v > p.Max {
		return errors.New("评分无效或超出量表范围")
	}
	if p.Step > 0 {
		if steps := (*v - p.Min) / p.Step; math.Abs(steps-math.Round(steps)) > 1e-9 {
			return errors.New("评分不符合步长")
		}
	}
	return nil
}
