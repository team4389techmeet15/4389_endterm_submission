//go:build !smoke && !dev

package frontend

import (
	"embed"
	"io/fs"
)

//go:embed dist
var distFS embed.FS

// Dist returns the embedded production frontend assets rooted at dist/.
func Dist() fs.FS {
	sub, err := fs.Sub(distFS, "dist")
	if err != nil {
		panic("embedded frontend dist unavailable: " + err.Error())
	}
	return sub
}
