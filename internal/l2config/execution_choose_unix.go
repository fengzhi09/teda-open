//go:build !windows

package l2config

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"syscall"
)

func writeExclusivePrivateFile(dir, prefPath string, data []byte) error {
	var randBuf [16]byte
	if _, err := rand.Read(randBuf[:]); err != nil {
		return sourceErr("execution_preference_write_failed")
	}
	tmpPath := filepath.Join(dir, ".execution.json.tmp."+hex.EncodeToString(randBuf[:]))

	f, err := os.OpenFile(tmpPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return sourceErr("execution_preference_write_failed")
	}
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || !isOwnedByCurrentUser(info) {
		_ = f.Close()
		return sourceErr("execution_preference_path_unsafe")
	}
	if info.Mode().Perm() != 0o600 {
		if err := f.Chmod(0o600); err != nil {
			_ = f.Close()
			return sourceErr("execution_preference_path_unsafe")
		}
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return sourceErr("execution_preference_write_failed")
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return sourceErr("execution_preference_write_failed")
	}
	if err := f.Close(); err != nil {
		return sourceErr("execution_preference_write_failed")
	}

	if err := os.Link(tmpPath, prefPath); err != nil {
		if errors.Is(err, os.ErrExist) {
			return sourceErr("execution_preference_already_set")
		}
		if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EXDEV) ||
			errors.Is(err, syscall.ENOTSUP) || errors.Is(err, syscall.ENOSYS) {
			return writeExclusivePrivateFileDirect(dir, prefPath, data)
		}
		return sourceErr("execution_preference_write_failed")
	}
	_ = os.Remove(tmpPath)
	cleanupTmp = false
	syncPrivateDir(dir)
	return nil
}

func writeExclusivePrivateFileDirect(dir, prefPath string, data []byte) error {
	f, err := os.OpenFile(prefPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return sourceErr("execution_preference_already_set")
		}
		if errors.Is(err, syscall.ELOOP) {
			return sourceErr("execution_preference_path_unsafe")
		}
		return sourceErr("execution_preference_write_failed")
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(prefPath)
		return sourceErr("execution_preference_write_failed")
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(prefPath)
		return sourceErr("execution_preference_write_failed")
	}
	if err := f.Close(); err != nil {
		return sourceErr("execution_preference_write_failed")
	}
	syncPrivateDir(dir)
	return nil
}

func syncPrivateDir(dir string) {
	df, err := os.OpenFile(dir, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return
	}
	_ = df.Sync()
	_ = df.Close()
}
