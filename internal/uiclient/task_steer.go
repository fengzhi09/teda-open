package uiclient

import (
	"context"

	"teda/internal/uiprotocol"
)

func callTaskSteer[Out any](c *Client, ctx context.Context, funcName string, args any) (Out, error) {
	var out Out
	if err := c.Call(ctx, funcName, args, &out); err != nil {
		var zero Out
		return zero, err
	}
	return out, nil
}

// TasksSteerPreview 只读预览长任务补充要求与/或调整允许模型档位的结构化差异、生效时机、安全点与费用影响。
func (c *Client) TasksSteerPreview(ctx context.Context, args uiprotocol.TasksSteerPreviewArgs) (uiprotocol.TasksSteerPreviewOut, error) {
	return callTaskSteer[uiprotocol.TasksSteerPreviewOut](c, ctx, uiprotocol.FuncTasksSteerPreview, args)
}

// TasksSteerConfirm 按 command_id 与预览摘要确认并持久化长任务调整；未填写实例标识时自动绑定当前客户端实例。
func (c *Client) TasksSteerConfirm(ctx context.Context, args uiprotocol.TasksSteerConfirmArgs) (uiprotocol.TaskDetailOut, error) {
	if args.ExpectedBackendInstanceID == "" && c != nil {
		args.ExpectedBackendInstanceID = c.instanceID
	}
	return callTaskSteer[uiprotocol.TaskDetailOut](c, ctx, uiprotocol.FuncTasksSteerConfirm, args)
}

// TasksSteerEdit 按 command_id 与 steer_id 幂等编辑尚未生效（pending）的调整请求。
func (c *Client) TasksSteerEdit(ctx context.Context, args uiprotocol.TasksSteerEditArgs) (uiprotocol.TaskDetailOut, error) {
	if args.ExpectedBackendInstanceID == "" && c != nil {
		args.ExpectedBackendInstanceID = c.instanceID
	}
	return callTaskSteer[uiprotocol.TaskDetailOut](c, ctx, uiprotocol.FuncTasksSteerEdit, args)
}

// TasksSteerCancel 按 command_id 与 steer_id 幂等取消尚未生效（pending）的调整请求。
func (c *Client) TasksSteerCancel(ctx context.Context, args uiprotocol.TasksSteerCancelArgs) (uiprotocol.TaskDetailOut, error) {
	if args.ExpectedBackendInstanceID == "" && c != nil {
		args.ExpectedBackendInstanceID = c.instanceID
	}
	return callTaskSteer[uiprotocol.TaskDetailOut](c, ctx, uiprotocol.FuncTasksSteerCancel, args)
}

// TasksSteerReview 对处于待人工复核阶段的同一冻结候选执行补充断言复验或显式人工核准/驳回（绝不重复运行 L2）。
func (c *Client) TasksSteerReview(ctx context.Context, args uiprotocol.TasksSteerReviewArgs) (uiprotocol.TaskDetailOut, error) {
	if args.ExpectedBackendInstanceID == "" && c != nil {
		args.ExpectedBackendInstanceID = c.instanceID
	}
	return callTaskSteer[uiprotocol.TaskDetailOut](c, ctx, uiprotocol.FuncTasksSteerReview, args)
}
