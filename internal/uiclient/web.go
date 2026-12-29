package uiclient

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"teda/internal/uiprotocol"
)

const (
	webHeaderAPIVersion = "X-TEDA-API-Version"
	webHeaderUIRevision = "X-TEDA-UI-Revision"
)

// WebStaticStatus 描述本机后台 /web/ 同源静态入口的可用性与协议版本状态。
type WebStaticStatus struct {
	URL             string // 纯净同源网页入口地址（http://<loopback>:<port>/web/）
	Available       bool   // 后台已包含可用 WebUI 静态资源且协议版本兼容
	VersionMismatch bool   // 静态资源与后台协议版本不兼容
	APIVersion      string // 后台声明的 API 版本
	UIRevision      string // 后台声明的视图修订号
	Reason          string // 不可用时的安全中文说明
}

// WebAccessInfo 聚合本机 WebUI 入口地址、静态状态与已开启网页直达模式的后台实例 ID，
// 供 CLI（teda web）与后续 TUI 菜单/快捷键直接复用。
type WebAccessInfo struct {
	URL        string
	Static     WebStaticStatus
	InstanceID string
}

// Format 输出稳定的只读摘要，仅含入口地址、静态可用性与后台实例 ID，绝不包含原生凭据。
func (w WebAccessInfo) Format(f fmt.State, _ rune) {
	fmt.Fprintf(f, "uiclient.WebAccessInfo{URL:%s Available:%t InstanceID:%s}",
		w.URL, w.Static.Available, w.InstanceID)
}

// GoString 确保 %#v 与 %v 输出一致，同样不含任何凭据。
func (w WebAccessInfo) GoString() string { return fmt.Sprintf("%v", w) }

// WebURL 返回本客户端指向的纯净同源 WebUI 入口地址（http://<loopback>:<port>/web/），
// 绝不携带查询参数、片段或原生凭据。
func (c *Client) WebURL() (string, error) {
	base, err := c.webBaseURL()
	if err != nil {
		return "", err
	}
	return base + "/web/", nil
}

func (c *Client) webBaseURL() (string, error) {
	if c == nil {
		return "", invalidConfig("客户端未初始化")
	}
	u, err := url.Parse(c.endpoint)
	if err != nil || u.Scheme != "http" || u.Host == "" {
		return "", invalidConfig("后台地址无效")
	}
	portStr := u.Port()
	if portStr == "" {
		return "", invalidConfig("后台地址缺少具体端口，无法访问本机网页入口")
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return "", invalidConfig("后台端口不合法")
	}
	return u.Scheme + "://" + u.Host, nil
}

// CheckWebStatic 探测本机后台 /web/ 静态入口是否已嵌入可用产物且协议版本兼容。
// 请求不携带 Authorization、Origin 或 Cookie，也不跟随重定向。
func (c *Client) CheckWebStatic(ctx context.Context) (WebStaticStatus, error) {
	webURL, err := c.WebURL()
	if err != nil {
		return WebStaticStatus{}, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if c.timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.timeout)
		defer cancel()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, webURL, nil)
	if err != nil {
		return WebStaticStatus{}, fail(CodeTransport, "无法构造 WebUI 静态探测请求")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return WebStaticStatus{}, transportError(ctx, err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))

	status := WebStaticStatus{
		URL:        webURL,
		APIVersion: strings.TrimSpace(resp.Header.Get(webHeaderAPIVersion)),
		UIRevision: strings.TrimSpace(resp.Header.Get(webHeaderUIRevision)),
	}
	switch resp.StatusCode {
	case http.StatusOK:
		if (status.APIVersion != "" && status.APIVersion != uiprotocol.APIVersion) ||
			(status.UIRevision != "" && status.UIRevision != uiprotocol.UIRevisionCurrent) {
			status.VersionMismatch = true
			status.Reason = "网页静态资源协议版本与当前后台不兼容，请重启并匹配同一版本的 teda 与 teda-backend。"
			return status, nil
		}
		status.Available = true
		return status, nil
	case http.StatusServiceUnavailable:
		status.Reason = "当前后台构建未包含 WebUI 静态资源，请先在 web 目录执行 npm ci && npm run build，再使用 -tags webui 重新构建 teda-backend。"
		return status, nil
	case http.StatusUpgradeRequired:
		status.VersionMismatch = true
		status.Reason = "网页静态资源协议版本与当前后台不兼容，请重启并匹配同一版本的 teda 与 teda-backend。"
		return status, nil
	case http.StatusNotFound:
		status.Reason = "当前后台未启用本机网页静态入口。"
		return status, nil
	default:
		return status, &Error{
			Code:    CodeHTTP,
			Status:  resp.StatusCode,
			Message: "检查本机 WebUI 静态入口失败",
		}
	}
}

