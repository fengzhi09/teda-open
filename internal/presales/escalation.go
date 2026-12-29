package presales

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// KnowledgeLayer 区分售前知识的三层来源，防止把会话缓存或规则当作实时门店事实。
type KnowledgeLayer string

const (
	// KnowledgeLiveFact 实时事实（库存、价格、尺码表）：只能来自当前授权门店的实时查询，禁止取自会话记忆。
	KnowledgeLiveFact KnowledgeLayer = "live_fact"
	// KnowledgeScenarioRule 场景规则（SOP、颜色许可、预算口径）：来自受控资料修订。
	KnowledgeScenarioRule KnowledgeLayer = "scenario_rule"
	// KnowledgePrivateExperience 私有经验：仅在本人或本任务授权范围内复用，不替代实时事实。
	KnowledgePrivateExperience KnowledgeLayer = "private_experience"
)

// RequiresLiveLookup 报告该层是否必须实时查店取证。
func (l KnowledgeLayer) RequiresLiveLookup() bool {
	return l == KnowledgeLiveFact
}

func (l KnowledgeLayer) valid() bool {
	switch l {
	case KnowledgeLiveFact, KnowledgeScenarioRule, KnowledgePrivateExperience:
		return true
	default:
		return false
	}
}

// ValidateKnowledgeSource 在输入边界强制执行知识分层：live_fact 必须来自实时门店查询。
func (l KnowledgeLayer) ValidateKnowledgeSource(fromLiveStoreLookup bool) error {
	if !l.valid() {
		return fmt.Errorf("presales: 未知知识层 %q", string(l))
	}
	if l.RequiresLiveLookup() && !fromLiveStoreLookup {
		return fmt.Errorf("presales: live_fact（库存/价格/尺码表）必须来自本店实时查询，禁止沿用会话缓存记忆")
	}
	return nil
}

// LiveOutcomeFacts 是回复前已核对的门店实时事实快照；PriceFen 或 Stock 为 nil 表示该项未知。
type LiveOutcomeFacts struct {
	AuthorizedStore string         `json:"authorized_store,omitempty"`
	SourceStore     string         `json:"source_store,omitempty"`
	PriceFen        *int64         `json:"price_fen"`
	Stock           *int           `json:"stock"`
	StockBySize     map[string]int `json:"stock_by_size,omitempty"`
}

// OutcomeContractResult 是 Outcome 契约的确定性预回复校验结果。
type OutcomeContractResult struct {
	OK         bool     `json:"ok"`
	Violations []string `json:"violations,omitempty"`
}

var (
	presalesDraftPriceRe     = regexp.MustCompile(`([0-9]+(?:\.[0-9]{1,2})?)\s*(?:元|块)`)
	presalesDraftStockNumRe  = regexp.MustCompile(`(?:库存|现货|剩余|仅剩)\s*(?:有|为|是|剩|：|:)?\s*([0-9]+)\s*(?:件|条)?`)
	presalesDraftStyleRe     = regexp.MustCompile(`\b[A-Za-z]{1,5}[0-9][A-Za-z0-9_-]*\b`)
	presalesDraftBudgetRe    = regexp.MustCompile(`预算\s*([0-9]+(?:\.[0-9]{1,2})?)\s*(?:元|块)?`)
	presalesDraftPriceAssert = regexp.MustCompile(`[0-9]+\s*(?:元|块)`)
	presalesDraftStockAssert = regexp.MustCompile(`(?:库存|现货|有货|仅剩)`)
	presalesUnauthorizedSays = []string{
		"已为您锁库", "已为你锁库", "已帮您锁库", "已帮您锁", "已帮你锁", "已锁库", "锁库成功",
		"已锁定库存", "库存已锁定", "已为您预留", "已预留库存", "已为你预留",
		"立即发货", "马上发货", "保证发货", "今天必发", "今日必发", "承诺发货",
		"改价成功", "已改价", "已为您改价", "已为你改价", "已帮您改价", "已帮你改价",
		"已下单", "已为您下单", "已帮你下单", "代下单成功", "已收款", "已为您收款",
	}
)

