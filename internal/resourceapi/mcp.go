package resourceapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"teda/internal/datadisplay"
)

const (
	tokenBindingKey = "teda.resourceapi.token_binding"
	scopeMCP        = "resource:access"
)

type authContextKey struct{}

type resolvedAuth struct {
	binding Binding
	digest  [32]byte
}

type tokenBindingRecord struct {
	digest  [32]byte
	binding Binding
}

// SkillsListParams 是 MCP skills/list 扩展方法入参。
type SkillsListParams struct {
	mcp.ParamsBase
	Source    string `json:"source,omitempty"`
	PackageID string `json:"package_id,omitempty"`
}

// SkillsListResult 是 MCP skills/list 扩展方法出参。
type SkillsListResult struct {
	mcp.ResultBase
	SkillListOutput
}

// SkillsGetParams 是 MCP skills/get 扩展方法入参。
type SkillsGetParams struct {
	mcp.ParamsBase
	Name           string `json:"name,omitempty"`
	URI            string `json:"uri,omitempty"`
	ExpectedDigest string `json:"expected_digest,omitempty"`
	IncludeContent bool   `json:"include_content,omitempty"`
	MaxBytes       int    `json:"max_bytes,omitempty"`
}

// SkillsGetResult 是 MCP skills/get 扩展方法出参。
type SkillsGetResult struct {
	mcp.ResultBase
	SkillDetail
}

const serverInstructions = "TEDA 资源与能力服务（teda-mcp）：先调用 teda_resource_search 获取获准目录、固定修订与章节/附件真实摘要，再通过 teda_resource_fetch 或 resources/read 按固定修订精读。支持扩展的客户端可经 skills/list 与 skills/get 发现只读说明，仅工具客户端可降级使用 teda_skill_list、teda_skill_get 与 teda_guide。阅读说明不会激活流程或授予额外权限；teda_ask_user 仅用于普通业务澄清，禁止索取密码或凭据。"

type hintDeduper struct {
	mu   sync.Mutex
	seen map[string]struct{}
}

func (h *hintDeduper) markOnce(sessionKey, digest string) bool {
	if digest == "" {
		return false
	}
	key := sessionKey + "|" + digest
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, exists := h.seen[key]; exists {
		return false
	}
	h.seen[key] = struct{}{}
	return true
}

// NewMCPServer 构造统一 MCP 服务端。fixed 非空时用于 stdio 或嵌入式固定授权。
func (d *Dispatcher) NewMCPServer(fixed *FixedAuthorizer) (*mcp.Server, error) {
	return d.newMCPServer(fixed, "", []string{ProtocolVersion}, nil)
}

func (d *Dispatcher) newMCPServer(fixed *FixedAuthorizer, stdioToken string, versions []string, tools []string) (*mcp.Server, error) {
	fullService := tools == nil
	displayLayouts := fullService && d.enableResources
	instructions := serverInstructions
	if fullService {
		instructions += "\n" + datadisplay.Help
	} else {
		instructions = "用 teda_resource_search 查找当前委托获准的固定修订与摘要。用 teda_resource_fetch 或 resources/read 读取对应资源。"
	}
	caps := &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{}}
	if d.enableResources {
		caps.Resources = &mcp.ResourceCapabilities{}
	}
	if displayLayouts {
		datadisplay.Advertise(caps)
	}
	if d.enableSkills && d.enableResources {
		caps.AddExtension(SkillsExtensionID, map[string]any{
			"version": "beta",
			"methods": []string{"skills/list", "skills/get"},
		})
	}
	server := mcp.NewServer(&mcp.Implementation{Name: ServerName, Version: ServerVersion}, &mcp.ServerOptions{
		Instructions:              instructions,
		Logger:                    d.logger,
		SupportedProtocolVersions: versions,
		Capabilities:              caps,
		SetCacheable:              setPrivateMCPCache,
	})

	deduper := &hintDeduper{seen: make(map[string]struct{})}
	server.AddReceivingMiddleware(d.mcpMiddleware(fixed, stdioToken, displayLayouts))

	for _, r := range d.routes {
		if r.tool == nil {
			continue
		}
		if !fullService && (!slices.Contains(tools, r.tool.Name) || r.tool.Name == datadisplay.QueryTool || r.tool.Name == datadisplay.DescribeTool) {
			continue
		}
		r.registerMCP(server, deduper)
	}
	if tools == nil && d.observesAsk() && d.resolveAskRoute != nil {
		for _, r := range d.crossLayerAskRoutes() {
			r.registerMCP(server, deduper)
		}
	}
	for _, hook := range d.suiteHooks {
		h := hook
		if h.Tool == nil || (tools != nil && !slices.Contains(tools, h.Tool.Name)) {
			continue
		}
		if h.register != nil {
			h.register(server)
		} else if h.Handler != nil {
			NewSuiteToolHook(h.Source, h.PackageID, h.Tool, h.Handler).register(server)
		}
	}
	if d.enableResources {
		d.registerResourceDiscovery(server)
	}
	if d.enableSkills && d.enableResources {
		if err := d.registerSkillExtensionMethods(server); err != nil {
			return nil, err
		}
	}
	return server, nil
}

