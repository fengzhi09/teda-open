//go:build windows

package l2config

import (
	"errors"
	"os"
)

func writeExclusivePrivateFile(dir, prefPath string, data []byte) error {
	f, err := os.OpenFile(prefPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return sourceErr("execution_preference_already_set")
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
	return f.Close()
}
