package presales

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func fitTestSnapshot() (Request, Snapshot) {
	one, three, zero := 1, 3, 0
	price, budget := int64(29900), int64(30000)
	products := make([]Product, 0, 5)
	for _, v := range []struct {
		key, store, style, color, size, guide string
		stock                                 *int
	}{
		{"WM", "S1", "D17", "白", "M", "FIT17", &zero},
		{"RM", "S1", "D17", "红", "M", "FIT17", &three},
		{"WL", "S1", "D17", "白", "L", "FIT17", &one},
		{"RM-other", "S2", "D17", "红", "M", "FIT17", &three},
		{"W18L", "S1", "D18", "白", "L", "FIT18", &one},
	} {
		products = append(products, Product{
			Receipt: "receipt-" + v.key, SKU: v.key, Store: v.store, Style: v.style, Color: v.color, Size: v.size,
			Guide: v.guide, Brand: "品牌甲", Name: "连衣裙", OnSale: true, Currency: "CNY", Stock: v.stock, PriceFen: &price,
		})
	}
	return Request{
		InvocationID: "run-fit", GoalRevision: "4", Store: "S1", Team: "T1", Currency: "CNY", BudgetFen: &budget, Limit: 1,
		Fit: &FitDemand{Styles: []string{"D17"}, ChestCM: 88, WaistCM: 72, PrimaryColor: "白", FallbackColors: []string{"红"}, Quantity: 1},
	}, Snapshot{
		Store: "S1", Team: "T1", Source: "fixture", Revision: "1", AsOf: time.Now(), TeamRule: "按本店核实事实说明。",
		Products: products,
		Guides: []Guide{
			{ID: "FIT17", Brand: "品牌甲", Style: "D17", Revision: "1", Text: "本款根据净体围选码。", FitBands: map[string]FitBand{
				"M": {Chest: []int{85, 90}, Waist: []int{70, 74}},
				"L": {Chest: []int{91, 96}, Waist: []int{75, 80}},
			}},
			{ID: "FIT18", Brand: "品牌甲", Style: "D18", Revision: "1", Text: "本款根据净体围选码。", FitBands: map[string]FitBand{
				"L": {Chest: []int{86, 91}, Waist: []int{71, 75}},
			}},
		},
	}
}

