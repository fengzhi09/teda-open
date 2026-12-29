package presales

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing/fstest"
	"time"
	"unicode"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"

	"teda/internal/resource"
)

const (
	storeFileCatalog  = "store.json"
	storeFileTeamRule = "team-rule.md"
	storeFileGuides   = "guides.md"
	storeFileEvidence = "evidence.md"
	storeAssetCatalog = "assets/store.json"
)

var allowedStoreFiles = []string{
	storeFileEvidence,
	storeFileGuides,
	storeFileCatalog,
	storeFileTeamRule,
}

// LocalStoreConfig 配置本地单店资料服务。
// 可传入宿主已有的 *resource.Service 共享同一 SQLite 关系库与 packages/ 目录，
// 也可仅指定 RootDir 由服务自行打开并在 Close 时关闭。
type LocalStoreConfig struct {
	Service      *resource.Service
	RootDir      string
	WorkspaceID  string
	TrustedRoots []string
	Limits       StoreLimits
	Now          func() time.Time
}

// LocalStoreService 实现 StoreMaterialService：
//   - 仅接受位于宿主预登记 TrustedRoots 内的单店目录；
//   - SQLite 仅经既有 resource.Service 保存版本关系、索引、授权与回执；
//   - 商品事实、品牌指南、团队话术与证据正文按既有 JSON 资产与 Markdown 文档保存；
//   - 预检只读不生效，发布原子切换店铺独立版本，撤权后旧引用立即阻断。
type LocalStoreService struct {
	svc          *resource.Service
	ownSvc       bool
	workspaceID  string
	trustedRoots []string
	limits       StoreLimits
	nowFn        func() time.Time
	mu           sync.Mutex
}

var _ StoreMaterialService = (*LocalStoreService)(nil)