// StdioServer 按受信启动器绑定的固定授权构造纯协议 stdio MCP 服务。
func (d *Dispatcher) StdioServer(fixed *FixedAuthorizer) (*mcp.Server, error) {
	if fixed == nil {
		return nil, NewProblem("AccessDenied", "stdio 模式必须由受信启动器注入固定授权。")
	}
	if _, _, err := fixed.Current(); err != nil {
		return nil, err
	}
	return d.NewMCPServer(fixed)
}

// StdioServerForToken 按受信启动期凭据复用 Dispatcher.Authorizer 构造实时现场校验的 stdio MCP 服务。
func (d *Dispatcher) StdioServerForToken(token string) (*mcp.Server, error) {
	if d.authorizer == nil {
		return nil, NewProblem("DependencyUnavailable", "未配置授权解析器。")
	}
	tok := strings.TrimSpace(token)
	if tok == "" {
		return nil, NewProblem("AccessDenied", "stdio 模式必须绑定启动期凭据。")
	}
	if _, _, err := d.authorizer.ResolveToken(context.Background(), tok); err != nil {
		return nil, err
	}
	return d.newMCPServer(nil, tok, []string{ProtocolVersion}, nil)
}

// TokenVerifier 将不透明 Bearer 凭据映射为 auth.TokenInfo，仅保留凭据摘要，不落明文。
func (d *Dispatcher) TokenVerifier() auth.TokenVerifier {
	return func(ctx context.Context, presented string, _ *http.Request) (*auth.TokenInfo, error) {
		if d.authorizer == nil {
			return nil, auth.ErrInvalidToken
		}
		binding, digest, err := d.authorizer.ResolveToken(ctx, presented)
		if err != nil {
			return nil, auth.ErrInvalidToken
		}
		exp := binding.ExpiresAt
		if exp.IsZero() {
			exp = time.Now().Add(time.Hour)
		}
		return &auth.TokenInfo{
			UserID:     binding.SubjectID,
			Scopes:     []string{scopeMCP},
			Expiration: exp,
			Extra: map[string]any{
				tokenBindingKey: &tokenBindingRecord{digest: digest, binding: binding},
			},
		}, nil
	}
}

// StreamableHandler 返回受 Bearer 保护的 /mcp Streamable HTTP 处理器。
func (d *Dispatcher) StreamableHandler() (http.Handler, error) {
	server, err := d.NewMCPServer(nil)
	if err != nil {
		return nil, err
	}
	return d.streamableHandler(server), nil
}

// NativeProtocolVersion 是受管原生 MCP 客户端使用的协议版本。
const NativeProtocolVersion = "2025-11-25"

// NativeResourceHandler 按宿主登记的工具名单限缩受管原生客户端的能力。
func (d *Dispatcher) NativeResourceHandler(allowedTools ...string) (http.Handler, error) {
	server, err := d.newMCPServer(nil, "", []string{ProtocolVersion, NativeProtocolVersion}, append([]string{}, allowedTools...))
	if err != nil {
		return nil, err
	}
	return d.streamableHandler(server), nil
}

func (d *Dispatcher) streamableHandler(server *mcp.Server) http.Handler {
	raw := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{
		Stateless:                    true,
		JSONResponse:                 true,
		PropagateRequestCancellation: true,
		Logger:                       d.logger,
		MaxRequestBodyBytes:          defaultMaxBodyBytes,
	})
	return auth.RequireBearerToken(d.TokenVerifier(), &auth.RequireBearerTokenOptions{Scopes: []string{scopeMCP}})(raw)
}

