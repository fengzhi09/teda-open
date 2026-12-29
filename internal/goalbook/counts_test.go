package goalbook

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestReadWorkspaceGoalCounts(t *testing.T) {
	baseDir := t.TempDir()
	counts, err := ReadWorkspaceGoalCounts(baseDir, "missing")
	if err != nil || len(counts) != 0 {
		t.Fatalf("空工程统计 = %v, %v", counts, err)
	}
	if _, err := os.Stat(filepath.Join(baseDir, "missing")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("读取空工程创建了目录：%v", err)
	}

	seed := func(workspaceID string) (*Store, Topic) {
		t.Helper()
		store := openStore(t, filepath.Join(baseDir, workspaceID))
		return store, mustTopic(t, store, "topic-one", "示例议题")
	}
	store, topic := seed("project-a")
	mustGoal(t, store, "active", topic.ID, "进行中")
	completed := mustGoal(t, store, "completed", topic.ID, "完成")
	if _, _, err := store.CompleteGoal(TransitionInput{GoalID: completed.ID}); err != nil {
		t.Fatal(err)
	}
	canceled := mustGoal(t, store, "canceled", topic.ID, "取消")
	if _, _, err := store.CancelGoal(TransitionInput{GoalID: canceled.ID}); err != nil {
		t.Fatal(err)
	}
	other, otherTopic := seed("project-b")
	mustGoal(t, other, "other-active", otherTopic.ID, "另一工程")
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	dir := filepath.Join(baseDir, "project-a")
	statePath := filepath.Join(dir, stateFileName)
	before, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(dir, lockFileName)
	if err := os.Remove(lockPath); err != nil {
		t.Fatal(err)
	}
	counts, err = ReadWorkspaceGoalCounts(baseDir, "project-a")
	if want := (map[GoalStatus]int{GoalActive: 1, GoalCompleted: 1, GoalCanceled: 1}); err != nil || !reflect.DeepEqual(counts, want) {
		t.Fatalf("project-a 统计 = %v, %v", counts, err)
	}
	counts, err = ReadWorkspaceGoalCounts(baseDir, "project-b")
	if want := (map[GoalStatus]int{GoalActive: 1}); err != nil || !reflect.DeepEqual(counts, want) {
		t.Fatalf("project-b 统计 = %v, %v", counts, err)
	}
	if after, err := os.ReadFile(statePath); err != nil || !bytes.Equal(before, after) {
		t.Fatalf("只读统计改写了状态：%v", err)
	}
	if _, err := os.Stat(lockPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("只读统计创建了锁文件：%v", err)
	}
	if err := os.WriteFile(statePath, []byte("broken"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadWorkspaceGoalCounts(baseDir, "project-a"); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("损坏的目标簿应返回 ErrCorrupt，实际为 %v", err)
	}
	if _, err := ReadWorkspaceGoalCounts(baseDir, "../outside"); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("越界工作空间应返回 ErrInvalidInput，实际为 %v", err)
	}
	t.Run("reject alias", func(t *testing.T) {
		if err := os.Symlink(filepath.Join(baseDir, "project-b"), filepath.Join(baseDir, "alias")); err != nil {
			t.Skipf("不能创建测试符号链接：%v", err)
		}
		if _, err := ReadWorkspaceGoalCounts(baseDir, "alias"); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("工作空间别名应返回 ErrCorrupt，实际为 %v", err)
		}
	})
}
