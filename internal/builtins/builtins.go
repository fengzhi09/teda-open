package builtins

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"

	"teda/draft/suites"
	"teda/internal/filelock"
	"teda/internal/resource"
)

const (
	stateFileName = "builtins-state.json"
	lockFileName  = ".builtins.lock"
)

// Catalog 为 TUI/backend 与独立 teda-mcp 提供统一的预置资源库入口。
// 内部复用 internal/resource.Service；对外 Caller 恒为非管理只读身份。
type Catalog struct {
	rootDir     string
	workspaceID string
	svc         *resource.Service
	caller      resource.Caller
	metaByPkg   map[string]builtinPackage
}

// DocEntry 描述获准套件下可按需精读的单个文件元信息（不含正文）。
type DocEntry struct {
	SuiteID   string `json:"suite_id"`
	Source    string `json:"source"`
	PackageID string `json:"package_id"`
	Revision  int    `json:"revision"`
	RelPath   string `json:"rel_path"`
	Kind      string `json:"kind"`
	ByteSize  int64  `json:"byte_size"`
	SHA256    string `json:"sha256"`
	IsEntry   bool   `json:"is_entry,omitempty"`
}

// SuiteDocs 描述一个获准且已启用的预置套件目录摘要，不含文件正文。
type SuiteDocs struct {
	SuiteID        string                 `json:"suite_id"`
	Source         string                 `json:"source"`
	PackageID      string                 `json:"package_id"`
	Revision       int                    `json:"revision"`
	Title          string                 `json:"title"`
	Summary        string                 `json:"summary"`
	CapabilityID   string                 `json:"capability_id,omitempty"`
	ArtifactType   string                 `json:"artifact_type,omitempty"`
	EntryPath      string                 `json:"entry_path"`
	ManifestDigest string                 `json:"manifest_digest"`
	Industries     []string               `json:"industries,omitempty"`
	Professions    []string               `json:"professions,omitempty"`
	Tags           []string               `json:"tags,omitempty"`
	Requires       []string               `json:"requires,omitempty"`
	Effects        []string               `json:"effects,omitempty"`
	Sections       []resource.SectionMeta `json:"sections,omitempty"`
	Docs           []DocEntry             `json:"docs"`
}

// ReadFileRequest 描述按套件标识与固定修订精读单个文件的请求。
type ReadFileRequest struct {
	SuiteID        string `json:"suite_id"`
	Revision       int    `json:"revision"`
	RelPath        string `json:"rel_path,omitempty"`
	SectionID      string `json:"section_id,omitempty"`
	ExpectedDigest string `json:"expected_digest,omitempty"`
	MaxBytes       int    `json:"max_bytes,omitempty"`
}

// ReadFileResult 是经权限、修订与摘要核验后的只读静态文件内容。
type ReadFileResult struct {
	SuiteID     string       `json:"suite_id"`
	Ref         resource.Ref `json:"ref"`
	RelPath     string       `json:"rel_path"`
	ContentType string       `json:"content_type"`
	SHA256      string       `json:"sha256"`
	ByteSize    int64        `json:"byte_size"`
	Content     []byte       `json:"content"`
	StaticOnly  bool         `json:"static_only"`
}

type bootstrapState struct {
	Version    int                        `json:"version"`
	Packages   map[string]bool            `json:"packages"`
	Workspaces map[string]map[string]bool `json:"workspaces"`
}

var dirLocks sync.Map

// Open 打开或初始化本地预置资源目录，并按首次安装语义登记 teda/coding 修订1 与
// teda/customer-service 修订2 到明确的工作区。
//
// 约束：
//   - 双进程或并发打开通过目录文件锁串行化初始化；
//   - 已撤权、已停用或已回退的状态在重启后绝不自动恢复；
//   - 不配置宿主磁盘导入白名单，不访问真实宿主资料，不自动给第三方资源授权。
func Open(ctx context.Context, dir, workspaceID string) (*Catalog, error) {
	return openWithFS(ctx, dir, workspaceID, suites.FS)
}

