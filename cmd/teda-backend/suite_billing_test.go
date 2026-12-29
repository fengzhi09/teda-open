package main

import (
	"os"
	"path/filepath"
	"testing"

	"teda/internal/backend"
)

func TestBackendSuiteBillingUsesOnlyTrustedPrivateState(t *testing.T) {
	project := t.TempDir()
	ctx := t.Context()
	cfg := backend.Config{Workspace: project}
	store, _, err := prepareBackendSuiteBilling(ctx, cfg, "")
	if err != nil || store != nil {
		t.Fatalf("unset billing state = %v %v", store, err)
	}
	untrusted := filepath.Join(project, "state")
	if store, _, err := prepareBackendSuiteBilling(ctx, cfg, untrusted); err == nil || store != nil {
		t.Fatalf("workspace billing state accepted = %v %v", store, err)
	}
	if _, err := os.Stat(untrusted); !os.IsNotExist(err) {
		t.Fatalf("rejected workspace was modified: %v", err)
	}
	trusted := t.TempDir()
	store, dir, err := prepareBackendSuiteBilling(ctx, cfg, trusted)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if dir != filepath.Join(trusted, "suite-billing") {
		t.Fatalf("unexpected authorized ledger directory: %s", dir)
	}
	view, err := store.Preview(ctx, "workspace")
	if err != nil || view.HeldSuites != 0 || view.ActiveFeatures != 0 {
		t.Fatalf("startup silently granted access: %+v %v", view, err)
	}
}
