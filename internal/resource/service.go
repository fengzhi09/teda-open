package resource

import (
	"cmp"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

const (
	defaultMaxFetchBytes = 64 * 1024
	selectReceiptSQL     = `SELECT receipt_id, idempotency_key, action, source, package_id, revision, manifest_digest, status, detail, reused, created_at FROM admin_receipts `
)

// Service 提供离线的本地资源包管理、关系索引与受控读取能力。
type Service struct {
	rootDir              string
	packagesDir          string
	trustedImportRoots   []string
	defaultMaxFetchBytes int
	db                   *sql.DB
	mu                   sync.Mutex
}

type revKey struct {
	source    string
	packageID string
	revision  int
}

type registeredRev struct {
	key            revKey
	manifestDigest string
	storageRelDir  string
	createdAt      time.Time
}

type queryRower interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// Open 打开或初始化本地资源服务（目录 + SQLite 关系库）。
func Open(cfg Config) (*Service, error) {
	if strings.TrimSpace(cfg.RootDir) == "" {
		return nil, fmt.Errorf("%w: RootDir 不能为空", ErrInvalidArgument)
	}
	absRoot, err := filepath.Abs(cfg.RootDir)
	if err != nil {
		return nil, err
	}
	packagesDir := filepath.Join(absRoot, "packages")
	dsn := filepath.Join(absRoot, "relations.db")
	if cfg.ReadOnly {
		uri := url.URL{Scheme: "file", Path: filepath.ToSlash(dsn), RawQuery: "mode=ro&_pragma=busy_timeout(5000)"}
		dsn = uri.String()
	} else if err := os.MkdirAll(packagesDir, 0o755); err != nil {
		return nil, fmt.Errorf("创建 packages 目录失败: %w", err)
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("打开 SQLite 失败: %w", err)
	}
	db.SetMaxOpenConns(1)
	initialize := func() error { return initSchema(db) }
	if cfg.ReadOnly {
		initialize = db.Ping
	}
	if err := initialize(); err != nil {
		_ = db.Close()
		return nil, err
	}
	maxFetch := cfg.DefaultMaxFetchBytes
	if maxFetch <= 0 {
		maxFetch = defaultMaxFetchBytes
	}
	return &Service{
		rootDir:              absRoot,
		packagesDir:          packagesDir,
		trustedImportRoots:   slices.Clone(cfg.TrustedImportRoots),
		defaultMaxFetchBytes: maxFetch,
		db:                   db,
	}, nil
}

// OpenReadOnly opens an existing index without provisioning resources or granting access.
func OpenReadOnly(ctx context.Context, rootDir string) (*Service, error) {
	if strings.TrimSpace(rootDir) == "" {
		return nil, ErrInvalidArgument
	}
	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return nil, err
	}
	uri := url.URL{Scheme: "file", Path: filepath.ToSlash(filepath.Join(absRoot, "relations.db")), RawQuery: "mode=ro&_pragma=busy_timeout(5000)"}
	db, err := sql.Open("sqlite", uri.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	return &Service{
		rootDir: absRoot, packagesDir: filepath.Join(absRoot, "packages"),
		defaultMaxFetchBytes: defaultMaxFetchBytes, db: db,
	}, nil
}

// Close 关闭底层 SQLite 连接。
func (s *Service) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

func requireAdmin(caller Caller) error {
	if caller.Role != RoleAdmin {
		return fmt.Errorf("%w: 仅受信管理端可执行此操作", ErrForbidden)
	}
	return nil
}

func requireWorkspace(caller Caller) error {
	if strings.TrimSpace(caller.WorkspaceID) == "" {
		return fmt.Errorf("%w: workspace_id 不能为空", ErrForbidden)
	}
	return nil
}

func validatePackageRef(source, packageID string) error {
	if err := validateIdentifier(source, "source"); err != nil {
		return err
	}
	return validateIdentifier(packageID, "package_id")
}

func (s *Service) loadDiskPackage(caller Caller, source, srcDir string) (*parsedPackage, error) {
	if err := requireAdmin(caller); err != nil {
		return nil, err
	}
	if err := validateIdentifier(source, "source"); err != nil {
		return nil, err
	}
	realSrc, err := verifyTrustedImportDir(srcDir, s.trustedImportRoots)
	if err != nil {
		return nil, err
	}
	return scanPackageFromDisk(realSrc)
}

func (s *Service) loadFSPackage(caller Caller, source string, fsys fs.FS, subDir string) (*parsedPackage, error) {
	if err := requireAdmin(caller); err != nil {
		return nil, err
	}
	if err := validateIdentifier(source, "source"); err != nil {
		return nil, err
	}
	return scanPackageFromFS(fsys, subDir)
}

// PreflightImport 对受控根目录内的候选包执行只读预检，不写入磁盘或数据库。
func (s *Service) PreflightImport(ctx context.Context, caller Caller, req ImportRequest) (*PreflightReport, error) {
	pkg, err := s.loadDiskPackage(caller, req.Source, req.SrcDir)
	if err != nil {
		return nil, err
	}
	return s.preflightParsed(ctx, caller, req, pkg)
}

// PreflightImportFS 对内嵌 fs.FS 中的候选包执行只读预检。
func (s *Service) PreflightImportFS(ctx context.Context, caller Caller, source string, fsys fs.FS, subDir string) (*PreflightReport, error) {
	return s.PreflightRegisteredFS(ctx, caller, ImportRequest{Source: source}, fsys, subDir)
}

// PreflightRegisteredFS uses the identity and dependency loader of the registered source.
func (s *Service) PreflightRegisteredFS(ctx context.Context, caller Caller, req ImportRequest, fsys fs.FS, subDir string) (*PreflightReport, error) {
	pkg, err := s.loadFSPackage(caller, req.Source, fsys, subDir)
	if err != nil {
		return nil, err
	}
	return s.preflightParsed(ctx, caller, req, pkg)
}

func (s *Service) preflightParsed(ctx context.Context, caller Caller, req ImportRequest, pkg *parsedPackage) (*PreflightReport, error) {
	if _, err := s.planDependencies(ctx, caller, req, pkg); err != nil {
		return nil, err
	}
	report, err := s.buildPreflightReport(ctx, req.Source, pkg)
	if err != nil || report.Conflict {
		return report, err
	}
	report.Conflict, err = s.suiteImportConflict(ctx, req, pkg)
	return report, err
}

func (s *Service) buildPreflightReport(ctx context.Context, source string, pkg *parsedPackage) (*PreflightReport, error) {
	report := &PreflightReport{
		Source:         source,
		PackageID:      pkg.Manifest.ID,
		Revision:       pkg.Manifest.Revision,
		ManifestDigest: pkg.ManifestDigest,
		FileCount:      len(pkg.Files),
		Sections:       pkg.Sections,
		Assets:         pkg.Assets,
		Requires:       pkg.Manifest.Requires,
		Warnings:       pkg.Warnings,
	}
	reg, err := s.getRegisteredRevision(ctx, source, pkg.Manifest.ID, pkg.Manifest.Revision)
	if err == nil {
		report.AlreadyExists = true
		report.Conflict = reg.manifestDigest != pkg.ManifestDigest
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	return report, nil
}

// ImportFromRoot 从预登记的可信受控根目录导入资源包。
func (s *Service) ImportFromRoot(ctx context.Context, caller Caller, req ImportRequest) (*Receipt, error) {
	pkg, err := s.loadDiskPackage(caller, req.Source, req.SrcDir)
	if err != nil {
		return nil, err
	}
	return s.importParsed(ctx, caller, req, pkg)
}

// ImportFromFS 从内存或 embed.FS 导入内嵌资源包（无需暴露宿主路径）。
func (s *Service) ImportFromFS(ctx context.Context, caller Caller, req ImportRequest, fsys fs.FS, subDir string) (*Receipt, error) {
	pkg, err := s.loadFSPackage(caller, req.Source, fsys, subDir)
	if err != nil {
		return nil, err
	}
	return s.importParsed(ctx, caller, req, pkg)
}

func (s *Service) importParsed(ctx context.Context, caller Caller, req ImportRequest, pkg *parsedPackage) (*Receipt, error) {
	planned, err := s.planDependencies(ctx, caller, req, pkg)
	if err != nil {
		return nil, err
	}
	for _, dep := range planned {
		if _, err := s.commitImport(ctx, dep.request, dep.pkg); err != nil {
			return nil, err
		}
	}
	return s.commitImport(ctx, req, pkg)
}

func (s *Service) commitImport(ctx context.Context, req ImportRequest, pkg *parsedPackage) (*Receipt, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	result, err := s.commitImportLocked(ctx, req, pkg)
	if errors.Is(err, errConcurrentImport) {
		return s.commitImportLocked(ctx, req, pkg)
	}
	return result, err
}

var errConcurrentImport = errors.New("resource: concurrent import")

func (s *Service) commitImportLocked(ctx context.Context, req ImportRequest, pkg *parsedPackage) (*Receipt, error) {
	if req.IdempotencyKey != "" {
		existing, err := queryReceipt(ctx, s.db, `WHERE idempotency_key = ? LIMIT 1`, req.IdempotencyKey)
		if err == nil {
			if existing.Action != "import" || existing.Source != req.Source || existing.PackageID != pkg.Manifest.ID ||
				existing.Revision != pkg.Manifest.Revision || existing.ManifestDigest != pkg.ManifestDigest {
				return nil, fmt.Errorf("%w: idempotency_key 已被其他请求或内容占用", ErrRevisionConflict)
			}
			// 重复 idempotency_key 不重复执行状态切换，但若磁盘文件或派生索引受损，按权威同版内容自愈。
			reg, err := s.getRegisteredRevision(ctx, req.Source, pkg.Manifest.ID, pkg.Manifest.Revision)
			if err != nil {
				return nil, mapNoRows(err)
			}
			if reg.manifestDigest != pkg.ManifestDigest {
				return nil, fmt.Errorf("%w: %s/%s@%d 已存在且摘要不同", ErrRevisionConflict, req.Source, pkg.Manifest.ID, pkg.Manifest.Revision)
			}
			if _, err := s.repairDiskIfNeeded(reg.storageRelDir, pkg); err != nil {
				return nil, err
			}
			if err := s.withTx(ctx, func(tx *sql.Tx) error {
				if err := persistSuiteAuthority(ctx, tx, req, pkg); err != nil {
					return err
				}
				_, err := ensureDerivedPackageTx(ctx, tx, req.Source, reg.storageRelDir, pkg, reg.createdAt)
				return err
			}); err != nil {
				return nil, err
			}
			existing.Reused = true
			return existing, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}

	now := time.Now().UTC()
	newImportReceipt := func(detail string, reused bool) *Receipt {
		return &Receipt{
			ReceiptID:      newReceiptID(),
			IdempotencyKey: req.IdempotencyKey,
			Action:         "import",
			Source:         req.Source,
			PackageID:      pkg.Manifest.ID,
			Revision:       pkg.Manifest.Revision,
			ManifestDigest: pkg.ManifestDigest,
			Status:         "ok",
			Detail:         detail,
			Reused:         reused,
			CreatedAt:      now,
		}
	}

	reg, err := s.getRegisteredRevision(ctx, req.Source, pkg.Manifest.ID, pkg.Manifest.Revision)
	if err == nil {
		if reg.manifestDigest != pkg.ManifestDigest {
			return nil, fmt.Errorf("%w: %s/%s@%d 已存在且摘要不同", ErrRevisionConflict, req.Source, pkg.Manifest.ID, pkg.Manifest.Revision)
		}
		repaired, err := s.repairDiskIfNeeded(reg.storageRelDir, pkg)
		if err != nil {
			return nil, err
		}

		var result *Receipt
		if err := s.withTx(ctx, func(tx *sql.Tx) error {
			if err := persistSuiteAuthority(ctx, tx, req, pkg); err != nil {
				return err
			}
			indexRepaired, err := ensureDerivedPackageTx(ctx, tx, req.Source, reg.storageRelDir, pkg, reg.createdAt)
			if err != nil {
				return err
			}
			repaired = repaired || indexRepaired

			activated := false
			if req.Activate {
				if activated, err = activateRevisionTx(ctx, tx, req.Source, pkg.Manifest.ID, pkg.Manifest.Revision, now, true); err != nil {
					return err
				}
			}

			if !activated && !repaired && req.IdempotencyKey == "" {
				orig, findErr := queryReceipt(ctx, tx,
					`WHERE action = 'import' AND source = ? AND package_id = ? AND revision = ? AND manifest_digest = ?
					 ORDER BY reused ASC, created_at ASC LIMIT 1`,
					req.Source, pkg.Manifest.ID, pkg.Manifest.Revision, pkg.ManifestDigest,
				)
				if findErr == nil {
					orig.Reused = true
					result = orig
					return nil
				}
				if !errors.Is(findErr, sql.ErrNoRows) {
					return findErr
				}
			}

			// 无状态变更且有幂等键（或历史回执缺失的极端兜底）时落库复用回执，确保 receipt_id 始终可追溯。
			detail, reused := "同版本同摘要已存在，未发生新入库", true
			if activated || repaired {
				reused = false
				switch {
				case repaired && activated:
					detail = fmt.Sprintf("同版本同摘要已存在，已修复磁盘文件并切换生效修订到 %d", pkg.Manifest.Revision)
				case activated:
					detail = fmt.Sprintf("同版本同摘要已存在，已切换生效修订到 %d", pkg.Manifest.Revision)
				default:
					detail = "同版本同摘要已存在，已修复磁盘文件"
				}
			}
			result = newImportReceipt(detail, reused)
			return insertReceiptTx(ctx, tx, result)
		}); err != nil {
			return nil, err
		}
		return result, nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}

	relDir := path.Join(req.Source, pkg.Manifest.ID, strconv.Itoa(pkg.Manifest.Revision))

	rcpt := newImportReceipt(
		fmt.Sprintf("已入库 %d 个文件，%d 个章节，%d 个附件", len(pkg.Files), len(pkg.Sections), len(pkg.Assets)),
		false,
	)
	if _, err := s.commitWithReceipt(ctx, rcpt, func(tx *sql.Tx) error {
		inserted, err := tx.ExecContext(ctx,
			`INSERT OR IGNORE INTO registered_revisions(source, package_id, revision, manifest_digest, storage_rel_dir, created_at)
			 VALUES(?, ?, ?, ?, ?, ?)`,
			req.Source, pkg.Manifest.ID, pkg.Manifest.Revision, pkg.ManifestDigest, relDir, now.Format(time.RFC3339Nano),
		)
		if err != nil {
			return err
		}
		n, err := inserted.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return errConcurrentImport
		}
		if err := persistSuiteAuthority(ctx, tx, req, pkg); err != nil {
			return err
		}
		if err := s.writeRevisionToDisk(relDir, pkg); err != nil {
			return err
		}
		if err := insertParsedPackageTx(ctx, tx, req.Source, relDir, pkg, now); err != nil {
			return err
		}
		// 首次导入自动登记 active_revisions；后续修订仅当 Activate=true 时切换。
		_, err = activateRevisionTx(ctx, tx, req.Source, pkg.Manifest.ID, pkg.Manifest.Revision, now, req.Activate)
		return err
	}); err != nil {
		return nil, err
	}
	return rcpt, nil
}

func activateRevisionTx(ctx context.Context, tx *sql.Tx, source, packageID string, revision int, now time.Time, switchExisting bool) (bool, error) {
	var curActive int
	err := tx.QueryRowContext(ctx,
		`SELECT active_revision FROM active_revisions WHERE source = ? AND package_id = ?`,
		source, packageID,
	).Scan(&curActive)
	ts := now.Format(time.RFC3339Nano)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO active_revisions(source, package_id, active_revision, enabled, updated_at) VALUES(?, ?, ?, 1, ?)`,
			source, packageID, revision, ts,
		); err != nil {
			return false, err
		}
		return true, recordPublishedRevisionTx(ctx, tx, source, packageID, revision, now)
	case err != nil:
		return false, err
	case switchExisting && curActive != revision:
		if _, err := tx.ExecContext(ctx,
			`UPDATE active_revisions SET active_revision = ?, updated_at = ? WHERE source = ? AND package_id = ?`,
			revision, ts, source, packageID,
		); err != nil {
			return false, err
		}
		return true, recordPublishedRevisionTx(ctx, tx, source, packageID, revision, now)
	default:
		return false, nil
	}
}

func insertParsedPackageTx(ctx context.Context, tx *sql.Tx, source, relDir string, pkg *parsedPackage, now time.Time) error {
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO revisions(source, package_id, revision, title, summary, document_path, page_path, manifest_digest, storage_rel_dir, created_at)
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		source, pkg.Manifest.ID, pkg.Manifest.Revision, pkg.Manifest.Title, pkg.Manifest.Summary,
		pkg.Manifest.Document, pkg.Manifest.Page, pkg.ManifestDigest, relDir, now.Format(time.RFC3339Nano),
	); err != nil {
		return err
	}
	for _, f := range pkg.Files {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO revision_files(source, package_id, revision, rel_path, byte_size, sha256) VALUES(?, ?, ?, ?, ?, ?)`,
			source, pkg.Manifest.ID, pkg.Manifest.Revision, f.RelPath, f.ByteSize, f.SHA256,
		); err != nil {
			return err
		}
	}
	for _, dim := range []struct {
		name string
		vals []string
	}{
		{"industry", pkg.Manifest.Industries},
		{"profession", pkg.Manifest.Professions},
		{"tag", pkg.Manifest.Tags},
	} {
		for _, v := range dedupStrings(dim.vals) {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO revision_tags(source, package_id, revision, dimension, value) VALUES(?, ?, ?, ?, ?)`,
				source, pkg.Manifest.ID, pkg.Manifest.Revision, dim.name, v,
			); err != nil {
				return err
			}
		}
	}
	for _, sec := range pkg.Sections {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO revision_sections(source, package_id, revision, section_id, title, rel_path, start_line, end_line, byte_size, sha256)
			 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			source, pkg.Manifest.ID, pkg.Manifest.Revision, sec.ID, sec.Title, sec.RelPath,
			sec.StartLine, sec.EndLine, sec.ByteSize, sec.SHA256,
		); err != nil {
			return err
		}
	}
	for _, a := range pkg.Assets {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO revision_assets(source, package_id, revision, rel_path, kind, byte_size, sha256)
			 VALUES(?, ?, ?, ?, ?, ?, ?)`,
			source, pkg.Manifest.ID, pkg.Manifest.Revision, a.RelPath, a.Kind, a.ByteSize, a.SHA256,
		); err != nil {
			return err
		}
	}
	for _, reqKey := range dedupStrings(pkg.Manifest.Requires) {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO revision_requires(source, package_id, revision, capability_key) VALUES(?, ?, ?, ?)`,
			source, pkg.Manifest.ID, pkg.Manifest.Revision, reqKey,
		); err != nil {
			return err
		}
	}
	return insertSuiteIndex(ctx, tx, source, pkg)
}

// UpdateTags 更新资源包的标签覆盖（独立状态表，重建索引后保留）。
func (s *Service) UpdateTags(ctx context.Context, caller Caller, req TagUpdateRequest) (*Receipt, error) {
	if err := requireAdmin(caller); err != nil {
		return nil, err
	}
	if err := validatePackageRef(req.Source, req.PackageID); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	activeRev, _, err := s.getActiveState(ctx, req.Source, req.PackageID)
	if err != nil {
		return nil, err
	}
	curInd, curProf, curTags, err := s.loadEffectiveTags(ctx, req.Source, req.PackageID, activeRev)
	if err != nil {
		return nil, err
	}

	now := time.Now().UTC()
	ts := now.Format(time.RFC3339Nano)
	rcpt := &Receipt{
		ReceiptID: newReceiptID(),
		Action:    "update_tags",
		Source:    req.Source,
		PackageID: req.PackageID,
		Revision:  activeRev,
		Status:    "ok",
		Detail:    "已更新标签覆盖",
		CreatedAt: now,
	}
	return s.commitWithReceipt(ctx, rcpt, func(tx *sql.Tx) error {
		for _, spec := range []struct {
			dim                           string
			current, replace, add, remove []string
		}{
			{"industry", curInd, req.Industries, req.AddIndustries, req.RemoveIndustries},
			{"profession", curProf, req.Professions, req.AddProfessions, req.RemoveProfessions},
			{"tag", curTags, req.Tags, req.AddTags, req.RemoveTags},
		} {
			if spec.replace == nil && len(spec.add) == 0 && len(spec.remove) == 0 {
				continue
			}
			next := slices.Clone(spec.current)
			if spec.replace != nil {
				next = dedupStrings(spec.replace)
			}
			if len(spec.add) > 0 {
				next = dedupStrings(append(next, spec.add...))
			}
			if rm := dedupStrings(spec.remove); len(rm) > 0 {
				next = slices.DeleteFunc(next, func(v string) bool { return slices.Contains(rm, v) })
			}
			if _, err := tx.ExecContext(ctx,
				`DELETE FROM tag_overrides WHERE source = ? AND package_id = ? AND dimension = ?`,
				req.Source, req.PackageID, spec.dim,
			); err != nil {
				return err
			}
			if len(next) == 0 {
				// 写入空值哨兵行，明确记录该维度已被清空，防止回退到清单原始标签。
				next = []string{""}
			}
			for _, v := range next {
				if _, err := tx.ExecContext(ctx,
					`INSERT INTO tag_overrides(source, package_id, dimension, value, updated_at) VALUES(?, ?, ?, ?, ?)`,
					req.Source, req.PackageID, spec.dim, v, ts,
				); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// SetEnabled 启用或停用指定资源包；停用后立即拒绝下一次检索与读取。
func (s *Service) SetEnabled(ctx context.Context, caller Caller, source, packageID string, enabled bool) (*Receipt, error) {
	if err := requireAdmin(caller); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	activeRev, _, err := s.getActiveState(ctx, source, packageID)
	if err != nil {
		return nil, err
	}
	action := "disable"
	if enabled {
		action = "enable"
	}
	now := time.Now().UTC()
	rcpt := &Receipt{
		ReceiptID: newReceiptID(),
		Action:    action,
		Source:    source,
		PackageID: packageID,
		Revision:  activeRev,
		Status:    "ok",
		CreatedAt: now,
	}
	return s.commitWithReceipt(ctx, rcpt, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`UPDATE active_revisions SET enabled = ?, updated_at = ? WHERE source = ? AND package_id = ?`,
			boolToInt(enabled), now.Format(time.RFC3339Nano), source, packageID,
		)
		return err
	})
}

// Rollback 将生效修订切换回已存在的目标修订，绝不恢复已撤销的权限。
func (s *Service) Rollback(ctx context.Context, caller Caller, source, packageID string, targetRevision int) (*Receipt, error) {
	if err := requireAdmin(caller); err != nil {
		return nil, err
	}
	if targetRevision <= 0 {
		return nil, fmt.Errorf("%w: targetRevision 必须大于 0", ErrInvalidArgument)
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	reg, err := s.getRegisteredRevision(ctx, source, packageID, targetRevision)
	if err != nil {
		return nil, mapNoRows(err)
	}
	now := time.Now().UTC()
	rcpt := &Receipt{
		ReceiptID:      newReceiptID(),
		Action:         "rollback",
		Source:         source,
		PackageID:      packageID,
		Revision:       targetRevision,
		ManifestDigest: reg.manifestDigest,
		Status:         "ok",
		Detail:         fmt.Sprintf("已回退生效修订到 %d（权限不变）", targetRevision),
		CreatedAt:      now,
	}
	return s.commitWithReceipt(ctx, rcpt, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			`UPDATE active_revisions SET active_revision = ?, updated_at = ? WHERE source = ? AND package_id = ?`,
			targetRevision, now.Format(time.RFC3339Nano), source, packageID,
		)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}
		return recordPublishedRevisionTx(ctx, tx, source, packageID, targetRevision, now)
	})
}

// GrantAccess 授予空间及可选业务对象对指定资源包的访问权限。
func (s *Service) GrantAccess(ctx context.Context, caller Caller, req GrantRequest) (*Receipt, error) {
	return s.setAccess(ctx, caller, req, true)
}

// RevokeAccess 撤销空间及可选业务对象对指定资源包的访问权限。
func (s *Service) RevokeAccess(ctx context.Context, caller Caller, req GrantRequest) (*Receipt, error) {
	return s.setAccess(ctx, caller, req, false)
}

func (s *Service) setAccess(ctx context.Context, caller Caller, req GrantRequest, granted bool) (*Receipt, error) {
	if err := requireAdmin(caller); err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.WorkspaceID) == "" {
		return nil, fmt.Errorf("%w: workspace_id 不能为空", ErrInvalidArgument)
	}
	if err := validatePackageRef(req.Source, req.PackageID); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	action := "revoke"
	if granted {
		action = "grant"
	}
	now := time.Now().UTC()
	rcpt := &Receipt{
		ReceiptID: newReceiptID(),
		Action:    action,
		Source:    req.Source,
		PackageID: req.PackageID,
		Revision:  0,
		Status:    "ok",
		Detail:    fmt.Sprintf("workspace=%s store=%s brand=%s team=%s", req.WorkspaceID, req.StoreID, req.BrandID, req.TeamID),
		CreatedAt: now,
	}
	return s.commitWithReceipt(ctx, rcpt, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO workspace_grants(workspace_id, source, package_id, store_id, brand_id, team_id, granted, updated_at)
			 VALUES(?, ?, ?, ?, ?, ?, ?, ?)
			 ON CONFLICT(workspace_id, source, package_id, store_id, brand_id, team_id)
			 DO UPDATE SET granted = excluded.granted, updated_at = excluded.updated_at`,
			req.WorkspaceID, req.Source, req.PackageID, req.StoreID, req.BrandID, req.TeamID, boolToInt(granted), now.Format(time.RFC3339Nano),
		)
		return err
	})
}

