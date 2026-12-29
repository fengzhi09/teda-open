package resource

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// SuiteRelease locates a verified suite manifest and its package digest.
type SuiteRelease struct {
	Version       SuiteVersionRef `json:"version"`
	ManifestRef   Ref             `json:"manifest_ref"`
	PackageDigest string          `json:"package_digest"`
	Access        SuiteAccess     `json:"access"`
}

// SuiteDetail is the release identity with its verified manifest.
type SuiteDetail struct {
	SuiteRelease
	Manifest SuiteManifest `json:"manifest"`
	Terms    SuiteTerms    `json:"terms"`
}

// SuitePackageCheck restricts access further using the host's token or target binding.
type SuitePackageCheck func(Ref) error

type SuiteListRequest struct {
	PublisherID string            `json:"publisher_id,omitempty"`
	SuiteID     string            `json:"suite_id,omitempty"`
	Allow       SuitePackageCheck `json:"-"`
}

type SuiteInspectRequest struct {
	Version SuiteVersionRef   `json:"version"`
	Source  string            `json:"source,omitempty"`
	Allow   SuitePackageCheck `json:"-"`
}

type suiteQueryer interface {
	queryRower
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

const suiteReleaseSelect = `
	SELECT r.publisher_id, r.suite_id, r.suite_revision, r.entry,
	       r.source, r.package_id, r.package_revision, r.rel_path, r.sha256, reg.manifest_digest, k.suite_access
	FROM suite_releases r
	JOIN registered_revisions reg ON reg.source = r.source AND reg.package_id = r.package_id AND reg.revision = r.package_revision
	JOIN suite_release_keys k ON k.publisher_id = r.publisher_id AND k.suite_id = r.suite_id AND k.suite_revision = r.suite_revision
		AND k.package_id = r.package_id AND k.package_digest = reg.manifest_digest
`

func scanSuiteRelease(rows *sql.Rows) (SuiteRelease, error) {
	var r SuiteRelease
	v := &r.Version
	ref := &r.ManifestRef
	err := rows.Scan(&v.PublisherID, &v.SuiteID, &v.Revision, &v.Entry,
		&ref.Source, &ref.PackageID, &ref.Revision, &ref.RelPath, &ref.SHA256, &r.PackageDigest, &r.Access)
	return r, err
}

// ListSuites returns only releases the current caller can access.
func (s *Service) ListSuites(ctx context.Context, caller Caller, req SuiteListRequest) ([]SuiteRelease, error) {
	if err := requireWorkspace(caller); err != nil {
		return nil, err
	}
	out := []SuiteRelease{}
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		list, err := querySuiteReleases(ctx, tx, `WHERE (? = '' OR r.publisher_id = ?) AND (? = '' OR r.suite_id = ?)
			ORDER BY r.publisher_id, r.suite_id, r.suite_revision DESC, r.entry, r.source`,
			req.PublisherID, req.PublisherID, req.SuiteID, req.SuiteID)
		if err != nil {
			return err
		}
		for _, release := range list {
			err := checkSuitePackage(ctx, tx, caller, release.ManifestRef, req.Allow)
			switch {
			case err == nil:
				out = append(out, release)
			case errors.Is(err, ErrForbidden), errors.Is(err, ErrDisabled), errors.Is(err, ErrNotFound):
			default:
				return err
			}
		}
		return nil
	})
	return out, err
}

// InspectSuite reads one verified manifest without creating an installation or binding.
func (s *Service) InspectSuite(ctx context.Context, caller Caller, req SuiteInspectRequest) (*SuiteDetail, error) {
	if err := requireWorkspace(caller); err != nil {
		return nil, err
	}
	var detail *SuiteDetail
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		var err error
		detail, err = s.inspectSuite(ctx, tx, caller, req)
		return err
	})
	return detail, err
}

