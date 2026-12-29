package resourceapi

import (
	"bytes"
	"context"
	"encoding/json"
	"io"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"teda/internal/resource"
)

// boundRoute 是完成类型绑定后的路由：HTTP 与 MCP 两种传输共用同一份入参类型、严格解码与业务调用。
type boundRoute struct {
	funcName    string
	tool        *mcp.Tool
	invoke      func(ctx context.Context, b Binding, rawArgs json.RawMessage) (any, error)
	registerMCP func(server *mcp.Server, deduper *hintDeduper)
	definition  func() (*mcp.Tool, error)
	catalog     catalogGroup
}

type toolPresenter[Out any] func(d *Dispatcher, req *mcp.CallToolRequest, b Binding, out Out, deduper *hintDeduper) *mcp.CallToolResult

// addAuthedTool 用统一的鉴权上下文提取与 Problem 错误包装注册强类型 MCP 工具。
func addAuthedTool[In, Out any](server *mcp.Server, tool *mcp.Tool,
	run func(ctx context.Context, req *mcp.CallToolRequest, b Binding, in In) (*mcp.CallToolResult, Out, error)) {
	mcp.AddTool[In, Out](server, tool, func(ctx context.Context, req *mcp.CallToolRequest, in In) (*mcp.CallToolResult, Out, error) {
		var zero Out
		ra, ok := authFromContext(ctx)
		if !ok {
			return toolProblemResult(NewProblem("AccessDenied", "缺少受信身份。")), zero, nil
		}
		res, out, err := run(ctx, req, ra.binding, in)
		if err != nil {
			return toolProblemResult(err), zero, nil
		}
		return res, out, nil
	})
}

// NewSuiteToolHook 构造强类型入参的套件扩展工具钩子，由 MCP SDK 按结构体自动生成并校验严格 JSON Schema。
func NewSuiteToolHook[In any](source, packageID string, tool *mcp.Tool,
	handler func(ctx context.Context, binding Binding, in In) (any, error)) SuiteToolHook {
	hook := SuiteToolHook{
		Source:      source,
		PackageID:   packageID,
		Tool:        tool,
		RequireRead: true,
		definition:  func() (*mcp.Tool, error) { return typedToolDefinition[In, any](tool) },
	}
	hook.register = func(server *mcp.Server) {
		addAuthedTool[In, any](server, tool, func(ctx context.Context, _ *mcp.CallToolRequest, b Binding, in In) (*mcp.CallToolResult, any, error) {
			if !suiteHookAllowed(b, hook) {
				return nil, nil, NewProblem("AccessDenied", "当前目标未授权该套件工具来源或资源包。")
			}
			out, err := handler(ctx, b, in)
			return nil, out, err
		})
	}
	return hook
}

// SingleStringFieldPreflight 只接受恰好含一个指定字符串字段的 JSON 对象；
// 额外字段、缺失字段、类型不符或畸形输入一律返回同一固定错误，不反射任何入参内容。
func SingleStringFieldPreflight(field string) func(rawArgs json.RawMessage) error {
	return func(rawArgs json.RawMessage) error {
		bad := NewProblem("InvalidQuery", "入参只接受已登记的请求引用字段。")
		dec := json.NewDecoder(bytes.NewReader(rawArgs))
		var obj map[string]json.RawMessage
		if err := dec.Decode(&obj); err != nil || obj == nil {
			return bad
		}
		if err := dec.Decode(&struct{}{}); err != io.EOF {
			return bad
		}
		if len(obj) != 1 {
			return bad
		}
		v, ok := obj[field]
		if !ok {
			return bad
		}
		var s string
		if err := json.Unmarshal(v, &s); err != nil {
			return bad
		}
		return nil
	}
}

// NewQualifiedToolHook 构造按实时资格谓词放行的强类型工具钩子；发现与直呼共用 qualifier。
func NewQualifiedToolHook[In any](tool *mcp.Tool,
	qualifier func(binding Binding) bool,
	handler func(ctx context.Context, binding Binding, in In) (any, error)) SuiteToolHook {
	hook := SuiteToolHook{
		Tool:        tool,
		Qualifier:   qualifier,
		RequireRead: true,
		definition:  func() (*mcp.Tool, error) { return typedToolDefinition[In, any](tool) },
	}
	hook.register = func(server *mcp.Server) {
		addAuthedTool[In, any](server, tool, func(ctx context.Context, _ *mcp.CallToolRequest, b Binding, in In) (*mcp.CallToolResult, any, error) {
			if qualifier == nil || !qualifier(b) {
				return nil, nil, NewProblem("AccessDenied", "当前目标未获准发起本人验证。")
			}
			out, err := handler(ctx, b, in)
			return nil, out, err
		})
	}
	return hook
}

