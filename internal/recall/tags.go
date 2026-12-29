package recall

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
)

type TagAssertion struct {
	Dimension    string      `json:"dimension"`
	Perspective  Perspective `json:"perspective"`
	Values       []string    `json:"values,omitempty"`
	Unknown      bool        `json:"unknown,omitempty"`
	RawValue     string      `json:"raw_value,omitempty"`
	Origin       TagOrigin   `json:"origin"`
	Excluded     bool        `json:"excluded,omitempty"`
	Cleared      bool        `json:"cleared,omitempty"`
	EvidenceRefs []string    `json:"evidence_refs,omitempty"`
	Reason       string      `json:"reason,omitempty"`
	Actor        string      `json:"actor,omitempty"`
	At           time.Time   `json:"at,omitempty"`
}

type TagInput struct {
	Dimension    string   `json:"dimension"`
	Values       []string `json:"values,omitempty"`
	Unknown      bool     `json:"unknown,omitempty"`
	RawValue     string   `json:"raw_value,omitempty"`
	Excluded     bool     `json:"excluded,omitempty"`
	Clear        bool     `json:"clear,omitempty"`
	EvidenceRefs []string `json:"evidence_refs,omitempty"`
	Reason       string   `json:"reason,omitempty"`
}

type TagChange struct {
	Revision  int           `json:"revision"`
	Action    string        `json:"action"`
	Dimension string        `json:"dimension"`
	Origin    TagOrigin     `json:"origin"`
	Before    *TagAssertion `json:"before,omitempty"`
	After     *TagAssertion `json:"after,omitempty"`
}

type TagRevisionRequest struct {
	ExpectedRevision int        `json:"expected_revision"`
	Actor            string     `json:"actor"`
	Reason           string     `json:"reason"`
	EvidenceRefs     []string   `json:"evidence_refs,omitempty"`
	Edits            []TagInput `json:"edits"`
	Now              time.Time  `json:"now,omitempty"`
}

type RecomputeReport struct {
	Revision            int      `json:"revision"`
	PreservedManualDims []string `json:"preserved_manual_dims,omitempty"`
	RejectedSuggestions []string `json:"rejected_suggestions,omitempty"`
}

// TagSet 按事实、推测、人工三层物理分离维护标签与修订历史，显式人工纠错不被重算覆盖。
type TagSet struct {
	SubjectKind string                  `json:"subject_kind"`
	SubjectID   string                  `json:"subject_id"`
	TaxonomyRef TaxonomyRef             `json:"taxonomy_ref"`
	Revision    int                     `json:"revision"`
	Facts       map[string]TagAssertion `json:"facts,omitempty"`
	Inferred    map[string]TagAssertion `json:"inferred,omitempty"`
	Manual      map[string]TagAssertion `json:"manual,omitempty"`
	History     []TagChange             `json:"history,omitempty"`
}

func NewTagSet(kind, subjectID string, tax *Taxonomy) (*TagSet, error) {
	if tax == nil || strings.TrimSpace(subjectID) == "" {
		return nil, fmt.Errorf("%w: 词表与 subject_id 不能为空", ErrInvalidQuery)
	}
	return &TagSet{
		SubjectKind: kind, SubjectID: strings.TrimSpace(subjectID), TaxonomyRef: tax.Ref(), Revision: 1,
		Facts: map[string]TagAssertion{}, Inferred: map[string]TagAssertion{}, Manual: map[string]TagAssertion{},
	}, nil
}

func (ts *TagSet) ApplyFacts(tax *Taxonomy, inputs []TagInput, actor string, now time.Time, allowUnknown bool) error {
	_, err := ts.applyLayer(tax, ts.Facts, OriginFact, "apply_fact", inputs, actor, now, allowUnknown, false)
	return err
}

func (ts *TagSet) ApplySuggestions(tax *Taxonomy, inputs []TagInput, producer string, now time.Time, allowUnknown bool) ([]string, error) {
	return ts.applyLayer(tax, ts.Inferred, OriginInferred, "apply_suggestion", inputs, producer, now, allowUnknown, true)
}

