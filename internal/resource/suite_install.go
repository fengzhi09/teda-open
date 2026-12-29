package resource

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"time"
)

// SuiteInstallation records a release and configuration in a business scope.
type SuiteInstallation struct {
	ID             string          `json:"id"`
	Version        SuiteVersionRef `json:"version"`
	Source         string          `json:"source"`
	PackageDigest  string          `json:"package_digest"`
	ConfigRevision string          `json:"config_revision,omitempty"`
	StoreID        string          `json:"store_id,omitempty"`
	BrandID        string          `json:"brand_id,omitempty"`
	TeamID         string          `json:"team_id,omitempty"`
}

// SuiteEntitlementCheck verifies the host's entitlement for the selected provider.
type SuiteEntitlementCheck func(context.Context, Caller, SuiteKey) error

type SuiteInstallRequest struct {
	SuiteInspectRequest
	ConfigRevision   string                `json:"config_revision,omitempty"`
	CheckEntitlement SuiteEntitlementCheck `json:"-"`
	ReadTerms        SuiteTermsLookup      `json:"-"`
	Review           SuiteChangeReview     `json:"-"`
}

type SuiteInstallPreview struct {
	SuiteDetail
	Dependencies []SuiteResolvedDependency `json:"dependencies"`
	Change       SuiteChangePlan           `json:"change"`
	Confirmation string                    `json:"confirmation,omitempty"`
}

// PreflightSuiteInstall checks a release, its live rights, and all fixed dependencies.
func (s *Service) PreflightSuiteInstall(ctx context.Context, caller Caller, req SuiteInstallRequest) (*SuiteInstallPreview, error) {
	if err := requireSuiteAdmin(caller); err != nil {
		return nil, err
	}
	var out *SuiteInstallPreview
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		var err error
		out, err = s.checkSuiteInstall(ctx, tx, caller, req)
		return err
	})
	return out, err
}

func (s *Service) checkSuiteInstall(ctx context.Context, q suiteQueryer, caller Caller, req SuiteInstallRequest) (*SuiteInstallPreview, error) {
	detail, err := s.inspectSuite(ctx, q, caller, req.SuiteInspectRequest)
	if err != nil {
		return nil, err
	}
	refs, err := s.suiteDependencyRefs(ctx, q, caller, detail, req.Allow)
	if err != nil {
		return nil, err
	}
	if err := s.verifySuitePackages(ctx, q, detail.ManifestRef, refs); err != nil {
		return nil, err
	}
	plan, err := suiteChangePlan(ctx, caller, "install", detail, refs, req.ConfigRevision, req.ReadTerms)
	if err != nil {
		return nil, err
	}
	return &SuiteInstallPreview{SuiteDetail: *detail, Dependencies: refs, Change: plan}, nil
}

type SuiteResolvedDependency struct {
	Kind  string `json:"kind"`
	Entry string `json:"entry"`
	Ref   Ref    `json:"ref"`
}

// SuitePin preserves an admitted installation across binding changes.
type SuitePin struct {
	InstallationID string          `json:"installation_id"`
	Version        SuiteVersionRef `json:"version"`
}

// SuiteResolution returns one business target and its currently authorized dependencies.
type SuiteResolution struct {
	SuiteDetail
	Pin             SuitePin                  `json:"pin"`
	BindingRevision int                       `json:"binding_revision"`
	Stage           string                    `json:"stage"`
	Dependencies    []SuiteResolvedDependency `json:"dependencies"`
	LastChange      *SuiteBindingChange       `json:"-"`
}

// SuiteResolveRequest resolves a business capability or resumes a pin from the trusted host.
type SuiteResolveRequest struct {
	Capability       string                `json:"capability"`
	Pin              *SuitePin             `json:"-"`
	Allow            SuitePackageCheck     `json:"-"`
	BusinessBindings []string              `json:"-"`
	CheckEntitlement SuiteEntitlementCheck `json:"-"`
	ReadLastChange   bool                  `json:"-"`
}

