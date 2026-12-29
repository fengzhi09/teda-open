//go:build !unix

package bspimport

import "os"

// 无法核验链接数量的平台只接受用户手选上传。
func singleLink(os.FileInfo) bool { return false }
