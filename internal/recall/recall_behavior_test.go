package recall_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"teda/internal/recall"
)

const (
	bePurpose   = "assist"
	beSubject   = "u1"
	beStore     = "A"
	beTaxRev    = "tax-r1"
	beHintDress = "推测提示命中 category=dress(exact)"
)

func beTaxonomy(t *testing.T) *recall.Taxonomy {
	t.Helper()
	tax, err := recall.NewTaxonomy(
		recall.TaxonomyRef{ID: "tax-be", Version: "0.1", Revision: beTaxRev},
		[]recall.DimensionDef{
			{Key: "category", Perspective: recall.PerspectiveUser, W5H: recall.W5HWhat, Nodes: []recall.NodeDef{
				{Key: "womenswear", Label: "女装"},
				{Key: "gown", Parent: "womenswear", Label: "裙装", Aliases: []string{"裙子"}},
				{Key: "dress", Parent: "gown", Label: "连衣裙"},
				{Key: "skirt", Parent: "gown", Label: "半身裙"},
			}},
			{Key: "stage", Perspective: recall.PerspectiveScene, W5H: recall.W5HWhen, Nodes: []recall.NodeDef{
				{Key: "presale", Label: "售前"},
				{Key: "aftersale", Label: "售后"},
			}},
		},
	)
	if err != nil {
		t.Fatalf("NewTaxonomy: %v", err)
	}
	return tax
}

func beCond(vals ...string) recall.DimensionCondition {
	return recall.DimensionCondition{Values: vals}
}

func beEntry(id string, rule recall.ApplicabilityRule) recall.Entry {
	return recall.Entry{ID: id, Kind: "suite", Revision: "r1", Title: id, Text: "连衣裙 搭配", Status: recall.EntryActive, Rules: []recall.ApplicabilityRule{rule}}
}

func beSnapshot(entries ...recall.Entry) recall.Snapshot {
	return recall.Snapshot{
		ID:       "snap-be",
		Revision: recall.SnapshotRevision{CatalogRevision: "c1", AuthRevision: "a1", TaxonomyRevision: beTaxRev},
		Grant: recall.Grant{
			SubjectID: beSubject, AllowedPurposes: []string{bePurpose},
			Scope: map[string]string{"store": beStore}, TrustSnapshotEntries: true,
		},
		Entries: entries,
	}
}

// beTags 先登记事实，再登记模型推测。
func beTags(t *testing.T, tax *recall.Taxonomy, facts, inferred []recall.TagInput) *recall.TagSet {
	t.Helper()
	now := time.Unix(1700000000, 0).UTC()
	ts, err := recall.NewTagSet("user", beSubject, tax)
	if err != nil {
		t.Fatalf("NewTagSet: %v", err)
	}
	if err := ts.ApplyFacts(tax, facts, "tester", now, false); err != nil {
		t.Fatalf("ApplyFacts: %v", err)
	}
	if _, err := ts.ApplySuggestions(tax, inferred, "model", now, false); err != nil {
		t.Fatalf("ApplySuggestions: %v", err)
	}
	return ts
}

func beQuery(ts *recall.TagSet) recall.Query {
	return recall.Query{SubjectID: beSubject, Purpose: bePurpose, Scope: map[string]string{"store": beStore}, Text: "连衣裙", Tags: ts}
}

func beBM25(ids ...string) recall.BM25Searcher {
	return func(ctx context.Context, snap recall.Snapshot, text string, limit int) ([]recall.BM25Hit, error) {
		hits := make([]recall.BM25Hit, 0, len(ids))
		for _, id := range ids {
			hits = append(hits, recall.BM25Hit{EntryID: id, Score: 2})
		}
		return hits, nil
	}
}

func beSemanticOK() recall.SemanticSearcher {
	return func(ctx context.Context, snap recall.Snapshot, text, instruction string, limit int) (recall.SemanticResponse, error) {
		return recall.SemanticResponse{ModelID: "q8", ModelKind: recall.SemanticModelGeneral}, nil
	}
}