// OpenLocalStoreService 打开或挂载本地单店资料服务。
func OpenLocalStoreService(cfg LocalStoreConfig) (*LocalStoreService, error) {
	wsID := strings.TrimSpace(cfg.WorkspaceID)
	if wsID == "" {
		return nil, fmt.Errorf("%w: workspace_id 不能为空", ErrStoreScope)
	}
	svc := cfg.Service
	ownSvc := false
	if svc == nil {
		if strings.TrimSpace(cfg.RootDir) == "" {
			return nil, fmt.Errorf("%w: RootDir 与 Service 不能同时为空", ErrStoreInvalid)
		}
		opened, err := resource.Open(resource.Config{RootDir: cfg.RootDir})
		if err != nil {
			return nil, fmt.Errorf("presales: 打开本地资料资源服务失败: %w", err)
		}
		svc, ownSvc = opened, true
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &LocalStoreService{
		svc:          svc,
		ownSvc:       ownSvc,
		workspaceID:  wsID,
		trustedRoots: slices.Clone(cfg.TrustedRoots),
		limits:       cfg.Limits.withDefaults(),
		nowFn:        nowFn,
	}, nil
}

// Close 关闭由本服务自行打开的资源服务；若复用外部 *resource.Service 则不代为关闭。
func (s *LocalStoreService) Close() error {
	if s == nil || !s.ownSvc || s.svc == nil {
		return nil
	}
	return s.svc.Close()
}

// Service 返回底层复用的 resource.Service（供宿主检查索引重建或审计回执）。
func (s *LocalStoreService) Service() *resource.Service {
	if s == nil {
		return nil
	}
	return s.svc
}

func (s *LocalStoreService) now() time.Time {
	if s != nil && s.nowFn != nil {
		return s.nowFn()
	}
	return time.Now()
}

func (s *LocalStoreService) adminCaller() resource.Caller {
	return resource.Caller{Role: resource.RoleAdmin, WorkspaceID: s.workspaceID}
}

func (s *LocalStoreService) readerCaller(storeID, teamID string) resource.Caller {
	return resource.Caller{
		Role:        resource.RoleReader,
		WorkspaceID: s.workspaceID,
		StoreID:     strings.TrimSpace(storeID),
		TeamID:      strings.TrimSpace(teamID),
	}
}

// CandidateScope 通过与发布相同的受控目录读取和校验逻辑提取待核对范围，不产生授权。
func (s *LocalStoreService) CandidateScope(ctx context.Context, dir string) (StorePreflightRequest, error) {
	if err := s.ensureReady(ctx); err != nil {
		return StorePreflightRequest{}, err
	}
	pkg, _, err := loadLocalStoreDir(dir, s.trustedRoots, s.limits, s.now())
	if err != nil {
		return StorePreflightRequest{}, err
	}
	m := pkg.Material
	return StorePreflightRequest{Store: m.Store, Team: m.Team, Brands: m.Brands, Revision: m.Revision}, nil
}

// Preflight 对受控单店目录执行只读预检，不写入磁盘、不改库、不切换生效版本。
func (s *LocalStoreService) Preflight(ctx context.Context, req StorePreflightRequest) (*StorePreflight, error) {
	if err := s.ensureReady(ctx); err != nil {
		return nil, err
	}
	report, _, _, err := s.preparePreflight(ctx, req)
	if err != nil {
		return nil, err
	}
	return report, nil
}

// Publish 重新核对源目录摘要、主体、店铺、团队、品牌、版本、预检令牌与时效后，
// 经既有 resource.Service 原子入库并切换该店铺的当前生效版本；任何失败都不影响上一有效版本。
func (s *LocalStoreService) Publish(ctx context.Context, req StorePublishRequest) (*StoreVersion, error) {
	if err := s.ensureReady(ctx); err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.SourceDigest) == "" || strings.TrimSpace(req.PreflightDigest) == "" {
		return nil, fmt.Errorf("%w: 发布必须回传预检源摘要与预检令牌", ErrStoreChanged)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	report, pkg, pkgFS, err := s.preparePreflight(ctx, req.StorePreflightRequest)
	if err != nil {
		return nil, err
	}
	if err := VerifyStorePreflight(req, report); err != nil {
		return nil, err
	}
	if report.Conflict {
		return nil, fmt.Errorf("%w: 店铺 %s 版本 %d 已存在且内容摘要不同", resource.ErrRevisionConflict, pkg.Material.Store, pkg.Material.Revision)
	}
	if err := ValidateStoreFreshness(pkg.Material, s.now()); err != nil {
		return nil, err
	}

	admin := s.adminCaller()
	pkgID := StorePackageID(pkg.Material.Store)
	tokenPrefix := report.PreflightDigest
	if len(tokenPrefix) > 16 {
		tokenPrefix = tokenPrefix[:16]
	}
	idemKey := fmt.Sprintf("store:%s@%d:%s", pkg.Material.Store, pkg.Material.Revision, tokenPrefix)

	if _, err := storeRetryBusy(ctx, func() (*resource.Receipt, error) {
		return s.svc.ImportFromFS(ctx, admin, resource.ImportRequest{
			Source:         StoreSource,
			IdempotencyKey: idemKey,
			Activate:       true,
		}, pkgFS, ".")
	}); err != nil {
		return nil, fmt.Errorf("presales: 原子发布店铺 %s 版本 %d 失败: %w", pkg.Material.Store, pkg.Material.Revision, err)
	}

	// 若此前整店被停用，显式重新发布时重新启用；随后按店铺+团队最小粒度授权。
	if _, err := storeRetryBusy(ctx, func() (*resource.Receipt, error) {
		return s.svc.SetEnabled(ctx, admin, StoreSource, pkgID, true)
	}); err != nil {
		return nil, fmt.Errorf("presales: 启用店铺 %s 资料包失败: %w", pkg.Material.Store, err)
	}
	if _, err := storeRetryBusy(ctx, func() (*resource.Receipt, error) {
		return s.svc.GrantAccess(ctx, admin, resource.GrantRequest{
			WorkspaceID: s.workspaceID,
			Source:      StoreSource,
			PackageID:   pkgID,
			StoreID:     pkg.Material.Store,
			TeamID:      pkg.Material.Team,
		})
	}); err != nil {
		return nil, fmt.Errorf("presales: 授权店铺 %s（团队 %s）访问失败: %w", pkg.Material.Store, pkg.Material.Team, err)
	}

	return &StoreVersion{
		Store:        pkg.Material.Store,
		Revision:     pkg.Material.Revision,
		Source:       pkg.Material.Source,
		SourceDigest: report.SourceDigest,
		Team:         pkg.Material.Team,
		Brands:       slices.Clone(pkg.Material.Brands),
		CollectedAt:  pkg.Material.CollectedAt,
		ExpiresAt:    pkg.Material.ExpiresAt,
		Currency:     pkg.Material.Currency,
		Active:       true,
	}, nil
}

// ReadPublishedStore returns the active, scoped snapshot through resource authorization.
func (s *LocalStoreService) ReadPublishedStore(ctx context.Context, storeID, teamID string) (StoreSnapshot, error) {
	if err := s.ensureReady(ctx); err != nil {
		return StoreSnapshot{}, err
	}
	storeID, teamID = strings.TrimSpace(storeID), strings.TrimSpace(teamID)
	if !validStoreID(storeID) || teamID == "" {
		return StoreSnapshot{}, fmt.Errorf("%w: store 与 team 必填且格式合法", ErrStoreScope)
	}
	return s.readActiveStore(ctx, storeID, teamID)
}

// Current 返回店铺当前获授权且生效的版本摘要；未发布、已撤权、停用或资料损坏均返回错误。
func (s *LocalStoreService) Current(ctx context.Context, storeID, teamID string) (*StoreVersion, error) {
	snap, err := s.ReadPublishedStore(ctx, storeID, teamID)
	if err != nil {
		return nil, err
	}
	styles := make([]string, 0, len(snap.Material.Products))
	for _, product := range snap.Material.Products {
		if product.Style != "" {
			styles = append(styles, product.Style)
		}
	}
	slices.Sort(styles)
	return &StoreVersion{
		Store:        snap.Store,
		Revision:     snap.Revision,
		Source:       snap.Source,
		SourceDigest: snap.SourceDigest,
		Team:         snap.Material.Team,
		Brands:       slices.Clone(snap.Material.Brands),
		CollectedAt:  snap.Material.CollectedAt,
		ExpiresAt:    snap.Material.ExpiresAt,
		Currency:     snap.Material.Currency,
		Active:       true,
		Styles:       slices.Compact(styles),
	}, nil
}

// Revoke 立即撤销店铺（指定团队或整店）的资料访问权；已构造的 DataSource 旧引用下次查询即被阻断，
// 重启后亦不自动恢复。
func (s *LocalStoreService) Revoke(ctx context.Context, storeID, teamID string) error {
	if err := s.ensureReady(ctx); err != nil {
		return err
	}
	storeID, teamID = strings.TrimSpace(storeID), strings.TrimSpace(teamID)
	if !validStoreID(storeID) {
		return fmt.Errorf("%w: 非法店铺标识 %q", ErrStoreScope, storeID)
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	admin := s.adminCaller()
	pkgID := StorePackageID(storeID)
	if teamID == "" {
		_, err := storeRetryBusy(ctx, func() (*resource.Receipt, error) {
			return s.svc.SetEnabled(ctx, admin, StoreSource, pkgID, false)
		})
		if err != nil {
			if errors.Is(err, resource.ErrNotFound) {
				return fmt.Errorf("%w: 店铺 %s 不存在", ErrForbidden, storeID)
			}
			return err
		}
		return nil
	}
	_, err := storeRetryBusy(ctx, func() (*resource.Receipt, error) {
		return s.svc.RevokeAccess(ctx, admin, resource.GrantRequest{
			WorkspaceID: s.workspaceID,
			Source:      StoreSource,
			PackageID:   pkgID,
			StoreID:     storeID,
			TeamID:      teamID,
		})
	})
	return err
}

// DataSource 返回绑定到指定店铺与团队的 presales.DataSource。
// 不缓存快照、不暴露任何宿主路径；每次 Query 均实时读取当前生效版本并核验权限、完整性与时效。
func (s *LocalStoreService) DataSource(ctx context.Context, storeID, teamID string) (DataSource, error) {
	if err := s.ensureReady(ctx); err != nil {
		return nil, err
	}
	storeID, teamID = strings.TrimSpace(storeID), strings.TrimSpace(teamID)
	if !validStoreID(storeID) || teamID == "" {
		return nil, fmt.Errorf("%w: store 与 team 必填且格式合法", ErrStoreScope)
	}
	return &StoreDataSource{
		Reader: StoreReaderFunc(func(qctx context.Context, reqStore string) (StoreSnapshot, error) {
			if strings.TrimSpace(reqStore) != storeID {
				return StoreSnapshot{}, fmt.Errorf("%w: 禁止跨店读取（固定 %q，请求 %q）", ErrForbidden, storeID, reqStore)
			}
			return s.readActiveStore(qctx, storeID, teamID)
		}),
		Store: storeID,
		Team:  teamID,
		Now:   s.now,
	}, nil
}

func (s *LocalStoreService) ensureReady(ctx context.Context) error {
	if s == nil || s.svc == nil {
		return fmt.Errorf("%w: 单店资料服务未初始化", ErrUnavailable)
	}
	return ctx.Err()
}

func (s *LocalStoreService) preparePreflight(ctx context.Context, req StorePreflightRequest) (*StorePreflight, StorePackage, fs.FS, error) {
	subject := strings.TrimSpace(req.Subject)
	store := strings.TrimSpace(req.Store)
	team := strings.TrimSpace(req.Team)
	brands := normalizeStrings(req.Brands)
	if subject == "" {
		return nil, StorePackage{}, nil, fmt.Errorf("%w: 发布主体 subject 必填", ErrStoreScope)
	}
	if !validStoreID(store) {
		return nil, StorePackage{}, nil, fmt.Errorf("%w: 店铺标识 %q 非法", ErrStoreScope, req.Store)
	}
	if !validScopeToken(team) {
		return nil, StorePackage{}, nil, fmt.Errorf("%w: 团队标识 %q 非法", ErrStoreScope, req.Team)
	}
	if len(brands) == 0 {
		return nil, StorePackage{}, nil, fmt.Errorf("%w: 至少绑定一个品牌", ErrStoreScope)
	}

	now := s.now()
	pkg, sourceDigest, err := loadLocalStoreDir(req.Dir, s.trustedRoots, s.limits, now)
	if err != nil {
		return nil, StorePackage{}, nil, err
	}
	if err := VerifyStoreBinding(pkg.Material, store, team, brands, req.Revision); err != nil {
		return nil, StorePackage{}, nil, err
	}
	if err := ValidateStoreFreshness(pkg.Material, now); err != nil {
		return nil, StorePackage{}, nil, err
	}

	pkgFS, err := assembleStorePackageFS(pkg, subject, sourceDigest)
	if err != nil {
		return nil, StorePackage{}, nil, err
	}
	resReport, err := storeRetryBusy(ctx, func() (*resource.PreflightReport, error) {
		return s.svc.PreflightImportFS(ctx, s.adminCaller(), StoreSource, pkgFS, ".")
	})
	if err != nil {
		return nil, StorePackage{}, nil, fmt.Errorf("presales: 资源服务预检失败: %w", err)
	}
	report := BuildStorePreflight(pkg, sourceDigest, subject, store, team, brands, resReport.AlreadyExists, resReport.Conflict, now)
	return report, pkg, pkgFS, nil
}

func (s *LocalStoreService) readActiveStore(ctx context.Context, storeID, teamID string) (StoreSnapshot, error) {
	caller := s.readerCaller(storeID, teamID)
	pkgID := StorePackageID(storeID)
	search := func() ([]resource.SearchItem, error) {
		return s.svc.Search(ctx, caller, resource.SearchRequest{Source: StoreSource, PackageID: pkgID})
	}
	items, err := storeRetryBusy(ctx, search)
	if err != nil {
		return StoreSnapshot{}, mapResourceReadErr(err)
	}
	if len(items) == 0 {
		return StoreSnapshot{}, fmt.Errorf("%w: 店铺 %s（团队 %s）资料未发布、未授权或已停用", ErrForbidden, storeID, teamID)
	}
	item := items[0]
	assetDigests := make(map[string]string, len(item.Assets))
	for _, a := range item.Assets {
		assetDigests[a.RelPath] = a.SHA256
	}

	fetchFile := func(relPath string) ([]byte, error) {
		want := assetDigests[relPath]
		if want == "" {
			return nil, fmt.Errorf("%w: 店铺 %s 版本 %d 缺少资产索引 %s", ErrUnavailable, storeID, item.Ref.Revision, relPath)
		}
		res, err := storeRetryBusy(ctx, func() (*resource.FetchResult, error) {
			return s.svc.Fetch(ctx, caller, resource.FetchRequest{
				Ref: resource.Ref{
					Source:    StoreSource,
					PackageID: pkgID,
					Revision:  item.Ref.Revision,
					RelPath:   relPath,
				},
				ExpectedDigest: want,
				MaxBytes:       int(s.limits.MaxFileBytes),
			})
		})
		if err != nil {
			return nil, mapResourceReadErr(err)
		}
		return res.Content, nil
	}

	rawCatalog, err := fetchFile(storeAssetCatalog)
	if err != nil {
		return StoreSnapshot{}, err
	}
	rawTeamRule, err := fetchFile(storeFileTeamRule)
	if err != nil {
		return StoreSnapshot{}, err
	}
	rawGuides, err := fetchFile(storeFileGuides)
	if err != nil {
		return StoreSnapshot{}, err
	}
	rawEvidence, err := fetchFile(storeFileEvidence)
	if err != nil {
		return StoreSnapshot{}, err
	}

	asset, material, err := parsePublishedStoreFiles(rawCatalog, rawTeamRule, rawGuides, rawEvidence, s.limits)
	if err != nil {
		return StoreSnapshot{}, fmt.Errorf("%w: 店铺 %s 版本 %d 资料损坏: %v", ErrUnavailable, storeID, item.Ref.Revision, err)
	}
	if asset.Store != storeID || material.Store != storeID {
		return StoreSnapshot{}, fmt.Errorf("%w: 资料店铺 %q 与授权店铺 %q 不符", ErrForbidden, asset.Store, storeID)
	}
	if asset.Team != teamID || material.Team != teamID {
		return StoreSnapshot{}, fmt.Errorf("%w: 资料团队 %q 与授权团队 %q 不符", ErrForbidden, asset.Team, teamID)
	}
	if asset.Revision != item.Ref.Revision {
		return StoreSnapshot{}, fmt.Errorf("%w: 资料版本 %d 与索引修订 %d 不一致", ErrUnavailable, asset.Revision, item.Ref.Revision)
	}
	current, err := storeRetryBusy(ctx, search)
	if err != nil {
		return StoreSnapshot{}, mapResourceReadErr(err)
	}
	if len(current) == 0 {
		return StoreSnapshot{}, fmt.Errorf("%w: 店铺资料在查询期间失去授权", ErrForbidden)
	}
	if current[0].Ref.Revision != item.Ref.Revision {
		return StoreSnapshot{}, fmt.Errorf("%w: 店铺资料在查询期间换版", ErrStoreChanged)
	}
	return StoreSnapshot{
		published:    true,
		Store:        storeID,
		Revision:     item.Ref.Revision,
		Source:       material.Source,
		SourceDigest: asset.SourceDigest,
		Material:     material,
	}, nil
}

func mapResourceReadErr(err error) error {
	if errors.Is(err, resource.ErrForbidden) || errors.Is(err, resource.ErrDisabled) {
		return fmt.Errorf("%w: %w", ErrForbidden, err)
	}
	return fmt.Errorf("%w: %w", ErrUnavailable, err)
}

// --- 源目录安全读取与校验 ---

type strictOptInt64 struct {
	set bool
	val *int64
}

func (o *strictOptInt64) UnmarshalJSON(b []byte) error {
	o.set = true
	if strings.TrimSpace(string(b)) == "null" {
		o.val = nil
		return nil
	}
	var v int64
	if err := json.Unmarshal(b, &v); err != nil {
		return fmt.Errorf("必须为整数分或 null: %w", err)
	}
	o.val = &v
	return nil
}

type strictOptInt struct {
	set bool
	val *int
}

func (o *strictOptInt) UnmarshalJSON(b []byte) error {
	o.set = true
	if strings.TrimSpace(string(b)) == "null" {
		o.val = nil
		return nil
	}
	var v int
	if err := json.Unmarshal(b, &v); err != nil {
		return fmt.Errorf("必须为整数或 null: %w", err)
	}
	o.val = &v
	return nil
}

type rawStoreCatalog struct {
	Platform    string            `json:"platform,omitempty"`
	Schema      int               `json:"schema"`
	Store       string            `json:"store"`
	Revision    int               `json:"revision"`
	Source      string            `json:"source"`
	CollectedAt string            `json:"collected_at"`
	ExpiresAt   string            `json:"expires_at"`
	Currency    string            `json:"currency"`
	Team        string            `json:"team"`
	Brands      []string          `json:"brands"`
	Guides      []StoreGuide      `json:"guides"`
	Products    []rawStoreProduct `json:"products"`
}

type rawStoreProduct struct {
	Style       string         `json:"style,omitempty"`
	Color       string         `json:"color,omitempty"`
	Size        string         `json:"size,omitempty"`
	Receipt     string         `json:"receipt"`
	Store       string         `json:"store"`
	SKU         string         `json:"sku"`
	Name        string         `json:"name"`
	Brand       string         `json:"brand"`
	Guide       string         `json:"guide"`
	Tags        []string       `json:"tags,omitempty"`
	OnSale      *bool          `json:"on_sale"`
	Currency    string         `json:"currency"`
	PriceFen    strictOptInt64 `json:"price_fen"`
	Stock       strictOptInt   `json:"stock"`
	Source      string         `json:"source"`
	CollectedAt string         `json:"collected_at"`
}

// publishedStoreAsset 持久化在资源包 assets/store.json 中；字段全部确定性，不含易变时间戳。
type publishedStoreAsset struct {
	Platform     string         `json:"platform,omitempty"`
	Schema       int            `json:"schema"`
	Subject      string         `json:"subject"`
	Store        string         `json:"store"`
	Revision     int            `json:"revision"`
	Source       string         `json:"source"`
	SourceDigest string         `json:"source_digest"`
	CollectedAt  string         `json:"collected_at"`
	ExpiresAt    string         `json:"expires_at"`
	Currency     string         `json:"currency"`
	Team         string         `json:"team"`
	Brands       []string       `json:"brands"`
	Guides       []StoreGuide   `json:"guides"`
	Products     []StoreProduct `json:"products"`
}

func loadLocalStoreDir(srcDir string, trustedRoots []string, limits StoreLimits, now time.Time) (StorePackage, string, error) {
	limits = limits.withDefaults()
	realDir, err := verifyTrustedStoreDir(srcDir, trustedRoots)
	if err != nil {
		return StorePackage{}, "", err
	}

	entries, err := os.ReadDir(realDir)
	if err != nil {
		return StorePackage{}, "", fmt.Errorf("%w: 读取目录失败", ErrStorePath)
	}
	files := make(map[string][]byte, len(allowedStoreFiles))
	var totalBytes int64
	for _, entry := range entries {
		name := entry.Name()
		if !slices.Contains(allowedStoreFiles, name) {
			return StorePackage{}, "", fmt.Errorf("%w: 目录包含未声明的文件或子目录 %q", ErrStoreInvalid, name)
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return StorePackage{}, "", fmt.Errorf("%w: 禁止符号链接 %q", ErrStorePath, name)
		}
		fullPath := filepath.Join(realDir, name)
		fi, err := os.Lstat(fullPath)
		if err != nil {
			return StorePackage{}, "", fmt.Errorf("%w: 无法访问文件 %q", ErrStorePath, name)
		}
		if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
			return StorePackage{}, "", fmt.Errorf("%w: 文件 %q 必须为普通文件且不能是符号链接", ErrStorePath, name)
		}
		if fi.Size() > limits.MaxFileBytes {
			return StorePackage{}, "", fmt.Errorf("%w: 文件 %q 大小 %d 超过单文件上限 %d", ErrStoreTooLarge, name, fi.Size(), limits.MaxFileBytes)
		}
		data, err := readFileLimited(fullPath, limits.MaxFileBytes)
		if err != nil {
			return StorePackage{}, "", err
		}
		totalBytes += int64(len(data))
		if totalBytes > limits.MaxPackageBytes {
			return StorePackage{}, "", fmt.Errorf("%w: 资料包总大小超过上限 %d", ErrStoreTooLarge, limits.MaxPackageBytes)
		}
		if !utf8.Valid(data) {
			return StorePackage{}, "", fmt.Errorf("%w: 文件 %q 不是有效 UTF-8 文本", ErrStoreInvalid, name)
		}
		files[name] = data
	}

	for _, reqName := range allowedStoreFiles {
		if _, ok := files[reqName]; !ok {
			return StorePackage{}, "", fmt.Errorf("%w: 缺少必需文件 %q", ErrStoreInvalid, reqName)
		}
	}

	pkg, err := parseSourceStoreFiles(files, totalBytes, limits, now)
	if err != nil {
		return StorePackage{}, "", err
	}
	return pkg, computeFilesDigest(files), nil
}

func verifyTrustedStoreDir(srcDir string, trustedRoots []string) (string, error) {
	if strings.TrimSpace(srcDir) == "" {
		return "", fmt.Errorf("%w: 目录路径不能为空", ErrStorePath)
	}
	if len(trustedRoots) == 0 {
		return "", fmt.Errorf("%w: 宿主未配置受控导入根目录", ErrStorePath)
	}
	absSrc, err := filepath.Abs(srcDir)
	if err != nil {
		return "", fmt.Errorf("%w: 路径非法", ErrStorePath)
	}
	fi, err := os.Lstat(absSrc)
	if err != nil {
		return "", fmt.Errorf("%w: 目录不存在或不可访问", ErrStorePath)
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("%w: 店铺目录不能是符号链接", ErrStorePath)
	}
	if !fi.IsDir() {
		return "", fmt.Errorf("%w: 导入目标必须是目录", ErrStorePath)
	}
	realSrc, err := filepath.EvalSymlinks(absSrc)
	if err != nil {
		return "", fmt.Errorf("%w: 无法解析目录路径", ErrStorePath)
	}
	for _, root := range trustedRoots {
		if strings.TrimSpace(root) == "" {
			continue
		}
		absRoot, err := filepath.Abs(root)
		if err != nil {
			continue
		}
		realRoot, err := filepath.EvalSymlinks(absRoot)
		if err != nil {
			continue
		}
		rel, err := filepath.Rel(realRoot, realSrc)
		if err != nil {
			continue
		}
		if rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))) {
			relAbs, absErr := filepath.Rel(absRoot, absSrc)
			if absErr != nil || (relAbs != "." && (relAbs == ".." || strings.HasPrefix(relAbs, ".."+string(filepath.Separator)))) {
				return "", fmt.Errorf("%w: 目录路径包含符号链接或越界跳转", ErrStorePath)
			}
			if err := ensureNoSymlinkChain(absRoot, relAbs); err != nil {
				return "", err
			}
			if err := ensureNoSymlinkChain(realRoot, rel); err != nil {
				return "", err
			}
			return realSrc, nil
		}
	}
	return "", fmt.Errorf("%w: 目录不在预登记的受信根目录白名单内", ErrStorePath)
}

