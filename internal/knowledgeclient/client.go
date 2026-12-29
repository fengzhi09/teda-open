// Package knowledgeclient 是知识检索服务的只读 HTTP 客户端。
//
// 它只调用本机 /api/func_routes 的 search 与 fetch：不缓存、不自动重试或恢复，
// 不改写也不脱敏服务返回的证据，脱敏与展示留给界面层。
package knowledgeclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"teda/internal/knowledge"
)

// DefaultPurpose 是未配置 TEDA_PURPOSE 时使用的用途。
const DefaultPurpose = "coding"

const (
	funcRoutesPath       = "/api/func_routes"
	requestTimeout       = 10 * time.Second
	maxResponseBytes     = 1 << 20
	searchLimit          = 20
	searchMaxOutputBytes = 65536
	fetchMaxOutputBytes  = 65536
)

// 客户端自身的稳定错误代码。服务 Problem 的白名单代码原样作为 Code 返回，不另起名字。
const (
	CodeInvalidConfig = "InvalidConfig"   // 配置缺项或不合法
	CodeInvalidArgs   = "InvalidArgument" // 调用参数不合法
	CodeTransport     = "Transport"       // 无法连接服务或连接中断
	CodeTimeout       = "Timeout"         // 超过内置期限或调用方期限
	CodeCanceled      = "Canceled"        // 调用方取消
	CodeRedirect      = "Redirect"        // 服务要求重定向，已拒绝
	CodeHTTP          = "HTTPError"       // 非 200 且没有可读的问题代码
	CodeProtocol      = "Protocol"        // 响应不是严格的合同 JSON
	CodeIntegrity     = "Integrity"       // 响应自洽性或完整性校验不通过
)

// Error 是本包返回的唯一错误类型。Error() 只含稳定代码与本包自带的中文说明，
// 不含响应体、服务 detail、凭据或本地路径。cause 只可能是 context 错误，供 errors.Is 判断。
type Error struct {
	Code    string // 稳定代码
	Message string // 中文说明
	Status  int    // HTTP 状态码；未收到响应时为 0
	cause   error
}

func (e *Error) Error() string { return e.Code + "：" + e.Message }
func (e *Error) Unwrap() error { return e.cause }

func fail(code, message string) error    { return &Error{Code: code, Message: message} }
func invalidConfig(message string) error { return fail(CodeInvalidConfig, message) }
func integrity(message string) error     { return fail(CodeIntegrity, message) }

var (
	digestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	errRedirect   = errors.New("redirect refused")
	// problemCodes 是允许透出给调用方的服务问题代码；其余按 HTTPError 处理，detail 永不回显。
	problemCodes = map[string]bool{
		"InvalidQuery": true, "AccessDenied": true, "EvidenceUnavailable": true, "NeedsRestore": true,
		"CursorStale": true, "StaleSelection": true, "BudgetExceeded": true,
		"DependencyUnavailable": true, "RateLimited": true,
	}
)

// Config 是连接知识检索服务的全部配置。Token 只保存在内存：不落盘，任何 fmt 动词都不输出它。
type Config struct {
	URL     string // 形如 http://127.0.0.1:8787
	Token   string `json:"-"` // 检索凭据，取自 TEDA_RETRIEVAL_TOKEN；不参与序列化
	TaskID  string // 任务由配置显式给出，客户端不从会话推断
	Purpose string // 用途，缺省为 coding
}

// Format 让所有格式化动词都只输出脱敏后的配置。
func (c Config) Format(f fmt.State, _ rune) {
	fmt.Fprintf(f, "knowledgeclient.Config{URL:%s TaskID:%s Purpose:%s Token:已隐藏}", c.URL, c.TaskID, c.Purpose)
}

func (c Config) normalized() Config {
	if strings.TrimSpace(c.Purpose) == "" {
		c.Purpose = DefaultPurpose
	}
	return c
}

// ConfigFromEnv 读取 TEDA_KNOWLEDGE_URL、TEDA_RETRIEVAL_TOKEN、TEDA_TASK_ID 与 TEDA_PURPOSE
// （缺省为 coding）。任何缺项都返回 InvalidConfig，且不回显 Token 的值。
func ConfigFromEnv() (Config, error) {
	cfg := Config{
		URL:     os.Getenv("TEDA_KNOWLEDGE_URL"),
		Token:   os.Getenv("TEDA_RETRIEVAL_TOKEN"),
		TaskID:  os.Getenv("TEDA_TASK_ID"),
		Purpose: os.Getenv("TEDA_PURPOSE"),
	}.normalized()
	_, err := cfg.validated()
	return cfg, err
}