func beCandidate(res recall.RecallResult, id string) (recall.Candidate, bool) {
	for _, c := range res.Candidates {
		if c.EntryID == id {
			return c, true
		}
	}
	return recall.Candidate{}, false
}

// 单路故障但另一路正常完成：零候选是真实无匹配，应澄清并记录故障，不判不可用。
func TestSingleChannelFailureZeroCandidatesClarifies(t *testing.T) {
	tax := beTaxonomy(t)
	snap := beSnapshot(beEntry("E-x", recall.ApplicabilityRule{ID: "r", Conditions: map[string]recall.DimensionCondition{"stage": beCond("aftersale")}}))
	q := beQuery(beTags(t, tax, []recall.TagInput{{Dimension: "stage", Values: []string{"售前"}}}, nil))

	bm25Down := func(ctx context.Context, snap recall.Snapshot, text string, limit int) ([]recall.BM25Hit, error) {
		return nil, errors.New("bm25 down")
	}
	semanticDown := func(ctx context.Context, snap recall.Snapshot, text, instruction string, limit int) (recall.SemanticResponse, error) {
		return recall.SemanticResponse{}, context.DeadlineExceeded
	}

	for name, opts := range map[string]recall.Options{
		"bm25 故障": {Semantic: beSemanticOK(), BM25Runner: bm25Down},
		"语义超时":    {Semantic: semanticDown, BM25Runner: beBM25()},
		"语义模型缺失": {Semantic: func(ctx context.Context, snap recall.Snapshot, text, instruction string, limit int) (recall.SemanticResponse, error) {
			return recall.SemanticResponse{}, recall.ErrModelUnavailable
		}, BM25Runner: beBM25()},
	} {
		res, err := recall.NewEngine(tax, opts)
		if err != nil {
			t.Fatalf("%s: NewEngine: %v", name, err)
		}
		got, err := res.Recall(context.Background(), snap, q)
		if err != nil {
			t.Fatalf("%s: 单路故障不应整体报错: %v", name, err)
		}
		if got.Status != recall.StatusEmptyNoMatch || !got.NeedsClarification || len(got.Candidates) != 0 {
			t.Fatalf("%s: 应为无结果澄清，实际 status=%s needsClarification=%v candidates=%d", name, got.Status, got.NeedsClarification, len(got.Candidates))
		}
		if len(got.Warnings) != 1 || !strings.HasPrefix(got.Warnings[0], "补查通道 ") {
			t.Fatalf("%s: 应记录一路故障，实际 warnings=%v", name, got.Warnings)
		}
	}
}

// 两路都无法正常完成且零候选，才是不可用。
func TestBothChannelsFailedZeroCandidatesUnavailable(t *testing.T) {
	tax := beTaxonomy(t)
	snap := beSnapshot(beEntry("E-x", recall.ApplicabilityRule{ID: "r", Conditions: map[string]recall.DimensionCondition{"stage": beCond("aftersale")}}))
	q := beQuery(beTags(t, tax, []recall.TagInput{{Dimension: "stage", Values: []string{"售前"}}}, nil))
	down := func(ctx context.Context, snap recall.Snapshot, text string, limit int) ([]recall.BM25Hit, error) {
		return nil, errors.New("bm25 down")
	}
	semanticDown := func(ctx context.Context, snap recall.Snapshot, text, instruction string, limit int) (recall.SemanticResponse, error) {
		return recall.SemanticResponse{}, errors.New("q8 down")
	}
	eng, _ := recall.NewEngine(tax, recall.Options{Semantic: semanticDown, BM25Runner: down})
	res, err := eng.Recall(context.Background(), snap, q)
	if !errors.Is(err, recall.ErrSourceUnavailable) || res.Status != recall.StatusUnavailable || res.NeedsClarification {
		t.Fatalf("两路故障应不可用: status=%s needsClarification=%v err=%v", res.Status, res.NeedsClarification, err)
	}
}

