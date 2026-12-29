//go:build unix

package resourceapi

import (
	"os"
	"syscall"
)

// ProjectFilesSupported reports whether the host can enforce project-file ownership checks.
const ProjectFilesSupported = true

func openRegularProjectFile(root *os.Root, name string) (*os.File, error) {
	return root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
}

func projectFileOwnedByHost(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(stat.Uid) == os.Geteuid()
}
