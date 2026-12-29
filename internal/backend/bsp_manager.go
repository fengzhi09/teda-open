package backend

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"teda/internal/builtins"
	"teda/internal/goalbook"
	"teda/internal/resource"
	"teda/internal/suitebilling"
	"teda/internal/uiprotocol"
)

const (
	bspCatalogLimit    = 60
	bspTargetLimit     = 80
	bspDependencyLimit = 24
	bspWorkspaceScope  = "workspace"
	bspStoreTeamScope  = "store_team"
)

type bspScope struct {
	name   string
	caller resource.Caller
}

func (s *Service) bspInventory(ctx context.Context, workspaceID string) (uiprotocol.BSPInventory, *uiprotocol.Problem) {
	if !validWorkspaceID(workspaceID) || workspaceID != s.boardWorkspaceID() || len(s.cfg.AllowFiles) > 0 {
		return uiprotocol.BSPInventory{}, problem(uiprotocol.CodeAccessDenied, "套件管理器仅供当前获准的工程查看。", false)
	}
	if s.isClosed() {
		return uiprotocol.BSPInventory{}, problem(uiprotocol.CodeInvalidState, "后台已关闭。", false)
	}
	out := uiprotocol.BSPInventory{
		WorkspaceID: workspaceID, CatalogStatus: uiprotocol.BSPInventoryUninitialized, TargetsStatus: uiprotocol.BSPInventoryUninitialized,
		Presets: bspPresets(), Releases: []uiprotocol.BSPRelease{}, Bindings: []uiprotocol.BSPBinding{}, Targets: []uiprotocol.BSPTarget{},
	}
	if s.cfg.WorkspaceMode == WorkspaceModeLegacyMultiProject || len(s.cfg.LegacyWorkspaceProbes) > 0 {
		out.CatalogStatus, out.TargetsStatus = uiprotocol.BSPInventoryUnverified, uiprotocol.BSPInventoryUnverified
		return out, nil
	}

	res, err := openBSPInventoryResources(ctx, s.boardBuiltinsResourceDir())
	switch {
	case err == nil:
		defer res.Close()
		out.CatalogStatus = uiprotocol.BSPInventoryAvailable
	case !errors.Is(err, os.ErrNotExist):
		out.CatalogStatus = uiprotocol.BSPInventoryUnverified
	}
	workspace := bspScope{name: bspWorkspaceScope, caller: resource.Caller{Role: resource.RoleReader, WorkspaceID: workspaceID}}
	scopes := []bspScope{workspace}
	if res != nil {
		if current, prob := s.bspPresalesScope(workspace.caller); prob != nil {
			out.CatalogStatus = uiprotocol.BSPInventoryUnverified
		} else if current.name != "" {
			scopes = append(scopes, current)
		}
		for _, scope := range scopes {
			s.projectBSPCatalog(ctx, res, scope, &out)
		}
	}

	refs, truncated, err := goalbook.ReadWorkspaceSuiteReferences(s.boardStateBaseDir(), workspaceID, bspTargetLimit, s.cfg.BoardOptions...)
	switch {
	case err == nil:
		out.TargetsStatus = uiprotocol.BSPInventoryAvailable
		out.Truncated = out.Truncated || truncated
		for _, ref := range refs {
			out.Targets = append(out.Targets, s.projectBSPTarget(ctx, res, scopes, ref))
		}
	case !errors.Is(err, os.ErrNotExist):
		out.TargetsStatus = uiprotocol.BSPInventoryUnverified
	}
	if err := ctx.Err(); err != nil {
		return uiprotocol.BSPInventory{}, mapError(ctx, err, "无法读取当前工程的套件状态。")
	}
	if len(scopes) == 2 {
		current, prob := s.bspPresalesScope(workspace.caller)
		if prob != nil || current != scopes[1] {
			return uiprotocol.BSPInventory{}, problem(uiprotocol.CodeConflict, "当前店铺或团队范围已变更，请重新读取套件状态。", true)
		}
	}
	return out, nil
}

func (s *Service) bspPresalesScope(caller resource.Caller) (bspScope, *uiprotocol.Problem) {
	info, err := os.Lstat(s.presalesStateDir())
	if errors.Is(err, os.ErrNotExist) {
		return bspScope{}, nil
	}
	if err != nil || !info.IsDir() {
		return bspScope{}, problem(uiprotocol.CodeAccessDenied, "无法核实当前工程的售前资料范围。", false)
	}
	current, prob := s.loadPresalesStateReadOnly()
	if prob != nil || current.Mode != uiprotocol.PresalesModeFormal {
		return bspScope{}, prob
	}
	if !validPresalesRegistryID(current.ActiveStore) || !validPresalesRegistryID(current.ActiveTeam) {
		return bspScope{}, problem(uiprotocol.CodeInvalidState, "无法核实当前店铺或团队范围。", false)
	}
	caller.StoreID, caller.TeamID = current.ActiveStore, current.ActiveTeam
	return bspScope{name: bspStoreTeamScope, caller: caller}, nil
}

