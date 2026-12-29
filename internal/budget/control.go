package budget

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

// TriggerKind 标识预算提醒的具体触发维度，严格区分费用、计时、无进展与超时。
type TriggerKind string

const (
	// TriggerCostExceeded 表示同币种已知参考金额超过用户设定的提醒阈值（不换汇）。
	TriggerCostExceeded TriggerKind = "cost_exceeded"
	// TriggerCostUnknown 表示启用参考费用提醒时存在未知用量或缺失价格，不能按零元自动免提醒。
	TriggerCostUnknown TriggerKind = "cost_unknown"
	// TriggerCrossCurrency 表示启用参考费用提醒时出现与策略币种不同的参考费用，禁止擅自换算。
	TriggerCrossCurrency TriggerKind = "cross_currency"
	// TriggerCumulativeTime 表示累计墙钟执行时长（并发区间并集）达到显式上限。
	TriggerCumulativeTime TriggerKind = "cumulative_time_exceeded"
	// TriggerDeadline 表示当前时钟已达到显式设定的目标截止时间。
	TriggerDeadline TriggerKind = "deadline_exceeded"
	// TriggerIdle 表示距最近一次可验证进展已达到显式设定的无进展时长。
	TriggerIdle TriggerKind = "idle_timeout"
	// TriggerCallTimeout 表示单次在途调用已达到显式设定的调用超时。
	TriggerCallTimeout TriggerKind = "call_timeout"
	// TriggerChatTimeout 表示对话轮次等待已达到显式设定的对话超时（不代表托管任务已停）。
	TriggerChatTimeout TriggerKind = "chat_timeout"
)

// TriggerCategory 将具体触发维度归入封闭大类：费用、计时、无进展、超时。
type TriggerCategory string

const (
	CategoryCost    TriggerCategory = "cost"
	CategoryTiming  TriggerCategory = "timing"
	CategoryIdle    TriggerCategory = "idle"
	CategoryTimeout TriggerCategory = "timeout"
)

// Known 报告触发类型是否属于封闭集合。
func (k TriggerKind) Known() bool {
	switch k {
	case TriggerCostExceeded, TriggerCostUnknown, TriggerCrossCurrency,
		TriggerCumulativeTime, TriggerDeadline, TriggerIdle,
		TriggerCallTimeout, TriggerChatTimeout:
		return true
	}
	return false
}

// Category 返回触发维度所属的大类（费用、计时、无进展、超时）。
func (k TriggerKind) Category() TriggerCategory {
	switch k {
	case TriggerCostExceeded, TriggerCostUnknown, TriggerCrossCurrency:
		return CategoryCost
	case TriggerCumulativeTime, TriggerDeadline:
		return CategoryTiming
	case TriggerIdle:
		return CategoryIdle
	case TriggerCallTimeout, TriggerChatTimeout:
		return CategoryTimeout
	default:
		return ""
	}
}

// CostPolicy 是任务级 opt-in 参考费用提醒配置。
// LimitMicros 使用百万分之一货币单位；仅按 Currency 做同币种原始合计，不换汇，未知项不自动免提醒。
type CostPolicy struct {
	Enabled     bool   `json:"enabled"`
	Currency    string `json:"currency,omitempty"`
	LimitMicros int64  `json:"limitMicros,omitempty"`
}

// Validate 拒绝非法币种与负阈值；启用时必须指定合法币种。
func (p CostPolicy) Validate() error {
	if p.LimitMicros < 0 {
		return ErrInvalidRecord
	}
	if p.Currency != "" && !validCurrency(p.Currency) {
		return ErrInvalidRecord
	}
	if p.Enabled && !validCurrency(p.Currency) {
		return ErrInvalidRecord
	}
	return nil
}

// ControlPolicy 是任务级 opt-in 预算提醒策略。
// 默认零值（Enabled == false）不施加任何默认步数、金额或时间限制。
type ControlPolicy struct {
	Enabled bool       `json:"enabled"`
	Cost    CostPolicy `json:"cost,omitempty"`
	Time    TimeBudget `json:"time,omitempty"`
}

