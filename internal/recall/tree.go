package recall

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
)

type treeCandidate struct {
	entry         Entry
	ruleID        string
	paths         []DimensionMatchPath
	totalDepth    int
	exactCount    int
	inferredHints []string
	reason        string
}

// AuthorizeSnapshot 在检索或显式选用前核验原快照唯一性，并按权限、业务范围、类型与有效期收窄视图。
// 校验顺序保持原约：必填字段 -> 授权与作用域 -> 原快照全量 ID 唯一性 -> 类型/条目授权/有效期过滤。
func AuthorizeSnapshot(snap Snapshot, q Query, now time.Time) (Snapshot, int, error) {
	if strings.TrimSpace(snap.ID) == "" || strings.TrimSpace(snap.Revision.CatalogRevision) == "" ||
		strings.TrimSpace(snap.Revision.AuthRevision) == "" || strings.TrimSpace(snap.Revision.TaxonomyRevision) == "" ||
		strings.TrimSpace(q.Purpose) == "" {
		return Snapshot{}, 0, fmt.Errorf("%w: 快照标识、修订号或 purpose 缺失", ErrInvalidQuery)
	}
	g, purpose, subject := snap.Grant, strings.TrimSpace(q.Purpose), strings.TrimSpace(q.SubjectID)
	if g.Revoked || len(g.AllowedPurposes) == 0 || !slices.Contains(g.AllowedPurposes, purpose) ||
		(g.SubjectID != "" && subject != g.SubjectID) || (len(g.AllowedEntryIDs) == 0 && !g.TrustSnapshotEntries) {
		return Snapshot{}, 0, fmt.Errorf("%w: 主体、用途或可见目录未获授权", ErrAccessDenied)
	}
	for k, v := range q.Scope {
		if gv, locked := g.Scope[k]; locked && gv != v {
			return Snapshot{}, 0, fmt.Errorf("%w: 请求范围 %s=%q 越出授权范围 %q", ErrAccessDenied, k, v, gv)
		}
	}

	allowed, scope := map[string]bool{}, maps.Clone(g.Scope)
	for _, id := range g.AllowedEntryIDs {
		allowed[id] = true
	}
	if scope == nil {
		scope = map[string]string{}
	}
	maps.Copy(scope, q.Scope)
	if subject == "" {
		subject = g.SubjectID
	}

	seen := make(map[string]bool, len(snap.Entries))
	entries := make([]Entry, 0, len(snap.Entries))
	byID := make(map[string]Entry, len(snap.Entries))
	blocked := 0
	for _, raw := range snap.Entries {
		id := strings.TrimSpace(raw.ID)
		if id == "" {
			continue
		}
		// 唯一性检查先于类型收窄、条目授权和有效期过滤，且不回显条目标识或内容，避免泄露越权条目。
		if seen[id] {
			return Snapshot{}, 0, fmt.Errorf("%w: 快照含重复条目 ID", ErrInvalidQuery)
		}
		seen[id] = true
		if len(q.Kinds) > 0 && !slices.Contains(q.Kinds, raw.Kind) {
			continue
		}
		if (len(allowed) > 0 && !allowed[id]) || !entryAuthorized(raw, subject, purpose, scope) {
			blocked++
			continue
		}
		if !entryActiveAt(raw, now) {
			continue
		}
		cp := cloneEntry(raw)
		cp.ID = id
		entries = append(entries, cp)
		byID[id] = cp
	}
	return Snapshot{ID: snap.ID, Revision: snap.Revision, Grant: g, Entries: entries, byID: byID}, blocked, nil
}

func entryActiveAt(e Entry, now time.Time) bool {
	if e.Status != "" && e.Status != EntryActive {
		return false
	}
	if e.ValidFrom != nil && now.Before(*e.ValidFrom) {
		return false
	}
	if e.ValidUntil != nil && !now.Before(*e.ValidUntil) {
		return false
	}
	return true
}

func entryAuthorized(e Entry, subject, purpose string, scope map[string]string) bool {
	if (len(e.AllowedPurposes) > 0 && !slices.Contains(e.AllowedPurposes, purpose)) ||
		(len(e.AllowedSubjects) > 0 && (subject == "" || !slices.Contains(e.AllowedSubjects, subject))) {
		return false
	}
	for k, v := range e.Scope {
		if v != "" && scope[k] != v {
			return false
		}
	}
	return true
}

