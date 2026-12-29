package resource

import (
	"context"
	"crypto/sha256"
)

// An explicit denial shadows a matching grant at the same or a broader scope.
const effectivePackageGrant = `
	g.granted = 1 AND g.store_id IN ('', ?) AND g.brand_id IN ('', ?) AND g.team_id IN ('', ?)
	AND NOT EXISTS (
		SELECT 1 FROM workspace_grants d
		WHERE d.workspace_id = g.workspace_id AND d.source = g.source AND d.package_id = g.package_id
		  AND d.granted = 0
		  AND d.store_id IN ('', ?) AND d.brand_id IN ('', ?) AND d.team_id IN ('', ?)
		  AND (g.store_id = '' OR d.store_id = g.store_id)
		  AND (g.brand_id = '' OR d.brand_id = g.brand_id)
		  AND (g.team_id = '' OR d.team_id = g.team_id)
	)`

func checkPackageGrant(ctx context.Context, q queryRower, caller Caller, ref Ref) error {
	var granted bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(
		SELECT 1 FROM workspace_grants g
		WHERE g.workspace_id = ? AND g.source = ? AND g.package_id = ? AND `+effectivePackageGrant+`
	)`, caller.WorkspaceID, ref.Source, ref.PackageID,
		caller.StoreID, caller.BrandID, caller.TeamID, caller.StoreID, caller.BrandID, caller.TeamID).Scan(&granted)
	if err != nil {
		return err
	}
	if !granted {
		return ErrForbidden
	}
	return nil
}

// WorkspaceGrantStamp 固定工作区共享资源的当前授权登记和生效修订。
// 撤销后重新授予或停用后重新启用都会改变标识。
func (s *Service) WorkspaceGrantStamp(ctx context.Context, caller Caller, ref Ref) ([32]byte, error) {
	if caller.WorkspaceID == "" || caller.StoreID != "" || caller.BrandID != "" || caller.TeamID != "" {
		return [32]byte{}, ErrForbidden
	}
	var grantUpdate, revisionUpdate string
	err := s.db.QueryRowContext(ctx, `
		SELECT g.updated_at, a.updated_at
		FROM workspace_grants g
		JOIN active_revisions a ON a.source = g.source AND a.package_id = g.package_id
		JOIN registered_revisions r ON r.source = a.source AND r.package_id = a.package_id AND r.revision = a.active_revision
		WHERE g.workspace_id = ? AND g.store_id = '' AND g.brand_id = '' AND g.team_id = '' AND g.granted = 1
		  AND a.source = ? AND a.package_id = ? AND a.active_revision = ? AND a.enabled = 1 AND r.manifest_digest = ?`,
		caller.WorkspaceID, ref.Source, ref.PackageID, ref.Revision, ref.SHA256,
	).Scan(&grantUpdate, &revisionUpdate)
	if err != nil {
		return [32]byte{}, mapNoRows(err)
	}
	return sha256.Sum256([]byte(grantUpdate + "\x00" + revisionUpdate)), nil
}
