//go:build unix

package verification

import (
	"fmt"
	"os"
	"syscall"
)

func rejectHardlinkedFile(p string, info os.FileInfo) error {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("%w: cannot verify hard link count for %s", ErrInvalid, p)
	}
	if st.Nlink > 1 {
		return fmt.Errorf("%w: hard link %s not allowed for protected copy", ErrInvalid, p)
	}
	return nil
}
