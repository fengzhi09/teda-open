package resourceapi

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"log/slog"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"teda/internal/resource"
)

// 协议与服务常量。
const (
	ProtocolVersion   = "2026-07-28"
	ServerName        = "teda-mcp"
	ServerVersion     = "0.5.0"
	APIVersion        = "1"
	SkillsExtensionID = "io.modelcontextprotocol/skills"
	DefaultTokenEnv   = "TEDA_MCP_TOKEN"
)

// HTTP POST /api/func_routes 统一分发函数名。
const (
	FuncSearch            = "resource.search"
	FuncFetch             = "resource.fetch"
	FuncSkillList         = "resource.skill.list"
	FuncSkillGet          = "resource.skill.get"
	FuncGuide             = "resource.guide"
	FuncAskUser           = "resource.ask_user"
	FuncFSList            = "resource.fs.list"
	FuncFSRead            = "resource.fs.read"
	FuncAdminPreflight    = "resource.admin.preflight"
	FuncAdminImport       = "resource.admin.import"
	FuncAdminUpdateTags   = "resource.admin.update_tags"
	FuncAdminSetEnabled   = "resource.admin.set_enabled"
	FuncAdminRollback     = "resource.admin.rollback"
	FuncAdminGrant        = "resource.admin.grant"
	FuncAdminRevoke       = "resource.admin.revoke"
	FuncAdminGetReceipt   = "resource.admin.receipt"
	FuncAdminRebuildIndex = "resource.admin.rebuild_index"
)

// MCP 工具名常量（读、系统与管理三类清晰隔离）。
const (
	ToolSearch            = "teda_resource_search"
	ToolFetch             = "teda_resource_fetch"
	ToolSkillList         = "teda_skill_list"
	ToolSkillGet          = "teda_skill_get"
	ToolGuide             = "teda_guide"
	ToolAskUser           = "teda_ask_user"
	ToolFSList            = "teda_fs_list"
	ToolFSRead            = "teda_fs_read"
	ToolAdminPreflight    = "teda_admin_preflight"
	ToolAdminImport       = "teda_admin_import"
	ToolAdminUpdateTags   = "teda_admin_update_tags"
	ToolAdminSetEnabled   = "teda_admin_set_enabled"
	ToolAdminRollback     = "teda_admin_rollback"
	ToolAdminGrant        = "teda_admin_grant"
	ToolAdminRevoke       = "teda_admin_revoke"
	ToolAdminGetReceipt   = "teda_admin_receipt"
	ToolAdminRebuildIndex = "teda_admin_rebuild_index"
)

// ImportSource 表示由受信启动器显式登记的导入来源别名，防止请求方传入任意宿主路径。
type ImportSource struct {
	Source      string
	Dir         string
	FS          fs.FS
	SubDir      string
	PublisherID string
	SuiteAccess resource.SuiteAccess
	PackageID   string
	Revision    int
}

// SuiteToolHook 便于 T28 套件复用同一个 Dispatcher/MCP 装配结构，按目标来源或包挂载受控工具。
type SuiteToolHook struct {
	Source      string
	PackageID   string
	Tool        *mcp.Tool
	RequireRead bool
	Handler     func(ctx context.Context, binding Binding, args map[string]any) (any, error)
	// Qualifier 非空时取代来源/包判据，供发现过滤与直呼共用同一实时资格判断。
	Qualifier func(binding Binding) bool
	// Preflight 仅用于受限验证 hook：在 SDK 参数模式校验前执行，只返回固定错误，不反射入参。
	Preflight  func(rawArgs json.RawMessage) error
	register   func(server *mcp.Server)
	definition func() (*mcp.Tool, error)
}

