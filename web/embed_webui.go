//go:build webui

package web

import (
	"embed"
	"io/fs"
)

//go:embed dist
var embeddedDist embed.FS

func embeddedFS() (fs.FS, bool) {
	sub, err := fs.Sub(embeddedDist, "dist")
	if err != nil {
		return nil, false
	}
	info, err := fs.Stat(sub, "index.html")
	if err != nil || info.IsDir() {
		return nil, false
	}
	return sub, true
}
