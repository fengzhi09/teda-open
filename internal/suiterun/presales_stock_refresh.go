package suiterun

import (
	"errors"
	"slices"
	"strconv"

	"teda/internal/presales"
)

func verifyPresalesStockRefreshTrace(m presalesDeliveryManifest, invocation string) error {
	invalid := errors.New("草稿库存换版查证记录不完整或不一致。")
	if !m.StockRefresh {
		for _, lookup := range m.FitQueries {
			if lookup.Revision != m.SourceRevision {
				return invalid
			}
		}
		return nil
	}
	if m.Synthetic || m.Fit == nil || len(m.FitQueries) != 3 || len(m.Withdrawn) != 1 || len(m.Items) != 1 {
		return invalid
	}
	first, changed, final := m.FitQueries[0], m.FitQueries[1], m.FitQueries[2]
	oldRev, oldErr := strconv.Atoi(first.Revision)
	newRev, newErr := strconv.Atoi(final.Revision)
	if oldErr != nil || newErr != nil || oldRev >= newRev || first.Source == "" ||
		first.SourceDigest == "" || first.SourceDigest == m.SourceDigest || m.SourceDigest == "" ||
		first.Purpose != presales.PurposeSelect {
		return invalid
	}
	for i, lookup := range m.FitQueries {
		if lookup.ID != invocation+":"+strconv.Itoa(i+1) || lookup.AsOf.IsZero() ||
			(i > 0 && (lookup.AsOf.Before(m.FitQueries[i-1].AsOf) ||
				lookup.Purpose != presales.PurposeReview || lookup.Source != m.Source ||
				lookup.SourceDigest != m.SourceDigest || lookup.Revision != m.SourceRevision)) {
			return invalid
		}
	}
	old, replacement := m.Withdrawn[0], m.Items[0]
	if old.SKU == replacement.SKU || old.Source != first.Source || old.Revision != first.Revision ||
		old.Reason != presales.ReasonFactsChanged || old.Receipt == "" ||
		!slices.ContainsFunc(first.Observations, func(o presales.FitObservation) bool {
			return o.SKU == old.SKU && o.Receipt == old.Receipt && o.Color == m.Fit.PrimaryColor && o.State == "in_stock"
		}) {
		return invalid
	}
	for _, lookup := range []presales.FitQueryEvidence{changed, final} {
		if !slices.ContainsFunc(lookup.Observations, func(o presales.FitObservation) bool {
			return o.SKU == old.SKU && o.Color == m.Fit.PrimaryColor && o.State == presales.ExclOutOfStock
		}) || !slices.ContainsFunc(lookup.Observations, func(o presales.FitObservation) bool {
			return o.SKU == replacement.SKU && o.Receipt == replacement.Receipt &&
				slices.Contains(m.Fit.FallbackColors, o.Color) && o.State == "in_stock"
		}) {
			return invalid
		}
	}
	return nil
}
