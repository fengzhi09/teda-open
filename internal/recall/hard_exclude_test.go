package recall_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"teda/internal/recall"
)

// TestHardExcludeBlocksBothBackfillChannelsAndMerge 验证硬性排除与跨店约束在授权快照上先行统一过滤，
// BM25、通用 Q8、职业微调语义与合并阶段均不能重引入，且不泄露未授权 ID。
func TestHardExcludeBlocksBothBackfillChannelsAndMerge(t *testing.T) {
	tax := beTaxonomy(t)
	presaleOnly := recall.Entry{
		ID: "suite:presale-only", Kind: "suite", Revision: "1", Title: "售前推荐草稿套件",
		Keywords: []string{"库存", "商品", "推荐草稿"}, Text: "售前选款推荐草稿",
		Scope: map[string]string{"store": beStore}, AllowedPurposes: []string{bePurpose}, Status: recall.EntryActive,
		Rules: []recall.ApplicabilityRule{{
			ID:         "r-presale",
			Conditions: map[string]recall.DimensionCondition{"stage": {Values: []string{"presale"}}},
			Excludes:   map[string][]string{"stage": {"aftersale"}},
		}},
	}
	crossStore := recall.Entry{
		ID: "suite:store-b-secret", Kind: "suite", Revision: "1", Title: "B店私密套件",
		Keywords: []string{"库存", "推荐草稿"}, Text: "B店库存推荐草稿",
		Scope: map[string]string{"store": "B-SECRET"}, AllowedPurposes: []string{bePurpose}, Status: recall.EntryActive,
	}
	generalNoRule := recall.Entry{
		ID: "suite:general-fallback", Kind: "suite", Revision: "1", Title: "通用无规则套件",
		Keywords: []string{"库存", "说明"}, Text: "通用库存查询说明",
		Scope: map[string]string{"store": beStore}, AllowedPurposes: []string{bePurpose}, Status: recall.EntryActive,
	}
	snap := beSnapshot(presaleOnly, crossStore, generalNoRule)

	t.Run("条目Excludes同时禁选真实与伪造BM25和Q8及微调语义", func(t *testing.T) {
		ts := beTags(t, tax, []recall.TagInput{{Dimension: "stage", Values: []string{"aftersale"}}}, nil)
		q := recall.Query{SubjectID: beSubject, Purpose: bePurpose, Scope: map[string]string{"store": beStore}, Text: "库存 商品 推荐草稿", Tags: ts}

		for name, modelKind := range map[string]string{
			"通用Q8":   recall.SemanticModelGeneral,
			"职业微调语义": recall.SemanticModelDomainTuned,
		} {
			var semSawExcluded, bmSawExcluded bool
			sem := func(ctx context.Context, view recall.Snapshot, text, ins string, limit int) (recall.SemanticResponse, error) {
				for _, e := range view.Entries {
					if e.ID == presaleOnly.ID || e.ID == crossStore.ID {
						semSawExcluded = true
					}
				}
				// 刻意模拟通道忽略视图、试图重引入已禁选与跨店入口。
				return recall.SemanticResponse{
					ModelID: "model-x", ModelKind: modelKind, FineTuneDomain: "retail", FineTuneRevision: "ft-1",
					Hits: []recall.SemanticHit{
						{EntryID: presaleOnly.ID, Score: 0.99, Reason: "试图重引入禁选"},
						{EntryID: crossStore.ID, Score: 0.98, Reason: "试图重引入跨店"},
						{EntryID: generalNoRule.ID, Score: 0.72, Reason: "通用候选"},
					},
				}, nil
			}
			bm := func(ctx context.Context, view recall.Snapshot, text string, limit int) ([]recall.BM25Hit, error) {
				for _, e := range view.Entries {
					if e.ID == presaleOnly.ID || e.ID == crossStore.ID {
						bmSawExcluded = true
					}
				}
				return []recall.BM25Hit{
					{EntryID: presaleOnly.ID, Score: 5.0, MatchedTerms: []string{"推荐草稿"}},
					{EntryID: crossStore.ID, Score: 4.5, MatchedTerms: []string{"库存"}},
					{EntryID: generalNoRule.ID, Score: 1.2, MatchedTerms: []string{"库存"}},
				}, nil
			}
			eng, err := recall.NewEngine(tax, recall.Options{Semantic: sem, BM25Runner: bm})
			if err != nil {
				t.Fatalf("%s: NewEngine: %v", name, err)
			}
			res, err := eng.Recall(context.Background(), snap, q)
			if err != nil {
				t.Fatalf("%s: Recall: %v", name, err)
			}
			if semSawExcluded || bmSawExcluded {
				t.Fatalf("%s: 禁选或跨店条目不得出现在补查快照中 sem=%v bm=%v", name, semSawExcluded, bmSawExcluded)
			}
			if !slices.Equal(beIDs(res), []string{generalNoRule.ID}) {
				t.Fatalf("%s: 仅应保留未冲突通用候选，实际 %v", name, beIDs(res))
			}
			// 授权快照内跨店条目被拦截（1 次快照过滤 + 2 次补查重引入），已授权但被硬排除的 presaleOnly 不误记为越权。
			if res.BlockedUnauthorized != 3 {
				t.Fatalf("%s: 跨店越权拦截计数异常，期望 3，实际 %d", name, res.BlockedUnauthorized)
			}
			for _, w := range res.Warnings {
				if strings.Contains(w, crossStore.ID) || strings.Contains(w, presaleOnly.ID) {
					t.Fatalf("%s: 告警不得泄露禁选或越权 ID: %s", name, w)
				}
			}
		}

		// 真实 SearchBM25 同样看不到被硬性排除的条目。
		engReal, err := recall.NewEngine(tax, recall.Options{})
		if err != nil {
			t.Fatalf("NewEngine: %v", err)
		}
		resReal, err := engReal.Recall(context.Background(), snap, q)
		if err != nil {
			t.Fatalf("real BM25 Recall: %v", err)
		}
		if _, found := beCandidate(resReal, presaleOnly.ID); found {
			t.Fatalf("真实 BM25 不得返回被硬性排除的售前入口: %+v", resReal.Candidates)
		}
		if _, found := beCandidate(resReal, crossStore.ID); found {
			t.Fatalf("真实 BM25 不得返回跨店入口: %+v", resReal.Candidates)
		}
	})

	t.Run("查询显式Excluded同时过滤两通道且不过度约束上位通则与同维OR分支", func(t *testing.T) {
		dressOnly := beEntry("E-dress", recall.ApplicabilityRule{ID: "r-dress", Conditions: map[string]recall.DimensionCondition{"category": beCond("dress")}})
		skirtOnly := beEntry("E-skirt", recall.ApplicabilityRule{ID: "r-skirt", Conditions: map[string]recall.DimensionCondition{"category": beCond("skirt")}})
		womenGeneral := beEntry("E-women", recall.ApplicabilityRule{ID: "r-women", Conditions: map[string]recall.DimensionCondition{"category": {Values: []string{"womenswear"}, CoverDescendants: true}}})
		dualStage := beEntry("E-dual-stage", recall.ApplicabilityRule{ID: "r-dual", Conditions: map[string]recall.DimensionCondition{"stage": {Values: []string{"presale", "aftersale"}}}})
		presaleOnlyRule := beEntry("E-pre", recall.ApplicabilityRule{ID: "r-pre", Conditions: map[string]recall.DimensionCondition{"stage": beCond("presale")}})
		s := beSnapshot(dressOnly, skirtOnly, womenGeneral, dualStage, presaleOnlyRule)

		// 人工显式排除“裙子”（gown，连衣裙与半身裙的父类）以及售前阶段。
		ts := beTags(t, tax, nil, nil)
		if err := ts.Revise(tax, recall.TagRevisionRequest{
			ExpectedRevision: ts.Revision, Actor: "user", Reason: "排除裙装与售前",
			Edits: []recall.TagInput{
				{Dimension: "category", Values: []string{"裙子"}, Excluded: true},
				{Dimension: "stage", Values: []string{"presale"}, Excluded: true},
			},
		}, false); err != nil {
			t.Fatalf("Revise: %v", err)
		}
		sem := func(ctx context.Context, view recall.Snapshot, text, ins string, limit int) (recall.SemanticResponse, error) {
			return recall.SemanticResponse{ModelID: "q8", ModelKind: recall.SemanticModelGeneral, Hits: []recall.SemanticHit{
				{EntryID: dressOnly.ID, Score: 0.99},
				{EntryID: skirtOnly.ID, Score: 0.98},
				{EntryID: presaleOnlyRule.ID, Score: 0.97},
				{EntryID: womenGeneral.ID, Score: 0.80},
				{EntryID: dualStage.ID, Score: 0.75},
			}}, nil
		}
		eng, _ := recall.NewEngine(tax, recall.Options{
			Semantic:   sem,
			BM25Runner: beBM25(dressOnly.ID, skirtOnly.ID, presaleOnlyRule.ID, womenGeneral.ID, dualStage.ID),
		})
		res, err := eng.Recall(context.Background(), s, beQuery(ts))
		if err != nil {
			t.Fatalf("Recall: %v", err)
		}
		ids := beIDs(res)
		for _, banned := range []string{dressOnly.ID, skirtOnly.ID, presaleOnlyRule.ID} {
			if slices.Contains(ids, banned) {
				t.Fatalf("被显式排除的条目 %s 不得进入候选: %v", banned, ids)
			}
		}
		// 女装上位通则与仍含 aftersale 分支的同维 OR 规则不得被过度约束。
		for _, keep := range []string{womenGeneral.ID, dualStage.ID} {
			if !slices.Contains(ids, keep) {
				t.Fatalf("未被排除的上位通则或有效 OR 分支 %s 应保留: %v", keep, ids)
			}
		}
	})
}

