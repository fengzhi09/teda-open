package execution

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"

	"github.com/caelis-labs/acp-go-sdk"
)

var ErrCapabilityUnavailable = errors.New("execution: capability unavailable")

// sessionInfo 是 session/new 响应中本包使用的部分。配置选项保持 SDK 类型，选择模型时只认
// provider 实际公开的值。
type sessionInfo struct {
	ID            string
	ConfigOptions []acp.SessionConfigOption
}

// newSession 创建会话。onRoot 在响应解码之后、后续通知分发之前执行，用于发布根会话 ID。
// mcpServers 经防御性过滤与深拷贝后写入 NewSessionRequest；为空或全部非法时保持非 nil 空切片。
func (c *acpConn) newSession(ctx context.Context, cwd string, onRoot func(string), mcpServers []acp.McpServer) (sessionInfo, error) {
	servers := sanitizeSessionMCPServers(mcpServers)
	resp, err := c.peer.NewSessionWithResponseHook(ctx, acp.NewSessionRequest{Cwd: cwd, McpServers: servers},
		func(_ context.Context, r acp.NewSessionResponse) error {
			onRoot(string(r.SessionId))
			return nil
		})
	if err != nil {
		return sessionInfo{}, wrapRPC("session/new", err)
	}
	if resp.SessionId == "" || len(resp.SessionId) > 128 {
		return sessionInfo{}, fmt.Errorf("%w: session/new returned no usable sessionId", ErrProtocol)
	}
	return sessionInfo{ID: string(resp.SessionId), ConfigOptions: resp.ConfigOptions}, nil
}

// sanitizeSessionMCPServers 过滤空名称、空命令/空端点、变体不唯一或无法通过 SDK 序列化往返的条目，
// 按名称去重（保留首个），并对所有切片、环境变量、请求头和 _meta 做深拷贝，保证返回非 nil 切片。
func sanitizeSessionMCPServers(in []acp.McpServer) []acp.McpServer {
	out := make([]acp.McpServer, 0, len(in))
	seen := make(map[string]bool, len(in))
	for _, srv := range in {
		name := ""
		switch {
		case srv.Stdio != nil && srv.Http == nil && srv.Sse == nil:
			cmd := strings.TrimSpace(srv.Stdio.Command)
			name = strings.TrimSpace(srv.Stdio.Name)
			if !validSessionMCPServerName(name) || !validSessionMCPCommand(cmd) || !validSessionMCPArgs(srv.Stdio.Args) || !validSessionMCPEnv(srv.Stdio.Env) {
				continue
			}
			if seen[name] {
				continue
			}
			srv = acp.McpServer{Stdio: &acp.McpServerStdio{
				Name: name, Command: cmd,
				Args: append([]string{}, srv.Stdio.Args...),
				Env:  cloneSessionMCPEnv(srv.Stdio.Env),
				Meta: cloneSessionMCPMeta(srv.Stdio.Meta),
			}}
		case srv.Http != nil && srv.Stdio == nil && srv.Sse == nil:
			rawURL := strings.TrimSpace(srv.Http.Url)
			name = strings.TrimSpace(srv.Http.Name)
			if !validSessionMCPServerName(name) || !validSessionMCPURL(rawURL) || !validSessionMCPHeaders(srv.Http.Headers) {
				continue
			}
			if seen[name] {
				continue
			}
			srv = acp.McpServer{Http: &acp.McpServerHttpInline{
				Name: name, Type: "http", Url: rawURL,
				Headers: cloneSessionMCPHeaders(srv.Http.Headers),
				Meta:    cloneSessionMCPMeta(srv.Http.Meta),
			}}
		case srv.Sse != nil && srv.Stdio == nil && srv.Http == nil:
			rawURL := strings.TrimSpace(srv.Sse.Url)
			name = strings.TrimSpace(srv.Sse.Name)
			if !validSessionMCPServerName(name) || !validSessionMCPURL(rawURL) || !validSessionMCPHeaders(srv.Sse.Headers) {
				continue
			}
			if seen[name] {
				continue
			}
			srv = acp.McpServer{Sse: &acp.McpServerSseInline{
				Name: name, Type: "sse", Url: rawURL,
				Headers: cloneSessionMCPHeaders(srv.Sse.Headers),
				Meta:    cloneSessionMCPMeta(srv.Sse.Meta),
			}}
		default:
			continue
		}
		if err := srv.Validate(); err != nil {
			continue
		}
		seen[name] = true
		out = append(out, srv)
	}
	return out
}