func ensureNoSymlinkChain(root, rel string) error {
	fi, err := os.Lstat(root)
	if err != nil {
		return fmt.Errorf("%w: 根目录不可访问", ErrStorePath)
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%w: 根目录不能是符号链接", ErrStorePath)
	}
	if rel == "" || rel == "." {
		return nil
	}
	cur := root
	for _, seg := range strings.Split(filepath.ToSlash(rel), "/") {
		if seg == "" || seg == "." {
			continue
		}
		cur = filepath.Join(cur, seg)
		info, err := os.Lstat(cur)
		if err != nil {
			return fmt.Errorf("%w: 目录链不可访问", ErrStorePath)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: 目录路径链中禁止符号链接", ErrStorePath)
		}
	}
	return nil
}

func readFileLimited(fullPath string, maxBytes int64) ([]byte, error) {
	f, err := os.Open(fullPath)
	if err != nil {
		return nil, fmt.Errorf("%w: 打开文件失败", ErrStorePath)
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("%w: 读取文件失败", ErrStorePath)
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("%w: 文件大小超过单文件上限 %d", ErrStoreTooLarge, maxBytes)
	}
	return data, nil
}

func decodeStrictJSON(data []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return errors.New("JSON 后存在多余内容")
	}
	return nil
}

func parseSourceStoreFiles(files map[string][]byte, totalBytes int64, limits StoreLimits, now time.Time) (StorePackage, error) {
	var raw rawStoreCatalog
	if err := decodeStrictJSON(files[storeFileCatalog], &raw); err != nil {
		return StorePackage{}, fmt.Errorf("%w: 解析 %s 失败: %v", ErrStoreInvalid, storeFileCatalog, err)
	}
	if raw.Schema != StoreSchema {
		return StorePackage{}, fmt.Errorf("%w: 不支持的 schema=%d（期望 %d）", ErrStoreInvalid, raw.Schema, StoreSchema)
	}
	store := strings.TrimSpace(raw.Store)
	if !validStorePlatform(store, raw.Platform) {
		return StorePackage{}, fmt.Errorf("%w: 目录店铺标识与平台绑定无效", ErrStoreScope)
	}
	if raw.Revision <= 0 {
		return StorePackage{}, fmt.Errorf("%w: revision 必须为正整数", ErrStoreInvalid)
	}
	source := strings.TrimSpace(raw.Source)
	if source == "" || strings.HasPrefix(strings.ToLower(source), "synthetic:") {
		return StorePackage{}, fmt.Errorf("%w: 来源标识 %q 非法或为演示占位", ErrStoreInvalid, raw.Source)
	}
	team := strings.TrimSpace(raw.Team)
	if !validScopeToken(team) {
		return StorePackage{}, fmt.Errorf("%w: 团队标识 %q 非法", ErrStoreScope, raw.Team)
	}
	currency := strings.TrimSpace(raw.Currency)
	if !validCurrency(currency) {
		return StorePackage{}, fmt.Errorf("%w: 目录币种 %q 非法（须为 3 位大写币种码）", ErrStoreInvalid, raw.Currency)
	}
	collectedAt, err := parseRFC3339Required(raw.CollectedAt, "collected_at")
	if err != nil {
		return StorePackage{}, err
	}
	expiresAt, err := parseRFC3339Required(raw.ExpiresAt, "expires_at")
	if err != nil {
		return StorePackage{}, err
	}
	brands := normalizeStrings(raw.Brands)
	if len(brands) == 0 {
		return StorePackage{}, fmt.Errorf("%w: 目录必须声明至少一个品牌", ErrStoreScope)
	}
	if len(raw.Products) > limits.MaxProducts {
		return StorePackage{}, fmt.Errorf("%w: 商品数 %d 超过上限 %d", ErrStoreTooLarge, len(raw.Products), limits.MaxProducts)
	}
	if len(raw.Guides) > limits.MaxGuides {
		return StorePackage{}, fmt.Errorf("%w: 品牌指南数 %d 超过上限 %d", ErrStoreTooLarge, len(raw.Guides), limits.MaxGuides)
	}

	teamRule, err := extractTeamRuleText(files[storeFileTeamRule])
	if err != nil {
		return StorePackage{}, err
	}
	evidence := strings.TrimSpace(string(files[storeFileEvidence]))
	if evidence == "" {
		return StorePackage{}, fmt.Errorf("%w: %s 不能为空", ErrStoreInvalid, storeFileEvidence)
	}

	guides, guideByID, err := resolveGuides(raw.Guides, brands, files[storeFileGuides])
	if err != nil {
		return StorePackage{}, err
	}

	products := make([]StoreProduct, 0, len(raw.Products))
	seenSKU := make(map[string]Product, len(raw.Products))
	seenReceipt := make(map[string]string, len(raw.Products))
	var mixedCurrency []string
	var warnings []string

	for i, rp := range raw.Products {
		rowLabel := fmt.Sprintf("第 %d 条商品", i+1)
		pStore := strings.TrimSpace(rp.Store)
		if pStore == "" {
			return StorePackage{}, fmt.Errorf("%w: %s 缺少 store", ErrStoreScope, rowLabel)
		}
		if pStore != store {
			return StorePackage{}, fmt.Errorf("%w: 拒绝混店，%s（SKU=%q）属于店铺 %q 而非 %q", ErrStoreScope, rowLabel, rp.SKU, pStore, store)
		}
		sku := strings.TrimSpace(rp.SKU)
		receipt := strings.TrimSpace(rp.Receipt)
		name := strings.TrimSpace(rp.Name)
		if sku == "" || receipt == "" || name == "" {
			return StorePackage{}, fmt.Errorf("%w: %s 的 sku、receipt 与 name 均为必填", ErrStoreInvalid, rowLabel)
		}

		brand := strings.TrimSpace(rp.Brand)
		if brand == "" || !slices.Contains(brands, brand) {
			return StorePackage{}, fmt.Errorf("%w: 商品 %s 的品牌 %q 不在目录授权品牌 %v 内", ErrStoreScope, sku, rp.Brand, brands)
		}
		if rp.OnSale == nil {
			return StorePackage{}, fmt.Errorf("%w: 商品 %s 缺少 on_sale 布尔字段", ErrStoreInvalid, sku)
		}
		pCur := strings.TrimSpace(rp.Currency)
		if !validCurrency(pCur) {
			return StorePackage{}, fmt.Errorf("%w: 商品 %s 的币种 %q 非法", ErrStoreInvalid, sku, rp.Currency)
		}
		if pCur != currency {
			mixedCurrency = appendUnique(mixedCurrency, sku)
		}
		if !rp.PriceFen.set {
			return StorePackage{}, fmt.Errorf("%w: 商品 %s 缺少 price_fen（必填整数分或显式 null 表示未知）", ErrStoreInvalid, sku)
		}
		if rp.PriceFen.val != nil && *rp.PriceFen.val < 0 {
			return StorePackage{}, fmt.Errorf("%w: 商品 %s 价格不能为负: %d", ErrStoreInvalid, sku, *rp.PriceFen.val)
		}
		if !rp.Stock.set {
			return StorePackage{}, fmt.Errorf("%w: 商品 %s 缺少 stock（必填整数或显式 null 表示未知）", ErrStoreInvalid, sku)
		}
		if rp.Stock.val != nil && *rp.Stock.val < 0 {
			return StorePackage{}, fmt.Errorf("%w: 商品 %s 库存不能为负: %d", ErrStoreInvalid, sku, *rp.Stock.val)
		}
		pSource := strings.TrimSpace(rp.Source)
		if pSource == "" || strings.HasPrefix(strings.ToLower(pSource), "synthetic:") {
			return StorePackage{}, fmt.Errorf("%w: 商品 %s 来源 %q 非法", ErrStoreInvalid, sku, rp.Source)
		}
		pCollected, err := parseRFC3339Required(rp.CollectedAt, fmt.Sprintf("商品 %s collected_at", sku))
		if err != nil {
			return StorePackage{}, err
		}
		if pCollected.After(now.Add(StoreTimeSkew)) {
			return StorePackage{}, fmt.Errorf("%w: 商品 %s 采集时间 %s 晚于当前时间", ErrStoreInvalid, sku, pCollected.Format(time.RFC3339))
		}
		if pCollected.After(expiresAt) {
			return StorePackage{}, fmt.Errorf("%w: 商品 %s 采集时间晚于目录过期时间", ErrStoreInvalid, sku)
		}

		guideID := strings.TrimSpace(rp.Guide)
		gd, ok := guideByID[guideID]
		if guideID == "" || !ok {
			return StorePackage{}, fmt.Errorf("%w: 商品 %s 引用的品牌指南 %q 不存在", ErrStoreInvalid, sku, rp.Guide)
		}
		if gd.Brand != brand {
			return StorePackage{}, fmt.Errorf("%w: 商品 %s（品牌 %s）引用的指南 %s 属于品牌 %s", ErrStoreInvalid, sku, brand, guideID, gd.Brand)
		}

		if (rp.Style != "" || rp.Color != "" || rp.Size != "") &&
			(!validFitLabel(rp.Style) || !validFitLabel(rp.Color) || !validFitLabel(rp.Size)) {
			return StorePackage{}, fmt.Errorf("%w: 商品 %s 的款号、颜色和尺码必须同时有效", ErrStoreInvalid, sku)
		}
		prod := Product{
			Style: rp.Style, Color: rp.Color, Size: rp.Size,
			Receipt:  receipt,
			Store:    store,
			SKU:      sku,
			Name:     name,
			Brand:    brand,
			Guide:    guideID,
			Tags:     cleanTags(rp.Tags),
			OnSale:   *rp.OnSale,
			Currency: pCur,
			PriceFen: cloneStorePtr(rp.PriceFen.val),
			Stock:    cloneStorePtr(rp.Stock.val),
		}
		if prev, dup := seenSKU[sku]; dup {
			if !sameProductFacts(prev, prod) {
				return StorePackage{}, fmt.Errorf("%w: 重复商品 %s 且事实冲突", ErrStoreInvalid, sku)
			}
			return StorePackage{}, fmt.Errorf("%w: 重复商品 %s", ErrStoreInvalid, sku)
		}
		if prevSKU, dup := seenReceipt[receipt]; dup {
			return StorePackage{}, fmt.Errorf("%w: 重复商品回执 %q（同时出现在 %s 与 %s）", ErrStoreInvalid, receipt, prevSKU, sku)
		}
		seenSKU[sku] = prod
		seenReceipt[receipt] = sku
		products = append(products, StoreProduct{
			Product:     prod,
			Source:      pSource,
			CollectedAt: pCollected,
		})
	}

	if len(mixedCurrency) > 0 {
		warnings = append(warnings, fmt.Sprintf("%d 款商品币种与目录主币种 %s 不同，运行时将排除", len(mixedCurrency), currency))
	}

	mat := StoreMaterial{
		Schema:      StoreSchema,
		Platform:    raw.Platform,
		Store:       store,
		Revision:    raw.Revision,
		Source:      source,
		CollectedAt: collectedAt,
		ExpiresAt:   expiresAt,
		Currency:    currency,
		Brands:      brands,
		Team:        team,
		TeamRule:    teamRule,
		Products:    products,
		Guides:      guides,
		Evidence:    evidence,
		Synthetic:   false,
	}
	return StorePackage{
		Material:      mat,
		Files:         files,
		Warnings:      warnings,
		MixedCurrency: mixedCurrency,
		Bytes:         totalBytes,
	}, nil
}

