package knowledge

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

//go:embed assets/mcp-tools.json
var toolsJSON []byte

// ProtocolVersion 是本服务实际支持的 MCP 协议版本。
const ProtocolVersion = "2026-07-28"

// ServerName 与 ServerVersion 是 MCP 服务端标识。
const (
	ServerName    = "teda-knowledge"
	ServerVersion = "0.1.0"
)

const scopeRead = "knowledge:read"

// FuncSearch 与 FuncFetch 是统一分发入口的 func_name。
const (
	FuncSearch = "context.knowledge.search"
	FuncFetch  = "context.knowledge.fetch"
)

// ToolSearch 与 ToolFetch 是 MCP 工具名。
const (
	ToolSearch = "teda_knowledge_search"
	ToolFetch  = "teda_knowledge_fetch"
)

// EmbeddedTools 返回包内嵌入的生成工具定义原文。
func EmbeddedTools() []byte { return toolsJSON }

// ToolDefinitions 读取知识服务内嵌的 MCP 工具定义。
func ToolDefinitions() ([]*mcp.Tool, error) {
	var doc struct {
		Tools []*mcp.Tool `json:"tools"`
	}
	if err := json.Unmarshal(toolsJSON, &doc); err != nil {
		return nil, err
	}
	if len(doc.Tools) == 0 {
		return nil, errors.New("嵌入的工具定义为空")
	}
	return doc.Tools, nil
}

func toolByName(tools []*mcp.Tool, name string) (*mcp.Tool, error) {
	for _, tool := range tools {
		if tool.Name == name {
			return tool, nil
		}
	}
	return nil, errors.New("嵌入的工具定义缺少 " + name)
}

// MCPServer 构造只声明 tools 能力的 MCP 服务。fixed 非空时用于 stdio 的启动器绑定身份。
func (s *Service) MCPServer(logger *slog.Logger, fixed *trustedCredential) (*mcp.Server, error) {
	tools, err := ToolDefinitions()
	if err != nil {
		return nil, err
	}
	server := mcp.NewServer(&mcp.Implementation{Name: ServerName, Version: ServerVersion}, &mcp.ServerOptions{
		Logger:                    logger,
		SupportedProtocolVersions: []string{ProtocolVersion},
		Capabilities:              &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{}},
		SetCacheable: func(_ context.Context, _ mcp.Request, c *mcp.Cacheable) {
			c.TTLMs = 0
			c.CacheScope = "private"
		},
	})
	if err := addKnowledgeTool(server, tools, ToolSearch, s, fixed, s.Search); err != nil {
		return nil, err
	}
	if err := addKnowledgeTool(server, tools, ToolFetch, s, fixed, s.Fetch); err != nil {
		return nil, err
	}
	return server, nil
}

func addKnowledgeTool[In, Out any](
	server *mcp.Server, tools []*mcp.Tool, name string, s *Service, fixed *trustedCredential,
	fn func(context.Context, *State, Identity, In) (*Out, error),
) error {
	tool, err := toolByName(tools, name)
	if err != nil {
		return err
	}
	mcp.AddTool[In, Out](server, tool,
		func(ctx context.Context, req *mcp.CallToolRequest, in In) (*mcp.CallToolResult, Out, error) {
			var zero Out
			st, id, cred, err := s.identify(req, fixed)
			if err != nil {
				return problemResult(err, zero)
			}
			out, err := fn(ctx, st, id, in)
			if err != nil {
				return problemResult(err, zero)
			}
			if err := s.reverify(st, cred); err != nil {
				return problemResult(err, zero)
			}
			return nil, *out, nil
		})
	return nil
}

// trustedCredential 是认证时刻解析出的受信凭据摘要，只在进程内存中存活，不持久化也不输出。
type trustedCredential struct {
	digest    [32]byte
	subjectID string
	recipient string
}

// credentialKey 是 TokenInfo.Extra 中保存受信凭据的键。
const credentialKey = "teda.knowledge.credential"

func credentialDigest(presented string) [32]byte { return sha256.Sum256([]byte(presented)) }

func (s *Service) verifyTrusted(st *State, cred *trustedCredential) (Identity, error) {
	id, err := s.resolveCredential(st, cred.digest)
	if err != nil {
		return Identity{}, err
	}
	if id.SubjectID != cred.subjectID || id.RecipientProfile != cred.recipient {
		return Identity{}, NewProblem("AccessDenied", "凭据在当前目录中的身份已变化。").WithStatus(401, "未认证")
	}
	return id, nil
}

