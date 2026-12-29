package suitebilling

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"teda/internal/resource"
)

var testKey = resource.SuiteKey{PublisherID: "alpha", SuiteID: "apparel"}

func openTestStore(t *testing.T, path string) *Store {
	t.Helper()
	store, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func configureTestHolding(t *testing.T, s *Store, workspace string, key resource.SuiteKey, limit int64) Holding {
	t.Helper()
	g := FeatureGrant{Workspace: workspace, Feature: "third-party", Authorization: "signed-feature", PriceRevision: "f1", Currency: "TWD", Minor: 2}
	h := Holding{Workspace: workspace, Suite: key, Feature: g.Feature, Authorization: "signed-holding", CallLimit: limit,
		Price: Price{Revision: "p1", Currency: "TWD", HoldingMinor: 3, CallMinor: 5}}
	if err := s.ConfigureFeature(t.Context(), g); err != nil {
		t.Fatal(err)
	}
	if err := s.ConfigureHolding(t.Context(), h); err != nil {
		t.Fatal(err)
	}
	return h
}

func testRequest(workspace, invocation, team string, key resource.SuiteKey) Request {
	return Request{Workspace: workspace, InvocationID: invocation,
		Target:        resource.SuiteVersionRef{SuiteKey: key, Revision: 1, Entry: "recommend"},
		Authorization: "scope:" + team, PriceRevision: "p1", InputDigest: Digest([]byte(team))}
}

func TestLocalPreviewAfterReconciliation(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "suite.db")
	s := openTestStore(t, path)
	h := configureTestHolding(t, s, "single-workspace", testKey, 3)
	beta := resource.SuiteKey{PublisherID: "beta", SuiteID: testKey.SuiteID}
	configureTestHolding(t, s, "another-workspace", beta, 1)
	req := testRequest(h.Workspace, "business-1", "team-a/store-a", testKey)
	first, created, err := s.Admit(ctx, req)
	if err != nil || !created {
		t.Fatalf("first admission = %+v %v %v", first, created, err)
	}
	if second, created, err := s.Admit(ctx, req); err != nil || created || second != first {
		t.Fatalf("replayed admission = %+v %v %v", second, created, err)
	}
	otherTeam := testRequest(h.Workspace, req.InvocationID, "team-b/store-b", testKey)
	if _, _, err := s.Admit(ctx, otherTeam); !errors.Is(err, ErrConflict) {
		t.Fatalf("different team with same invocation = %v", err)
	}
	otherTeam.InvocationID = "business-2"
	second, created, err := s.Admit(ctx, otherTeam)
	if err != nil || !created {
		t.Fatalf("second team admission = %+v %v %v", second, created, err)
	}
	forged := Outcome{Request: req, ReceiptID: second.ID, Status: Succeeded, Evidence: "independent-report"}
	if _, err := s.RecordOutcome(ctx, forged); !errors.Is(err, ErrConflict) {
		t.Fatalf("foreign receipt = %v", err)
	}
	result := Outcome{Request: req, ReceiptID: first.ID, Status: Unknown, Evidence: "lost-reply"}
	if _, err := s.RecordOutcome(ctx, result); err != nil {
		t.Fatal(err)
	}
	terms := h
	terms.Authorization = "upgrade-consent"
	terms.Price.Revision, terms.Price.CallMinor = "p2", 99
	if err := s.ConfigureHolding(ctx, terms); err != nil {
		t.Fatal(err)
	}
	if err := s.RevokeHolding(ctx, h.Workspace, testKey, terms.Authorization, "subscription-ended"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Admit(ctx, testRequest(h.Workspace, "new-call", "team-a/store-a", testKey)); !errors.Is(err, ErrDenied) {
		t.Fatalf("admission after revoke = %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openTestStore(t, path)
	result.Evidence, result.Status = "independent-report", Succeeded
	for range 2 {
		rc, err := s.RecordOutcome(ctx, result)
		if err != nil || rc.Price.CallMinor != 5 {
			t.Fatalf("reconciliation = %+v %v", rc, err)
		}
	}
	if _, err := s.RecordOutcome(ctx, Outcome{Request: otherTeam, ReceiptID: second.ID, Status: Failed, Evidence: "no-effect"}); err != nil {
		t.Fatal(err)
	}
	view, err := s.Preview(ctx, h.Workspace)
	if err != nil || !view.LocalPreview || view.ActiveFeatures != 1 || view.HeldSuites != 0 || view.Successful != 1 || view.Reserved != 0 || view.Unknown != 0 {
		t.Fatalf("final preview = %+v %v", view, err)
	}
	var total int64
	for _, line := range view.Lines {
		total += line.Minor
	}
	if total != 10 {
		t.Fatalf("expected one feature, one holding and one successful call at their original prices: %+v", view.Lines)
	}
	other := testRequest("another-workspace", req.InvocationID, "team-a/store-a", beta)
	if _, created, err := s.Admit(ctx, other); err != nil || !created {
		t.Fatalf("workspace isolation = %v %v", created, err)
	}
}

func TestLastSeatAcrossProcesses(t *testing.T) {
	if path := os.Getenv("TEDA_SUITE_TEST_DB"); path != "" {
		s := openTestStore(t, path)
		r := testRequest("workspace", os.Getenv("TEDA_SUITE_TEST_INV"), "team", testKey)
		_, created, err := s.Admit(t.Context(), r)
		switch {
		case created && err == nil:
			t.Log("reserved-last-seat")
		case errors.Is(err, ErrQuota):
			t.Log("quota-denied")
		default:
			t.Fatalf("admit = %v %v", created, err)
		}
		return
	}
	path := filepath.Join(t.TempDir(), "suite.db")
	s := openTestStore(t, path)
	configureTestHolding(t, s, "workspace", testKey, 1)
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	type processResult struct {
		out string
		err error
	}
	const workers = 8
	results := make(chan processResult, workers)
	for i := range workers {
		go func() {
			cmd := exec.CommandContext(t.Context(), binary, "-test.run=^TestLastSeatAcrossProcesses$", "-test.v")
			cmd.Env = append(os.Environ(), "TEDA_SUITE_TEST_DB="+path, "TEDA_SUITE_TEST_INV=inv-"+strconv.Itoa(i))
			out, err := cmd.CombinedOutput()
			results <- processResult{string(out), err}
		}()
	}
	var won, denied int
	for range workers {
		r := <-results
		if r.err != nil {
			t.Fatalf("subprocess = %v %s", r.err, r.out)
		}
		won += strings.Count(r.out, "reserved-last-seat")
		denied += strings.Count(r.out, "quota-denied")
	}
	if won != 1 || denied != workers-1 {
		t.Fatalf("reserved %d times, denied %d times", won, denied)
	}
	preview, err := s.Preview(t.Context(), "workspace")
	if err != nil || preview.Reserved != 1 {
		t.Fatalf("preview = %+v %v", preview, err)
	}
	call := preview.Calls[0]
	out := Outcome{Request: call.Request, ReceiptID: call.ID, Status: Unknown, Evidence: "response-lost"}
	if _, err := s.RecordOutcome(t.Context(), out); err != nil {
		t.Fatal(err)
	}
	r := testRequest("workspace", "inv-after", "team", testKey)
	if _, _, err := s.Admit(t.Context(), r); !errors.Is(err, ErrQuota) {
		t.Fatalf("unknown should hold quota, got %v", err)
	}
	out.Status, out.Evidence = Failed, "confirmed-no-delivery"
	if _, err := s.RecordOutcome(t.Context(), out); err != nil {
		t.Fatal(err)
	}
	if _, created, err := s.Admit(t.Context(), r); err != nil || !created {
		t.Fatalf("released quota = %v %v", created, err)
	}
	if _, err := s.RecordOutcome(context.Background(), out); err != nil {
		t.Fatalf("repeat outcome = %v", err)
	}
}

func TestContinuationStaysRevokedAcrossAuthorizationChanges(t *testing.T) {
	for _, revoked := range []string{"holding", "feature"} {
		t.Run(revoked, func(t *testing.T) {
			ctx := t.Context()
			s := openTestStore(t, filepath.Join(t.TempDir(), "ledger.db"))
			h := configureTestHolding(t, s, "workspace", testKey, 2)
			original := testRequest(h.Workspace, "inv-old", "team/store", testKey)
			if _, created, err := s.Admit(ctx, original); err != nil || !created {
				t.Fatalf("original admission = %v %v", created, err)
			}
			h.Authorization, h.Price.Revision, h.Price.CallMinor = "holding-v2", "p2", 9
			if err := s.ConfigureHolding(ctx, h); err != nil {
				t.Fatal(err)
			}
			f := FeatureGrant{Workspace: h.Workspace, Feature: h.Feature, Authorization: "feature-v2", PriceRevision: "f2", Currency: "TWD"}
			if err := s.ConfigureFeature(ctx, f); err != nil {
				t.Fatal(err)
			}
			if err := s.CheckContinuation(ctx, original); err != nil {
				t.Fatalf("price change interrupted a valid call: %v", err)
			}

			switch revoked {
			case "holding":
				if err := s.RevokeHolding(ctx, h.Workspace, h.Suite, h.Authorization, "release-v2"); err != nil {
					t.Fatal(err)
				}
				h.Authorization = "holding-v3"
				if err := s.ConfigureHolding(ctx, h); err != nil {
					t.Fatal(err)
				}
			case "feature":
				if err := s.RevokeFeature(ctx, f.Workspace, f.Feature, f.Authorization, "release-feature-v2"); err != nil {
					t.Fatal(err)
				}
				f.Authorization = "feature-v3"
				if err := s.ConfigureFeature(ctx, f); err != nil {
					t.Fatal(err)
				}
			}

			if err := s.CheckContinuation(ctx, original); !errors.Is(err, ErrDenied) {
				t.Fatalf("restored %s allowed revoked invocation to continue: %v", revoked, err)
			}

			current := original
			current.InvocationID, current.PriceRevision = "inv-new", "p2"
			r, created, err := s.Admit(ctx, current)
			if err != nil || !created || r.Price.CallMinor != 9 {
				t.Fatalf("new call did not pick up current authorization: %+v %v %v", r, created, err)
			}
			if err := s.CheckContinuation(ctx, current); err != nil {
				t.Fatalf("new call should continue under renewed %s: %v", revoked, err)
			}
		})
	}
}

func TestCallLimitUsesContinuousHoldingPeriod(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t, filepath.Join(t.TempDir(), "billing.db"))
	h := configureTestHolding(t, s, "workspace", testKey, 3)
	var old []Receipt
	for _, inv := range []string{"succeeded-old", "unknown-old", "reserved-old"} {
		r, created, err := s.Admit(ctx, testRequest(h.Workspace, inv, "team/store", h.Suite))
		if err != nil || !created {
			t.Fatalf("first holding admission = %+v %v %v", r, created, err)
		}
		old = append(old, r)
	}
	for i, status := range []Status{Succeeded, Unknown} {
		if _, err := s.RecordOutcome(ctx, Outcome{Request: old[i].Request, ReceiptID: old[i].ID, Status: status, Evidence: old[i].Request.InvocationID}); err != nil {
			t.Fatal(err)
		}
	}

	h.Authorization, h.Price.Revision, h.Price.CallMinor = "new-priced-agreement", "p2", 15
	if err := s.ConfigureHolding(ctx, h); err != nil {
		t.Fatal(err)
	}
	fresh := testRequest(h.Workspace, "new-call-1", "team/store", h.Suite)
	fresh.PriceRevision = h.Price.Revision
	_, _, err := s.Admit(ctx, fresh)
	var quota *QuotaError
	if !errors.Is(err, ErrQuota) || !errors.As(err, &quota) ||
		quota.Limit != 3 || quota.Successful != 1 || quota.Reserved != 1 || quota.Unknown != 1 {
		t.Fatalf("price update must retain all three occupied calls and explain each category: %+v %v", quota, err)
	}
	view, err := s.Preview(ctx, h.Workspace)
	if err != nil || view.Successful != 1 || view.Reserved != 1 || view.Unknown != 1 {
		t.Fatalf("preview must distinguish successful, reserved and unknown: %+v %v", view, err)
	}

	if err := s.RevokeHolding(ctx, h.Workspace, h.Suite, h.Authorization, "release-original"); err != nil {
		t.Fatal(err)
	}
	h.Authorization = "next-holding"
	if err := s.ConfigureHolding(ctx, h); err != nil {
		t.Fatal(err)
	}
	for _, inv := range []string{"new-call-1", "new-call-2", "new-call-3"} {
		fresh.InvocationID = inv
		if _, created, err := s.Admit(ctx, fresh); err != nil || !created {
			t.Fatalf("new holding should have a full quota at the same price: %s %v %v", inv, created, err)
		}
	}
	if _, err := s.RecordOutcome(ctx, Outcome{Request: old[1].Request, ReceiptID: old[1].ID, Status: Succeeded, Evidence: "reconciled-old-success"}); err != nil {
		t.Fatal(err)
	}
	fresh.InvocationID = "new-call-4"
	if _, _, err := s.Admit(ctx, fresh); !errors.As(err, &quota) ||
		quota.Successful != 0 || quota.Reserved != 3 || quota.Unknown != 0 {
		t.Fatalf("old-period reconciliation must not occupy new-period quota: %+v %v", quota, err)
	}
}

func TestExpiredEntitlementDoesNotReviveAcceptedCall(t *testing.T) {
	for _, expires := range []string{"holding", "feature"} {
		t.Run(expires, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "billing.db")
			s := openTestStore(t, path)
			h := configureTestHolding(t, s, "workspace", testKey, 3)
			f := FeatureGrant{Workspace: h.Workspace, Feature: h.Feature, Authorization: "feature-expiring", PriceRevision: "f1", Currency: "TWD"}
			deadline := time.Now().Add(time.Second)
			h.Authorization = "holding-expiring"
			if expires == "holding" {
				h.ExpiresAt = deadline
			} else {
				f.ExpiresAt = deadline
			}
			if err := s.ConfigureFeature(ctx, f); err != nil {
				t.Fatal(err)
			}
			if err := s.ConfigureHolding(ctx, h); err != nil {
				t.Fatal(err)
			}
			original := testRequest(h.Workspace, "original", "team", h.Suite)
			receipt, created, err := s.Admit(ctx, original)
			if err != nil || !created {
				t.Fatalf("original admission = %+v %v %v", receipt, created, err)
			}
			if err := s.CheckContinuation(ctx, original); err != nil {
				t.Fatal(err)
			}
			time.Sleep(time.Until(deadline))
			if err := s.CheckContinuation(ctx, original); !errors.Is(err, ErrDenied) {
				t.Fatalf("expired continuation = %v", err)
			}
			s = openTestStore(t, path)
			if expires == "holding" {
				h.Authorization, h.ExpiresAt = "holding-renewed", time.Time{}
				if err := s.ConfigureHolding(ctx, h); err != nil {
					t.Fatal(err)
				}
			} else {
				f.Authorization, f.ExpiresAt = "feature-renewed", time.Time{}
				if err := s.ConfigureFeature(ctx, f); err != nil {
					t.Fatal(err)
				}
			}
			if err := s.CheckContinuation(ctx, original); !errors.Is(err, ErrDenied) {
				t.Fatalf("renewed entitlement revived old continuation: %v", err)
			}
			if _, err := s.RecordOutcome(ctx, Outcome{Request: original, ReceiptID: receipt.ID, Status: Succeeded, Evidence: "original-audited"}); err != nil {
				t.Fatal(err)
			}
			if err := s.CheckVerifiedResult(ctx, original); !errors.Is(err, ErrDenied) {
				t.Fatalf("renewed entitlement revived old result: %v", err)
			}
			fresh := original
			fresh.InvocationID = "new-call"
			if _, created, err := s.Admit(ctx, fresh); err != nil || !created {
				t.Fatalf("renewed entitlement cannot admit a new call: %v %v", created, err)
			}
		})
	}
}

