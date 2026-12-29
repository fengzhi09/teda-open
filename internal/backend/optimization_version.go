package backend

import (
	"context"

	"teda/internal/resource"
	"teda/internal/uiprotocol"
)

// optimizationVersion projects the binding for a selection whose source has already been authorized.
func (s *Service) optimizationVersion(ctx context.Context, source resource.SuiteTarget) uiprotocol.OptimizationVersion {
	if source.Pin.InstallationID == "" || source.PackageDigest == "" {
		return uiprotocol.OptimizationVersion{Status: uiprotocol.OptimizationBaselineUnpinned}
	}
	out := uiprotocol.OptimizationVersion{Status: uiprotocol.OptimizationBindingUnverified}
	caller := resource.Caller{Role: resource.RoleReader, WorkspaceID: s.boardWorkspaceID()}
	scope := bspScope{name: bspWorkspaceScope, caller: caller}
	if source.Scope != caller {
		current, problem := s.bspPresalesScope(caller)
		if problem != nil || current.name == "" || source.Scope != current.caller {
			return out
		}
		scope = current
	}
	if !validBSPVersion(source.Pin.Version) || !validBSPPackage(source.Manifest.Source, source.Manifest.PackageID) {
		return out
	}
	version := bspVersion(source.Pin.Version)
	out.Baseline, out.BaselinePackage = &version, bspPackage(source.Manifest)
	res, err := openBSPInventoryResources(ctx, s.boardBuiltinsResourceDir())
	if err != nil {
		return out
	}
	defer res.Close()
	binding, resolved := s.projectBSPBinding(ctx, res, scope, source.Pin.Version.Entry)
	if scope.name == bspStoreTeamScope {
		current, problem := s.bspPresalesScope(caller)
		if problem != nil || current != scope {
			return uiprotocol.OptimizationVersion{Status: uiprotocol.OptimizationBindingUnverified}
		}
	}
	out.CurrentBinding = &binding
	if resolved == nil {
		return out
	}
	out.Status = uiprotocol.OptimizationAwaitingCandidate
	if resolved.Pin != source.Pin || resolved.PackageDigest != source.PackageDigest {
		out.Status = uiprotocol.OptimizationMissingComparableReplay
	}
	return out
}