// 同一入口被同分重复命中时，来源理由由内容决定，不随通道返回次序变化。
func TestEqualScoreDuplicateHitIsOrderInvariant(t *testing.T) {
	tax := beTaxonomy(t)
	snap := beSnapshot(beEntry("E-x", recall.ApplicabilityRule{ID: "r", Conditions: map[string]recall.DimensionCondition{"stage": beCond("aftersale")}}))
	q := beQuery(beTags(t, tax, []recall.TagInput{{Dimension: "stage", Values: []string{"售前"}}}, nil))
	hit := func(reason string) recall.SemanticHit {
		return recall.SemanticHit{EntryID: "E-x", Score: 0.5, Reason: reason}
	}
	var reasons []string
	for _, hits := range [][]recall.SemanticHit{{hit("原因甲"), hit("原因乙")}, {hit("原因乙"), hit("原因甲")}} {
		sem := func(ctx context.Context, snap recall.Snapshot, text, instruction string, limit int) (recall.SemanticResponse, error) {
			return recall.SemanticResponse{ModelID: "q8", ModelKind: recall.SemanticModelGeneral, Hits: hits}, nil
		}
		eng, _ := recall.NewEngine(tax, recall.Options{Semantic: sem, BM25Runner: beBM25("E-x")})
		for range 20 {
			res, err := eng.Recall(context.Background(), snap, q)
			if err != nil {
				t.Fatalf("Recall: %v", err)
			}
			c, ok := beCandidate(res, "E-x")
			if !ok || c.TreeMatched || len(c.Sources) != 2 {
				t.Fatalf("应得到一个补查候选并保留两路来源: %+v", res.Candidates)
			}
			for _, s := range c.Sources {
				if s.Kind == recall.SourceSemanticGeneral {
					reasons = append(reasons, s.Reason)
				}
			}
		}
	}
	// 甲(U+7532) 的字节序大于乙(U+4E59)，稳定结果是乙；关键是两种返回次序得到同一值。
	if !slices.Equal(reasons, slices.Repeat([]string{"原因乙"}, 40)) {
		t.Fatalf("同分重复的理由应稳定且与返回次序无关，实际 %v", reasons)
	}
}

// 快照内同一 ID 出现多次时拒绝整份快照，不静默采用第一条。
func TestSnapshotDuplicateEntryIDRejected(t *testing.T) {
	tax := beTaxonomy(t)
	e := beEntry("E-dup", recall.ApplicabilityRule{ID: "r", Conditions: map[string]recall.DimensionCondition{"stage": beCond("presale")}})
	rewritten := e
	rewritten.Title = "E-dup-改写"
	snap := beSnapshot(e, rewritten)
	q := beQuery(beTags(t, tax, []recall.TagInput{{Dimension: "stage", Values: []string{"售前"}}}, nil))
	eng, _ := recall.NewEngine(tax, recall.Options{})
	res, err := eng.Recall(context.Background(), snap, q)
	if !errors.Is(err, recall.ErrInvalidQuery) || res.Status != recall.StatusInvalidQuery || len(res.Candidates) != 0 {
		t.Fatalf("重复 ID 应拒绝: status=%s err=%v candidates=%v", res.Status, err, res.Candidates)
	}
}