// validated 校验配置并返回已解析的服务地址。
func (c Config) validated() (*url.URL, error) {
	switch {
	case strings.TrimSpace(c.URL) == "":
		return nil, invalidConfig("缺少服务地址：请设置 TEDA_KNOWLEDGE_URL")
	case strings.TrimSpace(c.Token) == "":
		return nil, invalidConfig("缺少检索凭据：请设置 TEDA_RETRIEVAL_TOKEN")
	case strings.TrimSpace(c.TaskID) == "":
		return nil, invalidConfig("缺少任务：请设置 TEDA_TASK_ID，客户端不从会话推断任务")
	}
	base, err := url.Parse(c.URL)
	// 只接受 http 加回环字面 IP，且没有用户信息、查询、片段或 / 以外的路径，杜绝借地址出网或夹带。
	if err != nil || !strings.EqualFold(base.Scheme, "http") || base.Host == "" || base.User != nil || base.Opaque != "" ||
		base.RawPath != "" || (base.Path != "" && base.Path != "/") || base.RawQuery != "" || base.ForceQuery ||
		base.Fragment != "" || base.RawFragment != "" {
		return nil, invalidConfig("TEDA_KNOWLEDGE_URL 不合法：只允许 http 加回环字面 IP，例如 http://127.0.0.1:8787，且不含用户信息、查询、片段或 / 以外的路径")
	}
	if ip := net.ParseIP(base.Hostname()); ip == nil || !ip.IsLoopback() {
		return nil, invalidConfig("TEDA_KNOWLEDGE_URL 不合法：主机必须是回环字面 IP，例如 127.0.0.1 或 [::1]")
	}
	return base, nil
}

// New 校验配置并创建只读客户端。客户端创建后不可变，可被多个 goroutine 同时使用。
func New(cfg Config) (*Client, error) {
	cfg = cfg.normalized()
	base, err := cfg.validated()
	if err != nil {
		return nil, err
	}
	return &Client{
		endpoint: base.JoinPath("api", "func_routes").String(),
		token:    cfg.Token,
		taskID:   cfg.TaskID,
		purpose:  cfg.Purpose,
		http:     newHTTPClient(),
	}, nil
}

// Client 是知识检索服务的只读客户端。
type Client struct {
	endpoint string
	token    string
	taskID   string
	purpose  string
	http     *http.Client
}

func newHTTPClient() *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			Proxy:              nil, // 不读取环境代理，只直连已校验的回环地址
			DisableCompression: true,
			DisableKeepAlives:  true, // 每次请求独立连接，不留需要关闭的空闲连接，也不会复用已失效的旧连接
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return errRedirect },
	}
}

// SearchOptions 控制受控知识/经验检索的可选过滤参数；task_id 与 purpose 始终由客户端启动配置固定，不可由调用方覆盖。
type SearchOptions struct {
	Query              string
	RequiredDimensions map[string][]string
	ObjectScope        map[string]string
	ExcludeIDs         []string
	Limit              int
}

// Search 按已配置的任务与用途检索，limit 固定为 20，max_output_bytes 固定为 65536。
func (c *Client) Search(ctx context.Context, query string) (knowledge.SearchOutput, error) {
	return c.SearchWithOptions(ctx, SearchOptions{Query: query})
}

// SearchWithOptions 按已配置的任务与用途执行带可选维度、范围与条数上限的受控检索。
// 每次均直连本机 API 并校验合同与响应自洽性，不缓存、不自动重试、不绕过授权边界。
func (c *Client) SearchWithOptions(ctx context.Context, opts SearchOptions) (knowledge.SearchOutput, error) {
	if strings.TrimSpace(opts.Query) == "" {
		return knowledge.SearchOutput{}, fail(CodeInvalidArgs, "查询词不能为空")
	}
	limit := opts.Limit
	if limit == 0 {
		limit = searchLimit
	}
	if limit < 1 || limit > 50 {
		return knowledge.SearchOutput{}, fail(CodeInvalidArgs, "limit 必须在 1 到 50 之间")
	}
	budget := searchMaxOutputBytes
	input := knowledge.SearchInput{
		APIVersion:     knowledge.APIVersion,
		TaskID:         c.taskID,
		Purpose:        c.purpose,
		Query:          opts.Query,
		Limit:          &limit,
		MaxOutputBytes: &budget,
	}
	if len(opts.RequiredDimensions) > 0 {
		dims := make(map[string][]string, len(opts.RequiredDimensions))
		for k, vals := range opts.RequiredDimensions {
			dims[k] = slices.Clone(vals)
		}
		input.RequiredDimensions = dims
	}
	if len(opts.ObjectScope) > 0 {
		input.ObjectScope = maps.Clone(opts.ObjectScope)
	}
	if len(opts.ExcludeIDs) > 0 {
		input.ExcludeIDs = slices.Clone(opts.ExcludeIDs)
	}
	var out knowledge.SearchOutput
	if err := c.call(ctx, knowledge.ToolSearch, knowledge.FuncSearch, input, &out); err != nil {
		return knowledge.SearchOutput{}, err
	}
	if err := verifySearch(out); err != nil {
		return knowledge.SearchOutput{}, err
	}
	return out, nil
}