// matchDimensionTree 执行多维同一规则层级查找，按稳定入口去重并保留冲突组分歧。
func matchDimensionTree(tax *Taxonomy, snap Snapshot, tags *TagSet) ([]treeCandidate, []string, error) {
	if tags == nil {
		return nil, nil, nil
	}
	hard, soft, conflicts := tags.partition(tax)
	if len(hard) == 0 {
		return nil, conflicts, nil
	}
	var hits []treeCandidate
	for _, entry := range snap.Entries {
		var best treeCandidate
		found := false
		for _, rule := range entry.Rules {
			cand, ok, err := evalSingleRule(tax, entry, rule, hard, soft)
			if err != nil {
				return nil, conflicts, err
			}
			if ok && (!found || compareTreeCandidate(cand, best) < 0) {
				best, found = cand, true
			}
		}
		if found {
			hits = append(hits, best)
		}
	}
	slices.SortStableFunc(hits, compareTreeCandidate)
	groups := map[string][]string{}
	for _, h := range hits {
		if h.entry.ConflictKey != "" {
			groups[h.entry.ConflictKey] = append(groups[h.entry.ConflictKey], h.entry.ID)
		}
	}
	for _, k := range slices.Sorted(maps.Keys(groups)) {
		if len(groups[k]) > 1 {
			slices.Sort(groups[k])
			conflicts = append(conflicts, fmt.Sprintf("冲突组 %q 同时命中 %v，保留分歧交下游澄清", k, groups[k]))
		}
	}
	return hits, conflicts, nil
}

func evalSingleRule(tax *Taxonomy, entry Entry, rule ApplicabilityRule, hard, soft map[string]TagAssertion) (treeCandidate, bool, error) {
	if len(rule.Conditions) == 0 {
		return treeCandidate{}, false, nil
	}
	if conflict, err := ruleConflictsHard(tax, rule, hard); err != nil || conflict {
		return treeCandidate{}, false, err
	}

	dims := slices.Sorted(maps.Keys(rule.Conditions))
	paths, parts, totalDepth, exactCount := make([]DimensionMatchPath, 0, len(dims)), make([]string, 0, len(dims)), 0, 0
	for _, dim := range dims {
		q, ok := hard[dim]
		if !ok || q.Excluded || len(q.Values) == 0 {
			return treeCandidate{}, false, nil
		}
		p, matched, err := matchDimensionCondition(tax, dim, q, rule.Conditions[dim])
		if err != nil || !matched {
			return treeCandidate{}, false, err
		}
		paths, totalDepth = append(paths, p), totalDepth+len(p.Path)-1
		if p.Level == MatchLevelExact {
			exactCount++
			parts = append(parts, fmt.Sprintf("%s=%s(精确)", p.Dimension, p.MatchedNode))
		} else {
			parts = append(parts, fmt.Sprintf("%s:%s(上级通则)", p.Dimension, strings.Join(p.Path, "->")))
		}
	}
	hints, err := softRuleHints(tax, rule, hard, soft)
	if err != nil {
		return treeCandidate{}, false, err
	}
	return treeCandidate{
		entry: entry, ruleID: rule.ID, paths: paths, totalDepth: totalDepth, exactCount: exactCount,
		inferredHints: hints, reason: fmt.Sprintf("命中规则 %s：%s", rule.ID, strings.Join(parts, "，")),
	}, true, nil
}

// EntryHardExcluded 判断单个已授权条目是否被当前标签的已知硬条件（人工>事实）硬性排除。
// 多条适用规则逐条独立判定，不串维度；无适用规则或至少存在一条不触发硬排除的规则时保留。
func EntryHardExcluded(tax *Taxonomy, entry Entry, tags *TagSet) (bool, error) {
	if tax == nil || tags == nil {
		return false, nil
	}
	if err := tags.checkBinding(tax); err != nil {
		return false, err
	}
	hard, _, _ := tags.partition(tax)
	return entryHardExcluded(tax, entry, hard)
}

