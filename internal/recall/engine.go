package recall

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"sync"
	"time"
)

const defaultBackfillTarget = 3

type Options struct {
	Semantic         SemanticSearcher
	CheckRevision    RevisionChecker
	BM25Runner       BM25Searcher
	Now              func() time.Time
	BackfillTarget   int
	SemanticTimeout  time.Duration
	BM25Timeout      time.Duration
	MinSemanticScore float64
	MinBM25Score     float64
}

// Engine 实现维度树优先 + 同一不可变快照上的 Q8/BM25 并行补查（不调用 决策模型）。
type Engine struct {
	tax  *Taxonomy
	opts Options
}

func NewEngine(tax *Taxonomy, opts Options) (*Engine, error) {
	if tax == nil {
		return nil, fmt.Errorf("%w: 词表不能为空", ErrTaxonomyInvalid)
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.BackfillTarget <= 0 {
		opts.BackfillTarget = defaultBackfillTarget
	}
	if opts.BM25Runner == nil {
		opts.BM25Runner = SearchBM25
	}
	return &Engine{tax: tax, opts: opts}, nil
}

type channelOut struct {
	sources      map[string]MatchSource
	report       ChannelReport
	blockedAuth  int
	warnings     []string
	failedHard   bool
	modelMissing bool
}

type rawRankItem struct {
	id, reason string
	score      float64
	terms      []string
}

// Recall 执行权限收窄 -> 维度树查找 -> 不足 3 项并行 Q8+BM25 补查 -> 确定性合并 -> 修订复核。
func (e *Engine) Recall(ctx context.Context, snap Snapshot, q Query) (RecallResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	now := e.opts.Now()
	res := RecallResult{SnapshotID: snap.ID, Revision: snap.Revision, CheckedAt: now, Candidates: []Candidate{}, Channels: []ChannelReport{}}
	if err := ctx.Err(); err != nil {
		res.Status = StatusCancelled
		return res, fmt.Errorf("%w: %v", ErrCancelled, err)
	}
	if q.Tags == nil && strings.TrimSpace(q.Text) == "" {
		res.Status = StatusInvalidQuery
		return res, fmt.Errorf("%w: 查询必须提供标签或查询文本", ErrInvalidQuery)
	}
	if snap.Revision.TaxonomyRevision != "" && snap.Revision.TaxonomyRevision != e.tax.Ref().Revision {
		res.Status = StatusSnapshotStale
		return res, fmt.Errorf("%w: 快照词表修订与引擎词表不一致", ErrSnapshotStale)
	}
	if q.Tags != nil {
		if err := q.Tags.checkBinding(e.tax); err != nil {
			res.Status = StatusInvalidQuery
			return res, fmt.Errorf("%w: %v", ErrInvalidQuery, err)
		}
		res.Revision.TagRevision = q.Tags.Revision
	}

	authSnap, blockedAuth, err := AuthorizeSnapshot(snap, q, now)
	if err != nil {
		res.Status = StatusInvalidQuery
		if errors.Is(err, ErrAccessDenied) {
			res.Status = StatusAccessDenied
		}
		return res, err
	}
	authSnap.Revision.TagRevision, res.BlockedUnauthorized = res.Revision.TagRevision, blockedAuth

	eligibleSnap, _, err := FilterHardExcluded(e.tax, authSnap, q.Tags)
	if err != nil {
		res.Status = StatusInvalidQuery
		return res, fmt.Errorf("%w: %v", ErrInvalidQuery, err)
	}

	treeHits, conflicts, err := matchDimensionTree(e.tax, eligibleSnap, q.Tags)
	if err != nil {
		res.Status = StatusInvalidQuery
		return res, fmt.Errorf("%w: %v", ErrInvalidQuery, err)
	}
	res.TreeHitCount, res.Conflicts = len(treeHits), conflicts
	res.Channels = append(res.Channels, ChannelReport{Channel: string(SourceTree), State: ChannelOK, Invoked: true, ReturnedCount: len(treeHits)})

	slots := 0
	if !q.DisableBackfill && len(treeHits) < e.opts.BackfillTarget {
		slots = e.opts.BackfillTarget - len(treeHits)
	}
	var semOut, bmOut channelOut
	backfillRan := slots > 0 && strings.TrimSpace(q.Text) != ""
	if backfillRan {
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); semOut = e.runSemantic(ctx, eligibleSnap, authSnap, q) }()
		go func() { defer wg.Done(); bmOut = e.runBM25(ctx, eligibleSnap, authSnap, q) }()
		wg.Wait()
		res.BlockedUnauthorized += semOut.blockedAuth + bmOut.blockedAuth
		res.Warnings = append(res.Warnings, semOut.warnings...)
		res.Warnings = append(res.Warnings, channelFaults(semOut)...)
		res.Warnings = append(res.Warnings, channelFaults(bmOut)...)
		res.Channels = append(res.Channels, semOut.report, bmOut.report)
	} else {
		reason := "维度树命中已满或关闭补查"
		if slots > 0 && !q.DisableBackfill {
			reason = "缺少查询文本，跳过补查"
		}
		res.Channels = append(res.Channels, ChannelReport{Channel: "semantic", State: ChannelSkipped, Reason: reason}, ChannelReport{Channel: string(SourceBM25), State: ChannelSkipped, Reason: reason})
	}

	if err := ctx.Err(); err != nil {
		res.Status = StatusCancelled
		return res, fmt.Errorf("%w: %v", ErrCancelled, err)
	}
	if e.opts.CheckRevision != nil {
		latest, revErr := e.opts.CheckRevision(ctx, authSnap.Revision)
		if revErr != nil {
			res.Status = StatusSnapshotStale
			if errors.Is(revErr, ErrAccessDenied) {
				res.Status = StatusAccessDenied
				return res, fmt.Errorf("%w: %v", ErrAccessDenied, revErr)
			}
			if errors.Is(revErr, context.Canceled) || errors.Is(revErr, context.DeadlineExceeded) || errors.Is(revErr, ErrCancelled) {
				res.Status = StatusCancelled
				return res, fmt.Errorf("%w: %v", ErrCancelled, revErr)
			}
			return res, fmt.Errorf("%w: %v", ErrSnapshotStale, revErr)
		}
		if latest != authSnap.Revision {
			res.Status = StatusSnapshotStale
			return res, fmt.Errorf("%w: 修订已变更", ErrSnapshotStale)
		}
	}

	softHints, err := backfillSoftHints(e.tax, q.Tags, eligibleSnap, treeHits, semOut.sources, bmOut.sources)
	if err != nil {
		res.Status = StatusInvalidQuery
		return res, fmt.Errorf("%w: %v", ErrInvalidQuery, err)
	}
	res.Candidates, res.BackfillAddedCount = mergeCandidates(eligibleSnap, treeHits, semOut.sources, bmOut.sources, slots, softHints)
	if len(res.Candidates) > 0 {
		res.Status = StatusOK
		if backfillRan && (semOut.failedHard || bmOut.failedHard || semOut.modelMissing) {
			res.Status = StatusDegraded
		}
		return res, nil
	}
	// 只有两路都无法正常完成才判定不可用；有一路正常说明确实无匹配，应澄清并保留故障告警。
	if backfillRan && semOut.report.State != ChannelOK && bmOut.report.State != ChannelOK {
		res.Status = StatusUnavailable
		return res, fmt.Errorf("%w: 补查通道发生故障且无可用候选", ErrSourceUnavailable)
	}
	res.Status, res.NeedsClarification = StatusEmptyNoMatch, true
	return res, nil
}