func parsePublishedStoreFiles(rawCatalog, rawTeamRule, rawGuides, rawEvidence []byte, limits StoreLimits) (publishedStoreAsset, StoreMaterial, error) {
	if !utf8.Valid(rawCatalog) || !utf8.Valid(rawTeamRule) || !utf8.Valid(rawGuides) || !utf8.Valid(rawEvidence) {
		return publishedStoreAsset{}, StoreMaterial{}, errors.New("资料文件包含非法 UTF-8")
	}
	var asset publishedStoreAsset
	if err := decodeStrictJSON(rawCatalog, &asset); err != nil {
		return publishedStoreAsset{}, StoreMaterial{}, fmt.Errorf("解析已发布 %s 失败: %w", storeAssetCatalog, err)
	}
	if asset.Schema != StoreSchema || !validStorePlatform(asset.Store, asset.Platform) || asset.Revision <= 0 || !validScopeToken(asset.Team) {
		return publishedStoreAsset{}, StoreMaterial{}, errors.New("已发布资料元数据非法")
	}
	if strings.TrimSpace(asset.Source) == "" || strings.TrimSpace(asset.SourceDigest) == "" {
		return publishedStoreAsset{}, StoreMaterial{}, errors.New("已发布资料缺少来源或源摘要")
	}
	collectedAt, err := parseRFC3339Required(asset.CollectedAt, "collected_at")
	if err != nil {
		return publishedStoreAsset{}, StoreMaterial{}, err
	}
	expiresAt, err := parseRFC3339Required(asset.ExpiresAt, "expires_at")
	if err != nil {
		return publishedStoreAsset{}, StoreMaterial{}, err
	}
	brands := normalizeStrings(asset.Brands)
	if len(brands) == 0 || !validCurrency(asset.Currency) {
		return publishedStoreAsset{}, StoreMaterial{}, errors.New("已发布资料缺少品牌或币种非法")
	}
	if len(asset.Products) > limits.MaxProducts || len(asset.Guides) > limits.MaxGuides {
		return publishedStoreAsset{}, StoreMaterial{}, errors.New("已发布资料条目超过上限")
	}
	teamRule, err := extractTeamRuleText(rawTeamRule)
	if err != nil {
		return publishedStoreAsset{}, StoreMaterial{}, err
	}
	evidence := strings.TrimSpace(string(rawEvidence))
	if evidence == "" {
		return publishedStoreAsset{}, StoreMaterial{}, errors.New("已发布证据文档为空")
	}
	guides, guideByID, err := resolveGuides(asset.Guides, brands, rawGuides)
	if err != nil {
		return publishedStoreAsset{}, StoreMaterial{}, err
	}
	seenSKU := make(map[string]struct{}, len(asset.Products))
	for i := range asset.Products {
		p := asset.Products[i]
		if p.Store != asset.Store {
			return publishedStoreAsset{}, StoreMaterial{}, fmt.Errorf("已发布商品 %s 店铺 %q 与目录 %q 不符", p.SKU, p.Store, asset.Store)
		}
		if p.SKU == "" || p.Receipt == "" || p.Name == "" || !validCurrency(p.Currency) || strings.TrimSpace(p.Source) == "" || p.CollectedAt.IsZero() {
			return publishedStoreAsset{}, StoreMaterial{}, fmt.Errorf("已发布商品 %q 关键字段损坏", p.SKU)
		}
		if _, dup := seenSKU[p.SKU]; dup {
			return publishedStoreAsset{}, StoreMaterial{}, fmt.Errorf("已发布商品 %s 重复", p.SKU)
		}
		seenSKU[p.SKU] = struct{}{}
		if gd, ok := guideByID[p.Guide]; !ok || gd.Brand != p.Brand {
			return publishedStoreAsset{}, StoreMaterial{}, fmt.Errorf("已发布商品 %s 品牌指南绑定损坏", p.SKU)
		}
		if (p.PriceFen != nil && *p.PriceFen < 0) || (p.Stock != nil && *p.Stock < 0) {
			return publishedStoreAsset{}, StoreMaterial{}, fmt.Errorf("已发布商品 %s 价格或库存非法", p.SKU)
		}
	}
	return asset, StoreMaterial{
		Schema:      asset.Schema,
		Platform:    asset.Platform,
		Store:       asset.Store,
		Revision:    asset.Revision,
		Source:      asset.Source,
		CollectedAt: collectedAt,
		ExpiresAt:   expiresAt,
		Currency:    asset.Currency,
		Brands:      brands,
		Team:        asset.Team,
		TeamRule:    teamRule,
		Products:    asset.Products,
		Guides:      guides,
		Evidence:    evidence,
		Synthetic:   false,
	}, nil
}

