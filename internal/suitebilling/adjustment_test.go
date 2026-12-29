package suitebilling

import (
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
)

func TestAdjustmentPreservesHistoricalPriceReceiptAndUsage(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "suite.db")
	ledger := openTestStore(t, path)
	holding := configureTestHolding(t, ledger, "space-a", testKey, 2)
	request := testRequest(holding.Workspace, "business-1", "team-a", testKey)
	original, _, err := ledger.Admit(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	plan := AdjustmentPlan{Workspace: holding.Workspace, InvocationID: request.InvocationID,
		ReceiptID: original.ID, CommandID: "fix-1", PriceRevision: "p1", Currency: "TWD",
		DeltaMinor: -2, Evidence: "dispute-1", Reason: "已复核的重复项目"}
	if _, err := ledger.PreviewAdjustment(ctx, plan, "operator-a"); !errors.Is(err, ErrConflict) {
		t.Fatalf("unsettled call = %v", err)
	}
	original, err = ledger.RecordOutcome(ctx, Outcome{Request: request, ReceiptID: original.ID, Status: Succeeded, Evidence: "verifier-1"})
	if err != nil {
		t.Fatal(err)
	}
	holding.Price.Revision, holding.Price.CallMinor, holding.Authorization = "p2", 100, "new-holding"
	if err := ledger.ConfigureHolding(ctx, holding); err != nil {
		t.Fatal(err)
	}
	draft, err := ledger.PreviewAdjustment(ctx, plan, "operator-a")
	if err != nil || draft.BeforeMinor != 5 || draft.AfterMinor != 3 || draft.Revision != 1 {
		t.Fatalf("historical preview = %+v, %v", draft, err)
	}
	before, err := ledger.CallDetail(ctx, plan.Workspace, plan.InvocationID)
	if err != nil || before.Revision != 0 || before.NetMinor != 5 {
		t.Fatalf("preview changed ledger = %+v, %v", before, err)
	}
	for _, tc := range []struct {
		name string
		edit func(*AdjustmentPlan)
		err  error
	}{
		{"other space", func(p *AdjustmentPlan) { p.Workspace = "space-b" }, ErrNotFound},
		{"other receipt", func(p *AdjustmentPlan) { p.ReceiptID = "unknown-receipt" }, ErrConflict},
		{"wrong currency", func(p *AdjustmentPlan) { p.Currency = "USD" }, ErrConflict},
		{"current price", func(p *AdjustmentPlan) { p.PriceRevision = "p2" }, ErrConflict},
		{"above original", func(p *AdjustmentPlan) { p.DeltaMinor = 1 }, ErrInvalid},
		{"oversized credit", func(p *AdjustmentPlan) { p.DeltaMinor = -6 }, ErrInvalid},
		{"reuse acceptance", func(p *AdjustmentPlan) { p.Evidence = "verifier-1" }, ErrConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := plan
			tc.edit(&bad)
			if _, err := ledger.ApplyAdjustment(ctx, bad, "operator-a"); !errors.Is(err, tc.err) {
				t.Fatalf("apply bad plan = %v, want %v", err, tc.err)
			}
		})
	}
	other := openTestStore(t, path)
	competitor := plan
	competitor.CommandID, competitor.Evidence = "fix-2", "dispute-2"
	type result struct {
		plan AdjustmentPlan
		out  Adjustment
		err  error
	}
	done := make(chan result, 2)
	for i, p := range []AdjustmentPlan{plan, competitor} {
		store := []*Store{ledger, other}[i]
		go func() {
			out, err := store.ApplyAdjustment(ctx, p, "operator-a")
			done <- result{p, out, err}
		}()
	}
	var winner result
	accepted := 0
	for range 2 {
		r := <-done
		switch {
		case r.err == nil:
			winner = r
			accepted++
		case !errors.Is(r.err, ErrConflict):
			t.Fatalf("concurrent correction = %v", r.err)
		}
	}
	if accepted != 1 {
		t.Fatalf("concurrent approvals accepted = %d", accepted)
	}
	restore := winner.plan
	restore.CommandID, restore.Evidence, restore.ExpectedRevision, restore.DeltaMinor = "restore-1", "dispute-closed", 1, 1
	if adjusted, err := ledger.ApplyAdjustment(ctx, restore, "operator-a"); err != nil || adjusted.AfterMinor != 4 {
		t.Fatalf("restoration = %+v %v", adjusted, err)
	}
	if replay, err := other.ApplyAdjustment(ctx, winner.plan, "operator-a"); err != nil || replay != winner.out {
		t.Fatalf("original command replay = %+v %v", replay, err)
	}
	winner.plan.Reason = "已更改"
	if _, err := other.ApplyAdjustment(ctx, winner.plan, "operator-a"); !errors.Is(err, ErrConflict) {
		t.Fatalf("conflicting replay = %v", err)
	}
	if err := ledger.Close(); err != nil {
		t.Fatal(err)
	}
	if err := other.Close(); err != nil {
		t.Fatal(err)
	}
	reopened := openTestStore(t, path)
	final, err := reopened.CallDetail(ctx, plan.Workspace, plan.InvocationID)
	if err != nil || final.Original != original || final.Revision != 2 || final.NetMinor != 4 ||
		final.OriginalMinor != 5 || len(final.Lines) != 4 {
		t.Fatalf("reopened ledger = %+v %v", final, err)
	}
	preview, err := reopened.Preview(ctx, plan.Workspace)
	if err != nil || preview.Successful != 1 || len(preview.Calls) != 1 {
		t.Fatalf("corrected preview = %+v %v", preview, err)
	}
	var charge int64
	for _, line := range preview.Lines {
		if line.Subject == plan.InvocationID {
			charge += line.Minor
		}
	}
	if charge != final.NetMinor {
		t.Fatalf("preview total = %d, call net = %d", charge, final.NetMinor)
	}
}