// bind 绑定单一能力的 HTTP 调用函数与 MCP 工具注册，避免两套传输重复解码与分派。
func bind[In, Out any](d *Dispatcher, funcName string, tool *mcp.Tool,
	call func(context.Context, Binding, In) (Out, error), present toolPresenter[Out]) boundRoute {
	r := boundRoute{
		funcName: funcName,
		invoke: func(ctx context.Context, b Binding, rawArgs json.RawMessage) (any, error) {
			var in In
			if err := StrictDecodeJSON(rawArgs, &in); err != nil {
				return nil, NewProblem("InvalidQuery", "func_args 与 "+funcName+" 入参不符。")
			}
			return call(ctx, b, in)
		},
	}
	if tool != nil {
		attachMCP(&r, tool, func(ctx context.Context, req *mcp.CallToolRequest, b Binding, in In, deduper *hintDeduper) (*mcp.CallToolResult, Out, error) {
			out, err := call(ctx, b, in)
			if err != nil {
				var zero Out
				return nil, zero, err
			}
			if present != nil {
				return present(d, req, b, out, deduper), out, nil
			}
			return nil, out, nil
		})
	}
	return r
}

func attachMCP[In, Out any](r *boundRoute, tool *mcp.Tool,
	run func(context.Context, *mcp.CallToolRequest, Binding, In, *hintDeduper) (*mcp.CallToolResult, Out, error)) {
	r.tool = tool
	r.definition = func() (*mcp.Tool, error) { return typedToolDefinition[In, Out](tool) }
	r.registerMCP = func(server *mcp.Server, deduper *hintDeduper) {
		addAuthedTool(server, tool, func(ctx context.Context, req *mcp.CallToolRequest, b Binding, in In) (*mcp.CallToolResult, Out, error) {
			return run(ctx, req, b, in, deduper)
		})
	}
}

// bindAdmin 绑定管理方法：MCP 出参保持不带 outputSchema 的 any，由 SDK 自动输出 JSON 文本。
func bindAdmin[In, Out any](d *Dispatcher, funcName string, tool *mcp.Tool,
	call func(context.Context, Binding, In) (Out, error)) boundRoute {
	return bind(d, funcName, tool,
		func(ctx context.Context, b Binding, in In) (any, error) { return call(ctx, b, in) },
		nil,
	)
}

func newTool(name, description string) *mcp.Tool {
	return &mcp.Tool{Name: name, Description: description}
}

func readOnlyTool(name, description string) *mcp.Tool {
	openWorld := false
	return &mcp.Tool{Name: name, Description: description, Annotations: &mcp.ToolAnnotations{
		ReadOnlyHint: true, OpenWorldHint: &openWorld,
	}}
}

