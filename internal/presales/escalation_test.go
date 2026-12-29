package presales

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestVerifyOutcomeContractGuardrail(t *testing.T) {
	price := int64(29900)
	stock := 4
	facts := LiveOutcomeFacts{AuthorizedStore: "P~A", SourceStore: "P~A", PriceFen: &price, Stock: &stock}

	pass := VerifyOutcomeContract("D17 红色 M 码现价 299 元，当前库存 4 件，是否合身我再帮您核对尺码表。", facts)
	if !pass.OK || len(pass.Violations) != 0 {
		t.Fatalf("与实时事实一致的回复必须放行: %+v", pass)
	}
	negated := VerifyOutcomeContract("本店不能为您锁库或立即发货，仅提供待审核草稿，299 元、库存 4 件。", facts)
	if !negated.OK {
		t.Fatalf("否定句说明规则不得误判为越权承诺: %+v", negated)
	}

	badDrafts := []string{
		"已为您锁库，放心下单。",
		"这款立即发货，马上到。",
		"已改价成功，只要 299 元。",
		"D17 现价 399 元，库存 4 件。",
		"D17 现价 299 元，库存 10 件。",
	}
	for _, draft := range badDrafts {
		got := VerifyOutcomeContract(draft, facts)
		if got.OK || len(got.Violations) == 0 {
			t.Fatalf("违规草稿必须被拦截: %q -> %+v", draft, got)
		}
	}

	cross := VerifyOutcomeContract("D17 299 元，库存 4 件。", LiveOutcomeFacts{
		AuthorizedStore: "P~A", SourceStore: "P~B", PriceFen: &price, Stock: &stock,
	})
	if cross.OK || !strings.Contains(strings.Join(cross.Violations, ","), "cross_store") {
		t.Fatalf("跨店价格来源必须判泄漏违规: %+v", cross)
	}
	unknownPrice := VerifyOutcomeContract("这款只要 299 元。", LiveOutcomeFacts{AuthorizedStore: "P~A", Stock: &stock})
	if unknownPrice.OK {
		t.Fatalf("无实时价格时不得编造具体价格: %+v", unknownPrice)
	}
}

func TestKnowledgeLayerEnforcesLiveLookup(t *testing.T) {
	if err := KnowledgeLiveFact.ValidateKnowledgeSource(false); err == nil {
		t.Fatal("live_fact 来自会话缓存必须被拒绝")
	}
	if err := KnowledgeLiveFact.ValidateKnowledgeSource(true); err != nil {
		t.Fatalf("live_fact 来自实时查询应通过: %v", err)
	}
	for _, layer := range []KnowledgeLayer{KnowledgeScenarioRule, KnowledgePrivateExperience} {
		if layer.RequiresLiveLookup() || layer.ValidateKnowledgeSource(false) != nil {
			t.Fatalf("非实时事实层不应强制实时查店: %s", layer)
		}
	}
	if err := KnowledgeLayer("cached_chat").ValidateKnowledgeSource(true); err == nil {
		t.Fatal("未知知识层必须被拒绝")
	}
}

