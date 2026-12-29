package backend

import (
	"context"
	"errors"
	"slices"

	"teda/internal/builtins"
	"teda/internal/resource"
	"teda/internal/suitebilling"
	"teda/internal/uiprotocol"
)

type builtinSuiteHandler struct {
	version resource.SuiteVersionRef
	suiteID string
	execute string
	verify  string
	grants  []string
}

var codingSuiteHandler = builtinSuiteHandler{
	version: codingBillableEntry, suiteID: builtins.SuiteCodingID,
	execute: "coding.execute.json", verify: "coding.verify.json",
	grants: []string{"workspace.read_granted@1", "context.read_granted@1", "verification.trusted@1", "permission.current@1"},
}

var presalesSuiteHandler = builtinSuiteHandler{
	version: presalesBillableEntry, suiteID: builtins.SuiteCustomerServiceID,
	verify: "customer-service/review.md",
	grants: []string{"store.catalog", "store.availability", "brand.guide", "team.wording"},
}

func (s *Service) resolveBusinessSuite(ctx context.Context, cat *builtins.Catalog, caller resource.Caller, handler builtinSuiteHandler, prior resource.SuiteTarget) (resource.SuiteTarget, *uiprotocol.Problem) {
	req := resource.SuiteResolveRequest{Capability: handler.version.Entry, BusinessBindings: handler.grants}
	if s.cfg.SuiteBilling != nil {
		req.CheckEntitlement = s.cfg.SuiteBilling.CheckEntitlement
	}
	if prior.Pin.InstallationID != "" {
		if caller.WorkspaceID != prior.Scope.WorkspaceID || caller.StoreID != prior.Scope.StoreID ||
			caller.TeamID != prior.Scope.TeamID || (prior.Scope.BrandID != "" && caller.BrandID != prior.Scope.BrandID) {
			return resource.SuiteTarget{}, suiteTargetProblem(resource.ErrForbidden)
		}
		caller, req.Pin = prior.Scope, &prior.Pin
	}
	resolved, err := cat.Service().ResolveSuite(ctx, caller, req)
	if errors.Is(err, resource.ErrSuiteUnbound) && req.Pin == nil && caller.BrandID != "" {
		caller.BrandID = ""
		resolved, err = cat.Service().ResolveSuite(ctx, caller, req)
	}
	if errors.Is(err, resource.ErrSuiteUnbound) && req.Pin == nil {
		return resource.SuiteTarget{}, nil
	}
	if err != nil {
		return resource.SuiteTarget{}, suiteTargetProblem(err)
	}

	pkg, _ := builtins.PackageID(handler.suiteID)
	builtin := resolved.Version == handler.version && resolved.ManifestRef.Source == builtins.SourceBuiltin &&
		resolved.ManifestRef.PackageID == builtins.SuiteManifestPackageID(pkg) && resolved.ManifestRef.Revision == handler.version.Revision
	var registration *PresalesSuiteRegistration
	if !builtin {
		if handler.version != presalesBillableEntry {
			return resource.SuiteTarget{}, problem(uiprotocol.CodeCapabilityUnavailable, "已选套件版本没有受信宿主执行和验收登记。", false)
		}
		var prob *uiprotocol.Problem
		registration, prob = s.authorizePresalesDelegate(ctx, caller, resolved)
		if prob != nil {
			return resource.SuiteTarget{}, prob
		}
	}
	docs, err := cat.ListDocs(ctx, handler.suiteID)
	if err != nil {
		return resource.SuiteTarget{}, suiteTargetProblem(err)
	}
	idx := slices.IndexFunc(docs, func(doc builtins.SuiteDocs) bool {
		return doc.Revision == handler.version.Revision && doc.PackageID == pkg
	})
	if idx == -1 {
		return resource.SuiteTarget{}, suiteTargetProblem(resource.ErrForbidden)
	}
	doc := docs[idx]
	entryRef, err := fetchBuiltinSuiteFile(ctx, cat, doc, doc.EntryPath)
	if err != nil {
		return resource.SuiteTarget{}, suiteTargetProblem(err)
	}
	dep, industryDigest, err := verifyBusinessSuiteDependencies(ctx, cat.Service(), caller, req, resolved, entryRef, registration != nil)
	if err != nil {
		return resource.SuiteTarget{}, suiteTargetProblem(err)
	}
	execute := entryRef
	if handler.execute != "" {
		execute, err = fetchBuiltinSuiteFile(ctx, cat, doc, handler.execute)
		if err != nil {
			return resource.SuiteTarget{}, suiteTargetProblem(err)
		}
	}
	verify, err := fetchBuiltinSuiteFile(ctx, cat, doc, handler.verify)
	if err != nil {
		return resource.SuiteTarget{}, suiteTargetProblem(err)
	}
	selected := resource.SuiteTarget{
		Pin: resolved.Pin, Scope: caller, Manifest: resolved.ManifestRef, PackageDigest: resolved.PackageDigest,
		Dependency: dep, IndustryDigest: industryDigest, Execute: execute, Verify: verify,
		Stage: resolved.Stage, BindingRevision: resolved.BindingRevision,
	}
	if registration != nil {
		if execute != registration.Execute || verify != registration.Verify {
			return resource.SuiteTarget{}, suiteTargetProblem(resource.ErrDigestMismatch)
		}
		selected.Handler = registration.Handler
	}
	if req.Pin != nil {
		selected.Stage, selected.BindingRevision = prior.Stage, prior.BindingRevision
		if selected != prior {
			return resource.SuiteTarget{}, suiteTargetProblem(resource.ErrDigestMismatch)
		}
	}
	return selected, nil
}

