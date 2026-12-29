package uiclient

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"strings"

	"teda/internal/uiprotocol"
)

func generateClientCommandID(prefix string) (string, error) {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		return "", fail(CodeTransport, "无法生成命令标识")
	}
	return prefix + "-" + hex.EncodeToString(buf), nil
}

// GoalsPreview 只读预览目标方案、预置套件可用状态、单店客服资料与可选结构化顾客条件缺口；
// 自动补齐已固定的后台实例标识，不创建任何持久对象，也不触发商品查询。
func (c *Client) GoalsPreview(ctx context.Context, args uiprotocol.GoalsPreviewArgs) (uiprotocol.GoalsPreviewOut, error) {
	if args.ExpectedBackendInstanceID == "" && c != nil {
		args.ExpectedBackendInstanceID = c.instanceID
	}
	var out uiprotocol.GoalsPreviewOut
	if err := c.Call(ctx, uiprotocol.FuncGoalsPreview, args, &out); err != nil {
		return uiprotocol.GoalsPreviewOut{}, err
	}
	return out, nil
}

// GoalsStart 在用户明确确认后创建或复用持久 Topic/Goal 并启动已授权套件；
// 若调用方未显式指定 CommandID，客户端自动生成唯一命令标识，无需用户手填。
func (c *Client) GoalsStart(ctx context.Context, args uiprotocol.GoalsStartArgs) (uiprotocol.GoalsStartOut, error) {
	if args.ExpectedBackendInstanceID == "" && c != nil {
		args.ExpectedBackendInstanceID = c.instanceID
	}
	if strings.TrimSpace(args.CommandID) == "" {
		cmdID, err := generateClientCommandID("cs-start")
		if err != nil {
			return uiprotocol.GoalsStartOut{}, err
		}
		args.CommandID = cmdID
	}
	var out uiprotocol.GoalsStartOut
	if err := c.Call(ctx, uiprotocol.FuncGoalsStart, args, &out); err != nil {
		return uiprotocol.GoalsStartOut{}, err
	}
	return out, nil
}

// PresalesAnswerAndContinue 回答当前目标的客服待答问题并在同一原目标原地续跑（评分题与取消绝不自动重跑或外发）；
// 若未传 CommandID 则自动生成，不要求用户手填命令标识。
func (c *Client) PresalesAnswerAndContinue(ctx context.Context, args uiprotocol.BoardApplyArgs) (uiprotocol.BoardOut, error) {
	args.Action = uiprotocol.BoardActionAnswerQuestion
	args.ContinuePresales = true
	if strings.TrimSpace(args.CommandID) == "" {
		cmdID, err := generateClientCommandID("cs-ans")
		if err != nil {
			return uiprotocol.BoardOut{}, err
		}
		args.CommandID = cmdID
	}
	return c.BoardApply(ctx, args)
}

// PresalesReopen 在待审或评分后于同一原目标显式重开，保留原目标 ID 与全部历史交付、依据及评分；
// 若未传 CommandID 则自动生成，不要求用户手填命令标识。
func (c *Client) PresalesReopen(ctx context.Context, args uiprotocol.BoardApplyArgs) (uiprotocol.BoardOut, error) {
	args.Action = uiprotocol.BoardActionReopenGoal
	if strings.TrimSpace(args.CommandID) == "" {
		cmdID, err := generateClientCommandID("cs-reopen")
		if err != nil {
			return uiprotocol.BoardOut{}, err
		}
		args.CommandID = cmdID
	}
	return c.BoardApply(ctx, args)
}

// PresalesVerifyDelivery 在展示或使用待审草稿前实时复核价格、库存、修订、时效与授权；
// 失效时自动撤回旧稿并返回结构化冲突明细。若未传 CommandID 则自动生成。
func (c *Client) PresalesVerifyDelivery(ctx context.Context, args uiprotocol.BoardApplyArgs) (uiprotocol.BoardOut, error) {
	args.Action = uiprotocol.BoardActionVerifyDelivery
	if strings.TrimSpace(args.CommandID) == "" {
		cmdID, err := generateClientCommandID("cs-verify")
		if err != nil {
			return uiprotocol.BoardOut{}, err
		}
		args.CommandID = cmdID
	}
	return c.BoardApply(ctx, args)
}
