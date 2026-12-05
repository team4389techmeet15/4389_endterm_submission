//go:build darwin

package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
)

// defaultAppID is the app's bundle identifier, used when the host cannot read
// it from the app it is bundled in.
const defaultAppID = "org.accesslayer.desktop"

// maxSocketPath is the longest Unix socket path in bytes: sun_path holds 104
// bytes on macOS, including the closing NUL.
const maxSocketPath = 103

var (
	plistBundleID = regexp.MustCompile(`<key>CFBundleIdentifier</key>\s*<string>([^<]*)</string>`)
	// bundleIDShape is a reverse-DNS name. It has no empty part and no "/", so
	// it cannot climb out of the containers folder.
	bundleIDShape = regexp.MustCompile(`^[A-Za-z0-9-]+(\.[A-Za-z0-9-]+)+$`)
)

// paths are the folders the host works with.
type paths struct {
	// MainContents is the Contents folder of the app the host is bundled in.
	MainContents string
	// HostContents is the Contents folder of the helper host app.
	HostContents string
	// Data holds service data and logs.
	Data string
	// Socket is the lease socket, inside the app's sandbox container where
	// the sandboxed app can reach it.
	Socket string
}

// pathsFor maps the host executable exe, at
// <app>/Contents/Helpers/<host>.app/Contents/MacOS/<exe>, and the home folder
// to the host's paths.
func pathsFor(exe, home string) (paths, error) {
	if !filepath.IsAbs(exe) || !filepath.IsAbs(home) {
		return paths{}, errors.New("the executable and home paths must be absolute")
	}
	macOS := filepath.Dir(exe)
	hostContents := filepath.Dir(macOS)
	hostApp := filepath.Dir(hostContents)
	helpers := filepath.Dir(hostApp)
	mainContents := filepath.Dir(helpers)
	if filepath.Base(macOS) != "MacOS" || filepath.Base(hostContents) != "Contents" ||
		filepath.Ext(hostApp) != ".app" || filepath.Base(helpers) != "Helpers" ||
		filepath.Base(mainContents) != "Contents" || filepath.Ext(filepath.Dir(mainContents)) != ".app" {
		return paths{}, fmt.Errorf("%s is not at <app>/Contents/Helpers/<host>.app/Contents/MacOS", exe)
	}
	p := paths{
		MainContents: mainContents,
		HostContents: hostContents,
		Data:         filepath.Join(home, "Library", "Application Support", "AccessLayer Helpers"),
		Socket:       filepath.Join(home, "Library", "Containers", appID(mainContents), "Data", "tmp", "hh.sock"),
	}
	if len(p.Socket) > maxSocketPath {
		return paths{}, fmt.Errorf("the socket path is %d bytes, over the %d-byte limit", len(p.Socket), maxSocketPath)
	}
	return p, nil
}

// appID reads the app's bundle identifier from its Info.plist in XML form.
func appID(mainContents string) string {
	body, err := os.ReadFile(filepath.Join(mainContents, "Info.plist"))
	if err != nil {
		return defaultAppID
	}
	m := plistBundleID.FindSubmatch(body)
	if m == nil || !bundleIDShape.Match(m[1]) {
		return defaultAppID
	}
	return string(m[1])
}

// realDataFolder creates the data folder dir, owner-only, if it is missing
// and returns its path with every symbolic link resolved. Seatbelt matches
// real paths, so a service's STATE rule under a linked home or Application
// Support folder would otherwise match nothing. The socket path stays as the
// app sees it.
func realDataFolder(dir string) (string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(dir)
}