func resolveGuides(specs []StoreGuide, brands []string, guidesMD []byte) ([]Guide, map[string]Guide, error) {
	sections, err := parseGuideSections(string(guidesMD))
	if err != nil {
		return nil, nil, err
	}
	guides := make([]Guide, 0, len(specs))
	byID := make(map[string]Guide, len(specs))
	for _, sg := range specs {
		id := strings.TrimSpace(sg.ID)
		brand := strings.TrimSpace(sg.Brand)
		secName := strings.TrimSpace(sg.Section)
		if id == "" || brand == "" || secName == "" {
			return nil, nil, fmt.Errorf("%w: 品牌指南的 id、brand、section 均必填", ErrStoreInvalid)
		}
		if _, dup := byID[id]; dup {
			return nil, nil, fmt.Errorf("%w: 品牌指南 ID %q 重复", ErrStoreInvalid, id)
		}
		if !slices.Contains(brands, brand) {
			return nil, nil, fmt.Errorf("%w: 品牌指南 %s 的品牌 %q 不在目录授权品牌内", ErrStoreScope, id, brand)
		}
		text, ok := sections[secName]
		if !ok || strings.TrimSpace(text) == "" {
			return nil, nil, fmt.Errorf("%w: %s 中缺少指南 %s 对应的章节 %q", ErrStoreInvalid, storeFileGuides, id, secName)
		}
		if sg.Style != "" || len(sg.FitBands) > 0 {
			if !validFitLabel(sg.Style) || !validFitBands(sg.FitBands) {
				return nil, nil, fmt.Errorf("%w: 指南 %s 的款号或尺码区间无效", ErrStoreInvalid, id)
			}
		}
		g := Guide{
			Style: sg.Style, FitBands: sg.FitBands,
			ID:       id,
			Brand:    brand,
			Revision: strings.TrimSpace(sg.Revision),
			SKUs:     cleanTags(sg.SKUs),
			Tags:     cleanTags(sg.Tags),
			Text:     text,
		}
		guides = append(guides, g)
		byID[id] = g
	}
	return guides, byID, nil
}

