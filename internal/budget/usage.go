package budget

import (
	"encoding/json"
	"errors"
	"math"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

var (
	ErrInvalidRecord  = errors.New("budget: 核算记录无效")
	ErrRecordConflict = errors.New("budget: 核算记录标识冲突")
)

const (
	ledgerVersion = 1
	maxIDLen      = 128
	maxLabelLen   = 256
	tokensPerUnit = int64(1_000_000)
)

// Model 区分请求模型、实际模型和用户选定的计价参照。
// 三个名称只用于核算，不切换实际模型。
type Model struct {
	Requested string `json:"requested,omitempty"`
	Actual    string `json:"actual,omitempty"`
	Pricing   string `json:"pricing,omitempty"`
}

// Validate 拒绝含控制字符或过长的模型名；允许为空。
func (m Model) Validate() error {
	if !validLabel(m.Requested, maxLabelLen) || !validLabel(m.Actual, maxLabelLen) || !validLabel(m.Pricing, maxLabelLen) {
		return ErrInvalidRecord
	}
	return nil
}

// PriceRevision 是一次单价修订。单价使用百万分之一货币单位，0 表示未填写。
// ID 标识修订，Source 与 EffectiveAt 说明来源与生效时间。
type PriceRevision struct {
	ID          string    `json:"id,omitempty"`
	Currency    string    `json:"currency,omitempty"`
	InputRate   int64     `json:"inputRate,omitempty"`
	OutputRate  int64     `json:"outputRate,omitempty"`
	Source      string    `json:"source,omitempty"`
	EffectiveAt time.Time `json:"effectiveAt"`
}

// Known 报告输入价、输出价和币种是否齐全。
func (p PriceRevision) Known() bool {
	return p.Currency != "" && p.InputRate > 0 && p.OutputRate > 0
}

func (p PriceRevision) isZero() bool {
	return p.ID == "" && p.Currency == "" && p.InputRate == 0 && p.OutputRate == 0 && p.Source == "" && p.EffectiveAt.IsZero()
}

// Validate 拒绝负价格、非法币种、缺失的修订标识以及缺失的价格来源或生效时间。
func (p PriceRevision) Validate() error {
	if p.isZero() {
		return nil
	}
	if !validID(p.ID) {
		return ErrInvalidRecord
	}
	if !validLabel(p.Source, maxLabelLen) {
		return ErrInvalidRecord
	}
	if p.InputRate < 0 || p.OutputRate < 0 {
		return ErrInvalidRecord
	}
	if p.Currency != "" && !validCurrency(p.Currency) {
		return ErrInvalidRecord
	}
	if p.InputRate > 0 || p.OutputRate > 0 {
		if p.Currency == "" || strings.TrimSpace(p.Source) == "" || p.EffectiveAt.IsZero() {
			return ErrInvalidRecord
		}
	}
	return nil
}

// PriceRevisionFromSettings 把用户参考设置转换为单价修订，供托管运行记录使用。
// ID、Source 与 EffectiveAt 由调用方提供；设置无效或价格元数据缺失时返回错误。
func PriceRevisionFromSettings(settings Settings, id, source string, effectiveAt time.Time) (PriceRevision, error) {
	if err := settings.Validate(); err != nil {
		return PriceRevision{}, err
	}
	p := PriceRevision{
		ID:          id,
		Currency:    settings.Currency,
		InputRate:   settings.InputRate,
		OutputRate:  settings.OutputRate,
		Source:      source,
		EffectiveAt: effectiveAt,
	}
	if err := p.Validate(); err != nil {
		return PriceRevision{}, err
	}
	return p, nil
}

// TokenEvidenceKind 标明 Token 数据的证据类型。
// 只有 Receipt 表示来自本次调用的可信回执；上下文窗口占用、最大窗口和事件数不能算作消耗。
type TokenEvidenceKind string

const (
	EvidenceReceipt      TokenEvidenceKind = "receipt"
	EvidenceUnknown      TokenEvidenceKind = "unknown"
	EvidenceContextUsage TokenEvidenceKind = "context_window"
	EvidenceMaxWindow    TokenEvidenceKind = "max_window"
	EvidenceEventCount   TokenEvidenceKind = "event_count"
)

// Tokens 是一次调用的 Token 证据或未知原因。
// 只有 Kind == EvidenceReceipt 且 Known == true 的记录才能计入已知参考金额。
type Tokens struct {
	Count  int64             `json:"count"`
	Known  bool              `json:"known"`
	Kind   TokenEvidenceKind `json:"kind"`
	Source string            `json:"source,omitempty"`
	Reason string            `json:"reason,omitempty"`
}

// KnownTokens 构造来自可信回执的确切本次用量。source 说明证据来源。
func KnownTokens(count int64, source string) Tokens {
	return Tokens{Count: count, Known: true, Kind: EvidenceReceipt, Source: source}
}

// UnknownTokens 构造未知用量；reason 说明缺项。
func UnknownTokens(reason string) Tokens {
	return Tokens{Kind: EvidenceUnknown, Reason: reason}
}

// NonReceiptTokens 记录非本次消耗证据（如上下文窗口占用、最大窗口或事件数）。
// 这类记录保持 Known == false，不会按零元或窗口大小参与计费。
func NonReceiptTokens(kind TokenEvidenceKind, source, reason string) Tokens {
	return Tokens{Kind: kind, Source: source, Reason: reason}
}

// Validate 拒绝负用量、非回执冒充已知消耗、缺失证据来源或缺失未知原因。
func (t Tokens) Validate() error {
	if t.Count < 0 {
		return ErrInvalidRecord
	}
	if !validLabel(t.Source, maxLabelLen) || !validLabel(t.Reason, maxLabelLen) {
		return ErrInvalidRecord
	}
	switch t.Kind {
	case EvidenceReceipt:
		if !t.Known || t.Reason != "" || strings.TrimSpace(t.Source) == "" {
			return ErrInvalidRecord
		}
		return nil
	case EvidenceUnknown:
		if t.Known || t.Count != 0 || strings.TrimSpace(t.Reason) == "" {
			return ErrInvalidRecord
		}
		return nil
	case EvidenceContextUsage, EvidenceMaxWindow, EvidenceEventCount:
		if t.Known || t.Count != 0 || strings.TrimSpace(t.Reason) == "" {
			return ErrInvalidRecord
		}
		return nil
	default:
		return ErrInvalidRecord
	}
}

// Usage 是一次尝试的输入、输出用量证据。
type Usage struct {
	Input  Tokens `json:"input"`
	Output Tokens `json:"output"`
}

// Validate 同时校验输入和输出证据。
func (u Usage) Validate() error {
	if err := u.Input.Validate(); err != nil {
		return err
	}
	return u.Output.Validate()
}

// ExactAmount 是精确参考金额（不擅自舍弃低于百万分之一的尾数）。
// 精确值为 Micros + NanoMicros / 1_000_000 百万分之一货币单位（即 1e-12 货币单位精度）。
// CeilMicros 是向上取整到百万分之一货币单位的金额，用于与单价/免提醒阈值比较。
type ExactAmount struct {
	Micros     int64  `json:"micros,omitempty"`
	NanoMicros int64  `json:"nanoMicros,omitempty"`
	Currency   string `json:"currency,omitempty"`
	Known      bool   `json:"known"`
	Reason     string `json:"reason,omitempty"`
}

// CeilMicros 返回向上取整后的百万分之一货币单位值；未知金额返回 0 和 false。
func (a ExactAmount) CeilMicros() (int64, bool, error) {
	if !a.Known {
		return 0, false, nil
	}
	if a.NanoMicros == 0 {
		return a.Micros, true, nil
	}
	v, err := checkedAdd(a.Micros, 1)
	if err != nil {
		return 0, false, err
	}
	return v, true, nil
}

// LessOrEqualMicros 判断已知精确金额是否不超过 limit（单位：百万分之一货币单位）。
// 未知金额、非法金额或负阈值一律返回 false。
func (a ExactAmount) LessOrEqualMicros(limit int64) bool {
	if !a.Known || limit < 0 || a.Micros < 0 || a.NanoMicros < 0 || a.NanoMicros >= tokensPerUnit {
		return false
	}
	if a.Micros < limit {
		return true
	}
	return a.Micros == limit && a.NanoMicros == 0
}

// Validate 要求已知金额带合法币种且尾数在 [0, 999_999]，未知金额带原因且数值为零。
func (a ExactAmount) Validate() error {
	if !validLabel(a.Currency, maxLabelLen) || !validLabel(a.Reason, maxLabelLen) {
		return ErrInvalidRecord
	}
	if a.Known {
		if a.Micros < 0 || a.NanoMicros < 0 || a.NanoMicros >= tokensPerUnit || a.Reason != "" || !validCurrency(a.Currency) {
			return ErrInvalidRecord
		}
		return nil
	}
	if a.Micros != 0 || a.NanoMicros != 0 || strings.TrimSpace(a.Reason) == "" {
		return ErrInvalidRecord
	}
	if a.Currency != "" && !validCurrency(a.Currency) {
		return ErrInvalidRecord
	}
	return nil
}

// PreEstimate 是发出前的单次预估，只保存估算值，不参与实际用量合计。
type PreEstimate struct {
	InputTokens  int64       `json:"inputTokens"`
	OutputTokens int64       `json:"outputTokens"`
	Amount       ExactAmount `json:"amount"`
}

// Validate 拒绝负 Token 和非法金额。
func (e PreEstimate) Validate() error {
	if e.InputTokens < 0 || e.OutputTokens < 0 {
		return ErrInvalidRecord
	}
	return e.Amount.Validate()
}

// PreEstimateFromQuote 把单轮 Estimate 返回的 Quote 转为可记录的 PreEstimate。
func PreEstimateFromQuote(settings Settings, quote Quote) (PreEstimate, error) {
	if err := settings.Validate(); err != nil {
		return PreEstimate{}, err
	}
	if quote.InputTokens < 0 || quote.OutputTokens < 0 || quote.Amount < 0 {
		return PreEstimate{}, ErrInvalidRecord
	}
	return PreEstimateFromTokens(settings, int64(quote.InputTokens), int64(quote.OutputTokens))
}

// PreEstimateFromTokens 按参考设置和明确的 Token 数生成单次预估。
// 预估只用于发出前提示，不参与实际用量合计。
func PreEstimateFromTokens(settings Settings, inputTokens, outputTokens int64) (PreEstimate, error) {
	if err := settings.Validate(); err != nil {
		return PreEstimate{}, err
	}
	if inputTokens < 0 || outputTokens < 0 {
		return PreEstimate{}, ErrInvalidRecord
	}
	amount := ExactAmount{}
	switch {
	case strings.TrimSpace(settings.Model) == "":
		amount.Currency = settings.Currency
		amount.Reason = "缺少参考模型"
	case settings.InputRate <= 0 || settings.OutputRate <= 0:
		amount.Currency = settings.Currency
		amount.Reason = "缺少价格"
	default:
		micros, nanos, err := exactReferenceAmount(inputTokens, outputTokens, settings.InputRate, settings.OutputRate)
		if err != nil {
			return PreEstimate{}, err
		}
		amount = ExactAmount{Micros: micros, NanoMicros: nanos, Currency: settings.Currency, Known: true}
	}
	return PreEstimate{InputTokens: inputTokens, OutputTokens: outputTokens, Amount: amount}, nil
}

// Attempt 是一次模型调用的核算记录，可直接嵌入 taskruntime 运行记录并 JSON 往返。
// GoalID、RunID、PhaseID 与 ID 分别标明目标、运行、阶段和尝试；
// ParentAttemptID 标明父尝试，Covers 标明用量已包含的子尝试，汇总时不重复计费。
// 重试使用新的 ID，彼此独立计费。不包含原始文本或密钥字段。
type Attempt struct {
	ID              string        `json:"id"`
	GoalID          string        `json:"goalId"`
	RunID           string        `json:"runId"`
	PhaseID         string        `json:"phaseId"`
	ParentAttemptID string        `json:"parentAttemptId,omitempty"`
	Covers          []string      `json:"covers,omitempty"`
	Model           Model         `json:"model"`
	Provider        string        `json:"provider,omitempty"`
	Price           PriceRevision `json:"price"`
	Usage           Usage         `json:"usage"`
	ContextTokens   *int64        `json:"contextTokens,omitempty"`
	WindowTokens    *int64        `json:"windowTokens,omitempty"`
	Estimate        *PreEstimate  `json:"estimate,omitempty"`
	StartedAt       time.Time     `json:"startedAt"`
	EndedAt         *time.Time    `json:"endedAt,omitempty"`
}

// Validate 校验标识、父子关系、模型、价格、用量和时间区间。
func (a Attempt) Validate() error {
	if !validID(a.ID) || !validID(a.GoalID) || !validID(a.RunID) || !validID(a.PhaseID) {
		return ErrInvalidRecord
	}
	if a.ParentAttemptID != "" && (!validID(a.ParentAttemptID) || a.ParentAttemptID == a.ID) {
		return ErrInvalidRecord
	}
	if err := a.Model.Validate(); err != nil {
		return err
	}
	if a.Provider != "" && !validLabel(a.Provider, maxLabelLen) {
		return ErrInvalidRecord
	}
	if err := a.Price.Validate(); err != nil {
		return err
	}
	if err := a.Usage.Validate(); err != nil {
		return err
	}
	if a.ContextTokens != nil && *a.ContextTokens < 0 {
		return ErrInvalidRecord
	}
	if a.WindowTokens != nil && *a.WindowTokens < 0 {
		return ErrInvalidRecord
	}
	if a.ContextTokens != nil && a.WindowTokens != nil && *a.ContextTokens > *a.WindowTokens {
		return ErrInvalidRecord
	}
	if a.Estimate != nil {
		if err := a.Estimate.Validate(); err != nil {
			return err
		}
	}
	if a.StartedAt.IsZero() {
		return ErrInvalidRecord
	}
	if a.EndedAt != nil && a.EndedAt.Before(a.StartedAt) {
		return ErrInvalidRecord
	}
	seen := make(map[string]struct{}, len(a.Covers))
	for _, id := range a.Covers {
		if !validID(id) || id == a.ID {
			return ErrInvalidRecord
		}
		if _, ok := seen[id]; ok {
			return ErrInvalidRecord
		}
		seen[id] = struct{}{}
	}
	return nil
}

// Actual 按可信回执用量和单价修订计算参考额。
// 未知用量、非回执证据、缺失计价模型、缺失价格或币种时返回未知金额，绝不当作零元。
func (a Attempt) Actual() (ExactAmount, error) {
	if !a.Usage.Input.Known {
		return ExactAmount{Currency: a.Price.Currency, Reason: "输入用量未知：" + a.Usage.Input.Reason}, nil
	}
	if !a.Usage.Output.Known {
		return ExactAmount{Currency: a.Price.Currency, Reason: "输出用量未知：" + a.Usage.Output.Reason}, nil
	}
	if strings.TrimSpace(a.Model.Pricing) == "" {
		return ExactAmount{Currency: a.Price.Currency, Reason: "缺少计价参照模型"}, nil
	}
	if a.Price.Currency == "" {
		return ExactAmount{Reason: "缺少币种"}, nil
	}
	if a.Price.InputRate <= 0 || a.Price.OutputRate <= 0 {
		return ExactAmount{Currency: a.Price.Currency, Reason: "缺少价格"}, nil
	}
	micros, nanos, err := exactReferenceAmount(a.Usage.Input.Count, a.Usage.Output.Count, a.Price.InputRate, a.Price.OutputRate)
	if err != nil {
		return ExactAmount{}, err
	}
	return ExactAmount{Micros: micros, NanoMicros: nanos, Currency: a.Price.Currency, Known: true}, nil
}

// Ledger 是可序列化的核算记录集合，可直接嵌入任务运行记录。
// Add 对同一记录幂等（事件重放不重算），对同一标识的不同记录返回 ErrRecordConflict。
// Ledger 不加锁，并发访问由调用方串行化。
type Ledger struct {
	attempts []Attempt
	index    map[string]int
}

// NewLedger 返回空账本。
func NewLedger() *Ledger {
	return &Ledger{index: make(map[string]int)}
}

// Len 返回记录数。
func (l *Ledger) Len() int {
	if l == nil {
		return 0
	}
	return len(l.attempts)
}

// Get 按 ID 查找记录副本。
func (l *Ledger) Get(id string) (Attempt, bool) {
	if l == nil || l.index == nil {
		return Attempt{}, false
	}
	idx, ok := l.index[id]
	if !ok {
		return Attempt{}, false
	}
	return cloneAttempt(l.attempts[idx]), true
}

// Add 加入一条记录。相同标识且内容一致时幂等，内容冲突时返回 ErrRecordConflict。
// 校验父子覆盖无环。
func (l *Ledger) Add(a Attempt) error {
	if l == nil {
		return ErrInvalidRecord
	}
	if err := a.Validate(); err != nil {
		return err
	}
	if l.index == nil {
		l.index = make(map[string]int)
	}
	if idx, ok := l.index[a.ID]; ok {
		if sameAttempt(l.attempts[idx], a) {
			return nil
		}
		return ErrRecordConflict
	}
	// 校验父子覆盖无环，允许同一 Goal 内跨运行显式覆盖去重，但严格拒绝跨 Goal 覆盖。
	if l.wouldCreateCycle(a) {
		return ErrRecordConflict
	}
	if a.ParentAttemptID != "" {
		if pidx, ok := l.index[a.ParentAttemptID]; ok {
			parent := l.attempts[pidx]
			if parent.GoalID != a.GoalID {
				return ErrInvalidRecord
			}
		}
	}
	for _, cid := range a.Covers {
		if cidx, ok := l.index[cid]; ok {
			child := l.attempts[cidx]
			if child.GoalID != a.GoalID {
				return ErrInvalidRecord
			}
		}
	}
	for _, existing := range l.attempts {
		if existing.ParentAttemptID == a.ID && existing.GoalID != a.GoalID {
			return ErrInvalidRecord
		}
		for _, cid := range existing.Covers {
			if cid == a.ID && existing.GoalID != a.GoalID {
				return ErrInvalidRecord
			}
		}
	}
	l.index[a.ID] = len(l.attempts)
	l.attempts = append(l.attempts, cloneAttempt(a))
	return nil
}

func (l *Ledger) wouldCreateCycle(next Attempt) bool {
	// 检查 ParentAttemptID 链是否成环
	if next.ParentAttemptID != "" {
		cur := next.ParentAttemptID
		for cur != "" {
			if cur == next.ID {
				return true
			}
			idx, ok := l.index[cur]
			if !ok {
				break
			}
			cur = l.attempts[idx].ParentAttemptID
		}
	}
	// 检查 Covers 图是否成环（包括经由已有节点回到 next.ID）
	if len(next.Covers) > 0 {
		visited := make(map[string]struct{})
		stack := append([]string(nil), next.Covers...)
		for len(stack) > 0 {
			cur := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if cur == next.ID {
				return true
			}
			if _, seen := visited[cur]; seen {
				continue
			}
			visited[cur] = struct{}{}
			if idx, ok := l.index[cur]; ok {
				stack = append(stack, l.attempts[idx].Covers...)
			}
		}
	}
	// 同时检查一个已存在的节点是否已经 covers next.ID，防止通过跨节点或间接链路形成环。
	// 若从 next.Covers 出发能到达 next.ID，上面已经拦住。
	// 另外检查 ParentAttemptID 与 Covers 同时指向导致的自指/反向覆盖（Covers 中不可包含自身祖先）。
	if next.ParentAttemptID != "" && len(next.Covers) > 0 {
		coverSet := make(map[string]struct{}, len(next.Covers))
		for _, id := range next.Covers {
			coverSet[id] = struct{}{}
		}
		cur := next.ParentAttemptID
		for cur != "" {
			if _, bad := coverSet[cur]; bad {
				return true
			}
			idx, ok := l.index[cur]
			if !ok {
				break
			}
			cur = l.attempts[idx].ParentAttemptID
		}
	}
	return false
}

// Attempts 返回记录的深拷贝快照。
func (l *Ledger) Attempts() []Attempt {
	if l == nil || len(l.attempts) == 0 {
		return nil
	}
	out := make([]Attempt, len(l.attempts))
	for i := range l.attempts {
		out[i] = cloneAttempt(l.attempts[i])
	}
	return out
}

// Filter 选择目标、运行或阶段；空字符串表示不限。
type Filter struct {
	GoalID  string `json:"goalId,omitempty"`
	RunID   string `json:"runId,omitempty"`
	PhaseID string `json:"phaseId,omitempty"`
}

// Validate 拒绝非法标识。
func (f Filter) Validate() error {
	if f.GoalID != "" && !validID(f.GoalID) {
		return ErrInvalidRecord
	}
	if f.RunID != "" && !validID(f.RunID) {
		return ErrInvalidRecord
	}
	if f.PhaseID != "" && !validID(f.PhaseID) {
		return ErrInvalidRecord
	}
	return nil
}

func (f Filter) matches(a Attempt) bool {
	return (f.GoalID == "" || f.GoalID == a.GoalID) &&
		(f.RunID == "" || f.RunID == a.RunID) &&
		(f.PhaseID == "" || f.PhaseID == a.PhaseID)
}

// CurrencyTotal 是单一币种的合计；分清已知精确额、覆盖是否完整以及缺口原因。
// 不把跨币种金额相加，也不擅自舍弃微额。
type CurrencyTotal struct {
	Currency        string   `json:"currency,omitempty"`
	Attempts        int      `json:"attempts"`
	KnownAttempts   int      `json:"knownAttempts"`
	UnknownAttempts int      `json:"unknownAttempts"`
	KnownMicros     int64    `json:"knownMicros"`
	KnownNanoMicros int64    `json:"knownNanoMicros,omitempty"`
	InputTokens     int64    `json:"inputTokens"`
	OutputTokens    int64    `json:"outputTokens"`
	Complete        bool     `json:"complete"`
	Reasons         []string `json:"reasons,omitempty"`
}

// CeilKnownMicros 返回已知合计金额向上取整后的百万分之一货币单位值。
func (t CurrencyTotal) CeilKnownMicros() (int64, error) {
	if t.KnownNanoMicros == 0 {
		return t.KnownMicros, nil
	}
	return checkedAdd(t.KnownMicros, 1)
}

// Exempt 判断已知参考额是否可走小额免提醒。
// 仅当全部计费尝试均已知（无缺口）、至少有一次已知尝试、币种有效且精确金额 <= limit 时返回 true。
func (t CurrencyTotal) Exempt(limit int64) bool {
	if limit < 0 || !t.Complete || t.KnownAttempts == 0 || t.UnknownAttempts > 0 || !validCurrency(t.Currency) {
		return false
	}
	if t.KnownMicros < limit {
		return true
	}
	return t.KnownMicros == limit && t.KnownNanoMicros == 0
}

// ModelKey 标识模型与提供方维度，保留请求、实际、计价三个模型名。
type ModelKey struct {
	Provider       string `json:"provider,omitempty"`
	RequestedModel string `json:"requestedModel,omitempty"`
	ActualModel    string `json:"actualModel,omitempty"`
	PricingModel   string `json:"pricingModel,omitempty"`
}

// ModelRollup 是按模型与币种的汇总。
type ModelRollup struct {
	ModelKey
	CurrencyTotal
}

// PhaseRollup 是按目标、运行、阶段与币种的汇总。
type PhaseRollup struct {
	GoalID  string `json:"goalId"`
	RunID   string `json:"runId"`
	PhaseID string `json:"phaseId"`
	CurrencyTotal
}

// GoalRollup 是按目标与币种的汇总。
type GoalRollup struct {
	GoalID string `json:"goalId"`
	CurrencyTotal
}

// EstimateRollup 单独汇总发出前的单次预估（不与实际回执金额混算）。
type EstimateRollup struct {
	Currency        string   `json:"currency,omitempty"`
	Estimates       int      `json:"estimates"`
	KnownEstimates  int      `json:"knownEstimates"`
	UnknownEstimate int      `json:"unknownEstimates"`
	KnownMicros     int64    `json:"knownMicros"`
	KnownNanoMicros int64    `json:"knownNanoMicros,omitempty"`
	InputTokens     int64    `json:"inputTokens"`
	OutputTokens    int64    `json:"outputTokens"`
	Complete        bool     `json:"complete"`
	Reasons         []string `json:"reasons,omitempty"`
}

// Summary 是筛选范围内的多维业务核算结果。
// 按模型、阶段、目标各币种分开合计，并分清已知部分、统计缺口和被父记录覆盖的子记录。
// 预估单独列在 Estimates，不并入实际回执总额。
type Summary struct {
	Attempts        int              `json:"attempts"`
	BillableCount   int              `json:"billableCount"`
	CoveredAttempts int              `json:"coveredAttempts"`
	MissingCovers   []string         `json:"missingCovers,omitempty"`
	ByCurrency      []CurrencyTotal  `json:"byCurrency,omitempty"`
	ByModel         []ModelRollup    `json:"byModel,omitempty"`
	ByPhase         []PhaseRollup    `json:"byPhase,omitempty"`
	ByGoal          []GoalRollup     `json:"byGoal,omitempty"`
	Estimates       []EstimateRollup `json:"estimates,omitempty"`
}

// Exempt 判断整体筛选结果是否满足单币种小额免提醒条件。
// 跨币种、存在任何未知记录、无计费记录或超限时返回 false。
func (s Summary) Exempt(currency string, limit int64) bool {
	if !validCurrency(currency) || limit < 0 || s.BillableCount == 0 || len(s.ByCurrency) != 1 {
		return false
	}
	tot := s.ByCurrency[0]
	return tot.Currency == currency && tot.Exempt(limit)
}

type currencyAcc struct {
	total   CurrencyTotal
	reasons map[string]struct{}
}

func (a *currencyAcc) addActual(actual ExactAmount, usage Usage) error {
	a.total.Attempts++
	if actual.Known {
		a.total.KnownAttempts++
		m, n, err := addExact(a.total.KnownMicros, a.total.KnownNanoMicros, actual.Micros, actual.NanoMicros)
		if err != nil {
			return err
		}
		a.total.KnownMicros = m
		a.total.KnownNanoMicros = n
		inTok, err := checkedAdd(a.total.InputTokens, usage.Input.Count)
		if err != nil {
			return err
		}
		outTok, err := checkedAdd(a.total.OutputTokens, usage.Output.Count)
		if err != nil {
			return err
		}
		a.total.InputTokens = inTok
		a.total.OutputTokens = outTok
		return nil
	}
	a.total.UnknownAttempts++
	if actual.Reason != "" {
		a.reasons[actual.Reason] = struct{}{}
	}
	return nil
}

func (a *currencyAcc) finalize() CurrencyTotal {
	out := a.total
	out.Complete = out.Attempts > 0 && out.UnknownAttempts == 0 && validCurrency(out.Currency)
	if len(a.reasons) > 0 {
		out.Reasons = make([]string, 0, len(a.reasons))
		for r := range a.reasons {
			out.Reasons = append(out.Reasons, r)
		}
		sort.Strings(out.Reasons)
	}
	return out
}

type estimateAcc struct {
	total   EstimateRollup
	reasons map[string]struct{}
}

func (a *estimateAcc) add(est PreEstimate) error {
	a.total.Estimates++
	inTok, err := checkedAdd(a.total.InputTokens, est.InputTokens)
	if err != nil {
		return err
	}
	outTok, err := checkedAdd(a.total.OutputTokens, est.OutputTokens)
	if err != nil {
		return err
	}
	a.total.InputTokens = inTok
	a.total.OutputTokens = outTok
	if est.Amount.Known {
		a.total.KnownEstimates++
		m, n, err := addExact(a.total.KnownMicros, a.total.KnownNanoMicros, est.Amount.Micros, est.Amount.NanoMicros)
		if err != nil {
			return err
		}
		a.total.KnownMicros = m
		a.total.KnownNanoMicros = n
		return nil
	}
	a.total.UnknownEstimate++
	if est.Amount.Reason != "" {
		a.reasons[est.Amount.Reason] = struct{}{}
	}
	return nil
}

func (a *estimateAcc) finalize() EstimateRollup {
	out := a.total
	out.Complete = out.Estimates > 0 && out.UnknownEstimate == 0 && validCurrency(out.Currency)
	if len(a.reasons) > 0 {
		out.Reasons = make([]string, 0, len(a.reasons))
		for r := range a.reasons {
			out.Reasons = append(out.Reasons, r)
		}
		sort.Strings(out.Reasons)
	}
	return out
}

// Summary 返回筛选范围内的汇总。
// 被父记录 Covers 覆盖的子记录不与父记录重复计费（保留在 CoveredAttempts 统计）。
// 仅按可信回执用量计入实际金额，单次预估单独列在 Estimates。
func (l *Ledger) Summary(filter Filter) (Summary, error) {
	if err := filter.Validate(); err != nil {
		return Summary{}, err
	}
	if l == nil {
		return Summary{}, nil
	}
	selected := make([]Attempt, 0, len(l.attempts))
	selectedIDs := make(map[string]struct{}, len(l.attempts))
	for _, a := range l.attempts {
		if filter.matches(a) {
			selected = append(selected, a)
			selectedIDs[a.ID] = struct{}{}
		}
	}

	// 计算被有效父记录覆盖的子记录集合：
	// 若节点 u 在 selected 中且存在父记录（也在 selected 中）覆盖了 u，则 u 不再单独计费；
	// 仅筛选某子阶段时，若全账本中有同运行父记录覆盖了 u，也标出避免与父记录合计时误判，
	// 但在当前筛选集合内只有覆盖方也在 selected 时才跳过被覆盖方，保证单阶段查询仍能看到该阶段自身开销。
	covered := make(map[string]struct{})
	missingCoversSet := make(map[string]struct{})
	for _, a := range selected {
		for _, id := range a.Covers {
			if _, ok := selectedIDs[id]; ok {
				covered[id] = struct{}{}
			} else if _, inLedger := l.index[id]; !inLedger {
				missingCoversSet[id] = struct{}{}
			}
		}
	}

	type modelCurrencyKey struct {
		model    ModelKey
		currency string
	}
	type phaseCurrencyKey struct {
		goal, run, phase, currency string
	}
	type goalCurrencyKey struct {
		goal, currency string
	}

	byCurrency := make(map[string]*currencyAcc)
	byModel := make(map[modelCurrencyKey]*currencyAcc)
	byPhase := make(map[phaseCurrencyKey]*currencyAcc)
	byGoal := make(map[goalCurrencyKey]*currencyAcc)
	byEstimate := make(map[string]*estimateAcc)

	getCurrencyAcc := func(m map[string]*currencyAcc, cur string) *currencyAcc {
		acc := m[cur]
		if acc == nil {
			acc = &currencyAcc{total: CurrencyTotal{Currency: cur}, reasons: make(map[string]struct{})}
			m[cur] = acc
		}
		return acc
	}

	summary := Summary{
		Attempts:        len(selected),
		CoveredAttempts: len(covered),
	}
	if len(missingCoversSet) > 0 {
		summary.MissingCovers = make([]string, 0, len(missingCoversSet))
		for id := range missingCoversSet {
			summary.MissingCovers = append(summary.MissingCovers, id)
		}
		sort.Strings(summary.MissingCovers)
	}

	for _, a := range selected {
		if _, isCovered := covered[a.ID]; isCovered {
			continue
		}
		actual, err := a.Actual()
		if err != nil {
			return Summary{}, err
		}
		summary.BillableCount++

		if err := getCurrencyAcc(byCurrency, actual.Currency).addActual(actual, a.Usage); err != nil {
			return Summary{}, err
		}

		mk := modelCurrencyKey{
			model: ModelKey{
				Provider:       a.Provider,
				RequestedModel: a.Model.Requested,
				ActualModel:    a.Model.Actual,
				PricingModel:   a.Model.Pricing,
			},
			currency: actual.Currency,
		}
		macc := byModel[mk]
		if macc == nil {
			macc = &currencyAcc{total: CurrencyTotal{Currency: actual.Currency}, reasons: make(map[string]struct{})}
			byModel[mk] = macc
		}
		if err := macc.addActual(actual, a.Usage); err != nil {
			return Summary{}, err
		}

		pk := phaseCurrencyKey{goal: a.GoalID, run: a.RunID, phase: a.PhaseID, currency: actual.Currency}
		pacc := byPhase[pk]
		if pacc == nil {
			pacc = &currencyAcc{total: CurrencyTotal{Currency: actual.Currency}, reasons: make(map[string]struct{})}
			byPhase[pk] = pacc
		}
		if err := pacc.addActual(actual, a.Usage); err != nil {
			return Summary{}, err
		}

		gk := goalCurrencyKey{goal: a.GoalID, currency: actual.Currency}
		gacc := byGoal[gk]
		if gacc == nil {
			gacc = &currencyAcc{total: CurrencyTotal{Currency: actual.Currency}, reasons: make(map[string]struct{})}
			byGoal[gk] = gacc
		}
		if err := gacc.addActual(actual, a.Usage); err != nil {
			return Summary{}, err
		}

		if a.Estimate != nil {
			ecur := a.Estimate.Amount.Currency
			eacc := byEstimate[ecur]
			if eacc == nil {
				eacc = &estimateAcc{total: EstimateRollup{Currency: ecur}, reasons: make(map[string]struct{})}
				byEstimate[ecur] = eacc
			}
			if err := eacc.add(*a.Estimate); err != nil {
				return Summary{}, err
			}
		}
	}

	if len(byCurrency) > 0 {
		summary.ByCurrency = make([]CurrencyTotal, 0, len(byCurrency))
		for _, acc := range byCurrency {
			summary.ByCurrency = append(summary.ByCurrency, acc.finalize())
		}
		sort.Slice(summary.ByCurrency, func(i, j int) bool {
			return summary.ByCurrency[i].Currency < summary.ByCurrency[j].Currency
		})
	}

	if len(byModel) > 0 {
		summary.ByModel = make([]ModelRollup, 0, len(byModel))
		for k, acc := range byModel {
			summary.ByModel = append(summary.ByModel, ModelRollup{ModelKey: k.model, CurrencyTotal: acc.finalize()})
		}
		sort.Slice(summary.ByModel, func(i, j int) bool {
			a, b := summary.ByModel[i], summary.ByModel[j]
			if a.Provider != b.Provider {
				return a.Provider < b.Provider
			}
			if a.RequestedModel != b.RequestedModel {
				return a.RequestedModel < b.RequestedModel
			}
			if a.ActualModel != b.ActualModel {
				return a.ActualModel < b.ActualModel
			}
			if a.PricingModel != b.PricingModel {
				return a.PricingModel < b.PricingModel
			}
			return a.Currency < b.Currency
		})
	}

	if len(byPhase) > 0 {
		summary.ByPhase = make([]PhaseRollup, 0, len(byPhase))
		for k, acc := range byPhase {
			summary.ByPhase = append(summary.ByPhase, PhaseRollup{
				GoalID:        k.goal,
				RunID:         k.run,
				PhaseID:       k.phase,
				CurrencyTotal: acc.finalize(),
			})
		}
		sort.Slice(summary.ByPhase, func(i, j int) bool {
			a, b := summary.ByPhase[i], summary.ByPhase[j]
			if a.GoalID != b.GoalID {
				return a.GoalID < b.GoalID
			}
			if a.RunID != b.RunID {
				return a.RunID < b.RunID
			}
			if a.PhaseID != b.PhaseID {
				return a.PhaseID < b.PhaseID
			}
			return a.Currency < b.Currency
		})
	}

	if len(byGoal) > 0 {
		summary.ByGoal = make([]GoalRollup, 0, len(byGoal))
		for k, acc := range byGoal {
			summary.ByGoal = append(summary.ByGoal, GoalRollup{
				GoalID:        k.goal,
				CurrencyTotal: acc.finalize(),
			})
		}
		sort.Slice(summary.ByGoal, func(i, j int) bool {
			a, b := summary.ByGoal[i], summary.ByGoal[j]
			if a.GoalID != b.GoalID {
				return a.GoalID < b.GoalID
			}
			return a.Currency < b.Currency
		})
	}

	if len(byEstimate) > 0 {
		summary.Estimates = make([]EstimateRollup, 0, len(byEstimate))
		for _, acc := range byEstimate {
			summary.Estimates = append(summary.Estimates, acc.finalize())
		}
		sort.Slice(summary.Estimates, func(i, j int) bool {
			return summary.Estimates[i].Currency < summary.Estimates[j].Currency
		})
	}

	return summary, nil
}

// GoalWallClock 按目标计算区间并集墙钟时长。
type GoalWallClock struct {
	GoalID   string        `json:"goalId"`
	Duration time.Duration `json:"duration"`
}

// WallClockByGoal 返回筛选范围内各目标的墙钟并集时长。
func (l *Ledger) WallClockByGoal(now time.Time, filter Filter) ([]GoalWallClock, error) {
	if err := filter.Validate(); err != nil {
		return nil, err
	}
	if l == nil {
		return nil, nil
	}
	grouped := make(map[string][]Interval)
	for _, a := range l.attempts {
		if !filter.matches(a) {
			continue
		}
		grouped[a.GoalID] = append(grouped[a.GoalID], Interval{Start: a.StartedAt, End: a.EndedAt})
	}
	out := make([]GoalWallClock, 0, len(grouped))
	for goalID, ivs := range grouped {
		d, err := WallClock(ivs, now)
		if err != nil {
			return nil, err
		}
		out = append(out, GoalWallClock{GoalID: goalID, Duration: d})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].GoalID < out[j].GoalID })
	return out, nil
}

