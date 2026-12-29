package backend

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"teda/internal/builtins"
	"teda/internal/goalbook"
	"teda/internal/presales"
	"teda/internal/resource"
	"teda/internal/suitebilling"
	"teda/internal/suiterun"
	"teda/internal/uiprotocol"
)

func presalesQuoteManifest(d goalbook.Delivery) (presalesDeliveryManifestView, bool) {
	if d.Kind != "presales_draft" || (d.Status != goalbook.DeliveryReady && d.Status != goalbook.DeliveryDraft) {
		return presalesDeliveryManifestView{}, false
	}
	m, ok := parsePresalesDeliveryManifest(d)
	if !ok || m.Synthetic || m.Store == "" || m.Team == "" || m.Source == "" ||
		m.SourceRevision == "" || m.SourceRevision != d.SourceRevision ||
		m.SourceDigest == "" || m.SourceDigest != d.SourceDigest {
		return presalesDeliveryManifestView{}, false
	}
	return m, true
}

func presalesQuoteItems(d goalbook.Delivery) []uiprotocol.PresalesQuoteItem {
	m, ok := presalesQuoteManifest(d)
	if !ok {
		return nil
	}
	return m.Items
}

func (s *Service) presalesQuote(ctx context.Context, args uiprotocol.PresalesQuoteArgs) (uiprotocol.PresalesQuoteOut, *uiprotocol.Problem) {
	var out uiprotocol.PresalesQuoteOut
	if prob := guardInstance(s.instanceID, args.ExpectedBackendInstanceID); prob != nil {
		return out, prob
	}
	if channel := clientChannelOf(ctx); channel != "native" && channel != "web" {
		return out, presalesQuoteDenied()
	}
	if s.isClosed() || s.workspaceIdentity().ReadOnly || len(s.cfg.AllowFiles) > 0 {
		return out, presalesQuoteUnavailable()
	}
	if strings.TrimSpace(args.GoalID) == "" || args.GoalRevision == 0 ||
		strings.TrimSpace(args.DeliveryID) == "" || strings.TrimSpace(args.SKU) == "" {
		return out, problem(uiprotocol.CodeInvalidArgument, "请选择目标修订、草稿和商品。", false)
	}

	workspaceID := s.boardWorkspaceID()
	g, err := goalbook.ReadWorkspaceGoal(s.boardStateBaseDir(), workspaceID, args.GoalID, s.cfg.BoardOptions...)
	if err != nil {
		return out, boardProblem(err)
	}
	if g.Revision != args.GoalRevision {
		return out, errBoardRevisionMismatch()
	}
	d, ok := latestPresalesDelivery(g)
	if !ok || d.ID != args.DeliveryID || g.Suite == nil || g.Suite.SuiteID != builtins.SuiteCustomerServiceID ||
		g.Status == goalbook.GoalCanceled {
		return out, presalesQuoteDenied()
	}
	m, ok := presalesQuoteManifest(*d)
	if !ok || !slices.ContainsFunc(m.Items, func(item uiprotocol.PresalesQuoteItem) bool { return item.SKU == args.SKU }) {
		return out, presalesQuoteDenied()
	}
	if presales.PlatformStoreID(m.Store) {
		scopeState, prob := s.loadPresalesGoalDemandStateReadOnly()
		if prob != nil {
			return out, presalesQuoteUnavailable()
		}
		if source := scopeState.Sources[g.ID]; source.Store != m.Store || source.Team != m.Team {
			return out, presalesQuoteDenied()
		}
	}
	state, prob := s.loadPresalesStateReadOnly()
	if prob != nil {
		return out, presalesQuoteUnavailable()
	}
	if state.Mode != uiprotocol.PresalesModeFormal || state.ActiveStore != m.Store || state.ActiveTeam != m.Team {
		return out, presalesQuoteDenied()
	}

	res, err := resource.OpenReadOnly(ctx, s.boardBuiltinsResourceDir())
	if err != nil {
		return out, presalesQuoteUnavailable()
	}
	defer res.Close()
	caller := resource.Caller{Role: resource.RoleReader, WorkspaceID: workspaceID, StoreID: m.Store, TeamID: m.Team}
	if prob := s.checkPresalesQuoteSuite(ctx, res, caller, *d); prob != nil {
		return out, prob
	}
	if prob := s.checkPresalesQuoteBilling(ctx, workspaceID, g, *d); prob != nil {
		return out, prob
	}
	store, err := s.openPresalesLocalStoreService(res, nil)
	if err != nil {
		return out, presalesQuoteUnavailable()
	}
	snapshot, err := store.ReadPublishedStore(ctx, m.Store, m.Team)
	if errors.Is(err, presales.ErrForbidden) || errors.Is(err, presales.ErrStoreScope) {
		return out, presalesQuoteDenied()
	}
	if err != nil {
		return out, presalesQuoteUnavailable()
	}
	if strconv.Itoa(snapshot.Revision) != m.SourceRevision || snapshot.SourceDigest != m.SourceDigest || snapshot.Source != m.Source {
		return out, problem(uiprotocol.CodeConflict, "商品资料修订已变化，请核对当前草稿。", false)
	}

	latest, err := goalbook.ReadWorkspaceGoal(s.boardStateBaseDir(), workspaceID, g.ID, s.cfg.BoardOptions...)
	if err != nil {
		return out, boardProblem(err)
	}
	if latest.Revision != g.Revision {
		return out, errBoardRevisionMismatch()
	}
	return readPresalesQuote(snapshot, args, workspaceID, d.SuiteTarget.Scope.BrandID, s.presalesNow().UTC())
}