// Revise 提交人工显式纠错，校验 ExpectedRevision 防止静默覆盖。
func (ts *TagSet) Revise(tax *Taxonomy, req TagRevisionRequest, allowUnknown bool) error {
	if err := ts.checkBinding(tax); err != nil {
		return err
	}
	if req.ExpectedRevision != ts.Revision {
		return fmt.Errorf("%w: 期望修订 %d，当前修订 %d", ErrRevisionConflict, req.ExpectedRevision, ts.Revision)
	}
	if strings.TrimSpace(req.Actor) == "" || len(req.Edits) == 0 {
		return fmt.Errorf("%w: 人工更正必须提供 actor 与至少一项修改", ErrInvalidCorrection)
	}
	edits := slices.Clone(req.Edits)
	for i := range edits {
		if edits[i].Reason == "" {
			edits[i].Reason = req.Reason
		}
		if len(edits[i].EvidenceRefs) == 0 {
			edits[i].EvidenceRefs = req.EvidenceRefs
		}
	}
	if _, err := ts.applyLayer(tax, ts.Manual, OriginManual, "manual_revise", edits, req.Actor, req.Now, allowUnknown, false); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidCorrection, err)
	}
	return nil
}

// Recompute 重算事实与推测层，完整保留全部显式人工纠错。
func (ts *TagSet) Recompute(tax *Taxonomy, facts, suggestions []TagInput, actor string, now time.Time, allowUnknown bool) (RecomputeReport, error) {
	if err := ts.checkBinding(tax); err != nil {
		return RecomputeReport{}, err
	}
	if now.IsZero() {
		now = time.Now()
	}
	pFacts, _, err := parseTags(tax, facts, OriginFact, actor, now, allowUnknown, false)
	if err != nil {
		return RecomputeReport{}, err
	}
	pInf, rejected, err := parseTags(tax, suggestions, OriginInferred, actor, now, allowUnknown, true)
	if err != nil {
		return RecomputeReport{}, err
	}
	ts.Facts, ts.Inferred = map[string]TagAssertion{}, map[string]TagAssertion{}
	for _, a := range pFacts {
		ts.Facts[a.Dimension] = a
	}
	for _, a := range pInf {
		ts.Inferred[a.Dimension] = a
	}
	ts.Revision++
	ts.History = append(ts.History, TagChange{Revision: ts.Revision, Action: "recompute", Origin: OriginFact})
	return RecomputeReport{Revision: ts.Revision, PreservedManualDims: slices.Sorted(maps.Keys(ts.Manual)), RejectedSuggestions: rejected}, nil
}

func (ts *TagSet) Effective(dim string) (TagAssertion, bool) {
	if ts == nil {
		return TagAssertion{}, false
	}
	if m, ok := ts.Manual[dim]; ok {
		return cloneAssertion(m), !m.Cleared
	}
	if f, ok := ts.Facts[dim]; ok {
		return cloneAssertion(f), true
	}
	if inf, ok := ts.Inferred[dim]; ok {
		return cloneAssertion(inf), true
	}
	return TagAssertion{}, false
}

// partition 拆出维度树硬约束（人工>事实，排除标量维度如预算）、推测软提示与事实/推测冲突。
func (ts *TagSet) partition(tax *Taxonomy) (map[string]TagAssertion, map[string]TagAssertion, []string) {
	hard, soft, seen := map[string]TagAssertion{}, map[string]TagAssertion{}, map[string]struct{}{}
	if ts == nil {
		return hard, soft, nil
	}
	for _, m := range []map[string]TagAssertion{ts.Facts, ts.Manual, ts.Inferred} {
		for d := range m {
			seen[d] = struct{}{}
		}
	}
	var conflicts []string
	for _, dim := range slices.Sorted(maps.Keys(seen)) {
		if def, ok := tax.Dimension(dim); ok && def.Kind == DimensionScalar {
			continue
		}
		if m, ok := ts.Manual[dim]; ok {
			if !m.Cleared && !m.Unknown {
				hard[dim] = cloneAssertion(m)
			}
			continue
		}
		if f, ok := ts.Facts[dim]; ok && !f.Unknown {
			hard[dim] = cloneAssertion(f)
			if inf, has := ts.Inferred[dim]; has && !inf.Unknown && !slices.Equal(f.Values, inf.Values) {
				conflicts = append(conflicts, fmt.Sprintf("%s: 推测值 %v 与事实 %v 不一致，已采用事实约束", dim, inf.Values, f.Values))
			}
			continue
		}
		if inf, ok := ts.Inferred[dim]; ok && !inf.Unknown && len(inf.Values) > 0 {
			soft[dim] = cloneAssertion(inf)
		}
	}
	return hard, soft, conflicts
}

