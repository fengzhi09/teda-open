package uiclient

import (
	"context"

	"teda/internal/uiprotocol"
)

// BoardGet 读取当前工作区隔离的议题与目标精简看板。
func (c *Client) BoardGet(ctx context.Context, args uiprotocol.BoardGetArgs) (uiprotocol.BoardOut, error) {
	var out uiprotocol.BoardOut
	if err := c.Call(ctx, uiprotocol.FuncBoardGet, args, &out); err != nil {
		return uiprotocol.BoardOut{}, err
	}
	return out, nil
}

// BoardSuggest 读取指定目标的只读套件、知识、已核验经验与工具建议；每次调用均由后台实时核验，不改动目标绑定。
func (c *Client) BoardSuggest(ctx context.Context, goalID string, dims *uiprotocol.BoardDimensions) (uiprotocol.BoardOut, error) {
	return c.BoardGet(ctx, uiprotocol.BoardGetArgs{
		GoalID:        goalID,
		SuggestSuites: true,
		Dimensions:    dims,
	})
}

// BoardApply 向后台提交一条受限的议题/目标/套件/问答命令。
// 若客户端创建时固定了 InstanceID 且入参未显式填写，则自动补齐 expected_backend_instance_id。
func (c *Client) BoardApply(ctx context.Context, args uiprotocol.BoardApplyArgs) (uiprotocol.BoardOut, error) {
	if args.ExpectedBackendInstanceID == "" && c != nil {
		args.ExpectedBackendInstanceID = c.instanceID
	}
	var out uiprotocol.BoardOut
	if err := c.Call(ctx, uiprotocol.FuncBoardApply, args, &out); err != nil {
		return uiprotocol.BoardOut{}, err
	}
	return out, nil
}

// ResumeGoalPlan 取回原目标已答问题绑定的规划回执。
func (c *Client) ResumeGoalPlan(ctx context.Context, args uiprotocol.GoalsPlanResumeArgs) (uiprotocol.GoalsPlanResumeOut, error) {
	var out uiprotocol.GoalsPlanResumeOut
	err := c.Call(ctx, uiprotocol.FuncGoalsPlanResume, args, &out)
	return out, err
}
