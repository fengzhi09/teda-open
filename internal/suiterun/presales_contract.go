package suiterun

import (
	"context"

	"teda/internal/goalbook"
	"teda/internal/presales"
)

// 客服套件受信提问主题（均受 goalbook.AskInput.TrustedHost 保护，不可由普通对话或外部伪造）。
const (
	PresalesCurrencySubject   = "suite:teda/customer-service:2:currency"
	PresalesLimitSubject      = "suite:teda/customer-service:2:limit"
	PresalesOccasionSubject   = "suite:teda/customer-service:2:occasion"
	PresalesPreferenceSubject = "suite:teda/customer-service:2:preferences"
	PresalesConstraintSubject = "suite:teda/customer-service:2:constraints"
	PresalesScoreSubject      = "suite:teda/customer-service:2:score"
)

// PresalesClarifyOptions 允许宿主根据授权目录动态注入单选/多选候选，避免硬编码单店模板。
type PresalesClarifyOptions struct {
	BudgetOptions     []goalbook.QuestionOption
	CurrencyOptions   []goalbook.QuestionOption
	OccasionOptions   []goalbook.QuestionOption
	PreferenceOptions []goalbook.QuestionOption
}

// PresalesAnswerInput 描述在原目标上回答待答问题（单选/多选/自由文本/评分）的请求。
type PresalesAnswerInput struct {
	CommandID            string
	GoalID               string
	QuestionID           string
	ExpectedRevision     uint64
	ExpectedGoalRevision uint64
	QuestionRevision     uint64
	Actor                string
	SelectedIDs          []string
	UseCustom            bool
	CustomText           string
	Text                 string
	Skipped              bool
	ScoreValue           *float64
	ScoreComment         string
	Canceled             bool
}

// PresalesReopenInput 描述在待审或评分后在同一原目标上重开的请求。
// 严禁另建新目标续跑：历史交付、依据与评分均保留在原目标上。
type PresalesReopenInput struct {
	CommandID           string
	GoalID              string
	ExpectedRevision    uint64
	Reason              string
	Objective           *string
	Constraints         []string
	ReplaceConstraints  bool
	WithdrawActiveDraft bool
}

// PresalesVerifyDeliveryInput 描述对已有待审草稿执行实时事实与版本漂移复核的请求。
type PresalesVerifyDeliveryInput struct {
	CommandID        string
	GoalID           string
	DeliveryID       string // 留空则核查目标最新的客服草稿（不自动回退更早版本）
	ExpectedRevision uint64
	Scope            presales.AuthorizedScope
	// ReadOnly 为 true 时仅执行只读实时复核（核查店铺授权、时效、版本、价格、库存与话术一致性），
	// 绝不向 goalbook 写入 WithdrawDelivery 或改写原交付及验收历史。
	ReadOnly bool
}

// PresalesDeliveryCheckResult 描述待审草稿复核结果；变价、缺货、过期、版本漂移或撤权时自动撤回旧稿。
type PresalesDeliveryCheckResult struct {
	GoalID          string
	DeliveryID      string
	DeliveryVersion int
	Valid           bool
	Withdrawn       bool
	Reason          presales.Reason
	Summary         string
	CurrentRevision string
	PriorRevision   string
	Conflicts       []presales.Conflict
	Revision        uint64
}

// PresalesWorkflow 是提供给后端与调度层的稳定客服业务与流程契约：
//   - Execute: 按授权店铺、正式/显式演示资料与结构化顾客条件执行澄清、取证、选款、起草与复核；
//   - AnswerAndContinue: 回答当前目标的 ask_user（单选/多选/自由文本/评分）并在原目标续跑；评分不触发发送或自动重跑；
//   - Reopen: 待审核或评分后在同一原目标重开并可选调整需求，保留全部历史交付、依据与评分；
//   - VerifyDelivery: 实时复核待审草稿是否因变价、缺货、过期、版本漂移或撤权而失效，失效则撤回旧稿。
type PresalesWorkflow interface {
	Execute(ctx context.Context, st *goalbook.Store, g goalbook.Goal, cmdID string, opts PresalesOptions, provider PresalesDepsProvider) (Outcome, error)
	AnswerAndContinue(ctx context.Context, st *goalbook.Store, ans PresalesAnswerInput, continueCmdID string, opts PresalesOptions, provider PresalesDepsProvider) (goalbook.Goal, *Outcome, error)
	Reopen(ctx context.Context, st *goalbook.Store, in PresalesReopenInput) (goalbook.Goal, error)
	VerifyDelivery(ctx context.Context, st *goalbook.Store, in PresalesVerifyDeliveryInput, provider PresalesDepsProvider) (PresalesDeliveryCheckResult, error)
}

// PresalesService 是 PresalesWorkflow 的默认无状态实现。
type PresalesService struct{}

var _ PresalesWorkflow = (*PresalesService)(nil)

// NewPresalesService 构造客服业务与流程服务实例。
func NewPresalesService() *PresalesService {
	return &PresalesService{}
}

// Execute 执行一次客服推荐或澄清流程。
func (s *PresalesService) Execute(ctx context.Context, st *goalbook.Store, g goalbook.Goal, cmdID string, opts PresalesOptions, provider PresalesDepsProvider) (Outcome, error) {
	return RunPresalesWithOptions(ctx, st, g, cmdID, opts, provider)
}

// AnswerAndContinue 回答当前目标的 ask_user 并在原目标续跑；评分题仅记录评分，不触发发送或自动重跑。
func (s *PresalesService) AnswerAndContinue(ctx context.Context, st *goalbook.Store, ans PresalesAnswerInput, continueCmdID string, opts PresalesOptions, provider PresalesDepsProvider) (goalbook.Goal, *Outcome, error) {
	return answerAndContinuePresales(ctx, st, ans, continueCmdID, opts, provider)
}

// Reopen 在待审或评分后于同一原目标上重开并可选更新顾客条件，保留全部历史交付、依据与评分。
func (s *PresalesService) Reopen(ctx context.Context, st *goalbook.Store, in PresalesReopenInput) (goalbook.Goal, error) {
	return reopenPresalesGoal(ctx, st, in)
}

// VerifyDelivery 实时复核已有待审草稿是否因变价、缺货、过期、版本漂移或撤权而失效；失效即撤回旧稿。
func (s *PresalesService) VerifyDelivery(ctx context.Context, st *goalbook.Store, in PresalesVerifyDeliveryInput, provider PresalesDepsProvider) (PresalesDeliveryCheckResult, error) {
	return verifyPresalesDelivery(ctx, st, in, provider)
}
