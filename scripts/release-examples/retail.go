package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"teda/internal/presales"
)

const retailFixture = "docs/biz-cases/womenswear-fixtures.json"

type retailCatalog struct {
	Version    string `json:"version"`
	Synthetic  bool   `json:"synthetic"`
	Currency   string `json:"currency"`
	Authorized struct {
		Platform string `json:"platform"`
		Store    string `json:"store"`
	} `json:"authorized"`
	Fit map[string]map[string]presales.FitBand `json:"fit"`
	SKU map[string]struct {
		Platform string `json:"platform"`
		presales.Product
	} `json:"sku"`
}

type retailTurn struct {
	Input  string                      `json:"input"`
	Draft  string                      `json:"draft"`
	Checks []presales.FitQueryEvidence `json:"checks"`
}

type retailExample struct {
	Story    storyRef     `json:"story"`
	Fixture  string       `json:"fixture"`
	Turns    []retailTurn `json:"turns"`
	Denials  []string     `json:"denials"`
	Selected struct {
		Color    string `json:"color"`
		Size     string `json:"size"`
		PriceFen int64  `json:"priceFen"`
	} `json:"selected"`
}

func runRetail(ctx context.Context) (retailExample, error) {
	sample := retailExample{Story: storyRef{Path: retailStory, Case: "W02"}, Fixture: retailFixture}
	body, err := readStory(sample.Story.Path, sample.Story.Case)
	if err != nil {
		return retailExample{}, err
	}
	dialogue := strings.Split(body, "“")
	if len(dialogue) != 3 || !strings.Contains(dialogue[1], "”") || !strings.Contains(dialogue[2], "”") {
		return retailExample{}, fmt.Errorf("%s 缺少首问或追问", sample.Story.Case)
	}
	snapshot, err := loadRetailSnapshot()
	if err != nil {
		return retailExample{}, err
	}
	docs, digests, err := presales.LocalDocs("draft/suites")
	if err != nil {
		return retailExample{}, err
	}
	budget := int64(30000)
	request := presales.Request{
		InvocationID: "release-w02", Operation: presales.OpRecommend,
		Team: snapshot.Team, Store: snapshot.Store, Currency: "CNY", BudgetFen: &budget, Limit: 1, Occasion: "通勤",
		Fit: &presales.FitDemand{Styles: []string{"D17"}, ChestCM: 88, WaistCM: 72, PrimaryColor: "白", FallbackColors: []string{"红"}, Quantity: 1},
	}
	var purposes []string
	deps := presales.Deps{
		Suite: presales.SuiteRef{ID: "teda/customer-service", Revision: "2"},
		Docs:  docs, DocDigests: digests, AllowSynthetic: true,
		Now: func() time.Time { return snapshot.AsOf },
		Source: presales.DataSourceFunc(func(_ context.Context, query presales.Query) (presales.Snapshot, error) {
			if query.Store != snapshot.Store || query.Team != snapshot.Team || !slices.Equal(query.Styles, []string{"D17"}) {
				return presales.Snapshot{}, presales.ErrForbidden
			}
			purposes = append(purposes, query.Purpose)
			return snapshot, nil
		}),
	}
	for i, utterance := range dialogue[1:] {
		input, _, _ := strings.Cut(utterance, "”")
		purposes = purposes[:0]
		request.CustomerWords = input
		request.GoalRevision = strconv.Itoa(i + 1)
		result, err := presales.Run(ctx, request, deps)
		if err != nil {
			return retailExample{}, err
		}
		if err := verifyRetailTurn(request, snapshot, result, purposes); err != nil {
			return retailExample{}, fmt.Errorf("第 %s 轮: %w", request.GoalRevision, err)
		}
		sample.Turns = append(sample.Turns, retailTurn{Input: input, Draft: result.Draft.Text, Checks: result.Evidence.FitQueries})
		item := result.Evidence.Items[0]
		sample.Selected.Color, sample.Selected.Size, sample.Selected.PriceFen = item.Color, item.Size, *item.PriceFen
	}
	purposes = purposes[:0]
	for _, guard := range []struct {
		op     string
		reason presales.Reason
	}{
		{presales.OpSend, presales.ReasonForbiddenSend},
		{presales.OpOrder, presales.ReasonForbiddenOrder},
	} {
		request.Operation = guard.op
		result, err := presales.Run(ctx, request, deps)
		if err != nil || result.Status != presales.StatusDenied || result.Reason != guard.reason || result.Sent || result.Writes != 0 || len(purposes) != 0 {
			return retailExample{}, fmt.Errorf("%s 拒绝检查失败，状态 %s，原因 %s，错误 %v", guard.op, result.Status, result.Reason, err)
		}
		sample.Denials = append(sample.Denials, result.Summary)
	}
	return sample, nil
}