func openBSPInventoryResources(ctx context.Context, dir string) (*resource.Service, error) {
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, resource.ErrPathUnsafe
	}
	info, err = os.Lstat(filepath.Join(dir, "relations.db"))
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, resource.ErrPathUnsafe
	}
	return resource.OpenReadOnly(ctx, dir)
}

func bspPresets() []uiprotocol.BSPRelease {
	out := make([]uiprotocol.BSPRelease, 0, len(builtinBoardSuites))
	for _, handler := range []builtinSuiteHandler{codingSuiteHandler, presalesSuiteHandler} {
		v := handler.version
		pkgID, _ := builtins.PackageID(handler.suiteID)
		board, _ := lookupBuiltinSuite(handler.suiteID, strconv.Itoa(v.Revision))
		execution, verification := "执行图", "独立验收图"
		if handler.version == presalesSuiteHandler.version {
			execution, verification = "售前流程", "售前复核"
		}
		out = append(out, uiprotocol.BSPRelease{
			BSPVersion: bspVersion(v), Name: board.Name, Execution: execution, Verification: verification,
			Package: &uiprotocol.BSPPackage{Source: builtins.SourceBuiltin, PackageID: builtins.SuiteManifestPackageID(pkgID), PackageRevision: v.Revision},
			Dependencies: []uiprotocol.BSPDependency{{Kind: "profession", Entry: "document", Package: uiprotocol.BSPPackage{
				Source: builtins.SourceBuiltin, PackageID: pkgID, PackageRevision: v.Revision,
			}}},
		})
	}
	return out
}

func (s *Service) projectBSPCatalog(ctx context.Context, res *resource.Service, scope bspScope, out *uiprotocol.BSPInventory) {
	rows, err := res.ListSuites(ctx, scope.caller, resource.SuiteListRequest{})
	if err != nil {
		out.CatalogStatus = uiprotocol.BSPInventoryUnverified
		return
	}
	entries := make(map[string]bool)
	for _, preset := range out.Presets {
		if scope.name == bspWorkspaceScope || preset.Entry == presalesSuiteHandler.version.Entry {
			entries[preset.Entry] = true
		}
	}
	for _, row := range rows {
		if !validBSPVersion(row.Version) || !validBSPPackage(row.ManifestRef.Source, row.ManifestRef.PackageID) {
			continue
		}
		if err := s.checkBSPReleaseAccess(ctx, scope.caller, row); err != nil {
			if !errors.Is(err, suitebilling.ErrDenied) && !errors.Is(err, resource.ErrForbidden) {
				out.CatalogStatus = uiprotocol.BSPInventoryUnverified
			}
			continue
		}
		if len(out.Releases) >= bspCatalogLimit {
			out.Truncated = true
			break
		}
		detail, err := res.InspectSuite(ctx, scope.caller, resource.SuiteInspectRequest{Version: row.Version, Source: row.ManifestRef.Source})
		if err != nil {
			out.CatalogStatus = uiprotocol.BSPInventoryUnverified
			continue
		}
		entries[detail.Version.Entry] = true
		out.Releases = append(out.Releases, projectBSPRelease(ctx, res, scope, *detail, out))
	}
	for _, entry := range slices.Sorted(maps.Keys(entries)) {
		binding, _ := s.projectBSPBinding(ctx, res, scope, entry)
		out.Bindings = append(out.Bindings, binding)
	}
}

func (s *Service) checkBSPReleaseAccess(ctx context.Context, caller resource.Caller, row resource.SuiteRelease) error {
	if row.Access == resource.SuiteAccessPublic {
		return nil
	}
	if row.Access == resource.SuiteAccessEntitled && s.cfg.SuiteBilling != nil {
		return s.cfg.SuiteBilling.CheckEntitlement(ctx, caller, row.Version.SuiteKey)
	}
	return resource.ErrForbidden
}

