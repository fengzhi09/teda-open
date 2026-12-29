package filelock

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"time"
)

// ErrWouldBlock 表示非阻塞加锁时目标锁已被其他持有者占用。
var ErrWouldBlock = errors.New("filelock: 锁正被其他持有者占用")

// Lock 表示通过 AcquireExclusive 持有的跨进程排他文件锁句柄。
type Lock struct {
	f *os.File
}

// AcquireExclusive 打开或创建 lockPath 并以非阻塞退避方式获取排他锁，支持 ctx 取消。
// 拒绝符号链接，防止锁文件指向目录外目标。
func AcquireExclusive(ctx context.Context, lockPath string) (*Lock, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(lockPath) == "" {
		return nil, fmt.Errorf("filelock: 锁路径不能为空: %w", os.ErrInvalid)
	}
	if fi, err := os.Lstat(lockPath); err == nil && fi.Mode()&fs.ModeSymlink != 0 {
		return nil, fmt.Errorf("filelock: 拒绝符号链接锁文件 %s: %w", lockPath, os.ErrInvalid)
	}
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	delay := 10 * time.Millisecond
	for {
		err := TryLockExclusive(f)
		if err == nil {
			return &Lock{f: f}, nil
		}
		if !errors.Is(err, ErrWouldBlock) {
			_ = f.Close()
			return nil, err
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			_ = f.Close()
			return nil, ctx.Err()
		case <-timer.C:
		}
		if delay < 50*time.Millisecond {
			delay += 10 * time.Millisecond
		}
	}
}

// Close 释放文件锁并关闭底层文件句柄，重复调用幂等安全。
func (l *Lock) Close() error {
	if l == nil || l.f == nil {
		return nil
	}
	f := l.f
	l.f = nil
	return errors.Join(Unlock(f), f.Close())
}
