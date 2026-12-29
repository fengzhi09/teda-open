package budget

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func makeTestAttempt(id, goal, run, phase, currency string, inTok, outTok, inRate, outRate int64, start time.Time, dur time.Duration) Attempt {
	end := start.Add(dur)
	a := Attempt{
		ID:      id,
		GoalID:  goal,
		RunID:   run,
		PhaseID: phase,
		Model:   Model{Requested: "m", Actual: "m", Pricing: "ref-m"},
		Usage: Usage{
			Input:  KnownTokens(inTok, "sdk.receipt"),
			Output: KnownTokens(outTok, "sdk.receipt"),
		},
		StartedAt: start,
		EndedAt:   &end,
	}
	if currency != "" && (inRate > 0 || outRate > 0) {
		a.Price = PriceRevision{
			ID:          "p-" + currency,
			Currency:    currency,
			InputRate:   inRate,
			OutputRate:  outRate,
			Source:      "synthetic",
			EffectiveAt: start,
		}
	}
	return a
}

func TestControlPolicyDefaultsAndValidation(t *testing.T) {
	// 默认零值：关闭且不施加任何限制
	var zero ControlPolicy
	if err := zero.Validate(); err != nil {
		t.Fatalf("zero policy must be valid: %v", err)
	}
	if zero.HasAnyLimit() {
		t.Fatal("zero policy must not report active limits")
	}

	t0 := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	l := NewLedger()
	if err := l.Add(makeTestAttempt("a1", "g1", "r1", "execute", "CNY", 1_000_000, 1_000_000, 10_000_000, 20_000_000, t0, 2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	eval, err := EvaluateControl(zero, l, Filter{GoalID: "g1"}, ControlObservation{
		Time: TimeObservation{Now: t0.Add(3 * time.Hour), IdleElapsed: time.Hour, CallElapsed: time.Hour, ChatElapsed: time.Hour},
	})
	if err != nil {
		t.Fatalf("evaluate disabled policy: %v", err)
	}
	if eval.Enabled || eval.Triggered || len(eval.Triggers) != 0 {
		t.Fatalf("disabled policy must never trigger: %+v", eval)
	}
	if eval.CumulativeWall != 2*time.Hour {
		t.Fatalf("wall clock still reported: got %v", eval.CumulativeWall)
	}

	// Enabled 但未选择任何具体限制时同样不强加默认限制
	emptyEnabled := ControlPolicy{Enabled: true}
	if emptyEnabled.HasAnyLimit() {
		t.Fatal("enabled policy with no limits must not impose defaults")
	}
	eval2, err := EvaluateControl(emptyEnabled, l, Filter{GoalID: "g1"}, ControlObservation{
		Time: TimeObservation{Now: t0.Add(3 * time.Hour), IdleElapsed: time.Hour, CallElapsed: time.Hour},
	})
	if err != nil {
		t.Fatal(err)
	}
	if eval2.Triggered {
		t.Fatalf("enabled policy without selected limits must not trigger: %+v", eval2)
	}

	// 拒绝非法配置
	badCases := []ControlPolicy{
		{Enabled: true, Cost: CostPolicy{Enabled: true, Currency: ""}},
		{Enabled: true, Cost: CostPolicy{Enabled: true, Currency: "EUR", LimitMicros: 100}},
		{Enabled: true, Cost: CostPolicy{Enabled: true, Currency: "CNY", LimitMicros: -1}},
		{Enabled: false, Cost: CostPolicy{Currency: "JPY"}},
		{Enabled: true, Time: TimeBudget{IdleTimeout: -time.Second}},
		{Enabled: true, Time: TimeBudget{Deadline: &time.Time{}}},
	}
	for i, p := range badCases {
		if err := p.Validate(); !errors.Is(err, ErrInvalidRecord) {
			t.Fatalf("case %d: want ErrInvalidRecord, got %v", i, err)
		}
	}
}

func TestEvaluateControlSameCurrencyExactNoDoubleCountAndCrossCurrency(t *testing.T) {
	t0 := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	l := NewLedger()
	// 子尝试与父汇总尝试（Covers 去重）：每百万输入 1 元，输出 2 元
	// child: 100k in + 50k out = 0.2 CNY (200_000 micros)
	// parent covers child: 150k in + 50k out = 0.25 CNY (250_000 micros) -> 不应重复相加为 0.45 CNY！
	child := makeTestAttempt("child-1", "g1", "r1", "sub", "CNY", 100_000, 50_000, 1_000_000, 2_000_000, t0, time.Minute)
	parent := makeTestAttempt("parent-1", "g1", "r1", "exec", "CNY", 150_000, 50_000, 1_000_000, 2_000_000, t0, 2*time.Minute)
	parent.Covers = []string{"child-1"}
	if err := l.Add(child); err != nil {
		t.Fatal(err)
	}
	if err := l.Add(parent); err != nil {
		t.Fatal(err)
	}

	// 阈值恰好等于 250_000 micros -> 未超限
	polExact := ControlPolicy{Enabled: true, Cost: CostPolicy{Enabled: true, Currency: "CNY", LimitMicros: 250_000}}
	eval, err := EvaluateControl(polExact, l, Filter{GoalID: "g1"}, ControlObservation{Time: TimeObservation{Now: t0.Add(3 * time.Minute)}})
	if err != nil {
		t.Fatal(err)
	}
	if eval.Triggered {
		t.Fatalf("exact match at limit with covered child must not double-count or trigger: %+v", eval)
	}

	// 增加 1 输入 token（在 1 元/百万单价下 = 1 nanomicro），总价 250_000 + 1n > 250_000 -> 必须触发！
	tiny := makeTestAttempt("tiny-1", "g1", "r1", "tiny", "CNY", 1, 0, 1_000_000, 2_000_000, t0.Add(2*time.Minute), time.Second)
	if err := l.Add(tiny); err != nil {
		t.Fatal(err)
	}
	eval, err = EvaluateControl(polExact, l, Filter{GoalID: "g1"}, ControlObservation{Time: TimeObservation{Now: t0.Add(3 * time.Minute)}})
	if err != nil {
		t.Fatal(err)
	}
	if !eval.Triggered || !eval.HasTrigger(TriggerCostExceeded) || len(eval.Triggers) != 1 {
		t.Fatalf("nanomicro overflow over limit must trigger TriggerCostExceeded: %+v", eval)
	}
	if eval.Triggers[0].Category != CategoryCost {
		t.Fatalf("want CategoryCost, got %q", eval.Triggers[0].Category)
	}

	// 加入 USD 记录：即使 CNY 阈值很大（100 CNY），也不得将 USD 换算或免提醒，必须触发 TriggerCrossCurrency 且分币种保留原始合计
	usd := makeTestAttempt("usd-1", "g1", "r2", "exec", "USD", 500_000, 0, 1_000_000, 2_000_000, t0.Add(3*time.Minute), time.Minute)
	if err := l.Add(usd); err != nil {
		t.Fatal(err)
	}
	polHighCNY := ControlPolicy{Enabled: true, Cost: CostPolicy{Enabled: true, Currency: "CNY", LimitMicros: 100_000_000}}
	evalCross, err := EvaluateControl(polHighCNY, l, Filter{GoalID: "g1"}, ControlObservation{Time: TimeObservation{Now: t0.Add(5 * time.Minute)}})
	if err != nil {
		t.Fatal(err)
	}
	if !evalCross.Triggered || !evalCross.HasTrigger(TriggerCrossCurrency) || evalCross.HasTrigger(TriggerCostExceeded) {
		t.Fatalf("USD attempt under CNY policy must trigger TriggerCrossCurrency only: %+v", evalCross)
	}
	if len(evalCross.ForeignCurrencies) != 1 || evalCross.ForeignCurrencies[0].Currency != "USD" || evalCross.ForeignCurrencies[0].KnownMicros != 500_000 {
		t.Fatalf("foreign raw total must stay unconverted: %+v", evalCross.ForeignCurrencies)
	}
	if len(evalCross.ByCurrency) != 2 {
		t.Fatalf("want 2 separate currency totals, got %+v", evalCross.ByCurrency)
	}
}

func TestEvaluateControlUnknownNeverAutoExemptsAndInFlightPlaceholder(t *testing.T) {
	t0 := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	l := NewLedger()
	// 在途尝试，尚未收到用量事件
	inFlight := Attempt{
		ID:      "att-inflight",
		GoalID:  "g1",
		RunID:   "r1",
		PhaseID: "execute",
		Model:   Model{Requested: "m", Pricing: "ref-m"},
		Price: PriceRevision{
			ID: "p1", Currency: "CNY", InputRate: 1_000_000, OutputRate: 2_000_000,
			Source: "synthetic", EffectiveAt: t0,
		},
		Usage:     Usage{Input: UnknownTokens("执行器尚未报告用量"), Output: UnknownTokens("执行器尚未报告用量")},
		StartedAt: t0,
	}
	if err := l.Add(inFlight); err != nil {
		t.Fatal(err)
	}
	pol := ControlPolicy{Enabled: true, Cost: CostPolicy{Enabled: true, Currency: "CNY", LimitMicros: 10_000_000}}

	// 默认不忽略：在途未知记录立即触发 TriggerCostUnknown，绝不按零元免提醒
	evalStrict, err := EvaluateControl(pol, l, Filter{GoalID: "g1"}, ControlObservation{Time: TimeObservation{Now: t0.Add(time.Second)}})
	if err != nil {
		t.Fatal(err)
	}
	if !evalStrict.Triggered || !evalStrict.HasTrigger(TriggerCostUnknown) {
		t.Fatalf("unknown cost must trigger TriggerCostUnknown: %+v", evalStrict)
	}

	// 运行时声明该在途阶段刚启动尚未收到任何用量事件时暂不误报
	evalIgnore, err := EvaluateControl(pol, l, Filter{GoalID: "g1"}, ControlObservation{
		Time:                     TimeObservation{Now: t0.Add(time.Second)},
		IgnoreUnreportedInFlight: []string{"att-inflight"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if evalIgnore.Triggered {
		t.Fatalf("unreported in-flight placeholder should be deferred until first report or finish: %+v", evalIgnore)
	}

	// 一旦结束（EndedAt != nil），即使误传在 ignore 列表中也绝不能忽略
	ended := t0.Add(2 * time.Second)
	finished := inFlight
	finished.ID = "att-finished-unknown"
	finished.EndedAt = &ended
	if err := l.Add(finished); err != nil {
		t.Fatal(err)
	}
	evalFin, err := EvaluateControl(pol, l, Filter{GoalID: "g1"}, ControlObservation{
		Time:                     TimeObservation{Now: t0.Add(3 * time.Second)},
		IgnoreUnreportedInFlight: []string{"att-inflight", "att-finished-unknown"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !evalFin.Triggered || !evalFin.HasTrigger(TriggerCostUnknown) {
		t.Fatalf("finished unknown attempt must never be ignored: %+v", evalFin)
	}

	// 仅有上下文窗口非回执证据也必须触发未知提醒，不能充当消费
	ctxOnly := Attempt{
		ID:      "att-ctx-only",
		GoalID:  "g1",
		RunID:   "r2",
		PhaseID: "execute",
		Model:   Model{Requested: "m", Pricing: "ref-m"},
		Price: PriceRevision{
			ID: "p1", Currency: "CNY", InputRate: 1_000_000, OutputRate: 2_000_000,
			Source: "synthetic", EffectiveAt: t0,
		},
		Usage: Usage{
			Input:  NonReceiptTokens(EvidenceContextUsage, "acp", "context window is not turn usage"),
			Output: UnknownTokens("missing output"),
		},
		StartedAt: t0,
		EndedAt:   &ended,
	}
	l2 := NewLedger()
	if err := l2.Add(ctxOnly); err != nil {
		t.Fatal(err)
	}
	evalCtx, err := EvaluateControl(pol, l2, Filter{GoalID: "g1"}, ControlObservation{Time: TimeObservation{Now: t0.Add(3 * time.Second)}})
	if err != nil {
		t.Fatal(err)
	}
	if !evalCtx.Triggered || !evalCtx.HasTrigger(TriggerCostUnknown) {
		t.Fatalf("context-only evidence must trigger TriggerCostUnknown: %+v", evalCtx)
	}
}

func TestEvaluateControlDistinguishesTimeCategoriesAndUnionWallClock(t *testing.T) {
	t0 := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	l := NewLedger()
	// 两个完全重叠的并行阶段 [0, 5m] 和 [2m, 6m]，并集墙钟 = 6m（不是 9m）
	if err := l.Add(makeTestAttempt("p1", "g1", "r1", "plan", "CNY", 100, 100, 1_000_000, 2_000_000, t0, 5*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := l.Add(makeTestAttempt("p2", "g1", "r1", "impl", "CNY", 100, 100, 1_000_000, 2_000_000, t0.Add(2*time.Minute), 4*time.Minute)); err != nil {
		t.Fatal(err)
	}

	dl := t0.Add(10 * time.Minute)
	pol := ControlPolicy{
		Enabled: true,
		Time: TimeBudget{
			MaxCumulative: 8 * time.Minute,
			Deadline:      &dl,
			IdleTimeout:   3 * time.Minute,
			CallTimeout:   2 * time.Minute,
			ChatTimeout:   5 * time.Minute,
		},
	}

	// 并发并集为 6m < 8m，所以 cumulative 未超；idle=3m 触发无进展；call=1m 未触发；chat=5m 触发超时；now < dl 未到期
	eval, err := EvaluateControl(pol, l, Filter{GoalID: "g1"}, ControlObservation{
		Time: TimeObservation{
			Now:         t0.Add(6 * time.Minute),
			IdleElapsed: 3 * time.Minute,
			CallElapsed: 1 * time.Minute,
			ChatElapsed: 5 * time.Minute,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if eval.CumulativeWall != 6*time.Minute {
		t.Fatalf("want union wall clock 6m, got %v", eval.CumulativeWall)
	}
	if eval.HasTrigger(TriggerCumulativeTime) || eval.HasTrigger(TriggerDeadline) || eval.HasTrigger(TriggerCallTimeout) {
		t.Fatalf("unexpected timing/call triggers: %+v", eval.Triggers)
	}
	if !eval.HasTrigger(TriggerIdle) || !eval.HasTrigger(TriggerChatTimeout) {
		t.Fatalf("want idle + chat triggers, got %+v", eval.Triggers)
	}
	// 验证大类严格区分
	if TriggerIdle.Category() != CategoryIdle || TriggerChatTimeout.Category() != CategoryTimeout ||
		TriggerCallTimeout.Category() != CategoryTimeout || TriggerCumulativeTime.Category() != CategoryTiming ||
		TriggerDeadline.Category() != CategoryTiming || TriggerCostExceeded.Category() != CategoryCost {
		t.Fatal("trigger categories must stay strictly distinct")
	}

	// 再增加独立区间 [8m, 10m] -> 累计并集 8m，同时到达 deadline 10m 与 call 2m
	if err := l.Add(makeTestAttempt("p3", "g1", "r2", "exec", "CNY", 100, 100, 1_000_000, 2_000_000, t0.Add(8*time.Minute), 2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	eval2, err := EvaluateControl(pol, l, Filter{GoalID: "g1"}, ControlObservation{
		Time: TimeObservation{
			Now:         t0.Add(10 * time.Minute),
			IdleElapsed: 0,
			CallElapsed: 2 * time.Minute,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !eval2.HasTrigger(TriggerCumulativeTime) || !eval2.HasTrigger(TriggerDeadline) || !eval2.HasTrigger(TriggerCallTimeout) {
		t.Fatalf("want cumulative+deadline+call triggers, got %+v", eval2.Triggers)
	}
	if eval2.HasTrigger(TriggerIdle) || eval2.HasTrigger(TriggerChatTimeout) {
		t.Fatalf("idle/chat should not trigger: %+v", eval2.Triggers)
	}
}

func TestAcknowledgeEvaluationPreventsLoopAndRetriggersOnNewUsage(t *testing.T) {
	t0 := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	l := NewLedger()
	// 1.2 CNY > 1.0 CNY
	if err := l.Add(makeTestAttempt("a1", "g1", "r1", "p1", "CNY", 1_200_000, 0, 1_000_000, 2_000_000, t0, time.Minute)); err != nil {
		t.Fatal(err)
	}
	// 一条未知成本尝试 + 一条 USD 尝试
	end := t0.Add(time.Minute)
	if err := l.Add(Attempt{
		ID: "u1", GoalID: "g1", RunID: "r1", PhaseID: "p2",
		Usage:     Usage{Input: UnknownTokens("no receipt"), Output: UnknownTokens("no receipt")},
		StartedAt: t0, EndedAt: &end,
	}); err != nil {
		t.Fatal(err)
	}
	if err := l.Add(makeTestAttempt("f1", "g1", "r1", "p3", "USD", 100_000, 0, 1_000_000, 2_000_000, t0, time.Minute)); err != nil {
		t.Fatal(err)
	}

	dl := t0.Add(30 * time.Second)
	pol := ControlPolicy{
		Enabled: true,
		Cost:    CostPolicy{Enabled: true, Currency: "CNY", LimitMicros: 1_000_000},
		Time:    TimeBudget{MaxCumulative: time.Minute, Deadline: &dl},
	}
	obs := ControlObservation{Time: TimeObservation{Now: t0.Add(2 * time.Minute)}}
	eval1, err := EvaluateControl(pol, l, Filter{GoalID: "g1"}, obs)
	if err != nil {
		t.Fatal(err)
	}
	if !eval1.HasTrigger(TriggerCostExceeded) || !eval1.HasTrigger(TriggerCostUnknown) ||
		!eval1.HasTrigger(TriggerCrossCurrency) || !eval1.HasTrigger(TriggerCumulativeTime) || !eval1.HasTrigger(TriggerDeadline) {
		t.Fatalf("expected all 5 triggers, got %+v", eval1.Triggers)
	}

	// 用户确认继续后，同一基线下不再重复触发死循环
	ack := AcknowledgeEvaluation(1, pol, eval1, nil)
	obs.Ack = &ack
	evalAfterAck, err := EvaluateControl(pol, l, Filter{GoalID: "g1"}, obs)
	if err != nil {
		t.Fatal(err)
	}
	if evalAfterAck.Triggered {
		t.Fatalf("acknowledged watermark must not re-trigger without new usage: %+v", evalAfterAck.Triggers)
	}

	// 1) 新增 CNY 消耗 -> 必须重新触发 TriggerCostExceeded
	if err := l.Add(makeTestAttempt("a2", "g1", "r2", "p1", "CNY", 100_000, 0, 1_000_000, 2_000_000, t0.Add(2*time.Minute), time.Minute)); err != nil {
		t.Fatal(err)
	}
	evalNewCost, err := EvaluateControl(pol, l, Filter{GoalID: "g1"}, obs)
	if err != nil {
		t.Fatal(err)
	}
	if !evalNewCost.HasTrigger(TriggerCostExceeded) || evalNewCost.HasTrigger(TriggerCostUnknown) || evalNewCost.HasTrigger(TriggerCrossCurrency) {
		t.Fatalf("new CNY usage must re-trigger cost only: %+v", evalNewCost.Triggers)
	}

	// 2) 新增未知成本尝试 -> 必须重新触发 TriggerCostUnknown
	ack = AcknowledgeEvaluation(1, pol, evalNewCost, &ack)
	obs.Ack = &ack
	end2 := t0.Add(3 * time.Minute)
	if err := l.Add(Attempt{
		ID: "u2", GoalID: "g1", RunID: "r2", PhaseID: "p2",
		Usage:     Usage{Input: UnknownTokens("missing again"), Output: UnknownTokens("missing again")},
		StartedAt: t0.Add(2 * time.Minute), EndedAt: &end2,
	}); err != nil {
		t.Fatal(err)
	}
	evalNewUnknown, err := EvaluateControl(pol, l, Filter{GoalID: "g1"}, obs)
	if err != nil {
		t.Fatal(err)
	}
	if !evalNewUnknown.HasTrigger(TriggerCostUnknown) || evalNewUnknown.HasTrigger(TriggerCostExceeded) {
		t.Fatalf("new unknown attempt must re-trigger unknown only: %+v", evalNewUnknown.Triggers)
	}

	// 3) 新增外币消耗 -> 必须重新触发 TriggerCrossCurrency
	ack = AcknowledgeEvaluation(1, pol, evalNewUnknown, &ack)
	obs.Ack = &ack
	if err := l.Add(makeTestAttempt("f2", "g1", "r2", "p3", "USD", 50_000, 0, 1_000_000, 2_000_000, t0.Add(3*time.Minute), time.Minute)); err != nil {
		t.Fatal(err)
	}
	evalNewForeign, err := EvaluateControl(pol, l, Filter{GoalID: "g1"}, obs)
	if err != nil {
		t.Fatal(err)
	}
	if !evalNewForeign.HasTrigger(TriggerCrossCurrency) {
		t.Fatalf("new foreign currency usage must re-trigger cross_currency: %+v", evalNewForeign.Triggers)
	}
	if !evalNewForeign.HasTrigger(TriggerCumulativeTime) {
		t.Fatalf("new non-overlapping duration must re-trigger cumulative_time_exceeded: %+v", evalNewForeign.Triggers)
	}
}

func TestAcknowledgeEvaluationNeverPermanentlyBypassCumulativeOrDeadline(t *testing.T) {
	t0 := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	l := NewLedger()
	if err := l.Add(makeTestAttempt("t1", "g1", "r1", "p1", "CNY", 100, 100, 1_000_000, 2_000_000, t0, 5*time.Minute)); err != nil {
		t.Fatal(err)
	}
	dl := t0.Add(4 * time.Minute)
	pol := ControlPolicy{
		Enabled: true,
		Time: TimeBudget{
			MaxCumulative: 5 * time.Minute,
			Deadline:      &dl,
		},
	}

	// 初始评估（t0+5m）：同时触发累计时间与截止时间
	obs1 := ControlObservation{Time: TimeObservation{Now: t0.Add(5 * time.Minute)}}
	eval1, err := EvaluateControl(pol, l, Filter{GoalID: "g1"}, obs1)
	if err != nil {
		t.Fatal(err)
	}
	if !eval1.HasTrigger(TriggerCumulativeTime) || !eval1.HasTrigger(TriggerDeadline) {
		t.Fatalf("expected cumulative + deadline triggers, got %+v", eval1.Triggers)
	}

	// 本次继续确认：相同证据下（相同墙钟 5m、相同时刻 t0+5m）不再反复弹
	ack := AcknowledgeEvaluation(1, pol, eval1, nil)
	if ack.AckCumulativeWall != 5*time.Minute || !ack.AckDeadlineAt.Equal(t0.Add(5*time.Minute)) {
		t.Fatalf("expected watermarks 5m and t0+5m, got %+v", ack)
	}
	obs1.Ack = &ack
	evalSame, err := EvaluateControl(pol, l, Filter{GoalID: "g1"}, obs1)
	if err != nil {
		t.Fatal(err)
	}
	if evalSame.Triggered {
		t.Fatalf("same evidence must not re-trigger: %+v", evalSame.Triggers)
	}

	// 1. 仅增加重叠区间（墙钟仍为 5m）且时钟未前进：不误弹
	if err := l.Add(makeTestAttempt("t-overlap", "g1", "r1", "p2", "CNY", 100, 100, 1_000_000, 2_000_000, t0.Add(time.Minute), 2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	evalOverlap, err := EvaluateControl(pol, l, Filter{GoalID: "g1"}, obs1)
	if err != nil {
		t.Fatal(err)
	}
	if evalOverlap.Triggered {
		t.Fatalf("overlapping interval without wall growth or clock advance must not re-trigger: %+v", evalOverlap.Triggers)
	}

	// 2. 新增非重叠执行时间（墙钟增长到 6m > 水位 5m）：必须再次触发 TriggerCumulativeTime，绝不永久放行
	if err := l.Add(makeTestAttempt("t2", "g1", "r2", "p1", "CNY", 100, 100, 1_000_000, 2_000_000, t0.Add(6*time.Minute), time.Minute)); err != nil {
		t.Fatal(err)
	}
	evalMoreWall, err := EvaluateControl(pol, l, Filter{GoalID: "g1"}, obs1)
	if err != nil {
		t.Fatal(err)
	}
	if !evalMoreWall.HasTrigger(TriggerCumulativeTime) || evalMoreWall.HasTrigger(TriggerDeadline) {
		t.Fatalf("wall growth alone must re-trigger cumulative only, got %+v", evalMoreWall.Triggers)
	}

	// 3. 确认 6m 水位后，仅时钟推进到 t0+7m（> AckDeadlineAt t0+5m）：必须再次触发 TriggerDeadline（继续不等于改期限）
	ack = AcknowledgeEvaluation(1, pol, evalMoreWall, &ack)
	obsLater := ControlObservation{Time: TimeObservation{Now: t0.Add(7 * time.Minute)}, Ack: &ack}
	evalLater, err := EvaluateControl(pol, l, Filter{GoalID: "g1"}, obsLater)
	if err != nil {
		t.Fatal(err)
	}
	if !evalLater.HasTrigger(TriggerDeadline) || evalLater.HasTrigger(TriggerCumulativeTime) {
		t.Fatalf("clock advance past deadline ack must re-trigger deadline only, got %+v", evalLater.Triggers)
	}

	// 4. 缺失水位的旧格式 bool Ack（AckCumulative=true / AckDeadline=true 但零水位）绝不可永久放行
	legacyAck := &ControlAck{PolicyRevision: 1, AckCumulative: true, AckDeadline: true}
	evalLegacy, err := EvaluateControl(pol, l, Filter{GoalID: "g1"}, ControlObservation{
		Time: TimeObservation{Now: t0.Add(7 * time.Minute)},
		Ack:  legacyAck,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !evalLegacy.HasTrigger(TriggerCumulativeTime) || !evalLegacy.HasTrigger(TriggerDeadline) {
		t.Fatalf("legacy bool-only ack without watermarks must never permanently bypass limits: %+v", evalLegacy.Triggers)
	}
}

func TestEvaluateControlActiveAttemptKnownPartialAndRunFilterScope(t *testing.T) {
	t0 := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	price := PriceRevision{
		ID: "p-cny", Currency: "CNY", InputRate: 1_000_000, OutputRate: 2_000_000,
		Source: "synthetic", EffectiveAt: t0,
	}
	pol := ControlPolicy{
		Enabled: true,
		Cost:    CostPolicy{Enabled: true, Currency: "CNY", LimitMicros: 1_000_000}, // 1.0 CNY
		Time:    TimeBudget{MaxCumulative: 5 * time.Minute},
	}

	// 1. 活跃 attempt（EndedAt == nil）已收到完整已知回执（含 0 token 回执）-> 不误判未知
	lKnown := NewLedger()
	if err := lKnown.Add(Attempt{
		ID: "act-known", GoalID: "g1", RunID: "r1", PhaseID: "execute",
		Model: Model{Requested: "m", Actual: "m", Pricing: "ref-m"}, Price: price,
		Usage:     Usage{Input: KnownTokens(100_000, "sdk"), Output: KnownTokens(50_000, "sdk")}, // 0.2 CNY
		StartedAt: t0,
	}); err != nil {
		t.Fatal(err)
	}
	if err := lKnown.Add(Attempt{
		ID: "act-zero-receipt", GoalID: "g1", RunID: "r1", PhaseID: "plan",
		Model: Model{Requested: "m", Actual: "m", Pricing: "ref-m"}, Price: price,
		Usage:     Usage{Input: KnownTokens(0, "sdk.cached"), Output: KnownTokens(0, "sdk.cached")},
		StartedAt: t0,
	}); err != nil {
		t.Fatal(err)
	}
	evalKnown, err := EvaluateControl(pol, lKnown, Filter{GoalID: "g1", RunID: "r1"}, ControlObservation{
		Time: TimeObservation{Now: t0.Add(time.Minute)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if evalKnown.Triggered {
		t.Fatalf("active attempts with complete known receipts under limit must not trigger: %+v", evalKnown.Triggers)
	}

	// 2. 活跃 attempt 仅收到部分回执（Input 已知、Output 未知）-> 即使金额部分已知也绝不当零元，必须触发 TriggerCostUnknown
	lPartial := NewLedger()
	if err := lPartial.Add(Attempt{
		ID: "act-partial", GoalID: "g1", RunID: "r1", PhaseID: "execute",
		Model: Model{Requested: "m", Actual: "m", Pricing: "ref-m"}, Price: price,
		Usage:     Usage{Input: KnownTokens(100_000, "sdk"), Output: UnknownTokens("streaming output pending")},
		StartedAt: t0,
	}); err != nil {
		t.Fatal(err)
	}
	evalPartial, err := EvaluateControl(pol, lPartial, Filter{GoalID: "g1", RunID: "r1"}, ControlObservation{
		Time: TimeObservation{Now: t0.Add(time.Minute)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !evalPartial.HasTrigger(TriggerCostUnknown) {
		t.Fatalf("partial receipt active attempt must trigger cost_unknown and never treat unknown as zero: %+v", evalPartial.Triggers)
	}

	// 3. 同一 Goal 下历史 run A 的高消费与长墙钟绝不触发仅筛选 run B 的评估
	lMultiRun := NewLedger()
	if err := lMultiRun.Add(makeTestAttempt("runA-1", "g1", "rA", "execute", "CNY", 5_000_000, 0, 1_000_000, 2_000_000, t0, 10*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := lMultiRun.Add(makeTestAttempt("runB-1", "g1", "rB", "execute", "CNY", 200_000, 0, 1_000_000, 2_000_000, t0.Add(15*time.Minute), time.Minute)); err != nil {
		t.Fatal(err)
	}
	evalRunB, err := EvaluateControl(pol, lMultiRun, Filter{GoalID: "g1", RunID: "rB"}, ControlObservation{
		Time: TimeObservation{Now: t0.Add(16 * time.Minute)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if evalRunB.Triggered || evalRunB.CumulativeWall != time.Minute {
		t.Fatalf("run B filter must isolate from historical run A cost and duration: %+v", evalRunB)
	}
	evalGoalAll, err := EvaluateControl(pol, lMultiRun, Filter{GoalID: "g1"}, ControlObservation{
		Time: TimeObservation{Now: t0.Add(16 * time.Minute)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !evalGoalAll.HasTrigger(TriggerCostExceeded) || !evalGoalAll.HasTrigger(TriggerCumulativeTime) || evalGoalAll.CumulativeWall != 11*time.Minute {
		t.Fatalf("task/goal filter must accumulate run A + run B: %+v", evalGoalAll)
	}
}

// TestIdleTriggerSummaryWording 校验无进展提醒文案的口径说明：
// 说明时长从“本段策略计时窗口”起算，并与真实最近进展时长分列展示，绝不混为一谈。
func TestIdleTriggerSummaryWording(t *testing.T) {
	now := time.Date(2026, 12, 15, 4, 0, 0, 0, time.UTC)

	if got := idleTriggerSummary(TimeObservation{Now: now}, 6*time.Second, 7*time.Second); !strings.Contains(got, "本段策略计时内已无新进展 6s（阈值 7s）") || !strings.Contains(got, "最近一次可验证进展未知") {
		t.Fatalf("缺窗口起点与进展时文案不正确：%q", got)
	}

	got := idleTriggerSummary(TimeObservation{
		Now:                 now,
		IdleWindowStartedAt: now.Add(-6 * time.Second),
		LastProgressAt:      now.Add(-12 * time.Second),
	}, 6*time.Second, 7*time.Second)
	if !strings.Contains(got, "自 "+now.Add(-6*time.Second).Format(time.RFC3339)+" 起已无新进展 6s") ||
		!strings.Contains(got, "距最近一次可验证进展 12s") {
		t.Fatalf("应同时说明窗口起点与真实进展时长：%q", got)
	}
	if strings.Contains(got, "距最近可验证进展已无进展") {
		t.Fatalf("不得沿用旧口径：%q", got)
	}

	// 时钟倒拨：不得输出负的真实进展时长
	skew := idleTriggerSummary(TimeObservation{
		Now:                 now,
		IdleWindowStartedAt: now.Add(-6 * time.Second),
		LastProgressAt:      now.Add(5 * time.Second),
	}, 6*time.Second, 7*time.Second)
	if !strings.Contains(skew, "距最近一次可验证进展 0s") {
		t.Fatalf("倒拨时应归零而不是负数：%q", skew)
	}
}
