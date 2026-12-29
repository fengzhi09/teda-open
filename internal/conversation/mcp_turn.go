package conversation

import (
	"context"
	"teda/internal/l3model"
)

// MCPTurn 由受信宿主按当前目标提供，不能从聊天指令或持久化会话中构造。
// 只有命中或需要说明失败时才同步回调 deliver。未命中时保留普通流式对话。
type MCPTurn func(ctx context.Context, deliver func(answer, failure string, usage l3model.Usage)) l3model.Usage

func AddModelUsage(dst *l3model.Usage, src l3model.Usage) {
	if dst.Model == "" {
		dst.Model = src.Model
	}
	dst.PromptTokens += src.PromptTokens
	dst.CompletionTokens += src.CompletionTokens
	dst.TotalTokens += src.TotalTokens
	dst.ElapsedMS += src.ElapsedMS
}

// 只在宿主完成最终核权时一次性交付。外部资料不经动作、提议解析器，也不写入后续模型历史。
func (c *Conversation) consultMCP(ctx context.Context, turn MCPTurn) (l3model.Usage, bool) {
	handled := false
	usage := turn(ctx, func(answer, failure string, u l3model.Usage) {
		handled = true
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.stage == StageClosed {
			return
		}
		c.lastUsage = cloneUsage(&u)
		switch {
		case c.cancelFiredLocked():
			c.cancelLocked(cancelConfirmedMsg)
		case ctx.Err() != nil:
			c.failLocked("本轮已中止，未交付本机工具结果。")
		case failure != "":
			c.failLocked(failure)
		case answer == "" || len(answer) > MaxTurnBytes || c.bytes+len(answer) > MaxTextBytes-reserveBytes || len(c.entries) >= MaxEntries-1:
			c.failLocked("本机工具答复缺失或已超出对话容量。")
		default:
			c.appendLocked("assistant", answer, false)
			c.resetOfferStateLocked()
			c.flushPendingDetailsLocked()
			c.clearActivityLocked()
			c.stage = StageIdle
		}
	})
	return usage, handled
}