// GetReceipt 按 receipt_id 或 idempotency_key 查询管理回执。
func (s *Service) GetReceipt(ctx context.Context, caller Caller, idOrKey string) (*Receipt, error) {
	if err := requireAdmin(caller); err != nil {
		return nil, err
	}
	if strings.TrimSpace(idOrKey) == "" {
		return nil, ErrInvalidArgument
	}
	r, err := queryReceipt(ctx, s.db,
		`WHERE receipt_id = ? OR (idempotency_key != '' AND idempotency_key = ?) ORDER BY created_at DESC LIMIT 1`,
		idOrKey, idOrKey,
	)
	if err != nil {
		return nil, mapNoRows(err)
	}
	return r, nil
}

// RebuildIndex 以已登记的不可变修订与摘要为准，校验全部已登记版本与状态后重建派生索引表；
// 发现缺文件、篡改或标识不一致时整次拒绝，绝不覆盖权威摘要、不提升磁盘未登记版本、不修改权限与生效指针、不删除磁盘数据。
func (s *Service) RebuildIndex(ctx context.Context, caller Caller) (*Receipt, error) {
	if err := requireAdmin(caller); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	registered, err := querySlice(ctx, s.db,
		`SELECT source, package_id, revision, manifest_digest, storage_rel_dir, created_at
		 FROM registered_revisions ORDER BY source, package_id, revision`,
		func(rows *sql.Rows, r *registeredRev) error {
			var ts string
			if err := rows.Scan(&r.key.source, &r.key.packageID, &r.key.revision, &r.manifestDigest, &r.storageRelDir, &ts); err != nil {
				return err
			}
			r.createdAt = parseTimestampOrNow(ts)
			return nil
		},
	)
	if err != nil {
		return nil, err
	}
	regMap := make(map[revKey]registeredRev, len(registered))
	for _, r := range registered {
		regMap[r.key] = r
	}

	// 先比对独立状态表中的生效指针与已发布历史，禁止引用未登记的修订。
	for _, check := range []struct {
		query string
		label string
	}{
		{`SELECT source, package_id, active_revision FROM active_revisions ORDER BY source, package_id`, "生效修订"},
		{`SELECT source, package_id, revision FROM published_revisions ORDER BY source, package_id, revision`, "已发布修订"},
	} {
		if err := forEachRow(ctx, s.db, check.query, func(rows *sql.Rows) error {
			var k revKey
			if err := rows.Scan(&k.source, &k.packageID, &k.revision); err != nil {
				return err
			}
			if _, ok := regMap[k]; !ok {
				return fmt.Errorf("%w: %s %s/%s@%d 未在权威登记表中，拒绝重建索引", ErrNotFound, check.label, k.source, k.packageID, k.revision)
			}
			return nil
		}); err != nil {
			return nil, err
		}
	}

	type verifiedRev struct {
		reg registeredRev
		pkg *parsedPackage
	}
	verified := make([]verifiedRev, 0, len(registered))
	for _, reg := range registered {
		revLabel := fmt.Sprintf("%s/%s@%d", reg.key.source, reg.key.packageID, reg.key.revision)
		if err := validatePackageRef(reg.key.source, reg.key.packageID); err != nil {
			return nil, fmt.Errorf("已登记修订 %s 标识非法，拒绝重建索引: %w", revLabel, err)
		}
		if reg.key.revision <= 0 || strings.TrimSpace(reg.manifestDigest) == "" {
			return nil, fmt.Errorf("%w: 已登记修订 %s 权威元数据不完整，拒绝重建索引", ErrInvalidManifest, revLabel)
		}
		expectedRelDir := path.Join(reg.key.source, reg.key.packageID, strconv.Itoa(reg.key.revision))
		cleanedRelDir, err := cleanRelPath(reg.storageRelDir)
		if err != nil || cleanedRelDir != expectedRelDir {
			return nil, fmt.Errorf("%w: 已登记修订 %s 存储路径与标识不一致，拒绝重建索引", ErrInvalidManifest, revLabel)
		}
		info, err := lstatNoSymlinkInChain(s.packagesDir, cleanedRelDir)
		if err != nil {
			return nil, safeDiskErr(err, "已登记修订 "+revLabel+" 磁盘目录", "，拒绝重建索引")
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("%w: 已登记修订 %s 磁盘路径不是目录，拒绝重建索引", ErrInvalidManifest, revLabel)
		}
		parsed, pErr := scanPackageFromDisk(filepath.Join(s.packagesDir, filepath.FromSlash(cleanedRelDir)))
		if pErr != nil {
			switch {
			case errors.Is(pErr, ErrPathUnsafe), errors.Is(pErr, ErrInvalidManifest), errors.Is(pErr, ErrDigestMismatch):
				return nil, fmt.Errorf("已登记修订 %s 磁盘内容校验失败，拒绝重建索引: %w", revLabel, pErr)
			case errors.Is(pErr, os.ErrNotExist):
				return nil, fmt.Errorf("%w: 已登记修订 %s 磁盘文件缺失，拒绝重建索引", ErrNotFound, revLabel)
			default:
				return nil, fmt.Errorf("%w: 已登记修订 %s 磁盘文件不可读取，拒绝重建索引", ErrInvalidManifest, revLabel)
			}
		}
		if parsed.Manifest.ID != reg.key.packageID || parsed.Manifest.Revision != reg.key.revision {
			return nil, fmt.Errorf("%w: 已登记修订 %s 与磁盘清单标识 %s@%d 不一致，拒绝重建索引",
				ErrInvalidManifest, revLabel, parsed.Manifest.ID, parsed.Manifest.Revision)
		}
		if parsed.ManifestDigest != reg.manifestDigest {
			return nil, fmt.Errorf("%w: 已登记修订 %s 磁盘摘要与权威登记摘要不一致，拒绝重建索引", ErrDigestMismatch, revLabel)
		}
		verified = append(verified, verifiedRev{reg: reg, pkg: parsed})
	}

	rcpt := &Receipt{
		ReceiptID: newReceiptID(),
		Action:    "rebuild_index",
		Source:    "*",
		PackageID: "*",
		Revision:  len(verified),
		Status:    "ok",
		Detail:    fmt.Sprintf("已校验并重建 %d 个已登记修订索引（未修改权威摘要、权限与生效指针）", len(verified)),
		CreatedAt: time.Now().UTC(),
	}
	return s.commitWithReceipt(ctx, rcpt, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM revisions`); err != nil {
			return err
		}
		for _, item := range verified {
			if err := checkSuiteAuthority(ctx, tx, item.pkg); err != nil {
				return err
			}
			if err := insertParsedPackageTx(ctx, tx, item.reg.key.source, item.reg.storageRelDir, item.pkg, item.reg.createdAt); err != nil {
				return err
			}
		}
		return nil
	})
}

// List 列举调用者在当前作用域下获准且已启用的资源包目录。
func (s *Service) List(ctx context.Context, caller Caller, req SearchRequest) ([]SearchItem, error) {
	return s.Search(ctx, caller, req)
}

// Search 按作用域授权、维度标签与关键词检索获准的目录与章节摘要（不读库内正文）。
func (s *Service) Search(ctx context.Context, caller Caller, req SearchRequest) ([]SearchItem, error) {
	if err := requireWorkspace(caller); err != nil {
		return nil, err
	}
	seen := make(map[string]int)
	var list []SearchItem
	if err := forEachRow(ctx, s.db, `
		SELECT r.source, r.package_id, r.revision, r.title, r.summary, r.document_path, r.page_path, reg.manifest_digest,
		       CASE WHEN g.store_id = '' AND g.brand_id = '' AND g.team_id = '' THEN 'shared' ELSE 'scoped' END AS scope_kind
		FROM active_revisions a
		JOIN registered_revisions reg
		  ON reg.source = a.source AND reg.package_id = a.package_id AND reg.revision = a.active_revision
		JOIN revisions r
		  ON r.source = reg.source AND r.package_id = reg.package_id AND r.revision = reg.revision
		 AND r.manifest_digest = reg.manifest_digest
		JOIN workspace_grants g
		  ON g.source = a.source AND g.package_id = a.package_id
		WHERE a.enabled = 1
		  AND (r.document_path <> '' OR r.page_path <> ''
		   OR EXISTS (SELECT 1 FROM revision_entries e WHERE e.source = r.source AND e.package_id = r.package_id AND e.revision = r.revision)
		   OR NOT EXISTS (SELECT 1 FROM suite_releases sr WHERE sr.source = r.source AND sr.package_id = r.package_id AND sr.package_revision = r.revision))
		  AND g.workspace_id = ?
		  AND `+effectivePackageGrant+`
		ORDER BY r.source, r.package_id
	`, func(rows *sql.Rows) error {
		var item SearchItem
		if err := rows.Scan(
			&item.Ref.Source, &item.Ref.PackageID, &item.Ref.Revision,
			&item.Title, &item.Summary, &item.Document, &item.Page, &item.Ref.SHA256,
			&item.ScopeKind,
		); err != nil {
			return err
		}
		if (req.Source != "" && item.Ref.Source != req.Source) || (req.PackageID != "" && item.Ref.PackageID != req.PackageID) {
			return nil
		}
		key := item.Ref.Source + "/" + item.Ref.PackageID
		if idx, dup := seen[key]; dup {
			if item.ScopeKind == "scoped" {
				list[idx].ScopeKind = "scoped"
			}
			return nil
		}
		seen[key] = len(list)
		list = append(list, item)
		return nil
	}, caller.WorkspaceID, caller.StoreID, caller.BrandID, caller.TeamID, caller.StoreID, caller.BrandID, caller.TeamID); err != nil {
		return nil, err
	}

	queryLower := strings.ToLower(strings.TrimSpace(req.Query))
	var out []SearchItem
	for _, item := range list {
		src, pkgID, rev := item.Ref.Source, item.Ref.PackageID, item.Ref.Revision
		var err error
		if item.Industries, item.Professions, item.Tags, err = s.loadEffectiveTags(ctx, src, pkgID, rev); err != nil {
			return nil, err
		}
		if item.Sections, err = querySlice(ctx, s.db,
			`SELECT section_id, title, rel_path, start_line, end_line, byte_size, sha256
			 FROM revision_sections WHERE source = ? AND package_id = ? AND revision = ? ORDER BY rel_path, start_line`,
			func(r *sql.Rows, v *SectionMeta) error {
				return r.Scan(&v.ID, &v.Title, &v.RelPath, &v.StartLine, &v.EndLine, &v.ByteSize, &v.SHA256)
			}, src, pkgID, rev,
		); err != nil {
			return nil, err
		}
		if item.Assets, err = querySlice(ctx, s.db,
			`SELECT rel_path, kind, byte_size, sha256 FROM revision_assets
			 WHERE source = ? AND package_id = ? AND revision = ? ORDER BY rel_path`,
			func(r *sql.Rows, v *AssetMeta) error { return r.Scan(&v.RelPath, &v.Kind, &v.ByteSize, &v.SHA256) },
			src, pkgID, rev,
		); err != nil {
			return nil, err
		}
		if item.Requires, err = querySlice(ctx, s.db,
			`SELECT capability_key FROM revision_requires WHERE source = ? AND package_id = ? AND revision = ? ORDER BY capability_key`,
			func(r *sql.Rows, v *string) error { return r.Scan(v) },
			src, pkgID, rev,
		); err != nil {
			return nil, err
		}

		var reasons []string
		if !matchDimension(req.Industries, item.Industries, "industry", &reasons) ||
			!matchDimension(req.Professions, item.Professions, "profession", &reasons) ||
			!matchDimension(req.Tags, item.Tags, "tag", &reasons) {
			continue
		}
		if queryLower != "" && !matchQuery(queryLower, item, &reasons) {
			continue
		}
		item.MatchReasons = reasons
		out = append(out, item)
		if req.Limit > 0 && len(out) >= req.Limit {
			break
		}
	}
	return out, nil
}

// Fetch 按固定引用校验权限、版本、摘要与预算后，从磁盘文件精读原文或静态附件。
func (s *Service) Fetch(ctx context.Context, caller Caller, req FetchRequest) (*FetchResult, error) {
	return s.fetch(ctx, caller, req, false, false)
}

// FetchInteractivePage reads only a registered package page, as inert data.
func (s *Service) FetchInteractivePage(ctx context.Context, caller Caller, ref Ref) (*FetchResult, error) {
	if ref.RelPath != "" || ref.SectionID != "" || ref.SHA256 == "" {
		return nil, ErrInvalidArgument
	}
	return s.fetch(ctx, caller, FetchRequest{Ref: ref, MaxBytes: 4096}, false, true)
}

func (s *Service) fetch(ctx context.Context, caller Caller, req FetchRequest, suiteAuthorized, interactivePage bool) (*FetchResult, error) {
	if err := requireWorkspace(caller); err != nil {
		return nil, err
	}
	if err := validatePackageRef(req.Ref.Source, req.Ref.PackageID); err != nil {
		return nil, err
	}
	if req.Ref.Revision <= 0 {
		return nil, fmt.Errorf("%w: revision 必须大于 0", ErrInvalidArgument)
	}

	// 1. 核验授权与启用状态（撤权或停用立即拒绝）。
	activeRev, enabled, err := s.getActiveState(ctx, req.Ref.Source, req.Ref.PackageID)
	if err != nil {
		return nil, err
	}
	if !enabled {
		return nil, ErrDisabled
	}

	if err := checkPackageGrant(ctx, s.db, caller, req.Ref); err != nil {
		return nil, err
	}

	// 1.5 拒绝绕过搜索读取从未生效的草稿修订（曾生效的历史版本允许按固定引用读取）。
	if req.Ref.Revision != activeRev && !suiteAuthorized {
		pubCount, err := queryCount(ctx, s.db,
			`SELECT COUNT(1) FROM published_revisions WHERE source = ? AND package_id = ? AND revision = ?`,
			req.Ref.Source, req.Ref.PackageID, req.Ref.Revision,
		)
		if err != nil {
			return nil, err
		}
		if pubCount == 0 {
			return nil, ErrNotFound
		}
	}

	// 2. 核验固定修订在权威登记表与派生索引中一致存在，并获取存储目录与权威清单摘要。
	var storageRelDir, docPath, pagePath, manifestDigest, derivedDigest string
	if err := s.db.QueryRowContext(ctx, `
		SELECT reg.storage_rel_dir, r.document_path, r.page_path, reg.manifest_digest, r.manifest_digest
		FROM registered_revisions reg
		JOIN revisions r
		  ON r.source = reg.source AND r.package_id = reg.package_id AND r.revision = reg.revision
		WHERE reg.source = ? AND reg.package_id = ? AND reg.revision = ?`,
		req.Ref.Source, req.Ref.PackageID, req.Ref.Revision,
	).Scan(&storageRelDir, &docPath, &pagePath, &manifestDigest, &derivedDigest); err != nil {
		return nil, mapNoRows(err)
	}
	if derivedDigest != manifestDigest {
		return nil, fmt.Errorf("%w: 派生索引摘要与权威登记不一致", ErrDigestMismatch)
	}

	// 3. 解析目标路径与预期索引摘要（章节读取同时核验底层整文件摘要，防止同文件其它章节被篡改后仍放行）。
	var relPath, expectedFileSHA, expectedSectionSHA string
	var startLine, endLine int
	isSection := req.Ref.SectionID != ""
	if isSection {
		if err := s.db.QueryRowContext(ctx,
			`SELECT rel_path, start_line, end_line, sha256 FROM revision_sections
			 WHERE source = ? AND package_id = ? AND revision = ? AND section_id = ?`,
			req.Ref.Source, req.Ref.PackageID, req.Ref.Revision, req.Ref.SectionID,
		).Scan(&relPath, &startLine, &endLine, &expectedSectionSHA); err != nil {
			return nil, mapNoRows(err)
		}
	} else {
		requestedPath := cmp.Or(req.Ref.RelPath, docPath, pagePath)
		if interactivePage {
			if path.Ext(pagePath) != ".json" {
				return nil, ErrNotFound
			}
			requestedPath = pagePath
		}
		cleaned, err := cleanRelPath(requestedPath)
		if err != nil {
			return nil, err
		}
		relPath = cleaned
	}
	var fileSize int64
	if err := s.db.QueryRowContext(ctx,
		`SELECT sha256, byte_size FROM revision_files WHERE source = ? AND package_id = ? AND revision = ? AND rel_path = ?`,
		req.Ref.Source, req.Ref.PackageID, req.Ref.Revision, relPath,
	).Scan(&expectedFileSHA, &fileSize); err != nil {
		return nil, mapNoRows(err)
	}
	if interactivePage && fileSize > int64(req.MaxBytes) {
		return nil, ErrBudgetExceeded
	}

	// 4. 校验磁盘路径无符号链接并读取真实文件内容（缺失或异常时不暴露宿主路径）。
	revDir := filepath.Join(s.packagesDir, filepath.FromSlash(storageRelDir))
	if err := ensureNoSymlinkInChain(s.packagesDir, storageRelDir); err != nil {
		return nil, safeDiskErr(err, "磁盘修订目录", "")
	}
	if err := ensureNoSymlinkInChain(revDir, relPath); err != nil {
		return nil, safeDiskErr(err, "磁盘资源文件", "")
	}
	rawData, err := os.ReadFile(filepath.Join(revDir, filepath.FromSlash(relPath)))
	if err != nil {
		return nil, safeDiskErr(err, "磁盘资源文件", "")
	}

	rawSHA := sha256Hex(rawData)
	if rawSHA != expectedFileSHA {
		return nil, fmt.Errorf("%w: 实际摘要与索引不一致", ErrDigestMismatch)
	}

	ext := strings.ToLower(path.Ext(relPath))
	isHTML := ext == ".html" || ext == ".htm"
	var content []byte
	staticOnly := isHTML
	switch {
	case isHTML && isSection:
		chunks, _ := splitHTMLSections(relPath, rawData)
		idx := slices.IndexFunc(chunks, func(ch htmlSectionChunk) bool { return ch.Meta.ID == req.Ref.SectionID })
		if idx < 0 {
			return nil, fmt.Errorf("%w: HTML 章节已失效", ErrDigestMismatch)
		}
		content = []byte(chunks[idx].Text)
	case isHTML:
		staticText, _ := stripHTMLToStaticText(rawData)
		content = []byte(staticText)
	case isSection:
		lines := strings.Split(strings.ReplaceAll(string(rawData), "\r\n", "\n"), "\n")
		if startLine < 1 || endLine > len(lines) || startLine > endLine {
			return nil, fmt.Errorf("%w: 章节行范围失效", ErrDigestMismatch)
		}
		content = []byte(strings.Join(lines[startLine-1:endLine], "\n"))
	default:
		content = rawData
	}

	actualSHA := sha256Hex(content)
	if isSection && actualSHA != expectedSectionSHA {
		return nil, fmt.Errorf("%w: 实际摘要与索引不一致", ErrDigestMismatch)
	}
	if wantDigest := cmp.Or(req.ExpectedDigest, req.Ref.SHA256); wantDigest != "" {
		matched := false
		switch {
		case isSection:
			// 章节级引用必须匹配章节内容摘要，不得用包级清单摘要替代。
			matched = strings.EqualFold(wantDigest, actualSHA)
		case req.Ref.RelPath != "":
			// 显式文件引用必须匹配文件摘要（HTML 允许匹配原文件或静态文本摘要）。
			matched = strings.EqualFold(wantDigest, actualSHA) || (isHTML && strings.EqualFold(wantDigest, rawSHA))
		default:
			// 包级主文引用允许原样使用 Search 返回的 manifest_digest，也允许主文内容摘要。
			matched = strings.EqualFold(wantDigest, manifestDigest) ||
				strings.EqualFold(wantDigest, actualSHA) ||
				(isHTML && strings.EqualFold(wantDigest, rawSHA))
		}
		if !matched {
			return nil, fmt.Errorf("%w: 期望摘要 %s，实际 %s", ErrDigestMismatch, wantDigest, actualSHA)
		}
	}

	maxBytes := req.MaxBytes
	if maxBytes <= 0 {
		maxBytes = s.defaultMaxFetchBytes
	}
	if len(content) > maxBytes {
		return nil, fmt.Errorf("%w: 内容 %d 字节超过上限 %d 字节", ErrBudgetExceeded, len(content), maxBytes)
	}

	resRef := req.Ref
	resRef.RelPath = relPath
	resRef.SHA256 = actualSHA
	return &FetchResult{
		Ref:         resRef,
		RelPath:     relPath,
		ContentType: detectContentType(relPath),
		SHA256:      actualSHA,
		ByteSize:    int64(len(content)),
		Content:     content,
		StaticOnly:  staticOnly,
	}, nil
}

func (s *Service) withTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Service) commitWithReceipt(ctx context.Context, rcpt *Receipt, fn func(tx *sql.Tx) error) (*Receipt, error) {
	if err := s.withTx(ctx, func(tx *sql.Tx) error {
		if err := fn(tx); err != nil {
			return err
		}
		return insertReceiptTx(ctx, tx, rcpt)
	}); err != nil {
		return nil, err
	}
	return rcpt, nil
}

func forEachRow(ctx context.Context, db *sql.DB, query string, fn func(*sql.Rows) error, args ...any) error {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := fn(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

func querySlice[T any](ctx context.Context, db *sql.DB, query string, scan func(*sql.Rows, *T) error, args ...any) ([]T, error) {
	var out []T
	err := forEachRow(ctx, db, query, func(rows *sql.Rows) error {
		var v T
		if err := scan(rows, &v); err != nil {
			return err
		}
		out = append(out, v)
		return nil
	}, args...)
	return out, err
}

func queryCount(ctx context.Context, q queryRower, query string, args ...any) (int, error) {
	var count int
	return count, q.QueryRowContext(ctx, query, args...).Scan(&count)
}

func queryReceipt(ctx context.Context, q queryRower, tail string, args ...any) (*Receipt, error) {
	var r Receipt
	var reusedInt int
	var ts string
	if err := q.QueryRowContext(ctx, selectReceiptSQL+tail, args...).Scan(
		&r.ReceiptID, &r.IdempotencyKey, &r.Action, &r.Source, &r.PackageID,
		&r.Revision, &r.ManifestDigest, &r.Status, &r.Detail, &reusedInt, &ts,
	); err != nil {
		return nil, err
	}
	r.Reused = reusedInt != 0
	r.CreatedAt, _ = time.Parse(time.RFC3339Nano, ts)
	return &r, nil
}

func (s *Service) getRegisteredRevision(ctx context.Context, source, packageID string, revision int) (registeredRev, error) {
	reg := registeredRev{key: revKey{source: source, packageID: packageID, revision: revision}}
	var ts string
	err := s.db.QueryRowContext(ctx,
		`SELECT manifest_digest, storage_rel_dir, created_at FROM registered_revisions WHERE source = ? AND package_id = ? AND revision = ?`,
		source, packageID, revision,
	).Scan(&reg.manifestDigest, &reg.storageRelDir, &ts)
	if err != nil {
		return registeredRev{}, err
	}
	reg.createdAt = parseTimestampOrNow(ts)
	return reg, nil
}

func (s *Service) getActiveState(ctx context.Context, source, packageID string) (int, bool, error) {
	var activeRev, enabled int
	if err := s.db.QueryRowContext(ctx,
		`SELECT active_revision, enabled FROM active_revisions WHERE source = ? AND package_id = ?`,
		source, packageID,
	).Scan(&activeRev, &enabled); err != nil {
		return 0, false, mapNoRows(err)
	}
	return activeRev, enabled == 1, nil
}

func (s *Service) loadEffectiveTags(ctx context.Context, source, packageID string, revision int) ([]string, []string, []string, error) {
	base := map[string][]string{"industry": {}, "profession": {}, "tag": {}}
	if err := forEachRow(ctx, s.db,
		`SELECT dimension, value FROM revision_tags WHERE source = ? AND package_id = ? AND revision = ? ORDER BY value`,
		func(rows *sql.Rows) error {
			var dim, val string
			if err := rows.Scan(&dim, &val); err != nil {
				return err
			}
			base[dim] = append(base[dim], val)
			return nil
		}, source, packageID, revision,
	); err != nil {
		return nil, nil, nil, err
	}

	overrides := map[string][]string{}
	overridden := map[string]bool{}
	if err := forEachRow(ctx, s.db,
		`SELECT dimension, value FROM tag_overrides WHERE source = ? AND package_id = ? ORDER BY value`,
		func(rows *sql.Rows) error {
			var dim, val string
			if err := rows.Scan(&dim, &val); err != nil {
				return err
			}
			overridden[dim] = true
			if val != "" {
				overrides[dim] = append(overrides[dim], val)
			}
			return nil
		}, source, packageID,
	); err != nil {
		return nil, nil, nil, err
	}
	for dim := range overridden {
		base[dim] = overrides[dim]
	}
	return base["industry"], base["profession"], base["tag"], nil
}

func ensureDerivedPackageTx(ctx context.Context, tx *sql.Tx, source, relDir string, pkg *parsedPackage, createdAt time.Time) (bool, error) {
	var derivedDigest, derivedDir string
	err := tx.QueryRowContext(ctx,
		`SELECT manifest_digest, storage_rel_dir FROM revisions WHERE source = ? AND package_id = ? AND revision = ?`,
		source, pkg.Manifest.ID, pkg.Manifest.Revision,
	).Scan(&derivedDigest, &derivedDir)
	if err == nil && derivedDigest == pkg.ManifestDigest && derivedDir == relDir {
		if fileCount, cErr := queryCount(ctx, tx,
			`SELECT COUNT(1) FROM revision_files WHERE source = ? AND package_id = ? AND revision = ?`,
			source, pkg.Manifest.ID, pkg.Manifest.Revision,
		); cErr == nil && fileCount == len(pkg.Files) {
			return false, nil
		}
	} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM revisions WHERE source = ? AND package_id = ? AND revision = ?`,
		source, pkg.Manifest.ID, pkg.Manifest.Revision,
	); err != nil {
		return false, err
	}
	return true, insertParsedPackageTx(ctx, tx, source, relDir, pkg, createdAt)
}