// Config 控制 resourceapi.Dispatcher 与 MCP/HTTP 适配层的注入参数。
type Config struct {
	ProjectFiles         *ProjectFileConfig
	Resources            *resource.Service
	Authorizer           Authorizer
	ImportAliases        map[string]ImportSource
	ReadOnlyDir          string
	DefaultMaxFetchBytes int
	MaxInlineHintBytes   int
	EnableResources      *bool
	EnableSkills         *bool
	SuiteHooks           []SuiteToolHook
	// PersonVerifyHooks 仅由受信目标装配追加，与套件来源判据分开。
	PersonVerifyHooks []SuiteToolHook
	SuiteEntitlement  resource.SuiteEntitlementCheck
	SuiteTerms        resource.SuiteTermsLookup
	AskUserHandler    func(ctx context.Context, binding Binding, in AskUserInput) (*AskUserOutput, error)
	// AskObserver 在目标授权前接收每次已绑定身份并完成解码的 MCP 提问。宿主须保证并发调用安全。
	AskObserver func(AskInitiation)
	// ResolveAskRoute 和提问观察回调同时设置时注册跨层提问工具。
	ResolveAskRoute   AskRouteResolver
	AskObservationKey [32]byte
	RecordAskActivity func(context.Context, AskActivity) error
	Logger            *slog.Logger
	RedactSecrets     []string
}

func boolDefault(v *bool, fallback bool) bool {
	if v == nil {
		return fallback
	}
	return *v
}

// SearchInput 复用底层 resource.SearchRequest，避免跨层重复结构与字段拷贝。
type SearchInput = resource.SearchRequest

// SearchEntry 包装 internal/resource.SearchItem，补充稳定的资源 URI 与 Skill URI。
type SearchEntry struct {
	resource.SearchItem
	ResourceURI string `json:"resource_uri"`
	SkillURI    string `json:"skill_uri"`
}

// SearchOutput 是统一检索结果（仅目录、章节与附件摘要，不含正文）。
type SearchOutput struct {
	APIVersion string        `json:"api_version"`
	GoalID     string        `json:"goal_id,omitempty"`
	Total      int           `json:"total"`
	Items      []SearchEntry `json:"items"`
	Hint       string        `json:"hint,omitempty"`
}

// FetchInput 是统一精读入参。
type FetchInput struct {
	Source         string `json:"source" jsonschema:"必填，资源来源标识"`
	PackageID      string `json:"package_id" jsonschema:"必填，资源包标识"`
	Revision       int    `json:"revision" jsonschema:"必填，固定修订号，禁止读取浮动最新版"`
	SectionID      string `json:"section_id,omitempty" jsonschema:"可选，按章节标识精读单个章节"`
	RelPath        string `json:"rel_path,omitempty" jsonschema:"可选，按包内相对路径读取文档、分篇或静态附件"`
	ExpectedDigest string `json:"expected_digest,omitempty" jsonschema:"可选，期望内容 SHA-256（章节/附件须传该项实际摘要，主文可传清单或正文摘要）"`
	MaxBytes       int    `json:"max_bytes,omitempty" jsonschema:"可选，本次精读字节预算上限"`
}

// FetchOutput 是三种传输（HTTP/Streamable HTTP/stdio）一致返回的精读结果。
type FetchOutput struct {
	APIVersion  string       `json:"api_version"`
	GoalID      string       `json:"goal_id,omitempty"`
	Ref         resource.Ref `json:"ref"`
	ResourceURI string       `json:"resource_uri"`
	RelPath     string       `json:"rel_path"`
	ContentType string       `json:"content_type"`
	Encoding    string       `json:"encoding"`
	SHA256      string       `json:"sha256"`
	ByteSize    int64        `json:"byte_size"`
	Content     string       `json:"content"`
	StaticOnly  bool         `json:"static_only"`
}

// SkillSummary 描述一个获准且固定修订的 Skill 入口。
type SkillSummary struct {
	Name         string   `json:"name"`
	Title        string   `json:"title"`
	Description  string   `json:"description"`
	URI          string   `json:"uri"`
	Source       string   `json:"source"`
	PackageID    string   `json:"package_id"`
	Revision     int      `json:"revision"`
	Digest       string   `json:"digest"`
	SourceDigest string   `json:"source_digest"`
	ResourceURI  string   `json:"resource_uri"`
	Requires     []string `json:"requires,omitempty"`
	ReadOnly     bool     `json:"read_only"`
}

// SkillListInput 是 skills/list 与 teda_skill_list 的入参。
type SkillListInput struct {
	Source    string `json:"source,omitempty" jsonschema:"可选，按来源筛选 Skill"`
	PackageID string `json:"package_id,omitempty" jsonschema:"可选，按包标识筛选 Skill"`
}