func setPrivateMCPCache(_ context.Context, _ mcp.Request, c *mcp.Cacheable) {
	c.TTLMs = 0
	c.CacheScope = "private"
}

func (d *Dispatcher) mcpMiddleware(fixed *FixedAuthorizer, stdioToken string, displayLayouts bool) mcp.Middleware {
	reverifyAuthz := d.authorizer
	if fixed != nil {
		reverifyAuthz = fixed
	}
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			switch method {
			case "initialize", "notifications/initialized", "server/discover", "ping":
				return next(ctx, method, req)
			}
			ra, err := d.resolveMCPAuth(ctx, req, fixed, stdioToken)
			if err != nil {
				return mcpFailure(method, err)
			}
			ctx = context.WithValue(ctx, authContextKey{}, ra)
			if method == "tools/call" {
				if name, rawArgs, ok := callToolInput(req); ok {
					if err := d.preflightHook(name, rawArgs); err != nil {
						return toolProblemResult(err), nil
					}
				}
			}

			var res mcp.Result
			switch method {
			case "resources/list", "resources/read":
				if !d.enableResources {
					return nil, mapMCPError(NewProblem("EvidenceUnavailable", "当前服务未启用 resources 能力。"))
				}
				if method == "resources/list" {
					list, listErr := d.handleMCPListResources(ctx, ra.binding)
					if listErr != nil {
						return nil, mapMCPError(listErr)
					}
					if displayLayouts {
						list.Resources = append(list.Resources, datadisplay.Resources()...)
					}
					setPrivateMCPCache(ctx, req, &list.Cacheable)
					res = list
				} else {
					params, ok := req.GetParams().(*mcp.ReadResourceParams)
					if !ok || params == nil || strings.TrimSpace(params.URI) == "" {
						err = NewProblem("InvalidQuery", "resources/read 缺少 uri。")
					} else {
						var resource *mcp.ReadResourceResult
						if dataDisplayResourceURI(params.URI) {
							if !displayLayouts {
								return nil, mapMCPError(NewProblem("EvidenceUnavailable", "展示布局不可用。"))
							}
							var found bool
							resource, found = datadisplay.Layout(params.URI)
							if !found {
								return nil, mcp.ResourceNotFoundError(params.URI)
							}
						} else {
							resource, err = d.handleMCPReadResource(ctx, ra.binding, params.URI)
						}
						if err == nil {
							setPrivateMCPCache(ctx, req, &resource.Cacheable)
							res = resource
						}
					}
				}
				if err != nil {
					return nil, mapMCPError(err)
				}
			default:
				res, err = next(ctx, method, req)
				if err != nil {
					return nil, err
				}
			}

			// tools/call 业务失败已是 isError 结果，无需再复核；其余成功结果统一现场复核。
			if method == "tools/call" {
				if ctr, ok := res.(*mcp.CallToolResult); ok && ctr != nil && ctr.IsError {
					return res, nil
				}
			}
			if reverifyAuthz != nil {
				if _, revErr := reverifyAuthz.Reverify(ctx, ra.digest, ra.binding); revErr != nil {
					return mcpFailure(method, revErr)
				}
			}
			if method == "tools/list" {
				if listRes, ok := res.(*mcp.ListToolsResult); ok && listRes != nil {
					listRes.Tools = d.filterVisibleTools(ra.binding, listRes.Tools)
				}
			}
			return res, nil
		}
	}
}

// callToolInput 取出 tools/call 的工具名与原始参数，供仅本验证 hook 的固定错误预检使用。
func callToolInput(req mcp.Request) (string, json.RawMessage, bool) {
	if req == nil {
		return "", nil, false
	}
	switch p := req.GetParams().(type) {
	case *mcp.CallToolParamsRaw:
		if p == nil {
			return "", nil, false
		}
		return p.Name, p.Arguments, true
	case *mcp.CallToolParams:
		if p == nil {
			return "", nil, false
		}
		raw, err := json.Marshal(p.Arguments)
		if err != nil {
			return "", nil, false
		}
		return p.Name, raw, true
	default:
		return "", nil, false
	}
}