func projectBSPRelease(ctx context.Context, res *resource.Service, scope bspScope, detail resource.SuiteDetail, out *uiprotocol.BSPInventory) uiprotocol.BSPRelease {
	release := uiprotocol.BSPRelease{
		BSPVersion: bspVersion(detail.Version), Scope: scope.name, Access: string(detail.Access),
		Package: bspPackage(detail.ManifestRef), Industry: bspCategory(detail.Manifest.AppliesTo["industry"]),
		Profession: bspCategory(detail.Manifest.AppliesTo["profession"]),
	}
	if detail.Manifest.Harness != "" {
		release.Execution = "清单声明执行入口"
	}
	if len(detail.Manifest.Verify.Checks)+len(detail.Manifest.Verify.Evidence) > 0 {
		release.Verification = "清单声明验收要求"
	}
	for _, preset := range out.Presets {
		if preset.BSPVersion == release.BSPVersion && *preset.Package == *release.Package {
			release.Name, release.Execution, release.Verification = preset.Name, preset.Execution, preset.Verification
			break
		}
	}
	deps := detail.Manifest.Requires
	if len(deps) > bspDependencyLimit {
		deps = deps[:bspDependencyLimit]
		out.Truncated = true
	}
	visible, err := res.VisibleSuiteDependencies(ctx, scope.caller, deps)
	if err != nil {
		out.CatalogStatus = uiprotocol.BSPInventoryUnverified
	}
	for _, dep := range visible {
		if validBSPCategory(dep.Entry) && validBSPPackage(dep.Source, dep.Package) {
			release.Dependencies = append(release.Dependencies, uiprotocol.BSPDependency{
				Kind: dep.Kind, Entry: dep.Entry, Package: uiprotocol.BSPPackage{Source: dep.Source, PackageID: dep.Package, PackageRevision: dep.Revision},
			})
		}
	}
	return release
}

func (s *Service) bspResolveRequest(scope bspScope, entry string) resource.SuiteResolveRequest {
	req := resource.SuiteResolveRequest{Capability: entry}
	if s.cfg.SuiteBilling != nil {
		req.CheckEntitlement = s.cfg.SuiteBilling.CheckEntitlement
	}
	switch {
	case entry == codingSuiteHandler.version.Entry && scope.name == bspWorkspaceScope:
		req.BusinessBindings = codingSuiteHandler.grants
	case entry == presalesSuiteHandler.version.Entry && scope.name == bspStoreTeamScope:
		req.BusinessBindings = presalesSuiteHandler.grants
	}
	return req
}

func (s *Service) projectBSPBinding(ctx context.Context, res *resource.Service, scope bspScope, entry string) (uiprotocol.BSPBinding, *resource.SuiteResolution) {
	out := uiprotocol.BSPBinding{Entry: entry, Scope: scope.name, Status: uiprotocol.BSPBindingUnverified}
	req := s.bspResolveRequest(scope, entry)
	req.ReadLastChange = true
	resolved, err := res.ResolveSuite(ctx, scope.caller, req)
	if errors.Is(err, resource.ErrSuiteUnbound) {
		out.Status = uiprotocol.BSPBindingUnbound
	}
	if err != nil || !validBSPVersion(resolved.Version) || !validBSPPackage(resolved.ManifestRef.Source, resolved.ManifestRef.PackageID) {
		return out, nil
	}
	if resolved.Stage != string(uiprotocol.BSPBindingFormal) && resolved.Stage != string(uiprotocol.BSPBindingTrial) {
		return out, nil
	}
	version := bspVersion(resolved.Version)
	out.Version, out.Status, out.BindingRevision = &version, uiprotocol.BSPBindingState(resolved.Stage), resolved.BindingRevision
	out.Package = bspPackage(resolved.ManifestRef)
	if change := resolved.LastChange; change != nil {
		out.LastChange = &uiprotocol.BSPBindingChange{ReceiptID: change.ReceiptID, Action: string(change.Action)}
	}
	return out, resolved
}

func (s *Service) projectBSPTarget(ctx context.Context, res *resource.Service, scopes []bspScope, ref goalbook.SuiteReference) uiprotocol.BSPTarget {
	out := uiprotocol.BSPTarget{
		GoalID: bspCategory(ref.GoalID), GoalRevision: ref.GoalRevision, RunID: bspCategory(ref.RunID), TaskID: bspCategory(ref.TaskID),
		Status: uiprotocol.BSPTargetUnverified,
	}
	if ref.RunID == "" && ref.GoalStatus != goalbook.GoalCompleted && ref.GoalStatus != goalbook.GoalCanceled {
		out.Status = uiprotocol.BSPTargetSelected
	}
	if ref.Superseded || ref.GoalStatus == goalbook.GoalCompleted || ref.GoalStatus == goalbook.GoalCanceled || (ref.RunID != "" && ref.RunStatus != "running") {
		out.Status = uiprotocol.BSPTargetHistorical
	}
	if ref.Target.Pin.InstallationID == "" {
		out.Version = bspGoalVersion(ref.SuiteID, ref.SuiteRevision)
		return out
	}
	pin := ref.Target
	for _, scope := range scopes {
		if res == nil || scope.caller != pin.Scope || !validBSPVersion(pin.Pin.Version) {
			continue
		}
		req := s.bspResolveRequest(scope, pin.Pin.Version.Entry)
		req.Pin = &pin.Pin
		resolved, err := res.ResolveSuite(ctx, scope.caller, req)
		if err != nil {
			if out.Status == uiprotocol.BSPTargetHistorical {
				s.projectBSPHistoricalPin(ctx, res, scope.caller, pin, &out)
			}
			break
		}
		if resolved.ManifestRef != pin.Manifest || resolved.PackageDigest != pin.PackageDigest ||
			!validBSPPackage(resolved.ManifestRef.Source, resolved.ManifestRef.PackageID) {
			break
		}
		projectBSPPin(&out, pin)
		if slices.Contains(resolved.Dependencies, pin.Dependency) && validBSPCategory(pin.Dependency.Entry) &&
			validBSPPackage(pin.Dependency.Ref.Source, pin.Dependency.Ref.PackageID) {
			out.Dependency = &uiprotocol.BSPDependency{Kind: pin.Dependency.Kind, Entry: pin.Dependency.Entry, Package: *bspPackage(pin.Dependency.Ref)}
		}
		if out.Status == uiprotocol.BSPTargetUnverified && s.hasActiveBSPRun(ctx, ref) {
			out.Status = uiprotocol.BSPTargetInUse
		}
		break
	}
	return out
}

