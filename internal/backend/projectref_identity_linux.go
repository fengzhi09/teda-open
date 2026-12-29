//go:build linux

package backend

import (
	"fmt"
	"os"
	"syscall"
)

func projectRefFileIdentity(info os.FileInfo) (string, bool) {
	if info == nil {
		return "", false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return "", false
	}
	return fmt.Sprintf("dev:%d:ino:%d:size:%d:mtime:%d:ctime:%d:%d", st.Dev, st.Ino, info.Size(), info.ModTime().UnixNano(), st.Ctim.Sec, st.Ctim.Nsec), true
}
