package uiclient

import (
	"bytes"
	"context"
	"crypto/subtle"
	"io"
	"net/http"
	"strings"

	"teda/internal/uiprotocol"
)

const (
	nativeBridgePathIssue  = "/internal/interaction-mcp/issue"
	nativeBridgePathRevoke = "/internal/interaction-mcp/revoke"
)

func callInteraction[Out any](c *Client, ctx context.Context, funcName string, args any) (Out, error) {
	var out Out
	if err := c.Call(ctx, funcName, args, &out); err != nil {
		var zero Out
		return zero, err
	}
	return out, nil
}

func (c *Client) fillInteractionMeta(meta *uiprotocol.InteractionCommandMeta) {
	if meta.ExpectedBackendInstanceID == "" && c != nil {
		meta.ExpectedBackendInstanceID = c.instanceID
	}
}

// InteractionGet 查询受控动作驱动状态、目标许可、待决动作与脱敏回执。
func (c *Client) InteractionGet(ctx context.Context, args uiprotocol.InteractionGetArgs) (uiprotocol.InteractionGetOut, error) {
	return callInteraction[uiprotocol.InteractionGetOut](c, ctx, uiprotocol.FuncInteractionGet, args)
}

// InteractionGrant 为单一目标授予观察、截图或交互的具体范围。
func (c *Client) InteractionGrant(ctx context.Context, args uiprotocol.InteractionGrantArgs) (uiprotocol.InteractionGrantOut, error) {
	c.fillInteractionMeta(&args.InteractionCommandMeta)
	return callInteraction[uiprotocol.InteractionGrantOut](c, ctx, uiprotocol.FuncInteractionGrant, args)
}

// InteractionRevoke 撤销目标授权并联动请求停止受该授权约束的在途动作。
func (c *Client) InteractionRevoke(ctx context.Context, args uiprotocol.InteractionRevokeArgs) (uiprotocol.InteractionGrantOut, error) {
	c.fillInteractionMeta(&args.InteractionCommandMeta)
	return callInteraction[uiprotocol.InteractionGrantOut](c, ctx, uiprotocol.FuncInteractionRevoke, args)
}

// InteractionPropose 提出站点或应用窗口的结构化受控动作提案，绝不直接执行。
// 若 args.ActionOffer 非空（例如由 ChatActionOffer.BuildInteractionProposeArgs 自动填入），
// 本方法原样透传强类型提议引用，绝不静默改写 ActionOffer.BackendInstanceID 或工作空间归属。
func (c *Client) InteractionPropose(ctx context.Context, args uiprotocol.InteractionProposeArgs) (uiprotocol.InteractionProposeOut, error) {
	c.fillInteractionMeta(&args.InteractionCommandMeta)
	return callInteraction[uiprotocol.InteractionProposeOut](c, ctx, uiprotocol.FuncInteractionPropose, args)
}

// InteractionApprove 受信用户按提案编号、展示摘要与目标修订批准单次动作提案。
func (c *Client) InteractionApprove(ctx context.Context, args uiprotocol.InteractionApproveArgs) (uiprotocol.InteractionDecisionOut, error) {
	c.fillInteractionMeta(&args.InteractionCommandMeta)
	return callInteraction[uiprotocol.InteractionDecisionOut](c, ctx, uiprotocol.FuncInteractionApprove, args)
}

// InteractionReject 受信用户拒绝动作提案；拒绝后另一端不可再批准。
func (c *Client) InteractionReject(ctx context.Context, args uiprotocol.InteractionRejectArgs) (uiprotocol.InteractionDecisionOut, error) {
	c.fillInteractionMeta(&args.InteractionCommandMeta)
	return callInteraction[uiprotocol.InteractionDecisionOut](c, ctx, uiprotocol.FuncInteractionReject, args)
}