// Fetch 精读检索时选中的命中。每次都请求服务重新核验权限、来源资格与原字节，不缓存、不重试、不恢复。
// 返回值的来源、验证记录与可用性必须与所选 hit 完全一致，text 的 UTF-8 原字节摘要必须等于 span_digest。
func (c *Client) Fetch(ctx context.Context, hit knowledge.Hit, view knowledge.View) (knowledge.FetchOutput, error) {
	switch {
	case strings.TrimSpace(hit.EvidenceRef) == "":
		return knowledge.FetchOutput{}, fail(CodeInvalidArgs, "所选命中缺少 evidence_ref")
	case !digestPattern.MatchString(hit.Source.SpanDigest):
		return knowledge.FetchOutput{}, fail(CodeInvalidArgs, "所选命中缺少合法的 span_digest")
	case strings.TrimSpace(view.QueryView) == "":
		return knowledge.FetchOutput{}, fail(CodeInvalidArgs, "缺少检索时固定下来的 query_view，请先检索")
	}
	budget, queryView := fetchMaxOutputBytes, view.QueryView
	var out knowledge.FetchOutput
	err := c.call(ctx, knowledge.ToolFetch, knowledge.FuncFetch, knowledge.FetchInput{
		APIVersion: knowledge.APIVersion, TaskID: c.taskID, Purpose: c.purpose,
		EvidenceRef: hit.EvidenceRef, ExpectedDigest: hit.Source.SpanDigest,
		MaxOutputBytes: &budget, QueryView: &queryView,
	}, &out)
	if err != nil {
		return knowledge.FetchOutput{}, err
	}
	if err := verifyFetch(out, hit); err != nil {
		return knowledge.FetchOutput{}, err
	}
	return out, nil
}

// envelope 是统一分发入口的请求封套。
type envelope struct {
	FuncName string `json:"func_name"`
	FuncAuth string `json:"func_auth"`
	FuncArgs any    `json:"func_args"`
}

// call 发出一次请求：内置 10 秒期限、响应 1 MiB 硬上限、非 200 只读问题代码、
// 成功响应先按工具输出合同整体校验，再严格解码。
func (c *Client) call(ctx context.Context, tool, funcName string, args any, out any) error {
	payload, err := json.Marshal(envelope{FuncName: funcName, FuncAuth: c.token, FuncArgs: args})
	if err != nil {
		return fail(CodeInvalidArgs, "无法构造请求")
	}
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(payload))
	if err != nil {
		return invalidConfig("服务地址无法用于请求")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return requestFailure(ctx, err, "无法连接知识检索服务")
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return requestFailure(ctx, err, "读取响应时连接中断")
	}
	if len(body) > maxResponseBytes {
		return fail(CodeProtocol, "响应体超过 1 MiB 上限，已拒绝")
	}
	if resp.StatusCode != http.StatusOK {
		return httpFailure(resp, body)
	}
	if mediaType(resp.Header.Get("Content-Type")) != "application/json" {
		return fail(CodeProtocol, "成功响应的 Content-Type 不是 application/json")
	}
	// 先按服务自身的输出合同整体校验原始 body：必填字段、null、长度与关联约束都在合同里，
	// 手写字段检查无法覆盖，失败一律是协议错误，不进入解码与自洽性验证。
	if err := knowledge.ValidateOutput(tool, body); err != nil {
		return fail(CodeProtocol, "成功响应不符合 "+tool+" 的输出合同")
	}
	if knowledge.StrictDecode(body, out) != nil {
		return fail(CodeProtocol, "成功响应不是严格的单个合同 JSON 对象")
	}
	return nil
}

// requestFailure 只在没拿到完整响应时使用；说明文字固定，不带入底层错误文本。
func requestFailure(ctx context.Context, err error, message string) error {
	switch ctx.Err() {
	case context.Canceled:
		return &Error{Code: CodeCanceled, Message: "请求已取消", cause: ctx.Err()}
	case context.DeadlineExceeded:
		return &Error{Code: CodeTimeout, Message: "请求超过内置 10 秒期限或调用方设定的更早期限", cause: ctx.Err()}
	}
	if errors.Is(err, errRedirect) {
		return &Error{Code: CodeRedirect, Message: "服务返回重定向，已拒绝"}
	}
	return &Error{Code: CodeTransport, Message: message}
}

