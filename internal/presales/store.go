package presales

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

// 单店本地资料源的错误与契约。资料源只接受宿主预登记的受信店铺目录，
// 经预检后原子发布到既有资源服务；运行时按店铺独立修订读取，绝不回退到演示资料。
var (
	ErrStoreInvalid  = errors.New("presales: 单店资料不合法")
	ErrStoreExpired  = errors.New("presales: 单店资料已过期")
	ErrStoreChanged  = errors.New("presales: 预检后资料已变化，须重新预检")
	ErrStoreScope    = errors.New("presales: 单店资料与店铺、品牌或团队绑定不符")
	ErrStorePath     = errors.New("presales: 单店资料路径不在受信目录内")
	ErrStoreTooLarge = errors.New("presales: 单店资料超过大小上限")
)

const (
	// StoreSource 是单店资料在既有资源服务中的来源标识。
	StoreSource = "store"
	// StoreSchema 是单店 store.json 的当前结构版本。
	StoreSchema = 1
	// StoreMaxFileBytes 单文件默认上限。
	StoreMaxFileBytes int64 = 1 << 20
	// StoreMaxPackageBytes 单店资料包默认总上限。
	StoreMaxPackageBytes int64 = 8 << 20
	// StoreMaxProducts 单店资料包默认商品数上限。
	StoreMaxProducts = 5000
	// StoreMaxGuides 单店资料包默认品牌指南数上限。
	StoreMaxGuides = 500
	// StoreTimeSkew 允许的采集时间与当前时间偏差。
	StoreTimeSkew = 5 * time.Minute
)

// StorePackageID 把店铺标识映射为既有资源服务允许的包标识；不包含路径分隔符。
func StorePackageID(storeID string) string { return "store-" + strings.TrimSpace(storeID) }

// StoreProduct 是单店资料中的一条商品事实，附带该款的来源与采集时间。
// 嵌入的 Product 只承载既有运行时需要的事实字段；话术与品牌文案不进入这里。
type StoreProduct struct {
	Product
	Source      string    `json:"source"`
	CollectedAt time.Time `json:"collected_at"`
}

// StoreGuide 是品牌指南在 store.json 中的索引；正文按既有文档格式保存在 guides.md。
type StoreGuide struct {
	Style    string             `json:"style,omitempty"`
	FitBands map[string]FitBand `json:"fit_bands,omitempty"`
	ID       string             `json:"id"`
	Brand    string             `json:"brand"`
	Revision string             `json:"revision,omitempty"`
	SKUs     []string           `json:"skus,omitempty"`
	Tags     []string           `json:"tags,omitempty"`
	Section  string             `json:"section"`
}

// StoreMaterial 是一份单店资料包的逻辑内容，不含任何宿主路径。
type StoreMaterial struct {
	Platform    string
	Schema      int
	Store       string
	Revision    int
	Source      string
	CollectedAt time.Time
	ExpiresAt   time.Time
	Currency    string
	Brands      []string
	Team        string
	TeamRule    string
	Products    []StoreProduct
	Guides      []Guide
	Evidence    string
	Synthetic   bool
}

// StorePackage 是安全读取后的单店资料包，包含逻辑内容、原始文件与校验摘要。
type StorePackage struct {
	Material      StoreMaterial
	Files         map[string][]byte
	Warnings      []string
	DuplicateSKUs []string
	MissingGuides []string
	MixedCurrency []string
	Bytes         int64
}

// StoreLimits 控制单店目录读取与解析上限；零值使用默认上限。
type StoreLimits struct {
	MaxFileBytes    int64
	MaxPackageBytes int64
	MaxProducts     int
	MaxGuides       int
}

func (l StoreLimits) withDefaults() StoreLimits {
	if l.MaxFileBytes <= 0 {
		l.MaxFileBytes = StoreMaxFileBytes
	}
	if l.MaxPackageBytes <= 0 {
		l.MaxPackageBytes = StoreMaxPackageBytes
	}
	if l.MaxProducts <= 0 {
		l.MaxProducts = StoreMaxProducts
	}
	if l.MaxGuides <= 0 {
		l.MaxGuides = StoreMaxGuides
	}
	return l
}

// StorePreflightRequest 描述一次单店资料预检请求。Dir 必须位于宿主预登记的受信根目录内，
// 主体、店铺、团队与品牌用于绑定预检令牌；Revision 为 0 时采用目录声明的版本。
type StorePreflightRequest struct {
	Dir      string   `json:"dir"`
	Subject  string   `json:"subject"`
	Store    string   `json:"store"`
	Team     string   `json:"team"`
	Brands   []string `json:"brands"`
	Revision int      `json:"revision,omitempty"`
}