// identify 用当前目录重新核验本请求实际凭据，只凭 subject 复用旧授权会让已撤回的凭据继承新状态权限。
func (s *Service) identify(req *mcp.CallToolRequest, fixed *trustedCredential) (*State, Identity, *trustedCredential, error) {
	st, err := s.Current()
	if err != nil {
		return nil, Identity{}, nil, NewProblem("DependencyUnavailable", "目录当前不可用。")
	}
	cred := fixed
	if cred == nil {
		if req == nil || req.Extra == nil || req.Extra.TokenInfo == nil {
			return nil, Identity{}, nil, NewProblem("AccessDenied", "缺少受信身份。").WithStatus(401, "未认证")
		}
		bound, ok := req.Extra.TokenInfo.Extra[credentialKey].(*trustedCredential)
		if !ok {
			return nil, Identity{}, nil, NewProblem("AccessDenied", "缺少受信凭据。").WithStatus(401, "未认证")
		}
		cred = bound
	}
	id, err := s.verifyTrusted(st, cred)
	if err != nil {
		return nil, Identity{}, nil, err
	}
	return st, id, cred, nil
}

// reverify 在执行后用当前目录再次核验同一凭据与快照，撤销或改绑立即作废本次结果。
func (s *Service) reverify(st *State, cred *trustedCredential) error {
	if cred == nil {
		return nil
	}
	current, err := s.Current()
	if err != nil {
		return NewProblem("DependencyUnavailable", "目录当前不可用。")
	}
	if current.Digest != st.Digest {
		return NewProblem("CursorStale", "目录在本次请求期间发生变化，结果已丢弃，请重新查询。")
	}
	_, err = s.verifyTrusted(current, cred)
	return err
}

// problemResult 把业务错误转成 isError 文本，文本内容是稳定的 Problem JSON，不产生结构化输出。
func problemResult[T any](err error, zero T) (*mcp.CallToolResult, T, error) {
	var problem *Problem
	if !errors.As(err, &problem) {
		return nil, zero, err
	}
	problem.RequestID = newRequestID()
	body, marshalErr := json.Marshal(problem)
	if marshalErr != nil {
		return nil, zero, err
	}
	result := &mcp.CallToolResult{}
	result.SetError(errors.New(string(body)))
	return result, zero, nil
}

// StdioServer 构造 stdio MCP 服务，身份由启动器在指定环境变量中提供的凭据决定。
func (s *Service) StdioServer(logger *slog.Logger, envName string) (*mcp.Server, error) {
	st, err := s.Current()
	if err != nil {
		return nil, err
	}
	value := osGetenv(envName)
	if value == "" {
		return nil, NewProblem("DependencyUnavailable", "环境变量 "+envName+" 未设置，无法绑定本机受控凭据。")
	}
	identity, err := s.ResolveToken(st, value)
	if err != nil {
		return nil, NewProblem("DependencyUnavailable", "环境变量 "+envName+" 的值不是目录中登记的受控凭据。")
	}
	// stdio 的固定身份同样按凭据摘要逐次核验，目录改绑或环境变量更换后立即撤权，不会扩大成永久授权。
	return s.MCPServer(logger, &trustedCredential{
		digest: credentialDigest(value), subjectID: identity.SubjectID, recipient: identity.RecipientProfile,
	})
}

// TokenVerifier 把不透明 Bearer 凭据解析成受信身份；目录不可用时按无效凭据拒绝。
func (s *Service) TokenVerifier() auth.TokenVerifier {
	return func(_ context.Context, presented string, _ *http.Request) (*auth.TokenInfo, error) {
		st, err := s.Current()
		if err != nil {
			return nil, auth.ErrInvalidToken
		}
		id, err := s.ResolveToken(st, presented)
		if err != nil {
			return nil, auth.ErrInvalidToken
		}
		return &auth.TokenInfo{
			UserID: id.SubjectID, Scopes: []string{scopeRead},
			Expiration: time.Now().Add(time.Hour),
			Extra: map[string]any{
				"recipient":   id.RecipientProfile,
				credentialKey: &trustedCredential{digest: credentialDigest(presented), subjectID: id.SubjectID, recipient: id.RecipientProfile},
			},
		}, nil
	}
}

