package uiclient

import (
	"context"

	"teda/internal/uiprotocol"
)

func callPresales[Out any](c *Client, ctx context.Context, funcName string, args any) (Out, error) {
	var out Out
	if err := c.Call(ctx, funcName, args, &out); err != nil {
		var zero Out
		return zero, err
	}
	return out, nil
}

// PresalesStatus 查询当前工作空间单店客服资料的实时接入状态、受控根目录与缺口（只读）。
func (c *Client) PresalesStatus(ctx context.Context, args uiprotocol.PresalesStatusArgs) (uiprotocol.PresalesStatusOut, error) {
	if args.ExpectedBackendInstanceID == "" && c != nil {
		args.ExpectedBackendInstanceID = c.instanceID
	}
	return callPresales[uiprotocol.PresalesStatusOut](c, ctx, uiprotocol.FuncPresalesStatus, args)
}

// PresalesCurrent 实时重检并返回指定店铺/团队或当前活动单店资料的生效版本摘要（只读，不回退演示）。
func (c *Client) PresalesCurrent(ctx context.Context, args uiprotocol.PresalesCurrentArgs) (uiprotocol.PresalesCurrentOut, error) {
	if args.ExpectedBackendInstanceID == "" && c != nil {
		args.ExpectedBackendInstanceID = c.instanceID
	}
	return callPresales[uiprotocol.PresalesCurrentOut](c, ctx, uiprotocol.FuncPresalesCurrent, args)
}

// PresalesPreflight 对本工程受信子目录内的单店资料执行只读预检，不改变生效资料。
func (c *Client) PresalesPreflight(ctx context.Context, args uiprotocol.PresalesPreflightArgs) (uiprotocol.PresalesPreflightOut, error) {
	if args.ExpectedBackendInstanceID == "" && c != nil {
		args.ExpectedBackendInstanceID = c.instanceID
	}
	return callPresales[uiprotocol.PresalesPreflightOut](c, ctx, uiprotocol.FuncPresalesPreflight, args)
}

// PresalesPublish 在用户显式确认真实主体、工作区、店铺、团队、版本与预检摘要后原子发布单店资料。
func (c *Client) PresalesPublish(ctx context.Context, args uiprotocol.PresalesPublishArgs) (uiprotocol.PresalesPublishOut, error) {
	if args.ExpectedBackendInstanceID == "" && c != nil {
		args.ExpectedBackendInstanceID = c.instanceID
	}
	return callPresales[uiprotocol.PresalesPublishOut](c, ctx, uiprotocol.FuncPresalesPublish, args)
}

// PresalesRevoke 在用户显式确认真实主体、工作区、店铺、团队、版本与源摘要后立即撤销单店资料授权。
func (c *Client) PresalesRevoke(ctx context.Context, args uiprotocol.PresalesRevokeArgs) (uiprotocol.PresalesRevokeOut, error) {
	if args.ExpectedBackendInstanceID == "" && c != nil {
		args.ExpectedBackendInstanceID = c.instanceID
	}
	return callPresales[uiprotocol.PresalesRevokeOut](c, ctx, uiprotocol.FuncPresalesRevoke, args)
}

// PresalesSelect 在用户显式确认后切换工作空间的活动资料来源（正式单店、合成演示演练或清空选择）。
func (c *Client) PresalesSelect(ctx context.Context, args uiprotocol.PresalesSelectArgs) (uiprotocol.PresalesSelectOut, error) {
	if args.ExpectedBackendInstanceID == "" && c != nil {
		args.ExpectedBackendInstanceID = c.instanceID
	}
	return callPresales[uiprotocol.PresalesSelectOut](c, ctx, uiprotocol.FuncPresalesSelect, args)
}
