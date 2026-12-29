package resource

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
)

// SuiteDependencyLoader locates one exact dependency in host-controlled sources.
type SuiteDependencyLoader func(context.Context, SuiteDependency) (SuiteImportSource, error)

// SuiteImportSource provides managed bytes and the publisher verified by the host.
type SuiteImportSource struct {
	FS          fs.FS
	SubDir      string
	Dir         string
	PublisherID string
	Access      SuiteAccess
}

type plannedImport struct {
	request ImportRequest
	pkg     *parsedPackage
}

func validateSuitePublisher(req ImportRequest, pkg *parsedPackage) error {
	if (req.ExpectedPackageID != "" && pkg.Manifest.ID != req.ExpectedPackageID) ||
		(req.ExpectedPackageRevision > 0 && pkg.Manifest.Revision != req.ExpectedPackageRevision) {
		return fmt.Errorf("%w: 来源不包含已登记的包修订", ErrRevisionConflict)
	}
	if req.SuiteAccess != "" && req.SuiteAccess != SuiteAccessPublic && req.SuiteAccess != SuiteAccessEntitled {
		return fmt.Errorf("%w: 未知的套件权益策略", ErrInvalidArgument)
	}
	for _, suite := range pkg.Suites {
		if suite.version.PublisherID != req.PublisherID {
			return fmt.Errorf("%w: 来源 %s 未获准发布 %s 的套件", ErrForbidden, req.Source, suite.version.PublisherID)
		}
	}
	return nil
}

func validateDependencyFile(dep SuiteDependency, f scannedFile, exists bool) error {
	if !exists {
		return fmt.Errorf("%w: 依赖 %s/%s@%d 未登记入口 %s", ErrNotFound, dep.Source, dep.Package, dep.Revision, dep.Entry)
	}
	if dep.SHA256 != "" && !strings.EqualFold(dep.SHA256, f.SHA256) {
		return fmt.Errorf("%w: 依赖 %s/%s@%d 的入口 %s 摘要不符", ErrDigestMismatch, dep.Source, dep.Package, dep.Revision, dep.Entry)
	}
	return nil
}

func (s *Service) readRegisteredPackage(reg registeredRev) (*parsedPackage, error) {
	if err := ensureNoSymlinkInChain(s.packagesDir, reg.storageRelDir); err != nil {
		return nil, safeDiskErr(err, "磁盘依赖目录", "")
	}
	pkg, err := scanPackageFromDisk(filepath.Join(s.packagesDir, filepath.FromSlash(reg.storageRelDir)))
	if err != nil {
		return nil, safeDiskErr(err, "磁盘依赖文件", "")
	}
	if pkg.ManifestDigest != reg.manifestDigest {
		return nil, ErrDigestMismatch
	}
	return pkg, nil
}

func (s *Service) planDependencies(ctx context.Context, caller Caller, req ImportRequest, root *parsedPackage) ([]plannedImport, error) {
	if err := validateSuitePublisher(req, root); err != nil {
		return nil, err
	}
	rootKey := revKey{source: req.Source, packageID: root.Manifest.ID, revision: root.Manifest.Revision}
	pkgs := map[revKey]*parsedPackage{rootKey: root}
	path := map[revKey]bool{rootKey: true}
	var planned []plannedImport
	var visit func(*parsedPackage, revKey) error
	visit = func(pkg *parsedPackage, parent revKey) error {
		for _, suite := range pkg.Suites {
			for _, dep := range suite.manifest.Requires {
				key := dep.key()
				if path[key] && key != parent {
					return fmt.Errorf("%w: 套件依赖成环", ErrInvalidManifest)
				}
				dependency, err := s.findImportDependency(ctx, caller, req, dep, pkgs[key])
				if err != nil {
					return err
				}
				if dependency == nil {
					continue
				}
				pkgs[key] = dependency.pkg
				path[key] = true
				if err := visit(dependency.pkg, key); err != nil {
					return err
				}
				delete(path, key)
				planned = append(planned, *dependency)
			}
		}
		return nil
	}
	if err := visit(root, rootKey); err != nil {
		return nil, err
	}
	return planned, nil
}