func querySuiteReleases(ctx context.Context, q suiteQueryer, where string, args ...any) ([]SuiteRelease, error) {
	rows, err := q.QueryContext(ctx, suiteReleaseSelect+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var releases []SuiteRelease
	for rows.Next() {
		r, err := scanSuiteRelease(rows)
		if err != nil {
			return nil, err
		}
		releases = append(releases, r)
	}
	return releases, rows.Err()
}

func (s *Service) inspectSuite(ctx context.Context, q suiteQueryer, caller Caller, req SuiteInspectRequest) (*SuiteDetail, error) {
	v := req.Version
	if err := validateSuiteVersion(v); err != nil {
		return nil, err
	}
	releases, err := querySuiteReleases(ctx, q, `WHERE r.publisher_id = ? AND r.suite_id = ?
		AND r.suite_revision = ? AND r.entry = ? AND (? = '' OR r.source = ?) ORDER BY r.source`,
		v.PublisherID, v.SuiteID, v.Revision, v.Entry, req.Source, req.Source)
	if err != nil {
		return nil, err
	}
	failure := ErrNotFound
	for _, release := range releases {
		if err := checkSuitePackage(ctx, q, caller, release.ManifestRef, req.Allow); err != nil {
			if errors.Is(err, ErrForbidden) || errors.Is(err, ErrDisabled) {
				failure = err
				continue
			}
			return nil, err
		}
		data, err := s.readSuiteFile(ctx, q, release.ManifestRef)
		if err != nil {
			return nil, err
		}
		m, err := parseSuite(newScannedFile(release.ManifestRef.RelPath, data))
		if err != nil {
			return nil, err
		}
		if m.version != v {
			return nil, ErrDigestMismatch
		}
		return &SuiteDetail{SuiteRelease: release, Manifest: m.manifest}, nil
	}
	return nil, failure
}

func checkSuitePackage(ctx context.Context, q queryRower, caller Caller, ref Ref, allow SuitePackageCheck) error {
	if allow != nil {
		if err := allow(ref); err != nil {
			return err
		}
	}
	var enabled bool
	err := q.QueryRowContext(ctx, `SELECT enabled FROM active_revisions WHERE source = ? AND package_id = ?`,
		ref.Source, ref.PackageID).Scan(&enabled)
	if err != nil {
		return mapNoRows(err)
	}
	if !enabled {
		return ErrDisabled
	}
	return checkPackageGrant(ctx, q, caller, ref)
}

func (s *Service) verifySuitePackages(ctx context.Context, q queryRower, manifest Ref, deps []SuiteResolvedDependency) error {
	refs := []Ref{manifest}
	for _, dep := range deps {
		refs = append(refs, dep.Ref)
	}
	checked := make(map[revKey]bool, len(refs))
	for _, ref := range refs {
		key := revKey{source: ref.Source, packageID: ref.PackageID, revision: ref.Revision}
		if checked[key] {
			continue
		}
		checked[key] = true
		reg := registeredRev{key: key}
		err := q.QueryRowContext(ctx, `SELECT storage_rel_dir, manifest_digest FROM registered_revisions
			WHERE source = ? AND package_id = ? AND revision = ?`, key.source, key.packageID, key.revision).
			Scan(&reg.storageRelDir, &reg.manifestDigest)
		if err != nil {
			return mapNoRows(err)
		}
		if _, err := s.readRegisteredPackage(reg); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) readSuiteFile(ctx context.Context, q queryRower, ref Ref) ([]byte, error) {
	var dir, digest string
	err := q.QueryRowContext(ctx, `SELECT reg.storage_rel_dir, f.sha256
		FROM registered_revisions reg
		JOIN revisions r ON r.source = reg.source AND r.package_id = reg.package_id AND r.revision = reg.revision
			AND r.manifest_digest = reg.manifest_digest
		JOIN revision_files f ON f.source = reg.source AND f.package_id = reg.package_id AND f.revision = reg.revision
		WHERE reg.source = ? AND reg.package_id = ? AND reg.revision = ? AND f.rel_path = ?`,
		ref.Source, ref.PackageID, ref.Revision, ref.RelPath).Scan(&dir, &digest)
	if err != nil {
		return nil, mapNoRows(err)
	}
	if ref.SHA256 != "" && ref.SHA256 != digest {
		return nil, ErrDigestMismatch
	}
	if err := ensureNoSymlinkInChain(s.packagesDir, dir); err != nil {
		return nil, safeDiskErr(err, "磁盘包目录", "")
	}
	root := filepath.Join(s.packagesDir, filepath.FromSlash(dir))
	if err := ensureNoSymlinkInChain(root, ref.RelPath); err != nil {
		return nil, safeDiskErr(err, "磁盘资源文件", "")
	}
	data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(ref.RelPath)))
	if err != nil {
		return nil, safeDiskErr(err, "磁盘资源文件", "")
	}
	if sha256Hex(data) != digest {
		return nil, ErrDigestMismatch
	}
	return data, nil
}

func (s *Service) resolveSuiteDependency(ctx context.Context, q suiteQueryer, caller Caller, dep SuiteDependency, allow SuitePackageCheck) (Ref, error) {
	ref := Ref{Source: dep.Source, PackageID: dep.Package, Revision: dep.Revision}
	if err := checkSuitePackage(ctx, q, caller, ref, allow); err != nil {
		return Ref{}, err
	}
	err := q.QueryRowContext(ctx, `SELECT rel_path, sha256 FROM revision_entries WHERE source = ? AND package_id = ? AND revision = ? AND entry = ?`,
		dep.Source, dep.Package, dep.Revision, dep.Entry).Scan(&ref.RelPath, &ref.SHA256)
	if errors.Is(err, sql.ErrNoRows) {
		// Databases created before revision_entries can still supply declared entries.
		reg := registeredRev{key: dep.key()}
		err = q.QueryRowContext(ctx, `SELECT storage_rel_dir, manifest_digest FROM registered_revisions
			WHERE source = ? AND package_id = ? AND revision = ?`, dep.Source, dep.Package, dep.Revision).
			Scan(&reg.storageRelDir, &reg.manifestDigest)
		if err != nil {
			return Ref{}, mapNoRows(err)
		}
		pkg, err := s.readRegisteredPackage(reg)
		if err != nil {
			return Ref{}, err
		}
		entry, exists := pkg.Entries[dep.Entry]
		if !exists {
			return Ref{}, fmt.Errorf("%w: 依赖入口 %s 缺失", ErrNotFound, dep.Entry)
		}
		ref.RelPath, ref.SHA256 = entry.RelPath, entry.SHA256
	} else if err != nil {
		return Ref{}, err
	}
	if err := validateDependencyFile(dep, scannedFile{SHA256: ref.SHA256}, true); err != nil {
		return Ref{}, err
	}
	if _, err := s.readSuiteFile(ctx, q, ref); err != nil {
		return Ref{}, err
	}
	return ref, nil
}
