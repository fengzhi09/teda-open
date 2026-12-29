// Package interactionbridge 定义受控动作 MCP（teda-mcp / suitemcp）与本机真实 teda-backend 之间的
// 窄回环桥接协议、严格限权（0600）本地连接文件契约与防重定向/防出网 HTTP 客户端。
//
// 本包仅开放发现（drivers）、上下文核验（context）、受控提案（propose）与脱敏回执（receipt）
// 四类只读/提案接口，绝不暴露授权、撤权、批准、拒绝、执行、停止、核对或私有证据原文能力；
// 同时严格分离后台原生 UI 凭据、桥接租约令牌与模型 MCP 令牌。
package interactionbridge

import (
	"fmt"
	"strings"
	"time"

	"teda/internal/interaction"
)

// 窄回环桥接固定路由路径（服务端绝不拼接任意代理路径）。
const (
	PathIssue   = "/internal/interaction-mcp/issue"
	PathRevoke  = "/internal/interaction-mcp/revoke"
	PathContext = "/internal/interaction-mcp/context"
	PathDrivers = "/internal/interaction-mcp/drivers"
	PathPropose = "/internal/interaction-mcp/propose"
	PathReceipt = "/internal/interaction-mcp/receipt"

	// DefaultTokenEnv 是推荐的受控动作桥接令牌环境变量名（与 TEDA_MCP_TOKEN、TEDA_BACKEND_TOKEN 严格分离）。
	DefaultTokenEnv = "TEDA_INTERACTION_BRIDGE_TOKEN"
	// BackendNativeTokenEnv 是后台原生 UI 凭据环境变量名，严禁被 MCP 进程用作模型或桥接凭据。
	BackendNativeTokenEnv = "TEDA_BACKEND_TOKEN"

	// DefaultLeaseTTL 与 MaxLeaseTTL 约束服务端桥接租约有效期。
	DefaultLeaseTTL = 30 * time.Minute
	MaxLeaseTTL     = 2 * time.Hour

	maxPrivateFileBytes = 64 << 10
	maxResponseBytes    = 512 << 10
)

// ErrorResponse 是窄回环桥接接口的稳定错误响应体，不含路径、凭据或原始底层错误文本。
type ErrorResponse struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	Retryable bool   `json:"retryable,omitempty"`
}

// NativeConnection 对应已有本机后台连接文件契约（l2config.Connection，0600），
// 仅限受信启动器持有用于向 /internal/interaction-mcp/issue 换取专用桥接租约，
// 绝不可直接交给模型进程、浏览器或桥接数据接口。
type NativeConnection struct {
	URL               string `json:"url"`
	Token             string `json:"token"`
	BackendInstanceID string `json:"backend_instance_id"`
}

// Format 确保格式化输出绝不泄漏原生后台凭据。
func (c NativeConnection) Format(f fmt.State, _ rune) {
	fmt.Fprintf(f, "interactionbridge.NativeConnection{URL:%s BackendInstanceID:%s Token:已隐藏}", c.URL, c.BackendInstanceID)
}

// GoString 确保 %#v 绝不泄漏原生后台凭据。
func (c NativeConnection) GoString() string { return fmt.Sprintf("%v", c) }

// ConnectionFile 是受信启动器维护并严格限权（0600）的受控动作桥接连接文件。
// 文件中只允许保存后台签发的专用桥接令牌（或通过 token_env 引用环境变量），
// 严禁写入后台原生 UI 凭据或与模型 MCP 令牌复用。
type ConnectionFile struct {
	URL               string    `json:"url"`
	BackendInstanceID string    `json:"backend_instance_id"`
	WorkspaceID       string    `json:"workspace_id"`
	LeaseID           string    `json:"lease_id"`
	Token             string    `json:"token,omitempty"`
	TokenEnv          string    `json:"token_env,omitempty"`
	GoalID            string    `json:"goal_id"`
	GoalRevision      uint64    `json:"goal_revision"`
	Subject           string    `json:"subject"`
	RunID             string    `json:"run_id,omitempty"`
	StepID            string    `json:"step_id,omitempty"`
	ClientID          string    `json:"client_id,omitempty"`
	AllowPropose      bool      `json:"allow_propose,omitempty"`
	AllowReceipt      bool      `json:"allow_receipt,omitempty"`
	AllowedDrivers    []string  `json:"allowed_drivers,omitempty"`
	ExpiresAt         time.Time `json:"expires_at,omitempty"`
	Revoked           bool      `json:"revoked,omitempty"`
}