func (s *Service) repairDiskIfNeeded(relDir string, pkg *parsedPackage) (bool, error) {
	if s.verifyRevisionDiskIntact(relDir, pkg) {
		return false, nil
	}
	return true, s.writeRevisionToDisk(relDir, pkg)
}

func (s *Service) verifyRevisionDiskIntact(relDir string, pkg *parsedPackage) bool {
	info, err := lstatNoSymlinkInChain(s.packagesDir, relDir)
	if err != nil || !info.IsDir() {
		return false
	}
	diskPkg, err := scanPackageFromDisk(filepath.Join(s.packagesDir, filepath.FromSlash(relDir)))
	if err != nil {
		return false
	}
	return diskPkg.Manifest.ID == pkg.Manifest.ID &&
		diskPkg.Manifest.Revision == pkg.Manifest.Revision &&
		diskPkg.ManifestDigest == pkg.ManifestDigest
}

func (s *Service) writeRevisionToDisk(relDir string, pkg *parsedPackage) error {
	targetDir := filepath.Join(s.packagesDir, filepath.FromSlash(relDir))
	stagingDir, err := os.MkdirTemp(s.packagesDir, ".staging-*")
	if err != nil {
		return fmt.Errorf("创建暂存目录失败: %w", err)
	}
	cleanupStaging := true
	defer func() {
		if cleanupStaging {
			_ = os.RemoveAll(stagingDir)
		}
	}()

	for _, f := range pkg.Files {
		dst := filepath.Join(stagingDir, filepath.FromSlash(f.RelPath))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(dst, f.Data, 0o644); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(filepath.Dir(targetDir), 0o755); err != nil {
		return err
	}
	var backupDir string
	if _, statErr := os.Lstat(targetDir); statErr == nil {
		backupDir = targetDir + ".bak-" + newReceiptID()
		if err := os.Rename(targetDir, backupDir); err != nil {
			return fmt.Errorf("备份受损修订目录失败: %w", err)
		}
	}
	if err := os.Rename(stagingDir, targetDir); err != nil {
		if backupDir != "" {
			_ = os.Rename(backupDir, targetDir)
		}
		return fmt.Errorf("提交修订目录失败: %w", err)
	}
	cleanupStaging = false
	if backupDir != "" {
		_ = os.RemoveAll(backupDir)
	}
	return nil
}

func recordPublishedRevisionTx(ctx context.Context, tx *sql.Tx, source, packageID string, revision int, now time.Time) error {
	_, err := tx.ExecContext(ctx,
		`INSERT OR IGNORE INTO published_revisions(source, package_id, revision, first_activated_at) VALUES(?, ?, ?, ?)`,
		source, packageID, revision, now.Format(time.RFC3339Nano),
	)
	return err
}

func insertReceiptTx(ctx context.Context, tx *sql.Tx, r *Receipt) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO admin_receipts(receipt_id, idempotency_key, action, source, package_id, revision, manifest_digest, status, detail, reused, created_at)
		 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.ReceiptID, r.IdempotencyKey, r.Action, r.Source, r.PackageID, r.Revision,
		r.ManifestDigest, r.Status, r.Detail, boolToInt(r.Reused), r.CreatedAt.Format(time.RFC3339Nano),
	)
	return err
}

