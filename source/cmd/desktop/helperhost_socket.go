//go:build darwin

package main

import (
	"fmt"
	"path/filepath"
)

// maxSocketPath is the longest Unix socket path in bytes: sun_path holds 104
// bytes on macOS, including the closing NUL.
const maxSocketPath = 103

// helperHostSocketPath is the helper host's lease socket inside the app's
// container. The host derives the same path from the user's home folder
// (cmd/helperhost/paths.go). The short name leaves room for a 32-character
// user name.
func helperHostSocketPath(containerHome string) (string, error) {
	if !filepath.IsAbs(containerHome) {
		return "", fmt.Errorf("the container path is not absolute")
	}
	p := containerHome + "/tmp/hh.sock"
	if len(p) > maxSocketPath {
		return "", fmt.Errorf("the helper host socket path is %d bytes, over the %d-byte limit", len(p), maxSocketPath)
	}
	return p, nil
}
