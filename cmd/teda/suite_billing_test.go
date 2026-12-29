package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"teda/internal/suitebilling"
)

func TestSuiteBillingCLIConfirmsPlanAndScopesPreview(t *testing.T) {
	ctx := t.Context()
	state := t.TempDir()
	plan := filepath.Join(t.TempDir(), "feature.json")
	if err := os.WriteFile(plan, []byte(`{"workspace":"workspace","feature":"builtin","authorization":"signed-once","price_revision":"p1","currency":"TWD","minor":15}`), 0600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	args := []string{"grant-feature", "--state-dir", state, "--plan", plan}
	if err := runSuiteBilling(ctx, args, &out); err != nil {
		t.Fatal(err)
	}
	var confirmation struct {
		Digest  string `json:"confirm_sha256"`
		Applied bool   `json:"applied"`
	}
	if err := json.Unmarshal(out.Bytes(), &confirmation); err != nil || confirmation.Applied || confirmation.Digest == "" {
		t.Fatalf("expected unapplied plan preview: %s %v", out.String(), err)
	}
	if _, err := os.Stat(filepath.Join(state, "suite-billing")); !os.IsNotExist(err) {
		t.Fatalf("unconfirmed preview modified disk: %v", err)
	}
	if err := runSuiteBilling(ctx, append(args, "--confirm-sha256", "wrong"), &out); err == nil {
		t.Fatal("wrong confirmation was accepted")
	}
	other := append([]string(nil), args...)
	other[2] = t.TempDir()
	if err := runSuiteBilling(ctx, append(other, "--confirm-sha256", confirmation.Digest), &out); err == nil {
		t.Fatal("confirmation may not be moved to another state directory")
	}
	approved := append(args, "--confirm-sha256", confirmation.Digest)
	for range 2 {
		out.Reset()
		if err := runSuiteBilling(ctx, approved, &out); err != nil {
			t.Fatal(err)
		}
	}
	for _, workspace := range []string{"workspace", "other-workspace"} {
		out.Reset()
		if err := runSuiteBilling(ctx, []string{"preview", "--state-dir", state, "--workspace-id", workspace}, &out); err != nil {
			t.Fatal(err)
		}
		var view suitebilling.Preview
		if err := json.Unmarshal(out.Bytes(), &view); err != nil {
			t.Fatal(err)
		}
		if workspace == "workspace" && (view.ActiveFeatures != 1 || len(view.Lines) != 1 || view.Lines[0].Minor != 15) {
			t.Fatalf("grant replay must keep a single line: %s", out.String())
		}
		if workspace != "workspace" && (view.ActiveFeatures != 0 || len(view.Lines) != 0) {
			t.Fatalf("another workspace saw private records: %s", out.String())
		}
	}
	if err := runSuiteBilling(ctx, []string{"succeeded", "--state-dir", state}, &out); err == nil {
		t.Fatal("CLI must not expose an outcome write")
	}
}
