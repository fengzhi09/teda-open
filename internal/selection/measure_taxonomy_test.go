package selection

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	"teda/internal/recall"
)

func TestDualSceneSnapshotRejectsUnknownTaxonomyBeforeGrantingAccess(t *testing.T) {
	rev := baseRevision()
	rev.TaxonomyRevision = "tax-unknown"
	grant := dualGrant("A")
	extra := recall.Entry{ID: "extra-private-entry"}
	snap := DualSceneSnapshot("unavailable", rev, grant, extra)
	want := recall.Snapshot{Revision: recall.SnapshotRevision{TaxonomyRevision: rev.TaxonomyRevision}}
	if !reflect.DeepEqual(snap, want) {
		t.Fatalf("未知词表修订不应携带目录、附加条目或授权: %+v", snap)
	}
	tax, err := DefaultTaxonomy()
	if err != nil {
		t.Fatal(err)
	}
	engine, err := recall.NewEngine(tax, recall.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := engine.Recall(context.Background(), snap, recall.Query{SubjectID: "user-1", Purpose: "coding", Text: "查询"}); !errors.Is(err, recall.ErrSnapshotStale) {
		t.Fatalf("未知修订快照应保留 stale 诊断: %v", err)
	}
}

func TestMeasurementFacetUsesAuthorizedRecallAndKeepsLegacyTags(t *testing.T) {
	tax, err := DefaultTaxonomy()
	if err != nil {
		t.Fatal(err)
	}
	key := string(recall.W5HHowToMeasure)
	if dim, ok := tax.Dimension(key); !ok || dim.W5H != recall.W5HHowToMeasure {
		t.Fatalf("default measurement facet missing: %+v", dim)
	}
	old, err := DualSceneTaxonomyForRevision(DualSceneLegacyTaxonomyRevision)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := old.Dimension(key); ok || old.Ref().Revision == tax.Ref().Revision {
		t.Fatal("旧词表不能声明新切面且必须保留原修订")
	}
	oldTags := mustTags(t, old, "goal-1",
		recall.TagInput{Dimension: "intent", Values: []string{"modify_code"}},
		recall.TagInput{Dimension: "deliverable", Values: []string{"code_patch"}})
	raw, err := json.Marshal(oldTags)
	if err != nil {
		t.Fatal(err)
	}
	var restored recall.TagSet
	if err := json.Unmarshal(raw, &restored); err != nil {
		t.Fatal(err)
	}
	eng, err := recall.NewEngine(tax, recall.Options{})
	if err != nil {
		t.Fatal(err)
	}
	query := recall.Query{SubjectID: "user-1", Purpose: "coding", Tags: &restored, DisableBackfill: true}
	legacyRev := baseRevision()
	legacyRev.TaxonomyRevision = DualSceneLegacyTaxonomyRevision
	snap := DualSceneSnapshot("legacy", legacyRev, dualGrant(""))
	if _, err := eng.Recall(context.Background(), snap, query); !errors.Is(err, recall.ErrSnapshotStale) {
		t.Fatalf("当前引擎必须拒绝旧快照: %v", err)
	}
	legacySelector, _, err := NewDualSceneSelectorForRevision(DualSceneLegacyTaxonomyRevision, recall.Options{}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	request := Request{Snapshot: snap, Query: query, FixedEntryID: EntryCodingSuite}
	legacy, err := legacySelector.Select(context.Background(), request)
	if err != nil || legacy.Selected == nil || legacy.Selected.EntryID != EntryCodingSuite ||
		legacy.SnapshotRevision.TaxonomyRevision != DualSceneLegacyTaxonomyRevision {
		t.Fatalf("旧索引与标签应按原修订可查: %+v %v", legacy, err)
	}
	replayed, err := legacySelector.Select(context.Background(), request)
	if err != nil || !reflect.DeepEqual(legacy.Selected, replayed.Selected) || legacy.SnapshotRevision != replayed.SnapshotRevision {
		t.Fatalf("旧快照重读不能改写修订或选用结果: %+v %v", replayed, err)
	}
	// A v1 tag set from the provisional implementation must not smuggle the
	// new fact into v1, including an explicit/fixed selection.
	restored.Facts[key] = recall.TagAssertion{Dimension: key, Values: []string{MeasurementStructuredResult}}
	if _, err := legacySelector.Select(context.Background(), request); !errors.Is(err, recall.ErrInvalidQuery) {
		t.Fatalf("伪造 tax-v1 新标签必须拒绝: %v", err)
	}
	delete(restored.Facts, key)
	legacyDenied := request
	legacyDenied.Snapshot.Grant.Revoked = true
	if _, err := legacySelector.Select(context.Background(), legacyDenied); !errors.Is(err, recall.ErrAccessDenied) {
		t.Fatalf("读取旧版不恢复授权: %v", err)
	}

	methodEntry := func(id, method, subject string) recall.Entry {
		return recall.Entry{
			ID: id, Title: id, Kind: "verification_method", Revision: "1",
			AllowedSubjects: []string{subject},
			Rules:           []recall.ApplicabilityRule{{ID: id, Conditions: map[string]recall.DimensionCondition{key: condExact(method)}}},
		}
	}
	methods := []recall.Entry{
		methodEntry("fixed-structured", "structured_result", "user-1"),
		methodEntry("fixed-exit", "process_exit_status", "user-1"),
		methodEntry("private-structured", "structured_result", "another-user"),
		{ID: "execution-only", Title: "execution-only", Kind: "verification_method", Revision: "1",
			Rules: []recall.ApplicabilityRule{{ID: "execute", Conditions: map[string]recall.DimensionCondition{"stage": condExact("coding_execute")}}}},
	}
	snap = DualSceneSnapshot("measurement", baseRevision(), dualGrant(""), methods...)
	query.Tags = mustTags(t, tax, "goal-1", recall.TagInput{Dimension: key, Values: []string{"结构化验收结果"}})
	query.Kinds = []string{"verification_method"}
	got, err := eng.Recall(context.Background(), snap, query)
	if err != nil || len(got.Candidates) != 1 || got.Candidates[0].EntryID != "fixed-structured" || got.BlockedUnauthorized != 1 {
		t.Fatalf("only the authorized exact measurement method may match: %+v %v", got, err)
	}
}

func TestCustomTaxonomyAcceptsAllEightFacets(t *testing.T) {
	ref := recall.TaxonomyRef{ID: "customer-taxonomy", Version: "1", Revision: "first"}
	facets := []recall.W5H{recall.W5HWho, recall.W5HWhat, recall.W5HWhy, recall.W5HWhen, recall.W5HWhere, recall.W5HHow, recall.W5HHowMuch, recall.W5HHowToMeasure}
	var dimensions []recall.DimensionDef
	for _, facet := range facets {
		dimensions = append(dimensions, treeDim("custom-"+string(facet), string(facet), recall.PerspectiveUser, facet, nodeDef("own-"+string(facet), "", "")))
	}
	tax, err := recall.NewTaxonomy(ref, dimensions)
	if err != nil {
		t.Fatal(err)
	}
	for _, dim := range dimensions {
		if got, err := tax.Resolve(dim.Key, dim.Nodes[0].Key); err != nil || got != dim.Nodes[0].Key {
			t.Fatalf("custom facet %q did not resolve: %q %v", dim.W5H, got, err)
		}
	}
}