// 按种类筛选前必须检查原快照全量唯一性，且错误顺序与越权不回显保持不变。
func TestSnapshotDuplicateEntryIDChecksOriginalSnapshotAndHidesUnauthorized(t *testing.T) {
	tax := beTaxonomy(t)
	eng, err := recall.NewEngine(tax, recall.Options{})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	q := beQuery(beTags(t, tax, []recall.TagInput{{Dimension: "stage", Values: []string{"售前"}}}, nil))

	t.Run("按种类筛选前检出跨类型及滤外重复ID", func(t *testing.T) {
		suiteE := beEntry("entry:dup-kind", recall.ApplicabilityRule{ID: "r1", Conditions: map[string]recall.DimensionCondition{"stage": beCond("presale")}})
		stepE := suiteE
		stepE.Kind = "step"
		stepE.Revision = "r2"

		otherStepA := beEntry("step:dup-outside", recall.ApplicabilityRule{ID: "r3", Conditions: map[string]recall.DimensionCondition{"stage": beCond("presale")}})
		otherStepA.Kind = "step"
		otherStepB := otherStepA
		otherStepB.Revision = "r4"

		for name, snap := range map[string]recall.Snapshot{
			"跨类型同ID":    beSnapshot(suiteE, stepE),
			"筛选外条目重复ID": beSnapshot(suiteE, otherStepA, otherStepB),
		} {
			qk := q
			qk.Kinds = []string{"suite"}
			res, err := eng.Recall(context.Background(), snap, qk)
			if !errors.Is(err, recall.ErrInvalidQuery) || res.Status != recall.StatusInvalidQuery || len(res.Candidates) != 0 {
				t.Fatalf("%s: 期望 ErrInvalidQuery，实际 status=%s err=%v candidates=%v", name, res.Status, err, res.Candidates)
			}
		}
	})

	t.Run("越权重复条目拒绝且不回显越权内容", func(t *testing.T) {
		secretA := recall.Entry{
			ID: "entry:secret-store-b/vip", Kind: "step", Revision: "1",
			Title: "B店私密底价策略", Text: "内部底价五十元",
			Scope: map[string]string{"store": "B-SECRET"}, Status: recall.EntryActive,
		}
		secretB := secretA
		secretB.Revision = "2"
		okEntry := beEntry("suite:ok", recall.ApplicabilityRule{ID: "r-ok", Conditions: map[string]recall.DimensionCondition{"stage": beCond("presale")}})
		snap := beSnapshot(okEntry, secretA, secretB)

		qk := q
		qk.Kinds = []string{"suite"}
		_, err := eng.Recall(context.Background(), snap, qk)
		if !errors.Is(err, recall.ErrInvalidQuery) {
			t.Fatalf("期望 ErrInvalidQuery，实际 %v", err)
		}
		msg := err.Error()
		for _, leaked := range []string{secretA.ID, secretA.Title, secretA.Text, "B-SECRET"} {
			if strings.Contains(msg, leaked) {
				t.Fatalf("报错不得回显越权条目内容 %q: %s", leaked, msg)
			}
		}
	})

	t.Run("授权拒绝与词表过期按原顺序优先于重复ID", func(t *testing.T) {
		dupA := beEntry("entry:dup-ord", recall.ApplicabilityRule{ID: "r1", Conditions: map[string]recall.DimensionCondition{"stage": beCond("presale")}})
		dupB := dupA
		dupB.Revision = "r2"

		revoked := beSnapshot(dupA, dupB)
		revoked.Grant.Revoked = true
		if res, err := eng.Recall(context.Background(), revoked, q); !errors.Is(err, recall.ErrAccessDenied) || res.Status != recall.StatusAccessDenied {
			t.Fatalf("撤权应先于重复 ID 返回 ErrAccessDenied: status=%s err=%v", res.Status, err)
		}

		badScopeQ := q
		badScopeQ.Scope = map[string]string{"store": "B"}
		if res, err := eng.Recall(context.Background(), beSnapshot(dupA, dupB), badScopeQ); !errors.Is(err, recall.ErrAccessDenied) || res.Status != recall.StatusAccessDenied {
			t.Fatalf("越权作用域应先于重复 ID 返回 ErrAccessDenied: status=%s err=%v", res.Status, err)
		}

		stale := beSnapshot(dupA, dupB)
		stale.Revision.TaxonomyRevision = "tax-old"
		if res, err := eng.Recall(context.Background(), stale, q); !errors.Is(err, recall.ErrSnapshotStale) || res.Status != recall.StatusSnapshotStale {
			t.Fatalf("词表过期应先于重复 ID 返回 ErrSnapshotStale: status=%s err=%v", res.Status, err)
		}
	})
}

