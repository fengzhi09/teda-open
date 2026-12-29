package backend

import (
	"context"
	"errors"
	"strconv"

	"teda/internal/builtins"
	"teda/internal/goalbook"
	"teda/internal/recall"
	"teda/internal/resource"
	"teda/internal/selection"
	"teda/internal/suitebilling"
	"teda/internal/uiprotocol"
)

const aftersalesExchangeIntent = "aftersales_exchange"

type goalCoverage struct {
	out      uiprotocol.GoalCoverageOut
	dims     uiprotocol.BoardDimensions
	snapshot string
	scope    resource.Caller
}

func coverageResult(status uiprotocol.GoalCoverageStatus, dependency, reason string) goalCoverage {
	return goalCoverage{out: uiprotocol.GoalCoverageOut{Status: status, Reason: reason, Dependency: dependency}}
}

func (c goalCoverage) problem() *uiprotocol.Problem {
	switch c.out.Status {
	case uiprotocol.GoalCoverageNeedsAuthorization:
		return problem(uiprotocol.CodeAccessDenied, c.out.Reason, false)
	case uiprotocol.GoalCoverageConflict:
		return problem(uiprotocol.CodeConflict, c.out.Reason, false)
	case uiprotocol.GoalCoverageDependencyUnavailable:
		return problem(uiprotocol.CodeDependencyUnavailable, c.out.Reason, true)
	default:
		return problem(uiprotocol.CodeCapabilityUnavailable, c.out.Reason, false)
	}
}

func coverageDependencyError(kind string, err error) goalCoverage {
	switch {
	case errors.Is(err, resource.ErrForbidden), errors.Is(err, resource.ErrDisabled), errors.Is(err, suitebilling.ErrDenied), errors.Is(err, recall.ErrAccessDenied):
		return coverageResult(uiprotocol.GoalCoverageNeedsAuthorization, kind, "适用流程或其依赖当前未获授权，请由有权限的负责人核对。")
	case errors.Is(err, resource.ErrRevisionConflict), errors.Is(err, resource.ErrDigestMismatch), errors.Is(err, resource.ErrInvalidManifest), errors.Is(err, recall.ErrSnapshotStale):
		return coverageResult(uiprotocol.GoalCoverageConflict, kind, "已登记流程与固定版本或摘要不符，请由负责人核对原版本。")
	default:
		return coverageResult(uiprotocol.GoalCoverageDependencyUnavailable, kind, "当前无法核验已登记流程的目录或依赖，请由负责人恢复后重试。")
	}
}

func coverageFromSuiteProblem(kind string, p *uiprotocol.Problem) goalCoverage {
	switch p.Code {
	case uiprotocol.CodeAccessDenied:
		return coverageResult(uiprotocol.GoalCoverageNeedsAuthorization, kind, p.Message)
	case uiprotocol.CodeConflict, uiprotocol.CodeRevisionMismatch:
		return coverageResult(uiprotocol.GoalCoverageConflict, kind, p.Message)
	default:
		return coverageResult(uiprotocol.GoalCoverageDependencyUnavailable, kind, p.Message)
	}
}

