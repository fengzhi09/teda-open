//go:build !unix

package fileowner

import "io/fs"

// 无法核验 Unix 所有者时拒绝访问，避免拿未知 UID 与 os.Geteuid() 的 -1 比较。
func Current(fs.FileInfo) bool { return false }
func Root(fs.FileInfo) bool    { return false }
