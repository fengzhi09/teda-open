package personverify

import (
	"context"
	"errors"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"teda/internal/resourceapi"
)

// RequestRefInput 是四种本人验证工具的唯一入参：宿主已登记的非秘密请求引用。
type RequestRefInput struct {
	RequestRef string `json:"request_ref" jsonschema:"必填，宿主已登记的非秘密验证请求引用"`
}

// SMSInput 保留 A1 名称兼容，字段与 RequestRefInput 完全相同。
type SMSInput = RequestRefInput

// verificationTool 是工具名与方式的封闭映射项。
type verificationTool struct {
	Name        string
	Method      string
	Description string
}

// verificationTools 是唯一允许对外挂接的四项映射；未列出的名称或方式一律不开放。
var verificationTools = []verificationTool{
	{ToolSMS, MethodSMS, "按宿主已登记的非秘密 request_ref 发布当前已绑定 SMS 验证待办，或查询同一待办状态。不得提交验证码、URL、接收方或额外字段。"},
	{ToolEmail, MethodEmail, "按宿主已登记的非秘密 request_ref 发布当前已绑定邮件验证待办，或查询同一待办状态。不得提交验证码、邮箱地址或额外字段。"},
	{ToolQRCode, MethodQRCode, "按宿主已登记的非秘密 request_ref 发布当前已绑定扫码验证待办，或查询同一待办状态。不得提交二维码内容、图片、链接或额外字段。"},
	{ToolWebAuth, MethodWebAuth, "按宿主已登记的非秘密 request_ref 发布当前已绑定网页授权待办，或查询同一待办状态。不得提交口令、Cookie、令牌、地址或额外字段。"},
}

// GatewayAllowed 是 SMS 发现过滤与直呼共用的实时资格判断，保留 A1 调用签名。
func (e *Engine) GatewayAllowed(g resourceapi.Binding) bool {
	return e.gatewayAllowed(MethodSMS, g)
}

// gatewayAllowed 是发现过滤与直呼共用的实时资格判断：每次都重新读取受信宿主当前登记，
// 再用 hostAllowedGateway 核对网关绑定。
func (e *Engine) gatewayAllowed(method string, g resourceapi.Binding) bool {
	h, ok := e.auth.Current()
	if !ok {
		return false
	}
	return hostAllowedGateway(method, g, h)
}

// hostAllowedGateway 只核对传入的宿主登记快照，不读取 Authority：网关绑定须落在快照登记的
// 本人工位、工程、任务和现任委托内，且验证方式与登记方式精确一致。资格检查与 ledger.Update
// 事务内复核共用同一判断，后者传入的是实际写入的同一份 HostConfig，不另读一份。
// 四层修订各司其职：g.GoalRevision 是当前目标记录修订，只用于网关自身校验，不与固定任务修订比较；
// g.TaskLinkGoalRevision/GoalSpecRevision 是网关刚核实的现任 TaskLink 修订与规格修订，须与宿主
// 登记的现任事实严格一致；h.Binding.GoalRevision 是任务规格的固定修订，须与网关从目标簿受信回执
// 独立还原的 g.TaskPinnedGoalRevision 精确相等，仅"不晚于现任委托"不能排除错误的固定值。
func hostAllowedGateway(method string, g resourceapi.Binding, h HostConfig) bool {
	if !ValidMethod(method) || !validBinding(h.Binding) || !validService(h.Service) {
		return false
	}
	if h.Binding.Method != method || h.Service.Method != method {
		return false
	}
	if g.IsAdmin() || string(g.Caller.Role) != "reader" {
		return false
	}
	if g.Revoked || g.Caller.WorkspaceID != h.Binding.WorkspaceID {
		return false
	}
	if h.Binding.GoalID != "" && g.GoalID != "" && g.GoalID != h.Binding.GoalID {
		return false
	}
	if h.Binding.TaskID != "" && g.TaskID != "" && g.TaskID != h.Binding.TaskID {
		return false
	}
	// 缺失目标/任务绑定的普通网关身份不能凭工作区 ID 补足本人关系。
	if g.GoalID == "" || g.TaskID == "" {
		return false
	}
	// 未经目标委托核实的网关身份没有现任链接/规格事实；登记事实与实时目标簿不一致时旧规格或旧委托失效。
	if g.TaskLinkGoalRevision == 0 || g.GoalSpecRevision == 0 ||
		g.TaskLinkGoalRevision != h.Binding.TaskLinkGoalRevision || g.GoalSpecRevision != h.Binding.SpecRevision ||
		h.Binding.TaskLinkGoalRevision > g.GoalRevision {
		return false
	}
	// 固定修订独立等值：现任链接修订会随运行重新关联而推进，只能证明"不晚于"；登记的固定修订必须与
	// coding-link:<cmd> 受信回执还原的固定值精确相等，回执无法核实时同样拒绝发布。
	if g.TaskPinnedGoalRevision == 0 || h.Binding.GoalRevision != g.TaskPinnedGoalRevision {
		return false
	}
	return true
}