func (d *Dispatcher) preflightHook(name string, rawArgs json.RawMessage) error {
	for _, h := range d.suiteHooks {
		if h.Tool != nil && h.Tool.Name == name && h.Preflight != nil {
			return h.Preflight(rawArgs)
		}
	}
	return nil
}

func mcpFailure(method string, err error) (mcp.Result, error) {
	if method == "tools/call" {
		return toolProblemResult(err), nil
	}
	return nil, mapMCPError(err)
}

func (d *Dispatcher) resolveMCPAuth(ctx context.Context, req mcp.Request, fixed *FixedAuthorizer, stdioToken string) (resolvedAuth, error) {
	if fixed != nil {
		b, digest, err := fixed.Current()
		return resolvedAuth{binding: b, digest: digest}, err
	}
	if d.authorizer == nil {
		return resolvedAuth{}, NewProblem("DependencyUnavailable", "未配置授权解析器。")
	}
	if stdioToken != "" {
		b, digest, err := d.authorizer.ResolveToken(ctx, stdioToken)
		return resolvedAuth{binding: b, digest: digest}, err
	}
	ti := auth.TokenInfoFromContext(ctx)
	if req != nil && req.GetExtra() != nil && req.GetExtra().TokenInfo != nil {
		ti = req.GetExtra().TokenInfo
	}
	if ti == nil {
		return resolvedAuth{}, deniedStatus(http.StatusUnauthorized, "未认证", "缺少受信身份凭据。")
	}
	rec, ok := ti.Extra[tokenBindingKey].(*tokenBindingRecord)
	if !ok || rec == nil {
		return resolvedAuth{}, deniedStatus(http.StatusUnauthorized, "未认证", "受信凭据绑定缺失。")
	}
	fresh, err := d.authorizer.Reverify(ctx, rec.digest, rec.binding)
	return resolvedAuth{binding: fresh, digest: rec.digest}, err
}

func authFromContext(ctx context.Context) (resolvedAuth, bool) {
	ra, ok := ctx.Value(authContextKey{}).(resolvedAuth)
	return ra, ok
}

func (d *Dispatcher) filterVisibleTools(binding Binding, tools []*mcp.Tool) []*mcp.Tool {
	out := make([]*mcp.Tool, 0, len(tools))
	hasRead, hasWrite := d.projectFileToolScope(binding)
	for _, t := range tools {
		switch t.Name {
		case ToolProjectFileInspect, ToolProjectFileRead:
			if !hasRead {
				continue
			}
		case ToolProjectFileCopy, ToolProjectFileReceipt:
			if !hasWrite {
				continue
			}
		}
		if !binding.IsAdmin() && (strings.HasPrefix(t.Name, "teda_admin_") || strings.HasPrefix(t.Name, "teda_suite_admin_")) {
			continue
		}
		if idx := slices.IndexFunc(d.suiteHooks, func(h SuiteToolHook) bool {
			return h.Tool != nil && h.Tool.Name == t.Name
		}); idx >= 0 && !suiteHookAllowed(binding, d.suiteHooks[idx]) {
			continue
		}
		out = append(out, t)
	}
	return out
}

func suiteHookAllowed(binding Binding, h SuiteToolHook) bool {
	if h.Qualifier != nil {
		return h.Qualifier(binding)
	}
	if h.PackageID != "" {
		return binding.AllowsPackage(h.Source, h.PackageID)
	}
	return h.Source == "" || binding.AllowsSource(h.Source)
}

