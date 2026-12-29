package suitebilling

import (
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"teda/internal/resource"
)

func TestCallBasisKeepsOriginalEventPricesAndScope(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "suite.db")
	ledger := openTestStore(t, path)

	feature := FeatureGrant{
		Workspace: "shop-a", Feature: "third-party", Authorization: "feature-old", PriceRevision: "features-f1",
		Currency: "USD", Minor: 11,
	}
	holding := Holding{
		Workspace: feature.Workspace, Suite: testKey, Feature: feature.Feature, Authorization: "holding-old", CallLimit: 6,
		Price: Price{Revision: "p1", Currency: "TWD", HoldingMinor: 37, CallMinor: 5},
	}
	writeTerms := func(f FeatureGrant, h Holding) {
		t.Helper()
		if err := ledger.ConfigureFeature(ctx, f); err != nil {
			t.Fatal(err)
		}
		if err := ledger.ConfigureHolding(ctx, h); err != nil {
			t.Fatal(err)
		}
	}
	writeTerms(feature, holding)
	// Another publisher can have the same suite, feature, and holding authorization string.
	beta := holding
	beta.Suite.PublisherID = "beta"
	beta.Price.Currency, beta.Price.HoldingMinor, beta.Price.CallMinor = "JPY", 710, 150
	if err := ledger.ConfigureHolding(ctx, beta); err != nil {
		t.Fatal(err)
	}
	otherFeature, otherHolding := feature, holding
	otherFeature.Workspace, otherHolding.Workspace = "shop-b", "shop-b"
	otherFeature.Currency, otherFeature.Minor = "CNY", 88
	otherHolding.Price.Currency, otherHolding.Price.HoldingMinor = "CNY", 44
	writeTerms(otherFeature, otherHolding)

	settle := func(workspace, invocation, revision string, key resource.SuiteKey) Receipt {
		t.Helper()
		req := testRequest(workspace, invocation, "team", key)
		req.PriceRevision = revision
		admitted, created, err := ledger.Admit(ctx, req)
		if err != nil || !created {
			t.Fatalf("admit = %+v %t %v", admitted, created, err)
		}
		settled, err := ledger.RecordOutcome(ctx, Outcome{
			Request: req, ReceiptID: admitted.ID, Status: Succeeded, Evidence: "review-" + key.PublisherID + "-" + invocation,
		})
		if err != nil {
			t.Fatal(err)
		}
		return settled
	}
	old := settle(feature.Workspace, "old", "p1", holding.Suite)
	foreignPublisher := settle(feature.Workspace, "beta", "p1", beta.Suite)
	foreignWorkspace := settle(otherFeature.Workspace, "old", "p1", otherHolding.Suite)
	newFeature, newHolding := feature, holding
	newFeature.Authorization, newFeature.PriceRevision, newFeature.Currency, newFeature.Minor = "feature-new", "features-f2", "EUR", 29
	newHolding.Authorization = "holding-new"
	newHolding.Price = Price{Revision: "p2", Currency: "HKD", HoldingMinor: 99, CallMinor: 15}
	writeTerms(newFeature, newHolding)
	newCall := settle(feature.Workspace, "new", "p2", holding.Suite)

	adjust := AdjustmentPlan{
		Workspace: old.Request.Workspace, InvocationID: old.Request.InvocationID, ReceiptID: old.ID,
		CommandID: "adjust-old", PriceRevision: old.Price.Revision, Currency: old.Price.Currency, DeltaMinor: -2,
		Evidence: "dispute-proved", Reason: "更正原调用",
	}
	if _, err := ledger.ApplyAdjustment(ctx, adjust, "reviewer"); err != nil {
		t.Fatal(err)
	}
	wants := func(f FeatureGrant, h Holding, kind string, amount int64) []CallBasis {
		return []CallBasis{
			{Kind: featureGranted, Feature: f.Feature, PriceRevision: f.PriceRevision, Currency: f.Currency, Minor: f.Minor},
			{Kind: kind, Feature: f.Feature, PriceRevision: h.Price.Revision, Currency: h.Price.Currency, Minor: amount},
		}
	}
	for _, tc := range []struct {
		name           string
		receipt        Receipt
		net            int64
		lines, version int
		basis          []CallBasis
	}{
		{"old corrected terms", old, 3, 3, 1, wants(feature, holding, holdingGranted, 37)},
		{"updated holding is an event without another fee", newCall, 15, 2, 0, wants(newFeature, newHolding, holdingUpdated, 0)},
		{"same suite another publisher", foreignPublisher, 150, 2, 0, wants(feature, beta, holdingGranted, 710)},
		{"same invocation another workspace", foreignWorkspace, 5, 2, 0, wants(otherFeature, otherHolding, holdingGranted, 44)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := tc.receipt
			got, err := ledger.CallDetail(ctx, r.Request.Workspace, r.Request.InvocationID)
			if err != nil || len(got.Basis) != 2 {
				t.Fatalf("read basis = %+v %v", got.Basis, err)
			}
			replay, err := ledger.CallDetail(ctx, r.Request.Workspace, r.Request.InvocationID)
			if err != nil || !reflect.DeepEqual(replay, got) {
				t.Fatalf("repeat read differs = %+v %v", replay.Basis, err)
			}
			if got.Original != r || got.NetMinor != tc.net || got.OriginalMinor != r.Price.CallMinor ||
				len(got.Lines) != tc.lines || got.Revision != uint64(tc.version) {
				t.Fatalf("grant basis changed original call or correction: %+v", got)
			}
			for i, item := range got.Basis {
				if item.At.IsZero() || item.At.After(got.Lines[0].At) {
					t.Fatalf("event is not at or before the reservation: %v", item.At)
				}
				item.At = time.Time{}
				if item != tc.basis[i] {
					t.Fatalf("basis[%d] = %+v, want %+v", i, item, tc.basis[i])
				}
			}
		})
	}
	if _, err := ledger.CallDetail(ctx, "another-shop", "old"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown workspace returned %v", err)
	}
	if p, err := ledger.Preview(ctx, feature.Workspace); err != nil || p.Successful != 3 || len(p.Calls) != 3 {
		t.Fatalf("basis reads should not add charges or calls: %+v %v", p, err)
	}
}

