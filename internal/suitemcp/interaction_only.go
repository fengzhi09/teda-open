package suitemcp

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"teda/internal/interactionmcp"
	"teda/internal/resourceapi"
)

const (
	interactionOnlySentinelScope  = "__interaction_only_no_suite__"
	interactionOnlyTokenKey       = "teda.suitemcp.interaction_only_token_binding"
	interactionOnlyScopeMCP       = "resource:access"
	interactionOnlyMaxBodyBytes   = 65536
	interactionOnlyMaxConcurrent  = 16
	interactionOnlyRequestTimeout = 5 * time.Second
	interactionOnlyInstructions   = "TEDA 受控动作独立 MCP 通道（未绑定套件目标）：仅暴露 teda_interaction_discover、teda_interaction_propose 与 teda_interaction_receipt 三个原生受控互动工具。未绑定套件前绝不授予知识、技能、套件流程、目录、管理、授权、批准或执行能力。"
)

type interactionAuthContextKey struct{}

type interactionResolvedAuth struct {
	binding resourceapi.Binding
	digest  [32]byte
}

func (r *Runtime) interactionStdioServer() (*mcp.Server, error) {
	if r == nil || r.authorizer == nil || r.interactionSvc == nil {
		return nil, resourceapi.NewProblem("DependencyUnavailable", "受控动作独立 MCP 服务未初始化。")
	}
	tok := strings.TrimSpace(r.token)
	if tok == "" {
		return nil, resourceapi.NewProblem("AccessDenied", "stdio 模式必须绑定启动期凭据。")
	}
	if _, _, err := r.authorizer.ResolveToken(context.Background(), tok); err != nil {
		return nil, err
	}
	return r.newInteractionOnlyMCPServer(tok), nil
}

func (r *Runtime) interactionRoutes(opts resourceapi.RoutesOptions) (http.Handler, error) {
	if r == nil || r.authorizer == nil || r.interactionSvc == nil {
		return nil, resourceapi.NewProblem("DependencyUnavailable", "受控动作独立 MCP 服务未初始化。")
	}
	if opts.MaxBodyBytes <= 0 {
		opts.MaxBodyBytes = interactionOnlyMaxBodyBytes
	}
	if opts.MaxConcurrent <= 0 {
		opts.MaxConcurrent = interactionOnlyMaxConcurrent
	}
	if opts.RequestTimeout <= 0 {
		opts.RequestTimeout = interactionOnlyRequestTimeout
	}
	mcpHandler := r.interactionStreamableHandler(opts)
	mux := http.NewServeMux()
	mux.Handle("/mcp", mcpHandler)
	mux.HandleFunc("/api/func_routes", r.handleInteractionOnlyFuncRoutes)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			writeInteractionProblem(w, resourceapi.NewProblem("InvalidQuery", "只接受 GET。").WithStatus(http.StatusMethodNotAllowed, "方法不允许"))
			return
		}
		writeInteractionJSON(w, http.StatusOK, map[string]any{
			"status":  "ok",
			"service": resourceapi.ServerName,
			"version": resourceapi.ServerVersion,
		})
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		writeInteractionProblem(w, resourceapi.NewProblem("EvidenceUnavailable", "没有该路径。"))
	})
	return guardInteractionHTTP(mux, opts), nil
}

func (r *Runtime) handleInteractionOnlyFuncRoutes(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeInteractionProblem(w, resourceapi.NewProblem("InvalidQuery", "只接受 POST。").WithStatus(http.StatusMethodNotAllowed, "方法不允许"))
		return
	}
	token := ""
	if scheme, rest, ok := strings.Cut(strings.TrimSpace(req.Header.Get("Authorization")), " "); ok && strings.EqualFold(scheme, "Bearer") {
		token = strings.TrimSpace(rest)
	}
	if _, _, err := r.authorizer.ResolveToken(req.Context(), token); err != nil {
		writeInteractionProblem(w, err)
		return
	}
	writeInteractionProblem(w, resourceapi.NewProblem("AccessDenied", "当前目标尚未绑定套件，拒绝访问知识、技能或套件资源接口，仅允许通过 /mcp 访问受控动作工具。"))
}