// 推测标签不能独立成为维度命中：关闭补查时零候选，树命中数不计推测。
func TestInferredNeverCountsAsTreeHit(t *testing.T) {
	tax := beTaxonomy(t)
	snap := beSnapshot(beEntry("E-dress", recall.ApplicabilityRule{ID: "r", Conditions: map[string]recall.DimensionCondition{"category": beCond("dress")}}))

	only := beQuery(beTags(t, tax, nil, []recall.TagInput{{Dimension: "category", Values: []string{"连衣裙"}}}))
	only.DisableBackfill = true
	eng, _ := recall.NewEngine(tax, recall.Options{})
	res, err := eng.Recall(context.Background(), snap, only)
	if err != nil || res.Status != recall.StatusEmptyNoMatch || res.TreeHitCount != 0 || len(res.Candidates) != 0 {
		t.Fatalf("仅有推测时不得树命中: status=%s treeHits=%d candidates=%v err=%v", res.Status, res.TreeHitCount, res.Candidates, err)
	}

	withFact := beQuery(beTags(t, tax, []recall.TagInput{{Dimension: "stage", Values: []string{"售前"}}}, []recall.TagInput{{Dimension: "category", Values: []string{"连衣裙"}}}))
	withFact.DisableBackfill = true
	res, err = eng.Recall(context.Background(), snap, withFact)
	if err != nil || res.TreeHitCount != 0 || len(res.Candidates) != 0 {
		t.Fatalf("事实维度不足以命中规则时推测不得补成命中: treeHits=%d candidates=%v err=%v", res.TreeHitCount, res.Candidates, err)
	}
}

// 推测标签在 BM25/Q8 补查候选上给出可解释软证据，但不改变候选来源与排序。
func TestInferredSoftHintOnBackfillCandidate(t *testing.T) {
	tax := beTaxonomy(t)
	snap := beSnapshot(
		beEntry("E-dress", recall.ApplicabilityRule{ID: "r1", Conditions: map[string]recall.DimensionCondition{"category": beCond("dress"), "stage": beCond("presale")}}),
		beEntry("E-other", recall.ApplicabilityRule{ID: "r2", Conditions: map[string]recall.DimensionCondition{"category": beCond("skirt"), "stage": beCond("presale")}}),
	)
	ts := beTags(t, tax, []recall.TagInput{{Dimension: "stage", Values: []string{"售前"}}}, []recall.TagInput{{Dimension: "category", Values: []string{"连衣裙"}}})
	for name, opts := range map[string]recall.Options{
		"BM25 补查": {BM25Runner: beBM25("E-other", "E-dress")},
		"Q8 补查": {Semantic: func(ctx context.Context, snap recall.Snapshot, text, instruction string, limit int) (recall.SemanticResponse, error) {
			return recall.SemanticResponse{ModelID: "q8", ModelKind: recall.SemanticModelGeneral, Hits: []recall.SemanticHit{{EntryID: "E-other", Score: 0.9}, {EntryID: "E-dress", Score: 0.8}}}, nil
		}},
	} {
		eng, _ := recall.NewEngine(tax, opts)
		res, err := eng.Recall(context.Background(), snap, beQuery(ts))
		if err != nil {
			t.Fatalf("%s: Recall: %v", name, err)
		}
		if res.TreeHitCount != 0 || res.BackfillAddedCount != 2 || !slices.Equal(beIDs(res), []string{"E-dress", "E-other"}) {
			t.Fatalf("%s: 补查候选应全部保留: treeHits=%d added=%d ids=%v", name, res.TreeHitCount, res.BackfillAddedCount, beIDs(res))
		}
		c, _ := beCandidate(res, "E-dress")
		if c.TreeMatched || !slices.Equal(c.InferredHints, []string{beHintDress}) {
			t.Fatalf("%s: 与推测吻合的候选应带软提示: treeMatched=%v hints=%v", name, c.TreeMatched, c.InferredHints)
		}
		for _, s := range c.Sources {
			if s.Kind == recall.SourceTree || len(s.DimensionPaths) != 0 {
				t.Fatalf("%s: 推测不得产生维度命中来源: %+v", name, s)
			}
		}
		other, _ := beCandidate(res, "E-other")
		if len(other.InferredHints) != 0 {
			t.Fatalf("%s: 与推测无关的候选不应带提示: %v", name, other.InferredHints)
		}

		// 去掉推测后候选次序必须一致：软证据只解释，不参与排序。
		factOnly := beTags(t, tax, []recall.TagInput{{Dimension: "stage", Values: []string{"售前"}}}, nil)
		base, err := eng.Recall(context.Background(), snap, beQuery(factOnly))
		if err != nil || !slices.Equal(beIDs(base), beIDs(res)) {
			t.Fatalf("%s: 推测不得改变补查排序: 有推测=%v 无推测=%v err=%v", name, beIDs(res), beIDs(base), err)
		}
	}
}