// Validate 校验费用与时间子策略。
func (p ControlPolicy) Validate() error {
	if err := p.Cost.Validate(); err != nil {
		return err
	}
	return p.Time.Validate()
}

// HasAnyLimit 报告启用策略中是否至少选择了一项费用或时间提醒。
func (p ControlPolicy) HasAnyLimit() bool {
	if !p.Enabled {
		return false
	}
	return p.Cost.Enabled ||
		p.Time.ChatTimeout > 0 ||
		p.Time.CallTimeout > 0 ||
		p.Time.IdleTimeout > 0 ||
		p.Time.MaxCumulative > 0 ||
		p.Time.Deadline != nil
}

// ControlAck 保存用户在“确认继续”时已确认的触发水位基线，仅对同一策略修订生效。
// 后续新增的已知参考费用、新增未知尝试、新增跨币种记录、新增累计执行墙钟时长或继续推进的截止后时钟
// 均会重新触发提醒，绝不因一次“继续”永久放行。
type ControlAck struct {
	PolicyRevision       uint64          `json:"policyRevision,omitempty"`
	CostCurrency         string          `json:"costCurrency,omitempty"`
	AckCostMicros        int64           `json:"ackCostMicros,omitempty"`
	AckCostNanoMicros    int64           `json:"ackCostNanoMicros,omitempty"`
	HasCostAck           bool            `json:"hasCostAck,omitempty"`
	AckUnknownAttemptIDs []string        `json:"ackUnknownAttemptIds,omitempty"`
	AckForeignTotals     []CurrencyTotal `json:"ackForeignTotals,omitempty"`
	AckCumulative        bool            `json:"ackCumulative,omitempty"`
	AckCumulativeWall    time.Duration   `json:"ackCumulativeWall,omitempty"`
	AckDeadline          bool            `json:"ackDeadline,omitempty"`
	AckDeadlineAt        time.Time       `json:"ackDeadlineAt,omitempty"`
}

// ControlObservation 提供单次纯计算评估所需的时钟、各时间观测及可选已确认基线。
type ControlObservation struct {
	Time TimeObservation `json:"time"`
	// CumulativeWallSet 为 true 时优先采用 Time.CumulativeWall；
	// 否则当存在账本且 Time.Now 非零时按区间并集计算墙钟时长。
	CumulativeWallSet bool `json:"cumulativeWallSet,omitempty"`
	// IgnoreUnreportedInFlight 列出刚启动且尚未收到任何用量事件的在途 Attempt ID。
	// 仅对 EndedAt == nil 的在途记录生效，避免刚启动即误报未知费用；
	// 一旦阶段结束或收到任意用量证据（含非回执/未知证据），即不再忽略。
	IgnoreUnreportedInFlight []string `json:"ignoreUnreportedInFlight,omitempty"`
	// Ack 为同一策略修订下用户已确认继续的基线；为空表示尚未确认。
	Ack *ControlAck `json:"ack,omitempty"`
}

// TriggerDetail 是一条结构化的触发说明。
type TriggerDetail struct {
	Kind     TriggerKind     `json:"kind"`
	Category TriggerCategory `json:"category"`
	Summary  string          `json:"summary"`
}

// ControlEvaluation 是纯计算产出的预算控制评估结果，不含任何副作用或自动决策。
type ControlEvaluation struct {
	Enabled           bool            `json:"enabled"`
	Triggered         bool            `json:"triggered"`
	Triggers          []TriggerDetail `json:"triggers,omitempty"`
	Summary           Summary         `json:"summary"`
	ByCurrency        []CurrencyTotal `json:"byCurrency,omitempty"`
	ForeignCurrencies []CurrencyTotal `json:"foreignCurrencies,omitempty"`
	UnknownAttemptIDs []string        `json:"unknownAttemptIds,omitempty"`
	UnknownReasons    []string        `json:"unknownReasons,omitempty"`
	CumulativeWall    time.Duration   `json:"cumulativeWall,omitempty"`
	IdleElapsed       time.Duration   `json:"idleElapsed,omitempty"`
	CallElapsed       time.Duration   `json:"callElapsed,omitempty"`
	ChatElapsed       time.Duration   `json:"chatElapsed,omitempty"`
	EvaluatedAt       time.Time       `json:"evaluatedAt,omitempty"`
	TimeStatus        TimeStatus      `json:"timeStatus"`
}