func (r *Runtime) interactionTokenVerifier() auth.TokenVerifier {
	return func(ctx context.Context, presented string, _ *http.Request) (*auth.TokenInfo, error) {
		if r.authorizer == nil {
			return nil, auth.ErrInvalidToken
		}
		binding, digest, err := r.authorizer.ResolveToken(ctx, presented)
		if err != nil {
			return nil, auth.ErrInvalidToken
		}
		exp := binding.ExpiresAt
		if exp.IsZero() {
			exp = time.Now().Add(time.Hour)
		}
		return &auth.TokenInfo{
			UserID:     binding.SubjectID,
			Scopes:     []string{interactionOnlyScopeMCP},
			Expiration: exp,
			Extra: map[string]any{
				interactionOnlyTokenKey: &interactionResolvedAuth{digest: digest, binding: binding},
			},
		}, nil
	}
}

func (r *Runtime) interactionStreamableHandler(opts resourceapi.RoutesOptions) http.Handler {
	server := r.newInteractionOnlyMCPServer("")
	logger := opts.Logger
	if logger == nil {
		logger = r.logger
	}
	raw := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{
		Stateless:                    true,
		JSONResponse:                 true,
		PropagateRequestCancellation: true,
		Logger:                       logger,
		MaxRequestBodyBytes:          opts.MaxBodyBytes,
	})
	return auth.RequireBearerToken(r.interactionTokenVerifier(), &auth.RequireBearerTokenOptions{
		Scopes: []string{interactionOnlyScopeMCP},
	})(raw)
}

func (r *Runtime) newInteractionOnlyMCPServer(stdioToken string) *mcp.Server {
	logger := r.logger
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(os.Stderr, nil))
	}
	server := mcp.NewServer(&mcp.Implementation{
		Name:    resourceapi.ServerName,
		Version: resourceapi.ServerVersion,
	}, &mcp.ServerOptions{
		Instructions:              interactionOnlyInstructions,
		Logger:                    logger,
		SupportedProtocolVersions: []string{resourceapi.ProtocolVersion},
		Capabilities: &mcp.ServerCapabilities{
			Tools: &mcp.ToolCapabilities{},
		},
		SetCacheable: func(_ context.Context, _ mcp.Request, c *mcp.Cacheable) {
			c.TTLMs = 0
			c.CacheScope = "private"
		},
	})
	server.AddReceivingMiddleware(r.interactionMCPMiddleware(stdioToken))

	// 复用 interactionmcp.Service 的工具定义（名称、标题、说明、注解），严格仅注册 3 个原生受控动作工具。
	toolDefs := make(map[string]*mcp.Tool, 3)
	for _, h := range r.interactionSvc.SuiteHooks() {
		if h.Tool != nil {
			toolDefs[h.Tool.Name] = h.Tool
		}
	}
	addInteractionTool[interactionmcp.DiscoverInput](server, toolDefs[interactionmcp.ToolDiscover], r.interactionSvc.Discover)
	addInteractionTool[interactionmcp.ProposeInput](server, toolDefs[interactionmcp.ToolPropose], r.interactionSvc.Propose)
	addInteractionTool[interactionmcp.ReceiptInput](server, toolDefs[interactionmcp.ToolReceipt], r.interactionSvc.Receipt)
	return server
}

func addInteractionTool[In, Out any](
	server *mcp.Server,
	tool *mcp.Tool,
	call func(ctx context.Context, binding resourceapi.Binding, in In) (Out, error),
) {
	if tool == nil {
		return
	}
	mcp.AddTool[In, any](server, tool, func(ctx context.Context, _ *mcp.CallToolRequest, in In) (*mcp.CallToolResult, any, error) {
		ra, ok := ctx.Value(interactionAuthContextKey{}).(interactionResolvedAuth)
		if !ok {
			return interactionToolProblemResult(resourceapi.NewProblem("AccessDenied", "缺少受信身份。")), nil, nil
		}
		out, err := call(ctx, ra.binding, in)
		if err != nil {
			return interactionToolProblemResult(err), nil, nil
		}
		return nil, out, nil
	})
}

func (r *Runtime) interactionMCPMiddleware(stdioToken string) mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			switch method {
			case "initialize", "notifications/initialized", "server/discover", "ping":
				return next(ctx, method, req)
			}
			ra, err := r.resolveInteractionMCPAuth(ctx, req, stdioToken)
			if err != nil {
				return interactionMCPFailure(method, err)
			}
			switch method {
			case "resources/list", "resources/read", "resources/templates/list", "skills/list", "skills/get":
				return nil, interactionMapMCPError(resourceapi.NewProblem("AccessDenied", "当前目标尚未绑定套件，拒绝访问知识、资源或技能能力。"))
			}
			ctx = context.WithValue(ctx, interactionAuthContextKey{}, ra)
			res, err := next(ctx, method, req)
			if err != nil {
				return nil, err
			}
			if method == "tools/call" {
				if ctr, ok := res.(*mcp.CallToolResult); ok && ctr != nil && ctr.IsError {
					return res, nil
				}
			}
			if _, revErr := r.authorizer.Reverify(ctx, ra.digest, ra.binding); revErr != nil {
				return interactionMCPFailure(method, revErr)
			}
			return res, nil
		}
	}
}

