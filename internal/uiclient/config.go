// Package uiclient 是 UI 与独立 JSON 后台之间的通用 HTTP 客户端。
// 本包只依赖 uiprotocol 与标准库：不导入业务内核，不解释业务响应，也不提供 Go 对象直连。
package uiclient

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"time"
)

// 运行边界。
const (
	// MaxResponseBytes 是单次响应的字节上限。
	MaxResponseBytes = 1 << 20
	// MaxRequestIDLen 是 request_id 的长度上限；由本客户端生成，只用于关联，不是权限。
	MaxRequestIDLen = 64
	// MaxInstanceIDLen 是可配置实例标识的长度上限。
	MaxInstanceIDLen = 128
	// DefaultTimeout 是单次调用的默认总期限。
	DefaultTimeout = 100 * time.Second
	// connectTimeout 是建立回环连接的期限。
	connectTimeout = 5 * time.Second
)

// 本客户端自身的稳定错误代码。后台的稳定代码原样作为 Error.Code 返回，不另起名字。
const (
	CodeInvalidConfig = "InvalidConfig"   // 配置缺项或不合法
	CodeInvalidArgs   = "InvalidArgument" // 调用参数不合法
	CodeTransport     = "Transport"       // 无法连接后台或连接中断
	CodeTimeout       = "Timeout"         // 超过内置期限或调用方期限
	CodeCanceled      = "Canceled"        // 调用方取消
	CodeRedirect      = "Redirect"        // 后台要求重定向，已拒绝
	CodeHTTP          = "HTTPError"       // 非 200 且没有可读的问题代码
	CodeProtocol      = "Protocol"        // 响应不是严格的合同 JSON 或元数据不符
)

// ErrRedirect 是拒绝重定向时的哨兵，供 errors.Is 判断。
var ErrRedirect = errors.New("redirect refused")

// ErrResponseTooLarge reports a reply discarded at the transport byte limit.
var ErrResponseTooLarge = errors.New("response too large")

// Error 是本包返回的唯一错误类型。Error() 只含稳定代码与本包自带的中文说明，
// 不含响应体、后台 detail、凭据、路径或底层网络错误。cause 只用于 errors.Is，不参与文本。
type Error struct {
	Code      string // 稳定代码
	Message   string // 中文说明
	Status    int    // HTTP 状态码；未收到响应时为 0
	Retryable bool   // 后台标记为可重试
	cause     error
}

func (e *Error) Error() string { return e.Code + "：" + e.Message }
func (e *Error) Unwrap() error { return e.cause }

// Canceled 报告错误是否由调用方的 ctx 取消引起。
func (e *Error) Canceled() bool { return errors.Is(e, context.Canceled) }

func fail(code, message string) error    { return &Error{Code: code, Message: message} }
func invalidConfig(message string) error { return fail(CodeInvalidConfig, message) }
func invalidArgs(message string) error   { return fail(CodeInvalidArgs, message) }
func protocol(message string) error      { return fail(CodeProtocol, message) }

// Config 是连接后台的全部配置。Token 只保存在内存：不落盘、不进 URL，
// 任何 fmt 动词与 JSON 序列化都不输出它。
type Config struct {
	URL        string        // 形如 http://127.0.0.1:8787，只允许 http 加回环字面 IP
	Token      string        `json:"-"` // 后台凭据，只放在请求体的 func_auth
	InstanceID string        // 可选：固定的后台实例标识。自动 sidecar 必须传；手工连接可先用 Capabilities 握手取得
	Timeout    time.Duration // 可选：单次调用总期限；0 表示 DefaultTimeout
}

// Format 让所有格式化动词都只输出脱敏后的配置。
func (c Config) Format(f fmt.State, _ rune) {
	fmt.Fprintf(f, "uiclient.Config{URL:%s InstanceID:%s Timeout:%s Token:已隐藏}", c.URL, c.InstanceID, c.Timeout)
}

// GoString 让 %#v 同样不输出凭据。
func (c Config) GoString() string { return fmt.Sprintf("%v", c) }

// validated 校验配置并返回已解析的服务地址。
func (c Config) validated() (*url.URL, error) {
	switch {
	case strings.TrimSpace(c.URL) == "":
		return nil, invalidConfig("缺少后台地址")
	case strings.TrimSpace(c.Token) == "":
		return nil, invalidConfig("缺少后台凭据")
	case c.Timeout < 0:
		return nil, invalidConfig("Timeout 不能为负")
	case len(c.InstanceID) > MaxInstanceIDLen, c.InstanceID != strings.TrimSpace(c.InstanceID):
		return nil, invalidConfig("InstanceID 不能是空白且长度有界")
	}
	base, err := url.Parse(c.URL)
	// 只接受 http 加回环字面 IP，且没有用户信息、查询、片段或 / 以外的路径，杜绝借地址出网或夹带。
	if err != nil || base.Scheme != "http" || base.Host == "" || base.User != nil || base.Opaque != "" ||
		base.RawPath != "" || (base.Path != "" && base.Path != "/") || base.RawQuery != "" || base.ForceQuery ||
		base.Fragment != "" || base.RawFragment != "" {
		return nil, invalidConfig("后台地址不合法：只允许 http 加回环字面 IP，例如 http://127.0.0.1:8787，且不含用户信息、查询、片段或 / 以外的路径")
	}
	if ip := net.ParseIP(base.Hostname()); ip == nil || !ip.IsLoopback() {
		return nil, invalidConfig("后台地址的主机必须是回环字面 IP，例如 127.0.0.1 或 [::1]")
	}
	return base, nil
}
