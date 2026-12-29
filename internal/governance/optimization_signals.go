package governance

import (
	"slices"

	"teda/internal/uiprotocol"
)

// OptimizationSignal carries a fixed explanation key and the receipt's private locator.
type OptimizationSignal struct {
	Layer         string `json:"layer"`
	Kind          string `json:"kind"`
	Step          string `json:"step,omitempty"`
	Sequence      uint64 `json:"sequence,omitempty"`
	Receipt       string `json:"receipt,omitempty"`
	SourceBinding string `json:"source_binding,omitempty"`
}

func (s OptimizationSignal) Summary() string {
	switch s.Kind {
	case "tool_receipt_unlinked":
		return "原生工具回执缺少可核对的调用标识，检查执行适配器的回执关联。"
	case "tool_dispatch_unconfirmed":
		return "运行器未能确认工具委托结果，检查回执与停止对账流程。"
	case "step_execution_failed":
		return "本次执行步骤有失败回执，复核该步骤在同一输入下的执行路径。"
	case "required_check_missing":
		return "独立验收记录了未产生结果的必检项，检查验收覆盖和失败处理。"
	case "verification_rejected":
		return "独立验收退回了本次冻结候选，可按原验收条件复查执行与验收流程。"
	case "verification_inconclusive":
		return "独立验收无法判定本次冻结候选，检查取证和验收依赖。"
	case "route_consultation_declined":
		return "领域咨询有明确婉拒回执，复核路由规则和接手条件。"
	}
	return ""
}

// LifecycleOptimization uses the same structured runtime facts in the goal UI and L5 Watch.
func LifecycleOptimization(event uiprotocol.ObservationEvent) (OptimizationSignal, bool) {
	if !validLifecycleEvent(uiprotocol.ObservationTaskRuntime, false, event) || event.Seq == 0 ||
		event.RunID == "" || event.WaitingApproval || event.WaitingBudget ||
		lifecycleValue(event.State, "cancel_requested canceled pause_requested paused") {
		return OptimizationSignal{}, false
	}
	switch {
	case event.Reason == "dispatch_unknown" && lifecycleValue(event.Action, "run_ended blocked failed"):
		return OptimizationSignal{Layer: "L1", Kind: "tool_dispatch_unconfirmed", Sequence: event.Seq}, true
	case event.Action == "failed" && event.State == "failed" &&
		lifecycleValue(event.Reason, "prepare_error run_error run_failed freeze_error"):
		return OptimizationSignal{Layer: "L2", Kind: "step_execution_failed", Sequence: event.Seq}, true
	case event.Action == "failed" && event.State == "verification_failed" && event.Reason == "verification_rejected":
		return OptimizationSignal{Layer: "L3", Kind: "verification_rejected", Sequence: event.Seq}, true
	case event.Action == "failed" && event.State == "failed" && event.Reason == "required_check_skipped":
		return OptimizationSignal{Layer: "L3", Kind: "required_check_missing", Sequence: event.Seq}, true
	case event.Action == "failed" && event.State == "failed" && lifecycleValue(event.Reason, "check_error verification_inconclusive"):
		return OptimizationSignal{Layer: "L3", Kind: "verification_inconclusive", Sequence: event.Seq}, true
	}
	return OptimizationSignal{}, false
}

type WatchOptimizationReminder struct {
	TaskID string             `json:"task_id"`
	RunID  string             `json:"run_id"`
	Signal OptimizationSignal `json:"signal"`
}

func watchOptimizationReminders(status *WatchStatus, lifecycle *WatchLifecycle) []WatchOptimizationReminder {
	if lifecycle == nil || !slices.Contains([]string{"current", "incomplete"}, lifecycle.State) {
		return nil
	}
	canceled := make(map[[2]string]bool)
	for _, event := range lifecycle.Recent {
		if event.Action == "canceled" || event.Action == "cancel_requested" || event.State == "canceled" {
			canceled[[2]string{event.TaskID, event.RunID}] = true
		}
	}
	var reminders []WatchOptimizationReminder
	seen := make(map[[3]string]bool)
	for _, event := range lifecycle.Recent {
		if lifecycle.BoundAfter != nil && event.OccurredAt.Before(*lifecycle.BoundAfter) {
			continue
		}
		identity := [2]string{event.TaskID, event.RunID}
		if canceled[identity] {
			continue
		}
		if task := status.Tasks[event.TaskID+"/"+event.RunID]; task != nil &&
			(task.Completion.Stage == "canceled" || task.Completion.SupersededAt != "") {
			continue
		}
		signal, ok := LifecycleOptimization(event)
		key := [3]string{event.TaskID, event.RunID, signal.Kind}
		if !ok || seen[key] {
			continue
		}
		seen[key] = true
		reminders = append(reminders, WatchOptimizationReminder{TaskID: event.TaskID, RunID: event.RunID, Signal: signal})
	}
	return reminders
}
