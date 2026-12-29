package builtins

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing/fstest"

	"go.yaml.in/yaml/v3"

	"teda/draft/suites"
	"teda/internal/presales"
	"teda/internal/resource"
)

// 预置来源、套件标识与映射到 internal/resource 的合法包标识（不含斜杠）。
const (
	SourceBuiltin      = resource.BuiltinSource
	PublisherBuiltinID = resource.BuiltinPublisher

	SuiteCodingID             = "teda/coding"
	SuiteCodingRevision       = 1
	CodingCapability          = "software.change"
	PackageCodingID           = "teda.coding"
	SuiteCustomerServiceID    = "teda/customer-service"
	SuiteCustomerServiceRev   = 2
	CustomerServiceCapability = "presales.recommend_draft"
	PackageCustomerService    = "teda.customer-service"
)

var (
	ErrUnknownSuite = errors.New("builtins: 未知的预置套件标识")
	ErrInvalidSuite = errors.New("builtins: 预置套件清单或材料不完整")
)

var (
	mdLinkRe            = regexp.MustCompile(`\[[^\]]+\]\(([^)\s]+)\)`)
	requiredPresalePart = []string{
		presales.PartClarify,
		presales.PartEvidence,
		presales.PartSelect,
		presales.PartCompose,
		presales.PartReview,
	}
)

type catalogFile struct {
	SchemaVersion int                `json:"schema_version"`
	Stage         string             `json:"stage"`
	Suites        []catalogSuiteMeta `json:"suites"`
}

type catalogSuiteMeta struct {
	PublisherID  string   `json:"publisher_id"`
	SuiteID      string   `json:"suite_id"`
	Revision     int      `json:"revision"`
	Title        string   `json:"title"`
	CapabilityID string   `json:"capability_id"`
	Entry        string   `json:"entry"`
	ArtifactType string   `json:"artifact_type"`
	Effects      []string `json:"effects"`
	SOP          *struct {
		ID      string `json:"id"`
		Execute string `json:"execute"`
		Verify  string `json:"verify"`
	} `json:"sop,omitempty"`
}

type builtinPackage struct {
	SuiteID      string
	PackageID    string
	Revision     int
	Title        string
	CapabilityID string
	ArtifactType string
	EntryPath    string
	Effects      []string
	FS           fs.FS
}

// Workbench 声明套件提供的工作台入口。声明不签发工程、角色或渠道操作权限。
type Workbench struct {
	Title      string
	Simulation bool
	Live       bool
}

type suiteSpec struct {
	workbench   Workbench
	suiteID     string
	packageID   string
	summary     string
	industries  []string
	professions []string
	baseTags    []string
	requires    []string
	collect     func(srcFS fs.FS, meta catalogSuiteMeta, entryPath string, entryBytes []byte) (map[string][]byte, []resource.ManifestAsset, []resource.ManifestSOP, error)
}

var builtinSuiteSpecs = []suiteSpec{
	{
		suiteID:     SuiteCodingID,
		workbench:   Workbench{Title: "编程工作台", Simulation: true, Live: true},
		packageID:   PackageCodingID,
		summary:     "编码套件只读总纲与执行/验收双图 JSON 说明（静态只读，不自动执行）。",
		industries:  []string{"software"},
		professions: []string{"engineer"},
		baseTags:    []string{"coding", "dag-sop", "patch"},
		requires:    []string{"workspace.read_granted@1", "context.read_granted@1", "verification.trusted@1", "permission.current@1"},
		collect:     collectCodingAssets,
	},
	{
		suiteID:     SuiteCustomerServiceID,
		workbench:   Workbench{Title: "客服工作台", Simulation: true},
		packageID:   PackageCustomerService,
		summary:     "女装售前推荐总纲与五篇分篇 SOP，先澄清预算再按需取证、选款、起草并复核，不发送不写入。",
		industries:  []string{"apparel"},
		professions: []string{"customer_service", "sales"},
		baseTags:    []string{"customer-service", "womenswear", "presales", "markdown-sop"},
		requires:    []string{"store.catalog", "store.availability", "brand.guide", "team.wording"},
		collect:     collectCustomerServiceAssets,
	},
}

func findSuiteSpec(id string) (suiteSpec, bool) {
	trimmed := strings.TrimSpace(id)
	for _, spec := range builtinSuiteSpecs {
		if trimmed == spec.suiteID || trimmed == spec.packageID {
			return spec, true
		}
	}
	return suiteSpec{}, false
}