func safeDiskErr(err error, target, suffix string) error {
	switch {
	case errors.Is(err, ErrPathUnsafe):
		if suffix == "" {
			return err
		}
		return fmt.Errorf("%w: %s包含符号链接%s", ErrPathUnsafe, target, suffix)
	case errors.Is(err, os.ErrNotExist):
		return fmt.Errorf("%w: %s缺失%s", ErrNotFound, target, suffix)
	default:
		return fmt.Errorf("%w: 无法访问%s%s", ErrNotFound, target, suffix)
	}
}

func mapNoRows(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func parseTimestampOrNow(ts string) time.Time {
	if parsed, err := time.Parse(time.RFC3339Nano, ts); err == nil {
		return parsed
	}
	return time.Now().UTC()
}

func matchDimension(wants, haves []string, dim string, reasons *[]string) bool {
	if len(wants) == 0 {
		return true
	}
	for _, w := range wants {
		if slices.ContainsFunc(haves, func(h string) bool { return strings.EqualFold(h, w) }) {
			*reasons = append(*reasons, dim+":"+w)
			return true
		}
	}
	return false
}

func matchQuery(q string, item SearchItem, reasons *[]string) bool {
	if strings.Contains(strings.ToLower(item.Title), q) || strings.Contains(strings.ToLower(item.Summary), q) {
		*reasons = append(*reasons, "meta:"+q)
		return true
	}
	for _, t := range item.Tags {
		if strings.Contains(strings.ToLower(t), q) {
			*reasons = append(*reasons, "tag:"+t)
			return true
		}
	}
	for _, sec := range item.Sections {
		if strings.Contains(strings.ToLower(sec.Title), q) {
			*reasons = append(*reasons, "section:"+sec.Title)
			return true
		}
	}
	return false
}

func dedupStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	for _, s := range in {
		if v := strings.TrimSpace(s); v != "" {
			out = append(out, v)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func newReceiptID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "rcpt-" + hex.EncodeToString(b[:])
}