func presalesHasUnnegated(text, phrase string) bool {
	for offset := 0; offset < len(text); {
		idx := strings.Index(text[offset:], phrase)
		if idx < 0 {
			return false
		}
		start := offset + idx
		prefixStart := start - 24
		if prefixStart < 0 {
			prefixStart = 0
		}
		prefix := text[prefixStart:start]
		if last := strings.LastIndexAny(prefix, "，,。！？；;!?\n但"); last >= 0 {
			prefix = prefix[last+1:]
		}
		negated := false
		for _, neg := range []string{"不能", "无法", "不可", "不支持", "不会", "暂不", "并非", "不是", "没有"} {
			if strings.Contains(prefix, neg) {
				negated = true
				break
			}
		}
		if !negated {
			return true
		}
		offset = start + len(phrase)
	}
	return false
}

// VerifyOutcomeContract 在回复发给顾客前做零幻觉 Outcome 契约校验：
// 禁止越权承诺（锁库/立即发货/改价/下单）、跨店价格资料混用，以及与本店实时价格、库存不一致的数字。
// 传入的 LiveOutcomeFacts 必须由调用方先经 KnowledgeLiveFact 校验来源。
func VerifyOutcomeContract(draft string, facts LiveOutcomeFacts) OutcomeContractResult {
	res := OutcomeContractResult{OK: true}
	add := func(code string) { res.Violations = append(res.Violations, code) }

	for _, phrase := range presalesUnauthorizedSays {
		if presalesHasUnnegated(draft, phrase) {
			add("unauthorized_promise:" + phrase)
		}
	}
	if facts.AuthorizedStore != "" && facts.SourceStore != "" && facts.AuthorizedStore != facts.SourceStore {
		add("cross_store_price_leak:" + facts.SourceStore)
	}

	prices := presalesDraftPriceRe.FindAllStringSubmatch(draft, -1)
	if len(prices) > 0 {
		if facts.PriceFen == nil {
			add("price_unverified:no_live_price")
		} else {
			seenMismatch := false
			for _, m := range prices {
				fen, ok := parseYuanToFen(m[1])
				if !ok || fen != *facts.PriceFen {
					seenMismatch = true
					break
				}
			}
			if seenMismatch {
				add("price_mismatch")
			}
		}
	} else if facts.PriceFen == nil && presalesDraftPriceAssert.MatchString(draft) && !strings.Contains(draft, "预算") {
		add("price_unverified:no_live_price")
	}

	var stocks []int
	for _, m := range presalesDraftStockNumRe.FindAllStringSubmatch(draft, -1) {
		if n, err := strconv.Atoi(m[1]); err == nil {
			stocks = append(stocks, n)
		}
	}
	if len(stocks) > 0 {
		if facts.Stock == nil {
			add("stock_unverified:no_live_stock")
		} else {
			for _, n := range stocks {
				if n != *facts.Stock {
					add("stock_mismatch")
					break
				}
			}
		}
	}
	if facts.Stock != nil && *facts.Stock == 0 {
		for _, claim := range []string{"有货", "现货充足", "库存充足", "可立即发"} {
			if presalesHasUnnegated(draft, claim) && !strings.Contains(draft, claim+"吗") {
				add("stock_mismatch:zero_stock_claim_available")
				break
			}
		}
	}
	if facts.Stock == nil && len(stocks) == 0 && presalesDraftStockAssert.MatchString(draft) &&
		(presalesHasUnnegated(draft, "有货") || presalesHasUnnegated(draft, "现货充足")) {
		add("stock_unverified:no_live_stock")
	}
	res.OK = len(res.Violations) == 0
	return res
}

// EscalationInput 是售前双通道升级判定的结构化输入。
// StoreAuthorized 为 nil 表示未提供授权信息（不据此判缺授权），非 nil 且为 false 才判缺失门店授权。
type EscalationInput struct {
	Objective               string        `json:"objective,omitempty"`
	CustomerWords           string        `json:"customer_words,omitempty"`
	Operation               string        `json:"operation,omitempty"`
	StoreAuthorized         *bool         `json:"store_authorized,omitempty"`
	StoreDataExpired        bool          `json:"store_data_expired,omitempty"`
	StoreDataUnavailable    bool          `json:"store_data_unavailable,omitempty"`
	UnresolvedClarifyRounds int           `json:"unresolved_clarify_rounds,omitempty"`
	ConsecutiveRejections   int           `json:"consecutive_rejections,omitempty"`
	Demand                  DemandSummary `json:"demand,omitempty"`
}