// HasTrigger 报告评估结果中是否包含指定触发类型。
func (e ControlEvaluation) HasTrigger(kind TriggerKind) bool {
	for _, tr := range e.Triggers {
		if tr.Kind == kind {
			return true
		}
	}
	return false
}

// TriggerKinds 按稳定顺序返回命中的所有触发类型。
func (e ControlEvaluation) TriggerKinds() []TriggerKind {
	if len(e.Triggers) == 0 {
		return nil
	}
	out := make([]TriggerKind, len(e.Triggers))
	for i, tr := range e.Triggers {
		out[i] = tr.Kind
	}
	return out
}

// EvaluateControl 基于已有账本证据与时间观测纯计算任务预算控制状态：
//   - 默认关闭（!policy.Enabled）直接返回未触发，不施加任何隐式限制；
//   - 参考费用仅按同币种原始合计，绝不换汇；
//   - 出现未知用量/缺失单价或非策略币种时绝不按零元自动放行；
//   - 复用 Ledger.Summary（Covers 不重复累加）与 Ledger.WallClock（并发区间并集）；
//   - 严格区分费用、累计计时/截止时间、无进展与单次/对话超时。
func EvaluateControl(policy ControlPolicy, ledger *Ledger, filter Filter, obs ControlObservation) (ControlEvaluation, error) {
	if err := policy.Validate(); err != nil {
		return ControlEvaluation{}, err
	}
	if err := filter.Validate(); err != nil {
		return ControlEvaluation{}, err
	}
	eval := ControlEvaluation{
		Enabled:     policy.Enabled,
		IdleElapsed: obs.Time.IdleElapsed,
		CallElapsed: obs.Time.CallElapsed,
		ChatElapsed: obs.Time.ChatElapsed,
		EvaluatedAt: obs.Time.Now,
	}
	if ledger != nil {
		summary, err := ledger.Summary(filter)
		if err != nil {
			return ControlEvaluation{}, err
		}
		eval.Summary = summary
		if len(summary.ByCurrency) > 0 {
			eval.ByCurrency = cloneCurrencyTotals(summary.ByCurrency)
		}
	}

	timeObs := obs.Time
	if obs.CumulativeWallSet {
		eval.CumulativeWall = timeObs.CumulativeWall
	} else if ledger != nil {
		if !timeObs.Now.IsZero() || !hasOpenAttempt(ledger, filter) {
			d, err := ledger.WallClock(timeObs.Now, filter)
			if err != nil {
				return ControlEvaluation{}, err
			}
			eval.CumulativeWall = d
			timeObs.CumulativeWall = d
		}
	} else {
		eval.CumulativeWall = timeObs.CumulativeWall
	}

	if !policy.Enabled || !policy.HasAnyLimit() {
		return eval, nil
	}

	ack := obs.Ack
	var triggers []TriggerDetail

	// 1. 参考费用提醒（同币种原始合计、禁止换汇、未知不可自动免提醒）
	if policy.Cost.Enabled {
		unknownIDs, unknownReasons, err := collectUnknownBillableAttempts(ledger, filter, obs.IgnoreUnreportedInFlight)
		if err != nil {
			return ControlEvaluation{}, err
		}
		eval.UnknownAttemptIDs = unknownIDs
		eval.UnknownReasons = unknownReasons

		var matchedTotal *CurrencyTotal
		var foreign []CurrencyTotal
		for i := range eval.Summary.ByCurrency {
			ct := eval.Summary.ByCurrency[i]
			if ct.Currency == policy.Cost.Currency {
				c := cloneCurrencyTotal(ct)
				matchedTotal = &c
			} else if ct.Currency != "" {
				foreign = append(foreign, cloneCurrencyTotal(ct))
			}
		}
		if len(foreign) > 0 {
			eval.ForeignCurrencies = foreign
		}

		if matchedTotal != nil && matchedTotal.KnownAttempts > 0 && exceedsMicros(matchedTotal.KnownMicros, matchedTotal.KnownNanoMicros, policy.Cost.LimitMicros) {
			if !costAlreadyAcked(ack, policy.Cost.Currency, matchedTotal.KnownMicros, matchedTotal.KnownNanoMicros) {
				triggers = append(triggers, TriggerDetail{
					Kind:     TriggerCostExceeded,
					Category: CategoryCost,
					Summary: fmt.Sprintf("参考费用已超提醒阈值（%s 已知合计 %s > 阈值 %s，仅供参考非扣款）",
						policy.Cost.Currency,
						formatExactMicros(matchedTotal.KnownMicros, matchedTotal.KnownNanoMicros),
						formatExactMicros(policy.Cost.LimitMicros, 0)),
				})
			}
		}

		if len(unknownIDs) > 0 && hasUnackedIDs(unknownIDs, ack) {
			reasonText := strings.Join(unknownReasons, "；")
			if reasonText == "" {
				reasonText = "存在未知用量或缺失单价"
			}
			triggers = append(triggers, TriggerDetail{
				Kind:     TriggerCostUnknown,
				Category: CategoryCost,
				Summary:  fmt.Sprintf("存在 %d 项未知参考费用，无法自动免提醒（%s）", len(unknownIDs), reasonText),
			})
		}

		if len(foreign) > 0 && !foreignTotalsAcked(ack, foreign) {
			names := make([]string, len(foreign))
			for i, f := range foreign {
				names[i] = f.Currency
			}
			triggers = append(triggers, TriggerDetail{
				Kind:     TriggerCrossCurrency,
				Category: CategoryCost,
				Summary:  fmt.Sprintf("检测到与提醒币种 %s 不同的参考费用（%s），按原始币种分列且不自动换算", policy.Cost.Currency, strings.Join(names, ", ")),
			})
		}
	}

	// 2. 时间提醒（严格区分累计墙钟、目标截止时间、无进展与单次/对话超时）
	if hasTimeLimit(policy.Time) {
		status, err := policy.Time.Check(timeObs)
		if err != nil {
			return ControlEvaluation{}, err
		}
		eval.TimeStatus = status
		if status.CumulativeExceeded && !cumulativeAlreadyAcked(ack, eval.CumulativeWall) {
			triggers = append(triggers, TriggerDetail{
				Kind:     TriggerCumulativeTime,
				Category: CategoryTiming,
				Summary:  fmt.Sprintf("累计执行墙钟时长 %s 已达到提醒上限 %s", eval.CumulativeWall.Round(time.Millisecond), policy.Time.MaxCumulative),
			})
		}
		if status.DeadlineExceeded && !deadlineAlreadyAcked(ack, timeObs.Now) {
			triggers = append(triggers, TriggerDetail{
				Kind:     TriggerDeadline,
				Category: CategoryTiming,
				Summary:  fmt.Sprintf("已达到显式设定的目标截止时间 %s", policy.Time.Deadline.UTC().Format(time.RFC3339)),
			})
		}
		if status.IdleExceeded {
			triggers = append(triggers, TriggerDetail{
				Kind:     TriggerIdle,
				Category: CategoryIdle,
				Summary:  idleTriggerSummary(timeObs, eval.IdleElapsed, policy.Time.IdleTimeout),
			})
		}
		if status.CallExceeded {
			triggers = append(triggers, TriggerDetail{
				Kind:     TriggerCallTimeout,
				Category: CategoryTimeout,
				Summary:  fmt.Sprintf("当前在途调用时长 %s 已达到调用超时阈值 %s", eval.CallElapsed.Round(time.Millisecond), policy.Time.CallTimeout),
			})
		}
		if status.ChatExceeded {
			triggers = append(triggers, TriggerDetail{
				Kind:     TriggerChatTimeout,
				Category: CategoryTimeout,
				Summary:  fmt.Sprintf("对话等待时长 %s 已达到对话超时阈值 %s（不代表独立托管任务已停）", eval.ChatElapsed.Round(time.Millisecond), policy.Time.ChatTimeout),
			})
		}
	}

	if len(triggers) > 0 {
		sort.Slice(triggers, func(i, j int) bool {
			return triggerOrder(triggers[i].Kind) < triggerOrder(triggers[j].Kind)
		})
		eval.Triggered = true
		eval.Triggers = triggers
	}
	return eval, nil
}