func (r *Runtime) resolveInteractionMCPAuth(ctx context.Context, req mcp.Request, stdioToken string) (interactionResolvedAuth, error) {
	if r.authorizer == nil {
		return interactionResolvedAuth{}, resourceapi.NewProblem("DependencyUnavailable", "未配置授权解析器。")
	}
	if stdioToken != "" {
		b, digest, err := r.authorizer.ResolveToken(ctx, stdioToken)
		return interactionResolvedAuth{binding: b, digest: digest}, err
	}
	ti := auth.TokenInfoFromContext(ctx)
	if req != nil && req.GetExtra() != nil && req.GetExtra().TokenInfo != nil {
		ti = req.GetExtra().TokenInfo
	}
	if ti == nil {
		return interactionResolvedAuth{}, resourceapi.NewProblem("AccessDenied", "缺少受信身份凭据。").WithStatus(http.StatusUnauthorized, "未认证")
	}
	rec, ok := ti.Extra[interactionOnlyTokenKey].(*interactionResolvedAuth)
	if !ok || rec == nil {
		return interactionResolvedAuth{}, resourceapi.NewProblem("AccessDenied", "受信凭据绑定缺失。").WithStatus(http.StatusUnauthorized, "未认证")
	}
	fresh, err := r.authorizer.Reverify(ctx, rec.digest, rec.binding)
	return interactionResolvedAuth{binding: fresh, digest: rec.digest}, err
}

func interactionMCPFailure(method string, err error) (mcp.Result, error) {
	if method == "tools/call" {
		return interactionToolProblemResult(err), nil
	}
	return nil, interactionMapMCPError(err)
}

func interactionToolProblemResult(err error) *mcp.CallToolResult {
	_, body := resourceapi.MarshalProblem(err)
	res := &mcp.CallToolResult{}
	res.SetError(errors.New(string(body)))
	return res
}

func interactionMapMCPError(err error) error {
	_, body := resourceapi.MarshalProblem(err)
	return errors.New(string(body))
}

func guardInteractionHTTP(next http.Handler, opts resourceapi.RoutesOptions) http.Handler {
	sem := make(chan struct{}, opts.MaxConcurrent)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !interactionHostIsLoopback(r.Host) {
			writeInteractionProblem(w, resourceapi.NewProblem("AccessDenied", "只接受回环主机名。"))
			return
		}
		if origin := r.Header.Get("Origin"); origin != "" && !slices.Contains(opts.AllowedOrigins, origin) {
			writeInteractionProblem(w, resourceapi.NewProblem("AccessDenied", "该 Origin 未获准。"))
			return
		}
		select {
		case sem <- struct{}{}:
			defer func() { <-sem }()
		default:
			writeInteractionProblem(w, resourceapi.NewProblem("RateLimited", "并发请求已达上限，请稍后重试。"))
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), opts.RequestTimeout)
		defer cancel()
		rc := http.NewResponseController(w)
		if deadline, ok := ctx.Deadline(); ok {
			_ = rc.SetReadDeadline(deadline)
			defer func() { _ = rc.SetReadDeadline(time.Time{}) }()
		}
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func interactionHostIsLoopback(host string) bool {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	name := strings.TrimPrefix(strings.TrimSuffix(host, "]"), "[")
	if strings.EqualFold(name, "localhost") {
		return true
	}
	ip := net.ParseIP(name)
	return ip != nil && ip.IsLoopback()
}

func writeInteractionRaw(w http.ResponseWriter, status int, contentType string, body []byte) {
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "private, no-store")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func writeInteractionJSON(w http.ResponseWriter, status int, payload any) {
	body, err := json.Marshal(payload)
	if err != nil {
		writeInteractionProblem(w, resourceapi.NewProblem("DependencyUnavailable", "结果序列化失败。"))
		return
	}
	writeInteractionRaw(w, status, "application/json; charset=utf-8", body)
}

func writeInteractionProblem(w http.ResponseWriter, err error) {
	p, body := resourceapi.MarshalProblem(err)
	writeInteractionRaw(w, p.Status, "application/problem+json; charset=utf-8", body)
}
