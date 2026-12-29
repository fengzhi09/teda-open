package backend

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"teda/internal/builtins"
	"teda/internal/goalbook"
	"teda/internal/resource"
	"teda/internal/uiprotocol"
)

func TestBSPInventoryEmptyWorkspaceNeverProvisions(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "still-missing")
	svc, err := New(Config{Token: "bsp-test-session", Workspace: t.TempDir(), StateDir: stateDir, WorkspaceID: "bsp-empty"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svc.Close)
	for range 2 {
		inventory, prob := svc.bspInventory(t.Context(), "bsp-empty")
		if prob != nil || inventory.CatalogStatus != uiprotocol.BSPInventoryUninitialized ||
			inventory.TargetsStatus != uiprotocol.BSPInventoryUninitialized || len(inventory.Presets) != 2 ||
			len(inventory.Releases)+len(inventory.Bindings)+len(inventory.Targets) != 0 {
			t.Fatalf("empty workspace should expose only preset declarations: %#v, %v", inventory, prob)
		}
		if _, err := os.Lstat(stateDir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("reading an empty workspace created state: %v", err)
		}
	}
	if inventory, prob := svc.bspInventory(t.Context(), "other-workspace"); prob == nil || prob.Code != uiprotocol.CodeAccessDenied || len(inventory.Presets) != 0 {
		t.Fatalf("another workspace must be denied: %#v, %v", inventory, prob)
	}
}

