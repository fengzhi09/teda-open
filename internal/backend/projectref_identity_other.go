//go:build !linux

package backend

import (
	"fmt"
	"os"
)

func projectRefFileIdentity(info os.FileInfo) (string, bool) {
	if info == nil {
		return "", false
	}
	return fmt.Sprintf("size:%d:mtime:%d", info.Size(), info.ModTime().UnixNano()), true
}
