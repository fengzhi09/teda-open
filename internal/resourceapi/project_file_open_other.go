//go:build !unix

package resourceapi

import "os"

// ProjectFilesSupported reports whether the host can enforce project-file ownership checks.
const ProjectFilesSupported = false

func openRegularProjectFile(root *os.Root, name string) (*os.File, error) {
	return root.Open(name)
}

func projectFileOwnedByHost(_ os.FileInfo) bool {
	return false
}