// StorePublishRequest 描述一次原子发布；必须回传预检得到的源摘要与预检令牌。
type StorePublishRequest struct {
	StorePreflightRequest
	SourceDigest    string `json:"source_digest"`
	PreflightDigest string `json:"preflight_digest"`
}

// StorePreflight 是只读预检报告；不产生任何持久化副作用。
type StorePreflight struct {
	Schema          int       `json:"schema"`
	Subject         string    `json:"subject"`
	Store           string    `json:"store"`
	Team            string    `json:"team"`
	Brands          []string  `json:"brands"`
	Revision        int       `json:"revision"`
	Source          string    `json:"source"`
	SourceDigest    string    `json:"source_digest"`
	PreflightDigest string    `json:"preflight_digest,omitempty"`
	CollectedAt     time.Time `json:"collected_at"`
	ExpiresAt       time.Time `json:"expires_at"`
	Currency        string    `json:"currency"`
	ProductCount    int       `json:"product_count"`
	GuideCount      int       `json:"guide_count"`
	UnknownPrice    int       `json:"unknown_price"`
	UnknownStock    int       `json:"unknown_stock"`
	OutOfStock      int       `json:"out_of_stock"`
	OffSale         int       `json:"off_sale"`
	DuplicateSKUs   []string  `json:"duplicate_skus,omitempty"`
	MissingGuides   []string  `json:"missing_guides,omitempty"`
	MixedCurrency   []string  `json:"mixed_currency,omitempty"`
	Warnings        []string  `json:"warnings,omitempty"`
	Bytes           int64     `json:"bytes"`
	Expired         bool      `json:"expired"`
	AlreadyExists   bool      `json:"already_exists"`
	Conflict        bool      `json:"conflict"`
}

// RefreshDigest 计算并写入预检令牌；令牌覆盖绑定、版本、源摘要、计数与警告。
func (p *StorePreflight) RefreshDigest() string {
	if p == nil {
		return ""
	}
	p.PreflightDigest = ""
	raw, err := json.Marshal(p)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	p.PreflightDigest = hex.EncodeToString(sum[:])
	return p.PreflightDigest
}

// StoreVersion 是当前生效的单店资料版本摘要。
type StoreVersion struct {
	Store        string    `json:"store"`
	Revision     int       `json:"revision"`
	Source       string    `json:"source"`
	SourceDigest string    `json:"source_digest"`
	Team         string    `json:"team"`
	Brands       []string  `json:"brands"`
	CollectedAt  time.Time `json:"collected_at"`
	ExpiresAt    time.Time `json:"expires_at"`
	Currency     string    `json:"currency"`
	Active       bool      `json:"active"`
	Styles       []string  `json:"-"`
}

// StoreSnapshot 是读取器返回的当前生效单店资料；实现方负责授权、撤权、磁盘摘要与修订核对。
type StoreSnapshot struct {
	published    bool
	Store        string
	Revision     int
	Source       string
	SourceDigest string
	Material     StoreMaterial
}

// StoreReader 按店铺读取当前生效资料。实现方不得接受模型提供的任意宿主路径。
type StoreReader interface {
	ReadActiveStore(ctx context.Context, storeID string) (StoreSnapshot, error)
}

// StoreReaderFunc 用函数适配 StoreReader。
type StoreReaderFunc func(ctx context.Context, storeID string) (StoreSnapshot, error)

func (f StoreReaderFunc) ReadActiveStore(ctx context.Context, storeID string) (StoreSnapshot, error) {
	return f(ctx, storeID)
}

// StoreMaterialService 是宿主接入单店资料的稳定 Go 服务契约。
// 预检不生效；发布原子切换；读取按店铺独立版本；撤权后旧引用立即失效。
type StoreMaterialService interface {
	Preflight(ctx context.Context, req StorePreflightRequest) (*StorePreflight, error)
	Publish(ctx context.Context, req StorePublishRequest) (*StoreVersion, error)
	Current(ctx context.Context, storeID, teamID string) (*StoreVersion, error)
	Revoke(ctx context.Context, storeID, teamID string) error
	DataSource(ctx context.Context, storeID, teamID string) (DataSource, error)
	Close() error
}