func validSessionMCPServerName(name string) bool {
	return name != "" && len(name) <= 128 && !strings.ContainsAny(name, "\x00\r\n")
}

func validSessionMCPCommand(cmd string) bool {
	return cmd != "" && !strings.ContainsAny(cmd, "\x00\r\n")
}

func validSessionMCPURL(raw string) bool {
	if raw == "" || strings.ContainsAny(raw, "\x00\r\n") {
		return false
	}
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" && u.User == nil
}

func validSessionMCPArgs(args []string) bool {
	for _, a := range args {
		if strings.ContainsRune(a, '\x00') {
			return false
		}
	}
	return true
}

func validSessionMCPEnv(env []acp.EnvVariable) bool {
	for _, e := range env {
		if e.Name == "" || strings.ContainsAny(e.Name, "=\x00\r\n") || strings.ContainsAny(e.Value, "\x00\r\n") {
			return false
		}
	}
	return true
}

func validSessionMCPHeaders(headers []acp.HttpHeader) bool {
	for _, h := range headers {
		if h.Name == "" || strings.ContainsAny(h.Name, ":\x00\r\n") || strings.ContainsAny(h.Value, "\x00\r\n") {
			return false
		}
	}
	return true
}

func cloneSessionMCPMeta(in map[string]json.RawMessage) map[string]json.RawMessage {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]json.RawMessage, len(in))
	for k, v := range in {
		out[k] = bytes.Clone(v)
	}
	return out
}

func cloneSessionMCPEnv(in []acp.EnvVariable) []acp.EnvVariable {
	out := make([]acp.EnvVariable, 0, len(in))
	for _, e := range in {
		out = append(out, acp.EnvVariable{Name: e.Name, Value: e.Value, Meta: cloneSessionMCPMeta(e.Meta)})
	}
	return out
}

func cloneSessionMCPHeaders(in []acp.HttpHeader) []acp.HttpHeader {
	out := make([]acp.HttpHeader, 0, len(in))
	for _, h := range in {
		out = append(out, acp.HttpHeader{Name: h.Name, Value: h.Value, Meta: cloneSessionMCPMeta(h.Meta)})
	}
	return out
}

// workspaceMCPResolvers 按工作区保存受信宿主（backend.Service）注册的动态 MCP 解析回调。
// taskruntime 仅持有 runmodel.Executor 接口，backend 在严格不改动 l2config/taskruntime 的前提下，
// 通过该窄桥把本工作区的实时授权解析器接入由 l2config 创建的 Docker Executor。
// 键仅为 workspaceID，值仅为进程内回调；Service.Close 必须注销，未注册时默认空切片。
var workspaceMCPResolvers = struct {
	sync.Mutex
	nextID uint64
	byWS   map[string][]workspaceMCPResolverEntry
}{byWS: map[string][]workspaceMCPResolverEntry{}}

type workspaceMCPResolverEntry struct {
	id uint64
	fn func(ctx context.Context, workspaceID, goalID string) []acp.McpServer
}

