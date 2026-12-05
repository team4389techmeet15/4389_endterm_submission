//go:build !smoke && !dev

package main

import (
	"io/fs"

	"accesslayer/frontend"
)

func loadAssetsFS() fs.FS {
	return frontend.Dist()
}
