//go:build unix

package filelock

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

func flock(f *os.File, how int) error {
	if f == nil {
		return os.ErrInvalid
	}
	for {
		err := unix.Flock(int(f.Fd()), how)
		if !errors.Is(err, unix.EINTR) {
			return err
		}
	}
}

// LockShared 获取阻塞式共享文件锁。
func LockShared(f *os.File) error {
	return flock(f, unix.LOCK_SH)
}

// LockExclusive 获取阻塞式排他文件锁。
func LockExclusive(f *os.File) error {
	return flock(f, unix.LOCK_EX)
}

// TryLockExclusive 尝试获取非阻塞排他文件锁；锁被占用时返回包装了 ErrWouldBlock 的错误。
func TryLockExclusive(f *os.File) error {
	err := flock(f, unix.LOCK_EX|unix.LOCK_NB)
	if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
		return fmt.Errorf("%w: %w", ErrWouldBlock, err)
	}
	return err
}

// Unlock 释放文件锁。
func Unlock(f *os.File) error {
	return flock(f, unix.LOCK_UN)
}

// SyncDir 同步目录项落盘，保证原子重命名后的目录可见性。
func SyncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