// idleTriggerSummary 生成无进展提醒文案：明确说明无进展时长是从“本段策略计时窗口”起算
// （策略生效或延长、确认继续、运行切换后都会重新计时），并与“距最近一次可验证进展”的真实时长分列展示；
// 既不把提醒参考时点冒充真实进展，也不把等待用户答复当作新进展。
func idleTriggerSummary(obs TimeObservation, idleElapsed, idleTimeout time.Duration) string {
	var b strings.Builder
	if obs.IdleWindowStartedAt.IsZero() {
		b.WriteString("本段策略计时内已无新进展")
	} else {
		b.WriteString("本段策略计时自 " + obs.IdleWindowStartedAt.UTC().Format(time.RFC3339) + " 起已无新进展")
	}
	b.WriteString(fmt.Sprintf(" %s（阈值 %s）", idleElapsed.Round(time.Millisecond), idleTimeout))
	if obs.LastProgressAt.IsZero() {
		b.WriteString("；最近一次可验证进展未知（等待用户答复不计为进展）")
		return b.String()
	}
	since := time.Duration(0)
	if obs.Now.After(obs.LastProgressAt) {
		since = obs.Now.Sub(obs.LastProgressAt)
	}
	b.WriteString(fmt.Sprintf("；距最近一次可验证进展 %s", since.Round(time.Millisecond)))
	return b.String()
}