// TestHardExcludeMultiRuleNoCrossDimensionStitch 验证多条适用规则互不串维度，
// 且至少有一条无硬排除冲突即保留、全部冲突才过滤。
func TestHardExcludeMultiRuleNoCrossDimensionStitch(t *testing.T) {
	tax := beTaxonomy(t)

	// 条目包含两条规则：r1 排除售后，r2 面向售后且要求半身裙。
	multiPartial := recall.Entry{
		ID: "E-multi-partial", Kind: "suite", Revision: "1", Title: "双规则部分保留", Text: "连衣裙 半身裙", Status: recall.EntryActive,
		Rules: []recall.ApplicabilityRule{
			{ID: "r1", Conditions: map[string]recall.DimensionCondition{"category": beCond("dress")}, Excludes: map[string][]string{"stage": {"aftersale"}}},
			{ID: "r2", Conditions: map[string]recall.DimensionCondition{"stage": beCond("aftersale"), "category": beCond("skirt")}},
		},
	}
	// 条目包含两条规则：r1 被条目 Excludes 排除，r2 被查询显式 Excluded 排除 -> 全部规则冲突应整体过滤。
	multiAllConflict := recall.Entry{
		ID: "E-multi-all-conflict", Kind: "suite", Revision: "1", Title: "双规则全冲突", Text: "连衣裙 半身裙", Status: recall.EntryActive,
		Rules: []recall.ApplicabilityRule{
			{ID: "r1", Conditions: map[string]recall.DimensionCondition{"category": beCond("skirt")}, Excludes: map[string][]string{"stage": {"aftersale"}}},
			{ID: "r2", Conditions: map[string]recall.DimensionCondition{"category": beCond("dress")}},
		},
	}

	t.Run("至少一条规则不冲突即保留，且不得跨规则拼接命中或软提示", func(t *testing.T) {
		partialSnap := beSnapshot(multiPartial)
		// 事实：stage=aftersale；推测：category=dress。
		// r1 被 aftersale 排除，不得用 r1 的 category=dress 给软提示或拼 r2 的 stage=aftersale。
		ts := beTags(t, tax,
			[]recall.TagInput{{Dimension: "stage", Values: []string{"aftersale"}}},
			[]recall.TagInput{{Dimension: "category", Values: []string{"dress"}}},
		)
		eng, _ := recall.NewEngine(tax, recall.Options{BM25Runner: beBM25(multiPartial.ID)})
		res, err := eng.Recall(context.Background(), partialSnap, beQuery(ts))
		if err != nil {
			t.Fatalf("Recall: %v", err)
		}
		if res.TreeHitCount != 0 {
			t.Fatalf("不得跨规则拼接产生树命中: %+v", res.Candidates)
		}
		c, ok := beCandidate(res, multiPartial.ID)
		if !ok {
			t.Fatalf("至少有一条规则不触发硬排除，应保留在候选池: %+v", res.Candidates)
		}
		if len(c.InferredHints) != 0 {
			t.Fatalf("已冲突的 r1 不得产生软提示: %v", c.InferredHints)
		}

		// 当事实同时满足 r1 的 category=dress 与 r2 的 stage=aftersale 时，同样不得串维度命中维度树。
		tsCross := beTags(t, tax, []recall.TagInput{
			{Dimension: "stage", Values: []string{"aftersale"}},
			{Dimension: "category", Values: []string{"dress"}},
		}, nil)
		resCross, err := eng.Recall(context.Background(), partialSnap, beQuery(tsCross))
		if err != nil {
			t.Fatalf("Recall cross: %v", err)
		}
		if resCross.TreeHitCount != 0 {
			t.Fatalf("多条适用规则不得串维度命中: %+v", resCross.Candidates)
		}
	})

	t.Run("全部规则各自触发硬排除时整体过滤且不可串维度救活", func(t *testing.T) {
		allConflictSnap := beSnapshot(multiAllConflict)
		ts := beTags(t, tax, []recall.TagInput{
			{Dimension: "stage", Values: []string{"aftersale"}},
			{Dimension: "category", Values: []string{"dress"}, Excluded: true},
		}, nil)
		eng, _ := recall.NewEngine(tax, recall.Options{
			Semantic: func(ctx context.Context, view recall.Snapshot, text, ins string, limit int) (recall.SemanticResponse, error) {
				return recall.SemanticResponse{ModelID: "q8", ModelKind: recall.SemanticModelGeneral, Hits: []recall.SemanticHit{{EntryID: multiAllConflict.ID, Score: 0.95}}}, nil
			},
			BM25Runner: beBM25(multiAllConflict.ID),
		})
		res, err := eng.Recall(context.Background(), allConflictSnap, beQuery(ts))
		if err != nil {
			t.Fatalf("Recall: %v", err)
		}
		if _, found := beCandidate(res, multiAllConflict.ID); found {
			t.Fatalf("全部规则均冲突时条目必须被过滤，不得跨规则救活: %+v", res.Candidates)
		}
	})
}