func openWithFS(ctx context.Context, dir, workspaceID string, srcFS fs.FS) (*Catalog, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(dir) == "" {
		return nil, fmt.Errorf("%w: dir 不能为空", resource.ErrInvalidArgument)
	}
	wsID := strings.TrimSpace(workspaceID)
	if wsID == "" {
		return nil, fmt.Errorf("%w: workspaceID 不能为空", resource.ErrInvalidArgument)
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(absDir, 0o755); err != nil {
		return nil, fmt.Errorf("builtins: 创建目录失败: %w", err)
	}

	pkgs, err := loadBuiltinPackages(srcFS)
	if err != nil {
		return nil, err
	}
	metaByPkg := make(map[string]builtinPackage, len(pkgs))
	for _, p := range pkgs {
		metaByPkg[p.PackageID] = p
	}

	// 同进程互斥 + 跨进程文件锁，避免 backend 与 teda-mcp 同时启动时争抢初始化与 WAL 建表。
	muVal, _ := dirLocks.LoadOrStore(absDir, &sync.Mutex{})
	inProcMu := muVal.(*sync.Mutex)
	inProcMu.Lock()
	defer inProcMu.Unlock()

	dirLock, err := filelock.AcquireExclusive(ctx, filepath.Join(absDir, lockFileName))
	if err != nil {
		return nil, fmt.Errorf("builtins: 获取目录锁失败: %w", err)
	}
	defer func() { _ = dirLock.Close() }()

	svc, err := retryBusy(ctx, func() (*resource.Service, error) {
		return resource.Open(resource.Config{RootDir: absDir})
	})
	if err != nil {
		return nil, fmt.Errorf("builtins: 打开资源服务失败: %w", err)
	}
	quotePackage, err := interactiveQuotePackage()
	if err != nil {
		_ = svc.Close()
		return nil, err
	}
	if err := bootstrapBuiltins(ctx, absDir, wsID, svc, append(pkgs, quotePackage)); err != nil {
		_ = svc.Close()
		return nil, err
	}

	return &Catalog{
		rootDir:     absDir,
		workspaceID: wsID,
		svc:         svc,
		caller:      resource.Caller{Role: resource.RoleReader, WorkspaceID: wsID},
		metaByPkg:   metaByPkg,
	}, nil
}

func bootstrapBuiltins(ctx context.Context, absDir, wsID string, svc *resource.Service, pkgs []builtinPackage) error {
	statePath := filepath.Join(absDir, stateFileName)
	state, err := loadBootstrapState(statePath)
	if err != nil {
		return err
	}
	wsState := state.Workspaces[wsID]
	if wsState == nil {
		wsState = map[string]bool{}
		state.Workspaces[wsID] = wsState
	}

	var roDB *sql.DB
	defer func() {
		if roDB != nil {
			_ = roDB.Close()
		}
	}()
	rowExists := func(query string, args ...any) (bool, error) {
		if roDB == nil {
			var openErr error
			if roDB, openErr = openRelationsRO(filepath.Join(absDir, "relations.db")); openErr != nil {
				return false, openErr
			}
		}
		n, err := retryBusy(ctx, func() (int, error) {
			var count int
			return count, roDB.QueryRowContext(ctx, query, args...).Scan(&count)
		})
		return n > 0, err
	}

	// 仅在首次安装步骤内部使用短暂管理身份，绝不保存到 Catalog 或暴露给外部。
	bootstrapAdmin := resource.Caller{Role: resource.RoleAdmin, WorkspaceID: wsID}
	dirty := false

	grantOnce := func(packageID string) error {
		key := SourceBuiltin + "/" + packageID
		if wsState[key] {
			return nil
		}
		recorded, err := rowExists(
			`SELECT COUNT(*) FROM workspace_grants WHERE workspace_id = ? AND source = ? AND package_id = ?`,
			wsID, SourceBuiltin, packageID,
		)
		if err != nil {
			return err
		}
		if !recorded {
			if _, err := retryBusy(ctx, func() (*resource.Receipt, error) {
				return svc.GrantAccess(ctx, bootstrapAdmin, resource.GrantRequest{
					WorkspaceID: wsID, Source: SourceBuiltin, PackageID: packageID,
				})
			}); err != nil {
				return err
			}
		}
		wsState[key] = true
		dirty = true
		return nil
	}

	for _, pkg := range pkgs {
		pkgKey := SourceBuiltin + "/" + pkg.PackageID
		if !state.Packages[pkgKey] {
			hasActive, err := rowExists(
				`SELECT COUNT(1) FROM active_revisions WHERE source = ? AND package_id = ?`,
				SourceBuiltin, pkg.PackageID,
			)
			if err != nil {
				return err
			}
			if !hasActive {
				idemKey := fmt.Sprintf("builtins:init:%s/%s@%d", SourceBuiltin, pkg.PackageID, pkg.Revision)
				if _, err := retryBusy(ctx, func() (*resource.Receipt, error) {
					return svc.ImportFromFS(ctx, bootstrapAdmin, resource.ImportRequest{
						Source:         SourceBuiltin,
						IdempotencyKey: idemKey,
						// 首次导入自动登记 active_revisions；若已存在则绝不覆盖回退或停用状态。
						Activate: false,
					}, pkg.FS, ".")
				}); err != nil {
					return fmt.Errorf("builtins: 导入预置包 %s@%d 失败: %w", pkg.SuiteID, pkg.Revision, err)
				}
			}
			state.Packages[pkgKey] = true
			dirty = true
		}

		if err := grantOnce(pkg.PackageID); err != nil {
			return fmt.Errorf("builtins: 首次授权 %s 到工作区 %s 失败: %w", pkg.SuiteID, wsID, err)
		}
		if pkg.SuiteID == "" {
			continue
		}
		carrierID := SuiteManifestPackageID(pkg.PackageID)
		carrierKey := fmt.Sprintf("%s/%s@%d", SourceBuiltin, carrierID, pkg.Revision)
		if !state.Packages[carrierKey] {
			hasDependency, err := rowExists(
				`SELECT COUNT(*) FROM registered_revisions WHERE source = ? AND package_id = ? AND revision = ?`,
				SourceBuiltin, pkg.PackageID, pkg.Revision,
			)
			if err != nil {
				return err
			}
			if !hasDependency {
				continue
			}
			fsys, err := suiteManifestPackage(pkg)
			if err != nil {
				return err
			}
			if _, err := retryBusy(ctx, func() (*resource.Receipt, error) {
				return svc.ImportFromFS(ctx, bootstrapAdmin, resource.ImportRequest{
					Source: SourceBuiltin, PublisherID: PublisherBuiltinID, SuiteAccess: resource.SuiteAccessPublic,
					IdempotencyKey: "builtins:init-suite:" + carrierKey,
				}, fsys, ".")
			}); err != nil {
				return fmt.Errorf("builtins: 登记套件清单 %s 失败: %w", pkg.SuiteID, err)
			}
			state.Packages[carrierKey] = true
			dirty = true
		}
		if err := grantOnce(carrierID); err != nil {
			return err
		}
	}

	if dirty {
		state.Version = 1
		return saveBootstrapStateAtomic(statePath, state)
	}
	return nil
}

func (c *Catalog) ensureReady() error {
	if c == nil || c.svc == nil {
		return fmt.Errorf("%w: catalog 未初始化", resource.ErrInvalidArgument)
	}
	return nil
}

// Close 关闭底层资源服务。
func (c *Catalog) Close() error {
	if c == nil || c.svc == nil {
		return nil
	}
	return c.svc.Close()
}

// Service 返回底层 internal/resource.Service，供 backend 或独立 teda-mcp 复用。
func (c *Catalog) Service() *resource.Service {
	if c == nil {
		return nil
	}
	return c.svc
}

// Caller 返回当前工作区对应的非管理只读调用者身份。
func (c *Catalog) Caller() resource.Caller {
	if c == nil {
		return resource.Caller{}
	}
	return c.caller
}

// CallerForScope 基于当前工作区构造带业务作用域的非管理只读身份，绝不提升为管理身份。
func (c *Catalog) CallerForScope(storeID, brandID, teamID string) resource.Caller {
	if c == nil {
		return resource.Caller{}
	}
	return resource.Caller{
		Role:        resource.RoleReader,
		WorkspaceID: c.workspaceID,
		StoreID:     strings.TrimSpace(storeID),
		BrandID:     strings.TrimSpace(brandID),
		TeamID:      strings.TrimSpace(teamID),
	}
}

// ListDocs 列举当前工作区获准且启用的预置套件目录与文件摘要（不含正文）。
// suiteID 为空时列举全部获准预置套件；非空时只返回指定套件，拒绝跨套件或未知标识。
func (c *Catalog) ListDocs(ctx context.Context, suiteID string) ([]SuiteDocs, error) {
	if err := c.ensureReady(); err != nil {
		return nil, err
	}
	req := resource.SearchRequest{Source: SourceBuiltin}
	if strings.TrimSpace(suiteID) != "" {
		pkgID, ok := PackageID(suiteID)
		if !ok {
			return nil, fmt.Errorf("%w: %q", ErrUnknownSuite, suiteID)
		}
		req.PackageID = pkgID
	}

	items, err := retryBusy(ctx, func() ([]resource.SearchItem, error) {
		return c.svc.Search(ctx, c.caller, req)
	})
	if err != nil {
		return nil, err
	}

	out := make([]SuiteDocs, 0, len(items))
	for _, it := range items {
		sid, ok := SuiteID(it.Ref.PackageID)
		if !ok {
			continue
		}
		sd := SuiteDocs{
			SuiteID:        sid,
			Source:         it.Ref.Source,
			PackageID:      it.Ref.PackageID,
			Revision:       it.Ref.Revision,
			Title:          it.Title,
			Summary:        it.Summary,
			EntryPath:      it.Document,
			ManifestDigest: it.Ref.SHA256,
			Industries:     slices.Clone(it.Industries),
			Professions:    slices.Clone(it.Professions),
			Tags:           slices.Clone(it.Tags),
			Requires:       slices.Clone(it.Requires),
			Sections:       slices.Clone(it.Sections),
			Docs:           make([]DocEntry, 0, len(it.Assets)),
		}
		if meta, exists := c.metaByPkg[it.Ref.PackageID]; exists {
			sd.CapabilityID = meta.CapabilityID
			sd.ArtifactType = meta.ArtifactType
			sd.Effects = slices.Clone(meta.Effects)
		}
		for _, a := range it.Assets {
			sd.Docs = append(sd.Docs, DocEntry{
				SuiteID:   sid,
				Source:    it.Ref.Source,
				PackageID: it.Ref.PackageID,
				Revision:  it.Ref.Revision,
				RelPath:   a.RelPath,
				Kind:      a.Kind,
				ByteSize:  a.ByteSize,
				SHA256:    a.SHA256,
				IsEntry:   a.RelPath == it.Document,
			})
		}
		slices.SortFunc(sd.Docs, func(a, b DocEntry) int {
			if a.IsEntry != b.IsEntry {
				if a.IsEntry {
					return -1
				}
				return 1
			}
			return cmp.Compare(a.RelPath, b.RelPath)
		})
		out = append(out, sd)
	}
	slices.SortFunc(out, func(a, b SuiteDocs) int { return cmp.Compare(a.SuiteID, b.SuiteID) })
	return out, nil
}

// FetchFile 按套件标识、固定修订与相对路径精读获准文件（可查 coding 两份 JSON 说明，纯静态绝不执行）。
func (c *Catalog) FetchFile(ctx context.Context, suiteID string, revision int, relPath, expectedDigest string) (*ReadFileResult, error) {
	return c.ReadFile(ctx, ReadFileRequest{
		SuiteID:        suiteID,
		Revision:       revision,
		RelPath:        relPath,
		ExpectedDigest: expectedDigest,
	})
}

// ReadFile 按套件标识、固定修订精读获准文档、章节或静态 JSON 说明，严格隔离跨套件读取且绝不执行脚本或流程。
func (c *Catalog) ReadFile(ctx context.Context, req ReadFileRequest) (*ReadFileResult, error) {
	if err := c.ensureReady(); err != nil {
		return nil, err
	}
	spec, ok := findSuiteSpec(req.SuiteID)
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrUnknownSuite, req.SuiteID)
	}
	if req.Revision <= 0 {
		return nil, fmt.Errorf("%w: revision 必须为正整数", resource.ErrInvalidArgument)
	}
	if req.RelPath != "" {
		cleaned, err := cleanSuiteRelPath(req.RelPath)
		if err != nil {
			return nil, err
		}
		if cleaned == "resource.yaml" {
			return nil, fmt.Errorf("%w: 不允许直接读取内部清单 resource.yaml", resource.ErrForbidden)
		}
		req.RelPath = cleaned
	}

	fetched, err := retryBusy(ctx, func() (*resource.FetchResult, error) {
		return c.svc.Fetch(ctx, c.caller, resource.FetchRequest{
			Ref: resource.Ref{
				Source:    SourceBuiltin,
				PackageID: spec.packageID,
				Revision:  req.Revision,
				SectionID: strings.TrimSpace(req.SectionID),
				RelPath:   req.RelPath,
			},
			ExpectedDigest: strings.TrimSpace(req.ExpectedDigest),
			MaxBytes:       req.MaxBytes,
		})
	})
	if err != nil {
		return nil, err
	}
	if req.SectionID != "" && req.RelPath != "" && fetched.RelPath != req.RelPath {
		return nil, fmt.Errorf("%w: 章节 %s 不属于文件 %s", resource.ErrNotFound, req.SectionID, req.RelPath)
	}
	return &ReadFileResult{
		SuiteID:     spec.suiteID,
		Ref:         fetched.Ref,
		RelPath:     fetched.RelPath,
		ContentType: fetched.ContentType,
		SHA256:      fetched.SHA256,
		ByteSize:    fetched.ByteSize,
		Content:     fetched.Content,
		StaticOnly:  true,
	}, nil
}