// AcknowledgeEvaluation 将一次评估中的已触发基线合并为“确认继续”的 ControlAck。
// 调用方在继续同一策略时使用返回值：无新增消耗时不重复死循环提醒，一旦产生新消耗、新未知项或新跨币种项仍会再次提醒。
func AcknowledgeEvaluation(policyRevision uint64, policy ControlPolicy, eval ControlEvaluation, prev *ControlAck) ControlAck {
	var ack ControlAck
	if prev != nil && prev.PolicyRevision == policyRevision {
		ack = cloneControlAck(*prev)
	}
	ack.PolicyRevision = policyRevision

	if policy.Cost.Enabled {
		for _, ct := range eval.ByCurrency {
			if ct.Currency == policy.Cost.Currency && ct.KnownAttempts > 0 {
				if !ack.HasCostAck || ack.CostCurrency != policy.Cost.Currency ||
					compareExact(ct.KnownMicros, ct.KnownNanoMicros, ack.AckCostMicros, ack.AckCostNanoMicros) > 0 {
					ack.HasCostAck = true
					ack.CostCurrency = policy.Cost.Currency
					ack.AckCostMicros = ct.KnownMicros
					ack.AckCostNanoMicros = ct.KnownNanoMicros
				}
			}
		}
		if len(eval.UnknownAttemptIDs) > 0 {
			ack.AckUnknownAttemptIDs = mergeSortedUnique(ack.AckUnknownAttemptIDs, eval.UnknownAttemptIDs)
		}
		if len(eval.ForeignCurrencies) > 0 {
			ack.AckForeignTotals = mergeForeignAck(ack.AckForeignTotals, eval.ForeignCurrencies)
		}
	}
	if eval.TimeStatus.CumulativeExceeded || eval.HasTrigger(TriggerCumulativeTime) {
		ack.AckCumulative = true
		if eval.CumulativeWall > ack.AckCumulativeWall {
			ack.AckCumulativeWall = eval.CumulativeWall
		}
	}
	if eval.TimeStatus.DeadlineExceeded || eval.HasTrigger(TriggerDeadline) {
		ack.AckDeadline = true
		if !eval.EvaluatedAt.IsZero() && (ack.AckDeadlineAt.IsZero() || eval.EvaluatedAt.After(ack.AckDeadlineAt)) {
			ack.AckDeadlineAt = eval.EvaluatedAt
		}
	}
	return ack
}

func hasTimeLimit(tb TimeBudget) bool {
	return tb.ChatTimeout > 0 || tb.CallTimeout > 0 || tb.IdleTimeout > 0 || tb.MaxCumulative > 0 || tb.Deadline != nil
}

