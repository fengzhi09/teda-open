package projectref

import (
	"context"
	"fmt"
	"sort"

	"teda/internal/filelock"
)

// RecordsByGoal 返回指定目标在当前作用域内的全部记录，按代次与 ID 排序；只读，不改变状态。
func (s *Store) RecordsByGoal(ctx context.Context, scope Scope, goalID string) ([]Record, error) {
	if !scope.valid() || !text(goalID) {
		return nil, ErrInvalid
	}
	statePath, lockPath, err := s.paths(scope)
	if err != nil {
		return nil, err
	}
	lock, err := filelock.AcquireExclusive(ctx, lockPath)
	if err != nil {
		return nil, fmt.Errorf("projectref: lock: %w", err)
	}
	defer lock.Close()
	st, err := readState(statePath, scope)
	if err != nil {
		return nil, err
	}
	out := make([]Record, 0)
	for _, rec := range st.Records {
		if rec.Target.GoalID == goalID {
			out = append(out, *rec)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Generation != out[j].Generation {
			return out[i].Generation < out[j].Generation
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

// NextGeneration 返回当前作用域下一份新记录应使用的代次；并发提交仍由 Propose 的代次校验裁决。
func (s *Store) NextGeneration(ctx context.Context, scope Scope) (uint64, error) {
	if !scope.valid() {
		return 0, ErrInvalid
	}
	statePath, lockPath, err := s.paths(scope)
	if err != nil {
		return 0, err
	}
	lock, err := filelock.AcquireExclusive(ctx, lockPath)
	if err != nil {
		return 0, fmt.Errorf("projectref: lock: %w", err)
	}
	defer lock.Close()
	st, err := readState(statePath, scope)
	if err != nil {
		return 0, err
	}
	return st.MaxGeneration + 1, nil
}
