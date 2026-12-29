package uiclient

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"

	"teda/internal/uiprotocol"
)

// Client 是后台的通用 JSON 客户端。创建后不可变，可被多个 goroutine 同时使用。
type Client struct {
	endpoint   string
	token      string
	instanceID string
	timeout    time.Duration
	http       *http.Client
}

// New 校验配置并创建客户端。
func New(cfg Config) (*Client, error) {
	base, err := cfg.validated()
	if err != nil {
		return nil, err
	}
	timeout := cfg.Timeout
	if timeout == 0 {
		timeout = DefaultTimeout
	}
	return &Client{
		endpoint:   base.JoinPath("api", "func_routes").String(),
		token:      cfg.Token,
		instanceID: cfg.InstanceID,
		timeout:    timeout,
		http:       newHTTPClient(timeout),
	}, nil
}

// InstanceID 返回创建时固定的实例标识；未固定时为空串。
func (c *Client) InstanceID() string { return c.instanceID }

// Format 让 *Client 的任何格式化都不输出凭据。
func (c Client) Format(f fmt.State, _ rune) {
	fmt.Fprintf(f, "uiclient.Client{Endpoint:%s InstanceID:%s}", c.endpoint, c.instanceID)
}

func newHTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{
		// 重定向一律拒绝：目标地址未经本客户端校验，凭据也不能跟随转发。
		CheckRedirect: func(*http.Request, []*http.Request) error { return ErrRedirect },
		Transport: &http.Transport{
			Proxy:                 nil, // 不读取环境代理，只直连已校验的回环地址
			DisableCompression:    true,
			ForceAttemptHTTP2:     false,
			MaxIdleConns:          4,
			IdleConnTimeout:       60 * time.Second,
			DialContext:           (&net.Dialer{Timeout: connectTimeout, KeepAlive: 30 * time.Second}).DialContext,
			ResponseHeaderTimeout: timeout,
		},
	}
}

// Call 调用一个后台函数。args 是该函数的入参结构体（可为 nil），api_version 与 request_id 由本方法注入；
// 请求头 Teda-UI-Revision 声明本客户端支持的响应视图。out 必须是指向输出 DTO 的指针，
// 响应经 uiprotocol.DecodeStrict 严格解码，失败时 out 内容未定义。本方法不重试：一次调用最多发出一个请求。
func (c *Client) Call(ctx context.Context, funcName string, args, out any) error {
	if c == nil {
		return invalidConfig("客户端未初始化")
	}
	if funcName == "" || out == nil {
		return invalidArgs("必须提供函数名与输出指针")
	}
	funcArgs, requestID, err := buildArgs(args)
	if err != nil {
		return err
	}
	body, err := json.Marshal(uiprotocol.Request{FuncName: funcName, FuncAuth: c.token, FuncArgs: funcArgs})
	if err != nil {
		return invalidArgs("请求封套无法序列化为 JSON")
	}
	if c.timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.timeout)
		defer cancel()
	}
	// POST 不带 Idempotency-Key，net/http 不会在连接复用失败时重放请求。
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return fail(CodeTransport, "无法构造请求")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set(uiprotocol.UIRevisionHeader, uiprotocol.UIRevisionCurrent)
	req.Header.Set(uiprotocol.MessageTimeHeader, "1")
	if funcName == uiprotocol.FuncBoardGet || funcName == uiprotocol.FuncBoardApply {
		req.Header.Set(uiprotocol.BoardDeliveryReviewHeader, "1")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return transportError(ctx, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, MaxResponseBytes+1))
	if err != nil {
		return transportError(ctx, err)
	}
	if len(raw) > MaxResponseBytes {
		return &Error{Code: CodeProtocol, Status: resp.StatusCode, Message: "响应超过 1MiB 上限，已丢弃", cause: ErrResponseTooLarge}
	}
	return decodeResponse(resp, raw, requestID, c.instanceID, out)
}

// buildArgs 把入参序列化为对象并注入公共字段。调用方给出的 api_version 只能是 1，
// request_id 总是由本方法生成并覆盖，保证每次调用唯一。
func buildArgs(args any) (json.RawMessage, string, error) {
	fields := map[string]json.RawMessage{}
	if args != nil {
		raw, err := json.Marshal(args)
		if err != nil {
			return nil, "", invalidArgs("入参无法序列化为 JSON")
		}
		if string(raw) != "null" {
			if err := json.Unmarshal(raw, &fields); err != nil {
				return nil, "", invalidArgs("入参必须是 JSON 对象")
			}
		}
		var common struct {
			APIVersion any `json:"api_version"`
		}
		_ = json.Unmarshal(raw, &common)
		switch version := common.APIVersion.(type) {
		case nil, string:
			if text, _ := version.(string); text != "" && text != uiprotocol.APIVersion {
				return nil, "", invalidArgs("入参的 api_version 只能为 " + uiprotocol.APIVersion)
			}
		default:
			return nil, "", invalidArgs("入参的 api_version 必须是字符串 " + uiprotocol.APIVersion)
		}
	}
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return nil, "", fail(CodeTransport, "无法生成 request_id")
	}
	requestID := "c-" + hex.EncodeToString(buf)
	fields["api_version"] = json.RawMessage(`"` + uiprotocol.APIVersion + `"`)
	fields["request_id"], _ = json.Marshal(requestID)
	funcArgs, err := json.Marshal(fields)
	if err != nil {
		return nil, "", invalidArgs("入参无法序列化为 JSON")
	}
	return funcArgs, requestID, nil
}
