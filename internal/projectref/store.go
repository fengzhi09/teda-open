package projectref

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"teda/internal/filelock"
)

const maxStateBytes = 8 << 20

// Store 在宿主拥有的状态目录中按 Scope 隔离保存元数据，每个 Scope 使用独立锁文件与状态文件。
type Store struct{ dir string }

// NewStore 验证宿主状态目录：必须存在、非符号链接且不接受组或其他用户写权限。
func NewStore(dir string) (*Store, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, fmt.Errorf("%w: store directory is required", ErrInvalid)
	}
	dir = filepath.Clean(dir)
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0o022 != 0 {
		return nil, fmt.Errorf("%w: unsafe store directory", ErrInvalid)
	}
	return &Store{dir: dir}, nil
}
func (s *Store) paths(scope Scope) (statePath, lockPath string, err error) {
	if !scope.valid() {
		return "", "", ErrInvalid
	}
	key := sha256.Sum256([]byte(fmt.Sprintf("%d:%s|%d:%s", len(scope.Subject), scope.Subject, len(scope.Workspace), scope.Workspace)))
	name := "projectref-" + hex.EncodeToString(key[:])
	return filepath.Join(s.dir, name+".json"), filepath.Join(s.dir, name+".lock"), nil
}

// Propose 创建 pending 选件；相同 ID、代次和事实的重放返回原记录且不改状态。
func (s *Store) Propose(ctx context.Context, cmd ProposeCmd) (Outcome, error) {
	return s.mutate(ctx, cmd.Scope, func(st *state) (Outcome, bool, error) { return st.propose(cmd) })
}

// Approve 批准 pending 记录；引用不符不改状态，当前事实不符会持久化为终止态并返回已保存的 Outcome 与错误。
func (s *Store) Approve(ctx context.Context, cmd ApproveCmd) (Outcome, error) {
	return s.mutate(ctx, cmd.Scope, func(st *state) (Outcome, bool, error) { return st.approve(cmd) })
}

// Revoke 撤回记录并保留路径保护；已撤回记录的重放幂等且不复活。
func (s *Store) Revoke(ctx context.Context, cmd RevokeCmd) (Outcome, error) {
	return s.mutate(ctx, cmd.Scope, func(st *state) (Outcome, bool, error) { return st.revoke(cmd) })
}

// Refresh 记录当前观察；换版或失效持久化为终止态，旧字节回归不会复活记录。
func (s *Store) Refresh(ctx context.Context, cmd RefreshCmd) (Outcome, error) {
	return s.mutate(ctx, cmd.Scope, func(st *state) (Outcome, bool, error) { return st.refresh(cmd) })
}

// ProtectedPaths 返回该作用域全部受保护相对路径；状态文件缺失视为无资料，损坏返回 ErrCorrupt。
func (s *Store) ProtectedPaths(ctx context.Context, scope Scope) ([]string, error) {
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
	return st.protectedPaths(), nil
}
func (s *Store) mutate(ctx context.Context, scope Scope, apply func(*state) (Outcome, bool, error)) (Outcome, error) {
	statePath, lockPath, err := s.paths(scope)
	if err != nil {
		return Outcome{}, err
	}
	lock, err := filelock.AcquireExclusive(ctx, lockPath)
	if err != nil {
		return Outcome{}, fmt.Errorf("projectref: lock: %w", err)
	}
	defer lock.Close()
	st, err := readState(statePath, scope)
	if err != nil {
		return Outcome{}, err
	}
	out, changed, actionErr := apply(&st)
	if changed {
		if err := writeState(s.dir, statePath, st); err != nil {
			return out, fmt.Errorf("projectref: publish: %w", err)
		}
	}
	return out, actionErr
}
func readState(statePath string, scope Scope) (state, error) {
	st := newState(scope)
	info, err := os.Lstat(statePath)
	if errors.Is(err, os.ErrNotExist) {
		return st, nil
	}
	if err != nil {
		return state{}, fmt.Errorf("projectref: read state: %w", err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o022 != 0 || info.Size() > maxStateBytes {
		return state{}, fmt.Errorf("%w: unsafe state file", ErrCorrupt)
	}
	raw, err := os.ReadFile(statePath)
	if err != nil || len(raw) > maxStateBytes {
		return state{}, fmt.Errorf("%w: state unreadable", ErrCorrupt)
	}
	if err := json.Unmarshal(raw, &st); err != nil {
		return state{}, fmt.Errorf("%w: %v", ErrCorrupt, err)
	}
	return st, st.validate(scope)
}
func writeState(dir, statePath string, st state) error {
	raw, err := json.Marshal(st)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".projectref-*.tmp")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	_, err = tmp.Write(raw)
	if err := errors.Join(err, tmp.Sync(), tmp.Close()); err != nil {
		return err
	}
	if err := os.Rename(name, statePath); err != nil {
		return err
	}
	return filelock.SyncDir(dir)
}
