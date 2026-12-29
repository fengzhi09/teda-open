package budget

import (
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"
	"time"
)

func mustTime(t *testing.T, s string) time.Time {
	t.Helper()
	ts, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		t.Fatalf("parse time %q: %v", s, err)
	}
	return ts
}

func ptrTime(ts time.Time) *time.Time {
	cp := ts
	return &cp
}

func samplePrice(id, currency string, inRate, outRate int64) PriceRevision {
	return PriceRevision{
		ID:          id,
		Currency:    currency,
		InputRate:   inRate,
		OutputRate:  outRate,
		Source:      "synth://public-price-table/v1",
		EffectiveAt: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
	}
}

func TestUnknownEvidenceMissingPriceAndNonReceiptNeverZero(t *testing.T) {
	t0 := mustTime(t, "2026-12-13T10:00:00Z")
	basePrice := samplePrice("pr-1", "CNY", 1_000_000, 2_000_000)

	cases := []struct {
		name       string
		attempt    Attempt
		wantReason string
	}{
		{
			name: "context window occupancy cannot be billed",
			attempt: Attempt{
				ID:      "att-ctx",
				GoalID:  "g1",
				RunID:   "r1",
				PhaseID: "p1",
				Model:   Model{Requested: "m1", Actual: "m1", Pricing: "m1"},
				Price:   basePrice,
				Usage: Usage{
					Input:  NonReceiptTokens(EvidenceContextUsage, "session-ctx", "仅取得上下文窗口占用，无本次输入回执"),
					Output: KnownTokens(50, "provider-receipt"),
				},
				StartedAt: t0,
			},
			wantReason: "上下文窗口占用",
		},
		{
			name: "max window cannot be billed",
			attempt: Attempt{
				ID:      "att-maxwin",
				GoalID:  "g1",
				RunID:   "r1",
				PhaseID: "p1",
				Model:   Model{Requested: "m1", Actual: "m1", Pricing: "m1"},
				Price:   basePrice,
				Usage: Usage{
					Input:  KnownTokens(100, "provider-receipt"),
					Output: NonReceiptTokens(EvidenceMaxWindow, "model-meta", "仅知最大窗口，无本次输出回执"),
				},
				StartedAt: t0,
			},
			wantReason: "最大窗口",
		},
		{
			name: "event count cannot be billed",
			attempt: Attempt{
				ID:      "att-evt",
				GoalID:  "g1",
				RunID:   "r1",
				PhaseID: "p1",
				Model:   Model{Requested: "m1", Actual: "m1", Pricing: "m1"},
				Price:   basePrice,
				Usage: Usage{
					Input:  NonReceiptTokens(EvidenceEventCount, "stream", "仅有事件数，无回执用量"),
					Output: UnknownTokens("流中止未返回回执"),
				},
				StartedAt: t0,
			},
			wantReason: "事件数",
		},
		{
			name: "missing pricing model",
			attempt: Attempt{
				ID:      "att-nopricemodel",
				GoalID:  "g1",
				RunID:   "r1",
				PhaseID: "p1",
				Model:   Model{Requested: "m1", Actual: "m1", Pricing: ""},
				Price:   basePrice,
				Usage: Usage{
					Input:  KnownTokens(10, "provider-receipt"),
					Output: KnownTokens(10, "provider-receipt"),
				},
				StartedAt: t0,
			},
			wantReason: "缺少计价参照模型",
		},
		{
			name: "missing price rates",
			attempt: Attempt{
				ID:      "att-noprice",
				GoalID:  "g1",
				RunID:   "r1",
				PhaseID: "p1",
				Model:   Model{Requested: "m1", Actual: "m1", Pricing: "m1"},
				Price: PriceRevision{
					ID:       "pr-empty",
					Currency: "CNY",
				},
				Usage: Usage{
					Input:  KnownTokens(10, "provider-receipt"),
					Output: KnownTokens(10, "provider-receipt"),
				},
				StartedAt: t0,
			},
			wantReason: "缺少价格",
		},
		{
			name: "missing currency",
			attempt: Attempt{
				ID:      "att-nocur",
				GoalID:  "g1",
				RunID:   "r1",
				PhaseID: "p1",
				Model:   Model{Requested: "m1", Actual: "m1", Pricing: "m1"},
				Price:   PriceRevision{},
				Usage: Usage{
					Input:  KnownTokens(10, "provider-receipt"),
					Output: KnownTokens(10, "provider-receipt"),
				},
				StartedAt: t0,
			},
			wantReason: "缺少币种",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.attempt.Validate(); err != nil {
				t.Fatalf("expected valid attempt, got err=%v", err)
			}
			amt, err := tc.attempt.Actual()
			if err != nil {
				t.Fatalf("Actual err=%v", err)
			}
			if amt.Known || amt.Micros != 0 || amt.NanoMicros != 0 {
				t.Fatalf("expected unknown amount, got %+v", amt)
			}
			if !strings.Contains(amt.Reason, tc.wantReason) {
				t.Fatalf("expected reason containing %q, got %q", tc.wantReason, amt.Reason)
			}
			if amt.LessOrEqualMicros(math.MaxInt64) {
				t.Fatalf("unknown amount must never pass small-amount exemption")
			}

			l := NewLedger()
			if err := l.Add(tc.attempt); err != nil {
				t.Fatalf("Add: %v", err)
			}
			sum, err := l.Summary(Filter{})
			if err != nil {
				t.Fatalf("Summary: %v", err)
			}
			if sum.Exempt("CNY", math.MaxInt64) || sum.Exempt("USD", math.MaxInt64) {
				t.Fatalf("summary with unknown record must never be exempt")
			}
			if len(sum.ByCurrency) != 1 || sum.ByCurrency[0].Complete || sum.ByCurrency[0].UnknownAttempts != 1 {
				t.Fatalf("expected incomplete currency total, got %+v", sum.ByCurrency)
			}
		})
	}

	// 伪造非回执但 Known=true 或 Count>0 必须被 Validate 拒绝
	badTokens := []Tokens{
		{Count: 100, Known: true, Kind: EvidenceContextUsage, Source: "ctx"},
		{Count: 100, Known: false, Kind: EvidenceContextUsage, Source: "ctx", Reason: "ctx"},
		{Count: 100, Known: true, Kind: EvidenceMaxWindow, Source: "meta"},
		{Count: 10, Known: true, Kind: EvidenceEventCount, Source: "evt"},
		{Count: 10, Known: true, Kind: EvidenceReceipt, Source: ""},
		{Count: 10, Known: true, Kind: EvidenceReceipt, Source: "rcpt", Reason: "redundant"},
		{Count: -1, Known: true, Kind: EvidenceReceipt, Source: "rcpt"},
		{Count: 0, Known: false, Kind: EvidenceUnknown, Reason: ""},
	}
	for i, bt := range badTokens {
		if err := bt.Validate(); !errors.Is(err, ErrInvalidRecord) {
			t.Fatalf("case %d: expected ErrInvalidRecord for %+v, got %v", i, bt, err)
		}
	}
}