func classify(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, ErrInvalid):
		return resourceapi.NewProblem("InvalidQuery", "验证请求引用无效。")
	case errors.Is(err, ErrDenied), errors.Is(err, ErrMismatch):
		return resourceapi.NewProblem("AccessDenied", "当前目标未获准访问该验证请求。")
	case errors.Is(err, ErrNotFound):
		return resourceapi.NewProblem("NotFound", "当前范围内不存在该验证请求。")
	case errors.Is(err, ErrConflict):
		return resourceapi.NewProblem("Conflict", "该验证请求与当前活跃验证冲突。")
	case errors.Is(err, ErrExpired):
		return resourceapi.NewProblem("Expired", "验证请求已过期。")
	case errors.Is(err, ErrClosed):
		return resourceapi.NewProblem("Conflict", "验证请求已结束。")
	default:
		return resourceapi.NewProblem("DependencyUnavailable", "验证状态暂不可用。")
	}
}

// publishOrGetQualified 是 MCP 网关在资格检查通过后使用的包私有发布路径，公开 PublishOrGet 不变。
// 发布前与 ledger.Update 事务内各做一次实时读取：事务内实际写入的 HostConfig 须再次通过已通过的
// 网关绑定、方式与宿主授权核对，并与发布前登记完全一致；换人、换空间、换工程、换代或换方式
// 一律拒绝且不写入。
func (e *Engine) publishOrGetQualified(ctx context.Context, ref string, now time.Time, method string, g resourceapi.Binding) (View, error) {
	before, ok := e.auth.Current()
	if !ok || !hostAllowedGateway(method, g, before) || !hostAuthorized(before, now) {
		return View{}, ErrDenied
	}
	return e.publishOrGet(ctx, ref, now, func(h HostConfig) bool {
		return hostAllowedGateway(method, g, h) && hostAuthorized(h, now) && SameHostConfig(before, h)
	})
}

// MCPHooks 返回默认关闭、由受信目标启动器显式挂接的本人验证工具钩子。
// 模型侧只开放四种登记方式各自对应的单个工具，入参仅有 request_ref；没有取消或核验入口。
func MCPHooks(e *Engine) []resourceapi.SuiteToolHook {
	if e == nil {
		return nil
	}
	hooks := make([]resourceapi.SuiteToolHook, 0, len(verificationTools))
	for _, vt := range verificationTools {
		vt := vt
		if !ValidMethod(vt.Method) {
			continue
		}
		tool := &mcp.Tool{Name: vt.Name, Description: vt.Description}
		hook := resourceapi.NewQualifiedToolHook[RequestRefInput](tool,
			func(b resourceapi.Binding) bool { return e.gatewayAllowed(vt.Method, b) },
			func(ctx context.Context, b resourceapi.Binding, in RequestRefInput) (any, error) {
				now := e.Now()
				view, err := e.publishOrGetQualified(ctx, in.RequestRef, now, vt.Method, b)
				if err != nil {
					return nil, classify(err)
				}
				return struct {
					RequestRef string `json:"request_ref"`
					Status     string `json:"status"`
					Reason     string `json:"reason,omitempty"`
				}{view.RequestRef, view.Status, view.Reason}, nil
			})
		hook.Preflight = resourceapi.SingleStringFieldPreflight("request_ref")
		hooks = append(hooks, hook)
	}
	return hooks
}