func loadBootstrapState(statePath string) (bootstrapState, error) {
	st := bootstrapState{
		Version:    1,
		Packages:   map[string]bool{},
		Workspaces: map[string]map[string]bool{},
	}
	raw, err := os.ReadFile(statePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return st, nil
		}
		return bootstrapState{}, fmt.Errorf("builtins: 读取初始化状态失败: %w", err)
	}
	if err := json.Unmarshal(raw, &st); err != nil {
		return bootstrapState{}, fmt.Errorf("builtins: 解析初始化状态失败: %w", err)
	}
	if st.Packages == nil {
		st.Packages = map[string]bool{}
	}
	if st.Workspaces == nil {
		st.Workspaces = map[string]map[string]bool{}
	}
	return st, nil
}

func saveBootstrapStateAtomic(statePath string, st bootstrapState) error {
	raw, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(statePath)
	tmp, err := os.CreateTemp(dir, ".builtins-state-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, statePath); err != nil {
		return err
	}
	cleanup = false
	return filelock.SyncDir(dir)
}

func openRelationsRO(dbPath string) (*sql.DB, error) {
	p := filepath.ToSlash(dbPath)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	u := url.URL{
		Scheme:   "file",
		Path:     p,
		RawQuery: "mode=ro&_pragma=busy_timeout(3000)&_pragma=query_only(ON)",
	}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

func isSQLiteBusy(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "sqlite_busy") ||
		strings.Contains(msg, "database is locked") ||
		strings.Contains(msg, "database table is locked")
}

func retryBusy[T any](ctx context.Context, fn func() (T, error)) (T, error) {
	delay := 15 * time.Millisecond
	deadline := time.Now().Add(3 * time.Second)
	for {
		v, err := fn()
		if err == nil || !isSQLiteBusy(err) || time.Now().After(deadline) {
			return v, err
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			var zero T
			return zero, ctx.Err()
		case <-timer.C:
		}
		if delay < 100*time.Millisecond {
			delay += 15 * time.Millisecond
		}
	}
}