// WorkbenchFor 返回本机内置套件的工作台，不依赖是否安装职业包。
func WorkbenchFor(suiteID string) (Workbench, bool) {
	spec, ok := findSuiteSpec(suiteID)
	return spec.workbench, ok && spec.workbench.Title != ""
}

// PackageID 将套件标识（如 teda/coding）映射为 internal/resource 允许的包标识（如 teda.coding）。
func PackageID(suiteID string) (string, bool) {
	spec, ok := findSuiteSpec(suiteID)
	return spec.packageID, ok
}

// SuiteID 将预置资源包标识还原为对外套件标识。
func SuiteID(packageID string) (string, bool) {
	spec, ok := findSuiteSpec(packageID)
	return spec.suiteID, ok
}

// PackageFS 构造指定预置套件的只读内存资源包文件系统（含 resource.yaml 与原文材料），
// 可直接交给 resource.Service.PreflightImportFS / ImportFromFS。
func PackageFS(suiteID string) (fs.FS, error) {
	spec, ok := findSuiteSpec(suiteID)
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrUnknownSuite, suiteID)
	}
	byFullID, err := loadCatalogMap(suites.FS)
	if err != nil {
		return nil, err
	}
	pkg, err := loadSpecPackage(suites.FS, byFullID, spec)
	if err != nil {
		return nil, err
	}
	return pkg.FS, nil
}

func loadSpecPackage(srcFS fs.FS, byFullID map[string]catalogSuiteMeta, spec suiteSpec) (builtinPackage, error) {
	meta, ok := byFullID[spec.suiteID]
	if !ok {
		return builtinPackage{}, fmt.Errorf("%w: catalog.json 缺少 %s", ErrInvalidSuite, spec.suiteID)
	}
	return buildBuiltinPackage(srcFS, spec, meta)
}

func loadCatalogMap(srcFS fs.FS) (map[string]catalogSuiteMeta, error) {
	if srcFS == nil {
		return nil, fmt.Errorf("%w: 源文件系统为空", ErrInvalidSuite)
	}
	rawCatalog, err := fs.ReadFile(srcFS, "catalog.json")
	if err != nil {
		return nil, fmt.Errorf("%w: 读取 catalog.json 失败: %v", ErrInvalidSuite, err)
	}
	var cat catalogFile
	if err := json.Unmarshal(rawCatalog, &cat); err != nil {
		return nil, fmt.Errorf("%w: 解析 catalog.json 失败: %v", ErrInvalidSuite, err)
	}
	if cat.SchemaVersion != 1 {
		return nil, fmt.Errorf("%w: 不支持的 catalog schema_version=%d", ErrInvalidSuite, cat.SchemaVersion)
	}
	byFullID := make(map[string]catalogSuiteMeta, len(cat.Suites))
	for _, s := range cat.Suites {
		fullID := strings.TrimSpace(s.PublisherID) + "/" + strings.TrimSpace(s.SuiteID)
		if fullID == "/" || s.Revision <= 0 || strings.TrimSpace(s.Entry) == "" {
			return nil, fmt.Errorf("%w: catalog 条目字段缺失: %+v", ErrInvalidSuite, s)
		}
		if _, dup := byFullID[fullID]; dup {
			return nil, fmt.Errorf("%w: catalog 存在重复套件 %s", ErrInvalidSuite, fullID)
		}
		byFullID[fullID] = s
	}
	return byFullID, nil
}

func loadBuiltinPackages(srcFS fs.FS) ([]builtinPackage, error) {
	byFullID, err := loadCatalogMap(srcFS)
	if err != nil {
		return nil, err
	}
	out := make([]builtinPackage, 0, len(builtinSuiteSpecs))
	for _, spec := range builtinSuiteSpecs {
		pkg, err := loadSpecPackage(srcFS, byFullID, spec)
		if err != nil {
			return nil, err
		}
		out = append(out, pkg)
	}
	return out, nil
}

