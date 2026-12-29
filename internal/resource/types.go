package resource

import (
	"errors"
	"time"
)

// 预定义错误，供上层 HTTP / MCP 适配层映射到协议状态码。
var (
	ErrConfirmationRequired = errors.New("resource: 套件变更需要有效确认")
	ErrForbidden            = errors.New("resource: 权限不足或访问已撤销")
	ErrNotFound             = errors.New("resource: 资源或修订不存在")
	ErrInvalidManifest      = errors.New("resource: 资源清单或包结构非法")
	ErrPathUnsafe           = errors.New("resource: 路径越界、绝对路径或包含符号链接")
	ErrRevisionConflict     = errors.New("resource: 同版本内容摘要冲突")
	ErrDigestMismatch       = errors.New("resource: 文件摘要校验不匹配")
	ErrBudgetExceeded       = errors.New("resource: 读取范围超出预算，请缩小选择")
	ErrDisabled             = errors.New("resource: 资源已停用")
	ErrUntrustedRoot        = errors.New("resource: 导入来源不在受控根目录白名单内")
	ErrInvalidArgument      = errors.New("resource: 参数无效")
)

// Role 区分管理端身份与普通检索身份。
type Role string

const (
	RoleAdmin  Role = "admin"
	RoleReader Role = "reader"
)

// Caller 表示本次请求的调用者身份与业务作用域。
type Caller struct {
	Role        Role   `json:"role"`
	WorkspaceID string `json:"workspace_id"`
	StoreID     string `json:"store_id,omitempty"`
	BrandID     string `json:"brand_id,omitempty"`
	TeamID      string `json:"team_id,omitempty"`
}

// Config 控制本地资源服务的存储根目录与受控导入白名单。
type Config struct {
	// RootDir 存放 relations.db 与 packages/ 目录。
	RootDir string
	// ReadOnly opens an existing catalog without creating files or running migrations.
	ReadOnly bool
	// TrustedImportRoots 允许执行目录导入的受控根目录白名单；为空时拒绝所有磁盘路径导入。
	TrustedImportRoots []string
	// DefaultMaxFetchBytes Fetch 未指定预算时的默认字节上限（默认 64KiB）。
	DefaultMaxFetchBytes int
}

// Manifest 对应资源包根目录的 resource.yaml。
type Manifest struct {
	ID          string          `yaml:"id" json:"id"`
	Revision    int             `yaml:"revision" json:"revision"`
	Title       string          `yaml:"title,omitempty" json:"title,omitempty"`
	Summary     string          `yaml:"summary,omitempty" json:"summary,omitempty"`
	Industries  []string        `yaml:"industries,omitempty" json:"industries,omitempty"`
	Professions []string        `yaml:"professions,omitempty" json:"professions,omitempty"`
	Tags        []string        `yaml:"tags,omitempty" json:"tags,omitempty"`
	Document    string          `yaml:"document,omitempty" json:"document,omitempty"`
	Page        string          `yaml:"page,omitempty" json:"page,omitempty"`
	Assets      []ManifestAsset `yaml:"assets,omitempty" json:"assets,omitempty"`
	SOPs        []ManifestSOP   `yaml:"sops,omitempty" json:"sops,omitempty"`
	Suites      []string        `yaml:"suites,omitempty" json:"suites,omitempty"`
	Entries     []ManifestEntry `yaml:"entries,omitempty" json:"entries,omitempty"`
	Requires    []string        `yaml:"requires,omitempty" json:"requires,omitempty"`
}

// ManifestAsset 声明资源包附带的静态附件。
type ManifestAsset struct {
	Path   string `yaml:"path" json:"path"`
	SHA256 string `yaml:"sha256,omitempty" json:"sha256,omitempty"`
	Type   string `yaml:"type,omitempty" json:"type,omitempty"`
}

// ManifestSOP 声明资源包附带的 SOP 入口。
type ManifestSOP struct {
	ID       string `yaml:"id" json:"id"`
	Guide    string `yaml:"guide" json:"guide"`
	Releases string `yaml:"releases,omitempty" json:"releases,omitempty"`
}

// SectionMeta 记录文档章节的定位与摘要，不含正文内容。
type SectionMeta struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	RelPath   string `json:"rel_path"`
	StartLine int    `json:"start_line"`
	EndLine   int    `json:"end_line"`
	ByteSize  int64  `json:"byte_size"`
	SHA256    string `json:"sha256"`
}

// AssetMeta 记录附件的相对路径与校验摘要，不含附件字节。
type AssetMeta struct {
	RelPath  string `json:"rel_path"`
	Kind     string `json:"kind"`
	ByteSize int64  `json:"byte_size"`
	SHA256   string `json:"sha256"`
}

// PreflightReport 为导入预检结果，不产生持久化副作用。
type PreflightReport struct {
	Source         string        `json:"source"`
	PackageID      string        `json:"package_id"`
	Revision       int           `json:"revision"`
	ManifestDigest string        `json:"manifest_digest"`
	FileCount      int           `json:"file_count"`
	Sections       []SectionMeta `json:"sections"`
	Assets         []AssetMeta   `json:"assets"`
	Requires       []string      `json:"requires"`
	AlreadyExists  bool          `json:"already_exists"`
	Conflict       bool          `json:"conflict"`
	Warnings       []string      `json:"warnings,omitempty"`
}