func TestAdjustmentRejectsCrossCallEvidenceAndMalformedHistory(t *testing.T) {
	ctx := t.Context()
	ledger := openTestStore(t, filepath.Join(t.TempDir(), "suite.db"))
	holding := configureTestHolding(t, ledger, "space-a", testKey, 2)
	var plans []AdjustmentPlan
	for _, invocation := range []string{"first", "second"} {
		request := testRequest(holding.Workspace, invocation, "team-a", testKey)
		receipt, _, err := ledger.Admit(ctx, request)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ledger.RecordOutcome(ctx, Outcome{
			Request: request, ReceiptID: receipt.ID, Status: Succeeded, Evidence: "proof-" + invocation,
		}); err != nil {
			t.Fatal(err)
		}
		plans = append(plans, AdjustmentPlan{
			Workspace: request.Workspace, InvocationID: invocation, ReceiptID: receipt.ID, CommandID: "fix-" + invocation,
			PriceRevision: receipt.Price.Revision, Currency: receipt.Price.Currency, DeltaMinor: -2,
			Evidence: "reused-dispute", Reason: "核对更正",
		})
	}
	if _, err := ledger.ApplyAdjustment(ctx, plans[0], "operator-a"); err != nil {
		t.Fatal(err)
	}
	if _, err := ledger.ApplyAdjustment(ctx, plans[1], "operator-a"); !errors.Is(err, ErrConflict) {
		t.Fatalf("cross-call evidence reuse = %v", err)
	}
	if _, err := ledger.ApplyAdjustment(ctx, plans[0], "operator-b"); !errors.Is(err, ErrConflict) {
		t.Fatalf("actor mismatch replay = %v", err)
	}
	if err := ledger.transaction(ctx, func(tx *sql.Tx) error {
		return appendLine(ctx, tx, holding.Workspace, Line{
			Kind: callAdjustmentKind, Suite: holding.Suite, Subject: plans[1].InvocationID, Reference: "malformed",
			PriceRevision: holding.Price.Revision, Currency: holding.Price.Currency, Minor: -4,
		})
	}); err != nil {
		t.Fatal(err)
	}
	plans[1].Evidence = "fresh-correction"
	if _, err := ledger.ApplyAdjustment(ctx, plans[1], "operator-a"); !errors.Is(err, ErrConflict) {
		t.Fatalf("corrupt line must prevent a second correction: %v", err)
	}
	if _, err := ledger.CallDetail(ctx, holding.Workspace, plans[1].InvocationID); !errors.Is(err, ErrConflict) {
		t.Fatalf("corrupt line must fail the call preview: %v", err)
	}
	if _, err := ledger.Preview(ctx, holding.Workspace); !errors.Is(err, ErrConflict) {
		t.Fatalf("corrupt line must fail the ledger preview: %v", err)
	}
}

func TestAdjustmentRequiresOriginalReservationHistory(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t, filepath.Join(t.TempDir(), "billing.db"))
	h := configureTestHolding(t, s, "workspace", testKey, 1)
	req := testRequest(h.Workspace, "original-call", "team", h.Suite)
	receipt, _, err := s.Admit(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.RecordOutcome(ctx, Outcome{Request: req, ReceiptID: receipt.ID, Status: Succeeded, Evidence: "audit"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM suite_billing_history WHERE workspace = ? AND kind = 'reserved'`, h.Workspace); err != nil {
		t.Fatal(err)
	}
	plan := AdjustmentPlan{Workspace: h.Workspace, InvocationID: req.InvocationID, ReceiptID: receipt.ID,
		CommandID: "refund-one", PriceRevision: receipt.Price.Revision, Currency: receipt.Price.Currency,
		DeltaMinor: -1, Evidence: "independent-proof", Reason: "复核"}
	if _, err := s.PreviewAdjustment(ctx, plan, "operator"); !errors.Is(err, ErrConflict) {
		t.Fatalf("adjustment preview accepted a call without its reservation: %v", err)
	}
	if _, err := s.ApplyAdjustment(ctx, plan, "operator"); !errors.Is(err, ErrConflict) {
		t.Fatalf("adjustment accepted a call without its reservation: %v", err)
	}
}