func (e *Engine) runSemantic(ctx context.Context, eligibleSnap, authSnap Snapshot, q Query) channelOut {
	if e.opts.Semantic == nil {
		return channelOut{modelMissing: true, report: ChannelReport{Channel: "semantic", State: ChannelNotConfigured, Reason: "未配置本地语义模型"}}
	}
	subCtx, cancel := withOptionalTimeout(ctx, e.opts.SemanticTimeout)
	defer cancel()
	resp, err := e.opts.Semantic(subCtx, cloneSnapshotView(eligibleSnap), q.Text, q.Instruction, max(e.opts.BackfillTarget*2, 6))
	if err != nil {
		return channelErrorOut("semantic", subCtx, err)
	}
	kind, tier, warn := SourceSemanticGeneral, PriorityGeneralQ8Candidate, ""
	if resp.ModelKind == SemanticModelDomainTuned {
		if strings.TrimSpace(resp.ModelID) != "" && strings.TrimSpace(resp.FineTuneDomain) != "" && strings.TrimSpace(resp.FineTuneRevision) != "" {
			kind, tier = SourceSemanticDomain, PriorityDomainRecallModel
		} else {
			warn = "模型声明为专业微调版但缺少领域或修订证明，已按通用 Q8 候选处理"
		}
	}
	items := make([]rawRankItem, len(resp.Hits))
	for i, h := range resp.Hits {
		items[i] = rawRankItem{id: h.EntryID, score: h.Score, reason: h.Reason}
	}
	out := rankChannelHits(eligibleSnap, authSnap, items, e.opts.MinSemanticScore, kind, tier, resp.ModelID)
	if warn != "" {
		out.warnings = append(out.warnings, warn)
	}
	return out
}

