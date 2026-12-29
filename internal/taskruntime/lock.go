package taskruntime

import (
	"os"

	"teda/internal/filelock"
)

// lockExclusive 取非阻塞排他 OS 文件锁；锁随进程退出自动释放，崩溃不会永久锁死。
func lockExclusive(f *os.File) error   { return filelock.TryLockExclusive(f) }
func unlockExclusive(f *os.File) error { return filelock.Unlock(f) }
