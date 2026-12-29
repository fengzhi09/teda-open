package uiclient

import (
	"context"

	"teda/internal/uiprotocol"
)

// ChatSend 向后台发送一条对话消息或草稿待答问题的结构化答复/取消。
// 若客户端创建时固定了 InstanceID 且入参未显式填写，则自动补齐 expected_backend_instance_id。
// SupportsDraftQuestion 保持由调用方显式声明，本方法不自动开启。
func (c *Client) ChatSend(ctx context.Context, args uiprotocol.ChatSendArgs) (uiprotocol.ChatOut, error) {
	if args.ExpectedBackendInstanceID == "" && c != nil {
		args.ExpectedBackendInstanceID = c.instanceID
	}
	var out uiprotocol.ChatOut
	if err := c.Call(ctx, uiprotocol.FuncChatSend, args, &out); err != nil {
		return uiprotocol.ChatOut{}, err
	}
	return out, nil
}

// ChatGet 读取指定对话的当前有界快照（只读，不触发模型请求）。
// 仅当调用方显式设置 args.SupportsDraftQuestion=true 时，后台才投影 ChatOut.DraftQuestion。
func (c *Client) ChatGet(ctx context.Context, args uiprotocol.ChatGetArgs) (uiprotocol.ChatOut, error) {
	var out uiprotocol.ChatOut
	if err := c.Call(ctx, uiprotocol.FuncChatGet, args, &out); err != nil {
		return uiprotocol.ChatOut{}, err
	}
	return out, nil
}

// ChatCancel 请求中断指定对话的当前在途轮次；若固定了 InstanceID 且未显式填写则自动补齐。
func (c *Client) ChatCancel(ctx context.Context, args uiprotocol.ChatCancelArgs) (uiprotocol.ChatOut, error) {
	if args.ExpectedBackendInstanceID == "" && c != nil {
		args.ExpectedBackendInstanceID = c.instanceID
	}
	var out uiprotocol.ChatOut
	if err := c.Call(ctx, uiprotocol.FuncChatCancel, args, &out); err != nil {
		return uiprotocol.ChatOut{}, err
	}
	return out, nil
}

// ChatClose 关闭指定对话及其基础 Agent 进程；若固定了 InstanceID 且未显式填写则自动补齐。
func (c *Client) ChatClose(ctx context.Context, args uiprotocol.ChatCloseArgs) (uiprotocol.ChatCloseOut, error) {
	if args.ExpectedBackendInstanceID == "" && c != nil {
		args.ExpectedBackendInstanceID = c.instanceID
	}
	var out uiprotocol.ChatCloseOut
	if err := c.Call(ctx, uiprotocol.FuncChatClose, args, &out); err != nil {
		return uiprotocol.ChatCloseOut{}, err
	}
	return out, nil
}
