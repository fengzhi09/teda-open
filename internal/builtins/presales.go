package builtins

import (
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"teda/internal/presales"
	"teda/internal/resource"
)

// SyntheticDemoSourceID 标明 Presales 借用的合成动态货源来源，禁止误当作真实店铺事实。
const SyntheticDemoSourceID = "synthetic:demo-catalog"

// PresalesOptions 描述为女装售前推荐构造受控依赖时的作用域与数据源选择。
// 默认不启用合成演示；正式店铺资料源经 Source 注入时 AllowSynthetic 恒为 false，失败绝不回退演示。
type PresalesOptions struct {
	StoreID string
	BrandID string
	TeamID  string
	Source  presales.DataSource
	UseDemo bool
	Now     func() time.Time
}

// Presales 为当前工作区构造女装售前推荐依赖：
//   - 总纲与五篇分篇的摘要仅从获准目录元数据（Search）获取，构造阶段绝不读取任何分篇正文；
//   - 运行期间按需经 resource.Service.Fetch 精读实际总纲和必要分篇，实时核验权限、停用状态与摘要；
//   - 撤权或停用后，已构造的 Deps 也不能再查到文档；
//   - 为兼容既有演示入口，默认显式借用 presales.NewDemoCatalog 合成来源并标明 Synthetic=true；
//     正式单店接入请使用 PresalesWithSource 或 PresalesWithOptions。
func (c *Catalog) Presales(ctx context.Context) (presales.Deps, error) {
	return c.PresalesWithOptions(ctx, PresalesOptions{UseDemo: true})
}

// PresalesForScope 按指定店铺/品牌/团队作用域构造演示版女装售前推荐依赖，调用身份仍恒为非管理只读。
func (c *Catalog) PresalesForScope(ctx context.Context, storeID, brandID, teamID string) (presales.Deps, error) {
	return c.PresalesWithOptions(ctx, PresalesOptions{
		StoreID: storeID,
		BrandID: brandID,
		TeamID:  teamID,
		UseDemo: true,
	})
}

// PresalesWithSource 按指定店铺/品牌/团队作用域与正式单店数据源构造售前依赖；
// AllowSynthetic 恒为 false，数据源为空或读取失败时绝不回退到合成演示数据。
func (c *Catalog) PresalesWithSource(ctx context.Context, storeID, brandID, teamID string, source presales.DataSource) (presales.Deps, error) {
	if source == nil {
		return presales.Deps{}, fmt.Errorf("%w: 正式店铺数据源不能为空", presales.ErrUnavailable)
	}
	return c.PresalesWithOptions(ctx, PresalesOptions{
		StoreID: storeID,
		BrandID: brandID,
		TeamID:  teamID,
		Source:  source,
	})
}

// PresalesWithOptions 按显式选项构造女装售前依赖：
//   - 指定 Source 时强制 AllowSynthetic=false，禁止合成数据充当生产事实；
//   - 仅当未指定 Source 且显式设置 UseDemo=true 时才启用合成演示数据；
//   - 两者均未指定时拒绝构造，避免静默回退到演示数据。
func (c *Catalog) PresalesWithOptions(ctx context.Context, opts PresalesOptions) (presales.Deps, error) {
	if opts.Source != nil && opts.UseDemo {
		return presales.Deps{}, fmt.Errorf("%w: 不能同时指定正式数据源与合成演示模式", resource.ErrInvalidArgument)
	}
	if opts.Source == nil && !opts.UseDemo {
		return presales.Deps{}, fmt.Errorf("%w: 未指定正式数据源且未显式选择演示模式", presales.ErrUnavailable)
	}
	caller := c.CallerForScope(opts.StoreID, opts.BrandID, opts.TeamID)
	return c.presalesWithCaller(ctx, caller, opts.Source, opts.UseDemo, opts.Now)
}

func (c *Catalog) presalesWithCaller(ctx context.Context, baseCaller resource.Caller, source presales.DataSource, useDemo bool, nowFn func() time.Time) (presales.Deps, error) {
	if err := c.ensureReady(); err != nil {
		return presales.Deps{}, err
	}
	if err := ctx.Err(); err != nil {
		return presales.Deps{}, err
	}

	items, err := retryBusy(ctx, func() ([]resource.SearchItem, error) {
		return c.svc.Search(ctx, baseCaller, resource.SearchRequest{
			Source:    SourceBuiltin,
			PackageID: PackageCustomerService,
		})
	})
	if err != nil {
		return presales.Deps{}, err
	}
	if len(items) == 0 {
		return presales.Deps{}, fmt.Errorf("%w: %w: 套件 %s 未获授权或已停用", presales.ErrForbidden, resource.ErrForbidden, SuiteCustomerServiceID)
	}

	item := items[0]
	entryPath := strings.TrimSpace(item.Document)
	if entryPath == "" {
		return presales.Deps{}, fmt.Errorf("%w: 套件 %s 缺少总纲路径", ErrInvalidSuite, SuiteCustomerServiceID)
	}

	partPaths := map[string]string{presales.PartEntry: entryPath}
	docDigests := make(map[string]string, len(requiredPresalePart)+1)
	for _, a := range item.Assets {
		if a.RelPath == entryPath {
			docDigests[presales.PartEntry] = a.SHA256
			continue
		}
		if part := basePartName(a.RelPath); slices.Contains(requiredPresalePart, part) {
			partPaths[part] = a.RelPath
			docDigests[part] = a.SHA256
		}
	}
	if strings.TrimSpace(docDigests[presales.PartEntry]) == "" {
		return presales.Deps{}, fmt.Errorf("%w: 套件 %s 缺少总纲摘要", ErrInvalidSuite, SuiteCustomerServiceID)
	}

	pinnedRev := item.Ref.Revision
	pinnedSuite := presales.SuiteRef{
		ID:       SuiteCustomerServiceID,
		Revision: strconv.Itoa(pinnedRev),
	}

	allowSynthetic := false
	resolvedSource := source
	if resolvedSource == nil {
		if !useDemo {
			return presales.Deps{}, fmt.Errorf("%w: 未指定正式数据源且未显式选择演示模式", presales.ErrUnavailable)
		}
		demo := presales.NewDemoCatalog()
		demo.Source = SyntheticDemoSourceID
		resolvedSource = &syncDemoSource{cat: demo}
		allowSynthetic = true
	}

	return presales.Deps{
		Suite: pinnedSuite,
		Docs: &presalesResourceReader{
			cat:         c,
			baseCaller:  baseCaller,
			pinnedSuite: pinnedSuite,
			pinnedRev:   pinnedRev,
			partPaths:   partPaths,
		},
		DocDigests:     docDigests,
		EntryPath:      entryPath,
		Source:         resolvedSource,
		AllowSynthetic: allowSynthetic,
		Now:            nowFn,
	}, nil
}