// StreamableHandler 返回受 Bearer 保护的 MCP HTTP 处理器。
func (s *Service) StreamableHandler(logger *slog.Logger) (http.Handler, error) {
	server, err := s.MCPServer(logger, nil)
	if err != nil {
		return nil, err
	}
	raw := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{
		Stateless: true, JSONResponse: true, PropagateRequestCancellation: true,
		Logger: logger, MaxRequestBodyBytes: 65536,
	})
	return auth.RequireBearerToken(s.TokenVerifier(), &auth.RequireBearerTokenOptions{Scopes: []string{scopeRead}})(raw), nil
}

// RoutesOptions 是本机受控服务的传输限额。
type RoutesOptions struct {
	AllowedOrigins []string
	MaxBodyBytes   int64
	MaxConcurrent  int
	RequestTimeout time.Duration
	Logger         *slog.Logger
}

// DefaultRoutesOptions 返回默认限额。
func DefaultRoutesOptions(logger *slog.Logger) RoutesOptions {
	return RoutesOptions{AllowedOrigins: nil, MaxBodyBytes: 65536, MaxConcurrent: 16, RequestTimeout: 5 * time.Second, Logger: logger}
}

// Routes 组装同端口的 /api/func_routes 与 /mcp。
func (s *Service) Routes(opts RoutesOptions) (http.Handler, error) {
	mcpHandler, err := s.StreamableHandler(opts.Logger)
	if err != nil {
		return nil, err
	}
	mux := http.NewServeMux()
	mux.Handle("/api/func_routes", s.funcRoutes(opts))
	mux.Handle("/mcp", mcpHandler)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeProblem(w, NewProblem("EvidenceUnavailable", "没有该路径。").WithStatus(404, "路径不存在"))
	})
	return guard(mux, opts), nil
}

func guard(next http.Handler, opts RoutesOptions) http.Handler {
	sem := make(chan struct{}, opts.MaxConcurrent)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !hostIsLoopback(r.Host) {
			writeProblem(w, NewProblem("AccessDenied", "只接受回环主机名。"))
			return
		}
		if origin := r.Header.Get("Origin"); origin != "" && !slices.Contains(opts.AllowedOrigins, origin) {
			writeProblem(w, NewProblem("AccessDenied", "该 Origin 未获准。"))
			return
		}
		select {
		case sem <- struct{}{}:
			defer func() { <-sem }()
		default:
			writeProblem(w, NewProblem("RateLimited", "并发请求已达上限，请稍后重试。"))
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), opts.RequestTimeout)
		defer cancel()
		// 只设置 context 不会中断已阻塞的请求体读取，必须把截止时间落到连接读操作上，超时才真正回收并发槽位。
		rc := http.NewResponseController(w)
		if deadline, ok := ctx.Deadline(); ok {
			_ = rc.SetReadDeadline(deadline)
			defer func() { _ = rc.SetReadDeadline(time.Time{}) }()
		}
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func hostIsLoopback(host string) bool {
	name := host
	if h, _, err := net.SplitHostPort(host); err == nil {
		name = h
	}
	if name == "localhost" {
		return true
	}
	ip := net.ParseIP(name)
	return ip != nil && ip.IsLoopback()
}

// ValidateListen 只允许字面回环地址或 localhost，不提供公网模式。
func ValidateListen(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return errors.New("监听地址必须形如 127.0.0.1:8787")
	}
	if !hostIsLoopback(host) {
		return errors.New("只允许监听字面回环 IP 或 localhost")
	}
	return nil
}

// Readiness 是启动后输出的一行 JSON，不含任何凭据。
type Readiness struct {
	Address string `json:"address"`
	HTTPURL string `json:"http_url"`
	MCPURL  string `json:"mcp_url"`
}

// NewReadiness 按实际监听地址生成就绪信息。
func NewReadiness(addr net.Addr) Readiness {
	base := "http://" + addr.String()
	return Readiness{Address: addr.String(), HTTPURL: base + "/api/func_routes", MCPURL: base + "/mcp"}
}

type envelope struct {
	FuncName string          `json:"func_name"`
	FuncArgs json.RawMessage `json:"func_args"`
	FuncAuth string          `json:"func_auth"`
}