// Interval 是执行占用的时间区间；End 为 nil 表示仍在执行。
type Interval struct {
	Start time.Time  `json:"start"`
	End   *time.Time `json:"end,omitempty"`
}

// Validate 拒绝零起点和早于起点的终点。
func (i Interval) Validate() error {
	if i.Start.IsZero() {
		return ErrInvalidRecord
	}
	if i.End != nil && i.End.Before(i.Start) {
		return ErrInvalidRecord
	}
	return nil
}

// WallClock 返回区间并集的墙钟时长。End 为 nil 的区间以 now 截断；
// 存在未结束区间时 now 不可为零。now 早于某未结束区间起点时该区间贡献 0。
// 时长以纳秒计并做溢出校验。
func WallClock(intervals []Interval, now time.Time) (time.Duration, error) {
	type span struct {
		start, end time.Time
	}
	spans := make([]span, 0, len(intervals))
	for _, iv := range intervals {
		if err := iv.Validate(); err != nil {
			return 0, err
		}
		var end time.Time
		if iv.End != nil {
			end = *iv.End
		} else {
			if now.IsZero() {
				return 0, ErrInvalidRecord
			}
			end = now
		}
		if end.Before(iv.Start) {
			continue
		}
		spans = append(spans, span{start: iv.Start, end: end})
	}
	if len(spans) == 0 {
		return 0, nil
	}
	sort.Slice(spans, func(i, j int) bool { return spans[i].start.Before(spans[j].start) })
	total := int64(0)
	current := spans[0]
	for _, s := range spans[1:] {
		if s.start.After(current.end) {
			dur, err := checkedDuration(current.start, current.end)
			if err != nil {
				return 0, err
			}
			total, err = checkedAdd(total, dur)
			if err != nil {
				return 0, err
			}
			current = s
			continue
		}
		if s.end.After(current.end) {
			current.end = s.end
		}
	}
	dur, err := checkedDuration(current.start, current.end)
	if err != nil {
		return 0, err
	}
	total, err = checkedAdd(total, dur)
	if err != nil {
		return 0, err
	}
	return time.Duration(total), nil
}