func TestCallBasisOmitsUnsupportedHistoryWithoutBlockingAdjustments(t *testing.T) {
	const revokeBeforeReservation = `UPDATE suite_billing_history
		SET workspace = 'space-a', kind = 'feature_revoked', subject = 'feature-at-call', reference = 'revocation',
		payload = json_object('kind', 'feature_revoked', 'subject', 'feature-at-call',
			'reference', 'revocation', 'at', json_extract(payload, '$.at'), 'feature', %s)
		WHERE workspace = 'space-b' AND kind = 'feature_granted' AND reference = 'foreign-feature'`
	for _, variant := range []struct {
		name  string
		edit  func(*Receipt)
		query string
		want  []string
	}{
		{name: "old receipt has no feature", edit: func(r *Receipt) { r.Feature = "" }},
		{name: "old receipt lacks feature authorization", edit: func(r *Receipt) { r.FeatureGrant = "" }, want: []string{holdingUpdated}},
		{name: "old receipt lacks holding authorization", edit: func(r *Receipt) { r.HoldingGrant = "" }, want: []string{featureGranted}},
		{name: "missing feature history", query: "DELETE FROM suite_billing_history WHERE kind = 'feature_granted' AND reference = 'feature-at-call'", want: []string{holdingUpdated}},
		{name: "missing holding history", query: "DELETE FROM suite_billing_history WHERE kind = 'holding_updated' AND reference = 'holding-at-call'", want: []string{featureGranted}},
		{name: "missing start of updated holding period", query: "DELETE FROM suite_billing_history WHERE workspace = 'space-a' AND publisher = 'alpha' AND kind = 'holding_granted'", want: []string{featureGranted}},
		{name: "duplicate historical holding reference", query: `INSERT INTO suite_billing_history(id, workspace, kind, publisher, suite, subject, reference, payload)
			SELECT 0, workspace, kind, publisher, suite, subject, reference, payload FROM suite_billing_history WHERE kind = 'holding_updated' AND reference = 'holding-at-call'`, want: []string{featureGranted}},
		{name: "malformed optional history", query: "UPDATE suite_billing_history SET payload = '{' WHERE kind = 'feature_granted' AND reference = 'feature-at-call'", want: []string{holdingUpdated}},
		{name: "forged payload reference", query: "UPDATE suite_billing_history SET payload = json_set(payload, '$.reference', 'forged') WHERE kind = 'feature_granted' AND reference = 'feature-at-call'", want: []string{holdingUpdated}},
		{name: "feature event has impossible future time", query: "UPDATE suite_billing_history SET payload = json_set(payload, '$.at', '9999-01-01T00:00:00Z') WHERE kind = 'feature_granted' AND reference = 'feature-at-call'", want: []string{holdingUpdated}},
		{name: "same feature revoked before reservation", query: fmt.Sprintf(revokeBeforeReservation, "'third-party'"), want: []string{holdingUpdated}},
		{name: "legacy revocation omits feature eligibility", query: fmt.Sprintf(revokeBeforeReservation, "''"), want: []string{holdingUpdated}},
		{name: "unrelated feature revocation reuses authorization", query: fmt.Sprintf(revokeBeforeReservation, "'different-feature'"), want: []string{featureGranted, holdingUpdated}},
		{name: "holding event currency mismatch", query: "UPDATE suite_billing_history SET payload = json_set(payload, '$.currency', 'USD') WHERE kind = 'holding_updated' AND reference = 'holding-at-call'", want: []string{featureGranted}},
		{name: "holding update must not claim amount charged", query: "UPDATE suite_billing_history SET payload = json_set(payload, '$.minor', 999) WHERE kind = 'holding_updated' AND reference = 'holding-at-call'", want: []string{featureGranted}},
		{name: "older valid feature authorization is not the original", edit: func(r *Receipt) { r.FeatureGrant = "signed-feature" }, want: []string{holdingUpdated}},
		{name: "older valid holding authorization is not the original", edit: func(r *Receipt) { r.HoldingGrant = "signed-holding" }, want: []string{featureGranted}},
		{name: "later valid authorization is not the original", edit: func(r *Receipt) { r.FeatureGrant, r.HoldingGrant = "feature-later", "holding-later" }},
		{name: "references from another publisher", edit: func(r *Receipt) { r.HoldingGrant = "other-holder" }, want: []string{featureGranted}},
		{name: "references from another workspace", edit: func(r *Receipt) { r.FeatureGrant, r.HoldingGrant = "foreign-feature", "foreign-holder" }},
	} {
		t.Run(variant.name, func(t *testing.T) {
			ctx := t.Context()
			ledger := openTestStore(t, filepath.Join(t.TempDir(), "suite.db"))
			holding := configureTestHolding(t, ledger, "space-a", testKey, 6)
			feature := FeatureGrant{
				Workspace: holding.Workspace, Feature: holding.Feature, Authorization: "feature-at-call",
				PriceRevision: "f2", Currency: "USD", Minor: 61,
			}
			other := holding
			other.Suite.PublisherID, other.Authorization = "beta", "other-holder"
			foreignFeature, foreign := feature, holding
			foreignFeature.Workspace, foreign.Workspace = "space-b", "space-b"
			foreignFeature.Authorization, foreign.Authorization = "foreign-feature", "foreign-holder"
			holding.Authorization = "holding-at-call"
			for _, g := range []FeatureGrant{feature, foreignFeature} {
				if err := ledger.ConfigureFeature(ctx, g); err != nil {
					t.Fatal(err)
				}
			}
			for _, h := range []Holding{holding, other, foreign} {
				if err := ledger.ConfigureHolding(ctx, h); err != nil {
					t.Fatal(err)
				}
			}
			req := testRequest(holding.Workspace, "original", "team-a", holding.Suite)
			receipt, _, err := ledger.Admit(ctx, req)
			if err != nil {
				t.Fatal(err)
			}
			receipt, err = ledger.RecordOutcome(ctx, Outcome{Request: req, ReceiptID: receipt.ID, Status: Succeeded, Evidence: "delivery"})
			if err != nil {
				t.Fatal(err)
			}
			feature.Authorization, feature.PriceRevision = "feature-later", "f3"
			holding.Authorization = "holding-later"
			if err := ledger.ConfigureFeature(ctx, feature); err != nil {
				t.Fatal(err)
			}
			if err := ledger.ConfigureHolding(ctx, holding); err != nil {
				t.Fatal(err)
			}
			// Only synthetic data: represent legacy omission, accidental damage,
			// or a stored reference that does not agree with the admitted scope.
			if variant.edit != nil {
				variant.edit(&receipt)
				if _, err := ledger.db.ExecContext(ctx, `UPDATE suite_billing_calls SET payload = ? WHERE workspace = ? AND invocation_id = ?`,
					encode(receipt), req.Workspace, req.InvocationID); err != nil {
					t.Fatal(err)
				}
			}
			if variant.query != "" {
				if _, err := ledger.db.ExecContext(ctx, variant.query); err != nil {
					t.Fatal(err)
				}
			}
			detail, err := ledger.CallDetail(ctx, req.Workspace, req.InvocationID)
			if err != nil || detail.Original != receipt || detail.NetMinor != 5 || len(detail.Basis) != len(variant.want) {
				t.Fatalf("wrong optional basis = %+v want kinds=%v err=%v", detail, variant.want, err)
			}
			for i, kind := range variant.want {
				if detail.Basis[i].Kind != kind {
					t.Fatalf("wrong surviving basis: %+v", detail.Basis)
				}
			}
			plan := AdjustmentPlan{Workspace: req.Workspace, InvocationID: req.InvocationID, ReceiptID: receipt.ID,
				CommandID: "correct-original", PriceRevision: "p1", Currency: "TWD", DeltaMinor: -1, Evidence: "checked", Reason: "原单更正"}
			if _, err := ledger.ApplyAdjustment(ctx, plan, "operator"); err != nil {
				t.Fatalf("missing optional basis changed correction contract: %v", err)
			}
			adjusted, err := ledger.CallDetail(ctx, req.Workspace, req.InvocationID)
			if err != nil || adjusted.NetMinor != 4 || adjusted.OriginalMinor != 5 || adjusted.Original != receipt ||
				!reflect.DeepEqual(adjusted.Basis, detail.Basis) || adjusted.Revision != 1 {
				t.Fatalf("wrong adjusted call: %+v %v", adjusted, err)
			}
		})
	}
}