func TestReplayIdempotentAndConflictRejection(t *testing.T) {
	t0 := mustTime(t, "2026-12-13T10:00:00Z")
	t1 := mustTime(t, "2026-12-13T10:00:05Z")
	est, err := PreEstimateFromTokens(Settings{
		Currency:     "CNY",
		Model:        "price-m",
		InputRate:    1_000_000,
		OutputRate:   2_000_000,
		OutputTokens: 100,
	}, 4, 100)
	if err != nil {
		t.Fatalf("PreEstimateFromTokens: %v", err)
	}
	base := Attempt{
		ID:       "att-1",
		GoalID:   "g1",
		RunID:    "r1",
		PhaseID:  "p1",
		Covers:   []string{"child-b", "child-a"},
		Model:    Model{Requested: "req", Actual: "act", Pricing: "price-m"},
		Provider: "prov",
		Price:    samplePrice("pr-1", "CNY", 1_000_000, 2_000_000),
		Usage: Usage{
			Input:  KnownTokens(10, "receipt"),
			Output: KnownTokens(20, "receipt"),
		},
		Estimate:  &est,
		StartedAt: t0,
		EndedAt:   ptrTime(t1),
	}

	l := NewLedger()
	if err := l.Add(base); err != nil {
		t.Fatalf("first Add: %v", err)
	}

	// 同记录但 Covers 顺序不同、时间同瞬间不同时区 => 视为等价重放，幂等不重算
	replay := base
	replay.Covers = []string{"child-a", "child-b"}
	loc := time.FixedZone("UTC+8", 8*3600)
	replay.StartedAt = t0.In(loc)
	replay.EndedAt = ptrTime(t1.In(loc))
	replay.Price.EffectiveAt = base.Price.EffectiveAt.In(loc)
	if err := l.Add(replay); err != nil {
		t.Fatalf("idempotent replay failed: %v", err)
	}
	if l.Len() != 1 {
		t.Fatalf("expected Len=1 after replay, got %d", l.Len())
	}

	// 同一标识改任意核心字段必须报 ErrRecordConflict
	conflicts := []func(*Attempt){
		func(a *Attempt) { a.Usage.Output = KnownTokens(21, "receipt") },
		func(a *Attempt) { a.Model.Actual = "act-other" },
		func(a *Attempt) { a.Price.InputRate = 2_000_000 },
		func(a *Attempt) { a.Covers = []string{"child-a"} },
		func(a *Attempt) { a.EndedAt = ptrTime(t1.Add(time.Second)) },
		func(a *Attempt) { a.Estimate = nil },
	}
	for i, mutate := range conflicts {
		bad := cloneAttempt(base)
		mutate(&bad)
		if err := l.Add(bad); !errors.Is(err, ErrRecordConflict) {
			t.Fatalf("conflict case %d: expected ErrRecordConflict, got %v", i, err)
		}
	}

	// 验证快照隔离：修改返回值不能污染账本
	got, ok := l.Get("att-1")
	if !ok {
		t.Fatalf("Get failed")
	}
	got.Covers[0] = "mutated"
	got2, _ := l.Get("att-1")
	if got2.Covers[0] == "mutated" {
		t.Fatalf("Get returned aliased slice")
	}
}