// parseGuideSections 按二级标题（## <section>）切分 guides.md；禁止同名章节歧义。
func parseGuideSections(md string) (map[string]string, error) {
	lines := strings.Split(strings.ReplaceAll(md, "\r\n", "\n"), "\n")
	out := make(map[string]string)
	var curName string
	var buf []string
	inFence := false
	flush := func() {
		if curName != "" {
			out[curName] = strings.TrimSpace(strings.Join(buf, "\n"))
		}
		curName, buf = "", nil
	}
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") {
			inFence = !inFence
		}
		if !inFence && strings.HasPrefix(trimmed, "## ") {
			flush()
			name := strings.TrimSpace(strings.TrimPrefix(trimmed, "## "))
			if name == "" {
				return nil, fmt.Errorf("%w: %s 存在空章节标题", ErrStoreInvalid, storeFileGuides)
			}
			if _, dup := out[name]; dup {
				return nil, fmt.Errorf("%w: %s 存在重复章节标题 %q", ErrStoreInvalid, storeFileGuides, name)
			}
			curName = name
			continue
		}
		if !inFence && strings.HasPrefix(trimmed, "# ") {
			flush()
			continue
		}
		if curName != "" {
			buf = append(buf, line)
		}
	}
	flush()
	if len(out) == 0 {
		return nil, fmt.Errorf("%w: %s 必须包含至少一个 ## 章节", ErrStoreInvalid, storeFileGuides)
	}
	return out, nil
}