// checkedDuration 计算 end - start 的纳秒数，防止 time.Time.Sub 在超 ~292 年时静默饱和到 MaxInt64。
func checkedDuration(start, end time.Time) (int64, error) {
	if end.Before(start) {
		return 0, ErrInvalidRecord
	}
	sec := end.Unix() - start.Unix()
	nsec := int64(end.Nanosecond() - start.Nanosecond())
	if nsec < 0 {
		sec--
		nsec += 1_000_000_000
	}
	const maxSec = math.MaxInt64 / 1_000_000_000
	if sec < 0 || sec > maxSec {
		return 0, ErrOverflow
	}
	return checkedAdd(sec*1_000_000_000, nsec)
}

// WallClock 返回筛选范围内执行区间的并集墙钟时长。
// 并行区间取并集；仍在执行的区间使用传入的 now；不按费用覆盖关系去掉时间。
func (l *Ledger) WallClock(now time.Time, filter Filter) (time.Duration, error) {
	if err := filter.Validate(); err != nil {
		return 0, err
	}
	if l == nil {
		return 0, nil
	}
	intervals := make([]Interval, 0, len(l.attempts))
	for _, a := range l.attempts {
		if filter.matches(a) {
			intervals = append(intervals, Interval{Start: a.StartedAt, End: a.EndedAt})
		}
	}
	return WallClock(intervals, now)
}