// InteractionStop 请求停止单一提案或整个目标下的受控动作。
func (c *Client) InteractionStop(ctx context.Context, args uiprotocol.InteractionStopArgs) (uiprotocol.InteractionStopOut, error) {
	c.fillInteractionMeta(&args.InteractionCommandMeta)
	return callInteraction[uiprotocol.InteractionStopOut](c, ctx, uiprotocol.FuncInteractionStop, args)
}

// InteractionReconcile 对未知或中断回执发起只读核对，绝不重放动作。
func (c *Client) InteractionReconcile(ctx context.Context, args uiprotocol.InteractionReconcileArgs) (uiprotocol.InteractionReconcileOut, error) {
	c.fillInteractionMeta(&args.InteractionCommandMeta)
	return callInteraction[uiprotocol.InteractionReconcileOut](c, ctx, uiprotocol.FuncInteractionReconcile, args)
}

// InteractionEvidence 按目标与证据编号读取私有证据（不含本机路径）。
func (c *Client) InteractionEvidence(ctx context.Context, args uiprotocol.InteractionEvidenceArgs) (uiprotocol.InteractionEvidenceOut, error) {
	return callInteraction[uiprotocol.InteractionEvidenceOut](c, ctx, uiprotocol.FuncInteractionEvidence, args)
}

// BaseURL 返回本客户端绑定的本机回环根地址（http://<ip>:<port>），不含路径、查询参数或凭据。
func (c *Client) BaseURL() (string, error) {
	return c.webBaseURL()
}

// MatchesToken 以常量时间核对候选字符串是否与本客户端内部原生凭据一致，绝不透出凭据本身。
func (c *Client) MatchesToken(candidate string) bool {
	if c == nil {
		return false
	}
	tok := strings.TrimSpace(c.token)
	cand := strings.TrimSpace(candidate)
	if tok == "" || cand == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(tok), []byte(cand)) == 1
}

// ContainsToken 检查文本中是否意外包含本客户端内部原生凭据，供受信宿主做防泄漏拦截，绝不透出凭据本身。
func (c *Client) ContainsToken(text string) bool {
	if c == nil || c.token == "" || text == "" {
		return false
	}
	return strings.Contains(text, c.token)
}

// PostNativeBridgeJSON 仅允许向本机回环后台的受控动作桥接租约签发或撤销路由
//（/internal/interaction-mcp/issue 或 /internal/interaction-mcp/revoke）发起单次 POST。
// 原生凭据严格保留在 Client 内部，绝不透出、绝不落盘、绝不跟随重定向，且拦截任何凭据回显。
func (c *Client) PostNativeBridgeJSON(ctx context.Context, path string, reqBody []byte) (int, []byte, error) {
	if path != nativeBridgePathIssue && path != nativeBridgePathRevoke {
		return 0, nil, invalidArgs("仅允许访问受控动作桥接租约签发或撤销路由")
	}
	base, err := c.webBaseURL()
	if err != nil {
		return 0, nil, err
	}
	if strings.TrimSpace(c.token) == "" {
		return 0, nil, invalidConfig("缺少后台凭据")
	}
	if len(reqBody) == 0 {
		return 0, nil, invalidArgs("请求体不能为空")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if c.timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.timeout)
		defer cancel()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+path, bytes.NewReader(reqBody))
	if err != nil {
		return 0, nil, fail(CodeTransport, "无法构造受控动作桥接请求")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.token)

	resp, err := c.http.Do(req)
	if err != nil {
		return 0, nil, transportError(ctx, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, MaxResponseBytes+1))
	if err != nil {
		return resp.StatusCode, nil, transportError(ctx, err)
	}
	if len(raw) > MaxResponseBytes {
		return resp.StatusCode, nil, &Error{Code: CodeProtocol, Status: resp.StatusCode, Message: "受控动作桥接响应超过 1MiB 上限，已丢弃"}
	}
	if bytes.Contains(raw, []byte(c.token)) {
		return resp.StatusCode, nil, withStatus(protocol("后台受控动作桥接响应异常回显了原生凭据，已拒绝"), resp.StatusCode)
	}
	return resp.StatusCode, raw, nil
}
