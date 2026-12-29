package uiclient

import (
	"context"
	"fmt"
	"strings"

	"teda/internal/uiprotocol"
)

// InteractionProposeDeliveryVerify 发起显式的交付核验提案（coding_preview 或 presales_practice）。
// 客户端必须提供合法的 DeliveryVerify.Mode；交付绑定、独立副本预览地址与客服对客正文全部由服务端从真实目标解析。
func (c *Client) InteractionProposeDeliveryVerify(ctx context.Context, args uiprotocol.InteractionProposeArgs) (uiprotocol.InteractionProposeOut, error) {
	if args.DeliveryVerify == nil {
		return uiprotocol.InteractionProposeOut{}, fmt.Errorf("delivery_verify 不能为空")
	}
	mode := strings.TrimSpace(args.DeliveryVerify.Mode)
	if !uiprotocol.IsInteractionDeliveryMode(mode) {
		return uiprotocol.InteractionProposeOut{}, fmt.Errorf("不支持的交付核验模式 %q", args.DeliveryVerify.Mode)
	}
	dv := *args.DeliveryVerify
	dv.Mode = mode
	args.DeliveryVerify = &dv
	return c.InteractionPropose(ctx, args)
}

// InteractionGetDeliveryVerifications 按目标（及可选交付 ID/版本）查询原交付态与独立外部验证态视图。
func (c *Client) InteractionGetDeliveryVerifications(ctx context.Context, args uiprotocol.InteractionGetArgs) (uiprotocol.InteractionGetOut, error) {
	if strings.TrimSpace(args.GoalID) == "" {
		return uiprotocol.InteractionGetOut{}, fmt.Errorf("查询交付验证结果时 goal_id 不能为空")
	}
	args.IncludeDeliveryVerifications = true
	return c.InteractionGet(ctx, args)
}