func TestBSPInventoryLegacyMappingRequiresAnExplicitWorkspace(t *testing.T) {
	svc, err := New(Config{Token: "bsp-test-session", Workspace: t.TempDir(), StateDir: t.TempDir(), WorkspaceID: "bsp-legacy",
		WorkspaceMode: WorkspaceModeLegacyMultiProject, LegacyWorkspaceProbes: []LegacyWorkspaceProbe{{WorkspaceID: "legacy-other"}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svc.Close)
	out, prob := svc.bspInventory(t.Context(), "bsp-legacy")
	if prob != nil || out.CatalogStatus != uiprotocol.BSPInventoryUnverified || out.TargetsStatus != uiprotocol.BSPInventoryUnverified ||
		len(out.Presets) != 2 || len(out.Releases)+len(out.Targets)+len(out.Bindings) != 0 {
		t.Fatalf("legacy routing with no explicit workspace binding may show preset declarations only: %+v, %v", out, prob)
	}
}

func TestBSPInventoryReadsAuthorizedReleasesAndHistoricalPins(t *testing.T) {
	ctx := t.Context()
	stateDir := t.TempDir()
	ws := "bsp-current"
	ledger := newBillingForTest(t, stateDir)
	svc, err := New(Config{Token: "bsp-test-session", Workspace: t.TempDir(), StateDir: stateDir, WorkspaceID: ws, SuiteBilling: ledger})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svc.Close)
	cat, err := builtins.Open(ctx, svc.boardBuiltinsResourceDir(), ws)
	if err != nil {
		t.Fatal(err)
	}
	reader := resource.Caller{Role: resource.RoleReader, WorkspaceID: ws, StoreID: "PRIVATE-STORE-ID", TeamID: "PRIVATE-TEAM-ID"}
	admin := reader
	admin.Role = resource.RoleAdmin
	if _, prob := svc.updatePresalesState(func(state *presalesStateFile) *uiprotocol.Problem {
		state.Mode = uiprotocol.PresalesModeFormal
		state.ActiveStore, state.ActiveTeam = reader.StoreID, reader.TeamID
		return nil
	}); prob != nil {
		t.Fatal(prob)
	}
	dispatch := newSuiteDispatcherForTest(t, cat.Service(), stateDir)
	formal := installTestSuiteTrial(t, dispatch, admin, presalesBillableEntry, builtins.SourceBuiltin)
	changeTestSuiteBinding(t, dispatch, admin, presalesBillableEntry.Entry, resource.SuitePromote, formal)
	external := importPresalesDelegateForTest(t, cat, admin, "vendor-a", resource.SuiteAccessEntitled)
	other := admin
	other.TeamID = "other-team"
	importPresalesDelegateForTest(t, cat, other, "vendor-b", resource.SuiteAccessPublic)

	read := func() uiprotocol.BSPInventory {
		t.Helper()
		inventory, prob := svc.bspInventory(ctx, ws)
		if prob != nil || inventory.CatalogStatus != uiprotocol.BSPInventoryAvailable {
			t.Fatalf("catalog inventory: %+v, %v", inventory, prob)
		}
		return inventory
	}
	assertBinding := func(out uiprotocol.BSPInventory, state uiprotocol.BSPBindingState, expected resource.SuiteVersionRef) {
		t.Helper()
		i := slices.IndexFunc(out.Bindings, func(row uiprotocol.BSPBinding) bool {
			return row.Scope == "store_team" && row.Entry == presalesBillableEntry.Entry
		})
		if i < 0 || out.Bindings[i].Status != state || out.Bindings[i].Version == nil ||
			out.Bindings[i].Version.PublisherID != expected.PublisherID || out.Bindings[i].Version.SuiteRevision != expected.Revision {
			t.Fatalf("binding %s %v missing: %+v", state, expected, out.Bindings)
		}
	}
	before := read()
	assertBinding(before, uiprotocol.BSPBindingFormal, presalesBillableEntry)
	if slices.ContainsFunc(before.Releases, func(row uiprotocol.BSPRelease) bool { return strings.HasPrefix(row.PublisherID, "vendor-") }) {
		t.Fatalf("release visible without entitlement or in another scope: %+v", before.Releases)
	}

	grantSuiteForTest(t, svc, external.Release.SuiteKey)
	trial := installTestSuiteTrial(t, dispatch, admin, external.Release, external.Manifest.Source)
	current := read()
	assertBinding(current, uiprotocol.BSPBindingTrial, external.Release)
	idx := slices.IndexFunc(current.Releases, func(row uiprotocol.BSPRelease) bool { return row.PublisherID == "vendor-a" })
	if idx < 0 || current.Releases[idx].SuiteRevision != 2 || current.Releases[idx].Package == nil ||
		current.Releases[idx].Package.PackageRevision != 7 || len(current.Releases[idx].Dependencies) != 1 {
		t.Fatalf("independent release/package revisions and granted dependency missing: %+v", current.Releases)
	}
	resolved, err := cat.Service().ResolveSuite(ctx, reader, resource.SuiteResolveRequest{
		Capability: external.Release.Entry, BusinessBindings: presalesSuiteHandler.grants, CheckEntitlement: ledger.CheckEntitlement,
	})
	if err != nil || resolved.Pin.InstallationID != trial {
		t.Fatalf("resolve test pin: %+v %v", resolved, err)
	}
	pin := resource.SuiteTarget{
		Pin: resolved.Pin, Scope: reader, Manifest: resolved.ManifestRef, PackageDigest: resolved.PackageDigest,
		Dependency: resolved.Dependencies[0], Execute: external.Execute, Verify: external.Verify,
		Stage: resolved.Stage, BindingRevision: resolved.BindingRevision,
	}
	store, prob := svc.openBoardStore()
	if prob != nil {
		t.Fatal(prob)
	}
	topic, _, err := store.CreateTopic(goalbook.CreateTopicInput{Title: "PRIVATE TOPIC BODY", CommandID: "create-topic"})
	if err != nil {
		t.Fatal(err)
	}
	goal, _, err := store.CreateGoal(goalbook.CreateGoalInput{TopicID: topic.ID, Title: "PRIVATE GOAL TITLE",
		Suite:     &goalbook.SuiteBinding{SuiteID: builtins.SuiteCustomerServiceID, SuiteRevision: "2", SelectionReason: "PRIVATE SELECTION REASON"},
		CommandID: "create-goal"})
	if err != nil {
		t.Fatal(err)
	}
	goal, run, err := store.StartRun(goalbook.StartRunInput{GoalID: goal.ID, Summary: "PRIVATE RUN BODY", SuiteTarget: pin,
		CommandMeta: goalbook.CommandMeta{CommandID: "start-run", ExpectedRevision: goal.Revision}})
	if err != nil {
		t.Fatal(err)
	}
	unverified := read()
	if len(unverified.Targets) != 2 || unverified.Targets[0].Status != uiprotocol.BSPTargetUnverified ||
		unverified.Targets[0].Version.PublisherID != "vendor-a" || unverified.Targets[1].Status != uiprotocol.BSPTargetSelected {
		t.Fatalf("persisted running state cannot prove a live instance: %+v", unverified.Targets)
	}
	if _, _, err := store.FinishRun(goalbook.FinishRunInput{GoalID: goal.ID, RunID: run.ResultID, Status: "succeeded",
		CommandMeta: goalbook.CommandMeta{CommandID: "finish-run", ExpectedRevision: goal.Revision}}); err != nil {
		t.Fatal(err)
	}
	changeTestSuiteBinding(t, dispatch, admin, external.Release.Entry, resource.SuiteStopTrial, "")
	after := read()
	assertBinding(after, uiprotocol.BSPBindingFormal, presalesBillableEntry)
	if len(after.Targets) != 2 || after.Targets[0].RunID != run.ResultID || after.Targets[0].Stage != "trial" ||
		after.Targets[0].Version.PublisherID != "vendor-a" || after.Targets[0].Status != uiprotocol.BSPTargetHistorical ||
		after.Targets[0].Package == nil || after.Targets[0].Package.PackageRevision != 7 {
		t.Fatalf("historic target must preserve original trial and exact revisions: %+v", after.Targets)
	}
	if _, err := cat.Service().RevokeAccess(ctx, admin, resource.GrantRequest{WorkspaceID: ws, StoreID: reader.StoreID,
		TeamID: reader.TeamID, Source: external.Manifest.Source, PackageID: external.Manifest.PackageID}); err != nil {
		t.Fatal(err)
	}
	// Keep the writer open so the new denial is read from the current WAL.
	revoked := read()
	if err := cat.Close(); err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(revoked)
	if err != nil {
		t.Fatal(err)
	}
	for _, private := range []string{reader.StoreID, reader.TeamID, trial, "vendor-a", "vendor-b", "PRIVATE ", "suite.yaml", "customer-service/review.md"} {
		if bytes.Contains(payload, []byte(private)) {
			t.Fatalf("private or revoked data %q in response %s", private, payload)
		}
	}
	if len(revoked.Targets) != 2 || revoked.Targets[0].Status != uiprotocol.BSPTargetHistorical || revoked.Targets[0].RunID != run.ResultID {
		t.Fatalf("revocation should leave an opaque historical run: %+v", revoked.Targets)
	}
	assertBinding(revoked, uiprotocol.BSPBindingFormal, presalesBillableEntry)
}

func TestBSPInventoryMissingReaderGrantsAndDamagedStores(t *testing.T) {
	stateDir := t.TempDir()
	svc, err := New(Config{Token: "bsp-test-session", Workspace: t.TempDir(), StateDir: stateDir, WorkspaceID: "bsp-other"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svc.Close)
	cat, err := builtins.Open(t.Context(), svc.boardBuiltinsResourceDir(), "bsp-first")
	if err != nil {
		t.Fatal(err)
	}
	if err := cat.Close(); err != nil {
		t.Fatal(err)
	}
	read := func() uiprotocol.BSPInventory {
		t.Helper()
		out, prob := svc.bspInventory(t.Context(), svc.boardWorkspaceID())
		if prob != nil {
			t.Fatal(prob)
		}
		return out
	}
	database := filepath.Join(svc.boardBuiltinsResourceDir(), "relations.db")
	before, err := os.ReadFile(database)
	if err != nil {
		t.Fatal(err)
	}
	if out := read(); out.CatalogStatus != uiprotocol.BSPInventoryAvailable || len(out.Releases) != 0 || len(out.Presets) != 2 {
		t.Fatalf("pre-existing resource DB must not implicitly grant releases: %+v", out)
	}
	after, err := os.ReadFile(database)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("resource index changed during read")
	}
	if _, err := os.Lstat(filepath.Join(stateDir, "bsp-other")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("read provisioned the ungranted workspace: %v", err)
	}
	if err := os.Mkdir(filepath.Join(stateDir, "bsp-other"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "bsp-other", "goalbook.json"), []byte("bad state"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(database, []byte("bad index"), 0600); err != nil {
		t.Fatal(err)
	}
	if out := read(); out.CatalogStatus != uiprotocol.BSPInventoryUnverified || out.TargetsStatus != uiprotocol.BSPInventoryUnverified ||
		len(out.Releases)+len(out.Targets) != 0 {
		t.Fatalf("damaged stores should be unverified: %+v", out)
	}
}