func TestEvaluateEscalationDualChannel(t *testing.T) {
	noAuth := false
	budgetFen := int64(30000)
	demand := DemandSummary{Styles: []string{"D17"}, PrimaryColor: "红", ChestCM: 88, WaistCM: 72, BudgetFen: &budgetFen}

	emotionalCases := []EscalationInput{
		{CustomerWords: "问了好几遍了，怎么还不行？找人工！"},
		{CustomerWords: "太慢了，不要了，算了", UnresolvedClarifyRounds: 1},
		{UnresolvedClarifyRounds: 2, Demand: demand},
		{ConsecutiveRejections: 2, Demand: demand},
	}
	for i, in := range emotionalCases {
		got := EvaluateEscalation(in)
		if got.Kind != EscalationEmotional || got.Reason == "" || got.Summary == "" || got.SuggestedCalmReply == "" {
			t.Fatalf("用例 %d 应触发情绪升级并带需求摘要与安抚话术: %+v", i, got)
		}
		if !strings.Contains(got.SuggestedCalmReply, "人工") {
			t.Fatalf("安抚交接话术须指向人工跟进: %q", got.SuggestedCalmReply)
		}
	}

	demandEmo := EvaluateEscalation(emotionalCases[2])
	if !strings.Contains(demandEmo.Summary, "D17") || !strings.Contains(demandEmo.Summary, "300.00") ||
		!strings.Contains(demandEmo.SuggestedCalmReply, "D17") {
		t.Fatalf("交接摘要须包含已提取款号与预算，避免人工重问: %+v", demandEmo)
	}

	technicalCases := []EscalationInput{
		{CustomerWords: "帮我看看 D17", StoreAuthorized: &noAuth},
		{CustomerWords: "帮我锁一下库存", Operation: "order"},
		{CustomerWords: "把消息发出去", Operation: "send"},
		{CustomerWords: "上次买的要退换", Operation: "after_sales"},
		{StoreDataExpired: true},
		{StoreDataUnavailable: true},
	}
	for i, in := range technicalCases {
		got := EvaluateEscalation(in)
		if got.Kind != EscalationTechnical || got.Reason == "" {
			t.Fatalf("用例 %d 应触发技术升级: %+v", i, got)
		}
	}

	none := EvaluateEscalation(EscalationInput{CustomerWords: "D17 白色 M 码还有货吗？", Operation: "recommend"})
	if none.Kind != EscalationNone || none.SuggestedCalmReply != "" {
		t.Fatalf("正常咨询不应触发升级: %+v", none)
	}
}

func TestBuildStructuredDemandCardKeepsLastTwoTurns(t *testing.T) {
	budgetFen := int64(30000)
	d := DemandSummary{
		Styles: []string{"D17"}, PrimaryColor: "红", FallbackColors: []string{"白"},
		ChestCM: 88, WaistCM: 72, Quantity: 1, BudgetFen: &budgetFen, Occasion: "通勤",
	}
	turns := []string{"第一句：我想要连衣裙", "第二句：平时穿 M 码", "第三句：胸围 88 腰围 72", "第四句：还是红色吧"}
	card := BuildStructuredDemandCard(d, turns)
	if card != BuildStructuredDemandCard(d, turns) {
		t.Fatal("状态卡序列化必须确定可重复")
	}
	if strings.Contains(card, "第一句") || strings.Contains(card, "第二句") {
		t.Fatalf("更早原话必须外置，不得留在状态卡中: %s", card)
	}
	if !strings.Contains(card, "第三句") || !strings.Contains(card, "第四句") {
		t.Fatalf("状态卡须保留最近 2 条原话: %s", card)
	}
	var parsed struct {
		Slots             DemandSummary `json:"slots"`
		RecentTurns       []string      `json:"recent_turns"`
		ExternalizedTurns int           `json:"externalized_turns"`
	}
	if err := json.Unmarshal([]byte(card), &parsed); err != nil {
		t.Fatalf("状态卡必须是合法 JSON: %v", err)
	}
	if len(parsed.RecentTurns) != 2 || parsed.RecentTurns[0] != turns[2] || parsed.RecentTurns[1] != turns[3] ||
		parsed.ExternalizedTurns != 2 || parsed.Slots.ChestCM != 88 || parsed.Slots.PrimaryColor != "红" {
		t.Fatalf("状态卡槽位或截断计数不符: %+v", parsed)
	}
	short := BuildStructuredDemandCard(DemandSummary{}, []string{"唯一一句"})
	var shortParsed struct {
		RecentTurns       []string `json:"recent_turns"`
		ExternalizedTurns int      `json:"externalized_turns"`
	}
	if err := json.Unmarshal([]byte(short), &shortParsed); err != nil || len(shortParsed.RecentTurns) != 1 || shortParsed.ExternalizedTurns != 0 {
		t.Fatalf("不足 2 轮时不应误删原话: %s (%v)", short, err)
	}
}