// RegisterWorkspaceMCPServerResolver 为固定工作区登记动态 MCP 解析回调，返回幂等注销函数。
func RegisterWorkspaceMCPServerResolver(workspaceID string, fn func(ctx context.Context, workspaceID, goalID string) []acp.McpServer) func() {
	workspaceID = strings.TrimSpace(workspaceID)
	if workspaceID == "" || fn == nil {
		return func() {}
	}
	workspaceMCPResolvers.Lock()
	workspaceMCPResolvers.nextID++
	id := workspaceMCPResolvers.nextID
	workspaceMCPResolvers.byWS[workspaceID] = append(workspaceMCPResolvers.byWS[workspaceID], workspaceMCPResolverEntry{id: id, fn: fn})
	workspaceMCPResolvers.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			workspaceMCPResolvers.Lock()
			defer workspaceMCPResolvers.Unlock()
			list := workspaceMCPResolvers.byWS[workspaceID]
			out := make([]workspaceMCPResolverEntry, 0, len(list))
			for _, entry := range list {
				if entry.id != id {
					out = append(out, entry)
				}
			}
			if len(out) == 0 {
				delete(workspaceMCPResolvers.byWS, workspaceID)
			} else {
				workspaceMCPResolvers.byWS[workspaceID] = out
			}
		})
	}
}

func lookupWorkspaceMCPServerResolver(workspaceID string) func(context.Context, string, string) []acp.McpServer {
	workspaceID = strings.TrimSpace(workspaceID)
	if workspaceID == "" {
		return nil
	}
	workspaceMCPResolvers.Lock()
	defer workspaceMCPResolvers.Unlock()
	list := workspaceMCPResolvers.byWS[workspaceID]
	if len(list) == 0 {
		return nil
	}
	return list[len(list)-1].fn
}

// ResolveWorkspaceMCPServers 调用当前为该工作区登记的实时解析回调并做统一过滤深拷贝；
// 未登记时返回非 nil 空切片。Executor 的默认回退路径与宿主接线核验共用此入口。
func ResolveWorkspaceMCPServers(ctx context.Context, workspaceID, goalID string) []acp.McpServer {
	fn := lookupWorkspaceMCPServerResolver(workspaceID)
	if fn == nil {
		return []acp.McpServer{}
	}
	return sanitizeSessionMCPServers(fn(ctx, strings.TrimSpace(workspaceID), strings.TrimSpace(goalID)))
}

func (c *acpConn) setConfigOption(ctx context.Context, sessionID, configID, value string) error {
	_, err := c.peer.SetSessionConfigOption(ctx, acp.SetSessionConfigOptionRequest{
		ValueId: &acp.SetSessionConfigOptionValueId{SessionId: acp.SessionId(sessionID), ConfigId: acp.SessionConfigId(configID), Value: acp.SessionConfigValueId(value)},
	})
	if err != nil {
		return wrapRPC(fmt.Sprintf("session/set_config_option %s=%q", configID, value), err)
	}
	return nil
}

// selectModel 只在 provider 的 model 配置选项公开了该值时才选择它；空模型沿用 profile 默认，
// 不猜 configId，也不用别的模型替代。
func selectModel(ctx context.Context, c *acpConn, s sessionInfo, model string) (string, error) {
	if model == "" {
		return "profile-default", nil
	}
	var modelOption *acp.SessionConfigOptionSelect
	for i := range s.ConfigOptions {
		if s.ConfigOptions[i].Select != nil && s.ConfigOptions[i].Select.Id == "model" {
			modelOption = s.ConfigOptions[i].Select
		}
	}
	if modelOption == nil {
		return "", fmt.Errorf("%w: agent advertises no model config option; refusing to run an unselected model", ErrCapabilityUnavailable)
	}
	advertised := false
	for _, value := range selectOptionValues(modelOption.Options) {
		if value == model {
			advertised = true
		}
	}
	if !advertised {
		return "", fmt.Errorf("%w: model %q is not advertised by the agent; refusing to substitute another model", ErrCapabilityUnavailable, model)
	}
	if err := c.setConfigOption(ctx, s.ID, "model", model); err != nil {
		return "", err
	}
	return model, nil
}

func selectOptionValues(options acp.SessionConfigSelectOptions) []string {
	var values []string
	if options.Ungrouped != nil {
		for _, o := range *options.Ungrouped {
			values = append(values, string(o.Value))
		}
	}
	if options.Grouped != nil {
		for _, g := range *options.Grouped {
			for _, o := range g.Options {
				values = append(values, string(o.Value))
			}
		}
	}
	return values
}