func TestFeatureRevocationReplayIsScopedToOriginalFeature(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t, filepath.Join(t.TempDir(), "billing.db"))
	grant := FeatureGrant{Workspace: "workspace", Feature: "a", Authorization: "shared-plan", PriceRevision: "f1", Currency: "TWD"}
	if err := s.ConfigureFeature(ctx, grant); err != nil {
		t.Fatal(err)
	}
	if err := s.RevokeFeature(ctx, grant.Workspace, grant.Feature, grant.Authorization, "confirmed"); err != nil {
		t.Fatal(err)
	}
	if err := s.RevokeFeature(ctx, grant.Workspace, grant.Feature, grant.Authorization, "confirmed"); err != nil {
		t.Fatalf("original revocation should replay: %v", err)
	}
	if err := s.RevokeFeature(ctx, grant.Workspace, "b", grant.Authorization, "confirmed"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("revocation replay matched another feature: %v", err)
	}
}

func TestLegacyFeatureChangeWithoutContinuityProofCannotResumeCall(t *testing.T) {
	ctx := t.Context()
	s := openTestStore(t, filepath.Join(t.TempDir(), "billing.db"))
	h := configureTestHolding(t, s, "workspace", testKey, 2)
	req := testRequest(h.Workspace, "legacy-call", "team", h.Suite)
	if _, created, err := s.Admit(ctx, req); err != nil || !created {
		t.Fatalf("original admission = %v %v", created, err)
	}
	newGrant := FeatureGrant{Workspace: h.Workspace, Feature: h.Feature, Authorization: "new-terms", PriceRevision: "f2", Currency: "CNY"}
	if err := s.ConfigureFeature(ctx, newGrant); err != nil {
		t.Fatal(err)
	}
	if err := s.CheckContinuation(ctx, req); err != nil {
		t.Fatalf("a confirmed continuous grant must preserve continuation: %v", err)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE suite_billing_history
		SET payload = json_remove(payload, '$.authorization_continued')
		WHERE workspace = ? AND kind = 'feature_granted' AND reference = ?`, h.Workspace, newGrant.Authorization); err != nil {
		t.Fatal(err)
	}
	if err := s.CheckContinuation(ctx, req); !errors.Is(err, ErrDenied) {
		t.Fatalf("missing continuity proof must block continuation: %v", err)
	}
	if detail, err := s.CallDetail(ctx, h.Workspace, req.InvocationID); err != nil || detail.Original.Request != req {
		t.Fatalf("original history must remain readable: %+v %v", detail, err)
	}
}

func TestAdmissionWithIncompleteBillingHistory(t *testing.T) {
	for _, tc := range []struct {
		kind string
		want error
	}{
		{kind: "reserved", want: ErrQuota},
		{kind: "holding_granted", want: ErrDenied},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			ctx := t.Context()
			s := openTestStore(t, filepath.Join(t.TempDir(), "billing.db"))
			h := configureTestHolding(t, s, "workspace", testKey, 1)
			req := testRequest(h.Workspace, "original", "team", h.Suite)
			if _, created, err := s.Admit(ctx, req); err != nil || !created {
				t.Fatalf("initial admission = %v %v", created, err)
			}
			if _, err := s.db.ExecContext(ctx, "DELETE FROM suite_billing_history WHERE workspace = ? AND kind = ?", h.Workspace, tc.kind); err != nil {
				t.Fatal(err)
			}
			if tc.kind == "reserved" {
				if err := s.CheckContinuation(ctx, req); !errors.Is(err, ErrDenied) {
					t.Errorf("continuation = %v, want denied", err)
				}
			}
			req.InvocationID = "extra"
			if _, created, err := s.Admit(ctx, req); !errors.Is(err, tc.want) || created {
				t.Errorf("extra admission = %v %v, want %v", created, err, tc.want)
			}
		})
	}
}