// TestHardExcludeIgnoresMissingUnknownAndInferred 验证缺字段、未知值与软推测不得当作硬排除约束，
// 且人工更正清除/覆盖旧事实后立即解除硬排除，回调篡改快照规则也不影响原快照。
func TestHardExcludeIgnoresMissingUnknownAndInferred(t *testing.T) {
	tax := beTaxonomy(t)
	presaleEntry := recall.Entry{
		ID: "E-presale", Kind: "suite", Revision: "1", Title: "售前推荐", Text: "连衣裙 推荐", Status: recall.EntryActive,
		Rules: []recall.ApplicabilityRule{{
			ID:         "r-pre",
			Conditions: map[string]recall.DimensionCondition{"stage": beCond("presale")},
			Excludes:   map[string][]string{"stage": {"aftersale"}},
		}},
	}
	snap := beSnapshot(presaleEntry)
	now := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)

	cases := map[string]*recall.TagSet{
		"缺字段":    nil,
		"未知阶段":   beTags(t, tax, []recall.TagInput{{Dimension: "stage", Unknown: true, RawValue: "说不清"}}, nil),
		"仅软推测售后": beTags(t, tax, nil, []recall.TagInput{{Dimension: "stage", Values: []string{"aftersale"}}}),
	}
	for name, ts := range cases {
		eng, _ := recall.NewEngine(tax, recall.Options{
			BM25Runner: func(ctx context.Context, view recall.Snapshot, text string, limit int) ([]recall.BM25Hit, error) {
				// 验证并发回调无法篡改原快照规则。
				if len(view.Entries) > 0 && len(view.Entries[0].Rules) > 0 {
					delete(view.Entries[0].Rules[0].Excludes, "stage")
				}
				return []recall.BM25Hit{{EntryID: presaleEntry.ID, Score: 2.0}}, nil
			},
		})
		res, err := eng.Recall(context.Background(), snap, beQuery(ts))
		if err != nil {
			t.Fatalf("%s: Recall: %v", name, err)
		}
		if _, found := beCandidate(res, presaleEntry.ID); !found {
			t.Fatalf("%s: 不得将缺字段/未知/软推测当作硬排除，期望保留 %s，实际 %+v", name, presaleEntry.ID, res.Candidates)
		}
	}

	// 原快照 Rules.Excludes 必须未被上述 BM25 回调篡改，后续真实硬排除依然生效。
	tsHard := beTags(t, tax, []recall.TagInput{{Dimension: "stage", Values: []string{"aftersale"}}}, nil)
	eng, _ := recall.NewEngine(tax, recall.Options{BM25Runner: beBM25(presaleEntry.ID)})
	resHard, err := eng.Recall(context.Background(), snap, beQuery(tsHard))
	if err != nil || len(resHard.Candidates) != 0 {
		t.Fatalf("回调篡改不得破坏原快照硬排除: cands=%+v err=%v", resHard.Candidates, err)
	}

	// 人工显式清除旧事实后，硬排除解除。
	if err := tsHard.Revise(tax, recall.TagRevisionRequest{
		ExpectedRevision: tsHard.Revision, Actor: "user", Reason: "误标售后，清除阶段约束", Now: now,
		Edits: []recall.TagInput{{Dimension: "stage", Clear: true}},
	}, false); err != nil {
		t.Fatalf("Revise clear: %v", err)
	}
	resCleared, err := eng.Recall(context.Background(), snap, beQuery(tsHard))
	if err != nil {
		t.Fatalf("Recall after clear: %v", err)
	}
	if _, found := beCandidate(resCleared, presaleEntry.ID); !found {
		t.Fatalf("人工清除旧事实后应解除硬排除: %+v", resCleared.Candidates)
	}
}