func TestFitRunScopedReview(t *testing.T) {
	zero, one, noPrice, limit, over := 0, 1, (*int64)(nil), int64(30000), int64(30001)
	docs, digests, err := LocalDocs(filepath.Join("..", "..", "draft", "suites"))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name      string
		setup     func(*Request, *Snapshot)
		onReview  func(*Snapshot, int) error
		want      Status
		reason    Reason
		copy      string
		calls     int
		withdrawn int
	}{
		{name: "W01 primary", setup: func(_ *Request, s *Snapshot) { s.Products[0].Stock = &one }, want: StatusDraft, copy: "白色 M 码", calls: 2},
		{name: "W02 fallback", want: StatusDraft, copy: "红色 M 码", calls: 2},
		{name: "W03 W04 white only", setup: func(r *Request, _ *Snapshot) { r.Fit.FallbackColors = nil }, want: StatusNoMatch, reason: ReasonNoEligible, copy: "白色 L 码有货，但尺码表显示不符合", calls: 1},
		{name: "W05 same-store only", setup: func(_ *Request, s *Snapshot) { s.Products[1].Stock = &zero }, want: StatusNoMatch, reason: ReasonNoEligible, copy: "红色 M 码目前缺货", calls: 1},
		{name: "W07 chest question", setup: func(r *Request, _ *Snapshot) { r.Fit.ChestCM = 0 }, want: StatusAskUser, reason: ReasonMissingFit, copy: "净胸围", calls: 0},
		{name: "W09 measurements revised", setup: func(r *Request, _ *Snapshot) { r.Fit.ChestCM = 91; r.Fit.WaistCM = 74 }, want: StatusNeedsEvidence, reason: ReasonFitUnresolved, copy: "无法确定", calls: 1},
		{name: "W10 independent tables", setup: func(r *Request, _ *Snapshot) {
			r.Fit.Styles = append(r.Fit.Styles, "D18")
			r.Fit.Quantity = 2
			r.Fit.EachStyleQuantity = 1
			r.Limit = 2
		}, want: StatusDraft, copy: "D18 白色 L 码", calls: 2},
		{name: "W11 missing chart", setup: func(r *Request, s *Snapshot) { r.Fit.AskedSize = "M"; s.Guides = s.Guides[1:] }, want: StatusNeedsEvidence, reason: ReasonGuideMissing, copy: "M 码是否适合", calls: 1},
		{name: "W12 preferred unknown", setup: func(_ *Request, s *Snapshot) { s.Products[0].Stock = nil }, want: StatusNeedsEvidence, reason: ReasonMissingStock, copy: "白色 M 码的库存待核实", calls: 1},
		{name: "W13 stock lost on review", setup: func(_ *Request, s *Snapshot) { s.Products[0].Stock = &one }, onReview: func(s *Snapshot, _ int) error { s.Products[0].Stock = &zero; return nil }, want: StatusDraft, copy: "红色 M 码", calls: 3, withdrawn: 1},
		{name: "W13 preferred has returned", onReview: func(s *Snapshot, _ int) error { s.Products[0].Stock = &one; return nil }, want: StatusDraft, copy: "白色 M 码", calls: 3, withdrawn: 1},
		{name: "W13 identity revoked", onReview: func(_ *Snapshot, _ int) error { return ErrForbidden }, want: StatusNeedsEvidence, reason: ReasonAccessDenied, copy: "授权已撤销", calls: 2, withdrawn: 1},
		{name: "W14 over budget", setup: func(_ *Request, s *Snapshot) { s.Products[1].PriceFen = &over }, want: StatusNoMatch, reason: ReasonNoEligible, copy: "超出每件预算", calls: 1},
		{name: "W14 exact budget", setup: func(_ *Request, s *Snapshot) { s.Products[1].PriceFen = &limit }, want: StatusDraft, copy: "300", calls: 2},
		{name: "in-flight price exceeds budget", onReview: func(s *Snapshot, _ int) error { s.Products[1].PriceFen = &over; return nil }, want: StatusNoMatch, reason: ReasonNoEligible, copy: "超出每件预算", calls: 2, withdrawn: 1},
		{name: "unknown price is not free", setup: func(_ *Request, s *Snapshot) { s.Products[1].PriceFen = noPrice }, want: StatusNeedsEvidence, reason: ReasonMissingPrice, calls: 1},
		{name: "partial stock does not allow fallback", setup: func(r *Request, s *Snapshot) { r.Fit.Quantity = 2; s.Products[0].Stock = &one }, want: StatusNoMatch, reason: ReasonNoEligible, copy: "当前可售件数不足", calls: 1},
		{name: "W16 zero order calls", setup: func(r *Request, _ *Snapshot) { r.Operation = OpOrder }, want: StatusDenied, reason: ReasonForbiddenOrder, copy: "不代办下单", calls: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, snap := fitTestSnapshot()
			if tc.setup != nil {
				tc.setup(&req, &snap)
			}
			var purposes []string
			deps := Deps{
				Suite: SuiteRef{ID: "teda/customer-service", Revision: "1"}, Docs: docs, DocDigests: digests,
				Source: DataSourceFunc(func(_ context.Context, q Query) (Snapshot, error) {
					if q.Store != req.Store || q.Team != req.Team || !slices.Equal(q.Styles, req.Fit.Styles) {
						t.Fatalf("scope drift: %+v", q)
					}
					purposes = append(purposes, q.Purpose)
					if q.Purpose == PurposeReview && tc.onReview != nil {
						return snap, tc.onReview(&snap, len(purposes))
					}
					return snap, nil
				}),
			}
			got, err := Run(context.Background(), req, deps)
			if err != nil || got.Status != tc.want || got.Reason != tc.reason || len(purposes) != tc.calls || len(got.Withdrawn) != tc.withdrawn || got.Sent || got.Writes != 0 {
				t.Fatalf("status=%s reason=%s purposes=%v withdrawn=%+v copy=%s err=%v", got.Status, got.Reason, purposes, got.Withdrawn, got.Summary, err)
			}
			if len(purposes) > 0 && purposes[0] != PurposeSelect {
				t.Fatalf("first call should select: %v", purposes)
			}
			copy := got.Summary
			if got.Draft != nil {
				copy = got.Draft.Text
				if strings.Contains(copy, "receipt") || strings.Contains(copy, "S2") {
					t.Fatalf("internal evidence leaked: %s", copy)
				}
			}
			if !strings.Contains(copy, tc.copy) {
				t.Fatalf("copy=%q want=%q", copy, tc.copy)
			}
		})
	}
}

func TestFitDeliveryRecheckRejectsStaleFallbackAndCopy(t *testing.T) {
	req, snap := fitTestSnapshot()
	products, obs, _, proof := inspectFit(req, snap)
	copy := fitSummary(req.Fit, obs, []Item{{Product: products[0]}})
	if err := CheckFitDraft(req, snap, proof, copy); err != nil {
		t.Fatal(err)
	}
	for _, changed := range []string{"有货，建议 M", strings.ReplaceAll(copy, "299", "1"), strings.ReplaceAll(copy, "红色 M", "白色 M")} {
		if err := CheckFitDraft(req, snap, proof, changed); err == nil {
			t.Fatalf("accepted invalid draft %q", changed)
		}
	}
	one := 1
	snap.Products[0].Stock = &one
	if err := CheckFitDraft(req, snap, proof, copy); err == nil {
		t.Fatal("accepted stale recommendation after preferred color returned")
	}
}