func (s *Service) checkPresalesQuoteBilling(ctx context.Context, workspaceID string, g goalbook.Goal, d goalbook.Delivery) *uiprotocol.Problem {
	ledger := s.cfg.SuiteBilling
	if ledger == nil {
		return nil
	}
	missing := func() *uiprotocol.Problem {
		return problem(uiprotocol.CodeConflict, "该草稿缺少匹配的账本受理和验收记录，无法读取当前报价。", false)
	}
	run, ok := findGoalRun(g, d.RunID)
	if !ok || d.InvocationID == "" || run.InvocationID != d.InvocationID || run.Kind != uiprotocol.SuiteCustomerServiceID ||
		run.SuiteTarget != d.SuiteTarget || run.ContextDigest == "" {
		return missing()
	}
	call, err := ledger.Lookup(ctx, workspaceID, d.InvocationID)
	if errors.Is(err, suitebilling.ErrNotFound) {
		return missing()
	}
	if err != nil {
		return suiteBillingProblem(err)
	}
	target := d.SuiteTarget.Pin.Version
	if d.SuiteTarget.Pin.InstallationID == "" {
		target = presalesBillableEntry
		if legacyBillingEntry(call.Request.Target, target) {
			target = call.Request.Target
		}
	}
	if call.Request.Target != target || call.Request.Selection != d.SuiteTarget || call.Request.InputDigest != run.ContextDigest ||
		call.Evidence != presalesVerificationEvidence(d.ID, d.SourceRevision) {
		return missing()
	}
	if err := ledger.CheckVerifiedResult(ctx, call.Request); err != nil {
		return suiteBillingProblem(err)
	}
	return nil
}