func (ts *TagSet) applyLayer(tax *Taxonomy, target map[string]TagAssertion, origin TagOrigin, action string, inputs []TagInput, actor string, now time.Time, allowUnknown, softReject bool) ([]string, error) {
	if err := ts.checkBinding(tax); err != nil {
		return nil, err
	}
	if now.IsZero() {
		now = time.Now()
	}
	parsed, rejected, err := parseTags(tax, inputs, origin, actor, now, allowUnknown, softReject)
	if err != nil || len(parsed) == 0 {
		return rejected, err
	}
	ts.Revision++
	for _, a := range parsed {
		var before *TagAssertion
		if action == "manual_revise" {
			if prev, ok := ts.Effective(a.Dimension); ok {
				before = &prev
			}
		} else if prev, ok := target[a.Dimension]; ok {
			p := cloneAssertion(prev)
			before = &p
		}
		target[a.Dimension] = a
		after := cloneAssertion(a)
		ts.History = append(ts.History, TagChange{Revision: ts.Revision, Action: action, Dimension: a.Dimension, Origin: origin, Before: before, After: &after})
	}
	return rejected, nil
}

func (ts *TagSet) checkBinding(tax *Taxonomy) error {
	if ts == nil || tax == nil {
		return fmt.Errorf("%w: 标注集与词表不能为空", ErrInvalidQuery)
	}
	if ref := tax.Ref(); ts.TaxonomyRef.ID != ref.ID || ts.TaxonomyRef.Revision != ref.Revision || ts.TaxonomyRef.Version != ref.Version {
		return fmt.Errorf("%w: 词表绑定不一致", ErrTaxonomyInvalid)
	}
	for _, layer := range []map[string]TagAssertion{ts.Facts, ts.Inferred, ts.Manual} {
		for dim := range layer {
			if _, ok := tax.Dimension(dim); !ok {
				return fmt.Errorf("%w: %q", ErrUnknownDimension, dim)
			}
		}
	}
	return nil
}

func parseTags(tax *Taxonomy, inputs []TagInput, origin TagOrigin, actor string, now time.Time, allowUnknown, softReject bool) ([]TagAssertion, []string, error) {
	var accepted []TagAssertion
	var rejected []string
	for _, in := range inputs {
		dim := strings.TrimSpace(in.Dimension)
		def, ok := tax.Dimension(dim)
		a, err := TagAssertion{Dimension: dim, Perspective: def.Perspective, Origin: origin, Excluded: in.Excluded, Cleared: in.Clear, EvidenceRefs: slices.Clone(in.EvidenceRefs), Reason: strings.TrimSpace(in.Reason), Actor: strings.TrimSpace(actor), At: now}, error(nil)
		switch {
		case !ok:
			err = fmt.Errorf("%w: %q", ErrUnknownDimension, dim)
		case (in.Clear && origin != OriginManual) || (in.Excluded && origin == OriginInferred):
			err = fmt.Errorf("%w: 来源 %s 不允许该操作", ErrInvalidCorrection, origin)
		case in.Clear:
		case in.Unknown || (len(in.Values) == 0 && strings.TrimSpace(in.RawValue) != ""):
			a.Unknown, a.RawValue = true, strings.TrimSpace(in.RawValue)
		case len(in.Values) == 0:
			err = fmt.Errorf("%w: 维度 %q 缺少取值", ErrUnknownTagValue, dim)
		default:
			for _, raw := range in.Values {
				c, rErr := tax.Resolve(dim, raw)
				if rErr != nil {
					if allowUnknown {
						a.Unknown, a.RawValue, a.Values = true, strings.TrimSpace(raw), nil
						break
					}
					err = rErr
					break
				}
				if !slices.Contains(a.Values, c) {
					a.Values = append(a.Values, c)
				}
			}
			slices.Sort(a.Values)
			if !a.Unknown {
				a.RawValue = strings.TrimSpace(in.RawValue)
			}
		}
		if err != nil {
			if softReject {
				rejected = append(rejected, fmt.Sprintf("%s: %v", in.Dimension, err))
				continue
			}
			return nil, nil, err
		}
		accepted = append(accepted, a)
	}
	return accepted, rejected, nil
}

func cloneAssertion(a TagAssertion) TagAssertion {
	a.Values, a.EvidenceRefs = slices.Clone(a.Values), slices.Clone(a.EvidenceRefs)
	return a
}
