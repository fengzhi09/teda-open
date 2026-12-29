//go:build windows

package l2config

import "os"

func isOwnedByCurrentUser(info os.FileInfo) bool {
	return info != nil
}

func openExecutionPreferenceFile(path string) (*os.File, error) {
	return os.Open(path)
}
