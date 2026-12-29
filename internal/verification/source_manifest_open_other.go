//go:build !unix

package verification

import "os"

func openReadOnlyRegular(root *os.Root, name string) (*os.File, error) {
	return root.OpenFile(name, os.O_RDONLY, 0)
}