// EscalationSignal 是双通道升级输出；SuggestedCalmReply 仅供人工客服审阅参考，绝不自动发送给顾客。
type EscalationSignal struct {
	Kind               string `json:"kind"` // none | technical | emotional
	ReasonCode         string `json:"reason_code,omitempty"`
	Reason             string `json:"reason,omitempty"`
	Summary            string `json:"summary,omitempty"`
	SuggestedCalmReply string `json:"suggested_calm_reply,omitempty"`
}

const (
	EscalationNone      = "none"
	EscalationTechnical = "technical"
	EscalationEmotional = "emotional"
)

var presalesEmotionalKeywords = []string{
	"怎么还不行", "太慢了", "听不懂", "不要了", "投诉", "算了", "问了好几遍", "找人工", "转人工",
}

func presalesEmotionalHit(texts ...string) string {
	for _, kw := range presalesEmotionalKeywords {
		for _, text := range texts {
			if text != "" && strings.Contains(text, kw) {
				return kw
			}
		}
	}
	return ""
}

func presalesCalmReply(reason, summary string) string {
	base := "很抱歉让您久等或体验不顺，您反馈的问题（" + reason + "）我已记录"
	if summary != "" {
		base += "，已核对需求（" + summary + "）也一并整理"
	}
	return base + "，现在为您转交人工客服同事继续跟进，您无需重复说明。以上仅为给客服的建议话术，须人工审阅后手动发送。"
}

// EvaluateEscalation 判定技术通道或情绪通道的早期人工介入信号。
// 情绪信号优先于技术信号返回，保证顾客已明显不耐烦时先给出安抚与免重复询问的交接摘要。
func EvaluateEscalation(in EscalationInput) EscalationSignal {
	summary := FormatDemandSummaryText(in.Demand)
	if summary == "" {
		d := in.Demand
		text := in.CustomerWords + " " + in.Objective
		if m := presalesDraftStyleRe.FindString(text); m != "" {
			d.Styles = []string{m}
		}
		if m := presalesDraftBudgetRe.FindStringSubmatch(text); m != nil {
			if fen, ok := parseYuanToFen(m[1]); ok && fen > 0 {
				d.BudgetFen = &fen
			}
		}
		summary = FormatDemandSummaryText(d)
	}
	if summary == "" {
		raw := strings.TrimSpace(in.CustomerWords)
		if raw == "" {
			raw = strings.TrimSpace(in.Objective)
		}
		if r := []rune(raw); len(r) > 60 {
			raw = string(r[:60]) + "…"
		}
		if raw != "" {
			summary = "顾客原话要点：" + raw
		}
	}
	emotionalSignal := func(code, reason string) EscalationSignal {
		return EscalationSignal{
			Kind:               EscalationEmotional,
			ReasonCode:         code,
			Reason:             reason,
			Summary:            summary,
			SuggestedCalmReply: presalesCalmReply(reason, summary),
		}
	}

	if kw := presalesEmotionalHit(in.CustomerWords, in.Objective); kw != "" {
		return emotionalSignal("emotional_keyword", "顾客出现明显情绪摩擦信号（命中“"+kw+"”）")
	}
	if in.UnresolvedClarifyRounds >= 2 {
		return emotionalSignal("unresolved_clarify_rounds", fmt.Sprintf("同一条件连续澄清未解决已达 %d 轮", in.UnresolvedClarifyRounds))
	}
	if in.ConsecutiveRejections >= 2 {
		return emotionalSignal("consecutive_rejections", fmt.Sprintf("顾客连续拒绝推荐已达 %d 次", in.ConsecutiveRejections))
	}

	if in.StoreAuthorized != nil && !*in.StoreAuthorized {
		return EscalationSignal{
			Kind:       EscalationTechnical,
			ReasonCode: "missing_store_authorization",
			Reason:     "缺失当前门店授权，无法继续实时查证",
			Summary:    summary,
		}
	}
	switch strings.ToLower(strings.TrimSpace(in.Operation)) {
	case OpOrder, OpSend, OpAfterSales:
		return EscalationSignal{
			Kind:       EscalationTechnical,
			ReasonCode: "out_of_scope_action",
			Reason:     "顾客请求超出售前咨询范围（" + strings.ToLower(strings.TrimSpace(in.Operation)) + "）",
			Summary:    summary,
		}
	}
	if in.StoreDataExpired || in.StoreDataUnavailable {
		reason, code := "门店实时资料已过期，须人工核实", "store_data_expired"
		if !in.StoreDataExpired {
			reason, code = "门店实时数据源暂不可用，须人工核实", "store_data_unavailable"
		}
		return EscalationSignal{Kind: EscalationTechnical, ReasonCode: code, Reason: reason, Summary: summary}
	}

	return EscalationSignal{Kind: EscalationNone, Summary: summary}
}