// PhaseWallClock 按目标、运行、阶段分别计算区间并集墙钟时长。
type PhaseWallClock struct {
	GoalID   string        `json:"goalId"`
	RunID    string        `json:"runId"`
	PhaseID  string        `json:"phaseId"`
	Duration time.Duration `json:"duration"`
}

// WallClockByPhase 返回筛选范围内各阶段的墙钟并集时长。
func (l *Ledger) WallClockByPhase(now time.Time, filter Filter) ([]PhaseWallClock, error) {
	if err := filter.Validate(); err != nil {
		return nil, err
	}
	if l == nil {
		return nil, nil
	}
	type phaseKey struct {
		goal, run, phase string
	}
	grouped := make(map[phaseKey][]Interval)
	for _, a := range l.attempts {
		if !filter.matches(a) {
			continue
		}
		k := phaseKey{goal: a.GoalID, run: a.RunID, phase: a.PhaseID}
		grouped[k] = append(grouped[k], Interval{Start: a.StartedAt, End: a.EndedAt})
	}
	out := make([]PhaseWallClock, 0, len(grouped))
	for k, ivs := range grouped {
		d, err := WallClock(ivs, now)
		if err != nil {
			return nil, err
		}
		out = append(out, PhaseWallClock{
			GoalID:   k.goal,
			RunID:    k.run,
			PhaseID:  k.phase,
			Duration: d,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].GoalID != out[j].GoalID {
			return out[i].GoalID < out[j].GoalID
		}
		if out[i].RunID != out[j].RunID {
			return out[i].RunID < out[j].RunID
		}
		return out[i].PhaseID < out[j].PhaseID
	})
	return out, nil
}

