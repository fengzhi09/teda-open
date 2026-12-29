package backendlaunch

import (
	"context"
	"errors"
	"os"
	"time"
)

// ManagedLock 是受管服务启动互斥的文件锁；只保护同一工程的并发拉起，不终止任何进程。
type ManagedLock struct {
	file *os.File
}

// acquireManagedLock 在受管私有目录内以排他文件锁串行化并发启动，等待期限只约束等待锁本身。
func acquireManagedLock(ctx context.Context, path string, timeout time.Duration) (*ManagedLock, error) {
	if info, err := os.Lstat(path); err == nil {
		if !info.Mode().IsRegular() {
			return nil, errors.New("受管后台锁文件必须是普通文件，不能是符号链接")
		}
		if err := os.Chmod(path, 0o600); err != nil {
			return nil, errors.New("无法收紧受管后台锁文件权限")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, errors.New("无法检查受管后台锁文件")
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, errors.New("无法创建受管后台锁文件")
	}
	lock := &ManagedLock{file: f}
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	for {
		err := tryLockExclusive(f)
		if err == nil {
			return lock, nil
		}
		if !errors.Is(err, errLockHeld) {
			_ = f.Close()
			return nil, errors.New("无法锁定受管后台锁文件")
		}
		select {
		case <-ctx.Done():
			_ = f.Close()
			return nil, ctx.Err()
		case <-deadline.C:
			_ = f.Close()
			return nil, errors.New("其他进程正在启动受管后台，等待超时")
		case <-tick.C:
		}
	}
}

// Release 释放文件锁；可重复调用。
func (l *ManagedLock) Release() error {
	if l == nil || l.file == nil {
		return nil
	}
	f := l.file
	l.file = nil
	err := unlockExclusive(f)
	_ = f.Close()
	return err
}