// ImportRequest 描述一次受控导入请求。
type ImportRequest struct {
	Source         string `json:"source"`
	SrcDir         string `json:"src_dir,omitempty"`
	IdempotencyKey string `json:"idempotency_key,omitempty"`
	Activate       bool   `json:"activate"`
	// PublisherID and LoadDependency come from the trusted import source registration.
	PublisherID             string                `json:"-"`
	LoadDependency          SuiteDependencyLoader `json:"-"`
	ExpectedPackageID       string                `json:"-"`
	ExpectedPackageRevision int                   `json:"-"`
	SuiteAccess             SuiteAccess           `json:"-"`
}

// Receipt 记录一次管理操作的持久化回执。
type Receipt struct {
	ReceiptID      string    `json:"receipt_id"`
	IdempotencyKey string    `json:"idempotency_key,omitempty"`
	Action         string    `json:"action"`
	Source         string    `json:"source"`
	PackageID      string    `json:"package_id"`
	Revision       int       `json:"revision"`
	ManifestDigest string    `json:"manifest_digest,omitempty"`
	Status         string    `json:"status"`
	Detail         string    `json:"detail,omitempty"`
	Reused         bool      `json:"reused,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
}

// GrantRequest 授予或撤销某个空间/业务绑定对指定资源包的访问权。
type GrantRequest struct {
	WorkspaceID string `json:"workspace_id"`
	Source      string `json:"source"`
	PackageID   string `json:"package_id"`
	// StoreID / BrandID / TeamID 为空表示跨店/通用授权；非空表示限定到具体业务对象。
	StoreID string `json:"store_id,omitempty"`
	BrandID string `json:"brand_id,omitempty"`
	TeamID  string `json:"team_id,omitempty"`
}

// TagUpdateRequest 修改某个资源包的标签覆盖与增删。
// 语义说明：
// - Industries / Professions / Tags（非 nil 时）：整体覆盖该维度的有效标签（传空切片 []string{} 表示清空该维度）。
// - AddIndustries / AddProfessions / AddTags：在当前有效标签基础上明确追加标签。
// - RemoveIndustries / RemoveProfessions / RemoveTags：从当前有效标签中明确删除指定标签（可与 Add* 组合更正旧标签）。
// 标签修改仅影响检索维度，绝不改变 workspace_grants 权限边界。
type TagUpdateRequest struct {
	Source            string   `json:"source"`
	PackageID         string   `json:"package_id"`
	Industries        []string `json:"industries,omitempty"`
	Professions       []string `json:"professions,omitempty"`
	Tags              []string `json:"tags,omitempty"`
	AddIndustries     []string `json:"add_industries,omitempty"`
	AddProfessions    []string `json:"add_professions,omitempty"`
	AddTags           []string `json:"add_tags,omitempty"`
	RemoveIndustries  []string `json:"remove_industries,omitempty"`
	RemoveProfessions []string `json:"remove_professions,omitempty"`
	RemoveTags        []string `json:"remove_tags,omitempty"`
}

// Ref 是指向某个资源包特定修订及可选章节/路径的稳定引用。
type Ref struct {
	Source    string `json:"source"`
	PackageID string `json:"package_id"`
	Revision  int    `json:"revision"`
	SectionID string `json:"section_id,omitempty"`
	RelPath   string `json:"rel_path,omitempty"`
	SHA256    string `json:"sha256,omitempty"`
}

// SearchRequest 控制受控列举与检索条件。
type SearchRequest struct {
	Source      string   `json:"source,omitempty"`
	PackageID   string   `json:"package_id,omitempty"`
	Industries  []string `json:"industries,omitempty"`
	Professions []string `json:"professions,omitempty"`
	Tags        []string `json:"tags,omitempty"`
	Query       string   `json:"query,omitempty"`
	Limit       int      `json:"limit,omitempty"`
}

// SearchItem 为检索返回的获准目录条目，不含正文。
type SearchItem struct {
	Ref          Ref           `json:"ref"`
	Title        string        `json:"title"`
	Summary      string        `json:"summary"`
	Document     string        `json:"document,omitempty"`
	Page         string        `json:"page,omitempty"`
	Industries   []string      `json:"industries,omitempty"`
	Professions  []string      `json:"professions,omitempty"`
	Tags         []string      `json:"tags,omitempty"`
	Sections     []SectionMeta `json:"sections,omitempty"`
	Assets       []AssetMeta   `json:"assets,omitempty"`
	Requires     []string      `json:"requires,omitempty"`
	MatchReasons []string      `json:"match_reasons,omitempty"`
	ScopeKind    string        `json:"scope_kind"`
}

// FetchRequest 控制按引用精读原文或静态附件。
type FetchRequest struct {
	Ref            Ref    `json:"ref"`
	ExpectedDigest string `json:"expected_digest,omitempty"`
	MaxBytes       int    `json:"max_bytes,omitempty"`
}

// FetchResult 返回校验通过后的原文片段或静态附件内容。
// InteractivePageBinding pins a package revision and its actual page bytes.
type InteractivePageBinding struct {
	Source     string `json:"source"`
	PackageID  string `json:"package_id"`
	Revision   int    `json:"revision"`
	SHA256     string `json:"sha256"`
	PageSHA256 string `json:"page_sha256,omitempty"`
}

type FetchResult struct {
	Ref         Ref    `json:"ref"`
	RelPath     string `json:"rel_path"`
	ContentType string `json:"content_type"`
	SHA256      string `json:"sha256"`
	ByteSize    int64  `json:"byte_size"`
	Content     []byte `json:"content"`
	StaticOnly  bool   `json:"static_only"`
}