// StoreDataSource 把已发布单店资料适配为既有 presales.DataSource。
// 每次查询都重新读取当前生效修订，因此发布新价后复核能识别变价；话术只作为 TeamRule，
// 绝不合并进 Product，也不能覆写商品事实。
type StoreDataSource struct {
	Reader StoreReader
	Store  string
	Team   string
	Now    func() time.Time
}

// RestrictStoreStyles 固定已核准款号，在读取前拦截扩张或清空查询范围。
func RestrictStoreStyles(source DataSource, styles []string) DataSource {
	if len(styles) == 0 {
		return source
	}
	allowed := slices.Clone(styles)
	return DataSourceFunc(func(ctx context.Context, q Query) (Snapshot, error) {
		if len(q.Styles) == 0 || slices.ContainsFunc(q.Styles, func(style string) bool {
			return !slices.Contains(allowed, style)
		}) {
			return Snapshot{}, fmt.Errorf("%w: 请求款号超出本次咨询范围", ErrForbidden)
		}
		return source.Query(ctx, q)
	})
}

// Query 按 Scope 读取当前生效的单店资料；跨店、跨团队、过期或资料损坏均返回错误，不回退演示。
func (s *StoreDataSource) Query(ctx context.Context, q Query) (Snapshot, error) {
	if s == nil || s.Reader == nil {
		return Snapshot{}, fmt.Errorf("%w: 未注入单店资料读取器", ErrUnavailable)
	}
	store, team := strings.TrimSpace(q.Store), strings.TrimSpace(q.Team)
	if store == "" || team == "" {
		return Snapshot{}, fmt.Errorf("%w: store 与 team 必填", ErrForbidden)
	}
	if s.Store != "" && store != s.Store {
		return Snapshot{}, fmt.Errorf("%w: 禁止用 %s 店资料读取 %s 店", ErrForbidden, s.Store, store)
	}
	if s.Team != "" && team != s.Team {
		return Snapshot{}, fmt.Errorf("%w: 禁止用团队 %s 读取团队 %s", ErrForbidden, s.Team, team)
	}
	if err := ctx.Err(); err != nil {
		return Snapshot{}, err
	}
	snap, err := s.Reader.ReadActiveStore(ctx, store)
	if err != nil {
		return Snapshot{}, err
	}
	if snap.Store != store || snap.Material.Store != store || !validStorePlatform(store, snap.Material.Platform) {
		return Snapshot{}, fmt.Errorf("%w: 资料店铺与请求店铺不符", ErrForbidden)
	}
	if snap.Material.Team != team {
		return Snapshot{}, fmt.Errorf("%w: 资料团队与请求团队不符", ErrForbidden)
	}
	if snap.Revision <= 0 || snap.Material.Revision != snap.Revision {
		return Snapshot{}, fmt.Errorf("%w: 资料修订无效", ErrUnavailable)
	}
	if strings.TrimSpace(snap.Source) == "" || strings.TrimSpace(snap.SourceDigest) == "" {
		return Snapshot{}, fmt.Errorf("%w: 资料缺少来源标识或源摘要", ErrUnavailable)
	}
	now := time.Now()
	if s.Now != nil {
		now = s.Now()
	}
	if !now.Before(snap.Material.ExpiresAt) {
		return Snapshot{}, fmt.Errorf("%w: 店铺 %s 资料 Revision %d 已于 %s 过期",
			ErrStoreExpired, store, snap.Revision, snap.Material.ExpiresAt.Format(time.RFC3339))
	}
	products := make([]Product, 0, len(snap.Material.Products))
	productGuides := make(map[string]bool)
	for _, sp := range snap.Material.Products {
		if len(q.Styles) == 0 || slices.Contains(q.Styles, sp.Style) {
			products = append(products, sp.Product)
			productGuides[sp.Guide] = true
		}
	}
	guides := snap.Material.Guides
	if len(q.Styles) > 0 {
		guides = nil
		for _, guide := range snap.Material.Guides {
			if slices.Contains(q.Styles, guide.Style) || (guide.Style == "" && productGuides[guide.ID]) {
				guides = append(guides, guide)
			}
		}
	}
	return Snapshot{
		published:    snap.published,
		Source:       snap.Source,
		Revision:     strconv.Itoa(snap.Revision),
		SourceDigest: snap.SourceDigest,
		Store:        store,
		Team:         team,
		AsOf:         now,
		ExpiresAt:    &snap.Material.ExpiresAt,
		TeamRule:     snap.Material.TeamRule,
		Products:     products,
		Guides:       guides,
		Synthetic:    snap.Material.Synthetic,
	}, nil
}

