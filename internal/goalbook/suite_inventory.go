package goalbook

import (
	"cmp"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"teda/internal/resource"
)

// SuiteReference describes a persisted selection or run. It carries only identity and suite references.
type SuiteReference struct {
	GoalID        string
	GoalRevision  uint64
	GoalStatus    GoalStatus
	SuiteID       string
	SuiteRevision string
	RunID         string
	TaskID        string
	InvocationID  string
	RunStatus     string
	Superseded    bool
	Target        resource.SuiteTarget
}

// ReadWorkspaceSuiteReferences reads the atomically replaced state without provisioning a store or lock.
// It returns os.ErrNotExist when the workspace has no state file.
func ReadWorkspaceSuiteReferences(baseDir, workspaceID string, limit int, opts ...Option) ([]SuiteReference, bool, error) {
	dir, err := workspaceStoreDir(baseDir, workspaceID)
	if err != nil {
		return nil, false, err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, false, err
	}
	if !info.IsDir() {
		return nil, false, fmt.Errorf("%w: workspace directory invalid", ErrCorrupt)
	}
	if _, err := os.Lstat(filepath.Join(dir, stateFileName)); err != nil {
		return nil, false, err
	}
	store := Store{dir: dir, cfg: newStoreConfig(opts)}
	state, err := store.loadState()
	if err != nil {
		return nil, false, err
	}
	goals := make([]*Goal, 0, len(state.Goals))
	for _, goal := range state.Goals {
		goals = append(goals, goal)
	}
	slices.SortFunc(goals, func(a, b *Goal) int {
		if order := b.UpdatedAt.Compare(a.UpdatedAt); order != 0 {
			return order
		}
		return cmp.Compare(a.ID, b.ID)
	})
	var refs []SuiteReference
	for _, goal := range goals {
		for i := len(goal.Runs) - 1; i >= 0; i-- {
			run := goal.Runs[i]
			if run.SuiteID == "" && run.SuiteTarget.Pin.InstallationID == "" {
				continue
			}
			if len(refs) >= limit {
				return refs, true, nil
			}
			refs = append(refs, SuiteReference{
				GoalID: goal.ID, GoalRevision: run.GoalRevision, GoalStatus: goal.Status,
				SuiteID: run.SuiteID, SuiteRevision: run.SuiteRevision, RunID: run.RunID,
				TaskID: run.TaskID, InvocationID: run.InvocationID, RunStatus: run.Status, Target: run.SuiteTarget,
				Superseded: run.SpecRevision != 0 && run.SpecRevision != goal.SpecRevision,
			})
		}
		if goal.Suite == nil {
			continue
		}
		if len(refs) >= limit {
			return refs, true, nil
		}
		refs = append(refs, SuiteReference{
			GoalID: goal.ID, GoalRevision: goal.Suite.GoalRevision, GoalStatus: goal.Status,
			SuiteID: goal.Suite.SuiteID, SuiteRevision: goal.Suite.SuiteRevision,
		})
	}
	return refs, false, nil
}