// InstallSuite records an experiment in the caller's scope for later enablement.
func (s *Service) InstallSuite(ctx context.Context, caller Caller, req SuiteInstallRequest) (*SuiteInstallation, error) {
	if err := requireSuiteAdmin(caller); err != nil {
		return nil, err
	}
	var installed *SuiteInstallation
	err := s.withSuiteWrite(ctx, func(tx *sql.Tx) error {
		detail, err := s.checkSuiteInstall(ctx, tx, caller, req)
		if err != nil {
			return err
		}
		if err := reviewSuiteChange(detail.Change, req.Review); err != nil {
			return err
		}
		if err := checkSuiteEntitlement(ctx, caller, detail.SuiteRelease, req.CheckEntitlement); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO suite_installations
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT DO NOTHING`,
			newReceiptID(), caller.WorkspaceID, caller.StoreID, caller.BrandID, caller.TeamID,
			req.Version.PublisherID, req.Version.SuiteID, req.Version.Revision, req.Version.Entry,
			detail.ManifestRef.Source, detail.PackageDigest, req.ConfigRevision)
		if err != nil {
			return err
		}
		installed, err = scanInstallation(tx.QueryRowContext(ctx, installationSelect+`
			WHERE workspace_id = ? AND store_id = ? AND brand_id = ? AND team_id = ?
			  AND publisher_id = ? AND suite_id = ? AND suite_revision = ? AND entry = ? AND source = ? AND config_revision = ?`,
			caller.WorkspaceID, caller.StoreID, caller.BrandID, caller.TeamID, req.Version.PublisherID, req.Version.SuiteID,
			req.Version.Revision, req.Version.Entry, detail.ManifestRef.Source, req.ConfigRevision))
		if err != nil {
			return err
		}
		installed, err = suiteInstallation(ctx, tx, caller, installed.ID)
		return err
	})
	return installed, err
}

func requireSuiteAdmin(caller Caller) error {
	if err := requireAdmin(caller); err != nil {
		return err
	}
	return requireWorkspace(caller)
}

func checkSuiteEntitlement(ctx context.Context, caller Caller, release SuiteRelease, check SuiteEntitlementCheck) error {
	if release.Access == SuiteAccessPublic {
		return nil
	}
	if release.Access != SuiteAccessEntitled || check == nil {
		return ErrForbidden
	}
	return check(ctx, caller, release.Version.SuiteKey)
}

const installationSelect = `SELECT id, store_id, brand_id, team_id, publisher_id, suite_id, suite_revision, entry,
	source, package_digest, config_revision FROM suite_installations`

func scanInstallation(row *sql.Row) (*SuiteInstallation, error) {
	var i SuiteInstallation
	err := row.Scan(&i.ID, &i.StoreID, &i.BrandID, &i.TeamID, &i.Version.PublisherID, &i.Version.SuiteID,
		&i.Version.Revision, &i.Version.Entry, &i.Source, &i.PackageDigest, &i.ConfigRevision)
	if err != nil {
		return nil, mapNoRows(err)
	}
	return &i, nil
}

func suiteInstallation(ctx context.Context, q queryRower, caller Caller, id string) (*SuiteInstallation, error) {
	i, err := scanInstallation(q.QueryRowContext(ctx, installationSelect+` WHERE workspace_id = ? AND id = ?`,
		caller.WorkspaceID, id))
	if err != nil {
		return nil, err
	}
	if i.StoreID != caller.StoreID || i.BrandID != caller.BrandID || (i.TeamID != "" && i.TeamID != caller.TeamID) {
		return nil, ErrForbidden
	}
	revoked, err := suiteInstallationRevoked(ctx, q, id)
	if err != nil {
		return nil, err
	}
	if revoked {
		return nil, ErrForbidden
	}
	return i, nil
}

func suiteInstallationRevoked(ctx context.Context, q queryRower, id string) (bool, error) {
	if id == "" {
		return false, nil
	}
	count, err := queryCount(ctx, q, `SELECT COUNT(*) FROM suite_installation_revocations WHERE installation_id = ?`, id)
	return count > 0, err
}

// RevokeSuiteInstallation closes an installation without changing its history.
func (s *Service) RevokeSuiteInstallation(ctx context.Context, caller Caller, id string) error {
	if err := requireSuiteAdmin(caller); err != nil {
		return err
	}
	return s.withSuiteWrite(ctx, func(tx *sql.Tx) error {
		i, err := scanInstallation(tx.QueryRowContext(ctx, installationSelect+` WHERE workspace_id = ? AND id = ?`,
			caller.WorkspaceID, id))
		if err != nil {
			return err
		}
		if i.StoreID != caller.StoreID || i.BrandID != caller.BrandID || i.TeamID != caller.TeamID {
			return ErrForbidden
		}
		_, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO suite_installation_revocations VALUES (?, ?)`,
			id, time.Now().UTC().Format(time.RFC3339Nano))
		return err
	})
}