// ValidateStoreFreshness 核对采集时间与时效；过期资料不得发布或继续当作当前事实。
func ValidateStoreFreshness(m StoreMaterial, now time.Time) error {
	if m.CollectedAt.IsZero() {
		return fmt.Errorf("%w: 缺少采集时间", ErrStoreInvalid)
	}
	if m.CollectedAt.After(now.Add(StoreTimeSkew)) {
		return fmt.Errorf("%w: 采集时间 %s 晚于当前时间", ErrStoreInvalid, m.CollectedAt.Format(time.RFC3339))
	}
	if !m.ExpiresAt.After(m.CollectedAt) {
		return fmt.Errorf("%w: 过期时间必须晚于采集时间", ErrStoreInvalid)
	}
	if !now.Before(m.ExpiresAt) {
		return fmt.Errorf("%w: 店铺 %s 资料 Revision %d 已于 %s 过期",
			ErrStoreExpired, m.Store, m.Revision, m.ExpiresAt.Format(time.RFC3339))
	}
	return nil
}

// VerifyStoreBinding 核对发布请求与资料中的店铺、团队、品牌和版本绑定。
func VerifyStoreBinding(m StoreMaterial, store, team string, brands []string, revision int) error {
	store, team = strings.TrimSpace(store), strings.TrimSpace(team)
	if store == "" || team == "" {
		return fmt.Errorf("%w: store 与 team 必填", ErrStoreScope)
	}
	if m.Store != store {
		return fmt.Errorf("%w: 资料店铺 %q 与发布店铺 %q 不符", ErrStoreScope, m.Store, store)
	}
	if m.Team != team {
		return fmt.Errorf("%w: 资料团队 %q 与发布团队 %q 不符", ErrStoreScope, m.Team, team)
	}
	if len(brands) == 0 {
		return fmt.Errorf("%w: 发布必须绑定至少一个品牌", ErrStoreScope)
	}
	if !sameStringSet(m.Brands, brands) {
		return fmt.Errorf("%w: 资料品牌 %v 与发布品牌 %v 不符", ErrStoreScope, m.Brands, brands)
	}
	if revision > 0 && m.Revision != revision {
		return fmt.Errorf("%w: 资料版本 %d 与发布版本 %d 不符", ErrStoreScope, m.Revision, revision)
	}
	return nil
}

// BuildStorePreflight 从已读取的资料包构造预检报告并计算预检令牌。
func BuildStorePreflight(
	pkg StorePackage,
	sourceDigest, subject, store, team string,
	brands []string,
	alreadyExists, conflict bool,
	now time.Time,
) *StorePreflight {
	m := pkg.Material
	p := &StorePreflight{
		Schema:        StoreSchema,
		Subject:       strings.TrimSpace(subject),
		Store:         strings.TrimSpace(store),
		Team:          strings.TrimSpace(team),
		Brands:        normalizeStrings(brands),
		Revision:      m.Revision,
		Source:        m.Source,
		SourceDigest:  strings.TrimSpace(sourceDigest),
		CollectedAt:   m.CollectedAt,
		ExpiresAt:     m.ExpiresAt,
		Currency:      m.Currency,
		ProductCount:  len(m.Products),
		GuideCount:    len(m.Guides),
		DuplicateSKUs: slices.Clone(pkg.DuplicateSKUs),
		MissingGuides: slices.Clone(pkg.MissingGuides),
		MixedCurrency: slices.Clone(pkg.MixedCurrency),
		Warnings:      slices.Clone(pkg.Warnings),
		Bytes:         pkg.Bytes,
		Expired:       !now.Before(m.ExpiresAt),
		AlreadyExists: alreadyExists,
		Conflict:      conflict,
	}
	for _, sp := range m.Products {
		switch {
		case sp.PriceFen == nil:
			p.UnknownPrice++
		case *sp.PriceFen < 0:
			p.Warnings = append(p.Warnings, "商品 "+sp.SKU+" 价格为负")
		}
		switch {
		case sp.Stock == nil:
			p.UnknownStock++
		case *sp.Stock == 0:
			p.OutOfStock++
		case *sp.Stock < 0:
			p.Warnings = append(p.Warnings, "商品 "+sp.SKU+" 库存为负")
		}
		if !sp.OnSale {
			p.OffSale++
		}
	}
	if p.UnknownPrice > 0 {
		p.Warnings = append(p.Warnings, fmt.Sprintf("%d 款价格未知，运行时将标记待核实", p.UnknownPrice))
	}
	if p.UnknownStock > 0 {
		p.Warnings = append(p.Warnings, fmt.Sprintf("%d 款库存未知，运行时将标记待核实", p.UnknownStock))
	}
	if p.ProductCount == 0 {
		p.Warnings = append(p.Warnings, "资料包没有商品")
	}
	p.RefreshDigest()
	return p
}