func (s *Service) reviewGoalCoverage(ctx context.Context, g goalbook.Goal, proposed *uiprotocol.BoardDimensions, explicitPresales bool, live liveSuiteSnapshot, catalogErr error) goalCoverage {
	if catalogErr != nil {
		return coverageDependencyError("catalog", catalogErr)
	}
	dims := uiprotocol.BoardDimensions{}
	if proposed != nil {
		dims = *proposed
	}
	tax, err := selection.DefaultTaxonomy()
	if err != nil {
		return coverageDependencyError("catalog", err)
	}
	if chatGoalDimensionsMixScenes(tax, dims) || (dims.Stage == "presales" && dims.Intent == aftersalesExchangeIntent) {
		return coverageResult(uiprotocol.GoalCoverageConflict, "", "方案里的交付物与业务阶段冲突，请先核对原目标范围。")
	}
	coding := dims.Deliverable == "code_patch" && taxonomyUnder(tax, "intent", dims.Intent, "modify_code")
	presales := dims.Deliverable == "reviewable_reply" && taxonomyUnder(tax, "intent", dims.Intent, "recommend") && dims.Stage != "aftersales"
	if explicitPresales && (coding || dims.Stage == "aftersales" || dims.Intent == aftersalesExchangeIntent) {
		return coverageResult(uiprotocol.GoalCoverageConflict, "", "售前条件与本目标的交付分类冲突，请先核对。")
	}
	presales = presales || explicitPresales
	if g.Suite != nil {
		switch g.Suite.SuiteID {
		case uiprotocol.SuiteCodingID:
			if presales || dims.Stage != "" || dims.DomainObject != "" || (dims.Deliverable != "" && !taxonomyUnder(tax, "deliverable", dims.Deliverable, "code_artifact")) ||
				(dims.Intent != "" && !taxonomyUnder(tax, "intent", dims.Intent, "develop")) {
				return coverageResult(uiprotocol.GoalCoverageConflict, "suite", "方案与原目标已确认的编程流程冲突，请先核对。")
			}
			coding = true
		case uiprotocol.SuiteCustomerServiceID:
			if coding || dims.Stage == "aftersales" || dims.Intent == aftersalesExchangeIntent ||
				(dims.Deliverable != "" && !taxonomyUnder(tax, "deliverable", dims.Deliverable, "reply_artifact")) ||
				(dims.Intent != "" && !taxonomyUnder(tax, "intent", dims.Intent, "consult")) {
				return coverageResult(uiprotocol.GoalCoverageConflict, "suite", "方案与原目标已确认的售前流程冲突，请先核对。")
			}
			presales = true
		default:
			return coverageResult(uiprotocol.GoalCoverageConflict, "suite", "原目标所选流程无法核对，请核实绑定及其固定版本。")
		}
	}
	switch {
	case coding:
		return s.checkReviewedBuiltinCoverage(ctx, g, live, codingSuiteHandler, selection.EntryCodingSuite)
	case presales:
		return s.checkReviewedBuiltinCoverage(ctx, g, live, presalesSuiteHandler, selection.EntryPresalesSuite)
	case boardDimsEmpty(dims):
		return coverageResult(uiprotocol.GoalCoverageUnclassified, "", "当前方案尚未明确可核对的交付分类，可以继续和顾问补全业务要求。")
	case dims.Deliverable != "reviewable_reply" || dims.Intent != aftersalesExchangeIntent || dims.Stage != "aftersales" || dims.DomainObject == "":
		return coverageResult(uiprotocol.GoalCoverageInsufficient, "", "当前分类还不足以确认适用流程，可以继续核对具体场景、对象与期望交付。")
	default:
		return s.checkAftersalesCoverage(ctx, tax, dims, live)
	}
}

func (s *Service) checkReviewedBuiltinCoverage(ctx context.Context, g goalbook.Goal, live liveSuiteSnapshot, handler builtinSuiteHandler, entry string) goalCoverage {
	version := strconv.Itoa(handler.version.Revision)
	if active := live.builtinRevisions[handler.suiteID]; (active != 0 && active != handler.version.Revision) ||
		(g.Suite != nil && g.Suite.SuiteRevision != version) {
		return coverageResult(uiprotocol.GoalCoverageConflict, "suite", "原目标或当前目录的流程版本与受信执行版本不符，请先核对。")
	}
	le, ok := live.entriesByID[entry]
	if !ok {
		return coverageDependencyError("suite", resource.ErrForbidden)
	}
	if g.Suite != nil && g.Suite.Digest != "" && g.Suite.Digest != le.docs.ManifestDigest {
		return coverageDependencyError("suite", resource.ErrDigestMismatch)
	}
	cat, err := builtins.Open(ctx, s.boardBuiltinsResourceDir(), s.boardWorkspaceID())
	if err != nil {
		return coverageDependencyError("catalog", err)
	}
	defer cat.Close()
	caller := cat.Caller()
	release, err := cat.Service().InspectSuite(ctx, caller, resource.SuiteInspectRequest{
		Version: handler.version, Source: builtins.SourceBuiltin,
	})
	if err != nil {
		return coverageDependencyError("suite", err)
	}
	if err := s.checkBSPReleaseAccess(ctx, caller, release.SuiteRelease); err != nil {
		return coverageDependencyError("suite", err)
	}
	if handler.suiteID == uiprotocol.SuiteCustomerServiceID {
		scope, p := s.bspPresalesScope(caller)
		if p != nil {
			return coverageFromSuiteProblem("suite", p)
		}
		if scope.name != "" {
			caller = scope.caller
		}
	}
	if _, p := s.resolveBusinessSuite(ctx, cat, caller, handler, resource.SuiteTarget{}); p != nil {
		return coverageFromSuiteProblem("suite", p)
	}
	if err := verifyBuiltinCoverageFiles(ctx, cat, le.docs); err != nil {
		return coverageDependencyError("suite", err)
	}
	if err := s.verifyPreviewLiveSnapshot(ctx, live); err != nil {
		return coverageDependencyError("catalog", err)
	}
	result := coverageResult(uiprotocol.GoalCoverageCovered, "", "本目标匹配已发布的通用编程流程。")
	if handler.suiteID == uiprotocol.SuiteCustomerServiceID {
		result.out.Reason = "本目标匹配已发布的售前推荐流程，可生成待审回复。"
	}
	result.out.SuiteID, result.out.SuiteRevision = handler.suiteID, version
	return result
}

