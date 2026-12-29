package main

import (
	"testing"

	"teda/internal/backend"
	"teda/internal/conversation"
	"teda/internal/suitebilling"
)

func TestPrepareBackendAdviserSandboxPreservesRequiredMode(t *testing.T) {
	var backendCfg backend.Config
	got, err := prepareBackendAdviserSandbox(t.Context(), nil, &backendCfg,
		adviserSandboxCLIOptions{Mode: "required", ToolBoundary: "strict"}, func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	if got.EffectiveMode() != conversation.AdviserSandboxModeRequired || !got.RequireVerifiedToolBoundary ||
		got.UnavailableReason == "" || backendCfg.AdviserSandbox == nil {
		t.Fatalf("missing required sandbox boundary: %+v", got)
	}
}

func TestLedgerForcesRequiredAdviserSandboxBeforeResolvingOverride(t *testing.T) {
	ledger, err := suitebilling.OpenHost(t.Context(), t.TempDir(), false)
	if err != nil {
		t.Fatal(err)
	}
	defer ledger.Close()
	cfg := backend.Config{SuiteBilling: ledger}
	got, err := prepareBackendAdviserSandbox(t.Context(), nil, &cfg, adviserSandboxCLIOptions{Mode: "off"}, nil)
	if err != nil || got.EffectiveMode() != conversation.AdviserSandboxModeRequired || got.UnavailableReason == "" {
		t.Fatalf("with ledger the override must retain the required fail-closed mode: %+v %v", got, err)
	}
}
