package suiterun

import (
	"strings"

	"teda/internal/goalbook"
)

// Usage 是本地工作区用量汇总，纯本地计数，绝不扣款。
type Usage struct {
	HeldSuites      int
	SuccessfulCalls int
}

// ComputeUsage 为未启用账本的本机界面估算不同套件绑定数与不同成功业务调用数。
// 失败、取消、运行中、被拒、取文与提问均不计入 SuccessfulCalls；重复确认不会翻倍。
func ComputeUsage(goals []goalbook.Goal, validSuite func(id, rev string) bool) Usage {
	held := make(map[string]struct{})
	succeeded := make(map[string]struct{})
	for _, g := range goals {
		if g.Suite != nil && g.Status != goalbook.GoalCanceled {
			sid, srev := strings.TrimSpace(g.Suite.SuiteID), strings.TrimSpace(g.Suite.SuiteRevision)
			if sid != "" && (validSuite == nil || validSuite(sid, srev)) {
				held[sid] = struct{}{}
			}
		}
		linkInvocations := make(map[string]string, len(g.TaskLinks))
		for _, link := range g.TaskLinks {
			if link.TaskID != "" && link.InvocationID != "" {
				linkInvocations[link.TaskID] = link.InvocationID
			}
		}
		for _, r := range g.Runs {
			if r.Status != "succeeded" {
				continue
			}
			key := strings.TrimSpace(r.InvocationID)
			if key == "" {
				key = linkInvocations[r.TaskID]
			}
			if key != "" {
				succeeded[key] = struct{}{}
			}
		}
	}
	return Usage{HeldSuites: len(held), SuccessfulCalls: len(succeeded)}
}
