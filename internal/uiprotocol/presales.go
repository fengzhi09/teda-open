package uiprotocol

import (
	"slices"
	"time"
)

// 单店客服资料管理与状态查询统一函数名（TUI 与本机受限网页共用，仅在响应视图修订 2 开放）。
// 写操作仅允许受信用户通道调用，角色与普通 MCP 工具不得修改。
const (
	FuncPresalesStatus    = "ui.presales.status"
	FuncPresalesCurrent   = "ui.presales.current"
	FuncPresalesReplyRead = "ui.presales.reply.read"
	FuncPresalesStartRead = "ui.presales.start.read"
	FuncPresalesPreflight = "ui.presales.preflight"
	FuncPresalesPublish   = "ui.presales.publish"
	FuncPresalesRevoke    = "ui.presales.revoke"
	FuncPresalesSelect    = "ui.presales.select"
)

// 客服资料接入模式、问题码与受控根目录类别枚举（不含任何宿主磁盘路径）。
const (
	PresalesModeFormal = "formal"
	PresalesModeDemo   = "demo"
	PresalesModeNone   = "none"

	PresalesProblemNotConfigured = "not_configured"
	PresalesProblemRevoked       = "revoked"
	PresalesProblemExpired       = "expired"
	PresalesProblemCorrupted     = "corrupted"
	PresalesProblemUnavailable   = "unavailable"

	PresalesRootKindConfigured  = "configured"
	PresalesRootKindProject     = "project"
	PresalesRootKindProjectRead = "project_read"
	PresalesRootKindWorkspace   = "workspace"
	PresalesRootKindReadRoot    = "read_root"
)

// PresalesFunctions 是全部已开放的单店客服资料管理与查询入口函数。
var PresalesFunctions = []string{
	FuncPresalesStatus,
	FuncPresalesCurrent,
	FuncPresalesReplyRead,
	FuncPresalesStartRead,
	FuncPresalesQuote,
	FuncPresalesPreflight,
	FuncPresalesPublish,
	FuncPresalesRevoke,
	FuncPresalesSelect,
}

// IsPresalesFunction 报告函数名是否属于客服单店资料入口。
func IsPresalesFunction(name string) bool {
	return slices.Contains(PresalesFunctions, name)
}

// PresalesCapabilities 说明当前工作空间客服单店资料的实时能力与接入摘要，不含宿主路径。
type PresalesCapabilities struct {
	Available      bool   `json:"available"`
	Writable       bool   `json:"writable"`
	Mode           string `json:"mode"`
	FormalImported bool   `json:"formal_imported"`
	Synthetic      bool   `json:"synthetic"`
	RootCount      int    `json:"root_count"`
	Store          string `json:"store,omitempty"`
	Team           string `json:"team,omitempty"`
	Revision       int    `json:"revision,omitempty"`
	ProblemCode    string `json:"problem_code,omitempty"`
	Reason         string `json:"reason,omitempty"`
}

// PresalesStoreCandidateDir 是受控根目录下的合法相对子目录候选（不跟随符号链接，不含宿主绝对路径）。
type PresalesStoreCandidateDir struct {
	SubDir     string `json:"sub_dir"`
	HasCatalog bool   `json:"has_catalog"`
}

// PresalesStoreRootOut 描述后台预登记的一个受控本地资料根目录（脱敏展示名与稳定引用，不含宿主路径）。
type PresalesStoreRootOut struct {
	RootRef    string                      `json:"root_ref"`
	Label      string                      `json:"label"`
	Kind       string                      `json:"kind"`
	Candidates []PresalesStoreCandidateDir `json:"candidates,omitempty"`
}

// PresalesStoreVersionOut 是实时核验后的单店生效资料版本摘要（不含商品正文或宿主路径）。
type PresalesStoreVersionOut struct {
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
	Expired      bool      `json:"expired"`
}

