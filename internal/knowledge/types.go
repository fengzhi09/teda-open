package knowledge

import "teda/internal/uiprotocol"

// APIVersion 是合同固定的应用版本标识。
const APIVersion = "1"

// 纯数据类型定义在 internal/uiprotocol，这里以别名保持原有 API：
// 别名与原类型是同一个 Go 类型，MCP 入口按反射生成的 schema 与迁移前完全一致。
type (
	// Source 描述证据的来源定位与两个摘要：整体原文摘要与片段摘要。
	Source = uiprotocol.KnowledgeSource
	// Validation 记录原文支持、专业正确与任务适用三个验证维度。
	Validation = uiprotocol.KnowledgeValidation
	// SearchInput 与合同 SearchInput 字段一致。
	SearchInput = uiprotocol.KnowledgeSearchInput
	// FetchInput 与合同 FetchInput 字段一致。
	FetchInput = uiprotocol.KnowledgeFetchInput
	// Hit 是搜索命中项。
	Hit = uiprotocol.KnowledgeHit
	// View 固定本次查询看到的发布、索引、授权、治理、任务绑定与发送政策修订。
	View = uiprotocol.KnowledgeView
	// SearchOutput 与合同 SearchOutput 字段一致。
	SearchOutput = uiprotocol.KnowledgeSearchOutput
	// FetchOutput 与合同 FetchOutput 字段一致。
	FetchOutput = uiprotocol.KnowledgeFetchOutput
)

// Problem 是合同定义的错误体，HTTP 用 application/problem+json，MCP 用 isError 文本。
type Problem struct {
	Type      string `json:"type"`
	Title     string `json:"title"`
	Status    int    `json:"status"`
	Code      string `json:"code"`
	RequestID string `json:"request_id"`
	Detail    string `json:"detail"`
	Retryable bool   `json:"retryable"`
}

// Error 让 *Problem 直接作为 error 返回，传输层用 errors.As 取回。
func (p *Problem) Error() string { return p.Code + ": " + p.Detail }

type problemSpec struct {
	urn       string
	title     string
	status    int
	retryable bool
}

var problemSpecs = map[string]problemSpec{
	"InvalidQuery":          {"urn:teda:problem:invalid-query", "查询不合法", 400, false},
	"AccessDenied":          {"urn:teda:problem:access-denied", "访问被拒绝", 403, false},
	"EvidenceUnavailable":   {"urn:teda:problem:evidence-unavailable", "证据不可用", 404, false},
	"NeedsRestore":          {"urn:teda:problem:needs-restore", "证据需要恢复", 409, false},
	"CursorStale":           {"urn:teda:problem:cursor-stale", "查询视图已失效", 409, false},
	"StaleSelection":        {"urn:teda:problem:stale-selection", "选择已失效", 409, false},
	"BudgetExceeded":        {"urn:teda:problem:budget-exceeded", "超出输出预算", 413, false},
	"DependencyUnavailable": {"urn:teda:problem:dependency-unavailable", "依赖不可用", 503, true},
	"RateLimited":           {"urn:teda:problem:rate-limited", "请求过多", 429, true},
}

// NewProblem 按稳定代码构造错误体。
func NewProblem(code, detail string) *Problem {
	spec, ok := problemSpecs[code]
	if !ok {
		spec = problemSpecs["InvalidQuery"]
	}
	return &Problem{Type: spec.urn, Title: spec.title, Status: spec.status, Code: code, Detail: detail, Retryable: spec.retryable}
}

// NewOutputBudgetProblem 构造输出预算不足错误。输出预算不足是语义错误，状态码为 422；只有请求体过大才是 413。
func NewOutputBudgetProblem(detail string) *Problem {
	p := NewProblem("BudgetExceeded", detail)
	p.Type = "urn:teda:problem:output-budget-exceeded"
	p.Title = "输出预算不足"
	p.Status = 422
	return p
}

// WithStatus 覆盖状态码，用于认证失败这类需要 401 的场景。
func (p *Problem) WithStatus(status int, title string) *Problem {
	p.Status = status
	p.Title = title
	return p
}