func hasOpenAttempt(l *Ledger, filter Filter) bool {
	if l == nil {
		return false
	}
	for _, a := range l.attempts {
		if filter.matches(a) && a.EndedAt == nil {
			return true
		}
	}
	return false
}

// collectUnknownBillableAttempts 收集筛选范围内未被父记录覆盖、且实际参考金额未知的尝试 ID 与原因。
// 若某尝试仍在途（EndedAt == nil）且出现在 ignoreInFlight 中，则暂不计入未知触发。
func collectUnknownBillableAttempts(l *Ledger, filter Filter, ignoreInFlight []string) ([]string, []string, error) {
	if l == nil || len(l.attempts) == 0 {
		return nil, nil, nil
	}
	selected := make([]Attempt, 0, len(l.attempts))
	selectedIDs := make(map[string]struct{}, len(l.attempts))
	for _, a := range l.attempts {
		if filter.matches(a) {
			selected = append(selected, a)
			selectedIDs[a.ID] = struct{}{}
		}
	}
	covered := make(map[string]struct{})
	for _, a := range selected {
		for _, cid := range a.Covers {
			if _, ok := selectedIDs[cid]; ok {
				covered[cid] = struct{}{}
			}
		}
	}
	ignoreSet := make(map[string]struct{}, len(ignoreInFlight))
	for _, id := range ignoreInFlight {
		ignoreSet[id] = struct{}{}
	}
	var ids []string
	reasonSet := make(map[string]struct{})
	for _, a := range selected {
		if _, isCovered := covered[a.ID]; isCovered {
			continue
		}
		actual, err := a.Actual()
		if err != nil {
			return nil, nil, err
		}
		if actual.Known {
			continue
		}
		if a.EndedAt == nil {
			if _, ignore := ignoreSet[a.ID]; ignore {
				continue
			}
		}
		ids = append(ids, a.ID)
		if strings.TrimSpace(actual.Reason) != "" {
			reasonSet[actual.Reason] = struct{}{}
		}
	}
	sort.Strings(ids)
	var reasons []string
	if len(reasonSet) > 0 {
		reasons = make([]string, 0, len(reasonSet))
		for r := range reasonSet {
			reasons = append(reasons, r)
		}
		sort.Strings(reasons)
	}
	return ids, reasons, nil
}

func exceedsMicros(micros, nanos, limit int64) bool {
	if micros > limit {
		return true
	}
	return micros == limit && nanos > 0
}

func compareExact(m1, n1, m2, n2 int64) int {
	if m1 < m2 {
		return -1
	}
	if m1 > m2 {
		return 1
	}
	if n1 < n2 {
		return -1
	}
	if n1 > n2 {
		return 1
	}
	return 0
}

func costAlreadyAcked(ack *ControlAck, currency string, micros, nanos int64) bool {
	if ack == nil || !ack.HasCostAck || ack.CostCurrency != currency {
		return false
	}
	return compareExact(micros, nanos, ack.AckCostMicros, ack.AckCostNanoMicros) <= 0
}

func cumulativeAlreadyAcked(ack *ControlAck, currentWall time.Duration) bool {
	if ack == nil || !ack.AckCumulative {
		return false
	}
	return ack.AckCumulativeWall > 0 && currentWall <= ack.AckCumulativeWall
}

func deadlineAlreadyAcked(ack *ControlAck, now time.Time) bool {
	if ack == nil || !ack.AckDeadline {
		return false
	}
	return !ack.AckDeadlineAt.IsZero() && !now.IsZero() && !now.After(ack.AckDeadlineAt)
}

func hasUnackedIDs(ids []string, ack *ControlAck) bool {
	if len(ids) == 0 {
		return false
	}
	if ack == nil || len(ack.AckUnknownAttemptIDs) == 0 {
		return true
	}
	acked := make(map[string]struct{}, len(ack.AckUnknownAttemptIDs))
	for _, id := range ack.AckUnknownAttemptIDs {
		acked[id] = struct{}{}
	}
	for _, id := range ids {
		if _, ok := acked[id]; !ok {
			return true
		}
	}
	return false
}

