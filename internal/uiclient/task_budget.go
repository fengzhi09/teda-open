package uiclient

import (
	"context"

	"teda/internal/uiprotocol"
)

func callTaskBudget[Out any](c *Client, ctx context.Context, funcName string, args any) (Out, error) {
	var out Out
	if err := c.Call(ctx, funcName, args, &out); err != nil {
		var zero Out
		return zero, err
	}
	return out, nil
}

// TaskBudgetPrefsGet 查询受管后台任务的全局默认预算偏好（含全局小额免提醒）及参考单价缺项。
func (c *Client) TaskBudgetPrefsGet(ctx context.Context, args uiprotocol.TaskBudgetPrefsGetArgs) (uiprotocol.TaskBudgetPrefsOut, error) {
	return callTaskBudget[uiprotocol.TaskBudgetPrefsOut](c, ctx, uiprotocol.FuncTaskBudgetPrefsGet, args)
}

// TaskBudgetPrefsSet 按乐观修订显式更新受管后台任务的全局默认预算偏好（与单轮对话预算独立）。
func (c *Client) TaskBudgetPrefsSet(ctx context.Context, args uiprotocol.TaskBudgetPrefsSetArgs) (uiprotocol.TaskBudgetPrefsOut, error) {
	if args.ExpectedBackendInstanceID == "" && c != nil {
		args.ExpectedBackendInstanceID = c.instanceID
	}
	return callTaskBudget[uiprotocol.TaskBudgetPrefsOut](c, ctx, uiprotocol.FuncTaskBudgetPrefsSet, args)
}

// TaskBudgetGet 查询在途/已有任务或准备启动任务的参考费用（按币种）、可信用量、时间与事件、策略、待处理告警和允许决定。
func (c *Client) TaskBudgetGet(ctx context.Context, args uiprotocol.TaskBudgetGetArgs) (uiprotocol.TaskBudgetGetOut, error) {
	return callTaskBudget[uiprotocol.TaskBudgetGetOut](c, ctx, uiprotocol.FuncTaskBudgetGet, args)
}

// TaskBudgetCheck 对活跃受管任务触发一次即时预算检查，不刷新无进展计时器。
func (c *Client) TaskBudgetCheck(ctx context.Context, args uiprotocol.TaskBudgetCheckArgs) (uiprotocol.TaskBudgetGetOut, error) {
	return callTaskBudget[uiprotocol.TaskBudgetGetOut](c, ctx, uiprotocol.FuncTaskBudgetCheck, args)
}

// TaskBudgetPolicy 按 command_id 幂等更新受管任务的预算策略覆盖（task / run / next_step）。
func (c *Client) TaskBudgetPolicy(ctx context.Context, args uiprotocol.TaskBudgetPolicyArgs) (uiprotocol.TaskDetailOut, error) {
	if args.ExpectedBackendInstanceID == "" && c != nil {
		args.ExpectedBackendInstanceID = c.instanceID
	}
	return callTaskBudget[uiprotocol.TaskDetailOut](c, ctx, uiprotocol.FuncTaskBudgetPolicy, args)
}

// TaskBudgetResolve 按 command_id 与告警五元组绑定提交用户对当前待处理预算告警的显式决定。
func (c *Client) TaskBudgetResolve(ctx context.Context, args uiprotocol.TaskBudgetResolveArgs) (uiprotocol.TaskDetailOut, error) {
	if args.ExpectedBackendInstanceID == "" && c != nil {
		args.ExpectedBackendInstanceID = c.instanceID
	}
	return callTaskBudget[uiprotocol.TaskDetailOut](c, ctx, uiprotocol.FuncTaskBudgetResolve, args)
}
