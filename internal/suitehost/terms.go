package suitehost

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"

	"teda/internal/resource"
	"teda/internal/suitebilling"
)

// TermsLookup projects the matching feature and holding from one read-only ledger snapshot.
func TermsLookup() resource.SuiteTermsLookup {
	dir := strings.TrimSpace(os.Getenv(suitebilling.HostDirEnv))
	return func(ctx context.Context, caller resource.Caller, key resource.SuiteKey) (resource.SuiteTerms, error) {
		absent := resource.SuiteTerms{Status: resource.SuiteTermsAbsent}
		if dir == "" {
			return absent, nil
		}
		store, err := suitebilling.OpenHost(ctx, dir, true)
		if errors.Is(err, os.ErrNotExist) {
			return absent, nil
		}
		if err != nil {
			return resource.SuiteTerms{}, err
		}
		defer store.Close()
		snapshot, err := store.Preview(ctx, caller.WorkspaceID)
		if err != nil {
			return resource.SuiteTerms{}, err
		}
		for _, holding := range snapshot.Holdings {
			if holding.Suite != key {
				continue
			}
			for _, feature := range snapshot.Features {
				if feature.Feature == holding.Feature {
					return projectTerms(holding, feature)
				}
			}
		}
		return absent, nil
	}
}

func projectTerms(h suitebilling.Holding, f suitebilling.FeatureGrant) (resource.SuiteTerms, error) {
	raw, err := json.Marshal(struct {
		Holding suitebilling.Holding
		Feature suitebilling.FeatureGrant
	}{h, f})
	if err != nil {
		return resource.SuiteTerms{}, err
	}
	return resource.SuiteTerms{Status: resource.SuiteTermsHeld, Feature: f.Feature,
		FeatureRevision: f.PriceRevision, FeatureCurrency: f.Currency, FeatureMinor: f.Minor,
		PriceRevision: h.Price.Revision, Currency: h.Price.Currency, HoldingMinor: h.Price.HoldingMinor,
		CallMinor: h.Price.CallMinor, CallLimit: h.CallLimit, FeatureUntil: f.ExpiresAt, HoldingUntil: h.ExpiresAt,
		TermsDigest: suitebilling.Digest(raw)}, nil
}
