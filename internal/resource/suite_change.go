package resource

import (
	"context"
	"time"
)

// SuiteTerms is the host's read-only snapshot of active feature and holding terms.
type SuiteTerms struct {
	Status          string    `json:"status"`
	Feature         string    `json:"feature,omitempty"`
	FeatureRevision string    `json:"feature_revision,omitempty"`
	FeatureCurrency string    `json:"feature_currency,omitempty"`
	FeatureMinor    int64     `json:"feature_minor"`
	PriceRevision   string    `json:"price_revision,omitempty"`
	Currency        string    `json:"currency,omitempty"`
	HoldingMinor    int64     `json:"holding_minor"`
	CallMinor       int64     `json:"call_minor"`
	CallLimit       int64     `json:"call_limit"`
	FeatureUntil    time.Time `json:"feature_until,omitzero"`
	HoldingUntil    time.Time `json:"holding_until,omitzero"`
	TermsDigest     string    `json:"terms_digest,omitempty"`
}

const (
	SuiteTermsPublic = "public"
	SuiteTermsHeld   = "held"
	SuiteTermsAbsent = "missing_entitlement"
)

type SuiteTermsLookup func(context.Context, Caller, SuiteKey) (SuiteTerms, error)
type SuiteChangeReview func(SuiteChangePlan) error

// SuiteChangePlan ties an explicit confirmation to the exact state checked at commit.
type SuiteChangePlan struct {
	CommandID        string                    `json:"command_id,omitempty"`
	Action           string                    `json:"action"`
	Scope            Caller                    `json:"scope"`
	Target           *SuiteDetail              `json:"target,omitempty"`
	Dependencies     []SuiteResolvedDependency `json:"dependencies,omitempty"`
	ConfigRevision   string                    `json:"config_revision,omitempty"`
	Current          SuiteBindingState         `json:"current"`
	Parent           SuiteBindingState         `json:"parent"`
	Next             SuiteBindingState         `json:"next"`
	Previous         *SuiteVersionRef          `json:"previous,omitempty"`
	PreviousSource   string                    `json:"previous_source,omitempty"`
	PreviousRequires []SuiteDependency         `json:"previous_requires,omitempty"`
	PreviousBindings []string                  `json:"previous_bindings,omitempty"`
	PreviousEffects  []string                  `json:"previous_effects,omitempty"`
	Reasons          []string                  `json:"reasons,omitempty"`
}

func ReadSuiteTerms(ctx context.Context, caller Caller, release SuiteRelease, lookup SuiteTermsLookup) (SuiteTerms, error) {
	if release.Access == SuiteAccessPublic {
		return SuiteTerms{Status: SuiteTermsPublic}, nil
	}
	if lookup == nil {
		return SuiteTerms{Status: SuiteTermsAbsent}, nil
	}
	return lookup(ctx, caller, release.Version.SuiteKey)
}

func reviewSuiteChange(plan SuiteChangePlan, review SuiteChangeReview) error {
	if plan.Target != nil && plan.Target.Access == SuiteAccessEntitled && plan.Target.Terms.Status != SuiteTermsHeld {
		return ErrForbidden
	}
	if len(plan.Reasons) == 0 {
		return nil
	}
	if review == nil {
		return ErrConfirmationRequired
	}
	return review(plan)
}

func suiteChangePlan(ctx context.Context, caller Caller, action string, target *SuiteDetail, refs []SuiteResolvedDependency, config string, lookup SuiteTermsLookup) (SuiteChangePlan, error) {
	terms, err := ReadSuiteTerms(ctx, caller, target.SuiteRelease, lookup)
	if err != nil {
		return SuiteChangePlan{}, err
	}
	target.Terms = terms
	plan := SuiteChangePlan{Action: action, Scope: caller, Target: target, Dependencies: refs, ConfigRevision: config}
	if target.Access == SuiteAccessEntitled {
		plan.Reasons = append(plan.Reasons, "entitlement_terms")
	}
	return plan, nil
}