// buildRoutes 是 HTTP func_name 与 MCP 工具的唯一登记表。
func (d *Dispatcher) buildRoutes() []boundRoute {
	fsTool := func(name, description string) *mcp.Tool {
		if d.readOnlyDir == "" {
			return nil
		}
		return newTool(name, description)
	}
	guide := func(_ context.Context, _ Binding, in GuideInput) (*GuideOutput, error) { return d.Guide(in) }
	rebuildIndex := func(ctx context.Context, b Binding, _ AdminRebuildIndexInput) (*resource.Receipt, error) {
		return d.AdminRebuildIndex(ctx, b)
	}
	searchResult := func(d *Dispatcher, req *mcp.CallToolRequest, b Binding, out *SearchOutput, deduper *hintDeduper) *mcp.CallToolResult {
		return d.buildSearchToolResult(req, b, *out, deduper)
	}
	return append([]boundRoute{
		bind(d, FuncSearch, readOnlyTool(ToolSearch, "按工作区/店铺/目标与标签搜索获准资源目录，返回固定修订、章节与附件实际 SHA-256（不含正文）。"), d.Search, searchResult).inCatalog(catalogResources),
		bind(d, FuncFetch, readOnlyTool(ToolFetch, "按固定 source、package_id、revision 精读正文、单个章节、HTML 静态文本或同版附件；读章节/附件时 expected_digest 须使用该项自身 sha256。"), d.Fetch, nil).inCatalog(catalogResources),
		bind(d, FuncSkillList, readOnlyTool(ToolSkillList, "列举当前目标与权限下可用的只读 Skill 入口（仅工具客户端可用作 skills/list 的同源降级入口）。"), d.ListSkills, nil).inCatalog(catalogResources),
		bind(d, FuncSkillGet, readOnlyTool(ToolSkillGet, "读取指定只读 Skill 的元数据、参考链接与可选正文（支持固定修订 skill:// URI 与摘要校验，仅工具客户端的降级入口）。"), d.GetSkill, nil).inCatalog(catalogResources),
		bind(d, FuncGuide, readOnlyTool(ToolGuide, "读取 teda-mcp 通用使用指南或错误码说明（只读，不含任何私有目录、店铺数据或凭据）。"), guide, nil).inCatalog(catalogResources),
		d.askUserRoute(),
		bind(d, FuncFSList, fsTool(ToolFSList, "列举启动器显式开放的限定只读目录内的文件与子目录（不包含宿主绝对路径或凭据文件）。"), d.FSList, nil),
		bind(d, FuncFSRead, fsTool(ToolFSRead, "按相对路径和字节预算读取限定只读目录内的单个文件。"), d.FSRead, nil),
		bind(d, FuncSuiteList, newTool(ToolSuiteList, "列举当前范围获准的套件发布版。"), d.ListSuites, nil).inCatalog(catalogSuites),
		bind(d, FuncSuiteInspect, newTool(ToolSuiteInspect, "核对并读取指定发布方、套件修订和业务入口的清单。"), d.InspectSuite, nil).inCatalog(catalogSuites),
		bind(d, FuncSuiteResolve, newTool(ToolSuiteResolve, "按当前业务绑定解析套件和获准的固定依赖。"), d.ResolveSuite, nil).inCatalog(catalogSuites),
		bind(d, FuncSuiteFetch, newTool(ToolSuiteFetch, "按已获准的业务入口选择固定依赖并读取。"), d.FetchSuiteDependency, nil).inCatalog(catalogSuites),
		bindAdmin(d, FuncSuitePreflight, newTool(ToolSuitePreflight, "[仅受信管理端] 预检当前范围的套件权益和精确依赖。"), d.PreflightSuite),
		bindAdmin(d, FuncSuiteInstall, newTool(ToolSuiteInstall, "[仅受信管理端] 在当前业务范围安装指定套件和配置修订。"), d.InstallSuite),
		bindAdmin(d, FuncSuiteBinding, newTool(ToolSuiteBinding, "[仅受信管理端] 查询当前范围的正式、试行和绑定修订。"), d.SuiteBinding),
		bindAdmin(d, FuncSuitePreflightBind, newTool(ToolSuitePreflightBind, "[仅受信管理端] 预检套件绑定及其确认范围。"), d.PreflightSuiteBind),
		bindAdmin(d, FuncSuiteBind, newTool(ToolSuiteBind, "[仅受信管理端] 按预期修订提交试行、正式切换或回滚。"), d.BindSuite),
		bindAdmin(d, FuncSuiteRevoke, newTool(ToolSuiteRevoke, "[仅受信管理端] 撤销当前范围内的安装实例。"), d.RevokeSuiteInstallation),
		bindAdmin(d, FuncSuiteReceipt, newTool(ToolSuiteReceipt, "[仅受信管理端] 回读当前范围的绑定变更收据。"), d.SuiteReceipt),
		bindAdmin(d, FuncAdminPreflight, newTool(ToolAdminPreflight, "[仅受信管理端] 按已登记的导入来源别名执行只读预检，不接受任意宿主路径。"), d.AdminPreflight),
		bindAdmin(d, FuncAdminImport, newTool(ToolAdminImport, "[仅受信管理端] 按已登记的导入来源别名登记新修订，支持幂等键与预期修订冲突检查。"), d.AdminImport),
		bindAdmin(d, FuncAdminUpdateTags, newTool(ToolAdminUpdateTags, "[仅受信管理端] 修改资源包检索标签覆盖，不改变权限边界。"), d.AdminUpdateTags),
		bindAdmin(d, FuncAdminSetEnabled, newTool(ToolAdminSetEnabled, "[仅受信管理端] 启用或停用指定资源包。"), d.AdminSetEnabled),
		bindAdmin(d, FuncAdminRollback, newTool(ToolAdminRollback, "[仅受信管理端] 将资源包生效修订回退到指定历史修订，不恢复已撤销权限。"), d.AdminRollback),
		bindAdmin(d, FuncAdminGrant, newTool(ToolAdminGrant, "[仅受信管理端] 授予工作区及可选店铺/品牌/团队对指定资源包的访问权限。"), d.AdminGrant),
		bindAdmin(d, FuncAdminRevoke, newTool(ToolAdminRevoke, "[仅受信管理端] 撤销工作区及可选店铺/品牌/团队对指定资源包的访问权限。"), d.AdminRevoke),
		bindAdmin(d, FuncAdminGetReceipt, newTool(ToolAdminGetReceipt, "[仅受信管理端] 按回执编号或幂等键查询管理操作回执。"), d.AdminGetReceipt),
		bindAdmin(d, FuncAdminRebuildIndex, newTool(ToolAdminRebuildIndex, "[仅受信管理端] 仅从磁盘包目录重建关系索引，绝不改动授权或生效修订。"), rebuildIndex),
	}, append(d.projectFileRoutes(), d.dataDisplayRoutes()...)...)
}

func (d *Dispatcher) dispatchHTTPFunc(ctx context.Context, binding Binding, funcName string, rawArgs json.RawMessage) (any, error) {
	for _, r := range d.routes {
		if r.funcName == funcName {
			return r.invoke(ctx, binding, rawArgs)
		}
	}
	return nil, NewProblem("InvalidQuery", "未知 func_name。")
}
