package resourceapi

import (
	"errors"
	"testing"
	"time"

	"teda/internal/resource"
)

func TestSuiteConfirmationCannotCrossScopeOrExpire(t *testing.T) {
	svc, err := resource.Open(resource.Config{RootDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	d, err := NewDispatcher(Config{Resources: svc})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1750000000, 0)
	d.suiteNow = func() time.Time { return now }
	caller := resource.Caller{Role: resource.RoleAdmin, WorkspaceID: "A", StoreID: "shop", TeamID: "one"}
	admin := Binding{SubjectID: "operator", Caller: caller}
	plan := resource.SuiteChangePlan{Action: "install", Scope: caller, Reasons: []string{"entitlement_terms"}}
	token, err := d.issueSuiteConfirmation(admin, plan)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.checkSuiteConfirmation(admin, token)(plan); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		edit func(*Binding, *resource.SuiteChangePlan)
	}{
		{"other workspace", func(b *Binding, p *resource.SuiteChangePlan) { b.Caller.WorkspaceID = "B"; p.Scope = b.Caller }},
		{"other team", func(b *Binding, p *resource.SuiteChangePlan) { b.Caller.TeamID = "two"; p.Scope = b.Caller }},
		{"other subject", func(b *Binding, _ *resource.SuiteChangePlan) { b.SubjectID = "another" }},
		{"other action", func(_ *Binding, p *resource.SuiteChangePlan) { p.Action = "enable" }},
		{"different revision", func(_ *Binding, p *resource.SuiteChangePlan) { p.Current.Revision++ }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, p := admin.Clone(), plan
			tc.edit(&b, &p)
			if err := d.checkSuiteConfirmation(b, token)(p); !errors.Is(err, resource.ErrConfirmationRequired) {
				t.Fatalf("confirmation accepted: %v", err)
			}
		})
	}
	now = now.Add(suiteConfirmationTTL)
	if err := d.checkSuiteConfirmation(admin, token)(plan); !errors.Is(err, resource.ErrConfirmationRequired) {
		t.Fatalf("expired confirmation accepted: %v", err)
	}
}