// TimeBudget 明确区分对话超时、调用超时、无进展时长、累计执行时长上限和目标截止时间。
// 零值代表未设置该项限制，不引入默认时限。
type TimeBudget struct {
	ChatTimeout   time.Duration `json:"chatTimeout,omitempty"`
	CallTimeout   time.Duration `json:"callTimeout,omitempty"`
	IdleTimeout   time.Duration `json:"idleTimeout,omitempty"`
	MaxCumulative time.Duration `json:"maxCumulative,omitempty"`
	Deadline      *time.Time    `json:"deadline,omitempty"`
}

// Validate 拒绝负数时长。零值代表未设置限制。
func (tb TimeBudget) Validate() error {
	if tb.ChatTimeout < 0 || tb.CallTimeout < 0 || tb.IdleTimeout < 0 || tb.MaxCumulative < 0 {
		return ErrInvalidRecord
	}
	if tb.Deadline != nil && tb.Deadline.IsZero() {
		return ErrInvalidRecord
	}
	return nil
}

// TimeObservation 是检查时限所需的运行观测快照。
type TimeObservation struct {
	Now            time.Time     `json:"now"`
	ChatElapsed    time.Duration `json:"chatElapsed,omitempty"`
	CallElapsed    time.Duration `json:"callElapsed,omitempty"`
	IdleElapsed    time.Duration `json:"idleElapsed,omitempty"`
	CumulativeWall time.Duration `json:"cumulativeWall,omitempty"`
	// IdleWindowStartedAt 是无进展计时的策略窗口起点：策略生效/延长、确认继续或运行切换后都会重新计时，
	// 仅用于说明提醒口径，不代表真实进展时刻。
	IdleWindowStartedAt time.Time `json:"idleWindowStartedAt,omitempty"`
	// LastProgressAt 是当前运行最近一次可验证的真实进展时刻；零值表示未知（等待用户答复不计为进展）。
	LastProgressAt time.Time `json:"lastProgressAt,omitempty"`
}

