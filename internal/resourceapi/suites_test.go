package resourceapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"teda/internal/resource"
)

const presalesCapability = "presales.recommend_draft"

func syntheticSuite(publisher string, revision int, dependency int, output string) fstest.MapFS {
	return fstest.MapFS{
		"resource.yaml": {Data: fmt.Appendf(nil, "id: customer-service\nrevision: %d\nsuites: [bsp/suite.yaml]\n", revision)},
		"bsp/suite.yaml": {Data: fmt.Appendf(nil, `publisher: %s
suite_id: customer-service
suite_revision: "%d"
entry: presales.recommend_draft
requires:
  - {kind: industry, source: wardrobe, package: womenswear, revision: %d, entry: recommend}
  - {kind: common, source: shared, package: communication, revision: 3, entry: clarify}
output: %s
`, publisher, revision, dependency, output)},
	}
}

func syntheticDependency(id, entry string, revision int) fstest.MapFS {
	return fstest.MapFS{
		"resource.yaml": {Data: fmt.Appendf(nil, "id: %s\nrevision: %d\nentries: [{id: %s, path: guide.md}]\n", id, revision, entry)},
		"guide.md":      {Data: fmt.Appendf(nil, "# %s\nRevision %d.\n", entry, revision)},
	}
}

func TestBSPHTTPAndMCPVersionedSuite(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	svc, err := resource.Open(resource.Config{RootDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	second, err := resource.Open(resource.Config{RootDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	auth := NewStaticAuthorizer()
	admin := Binding{SubjectID: "operator", AllowAdmin: true, Caller: resource.Caller{
		Role: resource.RoleAdmin, WorkspaceID: "shopco", StoreID: "A",
	}}
	adminTeam := admin
	adminTeam.Caller.TeamID = "one"
	reader := Binding{SubjectID: "reader", Caller: resource.Caller{
		Role: resource.RoleReader, WorkspaceID: "shopco", StoreID: "A",
	}}
	readerOne, readerTwo := reader, reader
	otherManager, foreignManager, foreignReader := admin, admin, reader
	otherManager.SubjectID = "second-operator"
	foreignManager.Caller.WorkspaceID = "other-workspace"
	foreignReader.Caller.WorkspaceID = "other-workspace"
	readerOne.Caller.TeamID, readerTwo.Caller.TeamID = "one", "two"
	for token, binding := range map[string]Binding{
		"admin": admin, "admin-one": adminTeam, "reader": reader, "one": readerOne, "two": readerTwo,
		"other-admin": otherManager, "foreign-admin": foreignManager, "foreign-reader": foreignReader,
	} {
		if err := auth.RegisterToken(token, binding); err != nil {
			t.Fatal(err)
		}
	}
	aliases := map[string]ImportSource{
		"alpha-v2":   {Source: "alpha-channel", PublisherID: "alpha", SuiteAccess: resource.SuiteAccessPublic, FS: syntheticSuite("alpha", 2, 7, "recommendation_draft@1")},
		"alpha-v3":   {Source: "alpha-channel", PublisherID: "alpha", SuiteAccess: resource.SuiteAccessPublic, FS: syntheticSuite("alpha", 3, 7, "recommendation_draft@1")},
		"beta-v2":    {Source: "beta-channel", PublisherID: "beta", SuiteAccess: resource.SuiteAccessPublic, FS: syntheticSuite("beta", 2, 7, "recommendation_draft@1")},
		"spoof":      {Source: "fake-channel", PublisherID: "fake", FS: syntheticSuite("alpha", 2, 7, "recommendation_draft@1")},
		"conflict":   {Source: "mirror", PublisherID: "alpha", SuiteAccess: resource.SuiteAccessPublic, FS: syntheticSuite("alpha", 2, 7, "different")},
		"incomplete": {Source: "alpha-channel", PublisherID: "alpha", SuiteAccess: resource.SuiteAccessPublic, FS: syntheticSuite("alpha", 4, 6, "recommendation_draft@1")},
		"wardrobe-7": {Source: "wardrobe", PackageID: "womenswear", Revision: 7, FS: syntheticDependency("womenswear", "recommend", 7)},
		"wardrobe-8": {Source: "wardrobe", PackageID: "womenswear", Revision: 8, FS: syntheticDependency("womenswear", "recommend", 8)},
		"shared-3":   {Source: "shared", PackageID: "communication", Revision: 3, FS: syntheticDependency("communication", "clarify", 3)},
	}
	changed := aliases["alpha-v3"].FS.(fstest.MapFS)["bsp/suite.yaml"]
	changed.Data = append(changed.Data, []byte("effects: [read_inventory]\n")...)

	openServer := func(s *resource.Service) *httptest.Server {
		t.Helper()
		d, err := NewDispatcher(Config{Resources: s, Authorizer: auth, ImportAliases: aliases})
		if err != nil {
			t.Fatal(err)
		}
		handler, err := d.Routes(DefaultRoutesOptions(nil))
		if err != nil {
			t.Fatal(err)
		}
		return httptest.NewServer(handler)
	}
	server, other := openServer(svc), openServer(second)
	defer server.Close()
	defer other.Close()
	call := func(fn string, in any, token string, want int) []byte {
		t.Helper()
		status, body, _ := httpFuncRoute(t, server.URL+"/api/func_routes", fn, in, token)
		if status != want {
			t.Fatalf("%s (%s) status %d, want %d: %s", fn, token, status, want, body)
		}
		return body
	}
	importAlias := func(alias string, status int) {
		t.Helper()
		call(FuncAdminImport, AdminImportInput{Alias: alias}, "admin", status)
	}
	importAlias("wardrobe-8", 200)
	importAlias("incomplete", 404)
	importAlias("spoof", 403)
	call(FuncAdminImport, map[string]any{"alias": "spoof", "publisher_id": "alpha"}, "admin", 400)
	importAlias("alpha-v2", 200)
	importAlias("alpha-v3", 200)
	importAlias("beta-v2", 200)
	importAlias("conflict", 409)
	for _, ref := range [][2]string{
		{"wardrobe", "womenswear"}, {"shared", "communication"},
		{"alpha-channel", "customer-service"}, {"beta-channel", "customer-service"},
	} {
		call(FuncAdminGrant, AdminGrantInput{WorkspaceID: "shopco", Source: ref[0], PackageID: ref[1]}, "admin", 200)
		call(FuncAdminGrant, AdminGrantInput{WorkspaceID: "other-workspace", Source: ref[0], PackageID: ref[1]}, "foreign-admin", 200)
	}
	version := func(publisher string, revision int) resource.SuiteVersionRef {
		return resource.SuiteVersionRef{SuiteKey: resource.SuiteKey{PublisherID: publisher, SuiteID: "customer-service"},
			Revision: revision, Entry: presalesCapability}
	}
	install := func(v resource.SuiteVersionRef, token string) string {
		t.Helper()
		return decodeSuiteHTTP[resource.SuiteInstallation](t,
			call(FuncSuiteInstall, SuiteInstallInput{SuiteInspectInput: SuiteInspectInput{Version: v}}, token, 200)).ID
	}
	alpha2 := install(version("alpha", 2), "admin")
	alpha3 := install(version("alpha", 3), "admin")
	beta2 := install(version("beta", 2), "admin-one")
	call(FuncSuiteInstall, SuiteInstallInput{SuiteInspectInput: SuiteInspectInput{Version: version("alpha", 2)}}, "reader", 403)
	list := decodeSuiteHTTP[SuiteListOutput](t, call(FuncSuiteList, SuiteListInput{SuiteID: "customer-service"}, "reader", 200))
	if len(list.Suites) != 3 || list.Suites[0].Version.PublisherID != "alpha" || list.Suites[2].Version.PublisherID != "beta" {
		t.Fatalf("publisher identities: %+v", list.Suites)
	}
	inspect := decodeSuiteHTTP[resource.SuiteDetail](t,
		call(FuncSuiteInspect, SuiteInspectInput{Version: version("alpha", 2)}, "reader", 200))
	if inspect.ManifestRef.RelPath != "bsp/suite.yaml" || inspect.Manifest.Requires[0].Revision != 7 {
		t.Fatalf("suite manifest: %+v", inspect)
	}
	deadline := time.Now().UTC().Add(time.Hour)
	change := func(action resource.SuiteBindingAction, id, token string, rev, parent, status int) {
		t.Helper()
		request := SuiteBindInput{Capability: presalesCapability, Action: action, InstallationID: id,
			ExpectedRevision: rev, ExpectedParentRevision: parent, TrialUntil: deadline}
		if status == 200 {
			preview := decodeSuiteHTTP[SuiteBindPreview](t, call(FuncSuitePreflightBind, request, token, 200))
			request.Confirmation = preview.Confirmation
		}
		call(FuncSuiteBind, request, token, status)
	}
	firstTrial := SuiteBindInput{Capability: presalesCapability, Action: resource.SuiteTrial,
		InstallationID: alpha2, ExpectedRevision: 0, TrialUntil: deadline, CommandID: "first-trial"}
	var replayWG sync.WaitGroup
	replayedReceipts := make(chan resource.SuiteBindingReceipt, 2)
	for _, url := range []string{server.URL, other.URL} {
		replayWG.Go(func() {
			code, body, _ := httpFuncRoute(t, url+"/api/func_routes", FuncSuiteBind, firstTrial, "admin")
			if code != 200 {
				t.Errorf("same command on two management processes: %d %s", code, body)
				return
			}
			replayedReceipts <- decodeSuiteHTTP[resource.SuiteBindingReceipt](t, body)
		})
	}
	replayWG.Wait()
	close(replayedReceipts)
	receipt, ok := <-replayedReceipts
	duplicate, repeated := <-replayedReceipts
	if !ok || !repeated || duplicate != receipt || receipt.State.Revision != 1 {
		t.Fatalf("same command must return one committed trial: %+v / %+v", receipt, duplicate)
	}
	call(FuncSuiteBind, firstTrial, "other-admin", 409)
	conflictingTrial := firstTrial
	conflictingTrial.TrialUntil = deadline.Add(time.Minute)
	call(FuncSuiteBind, conflictingTrial, "admin", 409)
	change(resource.SuiteEnable, alpha2, "admin", 1, 0, 200)
	change(resource.SuiteTrial, beta2, "admin-one", 0, 0, 409)
	otherPublisher := SuiteBindInput{Capability: presalesCapability, Action: resource.SuiteTrial, InstallationID: beta2,
		ExpectedRevision: 0, ExpectedParentRevision: 2, TrialUntil: deadline}
	call(FuncSuiteBind, otherPublisher, "admin-one", 409)
	preview := decodeSuiteHTTP[SuiteBindPreview](t, call(FuncSuitePreflightBind, otherPublisher, "admin-one", 200))
	if preview.Change.Previous.PublisherID != "alpha" || !slices.Contains(preview.Change.Reasons, "publisher_changed") || preview.Confirmation == "" {
		t.Fatalf("missing publisher-change evidence: %+v", preview)
	}
	otherPublisher.Confirmation = preview.Confirmation
	call(FuncSuiteBind, otherPublisher, "admin-one", 200)
	session := connectStreamableClient(t, ctx, server.URL+"/mcp", "one", false)
	defer session.Close()
	mcpResolve := func(wantPublisher string) *resource.SuiteResolution {
		t.Helper()
		result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: ToolSuiteResolve,
			Arguments: SuiteResolveInput{Capability: presalesCapability}})
		if err != nil {
			t.Fatal(err)
		}
		resolved := decodeToolText[resource.SuiteResolution](t, result)
		if resolved.Version.PublisherID != wantPublisher {
			t.Fatalf("MCP publisher = %s, want %s", resolved.Version.PublisherID, wantPublisher)
		}
		return &resolved
	}
	betaPin := mcpResolve("beta").Pin
	resolve := func(token string) *resource.SuiteResolution {
		t.Helper()
		result := decodeSuiteHTTP[resource.SuiteResolution](t, call(FuncSuiteResolve,
			SuiteResolveInput{Capability: presalesCapability}, token, 200))
		return &result
	}
	old := resolve("two")
	if old.Version != version("alpha", 2) || len(old.Dependencies) != 2 || old.Dependencies[0].Ref.Revision != 7 || old.Dependencies[1].Ref.Revision != 3 {
		t.Fatalf("fixed reference resolution: %+v", old)
	}
	call(FuncFetch, FetchInput{Source: "wardrobe", PackageID: "womenswear", Revision: 7, RelPath: "guide.md"}, "two", 404)
	content := decodeSuiteHTTP[FetchOutput](t, call(FuncSuiteFetch, SuiteFetchInput{
		Capability: presalesCapability, Ref: old.Dependencies[0].Ref,
	}, "two", 200))
	if content.Content != "# recommend\nRevision 7.\n" {
		t.Fatalf("wrong content: %+v", content)
	}
	readerTwo.SuitePin = &old.Pin
	readerOne.SuitePin = &betaPin
	for token, b := range map[string]Binding{"old": readerTwo, "old-trial": readerOne} {
		if err := auth.RegisterToken(token, b); err != nil {
			t.Fatal(err)
		}
	}
	borrowed := foreignReader
	borrowed.SuitePin = &old.Pin
	if err := auth.RegisterToken("foreign-pinned", borrowed); err != nil {
		t.Fatal(err)
	}
	call(FuncSuiteResolve, SuiteResolveInput{Capability: presalesCapability}, "foreign-pinned", 403)
	foreignInstall := install(version("alpha", 2), "foreign-admin")
	if foreignInstall == old.Pin.InstallationID {
		t.Fatal("workspaces shared an installation")
	}
	change(resource.SuiteTrial, foreignInstall, "foreign-admin", 0, 0, 200)
	change(resource.SuiteEnable, foreignInstall, "foreign-admin", 1, 0, 200)
	foreignOld := resolve("foreign-reader")
	foreignReader.SuitePin = &foreignOld.Pin
	if err := auth.RegisterToken("foreign-own-pinned", foreignReader); err != nil {
		t.Fatal(err)
	}
	call(FuncSuiteResolve, map[string]any{"capability": presalesCapability, "pin": betaPin}, "two", 400)
	change(resource.SuiteStopTrial, "", "admin-one", 1, 2, 200)
	mcpResolve("alpha")
	if got := resolve("old-trial"); got.Version != version("beta", 2) {
		t.Fatalf("stopped trial changed admitted target: %+v", got)
	}
	changedPermissions := SuiteBindInput{Capability: presalesCapability, Action: resource.SuiteTrial,
		InstallationID: alpha3, ExpectedRevision: 2, TrialUntil: deadline}
	call(FuncSuiteBind, changedPermissions, "admin", 409)
	permissionsPreview := decodeSuiteHTTP[SuiteBindPreview](t, call(FuncSuitePreflightBind, changedPermissions, "admin", 200))
	if !slices.Contains(permissionsPreview.Change.Reasons, "permissions_changed") || permissionsPreview.Confirmation == "" {
		t.Fatalf("new permissions escaped confirmation: %+v", permissionsPreview)
	}
	changedPermissions.Confirmation = permissionsPreview.Confirmation
	changedCommand := changedPermissions
	changedCommand.CommandID = "different-command"
	call(FuncSuiteBind, changedCommand, "admin", 409)
	call(FuncSuiteBind, changedPermissions, "admin", 200)

	// Independent services and dispatchers compete on the same SQLite binding.
	var wg sync.WaitGroup
	statuses := make(chan int, 2)
	upgrade := SuiteBindInput{Capability: presalesCapability, Action: resource.SuiteUpgrade,
		InstallationID: alpha3, ExpectedRevision: 3}
	var results []string
	managers := []string{"admin", "other-admin"}
	for index, url := range []string{server.URL, other.URL} {
		status, payload, _ := httpFuncRoute(t, url+"/api/func_routes", FuncSuitePreflightBind, upgrade, managers[index])
		if status != http.StatusOK {
			t.Fatalf("upgrade preview: %d %s", status, payload)
		}
		results = append(results, decodeSuiteHTTP[SuiteBindPreview](t, payload).Confirmation)
	}
	for index, url := range []string{server.URL, other.URL} {
		in := upgrade
		in.Confirmation = results[index]
		wg.Go(func() {
			status, _, _ := httpFuncRoute(t, url+"/api/func_routes", FuncSuiteBind, in, managers[index])
			statuses <- status
		})
	}
	wg.Wait()
	first, secondStatus := <-statuses, <-statuses
	if first+secondStatus != http.StatusOK+http.StatusConflict || first == secondStatus {
		t.Fatalf("concurrent upgrades produced %d and %d", first, secondStatus)
	}
	if got, pinned := resolve("two"), resolve("old"); got.Version.Revision != 3 || pinned.Version.Revision != 2 {
		t.Fatalf("live and pinned references after upgrade: %d / %d", got.Version.Revision, pinned.Version.Revision)
	}
	if got := resolve("foreign-reader"); got.Pin != foreignOld.Pin || got.Stage != "formal" {
		t.Fatalf("upgrading shopco changed the other workspace: %+v", got)
	}
	change(resource.SuiteRollback, alpha2, "admin", 4, 0, 200)
	if replayed := decodeSuiteHTTP[resource.SuiteBindingReceipt](t, call(FuncSuiteBind, firstTrial, "admin", 200)); replayed != receipt {
		t.Fatalf("replay returned current state instead of original receipt: %+v", replayed)
	}
	if got := resolve("two"); got.Version.Revision != 2 {
		t.Fatalf("rollback returned %+v", got)
	}
	releaseGrant := AdminGrantInput{WorkspaceID: "shopco", Source: "alpha-channel", PackageID: "customer-service"}
	call(FuncAdminRevoke, releaseGrant, "admin", 200)
	call(FuncSuiteResolve, SuiteResolveInput{Capability: presalesCapability}, "old", 403)
	if got := resolve("old-trial"); got.Version != version("beta", 2) {
		t.Fatalf("revoking alpha changed distinct publisher: %+v", got)
	}
	if got := resolve("foreign-own-pinned"); got.Pin != foreignOld.Pin || got.ManifestRef != foreignOld.ManifestRef {
		t.Fatalf("shopco revocation affected the other workspace's admitted target: %+v", got)
	}
	call(FuncAdminGrant, releaseGrant, "admin", 200)
	call(FuncAdminRevoke, AdminGrantInput{WorkspaceID: "shopco", Source: "wardrobe", PackageID: "womenswear",
		StoreID: "A", TeamID: "two"}, "admin", 200)
	call(FuncSuiteResolve, SuiteResolveInput{Capability: presalesCapability}, "two", 403)
	call(FuncSuiteResolve, SuiteResolveInput{Capability: presalesCapability}, "old", 403)
	mcpResolve("alpha")
	call(FuncAdminRebuildIndex, AdminRebuildIndexInput{}, "admin", 200)
	call(FuncSuiteResolve, SuiteResolveInput{Capability: presalesCapability}, "old", 403)
	mcpResolve("alpha")
	call(FuncSuiteRevoke, SuiteRevokeInput{InstallationID: beta2}, "admin", 403)
	call(FuncSuiteRevoke, SuiteRevokeInput{InstallationID: beta2}, "admin-one", 200)
	call(FuncSuiteResolve, SuiteResolveInput{Capability: presalesCapability}, "old-trial", 403)
	mcpResolve("alpha")
}

func decodeSuiteHTTP[T any](t *testing.T, body []byte) T {
	t.Helper()
	var response T
	if err := json.Unmarshal(body, &response); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
	return response
}