func (s *Service) verifyInstallation(ctx context.Context, q suiteQueryer, caller Caller, i *SuiteInstallation, allow SuitePackageCheck) (*SuiteDetail, []SuiteResolvedDependency, error) {
	d, err := s.inspectSuite(ctx, q, caller, SuiteInspectRequest{Version: i.Version, Source: i.Source, Allow: allow})
	if err != nil {
		return nil, nil, err
	}
	if d.PackageDigest != i.PackageDigest {
		return nil, nil, ErrDigestMismatch
	}
	refs, err := s.suiteDependencyRefs(ctx, q, caller, d, allow)
	return d, refs, err
}

func (s *Service) suiteDependencyRefs(ctx context.Context, q suiteQueryer, caller Caller, detail *SuiteDetail, allow SuitePackageCheck) ([]SuiteResolvedDependency, error) {
	refs := make([]SuiteResolvedDependency, 0, len(detail.Manifest.Requires))
	for _, dep := range detail.Manifest.Requires {
		ref, err := s.resolveSuiteDependency(ctx, q, caller, dep, allow)
		if err != nil {
			return nil, err
		}
		refs = append(refs, SuiteResolvedDependency{Kind: dep.Kind, Entry: dep.Entry, Ref: ref})
	}
	return refs, nil
}

// ResolveSuite uses the live business binding or an admitted pin and rechecks all access.
func (s *Service) ResolveSuite(ctx context.Context, caller Caller, req SuiteResolveRequest) (*SuiteResolution, error) {
	if err := requireWorkspace(caller); err != nil {
		return nil, err
	}
	if err := validateIdentifier(req.Capability, "capability"); err != nil {
		return nil, err
	}
	var out *SuiteResolution
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		id, stage, revision, err := resolveSuiteBinding(ctx, tx, caller, req)
		if err != nil {
			return err
		}
		i, err := suiteInstallation(ctx, tx, caller, id)
		if err != nil {
			return err
		}
		if i.Version.Entry != req.Capability || (req.Pin != nil && i.Version != req.Pin.Version) {
			return ErrRevisionConflict
		}
		d, refs, err := s.verifyInstallation(ctx, tx, caller, i, req.Allow)
		if err != nil {
			return err
		}
		if err := checkSuiteEntitlement(ctx, caller, d.SuiteRelease, req.CheckEntitlement); err != nil {
			return err
		}
		for _, needed := range d.Manifest.Bindings {
			if !slices.Contains(req.BusinessBindings, needed) {
				return fmt.Errorf("%w: 缺少宿主授权的业务绑定 %s", ErrForbidden, needed)
			}
		}
		var change *SuiteBindingChange
		if req.ReadLastChange && req.Pin == nil {
			change, err = readSuiteBindingChange(ctx, tx, caller, i, stage, revision)
			if err != nil {
				return err
			}
		}
		out = &SuiteResolution{SuiteDetail: *d, Pin: SuitePin{InstallationID: i.ID, Version: i.Version},
			BindingRevision: revision, Stage: stage, Dependencies: refs, LastChange: change}
		return nil
	})
	return out, err
}

func (s *Service) withSuiteWrite(ctx context.Context, fn func(*sql.Tx) error) error {
	return s.withTx(ctx, func(tx *sql.Tx) error {
		// Lock before reading current or inherited state across dispatcher processes.
		if _, err := tx.ExecContext(ctx, `UPDATE suite_bindings SET revision = revision WHERE 0`); err != nil {
			return err
		}
		return fn(tx)
	})
}

// FetchSuiteDependency reads a single admitted dependency without promoting its package revision.
func (s *Service) FetchSuiteDependency(ctx context.Context, caller Caller, suite SuiteResolveRequest, req FetchRequest) (*FetchResult, error) {
	resolved, err := s.ResolveSuite(ctx, caller, suite)
	if err != nil {
		return nil, err
	}
	for _, dep := range resolved.Dependencies {
		ref := dep.Ref
		if req.Ref.Source == ref.Source && req.Ref.PackageID == ref.PackageID && req.Ref.Revision == ref.Revision &&
			req.Ref.RelPath == ref.RelPath && req.Ref.SectionID == "" {
			if req.ExpectedDigest != "" && req.ExpectedDigest != ref.SHA256 {
				return nil, ErrDigestMismatch
			}
			req.Ref = ref
			req.ExpectedDigest = ref.SHA256
			return s.fetch(ctx, caller, req, true, false)
		}
	}
	return nil, ErrForbidden
}