func TestAttemptContextTokensProjectedWithoutBilling(t *testing.T) {
	t0 := mustTime(t, "2026-12-13T12:00:00Z")
	price := samplePrice("pr-ctx", "USD", 1_000_000, 2_000_000)
	ctxUsed, win := int64(42_000), int64(200_000)
	a := Attempt{
		ID:            "a-ctx",
		GoalID:        "g-ctx",
		RunID:         "r1",
		PhaseID:       "execute",
		Model:         Model{Requested: "m", Actual: "m", Pricing: "m"},
		Price:         price,
		Usage:         Usage{Input: NonReceiptTokens(EvidenceContextUsage, "acp", "仅上下文"), Output: UnknownTokens("无输出回执")},
		ContextTokens: &ctxUsed,
		WindowTokens:  &win,
		StartedAt:     t0,
	}
	l := NewLedger()
	if err := l.Add(a); err != nil {
		t.Fatalf("add context attempt: %v", err)
	}
	got, ok := l.Get("a-ctx")
	if !ok || got.ContextTokens == nil || *got.ContextTokens != 42_000 || got.WindowTokens == nil || *got.WindowTokens != 200_000 {
		t.Fatalf("context projection lost: %+v", got)
	}
	actual, err := got.Actual()
	if err != nil || actual.Known {
		t.Fatalf("context tokens must not be billed: actual=%+v err=%v", actual, err)
	}
	// 非法上下文数值必须拒绝
	neg := int64(-1)
	bad := a
	bad.ID = "a-ctx-bad"
	bad.ContextTokens = &neg
	if err := l.Add(bad); !errors.Is(err, ErrInvalidRecord) {
		t.Fatalf("negative context tokens must fail: %v", err)
	}
	over := int64(200_001)
	bad2 := a
	bad2.ID = "a-ctx-over"
	bad2.ContextTokens = &over
	if err := l.Add(bad2); !errors.Is(err, ErrInvalidRecord) {
		t.Fatalf("context > window must fail: %v", err)
	}
}