type presalesResourceReader struct {
	cat         *Catalog
	baseCaller  resource.Caller
	pinnedSuite presales.SuiteRef
	pinnedRev   int
	partPaths   map[string]string
}

func (r *presalesResourceReader) ReadDoc(ctx context.Context, req presales.DocRequest) (presales.Doc, error) {
	if err := ctx.Err(); err != nil {
		return presales.Doc{}, err
	}
	// 严格固定套件与修订，拒绝任何跨套件或跨修订读取。
	if req.Ref.Suite != r.pinnedSuite {
		return presales.Doc{}, fmt.Errorf("%w: 禁止跨套件或跨修订读取 %+v", presales.ErrForbidden, req.Ref.Suite)
	}
	if (req.Scope.Suite.ID != "" || req.Scope.Suite.Revision != "") && req.Scope.Suite != r.pinnedSuite {
		return presales.Doc{}, fmt.Errorf("%w: 授权上下文套件 %+v 与固定套件不符", presales.ErrForbidden, req.Scope.Suite)
	}

	// 若已限定店铺或团队，禁止越权跨店/跨团队复用同一 DocReader。
	storeID, err := resolveScopeField(r.baseCaller.StoreID, req.Scope.Store, "店")
	if err != nil {
		return presales.Doc{}, err
	}
	teamID, err := resolveScopeField(r.baseCaller.TeamID, req.Scope.Team, "团队")
	if err != nil {
		return presales.Doc{}, err
	}
	brandID := r.baseCaller.BrandID
	if brandID == "" && len(req.Scope.Brands) == 1 {
		brandID = strings.TrimSpace(req.Scope.Brands[0])
	}

	allowedPath, ok := r.partPaths[req.Ref.Part]
	if !ok {
		return presales.Doc{}, fmt.Errorf("%w: 未知或未声明的分篇 %q", presales.ErrForbidden, req.Ref.Part)
	}
	relPath := allowedPath
	if strings.TrimSpace(req.Ref.Path) != "" {
		cleaned, err := cleanSuiteRelPath(req.Ref.Path)
		if err != nil {
			return presales.Doc{}, fmt.Errorf("%w: %v", presales.ErrForbidden, err)
		}
		if cleaned != allowedPath {
			return presales.Doc{}, fmt.Errorf("%w: 分篇 %s 路径 %q 与清单路径 %q 不符", presales.ErrForbidden, req.Ref.Part, cleaned, allowedPath)
		}
		relPath = cleaned
	}

	caller := r.cat.CallerForScope(storeID, brandID, teamID)
	fetched, err := retryBusy(ctx, func() (*resource.FetchResult, error) {
		return r.cat.svc.Fetch(ctx, caller, resource.FetchRequest{
			Ref: resource.Ref{
				Source:    SourceBuiltin,
				PackageID: PackageCustomerService,
				Revision:  r.pinnedRev,
				RelPath:   relPath,
			},
			ExpectedDigest: strings.TrimSpace(req.ExpectedSHA256),
		})
	})
	if err != nil {
		if errors.Is(err, resource.ErrForbidden) || errors.Is(err, resource.ErrDisabled) {
			return presales.Doc{}, fmt.Errorf("%w: %w", presales.ErrForbidden, err)
		}
		return presales.Doc{}, fmt.Errorf("%w: %w", presales.ErrUnavailable, err)
	}

	return presales.Doc{
		Ref: presales.DocRef{
			Suite: r.pinnedSuite,
			Part:  req.Ref.Part,
			Path:  path.Clean(fetched.RelPath),
		},
		Content:   string(fetched.Content),
		SHA256:    fetched.SHA256,
		Synthetic: false,
	}, nil
}

func resolveScopeField(pinned, requested, label string) (string, error) {
	req := strings.TrimSpace(requested)
	if pinned != "" {
		if req != "" && req != pinned {
			return "", fmt.Errorf("%w: 禁止跨%s读取（固定 %q，请求 %q）", presales.ErrForbidden, label, pinned, requested)
		}
		return pinned, nil
	}
	return req, nil
}

// syncDemoSource 串行化对非并发安全 presales.DemoCatalog 的查询，并恒标 Synthetic=true。
type syncDemoSource struct {
	mu  sync.Mutex
	cat *presales.DemoCatalog
}

func (s *syncDemoSource) Query(ctx context.Context, q presales.Query) (presales.Snapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	snap, err := s.cat.Query(ctx, q)
	if err != nil {
		return snap, err
	}
	snap.Synthetic = true
	if strings.TrimSpace(snap.Source) == "" {
		snap.Source = SyntheticDemoSourceID
	}
	return snap, nil
}