// httpFailure 把非 200 响应转成稳定错误：只有内容、状态码都自洽的白名单问题代码可读，detail 不回显。
func httpFailure(resp *http.Response, body []byte) error {
	if mediaType(resp.Header.Get("Content-Type")) == "application/problem+json" {
		var p knowledge.Problem
		if knowledge.StrictDecode(body, &p) == nil && p.Status == resp.StatusCode && problemCodes[p.Code] &&
			p.Type == knowledge.NewProblem(p.Code, "").Type {
			return &Error{Code: p.Code, Message: knowledge.NewProblem(p.Code, "").Title, Status: p.Status}
		}
	}
	return &Error{Code: CodeHTTP, Message: "服务返回 HTTP " + strconv.Itoa(resp.StatusCode) + "，且没有可读的问题代码", Status: resp.StatusCode}
}

func mediaType(value string) string {
	media, _, err := mime.ParseMediaType(value)
	if err != nil {
		return ""
	}
	return strings.ToLower(media)
}

// verifySearch 确认检索结果自洽：状态合法、查询视图存在、每条命中的来源与摘要齐全，没有自相矛盾的“空成功”。
func verifySearch(out knowledge.SearchOutput) error {
	switch {
	case out.APIVersion != knowledge.APIVersion:
		return integrity("检索结果的 api_version 不是 \"1\"")
	case out.RequestID == "":
		return integrity("检索结果缺少 request_id")
	case out.View.QueryView == "":
		return integrity("检索结果缺少 query_view")
	case out.View.ReleaseRef == "" || out.View.IndexRevision == "":
		return integrity("检索结果缺少发布或索引修订")
	}
	for i, hit := range out.Items {
		if reason := hitProblem(hit); reason != "" {
			return integrity("第 " + strconv.Itoa(i+1) + " 条命中" + reason)
		}
	}
	switch out.Status {
	case "ok":
		if len(out.Items) == 0 {
			return integrity("状态为 ok 却没有任何命中")
		}
	case "empty":
		if len(out.Items) != 0 || out.NextCursor != nil {
			return integrity("状态为 empty 却带有命中或分页游标")
		}
	case "partial":
		if len(out.Items) == 0 || len(out.PartialReasons) == 0 {
			return integrity("状态为 partial 却没有命中或 partial_reasons")
		}
	default:
		return integrity("检索结果的 status 不合法")
	}
	if out.NextCursor != nil && *out.NextCursor == "" {
		return integrity("分页游标为空")
	}
	return nil
}

// hitProblem 返回命中项不符合合同的原因，合法时返回空串。
func hitProblem(hit knowledge.Hit) string {
	source, v := hit.Source, hit.Validation
	switch {
	case hit.EvidenceRef == "":
		return "缺少 evidence_ref"
	case hit.Revision < 1:
		return "的 revision 不是正整数"
	case source.SnapshotRef == "" || source.UpstreamVersion == "" || source.Locator == "":
		return "的来源定位缺失"
	case !digestPattern.MatchString(source.ContentDigest):
		return "的 content_digest 不合法"
	case !digestPattern.MatchString(source.SpanDigest):
		return "的 span_digest 不合法"
	case v.RecordRef == "":
		return "缺少验证记录 record_ref"
	case !validationState(v.SourceFaithfulness) || !validationState(v.ProfessionalCorrectness) || !validationState(v.TaskApplicability):
		return "的验证状态不合法"
	case hit.Eligibility != "current":
		return "的 eligibility 不是 current"
	}
	return ""
}

func validationState(value string) bool {
	return value == "pass" || value == "fail" || value == "not_checked"
}

// verifyFetch 确认精读结果就是当初选中的那条命中，且原文字节与片段摘要一致。
// 客户端拿不到整份原文，因此不验证 content_digest，只比较固定的来源元数据。
func verifyFetch(out knowledge.FetchOutput, hit knowledge.Hit) error {
	switch {
	case out.APIVersion != knowledge.APIVersion:
		return integrity("精读结果的 api_version 不是 \"1\"")
	case out.RequestID == "" || out.CheckedAt == "" || out.MimeType == "":
		return integrity("精读结果缺少 request_id、checked_at 或 mime_type")
	case out.EvidenceRef != hit.EvidenceRef:
		return integrity("精读结果的 evidence_ref 与所选命中不一致")
	case out.Source != hit.Source:
		return integrity("精读结果的来源与检索时不一致，证据可能已更新，请重新检索")
	case out.Validation != hit.Validation:
		return integrity("精读结果的验证记录与检索时不一致，请重新检索")
	case out.Eligibility != hit.Eligibility || out.Eligibility != "current":
		return integrity("精读结果的 eligibility 与所选命中不一致或不是 current")
	case knowledge.Digest([]byte(out.Text)) != hit.Source.SpanDigest:
		return integrity("精读原文的 SHA-256 与 span_digest 不一致，内容可能被改写")
	}
	return nil
}