func buildBuiltinPackage(srcFS fs.FS, spec suiteSpec, meta catalogSuiteMeta) (builtinPackage, error) {
	entryPath, entryBytes, err := readSuiteFile(srcFS, meta.Entry)
	if err != nil {
		return builtinPackage{}, err
	}
	extraFiles, extraAssets, sops, err := spec.collect(srcFS, meta, entryPath, entryBytes)
	if err != nil {
		return builtinPackage{}, err
	}

	files := make(map[string][]byte, len(extraFiles)+1)
	files[entryPath] = entryBytes
	maps.Copy(files, extraFiles)
	assets := make([]resource.ManifestAsset, 0, len(extraAssets)+1)
	assets = append(assets, resource.ManifestAsset{Path: entryPath, SHA256: sha256Hex(entryBytes), Type: "markdown"})
	assets = append(assets, extraAssets...)

	tags := append(slices.Clone(spec.baseTags), meta.CapabilityID, meta.ArtifactType)
	mf := resource.Manifest{
		ID:          spec.packageID,
		Revision:    meta.Revision,
		Title:       meta.Title,
		Summary:     spec.summary,
		Industries:  slices.Clone(spec.industries),
		Professions: slices.Clone(spec.professions),
		Tags:        tags,
		Document:    entryPath,
		SOPs:        sops,
		Assets:      assets,
		Requires:    slices.Clone(spec.requires),
	}
	pkgFS, err := assemblePackageFS(mf, files)
	if err != nil {
		return builtinPackage{}, err
	}
	return builtinPackage{
		SuiteID:      spec.suiteID,
		PackageID:    spec.packageID,
		Revision:     meta.Revision,
		Title:        meta.Title,
		CapabilityID: meta.CapabilityID,
		ArtifactType: meta.ArtifactType,
		EntryPath:    entryPath,
		Effects:      slices.Clone(meta.Effects),
		FS:           pkgFS,
	}, nil
}

func collectCodingAssets(srcFS fs.FS, meta catalogSuiteMeta, _ string, _ []byte) (map[string][]byte, []resource.ManifestAsset, []resource.ManifestSOP, error) {
	if meta.SOP == nil || strings.TrimSpace(meta.SOP.Execute) == "" || strings.TrimSpace(meta.SOP.Verify) == "" {
		return nil, nil, nil, fmt.Errorf("%w: %s 缺少 execute/verify JSON 声明", ErrInvalidSuite, SuiteCodingID)
	}
	files := make(map[string][]byte, 2)
	assets := make([]resource.ManifestAsset, 0, 2)
	for _, rawPath := range []string{meta.SOP.Execute, meta.SOP.Verify} {
		relPath, data, err := readSuiteFile(srcFS, rawPath)
		if err != nil {
			return nil, nil, nil, err
		}
		// 仅做静态 JSON 语法校验，绝不执行图中任何节点或引用。
		if !json.Valid(data) {
			return nil, nil, nil, fmt.Errorf("%w: %s 不是合法 JSON", ErrInvalidSuite, relPath)
		}
		files[relPath] = data
		assets = append(assets, resource.ManifestAsset{Path: relPath, SHA256: sha256Hex(data), Type: "data"})
	}
	return files, assets, nil, nil
}

func collectCustomerServiceAssets(srcFS fs.FS, _ catalogSuiteMeta, entryPath string, entryBytes []byte) (map[string][]byte, []resource.ManifestAsset, []resource.ManifestSOP, error) {
	partPaths, err := extractPresalesPartPaths(entryPath, string(entryBytes))
	if err != nil {
		return nil, nil, nil, err
	}
	files := make(map[string][]byte, len(requiredPresalePart))
	assets := make([]resource.ManifestAsset, 0, len(requiredPresalePart))
	sops := make([]resource.ManifestSOP, 0, len(requiredPresalePart))
	for _, part := range requiredPresalePart {
		relPath, ok := partPaths[part]
		if !ok {
			return nil, nil, nil, fmt.Errorf("%w: %s 总纲缺少必要分篇链接 %s", ErrInvalidSuite, entryPath, part)
		}
		data, err := fs.ReadFile(srcFS, relPath)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("%w: 缺少分篇 %s: %v", ErrInvalidSuite, relPath, err)
		}
		files[relPath] = data
		assets = append(assets, resource.ManifestAsset{Path: relPath, SHA256: sha256Hex(data), Type: "markdown"})
		sops = append(sops, resource.ManifestSOP{ID: part, Guide: relPath})
	}
	return files, assets, sops, nil
}