// SkillListOutput 是 skills/list 与 teda_skill_list 的出参。
type SkillListOutput struct {
	APIVersion string         `json:"api_version"`
	GoalID     string         `json:"goal_id,omitempty"`
	Skills     []SkillSummary `json:"skills"`
}

// SkillGetInput 是 skills/get 与 teda_skill_get 的入参。
type SkillGetInput struct {
	Name           string `json:"name,omitempty" jsonschema:"Skill 名称，或配合 URI 使用"`
	URI            string `json:"uri,omitempty" jsonschema:"Skill 固定修订 URI，如 skill://teda/{source}/{revision}/{package_id}/SKILL.md"`
	ExpectedDigest string `json:"expected_digest,omitempty" jsonschema:"可选，期望的 Skill 视图 SHA-256 或源包清单摘要"`
	IncludeContent bool   `json:"include_content,omitempty" jsonschema:"可选，为 true 时在工具降级模式下附带 Skill 正文"`
	MaxBytes       int    `json:"max_bytes,omitempty" jsonschema:"可选，正文预算上限"`
}

// SkillReference 列出 Skill 可进一步按需读取的同版章节或附件引用。
type SkillReference struct {
	Kind        string `json:"kind"`
	ID          string `json:"id,omitempty"`
	RelPath     string `json:"rel_path"`
	Title       string `json:"title,omitempty"`
	SHA256      string `json:"sha256"`
	ByteSize    int64  `json:"byte_size"`
	ResourceURI string `json:"resource_uri"`
}

// SkillDetail 是 skills/get 与 teda_skill_get 的出参。
type SkillDetail struct {
	SkillSummary
	ContentType string           `json:"content_type"`
	ByteSize    int64            `json:"byte_size"`
	Content     string           `json:"content,omitempty"`
	References  []SkillReference `json:"references,omitempty"`
}

// GuideInput 查询系统内置使用指南（只读、不含私密信息）。
type GuideInput struct {
	Topic string `json:"topic,omitempty" jsonschema:"可选主题：usage 或 errors，默认 usage"`
}

// GuideOutput 返回系统内置指南文本与摘要。
type GuideOutput struct {
	Topic       string `json:"topic"`
	URI         string `json:"uri"`
	ContentType string `json:"content_type"`
	SHA256      string `json:"sha256"`
	Content     string `json:"content"`
}

// AskUserInput 是系统内置普通澄清提问工具的入参，严禁借此索取密码、凭据或伪审批。
type AskUserInput struct {
	Question      string   `json:"question" jsonschema:"向用户提出的普通业务澄清问题"`
	MissingFields []string `json:"missing_fields,omitempty" jsonschema:"缺失的业务条件名，例如 budget、occasion"`
	Options       []string `json:"options,omitempty" jsonschema:"可选候选项列表"`
	Kind          string   `json:"kind,omitempty" jsonschema:"可选题型：text、single 或 multi（禁止 secret/score）"`
	AllowCustom   bool     `json:"allow_custom,omitempty" jsonschema:"可选，单选或多选时是否允许用户自定义填写"`
	CommandID     string   `json:"command_id,omitempty" jsonschema:"可选，用于幂等去重的命令标识"`
	Subject       string   `json:"subject,omitempty" jsonschema:"可选，普通业务澄清主题标识"`
}

// AskUserOutput 是普通澄清提问的结构化回执（只产生待确认澄清，不产生副作用）。
type AskUserOutput struct {
	Answer                 string    `json:"answer,omitempty"`
	ConsultationSentAt     time.Time `json:"-"`
	ConsultationAnsweredAt time.Time `json:"-"`
	Status                 string    `json:"status"`
	GoalID                 string    `json:"goal_id,omitempty"`
	QuestionID             string    `json:"question_id,omitempty"`
	QuestionKind           string    `json:"question_kind,omitempty"`
	GoalRevision           uint64    `json:"goal_revision,omitempty"`
	Replayed               bool      `json:"replayed,omitempty"`
	Question               string    `json:"question"`
	MissingFields          []string  `json:"missing_fields,omitempty"`
	Options                []string  `json:"options,omitempty"`
	Notice                 string    `json:"notice"`
}

// FSListInput 是可选限定只读目录列举入参。
type FSListInput struct {
	RelDir string `json:"rel_dir,omitempty" jsonschema:"限定只读目录内的相对子目录，默认根目录"`
}