// extractTeamRuleText 提取 team-rule.md 正文，仅用于填充 TeamRule，绝不解析或改写商品事实。
func extractTeamRuleText(raw []byte) (string, error) {
	lines := strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n")
	var body []string
	for _, line := range lines {
		t := strings.TrimSpace(line)
		if t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		body = append(body, t)
	}
	text := strings.TrimSpace(strings.Join(body, "\n"))
	if text == "" {
		return "", fmt.Errorf("%w: %s 缺少团队话术正文", ErrStoreInvalid, storeFileTeamRule)
	}
	return text, nil
}

func assembleStorePackageFS(pkg StorePackage, subject, sourceDigest string) (fs.FS, error) {
	m := pkg.Material
	var raw rawStoreCatalog
	if err := decodeStrictJSON(pkg.Files[storeFileCatalog], &raw); err != nil {
		return nil, err
	}
	normGuides := make([]StoreGuide, 0, len(raw.Guides))
	for _, sg := range raw.Guides {
		normGuides = append(normGuides, StoreGuide{
			Style: sg.Style, FitBands: sg.FitBands,
			ID:       strings.TrimSpace(sg.ID),
			Brand:    strings.TrimSpace(sg.Brand),
			Revision: strings.TrimSpace(sg.Revision),
			SKUs:     cleanTags(sg.SKUs),
			Tags:     cleanTags(sg.Tags),
			Section:  strings.TrimSpace(sg.Section),
		})
	}
	asset := publishedStoreAsset{
		Schema:       m.Schema,
		Platform:     m.Platform,
		Subject:      strings.TrimSpace(subject),
		Store:        m.Store,
		Revision:     m.Revision,
		Source:       m.Source,
		SourceDigest: sourceDigest,
		CollectedAt:  m.CollectedAt.UTC().Format(time.RFC3339Nano),
		ExpiresAt:    m.ExpiresAt.UTC().Format(time.RFC3339Nano),
		Currency:     m.Currency,
		Team:         m.Team,
		Brands:       slices.Clone(m.Brands),
		Guides:       normGuides,
		Products:     m.Products,
	}
	assetBytes, err := json.MarshalIndent(asset, "", "  ")
	if err != nil {
		return nil, err
	}
	assetBytes = append(assetBytes, '\n')

	pkgFiles := map[string][]byte{
		storeFileEvidence: bytes.Clone(pkg.Files[storeFileEvidence]),
		storeFileTeamRule: bytes.Clone(pkg.Files[storeFileTeamRule]),
		storeFileGuides:   bytes.Clone(pkg.Files[storeFileGuides]),
		storeAssetCatalog: assetBytes,
	}

	tags := []string{"presales-store", "store:" + m.Store, "team:" + m.Team}
	for _, b := range m.Brands {
		tags = append(tags, "brand:"+b)
	}
	mf := resource.Manifest{
		ID:          StorePackageID(m.Store),
		Revision:    m.Revision,
		Title:       fmt.Sprintf("单店资料 · %s（v%d）", m.Store, m.Revision),
		Summary:     fmt.Sprintf("店铺 %s 团队 %s 资料版本 %d，来源 %s，商品 %d 款", m.Store, m.Team, m.Revision, m.Source, len(m.Products)),
		Industries:  []string{"apparel"},
		Professions: []string{"customer_service", "sales"},
		Tags:        tags,
		Document:    storeFileEvidence,
		SOPs: []resource.ManifestSOP{
			{ID: "team-rule", Guide: storeFileTeamRule},
			{ID: "guides", Guide: storeFileGuides},
		},
		Assets: []resource.ManifestAsset{
			{Path: storeFileEvidence, SHA256: sha256Bytes(pkgFiles[storeFileEvidence]), Type: "markdown"},
			{Path: storeFileTeamRule, SHA256: sha256Bytes(pkgFiles[storeFileTeamRule]), Type: "markdown"},
			{Path: storeFileGuides, SHA256: sha256Bytes(pkgFiles[storeFileGuides]), Type: "markdown"},
			{Path: storeAssetCatalog, SHA256: sha256Bytes(pkgFiles[storeAssetCatalog]), Type: "data"},
		},
		Requires: []string{"store.catalog", "brand.guide", "team.wording"},
	}
	mfBytes, err := yaml.Marshal(&mf)
	if err != nil {
		return nil, err
	}

	out := make(fstest.MapFS, len(pkgFiles)+1)
	out["resource.yaml"] = &fstest.MapFile{Data: mfBytes, Mode: 0o444}
	for rel, data := range pkgFiles {
		out[path.Clean(rel)] = &fstest.MapFile{Data: data, Mode: 0o444}
	}
	return out, nil
}