// PresalesPreflightReportOut 是只读预检报告；预检前/失败绝不改变生效资料。
type PresalesPreflightReportOut struct {
	Schema          int       `json:"schema"`
	Subject         string    `json:"subject"`
	WorkspaceID     string    `json:"workspace_id"`
	Store           string    `json:"store"`
	Team            string    `json:"team"`
	Brands          []string  `json:"brands"`
	Revision        int       `json:"revision"`
	Source          string    `json:"source"`
	SourceDigest    string    `json:"source_digest"`
	PreflightDigest string    `json:"preflight_digest"`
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

// PresalesStatusArgs 是 ui.presales.status 的严格入参。
type PresalesStatusArgs struct {
	baseArgs
	ExpectedBackendInstanceID string `json:"expected_backend_instance_id,omitempty"`
}

// PresalesStatusOut 是 ui.presales.status 的只读实时状态报告。
type PresalesStatusOut struct {
	Base
	Workspace       WorkspaceIdentityOut      `json:"workspace"`
	Subject         string                    `json:"subject"`
	Channel         string                    `json:"channel"`
	SuiteAuthorized bool                      `json:"suite_authorized"`
	Writable        bool                      `json:"writable"`
	Mode            string                    `json:"mode"`
	Available       bool                      `json:"available"`
	FormalImported  bool                      `json:"formal_imported"`
	Synthetic       bool                      `json:"synthetic"`
	ActiveStore     string                    `json:"active_store,omitempty"`
	ActiveTeam      string                    `json:"active_team,omitempty"`
	Current         *PresalesStoreVersionOut  `json:"current,omitempty"`
	PublishedStores []PresalesStoreVersionOut `json:"published_stores,omitempty"`
	Materials       GoalsStartMaterialsOut    `json:"materials"`
	Roots           []PresalesStoreRootOut    `json:"roots"`
	ProblemCode     string                    `json:"problem_code,omitempty"`
	ProblemReason   string                    `json:"problem_reason,omitempty"`
	Unresolved      []string                  `json:"unresolved,omitempty"`
}

// PresalesCurrentArgs 是 ui.presales.current 的严格入参。
// Store 与 Team 可同时留空以查询当前活动正式单店资料，或同时提供以精确查询指定店铺+团队的实时生效版本。
type PresalesCurrentArgs struct {
	baseArgs
	ExpectedBackendInstanceID string `json:"expected_backend_instance_id,omitempty"`
	Store                     string `json:"store,omitempty"`
	Team                      string `json:"team,omitempty"`
}

// PresalesCurrentOut 是 ui.presales.current 的实时重检结果。
type PresalesCurrentOut struct {
	Base
	Workspace WorkspaceIdentityOut    `json:"workspace"`
	Subject   string                  `json:"subject"`
	Version   PresalesStoreVersionOut `json:"version"`
	Materials GoalsStartMaterialsOut  `json:"materials"`
}

// PresalesPreflightArgs 是 ui.presales.preflight 的严格入参。
// 只接受后台预登记的 RootRef 与合法相对子目录 SubDir，严禁任意客户端绝对路径或符号链接。
type PresalesPreflightArgs struct {
	InspectCandidate bool `json:"inspect_candidate,omitempty"`
	baseArgs
	ExpectedBackendInstanceID string   `json:"expected_backend_instance_id"`
	ExpectedWorkspaceID       string   `json:"expected_workspace_id,omitempty"`
	ExpectedSubject           string   `json:"expected_subject,omitempty"`
	RootRef                   string   `json:"root_ref"`
	SubDir                    string   `json:"sub_dir"`
	Store                     string   `json:"store"`
	Team                      string   `json:"team"`
	Brands                    []string `json:"brands"`
	Revision                  int      `json:"revision,omitempty"`
}

// PresalesPreflightOut 是 ui.presales.preflight 的只读输出。
type PresalesPreflightOut struct {
	Base
	Workspace WorkspaceIdentityOut       `json:"workspace"`
	Subject   string                     `json:"subject"`
	Channel   string                     `json:"channel"`
	RootRef   string                     `json:"root_ref"`
	SubDir    string                     `json:"sub_dir"`
	Preflight PresalesPreflightReportOut `json:"preflight"`
}

// PresalesPublishArgs 是 ui.presales.publish 的严格入参。
// 必须显式确认真实主体、工作区、店铺、团队、品牌、版本、源摘要与预检令牌，并携带幂等 command_id 支持丢回执复核。
type PresalesPublishArgs struct {
	baseArgs
	CommandID                 string   `json:"command_id"`
	ExpectedBackendInstanceID string   `json:"expected_backend_instance_id"`
	ExpectedWorkspaceID       string   `json:"expected_workspace_id"`
	ExpectedSubject           string   `json:"expected_subject"`
	Confirmed                 bool     `json:"confirmed"`
	RootRef                   string   `json:"root_ref"`
	SubDir                    string   `json:"sub_dir"`
	Store                     string   `json:"store"`
	Team                      string   `json:"team"`
	Brands                    []string `json:"brands"`
	Revision                  int      `json:"revision"`
	SourceDigest              string   `json:"source_digest"`
	PreflightDigest           string   `json:"preflight_digest"`
}

// PresalesPublishOut 是 ui.presales.publish 的结构化发布结果。
type PresalesPublishOut struct {
	Base
	CommandID string                  `json:"command_id"`
	Replayed  bool                    `json:"replayed"`
	Workspace WorkspaceIdentityOut    `json:"workspace"`
	Subject   string                  `json:"subject"`
	Channel   string                  `json:"channel"`
	RootRef   string                  `json:"root_ref"`
	SubDir    string                  `json:"sub_dir"`
	Version   PresalesStoreVersionOut `json:"version"`
	Materials GoalsStartMaterialsOut  `json:"materials"`
}

// PresalesRevokeArgs 是 ui.presales.revoke 的严格入参。
// 必须显式确认真实主体、工作区、店铺、团队、当前生效版本与源摘要，并携带幂等 command_id 支持丢回执复核。
type PresalesRevokeArgs struct {
	baseArgs
	CommandID                 string `json:"command_id"`
	ExpectedBackendInstanceID string `json:"expected_backend_instance_id"`
	ExpectedWorkspaceID       string `json:"expected_workspace_id"`
	ExpectedSubject           string `json:"expected_subject"`
	Confirmed                 bool   `json:"confirmed"`
	Store                     string `json:"store"`
	Team                      string `json:"team"`
	ExpectedRevision          int    `json:"expected_revision"`
	ExpectedSourceDigest      string `json:"expected_source_digest"`
	RevokeStoreWide           bool   `json:"revoke_store_wide,omitempty"`
}

// PresalesRevokeOut 是 ui.presales.revoke 的结构化撤权结果。
type PresalesRevokeOut struct {
	Base
	CommandID       string               `json:"command_id"`
	Replayed        bool                 `json:"replayed"`
	Workspace       WorkspaceIdentityOut `json:"workspace"`
	Subject         string               `json:"subject"`
	Channel         string               `json:"channel"`
	Store           string               `json:"store"`
	Team            string               `json:"team"`
	RevokedRevision int                  `json:"revoked_revision"`
	SourceDigest    string               `json:"source_digest"`
	RevokeStoreWide bool                 `json:"revoke_store_wide,omitempty"`
	Revoked         bool                 `json:"revoked"`
	ActiveAffected  bool                 `json:"active_affected"`
}

// PresalesSelectArgs 是 ui.presales.select 的严格入参。
// 支持显式切换到指定已发布正式资料、显式启用合成演示（需双重确认）或清空当前选择。
type PresalesSelectArgs struct {
	baseArgs
	CommandID                 string `json:"command_id"`
	ExpectedBackendInstanceID string `json:"expected_backend_instance_id"`
	ExpectedWorkspaceID       string `json:"expected_workspace_id"`
	ExpectedSubject           string `json:"expected_subject"`
	Confirmed                 bool   `json:"confirmed"`
	Mode                      string `json:"mode"`
	Store                     string `json:"store,omitempty"`
	Team                      string `json:"team,omitempty"`
	ExpectedRevision          int    `json:"expected_revision,omitempty"`
	ExpectedSourceDigest      string `json:"expected_source_digest,omitempty"`
	AllowSyntheticDemo        bool   `json:"allow_synthetic_demo,omitempty"`
}

// PresalesSelectOut 是 ui.presales.select 的结构化选择结果。
type PresalesSelectOut struct {
	Base
	CommandID string                   `json:"command_id"`
	Replayed  bool                     `json:"replayed"`
	Workspace WorkspaceIdentityOut     `json:"workspace"`
	Subject   string                   `json:"subject"`
	Channel   string                   `json:"channel"`
	Mode      string                   `json:"mode"`
	Available bool                     `json:"available"`
	Synthetic bool                     `json:"synthetic"`
	Version   *PresalesStoreVersionOut `json:"version,omitempty"`
	Materials GoalsStartMaterialsOut   `json:"materials"`
}