// Format 确保格式化输出绝不泄漏桥接令牌。
func (c ConnectionFile) Format(f fmt.State, _ rune) {
	fmt.Fprintf(f, "interactionbridge.ConnectionFile{URL:%s Instance:%s Workspace:%s Lease:%s Goal:%s@%d TokenEnv:%s Token:已隐藏}",
		c.URL, c.BackendInstanceID, c.WorkspaceID, c.LeaseID, c.GoalID, c.GoalRevision, c.TokenEnv)
}

// GoString 确保 %#v 绝不泄漏桥接令牌。
func (c ConnectionFile) GoString() string { return fmt.Sprintf("%v", c) }

// IssueLeaseRequest 是受信启动器凭原生后台凭据申请受控动作桥接租约的严格入参。
type IssueLeaseRequest struct {
	ExpectedBackendInstanceID string   `json:"expected_backend_instance_id"`
	WorkspaceID               string   `json:"workspace_id"`
	GoalID                    string   `json:"goal_id"`
	GoalRevision              uint64   `json:"goal_revision,omitempty"`
	RunID                     string   `json:"run_id,omitempty"`
	StepID                    string   `json:"step_id,omitempty"`
	ClientID                  string   `json:"client_id,omitempty"`
	AllowPropose              bool     `json:"allow_propose,omitempty"`
	AllowReceipt              bool     `json:"allow_receipt,omitempty"`
	AllowedDrivers            []string `json:"allowed_drivers,omitempty"`
	TTLSeconds                int      `json:"ttl_seconds,omitempty"`
}

// IssueLeaseResponse 是后台签发的专用桥接租约响应，绝不包含后台原生 UI 凭据。
type IssueLeaseResponse struct {
	LeaseID           string    `json:"lease_id"`
	Token             string    `json:"token"`
	BackendInstanceID string    `json:"backend_instance_id"`
	WorkspaceID       string    `json:"workspace_id"`
	GoalID            string    `json:"goal_id"`
	GoalRevision      uint64    `json:"goal_revision"`
	ProjectID         string    `json:"project_id"`
	Subject           string    `json:"subject"`
	RunID             string    `json:"run_id,omitempty"`
	StepID            string    `json:"step_id,omitempty"`
	ClientID          string    `json:"client_id"`
	AllowPropose      bool      `json:"allow_propose"`
	AllowReceipt      bool      `json:"allow_receipt"`
	AllowedDrivers    []string  `json:"allowed_drivers,omitempty"`
	ExpiresAt         time.Time `json:"expires_at"`
}

// Format 确保格式化输出绝不泄漏租约令牌。
func (r IssueLeaseResponse) Format(f fmt.State, _ rune) {
	fmt.Fprintf(f, "interactionbridge.IssueLeaseResponse{Lease:%s Instance:%s Workspace:%s Goal:%s@%d Token:已隐藏}",
		r.LeaseID, r.BackendInstanceID, r.WorkspaceID, r.GoalID, r.GoalRevision)
}

// GoString 确保 %#v 绝不泄漏租约令牌。
func (r IssueLeaseResponse) GoString() string { return fmt.Sprintf("%v", r) }

// ToConnectionFile 将签发响应转换为可落盘的 0600 桥接连接文件结构；
// 当 tokenEnv 非空时不在文件中存放明文 token，仅写入 token_env。
func (r IssueLeaseResponse) ToConnectionFile(baseURL, tokenEnv string) ConnectionFile {
	cf := ConnectionFile{
		URL:               strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		BackendInstanceID: r.BackendInstanceID,
		WorkspaceID:       r.WorkspaceID,
		LeaseID:           r.LeaseID,
		GoalID:            r.GoalID,
		GoalRevision:      r.GoalRevision,
		Subject:           r.Subject,
		RunID:             r.RunID,
		StepID:            r.StepID,
		ClientID:          r.ClientID,
		AllowPropose:      r.AllowPropose,
		AllowReceipt:      r.AllowReceipt,
		AllowedDrivers:    append([]string(nil), r.AllowedDrivers...),
		ExpiresAt:         r.ExpiresAt,
	}
	if env := strings.TrimSpace(tokenEnv); env != "" {
		cf.TokenEnv = env
	} else {
		cf.Token = r.Token
	}
	return cf
}