// FSEntry 描述限定目录内的单个条目（不含宿主绝对路径）。
type FSEntry struct {
	RelPath  string `json:"rel_path"`
	IsDir    bool   `json:"is_dir"`
	ByteSize int64  `json:"byte_size"`
}

// FSListOutput 是限定目录列举输出。
type FSListOutput struct {
	RelDir  string    `json:"rel_dir"`
	Entries []FSEntry `json:"entries"`
}

// FSReadInput 读取限定只读目录内的单个文件。
type FSReadInput struct {
	RelPath  string `json:"rel_path" jsonschema:"必填，限定目录内的相对文件路径"`
	MaxBytes int    `json:"max_bytes,omitempty" jsonschema:"可选，读取字节预算上限"`
}

// FSReadOutput 返回限定只读文件内容与摘要。
type FSReadOutput struct {
	RelPath     string `json:"rel_path"`
	ContentType string `json:"content_type"`
	SHA256      string `json:"sha256"`
	ByteSize    int64  `json:"byte_size"`
	Content     string `json:"content"`
}

// AdminPreflightInput 按受信启动器预登记的来源别名执行只读预检，绝不接收任意宿主路径。
type AdminPreflightInput struct {
	Alias string `json:"alias" jsonschema:"必填，受信启动器登记的导入来源别名"`
}

// AdminImportInput 按受信来源别名登记新修订，支持幂等键与预期修订冲突检查。
type AdminImportInput struct {
	Alias            string `json:"alias" jsonschema:"必填，受信启动器登记的导入来源别名"`
	IdempotencyKey   string `json:"idempotency_key,omitempty" jsonschema:"可选，幂等命令标识"`
	Activate         bool   `json:"activate,omitempty" jsonschema:"是否将本次导入切换为生效修订"`
	ExpectedRevision int    `json:"expected_revision,omitempty" jsonschema:"可选，切换生效修订时要求当前生效修订等于该值"`
}

