//go:build !windows

// Package privatepath 核验本机工作台配置、共享后台和 MCP 凭据的访问权限。
// 调用者先用 Lstat 核验文件类型，确保只接收真实目录或普通文件。
package privatepath

import (
	"os"
	"syscall"
)

// Private 要求组和其他用户没有任何权限。
func Private(_ string, info os.FileInfo) bool {
	return info.Mode().Perm()&0o077 == 0
}

// Owned 要求私有路径还必须属于当前用户。
func Owned(path string, info os.FileInfo) bool {
	st, _ := info.Sys().(*syscall.Stat_t)
	return st != nil && int(st.Uid) == os.Getuid() && Private(path, info)
}

// NoSharedWrite 允许配置父目录可读，拒绝组或其他用户可写。
func NoSharedWrite(_ string, info os.FileInfo) bool {
	return info.Mode().Perm()&0o022 == 0
}

// PrivateFile 核验实际打开的文件，避免重新按路径查找。
func PrivateFile(file *os.File) bool {
	info, err := file.Stat()
	return err == nil && Private(file.Name(), info)
}
