//go:build unix

package taskruntime

import (
	"fmt"
	"os"
	"syscall"
)

func sourceRootIdentityKey(info os.FileInfo) string {
	if info == nil {
		return ""
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return ""
	}
	return fmt.Sprintf("dev=%d;ino=%d", uint64(st.Dev), uint64(st.Ino))
}