func (s *Service) checkPresalesQuoteSuite(ctx context.Context, res *resource.Service, caller resource.Caller, d goalbook.Delivery) *uiprotocol.Problem {
	pin := d.SuiteTarget
	if pin.Pin.InstallationID != "" {
		if pin.Scope.Role != resource.RoleReader || pin.Scope.WorkspaceID != caller.WorkspaceID ||
			pin.Scope.StoreID != caller.StoreID || pin.Scope.TeamID != caller.TeamID {
			return presalesQuoteDenied()
		}
		req := resource.SuiteResolveRequest{
			Capability: presalesSuiteHandler.version.Entry, Pin: &pin.Pin, BusinessBindings: presalesSuiteHandler.grants,
		}
		if s.cfg.SuiteBilling != nil {
			req.CheckEntitlement = s.cfg.SuiteBilling.CheckEntitlement
		}
		resolved, err := res.ResolveSuite(ctx, pin.Scope, req)
		if err != nil {
			return suiteTargetProblem(err)
		}
		if resolved.ManifestRef != pin.Manifest || resolved.PackageDigest != pin.PackageDigest {
			return suiteTargetProblem(resource.ErrDigestMismatch)
		}
		isBuiltin := resolved.Version == presalesBillableEntry && resolved.ManifestRef.Source == builtins.SourceBuiltin &&
			resolved.ManifestRef.PackageID == builtins.SuiteManifestPackageID(builtins.PackageCustomerService) &&
			resolved.ManifestRef.Revision == presalesBillableEntry.Revision
		if !isBuiltin {
			registration, prob := s.authorizePresalesDelegate(ctx, pin.Scope, resolved)
			if prob != nil {
				return prob
			}
			if pin.Handler != registration.Handler || pin.Execute != registration.Execute || pin.Verify != registration.Verify {
				return suiteTargetProblem(resource.ErrDigestMismatch)
			}
		}
		dependency, industryDigest, err := verifyBusinessSuiteDependencies(ctx, res, pin.Scope, req, resolved, pin.Dependency.Ref, !isBuiltin)
		if err != nil {
			return suiteTargetProblem(err)
		}
		if dependency != pin.Dependency || industryDigest != pin.IndustryDigest {
			return suiteTargetProblem(resource.ErrDigestMismatch)
		}
		if isBuiltin {
			return nil
		}
		// ResolveSuite already verifies the execution dependency.
		if _, err := res.Fetch(ctx, pin.Scope, resource.FetchRequest{Ref: pin.Verify, ExpectedDigest: pin.Verify.SHA256}); err != nil {
			return suiteTargetProblem(err)
		}
		return nil
	}

	items, err := res.Search(ctx, caller, resource.SearchRequest{
		Source: builtins.SourceBuiltin, PackageID: builtins.PackageCustomerService,
	})
	if err != nil {
		return suiteTargetProblem(err)
	}
	if len(items) == 0 {
		return presalesQuoteDenied()
	}
	if strconv.Itoa(items[0].Ref.Revision) != d.SuiteRevision {
		return suiteTargetProblem(resource.ErrRevisionConflict)
	}
	return nil
}

func readPresalesQuote(snapshot presales.StoreSnapshot, args uiprotocol.PresalesQuoteArgs, workspaceID, brand string, now time.Time) (uiprotocol.PresalesQuoteOut, *uiprotocol.Problem) {
	var out uiprotocol.PresalesQuoteOut
	m := snapshot.Material
	if !now.Before(m.ExpiresAt) {
		return out, problem(uiprotocol.CodeSnapshotExpired, "商品资料已过有效期，报价待核实。", false)
	}
	index := slices.IndexFunc(m.Products, func(row presales.StoreProduct) bool {
		return row.SKU == args.SKU && row.Store == snapshot.Store && (brand == "" || row.Brand == brand)
	})
	if index < 0 {
		return out, presalesQuoteDenied()
	}
	item := m.Products[index]
	if item.Stock != nil && *item.Stock == 0 {
		return out, problem(uiprotocol.CodeEvidenceUnavailable, "该商品目前缺货，报价待核实。", false)
	}
	if !item.OnSale || item.Stock == nil || item.PriceFen == nil || item.CollectedAt.After(now) {
		return out, problem(uiprotocol.CodeEvidenceUnavailable, "该商品缺少目前可用的报价。", false)
	}
	return uiprotocol.PresalesQuoteOut{
		WorkspaceID: workspaceID, GoalID: args.GoalID, GoalRevision: args.GoalRevision,
		DeliveryID: args.DeliveryID, Store: snapshot.Store, Team: m.Team, Brand: brand, SKU: item.SKU,
		Price: suiterun.FormatMoneyFen(item.Currency, *item.PriceFen), Source: sanitizeDisplayLabel(item.Source, snapshot.Source),
		Revision: snapshot.Revision, CollectedAt: item.CollectedAt, ExpiresAt: m.ExpiresAt, CheckedAt: now,
	}, nil
}

func presalesQuoteUnavailable() *uiprotocol.Problem {
	return problem(uiprotocol.CodeDependencyUnavailable, "无法读取已发布的商品资料，报价待核实。", true)
}

func presalesQuoteDenied() *uiprotocol.Problem {
	return problem(uiprotocol.CodeAccessDenied, "当前目标、店铺或套件未获报价读取授权，或原授权已失效。", false)
}
