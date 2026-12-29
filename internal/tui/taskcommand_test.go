package tui

import (
	"testing"

	"teda/internal/uiclient"
)

// lostReply 让当前在途命令以“没有可用答复”返回，等价于超时或断线：不知道后台是否接受。
func lostReply(t *testing.T, m *model) {
	t.Helper()
	p := m.tasks.pending
	if p.phase != commandSubmitting {
		t.Fatalf("应先处于提交中，实际 %d", p.phase)
	}
	drain(t, m, m.applyTaskCommand(taskCommandMsg{gen: m.tasks.gen, commandID: p.commandID,
		commandGen: p.gen, action: p.action,
		err: &uiclient.Error{Code: uiclient.CodeTimeout, Message: "等待后台响应超时"}}))
}

// 快速两次 Enter 只产生一个 HTTP 请求；回执到达前再按也不发。

// 迟到的其它命令回执不得结算当前槽。

// 确认后修改表单不影响已冻结的参数。

// 超时后保留同编号同参数；核对时不换编号、不改快照。

// 发送前后的 Esc 文案不同：已发送不能说成未发送或已撤销。

// 后台实例变化后不自动改绑重发，旧编号退役。

// 轮询慢时不重叠：查询槽被占用时 tick 只续约，不再发第二个事件请求。

// 重叠页按 Seq 去重，游标与修订不回退。

// 切任务后旧任务的回执不写入新任务。

// 提交中按 q 或 Ctrl+C 退出只结束界面，不向后台发取消。

// 活动阶段覆盖后台实际使用的阶段。