func computeFilesDigest(files map[string][]byte) string {
	names := make([]string, 0, len(files))
	for k := range files {
		names = append(names, k)
	}
	slices.SortFunc(names, cmp.Compare)
	h := sha256.New()
	for _, name := range names {
		data := files[name]
		_, _ = fmt.Fprintf(h, "%s:%d:%s\n", name, len(data), sha256Bytes(data))
	}
	return hex.EncodeToString(h.Sum(nil))
}

func sha256Bytes(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func parseRFC3339Required(raw, field string) (time.Time, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, fmt.Errorf("%w: %s 必填", ErrStoreInvalid, field)
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}, fmt.Errorf("%w: %s 时间格式非法（须 RFC3339）: %v", ErrStoreInvalid, field, err)
	}
	return t, nil
}

func validScopeToken(s string) bool {
	if s == "" || len(s) > 128 || strings.Contains(s, "..") || strings.ContainsAny(s, `/\`) {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			return false
		}
	}
	return true
}

func cloneStorePtr[T any](p *T) *T {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func isStoreSQLiteBusy(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "sqlite_busy") ||
		strings.Contains(msg, "database is locked") ||
		strings.Contains(msg, "database table is locked")
}

func storeRetryBusy[T any](ctx context.Context, fn func() (T, error)) (T, error) {
	delay := 15 * time.Millisecond
	deadline := time.Now().Add(3 * time.Second)
	for {
		v, err := fn()
		if err == nil || !isStoreSQLiteBusy(err) || time.Now().After(deadline) {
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
