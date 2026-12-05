//go:build smoke || dev

package frontend

import "io/fs"

// Dist returns nil in smoke and dev builds so clean checkouts compile without frontend/dist.
func Dist() fs.FS {
	return nil
}
