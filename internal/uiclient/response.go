package uiclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"mime"
	"net/http"
	"strings"

	"teda/internal/uiprotocol"
)

// problemMessages 是后台稳定代码对应的安全说明。后台返回的 message 一律不透出，
// 防止服务端 detail、路径或凭据经本客户端进入日志与界面。
var problemMessages = map[string]string{
	uiprotocol.CodeConsentRequired:         "尚未确认发送。",
	uiprotocol.CodePlanStale:               "计划已失效，请重新准备。",
	uiprotocol.CodePlanMismatch:            "确认内容与计划不符。",
	uiprotocol.CodeModelRejected:           "模型响应未通过校验。",
	uiprotocol.CodeInvalidArgument:         "请求参数不符合合同。",
	uiprotocol.CodeUnauthenticated:         "凭据无效。",
	uiprotocol.CodeAccessDenied:            "后台拒绝了本次访问。",
	uiprotocol.CodeNotFound:                "请求的对象不存在。",
	uiprotocol.CodeVersionUnsupported:      "后台不支持本客户端的协议版本。",
	uiprotocol.CodeUnknownFunction:         "后台不认识该函数。",
	uiprotocol.CodeBudgetExceeded:          "超出后台的预算上限。",
	uiprotocol.CodeCursorStale:             "游标已失效，请重新打开。",
	uiprotocol.CodeSnapshotExpired:         "快照已失效，请重新打开。",
	uiprotocol.CodeBusy:                    "后台正忙，请稍后重试。",
	uiprotocol.CodeCanceled:                "后台取消了本次操作。",
	uiprotocol.CodeTimeout:                 "后台处理超时。",
	uiprotocol.CodeDependencyUnavailable:   "后台依赖的来源暂不可用。",
	uiprotocol.CodeCapabilityUnavailable:   "该能力尚未接入。",
	uiprotocol.CodeEvidenceUnavailable:     "该证据无法读取。",
	uiprotocol.CodeRateLimited:             "后台请求过多，请稍后重试。",
	uiprotocol.CodeSecretDeliveryUncertain: "凭据交付回执未确认，已停止且禁止重发；请先向接收方核对状态，核实后再结束当前问题或另行发起。",
	uiprotocol.CodeSecretRejected:          "受信凭据接收方明确拒绝了本次交付（未生效，未自动重发）；请核对后重新输入或取消。",
	uiprotocol.CodeDeliveryPending:         "独立副本复测仍在后台执行，请稍后使用相同任务与摘要重试查询。",
	uiprotocol.CodeInternal:                "后台内部错误。",
	uiprotocol.CodeConflict:                "同一操作标识已用于不同参数，未重新执行。",
	uiprotocol.CodeRevisionMismatch:        "任务状态已变化，请刷新后重试。",
	uiprotocol.CodeInvalidState:            "当前阶段不允许该操作。",
	uiprotocol.CodeBackendChanged:          "后台已重启或配置已变化，请刷新并重新确认。",
	uiprotocol.CodeRegistrationChanged:     "任务引用的档位或验收登记已变化，不能按原配置继续。",
}

// transportError 把没有可用响应的失败归类为重定向、取消、超时或连接错误。
func transportError(ctx context.Context, err error) error {
	switch {
	case errors.Is(err, ErrRedirect):
		return &Error{Code: CodeRedirect, Message: "后台要求重定向，已拒绝", cause: err}
	case ctx.Err() != nil:
		return ctxError(ctx.Err())
	case errors.Is(err, context.DeadlineExceeded):
		return ctxError(context.DeadlineExceeded)
	case errors.Is(err, context.Canceled):
		return ctxError(context.Canceled)
	default:
		return &Error{Code: CodeTransport, Message: "无法连接后台或连接中断", cause: err}
	}
}

func ctxError(cause error) error {
	if errors.Is(cause, context.DeadlineExceeded) {
		return &Error{Code: CodeTimeout, Message: "等待后台响应超时", cause: cause}
	}
	return &Error{Code: CodeCanceled, Message: "调用已取消", cause: cause}
}

// isJSON 只接受 application/json，可带 utf-8 字符集参数。
func isJSON(header http.Header) bool {
	mediaType, params, err := mime.ParseMediaType(header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		return false
	}
	charset := strings.ToLower(params["charset"])
	return charset == "" || charset == "utf-8"
}

func decodeResponse(resp *http.Response, raw []byte, requestID, pin string, out any) error {
	return withStatus(decode(resp, raw, requestID, pin, out), resp.StatusCode)
}