// RevokeLeaseRequest 是受信启动器按租约或目标撤销桥接租约的严格入参。
type RevokeLeaseRequest struct {
	ExpectedBackendInstanceID string `json:"expected_backend_instance_id"`
	LeaseID                   string `json:"lease_id,omitempty"`
	GoalID                    string `json:"goal_id,omitempty"`
}

// RevokeLeaseResponse 是撤销桥接租约的回执。
type RevokeLeaseResponse struct {
	BackendInstanceID string `json:"backend_instance_id"`
	RevokedCount      int    `json:"revoked_count"`
}

// ScopeCheck 是每次桥接数据请求必须携带的服务端实例、工作空间与目标钉扎字段。
type ScopeCheck struct {
	ExpectedBackendInstanceID string `json:"expected_backend_instance_id"`
	ExpectedWorkspaceID       string `json:"expected_workspace_id"`
	ExpectedGoalID            string `json:"expected_goal_id"`
	ExpectedGoalRevision      uint64 `json:"expected_goal_revision"`
}

// ContextRequest 请求核验并返回当前租约关联的实时服务端目标上下文。
type ContextRequest struct {
	ScopeCheck
}

// ContextResponse 返回经服务端实时核验的租约绑定与活动目标上下文。
type ContextResponse struct {
	BackendInstanceID string                  `json:"backend_instance_id"`
	WorkspaceID       string                  `json:"workspace_id"`
	LeaseID           string                  `json:"lease_id"`
	GoalID            string                  `json:"goal_id"`
	GoalRevision      uint64                  `json:"goal_revision"`
	ProjectID         string                  `json:"project_id"`
	Subject           string                  `json:"subject"`
	RunID             string                  `json:"run_id,omitempty"`
	StepID            string                  `json:"step_id,omitempty"`
	ClientID          string                  `json:"client_id"`
	AllowPropose      bool                    `json:"allow_propose"`
	AllowReceipt      bool                    `json:"allow_receipt"`
	AllowedDrivers    []string                `json:"allowed_drivers,omitempty"`
	ExpiresAt         time.Time               `json:"expires_at"`
	GoalContext       interaction.GoalContext `json:"goal_context"`
}

// DriversRequest 请求当前后台已登记驱动的只读状态列表。
type DriversRequest struct {
	ScopeCheck
}

// DriversResponse 返回当前后台已登记且在租约白名单内的驱动状态列表。
type DriversResponse struct {
	BackendInstanceID string                     `json:"backend_instance_id"`
	WorkspaceID       string                     `json:"workspace_id"`
	Drivers           []interaction.DriverStatus `json:"drivers"`
}

// ProposeRequest 是桥接提案的窄入参；不含主体、工程、run、step、角色、授权或审批字段，
// 这些受信字段全部由后台服务端按已核实租约注入。
type ProposeRequest struct {
	ScopeCheck
	DriverID      string                      `json:"driver_id"`
	DriverVersion string                      `json:"driver_version"`
	Target        interaction.TargetRef       `json:"target"`
	Control       interaction.ControlRef      `json:"control,omitempty"`
	Action        interaction.ActionKind      `json:"action"`
	Params        interaction.ActionParams    `json:"params,omitempty"`
	Expected      interaction.ExpectedOutcome `json:"expected"`
	TTLSeconds    int                         `json:"ttl_seconds,omitempty"`
}

// ProposeResponse 返回冻结后的待确认提案（绝不含输入明文）。
type ProposeResponse struct {
	BackendInstanceID string               `json:"backend_instance_id"`
	WorkspaceID       string               `json:"workspace_id"`
	Proposal          interaction.Proposal `json:"proposal"`
}

// ReceiptRequest 按回执编号查询当前绑定目标的脱敏模型回执（不含目标覆盖参数）。
type ReceiptRequest struct {
	ScopeCheck
	ReceiptID string `json:"receipt_id"`
}

// ReceiptResponse 返回面向模型的最小安全回执视图（不含截图字节、磁盘路径或证据正文）。
type ReceiptResponse struct {
	BackendInstanceID string                   `json:"backend_instance_id"`
	WorkspaceID       string                   `json:"workspace_id"`
	Receipt           interaction.ModelReceipt `json:"receipt"`
}