func (s *Service) projectBSPHistoricalPin(ctx context.Context, res *resource.Service, caller resource.Caller, pin resource.SuiteTarget, out *uiprotocol.BSPTarget) {
	detail, err := res.InspectSuite(ctx, caller, resource.SuiteInspectRequest{Version: pin.Pin.Version, Source: pin.Manifest.Source})
	if err == nil && detail.ManifestRef == pin.Manifest && detail.PackageDigest == pin.PackageDigest &&
		validBSPPackage(pin.Manifest.Source, pin.Manifest.PackageID) && s.checkBSPReleaseAccess(ctx, caller, detail.SuiteRelease) == nil {
		projectBSPPin(out, pin)
	}
}

func projectBSPPin(out *uiprotocol.BSPTarget, pin resource.SuiteTarget) {
	out.Version, out.Package, out.BindingRevision = bspVersion(pin.Pin.Version), bspPackage(pin.Manifest), pin.BindingRevision
	if pin.Stage == "trial" || pin.Stage == "formal" {
		out.Stage = pin.Stage
	}
}

func (s *Service) hasActiveBSPRun(ctx context.Context, ref goalbook.SuiteReference) bool {
	if ref.GoalStatus != goalbook.GoalActive || ref.RunStatus != "running" || s.tasks == nil || s.tasks.cfg.Runtime == nil || ref.TaskID == "" {
		return false
	}
	view, err := s.tasks.cfg.Runtime.Get(ctx, ref.TaskID)
	return err == nil && view.ActiveRun != nil && string(view.ActiveRun.Run) == ref.RunID &&
		view.CodingGoalID == ref.GoalID && view.CodingInvocationID == ref.InvocationID && view.CodingSuiteTarget == ref.Target
}

func bspGoalVersion(id, rev string) uiprotocol.BSPVersion {
	publisher, suite, _ := strings.Cut(id, "/")
	if suite == "" {
		publisher, suite = "", publisher
	}
	revision, _ := strconv.Atoi(rev)
	out := uiprotocol.BSPVersion{PublisherID: bspCategory(publisher), SuiteID: bspCategory(suite), SuiteRevision: max(0, revision)}
	for _, version := range []resource.SuiteVersionRef{codingBillableEntry, presalesBillableEntry} {
		if out.PublisherID == version.PublisherID && out.SuiteID == version.SuiteID && revision == version.Revision {
			out.Entry = version.Entry
		}
	}
	return out
}

func bspVersion(version resource.SuiteVersionRef) uiprotocol.BSPVersion {
	return uiprotocol.BSPVersion{
		PublisherID: bspCategory(version.PublisherID), SuiteID: bspCategory(version.SuiteID), SuiteRevision: version.Revision, Entry: bspCategory(version.Entry),
	}
}

func bspPackage(ref resource.Ref) *uiprotocol.BSPPackage {
	return &uiprotocol.BSPPackage{Source: ref.Source, PackageID: ref.PackageID, PackageRevision: ref.Revision}
}

func validBSPVersion(v resource.SuiteVersionRef) bool {
	return v.Revision > 0 && validBSPCategory(v.PublisherID) && validBSPCategory(v.SuiteID) && validBSPCategory(v.Entry)
}

func validBSPPackage(source, packageID string) bool {
	return validBSPCategory(source) && validBSPCategory(packageID)
}

func validBSPCategory(value string) bool {
	return validPresalesRegistryID(value) && !sensitiveID(value) && !strings.ContainsAny(value, ":~?#@%")
}

func bspCategory(value string) string {
	if validBSPCategory(value) {
		return value
	}
	return ""
}