func TestMultiDimensionRollupsAndMixedCurrencies(t *testing.T) {
	t0 := mustTime(t, "2026-12-13T12:00:00Z")
	cny := samplePrice("pr-cny", "CNY", 1_000_000, 2_000_000)
	usd := samplePrice("pr-usd", "USD", 3_000_000, 4_000_000)

	l := NewLedger()
	attempts := []Attempt{
		{
			ID: "a1", GoalID: "g1", RunID: "r1", PhaseID: "plan",
			Model:     Model{Requested: "req-a", Actual: "act-a", Pricing: "price-a"},
			Provider:  "prov-a",
			Price:     cny,
			Usage:     Usage{Input: KnownTokens(10, "rcpt"), Output: KnownTokens(20, "rcpt")}, // 10 + 40 = 50 CNY micros
			StartedAt: t0, EndedAt: ptrTime(t0.Add(10 * time.Second)),
		},
		{
			ID: "a2", GoalID: "g1", RunID: "r1", PhaseID: "exec",
			Model:     Model{Requested: "req-b", Actual: "act-b", Pricing: "price-b"},
			Provider:  "prov-b",
			Price:     usd,
			Usage:     Usage{Input: KnownTokens(10, "rcpt"), Output: KnownTokens(10, "rcpt")}, // 30 + 40 = 70 USD micros
			StartedAt: t0.Add(5 * time.Second), EndedAt: ptrTime(t0.Add(20 * time.Second)),
		},
		{
			ID: "a3", GoalID: "g1", RunID: "r1", PhaseID: "exec",
			Model:     Model{Requested: "req-b", Actual: "act-b", Pricing: "price-b"},
			Provider:  "prov-b",
			Price:     usd,
			Usage:     Usage{Input: UnknownTokens("超时中断"), Output: UnknownTokens("超时中断")},
			StartedAt: t0.Add(20 * time.Second), EndedAt: ptrTime(t0.Add(25 * time.Second)),
		},
		{
			ID: "a4", GoalID: "g2", RunID: "r2", PhaseID: "verify",
			Model:     Model{Requested: "req-a", Actual: "act-a", Pricing: "price-a"},
			Provider:  "prov-a",
			Price:     cny,
			Usage:     Usage{Input: KnownTokens(100, "rcpt"), Output: KnownTokens(50, "rcpt")}, // 100 + 100 = 200 CNY micros
			StartedAt: t0, EndedAt: ptrTime(t0.Add(3 * time.Second)),
		},
	}
	for _, a := range attempts {
		if err := l.Add(a); err != nil {
			t.Fatalf("Add %s: %v", a.ID, err)
		}
	}

	sum, err := l.Summary(Filter{})
	if err != nil {
		t.Fatalf("Summary: %v", err)
	}
	// 双币种分开，不换汇合并
	if len(sum.ByCurrency) != 2 {
		t.Fatalf("expected 2 currencies, got %+v", sum.ByCurrency)
	}
	if sum.ByCurrency[0].Currency != "CNY" || sum.ByCurrency[0].KnownMicros != 250 || !sum.ByCurrency[0].Complete {
		t.Fatalf("unexpected CNY rollup: %+v", sum.ByCurrency[0])
	}
	if sum.ByCurrency[1].Currency != "USD" || sum.ByCurrency[1].KnownMicros != 70 || sum.ByCurrency[1].Complete || sum.ByCurrency[1].UnknownAttempts != 1 {
		t.Fatalf("unexpected USD rollup: %+v", sum.ByCurrency[1])
	}
	// 整体有双币种且含未知，不可免提醒；单独过滤 g2（单币种 CNY 且完整 200）可按阈值判断
	if sum.Exempt("CNY", 1_000_000) || sum.Exempt("USD", 1_000_000) {
		t.Fatalf("mixed currency summary must not be exempt")
	}

	// 按模型维度（prov-a/CNY 与 prov-b/USD）
	if len(sum.ByModel) != 2 {
		t.Fatalf("expected 2 model rollups, got %+v", sum.ByModel)
	}
	if sum.ByModel[0].ActualModel != "act-a" || sum.ByModel[0].KnownMicros != 250 || !sum.ByModel[0].Complete {
		t.Fatalf("unexpected model[0]: %+v", sum.ByModel[0])
	}
	if sum.ByModel[1].ActualModel != "act-b" || sum.ByModel[1].KnownMicros != 70 || sum.ByModel[1].Complete {
		t.Fatalf("unexpected model[1]: %+v", sum.ByModel[1])
	}

	// 按阶段维度：g1/r1/exec(USD), g1/r1/plan(CNY), g2/r2/verify(CNY)
	if len(sum.ByPhase) != 3 {
		t.Fatalf("expected 3 phase rollups, got %+v", sum.ByPhase)
	}
	// 按目标维度：g1/CNY, g1/USD, g2/CNY
	if len(sum.ByGoal) != 3 {
		t.Fatalf("expected 3 goal rollups, got %+v", sum.ByGoal)
	}

	// 单独查 g2 可走小额免提醒边界
	g2Sum, err := l.Summary(Filter{GoalID: "g2"})
	if err != nil {
		t.Fatalf("Summary g2: %v", err)
	}
	if !g2Sum.Exempt("CNY", 200) || g2Sum.Exempt("CNY", 199) || g2Sum.Exempt("USD", 200) {
		t.Fatalf("unexpected g2 exempt behavior: %+v", g2Sum)
	}
}

