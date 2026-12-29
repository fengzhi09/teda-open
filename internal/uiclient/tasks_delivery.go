package uiclient

import (
	"context"
	"errors"

	"teda/internal/uiprotocol"
)

// GetArtifact 调用 ui.artifacts.get 按可信任务、运行与摘要绑定读取一页产物内容。
func (c *Client) GetArtifact(ctx context.Context, args uiprotocol.ArtifactsGetArgs) (uiprotocol.ArtifactsGetOut, error) {
	var out uiprotocol.ArtifactsGetOut
	err := c.Call(ctx, uiprotocol.FuncArtifactsGet, args, &out)
	return out, err
}

// VerifyTaskDelivery 调用 ui.tasks.delivery.retest 触发独立副本补丁应用、复测与报告；
// 未显式指定实例标识时自动绑定当前客户端固定的后台实例。
func (c *Client) VerifyTaskDelivery(ctx context.Context, args uiprotocol.TaskDeliveryRetestArgs) (uiprotocol.TaskDeliveryRetestOut, error) {
	if args.ExpectedBackendInstanceID == "" && c != nil {
		args.ExpectedBackendInstanceID = c.instanceID
	}
	var out uiprotocol.TaskDeliveryRetestOut
	err := c.Call(ctx, uiprotocol.FuncTasksDeliveryRetest, args, &out)
	return out, err
}

// IsDeliveryPending 报告错误是否表示独立副本复测仍在后台执行、结果尚未确定。
// 该状态可按原命令（相同实例、任务、运行、候选、补丁与验收摘要）重查；后台不会重复执行检查。
func IsDeliveryPending(err error) bool {
	var ce *Error
	if errors.As(err, &ce) {
		return ce.Code == uiprotocol.CodeDeliveryPending
	}
	return false
}

// ListTaskDeliveryPreview 调用 ui.tasks.delivery.preview.list 获取运行绑定的独立副本有界只读预览索引；
// 未显式指定实例标识时自动绑定当前客户端固定的后台实例。
func (c *Client) ListTaskDeliveryPreview(ctx context.Context, args uiprotocol.TaskDeliveryPreviewListArgs) (uiprotocol.TaskDeliveryPreviewListOut, error) {
	if args.ExpectedBackendInstanceID == "" && c != nil {
		args.ExpectedBackendInstanceID = c.instanceID
	}
	var out uiprotocol.TaskDeliveryPreviewListOut
	err := c.Call(ctx, uiprotocol.FuncTasksDeliveryPreviewList, args, &out)
	return out, err
}

// ReadTaskDeliveryPreview 调用 ui.tasks.delivery.preview.read 按服务端不透明 file_ref 有界读取独立副本文件内容；
// 未显式指定实例标识时自动绑定当前客户端固定的后台实例。
func (c *Client) ReadTaskDeliveryPreview(ctx context.Context, args uiprotocol.TaskDeliveryPreviewReadArgs) (uiprotocol.TaskDeliveryPreviewReadOut, error) {
	if args.ExpectedBackendInstanceID == "" && c != nil {
		args.ExpectedBackendInstanceID = c.instanceID
	}
	var out uiprotocol.TaskDeliveryPreviewReadOut
	err := c.Call(ctx, uiprotocol.FuncTasksDeliveryPreviewRead, args, &out)
	return out, err
}

// ExportTaskCandidateAndroid 调用仅原生受信配置启用的固定 Android 候选导出；参数只含绑定标识与显式重试开关。
func (c *Client) ExportTaskCandidateAndroid(ctx context.Context, args uiprotocol.TaskCandidateExportArgs) (uiprotocol.TaskCandidateExportOut, error) {
	if args.ExpectedBackendInstanceID == "" && c != nil {
		args.ExpectedBackendInstanceID = c.instanceID
	}
	var out uiprotocol.TaskCandidateExportOut
	err := c.Call(ctx, uiprotocol.FuncTasksCandidateExport, args, &out)
	return out, err
}