// TimeStatus 是时限核对结果，由调用方先核对执行器状态再决策，不自动终止任务。
type TimeStatus struct {
	ChatExceeded       bool `json:"chatExceeded,omitempty"`
	CallExceeded       bool `json:"callExceeded,omitempty"`
	IdleExceeded       bool `json:"idleExceeded,omitempty"`
	CumulativeExceeded bool `json:"cumulativeExceeded,omitempty"`
	DeadlineExceeded   bool `json:"deadlineExceeded,omitempty"`
}

// AnyExceeded 报告是否命中任一时限。
func (s TimeStatus) AnyExceeded() bool {
	return s.ChatExceeded || s.CallExceeded || s.IdleExceeded || s.CumulativeExceeded || s.DeadlineExceeded
}

// Check 核对各项已设置的时限；未设置的项永远为 false。
func (tb TimeBudget) Check(obs TimeObservation) (TimeStatus, error) {
	if err := tb.Validate(); err != nil {
		return TimeStatus{}, err
	}
	if obs.ChatElapsed < 0 || obs.CallElapsed < 0 || obs.IdleElapsed < 0 || obs.CumulativeWall < 0 {
		return TimeStatus{}, ErrInvalidRecord
	}
	if tb.Deadline != nil && obs.Now.IsZero() {
		return TimeStatus{}, ErrInvalidRecord
	}
	status := TimeStatus{
		ChatExceeded:       tb.ChatTimeout > 0 && obs.ChatElapsed >= tb.ChatTimeout,
		CallExceeded:       tb.CallTimeout > 0 && obs.CallElapsed >= tb.CallTimeout,
		IdleExceeded:       tb.IdleTimeout > 0 && obs.IdleElapsed >= tb.IdleTimeout,
		CumulativeExceeded: tb.MaxCumulative > 0 && obs.CumulativeWall >= tb.MaxCumulative,
		DeadlineExceeded:   tb.Deadline != nil && !obs.Now.Before(*tb.Deadline),
	}
	return status, nil
}

