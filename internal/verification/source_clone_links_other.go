//go:build !unix

package verification

import (
	"fmt"
	"os"
)

func rejectHardlinkedFile(p string, _ os.FileInfo) error {
	return fmt.Errorf("%w: protected copy cannot verify hard links on this platform: %s", ErrUnsupported, p)
}