func (s *Service) findImportDependency(ctx context.Context, caller Caller, req ImportRequest, dep SuiteDependency, known *parsedPackage) (*plannedImport, error) {
	check := func(pkg *parsedPackage) error {
		f, ok := pkg.Entries[dep.Entry]
		return validateDependencyFile(dep, f, ok)
	}
	if known != nil {
		return nil, check(known)
	}
	reg, err := s.getRegisteredRevision(ctx, dep.Source, dep.Package, dep.Revision)
	if err == nil {
		pkg, err := s.readRegisteredPackage(reg)
		if err != nil {
			return nil, err
		}
		return nil, check(pkg)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if req.LoadDependency == nil {
		return nil, fmt.Errorf("%w: 缺少精确依赖 %s/%s@%d", ErrNotFound, dep.Source, dep.Package, dep.Revision)
	}
	src, err := req.LoadDependency(ctx, dep)
	if err != nil {
		return nil, err
	}
	var pkg *parsedPackage
	if src.FS != nil {
		pkg, err = s.loadFSPackage(caller, dep.Source, src.FS, src.SubDir)
	} else {
		pkg, err = s.loadDiskPackage(caller, dep.Source, src.Dir)
	}
	if err != nil {
		return nil, err
	}
	if pkg.Manifest.ID != dep.Package || pkg.Manifest.Revision != dep.Revision {
		return nil, fmt.Errorf("%w: 导入来源未提供精确依赖 %s/%s@%d", ErrNotFound, dep.Source, dep.Package, dep.Revision)
	}
	child := ImportRequest{Source: dep.Source, PublisherID: src.PublisherID, SuiteAccess: src.Access}
	if err := validateSuitePublisher(child, pkg); err != nil {
		return nil, err
	}
	if err := check(pkg); err != nil {
		return nil, err
	}
	return &plannedImport{request: child, pkg: pkg}, nil
}

func suiteAccess(req ImportRequest) SuiteAccess {
	if req.SuiteAccess == "" {
		return SuiteAccessEntitled
	}
	return req.SuiteAccess
}

func (s *Service) suiteImportConflict(ctx context.Context, req ImportRequest, pkg *parsedPackage) (bool, error) {
	for _, suite := range pkg.Suites {
		v := suite.version
		conflicts, err := queryCount(ctx, s.db, `SELECT COUNT(*) FROM suite_release_keys
			WHERE publisher_id = ? AND suite_id = ? AND suite_revision = ?
			  AND (package_id <> ? OR package_digest <> ? OR suite_access <> ?)`,
			v.PublisherID, v.SuiteID, v.Revision, pkg.Manifest.ID, pkg.ManifestDigest, suiteAccess(req))
		if err != nil || conflicts > 0 {
			return conflicts > 0, err
		}
	}
	return false, nil
}

func persistSuiteAuthority(ctx context.Context, tx *sql.Tx, req ImportRequest, pkg *parsedPackage) error {
	access := suiteAccess(req)
	for _, suite := range pkg.Suites {
		v := suite.version
		_, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO suite_release_keys
			(publisher_id, suite_id, suite_revision, package_id, package_digest, suite_access) VALUES (?, ?, ?, ?, ?, ?)`,
			v.PublisherID, v.SuiteID, v.Revision, pkg.Manifest.ID, pkg.ManifestDigest, access)
		if err != nil {
			return err
		}
		var id, digest string
		var storedAccess SuiteAccess
		err = tx.QueryRowContext(ctx, `SELECT package_id, package_digest, suite_access FROM suite_release_keys
			WHERE publisher_id = ? AND suite_id = ? AND suite_revision = ?`,
			v.PublisherID, v.SuiteID, v.Revision).Scan(&id, &digest, &storedAccess)
		if err != nil {
			return err
		}
		if id != pkg.Manifest.ID || digest != pkg.ManifestDigest || storedAccess != access {
			return fmt.Errorf("%w: %s/%s@%d 已登记不同内容", ErrRevisionConflict, v.PublisherID, v.SuiteID, v.Revision)
		}
	}
	return nil
}

func insertSuiteIndex(ctx context.Context, tx *sql.Tx, source string, pkg *parsedPackage) error {
	for id, f := range pkg.Entries {
		if _, err := tx.ExecContext(ctx, `INSERT INTO revision_entries VALUES (?, ?, ?, ?, ?, ?)`,
			source, pkg.Manifest.ID, pkg.Manifest.Revision, id, f.RelPath, f.SHA256); err != nil {
			return err
		}
	}
	for _, suite := range pkg.Suites {
		v := suite.version
		if _, err := tx.ExecContext(ctx, `INSERT INTO suite_releases VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			v.PublisherID, v.SuiteID, v.Revision, v.Entry, source, pkg.Manifest.ID, pkg.Manifest.Revision, suite.file.RelPath, suite.file.SHA256); err != nil {
			return err
		}
		for index, dep := range suite.manifest.Requires {
			if _, err := tx.ExecContext(ctx, `INSERT INTO suite_dependencies VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				v.PublisherID, v.SuiteID, v.Revision, v.Entry, source, index,
				dep.Kind, dep.Source, dep.Package, dep.Revision, dep.Entry, dep.SHA256); err != nil {
				return err
			}
		}
	}
	return nil
}

func checkSuiteAuthority(ctx context.Context, q queryRower, pkg *parsedPackage) error {
	for _, suite := range pkg.Suites {
		v := suite.version
		count, err := queryCount(ctx, q, `SELECT COUNT(*) FROM suite_release_keys
			WHERE publisher_id = ? AND suite_id = ? AND suite_revision = ? AND package_id = ? AND package_digest = ?`,
			v.PublisherID, v.SuiteID, v.Revision, pkg.Manifest.ID, pkg.ManifestDigest)
		if err != nil {
			return err
		}
		if count == 0 {
			return fmt.Errorf("%w: 套件 %s/%s@%d 缺少已验证的发布登记", ErrForbidden, v.PublisherID, v.SuiteID, v.Revision)
		}
	}
	return nil
}