// A gap is a decision about the release inventory, independent of recommendation recall.
func (s *Service) checkAftersalesCoverage(ctx context.Context, tax *recall.Taxonomy, dims uiprotocol.BoardDimensions, live liveSuiteSnapshot) goalCoverage {
	res, err := openBSPInventoryResources(ctx, s.boardBuiltinsResourceDir())
	if err != nil {
		return coverageDependencyError("catalog", err)
	}
	defer res.Close()
	workspace := resource.Caller{Role: resource.RoleReader, WorkspaceID: s.boardWorkspaceID()}
	caller := workspace
	scope, p := s.bspPresalesScope(workspace)
	if p != nil {
		return coverageFromSuiteProblem("catalog", p)
	}
	var materialSnapshot string
	if scope.name != "" {
		caller = scope.caller
		material, _, err := s.resolvePresalesMaterialWithCatalog(ctx, nil, true)
		if material.ProblemCode == uiprotocol.PresalesProblemRevoked {
			return coverageDependencyError("suite", resource.ErrForbidden)
		}
		if err != nil || !material.Available || material.Store != caller.StoreID || material.Team != caller.TeamID {
			return coverageDependencyError("suite", resource.ErrNotFound)
		}
		materialSnapshot = goalReviewHash(material)
		if len(material.Brands) == 1 {
			caller.BrandID = material.Brands[0]
		}
	}
	rows, err := res.ListSuites(ctx, caller, resource.SuiteListRequest{})
	if err != nil {
		return coverageDependencyError("catalog", err)
	}
	if len(rows) > bspCatalogLimit {
		return coverageResult(uiprotocol.GoalCoverageInsufficient, "catalog", "发布目录超过本次可完整核验的范围，需由负责人进一步核对。")
	}
	var match *resource.SuiteDetail
	var unclassifiedRelease bool
	for _, row := range rows {
		detail, err := res.InspectSuite(ctx, caller, resource.SuiteInspectRequest{Version: row.Version, Source: row.ManifestRef.Source})
		if err != nil {
			return coverageDependencyError("catalog", err)
		}
		matches, classified := classifyAftersalesRelease(tax, detail.Manifest, dims)
		if !classified {
			unclassifiedRelease = true
		}
		if !matches {
			continue
		}
		if err := s.checkBSPReleaseAccess(ctx, caller, row); err != nil {
			return coverageDependencyError("suite", err)
		}
		if match != nil {
			return coverageResult(uiprotocol.GoalCoverageConflict, "suite", "目录中有多个适用发布版本，须由负责人核对生效绑定。")
		}
		match = detail
	}
	if match != nil {
		return s.checkPublishedGapMatch(ctx, res, caller, *match)
	}
	if unclassifiedRelease {
		return coverageResult(uiprotocol.GoalCoverageInsufficient, "catalog", "当前发布目录中有适用范围尚未明确的流程，需要负责人补齐分类后才能确认覆盖。")
	}
	if _, allowed := live.entriesByID[selection.EntryPresalesSuite]; !allowed {
		return coverageResult(uiprotocol.GoalCoverageNeedsAuthorization, "suite", "当前工程没有可用于登记该客服领域维护的授权，请由负责人核对。")
	}
	var grants [][32]byte
	for _, id := range live.entryIDs {
		doc := live.entriesByID[id].docs
		stamp, err := res.WorkspaceGrantStamp(ctx, workspace, resource.Ref{
			Source: doc.Source, PackageID: doc.PackageID, Revision: doc.Revision, SHA256: doc.ManifestDigest,
		})
		if err != nil {
			return coverageDependencyError("catalog", err)
		}
		grants = append(grants, stamp)
	}
	if err := s.verifyPreviewLiveSnapshot(ctx, live); err != nil {
		return coverageDependencyError("catalog", err)
	}
	return goalCoverage{
		out: uiprotocol.GoalCoverageOut{Status: uiprotocol.GoalCoverageMissing, Dependency: "suite",
			Reason: "当前工程的发布目录没有覆盖" + aftersalesScopeLabel(dims) + "场景的适用流程，可以继续咨询。"},
		dims: dims, scope: caller,
		snapshot: goalReviewHash(struct {
			Taxonomy, Catalog, Authorization, Materials string
			Scope                                       resource.Caller
			Releases                                    []resource.SuiteRelease
			Grants                                      [][32]byte
		}{tax.Ref().Revision, live.catalogRev, live.authRev, materialSnapshot, caller, rows, grants}),
	}
}