type ledgerJSON struct {
	Version  int       `json:"version"`
	Attempts []Attempt `json:"attempts"`
}

// MarshalJSON 序列化账本版本和全部记录。
func (l Ledger) MarshalJSON() ([]byte, error) {
	return json.Marshal(ledgerJSON{Version: ledgerVersion, Attempts: l.attempts})
}

// UnmarshalJSON 重载账本并拒绝重复标识冲突、环或非法记录。
// 完全相同的重复记录按事件重放幂等处理。
func (l *Ledger) UnmarshalJSON(data []byte) error {
	var raw ledgerJSON
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if raw.Version != ledgerVersion {
		return ErrInvalidRecord
	}
	next := NewLedger()
	for _, a := range raw.Attempts {
		if err := next.Add(a); err != nil {
			return err
		}
	}
	*l = *next
	return nil
}

func addExact(m1, n1, m2, n2 int64) (int64, int64, error) {
	if m1 < 0 || m2 < 0 || n1 < 0 || n2 < 0 || n1 >= tokensPerUnit || n2 >= tokensPerUnit {
		return 0, 0, ErrOverflow
	}
	n := n1 + n2
	carry := int64(0)
	if n >= tokensPerUnit {
		n -= tokensPerUnit
		carry = 1
	}
	m, err := checkedAdd(m1, m2)
	if err != nil {
		return 0, 0, err
	}
	if carry > 0 {
		m, err = checkedAdd(m, carry)
		if err != nil {
			return 0, 0, err
		}
	}
	return m, n, nil
}