func (d *Dispatcher) buildSearchToolResult(req *mcp.CallToolRequest, binding Binding, out SearchOutput, deduper *hintDeduper) *mcp.CallToolResult {
	rawJSON, err := json.Marshal(out)
	if err != nil {
		return nil
	}
	contents := []mcp.Content{&mcp.TextContent{Text: string(rawJSON)}}
	if !d.enableResources {
		return &mcp.CallToolResult{Content: contents}
	}
	for i, item := range out.Items {
		if i >= 5 {
			break
		}
		contents = append(contents,
			&mcp.ResourceLink{
				URI:         item.ResourceURI,
				Name:        item.Ref.PackageID,
				Title:       item.Title,
				Description: fmt.Sprintf("固定修订 %d（清单摘要 %s）", item.Ref.Revision, shortDigest(item.Ref.SHA256)),
				MIMEType:    "text/markdown",
			},
			&mcp.ResourceLink{
				URI:         item.SkillURI,
				Name:        item.Ref.PackageID + "-skill",
				Title:       item.Title + "（只读 Skill）",
				Description: "按固定修订读取该资源包的只读指引",
				MIMEType:    "text/markdown",
			},
		)
	}
	if out.Hint != "" && len(out.Hint) <= d.maxInlineHintBytes {
		sessionKey := binding.SubjectID + "|" + binding.GoalID
		if req != nil && req.Session != nil && req.Session.ID() != "" {
			sessionKey = req.Session.ID()
		}
		if hintDigest := sha256Hex([]byte(out.Hint)); deduper.markOnce(sessionKey, hintDigest) {
			contents = append(contents, &mcp.EmbeddedResource{
				Resource: &mcp.ResourceContents{
					URI:      "resource://teda/system/guide/1/usage.md",
					MIMEType: "text/markdown",
					Text:     out.Hint,
					Meta:     mcp.Meta{"sha256": hintDigest},
				},
			})
		}
	}
	return &mcp.CallToolResult{Content: contents}
}

func (d *Dispatcher) registerResourceDiscovery(server *mcp.Server) {
	readHandler := func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		ra, ok := authFromContext(ctx)
		if !ok {
			return nil, mapMCPError(NewProblem("AccessDenied", "缺少受信身份。"))
		}
		return d.handleMCPReadResource(ctx, ra.binding, req.Params.URI)
	}
	for _, tpl := range []struct{ name, title, desc, uri string }{
		{"teda-package-doc", "TEDA 固定修订资源主文", "按固定 source、package_id 与 revision 读取获准资源包主文（HTML 仅返回静态文本）。", "resource://teda/{source}/{package_id}/{revision}"},
		{"teda-package-section", "TEDA 固定修订资源章节", "按固定修订与 section_id 精读单个章节。", "resource://teda/{source}/{package_id}/{revision}/section/{section_id}"},
		{"teda-package-file", "TEDA 固定修订资源文件或附件", "按固定修订与包内相对路径读取同版分篇或静态附件。", "resource://teda/{source}/{package_id}/{revision}/file/{rel_path}"},
		{"teda-skill-doc", "TEDA 固定修订只读 Skill 说明", "按固定修订读取资源包映射的只读 Skill 视图。", "skill://teda/{source}/{revision}/{package_id}/SKILL.md"},
	} {
		server.AddResourceTemplate(&mcp.ResourceTemplate{
			Name:        tpl.name,
			Title:       tpl.title,
			Description: tpl.desc,
			URITemplate: tpl.uri,
		}, readHandler)
	}
}

func addAuthedCustomMethod[T any, P interface {
	*T
	mcp.Params
}, R mcp.Result](server *mcp.Server, method string,
	fn func(ctx context.Context, b Binding, params P) (R, error)) error {
	return mcp.AddReceivingCustomMethod(server, method, func(ctx context.Context, _ *mcp.ServerSession, params P) (R, error) {
		var zero R
		ra, ok := authFromContext(ctx)
		if !ok {
			return zero, mapMCPError(NewProblem("AccessDenied", "缺少受信身份。"))
		}
		out, err := fn(ctx, ra.binding, params)
		if err != nil {
			return zero, mapMCPError(err)
		}
		return out, nil
	})
}

func (d *Dispatcher) registerSkillExtensionMethods(server *mcp.Server) error {
	if err := addAuthedCustomMethod(server, "skills/list",
		func(ctx context.Context, b Binding, params *SkillsListParams) (*SkillsListResult, error) {
			var in SkillListInput
			if params != nil {
				in.Source = params.Source
				in.PackageID = params.PackageID
			}
			out, err := d.ListSkills(ctx, b, in)
			if err != nil {
				return nil, err
			}
			return &SkillsListResult{SkillListOutput: *out}, nil
		}); err != nil {
		return err
	}
	return addAuthedCustomMethod(server, "skills/get",
		func(ctx context.Context, b Binding, params *SkillsGetParams) (*SkillsGetResult, error) {
			if params == nil {
				return nil, NewProblem("InvalidQuery", "skills/get 缺少参数。")
			}
			detail, err := d.GetSkill(ctx, b, SkillGetInput{
				Name:           params.Name,
				URI:            params.URI,
				ExpectedDigest: params.ExpectedDigest,
				IncludeContent: params.IncludeContent,
				MaxBytes:       params.MaxBytes,
			})
			if err != nil {
				return nil, err
			}
			return &SkillsGetResult{SkillDetail: *detail}, nil
		})
}