// 规则与已知事实矛盾时，即使推测吻合也不给软提示；事实与推测冲突时采用事实并登记冲突。
func TestSoftHintRespectsFacts(t *testing.T) {
	tax := beTaxonomy(t)
	snap := beSnapshot(beEntry("E-conflict", recall.ApplicabilityRule{ID: "r", Conditions: map[string]recall.DimensionCondition{"category": beCond("dress"), "stage": beCond("aftersale")}}))
	ts := beTags(t, tax, []recall.TagInput{{Dimension: "stage", Values: []string{"售前"}}}, []recall.TagInput{{Dimension: "category", Values: []string{"连衣裙"}}})
	eng, _ := recall.NewEngine(tax, recall.Options{BM25Runner: beBM25("E-conflict")})
	res, err := eng.Recall(context.Background(), snap, beQuery(ts))
	if err != nil {
		t.Fatalf("Recall: %v", err)
	}
	c, ok := beCandidate(res, "E-conflict")
	if !ok || len(c.InferredHints) != 0 {
		t.Fatalf("与事实矛盾的规则不给软提示: %+v", c)
	}

	contrary := beTags(t, tax, []recall.TagInput{{Dimension: "category", Values: []string{"连衣裙"}}}, []recall.TagInput{{Dimension: "category", Values: []string{"半身裙"}}})
	factSnap := beSnapshot(beEntry("E-skirt", recall.ApplicabilityRule{ID: "r", Conditions: map[string]recall.DimensionCondition{"category": beCond("skirt")}}))
	res, err = eng.Recall(context.Background(), factSnap, beQuery(contrary))
	if err != nil || res.TreeHitCount != 0 || len(res.Conflicts) != 1 || !strings.Contains(res.Conflicts[0], "category") {
		t.Fatalf("事实与推测冲突应登记并采用事实: treeHits=%d conflicts=%v err=%v", res.TreeHitCount, res.Conflicts, err)
	}
}

// 推测吻合不得让未授权入口进入候选或泄露提示。
func TestSoftHintDoesNotBypassAuthorization(t *testing.T) {
	tax := beTaxonomy(t)
	hidden := beEntry("E-hidden", recall.ApplicabilityRule{ID: "r", Conditions: map[string]recall.DimensionCondition{"category": beCond("dress")}})
	hidden.AllowedSubjects = []string{"someone-else"}
	snap := beSnapshot(hidden)
	ts := beTags(t, tax, nil, []recall.TagInput{{Dimension: "category", Values: []string{"连衣裙"}}})
	eng, _ := recall.NewEngine(tax, recall.Options{BM25Runner: beBM25("E-hidden")})
	res, err := eng.Recall(context.Background(), snap, beQuery(ts))
	if err != nil || len(res.Candidates) != 0 || res.BlockedUnauthorized == 0 {
		t.Fatalf("未授权入口不得因推测吻合进入候选: candidates=%v blocked=%d err=%v", res.Candidates, res.BlockedUnauthorized, err)
	}
}

func beIDs(res recall.RecallResult) []string {
	ids := make([]string, 0, len(res.Candidates))
	for _, c := range res.Candidates {
		ids = append(ids, c.EntryID)
	}
	return ids
}
