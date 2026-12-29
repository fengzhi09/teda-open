//go:build unix

// Package fileowner 核验本机协作文件与目录的 Unix 所有者。
package fileowner

import (
	"io/fs"
	"os"
	"syscall"
)

// Current 要求文件属于当前有效用户。
func Current(info fs.FileInfo) bool {
	st, _ := info.Sys().(*syscall.Stat_t)
	return st != nil && int(st.Uid) == os.Geteuid()
}

// Root 仅供协作账本的祖先目录检查使用。
func Root(info fs.FileInfo) bool {
	st, _ := info.Sys().(*syscall.Stat_t)
	return st != nil && st.Uid == 0
}