func validID(s string) bool {
	return s != "" && strings.TrimSpace(s) == s && validLabel(s, maxIDLen)
}

func validLabel(s string, max int) bool {
	if !utf8.ValidString(s) || len(s) > max {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

func cloneAttempt(a Attempt) Attempt {
	if len(a.Covers) > 0 {
		a.Covers = append([]string(nil), a.Covers...)
	}
	if a.ContextTokens != nil {
		v := *a.ContextTokens
		a.ContextTokens = &v
	}
	if a.WindowTokens != nil {
		v := *a.WindowTokens
		a.WindowTokens = &v
	}
	if a.Estimate != nil {
		estimate := *a.Estimate
		a.Estimate = &estimate
	}
	if a.EndedAt != nil {
		ended := *a.EndedAt
		a.EndedAt = &ended
	}
	return a
}

func sameAttempt(a, b Attempt) bool {
	if a.ID != b.ID || a.GoalID != b.GoalID || a.RunID != b.RunID || a.PhaseID != b.PhaseID ||
		a.ParentAttemptID != b.ParentAttemptID || a.Provider != b.Provider ||
		a.Model != b.Model || a.Usage != b.Usage {
		return false
	}
	if !sameInt64Ptr(a.ContextTokens, b.ContextTokens) || !sameInt64Ptr(a.WindowTokens, b.WindowTokens) {
		return false
	}
	if !a.StartedAt.Equal(b.StartedAt) {
		return false
	}
	if !sameTimePtr(a.EndedAt, b.EndedAt) {
		return false
	}
	if !samePrice(a.Price, b.Price) {
		return false
	}
	if !sameEstimate(a.Estimate, b.Estimate) {
		return false
	}
	return sameStringSet(a.Covers, b.Covers)
}

func sameInt64Ptr(a, b *int64) bool {
	if (a == nil) != (b == nil) {
		return false
	}
	return a == nil || *a == *b
}

func sameTimePtr(a, b *time.Time) bool {
	if (a == nil) != (b == nil) {
		return false
	}
	return a == nil || a.Equal(*b)
}

func samePrice(a, b PriceRevision) bool {
	if a.ID != b.ID || a.Currency != b.Currency || a.InputRate != b.InputRate ||
		a.OutputRate != b.OutputRate || a.Source != b.Source {
		return false
	}
	return a.EffectiveAt.Equal(b.EffectiveAt)
}

func sameEstimate(a, b *PreEstimate) bool {
	if (a == nil) != (b == nil) {
		return false
	}
	if a == nil {
		return true
	}
	return a.InputTokens == b.InputTokens && a.OutputTokens == b.OutputTokens && a.Amount == b.Amount
}

func sameStringSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	if len(a) == 0 {
		return true
	}
	x := append([]string(nil), a...)
	y := append([]string(nil), b...)
	sort.Strings(x)
	sort.Strings(y)
	for i := range x {
		if x[i] != y[i] {
			return false
		}
	}
	return true
}
