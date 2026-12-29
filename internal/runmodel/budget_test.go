package runmodel

import (
	"errors"
	"testing"
	"time"
)

func TestBudgetEnumsClosed(t *testing.T) {
	for _, s := range []BudgetBindScope{BudgetBindTask, BudgetBindRun, BudgetBindNextStep} {
		if !s.Known() {
			t.Fatalf("scope %q must be known", s)
		}
	}
	if BudgetBindScope("global").Known() || BudgetBindScope("").Known() {
		t.Fatal("unknown bind scopes must be rejected")
	}
	for _, a := range []BudgetAction{BudgetActionContinue, BudgetActionExtend, BudgetActionPause, BudgetActionStop} {
		if !a.Known() {
			t.Fatalf("action %q must be known", a)
		}
	}
	if BudgetAction("auto_approve").Known() || BudgetAction("").Known() {
		t.Fatal("unknown actions must be rejected")
	}
}

func TestBudgetPolicyValidationAndClone(t *testing.T) {
	var zero BudgetPolicy
	if err := zero.Validate(); err != nil {
		t.Fatalf("zero policy must be valid: %v", err)
	}
	if zero.HasLimits() {
		t.Fatal("zero policy must have no limits")
	}

	dl := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	valid := BudgetPolicy{
		Enabled:         true,
		Scope:           BudgetBindRun,
		CostEnabled:     true,
		Currency:        "CNY",
		CostLimitMicros: 500_000,
		CallTimeout:     time.Minute,
		IdleTimeout:     2 * time.Minute,
		MaxCumulative:   10 * time.Minute,
		Deadline:        &dl,
	}
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid policy failed: %v", err)
	}
	if !valid.HasLimits() {
		t.Fatal("valid policy must report HasLimits")
	}

	cloned := valid.Clone()
	if cloned == nil || cloned.Deadline == nil || !cloned.Deadline.Equal(dl) {
		t.Fatalf("clone failed: %+v", cloned)
	}
	*cloned.Deadline = dl.Add(time.Hour)
	if !valid.Deadline.Equal(dl) {
		t.Fatal("Clone must deep-copy Deadline pointer")
	}

	var nilPolicy *BudgetPolicy
	if nilPolicy.Clone() != nil {
		t.Fatal("nil Clone must return nil")
	}

	bad := map[string]BudgetPolicy{
		"unknown scope":    {Enabled: true, Scope: "invalid"},
		"unknown currency": {Enabled: true, CostEnabled: true, Currency: "EUR"},
		"missing currency": {Enabled: true, CostEnabled: true, CostLimitMicros: 10},
		"negative cost":    {Enabled: true, CostEnabled: true, Currency: "USD", CostLimitMicros: -1},
		"negative call":    {Enabled: true, CallTimeout: -time.Second},
		"negative idle":    {Enabled: true, IdleTimeout: -time.Second},
		"negative cum":     {Enabled: true, MaxCumulative: -time.Second},
		"zero deadline":    {Enabled: true, Deadline: &time.Time{}},
	}
	for name, p := range bad {
		if err := p.Validate(); !errors.Is(err, ErrInvalid) {
			t.Fatalf("%s: want ErrInvalid, got %v", name, err)
		}
	}
}

func TestTaskSpecValidatesOptionalBudget(t *testing.T) {
	spec := validSpec().Spec
	if err := spec.Validate(); err != nil {
		t.Fatalf("spec without budget must remain valid: %v", err)
	}
	spec.Budget = &BudgetPolicy{Enabled: true, CostEnabled: true, Currency: "CNY", CostLimitMicros: 100}
	if err := spec.Validate(); err != nil {
		t.Fatalf("spec with valid budget must be valid: %v", err)
	}
	spec.Budget = &BudgetPolicy{Enabled: true, CostEnabled: true, Currency: "BTC", CostLimitMicros: 100}
	if err := spec.Validate(); !errors.Is(err, ErrInvalid) {
		t.Fatalf("spec with invalid budget must fail with ErrInvalid, got %v", err)
	}
}