func foreignTotalsAcked(ack *ControlAck, current []CurrencyTotal) bool {
	if len(current) == 0 {
		return true
	}
	if ack == nil || len(ack.AckForeignTotals) == 0 {
		return false
	}
	byCur := make(map[string]CurrencyTotal, len(ack.AckForeignTotals))
	for _, ct := range ack.AckForeignTotals {
		byCur[ct.Currency] = ct
	}
	for _, cur := range current {
		prev, ok := byCur[cur.Currency]
		if !ok {
			return false
		}
		if cur.Attempts > prev.Attempts || cur.UnknownAttempts > prev.UnknownAttempts {
			return false
		}
		if compareExact(cur.KnownMicros, cur.KnownNanoMicros, prev.KnownMicros, prev.KnownNanoMicros) > 0 {
			return false
		}
	}
	return true
}

func mergeForeignAck(prev, cur []CurrencyTotal) []CurrencyTotal {
	byCur := make(map[string]CurrencyTotal, len(prev)+len(cur))
	for _, ct := range prev {
		byCur[ct.Currency] = cloneCurrencyTotal(ct)
	}
	for _, ct := range cur {
		if old, ok := byCur[ct.Currency]; ok {
			merged := cloneCurrencyTotal(ct)
			if old.Attempts > merged.Attempts {
				merged.Attempts = old.Attempts
			}
			if old.KnownAttempts > merged.KnownAttempts {
				merged.KnownAttempts = old.KnownAttempts
			}
			if old.UnknownAttempts > merged.UnknownAttempts {
				merged.UnknownAttempts = old.UnknownAttempts
			}
			if compareExact(old.KnownMicros, old.KnownNanoMicros, merged.KnownMicros, merged.KnownNanoMicros) > 0 {
				merged.KnownMicros = old.KnownMicros
				merged.KnownNanoMicros = old.KnownNanoMicros
			}
			byCur[ct.Currency] = merged
		} else {
			byCur[ct.Currency] = cloneCurrencyTotal(ct)
		}
	}
	out := make([]CurrencyTotal, 0, len(byCur))
	for _, ct := range byCur {
		out = append(out, ct)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Currency < out[j].Currency })
	return out
}

func mergeSortedUnique(a, b []string) []string {
	set := make(map[string]struct{}, len(a)+len(b))
	for _, s := range a {
		set[s] = struct{}{}
	}
	for _, s := range b {
		set[s] = struct{}{}
	}
	out := make([]string, 0, len(set))
	for s := range set {
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

func cloneCurrencyTotal(ct CurrencyTotal) CurrencyTotal {
	if len(ct.Reasons) > 0 {
		ct.Reasons = append([]string(nil), ct.Reasons...)
	}
	return ct
}

func cloneCurrencyTotals(in []CurrencyTotal) []CurrencyTotal {
	if len(in) == 0 {
		return nil
	}
	out := make([]CurrencyTotal, len(in))
	for i := range in {
		out[i] = cloneCurrencyTotal(in[i])
	}
	return out
}

func cloneControlAck(in ControlAck) ControlAck {
	out := in
	if len(in.AckUnknownAttemptIDs) > 0 {
		out.AckUnknownAttemptIDs = append([]string(nil), in.AckUnknownAttemptIDs...)
	}
	if len(in.AckForeignTotals) > 0 {
		out.AckForeignTotals = cloneCurrencyTotals(in.AckForeignTotals)
	}
	return out
}

func formatExactMicros(micros, nanos int64) string {
	whole := micros / 1_000_000
	frac := micros % 1_000_000
	if nanos > 0 {
		return fmt.Sprintf("%d.%06d+%dn", whole, frac, nanos)
	}
	return fmt.Sprintf("%d.%06d", whole, frac)
}

func triggerOrder(k TriggerKind) int {
	switch k {
	case TriggerCostExceeded:
		return 1
	case TriggerCostUnknown:
		return 2
	case TriggerCrossCurrency:
		return 3
	case TriggerCumulativeTime:
		return 4
	case TriggerDeadline:
		return 5
	case TriggerIdle:
		return 6
	case TriggerCallTimeout:
		return 7
	case TriggerChatTimeout:
		return 8
	default:
		return 99
	}
}