func TestWallClockUnionInFlightAndTimeBudget(t *testing.T) {
	t0 := mustTime(t, "2026-12-13T10:00:00Z")
	// 三个并行/重叠区间 + 一个不相连区间 + 一个仍在执行区间(End=nil)
	// [0, 10], [5, 20], [15, 18] => 并集 [0, 20] = 20s
	// [30, 40] => 10s
	// [35, now=50] => 与 [30, 40] 合并为 [30, 50] = 20s
	// 总并集 = 40s
	ivs := []Interval{
		{Start: t0, End: ptrTime(t0.Add(10 * time.Second))},
		{Start: t0.Add(5 * time.Second), End: ptrTime(t0.Add(20 * time.Second))},
		{Start: t0.Add(15 * time.Second), End: ptrTime(t0.Add(18 * time.Second))},
		{Start: t0.Add(30 * time.Second), End: ptrTime(t0.Add(40 * time.Second))},
		{Start: t0.Add(35 * time.Second), End: nil},
	}
	got, err := WallClock(ivs, t0.Add(50*time.Second))
	if err != nil {
		t.Fatalf("WallClock: %v", err)
	}
	if got != 40*time.Second {
		t.Fatalf("expected 40s, got %v", got)
	}

	// 仍在执行且 now 早于起点 => 该区间贡献 0
	gotEarly, err := WallClock([]Interval{{Start: t0.Add(10 * time.Second), End: nil}}, t0)
	if err != nil || gotEarly != 0 {
		t.Fatalf("expected 0 for future start, got %v err=%v", gotEarly, err)
	}

	// 仍在执行但 now 为零 => 拒绝
	if _, err := WallClock([]Interval{{Start: t0, End: nil}}, time.Time{}); !errors.Is(err, ErrInvalidRecord) {
		t.Fatalf("expected ErrInvalidRecord when now is zero with in-flight interval, got %v", err)
	}

	// 超大时间跨度溢出检验（> 292 年）
	farFuture := t0.AddDate(400, 0, 0)
	if _, err := WallClock([]Interval{{Start: t0, End: &farFuture}}, farFuture); !errors.Is(err, ErrOverflow) {
		t.Fatalf("expected ErrOverflow for 400y interval, got %v", err)
	}

	// Ledger 按阶段与按目标计算墙钟时长
	l := NewLedger()
	price := samplePrice("pr-1", "CNY", 1_000_000, 1_000_000)
	_ = l.Add(Attempt{
		ID: "w1", GoalID: "g1", RunID: "r1", PhaseID: "p1",
		Model: Model{Pricing: "m"}, Price: price,
		Usage:     Usage{Input: KnownTokens(1, "r"), Output: KnownTokens(1, "r")},
		StartedAt: t0, EndedAt: ptrTime(t0.Add(10 * time.Second)),
	})
	_ = l.Add(Attempt{
		ID: "w2", GoalID: "g1", RunID: "r1", PhaseID: "p1",
		Model: Model{Pricing: "m"}, Price: price,
		Usage:     Usage{Input: KnownTokens(1, "r"), Output: KnownTokens(1, "r")},
		StartedAt: t0.Add(4 * time.Second), EndedAt: nil,
	})
	_ = l.Add(Attempt{
		ID: "w3", GoalID: "g1", RunID: "r1", PhaseID: "p2",
		Model: Model{Pricing: "m"}, Price: price,
		Usage:     Usage{Input: KnownTokens(1, "r"), Output: KnownTokens(1, "r")},
		StartedAt: t0.Add(8 * time.Second), EndedAt: ptrTime(t0.Add(20 * time.Second)),
	})

	now := t0.Add(15 * time.Second)
	totalWall, err := l.WallClock(now, Filter{GoalID: "g1"})
	if err != nil || totalWall != 20*time.Second {
		t.Fatalf("expected total wall 20s, got %v err=%v", totalWall, err)
	}
	byPhase, err := l.WallClockByPhase(now, Filter{GoalID: "g1"})
	if err != nil || len(byPhase) != 2 {
		t.Fatalf("WallClockByPhase: %+v err=%v", byPhase, err)
	}
	if byPhase[0].PhaseID != "p1" || byPhase[0].Duration != 15*time.Second {
		t.Fatalf("unexpected p1 duration: %+v", byPhase[0])
	}
	if byPhase[1].PhaseID != "p2" || byPhase[1].Duration != 12*time.Second {
		t.Fatalf("unexpected p2 duration: %+v", byPhase[1])
	}
	byGoal, err := l.WallClockByGoal(now, Filter{})
	if err != nil || len(byGoal) != 1 || byGoal[0].Duration != 20*time.Second {
		t.Fatalf("WallClockByGoal: %+v err=%v", byGoal, err)
	}

	// TimeBudget 不引入默认时限（零值不触发），各项独立核对
	zeroTB := TimeBudget{}
	st, err := zeroTB.Check(TimeObservation{
		Now:            now,
		ChatElapsed:    time.Hour,
		CallElapsed:    time.Hour,
		IdleElapsed:    time.Hour,
		CumulativeWall: time.Hour,
	})
	if err != nil || st.AnyExceeded() {
		t.Fatalf("zero TimeBudget must impose no default limit, got %+v err=%v", st, err)
	}

	dl := t0.Add(15 * time.Second)
	tb := TimeBudget{
		ChatTimeout:   10 * time.Second,
		CallTimeout:   20 * time.Second,
		IdleTimeout:   5 * time.Second,
		MaxCumulative: 20 * time.Second,
		Deadline:      &dl,
	}
	st, err = tb.Check(TimeObservation{
		Now:            now,
		ChatElapsed:    10 * time.Second,
		CallElapsed:    19 * time.Second,
		IdleElapsed:    6 * time.Second,
		CumulativeWall: totalWall,
	})
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if !st.ChatExceeded || st.CallExceeded || !st.IdleExceeded || !st.CumulativeExceeded || !st.DeadlineExceeded || !st.AnyExceeded() {
		t.Fatalf("unexpected time status: %+v", st)
	}
}