type webOpenResponse struct {
	InstanceID string `json:"instance_id"`
}

// OpenWeb 通过受信原生通道（POST /web/open + Bearer 原生凭据，无 Origin）为当前后台实例
// 开启网页直达模式：浏览器随后经同源 POST /web/session 自动建立 HttpOnly 会话。
// 成功时仅返回已绑定校验的后台实例 ID；绝不透出原生凭据，网页地址保持纯净。
func (c *Client) OpenWeb(ctx context.Context) (string, error) {
	var out webOpenResponse
	_, err := c.postNativeWeb(ctx, "/web/open", []byte("{}"), &out)
	if err != nil {
		return "", err
	}
	if out.InstanceID == "" {
		return "", protocol("网页直达开启响应缺少 instance_id")
	}
	if c.instanceID != "" && out.InstanceID != c.instanceID {
		return "", &Error{Code: uiprotocol.CodeBackendChanged, Status: http.StatusOK, Message: backendChangedMessage}
	}
	return out.InstanceID, nil
}

// NativeWebSession is the restricted credential used only by the trusted host handoff.
type NativeWebSession struct {
	InstanceID string    `json:"instance_id"`
	CSRF       string    `json:"csrf"`
	ExpiresAt  time.Time `json:"expires_at"`
	PersonPort string    `json:"person_port,omitempty"`
}

// CreateNativeWebSession creates one restricted session on the pinned instance.
func (c *Client) CreateNativeWebSession(ctx context.Context) (NativeWebSession, *http.Cookie, error) {
	return c.createNativeWebSession(ctx, false)
}

func (c *Client) createNativeWebSession(ctx context.Context, fixedInstance bool) (NativeWebSession, *http.Cookie, error) {
	var out NativeWebSession
	if c == nil || c.instanceID == "" {
		return out, nil, invalidConfig("受管网页交接必须固定目标后台实例")
	}
	body, err := json.Marshal(struct {
		InstanceID    string `json:"instance_id"`
		FixedInstance bool   `json:"fixed_instance,omitempty"`
	}{InstanceID: c.instanceID, FixedInstance: fixedInstance})
	if err != nil {
		return out, nil, err
	}
	cookies, err := c.postNativeWeb(ctx, "/internal/web/session", body, &out)
	if err != nil {
		return out, nil, err
	}
	if out.InstanceID != c.instanceID {
		return NativeWebSession{}, nil, &Error{Code: uiprotocol.CodeBackendChanged, Status: http.StatusOK, Message: backendChangedMessage}
	}
	if strings.TrimSpace(out.CSRF) == "" || out.ExpiresAt.IsZero() || c.ContainsToken(out.CSRF) {
		return NativeWebSession{}, nil, protocol("受管网页会话响应缺少有效凭据或有效期")
	}
	if len(cookies) != 1 {
		return NativeWebSession{}, nil, protocol("受管网页会话响应必须返回一个会话 Cookie")
	}
	cookie := cookies[0]
	if cookie.Name != "teda_web_"+c.instanceID || cookie.Value == "" || c.ContainsToken(cookie.Value) ||
		cookie.Path != "/web/" || cookie.Domain != "" || !cookie.HttpOnly || cookie.SameSite != http.SameSiteStrictMode {
		return NativeWebSession{}, nil, protocol("受管网页会话 Cookie 不符合合同")
	}
	return out, cookie, nil
}