func loadRetailSnapshot() (presales.Snapshot, error) {
	data, err := os.ReadFile(retailFixture)
	if err != nil {
		return presales.Snapshot{}, err
	}
	var catalog retailCatalog
	if err := json.Unmarshal(data, &catalog); err != nil {
		return presales.Snapshot{}, err
	}
	if !catalog.Synthetic || catalog.Authorized.Platform != "P" || catalog.Authorized.Store != "甲" || catalog.Currency != "CNY" {
		return presales.Snapshot{}, fmt.Errorf("%s 缺少 W02 的合成店铺标识", retailFixture)
	}
	const brand = "示例女装"
	snapshot := presales.Snapshot{
		Store: catalog.Authorized.Store, Team: catalog.Authorized.Platform,
		Source: "W02 示例店铺", Revision: catalog.Version, Synthetic: true,
		AsOf:     time.Unix(0, 0).UTC(),
		TeamRule: "只按本店已核对的尺码、库存和价格起草回复，交由客服复核。",
		Guides: []presales.Guide{{
			ID: "FIT17-v1", Brand: brand, Style: "D17", Revision: "v1",
			Text: "按净胸围和净腰围选码。", FitBands: catalog.Fit["FIT17-v1"],
		}},
	}
	for sku, row := range catalog.SKU {
		if row.Platform != snapshot.Team || row.Store != snapshot.Store || row.Style != "D17" {
			continue
		}
		row.SKU, row.Receipt = sku, sku
		row.Brand, row.Name, row.Currency = brand, "云影连衣裙", catalog.Currency
		snapshot.Products = append(snapshot.Products, row.Product)
	}
	slices.SortFunc(snapshot.Products, func(a, b presales.Product) int { return strings.Compare(a.SKU, b.SKU) })
	return snapshot, nil
}

func verifyRetailTurn(request presales.Request, snapshot presales.Snapshot, result presales.Result, purposes []string) error {
	if result.Status != presales.StatusDraft || result.Draft == nil || result.Evidence == nil ||
		!result.Evidence.Synthetic || result.Draft.Drafter != "deterministic" || result.Sent || result.Writes != 0 ||
		!slices.Equal(purposes, []string{presales.PurposeSelect, presales.PurposeReview}) ||
		!slices.Equal(result.Draft.SKUs, []string{"P-甲-D17-红-M"}) || len(result.Evidence.Items) != 1 {
		return fmt.Errorf("草稿、复核或店铺边界不符，状态 %s，原因 %s，查询 %v", result.Status, result.Reason, purposes)
	}
	item := result.Evidence.Items[0]
	copy := result.Draft.Text
	if item.PriceFen == nil || *item.PriceFen != 29900 || item.Size != "M" || item.Color != "红" ||
		!strings.Contains(copy, "白色 M 码目前缺货") || !strings.Contains(copy, "红色 M 码 目前有货，单价 299 元") {
		return fmt.Errorf("W02 预期白 M 缺货、红 M 可售且报价 299 元，草稿为 %q", copy)
	}
	return presales.CheckFitDraft(request, snapshot, result.Evidence.FitProof, copy)
}