// DemandSummary 是多轮续接中已核实的顾客需求槽位。
type DemandSummary struct {
	Styles         []string `json:"styles,omitempty"`
	PrimaryColor   string   `json:"primary_color,omitempty"`
	FallbackColors []string `json:"fallback_colors,omitempty"`
	ChestCM        int      `json:"chest_cm,omitempty"`
	WaistCM        int      `json:"waist_cm,omitempty"`
	Quantity       int      `json:"quantity,omitempty"`
	BudgetFen      *int64   `json:"budget_fen,omitempty"`
	Occasion       string   `json:"occasion,omitempty"`
}

// SummarizeDemand 从已核对的 CustomerDemand 提取可跨轮沿用的槽位（不携带顾客原话）。
func SummarizeDemand(d CustomerDemand) DemandSummary {
	out := DemandSummary{
		BudgetFen: d.BudgetFen, Occasion: d.Occasion,
	}
	if d.Fit != nil {
		out.Styles = append([]string(nil), d.Fit.Styles...)
		out.PrimaryColor = d.Fit.PrimaryColor
		out.FallbackColors = append([]string(nil), d.Fit.FallbackColors...)
		out.ChestCM = d.Fit.ChestCM
		out.WaistCM = d.Fit.WaistCM
		out.Quantity = d.Fit.Quantity
	}
	return out
}

// FormatDemandSummaryText 生成供人工客服快速阅读的紧凑需求摘要（款号/颜色/净体围/预算等）。
func FormatDemandSummaryText(d DemandSummary) string {
	var parts []string
	if len(d.Styles) > 0 {
		parts = append(parts, "款号 "+strings.Join(d.Styles, "/"))
	}
	if d.PrimaryColor != "" {
		parts = append(parts, "颜色 "+d.PrimaryColor)
	}
	if len(d.FallbackColors) > 0 {
		parts = append(parts, "备选色 "+strings.Join(d.FallbackColors, "/"))
	}
	var measures []string
	if d.ChestCM > 0 {
		measures = append(measures, fmt.Sprintf("净胸围 %dcm", d.ChestCM))
	}
	if d.WaistCM > 0 {
		measures = append(measures, fmt.Sprintf("净腰围 %dcm", d.WaistCM))
	}
	if len(measures) > 0 {
		parts = append(parts, "净体围 "+strings.Join(measures, " "))
	}
	if d.Quantity > 0 {
		parts = append(parts, fmt.Sprintf("数量 %d 件", d.Quantity))
	}
	if d.BudgetFen != nil && *d.BudgetFen > 0 {
		parts = append(parts, fmt.Sprintf("预算 %d.%02d 元/件", *d.BudgetFen/100, *d.BudgetFen%100))
	}
	if d.Occasion != "" {
		parts = append(parts, "场合 "+d.Occasion)
	}
	return strings.Join(parts, "；")
}

type demandCardWire struct {
	Slots             DemandSummary `json:"slots"`
	RecentTurns       []string      `json:"recent_turns"`
	ExternalizedTurns int           `json:"externalized_turns"`
}

// BuildStructuredDemandCard 生成确定性的紧凑 JSON 状态卡：只保留已核实槽位与最近至多 2 条原话，
// 更早的原话仅以条数外置计数（externalized_turns），不重新注入模型上下文，避免槽位漂移与上下文膨胀。
func BuildStructuredDemandCard(d DemandSummary, recentTurns []string) string {
	trimmed := make([]string, 0, len(recentTurns))
	for _, turn := range recentTurns {
		if s := strings.TrimSpace(turn); s != "" {
			trimmed = append(trimmed, turn)
		}
	}
	omitted := 0
	if len(trimmed) > 2 {
		omitted = len(trimmed) - 2
		trimmed = trimmed[len(trimmed)-2:]
	}
	if trimmed == nil {
		trimmed = []string{}
	}
	wire := demandCardWire{Slots: d, RecentTurns: trimmed, ExternalizedTurns: omitted}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(wire); err != nil {
		return "{}"
	}
	return strings.TrimSuffix(buf.String(), "\n")
}
