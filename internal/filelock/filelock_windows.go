//go:build windows

package filelock

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/windows"
)

func lockWindows(f *os.File, flags uint32) error {
	if f == nil {
		return os.ErrInvalid
	}
	return windows.LockFileEx(windows.Handle(f.Fd()), flags, 0, 1, 0, new(windows.Overlapped))
}

// LockShared 获取阻塞式共享文件锁。
func LockShared(f *os.File) error {
	return lockWindows(f, 0)
}

// LockExclusive 获取阻塞式排他文件锁。
func LockExclusive(f *os.File) error {
	return lockWindows(f, windows.LOCKFILE_EXCLUSIVE_LOCK)
}

// TryLockExclusive 尝试获取非阻塞排他文件锁；锁被占用时返回包装了 ErrWouldBlock 的错误。
func TryLockExclusive(f *os.File) error {
	err := lockWindows(f, windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY)
	if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		return fmt.Errorf("%w: %w", ErrWouldBlock, err)
	}
	return err
}

// Unlock 释放文件锁。
func Unlock(f *os.File) error {
	if f == nil {
		return os.ErrInvalid
	}
	return windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, new(windows.Overlapped))
}

// SyncDir 在 Windows 上为空操作：目录不支持 fsync，重命名由 MoveFileEx 原子替换。
func SyncDir(string) error { return nil }