// withStatus 给源自响应的错误补上 HTTP 状态码，调用方据此判定。
func withStatus(err error, status int) error {
	var uerr *Error
	if errors.As(err, &uerr) && uerr.Status == 0 {
		uerr.Status = status
	}
	return err
}

func decode(resp *http.Response, raw []byte, requestID, pin string, out any) error {
	if !isJSON(resp.Header) {
		if resp.StatusCode == http.StatusOK {
			return protocol("成功响应的 Content-Type 不是 application/json")
		}
		return &Error{Code: CodeHTTP, Status: resp.StatusCode, Message: "错误响应不是 JSON，内容已丢弃"}
	}
	if resp.StatusCode != http.StatusOK {
		return decodeProblem(resp, raw, requestID, pin)
	}
	// 先核对公共字段，再把同一份字节严格解码进 DTO；null 或缺字段的响应不能当作成功。
	var base uiprotocol.Base
	if err := json.Unmarshal(raw, &base); err != nil {
		return protocol("成功响应不是单个 JSON 对象")
	}
	if err := checkMeta(base, resp.StatusCode, requestID, pin); err != nil {
		return err
	}
	if err := uiprotocol.DecodeStrict(raw, out); err != nil {
		return protocol("响应字段不符合该函数的输出合同")
	}
	return nil
}

func decodeProblem(resp *http.Response, raw []byte, requestID, pin string) error {
	if string(bytes.TrimSpace(raw)) == "null" {
		return protocol("错误响应必须为对象")
	}
	var problem uiprotocol.ErrorResponse
	if err := uiprotocol.DecodeStrict(raw, &problem); err != nil {
		return &Error{Code: CodeHTTP, Status: resp.StatusCode, Message: "错误响应不符合合同 JSON，内容已丢弃"}
	}
	meta := uiprotocol.Base{
		APIVersion: problem.APIVersion, RequestID: problem.RequestID, InstanceID: problem.InstanceID,
	}
	if meta.RequestID == "" && isEarlyRateLimit(resp.StatusCode, problem.Error) {
		// 后台在读取请求体前因并发槽满拒绝，尚未解析入参，只能回空 request_id。
		// 只有精确匹配的限流签名可以沿用该空值；api_version 与 instance_id 仍照常严格核对。
		meta.RequestID = requestID
	}
	if err := checkMeta(meta, resp.StatusCode, requestID, pin); err != nil {
		return err
	}
	message, known := problemMessages[problem.Error.Code]
	if !known {
		return protocol("后台返回了本客户端不认识的错误代码")
	}
	return &Error{Code: problem.Error.Code, Message: message, Status: resp.StatusCode, Retryable: problem.Error.Retryable}
}

// isEarlyRateLimit 判定错误体是否为后台在读取请求体前给出的真实并发限流响应。
// 必须同时满足 503、RateLimited 且 retryable=true；request_id 为空由调用方另行核对。
// 其余任何一项不符都不得借空 request_id 蒙混过关，仍按协议错误或原错误码处理。
func isEarlyRateLimit(status int, problem uiprotocol.Problem) bool {
	return status == http.StatusServiceUnavailable &&
		problem.Code == uiprotocol.CodeRateLimited &&
		problem.Retryable
}

// backendChangedMessage 是客户端自己判定固定实例不符时的固定说明，不含任何来自响应的内容。
const backendChangedMessage = "后台实例已变化，本次响应未被采纳；请重新连接后台后再确认。"

// checkMeta 核对响应的公共字段。request_id 为空只允许出现在后台尚未解析入参的 400 与 401；
// 并发槽满的 503 RateLimited 由调用方在精确匹配后把请求编号回填，本函数不区分该来源；
// instance_id 必须存在，且在客户端固定了实例时必须一致。普通业务响应不会改变客户端的固定值。
// 实例不符归类为 BackendChanged：响应其余部分（成功体或错误体）一概不采纳。
func checkMeta(base uiprotocol.Base, status int, requestID, pin string) error {
	switch {
	case base.APIVersion != uiprotocol.APIVersion:
		return protocol("响应的 api_version 不是 " + uiprotocol.APIVersion)
	case base.InstanceID == "":
		return protocol("响应缺少 instance_id")
	case pin != "" && base.InstanceID != pin:
		return &Error{Code: uiprotocol.CodeBackendChanged, Status: status, Message: backendChangedMessage}
	case base.RequestID == requestID:
		return nil
	case base.RequestID == "" && (status == http.StatusBadRequest || status == http.StatusUnauthorized):
		return nil
	default:
		return protocol("响应的 request_id 与请求不符")
	}
}
