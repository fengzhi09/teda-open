package filelock

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func openTestLockFile(t *testing.T, p string) *os.File {
	t.Helper()
	f, err := os.OpenFile(p, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatalf("open lock file: %v", err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return f
}

func TestSharedAndExclusiveSemantics(t *testing.T) {
	lockPath := filepath.Join(t.TempDir(), "state.lock")
	f1 := openTestLockFile(t, lockPath)
	f2 := openTestLockFile(t, lockPath)

	if err := LockShared(f1); err != nil {
		t.Fatalf("LockShared(f1): %v", err)
	}
	if err := LockShared(f2); err != nil {
		t.Fatalf("LockShared(f2) while f1 holds shared: %v", err)
	}
	if err := TryLockExclusive(openTestLockFile(t, lockPath)); !errors.Is(err, ErrWouldBlock) {
		t.Fatalf("TryLockExclusive while shared held: want ErrWouldBlock, got %v", err)
	}
	if err := Unlock(f1); err != nil {
		t.Fatalf("Unlock(f1): %v", err)
	}
	if err := Unlock(f2); err != nil {
		t.Fatalf("Unlock(f2): %v", err)
	}

	if err := LockExclusive(f1); err != nil {
		t.Fatalf("LockExclusive(f1): %v", err)
	}
	if err := TryLockExclusive(f2); !errors.Is(err, ErrWouldBlock) {
		t.Fatalf("TryLockExclusive(f2) while f1 holds exclusive: want ErrWouldBlock, got %v", err)
	}
	if err := Unlock(f1); err != nil {
		t.Fatalf("Unlock(f1): %v", err)
	}
	if err := TryLockExclusive(f2); err != nil {
		t.Fatalf("TryLockExclusive(f2) after unlock: %v", err)
	}
	if err := Unlock(f2); err != nil {
		t.Fatalf("Unlock(f2): %v", err)
	}
}

func TestAcquireExclusiveBackoffCancelAndCloseIdempotent(t *testing.T) {
	lockPath := filepath.Join(t.TempDir(), "acquire.lock")

	first, err := AcquireExclusive(context.Background(), lockPath)
	if err != nil {
		t.Fatalf("first AcquireExclusive: %v", err)
	}

	cancelCtx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	if _, err := AcquireExclusive(cancelCtx, lockPath); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("AcquireExclusive timeout: want DeadlineExceeded, got %v", err)
	}

	done := make(chan error, 1)
	go func() {
		lk, err := AcquireExclusive(context.Background(), lockPath)
		if err != nil {
			done <- err
			return
		}
		done <- lk.Close()
	}()

	time.Sleep(35 * time.Millisecond)
	if err := first.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := first.Close(); err != nil {
		t.Fatalf("second Close must be idempotent: %v", err)
	}
	var nilLock *Lock
	if err := nilLock.Close(); err != nil {
		t.Fatalf("nil Lock Close: %v", err)
	}

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("second AcquireExclusive after release: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("second AcquireExclusive did not unblock after first Close")
	}
}

func TestValidationAndSyncDir(t *testing.T) {
	if err := LockShared(nil); !errors.Is(err, os.ErrInvalid) {
		t.Fatalf("LockShared(nil): want ErrInvalid, got %v", err)
	}
	if err := LockExclusive(nil); !errors.Is(err, os.ErrInvalid) {
		t.Fatalf("LockExclusive(nil): want ErrInvalid, got %v", err)
	}
	if err := TryLockExclusive(nil); !errors.Is(err, os.ErrInvalid) {
		t.Fatalf("TryLockExclusive(nil): want ErrInvalid, got %v", err)
	}
	if err := Unlock(nil); !errors.Is(err, os.ErrInvalid) {
		t.Fatalf("Unlock(nil): want ErrInvalid, got %v", err)
	}
	if _, err := AcquireExclusive(context.Background(), "   "); !errors.Is(err, os.ErrInvalid) {
		t.Fatalf("AcquireExclusive empty path: want ErrInvalid, got %v", err)
	}

	dir := t.TempDir()
	if err := SyncDir(dir); err != nil {
		t.Fatalf("SyncDir: %v", err)
	}

	if runtime.GOOS != "windows" {
		decoy := filepath.Join(dir, "decoy")
		if err := os.WriteFile(decoy, []byte("x"), 0o600); err != nil {
			t.Fatalf("write decoy: %v", err)
		}
		link := filepath.Join(dir, "link.lock")
		if err := os.Symlink(decoy, link); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		if _, err := AcquireExclusive(context.Background(), link); !errors.Is(err, os.ErrInvalid) {
			t.Fatalf("symlink lock path: want ErrInvalid, got %v", err)
		}
	}
}

func TestCrossProcessTryLockHelper(t *testing.T) {
	lockPath := os.Getenv("TEDA_FILELOCK_HELPER_PATH")
	if lockPath == "" {
		return
	}
	f := openTestLockFile(t, lockPath)
	if err := TryLockExclusive(f); !errors.Is(err, ErrWouldBlock) {
		t.Fatalf("child expected ErrWouldBlock while parent holds lock, got %v", err)
	}
}

func TestCrossProcessExclusiveLock(t *testing.T) {
	lockPath := filepath.Join(t.TempDir(), "cross.lock")
	lk, err := AcquireExclusive(context.Background(), lockPath)
	if err != nil {
		t.Fatalf("parent AcquireExclusive: %v", err)
	}
	defer func() { _ = lk.Close() }()

	cmd := exec.Command(os.Args[0], "-test.run=^TestCrossProcessTryLockHelper$")
	cmd.Env = append(os.Environ(), "TEDA_FILELOCK_HELPER_PATH="+lockPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("child cross-process lock check failed: %v\n%s", err, string(out))
	}
}
