//go:build !unix

package taskruntime

import "os"

func sourceRootIdentityKey(_ os.FileInfo) string {
	return ""
}
