package backend

import (
	"fmt"
	"time"

	"teda/internal/runmodel"
	"teda/internal/taskruntime"
	"teda/internal/uiprotocol"
)

func stampPtr(t *time.Time) string {
	if t == nil || t.IsZero() {
		return ""
	}
	return stamp(*t)
}

// projectRunSubagents 将运行时记录的结构化子运行状态投影为面向 TUI/Web 的只读核对视图与汇总，
// 仅保留脱敏后的公开核对字段，绝不暴露密钥、完整命令行、模型推理或宿主路径。
func projectRunSubagents(list []runmodel.SubagentState, stage taskruntime.Stage, sourceRoot, wsRoot string) ([]uiprotocol.TaskSubagentOut, *uiprotocol.TaskSubagentSummaryOut) {
	if len(list) == 0 {
		return nil, nil
	}
	items := make([]uiprotocol.TaskSubagentOut, 0, len(list))
	sum := &uiprotocol.TaskSubagentSummaryOut{}
	for _, sa := range list {
		item := uiprotocol.TaskSubagentOut{
			GoalID:              sa.GoalID,
			TaskID:              string(sa.Task),
			ParentRun:           string(sa.ParentRun),
			GrantEpoch:          sa.GrantEpoch,
			LaunchIdentity:      sa.LaunchIdentity,
			RootSession:         sa.RootSession,
			SessionID:           sa.SessionID,
			ParentSessionID:     sa.ParentSessionID,
			Depth:               sa.Depth,
			Title:               sanitizeUsageText(sa.Title, sourceRoot, wsRoot),
			Lifecycle:           string(sa.Lifecycle),
			StopReason:          sanitizeUsageText(sa.StopReason, sourceRoot, wsRoot),
			Observable:          sa.Observable,
			Cancelable:          sa.Cancelable,
			ControlMode:         string(sa.ControlMode),
			CancelScope:         sa.CancelScope,
			InheritedDeadlineAt: stampPtr(sa.InheritedDeadlineAt),
			InheritedBudgetRef:  sa.InheritedBudgetRef,
			CancelState:         string(sa.CancelState),
			CancelAttempts:      sa.CancelAttempts,
			CancelRequestedAt:   stampPtr(sa.CancelRequestedAt),
			ReconcileState:      string(sa.ReconcileState),
			ContainerState:      string(sa.ContainerState),
			ReconcileDetail:     sanitizeUsageText(sa.ReconcileDetail, sourceRoot, wsRoot),
			FirstSeenAt:         stamp(sa.FirstSeenAt),
			UpdatedAt:           stamp(sa.UpdatedAt),
		}
		items = append(items, item)

		sum.Total++
		if sa.Cancelable {
			sum.Cancelable++
		} else {
			sum.ObservedOnly++
		}
		switch sa.CancelState {
		case runmodel.SubagentCancelRequested:
			sum.CancelRequested++
		case runmodel.SubagentCancelConfirmed:
			sum.CancelConfirmed++
		case runmodel.SubagentCancelSendFailed:
			sum.CancelFailed++
		}
		switch sa.ReconcileState {
		case runmodel.SubagentReconcileActive:
			if !sa.Lifecycle.Terminated() {
				sum.Active++
			}
		case runmodel.SubagentReconcileTerminated:
			sum.Terminated++
		case runmodel.SubagentReconcileUnconfirmed:
			sum.Unconfirmed++
		}
	}
	sum.BlocksRedispatch = sum.Unconfirmed > 0 || stage == taskruntime.StageReconciling
	sum.ControlNote = formatSubagentControlNote(sum)
	return items, sum
}

func formatSubagentControlNote(sum *uiprotocol.TaskSubagentSummaryOut) string {
	if sum == nil || sum.Total == 0 {
		return ""
	}
	if sum.Unconfirmed > 0 {
		return fmt.Sprintf("存在 %d 个未确认子运行（总计 %d 个，其中 %d 个仅观察/不可单独取消），请核对执行容器回收结果后再重新派发。",
			sum.Unconfirmed, sum.Total, sum.ObservedOnly)
	}
	switch {
	case sum.ObservedOnly > 0 && sum.Cancelable == 0:
		return fmt.Sprintf("当前 %d 个原生子运行仅支持观察，不可单独取消，仅可随托管任务或执行容器整体停止核对。", sum.ObservedOnly)
	case sum.Cancelable > 0 && sum.ObservedOnly > 0:
		return fmt.Sprintf("共 %d 个原生子运行：%d 个支持随托管任务逐个取消，%d 个仅观察/不可单独取消（随执行容器回收核对）。",
			sum.Total, sum.Cancelable, sum.ObservedOnly)
	default:
		return fmt.Sprintf("共 %d 个原生子运行均支持随托管任务停止逐个取消，并结合执行容器回收核对结果。", sum.Total)
	}
}

func cloneTaskSubagentSummary(s *uiprotocol.TaskSubagentSummaryOut) *uiprotocol.TaskSubagentSummaryOut {
	if s == nil {
		return nil
	}
	cp := *s
	return &cp
}

func currentRunSubagentSummary(v taskruntime.TaskView) *uiprotocol.TaskSubagentSummaryOut {
	cur := currentTaskRun(v)
	if cur == nil || len(cur.Subagents) == 0 {
		return nil
	}
	_, sum := projectRunSubagents(cur.Subagents, v.Stage, v.SourceRoot, cur.WorkspaceRoot)
	return sum
}
