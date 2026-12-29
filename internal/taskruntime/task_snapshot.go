package taskruntime

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// ReadOnlyTaskStateMaxBytes 与宿主任务运行时保存的状态快照边界一致：128 MiB。
const ReadOnlyTaskStateMaxBytes = 128 << 20

var (
	// ErrTaskSnapshotNotFound 表示受信私有快照不存在或其中没有指定任务。
	ErrTaskSnapshotNotFound = errors.New("taskruntime: task not found in persisted snapshot")
	// ErrTaskSnapshotUnsafe 表示快照目录、文件、权限或读取边界不受信。
	ErrTaskSnapshotUnsafe = errors.New("taskruntime: persisted task snapshot is not trusted")
	taskSnapshotIDPattern = regexp.MustCompile(`^t-[0-9a-f]{16}$`)
)

// TaskSnapshot 是闭环冷路径只读任务快照的最小投影：只含任务标识、修订与源根。
// 不暴露原始状态文件内容或其它任务。
type TaskSnapshot struct {
	TaskID        string
	Revision      uint64
	WorkspaceRoot string
}

// ReadTaskSnapshot 只读校验已存在的私有 runtime 目录及其中的 state.json，返回指定任务的
// 任务 ID、修订与 Spec.Workspace.Root。它不启动 Runtime、不迁移、不获取写锁、不重放，
// 也不创建任何文件；读取使用固定文件句柄与 128 MiB 严格上限，不沿用运行时迁移的 oversized 放宽。
func ReadTaskSnapshot(runtimeDir, taskID string) (TaskSnapshot, error) {
	var snap TaskSnapshot
	if !taskSnapshotIDPattern.MatchString(taskID) {
		return snap, fmt.Errorf("%w: invalid task id", ErrInvalid)
	}
	if strings.TrimSpace(runtimeDir) == "" || !filepath.IsAbs(runtimeDir) {
		return snap, fmt.Errorf("%w: runtime dir must be absolute", ErrInvalid)
	}
	runtimeDir = filepath.Clean(runtimeDir)
	dirInfo, err := os.Lstat(runtimeDir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return snap, ErrTaskSnapshotNotFound
		}
		return snap, fmt.Errorf("%w: stat runtime dir: %v", ErrTaskSnapshotUnsafe, err)
	}
	if !snapshotDirTrusted(dirInfo) {
		return snap, fmt.Errorf("%w: runtime dir must be a private real directory", ErrTaskSnapshotUnsafe)
	}
	statePath := filepath.Join(runtimeDir, stateFile)
	info, err := os.Lstat(statePath)
	if errors.Is(err, fs.ErrNotExist) {
		return snap, ErrTaskSnapshotNotFound
	}
	if err != nil {
		return snap, fmt.Errorf("%w: stat state: %v", ErrTaskSnapshotUnsafe, err)
	}
	if !snapshotFileTrusted(info) || info.Size() > ReadOnlyTaskStateMaxBytes {
		return snap, fmt.Errorf("%w: state file is not a bounded private regular file", ErrTaskSnapshotUnsafe)
	}
	file, err := os.Open(statePath)
	if err != nil {
		return snap, fmt.Errorf("%w: open state: %v", ErrTaskSnapshotUnsafe, err)
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !snapshotFileTrusted(opened) || !os.SameFile(info, opened) ||
		opened.Size() > ReadOnlyTaskStateMaxBytes {
		return snap, fmt.Errorf("%w: state file changed before read", ErrTaskSnapshotUnsafe)
	}
	raw, err := io.ReadAll(io.LimitReader(file, ReadOnlyTaskStateMaxBytes+1))
	if err != nil {
		return snap, fmt.Errorf("%w: read state: %v", ErrTaskSnapshotUnsafe, err)
	}
	if len(raw) > ReadOnlyTaskStateMaxBytes {
		return snap, fmt.Errorf("%w: state exceeds read limit", ErrTaskSnapshotUnsafe)
	}
	st, err := decodeState(bytes.NewReader(raw))
	if err != nil {
		return snap, err
	}
	t := st.Tasks[taskID]
	if t == nil {
		return snap, ErrTaskSnapshotNotFound
	}
	// 关联读取到的同一份状态：validateState 已要求任务记录 ID 与表键一致。
	if t.ID != taskID {
		return snap, fmt.Errorf("%w: task id mismatch", ErrTaskSnapshotUnsafe)
	}
	snap.TaskID, snap.Revision, snap.WorkspaceRoot = t.ID, t.Revision, t.Spec.Workspace.Root
	return snap, nil
}
