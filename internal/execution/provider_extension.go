package execution

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/caelis-labs/acp-go-sdk"

	"teda/internal/runmodel"
)

var ErrExtensionUnavailable = errors.New("execution: extension method unavailable")

const (
	maxExtensionMethodLen   = 64
	maxExtensionParamsLen   = 64 << 10
	maxExtensionResultLen   = 64 << 10
	defaultExtensionTimeout = 30 * time.Second
	// extensionFailureCode 落在 JSON-RPC 预留给实现方的 -32000..-32099 区间。
	extensionFailureCode = -32002
	// 响应只使用固定消息：handler/validator 原文与参数正文都不进入响应。
	extensionFailureMessage  = "extension method failed"
	extensionRejectedMessage = "extension call rejected"
)

// ExtensionScope 是扩展 handler 可见的不可变运行上下文：只有运行身份与已确认属于本 run 的会话，
// 不携带任何宿主文件、进程或授权句柄。
type ExtensionScope struct {
	Task       runmodel.TaskID
	Run        runmodel.RunID
	GrantEpoch uint64
	Session    string
}

// ExtensionValidator 在 handler 之前校验有界参数（不超过 64KiB 的 JSON 对象）。返回错误即拒绝，
// 错误文本不会进入响应。
type ExtensionValidator func(params json.RawMessage) error

// ExtensionHandler 处理一条已校验的扩展调用。handler 是可信的本地 Go 代码：ctx 只提供协作取消，
// 本包不能沙箱住无视 ctx 的闭包。有副作用的扩展必须自行经过现有能力授权（如 permissionBroker），
// 不得借扩展绕过。
type ExtensionHandler func(ctx context.Context, scope ExtensionScope, params json.RawMessage) (any, error)

// ProviderExtension 是 Config 中注册的一条可选扩展。方法名须处于 ACP 的 "_" 命名空间；标准方法
// （含 session/request_permission、fs/*、terminal/*）不可注册，扩展也不能替换它们。默认不注册任何扩展。
type ProviderExtension struct {
	Method   string
	Validate ExtensionValidator
	Handle   ExtensionHandler
	Timeout  time.Duration // 单次调用上限；<=0 取默认 30s
}

// snapshotProviderExtensions 校验并复制注册表：重复方法名报错而不覆盖，缺少 validator 或 handler 报错。
// 复制保证 New 之后的 Config 不随外部 slice 变化。
func snapshotProviderExtensions(list []ProviderExtension) ([]ProviderExtension, error) {
	out := make([]ProviderExtension, len(list))
	seen := make(map[string]bool, len(list))
	copy(out, list)
	for _, e := range out {
		if !isExtensionMethodName(e.Method) {
			return nil, fmt.Errorf("%w: %q is not a registrable extension method name", runmodel.ErrInvalid, truncate(e.Method, maxExtensionMethodLen))
		}
		if seen[e.Method] {
			return nil, fmt.Errorf("%w: extension method %q is registered twice", runmodel.ErrInvalid, e.Method)
		}
		if e.Validate == nil || e.Handle == nil {
			return nil, fmt.Errorf("%w: extension method %q needs both Validate and Handle", runmodel.ErrInvalid, e.Method)
		}
		seen[e.Method] = true
	}
	return out, nil
}

// isExtensionMethodName 只接受 "_" 开头、由字母数字与 _/.- 组成、不超过 64 字节的方法名。
func isExtensionMethodName(method string) bool {
	if !strings.HasPrefix(method, "_") || len(method) > maxExtensionMethodLen {
		return false
	}
	for _, r := range method {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '/', r == '.', r == '-':
		default:
			return false
		}
	}
	return true
}

// providerExtensions 是只读的扩展方法表：New 校验后构建，之后不再修改，因此无需加锁。
type providerExtensions struct {
	handlers map[string]ProviderExtension
}

func newProviderExtensions(list []ProviderExtension) (*providerExtensions, error) {
	snap, err := snapshotProviderExtensions(list)
	if err != nil {
		return nil, err
	}
	x := &providerExtensions{handlers: make(map[string]ProviderExtension, len(snap))}
	for _, e := range snap {
		x.handlers[e.Method] = e
	}
	return x, nil
}

// extRun 是扩展调用所属的 run 绑定，由每次 Execute 注入，不跨 run 共享。
type extRun struct {
	spec      runmodel.RunSpec
	subagents *subagentIndex
	ctx       context.Context
}

// handle 实现 SDK 的扩展入口，顺序固定：方法已注册 → 参数有界 → run 仍活动 → 参数 sessionId 属于
// 本 run 已发布的 root/child → validator → 带时限 ctx 调用 handler → 结果有界且为合法 JSON。
// params._meta 只是不受信数据，不参与任何授权判断。
func (x *providerExtensions) handle(ctx context.Context, method string, params json.RawMessage, run extRun) (any, error) {
	ext, ok := x.handlers[method]
	if !ok {
		return nil, acp.NewMethodNotFound(method)
	}
	rejected := acp.NewInvalidParams(map[string]any{"error": extensionRejectedMessage})
	if len(params) > maxExtensionParamsLen {
		return nil, rejected
	}
	// root 未发布、run 已封口或已取消时，validator 与 handler 都不会被调用。
	if run.ctx == nil || run.ctx.Err() != nil || run.subagents == nil || !run.subagents.open() {
		return nil, rejected
	}
	sessionID, ok := extensionSession(params)
	if !ok || !run.subagents.bound(sessionID) {
		return nil, rejected
	}
	if ext.Validate(params) != nil {
		return nil, rejected
	}
	timeout := ext.Timeout
	if timeout <= 0 {
		timeout = defaultExtensionTimeout
	}
	hctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	// run 结束同样取消在途 handler；handler 的 ctx 因而是协作取消，不是强制中断。
	stop := context.AfterFunc(run.ctx, cancel)
	defer stop()
	out, err := ext.Handle(hctx, ExtensionScope{
		Task: run.spec.Task, Run: run.spec.Run, GrantEpoch: run.spec.GrantEpoch, Session: sessionID,
	}, params)
	if err != nil {
		return nil, &acp.RequestError{Code: extensionFailureCode, Message: extensionFailureMessage}
	}
	raw, err := json.Marshal(out)
	if err != nil || len(raw) > maxExtensionResultLen {
		return nil, &acp.RequestError{Code: extensionFailureCode, Message: extensionFailureMessage}
	}
	return json.RawMessage(raw), nil
}

// extensionSession 取 params 顶层的字符串 sessionId；缺失、非字符串或 params 不是对象都视为无会话。
func extensionSession(params json.RawMessage) (string, bool) {
	var p struct {
		SessionID string `json:"sessionId"`
	}
	if json.Unmarshal(params, &p) != nil || p.SessionID == "" {
		return "", false
	}
	return p.SessionID, true
}
