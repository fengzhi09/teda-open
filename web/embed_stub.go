//go:build !webui

package web

import "io/fs"

func embeddedFS() (fs.FS, bool) {
	return nil, false
}
