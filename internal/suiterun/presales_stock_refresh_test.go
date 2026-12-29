package suiterun

import (
	"testing"
	"time"

	"teda/internal/presales"
)

func TestPresalesStockRefreshIndependentTrace(t *testing.T) {
	now := time.Date(2026, 12, 14, 20, 0, 0, 0, time.UTC)
	manifest := func() presalesDeliveryManifest {
		return presalesDeliveryManifest{
			StockRefresh: true, Source: "local-v2", SourceRevision: "2", SourceDigest: "v2",
			Fit:       &presales.FitDemand{PrimaryColor: "白", FallbackColors: []string{"红"}},
			Withdrawn: []presales.Withdrawal{{SKU: "white", Receipt: "old-white", Source: "local-v1", Revision: "1", Reason: presales.ReasonFactsChanged}},
			Items:     []presalesManifestItem{{SKU: "red", Receipt: "new-red"}},
			FitQueries: []presales.FitQueryEvidence{
				{ID: "run:1", Purpose: presales.PurposeSelect, Source: "local-v1", SourceDigest: "v1", Revision: "1", AsOf: now,
					Observations: []presales.FitObservation{{SKU: "white", Receipt: "old-white", Color: "白", State: "in_stock"}}},
				{ID: "run:2", Purpose: presales.PurposeReview, Source: "local-v2", SourceDigest: "v2", Revision: "2", AsOf: now,
					Observations: []presales.FitObservation{{SKU: "white", Receipt: "new-white", Color: "白", State: presales.ExclOutOfStock},
						{SKU: "red", Receipt: "new-red", Color: "红", State: "in_stock"}}},
				{ID: "run:3", Purpose: presales.PurposeReview, Source: "local-v2", SourceDigest: "v2", Revision: "2", AsOf: now,
					Observations: []presales.FitObservation{{SKU: "white", Receipt: "new-white", Color: "白", State: presales.ExclOutOfStock},
						{SKU: "red", Receipt: "new-red", Color: "红", State: "in_stock"}}},
			},
		}
	}
	if err := verifyPresalesStockRefreshTrace(manifest(), "run"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		change func(*presalesDeliveryManifest)
	}{
		{"重复首轮复核", func(m *presalesDeliveryManifest) { m.FitQueries[2].ID = m.FitQueries[1].ID }},
		{"缺第三次查询", func(m *presalesDeliveryManifest) { m.FitQueries = m.FitQueries[:2] }},
		{"缺撤回依据", func(m *presalesDeliveryManifest) { m.Withdrawn = nil }},
		{"用旧白回执证明红款", func(m *presalesDeliveryManifest) { m.FitQueries[2].Observations[1].Receipt = "old-white" }},
		{"用旧版证明白色仍可售", func(m *presalesDeliveryManifest) { m.FitQueries[1].Observations[0].State = "in_stock" }},
		{"第三次资料摘要不一致", func(m *presalesDeliveryManifest) { m.FitQueries[2].SourceDigest = "incorrect" }},
		{"冒充无换版", func(m *presalesDeliveryManifest) { m.StockRefresh = false }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := manifest()
			tc.change(&m)
			if err := verifyPresalesStockRefreshTrace(m, "run"); err == nil {
				t.Fatal("篡改后的查证记录不能通过独立复核")
			}
		})
	}
}