func classifyAftersalesRelease(tax *recall.Taxonomy, manifest resource.SuiteManifest, dims uiprotocol.BoardDimensions) (matches, classified bool) {
	if manifest.Entry == builtins.CodingCapability || manifest.Entry == builtins.CustomerServiceCapability {
		return false, true
	}
	missingField := false
	for _, dim := range activeBoardDimEntries(dims) {
		declared := manifest.AppliesTo[dim.key]
		if declared == "" {
			missingField = true
			continue
		}
		if _, err := tax.Resolve(dim.key, declared); err != nil {
			missingField = true
			continue
		}
		if !taxonomyUnder(tax, dim.key, dim.value, declared) {
			return false, true
		}
	}
	return !missingField, !missingField
}

func aftersalesScopeLabel(dims uiprotocol.BoardDimensions) string {
	if dims.DomainObject == "dress" {
		return "连衣裙售后换码"
	}
	return "裙装售后换码"
}

func (s *Service) checkPublishedGapMatch(ctx context.Context, res *resource.Service, caller resource.Caller, match resource.SuiteDetail) goalCoverage {
	req := resource.SuiteResolveRequest{Capability: match.Version.Entry}
	if s.cfg.SuiteBilling != nil {
		req.CheckEntitlement = s.cfg.SuiteBilling.CheckEntitlement
	}
	resolved, err := res.ResolveSuite(ctx, caller, req)
	switch {
	case errors.Is(err, resource.ErrSuiteUnbound):
		return coverageResult(uiprotocol.GoalCoverageInsufficient, "suite", "已有适用发布，当前工程还未绑定此流程，请由负责人核对。")
	case err != nil:
		return coverageDependencyError("suite", err)
	case resolved.Version != match.Version:
		return coverageDependencyError("suite", resource.ErrRevisionConflict)
	default:
		return coverageResult(uiprotocol.GoalCoverageDependencyUnavailable, "mcp", "已有适用发布及绑定，还需负责人核对本工程受信工具与验收入口。")
	}
}

func verifyBuiltinCoverageFiles(ctx context.Context, cat *builtins.Catalog, docs builtins.SuiteDocs) error {
	if len(docs.Docs) == 0 {
		return resource.ErrNotFound
	}
	for _, doc := range docs.Docs {
		if _, err := fetchBuiltinSuiteFile(ctx, cat, docs, doc.RelPath); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) prepareReviewedCodingFiles(ctx context.Context, live liveSuiteSnapshot) *uiprotocol.Problem {
	entry, ok := live.entriesByID[selection.EntryCodingSuite]
	if !ok {
		return suiteTargetProblem(resource.ErrForbidden)
	}
	cat, err := builtins.Open(ctx, s.boardBuiltinsResourceDir(), s.boardWorkspaceID())
	if err != nil {
		return suiteTargetProblem(err)
	}
	defer cat.Close()
	if err = verifyBuiltinCoverageFiles(ctx, cat, entry.docs); err == nil {
		return nil
	}
	if !errors.Is(err, resource.ErrNotFound) {
		return suiteTargetProblem(err)
	}
	ref := resource.Ref{Source: entry.docs.Source, PackageID: entry.docs.PackageID, Revision: entry.docs.Revision, SHA256: entry.docs.ManifestDigest}
	if ref.Source != builtins.SourceBuiltin || ref.PackageID != builtins.PackageCodingID || ref.Revision != builtins.SuiteCodingRevision {
		return suiteTargetProblem(resource.ErrRevisionConflict)
	}
	if _, err := cat.Service().WorkspaceGrantStamp(ctx, cat.Caller(), ref); err != nil {
		return suiteTargetProblem(err)
	}
	fsys, err := builtins.PackageFS(uiprotocol.SuiteCodingID)
	if err != nil {
		return suiteTargetProblem(err)
	}
	admin := resource.Caller{Role: resource.RoleAdmin, WorkspaceID: cat.Caller().WorkspaceID}
	// This replays the initial import without enabling the package or changing its registered digest.
	_, err = cat.Service().ImportFromFS(ctx, admin, resource.ImportRequest{
		Source: ref.Source, IdempotencyKey: "builtins:init:" + ref.Source + "/" + ref.PackageID + "@" + strconv.Itoa(ref.Revision),
	}, fsys, ".")
	if err != nil {
		return suiteTargetProblem(err)
	}
	if _, err := cat.Service().WorkspaceGrantStamp(ctx, cat.Caller(), ref); err != nil {
		return suiteTargetProblem(err)
	}
	if err := verifyBuiltinCoverageFiles(ctx, cat, entry.docs); err != nil {
		return suiteTargetProblem(err)
	}
	return nil
}