// FilterHardExcluded 在同一授权快照上先行统一过滤命中硬性排除条件的条目，返回同修订不可变视图与过滤数。
// 缺字段、未知值、标量维度与软推测均不作为硬约束。
func FilterHardExcluded(tax *Taxonomy, snap Snapshot, tags *TagSet) (Snapshot, int, error) {
	if tax == nil || tags == nil {
		return snap, 0, nil
	}
	if err := tags.checkBinding(tax); err != nil {
		return Snapshot{}, 0, err
	}
	hard, _, _ := tags.partition(tax)
	if len(hard) == 0 {
		return snap, 0, nil
	}
	entries := make([]Entry, 0, len(snap.Entries))
	byID := make(map[string]Entry, len(snap.Entries))
	excludedCount := 0
	for _, e := range snap.Entries {
		excluded, err := entryHardExcluded(tax, e, hard)
		if err != nil {
			return Snapshot{}, 0, err
		}
		if excluded {
			excludedCount++
			continue
		}
		cp := cloneEntry(e)
		entries = append(entries, cp)
		byID[cp.ID] = cp
	}
	return Snapshot{ID: snap.ID, Revision: snap.Revision, Grant: snap.Grant, Entries: entries, byID: byID}, excludedCount, nil
}

func entryHardExcluded(tax *Taxonomy, entry Entry, hard map[string]TagAssertion) (bool, error) {
	if len(hard) == 0 || len(entry.Rules) == 0 {
		return false, nil
	}
	hasEligible := false
	for _, rule := range entry.Rules {
		excluded, err := ruleHardExcluded(tax, rule, hard)
		if err != nil {
			return false, err
		}
		if !excluded {
			hasEligible = true
		}
	}
	return !hasEligible, nil
}

// ruleHardExcluded 判断单条适用规则是否触发明确硬性排除（条目 Excludes 或查询显式 Excluded）。
// 缺字段、未知值、标量维度、软推测与普通正条件未命中均不视作硬性排除，避免过度约束通用规则与补查。
func ruleHardExcluded(tax *Taxonomy, rule ApplicabilityRule, hard map[string]TagAssertion) (bool, error) {
	if len(hard) == 0 {
		return false, nil
	}
	for _, dim := range slices.Sorted(maps.Keys(rule.Excludes)) {
		exVals := rule.Excludes[dim]
		if len(exVals) == 0 {
			continue
		}
		q, ok := hard[dim]
		if !ok || q.Excluded || len(q.Values) == 0 {
			continue
		}
		if hit, err := anyAncestorMatch(tax, dim, q.Values, exVals); err != nil || hit {
			return hit, err
		}
	}
	for _, dim := range slices.Sorted(maps.Keys(hard)) {
		q := hard[dim]
		if !q.Excluded || len(q.Values) == 0 {
			continue
		}
		cond, has := rule.Conditions[dim]
		if !has || len(cond.Values) == 0 {
			continue
		}
		if hit, err := allValuesUnderAny(tax, dim, cond.Values, q.Values); err != nil || hit {
			return hit, err
		}
	}
	return false, nil
}

// ruleConflictsHard 判断规则是否与已知硬条件（人工>事实）矛盾；规则未涉及的硬维度不算矛盾。
func ruleConflictsHard(tax *Taxonomy, rule ApplicabilityRule, hard map[string]TagAssertion) (bool, error) {
	if excluded, err := ruleHardExcluded(tax, rule, hard); err != nil || excluded {
		return excluded, err
	}
	for _, dim := range slices.Sorted(maps.Keys(rule.Conditions)) {
		cond := rule.Conditions[dim]
		if q, ok := hard[dim]; ok && !q.Excluded && len(q.Values) > 0 {
			if _, matched, err := matchDimensionCondition(tax, dim, q, cond); err != nil {
				return false, err
			} else if !matched {
				return true, nil
			}
		}
	}
	return false, nil
}

// softRuleHints 计算规则与推测标签的吻合项。推测只作解释性软证据：规则与任何已知硬条件矛盾时不给提示，
// 提示本身不计维度命中，也不改变候选排序。
func softRuleHints(tax *Taxonomy, rule ApplicabilityRule, hard, soft map[string]TagAssertion) ([]string, error) {
	if len(soft) == 0 || len(rule.Conditions) == 0 {
		return nil, nil
	}
	if conflict, err := ruleConflictsHard(tax, rule, hard); err != nil || conflict {
		return nil, err
	}
	var hints []string
	for _, dim := range slices.Sorted(maps.Keys(soft)) {
		cond, has := rule.Conditions[dim]
		if !has {
			continue
		}
		p, ok, err := matchDimensionCondition(tax, dim, soft[dim], cond)
		if err != nil {
			return nil, err
		}
		if ok {
			hints = append(hints, fmt.Sprintf("推测提示命中 %s=%s(%s)", dim, p.MatchedNode, p.Level))
		}
	}
	return hints, nil
}