func (e *Engine) runBM25(ctx context.Context, eligibleSnap, authSnap Snapshot, q Query) channelOut {
	subCtx, cancel := withOptionalTimeout(ctx, e.opts.BM25Timeout)
	defer cancel()
	hits, err := e.opts.BM25Runner(subCtx, cloneSnapshotView(eligibleSnap), q.Text, max(e.opts.BackfillTarget*2, 6))
	if err != nil {
		return channelErrorOut(string(SourceBM25), subCtx, err)
	}
	items := make([]rawRankItem, len(hits))
	for i, h := range hits {
		items[i] = rawRankItem{id: h.EntryID, score: h.Score, terms: h.MatchedTerms}
	}
	return rankChannelHits(eligibleSnap, authSnap, items, e.opts.MinBM25Score, SourceBM25, PriorityBM25, "")
}

// cloneSnapshotView 为并发补查回调提供独立 Entries 拷贝，防止篡改共享快照。
func cloneSnapshotView(snap Snapshot) Snapshot {
	cp := Snapshot{ID: snap.ID, Revision: snap.Revision, Grant: snap.Grant, Entries: make([]Entry, len(snap.Entries)), byID: snap.byID}
	for i, en := range snap.Entries {
		cp.Entries[i] = cloneEntry(en)
	}
	return cp
}

func channelErrorOut(name string, ctx context.Context, err error) channelOut {
	out := channelOut{report: ChannelReport{Channel: name, Invoked: true}}
	if errors.Is(err, ErrModelUnavailable) {
		out.modelMissing, out.report.State, out.report.Reason = true, ChannelModelMissing, err.Error()
	} else if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		out.failedHard, out.report.State, out.report.Reason = true, ChannelTimeout, name+" 检索超时"
	} else {
		out.failedHard, out.report.State, out.report.Reason = true, ChannelError, err.Error()
	}
	return out
}

func rankChannelHits(eligibleSnap, authSnap Snapshot, items []rawRankItem, minScore float64, kind SourceKind, tier int, modelID string) channelOut {
	best, out := map[string]rawRankItem{}, channelOut{sources: map[string]MatchSource{}, report: ChannelReport{Channel: string(kind), State: ChannelOK, Invoked: true, ModelID: modelID}}
	for _, it := range items {
		id := strings.TrimSpace(it.id)
		if _, ok := eligibleSnap.Entry(id); !ok {
			if _, authed := authSnap.Entry(id); !authed {
				out.blockedAuth++
			}
			out.report.FilteredCount++
			continue
		}
		if it.score <= 0 || math.IsNaN(it.score) || math.IsInf(it.score, 0) || it.score < minScore {
			out.report.FilteredCount++
			continue
		}
		it.id = id
		if prev, ok := best[id]; !ok || betterHit(it, prev) {
			best[id] = it
		}
	}
	ordered := slices.Collect(maps.Values(best))
	slices.SortStableFunc(ordered, func(a, b rawRankItem) int { return cmp.Or(cmp.Compare(b.score, a.score), cmp.Compare(a.id, b.id)) })
	for idx, it := range ordered {
		reason := it.reason
		if reason == "" {
			reason = fmt.Sprintf("%s 第 %d 名", kind, idx+1)
		}
		out.sources[it.id] = MatchSource{Kind: kind, PriorityTier: tier, Rank: idx + 1, ModelID: modelID, RawScore: it.score, MatchedTerms: slices.Clone(it.terms), Reason: reason}
	}
	out.report.ReturnedCount = len(ordered)
	return out
}

// channelFaults 把补查通道故障写入告警，单路故障时结果仍可追溯。
func channelFaults(out channelOut) []string {
	switch {
	case out.failedHard:
		return []string{fmt.Sprintf("补查通道 %s 故障：%s", out.report.Channel, out.report.Reason)}
	case out.modelMissing:
		return []string{fmt.Sprintf("补查通道 %s 不可用：%s", out.report.Channel, out.report.Reason)}
	}
	return nil
}

