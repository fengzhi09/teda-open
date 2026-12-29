package backend

import (
	"context"
	"errors"
	"net/url"

	"teda/internal/knowledgeclient"
	"teda/internal/uiprotocol"
)

// KnowledgeRuntime 是知识代理：按启动时从受信环境读到的配置构造，之后不可变。
// 它只转发参数并映射错误；任务、用途、凭据与目标地址全部来自后台配置，UI 请求不能改变其中任何一项。
// 证据原文由 knowledgeclient 完整核验后原样返回，脱敏与展示过滤留给 UI。
type KnowledgeRuntime struct {
	client  *knowledgeclient.Client
	taskID  string
	purpose string
	host    string
}

// NewKnowledgeRuntime 读取 TEDA_KNOWLEDGE_URL、TEDA_RETRIEVAL_TOKEN、TEDA_TASK_ID 与 TEDA_PURPOSE。
// 缺项或不合法时不发任何请求，返回未配置的实例，其能力为 CapabilityUnavailable。
func NewKnowledgeRuntime() *KnowledgeRuntime {
	cfg, err := knowledgeclient.ConfigFromEnv()
	if err != nil {
		return &KnowledgeRuntime{}
	}
	client, err := knowledgeclient.New(cfg)
	if err != nil {
		return &KnowledgeRuntime{}
	}
	base, err := url.Parse(cfg.URL)
	if err != nil {
		return &KnowledgeRuntime{}
	}
	return &KnowledgeRuntime{client: client, taskID: cfg.TaskID, purpose: cfg.Purpose, host: base.Host}
}

func (r *KnowledgeRuntime) configured() bool { return r != nil && r.client != nil }

// Capabilities 返回可公开的配置状态：只有是否已配置、任务、用途与目标主机，不含凭据、路径、查询或用户信息。
func (r *KnowledgeRuntime) Capabilities() uiprotocol.KnowledgeCapabilities {
	if !r.configured() {
		return uiprotocol.KnowledgeCapabilities{}
	}
	return uiprotocol.KnowledgeCapabilities{Configured: true, TaskID: r.taskID, Purpose: r.purpose, EndpointHost: r.host}
}

func knowledgeUnavailable() *uiprotocol.Problem {
	return problem(uiprotocol.CodeCapabilityUnavailable, "知识代理未配置。", false)
}

// Search 以启动配置的任务与用途检索，返回知识服务的原始结果；Base 留空，由总路由注入。
func (r *KnowledgeRuntime) Search(ctx context.Context, args uiprotocol.KnowledgeSearchArgs) (uiprotocol.KnowledgeSearchOut, *uiprotocol.Problem) {
	if !r.configured() {
		return uiprotocol.KnowledgeSearchOut{}, knowledgeUnavailable()
	}
	out, err := r.client.Search(ctx, args.Query)
	if err != nil {
		return uiprotocol.KnowledgeSearchOut{}, knowledgeProblem(ctx, err)
	}
	return uiprotocol.KnowledgeSearchOut{Result: out}, nil
}

// Fetch 精读检索选中的命中。命中与视图交给客户端重新核验权限、来源资格、验证记录与原字节摘要，
// 返回值全部来自知识服务，不回显前端提交的内容。
func (r *KnowledgeRuntime) Fetch(ctx context.Context, args uiprotocol.KnowledgeFetchArgs) (uiprotocol.KnowledgeFetchOut, *uiprotocol.Problem) {
	if !r.configured() {
		return uiprotocol.KnowledgeFetchOut{}, knowledgeUnavailable()
	}
	out, err := r.client.Fetch(ctx, args.Hit, args.View)
	if err != nil {
		return uiprotocol.KnowledgeFetchOut{}, knowledgeProblem(ctx, err)
	}
	return uiprotocol.KnowledgeFetchOut{Result: out}, nil
}

var knowledgeProblemMap = map[string]uiprotocol.Problem{
	knowledgeclient.CodeCanceled:      {Code: uiprotocol.CodeCanceled, Message: "请求已取消。", Retryable: true},
	knowledgeclient.CodeTimeout:       {Code: uiprotocol.CodeTimeout, Message: "知识检索超时。", Retryable: true},
	knowledgeclient.CodeInvalidArgs:   {Code: uiprotocol.CodeInvalidArgument, Message: "知识检索服务拒绝了查询参数。"},
	"InvalidQuery":                    {Code: uiprotocol.CodeInvalidArgument, Message: "知识检索服务拒绝了查询参数。"},
	"AccessDenied":                    {Code: uiprotocol.CodeAccessDenied, Message: "知识检索服务拒绝了访问。"},
	"EvidenceUnavailable":             {Code: uiprotocol.CodeEvidenceUnavailable, Message: "该证据在当前任务和用途下不可用。"},
	"NeedsRestore":                    {Code: uiprotocol.CodeEvidenceUnavailable, Message: "该证据已归档或隔离，需要显式恢复后才能读取。"},
	"CursorStale":                     {Code: uiprotocol.CodeCursorStale, Message: "查询视图已失效，请重新检索。"},
	"StaleSelection":                  {Code: uiprotocol.CodeSnapshotExpired, Message: "所选命中或查询视图已失效，请重新检索。"},
	"BudgetExceeded":                  {Code: uiprotocol.CodeBudgetExceeded, Message: "结果超出知识检索的输出预算。"},
	"RateLimited":                     {Code: uiprotocol.CodeRateLimited, Message: "知识检索服务请求过多，请稍后重试。", Retryable: true},
	knowledgeclient.CodeInvalidConfig: {Code: uiprotocol.CodeCapabilityUnavailable, Message: "知识代理未配置。"},
}

// knowledgeProblem 把 knowledgeclient 的稳定错误码映射为 UI 协议错误。说明文字固定，
// 不带响应体、服务 detail、地址或凭据。
func knowledgeProblem(ctx context.Context, err error) *uiprotocol.Problem {
	switch ctx.Err() {
	case context.Canceled:
		return problem(uiprotocol.CodeCanceled, "请求已取消。", true)
	case context.DeadlineExceeded:
		return problem(uiprotocol.CodeTimeout, "请求已超过操作截止时间。", true)
	}
	var clientErr *knowledgeclient.Error
	if !errors.As(err, &clientErr) {
		return problem(uiprotocol.CodeInternal, "知识代理返回了未知错误。", false)
	}
	if p, ok := knowledgeProblemMap[clientErr.Code]; ok {
		return &p
	}
	switch clientErr.Code {
	case "DependencyUnavailable", knowledgeclient.CodeTransport, knowledgeclient.CodeRedirect,
		knowledgeclient.CodeHTTP, knowledgeclient.CodeProtocol, knowledgeclient.CodeIntegrity:
		return problem(uiprotocol.CodeDependencyUnavailable, "知识检索服务当前不可用或返回未通过校验，请稍后重新检索。", true)
	default:
		return problem(uiprotocol.CodeInternal, "知识代理返回了未知错误。", false)
	}
}