// backfillSoftHints 为补查候选附加推测软证据。候选已由 BM25/Q8 在授权快照内召回，
// 这里只解释其规则与推测标签的关系，不新增候选；已被维度树命中的入口沿用树上的提示。
func backfillSoftHints(tax *Taxonomy, tags *TagSet, snap Snapshot, treeHits []treeCandidate, semMap, bmMap map[string]MatchSource) (map[string][]string, error) {
	if tags == nil {
		return nil, nil
	}
	hard, soft, _ := tags.partition(tax)
	if len(soft) == 0 {
		return nil, nil
	}
	ids := map[string]bool{}
	for id := range semMap {
		ids[id] = true
	}
	for id := range bmMap {
		ids[id] = true
	}
	for _, h := range treeHits {
		delete(ids, h.entry.ID)
	}
	var hints map[string][]string
	for _, id := range slices.Sorted(maps.Keys(ids)) {
		entry, ok := snap.Entry(id)
		if !ok {
			continue
		}
		for _, rule := range entry.Rules {
			hs, err := softRuleHints(tax, rule, hard, soft)
			if err != nil {
				return nil, err
			}
			for _, h := range hs {
				if !slices.Contains(hints[id], h) {
					if hints == nil {
						hints = map[string][]string{}
					}
					hints[id] = append(hints[id], h)
				}
			}
		}
	}
	return hints, nil
}

func anyAncestorMatch(tax *Taxonomy, dim string, children, targets []string) (bool, error) {
	for _, c := range children {
		for _, t := range targets {
			if d, _, err := tax.AncestorDepth(dim, c, t); err != nil || d >= 0 {
				return d >= 0, err
			}
		}
	}
	return false, nil
}

// allValuesUnderAny 判断同维度 OR 取值是否全部落入被排除节点或其子树下，避免误杀仍含未排除分支的规则。
func allValuesUnderAny(tax *Taxonomy, dim string, values, targets []string) (bool, error) {
	if len(values) == 0 || len(targets) == 0 {
		return false, nil
	}
	for _, v := range values {
		matched := false
		for _, t := range targets {
			d, _, err := tax.AncestorDepth(dim, v, t)
			if err != nil {
				return false, err
			}
			if d >= 0 {
				matched = true
				break
			}
		}
		if !matched {
			return false, nil
		}
	}
	return true, nil
}

func matchDimensionCondition(tax *Taxonomy, dim string, q TagAssertion, cond DimensionCondition) (DimensionMatchPath, bool, error) {
	bestDepth, best := -1, DimensionMatchPath{}
	for _, qv := range q.Values {
		for _, rv := range cond.Values {
			d, chain, err := tax.AncestorDepth(dim, qv, rv)
			if err != nil {
				return DimensionMatchPath{}, false, err
			}
			if d < 0 || (d > 0 && !cond.CoverDescendants) {
				continue
			}
			lvl := MatchLevelExact
			if d > 0 {
				lvl = MatchLevelGeneralAncestor
			}
			cand := DimensionMatchPath{Dimension: dim, QueryValue: chain[0], MatchedNode: chain[len(chain)-1], Path: chain, Level: lvl, Origin: q.Origin}
			if bestDepth < 0 || d < bestDepth || (d == bestDepth && cand.MatchedNode < best.MatchedNode) {
				bestDepth, best = d, cand
			}
		}
	}
	return best, bestDepth >= 0, nil
}

func compareTreeCandidate(a, b treeCandidate) int {
	return cmp.Or(cmp.Compare(len(b.paths), len(a.paths)), cmp.Compare(a.totalDepth, b.totalDepth), cmp.Compare(b.exactCount, a.exactCount), cmp.Compare(len(b.inferredHints), len(a.inferredHints)), cmp.Compare(a.entry.ID, b.entry.ID), cmp.Compare(a.ruleID, b.ruleID))
}