func readSuiteFile(srcFS fs.FS, rawPath string) (string, []byte, error) {
	cleaned, err := cleanSuiteRelPath(rawPath)
	if err != nil {
		return "", nil, err
	}
	data, err := fs.ReadFile(srcFS, cleaned)
	if err != nil {
		return "", nil, fmt.Errorf("%w: 缺少 %s: %v", ErrInvalidSuite, cleaned, err)
	}
	return cleaned, data, nil
}

// extractPresalesPartPaths 按与 internal/presales 相同的规则从总纲解析五篇分篇路径，跳过 example.md 等非分篇链接。
func extractPresalesPartPaths(entryPath, content string) (map[string]string, error) {
	baseDir := path.Dir(entryPath)
	out := make(map[string]string, len(requiredPresalePart))
	for _, m := range mdLinkRe.FindAllStringSubmatch(content, -1) {
		raw := strings.SplitN(m[1], "#", 2)[0]
		if raw == "" || strings.Contains(raw, "://") || strings.HasPrefix(raw, "/") || !strings.HasSuffix(raw, ".md") {
			continue
		}
		cleaned := path.Clean(path.Join(baseDir, raw))
		if isUnsafeRelPath(cleaned) {
			return nil, fmt.Errorf("%w: 总纲包含越界分篇引用 %q", ErrInvalidSuite, raw)
		}
		part := basePartName(cleaned)
		if !slices.Contains(requiredPresalePart, part) {
			continue
		}
		if prev, dup := out[part]; dup && prev != cleaned {
			return nil, fmt.Errorf("%w: 总纲分篇 %s 引用冲突：%q 与 %q", ErrInvalidSuite, part, prev, cleaned)
		}
		out[part] = cleaned
	}
	return out, nil
}

func isUnsafeRelPath(cleaned string) bool {
	return cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/")
}

func cleanSuiteRelPath(raw string) (string, error) {
	if raw == "" || strings.Contains(raw, `\`) || strings.HasPrefix(raw, "/") {
		return "", fmt.Errorf("%w: 非法相对路径 %q", resource.ErrPathUnsafe, raw)
	}
	cleaned := path.Clean(raw)
	if isUnsafeRelPath(cleaned) {
		return "", fmt.Errorf("%w: 越界相对路径 %q", resource.ErrPathUnsafe, raw)
	}
	return cleaned, nil
}

func basePartName(relPath string) string {
	if !strings.HasSuffix(relPath, ".md") {
		return ""
	}
	return strings.TrimSuffix(path.Base(relPath), ".md")
}

// assemblePackageFS 使用标准库 fstest.MapFS 装配只读内存资源包（不引入 testing 包）。
func assemblePackageFS(mf resource.Manifest, files map[string][]byte) (fs.FS, error) {
	mfBytes, err := yaml.Marshal(&mf)
	if err != nil {
		return nil, fmt.Errorf("%w: 序列化 resource.yaml 失败: %v", ErrInvalidSuite, err)
	}
	out := make(fstest.MapFS, len(files)+1)
	out["resource.yaml"] = &fstest.MapFile{Data: mfBytes, Mode: 0o444}
	for k, v := range files {
		out[k] = &fstest.MapFile{Data: bytes.Clone(v), Mode: 0o444}
	}
	return out, nil
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// SuiteManifestPackageID names the manifest carrier for an immutable builtin package.
func SuiteManifestPackageID(packageID string) string {
	return "bsp." + packageID
}

func suiteManifestPackage(pkg builtinPackage) (fs.FS, error) {
	manifest, err := yaml.Marshal(resource.SuiteManifest{
		SuiteKey: resource.SuiteKey{PublisherID: PublisherBuiltinID, SuiteID: strings.TrimPrefix(pkg.SuiteID, PublisherBuiltinID+"/")},
		Revision: strconv.Itoa(pkg.Revision),
		Entry:    pkg.CapabilityID,
		Requires: []resource.SuiteDependency{{
			Kind: "profession", Source: SourceBuiltin, Package: pkg.PackageID, Revision: pkg.Revision, Entry: "document",
		}},
		Output:  pkg.ArtifactType,
		Effects: pkg.Effects,
	})
	if err != nil {
		return nil, err
	}
	return assemblePackageFS(resource.Manifest{
		ID: SuiteManifestPackageID(pkg.PackageID), Revision: pkg.Revision, Title: pkg.Title, Suites: []string{"suite.yaml"},
	}, map[string][]byte{"suite.yaml": manifest})
}