func (c *Client) postNativeWeb(ctx context.Context, path string, body []byte, out any) ([]*http.Cookie, error) {
	base, err := c.webBaseURL()
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(c.token) == "" {
		return nil, invalidConfig("缺少后台凭据")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if c.timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.timeout)
		defer cancel()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+path, bytes.NewReader(body))
	if err != nil {
		return nil, fail(CodeTransport, "无法构造网页直达开启请求")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.token)

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, transportError(ctx, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, MaxResponseBytes+1))
	if err != nil {
		return nil, transportError(ctx, err)
	}
	if len(raw) > MaxResponseBytes {
		return nil, &Error{Code: CodeProtocol, Status: resp.StatusCode, Message: "网页直达开启响应超出上限，已丢弃"}
	}
	// 响应任何位置出现原生凭据都视为后台异常：不解析、不透出，直接拒绝。
	if bytes.Contains(raw, []byte(c.token)) {
		return nil, withStatus(protocol("后台异常回显了原生凭据，已拒绝"), resp.StatusCode)
	}
	if !isJSON(resp.Header) {
		if resp.StatusCode == http.StatusOK {
			return nil, withStatus(protocol("网页直达开启成功响应的 Content-Type 不是 application/json"), resp.StatusCode)
		}
		return nil, &Error{Code: CodeHTTP, Status: resp.StatusCode, Message: "网页直达开启失败，响应不是 JSON，内容已丢弃"}
	}
	if resp.StatusCode != http.StatusOK {
		return nil, decodeWebOpenProblem(resp.StatusCode, raw, c.instanceID)
	}
	if err := uiprotocol.DecodeStrict(raw, out); err != nil {
		return nil, withStatus(protocol("原生网页入口响应不符合合同"), resp.StatusCode)
	}
	return resp.Cookies(), nil
}

func decodeWebOpenProblem(status int, raw []byte, pin string) error {
	if string(bytes.TrimSpace(raw)) == "null" {
		return withStatus(protocol("网页直达错误响应必须为对象"), status)
	}
	var prob uiprotocol.ErrorResponse
	if err := uiprotocol.DecodeStrict(raw, &prob); err != nil {
		return &Error{Code: CodeHTTP, Status: status, Message: "网页直达错误响应不符合合同 JSON，内容已丢弃"}
	}
	if prob.APIVersion != uiprotocol.APIVersion {
		return withStatus(protocol("网页直达错误响应的 api_version 不是 "+uiprotocol.APIVersion), status)
	}
	if prob.InstanceID == "" {
		return withStatus(protocol("网页直达错误响应缺少 instance_id"), status)
	}
	if pin != "" && prob.InstanceID != pin {
		return &Error{Code: uiprotocol.CodeBackendChanged, Status: status, Message: backendChangedMessage}
	}
	msg, known := problemMessages[prob.Error.Code]
	if !known {
		return withStatus(protocol("后台返回了本客户端不认识的错误代码"), status)
	}
	return &Error{
		Code:      prob.Error.Code,
		Message:   msg,
		Status:    status,
		Retryable: prob.Error.Retryable,
	}
}

// PrepareWebAccess 一次性检查本机后台 WebUI 静态入口并为该后台实例开启网页直达模式，
// 供 CLI（teda web）与后续 TUI 操作复用。静态资源缺失或协议不兼容时返回明确错误而不继续开启。
func (c *Client) PrepareWebAccess(ctx context.Context) (WebAccessInfo, error) {
	status, err := c.CheckWebStatic(ctx)
	if err != nil {
		return WebAccessInfo{}, err
	}
	info := WebAccessInfo{URL: status.URL, Static: status}
	if status.VersionMismatch {
		return info, &Error{
			Code:    uiprotocol.CodeVersionUnsupported,
			Status:  http.StatusUpgradeRequired,
			Message: status.Reason,
		}
	}
	if !status.Available {
		return info, &Error{
			Code:    uiprotocol.CodeCapabilityUnavailable,
			Status:  http.StatusServiceUnavailable,
			Message: status.Reason,
		}
	}
	instanceID, err := c.OpenWeb(ctx)
	if err != nil {
		return info, err
	}
	info.InstanceID = instanceID
	return info, nil
}
