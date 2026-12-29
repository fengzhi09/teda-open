package goalbook

import (
	"fmt"
	"os"
)

// ReadWorkspaceLifecycle 从原子替换的状态快照读取事件，无需初始化存储。
// belongs 按同一快照中的任务关联核实目标归属。
func ReadWorkspaceLifecycle(baseDir, workspaceID string, afterSeq, throughSeq uint64, limit int, belongs func(goalID string, taskIDs []string) bool, opts ...Option) (LifecyclePage, error) {
	out := LifecyclePage{Events: []LifecycleEvent{}, NextSeq: afterSeq}
	if limit < 1 || limit > 1000 {
		return out, fmt.Errorf("%w: lifecycle limit", ErrInvalidInput)
	}
	dir, err := workspaceStoreDir(baseDir, workspaceID)
	if err != nil {
		return out, err
	}
	if info, err := os.Lstat(dir); err == nil && !info.IsDir() {
		return out, fmt.Errorf("%w: invalid workspace directory", ErrCorrupt)
	} else if err != nil && !os.IsNotExist(err) {
		return out, err
	}
	store := Store{dir: dir, cfg: newStoreConfig(opts)}
	state, err := store.loadState()
	if err != nil {
		return out, err
	}
	high := state.LifecycleThrough
	if throughSeq == 0 {
		throughSeq = high
	}
	if throughSeq > high || afterSeq > throughSeq {
		return out, fmt.Errorf("%w: lifecycle cursor", ErrInvalidInput)
	}
	out.ThroughSeq = throughSeq
	out.HistoryGap = state.LifecycleGap || (high == 0 && len(state.Goals) > 0)
	ownership := map[string]bool{}
	for _, event := range state.LifecycleEvents {
		if event.Seq <= afterSeq || event.Seq > throughSeq {
			continue
		}
		if len(out.Events) == limit {
			out.HasMore = true
			return out, nil
		}
		if belongs != nil {
			allowed, checked := ownership[event.GoalID]
			if !checked {
				var tasks []string
				if goal := state.goalHistory(event.GoalID); goal != nil {
					for _, link := range goal.TaskLinks {
						tasks = append(tasks, link.TaskID)
					}
					allowed = belongs(event.GoalID, tasks)
				}
				ownership[event.GoalID] = allowed
			}
			if !allowed {
				out.HistoryGap = true
				continue
			}
		}
		out.Events = append(out.Events, event)
		out.NextSeq = event.Seq
	}
	out.NextSeq = throughSeq
	return out, nil
}
