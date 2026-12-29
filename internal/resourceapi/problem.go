package resourceapi

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"teda/internal/resource"
)

// Problem 是 HTTP (application/problem+json) 与 MCP (isError 文本) 共用的稳定错误体。
type Problem struct {
	Type      string `json:"type"`
	Title     string `json:"title"`
	Status    int    `json:"status"`
	Code      string `json:"code"`
	RequestID string `json:"request_id"`
	Detail    string `json:"detail"`
	Retryable bool   `json:"retryable"`
}

// Error 实现 error 接口，便于各层用 errors.As 识别。
func (p *Problem) Error() string { return p.Code + ": " + p.Detail }

type problemSpec struct {
	urn       string
	title     string
	status    int
	retryable bool
}

var problemSpecs = map[string]problemSpec{
	"ConfirmationRequired":  {"urn:teda:problem:confirmation-required", "套件变更需确认", http.StatusConflict, false},
	"InvalidQuery":          {"urn:teda:problem:invalid-query", "请求参数不合法", http.StatusBadRequest, false},
	"AccessDenied":          {"urn:teda:problem:access-denied", "访问被拒绝", http.StatusForbidden, false},
	"EvidenceUnavailable":   {"urn:teda:problem:evidence-unavailable", "资源或记录不可用", http.StatusNotFound, false},
	"RevisionConflict":      {"urn:teda:problem:revision-conflict", "修订冲突", http.StatusConflict, false},
	"DigestMismatch":        {"urn:teda:problem:digest-mismatch", "摘要校验不匹配", http.StatusConflict, false},
	"BudgetExceeded":        {"urn:teda:problem:budget-exceeded", "超出预算限制", http.StatusUnprocessableEntity, false},
	"PayloadTooLarge":       {"urn:teda:problem:payload-too-large", "请求体过大", http.StatusRequestEntityTooLarge, false},
	"RateLimited":           {"urn:teda:problem:rate-limited", "并发请求已达上限", http.StatusTooManyRequests, true},
	"DependencyUnavailable": {"urn:teda:problem:dependency-unavailable", "服务或依赖不可用", http.StatusServiceUnavailable, true},
}

var resourceErrMappings = []struct {
	target error
	code   string
	detail string
}{
	{resource.ErrConfirmationRequired, "ConfirmationRequired", "请重新预检并确认当前套件变更。"},
	{resource.ErrForbidden, "AccessDenied", "权限不足或访问已撤销。"},
	{resource.ErrDisabled, "AccessDenied", "目标资源已停用。"},
	{resource.ErrNotFound, "EvidenceUnavailable", "目标资源、修订或回执不存在。"},
	{resource.ErrRevisionConflict, "RevisionConflict", "同版本内容摘要冲突或预期修订已过期。"},
	{resource.ErrDigestMismatch, "DigestMismatch", "内容摘要校验不匹配，已拒绝返回。"},
	{resource.ErrBudgetExceeded, "BudgetExceeded", "读取范围超出预算上限，请缩小选择或指定章节。"},
	{resource.ErrUntrustedRoot, "AccessDenied", "导入来源不在受控来源白名单内。"},
	{resource.ErrPathUnsafe, "InvalidQuery", "路径不合法、越界或包含符号链接。"},
	{resource.ErrInvalidManifest, "InvalidQuery", "资源包清单或结构不合法。"},
	{resource.ErrInvalidArgument, "InvalidQuery", "请求参数无效。"},
}

// NewProblem 按稳定错误码构造 Problem。
func NewProblem(code, detail string) *Problem {
	spec, ok := problemSpecs[code]
	if !ok {
		spec = problemSpecs["InvalidQuery"]
	}
	return &Problem{
		Type:      spec.urn,
		Title:     spec.title,
		Status:    spec.status,
		Code:      code,
		Detail:    sanitizeDetail(detail),
		Retryable: spec.retryable,
	}
}

// WithStatus 覆盖默认 HTTP 状态码与标题（如 401 未认证、405 方法不允许）。
func (p *Problem) WithStatus(status int, title string) *Problem {
	p.Status = status
	if title != "" {
		p.Title = title
	}
	return p
}

// wrapError 将非 nil 领域错误转为 *Problem，nil 时返回无类型 nil，避免 Go typed-nil error 陷阱。
func wrapError(err error) error {
	if err == nil {
		return nil
	}
	return MapError(err)
}

// MapError 将领域错误映射为对外稳定的 Problem，并剥离敏感细节。
func MapError(err error) *Problem {
	if err == nil {
		return nil
	}
	var p *Problem
	if errors.As(err, &p) && p != nil {
		p.Detail = sanitizeDetail(p.Detail)
	} else {
		p = NewProblem("DependencyUnavailable", "资源服务内部异常，请检查服务日志。")
		for _, m := range resourceErrMappings {
			if errors.Is(err, m.target) {
				p = NewProblem(m.code, m.detail)
				break
			}
		}
	}
	if p.RequestID == "" {
		p.RequestID = newRequestID()
	}
	return p
}

// MarshalProblem 确保 RequestID 已生成并编码为 JSON。
func MarshalProblem(err error) (*Problem, []byte) {
	p := MapError(err)
	body, marshalErr := json.Marshal(p)
	if marshalErr != nil {
		body = []byte(`{"code":"DependencyUnavailable","status":503,"detail":"错误序列化失败"}`)
	}
	return p, body
}

func newRequestID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "req-" + hex.EncodeToString(b[:])
}

// sanitizeDetail 避免把长密钥原样暴露到对外错误文本中。
func sanitizeDetail(detail string) string {
	s := strings.TrimSpace(detail)
	if s == "" {
		return "操作未通过校验。"
	}
	for _, prefix := range []string{"Bearer ", "bearer "} {
		if idx := strings.Index(s, prefix); idx >= 0 {
			s = s[:idx] + prefix + "[REDACTED]"
		}
	}
	return s
}

// RedactSecret 将文本中出现的敏感凭据替换为脱敏标记，供日志与诊断输出使用。
func RedactSecret(text string, secrets ...string) string {
	for _, sec := range secrets {
		if len(sec) >= 4 {
			text = strings.ReplaceAll(text, sec, "[REDACTED]")
		}
	}
	return text
}