func (d *Dispatcher) handleMCPListResources(ctx context.Context, binding Binding) (*mcp.ListResourcesResult, error) {
	usage, _ := d.Guide(GuideInput{Topic: "usage"})
	errGuide, _ := d.Guide(GuideInput{Topic: "errors"})
	resources := []*mcp.Resource{
		guideResource(usage, "teda-guide-usage", "TEDA 使用指南", "通用资源检索与安全精读指南（不含私有路径或凭据）"),
		guideResource(errGuide, "teda-guide-errors", "TEDA 错误处置说明", "统一错误码及客户端处置说明"),
		skillResource(buildSystemSkill(), "", "", false),
	}
	searched, err := d.Search(ctx, binding, SearchInput{})
	if err != nil {
		return nil, err
	}
	for _, item := range searched.Items {
		resources = append(resources,
			&mcp.Resource{
				URI:         item.ResourceURI,
				Name:        item.Ref.PackageID,
				Title:       item.Title,
				Description: item.Summary,
				MIMEType:    "text/markdown",
				Meta: mcp.Meta{
					"source":          item.Ref.Source,
					"package_id":      item.Ref.PackageID,
					"revision":        item.Ref.Revision,
					"manifest_digest": item.Ref.SHA256,
				},
			},
			skillResource(buildPackageSkill(item.SearchItem), "-skill", " (SKILL.md)", true),
		)
		for _, a := range item.Assets {
			resources = append(resources, &mcp.Resource{
				URI:         ResourceURI(item.Ref.Source, item.Ref.PackageID, item.Ref.Revision, "", a.RelPath),
				Name:        item.Ref.PackageID + ":" + a.RelPath,
				Title:       a.RelPath,
				Description: fmt.Sprintf("同版静态附件（%s）", a.Kind),
				MIMEType:    detectSimpleContentType(a.RelPath),
				Size:        a.ByteSize,
				Meta:        mcp.Meta{"sha256": a.SHA256, "revision": item.Ref.Revision},
			})
		}
	}
	return &mcp.ListResourcesResult{Resources: resources}, nil
}

func guideResource(g *GuideOutput, name, title, description string) *mcp.Resource {
	return &mcp.Resource{
		URI:         g.URI,
		Name:        name,
		Title:       title,
		Description: description,
		MIMEType:    g.ContentType,
		Size:        int64(len(g.Content)),
		Meta:        mcp.Meta{"sha256": g.SHA256},
	}
}

func skillResource(sk SkillDetail, nameSuffix, titleSuffix string, includeSourceMeta bool) *mcp.Resource {
	meta := mcp.Meta{"sha256": sk.Digest, "read_only": true}
	if includeSourceMeta {
		meta["source_digest"] = sk.SourceDigest
		meta["revision"] = sk.Revision
	}
	return &mcp.Resource{
		URI:         sk.URI,
		Name:        sk.Name + nameSuffix,
		Title:       sk.Title + titleSuffix,
		Description: sk.Description,
		MIMEType:    sk.ContentType,
		Size:        sk.ByteSize,
		Meta:        meta,
	}
}

func (d *Dispatcher) handleMCPReadResource(ctx context.Context, binding Binding, uri string) (*mcp.ReadResourceResult, error) {
	ct, text, blob, digest, err := d.ReadURI(ctx, binding, uri)
	if err != nil {
		return nil, err
	}
	return &mcp.ReadResourceResult{
		Contents: []*mcp.ResourceContents{
			{
				URI:      uri,
				MIMEType: ct,
				Text:     text,
				Blob:     blob,
				Meta:     mcp.Meta{"sha256": digest},
			},
		},
	}, nil
}

func toolProblemResult(err error) *mcp.CallToolResult {
	_, body := MarshalProblem(err)
	res := &mcp.CallToolResult{}
	res.SetError(errors.New(string(body)))
	return res
}

func mapMCPError(err error) error {
	_, body := MarshalProblem(err)
	return errors.New(string(body))
}

func shortDigest(d string) string {
	if len(d) <= 12 {
		return d
	}
	return d[:12]
}