// StrictDecode 严格解码单个 JSON 值：未知字段与尾部多余内容都拒绝。
func StrictDecode(raw []byte, target any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(target); err != nil {
		return err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errors.New("存在多余内容")
	}
	return nil
}

func jsonContentType(value string) bool {
	media := strings.TrimSpace(strings.Split(value, ";")[0])
	return strings.EqualFold(media, "application/json")
}

func (s *Service) funcRoutes(opts RoutesOptions) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			writeProblem(w, NewProblem("InvalidQuery", "只接受 POST。").WithStatus(405, "方法不允许"))
			return
		}
		if !jsonContentType(r.Header.Get("Content-Type")) {
			writeProblem(w, NewProblem("InvalidQuery", "Content-Type 必须为 application/json。"))
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, opts.MaxBodyBytes+1))
		if err != nil {
			writeProblem(w, NewProblem("InvalidQuery", "请求体不可读或读取已超过请求截止时间。"))
			return
		}
		if err := r.Context().Err(); err != nil {
			writeProblem(w, NewProblem("DependencyUnavailable", "请求已取消或超时。"))
			return
		}
		if int64(len(body)) > opts.MaxBodyBytes {
			writeProblem(w, NewProblem("BudgetExceeded", "请求体超出输入上限。"))
			return
		}
		var env envelope
		if err := StrictDecode(body, &env); err != nil {
			writeProblem(w, NewProblem("InvalidQuery", "请求封套不是严格的 JSON 对象。"))
			return
		}
		if len(env.FuncArgs) == 0 || string(env.FuncArgs) == "null" {
			writeProblem(w, NewProblem("InvalidQuery", "func_args 缺失。"))
			return
		}
		st, err := s.Current()
		if err != nil {
			writeProblem(w, NewProblem("DependencyUnavailable", "目录当前不可用。"))
			return
		}
		id, err := s.ResolveToken(st, env.FuncAuth)
		if err != nil {
			writeProblem(w, err)
			return
		}
		switch env.FuncName {
		case FuncSearch:
			handleFuncRoute(w, r, st, id, ToolSearch, "SearchInput", env.FuncArgs, s.Search)
		case FuncFetch:
			handleFuncRoute(w, r, st, id, ToolFetch, "FetchInput", env.FuncArgs, s.Fetch)
		default:
			writeProblem(w, NewProblem("InvalidQuery", "未知 func_name。"))
		}
	})
}

func handleFuncRoute[In, Out any](
	w http.ResponseWriter, r *http.Request, st *State, id Identity,
	toolName, inputName string, rawArgs json.RawMessage,
	fn func(context.Context, *State, Identity, In) (*Out, error),
) {
	if err := ValidateInput(toolName, rawArgs); err != nil {
		writeProblem(w, NewProblem("InvalidQuery", "func_args 与 "+inputName+" 合同不符。"))
		return
	}
	var in In
	if err := StrictDecode(rawArgs, &in); err != nil {
		writeProblem(w, NewProblem("InvalidQuery", "func_args 与 "+inputName+" 不符。"))
		return
	}
	out, err := fn(r.Context(), st, id, in)
	if err != nil {
		writeProblem(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	body, err := json.Marshal(payload)
	if err != nil {
		writeProblem(w, NewProblem("DependencyUnavailable", "结果序列化失败。"))
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "private, no-store")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func writeProblem(w http.ResponseWriter, err error) {
	var problem *Problem
	if !errors.As(err, &problem) {
		problem = NewProblem("DependencyUnavailable", "内部错误。")
	}
	if problem.RequestID == "" {
		problem.RequestID = newRequestID()
	}
	body, marshalErr := json.Marshal(problem)
	if marshalErr != nil {
		body = []byte(`{"code":"DependencyUnavailable","status":503}`)
	}
	w.Header().Set("Content-Type", "application/problem+json; charset=utf-8")
	w.Header().Set("Cache-Control", "private, no-store")
	w.WriteHeader(problem.Status)
	_, _ = w.Write(body)
}

// Serve 在给定监听器上运行服务，ctx 取消时优雅关闭。
func Serve(ctx context.Context, listener net.Listener, handler http.Handler) error {
	server := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second}
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = server.Shutdown(shutdown)
		case <-done:
		}
	}()
	err := server.Serve(listener)
	close(done)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