// VerifyStorePreflight 核对发布请求回传的源摘要与预检令牌是否仍对应当前资料与绑定。
func VerifyStorePreflight(req StorePublishRequest, report *StorePreflight) error {
	if report == nil {
		return fmt.Errorf("%w: 缺少预检报告", ErrStoreChanged)
	}
	if strings.TrimSpace(req.SourceDigest) == "" || strings.TrimSpace(req.PreflightDigest) == "" {
		return fmt.Errorf("%w: 发布必须回传预检源摘要与预检令牌", ErrStoreChanged)
	}
	if report.SourceDigest != strings.TrimSpace(req.SourceDigest) {
		return fmt.Errorf("%w: 资料源摘要已变化，须重新预检", ErrStoreChanged)
	}
	if err := VerifyStoreBinding(reportToMaterial(report), req.Store, req.Team, req.Brands, req.Revision); err != nil {
		return err
	}
	fresh := *report
	fresh.PreflightDigest = ""
	fresh.RefreshDigest()
	if fresh.PreflightDigest != strings.TrimSpace(req.PreflightDigest) {
		return fmt.Errorf("%w: 预检令牌与当前资料或绑定不一致，须重新预检", ErrStoreChanged)
	}
	return nil
}

func reportToMaterial(p *StorePreflight) StoreMaterial {
	return StoreMaterial{
		Store: p.Store, Revision: p.Revision, Team: p.Team, Brands: slices.Clone(p.Brands),
	}
}

func sameStringSet(a, b []string) bool {
	x, y := normalizeStrings(a), normalizeStrings(b)
	return slices.Equal(x, y)
}

func normalizeStrings(in []string) []string {
	out := make([]string, 0, len(in))
	for _, v := range in {
		if v = strings.TrimSpace(v); v != "" && !slices.Contains(out, v) {
			out = append(out, v)
		}
	}
	slices.Sort(out)
	return out
}

// PlatformStoreID reports whether id is a platform-qualified store identifier.
func PlatformStoreID(id string) bool {
	platform, shop, ok := strings.Cut(id, "~")
	return ok && len(id) <= 64 && platform == strings.TrimSpace(platform) && shop == strings.TrimSpace(shop) &&
		validLegacyStoreID(platform) && validLegacyStoreID(shop)
}

func validStoreID(storeID string) bool {
	return validLegacyStoreID(storeID) || PlatformStoreID(strings.TrimSpace(storeID))
}

func validStorePlatform(store, platform string) bool {
	if platform == "" {
		return validLegacyStoreID(store)
	}
	prefix, _, _ := strings.Cut(store, "~")
	return PlatformStoreID(store) && prefix == platform
}

func validLegacyStoreID(storeID string) bool {
	s := strings.TrimSpace(storeID)
	if s == "" || len(s) > 64 || s == "." || s == ".." || strings.Contains(s, "..") {
		return false
	}
	if strings.ContainsAny(s, `/\`) {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
		default:
			return false
		}
	}
	return true
}

func validCurrency(code string) bool {
	if len(code) != 3 {
		return false
	}
	for i := 0; i < len(code); i++ {
		if code[i] < 'A' || code[i] > 'Z' {
			return false
		}
	}
	return true
}

func cleanTags(tags []string) []string {
	out := make([]string, 0, len(tags))
	for _, t := range tags {
		if t = strings.TrimSpace(t); t != "" && !slices.Contains(out, t) {
			out = append(out, t)
		}
	}
	slices.Sort(out)
	return out
}

func sameProductFacts(a, b Product) bool {
	return a.Style == b.Style && a.Color == b.Color && a.Size == b.Size && a.SKU == b.SKU && a.Name == b.Name && a.Brand == b.Brand && a.Guide == b.Guide &&
		a.OnSale == b.OnSale && a.Currency == b.Currency && eqPtr(a.PriceFen, b.PriceFen) &&
		eqPtr(a.Stock, b.Stock) && sameTags(a.Tags, b.Tags) && a.Store == b.Store
}