// AdminUpdateTagsInput 更新资源包标签覆盖（不影响授权表）。
type AdminUpdateTagsInput struct {
	Source            string   `json:"source" jsonschema:"必填，资源来源"`
	PackageID         string   `json:"package_id" jsonschema:"必填，资源包标识"`
	ExpectedRevision  int      `json:"expected_revision,omitempty" jsonschema:"可选，乐观并发检查的预期生效修订"`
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

// AdminSetEnabledInput 启用或停用资源包。
type AdminSetEnabledInput struct {
	Source           string `json:"source" jsonschema:"必填，资源来源"`
	PackageID        string `json:"package_id" jsonschema:"必填，资源包标识"`
	Enabled          bool   `json:"enabled" jsonschema:"true 为启用，false 为停用"`
	ExpectedRevision int    `json:"expected_revision,omitempty" jsonschema:"可选，乐观并发检查的预期生效修订"`
}

// AdminRollbackInput 回退生效修订，不恢复已撤销权限。
type AdminRollbackInput struct {
	Source           string `json:"source" jsonschema:"必填，资源来源"`
	PackageID        string `json:"package_id" jsonschema:"必填，资源包标识"`
	TargetRevision   int    `json:"target_revision" jsonschema:"必填，回退目标修订号"`
	ExpectedRevision int    `json:"expected_revision,omitempty" jsonschema:"可选，乐观并发检查的预期当前生效修订"`
}

// AdminGrantInput 复用底层 resource.GrantRequest，授予或撤销空间及业务绑定权限。
type AdminGrantInput = resource.GrantRequest

// AdminReceiptInput 按 receipt_id 或 idempotency_key 查询管理回执。
type AdminReceiptInput struct {
	IDOrKey string `json:"id_or_key" jsonschema:"必填，回执编号或幂等键"`
}

// AdminRebuildIndexInput 重建可重建关系索引（不动权限和生效指针）。
type AdminRebuildIndexInput struct{}

// ResourceURI 构造稳定的包主文、章节或附件 URI。
func ResourceURI(source, packageID string, revision int, sectionID, relPath string) string {
	base := fmt.Sprintf("resource://teda/%s/%s/%d", url.PathEscape(source), url.PathEscape(packageID), revision)
	if sectionID != "" {
		return base + "/section/" + url.PathEscape(sectionID)
	}
	if relPath != "" {
		parts := strings.Split(path.Clean(relPath), "/")
		for i, p := range parts {
			parts[i] = url.PathEscape(p)
		}
		return base + "/file/" + strings.Join(parts, "/")
	}
	return base
}

// SkillURI 构造稳定的 Skill 固定修订 URI，与协议草案 skill://teda/<source>/<revision>/<package_id>/SKILL.md 一致。
func SkillURI(source string, revision int, packageID string) string {
	return fmt.Sprintf("skill://teda/%s/%d/%s/SKILL.md", url.PathEscape(source), revision, url.PathEscape(packageID))
}

type parsedURI struct {
	Scheme    string
	System    bool
	Topic     string
	Source    string
	PackageID string
	Revision  int
	SectionID string
	RelPath   string
	Digest    string
}

func parseTedaURI(raw string) (parsedURI, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return parsedURI{}, NewProblem("InvalidQuery", "资源 URI 格式非法。")
	}
	if u.Host != "teda" {
		return parsedURI{}, NewProblem("InvalidQuery", "仅支持 teda 命名空间的资源或 Skill URI。")
	}
	rawPath := strings.TrimPrefix(u.EscapedPath(), "/")
	if rawPath == "" {
		return parsedURI{}, NewProblem("InvalidQuery", "资源 URI 缺少路径。")
	}
	segs := strings.Split(rawPath, "/")
	decoded := make([]string, len(segs))
	for i, seg := range segs {
		val, uErr := url.PathUnescape(seg)
		if uErr != nil || val == "" || val == "." || val == ".." || strings.ContainsAny(val, `/\`) {
			return parsedURI{}, NewProblem("InvalidQuery", "资源 URI 包含非法路径段。")
		}
		decoded[i] = val
	}
	p := parsedURI{Scheme: u.Scheme, Digest: strings.TrimSpace(u.Query().Get("sha256"))}
	switch u.Scheme {
	case "resource":
		if len(decoded) == 4 && decoded[0] == "system" && decoded[1] == "guide" && decoded[2] == "1" {
			p.System = true
			p.Topic = strings.TrimSuffix(decoded[3], ".md")
			return p, nil
		}
		if len(decoded) < 3 {
			return parsedURI{}, NewProblem("InvalidQuery", "resource URI 至少需要 source/package_id/revision。")
		}
		rev, err := parsePositiveRev(decoded[2], "resource URI 中的 revision 必须为正整数。")
		if err != nil {
			return parsedURI{}, err
		}
		p.Source = decoded[0]
		p.PackageID = decoded[1]
		p.Revision = rev
		switch {
		case len(decoded) == 3:
			return p, nil
		case len(decoded) == 5 && decoded[3] == "section":
			p.SectionID = decoded[4]
			return p, nil
		case len(decoded) >= 5 && decoded[3] == "file":
			p.RelPath = strings.Join(decoded[4:], "/")
			return p, nil
		default:
			return parsedURI{}, NewProblem("InvalidQuery", "不支持的 resource URI 路径形态。")
		}
	case "skill":
		if len(decoded) == 4 && decoded[0] == "system" && decoded[1] == "1" && decoded[2] == "resource-usage" && decoded[3] == "SKILL.md" {
			p.System = true
			p.Topic = "resource-usage"
			return p, nil
		}
		if len(decoded) != 4 || decoded[3] != "SKILL.md" {
			return parsedURI{}, NewProblem("InvalidQuery", "skill URI 必须形如 skill://teda/{source}/{revision}/{package_id}/SKILL.md。")
		}
		rev, err := parsePositiveRev(decoded[1], "skill URI 中的 revision 必须为正整数。")
		if err != nil {
			return parsedURI{}, err
		}
		p.Source = decoded[0]
		p.Revision = rev
		p.PackageID = decoded[2]
		return p, nil
	default:
		return parsedURI{}, NewProblem("InvalidQuery", "仅支持 resource:// 与 skill:// 协议。")
	}
}

func parsePositiveRev(s, detail string) (int, error) {
	rev, err := strconv.Atoi(s)
	if err != nil || rev <= 0 {
		return 0, NewProblem("InvalidQuery", detail)
	}
	return rev, nil
}
