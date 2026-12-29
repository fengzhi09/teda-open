package runmodel

// SteerApplyMode 描述长任务调整的提交生效模式。
type SteerApplyMode string

const (
	// SteerApplySafePoint 在下一个安全点生效（运行中待安全点交接；暂停普通任务在 Resume 时生效；暂停编程重规划任务保持暂存）。
	SteerApplySafePoint SteerApplyMode = "safe_point"
	// SteerApplyReplanDispatch 在暂停的编码套件任务上立即确认并作为新运行重派发，绝不当作检查点恢复。
	SteerApplyReplanDispatch SteerApplyMode = "replan_dispatch"
)

// Known 报告提交生效模式是否属于封闭集合。
func (m SteerApplyMode) Known() bool {
	return oneOf(m, SteerApplySafePoint, SteerApplyReplanDispatch)
}

// SteerStatus 是单条调整记录的封闭生命周期状态。
type SteerStatus string

const (
	SteerStatusPending     SteerStatus = "pending"
	SteerStatusApplied     SteerStatus = "applied"
	SteerStatusCanceled    SteerStatus = "canceled"
	SteerStatusInterrupted SteerStatus = "interrupted"
)

// Known 报告调整状态是否属于封闭集合。
func (s SteerStatus) Known() bool {
	return oneOf(s, SteerStatusPending, SteerStatusApplied, SteerStatusCanceled, SteerStatusInterrupted)
}

// SteerDispatchKind 描述调整生效时的派发语义，严格区分检查点继续与重规划新运行。
type SteerDispatchKind string

const (
	SteerDispatchContinueFromCheckpoint SteerDispatchKind = "continue_from_checkpoint"
	SteerDispatchSafePointHandoff       SteerDispatchKind = "safe_point_handoff"
	SteerDispatchReplanNewRun           SteerDispatchKind = "replan_new_run"
)

// Known 报告派发语义是否属于封闭集合。
func (k SteerDispatchKind) Known() bool {
	return oneOf(k, SteerDispatchContinueFromCheckpoint, SteerDispatchSafePointHandoff, SteerDispatchReplanNewRun)
}