// betterHit 比较同一入口的两次命中；同分时按理由和词项取定值，结果不随通道返回次序变化。
func betterHit(a, b rawRankItem) bool {
	if a.score != b.score {
		return a.score > b.score
	}
	if (a.reason != "") != (b.reason != "") {
		return a.reason != ""
	}
	if a.reason != b.reason {
		return a.reason < b.reason
	}
	return strings.Join(a.terms, "\x00") < strings.Join(b.terms, "\x00")
}

func mergeCandidates(snap Snapshot, treeHits []treeCandidate, semMap, bmMap map[string]MatchSource, slots int, softHints map[string][]string) ([]Candidate, int) {
	candidates := make([]Candidate, 0, len(treeHits)+slots)
	inTree := make(map[string]bool, len(treeHits))
	for idx, th := range treeHits {
		entry, ok := snap.Entry(th.entry.ID)
		if !ok {
			continue
		}
		inTree[entry.ID] = true
		sources := append([]MatchSource{{
			Kind: SourceTree, PriorityTier: PriorityDimensionTag, Rank: idx + 1,
			RuleID: th.ruleID, DimensionPaths: th.paths, Reason: th.reason,
		}}, channelSourcesFor(entry.ID, semMap, bmMap)...)
		candidates = append(candidates, buildCandidate(entry, true, sources, th.inferredHints))
	}
	if slots <= 0 {
		return candidates, 0
	}

	type bfItem struct {
		id        string
		sem, bm25 *MatchSource
	}
	poolMap := map[string]*bfItem{}
	for id, s := range semMap {
		if !inTree[id] {
			sc := s
			poolMap[id] = &bfItem{id: id, sem: &sc}
		}
	}
	for id, b := range bmMap {
		if inTree[id] {
			continue
		}
		bc := b
		if it, ok := poolMap[id]; ok {
			it.bm25 = &bc
		} else {
			poolMap[id] = &bfItem{id: id, bm25: &bc}
		}
	}
	pool := slices.Collect(maps.Values(poolMap))
	rankInfo := func(m *bfItem) (int, int, int, int, int) {
		dom, both := 1, 1
		if m.sem != nil && m.sem.Kind == SourceSemanticDomain {
			dom = 0
		}
		if m.sem != nil && m.bm25 != nil {
			both = 0
			return dom, both, min(m.sem.Rank, m.bm25.Rank), m.sem.Rank + m.bm25.Rank, 0
		}
		if m.bm25 != nil {
			return 1, 1, m.bm25.Rank, m.bm25.Rank, 2
		}
		if dom == 0 {
			return 0, 1, m.sem.Rank, m.sem.Rank, 1
		}
		return 1, 1, m.sem.Rank, m.sem.Rank, 3
	}
	slices.SortStableFunc(pool, func(a, b *bfItem) int {
		a0, a1, a2, a3, a4 := rankInfo(a)
		b0, b1, b2, b3, b4 := rankInfo(b)
		return cmp.Or(cmp.Compare(a0, b0), cmp.Compare(a1, b1), cmp.Compare(a2, b2), cmp.Compare(a3, b3), cmp.Compare(a4, b4), cmp.Compare(a.id, b.id))
	})

	added := 0
	for _, it := range pool {
		if added >= slots {
			break
		}
		entry, ok := snap.Entry(it.id)
		if !ok {
			continue
		}
		candidates = append(candidates, buildCandidate(entry, false, channelSourcesFor(it.id, semMap, bmMap), softHints[entry.ID]))
		added++
	}
	return candidates, added
}

func channelSourcesFor(id string, semMap, bmMap map[string]MatchSource) []MatchSource {
	var sources []MatchSource
	if s, ok := semMap[id]; ok {
		sources = append(sources, s)
	}
	if b, ok := bmMap[id]; ok {
		sources = append(sources, b)
	}
	return sources
}

func buildCandidate(entry Entry, treeMatched bool, sources []MatchSource, hints []string) Candidate {
	sortSources(sources)
	return Candidate{
		EntryID:       entry.ID,
		Kind:          entry.Kind,
		Revision:      entry.Revision,
		Title:         entry.Title,
		TreeMatched:   treeMatched,
		Sources:       sources,
		InferredHints: slices.Clone(hints),
	}
}

func sortSources(sources []MatchSource) {
	order := map[SourceKind]int{SourceTree: 1, SourceSemanticDomain: 2, SourceBM25: 3, SourceSemanticGeneral: 4}
	slices.SortStableFunc(sources, func(a, b MatchSource) int {
		return cmp.Or(cmp.Compare(order[a.Kind], order[b.Kind]), cmp.Compare(a.Rank, b.Rank))
	})
}

func withOptionalTimeout(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	if d <= 0 {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, d)
}