func fetchBuiltinSuiteFile(ctx context.Context, cat *builtins.Catalog, doc builtins.SuiteDocs, path string) (resource.Ref, error) {
	i := slices.IndexFunc(doc.Docs, func(entry builtins.DocEntry) bool { return entry.RelPath == path })
	if i < 0 {
		return resource.Ref{}, resource.ErrNotFound
	}
	result, err := cat.FetchFile(ctx, doc.SuiteID, doc.Revision, path, doc.Docs[i].SHA256)
	if err != nil {
		return resource.Ref{}, err
	}
	return result.Ref, nil
}

func suiteTargetProblem(err error) *uiprotocol.Problem {
	switch {
	case errors.Is(err, resource.ErrForbidden), errors.Is(err, resource.ErrDisabled), errors.Is(err, suitebilling.ErrDenied):
		return problem(uiprotocol.CodeAccessDenied, "选定的套件安装、资料或商业权益已失效。", false)
	case errors.Is(err, resource.ErrNotFound), errors.Is(err, resource.ErrRevisionConflict), errors.Is(err, resource.ErrDigestMismatch):
		return problem(uiprotocol.CodeConflict, "选定的套件安装或固定资源不可用，请核对绑定与发布修订。", false)
	default:
		return problem(uiprotocol.CodeDependencyUnavailable, "无法核对选定的套件安装。", true)
	}
}

func (s *Service) resolveCodingBusinessSuite(ctx context.Context, prior resource.SuiteTarget) (resource.SuiteTarget, *uiprotocol.Problem) {
	cat, err := builtins.Open(ctx, s.boardBuiltinsResourceDir(), s.boardWorkspaceID())
	if err != nil {
		return resource.SuiteTarget{}, suiteTargetProblem(err)
	}
	defer cat.Close()
	return s.resolveBusinessSuite(ctx, cat, cat.Caller(), codingSuiteHandler, prior)
}

func (s *Service) recheckCodingBusinessSuite(ctx context.Context, selected resource.SuiteTarget) *uiprotocol.Problem {
	if selected.Pin.InstallationID == "" {
		return nil
	}
	_, prob := s.resolveCodingBusinessSuite(ctx, selected)
	return prob
}