func TestJSONRoundTripAndValidation(t *testing.T) {
	t0 := mustTime(t, "2026-12-13T08:00:00Z")
	settings := Settings{
		Currency:     "CNY",
		Model:        "price-m",
		InputRate:    1_000_000,
		OutputRate:   2_000_000,
		OutputTokens: 100,
	}
	pr, err := PriceRevisionFromSettings(settings, "rev-1", "user-settings", t0)
	if err != nil {
		t.Fatalf("PriceRevisionFromSettings: %v", err)
	}
	est, err := PreEstimateFromTokens(settings, 4, 100)
	if err != nil {
		t.Fatalf("PreEstimateFromTokens: %v", err)
	}

	// 模拟嵌入 taskruntime 运行记录结构体一起 JSON 序列化重载
	type embeddedRunRecord struct {
		RunID  string     `json:"runId"`
		Budget TimeBudget `json:"budget"`
		Ledger Ledger     `json:"ledger"`
	}

	orig := embeddedRunRecord{
		RunID:  "run-42",
		Budget: TimeBudget{MaxCumulative: time.Minute},
		Ledger: *NewLedger(),
	}
	if err := orig.Ledger.Add(Attempt{
		ID:        "a1",
		GoalID:    "g1",
		RunID:     "run-42",
		PhaseID:   "plan",
		Model:     Model{Requested: "r-m", Actual: "a-m", Pricing: "price-m"},
		Provider:  "synth",
		Price:     pr,
		Usage:     Usage{Input: KnownTokens(500, "rcpt"), Output: KnownTokens(250, "rcpt")},
		Estimate:  &est,
		StartedAt: t0,
		EndedAt:   ptrTime(t0.Add(3 * time.Second)),
	}); err != nil {
		t.Fatalf("Add: %v", err)
	}

	raw, err := json.Marshal(orig)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}

	var decoded embeddedRunRecord
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if decoded.Ledger.Len() != 1 || decoded.Budget.MaxCumulative != time.Minute {
		t.Fatalf("unexpected decoded record: %+v", decoded)
	}
	sumOrig, err := orig.Ledger.Summary(Filter{})
	if err != nil {
		t.Fatalf("orig Summary: %v", err)
	}
	sumDec, err := decoded.Ledger.Summary(Filter{})
	if err != nil {
		t.Fatalf("decoded Summary: %v", err)
	}
	if sumOrig.ByCurrency[0].KnownMicros != sumDec.ByCurrency[0].KnownMicros ||
		sumOrig.Estimates[0].KnownMicros != sumDec.Estimates[0].KnownMicros {
		t.Fatalf("summary mismatch after roundtrip: %+v vs %+v", sumOrig, sumDec)
	}

	// 反序列化含版本错误或同 ID 冲突的 JSON 必须失败
	badVersion := `{"version":99,"attempts":[]}`
	var bad Ledger
	if err := json.Unmarshal([]byte(badVersion), &bad); !errors.Is(err, ErrInvalidRecord) {
		t.Fatalf("expected ErrInvalidRecord for bad version, got %v", err)
	}

	a1 := orig.Ledger.Attempts()[0]
	a1Conflict := cloneAttempt(a1)
	a1Conflict.Usage.Output = KnownTokens(999, "rcpt")
	conflictPayload, _ := json.Marshal(ledgerJSON{Version: ledgerVersion, Attempts: []Attempt{a1, a1Conflict}})
	if err := json.Unmarshal(conflictPayload, &bad); !errors.Is(err, ErrRecordConflict) {
		t.Fatalf("expected ErrRecordConflict on conflicting JSON, got %v", err)
	}

	// 缺少价格来源或生效时间必须拒绝
	noSource := pr
	noSource.Source = ""
	if err := noSource.Validate(); !errors.Is(err, ErrInvalidRecord) {
		t.Fatalf("expected ErrInvalidRecord for missing price source, got %v", err)
	}
	noEffective := pr
	noEffective.EffectiveAt = time.Time{}
	if err := noEffective.Validate(); !errors.Is(err, ErrInvalidRecord) {
		t.Fatalf("expected ErrInvalidRecord for missing price effectiveAt, got %v", err)
	}
}

