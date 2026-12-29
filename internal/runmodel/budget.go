package runmodel

import (
	"fmt"
	"time"
)

// BudgetBindScope 标明用户预算策略的绑定范围。
// 空值在任务级配置中按 BudgetBindTask 处理；BudgetBindRun 仅绑定同一运行并在运行结束后失效；
// BudgetBindNextStep 暂存到该任务下一个安全步骤边界或下一次派发时生效，不打断当前在途步骤。
type BudgetBindScope string

const (
	BudgetBindTask     BudgetBindScope = "task"
	BudgetBindRun      BudgetBindScope = "run"
	BudgetBindNextStep BudgetBindScope = "next_step"
)

// Known 报告绑定范围是否属于封闭集合。
func (s BudgetBindScope) Known() bool {
	return oneOf(s, BudgetBindTask, BudgetBindRun, BudgetBindNextStep)
}

// BudgetAction 是用户对一条待处理预算提醒的封闭决定集合。
// 决定只影响预算提醒与受控暂停/停止，绝不代答业务审批、不隐式切换模型、不启动新目标。
type BudgetAction string

const (
	BudgetActionContinue BudgetAction = "continue"
	BudgetActionExtend   BudgetAction = "extend"
	BudgetActionPause    BudgetAction = "pause"
	BudgetActionStop     BudgetAction = "stop"
)

// Known 报告预算决定动作是否属于封闭集合。
func (a BudgetAction) Known() bool {
	return oneOf(a, BudgetActionContinue, BudgetActionExtend, BudgetActionPause, BudgetActionStop)
}

// BudgetPolicy 是任务级 opt-in 参考费用与时间提醒策略。
//
// 默认零值（Enabled == false）不强加任何步数、金额或时间限制。
// 费用提醒按同币种原始合计、单位百万分之一货币单位计，仅作参考价提醒而非扣款；
// 未知用量或跨币种不得按零元自动免提醒。时间字段分别区分单次调用超时、无进展时长、
// 累计墙钟时长与目标截止时间，零值均表示不限制。
type BudgetPolicy struct {
	Enabled                 bool            `json:"enabled"`
	Scope                   BudgetBindScope `json:"scope,omitempty"`
	CostEnabled             bool            `json:"cost_enabled,omitempty"`
	Currency                string          `json:"currency,omitempty"`
	CostLimitMicros         int64           `json:"cost_limit_micros,omitempty"`
	CallTimeout             time.Duration   `json:"call_timeout,omitempty"`
	IdleTimeout             time.Duration   `json:"idle_timeout,omitempty"`
	MaxCumulative           time.Duration   `json:"max_cumulative,omitempty"`
	Deadline                *time.Time      `json:"deadline,omitempty"`
	StopInFlightOnTimeLimit bool            `json:"stop_in_flight_on_time_limit,omitempty"`
}

// Validate 校验预算策略边界：拒绝未知绑定范围、非法币种、负阈值、负时长与零值截止时间。
func (p BudgetPolicy) Validate() error {
	if p.Scope != "" && !p.Scope.Known() {
		return fmt.Errorf("%w: unknown budget bind scope %q", ErrInvalid, p.Scope)
	}
	if p.Currency != "" && p.Currency != "USD" && p.Currency != "CNY" {
		return fmt.Errorf("%w: unsupported budget currency %q", ErrInvalid, p.Currency)
	}
	if p.CostLimitMicros < 0 {
		return fmt.Errorf("%w: budget cost_limit_micros must not be negative", ErrInvalid)
	}
	if p.CostEnabled && p.Currency == "" {
		return fmt.Errorf("%w: budget cost reminder requires currency USD or CNY", ErrInvalid)
	}
	if p.CallTimeout < 0 || p.IdleTimeout < 0 || p.MaxCumulative < 0 {
		return fmt.Errorf("%w: budget durations must not be negative", ErrInvalid)
	}
	if p.Deadline != nil && p.Deadline.IsZero() {
		return fmt.Errorf("%w: budget deadline must not be zero", ErrInvalid)
	}
	return nil
}

// HasLimits 报告已启用的预算策略是否显式选择了至少一项费用或时间提醒。
func (p BudgetPolicy) HasLimits() bool {
	if !p.Enabled {
		return false
	}
	return p.CostEnabled || p.CallTimeout > 0 || p.IdleTimeout > 0 || p.MaxCumulative > 0 || p.Deadline != nil
}

// Clone 深拷贝 BudgetPolicy（包含 Deadline 时间指针）。
func (p *BudgetPolicy) Clone() *BudgetPolicy {
	if p == nil {
		return nil
	}
	cp := *p
	if p.Deadline != nil {
		d := *p.Deadline
		cp.Deadline = &d
	}
	return &cp
}