func TestOverflowProtection(t *testing.T) {
	t0 := mustTime(t, "2026-12-13T09:00:00Z")
	hugePrice := samplePrice("pr-huge", "USD", math.MaxInt64/2, math.MaxInt64/2)
	a := Attempt{
		ID:        "a-ovf",
		GoalID:    "g1",
		RunID:     "r1",
		PhaseID:   "p1",
		Model:     Model{Pricing: "m"},
		Price:     hugePrice,
		Usage:     Usage{Input: KnownTokens(10, "rcpt"), Output: KnownTokens(0, "rcpt")},
		StartedAt: t0,
	}
	if _, err := a.Actual(); !errors.Is(err, ErrOverflow) {
		t.Fatalf("expected ErrOverflow on single attempt, got %v", err)
	}

	// 两条各接近 MaxInt64/2 以上的已知金额累加时溢出
	if _, _, err := addExact(math.MaxInt64, 999_999, 0, 1); !errors.Is(err, ErrOverflow) {
		t.Fatalf("expected ErrOverflow on exact carry, got %v", err)
	}
	if _, _, err := (ExactAmount{Micros: math.MaxInt64, NanoMicros: 1, Currency: "USD", Known: true}).CeilMicros(); !errors.Is(err, ErrOverflow) {
		t.Fatalf("expected ErrOverflow on CeilMicros, got %v", err)
	}
}
